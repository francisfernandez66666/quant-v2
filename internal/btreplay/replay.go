// Package btreplay 五个手写战法（四形态 + 动量）+ 战法库规则的历史回放回测（子系统统一改造二期：
// 自 cmd/backtest_strategy 并入 research 二进制，消除子系统内的第二套回测进程代码）。
// 对外入口：research [--db …] backtest-strategy …（run-task 的 backtest_strategy 类型进程内调用）。
// English: package btreplay — historical replay backtests for the five hand-written strategies plus
// applied factor/pattern library rules. Merged from the standalone bt_strategy binary into the
// research binary (phase 2), leaving one research subsystem with a single entry.
// 从离线研究库（trading.db）读取历史日K，逐交易日回放 dragon/double_bump/dragon_return/n_shape
// 四个内置形态战法与 momentum（动量）共五个内置战法的触发信号，模拟入场后逐日跑各战法的
// CheckExit 平仓并结算盈亏，输出按战法分组的胜率/平均盈亏/盈亏比，以及 1/5/10 日前瞻收益，
// 用于验证与调参。入场时点按战法各自声明：缺省次日开盘，动量按实盘当日撮合（触发当日收盘）。
//
// 说明（近似口径）：板块/日内/LLM 依赖按如下方式近似——
//   - double_bump：纯日K完整回放，最接近实盘。
//   - dragon_return：从日K派生 StockData，板块龙性（IsSectorTop2/SectorRPS20）可配置近似。
//   - dragon：板块共振（F2/F3）用所属行业板块当日涨幅近似；无行业数据时降级忽略板块维度。
//   - n_shape：高度依赖日内快照与 LLM D1，日K近似后准确性打折；D1 用可配置规则分（默认 0，
//     此时仅统计其他维度，几乎不触发，需配合 -d1 提供规则分才有信号）。
//   - momentum（动量）：判据按实盘语义重写（2026-09-24 owner 令）——同标的当日被任一兄弟战法
//     出信号即不入场（实盘 `len(sigs)==0` 兜底档）、触发当日收盘入场（实盘当日撮合）、
//     只计实盘买入档（观察档不算可交易）。日K粒度仍量不到的三件事（5 分钟 MACD、盘中多轮、
//     跨轮"动量提升"门）逐条写在 momentumAdapter 注释与 ReplayApproxNote("momentum") 里，
//     数字出门时带标签。
package btreplay

import (
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/strategies/double_bump"
	"quant-trading-v2/internal/strategies/dragon"
	"quant-trading-v2/internal/strategies/dragon_return"
	"quant-trading-v2/internal/strategies/n_shape"
	"quant-trading-v2/internal/strategy"
	"quant-trading-v2/internal/strategy_engine"
)

// signal 一次回测触发的入场信号记录。
type signal struct {
	Strategy string             // 战法名
	Code     string             // 股票代码（纯数字）
	Date     string             // 触发交易日 YYYYMMDD
	Entry    float64            // 入场价（次日开盘）
	Meta     map[string]float64 // 入场评分明细（供 CheckExit 使用）
}

// trade 一次完整入场→平仓的交易结果。
type trade struct {
	Strategy string  // 战法名
	Code     string  // 股票代码
	Date     string  // 入场日期
	HoldDays int     // 持仓天数
	Entry    float64 // 入场价
	Exit     float64 // 平仓价
	PnlPct   float64 // 盈亏百分比
	Reason   string  // 平仓理由
}

// adapter 战法适配器：从日K序列判定触发，并在入场后逐日跑 CheckExit。
// klines 为截止当日（含当日）的完整日K，prevClose 为当日之前一交易日收盘（用于当日涨跌幅）。
type adapter interface {
	// Name 返回战法名。
	Name() string
	// Trigger 判定 klines 最后一根（当日）是否触发买入信号；触发返回入场评分明细，否则返回 nil。
	// industryChg 为当日行业板块涨幅（dragon 板块共振用；无数据传 0）。
	Trigger(klines []data.KLine, prevClose float64, industryChg float64) (map[string]float64, bool)
	// Exit 用当日行情判定是否平仓；返回平仓理由与是否平仓。非 nil 且 Exit==true 时按 CurPrice 结算。
	Exit(ctx *strategy.ExitContext, dailyK []strategy.KLine) (*strategy.ExitResult, bool)
}

// fallbackTierAdapter 声明"实盘兜底档"的战法。动量在实盘只在**同标的当日其它战法一个信号都没出**
// 时才轮到它下单（combat_agent/agent.go 的 `len(sigs) == 0 &&` 分支）。回放框架按战法各自独立跑，
// 天生没有这个跨战法状态——不补就会把"实盘根本轮不到动量"的那些日子也算成动量交易，
// 量出来的胜率属于一批实盘不存在的单子。放行这类战法前必须先由 collect() 预扫出
// "该标的当日已被出手"的日索引（Options.fallbackBlocks），见 backtestStock 的兜底门控段。
// English: a strategy that only trades in live when no other strategy signaled the same stock/day;
// replay must therefore consult a pre-scoped set of days occupied by its sibling adapters.
type fallbackTierAdapter interface{ FallbackTier() bool }

// sameDayEntryAdapter 声明"实盘当日撮合"的战法：信号产生的那一刻就以现价进动量池成交，
// 而回放缺省口径是"次日开盘入场"——那等于让回测替实盘承担了一个实盘没有的隔夜跳空。
// 声明为真的适配器入场时点改为**触发当日收盘**：日K粒度下唯一不需要自造日内路径的当日成交价。
// English: a strategy whose live fills happen the same day the signal is produced, so replay enters
// at the signal day's close instead of the next day's open (the only same-day price that does not
// require inventing an intraday path we do not have).
type sameDayEntryAdapter interface{ SameDayEntry() bool }

