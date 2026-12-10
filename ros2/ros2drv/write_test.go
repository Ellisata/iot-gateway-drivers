// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

func controlExtra(watchdogMS int) map[string]any {
	twist := map[string]any{
		"linear":  map[string]any{"x": 0.0, "y": 0.0, "z": 0.0},
		"angular": map[string]any{"x": 0.0, "y": 0.0, "z": 0.0},
	}
	return map[string]any{
		"controlTopic":      "/cmd_vel",
		"controlType":       "geometry_msgs/msg/Twist",
		"controlWatchdogMs": watchdogMS,
		"controlTemplate":   twist,
		"controlSafeFrame":  twist,
	}
}

func TestWriteMergesFullFrame(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	cfg := ros2Config(t, url, controlExtra(0), "/joint_states")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fb.waitOp(t, "subscribe")

	rs, err := d.Write([]driver.WriteRequest{{
		DeviceAddressID: "p1", Name: "/cmd_vel#linear.x", DataType: "float64", Value: "0.5",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !rs[0].OK() || rs[0].Value != "0.5" {
		t.Fatalf("result = %+v", rs[0])
	}

	adv := fb.waitOp(t, "advertise")
	if adv["type"] != "geometry_msgs/msg/Twist" {
		t.Errorf("advertise = %#v", adv)
	}
	pub := fb.waitOp(t, "publish")
	msg, _ := pub["msg"].(map[string]any)
	linear, _ := msg["linear"].(map[string]any)
	angular, _ := msg["angular"].(map[string]any)
	if linear["x"] != 0.5 || linear["y"] != 0.0 || angular["z"] != 0.0 {
		t.Errorf("控制帧没有保留模板字段: %#v", msg)
	}

	// 第二次写另一个字段：广告不应重发，上一帧的 linear.x 必须保留。
	rs, err = d.Write([]driver.WriteRequest{{
		DeviceAddressID: "p2", Name: "/cmd_vel#angular.z", DataType: "float64", Value: "-0.2",
	}})
	if err != nil || !rs[0].OK() {
		t.Fatalf("第二次写失败: %+v, %v", rs, err)
	}
	pub = fb.waitOp(t, "publish")
	msg, _ = pub["msg"].(map[string]any)
	linear, _ = msg["linear"].(map[string]any)
	angular, _ = msg["angular"].(map[string]any)
	if linear["x"] != 0.5 || angular["z"] != -0.2 {
		t.Errorf("第二次控制帧 = %#v", msg)
	}
}

func TestWriteRejectsBadInput(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	cfg := ros2Config(t, url, controlExtra(0), "/joint_states")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fb.waitOp(t, "subscribe")

	rs, err := d.Write([]driver.WriteRequest{
		{DeviceAddressID: "a", Name: "/joint_states#position[0]", DataType: "float64", Value: "1"},
		{DeviceAddressID: "b", Name: "/cmd_vel#linear.x", DataType: "float64", Value: "abc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rs[0].Code != driver.WriteCodeBadAddress {
		t.Errorf("跨 topic 写 = %+v", rs[0])
	}
	if rs[1].Code != driver.WriteCodeBadValue {
		t.Errorf("坏值写 = %+v", rs[1])
	}
}

func TestWriteWithoutControlIsUnsupported(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	cfg := ros2Config(t, url, nil, "/joint_states")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fb.waitOp(t, "subscribe")

	rs, err := d.Write([]driver.WriteRequest{{
		DeviceAddressID: "p", Name: "/cmd_vel#linear.x", DataType: "float64", Value: "1",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if rs[0].Code != driver.WriteCodeUnsupported {
		t.Errorf("result = %+v", rs[0])
	}
}

func TestWriteAfterDisconnectReturnsError(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	cfg := ros2Config(t, url, controlExtra(0), "/joint_states")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fb.waitOp(t, "subscribe")
	fb.closeAll()

	deadline := time.Now().Add(2 * time.Second)
	for d.IsConnected() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := d.Write([]driver.WriteRequest{{
		DeviceAddressID: "p", Name: "/cmd_vel#linear.x", DataType: "float64", Value: "1",
	}}); err == nil {
		t.Fatal("断链后 Write 应返回 error")
	}
}

// TestWatchdogIgnoresStaleCallback 确保迟到的看门狗回调（代次已被更新的写
// 请求或关闭取代）不会发布安全帧。回归点是 armLocked/fire 的 armGen 校验。
func TestWatchdogIgnoresStaleCallback(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	// 长看门狗：避免真实定时器在测试期间自动触发，只用手动调用 fire 模拟。
	cfg := ros2Config(t, url, controlExtra(60000), "/joint_states")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fb.waitOp(t, "subscribe")

	s := d.current()
	if s == nil || s.ctrl == nil {
		t.Fatal("未建立控制运行时")
	}
	ctrl := s.ctrl

	ctrl.mu.Lock()
	cur := ctrl.armGen
	ctrl.mu.Unlock()
	if cur == 0 {
		t.Fatal("看门狗未装填")
	}

	// 过期代次的回调必须无操作。
	ctrl.fire(cur - 1)
	select {
	case op := <-fb.ops:
		if got, _ := op["op"].(string); got == "publish" {
			t.Fatalf("过期回调发布了安全帧: %#v", op)
		}
	case <-time.After(200 * time.Millisecond):
	}

	// 当前代次的回调应发布一次安全帧。
	ctrl.fire(cur)
	fb.waitOp(t, "publish")
}

func TestWatchdogPublishesSafeFrame(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	cfg := ros2Config(t, url, controlExtra(60), "/joint_states")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	pub := fb.waitOp(t, "publish")
	msg, _ := pub["msg"].(map[string]any)
	linear, _ := msg["linear"].(map[string]any)
	if linear == nil || linear["x"] != 0.0 {
		t.Errorf("安全帧 = %#v", msg)
	}
	// 顺带确认模板是合法 JSON 对象，避免上面的比较偶然通过。
	if _, err := json.Marshal(msg); err != nil {
		t.Errorf("控制帧不可序列化: %v", err)
	}
}
