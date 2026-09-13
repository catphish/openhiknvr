package events

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/catphish/openhiknvr/internal/config"
	"github.com/catphish/openhiknvr/internal/hik"
	"github.com/catphish/openhiknvr/internal/store"
)

func alertXML(typ, state string, count int, ts time.Time, target string) []byte {
	cls := ""
	if target != "" {
		cls = fmt.Sprintf("<targetType>%s</targetType>", target)
	}
	return []byte(fmt.Sprintf(`<EventNotificationAlert version="2.0" xmlns="http://www.hikvision.com/ver20/XMLSchema">
<channelID>1</channelID><dateTime>%s</dateTime><activePostCount>%d</activePostCount>
<eventType>%s</eventType><eventState>%s</eventState><eventDescription>%s alarm</eventDescription>%s
<channelName>Camera 01</channelName></EventNotificationAlert>`, ts.Format(time.RFC3339), count, typ, state, typ, cls))
}

func TestMultiplePictures(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	c := New(config.Camera{Name: "cam"}, st, dir)
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)

	// two posts, each announcing and followed by its own detection picture
	withPic := func(ts time.Time, target string) []byte {
		x := string(alertXML("VMD", "active", 1, ts, target))
		return []byte(strings.Replace(x, "<channelName>", "<detectionPicturesNumber>1</detectionPicturesNumber><channelName>", 1))
	}
	c.handlePart(ctx, hik.Part{ContentType: "application/xml", Body: withPic(now, "vehicle")})
	c.handlePart(ctx, hik.Part{ContentType: "image/jpeg", Body: []byte("\xff\xd8first\xff\xd9")})
	c.handlePart(ctx, hik.Part{ContentType: "application/xml", Body: withPic(now.Add(4*time.Second), "human")})
	c.handlePart(ctx, hik.Part{ContentType: "image/jpeg", Body: []byte("\xff\xd8second\xff\xd9")})

	evs, err := st.Events(ctx, "cam", 0, 1<<62)
	if err != nil || len(evs) != 1 {
		t.Fatalf("events: %v %v", evs, err)
	}
	var d struct {
		Pics []struct {
			T    int64  `json:"t"`
			Path string `json:"path"`
		} `json:"pics"`
	}
	if err := json.Unmarshal([]byte(evs[0].Detail), &d); err != nil {
		t.Fatal(err)
	}
	if len(d.Pics) != 2 {
		t.Fatalf("expected 2 pictures, got %d (%s)", len(d.Pics), evs[0].Detail)
	}
	if d.Pics[0].Path == d.Pics[1].Path {
		t.Fatalf("pictures share a path: %s", d.Pics[0].Path)
	}
	if d.Pics[1].T-d.Pics[0].T != 4000 {
		t.Errorf("picture times %d,%d: want 4s apart", d.Pics[0].T, d.Pics[1].T)
	}
	for i, p := range d.Pics {
		b, err := os.ReadFile(filepath.Join(dir, p.Path))
		if err != nil {
			t.Fatalf("picture %d not written: %v", i, err)
		}
		if i == 0 && !bytes.Contains(b, []byte("first")) {
			t.Errorf("picture 0 content %q", b)
		}
		if i == 1 && !bytes.Contains(b, []byte("second")) {
			t.Errorf("picture 1 content %q", b)
		}
	}
	if evs[0].Snapshot != d.Pics[0].Path {
		t.Errorf("event thumbnail %q should be the first picture %q", evs[0].Snapshot, d.Pics[0].Path)
	}
}

func TestCollectorLifecycle(t *testing.T) {
	// fake camera: digest challenge then a JPEG for the snapshot
	snaps := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			w.Header().Set("WWW-Authenticate", `Digest qop="auth", realm="IP Camera", nonce="abc"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/picture") {
			snaps++
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write([]byte("\xff\xd8jpeg\xff\xd9"))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cam := config.Camera{Name: "cam", SnapshotWidth: 1920, SnapshotHeight: 1080}
	c := New(cam, st, dir)
	c.client = hik.NewClient(srv.URL, "u", "p")
	c.offset = 60 * time.Second // camera clock a minute ahead

	ctx := context.Background()
	camNow := time.Now().Add(60 * time.Second).Truncate(time.Second)
	c.handlePart(ctx, hik.Part{ContentType: "application/xml", Body: alertXML("videoloss", "inactive", 1, camNow, "")})
	c.handlePart(ctx, hik.Part{ContentType: "application/xml", Body: alertXML("VMD", "active", 1, camNow, "human")})
	c.handlePart(ctx, hik.Part{ContentType: "application/xml", Body: alertXML("VMD", "active", 2, camNow.Add(time.Second), "vehicle")})
	c.handlePart(ctx, hik.Part{ContentType: "application/xml", Body: alertXML("tamperdetection", "active", 1, camNow.Add(time.Second), "")})
	c.handlePart(ctx, hik.Part{ContentType: "application/xml", Body: alertXML("VMD", "inactive", 3, camNow.Add(3*time.Second), "")})

	// wait for snapshot goroutines
	deadline := time.Now().Add(3 * time.Second)
	for snaps < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)

	evs, err := st.Events(ctx, "cam", 0, 1<<62)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 {
		t.Fatalf("events: %+v", evs)
	}
	motion := evs[0]
	if motion.Type != "vmd" || motion.Target != "human,vehicle" {
		t.Fatalf("motion event: %+v", motion)
	}
	wantStart := camNow.Add(-60 * time.Second).UnixMilli()
	if motion.StartMS != wantStart || motion.EndMS != wantStart+3000 {
		t.Fatalf("motion times %d..%d want %d..%d", motion.StartMS, motion.EndMS, wantStart, wantStart+3000)
	}
	if !strings.Contains(motion.Detail, `"posts":2`) {
		t.Fatalf("detail: %s", motion.Detail)
	}
	if motion.Snapshot == "" || !strings.HasPrefix(motion.Snapshot, "snapshots/cam/") {
		t.Fatalf("snapshot: %q", motion.Snapshot)
	}
	tamper := evs[1]
	if tamper.Type != "tamperdetection" || tamper.EndMS != 0 {
		t.Fatalf("tamper event should still be open: %+v", tamper)
	}
	if snaps != 2 {
		t.Fatalf("snapshots fetched: %d", snaps)
	}
}
