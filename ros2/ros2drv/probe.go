// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// ==================== 局域网扫描发现 ====================
//
// 本文件实现 ROS 2 的「单目标探测」：给我一个 IP:端口，判断上面是否跑着
// rosbridge。
//
// **只能扫 rosbridge，扫不到纯 DDS 节点。** ROS 2 的原生发现是 DDS/RTPS 组播，
// 而本插件为守住 CGO_ENABLED=0 刻意不绑 DDS（见 main.go 的包注释）—— 于是
// "发现"只能落在插件实际能连的那条链路上：rosbridge 的 WebSocket 端点。
// 只跑 DDS、没启动 rosbridge 的机器人不会出现在结果里，这条限制写进了
// Discovery().Description，用户看得见。
//
// **判据是「rosapi/topics 有应答」，不是「9090 端口开着」。** 与 Mitsubishi/FINS/S7
// 同一层意思：9090 上跑着别的 WebSocket 服务很常见，而它们不会回一条
// service_response。这个判据与驱动现有的 Ping 完全一致（driver.go 的 pingVia），
// 复用的是同一条 callService 实现 —— 探测得通的设备，Ping 也一定通。
//
// **顺带预填订阅配置。** rosapi/topics 返回的 topic 与类型直接写进
// DiscoveredDevice.ProtocolJSON。这不是锦上添花：ParseConfig 要求 topics 非空
//（配置里漏掉 topic 的设备连上了也一个值都收不到），没有预填，扫描出来的一键
// 设备在保存后加载就会失败。Description 要提醒用户预填的是**全部** topic
//（含图像/点云这类高频大消息），建设备时应按需删减。

const (
	// defaultRosbridgePort rosbridge_suite 的默认 WebSocket 端口。
	// 扫描表单里可覆盖，与设备的 url 配置保持一致。
	defaultRosbridgePort = 9090

	// defaultProbeBudget 未指定预算时的兜底值，与 Discovery().MaxBudgetMs 一致。
	defaultProbeBudget = 8 * time.Second

	// defaultProbeTimeout 单目标"建连 + 调一次 rosapi"的基准超时。
	//
	// 局域网里这两步是毫秒级，1500 已经非常宽松；它同时是目标不可达时每台
	// 候选付出的代价，因此扫描一个网段的总耗时基本由它决定。
	defaultProbeTimeout = 1500 * time.Millisecond
)

// scanForm ROS 2 的扫描选项表单（form-create schema）。
//
// 三项都**有合理默认值**，缺项不报错：协议缺省 ws、端口用 9090、超时用 1500ms。
const scanForm = `{
  "rule": [
    {"type":"select","field":"scheme","title":"{{$t.scheme_title}}","value":"ws",
     "info":"{{$t.scheme_info}}",
     "options":[{"label":"ws","value":"ws"},{"label":"wss","value":"wss"}]},
    {"type":"input","field":"path","title":"{{$t.path_title}}","$required":false,
     "info":"{{$t.path_info}}"},
    {"type":"inputNumber","field":"timeoutMs","title":"{{$t.timeoutMs_title}}","$required":false,"value":1500,
     "info":"{{$t.timeoutMs_info}}"}
  ],
  "options": {
    "form":{"inline":false,"hideRequiredAsterisk":false,"labelPosition":"right","size":"default","labelWidth":"125px"},
    "resetBtn":{"show":false,"innerText":"重置"},
    "submitBtn":{"show":false,"innerText":"提交"},
    "language":{
      "zh-cn":{
        "scheme_title":"WebSocket 协议",
        "scheme_info":"rosbridge 默认是 ws。机器人启用了 TLS 时选 wss，且网关必须信任机器人证书（自签名证书会握手失败）",
        "path_title":"WebSocket 路径",
        "path_info":"rosbridge 默认监听根路径，留空即可。经反向代理挂到子路径时填写，例如 /rosbridge",
        "timeoutMs_title":"单目标超时(ms)",
        "timeoutMs_info":"默认 1500。一次探测只有「建连 + 调一次 rosapi/topics」，目标不可达时每台会等满这个时间，因此扫描一个网段的总耗时基本由它决定：调小可显著加快扫描，代价是慢设备可能被漏掉"
      },
      "en":{
        "scheme_title":"WebSocket scheme",
        "scheme_info":"rosbridge uses ws by default. Choose wss when TLS is enabled; the gateway must trust the robot certificate, and a self-signed certificate makes the handshake fail",
        "path_title":"WebSocket path",
        "path_info":"rosbridge listens on the root path by default; leave empty. Set it when a reverse proxy mounts rosbridge under a subpath, for example /rosbridge",
        "timeoutMs_title":"Per-target timeout (ms)",
        "timeoutMs_info":"Defaults to 1500. A probe performs one connect plus one rosapi/topics call. An unreachable target waits the full time, so this largely determines how long a subnet scan takes. Lowering it speeds up the scan at the cost of missing slow devices"
      }
    }
  }
}`

