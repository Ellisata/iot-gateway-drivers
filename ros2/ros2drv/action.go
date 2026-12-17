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
// 直接复用 SDK 的常量，避免驱动与网关各自维护一份状态词汇表。
// 与 action_msgs/msg/GoalStatus 的数值对应关系见 statusToState。
const (
	actionStateUnknown   = driver.ActionStateUnknown
	actionStateAccepted  = driver.ActionStateAccepted
	actionStateExecuting = driver.ActionStateExecuting
	actionStateCanceling = driver.ActionStateCanceling
	actionStateSucceeded = driver.ActionStateSucceeded
	actionStateCanceled  = driver.ActionStateCanceled
	actionStateAborted   = driver.ActionStateAborted
	actionStateTimeout   = driver.ActionStateTimeout
)

const (
	// actionResultFetchTimeout 终态后等 rosbridge 原生 action_result 的上限。
	actionResultFetchTimeout = 5 * time.Second

	// actionSweepInterval 超时巡检周期。
	actionSweepInterval = 500 * time.Millisecond
	// actionSubscribeDepth action 状态/反馈 topic 的订阅队列深度。
	actionSubscribeDepth = 10
	// actionGoalRetention 终态 goal 在注册表里的保留时长。
	//
	// 每个 action 的**最近一个** goal 永久保留（_state 点位要能读到最后结果）；
	// 更早的终态 goal 过期后删除，避免长期运行时注册表无界增长。网关的
	// ActionStatus 只关心正在跟踪的 goal，终态任务结束后不会再查旧 goal。
	actionGoalRetention = 10 * time.Minute
	// actionUncertainTimeout 提交结果未知（链路超时/断开）时的观察窗口。
	//
	// 超时后保留 goal 进入 TIMEOUT 而不是删除：设备可能已经接受并开始执行，
	// 必须让后续 ActionStatus/CancelAction 仍能定位它。
	actionUncertainTimeout = 30 * time.Second
	// actionStatusUUIDRetention 已见过的设备 goal UUID 的保留时长。
	//
	// 用于区分"本次提交的 goal"与 status 列表里遗留的旧 goal：见过的 UUID
	// 不会再被采纳。旧 goal 会在 action server 侧过期，这里只做兜底清理。
	actionStatusUUIDRetention = 10 * time.Minute
	// actionStatusStampSkew 采纳 status 条目时允许的时钟偏差。
	//
	// status 条目的 goal_info.stamp 是机器人侧时间；提交时间取自网关侧时钟。
	// 与提交时刻明显不符的条目（旧 goal）不参与采纳。
	actionStatusStampSkew = 5 * time.Second
)

