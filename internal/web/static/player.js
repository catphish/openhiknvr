// MSE player over the server's fragmented-MP4 recordings.
//
// Media time on the <video> element is (wallclock ms - epoch) / 1000. Every
// fragment is placed on that axis with SourceBuffer.timestampOffset, so the
// browser never needs remuxed data: it receives the recorded bytes as-is.
import { api } from './api.js';

const AHEAD_TARGET_S = 30;    // keep this much buffered ahead of the playhead
const BEHIND_KEEP_S = 60;     // evict data older than this
const BATCH_S = 10;           // fetch this many seconds of fragments per request
const LIVE_DELAY_MS = 2500;   // how far behind the newest fragment live mode sits

export class Player {
  constructor(video, { onTime, onNotice, onState }) {
    this.video = video;
    this.onTime = onTime || (() => {});
    this.onNotice = onNotice || (() => {});
    this.onState = onState || (() => {});
    this.camera = null;
    this.live = false;
    this.rate = 1;
    this.gen = 0;              // increments on every hard seek; stale async work checks it
    this.reset();

    video.addEventListener('timeupdate', () => this.tick());
    video.addEventListener('waiting', () => this.tick());
    video.addEventListener('play', () => this.onState());
    video.addEventListener('pause', () => this.onState());
    video.addEventListener('error', () => {
      const e = video.error;
      this.onNotice(`Video error ${e && e.code}: ${e && e.message}`);
    });
    this.feederTimer = setInterval(() => this.feed().catch(err => console.error('feed', err)), 500);
  }

  reset() {
    this.ms = null; this.sb = null; this.epoch = 0;
    this.cur = null;           // { seg, frags, nextIdx, exhausted }
    this.queue = [];           // pending appends: { buf, offset }
    this.feeding = false;
    this.noMore = false;
    this.pendingSeekMedia = null;
  }

  setCamera(camera) {
    if (this.camera !== camera) { this.camera = camera; this.hardStop(); }
  }

  hardStop() {
    this.gen++;
    this.reset();
    this.video.removeAttribute('src');
    this.video.load();
  }

  wallTime() { return this.epoch + this.video.currentTime * 1000; }
  mediaTime(wallMs) { return (wallMs - this.epoch) / 1000; }
  hasSource() { return !!this.sb; }

  // ---- seeking -------------------------------------------------------

  async seek(wallMs, { live = false } = {}) {
    if (!this.camera) return;
    wallMs = Math.round(wallMs);
    // Soft seek if the target is already buffered.
    if (this.sb && !live && this.bufferedContains(this.mediaTime(wallMs))) {
      this.live = false;
      this.video.currentTime = this.mediaTime(wallMs);
      this.onTime(this.wallTime());
      return;
    }
    this.live = live;
    const gen = ++this.gen;
    const want = wallMs;

    let seg = await this.segmentAt(wallMs);
    if (gen !== this.gen) return;
    if (!seg) {
      seg = await this.segmentAfter(wallMs);
      if (gen !== this.gen) return;
      if (!seg) { this.onNotice('No recording at this time'); this.hardStop(); return; }
      wallMs = seg.start_ms;
    }
    const frags = await api.fragments(seg.id);
    if (gen !== this.gen) return;
    if (!frags.length) { this.onNotice('Segment has no data yet'); return; }

    // start at the last keyframe fragment at or before the target
    let idx = 0;
    for (let i = 0; i < frags.length; i++) if (frags[i].keyframe && frags[i].start_ms <= wallMs) idx = i;
    if (!frags[idx].keyframe) { idx = frags.findIndex(f => f.keyframe); if (idx < 0) idx = 0; }

    await this.openSource(seg, gen);
    if (gen !== this.gen) return;
    this.cur = { seg, frags, nextIdx: idx, exhausted: false };
    this.noMore = false;
    this.onNotice(null);
    this.pendingSeekMedia = this.mediaTime(Math.max(wallMs, frags[idx].start_ms));
    await this.feed();
    if (want !== wallMs) this.onNotice(null);
  }

  async liveSeek() {
    if (!this.camera) return;
    const now = Date.now();
    const segs = await api.recordings(this.camera, now - 3600e3, now + 3600e3);
    const seg = segs[segs.length - 1];
    if (!seg || seg.complete) { this.onNotice('Camera is not recording'); return; }
    const frags = await api.fragments(seg.id);
    if (!frags.length) { this.onNotice('Waiting for data…'); return; }
    const last = frags[frags.length - 1];
    await this.seek(last.start_ms + last.duration_ms - LIVE_DELAY_MS, { live: true });
  }

