// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

func TestParseActionConfig(t *testing.T) {
	raw := `[
	  {"name":"/pick_place","type":"my_robot/PickPlace",
	   "goalTemplate":{"target":{"x":0}},
	   "resultTimeoutMs":60000,"feedbackThrottleMs":100,"singleFlight":false}
	]`
	acts, err := parseActions(json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) != 1 {
		t.Fatalf("解析出 %d 个 action", len(acts))
	}
	a := acts[0]
	if a.Name != "/pick_place" {
		t.Errorf("name = %q", a.Name)
	}
	if a.Type != "my_robot/action/PickPlace" {
		t.Errorf("type = %q，应补全为 pkg/action/Name", a.Type)
	}
	if a.ResultTimeoutMS != 60000 || a.FeedbackThrottleMS != 100 {
		t.Errorf("timeouts = %d/%d", a.ResultTimeoutMS, a.FeedbackThrottleMS)
	}
	if a.SingleFlight {
		t.Error("singleFlight=false 应保留")
	}
	if a.GoalTemplate == nil || a.GoalTemplate["target"] == nil {
		t.Errorf("goalTemplate 丢失: %+v", a.GoalTemplate)
	}

	// 默认 singleFlight=true。
	acts, err = parseActions(json.RawMessage(`[{"name":"/x"}]`))
	if err != nil {
		t.Fatal(err)
	}
	if !acts[0].SingleFlight {
		t.Error("singleFlight 默认应为 true")
	}

	// 表单 textarea 提交的是字符串包起来的同一形状。
	acts, err = parseActions(json.RawMessage(`"[{\"name\":\"/y\"}]"`))
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) != 1 || acts[0].Name != "/y" {
		t.Errorf("字符串形态解析失败: %+v", acts)
	}
}

func TestParseActionConfigRejectsBadNames(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"缺前导斜杠", `[{"name":"pick_place"}]`},
		{"误填内部接口", `[{"name":"/pick_place/_action/send_goal"}]`},
		{"空名字", `[{"name":""}]`},
		{"负超时", `[{"name":"/x","resultTimeoutMs":-1}]`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := parseActions(json.RawMessage(c.raw)); err == nil {
				t.Fatalf("%s 应报错", c.raw)
			}
		})
	}
}

func TestParseActionAddress(t *testing.T) {
	cases := []struct {
		raw     string
		action  string
		key     string
		hasPath bool
		wantErr bool
	}{
		{"action:/pick_place", "/pick_place", "", false, false},
		{"action:/pick_place#target.x", "/pick_place", "", true, false},
		{"action:/pick_place#_state", "/pick_place", actionKeyState, true, false},
		{"action:/pick_place#_result.ok", "/pick_place", actionKeyResult, true, false},
		{"action:/pick_place#_cancel", "/pick_place", actionKeyCancel, true, false},
		{"action:/pick_place#_bogus", "", "", true, true},
		{"action:/pick_place#_state.x", "", "", true, true},
		{"action:/pick_place/_action/send_goal", "", "", false, true},
		{"service:/emergency_stop", "", "", false, true},
	}
	for _, c := range cases {
		t.Run(c.raw, func(t *testing.T) {
			addr, err := parseActionAddress(c.raw)
			if c.wantErr {
				if err == nil {
					t.Fatal("应报错")
				}
				return
			}
			if err != nil {
				t.Fatalf("解析失败: %v", err)
			}
			if addr.Action != c.action || addr.Key != c.key || addr.HasPath != c.hasPath {
				t.Errorf("解析 = %+v", addr)
			}
		})
	}
}

func actionTestConfig(t *testing.T, url string, timeoutMS int) string {
	t.Helper()
	return ros2Config(t, url, map[string]any{
		"actions": []any{map[string]any{
			"name":            "/pick_place",
			"type":            "my_robot/action/PickPlace",
			"goalTemplate":    map[string]any{"target": map[string]any{"x": 0, "y": 0}},
			"resultTimeoutMs": timeoutMS,
		}},
	}, "/joint_states")
}

