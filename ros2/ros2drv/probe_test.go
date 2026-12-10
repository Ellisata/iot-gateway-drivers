// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"encoding/json"
	"net"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// target 组装一个单播扫描目标。
func target(host string, port int) driver.ScanTarget {
	return driver.ScanTarget{Host: host, Port: port}
}

// hostPortOf 从 fake bridge 的 ws:// 地址里取 host/port，供 ScanTarget 使用。
func hostPortOf(t *testing.T, wsURL string) (string, int) {
	t.Helper()
	u, err := url.Parse(wsURL)
	if err != nil {
		t.Fatalf("解析 fake bridge 地址失败: %v", err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("拆分 host/port 失败: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("端口不是数字: %v", err)
	}
	return host, port
}

// TestProbeHitsRosbridge 探测命中时返回一台设备，且 ProtocolJSON 能直接解析。
func TestProbeHitsRosbridge(t *testing.T) {
	fb, wsURL := newFakeBridge(t)
	_ = fb
	host, port := hostPortOf(t, wsURL)

	devs, err := Probe(target(host, port), nil, 5*time.Second)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if len(devs) != 1 {
		t.Fatalf("命中设备数 = %d, want 1", len(devs))
	}
	dev := devs[0]
	if dev.Host != host || dev.Port != port {
		t.Errorf("设备地址 = %s:%d, want %s:%d", dev.Host, dev.Port, host, port)
	}

	var proto struct {
		URL    string `json:"url"`
		Topics string `json:"topics"`
	}
	if err := json.Unmarshal([]byte(dev.ProtocolJSON), &proto); err != nil {
		t.Fatalf("ProtocolJSON 不是合法 JSON: %v\n%s", err, dev.ProtocolJSON)
	}
	if proto.URL != wsURL {
		t.Errorf("url = %q, want %q", proto.URL, wsURL)
	}
	if proto.Topics != "/joint_states|sensor_msgs/msg/JointState" {
		t.Errorf("topics 预填 = %q", proto.Topics)
	}

	// 最关键的一条不变式：扫描结果的连接配置必须能被驱动自己的解析器接受，
	// 否则"一键建设备"保存后加载失败。
	cfg, err := ParseConfig(dev.ProtocolJSON)
	if err != nil {
		t.Fatalf("扫描结果的 ProtocolJSON 无法被 ParseConfig 接受: %v", err)
	}
	if len(cfg.Topics) != 1 || cfg.Topics[0].Topic != "/joint_states" {
		t.Errorf("解析后的 topics = %+v", cfg.Topics)
	}
}

// TestProbeNoRosapi 建连成功但 rosapi 不应答时不算命中。
func TestProbeNoRosapi(t *testing.T) {
	fb, wsURL := newFakeBridge(t)
	fb.failService("/rosapi/topics")
	host, port := hostPortOf(t, wsURL)

	devs, err := Probe(target(host, port), nil, 3*time.Second)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if len(devs) != 0 {
		t.Fatalf("无 rosapi 应答却返回了 %d 台设备", len(devs))
	}
}

// TestProbeUnreachable 端口不通返回 (nil, nil)，不是错误。
func TestProbeUnreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().(*net.TCPAddr)
	_ = ln.Close() // 关掉后端口上没有监听者；探测应很快失败。

	devs, err := Probe(target("127.0.0.1", addr.Port), []byte(`{"timeoutMs":300}`), 2*time.Second)
	if err != nil {
		t.Fatalf("Probe 返回错误（没扫到不是错误）: %v", err)
	}
	if len(devs) != 0 {
		t.Fatalf("不可达目标返回了 %d 台设备", len(devs))
	}
}

// TestProbeBroadcastSkipped 广播目标直接跳过（本协议只声明 unicast）。
func TestProbeBroadcastSkipped(t *testing.T) {
	_, wsURL := newFakeBridge(t)
	host, port := hostPortOf(t, wsURL)

	tg := target(host, port)
	tg.Broadcast = true
	devs, err := Probe(tg, nil, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(devs) != 0 {
		t.Fatalf("广播目标返回了 %d 台设备", len(devs))
	}
}

// TestProbeInvalidScheme 选项错误必须报出来（用户输入问题，不是"没扫到"）。
func TestProbeInvalidScheme(t *testing.T) {
	if _, err := Probe(target("127.0.0.1", 9090), []byte(`{"scheme":"ftp"}`), time.Second); err == nil {
		t.Fatal("非法 scheme 应返回 error")
	}
}

// TestProbeUsesPath 扫描选项里的路径要带进 url 与 ProtocolJSON。
func TestProbeUsesPath(t *testing.T) {
	_, wsURL := newFakeBridge(t)
	host, port := hostPortOf(t, wsURL)

	devs, err := Probe(target(host, port), []byte(`{"path":"/rosbridge"}`), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(devs) != 1 {
		t.Fatalf("命中设备数 = %d, want 1", len(devs))
	}
	var proto struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(devs[0].ProtocolJSON), &proto); err != nil {
		t.Fatalf("ProtocolJSON: %v", err)
	}
	if proto.URL != wsURL+"/rosbridge" {
		t.Errorf("url = %q, want %q", proto.URL, wsURL+"/rosbridge")
	}
}

// TestTopicLines 过滤非法名、补齐类型、去重。
func TestTopicLines(t *testing.T) {
	lines := topicLines(
		[]string{"/a", "b", "/c", "/a", "", "/d"},
		[]string{"pkg/msg/A", "pkg/msg/B", "", "pkg/msg/A2", "pkg/msg/E", "pkg/msg/D"},
	)
	want := []string{"/a|pkg/msg/A", "/c", "/d|pkg/msg/D"}
	if len(lines) != len(want) {
		t.Fatalf("lines = %v, want %v", lines, want)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Errorf("lines[%d] = %q, want %q", i, lines[i], want[i])
		}
	}
}
