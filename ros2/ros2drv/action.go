// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// actionAddrPrefix Action 命令点的地址前缀。
//
// 与 service: 同一思路：ROS 名称不允许 ':'，action: 前缀不会与 topic#field
// 地址冲突。一个地址的空间只区分三种东西：topic 快照、service 命令、action
// 命令/状态。
const actionAddrPrefix = "action:"

// Action 生命周期里暴露成只读点位的保留键名。
//
// 这些键以 '_' 开头，与 goal 消息的用户字段区分：goal 参数点位写普通字段路径，
// 状态点位读保留键。goal 模板里若真有名为 _state 的字段，会被当成状态点，
// 这是刻意的取舍 —— 保留键优先。
const (
	actionKeyState    = "_state"
	actionKeyGoalID   = "_goal_id"
	actionKeyElapsed  = "_elapsed_ms"
	actionKeyProgress = "_progress"
	actionKeyResult   = "_result"
	actionKeyError    = "_error"
	actionKeyCancel   = "_cancel"
)

// actionSyntheticKeys 只读状态键集合（_cancel 例外，它是写点）。
var actionSyntheticKeys = map[string]bool{
	actionKeyState:    true,
	actionKeyGoalID:   true,
	actionKeyElapsed:  true,
	actionKeyProgress: true,
	actionKeyResult:   true,
	actionKeyError:    true,
	actionKeyCancel:   true,
}

// Action 状态字符串，直接作为 _state 点的值。
//
// 与 action_msgs/msg/GoalStatus 的数值对应关系见 statusToState。
const (
	actionStateUnknown   = "UNKNOWN"
	actionStateAccepted  = "ACCEPTED"
	actionStateExecuting = "EXECUTING"
	actionStateCanceling = "CANCELING"
	actionStateSucceeded = "SUCCEEDED"
	actionStateCanceled  = "CANCELED"
	actionStateAborted   = "ABORTED"
	actionStateTimeout   = "TIMEOUT"
)

const (
	// actionSendTimeout send_goal 调用上限。send_goal 只等“接受/拒绝”，
	// 不会等执行完成，因此比 get_result 短。
	actionSendTimeout = 5 * time.Second
	// actionResultFetchTimeout 终态后取结果的上限。
	actionResultFetchTimeout = 5 * time.Second
	// actionCancelTimeout cancel_goal 调用上限。
	actionCancelTimeout = 3 * time.Second
	// actionSweepInterval 超时巡检周期。
	actionSweepInterval = 500 * time.Millisecond
	// actionSubscribeDepth action 状态/反馈 topic 的订阅队列深度。
	actionSubscribeDepth = 10
)

var (
	// errActionBusy 同一 action 已有未结束 goal（singleFlight）。
	errActionBusy = errors.New("ros2: action 正忙，已有未结束的 goal")
	// errActionRejected Action Server 或 rosbridge 明确拒绝。
	errActionRejected = errors.New("ros2: action 请求被拒绝")
	// errNoActiveGoal 没有可取消的 active goal。
	errNoActiveGoal = errors.New("ros2: 没有正在执行的 goal")
)

// actionAddress Action 点位地址：action:/服务名[#路径]。
//
//   - 普通字段路径是 goal 参数（写）：action:/pick_place#target.x；
//   - 保留键是只读状态点（读）：action:/pick_place#_state；
//   - _cancel 是写点：action:/pick_place#_cancel。
type actionAddress struct {
	Action   string
	Segments []Segment
	HasPath  bool
	// Key 保留键名（_state 等）；空串表示普通 goal 参数。
	Key string
	// Sub _progress/_result 之后的子字段路径。
	Sub []Segment
}

// setGoalValue 把这个点的值合并进 goal 模板。无路径（调用一次模板）返回 true。
func (a actionAddress) setGoalValue(root map[string]any, val any) bool {
	if !a.HasPath {
		return true
	}
	return Address{Segments: a.Segments}.Set(root, val)
}

