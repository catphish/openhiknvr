package recorder

import (
	"strings"
	"sync"

	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/headers"
)

// rtpUnwrapper extends 32-bit RTP timestamps to 64 bits.
type rtpUnwrapper struct {
	init bool
	last int64
}

func (u *rtpUnwrapper) ext(ts uint32) int64 {
	if !u.init {
		u.init, u.last = true, int64(ts)
		return u.last
	}
	u.last += int64(int32(ts - uint32(u.last)))
	return u.last
}

// avAlign converts audio RTP timestamps to the video RTP clock using the
// RTP-Info header of the PLAY response, whose rtptime values for the two
// tracks refer to the same instant. This gives exact A/V alignment without
// RTCP sender reports.
type avAlign struct {
	mu        sync.Mutex
	ready     bool
	videoRTP  uint32 // rtptime of the video track at the play point
	audioRTP  uint32
	videoRate int64
	audioRate int64
	vExt      int64 // videoRTP as an extended timestamp
	aExt      int64
	vInit     bool
	aInit     bool
}

// setFromPlay parses RTP-Info and records the rtptime of each track.
func (a *avAlign) setFromPlay(res *base.Response, video, audio *description.Media, videoRate, audioRate int) {
	var info headers.RTPInfo
	if err := info.Unmarshal(res.Header["RTP-Info"]); err != nil {
		return
	}
	var v, au *uint32
	for _, e := range info {
		if e.Timestamp == nil {
			continue
		}
		switch {
		case matchesControl(e.URL, video):
			v = e.Timestamp
		case audio != nil && matchesControl(e.URL, audio):
			au = e.Timestamp
		}
	}
	if v == nil || au == nil {
		return
	}
	a.mu.Lock()
	a.videoRTP, a.audioRTP, a.videoRate, a.audioRate, a.ready = *v, *au, int64(videoRate), int64(audioRate), true
	a.mu.Unlock()
}

// isReady reports whether RTP-Info has been recorded.
func (a *avAlign) isReady() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ready
}

// matchesControl compares the last path segment (e.g. "trackID=1") of an
// RTP-Info URL with the media's control attribute; hosts and ports differ
// between the SDP and RTP-Info on some cameras.
func matchesControl(url string, medi *description.Media) bool {
	last := func(s string) string {
		s = strings.TrimRight(s, "/")
		if i := strings.LastIndex(s, "/"); i >= 0 {
			s = s[i+1:]
		}
		return s
	}
	ctl := last(medi.Control)
	return ctl != "" && ctl == last(url)
}

// videoTicks converts an extended audio timestamp to the equivalent
// extended video timestamp. firstV/firstA are the extended timestamps of
// the first packet of each track (used to place rtptime on the same scale).
// ok is false until RTP-Info is known.
func (a *avAlign) videoTicks(audioExt, firstA, firstV int64) (int64, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.ready {
		return 0, false
	}
	if !a.aInit {
		a.aExt = firstA + int64(int32(a.audioRTP-uint32(firstA)))
		a.aInit = true
	}
	if !a.vInit {
		a.vExt = firstV + int64(int32(a.videoRTP-uint32(firstV)))
		a.vInit = true
	}
	d := audioExt - a.aExt // audio ticks since the play point
	return a.vExt + d*a.videoRate/a.audioRate, true
}