// waitActionValue 轮询一个 action 点位，直到质量好且值等于 want。
func waitActionValue(t *testing.T, d driver.Driver, name, dataType, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var last driver.ReadResult
	for time.Now().Before(deadline) {
		rs, err := d.Read([]driver.DeviceAddress{{ID: "a", Name: name, DataType: dataType}})
		if err == nil && len(rs) == 1 {
			last = rs[0]
			if rs[0].Quality == driver.QualityGood && rs[0].Value == want {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待 %s == %q 超时，最后结果 = %+v", name, want, last)
}

func sendGoal(t *testing.T, d *Driver) driver.WriteResult {
	t.Helper()
	rs, err := d.Write([]driver.WriteRequest{{
		DeviceAddressID: "p1",
		Name:            "action:/pick_place#target.x",
		DataType:        "float64",
		Value:           "1.5",
	}})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if len(rs) != 1 {
		t.Fatalf("写结果数 = %d", len(rs))
	}
	return rs[0]
}

// TestActionLifecycle 覆盖 send_goal → status/feedback → get_result 全链路。
func TestActionLifecycle(t *testing.T) {
	fb, url := newFakeBridge(t)
	fb.setService("/pick_place/_action/send_goal", map[string]any{"accepted": true})
	fb.setService("/pick_place/_action/get_result", map[string]any{
		"status": map[string]any{"status": float64(4)},
		"result": map[string]any{"gripped": true, "code": float64(7)},
	})

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 5000)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if r := sendGoal(t, d); r.Code != driver.WriteCodeOK {
		t.Fatalf("send_goal 写结果 = %+v", r)
	}

	op := fb.waitOp(t, "call_service")
	if op["service"] != "/pick_place/_action/send_goal" {
		t.Fatalf("调用的是 %v", op["service"])
	}
	args, _ := op["args"].(map[string]any)
	goal, _ := args["goal"].(map[string]any)
	target, _ := goal["target"].(map[string]any)
	if x, _ := target["x"].(float64); x != 1.5 {
		t.Errorf("goal.target.x = %v，应合并为 1.5", target["x"])
	}
	if y, _ := target["y"].(float64); y != 0 {
		t.Errorf("goal.target.y = %v，模板字段应保留", target["y"])
	}
	uuid, _ := args["goal_id"].(map[string]any)["uuid"].(string)
	if uuid == "" {
		t.Fatal("goal_id.uuid 为空")
	}

	waitActionValue(t, d, "action:/pick_place#_state", "string", actionStateAccepted)

	fb.publish("/pick_place/_action/status", map[string]any{
		"status_list": []any{map[string]any{
			"goal_info": map[string]any{"goal_id": map[string]any{"uuid": uuid}},
			"status":    float64(2),
		}},
	})
	waitActionValue(t, d, "action:/pick_place#_state", "string", actionStateExecuting)

	fb.publish("/pick_place/_action/feedback", map[string]any{
		"goal_id":  map[string]any{"uuid": uuid},
		"feedback": map[string]any{"progress": 0.5},
	})
	waitActionValue(t, d, "action:/pick_place#_progress.progress", "float64", "0.5")

	fb.publish("/pick_place/_action/status", map[string]any{
		"status_list": []any{map[string]any{
			"goal_info": map[string]any{"goal_id": map[string]any{"uuid": uuid}},
			"status":    float64(4),
		}},
	})
	waitActionValue(t, d, "action:/pick_place#_state", "string", actionStateSucceeded)

	// 终态后驱动异步调用 get_result。
	waitActionValue(t, d, "action:/pick_place#_result.gripped", "bool", "true")
	waitActionValue(t, d, "action:/pick_place#_result.code", "float64", "7")
}

func TestActionSingleFlight(t *testing.T) {
	fb, url := newFakeBridge(t)
	fb.setService("/pick_place/_action/send_goal", map[string]any{"accepted": true})

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 0)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if r := sendGoal(t, d); r.Code != driver.WriteCodeOK {
		t.Fatalf("第一个 goal 应成功: %+v", r)
	}
	fb.waitOp(t, "call_service")

	if r := sendGoal(t, d); r.Code != driver.WriteCodeRejected {
		t.Errorf("singleFlight 下第二个 goal 应被拒绝，实际 %+v", r)
	}
}

func TestActionRejectedWhenServerDeclines(t *testing.T) {
	fb, url := newFakeBridge(t)
	// accepted=false 表示 Action Server 拒绝该 goal。
	fb.setService("/pick_place/_action/send_goal", map[string]any{"accepted": false})

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 0)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if r := sendGoal(t, d); r.Code != driver.WriteCodeRejected {
		t.Errorf("accepted=false 应映射为拒绝: %+v", r)
	}
	// 被拒绝的 goal 不能占住 singleFlight 槽位。
	if r := sendGoal(t, d); r.Code != driver.WriteCodeRejected {
		t.Errorf("第二次仍应是服务端拒绝，而不是 action 正忙: %+v", r)
	}
}

func TestActionTimeout(t *testing.T) {
	fb, url := newFakeBridge(t)
	fb.setService("/pick_place/_action/send_goal", map[string]any{"accepted": true})

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 60)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if r := sendGoal(t, d); r.Code != driver.WriteCodeOK {
		t.Fatalf("goal 应被接受: %+v", r)
	}
	fb.waitOp(t, "call_service")

	waitActionValue(t, d, "action:/pick_place#_state", "string", actionStateTimeout)
}

func TestActionCancel(t *testing.T) {
	fb, url := newFakeBridge(t)
	fb.setService("/pick_place/_action/send_goal", map[string]any{"accepted": true})
	fb.setService("/pick_place/_action/cancel_goal", map[string]any{"return_code": float64(0)})

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 0)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if r := sendGoal(t, d); r.Code != driver.WriteCodeOK {
		t.Fatalf("goal 应被接受: %+v", r)
	}
	fb.waitOp(t, "call_service") // send_goal

	rs, err := d.Write([]driver.WriteRequest{{
		DeviceAddressID: "c1",
		Name:            "action:/pick_place#_cancel",
		DataType:        "string",
		Value:           "1",
	}})
	if err != nil {
		t.Fatalf("cancel Write: %v", err)
	}
	if rs[0].Code != driver.WriteCodeOK {
		t.Fatalf("cancel 写结果 = %+v", rs[0])
	}
	waitActionValue(t, d, "action:/pick_place#_state", "string", actionStateCanceling)
}
