// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

// Command iot-driver-iec104 是 IEC 60870-5-104（IEC104）主站/客户端协议的
// 进程外插件实现。
//
// **采集**：连接站端 2404 端口，完成 STARTDT 握手后发起总召唤，持续接收
// 总召唤应答与自发/周期上送，按信息对象地址（IOA）维护快照，供网关轮询读取。
//
// **控制下发**：实现 driver.Writer，支持单点命令（C_SC_NA_1）、双点命令
// （C_DC_NA_1）与归一化/标度化/短浮点设定值（C_SE_NA/NB/NC_1）。点位通过
// 数据类型选命令类型（bool→单点、int/float→设定值，扩展类型 doubleCommand /
// setpointNormalized / setpointScaled / setpointFloat 用于逐点区分），设备级
// commandMode 决定直接执行还是选择-执行。详见 iec104drv/write.go。
//
// 声明**设备扫描**（Discovery）：逐主机连接 2404 端口，完成 STARTDT 数据传送
// 握手才认定是 IEC104 站端，并从站端主动上送的帧里被动识别公共地址 CA ——
// 详见 iec104drv/probe.go。
//
// 声明**点位扫描**（PointDiscovery）：对一台已存在的设备做一次总召唤，把应答里
// 出现过的 IOA 列成候选清单（带采样值与站端自报的类型）。IEC104 总召唤天然
// 就是"站端上报自己有哪些监测点"，这与 Modbus/S7 的地址段探测是两种形态 ——
// 详见 iec104drv/pointscan.go。
//
// IEC104 不是逐点请求-应答协议，因此驱动形态与 Modbus/S7 不同：Read 读取的是
// 后台维护的最近值，逐点缺失用质量码（QualityBadAddress / QualityBadComms）
// 表达，只有链路级失败才让 Read 返回 error、由采集引擎重连。
//
// 构建：
//
//	cd backend && go build -o ./plugins/iot-driver-iec104 ./driversrc/iec104
package main

import (
	"encoding/json"

	iec104drv "github.com/Ellisata/iot-gateway-drivers/iec104/iec104drv"
	"github.com/Ellisata/iot-gateway-sdk/driver"
	"github.com/Ellisata/iot-gateway-sdk/driversdk"
)

