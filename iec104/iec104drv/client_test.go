// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package iec104

import (
	"bufio"
	"encoding/json"
	"math"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// fakeValue 假站端在总召唤/自发帧里下发的一个对象。
type fakeValue struct {
	typeID  byte
	ioa     uint32
	element []byte
	cause   byte
}

// stationConn 假站端的一条连接（独立的 N(S)/N(R) 与写锁）。
type stationConn struct {
	s    *fakeStation
	conn net.Conn

	wmu    sync.Mutex
	ns, nr uint16
}

// fakeStation 极简 IEC104 站端：应答 STARTDT/TESTFR，响应总召唤。
type fakeStation struct {
	t      *testing.T
	ln     net.Listener
	caSize int
	ca     uint16

	mu         sync.Mutex
	main       *stationConn
	conns      int
	testFRs    int
	giReqs     int
	giNegative bool
	giTerm     bool
	values     []fakeValue
	closed     bool
	// startDTDelay 收到 STARTDT act 后延迟多久回 con（并发 Connect/Close
	// 用例用它把握手窗口拉长）。
	startDTDelay time.Duration

	// 控制命令应答行为（控制下发用例）。
	cmdNegative     bool          // 回 COT=actCon|P/N 否定
	cmdTermOnly     bool          // 只回 actTerm，不回 actCon
	cmdDeact        bool          // 回 deactCon
	cmdNoReply      bool          // 不回确认
	cmdDelay        time.Duration // 收到命令后延迟多久回
	cmdTermAfterCon bool          // actCon 之后再补一条 actTerm（触发迟到确认隔离）
	cmdDropConn     bool          // 收到命令后直接断开连接
	cmdReqs         []commandKey  // 收到过的命令（含 S/E 位）
}

// handleCommand 应答一条控制命令：回显同型元素与 S/E 位，按开关选择 COT。
func (s *fakeStation) handleCommand(sc *stationConn, as asdu) {
	s.mu.Lock()
	neg := s.cmdNegative
	termOnly := s.cmdTermOnly
	deact := s.cmdDeact
	noReply := s.cmdNoReply
	delay := s.cmdDelay
	termAfterCon := s.cmdTermAfterCon
	drop := s.cmdDropConn
	s.mu.Unlock()

	if drop {
		s.dropConn()
		return
	}
	for _, o := range as.objects {
		sel, _ := commandSelectBit(as.header.TypeID, o.Element)
		s.mu.Lock()
		s.cmdReqs = append(s.cmdReqs, commandKey{ioa: o.IOA, typeID: as.header.TypeID, selected: sel})
		s.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		if noReply {
			continue
		}
		cause := byte(cotActCon)
		switch {
		case deact:
			cause = cotDeactCon
		case termOnly && !sel:
			cause = cotActTerm
		}
		if neg {
			cause |= 0x80
		}
		confirm := mkASDU(as.header.TypeID, false, 1, cause, as.header.OA, s.ca, s.caSize,
			append(ioa3(o.IOA), o.Element...))
		_ = sc.sendIASDU(confirm)
		if termAfterCon && cause == cotActCon {
			term := mkASDU(as.header.TypeID, false, 1, cotActTerm, as.header.OA, s.ca, s.caSize,
				append(ioa3(o.IOA), o.Element...))
			_ = sc.sendIASDU(term)
		}
	}
}

func (s *fakeStation) cmdCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.cmdReqs)
}

func (s *fakeStation) lastCommand() (commandKey, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.cmdReqs) == 0 {
		return commandKey{}, false
	}
	return s.cmdReqs[len(s.cmdReqs)-1], true
}

func newFakeStation(t *testing.T) *fakeStation {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	s := &fakeStation{t: t, ln: ln, caSize: 2, ca: 1, giTerm: true}
	go s.acceptLoop()
	t.Cleanup(s.Close)
	return s
}

func (s *fakeStation) port() int { return s.ln.Addr().(*net.TCPAddr).Port }

func (s *fakeStation) acceptLoop() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		closed := s.closed
		s.mu.Unlock()
		if closed {
			_ = conn.Close()
			continue
		}
		go s.handle(conn)
	}
}

