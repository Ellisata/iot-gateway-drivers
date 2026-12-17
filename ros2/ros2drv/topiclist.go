// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// ==================== 表单辅助：从设备读取 topic 列表 ====================
//
// 本文件实现 ROS 2 的 TopicList 能力：给定设备配置表单里当前的 protocolJson，
// 连上 rosbridge 调 /rosapi/topics，把机器人当前 ROS 图里的全部 topic（名+类型）
// 返回给前端，「从设备读取 topic 列表」按钮据此覆盖表单里的订阅列表。
//
// **不走 ParseConfig。** 表单配置可能还没填完（topics 为空、写坏、甚至只有 url），
// 而本能力只需要连接地址。因此只解析 protocolJson 的 url 字段；其余字段一概不读、
// 不校验。这与 Ping/Connect 的"配置必须完整合法"是刻意不同的契约。
//
// **失败必须报错，不像 Probe 那样静默成"没扫到"。** probe 是网段扫描，遇到非
// rosbridge 目标属于正常结果；这里的用户明确点了按钮，连不上/rosapi 缺失/超时都
// 应原样告诉用户，并保持表单不变。

const (
	// defaultTopicListBudget 未指定截止时刻时的兜底预算，与 TopicList().MaxBudgetMs 一致。
	defaultTopicListBudget = 8 * time.Second
)

// TopicList 返回 ROS2.Bridge 的条目列表能力声明，供 main.go 填进 Meta.Protocols。
func TopicList() *driver.TopicListSpec {
	return &driver.TopicListSpec{
		Title: "从设备读取 topic 列表",
		Description: "连接 rosbridge 地址并调用 /rosapi/topics，列出机器人当前 ROS 图里的**全部** topic" +
			"（名+类型，逐行写成 topic|type）。列表包含图像/点云/雷达等高频大消息 topic，" +
			"请按需删减后再保存；点确定后会用该列表覆盖当前「订阅 topic 列表」文本框。" +
			"只读取上方 rosbridge 地址，不要求 topic 列表已填写；操作不影响已保存的设备配置。",
		TitleI18n: map[string]string{
			"en": "Read topic list from device",
		},
		DescriptionI18n: map[string]string{
			"en": "Connects to the rosbridge URL and calls /rosapi/topics to list **all** topics currently in the ROS graph " +
				"(name and type as topic|type lines). The list includes high-rate topics such as images, point clouds and scans; " +
				"trim it as needed before saving. Confirming overwrites the Subscribed topics text box with this list. " +
				"Only the rosbridge URL above is read, the topic list does not need to be filled in, and saved device configs are not changed.",
		},
		MaxBudgetMs: 8000,
	}
}

// ListTopics 读取 protocolJSON 指向的 rosbridge 上当前存在的 topic 列表。
//
// 只解析 protocolJson 的 url 字段并校验 ws/wss；不要求整份配置通过 ParseConfig。
// deadline 是绝对截止时刻（零值按 defaultTopicListBudget 兜底）；建连与 rosapi
// 调用的超时都从剩余预算里夹出来，保证在预算内返回。
func ListTopics(protocolJSON string, deadline time.Time) (*driver.TopicListResult, error) {
	started := time.Now()

	wsURL, err := urlFromProtocolJSON(protocolJSON)
	if err != nil {
		return nil, err
	}
	if deadline.IsZero() {
		deadline = time.Now().Add(defaultTopicListBudget)
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil, fmt.Errorf("ros2: 读取 topic 列表超时: %w", context.DeadlineExceeded)
	}

	dial := connectTimeout
	if remaining < dial {
		dial = remaining
	}
	cli, err := dialClient(wsURL, dial)
	if err != nil {
		return nil, fmt.Errorf("ros2: 连接 rosbridge 失败: %w", err)
	}
	defer cli.close()

	remaining = time.Until(deadline)
	if remaining <= 0 {
		return nil, fmt.Errorf("ros2: 读取 topic 列表超时: %w", context.DeadlineExceeded)
	}
	ctx, cancel := context.WithTimeout(context.Background(), remaining)
	defer cancel()

	values, err := cli.callService(ctx, "/rosapi/topics", map[string]any{})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("ros2: 读取 topic 列表超时: %w", err)
		}
		return nil, fmt.Errorf("ros2: rosbridge 可达但 rosapi 调用失败（请确认 rosbridge_suite 完整启动）: %w", err)
	}

	topics, types := topicsAndTypes(values)
	return &driver.TopicListResult{
		Topics:    topicInfos(topics, types),
		ElapsedMs: int(time.Since(started).Milliseconds()),
	}, nil
}

// urlFromProtocolJSON 只从 protocolJson 里取 url 并归一化。
//
// 用最小 struct 反序列化而不是 configRaw/ParseConfig：表单里的 topics 可能为空、
// 写坏或类型不对，那些字段与本能力无关，不应导致读取失败。顶层不是 JSON 对象
// 或 url 缺失/非法时才报错。
func urlFromProtocolJSON(protocolJSON string) (string, error) {
	if strings.TrimSpace(protocolJSON) == "" {
		return "", fmt.Errorf("ros2 config: url 不能为空")
	}
	var raw struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(protocolJSON), &raw); err != nil {
		return "", fmt.Errorf("ros2 config: invalid JSON: %w", err)
	}
	return normalizeURL(raw.URL)
}
