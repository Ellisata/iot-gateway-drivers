// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package iec104

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// 客户端内务参数。
const (
	// apciAckWindow 收到多少个 I 帧后立即发 S 帧确认（k/w 的简化：只收不批量发）。
	apciAckWindow = 8
	// ackDelay 小批量 I 帧的最长未确认时间（远小于 t2=10s）。
	ackDelay = 1 * time.Second
	// readTick 读取协程的读截止/内务节拍。
	readTick = 1 * time.Second
	// minGIInterval 两次总召唤请求之间的最小间隔（周期召唤与 Read 触发共用）。
	// 取 30s 而不是 10s：一个配错的 IOA 每次 Read 都缺值，若每 10s 就补发一次
	// 总召唤并等待，慢频率分组会被周期性拖住；30s 足以发现新增点位，又不至于
	// 把轮询周期打乱。
	minGIInterval = 30 * time.Second
	// readGIWait Read 等待在途/新发总召唤的上限。取 2s 是为了低于 SDK 复用 ping
	// 会话的 3s TryLock 预算：Read 长时间持有插件会话锁会让「测试连接」落到
	// 临时实例并可能撞上站端的单连接限制。
	readGIWait = 2 * time.Second
	// warnTTL 同一条去重日志重新出现的间隔。
	warnTTL = 10 * time.Minute
	// commandDrainGrace 命令结束后的迟到确认隔离期：吸收站端在 act-con 之后
	// 补发的 act-term / 重复确认，避免它们被下一条同 key 命令误认。
	commandDrainGrace = 1 * time.Second
)

var (
	errClientClosed   = errors.New("iec104: 连接已关闭")
	errCommandBusy    = errors.New("iec104: 已有控制命令在途")
	errCommandTimeout = errors.New("iec104: 命令确认超时")
)

// cacheEntry 某个 (IOA, ASDU 类型) 的最近值。
//
// **按类型分开存**而不是一个 IOA 只留一条：标准里 IOA 在站端内唯一，一个
// IOA 只会有一种监测类型；但模拟器与个别演示站端会把同一个 IOA 同时放进
// 多种类型发（如 HSL 的 IEC104 模拟器对 IOA 0..99 同时发单点、双点、归一化、
// 标度化、短浮点、32 位位串）。只留最后一条时，后到的类型会静默盖掉前面的值
// —— 表现为"所有点位都是 0"（最后那批位串恰好全 0），而单点明明是 1。
// 分开存之后，Read 按点位配置的类型选对应那一条（见 pickEntry）。
//
// 类型本身由外层 map 的键携带（cacheEntry 不再重复保存 typeID）。
type cacheEntry struct {
	val     value
	quality int
	at      time.Time
}

// commandKey 一条控制命令的身份。IEC104 没有事务号，确认帧只带（类型, IOA），
// S/E 位用来区分同一个 IOA 的选择步与执行步。
type commandKey struct {
	ioa      uint32
	typeID   byte
	selected bool
}

// commandOutcome 站端对命令的确认结果（COT 与 P/N 位）。
type commandOutcome struct {
	cause    byte
	negative bool
}

// pendingCommand 在途命令。done 缓冲 1，路由侧只做非阻塞投递。
type pendingCommand struct {
	key       commandKey
	done      chan commandOutcome
	delivered bool
}

// giState 总召唤状态。全部字段在 client.stateMu 下读写。
type giState struct {
	inProgress       bool
	startedAt        time.Time
	done             chan struct{} // inProgress 时非 nil，结束/超时/否定时关闭
	lastRequestAt    time.Time
	lastTermAt       time.Time
	unsupportedUntil time.Time
}

// client 一条 IEC104 TCP 连接。
//
// 并发约定：
//   - writeMu 保护 ns 与 socket 写；
//   - stateMu 保护 nr、未确认计数、快照、总召唤状态、testCh 通知；
//   - **任何路径都不得在持 stateMu 时写 socket**（先算完、放锁、再取 writeMu）；
//   - 读取协程从不调用 Connect/Read/Close，也不碰插件会话锁。
type client struct {
	cfg  *Config
	conn net.Conn
	br   *bufio.Reader

	connected atomic.Bool
	closed    atomic.Bool

	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}

	startOnce sync.Once
	startCh   chan struct{}

	writeMu  sync.Mutex
	ns       uint16
	lastSend time.Time

	stateMu      sync.Mutex
	nr           uint16
	unacked      int
	lastAck      time.Time
	lastRecv     time.Time
	awaitingTest time.Time // 非零 = 已发 TESTFR act、等待 con
	cache        map[uint32]map[byte]cacheEntry
	gi           giState
	cacheSig     chan struct{}
	testCh       chan struct{}

	// pending 单条在途控制命令；drainUntil 各 key 的迟到确认隔离截止时间。
	// 插件会话锁已把同连接的 Read/Write 串行化，这里再兜一层保证确认帧
	// 只有一个等待者。
	pending    *pendingCommand
	drainUntil map[commandKey]time.Time

	warnMu sync.Mutex
	warned map[string]time.Time

	errMu sync.Mutex
	err   error
}

