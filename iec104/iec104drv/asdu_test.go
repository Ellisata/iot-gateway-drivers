// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package iec104

import (
	"bytes"
	"math"
	"testing"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// ---- 构造辅助 ----

func u16le(v uint16) []byte { return []byte{byte(v), byte(v >> 8)} }

func u32le(v uint32) []byte {
	return []byte{byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24)}
}

func ioa3(v uint32) []byte { return []byte{byte(v), byte(v >> 8), byte(v >> 16)} }

func mkASDU(typeID byte, sq bool, count int, cause, oa byte, ca uint16, caSize int, payload []byte) []byte {
	vsq := byte(count)
	if sq {
		vsq |= 0x80
	}
	b := []byte{typeID, vsq, cause, oa}
	if caSize == 1 {
		b = append(b, byte(ca))
	} else {
		b = append(b, byte(ca), byte(ca>>8))
	}
	return append(b, payload...)
}

func mustParse(t *testing.T, raw []byte, caSize int) asdu {
	t.Helper()
	a, err := parseASDU(raw, caSize)
	if err != nil {
		t.Fatalf("parseASDU: %v", err)
	}
	return a
}

// ---- 元素长度表 ----

func TestElementSizeTable(t *testing.T) {
	want := map[byte]int{
		typeMSPNA1: 1, typeMSPTA1: 4, typeMDPNA1: 1, typeMDPTA1: 4,
		typeMSTNA1: 2, typeMSTTA1: 5, typeMBONA1: 5, typeMBOTA1: 8,
		typeMMENA1: 3, typeMMETA1: 6, typeMMENB1: 3, typeMMETB1: 6,
		typeMMENC1: 5, typeMMETC1: 8, typeMITNA1: 5, typeMITTA1: 8,
		typeMPSNA1: 3, typeMMEND1: 2,
		typeMSPTB1: 8, typeMDPTB1: 8, typeMSTTB1: 9, typeMBOTB1: 12,
		typeMMETD1: 10, typeMMETE1: 10, typeMMETF1: 12, typeMITTB1: 12,
		typeMEI: 1, typeCICNA1: 1,
		typeCSCNA1: 1, typeCDCNA1: 1, typeCSENA1: 3, typeCSENB1: 3, typeCSENC1: 5,
	}
	for id, size := range want {
		got, ok := elementSize(id)
		if !ok || got != size {
			t.Errorf("elementSize(%d) = %d,%v，期望 %d,true", id, got, ok, size)
		}
	}
	for _, id := range []byte{0, 17, 18, 19, 38, 39, 40, 47, 58, 63, 101, 127, 255} {
		if size, ok := elementSize(id); ok {
			t.Errorf("elementSize(%d) 应为不支持，实际 %d,true", id, size)
		}
	}
}

// ---- ASDU 结构 ----

func TestParseASDUSQ0(t *testing.T) {
	payload := append(ioa3(1001), 0x01)
	payload = append(payload, append(ioa3(1002), 0x00)...)
	a := mustParse(t, mkASDU(typeMSPNA1, false, 2, cotIntrogen, 0, 1, 2, payload), 2)

	if a.header.TypeID != typeMSPNA1 || a.header.SQ || a.header.Count != 2 {
		t.Fatalf("头部错误: %+v", a.header)
	}
	if a.header.CA != 1 || a.header.Cause != cotIntrogen {
		t.Fatalf("CA/COT 错误: %+v", a.header)
	}
	if len(a.objects) != 2 {
		t.Fatalf("对象数 = %d, want 2", len(a.objects))
	}
	if a.objects[0].IOA != 1001 || a.objects[1].IOA != 1002 {
		t.Fatalf("IOA = %d,%d", a.objects[0].IOA, a.objects[1].IOA)
	}
	if a.objects[0].Element[0] != 0x01 || a.objects[1].Element[0] != 0x00 {
		t.Fatalf("元素 = % X / % X", a.objects[0].Element, a.objects[1].Element)
	}
}

