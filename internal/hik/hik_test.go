package hik

import (
	"bufio"
	"strconv"
	"strings"
	"testing"
)

// A real VMD alert from a DS-2CD2387G3 (firmware V5.8.40).
const sampleAlert = `<EventNotificationAlert version="2.0" xmlns="http://www.hikvision.com/ver20/XMLSchema">
<ipAddress>192.168.28.101</ipAddress>
<portNo>80</portNo>
<protocol>HTTP</protocol>
<macAddress>04:ee:cd:f5:45:59</macAddress>
<channelID>1</channelID>
<dateTime>2026-09-13T23:00:00+01:00</dateTime>
<activePostCount>1</activePostCount>
<eventType>VMD</eventType>
<eventState>active</eventState>
<eventDescription>Motion alarm</eventDescription>
<channelName>Camera 01</channelName>
<targetType>vehicle</targetType>
<detectionPictureTransType>binary</detectionPictureTransType>
<detectionPicturesNumber>1</detectionPicturesNumber>
</EventNotificationAlert>`

func TestParseAlert(t *testing.T) {
	a, err := ParseAlert([]byte(sampleAlert))
	if err != nil {
		t.Fatal(err)
	}
	// eventType is lower-cased so "VMD" and "vmd" are one type
	if a.EventType != "vmd" || a.EventState != "active" || a.ChannelID != 1 || a.ActivePostCount != 1 {
		t.Fatalf("bad header fields: %+v", a)
	}
	if a.TargetType != "vehicle" {
		t.Fatalf("target class %q, want vehicle", a.TargetType)
	}
	if !a.ExpectsPicture() {
		t.Fatal("alert announces a picture but ExpectsPicture is false")
	}
	ts, err := ParseTime(a.DateTime)
	if err != nil || ts.UTC().Hour() != 22 {
		t.Fatalf("bad time %v %v", ts, err)
	}
	if a.IsHeartbeat() {
		t.Fatal("not a heartbeat")
	}

	hb, err := ParseAlert([]byte(`<EventNotificationAlert><eventType>videoloss</eventType><eventState>inactive</eventState></EventNotificationAlert>`))
	if err != nil {
		t.Fatal(err)
	}
	if !hb.IsHeartbeat() {
		t.Fatal("heartbeat not detected")
	}
	if hb.ExpectsPicture() {
		t.Fatal("heartbeat should not announce a picture")
	}
}

func TestReadMultipart(t *testing.T) {
	jpeg := "\xff\xd8\xff\xe0binary\r\n--boundary-looking-but-inside-length\x00\xff\xd9"
	stream := "--boundary\r\nContent-Type: application/xml; charset=\"UTF-8\"\r\nContent-Length: " + itoa(len(sampleAlert)) + "\r\n\r\n" + sampleAlert +
		"\r\n--boundary\r\nContent-Type: image/jpeg\r\nContent-Length: " + itoa(len(jpeg)) + "\r\n\r\n" + jpeg +
		"\r\n--boundary\r\nContent-Type: application/xml\r\n\r\n<x>no length</x>\r\n" +
		"--boundary\r\nContent-Type: text/plain\r\nContent-Length: 2\r\n\r\nok\r\n"
	var parts []Part
	err := readMultipart(bufio.NewReader(strings.NewReader(stream)), "boundary", func(p Part) error {
		parts = append(parts, p)
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "EOF") {
		t.Fatalf("expected EOF at end, got %v", err)
	}
	if len(parts) != 4 {
		t.Fatalf("parts: %d", len(parts))
	}
	if string(parts[0].Body) != sampleAlert || !strings.Contains(parts[0].ContentType, "xml") {
		t.Fatalf("part 0 wrong: %q", parts[0].ContentType)
	}
	if string(parts[1].Body) != jpeg {
		t.Fatalf("jpeg body mangled: %d vs %d bytes", len(parts[1].Body), len(jpeg))
	}
	if string(parts[2].Body) != "<x>no length</x>" {
		t.Fatalf("unsized part: %q", parts[2].Body)
	}
	if string(parts[3].Body) != "ok" {
		t.Fatalf("last part: %q", parts[3].Body)
	}
}

func TestDigestAuth(t *testing.T) {
	// RFC 2617 example
	h, err := digestAuth(`Digest realm="testrealm@host.com", qop="auth,auth-int", nonce="dcd98b7102dd2f0e8b11d0f600bfb0c093", opaque="5ccc069c403ebaf9f0171e9517f40e41"`,
		"GET", "/dir/index.html", "Mufasa", "Circle Of Life")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`username="Mufasa"`, `realm="testrealm@host.com"`, `uri="/dir/index.html"`, `qop=auth`, `opaque="5ccc069c403ebaf9f0171e9517f40e41"`, `response="`} {
		if !strings.Contains(h, want) {
			t.Errorf("missing %s in %s", want, h)
		}
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
