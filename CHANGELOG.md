# 更新日志

本文件记录 iot-gateway 官方驱动的所有重要变更。每个版本先列中文条目，再列英文条目。本仓库的版本独立于网关和 SDK。

All notable changes to the official iot-gateway drivers are documented here.
Chinese entries come first under each release, followed by English entries.
This repository is versioned independently from the gateway and the SDK.

## [0.8.0] - 2026-12-18

### 新增

- **ROS 2 从设备读取 topic 列表（表单辅助）**：`ROS2.Bridge` 声明可选能力
  `TopicList` 并实现 `listTopics`。设备配置表单的「从设备读取 topic 列表」按钮
  会按表单当前 `url` 连接 rosbridge、调用 `/rosapi/topics`，返回设备上当前存在的
  全部 topic（名+类型，`sensor_msgs/JointState` 归一为 `sensor_msgs/msg/JointState`），
  供前端覆盖表单的订阅列表。只读取 `url` 字段，不要求 `topics` 已填写/合法；
  建连、rosapi 调用失败与超时都明确报错（不像网段扫描那样静默成"没扫到"）。
  需要 SDK v0.9.0。
- **ROS 2 Action 支持**：`ROS2.Bridge` 新增可选 `actions` 配置。驱动走 rosbridge
  原生 Action op（`send_action_goal` / `cancel_action_goal` / `action_result`）
  并订阅 `<名称>/_action/{status,feedback}`：写 `action:/名称#字段` 会把点位值
  合并进 `goalTemplate` 后提交 goal，`type` 必填（作为 `action_type`）；
  rosbridge 不返回 goal_id，驱动按 status 条目的 `goal_info.stamp` 与提交顺序
  把设备侧 goal UUID 关联到本地 goal（`singleFlight` 默认开启，同一 action
  同时只允许一个未结束 goal）。接受以 status 中出现该 goal 为证，拒绝以同 UUID
  的 `action_result(result=false)` 为证；暴露只读点位 `action:/名称#_state`
  （ACCEPTED/EXECUTING/CANCELING/SUCCEEDED/CANCELED/ABORTED/TIMEOUT/UNKNOWN）、
  `#_progress`、`#_result`、`#_goal_id`、`#_elapsed_ms`、`#_error`；写
  `action:/名称#_cancel` 发出取消（无回包，以 status 终态为准）。终态后等待
  原生 `action_result` 补齐结果；`resultTimeoutMs` 超时把状态置为 TIMEOUT。
  写入成功只代表 goal 被接受，完成与否必须看 `_state`。
- **ROS 2 原生动作能力**：协议声明 `Actions`，驱动实现 `driver.Actioner`。
  网关任务引擎可以直接 `SendAction`（GoalJSON 非空时作为完整 goal 消息下发，
  为空时用 `goalTemplate`）、按 `goalId` 查询状态/反馈/结果与取消；链路失败时
  仍返回驱动生成的 GoalID，goal 保留为 UNKNOWN 供后续查询/取消。
  `CancelAction` 幂等（goal 不存在或已结束返回成功）。与 `action:/名称#...`
  点位共用同一份 goal 注册表，两条路径可以混用。

### 变更

- **ROS 2 订阅 topic 改为“常用 topic 快选 + 订阅列表文本框”两部分**：
  `ROS2.Bridge` 协议配置新增 `topicsPreset` 多选下拉，选项标签只展示中文用途
  说明（关节状态、里程计、IMU、电池、激光雷达、TF、地图等 14 个常用 topic），
  选中后自动把带推荐消息类型与 QoS 的订阅行写入下方 `topics` 文本框，取消选择
  则移除对应行；手工改过的行（如自定义 QoS、节流）不会被覆盖，自定义 topic 也
  直接在文本框编辑。`topics` 仍是唯一提交给驱动的配置字段，旧配置完全兼容。
- **ROS 2 控制配置增加下拉快选**：`ROS2.Bridge` 协议配置的
  `controlTopic`（常用控制 topic）与 `controlType`（常用控制消息类型）改为
  可输入自定义值的下拉；新增 `controlScenarioPreset`（常用控制场景，一次写入
  controlTopic/controlType/controlQoS/controlTemplate/controlSafeFrame）、
  `controlTemplatePreset`（常用控制帧模板）、`controlSafeFramePreset`（零值
  安全帧）、`controlServicesPreset`（常用控制服务）、`actionsPreset`（常用
  Action 快选，按 name 增删 `actions` JSON 数组条目），以及
  `staleMsPreset` / `controlWatchdogMsPreset`（数值字段常用值快选）。四个
  目标文本框与两个数值输入框仍是唯一提交给驱动的配置字段，旧配置完全兼容。

### Added

- **ROS 2 read topic list from device (form assist)**: `ROS2.Bridge` declares the
  optional `TopicList` capability and implements `listTopics`. The device-config
  form button connects to rosbridge using the form's `url`, calls
  `/rosapi/topics`, and returns every topic currently in the graph (name+type,
  with `sensor_msgs/JointState` normalized to `sensor_msgs/msg/JointState`) so
  the frontend can overwrite the subscription list. Only `url` is read;
  `topics` does not need to be filled in or valid. Dial failures, rosapi errors
  and timeouts are reported explicitly (unlike network scan probes, which treat
  no-reply as "no device"). Requires SDK v0.9.0.
