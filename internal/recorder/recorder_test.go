package recorder

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"

	"github.com/catphish/openhiknvr/internal/store"
)

// Parameter sets as advertised by the DS-2CD2387G3 in its SDP.
var (
	camVPS, _ = base64.StdEncoding.DecodeString("QAEMAf//IUAAAAMAgAAAAwAAAwCWrAk=")
	camSPS, _ = base64.StdEncoding.DecodeString("QgEBIUAAAAMAgAAAAwAAAwCWoAHgIAIcWNrkkImS+TcFBgUEAAADAAQAAAMAZCA=")
	camPPS, _ = base64.StdEncoding.DecodeString("RAHA8kwOyf8=")
)

func TestHEVCCodecString(t *testing.T) {
	var sps h265.SPS
	if err := sps.Unmarshal(camSPS); err != nil {
		t.Fatal(err)
	}
	if got := hevcCodecString(&sps); got != "hvc1.1.2.H150.80" {
		t.Fatalf("codec string %q", got)
	}
	if sps.Width() != 3840 || sps.Height() != 2160 {
		t.Fatalf("dims %dx%d", sps.Width(), sps.Height())
	}
}

func TestSegmenter(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 1 s fragments, 10 s files, 25 fps, keyframe every 4 s
	seg := newSegmenter(st, dir, "cam", "video", 90000, 10*time.Second, time.Second)
	seg.setCodec(&codecs.H265{VPS: camVPS, SPS: camSPS, PPS: camPPS}, "hvc1.1.2.H150.80", &Colr{5, 6, 5, true}, 3840, 2160)

	t0 := time.Date(2026, 9, 12, 22, 0, 0, 0, time.UTC)
	const frames = 25 * 25 // 25 s
	for i := 0; i < frames; i++ {
		dts := int64(i) * 3600
		smp := sample{dts: dts, sync: i%100 == 0, payload: []byte{0, 0, 0, 1, byte(i)}, ntp: t0.Add(time.Duration(i) * 40 * time.Millisecond)}
		if err := seg.write(smp); err != nil {
			t.Fatal(err)
		}
	}
	if err := seg.close(); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	segs, err := st.Segments(ctx, "cam", "video", 0, 1<<62)
	if err != nil {
		t.Fatal(err)
	}
	// files start at keyframes: 0 s, 12 s (first keyframe after 10 s), 24 s
	if len(segs) != 3 {
		t.Fatalf("segments: %d", len(segs))
	}
	wantStarts := []int64{t0.UnixMilli(), t0.Add(12 * time.Second).UnixMilli(), t0.Add(24 * time.Second).UnixMilli()}
	for i, s := range segs {
		if s.StartMS != wantStarts[i] {
			t.Errorf("segment %d start %d want %d", i, s.StartMS, wantStarts[i])
		}
		if !s.Complete || s.Timescale != 90000 || s.Codec != "hvc1.1.2.H150.80" {
			t.Errorf("segment %d meta: %+v", i, s)
		}
		frags, err := st.Fragments(ctx, s.ID, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(frags) == 0 || !frags[0].Keyframe || frags[0].TFDT != 0 {
			t.Fatalf("segment %d first fragment: %+v", i, frags)
		}
		// fragments must be contiguous in the file right after the init
		off := s.InitSize
		for _, f := range frags {
			if f.Offset != off {
				t.Errorf("fragment %d offset %d want %d", f.Seq, f.Offset, off)
			}
			off += f.Size
		}
		fi, err := os.Stat(filepath.Join(dir, s.Path))
		if err != nil || fi.Size() != off {
			t.Errorf("file size %d want %d (%v)", fi.Size(), off, err)
		}
		// init must parse and describe one H265 track
		f, _ := os.Open(filepath.Join(dir, s.Path))
		var init fmp4.Init
		if err := init.Unmarshal(f); err != nil {
			t.Errorf("init unmarshal: %v", err)
		} else if len(init.Tracks) != 1 || init.Tracks[0].TimeScale != 90000 {
			t.Errorf("init tracks: %+v", init.Tracks)
		}
		f.Close()
		// span check: 1 s fragments except where a keyframe forces a cut
		if s.EndMS-s.StartMS != int64(len(frags))*1000 && i != len(segs)-1 {
			t.Errorf("segment %d spans %d ms over %d fragments", i, s.EndMS-s.StartMS, len(frags))
		}
	}
	// first file: 12 s = 12 fragments; second: 12 s; third: 1 s
	frags, _ := st.Fragments(ctx, segs[0].ID, 0, 0)
	if len(frags) != 12 {
		t.Errorf("first segment fragments %d want 12", len(frags))
	}
	// byte span lookup
	off, size, err := st.FragmentSpan(ctx, segs[0].ID, 2, 4)
	if err != nil || off != frags[2].Offset || size != frags[4].Offset+frags[4].Size-frags[2].Offset {
		t.Errorf("span: %d %d %v", off, size, err)
	}
}

func TestSegmenterAudio(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	seg := newSegmenter(st, dir, "cam", "audio", 8000, 10*time.Second, time.Second)
	seg.setCodec(&codecs.LPCM{BitDepth: 16, SampleRate: 8000, ChannelCount: 1}, "pcm_s16be", nil, 0, 0)
	t0 := time.Date(2026, 9, 12, 22, 0, 0, 0, time.UTC)
	for i := 0; i < 25*5; i++ { // 5 s of 40 ms packets, all sync
		if err := seg.write(sample{dts: int64(i) * 320, sync: true, payload: make([]byte, 640), ntp: t0.Add(time.Duration(i) * 40 * time.Millisecond)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := seg.close(); err != nil {
		t.Fatal(err)
	}
	segs, _ := st.Segments(context.Background(), "cam", "audio", 0, 1<<62)
	if len(segs) != 1 {
		t.Fatalf("segments %d", len(segs))
	}
	frags, _ := st.Fragments(context.Background(), segs[0].ID, 0, 0)
	if len(frags) != 5 {
		t.Fatalf("audio fragments %d, want 5 (one per second)", len(frags))
	}
}

// A real system-clock step must be absorbed, and promptly.
func TestClockMapStep(t *testing.T) {
	m := &clockMap{name: "t", rate: 90000}
	base := time.Date(2026, 9, 12, 22, 0, 0, 0, time.UTC)
	step := time.Duration(0)
	const fps = 25
	stepAt := 150 * fps
	var w time.Time
	for i := 0; i < 400*fps; i++ {
		if i == stepAt {
			step = 61 * time.Second // NTP corrects the machine's clock
		}
		nominal := base.Add(time.Duration(i) * time.Second / fps)
		arrival := nominal.Add(100 * time.Millisecond).Add(step)
		w = m.wall(int64(i)*3600, arrival)

		// two windows after the step, the mapping must have caught up
		if i == stepAt+int(2*clockWindow.Seconds())*fps {
			if d := w.Sub(nominal.Add(step)); d > 300*time.Millisecond || d < -300*time.Millisecond {
				t.Fatalf("still %v out two windows after a clock step", d)
			}
		}
	}
}

// Network jitter must not move the anchor: a delayed burst of frames raises
// the skew, but the minimum over a window is unaffected, so the mapping
// should stay put instead of oscillating.
func TestClockMapIgnoresJitter(t *testing.T) {
	m := &clockMap{name: "t", rate: 90000}
	base := time.Date(2026, 9, 12, 22, 0, 0, 0, time.UTC)
	const fps = 25
	var worst, warmup time.Duration
	const settled = 15 * fps // generous: the first correction lands well before this
	var prevArrival time.Time
	for i := 0; i < 300*fps; i++ {
		nominal := base.Add(time.Duration(i) * time.Second / fps)
		// The session opens on a delayed frame, and every few seconds a burst
		// arrives up to 3s late. Arrivals stay monotonic, as TCP delivery is.
		lag := 100 * time.Millisecond
		if (i/fps)%7 == 0 {
			lag += time.Duration(2500+i%500) * time.Millisecond
		}
		arrival := nominal.Add(lag)
		if arrival.Before(prevArrival) {
			arrival = prevArrival
		}
		prevArrival = arrival
		w := m.wall(int64(i)*3600, arrival)
		d := w.Sub(nominal.Add(100 * time.Millisecond))
		if d < 0 {
			d = -d
		}
		if i < settled {
			if d > warmup {
				warmup = d
			}
		} else if d > worst {
			worst = d
		}
	}
	if warmup > 3*time.Second {
		t.Errorf("warm-up error %v is larger than the delayed first frame", warmup)
	}
	if worst > 200*time.Millisecond {
		t.Errorf("jitter moved the mapping by %v; it should be ignored", worst)
	}
}

func TestClockMap(t *testing.T) {
	m := &clockMap{name: "t", rate: 90000}
	base := time.Date(2026, 9, 12, 22, 0, 0, 0, time.UTC)
	// packets arrive 100 ms after their nominal time, plus jitter; RTP clock runs 50 ppm fast
	var last time.Time
	for i := 0; i < 25*60*3; i++ { // 3 minutes
		nominal := base.Add(time.Duration(i) * 40 * time.Millisecond)
		pts := int64(float64(i) * 3600 * 1.00005)
		arrival := nominal.Add(100*time.Millisecond + time.Duration(i%7)*3*time.Millisecond)
		w := m.wall(pts, arrival)
		if !last.IsZero() && w.Before(last.Add(-10*time.Millisecond)) {
			t.Fatalf("time went backwards at %d: %v -> %v", i, last, w)
		}
		last = w
		if d := w.Sub(nominal.Add(100 * time.Millisecond)); d > 50*time.Millisecond || d < -50*time.Millisecond {
			t.Fatalf("frame %d mapped %v off nominal", i, d)
		}
	}
}
