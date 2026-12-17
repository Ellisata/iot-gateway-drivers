// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// TestTopicListSpec 能力声明必须完整：有标题/说明/英文译文与合法预算。
func TestTopicListSpec(t *testing.T) {
	spec := TopicList()
	if strings.TrimSpace(spec.Title) == "" {
		t.Error("Title 不能为空")
	}
	if strings.TrimSpace(spec.Description) == "" {
		t.Error("Description 不能为空（用户理解结果性质的主要来源）")
	}
	if spec.TitleI18n["en"] == "" || spec.DescriptionI18n["en"] == "" {
		t.Error("缺少英文译文")
	}
	if spec.MaxBudgetMs != 8000 {
		t.Errorf("MaxBudgetMs = %d，期望 8000", spec.MaxBudgetMs)
	}
}

// TestListTopicsReturnsTopicsAndTypes 成功路径：名+类型返回，并复用 topicInfos
// 的过滤/去重/类型归一规则。
func TestListTopicsReturnsTopicsAndTypes(t *testing.T) {
	fb, wsURL := newFakeBridge(t)
	fb.setService("/rosapi/topics", map[string]any{
		"topics": []any{
			"/joint_states",
			"/tf",
			"/joint_states",     // 重复
			"no_slash",          // 非法
			"/has space",        // 非法
			"/pipe|x",           // 非法（配置行分隔符）
			"/cmd_vel",
		},
		"types": []any{
			"sensor_msgs/JointState", // 简写应归一成 sensor_msgs/msg/JointState
			"",                       // 类型缺失
			"tf2_msgs/msg/TFMessage", // 重复项的类型不应覆盖第一条
			"std_msgs/msg/String",
			"std_msgs/msg/String",
			"std_msgs/msg/String",
			"geometry_msgs/msg/Twist",
		},
	})

	res, err := ListTopics(`{"url":"`+wsURL+`"}`, time.Now().Add(3*time.Second))
	if err != nil {
		t.Fatalf("ListTopics 失败: %v", err)
	}
	want := []driver.TopicInfo{
		{Name: "/joint_states", Type: "sensor_msgs/msg/JointState"},
		{Name: "/tf"},
		{Name: "/cmd_vel", Type: "geometry_msgs/msg/Twist"},
	}
	if len(res.Topics) != len(want) {
		t.Fatalf("Topics = %+v，期望 %+v", res.Topics, want)
	}
	for i := range want {
		if res.Topics[i] != want[i] {
			t.Errorf("Topics[%d] = %+v，期望 %+v", i, res.Topics[i], want[i])
		}
	}

	op := fb.waitOp(t, "call_service")
	if op["service"] != "/rosapi/topics" {
		t.Errorf("调用的服务 = %v，期望 /rosapi/topics", op["service"])
	}
}

// TestListTopicsIgnoresTopicsField 只读 url，不要求 topics 字段合法/存在。
func TestListTopicsIgnoresTopicsField(t *testing.T) {
	fb, wsURL := newFakeBridge(t)
	_ = fb
	cases := []string{
		`{"url":"` + wsURL + `"}`,
		`{"url":"` + wsURL + `","topics":""}`,
		`{"url":"` + wsURL + `","topics":123}`,
		`{"url":"` + wsURL + `","topics":"写坏的行|a|b|c|d|e|f|g|h|i"}`,
	}
	for _, cfg := range cases {
		res, err := ListTopics(cfg, time.Now().Add(3*time.Second))
		if err != nil {
			t.Errorf("配置 %s 不应失败: %v", cfg, err)
			continue
		}
		if len(res.Topics) != 1 || res.Topics[0].Name != "/joint_states" {
			t.Errorf("配置 %s 返回 Topics=%+v", cfg, res.Topics)
		}
	}
}

// TestListTopicsURLValidation url 缺失/非法/JSON 损坏必须报错，且不发起连接。
func TestListTopicsURLValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  string
		sub  string
	}{
		{"空配置", "", "url 不能为空"},
		{"空白配置", "   ", "url 不能为空"},
		{"缺 url", `{"topics":""}`, "url 不能为空"},
		{"非法 JSON", `{not json`, "invalid JSON"},
		{"非 ws 协议", `{"url":"http://127.0.0.1:9090"}`, "ws://"},
		{"缺主机", `{"url":"ws://"}`, "主机"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ListTopics(tc.cfg, time.Now().Add(time.Second))
			if err == nil {
				t.Fatal("应返回错误")
			}
			if !strings.Contains(err.Error(), tc.sub) {
				t.Errorf("错误 %q 未包含 %q", err.Error(), tc.sub)
			}
		})
	}
}