func isActionAddress(raw string) bool {
	s := strings.TrimSpace(raw)
	return len(s) >= len(actionAddrPrefix) &&
		strings.EqualFold(s[:len(actionAddrPrefix)], actionAddrPrefix)
}

func parseActionAddress(raw string) (actionAddress, error) {
	s := strings.TrimSpace(raw)
	if !isActionAddress(s) {
		return actionAddress{}, fmt.Errorf("action 地址 %q 必须以 %q 开头", raw, actionAddrPrefix)
	}
	rest := strings.TrimSpace(s[len(actionAddrPrefix):])

	var path string
	if hash := strings.IndexByte(rest, '#'); hash >= 0 {
		path = strings.TrimSpace(rest[hash+1:])
		rest = strings.TrimSpace(rest[:hash])
		if path == "" {
			return actionAddress{}, fmt.Errorf("action 地址 %q 的 # 后缺少路径", raw)
		}
	}
	if rest == "" {
		return actionAddress{}, fmt.Errorf("action 地址 %q 缺少 Action Server 名", raw)
	}
	if !strings.HasPrefix(rest, "/") {
		return actionAddress{}, fmt.Errorf("action 地址 %q 的 Action Server 名必须以 / 开头", raw)
	}
	if strings.ContainsAny(rest, " \t\r\n#|:") {
		return actionAddress{}, fmt.Errorf("action 地址 %q 的 Action Server 名含空白、#、| 或 :", raw)
	}
	if strings.Contains(rest, "/_action") {
		return actionAddress{}, fmt.Errorf("action 地址 %q 只要 Action Server 名，不要带 /_action 内部接口", raw)
	}

	addr := actionAddress{Action: rest}
	if path == "" {
		return addr, nil
	}
	segs, err := parsePath(path)
	if err != nil {
		return actionAddress{}, fmt.Errorf("action 地址 %q: %w", raw, err)
	}
	addr.HasPath = true
	addr.Segments = segs
	if segs[0].Index >= 0 {
		return actionAddress{}, fmt.Errorf("action 地址 %q 的路径不能以数组下标开头", raw)
	}
	if !strings.HasPrefix(segs[0].Name, "_") {
		return addr, nil
	}
	if !actionSyntheticKeys[segs[0].Name] {
		return actionAddress{}, fmt.Errorf("action 地址 %q 使用了未知的保留键 %q", raw, segs[0].Name)
	}
	addr.Key = segs[0].Name
	addr.Sub = segs[1:]
	switch addr.Key {
	case actionKeyProgress, actionKeyResult:
		// 允许取反馈/结果里的子字段。
	default:
		if len(addr.Sub) > 0 {
			return actionAddress{}, fmt.Errorf("action 地址 %q 的 %s 不接受子字段", raw, addr.Key)
		}
	}
	return addr, nil
}

// actionGoal 一次 goal 的跟踪状态。
type actionGoal struct {
	uuid       string
	action     string
	state      string
	feedback   any
	result     any
	errMsg     string
	acceptedAt time.Time
	terminalAt time.Time
	deadline   time.Time

	fetching      bool
	resultFetched bool
}

// actionRuntime 一条会话上的 Action 编排：goal 注册表、状态关联、结果获取。
type actionRuntime struct {
	sess *session

	actions map[string]ActionConfig
	limiter *rateLimiter

	mu     sync.Mutex
	goals  map[string]*actionGoal
	active map[string]string // action -> 未结束 goal 的 uuid
	last   map[string]string // action -> 最近一次 goal 的 uuid

	done     chan struct{}
	stopOnce sync.Once
}

func newActionRuntime(sess *session, cfg *Config) *actionRuntime {
	a := &actionRuntime{
		sess:    sess,
		actions: make(map[string]ActionConfig, len(cfg.Actions)),
		limiter: newRateLimiter(),
		goals:   make(map[string]*actionGoal),
		active:  make(map[string]string),
		last:    make(map[string]string),
		done:    make(chan struct{}),
	}
	for _, act := range cfg.Actions {
		a.actions[act.Name] = act
	}
	return a
}

