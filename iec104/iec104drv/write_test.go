// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package iec104

import (
	"strconv"
	"testing"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// ---- 类型映射与值解析（纯函数） ----

func TestCommandTypeOf(t *testing.T) {
	cases := map[string]byte{
		typeBool:               typeCSCNA1,
		typeDoubleCommand:      typeCDCNA1,
		typeSetpointNormalized: typeCSENA1,
		typeSetpointScaled:     typeCSENB1,
		typeSetpointFloat:      typeCSENC1,
		typeInt:                typeCSENB1,
		typeUint:               typeCSENB1,
		typeFloat:              typeCSENC1,
	}
	for internal, want := range cases {
		got, ok := commandTypeOf(internal)
		if !ok || got != want {
			t.Errorf("commandTypeOf(%q) = %d,%v，期望 %d,true", internal, got, ok, want)
		}
	}
	for _, internal := range []string{typeString, typeTime, "bogus"} {
		if _, ok := commandTypeOf(internal); ok {
			t.Errorf("commandTypeOf(%q) 应不可写", internal)
		}
	}
}

func TestResolveWriteTypeCommonNames(t *testing.T) {
	// 网关下发的通常是内部裸名，历史数据里可能仍是通用类型名。
	cases := map[string]string{
		"Boolean":       typeBool,
		"Float":         typeFloat,
		"Short":         typeInt,
		"setpointFloat": typeSetpointFloat,
	}
	for name, want := range cases {
		dt, ok := resolveWriteType(name)
		if !ok || dt.Name != want {
			t.Errorf("resolveWriteType(%q) = %v,%v，期望 %q", name, dt, ok, want)
		}
	}
}

func TestParseCommandValue(t *testing.T) {
	okCases := []struct {
		typeID byte
		raw    string
		want   commandPayload
	}{
		{typeCSCNA1, "1", commandPayload{boolean: true}},
		{typeCSCNA1, "off", commandPayload{boolean: false}},
		{typeCDCNA1, "1", commandPayload{doubleCode: 1}},
		{typeCDCNA1, "true", commandPayload{doubleCode: 2}},
		{typeCSENA1, "0", commandPayload{nva: 0}},
		{typeCSENA1, "1", commandPayload{nva: 32767}},
		{typeCSENA1, "-1", commandPayload{nva: -32767}},
		{typeCSENB1, "-123", commandPayload{sva: -123}},
		{typeCSENB1, "32767", commandPayload{sva: 32767}},
	}
	for _, c := range okCases {
		got, err := parseCommandValue(c.typeID, c.raw)
		if err != nil {
			t.Errorf("parseCommandValue(%d, %q): %v", c.typeID, c.raw, err)
			continue
		}
		if got != c.want {
			t.Errorf("parseCommandValue(%d, %q) = %+v，期望 %+v", c.typeID, c.raw, got, c.want)
		}
	}

	if got, err := parseCommandValue(typeCSENA1, "0.5"); err != nil || got.nva != 16384 {
		t.Errorf("归一化 0.5 应量化到 16384，实际 %+v, %v", got, err)
	}
	if got, err := parseCommandValue(typeCSENC1, "0.1"); err != nil || got.r32 != float32(0.1) {
		t.Errorf("短浮点 0.1 应回格 float32，实际 %+v, %v", got, err)
	}

	badCases := []struct {
		typeID byte
		raw    string
	}{
		{typeCSCNA1, "yes"},
		{typeCDCNA1, "0"},
		{typeCDCNA1, "3"},
		{typeCSENA1, "1.5"},
		{typeCSENA1, "NaN"},
		{typeCSENB1, "40000"},
		{typeCSENB1, "1.5"},
		{typeCSENC1, "Inf"},
		{typeCSENC1, "1e39"}, // 超出 float32
	}
	for _, c := range badCases {
		if _, err := parseCommandValue(c.typeID, c.raw); err == nil {
			t.Errorf("parseCommandValue(%d, %q) 应报错", c.typeID, c.raw)
		}
	}
}

// TestCommandResultValueMatchesRead 写结果回传的字符串必须与 Read 对同一
// 物理量输出的字符串一致（网关控制服务用精确比较做回读校验）。
func TestCommandResultValueMatchesRead(t *testing.T) {
	le := &Config{FloatByteOrder: floatOrderLittleEndian}

	cases := []struct {
		typeID   byte
		dataType string
		payload  commandPayload
		want     string
	}{
		{typeCSCNA1, typeBool, commandPayload{boolean: true}, "1"},
		{typeCSCNA1, typeBool, commandPayload{boolean: false}, "0"},
		{typeCDCNA1, typeDoubleCommand, commandPayload{doubleCode: 1}, "1"},
		{typeCDCNA1, typeDoubleCommand, commandPayload{doubleCode: 2}, "2"},
		{typeCSENB1, typeSetpointScaled, commandPayload{sva: -123}, "-123"},
		{typeCSENA1, typeSetpointNormalized, commandPayload{nva: 16384},
			strconv.FormatFloat(16384.0/32767.0, 'f', -1, 64)},
		{typeCSENC1, typeSetpointFloat, commandPayload{r32: 0.1},
			strconv.FormatFloat(float64(float32(0.1)), 'f', -1, 64)},
	}
	for _, c := range cases {
		el := encodeCommandElement(le, c.typeID, c.payload, false)
		got := formatCommandValue(le, c.typeID, el, c.dataType)
		if got != c.want {
			t.Errorf("formatCommandValue(%d) = %q，期望 %q", c.typeID, got, c.want)
		}
	}
}

// ---- 确认路由 ----

// TestRouteCommandRequiresSelectBit 选择确认不能完成执行命令的等待：S/E 位
// 必须一起匹配，否则同一个 IOA 的选择/执行两步会串号。
func TestRouteCommandRequiresSelectBit(t *testing.T) {
	c := &client{drainUntil: make(map[commandKey]time.Time)}
	p := &pendingCommand{
		key:  commandKey{ioa: 5, typeID: typeCSCNA1, selected: false},
		done: make(chan commandOutcome, 1),
	}
	c.pending = p

	selectAck := asdu{
		header:  asduHeader{TypeID: typeCSCNA1, Cause: cotActCon},
		objects: []object{{IOA: 5, Element: []byte{0x81}}}, // S/E=1
	}
	c.routeCommand(selectAck)
	select {
	case <-p.done:
		t.Fatal("选择确认错误地完成了执行命令")
	default:
	}

	execAck := asdu{
		header:  asduHeader{TypeID: typeCSCNA1, Cause: cotActCon},
		objects: []object{{IOA: 5, Element: []byte{0x01}}}, // S/E=0
	}
	c.routeCommand(execAck)
	select {
	case out := <-p.done:
		if out.cause != cotActCon || out.negative {
			t.Fatalf("确认结果 = %+v", out)
		}
	default:
		t.Fatal("执行确认没有投递给等待中的命令")
	}
}

// TestBeginCommandWaitsForDrain 上一条命令的隔离期内，同 key 的新命令必须先等
// 隔离结束，避免把迟到的 act-term 当成本次的确认。
func TestBeginCommandWaitsForDrain(t *testing.T) {
	key := commandKey{ioa: 7, typeID: typeCDCNA1, selected: false}
	c := &client{
		stopCh:     make(chan struct{}),
		drainUntil: map[commandKey]time.Time{key: time.Now().Add(60 * time.Millisecond)},
	}
	start := time.Now()
	p, err := c.beginCommand(key)
	if err != nil {
		t.Fatalf("beginCommand: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 30*time.Millisecond {
		t.Fatalf("只等了 %s，应至少等 30ms 的隔离期", elapsed)
	}
	c.finishCommand(p)
}

// ---- 端到端（fakeStation） ----

func doWrite(t *testing.T, d *iec104Driver, name, dataType, value string) driver.WriteResult {
	t.Helper()
	out, err := d.Write([]driver.WriteRequest{{
		DeviceAddressID: "p1", Name: name, DataType: dataType, Value: value,
	}})
	if err != nil {
		t.Fatalf("Write(%q=%q): %v", name, value, err)
	}
	if len(out) != 1 {
		t.Fatalf("Write 返回 %d 条，期望 1", len(out))
	}
	return out[0]
}

func TestWriteBoolDirectOK(t *testing.T) {
	s := newFakeStation(t)
	d := newTestDriver(t, s, nil)

	res := doWrite(t, d, "1001", "Boolean", "1")
	if !res.OK() || res.Value != "1" {
		t.Fatalf("写单点结果 = %+v", res)
	}
	cmd, ok := s.lastCommand()
	if !ok || cmd.typeID != typeCSCNA1 || cmd.ioa != 1001 || cmd.selected {
		t.Fatalf("站端收到的命令 = %+v,%v", cmd, ok)
	}
}

func TestWriteDoubleCommand(t *testing.T) {
	s := newFakeStation(t)
	d := newTestDriver(t, s, nil)

	res := doWrite(t, d, "2002", "DoubleCommand", "2")
	if !res.OK() || res.Value != "2" {
		t.Fatalf("写双点结果 = %+v", res)
	}
	cmd, _ := s.lastCommand()
	if cmd.typeID != typeCDCNA1 || cmd.ioa != 2002 {
		t.Fatalf("命令 = %+v", cmd)
	}
}

func TestWriteNormalized(t *testing.T) {
	s := newFakeStation(t)
	d := newTestDriver(t, s, nil)

	res := doWrite(t, d, "3003", "SetpointNormalized", "0.5")
	want := strconv.FormatFloat(16384.0/32767.0, 'f', -1, 64)
	if !res.OK() || res.Value != want {
		t.Fatalf("写归一化结果 = %+v，期望值 %q", res, want)
	}
	// 回读同型监测值时也应是同一个字符串。
	s.push(fakeValue{typeID: typeMMENA1, ioa: 3003, element: []byte{0x00, 0x40, 0x00}})
	waitFor(t, time.Second, "归一化回读帧", func() bool {
		return len(d.client.snapshotAll()[3003]) > 0
	})
	r := readOne(t, d, "3003", "SetpointNormalized")
	if r.Value != want {
		t.Fatalf("回读值 %q 与写结果 %q 不一致", r.Value, want)
	}
}

func TestWriteScaled(t *testing.T) {
	s := newFakeStation(t)
	d := newTestDriver(t, s, nil)

	res := doWrite(t, d, "4004", "SetpointScaled", "-123")
	if !res.OK() || res.Value != "-123" {
		t.Fatalf("写标度化结果 = %+v", res)
	}
}

func TestWriteFloat(t *testing.T) {
	s := newFakeStation(t)
	d := newTestDriver(t, s, nil)

	res := doWrite(t, d, "5005", "SetpointFloat", "0.1")
	want := strconv.FormatFloat(float64(float32(0.1)), 'f', -1, 64)
	if !res.OK() || res.Value != want {
		t.Fatalf("写短浮点结果 = %+v，期望值 %q", res, want)
	}
}

func TestWriteSelectExecuteOK(t *testing.T) {
	s := newFakeStation(t)
	d := newTestDriver(t, s, map[string]any{"commandMode": "select"})

	res := doWrite(t, d, "1001", "Boolean", "1")
	if !res.OK() {
		t.Fatalf("选择-执行结果 = %+v", res)
	}
	if n := s.cmdCount(); n != 2 {
		t.Fatalf("站端收到 %d 条命令，期望 2（选择 + 执行）", n)
	}
	s.mu.Lock()
	reqs := append([]commandKey(nil), s.cmdReqs...)
	s.mu.Unlock()
	if !reqs[0].selected || reqs[1].selected {
		t.Fatalf("S/E 顺序错误：%+v", reqs)
	}
}

func TestWriteSelectRejectedNoExecute(t *testing.T) {
	s := newFakeStation(t)
	s.mu.Lock()
	s.cmdNegative = true
	s.mu.Unlock()
	d := newTestDriver(t, s, map[string]any{"commandMode": "select"})

	res := doWrite(t, d, "1001", "Boolean", "1")
	if res.Code != driver.WriteCodeRejected {
		t.Fatalf("选择被否定时结果 = %+v", res)
	}
	if n := s.cmdCount(); n != 1 {
		t.Fatalf("选择失败后仍发了命令：共 %d 条", n)
	}
}

func TestWriteExecuteRejected(t *testing.T) {
	s := newFakeStation(t)
	s.mu.Lock()
	s.cmdNegative = true
	s.mu.Unlock()
	d := newTestDriver(t, s, nil)

	res := doWrite(t, d, "1001", "Boolean", "1")
	if res.Code != driver.WriteCodeRejected {
		t.Fatalf("否定确认结果 = %+v", res)
	}
}

func TestWriteActTermOnlyOK(t *testing.T) {
	s := newFakeStation(t)
	s.mu.Lock()
	s.cmdTermOnly = true
	s.mu.Unlock()
	d := newTestDriver(t, s, nil)

	res := doWrite(t, d, "1001", "Boolean", "1")
	if !res.OK() {
		t.Fatalf("只回激活终止应成功，实际 %+v", res)
	}
}

func TestWriteDeactConRejected(t *testing.T) {
	s := newFakeStation(t)
	s.mu.Lock()
	s.cmdDeact = true
	s.mu.Unlock()
	d := newTestDriver(t, s, nil)

	res := doWrite(t, d, "1001", "Boolean", "1")
	if res.Code != driver.WriteCodeRejected {
		t.Fatalf("去激活确认结果 = %+v", res)
	}
}

func TestWriteTimeoutRejectedNoLinkError(t *testing.T) {
	s := newFakeStation(t)
	s.mu.Lock()
	s.cmdNoReply = true
	s.mu.Unlock()
	d := newTestDriver(t, s, map[string]any{"timeoutMs": 200})

	res := doWrite(t, d, "1001", "Boolean", "1") // doWrite 要求 err == nil
	if res.Code != driver.WriteCodeRejected {
		t.Fatalf("确认超时结果 = %+v", res)
	}
	if !d.IsConnected() {
		t.Fatal("确认超时不应当成链路故障")
	}
}

func TestWriteLinkLossDuringWait(t *testing.T) {
	s := newFakeStation(t)
	s.mu.Lock()
	s.cmdDropConn = true
	s.mu.Unlock()
	d := newTestDriver(t, s, nil)

	out, err := d.Write([]driver.WriteRequest{{
		DeviceAddressID: "p1", Name: "1001", DataType: "Boolean", Value: "1",
	}})
	if err == nil {
		t.Fatal("断链时写应返回链路错误")
	}
	if len(out) != 1 || out[0].Code != driver.WriteCodeTransport {
		t.Fatalf("断链结果 = %+v", out)
	}
}

func TestWriteBadAddressAndIOAZero(t *testing.T) {
	s := newFakeStation(t)
	d := newTestDriver(t, s, nil)

	for _, name := range []string{"abc", "0"} {
		res := doWrite(t, d, name, "Boolean", "1")
		if res.Code != driver.WriteCodeBadAddress {
			t.Errorf("地址 %q 结果 = %+v", name, res)
		}
	}
	if n := s.cmdCount(); n != 0 {
		t.Fatalf("非法地址不应下发命令，实际 %d 条", n)
	}
}

func TestWriteTypeAndValueErrors(t *testing.T) {
	s := newFakeStation(t)
	d := newTestDriver(t, s, nil)

	if res := doWrite(t, d, "1001", "String", "x"); res.Code != driver.WriteCodeNotWritable {
		t.Errorf("string 结果 = %+v", res)
	}
	if res := doWrite(t, d, "1001", "bogus", "1"); res.Code != driver.WriteCodeBadValue {
		t.Errorf("未知类型结果 = %+v", res)
	}
	if res := doWrite(t, d, "1001", "Boolean", "yes"); res.Code != driver.WriteCodeBadValue {
		t.Errorf("无效值结果 = %+v", res)
	}
	if res := doWrite(t, d, "1001", "Word", "-1"); res.Code != driver.WriteCodeBadValue {
		t.Errorf("无符号点位写负值结果 = %+v", res)
	}
	if n := s.cmdCount(); n != 0 {
		t.Fatalf("校验失败不应下发命令，实际 %d 条", n)
	}
}

func TestWriteResultsPreserveOrder(t *testing.T) {
	s := newFakeStation(t)
	d := newTestDriver(t, s, nil)

	out, err := d.Write([]driver.WriteRequest{
		{DeviceAddressID: "first", Name: "1001", DataType: "Boolean", Value: "1"},
		{DeviceAddressID: "second", Name: "bad", DataType: "Boolean", Value: "1"},
		{DeviceAddressID: "third", Name: "1002", DataType: "Boolean", Value: "0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 3 {
		t.Fatalf("结果数 = %d", len(out))
	}
	for i, want := range []string{"first", "second", "third"} {
		if out[i].DeviceAddressID != want {
			t.Errorf("结果[%d].ID = %q，期望 %q", i, out[i].DeviceAddressID, want)
		}
	}
	if !out[0].OK() || out[1].Code != driver.WriteCodeBadAddress || !out[2].OK() {
		t.Fatalf("结果码 = %+v", out)
	}
}

func TestCommandConfirmNotCached(t *testing.T) {
	s := newFakeStation(t)
	d := newTestDriver(t, s, nil)

	if res := doWrite(t, d, "1001", "Boolean", "1"); !res.OK() {
		t.Fatalf("写失败: %+v", res)
	}
	// 命令确认帧是控制方向，绝不能写进监测快照。
	if snap := d.client.snapshotAll(); len(snap) != 0 {
		t.Fatalf("命令确认进入了快照: %+v", snap)
	}
}

func TestWriteActTermAfterConDropped(t *testing.T) {
	s := newFakeStation(t)
	s.mu.Lock()
	s.cmdTermAfterCon = true
	s.mu.Unlock()
	d := newTestDriver(t, s, nil)

	for i := 0; i < 2; i++ {
		if res := doWrite(t, d, "1001", "Boolean", "1"); !res.OK() {
			t.Fatalf("第 %d 次写失败: %+v", i+1, res)
		}
	}
	if n := s.cmdCount(); n != 2 {
		t.Fatalf("命令数 = %d，期望 2", n)
	}
}

func TestWriteFloat32RoundTripWithRead(t *testing.T) {
	s := newFakeStation(t)
	d := newTestDriver(t, s, nil)

	res := doWrite(t, d, "5005", "SetpointFloat", "3.3")
	if !res.OK() {
		t.Fatalf("写短浮点失败: %+v", res)
	}
	// 站端确认后回读同型监测值，字符串必须与写结果一致。
	s.push(fakeValue{typeID: typeMMENC1, ioa: 5005, element: floatElement(3.3, 0)})
	waitFor(t, time.Second, "短浮点回读帧", func() bool {
		return len(d.client.snapshotAll()[5005]) > 0
	})
	r := readOne(t, d, "5005", "SetpointFloat")
	if r.Value != res.Value {
		t.Fatalf("回读 %q != 写结果 %q", r.Value, res.Value)
	}
}
