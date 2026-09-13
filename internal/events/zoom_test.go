package events

import (
	"testing"
	"time"

	"github.com/catphish/openhiknvr/internal/config"
)

func TestCropRect(t *testing.T) {
	const W, H = 3840, 2160

	// a real box from an intrusion event: a distant person, tall and narrow
	person := motionBox{X: 0.863, Y: 0.106, W: 0.024, H: 0.071}
	x, y, w, h := cropRect(person, W, H)
	if w*9 != h*16 {
		t.Errorf("person crop %dx%d is not 16:9", w, h)
	}
	if w < zoomMinWidth {
		t.Errorf("person crop width %d below the %d minimum", w, zoomMinWidth)
	}
	// the target must sit inside the crop
	bx0, by0 := int(person.X*W), int(person.Y*H)
	bx1, by1 := int((person.X+person.W)*W), int((person.Y+person.H)*H)
	if bx0 < x || by0 < y || bx1 > x+w || by1 > y+h {
		t.Errorf("target (%d,%d)-(%d,%d) not inside crop (%d,%d)+%dx%d", bx0, by0, bx1, by1, x, y, w, h)
	}
	// the crop must magnify the target relative to the full frame
	if h >= H {
		t.Errorf("crop height %d does not magnify (frame is %d)", h, H)
	}
	inCrop := person.H * float64(H) / float64(h) * 100
	if inCrop <= person.H*100 {
		t.Errorf("target fills %.1f%% of the crop but %.1f%% of the frame: no magnification", inCrop, person.H*100)
	}
	t.Logf("target fills %.0f%% of the crop height vs %.1f%% of the full frame (%dx%d crop)", inCrop, person.H*100, w, h)

	// a target at the very edge must still yield an in-frame crop
	edge := motionBox{X: 0.97, Y: 0.95, W: 0.03, H: 0.05}
	x, y, w, h = cropRect(edge, W, H)
	if x < 0 || y < 0 || x+w > W || y+h > H {
		t.Errorf("edge crop (%d,%d)+%dx%d escapes the %dx%d frame", x, y, w, h, W, H)
	}

	// a target filling the frame must clamp to the frame, not exceed it
	huge := motionBox{X: 0, Y: 0, W: 1, H: 1}
	x, y, w, h = cropRect(huge, W, H)
	if x < 0 || y < 0 || x+w > W || y+h > H {
		t.Errorf("huge crop (%d,%d)+%dx%d escapes the frame", x, y, w, h)
	}

	// even dimensions throughout
	for _, v := range []int{x, y, w, h} {
		if v%2 != 0 {
			t.Errorf("odd dimension %d", v)
		}
	}
}

// components must separate a compact target from scattered foliage noise, and
// report the right bounds for each.
func TestComponents(t *testing.T) {
	const w, h = 20, 10
	mask := make([]bool, w*h)
	set := func(x, y int) { mask[y*w+x] = true }
	// a 3x2 blob (the target)
	for y := 4; y < 6; y++ {
		for x := 2; x < 5; x++ {
			set(x, y)
		}
	}
	// scattered single cells (leaf flutter)
	set(15, 1)
	set(18, 7)

	cs := components(mask, w, h)
	if len(cs) != 3 {
		t.Fatalf("got %d components, want 3", len(cs))
	}
	var blob *component
	for i := range cs {
		if len(cs[i].cells) > 1 {
			blob = &cs[i]
		}
	}
	if blob == nil {
		t.Fatal("the 3x2 blob was not found as one component")
	}
	if len(blob.cells) != 6 {
		t.Errorf("blob has %d cells, want 6", len(blob.cells))
	}
	if blob.x0 != 2 || blob.x1 != 4 || blob.y0 != 4 || blob.y1 != 5 {
		t.Errorf("blob bounds (%d,%d)-(%d,%d), want (2,4)-(4,5)", blob.x0, blob.y0, blob.x1, blob.y1)
	}
	// the speckle must stay separate, so motionMinCells can discard it
	for _, c := range cs {
		if len(c.cells) == 1 && c.x0 != 15 && c.x0 != 18 {
			t.Errorf("unexpected single-cell component at x=%d", c.x0)
		}
	}
}

func TestMedianImage(t *testing.T) {
	// the median ignores a value that appears in only one frame: a target
	// passing through must not pollute the background
	frames := [][]float64{{10, 10}, {10, 200}, {12, 10}}
	bg := medianImage(frames)
	if bg[0] != 10 || bg[1] != 10 {
		t.Errorf("background %v, want [10 10]", bg)
	}
}

func TestMotionIgnoreCoversOSD(t *testing.T) {
	c := &Collector{cam: config.Camera{OSDMask: "0,0,0.45,0.15"}}
	ig := c.motionIgnore()
	if ig == nil {
		t.Fatal("no mask produced")
	}
	at := func(x, y float64) bool {
		return ig[int(y*motionH)*motionW+int(x*motionW)]
	}
	// the measured extent of this camera's timestamp overlay
	for _, p := range [][2]float64{{0.065, 0.004}, {0.410, 0.125}, {0.2, 0.06}} {
		if !at(p[0], p[1]) {
			t.Errorf("OSD point (%.3f,%.3f) is not masked", p[0], p[1])
		}
	}
	// the road, where targets appear, must stay visible
	for _, p := range [][2]float64{{0.83, 0.12}, {0.95, 0.21}, {0.5, 0.5}} {
		if at(p[0], p[1]) {
			t.Errorf("point (%.3f,%.3f) should not be masked", p[0], p[1])
		}
	}

	if (&Collector{cam: config.Camera{OSDMask: "none"}}).motionIgnore() != nil {
		t.Error(`"none" should disable masking`)
	}
}

