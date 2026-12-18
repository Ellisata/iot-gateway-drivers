// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Config 一台 ROS 2 机器人（= 一台网关设备）的连接配置。
type Config struct {
	// URL rosbridge WebSocket 地址，ws:// 或 wss://。
	URL string
	// StaleMS 设备级新鲜度窗口（毫秒）：topic 超过这个时长没有新报文时，其
	// 点位报 QualityBadStale。0 表示关闭新鲜度判断（只判断"从未收到过"）。
	// 单个 topic 可用 TopicConfig.StaleMS 覆盖。
	StaleMS int
	// Topics 要订阅的 topic 列表，按 topic 名去重。
	Topics []TopicConfig
	// Control 控制 topic 下发配置，nil 表示该设备不通过 topic 写。
	Control *ControlConfig
	// Services 控制服务下发配置，空表示该设备不通过 service 写。
	//
	// 与控制 topic 不同，service 是“请求-应答”的一次性命令，适合急停、
	// 模式切换、任务触发这类没有持续状态的动作。两者相互独立，可以只配
	// 其中一种，也可以同时配置。
	Services []ServiceConfig
	// Actions ROS 2 Action 任务配置，空表示该设备不通过 action 下发。
	//
	// 提交与取消走 rosbridge 原生 send_action_goal / cancel_action_goal 操作，
	// 结果随原生 action_result 到达；驱动在这里补齐编排：写 action 点即发出
	// goal，按 status topic 关联设备侧 goal UUID，并把生命周期状态、反馈、
	// 结果暴露成只读点位。
	Actions []ActionConfig
}

// ActionConfig 一个 ROS 2 Action Server 的下发与跟踪配置。
type ActionConfig struct {
	// Name Action Server 名，必须以 / 开头，如 /pick_place。
	// 驱动通过 rosbridge 原生 send_action_goal / cancel_action_goal 操作提交/
	// 取消，并订阅 <name>/_action/{feedback,status} 跟踪状态。
	Name string
	// Type Action 类型，如 my_robot/action/PickPlace（可省略 /action/ 段，
	// 解析时补全）。必填：作为 rosbridge 原生 send_action_goal 的 action_type，
	// 也用于订阅 feedback topic 的消息类型；缺 type 的 goal 提交会被拒绝。
	Type string
	// GoalTemplate goal 消息的完整 JSON 对象（不含 goal_id）。写入的
	// action 点位值会按字段路径合并进这个模板后再整帧下发。
	GoalTemplate map[string]any
	// ResultTimeoutMS 从 goal 被接受至终态的时限（毫秒）。0 表示不判超时，
	// 由任务引擎自己控制截止时间。
	ResultTimeoutMS int
	// FeedbackThrottleMS feedback topic 的订阅节流（毫秒），0 表示不节流。
	FeedbackThrottleMS int
	// SingleFlight 同一 action 是否同时只允许一个未结束的 goal。默认 true：
	// 机器人作业单元通常一次只执行一个任务，并发 goal 会互相覆盖工位状态。
	SingleFlight bool
}

// ServiceConfig 一个控制服务（ROS 2 Service）的下发配置。
type ServiceConfig struct {
	// Service 服务名，必须以 / 开头，如 /emergency_stop。
	Service string
	// Type 服务类型（可选），如 std_srvs/srv/Trigger。rosbridge 调用时不需要，
	// 填写便于对照 ros2 service list -t 的输出。
	Type string
	// Args 调用参数模板（JSON 对象）。写入菜单点的值时以此为基座合并；
	// nil 表示按空对象调用。
	Args map[string]any
	// TimeoutMS 调用超时（毫秒），0 表示使用默认 serviceTimeout。
	TimeoutMS int
}

