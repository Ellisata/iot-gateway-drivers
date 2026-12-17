// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// streamFlushInterval 事件合并的节奏。
//
// 收包协程只把最新结果写进 pending，由 run 每到这个节奏合并投递一次。它把
// 单个流的事件速率上限压到约 1/interval（默认约 50/s），远低于网关长轮询的
// 消费能力；同时作为采样分辨率上限 —— 若需要保留更高速率，改小这里即可。
const streamFlushInterval = 20 * time.Millisecond

// streamActionPollInterval Action 点位的巡检节奏。
//
// Action 点位（action:/名称#...）不属于 topic 快照，值来自 actionRuntime 的
// goal 状态机；状态变化由 rosbridge 的 status/feedback 报文异步驱动，没有
// 像 topic 报文那样的 notify 入口。这里按固定节奏读一次并与上次投递结果
// 比较，只把变化项并入 pending：_state 等状态点的终态变化最迟一个节拍后
// 到达网关，值不变时不产生事件。
const streamActionPollInterval = 100 * time.Millisecond

// actionStreamTopicKey 是 Action 点位在 pending 表里的伪 topic 键。
// 它不出现在 byTopic / staleByTopic 里，只借 pending 的合并投递通道。
const actionStreamTopicKey = "\x00action"

// streamPoint 一个参与事件推送的点位。invalid 的点位（地址错误/未订阅）
// 只出现在初始快照里，之后不会再变化。
type streamPoint struct {
	id       string
	dataType string
	addr     Address
}

// actionStreamPoint 一个参与事件推送的 Action 点位。
//
// 与 streamPoint 分开：Action 点位走 actionRuntime.read，不查 topic 快照，
// 也不参与 topic 的新鲜度巡检。
type actionStreamPoint struct {
	id       string
	dataType string
	addr     actionAddress
}

// streamState 一条 ROS 2 事件流。
//
// 收包协程（client.readLoop）在 store 之后调用 notify；notify 只把 topic 标成
// dirty（外加 fresh 标记），**不做任何逐点渲染**。逐点渲染、合并与投递都由
// 独立的 run 协程按固定节奏在 flush 里完成。这样读协程每帧只剩解码与存快照，
// 宽 topic（几十个关节、上千点数组）的渲染开销不再压在唯一的收包协程上，
// 也不会因为队列满而丢掉"更新的值"。
type streamState struct {
	sess   *session
	ctx    context.Context
	cancel context.CancelFunc
	out    chan driver.StreamEvent
	// staleByTopic 每个订阅 topic 生效的新鲜度窗口（毫秒，0 = 不判新鲜度），
	// 来自 topic 级覆盖或设备级默认。
	staleByTopic map[string]int

	byTopic map[string][]streamPoint
	invalid []streamPoint
	// actionPoints Action 点位；actionLast 是上一次已投递的结果，用于只投
	// 递变化项。
	actionPoints []actionStreamPoint
	actionLast   map[string]driver.ReadResult

	mu      sync.Mutex
	closed  bool
	dropped uint64
	// fresh topic -> 当前快照是否新鲜。flush 的第三阶段用它拒绝"过期之后又被
	// 旧快照的 Good 覆盖"；过期结果的重复投递由 checkStale 按 tick 节奏负责。
	fresh map[string]bool
	// dirty topic -> 自上次 flush 后收到过新报文，flush 时需按最新快照重新渲染。
	dirty map[string]bool
	// pending topic -> 已渲染、待投递的结果（来自 flush 的常规渲染或 stale 渲染）。
	pending map[string][]driver.ReadResult
}