// dial 建立 TCP 连接并启动读取协程。此时尚未做 STARTDT 握手，调用方须再调 start。
func dial(cfg *Config) (*client, error) {
	if cfg == nil {
		return nil, errors.New("iec104: 配置为空")
	}
	if cfg.Host == "" {
		return nil, errors.New("iec104: host 未配置")
	}
	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	conn, err := net.DialTimeout("tcp", addr, cfg.Timeout)
	if err != nil {
		return nil, fmt.Errorf("iec104: 连接 %s 失败: %w", addr, err)
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true) // 报文短小，攒包只会增加往返延迟
	}

	now := time.Now()
	c := &client{
		cfg:        cfg,
		conn:       conn,
		br:         bufio.NewReaderSize(conn, 512),
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
		startCh:    make(chan struct{}),
		cache:      make(map[uint32]map[byte]cacheEntry),
		drainUntil: make(map[commandKey]time.Time),
		cacheSig:   make(chan struct{}, 1),
		testCh:     make(chan struct{}, 1),
		lastSend:   now,
		lastAck:    now,
		lastRecv:   now,
		warned:     make(map[string]time.Time),
	}
	go c.readLoop()
	return c, nil
}

// start 发送 STARTDT act 并等待 con。
func (c *client) start(timeout time.Duration) error {
	if timeout <= 0 {
		timeout = c.cfg.Timeout
	}
	if err := c.writeFrame(encodeUFrame(uStartDTAct)); err != nil {
		c.fail(fmt.Errorf("iec104: 发送 STARTDT 失败: %w", err))
		return err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-c.startCh:
		c.connected.Store(true)
		return nil
	case <-c.stopCh:
		if err := c.Err(); err != nil {
			return err
		}
		return errClientClosed
	case <-timer.C:
		err := fmt.Errorf("iec104: STARTDT 确认超时（%s）", timeout)
		c.fail(err)
		return err
	}
}

// IsConnected 报告链路是否可用。
func (c *client) IsConnected() bool {
	return c != nil && c.connected.Load() && !c.closed.Load()
}

// Err 返回首次链路错误。
func (c *client) Err() error {
	if c == nil {
		return errClientClosed
	}
	c.errMu.Lock()
	defer c.errMu.Unlock()
	return c.err
}

// Close 关闭连接并等待读取协程退出（尽力而为，绝不无限等待）。
func (c *client) Close() error {
	if c == nil {
		return nil
	}
	c.fail(errClientClosed)
	select {
	case <-c.doneCh:
	case <-time.After(2 * time.Second):
	}
	return nil
}

// fail 记录错误、置未连接、关闭 socket 与 stopCh（幂等）。
func (c *client) fail(err error) {
	c.errMu.Lock()
	if c.err == nil {
		c.err = err
	}
	c.errMu.Unlock()

	c.connected.Store(false)
	c.stopOnce.Do(func() {
		c.closed.Store(true)
		close(c.stopCh)
		if c.conn != nil {
			_ = c.conn.Close()
		}
	})
}

func (c *client) isStopped() bool {
	select {
	case <-c.stopCh:
		return true
	default:
		return false
	}
}