// dayScoped 有状态适配器的取数装配点：逐股一次预计算 + 逐日推进游标。
// §RFIX-1 的教训（MACD 序列按池内第一只股票算一次 → 后续股票跨股污染、更长序列游标越界 panic）
// 之所以会复发，就是因为这套装配散落在 backtestStock / sweepTriggersOf 两处手写类型分支里。
// 收敛成一个接口：三处调用点（含兜底互斥预扫）共用，新增有状态适配器只在这里登记一次。
// English: the single place where stateful adapters get their per-stock precomputation and
// per-day cursor, shared by replay, sweep and the fallback-exclusivity pre-scan.
type dayScoped interface {
	prepareStock(klines []data.KLine)
	setDay(i int)
}

// applyStockScope / applyDayScope 对可选接口做装配（非 dayScoped 的适配器零开销跳过）。
func applyStockScope(ad adapter, klines []data.KLine) {
	if ds, ok := ad.(dayScoped); ok {
		ds.prepareStock(klines)
	}
}

func applyDayScope(ad adapter, i int) {
	if ds, ok := ad.(dayScoped); ok {
		ds.setDay(i)
	}
}

// ── double_bump 适配器（纯日K完整回放） ──

// doubleBumpAdapter 双凸战法适配器：直接复用 double_bump.EvaluateReal 用日K完整回放，
// 仅需注入配置（权重/倍数必须非零，否则永不触发）。
type doubleBumpAdapter struct {
	st  *double_bump.DoubleBumpStrategy
	cfg *config.DoubleBumpConfig
}

// Name 战法名（回测报告分组键）。
func (a *doubleBumpAdapter) Name() string { return "双响炮" }

// Trigger 纯日K完整回放：复用实盘 EvaluateReal 判定（≥10 根 K 线且总分≥70 触发），
// 入场评分明细带阶段最高价（移动止盈基准）。
func (a *doubleBumpAdapter) Trigger(klines []data.KLine, prevClose, _ float64) (map[string]float64, bool) {
	if len(klines) < 10 {
		return nil, false
	}
	last := klines[len(klines)-1]
	si := &data.StockInfo{
		Code:      "",
		Price:     last.Close,
		Open:      last.Open,
		High:      last.High,
		Low:       last.Low,
		Close:     last.Close,
		Volume:    last.Volume,
		Amount:    last.Amount,
		ChangePct: chgPct(last.Close, prevClose),
	}
	eval := a.st.EvaluateReal(si.Code, si, klines)
	if eval == nil || !eval.Pass || eval.TotalScore < 70 {
		return nil, false
	}
	// 入场评分明细：阶段最高价（移动止盈基准）+ 总分（扫参门槛过滤）
	meta := map[string]float64{
		"highest_price": last.Close,
		"score":         eval.TotalScore,
	}
	return meta, true
}

// Exit 直接委托 double_bump.CheckExit（注入配置的移动止盈/破位/超期规则）。
func (a *doubleBumpAdapter) Exit(ctx *strategy.ExitContext, dailyK []strategy.KLine) (*strategy.ExitResult, bool) {
	res := double_bump.CheckExit(ctx, a.cfg)
	if res == nil {
		return nil, false
	}
	return res, true
}

// ── dragon_return 适配器（日K派生 StockData） ──

// dragonReturnAdapter 龙回头适配器：日K派生 StockData（MA/阶段高点/回撤等），
// 板块龙性（IsSectorTop2/SectorRPS20）无真实板块数据时按 -industry 开关放宽近似。
type dragonReturnAdapter struct {
	st  *dragon_return.DragonReturnStrategy
	cfg *config.DragonReturnConfig
	// 板块龙性近似：IsSectorTop2 与 SectorRPS20（回测无真实板块时放宽，可经 -sector 控制）
	forceLeader bool
}

// Name 战法名（回测报告分组键）。
func (a *dragonReturnAdapter) Name() string { return "龙回头" }

// Trigger 日K派生 StockData 后走实盘 Evaluate（≥30 根 K 线）；入场明细带阶段最高价。
func (a *dragonReturnAdapter) Trigger(klines []data.KLine, prevClose, _ float64) (map[string]float64, bool) {
	if len(klines) < 30 {
		return nil, false
	}
	sd := buildDragonReturnStockData(klines)
	if a.forceLeader {
		sd.IsSectorTop2 = true
		sd.SectorRPS20 = 90
	}
	eval, err := a.st.Evaluate("", sd)
	if err != nil || eval == nil || !eval.Pass {
		return nil, false
	}
	// 入场评分明细：阶段最高价（移动止盈/破位基准）+ 总分（扫参门槛过滤）
	meta := map[string]float64{
		"highest_price": sd.HighestPrice,
		"score":         eval.TotalScore,
	}
	return meta, true
}

// Exit 直接委托 dragon_return.CheckExit（回撤/破位/超期规则与实盘同源）。
func (a *dragonReturnAdapter) Exit(ctx *strategy.ExitContext, dailyK []strategy.KLine) (*strategy.ExitResult, bool) {
	res := dragon_return.CheckExit(ctx, a.cfg)
	if res == nil {
		return nil, false
	}
	return res, true
}

// ── n_shape 适配器（日K近似 WaveA/IntradayB，D1 用规则分） ──

