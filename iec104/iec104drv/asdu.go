// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package iec104

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// IEC 60870-5-104 ASDU 解析与数值解码。
//
// 全部多字节数值按 IEC 60870-5-4 的 Mode 1（低有效字节在前）解释，包括
// R32 浮点；个别站端按网络字节序发浮点，可用 floatByteOrder=BE 兼容。
// 唯一例外是 CP24/CP56 时标的毫秒字（也是 LE），其余时标字段是单字节。

// ASDU 类型标识（本驱动会解码的监测类型、控制命令与总召唤）。
const (
	typeMSPNA1 = 1  // 单点信息
	typeMSPTA1 = 2  // 单点信息 + CP24
	typeMDPNA1 = 3  // 双点信息
	typeMDPTA1 = 4  // 双点信息 + CP24
	typeMSTNA1 = 5  // 步位置信息
	typeMSTTA1 = 6  // 步位置信息 + CP24
	typeMBONA1 = 7  // 32 位位串
	typeMBOTA1 = 8  // 32 位位串 + CP24
	typeMMENA1 = 9  // 归一化测量值
	typeMMETA1 = 10 // 归一化测量值 + CP24
	typeMMENB1 = 11 // 标度化测量值
	typeMMETB1 = 12 // 标度化测量值 + CP24
	typeMMENC1 = 13 // 短浮点测量值
	typeMMETC1 = 14 // 短浮点测量值 + CP24
	typeMITNA1 = 15 // 累计量（BCR）
	typeMITTA1 = 16 // 累计量 + CP24
	typeMPSNA1 = 20 // 带变化的双点/单点打包
	typeMMEND1 = 21 // 归一化测量值（无质量描述符）
	typeMSPTB1 = 30 // 单点信息 + CP56
	typeMDPTB1 = 31 // 双点信息 + CP56
	typeMSTTB1 = 32 // 步位置信息 + CP56
	typeMBOTB1 = 33 // 32 位位串 + CP56
	typeMMETD1 = 34 // 归一化测量值 + CP56
	typeMMETE1 = 35 // 标度化测量值 + CP56
	typeMMETF1 = 36 // 短浮点测量值 + CP56
	typeMITTB1 = 37 // 累计量 + CP56
	typeMEI    = 70 // 初始化结束
	typeCICNA1 = 100

	// 控制方向（主站 → 站端）。站端的激活确认/终止回帧使用同一类型标识。
	typeCSCNA1 = 45 // 单点命令
	typeCDCNA1 = 46 // 双点命令
	typeCSENA1 = 48 // 设定值命令（归一化）
	typeCSENB1 = 49 // 设定值命令（标度化）
	typeCSENC1 = 50 // 设定值命令（短浮点）
)

// isCommandType 报告 typeID 是否为本驱动支持的控制命令类型。
// 带时标的命令（58–64）暂未收录：现场遇到再按同样的元素长度补进来。
func isCommandType(typeID byte) bool {
	switch typeID {
	case typeCSCNA1, typeCDCNA1, typeCSENA1, typeCSENB1, typeCSENC1:
		return true
	default:
		return false
	}
}

// 传送原因（COT 低 6 位）。
const (
	cotSpontaneous = 3
	cotInit        = 4
	cotActivation  = 6
	cotActCon      = 7
	cotDeactCon    = 9
	cotActTerm     = 10
	cotIntrogen    = 20 // 站总召唤
	cotUnknownType = 44
	cotUnknownCaus = 45
	cotUnknownCA   = 46
	cotUnknownIOA  = 47
)

// normalizedScale 归一化值 NVA 的换算分母（-1..+1-2^-15）。
const normalizedScale = 32767.0

