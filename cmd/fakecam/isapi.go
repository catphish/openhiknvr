package main

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// isapi is a small fake of the Hikvision ISAPI surface openhiknvr uses.
type isapi struct {
	user, pass  string
	clockOffset time.Duration
	period      time.Duration

	mu      sync.Mutex
	clients map[chan part]struct{}
	cur     *scriptedEvent // event currently active (for snapshot drawing)
}

type part struct {
	contentType string
	body        []byte
}

// scriptedEvent is one fake detection: a run of active posts, each with an
// attached picture, like the real camera's motion detection.
type scriptedEvent struct {
	typ    string     // event type, e.g. "VMD"
	target string     // human|vehicle|animal
	posts  int        // number of active posts
	box    [4]float64 // x,y,w,h of the box burned into the pictures
}

func newISAPI(user, pass string, clockOffset, period time.Duration) *isapi {
	return &isapi{user: user, pass: pass, clockOffset: clockOffset, period: period, clients: map[chan part]struct{}{}}
}

func (s *isapi) now() time.Time { return time.Now().Add(s.clockOffset) }

func (s *isapi) auth(w http.ResponseWriter, r *http.Request) bool {
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(h, "Digest ") {
		p := map[string]string{}
		for _, kv := range strings.Split(strings.TrimPrefix(h, "Digest "), ", ") {
			k, v, _ := strings.Cut(kv, "=")
			p[strings.TrimSpace(k)] = strings.Trim(v, `"`)
		}
		hf := func(x string) string { m := md5.Sum([]byte(x)); return hex.EncodeToString(m[:]) }
		ha1 := hf(p["username"] + ":" + p["realm"] + ":" + s.pass)
		ha2 := hf(r.Method + ":" + p["uri"])
		var want string
		if p["qop"] == "auth" {
			want = hf(ha1 + ":" + p["nonce"] + ":" + p["nc"] + ":" + p["cnonce"] + ":auth:" + ha2)
		} else {
			want = hf(ha1 + ":" + p["nonce"] + ":" + ha2)
		}
		if p["username"] == s.user && want == p["response"] {
			return true
		}
	}
	w.Header().Set("WWW-Authenticate", `Digest qop="auth", realm="Fake Camera", nonce="`+fmt.Sprintf("%x", time.Now().UnixNano())+`", stale="FALSE"`)
	w.Header().Set("Connection", "close")
	http.Error(w, "unauthorized", http.StatusUnauthorized)
	return false
}