// TopicConfig 一个 ROS 2 topic 的订阅参数。
type TopicConfig struct {
	Topic string `json:"topic"`
	// Type 消息类型，如 sensor_msgs/msg/JointState。允许为空，由 rosbridge 推断；
	// 显式填写能更早发现类型写错。
	Type string `json:"type"`
	// QoS best_effort / reliable / transient_local。默认 best_effort ——
	// best_effort 订阅端与 reliable 发布端在 DDS 里是兼容的，反过来不成立，
	// 因此它是最不容易“静默收不到”的默认值。
	QoS string `json:"qos"`
	// Depth 订阅队列深度，0 表示不发送该字段（由 rosbridge 默认）。
	Depth int `json:"depth"`
	// ThrottleMS rosbridge 的 throttle_rate（毫秒），0 表示不节流。
	ThrottleMS int `json:"throttleMs"`
	// StampField 源端时间字段路径，默认 "header.stamp"。
	//
	// 路径必须指向一个 {sec, nanosec} 对象（也接受 ROS 1 的 secs/nsecs），
	// 例如 TransformStamped 里的 "transforms[0].header.stamp"。取到的时间
	// 写进 ReadResult.TimestampMS，网关落库时作为记录时间；取不到时回落到
	// 报文到达插件的时刻。设为 none/off/- 可显式关闭。
	StampField string `json:"stampField"`
	// MaxBytes 该 topic 单条报文的字节上限。超过时整帧在解码前丢弃并计数，
	// 避免点云/图像这类超大消息拖住唯一的收包协程、反复申请大块内存。
	// 0 表示不限（仍受 WebSocket 64MB 读上限约束）。
	MaxBytes int `json:"maxBytes"`
	// StaleMS 该 topic 的新鲜度窗口覆盖（毫秒）。nil 表示继承设备级
	// Config.StaleMS；0 表示该 topic 不判新鲜度（只判断是否收到过）。
	//
	// 低频（如 0.1Hz）或 latched/一次性 topic 必须显式设置，否则设备级默认
	// 5 秒窗口会把"正常静默"长期判成 QualityBadStale。
	StaleMS *int `json:"staleMs,omitempty"`
}

// ControlConfig 控制下发配置。ROS 2 消息是完整帧，单点写入必须更新并重发
// 整帧，因此这里要带一个模板（或安全帧）作为初始完整消息。
type ControlConfig struct {
	Topic string `json:"topic"`
	Type  string `json:"type"`
	QoS   string `json:"qos"`
	// WatchdogMS 超过这个时长没有新的写请求时，发布一次安全帧。0 表示关闭。
	WatchdogMS int `json:"watchdogMs"`
	// Template 控制消息的初始完整帧（JSON 对象）。为空时从空对象开始，
	// 发出去的报文可能缺必填字段，仅适用于接受部分字段的 topic。
	Template json.RawMessage `json:"template"`
	// SafeFrame 看门狗触发时发布的安全帧（JSON 对象）。为空时回退到 Template。
	SafeFrame json.RawMessage `json:"safeFrame"`
}

const (
	// defaultStaleMS 默认新鲜度窗口。ROS 状态类 topic 常见 1–10Hz，
	// 5 秒足以覆盖偶发丢帧而不至于把慢周期电量 topic 长期判坏。
	defaultStaleMS = 5000
	// defaultQoS 见 TopicConfig.QoS 的说明。
	defaultQoS = "best_effort"
	// defaultStampField ROS 2 标准消息头的时间字段。
	defaultStampField = "header.stamp"
	// connectTimeout rosbridge 建连上限。
	connectTimeout = 5 * time.Second
	// serviceTimeout Ping 与 rosapi 调用上限。
	serviceTimeout = 3 * time.Second
	// writeTimeout 单次 WebSocket 写上限。rosbridge 侧网络停滞时，WriteMessage
	// 会无限阻塞，把持有 ctrl.mu 或会话锁的写路径（以及随之而来的 Close、
	// 重连）一起拖死；给每次写一个硬上限，超时后连接帧已不可信，按写失败断开。
	writeTimeout = 5 * time.Second
)

// configRaw 是 protocol_json 的扁平形状。
//
// 控制相关字段刻意拍平（controlTopic/controlType/...）而不是嵌套对象：
// form-create 的动态对象表单支持有限，扁平字段在界面上最稳，也便于
// ConfigFieldNames 做表单键集合比对。
type configRaw struct {
	URL               string          `json:"url"`
	Topics            json.RawMessage `json:"topics"`
	StaleMS           *int            `json:"staleMs"`
	ControlTopic      string          `json:"controlTopic"`
	ControlType       string          `json:"controlType"`
	ControlQoS        string          `json:"controlQoS"`
	ControlWatchdogMS *int            `json:"controlWatchdogMs"`
	ControlTemplate   json.RawMessage `json:"controlTemplate"`
	ControlSafeFrame  json.RawMessage `json:"controlSafeFrame"`
	// ControlServices 控制服务列表：数组对象写法或逐行文本（表单 textarea）。
	ControlServices json.RawMessage `json:"controlServices"`
	// Actions Action 配置列表：JSON 数组对象，或包成字符串的同一形状
	// （表单 textarea 提交的是字符串）。
	Actions json.RawMessage `json:"actions"`
}

