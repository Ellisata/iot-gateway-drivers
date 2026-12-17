// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// errNotConnected 链路级错误：由 Read/Write 直接返回给采集引擎触发重连。
var errNotConnected = errors.New("ros2: rosbridge 未连接")

// errServiceRejected rosbridge 明确返回 result=false（服务不存在或执行失败）。
// 这是设备侧的拒绝，不是链路故障：Write 把它映射为 WriteCodeRejected，
// 不升级为整批 error。
var errServiceRejected = errors.New("ros2: 服务调用被拒绝")

type publishHandler func(msg any)

// actionOpHandler 处理与某个 send_action_goal 的 id 绑定的报文：
// op 为 "action_result"（终态/失败）或 "error"（rosbridge 报错，如未知 op）。
// rosbridge 的原生 Action API 没有"已接受"回包，接受与否由 status topic 决定。
type actionOpHandler func(env map[string]any)

type serviceResponse struct {
	Values any
	Err    string
}

// client 是一条 rosbridge WebSocket 连接。
//
// 读协程独占 conn 的读端，所有写经 writeMu 串行化 —— gorilla/websocket
// 不允许并发写。订阅回调在读协程里执行，因此回调必须立即返回；本包的回调
// 只更新内存快照，不阻塞。
type client struct {
	url  string
	conn *websocket.Conn

	writeMu sync.Mutex

	mu         sync.RWMutex
	connected  bool
	subs       map[string]publishHandler
	advertised map[string]string
	calls      map[string]chan serviceResponse
	// actionOps send_action_goal 的 id → 报文处理器（action_result / error）。
	actionOps map[string]actionOpHandler

	// limits topic -> 单条报文字节上限（0/缺失表示不限）；minLimit 是所有上限
	// 里最小的正值，用作"无需按 topic 分流的快速通道"阈值：帧长 <= minLimit
	// 时一定不超过任何 topic 的上限，可直接全量解码。minLimit 用原子值让
	// 未配置上限（最常见）时的热路径完全无锁。
	limits   map[string]int
	minLimit atomic.Int64

	nextID    atomic.Uint64
	lastErr   atomic.Value // string
	done      chan struct{}
	closeOnce sync.Once
	limiter   *rateLimiter
}

func dialClient(rawURL string, timeout time.Duration) (*client, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	d := websocket.Dialer{HandshakeTimeout: timeout}
	conn, resp, err := d.DialContext(ctx, rawURL, nil)
	if err != nil {
		if resp != nil {
			return nil, fmt.Errorf("连接 %s 失败（HTTP %s）: %w", rawURL, resp.Status, err)
		}
		return nil, fmt.Errorf("连接 %s 失败: %w", rawURL, err)
	}
	conn.SetReadLimit(64 << 20)

	c := &client{
		url:        rawURL,
		conn:       conn,
		connected:  true,
		subs:       make(map[string]publishHandler),
		advertised: make(map[string]string),
		calls:      make(map[string]chan serviceResponse),
		actionOps:  make(map[string]actionOpHandler),
		limits:     make(map[string]int),
		done:       make(chan struct{}),
		limiter:    newRateLimiter(),
	}
	c.lastErr.Store("")
	go c.readLoop()
	return c, nil
}

func (c *client) readLoop() {
	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			c.fail(fmt.Errorf("rosbridge 连接断开: %w", err))
			return
		}
		data = sanitizeJSON(data)
		// 超大帧在解码前就丢弃：点云/图像这类消息解码成 map[string]any 会吃掉
		// 大量内存和 CPU，并拖住唯一的收包协程，波及同一连接上的其它 topic。
		if topic, over := c.tooLarge(data); over {
			if c.limiter.allow("oversize:"+topic, time.Minute) {
				logf("topic %s 的报文（%d 字节）超过 maxBytes 上限，已丢弃（1 分钟内同类不再重复）", topic, len(data))
			}
			continue
		}
		var env map[string]any
		if err := json.Unmarshal(data, &env); err != nil {
			if c.limiter.allow("decode", time.Minute) {
				logf("rosbridge 报文不是合法 JSON，已跳过（1 分钟内不再重复）: %v", err)
			}
			continue
		}
		c.dispatch(env)
	}
}

// tooLarge 判断一条 publish 报文是否超过所属 topic 的 maxBytes 上限。
//
// 只在"帧长 > 所有上限中的最小值"时才会做一次轻量的 topic 提取：解进一个
// 只有 op/topic 两个字段的结构体，msg 会被 encoding/json 直接跳过而不建树，
// 因此超大帧不会触发 map[string]any 的大块分配。返回 true 时调用方在解码前丢弃。
func (c *client) tooLarge(data []byte) (string, bool) {
	if min := int(c.minLimit.Load()); min <= 0 || len(data) <= min {
		// 没有配置任何上限，或帧长不超过所有上限，直接放行（快速通道，无锁）。
		return "", false
	}
	var hdr struct {
		Op    string `json:"op"`
		Topic string `json:"topic"`
	}
	if err := json.Unmarshal(data, &hdr); err != nil || hdr.Op != "publish" {
		return "", false
	}
	c.mu.RLock()
	lim := c.limits[hdr.Topic]
	c.mu.RUnlock()
	if lim > 0 && len(data) > lim {
		return hdr.Topic, true
	}
	return "", false
}