// TestListTopicsEmptyList 空列表是成功，且返回非 nil 切片。
func TestListTopicsEmptyList(t *testing.T) {
	fb, wsURL := newFakeBridge(t)
	fb.setService("/rosapi/topics", map[string]any{
		"topics": []any{},
		"types":  []any{},
	})

	res, err := ListTopics(`{"url":"`+wsURL+`"}`, time.Now().Add(3*time.Second))
	if err != nil {
		t.Fatalf("空列表不应报错: %v", err)
	}
	if res.Topics == nil || len(res.Topics) != 0 {
		t.Fatalf("Topics = %#v，期望非 nil 空切片", res.Topics)
	}
}

// TestListTopicsDialFailure 不可达目标必须报错（不是空成功）。
func TestListTopicsDialFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	_, err = ListTopics(`{"url":"ws://`+addr+`"}`, time.Now().Add(800*time.Millisecond))
	if err == nil {
		t.Fatal("连不上 rosbridge 应返回错误")
	}
	if !strings.Contains(err.Error(), "连接 rosbridge 失败") {
		t.Errorf("错误 %q 应说明建连失败", err.Error())
	}
}

// TestListTopicsRosapiFailure rosbridge 可达但 rosapi 缺失/拒绝调用时报错。
func TestListTopicsRosapiFailure(t *testing.T) {
	fb, wsURL := newFakeBridge(t)
	fb.failService("/rosapi/topics")

	_, err := ListTopics(`{"url":"`+wsURL+`"}`, time.Now().Add(2*time.Second))
	if err == nil {
		t.Fatal("rosapi 调用失败应返回错误")
	}
	if !strings.Contains(err.Error(), "rosapi 调用失败") {
		t.Errorf("错误 %q 应说明 rosapi 调用失败", err.Error())
	}
}

// TestListTopicsTimeout rosapi 静默时必须在预算内返回超时错误。
func TestListTopicsTimeout(t *testing.T) {
	fb, wsURL := newFakeBridge(t)
	fb.setServiceSilent("/rosapi/topics")

	started := time.Now()
	_, err := ListTopics(`{"url":"`+wsURL+`"}`, time.Now().Add(200*time.Millisecond))
	if err == nil {
		t.Fatal("rosapi 无应答应返回超时错误")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("错误应包装 context.DeadlineExceeded，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "超时") {
		t.Errorf("错误 %q 应说明超时", err.Error())
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Errorf("耗时 %s 超出预算过多", elapsed)
	}
}

// TestListTopicsExpiredDeadline 已经过期的截止时刻立即返回，不发起连接。
func TestListTopicsExpiredDeadline(t *testing.T) {
	_, err := ListTopics(`{"url":"ws://127.0.0.1:9090"}`, time.Now().Add(-time.Second))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("错误 = %v，期望 DeadlineExceeded", err)
	}
}

// TestTopicInfosCompatWithTopicLines 重构后 topicInfos 与 topicLines 的产出一致，
// 防止扫描预填与表单读取两条路径漂移。
func TestTopicInfosCompatWithTopicLines(t *testing.T) {
	topics := []string{"/a", "/b", "/a", "bad", "/c"}
	types := []string{"pkg/msg/A", "pkg/B", "x/msg/Y"}
	infos := topicInfos(topics, types)
	lines := topicLines(topics, types)
	if len(infos) != len(lines) {
		t.Fatalf("topicInfos=%d 条，topicLines=%d 条", len(infos), len(lines))
	}
	for i := range infos {
		want := infos[i].Name
		if infos[i].Type != "" {
			want += "|" + infos[i].Type
		}
		if lines[i] != want {
			t.Errorf("lines[%d] = %q，期望 %q", i, lines[i], want)
		}
	}
	// 结果必须可被 Config 的按行格式接受（topic|type 形态）。
	raw, _ := json.Marshal(map[string]any{"url": "ws://127.0.0.1:9090", "topics": strings.Join(lines, "\n")})
	if _, err := ParseConfig(string(raw)); err != nil {
		t.Fatalf("读取结果的逐行写法应能被 ParseConfig 解析: %v", err)
	}
}
