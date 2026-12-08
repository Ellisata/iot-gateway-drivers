// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package iec104

import "github.com/Ellisata/iot-gateway-sdk/driversdk"

// Debug 控制 Debug 级日志是否输出，默认关闭。
//
// 与 fins 的同名开关同一条理由：插件子进程没有网关的日志级别配置通道，
// 现场要开调试日志只能改这一行后重新编译。打开后每帧都会打一行 hexdump，
// 采集轮询下会刷屏并反压 stderr，生产环境保持 false。
var Debug bool

// logf 输出一行日志。driversdk.Logf 写 stderr —— stdout 是帧通道，不能写。
func logf(format string, args ...any) {
	driversdk.Logf("iec104: "+format, args...)
}

func logDebug(format string, args ...any) {
	if Debug {
		logf(format, args...)
	}
}
