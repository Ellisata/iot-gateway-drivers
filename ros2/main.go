// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

// Command iot-driver-ros2 是 ROS 2 具身智能机器人的进程外采集插件。
//
// 架构：机器人侧运行 rosbridge_suite（WebSocket 默认 9090 端口），本插件
// 通过 ws:// 订阅指定的 ROS 2 topic，把消息字段映射成网关点位。
//
// **采集**：Connect 建立一条 WebSocket 并订阅配置里的 topic，收包协程只把
// 最近一帧写进内存快照；网关的 Read 从快照取值。这与 IEC104 的形态一致：
// 逐点缺失用质量码表达，只有链路级失败才返回 error 触发重连。
//
// **控制**（可选）：实现 driver.Writer。ROS 2 消息是完整帧，单点写入会合并
// 进 controlTemplate 描述的完整消息后整帧 publish；controlWatchdogMs > 0 时
// 空闲超时会发布一次 controlSafeFrame。另可用 controlServices 把急停、
// 模式切换、任务触发这类一次性命令映射为 ROS 2 Service 调用（请求-应答，
// 可拿到服务明确的成功/拒绝结果）。
//
// **事件推送**：实现 driver.Streamer。收包协程把报文同时扇给 Read 快照与事件
// 流，首次给全量快照，之后按 topic 推送增量；topic 超过 staleMs 时补发一次
// BadComms 质量事件。网关在流健康时跳过周期轮询，流断开后回落到 Read。
//
// **长任务**（可选）：配置 actions 后实现 driver.Actioner。网关任务引擎可以
// 直接提交 goal、按 goalId 查询状态/反馈/结果、按 goalId 取消；action:/名称#
// 点位仍保留，适合人工试跑与把状态采集进时序库，两条路径共用 goal 注册表。
//
// 不使用 CGO：官方驱动构建脚本固定 CGO_ENABLED=0，原生 DDS 绑定（rclgo /
// zenoh-c）会破坏交叉编译。rosbridge 的 WebSocket + JSON 因此是 v1 的传输层。
//
// 构建：
//
//	cd iot-gateway-drivers && go build -o plugins/iot-driver-ros2 ./ros2
package main

import (
	"encoding/json"

	ros2drv "github.com/Ellisata/iot-gateway-drivers/ros2/ros2drv"
	"github.com/Ellisata/iot-gateway-sdk/driver"
	"github.com/Ellisata/iot-gateway-sdk/driversdk"
)

