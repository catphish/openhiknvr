# openhiknvr

A small NVR for Hikvision IP cameras, written to replace the Hikvision NVR
with something transparent and low-overhead:

* records the camera's H.265 RTSP stream **without decoding** into
  fragmented-MP4 files,
* captures the camera's AI/event feed (ISAPI alert stream) with snapshots,
* serves a vanilla-JavaScript web UI that plays the recordings straight from
  the files via MediaSource Extensions, with events on a zoomable timeline.

Single Go binary, SQLite index, no ffmpeg at runtime.

## Status

Early development against one DS-2CD2387G3-LI2UY (firmware V5.8.40).

| Area | State |
|---|---|
| Recording (video, H.265 → fMP4) | working |
| Recording (audio, G.711 → 16-bit PCM fMP4) | recorded, not yet played back |
| Event capture (ISAPI alert stream → SQLite + detection pictures) | working |
| Web UI: live, seek, timeline, event list, picture browser | working |
| Retention (free-space / age) | implemented |

## Running

```sh
cp config.example.toml config.toml   # edit host/user/pass
go build -o bin/openhiknvr ./cmd/openhiknvr
./bin/openhiknvr -config config.toml
# open http://localhost:8080/
```

### Development

`scripts/dev.sh` builds and runs it in the background:

```sh
scripts/dev.sh restart    # rebuild and restart
scripts/dev.sh stop
scripts/dev.sh status
scripts/dev.sh log 50     # tail the log
```

Set `web_dir = "./internal/web/static"` in `config.toml` to serve the UI from
disk, so edits appear on reload without rebuilding. Changes to Go code need a
`restart`; changes to HTML, CSS or JS do not.

### Running it for real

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

#### systemd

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

#### OpenRC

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

* a fragment (`moof`+`mdat`) is cut every `fragment_seconds` (default 1 s)
  and at every keyframe, so a crash loses at most a second and live playback
  latency is low;
* a new file starts at the first keyframe after `segment_minutes` (default 10);
* `index.db` (SQLite) has one row per file (`segments`) and one per fragment
  (`fragments`: wall-clock start, duration, byte offset, size, `tfdt`,
  keyframe flag). Playback never parses MP4: the browser asks for
  `/media/{segment}/init` and `/media/{segment}/frags?from=A&to=B` which are
  served as plain byte ranges of the file.

Audio (G.711 µ-law) is expanded to 16-bit PCM and written to a parallel
`*.audio.mp4` on the same timeline (browsers can't play µ-law/PCM in MSE; the
plan is to decode it in JS with Web Audio).

### Timestamps

This camera sends **no RTCP sender reports**, so there is no in-band wall
clock. The recorder anchors the RTP clock to the server clock at the first
packet and corrects slow drift once a minute using the minimum observed
arrival-vs-RTP skew (`internal/recorder/clock.go`). Camera events carry the
camera's own clock; `internal/events` measures the camera/server offset via
`/ISAPI/System/time` every 10 minutes and converts event times to the server
timeline. Keep both clocks on NTP.

### Events

`/ISAPI/Event/notification/alertStream` is a long-lived multipart HTTP
response. Each `EventNotificationAlert` XML part is parsed; repeated `active`
posts extend an open event, `inactive` (or 15 s of silence) closes it. The
classified target (`<targetType>`: human, vehicle or animal) is stored on the
event.

The camera attaches its own detection picture to each post as an `image/jpeg`
part — 1280x720 with the target box and rule frame already drawn in — so those
are stored under `snapshots/`, one per post. Only if the camera announces no
picture do we fetch one ourselves from
`/ISAPI/Streaming/channels/101/picture`.

### Web UI

`internal/web/static` — no build step, no dependencies. `player.js` maps wall
clock time onto the `<video>` timeline (`mediaTime = (ms - epoch)/1000`) by
setting `SourceBuffer.timestampOffset` per fragment batch, so seeking to a
time is "find the last keyframe fragment before it and append from there".
`timeline.js` draws a recording-coverage lane and an event lane on a canvas
(wheel zoom, drag pan, click seek), colouring events by target class. The
event pane lists or grids the detection pictures; clicking one opens a
lightbox that steps through every picture of every event and can seek the
player to the moment a picture was taken.

HEVC in MSE: tested working in Firefox 140 on Linux; Chrome needs hardware
decode support for HEVC; Safari works natively.

## Camera notes (DS-2CD2387G3-LI2UY, V5.8.40)

* H.265+ ("smart codec") doubles the configured GOP: 100 frames / 4 s at 25 fps.
* The SPS declares High tier, so the MSE codec string is `hvc1.1.2.H150.80`.
* Motion detection's target list (*human, vehicle, animal*) is a **whitelist,
  not a noise filter**: with nothing ticked the camera reports nothing at all,
  rather than reporting unclassified motion. It also gates the supplemental
  light linkage.
* Motion alerts carry the class in `<targetType>`; they contain no
  coordinates. The position is drawn into the attached picture instead.
* "Display Info. on Stream / Dual-VCA" (`/ISAPI/Streaming/channels/101/dualVCA`)
  does **not** put metadata in the RTSP stream on this firmware — with it
  enabled and targets in frame, the H.265 stream contains no SEI NAL units at
  all. It only affects the burned-in overlay.
* If the RTSP server accepts TCP connections but never answers, check for an
  RTSP ALG on any NAT router in the path. `rtsp_tunnel = true` tunnels RTSP over
  HTTP port 80 as a workaround.

## Layout

```
cmd/openhiknvr        main
internal/config       TOML config
internal/store        SQLite index + retention
internal/recorder     RTSP client, fMP4 segmenter, clock mapping
internal/hik          ISAPI client (digest auth, alert stream, snapshots)
internal/events       event collector
internal/web          HTTP API + static UI (embedded)
```