- **ROS 2 Action support**: `ROS2.Bridge` gains an optional `actions` config.
  The driver uses rosbridge's native action ops (`send_action_goal` /
  `cancel_action_goal` / `action_result`) and subscribes to
  `<name>/_action/{status,feedback}`: writing `action:/name#field` merges point
  values into `goalTemplate` and submits the goal, with `type` required (sent
  as `action_type`). rosbridge does not return a goal id, so the driver
  associates the device-side goal UUID with the local goal by submission order
  and `goal_info.stamp` in status (`singleFlight` defaults to on: one open goal
  per action). Acceptance is proved by the goal appearing in status; rejection
  by `action_result(result=false)` for the same UUID. Read-only points
  `action:/name#_state` (ACCEPTED/EXECUTING/CANCELING/SUCCEEDED/CANCELED/
  ABORTED/TIMEOUT/UNKNOWN), `#_progress`, `#_result`, `#_goal_id`,
  `#_elapsed_ms` and `#_error` expose progress; writing `action:/name#_cancel`
  requests cancellation (fire-and-forget, confirmed by the status topic). After
  a terminal state the driver waits for the native `action_result` to fill in
  the result; `resultTimeoutMs` sets the state to TIMEOUT on expiry. A
  successful write only means the goal was accepted — check `_state` for
  completion.
- **Native ROS 2 actions**: the protocol declares `Actions` and the driver
  implements `driver.Actioner`. Gateway task engines can call `SendAction`
  (a non-empty GoalJSON is sent as the complete goal message; empty falls back
  to `goalTemplate`), `ActionStatus` by goal id (state/feedback/result) and
  `CancelAction` by goal id. On link failure the returned GoalID is still
  available and the goal is kept as UNKNOWN for later queries/cancels.
  `CancelAction` is idempotent (unknown or finished goals succeed). It shares
  the same goal registry as the `action:/name#...` points, so both paths can be
  mixed.

### Changed

- **ROS 2 subscribed topics are now edited as “common-topic picker + topic
  list text box”**: the `ROS2.Bridge` protocol config gains a `topicsPreset`
  multi-select whose labels only describe the topic's purpose (14 common
  topics such as joint state, odometry, IMU, battery, laser scan, TF and map).
  Selecting an option appends the topic line with the recommended message type
  and QoS to the `topics` text box below; deselecting removes the matching
  line. Lines edited by hand (custom QoS, throttling) are kept as-is, and
  custom topics are typed directly in the text box. `topics` remains the only
  config field sent to the driver, so existing configs are fully compatible.
- **ROS 2 control config gains dropdown pickers**: `controlTopic` (common
  control topics) and `controlType` (common control message types) are now
  selects that still accept custom values; new picker fields
  `controlScenarioPreset` (common control scenarios writing controlTopic /
  controlType / controlQoS / controlTemplate / controlSafeFrame together),
  `controlTemplatePreset` (common control frame templates),
  `controlSafeFramePreset` (zero-value safe frames),
  `controlServicesPreset` (common control services), `actionsPreset` (common
  actions adding/removing `actions` JSON array items by name) and
  `staleMsPreset` / `controlWatchdogMsPreset` (common numeric values) are
  added. The four text boxes and two numeric inputs remain the only config
  fields sent to the driver, so existing configs are fully compatible.

## [0.7.0] - 2026-12-11

### 新增

- **ROS 2 源端时间戳**：`ROS2.Bridge` 的每个 topic 新增可选 `stampField`
  （默认 `header.stamp`，textarea 行写法为第 6 段）。订阅收包时解析消息头里的
  `{sec, nanosec}`（兼容 ROS 1 的 `secs/nsecs`），换算成 Unix 毫秒随
  `driver.ReadResult.TimestampMS` 上报；没有时间字段或时间未设置时回落到报文
  到达插件的时刻。网关采集器据此写 `CollectedRecord.CollectedAt`，时序库按
  消息自带时间而不是采样时刻入库。非标准消息可用
  `transforms[0].header.stamp` 这类字段路径，设为 `none` 可关闭。
- **ROS 2 单 topic 报文上限**：每个 topic 新增可选 `maxBytes`（textarea 行写法
  为第 7 段）。超过上限的 publish 帧在解码前整帧丢弃并限流告警，避免点云/图像
  这类超大消息反复申请大块内存、拖住唯一的收包协程而波及同一连接上的其它
  topic。未配置或为 0 表示不限（仍受 64MB WebSocket 读上限约束）。
- **ROS 2 事件推送**：`ROS2.Bridge` 声明 `Streaming: true` 并实现
  `driver.Streamer`。收包协程把报文同时扇给 Read 快照与事件流：首次推送全量
  快照，之后按 topic 推送增量；topic 超过新鲜度窗口时改报 `QualityBadStale`
  （持续静默期间按窗口重复上报，供点位质量报警去抖），恢复后立即回到 Good。
  事件队列有界，满时丢弃并计数，绝不阻塞 rosbridge 收包协程。网关在流健康时
  跳过周期轮询，流断开后自动回落到 Read。
- **ROS 2 topic 级新鲜度窗口**：topic 行新增第 8 段 `staleMs`（对象写法
  `{"staleMs":...}`），可为单个 topic 覆盖设备级窗口：0 表示该 topic 不判
  过期（低频与 latched/一次性 topic 应这样配），留空继承设备级默认。数据
  过期不再借用 `QualityBadComms`（那是"设备在带内拒绝"的语义），改报 SDK
  新增的 `QualityBadStale`（子码 4，可恢复、下一条报文即回到 Good）。
- 适配 SDK 线协议 `APIVersion` 6（SDK **v0.7.1**，源端时间戳与事件推送已合并
  进该版本）：read 应答载荷新增 `TimestampMS`，事件推送通过 `driver.Streamer`
  实现且不改变 `APIVersion`；本仓库插件需随新 SDK 整体重编。
- **ROS 2 设备扫描**：`ROS2.Bridge` 声明 `Discovery`（逐主机单播 +
  默认 9090/TCP）。判据是建 WebSocket 后 `/rosapi/topics` 有应答，与「测试连接」
  一致，9090 上的其它 WebSocket 服务不会被误判。扫描结果的订阅配置由
  `rosapi/topics` 预填全部 topic 与类型，一键建设的设备保存后即可采集。只能
  发现启用了 rosbridge 的机器人，纯 DDS 节点不在覆盖范围。