// formROS2 ROS 2 的协议配置表单。
//
// 字段与 ros2drv.ConfigFieldNames() 逐项对应（main_test.go 做集合比对）。
// topics 用 textarea 的逐行写法，比在 form-create 里做动态对象列表稳，
// 也让人可以直接从 ros2 topic list 的结果里复制粘贴。
const formROS2 = `{
  "rule": [
    {"type":"input","field":"url","title":"{{$t.url_title}}","$required":true,"value":"ws://127.0.0.1:9090",
     "info":"{{$t.url_info}}"},
    {"type":"input","field":"topics","title":"{{$t.topics_title}}","$required":true,
     "props":{"type":"textarea","rows":8},
     "value":"/joint_states|sensor_msgs/msg/JointState|reliable\n/odom|nav_msgs/msg/Odometry|best_effort",
     "info":"{{$t.topics_info}}"},
    {"type":"inputNumber","field":"staleMs","title":"{{$t.staleMs_title}}","$required":false,"value":5000,
     "info":"{{$t.staleMs_info}}"},
    {"type":"input","field":"controlTopic","title":"{{$t.controlTopic_title}}","$required":false,
     "info":"{{$t.controlTopic_info}}"},
    {"type":"input","field":"controlType","title":"{{$t.controlType_title}}","$required":false,
     "info":"{{$t.controlType_info}}"},
    {"type":"select","field":"controlQoS","title":"{{$t.controlQoS_title}}","$required":false,"value":"best_effort",
     "info":"{{$t.controlQoS_info}}",
     "options":[{"label":"{{$t.controlQoS_option_0}}","value":"best_effort"},{"label":"{{$t.controlQoS_option_1}}","value":"reliable"},{"label":"{{$t.controlQoS_option_2}}","value":"transient_local"}]},
    {"type":"inputNumber","field":"controlWatchdogMs","title":"{{$t.controlWatchdogMs_title}}","$required":false,"value":0,
     "info":"{{$t.controlWatchdogMs_info}}"},
    {"type":"input","field":"controlTemplate","title":"{{$t.controlTemplate_title}}","$required":false,
     "props":{"type":"textarea","rows":5},
     "info":"{{$t.controlTemplate_info}}"},
    {"type":"input","field":"controlSafeFrame","title":"{{$t.controlSafeFrame_title}}","$required":false,
     "props":{"type":"textarea","rows":5},
     "info":"{{$t.controlSafeFrame_info}}"},
    {"type":"input","field":"controlServices","title":"{{$t.controlServices_title}}","$required":false,
     "props":{"type":"textarea","rows":5},
     "value":"",
     "info":"{{$t.controlServices_info}}"},
    {"type":"input","field":"actions","title":"{{$t.actions_title}}","$required":false,
     "props":{"type":"textarea","rows":8},
     "value":"",
     "info":"{{$t.actions_info}}"}
  ],
  "options": {
    "form":{"inline":false,"hideRequiredAsterisk":false,"labelPosition":"right","size":"default","labelWidth":"150px"},
    "resetBtn":{"show":false,"innerText":"重置"},
    "submitBtn":{"show":false,"innerText":"提交"},
    "language":{
      "zh-cn":{
        "url_title":"rosbridge 地址",
        "url_info":"机器人侧 rosbridge WebSocket 地址，默认 9090 端口。网关与机器人之间走 TCP，不需要 DDS 组播可达",
        "topics_title":"订阅 topic 列表",
        "topics_info":"每行一个 topic，格式为 topic|type|qos|depth|throttleMs|stampField|maxBytes|staleMs，后七项可省略。type 可写 sensor_msgs/msg/JointState，也可简写为 sensor_msgs/JointState。qos 默认 best_effort，它对 reliable 发布端同样兼容。stampField 默认 header.stamp，把消息头里的源端时间写进采集记录；取不到时按报文到达时刻记录，设为 none 可关闭。maxBytes 是该 topic 单条报文的字节上限，超过时整帧丢弃以免超大消息拖慢采集，0 表示不限。staleMs 为该 topic 单独覆盖报文新鲜度窗口：0 表示该 topic 不判断过期（适合低频与 latched/一次性 topic），留空继承上方全局窗口。以 # 开头的行是注释",
        "staleMs_title":"报文新鲜度窗口(ms)",
        "staleMs_info":"某个 topic 超过这个时长没有新报文时，该 topic 下的点位报数据过期质量（quality=4，报文恢复后自动回正常）；持续静默期间会按窗口重复上报，供点位质量报警去抖。0 表示只判断是否曾经收到过。可在 topic 行第 8 段按 topic 覆盖",
        "controlTopic_title":"控制 topic",
        "controlTopic_info":"控制下发 topic，例如 /cmd_vel。留空表示该设备只读。ROS 2 消息是完整帧，单点写入会合并进控制模板后整帧发布",
        "controlType_title":"控制消息类型",
        "controlType_info":"控制 topic 的消息类型，例如 geometry_msgs/msg/Twist",
        "controlQoS_title":"控制 QoS",
        "controlQoS_info":"控制 topic 的发布 QoS。多数机器人接受 best_effort，需要可靠传输时改 reliable",
        "controlQoS_option_0":"best_effort",
        "controlQoS_option_1":"reliable",
        "controlQoS_option_2":"transient_local",
        "controlWatchdogMs_title":"控制看门狗(ms)",
        "controlWatchdogMs_info":"超过这个时长没有新的写请求时发布一次安全帧。0 表示关闭。建议对速度类控制开启",
        "controlTemplate_title":"控制帧模板",
        "controlTemplate_info":"控制消息的初始完整 JSON 对象。单点写入会合并进这个帧，因此模板里应包含消息的全部必填字段，例如 Twist 的 linear 与 angular",
        "controlSafeFrame_title":"安全帧",
        "controlSafeFrame_info":"看门狗触发时发布的完整 JSON 对象，通常是零速度或保持位姿。留空时回退到控制帧模板",
        "controlServices_title":"控制服务",
        "controlServices_info":"可选。每行一个服务，格式为 service|type|timeoutMs|args，后三项可省略。适合急停、模式切换、任务触发这类一次性命令：调用是请求-应答式，能拿到服务明确的成功或拒绝。args 是服务请求的 JSON 对象模板，单点写入会按点位类型合并进去后整帧调用；type 可省略，写成 std_srvs/srv/Trigger 便于对照 ros2 service list -t；timeoutMs 留空用默认 3 秒。点位地址写 service:/服务名（无参数，写入值被忽略）或 service:/服务名#参数路径（逐字段传参）。应答含 success=false 时上报拒绝；调用超时按链路未知返回",
        "actions_title":"Action 任务",
        "actions_info":"可选。JSON 数组，每项一个 ROS 2 Action Server，例如 [{\"name\":\"/pick_place\",\"type\":\"my_robot/action/PickPlace\",\"goalTemplate\":{\"target\":{\"x\":0}},\"resultTimeoutMs\":60000,\"feedbackThrottleMs\":0,\"singleFlight\":true}]。name 只写 Action Server 名并带前导 /，不要带 /_action；goalTemplate 是完整 goal 消息（不含 goal_id），写 action:/pick_place#字段 的点位值会合并进去；resultTimeoutMs 为 goal 被接受至终态的时限，0 不判超时；singleFlight 默认 true。只读状态点：action:/pick_place#_state（ACCEPTED/EXECUTING/SUCCEEDED/CANCELED/ABORTED/TIMEOUT）、#_goal_id、#_progress、#_result、#_elapsed_ms、#_error；写 action:/pick_place#_cancel 取消当前 goal。写入返回成功只代表 goal 被接受，是否完成要看 _state"
      },
      "en":{
        "url_title":"rosbridge URL",
        "url_info":"WebSocket URL of rosbridge on the robot, port 9090 by default. Traffic is TCP, so DDS multicast reachability is not required",
        "topics_title":"Subscribed topics",
        "topics_info":"One topic per line as topic|type|qos|depth|throttleMs|stampField|maxBytes|staleMs, where the last seven fields are optional. type can be written as sensor_msgs/msg/JointState or shortened to sensor_msgs/JointState. qos defaults to best_effort, which also works with reliable publishers. stampField defaults to header.stamp and stores the source timestamp from the message header in the collected record. When absent, the message arrival time is used. Set it to none to disable. maxBytes is the per-topic byte cap for a single message. Larger frames are dropped before decoding so an oversized topic cannot slow collection. 0 means unlimited. staleMs overrides the staleness window for that topic: 0 disables the expiry check for it (suitable for low-rate and latched/one-shot topics), and leaving it empty inherits the global window above. Lines starting with # are comments",
        "staleMs_title":"Staleness window (ms)",
        "staleMs_info":"When a topic receives no new message for this long, its points report a stale-data quality (quality=4, automatically back to good once messages resume). While it stays silent the stale result is repeated at the window cadence so point-quality debouncing can accumulate. 0 means only check whether a message was ever received. Can be overridden per topic with the 8th field of a topic line",
        "controlTopic_title":"Control topic",
        "controlTopic_info":"Topic used for control writes, for example /cmd_vel. Leave empty for a read-only device. ROS 2 messages are complete frames, so a single point write is merged into the control template and published as a whole frame",
        "controlType_title":"Control message type",
        "controlType_info":"Message type of the control topic, for example geometry_msgs/msg/Twist",
        "controlQoS_title":"Control QoS",
        "controlQoS_info":"Publish QoS for the control topic. Most robots accept best_effort. Use reliable when the robot requires it",
        "controlQoS_option_0":"best_effort",
        "controlQoS_option_1":"reliable",
        "controlQoS_option_2":"transient_local",
        "controlWatchdogMs_title":"Control watchdog (ms)",
        "controlWatchdogMs_info":"Publish the safe frame once when no write request arrives for this long. 0 disables it. Recommended for velocity commands",
        "controlTemplate_title":"Control frame template",
        "controlTemplate_info":"Initial complete JSON object of the control message. Single point writes are merged into this frame, so the template should contain every required field, such as linear and angular for Twist",
        "controlSafeFrame_title":"Safe frame",
        "controlSafeFrame_info":"Complete JSON object published when the watchdog fires, usually zero velocity or a hold pose. Falls back to the control template when empty",
        "controlServices_title":"Control services",
        "controlServices_info":"Optional. One service per line as service|type|timeoutMs|args, where the last three fields are optional. Suited to one-shot commands such as emergency stop, mode switching or task triggers: calls are request/response, so the service can explicitly accept or reject them. args is the service request as a JSON object template, and single point writes are merged into it by point type and the whole request is sent once. type can be omitted, and writing std_srvs/srv/Trigger makes it easy to cross-check ros2 service list -t. timeoutMs defaults to 3 seconds when empty. Use a point address of service:/service_name (no arguments, the written value is ignored) or service:/service_name#arg.path (per-field arguments). A response with success=false is reported as rejected, while a call timeout is reported as an unknown link state",
        "actions_title":"Action tasks",
        "actions_info":"Optional. A JSON array with one ROS 2 Action Server per item, for example [{\"name\":\"/pick_place\",\"type\":\"my_robot/action/PickPlace\",\"goalTemplate\":{\"target\":{\"x\":0}},\"resultTimeoutMs\":60000,\"feedbackThrottleMs\":0,\"singleFlight\":true}]. name is the Action Server name with a leading / and must not include /_action. goalTemplate is the complete goal message without goal_id. Point writes to action:/pick_place#field are merged into it. resultTimeoutMs is the limit from goal acceptance to a terminal state, 0 disables it. singleFlight defaults to true. Read-only state points: action:/pick_place#_state (ACCEPTED/EXECUTING/SUCCEEDED/CANCELED/ABORTED/TIMEOUT), #_goal_id, #_progress, #_result, #_elapsed_ms and #_error. Write action:/pick_place#_cancel to cancel the current goal. A successful write only means the goal was accepted. Check _state for completion"
      }
    }
  }
}`

