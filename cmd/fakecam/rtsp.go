package main

import (
	"bytes"
	"log"
	"math"
	"os"
	"sync"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/g711"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
)

// splitAnnexB splits an Annex-B H.265 elementary stream into access units.
func splitAnnexB(data []byte) [][][]byte {
	var nalus [][]byte
	for i := 0; ; {
		j := bytes.Index(data[i:], []byte{0, 0, 1})
		if j < 0 {
			break
		}
		start := i + j + 3
		k := bytes.Index(data[start:], []byte{0, 0, 1})
		end := len(data)
		if k >= 0 {
			end = start + k
			if end > start && data[end-1] == 0 { // 4-byte start code
				end--
			}
		}
		if end > start {
			nalus = append(nalus, data[start:end])
		}
		if k < 0 {
			break
		}
		i = end
	}
	var aus [][][]byte
	var cur [][]byte
	hasVCL := false
	for _, n := range nalus {
		t := h265.NALUType((n[0] >> 1) & 0x3f)
		vcl := t < 32
		firstSlice := vcl && len(n) > 2 && n[2]&0x80 != 0
		if hasVCL && (!vcl || firstSlice) && t != h265.NALUType_SUFFIX_SEI_NUT {
			aus = append(aus, cur)
			cur, hasVCL = nil, false
		}
		cur = append(cur, n)
		if vcl {
			hasVCL = true
		}
	}
	if len(cur) > 0 {
		aus = append(aus, cur)
	}
	return aus
}

func paramSets(aus [][][]byte) (vps, sps, pps []byte) {
	for _, au := range aus {
		for _, n := range au {
			switch h265.NALUType((n[0] >> 1) & 0x3f) {
			case h265.NALUType_VPS_NUT:
				vps = n
			case h265.NALUType_SPS_NUT:
				sps = n
			case h265.NALUType_PPS_NUT:
				pps = n
			}
		}
		if vps != nil && sps != nil && pps != nil {
			return
		}
	}
	return
}

type rtspHandler struct {
	server *gortsplib.Server
	stream *gortsplib.ServerStream
	mu     sync.RWMutex
}

func (h *rtspHandler) OnConnOpen(*gortsplib.ServerHandlerOnConnOpenCtx) {
	log.Printf("rtsp: conn opened")
}
func (h *rtspHandler) OnConnClose(c *gortsplib.ServerHandlerOnConnCloseCtx) {
	log.Printf("rtsp: conn closed (%v)", c.Error)
}
func (h *rtspHandler) OnSessionOpen(*gortsplib.ServerHandlerOnSessionOpenCtx) {}
func (h *rtspHandler) OnSessionClose(*gortsplib.ServerHandlerOnSessionCloseCtx) {
	log.Printf("rtsp: session closed")
}
func (h *rtspHandler) OnDescribe(*gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return &base.Response{StatusCode: base.StatusOK}, h.stream, nil
}
func (h *rtspHandler) OnSetup(*gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return &base.Response{StatusCode: base.StatusOK}, h.stream, nil
}
func (h *rtspHandler) OnPlay(*gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	log.Printf("rtsp: PLAY")
	return &base.Response{StatusCode: base.StatusOK}, nil
}

// startRTSP serves the H.265 file in a loop at fps, with a tone as audio.
func startRTSP(addr, h265Path string, fps int, stop <-chan struct{}) error {
	data, err := os.ReadFile(h265Path)
	if err != nil {
		return err
	}
	aus := splitAnnexB(data)
	vps, sps, pps := paramSets(aus)
	log.Printf("rtsp: %d access units from %s", len(aus), h265Path)

	h := &rtspHandler{}
	h.mu.Lock()
	h.server = &gortsplib.Server{Handler: h, RTSPAddress: addr, WriteQueueSize: 8192}
	if err := h.server.Start(); err != nil {
		return err
	}
	vf := &format.H265{PayloadTyp: 96, VPS: vps, SPS: sps, PPS: pps}
	af := &format.G711{PayloadTyp: 0, MULaw: true, SampleRate: 8000, ChannelCount: 1}
	desc := &description.Session{Medias: []*description.Media{
		{Type: description.MediaTypeVideo, Formats: []format.Format{vf}},
		{Type: description.MediaTypeAudio, Formats: []format.Format{af}},
	}}
	h.stream = &gortsplib.ServerStream{Server: h.server, Desc: desc}
	if err := h.stream.Initialize(); err != nil {
		return err
	}
	h.mu.Unlock()

	go func() {
		venc, _ := vf.CreateEncoder()
		aenc, _ := af.CreateEncoder()
		frameDur := time.Second / time.Duration(fps)
		start := time.Now()
		var vts uint32 = 1000
		var ats uint32 = 5000
		var seq uint16
		var aseq uint16
		i := 0
		nextAudio := start
		for {
			select {
			case <-stop:
				return
			default:
			}
			// video frame
			pkts, err := venc.Encode(aus[i%len(aus)])
			if err == nil {
				for _, p := range pkts {
					p.Timestamp = vts
					p.SequenceNumber = seq
					seq++
					h.stream.WritePacketRTP(desc.Medias[0], p)
				}
			}
			vts += uint32(90000 / fps)
			i++
			// audio: 40 ms of 440 Hz tone per frame
			for now := time.Now(); !nextAudio.After(now.Add(frameDur)); nextAudio = nextAudio.Add(40 * time.Millisecond) {
				pcm := make([]byte, 640)
				for s := 0; s < 320; s++ {
					t := float64(int(ats)+s) / 8000
					v := int16(math.Sin(2*math.Pi*440*t) * 3000)
					pcm[2*s], pcm[2*s+1] = byte(uint16(v)>>8), byte(v)
				}
				enc, _ := g711.Mulaw(pcm).Marshal()
				apkts, err := aenc.Encode(enc)
				if err == nil {
					for _, p := range apkts {
						p.Timestamp = ats
						p.SequenceNumber = aseq
						aseq++
						h.stream.WritePacketRTP(desc.Medias[1], p)
					}
				}
				ats += 320
			}
			next := start.Add(time.Duration(i) * frameDur)
			if d := time.Until(next); d > 0 {
				time.Sleep(d)
			}
		}
	}()
	log.Printf("rtsp: serving on %s", addr)
	return nil
}