// elementSize 返回单个信息元素（不含 3 字节 IOA）的长度，含质量描述符。
//
// 表值与 lib60870 / 各厂家手册一致。特别注意：
//   - M_BO_NA_1(7)=5（BSI 4 + QDS 1），M_BO_TA_1(8)=8，M_BO_TB_1(33)=12；
//   - M_IT_NA_1(15)=5（4 字节计数 + 1 字节 BCR 标志），不是 6。
//
// 未列入的类型（保护事件 17-19/38-40、参数帧等）返回 false：调用方整条 ASDU
// 丢弃。APDU 长度已定界，丢一条 ASDU 不会让字节流失步。
//
// 控制命令（45/46/48/49/50）也列在表里：站端对命令的激活确认回帧与请求同型，
// 必须能解析出来才能路由给等待中的 Write（见 client.routeCommand）。
func elementSize(typeID byte) (int, bool) {
	switch typeID {
	case typeMSPNA1, typeMDPNA1:
		return 1, true
	case typeCSCNA1, typeCDCNA1:
		return 1, true
	case typeCSENA1, typeCSENB1:
		return 3, true
	case typeCSENC1:
		return 5, true
	case typeMSPTA1, typeMDPTA1:
		return 4, true
	case typeMSTNA1:
		return 2, true
	case typeMSTTA1:
		return 5, true
	case typeMBONA1:
		return 5, true
	case typeMBOTA1:
		return 8, true
	case typeMMENA1, typeMMENB1:
		return 3, true
	case typeMMETA1, typeMMETB1:
		return 6, true
	case typeMMENC1:
		return 5, true
	case typeMMETC1:
		return 8, true
	case typeMITNA1:
		return 5, true
	case typeMITTA1:
		return 8, true
	case typeMPSNA1:
		return 3, true
	case typeMMEND1:
		return 2, true
	case typeMSPTB1, typeMDPTB1:
		return 8, true
	case typeMSTTB1:
		return 9, true
	case typeMBOTB1:
		return 12, true
	case typeMMETD1, typeMMETE1:
		return 10, true
	case typeMMETF1, typeMITTB1:
		return 12, true
	case typeMEI, typeCICNA1:
		return 1, true
	default:
		return 0, false
	}
}

// asduHeader ASDU 头。
type asduHeader struct {
	TypeID   byte
	SQ       bool
	Count    int
	Cause    byte
	Test     bool
	Negative bool
	OA       byte
	CA       uint16
}

// object 一个信息对象：3 字节 IOA + 元素字节（不拷贝，引用原 ASDU 缓冲）。
type object struct {
	IOA     uint32
	Element []byte
}

// asdu 一条解析后的 ASDU。
type asdu struct {
	header  asduHeader
	objects []object
}

// unsupportedTypeError 未知/未实现的信息类型。调用方据此丢弃整条 ASDU 而不是
// 让链路失败 —— 设备可能发了我们不采集的命令确认或保护事件。
type unsupportedTypeError struct{ typeID byte }

func (e *unsupportedTypeError) Error() string {
	return fmt.Sprintf("iec104: 不支持的信息类型 %d", e.typeID)
}

func isUnsupportedType(err error) bool {
	var e *unsupportedTypeError
	return errors.As(err, &e)
}

// parseASDU 解析一条 ASDU。caSize 为公共地址字节数（1 或 2）。
func parseASDU(b []byte, caSize int) (asdu, error) {
	hdrLen := 1 + 1 + 2 + caSize
	if len(b) < hdrLen {
		return asdu{}, fmt.Errorf("iec104: ASDU 头被截断（%d 字节）", len(b))
	}
	h := asduHeader{
		TypeID:   b[0],
		SQ:       b[1]&0x80 != 0,
		Count:    int(b[1] & 0x7f),
		Cause:    b[2] & 0x3f,
		Test:     b[2]&0x40 != 0,
		Negative: b[2]&0x80 != 0,
		OA:       b[3],
	}
	if caSize == 1 {
		h.CA = uint16(b[4])
	} else {
		h.CA = binary.LittleEndian.Uint16(b[4:6])
	}

	size, ok := elementSize(h.TypeID)
	if !ok {
		return asdu{}, &unsupportedTypeError{typeID: h.TypeID}
	}

	data := b[hdrLen:]
	var objs []object
	if h.SQ {
		need := 3 + h.Count*size
		if len(data) != need {
			return asdu{}, fmt.Errorf("iec104: 类型 %d SQ=1 对象长度不符（期望 %d，实际 %d）",
				h.TypeID, need, len(data))
		}
		if h.Count > 0 {
			base := readIOA(data[:3])
			p := 3
			for i := 0; i < h.Count; i++ {
				objs = append(objs, object{
					IOA:     (base + uint32(i)) & 0xFFFFFF,
					Element: data[p : p+size],
				})
				p += size
			}
		}
	} else {
		need := h.Count * (3 + size)
		if len(data) != need {
			return asdu{}, fmt.Errorf("iec104: 类型 %d 对象长度不符（期望 %d，实际 %d）",
				h.TypeID, need, len(data))
		}
		p := 0
		for i := 0; i < h.Count; i++ {
			objs = append(objs, object{
				IOA:     readIOA(data[p : p+3]),
				Element: data[p+3 : p+3+size],
			})
			p += 3 + size
		}
	}
	return asdu{header: h, objects: objs}, nil
}

