// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// ==================== 点位范围扫描（采样报文展开） ====================
//
// 本文件实现 ROS 2 的点位扫描。形态是**原生枚举**的一种：列出的不是"某段地址里
// 读得到的那些"，而是设备实际发布的消息结构 —— 每个 topic 临时订阅一条报文，
// 把 JSON 树展开成可寻址的 topic#field.path 点位。
//
// **为什么不用 /rosapi/message_details。** 它能直接返回消息字段定义，看起来是
// 更干净的枚举途径，但在 ROS 2 的 rosapi 上有成串的已知崩溃：std_msgs/Float32、
// sensor_msgs/JointState、含 bounded array / wstring 的类型都会让 rosapi 节点
// 抛异常；更糟的是服务回调死掉之后，**同一节点上的所有 rosapi 调用（包括 Ping
// 依赖的 /rosapi/topics）会一直失败，直到重启 rosbridge**。一个"点一下发现点位"
// 的按钮把用户的采集链路整个打挂，是不可接受的交换。采样走的是驱动自己逐帧
// 收包、解码的同一条链路，没有新的崩溃面。
//
// 采样法的代价写在 Description 里，一条都不能省（与 OPC UA 的"五条局限"同理）：
// 没发布的 topic 枚举不出来、数值类型只能猜 Double、数组长度是采样时刻的。
//
// **与 OPC UA 同形的一处**：不返回值（DiscoveredPoint.Value 留空），也不读
// 类型属性 —— 每条点位的 CommonDataType 来自值的 JSON 形态（bool/string/数字），
// 因此结果级的 AssumedCommonDataType 为空，前端会隐藏"显示 0 值"那套开关。
//
// **与其它协议最关键的一处不同**：点位能采到的前提是它所属 topic 已在设备配置
// 里订阅（driver.go 的 Read 对未订阅 topic 直接给 QualityBadAddress）。所以默认
// 扫描范围是"已订阅 topic"；"全部 topic" 只负责列出来，不会改订阅配置。

const (
	// pointScanMaxPoints 单次扫描最多返回多少个点位。
	//
	// 上限存在的意义不是性能而是**事故半径**：应答帧要走 pluginwire 的写锁，
	// 而那份锁是该插件进程上所有协议共用的 —— 一份几百 KB 的应答会把它们一起
	// 头阻塞。2000 个点位（每个一行、几十字节）是几十 KB 的量级，一次能过管道。
	// 与 PointDiscovery().MaxPoints 必须一致。
	pointScanMaxPoints = 2000

	// pointScanBudgetMs 本协议声明的整段扫描预算（毫秒）。
	//
	// 报 8000：默认采样窗口 3000ms，加上建连与 rosapi/topics（仅"全部 topic"
	// 范围）绰绰有余。网关侧实际生效的是 min(本值, pluginhost 的
	// pointScanGatewayBudgetCapMs = 7000ms)，因为这条链路是同步 HTTP。
	pointScanBudgetMs = 8000

	// pointScanDialTimeout 建连上限。
	pointScanDialTimeout = 3 * time.Second

	// pointScanRequestTimeout 单次 rosapi 调用上限（只有"全部 topic"范围会调）。
	pointScanRequestTimeout = 3 * time.Second

	// defaultSampleWait 默认采样窗口：订阅之后等每个 topic 的第一条报文多久。
	defaultSampleWait = 3000 * time.Millisecond

	// defaultMaxArrayIndex 变长数组默认展开到哪个下标（含）。
	//
	// 采样能看到数组的实际长度，这比消息定义更有用；63 覆盖关节、雷达
	// （ranges 数百点会被 MaxPoints 截断）这类常见结构，用户可调大或设 -1 关闭。
	defaultMaxArrayIndex = 63

	// defaultScanMaxBytes 单条采样报文的字节上限。
	//
	// 图像/点云 topic 的报文是 MB 级；扫描只需要一个样本来看结构，不值得为它
	// 解码几十 MB 的 JSON。超限的 topic 在解码前被收包协程丢弃，按"没采到"
	// 处理。0 表示不限（可调）。
	defaultScanMaxBytes = 1 << 20

	// pointScanMaxDepth JSON 嵌套的硬上限，防止病态消息把递归撑爆。
	pointScanMaxDepth = 32
)