- **ROS 2 点位扫描**：`ROS2.Bridge` 声明 `PointDiscovery`。对每个 topic 临时
  订阅并**采样一条报文**，把 JSON 字段展开成 `topic#field.path` 点位（含嵌套
  对象与数组，数组按实际长度并受最大下标限制）；类型按值的形态建议
  boolean/string/Double。默认只扫描设备已订阅的 topic（这些点位扫出来就能采），
  也可选「全部 topic」经 `rosapi/topics` 列出。不依赖
  `/rosapi/message_details` —— 该服务在多个 ROS 2 版本上会崩溃并拖垮同一
  rosapi 节点的其它调用；采样走的是采集链路本身。
- **ROS 2 控制服务下发**：`ROS2.Bridge` 新增 `controlServices` 配置，把急停、
  模式切换、任务触发这类一次性命令映射为 ROS 2 Service 调用（请求-应答，
  可拿到服务明确的成功/拒绝，正好补足 `controlTopic` 只能 fire-and-forget
  发布状态帧的盲区）。每行一个服务，格式 `service|type|timeoutMs|args`
  （也接受对象数组，风格与 topics 一致）。点位地址 `service:/服务名` 表示
  无参数触发（写入值被忽略，适合 `std_srvs/Trigger`），
  `service:/服务名#参数路径` 表示按点位类型把值合并进 args 模板后整帧调用；
  同一次批量写指向同一服务只调用一次。服务明确拒绝（rosbridge
  `result=false` 或应答 `success=false`）逐点报 `WriteCodeRejected`，调用
  超时与断链属于链路级失败返回 error，调用方按整批状态未知处理。与
  `controlTopic` 相互独立，可单用或同时使用。

### Added

- **ROS 2 source timestamps**: every `ROS2.Bridge` topic accepts an optional
  `stampField` (default `header.stamp`, sixth field in the textarea line form).
  Message callbacks parse the header's `{sec, nanosec}` (also ROS 1
  `secs/nsecs`), convert it to Unix milliseconds and report it through
  `driver.ReadResult.TimestampMS`; when the field is missing or the time is
  unset, the plugin falls back to the message arrival time. The gateway
  collector maps it into `CollectedRecord.CollectedAt`, so time-series stores
  use the message's own time instead of the polling time. Non-standard messages
  can use a path such as `transforms[0].header.stamp`; set it to `none` to
  disable.
- **ROS 2 per-topic message size cap**: every topic accepts an optional
  `maxBytes` (seventh field in the textarea line form). A publish frame that
  exceeds the cap is dropped before decoding, with a rate-limited warning, so
  point clouds or images cannot repeatedly allocate large buffers and stall the
  single receive loop, which would otherwise delay other topics on the same
  connection. Unset or 0 means unlimited (still bounded by the 64MB WebSocket
  read limit).
- **ROS 2 event push**: `ROS2.Bridge` declares `Streaming: true` and implements
  `driver.Streamer`. The receive loop fans every message out to both the Read
  snapshot and the event stream: a full snapshot first, then per-topic deltas.
  A topic that goes silent beyond its freshness window emits `QualityBadStale`
  (repeated at the window cadence while it stays silent, so point-quality
  debouncing can accumulate) and returns to Good as soon as a new message
  arrives. The event queue is bounded and drops with a counter rather than
  blocking the rosbridge receive loop. The gateway skips periodic polling while
  the stream is healthy and falls back to Read when it ends.
- **ROS 2 per-topic freshness window**: topic lines accept an optional eighth
  field `staleMs` (also `{"staleMs":...}` in the object form), overriding the
  device-level window per topic: 0 disables the expiry check for that topic
  (the right setting for low-rate and latched/one-shot topics) and leaving it
  empty inherits the device default. Staleness no longer borrows
  `QualityBadComms` (which means "the device rejected a request in-band") and
  reports the new SDK code `QualityBadStale` (subcode 4: recoverable, back to
  Good on the next message).
- Adapts to SDK wire `APIVersion` 6 (SDK **v0.7.1**, which now combines source
  timestamps and event push): read replies gain `TimestampMS`, event push is
  implemented through `driver.Streamer` and keeps `APIVersion` unchanged, and
  plugins in this repository must be rebuilt with the new SDK.
- **ROS 2 device scan**: `ROS2.Bridge` declares `Discovery` (per-host unicast,
  9090/TCP by default). A target counts as a hit when `/rosapi/topics` answers
  over a fresh WebSocket, the same criterion as the connection test, so other
  WebSocket services on 9090 are not misidentified. The subscription config in
  the result is prefilled with every topic and type reported by rosapi, so a
  one-click device collects immediately. Only robots with rosbridge enabled are
  discoverable; DDS-only nodes are out of scope.
- **ROS 2 point scan**: `ROS2.Bridge` declares `PointDiscovery`. Each topic is
  temporarily subscribed and **one message is sampled**; its JSON fields are
  expanded into `topic#field.path` points (nested objects and arrays included,
  with arrays following the sampled length and a max-index cap). Types are
  suggested as boolean/string/Double from the value shape. The default scope is
  the topics already subscribed in the device config, which makes the listed
  points immediately collectable; all topics can be listed through
  `rosapi/topics` instead. It deliberately avoids `/rosapi/message_details`,
  which crashes on several ROS 2 versions and takes down other calls on the
  same rosapi node; sampling uses the collection path itself.