// readLoop 读取协程。任何 panic 都在这里兜住 —— 它不在 driversdk 的 RPC
// recover 范围内，漏掉会带走整个插件进程。
func (c *client) readLoop() {
	defer close(c.doneCh)
	defer func() {
		if r := recover(); r != nil {
			logf("读取协程 panic: %v\n%s", r, debug.Stack())
			c.fail(fmt.Errorf("iec104: 读取协程 panic: %v", r))
		}
	}()

	for {
		if c.isStopped() {
			return
		}
		_ = c.conn.SetReadDeadline(time.Now().Add(readTick))
		a, err := readAPDU(c.br)
		if err != nil {
			if c.isStopped() {
				return
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				if !c.housekeeping() {
					return
				}
				continue
			}
			c.fail(fmt.Errorf("iec104: 读取失败: %w", err))
			return
		}
		c.handleAPDU(a)
		// 每帧之后也跑一次内务：站端持续上送自发/周期数据时读截止永远不会
		// 触发，只靠超时路径会让周期总召唤、总召唤超时与保活判定无限期推迟
		// （终止帧丢失时 gi.inProgress 会一直挂着，缺值 Read 每次都要等满）。
		if !c.housekeeping() {
			return
		}
	}
}

// handleAPDU 分派一个完整 APDU。
func (c *client) handleAPDU(a apdu) {
	now := time.Now()
	c.stateMu.Lock()
	c.lastRecv = now
	c.awaitingTest = time.Time{}
	c.stateMu.Unlock()

	switch {
	case a.isU():
		c.handleU(a)
	case a.isS():
		// 对端确认了我们发过的 I 帧。本驱动不维护发送窗口、不做重传：
		// 总召唤与命令都靠各自的超时兜底。
	case a.isI():
		c.handleI(a)
	}
}

func (c *client) handleU(a apdu) {
	switch a.uFunc() {
	case uStartDTCon:
		c.startOnce.Do(func() { close(c.startCh) })
		c.connected.Store(true)
		logf("数据传送已启动（STARTDT con）")
	case uStartDTAct:
		c.sendU(uStartDTCon)
	case uTestFRCon:
		c.notifyTest()
	case uTestFRAct:
		c.sendU(uTestFRCon)
	case uStopDTAct:
		c.sendU(uStopDTCon)
		logf("对端请求停止数据传送（STOPDT act）")
	case uStopDTCon:
		logDebug("STOPDT con")
	default:
		logDebug("未知 U 帧功能码 0x%02X", a.uFunc())
	}
}

func (c *client) handleI(a apdu) {
	ns := a.ns()
	var seqBad bool
	var expected uint16
	var unacked int

	c.stateMu.Lock()
	expected = c.nr
	if ns != expected {
		seqBad = true
	}
	c.nr = seqInc(ns)
	c.unacked++
	unacked = c.unacked
	c.stateMu.Unlock()

	if seqBad {
		c.warnOnce("seq", "接收序号不连续：期望 %d，收到 %d（已重新对齐）", expected, ns)
	}

	c.processASDU(a.asdu)

	if unacked >= apciAckWindow {
		c.sendAck()
	}
}

// processASDU 解析一条 ASDU 并把监测值写入快照。
func (c *client) processASDU(raw []byte) {
	as, err := parseASDU(raw, c.cfg.CommonAddressSize)
	if err != nil {
		c.warnOnce("asdu:"+err.Error(), "ASDU 解析失败（已丢弃）：%v", err)
		return
	}
	// CA 不在配置里（包括非法的 CA=0）一律丢弃：标准里 CA 0 不是合法站地址，
	// 放行它只会把配错 CA 或混入的异常帧静默写进缓存。
	if as.header.CA != c.cfg.CommonAddress {
		logDebug("忽略 CA=%d 的 ASDU（配置 CA=%d）", as.header.CA, c.cfg.CommonAddress)
		return
	}
	// COT 的 Test 位（0x40）：链路测试报文，不参与应用层处理。
	if as.header.Test {
		logDebug("忽略测试帧（类型 %d COT=%d）", as.header.TypeID, as.header.Cause)
		return
	}

	// 控制命令的确认/终止回帧与命令同型，先路由给等待中的 Write ——
	// 绝不能当监测值写进快照（CommandConfirmNotCached 用例钉住这一点）。
	if isCommandType(as.header.TypeID) {
		c.routeCommand(as)
		return
	}

	switch as.header.TypeID {
	case typeCICNA1:
		c.handleGI(as.header)
		return
	case typeMEI:
		logf("站端初始化结束（M_EI_NA_1，COT=%d）", as.header.Cause)
		return
	}

	decoded := as.decode(c.cfg)
	if len(decoded) == 0 {
		return
	}
	now := time.Now()
	c.stateMu.Lock()
	for _, d := range decoded {
		byType := c.cache[d.IOA]
		if byType == nil {
			byType = make(map[byte]cacheEntry, 1)
			c.cache[d.IOA] = byType
		}
		byType[as.header.TypeID] = cacheEntry{val: d.Val, quality: d.Quality, at: now}
	}
	c.stateMu.Unlock()
	c.signalCache()
}

