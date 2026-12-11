// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// expectNoOp 断言 fake bridge 在 d 内没有收到更多报文。
func expectNoOp(t *testing.T, fb *fakeBridge, d time.Duration) {
	t.Helper()
	select {
	case op := <-fb.ops:
		t.Fatalf("不应有额外报文: %#v", op)
	case <-time.After(d):
	}
}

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

// TestWatchdogResetsMergeBase 看门狗发布安全帧后，下一次单点写入必须以安全帧
// 为合并基座，其它字段不能被安全帧之前的旧值复活。
func TestWatchdogResetsMergeBase(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	extra := map[string]any{
		"controlTopic":      "/cmd_vel",
		"controlType":       "geometry_msgs/msg/Twist",
		"controlWatchdogMs": 60000, // 长看门狗，避免真实定时器在测试期间触发
		"controlTemplate": map[string]any{
			"linear":  map[string]any{"x": 1.0, "y": 0.0, "z": 0.0},
			"angular": map[string]any{"x": 0.0, "y": 0.0, "z": 0.7},
		},
		"controlSafeFrame": map[string]any{
			"linear":  map[string]any{"x": 0.0, "y": 0.0, "z": 0.0},
			"angular": map[string]any{"x": 0.0, "y": 0.0, "z": 0.0},
		},
	}
	cfg := ros2Config(t, url, extra, "/joint_states")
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
	gen := ctrl.armGen
	ctrl.mu.Unlock()

	ctrl.fire(gen)
	safe := fb.waitOp(t, "publish")
	if msg, _ := safe["msg"].(map[string]any); msg != nil {
		if angular, _ := msg["angular"].(map[string]any); angular["z"] != 0.0 {
			t.Fatalf("安全帧 = %#v，期望全零", msg)
		}
	}

	rs, err := d.Write([]driver.WriteRequest{{
		DeviceAddressID: "p", Name: "/cmd_vel#linear.x", DataType: "float64", Value: "0.5",
	}})
	if err != nil || !rs[0].OK() {
		t.Fatalf("看门狗之后的写失败: %+v, %v", rs, err)
	}
	pub := fb.waitOp(t, "publish")
	msg, _ := pub["msg"].(map[string]any)
	linear, _ := msg["linear"].(map[string]any)
	angular, _ := msg["angular"].(map[string]any)
	if linear["x"] != 0.5 || angular["z"] != 0.0 {
		t.Errorf("看门狗之后的写帧 = %#v，期望 linear.x=0.5、angular.z=0（安全帧为基座）", msg)
	}
}

// serviceExtra 构造只配控制服务的 protocol_json 片段。
func serviceExtra(services ...map[string]any) map[string]any {
	return map[string]any{"controlServices": services}
}