// formIEC104 IEC104 的协议配置表单。
//
// 字段与 iec104drv.ConfigFieldNames() 逐项对应（main_test.go 做集合比对）：
// host / port / commonAddress / commonAddressSize / originatorAddress /
// timeoutMs / giIntervalMs / giTimeoutMs / testFrameIntervalMs / floatByteOrder /
// commandMode。
//
// 表单不提供点位地址说明（那是点位弹窗的事）：点位 name 填信息对象地址 IOA，
// 十进制或 0x 十六进制，范围 0..16777215。标准站端 IOA 唯一，点位类型在读路径
// 决定输出形态；模拟器等把同一 IOA 发在多种类型下时，点位类型的 Kind 用来选读
// 对应那一类。数据怎么解由站端下发的 ASDU 类型决定。控制下发时点位类型还决定
// 命令类型（bool→单点、int/float→设定值，扩展类型用于双点与三类设定值）。
const formIEC104 = `{
  "rule": [
    {"type":"input","field":"host","title":"{{$t.host_title}}","$required":true,
     "info":"{{$t.host_info}}"},
    {"type":"inputNumber","field":"port","title":"{{$t.port_title}}","$required":true,"value":2404,
     "info":"{{$t.port_info}}"},
    {"type":"inputNumber","field":"commonAddress","title":"{{$t.commonAddress_title}}","$required":true,"value":1,
     "info":"{{$t.commonAddress_info}}"},
    {"type":"select","field":"commonAddressSize","title":"{{$t.commonAddressSize_title}}","$required":false,"value":"2",
     "info":"{{$t.commonAddressSize_info}}",
     "options":[{"label":"{{$t.commonAddressSize_option_0}}","value":"2"},{"label":"{{$t.commonAddressSize_option_1}}","value":"1"}]},
    {"type":"inputNumber","field":"originatorAddress","title":"{{$t.originatorAddress_title}}","$required":false,"value":0,
     "info":"{{$t.originatorAddress_info}}"},
    {"type":"inputNumber","field":"timeoutMs","title":"{{$t.timeoutMs_title}}","$required":false,"value":5000,
     "info":"{{$t.timeoutMs_info}}"},
    {"type":"inputNumber","field":"giIntervalMs","title":"{{$t.giIntervalMs_title}}","$required":false,"value":300000,
     "info":"{{$t.giIntervalMs_info}}"},
    {"type":"inputNumber","field":"giTimeoutMs","title":"{{$t.giTimeoutMs_title}}","$required":false,"value":15000,
     "info":"{{$t.giTimeoutMs_info}}"},
    {"type":"inputNumber","field":"testFrameIntervalMs","title":"{{$t.testFrameIntervalMs_title}}","$required":false,"value":20000,
     "info":"{{$t.testFrameIntervalMs_info}}"},
    {"type":"select","field":"commandMode","title":"{{$t.commandMode_title}}","$required":false,"value":"direct",
     "info":"{{$t.commandMode_info}}",
     "options":[{"label":"{{$t.commandMode_option_0}}","value":"direct"},{"label":"{{$t.commandMode_option_1}}","value":"select"}]},
    {"type":"select","field":"floatByteOrder","title":"{{$t.floatByteOrder_title}}","$required":false,"value":"LE",
     "info":"{{$t.floatByteOrder_info}}",
     "options":[{"label":"{{$t.floatByteOrder_option_0}}","value":"LE"},{"label":"{{$t.floatByteOrder_option_1}}","value":"BE"}]}
  ],
  "options": {
    "form":{"inline":false,"hideRequiredAsterisk":false,"labelPosition":"right","size":"default","labelWidth":"150px"},
    "resetBtn":{"show":false,"innerText":"重置"},
    "submitBtn":{"show":false,"innerText":"提交"},
    "language":{"zh-cn":{"host_title":"站端 IP","host_info":"IEC104 站端 / RTU / 网关的 IP 或域名，驱动连接其 2404 端口","port_title":"站端端口","port_info":"默认 2404，IEC 60870-5-104 标准端口","commonAddress_title":"公共地址 CA","commonAddress_info":"站端配置的公共地址，通常为 1。填错表现为连接与总召唤都正常，但一个值都收不到","commonAddressSize_title":"CA 字节数","commonAddressSize_info":"标准为 2 字节。部分设备用 1 字节，选错会导致整条 ASDU 解析失败","commonAddressSize_option_0":"2 字节（标准）","commonAddressSize_option_1":"1 字节（兼容）","originatorAddress_title":"发起者地址 OA","originatorAddress_info":"传送原因的第二字节，通常填 0","timeoutMs_title":"单帧超时(ms)","timeoutMs_info":"默认 5000。用于拨号、STARTDT 确认与 TESTFR 等待","giIntervalMs_title":"总召唤周期(ms)","giIntervalMs_info":"默认 300000（5 分钟），填 0 关闭周期总召唤。连接后始终会先做一次总召唤，自发与周期上送不受影响","giTimeoutMs_title":"总召唤超时(ms)","giTimeoutMs_info":"单次总召唤等待终止帧的上限，默认 15000","testFrameIntervalMs_title":"保活间隔(ms)","testFrameIntervalMs_info":"链路空闲多久后发 TESTFR，默认 20000。超过单帧超时仍无任何帧则判定断链","floatByteOrder_title":"浮点字节序","floatByteOrder_info":"标准为低有效字节在前。个别站端按网络字节序发 R32，若浮点值明显错乱可改为 BE","floatByteOrder_option_0":"LE（标准）","floatByteOrder_option_1":"BE（兼容）","commandMode_title":"遥控方式","commandMode_info":"直接执行只发一条命令（S/E=0）；选择-执行先发选择命令（S/E=1），站端肯定确认后再发执行命令。要求先选择的站端务必选后者。单步确认超时取「单帧超时」，网关控制下发 RPC 默认 15 秒，选择-执行模式建议单帧超时不超过 7000ms","commandMode_option_0":"直接执行（标准）","commandMode_option_1":"选择-执行"},"en":{"host_title":"Station IP","host_info":"IP or hostname of the IEC104 station, RTU or gateway. The driver connects to its port","port_title":"Station port","port_info":"Defaults to 2404, the IEC 60870-5-104 standard port","commonAddress_title":"Common address (CA)","commonAddress_info":"Common address configured on the station, usually 1. A wrong value still connects and finishes general interrogation but yields no point values","commonAddressSize_title":"CA size","commonAddressSize_info":"The standard uses 2 bytes. Some devices use 1 byte, and a wrong choice makes every ASDU fail to parse","commonAddressSize_option_0":"2 bytes (standard)","commonAddressSize_option_1":"1 byte (compatibility)","originatorAddress_title":"Originator address (OA)","originatorAddress_info":"Second byte of the cause of transmission, usually 0","timeoutMs_title":"Frame timeout (ms)","timeoutMs_info":"Defaults to 5000. Used for dialing, STARTDT confirmation and TESTFR waits","giIntervalMs_title":"Interrogation interval (ms)","giIntervalMs_info":"Defaults to 300000 (5 minutes). Set 0 to disable periodic interrogation. General interrogation always runs once after connecting, and spontaneous or cyclic data is unaffected","giTimeoutMs_title":"Interrogation timeout (ms)","giTimeoutMs_info":"Upper bound for waiting for the interrogation termination frame, defaults to 15000","testFrameIntervalMs_title":"Keepalive interval (ms)","testFrameIntervalMs_info":"Send TESTFR after this idle time, defaults to 20000. If no frame arrives within the frame timeout, the link is considered down","floatByteOrder_title":"Float byte order","floatByteOrder_info":"The standard transmits the least significant byte first. A few stations send R32 in network byte order, so switch to BE if float values look wrong","floatByteOrder_option_0":"LE (standard)","floatByteOrder_option_1":"BE (compatibility)","commandMode_title":"Control mode","commandMode_info":"Direct sends a single command with S/E=0. Select-before-operate first sends a select command (S/E=1) and only executes after the station acknowledges it. Use select-before-operate if the station requires it. The per-step wait uses the frame timeout; the gateway write RPC defaults to 15 seconds, so keep the frame timeout at or below 7000 ms in select mode","commandMode_option_0":"Direct execute (standard)","commandMode_option_1":"Select before operate"}}
  }
}`

