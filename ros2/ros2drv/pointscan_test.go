// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// deviceConfig 用 fake bridge 的地址组装一份可解析的设备配置。
func deviceConfig(t *testing.T, wsURL, topics string) *Config {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"url": wsURL, "topics": topics})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := ParseConfig(string(raw))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	return cfg
}

// pointMap 把结果整理成 Name → CommonDataType，方便断言。
func pointMap(res *driver.PointScanResult) map[string]string {
	out := make(map[string]string, len(res.Points))
	for _, p := range res.Points {
		out[p.Name] = p.CommonDataType
	}
	return out
}

// checkPointInvariants 钉住契约里的三条不变式。
func checkPointInvariants(t *testing.T, res *driver.PointScanResult) {
	t.Helper()
	if len(res.Points) > res.Readable || res.Readable > res.Scanned {
		t.Errorf("len(Points)=%d Readable=%d Scanned=%d 违反 len<=Readable<=Scanned",
			len(res.Points), res.Readable, res.Scanned)
	}
	if res.Readable+res.Unreadable != res.Scanned {
		t.Errorf("Readable(%d)+Unreadable(%d) != Scanned(%d)",
			res.Readable, res.Unreadable, res.Scanned)
	}
	for _, p := range res.Points {
		if _, err := ParseAddress(p.Name); err != nil {
			t.Errorf("点位地址 %q 无法被 ParseAddress 还原: %v", p.Name, err)
		}
	}
}

// TestScanPointsSubscribed 默认范围按已订阅 topic 采样并展开字段。
func TestScanPointsSubscribed(t *testing.T) {
	fb, wsURL := newFakeBridge(t)
	fb.setSample("/joint_states", map[string]any{
		"header": map[string]any{
			"frame_id": "base_link",
			"stamp":    map[string]any{"sec": 123.0, "nanosec": 456.0},
		},
		"name":     []any{"j1", "j2"},
		"position": []any{0.1, 0.2, 0.3},
		"ok":       true,
	})
	cfg := deviceConfig(t, wsURL, "/joint_states|sensor_msgs/msg/JointState")

	res, err := scanPoints(cfg, nil, time.Now().Add(5*time.Second), pointScanMaxPoints)
	if err != nil {
		t.Fatalf("scanPoints: %v", err)
	}
	checkPointInvariants(t, res)

	want := map[string]string{
		"/joint_states#header.frame_id":      driver.TypeString,
		"/joint_states#header.stamp.nanosec": driver.TypeDouble,
		"/joint_states#header.stamp.sec":     driver.TypeDouble,
		"/joint_states#name[0]":              driver.TypeString,
		"/joint_states#name[1]":              driver.TypeString,
		"/joint_states#ok":                   driver.TypeBoolean,
		"/joint_states#position[0]":          driver.TypeDouble,
		"/joint_states#position[1]":          driver.TypeDouble,
		"/joint_states#position[2]":          driver.TypeDouble,
	}
	got := pointMap(res)
	if len(got) != len(want) {
		t.Errorf("点位数 = %d, want %d: %v", len(got), len(want), got)
	}
	for name, typ := range want {
		if got[name] != typ {
			t.Errorf("%s 的类型 = %q, want %q", name, got[name], typ)
		}
	}
	if res.Scanned != len(want) || res.Readable != len(want) || res.Unreadable != 0 {
		t.Errorf("统计 = Scanned:%d Readable:%d Unreadable:%d", res.Scanned, res.Readable, res.Unreadable)
	}
	if res.AssumedCommonDataType != "" {
		t.Errorf("AssumedCommonDataType = %q，原生枚举应为空", res.AssumedCommonDataType)
	}
	if res.Truncated || res.Incomplete {
		t.Errorf("Truncated=%v Incomplete=%v", res.Truncated, res.Incomplete)
	}
}

// TestScanPointsAllScope 全部 topic 范围会调 rosapi/topics；没收到样本的 topic
// 计入「未列出」而不是错误。
func TestScanPointsAllScope(t *testing.T) {
	fb, wsURL := newFakeBridge(t)
	fb.setService("/rosapi/topics", map[string]any{
		"topics": []any{"/a", "/b"},
		"types":  []any{"std_msgs/msg/A", "std_msgs/msg/B"},
	})
	fb.setSample("/a", map[string]any{"x": 1.0})
	cfg := deviceConfig(t, wsURL, "/unused")

	res, err := scanPoints(cfg, []byte(`{"scope":"all","sampleMs":500}`), time.Now().Add(5*time.Second), pointScanMaxPoints)
	if err != nil {
		t.Fatalf("scanPoints: %v", err)
	}
	checkPointInvariants(t, res)
	if got := pointMap(res); len(got) != 1 || got["/a#x"] != driver.TypeDouble {
		t.Errorf("points = %v", got)
	}
	if res.Scanned != 2 || res.Readable != 1 || res.Unreadable != 1 {
		t.Errorf("统计 = Scanned:%d Readable:%d Unreadable:%d", res.Scanned, res.Readable, res.Unreadable)
	}
}

// TestScanPointsNoSample 等不到报文不是错误，只计入未列出。
func TestScanPointsNoSample(t *testing.T) {
	_, wsURL := newFakeBridge(t)
	cfg := deviceConfig(t, wsURL, "/joint_states")

	res, err := scanPoints(cfg, []byte(`{"sampleMs":100}`), time.Now().Add(3*time.Second), pointScanMaxPoints)
	if err != nil {
		t.Fatalf("scanPoints: %v", err)
	}
	checkPointInvariants(t, res)
	if len(res.Points) != 0 || res.Scanned != 1 || res.Unreadable != 1 {
		t.Errorf("统计 = points:%d Scanned:%d Unreadable:%d", len(res.Points), res.Scanned, res.Unreadable)
	}
	if res.Incomplete {
		t.Error("采样窗口等满不是预算不足，不应置 Incomplete")
	}
}