// readIOA 读 3 字节信息对象地址（低有效字节在前）。
func readIOA(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16
}

// value 解码后的值。kind 是值的自然类型（"bool"/"int"/"uint"/"float"），
// 最终输出形态由点位 DataType 的 Kind 决定（见 formatValue）。
type value struct {
	kind        string
	b           bool
	i           int64
	u           uint64
	f           float64
	t           time.Time
	hasTime     bool
	doublePoint bool // 双点信息：bool 输出按 DPI==2 判定
}

// decodedObject 一个信息的解码结果。
type decodedObject struct {
	IOA     uint32
	Val     value
	Quality int
}

// decode 把 ASDU 的所有对象解码为值+质量。
//
// 元素长度已由 parseASDU 按表校验，这里的切片是安全的；未识别的类型在
// parseASDU 阶段已经整条返回错误。
func (a asdu) decode(cfg *Config) []decodedObject {
	if len(a.objects) == 0 {
		return nil
	}
	out := make([]decodedObject, 0, len(a.objects))
	for _, o := range a.objects {
		val, quality, ok := decodeElement(a.header.TypeID, o.Element, cfg)
		if !ok {
			continue
		}
		out = append(out, decodedObject{IOA: o.IOA, Val: val, Quality: quality})
	}
	return out
}

