package recorder

import (
	"log"
	"time"
)

// clockMap converts RTP timestamps to server wall-clock time.
//
// The camera sends no RTCP sender reports, so there is no in-band absolute
// time. We anchor the RTP clock to the server clock on the first packet and
// then, once a minute, nudge the anchor by the change in the minimum observed
// (arrival time - mapped time). The minimum over a window approximates the
// fixed pipeline latency, so its movement is clock drift. A sustained jump of
// more than jumpThreshold (system clock stepped, camera restarted its RTP
// clock) re-anchors immediately.
//
// All times are handled as wall-clock readings (monotonic reading stripped),
// otherwise a step of the system clock would be invisible.
type clockMap struct {
	name    string
	rate    int64
	init    bool
	base    time.Time
	basePTS int64

	winStart time.Time
	minSkew  time.Duration
	haveMin  bool
	refSkew  time.Duration
	haveRef  bool
	jumpN    int
}

const (
	clockWindow   = time.Minute
	jumpThreshold = 2 * time.Second
	jumpSamples   = 10 // consecutive out-of-range samples before re-anchoring
)

func (m *clockMap) wall(pts int64, now time.Time) time.Time {
	now = now.Round(0) // strip monotonic reading
	if !m.init {
		m.init = true
		m.base, m.basePTS, m.winStart = now, pts, now
	}
	w := m.base.Add(ticksToDuration(pts-m.basePTS, m.rate))
	skew := now.Sub(w)

	if m.haveRef {
		if d := skew - m.refSkew; d > jumpThreshold || d < -jumpThreshold {
			m.jumpN++
			if m.jumpN >= jumpSamples {
				log.Printf("[%s] clock jumped by %v (system clock stepped?); re-anchoring", m.name, d.Round(time.Millisecond))
				m.base = m.base.Add(d)
				w = w.Add(d)
				skew = m.refSkew
				m.winStart, m.haveMin, m.jumpN = now, false, 0
			}
		} else {
			m.jumpN = 0
		}
	}

	if !m.haveMin || skew < m.minSkew {
		m.minSkew, m.haveMin = skew, true
	}
	if now.Sub(m.winStart) >= clockWindow {
		if !m.haveRef {
			m.refSkew, m.haveRef = m.minSkew, true
		} else if d := m.minSkew - m.refSkew; d != 0 {
			m.base = m.base.Add(d)
		}
		m.winStart, m.haveMin = now, false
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