func (a *actionRuntime) start() { go a.loop() }

func (a *actionRuntime) stop() {
	a.stopOnce.Do(func() { close(a.done) })
}

func (a *actionRuntime) loop() {
	t := time.NewTicker(actionSweepInterval)
	defer t.Stop()
	for {
		select {
		case <-a.done:
			return
		case now := <-t.C:
			a.sweep(now)
		}
	}
}

// sweep 把超过 resultTimeoutMs 仍未终态的 goal 置为 TIMEOUT。
//
// 只改状态，不自动发 cancel：机器人可能仍在动作，网关静默地取消一个正在
// 进行的作业比让任务引擎看到 TIMEOUT 更危险。需要取消时由任务引擎显式写
// action:/name#_cancel。
func (a *actionRuntime) sweep(now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, g := range a.goals {
		if g.deadline.IsZero() || isTerminalActionState(g.state) || now.Before(g.deadline) {
			continue
		}
		a.finishLocked(g, actionStateTimeout, now)
	}
}

// subscribeActions 订阅每个 action 的 status/feedback topic。
func (s *session) subscribeActions() error {
	for _, cfg := range s.cfg.Actions {
		if err := s.cli.subscribe(cfg.Name+"/_action/status",
			"action_msgs/msg/GoalStatusArray", "reliable", actionSubscribeDepth, 0, 0,
			s.act.onStatus); err != nil {
			return fmt.Errorf("ros2: 订阅 %s 状态失败: %w", cfg.Name, err)
		}
		name := cfg.Name
		if err := s.cli.subscribe(cfg.Name+"/_action/feedback",
			feedbackMessageType(cfg.Type), "reliable", actionSubscribeDepth,
			cfg.FeedbackThrottleMS, 0,
			func(msg any) { s.act.onFeedback(name, msg) }); err != nil {
			return fmt.Errorf("ros2: 订阅 %s 反馈失败: %w", cfg.Name, err)
		}
	}
	return nil
}

// onStatus 处理 GoalStatusArray。收包协程里执行，必须立即返回。
func (a *actionRuntime) onStatus(msg any) {
	obj, ok := msg.(map[string]any)
	if !ok {
		return
	}
	list, ok := obj["status_list"].([]any)
	if !ok {
		return
	}
	now := time.Now()
	var toFetch []*actionGoal

	a.mu.Lock()
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		uuid := goalUUID(m)
		if uuid == "" {
			continue
		}
		g := a.goals[uuid]
		if g == nil || isTerminalActionState(g.state) {
			continue
		}
		code, ok := numberInt(m["status"])
		if !ok {
			continue
		}
		state := statusToState(code)
		if state == "" {
			continue
		}
		g.state = state
		if isTerminalActionState(state) {
			a.finishLocked(g, state, now)
			if !g.resultFetched && !g.fetching {
				g.fetching = true
				toFetch = append(toFetch, g)
			}
		}
	}
	a.mu.Unlock()

	// get_result 会阻塞到结果就绪，不能放进收包协程。
	for _, g := range toFetch {
		go a.fetchResult(g)
	}
}

// onFeedback 处理 <Action>_FeedbackMessage。
func (a *actionRuntime) onFeedback(action string, msg any) {
	m, ok := msg.(map[string]any)
	if !ok {
		return
	}
	uuid := goalUUID(m)
	a.mu.Lock()
	defer a.mu.Unlock()
	if uuid == "" {
		// 反馈消息缺 goal_id 时退回该 action 当前/最近的 goal。
		uuid = a.active[action]
		if uuid == "" {
			uuid = a.last[action]
		}
	}
	g := a.goals[uuid]
	if g == nil {
		return
	}
	if fb, ok := m["feedback"]; ok {
		g.feedback = fb
	}
}