// decodeElement 按类型解码一个元素。
func decodeElement(typeID byte, el []byte, cfg *Config) (value, int, bool) {
	switch typeID {
	case typeMSPNA1, typeMSPTA1, typeMSPTB1:
		if len(el) < 1 {
			return value{}, driver.QualityBadParse, false
		}
		v := value{kind: "bool", b: el[0]&0x01 != 0}
		setTimeTag(&v, typeID, el)
		return v, qualityFromSIQ(el[0]), true

	case typeMDPNA1, typeMDPTA1, typeMDPTB1:
		if len(el) < 1 {
			return value{}, driver.QualityBadParse, false
		}
		dpi := int(el[0] & 0x03)
		q := qualityFromDIQ(el[0])
		if q == driver.QualityGood && (dpi == 0 || dpi == 3) {
			q = driver.QualityUncertain
		}
		v := value{
			kind: "int", i: int64(dpi), u: uint64(dpi),
			b: dpi == 2, doublePoint: true,
		}
		setTimeTag(&v, typeID, el)
		return v, q, true

	case typeMSTNA1, typeMSTTA1, typeMSTTB1:
		if len(el) < 2 {
			return value{}, driver.QualityBadParse, false
		}
		// VTI 低 7 位是 7 位补码（-64..63），bit7 为 transient。
		raw := int64(int8(el[0]<<1) >> 1)
		v := value{kind: "int", i: raw, u: uint64(raw), f: float64(raw)}
		setTimeTag(&v, typeID, el)
		return v, qualityFromQDS(el[1]), true

	case typeMBONA1, typeMBOTA1, typeMBOTB1:
		if len(el) < 5 {
			return value{}, driver.QualityBadParse, false
		}
		bits := binary.LittleEndian.Uint32(el[:4])
		v := value{kind: "uint", u: uint64(bits), i: int64(bits), f: float64(bits)}
		setTimeTag(&v, typeID, el)
		return v, qualityFromQDS(el[4]), true

	case typeMMENA1, typeMMETA1, typeMMETD1:
		if len(el) < 3 {
			return value{}, driver.QualityBadParse, false
		}
		nva := int16(binary.LittleEndian.Uint16(el[:2]))
		v := value{kind: "float", f: float64(nva) / normalizedScale}
		setTimeTag(&v, typeID, el)
		return v, qualityFromQDS(el[2]), true

	case typeMMENB1, typeMMETB1, typeMMETE1:
		if len(el) < 3 {
			return value{}, driver.QualityBadParse, false
		}
		sva := int16(binary.LittleEndian.Uint16(el[:2]))
		v := value{kind: "int", i: int64(sva), u: uint64(int64(sva)), f: float64(sva)}
		setTimeTag(&v, typeID, el)
		return v, qualityFromQDS(el[2]), true

	case typeMMENC1, typeMMETC1, typeMMETF1:
		if len(el) < 5 {
			return value{}, driver.QualityBadParse, false
		}
		var bits uint32
		if cfg != nil && cfg.FloatByteOrder == floatOrderBigEndian {
			bits = binary.BigEndian.Uint32(el[:4])
		} else {
			bits = binary.LittleEndian.Uint32(el[:4])
		}
		v := value{kind: "float", f: float64(math.Float32frombits(bits))}
		setTimeTag(&v, typeID, el)
		return v, qualityFromQDS(el[4]), true

	case typeMITNA1, typeMITTA1, typeMITTB1:
		if len(el) < 5 {
			return value{}, driver.QualityBadParse, false
		}
		counter := binary.LittleEndian.Uint32(el[:4])
		v := value{kind: "uint", u: uint64(counter), i: int64(int32(counter)), f: float64(counter)}
		setTimeTag(&v, typeID, el)
		return v, qualityFromBCR(el[4]), true

	case typeMMEND1:
		if len(el) < 2 {
			return value{}, driver.QualityBadParse, false
		}
		nva := int16(binary.LittleEndian.Uint16(el[:2]))
		return value{kind: "float", f: float64(nva) / normalizedScale}, driver.QualityGood, true

	case typeMPSNA1:
		if len(el) < 3 {
			return value{}, driver.QualityBadParse, false
		}
		scd := binary.LittleEndian.Uint16(el[:2])
		v := value{kind: "uint", u: uint64(scd), i: int64(scd)}
		return v, qualityFromQDS(el[2]), true

	// 控制命令元素只在本地回格格式化 WriteResult.Value 时走到这里（收到的
	// 确认帧已在 processASDU 里路由给 Write，不会进监测缓存）。质量位没有
	// 意义，一律 Good。
	case typeCSCNA1:
		if len(el) < 1 {
			return value{}, driver.QualityBadParse, false
		}
		return value{kind: "bool", b: el[0]&0x01 != 0}, driver.QualityGood, true
	case typeCDCNA1:
		if len(el) < 1 {
			return value{}, driver.QualityBadParse, false
		}
		dcs := int64(el[0] & 0x03)
		return value{kind: "int", i: dcs, u: uint64(dcs), b: dcs == 2}, driver.QualityGood, true
	case typeCSENA1:
		if len(el) < 3 {
			return value{}, driver.QualityBadParse, false
		}
		nva := int16(binary.LittleEndian.Uint16(el[:2]))
		return value{kind: "float", f: float64(nva) / normalizedScale}, driver.QualityGood, true
	case typeCSENB1:
		if len(el) < 3 {
			return value{}, driver.QualityBadParse, false
		}
		sva := int16(binary.LittleEndian.Uint16(el[:2]))
		return value{kind: "int", i: int64(sva), u: uint64(int64(sva)), f: float64(sva)}, driver.QualityGood, true
	case typeCSENC1:
		if len(el) < 5 {
			return value{}, driver.QualityBadParse, false
		}
		var bits uint32
		if cfg != nil && cfg.FloatByteOrder == floatOrderBigEndian {
			bits = binary.BigEndian.Uint32(el[:4])
		} else {
			bits = binary.LittleEndian.Uint32(el[:4])
		}
		return value{kind: "float", f: float64(math.Float32frombits(bits))}, driver.QualityGood, true
	}
	return value{}, driver.QualityBadParse, false
}

