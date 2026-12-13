// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// topicSnapshot 某个 topic 最近一次报文。
//
// at 是报文到达插件进程的时刻；srcMS 是消息头里的 header.stamp（可按 topic
// 用 stampField 改路径），取不到时为 0。Read 优先上报 srcMS，为 0 时回落到
// at —— 源端时间对齐（PTP/NTP、多源融合）靠前者，没有时间字段的消息靠后者。
type topicSnapshot struct {
	msg   any
	at    time.Time
	srcMS int64
}

// session 一次 Connect 建立的订阅会话。
//
// 缓存与连接放在同一个对象里：Connect 重连时会整体换掉 session，旧 session
// 上的收包协程即使还有在途报文，也只会写进旧缓存，不会污染新会话。
type session struct {
	cfg        *Config
	cli        *client
	topicSet   map[string]bool
	stampPaths map[string][]Segment
	// topicStale 每个 topic 生效的新鲜度窗口（毫秒，0 = 不判新鲜度）。
	// 构 session 时把设备级 Config.StaleMS 与 topic 级覆盖合并好，Read/Stream
	// 直接查表，不在热路径上重复解析 nil/继承语义。
	topicStale map[string]int
	ctrl       *controlRuntime
	// act Action 编排运行时（goal 注册、状态关联、结果获取），仅配置了
	// actions 时非 nil。
	act *actionRuntime
	// services 控制服务名 → 配置。写路径按地址里的服务名查表，未登记的服务
	// 逐点报 BadAddress，不会把任意 service 名透传给 rosbridge。
	services map[string]ServiceConfig
	limiter  *rateLimiter

	mu      sync.RWMutex
	samples map[string]*topicSnapshot

	// 地址解析缓存：点位地址在设备生命周期内不变，反复 ParseAddress 是纯浪费。
	// Address 及其 Segments 只读（Extract 不改），可安全共享。
	addrMu    sync.RWMutex
	addrCache map[string]Address

	// 事件推送：同一会话最多一条流（网关侧也只建一条）。
	streamMu sync.Mutex
	stream   *streamState
}

func newSession(cfg *Config, cli *client) *session {
	s := &session{
		cfg:        cfg,
		cli:        cli,
		topicSet:   make(map[string]bool, len(cfg.Topics)),
		stampPaths: make(map[string][]Segment, len(cfg.Topics)),
		topicStale: make(map[string]int, len(cfg.Topics)),
		services:   make(map[string]ServiceConfig, len(cfg.Services)),
		limiter:    newRateLimiter(),
		samples:    make(map[string]*topicSnapshot, len(cfg.Topics)),
		addrCache:  make(map[string]Address),
	}
	for _, svc := range cfg.Services {
		s.services[svc.Service] = svc
	}
	if len(cfg.Actions) > 0 {
		s.act = newActionRuntime(s, cfg)
	}
	for _, t := range cfg.Topics {
		s.topicSet[t.Topic] = true
		w := cfg.StaleMS
		if t.StaleMS != nil {
			w = *t.StaleMS
		}
		s.topicStale[t.Topic] = w
		if t.StampField == "" {
			continue
		}
		// ParseConfig 已校验过语法；这里解析一次，避免每条报文都切分路径。
		if segs, err := parsePath(t.StampField); err == nil {
			s.stampPaths[t.Topic] = segs
		}
	}
	return s
}

func (s *session) store(topic string, msg any) {
	var srcMS int64
	if segs := s.stampPaths[topic]; len(segs) > 0 {
		srcMS = parseStampMS(msg, segs)
	}
	at := time.Now()
	s.mu.Lock()
	s.samples[topic] = &topicSnapshot{msg: msg, at: at, srcMS: srcMS}
	s.mu.Unlock()

	// 收包协程只做内存操作：流事件由 streamState 的 run 协程按节奏渲染与投递，
	// 这里只把 topic 标成 dirty，绝不在这里等网关、也不做逐点渲染。
	if st := s.getStream(); st != nil {
		st.notify(topic)
	}
}

// parseAddr 返回地址的解析结果，并缓存成功的结果。
//
// 失败的地址不缓存：它每次都会进 BadAddress 分支，重解析的代价可忽略，且
// 缓存错误反而会让 map 需要处理两种值形态。
func (s *session) parseAddr(raw string) (Address, error) {
	s.addrMu.RLock()
	a, ok := s.addrCache[raw]
	s.addrMu.RUnlock()
	if ok {
		return a, nil
	}
	a, err := ParseAddress(raw)
	if err != nil {
		return Address{}, err
	}
	s.addrMu.Lock()
	s.addrCache[raw] = a
	s.addrMu.Unlock()
	return a, nil
}

