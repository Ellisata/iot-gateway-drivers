// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"strings"
	"testing"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

func TestSendActionUsesExplicitGoal(t *testing.T) {
	fb, url := newFakeBridge(t)

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 0)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	handle, err := d.SendAction(driver.ActionRequest{
		Name:     "/pick_place",
		GoalJSON: `{"target":{"x":2.5,"y":3.5},"speed":1}`,
	})
	if err != nil {
		t.Fatalf("SendAction: %v", err)
	}
	if !handle.Accepted || handle.GoalID == "" {
		t.Fatalf("handle = %+v", handle)
	}

	op := fb.waitOp(t, "send_action_goal")
	if op["action"] != "/pick_place" {
		t.Errorf("action = %v", op["action"])
	}
	if op["action_type"] != "my_robot/action/PickPlace" {
		t.Errorf("action_type = %v，应使用配置里补全后的类型", op["action_type"])
	}
	if id, _ := op["id"].(string); id != handle.GoalID {
		t.Errorf("handle.GoalID = %q，请求里的 id = %q", handle.GoalID, id)
	}
	goal, _ := op["args"].(map[string]any)
	target, _ := goal["target"].(map[string]any)
	if x, _ := target["x"].(float64); x != 2.5 {
		t.Errorf("goal.target.x = %v，显式 goal 应整体替换模板", target["x"])
	}
	if _, ok := goal["speed"]; !ok {
		t.Error("goal 额外字段丢失")
	}
}

func TestSendActionUsesTemplateWhenGoalEmpty(t *testing.T) {
	fb, url := newFakeBridge(t)

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 0)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if _, err := d.SendAction(driver.ActionRequest{Name: "/pick_place"}); err != nil {
		t.Fatalf("SendAction: %v", err)
	}
	op := fb.waitOp(t, "send_action_goal")
	goal, _ := op["args"].(map[string]any)
	target, _ := goal["target"].(map[string]any)
	if y, _ := target["y"].(float64); y != 0 {
		t.Errorf("空 goal 应使用模板，target.y = %v", target["y"])
	}
}

func TestSendActionRejectsUnknownActionAndBadGoal(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 0)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	h, err := d.SendAction(driver.ActionRequest{Name: "/not_configured"})
	if err != nil {
		t.Fatalf("未配置的 action 是已知失败，不应返回 error: %v", err)
	}
	if h.Accepted || h.Message == "" {
		t.Fatalf("handle = %+v", h)
	}

	h, err = d.SendAction(driver.ActionRequest{Name: "/pick_place", GoalJSON: `[1,2]`})
	if err != nil {
		t.Fatalf("非法 goal 是已知失败，不应返回 error: %v", err)
	}
	if h.Accepted || h.Message == "" {
		t.Fatalf("handle = %+v", h)
	}
	_ = fb
}

// Action Server 拒绝（rosbridge 回 action_result result=false）时，提交是
// 已知失败：返回 Accepted=false 与原因，不占用 singleFlight 槽位。
func TestSendActionRejectedByActionServer(t *testing.T) {
	fb, url := newFakeBridge(t)
	fb.setAutoReject("Action goal was rejected")

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 0)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	h, err := d.SendAction(driver.ActionRequest{Name: "/pick_place"})
	if err != nil {
		t.Fatalf("设备侧拒绝是已知失败，不应返回 error: %v", err)
	}
	if h.Accepted || !strings.Contains(h.Message, "Action goal was rejected") {
		t.Fatalf("handle = %+v", h)
	}

	// 被拒绝的 goal 必须释放槽位：第二次仍是服务端拒绝，而不是"正忙"。
	h, err = d.SendAction(driver.ActionRequest{Name: "/pick_place"})
	if err != nil || h.Accepted {
		t.Fatalf("第二次 handle = %+v, %v", h, err)
	}
	if strings.Contains(h.Message, "正忙") {
		t.Fatalf("被拒绝的 goal 不应占住槽位: %+v", h)
	}
}

// rosbridge 对 send_action_goal 毫无回音时按"提交结果未知"处理：返回 goalID
// 以便后续查询/取消，状态为 UNKNOWN。
func TestSendActionUncertainWhenNoEvidence(t *testing.T) {
	old := actionSendTimeout
	actionSendTimeout = 100 * time.Millisecond
	t.Cleanup(func() { actionSendTimeout = old })

	fb, url := newFakeBridge(t)
	fb.setAutoSilent()

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 0)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	h, err := d.SendAction(driver.ActionRequest{Name: "/pick_place"})
	if err == nil {
		t.Fatal("没有任何接受证据时应返回链路级未知")
	}
	if h.GoalID == "" || h.Accepted {
		t.Fatalf("handle = %+v", h)
	}
	waitActionValue(t, d, "action:/pick_place#_state", "string", actionStateUnknown)
}

