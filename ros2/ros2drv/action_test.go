// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"encoding/json"
	"errors"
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

// TestActionLifecycle 覆盖 send_action_goal → status/feedback → action_result
// 全链路（原生 rosbridge Action API）。
func TestActionLifecycle(t *testing.T) {
	fb, url := newFakeBridge(t)

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 5000)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if r := sendGoal(t, d); r.Code != driver.WriteCodeOK {
		t.Fatalf("send_goal 写结果 = %+v", r)
	}

	op := fb.waitOp(t, "send_action_goal")
	if op["action"] != "/pick_place" || op["action_type"] != "my_robot/action/PickPlace" {
		t.Fatalf("发送的是 %v", op)
	}
	goal, _ := op["args"].(map[string]any)
	target, _ := goal["target"].(map[string]any)
	if x, _ := target["x"].(float64); x != 1.5 {
		t.Errorf("goal.target.x = %v，应合并为 1.5", target["x"])
	}
	if y, _ := target["y"].(float64); y != 0 {
		t.Errorf("goal.target.y = %v，模板字段应保留", target["y"])
	}

	waitActionValue(t, d, "action:/pick_place#_state", "string", actionStateAccepted)

	deviceUUID := fb.goalUUID("/pick_place")
	fb.publishStatus("/pick_place", deviceUUID, 2) // EXECUTING
	waitActionValue(t, d, "action:/pick_place#_state", "string", actionStateExecuting)

	fb.publish("/pick_place/_action/feedback", map[string]any{
		"goal_id":  map[string]any{"uuid": deviceUUID},
		"feedback": map[string]any{"progress": 0.5},
	})
	waitActionValue(t, d, "action:/pick_place#_progress.progress", "float64", "0.5")

	// 原生 action_result 带终态与结果；status 同步到达。
	fb.finishAction("/pick_place", 4, map[string]any{"gripped": true, "code": float64(7)})
	waitActionValue(t, d, "action:/pick_place#_state", "string", actionStateSucceeded)
	waitActionValue(t, d, "action:/pick_place#_result.gripped", "bool", "true")
	waitActionValue(t, d, "action:/pick_place#_result.code", "float64", "7")
}

func TestActionSingleFlight(t *testing.T) {
	fb, url := newFakeBridge(t)

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 0)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if r := sendGoal(t, d); r.Code != driver.WriteCodeOK {
		t.Fatalf("第一个 goal 应成功: %+v", r)
	}
	fb.waitOp(t, "send_action_goal")

	if r := sendGoal(t, d); r.Code != driver.WriteCodeRejected {
		t.Errorf("singleFlight 下第二个 goal 应被拒绝，实际 %+v", r)
	}
}

func TestActionRejectedWhenServerDeclines(t *testing.T) {
	fb, url := newFakeBridge(t)
	// 原生 API 下拒绝由 action_result(result=false) 表达。
	fb.setAutoReject("Action goal was rejected")

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 0)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if r := sendGoal(t, d); r.Code != driver.WriteCodeRejected {
		t.Errorf("result=false 应映射为拒绝: %+v", r)
	}
	// 被拒绝的 goal 不能占住 singleFlight 槽位。
	if r := sendGoal(t, d); r.Code != driver.WriteCodeRejected {
		t.Errorf("第二次仍应是服务端拒绝，而不是 action 正忙: %+v", r)
	}
}

func TestActionTimeout(t *testing.T) {
	fb, url := newFakeBridge(t)

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 60)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if r := sendGoal(t, d); r.Code != driver.WriteCodeOK {
		t.Fatalf("goal 应被接受: %+v", r)
	}
	fb.waitOp(t, "send_action_goal")

	waitActionValue(t, d, "action:/pick_place#_state", "string", actionStateTimeout)
}

func TestActionCancel(t *testing.T) {
	fb, url := newFakeBridge(t)

	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 0)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if r := sendGoal(t, d); r.Code != driver.WriteCodeOK {
		t.Fatalf("goal 应被接受: %+v", r)
	}
	fb.waitOp(t, "send_action_goal")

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
	fb.waitOp(t, "cancel_action_goal")
	waitActionValue(t, d, "action:/pick_place#_state", "string", actionStateCanceling)
}