// Stream 建立事件流。契约见 driver.Streamer。
//
// 初始快照是同步构造的（点位数量级与 Read 相同），之后由收包协程推送增量。
// 流期间 Read 仍然可用；两者读的是同一份快照与同一套渲染逻辑。
func (d *Driver) Stream(ctx context.Context, addrs []driver.DeviceAddress) (<-chan driver.StreamEvent, error) {
	s := d.current()
	if s == nil {
		return nil, errNotConnected
	}
	if !s.cli.isConnected() {
		return nil, fmt.Errorf("%w: %s", errNotConnected, s.cli.errString())
	}

	streamCtx, cancel := context.WithCancel(ctx)
	st := &streamState{
		sess:         s,
		ctx:          streamCtx,
		cancel:       cancel,
		out:          make(chan driver.StreamEvent, 256),
		staleByTopic: make(map[string]int, len(s.cfg.Topics)),
		byTopic:      make(map[string][]streamPoint),
		actionLast:   make(map[string]driver.ReadResult),
		fresh:        make(map[string]bool),
		dirty:        make(map[string]bool),
		pending:      make(map[string][]driver.ReadResult),
	}
	for _, a := range addrs {
		// Action 点位与 topic 点位是两套地址解析：action:/名称#字段 由
		// actionRuntime 解析，不能走 topic#field 的 ParseAddress。按轮询
		// 路径（driver.Read）的同一判据分流，否则流会把合法 Action 点位
		// 当成非法地址、永久报 QualityBadAddress。
		if isActionAddress(a.Name) {
			if s.act == nil {
				st.invalid = append(st.invalid, streamPoint{id: a.ID, dataType: a.DataType})
				continue
			}
			actionAddr, err := parseActionAddress(a.Name)
			if err != nil {
				st.invalid = append(st.invalid, streamPoint{id: a.ID, dataType: a.DataType})
				continue
			}
			st.actionPoints = append(st.actionPoints, actionStreamPoint{
				id:       a.ID,
				dataType: a.DataType,
				addr:     actionAddr,
			})
			continue
		}
		addr, err := ParseAddress(a.Name)
		if err != nil || !s.topicSet[addr.Topic] {
			st.invalid = append(st.invalid, streamPoint{id: a.ID, dataType: a.DataType})
			continue
		}
		st.staleByTopic[addr.Topic] = s.staleWindow(addr.Topic)
		st.byTopic[addr.Topic] = append(st.byTopic[addr.Topic], streamPoint{
			id:       a.ID,
			dataType: a.DataType,
			addr:     addr,
		})
	}

	if err := s.installStream(st); err != nil {
		cancel()
		return nil, err
	}
	started := false
	defer func() {
		if !started {
			// 初始化 panic 等异常路径不能把一条已卸载的流留在会话里，
			// 否则下一次 open 永远报 "stream already open"。
			st.close()
		}
	}()
	st.emitInitial()
	go st.run()
	started = true
	return st.out, nil
}

// renderPoint 是 Read 与事件推送共用的逐点渲染器。
//
// 共用是刻意的：降级前后若两套提取/格式化逻辑漂移，运维会看到"改流之后值变了"，
// 而根因只是一处忘了同步。
func renderPoint(p streamPoint, msg any, at, now time.Time, srcMS int64, staleMS int) driver.ReadResult {
	r := driver.ReadResult{
		DeviceAddressID: p.id,
		DataType:        p.dataType,
		Kind:            typeKind(p.dataType),
	}
	if staleMS > 0 && now.Sub(at) > time.Duration(staleMS)*time.Millisecond {
		r.Quality = driver.QualityBadStale
		return r
	}
	v, ok := p.addr.Extract(msg)
	if !ok {
		r.Quality = driver.QualityBadParse
		return r
	}
	text, ok := formatValue(v, p.dataType)
	if !ok {
		r.Quality = driver.QualityBadParse
		return r
	}
	r.Value = text
	r.Quality = driver.QualityGood
	if r.Kind == "" {
		r.Kind = naturalKind(v)
	}
	// 源端时间优先；没有 header.stamp 的消息用到达时刻。
	r.TimestampMS = srcMS
	if r.TimestampMS == 0 {
		r.TimestampMS = at.UnixMilli()
	}
	return r
}

