// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// 本文件把内部的 Action 编排暴露成 SDK 一等的 driver.Actioner：
// 网关任务引擎可以直接提交 goal、按 goal id 查询状态、取消指定 goal，
// 不再需要把动作伪装成"写一个 action 点位"。
//
// 点位形态（action:/名称#字段）仍然保留：它适合人工在控制台试跑与把状态
// 采集进时序库；两条路径共用同一个 actionRuntime 与 goal 注册表，因此
// 通过点位提交的 goal 也能被 ActionStatus 查询到，反之亦然。

var _ driver.Actioner = (*Driver)(nil)

// SendAction 提交一个 goal，只等 Action Server 的接受/拒绝。
//
// GoalJSON 非空时作为**完整 goal 消息**下发（不与环境里配置的 goalTemplate
// 合并）；为空时使用 goalTemplate。原因：goal 消息里数组/嵌套对象的合并
// 语义没有唯一解，把"模板 + 覆盖"留成隐式行为，远比要求调用方给出完整
// 消息更容易产生"看起来对、实际少字段"的作业。
//
// 链路级失败时仍然返回已生成的 GoalID（见 driver.ActionHandle.GoalID），
// 驱动会把该 goal 保留为 UNKNOWN 供后续查询/取消。
func (d *Driver) SendAction(req driver.ActionRequest) (driver.ActionHandle, error) {
	handle := driver.ActionHandle{Name: strings.TrimSpace(req.Name)}

	s := d.current()
	if s == nil {
		return handle, errNotConnected
	}
	if !s.cli.isConnected() {
		return handle, fmt.Errorf("%w: %s", errNotConnected, s.cli.errString())
	}
	if s.act == nil {
		handle.Message = "该设备未配置 action"
		return handle, nil
	}

	cfg, ok := s.act.actions[handle.Name]
	if !ok {
		handle.Message = fmt.Sprintf("action %s 未配置", handle.Name)
		return handle, nil
	}

	goal, err := goalFromRequest(cfg, req.GoalJSON)
	if err != nil {
		// 输入错误是**已知失败**，不进 error：调用方据此把任务判失败，
		// 而不是当成"是否到达设备未知"去重试。
		handle.Message = err.Error()
		return handle, nil
	}

	uuid, err := s.act.dispatchGoal(cfg, goal)
	if err != nil {
		if errors.Is(err, errActionBusy) || errors.Is(err, errActionRejected) {
			handle.Message = err.Error()
			return handle, nil
		}
		// 链路失败：goal 可能已经到达设备。把驱动生成的 goal 标识交还给
		// 调用方，让它还能 ActionStatus/CancelAction，而不是永远丢失。
		handle.GoalID = uuid
		handle.Message = err.Error()
		handle.UpdatedAtMS = time.Now().UnixMilli()
		return handle, err
	}
	handle.GoalID = uuid
	handle.Accepted = true
	handle.UpdatedAtMS = time.Now().UnixMilli()
	return handle, nil
}

// goalFromRequest 把 ActionRequest 解析成 goal 对象。
func goalFromRequest(cfg ActionConfig, raw string) (map[string]any, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		goal, _ := cloneJSON(cfg.GoalTemplate).(map[string]any)
		if goal == nil {
			goal = map[string]any{}
		}
		return goal, nil
	}
	var goal map[string]any
	if err := json.Unmarshal([]byte(raw), &goal); err != nil || goal == nil {
		return nil, fmt.Errorf("goal 必须是 JSON 对象: %v", err)
	}
	return goal, nil
}

// CancelAction 取消一个指定的 goal。
//
// 幂等：goal 已结束、从未存在或 GoalID 为空时返回 nil。只有链路级失败或
// Action Server 明确拒绝才返回 error。
func (d *Driver) CancelAction(ref driver.ActionRef) error {
	s := d.current()
	if s == nil {
		return errNotConnected
	}
	if !s.cli.isConnected() {
		return fmt.Errorf("%w: %s", errNotConnected, s.cli.errString())
	}
	if s.act == nil {
		return nil
	}
	return s.act.cancelGoalByID(strings.TrimSpace(ref.Name), strings.TrimSpace(ref.GoalID))
}

// ActionStatus 查询一批 goal 的当前状态。
//
// 结果与 refs 等长同序；不认识的 goal 填 UNKNOWN。只有链路级失败返回 error。
func (d *Driver) ActionStatus(refs []driver.ActionRef) ([]driver.ActionStatus, error) {
	s := d.current()
	if s == nil {
		return nil, errNotConnected
	}
	if !s.cli.isConnected() {
		return nil, fmt.Errorf("%w: %s", errNotConnected, s.cli.errString())
	}

	out := make([]driver.ActionStatus, len(refs))
	if s.act == nil {
		for i, ref := range refs {
			out[i] = driver.ActionStatus{Name: ref.Name, GoalID: ref.GoalID, State: driver.ActionStateUnknown}
		}
		return out, nil
	}
	for i, ref := range refs {
		out[i] = s.act.status(strings.TrimSpace(ref.Name), strings.TrimSpace(ref.GoalID))
	}
	return out, nil
}

// status 渲染一个 goal 的对外状态。调用方不持有 a.mu。
func (a *actionRuntime) status(name, goalID string) driver.ActionStatus {
	out := driver.ActionStatus{Name: name, GoalID: goalID, State: driver.ActionStateUnknown}
	if goalID == "" {
		return out
	}

	a.mu.Lock()
	g := a.goals[goalID]
	if g == nil {
		a.mu.Unlock()
		return out
	}
	out.Name = g.action
	out.State = g.state
	out.Message = g.errMsg
	// 终态已到但 get_result 还没回来：告诉任务引擎再等一轮，别把这次
	// 的空 ResultJSON 当成最终结果。
	out.ResultPending = isDeviceTerminalActionState(g.state) && !g.resultSettled
	if !g.stateAt.IsZero() {
		out.UpdatedAtMS = g.stateAt.UnixMilli()
	} else if !g.acceptedAt.IsZero() {
		out.UpdatedAtMS = g.acceptedAt.UnixMilli()
	}
	feedback := g.feedback
	result := g.result
	a.mu.Unlock()

	if feedback != nil {
		if b, err := json.Marshal(feedback); err == nil {
			out.FeedbackJSON = string(b)
		}
	}
	if result != nil {
		if b, err := json.Marshal(result); err == nil {
			out.ResultJSON = string(b)
		}
	}
	return out
}

// cancelGoalByID 取消指定 goal。Actioner 契约要求 goalID 定位唯一 goal：
// goalID 为空、goal 已结束或不存在时都幂等返回 nil。
//
// rosbridge 原生 cancel_action_goal 只能按该连接上的 send_action_goal id
// 取消，因此本地注册表丢失（插件重启/保留期过期）时无法再定位设备侧 goal，
// 只能按幂等成功处理。点位路径 action:/name#_cancel 不走这里，它按 action
// 名取消 active goal（见 cancelGoal）。
func (a *actionRuntime) cancelGoalByID(name, goalID string) error {
	if goalID == "" {
		return nil
	}

	a.mu.Lock()
	g := a.goals[goalID]
	a.mu.Unlock()
	if g == nil {
		return nil
	}
	if _, ok := a.actions[g.action]; !ok {
		return nil
	}
	return a.requestCancel(g)
}
