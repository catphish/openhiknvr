// Canvas timeline: recording coverage, event markers, playhead. Zoom with the
// wheel, pan by dragging, click to seek.

const TICKS = [1e3, 2e3, 5e3, 10e3, 15e3, 30e3, 60e3, 2 * 60e3, 5 * 60e3, 10 * 60e3, 15 * 60e3, 30 * 60e3,
  3600e3, 2 * 3600e3, 3 * 3600e3, 6 * 3600e3, 12 * 3600e3, 24 * 3600e3];
const MIN_SPAN = 20e3, MAX_SPAN = 7 * 24 * 3600e3;

export const eventColor = (ev) => {
  const t = ev.target || '';
  if (t.includes('human')) return 'var(--human)';
  if (t.includes('vehicle')) return 'var(--vehicle)';
  if (t.includes('animal')) return 'var(--animal)';
  return 'var(--other)';
};

export class Timeline {
  constructor(canvas, { onSeek, onHover }) {
    this.c = canvas; this.ctx = canvas.getContext('2d');
    this.onSeek = onSeek; this.onHover = onHover;
    this.start = Date.now() - 3600e3; this.end = Date.now();
    this.segments = []; this.events = []; this.playhead = null; this.live = false;
    this.hoverX = null;
    this.dpr = window.devicePixelRatio || 1;
    this.bindEvents();
    new ResizeObserver(() => this.resize()).observe(canvas);
    this.resize();
  }

  setView(start, end) {
    const span = Math.min(MAX_SPAN, Math.max(MIN_SPAN, end - start));
    this.start = start; this.end = start + span; this.render();
  }
  setData({ segments, events }) {
    if (segments) this.segments = segments;
    if (events) this.events = events;
    this.render();
  }
  // Routine playback updates never move the view: panning and zooming the
  // timeline is exploration, and the playhead is free to scroll off-screen.
  setPlayhead(ms) {
    this.playhead = ms;
    this.render();
  }

  // Bring a time into view, for explicit navigation (jumping to an event).
  // Leaves the view alone when the time is already comfortably visible, so
  // clicking a visible event doesn't shift everything.
  reveal(ms) {
    if (ms == null) return;
    const span = this.end - this.start;
    const margin = span * 0.05;
    if (ms >= this.start + margin && ms <= this.end - margin) return;
    this.setView(ms - span * 0.5, ms + span * 0.5);
  }

  xOf(ms) { return (ms - this.start) / (this.end - this.start) * this.w; }
  msOf(x) { return this.start + x / this.w * (this.end - this.start); }

  resize() {
    const r = this.c.getBoundingClientRect();
    this.w = Math.max(10, r.width); this.h = Math.max(10, r.height);
    this.c.width = this.w * this.dpr; this.c.height = this.h * this.dpr;
    this.ctx.setTransform(this.dpr, 0, 0, this.dpr, 0, 0);
    this.render();
  }

  bindEvents() {
    const c = this.c;
    let drag = null;
    c.addEventListener('pointerdown', e => {
      drag = { x0: e.clientX, start0: this.start, end0: this.end, moved: false };
      c.setPointerCapture(e.pointerId);
    });
    c.addEventListener('pointermove', e => {
      const rect = c.getBoundingClientRect();
      const x = e.clientX - rect.left;
      if (drag) {
        const dx = e.clientX - drag.x0;
        if (Math.abs(dx) > 3) drag.moved = true;
        if (drag.moved) {
          const span = drag.end0 - drag.start0;
          const shift = -dx / this.w * span;
          this.start = drag.start0 + shift; this.end = drag.end0 + shift;
          this.render();
        }
      }
      this.hoverX = x;
      this.onHover && this.onHover({ ms: this.msOf(x), event: this.eventAt(x, e.clientY - rect.top), clientX: e.clientX, clientY: e.clientY });
      this.render();
    });
    c.addEventListener('pointerup', e => {
      if (drag && !drag.moved) {
        const rect = c.getBoundingClientRect();
        this.onSeek && this.onSeek(this.msOf(e.clientX - rect.left));
      }
      drag = null;
    });
    c.addEventListener('pointerleave', () => { this.hoverX = null; this.onHover && this.onHover(null); this.render(); });
    c.addEventListener('wheel', e => {
      e.preventDefault();
      const rect = c.getBoundingClientRect();
      const x = e.clientX - rect.left;
      const anchor = this.msOf(x);
      const factor = Math.exp(e.deltaY * 0.0015);
      let span = Math.min(MAX_SPAN, Math.max(MIN_SPAN, (this.end - this.start) * factor));
      const frac = x / this.w;
      this.start = anchor - span * frac; this.end = this.start + span;
      this.render();
    }, { passive: false });
  }

  // lanes
  get laneRuler() { return { y: 0, h: 22 }; }
  get laneCoverage() { return { y: 26, h: 16 }; }
  get laneEvents() { return { y: 48, h: 34 }; }

