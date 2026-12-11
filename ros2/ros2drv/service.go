// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package ros2

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// serviceAddrPrefix 控制服务命令点的地址前缀。
//
// 服务与 topic 是两个 ROS 命名空间，但点位地址只有一个字符串空间；
// ROS 名称不允许 ':'，因此 service: 前缀不会与 topic#field 地址冲突。
const serviceAddrPrefix = "service:"

// serviceAddress 服务命令点地址：service:/服务名[#参数路径]。
//
//   - service:/emergency_stop 无参数命令点：写入一次就调用一次服务，写入值
//     被忽略。std_srvs/Trigger 这类空请求的服务用这个形态；
//   - service:/set_mode#mode 参数命令点：点位值按 data_type 解析后合并进
//     配置的 args 模板，再整帧调用服务。
type serviceAddress struct {
	Service  string
	Segments []Segment
	HasPath  bool
}

// Set 把值写入服务参数树。无参数命令点返回 false（调用方不会走到这里）。
func (a serviceAddress) Set(root map[string]any, val any) bool {
	if !a.HasPath {
		return false
	}
	return Address{Segments: a.Segments}.Set(root, val)
}

func isServiceAddress(raw string) bool {
	s := strings.TrimSpace(raw)
	return len(s) >= len(serviceAddrPrefix) &&
		strings.EqualFold(s[:len(serviceAddrPrefix)], serviceAddrPrefix)
}

func parseServiceAddress(raw string) (serviceAddress, error) {
	s := strings.TrimSpace(raw)
	if !isServiceAddress(s) {
		return serviceAddress{}, fmt.Errorf("服务地址 %q 必须以 %q 开头", raw, serviceAddrPrefix)
	}
	rest := strings.TrimSpace(s[len(serviceAddrPrefix):])

	var path string
	if hash := strings.IndexByte(rest, '#'); hash >= 0 {
		path = strings.TrimSpace(rest[hash+1:])
		rest = strings.TrimSpace(rest[:hash])
		if path == "" {
			return serviceAddress{}, fmt.Errorf("服务地址 %q 的 # 后缺少参数路径", raw)
		}
	}
	if rest == "" {
		return serviceAddress{}, fmt.Errorf("服务地址 %q 缺少服务名", raw)
	}
	if !strings.HasPrefix(rest, "/") {
		return serviceAddress{}, fmt.Errorf("服务地址 %q 的服务名必须以 / 开头", raw)
	}
	if strings.ContainsAny(rest, " \t\r\n#|") {
		return serviceAddress{}, fmt.Errorf("服务地址 %q 的服务名含空白、# 或 |", raw)
	}

	addr := serviceAddress{Service: rest}
	if path != "" {
		segs, err := parsePath(path)
		if err != nil {
			return serviceAddress{}, fmt.Errorf("服务地址 %q: %w", raw, err)
		}
		addr.Segments = segs
		addr.HasPath = true
	}
	return addr, nil
}

// writeService 执行一组指向同一服务的写请求。
//
// 同一次 Write 里指向同一服务的多个点位只调用一次服务：参数先合并进模板，
// 再整帧调用，与 topic 控制帧的“批量写合并一次发布”语义保持一致。
// 返回 error 仅表示链路级失败（超时、断链），调用方必须把整批视为状态未知；
// 服务明确拒绝（result=false 或应答 success=false）进 WriteResult。
func writeService(s *session, svc ServiceConfig, reqs []driver.WriteRequest, group []serviceWrite, results []driver.WriteResult) error {
	args := map[string]any{}
	if svc.Args != nil {
		if cloned, ok := cloneJSON(svc.Args).(map[string]any); ok {
			args = cloned
		}
	}

	applied := make([]bool, len(group))
	trigger := false
	for k := range group {
		g := &group[k]
		req := &reqs[g.index]
		if !g.addr.HasPath {
			// 无参数命令点：地址本身表示“调用一次”，写入值被忽略。
			applied[k] = true
			trigger = true
			continue
		}
		val, ok := coerceValue(req.Value, req.DataType)
		if !ok {
			results[g.index].Code = driver.WriteCodeBadValue
			results[g.index].Message = "值无法按点位类型解析"
			continue
		}
		if !g.addr.Set(args, val) {
			results[g.index].Code = driver.WriteCodeBadAddress
			results[g.index].Message = "字段路径无法写入服务参数"
			continue
		}
		results[g.index].Value = req.Value
		applied[k] = true
		trigger = true
	}
	if !trigger {
		return nil
	}

	timeout := serviceTimeout
	if svc.TimeoutMS > 0 {
		timeout = time.Duration(svc.TimeoutMS) * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	values, err := s.cli.callService(ctx, svc.Service, args)
	if err != nil {
		if errors.Is(err, errServiceRejected) {
			for k := range group {
				if applied[k] {
					results[group[k].index].Code = driver.WriteCodeRejected
					results[group[k].index].Message = err.Error()
				}
			}
			return nil
		}
		return fmt.Errorf("ros2: 调用控制服务 %s 失败: %w", svc.Service, err)
	}

	if msg, rejected := serviceRejection(values); rejected {
		for k := range group {
			if applied[k] {
				results[group[k].index].Code = driver.WriteCodeRejected
				results[group[k].index].Message = msg
			}
		}
		return nil
	}
	for k := range group {
		if applied[k] {
			results[group[k].index].Code = driver.WriteCodeOK
		}
	}
	return nil
}

// serviceRejection 读取服务应答里常见的 success/message 字段。
//
// std_srvs 的 Trigger/SetBool 等都在应答里给出 success；返回 false 说明服务
// 明确拒绝了这次命令（如急停未就绪）。没有 success 字段的自定义服务无法从
// 应答判断业务结果，按调用成功处理 —— 与 Writer 契约中“设备已接受该请求”
// 的含义一致。
func serviceRejection(values any) (string, bool) {
	obj, ok := values.(map[string]any)
	if !ok {
		return "", false
	}
	success, ok := obj["success"].(bool)
	if !ok || success {
		return "", false
	}
	msg, _ := obj["message"].(string)
	if msg == "" {
		msg = "服务返回 success=false"
	}
	return msg, true
}
