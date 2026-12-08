// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Edwin and iot-gateway contributors

package iec104

// ==================== 点位扫描（原生枚举） ====================
//
// 对一台**已存在的设备**做一次总召唤（C_IC_NA_1，QOI=20），把站端应答里
// 出现过的信息对象地址（IOA）列出来，并带上扫描时刻的采样值与**站端自报的
// 类型**（ASDU 类型标识）。
//
// 与 Modbus / S7 / FINS 的"扫一段地址范围，回答哪些地址读得到"不同，这里
// 不需要猜范围：IEC104 的总召唤本来就是站端把**它有的全部监测点**报上来，
// 形态更接近 DLT645 的数据标识字典与 Rockwell 的标签枚举（specs/point-discovery.md
// 里的"原生枚举"），且与 DLT645 一样**顺带有采样值** —— 读一遍既是列举手段，
// 也直接得到了值。
//
// 产出仍然是**候选清单，不是点位表**：
//   - 站端可能把部分点位配在总召唤之外（只做自发上送），它们不会出现在应答里；
//   - 驱动的 ASDU 解码表只覆盖监测方向（M_* 类型），保护事件、命令确认等
//     不会进缓存，自然也不会列出；
//   - 没列出来的 IOA 不等于站端没有 —— 可能只是这次没上送。
//
// **绝不另开连接**：IEC104 站端常常只允许一个主站连接，扫描复用的是采集引擎
// 持有的活连接（找不回来时由网关走临时实例路径，与 Ping 同构）。扫描也不发
// 任何控制/命令帧，只做总召唤。
//
// **不占会话锁等待**：总召唤最长可能等到网关预算（约 7s）。这段等待放在
// client 内部（collectForScan），只借 client 自己的锁，Session.Do 里只做
// "取出活连接"这一个瞬时动作 —— 否则持会话锁等 7s 会把该设备的采集整个卡住
// （driversdk.FindPointsRequest.Session 注释里那条"必须尽快返回"）。

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/Ellisata/iot-gateway-sdk/driver"
)

// 点位扫描的规模与预算。
const (
	// pointScanMaxPoints 单次扫描最多返回多少个点位。
	//
	// 上限存在的意义是**事故半径**而不是性能：应答帧要走 pluginwire 写帧锁，
	// 而那份锁是该插件进程上所有协议共用的。2000 个点位（每个一行、几十字节）
	// 是几十 KB 的量级，一次能过管道。与 PointDiscovery().MaxPoints 必须一致。
	pointScanMaxPoints = 2000

	// pointScanZeroNote 值为 0 的点位带的说明（与仓库其它插件同一条约定：
	// 插件侧不过滤零值，"显示 0 值"是前端的开关）。
	pointScanZeroNote = "当前值为 0"
)

// pointScanForm 点位扫描的参数表单。
//
// **刻意是空的**：扫什么完全由站端的总召唤应答决定，没有任何旋钮可调。
// 与其塞一个没有意义的输入框（用户会以为调了有用），不如不给。
// form-create 渲染一张空表单是合法的，前端的结果区照常显示。
const pointScanForm = `{
  "rule": [],
  "options": {
    "form":{"inline":false,"hideRequiredAsterisk":false,"labelPosition":"right","size":"default","labelWidth":"125px"},
    "resetBtn":{"show":false,"innerText":"重置"},
    "submitBtn":{"show":false,"innerText":"提交"}
  }
}`

