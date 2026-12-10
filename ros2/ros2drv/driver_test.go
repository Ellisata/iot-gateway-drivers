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

func ros2Config(t *testing.T, url string, extra map[string]any, topics ...string) string {
	t.Helper()
	m := map[string]any{
		"url":     url,
		"topics":  topics,
		"staleMs": 5000,
	}
	for k, v := range extra {
		m[k] = v
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func waitRead(t *testing.T, d driver.Driver, a driver.DeviceAddress) driver.ReadResult {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	var last driver.ReadResult
	for time.Now().Before(deadline) {
		rs, err := d.Read([]driver.DeviceAddress{a})
		if err == nil && len(rs) == 1 {
			last = rs[0]
			if rs[0].Quality == driver.QualityGood {
				return rs[0]
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待点位 %q 读到好值超时，最后结果 = %+v", a.Name, last)
	return driver.ReadResult{}
}

func TestConnectAndRead(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	cfg := ros2Config(t, url, nil, "/joint_states", "/battery_state")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	fb.waitOp(t, "subscribe")
	fb.publish("/joint_states", map[string]any{
		"position": []any{0.1, 0.2},
		"name":     []any{"j1", "j2"},
	})
	fb.publish("/battery_state", map[string]any{"percentage": 87.5})

	pos := waitRead(t, d, driver.DeviceAddress{
		ID: "p1", Name: "/joint_states#position[1]", DataType: "float64",
	})
	if pos.Value != "0.2" || pos.Kind != driver.KindFloat {
		t.Errorf("position[1] = %+v", pos)
	}

	name := waitRead(t, d, driver.DeviceAddress{
		ID: "p2", Name: "/joint_states#name[0]", DataType: "string",
	})
	if name.Value != "j1" || name.Kind != driver.KindString {
		t.Errorf("name[0] = %+v", name)
	}

	batt := waitRead(t, d, driver.DeviceAddress{
		ID: "p3", Name: "/battery_state#percentage", DataType: "float32",
	})
	if batt.Value != "87.5" {
		t.Errorf("percentage = %+v", batt)
	}
}

// TestTopicMaxBytesDropsOversized 单帧超过 topic 的 maxBytes 时必须在解码前丢弃；
// 小帧照常采集。回归点是 client.tooLarge 的快速通道与上限判定。
func TestTopicMaxBytesDropsOversized(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	// 第 7 段为 maxBytes=200：topic|type|qos|depth|throttleMs|stampField|maxBytes
	spec := "/joint_states|sensor_msgs/msg/JointState|best_effort||||200"
	if err := d.Connect(ros2Config(t, url, nil, spec)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fb.waitOp(t, "subscribe")

	addr := driver.DeviceAddress{ID: "p", Name: "/joint_states#position[0]", DataType: "float64"}
	fb.publish("/joint_states", map[string]any{
		"position": []any{1.0},
		"pad":      strings.Repeat("y", 1000),
	})
	time.Sleep(300 * time.Millisecond)
	rs, err := d.Read([]driver.DeviceAddress{addr})
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) == 1 && rs[0].Quality == driver.QualityGood {
		t.Fatalf("超大报文应被丢弃，却读到了好值: %+v", rs[0])
	}

	// 小帧仍应正常采集。
	fb.publish("/joint_states", map[string]any{"position": []any{2.5}})
	r := waitRead(t, d, addr)
	if r.Value != "2.5" {
		t.Errorf("小帧 = %+v", r)
	}
}

// TestReadSourceTimestamp header.stamp 必须原样换算成 Unix 毫秒随 ReadResult
// 上报 —— 采集器据此写 CollectedRecord.CollectedAt，而不是采样时刻。
func TestReadSourceTimestamp(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	if err := d.Connect(ros2Config(t, url, nil, "/joint_states")); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	fb.waitOp(t, "subscribe")
	fb.publish("/joint_states", map[string]any{
		"header":   map[string]any{"stamp": map[string]any{"sec": 1_700_000_000, "nanosec": 123_000_000}},
		"position": []any{0.5},
	})
	r := waitRead(t, d, driver.DeviceAddress{ID: "p", Name: "/joint_states#position[0]", DataType: "float64"})
	if r.TimestampMS != 1_700_000_000_123 {
		t.Errorf("TimestampMS = %d, want %d", r.TimestampMS, int64(1_700_000_000_123))
	}
}

// TestReadTimestampFallsBackToArrival 没有 header 的消息用到达时刻，且必须在
// 发布前后的墙钟区间内（不是 0，也不是网关的采样时刻）。
func TestReadTimestampFallsBackToArrival(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	if err := d.Connect(ros2Config(t, url, nil, "/joint_states")); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	fb.waitOp(t, "subscribe")
	before := time.Now().UnixMilli()
	fb.publish("/joint_states", map[string]any{"position": []any{1.0}})
	r := waitRead(t, d, driver.DeviceAddress{ID: "p", Name: "/joint_states#position[0]", DataType: "float64"})
	after := time.Now().UnixMilli()
	if r.TimestampMS < before || r.TimestampMS > after {
		t.Errorf("TimestampMS = %d，不在发布区间 [%d, %d] 内", r.TimestampMS, before, after)
	}
}

// TestReadCustomStampField 非标准消息（时间不在 header.stamp）可以按 topic
// 指定字段路径，例如 TransformStamped 数组的第一项。
func TestReadCustomStampField(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	cfg := ros2Config(t, url, nil, "/odom|nav_msgs/msg/Odometry|best_effort|0|0|meta.stamp")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	fb.waitOp(t, "subscribe")
	fb.publish("/odom", map[string]any{
		"meta": map[string]any{"stamp": map[string]any{"sec": 1_700_000_001, "nanosec": 250_000_000}},
		"pose": map[string]any{"x": 1.25},
	})
	r := waitRead(t, d, driver.DeviceAddress{ID: "p", Name: "/odom#pose.x", DataType: "float64"})
	if r.TimestampMS != 1_700_000_001_250 {
		t.Errorf("TimestampMS = %d, want %d", r.TimestampMS, int64(1_700_000_001_250))
	}
}

func TestReadPerPointQuality(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	cfg := ros2Config(t, url, nil, "/joint_states", "/odom")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	fb.waitOp(t, "subscribe")
	fb.publish("/joint_states", map[string]any{"position": []any{0.1}})
	waitRead(t, d, driver.DeviceAddress{ID: "ok", Name: "/joint_states#position[0]", DataType: "float64"})

	cases := []struct {
		name string
		addr driver.DeviceAddress
		want int
	}{
		{"坏地址", driver.DeviceAddress{ID: "a", Name: "no-hash", DataType: "float64"}, driver.QualityBadAddress},
		{"未订阅 topic", driver.DeviceAddress{ID: "b", Name: "/other#x", DataType: "float64"}, driver.QualityBadAddress},
		{"字段缺失", driver.DeviceAddress{ID: "c", Name: "/joint_states#velocity[0]", DataType: "float64"}, driver.QualityBadParse},
		{"类型不符", driver.DeviceAddress{ID: "d", Name: "/joint_states#position[0]", DataType: "bool"}, driver.QualityBadParse},
		{"从未收到报文", driver.DeviceAddress{ID: "e", Name: "/odom#pose.x", DataType: "float64"}, driver.QualityBadStale},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rs, err := d.Read([]driver.DeviceAddress{c.addr})
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			if rs[0].Quality != c.want {
				t.Errorf("quality = %d, want %d (%+v)", rs[0].Quality, c.want, rs[0])
			}
		})
	}
}

func TestReadStale(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	cfg := ros2Config(t, url, map[string]any{"staleMs": 40}, "/joint_states")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	fb.waitOp(t, "subscribe")
	fb.publish("/joint_states", map[string]any{"position": []any{1.0}})
	waitRead(t, d, driver.DeviceAddress{ID: "p", Name: "/joint_states#position[0]", DataType: "float64"})

	time.Sleep(120 * time.Millisecond)
	rs, err := d.Read([]driver.DeviceAddress{{ID: "p", Name: "/joint_states#position[0]", DataType: "float64"}})
	if err != nil {
		t.Fatal(err)
	}
	if rs[0].Quality != driver.QualityBadStale {
		t.Errorf("过期后 quality = %d，期望 %d", rs[0].Quality, driver.QualityBadStale)
	}
}

// TestReadPerTopicStale 是 topic 级新鲜度窗口的回归：低频 topic 用 0 关闭
// 过期判断后，即使设备级窗口早就过了也必须保持 Good；另一个 topic 仍按
// 设备级窗口报 QualityBadStale。
func TestReadPerTopicStale(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	cfg := ros2Config(t, url, map[string]any{"staleMs": 40},
		"/slow|std_msgs/msg/Float64|best_effort|0|0|||0",
		"/joint_states")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	fb.waitOp(t, "subscribe")
	fb.publish("/slow", map[string]any{"data": 2.5})
	fb.publish("/joint_states", map[string]any{"position": []any{1.0}})
	waitRead(t, d, driver.DeviceAddress{ID: "s", Name: "/slow#data", DataType: "float64"})
	waitRead(t, d, driver.DeviceAddress{ID: "p", Name: "/joint_states#position[0]", DataType: "float64"})

	time.Sleep(120 * time.Millisecond)
	rs, err := d.Read([]driver.DeviceAddress{
		{ID: "s", Name: "/slow#data", DataType: "float64"},
		{ID: "p", Name: "/joint_states#position[0]", DataType: "float64"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rs[0].Quality != driver.QualityGood || rs[0].Value != "2.5" {
		t.Errorf("关闭新鲜度判断的 topic 不应过期: %+v", rs[0])
	}
	if rs[1].Quality != driver.QualityBadStale {
		t.Errorf("继承设备级窗口的 topic 应过期: %+v", rs[1])
	}
}

func TestReadAfterDisconnectReturnsError(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	cfg := ros2Config(t, url, nil, "/joint_states")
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
	if d.IsConnected() {
		t.Fatal("服务端断开后驱动仍报告在线")
	}
	if _, err := d.Read([]driver.DeviceAddress{{ID: "p", Name: "/joint_states#position[0]", DataType: "float64"}}); err == nil {
		t.Fatal("断链后 Read 应返回 error")
	}
}

func TestPingReusesSession(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	cfg := ros2Config(t, url, nil, "/joint_states")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fb.waitOp(t, "subscribe")

	if err := d.Ping(cfg); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	op := fb.waitOp(t, "call_service")
	if op["service"] != "/rosapi/topics" {
		t.Errorf("Ping 调用了 %v", op["service"])
	}

	if d.MatchConnection(cfg) != true {
		t.Error("同一地址应匹配活连接")
	}
	other := ros2Config(t, "ws://other:9090", nil, "/joint_states")
	if d.MatchConnection(other) {
		t.Error("不同地址不应匹配活连接")
	}
}

func TestConnectRejectsBadConfig(t *testing.T) {
	d := New().(*Driver)
	if err := d.Connect(""); err == nil {
		t.Fatal("空配置应报错")
	}
}
