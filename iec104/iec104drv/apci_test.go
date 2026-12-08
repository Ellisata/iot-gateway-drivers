// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package iec104

import (
	"bufio"
	"bytes"
	"reflect"
	"testing"
)

func TestUFrameVectors(t *testing.T) {
	cases := []struct {
		fn   byte
		want []byte
	}{
		{uStartDTAct, []byte{0x68, 0x04, 0x07, 0x00, 0x00, 0x00}},
		{uStartDTCon, []byte{0x68, 0x04, 0x0B, 0x00, 0x00, 0x00}},
		{uStopDTAct, []byte{0x68, 0x04, 0x13, 0x00, 0x00, 0x00}},
		{uStopDTCon, []byte{0x68, 0x04, 0x23, 0x00, 0x00, 0x00}},
		{uTestFRAct, []byte{0x68, 0x04, 0x43, 0x00, 0x00, 0x00}},
		{uTestFRCon, []byte{0x68, 0x04, 0x83, 0x00, 0x00, 0x00}},
	}
	for _, c := range cases {
		if got := encodeUFrame(c.fn); !bytes.Equal(got, c.want) {
			t.Errorf("encodeUFrame(0x%02X) = % X, want % X", c.fn, got, c.want)
		}
	}
}

func TestSFrameVector(t *testing.T) {
	got := encodeSFrame(5)
	want := []byte{0x68, 0x04, 0x01, 0x00, 0x0A, 0x00}
	if !bytes.Equal(got, want) {
		t.Fatalf("encodeSFrame(5) = % X, want % X", got, want)
	}
	a, err := parseAPDU(got)
	if err != nil {
		t.Fatal(err)
	}
	if !a.isS() || a.isI() || a.isU() {
		t.Fatalf("S 帧识别错误: I=%v S=%v U=%v", a.isI(), a.isS(), a.isU())
	}
	if a.nr() != 5 {
		t.Fatalf("N(R) = %d, want 5", a.nr())
	}
}

func TestIFrameRoundTrip(t *testing.T) {
	asdu := buildInterrogation(1, 2, 0)
	frame, err := encodeIFrame(0x1234, 0x0ABC, asdu)
	if err != nil {
		t.Fatal(err)
	}
	a, err := parseAPDU(frame)
	if err != nil {
		t.Fatal(err)
	}
	if !a.isI() {
		t.Fatal("应识别为 I 帧")
	}
	if a.ns() != 0x1234 || a.nr() != 0x0ABC {
		t.Fatalf("N(S)/N(R) = %d/%d, want %d/%d", a.ns(), a.nr(), 0x1234, 0x0ABC)
	}
	if !bytes.Equal(a.asdu, asdu) {
		t.Fatalf("ASDU 往返不一致: % X vs % X", a.asdu, asdu)
	}
}

func TestSeqWrap(t *testing.T) {
	if got := seqInc(32767); got != 0 {
		t.Fatalf("seqInc(32767) = %d, want 0", got)
	}
	if got := seqInc(0); got != 1 {
		t.Fatalf("seqInc(0) = %d, want 1", got)
	}
}

func TestReadAPDUSequence(t *testing.T) {
	i, err := encodeIFrame(7, 3, []byte{1, 2, 3, 4})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	buf.Write(encodeUFrame(uStartDTAct))
	buf.Write(encodeSFrame(9))
	buf.Write(i)
	br := bufio.NewReader(&buf)

	u, err := readAPDU(br)
	if err != nil || !u.isU() || u.uFunc() != uStartDTAct {
		t.Fatalf("第一帧读取失败: %v, %+v", err, u)
	}
	s, err := readAPDU(br)
	if err != nil || !s.isS() || s.nr() != 9 {
		t.Fatalf("第二帧读取失败: %v, %+v", err, s)
	}
	got, err := readAPDU(br)
	if err != nil || !got.isI() || got.ns() != 7 || got.nr() != 3 {
		t.Fatalf("第三帧读取失败: %v, %+v", err, got)
	}
	if !bytes.Equal(got.asdu, []byte{1, 2, 3, 4}) {
		t.Fatalf("ASDU = % X", got.asdu)
	}
}

func TestParseAPDURejects(t *testing.T) {
	good := encodeUFrame(uTestFRAct)

	badStart := append([]byte(nil), good...)
	badStart[0] = 0x69

	short := []byte{0x68, 0x03, 0x00, 0x00, 0x00}
	long := []byte{0x68, 0xFE, 0, 0, 0, 0}

	mismatch := append([]byte(nil), good...)
	mismatch[1] = 0x05

	cases := map[string][]byte{
		"起始字节": badStart,
		"长度过小": short,
		"长度过大": long,
		"长度不符": mismatch,
		"过短":   {0x68},
	}
	for name, raw := range cases {
		if _, err := parseAPDU(raw); err == nil {
			t.Errorf("%s: parseAPDU 应报错", name)
		}
	}
}

func TestAPDUHelpers(t *testing.T) {
	a := apdu{control: [4]byte{0x00, 0x00, 0x02, 0x00}}
	if !a.isI() {
		t.Fatal("I 帧识别失败")
	}
	if a.nr() != 1 {
		t.Fatalf("N(R) = %d, want 1", a.nr())
	}
	helpers := []struct {
		name string
		got  bool
		want bool
	}{
		{"I", a.isI(), true},
		{"S", apdu{control: [4]byte{0x01}}.isS(), true},
		{"U", apdu{control: [4]byte{0x03}}.isU(), true},
	}
	for _, h := range helpers {
		if h.got != h.want {
			t.Errorf("%s 帧识别 = %v, want %v", h.name, h.got, h.want)
		}
	}
	if !reflect.DeepEqual(encodeUFrame(0x43), []byte{0x68, 0x04, 0x43, 0, 0, 0}) {
		t.Fatal("U 帧向量变了")
	}
}
