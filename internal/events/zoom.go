package events

import (
	"context"
	"fmt"
	"image"
	_ "image/jpeg"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"time"

	"github.com/catphish/openhiknvr/internal/store"
)

// Zoomed thumbnails are cut from the recorded video, which is full resolution
// and free of the camera's burned-in overlay. Motion alerts carry no
// coordinates, so the target is located here: with a fixed camera, the frames
// around an event differ from their own median only where something moved.
const (
	zoomPad      = 2.0 // how much context to keep around the target
	zoomMinWidth = 640 // smallest crop width in source pixels, so small targets get context
	zoomMaxWidth = 960 // output width; larger crops are scaled down to this

	// Sampling window around the event. The camera truncates timestamps to
	// whole seconds, so the window starts slightly early and runs past the
	// reported end.
	zoomLeadIn  = 2500 * time.Millisecond
	zoomLeadOut = 1500 * time.Millisecond
	// An event stays active while anything keeps moving, so a long one can
	// outlast the thing that triggered it. Sampling is anchored near the
	// start: otherwise the biggest mover in the whole window wins the
	// thumbnail, and a car arriving later beats the cyclist that set it off.
	zoomMaxAfterStart = 4 * time.Second
	zoomMaxWindow     = 12 * time.Second
	zoomFPS           = 4
	zoomFlushWait     = 2500 * time.Millisecond

	// Motion grid. Coarse enough that leaf flutter and sensor noise average
	// out, fine enough to bound a distant target.
	motionW, motionH = 160, 90
	motionMinCells   = 3    // ignore speckle
	motionSigma      = 2.5  // threshold at mean + sigma*stddev ...
	motionFloor      = 14.0 // ... but never below this, for near-static scenes

	// A thumbnail should show everything interesting, not one chosen subject:
	// several people on the drive, or a vehicle and the person leaving it,
	// all belong in frame. Regions carrying at least this share of the
	// strongest one's energy are included in the bounds. It is deliberately
	// high: wind-blown foliage is plentiful but weak, and widening the crop
	// to include it costs the subject more than it gains.
	motionUnionShare = 0.5
)

var ffmpegMissing bool

// motionBox is where something moved, as fractions of the frame, plus the
// moment it was seen.
type motionBox struct {
	X, Y, W, H float64
	At         time.Time
}