// handleGI 处理总召唤的确认/终止/否定。
func (c *client) handleGI(h asduHeader) {
	switch {
	case h.Cause == cotActTerm:
		c.stateMu.Lock()
		// 终止帧即使晚于本地总召唤超时也算数：下一次 Read 据此可以把「站里
		// 确实没有这个 IOA」判成 BadAddress，而不是永远停留在 BadComms。
		c.gi.lastTermAt = time.Now()
		if c.gi.inProgress {
			c.gi.inProgress = false
			if c.gi.done != nil {
				close(c.gi.done)
				c.gi.done = nil
			}
		}
		c.stateMu.Unlock()
		logDebug("总召唤结束（CA=%d）", h.CA)
	case h.Cause == cotActCon && h.Negative:
		c.abortGI(true)
		c.warnOnce("gi-neg", "站端否定总召唤（COT=7 P/N=1），5 分钟内不再重试")
	case h.Cause >= cotUnknownType && h.Cause <= cotUnknownIOA:
		c.abortGI(true)
		c.warnOnce("gi-unknown", "站端不认识总召唤（COT=%d），5 分钟内不再重试", h.Cause)
	case h.Cause == cotActCon:
		logDebug("总召唤已确认（CA=%d）", h.CA)
	default:
		logDebug("总召唤帧 COT=%d P/N=%v", h.Cause, h.Negative)
	}
}

// requestGI 请求一次总召唤。
//
// 返回的 channel 在本次总召唤终止/否定/超时时关闭；force=false 时受
// minGIInterval 与「站不支持」退避约束。
func (c *client) requestGI(force bool) chan struct{} {
	now := time.Now()

	c.stateMu.Lock()
	if c.gi.inProgress {
		done := c.gi.done
		c.stateMu.Unlock()
		return done
	}
	if now.Before(c.gi.unsupportedUntil) {
		c.stateMu.Unlock()
		return nil
	}
	if !force && !c.gi.lastRequestAt.IsZero() && now.Sub(c.gi.lastRequestAt) < minGIInterval {
		c.stateMu.Unlock()
		return nil
	}
	done := make(chan struct{})
	c.gi.inProgress = true
	c.gi.startedAt = now
	c.gi.done = done
	c.gi.lastRequestAt = now
	c.stateMu.Unlock()

	asdu := buildInterrogation(c.cfg.CommonAddress, c.cfg.CommonAddressSize, c.cfg.OriginatorAddress)
	if err := c.sendIFrame(asdu); err != nil {
		c.abortGI(false)
		c.fail(fmt.Errorf("iec104: 发送总召唤失败: %w", err))
		return done
	}
	logDebug("已发送总召唤（CA=%d）", c.cfg.CommonAddress)
	return done
}

// abortGI 结束在途总召唤，可选地进入「站不支持」退避。
func (c *client) abortGI(backoff bool) {
	now := time.Now()
	c.stateMu.Lock()
	if c.gi.inProgress {
		c.gi.inProgress = false
		if c.gi.done != nil {
			close(c.gi.done)
			c.gi.done = nil
		}
	}
	if backoff {
		c.gi.unsupportedUntil = now.Add(giUnsupportedBackoffDuration)
	}
	c.stateMu.Unlock()
}