// dispatchGoal 发出一个 goal，返回其 UUID。错误分三类：errActionBusy /
// errActionRejected（设备侧拒绝，调用方映射为 WriteCodeRejected）与链路错误
// （调用方返回 error，整批状态未知）。
func (a *actionRuntime) dispatchGoal(cfg ActionConfig, goal map[string]any) (string, error) {
	uuid, err := newGoalUUID()
	if err != nil {
		return "", err
	}
	now := time.Now()
	g := &actionGoal{
		uuid:       uuid,
		action:     cfg.Name,
		state:      actionStateAccepted,
		acceptedAt: now,
	}
	if cfg.ResultTimeoutMS > 0 {
		g.deadline = now.Add(time.Duration(cfg.ResultTimeoutMS) * time.Millisecond)
	}

	a.mu.Lock()
	if cfg.SingleFlight {
		if active := a.active[cfg.Name]; active != "" {
			if cur := a.goals[active]; cur != nil && !isTerminalActionState(cur.state) {
				a.mu.Unlock()
				return "", errActionBusy
			}
		}
	}
	a.goals[uuid] = g
	a.active[cfg.Name] = uuid
	a.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), actionSendTimeout)
	defer cancel()
	values, err := a.sess.cli.callService(ctx, cfg.Name+"/_action/send_goal", map[string]any{
		"goal_id": map[string]any{"uuid": uuid},
		"goal":    goal,
	})
	if err != nil {
		a.dropGoal(g)
		if errors.Is(err, errServiceRejected) {
			return "", fmt.Errorf("%w: %v", errActionRejected, err)
		}
		return "", err
	}
	accepted := true
	if m, ok := values.(map[string]any); ok {
		if b, ok := m["accepted"].(bool); ok {
			accepted = b
		}
	}
	if !accepted {
		a.dropGoal(g)
		return "", fmt.Errorf("%w: Action Server 未接受该 goal", errActionRejected)
	}

	a.mu.Lock()
	g.acceptedAt = time.Now()
	if cfg.ResultTimeoutMS > 0 {
		g.deadline = g.acceptedAt.Add(time.Duration(cfg.ResultTimeoutMS) * time.Millisecond)
	}
	a.last[cfg.Name] = uuid
	a.mu.Unlock()
	return uuid, nil
}

// cancelGoal 取消该 action 当前未结束的 goal。
func (a *actionRuntime) cancelGoal(action string) error {
	a.mu.Lock()
	uuid := a.active[action]
	a.mu.Unlock()
	if uuid == "" {
		return errNoActiveGoal
	}
	cfg, ok := a.actions[action]
	if !ok {
		return errNoActiveGoal
	}

	ctx, cancel := context.WithTimeout(context.Background(), actionCancelTimeout)
	defer cancel()
	values, err := a.sess.cli.callService(ctx, cfg.Name+"/_action/cancel_goal", map[string]any{
		"goal_info": map[string]any{"goal_id": map[string]any{"uuid": uuid}},
	})
	if err != nil {
		if errors.Is(err, errServiceRejected) {
			return fmt.Errorf("%w: %v", errActionRejected, err)
		}
		return err
	}
	code := 0
	if m, ok := values.(map[string]any); ok {
		if c, ok := numberInt(m["return_code"]); ok {
			code = c
		}
	}
	switch code {
	case 0: // ERROR_NONE
		a.mu.Lock()
		if g := a.goals[uuid]; g != nil && !isTerminalActionState(g.state) {
			g.state = actionStateCanceling
		}
		a.mu.Unlock()
		return nil
	case 3: // ERROR_GOAL_TERMINATED：已经结束，无需取消
		return nil
	default:
		return fmt.Errorf("%w: cancel_goal return_code=%d", errActionRejected, code)
	}
}