func (s *fakeStation) handle(conn net.Conn) {
	sc := &stationConn{s: s, conn: conn}
	s.mu.Lock()
	s.main = sc
	s.conns++
	s.mu.Unlock()
	defer conn.Close()

	br := bufio.NewReader(conn)
	for {
		a, err := readAPDU(br)
		if err != nil {
			return
		}
		switch {
		case a.isU():
			switch a.uFunc() {
			case uStartDTAct:
				s.mu.Lock()
				delay := s.startDTDelay
				s.mu.Unlock()
				if delay > 0 {
					time.Sleep(delay)
				}
				sc.sendU(uStartDTCon)
			case uTestFRAct:
				s.mu.Lock()
				s.testFRs++
				s.mu.Unlock()
				sc.sendU(uTestFRCon)
			case uStopDTAct:
				sc.sendU(uStopDTCon)
			}
		case a.isI():
			sc.wmu.Lock()
			sc.nr = seqInc(a.ns())
			sc.wmu.Unlock()

			as, err := parseASDU(a.asdu, s.caSize)
			if err != nil {
				continue
			}
			if as.header.TypeID == typeCICNA1 && as.header.Cause == cotActivation {
				s.mu.Lock()
				s.giReqs++
				s.mu.Unlock()
				sc.respondGI()
			}
			if isCommandType(as.header.TypeID) && as.header.Cause == cotActivation {
				s.handleCommand(sc, as)
			}
		}
	}
}

// sendU 写一个 U 帧。
func (sc *stationConn) sendU(fn byte) {
	_ = sc.writeFrame(encodeUFrame(fn))
}

// sendIASDU 用 I 帧写一条任意 ASDU。
func (sc *stationConn) sendIASDU(asdu []byte) error {
	sc.wmu.Lock()
	defer sc.wmu.Unlock()
	frame, err := encodeIFrame(sc.ns, sc.nr, asdu)
	if err != nil {
		return err
	}
	sc.ns = seqInc(sc.ns)
	return sc.writeLocked(frame)
}

func (sc *stationConn) writeFrame(frame []byte) error {
	sc.wmu.Lock()
	defer sc.wmu.Unlock()
	return sc.writeLocked(frame)
}

func (sc *stationConn) writeLocked(frame []byte) error {
	_ = sc.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, err := sc.conn.Write(frame)
	return err
}

func (sc *stationConn) respondGI() {
	s := sc.s
	s.mu.Lock()
	neg := s.giNegative
	term := s.giTerm
	values := append([]fakeValue(nil), s.values...)
	s.mu.Unlock()

	cause := byte(cotActCon)
	if neg {
		cause |= 0x80 // P/N 否定
	}
	confirm := mkASDU(typeCICNA1, false, 1, cause, 0, s.ca, s.caSize, append(ioa3(0), 20))
	_ = sc.sendIASDU(confirm)
	if neg {
		return
	}
	for _, v := range values {
		c := v.cause
		if c == 0 {
			c = cotIntrogen
		}
		el := append(ioa3(v.ioa), v.element...)
		_ = sc.sendIASDU(mkASDU(v.typeID, false, 1, c, 0, s.ca, s.caSize, el))
	}
	if term {
		_ = sc.sendIASDU(mkASDU(typeCICNA1, false, 1, cotActTerm, 0, s.ca, s.caSize, append(ioa3(0), 20)))
	}
}

func (s *fakeStation) addValues(values ...fakeValue) {
	s.mu.Lock()
	s.values = append(s.values, values...)
	s.mu.Unlock()
}

func (s *fakeStation) setValues(values []fakeValue) {
	s.mu.Lock()
	s.values = values
	s.mu.Unlock()
}

// push 以自发帧（COT=3）推一个对象到当前主连接。
func (s *fakeStation) push(v fakeValue) {
	s.mu.Lock()
	sc := s.main
	s.mu.Unlock()
	if sc == nil {
		s.t.Log("push: 还没有连接")
		return
	}
	cause := v.cause
	if cause == 0 {
		cause = cotSpontaneous
	}
	el := append(ioa3(v.ioa), v.element...)
	if err := sc.sendIASDU(mkASDU(v.typeID, false, 1, cause, 0, s.ca, s.caSize, el)); err != nil {
		s.t.Logf("push 失败: %v", err)
	}
}