// nShapeAdapter N 形适配器：高度依赖日内快照与 LLM D1，日K近似后准确性打折——
// WaveA=前一交易日、IntradayB=当日近似，D1 用可配置规则分；MACD 序列预计算避免逐日 O(n²)。
type nShapeAdapter struct {
	st         *n_shape.NShapeStrategy
	cfg        *config.NShapeConfig
	d1Score    float64     // 规则 D1 分（日K近似假设的中性事件分；0=不触发）
	macdSeries []data.MACD // 预计算的日线 MACD 序列（由 backtestStock 逐股重算填充，见 §RFIX-1）
	curIdx     int         // 当前判定日在 macdSeries 中的索引（由 backtestStock 逐日设置）
	// §NSHAPE-EVENT-QUANT P1：真 5 分钟 MACD 来源（与动量同源装配点注入，nil=退回日线近似）。
	// 回放报告通过 minuteCoverageNote 展示覆盖率，避免"用没用到分钟"不可见。
	minuteSrc  MinuteMACDSource
	minuteCode string
}

// setMinuteScope 实现 minuteMACDScoped：与动量适配器同一注入接口（由 Options.applyMinuteScope 调用）。
func (a *nShapeAdapter) setMinuteScope(src MinuteMACDSource, tsCode string) {
	a.minuteSrc = src
	a.minuteCode = tsCode
}

// Name 战法名（回测报告分组键）。
func (a *nShapeAdapter) Name() string { return "N形" }

// prepareStock / setDay 实现 dayScoped：逐股重算日线 MACD 序列（§RFIX-1 的口径不变），逐日推进游标。
func (a *nShapeAdapter) prepareStock(klines []data.KLine) {
	a.macdSeries = data.CalcMACDSeries(klines)
}

func (a *nShapeAdapter) setDay(i int) { a.curIdx = i }

// Trigger 用日K近似构造 n_shape 的评分输入：WaveA=前一交易日，IntradayB=当日近似，
// Ctx 只注入规则 D1 分（无 LLM/板块/事件数据）。仅 full_chain（D1>0 且总分≥60）触发。
func (a *nShapeAdapter) Trigger(klines []data.KLine, prevClose, _ float64) (map[string]float64, bool) {
	if a.d1Score <= 0 || len(klines) < 62 {
		return nil, false
	}
	last := klines[len(klines)-1]
	prev := klines[len(klines)-2]
	avgVol := avgVolK(klines, len(klines)-1, 20)
	// 日线 MACD 近似分钟 MACD（D4 资金确认：DIF>DEA 且 DIF>0）
	var macd data.MACD
	// §RFIX-1 索引钳位兜底：macdSeries 由 backtestStock 逐股重算，长度恒与该股 K 线一致；
	// 任何未来错位（如复用旧适配器）退化为逐日重算而非越界崩溃。
	if a.macdSeries != nil && a.curIdx >= 0 && a.curIdx < len(a.macdSeries) {
		macd = a.macdSeries[a.curIdx]
	} else {
		macd = data.CalcMACD(klines)
	}
	// §NSHAPE-EVENT-QUANT P1：优先真 5 分钟 MACD（研究库当日最近 48 根，与实盘 fetchMinuteKLine
	// 48 根同口径）；该日没有分钟回填/不足 48 根时保留上面的日线近似（已声明的兜底）。
	if a.minuteSrc != nil && a.minuteCode != "" {
		if minuteMACD, ok := a.minuteSrc.MinuteMACDAt(a.minuteCode, cntime.DayOf(last.Date)); ok {
			macd = minuteMACD
		}
	}

	// 把日线摊成 n_shape 期望的两段输入：WaveA 取前一交易日的 OHLCV，
	// A 浪涨幅以再前一根收盘为基准（chgPct(prev, k[-3])），与实盘 A 浪定义一致。
	wa := &n_shape.WaveA{
		ADate: prev.Date.Format("2006-01-02"),
		AOpen: prev.Open, AHigh: prev.High, ALow: prev.Low, AClose: prev.Close,
		AVol:    prev.Volume,
		AChgPct: chgPct(prev.Close, klines[len(klines)-3].Close),
	}
	ib := &n_shape.IntradayB{
		TTime:         1500,
		CurPrice:      last.Close,
		CumVol:        last.Volume,
		AuctionVol:    last.Volume,
		AuctionHigh:   last.High,
		AuctionLow:    last.Low,
		AuctionChgPct: chgPct(last.Open, prev.Close),
		AuctionTrend:  "平开",
		PrevClose:     prev.Close,
		PrevHigh:      prev.High,
		PrevLow:       prev.Low,
		AvgDailyVol:   avgVol,
		MinuteMACDDIF: macd.DIF,
		MinuteMACDDEA: macd.DEA,
		MinuteMACDBar: macd.Bar,
	}
	// 走完整 n_shape 波评估链，仅 full_chain 通过才视为有效触发。
	ctx := &n_shape.Ctx{LLMD1Score: a.d1Score}
	eval, err := a.st.EvaluateWave(wa, ib, ctx)
	if err != nil || eval == nil || !eval.Pass || eval.Level != "full_chain" {
		return nil, false
	}
	meta := map[string]float64{
		"limit_price":   last.Close,
		"highest_price": last.High,
		"score":         eval.TotalScore,
	}
	return meta, true
}

// Exit n_shape 为日内超短策略，日K回测无尾盘（14:57）信号，无法用真实 CheckExit 的尾盘门控。
// 近似：入场次日收盘即平仓（视为"日内了结、不留隔夜"）。
func (a *nShapeAdapter) Exit(ctx *strategy.ExitContext, dailyK []strategy.KLine) (*strategy.ExitResult, bool) {
	res := n_shape.CheckExit(ctx, a.cfg)
	if res != nil {
		return res, true
	}
	// 无硬止损/量能衰竭时，次日起一律按收盘强平（超短不留隔夜）
	if len(dailyK) >= 2 {
		return &strategy.ExitResult{Reason: "N形收盘强平", Priority: strategy.P2}, true
	}
	return nil, false
}

// ── dragon 适配器（板块用行业涨幅近似） ──