// staleWindow 返回某个 topic 生效的新鲜度窗口（毫秒）。0 表示不判新鲜度。
// 未订阅的 topic 返回 0；调用方在此之前已用 topicSet 拒绝过它们。
func (s *session) staleWindow(topic string) int { return s.topicStale[topic] }

func (s *session) snapshot(topic string) (any, time.Time, int64, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	snap := s.samples[topic]
	if snap == nil {
		return nil, time.Time{}, 0, false
	}
	return snap.msg, snap.at, snap.srcMS, true
}

func (s *session) close() {
	s.stopStream()
	if s.act != nil {
		s.act.stop()
	}
	// 先断链路再停控制：正在 publish 的写会阻塞在 WriteMessage 上并持有
	// ctrl.mu，只有 cli.close()（关闭连接）能把它唤醒；反过来先等 ctrl.stop()
	// 会在写卡住时互等，Close/重连一起挂死。
	if s.cli != nil {
		s.cli.close()
	}
	if s.ctrl != nil {
		s.ctrl.stop()
	}
}

// installStream 登记一条流；同一会话已有流时拒绝（网关不会重复 open）。
func (s *session) installStream(st *streamState) error {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	if s.stream != nil {
		return errors.New("ros2: stream already open")
	}
	s.stream = st
	return nil
}

func (s *session) getStream() *streamState {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	return s.stream
}

func (s *session) removeStream(st *streamState) {
	s.streamMu.Lock()
	if s.stream == st {
		s.stream = nil
	}
	s.streamMu.Unlock()
}

// stopStream 结束当前流（连接关闭/重连时调用）。
func (s *session) stopStream() {
	s.streamMu.Lock()
	st := s.stream
	s.stream = nil
	s.streamMu.Unlock()
	if st != nil {
		st.close()
	}
}

// Driver ROS2.Bridge 驱动实例。一个实例对应网关上一台 ROS 2 机器人设备。
type Driver struct {
	mu   sync.RWMutex
	sess *session
	// gen 连接辈分：Connect 摘下旧会话与 Close 都会自增，用于拒绝在拨号/
	// 订阅期间已被并发 Close 或更新 Connect 取代的会话。
	gen uint64
}

var (
	_ driver.Driver            = (*Driver)(nil)
	_ driver.Writer            = (*Driver)(nil)
	_ driver.Streamer          = (*Driver)(nil)
	_ driver.ConnectionMatcher = (*Driver)(nil)
)

// errSuperseded Connect 在拨号/订阅期间被并发的 Close 或更新的 Connect 取代。
var errSuperseded = errors.New("ros2: 连接已被关闭或被更新的连接取代")

// New 创建驱动实例（插件工厂用）。
func New() driver.Driver { return &Driver{} }

// Connect 解析配置、连接 rosbridge 并订阅全部 topic。
//
// 订阅的回调只把最近一帧写进 session 缓存；Read 读的是缓存而不是向 ROS 2
// 发请求。这与 IEC104 的“后台收、Read 取快照”是同一形态：逐点缺失用质量码
// 表达，只有链路级失败才返回 error（采集引擎据此重连）。
func (d *Driver) Connect(protocolJSON string) error {
	cfg, err := ParseConfig(protocolJSON)
	if err != nil {
		return err
	}

	d.mu.Lock()
	old := d.sess
	d.sess = nil
	d.gen++
	gen := d.gen
	d.mu.Unlock()
	if old != nil {
		old.close()
	}

	cli, err := dialClient(cfg.URL, connectTimeout)
	if err != nil {
		return fmt.Errorf("ros2: 连接 rosbridge 失败: %w", err)
	}
	sess := newSession(cfg, cli)

	for _, t := range cfg.Topics {
		topic := t.Topic
		err := cli.subscribe(topic, t.Type, t.QoS, t.Depth, t.ThrottleMS, t.MaxBytes, func(msg any) {
			sess.store(topic, msg)
		})
		if err != nil {
			sess.close()
			return fmt.Errorf("ros2: 订阅 %s 失败: %w", topic, err)
		}
	}

	if cfg.Control != nil {
		ctrl, err := newControlRuntime(sess, cfg.Control)
		if err != nil {
			sess.close()
			return err
		}
		sess.ctrl = ctrl
	}

	if sess.act != nil {
		if err := sess.subscribeActions(); err != nil {
			sess.close()
			return err
		}
	}

	d.mu.Lock()
	if d.gen != gen {
		d.mu.Unlock()
		sess.close()
		return errSuperseded
	}
	d.sess = sess
	d.mu.Unlock()

	if sess.ctrl != nil {
		sess.ctrl.start()
	}
	if sess.act != nil {
		sess.act.start()
	}
	return nil
}

