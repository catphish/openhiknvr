package recorder

import (
	"fmt"
	"strings"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
)

func naluType(nalu []byte) h265.NALUType {
	return h265.NALUType((nalu[0] >> 1) & 0x3f)
}

func isIRAP(t h265.NALUType) bool {
	return t >= h265.NALUType_BLA_W_LP && t <= h265.NALUType_RSV_IRAP_VCL23
}

func isParamSet(t h265.NALUType) bool {
	return t == h265.NALUType_VPS_NUT || t == h265.NALUType_SPS_NUT || t == h265.NALUType_PPS_NUT
}

// hevcCodecString builds the RFC 6381 / ISO 14496-15 codec parameter string
// (e.g. "hvc1.1.6.L150.B0") that browsers expect for MSE.
func hevcCodecString(sps *h265.SPS) string {
	ptl := sps.ProfileTierLevel
	var b strings.Builder
	b.WriteString("hvc1.")
	switch ptl.GeneralProfileSpace {
	case 1:
		b.WriteString("A")
	case 2:
		b.WriteString("B")
	case 3:
		b.WriteString("C")
	}
	fmt.Fprintf(&b, "%d.", ptl.GeneralProfileIdc)
	// compatibility flags, bit-reversed, as hex without leading zeros
	var compat uint32
	for i, f := range ptl.GeneralProfileCompatibilityFlag {
		if f {
			compat |= 1 << uint(i)
		}
	}
	fmt.Fprintf(&b, "%X.", compat)
	if ptl.GeneralTierFlag != 0 {
		b.WriteString("H")
	} else {
		b.WriteString("L")
	}
	fmt.Fprintf(&b, "%d", ptl.GeneralLevelIdc)
	// constraint indicator flags: 6 bytes, trailing zero bytes omitted
	flags := [6]byte{}
	set := func(i int, bit uint, v bool) {
		if v {
			flags[i] |= 1 << bit
		}
	}
	set(0, 7, ptl.GeneralProgressiveSourceFlag)
	set(0, 6, ptl.GeneralInterlacedSourceFlag)
	set(0, 5, ptl.GeneralNonPackedConstraintFlag)
	set(0, 4, ptl.GeneralFrameOnlyConstraintFlag)
	set(0, 3, ptl.GeneralMax12bitConstraintFlag)
	set(0, 2, ptl.GeneralMax10bitConstraintFlag)
	set(0, 1, ptl.GeneralMax8bitConstraintFlag)
	set(0, 0, ptl.GeneralMax422ChromeConstraintFlag)
	set(1, 7, ptl.GeneralMax420ChromaConstraintFlag)
	set(1, 6, ptl.GeneralMaxMonochromeConstraintFlag)
	set(1, 5, ptl.GeneralIntraConstraintFlag)
	set(1, 4, ptl.GeneralOnePictureOnlyConstraintFlag)
	set(1, 3, ptl.GeneralLowerBitRateConstraintFlag)
	set(1, 2, ptl.GeneralMax14BitConstraintFlag)
	last := 0
	for i, f := range flags {
		if f != 0 {
			last = i
		}
	}
	for i := 0; i <= last; i++ {
		fmt.Fprintf(&b, ".%X", flags[i])
	}
	return b.String()
}