func TestActionStatusAndCancelByGoalID(t *testing.T) {
	fb, url := newFakeBridge(t)

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 0)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	h, err := d.SendAction(driver.ActionRequest{Name: "/pick_place"})
	if err != nil || !h.Accepted {
		t.Fatalf("SendAction = %+v, %v", h, err)
	}
	fb.waitOp(t, "send_action_goal")

	// 未知 goal 返回 UNKNOWN，且结果与请求等长同序。
	statuses, err := d.ActionStatus([]driver.ActionRef{
		{Name: "/pick_place", GoalID: h.GoalID},
		{Name: "/pick_place", GoalID: "missing"},
	})
	if err != nil {
		t.Fatalf("ActionStatus: %v", err)
	}
	if len(statuses) != 2 {
		t.Fatalf("状态数 = %d", len(statuses))
	}
	if statuses[0].State != driver.ActionStateAccepted {
		t.Errorf("状态[0] = %+v", statuses[0])
	}
	if statuses[1].State != driver.ActionStateUnknown {
		t.Errorf("未知 goal 应为 UNKNOWN: %+v", statuses[1])
	}

	deviceUUID := fb.goalUUID("/pick_place")
	fb.publishStatus("/pick_place", deviceUUID, 2) // EXECUTING
	fb.publish("/pick_place/_action/feedback", map[string]any{
		"goal_id":  map[string]any{"uuid": deviceUUID},
		"feedback": map[string]any{"progress": 0.75},
	})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		statuses, _ = d.ActionStatus([]driver.ActionRef{{Name: "/pick_place", GoalID: h.GoalID}})
		if len(statuses) == 1 && statuses[0].State == driver.ActionStateExecuting && statuses[0].FeedbackJSON != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if statuses[0].State != driver.ActionStateExecuting || statuses[0].FeedbackJSON == "" {
		t.Fatalf("执行中状态 = %+v", statuses[0])
	}

	if err := d.CancelAction(driver.ActionRef{Name: "/pick_place", GoalID: h.GoalID}); err != nil {
		t.Fatalf("CancelAction: %v", err)
	}
	op := fb.waitOp(t, "cancel_action_goal")
	if op["action"] != "/pick_place" {
		t.Fatalf("取消的 action = %v", op["action"])
	}
	if id, _ := op["id"].(string); id != h.GoalID {
		t.Errorf("取消的 id = %q，期望 %q", id, h.GoalID)
	}
	waitActionValue(t, d, "action:/pick_place#_state", "string", actionStateCanceling)

	// 已结束/未知 goal 的取消是幂等成功。
	if err := d.CancelAction(driver.ActionRef{Name: "/pick_place", GoalID: "missing"}); err != nil {
		t.Errorf("未知 goal 取消应幂等成功: %v", err)
	}
}

// 驱动本地 resultTimeout 触发后，设备侧可能还在执行：goal 必须仍可取消，
// 且后续真实终态不能被 TIMEOUT 冻结。
func TestActionTimeoutKeepsGoalCancellable(t *testing.T) {
	fb, url := newFakeBridge(t)

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 50)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	h, err := d.SendAction(driver.ActionRequest{Name: "/pick_place"})
	if err != nil || !h.Accepted {
		t.Fatalf("SendAction = %+v, %v", h, err)
	}
	fb.waitOp(t, "send_action_goal")

	waitActionValue(t, d, "action:/pick_place#_state", "string", actionStateTimeout)

	if err := d.CancelAction(driver.ActionRef{Name: "/pick_place", GoalID: h.GoalID}); err != nil {
		t.Fatalf("超时后取消: %v", err)
	}
	op := fb.waitOp(t, "cancel_action_goal")
	if id, _ := op["id"].(string); id != h.GoalID {
		t.Errorf("超时后取消的 id = %q，期望 %q", id, h.GoalID)
	}

	fb.finishAction("/pick_place", 5, nil) // CANCELED
	waitActionValue(t, d, "action:/pick_place#_state", "string", actionStateCanceled)
}

// 本地注册表丢失（例如插件重启）后，原生 API 无法按 UUID 取消，按幂等成功处理。
func TestCancelUnknownGoalIDIsIdempotent(t *testing.T) {
	fb, url := newFakeBridge(t)

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 0)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if _, err := d.SendAction(driver.ActionRequest{Name: "/pick_place"}); err != nil {
		t.Fatalf("SendAction: %v", err)
	}
	fb.waitOp(t, "send_action_goal")

	if err := d.CancelAction(driver.ActionRef{Name: "/pick_place", GoalID: "missing"}); err != nil {
		t.Errorf("注册表里没有的 goal 应幂等成功: %v", err)
	}
}

// GoalID 为空的取消按契约直接返回 nil，不回退到 active goal。
func TestCancelEmptyGoalIDReturnsNil(t *testing.T) {
	fb, url := newFakeBridge(t)

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 0)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if _, err := d.SendAction(driver.ActionRequest{Name: "/pick_place"}); err != nil {
		t.Fatalf("SendAction: %v", err)
	}
	fb.waitOp(t, "send_action_goal")

	if err := d.CancelAction(driver.ActionRef{Name: "/pick_place"}); err != nil {
		t.Fatalf("空 GoalID 应幂等返回 nil: %v", err)
	}
}
