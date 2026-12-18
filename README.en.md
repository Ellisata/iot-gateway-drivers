# iot-gateway official drivers

[简体中文](README.md) | English

Official out-of-process protocol drivers for
[iot-gateway](https://github.com/Ellisata/iot-gateway).

Each directory is one plugin binary (`iot-driver-<name>`), built with the
[driver SDK](https://github.com/Ellisata/iot-gateway-sdk).

## License

The official drivers are licensed under **AGPL-3.0-only**. A commercial/OEM
license is available for closed-source distribution; see [CLA.md](CLA.md) and
the main project's licensing FAQ.

The SDK they depend on is **Apache-2.0** and lives in a separate repository.
Third-party drivers can use the SDK with any license; these official drivers
remain AGPL-3.0.

## Layout

| Directory | Protocols |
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
| `iec104/` | IEC104 (IEC 60870-5-104 master) |
| `ros2/` | ROS2.Bridge (ROS 2 rosbridge subscription) |

> **Control writes**: Modbus, S7, Mitsubishi MC, FINS, Omron CIP, Rockwell CIP,
> FANUC CIP, OPC UA, IEC104 and ROS 2 implement `driver.Writer` and declare `Writable: true`. The
> gateway must also enable `control.enabled`, and the point must have `W` in
> `rw_permission`. Writable areas:
>
> - Modbus: coils (0x) and holding registers (4x);
> - S7: DB / M / Q (the I input area is read-only); bit addresses use read-modify-write;
> - Mitsubishi MC: bit and word devices; bool points on word devices read-modify-write
>   the containing word;
> - FINS: CIO / WR / HR / DM, including bit writes;
> - Omron CIP: 0x4D Write Service for Variables;
> - Rockwell CIP: 0x4D Write Tag (STRING is not supported yet);
> - FANUC CIP: numeric registers R[] (integer 0x6B / real 0x6C). Position registers
>   (PR/CURPOS), I/O and string registers are not supported yet;
> - OPC UA: the Value attribute of a Variable (Write service). Values are encoded
>   as the OPC UA type matching the point's internal data type (bool / integer /
>   float / string / byteString (hex) / datetime); read-only nodes or insufficient
>   user access return `WriteCodeNotWritable`. Method calls and array writes are
>   not supported yet;
> - IEC104: single commands (C_SC_NA_1), double commands (C_DC_NA_1) and
>   normalized / scaled / short-float setpoints (C_SE_NA/NB/NC_1). The point data
>   type selects the command type: bool→single, int/float→scaled/short-float
>   setpoint; the extended types DoubleCommand / SetpointNormalized /
>   SetpointScaled / SetpointFloat distinguish them per point. Set
>   `commandMode=select` for stations that require select-before-operate (S/E=1
>   first, then S/E=0 after a positive acknowledgement);
> - ROS 2: `controlTopic` merges single point writes into the control frame
>   template and publishes the whole frame (with an optional watchdog and safe
>   frame), or `controlServices` maps one-shot commands to ROS 2 Service calls
>   (`service:/name[#arg.path]`, request/response with an explicit accept or
>   reject); either can be used alone or together. `actions` configures ROS 2
>   Actions: write `action:/name#field` to send a goal (a successful write only
>   means the goal was accepted), read `action:/name#_state`
>   (ACCEPTED/EXECUTING/CANCELING/SUCCEEDED/CANCELED/ABORTED/TIMEOUT/UNKNOWN),
>   `#_progress`,
>   `#_result`, `#_goal_id`, `#_elapsed_ms` and `#_error` to track execution,
>   and write `action:/name#_cancel` to cancel the current goal.
>
> FANUC CIP supports block reads of numeric registers (`Get_Attribute_All`):
> 100 registers per request by default, max 124; set 1 to disable. The first
> block read is cross-checked with single reads; on rejection or shifted data
> the driver falls back to single reads and pauses block reads for 5 minutes.
>
> ABB RWS and DL/T 645 remain read-only. An IEC104 point address is the
> information object address (IOA) in decimal or `0x` hex. On the read path the
> point data type only selects the output shape (bool / integer / float), while
> the actual decoding follows the ASDU type sent by the station. The link is
> maintained by general interrogation plus spontaneous or cyclic data, so `Read`
> returns the most recent value. Control writes use the point type to pick the
> command; IOA=0 is reserved for station interrogation and is not writable.

Tests use the fake PLC servers from the SDK's
[`testkit`](https://github.com/Ellisata/iot-gateway-sdk/tree/main/testkit)
module; they are not part of this repository.

## Build

The SDK and testkit are ordinary Go module dependencies — no sibling checkout
is needed:

```bash
go test ./...
```

`build.sh` cross-compiles every driver for the gateway's target platforms.
Plugins must match the gateway binary's GOOS/GOARCH (and GOARM) — a mismatched
plugin is silently skipped at runtime — so each platform gets its own output
directory:

```bash
./build.sh                      # all platforms (default)
./build.sh windows              # windows/amd64 only
./build.sh linux                # linux/amd64 only
./build.sh arm64                # linux/arm64 only
./build.sh arm32                # linux/arm (GOARM=7) only
./build.sh native               # current platform -> plugins/
./build.sh linux /tmp/plugins   # single platform, explicit directory
```

On Windows, `build.bat` provides the same targets and options:

```bat
build.bat
build.bat windows
build.bat native
set VERSION=v0.2.0 & build.bat
```

| Target | Output directory |
|---|---|
| `linux` (amd64) | `plugins-linux/` |
| `arm64` | `plugins-linux-arm64/` |
| `arm32` (GOARM=7) | `plugins-linux-arm/` |
| `windows` (amd64) | `plugins-windows/` |
| `native` | `plugins/` |

`Meta.Version` is injected from the latest git tag; set `VERSION=v0.2.0` to
override it. `arm32` is pinned to GOARM=7; for ARMv6/ARMv5 boards (Raspberry Pi
1 / Zero and older) use `GOARM=5 ./build.sh arm32`.

To develop against an unreleased SDK checkout, point a workspace at it:

```bash
go work use .
go work edit -replace github.com/Ellisata/iot-gateway-sdk=../iot-gateway-sdk
go work edit -replace github.com/Ellisata/iot-gateway-sdk/testkit=../iot-gateway-sdk/testkit
```

Copy the matching directory's contents into the gateway's `plugins/` directory
(same directory as the gateway executable). A single driver can also be built
by hand — see the versioning section for the `-ldflags` needed.

## Adding a driver

1. Create `<name>/main.go` implementing `driver.Driver` and call
   `driversdk.Main(...)`.
2. Keep the directory name equal to the plugin suffix
   (`iot-driver-<name>`), with no nesting.
3. Add a fake device to the SDK testkit
   (`github.com/Ellisata/iot-gateway-sdk/testkit/fake`) if the protocol can be
   tested without hardware.
4. The gateway and plugins are version-paired by `driversdk.APIVersion`; a
   plugin built against an incompatible SDK is rejected at handshake time.

## Versioning

This repository is tagged independently (e.g. `v0.1.0`). The gateway release
pins a driver tag and packages the matching plugin binaries. Do not mix
arbitrary gateway and driver versions in production.

**The driver version does not participate in the runtime compatibility
decision** — only `APIVersion` does. Drivers v0.1.0 are built with SDK v0.1.0
and `APIVersion = 4`, so they load in any gateway that accepts
`APIVersion == 4`. The official pairing matrix, plugin compatibility range and
`APIVersion` bump rules are in
[Gateway version compatibility](https://github.com/Ellisata/iot-gateway/blob/main/docs/version-compatibility.md).

The `Meta.Version` a plugin reports is injected at build time from the tag.
`build.sh` does this automatically; for a manual single-driver build:

```bash
go build -ldflags "-X main.version=$(git describe --tags --abbrev=0)" -o plugins/iot-driver-modbus ./modbus
```
