// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package iec104

import (
	"bufio"
	"fmt"
)

// IEC 60870-5-104 APCI（应用规约控制信息）封帧。
//
//	0x68 | LEN | CTRL[4] | ASDU
//
// LEN = CTRL + ASDU 的字节数，范围 4..253（1 字节长度字段，APDU 总长最大 255）。
const (
	startByte   = 0x68
	apciHdrLen  = 2
	apciCtrlLen = 4
	minAPDULen  = apciCtrlLen
	maxAPDULen  = 253

	// seqMod 15 位序号模数（控制域低 15 位是 N(S)/N(R)）。
	seqMod = 32768
)

// U 帧功能码（控制域第 1 字节）。
const (
	uStartDTAct = 0x07
	uStartDTCon = 0x0B
	uStopDTAct  = 0x13
	uStopDTCon  = 0x23
	uTestFRAct  = 0x43
	uTestFRCon  = 0x83
)

// apdu 一个已定界的 APDU：控制域 4 字节 + ASDU。
type apdu struct {
	control [apciCtrlLen]byte
	asdu    []byte
}

func (a apdu) isI() bool { return a.control[0]&0x01 == 0 }
func (a apdu) isS() bool { return a.control[0]&0x03 == 0x01 }
func (a apdu) isU() bool { return a.control[0]&0x03 == 0x03 }

// ns 返回 I 帧的发送序号 N(S)。
func (a apdu) ns() uint16 {
	return (uint16(a.control[0]) | uint16(a.control[1])<<8) >> 1
}

// nr 返回 I/S 帧的接收序号 N(R)（下一个期望接收的序号）。
func (a apdu) nr() uint16 {
	return (uint16(a.control[2]) | uint16(a.control[3])<<8) >> 1
}

// uFunc 返回 U 帧功能码。
func (a apdu) uFunc() byte { return a.control[0] }

// seqInc 15 位序号自增（32767 → 0）。
func seqInc(n uint16) uint16 { return (n + 1) % seqMod }

// encodeIFrame 编码一个 I 帧。NS/NR 均为 15 位，按低有效字节在前写入控制域。
func encodeIFrame(ns, nr uint16, asdu []byte) ([]byte, error) {
	if len(asdu)+apciCtrlLen > maxAPDULen {
		return nil, fmt.Errorf("iec104: ASDU 过长（%d 字节，上限 %d）", len(asdu), maxAPDULen-apciCtrlLen)
	}
	frame := make([]byte, apciHdrLen+apciCtrlLen+len(asdu))
	frame[0] = startByte
	frame[1] = byte(apciCtrlLen + len(asdu))
	frame[2] = byte(ns << 1)
	frame[3] = byte(ns >> 7)
	frame[4] = byte(nr << 1)
	frame[5] = byte(nr >> 7)
	copy(frame[6:], asdu)
	return frame, nil
}

// encodeSFrame 编码一个 S 帧（仅确认接收序号）。
func encodeSFrame(nr uint16) []byte {
	return []byte{startByte, apciCtrlLen, 0x01, 0x00, byte(nr << 1), byte(nr >> 7)}
}

// encodeUFrame 编码一个 U 帧（STARTDT / STOPDT / TESTFR）。
func encodeUFrame(fn byte) []byte {
	return []byte{startByte, apciCtrlLen, fn, 0x00, 0x00, 0x00}
}

// readAPDU 从字节流中读取一个完整 APDU。
//
// 用 bufio.Peek + Discard 而不是 io.ReadFull：连接设置了 1s 读截止时间用于
// 保活/确认等内务，超时会让 ReadFull 丢掉已读到的半帧字节，流从此错位。
// Peek 在超时时保留缓冲区里的字节，下一轮继续拼帧，因此半帧不会丢。
func readAPDU(br *bufio.Reader) (apdu, error) {
	hdr, err := br.Peek(apciHdrLen)
	if err != nil {
		return apdu{}, err
	}
	if hdr[0] != startByte {
		return apdu{}, fmt.Errorf("iec104: 帧起始字节非法 0x%02X", hdr[0])
	}
	n := int(hdr[1])
	if n < minAPDULen || n > maxAPDULen {
		return apdu{}, fmt.Errorf("iec104: APDU 长度非法 %d", n)
	}
	frame, err := br.Peek(apciHdrLen + n)
	if err != nil {
		return apdu{}, err
	}
	// Peek 返回的是内部缓冲的切片，Discard 后会复用，必须拷贝。
	buf := make([]byte, apciHdrLen+n)
	copy(buf, frame)
	if _, err := br.Discard(apciHdrLen + n); err != nil {
		return apdu{}, err
	}
	var ctrl [apciCtrlLen]byte
	copy(ctrl[:], buf[apciHdrLen:apciHdrLen+apciCtrlLen])
	return apdu{control: ctrl, asdu: buf[apciHdrLen+apciCtrlLen:]}, nil
}

// parseAPDU 解析一段完整的 APDU 字节（测试与防御性校验用）。
func parseAPDU(raw []byte) (apdu, error) {
	if len(raw) < apciHdrLen+minAPDULen {
		return apdu{}, fmt.Errorf("iec104: APDU 过短（%d 字节）", len(raw))
	}
	if raw[0] != startByte {
		return apdu{}, fmt.Errorf("iec104: 帧起始字节非法 0x%02X", raw[0])
	}
	n := int(raw[1])
	if n < minAPDULen || n > maxAPDULen {
		return apdu{}, fmt.Errorf("iec104: APDU 长度非法 %d", n)
	}
	if len(raw) != apciHdrLen+n {
		return apdu{}, fmt.Errorf("iec104: APDU 长度字段 %d 与实际 %d 不符", n, len(raw)-apciHdrLen)
	}
	var ctrl [apciCtrlLen]byte
	copy(ctrl[:], raw[apciHdrLen:apciHdrLen+apciCtrlLen])
	return apdu{control: ctrl, asdu: raw[apciHdrLen+apciCtrlLen:]}, nil
}