// ConfigFieldNames 返回表单应暴露的配置字段名（protocol_json 的键），按表单顺序。
// 由 main_test.go 的 TestFormsMatchConfigStruct 做集合比对。
func ConfigFieldNames() []string {
	return []string{
		"url", "topics", "staleMs",
		"controlTopic", "controlType", "controlQoS", "controlWatchdogMs",
		"controlTemplate", "controlSafeFrame", "controlServices", "actions",
	}
}

// ParseConfig 从 device.protocol_json 解析 ROS 2 配置。
//
// 字段缺席回退默认值，但以下错误必须报错而不是兜底，因为它们会让配置
// “连上了却一个值都收不到”：
//   - URL 为空、不是 ws/wss 或没有主机；
//   - topics 为空、topic 名不以 / 开头、重复；
//   - QoS 不在白名单；
//   - 控制 topic 配了但缺 type，或模板/安全帧不是 JSON 对象。
func ParseConfig(protocolJSON string) (*Config, error) {
	if strings.TrimSpace(protocolJSON) == "" {
		return nil, fmt.Errorf("ros2 config: url 不能为空")
	}
	var raw configRaw
	if err := json.Unmarshal([]byte(protocolJSON), &raw); err != nil {
		return nil, fmt.Errorf("ros2 config: invalid JSON: %w", err)
	}

	u, err := normalizeURL(raw.URL)
	if err != nil {
		return nil, err
	}

	topics, err := parseTopics(raw.Topics)
	if err != nil {
		return nil, err
	}
	if len(topics) == 0 {
		return nil, fmt.Errorf("ros2 config: topics 不能为空")
	}
	seen := make(map[string]bool, len(topics))
	for i := range topics {
		if seen[topics[i].Topic] {
			return nil, fmt.Errorf("ros2 config: topic %q 重复", topics[i].Topic)
		}
		seen[topics[i].Topic] = true
	}

	cfg := &Config{
		URL:     u,
		StaleMS: defaultStaleMS,
		Topics:  topics,
	}
	if raw.StaleMS != nil {
		if *raw.StaleMS < 0 {
			return nil, fmt.Errorf("ros2 config: staleMs 不能为负数")
		}
		cfg.StaleMS = *raw.StaleMS
	}

	ctrl, err := parseControl(&raw)
	if err != nil {
		return nil, err
	}
	cfg.Control = ctrl

	services, err := parseControlServices(raw.ControlServices)
	if err != nil {
		return nil, err
	}
	seenSvc := make(map[string]bool, len(services))
	for _, svc := range services {
		if seenSvc[svc.Service] {
			return nil, fmt.Errorf("ros2 config: 控制服务 %q 重复", svc.Service)
		}
		seenSvc[svc.Service] = true
	}
	cfg.Services = services

	actions, err := parseActions(raw.Actions)
	if err != nil {
		return nil, err
	}
	seenAct := make(map[string]bool, len(actions))
	for _, act := range actions {
		if seenAct[act.Name] {
			return nil, fmt.Errorf("ros2 config: action %q 重复", act.Name)
		}
		seenAct[act.Name] = true
	}
	cfg.Actions = actions

	return cfg, nil
}

func normalizeURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("ros2 config: url 不能为空")
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("ros2 config: url 无法解析: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "ws", "wss":
	default:
		return "", fmt.Errorf("ros2 config: url 必须是 ws:// 或 wss://，当前为 %q", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("ros2 config: url 缺少主机名")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Path = strings.TrimSuffix(u.Path, "/")
	return u.String(), nil
}

// parseTopics 接受两种写法：
//
//  1. JSON 数组：元素可以是字符串（"topic|type|qos|depth|throttleMs|stampField|maxBytes|staleMs"）
//     或对象 {"topic":..., "type":..., "qos":..., "depth":..., "throttleMs":...,
//     "stampField":..., "maxBytes":..., "staleMs":...}；
//  2. 单个 JSON 字符串：按行拆分，每行是一条
//     "topic|type|qos|depth|throttleMs|stampField|maxBytes|staleMs"。
//
// 表单用第 2 种（textarea 最好填），程序化配置用第 1 种。
func parseTopics(raw json.RawMessage) ([]TopicConfig, error) {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || string(b) == "null" {
		return nil, nil
	}
	switch b[0] {
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(b, &items); err != nil {
			return nil, fmt.Errorf("ros2 config: topics 不是合法数组: %w", err)
		}
		out := make([]TopicConfig, 0, len(items))
		for _, item := range items {
			s := bytes.TrimSpace(item)
			if len(s) == 0 {
				continue
			}
			if s[0] == '"' {
				var line string
				if err := json.Unmarshal(s, &line); err != nil {
					return nil, fmt.Errorf("ros2 config: topics 元素不是合法字符串: %w", err)
				}
				t, err := parseTopicSpec(line)
				if err != nil {
					return nil, err
				}
				out = append(out, t)
				continue
			}
			var t topicObject
			if err := json.Unmarshal(s, &t); err != nil {
				return nil, fmt.Errorf("ros2 config: topics 元素形状不正确: %w", err)
			}
			parsed, err := t.config()
			if err != nil {
				return nil, err
			}
			out = append(out, parsed)
		}
		return out, nil
	case '"':
		var text string
		if err := json.Unmarshal(b, &text); err != nil {
			return nil, fmt.Errorf("ros2 config: topics 不是合法字符串: %w", err)
		}
		var out []TopicConfig
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			t, err := parseTopicSpec(line)
			if err != nil {
				return nil, err
			}
			out = append(out, t)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("ros2 config: topics 必须是数组或按行分隔的字符串")
	}
}

// topicObject 数组元素的对象形状。
type topicObject struct {
	Topic      string `json:"topic"`
	Type       string `json:"type"`
	QoS        string `json:"qos"`
	Depth      *int   `json:"depth"`
	ThrottleMS *int   `json:"throttleMs"`
	StampField string `json:"stampField"`
	MaxBytes   *int   `json:"maxBytes"`
	StaleMS    *int   `json:"staleMs"`
}

func (o topicObject) config() (TopicConfig, error) {
	t := TopicConfig{Topic: o.Topic, Type: o.Type, QoS: o.QoS, StampField: o.StampField}
	if o.Depth != nil {
		t.Depth = *o.Depth
	}
	if o.ThrottleMS != nil {
		t.ThrottleMS = *o.ThrottleMS
	}
	if o.MaxBytes != nil {
		t.MaxBytes = *o.MaxBytes
	}
	if o.StaleMS != nil {
		t.StaleMS = o.StaleMS
	}
	return normalizeTopic(t)
}

// parseTopicSpec 解析 "topic|type|qos|depth|throttleMs|stampField|maxBytes|staleMs"，
// 后七项可省略，不允许超过八项。
func parseTopicSpec(line string) (TopicConfig, error) {
	parts := strings.Split(line, "|")
	if len(parts) > 8 {
		return TopicConfig{}, fmt.Errorf("ros2 config: topic 行 %q 字段过多，最多 topic|type|qos|depth|throttleMs|stampField|maxBytes|staleMs", line)
	}
	t := TopicConfig{Topic: strings.TrimSpace(parts[0])}
	if len(parts) > 1 {
		t.Type = strings.TrimSpace(parts[1])
	}
	if len(parts) > 2 {
		t.QoS = strings.TrimSpace(parts[2])
	}
	if len(parts) > 3 && strings.TrimSpace(parts[3]) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(parts[3]))
		if err != nil {
			return TopicConfig{}, fmt.Errorf("ros2 config: topic %q 的 depth 不是整数", t.Topic)
		}
		t.Depth = n
	}
	if len(parts) > 4 && strings.TrimSpace(parts[4]) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(parts[4]))
		if err != nil {
			return TopicConfig{}, fmt.Errorf("ros2 config: topic %q 的 throttleMs 不是整数", t.Topic)
		}
		t.ThrottleMS = n
	}
	if len(parts) > 5 {
		t.StampField = strings.TrimSpace(parts[5])
	}
	if len(parts) > 6 && strings.TrimSpace(parts[6]) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(parts[6]))
		if err != nil {
			return TopicConfig{}, fmt.Errorf("ros2 config: topic %q 的 maxBytes 不是整数", t.Topic)
		}
		t.MaxBytes = n
	}
	if len(parts) > 7 && strings.TrimSpace(parts[7]) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(parts[7]))
		if err != nil {
			return TopicConfig{}, fmt.Errorf("ros2 config: topic %q 的 staleMs 不是整数", t.Topic)
		}
		t.StaleMS = &n
	}
	return normalizeTopic(t)
}

