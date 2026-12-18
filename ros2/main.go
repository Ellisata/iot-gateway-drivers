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

// formROS2 is the ROS 2 protocol config form.
//
// Fields map 1:1 to ros2drv.ConfigFieldNames() (main_test.go compares the sets).
// Editing is split into "preset helper fields + text config fields", linked by
// frontend syncTarget:
//   - topicsPreset / controlServicesPreset are multi-select presets whose values
//     are full config lines (append/remove by line; deselecting deletes the line);
//   - controlTemplatePreset / controlSafeFramePreset are single-value presets
//     (syncMode=replace) whose values are full JSON text replacing the target box.
//
// The text box is always the only config field (final submit and manual edits rely
// on it); preset fields carry syncTarget, are not driver config, and are excluded
// from submission (frontend collectProtocolConfig drops them).
// controlTopic / controlType are plain selects (custom values allowed), so they
// need no extra fields.
const formROS2 = `{
  "rule": [
    {"type":"input","field":"url","title":"{{$t.url_title}}","$required":true,"value":"ws://127.0.0.1:9090",
     "info":"{{$t.url_info}}"},
    {"type":"select","field":"topicsPreset","title":"{{$t.topics_preset_title}}","syncTarget":"topics",
     "props":{"multiple":true,"filterable":true,"placeholder":"{{$t.topics_preset_placeholder}}"},
     "options":[
       {"label":"{{$t.topics_option_0}}","value":"/joint_states|sensor_msgs/msg/JointState|reliable"},
       {"label":"{{$t.topics_option_1}}","value":"/odom|nav_msgs/msg/Odometry|best_effort"},
       {"label":"{{$t.topics_option_2}}","value":"/imu|sensor_msgs/msg/Imu|best_effort"},
       {"label":"{{$t.topics_option_3}}","value":"/battery_state|sensor_msgs/msg/BatteryState|best_effort"},
       {"label":"{{$t.topics_option_4}}","value":"/scan|sensor_msgs/msg/LaserScan|best_effort"},
       {"label":"{{$t.topics_option_5}}","value":"/tf|tf2_msgs/msg/TFMessage|best_effort"},
       {"label":"{{$t.topics_option_6}}","value":"/tf_static|tf2_msgs/msg/TFMessage|transient_local"},
       {"label":"{{$t.topics_option_7}}","value":"/robot_description|std_msgs/msg/String|transient_local"},
       {"label":"{{$t.topics_option_8}}","value":"/diagnostics|diagnostic_msgs/msg/DiagnosticArray|best_effort"},
       {"label":"{{$t.topics_option_9}}","value":"/rosout|rcl_interfaces/msg/Log|best_effort"},
       {"label":"{{$t.topics_option_10}}","value":"/map|nav_msgs/msg/OccupancyGrid|transient_local"},
       {"label":"{{$t.topics_option_11}}","value":"/amcl_pose|geometry_msgs/msg/PoseWithCovarianceStamped|best_effort"},
       {"label":"{{$t.topics_option_12}}","value":"/plan|nav_msgs/msg/Path|best_effort"},
       {"label":"{{$t.topics_option_13}}","value":"/camera/image_raw|sensor_msgs/msg/Image|best_effort||100"}
     ],
     "info":"{{$t.topics_preset_info}}"},
    {"type":"input","field":"topics","title":"{{$t.topics_title}}","$required":true,
     "props":{"type":"textarea","rows":8},
     "value":"/joint_states|sensor_msgs/msg/JointState|reliable\n/odom|nav_msgs/msg/Odometry|best_effort",
     "info":"{{$t.topics_info}}"},
    {"type":"select","field":"staleMsPreset","title":"{{$t.staleMs_preset_title}}","syncTarget":"staleMs","syncMode":"replace",
     "props":{"placeholder":"{{$t.staleMs_preset_placeholder}}"},
     "options":[
       {"label":"{{$t.staleMs_option_0}}","value":0},
       {"label":"{{$t.staleMs_option_1}}","value":1000},
       {"label":"{{$t.staleMs_option_2}}","value":5000},
       {"label":"{{$t.staleMs_option_3}}","value":10000},
       {"label":"{{$t.staleMs_option_4}}","value":30000},
       {"label":"{{$t.staleMs_option_5}}","value":60000}
     ],
     "info":"{{$t.staleMs_preset_info}}"},
    {"type":"inputNumber","field":"staleMs","title":"{{$t.staleMs_title}}","$required":false,"value":5000,
     "info":"{{$t.staleMs_info}}"},
    {"type":"select","field":"controlScenarioPreset","title":"{{$t.controlScenario_preset_title}}","syncMode":"multi",
     "syncTargets":["controlTopic","controlType","controlQoS","controlTemplate","controlSafeFrame"],
     "props":{"filterable":true,"placeholder":"{{$t.controlScenario_preset_placeholder}}"},
     "options":[
       {"label":"{{$t.controlScenario_option_0}}","value":"{\"controlTopic\":\"/cmd_vel\",\"controlType\":\"geometry_msgs/msg/Twist\",\"controlQoS\":\"best_effort\",\"controlTemplate\":{\"linear\":{\"x\":0,\"y\":0,\"z\":0},\"angular\":{\"x\":0,\"y\":0,\"z\":0}},\"controlSafeFrame\":{\"linear\":{\"x\":0,\"y\":0,\"z\":0},\"angular\":{\"x\":0,\"y\":0,\"z\":0}}}"},
       {"label":"{{$t.controlScenario_option_1}}","value":"{\"controlTopic\":\"/cmd_vel\",\"controlType\":\"geometry_msgs/msg/TwistStamped\",\"controlQoS\":\"best_effort\",\"controlTemplate\":{\"header\":{\"stamp\":{\"sec\":0,\"nanosec\":0},\"frame_id\":\"\"},\"twist\":{\"linear\":{\"x\":0,\"y\":0,\"z\":0},\"angular\":{\"x\":0,\"y\":0,\"z\":0}}},\"controlSafeFrame\":{\"header\":{\"stamp\":{\"sec\":0,\"nanosec\":0},\"frame_id\":\"\"},\"twist\":{\"linear\":{\"x\":0,\"y\":0,\"z\":0},\"angular\":{\"x\":0,\"y\":0,\"z\":0}}}}"},
       {"label":"{{$t.controlScenario_option_2}}","value":"{\"controlTopic\":\"/joint_command\",\"controlType\":\"sensor_msgs/msg/JointState\",\"controlQoS\":\"best_effort\",\"controlTemplate\":{\"name\":[],\"position\":[],\"velocity\":[],\"effort\":[]},\"controlSafeFrame\":{\"name\":[],\"position\":[],\"velocity\":[],\"effort\":[]}}"},
       {"label":"{{$t.controlScenario_option_3}}","value":"{\"controlTopic\":\"/joint_trajectory\",\"controlType\":\"trajectory_msgs/msg/JointTrajectory\",\"controlQoS\":\"best_effort\",\"controlTemplate\":{\"joint_names\":[],\"points\":[{\"positions\":[],\"velocities\":[],\"time_from_start\":{\"sec\":0,\"nanosec\":0}}]},\"controlSafeFrame\":{\"joint_names\":[],\"points\":[{\"positions\":[],\"velocities\":[],\"time_from_start\":{\"sec\":0,\"nanosec\":0}}]}}"},
       {"label":"{{$t.controlScenario_option_4}}","value":"{\"controlTopic\":\"/gripper_command\",\"controlType\":\"control_msgs/msg/GripperCommand\",\"controlQoS\":\"best_effort\",\"controlTemplate\":{\"position\":0.0,\"max_effort\":0.0},\"controlSafeFrame\":{\"position\":0.0,\"max_effort\":0.0}}"}
     ],
     "info":"{{$t.controlScenario_preset_info}}"},
    {"type":"select","field":"controlTopic","title":"{{$t.controlTopic_title}}","$required":false,
     "props":{"filterable":true,"allowCreate":true,"clearable":true,"placeholder":"{{$t.controlTopic_placeholder}}"},
     "options":[
       {"label":"{{$t.controlTopic_option_0}}","value":"/cmd_vel"},
       {"label":"{{$t.controlTopic_option_1}}","value":"/cmd_vel_nav"},
       {"label":"{{$t.controlTopic_option_2}}","value":"/cmd_vel_smoothed"},
       {"label":"{{$t.controlTopic_option_3}}","value":"/joint_command"},
       {"label":"{{$t.controlTopic_option_4}}","value":"/joint_trajectory"},
       {"label":"{{$t.controlTopic_option_5}}","value":"/gripper_command"}
     ],
     "info":"{{$t.controlTopic_info}}"},
    {"type":"select","field":"controlType","title":"{{$t.controlType_title}}","$required":false,
     "props":{"filterable":true,"allowCreate":true,"clearable":true,"placeholder":"{{$t.controlType_placeholder}}"},
     "options":[
       {"label":"{{$t.controlType_option_0}}","value":"geometry_msgs/msg/Twist"},
       {"label":"{{$t.controlType_option_1}}","value":"geometry_msgs/msg/TwistStamped"},
       {"label":"{{$t.controlType_option_2}}","value":"geometry_msgs/msg/PoseStamped"},
       {"label":"{{$t.controlType_option_3}}","value":"std_msgs/msg/String"},
       {"label":"{{$t.controlType_option_4}}","value":"std_msgs/msg/Bool"},
       {"label":"{{$t.controlType_option_5}}","value":"std_msgs/msg/Float64"},
       {"label":"{{$t.controlType_option_6}}","value":"std_msgs/msg/Float64MultiArray"},
       {"label":"{{$t.controlType_option_7}}","value":"sensor_msgs/msg/JointState"},
       {"label":"{{$t.controlType_option_8}}","value":"trajectory_msgs/msg/JointTrajectory"},
       {"label":"{{$t.controlType_option_9}}","value":"control_msgs/msg/GripperCommand"}
     ],
     "info":"{{$t.controlType_info}}"},
    {"type":"select","field":"controlQoS","title":"{{$t.controlQoS_title}}","$required":false,"value":"best_effort",
     "info":"{{$t.controlQoS_info}}",
     "options":[{"label":"{{$t.controlQoS_option_0}}","value":"best_effort"},{"label":"{{$t.controlQoS_option_1}}","value":"reliable"},{"label":"{{$t.controlQoS_option_2}}","value":"transient_local"}]},
    {"type":"select","field":"controlWatchdogMsPreset","title":"{{$t.controlWatchdogMs_preset_title}}","syncTarget":"controlWatchdogMs","syncMode":"replace",
     "props":{"placeholder":"{{$t.controlWatchdogMs_preset_placeholder}}"},
     "options":[
       {"label":"{{$t.controlWatchdogMs_option_0}}","value":0},
       {"label":"{{$t.controlWatchdogMs_option_1}}","value":200},
       {"label":"{{$t.controlWatchdogMs_option_2}}","value":500},
       {"label":"{{$t.controlWatchdogMs_option_3}}","value":1000},
       {"label":"{{$t.controlWatchdogMs_option_4}}","value":2000},
       {"label":"{{$t.controlWatchdogMs_option_5}}","value":5000}
     ],
     "info":"{{$t.controlWatchdogMs_preset_info}}"},
    {"type":"inputNumber","field":"controlWatchdogMs","title":"{{$t.controlWatchdogMs_title}}","$required":false,"value":0,
     "info":"{{$t.controlWatchdogMs_info}}"},
    {"type":"select","field":"controlTemplatePreset","title":"{{$t.controlTemplate_preset_title}}","syncTarget":"controlTemplate","syncMode":"replace",
     "props":{"filterable":true,"clearable":true,"placeholder":"{{$t.controlTemplate_preset_placeholder}}"},
     "options":[
       {"label":"{{$t.controlTemplate_option_0}}","value":"{\"linear\":{\"x\":0,\"y\":0,\"z\":0},\"angular\":{\"x\":0,\"y\":0,\"z\":0}}"},
       {"label":"{{$t.controlTemplate_option_1}}","value":"{\"header\":{\"stamp\":{\"sec\":0,\"nanosec\":0},\"frame_id\":\"\"},\"twist\":{\"linear\":{\"x\":0,\"y\":0,\"z\":0},\"angular\":{\"x\":0,\"y\":0,\"z\":0}}}"},
       {"label":"{{$t.controlTemplate_option_2}}","value":"{\"data\":\"\"}"},
       {"label":"{{$t.controlTemplate_option_3}}","value":"{\"data\":false}"},
       {"label":"{{$t.controlTemplate_option_4}}","value":"{\"data\":0}"},
       {"label":"{{$t.controlTemplate_option_5}}","value":"{\"data\":[]}"},
       {"label":"{{$t.controlTemplate_option_6}}","value":"{\"name\":[],\"position\":[],\"velocity\":[],\"effort\":[]}"},
       {"label":"{{$t.controlTemplate_option_7}}","value":"{\"joint_names\":[],\"points\":[{\"positions\":[],\"velocities\":[],\"time_from_start\":{\"sec\":0,\"nanosec\":0}}]}"},
       {"label":"{{$t.controlTemplate_option_8}}","value":"{\"position\":0.0,\"max_effort\":0.0}"},
       {"label":"{{$t.controlTemplate_option_9}}","value":"{\"header\":{\"stamp\":{\"sec\":0,\"nanosec\":0},\"frame_id\":\"\"},\"pose\":{\"position\":{\"x\":0,\"y\":0,\"z\":0},\"orientation\":{\"x\":0,\"y\":0,\"z\":0,\"w\":1}}}"}
     ],
     "info":"{{$t.controlTemplate_preset_info}}"},
    {"type":"input","field":"controlTemplate","title":"{{$t.controlTemplate_title}}","$required":false,
     "props":{"type":"textarea","rows":5},
     "info":"{{$t.controlTemplate_info}}"},
    {"type":"select","field":"controlSafeFramePreset","title":"{{$t.controlSafeFrame_preset_title}}","syncTarget":"controlSafeFrame","syncMode":"replace",
     "props":{"filterable":true,"clearable":true,"placeholder":"{{$t.controlSafeFrame_preset_placeholder}}"},
     "options":[
       {"label":"{{$t.controlSafeFrame_option_0}}","value":"{\"linear\":{\"x\":0,\"y\":0,\"z\":0},\"angular\":{\"x\":0,\"y\":0,\"z\":0}}"},
       {"label":"{{$t.controlSafeFrame_option_1}}","value":"{\"header\":{\"stamp\":{\"sec\":0,\"nanosec\":0},\"frame_id\":\"\"},\"twist\":{\"linear\":{\"x\":0,\"y\":0,\"z\":0},\"angular\":{\"x\":0,\"y\":0,\"z\":0}}}"},
       {"label":"{{$t.controlSafeFrame_option_2}}","value":"{\"data\":\"\"}"},
       {"label":"{{$t.controlSafeFrame_option_3}}","value":"{\"data\":false}"},
       {"label":"{{$t.controlSafeFrame_option_4}}","value":"{\"data\":0}"},
       {"label":"{{$t.controlSafeFrame_option_5}}","value":"{\"position\":0.0,\"max_effort\":0.0}"}
     ],
     "info":"{{$t.controlSafeFrame_preset_info}}"},
    {"type":"input","field":"controlSafeFrame","title":"{{$t.controlSafeFrame_title}}","$required":false,
     "props":{"type":"textarea","rows":5},
     "info":"{{$t.controlSafeFrame_info}}"},
    {"type":"select","field":"controlServicesPreset","title":"{{$t.controlServices_preset_title}}","syncTarget":"controlServices",
     "props":{"multiple":true,"filterable":true,"placeholder":"{{$t.controlServices_preset_placeholder}}"},
     "options":[
       {"label":"{{$t.controlServices_option_0}}","value":"/emergency_stop|std_srvs/srv/Trigger|3000"},
       {"label":"{{$t.controlServices_option_1}}","value":"/set_enabled|std_srvs/srv/SetBool|3000|{\"data\":true}"},
       {"label":"{{$t.controlServices_option_2}}","value":"/reset|std_srvs/srv/Empty|3000"},
       {"label":"{{$t.controlServices_option_3}}","value":"/stop|std_srvs/srv/Trigger|3000"}
     ],
     "info":"{{$t.controlServices_preset_info}}"},
    {"type":"input","field":"controlServices","title":"{{$t.controlServices_title}}","$required":false,
     "props":{"type":"textarea","rows":5},
     "value":"",
     "info":"{{$t.controlServices_info}}"},
    {"type":"select","field":"actionsPreset","title":"{{$t.actions_preset_title}}","syncTarget":"actions","syncMode":"jsonArray","syncKey":"name",
     "props":{"multiple":true,"filterable":true,"placeholder":"{{$t.actions_preset_placeholder}}"},
     "options":[
       {"label":"{{$t.actions_option_0}}","value":"{\"name\":\"/navigate_to_pose\",\"type\":\"nav2_msgs/action/NavigateToPose\",\"goalTemplate\":{\"pose\":{\"header\":{\"stamp\":{\"sec\":0,\"nanosec\":0},\"frame_id\":\"map\"},\"pose\":{\"position\":{\"x\":0,\"y\":0,\"z\":0},\"orientation\":{\"x\":0,\"y\":0,\"z\":0,\"w\":1}}}},\"resultTimeoutMs\":120000,\"feedbackThrottleMs\":200,\"singleFlight\":true}"},
       {"label":"{{$t.actions_option_1}}","value":"{\"name\":\"/follow_joint_trajectory\",\"type\":\"control_msgs/action/FollowJointTrajectory\",\"goalTemplate\":{\"trajectory\":{\"joint_names\":[],\"points\":[]}},\"resultTimeoutMs\":60000,\"feedbackThrottleMs\":100,\"singleFlight\":true}"},
       {"label":"{{$t.actions_option_2}}","value":"{\"name\":\"/gripper_command\",\"type\":\"control_msgs/action/GripperCommand\",\"goalTemplate\":{\"command\":{\"position\":0.0,\"max_effort\":0.0}},\"resultTimeoutMs\":10000,\"feedbackThrottleMs\":0,\"singleFlight\":true}"},
       {"label":"{{$t.actions_option_3}}","value":"{\"name\":\"/execute_trajectory\",\"type\":\"moveit_msgs/action/ExecuteTrajectory\",\"goalTemplate\":{\"trajectory\":{\"joint_trajectory\":{\"joint_names\":[],\"points\":[]}}},\"resultTimeoutMs\":300000,\"feedbackThrottleMs\":200,\"singleFlight\":true}"},
       {"label":"{{$t.actions_option_4}}","value":"{\"name\":\"/fibonacci\",\"type\":\"example_interfaces/action/Fibonacci\",\"goalTemplate\":{\"order\":1},\"resultTimeoutMs\":60000,\"feedbackThrottleMs\":0,\"singleFlight\":true}"}
     ],
     "info":"{{$t.actions_preset_info}}"},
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
        "topics_preset_title":"常用 topic 快选",
        "topics_preset_placeholder":"选择常用 topic，自动写入下方列表",
        "topics_preset_info":"多选，只展示用途说明；选中后自动把对应 topic 行追加到下方「订阅 topic 列表」，取消选择会移除对应行。已手工改过的行（例如自定义 QoS、节流）不会被覆盖；未列出的 topic 请直接在下方文本框填写",
        "topics_title":"订阅 topic 列表",
        "topics_info":"最终订阅配置，每行一个 topic，格式为 topic|type|qos|depth|throttleMs|stampField|maxBytes|staleMs，后七项可省略。可直接手动编辑或粘贴 ros2 topic list 的结果，以 # 开头的行是注释。type 可写 sensor_msgs/msg/JointState，也可简写为 sensor_msgs/JointState。qos 默认 best_effort，它对 reliable 发布端同样兼容。stampField 默认 header.stamp，把消息头里的源端时间写进采集记录；取不到时按报文到达时刻记录，设为 none 可关闭。maxBytes 是该 topic 单条报文的字节上限，超过时整帧丢弃以免超大消息拖慢采集，0 表示不限。staleMs 为该 topic 单独覆盖报文新鲜度窗口：0 表示该 topic 不判断过期（适合低频与 latched/一次性 topic），留空继承上方全局窗口",
        "topics_option_0":"关节状态（位置/速度/力矩）",
        "topics_option_1":"里程计（位姿与速度）",
        "topics_option_2":"IMU 惯性数据（姿态/角速度/加速度）",
        "topics_option_3":"电池状态（电量/电压/电流/温度）",
        "topics_option_4":"激光雷达扫描数据",
        "topics_option_5":"动态坐标变换（TF）",
        "topics_option_6":"静态坐标变换（latched，transient_local）",
        "topics_option_7":"机器人 URDF 模型描述（latched，transient_local）",
        "topics_option_8":"设备诊断信息（健康/故障状态）",
        "topics_option_9":"节点日志",
        "topics_option_10":"栅格地图（latched，transient_local）",
        "topics_option_11":"AMCL 定位位姿",
        "topics_option_12":"路径规划结果",
        "topics_option_13":"相机原始图像（帧大，100ms 节流）",
        "staleMs_preset_title":"新鲜度窗口常用值",
        "staleMs_preset_placeholder":"选择常用新鲜度窗口，写入下方数值",
        "staleMs_preset_info":"单选，只用于快速写入下方「报文新鲜度窗口」数值；仍然可以直接修改下方数字输入自定义值；清空选择不改动当前数值",
        "staleMs_option_0":"0（不判断过期）",
        "staleMs_option_1":"1000（1 秒）",
        "staleMs_option_2":"5000（5 秒，默认）",
        "staleMs_option_3":"10000（10 秒）",
        "staleMs_option_4":"30000（30 秒）",
        "staleMs_option_5":"60000（60 秒）",
        "staleMs_title":"报文新鲜度窗口(ms)",
        "staleMs_info":"某个 topic 超过这个时长没有新报文时，该 topic 下的点位报数据过期质量（quality=4，报文恢复后自动回正常）；持续静默期间会按窗口重复上报，供点位质量报警去抖。0 表示只判断是否曾经收到过。可在 topic 行第 8 段按 topic 覆盖",
        "controlScenario_preset_title":"常用控制场景快选",
        "controlScenario_preset_placeholder":"选择控制场景，一次带出 topic/类型/QoS/模板/安全帧",
        "controlScenario_preset_info":"单选，按常见机器人控制方式一次性写入控制 topic、控制消息类型、控制 QoS、控制帧模板与安全帧；写入后仍可逐项手工调整（改动任一字段后本快选会自动取消匹配）；清空选择只取消预设，不改动已填字段",
        "controlScenario_option_0":"速度控制：/cmd_vel + geometry_msgs/Twist",
        "controlScenario_option_1":"带时间戳速度控制：/cmd_vel + geometry_msgs/TwistStamped",
        "controlScenario_option_2":"关节指令：/joint_command + sensor_msgs/JointState",
        "controlScenario_option_3":"关节轨迹：/joint_trajectory + trajectory_msgs/JointTrajectory",
        "controlScenario_option_4":"夹爪指令：/gripper_command + control_msgs/GripperCommand",
        "controlTopic_title":"控制 topic",
        "controlTopic_placeholder":"选择或输入控制 topic",
        "controlTopic_info":"控制下发 topic，例如 /cmd_vel。可从下拉选择常用控制 topic，也可直接输入自定义 topic；留空表示该设备只读。ROS 2 消息是完整帧，单点写入会合并进控制模板后整帧发布",
        "controlTopic_option_0":"/cmd_vel（速度控制）",
        "controlTopic_option_1":"/cmd_vel_nav（Nav2 速度指令）",
        "controlTopic_option_2":"/cmd_vel_smoothed（平滑速度指令）",
        "controlTopic_option_3":"/joint_command（关节指令）",
        "controlTopic_option_4":"/joint_trajectory（关节轨迹）",
        "controlTopic_option_5":"/gripper_command（夹爪指令）",
        "controlType_title":"控制消息类型",
        "controlType_placeholder":"选择或输入控制消息类型",
        "controlType_info":"控制 topic 的消息类型，例如 geometry_msgs/msg/Twist。可从下拉选择常用类型，也可直接输入自定义类型；需与控制 topic 匹配",
        "controlType_option_0":"geometry_msgs/msg/Twist（速度控制）",
        "controlType_option_1":"geometry_msgs/msg/TwistStamped（带时间戳速度）",
        "controlType_option_2":"geometry_msgs/msg/PoseStamped（目标位姿）",
        "controlType_option_3":"std_msgs/msg/String（字符串）",
        "controlType_option_4":"std_msgs/msg/Bool（布尔）",
        "controlType_option_5":"std_msgs/msg/Float64（单浮点）",
        "controlType_option_6":"std_msgs/msg/Float64MultiArray（浮点数组）",
        "controlType_option_7":"sensor_msgs/msg/JointState（关节指令）",
        "controlType_option_8":"trajectory_msgs/msg/JointTrajectory（关节轨迹）",
        "controlType_option_9":"control_msgs/msg/GripperCommand（夹爪指令）",
        "controlQoS_title":"控制 QoS",
        "controlQoS_info":"控制 topic 的发布 QoS。多数机器人接受 best_effort，需要可靠传输时改 reliable",
        "controlQoS_option_0":"best_effort",
        "controlQoS_option_1":"reliable",
        "controlQoS_option_2":"transient_local",
        "controlWatchdogMs_preset_title":"看门狗常用值",
        "controlWatchdogMs_preset_placeholder":"选择常用看门狗时长，写入下方数值",
        "controlWatchdogMs_preset_info":"单选，只用于快速写入下方「控制看门狗」数值；仍然可以直接修改下方数字输入自定义值；清空选择不改动当前数值",
        "controlWatchdogMs_option_0":"0（关闭）",
        "controlWatchdogMs_option_1":"200（0.2 秒）",
        "controlWatchdogMs_option_2":"500（0.5 秒）",
        "controlWatchdogMs_option_3":"1000（1 秒）",
        "controlWatchdogMs_option_4":"2000（2 秒）",
        "controlWatchdogMs_option_5":"5000（5 秒）",
        "controlWatchdogMs_title":"控制看门狗(ms)",
        "controlWatchdogMs_info":"超过这个时长没有新的写请求时发布一次安全帧。0 表示关闭。建议对速度类控制开启",
        "controlTemplate_preset_title":"控制帧模板快选",
        "controlTemplate_preset_placeholder":"选择常用消息模板，整体替换下方模板",
        "controlTemplate_preset_info":"单选，只展示消息类型说明；选中后把对应完整 JSON 模板整体写入下方「控制帧模板」文本框，之后仍可在文本框继续手工修改；清空选择会把模板写成空串",
        "controlTemplate_option_0":"geometry_msgs/Twist 标准帧",
        "controlTemplate_option_1":"geometry_msgs/TwistStamped 标准帧",
        "controlTemplate_option_2":"std_msgs/String 标准帧",
        "controlTemplate_option_3":"std_msgs/Bool 标准帧",
        "controlTemplate_option_4":"std_msgs/Float64 标准帧",
        "controlTemplate_option_5":"std_msgs/Float64MultiArray 标准帧",
        "controlTemplate_option_6":"sensor_msgs/JointState 标准帧",
        "controlTemplate_option_7":"trajectory_msgs/JointTrajectory 标准帧",
        "controlTemplate_option_8":"control_msgs/GripperCommand 标准帧",
        "controlTemplate_option_9":"geometry_msgs/PoseStamped 标准帧",
        "controlTemplate_title":"控制帧模板",
        "controlTemplate_info":"控制消息的初始完整 JSON 对象。单点写入会合并进这个帧，因此模板里应包含消息的全部必填字段，例如 Twist 的 linear 与 angular",
        "controlSafeFrame_preset_title":"安全帧快选",
        "controlSafeFrame_preset_placeholder":"选择零值安全帧，整体替换下方安全帧",
        "controlSafeFrame_preset_info":"单选，看门狗触发时发布的完整 JSON 对象；选中后整体写入下方「安全帧」文本框，仍可手工修改；清空选择即留空（留空时回退到控制帧模板）",
        "controlSafeFrame_option_0":"geometry_msgs/Twist 零速度",
        "controlSafeFrame_option_1":"geometry_msgs/TwistStamped 零速度",
        "controlSafeFrame_option_2":"std_msgs/String 空串",
        "controlSafeFrame_option_3":"std_msgs/Bool false",
        "controlSafeFrame_option_4":"std_msgs/Float64 0",
        "controlSafeFrame_option_5":"control_msgs/GripperCommand 零位",
        "controlSafeFrame_title":"安全帧",
        "controlSafeFrame_info":"看门狗触发时发布的完整 JSON 对象，通常是零速度或保持位姿。留空时回退到控制帧模板",
        "controlServices_preset_title":"常用控制服务快选",
        "controlServices_preset_placeholder":"选择常用服务，自动写入下方服务列表",
        "controlServices_preset_info":"多选，只展示用途说明；选中后把对应的服务行追加到下方「控制服务」文本框，取消选择会移除对应行。服务名与超时按实际机器人调整（可用 ros2 service list -t 对照），已手工改过的行不会被覆盖；未列出的服务请直接在下方文本框填写",
        "controlServices_option_0":"急停 /emergency_stop（std_srvs/Trigger）",
        "controlServices_option_1":"使能 /set_enabled（std_srvs/SetBool，data=true）",
        "controlServices_option_2":"复位 /reset（std_srvs/Empty）",
        "controlServices_option_3":"停止任务 /stop（std_srvs/Trigger）",
        "controlServices_title":"控制服务",
        "controlServices_info":"可选。每行一个服务，格式为 service|type|timeoutMs|args，后三项可省略。适合急停、模式切换、任务触发这类一次性命令：调用是请求-应答式，能拿到服务明确的成功或拒绝。args 是服务请求的 JSON 对象模板，单点写入会按点位类型合并进去后整帧调用；type 可省略，写成 std_srvs/srv/Trigger 便于对照 ros2 service list -t；timeoutMs 留空用默认 3 秒。点位地址写 service:/服务名（无参数，写入值被忽略）或 service:/服务名#参数路径（逐字段传参）。应答含 success=false 时上报拒绝；调用超时按链路未知返回",
        "actions_preset_title":"常用 Action 快选",
        "actions_preset_placeholder":"选择常用 Action，自动写入下方任务列表",
        "actions_preset_info":"多选，只展示用途说明；选中后把对应 Action 条目（含 name/type/goalTemplate/超时）追加到下方「Action 任务」JSON 数组，取消选择会按 name 移除对应条目；已手工改过的同名条目保留原样，未列出的 Action 请直接在下方 JSON 文本框填写。文本框不是合法 JSON 数组时，选择会按空数组重新写入",
        "actions_option_0":"导航到目标点 /navigate_to_pose（nav2_msgs/NavigateToPose）",
        "actions_option_1":"关节轨迹执行 /follow_joint_trajectory（control_msgs/FollowJointTrajectory）",
        "actions_option_2":"夹爪控制 /gripper_command（control_msgs/GripperCommand）",
        "actions_option_3":"轨迹执行 /execute_trajectory（moveit_msgs/ExecuteTrajectory）",
        "actions_option_4":"示例任务 /fibonacci（example_interfaces/Fibonacci）",
        "actions_title":"Action 任务",
        "actions_info":"可选。JSON 数组，每项一个 ROS 2 Action Server，例如 [{\"name\":\"/pick_place\",\"type\":\"my_robot/action/PickPlace\",\"goalTemplate\":{\"target\":{\"x\":0}},\"resultTimeoutMs\":60000,\"feedbackThrottleMs\":0,\"singleFlight\":true}]。name 只写 Action Server 名并带前导 /，不要带 /_action；type 必填（也决定反馈 topic 的消息类型），必须与 ros2 action list -t 一致；goalTemplate 是完整 goal 消息（不含 goal_id），写 action:/pick_place#字段 的点位值会合并进去；resultTimeoutMs 为 goal 被接受至终态的时限，0 不判超时；singleFlight 默认 true，建议保持开启。提交走 rosbridge 原生 send_action_goal 操作（需要支持该操作的 rosbridge），goal_id 由设备生成、驱动按状态 topic 关联。只读状态点：action:/pick_place#_state（ACCEPTED/EXECUTING/CANCELING/SUCCEEDED/CANCELED/ABORTED/TIMEOUT/UNKNOWN）、#_goal_id、#_progress、#_result、#_elapsed_ms、#_error；写 action:/pick_place#_cancel 取消当前 goal（请求语义，以 _state 为准）。写入返回成功只代表 goal 被接受，是否完成要看 _state"
      },
      "en":{
        "url_title":"rosbridge URL",
        "url_info":"WebSocket URL of rosbridge on the robot, port 9090 by default. Traffic is TCP, so DDS multicast reachability is not required",
        "topics_preset_title":"Common topics",
        "topics_preset_placeholder":"Pick common topics to add to the list below",
        "topics_preset_info":"Multiple selection.labels only describe what each topic is for. Selected topics are appended to the Subscribed topics list below, and deselecting removes the matching line. Lines you edited by hand (e.g. custom QoS or throttling) are kept as-is. For topics not listed here, edit the text box below directly",
        "topics_title":"Subscribed topics",
        "topics_info":"Final subscription config. One topic per line as topic|type|qos|depth|throttleMs|stampField|maxBytes|staleMs, where the last seven fields are optional. You can edit it manually or paste the output of ros2 topic list.lines starting with # are comments. type can be written as sensor_msgs/msg/JointState or shortened to sensor_msgs/JointState. qos defaults to best_effort, which also works with reliable publishers. stampField defaults to header.stamp and stores the source timestamp from the message header in the collected record. When absent, the message arrival time is used. Set it to none to disable. maxBytes is the per-topic byte cap for a single message. Larger frames are dropped before decoding so an oversized topic cannot slow collection. 0 means unlimited. staleMs overrides the staleness window for that topic: 0 disables the expiry check for it (suitable for low-rate and latched/one-shot topics), and leaving it empty inherits the global window above",
        "topics_option_0":"Joint state (position/velocity/effort)",
        "topics_option_1":"Odometry (pose and twist)",
        "topics_option_2":"IMU inertial data (orientation/angular velocity/acceleration)",
        "topics_option_3":"Battery state (charge/voltage/current/temperature)",
        "topics_option_4":"Laser scan",
        "topics_option_5":"Dynamic coordinate transforms (TF)",
        "topics_option_6":"Static coordinate transforms (latched, transient_local)",
        "topics_option_7":"Robot URDF description (latched, transient_local)",
        "topics_option_8":"Device diagnostics (health/fault state)",
        "topics_option_9":"Node logs",
        "topics_option_10":"Occupancy grid map (latched, transient_local)",
        "topics_option_11":"AMCL localization pose",
        "topics_option_12":"Planned path",
        "topics_option_13":"Raw camera image (large frames, throttled to 100ms)",
        "staleMs_preset_title":"Common staleness windows",
        "staleMs_preset_placeholder":"Pick a common staleness window to fill the number below",
        "staleMs_preset_info":"Single selection.only fills the Staleness window number below. You can still edit the number directly for a custom value.clearing the selection leaves the current number unchanged",
        "staleMs_option_0":"0 (no expiry check)",
        "staleMs_option_1":"1000 (1 s)",
        "staleMs_option_2":"5000 (5 s, default)",
        "staleMs_option_3":"10000 (10 s)",
        "staleMs_option_4":"30000 (30 s)",
        "staleMs_option_5":"60000 (60 s)",
        "staleMs_title":"Staleness window (ms)",
        "staleMs_info":"When a topic receives no new message for this long, its points report a stale-data quality (quality=4, automatically back to good once messages resume). While it stays silent the stale result is repeated at the window cadence so point-quality debouncing can accumulate. 0 means only check whether a message was ever received. Can be overridden per topic with the 8th field of a topic line",
        "controlScenario_preset_title":"Common control scenarios",
        "controlScenario_preset_placeholder":"Pick a control scenario to fill topic/type/QoS/template/safe frame",
        "controlScenario_preset_info":"Single selection.writes the control topic, control message type, control QoS, control frame template and safe frame at once for a common robot control setup. You can still adjust each field by hand (editing any of them clears the matching selection).clearing the selection only deselects the preset and leaves fields unchanged",
        "controlScenario_option_0":"Velocity control: /cmd_vel + geometry_msgs/Twist",
        "controlScenario_option_1":"Timestamped velocity: /cmd_vel + geometry_msgs/TwistStamped",
        "controlScenario_option_2":"Joint command: /joint_command + sensor_msgs/JointState",
        "controlScenario_option_3":"Joint trajectory: /joint_trajectory + trajectory_msgs/JointTrajectory",
        "controlScenario_option_4":"Gripper command: /gripper_command + control_msgs/GripperCommand",
        "controlTopic_title":"Control topic",
        "controlTopic_placeholder":"Pick or type a control topic",
        "controlTopic_info":"Topic used for control writes, for example /cmd_vel. Pick a common control topic from the list or type a custom one.leave empty for a read-only device. ROS 2 messages are complete frames, so a single point write is merged into the control template and published as a whole frame",
        "controlTopic_option_0":"/cmd_vel (velocity control)",
        "controlTopic_option_1":"/cmd_vel_nav (Nav2 velocity command)",
        "controlTopic_option_2":"/cmd_vel_smoothed (smoothed velocity command)",
        "controlTopic_option_3":"/joint_command (joint command)",
        "controlTopic_option_4":"/joint_trajectory (joint trajectory)",
        "controlTopic_option_5":"/gripper_command (gripper command)",
        "controlType_title":"Control message type",
        "controlType_placeholder":"Pick or type a control message type",
        "controlType_info":"Message type of the control topic, for example geometry_msgs/msg/Twist. Pick a common type from the list or type a custom one.it must match the control topic",
        "controlType_option_0":"geometry_msgs/msg/Twist (velocity control)",
        "controlType_option_1":"geometry_msgs/msg/TwistStamped (velocity with timestamp)",
        "controlType_option_2":"geometry_msgs/msg/PoseStamped (target pose)",
        "controlType_option_3":"std_msgs/msg/String (string)",
        "controlType_option_4":"std_msgs/msg/Bool (boolean)",
        "controlType_option_5":"std_msgs/msg/Float64 (single float)",
        "controlType_option_6":"std_msgs/msg/Float64MultiArray (float array)",
        "controlType_option_7":"sensor_msgs/msg/JointState (joint command)",
        "controlType_option_8":"trajectory_msgs/msg/JointTrajectory (joint trajectory)",
        "controlType_option_9":"control_msgs/msg/GripperCommand (gripper command)",
        "controlQoS_title":"Control QoS",
        "controlQoS_info":"Publish QoS for the control topic. Most robots accept best_effort. Use reliable when the robot requires it",
        "controlQoS_option_0":"best_effort",
        "controlQoS_option_1":"reliable",
        "controlQoS_option_2":"transient_local",
        "controlWatchdogMs_preset_title":"Common watchdog values",
        "controlWatchdogMs_preset_placeholder":"Pick a common watchdog duration to fill the number below",
        "controlWatchdogMs_preset_info":"Single selection.only fills the Control watchdog number below. You can still edit the number directly for a custom value.clearing the selection leaves the current number unchanged",
        "controlWatchdogMs_option_0":"0 (off)",
        "controlWatchdogMs_option_1":"200 (0.2 s)",
        "controlWatchdogMs_option_2":"500 (0.5 s)",
        "controlWatchdogMs_option_3":"1000 (1 s)",
        "controlWatchdogMs_option_4":"2000 (2 s)",
        "controlWatchdogMs_option_5":"5000 (5 s)",
        "controlWatchdogMs_title":"Control watchdog (ms)",
        "controlWatchdogMs_info":"Publish the safe frame once when no write request arrives for this long. 0 disables it. Recommended for velocity commands",
        "controlTemplate_preset_title":"Common frame templates",
        "controlTemplate_preset_placeholder":"Pick a message template to replace the template below",
        "controlTemplate_preset_info":"Single selection.labels only name the message type. Picking one replaces the Control frame template text box below with the full JSON template, which you can still edit by hand afterwards. Clearing the selection writes an empty string",
        "controlTemplate_option_0":"geometry_msgs/Twist frame",
        "controlTemplate_option_1":"geometry_msgs/TwistStamped frame",
        "controlTemplate_option_2":"std_msgs/String frame",
        "controlTemplate_option_3":"std_msgs/Bool frame",
        "controlTemplate_option_4":"std_msgs/Float64 frame",
        "controlTemplate_option_5":"std_msgs/Float64MultiArray frame",
        "controlTemplate_option_6":"sensor_msgs/JointState frame",
        "controlTemplate_option_7":"trajectory_msgs/JointTrajectory frame",
        "controlTemplate_option_8":"control_msgs/GripperCommand frame",
        "controlTemplate_option_9":"geometry_msgs/PoseStamped frame",
        "controlTemplate_title":"Control frame template",
        "controlTemplate_info":"Initial complete JSON object of the control message. Single point writes are merged into this frame, so the template should contain every required field, such as linear and angular for Twist",
        "controlSafeFrame_preset_title":"Common safe frames",
        "controlSafeFrame_preset_placeholder":"Pick a zero-value safe frame to replace the safe frame below",
        "controlSafeFrame_preset_info":"Single selection.the full JSON object published when the watchdog fires. Picking one replaces the Safe frame text box below and can still be edited by hand. Clearing the selection leaves it empty (falls back to the control frame template)",
        "controlSafeFrame_option_0":"geometry_msgs/Twist zero velocity",
        "controlSafeFrame_option_1":"geometry_msgs/TwistStamped zero velocity",
        "controlSafeFrame_option_2":"std_msgs/String empty string",
        "controlSafeFrame_option_3":"std_msgs/Bool false",
        "controlSafeFrame_option_4":"std_msgs/Float64 0",
        "controlSafeFrame_option_5":"control_msgs/GripperCommand zero position",
        "controlSafeFrame_title":"Safe frame",
        "controlSafeFrame_info":"Complete JSON object published when the watchdog fires, usually zero velocity or a hold pose. Falls back to the control template when empty",
        "controlServices_preset_title":"Common control services",
        "controlServices_preset_placeholder":"Pick common services to add to the list below",
        "controlServices_preset_info":"Multiple selection.labels only describe what each service is for. Selected services are appended to the Control services text box below, and deselecting removes the matching line. Adjust the service name and timeout for your robot (cross-check with ros2 service list -t). Lines you edited by hand are kept as-is.for services not listed here, edit the text box below directly",
        "controlServices_option_0":"Emergency stop /emergency_stop (std_srvs/Trigger)",
        "controlServices_option_1":"Enable /set_enabled (std_srvs/SetBool, data=true)",
        "controlServices_option_2":"Reset /reset (std_srvs/Empty)",
        "controlServices_option_3":"Stop task /stop (std_srvs/Trigger)",
        "controlServices_title":"Control services",
        "controlServices_info":"Optional. One service per line as service|type|timeoutMs|args, where the last three fields are optional. Suited to one-shot commands such as emergency stop, mode switching or task triggers: calls are request/response, so the service can explicitly accept or reject them. args is the service request as a JSON object template, and single point writes are merged into it by point type and the whole request is sent once. type can be omitted, and writing std_srvs/srv/Trigger makes it easy to cross-check ros2 service list -t. timeoutMs defaults to 3 seconds when empty. Use a point address of service:/service_name (no arguments, the written value is ignored) or service:/service_name#arg.path (per-field arguments). A response with success=false is reported as rejected, while a call timeout is reported as an unknown link state",
        "actions_preset_title":"Common actions",
        "actions_preset_placeholder":"Pick common actions to add to the list below",
        "actions_preset_info":"Multiple selection.labels only describe what each action is for. Selected actions (with name/type/goalTemplate/timeouts) are appended to the Action tasks JSON array below, and deselecting removes the matching entry by name. Entries you edited by hand are kept as-is.for actions not listed here, edit the JSON text box below directly. If the text box is not a valid JSON array, picking an option rewrites it from an empty array",
        "actions_option_0":"Navigate to pose /navigate_to_pose (nav2_msgs/NavigateToPose)",
        "actions_option_1":"Follow joint trajectory /follow_joint_trajectory (control_msgs/FollowJointTrajectory)",
        "actions_option_2":"Gripper command /gripper_command (control_msgs/GripperCommand)",
        "actions_option_3":"Execute trajectory /execute_trajectory (moveit_msgs/ExecuteTrajectory)",
        "actions_option_4":"Example task /fibonacci (example_interfaces/Fibonacci)",
        "actions_title":"Action tasks",
        "actions_info":"Optional. A JSON array with one ROS 2 Action Server per item, for example [{\"name\":\"/pick_place\",\"type\":\"my_robot/action/PickPlace\",\"goalTemplate\":{\"target\":{\"x\":0}},\"resultTimeoutMs\":60000,\"feedbackThrottleMs\":0,\"singleFlight\":true}]. name is the Action Server name with a leading / and must not include /_action. type is required (it also selects the feedback message type) and must match ros2 action list -t. goalTemplate is the complete goal message without goal_id. Point writes to action:/pick_place#field are merged into it. resultTimeoutMs is the limit from goal acceptance to a terminal state, 0 disables it. singleFlight defaults to true and should normally stay enabled. Goals are submitted via the rosbridge native send_action_goal operation (the rosbridge must support it).the goal_id is generated by the device and the driver associates it through the status topic. Read-only state points: action:/pick_place#_state (ACCEPTED/EXECUTING/CANCELING/SUCCEEDED/CANCELED/ABORTED/TIMEOUT/UNKNOWN), #_goal_id, #_progress, #_result, #_elapsed_ms and #_error. Write action:/pick_place#_cancel to request cancellation (the terminal state in _state decides). A successful write only means the goal was accepted. Check _state for completion"
      }
    }
  }
}`

