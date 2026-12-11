// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"encoding/json"
	"testing"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

func TestFormatValue(t *testing.T) {
	cases := []struct {
		name string
		v    any
		dt   string
		want string
		ok   bool
		kind string
	}{
		{"float64", 0.25, "float64", "0.25", true, driver.KindFloat},
		{"float32", 0.5, "float32", "0.5", true, driver.KindFloat},
		{"int32 取整", 3.6, "int32", "4", true, driver.KindInt},
		{"uint32", 7.0, "uint32", "7", true, driver.KindUInt},
		{"负 uint 拒绝", -1.0, "uint32", "", false, driver.KindUInt},
		{"bool", true, "bool", "true", true, driver.KindBool},
		{"string", "idle", "string", "idle", true, driver.KindString},
		{"类型不符", "x", "float64", "", false, driver.KindFloat},
		{"未知类型回退自然类型", 1.5, "whatever", "1.5", true, driver.KindFloat},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := formatValue(c.v, c.dt)
			if ok != c.ok || got != c.want {
				t.Errorf("formatValue(%v,%q) = %q,%v, want %q,%v", c.v, c.dt, got, ok, c.want, c.ok)
			}
			if c.ok {
				if k := typeKind(c.dt); k != "" && k != c.kind {
					t.Errorf("typeKind(%q) = %q, want %q", c.dt, k, c.kind)
				}
			}
		})
	}
}

func TestCoerceValue(t *testing.T) {
	cases := []struct {
		s    string
		dt   string
		want any
		ok   bool
	}{
		{"0.5", "float64", 0.5, true},
		{"1", "bool", true, true},
		{"0", "bool", false, true},
		{"42", "int32", int64(42), true},
		{"42", "uint32", uint64(42), true},
		{"2147483647", "int32", int64(2147483647), true},
		{"-2147483648", "int32", int64(-2147483648), true},
		{"2147483648", "int32", nil, false},
		{"-2147483649", "int32", nil, false},
		{"4294967295", "uint32", uint64(4294967295), true},
		{"4294967296", "uint32", nil, false},
		{"9223372036854775807", "int64", int64(9223372036854775807), true},
		{"18446744073709551615", "uint64", uint64(18446744073709551615), true},
		{"1e40", "float32", nil, false},
		{"abc", "float64", nil, false},
		{"-1", "uint32", nil, false},
		{"hello", "string", "hello", true},
	}
	for _, c := range cases {
		got, ok := coerceValue(c.s, c.dt)
		if ok != c.ok {
			t.Errorf("coerceValue(%q,%q) ok = %v, want %v", c.s, c.dt, ok, c.ok)
			continue
		}
		// 失败时驱动返回的是对应类型的零值，测试只关心 ok。
		if ok && got != c.want {
			t.Errorf("coerceValue(%q,%q) = %#v, want %#v", c.s, c.dt, got, c.want)
		}
	}
}

func TestSanitizeJSON(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`{"v":NaN}`, `{"v":null}`},
		{`{"v":Infinity}`, `{"v":null}`},
		{`{"v":-Infinity}`, `{"v":null}`},
		{`{"v":[1,NaN,3]}`, `{"v":[1,null,3]}`},
		{`{"s":"NaN is a string"}`, `{"s":"NaN is a string"}`},
		{`{"s":"he said \"NaN\""}`, `{"s":"he said \"NaN\""}`},
	}
	for _, c := range cases {
		if got := string(sanitizeJSON([]byte(c.in))); got != c.want {
			t.Errorf("sanitizeJSON(%s) = %s, want %s", c.in, got, c.want)
		}
	}

	// 清洗后的报文必须能被 encoding/json 接受。
	var v map[string]any
	if err := json.Unmarshal(sanitizeJSON([]byte(`{"a":NaN,"b":1}`)), &v); err != nil {
		t.Fatalf("清洗后仍无法解析: %v", err)
	}
	if v["a"] != nil || v["b"] != 1.0 {
		t.Errorf("v = %#v", v)
	}
}

func TestCloneJSONIsDeep(t *testing.T) {
	src := map[string]any{"a": []any{map[string]any{"x": 1.0}}}
	clone := cloneJSON(src).(map[string]any)
	clone["a"].([]any)[0].(map[string]any)["x"] = 2.0
	if src["a"].([]any)[0].(map[string]any)["x"] != 1.0 {
		t.Error("cloneJSON 不是深拷贝")
	}
}
