// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"fmt"
	"strconv"
	"strings"
)

// Segment 是消息字段路径的一段：name 或 name[index]。
type Segment struct {
	Name string
	// Index 数组下标，-1 表示该段不是数组。
	Index int
}

func (s Segment) String() string {
	if s.Index < 0 {
		return s.Name
	}
	return s.Name + "[" + strconv.Itoa(s.Index) + "]"
}

// Address 是点位地址：topic#field.path[index]。
//
// 例：
//
//	/joint_states#position[0]
//	/odom#pose.pose.position.x
//	/robot/state#tasks[0].state
//
// 段名必须是消息字段标识符（字母/下划线开头，后接字母、数字、下划线），
// 数组只能是非负整数下标。**不支持通配符与负下标**：点位必须是确定的一个值。
type Address struct {
	Topic    string
	Segments []Segment
}

// ParseAddress 解析一个点位地址。
func ParseAddress(raw string) (Address, error) {
	s := strings.TrimSpace(raw)
	hash := strings.IndexByte(s, '#')
	if hash < 0 {
		return Address{}, fmt.Errorf("地址 %q 缺少 #，应为 topic#field.path", raw)
	}
	topic := strings.TrimSpace(s[:hash])
	path := strings.TrimSpace(s[hash+1:])
	if topic == "" {
		return Address{}, fmt.Errorf("地址 %q 的 topic 为空", raw)
	}
	if !strings.HasPrefix(topic, "/") {
		return Address{}, fmt.Errorf("地址 %q 的 topic 必须以 / 开头", raw)
	}
	if strings.ContainsAny(topic, " \t\r\n#") {
		return Address{}, fmt.Errorf("地址 %q 的 topic 含空白或 #", raw)
	}
	if path == "" {
		return Address{}, fmt.Errorf("地址 %q 缺少字段路径", raw)
	}

	segs, err := parsePath(path)
	if err != nil {
		return Address{}, fmt.Errorf("地址 %q: %w", raw, err)
	}
	return Address{Topic: topic, Segments: segs}, nil
}

// parsePath 解析 field.path[index] 形式的字段路径。
// 点位地址与 topic 的 stampField 共用同一套语法，避免两处漂移。
func parsePath(path string) ([]Segment, error) {
	parts := strings.Split(path, ".")
	segs := make([]Segment, 0, len(parts))
	for _, part := range parts {
		seg, err := parseSegment(part)
		if err != nil {
			return nil, err
		}
		segs = append(segs, seg)
	}
	return segs, nil
}

func parseSegment(part string) (Segment, error) {
	part = strings.TrimSpace(part)
	if part == "" {
		return Segment{}, fmt.Errorf("字段路径含空段")
	}

	name := part
	index := -1
	if open := strings.IndexByte(part, '['); open >= 0 {
		if !strings.HasSuffix(part, "]") {
			return Segment{}, fmt.Errorf("字段段 %q 的数组下标缺少 ]", part)
		}
		name = part[:open]
		idxStr := part[open+1 : len(part)-1]
		if idxStr == "" {
			return Segment{}, fmt.Errorf("字段段 %q 的数组下标为空", part)
		}
		n, err := strconv.Atoi(idxStr)
		if err != nil || n < 0 {
			return Segment{}, fmt.Errorf("字段段 %q 的数组下标必须是非负整数", part)
		}
		index = n
	}
	if !validIdentifier(name) {
		return Segment{}, fmt.Errorf("字段名 %q 不是合法标识符", name)
	}
	return Segment{Name: name, Index: index}, nil
}

func validIdentifier(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r == '_':
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// Key 是地址的规范形式，用作缓存键与去重键。
func (a Address) Key() string {
	var b strings.Builder
	b.WriteString(a.Topic)
	b.WriteByte('#')
	for i, seg := range a.Segments {
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(seg.String())
	}
	return b.String()
}

func (a Address) String() string { return a.Key() }

// Extract 从 rosbridge 解码后的消息树里取出这个地址对应的值。
//
// 树由 map[string]any / []any / 标量组成（encoding/json 的默认形态）。
// 任一层缺失或下标越界返回 false —— 调用方按 QualityBadParse 处理。
func (a Address) Extract(root any) (any, bool) {
	return extractSegments(root, a.Segments)
}

func extractSegments(root any, segs []Segment) (any, bool) {
	cur := root
	for _, seg := range segs {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = obj[seg.Name]
		if !ok {
			return nil, false
		}
		if seg.Index >= 0 {
			arr, ok := cur.([]any)
			if !ok || seg.Index >= len(arr) {
				return nil, false
			}
			cur = arr[seg.Index]
		}
	}
	return cur, true
}

// Set 把 val 写入 root 的该地址位置，按需创建中间对象与数组。
//
// root 必须是 JSON 对象。模板里已有的字段会保留；数组下标超出长度时用 nil
// 补齐（ROS 定长数组若被补长，发布端可能拒绝，这属于模板配置问题）。
func (a Address) Set(root map[string]any, val any) bool {
	if root == nil || len(a.Segments) == 0 {
		return false
	}
	next, ok := setPath(root, a.Segments, val)
	if !ok {
		return false
	}
	_, ok = next.(map[string]any)
	return ok
}

func setPath(node any, segs []Segment, val any) (any, bool) {
	if len(segs) == 0 {
		return val, true
	}
	seg := segs[0]
	obj, ok := node.(map[string]any)
	if !ok {
		return nil, false
	}

	if seg.Index < 0 {
		if len(segs) == 1 {
			obj[seg.Name] = val
			return obj, true
		}
		child := obj[seg.Name]
		if child == nil {
			child = map[string]any{}
		}
		next, ok := setPath(child, segs[1:], val)
		if !ok {
			return nil, false
		}
		obj[seg.Name] = next
		return obj, true
	}

	arr, _ := obj[seg.Name].([]any)
	for len(arr) <= seg.Index {
		arr = append(arr, nil)
	}
	if len(segs) == 1 {
		arr[seg.Index] = val
		obj[seg.Name] = arr
		return obj, true
	}
	child := arr[seg.Index]
	if child == nil {
		child = map[string]any{}
	}
	next, ok := setPath(child, segs[1:], val)
	if !ok {
		return nil, false
	}
	arr[seg.Index] = next
	obj[seg.Name] = arr
	return obj, true
}