// Ping 测试 rosbridge 连通性。
//
// 有匹配的活连接时复用该会话调用 rosapi/topics；否则建立临时连接，调用一次
// 后立即关闭。rosapi 是 rosbridge_suite 自带的节点，调用成功说明 WebSocket
// 与 ROS 图都可达。
func (d *Driver) Ping(protocolJSON string) error {
	cfg, err := ParseConfig(protocolJSON)
	if err != nil {
		return err
	}

	if s := d.current(); s != nil && s.cli.isConnected() && sameEndpoint(s.cfg.URL, cfg.URL) {
		return pingVia(s.cli)
	}

	cli, err := dialClient(cfg.URL, connectTimeout)
	if err != nil {
		return fmt.Errorf("ros2: 连接 rosbridge 失败: %w", err)
	}
	defer cli.close()
	return pingVia(cli)
}

func pingVia(cli *client) error {
	ctx, cancel := context.WithTimeout(context.Background(), serviceTimeout)
	defer cancel()
	if _, err := cli.callService(ctx, "/rosapi/topics", map[string]any{}); err != nil {
		return fmt.Errorf("ros2: rosbridge 可达但 rosapi 调用失败（请确认 rosbridge_suite 完整启动）: %w", err)
	}
	return nil
}

// Read 从订阅缓存读取点位值。只有链路级失败才返回 error。
func (d *Driver) Read(addrs []driver.DeviceAddress) ([]driver.ReadResult, error) {
	s := d.current()
	if s == nil {
		return nil, errNotConnected
	}
	if !s.cli.isConnected() {
		return nil, fmt.Errorf("%w: %s", errNotConnected, s.cli.errString())
	}

	now := time.Now()
	out := make([]driver.ReadResult, len(addrs))
	// 同一 topic 的多个点位共用一次快照查询，避免逐点加读锁。
	type topicSnap struct {
		msg   any
		at    time.Time
		srcMS int64
		ok    bool
	}
	snaps := make(map[string]topicSnap, len(s.cfg.Topics))
	for i := range addrs {
		a := &addrs[i]
		r := driver.ReadResult{
			DeviceAddressID: a.ID,
			DataType:        a.DataType,
			Kind:            typeKind(a.DataType),
		}

		if isActionAddress(a.Name) {
			if s.act == nil {
				r.Quality = driver.QualityBadAddress
				out[i] = r
				continue
			}
			addr, err := parseActionAddress(a.Name)
			if err != nil {
				r.Quality = driver.QualityBadAddress
				out[i] = r
				continue
			}
			ar := s.act.read(addr, a.DataType)
			ar.DeviceAddressID = a.ID
			out[i] = ar
			continue
		}

		addr, err := s.parseAddr(a.Name)
		if err != nil {
			r.Quality = driver.QualityBadAddress
			out[i] = r
			continue
		}
		if !s.topicSet[addr.Topic] {
			r.Quality = driver.QualityBadAddress
			if s.limiter.allow("topic:"+addr.Topic, time.Minute) {
				logf("点位 %q 引用了未订阅的 topic %q", a.Name, addr.Topic)
			}
			out[i] = r
			continue
		}

		snap, seen := snaps[addr.Topic]
		if !seen {
			msg, at, srcMS, ok := s.snapshot(addr.Topic)
			snap = topicSnap{msg: msg, at: at, srcMS: srcMS, ok: ok}
			snaps[addr.Topic] = snap
		}
		if !snap.ok {
			r.Quality = driver.QualityBadStale
			out[i] = r
			continue
		}
		// 与事件推送共用同一个逐点渲染器，保证降级前后提取/格式化/时间语义一致。
		out[i] = renderPoint(streamPoint{
			id:       a.ID,
			dataType: a.DataType,
			addr:     addr,
		}, snap.msg, snap.at, now, snap.srcMS, s.staleWindow(addr.Topic))
	}
	return out, nil
}

// IsConnected 报告 rosbridge 链路是否可用。
func (d *Driver) IsConnected() bool {
	s := d.current()
	return s != nil && s.cli.isConnected()
}

// MatchConnection 见 driver.ConnectionMatcher：复用正持有同一 rosbridge 的会话。
func (d *Driver) MatchConnection(protocolJSON string) bool {
	cfg, err := ParseConfig(protocolJSON)
	if err != nil {
		return false
	}
	s := d.current()
	return s != nil && s.cli.isConnected() && sameEndpoint(s.cfg.URL, cfg.URL)
}

// Close 关闭连接并清空会话。自增辈分，让仍在拨号/订阅中的 Connect 放弃安装。
func (d *Driver) Close() error {
	d.mu.Lock()
	s := d.sess
	d.sess = nil
	d.gen++
	d.mu.Unlock()
	if s != nil {
		s.close()
	}
	return nil
}

func (d *Driver) current() *session {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.sess
}