func TestParseASDUSQ1(t *testing.T) {
	// 两个连续的短浮点：IOA 500 只出现一次。
	el1 := append(u32le(math.Float32bits(1.5)), 0x00)
	el2 := append(u32le(math.Float32bits(2.5)), 0x00)
	payload := append(ioa3(500), el1...)
	payload = append(payload, el2...)

	a := mustParse(t, mkASDU(typeMMENC1, true, 2, cotIntrogen, 0, 1, 2, payload), 2)
	if !a.header.SQ || len(a.objects) != 2 {
		t.Fatalf("SQ=1 解析错误: %+v", a.header)
	}
	if a.objects[0].IOA != 500 || a.objects[1].IOA != 501 {
		t.Fatalf("连续 IOA = %d,%d", a.objects[0].IOA, a.objects[1].IOA)
	}
	if !bytes.Equal(a.objects[0].Element, el1) || !bytes.Equal(a.objects[1].Element, el2) {
		t.Fatal("SQ=1 元素切分错误")
	}
}

func TestParseASDUCOTFlagsAndCA1(t *testing.T) {
	payload := append(ioa3(7), 0x01)
	// COT = cause 6 | T(0x40) | P/N(0x80) = 0xC6
	a := mustParse(t, mkASDU(typeMSPNA1, false, 1, 0xC6, 9, 200, 1, payload), 1)
	if a.header.CA != 200 {
		t.Fatalf("CA = %d, want 200", a.header.CA)
	}
	if !a.header.Test || !a.header.Negative || a.header.Cause != cotActivation {
		t.Fatalf("COT 位解析错误: %+v", a.header)
	}
	if a.header.OA != 9 {
		t.Fatalf("OA = %d, want 9", a.header.OA)
	}
}

func TestParseASDUUnsupportedAndTruncated(t *testing.T) {
	// 58（C_SC_TA_1，带时标的单点命令）暂未收录。
	_, err := parseASDU(mkASDU(58, false, 1, cotActCon, 0, 1, 2, nil), 2)
	if !isUnsupportedType(err) {
		t.Fatalf("未知类型应返回 unsupported，实际 %v", err)
	}

	// 类型 1 需要 1 字节元素，这里只给 2 字节（不足 3 字节 IOA + 1 字节元素）
	_, err = parseASDU(mkASDU(typeMSPNA1, false, 1, cotIntrogen, 0, 1, 2, []byte{1, 2}), 2)
	if err == nil {
		t.Fatal("截断 ASDU 应报错")
	}
}

// ---- 控制命令 ----

func TestBuildCommandASDU(t *testing.T) {
	got := buildCommandASDU(7, 2, 3, typeCSCNA1, 0x010203, []byte{0x01})
	want := []byte{typeCSCNA1, 0x01, cotActivation, 3, 0x07, 0x00, 0x03, 0x02, 0x01, 0x01}
	if !bytes.Equal(got, want) {
		t.Fatalf("CA 2 字节命令 ASDU = % X, want % X", got, want)
	}

	// 1 字节 CA：200 只有一个字节；IOA=9。
	got = buildCommandASDU(200, 1, 0, typeCDCNA1, 9, []byte{0x02})
	want = []byte{typeCDCNA1, 0x01, cotActivation, 0, 200, 0x09, 0x00, 0x00, 0x02}
	if !bytes.Equal(got, want) {
		t.Fatalf("CA 1 字节命令 ASDU = % X, want % X", got, want)
	}
}

func TestEncodeCommandElements(t *testing.T) {
	le := &Config{FloatByteOrder: floatOrderLittleEndian}
	be := &Config{FloatByteOrder: floatOrderBigEndian}

	cases := []struct {
		name   string
		typeID byte
		p      commandPayload
		sel    bool
		want   []byte
	}{
		{"单点合-执行", typeCSCNA1, commandPayload{boolean: true}, false, []byte{0x01}},
		{"单点合-选择", typeCSCNA1, commandPayload{boolean: true}, true, []byte{0x81}},
		{"单点分-执行", typeCSCNA1, commandPayload{boolean: false}, false, []byte{0x00}},
		{"双点合-执行", typeCDCNA1, commandPayload{doubleCode: 2}, false, []byte{0x02}},
		{"双点分-选择", typeCDCNA1, commandPayload{doubleCode: 1}, true, []byte{0x81}},
		{"归一化-执行", typeCSENA1, commandPayload{nva: 16384}, false, []byte{0x00, 0x40, 0x00}},
		{"归一化-选择", typeCSENA1, commandPayload{nva: -16384}, true, []byte{0x00, 0xC0, 0x80}},
		{"标度化-执行", typeCSENB1, commandPayload{sva: -2}, false, []byte{0xFE, 0xFF, 0x00}},
	}
	for _, c := range cases {
		got := encodeCommandElement(le, c.typeID, c.p, c.sel)
		if !bytes.Equal(got, c.want) {
			t.Errorf("%s: got % X, want % X", c.name, got, c.want)
		}
	}

	leR32 := encodeCommandElement(le, typeCSENC1, commandPayload{r32: 1.5}, true)
	if want := []byte{0x00, 0x00, 0xC0, 0x3F, 0x80}; !bytes.Equal(leR32, want) {
		t.Errorf("短浮点 LE 选择 = % X, want % X", leR32, want)
	}
	beR32 := encodeCommandElement(be, typeCSENC1, commandPayload{r32: 1.5}, false)
	if want := []byte{0x3F, 0xC0, 0x00, 0x00, 0x00}; !bytes.Equal(beR32, want) {
		t.Errorf("短浮点 BE 执行 = % X, want % X", beR32, want)
	}
}

