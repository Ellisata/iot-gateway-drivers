// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// fakeBridge 是测试用的最小 rosbridge：记录客户端发来的 op，支持向客户端
// 主动 publish，并按服务名对 call_service 自动应答。
type fakeBridge struct {
	t *testing.T

	mu    sync.Mutex
	conns []*websocket.Conn
	ops   chan map[string]any

	writeMu sync.Mutex
	// services 服务名 → values。未登记的服务回 result=false（模拟 rosapi 不存在）。
	services map[string]any
	// silent 服务名 → 不回包（模拟调用超时）。
	silent map[string]bool
	// samples topic → 消息。订阅到这些 topic 时自动回推一条 publish（点扫测试用）。
	samples map[string]any
}

func newFakeBridge(t *testing.T) (*fakeBridge, string) {
	t.Helper()
	fb := &fakeBridge{
		t:   t,
		ops: make(chan map[string]any, 256),
		services: map[string]any{
			"/rosapi/topics": map[string]any{
				"topics": []any{"/joint_states"},
				"types":  []any{"sensor_msgs/msg/JointState"},
			},
		},
		samples: make(map[string]any),
		silent:  make(map[string]bool),
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("fake bridge upgrade: %v", err)
			return
		}
		fb.mu.Lock()
		fb.conns = append(fb.conns, conn)
		fb.mu.Unlock()
		go fb.serve(conn)
	}))
	t.Cleanup(srv.Close)
	return fb, "ws" + strings.TrimPrefix(srv.URL, "http")
}

func (fb *fakeBridge) serve(conn *websocket.Conn) {
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		select {
		case fb.ops <- m:
		default:
			fb.t.Errorf("fake bridge op 队列已满")
		}
		switch op, _ := m["op"].(string); op {
		case "call_service":
			service, _ := m["service"].(string)
			fb.mu.Lock()
			values, ok := fb.services[service]
			silent := fb.silent[service]
			fb.mu.Unlock()
			if silent {
				continue
			}
			fb.write(conn, map[string]any{
				"op":      "service_response",
				"id":      m["id"],
				"service": service,
				"result":  ok,
				"values":  values,
			})
		case "subscribe":
			topic, _ := m["topic"].(string)
			fb.mu.Lock()
			msg, ok := fb.samples[topic]
			fb.mu.Unlock()
			if ok {
				// 客户端在发送 subscribe 之前已登记回调，立即回推是安全的。
				// 用 goroutine 是为了不阻塞该连接的读循环。
				go fb.write(conn, map[string]any{"op": "publish", "topic": topic, "msg": msg})
			}
		}
	}
}

func (fb *fakeBridge) write(conn *websocket.Conn, v any) {
	fb.writeMu.Lock()
	defer fb.writeMu.Unlock()
	_ = conn.WriteJSON(v)
}

// waitOp 等待客户端发出指定 op，期间丢弃其它 op。
func (fb *fakeBridge) waitOp(t *testing.T, op string) map[string]any {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case m := <-fb.ops:
			if got, _ := m["op"].(string); got == op {
				return m
			}
		case <-deadline:
			t.Fatalf("等待客户端 op %q 超时", op)
			return nil
		}
	}
}

// setService 覆盖某个 rosapi 服务的应答。values 为 nil 时仍然 result=true
// （空应答）；要模拟服务不存在用 failService。
func (fb *fakeBridge) setService(service string, values any) {
	fb.mu.Lock()
	fb.services[service] = values
	fb.mu.Unlock()
}

// failService 让某个服务返回 result=false（模拟 rosapi 不存在/调用失败）。
func (fb *fakeBridge) failService(service string) {
	fb.mu.Lock()
	delete(fb.services, service)
	fb.mu.Unlock()
}

// setServiceSilent 让某个服务永不回包（模拟调用超时）。
func (fb *fakeBridge) setServiceSilent(service string) {
	fb.mu.Lock()
	fb.silent[service] = true
	fb.mu.Unlock()
}

// setSample 让客户端订阅该 topic 时自动收到一条报文（点扫测试用）。
func (fb *fakeBridge) setSample(topic string, msg any) {
	fb.mu.Lock()
	fb.samples[topic] = msg
	fb.mu.Unlock()
}

// publish 向所有已连接的客户端推送一条 publish 报文。
func (fb *fakeBridge) publish(topic string, msg any) {
	fb.mu.Lock()
	conns := append([]*websocket.Conn(nil), fb.conns...)
	fb.mu.Unlock()
	for _, conn := range conns {
		fb.write(conn, map[string]any{"op": "publish", "topic": topic, "msg": msg})
	}
}

// publishRaw 推送原始文本，用于验证 NaN/Infinity 清洗。
func (fb *fakeBridge) publishRaw(raw string) {
	fb.mu.Lock()
	conns := append([]*websocket.Conn(nil), fb.conns...)
	fb.mu.Unlock()
	for _, conn := range conns {
		fb.writeMu.Lock()
		_ = conn.WriteMessage(websocket.TextMessage, []byte(raw))
		fb.writeMu.Unlock()
	}
}

func (fb *fakeBridge) closeAll() {
	fb.mu.Lock()
	conns := fb.conns
	fb.conns = nil
	fb.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
}
