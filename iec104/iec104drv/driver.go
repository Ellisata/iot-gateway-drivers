// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package iec104

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// iec104Driver IEC104 主站驱动（采集与控制下发）。
type iec104Driver struct {
	mu     sync.RWMutex
	cfg    *Config
	client *client
	// gen 连接辈分：Connect 摘下旧连接与 Close 都会自增。Connect 在拨号/握手
	// 完成后若发现辈分已变（被并发的 Close 或更新的 Connect 取代），就关掉
	// 自己新建的连接并报错，避免并发时序下泄漏一条无人持有的活连接。
	gen uint64
}

// errSuperseded Connect 在拨号/握手期间被并发的 Close 或更新的 Connect 取代。
var errSuperseded = errors.New("iec104: 连接已被关闭或被更新的连接取代")

var _ driver.Driver = (*iec104Driver)(nil)

// 实现 ConnectionMatcher：IEC104 站端常只允许一个主站连接，采集期间「测试连接」
// 若另开一条 TCP，可能被拒绝甚至踢掉采集连接。匹配的活连接复用会话，用协议原生
// TESTFR act/con 做保活探测，不扰动序号与快照。
var _ driver.ConnectionMatcher = (*iec104Driver)(nil)

// Connect 建立 TCP 连接、完成 STARTDT 握手并发起首次总召唤。
func (d *iec104Driver) Connect(protocolJSON string) error {
	cfg, err := ParseConfig(protocolJSON)
	if err != nil {
		return err
	}

	// 先摘下并关闭旧连接，再建新连接：站端常只允许一个主站连接，
	// 旧句柄还活着时新拨号可能被拒。
	d.mu.Lock()
	old := d.client
	d.client = nil
	d.cfg = nil
	d.gen++
	gen := d.gen
	d.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}

	c, err := dial(cfg)
	if err != nil {
		return err
	}
	if err := c.start(handshakeTimeout(cfg)); err != nil {
		_ = c.Close()
		return err
	}

	d.mu.Lock()
	if d.gen != gen { // 拨号/握手期间被 Close 或更新的 Connect 取代
		d.mu.Unlock()
		_ = c.Close()
		return errSuperseded
	}
	d.cfg = cfg
	d.client = c
	d.mu.Unlock()

	// 首次总召唤不阻塞 Connect：站端点位数大时总召唤可能跑很久，
	// Connect 只负责把链路拉起来。首次 Read 会等待在途总召唤。
	c.requestGI(false)
	return nil
}

// Ping 测试站端连通性。
//
// 有匹配的活连接时复用该会话，只发 TESTFR act/con；否则建立临时连接：
// 拨号 → STARTDT → TESTFR → 关闭，不留下任何资源。
func (d *iec104Driver) Ping(protocolJSON string) error {
	cfg, err := ParseConfig(protocolJSON)
	if err != nil {
		return err
	}

	if c := d.liveClient(cfg); c != nil {
		if err := c.TestFR(cfg.Timeout); err != nil {
			return fmt.Errorf("iec104: ping 复用活连接失败: %w", err)
		}
		return nil
	}

	c, err := dial(cfg)
	if err != nil {
		return err
	}
	defer c.Close()
	if err := c.start(handshakeTimeout(cfg)); err != nil {
		return err
	}
	if err := c.TestFR(cfg.Timeout); err != nil {
		return err
	}
	return nil
}

// MatchConnection 见 driver.ConnectionMatcher。
func (d *iec104Driver) MatchConnection(protocolJSON string) bool {
	cfg, err := ParseConfig(protocolJSON)
	if err != nil {
		return false // 保守：解析不了就不复用，让 Ping 去报真正的配置错误
	}
	return d.liveClient(cfg) != nil
}

