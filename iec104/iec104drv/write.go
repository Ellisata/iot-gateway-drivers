// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package iec104

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// 写路径（控制下发）。
//
// IEC104 的命令类型由站端对象决定，点位数据类型的 Kind 不足以区分：同样是
// 整数，可能是标度化设定值，也可能是双点命令。因此点位类型表里增加了
// doubleCommand / setpointNormalized / setpointScaled / setpointFloat 扩展类型
// （见 types.go），bool/int/float 保留默认映射。
//
// 结果码约定与 Modbus/S7 一致：单点失败（地址/类型/值/站端否定/确认超时）
// 进 WriteResult，只有链路/会话失败才返回 error。确认超时对网关是"状态未知"
// 而不是链路故障，不能升级成 error —— controlService 会因此丢弃整单结果。

var _ driver.Writer = (*iec104Driver)(nil)

// Write 实现 driver.Writer。
func (d *iec104Driver) Write(reqs []driver.WriteRequest) ([]driver.WriteResult, error) {
	d.mu.RLock()
	c := d.client
	cfg := d.cfg
	d.mu.RUnlock()

	if c == nil || !c.IsConnected() || cfg == nil {
		if c != nil {
			if err := c.Err(); err != nil {
				return nil, fmt.Errorf("iec104: 未连接: %w", err)
			}
		}
		return nil, errors.New("iec104: 未连接")
	}

	// 批量写不是事务：逐点下发，逐点回结果；链路错误时把已处理点的结果
	// 一并带回，调用方必须按“状态未知”回读确认。
	results := make([]driver.WriteResult, len(reqs))
	for i := range reqs {
		res, linkErr := writeOne(c, cfg, reqs[i])
		results[i] = res
		if linkErr != nil {
			return results, linkErr
		}
	}
	return results, nil
}

// writeOne 下发一个点位。
func writeOne(c *client, cfg *Config, req driver.WriteRequest) (driver.WriteResult, error) {
	res := driver.WriteResult{DeviceAddressID: req.DeviceAddressID}

	ioa, ok := ParseIOA(req.Name)
	if !ok || ioa == 0 {
		// IOA=0 保留给站级总召唤；读路径为兼容 0 基址站端放行，控制方向必须拒绝。
		res.Code = driver.WriteCodeBadAddress
		res.Message = fmt.Sprintf("无效的 IOA %q", req.Name)
		return res, nil
	}

	dt, ok := resolveWriteType(req.DataType)
	if !ok {
		res.Code = driver.WriteCodeBadValue
		res.Message = fmt.Sprintf("未知数据类型 %q", req.DataType)
		return res, nil
	}
	typeID, ok := commandTypeOf(dt.Name)
	if !ok {
		res.Code = driver.WriteCodeNotWritable
		res.Message = fmt.Sprintf("数据类型 %q 不是控制类型", req.DataType)
		return res, nil
	}
	payload, err := parseCommandValue(typeID, req.Value)
	if err != nil {
		res.Code = driver.WriteCodeBadValue
		res.Message = err.Error()
		return res, nil
	}
	// uint 默认映射到标度化设定值（有符号 int16）。负值编码进去后 Read 会按
	// KindUInt 格式化成一个巨大的无符号数，与写入意图完全不符 —— 直接拒绝。
	if dt.Kind == driver.KindUInt && typeID == typeCSENB1 && payload.sva < 0 {
		res.Code = driver.WriteCodeBadValue
		res.Message = fmt.Sprintf("无符号点位不接受负值 %q", req.Value)
		return res, nil
	}

	// 选择-执行：先发 S/E=1，站端肯定确认后才发 S/E=0。选择失败不得执行。
	if cfg.CommandMode == commandModeSelect {
		code, msg, linkErr := sendCommand(c, cfg, typeID, ioa, payload, true)
		if linkErr != nil {
			return transportResult(res, req.Name, linkErr)
		}
		if code != driver.WriteCodeOK {
			res.Code, res.Message = code, msg
			return res, nil
		}
	}

	code, msg, linkErr := sendCommand(c, cfg, typeID, ioa, payload, false)
	if linkErr != nil {
		return transportResult(res, req.Name, linkErr)
	}
	if code != driver.WriteCodeOK {
		res.Code, res.Message = code, msg
		return res, nil
	}

	res.Code = driver.WriteCodeOK
	// 值按“编码后再解码”的形态回传，与 Read 同源；网关控制服务用字符串
	// 精确比较回读值，直接回请求原文（例如 0.5）会与量化后的回读值不等。
	res.Value = formatCommandValue(cfg, typeID, encodeCommandElement(cfg, typeID, payload, false), req.DataType)
	return res, nil
}