// pushASDU 直接推一条完整 ASDU（用于 SQ=1 等特殊形状）。
func (s *fakeStation) pushASDU(asdu []byte) {
	s.mu.Lock()
	sc := s.main
	s.mu.Unlock()
	if sc != nil {
		_ = sc.sendIASDU(asdu)
	}
}

func (s *fakeStation) dropConn() {
	s.mu.Lock()
	sc := s.main
	s.mu.Unlock()
	if sc != nil {
		_ = sc.conn.Close()
	}
}

func (s *fakeStation) counts() (conns, testFRs, giReqs int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns, s.testFRs, s.giReqs
}

func (s *fakeStation) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	sc := s.main
	s.mu.Unlock()
	_ = s.ln.Close()
	if sc != nil {
		_ = sc.conn.Close()
	}
}

// ---- 测试辅助 ----

func (s *fakeStation) configJSON(t *testing.T, extra map[string]any) string {
	t.Helper()
	m := map[string]any{
		"host":                "127.0.0.1",
		"port":                s.port(),
		"commonAddress":       s.ca,
		"commonAddressSize":   s.caSize,
		"timeoutMs":           2000,
		"giIntervalMs":        0,
		"giTimeoutMs":         2000,
		"testFrameIntervalMs": 60000, // 测试期间不触发保活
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

func newTestDriver(t *testing.T, s *fakeStation, extra map[string]any) *iec104Driver {
	t.Helper()
	d := &iec104Driver{}
	if err := d.Connect(s.configJSON(t, extra)); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func readOne(t *testing.T, d *iec104Driver, name, dataType string) driver.ReadResult {
	t.Helper()
	out, err := d.Read([]driver.DeviceAddress{{ID: "a", Name: name, DataType: dataType}})
	if err != nil {
		t.Fatalf("Read(%q): %v", name, err)
	}
	if len(out) != 1 {
		t.Fatalf("Read 返回 %d 条，期望 1", len(out))
	}
	return out[0]
}

func floatElement(f float32, qds byte) []byte {
	return append(u32le(math.Float32bits(f)), qds)
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待超时：%s", what)
}

// ---- 端到端用例 ----

func TestConnectAndFirstRead(t *testing.T) {
	s := newFakeStation(t)
	s.addValues(fakeValue{typeID: typeMMENC1, ioa: 1001, element: floatElement(1.5, 0)})

	d := newTestDriver(t, s, nil)
	r := readOne(t, d, "1001", "Float")

	if r.Value != "1.5" || r.Kind != driver.KindFloat || r.Quality != driver.QualityGood {
		t.Fatalf("结果 = %+v，期望 1.5/Float/Good", r)
	}
	waitFor(t, time.Second, "总召唤请求", func() bool {
		_, _, gi := s.counts()
		return gi >= 1
	})
}

func TestMissingAfterGI(t *testing.T) {
	s := newFakeStation(t)
	s.addValues(fakeValue{typeID: typeMMENC1, ioa: 1001, element: floatElement(1.5, 0)})
	d := newTestDriver(t, s, nil)

	r := readOne(t, d, "9999", "Float")
	if r.Quality != driver.QualityBadAddress {
		t.Fatalf("不存在的 IOA 质量 = %d，期望 BadAddress", r.Quality)
	}
}

func TestGIUnsupported(t *testing.T) {
	s := newFakeStation(t)
	s.mu.Lock()
	s.giNegative = true
	s.mu.Unlock()
	s.addValues(fakeValue{typeID: typeMMENC1, ioa: 1001, element: floatElement(1.5, 0)})

	d := newTestDriver(t, s, nil)
	r := readOne(t, d, "1001", "Float")
	if r.Quality != driver.QualityBadComms {
		t.Fatalf("站否定总召唤时缺值质量 = %d，期望 BadComms", r.Quality)
	}
	if !d.IsConnected() {
		t.Fatal("站否定总召唤不应断链")
	}
}

func TestGITimeoutKeepsLink(t *testing.T) {
	s := newFakeStation(t)
	s.mu.Lock()
	s.giTerm = false
	s.mu.Unlock()
	s.addValues(fakeValue{typeID: typeMMENC1, ioa: 1001, element: floatElement(1.5, 0)})

	d := newTestDriver(t, s, map[string]any{"giTimeoutMs": 1000})

	// 数据能收到，只是缺终止帧。
	if r := readOne(t, d, "1001", "Float"); r.Value != "1.5" {
		t.Fatalf("数据点 = %+v", r)
	}
	r := readOne(t, d, "9999", "Float")
	if r.Quality != driver.QualityBadComms {
		t.Fatalf("总召唤超时后缺值质量 = %d，期望 BadComms", r.Quality)
	}
	if !d.IsConnected() {
		t.Fatal("总召唤超时不应断链")
	}
}

func TestSpontaneousUpdate(t *testing.T) {
	s := newFakeStation(t)
	s.addValues(fakeValue{typeID: typeMMENC1, ioa: 1001, element: floatElement(1.5, 0)})
	d := newTestDriver(t, s, nil)

	if r := readOne(t, d, "1001", "Float"); r.Value != "1.5" {
		t.Fatalf("初始值 = %+v", r)
	}
	s.push(fakeValue{typeID: typeMMENC1, ioa: 1001, element: floatElement(2.5, 0)})
	waitFor(t, time.Second, "自发更新", func() bool {
		return readOne(t, d, "1001", "Float").Value == "2.5"
	})
}

func TestUnknownTypeDoesNotBreakFrames(t *testing.T) {
	s := newFakeStation(t)
	s.addValues(fakeValue{typeID: typeMMENC1, ioa: 1001, element: floatElement(1.5, 0)})
	d := newTestDriver(t, s, nil)

	readOne(t, d, "1001", "Float")
	s.push(fakeValue{typeID: 58, ioa: 3000}) // 未收录的带时标命令：整条丢弃
	s.push(fakeValue{typeID: typeMMENC1, ioa: 3001, element: floatElement(3.5, 0)})

	waitFor(t, time.Second, "未知类型之后的正常帧", func() bool {
		return readOne(t, d, "3001", "Float").Value == "3.5"
	})
}

func TestLinkLoss(t *testing.T) {
	s := newFakeStation(t)
	s.addValues(fakeValue{typeID: typeMMENC1, ioa: 1001, element: floatElement(1.5, 0)})
	d := newTestDriver(t, s, nil)
	readOne(t, d, "1001", "Float")

	s.dropConn()
	waitFor(t, 2*time.Second, "断链", func() bool { return !d.IsConnected() })

	if _, err := d.Read([]driver.DeviceAddress{{ID: "a", Name: "1001", DataType: "Float"}}); err == nil {
		t.Fatal("断链后 Read 应返回 error")
	}
}

func TestReconnectClearsCache(t *testing.T) {
	s := newFakeStation(t)
	s.addValues(fakeValue{typeID: typeMMENC1, ioa: 1001, element: floatElement(1.5, 0)})
	d := newTestDriver(t, s, nil)
	readOne(t, d, "1001", "Float")

	s.setValues(nil)
	if err := d.Connect(s.configJSON(t, nil)); err != nil {
		t.Fatalf("重连: %v", err)
	}
	r := readOne(t, d, "1001", "Float")
	if r.Quality != driver.QualityBadAddress {
		t.Fatalf("重连后旧快照应被清空，质量 = %d", r.Quality)
	}
}

func TestPingReusesLiveConnection(t *testing.T) {
	s := newFakeStation(t)
	s.addValues(fakeValue{typeID: typeMMENC1, ioa: 1001, element: floatElement(1.5, 0)})
	cfg := s.configJSON(t, nil)
	d := newTestDriver(t, s, nil)
	readOne(t, d, "1001", "Float")

	if err := d.Ping(cfg); err != nil {
		t.Fatalf("Ping 活连接: %v", err)
	}
	conns, tests, _ := s.counts()
	if conns != 1 {
		t.Fatalf("Ping 复用了活连接，但假站看到 %d 条 TCP 连接", conns)
	}
	if tests < 1 {
		t.Fatal("Ping 应发送 TESTFR")
	}
	if !d.MatchConnection(cfg) {
		t.Fatal("同参数应 MatchConnection=true")
	}

	var other map[string]any
	_ = json.Unmarshal([]byte(cfg), &other)
	other["port"] = s.port() + 1
	b, _ := json.Marshal(other)
	if d.MatchConnection(string(b)) {
		t.Fatal("不同端口应 MatchConnection=false")
	}
	other["port"] = s.port()
	other["commonAddress"] = 2
	b, _ = json.Marshal(other)
	if d.MatchConnection(string(b)) {
		t.Fatal("不同 CA 应 MatchConnection=false")
	}
}

func TestPingTempInstance(t *testing.T) {
	s := newFakeStation(t)
	cfg := s.configJSON(t, nil)

	d := &iec104Driver{}
	if err := d.Ping(cfg); err != nil {
		t.Fatalf("临时实例 Ping: %v", err)
	}
	conns, tests, _ := s.counts()
	if conns != 1 {
		t.Fatalf("临时 Ping 应只建一条连接，实际 %d", conns)
	}
	if tests < 1 {
		t.Fatal("临时 Ping 应发送 TESTFR")
	}
}

func TestSQ1Values(t *testing.T) {
	s := newFakeStation(t)
	d := newTestDriver(t, s, nil)

	// SQ=1：IOA 2001 只出现一次，第二个对象 IOA 自动 +1。
	payload := append(ioa3(2001), floatElement(1.5, 0)...)
	payload = append(payload, floatElement(2.5, 0)...)
	s.pushASDU(mkASDU(typeMMENC1, true, 2, cotSpontaneous, 0, s.ca, s.caSize, payload))

	waitFor(t, time.Second, "SQ=1 值", func() bool {
		out, err := d.Read([]driver.DeviceAddress{
			{ID: "a", Name: "2001", DataType: "Float"},
			{ID: "b", Name: "2002", DataType: "Float"},
		})
		return err == nil && len(out) == 2 &&
			out[0].Value == "1.5" && out[1].Value == "2.5"
	})
}

func TestCAOneByte(t *testing.T) {
	s := newFakeStation(t)
	s.mu.Lock()
	s.caSize = 1
	s.ca = 200
	s.mu.Unlock()
	s.addValues(fakeValue{typeID: typeMMENC1, ioa: 1001, element: floatElement(1.5, 0)})

	d := newTestDriver(t, s, nil)
	if r := readOne(t, d, "1001", "Float"); r.Value != "1.5" {
		t.Fatalf("1 字节 CA 值 = %+v", r)
	}
}

func TestFloatBigEndianOption(t *testing.T) {
	s := newFakeStation(t)
	// 1.5 的网络字节序：3F C0 00 00
	s.addValues(fakeValue{typeID: typeMMENC1, ioa: 1001, element: []byte{0x3F, 0xC0, 0x00, 0x00, 0x00}})

	d := newTestDriver(t, s, map[string]any{"floatByteOrder": "BE"})
	if r := readOne(t, d, "1001", "Float"); r.Value != "1.5" {
		t.Fatalf("BE 浮点值 = %+v", r)
	}
}

// TestSameIOAMultipleTypes 非标站端（如 HSL 的 IEC104 模拟器）把同一个 IOA
// 发在多种 ASDU 类型下：点位应按自己配置的类型读对应那一类，而不是被后到的
// 类型静默覆盖。此前的单条缓存让最后的位串（全 0）盖掉了单点的 1，表现为
// "所有点位都是 0"。
func TestSameIOAMultipleTypes(t *testing.T) {
	s := newFakeStation(t)
	s.addValues(
		fakeValue{typeID: typeMSPNA1, ioa: 1001, element: []byte{0x01}},          // 单点：合
		fakeValue{typeID: typeMDPNA1, ioa: 1001, element: []byte{0x00}},          // 双点：0
		fakeValue{typeID: typeMMENC1, ioa: 1001, element: floatElement(3.5, 0)},  // 短浮点：3.5
		fakeValue{typeID: typeMBONA1, ioa: 1001, element: []byte{0, 0, 0, 0, 0}}, // 位串：0（最后到）
	)
	d := newTestDriver(t, s, nil)

	// 等四种类型都进入缓存，避免断言撞上总召唤应答尚在途中的时刻。
	waitFor(t, 2*time.Second, "四种 ASDU 类型进入缓存", func() bool {
		d.mu.RLock()
		c := d.client
		d.mu.RUnlock()
		if c == nil {
			return false
		}
		c.stateMu.Lock()
		defer c.stateMu.Unlock()
		return len(c.cache[1001]) == 4
	})

	if r := readOne(t, d, "1001", "Boolean"); r.Value != "1" || r.Quality != driver.QualityGood {
		t.Fatalf("Boolean 点位 = %+v，期望单点的 1/Good（不能被后到的位串覆盖）", r)
	}
	if r := readOne(t, d, "1001", "Float"); r.Value != "3.5" {
		t.Fatalf("Float 点位 = %+v，期望短浮点 3.5", r)
	}
	if r := readOne(t, d, "1001", "DWord"); r.Value != "0" {
		t.Fatalf("DWord 点位 = %+v，期望位串 0", r)
	}
	// 未配置类型时不猜：按固定优先级取最直接的那一类（单点），而不是最新到达的。
	if r := readOne(t, d, "1001", ""); r.Value != "1" {
		t.Fatalf("未配置类型的点位 = %+v，期望回退到单点 1", r)
	}
}

// TestSameIOATwoPointsDifferentKinds 同一 IOA 上配两个不同 Kind 的点位时，
// 一次 Read 里各自拿到对应类型的那条值（快照键必须带 Kind，不能只用 IOA，
// 否则后处理的点位会覆盖前一个）。
func TestSameIOATwoPointsDifferentKinds(t *testing.T) {
	s := newFakeStation(t)
	s.addValues(
		fakeValue{typeID: typeMSPNA1, ioa: 1001, element: []byte{0x01}},         // 单点：合
		fakeValue{typeID: typeMMENC1, ioa: 1001, element: floatElement(3.5, 0)}, // 短浮点：3.5
	)
	d := newTestDriver(t, s, nil)

	waitFor(t, 2*time.Second, "两种类型进入缓存", func() bool {
		d.mu.RLock()
		c := d.client
		d.mu.RUnlock()
		if c == nil {
			return false
		}
		c.stateMu.Lock()
		defer c.stateMu.Unlock()
		return len(c.cache[1001]) == 2
	})

	out, err := d.Read([]driver.DeviceAddress{
		{ID: "a", Name: "1001", DataType: "Boolean"},
		{ID: "b", Name: "1001", DataType: "Float"},
	})
	if err != nil || len(out) != 2 {
		t.Fatalf("Read: %v（%d 条）", err, len(out))
	}
	if out[0].Value != "1" {
		t.Errorf("Boolean 点位 = %+v，期望 1", out[0])
	}
	if out[1].Value != "3.5" {
		t.Errorf("Float 点位 = %+v，期望 3.5", out[1])
	}
}

// TestForeignCADropped 非配置 CA（含非法的 CA=0）的上送帧一律丢弃。
func TestForeignCADropped(t *testing.T) {
	s := newFakeStation(t)
	s.addValues(fakeValue{typeID: typeMMENC1, ioa: 1001, element: floatElement(1.5, 0)})
	d := newTestDriver(t, s, nil)
	if r := readOne(t, d, "1001", "Float"); r.Value != "1.5" {
		t.Fatalf("初始值 = %+v", r)
	}

	for _, ca := range []uint16{0, 99} {
		el := append(ioa3(1001), floatElement(9.9, 0)...)
		s.pushASDU(mkASDU(typeMMENC1, false, 1, cotSpontaneous, 0, ca, s.caSize, el))
	}
	// 再推一帧正常数据做屏障：它到了说明前面两帧已经处理过。
	s.push(fakeValue{typeID: typeMMENC1, ioa: 2002, element: floatElement(2.5, 0)})
	waitFor(t, 2*time.Second, "屏障帧", func() bool {
		return readOne(t, d, "2002", "Float").Value == "2.5"
	})
	if r := readOne(t, d, "1001", "Float"); r.Value != "1.5" {
		t.Fatalf("外来 CA 的帧不应写入缓存，读到 %q", r.Value)
	}
}

// TestTestFlagIgnored COT 的 Test 位（0x40）置位的是链路测试报文，不应写入缓存。
func TestTestFlagIgnored(t *testing.T) {
	s := newFakeStation(t)
	s.addValues(fakeValue{typeID: typeMMENC1, ioa: 1001, element: floatElement(1.5, 0)})
	d := newTestDriver(t, s, nil)
	if r := readOne(t, d, "1001", "Float"); r.Value != "1.5" {
		t.Fatalf("初始值 = %+v", r)
	}

	s.push(fakeValue{typeID: typeMMENC1, ioa: 1001,
		element: floatElement(9.9, 0), cause: cotSpontaneous | 0x40})
	time.Sleep(300 * time.Millisecond) // 给测试帧足够时间到达并被读协程处理
	if r := readOne(t, d, "1001", "Float"); r.Value != "1.5" {
		t.Fatalf("Test=1 的帧不应写入缓存，读到 %q", r.Value)
	}
}

func TestInvalidIOAIsBadAddress(t *testing.T) {
	s := newFakeStation(t)
	d := newTestDriver(t, s, nil)
	r := readOne(t, d, "not-an-ioa", "Float")
	if r.Quality != driver.QualityBadAddress {
		t.Fatalf("非法地址质量 = %d", r.Quality)
	}
}

func TestConcurrentReadWithSpontaneousFrames(t *testing.T) {
	s := newFakeStation(t)
	s.addValues(fakeValue{typeID: typeMMENC1, ioa: 1001, element: floatElement(1.5, 0)})
	d := newTestDriver(t, s, nil)
	readOne(t, d, "1001", "Float")

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, _ = d.Read([]driver.DeviceAddress{
						{ID: "a", Name: "1001", DataType: "Float"},
						{ID: "b", Name: "9999", DataType: "Float"},
					})
				}
			}
		}()
	}
	for i := 0; i < 50; i++ {
		s.push(fakeValue{typeID: typeMMENC1, ioa: 1001, element: floatElement(float32(i), 0)})
	}
	close(stop)
	wg.Wait()
}