// pointScanForm 点位扫描的参数表单。
const pointScanForm = `{
  "rule": [
    {"type":"select","field":"scope","title":"{{$t.scope_title}}","value":"subscribed",
     "info":"{{$t.scope_info}}",
     "options":[{"label":"{{$t.scope_option_0}}","value":"subscribed"},{"label":"{{$t.scope_option_1}}","value":"all"}]},
    {"type":"input","field":"topicPrefix","title":"{{$t.topicPrefix_title}}","$required":false,
     "info":"{{$t.topicPrefix_info}}"},
    {"type":"inputNumber","field":"sampleMs","title":"{{$t.sampleMs_title}}","$required":false,"value":3000,
     "info":"{{$t.sampleMs_info}}"},
    {"type":"inputNumber","field":"maxArrayIndex","title":"{{$t.maxArrayIndex_title}}","$required":false,"value":63,
     "info":"{{$t.maxArrayIndex_info}}"},
    {"type":"inputNumber","field":"maxBytes","title":"{{$t.maxBytes_title}}","$required":false,"value":1048576,
     "info":"{{$t.maxBytes_info}}"}
  ],
  "options": {
    "form":{"inline":false,"hideRequiredAsterisk":false,"labelPosition":"right","size":"default","labelWidth":"125px"},
    "resetBtn":{"show":false,"innerText":"重置"},
    "submitBtn":{"show":false,"innerText":"提交"},
    "language":{
      "zh-cn":{
        "scope_title":"扫描范围",
        "scope_info":"默认只扫描设备配置里已订阅的 topic —— 这些点位扫出来就能采。选「全部 topic」会先用 rosapi/topics 列出，再临时订阅每个 topic 等一条报文；列出来的点位若不在订阅配置里，采集时仍会报地址无效",
        "scope_option_0":"已订阅 topic",
        "scope_option_1":"全部 topic",
        "topicPrefix_title":"topic 前缀过滤",
        "topicPrefix_info":"留空表示不过滤。例如填 /robot/ 只扫描该前缀下的 topic",
        "sampleMs_title":"采样等待(ms)",
        "sampleMs_info":"订阅后等每个 topic 的第一条报文多久，默认 3000。没有发布者的 topic 等满这个时间后按「未列出」跳过。所有 topic 的等待是并行的，总耗时约等于本值",
        "maxArrayIndex_title":"数组最大下标",
        "maxArrayIndex_info":"默认 63。数组按采样里的实际长度展开，最多到该下标（含）；-1 表示不展开数组。注意数组长度可能随运行状态变化，点位个数以重扫结果为准",
        "maxBytes_title":"单条报文上限(字节)",
        "maxBytes_info":"默认 1048576（1 MiB）。超过上限的报文在解码前丢弃，对应 topic 按「未列出」跳过 —— 图像/点云这类大消息不会拖住扫描。0 表示不限"
      },
      "en":{
        "scope_title":"Scan scope",
        "scope_info":"By default only topics already subscribed in the device config are scanned, so every listed point is immediately collectable. Choosing all topics lists topics with rosapi/topics and then temporarily subscribes to each one waiting for a sample. Points from topics not in the subscription config still report a bad address during collection",
        "scope_option_0":"Subscribed topics",
        "scope_option_1":"All topics",
        "topicPrefix_title":"Topic prefix filter",
        "topicPrefix_info":"Leave empty to scan everything. For example /robot/ limits the scan to that prefix",
        "sampleMs_title":"Sample wait (ms)",
        "sampleMs_info":"How long to wait for the first message of each topic after subscribing. Defaults to 3000. A topic without publishers is waited out and skipped as not listed. All topics wait in parallel, so total time is roughly this value",
        "maxArrayIndex_title":"Max array index",
        "maxArrayIndex_info":"Defaults to 63. Arrays expand to the actual sample length, up to this index inclusive. -1 disables array expansion. Array lengths may change while running; rescan to refresh the point set",
        "maxBytes_title":"Per-message byte cap",
        "maxBytes_info":"Defaults to 1048576 (1 MiB). Larger messages are dropped before decoding and their topic is skipped as not listed, so images and point clouds cannot stall the scan. 0 means unlimited"
      }
    }
  }
}`