// dragonAdapter 龙头战法适配器：板块共振（F2/F3）用所属行业当日涨幅近似，
// 无行业数据传 0 时自动降级忽略板块维度。
type dragonAdapter struct {
	st  *dragon.DragonStrategy
	cfg *config.DragonConfig
}

// Name 战法名（回测报告分组键）。
func (a *dragonAdapter) Name() string { return "龙头" }

// Trigger 复用实盘 EvaluateReal（≥5 根 K 线且总分≥70 触发）；行业涨幅近似板块共振，
// 入场明细带封板价（炸板回落基准）与阶段最高价。
func (a *dragonAdapter) Trigger(klines []data.KLine, prevClose, industryChg float64) (map[string]float64, bool) {
	if len(klines) < 5 {
		return nil, false
	}
	last := klines[len(klines)-1]
	si := &data.StockInfo{
		Code:      "",
		Price:     last.Close,
		Open:      last.Open,
		High:      last.High,
		Low:       last.Low,
		Close:     last.Close,
		Volume:    last.Volume,
		Amount:    last.Amount,
		ChangePct: chgPct(last.Close, prevClose),
	}
	// 板块共振：用行业板块当日涨幅近似（无数据时传 0，F2/F3 降级）
	sectors := []data.SectorInfo{}
	if industryChg > 0 {
		sectors = append(sectors, data.SectorInfo{Name: "industry", ChangePct: industryChg})
	}
	eval := a.st.EvaluateReal("", si, klines, sectors)
	if eval == nil || !eval.Pass || eval.TotalScore < 70 {
		return nil, false
	}
	// 入场评分明细：封板价（炸板回落基准）+ 总分（扫参模式门槛过滤用）
	meta := map[string]float64{
		"limit_price":   last.Close,
		"highest_price": last.Close,
		"score":         eval.TotalScore,
	}
	return meta, true
}

// Exit 直接委托 dragon.CheckExit（封板/炸板/移动止盈规则与实盘同源）。
func (a *dragonAdapter) Exit(ctx *strategy.ExitContext, dailyK []strategy.KLine) (*strategy.ExitResult, bool) {
	res := dragon.CheckExit(ctx, a.cfg)
	if res == nil {
		return nil, false
	}
	return res, true
}

// ── momentum 适配器（动量分：日K + 日线 MACD 近似盘中量价/分钟 MACD） ──

// momentumAdapter 动量战法适配器：**按实盘语义重写的可回放判据**（2026-09-24 owner 令：
// "动量判据按实盘语义重写"，此前它是"适配器在位但 Trigger 恒不触发"的排摸盲区）。
//
// 重写落地的三条实盘语义（逐条对应 agent.go 的实现，缺一条量出来的就不是"实盘那批单子"）：
//  1. **兜底互斥**（agent.go:1208 `len(sigs) == 0 &&`）：动量只在**同标的当日四形态战法一个信号都没出**
//     时才轮到下单。由 FallbackTier() 声明，backtestStock 在动量自身达买入档的那一刻回查兄弟适配器
//     （fallbackBlockedByPeer），兄弟当日出过信号即丢弃这条动量信号——与实盘同一条 if 的短路顺序一致。
//  2. **当日撮合**（实盘在分数产生的那一刻就以现价进动量池，md.Price＝当时现价）：由 SameDayEntry()
//     声明，入场时点从"次日开盘"改成**触发当日收盘**。日K粒度下收盘是唯一不需要自造日内路径的
//     当日成交价；用次日开盘等于让回测替实盘承担一个实盘没有的隔夜跳空。
//  3. **买入档才计交易**：实盘 [观察档 60, 买入档 75) 只发 watch 不动单（≥ 买入档才 Action=buy），
//     故 Trigger 用 buyThreshold()，与实盘 momentumBuySignalThreshold 同一对阈值和同一个
//     "买入档不低于观察档"的夹子。
//
// 四条**数据/粒度差异**（前三条不可重建，只能如实标注、不能编出来；第四条是必须主动抵消的口径差）：
//  1. 分钟 MACD → 日线 MACD（**仅在该日没有分钟落库时**）：实盘 macdRatio 读 md.MinuteMACD
//     （5 分钟 K 线算出的 DIF/DEA/Bar）。§MINUTE-K 起研究库有 minute_klines，判档日优先用真
//     5 分钟口径（当日最近 48 根，与实盘 fetchMinuteKLine 同尺寸）；只有该股该日没回填或
//     根数不足 48 时才退回 data.CalcMACDSeries 的**日线** MACD（与 n_shape 的 D4 资金确认同一
//     先例）。方向性偏差只在退回的那部分日子里成立：日线 MACD 比 5 分钟迟钝，金叉/水上通常
//     滞后一日。整轮"有多少日子用了真分钟"随近似说明一起出门（approxNote 拼覆盖率读数）。
//  2. 盘中轮次不可重建：实盘一轮一轮用实时行情打分，日内可能多轮跨越阈值；回放每天只判一次
//     （收盘口径），因此**只会漏掉盘中那一刻的触发**，不会凭空多造触发。
//  3. "动量提升才提醒"门不可重放：实盘该门（combat_agent/agent.go momentumImproved）是**跨轮盘中
//     状态**，且 momentumPrev 每日重置——盘后按日粒度既拿不到"上一轮"，也就无从复现。
//     注意这条门管的是**四形态信号**（N 形豁免），不是动量自己，所以它对动量行的影响是间接的：
//     回放里兄弟用裸 Trigger（不过提升门/板块二次确认/情绪闸），被占掉的日偏多 →
//     **动量入场数偏少**，属保守方向的偏差。
//  4. 盘中量比的时间窗折算：实盘 volumePriceRatio 用 time.Now() 把"当日累计量"折算成全天等值
//     （§P2#26）。回放喂的是已收盘的全日量，故 momentumQuoteVolume 先按同一系数把它缩小，
//     让实盘函数内部的折算正好抵消——**触发结果与回测在几点运行无关**（否则上午跑一次会把
//     全市场量比放大数倍、人人触发）。
//
// English: momentum adapter rewritten to live semantics (owner directive 2026-09-24) — same-stock
// fallback exclusivity, same-day entry at the signal day's close, trade only at the live BUY
// threshold. What daily bars cannot reproduce (minute MACD, intraday rounds, the round-to-round
// improvement gate) is declared as a residual approximation, not faked.
type momentumAdapter struct {
	cfg config.MomentumConfig // 动量权重与双阈值（出厂默认 40/30/30 + 60/75）
	// 日线 MACD 序列 + 当前判定日游标：由 dayScoped 装配点逐股 CalcMACDSeries、逐日推进
	// （§RFIX-1 口径，与 nShapeAdapter 同一手法；逐日重算会退化成 O(n²)）。
	macdSeries []data.MACD
	curIdx     int
	// §MINUTE-K（2026-09-24）真 5 分钟 MACD 口径：装配点逐股注入 src+code，scoreDay 优先用它，
	// 取不到（表为空/当日根数不足/该股未回填）才退回上面的日线序列。覆盖率计数在 src 上
	// （looks/hits，整轮一份），换了口径必须看得见换了多大一部分，否则"升级"和"没数据所以
	// 还是老数字"在报告上长得一模一样。
	minuteSrc  MinuteMACDSource
	minuteCode string
	// §P2-d 出场参数扫参覆盖（nil=通用移动止盈缺省 8%/15 天，动量实盘本就无专属 CheckExit）。
	trailOverride *float64
	holdOverride  *int
}

