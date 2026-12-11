// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"strings"
	"testing"
)

func TestParseServiceAddress(t *testing.T) {
	trigger, err := parseServiceAddress("service:/emergency_stop")
	if err != nil {
		t.Fatalf("解析无参数地址: %v", err)
	}
	if trigger.Service != "/emergency_stop" || trigger.HasPath {
		t.Errorf("trigger = %+v", trigger)
	}

	mode, err := parseServiceAddress("  SERVICE:/set_mode#mode  ")
	if err != nil {
		t.Fatalf("解析参数地址: %v", err)
	}
	if mode.Service != "/set_mode" || !mode.HasPath || len(mode.Segments) != 1 || mode.Segments[0].Name != "mode" {
		t.Errorf("mode = %+v", mode)
	}

	nested, err := parseServiceAddress("service:/configure#poses[1].frame")
	if err != nil {
		t.Fatalf("解析嵌套路径: %v", err)
	}
	if len(nested.Segments) != 2 || nested.Segments[0].Name != "poses" || nested.Segments[0].Index != 1 {
		t.Errorf("nested = %+v", nested)
	}
}

func TestParseServiceAddressErrors(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"/cmd_vel#linear.x", "service:"},
		{"service:", "缺少服务名"},
		{"service:estop", "必须以 / 开头"},
		{"service:/estop#", "缺少参数路径"},
		{"service:/e stop", "含空白"},
		{"service:/estop#bad path", "字段"},
	}
	for _, c := range cases {
		t.Run(c.raw, func(t *testing.T) {
			_, err := parseServiceAddress(c.raw)
			if c.want == "" {
				if err != nil {
					t.Fatalf("应解析成功: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v，期望含 %q", err, c.want)
			}
		})
	}
}

func TestIsServiceAddress(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"service:/estop", true},
		{" SERVICE:/estop ", true},
		{"/cmd_vel#linear.x", false},
		{"service", false},
		{"", false},
	}
	for _, c := range cases {
		if got := isServiceAddress(c.raw); got != c.want {
			t.Errorf("isServiceAddress(%q) = %v, want %v", c.raw, got, c.want)
		}
	}
}
