// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package iec104

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// 默认值。
const (
	defaultPort                  = 2404
	defaultCommonAddress         = 1
	defaultCommonAddressSize     = 2
	defaultOriginatorAddress     = 0
	defaultTimeoutMS             = 5000
	defaultGIIntervalMS          = 300000 // 5 分钟
	defaultGITimeoutMS           = 15000
	defaultTestFrameIntervalMS   = 20000
	minStartHandshakeTimeout     = 10 * time.Second
	floatOrderLittleEndian       = "LE"
	floatOrderBigEndian          = "BE"
	giUnsupportedBackoffDuration = 5 * time.Minute

	// 遥控方式：direct 直接执行（S/E=0），select 先选择再执行（S/E=1→0）。
	commandModeDirect = "direct"
	commandModeSelect = "select"
)

// Config IEC104 主站配置（由 protocol_json 解析而来）。
type Config struct {
	Host string `json:"host"`
	Port int    `json:"port"`

	// CommonAddress 公共地址 CA。IEC104 标准为 2 字节小端；部分国产设备用
	// 1 字节，CommonAddressSize 可切。
	CommonAddress     uint16 `json:"commonAddress"`
	CommonAddressSize int    `json:"commonAddressSize"`

	// OriginatorAddress 传送原因的发起者地址（COT 第二字节）。
	OriginatorAddress byte `json:"originatorAddress"`

	// FloatByteOrder R32 浮点字节序："LE"（默认，标准 Mode 1）或 "BE"。
	// 标准要求低有效字节在前，但个别站端按网络字节序发，留作互操作开关。
	FloatByteOrder string `json:"floatByteOrder"`

	// CommandMode 遥控方式："direct"（默认，直接执行）或 "select"
	// （选择-执行：先发 S/E=1，肯定确认后再发 S/E=0）。
	CommandMode string `json:"commandMode"`

	TimeoutMS           int           `json:"timeoutMs"`
	Timeout             time.Duration `json:"-"`
	GIIntervalMS        int           `json:"giIntervalMs"`
	GIInterval          time.Duration `json:"-"`
	GITimeoutMS         int           `json:"giTimeoutMs"`
	GITimeout           time.Duration `json:"-"`
	TestFrameIntervalMS int           `json:"testFrameIntervalMs"`
	TestFrameInterval   time.Duration `json:"-"`
}

// DefaultConfig 返回默认配置。
func DefaultConfig() *Config {
	return &Config{
		Host:                "127.0.0.1",
		Port:                defaultPort,
		CommonAddress:       defaultCommonAddress,
		CommonAddressSize:   defaultCommonAddressSize,
		OriginatorAddress:   defaultOriginatorAddress,
		FloatByteOrder:      floatOrderLittleEndian,
		CommandMode:         commandModeDirect,
		TimeoutMS:           defaultTimeoutMS,
		Timeout:             time.Duration(defaultTimeoutMS) * time.Millisecond,
		GIIntervalMS:        defaultGIIntervalMS,
		GIInterval:          time.Duration(defaultGIIntervalMS) * time.Millisecond,
		GITimeoutMS:         defaultGITimeoutMS,
		GITimeout:           time.Duration(defaultGITimeoutMS) * time.Millisecond,
		TestFrameIntervalMS: defaultTestFrameIntervalMS,
		TestFrameInterval:   time.Duration(defaultTestFrameIntervalMS) * time.Millisecond,
	}
}

// rawInt 容错整数：兼容 form-create 的 inputNumber（JSON 数字）与 input
// （JSON 字符串）两种形态。set 区分「字段缺席/非法」与「显式 0」。
//
// 照抄 dlt645/dlt645drv/config.go 的同名类型：表单控件产出的形态不稳定，
// 用 encoding/json 的 int 字段会直接报错，整份 protocol_json 都解析不出来。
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
		return nil // 非法值视为未配置，回退默认，不让整份配置解析失败
	}
	r.set = true
	r.val = v
	return nil
}

// configRaw 匹配 protocol_json 原始数据格式。
//
// **json tag 就是插件的配置契约**：main.go 的表单字段必须与它们逐一对应，
// 由 main_test.go 的 TestFormsMatchConfigStruct 按 ConfigFieldNames 做集合比对。
type configRaw struct {
	Host                string `json:"host"`
	Port                rawInt `json:"port"`
	CommonAddress       rawInt `json:"commonAddress"`
	CommonAddressSize   rawInt `json:"commonAddressSize"`
	OriginatorAddress   rawInt `json:"originatorAddress"`
	TimeoutMS           rawInt `json:"timeoutMs"`
	GIIntervalMS        rawInt `json:"giIntervalMs"`
	GITimeoutMS         rawInt `json:"giTimeoutMs"`
	TestFrameIntervalMS rawInt `json:"testFrameIntervalMs"`
	FloatByteOrder      string `json:"floatByteOrder"`
	CommandMode         string `json:"commandMode"`
}

// ConfigFieldNames 返回表单应暴露的配置字段名（protocol_json 的键），按表单顺序。
func ConfigFieldNames() []string {
	return []string{
		"host", "port", "commonAddress", "commonAddressSize", "originatorAddress",
		"timeoutMs", "giIntervalMs", "giTimeoutMs", "testFrameIntervalMs", "floatByteOrder",
		"commandMode",
	}
}

