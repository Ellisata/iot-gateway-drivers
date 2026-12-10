// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"encoding/json"
	"testing"
)

func mustSegs(t *testing.T, path string) []Segment {
	t.Helper()
	segs, err := parsePath(path)
	if err != nil {
		t.Fatalf("parsePath(%q): %v", path, err)
	}
	return segs
}

func TestParseStampMSROS2(t *testing.T) {
	msg := map[string]any{
		"header": map[string]any{
			"stamp": map[string]any{"sec": float64(1_700_000_000), "nanosec": float64(123_456_789)},
		},
	}
	// 毫秒精度：123456789ns -> 123ms。
	if got := parseStampMS(msg, mustSegs(t, "header.stamp")); got != 1_700_000_000_123 {
		t.Errorf("parseStampMS = %d", got)
	}
}

func TestParseStampMSROS1Aliases(t *testing.T) {
	msg := map[string]any{
		"header": map[string]any{
			"stamp": map[string]any{"secs": 1_700_000_001, "nsecs": 250_000_000},
		},
	}
	if got := parseStampMS(msg, mustSegs(t, "header.stamp")); got != 1_700_000_001_250 {
		t.Errorf("parseStampMS = %d", got)
	}
}

func TestParseStampMSArrayPath(t *testing.T) {
	msg := map[string]any{
		"transforms": []any{
			map[string]any{"header": map[string]any{"stamp": map[string]any{
				"sec": json.Number("1700000002"), "nanosec": json.Number("500000000"),
			}}},
		},
	}
	if got := parseStampMS(msg, mustSegs(t, "transforms[0].header.stamp")); got != 1_700_000_002_500 {
		t.Errorf("parseStampMS = %d", got)
	}
}

func TestParseStampMSMissingOrInvalid(t *testing.T) {
	valid := func() map[string]any {
		return map[string]any{
			"header": map[string]any{
				"stamp": map[string]any{"sec": float64(1), "nanosec": float64(0)},
			},
		}
	}
	withStamp := func(sec, nsec any) map[string]any {
		return map[string]any{
			"header": map[string]any{"stamp": map[string]any{"sec": sec, "nanosec": nsec}},
		}
	}

	cases := []struct {
		name string
		msg  any
		path string
	}{
		{"没有 header", map[string]any{"position": []any{1.0}}, "header.stamp"},
		{"stamp 不是对象", map[string]any{"header": map[string]any{"stamp": 12.0}}, "header.stamp"},
		{"缺少 sec", map[string]any{"header": map[string]any{"stamp": map[string]any{"nanosec": 1.0}}}, "header.stamp"},
		{"sec 是字符串", withStamp("1700000000", 0.0), "header.stamp"},
		{"sec 非整数", withStamp(1.5, 0.0), "header.stamp"},
		{"sec 为负", withStamp(-1.0, 0.0), "header.stamp"},
		{"sec 超出 int32", withStamp(float64(1<<40), 0.0), "header.stamp"},
		{"nanosec 超界", withStamp(1.0, float64(1_000_000_000)), "header.stamp"},
		{"零时间按未设置", withStamp(0.0, 0.0), "header.stamp"},
		{"数组越界", valid(), "transforms[0].header.stamp"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := parseStampMS(c.msg, mustSegs(t, c.path)); got != 0 {
				t.Errorf("parseStampMS = %d, want 0（回落到达时间）", got)
			}
		})
	}
}
