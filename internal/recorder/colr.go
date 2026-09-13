package recorder

import (
	"encoding/binary"
	"fmt"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
)

// Colr describes the colour signalling written into the MP4 sample entry.
type Colr struct {
	Primaries, Transfer, Matrix uint8
	FullRange                   bool
}

// ColrFromSPS derives colr values from the SPS VUI. Unspecified values fall
// back to BT.709.
func ColrFromSPS(sps *h265.SPS) (Colr, bool) {
	if sps.VUI == nil || !sps.VUI.VideoSignalTypePresentFlag {
		return Colr{}, false
	}
	c := Colr{Primaries: 1, Transfer: 1, Matrix: 1, FullRange: sps.VUI.VideoFullRangeFlag}
	if sps.VUI.ColourDescriptionPresentFlag {
		c.Primaries, c.Transfer, c.Matrix = sps.VUI.ColourPrimaries, sps.VUI.TransferCharacteristics, sps.VUI.MatrixCoefficients
	}
	return c, true
}

// String formats as "primaries,transfer,matrix,fullrange".
func (c Colr) String() string {
	fr := 0
	if c.FullRange {
		fr = 1
	}
	return fmt.Sprintf("%d,%d,%d,%d", c.Primaries, c.Transfer, c.Matrix, fr)
}

// ParseColr parses the String() form.
func ParseColr(s string) (Colr, error) {
	var c Colr
	var fr int
	if _, err := fmt.Sscanf(s, "%d,%d,%d,%d", &c.Primaries, &c.Transfer, &c.Matrix, &fr); err != nil {
		return c, fmt.Errorf("bad colr %q", s)
	}
	c.FullRange = fr != 0
	return c, nil
}

// box returns an ISO 14496-12 'colr' box with an 'nclx' payload.
func (c Colr) box() []byte {
	b := make([]byte, 19)
	binary.BigEndian.PutUint32(b, 19)
	copy(b[4:], "colr")
	copy(b[8:], "nclx")
	binary.BigEndian.PutUint16(b[12:], uint16(c.Primaries))
	binary.BigEndian.PutUint16(b[14:], uint16(c.Transfer))
	binary.BigEndian.PutUint16(b[16:], uint16(c.Matrix))
	if c.FullRange {
		b[18] = 0x80
	}
	return b
}

// AddColr returns a copy of an fMP4 init section with a colr box appended to
// the video sample entry (hvc1/hev1/avc1) and ancestor sizes fixed up. An
// existing colr box is replaced.
func AddColr(init []byte, c Colr) ([]byte, error) {
	path := []string{"moov", "trak", "mdia", "minf", "stbl", "stsd", "*"}
	var ancestors []int // offsets of the size fields to adjust
	start, end := 0, len(init)
	for depth, want := range path {
		found := false
		for off := start; off+8 <= end; {
			size := int(binary.BigEndian.Uint32(init[off:]))
			typ := string(init[off+4 : off+8])
			if size < 8 || off+size > end {
				return nil, fmt.Errorf("bad box %q at %d", typ, off)
			}
			if typ == want || (want == "*" && (typ == "hvc1" || typ == "hev1" || typ == "avc1")) {
				ancestors = append(ancestors, off)
				start, end = off+8, off+size
				switch typ {
				case "stsd":
					start += 8 // version/flags + entry_count
				case "hvc1", "hev1", "avc1":
					start += 78 // VisualSampleEntry fixed fields
				}
				found = true
				break
			}
			off += size
		}
		if !found {
			return nil, fmt.Errorf("box %q not found (depth %d)", want, depth)
		}
	}
	// remove an existing colr among the sample entry's children
	out := append([]byte(nil), init...)
	for off := start; off+8 <= end; {
		size := int(binary.BigEndian.Uint32(out[off:]))
		if size < 8 {
			break
		}
		if string(out[off+4:off+8]) == "colr" {
			out = append(out[:off], out[off+size:]...)
			end -= size
			for _, a := range ancestors {
				binary.BigEndian.PutUint32(out[a:], binary.BigEndian.Uint32(out[a:])-uint32(size))
			}
			continue
		}
		off += size
	}
	box := c.box()
	out = append(out[:end], append(box, out[end:]...)...)
	for _, a := range ancestors {
		binary.BigEndian.PutUint32(out[a:], binary.BigEndian.Uint32(out[a:])+uint32(len(box)))
	}
	return out, nil
}