// sendCommand 发送一条命令并等待确认，把确认结果映射成写结果码。
//
// 返回值：code/message 为逐点结果；linkErr 非 nil 表示链路级失败（当前点
// 同时标 WriteCodeTransport）。
func sendCommand(c *client, cfg *Config, typeID byte, ioa uint32, p commandPayload, selectStep bool) (int, string, error) {
	element := encodeCommandElement(cfg, typeID, p, selectStep)
	asdu := buildCommandASDU(cfg.CommonAddress, cfg.CommonAddressSize, cfg.OriginatorAddress, typeID, ioa, element)
	key := commandKey{ioa: ioa, typeID: typeID, selected: selectStep}

	// 单步确认超时复用「单帧超时」。网关控制下发 RPC 默认 15s，select 模式
	// 两步共用这份预算，因此表单提示现场保持 timeoutMs ≤ 7000；超预算时宿主
	// 会先报 DeadlineExceeded，并在插件里留下一条仍在等待的命令。
	out, err := c.executeCommand(key, asdu, cfg.Timeout)
	if err != nil {
		switch {
		case errors.Is(err, errCommandTimeout):
			// 链路仍然健康，只是站端没回确认：按逐点失败上报，状态未知。
			return driver.WriteCodeRejected, "等待站端确认超时（状态未知，建议回读）", nil
		case errors.Is(err, errCommandBusy):
			return driver.WriteCodeRejected, err.Error(), nil
		default:
			return driver.WriteCodeTransport, err.Error(), err
		}
	}

	if out.negative {
		return driver.WriteCodeRejected, fmt.Sprintf("站端否定确认（COT=%d）", out.cause), nil
	}
	switch out.cause {
	case cotActCon:
		return driver.WriteCodeOK, "", nil
	case cotActTerm:
		if selectStep {
			// 选择步只接受激活确认；直接终止说明站端不按选择-执行流程。
			return driver.WriteCodeRejected, "选择步收到激活终止（非标准）", nil
		}
		// 部分站端对命令只回激活终止，不回激活确认。
		return driver.WriteCodeOK, "", nil
	case cotDeactCon:
		return driver.WriteCodeRejected, "站端去激活确认", nil
	case cotUnknownIOA:
		return driver.WriteCodeBadAddress, "站端报告未知 IOA", nil
	default: // COT 44/45/46：站端报告无法处理
		return driver.WriteCodeRejected, fmt.Sprintf("站端无法处理（COT=%d）", out.cause), nil
	}
}

// transportResult 标记链路级失败：当前点 Transport，并返回 error 让调用方
// 把整批视为状态未知、回读确认。
func transportResult(res driver.WriteResult, name string, err error) (driver.WriteResult, error) {
	res.Code = driver.WriteCodeTransport
	res.Message = err.Error()
	return res, fmt.Errorf("iec104: 写入 %q 失败: %w", name, err)
}

// resolveWriteType 按内部裸名/通用类型名查点位数据类型（与 typeKind 同口径）。
func resolveWriteType(name string) (*driver.DataType, bool) {
	if dt, ok := lookupType(name); ok {
		return dt, true
	}
	if internal, ok := LookupCommonType(name); ok {
		return lookupType(internal)
	}
	return nil, false
}

