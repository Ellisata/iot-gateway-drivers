// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// formatValue 按点位声明的内部类型格式化一个 JSON 值。
//
// 第二个返回值为 false 表示类型不符（调用方按 QualityBadParse 处理）。
// 数值统一经 float64 中转：rosbridge 交过来的 JSON 数字本来就是 float64，
// int64/uint64 超过 2^53 时精度在 rosbridge 编码阶段就已经丢了。
func formatValue(v any, dataType string) (string, bool) {
	dt, ok := lookupType(dataType)
	if !ok {
		return formatNatural(v)
	}
	switch dt.Name {
	case typeBool:
		b, ok := v.(bool)
		if !ok {
			return "", false
		}
		return strconv.FormatBool(b), true
	case typeInt32, typeInt64:
		n, ok := numberFloat(v)
		if !ok {
			return "", false
		}
		return strconv.FormatInt(int64(math.Round(n)), 10), true
	case typeUint32, typeUint64:
		n, ok := numberFloat(v)
		if !ok || n < 0 {
			return "", false
		}
		return strconv.FormatUint(uint64(math.Round(n)), 10), true
	case typeFloat32:
		n, ok := numberFloat(v)
		if !ok {
			return "", false
		}
		return strconv.FormatFloat(n, 'f', -1, 32), true
	case typeFloat64:
		n, ok := numberFloat(v)
		if !ok {
			return "", false
		}
		return strconv.FormatFloat(n, 'f', -1, 64), true
	case typeString:
		s, ok := v.(string)
		if !ok {
			return "", false
		}
		return s, true
	default:
		return formatNatural(v)
	}
}

// formatNatural 在点位没有可用类型时按值的自然类型格式化。
func formatNatural(v any) (string, bool) {
	switch n := v.(type) {
	case bool:
		return strconv.FormatBool(n), true
	case string:
		return n, true
	case float64:
		return strconv.FormatFloat(n, 'f', -1, 64), true
	case float32:
		return strconv.FormatFloat(float64(n), 'f', -1, 32), true
	case int:
		return strconv.FormatInt(int64(n), 10), true
	case int32:
		return strconv.FormatInt(int64(n), 10), true
	case int64:
		return strconv.FormatInt(n, 10), true
	case uint:
		return strconv.FormatUint(uint64(n), 10), true
	case uint32:
		return strconv.FormatUint(uint64(n), 10), true
	case uint64:
		return strconv.FormatUint(n, 10), true
	case json.Number:
		return n.String(), true
	default:
		return "", false
	}
}

// naturalKind 是值的自然 Kind，用于点位未配置类型时回填 ReadResult.Kind。
func naturalKind(v any) string {
	switch v.(type) {
	case bool:
		return driver.KindBool
	case string:
		return driver.KindString
	case float64, float32, json.Number:
		return driver.KindFloat
	case int, int32, int64:
		return driver.KindInt
	case uint, uint32, uint64:
		return driver.KindUInt
	default:
		return ""
	}
}

func numberFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

// coerceValue 把控制下发请求里的字符串值转成可放入 JSON 帧的 Go 值。
//
// 类型未知时按 bool → int64 → float64 → string 的顺序推断：控制接口收到的
// 值本来就是字符串，无法从请求里得到更多类型信息。
func coerceValue(s string, dataType string) (any, bool) {
	dt, ok := lookupType(dataType)
	if !ok {
		return coerceNatural(s)
	}
	switch dt.Name {
	case typeBool:
		if v, err := strconv.ParseBool(s); err == nil {
			return v, true
		}
		switch s {
		case "1":
			return true, true
		case "0":
			return false, true
		}
		return nil, false
	case typeInt32:
		// 按 32 位范围解析：越界必须报 BadValue（SDK 对 BadValue 的定义包含
		// “越界”），不能把超范围整数透传给 rosbridge 让设备侧截断或拒绝。
		v, err := strconv.ParseInt(s, 10, 32)
		return v, err == nil
	case typeInt64:
		v, err := strconv.ParseInt(s, 10, 64)
		return v, err == nil
	case typeUint32:
		v, err := strconv.ParseUint(s, 10, 32)
		return v, err == nil
	case typeUint64:
		v, err := strconv.ParseUint(s, 10, 64)
		return v, err == nil
	case typeFloat32:
		v, err := strconv.ParseFloat(s, 32)
		return v, err == nil
	case typeFloat64:
		v, err := strconv.ParseFloat(s, 64)
		return v, err == nil
	case typeString:
		return s, true
	default:
		return coerceNatural(s)
	}
}

