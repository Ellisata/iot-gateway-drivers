// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseConfigArrayTopics(t *testing.T) {
	cfg, err := ParseConfig(`{
		"url": "ws://192.168.1.10:9090/",
		"staleMs": 1200,
		"topics": [
			{"topic": "/joint_states", "type": "sensor_msgs/JointState", "qos": "reliable", "depth": 5},
			"/odom|nav_msgs/msg/Odometry|best_effort|10|200"
		]
	}`)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if cfg.URL != "ws://192.168.1.10:9090" {
		t.Errorf("URL = %q", cfg.URL)
	}
	if cfg.StaleMS != 1200 {
		t.Errorf("StaleMS = %d", cfg.StaleMS)
	}
	if len(cfg.Topics) != 2 {
		t.Fatalf("topics = %+v", cfg.Topics)
	}
	if got := cfg.Topics[0].Type; got != "sensor_msgs/msg/JointState" {
		t.Errorf("type 未补全 msg 段: %q", got)
	}
	if cfg.Topics[0].Depth != 5 || cfg.Topics[0].QoS != "reliable" {
		t.Errorf("topic[0] = %+v", cfg.Topics[0])
	}
	if cfg.Topics[1].Depth != 10 || cfg.Topics[1].ThrottleMS != 200 {
		t.Errorf("topic[1] = %+v", cfg.Topics[1])
	}
}

func TestParseConfigLinesTopics(t *testing.T) {
	cfg, err := ParseConfig(`{
		"url": "ws://robot:9090",
		"topics": "# 注释行\n/joint_states|sensor_msgs/msg/JointState|reliable\n/odom\n"
	}`)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if len(cfg.Topics) != 2 {
		t.Fatalf("topics = %+v", cfg.Topics)
	}
	if cfg.Topics[1].QoS != defaultQoS {
		t.Errorf("默认 QoS = %q", cfg.Topics[1].QoS)
	}
	if cfg.StaleMS != defaultStaleMS {
		t.Errorf("默认 StaleMS = %d", cfg.StaleMS)
	}
}

func TestParseConfigStampField(t *testing.T) {
	cfg, err := ParseConfig(`{
		"url": "ws://robot:9090",
		"topics": [
			{"topic": "/tf", "type": "tf2_msgs/TFMessage", "stampField": "transforms[0].header.stamp"},
			"/custom|std_msgs/msg/String||||meta.stamp",
			"/plain",
			"/off|std_msgs/msg/String||||none"
		]
	}`)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if len(cfg.Topics) != 4 {
		t.Fatalf("topics = %+v", cfg.Topics)
	}
	if got := cfg.Topics[0].StampField; got != "transforms[0].header.stamp" {
		t.Errorf("对象写法 stampField = %q", got)
	}
	if got := cfg.Topics[1].StampField; got != "meta.stamp" {
		t.Errorf("行写法 stampField = %q", got)
	}
	if got := cfg.Topics[2].StampField; got != defaultStampField {
		t.Errorf("缺省 stampField = %q, want %q", got, defaultStampField)
	}
	if got := cfg.Topics[3].StampField; got != "" {
		t.Errorf("none 应关闭源端时间，stampField = %q", got)
	}
}

func TestParseConfigControl(t *testing.T) {
	cfg, err := ParseConfig(`{
		"url": "ws://robot:9090",
		"topics": ["/joint_states"],
		"controlTopic": "/cmd_vel",
		"controlType": "geometry_msgs/Twist",
		"controlWatchdogMs": 300,
		"controlTemplate": {"linear":{"x":0,"y":0,"z":0},"angular":{"x":0,"y":0,"z":0}},
		"controlSafeFrame": {"linear":{"x":0,"y":0,"z":0},"angular":{"x":0,"y":0,"z":0}}
	}`)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if cfg.Control == nil {
		t.Fatal("Control = nil")
	}
	if cfg.Control.Type != "geometry_msgs/msg/Twist" {
		t.Errorf("控制类型 = %q", cfg.Control.Type)
	}
	if cfg.Control.WatchdogMS != 300 {
		t.Errorf("看门狗 = %d", cfg.Control.WatchdogMS)
	}
}

