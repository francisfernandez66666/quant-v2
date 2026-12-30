// Package strategy_engine 定义策略引擎相关数据结构：板块热度、个股行情、策略结果等。
// 本包是策略引擎的核心类型定义，包含：
//   - SectorHot: 热点板块信息，包含事件驱动的涨跌幅、涨停家数、资金流向等
//   - IndividualStock: 个股事件信息，包含方向（利好/利空）
//   - StockMarketData: 个股行情数据，包含实时价、K线、资金流向、分钟级量价/MACD等
//   - FinancialData: 个股最新财务指标（实盘因子战法/财务因子评分用）
//   - StrategyResult: 策略引擎评估结果，包含板块、个股、行情数据和 L1 过滤信息
//
// （Package strategy_engine defines strategy-engine data structures: sector heat, stock quotes, strategy results.）
package strategy_engine

import (
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/newsagent"
)

// SectorHot 热点板块信息，包含事件驱动的涨跌幅、涨停家数、资金流向等。
// 由 Evaluate 方法中的 attribution 函数从新闻事件归因得到，供板块验证和信号聚合使用。
// （SectorHot is hot-sector info: event-driven change, limit-up count, capital flow, etc.）
type SectorHot struct {
	Name       string   `json:"name"`                  // 板块名称（Sector name）
	Direction  string   `json:"direction"`             // 方向：利好/利空（Direction: bullish/bearish）
	Score      float64  `json:"score"`                 // 事件评分（Event score）
	ChangePct  float64  `json:"change_pct"`            // 板块涨跌幅（Sector change %）
	LimitupCnt int      `json:"limitup_cnt"`           // 涨停家数（Limit-up count）
	NetInflow  float64  `json:"net_inflow"`            // 主力净流入（Main-force net inflow）
	Reason     string   `json:"reason"`                // 上榜原因（Listing reason）
	LeadStocks []string `json:"lead_stocks,omitempty"` // 领涨/领跌股（Leading/lagging stocks）
	NewsTitles []string `json:"news_titles,omitempty"` // 关联新闻标题（Related news titles）
	// QuoteLegFailed §0925EVE-W3-J（B5）：板块行情腿（东财）本轮失败的透传标记。
	// 来源 data.SectorInfo.QuoteLegFailed（enrichSectorData 填充时随结构一起带下来）：
	// 置真时 ChangePct/NetInflow 是**没有回填来源的全零值**，sector_agent 的相位状态机
	// 必须据此报「未知」，不得从 (0,0) 编造「反弹」。
	// English: passthrough of the failed EastMoney quote leg; when true the change%/net-inflow
	// are unbackfilled zeros and downstream phase classification must say "unknown".
	QuoteLegFailed bool `json:"quote_leg_failed,omitempty"`
	// Turnover 板块当日成交额（元，东财 f6；供 N 形冷板块闸消费）
	Turnover float64 `json:"turnover,omitempty"`
}

// IndividualStock 个股事件信息，包含方向（利好/利空）。
// 由 Evaluate 方法中的事件分流产生，用于标记事件驱动的个股交易方向。
// （IndividualStock is per-stock event info with direction.）
type IndividualStock struct {
	Code      string // 股票代码（Stock code）
	Name      string // 股票名称（Stock name）
	Direction string // 方向：利好/利空（Direction: bullish/bearish）
}

// StockMarketData 个股行情数据：实时价、K线、资金流向、分钟级量价/MACD等。
// 由 Evaluate / BuildScoringData 填充，供 8a/8b 打分、战法评分与信号扫描消费。
// （StockMarketData holds one stock's market data: live price, bars, money flow, minute volume/MACD. Filled by
// Evaluate / BuildScoringData and consumed by 8a/8b scoring, strategy scoring and signal scanning.）

