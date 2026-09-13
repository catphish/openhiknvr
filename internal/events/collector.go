// Package events consumes the camera's ISAPI alert stream and records
// detections as timeline events with snapshots.
package events

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/catphish/openhiknvr/internal/config"
	"github.com/catphish/openhiknvr/internal/hik"
	"github.com/catphish/openhiknvr/internal/store"
)

// How long an active event may go without a repeat notification before we
// consider it ended (the camera normally sends an explicit inactive).
const staleAfter = 15 * time.Second

// Collector records events for one camera.
type Collector struct {
	cam    config.Camera
	st     *store.Store
	client *hik.Client
	root   string

	mu     sync.Mutex
	offset time.Duration // camera clock minus server clock
	open   map[string]*openEvent
	last   *openEvent // most recent event, for attaching picture parts

	Status Status
}

// Status is the live state of a collector.
type Status struct {
	Connected     bool      `json:"connected"`
	LastAlert     time.Time `json:"last_alert"`
	LastError     string    `json:"last_error,omitempty"`
	ClockOffset   float64   `json:"camera_clock_offset_s"`
	EventsTotal   int       `json:"events_total"`
	ActiveEvents  int       `json:"active_events"`
	OffsetUpdated time.Time `json:"offset_updated"`
}

type openEvent struct {
	ev            store.Event
	detail        detail
	lastSeen      time.Time // server clock
	fromStream    bool      // snapshot came from the camera's alert stream
	expectPicture bool      // the alert announced an attached JPEG
	fetchStarted  bool      // we already requested a snapshot ourselves
	picCount      int       // detection pictures stored for this event
	lastPostMS    int64     // server-clock time of the most recent post
}

// detail is the JSON stored in Event.Detail.
type detail struct {
	Description string   `json:"description,omitempty"`
	Posts       int      `json:"posts"`
	Pics        []picAt  `json:"pics,omitempty"`
	Rects       []rectAt `json:"rects,omitempty"`
	// Zoom is a crop of the recorded 4K frame around the best target rect.
	Zoom string `json:"zoom,omitempty"`
}

// rectAt is a target bounding box reported by a smart rule, with the time of
// the post it arrived on. Fractions of the frame, origin top-left.
type rectAt struct {
	T        int64   `json:"t"`
	Target   string  `json:"target,omitempty"`
	TargetID int     `json:"target_id,omitempty"`
	X        float64 `json:"x"`
	Y        float64 `json:"y"`
	W        float64 `json:"w"`
	H        float64 `json:"h"`
}

// zoomEventTypes are the event types a zoomed thumbnail is generated for:
// the ones the UI displays. Smart-rule events duplicate them.
var zoomEventTypes = []string{"vmd", "motiondetection"}

func wantsZoom(t string) bool {
	for _, v := range zoomEventTypes {
		if v == t {
			return true
		}
	}
	return false
}

// rects extracts the target boxes from an alert.
func rects(a *hik.Alert, tms int64) []rectAt {
	var out []rectAt
	for _, r := range a.DetectionRegions {
		if r.TargetRect == nil {
			continue
		}
		out = append(out, rectAt{T: tms, Target: r.DetectionTarget, TargetID: a.TargetID,
			X: r.TargetRect.X, Y: r.TargetRect.Y, W: r.TargetRect.Width, H: r.TargetRect.Height})
	}
	return out
}

// picAt is one detection picture sent by the camera, with the time of the
// post it accompanied.
type picAt struct {
	T    int64  `json:"t"`
	Path string `json:"path"`
}

// New creates a collector.
func New(cam config.Camera, st *store.Store, storageDir string) *Collector {
	return &Collector{
		cam: cam, st: st, root: storageDir,
		client: hik.NewClient(cam.HTTPBase(), cam.User, cam.Pass),
		open:   map[string]*openEvent{},
	}
}