// meta 插件的协议清单。
//
// 只声明一个协议。**不声明** SerialProxy：IEC104 是 TCP 传输，没有串口形态。
// **声明 Writable**：控制下发（driver.Writer）已实现，见 iec104drv/write.go。
//
// **声明 Discovery**：设备扫描的判据是完成 STARTDT 数据传送握手；CA 从站端
// 主动上送的帧里被动识别，识别不到就如实标注，而不是拒绝扫描
// （iec104drv/probe.go）。声明了它就必须在 Capabilities.Probers 里给出实现，
// 否则 Serve 启动即失败。
//
// **声明 PointDiscovery**：点位扫描走总召唤，是协议本身提供的标准机制
// （iec104drv/pointscan.go）。同样必须给出 Capabilities.PointFinders 实现。
func meta() driversdk.Meta {
	return driversdk.Meta{
		APIVersion: driversdk.APIVersion,
		Protocols: []driversdk.Protocol{
			{
				Name: iec104drv.ProtocolName,
				// 一条 TCP 长连接，客户端内部已对写与快照加锁 —— 不独占串行总线。
				SerialExclusive: false,
				// 控制下发：单点/双点命令与三类设定值，命令确认按 IOA+S/E 路由。
				Writable:    true,
				Description: "IEC 60870-5-104 主站（采集与控制下发）",
				FormJSON:    json.RawMessage(formIEC104),
				// 设备扫描 = STARTDT 握手探测 + 被动识别 CA，声明了就必须在
				// Capabilities.Probers 里有对应实现（main_test.go 的
				// TestProbersMatchDiscovery 钉住）。
				Discovery: iec104drv.Discovery(),
				// 点位扫描 = 总召唤枚举，声明了就必须在 Capabilities.PointFinders
				// 里有对应实现（main_test.go 的 TestPointFindersMatchPointDiscovery 钉住）。
				PointDiscovery: iec104drv.PointDiscovery(),
			},
		},
		Scope:       iec104drv.PluginScope,
		Description: "IEC 60870-5-104",
		Version:     version,
		Types:       iec104drv.Types(),
		TypeMap:     iec104drv.CommonTypeMap(),
	}
}

// factories 协议名 → 工厂。键必须与 meta().Protocols[].Name 一致。
func factories() driversdk.Factories {
	return driversdk.Factories{
		iec104drv.ProtocolName: iec104drv.New,
	}
}

// probers 协议名 → 设备扫描探测实现。键必须与 meta() 里声明了 Discovery 的
// 协议逐一对应，否则 Serve 会在启动时报错（main_test.go 的 TestProbersMatchDiscovery
// 也钉住了这条不变式）。
func probers() driversdk.Probers {
	return driversdk.Probers{
		iec104drv.ProtocolName: func(req driversdk.ProbeRequest) ([]driver.DiscoveredDevice, error) {
			return iec104drv.ProbeTCP(req.Target, req.Options, req.Budget)
		},
	}
}

// finders 协议名 → 点位扫描实现。键必须与 meta() 里声明了 PointDiscovery 的
// 协议逐一对应，否则 Serve 会在启动时报错（main_test.go 的
// TestPointFindersMatchPointDiscovery 也钉住了这条不变式）。
func finders() driversdk.PointFinders {
	return driversdk.PointFinders{
		iec104drv.ProtocolName: func(req driversdk.FindPointsRequest) (*driver.PointScanResult, error) {
			return iec104drv.ScanPoints(req.Session, req.Options, req.Deadline)
		},
	}
}

// version 由构建时的 -ldflags "-X main.version=<tag>" 注入。
var version = "dev"

func main() {
	driversdk.Main(factories(), meta(), driversdk.Capabilities{
		Probers:      probers(),
		PointFinders: finders(),
	})
}