func normalizeTopic(t TopicConfig) (TopicConfig, error) {
	t.Topic = strings.TrimSpace(t.Topic)
	if t.Topic == "" {
		return TopicConfig{}, fmt.Errorf("ros2 config: topic 名不能为空")
	}
	if !strings.HasPrefix(t.Topic, "/") {
		return TopicConfig{}, fmt.Errorf("ros2 config: topic %q 必须以 / 开头", t.Topic)
	}
	if strings.ContainsAny(t.Topic, " \t\r\n#") {
		return TopicConfig{}, fmt.Errorf("ros2 config: topic %q 含空白或 #", t.Topic)
	}
	t.Type = normalizeMessageType(t.Type)
	if t.Depth < 0 {
		return TopicConfig{}, fmt.Errorf("ros2 config: topic %q 的 depth 不能为负数", t.Topic)
	}
	if t.ThrottleMS < 0 {
		return TopicConfig{}, fmt.Errorf("ros2 config: topic %q 的 throttleMs 不能为负数", t.Topic)
	}
	if t.MaxBytes < 0 {
		return TopicConfig{}, fmt.Errorf("ros2 config: topic %q 的 maxBytes 不能为负数", t.Topic)
	}
	if t.StaleMS != nil && *t.StaleMS < 0 {
		return TopicConfig{}, fmt.Errorf("ros2 config: topic %q 的 staleMs 不能为负数", t.Topic)
	}
	q, err := normalizeQoS(t.QoS)
	if err != nil {
		return TopicConfig{}, fmt.Errorf("ros2 config: topic %q: %w", t.Topic, err)
	}
	t.QoS = q
	sf, err := normalizeStampField(t.StampField)
	if err != nil {
		return TopicConfig{}, fmt.Errorf("ros2 config: topic %q: %w", t.Topic, err)
	}
	t.StampField = sf
	return t, nil
}

// normalizeStampField 归一化源端时间字段路径。
// 空串取标准 header.stamp；none/off/- 显式关闭；其余必须是合法字段路径。
func normalizeStampField(s string) (string, error) {
	s = strings.TrimSpace(s)
	switch strings.ToLower(s) {
	case "":
		return defaultStampField, nil
	case "none", "off", "-":
		return "", nil
	}
	if _, err := parsePath(s); err != nil {
		return "", fmt.Errorf("stampField %q 不是合法字段路径: %w", s, err)
	}
	return s, nil
}

// normalizeMessageType 把 sensor_msgs/JointState 补成 sensor_msgs/msg/JointState。
// 已经是 pkg/msg/Type 或 pkg/srv/Type 的原样保留。
func normalizeMessageType(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "/msg/") || strings.Contains(s, "/srv/") {
		return s
	}
	if strings.Count(s, "/") == 1 {
		return s[:strings.Index(s, "/")] + "/msg/" + s[strings.Index(s, "/")+1:]
	}
	return s
}

func normalizeQoS(s string) (string, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.ReplaceAll(s, "-", "_")
	if s == "" {
		return defaultQoS, nil
	}
	switch s {
	case "best_effort", "reliable", "transient_local":
		return s, nil
	default:
		return "", fmt.Errorf("qos 只能是 best_effort / reliable / transient_local，当前为 %q", s)
	}
}

