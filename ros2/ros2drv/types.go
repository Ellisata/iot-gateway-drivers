// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"sort"
	"strings"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// ProtocolName 协议注册名（driver.Register / iot_protocol.name）。
//
// 发布后冻结：device.protocol_id → iot_protocol.name → driver.Register 是一条
// 纯字符串的链，改任何一个字符都不会有编译期提示，症状是既有设备被静默跳过。
//
// 名字带 .Bridge 是刻意的：v1 经 rosbridge WebSocket 接入，将来若增加直连
// DDS 的实现，应作为另一个协议名并列，而不是在现有协议名下换实现 —— 换实现
// 会让同一份 protocol_json 在不同版本上被解释成两种含义。
const ProtocolName = "ROS2.Bridge"

// PluginScope 类型注册 scope，同时也是 driversdk.Meta.Scope。
const PluginScope = "ros2"

// 内部类型裸名（不带 scope 前缀）。
//
// ROS 2 消息字段的原生类型是 bool/int/uint/float/string 各宽度的组合。
// 这里只注册**标量**：点位地址最终落到某个叶子字段，数组靠地址里的下标
// 展开成多个点位。嵌套对象本身不是点位。
//
// 不写 Decode/Encode：值由 rosbridge 以 JSON 交到插件进程，驱动在 Read 里
// 直接格式化成字符串并给出 Kind，网关从不解码（与 IEC104/ABB 同一取舍）。
const (
	typeBool    = "bool"
	typeInt32   = "int32"
	typeInt64   = "int64"
	typeUint32  = "uint32"
	typeUint64  = "uint64"
	typeFloat32 = "float32"
	typeFloat64 = "float64"
	typeString  = "string"
)

// typeTable 内部类型表（裸名 → DataType）。唯一真源：TypeMap 的 value、
// typeKind 查询与 meta().Types 上报都读它。
var typeTable = map[string]*driver.DataType{
	typeBool:    {Name: typeBool, Kind: driver.KindBool},
	typeInt32:   {Name: typeInt32, Kind: driver.KindInt},
	typeInt64:   {Name: typeInt64, Kind: driver.KindInt},
	typeUint32:  {Name: typeUint32, Kind: driver.KindUInt},
	typeUint64:  {Name: typeUint64, Kind: driver.KindUInt},
	typeFloat32: {Name: typeFloat32, Kind: driver.KindFloat},
	typeFloat64: {Name: typeFloat64, Kind: driver.KindFloat},
	typeString:  {Name: typeString, Kind: driver.KindString},
}

// commonTypeMap 通用类型名 → 内部裸名，供 driversdk.Meta.TypeMap 使用。
//
// 13 个 driver.CommonDataTypes 全部映射，前端类型下拉因此完整。Date/BCD/LBCD
// 在 ROS 2 消息里没有对应原生类型，这里只是给习惯这些名字的现场一个可选项：
// Date 落到 string，BCD/LBCD 落到 uint32。
//
// Int32/UInt32/Int64/UInt64 不属于 CommonDataTypes，会归入「扩展」组，用于
// 点位逐点指定宽度 —— ROS 2 的 int64/uint64 字段经 JSON 传输后会变成 float64，
// 超过 2^53 的值本身已经丢精度，这里只能保证输出格式，不能恢复精度。
var commonTypeMap = map[string]string{
	driver.TypeBoolean: typeBool,
	driver.TypeByte:    typeUint32,
	driver.TypeChar:    typeInt32,
	driver.TypeShort:   typeInt32,
	driver.TypeWord:    typeUint32,
	driver.TypeDWord:   typeUint32,
	driver.TypeLong:    typeInt64,
	driver.TypeFloat:   typeFloat32,
	driver.TypeDouble:  typeFloat64,
	driver.TypeString:  typeString,
	driver.TypeDate:    typeString,
	driver.TypeBCD:     typeUint32,
	driver.TypeLBCD:    typeUint32,

	"Int32":   typeInt32,
	"UInt32":  typeUint32,
	"Int64":   typeInt64,
	"UInt64":  typeUint64,
	"Float64": typeFloat64,
}

func init() {
	reg := driver.GetTypeRegistry().ForProtocol(PluginScope)
	for _, dt := range typeTable {
		reg.Register(dt)
	}
}

// Types 返回上报给网关的插件类型表（driversdk.Meta.Types）。按 Name 排序保证
// describe 结果稳定，每项整体拷贝，避免调用方改到真源。
func Types() []*driver.DataType {
	out := make([]*driver.DataType, 0, len(typeTable))
	for _, dt := range typeTable {
		copied := *dt
		out = append(out, &copied)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// CommonTypeMap 返回通用/扩展类型名 → 内部裸名。返回副本。
func CommonTypeMap() map[string]string {
	out := make(map[string]string, len(commonTypeMap))
	for name, internal := range commonTypeMap {
		out[name] = internal
	}
	return out
}

// LookupCommonType 按通用类型名查内部裸名：大小写不敏感。
func LookupCommonType(common string) (string, bool) {
	if internal, ok := commonTypeMap[common]; ok {
		return internal, true
	}
	for name, internal := range commonTypeMap {
		if strings.EqualFold(name, common) {
			return internal, true
		}
	}
	return "", false
}

// lookupType 按内部裸名查 DataType。
//
// 兼容三种历史形态：裸名 "float64"、带 scope 前缀的 "ros2.float64" 以及
// 大小写变体 "Float64"。网关正常下发的 data_type 是裸名，后两种是防御性兼容。
func lookupType(name string) (*driver.DataType, bool) {
	n := strings.TrimSpace(name)
	n = strings.TrimPrefix(n, PluginScope+".")
	if dt, ok := typeTable[n]; ok {
		return dt, true
	}
	for bare, dt := range typeTable {
		if strings.EqualFold(bare, n) {
			return dt, true
		}
	}
	return nil, false
}

// typeKind 解析点位 data_type 对应的 Kind，供构建 ReadResult 时填充。
// 未命中返回 ""，格式化时回退到值的自然类型。
func typeKind(name string) string {
	if dt, ok := lookupType(name); ok {
		return dt.Kind
	}
	if internal, ok := LookupCommonType(name); ok {
		if dt, ok := lookupType(internal); ok {
			return dt.Kind
		}
	}
	return ""
}
