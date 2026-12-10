// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import "math"

// maxExactJSONInt float64 能精确表示的最大整数（2^53）。rosbridge 交过来的
// JSON 数字本来就是 float64，超出这个范围的值在编码阶段就已经丢了精度。
const maxExactJSONInt = 1 << 53

// parseStampMS 从消息树里取 ROS 时间对象（{sec, nanosec}）并换算成 Unix 毫秒。
//
// 返回 0 表示该消息没有可用时间：调用方回落到报文到达插件的时刻。ROS 时间
// 为 0（sec=0, nanosec=0）也按“未设置”处理 —— 很多发布端不填 header.stamp，
// 此时到达时间是唯一有意义的时间。
func parseStampMS(root any, segs []Segment) int64 {
	v, ok := extractSegments(root, segs)
	if !ok {
		return 0
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return 0
	}

	// ROS 2 用 sec/nanosec；ROS 1 与部分桥接层用 secs/nsecs，顺带兼容。
	sec, ok := timeField(obj, "sec", "secs")
	if !ok {
		return 0
	}
	nsec, _ := timeField(obj, "nanosec", "nsec", "nsecs")
	if nsec < 0 || nsec >= 1_000_000_000 {
		return 0
	}
	// builtin_interfaces/Time.sec 是 int32，超出即视为损坏，避免换算溢出。
	if sec < 0 || sec > math.MaxInt32 {
		return 0
	}
	return sec*1000 + nsec/1_000_000
}

// timeField 读取一个非负整数字段。缺失或非整数返回 false。
func timeField(obj map[string]any, names ...string) (int64, bool) {
	for _, name := range names {
		v, ok := obj[name]
		if !ok {
			continue
		}
		f, ok := numberFloat(v)
		if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
			return 0, false
		}
		if f < 0 || f > maxExactJSONInt {
			return 0, false
		}
		return int64(f), true
	}
	return 0, false
}