func (st *streamState) run() {
	defer st.close()

	// 过期巡检节奏按最小正窗口推导；全部 topic 都不判新鲜度时仍要巡检，
	// 因为"从未收到过报文"的判定与窗口无关（窗口 0 只关闭"收到过之后变旧"）。
	var tickC <-chan time.Time
	if len(st.byTopic) > 0 {
		interval := 5 * time.Second
		if min := st.minStaleMS(); min > 0 {
			interval = time.Duration(min) * time.Millisecond / 2
			if interval < 100*time.Millisecond {
				interval = 100 * time.Millisecond
			}
			if interval > 5*time.Second {
				interval = 5 * time.Second
			}
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		tickC = ticker.C
	}

	// 事件合并节奏：与报文速率解耦。默认 20ms 相对网关 500ms 的长轮询绰绰有余，
	// 又把单个流的事件速率上限压到约 50/s —— 高频 topic 只会更新 pending 里的
	// 最新值，而不会把 channel 灌满。
	flushTicker := time.NewTicker(streamFlushInterval)
	defer flushTicker.Stop()

	// Action 点位巡检：只有存在 Action 点位时才建 ticker。
	var actionC <-chan time.Time
	if len(st.actionPoints) > 0 {
		actionTicker := time.NewTicker(streamActionPollInterval)
		defer actionTicker.Stop()
		actionC = actionTicker.C
	}

	for {
		select {
		case <-st.ctx.Done():
			return
		case <-st.sess.cli.done:
			return
		case <-tickC:
			st.checkStale()
		case <-actionC:
			st.pollActionPoints()
		case <-flushTicker.C:
			st.flush()
		}
	}
}

// emitInitial 发一条覆盖全部 addrs 的快照。
//
// 没有快照的 topic 也要发 QualityBadStale：流跳过轮询后，这是网关知道那些
// 点位"还没有值"的唯一途径；之后由 checkStale 按 tick 节奏继续上报。
func (st *streamState) emitInitial() {
	// 整个初始快照在 st.mu 下构造：期间到达的首条报文会排队等快照发完，
	// 从而保证"旧快照"不会晚于"新事件"到达网关（否则质量会回跳）。
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return
	}
	now := time.Now()
	results := make([]driver.ReadResult, 0, len(st.invalid)+len(st.byTopic)+len(st.actionPoints))

	for _, p := range st.invalid {
		results = append(results, driver.ReadResult{
			DeviceAddressID: p.id,
			DataType:        p.dataType,
			Kind:            typeKind(p.dataType),
			Quality:         driver.QualityBadAddress,
		})
	}

	for topic, points := range st.byTopic {
		window := st.staleByTopic[topic]
		msg, at, srcMS, ok := st.sess.snapshot(topic)
		if !ok {
			st.fresh[topic] = false
			results = append(results, staleResults(points)...)
			continue
		}
		st.fresh[topic] = window <= 0 || now.Sub(at) <= time.Duration(window)*time.Millisecond
		for _, p := range points {
			results = append(results, renderPoint(p, msg, at, now, srcMS, window))
		}
	}

	// Action 点位首帧取 actionRuntime 当前状态（尚无 goal 时 _state 为
	// UNKNOWN），并记入 actionLast，后续巡检只推变化项。
	for _, p := range st.actionPoints {
		r := st.sess.act.read(p.addr, p.dataType)
		r.DeviceAddressID = p.id
		st.actionLast[p.id] = r
		results = append(results, r)
	}
	if len(results) == 0 {
		return
	}
	// 首帧按契约用普通发送：此刻 channel 必然为空（容量 256、刚建立），不会阻塞。
	st.out <- driver.StreamEvent{Results: results}
}

