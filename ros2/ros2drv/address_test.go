// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import "testing"

func TestParseAddress(t *testing.T) {
	cases := []struct {
		raw   string
		topic string
		key   string
	}{
		{"/joint_states#position[0]", "/joint_states", "/joint_states#position[0]"},
		{"/odom#pose.pose.position.x", "/odom", "/odom#pose.pose.position.x"},
		{"/robot/state#tasks[2].state", "/robot/state", "/robot/state#tasks[2].state"},
		{"  /a#b[01]  ", "/a", "/a#b[1]"},
	}
	for _, c := range cases {
		addr, err := ParseAddress(c.raw)
		if err != nil {
			t.Fatalf("ParseAddress(%q): %v", c.raw, err)
		}
		if addr.Topic != c.topic || addr.Key() != c.key {
			t.Errorf("ParseAddress(%q) = %q topic %q", c.raw, addr.Key(), addr.Topic)
		}
	}
}

func TestParseAddressErrors(t *testing.T) {
	bad := []string{
		"joint_states#position",
		"/joint_states",
		"/joint_states#",
		"/joint_states#position[",
		"/joint_states#position[-1]",
		"/joint_states#position[x]",
		"/joint_states#position[0]x",
		"/joint_states#.position",
		"/joint_states#position..x",
		"/joint#1abc",
		"/bad topic#x",
	}
	for _, raw := range bad {
		if _, err := ParseAddress(raw); err == nil {
			t.Errorf("ParseAddress(%q) 期望错误", raw)
		}
	}
}

func TestAddressExtract(t *testing.T) {
	msg := map[string]any{
		"position": []any{0.1, 0.2},
		"pose": map[string]any{
			"pose": map[string]any{"position": map[string]any{"x": 1.5}},
		},
		"ok": true,
	}
	addr, _ := ParseAddress("/t#position[1]")
	if v, ok := addr.Extract(msg); !ok || v != 0.2 {
		t.Errorf("position[1] = %v, %v", v, ok)
	}
	addr, _ = ParseAddress("/t#pose.pose.position.x")
	if v, ok := addr.Extract(msg); !ok || v != 1.5 {
		t.Errorf("pose.x = %v, %v", v, ok)
	}
	addr, _ = ParseAddress("/t#position[9]")
	if _, ok := addr.Extract(msg); ok {
		t.Error("越界下标不应命中")
	}
	addr, _ = ParseAddress("/t#missing")
	if _, ok := addr.Extract(msg); ok {
		t.Error("缺失字段不应命中")
	}
}

func TestAddressSet(t *testing.T) {
	root := map[string]any{
		"linear":  map[string]any{"x": 0.0, "y": 0.0},
		"angular": map[string]any{"z": 0.0},
	}
	addr, _ := ParseAddress("/cmd#linear.x")
	if !addr.Set(root, 0.5) {
		t.Fatal("Set 失败")
	}
	if root["linear"].(map[string]any)["x"] != 0.5 {
		t.Errorf("linear.x = %v", root["linear"])
	}
	if root["linear"].(map[string]any)["y"] != 0.0 {
		t.Error("Set 不应丢掉同对象的其它字段")
	}

	// 创建中间对象
	addr, _ = ParseAddress("/cmd#new.nested.value")
	if !addr.Set(root, "v") {
		t.Fatal("Set 新路径失败")
	}
	if root["new"].(map[string]any)["nested"].(map[string]any)["value"] != "v" {
		t.Errorf("new.nested.value 未写入")
	}

	// 数组按需扩展
	addr, _ = ParseAddress("/cmd#arr[2].name")
	if !addr.Set(root, "n") {
		t.Fatal("Set 数组失败")
	}
	arr := root["arr"].([]any)
	if len(arr) != 3 || arr[2].(map[string]any)["name"] != "n" {
		t.Errorf("arr = %#v", arr)
	}
}