// PointDiscovery 返回 ROS2.Bridge 的点位扫描能力声明，供 main.go 填进 Meta.Protocols。
func PointDiscovery() *driver.PointDiscoverySpec {
	return &driver.PointDiscoverySpec{
		Title: "枚举 ROS 2 topic 字段",
		Description: "对每个 topic **采样一条报文**，把报文字段展开成可寻址的点位（topic#field.path）—— " +
			"列出的就是设备实际发布的结构。六条局限请先看：" +
			"① 默认只扫描**设备已订阅的 topic**；选「全部 topic」会先用 rosapi/topics 列出再临时订阅，" +
			"期间没有发布的 topic 枚举不出来；" +
			"② 等不到报文（采样等待内）或单条报文超过上限的 topic 会被跳过，计入「未列出」——" +
			"「未列出」不等于「读不到」；" +
			"③ 数组按这条采样里的实际长度展开，最多到「数组最大下标」；关节、障碍物数量运行中" +
			"可能变化，重扫即可拿全；" +
			"④ 数值字段一律建议为 **Double**（rosbridge 的 JSON 不区分整数与浮点），" +
			"整型与时间字段请按需改类型；" +
			"⑤ 瞬态/锁存 topic（如 /robot_description）需在设备配置里用 transient_local QoS 订阅，" +
			"再用「已订阅 topic」范围扫描；" +
			"⑥ 点位能采到的前提是它所属 topic 已在设备配置里订阅 —— 点扫只负责列字段，不改订阅配置。" +
			"本功能不读 /rosapi/message_details（它在多个 ROS 2 版本上会崩溃并连带打死 rosapi 其它服务），" +
			"采样走的正是驱动采集的同一条链路。",
		TitleI18n: map[string]string{
			"en": "Enumerate ROS 2 topic fields",
		},
		DescriptionI18n: map[string]string{
			"en": "Samples **one message per topic** and expands its fields into addressable points (topic#field.path). What is listed is the structure the device actually publishes. Six limits to know first: " +
				"(1) By default only **subscribed topics** are scanned. Choosing all topics lists them with rosapi/topics and subscribes temporarily; a topic without publishers during that window cannot be enumerated. " +
				"(2) Topics that produce no message within the sample wait, or whose message exceeds the byte cap, are skipped and counted under not listed. Not listed does not mean unreadable. " +
				"(3) Arrays expand to the length seen in the sample, up to the maximum array index. Joint counts and obstacle counts may change at runtime; rescan to refresh. " +
				"(4) Numeric fields are suggested as **Double** because rosbridge JSON does not distinguish integers from floats. Change integer and time fields as needed. " +
				"(5) Transient or latched topics such as /robot_description must be subscribed with transient_local QoS in the device config, then scanned with the subscribed topics scope. " +
				"(6) A point is collectable only if its topic is already subscribed in the device config. Point scan lists fields; it does not change the subscription config. " +
				"This feature deliberately avoids /rosapi/message_details, which crashes on several ROS 2 versions and takes down other rosapi services with it. Sampling uses the same path as collection.",
		},
		FormJSON: json.RawMessage(pointScanForm),
		// "Double" 是 TypeMap 的键，只是前端下拉的兜底初值：本 finder 产出的每一行
		// 都自带 CommonDataType（bool/string/数字），只有那一项为空时才会用到它。
		DefaultCommonDataType: driver.TypeDouble,
		MaxBudgetMs:           pointScanBudgetMs,
		MaxPoints:             pointScanMaxPoints,
	}
}

