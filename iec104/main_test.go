// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package main

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"

	iec104drv "github.com/Ellisata/iot-gateway-drivers/iec104/iec104drv"
	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// TestMetaValid 插件清单必须能通过 SDK 自校验。
func TestMetaValid(t *testing.T) {
	m := meta()
	if err := m.Validate(); err != nil {
		t.Fatalf("Meta.Validate() = %v，插件会被网关拒绝加载", err)
	}
	if len(m.Types) == 0 {
		t.Fatal("Meta.Types 为空，网关的类型下拉与地址校验都会失去依据")
	}
	if len(m.TypeMap) == 0 {
		t.Fatal("Meta.TypeMap 为空")
	}
	for _, p := range m.Protocols {
		if !json.Valid(p.FormJSON) {
			t.Errorf("协议 %q 的 FormJSON 不是合法 JSON", p.Name)
		}
	}
}

// TestFactoriesMatchProtocols 工厂的键必须与协议名逐一对应。
func TestFactoriesMatchProtocols(t *testing.T) {
	fs := factories()
	m := meta()

	for _, p := range m.Protocols {
		factory, ok := fs[p.Name]
		if !ok {
			t.Errorf("协议 %q 没有对应的工厂", p.Name)
			continue
		}
		if d := factory(); d == nil {
			t.Errorf("协议 %q 的工厂返回了 nil", p.Name)
		}
	}
	if len(fs) != len(m.Protocols) {
		t.Errorf("工厂数 %d != 协议数 %d", len(fs), len(m.Protocols))
	}
}

// TestProtocolIdentityPinned 协议名与 scope 发布后冻结。
func TestProtocolIdentityPinned(t *testing.T) {
	cases := []struct{ got, want, what string }{
		{iec104drv.ProtocolName, "IEC104", "协议名"},
		{iec104drv.PluginScope, "iec104", "类型 scope"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %q，发布原值是 %q —— 改成别的会让既有设备静默采不到值",
				c.what, c.got, c.want)
		}
	}

	m := meta()
	if m.Scope != iec104drv.PluginScope {
		t.Errorf("Meta.Scope = %q, 期望 %q", m.Scope, iec104drv.PluginScope)
	}
	if len(m.Protocols) != 1 || m.Protocols[0].Name != iec104drv.ProtocolName {
		t.Fatalf("Meta.Protocols = %+v", m.Protocols)
	}
}

// TestFormsMatchConfigStruct 表单里的 field 必须与驱动实际读取的配置键一一对应。
func TestFormsMatchConfigStruct(t *testing.T) {
	var form struct {
		Rule []struct {
			Field string `json:"field"`
			Title string `json:"title"`
		} `json:"rule"`
	}
	if err := json.Unmarshal([]byte(formIEC104), &form); err != nil {
		t.Fatalf("解析表单失败: %v", err)
	}
	if len(form.Rule) == 0 {
		t.Fatal("表单没有任何字段")
	}

	formFields := make(map[string]bool, len(form.Rule))
	for _, r := range form.Rule {
		if r.Field == "" {
			t.Errorf("表单里有一项没有 field（title=%q）", r.Title)
			continue
		}
		if formFields[r.Field] {
			t.Errorf("表单字段 %q 重复", r.Field)
		}
		formFields[r.Field] = true
		if r.Title == "" {
			t.Errorf("字段 %q 缺少标题", r.Field)
		}
	}

	configFields := make(map[string]bool)
	for _, name := range iec104drv.ConfigFieldNames() {
		configFields[name] = true
	}

	if diff := setDiff(configFields, formFields); len(diff) > 0 {
		t.Errorf("配置字段 %v 没有出现在表单里 —— 用户无法配置它们", diff)
	}
	if diff := setDiff(formFields, configFields); len(diff) > 0 {
		t.Errorf("表单里出现了配置结构没有的字段 %v —— 用户填了也不生效", diff)
	}
}