// MinuteMACDSource 判定日 → 真 5 分钟 MACD 的取值器（§MINUTE-K）。
// 实现方负责"当日根数不足即返回 false"，调用方据此退回日线近似口径——这条边界不能含糊：
// 半天数据算出来的 MACD 与实盘那 48 根不是同一个东西，宁可退回"已声明的日线近似"，
// 也不要拿一个没声明过的第三种近似冒充升级。
// （MinuteMACDSource resolves the live-equivalent 5-minute MACD for one judgement day;
// a day with too few bars must report "not available" rather than a half-day series.）
type MinuteMACDSource interface {
	MinuteMACDAt(tsCode, day string) (data.MACD, bool)
}

// minuteMACDScoped 装配点对动量适配器的可选注入（与 dayScoped 同一手法：能接的接、不能接的跳过）。
type minuteMACDScoped interface {
	setMinuteScope(src MinuteMACDSource, tsCode string)
}

// setMinuteScope 逐股装配分钟口径来源（装配点每次换股都调，src 为 nil 表示本轮没有分钟数据）。
func (a *momentumAdapter) setMinuteScope(src MinuteMACDSource, tsCode string) {
	a.minuteSrc = src
	a.minuteCode = tsCode
}

// storeMinuteMACD 用研究库 minute_klines 复刻实盘那一刻的分钟 MACD：
// 取判定日的全部 5 分钟根 → **截最近 windowToBars(48) 根**（与 strategy_engine.fetchMinuteKLine
// 的 count=48 同尺寸）→ data.CalcMACD（与引擎同一函数、同一 12/26/9 口径）。
// 逐(股,日)缓存：同一轮回放里兄弟战法回查与主循环可能重复问同一天，缓存顺带把 SQL 次数
// 从"每股判档日数"压到不重复的量。looks/hits 是观测计数（不参与判红）。
type storeMinuteMACD struct {
	db     *store.DB
	scale  int
	window int
	cache  map[string]minuteMACDEntry
	looks  int
	hits   int
	// queries 真正落到 SQL 的次数（looks-queries 就是缓存省掉的查询数）：没有这一项，
	// "缓存有没有生效"在测试里完全不可观测，只能靠断言计数器的自嗨。
	queries int
	// byBare 裸 6 位代码 → 库内 ts_code 的一次性反查表（见 normalizeCode）。
	// 为什么需要：回放内部到处用裸代码（klines 映射的键、扫参的 code 参数），而分钟表主键是
	// ts_code；在装配点建一次表（一次 DISTINCT 查询），比在每个调用点透传 ts_code 改动面小。
	byBare map[string]string
}

// normalizeCode 把裸代码还原成库内 ts_code；已是 ts_code 形态（带点）则原样返回。
// 查不到（该股没回填分钟数据）返回原串——后续按日查询自然零行，报"不可用"退回日线近似。
func (s *storeMinuteMACD) normalizeCode(code string) string {
	if strings.Contains(code, ".") || s.byBare == nil {
		return code
	}
	if ts, ok := s.byBare[code]; ok {
		return ts
	}
	return code
}

type minuteMACDEntry struct {
	macd data.MACD
	ok   bool
}

// newStoreMinuteMACD 按周期装配来源（scale 传 5；window 固定 48 根＝实盘一日的尺寸）。
// codes 是本轮回放股票池的 ts_code 清单，用来建裸代码反查表。
func newStoreMinuteMACD(db *store.DB, scale int, codes []string) *storeMinuteMACD {
	if scale <= 0 {
		scale = 5
	}
	s := &storeMinuteMACD{db: db, scale: scale, window: 48, cache: map[string]minuteMACDEntry{},
		byBare: make(map[string]string, len(codes))}
	for _, ts := range codes {
		if i := strings.Index(ts, "."); i > 0 {
			s.byBare[ts[:i]] = ts
		}
	}
	return s
}