// commandTypeOf 内部类型 → 控制命令 ASDU 类型。
//
// bool/int/float 的默认映射让既有点位不改类型也能下发；显式扩展类型用于
// 区分双点命令与三种设定值（见 types.go 的说明）。
func commandTypeOf(internal string) (byte, bool) {
	switch internal {
	case typeBool:
		return typeCSCNA1, true
	case typeDoubleCommand:
		return typeCDCNA1, true
	case typeSetpointNormalized:
		return typeCSENA1, true
	case typeSetpointScaled, typeInt, typeUint:
		return typeCSENB1, true
	case typeSetpointFloat, typeFloat:
		return typeCSENC1, true
	default:
		return 0, false
	}
}

// parseCommandValue 按命令类型解析并校验点位值。
func parseCommandValue(typeID byte, raw string) (commandPayload, error) {
	s := strings.TrimSpace(raw)
	switch typeID {
	case typeCSCNA1:
		b, err := parseBoolValue(s)
		if err != nil {
			return commandPayload{}, fmt.Errorf("无效的单点命令值 %q: %v", raw, err)
		}
		return commandPayload{boolean: b}, nil

	case typeCDCNA1:
		dc, err := parseDoubleCommand(s)
		if err != nil {
			return commandPayload{}, fmt.Errorf("无效的双点命令值 %q: %v", raw, err)
		}
		return commandPayload{doubleCode: dc}, nil

	case typeCSENA1:
		f, err := parseFloatValue(s)
		if err != nil {
			return commandPayload{}, fmt.Errorf("无效的归一化设定值 %q: %v", raw, err)
		}
		if f < -1 || f > 1 {
			return commandPayload{}, fmt.Errorf("归一化设定值 %q 超出 [-1, 1]", raw)
		}
		return commandPayload{nva: int16(math.Round(f * normalizedScale))}, nil

	case typeCSENB1:
		v, err := strconv.ParseInt(s, 10, 16)
		if err != nil {
			return commandPayload{}, fmt.Errorf("无效的标度化设定值 %q（需为 int16）", raw)
		}
		return commandPayload{sva: int16(v)}, nil

	case typeCSENC1:
		f, err := parseFloatValue(s)
		if err != nil {
			return commandPayload{}, fmt.Errorf("无效的短浮点设定值 %q: %v", raw, err)
		}
		r32 := float32(f)
		if math.IsInf(float64(r32), 0) {
			return commandPayload{}, fmt.Errorf("短浮点设定值 %q 超出 float32 范围", raw)
		}
		return commandPayload{r32: r32}, nil
	}
	return commandPayload{}, fmt.Errorf("不支持的命令类型 %d", typeID)
}

// parseBoolValue 解析开关量：接受 1/0、true/false、on/off。
func parseBoolValue(s string) (bool, error) {
	switch strings.ToLower(s) {
	case "1", "true", "on":
		return true, nil
	case "0", "false", "off":
		return false, nil
	default:
		return false, fmt.Errorf("需为 1/0、true/false 或 on/off")
	}
}

// parseDoubleCommand 解析双点命令的 DCS：1=分、2=合。
//
// DCS 0/3 在标准里是“不允许”，不接受；true/on 等价于 2（合），
// false/off 等价于 1（分），方便沿用开关量的直觉。
func parseDoubleCommand(s string) (byte, error) {
	switch strings.ToLower(s) {
	case "1", "off", "false":
		return 1, nil
	case "2", "on", "true":
		return 2, nil
	default:
		return 0, fmt.Errorf("需为 1（分）或 2（合）")
	}
}

// parseFloatValue 解析浮点值，拒绝 NaN/Inf。
func parseFloatValue(s string) (float64, error) {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("不是有限数值")
	}
	return f, nil
}

// formatCommandValue 把命令元素按点位类型格式化，与 Read 输出保持同一口径。
func formatCommandValue(cfg *Config, typeID byte, element []byte, dataType string) string {
	v, _, ok := decodeElement(typeID, element, cfg)
	if !ok {
		return ""
	}
	return formatValue(v, dataType)
}