- **ROS 2 control services**: `ROS2.Bridge` gains a `controlServices` config
  that maps one-shot commands such as emergency stop, mode switching and task
  triggers to ROS 2 Service calls (request/response, with an explicit
  accepted/rejected answer from the service — exactly the blind spot of
  `controlTopic`, which can only fire-and-forget state frames). One service
  per line as `service|type|timeoutMs|args` (the object-array style used by
  topics is also accepted). A point address of `service:/name` is a
  no-argument trigger (the written value is ignored, suitable for
  `std_srvs/Trigger`), while `service:/name#arg.path` merges the point value
  into the args template by point type and sends the whole request once. All
  points targeting the same service in one batch write trigger exactly one
  call. An explicit service rejection (rosbridge `result=false` or a
  `success=false` response) is reported per point as `WriteCodeRejected`;
  call timeouts and disconnects are link-level failures that return an error,
  so the caller treats the whole batch as unknown. Independent of
  `controlTopic`; either or both can be configured.



## [0.6.2] - 2026-12-08

### 新增

- **IEC 60870-5-104 主站驱动（只读采集）**：新增 `IEC104` 协议插件
  （`iot-driver-iec104`，类型 scope `iec104`）。作为主站连接站端 2404 端口，
  完成 `STARTDT` 握手后发起总召唤（`C_IC_NA_1`，QOI=20），持续接收总召唤应答
  与自发/周期上送，按信息对象地址 IOA 维护快照供网关轮询。支持单点、双点、
  步位置、32 位位串、归一化、标度化、短浮点与累计量（BCR）及其 CP24/CP56
  时标变体；质量位按 IV→坏、NT/SB→不确定透传，双点中间态按不确定处理。
  点位地址填 IOA（十进制或 `0x` 十六进制），数据类型只决定输出形态（Kind）。
  站端只允许一个主站连接时，「测试连接」复用活连接发 `TESTFR`，不另开 TCP。
  声明设备扫描：逐主机完成 `STARTDT` 数据传送握手才判定为站端，并从站端主动
  上送的帧里被动识别公共地址 CA 与 CA 字节数，识别不到如实标注（按默认 CA=1
  建联、需现场核对）。声明点位扫描：对已建设备做一次总召唤，把应答里出现的
  信息对象（IOA）连同采样值和站端自报的类型列为候选清单；扫描复用采集连接，
  不另开连接、不下发命令。控制下发见下一条。

- **IEC104 控制下发**：`IEC104` 协议声明 `Writable: true` 并实现
  `driver.Writer`。支持单点命令（`C_SC_NA_1`）、双点命令（`C_DC_NA_1`）与
  归一化/标度化/短浮点设定值（`C_SE_NA/NB/NC_1`），逐点返回结果码；命令确认
  按 IOA + 类型 + S/E 位路由，确认超时与站端否定作为逐点失败上报，不升级为
  链路错误。新增扩展数据类型 `DoubleCommand` / `SetpointNormalized` /
  `SetpointScaled` / `SetpointFloat` 用于逐点选择命令类型，现有
  bool/int/float 保持默认映射。新增设备级配置 `commandMode`（`direct` 默认 /
  `select` 选择-执行）。IOA=0 保留给总召唤，控制方向拒绝写入。

### Added

- **IEC 60870-5-104 master driver (read-only collection)**: adds an `IEC104`
  protocol plugin (`iot-driver-iec104`, type scope `iec104`). It connects to the
  station's port 2404, performs the `STARTDT` handshake, sends a general
  interrogation (`C_IC_NA_1`, QOI=20), keeps receiving interrogation responses
  and spontaneous or cyclic data, and maintains a per-IOA snapshot for gateway
  polling. Supports single point, double point, step position, 32-bit bitstring,
  normalized, scaled, short floating point and integrated totals (BCR), plus
  their CP24/CP56 time-tagged variants. Quality flags map IV to bad and NT/SB to
  uncertain, and an indeterminate double point is uncertain. A point address is
  the IOA in decimal or `0x` hex, and the point data type only selects the output
  shape (Kind). When a station allows a single master, the connection test reuses
  the live session and sends `TESTFR` instead of opening a second TCP connection.
  Device discovery is declared: only hosts that complete the `STARTDT`
  data-transfer handshake are reported as stations, and the common address (CA)
  and CA size are identified passively from frames the station sends on its own;
  when they cannot be identified the result says so and the created device
  connects with the default CA of 1 and needs to be checked on site. Point
  discovery is declared as well: a general interrogation against an existing
  device lists the information objects (IOAs) that appear in the response, with
  their sampled values and the types reported by the station, as a candidate
  list. Scans reuse the collection connection, open no second connection and
  send no commands. Control writes are covered by the next entry.

- **IEC104 control writes**: the `IEC104` protocol now declares
  `Writable: true` and implements `driver.Writer` for single commands
  (`C_SC_NA_1`), double commands (`C_DC_NA_1`) and normalized / scaled /
  short-float setpoints (`C_SE_NA/NB/NC_1`), with per-point result codes.
  Command acknowledgements are routed by IOA, type and S/E bit; acknowledgement
  timeouts and negative confirmations are reported as per-point failures rather
  than link errors. New extended data types `DoubleCommand` /
  `SetpointNormalized` / `SetpointScaled` / `SetpointFloat` select the command
  type per point, while bool/int/float keep their default mappings. A new
  device-level `commandMode` (`direct` by default, `select` for
  select-before-operate) controls the S/E flow. IOA 0 is reserved for station
  interrogation and is rejected on the control path.

## [0.6.1] - 2026-11-25

### 新增

- FINS（UDP / TCP / Serial / HostLinkTCP）：点位级字节/字排列布局
  `ByteOrderLayout`，16/32/64 位数值与 BCD/LBCD/Date 支持；空串沿用设备级
  `byteOrder` / `wordOrder`。字符串、bool 与 8 位类型（以及任何位地址）没有
  点位级布局，只能跟随设备配置。读写共用同一份布局，布局参与 `RangeSig`，
  修改后区间计划缓存自动重算。
- 点位级排列表下沉到 `internal/layout`，Modbus 与 FINS 共用；64 位新增
  `DCBAHGFE`（每个 16 位字内交换字节，再交换相邻字对）。

### Added

