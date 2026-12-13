// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// controlRuntime 控制下发状态。
//
// ROS 2 消息是完整帧，不是一个可独立写的寄存器：写 linear.x 必须同时带上
// linear.y/z 与 angular.*，否则发布出去的 Twists 缺字段。因此驱动维护一份
// “上一帧”作为合并基座，单点写入只改其中一个字段，然后整帧 publish。
type controlRuntime struct {
	sess *session
	cfg  *ControlConfig

	mu     sync.Mutex
	frame  map[string]any
	safe   map[string]any
	closed bool
	timer  *time.Timer
	// armGen 看门狗代次：每次 armLocked 自增。定时器回调携带自己的代次，
	// 只有与当前代次一致才会发布 —— 否则说明期间又有新写请求或已关闭，
	// 这个迟到的回调必须作废（见 fire）。
	armGen  uint64
	limiter *rateLimiter
}

func newControlRuntime(sess *session, cfg *ControlConfig) (*controlRuntime, error) {
	frame, err := decodeFrame(cfg.Template, "controlTemplate")
	if err != nil {
		return nil, err
	}
	if frame == nil {
		frame = map[string]any{}
		logf("控制 topic %s 未配置 controlTemplate，将发送可能缺字段的报文", cfg.Topic)
	}
	var safe map[string]any
	if len(bytes.TrimSpace(cfg.SafeFrame)) > 0 && string(bytes.TrimSpace(cfg.SafeFrame)) != "null" {
		safe, err = decodeFrame(cfg.SafeFrame, "controlSafeFrame")
		if err != nil {
			return nil, err
		}
	}
	if safe == nil {
		safe = cloneJSON(frame).(map[string]any)
	}
	return &controlRuntime{
		sess:    sess,
		cfg:     cfg,
		frame:   frame,
		safe:    safe,
		limiter: newRateLimiter(),
	}, nil
}

func decodeFrame(raw json.RawMessage, field string) (map[string]any, error) {
	return parseObjectRaw(raw, field)
}

func (c *controlRuntime) start() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armLocked()
}

func (c *controlRuntime) stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
}

// armLocked 重新开始看门狗倒计时。调用方持有 c.mu。
//
// 已触发的定时器无法 Stop 回来（Stop 返回 false），因此不能只靠 Stop：每个
// 定时器带上自己的代次，fire 里核对代次，只有仍是最新一次装填的回调才有效。
func (c *controlRuntime) armLocked() {
	if c.closed || c.cfg.WatchdogMS <= 0 {
		return
	}
	if c.timer != nil {
		c.timer.Stop()
	}
	c.armGen++
	gen := c.armGen
	d := time.Duration(c.cfg.WatchdogMS) * time.Millisecond
	c.timer = time.AfterFunc(d, func() { c.fire(gen) })
}

// fire 看门狗超时：发布一次安全帧后停止计时，直到下一次写请求重新装填。
// 持续重发安全帧对 cmd_vel 类 topic 是一种“死锁保持”，但对关节伺服等
// 周期性指令反而是噪声，因此只发一次。
//
// gen 与本定时器被装填时的代次一致才执行；不一致说明期间已经有更晚的
// armLocked（新的写请求）或已关闭，本次回调作废 —— 既不会覆盖新装的定时器，
// 也不会在刚写入之后误发安全帧。
//
// 安全帧就是设备此刻持有的帧，因此合并基座必须同步更新；否则看门狗把设备
// 打到安全态之后，下一次单点写入会以安全态之前的旧帧为基座，把其它字段的
// 旧值一并复活（例如急停后只写 linear.x 却恢复了旧的 angular.z）。
//
// publish 在锁内执行，与 writeControlTopic 的“持锁发布”保持同一顺序：
// 若克隆完安全帧就释放锁，一条并发的写命令可能先发布成功、安全帧随后才
// 落到链路上，把已确认的新命令覆盖回安全态。
func (c *controlRuntime) fire(gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || gen != c.armGen {
		return
	}
	c.timer = nil
	c.armGen++ // 本次已消费，同代迟到的回调不会重复发布
	frame := cloneJSON(c.safe).(map[string]any)
	c.frame = frame

	if err := c.sess.cli.publish(c.cfg.Topic, c.cfg.Type, c.cfg.QoS, frame); err != nil {
		if c.limiter.allow("watchdog", time.Minute) {
			logf("控制看门狗发布安全帧失败: %v", err)
		}
	}
}

// serviceWrite 一条指向控制服务的写请求：点位下标 + 已解析的服务地址。
type serviceWrite struct {
	index int
	addr  serviceAddress
}