// findMotion samples the recording across an event and returns the largest
// coherent moving region, and the frame it was clearest in.
func findMotion(ctx context.Context, videoPath string, segStart time.Time, from, to time.Time, ignore []bool) (*motionBox, error) {
	start := from.Sub(segStart)
	if start < 0 {
		start = 0
	}
	dur := to.Sub(from)
	if dur < time.Second {
		dur = time.Second
	}
	if dur > zoomMaxWindow {
		dur = zoomMaxWindow
	}

	tmp, err := os.MkdirTemp("", "motion")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-y",
		"-ss", fmt.Sprintf("%.3f", start.Seconds()),
		"-i", videoPath,
		"-t", fmt.Sprintf("%.3f", dur.Seconds()),
		"-vf", fmt.Sprintf("fps=%d,scale=%d:%d", zoomFPS, motionW, motionH),
		"-q:v", "4", filepath.Join(tmp, "m_%03d.jpg"))
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("ffmpeg sample: %w: %s", err, out)
	}
	files, err := filepath.Glob(filepath.Join(tmp, "m_*.jpg"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	if len(files) < 3 {
		return nil, fmt.Errorf("only %d frames sampled", len(files))
	}

	frames := make([][]float64, 0, len(files))
	for _, f := range files {
		g, err := grayscale(f)
		if err != nil {
			return nil, err
		}
		if len(g) != motionW*motionH {
			return nil, fmt.Errorf("unexpected frame size")
		}
		frames = append(frames, g)
	}

	// Normalise each frame by its own mean brightness before comparing. A
	// floodlight coming on, or the camera changing exposure, shifts the whole
	// picture at once; without this that reads as motion everywhere.
	for _, f := range frames {
		m := mean(f)
		for j := range f {
			f[j] -= m
		}
	}
	bg := medianImage(frames)

	var best *motionBox
	bestScore := 0.0
	for i, f := range frames {
		diff := make([]float64, len(f))
		var sum, sumsq float64
		for j := range f {
			d := f[j] - bg[j]
			if d < 0 {
				d = -d
			}
			diff[j] = d
			sum += d
			sumsq += d * d
		}
		n := float64(len(diff))
		avg := sum / n
		std := 0.0
		if v := sumsq/n - avg*avg; v > 0 {
			std = sqrt(v)
		}
		thr := avg + motionSigma*std
		if thr < motionFloor {
			thr = motionFloor
		}
		mask := make([]bool, len(diff))
		for j, d := range diff {
			mask[j] = d > thr && (ignore == nil || !ignore[j])
		}

		// Energy of each coherent region, so foliage speckle can be told
		// apart from a subject.
		comps := components(mask, motionW, motionH)
		energies := make([]float64, len(comps))
		strongest := 0.0
		for k, comp := range comps {
			if len(comp.cells) < motionMinCells {
				continue
			}
			e := 0.0
			for _, c := range comp.cells {
				e += diff[c]
			}
			energies[k] = e
			if e > strongest {
				strongest = e
			}
		}
		if strongest == 0 {
			continue
		}

		// Bound every region worth including, not just the strongest.
		x0, y0, x1, y1 := motionW, motionH, -1, -1
		for k, comp := range comps {
			if energies[k] < motionUnionShare*strongest {
				continue
			}
			if comp.x0 < x0 {
				x0 = comp.x0
			}
			if comp.y0 < y0 {
				y0 = comp.y0
			}
			if comp.x1 > x1 {
				x1 = comp.x1
			}
			if comp.y1 > y1 {
				y1 = comp.y1
			}
		}
		// The frame is chosen on its strongest single region, not on the
		// union: a frame full of scattered foliage must never outscore one
		// holding a real subject.
		if x1 < 0 || strongest <= bestScore {
			continue
		}
		bestScore = strongest
		best = &motionBox{
			X: float64(x0) / motionW,
			Y: float64(y0) / motionH,
			W: float64(x1-x0+1) / motionW,
			H: float64(y1-y0+1) / motionH,
			At: segStart.Add(start).Add(
				time.Duration(float64(i) / zoomFPS * float64(time.Second))),
		}
	}
	if best == nil {
		return nil, fmt.Errorf("no motion found")
	}
	return best, nil
}

// motionIgnore marks the grid cells covered by the camera's OSD overlay.
func (c *Collector) motionIgnore() []bool {
	x, y, w, h, ok := c.cam.OSDRect()
	if !ok {
		return nil
	}
	ig := make([]bool, motionW*motionH)
	x0, y0 := int(x*motionW), int(y*motionH)
	x1, y1 := int((x+w)*motionW+0.999), int((y+h)*motionH+0.999)
	for gy := y0; gy < y1 && gy < motionH; gy++ {
		for gx := x0; gx < x1 && gx < motionW; gx++ {
			if gx >= 0 && gy >= 0 {
				ig[gy*motionW+gx] = true
			}
		}
	}
	return ig
}

type component struct {
	cells          []int
	x0, y0, x1, y1 int
}

// components labels 4-connected regions of a boolean grid.
func components(mask []bool, w, h int) []component {
	seen := make([]bool, len(mask))
	var out []component
	stack := make([]int, 0, 64)
	for i := range mask {
		if !mask[i] || seen[i] {
			continue
		}
		c := component{x0: w, y0: h}
		stack = append(stack[:0], i)
		seen[i] = true
		for len(stack) > 0 {
			p := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			c.cells = append(c.cells, p)
			x, y := p%w, p/w
			if x < c.x0 {
				c.x0 = x
			}
			if x > c.x1 {
				c.x1 = x
			}
			if y < c.y0 {
				c.y0 = y
			}
			if y > c.y1 {
				c.y1 = y
			}
			if x > 0 && mask[p-1] && !seen[p-1] {
				seen[p-1] = true
				stack = append(stack, p-1)
			}
			if x < w-1 && mask[p+1] && !seen[p+1] {
				seen[p+1] = true
				stack = append(stack, p+1)
			}
			if y > 0 && mask[p-w] && !seen[p-w] {
				seen[p-w] = true
				stack = append(stack, p-w)
			}
			if y < h-1 && mask[p+w] && !seen[p+w] {
				seen[p+w] = true
				stack = append(stack, p+w)
			}
		}
		out = append(out, c)
	}
	return out
}

func mean(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := 0.0
	for _, x := range v {
		s += x
	}
	return s / float64(len(v))
}

func medianImage(frames [][]float64) []float64 {
	n := len(frames[0])
	out := make([]float64, n)
	col := make([]float64, len(frames))
	for i := 0; i < n; i++ {
		for j, f := range frames {
			col[j] = f[i]
		}
		sort.Float64s(col)
		out[i] = col[len(col)/2]
	}
	return out
}

func sqrt(v float64) float64 {
	// Newton's method; avoids pulling in math for one call site.
	if v <= 0 {
		return 0
	}
	x := v
	for i := 0; i < 20; i++ {
		x = 0.5 * (x + v/x)
	}
	return x
}

func grayscale(path string) ([]float64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	if err != nil {
		return nil, err
	}
	b := img.Bounds()
	out := make([]float64, 0, b.Dx()*b.Dy())
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := img.At(x, y).RGBA()
			out = append(out, float64(r>>8)*0.299+float64(g>>8)*0.587+float64(bl>>8)*0.114)
		}
	}
	return out, nil
}

