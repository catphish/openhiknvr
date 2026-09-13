import { api } from './api.js';
import { Player } from './player.js';
import { Timeline, eventColor } from './timeline.js';
import { AudioPlayer } from './audio.js';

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
};

const video = $('video');
const timeline = new Timeline($('timeline'), { onSeek: (ms) => seekTo(ms), onHover: showTooltip });
const player = new Player(video, {
  onTime: (ms) => { state.playhead = ms; $('clock').textContent = fmtDateTime(ms); timeline.live = player.live; timeline.setPlayhead(ms); audio.tick(ms); highlightCurrentEvent(); updateHash(); },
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
    b.textContent = c.name;
    b.className = c.name === state.camera ? 'active' : '';
    b.onclick = () => selectCamera(c.name);
    tabs.appendChild(b);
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
  const [segments, events] = await Promise.all([api.recordings(state.camera, from, to), api.events(state.camera, from, to)]);
  state.segments = segments; state.events = events;
  timeline.setData({ segments, events: visibleEvents() });
  renderEvents();
}

function visibleEvents() {
  return state.events.filter(ev => {
    if (ev.type === 'videoloss') return false;
    switch (state.filter) {
      case 'human': case 'vehicle': return (ev.target || '').includes(state.filter);
      default: return true;
    }
  });
}

function renderEvents() {
  const list = $('eventlist');
  const evs = visibleEvents().slice().sort((a, b) => b.start_ms - a.start_ms);
  list.innerHTML = '';
  if (!evs.length) { list.innerHTML = '<div class="empty">No events on this day</div>'; return; }
  evs.forEach((ev, i) => {
    const el = document.createElement('div');
    el.className = 'event ' + (ev.target || '').split(',')[0];
    el.dataset.id = ev.id;
    const tags = (ev.target || '').split(',').filter(Boolean).map(t => `<span class="tag ${t}">${t}</span>`).join('')
      || '<span class="tag">unclassified</span>';
    el.innerHTML = thumbHTML(ev, i < 30 ? 'eager' : 'lazy') +
      `<div class="meta"><div class="time">${fmtTime(ev.start_ms)}</div><div class="type">${subtitle(ev)}</div><div>${tags}</div></div>`;
    el.onclick = () => seekTo(ev.start_ms - 3000, { reveal: true });
    const th = el.querySelector('.thumb');
    if (th) th.onclick = (e) => { e.stopPropagation(); openLightbox(ev); };
    list.appendChild(el);
  });
  highlightCurrentEvent();
}

// ---- lightbox ----------------------------------------------------------

const parseDetail = (ev) => { try { return JSON.parse(ev.detail || '{}'); } catch (e) { return {}; } };

// Every picture the camera sent, flattened across the visible events, newest
// first. The camera sends one per post, so a single event can have several.
function pictureList() {
  const out = [];
  for (const ev of visibleEvents()) {
    const d = parseDetail(ev);
    const pics = (d.pics || []).length ? d.pics : (ev.snapshot ? [{ t: ev.start_ms, path: ev.snapshot }] : []);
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
  const which = item && item.count > 1 ? ` · picture ${item.index + 1}/${item.count}` : '';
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
  seekTo((lightboxAt.pic.t || lightboxAt.ev.start_ms) - 3000, { reveal: true });
  $('lightboxClose').click();
};
$('viewToggle').onclick = () => { const g = $('eventlist').classList.toggle('grid'); $('viewToggle').textContent = g ? 'list' : 'grid'; };

// Snapshot with the first target rectangle of the event drawn over it as a
// positioned element (coordinates are normalised, so this works at any size).
// One detection picture. The camera draws its own target box into the image,
// so we deliberately don't overlay another.
function picHTML(ev, pic) {
  return `<span class="thumb"><img src="/snapshots/${pic.path.replace(/^snapshots\//, '')}" alt=""></span>`;
}

function thumbHTML(ev, loading = 'eager') {
  if (!ev.snapshot) return '<div class="noimg">no snapshot</div>';
  const n = (parseDetail(ev).pics || []).length;
  const badge = n > 1 ? `<span class="piccount">${n}</span>` : '';
  const title = n > 1 ? `Click to browse ${n} pictures` : 'Click to enlarge';
  return `<span class="thumb" title="${title}"><img loading="${loading}" src="/snapshots/${ev.snapshot.replace(/^snapshots\//, '')}" alt="">${badge}</span>`;
}

// Every event is a motion detection now, so the type name is noise; lead with
// duration and how many detection pictures the camera sent. Anything that is
// not a motion event (tamper, scene change) still names itself.
function subtitle(ev) {
  const bits = [];
  if (!isMotion(ev)) bits.push(prettyType(ev.type));
  bits.push(ev.end_ms ? `${Math.max(1, Math.round((ev.end_ms - ev.start_ms) / 1000))} s` : 'active');
  const n = (parseDetail(ev).pics || []).length;
  if (n > 1) bits.push(`${n} pictures`);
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
  for (const el of document.querySelectorAll('.event')) el.classList.toggle('current', Number(el.dataset.id) === id);
  const el = id && document.querySelector(`.event[data-id="${id}"]`);
  if (el) el.scrollIntoView({ block: 'nearest', behavior: 'smooth' });
}

function showTooltip(h) {
  const tip = $('tooltip');
  if (!h) { tip.hidden = true; return; }
  tip.hidden = false;
  let html = `<div>${fmtDateTime(h.ms)}</div>`;
  if (h.event) {
    const ev = h.event;
    html += `<div style="color:${eventColor(ev)}">${prettyType(ev.type)} ${ev.target || ''} · ${fmtTime(ev.start_ms)}${ev.end_ms ? '–' + fmtTime(ev.end_ms) : ''}</div>`;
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

async function selectCamera(name) {
  state.camera = name;
  player.setCamera(name);
  for (const b of $('cameras').children) b.classList.toggle('active', b.textContent === name);
  await loadDay();
  renderStatus();
}

function setDay(ms) {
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

// reveal: scroll the timeline to show the target. Used when jumping to an
// event, which may be outside the part of the timeline being looked at.
async function seekTo(ms, { reveal = false } = {}) {
  ms = Math.round(ms);
  $('live').classList.remove('on');
  if (dayStart(ms) !== state.day) setDay(ms);
  if (reveal) timeline.reveal(ms);
  await player.seek(ms);
}

async function goLive() {
  $('live').classList.add('on');
  if (dayStart(Date.now()) !== state.day) setDay(Date.now());
  timeline.reveal(Date.now());
  await player.liveSeek();
}

function stepEvent(dir) {
  const evs = visibleEvents().sort((a, b) => a.start_ms - b.start_ms);
  const t = state.playhead || Date.now();
  const ev = dir > 0 ? evs.find(e => e.start_ms > t + 1000) : [...evs].reverse().find(e => e.start_ms < t - 4000);
  if (ev) seekTo(ev.start_ms - 3000, { reveal: true });
}

function updateHash() {
  if (state.playhead == null || player.live) return;
  const h = `#cam=${encodeURIComponent(state.camera)}&t=${Math.round(state.playhead)}`;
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
$('filter').onchange = (e) => { state.filter = e.target.value; timeline.setData({ events: visibleEvents() }); renderEvents(); };
const audio = new AudioPlayer(player);
$('audio').onchange = (e) => audio.setEnabled(e.target.checked);
video.addEventListener('seeking', () => audio.flush());
video.addEventListener('pause', () => audio.flush());
$('prevDay').onclick = () => setDay(state.day - 12 * 3600e3);
$('nextDay').onclick = () => setDay(state.day + 36 * 3600e3);
$('today').onclick = () => setDay(Date.now());
$('fitDay').onclick = () => timeline.setView(state.day, state.day + 24 * 3600e3);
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
  await selectCamera(cam);
  if (t) await seekTo(t, { reveal: true }); else await goLive();
  setInterval(async () => {
    await loadCameras().catch(() => {});
    if (state.day === dayStart(Date.now())) await loadDay().catch(() => {});
  }, 5000);
})();