// housekeeping 读取循环的内务：S 帧确认、TESTFR 保活、总召唤超时与周期召唤。
// 读超时与每帧处理后各调用一次（全部判断基于时间戳，重复调用无副作用）。
// 返回 false 表示链路已判定不可用，读取协程应退出。
func (c *client) housekeeping() bool {
	if c.isStopped() {
		return false
	}
	now := time.Now()

	var needAck, needTest, testFailed, needGI, giTimedOut bool
	var nr uint16

	c.stateMu.Lock()
	nr = c.nr
	if !c.awaitingTest.IsZero() && now.Sub(c.awaitingTest) > c.cfg.Timeout {
		testFailed = true
	}
	if c.unacked > 0 && now.Sub(c.lastAck) >= ackDelay {
		needAck = true
		c.unacked = 0
		c.lastAck = now
	}
	if !testFailed && c.awaitingTest.IsZero() && now.Sub(c.lastRecv) >= c.cfg.TestFrameInterval {
		needTest = true
		c.awaitingTest = now
	}
	if c.gi.inProgress && now.Sub(c.gi.startedAt) > c.cfg.GITimeout {
		c.gi.inProgress = false
		giTimedOut = true
		if c.gi.done != nil {
			close(c.gi.done)
			c.gi.done = nil
		}
	}
	if c.cfg.GIInterval > 0 && !c.gi.inProgress && !now.Before(c.gi.unsupportedUntil) {
		base := c.gi.lastRequestAt
		if base.IsZero() || now.Sub(base) >= c.cfg.GIInterval {
			needGI = true
		}
	}
	c.stateMu.Unlock()

	if testFailed {
		c.fail(fmt.Errorf("iec104: TESTFR 保活超时（%s 内无任何帧）", c.cfg.Timeout))
		return false
	}
	if giTimedOut {
		c.warnOnce("gi-timeout", "总召唤在 %s 内未收到终止帧，缺值按通信级处理", c.cfg.GITimeout)
	}
	if needAck {
		c.sendFrame(encodeSFrame(nr))
	}
	if needTest {
		c.sendU(uTestFRAct)
	}
	if needGI {
		c.requestGI(true)
	}
	return !c.isStopped()
}

// TestFR 主动做一次 TESTFR 链路测试（Ping 复用活连接时使用）。
func (c *client) TestFR(timeout time.Duration) error {
	if !c.IsConnected() {
		return fmt.Errorf("iec104: 未连接")
	}
	if timeout <= 0 {
		timeout = c.cfg.Timeout
	}
	select { // 丢弃上一轮保活残留的 con
	case <-c.testCh:
	default:
	}
	if err := c.writeFrame(encodeUFrame(uTestFRAct)); err != nil {
		c.fail(fmt.Errorf("iec104: 发送 TESTFR 失败: %w", err))
		return err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-c.testCh:
		return nil
	case <-c.stopCh:
		return errClientClosed
	case <-timer.C:
		return fmt.Errorf("iec104: TESTFR 无应答（%s）", timeout)
	}
}

// ioKind 一次快照查询的键：IOA + 点位配置的 Kind（空串表示未配置类型）。
//
// 键里必须带 Kind：非标站端会把同一 IOA 发在多种 ASDU 类型下，当两个点位
// 配在同一个 IOA 却要读不同类别时，只用 IOA 做键会让后处理的点位覆盖前一个，
// 两个点位都读到同一条记录。
type ioKind struct {
	ioa  uint32
	kind string
}

// snapshot 取出若干查询键的当前值（pickEntry 按 Kind 在同一个 IOA 的多种
// ASDU 类型里选值）。
func (c *client) snapshot(keys []ioKind) map[ioKind]cacheEntry {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	out := make(map[ioKind]cacheEntry, len(keys))
	for _, k := range keys {
		byType, ok := c.cache[k.ioa]
		if !ok {
			continue
		}
		if e, _, ok := pickEntry(byType, k.kind); ok {
			out[k] = e
		}
	}
	return out
}

// pickEntry 从同一个 IOA 的多种 ASDU 类型里选一条值。
//
// 标准站端 IOA 唯一，byType 只有一条，这里直接返回它。多种类型是模拟器/
// 演示站端的非标行为，选法按两条规则依次生效：
//
//  1. 优先选与点位 Kind 相符的类型（Boolean 点位读单点/双点、Float 点位读
//     短浮点/归一化…），避免"点位配成开关量却拿到位串值";
//  2. 同一 Kind 有多个类型候选时，按 typePreference 的固定优先级选
//     （单点优先于双点、短浮点优先于归一化…），而不是"谁最后到选谁" ——
//     HSL 模拟器每种类型都从 IOA 0 开始、后发的位串全 0，按时间选会永远
//     得到 0；按固定优先级选才能拿到单点里的 1。
//
// 没有与 Kind 相符的类型时退化为按类型优先级在全集里选（与 kind 为空相同），
// 保证点位仍能拿到某个值而不是恒缺值。
func pickEntry(byType map[byte]cacheEntry, kind string) (cacheEntry, byte, bool) {
	if len(byType) == 0 {
		return cacheEntry{}, 0, false
	}

	var (
		best     cacheEntry
		bestType byte
		bestRank int
		found    bool
	)
	for typeID, e := range byType {
		if kind != "" && scanTypeKind(typeID) != kind {
			continue
		}
		rank := typePreference(typeID)
		switch {
		case !found:
		case rank < bestRank:
		case rank == bestRank && e.at.After(best.at):
		case rank == bestRank && e.at.Equal(best.at) && typeID < bestType:
		default:
			continue
		}
		best, bestType, bestRank, found = e, typeID, rank, true
	}
	if found {
		return best, bestType, true
	}
	if kind != "" {
		return pickEntry(byType, "")
	}
	return cacheEntry{}, 0, false
}