- FINS (UDP / TCP / Serial / HostLinkTCP): point-level byte/word layout
  `ByteOrderLayout` for 16/32/64-bit numeric types plus BCD/LBCD/Date; an
  empty string keeps the device-level `byteOrder` / `wordOrder`. Strings,
  bool, 8-bit types and any bit address have no point-level layout and follow
  the device settings only. Reads and writes share the same layout, which is
  part of `RangeSig`, so changing it invalidates the range plan cache.
- The point-layout permutation table now lives in `internal/layout` and is
  shared by Modbus and FINS; 64-bit gains `DCBAHGFE` (swap bytes within each
  16-bit word, then swap adjacent word pairs).

## [0.6.0] - 2026-11-24

### 新增

- Modbus（TCP / RTU）：点位级字节/字排列布局 `ByteOrderLayout`（16 位
  `ABCD` / `BADC`，32 位 `ABCD` / `CDAB` / `BADC` / `DCBA`，64 位 `ABCDEFGH` /
  `CDABGHEF` / `BADCFEHG` / `HGFEDCBA` / `GHEFCDAB`），读写共用同一份；空串
  沿用设备级 `byteOrder` / `wordOrder`，存量点位行为不变。

### 修复

- S7：类型宽度超过地址声明宽度（如 `DB1.DBW0` 配 Float）被设备拒绝时，按声明
  宽度探读一次：读得通改判 `QualityBadParse`（「解析失败」），不再误报
  `QualityBadAddress`（「地址无效」）；读不通维持原判。探读只发生在已确认读不到
  的单点上。

### 变更

- 依赖 SDK **v0.6.0**。线协议 `APIVersion` 4 → 5，新旧插件不兼容：需同步升级
  网关并重编全部插件，新插件在旧网关上握手即被拒绝。

### Added

- Modbus (TCP / RTU): point-level byte/word layout `ByteOrderLayout` — 16-bit
  `ABCD` / `BADC`; 32-bit `ABCD` / `CDAB` / `BADC` / `DCBA`; 64-bit `ABCDEFGH` /
  `CDABGHEF` / `BADCFEHG` / `HGFEDCBA` / `GHEFCDAB`. Reads and writes share the
  same permutation; an empty string keeps the device-level `byteOrder` /
  `wordOrder`, so existing points behave as before.

### Fixed