func (a *actionRuntime) fetchResult(g *actionGoal) {
	cfg, ok := a.actions[g.action]
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), actionResultFetchTimeout)
	defer cancel()
	values, err := a.sess.cli.callService(ctx, cfg.Name+"/_action/get_result", map[string]any{
		"goal_id": map[string]any{"uuid": g.uuid},
	})

	a.mu.Lock()
	defer a.mu.Unlock()
	g.fetching = false
	if err != nil {
		g.errMsg = err.Error()
		if a.limiter.allow("result:"+g.uuid, time.Minute) {
			logf("action %s 取结果失败: %v", g.action, err)
		}
		return
	}
	if m, ok := values.(map[string]any); ok {
		if r, ok := m["result"]; ok {
			g.result = r
		}
	}
	g.resultFetched = true
}

// dropGoal 撤销一个还没有被接受的 goal 占位。
func (a *actionRuntime) dropGoal(g *actionGoal) {
	a.mu.Lock()
	delete(a.goals, g.uuid)
	if a.active[g.action] == g.uuid {
		delete(a.active, g.action)
	}
	a.mu.Unlock()
}

// finishLocked 把 goal 置为终态并释放 active 槽位。调用方持有 a.mu。
func (a *actionRuntime) finishLocked(g *actionGoal, state string, now time.Time) {
	g.state = state
	if g.terminalAt.IsZero() {
		g.terminalAt = now
	}
	if a.active[g.action] == g.uuid {
		delete(a.active, g.action)
	}
}