// actionSendTimeout 提交后等待"接受/拒绝"证据的上限。
//
// rosbridge 原生 send_action_goal 没有接受应答：接受由 <action>/_action/status
// 里出现该 goal 证明，拒绝由同 id 的 action_result(result=false) 证明。
// 变量而非常量是为了让测试缩短等待窗口。
var actionSendTimeout = 5 * time.Second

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
	// uuid 驱动侧生成的 goal 标识，同时是 send_action_goal / cancel_action_goal
	// 的 rosbridge id（cid），也是对外 ActionStatus 的 GoalID。
	uuid       string
	opID       string
	action     string
	state      string
	stateAt    time.Time // 最近一次状态迁移时刻（含本地 TIMEOUT/UNKNOWN）
	statusSeen bool      // 是否收到过该 goal 的真实 status 报文
	feedback   any
	result     any
	errMsg     string
	acceptedAt time.Time
	sentAt     time.Time // 发出 send_action_goal 的时刻（采纳 status 的依据）
	// deviceUUID 设备侧（ROS）生成的 goal UUID。rosbridge 原生 API 不允许
	// 调用方指定 goal_id，因此只能在 status/feedback 到达时按"未被采纳的
	// 最早 goal"关联；见 adoptLocked。
	deviceUUID string
	terminalAt time.Time // 设备侧终态时刻；本地超时不会填这里
	timedOutAt time.Time // 驱动本地 resultTimeout 触发时刻
	deadline   time.Time

	// evidence 在收到第一条"接受/拒绝"证据（status 或 action_result）时关闭。
	evidence  chan struct{}
	evidenced bool
	rejected  error // action_result(result=false) 或 rosbridge 报错带来的拒绝原因
	// resultDone 在原生 action_result（终态结果）到达或判定取不到结果时关闭。
	resultDone   chan struct{}
	resultClosed bool

	fetching      bool
	resultFetched bool
	// resultSettled 一次结果等待已经结束（成功或失败）。失败时
	// resultFetched 仍为 false，但不能再让上层无限等结果。
	resultSettled bool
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

	// byDeviceUUID 设备侧 goal UUID → 本地 goal uuid。rosbridge 原生 API 由
	// 它自己生成 goal_id，驱动只能在 status/feedback 到达时建立映射。
	byDeviceUUID map[string]string
	// seenUUID 见过的设备侧 goal UUID（含其它客户端与遗留 goal）→ 最近出现
	// 时间。见过的 UUID 不会被采纳，避免把旧 goal 的状态套到新提交上。
	seenUUID map[string]time.Time

	done     chan struct{}
	stopOnce sync.Once
}