func TestCommandSelectBit(t *testing.T) {
	cases := []struct {
		typeID byte
		el     []byte
		sel    bool
		ok     bool
	}{
		{typeCSCNA1, []byte{0x81}, true, true},
		{typeCDCNA1, []byte{0x02}, false, true},
		{typeCSENA1, []byte{0x00, 0x40, 0x80}, true, true},
		{typeCSENC1, []byte{0, 0, 0xC0, 0x3F, 0x00}, false, true},
		{typeCSCNA1, nil, false, false},
		{typeCSENC1, []byte{0, 0}, false, false},
	}
	for _, c := range cases {
		sel, ok := commandSelectBit(c.typeID, c.el)
		if sel != c.sel || ok != c.ok {
			t.Errorf("commandSelectBit(%d, % X) = %v,%v，期望 %v,%v",
				c.typeID, c.el, sel, ok, c.sel, c.ok)
		}
	}
}

func TestDecodeCommandElements(t *testing.T) {
	le := &Config{FloatByteOrder: floatOrderLittleEndian}

	if v, q, ok := decodeElement(typeCSCNA1, []byte{0x81}, nil); !ok || !v.b || q != driver.QualityGood {
		t.Errorf("单点命令解码 b=%v q=%d ok=%v", v.b, q, ok)
	}
	if v, _, ok := decodeElement(typeCDCNA1, []byte{0x02}, nil); !ok || v.i != 2 {
		t.Errorf("双点命令解码 i=%d ok=%v", v.i, ok)
	}
	if v, _, ok := decodeElement(typeCSENA1, []byte{0x00, 0x40, 0x00}, nil); !ok || v.f != 16384.0/32767.0 {
		t.Errorf("归一化命令解码 f=%v ok=%v", v.f, ok)
	}
	if v, _, ok := decodeElement(typeCSENB1, []byte{0xFE, 0xFF, 0x00}, nil); !ok || v.i != -2 {
		t.Errorf("标度化命令解码 i=%d ok=%v", v.i, ok)
	}
	if v, _, ok := decodeElement(typeCSENC1, []byte{0x00, 0x00, 0xC0, 0x3F, 0x00}, le); !ok || v.f != 1.5 {
		t.Errorf("短浮点命令解码 f=%v ok=%v", v.f, ok)
	}
}

// ---- 数值与质量解码 ----

func TestDecodeSinglePointQuality(t *testing.T) {
	cases := []struct {
		siq  byte
		b    bool
		q    int
		note string
	}{
		{0x00, false, driver.QualityGood, "分"},
		{0x01, true, driver.QualityGood, "合"},
		{0x80, false, driver.QualityBad, "IV"},
		{0x40, false, driver.QualityUncertain, "NT"},
		{0x20, false, driver.QualityUncertain, "SB"},
		{0x10, false, driver.QualityGood, "BL（封锁不改变取值有效性）"},
	}
	for _, c := range cases {
		v, q, ok := decodeElement(typeMSPNA1, []byte{c.siq}, nil)
		if !ok || v.b != c.b || q != c.q {
			t.Errorf("%s: b=%v q=%d ok=%v，期望 b=%v q=%d", c.note, v.b, q, ok, c.b, c.q)
		}
	}
}