func parseControl(raw *configRaw) (*ControlConfig, error) {
	// controlTopic 是控制能力的总开关。
	//
	// **不能把“任一控制字段非空”当开关**：form-create 会把表单里的全部字段
	// 一起提交，未填的文本项是空串、select 项带默认值（controlQoS 默认
	// best_effort）。若按“任一字段非空”判断，每个从界面保存的只读设备都会
	// 被误判成配了控制却缺 topic，直接加载失败。
	topic := strings.TrimSpace(raw.ControlTopic)
	if topic == "" {
		// 只读设备允许带默认 QoS 与空模板；但用户若真填了 type/看门狗/模板，
		// 说明他以为自己在配控制，报错比静默忽略更有用。
		if strings.TrimSpace(raw.ControlType) != "" ||
			(raw.ControlWatchdogMS != nil && *raw.ControlWatchdogMS > 0) ||
			rawHasContent(raw.ControlTemplate) ||
			rawHasContent(raw.ControlSafeFrame) {
			return nil, fmt.Errorf("ros2 config: 配置了控制参数但 controlTopic 为空")
		}
		return nil, nil
	}
	if !strings.HasPrefix(topic, "/") {
		return nil, fmt.Errorf("ros2 config: controlTopic %q 必须以 / 开头", topic)
	}
	typ := normalizeMessageType(raw.ControlType)
	if typ == "" {
		return nil, fmt.Errorf("ros2 config: controlType 不能为空")
	}
	q, err := normalizeQoS(raw.ControlQoS)
	if err != nil {
		return nil, fmt.Errorf("ros2 config: controlQoS: %w", err)
	}
	watchdog := 0
	if raw.ControlWatchdogMS != nil {
		if *raw.ControlWatchdogMS < 0 {
			return nil, fmt.Errorf("ros2 config: controlWatchdogMs 不能为负数")
		}
		watchdog = *raw.ControlWatchdogMS
	}
	if err := validateObject(raw.ControlTemplate, "controlTemplate"); err != nil {
		return nil, err
	}
	if err := validateObject(raw.ControlSafeFrame, "controlSafeFrame"); err != nil {
		return nil, err
	}
	return &ControlConfig{
		Topic:      topic,
		Type:       typ,
		QoS:        q,
		WatchdogMS: watchdog,
		Template:   raw.ControlTemplate,
		SafeFrame:  raw.ControlSafeFrame,
	}, nil
}

// parseControlServices 解析控制服务列表，接受两种写法：
//
//  1. JSON 数组：元素可以是对象 {"service":..., "type":..., "timeoutMs":..., "args":{...}}，
//     也可以是字符串 "service|type|timeoutMs|argsJSON"；
//  2. 单个 JSON 字符串：按行拆分，每行是一条 "service|type|timeoutMs|argsJSON"。
//
// 表单用第 2 种（textarea 最好填），程序化配置用第 1 种。空字符串按“未配置”
// 处理，与表单提交空 textarea 的形态对齐。
func parseControlServices(raw json.RawMessage) ([]ServiceConfig, error) {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || string(b) == "null" {
		return nil, nil
	}
	if b[0] == '"' {
		var text string
		if err := json.Unmarshal(b, &text); err != nil {
			return nil, fmt.Errorf("ros2 config: controlServices 不是合法字符串: %w", err)
		}
		var out []ServiceConfig
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			svc, err := parseServiceSpec(line)
			if err != nil {
				return nil, err
			}
			out = append(out, svc)
		}
		return out, nil
	}
	if b[0] != '[' {
		return nil, fmt.Errorf("ros2 config: controlServices 必须是数组或按行分隔的字符串")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(b, &items); err != nil {
		return nil, fmt.Errorf("ros2 config: controlServices 不是合法数组: %w", err)
	}
	out := make([]ServiceConfig, 0, len(items))
	for _, item := range items {
		s := bytes.TrimSpace(item)
		if len(s) == 0 {
			continue
		}
		if s[0] == '"' {
			var line string
			if err := json.Unmarshal(s, &line); err != nil {
				return nil, fmt.Errorf("ros2 config: controlServices 元素不是合法字符串: %w", err)
			}
			svc, err := parseServiceSpec(line)
			if err != nil {
				return nil, err
			}
			out = append(out, svc)
			continue
		}
		var obj serviceObject
		if err := json.Unmarshal(s, &obj); err != nil {
			return nil, fmt.Errorf("ros2 config: controlServices 元素形状不正确: %w", err)
		}
		svc, err := obj.config()
		if err != nil {
			return nil, err
		}
		out = append(out, svc)
	}
	return out, nil
}

// parseActions 解析 Action 配置列表，接受两种写法：
//
//  1. JSON 数组：元素是对象 {"name":..., "type":..., "goalTemplate":{...},
//     "resultTimeoutMs":..., "feedbackThrottleMs":..., "singleFlight":...}；
//  2. 单个 JSON 字符串：字符串内容是同样的 JSON 数组。表单 textarea 提交的
//     就是字符串，和 controlTemplate 的处理一致。
//
// 空串/空数组按“未配置”处理。
func parseActions(raw json.RawMessage) ([]ActionConfig, error) {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || string(b) == "null" {
		return nil, nil
	}
	if b[0] == '"' {
		var text string
		if err := json.Unmarshal(b, &text); err != nil {
			return nil, fmt.Errorf("ros2 config: actions 不是合法字符串: %w", err)
		}
		b = bytes.TrimSpace([]byte(text))
		if len(b) == 0 {
			return nil, nil
		}
	}
	if b[0] != '[' {
		return nil, fmt.Errorf("ros2 config: actions 必须是 JSON 数组")
	}
	var items []actionObject
	if err := json.Unmarshal(b, &items); err != nil {
		return nil, fmt.Errorf("ros2 config: actions 不是合法数组: %w", err)
	}
	out := make([]ActionConfig, 0, len(items))
	for _, obj := range items {
		act, err := obj.config()
		if err != nil {
			return nil, err
		}
		out = append(out, act)
	}
	return out, nil
}