// meta 插件的协议清单。只声明一个协议，但两项扫描能力都声明：
//   - 设备扫描：逐主机探测 rosbridge 端点（WS 建连 + rosapi/topics 应答判据），
//     只能发现启用了 rosbridge 的机器人，纯 DDS 节点发现不了；
//   - 点位扫描：临时订阅 topic 采样一条报文，把 JSON 字段展开成 topic#field.path。
//
// 两项都是可选字段（nil = 不支持），因此不递增 APIVersion。
func meta() driversdk.Meta {
	return driversdk.Meta{
		APIVersion: driversdk.APIVersion,
		Protocols: []driversdk.Protocol{
			{
				Name:            ros2drv.ProtocolName,
				SerialExclusive: false,
				// 控制下发是可选能力：配置了 controlTopic 才真正发布，
				// 未配置时 Write 逐点返回 WriteCodeUnsupported。
				Writable: true,
				// 订阅收包协程把报文同时扇给 Read 快照与事件流；网关在流健康时
				// 跳过周期轮询，流断开后自动回落到 Read。
				Streaming: true,
				// 长任务：配置 actions 后驱动实现 driver.Actioner，网关任务引擎
				// 可以直接提交 goal、按 goal id 查询状态与取消，不再依赖
				// action:/名称#_state 点位轮询。点位形态继续保留，供人工试跑
				// 与把状态采集进时序库。
				Actions:        true,
				Description:    "ROS 2 具身智能机器人（rosbridge 订阅采集）",
				FormJSON:       json.RawMessage(formROS2),
				Discovery:      ros2drv.Discovery(),
				PointDiscovery: ros2drv.PointDiscovery(),
			},
		},
		Scope:       ros2drv.PluginScope,
		Description: "ROS 2 over rosbridge",
		Version:     version,
		Types:       ros2drv.Types(),
		TypeMap:     ros2drv.CommonTypeMap(),
	}
}