// read 渲染一个 action 点位的当前值。
func (a *actionRuntime) read(addr actionAddress, dataType string) driver.ReadResult {
	r := driver.ReadResult{DataType: dataType}
	if _, ok := a.actions[addr.Action]; !ok {
		r.Quality = driver.QualityBadAddress
		return r
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	var g *actionGoal
	if uuid := a.active[addr.Action]; uuid != "" {
		g = a.goals[uuid]
	}
	if g == nil {
		if uuid := a.last[addr.Action]; uuid != "" {
			g = a.goals[uuid]
		}
	}

	if addr.Key == "" {
		// goal 参数是写点，读没有意义。
		r.Quality = driver.QualityBadAddress
		return r
	}
	if g == nil {
		if addr.Key == actionKeyState {
			r.Value = actionStateUnknown
			r.Kind = driver.KindString
			r.Quality = driver.QualityGood
			return r
		}
		r.Quality = driver.QualityBadStale
		return r
	}

	// 源端时间取该 goal 最近一次状态迁移的时刻（终态用 terminalAt，否则用
	// acceptedAt）。采集器把它写进 CollectedRecord.CollectedAt，网关侧任务引擎
	// 据此丢弃"本次 goal 下发之前采集到"的旧状态，不会把上一个任务的 SUCCEEDED
	// 当成本次结果。
	if !g.acceptedAt.IsZero() {
		ts := g.acceptedAt
		if !g.terminalAt.IsZero() {
			ts = g.terminalAt
		}
		r.TimestampMS = ts.UnixMilli()
	}

	switch addr.Key {
	case actionKeyState:
		r.Value = g.state
		r.Kind = driver.KindString
		r.Quality = driver.QualityGood
	case actionKeyGoalID:
		r.Value = g.uuid
		r.Kind = driver.KindString
		r.Quality = driver.QualityGood
	case actionKeyError:
		r.Value = g.errMsg
		r.Kind = driver.KindString
		r.Quality = driver.QualityGood
	case actionKeyElapsed:
		end := time.Now()
		if !g.terminalAt.IsZero() {
			end = g.terminalAt
		}
		ms := int64(0)
		if !g.acceptedAt.IsZero() {
			ms = end.Sub(g.acceptedAt).Milliseconds()
		}
		r.Value = strconv.FormatInt(ms, 10)
		r.Kind = driver.KindInt
		r.Quality = driver.QualityGood
	case actionKeyProgress:
		return renderActionValue(r, g.feedback, addr.Sub, dataType)
	case actionKeyResult:
		return renderActionValue(r, g.result, addr.Sub, dataType)
	default: // actionKeyCancel 及其它：只读点，不可读
		r.Quality = driver.QualityBadAddress
	}
	return r
}

// renderActionValue 把反馈/结果（或其子字段）格式化成 ReadResult。
func renderActionValue(r driver.ReadResult, root any, sub []Segment, dataType string) driver.ReadResult {
	if root == nil {
		r.Quality = driver.QualityBadStale
		return r
	}
	v := root
	if len(sub) > 0 {
		got, ok := extractSegments(root, sub)
		if !ok {
			r.Quality = driver.QualityBadParse
			return r
		}
		v = got
	}
	if s, ok := formatValue(v, dataType); ok {
		r.Value = s
		if k := typeKind(dataType); k != "" {
			r.Kind = k
		} else {
			r.Kind = naturalKind(v)
		}
		r.Quality = driver.QualityGood
		return r
	}
	if s, ok := formatNatural(v); ok {
		r.Value = s
		r.Kind = naturalKind(v)
		r.Quality = driver.QualityGood
		return r
	}
	// 整个反馈/结果对象：序列化成 JSON 字符串，交给任务引擎或上层解析。
	if b, err := json.Marshal(v); err == nil {
		r.Value = string(b)
		r.Kind = driver.KindString
		r.Quality = driver.QualityGood
		return r
	}
	r.Quality = driver.QualityBadParse
	return r
}

// writeActions 执行一批指向 action 的写请求：
//   - 普通字段路径：同一 action 的多个点合并成一个 goal；
//   - _cancel：取消该 action 的 active goal。
func writeActions(s *session, reqs []driver.WriteRequest, idx []int, results []driver.WriteResult) error {
	if s.act == nil {
		for _, i := range idx {
			results[i].Code = driver.WriteCodeBadAddress
			results[i].Message = "该设备未配置 action"
		}
		return nil
	}

	type goalGroup struct {
		cfg   ActionConfig
		idx   []int
		addrs []actionAddress
	}
	groups := make(map[string]*goalGroup)
	var order []string

	for _, i := range idx {
		req := &reqs[i]
		addr, err := parseActionAddress(req.Name)
		if err != nil {
			results[i].Code = driver.WriteCodeBadAddress
			results[i].Message = err.Error()
			continue
		}
		cfg, ok := s.act.actions[addr.Action]
		if !ok {
			results[i].Code = driver.WriteCodeBadAddress
			results[i].Message = fmt.Sprintf("action %s 未配置", addr.Action)
			continue
		}
		if addr.Key == actionKeyCancel {
			if err := s.act.cancelGoal(addr.Action); err != nil {
				if errors.Is(err, errActionRejected) || errors.Is(err, errNoActiveGoal) {
					results[i].Code = driver.WriteCodeRejected
					results[i].Message = err.Error()
					continue
				}
				return err
			}
			results[i].Code = driver.WriteCodeOK
			results[i].Value = req.Value
			continue
		}
		if addr.Key != "" {
			results[i].Code = driver.WriteCodeBadAddress
			results[i].Message = fmt.Sprintf("%s 是只读状态点", addr.Key)
			continue
		}
		g := groups[addr.Action]
		if g == nil {
			g = &goalGroup{cfg: cfg}
			groups[addr.Action] = g
			order = append(order, addr.Action)
		}
		g.idx = append(g.idx, i)
		g.addrs = append(g.addrs, addr)
	}

	for _, name := range order {
		g := groups[name]
		goal, _ := cloneJSON(g.cfg.GoalTemplate).(map[string]any)
		if goal == nil {
			goal = map[string]any{}
		}
		applied := make([]int, 0, len(g.idx))
		for k, i := range g.idx {
			req := &reqs[i]
			val, ok := coerceValue(req.Value, req.DataType)
			if !ok {
				results[i].Code = driver.WriteCodeBadValue
				results[i].Message = "值无法按点位类型解析"
				continue
			}
			if !g.addrs[k].setGoalValue(goal, val) {
				results[i].Code = driver.WriteCodeBadAddress
				results[i].Message = "字段路径无法写入 goal"
				continue
			}
			applied = append(applied, i)
		}
		if len(applied) == 0 {
			continue
		}

		_, err := s.act.dispatchGoal(g.cfg, goal)
		if err != nil {
			if errors.Is(err, errActionBusy) || errors.Is(err, errActionRejected) {
				for _, i := range applied {
					results[i].Code = driver.WriteCodeRejected
					results[i].Message = err.Error()
				}
				continue
			}
			return fmt.Errorf("ros2: 下发 action %s 失败: %w", name, err)
		}
		for _, i := range applied {
			results[i].Code = driver.WriteCodeOK
			results[i].Value = reqs[i].Value
		}
	}
	return nil
}

// newGoalUUID 生成一个 16 字节的 goal UUID。
//
// ROS 2 的 goal_id.uuid 是 uint8[16]，rosbridge 的 JSON 编码把 uint8[] 编成
// base64 字符串，因此这里生成随机字节后直接 base64 编码。
func newGoalUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("ros2: 生成 goal UUID 失败: %w", err)
	}
	return base64.StdEncoding.EncodeToString(b[:]), nil
}

