// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package iec104

// ==================== 局域网设备扫描（探针） ====================
//
// 本文件实现 IEC104 的「单目标探测」：给我一个 IP:端口，判断上面是否跑着
// IEC104 站端，并尽量识别它的公共地址 CA。
//
// **判据是「完成 STARTDT 数据传送握手」**，不是「2404 端口开着」。IEC104 建链
// 的第一步是主站发 STARTDT act、站端回 STARTDT con（U 帧，0x68 0x04 0x0B ...）；
// 端口开着却不回这一帧的主机不上报 —— 避免把碰巧监听 2404 的其它服务报成站端。
// 这条判据与 S7「完成 S7 会话协商」、Modbus「收到自洽的 MBAP 应答」是同一层意思。
//
// **CA 只能从站端上送的数据帧里被动识别**：IEC104 没有「你是谁」查询，协议本身
// 也不携带厂商与型号。不少站端在 STARTDT 之后会主动上送初始化结束
// （M_EI_NA_1，TypeID=70）或周期/自发数据，它们的 ASDU 头里带着 CA；收到就写进
// 设备配置，收不到就如实标注「未识别」，按默认 CA=1 连接、由现场核对。
//
// **探测不发总召唤、不发任何 I 帧**：一次网段扫描会敲上百个主机，对每个应答者
// 都触发一次总召唤既慢又会在站端日志里留下一串无意义记录。握手 + 被动接收已经
// 足以回答「是不是 IEC104 站端」。
//
// 与点位扫描（pointscan.go）的分工：那里扫的是一台**已存在设备**有哪些点位，
// 这里扫的是**网段里有哪些设备**。

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// IEC104 扫描默认值。
const (
	// defaultScanDialTimeoutMs 单目标 TCP 拨号超时。
	// 目标不可达时靠它止损；网关已经按 Transport=TCP 做过一轮短超时预筛，
	// 绝大多数不可达地址在进入插件之前就被筛掉了。
	defaultScanDialTimeoutMs = 1500

	// defaultScanStartTimeoutMs 等待 STARTDT con 的超时。
	// 端口上有服务却不是 IEC104 时靠它止损。
	defaultScanStartTimeoutMs = 1500

	// defaultScanListenMs STARTDT 握手成功后，额外等待站端上送数据帧以识别 CA
	// 的时长。站端的 M_EI_NA_1 通常在握手后立刻到达；300ms 足够覆盖局域网往返，
	// 又不会让一台设备的探测时间明显变长。
	defaultScanListenMs = 300

	// defaultScanBudget 未指定预算时的兜底值，与 Discovery().MaxBudgetMs 一致。
	defaultScanBudget = 5 * time.Second
)

// scanForm IEC104 的扫描选项表单（form-create schema，风格与 main.go 的协议
// 配置表单、pointscan.go 的扫描表单一致）。
//
// 三个超时都只是「止损旋钮」：协议本身没有站号/机架这类必须先猜对的连接参数。
// 表单必须把「CA 可能识别不出来」说清楚，否则用户会把「CA 未识别」当成故障。
const scanForm = `{
  "rule": [
    {"type":"inputNumber","field":"dialTimeoutMs","title":"{{$t.dialTimeoutMs_title}}","$required":false,"value":1500,
     "info":"{{$t.dialTimeoutMs_info}}"},
    {"type":"inputNumber","field":"startTimeoutMs","title":"{{$t.startTimeoutMs_title}}","$required":false,"value":1500,
     "info":"{{$t.startTimeoutMs_info}}"},
    {"type":"inputNumber","field":"listenMs","title":"{{$t.listenMs_title}}","$required":false,"value":300,
     "info":"{{$t.listenMs_info}}"}
  ],
  "options": {
    "form":{"inline":false,"hideRequiredAsterisk":false,"labelPosition":"right","size":"default","labelWidth":"125px"},
    "resetBtn":{"show":false,"innerText":"重置"},
    "submitBtn":{"show":false,"innerText":"提交"},
    "language":{"zh-cn":{"dialTimeoutMs_title":"拨号超时(ms)","dialTimeoutMs_info":"默认 1500。目标不可达时靠它止损；扫一个网段的总耗时主要由它决定，调小可显著加快扫描，代价是慢设备可能被漏掉","startTimeoutMs_title":"握手超时(ms)","startTimeoutMs_info":"默认 1500。发出 STARTDT 后等待站端确认（STARTDT con）的上限。端口开着却不是 IEC104 的主机靠它止损","listenMs_title":"识别 CA 等待(ms)","listenMs_info":"默认 300。握手成功后额外等待站端主动上送数据帧的时长，从中识别公共地址 CA。填 0 表示不等：扫描更快，但 CA 一律标注为未识别（建出的设备按默认 CA=1 连接）"},"en":{"dialTimeoutMs_title":"Dial timeout (ms)","dialTimeoutMs_info":"Defaults to 1500. It bounds the wait for unreachable targets and largely determines how long a subnet scan takes. Lowering it speeds up the scan at the cost of missing slow devices","startTimeoutMs_title":"Handshake timeout (ms)","startTimeoutMs_info":"Defaults to 1500. Upper bound for waiting for STARTDT confirmation from the station after sending STARTDT act. It bounds hosts that listen on the port but are not IEC104","listenMs_title":"CA detection wait (ms)","listenMs_info":"Defaults to 300. Extra time after the handshake to wait for a frame the station sends on its own, from which the common address (CA) is identified. Set 0 to skip the wait: the scan is faster but CA is always reported as unidentified and the created device connects with the default CA of 1"}}
  }
}`

