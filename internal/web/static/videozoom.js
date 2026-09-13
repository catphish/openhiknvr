// Zoom and pan the playing video.
//
// The camera sends 3840x2160 but the element displays it around a quarter of
// that, so the detail is already decoded and simply scaled down. A CSS
// transform scales from the decoded frame, which means zooming in recovers
// real detail for free: no decoding, no server round-trip, no extra storage.

const MAX_ZOOM = 8;
const WHEEL_RATE = 0.0015;

export class VideoZoom {
  constructor(wrap, video, { onChange } = {}) {
    this.wrap = wrap; this.video = video; this.onChange = onChange || (() => {});
    this.z = 1; this.tx = 0; this.ty = 0;
    this.video.style.transformOrigin = '0 0';
    this.bind();
  }

  get box() { return this.wrap.getBoundingClientRect(); }

  // Keep the picture covering the frame: no panning off into empty space.
  clamp() {
    const b = this.box;
    this.tx = Math.min(0, Math.max(b.width - b.width * this.z, this.tx));
    this.ty = Math.min(0, Math.max(b.height - b.height * this.z, this.ty));
  }

  apply() {
    this.clamp();
    this.video.style.transform = this.z === 1 ? '' : `translate(${this.tx}px, ${this.ty}px) scale(${this.z})`;
    this.wrap.classList.toggle('zoomed', this.z !== 1);
    this.onChange(this.z);
  }

  // Zoom about a point so whatever is under the cursor stays under it.
  zoomAt(clientX, clientY, factor) {
    const b = this.box;
    const cx = clientX - b.left, cy = clientY - b.top;
    const z = Math.min(MAX_ZOOM, Math.max(1, this.z * factor));
    if (z === this.z) return;
    this.tx = cx - (cx - this.tx) * (z / this.z);
    this.ty = cy - (cy - this.ty) * (z / this.z);
    this.z = z;
    if (this.z === 1) { this.tx = 0; this.ty = 0; }
    this.apply();
  }

  reset() { this.z = 1; this.tx = 0; this.ty = 0; this.apply(); }

  bind() {
    this.wrap.addEventListener('wheel', (e) => {
      e.preventDefault();
      this.zoomAt(e.clientX, e.clientY, Math.exp(-e.deltaY * WHEEL_RATE));
    }, { passive: false });

    let drag = null;
    this.wrap.addEventListener('pointerdown', (e) => {
      if (this.z === 1) return;
      drag = { x: e.clientX, y: e.clientY };
      this.wrap.setPointerCapture(e.pointerId);
      this.wrap.classList.add('panning');
    });
    this.wrap.addEventListener('pointermove', (e) => {
      if (!drag) return;
      this.tx += e.clientX - drag.x;
      this.ty += e.clientY - drag.y;
      drag = { x: e.clientX, y: e.clientY };
      this.apply();
    });
    const end = () => { drag = null; this.wrap.classList.remove('panning'); };
    this.wrap.addEventListener('pointerup', end);
    this.wrap.addEventListener('pointercancel', end);

    this.wrap.addEventListener('dblclick', () => this.reset());
    // The transform is in element pixels, so a resize invalidates the pan.
    new ResizeObserver(() => this.apply()).observe(this.wrap);
  }
}
