// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"encoding/json"
	"fmt"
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
//
// 对原生 Action API：send_action_goal 默认自动回一条 ACCEPTED 的 status
// （真实 rosbridge 没有"接受"应答），测试用 finishAction 结束 goal。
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

	// autoReply send_action_goal 的自动应答：""（默认）= ACCEPTED 状态，
	// "silent" = 什么都不回，"reject:<msg>" = action_result(result=false)。
	autoReply string
	goalSeq   int
	// lastGoals action → 设备侧 goal UUID（模拟 rosbridge 内部生成的 goal_id）。
	lastGoals map[string]string
	// lastSends action → 最近一次 send_action_goal op。
	lastSends map[string]map[string]any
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
		samples:   make(map[string]any),
		silent:    make(map[string]bool),
		lastGoals: make(map[string]string),
		lastSends: make(map[string]map[string]any),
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
		case "send_action_goal":
			action, _ := m["action"].(string)
			fb.mu.Lock()
			fb.goalSeq++
			deviceUUID := fmt.Sprintf("dev-goal-%d", fb.goalSeq)
			fb.lastGoals[action] = deviceUUID
			fb.lastSends[action] = m
			reply := fb.autoReply
			fb.mu.Unlock()
			go fb.autoReplyTo(action, m["id"], deviceUUID, reply)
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

// autoReplyTo 模拟 rosbridge 对 send_action_goal 的原生行为。
//
// 真实协议没有"已接受"回包：接受只能从 status topic 观察到。拒绝与"服务
// 不存在"用 action_result(result=false) 表达。
func (fb *fakeBridge) autoReplyTo(action string, id any, deviceUUID, mode string) {
	switch {
	case mode == "silent":
	case len(mode) > len("reject:") && mode[:len("reject:")] == "reject:":
		fb.writeAll(map[string]any{
			"op": "action_result", "id": id, "action": action,
			"result": false, "status": float64(0), "values": mode[len("reject:"):],
		})
	default:
		fb.publishStatus(action, deviceUUID, 1) // ACCEPTED
	}
}

// setAutoReject 让后续 send_action_goal 回 action_result(result=false)。
func (fb *fakeBridge) setAutoReject(msg string) {
	fb.mu.Lock()
	fb.autoReply = "reject:" + msg
	fb.mu.Unlock()
}

// setAutoSilent 让后续 send_action_goal 不回任何证据（模拟链路超时）。
func (fb *fakeBridge) setAutoSilent() {
	fb.mu.Lock()
	fb.autoReply = "silent"
	fb.mu.Unlock()
}

// goalUUID 返回该 action 最近一次提交的设备侧 goal UUID。
func (fb *fakeBridge) goalUUID(action string) string {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return fb.lastGoals[action]
}

// publishStatus 推一条 GoalStatusArray（含 goal_info.stamp，采纳逻辑需要）。
func (fb *fakeBridge) publishStatus(action, deviceUUID string, code int) {
	fb.publish(action+"/_action/status", map[string]any{
		"status_list": []any{map[string]any{
			"goal_info": map[string]any{
				"goal_id": map[string]any{"uuid": deviceUUID},
				"stamp":   map[string]any{"sec": float64(time.Now().Unix()), "nanosec": float64(0)},
			},
			"status": float64(code),
		}},
	})
}

// finishAction 模拟 goal 结束：action_result（带结果）+ 终态 status。
func (fb *fakeBridge) finishAction(action string, status int, result any) {
	fb.mu.Lock()
	op := fb.lastSends[action]
	deviceUUID := fb.lastGoals[action]
	fb.mu.Unlock()
	if op == nil {
		fb.t.Fatalf("finishAction(%s): 没有记录到 send_action_goal", action)
	}
	fb.writeAll(map[string]any{
		"op": "action_result", "id": op["id"], "action": action,
		"result": true, "status": float64(status), "values": result,
	})
	if deviceUUID != "" {
		fb.publishStatus(action, deviceUUID, status)
	}
}

func (fb *fakeBridge) writeAll(v any) {
	fb.mu.Lock()
	conns := append([]*websocket.Conn(nil), fb.conns...)
	fb.mu.Unlock()
	for _, conn := range conns {
		fb.write(conn, v)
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