// PointDiscovery 返回 IEC104 的点位扫描能力声明，供 main.go 填进 Meta.Protocols。
//
// Description 是用户理解这个功能性质的**主要来源**（常驻显示在弹窗顶部），
// 所以"候选清单"与"未扫完"两条必须写在里面。
func PointDiscovery() *driver.PointDiscoverySpec {
	return &driver.PointDiscoverySpec{
		Title: "扫描 IEC104 信息对象",
		Description: "对这台站端做一次总召唤，把应答里出现过的信息对象地址（IOA）列出来，" +
			"并带上当前值与站端自报的类型。" +
			"**这是站端主动上报的点位清单，比按地址段猜测可靠**，但它仍是候选清单而非点位表：" +
			"没配进总召唤组的点位、以及保护事件等非监测数据不会出现在结果里；" +
			"点位很多的大站在网关预算（约 7 秒）内扫不完，会带着「未扫完」返回已完成的部分。" +
			"同一地址同时出现在多种 ASDU 类型下时（个别模拟器会这样），按单点/测量值等标量类型优先列出；" +
			"点位建成后按配置的类型读取对应那一类。" +
			"扫描复用采集连接，不另开连接，也不下发任何命令",
		TitleI18n: map[string]string{
			"en": "Scan IEC104 information objects",
		},
		DescriptionI18n: map[string]string{
			"en": "Runs one general interrogation against this station and lists the information object addresses (IOAs) that appear in the response, with their current values and the types reported by the station. This is the point list the station itself reports, which is more reliable than probing address ranges, but it is still a candidate list rather than a point table: points not configured in the interrogation groups and non-monitoring data such as protection events do not appear. Large stations can exceed the gateway budget (about 7 seconds) and return the completed part marked as incomplete. When the same address appears under several ASDU types (as some simulators do), scalar types such as single points and measured values are listed first; once a point is created it reads the category matching its configured type. The scan reuses the collection connection, opens no second connection and sends no commands",
		},
		FormJSON: json.RawMessage(pointScanForm),
		// "Float" 是 TypeMap 的键（通用类型名）—— 写成内部裸名 "float" 会被
		// Meta.Validate 拒掉。它只是下拉兜底初值：本 finder 产出的每一行都自带
		// CommonDataType（站端 ASDU 类型映射而来），只有那一项为空时前端才用到这里。
		DefaultCommonDataType: driver.TypeFloat,
		// 20000ms 是留给"大站总召唤"的空间，但注意**网关侧还会把它钳到约 7000ms**
		// （pluginhost 的 pointScanGatewayBudgetCapMs，因为这条链路是同步 HTTP，
		// 超时会拖住网关停机）。实际生效的总是被钳过的那一个。
		MaxBudgetMs: 20000,
		MaxPoints:   pointScanMaxPoints,
	}
}

// SessionAccess 与 driversdk.SessionAccess 同形，但**刻意本地声明而不 import
// driversdk**：与 s7/probe.go 收原始参数、rockwellcip 本地声明同一条取舍 ——
// 协议实现只依赖 driver 这一份契约，本包因此能脱离插件进程单独测试。
type SessionAccess interface {
	Do(fn func(drv driver.Driver) error) error
}

// ScanPoints 列举一台已存在的 IEC104 设备上的信息对象。
//
// deadline 是网关给的**绝对**截止时刻（= 调用时刻 + 被钳过的预算）。总召唤
// 没在这个时刻前结束时，返回已完成的部分并置 Incomplete，不返回 error ——
// 契约要求超预算带部分结果正常返回。
func ScanPoints(sess SessionAccess, options json.RawMessage, deadline time.Time) (*driver.PointScanResult, error) {
	if err := parsePointScanOptions(options); err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, errors.New("iec104: 没有可用的采集会话，无法扫描")
	}
	started := time.Now()

	// 只借 Do 取一次活连接：fn 里不该做任何网络等待（见文件头的"不占会话锁等待"）。
	// 取出 client 之后在会话锁之外使用它是安全的 —— client 的读取协程、采集侧
	// Read、TestFR 都并发使用同一份结构，内部靠 stateMu/writeMu 同步；重连时
	// Connect 会 Close 旧 client，本函数随后的等待会被 stopCh 立刻唤醒。
	var c *client
	err := sess.Do(func(drv driver.Driver) error {
		d, ok := drv.(*iec104Driver)
		if !ok {
			return fmt.Errorf("iec104: 不支持的驱动类型 %T", drv)
		}
		d.mu.RLock()
		cl := d.client
		d.mu.RUnlock()
		if cl == nil || !cl.IsConnected() {
			return errors.New("iec104: 设备未连接，无法扫描")
		}
		c = cl
		return nil
	})
	if err != nil {
		return nil, err
	}

	snap, incomplete, rejected := c.collectForScan(deadline)

	// 站端拒绝了总召唤且此前一个自发点都没有 —— 这次扫描根本无从进行，报错比
	// 返回空清单好：空清单会被读成"站端没有点位"，而真正的原因是 CA 配错或
	// 站端不支持总召唤。缓存里已有自发点时照常返回（那些点位是真实存在的）。
	if rejected && len(snap) == 0 {
		return nil, errors.New("iec104: 站端不支持或拒绝了总召唤（COT=44..47 或 P/N=1），" +
			"没有可列举的点位 —— 请检查公共地址 CA 与站端配置")
	}
	// 链路在扫描过程中断了：有部分结果就带上（Incomplete 已置位），空结果报错。
	if len(snap) == 0 && !c.IsConnected() && c.Err() != nil {
		return nil, fmt.Errorf("iec104: 扫描过程中连接中断: %w", c.Err())
	}

	return buildScanResult(snap, started, incomplete), nil
}

