// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package iec104

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// testSession 直接执行 fn，模拟 driversdk 的临时实例路径（instanceAccess）。
// 复用路径的锁语义由 driversdk 保证，与 finder 无关。
type testSession struct{ drv driver.Driver }

func (s testSession) Do(fn func(driver.Driver) error) error { return fn(s.drv) }

// scan 用给定预算跑一次 ScanPoints。
func scan(t *testing.T, d *iec104Driver, budget time.Duration) (*driver.PointScanResult, error) {
	t.Helper()
	return ScanPoints(testSession{d}, nil, time.Now().Add(budget))
}

// TestScanListsGeneralInterrogationPoints 总召唤应答里的对象全部列出，
// 逐点类型来自 ASDU 类型标识，值按建成点位后的类型渲染。
func TestScanListsGeneralInterrogationPoints(t *testing.T) {
	s := newFakeStation(t)
	s.addValues(
		// 单点：合
		fakeValue{typeID: typeMSPNA1, ioa: 1001, element: []byte{0x01}},
		// 短浮点
		fakeValue{typeID: typeMMENC1, ioa: 1002, element: floatElement(1.5, 0)},
		// 累计量 42
		fakeValue{typeID: typeMITNA1, ioa: 1003, element: []byte{42, 0, 0, 0, 0}},
		// 零值短浮点：只给 note、不给 value
		fakeValue{typeID: typeMMENC1, ioa: 1004, element: floatElement(0, 0)},
	)
	d := newTestDriver(t, s, nil)

	res, err := scan(t, d, 3*time.Second)
	if err != nil {
		t.Fatalf("ScanPoints: %v", err)
	}
	if res.Incomplete {
		t.Error("站端即时应答的扫描不应标记未扫完")
	}
	if res.Truncated {
		t.Error("4 个点位不应触发截断")
	}

	want := []struct {
		name, common, value, note string
	}{
		{"1001", driver.TypeBoolean, "1", ""},
		{"1002", driver.TypeFloat, "1.5", ""},
		{"1003", driver.TypeDWord, "42", ""},
		{"1004", driver.TypeFloat, "", pointScanZeroNote},
	}
	if len(res.Points) != len(want) {
		t.Fatalf("点位 %d 个，期望 %d：%+v", len(res.Points), len(want), res.Points)
	}
	for i, w := range want {
		p := res.Points[i]
		if p.Name != w.name || p.CommonDataType != w.common || p.Value != w.value || p.Note != w.note {
			t.Errorf("Points[%d] = %+v，期望 name=%s common=%s value=%q note=%q",
				i, p, w.name, w.common, w.value, w.note)
		}
	}
	if res.Scanned != 4 || res.Readable != 4 || res.Unreadable != 0 {
		t.Errorf("计数 = scanned:%d readable:%d unreadable:%d，期望 4/4/0",
			res.Scanned, res.Readable, res.Unreadable)
	}
	if res.AssumedCommonDataType != driver.TypeFloat {
		t.Errorf("AssumedCommonDataType = %q，期望 Float（本次带采样值的载体）",
			res.AssumedCommonDataType)
	}

	// 扫描必须复用采集连接，不能另开 TCP。
	conns, _, _ := s.counts()
	if conns != 1 {
		t.Errorf("假站看到 %d 条 TCP 连接，期望复用 1 条", conns)
	}
}

// TestScanPointsSortedByIOA 输出按 IOA 升序，截断时每次截掉的才是同一批点位。
func TestScanPointsSortedByIOA(t *testing.T) {
	s := newFakeStation(t)
	for _, ioa := range []uint32{300, 100, 500, 200} {
		s.addValues(fakeValue{typeID: typeMMENC1, ioa: ioa, element: floatElement(1, 0)})
	}
	d := newTestDriver(t, s, nil)

	res, err := scan(t, d, 3*time.Second)
	if err != nil {
		t.Fatalf("ScanPoints: %v", err)
	}
	names := make([]string, len(res.Points))
	for i := range res.Points {
		names[i] = res.Points[i].Name
	}
	want := "100,200,300,500"
	if got := strings.Join(names, ","); got != want {
		t.Errorf("点位顺序 = %s，期望 %s", got, want)
	}
}