func setDiff(a, b map[string]bool) []string {
	var out []string
	for k := range a {
		if !b[k] {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// TestFormDefaultsArePresent 除 host 外每一项都必须带默认值。
func TestFormDefaultsArePresent(t *testing.T) {
	var form struct {
		Rule []struct {
			Field string          `json:"field"`
			Value json.RawMessage `json:"value"`
		} `json:"rule"`
	}
	if err := json.Unmarshal([]byte(formIEC104), &form); err != nil {
		t.Fatalf("解析表单失败: %v", err)
	}
	for _, r := range form.Rule {
		if r.Field == "host" {
			if len(r.Value) != 0 {
				t.Errorf("host 应留空由现场填写，却带了默认值 %s", r.Value)
			}
			continue
		}
		if len(r.Value) == 0 {
			t.Errorf("表单字段 %q 没有默认值", r.Field)
		}
	}
}

// TestTypesUseBareNames Types() 上报的名称必须是裸名（不带 scope 前缀）。
func TestTypesUseBareNames(t *testing.T) {
	types := iec104drv.Types()
	if len(types) == 0 {
		t.Fatal("Types() 返回空列表")
	}
	for _, dt := range types {
		if dt == nil {
			t.Error("Types() 中出现 nil 项")
			continue
		}
		if strings.Contains(dt.Name, ".") {
			t.Errorf("类型 %q 带了 scope 前缀，网关会再拼一次得到无效名", dt.Name)
		}
		if dt.Kind == "" {
			t.Errorf("类型 %q 缺少 Kind", dt.Name)
		}
	}
}

// TestAllCommonTypesMapped 13 个通用类型必须全部有映射，否则前端下拉缺项。
func TestAllCommonTypesMapped(t *testing.T) {
	tm := iec104drv.CommonTypeMap()
	for _, name := range driver.CommonDataTypes {
		if internal, ok := tm[name]; !ok || internal == "" {
			t.Errorf("通用类型 %q 没有映射到内部类型", name)
		}
	}
}

// TestTypesCoverAllMappedNames TypeMap 的 value 必须出现在 Types 中。
func TestTypesCoverAllMappedNames(t *testing.T) {
	have := make(map[string]bool)
	for _, dt := range iec104drv.Types() {
		have[dt.Name] = true
	}
	for common, internal := range iec104drv.CommonTypeMap() {
		if !have[internal] {
			t.Errorf("通用类型 %q → 内部类型 %q 不在 Types() 里", common, internal)
		}
	}
}

// TestCapabilitiesPinned 声明设备扫描、点位扫描与控制下发，其余能力一律不开。
func TestCapabilitiesPinned(t *testing.T) {
	for _, p := range meta().Protocols {
		if p.Discovery == nil {
			t.Errorf("协议 %q 应声明 Discovery（STARTDT 握手探测，probe.go）", p.Name)
		} else {
			d := p.Discovery
			if d.DefaultPort != 2404 {
				t.Errorf("协议 %q 的 Discovery.DefaultPort = %d，期望 2404", p.Name, d.DefaultPort)
			}
			if d.TargetMode != driver.TargetModeUnicast {
				t.Errorf("协议 %q 的 Discovery.TargetMode = %q，期望 unicast", p.Name, d.TargetMode)
			}
			if d.Transport != driver.ProbeTransportTCP {
				t.Errorf("协议 %q 的 Discovery.Transport = %q，期望 tcp（探测第一步就是拨号）",
					p.Name, d.Transport)
			}
		}
		if p.PointDiscovery == nil {
			t.Errorf("协议 %q 应声明 PointDiscovery（总召唤枚举，pointscan.go）", p.Name)
		}
		if !p.Writable {
			t.Errorf("协议 %q 应声明 Writable（控制下发已实现，driver.Writer）", p.Name)
		}
		if p.SerialExclusive {
			t.Errorf("协议 %q 不应声明 SerialExclusive", p.Name)
		}
		if p.SerialProxy {
			t.Errorf("协议 %q 不应声明 SerialProxy", p.Name)
		}
	}
}

// TestProbersMatchDiscovery 声明了 Discovery 的协议必须有 prober，
// 没声明的不得出现在 probers 里（Serve 启动时会做同一条校验，这里提前到测试）。
func TestProbersMatchDiscovery(t *testing.T) {
	ps := probers()
	declared := make(map[string]bool)
	for _, p := range meta().Protocols {
		if p.Discovery == nil {
			continue
		}
		declared[p.Name] = true
		if _, ok := ps[p.Name]; !ok {
			t.Errorf("协议 %q 声明了 Discovery 但没有对应的 prober", p.Name)
		}
	}
	for name := range ps {
		if !declared[name] {
			t.Errorf("协议 %q 有 prober 但没有声明 Discovery", name)
		}
	}
}

// TestPointFindersMatchPointDiscovery 声明了 PointDiscovery 的协议必须有 finder，
// 没声明的不得出现在 finders 里（Serve 启动时会做同一条校验，这里提前到测试）。
func TestPointFindersMatchPointDiscovery(t *testing.T) {
	fs := finders()
	declared := make(map[string]bool)
	for _, p := range meta().Protocols {
		if p.PointDiscovery != nil {
			declared[p.Name] = true
			if _, ok := fs[p.Name]; !ok {
				t.Errorf("协议 %q 声明了 PointDiscovery 但没有对应的 finder", p.Name)
			}
		}
	}
	for name := range fs {
		if !declared[name] {
			t.Errorf("协议 %q 有 finder 但没有声明 PointDiscovery", name)
		}
	}
}

// TestWritable 工厂返回的实例必须实现 driver.Writer（与 Writable=true 一致），
// 否则 driversdk.Serve 启动即失败。
func TestWritable(t *testing.T) {
	for name, factory := range factories() {
		if _, ok := factory().(driver.Writer); !ok {
			t.Errorf("协议 %q 的驱动未实现 Writer，但 Meta 声明为可写", name)
		}
	}
}