// Discovery 返回 IEC104 的扫描能力声明，供 main.go 填进 Meta.Protocols。
func Discovery() *driver.DiscoverySpec {
	return &driver.DiscoverySpec{
		Title: "IEC104 站端扫描",
		Description: "逐主机连接 2404 端口，完成 STARTDT 数据传送握手才认定是 IEC104 站端；" +
			"随后短暂接收站端主动上送的帧，尽量识别公共地址 CA 与 CA 字节数并写入设备配置。" +
			"IEC104 不携带厂商与型号，识别不出来的 CA 会如实标注，建出的设备按默认 CA=1 连接，" +
			"需要现场核对。扫描只做握手，不发总召唤、不下发任何命令",
		TitleI18n: map[string]string{
			"en": "IEC104 station scan",
		},
		DescriptionI18n: map[string]string{
			"en": "Connects to port 2404 on each host. A completed STARTDT data-transfer handshake identifies an IEC104 station. The probe then briefly listens for frames the station sends on its own to identify the common address (CA) and CA size and write them into the device configuration. IEC104 carries no vendor or model identifiers, and a CA that cannot be identified is reported as such; the created device connects with the default CA of 1 and needs to be checked on site. The scan only performs the handshake; it sends no general interrogation and no commands",
		},
		FormJSON:    json.RawMessage(scanForm),
		DefaultPort: defaultPort,
		TargetMode:  driver.TargetModeUnicast,
		// 探测第一步就是 TCP 拨号，网关可先做短超时的 TCP 预筛。
		Transport: driver.ProbeTransportTCP,
		// 5s：默认路径最长约「拨号 1.5s + 握手 1.5s + 识别 CA 0.3s」。
		// 网关侧的 probe RPC 超时 = 本值 + 固定余量（pluginhost 的 probeRPCGrace）。
		MaxBudgetMs: 5000,
	}
}

// scanOptions 解析后的扫描选项。
type scanOptions struct {
	dialTimeout  time.Duration
	startTimeout time.Duration
	// listen 为 0 表示不等站端上送帧（显式配 0 或表单被关掉时）。
	listen time.Duration
}

// scanOptionsRaw 扫描选项的原始形态。键名与 scanForm 的 field 一一对应。
//
// rawInt 与 config.go 的同名类型一致：form-create 的 inputNumber 给 JSON 数字，
// 个别控件给字符串；声明成 int 时一份带字符串的选项会让整次扫描解析失败。
type scanOptionsRaw struct {
	DialTimeoutMs  rawInt `json:"dialTimeoutMs"`
	StartTimeoutMs rawInt `json:"startTimeoutMs"`
	ListenMs       rawInt `json:"listenMs"`
}

