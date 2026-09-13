package recorder

import (
	"testing"

	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
)

func TestUnwrapper(t *testing.T) {
	var u rtpUnwrapper
	a := u.ext(0xFFFFFF00)
	b := u.ext(0x00000100) // wrapped
	if b-a != 0x200 {
		t.Fatalf("wrap: %d", b-a)
	}
	c := u.ext(0x00000050) // slightly out of order
	if c-b != -0xB0 {
		t.Fatalf("reorder: %d", c-b)
	}
}

func TestAVAlign(t *testing.T) {
	video := &description.Media{Control: "rtsp://cam/Streaming/Channels/101/trackID=1"}
	audio := &description.Media{Control: "rtsp://cam/Streaming/Channels/101/trackID=2"}
	res := &base.Response{Header: base.Header{"RTP-Info": base.HeaderValue{
		"url=rtsp://192.168.28.101:554/Streaming/Channels/101/trackID=1;seq=51871;rtptime=3601060326," +
			"url=rtsp://192.168.28.101:554/Streaming/Channels/101/trackID=2;seq=46941;rtptime=3756067456"}}}
	a := &avAlign{}
	a.setFromPlay(res, video, audio, 90000, 8000)
	if !a.isReady() {
		t.Fatal("not ready")
	}
	// first packets carry exactly the rtptime values (as observed on the camera)
	firstV, firstA := int64(3601060326), int64(3756067456)
	// one second of audio later must map to one second of video later
	vt, ok := a.videoTicks(firstA+8000, firstA, firstV)
	if !ok || vt != firstV+90000 {
		t.Fatalf("got %d want %d", vt, firstV+90000)
	}
	// audio that started 40 ms after the play point
	vt, _ = a.videoTicks(firstA+320, firstA, firstV)
	if vt != firstV+3600 {
		t.Fatalf("got %d want %d", vt, firstV+3600)
	}
}