// pollActionPoints 巡检 Action 点位，把与上次投递不同的结果并入 pending。
//
// 读取 actionRuntime 不持 st.mu：两者的锁序保持单一方向（actionRuntime 的
// 回调/状态更新从不碰 streamState），避免与收包协程互相等待。比较与写入
// pending 在 st.mu 下完成，保证并发 close 后不会再发事件。
func (st *streamState) pollActionPoints() {
	if len(st.actionPoints) == 0 {
		return
	}

	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	last := make(map[string]driver.ReadResult, len(st.actionLast))
	for id, r := range st.actionLast {
		last[id] = r
	}
	st.mu.Unlock()

	changed := make([]driver.ReadResult, 0, len(st.actionPoints))
	for _, p := range st.actionPoints {
		r := st.sess.act.read(p.addr, p.dataType)
		r.DeviceAddressID = p.id
		if prev, ok := last[p.id]; !ok || prev.Value != r.Value ||
			prev.Quality != r.Quality || prev.Kind != r.Kind {
			changed = append(changed, r)
		}
	}
	if len(changed) == 0 {
		return
	}

	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	for _, r := range changed {
		st.actionLast[r.DeviceAddressID] = r
	}
	st.pending[actionStreamTopicKey] = changed
	st.mu.Unlock()
}

// notify 收包协程的增量入口。
//
// 只做 O(1) 的两件事：标记新鲜、把 topic 标成 dirty。**逐点渲染留到 flush**，
// 因此读协程不会因为宽 topic 的渲染而卡顿。最新值由 flush 从快照读取，窗口
// 内多次到达的报文自然合并成一份。
func (st *streamState) notify(topic string) {
	if len(st.byTopic[topic]) == 0 {
		return
	}
	st.mu.Lock()
	if !st.closed {
		st.fresh[topic] = true
		st.dirty[topic] = true
	}
	st.mu.Unlock()
}

// minStaleMS 返回全部订阅 topic 中最小的正新鲜度窗口。0 表示没有任何 topic
// 开启新鲜度判断（巡检节奏回落到 5 秒，仅用于"从未收到过报文"的重复上报）。
func (st *streamState) minStaleMS() int {
	min := 0
	for topic := range st.byTopic {
		w := st.staleByTopic[topic]
		if w > 0 && (min == 0 || w < min) {
			min = w
		}
	}
	return min
}

// staleResults 为"没有新鲜快照"的 topic 生成 QualityBadStale 占位结果。
// 值留空：过期数据不应被当作可用值落库或下发。
func staleResults(points []streamPoint) []driver.ReadResult {
	results := make([]driver.ReadResult, 0, len(points))
	for _, p := range points {
		results = append(results, driver.ReadResult{
			DeviceAddressID: p.id,
			DataType:        p.dataType,
			Kind:            typeKind(p.dataType),
			Quality:         driver.QualityBadStale,
		})
	}
	return results
}

// checkStale 周期巡检每个 topic 的新鲜度；不可用时把 QualityBadStale 结果
// 并入 pending，由 flush 合并投递。
//
// 与旧实现的关键差别：**持续静默期间每个巡检 tick 都会重复上报**，而不是只在
// "新鲜 → 过期"的翻转边沿发一次。原因是网关的点位质量报警按"连续失败 N 次"
// 去抖（默认 3 次），只发一次边沿永远累计不到阈值，一个真正停掉的发布者就
// 不会产生任何报警。重复节奏受巡检间隔约束（>= 100ms，默认窗口下约 2.5s
// 一次），不会形成高频事件流；恢复后下一条报文会把质量带回 Good。
//
// 从"读快照"到"置 fresh=false 并写 pending"都在 st.mu 下完成：如果一条新报文
// 在判断过期之后到达，它会把 fresh 置回 true、把 topic 标成 dirty；flush 在
// 阶段三用 fresh 判定，不会用旧快照渲染出的 Good 覆盖已排队的过期结果。
func (st *streamState) checkStale() {
	now := time.Now()
	for topic, points := range st.byTopic {
		if st.tickStale(topic, points, now) {
			return
		}
	}
}