// TestParseConfigTopicStale topic 级新鲜度窗口：对象/行两种写法、0 关闭、
// 缺省（nil）继承设备级。这三态必须能区分开 —— 0 与"没配"是相反的含义。
func TestParseConfigTopicStale(t *testing.T) {
	cfg, err := ParseConfig(`{
		"url": "ws://robot:9090",
		"staleMs": 5000,
		"topics": [
			{"topic": "/low", "staleMs": 0},
			{"topic": "/fast", "staleMs": 1000},
			"/plain",
			"/line|||||||2000"
		]
	}`)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if len(cfg.Topics) != 4 {
		t.Fatalf("topics = %+v", cfg.Topics)
	}
	if w := cfg.Topics[0].StaleMS; w == nil || *w != 0 {
		t.Errorf("/low staleMs = %v，期望显式 0（关闭）", w)
	}
	if w := cfg.Topics[1].StaleMS; w == nil || *w != 1000 {
		t.Errorf("/fast staleMs = %v，期望 1000", w)
	}
	if w := cfg.Topics[2].StaleMS; w != nil {
		t.Errorf("/plain staleMs = %v，期望 nil（继承设备级）", w)
	}
	if w := cfg.Topics[3].StaleMS; w == nil || *w != 2000 {
		t.Errorf("/line staleMs = %v，期望行写法第 8 段 2000", w)
	}
}

// TestControlDisabledWithFormDefaults 表单会把所有控制字段一起提交：空 textarea
// 是 ""、controlQoS 带默认值。controlTopic 为空时这些都必须是“未配置控制”。
func TestControlDisabledWithFormDefaults(t *testing.T) {
	cfg, err := ParseConfig(`{
		"url": "ws://robot:9090",
		"topics": ["/joint_states"],
		"controlTopic": "",
		"controlType": "",
		"controlQoS": "best_effort",
		"controlWatchdogMs": 0,
		"controlTemplate": "",
		"controlSafeFrame": ""
	}`)
	if err != nil {
		t.Fatalf("只读设备不应因表单默认值加载失败: %v", err)
	}
	if cfg.Control != nil {
		t.Errorf("Control = %+v，期望 nil", cfg.Control)
	}
}

// TestControlTypeWithoutTopicFails 用户填了 type 却没填 topic，应当报错而不是静默只读。
func TestControlTypeWithoutTopicFails(t *testing.T) {
	_, err := ParseConfig(`{
		"url": "ws://robot:9090",
		"topics": ["/joint_states"],
		"controlType": "geometry_msgs/msg/Twist"
	}`)
	if err == nil || !strings.Contains(err.Error(), "controlTopic") {
		t.Fatalf("err = %v", err)
	}
}

// TestControlTemplateAsFormString 表单里的 textarea 提交的是字符串，
// protocol_json 里会存成 "{\"linear\":...}"，必须与对象写法一样可用。
func TestControlTemplateAsFormString(t *testing.T) {
	cfg, err := ParseConfig(`{
		"url": "ws://robot:9090",
		"topics": ["/joint_states"],
		"controlTopic": "/cmd_vel",
		"controlType": "geometry_msgs/msg/Twist",
		"controlTemplate": "{\"linear\":{\"x\":0},\"angular\":{\"z\":0}}",
		"controlSafeFrame": ""
	}`)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	frame, err := parseObjectRaw(cfg.Control.Template, "controlTemplate")
	if err != nil {
		t.Fatalf("模板字符串无法解析: %v", err)
	}
	if _, ok := frame["linear"]; !ok {
		t.Errorf("frame = %#v", frame)
	}
	if cfg.Control.SafeFrame != nil {
		safe, err := parseObjectRaw(cfg.Control.SafeFrame, "controlSafeFrame")
		if err != nil || safe != nil {
			t.Errorf("空安全帧应解析为 nil, got %#v, %v", safe, err)
		}
	}
}

