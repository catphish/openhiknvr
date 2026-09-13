package recorder

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"

	"github.com/catphish/openhiknvr/internal/store"
)

// sample is one media sample waiting to be written into a fragment.
type sample struct {
	dts      int64 // in track timescale units, session-relative
	ptsDelta int32
	sync     bool
	payload  []byte
	ntp      time.Time
}

// segmenter writes one track into fragmented-MP4 files and indexes them.
//
// Files are append-only: an init section (ftyp+moov) followed by moof+mdat
// fragments. A fragment is cut every fragDur of media time and at every
// sync sample; a new file is started at the first sync sample after segDur.
type segmenter struct {
	st        *store.Store
	camera    string
	track     string
	rootDir   string
	timescale uint32
	segDur    time.Duration
	fragDur   time.Duration
	cutOnSync bool // start a fragment at every sync sample (video keyframes)
	codec     codecs.Codec
	codecStr  string
	colr      *Colr // colour signalling added to the sample entry, if known
	width     int
	height    int

	f        *os.File
	seg      *store.Segment
	fileDTS0 int64 // DTS of first sample in file
	nextSeq  int

	pending   *sample  // last sample received; its duration is known once the next arrives
	frag      []sample // samples of the fragment being accumulated
	durations []uint32 // durations of frag[i]
	fragSize  int
	buf       seekablebuffer.Buffer
	forceNew  bool
}

func newSegmenter(st *store.Store, rootDir, camera, track string, timescale uint32, segDur, fragDur time.Duration) *segmenter {
	return &segmenter{st: st, rootDir: rootDir, camera: camera, track: track, timescale: timescale, segDur: segDur, fragDur: fragDur,
		cutOnSync: track == "video"}
}

// setCodec sets the codec used for the next file's init section. Changing
// it mid-file forces a new file at the next sync sample.
func (s *segmenter) setCodec(c codecs.Codec, codecStr string, colr *Colr, w, h int) {
	if s.f != nil && s.codecStr != codecStr {
		s.forceNew = true
	}
	s.codec, s.codecStr, s.colr, s.width, s.height = c, codecStr, colr, w, h
}

// write queues a sample. dts/pts are in timescale units and must be monotonic
// in dts; ntp is the wall-clock time of the sample.
func (s *segmenter) write(smp sample) error {
	if s.pending != nil {
		dur := smp.dts - s.pending.dts
		if dur <= 0 {
			// duplicate/out-of-order timestamp; give it a nominal duration
			dur = 1
		}
		if err := s.push(*s.pending, uint32(dur)); err != nil {
			return err
		}
	}
	p := smp
	s.pending = &p
	return nil
}

// push adds a completed sample (duration known) to the current fragment,
// flushing the fragment / rotating the file first if this sample starts a
// new one.
func (s *segmenter) push(smp sample, dur uint32) error {
	if s.f == nil {
		if !smp.sync || s.codec == nil {
			return nil // wait for a sync sample to start a file
		}
		if err := s.openFile(smp); err != nil {
			return err
		}
	} else if smp.sync && (s.forceNew || ticksToDuration(smp.dts-s.fileDTS0, int64(s.timescale)) >= s.segDur) {
		if err := s.closeFile(); err != nil {
			return err
		}
		if err := s.openFile(smp); err != nil {
			return err
		}
	} else if len(s.frag) > 0 && ((smp.sync && s.cutOnSync) || ticksToDuration(smp.dts-s.frag[0].dts, int64(s.timescale)) >= s.fragDur) {
		if err := s.flushFragment(); err != nil {
			return err
		}
	}
	s.frag = append(s.frag, smp)
	s.fragSize += len(smp.payload)
	s.durations = append(s.durations, dur)
	return nil
}