  eventAt(x, y) {
    const lane = this.laneEvents;
    if (y < lane.y || y > lane.y + lane.h) return null;
    let best = null, bestD = 6;
    for (const ev of this.events) {
      const x0 = this.xOf(ev.start_ms), x1 = Math.max(x0 + 3, this.xOf(ev.end_ms || Date.now()));
      const d = x < x0 ? x0 - x : x > x1 ? x - x1 : 0;
      if (d < bestD) { bestD = d; best = ev; }
    }
    return best;
  }

  render() {
    const { ctx, w, h } = this;
    if (!ctx) return;
    const css = getComputedStyle(document.documentElement);
    const col = v => v.startsWith('var(') ? css.getPropertyValue(v.slice(4, -1)).trim() : v;
    ctx.clearRect(0, 0, w, h);
    const span = this.end - this.start;

    // ruler
    const pxPerMs = w / span;
    const tick = TICKS.find(t => t * pxPerMs >= 90) || TICKS[TICKS.length - 1];
    const tz = new Date().getTimezoneOffset() * 60e3;
    let t = Math.floor((this.start - tz) / tick) * tick + tz;
    ctx.font = '11px system-ui, sans-serif'; ctx.textBaseline = 'top';
    for (; t < this.end; t += tick) {
      const x = this.xOf(t);
      ctx.strokeStyle = '#2c313c'; ctx.beginPath(); ctx.moveTo(x, 16); ctx.lineTo(x, h); ctx.stroke();
      const d = new Date(t);
      let label = d.toLocaleTimeString([], tick < 60e3 ? { hour: '2-digit', minute: '2-digit', second: '2-digit' } : { hour: '2-digit', minute: '2-digit' });
      if (d.getHours() === 0 && d.getMinutes() === 0 && d.getSeconds() === 0 && tick >= 60e3) label = d.toLocaleDateString([], { weekday: 'short', day: 'numeric', month: 'short' });
      ctx.fillStyle = '#8a90a0'; ctx.fillText(label, x + 3, 3);
    }
    // minor ticks
    const minor = TICKS[Math.max(0, TICKS.indexOf(tick) - 2)];
    if (minor * pxPerMs > 6) {
      ctx.strokeStyle = '#22262f';
      for (let m = Math.floor((this.start - tz) / minor) * minor + tz; m < this.end; m += minor) {
        const x = this.xOf(m); ctx.beginPath(); ctx.moveTo(x, 18); ctx.lineTo(x, 22); ctx.stroke();
      }
    }

    // coverage
    const lc = this.laneCoverage;
    ctx.fillStyle = '#12161d'; ctx.fillRect(0, lc.y, w, lc.h);
    ctx.fillStyle = col('var(--coverage)');
    for (const s of this.segments) {
      const x0 = Math.max(0, this.xOf(s.start_ms)), x1 = Math.min(w, this.xOf(s.end_ms));
      if (x1 > x0) ctx.fillRect(x0, lc.y, Math.max(1, x1 - x0), lc.h);
    }

    // events
    const le = this.laneEvents;
    ctx.fillStyle = '#12161d'; ctx.fillRect(0, le.y, w, le.h);
    for (const ev of this.events) {
      const x0 = this.xOf(ev.start_ms), x1 = this.xOf(ev.end_ms || Date.now());
      if (x1 < 0 || x0 > w) continue;
      ctx.fillStyle = col(eventColor(ev));
      ctx.fillRect(Math.max(-1, x0), le.y + 3, Math.max(3, x1 - x0), le.h - 6);
    }
    ctx.fillStyle = '#5a6070'; ctx.font = '10px system-ui, sans-serif';
    ctx.fillText('rec', 3, lc.y + 3); ctx.fillText('events', 3, le.y + 12);

    // now marker
    const nowX = this.xOf(Date.now());
    if (nowX >= 0 && nowX <= w) {
      ctx.fillStyle = '#ffffff10'; ctx.fillRect(nowX, 16, w - nowX, h - 16);
    }

    // hover
    if (this.hoverX != null) {
      ctx.strokeStyle = '#ffffff60'; ctx.beginPath(); ctx.moveTo(this.hoverX, 16); ctx.lineTo(this.hoverX, h); ctx.stroke();
    }
    // playhead
    if (this.playhead != null) {
      const x = this.xOf(this.playhead);
      ctx.strokeStyle = this.live ? col('var(--live)') : col('var(--accent)'); ctx.lineWidth = 2;
      ctx.beginPath(); ctx.moveTo(x, 14); ctx.lineTo(x, h); ctx.stroke(); ctx.lineWidth = 1;
      ctx.fillStyle = ctx.strokeStyle; ctx.beginPath(); ctx.moveTo(x - 5, 14); ctx.lineTo(x + 5, 14); ctx.lineTo(x, 20); ctx.fill();
    }
  }
}