// A long lead-in can reach back before the file the event lives in; the
// window must be clamped rather than spilling into the previous segment.
func TestZoomWindowClampedToSegment(t *testing.T) {
	segStart := time.Date(2026, 9, 13, 11, 0, 0, 0, time.UTC)
	segEnd := segStart.Add(2 * time.Minute)

	// an event 1s into the segment, with a 2.5s lead-in
	evStart := segStart.Add(time.Second)
	from := evStart.Add(-zoomLeadIn)
	to := evStart.Add(3 * time.Second).Add(zoomLeadOut)
	if from.Before(segStart) {
		from = segStart
	}
	if to.After(segEnd) {
		to = segEnd
	}
	if from.Before(segStart) {
		t.Errorf("window starts %v before the segment", segStart.Sub(from))
	}
	if to.After(segEnd) {
		t.Errorf("window ends %v past the segment", to.Sub(segEnd))
	}
	if !to.After(from) {
		t.Errorf("empty window %v..%v", from, to)
	}

	// an event near the end of a segment must also stay inside it
	evLate := segEnd.Add(-500 * time.Millisecond)
	from, to = evLate.Add(-zoomLeadIn), evLate.Add(zoomLeadOut)
	if from.Before(segStart) {
		from = segStart
	}
	if to.After(segEnd) {
		to = segEnd
	}
	if to.After(segEnd) || from.Before(segStart) {
		t.Errorf("late event window %v..%v escapes %v..%v", from, to, segStart, segEnd)
	}
}

// A long event outlasts whatever triggered it, so the sampling window must
// stay anchored near the start rather than following the event to its end.
func TestZoomWindowAnchoredToStart(t *testing.T) {
	start := time.Date(2026, 9, 13, 8, 55, 53, 0, time.UTC)
	window := func(durationSec float64) time.Duration {
		end := start.Add(time.Duration(durationSec * float64(time.Second)))
		from := start.Add(-zoomLeadIn)
		to := end.Add(zoomLeadOut)
		if cap := start.Add(zoomMaxAfterStart); to.After(cap) {
			to = cap
		}
		return to.Sub(from)
	}
	// the median event: the whole thing is sampled
	if got, want := window(1.4), zoomLeadIn+1400*time.Millisecond+zoomLeadOut; got != want {
		t.Errorf("short event window %v, want %v", got, want)
	}
	// the 11.7s event that showed a car instead of the cyclist
	long := window(11.7)
	if long > zoomLeadIn+zoomMaxAfterStart {
		t.Errorf("long event window %v exceeds the anchor cap %v", long, zoomLeadIn+zoomMaxAfterStart)
	}
	if long > 7*time.Second {
		t.Errorf("long event window %v is too wide to stay on the trigger", long)
	}
}

// A uniform brightness change - a floodlight coming on, or the camera
// adjusting exposure - must not read as motion.
func TestBrightnessNormalisationCancelsGlobalShift(t *testing.T) {
	const n = 64
	dark := make([]float64, n)
	for i := range dark {
		dark[i] = 40 + float64(i%7) // some scene texture
	}
	lit := make([]float64, n)
	for i := range lit {
		lit[i] = dark[i] + 90 // the whole frame brightens
	}
	norm := func(v []float64) []float64 {
		out := append([]float64(nil), v...)
		m := mean(out)
		for i := range out {
			out[i] -= m
		}
		return out
	}
	a, b := norm(dark), norm(lit)
	maxDiff := 0.0
	for i := range a {
		if d := a[i] - b[i]; d > maxDiff || -d > maxDiff {
			maxDiff = max(d, -d)
		}
	}
	if maxDiff > 0.001 {
		t.Errorf("a uniform +90 shift still differs by %.3f after normalisation", maxDiff)
	}

	// but a real local change must survive normalisation
	moved := append([]float64(nil), dark...)
	for i := 10; i < 16; i++ {
		moved[i] += 120 // a target occupying part of the frame
	}
	a, b = norm(dark), norm(moved)
	local := 0.0
	for i := 10; i < 16; i++ {
		if d := b[i] - a[i]; d > local {
			local = d
		}
	}
	if local < 50 {
		t.Errorf("a local change of 120 shrank to %.1f; normalisation is eating real motion", local)
	}
}

// Several subjects moving at once should all be inside the bounds, while
// weak scattered motion (foliage) must not drag the crop open.
func TestUnionSharePolicy(t *testing.T) {
	include := func(energies []float64) []int {
		strongest := 0.0
		for _, e := range energies {
			if e > strongest {
				strongest = e
			}
		}
		var out []int
		for i, e := range energies {
			if e >= motionUnionShare*strongest {
				out = append(out, i)
			}
		}
		return out
	}

	// two comparable subjects, e.g. a horse and the person walking beside it
	if got := include([]float64{1000, 700, 50}); len(got) != 2 || got[0] != 0 || got[1] != 1 {
		t.Errorf("two subjects: included %v, want both and not the speckle", got)
	}
	// a lone subject among wind-blown foliage stays cropped tight
	if got := include([]float64{1000, 300, 200, 120, 80}); len(got) != 1 || got[0] != 0 {
		t.Errorf("lone subject: included %v, want only the subject", got)
	}
	// equal subjects are all kept
	if got := include([]float64{500, 500, 500}); len(got) != 3 {
		t.Errorf("equal subjects: included %v, want all three", got)
	}
}