func TestDecodeDoublePointQuality(t *testing.T) {
	// DIQ: DPI bit0-1，质量位 bit4..7（BL=0x10、SB=0x20、NT=0x40、IV=0x80）。
	cases := []struct {
		diq byte
		b   bool
		q   int
	}{
		{0x01, false, driver.QualityGood},      // 分
		{0x02, true, driver.QualityGood},       // 合
		{0x00, false, driver.QualityUncertain}, // 中间态
		{0x03, false, driver.QualityUncertain}, // 不确定
		{0x42, true, driver.QualityUncertain},  // 合 + NT
		{0x22, true, driver.QualityUncertain},  // 合 + SB
		{0x82, true, driver.QualityBad},        // 合 + IV
	}
	for _, c := range cases {
		v, q, ok := decodeElement(typeMDPNA1, []byte{c.diq}, nil)
		if !ok || v.b != c.b || q != c.q {
			t.Errorf("DIQ 0x%02X: b=%v q=%d ok=%v，期望 b=%v q=%d", c.diq, v.b, q, ok, c.b, c.q)
		}
		if v.i < 0 || v.i > 3 {
			t.Errorf("DIQ 0x%02X: 数值 %d 越界", c.diq, v.i)
		}
	}
}

func TestDecodeNormalizedScaledStepPacked(t *testing.T) {
	nv, q, ok := decodeElement(typeMMENA1, append(u16le(0x7FFF), 0x00), nil)
	if !ok || q != driver.QualityGood || math.Abs(nv.f-1) > 1e-9 {
		t.Fatalf("NVA 0x7FFF -> %v q=%d ok=%v", nv.f, q, ok)
	}
	nv, _, _ = decodeElement(typeMMENA1, append(u16le(0x8000), 0x00), nil)
	if math.Abs(nv.f+1.00003) > 1e-3 {
		t.Fatalf("NVA 0x8000 -> %v，期望约 -1", nv.f)
	}

	negSVA := int16(-100)
	sv, q, _ := decodeElement(typeMMENB1, append(u16le(uint16(negSVA)), 0x00), nil)
	if sv.i != -100 || q != driver.QualityGood {
		t.Fatalf("SVA -100 -> %d q=%d", sv.i, q)
	}

	st, q, _ := decodeElement(typeMSTNA1, []byte{0x7F, 0x00}, nil) // VTI 0x7F = -1
	if st.i != -1 || q != driver.QualityGood {
		t.Fatalf("VTI 0x7F -> %d q=%d", st.i, q)
	}

	ps, q, _ := decodeElement(typeMPSNA1, append(u16le(0x0003), 0x40), nil) // NT
	if ps.u != 3 || q != driver.QualityUncertain {
		t.Fatalf("SCD -> %d q=%d", ps.u, q)
	}
}

func TestDecodeFloatLEAndBE(t *testing.T) {
	le := append(u32le(math.Float32bits(1.5)), 0x00)
	v, q, ok := decodeElement(typeMMENC1, le, nil)
	if !ok || q != driver.QualityGood || math.Abs(v.f-1.5) > 1e-6 {
		t.Fatalf("LE 浮点 -> %v q=%d ok=%v", v.f, q, ok)
	}

	be := []byte{0x3F, 0xC0, 0x00, 0x00, 0x00}
	c := &Config{FloatByteOrder: floatOrderBigEndian}
	v, q, ok = decodeElement(typeMMENC1, be, c)
	if !ok || q != driver.QualityGood || math.Abs(v.f-1.5) > 1e-6 {
		t.Fatalf("BE 浮点 -> %v q=%d ok=%v", v.f, q, ok)
	}
}

func TestDecodeBitstringAndBCR(t *testing.T) {
	bs, q, _ := decodeElement(typeMBONA1, append(u32le(0x12345678), 0x00), nil)
	if bs.u != 0x12345678 || q != driver.QualityGood {
		t.Fatalf("BSI -> %x q=%d", bs.u, q)
	}

	counter := append(u32le(1000), 0x00)
	bcr, q, _ := decodeElement(typeMITNA1, counter, nil)
	if bcr.u != 1000 || q != driver.QualityGood {
		t.Fatalf("BCR -> %d q=%d", bcr.u, q)
	}
	_, q, _ = decodeElement(typeMITNA1, append(u32le(1000), 0x40), nil) // CA
	if q != driver.QualityUncertain {
		t.Fatalf("BCR CA 质量 = %d，期望 Uncertain", q)
	}
	_, q, _ = decodeElement(typeMITNA1, append(u32le(1000), 0x80), nil) // IV
	if q != driver.QualityBad {
		t.Fatalf("BCR IV 质量 = %d，期望 Bad", q)
	}
}