// TestScanPointsArrayLimit 数组按实际长度展开，并受 maxArrayIndex 约束。
func TestScanPointsArrayLimit(t *testing.T) {
	fb, wsURL := newFakeBridge(t)
	fb.setSample("/a", map[string]any{"vals": []any{1.0, 2.0, 3.0}})
	cfg := deviceConfig(t, wsURL, "/a")

	res, err := scanPoints(cfg, []byte(`{"maxArrayIndex":1}`), time.Now().Add(3*time.Second), pointScanMaxPoints)
	if err != nil {
		t.Fatal(err)
	}
	got := pointMap(res)
	if len(got) != 2 || got["/a#vals[0]"] == "" || got["/a#vals[1]"] == "" {
		t.Errorf("points = %v", got)
	}

	res, err = scanPoints(cfg, []byte(`{"maxArrayIndex":-1}`), time.Now().Add(3*time.Second), pointScanMaxPoints)
	if err != nil {
		t.Fatal(err)
	}
	checkPointInvariants(t, res)
	if len(res.Points) != 0 || res.Scanned != 1 || res.Unreadable != 1 {
		t.Errorf("数组关闭后统计 = points:%d Scanned:%d Unreadable:%d", len(res.Points), res.Scanned, res.Unreadable)
	}
}

// TestScanPointsTruncated 达到条数上限立即停手并置 Truncated。
func TestScanPointsTruncated(t *testing.T) {
	fb, wsURL := newFakeBridge(t)
	fb.setSample("/a", map[string]any{
		"a": 1.0, "b": 2.0, "c": 3.0, "d": 4.0,
	})
	cfg := deviceConfig(t, wsURL, "/a")

	res, err := scanPoints(cfg, nil, time.Now().Add(3*time.Second), 2)
	if err != nil {
		t.Fatal(err)
	}
	checkPointInvariants(t, res)
	if !res.Truncated {
		t.Error("触顶应置 Truncated")
	}
	if len(res.Points) != 2 || res.Scanned != 2 || res.Readable != 2 {
		t.Errorf("统计 = points:%d Scanned:%d Readable:%d", len(res.Points), res.Scanned, res.Readable)
	}
}

// TestScanPointsInvalidFieldName 地址表达不了的字段名按未列出跳过。
func TestScanPointsInvalidFieldName(t *testing.T) {
	fb, wsURL := newFakeBridge(t)
	fb.setSample("/a", map[string]any{"bad-name": 1.0, "good": 2.0})
	cfg := deviceConfig(t, wsURL, "/a")

	res, err := scanPoints(cfg, nil, time.Now().Add(3*time.Second), pointScanMaxPoints)
	if err != nil {
		t.Fatal(err)
	}
	checkPointInvariants(t, res)
	got := pointMap(res)
	if len(got) != 1 || got["/a#good"] == "" {
		t.Errorf("points = %v", got)
	}
	if res.Unreadable != 1 {
		t.Errorf("Unreadable = %d, want 1", res.Unreadable)
	}
}

// TestScanPointsExpiredDeadline 预算已用尽时带 Incomplete 正常返回。
func TestScanPointsExpiredDeadline(t *testing.T) {
	_, wsURL := newFakeBridge(t)
	cfg := deviceConfig(t, wsURL, "/joint_states")

	res, err := scanPoints(cfg, nil, time.Now().Add(-time.Second), pointScanMaxPoints)
	if err != nil {
		t.Fatalf("预算用尽不是错误: %v", err)
	}
	if !res.Incomplete {
		t.Error("应置 Incomplete")
	}
	if len(res.Points) != 0 {
		t.Errorf("points = %v", res.Points)
	}
}

// TestScanPointsInvalidScope 选项错误必须报出来。
func TestScanPointsInvalidScope(t *testing.T) {
	_, wsURL := newFakeBridge(t)
	cfg := deviceConfig(t, wsURL, "/a")
	if _, err := scanPoints(cfg, []byte(`{"scope":"everything"}`), time.Now().Add(time.Second), pointScanMaxPoints); err == nil {
		t.Fatal("非法 scope 应返回 error")
	}
}

// oneSession 把单个驱动实例包成 SessionAccess，供 ScanPoints 的入口测试用。
type oneSession struct{ drv driver.Driver }

func (s oneSession) Do(fn func(driver.Driver) error) error { return fn(s.drv) }

// TestScanPointsFromSession 公入口从会话里取设备配置，扫描用自己的临时连接。
func TestScanPointsFromSession(t *testing.T) {
	fb, wsURL := newFakeBridge(t)
	raw, _ := json.Marshal(map[string]string{
		"url":    wsURL,
		"topics": "/joint_states|sensor_msgs/msg/JointState",
	})
	d := New().(*Driver)
	if err := d.Connect(string(raw)); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer d.Close()

	fb.setSample("/joint_states", map[string]any{"position": []any{1.0, 2.0}})

	res, err := ScanPoints(oneSession{drv: d}, nil, time.Now().Add(5*time.Second))
	if err != nil {
		t.Fatalf("ScanPoints: %v", err)
	}
	checkPointInvariants(t, res)
	got := pointMap(res)
	if got["/joint_states#position[0]"] != driver.TypeDouble || got["/joint_states#position[1]"] != driver.TypeDouble {
		t.Errorf("points = %v", got)
	}
}