// pointScanOptions 解析后的扫描选项。
type pointScanOptions struct {
	scope    string
	prefix   string
	sample   time.Duration
	maxArray int
	maxBytes int
}

type pointScanOptionsRaw struct {
	Scope         string `json:"scope"`
	TopicPrefix   string `json:"topicPrefix"`
	SampleMs      rawInt `json:"sampleMs"`
	MaxArrayIndex rawInt `json:"maxArrayIndex"`
	MaxBytes      rawInt `json:"maxBytes"`
}

func parsePointScanOptions(options json.RawMessage) (pointScanOptions, error) {
	opt := pointScanOptions{
		scope:    "subscribed",
		sample:   defaultSampleWait,
		maxArray: defaultMaxArrayIndex,
		maxBytes: defaultScanMaxBytes,
	}
	if len(options) == 0 {
		return opt, nil
	}

	var raw pointScanOptionsRaw
	if err := json.Unmarshal(options, &raw); err != nil {
		return opt, fmt.Errorf("解析扫描选项失败: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(raw.Scope)) {
	case "":
		// 默认只扫已订阅 topic。
	case "subscribed", "all":
		opt.scope = strings.ToLower(strings.TrimSpace(raw.Scope))
	default:
		return opt, fmt.Errorf("扫描选项 scope 只能是 subscribed 或 all，当前为 %q", raw.Scope)
	}
	opt.prefix = strings.TrimSpace(raw.TopicPrefix)
	if raw.SampleMs.set {
		if raw.SampleMs.val <= 0 {
			return opt, fmt.Errorf("采样等待必须大于 0（毫秒），当前为 %d", raw.SampleMs.val)
		}
		opt.sample = time.Duration(raw.SampleMs.val) * time.Millisecond
	}
	if raw.MaxArrayIndex.set {
		if raw.MaxArrayIndex.val < -1 {
			return opt, fmt.Errorf("数组最大下标不能小于 -1，当前为 %d", raw.MaxArrayIndex.val)
		}
		opt.maxArray = raw.MaxArrayIndex.val
	}
	if raw.MaxBytes.set {
		if raw.MaxBytes.val < 0 {
			return opt, fmt.Errorf("单条报文上限不能是负数，当前为 %d", raw.MaxBytes.val)
		}
		opt.maxBytes = raw.MaxBytes.val
	}
	return opt, nil
}

// topicRef 一个待采样的 topic。
type topicRef struct {
	name string
	typ  string
	qos  string
}

// SessionAccess 与 driversdk.SessionAccess 同形，但**刻意本地声明而不 import
// driversdk**：与 opcua 的同一取舍 —— 协议实现只依赖 driver 这一份契约，不被
// 整套插件开发套件绑住，本包因此也能脱离插件进程单独测试。
type SessionAccess interface {
	Do(fn func(drv driver.Driver) error) error
}

// ScanPoints 枚举一台已存在的 ROS 2 设备上有哪些点位。
//
// options 是扫描表单原文，deadline 是网关给的绝对截止时刻。设备配置只能从
// req.Session 里取（网关在复用与临时实例两条路径上都会把 Connect 过该设备
// 配置的驱动实例交进来），因此这里先做一次**极短**的 Do 把 Config 取出来，
// 之后的网络往返全部在会话锁之外进行 —— 正在采集的那台设备不会被扫描卡住。
//
// 返回的 error 与结果**可以同时非 nil**：链路级失败时带着已经扫到的部分一起
// 返回。空结果不是错误。
func ScanPoints(sess SessionAccess, options json.RawMessage, deadline time.Time) (*driver.PointScanResult, error) {
	cfg, err := configFromSession(sess)
	if err != nil {
		return nil, err
	}
	return scanPoints(cfg, options, deadline, pointScanMaxPoints)
}

// configFromSession 从会话里的驱动实例取设备配置。
//
// 只取指针：Connect 之后 cfg 不再被修改，会话锁外读取是安全的。
func configFromSession(sess SessionAccess) (*Config, error) {
	if sess == nil {
		return nil, errors.New("ros2: 没有可用的采集会话，无法扫描")
	}
	var cfg *Config
	err := sess.Do(func(drv driver.Driver) error {
		d, ok := drv.(*Driver)
		if !ok {
			return fmt.Errorf("ros2: 不支持的驱动类型 %T", drv)
		}
		s := d.current()
		if s == nil || s.cfg == nil {
			return errors.New("ros2: 设备未连接，无法扫描")
		}
		cfg = s.cfg
		return nil
	})
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return nil, errors.New("ros2: 设备未连接，无法扫描")
	}
	return cfg, nil
}