// meta 插件的协议清单。只声明一个协议，但三项可选能力都声明：
//   - 设备扫描：逐主机探测 rosbridge 端点（WS 建连 + rosapi/topics 应答判据），
//     只能发现启用了 rosbridge 的机器人，纯 DDS 节点发现不了；
//   - 点位扫描：临时订阅 topic 采样一条报文，把 JSON 字段展开成 topic#field.path；
//   - 条目列表：按表单当前 url 调 rosapi/topics，回填设备表单的订阅列表。
//
// 三项都是可选字段（nil = 不支持），因此不递增 APIVersion。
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
				TopicList:      ros2drv.TopicList(),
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

// topicListers 协议名 → 条目列表实现。键必须与 meta() 里声明了 TopicList 的协议
// 逐一对应，否则 Serve 会在启动时报错（main_test.go 也钉住了这条不变式）。
func topicListers() driversdk.TopicListers {
	return driversdk.TopicListers{
		ros2drv.ProtocolName: func(req driversdk.ListTopicsRequest) (*driver.TopicListResult, error) {
			return ros2drv.ListTopics(req.ProtocolJSON, req.Deadline)
		},
	}
}

func main() {
	driversdk.Main(factories(), meta(), driversdk.Capabilities{
		Probers:      probers(),
		PointFinders: finders(),
		TopicListers: topicListers(),
	})
}