// typePreference 同一 IOA 出现多种 ASDU 类型时，点位扫描与兜底选值的优先级；
// 数值越小越优先。真实站端 IOA 唯一，这张表永远不会生效。
//
// 顺序的依据是"点位配置了某种 Kind 时最希望拿到哪一种表示"：
//   - Boolean：单点（M_SP）比双点（M_DP）直接，双点还带中间/不确定状态；
//   - Float：短浮点（M_ME_NC）是精确值，归一化（M_ME_NA/ND）是缩放值；
//   - 整数：标度化测量值（M_ME_NB）比步位置（M_ST）更常用；
//   - 无符号：32 位位串（M_BO）、累计量（M_IT）、打包信息（M_PS）依次往后。
func typePreference(typeID byte) int {
	switch typeID {
	case typeMSPNA1, typeMSPTA1, typeMSPTB1:
		return 0
	case typeMDPNA1, typeMDPTA1, typeMDPTB1:
		return 1
	case typeMMENC1, typeMMETC1, typeMMETF1:
		return 2
	case typeMMENA1, typeMMETA1, typeMMETD1, typeMMEND1:
		return 3
	case typeMMENB1, typeMMETB1, typeMMETE1:
		return 4
	case typeMSTNA1, typeMSTTA1, typeMSTTB1:
		return 5
	case typeMBONA1, typeMBOTA1, typeMBOTB1:
		return 6
	case typeMITNA1, typeMITTA1, typeMITTB1:
		return 7
	case typeMPSNA1:
		return 8
	default:
		return 9
	}
}

// scanTypeKind 返回某种 ASDU 类型映射出的点位 Kind（Boolean/Int/UInt/Float…）。
// 非监测类型（总召唤、初始化结束等）返回空串。
func scanTypeKind(typeID byte) string {
	common := commonTypeOfScanType(typeID)
	if common == "" {
		return ""
	}
	internal, ok := LookupCommonType(common)
	if !ok {
		return ""
	}
	return typeKind(internal)
}

// collectForScan 点位扫描用：触发（或加入）一次总召唤，等到终止帧、截止时刻
// 或链路关闭，然后返回全部已缓存点位的快照。
//
// 返回的 incomplete 表示总召唤没在 deadline 之前结束（站点点数多时是正常现象，
// 调用方应带上部分结果并把 PointScanResult.Incomplete 置位）；rejected 表示
// 站端否定/不认识总召唤（COT=44..47 或 P/N=1），此时缓存里只有此前自发上送的点。
//
// 不占用插件会话锁：只借 client 自己的 stateMu/writeMu 操作，读取协程与采集侧
// 的 Read 可以并行进行。这也是为什么不把这段等待放进 Session.Do —— 一次总召唤
// 最长可等到网关预算（约 7s），持锁等待会把该设备的采集整个卡住。
func (c *client) collectForScan(deadline time.Time) (map[uint32]map[byte]cacheEntry, bool, bool) {
	// force=true：扫描是用户显式动作，总召唤刚结束也再要一份全量的。
	// 站端最近拒绝过总召唤（5 分钟退避）时返回 nil，不重试。
	done := c.requestGI(true)

	incomplete := false
	if done != nil {
		timer := time.NewTimer(time.Until(deadline))
		select {
		case <-done: // 终止帧 / 否定 / 超时（client 内部 GITimeout）都关闭它
		case <-timer.C:
			incomplete = true
		case <-c.stopCh:
			incomplete = true
		}
		timer.Stop()
	}

	c.stateMu.Lock()
	rejected := time.Now().Before(c.gi.unsupportedUntil)
	c.stateMu.Unlock()

	return c.snapshotAll(), incomplete, rejected
}

// snapshotAll 复制全部已缓存点位（点位扫描用）。
//
// 内层 map 也复制：快照离开 stateMu 之后仍会被读取，共享内层 map 会让读取方
// 与写入协程产生数据竞争。
func (c *client) snapshotAll() map[uint32]map[byte]cacheEntry {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	out := make(map[uint32]map[byte]cacheEntry, len(c.cache))
	for ioa, byType := range c.cache {
		cp := make(map[byte]cacheEntry, len(byType))
		for typeID, e := range byType {
			cp[typeID] = e
		}
		out[ioa] = cp
	}
	return out
}