// cropRect turns a normalised box into a 16:9 pixel crop with context around
// it, clamped to the frame. Values are even, as some encoders require.
func cropRect(b motionBox, frameW, frameH int) (x, y, w, h int) {
	fw, fh := float64(frameW), float64(frameH)
	bx, by := (b.X+b.W/2)*fw, (b.Y+b.H/2)*fh
	bw, bh := b.W*fw, b.H*fh

	cw := bw * zoomPad
	if hw := bh * zoomPad * 16 / 9; hw > cw {
		cw = hw // a tall target needs a wider crop to stay 16:9
	}
	if cw < zoomMinWidth {
		cw = zoomMinWidth
	}
	if cw > fw {
		cw = fw
	}
	ch := cw * 9 / 16
	if ch > fh {
		ch, cw = fh, fh*16/9
	}
	return even(clamp(bx-cw/2, 0, fw-cw)), even(clamp(by-ch/2, 0, fh-ch)), even(cw), even(ch)
}

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func even(v float64) int {
	i := int(v)
	return i - i%2
}

// makeZoom locates the subject of an event in the recording and writes a
// full-resolution crop around it. Returns the storage-relative path.
func (c *Collector) makeZoom(ctx context.Context, ev store.Event) (string, error) {
	from := time.UnixMilli(ev.StartMS).Add(-zoomLeadIn)
	end := ev.EndMS
	if end == 0 {
		end = ev.StartMS
	}
	to := time.UnixMilli(end).Add(zoomLeadOut)
	if cap := time.UnixMilli(ev.StartMS).Add(zoomMaxAfterStart); to.After(cap) {
		to = cap
	}

	// Look up the segment holding the event itself, not the start of the
	// sampling window: with a long lead-in the window can reach back into the
	// previous file, and the subject is in this one.
	segs, err := c.st.Segments(ctx, c.cam.Name, "video", ev.StartMS, ev.StartMS+1)
	if err != nil {
		return "", err
	}
	if len(segs) == 0 {
		return "", fmt.Errorf("no recording covering %s", time.UnixMilli(ev.StartMS).Format(time.RFC3339))
	}
	seg := segs[0]
	// Sampling cannot cross a file boundary, so keep the window inside it.
	if segStart := time.UnixMilli(seg.StartMS); from.Before(segStart) {
		from = segStart
	}
	if segEnd := time.UnixMilli(seg.EndMS); to.After(segEnd) {
		to = segEnd
	}
	if seg.Width == 0 || seg.Height == 0 {
		return "", fmt.Errorf("segment has no dimensions")
	}
	video := filepath.Join(c.root, seg.Path)
	segStart := time.UnixMilli(seg.StartMS)

	box, err := findMotion(ctx, video, segStart, from, to, c.motionIgnore())
	if err != nil {
		return "", err
	}
	cx, cy, cw, ch := cropRect(*box, seg.Width, seg.Height)

	rel := filepath.Join(filepath.Dir(c.snapshotPath(ev.ID, time.UnixMilli(ev.StartMS), 0)),
		fmt.Sprintf("%d-zoom.jpg", ev.ID))
	abs := filepath.Join(c.root, rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return "", err
	}
	scale := ""
	if cw > zoomMaxWidth {
		scale = fmt.Sprintf(",scale=%d:-2", zoomMaxWidth)
	}
	cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-y",
		"-ss", fmt.Sprintf("%.3f", box.At.Sub(segStart).Seconds()),
		"-i", video,
		"-frames:v", "1",
		"-vf", fmt.Sprintf("crop=%d:%d:%d:%d%s", cw, ch, cx, cy, scale),
		"-q:v", "3", abs)
	if out, err := cmd.CombinedOutput(); err != nil {
		os.Remove(abs)
		return "", fmt.Errorf("ffmpeg crop: %w: %s", err, out)
	}
	log.Printf("[%s/events] zoom for event %d: %dx%d crop at %s", c.cam.Name, ev.ID, cw, ch,
		box.At.Format("15:04:05.0"))
	return rel, nil
}