// Read 从快照读取点位值。
//
// IEC104 不是逐点请求-应答协议：值由总召唤与自发/周期上送持续更新，Read 只取
// 最近值。逐点失败进质量码，只有链路级失败才返回 error（采集引擎据此重连）。
func (d *iec104Driver) Read(addrs []driver.DeviceAddress) ([]driver.ReadResult, error) {
	d.mu.RLock()
	c := d.client
	d.mu.RUnlock()

	if c == nil || !c.IsConnected() {
		if c != nil {
			if err := c.Err(); err != nil {
				return nil, fmt.Errorf("iec104: 未连接: %w", err)
			}
		}
		return nil, errors.New("iec104: 未连接")
	}

	// addrKey 与 addrs 平行，记录每个点位的快照查询键；keys 只收合法地址。
	// 键带 Kind：同一个 IOA 在非标站端上可能同时有多种 ASDU 类型，点位配置的
	// Kind 决定读哪一类（见 client.pickEntry），两个点位配在同一 IOA 但类别
	// 不同时也不会互相覆盖。
	addrKey := make([]ioKind, len(addrs))
	invalid := make([]bool, len(addrs))
	keys := make([]ioKind, 0, len(addrs))
	for i := range addrs {
		ioa, ok := ParseIOA(addrs[i].Name)
		if !ok {
			invalid[i] = true
			c.warnOnce("badaddr:"+addrs[i].ID,
				"点位 %q（id=%s）地址不是合法 IOA，标记 quality=bad-address", addrs[i].Name, addrs[i].ID)
			continue
		}
		k := ioKind{ioa: ioa, kind: typeKind(addrs[i].DataType)}
		addrKey[i] = k
		keys = append(keys, k)
	}

	var snap map[ioKind]cacheEntry
	missingQ := driver.QualityBadComms
	if len(keys) > 0 {
		snap = c.snapshot(keys)
		if !allPresent(snap, keys) {
			snap = c.awaitValues(keys, readGIWait)
			if !c.IsConnected() {
				if err := c.Err(); err != nil {
					return nil, fmt.Errorf("iec104: 连接中断: %w", err)
				}
				return nil, errors.New("iec104: 连接中断")
			}
			if !allPresent(snap, keys) {
				missingQ = c.missingQuality()
			}
		}
	}

	results := make([]driver.ReadResult, len(addrs))
	for i := range addrs {
		a := &addrs[i]
		r := driver.ReadResult{
			DeviceAddressID: a.ID,
			DataType:        a.DataType,
			Kind:            typeKind(a.DataType),
		}
		if invalid[i] {
			r.Quality = driver.QualityBadAddress
			results[i] = r
			continue
		}
		if e, ok := snap[addrKey[i]]; ok {
			r.Value = formatValue(e.val, a.DataType)
			r.Quality = e.quality
			if r.Kind == "" {
				r.Kind = naturalKind(e.val)
			}
		} else {
			r.Quality = missingQ
		}
		results[i] = r
	}
	return results, nil
}

// IsConnected 报告链路是否可用。
func (d *iec104Driver) IsConnected() bool {
	d.mu.RLock()
	c := d.client
	d.mu.RUnlock()
	return c != nil && c.IsConnected()
}

// Close 关闭连接并清空状态。自增辈分，让仍在拨号/握手中的 Connect 放弃安装。
func (d *iec104Driver) Close() error {
	d.mu.Lock()
	c := d.client
	d.client = nil
	d.cfg = nil
	d.gen++
	d.mu.Unlock()
	if c != nil {
		return c.Close()
	}
	return nil
}

// liveClient 返回与 cfg 描述同一条链路的活连接；没有则返回 nil。
func (d *iec104Driver) liveClient(cfg *Config) *client {
	d.mu.RLock()
	c := d.client
	live := d.cfg
	d.mu.RUnlock()
	if c == nil || live == nil || !c.IsConnected() {
		return nil
	}
	if !sameLink(live, cfg) {
		return nil
	}
	return c
}

// sameLink 比较两条配置是否指向同一条 IEC104 链路。
//
// 只比较会改变链路语义的字段：host、port、CA、CA 长度、OA。超时与召唤周期
// 不影响「这条连接服务的是不是同一个站」，不参与比较。
func sameLink(a, b *Config) bool {
	return a != nil && b != nil &&
		strings.EqualFold(a.Host, b.Host) &&
		a.Port == b.Port &&
		a.CommonAddress == b.CommonAddress &&
		a.CommonAddressSize == b.CommonAddressSize &&
		a.OriginatorAddress == b.OriginatorAddress
}

// handshakeTimeout 把 STARTDT 握手限制在协议超时与 10s 的较小者。
func handshakeTimeout(cfg *Config) time.Duration {
	t := cfg.Timeout
	if t <= 0 {
		t = time.Duration(defaultTimeoutMS) * time.Millisecond
	}
	if t > minStartHandshakeTimeout {
		t = minStartHandshakeTimeout
	}
	return t
}

// naturalKind 值的自然 Kind，用于点位未配置 DataType 时回填 ReadResult.Kind。
func naturalKind(v value) string {
	switch v.kind {
	case "bool":
		return driver.KindBool
	case "int":
		return driver.KindInt
	case "uint":
		return driver.KindUInt
	case "float":
		return driver.KindFloat
	default:
		return ""
	}
}
