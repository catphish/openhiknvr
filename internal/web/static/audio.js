// Plays the recorded 16-bit PCM audio track through Web Audio, synchronised
// to the video element's wall-clock position. The audio files are fragmented
// MP4 with raw big-endian PCM in each mdat, so "decoding" is a byte swap.
import { api } from './api.js';

const LOOKAHEAD_MS = 4000;

export class AudioPlayer {
  constructor(player) {
    this.player = player;
    this.ctx = null; this.gain = null;
    this.enabled = false;
    this.scheduled = new Map();  // `${segId}/${seq}` -> AudioBufferSourceNode
    this.segCache = new Map();   // segId -> { seg, frags }
    this.anchor = null;          // { ctxTime, wallMs } mapping of audio clock to wall clock
    this.fetching = false;
    this.segments = [];
    this.lastSegFetch = 0;
  }

  async setEnabled(on) {
    this.enabled = on;
    if (on) {
      if (!this.ctx) {
        this.ctx = new (window.AudioContext || window.webkitAudioContext)();
        this.gain = this.ctx.createGain(); this.gain.connect(this.ctx.destination);
      }
      await this.ctx.resume();
    } else {
      this.flush();
    }
  }

  // Called from the player's timeupdate with the current wall-clock ms.
  tick(wallMs) {
    if (!this.enabled || !this.ctx || wallMs == null) return;
    const v = this.player.video;
    if (v.paused || v.playbackRate !== 1) { this.flush(); return; }
    // (re)anchor when drift exceeds 80 ms
    if (this.anchor) {
      const expectWall = this.anchor.wallMs + (this.ctx.currentTime - this.anchor.ctxTime) * 1000;
      if (Math.abs(expectWall - wallMs) > 80) this.flush();
    }
    if (!this.anchor) this.anchor = { ctxTime: this.ctx.currentTime + 0.05, wallMs };
    this.ensure(wallMs).catch(err => console.error('audio', err));
    this.prune(wallMs);
  }

  flush() {
    for (const src of this.scheduled.values()) { try { src.stop(); } catch (e) { /* already stopped */ } }
    this.scheduled.clear();
    this.anchor = null;
  }

  prune(wallMs) {
    for (const [k, src] of this.scheduled) {
      if (src.endWall < wallMs - 2000) { this.scheduled.delete(k); }
    }
  }

  async ensure(wallMs) {
    if (this.fetching) return;
    this.fetching = true;
    try {
      const camera = this.player.camera;
      const from = wallMs, to = wallMs + LOOKAHEAD_MS;
      if (Date.now() - this.lastSegFetch > 2000 || !this.segments.some(s => s.start_ms <= from && s.end_ms >= to)) {
        this.segments = await api.recordings(camera, from - 60e3, to + 60e3, 'audio');
        this.lastSegFetch = Date.now();
        // forget segments that have fallen out of range, so the fragment
        // lists below do not accumulate for a whole session
        for (const id of [...this.segCache.keys()]) {
          if (!this.segments.some(s => s.id === id)) this.segCache.delete(id);
        }
      }
      for (const seg of this.segments) {
        if (seg.end_ms < from || seg.start_ms > to) continue;
        let entry = this.segCache.get(seg.id);
        if (!entry) {
          // The whole segment's fragment list, as the video player does.
          // Caching only the fragments under the lookahead window silences
          // playback a few seconds in: a complete segment's entry is never
          // refreshed, so once the window moves past those fragments there is
          // nothing left to schedule and nothing to trigger another fetch.
          entry = { seg, frags: await api.fragments(seg.id), at: Date.now() };
          this.segCache.set(seg.id, entry);
        } else if (!seg.complete && Date.now() - entry.at > 1000) {
          // still being written: append whatever has landed since
          const last = entry.frags[entry.frags.length - 1];
          const since = last ? last.start_ms + last.duration_ms : seg.start_ms;
          const more = await api.fragments(seg.id, since, since + 3600e3);
          entry.frags.push(...more.filter(f => !last || f.seq > last.seq));
          entry.seg = seg;
          entry.at = Date.now();
        }
        const need = entry.frags.filter(f => f.start_ms + f.duration_ms > from && f.start_ms < to && !this.scheduled.has(`${seg.id}/${f.seq}`));
        if (!need.length) continue;
        // fetch contiguous runs in one request each
        let i = 0;
        while (i < need.length) {
          let j = i;
          while (j + 1 < need.length && need[j + 1].seq === need[j].seq + 1) j++;
          const buf = await api.frags(seg.id, need[i].seq, need[j].seq);
          if (!this.anchor) return;
          this.scheduleRun(seg, need.slice(i, j + 1), buf);
          i = j + 1;
        }
      }
    } finally {
      this.fetching = false;
    }
  }

  scheduleRun(seg, frags, buf) {
    const mdats = extractMdats(buf);
    if (mdats.length !== frags.length) { console.warn('audio: mdat/fragment count mismatch', mdats.length, frags.length); }
    const rate = seg.timescale; // PCM sample rate equals the track timescale
    for (let k = 0; k < Math.min(mdats.length, frags.length); k++) {
      const f = frags[k], pcm = mdats[k];
      const n = pcm.byteLength >> 1;
      const ab = this.ctx.createBuffer(1, Math.max(1, n), rate);
      const ch = ab.getChannelData(0);
      const dv = new DataView(pcm.buffer, pcm.byteOffset, pcm.byteLength);
      for (let i = 0; i < n; i++) ch[i] = dv.getInt16(i * 2, false) / 32768;
      const src = this.ctx.createBufferSource();
      src.buffer = ab; src.connect(this.gain);
      const when = this.anchor.ctxTime + (f.start_ms - this.anchor.wallMs) / 1000;
      const now = this.ctx.currentTime;
      if (when < now - 0.02) {
        const skip = now - when;
        if (skip < ab.duration) src.start(now, skip); else continue;
      } else {
        src.start(when);
      }
      src.endWall = f.start_ms + f.duration_ms;
      this.scheduled.set(`${seg.id}/${f.seq}`, src);
    }
  }
}

// Returns the payload of every top-level mdat box in a concatenation of
// fragments (moof+mdat pairs).
function extractMdats(buf) {
  const out = [];
  const u8 = new Uint8Array(buf);
  const dv = new DataView(buf);
  let pos = 0;
  while (pos + 8 <= u8.length) {
    let size = dv.getUint32(pos);
    const type = String.fromCharCode(u8[pos + 4], u8[pos + 5], u8[pos + 6], u8[pos + 7]);
    let hdr = 8;
    if (size === 1) { size = Number(dv.getBigUint64(pos + 8)); hdr = 16; }
    if (size === 0) size = u8.length - pos;
    if (type === 'mdat') out.push(u8.subarray(pos + hdr, pos + size));
    pos += size;
  }
  return out;
}