func coerceNatural(s string) (any, bool) {
	if v, err := strconv.ParseBool(s); err == nil {
		return v, true
	}
	if v, err := strconv.ParseInt(s, 10, 64); err == nil {
		return v, true
	}
	if v, err := strconv.ParseFloat(s, 64); err == nil {
		return v, true
	}
	return s, true
}

// cloneJSON 深拷贝 encoding/json 形态的树，避免在锁外改到共享的模板/消息。
func cloneJSON(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, v := range t {
			out[k] = cloneJSON(v)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, v := range t {
			out[i] = cloneJSON(v)
		}
		return out
	default:
		return t
	}
}

// sanitizeJSON 把 JSON 里不合法的 NaN / Infinity / -Infinity 字面量替换成 null。
//
// ROS 消息里关节限位、无效里程计等字段经常是 NaN。Python 的 json 模块默认
// 会输出 NaN/Infinity，而 Go 的 encoding/json 拒绝解析。整帧丢弃会让同一个
// 消息里其他正常字段也一起消失，因此在进入解码器前把这三个字面量抹成 null，
// 只让对应点位报 QualityBadParse。
//
// 只替换字符串字面量之外的 token，避免误伤值为 "NaN" 的文本字段。
func sanitizeJSON(b []byte) []byte {
	if !bytes.Contains(b, []byte("NaN")) && !bytes.Contains(b, []byte("Infinity")) {
		return b
	}
	out := make([]byte, 0, len(b))
	inString := false
	escaped := false
	for i := 0; i < len(b); {
		c := b[i]
		if inString {
			out = append(out, c)
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			i++
			continue
		}
		if c == '"' {
			inString = true
			out = append(out, c)
			i++
			continue
		}
		if !isValueStart(b, i) {
			out = append(out, c)
			i++
			continue
		}
		if tokenAt(b, i, "NaN") && tokenEnds(b, i+3) {
			out = append(out, 'n', 'u', 'l', 'l')
			i += 3
			continue
		}
		if tokenAt(b, i, "Infinity") && tokenEnds(b, i+8) {
			out = append(out, 'n', 'u', 'l', 'l')
			i += 8
			continue
		}
		if tokenAt(b, i, "-Infinity") && tokenEnds(b, i+9) {
			out = append(out, 'n', 'u', 'l', 'l')
			i += 9
			continue
		}
		out = append(out, c)
		i++
	}
	return out
}

// isValueStart 判断位置 i 是否是 JSON 值可以开始的位置：文件开头或
// { [ , : 之后（允许空白）。
func isValueStart(b []byte, i int) bool {
	if i == 0 {
		return true
	}
	for j := i - 1; j >= 0; j-- {
		switch b[j] {
		case ' ', '\t', '\r', '\n':
			continue
		case '{', '[', ',', ':':
			return true
		default:
			return false
		}
	}
	return true
}

func tokenAt(b []byte, i int, tok string) bool {
	return i+len(tok) <= len(b) && string(b[i:i+len(tok)]) == tok
}

// tokenEnds 判断 token 之后是否进入分隔位置，避免把 NaNfoo 这类标识符
// 误当成字面量（正常 JSON 不会出现，但错误输入不应被改写）。
func tokenEnds(b []byte, end int) bool {
	if end >= len(b) {
		return true
	}
	switch b[end] {
	case ' ', '\t', '\r', '\n', ',', '}', ']':
		return true
	default:
		return false
	}
}