func TestCloseIsIdempotent(t *testing.T) {
	s := newFakeStation(t)
	d := newTestDriver(t, s, nil)
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if d.IsConnected() {
		t.Fatal("Close 后不应仍为已连接")
	}
}

// TestConnectSupersededByClose 拨号/握手期间被 Close 取代时，Connect 必须
// 放弃安装新连接并报错，不能把一条活连接留在一个已被关闭的驱动上。
func TestConnectSupersededByClose(t *testing.T) {
	s := newFakeStation(t)
	s.mu.Lock()
	s.startDTDelay = 300 * time.Millisecond // 拉长握手窗口
	s.mu.Unlock()
	cfg := s.configJSON(t, nil)

	d := &iec104Driver{}
	done := make(chan error, 1)
	go func() { done <- d.Connect(cfg) }()

	// 等到拨号成功、站端已接受连接，再关掉驱动。
	waitFor(t, 2*time.Second, "拨号建立", func() bool {
		conns, _, _ := s.counts()
		return conns >= 1
	})
	_ = d.Close()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("被 Close 取代的 Connect 应返回错误")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Connect 未返回")
	}
	if d.IsConnected() {
		t.Fatal("Close 后驱动不应仍为已连接")
	}
}

// TestReaderRecoversAfterIdleTimeout 读取协程在 1s 读截止超时后必须继续读，
// 否则链路静默一秒后采集就永远停住（bufio.Peek 的超时重试语义是这条路径的根基）。
func TestReaderRecoversAfterIdleTimeout(t *testing.T) {
	s := newFakeStation(t)
	d := newTestDriver(t, s, nil)

	time.Sleep(1300 * time.Millisecond) // 跨过一次 1s 内务节拍
	s.push(fakeValue{typeID: typeMMENC1, ioa: 4001, element: floatElement(4.5, 0)})
	waitFor(t, 2*time.Second, "空闲超时后的自发帧", func() bool {
		return readOne(t, d, "4001", "Float").Value == "4.5"
	})
}