// awaitValues 等待缺值点位被总召唤/自发帧填上，最多 budget。
//
// 若距上次总召唤请求已超过 minGIInterval（或从未请求过），补发一次总召唤；
// 否则只等在途召唤或自发更新，不再制造额外往返。返回最新快照。
func (c *client) awaitValues(keys []ioKind, budget time.Duration) map[ioKind]cacheEntry {
	snap := c.snapshot(keys)
	if allPresent(snap, keys) {
		return snap
	}

	now := time.Now()
	c.stateMu.Lock()
	inProgress := c.gi.inProgress
	done := c.gi.done
	lastReq := c.gi.lastRequestAt
	unsupported := now.Before(c.gi.unsupportedUntil)
	c.stateMu.Unlock()

	switch {
	case inProgress:
		// 等这个在途总召唤
	case !unsupported && (lastReq.IsZero() || now.Sub(lastReq) >= minGIInterval):
		done = c.requestGI(false)
	default:
		return snap
	}

	timer := time.NewTimer(budget)
	defer timer.Stop()
	for {
		select {
		case <-c.cacheSig:
			snap = c.snapshot(keys)
			if allPresent(snap, keys) {
				return snap
			}
		case <-done:
			return c.snapshot(keys)
		case <-timer.C:
			return c.snapshot(keys)
		case <-c.stopCh:
			return c.snapshot(keys)
		}
	}
}

// missingQuality 返回「总召唤已完成后仍缺值」应使用的质量码。
func (c *client) missingQuality() int {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.gi.inProgress {
		return driver.QualityBadComms
	}
	if !c.gi.lastTermAt.IsZero() {
		return driver.QualityBadAddress
	}
	return driver.QualityBadComms
}

func (c *client) signalCache() {
	select {
	case c.cacheSig <- struct{}{}:
	default:
	}
}

func (c *client) notifyTest() {
	select {
	case c.testCh <- struct{}{}:
	default:
	}
}

// ---- 控制命令 ----
//
// 单条在途：插件会话锁已把同一条连接的读/写调用串行化，这里再兜一层，
// 保证确认帧永远只有一个等待者。路由在读协程里执行，只做非阻塞投递。
//
// IEC104 没有事务号，确认帧只能按（类型, IOA, S/E）匹配；站端若把确认延迟
// 超过 commandDrainGrace，仍可能被下一条同 key 命令接收 —— 这是协议本身
// 的限制，不做绝对保证。

// beginCommand 登记在途命令。同 key 处于迟到确认隔离期时先等隔离结束。
func (c *client) beginCommand(key commandKey) (*pendingCommand, error) {
	for {
		c.stateMu.Lock()
		if c.pending != nil {
			c.stateMu.Unlock()
			return nil, errCommandBusy
		}
		until, draining := c.drainUntil[key]
		if draining && time.Now().Before(until) {
			c.stateMu.Unlock()
			timer := time.NewTimer(time.Until(until))
			select {
			case <-timer.C:
			case <-c.stopCh:
				timer.Stop()
				return nil, errClientClosed
			}
			continue
		}
		delete(c.drainUntil, key)
		p := &pendingCommand{key: key, done: make(chan commandOutcome, 1)}
		c.pending = p
		c.stateMu.Unlock()
		return p, nil
	}
}

// finishCommand 清在途命令并进入短暂的迟到确认隔离期。调用方不得持 stateMu。
func (c *client) finishCommand(p *pendingCommand) {
	now := time.Now()
	c.stateMu.Lock()
	if c.pending == p {
		c.pending = nil
	}
	if c.drainUntil == nil {
		c.drainUntil = make(map[commandKey]time.Time)
	}
	c.drainUntil[p.key] = now.Add(commandDrainGrace)
	for k, until := range c.drainUntil {
		if !now.Before(until) {
			delete(c.drainUntil, k)
		}
	}
	c.stateMu.Unlock()
}