func (s *isapi) routes(mux *http.ServeMux) {
	mux.HandleFunc("/ISAPI/System/time", func(w http.ResponseWriter, r *http.Request) {
		if !s.auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<Time version="2.0" xmlns="http://www.hikvision.com/ver20/XMLSchema"><timeMode>NTP</timeMode><localTime>%s</localTime><timeZone>CST+0:00:00</timeZone></Time>`, s.now().Format("2006-01-02T15:04:05-07:00"))
	})
	mux.HandleFunc("/ISAPI/System/deviceInfo", func(w http.ResponseWriter, r *http.Request) {
		if !s.auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprint(w, `<DeviceInfo><model>FAKE-CAM</model><firmwareVersion>V0.0.1</firmwareVersion></DeviceInfo>`)
	})
	mux.HandleFunc("/ISAPI/Streaming/channels/", func(w http.ResponseWriter, r *http.Request) {
		if !s.auth(w, r) {
			return
		}
		if strings.HasSuffix(r.URL.Path, "/picture") {
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write(s.snapshot(640, 360))
			return
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("/ISAPI/Event/notification/alertStream", func(w http.ResponseWriter, r *http.Request) {
		if !s.auth(w, r) {
			return
		}
		ch := make(chan part, 64)
		s.mu.Lock()
		s.clients[ch] = struct{}{}
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			delete(s.clients, ch)
			s.mu.Unlock()
		}()
		w.Header().Set("Content-Type", `multipart/mixed; boundary=boundary`)
		w.Header().Set("MIME-Version", "1.0")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		hb := time.NewTicker(10 * time.Second)
		defer hb.Stop()
		write := func(p part) bool {
			// mimic the camera: boundary, headers, Content-Length, blank line, body
			fmt.Fprintf(w, "--boundary\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n%s\r\n", p.contentType, len(p.body), p.body)
			if flusher != nil {
				flusher.Flush()
			}
			return true
		}
		write(part{"application/xml; charset=\"UTF-8\"", s.alertXML("videoloss", "inactive", 1, nil)})
		for {
			select {
			case <-r.Context().Done():
				return
			case <-hb.C:
				write(part{"application/xml; charset=\"UTF-8\"", s.alertXML("videoloss", "inactive", 1, nil)})
			case p := <-ch:
				write(p)
			}
		}
	})
}

func (s *isapi) broadcast(p part) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.clients {
		select {
		case ch <- p:
		default:
		}
	}
}

func (s *isapi) alertXML(typ, state string, count int, ev *scriptedEvent) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, `<EventNotificationAlert version="2.0" xmlns="http://www.hikvision.com/ver20/XMLSchema">
<ipAddress>127.0.0.1</ipAddress><portNo>80</portNo><protocol>HTTP</protocol><macAddress>00:11:22:33:44:55</macAddress>
<channelID>1</channelID><dateTime>%s</dateTime><activePostCount>%d</activePostCount>
<eventType>%s</eventType><eventState>%s</eventState><eventDescription>%s alarm</eventDescription>
<channelName>Fake 01</channelName>
`, s.now().Format("2006-01-02T15:04:05-07:00"), count, typ, state, typ)
	if ev != nil && state == "active" {
		fmt.Fprintf(&b, "<targetType>%s</targetType>\n<detectionPictureTransType>binary</detectionPictureTransType><detectionPicturesNumber>1</detectionPicturesNumber>\n", ev.target)
	}
	fmt.Fprint(&b, "</EventNotificationAlert>")
	return b.Bytes()
}

// runScript emits a rotating set of fake detections forever.
func (s *isapi) runScript(stop <-chan struct{}) {
	script := []scriptedEvent{
		{typ: "VMD", target: "vehicle", posts: 4, box: [4]float64{0.05, 0.05, 0.25, 0.10}},
		{typ: "VMD", target: "human", posts: 5, box: [4]float64{0.20, 0.40, 0.08, 0.35}},
		{typ: "VMD", target: "animal", posts: 3, box: [4]float64{0.15, 0.55, 0.30, 0.30}},
	}
	i := 0
	for {
		select {
		case <-stop:
			return
		case <-time.After(s.period):
		}
		ev := script[i%len(script)]
		i++
		s.mu.Lock()
		s.cur = &ev
		s.mu.Unlock()
		log.Printf("isapi: emitting %s (%s), %d posts", ev.typ, ev.target, ev.posts)
		for post := 0; post < ev.posts; post++ {
			s.broadcast(part{"application/xml; charset=\"UTF-8\"", s.alertXML(ev.typ, "active", post+1, &ev)})
			s.broadcast(part{"image/jpeg", s.snapshot(320, 180)})
			select {
			case <-stop:
				return
			case <-time.After(time.Second):
			}
		}
		s.mu.Lock()
		s.cur = nil
		s.mu.Unlock()
		s.broadcast(part{"application/xml; charset=\"UTF-8\"", s.alertXML(ev.typ, "inactive", ev.posts+1, nil)})
	}
}

// snapshot renders a synthetic JPEG: dark background, a clock bar whose
// length encodes the seconds, and the active event's first target box.
func (s *isapi) snapshot(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{uint8(60 + x*120/w), uint8(70 + y*100/h), 110, 255})
		}
	}
	sec := s.now().Second()
	for x := 0; x < w*sec/60; x++ {
		for y := h - 8; y < h; y++ {
			img.Set(x, y, color.RGBA{200, 200, 200, 255})
		}
	}
	s.mu.Lock()
	ev := s.cur
	s.mu.Unlock()
	if ev != nil {
		r := ev.box
		x0, y0, x1, y1 := int(r[0]*float64(w)), int(r[1]*float64(h)), int((r[0]+r[2])*float64(w)), int((r[1]+r[3])*float64(h))
		c := color.RGBA{255, 160, 40, 255}
		if ev.target == "vehicle" {
			c = color.RGBA{60, 160, 255, 255}
		}
		for x := x0; x <= x1 && x < w; x++ {
			for d := 0; d < 3; d++ {
				img.Set(x, y0+d, c)
				img.Set(x, y1-d, c)
			}
		}
		for y := y0; y <= y1 && y < h; y++ {
			for d := 0; d < 3; d++ {
				img.Set(x0+d, y, c)
				img.Set(x1-d, y, c)
			}
		}
	}
	var buf bytes.Buffer
	jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80})
	return buf.Bytes()
}