func (c *client) dispatch(env map[string]any) {
	op, _ := env["op"].(string)
	switch op {
	case "publish":
		topic, _ := env["topic"].(string)
		c.mu.RLock()
		h := c.subs[topic]
		c.mu.RUnlock()
		if h != nil {
			h(env["msg"])
		}
	case "service_response":
		id, _ := env["id"].(string)
		c.mu.RLock()
		ch := c.calls[id]
		c.mu.RUnlock()
		if ch == nil {
			return
		}
		resp := serviceResponse{Values: env["values"]}
		if ok, _ := env["result"].(bool); !ok {
			resp.Err = "rosbridge 服务调用失败"
			if v, ok := env["values"].(string); ok && v != "" {
				resp.Err = v
			}
		}
		select {
		case ch <- resp:
		default:
		}
	case "action_result", "action_feedback":
		// rosbridge 原生 Action API 的回包。id 就是 send_action_goal 时带的 id
		// （驱动用 goal UUID 作 cid），据此把结果送回对应的 goal。
		id, _ := env["id"].(string)
		c.mu.RLock()
		h := c.actionOps[id]
		c.mu.RUnlock()
		if h != nil {
			h(env)
		}
	case "status":
		level, _ := env["level"].(string)
		if level != "error" {
			return
		}
		msg, _ := env["msg"].(string)
		id, _ := env["id"].(string)
		if id != "" {
			c.mu.RLock()
			ch := c.calls[id]
			ah := c.actionOps[id]
			c.mu.RUnlock()
			if ch != nil {
				select {
				case ch <- serviceResponse{Err: msg}:
				default:
				}
				return
			}
			if ah != nil {
				// 典型场景：旧版 rosbridge 不认识 send_action_goal，回
				// "Unknown operation"。驱动据此把 goal 判为未提交。
				ah(map[string]any{"op": "error", "msg": msg})
				return
			}
		}
		if c.limiter.allow("status:"+msg, 30*time.Second) {
			logf("rosbridge 返回错误: %s", msg)
		}
	case "set_level", "png", "fragment":
		// rosbridge 协议里的其它控制帧，对采集没有影响。
	default:
		if op != "" {
			logDebug("忽略未知 op %q", op)
		}
	}
}

func (c *client) subscribe(topic, typ, qos string, depth, throttleMS, maxBytes int, h publishHandler) error {
	op := map[string]any{
		"op":    "subscribe",
		"topic": topic,
	}
	if typ != "" {
		op["type"] = typ
	}
	if q := qosPayload(qos, depth); len(q) > 0 {
		op["qos"] = q
	}
	if throttleMS > 0 {
		op["throttle_rate"] = throttleMS
	}

	c.mu.Lock()
	c.subs[topic] = h
	c.limits[topic] = maxBytes
	c.recomputeMinLimitLocked()
	c.mu.Unlock()

	if err := c.send(op); err != nil {
		c.mu.Lock()
		delete(c.subs, topic)
		delete(c.limits, topic)
		c.recomputeMinLimitLocked()
		c.mu.Unlock()
		return err
	}
	return nil
}

// recomputeMinLimitLocked 重新计算所有正上限里的最小值。调用方持有 c.mu。
func (c *client) recomputeMinLimitLocked() {
	min := 0
	for _, n := range c.limits {
		if n > 0 && (min == 0 || n < min) {
			min = n
		}
	}
	c.minLimit.Store(int64(min))
}

func (c *client) unsubscribe(topic string) error {
	c.mu.Lock()
	delete(c.subs, topic)
	delete(c.limits, topic)
	c.recomputeMinLimitLocked()
	c.mu.Unlock()
	return c.send(map[string]any{"op": "unsubscribe", "topic": topic})
}

func (c *client) publish(topic, typ, qos string, msg any) error {
	// 同一个 topic 换了 type 或 QoS 都要重新 advertise，否则 rosbridge 会用
	// 第一次登记的类型/QoS 发布。
	key := typ + "\x00" + qos
	c.mu.Lock()
	first := c.advertised[topic] != key
	if first {
		c.advertised[topic] = key
	}
	c.mu.Unlock()

	if first {
		adv := map[string]any{"op": "advertise", "topic": topic, "type": typ}
		if q := qosPayload(qos, 0); len(q) > 0 {
			adv["qos"] = q
		}
		if err := c.send(adv); err != nil {
			c.mu.Lock()
			delete(c.advertised, topic)
			c.mu.Unlock()
			return err
		}
	}
	return c.send(map[string]any{"op": "publish", "topic": topic, "msg": msg})
}

