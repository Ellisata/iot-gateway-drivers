// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package iec104

import (
	"strings"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// ProtocolName 协议注册名（driver.Register / iot_protocol.name）。
//
// 发布后冻结：device.protocol_id → iot_protocol.name → driver.Register 是一条
// 纯字符串的链，改任何一个字符都不会有编译期提示，症状是既有设备被静默跳过。
const ProtocolName = "IEC104"

// PluginScope 类型注册 scope，同时也是 driversdk.Meta.Scope。
const PluginScope = "iec104"

// 内部类型裸名（不带 scope 前缀）。
//
// IEC104 的监测数据按 ASDU 类型解码，值天然落在布尔/整数/浮点三类；字符串与
// 时间属于「点位想怎么存」的归类，而不是协议自带的编码。因此只注册 Kind-only
// 类型，不写 Decode/Encode（参照 abb/abbdrv/types.go）：驱动在 Read 里直接产出
// 格式化后的字符串与 Kind，网关从不解码。
//
// 后 4 个类型是控制下发的扩展：IEC104 同一 IOA 的「遥控/遥调」命令类型由站端
// 对象决定，光看 Kind 无法区分双点命令与归一化设定值，因此让点位在类型下拉里
// 显式选择（见 commonTypeMap 的扩展键与 write.go 的命令类型映射）。读路径上
// 它们与同名 Kind 的监测类型等价。
const (
	typeBool   = "bool"
	typeInt    = "int"
	typeUint   = "uint"
	typeFloat  = "float"
	typeString = "string"
	typeTime   = "time"

	typeDoubleCommand      = "doubleCommand"      // C_DC_NA_1（DCS 1=分 2=合）
	typeSetpointNormalized = "setpointNormalized" // C_SE_NA_1（-1..1）
	typeSetpointScaled     = "setpointScaled"     // C_SE_NB_1（int16）
	typeSetpointFloat      = "setpointFloat"      // C_SE_NC_1（R32）
)

// typeTable 内部类型表（裸名 → DataType）。
//
// **唯一真源**：TypeMap 的 value、typeKind 查询与 meta().Types 上报都读它。
var typeTable = map[string]*driver.DataType{
	typeBool:   {Name: typeBool, Kind: driver.KindBool},
	typeInt:    {Name: typeInt, Kind: driver.KindInt},
	typeUint:   {Name: typeUint, Kind: driver.KindUInt},
	typeFloat:  {Name: typeFloat, Kind: driver.KindFloat},
	typeString: {Name: typeString, Kind: driver.KindString},
	typeTime:   {Name: typeTime, Kind: driver.KindTime},

	typeDoubleCommand:      {Name: typeDoubleCommand, Kind: driver.KindInt},
	typeSetpointNormalized: {Name: typeSetpointNormalized, Kind: driver.KindFloat},
	typeSetpointScaled:     {Name: typeSetpointScaled, Kind: driver.KindInt},
	typeSetpointFloat:      {Name: typeSetpointFloat, Kind: driver.KindFloat},
}

// commonTypeMap 通用类型名 → 内部裸名，供 driversdk.Meta.TypeMap 使用。
//
// 13 个 driver.CommonDataTypes 全部映射，前端类型下拉因此完整。IEC104 没有
// BCD/LBCD 编码：两个类型名只是 uint 的别名，用来承接现场习惯，不改变解码
// 方式（值始终由 ASDU 类型决定）。
var commonTypeMap = map[string]string{
	driver.TypeBoolean: typeBool,
	driver.TypeDate:    typeTime,
	driver.TypeString:  typeString,
	driver.TypeByte:    typeUint,
	driver.TypeChar:    typeInt,
	driver.TypeShort:   typeInt,
	driver.TypeWord:    typeUint,
	driver.TypeDWord:   typeUint,
	driver.TypeLong:    typeInt,
	driver.TypeFloat:   typeFloat,
	driver.TypeDouble:  typeFloat,
	driver.TypeBCD:     typeUint,
	driver.TypeLBCD:    typeUint,

	// 控制下发扩展类型：不在 CommonDataTypes 里，前端类型下拉归入「扩展」组
	// （与 Modbus 的 Int/Real 同一种暴露方式）。bool/int/float 仍保留默认命令
	// 映射，这几项用于逐点区分双点命令与三种设定值。
	"DoubleCommand":      typeDoubleCommand,
	"SetpointNormalized": typeSetpointNormalized,
	"SetpointScaled":     typeSetpointScaled,
	"SetpointFloat":      typeSetpointFloat,
}

func init() {
	// 注册进本进程的类型表（driversdk.Serve 会用 Meta.Types 再注册一遍，
	// 内容相同，覆盖无害）。typeKind 不依赖注册表，这里注册只为与其它插件
	// 保持同构，并让测试可以直接用 driver.GetTypeRegistry 查询。
	reg := driver.GetTypeRegistry().ForProtocol(PluginScope)
	for _, dt := range typeTable {
		reg.Register(dt)
	}
}

// CommonTypeMap 返回通用/扩展类型名 → 内部裸名。返回副本，调用方修改不影响真源。
func CommonTypeMap() map[string]string {
	out := make(map[string]string, len(commonTypeMap))
	for name, internal := range commonTypeMap {
		out[name] = internal
	}
	return out
}

// LookupCommonType 按通用类型名查内部裸名：大小写不敏感，未命中返回 false。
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
// 兼容三种历史形态：裸名 "float"、带 scope 前缀的 "iec104.float"、以及大小写
// 变体 "Float"。网关正常下发的 data_type 是裸名，前两种是防御性兼容。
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
//
// 先按内部裸名查；未命中再按通用类型名（"Float"）查一次 —— 正常链路下发的是
// 内部名，后者只为兼容外部直接写库的历史数据。都未命中返回 ""，格式化时回退
// 到值的自然类型。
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