  async openSource(seg, gen) {
    this.queue = [];
    // Assigning a new src closes the previous MediaSource, which makes its
    // SourceBuffer unusable immediately. Drop the reference first, so nothing
    // appends to a dead buffer during the wait for sourceopen.
    this.sb = null;
    this.ms = null;
    this.epoch = Math.floor(seg.start_ms / 3600e3) * 3600e3 - 3600e3; // an hour before the segment's hour
    const type = `video/mp4; codecs="${seg.codec}"`;
    if (!('MediaSource' in window) || !MediaSource.isTypeSupported(type)) {
      throw new Error(`This browser cannot play ${type} via MediaSource`);
    }
    const ms = new MediaSource();
    this.ms = ms;
    if (this.objectURL) URL.revokeObjectURL(this.objectURL);
    this.objectURL = URL.createObjectURL(ms);
    this.video.src = this.objectURL;
    await new Promise(r => ms.addEventListener('sourceopen', r, { once: true }));
    if (gen !== this.gen) return;
    const sb = ms.addSourceBuffer(type);
    sb.mode = 'segments';
    sb.addEventListener('updateend', () => this.pump());
    sb.addEventListener('error', e => console.error('sourcebuffer error', e));
    this.sb = sb;
    this.video.playbackRate = this.rate;
    this.initFor = null;
  }

  // ---- data feeding --------------------------------------------------

  async feed() {
    if (!this.sb || !this.cur || this.feeding) return;
    if (this.pendingSeekMedia == null && this.aheadSeconds() >= AHEAD_TARGET_S) return;
    this.feeding = true;
    const gen = this.gen;
    try {
      const cur = this.cur;
      if (this.initFor !== cur.seg.id) {
        const init = await api.init(cur.seg.id);
        if (gen !== this.gen) return;
        this.enqueue(init, 0);
        this.initFor = cur.seg.id;
      }
      if (cur.nextIdx < cur.frags.length) {
        const first = cur.frags[cur.nextIdx];
        let end = cur.nextIdx;
        while (end + 1 < cur.frags.length && cur.frags[end + 1].start_ms - first.start_ms < BATCH_S * 1000) end++;
        const last = cur.frags[end];
        const buf = await api.frags(cur.seg.id, first.seq, last.seq);
        if (gen !== this.gen) return;
        const offset = (first.start_ms - this.epoch) / 1000 - first.tfdt / cur.seg.timescale;
        this.enqueue(buf, offset);
        cur.nextIdx = end + 1;
        return;
      }
      // out of fragments: is the segment still being written?
      if (!cur.seg.complete) {
        const [seg] = await api.recordings(this.camera, cur.seg.start_ms, cur.seg.start_ms + 1);
        if (gen !== this.gen) return;
        const lastEnd = cur.frags.length ? cur.frags[cur.frags.length - 1].start_ms + cur.frags[cur.frags.length - 1].duration_ms : cur.seg.start_ms;
        const more = await api.fragments(cur.seg.id, lastEnd, lastEnd + 3600e3);
        if (gen !== this.gen) return;
        const fresh = more.filter(f => !cur.frags.length || f.seq > cur.frags[cur.frags.length - 1].seq);
        if (fresh.length) { cur.frags.push(...fresh); return; }
        if (seg && seg.complete) cur.seg.complete = true; else return; // wait for more
      }
      // move on to the next segment
      const next = await this.segmentAfter(cur.seg.end_ms - 1, cur.seg.id);
      if (gen !== this.gen) return;
      if (!next) { this.noMore = true; return; }
      const frags = await api.fragments(next.id);
      if (gen !== this.gen) return;
      this.cur = { seg: next, frags, nextIdx: 0, exhausted: false };
    } finally {
      this.feeding = false;
    }
  }

  enqueue(buf, offset) {
    this.queue.push({ buf, offset });
    this.pump();
  }