// TestWriteControlServiceTrigger 无参数命令点：写一次就调用一次服务，
// 写入值被忽略，空请求服务收到空 args。
func TestWriteControlServiceTrigger(t *testing.T) {
	fb, url := newFakeBridge(t)
	fb.setService("/emergency_stop", map[string]any{"success": true, "message": "stopped"})
	d := New().(*Driver)
	cfg := ros2Config(t, url, serviceExtra(map[string]any{
		"service": "/emergency_stop", "type": "std_srvs/srv/Trigger", "timeoutMs": 1000,
		"args": map[string]any{},
	}), "/joint_states")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fb.waitOp(t, "subscribe")

	rs, err := d.Write([]driver.WriteRequest{{
		DeviceAddressID: "p1", Name: "service:/emergency_stop", DataType: "bool", Value: "1",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !rs[0].OK() {
		t.Fatalf("result = %+v", rs[0])
	}

	op := fb.waitOp(t, "call_service")
	if op["service"] != "/emergency_stop" {
		t.Errorf("服务 = %v", op["service"])
	}
	args, _ := op["args"].(map[string]any)
	if args == nil || len(args) != 0 {
		t.Errorf("args = %#v，期望空对象", op["args"])
	}
}

// TestWriteControlServiceMergesArgs 同一服务的多个点位在一次 Write 里合并成
// 一次调用：模板字段保留，逐点值写入对应路径，坏值只影响自己。
func TestWriteControlServiceMergesArgs(t *testing.T) {
	fb, url := newFakeBridge(t)
	fb.setService("/set_mode", map[string]any{"success": true})
	d := New().(*Driver)
	cfg := ros2Config(t, url, serviceExtra(map[string]any{
		"service": "/set_mode", "args": map[string]any{"mode": 0, "force": false},
	}), "/joint_states")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fb.waitOp(t, "subscribe")

	rs, err := d.Write([]driver.WriteRequest{
		{DeviceAddressID: "m", Name: "service:/set_mode#mode", DataType: "int32", Value: "3"},
		{DeviceAddressID: "f", Name: "service:/set_mode#force", DataType: "bool", Value: "true"},
		{DeviceAddressID: "bad", Name: "service:/set_mode#mode", DataType: "int32", Value: "abc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rs[0].OK() || rs[0].Value != "3" || !rs[1].OK() || rs[1].Value != "true" {
		t.Fatalf("results = %+v", rs)
	}
	if rs[2].Code != driver.WriteCodeBadValue {
		t.Errorf("坏值 = %+v", rs[2])
	}

	op := fb.waitOp(t, "call_service")
	args, _ := op["args"].(map[string]any)
	if args["mode"] != float64(3) || args["force"] != true {
		t.Errorf("args = %#v", args)
	}
	// 一次 Write 对同一服务只调用一次。
	expectNoOp(t, fb, 150*time.Millisecond)
}

// TestWriteControlServiceRejected 服务明确拒绝（rosbridge result=false）是
// 逐点拒绝，不是链路错误。
func TestWriteControlServiceRejected(t *testing.T) {
	fb, url := newFakeBridge(t)
	fb.failService("/estop")
	d := New().(*Driver)
	cfg := ros2Config(t, url, serviceExtra(map[string]any{"service": "/estop"}), "/joint_states")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fb.waitOp(t, "subscribe")

	rs, err := d.Write([]driver.WriteRequest{{
		DeviceAddressID: "p", Name: "service:/estop", DataType: "bool", Value: "1",
	}})
	if err != nil {
		t.Fatalf("设备拒绝不应升级为链路错误: %v", err)
	}
	if rs[0].Code != driver.WriteCodeRejected || rs[0].Message == "" {
		t.Errorf("result = %+v", rs[0])
	}
}

// TestWriteControlServiceSuccessFalse 多数 std_srvs 服务在应答里用 success
// 表达业务结果；success=false 必须映射为拒绝。
func TestWriteControlServiceSuccessFalse(t *testing.T) {
	fb, url := newFakeBridge(t)
	fb.setService("/estop", map[string]any{"success": false, "message": "not ready"})
	d := New().(*Driver)
	cfg := ros2Config(t, url, serviceExtra(map[string]any{"service": "/estop"}), "/joint_states")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fb.waitOp(t, "subscribe")

	rs, err := d.Write([]driver.WriteRequest{{
		DeviceAddressID: "p", Name: "service:/estop", DataType: "bool", Value: "1",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if rs[0].Code != driver.WriteCodeRejected || rs[0].Message != "not ready" {
		t.Errorf("result = %+v", rs[0])
	}
}

// TestWriteControlServiceBadAddress 未配置的服务、畸形地址与 topic 地址
// （设备没配控制 topic）都必须是逐点 BadAddress，且不发出任何调用。
func TestWriteControlServiceBadAddress(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	cfg := ros2Config(t, url, serviceExtra(map[string]any{"service": "/estop"}), "/joint_states")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fb.waitOp(t, "subscribe")

	rs, err := d.Write([]driver.WriteRequest{
		{DeviceAddressID: "u", Name: "service:/unknown", DataType: "bool", Value: "1"},
		{DeviceAddressID: "m", Name: "service:estop", DataType: "bool", Value: "1"},
		{DeviceAddressID: "t", Name: "/joint_states#position[0]", DataType: "float64", Value: "1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rs {
		if r.Code != driver.WriteCodeBadAddress {
			t.Errorf("%s = %+v", r.DeviceAddressID, r)
		}
	}
	expectNoOp(t, fb, 150*time.Millisecond)
}

// TestWriteControlServiceTimeout 调用超时属于链路级失败：返回 error，调用方
// 必须把整批视为状态未知。
func TestWriteControlServiceTimeout(t *testing.T) {
	fb, url := newFakeBridge(t)
	fb.setServiceSilent("/estop")
	d := New().(*Driver)
	cfg := ros2Config(t, url, serviceExtra(map[string]any{
		"service": "/estop", "timeoutMs": 30,
	}), "/joint_states")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fb.waitOp(t, "subscribe")

	_, err := d.Write([]driver.WriteRequest{{
		DeviceAddressID: "p", Name: "service:/estop", DataType: "bool", Value: "1",
	}})
	if err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("err = %v，期望调用超时", err)
	}
}

// TestWriteMixedTopicAndService 同一设备同时配置 topic 控制与服务控制时，
// 一次 Write 按地址各走各的通道。
func TestWriteMixedTopicAndService(t *testing.T) {
	fb, url := newFakeBridge(t)
	fb.setService("/estop", map[string]any{"success": true})
	d := New().(*Driver)
	extra := controlExtra(0)
	extra["controlServices"] = []any{map[string]any{"service": "/estop"}}
	cfg := ros2Config(t, url, extra, "/joint_states")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fb.waitOp(t, "subscribe")

	rs, err := d.Write([]driver.WriteRequest{
		{DeviceAddressID: "v", Name: "/cmd_vel#linear.x", DataType: "float64", Value: "0.2"},
		{DeviceAddressID: "e", Name: "service:/estop", DataType: "bool", Value: "1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rs[0].OK() || !rs[1].OK() {
		t.Fatalf("results = %+v", rs)
	}
	pub := fb.waitOp(t, "publish")
	msg, _ := pub["msg"].(map[string]any)
	if linear, _ := msg["linear"].(map[string]any); linear["x"] != 0.2 {
		t.Errorf("控制帧 = %#v", msg)
	}
	op := fb.waitOp(t, "call_service")
	if op["service"] != "/estop" {
		t.Errorf("服务 = %v", op["service"])
	}
}
