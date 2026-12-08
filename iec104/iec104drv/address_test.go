// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package iec104

import "testing"

func TestParseIOA(t *testing.T) {
	ok := []struct {
		in   string
		want uint32
	}{
		// 0 是标准保留的站级地址，但部分站端（0 基址设备）用它承载监测点；
		// 读路径按 24 位地址原样接受，控制方向由 Write 拒绝（见 ParseIOA 的注释）。
		{"0", 0},
		{"0x0", 0},
		{"1001", 1001},
		{" 42 ", 42},
		{"0x3E9", 1001},
		{"0X3e9", 1001},
		{"16777215", 0xFFFFFF},
		{"0xFFFFFF", 0xFFFFFF},
		{"0007", 7},
	}
	for _, c := range ok {
		got, valid := ParseIOA(c.in)
		if !valid || got != c.want {
			t.Errorf("ParseIOA(%q) = %d,%v，期望 %d,true", c.in, got, valid, c.want)
		}
	}

	bad := []string{"", " ", "16777216", "0x1000000", "abc", "-1", "1.5", "0xZZ"}
	for _, in := range bad {
		if got, valid := ParseIOA(in); valid {
			t.Errorf("ParseIOA(%q) 应失败，实际 %d", in, got)
		}
	}
}