// TestScanPrefersScalarTypeOnCollision 同一 IOA 同时出现在单点与位串类型下
// （非标站端）：扫描推荐单点并显示单点的值，而不是被后到的全 0 位串盖掉。
func TestScanPrefersScalarTypeOnCollision(t *testing.T) {
	s := newFakeStation(t)
	s.addValues(
		fakeValue{typeID: typeMSPNA1, ioa: 1001, element: []byte{0x01}},
		fakeValue{typeID: typeMBONA1, ioa: 1001, element: []byte{0, 0, 0, 0, 0}},
	)
	d := newTestDriver(t, s, nil)

	res, err := scan(t, d, 3*time.Second)
	if err != nil {
		t.Fatalf("ScanPoints: %v", err)
	}
	if len(res.Points) != 1 {
		t.Fatalf("点位 = %+v，期望只有 1 个 IOA", res.Points)
	}
	p := res.Points[0]
	if p.CommonDataType != driver.TypeBoolean || p.Value != "1" {
		t.Errorf("点位 = %+v，期望按单点推荐 Boolean 且值为 1（不能被位串的 0 覆盖）", p)
	}
}

// TestScanIncompleteOnBudget 站端不发终止帧时，预算到点必须带部分结果正常返回。
func TestScanIncompleteOnBudget(t *testing.T) {
	s := newFakeStation(t)
	s.mu.Lock()
	s.giTerm = false
	s.mu.Unlock()
	s.addValues(fakeValue{typeID: typeMMENC1, ioa: 1001, element: floatElement(1.5, 0)})
	d := newTestDriver(t, s, nil)

	res, err := scan(t, d, 300*time.Millisecond)
	if err != nil {
		t.Fatalf("ScanPoints: %v", err)
	}
	if !res.Incomplete {
		t.Error("总召唤未在预算内终止，应标记 Incomplete")
	}
	if len(res.Points) != 1 || res.Points[0].Value != "1.5" {
		t.Errorf("部分结果 = %+v，期望 1 个点位 1.5", res.Points)
	}
}

// TestScanRejectedWithEmptyCache 站端否定总召唤且没有任何自发点时，报错而不是空清单
// —— 空清单会被读成"站端没有点位"。
func TestScanRejectedWithEmptyCache(t *testing.T) {
	s := newFakeStation(t)
	s.mu.Lock()
	s.giNegative = true
	s.mu.Unlock()
	d := newTestDriver(t, s, nil)

	if _, err := scan(t, d, time.Second); err == nil {
		t.Fatal("站端拒绝总召唤且无缓存时应返回 error")
	} else if !strings.Contains(err.Error(), "总召唤") {
		t.Errorf("错误文案应说明总召唤被拒，实际 %v", err)
	}
}

// TestScanRejectedButSpontaneousPointsKept 站端否定总召唤，但此前有过自发上送：
// 那些点位是真实存在的，照常返回。
func TestScanRejectedButSpontaneousPointsKept(t *testing.T) {
	s := newFakeStation(t)
	s.mu.Lock()
	s.giNegative = true
	s.mu.Unlock()
	d := newTestDriver(t, s, nil)

	s.push(fakeValue{typeID: typeMMENC1, ioa: 2001, element: floatElement(2.5, 0)})
	waitFor(t, time.Second, "自发帧进入缓存", func() bool {
		return readOne(t, d, "2001", "Float").Value == "2.5"
	})

	res, err := scan(t, d, time.Second)
	if err != nil {
		t.Fatalf("有自发点时不应报错: %v", err)
	}
	if len(res.Points) != 1 || res.Points[0].Name != "2001" {
		t.Fatalf("点位 = %+v，期望自发点 2001", res.Points)
	}
}

// TestScanRejectsBadOptions 选项不是合法 JSON 时报错而不是静默继续。
func TestScanRejectsBadOptions(t *testing.T) {
	s := newFakeStation(t)
	d := newTestDriver(t, s, nil)
	if _, err := ScanPoints(testSession{d}, json.RawMessage("{bad"), time.Now().Add(time.Second)); err == nil {
		t.Fatal("坏 JSON 选项应返回 error")
	}
}

// TestScanNotConnected 设备未连接时给出明确错误。
func TestScanNotConnected(t *testing.T) {
	d := &iec104Driver{}
	if _, err := scan(t, d, time.Second); err == nil {
		t.Fatal("未连接时应返回 error")
	}
}

