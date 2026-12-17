package assetclass

import "strings"

// asset_spec.go —— 资产规格（AssetSpec）的**单点真源**（§POSITION-LAYER B1，2026-12-02）。
//
// 为什么要有这一层
//   在持仓层独立成层之前，"这是什么资产、一手多少股、几个点算涨停、当天买能不能当天卖"
//   这四件事散在四处：`ordbudget.DefaultLot`（手数）、`data.limitUpWidePrefixes/BsePrefixes`
//   （板宽前缀）、`risk.checkT1Sellable`（T+1）、载体 `local_executor._lot_of`（又一份手数/板宽）。
//   加一路新资产（黄金 ETF、未来的跨境 ETF / 港股）时每一处都要改，漏一处就是"看起来支持了、
//   下单被柜台废单"。本文件把**描述**收成一份，判定逻辑仍留在原处（B10 才把 T+1 转调过来）。
//
// 边界（刻意不做的事）
//   - 这里一个业务判定都不搬：手数表、板宽前缀、涨跌停幅度是**描述**，`LimitUpPct` 才是判定。
//     为了避免第二本账，`data.LimitUpPct` 现在转调本文件的 `LimitPct`（值逐一相等）。
//   - 本包仍是叶子包：只 import 标准库，不 import data/risk/engine。
//   - `SpecOf` 目前只被测试与新包 `internal/book` 使用；决策链一个字都没接（B1 的硬验收是
//     "给定 (code, price) ⇒ 手数/板宽/可卖 与改动前逐一相等"，见 §288 ②）。

// 资产类别（`real_positions.asset_class` 的取值集合）。
const (
	// ClassAShare A 股（含场内基金按 A 股口径交易的部分）。
	ClassAShare = "a_share"
	// ClassGoldETF 黄金相关 ETF（实物金 + 黄金股两类，靠 GoldETFKind 再分）。
	ClassGoldETF = "gold_etf"
)

// 板块类别（板宽 / 涨跌停档位的判别结果）。
const (
	// BoardMain 主板（10% 档）。
	BoardMain = "main"
	// BoardWide 双创（创业板 30 / 科创板 68，20% 档）。
	BoardWide = "wide"
	// BoardBSE 北交所（4/8/92，30% 档）。
	BoardBSE = "bse"
)

// STMarker ST/*ST 的认法（名称含该字样）。仅用于 ST 禁 T / 禁买等非板宽政策；
// 2026-07-06 起 ST 板宽与同板块普通股一致，不参与板宽计算。载体侧同名常量由此派生。
const STMarker = "ST"

// 规格常量：手数、最小价变动、三档涨跌停幅度（ST 与同板块普通股同档）。
//
// 为什么幅度也放在这里而不是留在 `data.LimitUpPct`：B1 要求"单点化"，
// 而涨跌停幅度是**资产描述**（同一只票在任何策略里都是 20%），不是某条策略的参数。
// `data.LimitUpPct` 保留函数名与调用点（paper/engine/btreplay/dragon 都吃它），
// 函数体转调本文件 —— 判据仍只有一处，行为逐位不变。
const (
	// AShareLot A 股一手股数（原 `ordbudget.DefaultLot`，现在那里转调本常量）。
	AShareLot = 100
	// ASharePriceTick 个股最小价变动（元）。
	ASharePriceTick = 0.01
	// ETFPriceTick 场内基金最小价变动（元）。
	ETFPriceTick = 0.001
	// LimitPctMain 主板涨停幅度（%，含 0.1 的保守余量口径与改前一致）。
	LimitPctMain = 9.9
	// LimitPctWide 双创涨停幅度（%）。
	LimitPctWide = 19.9
	// LimitPctBSE 北交所涨停幅度（%）。
	LimitPctBSE = 29.9
)

// wideBoardPrefixes 双创前缀（20% 档）。**全系统唯一一份写法表**。
var wideBoardPrefixes = []string{"30", "68"}

// bseBoardPrefixes 北交所前缀（30% 档）。同样只此一份。
var bseBoardPrefixes = []string{"4", "8", "92"}

// WideBoardPrefixes 返回双创前缀副本（导出给 derive 链与载体，调用方不得修改包内表）。
func WideBoardPrefixes() []string { return append([]string(nil), wideBoardPrefixes...) }