// Discovery 返回 ROS2.Bridge 的扫描能力声明，供 main.go 填进 Meta.Protocols。
//
// **逐主机单播**：rosbridge 没有 UDP 广播/组播发现机制（ROS 2 的 DDS 发现不经过
// rosbridge），能做的只有逐主机拨 TCP。Transport 声明为 tcp，网关可先做短超时
// 的 TCP 预筛，把大网段里绝大多数不可达地址在探测前就排掉。
func Discovery() *driver.DiscoverySpec {
	return &driver.DiscoverySpec{
		Title: "ROS 2 rosbridge 扫描",
		Description: "逐主机连接默认 9090/TCP，建立 WebSocket 后调用 /rosapi/topics，" +
			"能返回 service_response 即认定是 rosbridge。" +
			"**判据是 rosapi 应答，不是端口开着** —— 9090 上跑着别的 WebSocket 服务不会回出 rosapi 形状的响应。" +
			"三点须先知道：" +
			"① 只扫描 rosbridge 端点：只跑 DDS、没有启动 rosbridge 的机器人不会被发现；" +
			"② 扫描结果的订阅配置由 rosapi/topics **预填全部 topic**（含图像/点云等高频大消息），" +
			"一键建设备时请按需删减；" +
			"③ 机器人的 rosbridge 不在默认端口或挂在子路径时，请在扫描选项里改端口 / 路径；" +
			"wss 需要网关信任机器人证书。",
		TitleI18n: map[string]string{
			"en": "ROS 2 rosbridge scan",
		},
		DescriptionI18n: map[string]string{
			"en": "Connects to 9090/TCP on each host by default, opens a WebSocket, and calls /rosapi/topics. " +
				"A service_response identifies a rosbridge endpoint. " +
				"The criterion is a rosapi reply, not an open port, so other WebSocket services on 9090 do not respond in the rosapi shape. " +
				"Three things to know: " +
				"(1) Only rosbridge endpoints are scanned. Robots that run DDS only without rosbridge are not discovered. " +
				"(2) The subscription config in the result is prefilled with **all** topics reported by rosapi/topics (including high-rate image and point cloud topics). Trim it when creating the device. " +
				"(3) If rosbridge listens on a non-default port or a subpath, change the port or path in the scan options. wss requires the gateway to trust the robot certificate.",
		},
		FormJSON:    json.RawMessage(scanForm),
		DefaultPort: defaultRosbridgePort,
		TargetMode:  driver.TargetModeUnicast,
		// probe 的第一步就是 TCP 拨号，网关可先做短超时的 TCP 预筛。
		Transport: driver.ProbeTransportTCP,
		// 8s：够一次拨号加一次 rosapi 调用在最坏情况下跑满默认超时。
		// 网关侧的 probe RPC 超时 = 本值 + 固定余量（pluginhost 的 probeRPCGrace）。
		MaxBudgetMs: 8000,
	}
}

// rawInt 容错整数：同时接受 JSON 数字与数字字符串。
//
// form-create 的不同控件产出的 JSON 形态不一致，而声明成 int 时一份带字符串的
// 选项会让 json.Unmarshal **整体**报错 —— 不是那一个字段失效，而是整次扫描全失败。
// 与 s7drv / finsdrv / mitsubishidrv 的 rawInt 是同一条理由的独立实现
// （本仓库规定插件之间不得互相 import）。
type rawInt struct {
	set bool
	val int
}