// executeCommand 发一条命令 ASDU 并等待站端确认。
//
// 超时返回 errCommandTimeout：链路仍然健康，调用方按逐点失败处理，不返回
// 链路错误；发送失败/链路关闭才返回链路错误。
func (c *client) executeCommand(key commandKey, asdu []byte, timeout time.Duration) (commandOutcome, error) {
	p, err := c.beginCommand(key)
	if err != nil {
		return commandOutcome{}, err
	}
	if err := c.sendIFrame(asdu); err != nil {
		c.finishCommand(p)
		if c.isStopped() {
			if e := c.Err(); e != nil {
				return commandOutcome{}, e
			}
			return commandOutcome{}, errClientClosed
		}
		return commandOutcome{}, err
	}
	if timeout <= 0 {
		timeout = c.cfg.Timeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case out := <-p.done:
		c.finishCommand(p)
		return out, nil
	case <-c.stopCh:
		c.finishCommand(p)
		if e := c.Err(); e != nil {
			return commandOutcome{}, e
		}
		return commandOutcome{}, errClientClosed
	case <-timer.C:
		c.finishCommand(p)
		return commandOutcome{}, errCommandTimeout
	}
}

// routeCommand 读协程入口：把命令类型的确认帧投递给在途命令。
//
// 命中在途命令时按 COT 投递；同 key 处于隔离期的迟到确认直接丢弃；其余
// 命令回帧（例如其它主站的操作、未知 IOA）一律忽略。命令类型 ASDU 永远
// 不进监测缓存，由 processASDU 调用方直接 return。
func (c *client) routeCommand(as asdu) {
	switch as.header.Cause {
	case cotActCon, cotDeactCon, cotActTerm,
		cotUnknownType, cotUnknownCaus, cotUnknownCA, cotUnknownIOA:
	default:
		return
	}

	now := time.Now()
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	for _, o := range as.objects {
		selected, ok := commandSelectBit(as.header.TypeID, o.Element)
		if !ok {
			continue
		}
		key := commandKey{ioa: o.IOA, typeID: as.header.TypeID, selected: selected}
		if p := c.pending; p != nil && p.key == key && !p.delivered {
			p.delivered = true
			select {
			case p.done <- commandOutcome{cause: as.header.Cause, negative: as.header.Negative}:
			default: // 缓冲 1，理论上不会走到
			}
			return
		}
		if until, ok := c.drainUntil[key]; ok && now.Before(until) {
			return // 上一条命令的迟到确认，丢弃
		}
	}
}

func (c *client) sendAck() {
	c.stateMu.Lock()
	nr := c.nr
	c.unacked = 0
	c.lastAck = time.Now()
	c.stateMu.Unlock()
	c.sendFrame(encodeSFrame(nr))
}

func (c *client) sendU(fn byte) {
	c.sendFrame(encodeUFrame(fn))
}

// sendFrame 写一个 U/S 帧。
func (c *client) sendFrame(frame []byte) {
	if err := c.writeFrame(frame); err != nil && !c.isStopped() {
		c.fail(fmt.Errorf("iec104: 写帧失败: %w", err))
	}
}

// sendIFrame 写一个 I 帧，捎带当前 N(R) 并对齐未确认计数。
func (c *client) sendIFrame(asdu []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	if c.closed.Load() {
		return errClientClosed
	}
	ns := c.ns

	c.stateMu.Lock()
	nr := c.nr
	c.unacked = 0
	c.lastAck = time.Now()
	c.stateMu.Unlock()

	frame, err := encodeIFrame(ns, nr, asdu)
	if err != nil {
		return err
	}
	if err := c.writeLocked(frame); err != nil {
		return err
	}
	c.ns = seqInc(ns)
	return nil
}

// writeFrame 线程安全地写入一个已编码帧。
func (c *client) writeFrame(frame []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() {
		return errClientClosed
	}
	return c.writeLocked(frame)
}

// writeLocked 调用方须持有 writeMu。
func (c *client) writeLocked(frame []byte) error {
	_ = c.conn.SetWriteDeadline(time.Now().Add(c.cfg.Timeout))
	if _, err := c.conn.Write(frame); err != nil {
		return err
	}
	c.lastSend = time.Now()
	return nil
}

func (c *client) warnOnce(key, format string, args ...any) {
	now := time.Now()
	c.warnMu.Lock()
	if t, ok := c.warned[key]; ok && now.Sub(t) < warnTTL {
		c.warnMu.Unlock()
		return
	}
	c.warned[key] = now
	c.warnMu.Unlock()
	logf(format, args...)
}

func allPresent(snap map[ioKind]cacheEntry, keys []ioKind) bool {
	for _, k := range keys {
		if _, ok := snap[k]; !ok {
			return false
		}
	}
	return true
}