func (st *streamState) tickStale(topic string, points []streamPoint, now time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return true
	}
	_, at, _, ok := st.sess.snapshot(topic)
	if !ok {
		// 订阅后从未收到报文（与窗口无关：窗口 0 只关闭"收到过之后变旧"）。
		st.fresh[topic] = false
		st.pending[topic] = staleResults(points)
		return false
	}
	window := st.staleByTopic[topic]
	if window <= 0 || now.Sub(at) <= time.Duration(window)*time.Millisecond {
		st.fresh[topic] = true
		return false
	}
	st.fresh[topic] = false
	st.pending[topic] = staleResults(points)
	return false
}

// flush 对 dirty topic 按最新快照渲染一次，再把 pending 合并成一条事件投递。
//
// 渲染在持锁阶段之外完成：先锁内取走 dirty 并捕获最新快照，解锁后逐点渲染，
// 再锁内并入 pending 并投递。这样宽 topic 的渲染不会挡住读协程的 notify。
// 事件速率因此只与 streamFlushInterval 有关，与报文速率无关。
func (st *streamState) flush() {
	type job struct {
		topic  string
		points []streamPoint
		msg    any
		at     time.Time
		srcMS  int64
	}

	// 阶段一：锁内取走 dirty 并捕获各自的最新快照，锁内只做 O(topic) 的拷贝。
	st.mu.Lock()
	if st.closed || (len(st.dirty) == 0 && len(st.pending) == 0) {
		st.mu.Unlock()
		return
	}
	jobs := make([]job, 0, len(st.dirty))
	for topic := range st.dirty {
		delete(st.dirty, topic)
		points := st.byTopic[topic]
		if len(points) == 0 {
			continue
		}
		msg, at, srcMS, ok := st.sess.snapshot(topic)
		if !ok {
			continue
		}
		jobs = append(jobs, job{topic: topic, points: points, msg: msg, at: at, srcMS: srcMS})
	}
	st.mu.Unlock()

	// 阶段二：锁外逐点渲染。
	now := time.Now()
	rendered := make(map[string][]driver.ReadResult, len(jobs))
	for _, j := range jobs {
		results := make([]driver.ReadResult, 0, len(j.points))
		for _, p := range j.points {
			results = append(results, renderPoint(p, j.msg, j.at, now, j.srcMS, st.staleByTopic[j.topic]))
		}
		rendered[j.topic] = results
	}

	// 阶段三：锁内并入 pending 并投递。渲染期间若该 topic 转为过期（fresh=false），
	// 不要用旧快照的 Good 覆盖 tickStale 已排队的过期结果。
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	for topic, results := range rendered {
		if st.fresh[topic] {
			st.pending[topic] = results
		}
	}
	if len(st.pending) == 0 {
		st.mu.Unlock()
		return
	}
	total := 0
	for _, rs := range st.pending {
		total += len(rs)
	}
	results := make([]driver.ReadResult, 0, total)
	for _, rs := range st.pending {
		results = append(results, rs...)
	}
	for topic := range st.pending {
		delete(st.pending, topic)
	}
	var dropped uint64
	select {
	case st.out <- driver.StreamEvent{Results: results}:
	default:
		st.dropped++
		dropped = st.dropped
	}
	st.mu.Unlock()
	st.logDropped(dropped)
}

func (st *streamState) logDropped(dropped uint64) {
	if dropped > 0 && (dropped == 1 || dropped%1000 == 0) {
		logf("ROS 2 事件流消费过慢，已丢弃 %d 条事件", dropped)
	}
}

// close 幂等关闭 channel。所有发送都在 mu 下进行，因此 close 之后不会再有
// send 命中已关闭的 channel。
func (st *streamState) close() {
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	st.closed = true
	// 先摘除登记再关闭 channel：消费者看到 channel 关闭后立刻重开 Stream 时，
	// 不会撞上 installStream 的 "stream already open"。
	st.sess.removeStream(st)
	close(st.out)
	st.mu.Unlock()

	if st.cancel != nil {
		st.cancel()
	}
}
