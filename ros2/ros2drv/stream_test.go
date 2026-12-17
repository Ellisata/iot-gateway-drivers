// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"context"
	"testing"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

func recvEvent(t *testing.T, ch <-chan driver.StreamEvent) driver.StreamEvent {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("事件流已关闭")
		}
		return ev
	case <-time.After(3 * time.Second):
		t.Fatal("等待流事件超时")
		return driver.StreamEvent{}
	}
}

func TestStreamInitialAndUpdates(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	if err := d.Connect(ros2Config(t, url, nil, "/joint_states")); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	fb.waitOp(t, "subscribe")
	fb.publish("/joint_states", map[string]any{
		"header":   map[string]any{"stamp": map[string]any{"sec": 1_700_000_000, "nanosec": 123_000_000}},
		"position": []any{0.1},
	})
	waitRead(t, d, driver.DeviceAddress{ID: "p", Name: "/joint_states#position[0]", DataType: "float64"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := d.Stream(ctx, []driver.DeviceAddress{{
		ID: "p", Name: "/joint_states#position[0]", DataType: "float64",
	}})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}

	initial := recvEvent(t, ch)
	if len(initial.Results) != 1 {
		t.Fatalf("初始事件 = %+v", initial)
	}
	r := initial.Results[0]
	if r.Value != "0.1" || r.Quality != driver.QualityGood || r.TimestampMS != 1_700_000_000_123 {
		t.Errorf("初始结果 = %+v", r)
	}

	fb.publish("/joint_states", map[string]any{
		"header":   map[string]any{"stamp": map[string]any{"sec": 1_700_000_001, "nanosec": 0}},
		"position": []any{0.2},
	})
	update := recvEvent(t, ch)
	if len(update.Results) != 1 || update.Results[0].Value != "0.2" ||
		update.Results[0].TimestampMS != 1_700_000_001_000 {
		t.Errorf("增量事件 = %+v", update)
	}

	cancel()
	// ctx 取消后 channel 必须关闭；途中可能还有已缓冲事件。
	deadline := time.After(3 * time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-deadline:
			t.Fatal("取消后事件流未关闭")
		}
	}
}

func TestStreamEmitsStaleAndRecovers(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	// 给到 1s：并行跑测试包时，publish → Stream 之间可能被调度延迟；
	// 初始快照必须是 Good，否则测不到"新鲜 → 过期"的转变。
	cfg := ros2Config(t, url, map[string]any{"staleMs": 1000}, "/joint_states")
	if err := d.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	fb.waitOp(t, "subscribe")
	fb.publish("/joint_states", map[string]any{"position": []any{1.5}})
	waitRead(t, d, driver.DeviceAddress{ID: "p", Name: "/joint_states#position[0]", DataType: "float64"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := d.Stream(ctx, []driver.DeviceAddress{{
		ID: "p", Name: "/joint_states#position[0]", DataType: "float64",
	}})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	initial := recvEvent(t, ch)
	if len(initial.Results) != 1 || initial.Results[0].Quality != driver.QualityGood {
		t.Fatalf("初始事件 = %+v", initial)
	}

	// 超过 staleMs 后必须发 QualityBadStale（跳过轮询时没有别的更新源）。
	var stale driver.StreamEvent
	select {
	case stale = <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("未收到过期质量事件")
	}
	if len(stale.Results) != 1 || stale.Results[0].Quality != driver.QualityBadStale {
		t.Fatalf("过期事件 = %+v", stale)
	}

	// 持续静默期间必须重复上报：点位质量报警按"连续失败 N 次"去抖，
	// 只在翻转边沿发一次的话真正停掉的发布者永远报不出来。
	select {
	case again := <-ch:
		if len(again.Results) != 1 || again.Results[0].Quality != driver.QualityBadStale {
			t.Fatalf("重复过期事件 = %+v", again)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("持续静默期间未重复上报过期质量")
	}

	// 恢复：新报文到达后应立即再发 Good。
	fb.publish("/joint_states", map[string]any{"position": []any{2.5}})
	recovered := recvEvent(t, ch)
	if len(recovered.Results) != 1 || recovered.Results[0].Quality != driver.QualityGood ||
		recovered.Results[0].Value != "2.5" {
		t.Fatalf("恢复事件 = %+v", recovered)
	}
}

// TestStreamCoalescesHighRate 高频报文只更新 pending 里的最新值，不把事件
// 队列灌满；消费者最终能读到最新值。回归点是 notify→pending→flush 的合并。
func TestStreamCoalescesHighRate(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	if err := d.Connect(ros2Config(t, url, nil, "/joint_states")); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fb.waitOp(t, "subscribe")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := d.Stream(ctx, []driver.DeviceAddress{{
		ID: "p", Name: "/joint_states#position[0]", DataType: "float64",
	}})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	recvEvent(t, ch) // 初始快照

	const n = 500
	for i := 0; i < n; i++ {
		fb.publish("/joint_states", map[string]any{"position": []any{float64(i)}})
	}

	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("事件流提前关闭")
			}
			if len(ev.Results) == 1 && ev.Results[0].Value == "499" {
				return
			}
		case <-deadline:
			t.Fatal("未收到最新值（合并投递可能丢尾帧）")
		}
	}
}

