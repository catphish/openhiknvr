package recorder

import (
	"bytes"
	"encoding/base64"
	"os"
	"testing"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
)

func TestColr(t *testing.T) {
	vps, _ := base64.StdEncoding.DecodeString("QAEMAf//IUAAAAMAgAAAAwAAAwCWrAk=")
	sps, _ := base64.StdEncoding.DecodeString("QgEBIUAAAAMAgAAAAwAAAwCWoAHgIAIcWNrkkImS+TcFBgUEAAADAAQAAAMAZCA=")
	pps, _ := base64.StdEncoding.DecodeString("RAHA8kwOyf8=")
	var s h265.SPS
	if err := s.Unmarshal(sps); err != nil {
		t.Fatal(err)
	}
	c, ok := ColrFromSPS(&s)
	if !ok || c != (Colr{5, 6, 5, true}) {
		t.Fatalf("colr from sps: %+v %v", c, ok)
	}
	if p, err := ParseColr(c.String()); err != nil || p != c {
		t.Fatalf("roundtrip %q -> %+v %v", c.String(), p, err)
	}

	init := fmp4.Init{Tracks: []*fmp4.InitTrack{{ID: 1, TimeScale: 90000, Codec: &codecs.H265{VPS: vps, SPS: sps, PPS: pps}}}}
	var buf seekablebuffer.Buffer
	if err := init.Marshal(&buf); err != nil {
		t.Fatal(err)
	}
	patched, err := AddColr(buf.Bytes(), c)
	if err != nil {
		t.Fatal(err)
	}
	if len(patched) != buf.Len()+19 {
		t.Fatalf("size %d want %d", len(patched), buf.Len()+19)
	}
	if !bytes.Contains(patched, []byte("colrnclx\x00\x05\x00\x06\x00\x05\x80")) {
		t.Fatal("colr payload missing")
	}
	// still parses, and patching twice replaces rather than duplicates
	var back fmp4.Init
	if err := back.Unmarshal(bytes.NewReader(patched)); err != nil {
		t.Fatalf("patched init does not parse: %v", err)
	}
	again, err := AddColr(patched, Colr{1, 1, 1, false})
	if err != nil || len(again) != len(patched) || bytes.Count(again, []byte("colr")) != 1 {
		t.Fatalf("re-patch: len %d (%d) colr count %d err %v", len(again), len(patched), bytes.Count(again, []byte("colr")), err)
	}
	if os.Getenv("DUMP") != "" {
		os.WriteFile("/tmp/init_colr.mp4", patched, 0o644)
	}
}