// MinuteMACDAt 实现 MinuteMACDSource：查该 (股,周期,判定日) 的分钟根 → 不足 window 根即报
// "不可用"（口径边界，见接口注释）→ 截尾 window 根 → data.CalcMACD。
// 根数门槛为什么硬卡在 window：实盘那 48 根是"整个交易日"，半日只有 12 根时 EMA26 预热根本
// 不够，算出来的 DIF/DEA 与实盘不同源，宁可用已声明的日线近似也不能冒充升级。
func (s *storeMinuteMACD) MinuteMACDAt(tsCode, day string) (data.MACD, bool) {
	if s == nil || s.db == nil || tsCode == "" || len(day) < 10 {
		return data.MACD{}, false
	}
	s.looks++
	tsCode = s.normalizeCode(tsCode)
	key := tsCode + "|" + day
	if e, ok := s.cache[key]; ok {
		if e.ok {
			s.hits++
		}
		return e.macd, e.ok
	}
	s.queries++
	bars, err := s.db.MinuteBarsByDay(tsCode, s.scale, day)
	entry := minuteMACDEntry{}
	// 查询失败（表不存在/旧库未迁移）与"根数不足"归同一类：报不可用、让调用方退回日线口径。
	// 不返回 error 是因为回放的判档循环里没有任何一处能处理它，往上抛只会把整轮回测打断。
	//
	// 门槛只有**一处**（转换之后的 len(mkl) >= window）：先按窗口截尾、再剔除零价占位根，
	// 剩下的有效根数才是"能不能算实盘同口径 MACD"的唯一依据。两处判据（截尾前一次、转换后
	// 一次）会让 47 根被剔除后的序列仍带着"原始行数够 48"的错觉通过，也会让改窗口的人漏改一处。
	if err == nil {
		if len(bars) > s.window {
			bars = bars[len(bars)-s.window:] // 截尾：只留最近 window 根（与实盘 count=48 同尺寸）
		}
		mkl := make([]data.KLine, 0, len(bars))
		for _, b := range bars {
			if b.Close <= 0 {
				continue // 零价根＝停牌/半根，喂进 EMA 会把序列拉歪，直接丢弃
			}
			mkl = append(mkl, data.KLine{
				Date:   minuteBarTime(b.Ts),
				Open:   b.Open,
				High:   b.High,
				Low:    b.Low,
				Close:  b.Close,
				Volume: b.Vol,
				Amount: b.Amount,
			})
		}
		if len(mkl) >= s.window {
			entry = minuteMACDEntry{macd: data.CalcMACD(mkl), ok: true}
		}
	}
	s.cache[key] = entry
	if entry.ok {
		s.hits++
	}
	return entry.macd, entry.ok
}

// minuteBarTime 把落库的北京时间墙钟字符串解析成北京时间 time.Time（cntime.Loc，不读本机时区）。
// 解析失败退到零值——MACD 只用收盘价，日期字段只是结构占位，绝不允许在这里"猜"一个时区把
// 一根不属于当日的根混进来（ts 已由 MinuteBarsByDay 的日范围过滤过）。
func minuteBarTime(ts string) time.Time {
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, ts, cntime.Loc); err == nil {
			return t
		}
	}
	return time.Time{}
}

// coverage 返回整轮观测计数（命中率 = hits/looks），供装配点打日志与近似说明用。
// 口径：looks＝动量判档被问了几次"这天的 5 分钟 MACD"，hits＝其中答得出（根数够窗口）的次数。
func (s *storeMinuteMACD) coverage() (looks, hits int, pct float64) {
	l, h, _, p := s.coverageStats()
	return l, h, p
}

// coverageStats 返回全部三个观测计数，供出门文本用。为什么非要多带一个 queries：
// 2026-09-25 全量重算里两次 all 回放的动量触发数差 2.1×，日线口径下的"判档日"分母也同步漂了约 22%，
// 只报 hits/looks 分不清"判的次数真变了"还是"缓存命中结构变了"（looks 含缓存命中、queries 只数
// 真正查库那一次）。两个数一起出门，读者就能判断漂移发生在判档层还是取数层。
// 观测计数**不参与判红**（纯读数）。
// English: exposes looks/hits/queries so a coverage shift can be attributed to the judgement layer
// or the query layer; read-only, never used in a pass/fail decision.
func (s *storeMinuteMACD) coverageStats() (looks, hits, queries int, pct float64) {
	if s == nil || s.looks == 0 {
		return 0, 0, 0, 0
	}
	return s.looks, s.hits, s.queries, float64(s.hits) / float64(s.looks) * 100
}

// Name 战法名（回测报告分组键；与实盘 strategy.SignalMomentum 的显示名同一字面）。
func (a *momentumAdapter) Name() string { return "动量" }

// FallbackTier 声明实盘兜底档身份：回放必须过 backtestStock 的兜底互斥门控（见 fallbackTierAdapter）。
func (a *momentumAdapter) FallbackTier() bool { return true }

// SameDayEntry 声明实盘当日撮合：入场价取触发当日收盘而非次日开盘（见 sameDayEntryAdapter）。
func (a *momentumAdapter) SameDayEntry() bool { return true }

// prepareStock / setDay 实现 dayScoped：逐股重算日线 MACD 序列、逐日推进游标（§RFIX-1 口径，
// 与 nShapeAdapter 同一对方法；游标不在此预置，缺 -1 时 scoreDay 的钳位判据会退化成逐日重算）。
func (a *momentumAdapter) prepareStock(klines []data.KLine) {
	a.macdSeries = data.CalcMACDSeries(klines)
}

func (a *momentumAdapter) setDay(i int) { a.curIdx = i }

// watchThreshold 观察级阈值（实盘 momentumSignalThreshold 同口径：≤0 回退 60）。
func (a *momentumAdapter) watchThreshold() float64 {
	if a.cfg.SignalThreshold <= 0 {
		return 60
	}
	return a.cfg.SignalThreshold
}

