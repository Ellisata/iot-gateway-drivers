# iot-gateway 官方驱动

[English](README.en.md) | 简体中文

[iot-gateway](https://github.com/Ellisata/iot-gateway) 的官方进程外协议驱动。

每个目录对应一个插件二进制（`iot-driver-<name>`），使用[驱动 SDK](https://github.com/Ellisata/iot-gateway-sdk) 构建。

## 许可证

官方驱动采用 **AGPL-3.0-only** 授权。如需闭源分发，可获取商业/OEM 授权；参见 [CLA.md](CLA.md) 以及主项目的许可 FAQ。

驱动所依赖的 SDK 采用 **Apache-2.0**，位于独立仓库。第三方驱动可用任意许可证使用该 SDK；本仓库中的官方驱动仍保持 AGPL-3.0-only。

## 目录结构

| 目录 | 协议 |
|---|---|
| `modbus/` | ModBus.TCP / ModBus.RTU |
| `s7/` | Siemens.S7 |
| `mitsubishi/` | Mitsubishi.MC.TCP / .Serial |
| `fins/` | Omron.FINS.UDP / .TCP / .Serial / .HostLinkTCP |
| `omroncip/` | Omron.CIP |
| `rockwellcip/` | Rockwell.CIP |
| `fanuc/` | FANUC.CIP |
| `opcua/` | OPC.UA |
| `abb/` | ABB.RWS |
| `dlt645/` | DLT645.Serial / DLT645.TCP |
| `iec104/` | IEC104（IEC 60870-5-104 主站） |
| `ros2/` | ROS2.Bridge（ROS 2 rosbridge 订阅采集） |

> **控制下发**：Modbus、S7、三菱 MC、FINS、Omron CIP、Rockwell CIP、FANUC CIP、
> OPC UA、IEC104 与 ROS 2 均已实现 `driver.Writer` 并声明 `Writable: true`。网关侧还需打开
> `control.enabled`，且点位 `rw_permission` 含 `W` 才会真正下发。可写范围：
>
> - Modbus：线圈（0x）与保持寄存器（4x）；
> - S7：DB / M / Q 区（I 输入区只读），位地址采用读-改-写；
> - 三菱 MC：位设备与字设备；字设备的 bool 点位读-改-写所在字；
> - FINS：CIO / WR / HR / DM 区，支持位写入；
> - Omron CIP：0x4D Write Service for Variables；
> - Rockwell CIP：0x4D Write Tag（STRING 暂不支持）；
> - FANUC CIP：数值寄存器 R[]（整型 0x6B / 实型 0x6C）。位置寄存器
>   PR/CURPOS、I/O 与字符串寄存器尚不支持；
> - OPC UA：Variable 的 Value 属性（Write 服务）。值按点位内部类型编码为
>   对应的 OPC UA 类型（bool / 整型 / 浮点 / string / byteString(hex) /
>   datetime）；节点只读或当前用户无权限时返回 `WriteCodeNotWritable`。
>   Method 调用与数组写入暂不支持；
> - IEC104：单点命令（C_SC_NA_1）、双点命令（C_DC_NA_1）与归一化/标度化/
>   短浮点设定值（C_SE_NA/NB/NC_1）。点位数据类型决定命令类型：bool→单点、
>   int/float→标度化/短浮点设定值，扩展类型 DoubleCommand / SetpointNormalized /
>   SetpointScaled / SetpointFloat 用于逐点区分；站端要求先选择的设备把
>   `commandMode` 设为 `select`（先发 S/E=1，肯定确认后再发 S/E=0）；
> - ROS 2：`controlTopic` 把单点写入合并进控制帧模板后整帧发布（可配看门狗与
>   安全帧），或 `controlServices` 把一次性命令映射为 ROS 2 Service 调用
>   （`service:/名称[#参数路径]`，请求-应答，可拿到服务明确的成功或拒绝）；两者可
>   单用或同时使用。`actions` 配置 ROS 2 Action：写 `action:/名称#字段` 下发
>   goal（返回成功只代表 goal 被接受），读 `action:/名称#_state`
>   （ACCEPTED/EXECUTING/CANCELING/SUCCEEDED/CANCELED/ABORTED/TIMEOUT/UNKNOWN）、
>   `#_progress`、
>   `#_result`、`#_goal_id`、`#_elapsed_ms`、`#_error` 跟踪执行，写
>   `action:/名称#_cancel` 取消当前 goal。
>
> FANUC CIP 的数值寄存器支持块读（`Get_Attribute_All`）：默认 100 个/请求、
> 上限 124；设为 1 关闭。首次块读会用单点读交叉校验，设备拒绝或数据错位时
> 自动退回单读并暂停块读 5 分钟。
>
> ABB RWS 与 DL/T 645 目前只读。IEC104 的点位地址填信息对象地址 IOA（十进制或
> `0x` 十六进制）。读路径的数据类型只决定输出形态（布尔/整数/浮点等），实际解码
> 由站端下发的 ASDU 类型决定；链路由总召唤与自发/周期上送维持，`Read` 返回最近
> 值。控制方向按点位类型下发；IOA=0 保留给站级总召唤，不可写。

测试使用 SDK [`testkit`](https://github.com/Ellisata/iot-gateway-sdk/tree/main/testkit) 模块中的假 PLC 服务器；它们不在本仓库内。

## 构建

SDK 与 testkit 是普通的 Go module 依赖——无需在本地并排放置同级仓库：

```bash
go test ./...
```

`build.sh` 会针对网关的目标平台交叉编译所有驱动。插件必须与网关二进制的 GOOS/GOARCH（以及 GOARM）一致——架构不匹配的插件在运行期会被静默跳过——因此每个平台使用独立的输出目录：

```bash
./build.sh                      # 所有平台（默认）
./build.sh windows              # 仅 windows/amd64
./build.sh linux                # 仅 linux/amd64
./build.sh arm64                # 仅 linux/arm64
./build.sh arm32                # 仅 linux/arm（GOARM=7）
./build.sh native               # 当前平台 -> plugins/
./build.sh linux /tmp/plugins   # 单一平台 + 指定目录
```

在 Windows 上，`build.bat` 提供相同的目标与选项：

```bat
build.bat
build.bat windows
build.bat native
set VERSION=v0.2.0 & build.bat
```

| 目标 | 输出目录 |
|---|---|
| `linux`（amd64） | `plugins-linux/` |
| `arm64` | `plugins-linux-arm64/` |
| `arm32`（GOARM=7） | `plugins-linux-arm/` |
| `windows`（amd64） | `plugins-windows/` |
| `native` | `plugins/` |

`Meta.Version` 在构建时由最近的 git tag 注入；设置 `VERSION=v0.2.0` 可覆盖。`arm32` 固定为 GOARM=7；ARMv6/ARMv5 开发板（树莓派 1 / Zero 及更早型号）请使用 `GOARM=5 ./build.sh arm32`。

如需针对尚未发布的 SDK checkout 开发，可将 workspace 指向它：

```bash
go work use .
go work edit -replace github.com/Ellisata/iot-gateway-sdk=../iot-gateway-sdk
go work edit -replace github.com/Ellisata/iot-gateway-sdk/testkit=../iot-gateway-sdk/testkit
```

将对应平台目录的内容复制到网关的 `plugins/` 目录（与网关可执行文件同目录）。单个驱动也可手工构建——所需的 `-ldflags` 见「版本」一节。

## 新增驱动

1. 创建 `<name>/main.go`，实现 `driver.Driver` 并调用 `driversdk.Main(...)`。
2. 目录名必须与插件后缀一致（`iot-driver-<name>`），不要嵌套。
3. 若协议无需硬件即可测试，请向 SDK testkit 补充对应的假设备（`github.com/Ellisata/iot-gateway-sdk/testkit/fake`）。
4. 网关与插件通过 `driversdk.APIVersion` 进行版本配对；用不兼容的 SDK 构建的插件会在握手阶段被拒绝。

## 版本

本仓库独立打 tag（如 `v0.1.0`）。网关的每次发布都会固定一个驱动 tag，并打包与之匹配的插件二进制。生产环境不要混用随意搭配的网关版本与驱动版本。

**驱动版本号不参与运行时兼容判定**：决定插件能否加载的只有 `APIVersion`。当前驱动 v0.1.0 用 SDK v0.1.0 构建、`APIVersion = 4`，可加载于任何接受 `APIVersion == 4` 的网关。官方发行配对矩阵、插件兼容区间与 `APIVersion` 进位规则见[网关版本兼容性](https://github.com/Ellisata/iot-gateway/blob/main/docs/version-compatibility.md)。

插件上报的 `Meta.Version` 在构建时由 tag 注入。`build.sh` 会自动完成；手工构建单个驱动时：

```bash
go build -ldflags "-X main.version=$(git describe --tags --abbrev=0)" -o plugins/iot-driver-modbus ./modbus
```