func TestParseConfigErrors(t *testing.T) {
	cases := []struct {
		name string
		json string
		want string
	}{
		{"空配置", ``, "url"},
		{"坏 JSON", `{`, "invalid JSON"},
		{"非 ws 协议", `{"url":"http://x:9090","topics":["/a"]}`, "ws://"},
		{"缺主机", `{"url":"ws://","topics":["/a"]}`, "主机"},
		{"缺 topics", `{"url":"ws://x:9090"}`, "topics 不能为空"},
		{"topic 不以 / 开头", `{"url":"ws://x:9090","topics":["a"]}`, "必须以 / 开头"},
		{"重复 topic", `{"url":"ws://x:9090","topics":["/a","/a"]}`, "重复"},
		{"坏 QoS", `{"url":"ws://x:9090","topics":["/a||sometimes"]}`, "qos"},
		{"坏 depth", `{"url":"ws://x:9090","topics":["/a|||x"]}`, "depth"},
		{"坏 stampField", `{"url":"ws://x:9090","topics":["/a|||||bad path"]}`, "stampField"},
		{"坏 maxBytes", `{"url":"ws://x:9090","topics":["/a||||||zz"]}`, "maxBytes"},
		{"坏 topic staleMs", `{"url":"ws://x:9090","topics":["/a|||||||zz"]}`, "staleMs"},
		{"负 topic staleMs", `{"url":"ws://x:9090","topics":["/a|||||||-1"]}`, "不能为负数"},
		{"topic 字段过多", `{"url":"ws://x:9090","topics":["/a|||||x|y|z|w"]}`, "字段过多"},
		{"控制缺 type", `{"url":"ws://x:9090","topics":["/a"],"controlTopic":"/cmd"}`, "controlType"},
		{"控制模板不是对象", `{"url":"ws://x:9090","topics":["/a"],"controlTopic":"/cmd","controlType":"t","controlTemplate":[1]}`, "JSON 对象"},
		{"负 stale", `{"url":"ws://x:9090","topics":["/a"],"staleMs":-1}`, "负数"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseConfig(c.json)
			if err == nil {
				t.Fatalf("期望错误含 %q，实际 nil", c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("错误 = %v，期望含 %q", err, c.want)
			}
		})
	}
}

func TestStaleZeroDisables(t *testing.T) {
	cfg, err := ParseConfig(`{"url":"ws://x:9090","topics":["/a"],"staleMs":0}`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StaleMS != 0 {
		t.Errorf("StaleMS = %d", cfg.StaleMS)
	}
}

func TestConfigFieldNamesStable(t *testing.T) {
	names := ConfigFieldNames()
	seen := map[string]bool{}
	for _, n := range names {
		if n == "" || seen[n] {
			t.Errorf("字段名空或重复: %v", names)
		}
		seen[n] = true
	}
	// 表单字段集合由 main_test.go 与这里比对，改动这里必须同步改表单。
	var raw configRaw
	b, _ := json.Marshal(raw)
	for _, n := range names {
		if !strings.Contains(string(b), `"`+n+`"`) {
			t.Errorf("ConfigFieldNames 里的 %q 不在 configRaw 的 JSON 键中", n)
		}
	}
}

func TestSameEndpoint(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"ws://host:9090", "ws://HOST:9090/", true},
		{"ws://host:9090", "wss://host:9090", false},
		{"ws://host:9090", "ws://host:9091", false},
		{"ws://host:9090?token=x", "ws://host:9090?token=y", false},
	}
	for _, c := range cases {
		if got := sameEndpoint(c.a, c.b); got != c.want {
			t.Errorf("sameEndpoint(%q,%q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
