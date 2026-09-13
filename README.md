# openhiknvr

A small NVR for Hikvision IP cameras, written to replace the Hikvision NVR
with something transparent and low-overhead:

* records the camera's H.265 RTSP stream **without decoding** into
  fragmented-MP4 files,
* captures the camera's detection feed (ISAPI alert stream) with the pictures
  the camera attaches to it,
* serves a vanilla-JavaScript web UI that plays the recordings straight from
  the files via MediaSource Extensions, with events on a zoomable timeline.

A single Go binary and a SQLite index. Recording never decodes a frame:
video is remuxed byte-for-byte from RTSP into MP4 fragments, and the browser
plays those exact bytes back.

## Requirements

* **Go 1.26+** to build (see `go.mod`).
* **ffmpeg** on `PATH`, used only to generate the zoomed event thumbnails
  (see [Thumbnails](#thumbnails)). Recording, playback and event capture do
  not need it; without ffmpeg the thumbnails are skipped, logged once, and
  everything else carries on.
* A browser that can decode HEVC in MediaSource. Tested on Firefox 140 on
  Linux; Safari works natively; Chrome needs hardware HEVC support.

## Status

Working against four DS-2CD2387G3-LI2UY cameras (firmware V5.8.40).

| Area | State |
|---|---|
| Recording (video, H.265 → fMP4, no decode) | working |
| Recording (audio, G.711 → 16-bit PCM fMP4) | working, played back via Web Audio |
| Event capture (ISAPI alert stream → SQLite + camera pictures) | working |
| Zoomed thumbnails cut from the recording | working |
| Web UI: live, seek, timeline, multi-camera event grid, video zoom | working |
| Retention (free space / age) | implemented |
| Authentication | **none** — see [Exposure](#exposure) |

## Running

```sh
cp config.example.toml config.toml   # edit host/user/pass
go build -o bin/openhiknvr ./cmd/openhiknvr
./bin/openhiknvr -config config.toml
# open http://localhost:8080/
```

`config.example.toml` documents every option. The ones that matter most:

| Option | Meaning |
|---|---|
| `storage_dir` | where recordings and `index.db` live |
| `listen` | HTTP address; `:8080` means every interface |
| `min_free_gib` / `retention_days` | when old recordings are deleted |
| `camera.name` | permanent identifier: keys the database, names the directories, appears in links. **Never change it once a camera has recorded.** |
| `camera.display_name` | the label shown in the UI; change it freely |
| `camera.osd_mask` | frame region ignored when locating motion, because the burned-in clock changes every second and looks like movement |

### Development

`scripts/dev.sh` builds and runs it in the background:

```sh
scripts/dev.sh restart    # rebuild and restart
scripts/dev.sh stop
scripts/dev.sh status
scripts/dev.sh log 50     # tail the log
```

Set `web_dir = "./internal/web/static"` in `config.toml` to serve the UI from
disk, so edits appear on reload without rebuilding. Changes to Go code (or to
`config.toml`, which is read once at startup) need a `restart`; changes to
HTML, CSS or JS do not.

### Generating thumbnails for past events

Thumbnails are produced as events close. To (re)generate them for events
already in the database — after changing `osd_mask`, say — run:

```sh
./bin/openhiknvr -config config.toml -backfill-zooms
```

It processes every motion event that has no thumbnail and exits. Expect
roughly 1.5 s per event.

## Deployment

`scripts/dev.sh` is unsupervised: nothing restarts it after a crash or a
reboot. For a permanent install, use a service manager. Units for systemd and
OpenRC are in `scripts/`; both restart the recorder automatically, because a
camera or network fault should never end recording for good.

The layout both assume:

| Path | Contents |
|---|---|
| `/opt/openhiknvr/bin/openhiknvr` | the binary |
| `/etc/openhiknvr/config.toml` | config, including camera passwords |
| `/var/lib/openhiknvr` | recordings and `index.db` |

```sh
sudo useradd --system --home-dir /var/lib/openhiknvr --shell /usr/sbin/nologin openhiknvr
sudo mkdir -p /opt/openhiknvr/bin /etc/openhiknvr /var/lib/openhiknvr
sudo install -m 755 bin/openhiknvr /opt/openhiknvr/bin/openhiknvr
sudo install -m 640 -o root -g openhiknvr config.toml /etc/openhiknvr/config.toml
sudo chown -R openhiknvr:openhiknvr /var/lib/openhiknvr
```

Set `storage_dir = "/var/lib/openhiknvr"` in that config — an **absolute**
path, so the recordings never depend on the working directory.

### systemd

```sh
sudo install -m 644 scripts/openhiknvr.service /etc/systemd/system/openhiknvr.service
sudo systemctl daemon-reload
sudo systemctl enable --now openhiknvr
sudo systemctl restart openhiknvr
systemctl status openhiknvr
journalctl -u openhiknvr -f          # logs
sudo systemctl edit openhiknvr       # override paths without editing the unit
```

The unit is hardened (`ProtectSystem=strict`, `ProtectHome`, `PrivateDevices`,
a restricted set of address families) and may write only to
`/var/lib/openhiknvr`. Two consequences worth knowing:

* If `storage_dir` is anywhere else, add it to `ReadWritePaths=`.
* `ProtectHome=yes` means a `storage_dir` under `/home` will not work. Either
  move it, or set `ProtectHome=no`.

To listen on a port below 1024, add
`AmbientCapabilities=CAP_NET_BIND_SERVICE`; the default `:8080` needs nothing.

### OpenRC

```sh
sudo install -m 755 scripts/openhiknvr.initd /etc/init.d/openhiknvr
sudo install -m 644 scripts/openhiknvr.confd /etc/conf.d/openhiknvr
sudo $EDITOR /etc/conf.d/openhiknvr        # user, directory, log path
sudo rc-update add openhiknvr default
sudo rc-service openhiknvr start
sudo rc-service openhiknvr restart
sudo rc-service openhiknvr status
```

It runs under `supervise-daemon`, and logs to `/var/log/openhiknvr.log`.

Nothing here needs root, and the process holds camera credentials, so run it
as an unprivileged user either way. Recordings and the index are
self-contained under `storage_dir`, so the service can be stopped and started
at will; recording resumes in a new segment.

### Exposure

**There is no authentication.** Anyone who can reach the listening port gets
the live view, the entire recording archive and every detection picture. That
is fine on a trusted LAN and wholly unsuitable for a port forward. If it needs
to be reachable from outside, put it behind a reverse proxy that terminates
TLS and authenticates, or bind `listen` to a single interface.

### Storage

Recordings dominate; the index and pictures are noise beside them. Sizing
depends entirely on the camera's bitrate cap, so measure rather than guess:

```sh
sqlite3 "$storage_dir/index.db" \
  "select s.camera, s.track,
          round(sum(f.size)/1e9, 2)                              gb,
          round(sum(f.duration_ms)/3600e3, 1)                    hours,
          round(sum(f.size)/(sum(f.duration_ms)/1000.0)*86400/1e9, 1) gb_per_day
   from fragments f join segments s on s.id=f.segment_id
   group by s.camera, s.track"
```

Group by track as well as camera: video and audio are separate rows covering
the same wall-clock period, so totalling them makes the hours double-count.

As a datum from these cameras, one 4K stream at 25 fps produced about
**28 GB/day** including audio at a 4096 kbps average cap, and about
**44 GB/day** at 8192 kbps — it scales with the cap, because a busy daytime
scene sits against the ceiling rather than under it. Audio adds ~1.4 GB/day
per camera.
Retention deletes the oldest complete segments once free space falls below
`min_free_gib`, or once a segment is older than `retention_days`. On a large
array, set `min_free_gib` generously: filling a filesystem entirely is worse
than keeping less history.

## How it works

### Recording

`internal/recorder` uses [gortsplib](https://github.com/bluenviron/gortsplib)
to pull RTSP over TCP and depacketise H.265 access units. Each access unit is
written as one MP4 sample (length-prefixed NALs; VPS/SPS/PPS go in the `hvcC`
box and are stripped from samples, SEI NALs are kept). Files are
**fragmented MP4**, append-only:

```
ftyp moov | moof mdat | moof mdat | ...
```

* a video fragment (`moof`+`mdat`) is cut every `fragment_seconds` (default
  1 s) and at every keyframe, so a crash loses at most a second and live
  playback latency is low;
* a new file starts at the first keyframe after `segment_minutes` (default 10);
* `index.db` (SQLite) has one row per file (`segments`) and one per fragment
  (`fragments`: wall-clock start, duration, byte offset, size, `tfdt`,
  keyframe flag). Playback never parses MP4: the browser asks for
  `/media/{segment}/init` and `/media/{segment}/frags?from=A&to=B`, which are
  served as plain byte ranges of the file.

Audio (G.711 µ-law) is expanded to 16-bit PCM and written to a parallel
`*.audio.mp4` on the same timeline. Browsers will not play that in
MediaSource, so `audio.js` fetches the fragments, converts them in JavaScript
and plays them through Web Audio, re-synchronised to the video position.

### Timestamps

The camera sends **no RTCP sender reports**, so there is no wall clock in the
stream. Two independent problems follow.

*Recordings.* The RTP clock is anchored to the server clock and corrected once
per 20-second window using the **minimum** arrival skew seen in that window
(`internal/recorder/clock.go`). The minimum is what makes this robust:
congestion, encoder bursts and large keyframes can only ever delay a frame, so
they raise the skew and never lower it, and the minimum is therefore the true
pipeline latency rather than jitter. Correcting toward it also repairs a poor
initial anchor, which matters because the first frame of a session is often a
slow one. Audio is tied to the video clock using the `RTP-Info` header of the
PLAY response, which gives both tracks' timestamps at one instant.

*Events.* Alerts carry the camera's own clock, truncated to whole seconds.
`internal/events` measures the camera/server offset via `/ISAPI/System/time`
every ten minutes and converts event times onto the server timeline. Keep both
clocks on NTP.

### Events

`/ISAPI/Event/notification/alertStream` is a long-lived multipart HTTP
response. Each `EventNotificationAlert` XML part is parsed; repeated `active`
posts extend an open event, `inactive` (or 15 s of silence) closes it. The
classified target (`<targetType>`: human, vehicle or animal) is stored on the
event.

The camera attaches its own detection picture to each post as an `image/jpeg`
part — 1280×720, with the target box and rule frame already drawn in — so every
one is kept under `snapshots/`. Only if the camera announces no picture do we
fetch one ourselves from `/ISAPI/Streaming/channels/101/picture`.

### Thumbnails

The camera's own picture shows the whole scene, so a distant subject is a few
pixels across. The event list instead shows a crop of the subject taken from
our own recording, which is full resolution and free of the burned-in overlay.

A motion alert carries no coordinates, so the subject is located here
(`internal/events/zoom.go`). With a fixed camera, frames sampled around the
event differ from their own median only where something moved; the largest
coherent region of difference is the subject, and the frame it is strongest in
is the one worth showing. That also sidesteps the whole-second event
timestamps, since the frame is chosen by content rather than by clock.

Four details that are not obvious, each of which produced wrong thumbnails
before it was handled:

* **The burned-in clock is motion.** Its digits change every second, so it
  wins on any quiet frame. `osd_mask` excludes that region; the default covers
  the measured extent of this camera's overlay.
* **Detections fire late.** Sampling starts 2.5 s *before* the reported time,
  or a fast vehicle is already leaving the frame.
* **Events outlast their trigger.** An event stays active while anything keeps
  moving, so sampling is anchored near its start — otherwise a car arriving
  later takes the thumbnail from the cyclist that set it off.
* **Lighting changes are not motion.** Each frame is normalised by its own
  mean brightness, so a floodlight or an exposure change cancels out.

Where several things move at once, the crop bounds every region carrying at
least half the strongest one's energy, so a busy scene widens out rather than
picking a favourite.

### Web UI

`internal/web/static` — no build step, no dependencies, plain ES modules.

`player.js` maps wall-clock time onto the `<video>` timeline
(`mediaTime = (ms - epoch)/1000`) by setting `SourceBuffer.timestampOffset`
per fragment batch, so seeking to a time is "find the last keyframe fragment
before it and append from there".

`timeline.js` draws one bar per camera on a canvas: recorded stretches as a
lighter ground, events on top coloured by target class. Wheel to zoom, drag to
pan, click to seek. It shows the selected camera, or every camera at once.

The event pane is a picture grid covering **all** cameras, filtered by camera
and by target class. Clicking an event brings its camera with it. Clicking a
thumbnail opens a lightbox that steps through every picture of every event and
can seek the player to the moment one was taken.

`videozoom.js` zooms playback up to 8× with a CSS transform. That composites
from the decoded frame, so it recovers genuine 3840×2160 detail rather than
upscaling — measured as indistinguishable from cropping the source file.

## Camera notes (DS-2CD2387G3-LI2UY, V5.8.40)

Findings from this hardware, each verified against the camera rather than
taken from documentation:

* H.265+ ("smart codec") doubles the configured GOP: 100 frames / 4 s at
  25 fps. That sets seek granularity, and how far a thumbnail extraction may
  have to decode.
* The SPS declares High tier, so the MSE codec string is `hvc1.1.2.H150.80`.
* Motion detection's target list (*human, vehicle, animal*) is a **whitelist,
  not a noise filter**: with nothing ticked the camera reports nothing at all,
  rather than reporting unclassified motion.
* Motion alerts carry the class in `<targetType>` — not `detectionTarget`,
  which is used by the smart rules — and contain **no coordinates**. The
  position exists only as pixels in the attached picture.
* Smart rules (line crossing, intrusion, region entry/exit) *do* report
  coordinates, as a `TargetRect` per post plus a tracking `targetID`. Note the
  coordinate systems differ: rule polygons use a bottom-left origin in the
  ISAPI *config* endpoints but a top-left origin in *event* XML, with the two
  y-values summing to 1000. Target rects are fractions of the frame,
  top-left origin.
* **"Display Info. on Stream / Dual-VCA" does nothing useful here.** With it
  enabled and targets in frame, the H.265 stream contains no SEI NAL units at
  all, and no metadata track appears in the SDP. Disabling it changes nothing
  about the alerts or the pictures either. Don't spend time on it.
* The white light is driven by *Image → Supplement Light*
  (`supplementLightMode`, `whiteLightTime`), not by anything in the motion
  detection page, and appears to be tied to smart-rule events rather than
  plain motion.
* If the RTSP server accepts TCP connections but never answers, check for an
  RTSP ALG on any NAT router in the path. `rtsp_tunnel = true` tunnels RTSP
  over HTTP port 80 as a workaround.

## Layout

```
cmd/openhiknvr        main; also -backfill-zooms
cmd/seiscan           dumps SEI NAL units from recordings (reverse engineering)
cmd/fakecam           fake camera: loops an H.265 file, serves ISAPI, emits
                      scripted events, for development without live traffic
internal/config       TOML config
internal/store        SQLite index + retention
internal/recorder     RTSP client, fMP4 segmenter, clock mapping
internal/hik          ISAPI client (digest auth, alert stream, snapshots)
internal/events       event collector, thumbnail generation
internal/web          HTTP API + static UI (embedded)
scripts               dev helper, systemd unit, OpenRC service
```