// TestKeepalive 空闲超过保活间隔后发 TESTFR，收到 con 后链路保持在线。
func TestKeepalive(t *testing.T) {
	s := newFakeStation(t)
	d := newTestDriver(t, s, map[string]any{"testFrameIntervalMs": 1000})

	waitFor(t, 4*time.Second, "TESTFR 保活", func() bool {
		_, tests, _ := s.counts()
		return tests >= 1
	})
	if !d.IsConnected() {
		t.Fatal("保活成功后链路应在线")
	}
}

// TestPeriodicGI 周期总召唤按 giIntervalMs 重复发起。
func TestPeriodicGI(t *testing.T) {
	s := newFakeStation(t)
	_ = newTestDriver(t, s, map[string]any{"giIntervalMs": 1500})
	waitFor(t, 5*time.Second, "周期总召唤", func() bool {
		_, _, gi := s.counts()
		return gi >= 2
	})
}

// pushContinuously 每 50ms 推一帧自发数据，直到 stop 关闭。用来制造"读截止
// 永远不触发"的忙链路。
func pushContinuously(s *fakeStation) (stop func()) {
	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stopCh:
				return
			default:
				s.push(fakeValue{typeID: typeMMENC1, ioa: 1001, element: floatElement(2.5, 0)})
				time.Sleep(50 * time.Millisecond)
			}
		}
	}()
	return func() {
		close(stopCh)
		<-done
	}
}