// Run collects until ctx is cancelled.
func (c *Collector) Run(ctx context.Context) {
	c.measureOffset(ctx)
	go c.housekeeping(ctx)

	backoff := time.Second
	for {
		start := time.Now()
		err := c.client.AlertStream(ctx, func(p hik.Part) error {
			c.Status.Connected = true
			c.handlePart(ctx, p)
			return nil
		})
		if ctx.Err() != nil {
			return
		}
		c.Status.Connected = false
		c.Status.LastError = err.Error()
		log.Printf("[%s/events] alert stream: %v", c.cam.Name, err)
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (c *Collector) housekeeping(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	offsetTick := time.NewTicker(10 * time.Minute)
	defer offsetTick.Stop()
	lastMono := time.Now()
	lastWall := lastMono.Round(0)
	for {
		select {
		case <-ctx.Done():
			// close everything that is still open
			c.mu.Lock()
			for k, oe := range c.open {
				c.closeEvent(oe, time.Now())
				delete(c.open, k)
			}
			c.mu.Unlock()
			return
		case <-tick.C:
			// a wall-clock step (NTP correction) invalidates the measured offset
			now := time.Now()
			if d := now.Round(0).Sub(lastWall) - now.Sub(lastMono); d > time.Second || d < -time.Second {
				log.Printf("[%s/events] system clock stepped by %v; re-measuring camera offset", c.cam.Name, d.Round(time.Millisecond))
				go c.measureOffset(ctx)
			}
			lastMono, lastWall = now, now.Round(0)
			c.mu.Lock()
			for k, oe := range c.open {
				if now.Sub(oe.lastSeen) > staleAfter {
					c.closeEvent(oe, oe.lastSeen.Add(time.Second))
					delete(c.open, k)
				}
			}
			c.Status.ActiveEvents = len(c.open)
			c.mu.Unlock()
		case <-offsetTick.C:
			c.measureOffset(ctx)
		}
	}
}

// measureOffset compares the camera clock with ours. The camera reports whole
// seconds, so this is good to about half a second.
func (c *Collector) measureOffset(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cam, local, err := c.client.Time(ctx)
	if err != nil {
		log.Printf("[%s/events] camera time: %v", c.cam.Name, err)
		return
	}
	off := cam.Sub(local).Round(100 * time.Millisecond)
	c.mu.Lock()
	c.offset = off
	c.Status.ClockOffset = off.Seconds()
	c.Status.OffsetUpdated = local
	c.mu.Unlock()
	if off > 2*time.Second || off < -2*time.Second {
		log.Printf("[%s/events] WARNING: camera clock is %+.1fs from server clock; event times are corrected but check NTP on both", c.cam.Name, off.Seconds())
	} else {
		log.Printf("[%s/events] camera clock offset %+.1fs", c.cam.Name, off.Seconds())
	}
}

// cameraToServer converts a camera-clock timestamp to the server timeline.
func (c *Collector) cameraToServer(t time.Time) time.Time {
	return t.Add(-c.offset)
}

func (c *Collector) handlePart(ctx context.Context, p hik.Part) {
	ct := strings.ToLower(p.ContentType)
	switch {
	case strings.Contains(ct, "xml"):
		a, err := hik.ParseAlert(p.Body)
		if err != nil {
			log.Printf("[%s/events] bad alert xml: %v", c.cam.Name, err)
			return
		}
		c.Status.LastAlert = time.Now()
		if a.IsHeartbeat() {
			return
		}
		c.handleAlert(ctx, a, p.Body)
	case strings.Contains(ct, "image/jpeg"):
		c.attachPicture(p.Body)
	default:
		log.Printf("[%s/events] unhandled part %q (%d bytes)", c.cam.Name, p.ContentType, len(p.Body))
	}
}

func (c *Collector) handleAlert(ctx context.Context, a *hik.Alert, raw []byte) {
	camT, err := hik.ParseTime(a.DateTime)
	if err != nil {
		log.Printf("[%s/events] %v", c.cam.Name, err)
		camT = time.Now().Add(c.offset)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.cameraToServer(camT)
	key := fmt.Sprintf("%d/%s", a.ChannelID, a.EventType)

	oe, exists := c.open[key]
	if a.EventState != "active" {
		if exists {
			c.closeEvent(oe, t)
			delete(c.open, key)
		}
		return
	}

	target := a.Class()
	if !exists {
		oe = &openEvent{
			ev: store.Event{
				Camera:  c.cam.Name,
				StartMS: t.UnixMilli(),
				Type:    a.EventType,
				Target:  target,
				Raw:     string(raw),
			},
			detail: detail{Description: a.EventDescription, Posts: 1, Rects: rects(a, t.UnixMilli())},
		}
		oe.ev.Detail = mustJSON(oe.detail)
		if err := c.st.InsertEvent(&oe.ev); err != nil {
			log.Printf("[%s/events] insert: %v", c.cam.Name, err)
			return
		}
		oe.expectPicture = a.ExpectsPicture()
		oe.lastPostMS = t.UnixMilli()
		c.open[key] = oe
		c.last = oe
		c.Status.EventsTotal++
		log.Printf("[%s/events] %s start (target=%q picture=%v)", c.cam.Name, a.EventType, target, oe.expectPicture)
		// If the camera attaches its own detection picture (with the target
		// box drawn on it) we keep that; only fetch our own when it doesn't.
		if !oe.expectPicture {
			oe.fetchStarted = true
			go c.fetchSnapshot(ctx, oe.ev.ID, t)
		}
	} else {
		oe.detail.Posts++
		oe.ev.Target = mergeTargets(oe.ev.Target, target)
		if a.ExpectsPicture() {
			oe.expectPicture = true
		}
		oe.lastPostMS = t.UnixMilli()
		if len(oe.detail.Rects) < 500 {
			oe.detail.Rects = append(oe.detail.Rects, rects(a, t.UnixMilli())...)
		}
		oe.ev.Detail = mustJSON(oe.detail)
		oe.ev.EndMS = 0
		if err := c.st.UpdateEvent(&oe.ev); err != nil {
			log.Printf("[%s/events] update: %v", c.cam.Name, err)
		}
		// A picture part follows the post it belongs to, so the most recent
		// post — not the most recently created event — owns it, in case two
		// event types are active at once.
		c.last = oe
	}
	oe.lastSeen = time.Now()
}

func (c *Collector) closeEvent(oe *openEvent, end time.Time) {
	if wantsZoom(oe.ev.Type) {
		go c.generateZoom(oe.ev)
	}
	if oe.ev.Snapshot == "" && !oe.fetchStarted {
		// an attached picture was expected but never arrived: grab one now so
		// the event still has a still, even if a little late.
		oe.fetchStarted = true
		go c.fetchSnapshot(context.Background(), oe.ev.ID, time.UnixMilli(oe.ev.StartMS))
	}
	oe.ev.EndMS = end.UnixMilli()
	if oe.ev.EndMS <= oe.ev.StartMS {
		oe.ev.EndMS = oe.ev.StartMS + 1000
	}
	if err := c.st.UpdateEvent(&oe.ev); err != nil {
		log.Printf("[%s/events] close: %v", c.cam.Name, err)
	}
	log.Printf("[%s/events] %s end after %.1fs (%d posts)", c.cam.Name, oe.ev.Type, float64(oe.ev.EndMS-oe.ev.StartMS)/1000, oe.detail.Posts)
}

// snapshotPath returns the storage-relative path of an event snapshot. The
// first picture of an event is "<id>.jpg", later ones "<id>-<n>.jpg".
func (c *Collector) snapshotPath(id int64, t time.Time, n int) string {
	name := fmt.Sprintf("%d.jpg", id)
	if n > 0 {
		name = fmt.Sprintf("%d-%d.jpg", id, n)
	}
	return filepath.Join("snapshots", c.cam.Name, t.UTC().Format("2006-01-02"), name)
}

func (c *Collector) fetchSnapshot(ctx context.Context, id int64, t time.Time) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	w, h := c.cam.SnapshotWidth, c.cam.SnapshotHeight
	b, err := c.client.Snapshot(ctx, 1, w, h)
	if err != nil {
		log.Printf("[%s/events] snapshot: %v", c.cam.Name, err)
		return
	}
	c.savePicture(id, t, b, false)
}

// attachPicture stores a JPEG that arrived in the alert stream against the
// most recent event. The camera's own alarm picture is preferred over the
// snapshot we request ourselves.
func (c *Collector) attachPicture(b []byte) {
	c.mu.Lock()
	oe := c.last
	c.mu.Unlock()
	if oe == nil || time.Since(oe.lastSeen) > 10*time.Second {
		log.Printf("[%s/events] picture part (%d bytes) with no recent event", c.cam.Name, len(b))
		return
	}
	// Keep every picture: the camera sends one per post, and later posts
	// often show the target better than the first (or show a second target).
	c.savePicture(oe.ev.ID, time.UnixMilli(oe.ev.StartMS), b, true)
}

func (c *Collector) savePicture(id int64, t time.Time, b []byte, fromStream bool) {
	c.mu.Lock()
	var oe *openEvent
	for _, o := range c.open {
		if o.ev.ID == id {
			oe = o
		}
	}
	if oe == nil && c.last != nil && c.last.ev.ID == id {
		oe = c.last
	}
	if oe != nil && !fromStream && oe.fromStream {
		c.mu.Unlock()
		return // camera pictures already arrived; don't add our plain one
	}
	n := 0
	postMS := t.UnixMilli()
	if oe != nil {
		n = oe.picCount
		oe.picCount++
		if fromStream {
			oe.fromStream = true
		}
		if oe.lastPostMS != 0 {
			postMS = oe.lastPostMS
		}
	}
	c.mu.Unlock()

	rel := c.snapshotPath(id, t, n)
	abs := filepath.Join(c.root, rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		log.Printf("[%s/events] snapshot dir: %v", c.cam.Name, err)
		return
	}
	if err := os.WriteFile(abs, b, 0o644); err != nil {
		log.Printf("[%s/events] snapshot write: %v", c.cam.Name, err)
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if oe != nil {
		oe.detail.Pics = append(oe.detail.Pics, picAt{T: postMS, Path: rel})
		oe.ev.Detail = mustJSON(oe.detail)
		if oe.ev.Snapshot == "" {
			oe.ev.Snapshot = rel
		}
		if err := c.st.UpdateEvent(&oe.ev); err != nil {
			log.Printf("[%s/events] snapshot update: %v", c.cam.Name, err)
		}
		return
	}
	if err := c.st.SetSnapshot(id, rel); err != nil {
		log.Printf("[%s/events] snapshot update: %v", c.cam.Name, err)
	}
}

func mergeTargets(a, b string) string {
	if b == "" {
		return a
	}
	if a == "" {
		return b
	}
	for _, x := range strings.Split(a, ",") {
		if x == b {
			return a
		}
	}
	return a + "," + b
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}