// buyThreshold 买入级阈值（实盘 momentumBuySignalThreshold 同口径：≤0 回退 75，且不低于观察阈值）。
func (a *momentumAdapter) buyThreshold() float64 {
	buy := a.cfg.BuySignalThreshold
	if buy <= 0 {
		buy = 75
	}
	if w := a.watchThreshold(); buy < w {
		buy = w
	}
	return buy
}

// Trigger 当日是否出"可交易的动量信号"：实盘同一打分函数 + 实盘买入档阈值（近似口径与三条
// 实盘语义见 momentumAdapter 注释）。判据本体在 scoreDay，Trigger 只做委托——**兜底互斥门控
// 不在这里**：那是跨战法状态，适配器自己看不到兄弟战法，由 backtestStock 的兜底段裁决。
func (a *momentumAdapter) Trigger(klines []data.KLine, prevClose float64, _ float64) (map[string]float64, bool) {
	return a.scoreDay(klines, prevClose)
}

// scoreDay 动量判档本体：用截止当日的日K构造实盘同结构的 StockMarketData，跑
// combat_agent.MomentumScore，按实盘买入档给结论。
// 门槛：日K ≥30 根（日线 MACD 的 EMA26+DEA9 预热需要，比实盘的 ≥5 有效数据门槛更严——
// 近似口径 1 的必然代价：预热不足的 MACD 全是 0，动量分会白丢 30 分权重）。
// 返回值 meta 带 score（动量分，供扫参 min_score 维度同构复用）；bool=分数是否达买入档
// （实盘此档才发 buy；[观察档, 买入档) 只发 watch、不下单，故不算可交易信号）。
func (a *momentumAdapter) scoreDay(klines []data.KLine, prevClose float64) (map[string]float64, bool) {
	if len(klines) < 30 {
		return nil, false
	}
	last := klines[len(klines)-1]
	if prevClose <= 0 && len(klines) >= 2 {
		prevClose = klines[len(klines)-2].Close
	}
	chg := chgPct(last.Close, prevClose)
	// MACD 口径选择（§MINUTE-K）：**优先真 5 分钟 MACD**（研究库 minute_klines 当日最近 48 根，
	// 与实盘 fetchMinuteKLine(count=48)→CalcMACD 同源）；当日没回填/根数不足才退回日线序列
	// （近似口径 1，已声明）。覆盖率计数在 src 上，随近似说明一起出门。
	var macd data.MACD
	haveMinute := false
	if a.minuteSrc != nil && a.minuteCode != "" {
		if m, ok := a.minuteSrc.MinuteMACDAt(a.minuteCode, cntime.DayOf(last.Date)); ok {
			macd = m
			haveMinute = true
		}
	}
	if !haveMinute {
		// 未命中分钟口径 → 日线近似：序列缺失/游标错位时退化为逐日重算（不越界）。
		if a.macdSeries != nil && a.curIdx >= 0 && a.curIdx < len(a.macdSeries) {
			macd = a.macdSeries[a.curIdx]
		} else {
			macd = data.CalcMACD(klines)
		}
	}
	dayNow := last.Date
	if dayNow.IsZero() {
		dayNow = cntime.Now()
	}
	md := &strategy_engine.StockMarketData{
		Price:     last.Close,
		ChangePct: chg,
		KLines:    klines,
		// 实盘动量分量读 Quote 的当日量价：这里用当日日K + 收盘涨跌幅喂一份等价快照，
		// 成交量按近似口径 3 折算，抵消 MomentumScore 内部的盘中时间窗放大。
		Quote: &data.StockInfo{
			Price:  last.Close,
			Open:   last.Open,
			High:   last.High,
			Low:    last.Low,
			Close:  last.Close,
			Volume: momentumQuoteVolume(dayNow, last.Volume),
			Amount: last.Amount,

			ChangePct: chg,
		},
		MinuteMACD: macd,
	}
	if !combat_agent.MomentumAdmissionOK(md, a.cfg, dayNow) {
		return nil, false
	}
	// 与实盘 momentumDataValid 同一有效性判定（无有效量价/MACD 时不出信号，避免拿全零序列
	// 凑出一个"0 分但可交易"的假信号）；这条路径里唯一会挂的是 MACD 预热不足。
	if last.Close <= 0 || last.Volume <= 0 || (macd.DIF == 0 && macd.DEA == 0 && macd.Bar == 0) {
		return nil, false
	}
	score := combat_agent.MomentumScore(md, a.cfg, dayNow)
	meta := map[string]float64{
		"highest_price": last.Close, // 移动止盈基准（Exit 逐日抬高）
		"score":         score,
	}
	return meta, score >= a.buyThreshold()
}

// Exit 动量实盘没有专属 CheckExit（持仓走 combat_agent 的通用移动止盈回退，见
// position_exits.go），回放同口径：8% 移动止盈 + 15 日超期，缺省值与扫参覆盖都由
// genericReplayExit 统一实现，绝不在这里另写一套出场。
func (a *momentumAdapter) Exit(ctx *strategy.ExitContext, dailyK []strategy.KLine) (*strategy.ExitResult, bool) {
	// §4.5.3 动量失败退出：时间止损（fail_exit_days，0=off）——与实盘 momentumExit 同口径。
	if a.cfg.FailExitDays > 0 && ctx != nil && ctx.EntryAt != "" && !ctx.Now.IsZero() {
		if entryDate, err := time.ParseInLocation("2006-01-02", ctx.EntryAt, ctx.Now.Location()); err == nil {
			days := int(ctx.Now.Sub(entryDate).Hours() / 24)
			if days >= a.cfg.FailExitDays {
				return &strategy.ExitResult{Reason: "动量失败退出(时间止损)", Priority: strategy.P3}, true
			}
		}
	}
	// 收盘跌破 MA10 清仓（exit_score_drop 开启时启用，§4.5.3）
	if a.cfg.ExitScoreDrop > 0 && ctx != nil && len(dailyK) >= 10 {
		sum := 0.0
		for i := len(dailyK) - 10; i < len(dailyK); i++ {
			sum += dailyK[i].Close
		}
		ma10 := sum / 10
		if ma10 > 0 && ctx.CurPrice > 0 && ctx.CurPrice < ma10 {
			return &strategy.ExitResult{Reason: "动量跌破MA10", Priority: strategy.P2}, true
		}
	}
	trailLimit, holdLimit := -8.0, 15
	if a.trailOverride != nil && *a.trailOverride > 0 {
		trailLimit = -*a.trailOverride
	}
	if a.holdOverride != nil && *a.holdOverride > 0 {
		holdLimit = *a.holdOverride
	}
	return genericReplayExit(ctx, trailLimit, holdLimit)
}