// TestScanPointNameRoundTrip 产出的地址必须能被 ParseIOA 反解回同一个 IOA ——
// 解析不出来的地址建成的点位永远采不到值。0 号点（部分站端用它承载监测点）
// 也必须在内：此前扫描列出了它、采集却把它判「地址无效」。
func TestScanPointNameRoundTrip(t *testing.T) {
	for _, ioa := range []uint32{0, 1, 1001, 0xFFFFFF} {
		name := fmt.Sprintf("%d", ioa)
		got, ok := ParseIOA(name)
		if !ok || got != ioa {
			t.Errorf("ParseIOA(%q) = %d,%v，期望 %d,true", name, got, ok, ioa)
		}
	}
}

// TestScanAndReadAddressZero 站端在 IOA 0 上送的点位：扫描要列出它，
// 建成点位后 Read 要能取到值（此前 ParseIOA 拒绝 0，采集永远报地址无效）。
func TestScanAndReadAddressZero(t *testing.T) {
	s := newFakeStation(t)
	s.addValues(fakeValue{typeID: typeMMENC1, ioa: 0, element: floatElement(9.5, 0)})
	d := newTestDriver(t, s, nil)

	res, err := scan(t, d, 3*time.Second)
	if err != nil {
		t.Fatalf("ScanPoints: %v", err)
	}
	if len(res.Points) != 1 || res.Points[0].Name != "0" || res.Points[0].Value != "9.5" {
		t.Fatalf("点位 = %+v，期望列出 IOA 0、值 9.5", res.Points)
	}

	r := readOne(t, d, "0", "Float")
	if r.Value != "9.5" || r.Quality != driver.QualityGood {
		t.Fatalf("Read(0) = %+v，期望 9.5/Good（不能是 bad-address）", r)
	}
}

// TestBuildScanResultTruncates 达到 MaxPoints 时截断，且计数不变式成立。
func TestBuildScanResultTruncates(t *testing.T) {
	snap := make(map[uint32]map[byte]cacheEntry, pointScanMaxPoints+1)
	for i := uint32(1); i <= pointScanMaxPoints+1; i++ {
		snap[i] = map[byte]cacheEntry{
			typeMMENC1: {val: value{kind: "float", f: 1}},
		}
	}
	res := buildScanResult(snap, time.Now(), false)
	if !res.Truncated {
		t.Error("超过 MaxPoints 应标记 Truncated")
	}
	if len(res.Points) != pointScanMaxPoints {
		t.Errorf("点位 %d 个，期望 %d", len(res.Points), pointScanMaxPoints)
	}
	if res.Readable+res.Unreadable != res.Scanned {
		t.Errorf("不变式被破坏：readable %d + unreadable %d != scanned %d",
			res.Readable, res.Unreadable, res.Scanned)
	}
}

// TestCommonTypeOfScanTypeCoversDecoder 解码表能解出的监测类型必须都有类型映射；
// 初始化结束与总召唤本身不来自缓存，映射为空是正常的。
func TestCommonTypeOfScanTypeCoversDecoder(t *testing.T) {
	monitored := []byte{
		typeMSPNA1, typeMSPTA1, typeMSPTB1,
		typeMDPNA1, typeMDPTA1, typeMDPTB1,
		typeMSTNA1, typeMSTTA1, typeMSTTB1,
		typeMBONA1, typeMBOTA1, typeMBOTB1,
		typeMMENA1, typeMMETA1, typeMMENB1, typeMMETB1,
		typeMMENC1, typeMMETC1,
		typeMITNA1, typeMITTA1,
		typeMPSNA1, typeMMEND1,
		typeMMETD1, typeMMETE1, typeMMETF1, typeMITTB1,
	}
	for _, typeID := range monitored {
		if common := commonTypeOfScanType(typeID); common == "" {
			t.Errorf("类型 %d 解码表支持但扫描没有类型映射", typeID)
		}
	}
	for _, typeID := range []byte{typeMEI, typeCICNA1, 45} {
		if common := commonTypeOfScanType(typeID); common != "" {
			t.Errorf("类型 %d 不来自缓存，不应映射出 %q", typeID, common)
		}
	}
}
