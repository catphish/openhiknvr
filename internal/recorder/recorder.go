// Package recorder pulls RTSP streams from cameras and writes them to
// fragmented-MP4 files without decoding.
package recorder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtph265"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/g711"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/pion/rtp"

	"github.com/catphish/openhiknvr/internal/config"
	"github.com/catphish/openhiknvr/internal/store"
)

// Recorder records one camera.
type Recorder struct {
	cfg  config.Camera
	st   *store.Store
	root string

	// Stats, read by the web layer.
	Status Status
}

// Status is the live state of a recorder.
type Status struct {
	Connected bool      `json:"connected"`
	Since     time.Time `json:"since"`
	LastError string    `json:"last_error,omitempty"`
	Codec     string    `json:"codec,omitempty"`
	Width     int       `json:"width,omitempty"`
	Height    int       `json:"height,omitempty"`
	FPS       float64   `json:"fps,omitempty"`
	Bytes     int64     `json:"bytes"`
	LastFrame time.Time `json:"last_frame"`
}

// New creates a recorder for a camera.
func New(cfg config.Camera, st *store.Store, storageDir string) *Recorder {
	return &Recorder{cfg: cfg, st: st, root: storageDir}
}

// Run records until ctx is cancelled, reconnecting on errors.
func (r *Recorder) Run(ctx context.Context) {
	backoff := time.Second
	for {
		start := time.Now()
		err := r.runOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		r.Status.Connected = false
		r.Status.LastError = err.Error()
		log.Printf("[%s] disconnected: %v", r.cfg.Name, err)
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

func (r *Recorder) runOnce(ctx context.Context) error {
	u, err := base.ParseURL(r.cfg.RTSPURL())
	if err != nil {
		return err
	}
	proto := gortsplib.ProtocolTCP
	c := &gortsplib.Client{
		Scheme:      u.Scheme,
		Host:        u.Host,
		Protocol:    &proto,
		ReadTimeout: 15 * time.Second,
		UserAgent:   "openhiknvr",
		OnPacketsLost: func(lost uint64) {
			log.Printf("[%s] %d RTP packets lost", r.cfg.Name, lost)
		},
		OnDecodeError: func(err error) {
			log.Printf("[%s] decode error: %v", r.cfg.Name, err)
		},
	}
	if r.cfg.RTSPTunnel {
		c.Tunnel = gortsplib.TunnelHTTP
	}
	if err := c.Start(); err != nil {
		return err
	}
	defer c.Close()

	desc, _, err := c.Describe(u)
	if err != nil {
		return err
	}

	var vf *format.H265
	vm := desc.FindFormat(&vf)
	if vm == nil {
		return errors.New("no H.265 video track in stream (other codecs not supported yet)")
	}
	if _, err := c.Setup(desc.BaseURL, vm, 0, 0); err != nil {
		return err
	}

	var af *format.G711
	var am *description.Media
	if *r.cfg.RecordAudio {
		am = desc.FindFormat(&af)
		if am == nil {
			log.Printf("[%s] no G.711 audio track; audio not recorded", r.cfg.Name)
		} else if _, err := c.Setup(desc.BaseURL, am, 0, 0); err != nil {
			return err
		}
	}

	// One goroutine per track does the file/database work so that the RTSP
	// reader never blocks on disk.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errc := make(chan error, 2)

	sess := &session{align: &avAlign{}}
	sess.videoClock = &clockMap{name: r.cfg.Name + "/video", rate: int64(vf.ClockRate())}

	video := newTrackWriter(ctx, errc, newSegmenter(r.st, r.root, r.cfg.Name, "video", 90000, r.cfg.SegmentDuration(), r.cfg.FragmentDuration()))
	defer video.close()
	if err := r.setupVideo(c, vm, vf, video, sess); err != nil {
		return err
	}

	if am != nil {
		audio := newTrackWriter(ctx, errc, newSegmenter(r.st, r.root, r.cfg.Name, "audio", uint32(af.ClockRate()), r.cfg.SegmentDuration(), r.cfg.FragmentDuration()))
		defer audio.close()
		if err := r.setupAudio(c, am, af, audio, sess); err != nil {
			return err
		}
	}

	res, err := c.Play(nil)
	if err != nil {
		return err
	}
	if am != nil {
		sess.align.setFromPlay(res, vm, am, vf.ClockRate(), af.ClockRate())
		if sess.align.isReady() {
			log.Printf("[%s] audio aligned to video via RTP-Info", r.cfg.Name)
		} else {
			log.Printf("[%s] no usable RTP-Info; audio timed by arrival", r.cfg.Name)
		}
	}
	r.Status.Connected = true
	r.Status.Since = time.Now()
	r.Status.LastError = ""
	log.Printf("[%s] recording %s", r.cfg.Name, u.Host)

	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return err
	case err := <-errc:
		return fmt.Errorf("writer: %w", err)
	}
}

// session holds state shared between the tracks of one RTSP session.
type session struct {
	videoClock *clockMap // RTP (90 kHz) -> wall clock, keyed on unwrapped RTP timestamps
	align      *avAlign
	vUnwrap    rtpUnwrapper
	aUnwrap    rtpUnwrapper
	firstV     int64
	firstA     int64
	haveFirstV bool
	haveFirstA bool
}

func (r *Recorder) setupVideo(c *gortsplib.Client, medi *description.Media, forma *format.H265, w *trackWriter, sess *session) error {
	dec, err := forma.CreateDecoder()
	if err != nil {
		return err
	}
	var vps, sps, pps []byte = forma.VPS, forma.SPS, forma.PPS
	var codecStr string
	dtsx := &h265.DTSExtractor{}
	dtsx.Initialize()
	applyParams := func() {
		if sps == nil || pps == nil || vps == nil {
			return
		}
		var s h265.SPS
		if err := s.Unmarshal(sps); err != nil {
			log.Printf("[%s] bad SPS: %v", r.cfg.Name, err)
			return
		}
		cs := hevcCodecString(&s)
		if cs == codecStr {
			return
		}
		codecStr = cs
		r.Status.Codec, r.Status.Width, r.Status.Height, r.Status.FPS = cs, s.Width(), s.Height(), s.FPS()
		var colr *Colr
		if c, ok := ColrFromSPS(&s); ok {
			colr = &c
		}
		log.Printf("[%s] video %dx%d %s %.2ffps colr=%v", r.cfg.Name, s.Width(), s.Height(), cs, s.FPS(), colr)
		w.send(func(seg *segmenter) {
			seg.setCodec(&codecs.H265{VPS: bytes.Clone(vps), SPS: bytes.Clone(sps), PPS: bytes.Clone(pps)}, cs, colr, s.Width(), s.Height())
		})
	}
	applyParams()

	clock := sess.videoClock
	var auStart time.Time
	// After packet loss every frame up to the next keyframe is undecodable;
	// report that once per burst rather than once per frame.
	var dropping bool
	var dropped int
	var seiSeen bool
	drop := func(err error) {
		if !dropping {
			log.Printf("[%s] %v; dropping frames until the next keyframe", r.cfg.Name, err)
			dropping = true
		}
		dropped++
	}
	c.OnPacketRTP(medi, forma, func(pkt *rtp.Packet) {
		// PacketPTS must see every packet: it locks onto the stream at the
		// first packet of a keyframe.
		pts, ok := c.PacketPTS(medi, pkt)
		if !ok {
			return
		}
		if auStart.IsZero() {
			auStart = time.Now() // arrival of the first packet of this access unit
		}
		vts := sess.vUnwrap.ext(pkt.Timestamp)
		if !sess.haveFirstV {
			sess.firstV, sess.haveFirstV = vts, true
		}
		au, err := dec.Decode(pkt)
		if err != nil {
			if !errors.Is(err, rtph265.ErrNonStartingPacketAndNoPrevious) && !errors.Is(err, rtph265.ErrMorePacketsNeeded) {
				drop(err)
				auStart = time.Time{}
			}
			return
		}
		ntp := clock.wall(vts, auStart)
		auStart = time.Time{}

		// pick up in-band parameter sets, strip them and AUDs from the sample
		filtered := make([][]byte, 0, len(au))
		changed := false
		for _, nalu := range au {
			switch t := naluType(nalu); t {
			case h265.NALUType_PREFIX_SEI_NUT, h265.NALUType_SUFFIX_SEI_NUT:
				if !seiSeen {
					seiSeen = true
					log.Printf("[%s] stream carries SEI NAL units (type %d, %d bytes); kept in recording", r.cfg.Name, t, len(nalu))
				}
				filtered = append(filtered, nalu)
			case h265.NALUType_VPS_NUT:
				if !bytes.Equal(nalu, vps) {
					vps, changed = nalu, true
				}
			case h265.NALUType_SPS_NUT:
				if !bytes.Equal(nalu, sps) {
					sps, changed = nalu, true
				}
			case h265.NALUType_PPS_NUT:
				if !bytes.Equal(nalu, pps) {
					pps, changed = nalu, true
				}
			case h265.NALUType_AUD_NUT:
			default:
				filtered = append(filtered, nalu)
			}
		}
		if changed {
			applyParams()
		}
		if len(filtered) == 0 {
			return
		}

		dts, err := dtsx.Extract(au, pts)
		if err != nil {
			drop(err)
			return
		}
		if dropping {
			log.Printf("[%s] resumed at keyframe after dropping %d frames", r.cfg.Name, dropped)
			dropping, dropped = false, 0
		}
		payload, err := h264.AVCC(filtered).Marshal()
		if err != nil {
			log.Printf("[%s] avcc: %v", r.cfg.Name, err)
			return
		}
		r.Status.Bytes += int64(len(payload))
		r.Status.LastFrame = time.Now()
		w.write(sample{dts: dts, ptsDelta: int32(pts - dts), sync: h265.IsRandomAccess(au), payload: payload, ntp: ntp})
	})
	return nil
}

func (r *Recorder) setupAudio(c *gortsplib.Client, medi *description.Media, forma *format.G711, w *trackWriter, sess *session) error {
	dec, err := forma.CreateDecoder()
	if err != nil {
		return err
	}
	if !forma.MULaw {
		log.Printf("[%s] A-law audio; storing as 16-bit PCM", r.cfg.Name)
	}
	w.send(func(seg *segmenter) {
		seg.setCodec(&codecs.LPCM{BitDepth: 16, SampleRate: forma.SampleRate, ChannelCount: forma.ChannelCount}, "pcm_s16be", nil, 0, 0)
	})
	// Fallback clock, only used when the camera gives no RTP-Info.
	own := &clockMap{name: r.cfg.Name + "/audio", rate: int64(forma.ClockRate())}
	c.OnPacketRTP(medi, forma, func(pkt *rtp.Packet) {
		pts, ok := c.PacketPTS(medi, pkt)
		if !ok {
			return
		}
		raw, err := dec.Decode(pkt)
		if err != nil {
			return
		}
		ats := sess.aUnwrap.ext(pkt.Timestamp)
		if !sess.haveFirstA {
			sess.firstA, sess.haveFirstA = ats, true
		}
		var ntp time.Time
		if sess.haveFirstV && sess.align.isReady() {
			vt, ok := sess.align.videoTicks(ats, sess.firstA, sess.firstV)
			if !ok {
				return
			}
			if ntp, ok = sess.videoClock.at(vt); !ok {
				return // video clock not anchored yet
			}
		} else {
			ntp = own.wall(ats, time.Now())
		}
		var pcm []byte
		if forma.MULaw {
			pcm = g711.DecodeMulaw(raw)
		} else {
			pcm = g711.DecodeAlaw(raw)
		}
		w.write(sample{dts: pts, sync: true, payload: pcm, ntp: ntp})
	})
	return nil
}

// trackWriter runs a segmenter on its own goroutine.
type trackWriter struct {
	ch   chan func(*segmenter)
	done chan struct{}
}

func newTrackWriter(ctx context.Context, errc chan<- error, seg *segmenter) *trackWriter {
	w := &trackWriter{ch: make(chan func(*segmenter), 512), done: make(chan struct{})}
	go func() {
		defer close(w.done)
		defer func() {
			if err := seg.close(); err != nil {
				log.Printf("[%s] close: %v", seg, err)
			}
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case fn, ok := <-w.ch:
				if !ok {
					return
				}
				fn(seg)
			}
		}
	}()
	return w
}

func (w *trackWriter) send(fn func(*segmenter)) { w.ch <- fn }

func (w *trackWriter) write(smp sample) {
	w.ch <- func(seg *segmenter) {
		if err := seg.write(smp); err != nil {
			log.Printf("[%s] write: %v", seg, err)
		}
	}
}

func (w *trackWriter) close() {
	close(w.ch)
	<-w.done
}
