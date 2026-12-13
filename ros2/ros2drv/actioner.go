// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"context"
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
	ts := g.acceptedAt
	if !g.terminalAt.IsZero() {
		ts = g.terminalAt
	}
	if !ts.IsZero() {
		out.UpdatedAtMS = ts.UnixMilli()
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

// cancelGoalByID 取消指定 goal；name 用于校验与日志，goalID 为空时回退到
// 该 action 当前 active goal（兼容只写 action:/name#_cancel 的旧路径）。
func (a *actionRuntime) cancelGoalByID(name, goalID string) error {
	if goalID == "" {
		if name != "" {
			return a.cancelGoal(name)
		}
		return nil
	}

	a.mu.Lock()
	g := a.goals[goalID]
	if g == nil {
		a.mu.Unlock()
		return nil // 已过期或插件重启丢失：幂等成功
	}
	if isTerminalActionState(g.state) {
		a.mu.Unlock()
		return nil
	}
	action := g.action
	a.mu.Unlock()

	cfg, ok := a.actions[action]
	if !ok {
		return nil
	}
	return a.cancelUUID(cfg, goalID)
}

// cancelUUID 对指定 uuid 调用 cancel_goal。错误语义与 cancelGoal 一致。
func (a *actionRuntime) cancelUUID(cfg ActionConfig, uuid string) error {
	ctx, cancel := context.WithTimeout(context.Background(), actionCancelTimeout)
	defer cancel()
	values, err := a.sess.cli.callService(ctx, cfg.Name+"/_action/cancel_goal", map[string]any{
		"goal_info": map[string]any{"goal_id": map[string]any{"uuid": uuid}},
	})
	if err != nil {
		if errors.Is(err, errServiceRejected) {
			return fmt.Errorf("%w: %v", errActionRejected, err)
		}
		return err
	}
	code := 0
	if m, ok := values.(map[string]any); ok {
		if c, ok := numberInt(m["return_code"]); ok {
			code = c
		}
	}
	switch code {
	case 0: // ERROR_NONE
		a.mu.Lock()
		if g := a.goals[uuid]; g != nil && !isTerminalActionState(g.state) {
			g.state = actionStateCanceling
		}
		a.mu.Unlock()
		return nil
	case 3: // ERROR_GOAL_TERMINATED：已经结束，无需取消
		return nil
	default:
		return fmt.Errorf("%w: cancel_goal return_code=%d", errActionRejected, code)
	}
}