// replayElapsedTradeMinutes A股当日已流逝交易分钟数（北京时区，240 分钟制＝上午 120 + 下午 120）。
// 这是 combat_agent.tradingMinutesElapsed 的**本地副本**，唯一用途是让回放喂进去的量在
// 实盘函数里被同一个系数乘回来（见 momentumQuoteVolume）——两边口径必须同步，实盘若改
// 折算窗口，这里不改就会让动量回放的量比系统性失真。
// English: local mirror of the live elapsed-trading-minute proration, used only to pre-compensate
// the full-day volume so MomentumScore's intraday normalization cancels out exactly.
func replayElapsedTradeMinutes(now time.Time) float64 {
	n := cntime.In(now)
	m := n.Hour()*60 + n.Minute()
	const (
		amStart = 9*60 + 30  // 09:30
		amEnd   = 11*60 + 30 // 11:30
		pmStart = 13 * 60    // 13:00
		pmEnd   = 15 * 60    // 15:00
	)
	switch {
	case m < amStart:
		return 0
	case m <= amEnd:
		return float64(m - amStart)
	case m <= pmStart: // 午休：上午已走完
		return 120
	case m <= pmEnd:
		return 120 + float64(m-pmStart)
	default: // 盘后：全日 240
		return 240
	}
}

// momentumQuoteVolume 把"当日全日成交量"折算成 now 时刻的盘中累计量等价值（近似口径 3）。
// 实盘量比 = 累计量 × (240/已流逝分钟) ÷ 前 20 日均量；回放喂全日量会被再放大一次，
// 这里先按同系数缩小把它还原，运行时刻不再影响触发结果。盘前（流逝 0 分钟）与实盘
// 同一兜底（按 1 分钟），保证折算系数有限且两侧一致。
func momentumQuoteVolume(now time.Time, fullDayVol float64) float64 {
	if fullDayVol <= 0 {
		return 0
	}
	elapsed := replayElapsedTradeMinutes(now)
	if elapsed <= 0 {
		elapsed = 1
	}
	return fullDayVol * elapsed / 240
}

// ── 工具函数 ──

// chgPct 计算相对前收盘的涨跌幅（%）；prev<=0 返回 0。
func chgPct(close, prev float64) float64 {
	if prev <= 0 {
		return 0
	}
	return (close - prev) / prev * 100
}

// buildDragonReturnStockData 从日K派生龙回头 StockData（复现实盘 adapter 逻辑）。
func buildDragonReturnStockData(klines []data.KLine) *dragon_return.StockData {
	sd := &dragon_return.StockData{
		CurrentPrice: klines[len(klines)-1].Close,
	}
	n := len(klines)
	if n < 30 {
		return sd
	}
	sd.MA5 = maClose(klines, n, 5)
	sd.MA10 = maClose(klines, n, 10)
	sd.MA20 = maClose(klines, n, 20)
	start := n - 40
	if start < 0 {
		start = 0
	}
	hiIdx := start
	for i := start; i < n; i++ {
		if klines[i].Close > klines[hiIdx].Close {
			hiIdx = i
		}
	}
	sd.HighestPrice = klines[hiIdx].Close
	if sd.HighestPrice > 0 {
		sd.FirstRisePct = (sd.HighestPrice - klines[start].Close) / klines[start].Close
		sd.PullbackPct = (sd.HighestPrice - sd.CurrentPrice) / sd.HighestPrice
	}
	sd.PullbackDays = n - 1 - hiIdx
	if sd.PullbackDays < 0 {
		sd.PullbackDays = 0
	}
	vol20 := avgVolK(klines, n, 20)
	if vol20 > 0 {
		sd.VolumeRatio = avgVolK(klines, n, 5) / vol20
	}
	return sd
}

// maClose 计算最近 lookback 根收盘均线。
func maClose(klines []data.KLine, n, lookback int) float64 {
	if n < lookback {
		return 0
	}
	var s float64
	for i := n - lookback; i < n; i++ {
		s += klines[i].Close
	}
	return s / float64(lookback)
}

// avgVolK 计算最近 lookback 根成交量均值。
// avgVolK 计算最近 lookback 根（截止第 n 根）成交量均值；总根数不足 lookback 时返回 0。
func avgVolK(klines []data.KLine, n, lookback int) float64 {
	if n < lookback {
		return 0
	}
	var s float64
	for i := n - lookback; i < n; i++ {
		s += klines[i].Volume
	}
	return s / float64(lookback)
}

// toStrategyKLine 把 data.KLine 序列转成退出评估用的简化 strategy.KLine（去 Date/Amount）。
func toStrategyKLine(klines []data.KLine) []strategy.KLine {
	out := make([]strategy.KLine, 0, len(klines))
	for _, k := range klines {
		out = append(out, strategy.KLine{
			Open: k.Open, High: k.High, Low: k.Low, Close: k.Close, Volume: k.Volume,
		})
	}
	return out
}