// parseScanOptions 解析扫描选项。options 为空（长度 0）时全部走默认值。
//
// 非法值（非数字）由 rawInt 当作「没配」回退默认 —— 与 s7/modbus 的取舍一致：
// 这里配错的表现只是「扫得慢/识别不到 CA」，不值得让整次扫描报错。
// 坏 JSON 仍然报错：那说明选项在传输途中被改坏了。
func parseScanOptions(options json.RawMessage) (scanOptions, error) {
	opt := scanOptions{
		dialTimeout:  defaultScanDialTimeoutMs * time.Millisecond,
		startTimeout: defaultScanStartTimeoutMs * time.Millisecond,
		listen:       defaultScanListenMs * time.Millisecond,
	}
	if len(options) == 0 {
		return opt, nil
	}

	var raw scanOptionsRaw
	if err := json.Unmarshal(options, &raw); err != nil {
		return opt, fmt.Errorf("解析扫描选项失败: %w", err)
	}

	if raw.DialTimeoutMs.set && raw.DialTimeoutMs.val > 0 {
		opt.dialTimeout = time.Duration(raw.DialTimeoutMs.val) * time.Millisecond
	}
	if raw.StartTimeoutMs.set && raw.StartTimeoutMs.val > 0 {
		opt.startTimeout = time.Duration(raw.StartTimeoutMs.val) * time.Millisecond
	}
	// listenMs 显式配 0 有意义（关掉 CA 识别等待），所以判 >= 0 而不是 > 0。
	if raw.ListenMs.set && raw.ListenMs.val >= 0 {
		opt.listen = time.Duration(raw.ListenMs.val) * time.Millisecond
	}
	return opt, nil
}

// probeObservation 探测过程中从站端数据帧里识别出的信息。
type probeObservation struct {
	ca     uint16
	caSize int
	hasCA  bool
}

// learn 尝试从一条 I 帧的 ASDU 里识别 CA 与 CA 字节数。
//
// ASDU 头里 CA 的位置取决于 CA 字节数，而解析长度必须自洽：2 字节 CA 的 ASDU
// 比 1 字节版本长 1 字节，对同一段原始字节只会有一种解析方式的对象长度与计数
// 相符。先试标准 2 字节，再试兼容的 1 字节。
//
// 只认能完整解析的监测/初始化类 ASDU；命令帧、保护事件等不在解码表里的类型
// 两条路都会失败，忽略即可 —— 它们同样证明对端是 IEC104，只是带不出 CA。
func (o *probeObservation) learn(raw []byte) {
	if len(raw) == 0 {
		return
	}
	for _, size := range []int{2, 1} {
		as, err := parseASDU(raw, size)
		if err != nil {
			continue
		}
		if as.header.CA == 0 {
			// CA=0 不是合法的公共地址（ParseConfig 同样拒绝），不能写进设备配置。
			return
		}
		o.ca = as.header.CA
		o.caSize = size
		o.hasCA = true
		return
	}
}

