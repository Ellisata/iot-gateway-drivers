// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package iec104

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// probe 用给定选项与预算跑一次 ProbeTCP。
func probe(t *testing.T, host string, port int, opts string, budget time.Duration) ([]driver.DiscoveredDevice, error) {
	t.Helper()
	var raw json.RawMessage
	if opts != "" {
		raw = json.RawMessage(opts)
	}
	return ProbeTCP(driver.ScanTarget{Host: host, Port: port}, raw, budget)
}

// TestProbeFindsStation 完成 STARTDT 握手的服务被识别为 IEC104 站端，
// 且探测只建一条连接、不发任何总召唤。
func TestProbeFindsStation(t *testing.T) {
	s := newFakeStation(t)
	devs, err := probe(t, "127.0.0.1", s.port(), `{"listenMs":0}`, 3*time.Second)
	if err != nil {
		t.Fatalf("ProbeTCP: %v", err)
	}
	if len(devs) != 1 {
		t.Fatalf("发现 %d 台设备，期望 1：%+v", len(devs), devs)
	}
	d := devs[0]
	if d.Host != "127.0.0.1" || d.Port != s.port() {
		t.Errorf("设备地址 = %s:%d，期望 127.0.0.1:%d", d.Host, d.Port, s.port())
	}
	if d.Name != "IEC104 站端" {
		t.Errorf("展示名 = %q，期望未识别 CA 时的默认名", d.Name)
	}
	var cfg struct {
		Host          string `json:"host"`
		Port          int    `json:"port"`
		CommonAddress *int   `json:"commonAddress"`
	}
	if err := json.Unmarshal([]byte(d.ProtocolJSON), &cfg); err != nil {
		t.Fatalf("ProtocolJSON 不是合法 JSON: %v（%s）", err, d.ProtocolJSON)
	}
	if cfg.Host != "127.0.0.1" || cfg.Port != s.port() {
		t.Errorf("ProtocolJSON 地址 = %s:%d", cfg.Host, cfg.Port)
	}
	if cfg.CommonAddress != nil {
		t.Errorf("未识别 CA 时不应写入 commonAddress，实际 %d（%s）", *cfg.CommonAddress, d.ProtocolJSON)
	}

	conns, _, giReqs := s.counts()
	if conns != 1 {
		t.Errorf("假站看到 %d 条 TCP 连接，期望 1", conns)
	}
	if giReqs != 0 {
		t.Errorf("探测不应发总召唤，假站收到 %d 次", giReqs)
	}
}

// TestProbeLearnsCommonAddress 站端在握手后主动上送的 M_EI_NA_1 携带着 CA，
// 探测应识别出 CA 与 CA 字节数并写入设备配置。
func TestProbeLearnsCommonAddress(t *testing.T) {
	cases := []struct {
		ca     uint16
		caSize int
	}{
		{7, 2},   // 标准 2 字节
		{200, 1}, // 兼容 1 字节
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("ca=%d/size=%d", c.ca, c.caSize), func(t *testing.T) {
			port := startCAStation(t, c.ca, c.caSize)
			devs, err := probe(t, "127.0.0.1", port, "", 3*time.Second)
			if err != nil {
				t.Fatalf("ProbeTCP: %v", err)
			}
			if len(devs) != 1 {
				t.Fatalf("发现 %d 台设备，期望 1", len(devs))
			}
			d := devs[0]
			if want := fmt.Sprintf("CA=%d", c.ca); !strings.Contains(d.Name, want) {
				t.Errorf("展示名 = %q，期望包含 %q", d.Name, want)
			}

			var cfg struct {
				CommonAddress     int `json:"commonAddress"`
				CommonAddressSize int `json:"commonAddressSize"`
			}
			if err := json.Unmarshal([]byte(d.ProtocolJSON), &cfg); err != nil {
				t.Fatalf("ProtocolJSON 不是合法 JSON: %v（%s）", err, d.ProtocolJSON)
			}
			if cfg.CommonAddress != int(c.ca) || cfg.CommonAddressSize != c.caSize {
				t.Errorf("ProtocolJSON CA = %d/%d 字节，期望 %d/%d 字节（%s）",
					cfg.CommonAddress, cfg.CommonAddressSize, c.ca, c.caSize, d.ProtocolJSON)
			}
		})
	}
}

