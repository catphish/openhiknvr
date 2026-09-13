package main

import (
	"bytes"
	"testing"
)

func TestParseSEI(t *testing.T) {
	// prefix SEI NAL: header 0x4e 0x01, one user_data_unregistered message
	// (type 5) with a 16-byte UUID and a payload containing an emulation
	// prevention byte sequence 00 00 03 01.
	uuid := bytes.Repeat([]byte{0xab}, 16)
	body := append(append([]byte{}, uuid...), 'H', 'I', 'K', 0x00, 0x00, 0x01)
	esc := []byte{'H', 'I', 'K', 0x00, 0x00, 0x03, 0x01}
	nalu := append([]byte{0x4e, 0x01, 5, byte(len(body))}, uuid...)
	nalu = append(nalu, esc...)
	nalu = append(nalu, 0x80)
	msgs := parseSEI(nalu)
	if len(msgs) != 1 || msgs[0].payloadType != 5 || !bytes.Equal(msgs[0].payload, body) {
		t.Fatalf("got %+v", msgs)
	}
	sample := append([]byte{0, 0, 0, byte(len(nalu))}, nalu...)
	sample = append(sample, 0, 0, 0, 2, 0x02, 0x01)
	nalus := avccNALUs(sample)
	if len(nalus) != 2 || !bytes.Equal(nalus[0], nalu) {
		t.Fatalf("avcc split: %d", len(nalus))
	}
}
