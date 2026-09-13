import { api } from './api.js';
import { Player } from './player.js';
import { Timeline, eventColor } from './timeline.js';
import { AudioPlayer } from './audio.js';
import { VideoZoom } from './videozoom.js';

const $ = (id) => document.getElementById(id);
const fmtTime = (ms) => new Date(ms).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' });
const fmtDateTime = (ms) => new Date(ms).toLocaleString([], { weekday: 'short', day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit', second: '2-digit' });
const dayStart = (d) => { const x = new Date(d); x.setHours(0, 0, 0, 0); return x.getTime(); };
const isoDate = (ms) => { const d = new Date(ms); return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`; };

const state = {
  cameras: [], camera: null,
  day: dayStart(Date.now()),
  segments: [], events: [],
  filter: '',
  playhead: null,
  currentEventId: null,
  steppedEventId: null,   // the event we last navigated to, for n/p stepping
  allCams: false,   // timeline shows every camera, not just the selected one
  camFilter: '',    // event pane: '' for every camera, or one camera name
};

const video = $('video');
const timeline = new Timeline($('timeline'), {
  onSeek: async (ms, camera) => {
    if (camera && camera !== state.camera) await selectCamera(camera, { keepPosition: false });
    await seekTo(ms);
  },
  onHover: showTooltip,
});
const player = new Player(video, {
  onTime: (ms) => { state.playhead = ms; $('clock').textContent = fmtDateTime(ms); timeline.live = player.live; timeline.setPlayhead(ms); audio.tick(ms); highlightCurrentEvent(); },
  onNotice: (msg) => { const n = $('notice'); n.hidden = !msg; n.textContent = msg || ''; },
  onState: () => { $('playpause').innerHTML = video.paused ? '&#9654;' : '&#10074;&#10074;'; },
});

// ---- data loading ----------------------------------------------------

async function loadCameras() {
  state.cameras = await api.cameras();
  const tabs = $('cameras');
  tabs.innerHTML = '';
  for (const c of state.cameras) {
    const b = document.createElement('button');
    b.textContent = c.display || c.name;   // label, editable in the config
    b.dataset.camera = c.name;             // identity, used in links and queries
    b.className = c.name === state.camera ? 'active' : '';
    b.onclick = () => selectCamera(c.name);
    tabs.appendChild(b);
  }
  const sel = $('camFilter');
  const want = ['', ...state.cameras.map(c => c.name)].join(',');
  if (sel.dataset.built !== want) {
    sel.dataset.built = want;
    sel.innerHTML = '<option value="">all cameras</option>' +
      state.cameras.map(c => `<option value="${c.name}">${c.display || c.name}</option>`).join('');
    sel.value = state.camFilter;
  }
  renderStatus();
}

function renderStatus() {
  const c = state.cameras.find(c => c.name === state.camera);
  if (!c) return;
  const rec = c.recorder || {}, ev = c.events || {};
  const bitrate = rec.bytes ? '' : '';
  $('status').innerHTML =
    `<span class="dot ${rec.connected ? 'ok' : 'bad'}"></span>rec ${rec.connected ? `${rec.width}×${rec.height} ${rec.codec}` : (rec.last_error || 'off')} ` +
    `&nbsp; <span class="dot ${ev.connected ? 'ok' : 'bad'}"></span>events ${ev.connected ? `ok (clock ${ev.camera_clock_offset_s >= 0 ? '+' : ''}${(ev.camera_clock_offset_s || 0).toFixed(1)}s)` : (ev.last_error || 'off')}${bitrate}`;
}

async function loadDay() {
  if (!state.camera) return;
  const from = state.day, to = state.day + 24 * 3600e3;

  // The event pane always follows the selected camera; the timeline may show
  // every camera, so they can be compared without switching back and forth.
  // The event pane always covers every camera, so events are fetched for all
  // of them; recordings are only needed for the rows the timeline draws.
  const all = state.cameras.map(c => c.name);
  const onTimeline = state.allCams ? all : [state.camera];
  const loaded = await Promise.all(all.map(async (name) => {
    const [segments, events] = await Promise.all([
      onTimeline.includes(name) ? api.recordings(name, from, to) : Promise.resolve([]),
      api.events(name, from, to),
    ]);
    return { name, segments, events };
  }));

  state.segments = (loaded.find(r => r.name === state.camera) || {}).segments || [];
  state.events = loaded.flatMap(r => r.events);

  timeline.currentCamera = state.camera;
  timeline.setRows(loaded.filter(r => onTimeline.includes(r.name)).map(r => ({
    camera: r.name,
    display: cameraLabel(r.name),
    segments: r.segments,
    events: r.events.filter(ev => displayed(ev) && (!state.filter || (ev.target || '').split(',').includes(state.filter))),
  })));
  renderEvents();
}

// Smart-rule events are recorded but not displayed: they duplicate the motion
// events, whose thumbnails we generate ourselves from the recording.
const SMART_TYPES = ['fielddetection', 'linedetection', 'regionentrance', 'regionexiting'];
const displayed = (ev) => ev.type !== 'videoloss' && !SMART_TYPES.includes(ev.type);

function visibleEvents() {
  return state.events.filter(ev => {
    if (!displayed(ev)) return false;
    if (state.camFilter && ev.camera !== state.camFilter) return false;
    if (!state.filter) return true;
    // target is a comma-separated class list, e.g. "human,animal"
    return (ev.target || '').split(',').includes(state.filter);
  });
}

const cameraLabel = (name) => {
  const c = state.cameras.find(c => c.name === name);
  return (c && c.display) || name;
};

const parseDetail = (ev) => { try { return JSON.parse(ev.detail || '{}'); } catch (e) { return {}; } };

// Rows are reused across refreshes: rebuilding the list would reset its
// scroll position and reload every thumbnail. Each event keeps its element,
// which is only rewritten when that event's own content changes.
const eventRows = new Map(); // event id -> { el, sig }

const rowSig = (ev) => {
  const d = parseDetail(ev);
  return [ev.camera, ev.end_ms, ev.target, ev.snapshot, d.zoom || '', (d.pics || []).length].join('|');
};

function fillRow(el, ev, eager) {
  el.dataset.id = ev.id;
  const tags = (ev.target || '').split(',').filter(Boolean).map(t => `<span class="tag ${t}">${t}</span>`).join('')
    || '<span class="tag">unclassified</span>';
  const sub = subtitle(ev);
  el.innerHTML = thumbHTML(ev, eager ? 'eager' : 'lazy') +
    `<div class="meta"><div class="time">${fmtTime(ev.start_ms)}</div>` +
    `<div class="cam">${cameraLabel(ev.camera)}</div>` +
    (sub ? `<div class="type">${sub}</div>` : '') +
    `<div>${tags}</div></div>`;
  el.onclick = () => goToEvent(ev);
  const th = el.querySelector('.thumb');
  if (th) th.onclick = (e) => { e.stopPropagation(); openLightbox(ev); };
}

function renderEvents() {
  const list = $('eventlist');
  const evs = visibleEvents().slice().sort((a, b) => b.start_ms - a.start_ms);

  if (!evs.length) {
    if (!list.firstElementChild || !list.firstElementChild.classList.contains('empty')) {
      list.innerHTML = '<div class="empty">No events on this day</div>';
    }
    eventRows.clear();
    return;
  }
  const placeholder = list.querySelector('.empty');
  if (placeholder) placeholder.remove();

  // Walk the wanted order, creating, updating and moving only what differs.
  let prev = null;
  const wanted = new Set();
  evs.forEach((ev, i) => {
    wanted.add(ev.id);
    let row = eventRows.get(ev.id);
    if (!row) {
      const el = document.createElement('div');
      el.className = 'event';
      row = { el, sig: null };
      eventRows.set(ev.id, row);
    }
    const sig = rowSig(ev);
    if (row.sig !== sig) {
      fillRow(row.el, ev, i < 30);
      row.sig = sig;
      // className carries the target class, so reapply the current marker
      row.el.className = 'event ' + (ev.target || '').split(',')[0] +
        (ev.id === state.currentEventId ? ' current' : '');
    }
    const at = prev ? prev.nextElementSibling : list.firstElementChild;
    if (at !== row.el) list.insertBefore(row.el, at);
    prev = row.el;
  });

  for (const [id, row] of eventRows) {
    if (!wanted.has(id)) {
      row.el.remove();
      eventRows.delete(id);
    }
  }
  highlightCurrentEvent();
}

// Every picture the camera sent, flattened across the visible events, newest
// first. The camera sends one per post, so a single event can have several.
function pictureList() {
  const out = [];
  for (const ev of visibleEvents()) {
    const d = parseDetail(ev);
    const pics = (d.pics || []).length ? d.pics.slice() : (ev.snapshot ? [{ t: ev.start_ms, path: ev.snapshot }] : []);
    if (d.zoom) pics.unshift({ t: ev.start_ms, path: d.zoom, zoom: true });
    pics.forEach((p, i) => out.push({ ev, pic: p, index: i, count: pics.length }));
  }
  // Newest event first, but pictures within an event in the order they were
  // taken, so stepping forward walks an event through time.
  return out.sort((a, b) => (b.ev.start_ms - a.ev.start_ms) || (a.index - b.index));
}

let lightboxAt = null; // { ev, pic, index, count, rect }
function openLightbox(ev, picIndex = 0) {
  const list = pictureList();
  const i = list.findIndex(p => p.ev.id === ev.id && p.index === picIndex);
  showLightbox(i >= 0 ? list[i] : null, ev);
}
function showLightbox(item, fallbackEv) {
  lightboxAt = item;
  const ev = item ? item.ev : fallbackEv;
  if (!ev) return;
  $('lightboxImg').innerHTML = item ? picHTML(ev, item.pic) : thumbHTML(ev);
  const dur = ev.end_ms ? `${Math.max(1, Math.round((ev.end_ms - ev.start_ms) / 1000))} s` : 'active';
  const cls = ev.target;
  const which = item && item.count > 1
    ? (item.pic.zoom ? ' · zoomed from recording' : ` · picture ${item.index + (parseDetail(ev).zoom ? 0 : 1)}/${item.count - (parseDetail(ev).zoom ? 1 : 0)}`)
    : '';
  const when = item && item.pic.t ? fmtDateTime(item.pic.t) : fmtDateTime(ev.start_ms);
  const type = isMotion(ev) ? '' : ` · ${prettyType(ev.type)}`;
  $('lightboxMeta').textContent = `${when}${type}${cls ? ' · ' + cls : ''} · ${dur}${which}`;
  renderStrip(item);
  $('lightbox').hidden = false;
}

// Thumbnails of every picture in the event being viewed, so the other
// pictures of a detection are visible rather than merely reachable.
function renderStrip(item) {
  const strip = $('lightboxStrip');
  if (!item || item.count < 2) { strip.hidden = true; strip.innerHTML = ''; return; }
  const pics = pictureList().filter(p => p.ev.id === item.ev.id);
  strip.innerHTML = pics.map(p =>
    `<img src="/snapshots/${p.pic.path.replace(/^snapshots\//, '')}" data-i="${p.index}" class="${p.index === item.index ? 'current' : ''}" alt="">`).join('');
  strip.hidden = false;
  for (const img of strip.children) {
    img.onclick = () => openLightbox(item.ev, Number(img.dataset.i));
  }
}
function lightboxStep(dir) {
  if (!lightboxAt) return;
  const list = pictureList();
  const i = list.findIndex(p => p.ev.id === lightboxAt.ev.id && p.index === lightboxAt.index);
  const next = list[i + dir];
  if (next) showLightbox(next);
}
$('lightboxClose').onclick = () => { $('lightbox').hidden = true; lightboxAt = null; };
$('lightbox').onclick = (e) => { if (e.target === $('lightbox')) $('lightboxClose').click(); };
$('lightboxPrev').onclick = () => lightboxStep(-1);
$('lightboxNext').onclick = () => lightboxStep(1);
$('lightboxJump').onclick = () => {
  if (!lightboxAt) return;
  // jump to the moment of this picture, not just the start of the event
  goToEvent(lightboxAt.ev, lightboxAt.pic.t || lightboxAt.ev.start_ms);
  $('lightboxClose').click();
};

// Snapshot with the first target rectangle of the event drawn over it as a
// positioned element (coordinates are normalised, so this works at any size).
// One detection picture. The camera draws its own target box into the image,
// so we deliberately don't overlay another.
function picHTML(ev, pic) {
  return `<span class="thumb"><img src="/snapshots/${pic.path.replace(/^snapshots\//, '')}" alt=""></span>`;
}

function thumbHTML(ev, loading = 'eager') {
  const d = parseDetail(ev);
  // the zoomed crop is cut from the recording at full resolution; fall back
  // to the camera's own wide alarm picture until it has been generated
  const src = d.zoom || ev.snapshot;
  if (!src) return '<div class="noimg">no snapshot</div>';
  const n = (d.pics || []).length;
  const badge = n > 1 ? `<span class="piccount">${n}</span>` : '';
  const title = n > 1 ? `Click to browse ${n} pictures` : 'Click to enlarge';
  return `<span class="thumb" title="${title}"><img loading="${loading}" src="/snapshots/${src.replace(/^snapshots\//, '')}" alt="">${badge}</span>`;
}

// Tiles are small, so they carry only what distinguishes one event from
// another: the camera, the class and the time. Duration lives in the lightbox
// where there is room, and the picture count is already on the thumbnail as a
// badge. Anything that is not a motion event (tamper, scene change) still
// names itself, since that is genuinely unusual.
function subtitle(ev) {
  const bits = [];
  if (!isMotion(ev)) bits.push(prettyType(ev.type));
  if (!ev.end_ms) bits.push('active');
  return bits.join(' · ');
}

const isMotion = (ev) => ev.type === 'vmd' || ev.type === 'motiondetection';

const TYPE_NAMES = { vmd: 'Motion', motiondetection: 'Motion', scenechangedetection: 'Scene change', tamperdetection: 'Tamper', shelteralarm: 'Tamper', defocus: 'Defocus' };
const prettyType = (t) => TYPE_NAMES[t] || t;

function highlightCurrentEvent() {
  if (state.playhead == null) return;
  const cur = state.events.find(ev => state.playhead >= ev.start_ms - 3000 && state.playhead <= (ev.end_ms || Date.now()));
  const id = cur ? cur.id : null;
  if (id === state.currentEventId) return;
  state.currentEventId = id;
  // Mark the event under the playhead, but never scroll the list to it:
  // that would fight anyone browsing while playback runs.
  for (const row of eventRows.values()) {
    row.el.classList.toggle('current', Number(row.el.dataset.id) === id);
  }
}

function showTooltip(h) {
  const tip = $('tooltip');
  if (!h) { tip.hidden = true; return; }
  tip.hidden = false;
  let html = `<div>${fmtDateTime(h.ms)}</div>`;
  if (h.event) {
    const ev = h.event;
    const cam = h.camera && h.camera !== state.camera
      ? `<div style="color:var(--muted)">${(state.cameras.find(c => c.name === h.camera) || {}).display || h.camera}</div>` : '';
    html += cam + `<div style="color:${eventColor(ev)}">${prettyType(ev.type)} ${ev.target || ''} · ${fmtTime(ev.start_ms)}${ev.end_ms ? '–' + fmtTime(ev.end_ms) : ''}</div>`;
    if (ev.snapshot) html += thumbHTML(ev);
  }
  tip.innerHTML = html;
  // The image reserves its height via aspect-ratio in CSS, so offsetHeight is
  // correct even before it loads.
  const w = tip.offsetWidth, hgt = tip.offsetHeight;
  const x = Math.max(4, Math.min(h.clientX + 12, window.innerWidth - w - 8));
  let y = h.clientY - hgt - 12;
  if (y < 4) y = h.clientY + 16;            // no room above the cursor: go below
  y = Math.max(4, Math.min(y, window.innerHeight - hgt - 8));
  tip.style.left = x + 'px'; tip.style.top = y + 'px';
}

// ---- actions -----------------------------------------------------------

async function selectCamera(name, { keepPosition = true } = {}) {
  if (state.camera === name) return;
  // Carry the viewing position across, so switching cameras shows the same
  // moment from another angle rather than dumping you back at the start.
  const wasLive = player.live;
  const at = state.playhead;

  eventRows.clear();
  $('eventlist').innerHTML = '';
  videoZoom.reset();   // a zoom is framed for one camera's view
  state.camera = name;
  player.setCamera(name);
  for (const b of $('cameras').children) b.classList.toggle('active', b.dataset.camera === name);
  await loadDay();
  renderStatus();

  if (!keepPosition) return;
  if (wasLive) await goLive();
  else if (at != null) await seekTo(at, { reveal: true });
  else updateHash();
}

function setDay(ms) {
  if (dayStart(ms) !== state.day) { eventRows.clear(); $('eventlist').innerHTML = ''; }
  state.day = dayStart(ms);
  $('date').value = isoDate(state.day);
  const now = Date.now();
  if (state.day === dayStart(now)) {
    // today: show the recent past rather than a mostly empty day
    timeline.setView(Math.max(state.day, now - 4 * 3600e3), now + 15 * 60e3);
  } else {
    timeline.setView(state.day, state.day + 24 * 3600e3);
  }
  loadDay();
}

function zoomTimeline(factor) {
  const center = state.playhead != null && state.playhead >= timeline.start && state.playhead <= timeline.end
    ? state.playhead : (timeline.start + timeline.end) / 2;
  const span = (timeline.end - timeline.start) * factor;
  timeline.setView(center - span / 2, center + span / 2);
}

// Every route to an event goes through here: the pane covers all cameras, so
// jumping to one must bring its camera with it.
async function goToEvent(ev, at) {
  if (ev.camera && ev.camera !== state.camera) await selectCamera(ev.camera, { keepPosition: false });
  await seekTo((at != null ? at : ev.start_ms) - 3000, { reveal: true });
  state.steppedEventId = ev.id;
}

// reveal: scroll the timeline to show the target. Used when jumping to an
// event, which may be outside the part of the timeline being looked at.
async function seekTo(ms, { reveal = false } = {}) {
  ms = Math.round(ms);
  state.steppedEventId = null;   // goToEvent sets it again; other seeks clear it
  $('live').classList.remove('on');
  if (dayStart(ms) !== state.day) setDay(ms);
  if (reveal) timeline.reveal(ms);
  await player.seek(ms);
  updateHash();
}

async function goLive() {
  $('live').classList.add('on');
  if (dayStart(Date.now()) !== state.day) setDay(Date.now());
  timeline.reveal(Date.now());
  await player.liveSeek();
  updateHash();
}

// Stepping walks the list by position, not by clock. Arriving at an event
// puts the playhead a few seconds *before* it starts, so stepping by time
// would find the same event again and again.
function stepEvent(dir) {
  const evs = visibleEvents().slice().sort((a, b) => a.start_ms - b.start_ms);
  if (!evs.length) return;

  const t = state.playhead;
  const at = state.steppedEventId != null ? evs.findIndex(e => e.id === state.steppedEventId) : -1;
  // Once playback has run well past the event we stepped to, the playhead is
  // the better guide again.
  const stillThere = at >= 0 && t != null &&
    t >= evs[at].start_ms - 10e3 && t <= (evs[at].end_ms || evs[at].start_ms) + 10e3;

  const ev = stillThere
    ? evs[at + dir]
    // Fallback after a manual seek: nearest event either side of the
    // playhead, skipping only one we are essentially sitting on.
    : (dir > 0 ? evs.find(e => e.start_ms > (t || Date.now()) + 200)
               : [...evs].reverse().find(e => e.start_ms < (t || Date.now()) - 200));
  if (ev) goToEvent(ev);
}

// The address bar records where you chose to be, so it is updated on
// deliberate navigation only -- never from playback, which would rewrite it
// several times a second and make the URL impossible to copy.
function updateHash() {
  if (!state.camera) return;
  const h = player.live || state.playhead == null
    ? `#cam=${encodeURIComponent(state.camera)}&live=1`
    : `#cam=${encodeURIComponent(state.camera)}&t=${Math.round(state.playhead)}`;
  if (location.hash !== h) history.replaceState(null, '', h);
}

// ---- wiring ------------------------------------------------------------

$('playpause').onclick = () => { if (!player.hasSource()) return goLive(); video.paused ? player.play() : player.pause(); };
$('back10').onclick = () => state.playhead != null && seekTo(state.playhead - 10e3);
$('fwd10').onclick = () => state.playhead != null && seekTo(state.playhead + 10e3);
$('rate').onchange = (e) => player.setRate(Number(e.target.value));
$('live').onclick = goLive;
$('prevEvent').onclick = () => stepEvent(-1);
$('nextEvent').onclick = () => stepEvent(1);
$('filter').onchange = (e) => { state.filter = e.target.value; loadDay(); };
$('camFilter').onchange = (e) => { state.camFilter = e.target.value; renderEvents(); };
const videoZoom = new VideoZoom(document.querySelector('.video-wrap'), video, {
  onChange: (z) => {
    const b = $('zoomReset');
    b.hidden = z === 1;
    b.textContent = `${z.toFixed(1)}\u00d7`;
  },
});
$('zoomReset').onclick = () => videoZoom.reset();

const audio = new AudioPlayer(player);
$('audio').onchange = (e) => audio.setEnabled(e.target.checked);
video.addEventListener('seeking', () => audio.flush());
video.addEventListener('pause', () => audio.flush());
$('prevDay').onclick = () => setDay(state.day - 12 * 3600e3);
$('nextDay').onclick = () => setDay(state.day + 36 * 3600e3);
$('today').onclick = () => setDay(Date.now());
$('fitDay').onclick = () => timeline.setView(state.day, state.day + 24 * 3600e3);
$('allCams').onchange = (e) => { state.allCams = e.target.checked; loadDay(); };
$('zoomIn').onclick = () => zoomTimeline(0.5);
$('zoomOut').onclick = () => zoomTimeline(2);
$('date').onchange = (e) => { const [y, m, d] = e.target.value.split('-').map(Number); if (y) setDay(new Date(y, m - 1, d).getTime()); };
document.addEventListener('keydown', (e) => {
  if (e.target.tagName === 'INPUT' || e.target.tagName === 'SELECT') return;
  if (!$('lightbox').hidden) {
    if (e.code === 'Escape') $('lightboxClose').click();
    else if (e.code === 'ArrowLeft') lightboxStep(-1);
    else if (e.code === 'ArrowRight') lightboxStep(1);
    else if (e.code === 'Enter') $('lightboxJump').click();
    return;
  }
  const step = e.shiftKey ? 60e3 : 10e3;
  if (e.code === 'Space') { e.preventDefault(); $('playpause').click(); }
  else if (e.code === 'ArrowLeft') seekTo((state.playhead || Date.now()) - step);
  else if (e.code === 'ArrowRight') seekTo((state.playhead || Date.now()) + step);
  else if (e.key === 'l' || e.key === 'L') goLive();
  else if (e.key === 'n') stepEvent(1);
  else if (e.key === 'p') stepEvent(-1);
});

window.addEventListener('error', (e) => { const n = $('notice'); n.hidden = false; n.textContent = `Error: ${e.message}`; });
window.addEventListener('unhandledrejection', (e) => { const n = $('notice'); n.hidden = false; n.textContent = `Error: ${e.reason && e.reason.message || e.reason}`; });

(async () => {
  await loadCameras();
  const params = new URLSearchParams(location.hash.slice(1));
  const cam = params.get('cam') && state.cameras.some(c => c.name === params.get('cam')) ? params.get('cam') : (state.cameras[0] && state.cameras[0].name);
  if (!cam) { $('notice').hidden = false; $('notice').textContent = 'No cameras configured'; return; }
  const t = Number(params.get('t'));
  setDay(t || Date.now());
  await selectCamera(cam, { keepPosition: false });
  if (t && !params.get('live')) await seekTo(t, { reveal: true }); else await goLive();
  setInterval(async () => {
    await loadCameras().catch(() => {});
    if (state.day === dayStart(Date.now())) await loadDay().catch(() => {});
  }, 5000);
})();