// TestProbeRejectsNonIEC104 端口开着但不是 IEC104：静默不应答、或回了一串
// 非 IEC104 字节，都按"没扫到"返回 (nil, nil)，不是 error。
func TestProbeRejectsNonIEC104(t *testing.T) {
	t.Run("silent", func(t *testing.T) {
		port := startSilentServer(t)
		started := time.Now()
		devs, err := probe(t, "127.0.0.1", port, `{"startTimeoutMs":200,"listenMs":0}`, 2*time.Second)
		if err != nil {
			t.Fatalf("静默服务不应产生 error: %v", err)
		}
		if len(devs) != 0 {
			t.Fatalf("静默服务不应被识别为站端：%+v", devs)
		}
		if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
			t.Errorf("握手超时应及时止损，实际耗时 %s", elapsed)
		}
	})

	t.Run("http", func(t *testing.T) {
		port := startBannerServer(t, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n")
		devs, err := probe(t, "127.0.0.1", port, `{"startTimeoutMs":2000,"listenMs":0}`, 3*time.Second)
		if err != nil {
			t.Fatalf("非 IEC104 应答不应产生 error: %v", err)
		}
		if len(devs) != 0 {
			t.Fatalf("非 IEC104 应答不应被识别为站端：%+v", devs)
		}
	})
}

// TestProbeUnreachableReturnsNil 目标不可达时返回 (nil, nil)。
func TestProbeUnreachableReturnsNil(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close() // 端口随即空闲，连接会被拒绝

	devs, err := probe(t, "127.0.0.1", port, "", 2*time.Second)
	if err != nil {
		t.Fatalf("不可达目标不应产生 error: %v", err)
	}
	if len(devs) != 0 {
		t.Fatalf("不可达目标不应发现设备：%+v", devs)
	}
}

// TestProbeBadOptions 选项不是合法 JSON 时报错而不是静默继续。
func TestProbeBadOptions(t *testing.T) {
	s := newFakeStation(t)
	if _, err := probe(t, "127.0.0.1", s.port(), `{bad`, time.Second); err == nil {
		t.Fatal("坏 JSON 选项应返回 error")
	}
}

// TestProbeBudgetClamped 选项里的握手超时大于预算时，必须在预算附近返回，
// 不能把网关侧的 probe RPC 拖到超时。
func TestProbeBudgetClamped(t *testing.T) {
	port := startSilentServer(t)
	started := time.Now()
	devs, err := probe(t, "127.0.0.1", port, `{"startTimeoutMs":5000,"listenMs":0}`, 250*time.Millisecond)
	if err != nil {
		t.Fatalf("ProbeTCP: %v", err)
	}
	if len(devs) != 0 {
		t.Fatalf("静默服务不应被识别：%+v", devs)
	}
	if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
		t.Errorf("预算 250ms，实际耗时 %s —— 握手等待没有被预算钳住", elapsed)
	}
}

// TestProbeEmptyHost 空主机名按"没扫到"处理。
func TestProbeEmptyHost(t *testing.T) {
	devs, err := probe(t, "  ", 2404, "", time.Second)
	if err != nil {
		t.Fatalf("ProbeTCP: %v", err)
	}
	if len(devs) != 0 {
		t.Fatalf("空主机不应发现设备：%+v", devs)
	}
}

// startCAStation 起一个极简站端：应答 STARTDT con 后立即上送一条
// M_EI_NA_1（初始化结束），携带指定的 CA 与 CA 字节数。
func startCAStation(t *testing.T, ca uint16, caSize int) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				for {
					a, err := readAPDU(br)
					if err != nil {
						return
					}
					if !a.isU() || a.uFunc() != uStartDTAct {
						continue
					}
					_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
					if _, err := conn.Write(encodeUFrame(uStartDTCon)); err != nil {
						return
					}
					asdu := mkASDU(typeMEI, false, 1, cotInit, 0, ca, caSize, append(ioa3(0), 0))
					frame, err := encodeIFrame(0, 0, asdu)
					if err != nil {
						return
					}
					_, _ = conn.Write(frame)
				}
			}(conn)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// startSilentServer 起一个接受连接但永远不回应的服务。
func startSilentServer(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(io.Discard, conn)
			}(conn)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// startBannerServer 起一个接受连接后立刻发一段固定字节的服务。
func startBannerServer(t *testing.T, banner string) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
				_, _ = conn.Write([]byte(banner))
				_, _ = io.Copy(io.Discard, conn)
			}(conn)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}
