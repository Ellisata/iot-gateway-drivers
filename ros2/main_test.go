// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package main

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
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
			Field       string   `json:"field"`
			Title       string   `json:"title"`
			SyncTarget  string   `json:"syncTarget"`
			SyncTargets []string `json:"syncTargets"`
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
		if r.Title == "" {
			t.Errorf("字段 %q 缺少标题", r.Field)
		}
		// syncTarget / syncTargets 规则是前端联动辅助字段（如常用 topic 快选），不提交给驱动
		if r.SyncTarget != "" || len(r.SyncTargets) > 0 {
			continue
		}
		if formFields[r.Field] {
			t.Errorf("表单字段 %q 重复", r.Field)
		}
		formFields[r.Field] = true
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

var formLanguageToken = regexp.MustCompile(`\{\{\s*\$t\.([\w.$-]+)\s*\}\}`)

// TestFormLanguageKeysCovered 表单 rule 里引用的每个 {{$t.key}} 都必须在
// zh-cn 与 en 里有译文，否则界面上会把原始 key 当成文案显示。
func TestFormLanguageKeysCovered(t *testing.T) {
	var form struct {
		Rule    json.RawMessage `json:"rule"`
		Options struct {
			Language map[string]map[string]string `json:"language"`
		} `json:"options"`
	}
	if err := json.Unmarshal([]byte(formROS2), &form); err != nil {
		t.Fatalf("解析表单失败: %v", err)
	}
	matches := formLanguageToken.FindAllStringSubmatch(string(form.Rule), -1)
	if len(matches) == 0 {
		t.Fatal("表单里没有找到任何 {{$t.key}} 文案引用")
	}
	for _, lang := range []string{"zh-cn", "en"} {
		dict := form.Options.Language[lang]
		for _, m := range matches {
			if strings.TrimSpace(dict[m[1]]) == "" {
				t.Errorf("语言 %s 缺少文案 %q", lang, m[1])
			}
		}
	}
}

// TestTopicsFormOptionsParse topics 由“常用 topic 快选（syncTarget=topics）+
// topics 文本配置”两部分组成：快选的值必须能被驱动解析，topics 默认值也必须是
// 合法的按行分隔订阅文本。
func TestTopicsFormOptionsParse(t *testing.T) {
	type topicOption struct {
		Label string          `json:"label"`
		Value json.RawMessage `json:"value"`
	}
	type formRule struct {
		Field      string          `json:"field"`
		Type       string          `json:"type"`
		SyncTarget string          `json:"syncTarget"`
		Value      json.RawMessage `json:"value"`
		Props      struct {
			Multiple bool   `json:"multiple"`
			Input    string `json:"type"`
		} `json:"props"`
		Options []topicOption `json:"options"`
	}
	var form struct {
		Rule []formRule `json:"rule"`
	}
	if err := json.Unmarshal([]byte(formROS2), &form); err != nil {
		t.Fatalf("解析表单失败: %v", err)
	}
	var topics, preset *formRule
	for i := range form.Rule {
		switch {
		case form.Rule[i].Field == "topics":
			topics = &form.Rule[i]
		case form.Rule[i].SyncTarget == "topics":
			preset = &form.Rule[i]
		}
	}
	if topics == nil {
		t.Fatal("表单缺少 topics 字段")
	}
	if preset == nil {
		t.Fatal("表单缺少 syncTarget=topics 的常用 topic 快选字段")
	}
	if topics.Type != "input" || topics.Props.Input != "textarea" {
		t.Fatalf("topics 应为文本配置（textarea），当前 type=%q props.type=%q", topics.Type, topics.Props.Input)
	}
	if preset.Type != "select" || !preset.Props.Multiple {
		t.Fatalf("常用 topic 快选应为多选下拉，当前 type=%q multiple=%v", preset.Type, preset.Props.Multiple)
	}
	if len(preset.Options) == 0 {
		t.Fatal("常用 topic 快选没有任何预置选项")
	}
	parse := func(topicsJSON string) error {
		_, err := ros2drv.ParseConfig(`{"url":"ws://127.0.0.1:9090","topics":` + topicsJSON + `}`)
		return err
	}
	if err := parse(string(topics.Value)); err != nil {
		t.Errorf("topics 默认值无法解析: %v", err)
	}
	seen := make(map[string]bool, len(preset.Options))
	for _, opt := range preset.Options {
		var value string
		if err := json.Unmarshal(opt.Value, &value); err != nil || value == "" || opt.Label == "" {
			t.Errorf("快选选项缺少 label 或字符串 value: %+v", opt)
			continue
		}
		if seen[value] {
			t.Errorf("快选选项 value 重复: %q", value)
		}
		seen[value] = true
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("序列化选项失败: %v", err)
		}
		if err := parse(string(raw)); err != nil {
			t.Errorf("快选选项 %q 无法解析: %v", value, err)
		}
	}
}

