// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package iec104

import (
	"strings"
	"testing"
	"time"
)

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Port != 2404 {
		t.Errorf("默认端口 = %d, want 2404", cfg.Port)
	}
	if cfg.CommonAddress != 1 || cfg.CommonAddressSize != 2 {
		t.Errorf("默认 CA = %d/%d, want 1/2", cfg.CommonAddress, cfg.CommonAddressSize)
	}
	if cfg.Timeout != 5*time.Second {
		t.Errorf("默认超时 = %s", cfg.Timeout)
	}
	if cfg.GIInterval != 300*time.Second {
		t.Errorf("默认总召唤周期 = %s", cfg.GIInterval)
	}
	if cfg.FloatByteOrder != floatOrderLittleEndian {
		t.Errorf("默认浮点字节序 = %q", cfg.FloatByteOrder)
	}
	if cfg.CommandMode != commandModeDirect {
		t.Errorf("默认遥控方式 = %q, want %q", cfg.CommandMode, commandModeDirect)
	}
}

func TestParseConfigToleratesStringAndNumber(t *testing.T) {
	raw := `{
		"host":" 10.0.0.8 ",
		"port":"2404",
		"commonAddress":"7",
		"commonAddressSize":2,
		"originatorAddress":"3",
		"timeoutMs":1500,
		"giIntervalMs":"0",
		"giTimeoutMs":1200,
		"testFrameIntervalMs":8000,
		"floatByteOrder":"be"
	}`
	cfg, err := ParseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "10.0.0.8" || cfg.Port != 2404 {
		t.Fatalf("host/port = %q/%d", cfg.Host, cfg.Port)
	}
	if cfg.CommonAddress != 7 || cfg.CommonAddressSize != 2 || cfg.OriginatorAddress != 3 {
		t.Fatalf("CA/OA = %d/%d/%d", cfg.CommonAddress, cfg.CommonAddressSize, cfg.OriginatorAddress)
	}
	if cfg.Timeout != 1500*time.Millisecond || cfg.GITimeout != 1200*time.Millisecond {
		t.Fatalf("超时 = %s/%s", cfg.Timeout, cfg.GITimeout)
	}
	if cfg.GIIntervalMS != 0 || cfg.GIInterval != 0 {
		t.Fatalf("giIntervalMs=0 应关闭周期召唤，实际 %d/%s", cfg.GIIntervalMS, cfg.GIInterval)
	}
	if cfg.TestFrameInterval != 8*time.Second {
		t.Fatalf("保活间隔 = %s", cfg.TestFrameInterval)
	}
	if cfg.FloatByteOrder != floatOrderBigEndian {
		t.Fatalf("浮点字节序 = %q", cfg.FloatByteOrder)
	}
}

func TestParseConfigRejects(t *testing.T) {
	cases := map[string]string{
		"空 JSON":          ``,
		"空 host":          `{"port":2404}`,
		"端口下界":            `{"host":"1.2.3.4","port":0}`,
		"端口上界":            `{"host":"1.2.3.4","port":70000}`,
		"CA 为 0":          `{"host":"1.2.3.4","commonAddress":0}`,
		"CA 超范围":          `{"host":"1.2.3.4","commonAddress":70000}`,
		"CA 长度非法":         `{"host":"1.2.3.4","commonAddressSize":3}`,
		"CA 长度 1 但 CA 过大": `{"host":"1.2.3.4","commonAddressSize":1,"commonAddress":300}`,
		"OA 超范围":          `{"host":"1.2.3.4","originatorAddress":256}`,
	}
	for name, raw := range cases {
		if _, err := ParseConfig(raw); err == nil {
			t.Errorf("%s: 应报错", name)
		}
	}
}

func TestParseConfigFallbacks(t *testing.T) {
	cfg, err := ParseConfig(`{"host":"h","timeoutMs":-1,"giIntervalMs":-5,"giTimeoutMs":10,"testFrameIntervalMs":"oops"}`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Timeout != time.Duration(defaultTimeoutMS)*time.Millisecond {
		t.Errorf("负超时应回退默认，实际 %s", cfg.Timeout)
	}
	if cfg.GIInterval != time.Duration(defaultGIIntervalMS)*time.Millisecond {
		t.Errorf("负总召唤周期应回退默认，实际 %s", cfg.GIInterval)
	}
	if cfg.GITimeout != time.Duration(defaultGITimeoutMS)*time.Millisecond {
		t.Errorf("过小总召唤超时应回退默认，实际 %s", cfg.GITimeout)
	}
	if cfg.TestFrameInterval != time.Duration(defaultTestFrameIntervalMS)*time.Millisecond {
		t.Errorf("非法保活间隔应回退默认，实际 %s", cfg.TestFrameInterval)
	}
}

func TestParseConfigCommandMode(t *testing.T) {
	cases := map[string]string{
		`{"host":"h"}`:                          commandModeDirect,
		`{"host":"h","commandMode":"direct"}`:   commandModeDirect,
		`{"host":"h","commandMode":"SELECT"}`:   commandModeSelect,
		`{"host":"h","commandMode":" select "}`: commandModeSelect,
	}
	for raw, want := range cases {
		cfg, err := ParseConfig(raw)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if cfg.CommandMode != want {
			t.Errorf("%s: commandMode = %q, want %q", raw, cfg.CommandMode, want)
		}
	}

	// 遥控方式拼错不能静默回退 direct —— 用户以为选择了选择-执行，实际按
	// 直接执行下发是安全风险。
	if _, err := ParseConfig(`{"host":"h","commandMode":"selec"}`); err == nil {
		t.Error("非法 commandMode 应报错")
	}
}

func TestConfigFieldNames(t *testing.T) {
	got := ConfigFieldNames()
	want := []string{
		"host", "port", "commonAddress", "commonAddressSize", "originatorAddress",
		"timeoutMs", "giIntervalMs", "giTimeoutMs", "testFrameIntervalMs", "floatByteOrder",
		"commandMode",
	}
	if len(got) != len(want) {
		t.Fatalf("字段数 = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("字段[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	// 所有字段名必须是非空 ASCII 标识符（json tag 的约定）。
	for _, name := range got {
		if strings.TrimSpace(name) != name || name == "" {
			t.Errorf("非法字段名 %q", name)
		}
	}
}