func factories() driversdk.Factories {
	return driversdk.Factories{
		ros2drv.ProtocolName: ros2drv.New,
	}
}

// probers 协议名 → 扫描探测实现。键必须与 meta() 里声明了 Discovery 的协议
// 逐一对应，否则 Serve 会在启动时报错（main_test.go 也钉住了这条不变式）。
func probers() driversdk.Probers {
	return driversdk.Probers{
		ros2drv.ProtocolName: func(req driversdk.ProbeRequest) ([]driver.DiscoveredDevice, error) {
			return ros2drv.Probe(req.Target, req.Options, req.Budget)
		},
	}
}

// finders 协议名 → 点位扫描实现。键必须与 meta() 里声明了 PointDiscovery 的协议
// 逐一对应，否则 Serve 会在启动时失败（main_test.go 也钉住了这条不变式）。
//
// req.Session 只用来**读一次设备配置**（URL / topics），网络往返全部走扫描自己
// 的临时连接 —— rosbridge 允许同一时刻多条 WebSocket，正在采集的会话不会被扫描
// 卡住。这与 OPC UA/Modbus 把整段扫描放进 Session 内的形态不同。
func finders() driversdk.PointFinders {
	return driversdk.PointFinders{
		ros2drv.ProtocolName: func(req driversdk.FindPointsRequest) (*driver.PointScanResult, error) {
			return ros2drv.ScanPoints(req.Session, req.Options, req.Deadline)
		},
	}
}

// version 由构建时的 -ldflags "-X main.version=<tag>" 注入。
var version = "dev"

func main() {
	driversdk.Main(factories(), meta(), driversdk.Capabilities{
		Probers:      probers(),
		PointFinders: finders(),
	})
}
