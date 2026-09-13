// Thin wrappers around the server API.
async function getJSON(url) {
  const r = await fetch(url);
  if (!r.ok) throw new Error(`${url}: HTTP ${r.status}`);
  return r.json();
}
async function getBuffer(url) {
  const r = await fetch(url);
  if (!r.ok) throw new Error(`${url}: HTTP ${r.status}`);
  return r.arrayBuffer();
}

export const api = {
  cameras: () => getJSON('/api/cameras'),
  recordings: (camera, from, to, track = 'video') =>
    getJSON(`/api/recordings?camera=${encodeURIComponent(camera)}&from=${from}&to=${to}&track=${track}`),
  fragments: (segId, from, to) =>
    getJSON(`/api/segments/${segId}/fragments` + (from != null ? `?from=${from}&to=${to}` : '')),
  events: (camera, from, to) =>
    getJSON(`/api/events?camera=${encodeURIComponent(camera)}&from=${from}&to=${to}`),
  init: (segId) => getBuffer(`/media/${segId}/init`),
  frags: (segId, fromSeq, toSeq) => getBuffer(`/media/${segId}/frags?from=${fromSeq}&to=${toSeq}`),
};