- S7: when a data type is wider than the address suffix (e.g. `DB1.DBW0` as
  Float) and the device rejects the read, probe once at the declared width: a
  successful probe reclassifies the point as `QualityBadParse` ("parse
  failure") instead of the misleading `QualityBadAddress` ("invalid address");
  a failed probe keeps the old verdict. Only already-confirmed bad single
  points are probed.

### Changed

- Depends on SDK **v0.6.0**. Wire `APIVersion` goes 4 → 5; old and new plugins
  are incompatible — upgrade the gateway and rebuild every plugin, as a new
  plugin is rejected at handshake on an old gateway.

## [0.5.0] - 2026-11-20

### 修复

- **不同插件进程配到同一个物理口（issue #2 的终局修复）**：DL/T 645、FINS、
  三菱 MC 与 Modbus RTU 现在都声明 `SerialProxy` 并实现
  `driver.SerialTransportProvider`。网关判定同端口上的协议**全部**支持代理时，
  物理句柄改由网关主进程持有，插件经 `serial.*` RPC 收发字节、共用网关的跨进程
  总线锁；不再出现两个进程各持一个 fd、互相瓜分应答与打断 termios 的局面。
  Modbus RTU 的代理路径用自定义 `Transporter` 走字节流（CRC 校验仍由 goburrow
  的 Packager 完成）。旧网关、或同端口混有不支持代理的插件时保持直连，网关告警。
- **多台设备共用一个串口会互相打断（Linux 上表现为"只有一台表能采集"）**：
  DL/T 645、FINS（Host Link）、三菱 MC（4C Format5）与 Modbus RTU 的串口传输改为
  通过 SDK 的 `driversdk/serialbus` 按物理端口共享句柄与总线锁。此前每个会话各开
  一个句柄，同一个 tty 上两个读端会瓜分应答字节（日志里的「已收 7/9 字节」）、在
  select 竞争失败时拿到 EAGAIN（`resource temporarily unavailable`），且任一方
  `Close` 恢复 termios 都会打断另一方，最终表现为两台设备交替超时、串口反复
  「连接已关闭/已连接」。现在一个物理端口只有一个句柄，最后一个会话关闭时才关端口；
  端口名按 `driver.CanonicalSerialPort` 归一（Windows 大小写与 `\\.\`、Linux 软链）。
- 同一端口但波特率/数据位/停止位/校验位不同，现在报明确的配置错误，而不是悄悄再开
  一个句柄把上述问题原样复现（同一条总线上的设备必须参数一致）。
- 读超时不再判死共享句柄 —— 它只说明本次没有应答；只有真正的链路 I/O 错误才换新句柄，
  避免一台设备掉线把整条总线拖进反复重连。
- Modbus RTU 的 `IdleTimeout` 在共享句柄下禁用：它会静默关闭端口并恢复 termios，
  打断仍在收发其它从站的会话。「测试连接」的临时连接也改走同一张注册表，采集会话
  占着端口时直接共享，不再二次打开（Windows 的 `Access is denied`）。

### 变更

- 依赖 SDK **v0.5.0**（`driver.CanonicalSerialPort`、`driversdk/serialbus`、
  `driversdk/serialproxy` 与 `driver.SerialTransportProvider`）。
  线协议 `APIVersion` 保持 4，旧网关无需升级；插件需按新 SDK 重新编译。

- **Different plugin processes on one physical port** (the end-game fix for
  issue #2): DL/T 645, FINS, Mitsubishi MC and Modbus RTU now declare
  `SerialProxy` and implement `driver.SerialTransportProvider`. When every
  protocol on a port supports proxying, the gateway process owns the only
  physical handle and plugins exchange bytes over `serial.*` RPC, sharing the
  gateway's cross-process bus lock. Two processes can no longer hold one fd
  each and split answers or restore termios under one another. The Modbus RTU
  proxy path uses a custom `Transporter` over the byte stream (CRC verification
  still comes from goburrow's Packager). Old gateways, or a port that mixes in
  a plugin without proxy support, keep the direct path with a gateway warning.

### Fixed

- **Several devices sharing one serial port corrupted each other's traffic**
  (on Linux this showed up as "only one meter can be read"): the serial
  transports of DL/T 645, FINS (Host Link), Mitsubishi MC (4C Format5) and Modbus
  RTU now share one handle and one bus lock per physical port through the SDK's
  `driversdk/serialbus`. Previously every session opened its own handle, so two
  readers on the same tty split the answer bytes (the "received 7/9 bytes"
  fragments in the log), lost the select race with `EAGAIN` ("resource
  temporarily unavailable"), and either side's `Close` restored termios under
  the other — producing alternating timeouts and the "connection closed /
  connected" churn. There is now exactly one handle per port and it is closed
  only by the last session; port names are canonicalized with
  `driver.CanonicalSerialPort` (Windows case / `\\.\`, Linux symlinks).
- A different baud rate / data bits / stop bits / parity on the same port is now
  an explicit configuration error instead of silently opening a second handle
  and reproducing the same failure (devices on one bus must share parameters).
- Read timeouts no longer mark the shared handle dead — they only mean this
  request got no answer; only real link I/O errors force a new handle, so one
  offline device no longer drags the whole bus into reconnect churn.
- Modbus RTU's `IdleTimeout` is disabled for shared handles: it used to close
  the port (restoring termios) behind the back of sessions still talking to
  other slaves. The temporary connection used by "test connection" now goes
  through the same registry and shares an existing handle instead of opening a
  second one (`Access is denied` on Windows).

### Changed

- Depends on SDK **v0.5.0** (`driver.CanonicalSerialPort` and
  `driversdk/serialbus`). Wire `APIVersion` stays 4, so old gateways need no
  upgrade; plugins must be rebuilt against the new SDK.

## [0.4.1] - 2026-11-19

### 新增

- 新增 FANUC 机器人 EtherNet/IP（CIP 显式消息）驱动 `fanuc/`，协议名
  `FANUC.CIP`：支持 R-30iA / R-30iB / R-30iB Plus 的数值寄存器 R[]，
  整型走对象 0x6B、实型走 0x6C，读/写均支持。连接前用 ListIdentity 校验
  厂商号 591；地址级、通信级、解码级失败按点位降级，不拖垮整台设备；
  请求默认限流 10 次/秒，单轮预算 45s。
- 数值寄存器 R[] 增加块读（`Get_Attribute_All`，服务 0x01）：同一 class 下
  连续（间隙 ≤16）的点位合并成一次请求，单块默认 100 个、上限 124 个，
  设为 1 即关闭。首次块读用单点读交叉校验；设备拒绝、响应长度不符或数据
  错位时当场退回单读，并暂停该 class 的块读 5 分钟。相邻 100 点的帧数从
  100 降到 1。
- FANUC.CIP 新增局域网设备扫描：用 EtherNet/IP 标准的 ListIdentity
  （44818/UDP）发现网段内的 FANUC 机器人（厂商号 591），广播与逐主机两种
  目标都扫，型号与版本取自设备自述的身份信息；非 FANUC 的 EtherNet/IP
  设备不上报。部分控制器或现场网络不回应 UDP ListIdentity，扫不到不等于
  网段里没有设备。
- FANUC.CIP 新增点位扫描：按所选类型（Long / DWord / Float）扫描一段数值
  寄存器号，列出读得到的 R[n] 与当前值。连续有效区间用块读快速扫过，块读
  被拒或中间夹着另一类寄存器时二分降级到单点；首次块读会用单点读交叉校验，
  发现设备忽略起始号时改走单读。控制器不提供寄存器总数，范围由用户指定，
  产出的是候选清单；整型与实型是两个不同的对象，一次扫描只覆盖其中一类。
  超出预算时返回已完成的部分并把「未扫完」标出来。
- OPC.UA 新增控制下发：实现 `driver.Writer` 并声明 `Writable: true`，
  经 OPC UA Write 服务写 Variable 的 Value 属性。值按点位内部类型编码为
  对应的 Variant（bool / 整型 / 浮点 / string / byteString(hex) / datetime）；
  节点只读或当前用户无权限返回 `WriteCodeNotWritable`，类型或范围错误返回
  `WriteCodeBadValue`。Method 调用与数组写入暂不支持。
- P0 范围**不含**位置寄存器 PR/CURPOS、DI/DO/GI/GO 与字符串寄存器 SR。
  这些对象的载荷布局与 Assembly 实例需要真机核对后再开放。
- 线协议 `APIVersion` 保持 4；新增驱动只依赖既有接口，旧网关无需升级，
  插件需按当前 SDK（v0.4.0）重新编译。

### Added

- New FANUC robot EtherNet/IP (CIP explicit messaging) driver under `fanuc/`,
  protocol `FANUC.CIP`: reads and writes numeric registers R[] on R-30iA /
  R-30iB / R-30iB Plus, using object 0x6B for integers and 0x6C for reals.
  The driver verifies vendor ID 591 via ListIdentity before connecting and
  degrades address-, comms- and decode-level failures per point instead of
  failing the whole device. Requests are rate-limited to 10/s by default with
  a 45s read budget.
- Block reads for numeric registers R[] (`Get_Attribute_All`, service 0x01):
  contiguous points of the same class (gap ≤16) are merged into one request,
  100 registers per block by default (max 124; set 1 to disable). The first
  block read is cross-checked with single reads; on rejection, wrong length or
  shifted data the driver falls back to single reads immediately and pauses
  block reads for that class for 5 minutes. 100 adjacent points go from 100
  frames to 1.
- Device discovery for `FANUC.CIP`: uses the standard EtherNet/IP ListIdentity
  (44818/UDP) to find FANUC robots (vendor ID 591) on the subnet, scanning both
  broadcast and per-host targets. Model and version come from the device's
  self-reported identity; non-FANUC EtherNet/IP devices are not reported. Some
  controllers or site networks do not answer UDP ListIdentity, so an empty
  result does not prove there are no devices.
- Point discovery for `FANUC.CIP`: scans a range of numeric register numbers
  of the selected type (Long / DWord / Float) and lists the R[n] that can be
  read with their current values. Contiguous valid ranges are read in blocks;
  when a block is rejected or the range contains registers of the other type,
  the scan degrades to binary splits down to single reads. The first block
  read is cross-checked with single reads, and the scan switches to single
  reads if the controller ignores the start number. The controller does not
  expose a register count, so the range is user-specified and the result is a
  candidate list; integer and real registers are different objects, and one
  scan covers only one type. On timeout the completed part is returned with
  the scan marked incomplete.
- Control writes for `OPC.UA`: implements `driver.Writer` and declares
  `Writable: true`, writing a Variable's Value attribute through the OPC UA
  Write service. Values are encoded as the Variant matching the point's
  internal data type (bool / integer / float / string / byteString (hex) /
  datetime). Read-only nodes or insufficient user access return
  `WriteCodeNotWritable`; type or range errors return `WriteCodeBadValue`.
  Method calls and array writes are not supported yet.
- Out of P0 scope: position registers (PR/CURPOS), DI/DO/GI/GO and string
  registers (SR). Their payload layouts and Assembly instances need
  on-hardware verification first.
- Wire `APIVersion` stays 4; the new driver only uses existing interfaces, so
  no gateway upgrade is required. Rebuild plugins with the current SDK
  (v0.4.0).

## [0.4.0] - 2026-11-05

### 新增

- 全部声明扫描能力的协议补上 `Discovery.Transport`：Modbus TCP、S7、FINS/TCP、
  OPC UA、三菱 MC 声明 `tcp`；FINS/UDP、Omron CIP、Rockwell CIP 声明 `udp`。
  网关据此对 TCP 协议的单播目标先做一次短超时的 TCP 可达性预筛，大网段扫描
  从小时级降到分钟级。广播目标永远绕过预筛，CIP 的 ListIdentity 不受影响。
- 依赖 SDK `v0.4.0`（`driver.ProbeTransport` 随该版本引入）。

### 兼容性

- 线协议 `APIVersion` **保持 4**，本版本只新增可选的 describe 字段；旧网关忽略它，
  扫描行为不变。`Transport` 是**承诺**：声明 `tcp` 而实际探 UDP 会让预筛误判死。

### Added

- Every scan-capable protocol now declares `Discovery.Transport`: Modbus TCP,
  S7, FINS/TCP, OPC UA and Mitsubishi MC declare `tcp`; FINS/UDP, Omron CIP and
  Rockwell CIP declare `udp`. The gateway uses it to run a short-timeout TCP
  reachability prefilter for unicast targets of TCP protocols, cutting
  large-subnet scans from hours to minutes. Broadcast targets always bypass the
  prefilter, so CIP ListIdentity is unaffected.
- Requires SDK `v0.4.0` (which introduces `driver.ProbeTransport`).

### Compatibility

- Wire `APIVersion` **stays 4**; this release only adds an optional describe
  field. Old gateways ignore it and scanning behaves as before. `Transport` is a
  **promise**: declaring `tcp` for a probe that actually uses UDP makes the
  prefilter reject every target.

## [0.3.0] - 2026-10-31

### 新增

- 控制下发能力（`driver.Writer` / `Writable: true`）覆盖 Modbus 与第二阶段协议。
- Modbus（TCP / RTU）：线圈（0x）与保持寄存器（4x）可写，输入寄存器（3x）与
  离散输入（1x）仍为只读；支持 FC05/06/16，按现有 byteOrder/wordOrder 编码，
  uint8/int8 按字节序补齐。
- S7：DB / M / Q 区可写，I 输入区返回 `WriteCodeNotWritable`；位地址
  （`M0.3`、`DB1.DBX0.0`）采用读-改-写一个字节，其余类型按 S7 大端编码。
- 三菱 MC（TCP / Serial）：位设备 bool 走位单位批量写（nibble 打包，前一点在
  高半字节）；字设备走字单位写；字设备的 bool 点位读-改-写所在字；位设备的
  非 bool 类型按 16 位对齐做字访问。
- FINS（UDP / TCP / Serial / HostLinkTCP）：CIO / WR / HR / DM 区可写；带
  `.bit` 后缀的 bool 使用命令 0x0102 的位写入，其余按字写入并复用现有
  byteOrder/wordOrder 约定。
- Omron CIP：实现 0x4D Write Service for Variables，类型码按 W506 的
  CIP Common 表下发。
- Rockwell CIP：实现 0x4D Write Tag，按点位类型把值转换成对应宽度的 Go
  原始类型，支持数组元素与 `Tag.N` 位访问路径。
- 写结果逐点返回（`driver.WriteCodeXxx`），协议层否定应答不升级为整批错误；
  链路错误返回 error 并标记连接断开。批量写不是事务。

### 修复

- 修正 Omron CIP 的类型码表：此前 BOOL/SINT/USINT/UINT/UDINT/WORD/DWORD/
  REAL/LREAL/STRING 与 CIP Common 码存在错位，批量读会按错误长度切分响应；
  0x4D 写服务必须显式发送类型码，错位值会导致设备按错误类型解析数据。

### 限制

- S7 的 STRING / S5TIME / DATE / DATE_AND_TIME 尚无编码函数，写入返回
  `WriteCodeBadValue`；Omron CIP 与 Rockwell CIP 的 STRING 写入同样暂不支持。
- 控制下发仍要求网关 `control.enabled`、协议 `Writable` 与点位 `W` 权限
  三层同时满足；`APIVersion` 仍为 4。

### 依赖

- 需要 SDK v0.3.0（`driver.Writer` / `Protocol.Writable` / `MethodWrite`）。
  线协议 `APIVersion` 仍为 4。

### Added

- Control writes (`driver.Writer` / `Writable: true`) now cover Modbus and the
  phase-2 protocols.
- Modbus (TCP / RTU): coils (0x) and holding registers (4x) are writable; input
  registers (3x) and discrete inputs (1x) remain read-only. Supports FC05/06/16,
  using the existing byteOrder/wordOrder encoding; sub-register types (uint8/int8)
  are padded according to byte order.
- S7: DB / M / Q are writable and the I input area returns
  `WriteCodeNotWritable`. Bit addresses use a byte read-modify-write; other
  types use S7 big-endian encoding.
- Mitsubishi MC (TCP / Serial): bool points on bit devices use bit-unit batch
  writes (nibble packed, first point in the high nibble); word devices use
  word-unit writes; bool points on word devices read-modify-write the containing
  word; non-bool types on bit devices use 16-bit aligned word access.
- FINS (UDP / TCP / Serial / HostLinkTCP): CIO / WR / HR / DM are writable;
  `.bit` bool points use the bit form of command 0x0102, while word writes reuse
  the existing byteOrder/wordOrder conventions.
- Omron CIP: implements the 0x4D Write Service for Variables with type codes
  from the W506 CIP Common table.
- Rockwell CIP: implements 0x4D Write Tag, converting values to the exact Go
  type width for the point's data type; array elements and `Tag.N` bit paths are
  supported.
- Per-point write results (`driver.WriteCodeXxx`); protocol-level rejections do
  not fail the whole batch, while transport errors return an error and mark the
  link disconnected. Batched writes are not transactional.

### Fixed

- Corrected the Omron CIP type-code table. Several codes (BOOL/SINT/USINT/UINT/
  UDINT/WORD/DWORD/REAL/LREAL/STRING) were misaligned with CIP Common, which
  made batched-read response splitting use the wrong length; the 0x4D write
  service sends the type code explicitly, so a wrong code makes the device parse
  the payload as a different type.

### Limitations

- S7 STRING / S5TIME / DATE / DATE_AND_TIME have no encoder yet and return
  `WriteCodeBadValue`; STRING writes are also not supported for Omron CIP and
  Rockwell CIP.
- Control writes still require the gateway's `control.enabled`, protocol
  `Writable` and point `W` permission. `APIVersion` remains 4.

### Dependencies

- Requires SDK v0.3.0 (`driver.Writer` / `Protocol.Writable` / `MethodWrite`).
  Wire `APIVersion` remains 4.

## [0.2.0] - 2026-10-29

### 新增

- 全部 29 个动态表单（15 个协议配置、7 个局域网扫描、7 个点位扫描）改为数据驱动多语言：
  标题/提示/选项文案使用 `{{$t.key}}`，中文与英文译文存放在表单自带的
  `options.language` 里。表单在设计器里怎么改，都随数据一起切换，不依赖前端词典。
- 扫描能力声明的 `Title` / `Description` 新增可选 `TitleI18n` / `DescriptionI18n`
  （SDK v0.2.0），扫描页下拉与点位扫描弹窗的标题/说明可切换中英。
- 新增仓库级 `internal/formcheck` 测试：token 与译文双向完整、英文不含中文、
  协议表单不含会被迁移器切开的分号。

### Added

- All 29 dynamic forms (15 protocol config, 7 LAN discovery, 7 point discovery) are now
  data-driven multilingual: display text uses `{{$t.key}}` and the Chinese/English
  translations live in the form's own `options.language`. Form edits travel with the
  data, with no runtime dictionary in the gateway.
- Scan specs gained optional `TitleI18n` / `DescriptionI18n` (SDK v0.2.0), so the
  discovery dropdown and point-discovery dialog title/description switch language too.
- A repo-wide `internal/formcheck` test enforces token/translation symmetry, no CJK in
  English, and no semicolons in protocol forms (the migration splitter would break).

## [0.1.0] - 2026-10-25

### 新增

- 从网关仓库中拆出全部九个官方协议驱动：Modbus、西门子 S7、三菱 MC、欧姆龙 FINS、欧姆龙 CIP、罗克韦尔 CIP、OPC UA、ABB RWS、DL/T 645。
- 将驱动迁移到 Apache-2.0 授权的驱动 SDK（`github.com/Ellisata/iot-gateway-sdk`）。
- 测试改用 SDK testkit（`github.com/Ellisata/iot-gateway-sdk/testkit`）；parity goldens（一致性基准）保留在网关仓库。
- 插件 `Meta.Version` 改为构建时注入（`-X main.version=<tag>`），不再按驱动硬编码。
- 官方驱动仍为 AGPL-3.0-only；提供商业/OEM 授权。

### Added

- Extracted all nine official protocol drivers from the gateway repository:
  Modbus, Siemens S7, Mitsubishi MC, Omron FINS, Omron CIP, Rockwell CIP,
  OPC UA, ABB RWS, DL/T 645.
- Migrated the drivers to the Apache-2.0 driver SDK
  (`github.com/Ellisata/iot-gateway-sdk`).
- Tests use the SDK testkit (`github.com/Ellisata/iot-gateway-sdk/testkit`);
  the parity goldens live in the gateway repository.
- Plugin `Meta.Version` is injected at build time (`-X main.version=<tag>`)
  instead of being hard-coded per driver.
- Official drivers remain AGPL-3.0-only; commercial/OEM licensing is available.