// callService 调 rosbridge 的 service（如 /rosapi/topics），带超时。
func (c *client) callService(ctx context.Context, service string, args any) (any, error) {
	id := strconv.FormatUint(c.nextID.Add(1), 10)
	ch := make(chan serviceResponse, 1)

	c.mu.Lock()
	c.calls[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.calls, id)
		c.mu.Unlock()
	}()

	if err := c.send(map[string]any{
		"op":      "call_service",
		"id":      id,
		"service": service,
		"args":    args,
	}); err != nil {
		return nil, err
	}

	select {
	case resp := <-ch:
		if resp.Err != "" {
			return nil, fmt.Errorf("%w: 服务 %s: %s", errServiceRejected, service, resp.Err)
		}
		return resp.Values, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("ros2: 服务 %s 调用超时: %w", service, ctx.Err())
	case <-c.done:
		return nil, errNotConnected
	}
}

// registerActionOp 把 send_action_goal 的 id 关联到处理器。
//
// 必须在发送之前登记：rosbridge 的回包（含立即拒绝）可能先于 send() 返回。
func (c *client) registerActionOp(id string, h actionOpHandler) {
	c.mu.Lock()
	c.actionOps[id] = h
	c.mu.Unlock()
}

func (c *client) unregisterActionOp(id string) {
	c.mu.Lock()
	delete(c.actionOps, id)
	c.mu.Unlock()
}

// sendActionGoal 用 rosbridge 原生 Action API 提交一个 goal。
//
// 与 call_service 调 /_action/send_goal 不同：不需要（也无法）自己决定 goal
// UUID —— rosbridge 内部的 ActionClient 会生成它；接受/拒绝与进度通过
// <action>/_action/status 与 action_result 回包观察。
func (c *client) sendActionGoal(id, action, actionType string, goal any) error {
	return c.send(map[string]any{
		"op":          "send_action_goal",
		"id":          id,
		"action":      action,
		"action_type": actionType,
		"args":        goal,
	})
}

// cancelActionGoal 取消该连接上由 id 对应的 send_action_goal 发起的 goal。
//
// rosbridge 的原生取消是同一连接、同一 cid 的关联操作，没有回包与返回码；
// 取消是否生效以 status topic 的 CANCELING/CANCELED 为准。
func (c *client) cancelActionGoal(id, action string) error {
	return c.send(map[string]any{
		"op":     "cancel_action_goal",
		"id":     id,
		"action": action,
	})
}

func (c *client) send(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("ros2: 编码 rosbridge 报文失败: %w", err)
	}

	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	if !c.isConnected() {
		return errNotConnected
	}
	// 每次写都重置上限（见 writeTimeout 的说明）；超时后连接上的帧序已不可信，
	// 下面的 fail 会关闭连接，由采集引擎重连。
	_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	if err := c.conn.WriteMessage(websocket.TextMessage, data); err != nil {
		c.fail(fmt.Errorf("rosbridge 写入失败: %w", err))
		return err
	}
	return nil
}

func (c *client) isConnected() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.connected
}

func (c *client) errString() string {
	if s, _ := c.lastErr.Load().(string); s != "" {
		return s
	}
	return "未连接"
}

func (c *client) close() {
	c.fail(errors.New("ros2: 连接已由驱动关闭"))
}

// fail 把连接标记为断开，唤醒所有等待中的服务调用，并关闭 done。
// 读协程、写失败与显式 Close 都会走到这里，sync.Once 保证只执行一次。
func (c *client) fail(err error) {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.connected = false
		c.lastErr.Store(err.Error())
		pending := c.calls
		c.calls = make(map[string]chan serviceResponse)
		// action 处理器不在这里回调：等待方都同时 select c.done，断开即退出。
		c.actionOps = make(map[string]actionOpHandler)
		c.mu.Unlock()

		for _, ch := range pending {
			select {
			case ch <- serviceResponse{Err: err.Error()}:
			default:
			}
		}
		close(c.done)
		_ = c.conn.Close()
	})
}

func qosPayload(qos string, depth int) map[string]any {
	out := make(map[string]any, 2)
	switch qos {
	case "best_effort":
		out["reliability"] = "best_effort"
	case "reliable":
		out["reliability"] = "reliable"
	case "transient_local":
		out["reliability"] = "reliable"
		out["durability"] = "transient_local"
	default:
		return nil
	}
	if depth > 0 {
		out["depth"] = depth
	}
	return out
}