func newActionRuntime(sess *session, cfg *Config) *actionRuntime {
	a := &actionRuntime{
		sess:         sess,
		actions:      make(map[string]ActionConfig, len(cfg.Actions)),
		limiter:      newRateLimiter(),
		goals:        make(map[string]*actionGoal),
		active:       make(map[string]string),
		last:         make(map[string]string),
		byDeviceUUID: make(map[string]string),
		seenUUID:     make(map[string]time.Time),
		done:         make(chan struct{}),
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
//
// TIMEOUT 是**驱动本地观察**，不是设备终态：goal 仍留在 active 槽位并接受
// 后续 status 更新，否则超时之后既无法取消、也看不到机器人真正的结果。
func (a *actionRuntime) sweep(now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for uuid, g := range a.goals {
		if !isDeviceTerminalActionState(g.state) && g.state != actionStateTimeout &&
			!g.deadline.IsZero() && !now.Before(g.deadline) {
			a.markTimedOutLocked(g, now)
		}
		if a.expiredLocked(g, now) && a.last[g.action] != uuid && a.active[g.action] != uuid {
			a.forgetLocked(g)
			delete(a.goals, uuid)
		}
	}
	for deviceUUID, seenAt := range a.seenUUID {
		if now.Sub(seenAt) > actionStatusUUIDRetention {
			delete(a.seenUUID, deviceUUID)
		}
	}
}

// expiredLocked 报告 goal 是否已经超过保留期。只对设备终态或本地超时生效：
// 仍在 EXECUTING/UNKNOWN 的 goal 即使挂很久也保留，避免把活跃作业删成 UNKNOWN。
// 调用方持有 a.mu。
func (a *actionRuntime) expiredLocked(g *actionGoal, now time.Time) bool {
	switch {
	case !g.terminalAt.IsZero():
		return now.Sub(g.terminalAt) > actionGoalRetention
	case !g.timedOutAt.IsZero():
		return now.Sub(g.timedOutAt) > actionGoalRetention
	default:
		return false
	}
}

// subscribeActions 订阅每个 action 的 status/feedback topic。
//
// 每个 topic 绑定自己的 action 名：GoalStatusArray 里没有 action 字段，而原生
// API 的 goal 映射（adoptLocked）必须知道状态属于哪个 action。
func (s *session) subscribeActions() error {
	for _, cfg := range s.cfg.Actions {
		name := cfg.Name
		if err := s.cli.subscribe(cfg.Name+"/_action/status",
			"action_msgs/msg/GoalStatusArray", "reliable", actionSubscribeDepth, 0, 0,
			func(msg any) { s.act.onStatus(name, msg) }); err != nil {
			return fmt.Errorf("ros2: 订阅 %s 状态失败: %w", cfg.Name, err)
		}
		if err := s.cli.subscribe(cfg.Name+"/_action/feedback",
			feedbackMessageType(cfg.Type), "reliable", actionSubscribeDepth,
			cfg.FeedbackThrottleMS, 0,
			func(msg any) { s.act.onFeedback(name, msg) }); err != nil {
			return fmt.Errorf("ros2: 订阅 %s 反馈失败: %w", cfg.Name, err)
		}
	}
	return nil
}

// onStatus 处理某个 action 的 GoalStatusArray。收包协程里执行，必须立即返回。
//
// 设备侧 goal UUID 与本地 goal 的关联分两步：先按本地 uuid 直查（单测与
// 兼容路径），查不到再尝试 adoptLocked（原生 API 的实际路径）。
func (a *actionRuntime) onStatus(action string, msg any) {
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
		if g == nil {
			g = a.adoptLocked(action, uuid, m, now)
		}
		if _, seen := a.seenUUID[uuid]; !seen {
			a.seenUUID[uuid] = now
		} else {
			a.seenUUID[uuid] = now
		}
		if g == nil || isDeviceTerminalActionState(g.state) {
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
		g.stateAt = now
		g.statusSeen = true
		a.signalEvidenceLocked(g)
		if isDeviceTerminalActionState(state) {
			a.finishLocked(g, state, now)
			if !g.resultFetched && !g.fetching {
				g.fetching = true
				toFetch = append(toFetch, g)
			}
		} else if !g.deadline.IsZero() {
			// 结果未知期间临时设的观察窗口，一旦收到真实状态就撤掉；
			// 配置了 resultTimeoutMs 的 deadline 不受影响。
			if cfg, ok := a.actions[g.action]; ok && cfg.ResultTimeoutMS == 0 {
				g.deadline = time.Time{}
			}
		}
	}
	a.mu.Unlock()

	// 原生结果通知可能晚于 status 到达，等待不能放进收包协程。
	for _, g := range toFetch {
		go a.awaitActionResult(g)
	}
}

// adoptLocked 把 status 里出现的设备侧 goal UUID 关联到一个已提交但尚未关联
// 的本地 goal。调用方持有 a.mu。
//
// rosbridge 原生 send_action_goal 由服务端生成 goal_id，调用方拿不到；因此在
// 同一 action 下按提交顺序关联"最早的未关联 goal"。为避免误采纳：
//   - 见过的 UUID（遗留 goal / 其它客户端的 goal）直接跳过；
//   - goal_info.stamp 与提交时刻相差过大的条目跳过（时钟偏差容差见
//     actionStatusStampSkew）。
//
// 局限：若同一 action 上同时有外部客户端提交 goal，且都没有先被看见，理论上
// 可能关联错位；singleFlight=true（默认）下每个 action 同时只允许一个网关
// goal，正常配置不会触发。
func (a *actionRuntime) adoptLocked(action, deviceUUID string, m map[string]any, now time.Time) *actionGoal {
	if uuid, ok := a.byDeviceUUID[deviceUUID]; ok {
		return a.goals[uuid]
	}
	if _, seen := a.seenUUID[deviceUUID]; seen {
		return nil
	}
	stamp, hasStamp := goalStatusStamp(m)
	var candidate *actionGoal
	for _, g := range a.goals {
		if g.action != action || g.deviceUUID != "" || g.rejected != nil || g.sentAt.IsZero() {
			continue
		}
		if hasStamp && stamp.Before(g.sentAt.Add(-actionStatusStampSkew)) {
			continue
		}
		if candidate == nil || g.sentAt.Before(candidate.sentAt) {
			candidate = g
		}
	}
	if candidate == nil {
		return nil
	}
	candidate.deviceUUID = deviceUUID
	a.byDeviceUUID[deviceUUID] = candidate.uuid
	candidate.statusSeen = true
	candidate.stateAt = now
	a.signalEvidenceLocked(candidate)
	return candidate
}

// goalStatusStamp 读 GoalStatusArray 条目里的 goal_info.stamp。
func goalStatusStamp(m map[string]any) (time.Time, bool) {
	gi, ok := m["goal_info"].(map[string]any)
	if !ok {
		return time.Time{}, false
	}
	stamp, ok := gi["stamp"].(map[string]any)
	if !ok {
		return time.Time{}, false
	}
	sec, ok1 := numberInt(stamp["sec"])
	nanosec, ok2 := numberInt(stamp["nanosec"])
	if !ok1 {
		return time.Time{}, false
	}
	if !ok2 {
		nanosec = 0
	}
	return time.Unix(int64(sec), int64(nanosec)), true
}

// onFeedback 处理 <Action>_FeedbackMessage。
func (a *actionRuntime) onFeedback(action string, msg any) {
	m, ok := msg.(map[string]any)
	if !ok {
		return
	}
	deviceUUID := goalUUID(m)
	a.mu.Lock()
	defer a.mu.Unlock()
	var g *actionGoal
	if deviceUUID != "" {
		if uuid, ok := a.byDeviceUUID[deviceUUID]; ok {
			g = a.goals[uuid]
		}
		// 反馈可能先于 status 到达：这里同样尝试建立 goal 关联。
		if g == nil {
			g = a.adoptLocked(action, deviceUUID, m, time.Now())
		}
	}
	if g == nil {
		// 反馈消息缺 goal_id（或尚未关联）时退回该 action 当前/最近的 goal。
		uuid := a.active[action]
		if uuid == "" {
			uuid = a.last[action]
		}
		g = a.goals[uuid]
	}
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
//
// 提交走 rosbridge 原生 send_action_goal：它没有"已接受"应答，接受与否由
// <action>/_action/status 里出现该 goal 证明（adoptLocked），拒绝由同 id 的
// action_result(result=false) 证明。
func (a *actionRuntime) dispatchGoal(cfg ActionConfig, goal map[string]any) (string, error) {
	if strings.TrimSpace(cfg.Type) == "" {
		// 原生 API 的 action_type 是必填项；缺 type 的配置在旧路径上也只能
		// 靠 rosbridge 推断，实际提交并不成立，这里直接给可读的拒绝理由。
		return "", fmt.Errorf("%w: action %s 未配置 type（rosbridge 原生 Action API 需要 action_type）",
			errActionRejected, cfg.Name)
	}
	cli := a.cliOrNil()
	if cli == nil {
		return "", errNotConnected
	}
	uuid, err := newGoalUUID()
	if err != nil {
		return "", err
	}
	now := time.Now()
	g := &actionGoal{
		uuid:       uuid,
		opID:       uuid,
		action:     cfg.Name,
		state:      actionStateAccepted,
		stateAt:    now,
		acceptedAt: now,
		sentAt:     now,
		evidence:   make(chan struct{}),
		resultDone: make(chan struct{}),
	}
	if cfg.ResultTimeoutMS > 0 {
		g.deadline = now.Add(time.Duration(cfg.ResultTimeoutMS) * time.Millisecond)
	}

	a.mu.Lock()
	if cfg.SingleFlight {
		if active := a.active[cfg.Name]; active != "" {
			// TIMEOUT/UNKNOWN 不是设备终态：机器人可能仍在执行，不能再发
			// 第二个 goal 覆盖工位状态。
			if cur := a.goals[active]; cur != nil && !isDeviceTerminalActionState(cur.state) {
				a.mu.Unlock()
				return "", errActionBusy
			}
		}
	}
	a.goals[uuid] = g
	a.active[cfg.Name] = uuid
	a.mu.Unlock()

	// 处理器必须先登记再发送：rosbridge 的失败回包可能先于 send 返回。
	cli.registerActionOp(uuid, func(env map[string]any) { a.onActionOp(g, env) })
	if err := cli.sendActionGoal(uuid, cfg.Name, cfg.Type, goal); err != nil {
		a.dropGoal(g)
		return "", err
	}

	ctx, cancel := context.WithTimeout(context.Background(), actionSendTimeout)
	defer cancel()
	select {
	case <-g.evidence:
	case <-ctx.Done():
		cause := fmt.Errorf("ros2: 等待 Action Server 确认 %s 超时", cfg.Name)
		if a.markUncertain(g, cause) {
			return uuid, nil
		}
		return uuid, cause
	case <-cli.done:
		cause := errNotConnected
		if a.markUncertain(g, cause) {
			return uuid, nil
		}
		return uuid, cause
	}

	a.mu.Lock()
	rejected := g.rejected
	if rejected == nil {
		g.acceptedAt = time.Now()
		// status topic 可能在证据到达之前就已推进状态；不要用更旧的接受
		// 时刻覆盖已经推进的状态时间。
		if !g.statusSeen {
			g.stateAt = g.acceptedAt
		}
		if g.terminalAt.IsZero() && cfg.ResultTimeoutMS > 0 {
			g.deadline = g.acceptedAt.Add(time.Duration(cfg.ResultTimeoutMS) * time.Millisecond)
		}
		a.last[cfg.Name] = uuid
	}
	a.mu.Unlock()

	if rejected != nil {
		a.dropGoal(g)
		return "", rejected
	}
	return uuid, nil
}

// onActionOp 分发与某次 send_action_goal 绑定的事件。在收包协程里执行，
// 只做内存更新，不阻塞。
func (a *actionRuntime) onActionOp(g *actionGoal, env map[string]any) {
	switch op, _ := env["op"].(string); op {
	case "action_result":
		a.onActionResult(g, env)
	case "action_feedback":
		// 未请求 feedback:true，正常不会出现；反馈走 topic 订阅。
	case "error":
		msg, _ := env["msg"].(string)
		if msg == "" {
			msg = "rosbridge 拒绝 send_action_goal"
		}
		a.mu.Lock()
		if a.goals[g.uuid] == g && !g.statusSeen && !isDeviceTerminalActionState(g.state) {
			// 典型场景：旧版 rosbridge 不认识 send_action_goal。goal 没有
			// 提交出去，按已知拒绝处理。
			g.rejected = fmt.Errorf("%w: %s", errActionRejected, msg)
			a.signalEvidenceLocked(g)
		}
		a.mu.Unlock()
	}
}

// onActionResult 处理 rosbridge 原生 action_result。
//
// result=false 是提交阶段的失败（服务不存在 / goal 被拒 / 参数错误），
// result=true 表示执行结束，values 是 action 结果，status 是 GoalStatus 码。
func (a *actionRuntime) onActionResult(g *actionGoal, env map[string]any) {
	ok, _ := env["result"].(bool)
	now := time.Now()

	a.mu.Lock()
	if a.goals[g.uuid] != g {
		a.mu.Unlock()
		return
	}
	if !ok {
		msg, _ := env["values"].(string)
		if strings.TrimSpace(msg) == "" {
			msg = "rosbridge 返回 action 执行失败"
		}
		if !g.statusSeen && !isDeviceTerminalActionState(g.state) {
			g.rejected = fmt.Errorf("%w: %s", errActionRejected, msg)
		} else {
			g.errMsg = msg
			g.resultSettled = true
			a.closeResultLocked(g)
		}
		a.signalEvidenceLocked(g)
		a.mu.Unlock()
		return
	}

	code, _ := numberInt(env["status"])
	state := statusToState(code)
	if state == "" {
		state = actionStateUnknown
	}
	if v, present := env["values"]; present && v != nil {
		g.result = v
		g.resultFetched = true
	}
	g.resultSettled = true
	if isDeviceTerminalActionState(state) {
		a.finishLocked(g, state, now)
	} else {
		g.state = state
		g.stateAt = now
	}
	a.closeResultLocked(g)
	a.signalEvidenceLocked(g)
	a.mu.Unlock()

	if cli := a.cliOrNil(); cli != nil {
		cli.unregisterActionOp(g.uuid)
	}
}

// awaitActionResult 在终态后等待原生 action_result 补齐结果。
//
// 旧实现用 /_action/get_result 服务取结果；原生 API 下结果随 action_result
// 到达。等不到时（例如网关在 goal 执行中途重启）只结束"结果待取"状态，
// 不让任务引擎无限等 ResultPending。
func (a *actionRuntime) awaitActionResult(g *actionGoal) {
	var cliDone <-chan struct{}
	if cli := a.cliOrNil(); cli != nil {
		cliDone = cli.done
	}
	timer := time.NewTimer(actionResultFetchTimeout)
	defer timer.Stop()
	select {
	case <-g.resultDone:
	case <-timer.C:
	case <-cliDone:
	case <-a.done:
	}

	a.mu.Lock()
	g.fetching = false
	if !g.resultFetched && !g.resultSettled {
		g.resultSettled = true
		if g.errMsg == "" {
			g.errMsg = "未收到 rosbridge 原生 action_result"
		}
	}
	a.closeResultLocked(g)
	a.mu.Unlock()
}

// signalEvidenceLocked 关闭 evidence，唤醒 dispatchGoal 的等待。调用方持有 a.mu。
func (a *actionRuntime) signalEvidenceLocked(g *actionGoal) {
	if g.evidenced {
		return
	}
	g.evidenced = true
	if g.evidence != nil {
		close(g.evidence)
	}
}

// closeResultLocked 关闭 resultDone。调用方持有 a.mu。
func (a *actionRuntime) closeResultLocked(g *actionGoal) {
	if g.resultClosed {
		return
	}
	g.resultClosed = true
	if g.resultDone != nil {
		close(g.resultDone)
	}
}

// forgetLocked 清理一个 goal 的关联索引与 rosbridge op 注册。调用方持有 a.mu。
func (a *actionRuntime) forgetLocked(g *actionGoal) {
	if g.deviceUUID != "" {
		delete(a.byDeviceUUID, g.deviceUUID)
	}
	if cli := a.cliOrNil(); cli != nil {
		cli.unregisterActionOp(g.uuid)
	}
}

func (a *actionRuntime) cliOrNil() *client {
	if a.sess == nil {
		return nil
	}
	return a.sess.cli
}

// markUncertain 记录一次"提交结果未知"的 goal。
//
// 保留 active 槽位与 goal 注册项：如果设备其实已经接受，后续 status 会把它
// 带回确定状态；如果一直没有 status，actionUncertainTimeout 后转 TIMEOUT，
// 仍可通过 CancelAction 发 cancel_goal。
//
// 返回 true 表示 status topic 已经先一步给出了真实状态（服务应答丢失但设备
// 确实收到了 goal），此时调用方不应再按"未知"处理。
func (a *actionRuntime) markUncertain(g *actionGoal, cause error) (confirmed bool) {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if g.statusSeen || isDeviceTerminalActionState(g.state) {
		a.last[g.action] = g.uuid
		return true
	}
	g.state = actionStateUnknown
	g.stateAt = now
	g.errMsg = cause.Error()
	if g.deadline.IsZero() {
		g.deadline = now.Add(actionUncertainTimeout)
	}
	a.last[g.action] = g.uuid
	return false
}

// cancelGoal 取消该 action 当前未结束的 goal（点位 action:/名称#_cancel）。
func (a *actionRuntime) cancelGoal(action string) error {
	a.mu.Lock()
	uuid := a.active[action]
	var g *actionGoal
	if uuid != "" {
		g = a.goals[uuid]
	}
	a.mu.Unlock()
	if g == nil {
		return errNoActiveGoal
	}
	return a.requestCancel(g)
}

// requestCancel 对指定 goal 发送原生 cancel_action_goal。
//
// 原生取消没有回包与返回码：请求发出后把状态推进到 CANCELING，是否真正取消
// 以 status topic 的 CANCELED 为准。已终态的 goal 直接按幂等成功处理。
func (a *actionRuntime) requestCancel(g *actionGoal) error {
	if isDeviceTerminalActionState(g.state) {
		return nil
	}
	cli := a.cliOrNil()
	if cli == nil {
		return errNotConnected
	}
	if err := cli.cancelActionGoal(g.opID, g.action); err != nil {
		return err
	}
	a.mu.Lock()
	if cur := a.goals[g.uuid]; cur == g && !isDeviceTerminalActionState(g.state) {
		// TIMEOUT/UNKNOWN 也进入 CANCELING：既表达"已请求取消"，又不把它
		// 误当设备终态。
		g.state = actionStateCanceling
		g.stateAt = time.Now()
	}
	a.mu.Unlock()
	return nil
}

// dropGoal 撤销一个还没有被接受的 goal 占位。
func (a *actionRuntime) dropGoal(g *actionGoal) {
	a.mu.Lock()
	a.forgetLocked(g)
	delete(a.goals, g.uuid)
	if a.active[g.action] == g.uuid {
		delete(a.active, g.action)
	}
	a.mu.Unlock()
}

// finishLocked 把 goal 置为**设备侧终态**并释放 active 槽位。调用方持有 a.mu。
func (a *actionRuntime) finishLocked(g *actionGoal, state string, now time.Time) {
	g.state = state
	g.stateAt = now
	if g.terminalAt.IsZero() {
		g.terminalAt = now
	}
	if a.active[g.action] == g.uuid {
		delete(a.active, g.action)
	}
}

// markTimedOutLocked 记录驱动本地超时。调用方持有 a.mu。
//
// 不释放 active：超时只说明网关等结果等太久了，设备可能还在执行。保留它
// 才能让 CancelAction / _cancel 点位继续生效，也才能接收后续真实状态。
func (a *actionRuntime) markTimedOutLocked(g *actionGoal, now time.Time) {
	g.state = actionStateTimeout
	g.stateAt = now
	if g.timedOutAt.IsZero() {
		g.timedOutAt = now
	}
	// 已经报告过超时，不再反复触发；后续真实状态可以覆盖 TIMEOUT。
	g.deadline = time.Time{}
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

	// 源端时间取该 goal 最近一次状态迁移的时刻。采集器把它写进
	// CollectedRecord.CollectedAt，网关侧任务引擎据此丢弃"本次 goal 下发之前
	// 采集到"的旧状态，不会把上一个任务的 SUCCEEDED 当成本次结果。状态迁移
	// 时间不能只取终态：EXECUTING/本地 TIMEOUT 也必须推进它。
	if !g.stateAt.IsZero() {
		r.TimestampMS = g.stateAt.UnixMilli()
	} else if !g.acceptedAt.IsZero() {
		r.TimestampMS = g.acceptedAt.UnixMilli()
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

// isDeviceTerminalActionState 报告该状态是否来自设备（不会再变化）。
//
// 刻意**不**包含 TIMEOUT：它是驱动本地的结果等待超时，设备侧作业可能还在
// 执行，因此不能释放 SingleFlight 槽位，也不能当作取消/查询的终点。
// 与 driver.IsTerminalActionState 的差别就在这里。
func isDeviceTerminalActionState(state string) bool {
	switch state {
	case actionStateSucceeded, actionStateCanceled, actionStateAborted:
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