// FinancialData 个股最新财务指标（实盘因子战法/财务因子评分用）。
// 由研究库 fina_indicator 最新报告期填充（点对时：ann_date ≤ 当日 的最新值），缺失为 0。
// 这些字段用于因子战法中的财务类因子评分（ROE质量、净利同比成长、估值等）。
// （English: a stock's latest financial indicators (for live factor-strategy financial scoring), filled
// from the research DB's latest fina_indicator report (point-in-time: latest ann_date ≤ today); 0 when missing.）
type FinancialData struct {
	Roe          float64 `json:"roe,omitempty"`            // 净资产收益率（%）
	YoyNetProfit float64 `json:"yoy_net_profit,omitempty"` // 净利同比（%）
	NetMargin    float64 `json:"net_margin,omitempty"`     // 净利率（%）
	GrossMargin  float64 `json:"gross_margin,omitempty"`   // 毛利率（%）
	DebtToAssets float64 `json:"debt_to_assets,omitempty"` // 资产负债率（%）
	Eps          float64 `json:"eps,omitempty"`            // 每股收益
	YoyOR        float64 `json:"yoy_or,omitempty"`         // 营收同比（%）
	// EndDate/AnnDate §N-5（2026-09-22 PM 批）报告期与披露日：这两个字段此前**根本不存在**，
	// 于是运行侧财务因子拿的是"库里最后一行"，无从判断它有多旧——研究库断更三个月，
	// 打分照样按最新财报计分（研究侧有 PIT 装配 `ann_date ≤ 当日`，运行侧没有对应闸门）。
	// 空串=来源未带（旧数据/降级路径），下游新鲜度判定按"不可知"处理而不是"很旧"。
	// English: §N-5 — reporting period end and announcement date. These did not exist at all, so the
	// live scorer consumed "last row in the table" with no way to tell how stale it was. Empty means
	// the source carried none (unknown, not "ancient").
	EndDate string `json:"end_date,omitempty"` // 报告期（YYYYMMDD，如 20260630，与研究库同格式）
	AnnDate string `json:"ann_date,omitempty"` // 披露日（YYYYMMDD，PIT 可见性边界）
	// §TQ-PIT-VERSION（2026-12-30）：版本化装配标记与字段有效位图（append-only）。
	// 仅 PITVersioned=true 时消费方按 ValidMask 对应位判有效；旧 LatestVisibleFina 返回 false 保持 0 语义。
	// English: versioned PIT flag + valid-field bitmask (only enforced when PITVersioned=true).
	PITVersioned bool   `json:"pit_versioned,omitempty"`
	ValidMask    uint64 `json:"valid_mask,omitempty"`
}