// setTimeTag 为带时标的类型填事件时间。CP24 没有日期，只填 CP56（有完整日期）。
func setTimeTag(v *value, typeID byte, el []byte) {
	var raw []byte
	switch typeID {
	case typeMSPTB1, typeMDPTB1:
		raw = slice(el, 1, 8)
	case typeMSTTB1:
		raw = slice(el, 2, 9)
	case typeMBOTB1:
		raw = slice(el, 5, 12)
	case typeMMETD1, typeMMETE1:
		raw = slice(el, 3, 10)
	case typeMMETF1, typeMITTB1:
		raw = slice(el, 5, 12)
	default:
		return
	}
	if t, iv := parseCP56(raw); !iv {
		v.t = t
		v.hasTime = true
	}
}

// slice 安全切片：越界返回 nil。
func slice(b []byte, from, to int) []byte {
	if from < 0 || to > len(b) || from > to {
		return nil
	}
	return b[from:to]
}

// ---- 质量描述符 ----
//
// SIQ（SPI bit0）、DIQ（DPI bit0-1）与 QDS（OV bit0）的低位被数值占用，
// 质量位一律在 bit4..7，三者布局相同（IEC 60870-5-101 §7.2.6）：
//
//	BL=0x10 封锁   SB=0x20 取代   NT=0x40 非当前   IV=0x80 无效
//
// BL 表示值被封锁更新，不改变取值本身的有效性，本驱动忽略；IV 判坏值，
// NT/SB 判不确定。

// qualityFlags 解析共享的质量位布局。
func qualityFlags(b byte) int {
	return mapQuality(b&0x80 != 0, b&0x40 != 0, b&0x20 != 0)
}

// qualityFromSIQ 单点信息质量：SPI bit0，质量位 bit4..7。
func qualityFromSIQ(b byte) int { return qualityFlags(b) }

// qualityFromDIQ 双点信息质量：DPI bit0-1，质量位 bit4..7。
func qualityFromDIQ(b byte) int { return qualityFlags(b) }

// qualityFromQDS 测量值/位串/步位置的质量：OV bit0，质量位 bit4..7。
func qualityFromQDS(b byte) int { return qualityFlags(b) }

// qualityFromBCR 累计量 BCR 第 5 字节：SQ0-4、CY5、CA6、IV7。
func qualityFromBCR(b byte) int {
	if b&0x80 != 0 { // IV
		return driver.QualityBad
	}
	if b&0x40 != 0 { // CA 计数器已调整
		return driver.QualityUncertain
	}
	return driver.QualityGood
}

func mapQuality(iv, nt, sb bool) int {
	if iv {
		return driver.QualityBad
	}
	if nt || sb {
		return driver.QualityUncertain
	}
	return driver.QualityGood
}

// ---- 时标 ----

// parseCP24 解析 CP24Time2a（无日期）。返回 IV 位。
func parseCP24(b []byte) (time.Time, bool) {
	if len(b) < 3 {
		return time.Time{}, true
	}
	ms := int(binary.LittleEndian.Uint16(b[:2]))
	minute := int(b[2] & 0x3f)
	iv := b[2]&0x80 != 0
	if ms > 59999 || minute > 59 {
		return time.Time{}, true
	}
	return time.Date(1970, 1, 1, 0, minute, ms/1000, (ms%1000)*int(time.Millisecond), time.UTC), iv
}

// parseCP56 解析 CP56Time2a。返回 IV 位；字段非法时返回零值。
func parseCP56(b []byte) (time.Time, bool) {
	if len(b) < 7 {
		return time.Time{}, true
	}
	ms := int(binary.LittleEndian.Uint16(b[:2]))
	minute := int(b[2] & 0x3f)
	iv := b[2]&0x80 != 0
	hour := int(b[3] & 0x1f)
	day := int(b[4] & 0x1f)
	month := int(b[5] & 0x0f)
	year := int(b[6]&0x7f) + 2000
	if ms > 59999 || minute > 59 || hour > 23 || day < 1 || day > 31 || month < 1 || month > 12 {
		return time.Time{}, true
	}
	return time.Date(year, time.Month(month), day, hour, minute, ms/1000,
		(ms%1000)*int(time.Millisecond), time.UTC), iv
}