// parsePointScanOptions 校验扫描选项。
//
// 本协议没有任何可调参数，所以合法的选项只有"空"与"空对象"。但**坏 JSON 仍然
// 报错**而不是静默忽略：那说明选项在传输途中被改坏了，悄悄继续会让这类问题
// 永远查不出来。
func parsePointScanOptions(options json.RawMessage) error {
	if len(options) == 0 {
		return nil
	}
	var probe map[string]any
	if err := json.Unmarshal(options, &probe); err != nil {
		return fmt.Errorf("解析扫描选项失败: %w", err)
	}
	return nil
}

// buildScanResult 把快照映射成点位清单。
//
// 计数的语义按"原生枚举 + 采样值"这一形态定义（与 DLT645 一致而与 S7/Modbus
// 的"扫一段范围"不同）：
//
//	Scanned    本次知道的全部信息对象数（截断时只算处理过的）
//	Readable   已列出的（= 能映射出类型的）
//	Unreadable 跳过的：ASDU 类型映射不出通用类型（当前解码表全覆盖，理论上为 0，
//	           保留字段是为了不变式 Readable + Unreadable == Scanned 与未来扩展）
//
// 结果级 AssumedCommonDataType **非空**，这是与 Rockwell 的有意区别：这里每行
// 都带着采样值，前端需要"显示 0 值"开关与零值统计；而逐点的真实类型在各行的
// CommonDataType 里。语义沿用 DLT645 对这条跨端约定的用法（它是"本次结果确实
// 带采样值"的载体，不是"为了保证能读而假设的类型"）—— 见 driver/pointDiscovery.go
// 与 dlt645drv/pointscan.go 的同一段论证。
//
// **一个 IOA 只列一行**：标准站端 IOA 唯一；模拟器/演示站端把同一 IOA 同时放进
// 多种类型时，按 typePreference 选一个代表类型列出（单点优先于位串等），避免
// 后到的全 0 位串把单点的 1 盖掉。用户按这一行的建议类型改建的点位，Read 会
// 从对应类型取值（见 client.pickEntry）。
func buildScanResult(snap map[uint32]map[byte]cacheEntry, started time.Time, incomplete bool) *driver.PointScanResult {
	ioas := make([]uint32, 0, len(snap))
	for ioa := range snap {
		ioas = append(ioas, ioa)
	}
	// 按 IOA 升序输出：map 遍历顺序随机，而前端的分页与"达到上限截断"都以
	// 列表顺序为准 —— 顺序漂移会让同一个上限每次截掉不同的点位。
	sort.Slice(ioas, func(i, j int) bool { return ioas[i] < ioas[j] })

	res := &driver.PointScanResult{
		Points:                make([]driver.DiscoveredPoint, 0, len(ioas)),
		AssumedCommonDataType: driver.TypeFloat,
		Incomplete:            incomplete,
	}

	for _, ioa := range ioas {
		// 先判截断再计数：触顶之后那些根本没处理的 IOA 不该进 Scanned，
		// 否则 Readable + Unreadable == Scanned 这条不变式当场就破了。
		if len(res.Points) >= pointScanMaxPoints {
			res.Truncated = true
			break
		}
		res.Scanned++

		// 选代表类型：优先标量/测量类（typePreference），而不是最后到达的类型。
		e, typeID, ok := pickEntry(snap[ioa], "")
		if !ok {
			res.Unreadable++
			continue
		}
		common := commonTypeOfScanType(typeID)
		if common == "" {
			res.Unreadable++
			logDebug("pointscan: 跳过 IOA %d（ASDU 类型没有对应的通用类型）", ioa)
			continue
		}

		// 产出的地址必须能被 ParseIOA 反解回同一个 IOA（SDK 的硬度契约）：
		// 解析不出来的地址一旦建成点位就**永远没有值**（只报地址无效）。
		// 当前 cache 里的 IOA 都是 24 位，十进制写法必然可解析；这条判是边界
		// 防御 —— 地址语法将来收紧时，扫描会如实把对象计入「未列出」而不是
		// 交给用户一个注定无效的地址（这里此前就漏掉了 IOA 0）。
		name := strconv.FormatUint(uint64(ioa), 10)
		if _, ok := ParseIOA(name); !ok {
			res.Unreadable++
			logDebug("pointscan: 跳过 IOA %d（生成的地址 %q 不被 ParseIOA 接受）", ioa, name)
			continue
		}
		res.Readable++

		p := driver.DiscoveredPoint{
			Name:           name,
			CommonDataType: common,
		}
		if isZeroValue(e.val) {
			// 与仓库其它插件一致：零值点位只给 note、不给 value，前端据此实现
			// "显示 0 值"开关（插件侧刻意不过滤）。
			p.Note = pointScanZeroNote
		} else {
			p.Value = scanValueString(e.val, common)
		}
		res.Points = append(res.Points, p)
	}

	res.ElapsedMs = int(time.Since(started).Milliseconds())
	return res
}