func (r *rawInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if s == "" || s == "null" {
		return nil
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		// 认不出就当作没配，走默认值 / 由调用方按缺失处理。
		return nil
	}
	r.set = true
	r.val = v
	return nil
}

// probeOptions 解析后的扫描选项。
type probeOptions struct {
	scheme  string
	path    string
	timeout time.Duration
}

type probeOptionsRaw struct {
	Scheme    string `json:"scheme"`
	Path      string `json:"path"`
	TimeoutMs rawInt `json:"timeoutMs"`
}

// parseProbeOptions 解析扫描选项。options 为空（长度 0）时全部走默认值。
func parseProbeOptions(options json.RawMessage) (probeOptions, error) {
	opt := probeOptions{
		scheme:  "ws",
		timeout: defaultProbeTimeout,
	}
	if len(options) == 0 {
		return opt, nil
	}

	var raw probeOptionsRaw
	if err := json.Unmarshal(options, &raw); err != nil {
		return opt, fmt.Errorf("解析扫描选项失败: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(raw.Scheme)) {
	case "":
		// 默认 ws。
	case "ws", "wss":
		opt.scheme = strings.ToLower(strings.TrimSpace(raw.Scheme))
	default:
		return opt, fmt.Errorf("扫描选项 scheme 只能是 ws 或 wss，当前为 %q", raw.Scheme)
	}
	opt.path = strings.TrimSpace(raw.Path)
	if opt.path != "" && !strings.HasPrefix(opt.path, "/") {
		opt.path = "/" + opt.path
	}
	if raw.TimeoutMs.set && raw.TimeoutMs.val > 0 {
		opt.timeout = time.Duration(raw.TimeoutMs.val) * time.Millisecond
	}
	return opt, nil
}

// Probe 探测单个 rosbridge 目标。
//
// 返回 (nil, nil) 表示"这个目标上没有 rosbridge" —— **"没扫到"不是错误**：
// 端口不通、是别的服务、或者设备根本不在，都是扫描的正常结果。把这类情况报成
// error 会让一次 /24 扫描产生两百多条错误噪声。
//
// error 只用于**选项本身有问题**（选项 JSON 解析不出来或 scheme 非法），那是
// 用户的输入错误，值得原样报出来让前端显示。
//
// 一定在 budget 内返回：建连与 rosapi 调用的超时都从剩余预算里反推。
func Probe(target driver.ScanTarget, options json.RawMessage, budget time.Duration) ([]driver.DiscoveredDevice, error) {
	opt, err := parseProbeOptions(options)
	if err != nil {
		return nil, err
	}
	if budget <= 0 {
		budget = defaultProbeBudget
	}
	deadline := time.Now().Add(budget)
	started := time.Now()

	host := strings.TrimSpace(target.Host)
	if host == "" {
		return nil, nil
	}
	if target.Broadcast {
		// 防御性分支：本协议的 Discovery 声明的是 unicast，引擎不会给我们广播目标。
		logDebug("probe: 跳过广播目标 %s（ROS 2 的扫描是逐主机单播）", host)
		return nil, nil
	}
	port := target.Port
	if port <= 0 {
		port = defaultRosbridgePort
	}

	u := url.URL{
		Scheme: opt.scheme,
		Host:   net.JoinHostPort(host, strconv.Itoa(port)),
		Path:   opt.path,
	}
	wsURL := u.String()

	// 本次探测分到的预算 = min(用户填的超时, 剩余预算)。不这么钳，一个填大了的
	// 超时值就能把"prober 一定在 Budget 内返回"这条承诺变成一个摆设。
	wait := opt.timeout
	if remaining := time.Until(deadline); remaining < wait {
		wait = remaining
	}
	if wait <= 0 {
		return nil, nil
	}

	cli, err := dialClient(wsURL, wait)
	if err != nil {
		logDebug("probe: %s 不是 rosbridge（建连失败）: %v", wsURL, err)
		return nil, nil
	}
	defer cli.close()

	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil, nil
	}
	if remaining < wait {
		wait = remaining
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()

	values, err := cli.callService(ctx, "/rosapi/topics", map[string]any{})
	if err != nil {
		// 建连成功但 rosapi 没有应答：可能是别的 WebSocket 服务，也可能是
		// rosbridge 启动了但 rosapi 节点缺失。两者都不算命中（Ping 对后者会报错，
		// 扫描这里只是"这不是一台可用的 ROS 2 设备"）。
		logDebug("probe: %s 无 rosapi 应答: %v", wsURL, err)
		return nil, nil
	}

	topics, types := topicsAndTypes(values)
	lines := topicLines(topics, types)

	// ProtocolJSON 的键名必须与 configRaw（config.go）逐一对应。topics 用
	// 按行分隔的字符串形态（与表单 textarea 一致），解析器两种都接受。
	protoJSON, err := json.Marshal(map[string]any{
		"url":    wsURL,
		"topics": strings.Join(lines, "\n"),
	})
	if err != nil {
		// map[string]any 编码不可能失败；防御性返回 nil 以免把一次成功的探测
		// 变成一条 RPC 错误。
		logDebug("probe: 组装 ProtocolJSON 失败: %v", err)
		return nil, nil
	}

	logDebug("probe: %s 命中 rosbridge（%d 个 topic）", wsURL, len(topics))
	return []driver.DiscoveredDevice{{
		Host:         host,
		Port:         port,
		Name:         "ROS 2 设备",
		ProtocolJSON: string(protoJSON),
		Extra: []driver.Attribute{
			{Name: "识别方式", Value: "rosapi/topics 应答"},
			{Name: "topic 数", Value: strconv.Itoa(len(topics))},
			{Name: "rosbridge", Value: wsURL},
		},
		ElapsedMs: int(time.Since(started).Milliseconds()),
	}}, nil
}

// topicsAndTypes 从 /rosapi/topics 的 values 里取 topic 名与类型。
//
// rosapi/Topics 返回两个平行的字符串数组（topics、types）。旧版本可能只有
// topics，或两个数组长度不一致 —— 这类情况按"类型缺失"处理，交给
// topicLines 只写 topic 名（rosbridge 会自行推断类型）。
func topicsAndTypes(values any) (topics, types []string) {
	m, ok := values.(map[string]any)
	if !ok {
		return nil, nil
	}
	return stringsOf(m["topics"]), stringsOf(m["types"])
}

func stringsOf(v any) []string {
	switch arr := v.(type) {
	case []any:
		out := make([]string, 0, len(arr))
		for _, item := range arr {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return arr
	default:
		return nil
	}
}

// topicInfos 把 rosapi/topics 的平行数组组装成去重后的条目列表。
//
//   - topic 名不以 / 开头或含空白的，直接跳过（写进配置也解析不了）；
//   - 类型缺失（types 较短或该项为空）时 Type 留空；
//   - 重复的 topic 只保留第一条。
//
// 设备扫描的 ProtocolJSON 预填（topicLines）与设备表单的「从设备读取 topic 列表」
// （ListTopics）共用这一份过滤与归一规则，保证两条路径不会漂移。
func topicInfos(topics, types []string) []driver.TopicInfo {
	seen := make(map[string]bool, len(topics))
	out := make([]driver.TopicInfo, 0, len(topics))
	for i, topic := range topics {
		topic = strings.TrimSpace(topic)
		if topic == "" || !strings.HasPrefix(topic, "/") || strings.ContainsAny(topic, " \t\r\n#|") {
			continue
		}
		if seen[topic] {
			continue
		}
		seen[topic] = true
		info := driver.TopicInfo{Name: topic}
		if i < len(types) && strings.TrimSpace(types[i]) != "" {
			info.Type = normalizeMessageType(types[i])
		}
		out = append(out, info)
	}
	return out
}

// topicLines 把 topic/type 组装成订阅配置的逐行写法。
func topicLines(topics, types []string) []string {
	infos := topicInfos(topics, types)
	lines := make([]string, 0, len(infos))
	for _, info := range infos {
		if info.Type != "" {
			lines = append(lines, info.Name+"|"+info.Type)
		} else {
			lines = append(lines, info.Name)
		}
	}
	return lines
}