// generateZoom waits for the recording to reach disk, then stores a zoomed
// thumbnail for the event.
func (c *Collector) generateZoom(ev store.Event) {
	if ffmpegMissing {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	select {
	case <-ctx.Done():
		return
	case <-time.After(zoomFlushWait): // let the fragments holding these frames flush
	}
	c.storeZoom(ctx, ev)
}

func (c *Collector) storeZoom(ctx context.Context, ev store.Event) {
	rel, err := c.makeZoom(ctx, ev)
	if err != nil {
		if _, e := exec.LookPath("ffmpeg"); e != nil {
			ffmpegMissing = true
			log.Printf("[%s/events] ffmpeg not found; zoomed thumbnails disabled", c.cam.Name)
			return
		}
		log.Printf("[%s/events] zoom for event %d: %v", c.cam.Name, ev.ID, err)
		return
	}
	if err := c.st.SetZoom(ev.ID, rel); err != nil {
		log.Printf("[%s/events] zoom update: %v", c.cam.Name, err)
	}
}

// BackfillZooms generates zoomed thumbnails for past events that lack one.
func (c *Collector) BackfillZooms(ctx context.Context) error {
	evs, err := c.st.EventsWithoutZoom(ctx, c.cam.Name, zoomEventTypes)
	if err != nil {
		return err
	}
	log.Printf("[%s/events] backfilling zooms for %d events", c.cam.Name, len(evs))
	done, failed := 0, 0
	for _, ev := range evs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel, err := c.makeZoom(ctx, ev)
		if err != nil {
			failed++
			continue
		}
		if err := c.st.SetZoom(ev.ID, rel); err != nil {
			return err
		}
		done++
	}
	log.Printf("[%s/events] backfill complete: %d generated, %d skipped", c.cam.Name, done, failed)
	return nil
}