func (s *segmenter) openFile(first sample) error {
	t := first.ntp
	rel := filepath.Join(s.camera, t.UTC().Format("2006-01-02"), t.UTC().Format("150405.000")+"."+s.track+".mp4")
	abs := filepath.Join(s.rootDir, rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(abs, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	init := fmp4.Init{Tracks: []*fmp4.InitTrack{{ID: 1, TimeScale: s.timescale, Codec: s.codec}}}
	s.buf.Reset()
	if err := init.Marshal(&s.buf); err != nil {
		f.Close()
		return err
	}
	initBytes := s.buf.Bytes()
	if s.colr != nil {
		patched, err := AddColr(initBytes, *s.colr)
		if err != nil {
			log.Printf("[%s/%s] colr: %v", s.camera, s.track, err)
		} else {
			initBytes = patched
		}
	}
	if _, err := f.Write(initBytes); err != nil {
		f.Close()
		return err
	}
	seg := &store.Segment{
		Camera: s.camera, Track: s.track, Path: rel,
		StartMS: t.UnixMilli(), EndMS: t.UnixMilli(),
		InitSize: int64(len(initBytes)), Timescale: int(s.timescale), Codec: s.codecStr, Width: s.width, Height: s.height,
	}
	if err := s.st.InsertSegment(seg); err != nil {
		f.Close()
		return err
	}
	s.f, s.seg, s.fileDTS0, s.nextSeq, s.forceNew = f, seg, first.dts, 0, false
	log.Printf("[%s/%s] new segment %s (%s)", s.camera, s.track, rel, s.codecStr)
	return nil
}

func (s *segmenter) flushFragment() error {
	if len(s.frag) == 0 {
		return nil
	}
	first := s.frag[0]
	samples := make([]*fmp4.Sample, len(s.frag))
	var total uint64
	for i := range s.frag {
		samples[i] = &fmp4.Sample{
			Duration:        s.durations[i],
			PTSOffset:       s.frag[i].ptsDelta,
			IsNonSyncSample: !s.frag[i].sync,
			Payload:         s.frag[i].payload,
		}
		total += uint64(s.durations[i])
	}
	part := fmp4.Part{
		SequenceNumber: uint32(s.nextSeq + 1),
		Tracks:         []*fmp4.PartTrack{{ID: 1, BaseTime: uint64(first.dts - s.fileDTS0), Samples: samples}},
	}
	s.buf.Reset()
	if err := part.Marshal(&s.buf); err != nil {
		return err
	}
	off, err := s.f.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	if _, err := s.f.Write(s.buf.Bytes()); err != nil {
		return err
	}
	fr := &store.Fragment{
		SegmentID:  s.seg.ID,
		Seq:        s.nextSeq,
		StartMS:    first.ntp.UnixMilli(),
		DurationMS: int64(total) * 1000 / int64(s.timescale),
		Offset:     off,
		Size:       int64(s.buf.Len()),
		TFDT:       first.dts - s.fileDTS0,
		Keyframe:   first.sync,
	}
	if err := s.st.AddFragment(fr); err != nil {
		return err
	}
	s.nextSeq++
	s.frag = s.frag[:0]
	s.durations = s.durations[:0]
	s.fragSize = 0
	return nil
}

func (s *segmenter) closeFile() error {
	if s.f == nil {
		return nil
	}
	err := s.flushFragment()
	if e := s.f.Close(); err == nil {
		err = e
	}
	if e := s.st.CompleteSegment(s.seg.ID); err == nil {
		err = e
	}
	s.f, s.seg = nil, nil
	return err
}

// close flushes everything (the pending sample gets the previous duration)
// and finishes the current file. The segmenter can be reused afterwards.
func (s *segmenter) close() error {
	if s.pending != nil {
		dur := uint32(s.timescale / 25)
		if n := len(s.durations); n > 0 {
			dur = s.durations[n-1]
		}
		if err := s.push(*s.pending, dur); err != nil {
			log.Printf("[%s/%s] flush: %v", s.camera, s.track, err)
		}
		s.pending = nil
	}
	return s.closeFile()
}

// String implements fmt.Stringer.
func (s *segmenter) String() string { return fmt.Sprintf("%s/%s", s.camera, s.track) }