// TestControlFormPresetsParse 协议配置的下拉预置值必须都能被驱动解析：
// controlTopic / controlType 为可直接输入自定义值的下拉；控制帧模板、安全帧与
// 数值预设是整段替换（syncMode=replace）的单值快选；控制场景快选一次写入多个
// 字段（syncMode=multi）；控制服务与 Action 快选分别按行 / JSON 数组项增删。
func TestControlFormPresetsParse(t *testing.T) {
	type option struct {
		Label string          `json:"label"`
		Value json.RawMessage `json:"value"`
	}
	type formRule struct {
		Field       string   `json:"field"`
		Type        string   `json:"type"`
		SyncTarget  string   `json:"syncTarget"`
		SyncTargets []string `json:"syncTargets"`
		SyncMode    string   `json:"syncMode"`
		SyncKey     string   `json:"syncKey"`
		Options     []option `json:"options"`
		Props       struct {
			Multiple    bool `json:"multiple"`
			Filterable  bool `json:"filterable"`
			AllowCreate bool `json:"allowCreate"`
		} `json:"props"`
	}
	var form struct {
		Rule []formRule `json:"rule"`
	}
	if err := json.Unmarshal([]byte(formROS2), &form); err != nil {
		t.Fatalf("解析表单失败: %v", err)
	}
	byField := make(map[string]*formRule, len(form.Rule))
	for i := range form.Rule {
		byField[form.Rule[i].Field] = &form.Rule[i]
	}
	stringValue := func(raw json.RawMessage) (string, bool) {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", false
		}
		return s, true
	}
	configFields := make(map[string]bool)
	for _, name := range ros2drv.ConfigFieldNames() {
		configFields[name] = true
	}

	// controlTopic / controlType：select + filterable + allowCreate，预置选项非空。
	for _, field := range []string{"controlTopic", "controlType"} {
		rule := byField[field]
		if rule == nil {
			t.Fatalf("表单缺少 %s 字段", field)
		}
		if rule.Type != "select" || !rule.Props.Filterable || !rule.Props.AllowCreate {
			t.Errorf("%s 应为可输入自定义值的下拉（select/filterable/allowCreate），当前 %+v", field, rule.Props)
		}
		if len(rule.Options) == 0 {
			t.Errorf("%s 没有任何预置选项", field)
		}
		for _, opt := range rule.Options {
			sv, ok := stringValue(opt.Value)
			if opt.Label == "" || !ok || sv == "" {
				t.Errorf("%s 选项缺少 label 或字符串 value: label=%q value=%s", field, opt.Label, string(opt.Value))
			}
		}
	}

	parse := func(extra string) error {
		_, err := ros2drv.ParseConfig(`{"url":"ws://127.0.0.1:9090","topics":"/odom|nav_msgs/msg/Odometry|best_effort","controlTopic":"/cmd_vel","controlType":"geometry_msgs/msg/Twist"` + extra + `}`)
		return err
	}

	// 整段替换模式的单值快选：选项值必须是完整 JSON 对象且能通过 ParseConfig。
	for _, tc := range []struct{ field, target, cfgKey string }{
		{"controlTemplatePreset", "controlTemplate", "controlTemplate"},
		{"controlSafeFramePreset", "controlSafeFrame", "controlSafeFrame"},
	} {
		rule := byField[tc.field]
		if rule == nil {
			t.Fatalf("表单缺少 %s 字段", tc.field)
		}
		if rule.Type != "select" || rule.Props.Multiple {
			t.Errorf("%s 应为单选下拉，当前 type=%q multiple=%v", tc.field, rule.Type, rule.Props.Multiple)
		}
		if rule.SyncTarget != tc.target || rule.SyncMode != "replace" {
			t.Errorf("%s 应声明 syncTarget=%q syncMode=replace，当前 syncTarget=%q syncMode=%q", tc.field, tc.target, rule.SyncTarget, rule.SyncMode)
		}
		if len(rule.Options) == 0 {
			t.Errorf("%s 没有任何预置选项", tc.field)
		}
		seen := make(map[string]bool, len(rule.Options))
		for _, opt := range rule.Options {
			sv, ok := stringValue(opt.Value)
			if opt.Label == "" || !ok || sv == "" {
				t.Errorf("%s 选项缺少 label 或字符串 value: label=%q value=%s", tc.field, opt.Label, string(opt.Value))
				continue
			}
			if seen[sv] {
				t.Errorf("%s 选项 value 重复: %q", tc.field, sv)
			}
			seen[sv] = true
			var obj map[string]any
			if err := json.Unmarshal([]byte(sv), &obj); err != nil || obj == nil {
				t.Errorf("%s 选项值不是合法 JSON 对象: %v（%q）", tc.field, err, sv)
				continue
			}
			raw, _ := json.Marshal(sv)
			if err := parse(`,"` + tc.cfgKey + `":` + string(raw)); err != nil {
				t.Errorf("%s 选项 %q 无法被驱动解析: %v", tc.field, opt.Label, err)
			}
		}
	}

	// 控制场景快选：单值下拉 + 多字段映射，每个选项都必须能作为完整控制配置解析。
	scenario := byField["controlScenarioPreset"]
	if scenario == nil {
		t.Fatal("表单缺少 controlScenarioPreset 字段")
	}
	if scenario.Type != "select" || scenario.Props.Multiple {
		t.Errorf("controlScenarioPreset 应为单选下拉，当前 type=%q multiple=%v", scenario.Type, scenario.Props.Multiple)
	}
	if scenario.SyncMode != "multi" || len(scenario.SyncTargets) == 0 || scenario.SyncTarget != "" {
		t.Errorf("controlScenarioPreset 应声明 syncMode=multi 与 syncTargets，当前 syncMode=%q syncTargets=%v syncTarget=%q", scenario.SyncMode, scenario.SyncTargets, scenario.SyncTarget)
	}
	wantTargets := map[string]bool{
		"controlTopic": true, "controlType": true, "controlQoS": true, "controlTemplate": true, "controlSafeFrame": true,
	}
	for _, target := range scenario.SyncTargets {
		if !wantTargets[target] {
			t.Errorf("controlScenarioPreset 的 syncTargets 含意外字段 %q", target)
		}
		if !configFields[target] {
			t.Errorf("controlScenarioPreset 的 syncTargets 字段 %q 不是驱动配置字段", target)
		}
	}
	if len(scenario.Options) == 0 {
		t.Fatal("controlScenarioPreset 没有任何预置选项")
	}
	for _, opt := range scenario.Options {
		sv, ok := stringValue(opt.Value)
		if opt.Label == "" || !ok || sv == "" {
			t.Errorf("controlScenarioPreset 选项缺少 label 或字符串 value: label=%q", opt.Label)
			continue
		}
		var mapping map[string]json.RawMessage
		if err := json.Unmarshal([]byte(sv), &mapping); err != nil || len(mapping) == 0 {
			t.Errorf("controlScenarioPreset 选项值不是合法 JSON 映射: %v（%q）", err, sv)
			continue
		}
		cfg := map[string]any{
			"url":    "ws://127.0.0.1:9090",
			"topics": "/odom|nav_msgs/msg/Odometry|best_effort",
		}
		for field, rawVal := range mapping {
			if !configFields[field] {
				t.Errorf("controlScenarioPreset 选项映射含非配置字段 %q", field)
			}
			cfg[field] = rawVal
		}
		raw, _ := json.Marshal(cfg)
		if _, err := ros2drv.ParseConfig(string(raw)); err != nil {
			t.Errorf("controlScenarioPreset 选项 %q 无法被驱动解析: %v", opt.Label, err)
		}
	}

	// 数值预设：select 单值 + replace 模式，选项必须是数字且能解析进对应整型字段。
	for _, tc := range []struct{ field, target, cfgKey string }{
		{"staleMsPreset", "staleMs", "staleMs"},
		{"controlWatchdogMsPreset", "controlWatchdogMs", "controlWatchdogMs"},
	} {
		rule := byField[tc.field]
		if rule == nil {
			t.Fatalf("表单缺少 %s 字段", tc.field)
		}
		if rule.Type != "select" || rule.Props.Multiple {
			t.Errorf("%s 应为单选下拉，当前 type=%q multiple=%v", tc.field, rule.Type, rule.Props.Multiple)
		}
		if rule.SyncTarget != tc.target || rule.SyncMode != "replace" {
			t.Errorf("%s 应声明 syncTarget=%q syncMode=replace，当前 syncTarget=%q syncMode=%q", tc.field, tc.target, rule.SyncTarget, rule.SyncMode)
		}
		if len(rule.Options) == 0 {
			t.Errorf("%s 没有任何预置选项", tc.field)
		}
		seen := make(map[string]bool, len(rule.Options))
		for _, opt := range rule.Options {
			if opt.Label == "" || len(opt.Value) == 0 {
				t.Errorf("%s 选项缺少 label 或 value: %+v", tc.field, opt)
				continue
			}
			var num float64
			if err := json.Unmarshal(opt.Value, &num); err != nil {
				t.Errorf("%s 选项 value 必须是数字（inputNumber 提交要求）: %s", tc.field, string(opt.Value))
				continue
			}
			key := string(opt.Value)
			if seen[key] {
				t.Errorf("%s 选项 value 重复: %s", tc.field, key)
			}
			seen[key] = true
			if err := parse(`,"` + tc.cfgKey + `":` + key); err != nil {
				t.Errorf("%s 选项 %q 无法被驱动解析: %v", tc.field, opt.Label, err)
			}
		}
	}

	// 控制服务快选：多选，选项值是完整服务行。
	svcRule := byField["controlServicesPreset"]
	if svcRule == nil {
		t.Fatal("表单缺少 controlServicesPreset 字段")
	}
	if svcRule.Type != "select" || !svcRule.Props.Multiple {
		t.Errorf("controlServicesPreset 应为多选下拉，当前 type=%q multiple=%v", svcRule.Type, svcRule.Props.Multiple)
	}
	if svcRule.SyncTarget != "controlServices" || svcRule.SyncMode != "" {
		t.Errorf("controlServicesPreset 应声明 syncTarget=controlServices 且不设 syncMode，当前 syncTarget=%q syncMode=%q", svcRule.SyncTarget, svcRule.SyncMode)
	}
	if len(svcRule.Options) == 0 {
		t.Error("controlServicesPreset 没有任何预置选项")
	}
	for _, opt := range svcRule.Options {
		sv, ok := stringValue(opt.Value)
		if opt.Label == "" || !ok || sv == "" {
			t.Errorf("controlServicesPreset 选项缺少 label 或字符串 value: label=%q", opt.Label)
			continue
		}
		raw, _ := json.Marshal(sv)
		if err := parse(`,"controlServices":` + string(raw)); err != nil {
			t.Errorf("controlServicesPreset 选项 %q 无法被驱动解析: %v", opt.Label, err)
		}
	}

	// Action 快选：多选 + jsonArray 模式，按 name 匹配；每个选项本身必须是合法的
	// Action 对象，包成数组后能通过 ParseConfig。
	actRule := byField["actionsPreset"]
	if actRule == nil {
		t.Fatal("表单缺少 actionsPreset 字段")
	}
	if actRule.Type != "select" || !actRule.Props.Multiple {
		t.Errorf("actionsPreset 应为多选下拉，当前 type=%q multiple=%v", actRule.Type, actRule.Props.Multiple)
	}
	if actRule.SyncTarget != "actions" || actRule.SyncMode != "jsonArray" || actRule.SyncKey != "name" {
		t.Errorf("actionsPreset 应声明 syncTarget=actions syncMode=jsonArray syncKey=name，当前 syncTarget=%q syncMode=%q syncKey=%q", actRule.SyncTarget, actRule.SyncMode, actRule.SyncKey)
	}
	if len(actRule.Options) == 0 {
		t.Error("actionsPreset 没有任何预置选项")
	}
	seenActionNames := make(map[string]bool, len(actRule.Options))
	for _, opt := range actRule.Options {
		sv, ok := stringValue(opt.Value)
		if opt.Label == "" || !ok || sv == "" {
			t.Errorf("actionsPreset 选项缺少 label 或字符串 value: label=%q", opt.Label)
			continue
		}
		var obj struct {
			Name string `json:"name"`
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(sv), &obj); err != nil || obj.Name == "" || obj.Type == "" {
			t.Errorf("actionsPreset 选项值不是含 name/type 的合法 Action 对象: %v（%q）", err, sv)
			continue
		}
		if seenActionNames[obj.Name] {
			t.Errorf("actionsPreset 选项 name 重复: %q", obj.Name)
		}
		seenActionNames[obj.Name] = true
		raw, _ := json.Marshal("[" + sv + "]")
		if err := parse(`,"actions":` + string(raw)); err != nil {
			t.Errorf("actionsPreset 选项 %q 无法被驱动解析: %v", opt.Label, err)
		}
	}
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

// TestTopicListersMatchTopicList 与 TestProbersMatchDiscovery 同构：声明了
// TopicList 的协议必须有对应的 lister，反之亦然。
func TestTopicListersMatchTopicList(t *testing.T) {
	ls := topicListers()
	declared := make(map[string]bool)
	for _, p := range meta().Protocols {
		if p.TopicList == nil {
			continue
		}
		declared[p.Name] = true
		if _, ok := ls[p.Name]; !ok {
			t.Errorf("协议 %q 声明了 TopicList 却没有对应的 lister"+
				"（漏配会让插件**启动即失败**）", p.Name)
		}
	}
	for name := range ls {
		if !declared[name] {
			t.Errorf("协议 %q 有 lister 但没声明 TopicList，它永远不会被调用", name)
		}
	}
	if len(declared) == 0 {
		t.Fatal("ROS2.Bridge 应声明 TopicList 能力，否则设备表单不会出现「从设备读取 topic 列表」按钮")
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