// actionObject 数组元素的对象形状。
type actionObject struct {
	Name               string          `json:"name"`
	Type               string          `json:"type"`
	GoalTemplate       json.RawMessage `json:"goalTemplate"`
	ResultTimeoutMS    *int            `json:"resultTimeoutMs"`
	FeedbackThrottleMS *int            `json:"feedbackThrottleMs"`
	SingleFlight       *bool           `json:"singleFlight"`
}

func (o actionObject) config() (ActionConfig, error) {
	act := ActionConfig{Name: o.Name, Type: o.Type, SingleFlight: true}
	if o.ResultTimeoutMS != nil {
		act.ResultTimeoutMS = *o.ResultTimeoutMS
	}
	if o.FeedbackThrottleMS != nil {
		act.FeedbackThrottleMS = *o.FeedbackThrottleMS
	}
	if o.SingleFlight != nil {
		act.SingleFlight = *o.SingleFlight
	}
	goal, err := parseObjectRaw(o.GoalTemplate, "action goalTemplate")
	if err != nil {
		return ActionConfig{}, err
	}
	act.GoalTemplate = goal
	return normalizeAction(act)
}

func normalizeAction(act ActionConfig) (ActionConfig, error) {
	act.Name = strings.TrimSpace(act.Name)
	if act.Name == "" {
		return ActionConfig{}, fmt.Errorf("ros2 config: action 的 name 不能为空")
	}
	if !strings.HasPrefix(act.Name, "/") {
		return ActionConfig{}, fmt.Errorf("ros2 config: action %q 的 name 必须以 / 开头", act.Name)
	}
	if strings.ContainsAny(act.Name, " \t\r\n#|:") {
		return ActionConfig{}, fmt.Errorf("ros2 config: action %q 的 name 含空白、#、| 或 :", act.Name)
	}
	// 用户很容易误填成 "<name>/_action/send_goal" 这类内部接口名；这里直接拒绝，
	// 比在运行期拼出 "_action/_action/send_goal" 后报服务不存在更可读。
	if strings.Contains(act.Name, "/_action") {
		return ActionConfig{}, fmt.Errorf("ros2 config: action %q 只要 Action Server 名，不要带 /_action 内部接口", act.Name)
	}
	act.Type = normalizeActionType(act.Type)
	if act.ResultTimeoutMS < 0 {
		return ActionConfig{}, fmt.Errorf("ros2 config: action %q 的 resultTimeoutMs 不能为负数", act.Name)
	}
	if act.FeedbackThrottleMS < 0 {
		return ActionConfig{}, fmt.Errorf("ros2 config: action %q 的 feedbackThrottleMs 不能为负数", act.Name)
	}
	return act, nil
}

// normalizeActionType 把 my_robot/PickPlace 补成 my_robot/action/PickPlace。
// 已经带 /action/ 的原样保留；空串原样返回，提交 goal 时由 dispatchGoal 拒绝
// （缺少 action_type）。
func normalizeActionType(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	parts := strings.Split(s, "/")
	if len(parts) == 2 {
		return parts[0] + "/action/" + parts[1]
	}
	return s
}

// serviceObject 数组元素的对象形状。
type serviceObject struct {
	Service   string          `json:"service"`
	Type      string          `json:"type"`
	TimeoutMS *int            `json:"timeoutMs"`
	Args      json.RawMessage `json:"args"`
}

func (o serviceObject) config() (ServiceConfig, error) {
	svc := ServiceConfig{Service: o.Service, Type: o.Type}
	if o.TimeoutMS != nil {
		svc.TimeoutMS = *o.TimeoutMS
	}
	args, err := parseObjectRaw(o.Args, "控制服务参数")
	if err != nil {
		return ServiceConfig{}, err
	}
	svc.Args = args
	return normalizeService(svc)
}