// TestGITimeoutWhileBusy 链路持续有帧时，总召唤超时仍要生效（内务不能只在
// 读超时路径上跑）。否则终止帧丢失后 gi.inProgress 会一直挂着，缺值 Read
// 每次都要等满预算。
func TestGITimeoutWhileBusy(t *testing.T) {
	s := newFakeStation(t)
	s.mu.Lock()
	s.giTerm = false // 不应答终止帧
	s.mu.Unlock()

	d := newTestDriver(t, s, map[string]any{"giTimeoutMs": 1000})
	stop := pushContinuously(s)
	defer stop()

	waitFor(t, 3*time.Second, "忙链路下的总召唤超时", func() bool {
		d.mu.RLock()
		c := d.client
		d.mu.RUnlock()
		if c == nil {
			return false
		}
		c.stateMu.Lock()
		defer c.stateMu.Unlock()
		return !c.gi.inProgress && !c.gi.startedAt.IsZero()
	})
}

// TestPeriodicGIWhileBusy 链路持续有帧时周期总召唤仍按 giIntervalMs 展开。
func TestPeriodicGIWhileBusy(t *testing.T) {
	s := newFakeStation(t)
	_ = newTestDriver(t, s, map[string]any{"giIntervalMs": 1500})
	stop := pushContinuously(s)
	defer stop()

	waitFor(t, 5*time.Second, "忙链路下的周期总召唤", func() bool {
		_, _, gi := s.counts()
		return gi >= 2
	})
}

// TestQualityPassThrough 质量描述符按 IV→Bad、NT/SB→Uncertain 透传。
func TestQualityPassThrough(t *testing.T) {
	s := newFakeStation(t)
	s.addValues(
		fakeValue{typeID: typeMMENC1, ioa: 5001, element: floatElement(1.5, 0x80)}, // IV
		fakeValue{typeID: typeMMENC1, ioa: 5002, element: floatElement(2.5, 0x40)}, // NT
	)
	d := newTestDriver(t, s, nil)

	if r := readOne(t, d, "5001", "Float"); r.Quality != driver.QualityBad {
		t.Errorf("IV 质量 = %d，期望 Bad", r.Quality)
	}
	if r := readOne(t, d, "5002", "Float"); r.Quality != driver.QualityUncertain {
		t.Errorf("NT 质量 = %d，期望 Uncertain", r.Quality)
	}
}