// Write 实现 driver.Writer，支持两种互不冲突的上行通道：
//
//   - topic 控制帧（controlTopic）：地址 topic#field.path，单点写入合并进
//     controlTemplate 后整帧 publish；
//   - 控制服务（controlServices）：地址 service:/服务名[#参数路径]，合并
//     参数后调用一次 ROS 2 Service，适合同步应答的一次性命令。
//
// 单点失败进 WriteResult；只有链路级失败（断链、服务调用超时）返回 error，
// 调用方会把整批视为“状态未知”。与 driver.Writer 的契约一致。
func (d *Driver) Write(reqs []driver.WriteRequest) ([]driver.WriteResult, error) {
	results := make([]driver.WriteResult, len(reqs))
	for i := range reqs {
		results[i] = driver.WriteResult{DeviceAddressID: reqs[i].DeviceAddressID}
	}

	s := d.current()
	if s == nil || (s.ctrl == nil && len(s.services) == 0 && s.act == nil) {
		for i := range results {
			results[i].Code = driver.WriteCodeUnsupported
			results[i].Message = "该设备未配置控制 topic、控制服务或 action"
		}
		return results, nil
	}
	if !s.cli.isConnected() {
		return nil, fmt.Errorf("%w: %s", errNotConnected, s.cli.errString())
	}

	var topicIdx []int
	var actionIdx []int
	groups := make(map[string][]serviceWrite)
	for i := range reqs {
		req := &reqs[i]
		if isActionAddress(req.Name) {
			actionIdx = append(actionIdx, i)
			continue
		}
		if !isServiceAddress(req.Name) {
			topicIdx = append(topicIdx, i)
			continue
		}
		addr, err := parseServiceAddress(req.Name)
		if err != nil {
			results[i].Code = driver.WriteCodeBadAddress
			results[i].Message = err.Error()
			continue
		}
		if _, ok := s.services[addr.Service]; !ok {
			results[i].Code = driver.WriteCodeBadAddress
			results[i].Message = fmt.Sprintf("控制服务 %s 未配置", addr.Service)
			continue
		}
		groups[addr.Service] = append(groups[addr.Service], serviceWrite{index: i, addr: addr})
	}

	if len(topicIdx) > 0 {
		if s.ctrl == nil {
			for _, i := range topicIdx {
				results[i].Code = driver.WriteCodeBadAddress
				results[i].Message = "该设备未配置控制 topic"
			}
		} else if err := writeControlTopic(s.ctrl, reqs, topicIdx, results); err != nil {
			return nil, err
		}
	}

	if len(groups) > 0 {
		names := make([]string, 0, len(groups))
		for name := range groups {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if err := writeService(s, s.services[name], reqs, groups[name], results); err != nil {
				return nil, err
			}
		}
	}

	if len(actionIdx) > 0 {
		if err := writeActions(s, reqs, actionIdx, results); err != nil {
			return nil, err
		}
	}
	return results, nil
}

// writeControlTopic 执行一组指向控制 topic 的写请求。
func writeControlTopic(ctrl *controlRuntime, reqs []driver.WriteRequest, idx []int, results []driver.WriteResult) error {
	ctrl.mu.Lock()
	defer ctrl.mu.Unlock()

	frame, _ := cloneJSON(ctrl.frame).(map[string]any)
	changed := false
	for _, i := range idx {
		req := &reqs[i]

		addr, err := ParseAddress(req.Name)
		if err != nil || addr.Topic != ctrl.cfg.Topic {
			results[i].Code = driver.WriteCodeBadAddress
			results[i].Message = fmt.Sprintf("地址必须属于控制 topic %s", ctrl.cfg.Topic)
			continue
		}
		val, ok := coerceValue(req.Value, req.DataType)
		if !ok {
			results[i].Code = driver.WriteCodeBadValue
			results[i].Message = "值无法按点位类型解析"
			continue
		}
		if !addr.Set(frame, val) {
			results[i].Code = driver.WriteCodeBadAddress
			results[i].Message = "字段路径无法写入控制帧"
			continue
		}
		results[i].Code = driver.WriteCodeOK
		results[i].Value = req.Value
		changed = true
	}

	if !changed {
		return nil
	}

	if err := ctrl.sess.cli.publish(ctrl.cfg.Topic, ctrl.cfg.Type, ctrl.cfg.QoS, frame); err != nil {
		return fmt.Errorf("ros2: 发布控制帧失败: %w", err)
	}
	ctrl.frame = frame
	ctrl.armLocked()
	return nil
}
