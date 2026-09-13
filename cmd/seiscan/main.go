// Command seiscan dumps SEI NAL units found in recorded video segments,
// with wall-clock timestamps, for reverse-engineering in-stream metadata.
//
//	seiscan -db recordings/index.db -camera cam1 [-from RFC3339] [-to RFC3339] [-hex 64]
package main

import (
	"context"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"

	"github.com/catphish/openhiknvr/internal/store"
)

func main() {
	dbPath := flag.String("db", "recordings/index.db", "index database")
	camera := flag.String("camera", "", "camera name (default: all)")
	fromS := flag.String("from", "", "start time (RFC3339), default 24h ago")
	toS := flag.String("to", "", "end time (RFC3339), default now")
	hexN := flag.Int("hex", 64, "bytes of payload to print as hex (0 = all)")
	stats := flag.Bool("stats", false, "only print counts per segment")
	flag.Parse()

	st, err := store.Open(*dbPath)
	if err != nil {
		log.Fatal(err)
	}
	defer st.Close()
	root := filepath.Dir(*dbPath)
	to := time.Now()
	from := to.Add(-24 * time.Hour)
	if *fromS != "" {
		if from, err = time.Parse(time.RFC3339, *fromS); err != nil {
			log.Fatal(err)
		}
	}
	if *toS != "" {
		if to, err = time.Parse(time.RFC3339, *toS); err != nil {
			log.Fatal(err)
		}
	}
	ctx := context.Background()
	cams := []string{*camera}
	if *camera == "" {
		cams = st.Cameras(ctx)
	}
	total := 0
	for _, cam := range cams {
		segs, err := st.Segments(ctx, cam, "video", from.UnixMilli(), to.UnixMilli())
		if err != nil {
			log.Fatal(err)
		}
		for _, seg := range segs {
			n, err := scanSegment(ctx, st, root, &seg, *hexN, *stats)
			if err != nil {
				log.Printf("%s: %v", seg.Path, err)
			}
			if *stats {
				fmt.Printf("%s  %s  SEI NALs: %d\n", time.UnixMilli(seg.StartMS).Format("2006-01-02 15:04:05"), seg.Path, n)
			}
			total += n
		}
	}
	fmt.Fprintf(os.Stderr, "%d SEI NAL units\n", total)
}

func scanSegment(ctx context.Context, st *store.Store, root string, seg *store.Segment, hexN int, statsOnly bool) (int, error) {
	f, err := os.Open(filepath.Join(root, seg.Path))
	if err != nil {
		return 0, err
	}
	defer f.Close()
	frags, err := st.Fragments(ctx, seg.ID, 0, 0)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, fr := range frags {
		buf := make([]byte, fr.Size)
		if _, err := f.ReadAt(buf, fr.Offset); err != nil {
			return count, err
		}
		var parts fmp4.Parts
		if err := parts.Unmarshal(buf); err != nil {
			return count, fmt.Errorf("fragment %d: %w", fr.Seq, err)
		}
		for _, p := range parts {
			for _, tr := range p.Tracks {
				dts := int64(tr.BaseTime)
				for _, smp := range tr.Samples {
					wall := time.UnixMilli(seg.StartMS).Add(time.Duration(dts) * time.Second / time.Duration(seg.Timescale))
					for _, nalu := range avccNALUs(smp.Payload) {
						t := h265.NALUType((nalu[0] >> 1) & 0x3f)
						if t != h265.NALUType_PREFIX_SEI_NUT && t != h265.NALUType_SUFFIX_SEI_NUT {
							continue
						}
						count++
						if statsOnly {
							continue
						}
						printSEI(wall, t, nalu)
					}
					dts += int64(smp.Duration)
				}
			}
		}
	}
	return count, nil
}

// avccNALUs splits a length-prefixed sample into NAL units.
func avccNALUs(b []byte) [][]byte {
	var out [][]byte
	for len(b) >= 4 {
		n := int(b[0])<<24 | int(b[1])<<16 | int(b[2])<<8 | int(b[3])
		if n <= 0 || 4+n > len(b) {
			break
		}
		out = append(out, b[4:4+n])
		b = b[4+n:]
	}
	return out
}

type seiMessage struct {
	payloadType int
	payload     []byte
}

// parseSEI walks the sei_message()s of an SEI NAL unit (header included).
func parseSEI(nalu []byte) []seiMessage {
	rbsp := unescape(nalu[2:])
	var out []seiMessage
	pos := 0
	for pos < len(rbsp) {
		if rbsp[pos] == 0x80 && pos == len(rbsp)-1 {
			break // rbsp_trailing_bits
		}
		pt := 0
		for pos < len(rbsp) && rbsp[pos] == 0xff {
			pt += 255
			pos++
		}
		if pos >= len(rbsp) {
			break
		}
		pt += int(rbsp[pos])
		pos++
		ps := 0
		for pos < len(rbsp) && rbsp[pos] == 0xff {
			ps += 255
			pos++
		}
		if pos >= len(rbsp) {
			break
		}
		ps += int(rbsp[pos])
		pos++
		if pos+ps > len(rbsp) {
			ps = len(rbsp) - pos
		}
		out = append(out, seiMessage{payloadType: pt, payload: rbsp[pos : pos+ps]})
		pos += ps
	}
	return out
}

func printSEI(wall time.Time, t h265.NALUType, nalu []byte) {
	kind := "prefix"
	if t == h265.NALUType_SUFFIX_SEI_NUT {
		kind = "suffix"
	}
	var limit int
	if fl := flag.Lookup("hex"); fl != nil {
		fmt.Sscanf(fl.Value.String(), "%d", &limit)
	}
	for _, m := range parseSEI(nalu) {
		show := m.payload
		if limit > 0 && len(show) > limit {
			show = show[:limit]
		}
		fmt.Printf("%s %s payloadType=%d size=%d %s\n", wall.Format("15:04:05.000"), kind, m.payloadType, len(m.payload), hex.EncodeToString(show))
		if m.payloadType == 5 && len(m.payload) >= 16 {
			fmt.Printf("    uuid=%s ascii=%q\n", hex.EncodeToString(m.payload[:16]), printable(m.payload[16:]))
		}
	}
}

func unescape(b []byte) []byte {
	out := make([]byte, 0, len(b))
	zeros := 0
	for _, c := range b {
		if zeros >= 2 && c == 3 {
			zeros = 0
			continue
		}
		out = append(out, c)
		if c == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

func printable(b []byte) string {
	if len(b) > 48 {
		b = b[:48]
	}
	out := make([]byte, len(b))
	for i, c := range b {
		if c >= 32 && c < 127 {
			out[i] = c
		} else {
			out[i] = '.'
		}
	}
	return string(out)
}