  pump() {
    const sb = this.sb;
    if (!sb || !this.ms || this.ms.readyState !== 'open') {
      // Anything queued belongs to a source that no longer exists; appending
      // it to the next one would feed it media with no initialisation segment.
      this.queue.length = 0;
      this.afterAppend();
      return;
    }
    if (sb.updating || !this.queue.length) { this.afterAppend(); return; }
    const item = this.queue.shift();
    try {
      if (sb.timestampOffset !== item.offset) sb.timestampOffset = item.offset;
      sb.appendBuffer(item.buf);
    } catch (e) {
      if (e.name === 'QuotaExceededError') {
        this.queue.unshift(item);
        this.evict(true);
      } else if (e.name === 'InvalidStateError') {
        // The source was replaced underneath us, by a seek or a camera
        // change. The queued bytes belong to the old one; drop them.
        this.queue.length = 0;
      } else {
        console.error('append', e);
        this.onNotice(`Append failed: ${e.message}`);
      }
    }
  }

  afterAppend() {
    if (this.pendingSeekMedia != null && this.sb && !this.sb.updating && this.bufferedContains(this.pendingSeekMedia, 0.5)) {
      this.video.currentTime = this.pendingSeekMedia;
      this.pendingSeekMedia = null;
      this.video.play().catch(() => {});
      this.onTime(this.wallTime());
    }
    this.evict(false);
  }

  evict(aggressive) {
    const sb = this.sb;
    if (!sb || !this.ms || this.ms.readyState !== 'open' || sb.updating || !sb.buffered.length) return;
    const t = this.video.currentTime;
    const keep = aggressive ? 10 : BEHIND_KEEP_S;
    const start = sb.buffered.start(0);
    if (t - keep > start + 1) {
      try { sb.remove(start, t - keep); } catch (e) { /* ignore */ }
    }
  }

  // ---- playback monitoring -------------------------------------------

  tick() {
    if (!this.sb) return;
    const v = this.video;
    this.onTime(this.wallTime());
    if (this.pendingSeekMedia != null) return;
    // Jump over gaps: if the playhead is not inside a buffered range but there
    // is buffered data ahead, skip to it.
    const b = this.sb.buffered;
    let inside = false, nextStart = null;
    for (let i = 0; i < b.length; i++) {
      if (v.currentTime >= b.start(i) - 0.05 && v.currentTime < b.end(i) - 0.05) inside = true;
      else if (b.start(i) > v.currentTime && (nextStart == null || b.start(i) < nextStart)) nextStart = b.start(i);
    }
    if (!inside && nextStart != null && nextStart - v.currentTime < 3600) {
      v.currentTime = nextStart + 0.01;
    } else if (!inside && nextStart == null && this.noMore && !this.live) {
      this.onNotice('End of recordings');
      v.pause();
    }
    if (this.live && b.length) {
      // keep close to the live edge (e.g. after a stall)
      const edge = b.end(b.length - 1);
      if (edge - v.currentTime > 8) v.currentTime = edge - LIVE_DELAY_MS / 1000;
    }
  }

  aheadSeconds() {
    const b = this.sb && this.sb.buffered;
    if (!b || !b.length) return 0;
    const t = this.pendingSeekMedia != null ? this.pendingSeekMedia : this.video.currentTime;
    let ahead = 0;
    for (let i = 0; i < b.length; i++) if (b.end(i) > t) ahead = Math.max(ahead, b.end(i) - Math.max(t, b.start(i)));
    return ahead;
  }

  bufferedContains(mediaT, slack = 0) {
    const b = this.sb && this.sb.buffered;
    if (!b) return false;
    for (let i = 0; i < b.length; i++) if (mediaT >= b.start(i) - slack && mediaT <= b.end(i) - 0.1) return true;
    return false;
  }

  // ---- controls ------------------------------------------------------

  play() { return this.video.play().catch(() => {}); }
  pause() { this.video.pause(); }
  setRate(r) { this.rate = r; this.video.playbackRate = r; }
  destroy() { clearInterval(this.feederTimer); this.hardStop(); }

  // ---- segment lookup ------------------------------------------------

  async segmentAt(wallMs) {
    const segs = await api.recordings(this.camera, wallMs, wallMs + 1);
    return segs.find(s => s.start_ms <= wallMs && s.end_ms > wallMs) || null;
  }
  async segmentAfter(wallMs, excludeId) {
    // recordings are indexed by overlap, so scan forward in growing windows
    for (const span of [3600e3, 24 * 3600e3, 30 * 24 * 3600e3]) {
      const segs = await api.recordings(this.camera, wallMs, wallMs + span);
      const s = segs.find(s => s.id !== excludeId && s.start_ms >= wallMs - 1);
      if (s) return s;
    }
    return null;
  }
}