// ---- 总召唤 ----

// buildInterrogation 构造站总召唤 ASDU（C_IC_NA_1，COT=6，QOI=20）。
// 调用方负责套 I 帧（填 N(S)/N(R)）。
func buildInterrogation(ca uint16, caSize int, oa byte) []byte {
	a := make([]byte, 0, 10)
	a = append(a, typeCICNA1, 0x01, cotActivation, oa)
	if caSize == 1 {
		a = append(a, byte(ca))
	} else {
		a = append(a, byte(ca), byte(ca>>8))
	}
	a = append(a, 0x00, 0x00, 0x00, 0x14) // IOA=0（站召唤）+ QOI=20
	return a
}

// ---- 控制下发 ----

// commandPayload 已解析并校验过的命令值，按 typeID 取对应字段。
type commandPayload struct {
	boolean    bool    // C_SC：true=合
	doubleCode byte    // C_DC：1=分，2=合
	nva        int16   // C_SE_NA：归一化 -32767..32767
	sva        int16   // C_SE_NB：标度化
	r32        float32 // C_SE_NC：短浮点
}

// buildCommandASDU 构造控制命令 ASDU（COT=6 激活，SQ=0，单对象）。
// 调用方负责套 I 帧（填 N(S)/N(R)）。
func buildCommandASDU(ca uint16, caSize int, oa byte, typeID byte, ioa uint32, element []byte) []byte {
	a := make([]byte, 0, 9+len(element))
	a = append(a, typeID, 0x01, cotActivation, oa)
	if caSize == 1 {
		a = append(a, byte(ca))
	} else {
		a = append(a, byte(ca), byte(ca>>8))
	}
	a = append(a, byte(ioa), byte(ioa>>8), byte(ioa>>16))
	return append(a, element...)
}

// encodeCommandElement 编码命令元素。select=true 置 S/E=1（选择），否则执行。
// 数值范围已由 write 路径校验，这里不再报错。
func encodeCommandElement(cfg *Config, typeID byte, p commandPayload, selectBit bool) []byte {
	se := byte(0)
	if selectBit {
		se = 0x80
	}
	switch typeID {
	case typeCSCNA1:
		b := byte(0)
		if p.boolean {
			b = 0x01
		}
		return []byte{b | se}
	case typeCDCNA1:
		return []byte{p.doubleCode | se}
	case typeCSENA1:
		var out [3]byte
		binary.LittleEndian.PutUint16(out[:2], uint16(p.nva))
		out[2] = se
		return out[:]
	case typeCSENB1:
		var out [3]byte
		binary.LittleEndian.PutUint16(out[:2], uint16(p.sva))
		out[2] = se
		return out[:]
	case typeCSENC1:
		var out [5]byte
		if cfg != nil && cfg.FloatByteOrder == floatOrderBigEndian {
			binary.BigEndian.PutUint32(out[:4], math.Float32bits(p.r32))
		} else {
			binary.LittleEndian.PutUint32(out[:4], math.Float32bits(p.r32))
		}
		out[4] = se
		return out[:]
	default:
		return nil
	}
}

// commandSelectBit 取命令元素里的 S/E 位：单点/双点命令在值字节 bit7，
// 设定值命令在质量描述符（最后一个字节）bit7。第二个返回值报告长度是否足够。
func commandSelectBit(typeID byte, el []byte) (bool, bool) {
	switch typeID {
	case typeCSCNA1, typeCDCNA1:
		if len(el) < 1 {
			return false, false
		}
		return el[0]&0x80 != 0, true
	case typeCSENA1, typeCSENB1:
		if len(el) < 3 {
			return false, false
		}
		return el[2]&0x80 != 0, true
	case typeCSENC1:
		if len(el) < 5 {
			return false, false
		}
		return el[4]&0x80 != 0, true
	default:
		return false, false
	}
}