// isZeroValue 值的自然形态是否为 0（零值说明的判据）。
func isZeroValue(v value) bool {
	switch v.kind {
	case "bool":
		return !v.b
	case "int":
		return v.i == 0
	case "uint":
		return v.u == 0
	case "float":
		return v.f == 0
	}
	return false
}

// scanValueString 按点位将要采用的通用类型渲染采样值。
//
// 用"建成点位后的类型"而不是值的自然形态渲染，是为了让扫描结果与采集结果一致：
// 双点信息推荐 Boolean 时显示 0/1（而不是 DPI 的 0..3），用户勾选后看到的值不会
// 变样。映射不回来时回退自然形态（理论走不到，common 已由同一个映射表产出）。
func scanValueString(v value, common string) string {
	internal, ok := LookupCommonType(common)
	if !ok {
		return formatNatural(v)
	}
	return formatValue(v, internal)
}

// commonTypeOfScanType 把上送该 IOA 的 ASDU 类型标识映射成**通用类型名**
// （TypeMap 的键，供前端初始化该行的类型下拉）。
//
// 映射只依据站端报的类型，不按值猜 —— 模拟量恒为 0/1 时按值猜会得到 bool，
// 而这种错误只在时序库里表现为"字段类型变了"，比 panic 更难发现
// （同 driver/pointDiscovery.go 对 DefaultCommonDataType 的论证）。
//
//   - 单点（M_SP）→ Boolean；双点（M_DP）→ Boolean（建成点位后按 DPI==2 为合，
//     与采集侧 formatBool 的双点语义一致）；
//   - 步位置（M_ST）→ Short；标度化测量值（M_ME_NB）→ Short；
//   - 归一化测量值（M_ME_NA / M_ME_ND）→ Float（解码即换算成 -1..1 的浮点）；
//   - 短浮点（M_ME_NC）→ Float；
//   - 32 位位串（M_BO）与累计量（M_IT）→ DWord；打包的带变化信息（M_PS）→ Word。
func commonTypeOfScanType(typeID byte) string {
	switch typeID {
	case typeMSPNA1, typeMSPTA1, typeMSPTB1,
		typeMDPNA1, typeMDPTA1, typeMDPTB1:
		return driver.TypeBoolean
	case typeMSTNA1, typeMSTTA1, typeMSTTB1,
		typeMMENB1, typeMMETB1, typeMMETE1:
		return driver.TypeShort
	case typeMMENA1, typeMMETA1, typeMMETD1,
		typeMMENC1, typeMMETC1, typeMMETF1,
		typeMMEND1:
		return driver.TypeFloat
	case typeMBONA1, typeMBOTA1, typeMBOTB1,
		typeMITNA1, typeMITTA1, typeMITTB1:
		return driver.TypeDWord
	case typeMPSNA1:
		return driver.TypeWord
	default:
		return ""
	}
}