// scanPoints 与 ScanPoints 同体，只多一个注入的条数上限。
//
// 拆出这一层是为了让"触顶 ⇒ Truncated"这条分支能被测到：真要用生产上限
// （2000）撞到它，得先造一份几千个字段的假消息，测试会又慢又脆。
func scanPoints(cfg *Config, options json.RawMessage, deadline time.Time,
	maxPoints int) (*driver.PointScanResult, error) {
	opt, err := parsePointScanOptions(options)
	if err != nil {
		return nil, err
	}

	res := &driver.PointScanResult{Points: make([]driver.DiscoveredPoint, 0, 128)}
	started := time.Now()
	finish := func() *driver.PointScanResult {
		res.ElapsedMs = int(time.Since(started).Milliseconds())
		return res
	}

	if deadline.IsZero() {
		deadline = time.Now().Add(pointScanBudgetMs * time.Millisecond)
	}
	if time.Now().After(deadline) {
		res.Incomplete = true
		return finish(), nil
	}

	// 临时连接：rosbridge 允许同一时刻多条 WebSocket，扫描不碰正在采集的会话
	// （与 Ping 的非复用路径同一取舍）。
	wait := pointScanDialTimeout
	if remaining := time.Until(deadline); remaining < wait {
		wait = remaining
	}
	if wait <= 0 {
		res.Incomplete = true
		return finish(), nil
	}
	cli, err := dialClient(cfg.URL, wait)
	if err != nil {
		return finish(), fmt.Errorf("ros2: 连接 rosbridge 失败: %w", err)
	}
	defer cli.close()

	refs, err := scanTopicRefs(cli, cfg, opt, deadline, res)
	if err != nil {
		return finish(), err
	}
	refs = filterTopicRefs(refs, opt.prefix)
	if len(refs) == 0 {
		// 范围为空是完全正常的结果（设备没配 topic，或前缀过滤掉了全部）。
		return finish(), nil
	}

	samples, timedOut := sampleTopics(cli, refs, opt, deadline)
	if timedOut {
		res.Incomplete = true
	}

	sc := &pointScanner{res: res, maxPoints: maxPoints, maxArray: opt.maxArray}
	for _, ref := range refs {
		if res.Truncated {
			break
		}
		if time.Now().After(deadline) {
			res.Incomplete = true
			break
		}
		msg, ok := samples[ref.name]
		if !ok {
			// 采样窗口内没有报文（或报文超限被丢弃）：列不出字段，但**不是错误**。
			// 计入一个「未列出」单位，让用户从统计里看出发生过这件事。
			res.Scanned++
			res.Unreadable++
			continue
		}
		if !sc.walk(ref.name, "", msg, 0) {
			break
		}
	}
	return finish(), nil
}