func TestStreamRequiresConnection(t *testing.T) {
	d := New().(*Driver)
	if _, err := d.Stream(context.Background(), nil); err == nil {
		t.Fatal("未连接时 Stream 应返回 error")
	}
}

// TestStreamActionPoints 回归：事件流必须支持 action:/名称#... 点位。
//
// 采集器对实现 driver.Streamer 的驱动走事件流、不再轮询；如果 Stream 只按
// topic#field 解析地址，Action 点位会被丢进 invalid 并永久报地址无效。
func TestStreamActionPoints(t *testing.T) {
	fb, url := newFakeBridge(t)
	d := New().(*Driver)
	if err := d.Connect(actionTestConfig(t, url, 0)); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fb.waitOp(t, "subscribe")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := d.Stream(ctx, []driver.DeviceAddress{
		{ID: "st", Name: "action:/pick_place#_state", DataType: "string"},
		{ID: "tx", Name: "action:/pick_place#target.x", DataType: "float64"},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}

	initial := recvEvent(t, ch)
	byID := make(map[string]driver.ReadResult, len(initial.Results))
	for _, r := range initial.Results {
		byID[r.DeviceAddressID] = r
	}
	if r, ok := byID["st"]; !ok || r.Quality != driver.QualityGood || r.Value != actionStateUnknown {
		t.Fatalf("初始状态点 = %+v，期望 Good/UNKNOWN", byID["st"])
	}
	if r, ok := byID["tx"]; !ok || r.Quality != driver.QualityBadAddress {
		t.Fatalf("goal 参数是只写点，读应报地址无效: %+v", byID["tx"])
	}

	if r := sendGoal(t, d); r.Code != driver.WriteCodeOK {
		t.Fatalf("goal 应被接受: %+v", r)
	}
	fb.waitOp(t, "send_action_goal")
	waitStreamActionValue(t, ch, "st", actionStateAccepted)

	deviceUUID := fb.goalUUID("/pick_place")
	fb.publishStatus("/pick_place", deviceUUID, 2) // EXECUTING
	waitStreamActionValue(t, ch, "st", actionStateExecuting)

	fb.publishStatus("/pick_place", deviceUUID, 4) // SUCCEEDED
	waitStreamActionValue(t, ch, "st", actionStateSucceeded)
}

// waitStreamActionValue 在流事件里等待某个点位的状态值变为 want。
func waitStreamActionValue(t *testing.T, ch <-chan driver.StreamEvent, id, want string) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("事件流已关闭")
			}
			for _, r := range ev.Results {
				if r.DeviceAddressID == id && r.Quality == driver.QualityGood && r.Value == want {
					return
				}
			}
		case <-deadline:
			t.Fatalf("等待流事件 %s == %q 超时", id, want)
		}
	}
}