// 本地 resultTimeout 触发后不能释放 SingleFlight 槽位：设备可能还在执行，
// 后续真实状态（含终态）必须能覆盖 TIMEOUT。
func TestActionTimeoutKeepsActiveForLaterStatus(t *testing.T) {
	cfg := &Config{Actions: []ActionConfig{{Name: "/pick_place", SingleFlight: true, ResultTimeoutMS: 10}}}
	rt := newActionRuntime(nil, cfg)
	now := time.Now()
	g := &actionGoal{
		uuid:       "u1",
		action:     "/pick_place",
		state:      actionStateAccepted,
		stateAt:    now,
		acceptedAt: now,
		deadline:   now.Add(10 * time.Millisecond),
	}
	rt.goals[g.uuid] = g
	rt.active[g.action] = g.uuid
	rt.last[g.action] = g.uuid

	rt.sweep(now.Add(time.Second))
	if g.state != actionStateTimeout {
		t.Fatalf("状态 = %q，期望 TIMEOUT", g.state)
	}
	if rt.active[g.action] != g.uuid {
		t.Fatal("TIMEOUT 后 active 槽位被错误释放，取消路径会失效")
	}

	// 非终态 status 应覆盖本地 TIMEOUT。
	rt.onStatus("/pick_place", map[string]any{"status_list": []any{map[string]any{
		"goal_info": map[string]any{"goal_id": map[string]any{"uuid": g.uuid}},
		"status":    float64(2), // EXECUTING
	}}})
	if g.state != actionStateExecuting {
		t.Fatalf("非终态未覆盖 TIMEOUT: %q", g.state)
	}

	// 终态 status 仍必须生效。resultFetched 置位避免异步等待结果
	// 访问测试里没有的 cli。
	g.resultFetched = true
	rt.onStatus("/pick_place", map[string]any{"status_list": []any{map[string]any{
		"goal_info": map[string]any{"goal_id": map[string]any{"uuid": g.uuid}},
		"status":    float64(4), // SUCCEEDED
	}}})
	if g.state != actionStateSucceeded {
		t.Fatalf("终态未生效: %q", g.state)
	}
	if rt.active[g.action] != "" {
		t.Fatal("设备终态后应释放 active 槽位")
	}
}

// send_goal 结果未知时保留 goal 与 active 槽位，避免设备已接受却被当成失败。
func TestActionUncertainSubmissionRetainsGoal(t *testing.T) {
	cfg := &Config{Actions: []ActionConfig{{Name: "/pick_place", SingleFlight: true}}}
	rt := newActionRuntime(nil, cfg)
	g := &actionGoal{uuid: "u1", action: "/pick_place", state: actionStateAccepted, stateAt: time.Now()}
	rt.goals[g.uuid] = g
	rt.active[g.action] = g.uuid

	rt.markUncertain(g, errors.New("link down"))
	if g.state != actionStateUnknown {
		t.Fatalf("状态 = %q，期望 UNKNOWN", g.state)
	}
	if rt.active[g.action] != g.uuid {
		t.Fatal("结果未知时不应释放 active 槽位")
	}
	if g.deadline.IsZero() {
		t.Fatal("结果未知时应设置观察窗口")
	}

	rt.sweep(time.Now().Add(actionUncertainTimeout + time.Second))
	if g.state != actionStateTimeout {
		t.Fatalf("观察窗口到期后状态 = %q，期望 TIMEOUT", g.state)
	}
	if rt.active[g.action] != g.uuid {
		t.Fatal("观察窗口到期后仍应保留 active，供取消/状态查询使用")
	}
}

// status 报文先于失败的 send_goal 应答到达时，提交其实已有确定结果，
// 不能再用 UNKNOWN 覆盖它。
func TestActionUncertainDoesNotClobberSeenStatus(t *testing.T) {
	cfg := &Config{Actions: []ActionConfig{{Name: "/pick_place"}}}
	rt := newActionRuntime(nil, cfg)
	g := &actionGoal{
		uuid: "u1", action: "/pick_place",
		state: actionStateExecuting, statusSeen: true, stateAt: time.Now(),
	}
	rt.goals[g.uuid] = g
	rt.active[g.action] = g.uuid

	if confirmed := rt.markUncertain(g, errors.New("link down")); !confirmed {
		t.Fatal("已收到 status 时应按确定结果处理")
	}
	if g.state != actionStateExecuting {
		t.Fatalf("状态被覆盖为 %q", g.state)
	}
}

// 终态已到但 get_result 还没完成时，ActionStatus 必须报告 ResultPending，
// 让任务引擎再等一轮而不是把空结果落库。
func TestActionStatusReportsResultPending(t *testing.T) {
	cfg := &Config{Actions: []ActionConfig{{Name: "/pick_place"}}}
	rt := newActionRuntime(nil, cfg)
	now := time.Now()
	g := &actionGoal{
		uuid: "u1", action: "/pick_place",
		state: actionStateSucceeded, stateAt: now, terminalAt: now,
	}
	rt.goals[g.uuid] = g

	st := rt.status("/pick_place", g.uuid)
	if st.State != actionStateSucceeded {
		t.Fatalf("state = %q", st.State)
	}
	if !st.ResultPending {
		t.Fatal("结果未取回时应报告 ResultPending")
	}

	g.resultSettled = true
	st = rt.status("/pick_place", g.uuid)
	if st.ResultPending {
		t.Fatal("结果取回后不应再报告 ResultPending")
	}
}