// scanTopicRefs 决定本次扫描的 topic 列表。
//
// subscribed 范围直接取设备配置（带类型与 QoS，与采集时的订阅参数完全一致）；
// all 范围调 rosapi/topics —— 这里只需要 topic 名，类型缺失也能订阅（rosbridge
// 会自行推断），因此不依赖 message_details。
func scanTopicRefs(cli *client, cfg *Config, opt pointScanOptions,
	deadline time.Time, res *driver.PointScanResult) ([]topicRef, error) {
	if opt.scope == "subscribed" {
		refs := make([]topicRef, 0, len(cfg.Topics))
		for _, t := range cfg.Topics {
			refs = append(refs, topicRef{name: t.Topic, typ: t.Type, qos: t.QoS})
		}
		return refs, nil
	}

	values, err := callScanService(cli, deadline, "/rosapi/topics", map[string]any{})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			res.Incomplete = true
			return nil, nil
		}
		return nil, fmt.Errorf("ros2: 无法列出 topic（rosapi/topics）: %w", err)
	}
	topics, types := topicsAndTypes(values)
	refs := make([]topicRef, 0, len(topics))
	for i, name := range topics {
		if i < len(types) {
			refs = append(refs, topicRef{name: name, typ: normalizeMessageType(types[i]), qos: defaultQoS})
		} else {
			refs = append(refs, topicRef{name: name, qos: defaultQoS})
		}
	}
	return refs, nil
}