// goalUUID 从 status/feedback 消息里取 goal UUID。两种封装都兼容：
// GoalStatusArray 里的 goal_info.goal_id.uuid，以及 _FeedbackMessage 顶层的
// goal_id.uuid。
func goalUUID(m map[string]any) string {
	if gi, ok := m["goal_info"].(map[string]any); ok {
		if gid, ok := gi["goal_id"].(map[string]any); ok {
			return normalizeUUID(gid["uuid"])
		}
	}
	if gid, ok := m["goal_id"].(map[string]any); ok {
		return normalizeUUID(gid["uuid"])
	}
	return ""
}

// normalizeUUID 兼容 rosbridge 可能给出的两种 uuid 形态：base64 字符串按原样，
// 数字数组按字节重新编码，保证与发出去时生成的 base64 可比较。
func normalizeUUID(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		b := make([]byte, 0, len(x))
		for _, e := range x {
			n, ok := numberInt(e)
			if !ok || n < 0 || n > 255 {
				return ""
			}
			b = append(b, byte(n))
		}
		return base64.StdEncoding.EncodeToString(b)
	default:
		return ""
	}
}

func numberInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case float32:
		return int(n), true
	case int:
		return n, true
	case int32:
		return int(n), true
	case int64:
		return int(n), true
	case uint:
		return int(n), true
	case uint32:
		return int(n), true
	case uint64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	default:
		return 0, false
	}
}

// statusToState 把 action_msgs/msg/GoalStatus 的数值映射成状态字符串。
func statusToState(code int) string {
	switch code {
	case 1:
		return actionStateAccepted
	case 2:
		return actionStateExecuting
	case 3:
		return actionStateCanceling
	case 4:
		return actionStateSucceeded
	case 5:
		return actionStateCanceled
	case 6:
		return actionStateAborted
	default:
		return ""
	}
}

func isTerminalActionState(state string) bool {
	switch state {
	case actionStateSucceeded, actionStateCanceled, actionStateAborted, actionStateTimeout:
		return true
	default:
		return false
	}
}

// feedbackMessageType 由 Action 类型推导 feedback topic 的消息类型：
// my_robot/action/PickPlace → my_robot/action/PickPlace_FeedbackMessage。
func feedbackMessageType(actionType string) string {
	s := strings.TrimSpace(actionType)
	if s == "" {
		return ""
	}
	parts := strings.Split(s, "/")
	if len(parts) == 2 {
		s = parts[0] + "/action/" + parts[1]
	}
	return s + "_FeedbackMessage"
}