// ParseConfig 从 device.protocol_json 解析 IEC104 配置。
//
// 字段缺席或数值非法一律回退默认值（与仓库其它插件一致），但下面四类错误
// **必须报错而不是静默兜底**，因为兜底后的配置会「连上了但一个值都采不到」：
//   - host 为空；
//   - 端口越界；
//   - CA 为 0 或超过 65535；
//   - CA 长度写 1 而 CA 大于 255。
func ParseConfig(protocolJSON string) (*Config, error) {
	cfg := DefaultConfig()
	cfg.Host = ""

	if strings.TrimSpace(protocolJSON) != "" {
		var raw configRaw
		if err := json.Unmarshal([]byte(protocolJSON), &raw); err != nil {
			return nil, fmt.Errorf("iec104 config: invalid JSON: %w", err)
		}

		cfg.Host = strings.TrimSpace(raw.Host)

		if raw.Port.set {
			cfg.Port = raw.Port.val
		}
		if raw.CommonAddress.set {
			v := raw.CommonAddress.val
			if v < 1 || v > 65535 {
				return nil, fmt.Errorf("iec104 config: commonAddress %d 越界（应为 1..65535）", v)
			}
			cfg.CommonAddress = uint16(v)
		}
		if raw.CommonAddressSize.set {
			switch raw.CommonAddressSize.val {
			case 1, 2:
				cfg.CommonAddressSize = raw.CommonAddressSize.val
			default:
				return nil, fmt.Errorf("iec104 config: commonAddressSize 只接受 1 或 2，实际 %d",
					raw.CommonAddressSize.val)
			}
		}
		if raw.OriginatorAddress.set {
			v := raw.OriginatorAddress.val
			if v < 0 || v > 255 {
				return nil, fmt.Errorf("iec104 config: originatorAddress %d 越界（应为 0..255）", v)
			}
			cfg.OriginatorAddress = byte(v)
		}
		if raw.TimeoutMS.set && raw.TimeoutMS.val > 0 {
			cfg.TimeoutMS = raw.TimeoutMS.val
		}
		if raw.GIIntervalMS.set && raw.GIIntervalMS.val >= 0 {
			cfg.GIIntervalMS = raw.GIIntervalMS.val // 0 = 关闭周期总召唤
		}
		if raw.GITimeoutMS.set && raw.GITimeoutMS.val > 0 {
			cfg.GITimeoutMS = raw.GITimeoutMS.val
		}
		if raw.TestFrameIntervalMS.set && raw.TestFrameIntervalMS.val > 0 {
			cfg.TestFrameIntervalMS = raw.TestFrameIntervalMS.val
		}
		if raw.FloatByteOrder != "" {
			if strings.EqualFold(raw.FloatByteOrder, floatOrderBigEndian) ||
				strings.EqualFold(raw.FloatByteOrder, "BIG_ENDIAN") {
				cfg.FloatByteOrder = floatOrderBigEndian
			} else {
				cfg.FloatByteOrder = floatOrderLittleEndian
			}
		}
		// 非法 commandMode 必须报错而不是回退 direct：这是遥控的安全语义，
		// 用户拼错却按直接执行下发，站端会少一道选择确认。
		if mode := strings.TrimSpace(raw.CommandMode); mode != "" {
			switch {
			case strings.EqualFold(mode, commandModeSelect):
				cfg.CommandMode = commandModeSelect
			case strings.EqualFold(mode, commandModeDirect):
				cfg.CommandMode = commandModeDirect
			default:
				return nil, fmt.Errorf("iec104 config: commandMode 只接受 direct 或 select，实际 %q", mode)
			}
		}
	}

	if cfg.Host == "" {
		return nil, fmt.Errorf("iec104 config: host 未配置")
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return nil, fmt.Errorf("iec104 config: port %d 越界（应为 1..65535）", cfg.Port)
	}
	if cfg.CommonAddress == 0 {
		return nil, fmt.Errorf("iec104 config: commonAddress 不能为 0")
	}
	if cfg.CommonAddressSize == 1 && cfg.CommonAddress > 255 {
		return nil, fmt.Errorf("iec104 config: commonAddressSize=1 时 commonAddress 不能超过 255（实际 %d）",
			cfg.CommonAddress)
	}
	if cfg.GITimeoutMS < 1000 {
		cfg.GITimeoutMS = defaultGITimeoutMS
	}
	if cfg.TestFrameIntervalMS < 1000 {
		cfg.TestFrameIntervalMS = defaultTestFrameIntervalMS
	}
	if cfg.TimeoutMS < 100 {
		cfg.TimeoutMS = defaultTimeoutMS
	}

	cfg.Timeout = time.Duration(cfg.TimeoutMS) * time.Millisecond
	cfg.GIInterval = time.Duration(cfg.GIIntervalMS) * time.Millisecond
	cfg.GITimeout = time.Duration(cfg.GITimeoutMS) * time.Millisecond
	cfg.TestFrameInterval = time.Duration(cfg.TestFrameIntervalMS) * time.Millisecond
	return cfg, nil
}