// BSEBoardPrefixes 返回北交所前缀副本。
func BSEBoardPrefixes() []string { return append([]string(nil), bseBoardPrefixes...) }

// hasAnyPrefix 前缀判定。表里 1 位与 2 位前缀混排，必须用 HasPrefix 而不是切片比较，
// 否则 "920001" 这类 6 位码会在切片方向错档（§TP-LADDER 施工期踩过）。
func hasAnyPrefix(head string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(head, p) {
			return true
		}
	}
	return false
}

// BoardKindOf 返回板块类别：wide / bse / main。ST 不是板块，不进这一档。
func BoardKindOf(code string) string {
	head := NormalizeBareCode(code)
	switch {
	case hasAnyPrefix(head, wideBoardPrefixes):
		return BoardWide
	case hasAnyPrefix(head, bseBoardPrefixes):
		return BoardBSE
	}
	return BoardMain
}

// LimitPct 返回该代码对应的默认涨停幅度（%）：双创→19.9、北交所→29.9、主板→9.9。
// 2026-07-06 起沪深主板 ST/*ST 涨跌幅限制由 5% 调为 10%（与主板普通股一致），
// 双创 ST 20%、北交 ST 30%，所以 ST 不再有独立板宽档，也不看名称（name 保留签名兼容）。
// 当日权威 `stk_limit`/盒内 instrument 价仍可提供更精确板价；调用方对 <=0 保持防御性 fail-closed。
//
// 这是 `data.LimitUpPct` 的**唯一实现**（那边转调本函数）。
func LimitPct(code, name string) float64 {
	switch BoardKindOf(code) {
	case BoardWide:
		return LimitPctWide
	case BoardBSE:
		return LimitPctBSE
	}
	return LimitPctMain
}

// AssetSpec 一路资产的**描述**（不含任何持有量、成本、预算）。
//
// 字段语义：
//   - Class      资产类别（ClassAShare / ClassGoldETF）
//   - BoardKind  板块类别（BoardMain / BoardWide / BoardBSE）
//   - LotSize    一手股数（下单整手截断用）
//   - PriceTick  最小价变动（改价/夹价用）
//   - TPlusN     买入后第 N 个交易日才可卖（A 股 1；实物金 ETF 0）
//   - LimitPct   默认涨停幅度（%；ST 与同板块普通股同档，2026-07-06 公告口径）
//   - TradableLive 该资产**当前**允许实盘下单（黄金默认关；B9/A6 起按账号键放开）
type AssetSpec struct {
	Class        string
	BoardKind    string
	LotSize      int
	PriceTick    float64
	TPlusN       int
	LimitPct     float64
	TradableLive bool
}

// SpecOf 返回一只票的资产规格。name 可空（黄金判定有代码段兜底）。
//
// 两条容易搞错的规则（§290 ⑤ 的负锁）：
//
//	① 黄金**股**ETF（517400/517520/159321/159315/159322/159562）是股票型，T+1；
//	   只有实物金 ETF 是 T+0。整类一刀切成 T+0 会被券商拒单。
//	② 黄金实盘默认不可交易（`TradableLive=false`）：账号键 + 平台白名单双控在 A6/§290 落地，
//	   本处只如实描述"出厂态"。
func SpecOf(code, name string) AssetSpec {
	bare := NormalizeBareCode(code)
	spec := AssetSpec{
		Class:        ClassAShare,
		BoardKind:    BoardKindOf(bare),
		LotSize:      AShareLot,
		PriceTick:    ASharePriceTick,
		TPlusN:       1,
		LimitPct:     LimitPct(bare, name),
		TradableLive: true,
	}
	if !IsGoldETF(code, name) {
		return spec
	}
	spec.Class = ClassGoldETF
	spec.PriceTick = ETFPriceTick
	spec.TradableLive = false
	// 实物金 ETF（跟踪 Au99.99/上海金）T+0；黄金股 ETF 仍是股票型 T+1。
	if GoldETFKind(bare) == GoldETFKindPhysical {
		spec.TPlusN = 0
	}
	return spec
}

// LotSizeOf 手数单点：给定代码返回一手股数。未知资产按 A 股一手处理（与改前一致）。
func LotSizeOf(code string) int { return SpecOf(code, "").LotSize }
