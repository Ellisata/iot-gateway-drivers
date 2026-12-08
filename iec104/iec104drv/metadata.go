// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package iec104

import (
	"sort"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// New 创建 IEC104 驱动实例（插件工厂用）。
func New() driver.Driver {
	return &iec104Driver{}
}

// Types 返回上报给网关的插件类型表（driversdk.Meta.Types）。
//
// 上报全部已注册类型（裸名、按 Name 排序），而不是只报 TypeMap 能到达的那些：
// 网关的 NormalizeAddressType 靠 reg.Get(data_type) 判断历史点位是否类型漂移，
// 漏报一个类型会让那些点位被静默改写。
//
// 每项整体拷贝 *dt（Kind 一并带走），只把 Name 换成裸名。绝不能写成只填
// Name/Kind 的"瘦身"构造 —— driversdk.Serve 会用同一批指针重新注册进插件
// 进程的注册表，瘦身版会把包内条目替换掉（本包的类型没有 Decode 函数，
// 但保持整体拷贝仍是不漂移的写法）。
func Types() []*driver.DataType {
	out := make([]*driver.DataType, 0, len(typeTable))
	for _, dt := range typeTable {
		copied := *dt
		out = append(out, &copied)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
