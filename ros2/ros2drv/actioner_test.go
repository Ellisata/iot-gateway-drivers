// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"testing"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

func TestSendActionUsesExplicitGoal(t *testing.T) {
	fb, url := newFakeBridge(t)
	fb.setService("/pick_place/_action/send_goal", map[string]any{"accepted": true})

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

	op := fb.waitOp(t, "call_service")
	args, _ := op["args"].(map[string]any)
	goal, _ := args["goal"].(map[string]any)
	target, _ := goal["target"].(map[string]any)
	if x, _ := target["x"].(float64); x != 2.5 {
		t.Errorf("goal.target.x = %v，显式 goal 应整体替换模板", target["x"])
	}
	if _, ok := goal["speed"]; !ok {
		t.Error("goal 额外字段丢失")
	}
	uuid, _ := args["goal_id"].(map[string]any)["uuid"].(string)
	if uuid != handle.GoalID {
		t.Errorf("handle.GoalID = %q，请求里的 uuid = %q", handle.GoalID, uuid)
	}
}

func TestSendActionUsesTemplateWhenGoalEmpty(t *testing.T) {
	fb, url := newFakeBridge(t)
	fb.setService("/pick_place/_action/send_goal", map[string]any{"accepted": true})

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 0)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if _, err := d.SendAction(driver.ActionRequest{Name: "/pick_place"}); err != nil {
		t.Fatalf("SendAction: %v", err)
	}
	op := fb.waitOp(t, "call_service")
	args, _ := op["args"].(map[string]any)
	goal, _ := args["goal"].(map[string]any)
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

func TestActionStatusAndCancelByGoalID(t *testing.T) {
	fb, url := newFakeBridge(t)
	fb.setService("/pick_place/_action/send_goal", map[string]any{"accepted": true})
	fb.setService("/pick_place/_action/get_result", map[string]any{
		"status": map[string]any{"status": float64(4)},
		"result": map[string]any{"gripped": true},
	})
	fb.setService("/pick_place/_action/cancel_goal", map[string]any{"return_code": float64(0)})

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 0)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	h, err := d.SendAction(driver.ActionRequest{Name: "/pick_place"})
	if err != nil || !h.Accepted {
		t.Fatalf("SendAction = %+v, %v", h, err)
	}
	fb.waitOp(t, "call_service")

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

	fb.publish("/pick_place/_action/status", map[string]any{
		"status_list": []any{map[string]any{
			"goal_info": map[string]any{"goal_id": map[string]any{"uuid": h.GoalID}},
			"status":    float64(2),
		}},
	})
	fb.publish("/pick_place/_action/feedback", map[string]any{
		"goal_id":  map[string]any{"uuid": h.GoalID},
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
	op := fb.waitOp(t, "call_service")
	if op["service"] != "/pick_place/_action/cancel_goal" {
		t.Fatalf("取消调用了 %v", op["service"])
	}
	args, _ := op["args"].(map[string]any)
	info, _ := args["goal_info"].(map[string]any)
	uuid, _ := info["goal_id"].(map[string]any)["uuid"].(string)
	if uuid != h.GoalID {
		t.Errorf("取消的 uuid = %q，期望 %q", uuid, h.GoalID)
	}

	// 已结束/未知 goal 的取消是幂等成功。
	if err := d.CancelAction(driver.ActionRef{Name: "/pick_place", GoalID: "missing"}); err != nil {
		t.Errorf("未知 goal 取消应幂等成功: %v", err)
	}
}
