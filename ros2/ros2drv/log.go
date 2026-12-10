// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"sync"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driversdk"
)

// Debug 控制 Debug 级日志是否输出，默认关闭。
// 插件没有网关的日志级别下发通道，现场要开调试日志只能改这一行后重新编译。
var Debug bool

// logf 输出一行日志。driversdk.Logf 写 stderr —— stdout 是帧通道，不能写。
func logf(format string, args ...any) {
	driversdk.Logf("ros2: "+format, args...)
}

func logDebug(format string, args ...any) {
	if Debug {
		logf(format, args...)
	}
}

// rateLimiter 让同一类错误在窗口内最多打一行。
// rosbridge 在高频 topic 上出错时每帧都打日志会反压 stderr，进而拖慢插件进程。
type rateLimiter struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{last: make(map[string]time.Time)}
}

func (r *rateLimiter) allow(key string, every time.Duration) bool {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if last, ok := r.last[key]; ok && now.Sub(last) < every {
		return false
	}
	r.last[key] = now
	return true
}
