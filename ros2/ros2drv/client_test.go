// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"context"
	"testing"
	"time"
)

func TestClientSubscribeAndReceive(t *testing.T) {
	fb, url := newFakeBridge(t)
	c, err := dialClient(url, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()

	got := make(chan any, 1)
	if err := c.subscribe("/joint_states", "sensor_msgs/msg/JointState", "reliable", 5, 10, 0, func(msg any) {
		got <- msg
	}); err != nil {
		t.Fatal(err)
	}

	op := fb.waitOp(t, "subscribe")
	if op["topic"] != "/joint_states" || op["type"] != "sensor_msgs/msg/JointState" {
		t.Errorf("subscribe op = %#v", op)
	}
	qos, _ := op["qos"].(map[string]any)
	if qos["reliability"] != "reliable" || qos["depth"] != float64(5) {
		t.Errorf("qos = %#v", qos)
	}
	if op["throttle_rate"] != float64(10) {
		t.Errorf("throttle_rate = %#v", op["throttle_rate"])
	}

	fb.publish("/joint_states", map[string]any{"position": []any{1.0, 2.0}})
	select {
	case msg := <-got:
		m, _ := msg.(map[string]any)
		if _, ok := m["position"]; !ok {
			t.Errorf("msg = %#v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("未收到 publish 回调")
	}
}

func TestClientCallService(t *testing.T) {
	fb, url := newFakeBridge(t)
	c, err := dialClient(url, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	values, err := c.callService(ctx, "/rosapi/topics", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	m, _ := values.(map[string]any)
	if m == nil || m["topics"] == nil {
		t.Errorf("values = %#v", values)
	}
	op := fb.waitOp(t, "call_service")
	if op["service"] != "/rosapi/topics" {
		t.Errorf("call_service op = %#v", op)
	}
}

func TestClientPublishAdvertisesFirst(t *testing.T) {
	fb, url := newFakeBridge(t)
	c, err := dialClient(url, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()

	msg := map[string]any{"linear": map[string]any{"x": 0.5}}
	if err := c.publish("/cmd_vel", "geometry_msgs/msg/Twist", "best_effort", msg); err != nil {
		t.Fatal(err)
	}
	adv := fb.waitOp(t, "advertise")
	if adv["topic"] != "/cmd_vel" || adv["type"] != "geometry_msgs/msg/Twist" {
		t.Errorf("advertise = %#v", adv)
	}
	pub := fb.waitOp(t, "publish")
	if pub["topic"] != "/cmd_vel" {
		t.Errorf("publish = %#v", pub)
	}
	m, _ := pub["msg"].(map[string]any)
	lin, _ := m["linear"].(map[string]any)
	if lin["x"] != 0.5 {
		t.Errorf("msg = %#v", pub["msg"])
	}
}

func TestClientDisconnect(t *testing.T) {
	fb, url := newFakeBridge(t)
	c, err := dialClient(url, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !c.isConnected() {
		t.Fatal("刚连接应在线")
	}
	fb.closeAll()

	deadline := time.Now().Add(2 * time.Second)
	for c.isConnected() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if c.isConnected() {
		t.Fatal("服务端断开后仍报告在线")
	}
}

func TestClientSanitizesNaN(t *testing.T) {
	fb, url := newFakeBridge(t)
	c, err := dialClient(url, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()

	got := make(chan any, 1)
	if err := c.subscribe("/joint_states", "", "best_effort", 0, 0, 0, func(msg any) {
		got <- msg
	}); err != nil {
		t.Fatal(err)
	}
	fb.waitOp(t, "subscribe")
	fb.publishRaw(`{"op":"publish","topic":"/joint_states","msg":{"bad":NaN,"good":7}}`)

	select {
	case msg := <-got:
		m, _ := msg.(map[string]any)
		if m["bad"] != nil {
			t.Errorf("NaN 未被清洗: %#v", m)
		}
		if m["good"] != 7.0 {
			t.Errorf("good = %#v", m["good"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("清洗后的报文没有被分发")
	}
}