// StockMarketData 个股行情数据：实时价、K线、资金流向、分钟级量价/MACD等。
// 由 Evaluate / BuildScoringData 填充，供 8a/8b 打分、战法评分与信号扫描消费。
// （StockMarketData holds one stock's market data: live price, bars, money flow, minute volume/MACD. Filled by
// Evaluate / BuildScoringData and consumed by 8a/8b scoring, strategy scoring and signal scanning.）
type StockMarketData struct {
	Code      string       `json:"code"`              // 股票代码（Stock code）
	Name      string       `json:"name"`              // 股票名称（Stock name）
	Price     float64      `json:"price"`             // 最新价（Latest price）
	ChangePct float64      `json:"change_pct"`        // 涨跌幅（Change %）
	KLines    []data.KLine `json:"k_lines,omitempty"` // 日K线数据（近120根，趋势/均线类战法使用；§H3 起**只装复权源**）（Daily bars, adjusted-only since §H3）
	// KLineUnadj §H3（2026-09-22 PM 批）：true = 该股日K当前只能从**不复权源**兜底取到
	// （东财/腾讯两条 qfq 链全挂）。不复权序列不会写进 KLines（因子战法自然拒参与），
	// 此标记供运维/前端识别降级态；除权日 MA/动量/止损价按不复权算会系统性失真。
	// English: §H3 — true when daily bars are only available from unadjusted sources; such
	// bars are withheld from KLines so factor strategies refuse them.
	KLineUnadj bool `json:"kline_unadjusted,omitempty"`
	// LiveBarIncomplete §HIGH-CHURN-FIX 2026-12-03：KLines 末根是**盘中未完成**的当日 bar
	// （attachLiveBar 合成/覆盖，且置位时处于活跃时段）。为真时，"K 线形态"类派生
	// （上影占比 / 连阴天数）改用最后一根**已完成** bar：半天的高开低走不是收盘形态。
	// 价格类判据（BelowMA5 / 位置 / 涨幅 / 量比）不受影响——它们本来就该看实时价。
	// English: the newest bar is today's in-progress bar; candle-shape derivations skip it.
	LiveBarIncomplete bool              `json:"live_bar_incomplete,omitempty"`
	MoneyFlow         *data.CapitalFlow `json:"money_flow,omitempty"`   // 资金流向（主力净流入）（Capital flow, main-force net inflow）
	Quote             *data.StockInfo   `json:"quote,omitempty"`        // 实时量价快照（新浪批量/同花顺兜底）（Live quote snapshot, Sina batch / THS fallback）
	MinuteKLine       []data.KLine      `json:"minute_kline,omitempty"` // 分钟K线（5分钟，用于 MACD/动量）（Minute bars, 5-min, for MACD/momentum）
	MinuteMACD        data.MACD         `json:"minute_macd,omitempty"`  // 分钟级 MACD（DIF/DEA/Bar）（Minute MACD: DIF/DEA/Bar）
	BenchChg          float64           `json:"bench_chg,omitempty"`    // 基准指数（上证）当前涨跌幅（%，供 N 形 D2 相对强度对比）（Benchmark (SSE) change %, for N-shape D2 relative strength）
	Error             string            `json:"error,omitempty"`        // 行情获取错误信息（非空表示该股行情缺失）（Quote error; non-empty means missing quotes）
	// D1 §NEWS-GATE 2026-11-12（R7）：该股最近一轮带符号 D1 事件分（−40~+40；0=无事件/未评）。
	// 由 combat_agent/adapter.go evalFor 统一注入（每轮覆盖写），因子战法经 seriesFromKLines
	// 装配为 D1Event 因子输入；信号层 news gate 直接消费负分做一票否决。
	D1   float64        `json:"d1,omitempty"`   // 带符号 D1 事件分（−40~+40；0=无事件）
	Fina *FinancialData `json:"fina,omitempty"` // 最新财务指标（财务因子评分用）（Latest financials for financial-factor scoring）
}

// StrategyResult 策略引擎评估结果，包含板块、个股、行情数据和 L1 过滤信息。
// 由 Evaluate 返回，供顶层引擎做板块验证、战法扫描与信号聚合。
// 这是策略引擎的核心输出结构，包含了整个评估流程的所有关键数据。
// （StrategyResult is the strategy-engine evaluation output — sectors, stocks, market data and L1 filtering — returned
// by Evaluate for the top-level engine's sector verification, strategy scanning and signal aggregation.）
type StrategyResult struct {
	HotSectors  []SectorHot                 `json:"hot_sectors"`            // 利好板块列表（Bullish sector list）
	BearSectors []SectorHot                 `json:"bear_sectors,omitempty"` // 利空板块列表（Bearish sector list）
	BearStocks  []string                    `json:"bear_stocks,omitempty"`  // 利空个股列表（Bearish stock list）
	LongStocks  []IndividualStock           `json:"-"`                      // 做多个股（内部使用）（Long stocks, internal）
	ShortStocks []IndividualStock           `json:"-"`                      // 做空个股（内部使用）（Short stocks, internal）
	ScoringPool []string                    `json:"-"`                      // 收拢打分池：Stage2 + 持仓 + 自选（Scoring pool: Stage2 + holdings + watchlist）
	MarketData  map[string]*StockMarketData `json:"market_data,omitempty"`  // code → 行情数据（code → market data）
	L1Score     map[string]float64          `json:"l1_score,omitempty"`     // L1 过滤评分（L1 filter scores）
	L1Blocked   map[string]bool             `json:"l1_blocked,omitempty"`   // L1 过滤阻断（L1 filter blocks）
	Events      []newsagent.NewsEvent       `json:"events,omitempty"`       // 原始新闻事件（Raw news events）
}