// filterTopicRefs 过滤非法/不匹配的 topic，去重并按名字排序（结果稳定）。
func filterTopicRefs(refs []topicRef, prefix string) []topicRef {
	out := make([]topicRef, 0, len(refs))
	seen := make(map[string]bool, len(refs))
	for _, ref := range refs {
		name := strings.TrimSpace(ref.name)
		if name == "" || !strings.HasPrefix(name, "/") || strings.ContainsAny(name, " \t\r\n#") {
			continue
		}
		if prefix != "" && !strings.HasPrefix(name, prefix) {
			continue
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		ref.name = name
		out = append(out, ref)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// sampleTopics 订阅全部 topic，等每个 topic 的第一条报文。
//
// 所有 topic **并行等待**：总耗时约等于采样窗口，而不是窗口 × topic 数。
// 返回的 map 是已收到的样本；timedOut 表示截止时刻先到（此时带上已收到的
// 样本正常返回，由调用方把 Incomplete 置位）。
func sampleTopics(cli *client, refs []topicRef, opt pointScanOptions,
	deadline time.Time) (map[string]any, bool) {
	var mu sync.Mutex
	samples := make(map[string]any, len(refs))
	pending := len(refs)
	done := make(chan struct{})

	settle := func() {
		// 调用方持有 mu。
		pending--
		if pending == 0 {
			close(done)
		}
	}

	for _, ref := range refs {
		name := ref.name
		err := cli.subscribe(name, ref.typ, ref.qos, 1, 0, opt.maxBytes, func(msg any) {
			mu.Lock()
			if _, seen := samples[name]; !seen {
				samples[name] = msg
				settle()
			}
			mu.Unlock()
		})
		if err != nil {
			logDebug("pointscan: 订阅 %s 失败: %v", name, err)
			mu.Lock()
			settle()
			mu.Unlock()
		}
	}

	wait := opt.sample
	if remaining := time.Until(deadline); remaining < wait {
		wait = remaining
	}
	if wait <= 0 {
		mu.Lock()
		out := snapshotSamples(samples)
		left := pending
		mu.Unlock()
		return out, left > 0
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()
	expired := false
	select {
	case <-done:
	case <-timer.C:
		expired = true
	}

	mu.Lock()
	out := snapshotSamples(samples)
	mu.Unlock()
	// 采样窗口等满是正常结束（没发布的 topic 按「未列出」计），不算未扫完；
	// 只有窗口被 deadline 提前截断才是预算不足。
	return out, expired && wait < opt.sample
}

func snapshotSamples(samples map[string]any) map[string]any {
	out := make(map[string]any, len(samples))
	for k, v := range samples {
		out[k] = v
	}
	return out
}

// callScanService 调一次 rosapi，超时同时受 deadline 与单次上限约束。
func callScanService(cli *client, deadline time.Time, service string, args any) (any, error) {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil, context.DeadlineExceeded
	}
	wait := pointScanRequestTimeout
	if remaining < wait {
		wait = remaining
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	return cli.callService(ctx, service, args)
}

// pointScanner 把采样消息的 JSON 树展开成点位。
type pointScanner struct {
	res       *driver.PointScanResult
	maxPoints int
	// maxArray 数组展开到的最大下标（含）；-1 表示不展开数组。
	maxArray int
}

// walk 展开一个 JSON 节点。返回 false 表示已达条数上限，调用方应立即收工。
func (s *pointScanner) walk(topic, path string, v any, depth int) bool {
	if depth > pointScanMaxDepth {
		s.skip(1)
		return true
	}

	switch node := v.(type) {
	case map[string]any:
		if len(node) == 0 {
			s.skip(1)
			return true
		}
		// encoding/json 解出来的是 map，字段顺序已丢失。按名字排序让扫描结果
		// 稳定（同一份报文重扫两次得到同一份清单）。
		keys := make([]string, 0, len(node))
		for k := range node {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			// 地址语法只接受标识符段（address.go 的 validIdentifier）。ROS 字段名
			// 本来就满足，这里防的是自定义消息里的非法名字 —— 写进 device_address
			// 也只会永远报地址无效。
			if !validIdentifier(k) {
				s.skip(1)
				continue
			}
			child := k
			if path != "" {
				child = path + "." + k
			}
			if !s.walk(topic, child, node[k], depth+1) {
				return false
			}
		}
		return true

	case []any:
		if s.maxArray < 0 || len(node) == 0 || path == "" {
			// path 为空表示消息本身就是数组/标量，驱动只支持对象消息，寻址不了。
			s.skip(1)
			return true
		}
		n := len(node)
		if n > s.maxArray+1 {
			n = s.maxArray + 1
		}
		for i := 0; i < n; i++ {
			if !s.walk(topic, path+"["+strconv.Itoa(i)+"]", node[i], depth+1) {
				return false
			}
		}
		return true

	case bool:
		return s.emit(topic, path, driver.TypeBoolean)
	case string:
		return s.emit(topic, path, driver.TypeString)
	case float64, float32, int, int32, int64, uint, uint32, uint64, json.Number:
		// JSON 数字不携带整数/浮点信息；rosbridge 交过来的本来就是 float64。
		// 统一建议 Double，用户可在点位页改成 Long/DWord 等整型。
		return s.emit(topic, path, driver.TypeDouble)

	default:
		// null 以及理论上不会出现的其它类型。
		s.skip(1)
		return true
	}
}

// emit 记录一个叶子点位。返回 false 表示触顶。
func (s *pointScanner) emit(topic, path, common string) bool {
	if path == "" {
		// 顶层就是标量的消息（std_msgs/Float32 之类）驱动读不了：Extract 要求
		// 消息是对象。它不是一个可建的点位。
		s.skip(1)
		return true
	}
	if len(s.res.Points) >= s.maxPoints {
		s.res.Truncated = true
		return false
	}
	name := topic + "#" + path
	// 与 FindPoints 的契约对齐：Name 必须能被本协议自己的地址解析器还原。
	// 展开逻辑理论上只会产出合法串，这里仍做一次往返校验，避免把一个永远
	// 采不到值的地址写进 device_address。
	if _, err := ParseAddress(name); err != nil {
		s.skip(1)
		return true
	}
	s.res.Scanned++
	s.res.Readable++
	s.res.Points = append(s.res.Points, driver.DiscoveredPoint{
		Name:           name,
		Label:          path,
		CommonDataType: common,
	})
	return true
}

// skip 记一笔"看得到但列不出"：保持 Readable + Unreadable == Scanned 不变式。
func (s *pointScanner) skip(n int) {
	s.res.Scanned += n
	s.res.Unreadable += n
}
