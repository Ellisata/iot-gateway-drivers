// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package main

import (
	"encoding/json"
	"sort"
	"testing"

	ros2drv "github.com/Ellisata/iot-gateway-drivers/ros2/ros2drv"
	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// TestMetaValid 插件清单必须能通过 SDK 自校验。
func TestMetaValid(t *testing.T) {
	m := meta()
	if err := m.Validate(); err != nil {
		t.Fatalf("Meta.Validate() = %v，插件会被网关拒绝加载", err)
	}
	if len(m.Types) == 0 || len(m.TypeMap) == 0 {
		t.Fatal("Types / TypeMap 不能为空")
	}
	for _, p := range m.Protocols {
		if !json.Valid(p.FormJSON) {
			t.Errorf("协议 %q 的 FormJSON 不是合法 JSON", p.Name)
		}
	}
}

// TestProtocolIdentityPinned 协议名与 scope 发布后冻结。
func TestProtocolIdentityPinned(t *testing.T) {
	if ros2drv.ProtocolName != "ROS2.Bridge" {
		t.Errorf("协议名 = %q，发布原值是 \"ROS2.Bridge\"", ros2drv.ProtocolName)
	}
	if ros2drv.PluginScope != "ros2" {
		t.Errorf("scope = %q，发布原值是 \"ros2\"", ros2drv.PluginScope)
	}
	m := meta()
	if m.Scope != ros2drv.PluginScope {
		t.Errorf("Meta.Scope = %q", m.Scope)
	}
	if len(m.Protocols) != 1 || m.Protocols[0].Name != ros2drv.ProtocolName {
		t.Fatalf("Meta.Protocols = %+v", m.Protocols)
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

// TestCommonTypesCovered 前端通用类型下拉的所有名字都必须有映射。
func TestCommonTypesCovered(t *testing.T) {
	m := meta()
	for _, name := range driver.CommonDataTypes {
		if _, ok := m.TypeMap[name]; !ok {
			t.Errorf("通用类型 %q 没有 TypeMap 映射，前端下拉会缺项", name)
		}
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
	if err := json.Unmarshal([]byte(formROS2), &form); err != nil {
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
	for _, name := range ros2drv.ConfigFieldNames() {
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

// TestProbersMatchDiscovery 声明了 Discovery 的协议必须有对应的 prober，反之亦然。
//
// driversdk.Serve 启动时也查这一条，但那时插件已经被网关拉起、失败表现为
// "整个插件不可用"；在 CI 里失败能直接定位到 main.go 漏配。
func TestProbersMatchDiscovery(t *testing.T) {
	ps := probers()
	declared := make(map[string]bool)
	for _, p := range meta().Protocols {
		if p.Discovery == nil {
			continue
		}
		declared[p.Name] = true
		if _, ok := ps[p.Name]; !ok {
			t.Errorf("协议 %q 声明了 Discovery 却没有对应的 prober"+
				"（漏配会让插件**启动即失败**，整个插件一起不可用）", p.Name)
		}
	}
	for name := range ps {
		if !declared[name] {
			t.Errorf("协议 %q 有 prober 但没声明 Discovery，它永远不会被调用", name)
		}
	}
	if len(declared) == 0 {
		t.Fatal("ROS2.Bridge 应声明局域网扫描能力，否则设备扫描页的协议下拉里没有 ROS 2")
	}
}

// TestPointFindersMatchPointDiscovery 与 TestProbersMatchDiscovery 同构。
func TestPointFindersMatchPointDiscovery(t *testing.T) {
	fs := finders()
	declared := make(map[string]bool)
	for _, p := range meta().Protocols {
		if p.PointDiscovery == nil {
			continue
		}
		declared[p.Name] = true
		if _, ok := fs[p.Name]; !ok {
			t.Errorf("协议 %q 声明了 PointDiscovery 却没有对应的 finder"+
				"（漏配会让插件**启动即失败**）", p.Name)
		}
	}
	for name := range fs {
		if !declared[name] {
			t.Errorf("协议 %q 有 finder 但没声明 PointDiscovery，它永远不会被调用", name)
		}
	}
	if len(declared) == 0 {
		t.Fatal("ROS2.Bridge 应声明点位扫描能力，否则设备地址页不会出现「自动发现点位」按钮")
	}
}