// ParseIOA 解析点位地址：信息对象地址 IOA，十进制或 0x 十六进制，范围 0..0xFFFFFF。
//
// 0 按 IEC 60870-5-104 标准保留给站级总召唤命令（本驱动的总召唤请求正是用
// IOA=0），但部分站端（0 基址设备、验证用模拟器）用它承载监测点。读路径把
// 24 位地址原样接受不会有命令方向的歧义 —— 不放行它，这类站点的 0 号点位会
// 永远报 quality=bad-address（「地址无效」），而总召唤明明上送了它。控制方向
// 由 Write 单独拒绝 IOA=0。
//
// IEC104 的监测类型由站端对象决定，不由地址编码。标准站端 IOA 唯一，点位
// DataType 只决定输出形态（Kind）；非标站端（模拟器/演示设备）把同一个 IOA
// 发在多种 ASDU 类型下时，DataType 的 Kind 也用于挑选读哪一类（见
// client.pickEntry），因此地址仍然只是一个 IOA 数字。
func ParseIOA(s string) (uint32, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	base := 10
	if len(s) > 2 && strings.EqualFold(s[:2], "0x") {
		base = 16
		s = s[2:]
	}
	v, err := strconv.ParseUint(s, base, 32)
	if err != nil || v > 0xFFFFFF {
		return 0, false
	}
	return uint32(v), true
}

// ---- 输出格式化 ----

// formatValue 按点位 DataType 的 Kind 输出字符串；Kind 缺失时按值的自然类型输出。
func formatValue(v value, dataType string) string {
	kind := typeKind(dataType)
	if kind == "" {
		kind = v.kind
	}
	switch kind {
	case driver.KindBool:
		return formatBool(v)
	case driver.KindInt:
		return strconv.FormatInt(valueToInt(v), 10)
	case driver.KindUInt:
		return strconv.FormatUint(valueToUint(v), 10)
	case driver.KindFloat:
		return strconv.FormatFloat(valueToFloat(v), 'f', -1, 64)
	case driver.KindTime:
		if v.hasTime {
			// IEC104 的 CP56Time2a 是站端本地时间，不带时区。用不带 Z/偏移的
			// 固定格式输出，避免把本地时间标成 UTC。
			return v.t.Format("2006-01-02 15:04:05.000")
		}
		return ""
	default:
		return formatNatural(v)
	}
}

func formatNatural(v value) string {
	switch v.kind {
	case "bool":
		return boolString(v.b)
	case "int":
		return strconv.FormatInt(v.i, 10)
	case "uint":
		return strconv.FormatUint(v.u, 10)
	case "float":
		return strconv.FormatFloat(v.f, 'f', -1, 64)
	default:
		return ""
	}
}

func formatBool(v value) string {
	switch {
	case v.doublePoint:
		// DPI: 1=分, 2=合, 0/3=中间/不确定；bool 点位按 2 为合判定。
		return boolString(v.b)
	case v.kind == "bool":
		return boolString(v.b)
	default:
		return boolString(valueToFloat(v) != 0)
	}
}

func boolString(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func valueToInt(v value) int64 {
	switch v.kind {
	case "int":
		return v.i
	case "uint":
		return int64(v.u)
	case "float":
		return int64(v.f)
	case "bool":
		if v.b {
			return 1
		}
		return 0
	}
	return 0
}

func valueToUint(v value) uint64 {
	switch v.kind {
	case "int":
		if v.i < 0 {
			return 0
		}
		return uint64(v.i)
	case "uint":
		return v.u
	case "float":
		if v.f < 0 {
			return 0
		}
		return uint64(v.f)
	case "bool":
		if v.b {
			return 1
		}
		return 0
	}
	return 0
}

func valueToFloat(v value) float64 {
	switch v.kind {
	case "int":
		return float64(v.i)
	case "uint":
		return float64(v.u)
	case "float":
		return v.f
	case "bool":
		if v.b {
			return 1
		}
		return 0
	}
	return 0
}