// parseServiceSpec 解析 "service|type|timeoutMs|argsJSON"，后三项可省略。
// argsJSON 本身可能含 |，因此只切前 3 个分隔符。
func parseServiceSpec(line string) (ServiceConfig, error) {
	parts := strings.SplitN(line, "|", 4)
	svc := ServiceConfig{Service: strings.TrimSpace(parts[0])}
	if len(parts) > 1 {
		svc.Type = strings.TrimSpace(parts[1])
	}
	if len(parts) > 2 && strings.TrimSpace(parts[2]) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(parts[2]))
		if err != nil {
			return ServiceConfig{}, fmt.Errorf("ros2 config: 控制服务 %q 的 timeoutMs 不是整数", svc.Service)
		}
		svc.TimeoutMS = n
	}
	if len(parts) > 3 && strings.TrimSpace(parts[3]) != "" {
		args, err := parseObjectRaw(json.RawMessage(strings.TrimSpace(parts[3])), "控制服务参数")
		if err != nil {
			return ServiceConfig{}, err
		}
		svc.Args = args
	}
	return normalizeService(svc)
}

func normalizeService(svc ServiceConfig) (ServiceConfig, error) {
	svc.Service = strings.TrimSpace(svc.Service)
	if svc.Service == "" {
		return ServiceConfig{}, fmt.Errorf("ros2 config: 控制服务的 service 名不能为空")
	}
	if !strings.HasPrefix(svc.Service, "/") {
		return ServiceConfig{}, fmt.Errorf("ros2 config: 控制服务 %q 必须以 / 开头", svc.Service)
	}
	if strings.ContainsAny(svc.Service, " \t\r\n#|") {
		return ServiceConfig{}, fmt.Errorf("ros2 config: 控制服务 %q 含空白、# 或 |", svc.Service)
	}
	svc.Type = normalizeMessageType(svc.Type)
	if svc.TimeoutMS < 0 {
		return ServiceConfig{}, fmt.Errorf("ros2 config: 控制服务 %q 的 timeoutMs 不能为负数", svc.Service)
	}
	return svc, nil
}

func validateObject(raw json.RawMessage, field string) error {
	_, err := parseObjectRaw(raw, field)
	return err
}

// rawHasContent 判断一个 RawMessage 字段是否真的有内容。
// 表单提交的空 textarea 是 `""`（两个引号的 JSON 字符串），不是 nil，
// 必须解一层字符串再判断，否则空值会被当成“用户填了”。
func rawHasContent(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || string(b) == "null" {
		return false
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err == nil {
			return strings.TrimSpace(s) != ""
		}
	}
	return true
}

// parseObjectRaw 解析一个“可能被表单包成字符串”的 JSON 对象字段。
//
// form-create 的 input(textarea) 提交的是字符串，因此 protocol_json 里
// controlTemplate 既可能是对象（程序化配置），也可能是
// "{\"linear\":{...}}"（表单保存）。两种都必须接受，否则界面上填了模板，
// 驱动侧会报“不是 JSON 对象”，而用户看不出问题在哪里。
func parseObjectRaw(raw json.RawMessage, field string) (map[string]any, error) {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || string(b) == "null" {
		return nil, nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return nil, fmt.Errorf("ros2 config: %s 不是合法的 JSON 字符串: %w", field, err)
		}
		b = bytes.TrimSpace([]byte(s))
		if len(b) == 0 {
			return nil, nil
		}
	}
	var obj map[string]any
	if err := json.Unmarshal(b, &obj); err != nil {
		return nil, fmt.Errorf("ros2 config: %s 不是合法的 JSON 对象: %w", field, err)
	}
	if obj == nil {
		return nil, fmt.Errorf("ros2 config: %s 必须是 JSON 对象", field)
	}
	return obj, nil
}

// sameEndpoint 比较两个 rosbridge 地址是否指向同一条连接。
// 只比较 scheme/host/path，查询串（如 token）视为链路语义的一部分。
func sameEndpoint(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	if err1 != nil || err2 != nil {
		return a == b
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) &&
		strings.EqualFold(ua.Host, ub.Host) &&
		strings.TrimSuffix(ua.Path, "/") == strings.TrimSuffix(ub.Path, "/") &&
		ua.RawQuery == ub.RawQuery
}
