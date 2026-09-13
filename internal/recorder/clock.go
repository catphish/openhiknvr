package recorder

import (
	"log"
	"time"
)

// clockMap converts RTP timestamps to server wall-clock time.
//
// The camera sends no RTCP sender reports, so there is no absolute time in
// the stream. The RTP clock is anchored to the server clock and corrected
// once per window using the *minimum* arrival skew seen in that window.
//
// The minimum is what makes this robust. Congestion, encoder bursts and a
// large keyframe all delay a frame, so they can only ever raise the skew,
// never lower it; the minimum over a window is therefore the true pipeline
// latency, unpolluted by jitter. Correcting toward it also repairs a bad
// initial anchor, which matters because the first frame after connecting is
// often a slow one.
//
// Times are handled as wall-clock readings (monotonic stripped), so that a
// step of the system clock is visible rather than hidden.
type clockMap struct {
	name    string
	rate    int64
	init    bool
	base    time.Time
	basePTS int64

	winStart  time.Time
	minSkew   time.Duration
	haveMin   bool
	corrected bool // the first correction has been applied
}

const (
	// How often the anchor is corrected. Short enough that a system clock
	// step is absorbed promptly, long enough to see a quiet moment between
	// bursts on a busy link.
	clockWindow = 20 * time.Second
	// The very first frame of a session is often a slow one, and until a
	// window has been observed its lateness is baked into the anchor. Make
	// that first window short so the exposure is a second or two, not twenty.
	firstWindow = 2 * time.Second
	// Corrections above this are reported: the clock moved, rather than the
	// stream drifting.
	stepThreshold = 2 * time.Second
)

func (m *clockMap) wall(pts int64, now time.Time) time.Time {
	now = now.Round(0) // strip the monotonic reading
	if !m.init {
		m.init = true
		m.base, m.basePTS, m.winStart = now, pts, now
	}
	w := m.base.Add(ticksToDuration(pts-m.basePTS, m.rate))

	if skew := now.Sub(w); !m.haveMin || skew < m.minSkew {
		m.minSkew, m.haveMin = skew, true
	}

	window := clockWindow
	if !m.corrected {
		window = firstWindow
	}
	if now.Sub(m.winStart) >= window && m.haveMin {
		// Shifting the anchor by the window minimum makes the promptest
		// frame map exactly to its arrival time; the next window's minimum
		// is then ~0 unless something really moved.
		if d := m.minSkew; d != 0 {
			if d > stepThreshold || d < -stepThreshold {
				log.Printf("[%s] clock moved by %v; re-anchoring", m.name, d.Round(time.Millisecond))
			}
			m.base = m.base.Add(d)
		}
		m.winStart, m.haveMin, m.corrected = now, false, true
	}
	return w
}

// at maps ticks to wall time using the current anchor, without updating the
// drift statistics (used for a track slaved to this clock).
func (m *clockMap) at(ticks int64) (time.Time, bool) {
	if !m.init {
		return time.Time{}, false
	}
	return m.base.Add(ticksToDuration(ticks-m.basePTS, m.rate)), true
}

// ticksToDuration converts clock ticks to a duration without overflowing for
// long sessions.
func ticksToDuration(ticks, rate int64) time.Duration {
	secs := ticks / rate
	rem := ticks % rate
	return time.Duration(secs)*time.Second + time.Duration(rem*int64(time.Second)/rate)
}