// ProbeTCP 探测单个 IEC104 目标。
//
// 返回 (nil, nil) 表示"这个目标上没有 IEC104 站端" —— **"没扫到"不是错误**：
// 端口不通、跑着别的服务、握手没回应，都是扫描的正常结果。把这类情况报成
// error 会让一次 /24 扫描产生两百多条错误噪声。
//
// error 只用于**选项本身解析不出来**。
//
// 一定在 budget 内返回：拨号、握手与 CA 识别等待都夹在剩余预算内，
// 预算耗尽按"没找到"正常返回 —— 超预算会撞网关侧 probe RPC 超时并累积插件
// 卡死计数，连续几次会把整个插件进程连同它下面所有协议、所有设备一起重启。
func ProbeTCP(target driver.ScanTarget, options json.RawMessage, budget time.Duration) ([]driver.DiscoveredDevice, error) {
	opt, err := parseScanOptions(options)
	if err != nil {
		return nil, err
	}
	if budget <= 0 {
		budget = defaultScanBudget
	}
	deadline := time.Now().Add(budget)
	started := time.Now()

	host := strings.TrimSpace(target.Host)
	if host == "" {
		return nil, nil
	}
	port := target.Port
	if port <= 0 {
		port = defaultPort
	}

	// 拨号超时夹到剩余预算内。
	dialTimeout := opt.dialTimeout
	if remaining := time.Until(deadline); remaining < dialTimeout {
		dialTimeout = remaining
	}
	if dialTimeout <= 0 {
		return nil, nil // 预算已耗尽，直接当作没扫到
	}
	conn, err := (&net.Dialer{Timeout: dialTimeout}).Dial("tcp",
		net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		// 连不上 = 这里没有设备。网关侧已按 Transport=TCP 预筛过一次，
		// 这条分支通常只剩"探测时刚好断开"的情形。
		return nil, nil
	}
	defer func() { _ = conn.Close() }()
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true) // 握手帧只有 6 字节，攒包只会增加往返延迟
	}

	br := bufio.NewReaderSize(conn, 512)

	// 写 STARTDT act。写超时同样夹在握手超时与总预算之内。
	writeDeadline := time.Now().Add(clampWait(opt.startTimeout, deadline))
	if !time.Now().Before(writeDeadline) {
		return nil, nil
	}
	_ = conn.SetWriteDeadline(writeDeadline)
	if _, err := conn.Write(encodeUFrame(uStartDTAct)); err != nil {
		return nil, nil
	}

	// 等 STARTDT con。等待期间到达的 I 帧也用来识别 CA（部分站端先上送
	// M_EI_NA_1 再确认 STARTDT）。读超时/EOF/非 IEC104 字节一律按"不是站端"。
	var obs probeObservation
	startEnd := time.Now().Add(clampWait(opt.startTimeout, deadline))
	confirmed := false
	for time.Now().Before(startEnd) {
		_ = conn.SetReadDeadline(startEnd)
		a, err := readAPDU(br)
		if err != nil {
			return nil, nil
		}
		switch {
		case a.isU():
			if a.uFunc() == uStartDTCon {
				confirmed = true
			}
		case a.isI():
			obs.learn(a.asdu)
		}
		if confirmed {
			break
		}
	}
	if !confirmed {
		// 端口开着但没完成 STARTDT 握手：不是 IEC104 站端（或站端拒绝数据传送）。
		return nil, nil
	}

	// 握手成功后短暂接收站端主动上送的帧，识别 CA。已识别到时不必再等。
	if opt.listen > 0 && !obs.hasCA {
		listenEnd := time.Now().Add(clampWait(opt.listen, deadline))
		for time.Now().Before(listenEnd) {
			_ = conn.SetReadDeadline(listenEnd)
			a, err := readAPDU(br)
			if err != nil {
				break // 超时或对端关闭：带上已识别的信息正常返回
			}
			if a.isI() {
				obs.learn(a.asdu)
				if obs.hasCA {
					break
				}
			}
		}
	}

	return []driver.DiscoveredDevice{buildScanDevice(host, port, obs, started)}, nil
}

// clampWait 把一个等待时长夹到截止时刻以内。
func clampWait(wait time.Duration, deadline time.Time) time.Duration {
	if remaining := time.Until(deadline); remaining < wait {
		return remaining
	}
	return wait
}

// buildScanDevice 把一次成功的握手组装成 DiscoveredDevice。
func buildScanDevice(host string, port int, obs probeObservation, started time.Time) driver.DiscoveredDevice {
	dev := driver.DiscoveredDevice{
		Host: host,
		Port: port,
		Name: "IEC104 站端",
		// ProtocolJSON 的键名必须与 configRaw（config.go）逐一对应。识别到 CA
		// 时一并写入 CA 与字节数；没识别到就**不写**，让 ParseConfig 走默认的
		// CA=1/2 字节 —— 写一个猜出来的值会让表单看起来像"扫描到的"，掩盖
		// 需要现场核对这件事。
		ProtocolJSON: fmt.Sprintf(`{"host":%q,"port":%d}`, host, port),
		Extra: []driver.Attribute{
			{Name: "识别方式", Value: "完成 STARTDT 数据传送握手"},
		},
		ElapsedMs: int(time.Since(started).Milliseconds()),
	}

	if obs.hasCA {
		dev.Name = fmt.Sprintf("IEC104 站端（CA=%d）", obs.ca)
		dev.ProtocolJSON = fmt.Sprintf(
			`{"host":%q,"port":%d,"commonAddress":%d,"commonAddressSize":%d}`,
			host, port, obs.ca, obs.caSize)
		dev.Extra = append(dev.Extra,
			driver.Attribute{Name: "公共地址 CA", Value: fmt.Sprintf("%d（从站端上送帧识别）", obs.ca)},
			driver.Attribute{Name: "CA 字节数", Value: strconv.Itoa(obs.caSize)},
		)
	} else {
		dev.Extra = append(dev.Extra, driver.Attribute{
			Name: "公共地址 CA",
			Value: "未识别——站端握手后未上送数据帧，请按站端配置填写" +
				"（设备已按默认 CA=1、2 字节建立，需现场核对）",
		})
	}

	return dev
}