func TestDecodeCP56TimeTag(t *testing.T) {
	// 2026-12-08 12:34:56.789
	ms := uint16(56*1000 + 789)
	cp := []byte{byte(ms), byte(ms >> 8), 34, 12, 8, 12, 26} // min, hour, day, month, year-2000
	el := append([]byte{0x01}, cp...)
	v, q, ok := decodeElement(typeMSPTB1, el, nil)
	if !ok || q != driver.QualityGood {
		t.Fatalf("CP56: ok=%v q=%d", ok, q)
	}
	if !v.hasTime {
		t.Fatal("应带时间标签")
	}
	want := time.Date(2026, 12, 8, 12, 34, 56, 789*int(time.Millisecond), time.UTC)
	if !v.t.Equal(want) {
		t.Fatalf("时标 = %s, want %s", v.t, want)
	}
}

func TestParseCP24AndCP56IV(t *testing.T) {
	ms := uint16(1234)
	tm, iv := parseCP24([]byte{byte(ms), byte(ms >> 8), 0x05})
	if iv {
		t.Fatal("CP24 IV 应为 false")
	}
	if tm.Minute() != 5 || tm.Second() != 1 || tm.Nanosecond() != 234*int(time.Millisecond) {
		t.Fatalf("CP24 = %s", tm)
	}
	if _, iv := parseCP24([]byte{0, 0, 0x85}); !iv {
		t.Fatal("CP24 IV 位应被识别")
	}

	// CP56 minute IV 位
	_, iv = parseCP56([]byte{0, 0, 0x80 | 10, 1, 1, 1, 0})
	if !iv {
		t.Fatal("CP56 IV 应为 true")
	}
	// 非法月份
	if _, iv := parseCP56([]byte{0, 0, 0, 0, 0, 0, 0}); !iv {
		t.Fatal("非法 CP56 应被视为无效")
	}
}

// ---- 格式化 ----

func TestFormatValue(t *testing.T) {
	cases := []struct {
		name string
		v    value
		dt   string
		want string
	}{
		{"int", value{kind: "int", i: 5}, "Short", "5"},
		{"float", value{kind: "float", f: 1.5}, "Float", "1.5"},
		{"boolTrue", value{kind: "bool", b: true}, "Boolean", "1"},
		{"boolFalse", value{kind: "bool", b: false}, "Boolean", "0"},
		{"dpOn", value{kind: "int", i: 2, b: true, doublePoint: true}, "Boolean", "1"},
		{"dpOff", value{kind: "int", i: 1, b: false, doublePoint: true}, "Boolean", "0"},
		{"numAsBool", value{kind: "int", i: 7}, "Boolean", "1"},
		{"uint", value{kind: "uint", u: 42}, "Word", "42"},
		{"emptyTypeNatural", value{kind: "uint", u: 42}, "", "42"},
		{"time", value{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), hasTime: true}, "Date", "2026-01-02 03:04:05.000"},
		{"stringFallback", value{kind: "int", i: 9}, "String", "9"},
	}
	for _, c := range cases {
		if got := formatValue(c.v, c.dt); got != c.want {
			t.Errorf("%s: formatValue = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestBuildInterrogation(t *testing.T) {
	got := buildInterrogation(1, 2, 0)
	want := []byte{typeCICNA1, 0x01, cotActivation, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x14}
	if !bytes.Equal(got, want) {
		t.Fatalf("buildInterrogation = % X, want % X", got, want)
	}
	got1 := buildInterrogation(200, 1, 5)
	want1 := []byte{typeCICNA1, 0x01, cotActivation, 5, 200, 0x00, 0x00, 0x00, 0x14}
	if !bytes.Equal(got1, want1) {
		t.Fatalf("CA=1 buildInterrogation = % X, want % X", got1, want1)
	}
}
