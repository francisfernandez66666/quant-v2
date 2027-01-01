// replay_adapters.go：自 replay.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package btreplay

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	factorlib "quant-trading-v2/internal/factor"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/strategies/double_bump"
	"quant-trading-v2/internal/strategies/dragon"
	"quant-trading-v2/internal/strategies/dragon_return"
	"quant-trading-v2/internal/strategies/factor"
	"quant-trading-v2/internal/strategies/n_shape"
	"quant-trading-v2/internal/strategies/pattern"
	"quant-trading-v2/internal/strategy"
	"quant-trading-v2/internal/strategy_engine"
)

// ── 回测运行 ──

// Options 回放回测参数（数据库、日期区间、战法选择与近似开关）。
// English: Options configures a replay backtest.
type Options struct {
	DBPath    string  // 回放用数据库路径（daily K 等原始数据）
	Start     string  // 回测开始日期（YYYY-MM-DD）
	End       string  // 回测结束日期（YYYY-MM-DD）
	Strategy  string  // double_bump|dragon|dragon_return|n_shape|momentum|factor|pattern|all（战法选择）
	MaxStocks int     // 最多回测股票数（0=全部）
	D1Score   float64 // 外部注入的固定 D1 分（≥0 时使用）
	Industry  bool    // 是否启用行业过滤/分组
	DataDir   string  // 战法库目录（applied_factors.json / applied_patterns.json 所在）
	// AllowEmptyLibrary 显式声明"战法库一条启用规则都没有也要照跑"。缺省 false ⇒ 只要 Strategy
	// 声明要跑库规则（all|factor|pattern），而库里一条都没加载到，collect 就**直接报错、非 0 退出**，
	// 不再静默按"0 条线上战法"跑完整轮。（§LIB-GATE 2026-09-25，起因：全量重算时 -strategy all
	// 未带库副本，日志首行写了 0 条库规则却照常出门一张表，读者把"线上没有战法时动量能拿多少单"
	// 当成了"线上跑完一轮"的数字——与本仓反复出事的"降级报成功"同型。）
	// English: opt out of the empty-library hard failure; default off so a replay that claims to
	// cover the live rule library cannot silently run with zero rules.
	AllowEmptyLibrary bool
	// Library 运行期出门事实（collect 装配时写；非配置项）：库目录、目录来源、加载到的因子/形态
	// 规则条数、零条时的成因。它随报告头一行与排摸产物 JSON 一起出门，让"这轮用的是哪一版战法库"
	// 跟着数字走，而不是只留在没人读的日志里。
	Library LibraryLoad
	// Sweep 非 nil 时进入参数扫参模式（§P2）：全库战法 × 出场/门槛参数网格自动寻优，
	// 触发一次性预计算 + 逐组合廉价统一出场模拟，产出排名表与 SWEEP_JSON。
	// English: when set, run the parameter sweep optimizer (see sweep.go).
	Sweep *SweepConfig
	// CandidateID > 0 且 Strategy=pattern 时：直接从候选行构造单条形态规则回放，
	// 不依赖 applied_patterns.json（待审批候选也有回测通道，§8.6-B）。
	// English: when set with Strategy=pattern, build one rule from the candidate row itself —
	// proposed candidates get a replay path without requiring library approval.
	CandidateID int64
	// Screen 非空时以质控筛选股票池替代全部 StockCodes()（再叠加 MaxStocks 截断）：
	// 全量回测默认剔除 ST/退市/多年亏损/地量股，而非 maxstocks=300 的字母序傻截。
	// English: when set, run on the quality-screened universe instead of all StockCodes(),
	// so full-market replays drop ST/delisted/multi-year-loss/illiquid names.
	Screen *store.StockScreen
	// ThrottleMs 逐股节流（毫秒/只）：>0 时每处理完一只股票 sleep 该时长，摊平全量回放
	// 对服务器的瞬时 CPU/内存挤压（2 核 4G 机器全池回放会触发内存熔断抢占）。0=不节流。
	// English: per-stock throttle in ms — sleeps between stocks to flatten instantaneous CPU/mem
	// pressure during full-universe replay on small boxes. 0 = no throttling.
	ThrottleMs int
	// Concurrency §BATCH-BT-PARALLEL（2026-11-29 owner 裁决「research 都并发」）：
	// 适配器级并发上限（>1 且适配器≥2 时生效；硬钳 1..3）。每 worker 独立装配
	// 分钟/财务/序列三源，收尾读数聚合回父级——聚合语义与串行逐字节同口径。
	// English: bounded adapter-level concurrency; per-worker input sources, readouts merged.
	Concurrency int
	// RiskFreeRate §WS-D D3 无风险利率（年化，小数）：Sharpe 日频口径 (mean(R_daily)−rf/252)/std×√252。
	// 默认 0（A 股保守口径）；参考可配国债利率如 0.02。English: §WS-D D3 annual risk-free rate used in
	// the daily-frequency Sharpe formula; default 0, a reasonable A-share reference is ~0.02.
	RiskFreeRate float64
	// PointInTime §WS-D D-2 时点股票池：**缺省开**（owner 裁决 2026-09-26「幸存者偏差开关：
	// 开，默认打开」）。nil=开；显式 false 才退回"今天在市的票"旧口径。置真时以回测起始日
	// "当时点已上市且未退市"的股票池（store.UniverseAt(o.Start)，含退市样本消除幸存者偏差）
	// 替代全量 StockCodes()——数据前提是 dataload §B4-META 已回填 list_date/delist_date；
	// 元数据覆盖为 0 时本闸把降级抬成**可见读数**（报告首行池口径声明），不静默空跑。
	// English: §WS-D D-2 point-in-time universe — ON by default (owner ruling 2026-09-26);
	// explicit false opts back into the survivorship-biased "today-listed" pool. Empty metadata
	// coverage degrades loudly (pool-basis line in the report), never silently.
	PointInTime *bool
	// Codes 非空时直接作为回放股票池（跳过 StockCodes/质控/时点三条池解析路径）。
	// strategy-survey 用它把排摸窗口/池与研究面板装配钉在同一份清单上，保证成分因子健康度
	// 与回放结果口径一致。English: explicit universe, bypassing DB pool resolution (survey uses this).
	Codes []string
	// IncludeDisabled 为真时战法库**停用**条目也建适配器参与回放。
	// 仅供 strategy-survey 排摸全库；生产 backtest-strategy/library_replay 保持默认 false，
	// 行为与旧版逐字节一致（只回放启用规则）。
	// English: when true, disabled library rules are replayed too (survey-only; default false keeps
	// the production behavior unchanged).
	IncludeDisabled bool
	// DB 调用方已持有的研究库连接：非 nil 时直接复用、不再按 DBPath 二次 Open，
	// 避免同进程双连接抢锁（strategy-survey 在 main 里已 Open）。
	// English: reuse a caller-owned connection instead of opening DBPath again.
	DB *store.DB
	// Backtest §回测自动增强 A0：动态滑点/流动性约束/Pareto 寻优配置（payload.backtest 注入）。
	// nil 或 Enabled=false = 行为与增强前完全一致（固定 5bp、无流动性门控、无 Pareto 段）。
	// English: backtest enhancement config injected via task payload; nil/disabled keeps the
	// legacy fixed-5bp behavior byte-for-byte.
	Backtest *config.BacktestConfig

	// slip 运行期滑点上下文（Run/runSweep 每战法装配一次，非配置项；nil=旧行为）。
	// English: runtime slippage context assembled per strategy during a run (not a config field).
	slip *slipCtx
	// fallbackPeers 运行期兜底互斥的"兄弟战法"清单（collect/runSweep 各装配一次，非配置项）：
	// 实盘 agent.go 的 `len(sigs) == 0 &&` 是**同标的同一轮**跨战法状态，逐战法独立跑的回放
	// 天生看不到它。这里把同批次构建的其它适配器交给兜底档适配器回查，量出的才是"实盘真由
	// 动量下单的那批票"。清单来自同一份 ads（排摸 IncludeDisabled=true 时停用库规则也算兄弟），
	// 偏差方向是动量入场数偏少——保守侧，见 momentumAdapter 残余近似 3。
	fallbackPeers []adapter
	// minuteSrc §MINUTE-K 运行期真 5 分钟 MACD 来源（collect/runSweep 各装配一次，非配置项）：
	// nil = 研究库没有 minute_klines（旧库/未回填）⇒ 动量判档整体退回日线近似，输出与升级前
	// 逐字节一致。装配点见 applyMinuteScope。
	minuteSrc *storeMinuteMACD
	// poolNote §B4-PIT 运行期池口径读数（collect 装配一次，非配置项）：本轮股票池到底是不是
	// 时点口径、降级时为什么降级——随报告首行出门，引用数字的人与前提同屏。
	poolNote string
	// pitDegraded §B4-PIT：本轮无法建立时点池（元数据空/Start 空/显式关闭 PIT）。
	// 与 poolNote 同步出门并写进 EVIDENCE_JSON，阻止降级样本被自动晋级。
	pitDegraded bool
	// seriesSrc §REPLAY-INPUTS 2026-11-28（档 1）：整段序列一次装配的来源（nil=未启用）。
	// 装配点与 finaSrc 同一处（collect 里 newFinaProvider 旁边），注入点与 applyFinaScope 同一批
	// 调用点——两处分开写迟早漏一处，漏的那处表现是"这条腿今天没参与而读数看着正常"。
	seriesSrc *seriesSource
	// marketNote §REPLAY-INPUTS 报告头一行：本轮"市场级输入"到底接上了什么、哪些是代理、
	// 哪些带值还没标定。引用回测数字的人必须先看到前提——
	// "fac_176 的 ConceptHeat 其实是板块净流入代理"这种事实如果只在源码注释里，
	// 三个月后审批表上没人想得到（§CONCEPT-HEAT-LINEAR 的教训就是这个形状）。
	marketNote string
	// finaSrc §B2 运行期财务输入源（collect/runSweep 各装配一次，非配置项）：
	// 因子规则回放逐股喂"判定日可见"的财报（与实盘 finaCache 同一份裁决函数）。
	// nil＝不喂（财务腿按缺失计入），§B2-FINA 读数行会如实说"未装配"。装配点见 applyFinaScope。
	finaSrc *finaProvider
	// workerAds §BATCH-BT-PARALLEL 运行期（非配置项）：并发 worker 自己重建的整套适配器
	//（含兜底兄弟），键=adapterID。串行路径不使用。
	workerAds map[string]adapter
}

// PITEnabled §B4-PIT（owner 裁决 2026-09-26）：时点股票池是否生效——nil（未配置）→ 默认开；
// 显式 false 才关。判定姿势与 config.EnforceT1Enabled 同款。
// English: §B4-PIT — point-in-time universe is enabled unless explicitly set false (nil = on).
func (o *Options) PITEnabled() bool {
	return o.PointInTime == nil || *o.PointInTime
}

// minuteMACDScale 动量口径使用的分钟周期：与实盘 fetchMinuteKLine 的 scale=5 同一数字。
const minuteMACDScale = 5

// applyMinuteScope 逐股把分钟口径来源注入动量适配器（非动量适配器静默跳过）。
// tsCode 空串＝本轮没有分钟来源（src 为 nil 时同样传空），适配器据此判定"只能走日线近似"。
func (o *Options) applyMinuteScope(ad adapter, tsCode string) {
	ms, ok := ad.(minuteMACDScoped)
	if !ok {
		return
	}
	if o.minuteSrc == nil {
		ms.setMinuteScope(nil, "")
		return
	}
	ms.setMinuteScope(o.minuteSrc, tsCode)
}

// minuteCoverageNote 装配收尾的覆盖率读数（nil 来源 = 整轮都是日线近似）。
func (o *Options) minuteCoverageNote() string {
	if o.minuteSrc == nil {
		return "动量/N形 MACD 口径：日线近似（研究库无 minute_klines，未回填）"
	}
	looks, hits, queries, pct := o.minuteSrc.coverageStats()
	return fmt.Sprintf("动量/N形 MACD 口径：真 5 分钟 %d/%d 判档日（%.1f%%），其余退回日线近似；查库 %d 次（缓存命中 %d 次）",
		hits, looks, pct, queries, looks-queries)
}

// setFallbackPeers 装配兜底互斥的兄弟清单：同一批适配器里**非兜底档**的那些。
// 兜底档之间不互为兄弟（实盘由同一条 if 分支产出，互不占用名额）。
func (o *Options) setFallbackPeers(ads []adapter) {
	peers := make([]adapter, 0, len(ads))
	for _, ad := range ads {
		if fb, ok := ad.(fallbackTierAdapter); ok && fb.FallbackTier() {
			continue
		}
		peers = append(peers, ad)
	}
	o.fallbackPeers = peers
}

// hasFallbackTier 本批适配器里是否存在兜底档战法（决定要不要为它装配兄弟清单）。
func hasFallbackTier(ads []adapter) bool {
	for _, ad := range ads {
		if fb, ok := ad.(fallbackTierAdapter); ok && fb.FallbackTier() {
			return true
		}
	}
	return false
}

// DefaultDB 研究库默认路径：QUANT_DATA_DIR 优先，否则 ~/.quant-trading-v2/trading.db
// （与 research/scheduler 的 defaultDB 同一约定）。
func DefaultDB() string {
	if d := os.Getenv("QUANT_DATA_DIR"); d != "" {
		return filepath.Join(d, "trading.db")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".quant-trading-v2", "trading.db")
}

// defaultDataDir 战法库默认目录（applied_factors.json/applied_patterns.json 所在，与数据目录一致）。
func DefaultDataDir() string {
	if d := os.Getenv("QUANT_DATA_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".quant-trading-v2")
}

// strategyNeedsIndustry 判断战法是否依赖行业板块数据：dragon 的 F2 共振/溢价对标、
// dragon_return 的"板块前2+RPS"前提都吃板块输入。无板块数据时两者理论上限≈62~65，
// 恒低于 70/Pass 触发线——回放必须自动装配行业涨幅，否则这两法永远零触发。
// English: dragon/dragon_return need sector context; without it their max score stays under
// the trigger line, so replay auto-enables industry assembly whenever they are selected.
func strategyNeedsIndustry(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "dragon", "dragon_return":
		return true
	}
	return false
}

// newAdapter 根据参数构建对应战法适配器。
// 关键：必须给策略注入 config.Manager（否则 strategyCfg() 返回全零配置，
// 所有权重/倍数为 0，导致 total 恒 0、永不触发）。这里用 NewManager("") 取得出厂默认配置。
func newAdapter(name string, industry bool, d1 float64) (adapter, error) {
	cfgMgr := config.NewManager("") // 空路径=仅内存默认配置，不写配置文件
	sc := cfgMgr.Get().Strategy
	switch strings.ToLower(name) {
	case "double_bump":
		return &doubleBumpAdapter{st: double_bump.New(cfgMgr), cfg: &sc.DoubleBump}, nil
	case "dragon":
		return &dragonAdapter{st: dragon.New(cfgMgr), cfg: &sc.Dragon}, nil
	case "dragon_return":
		return &dragonReturnAdapter{st: dragon_return.New(cfgMgr), cfg: &sc.DragonReturn, forceLeader: industry}, nil
	case "n_shape":
		return &nShapeAdapter{st: n_shape.New(cfgMgr, nil), cfg: &sc.NShape, d1Score: d1}, nil
	case "momentum":
		// 动量：无策略对象，直接喂实盘打分函数 MomentumScore（近似口径见 momentumAdapter 注释）。
		return &momentumAdapter{cfg: sc.Momentum, curIdx: -1}, nil
	default:
		return nil, fmt.Errorf("未知战法: %s", name)
	}
}

// ── 已应用战法回测适配器（阶段3.4：applied_factors.json / applied_patterns.json）──

// ruleEvalAdapter 因子/形态规则回测适配器：直接复用实盘 FactorStrategy / PatternStrategy 的
// Evaluate 逻辑（seriesFromKLines 由日K计算因子 → 时间序列分位×权重×方向 / [min,max) 条件解释），
// 与 8a/8b 实盘同一套打分口径；§B2 起因子侧还把"判定日可见"的财报喂进 md.Fina（与实盘 finaCache
// 共享同一份可见性/新鲜度裁决），"同一套打分口径"从"只对价量成立"补齐到含财务成分的规则。
// 退出用通用移动止盈+超期（与实盘未知战法回退 genericTrailingExit 同口径）。
// 每条启用规则一个 adapter 实例，结果按规则名分组统计。
// English: factor/pattern rule backtest adapters — reuses the live FactorStrategy/PatternStrategy
// Evaluate (factors computed from daily bars; percentile×weight×direction scoring or [min,max) condition
// interpretation), identical to the 8a/8b live path. Exits use the generic trailing-stop + timeout,
// matching the live fallback for unknown strategies. One adapter per enabled rule; results group by name.
type ruleEvalAdapter struct {
	name   string // 规则显示名（如 "因子战法#1"）
	ruleID string // 规则唯一 ID（fac_<n>/pat_<n>；扫参审批回写参数覆盖的定位键）
	fs     *factor.FactorStrategy
	ps     *pattern.PatternStrategy
	// §P2-d 规则级出场覆盖（扫参审批写入 applied_*.json；nil=用全局默认 8%/15 天）。
	trailOverride *float64
	holdOverride  *int
	// §B2 财务输入注入态（逐股由 applyFinaScope 装配）：finaSrc=nil 或 finaCode="" 时不喂，
	// Evaluate 拿到的 md.Fina 与升级前逐字节一致（Fina 恒 nil → 财务因子按 NaN 跳过成分）。
	finaSrc  *finaProvider
	finaCode string

	// §REPLAY-INPUTS 2026-11-28（档 1）：整段序列一次装配的输入面。
	// src=nil 或 series=nil 时**回落下面的旧 K 线路径**（逐日 seriesFromKLines），
	// 行为与升级前逐字节一致——这样"输入面没接上"是可回退的降级，不是坏掉。
	// 回落计数随报告头出门（assemble_fallback=），绝不静默：静默的表现是
	// 情绪/市场级腿一整天不参与而数字看着正常，正是 fac_172 那批规则的原始症状。
	src    *seriesSource
	series *factorlib.StockSeries
}

// setFinaScope 实现 finaScoped：逐股装配财务输入源与当前票代码（装配点每次换票都调）。
func (a *ruleEvalAdapter) setFinaScope(p *finaProvider, tsCode string) {
	a.finaSrc, a.finaCode = p, tsCode
}

// setSeriesScope 实现 seriesScoped：换票时取该票的整段序列（同票重复调用是常量时间）。
// 取不到（装配失败 / src 为空）就把 series 置空 ⇒ Trigger 自动回落旧路径。
func (a *ruleEvalAdapter) setSeriesScope(src *seriesSource, tsCode string) {
	a.src = src
	a.series = src.useStock(tsCode)
}

// Name 返回规则显示名（如"因子战法#1"/"形态战法#2"），作为回测报告的分组键。
func (a *ruleEvalAdapter) Name() string { return a.name }

// kindProvider 可选接口：返回规则 ID（内置战法无此实现）。
type kindProvider interface{ Kind() string }

// Kind 返回规则唯一 ID（fac_<n>/pat_<n>），扫参排名落库与审批定位用。
func (a *ruleEvalAdapter) Kind() string { return a.ruleID }

// Trigger 用截止当日（含）的日K构造 StockMarketData，走实盘 Evaluate 判定是否触发买入。
// English: builds StockMarketData from bars up to the day and runs the live Evaluate as the trigger.
func (a *ruleEvalAdapter) Trigger(klines []data.KLine, prevClose, _ float64) (map[string]float64, bool) {
	if len(klines) < 30 {
		return nil, false // 与实盘同门槛：K线不足 30 根不打分
	}
	last := klines[len(klines)-1]
	md := &strategy_engine.StockMarketData{KLines: klines}
	// §B2（owner 裁决 2026-09-26「因子回放要不要喂财务数据：要」）：因子规则补上"判定日可见"
	// 的财务腿——裁决全走与实盘 finaCache 共享的 strategy_engine 函数（ann_date≤判定日、
	// 过旧停用、查库失败按缺失），回放数字从此回答"实盘机制那天会怎么打分"。
	// 未装配（finaSrc=nil）时 Fina 保持 nil，与升级前行为逐字节一致。
	// 形态规则不喂：pattern.seriesFromKLines 只有价量字段，Fina 无人消费。
	// English: §B2 — feed the factor rule the report visible on the judgment day via the same
	// shared predicates the live cache uses; unassembled stays byte-identical to pre-upgrade.
	if a.fs != nil && a.finaSrc != nil && a.finaCode != "" {
		md.Fina = a.finaSrc.visibleFina(a.finaCode, last.Date)
	}
	var eval *strategy.Evaluation
	var err error
	if a.fs != nil {
		// §REPLAY-INPUTS 档 1：优先走"整段序列 + as-of 索引"，情绪/涨停微结构/市场级标量
		// 从此在回放里有输入（旧路径的 StockMarketData 里压根没有这些列）。
		// 判定日在序列里找不到（停牌/区间外）⇒ 回落旧路径并计数，
		// 绝不"用序列最后一根"顶班——那是拿区间末尾的读数给中间某天打分（前视）。
		idx := -1
		if a.src != nil && a.series != nil {
			idx = a.src.asIndexOf(last.Date)
		}
		switch {
		case idx >= 0:
			a.src.hits++
			eval, err = a.fs.EvaluateSeries("", a.series, idx)
		default:
			// 回落旧路径。计数只在 src 存在时做——src=nil 是"本轮回放没启用整段装配"
			// （既有测试与旧调用方都是这个形态），拿 nil 接收器去加计数就是 panic，
			// 而"只读观测腿不许有停机权限"是本仓的铁律（11-19 那次只读探针带走整轮）。
			if a.src != nil {
				if a.series == nil {
					a.src.assembleFallback++ // 整段没装配上（换票失败）
				} else {
					a.src.skips++ // 装配上了但今天这根不在序列里
				}
			}
			eval, err = a.fs.Evaluate("", md)
		}
	} else {
		eval, err = a.ps.Evaluate("", md)
	}
	if err != nil || eval == nil || !eval.Pass {
		return nil, false
	}
	// 入场评分明细：阶段最高价基准（Exit 中逐日抬高）。
	// score：因子规则带复合总分供扫参门槛过滤；形态规则是区间命中、无连续分 → -1 标记跳过该维。
	sc := -1.0
	if a.fs != nil {
		sc = eval.TotalScore
	}
	return map[string]float64{"highest_price": last.Close, "score": sc}, true
}

// Exit 通用移动止盈 + 超期离场（与 combat_agent.genericTrailingExit 同口径）：
// 阶段高点逐日抬高（EntryMeta 复用同一 map），从高点回撤 ≥8% 且曾盈利 → 减仓级平仓；
// 持仓超 15 日未完成形态 → 超期平仓。
// English: generic trailing stop + timeout (same semantics as the live fallback): raises the stage high
// daily via the shared EntryMeta map, exits on an ≥8% drawdown from a profitable high or a 15-day timeout.
func (a *ruleEvalAdapter) Exit(ctx *strategy.ExitContext, dailyK []strategy.KLine) (*strategy.ExitResult, bool) {
	// §P2-d 规则级出场参数优先（扫参审批），缺省回退全局 8%/15 天。
	// §GAP2.2 修复：缺省 trailLimit 必须是负号语义（回撤达 -8% 才触发），与实盘
	// genericTrailingExitWith（combat_agent/position_exits.go: trail <= -trailPct）同口径。
	// 旧实现缺省 +8.0：stageHigh 先抬含现价 → trail 恒 ≤0 → 任何曾盈利持仓当日即被"移动止盈"平仓，
	// 未获扫参覆盖的库规则夜间回放胜率/持仓天数严重失真。
	trailLimit := -8.0
	if a.trailOverride != nil && *a.trailOverride > 0 {
		trailLimit = -*a.trailOverride
	}
	holdLimit := 15
	if a.holdOverride != nil && *a.holdOverride > 0 {
		holdLimit = *a.holdOverride
	}
	return genericReplayExit(ctx, trailLimit, holdLimit)
}

// genericReplayExit 通用移动止盈 + 超期离场的**唯一实现**（实盘 combat_agent.genericTrailingExit
// 同口径），供没有专属 CheckExit 的战法复用：库规则（ruleEvalAdapter）与动量（momentumAdapter）。
// trailLimit 传**负号语义**（-8 ＝ 从阶段高点回撤 8% 触发），holdLimit 为超期天数。
// English: the single generic trailing-stop + timeout exit reused by adapters without their own
// CheckExit; trailLimit keeps the live negative-sign semantics.
func genericReplayExit(ctx *strategy.ExitContext, trailLimit float64, holdLimit int) (*strategy.ExitResult, bool) {
	cost, price := ctx.CostPrice, ctx.CurPrice
	if cost <= 0 || price <= 0 {
		return nil, false
	}
	stageHigh := cost
	if h, ok := ctx.EntryMeta["highest_price"]; ok && h > stageHigh {
		stageHigh = h
	}
	if price > stageHigh {
		stageHigh = price
		ctx.EntryMeta["highest_price"] = stageHigh // 抬高并随 ctx 持续到后续交易日
	}
	// 移动止盈：阶段高点回撤达阈值（且曾盈利）→ 平仓保护利润
	if trailPct := (price - stageHigh) / stageHigh * 100; trailPct <= trailLimit && stageHigh > cost {
		return &strategy.ExitResult{Reason: "回撤止损(移动止盈)", Priority: strategy.P2}, true
	}
	// 超期：持仓超上限强制离场
	if ctx.EntryAt != "" {
		if entryDate, err := time.Parse("2006-01-02", ctx.EntryAt); err == nil {
			if days := int(ctx.Now.Sub(entryDate).Hours() / 24); days >= holdLimit {
				return &strategy.ExitResult{Reason: "持仓超期离场", Priority: strategy.P3}, true
			}
		}
	}
	return nil, false
}

// LibraryLoad 一次回放对「战法库」这条输入的实际读数（§LIB-GATE 出门事实）。
// 为什么要单独有这一个结构：库里几条规则、这些条数是从哪个目录读来的、读不到时到底为什么读不到，
// 过去只出现在日志首行的一句话里——而引用数字的人读的是结果表，不是日志。2026-09-25 全量重算就
// 因此把"这台机器没有线上战法库时动量能拿多少单"（144,420）当成了"线上跑完一轮"的数字（真值
// 67,925，差 2.1×）。读数随报告头一行与排摸产物 JSON 一起出门，读者拿不到"没带库"这条前提就没法
// 误用数字。
// English: what the library input actually resolved to (dir, dir source, rule counts, and — when
// zero — *why*). Numbers must travel with the premise they were produced under.
type LibraryLoad struct {
	Dir      string `json:"dir"`             // 解析后的库目录（空=未指定）
	DirFrom  string `json:"dir_from"`        // 目录来源：explicit（调用方给的）| env（QUANT_DATA_DIR）| home_default（机器缺省）| unset
	EntriesF int    `json:"entries_factor"`  // 因子库文件里的条目数（含停用，过滤前）
	EntriesP int    `json:"entries_pattern"` // 形态库文件里的条目数（含停用，过滤前）
	// EnabledF/EnabledP＝文件里**标记为启用**的条目数。与 Entries（有没有东西）和 Rules（建成几条
	// 适配器）三档一起，才把"零条"的四种成因区分开（见 ruleFileReason）。
	EnabledF int `json:"enabled_factor"`
	EnabledP int `json:"enabled_pattern"`
	RulesF   int `json:"factor_rules"`  // 真正建成回放适配器的因子规则数（过滤后）
	RulesP   int `json:"pattern_rules"` // 真正建成回放适配器的形态规则数（过滤后）
	// ZeroReason 非空＝本轮声明要跑库规则却一条都没加载到，成因逐字点名（各态不得压成一个"空"），
	// 并**带侧名前缀**（factor: / pattern:，all 模式两侧都空时两条拼在一起）：
	// dir_unset / file_missing / file_unreadable / file_blank / no_entries / all_disabled / no_usable_rule。
	ZeroReason string `json:"zero_reason,omitempty"`
	// Gate 出门时的门状态：enforced（零条即判红）/ waived（显式放行）/ ok（有条目，门未触发）/
	// not_applicable（单内置战法回放，本来就不读库）/ candidate_direct_exempt（候选直读，与库无关）。
	Gate string `json:"gate"`
}

// String 把读数压成一行可 grep 的出门文本（报告头与夜间任务 result_text 共用一份，不两处各写）。
func (l LibraryLoad) String() string {
	if l.ZeroReason != "" {
		return fmt.Sprintf("战法库读数：dir=%s 来源=%s 因子=%d 形态=%d 成因=%s 门=%s",
			l.Dir, l.DirFrom, l.RulesF, l.RulesP, l.ZeroReason, l.Gate)
	}
	return fmt.Sprintf("战法库读数：dir=%s 来源=%s 因子=%d 形态=%d（文件条目 %d/%d，其中启用 %d/%d）门=%s",
		l.Dir, l.DirFrom, l.RulesF, l.RulesP, l.EntriesF, l.EntriesP, l.EnabledF, l.EnabledP, l.Gate)
}

// resolveDirFrom 判定库目录的来源（"读到了什么"必须连"从哪读的"一起出门）。
// Options.DataDir 由调用方装配，命令行/单子命令的缺省值是空串，故这里只能按"非空即调用方给的"
// 判第一档，其余两档按环境变量与机器缺省目录逐字比对。
func resolveDirFrom(dataDir string) string {
	if dataDir == "" {
		return "unset"
	}
	if env := os.Getenv("QUANT_DATA_DIR"); env != "" && filepath.Clean(env) == filepath.Clean(dataDir) {
		return "env"
	}
	if filepath.Clean(DefaultDataDir()) == filepath.Clean(dataDir) {
		return "home_default"
	}
	return "explicit"
}

// ruleFileReason 在"一条规则都没加载到"时点名字面成因。四种"空"是**四件不同的事**，修法各异：
//   - dir_unset / file_missing / file_unreadable：目录没给或指错（研究机上最常见的形态＝根本没带上
//     线上库副本，正是 2026-09-25 那次数值误用的现场）→ 换目录或走 survey_live_rules.sh 只读副本；
//   - file_blank：文件存在但零字节（写入被截断／部署链只建了空壳）→ 查落库那一腿；
//   - no_entries：文件是合法 JSON 数组但里面没条目 → 等审批链产出；
//   - all_disabled：有条目但全部标记停用 → 有人手工停用了战法，是**业务事实**不是故障；
//   - no_usable_rule：有启用条目却一条都建不出适配器（条目自身因子集为空＝历史遗留脏数据）→ 修数据。
//
// 压成一句"库为空"等于没报：五种情况下该跑的命令完全不同。
// English: names the literal cause of a zero-rule load; the five cases need different remedies,
// so they must not collapse into one "empty library" string.
func ruleFileReason(dataDir, fileName string, entries, enabled, built int) string {
	if dataDir == "" {
		return "dir_unset"
	}
	st, err := os.Stat(filepath.Join(dataDir, fileName))
	if err != nil {
		if os.IsNotExist(err) {
			return "file_missing"
		}
		return "file_unreadable"
	}
	if st.Size() == 0 {
		return "file_blank"
	}
	switch {
	case entries == 0:
		return "no_entries"
	case enabled == 0:
		return "all_disabled"
	case built == 0:
		return "no_usable_rule"
	}
	return "unknown" // 到不了：三档读数都非零时门在上一行就放行了。到得了就是读数与装配脱钩，如实报
}

// libraryGate §LIB-GATE 的唯一判红口：声明要跑库规则却零条即错误，除非显式放行。
// wantF/wantP 由调用分支决定（all=两侧都要、factor 只要因子、pattern 只要形态），
// 缺省即红＝**放行必须是显式动作**，与本仓所有运维脚本"缺省只预览"同一方向。
func (o *Options) libraryGate(ll *LibraryLoad, wantF, wantP bool) error {
	ll.DirFrom = resolveDirFrom(o.DataDir)
	if ll.RulesF+ll.RulesP > 0 {
		ll.Gate = "ok"
		return nil
	}
	// 成因按声明要的两侧各判一次，**各带侧名前缀**拼起来——只跑 factor 时不许被形态库文件缺失带红
	// （反之亦然）；而 all 模式两侧都空时，去掉前缀去重会把"两侧都判过"这件事抹掉（读者以为只有一侧空）。
	why := ""
	if wantF && ll.RulesF == 0 {
		why = "factor:" + ruleFileReason(o.DataDir, "applied_factors.json", ll.EntriesF, ll.EnabledF, ll.RulesF)
	}
	if wantP && ll.RulesP == 0 {
		r := "pattern:" + ruleFileReason(o.DataDir, "applied_patterns.json", ll.EntriesP, ll.EnabledP, ll.RulesP)
		if why == "" {
			why = r
		} else {
			why = why + "+" + r
		}
	}
	ll.ZeroReason = why
	if o.AllowEmptyLibrary {
		ll.Gate = "waived"
		return nil
	}
	ll.Gate = "enforced"
	return fmt.Errorf("战法库零条启用规则，回放判红（%s）：目录 %s（来源 %s）下按实盘口径加载到 因子 %d 条 / 形态 %d 条。"+
		"绝不静默按「0 条线上战法」跑完整轮——那样出门的数字回答的是「线上没有战法时会怎样」，不是「线上跑完一轮」。"+
		"修法是显式表态：要跑线上战法就 --datadir 指到真有 applied_factors.json/applied_patterns.json 的目录"+
		"（研究机走 scripts/survey_live_rules.sh 那份只读副本）；确实要在空库上跑就加 --allow-empty-library",
		why, o.DataDir, ll.DirFrom, ll.RulesF, ll.RulesP)
}

// libScan loadRuleAdapters 的三档读数：文件里的条目数 / 其中启用数 / 真正建成适配器数。
// 为什么要三档而不是"成功条数"一个数：判红要说清"为什么零条"，一档分不清"没文件""有文件没条目"
// "有条目全停用""启用条目自身是脏数据"（见 ruleFileReason）。
type libScan struct {
	Entries int
	Enabled int
	Built   int
}

// loadRuleAdapters 从战法库加载规则，每条规则一个 adapter（kind: factor|pattern）。
// includeDisabled=true 时停用条目也建适配器（strategy-survey 全库排摸用）；
// 生产回放路径恒传 false = 只加载启用规则，与旧行为一致。
// 第二个返回值 libScan 是**过滤前后各档读数**（条目 / 启用 / 建成）：§LIB-GATE 要靠它把"没文件"
// "文件是空的""有条目但全停用""启用条目自身没带因子集"分成四种成因点名，只回一个切片就得不出区分。
// English: also returns per-stage counts (entries / enabled / built) so a zero-rule load can be
// reported with its actual cause instead of a bare "empty library".
func loadRuleAdapters(kind, dataDir string, includeDisabled bool) ([]adapter, libScan, error) {
	switch strings.ToLower(kind) {
	case "factor", "factor_rules", "applied_factors":
		// §P2-d：直接读库条目以携带规则级出场覆盖（扫参审批后回测立即生效）；
		// English: read library entries directly so sweep-approved exit overrides apply to replays.
		entries, err := research.ListAppliedFactorRules(dataDir)
		if err != nil {
			return nil, libScan{}, err
		}
		scan := libScan{Entries: len(entries)}
		out := make([]adapter, 0, len(entries))
		for i := range entries {
			e := &entries[i]
			if e.Enabled {
				scan.Enabled++
			}
			if (!e.Enabled && !includeDisabled) || len(e.Factors) == 0 {
				continue
			}
			r := &factor.ActiveRule{
				ID: e.ID, Name: e.Name, CandID: e.CandID,
				Rule: factor.Rule{
					Factors: e.Factors, Weights: e.Weights, Directions: e.Directions,
					BuyThreshold: e.BuyThreshold,
				},
			}
			ad := &ruleEvalAdapter{name: r.Name, ruleID: r.ID,
				fs: func() *factor.FactorStrategy { f := factor.New(); f.SetRules([]*factor.ActiveRule{r}); return f }()}
			if e.ExitTrailPct > 0 {
				ad.trailOverride = &e.ExitTrailPct
			}
			if e.ExitMaxHoldDays > 0 {
				h := e.ExitMaxHoldDays
				ad.holdOverride = &h
			}
			out = append(out, ad)
		}
		scan.Built = len(out)
		return out, scan, nil
	case "pattern", "pattern_rules", "applied_patterns":
		// §P2-d：同因子分支，直读条目以携带扫参审批的出场覆盖。
		pentries, perr := research.ListAppliedPatternRules(dataDir)
		if perr != nil {
			return nil, libScan{}, perr
		}
		pscan := libScan{Entries: len(pentries)}
		out := make([]adapter, 0, len(pentries))
		for i := range pentries {
			e := &pentries[i]
			if e.Enabled {
				pscan.Enabled++
			}
			if (!e.Enabled && !includeDisabled) || len(e.Conds) == 0 {
				continue
			}
			ap := &pattern.ActivePattern{ID: e.ID, Name: e.Name, CandID: e.CandID}
			for _, cd := range e.Conds {
				ap.Conds = append(ap.Conds, pattern.Cond{Factor: cd.Factor, Min: cd.Min, Max: cd.Max})
			}
			ad := &ruleEvalAdapter{name: ap.Name, ruleID: ap.ID,
				ps: func() *pattern.PatternStrategy {
					p := pattern.New()
					p.SetRules([]*pattern.ActivePattern{ap})
					return p
				}()}
			if e.ExitTrailPct > 0 {
				ad.trailOverride = &e.ExitTrailPct
			}
			if e.ExitMaxHoldDays > 0 {
				h := e.ExitMaxHoldDays
				ad.holdOverride = &h
			}
			out = append(out, ad)
		}
		pscan.Built = len(out)
		return out, pscan, nil
	}
	return nil, libScan{}, fmt.Errorf("未知战法库类型: %s", kind)
}

// buildAdapters 按 Options 构建回放适配器集合：形态候选直读 / all 全库（库规则+四大内置）/
// factor|pattern 单库类型 / 单战法。返回适配器列表与行业板块装配开关
// （显式 Industry 或任一入选战法依赖板块，见 strategyNeedsIndustry）。
// English: builds the adapter set per mode and reports whether sector data must be assembled.
func (o *Options) buildAdapters(db *store.DB) ([]adapter, bool, error) {
	var ads []adapter
	// 行业板块装配开关：显式 Industry 或任一入选战法依赖板块（见 strategyNeedsIndustry）。
	useIndustry := o.Industry
	needsInd := func(names ...string) {
		for _, n := range names {
			if strategyNeedsIndustry(n) {
				useIndustry = true
			}
		}
	}
	if o.CandidateID > 0 && strings.EqualFold(o.Strategy, "pattern") {
		// 候选直读模式（§8.6-B）：候选 Factors JSON 即 []PatternCond（与 ApplyPatternRule 同映射），
		// 构造单条规则走与实盘一致的 Evaluate 回放；战法库为空/未审批均不影响。
		// English: candidate-direct mode — build a single rule from the candidate row and replay it.
		// 候选直读**不受库门约束**（它回放的是一条未审批候选，与线上战法库有没有内容无关），
		// 但门状态照样在分支入口就落定——下面的"无条件集跳过"提前返回也要带着它出门，
		// 否则读者拿到的是一个门状态空白、无从判断与库的关系的读数。
		o.Library = LibraryLoad{Gate: "candidate_direct_exempt", Dir: o.DataDir, DirFrom: resolveDirFrom(o.DataDir)}
		c, cerr := db.CandidateByID(o.CandidateID)
		if cerr != nil {
			return nil, false, fmt.Errorf("读取候选 #%d 失败: %w", o.CandidateID, cerr)
		}
		var conds []research.PatternCond
		if jerr := json.Unmarshal([]byte(c.Factors), &conds); jerr != nil {
			return nil, false, fmt.Errorf("解析候选条件失败: %w", jerr)
		}
		if len(conds) == 0 {
			log.Printf("候选 #%d 无条件集，跳过回放", c.ID)
			return nil, false, nil
		}
		rule := &pattern.ActivePattern{
			ID:     "pat_" + strconv.FormatInt(c.ID, 10),
			Name:   "形态战法#" + strconv.FormatInt(c.ID, 10),
			CandID: c.ID,
		}
		for _, cd := range conds {
			rule.Conds = append(rule.Conds, pattern.Cond{Factor: cd.Factor, Min: cd.Min, Max: cd.Max})
		}
		ps := pattern.New()
		ps.SetRules([]*pattern.ActivePattern{rule})
		ads = []adapter{&ruleEvalAdapter{name: rule.Name, ruleID: rule.ID, ps: ps}}
		log.Printf("候选直读回放：%s 条件=%d", rule.Name, len(rule.Conds))
	} else if strings.EqualFold(o.Strategy, "all") {
		fa, fsc, ferr := loadRuleAdapters("factor", o.DataDir, o.IncludeDisabled)
		if ferr != nil {
			return nil, false, ferr
		}
		pa, psc, perr := loadRuleAdapters("pattern", o.DataDir, o.IncludeDisabled)
		if perr != nil {
			return nil, false, perr
		}
		// §LIB-GATE：all 模式声明"跑库规则 + 内置五形态"，库侧读数必须先落进出门事实再过判红门。
		// 判据用库侧两档之和——**不是**下面拼完内置战法后的 len(ads)：旧代码在 append 之后
		// 才判 `len(ads)==0`，而 builtins 恒有 5 条，那个分支永远走不到，库空时既不进日志也不报错，
		// 这正是"静默按零条线上战法跑完整轮"能存在的结构原因。
		// English: the gate reads the library-side counts, not the post-builtin aggregate — the old
		// `len(ads)==0` check sat after five builtins were appended and could never fire.
		o.Library = LibraryLoad{
			Dir:      o.DataDir,
			EntriesF: fsc.Entries, EnabledF: fsc.Enabled, RulesF: len(fa),
			EntriesP: psc.Entries, EnabledP: psc.Enabled, RulesP: len(pa),
		}
		if gerr := o.libraryGate(&o.Library, true, true); gerr != nil {
			return nil, false, gerr
		}
		ads = append(fa, pa...)
		// 四大手写战法 + 动量一并纳入 all 回放（dragon/double_bump/dragon_return/n_shape/momentum）：
		// "几个形态战法不进回测"的另一含义——它们此前只能手动逐个跑。momentum 的判据已按实盘语义
		// 重写（2026-09-24），在 all 模式下是**真产出数字的第五个战法**：它作为兜底档，兄弟（含此处
		// 先装载的 fac_*/pat_* 库规则）当日出过信号就不入场，与实盘 sigs 的口径一致。
		// 枚举唯一出处 = BuiltinStrategies()（strategy-survey 排摸同一集合，不再各写一份）。
		// English: the built-in list has exactly one source of truth — BuiltinStrategies().
		builtins := BuiltinStrategies()
		needsInd(builtins...)
		for _, name := range builtins {
			ad, aerr := newAdapter(name, useIndustry, o.D1Score)
			if aerr != nil {
				return nil, false, aerr
			}
			ads = append(ads, ad)
		}
		log.Printf("all 回放：%d 条库规则（factor=%d pattern=%d）+ 五形态内置战法（含动量近似回放）",
			len(fa)+len(pa), len(fa), len(pa))
	} else if strings.EqualFold(o.Strategy, "factor") || strings.EqualFold(o.Strategy, "pattern") {
		wantP := strings.EqualFold(o.Strategy, "pattern")
		ra, sc, rerr := loadRuleAdapters(o.Strategy, o.DataDir, o.IncludeDisabled)
		if rerr != nil {
			return nil, false, rerr
		}
		// §LIB-GATE 单侧版：只声明一侧时，另一侧库文件存不存在与本轮回放无关（成因判定由
		// libraryGate 的 wantF/wantP 参数负责，不许被对侧文件缺失带红）。
		o.Library = LibraryLoad{Dir: o.DataDir}
		if wantP {
			o.Library.EntriesP, o.Library.EnabledP, o.Library.RulesP = sc.Entries, sc.Enabled, len(ra)
		} else {
			o.Library.EntriesF, o.Library.EnabledF, o.Library.RulesF = sc.Entries, sc.Enabled, len(ra)
		}
		if gerr := o.libraryGate(&o.Library, !wantP, wantP); gerr != nil {
			return nil, false, gerr
		}
		ads = ra
		log.Printf("战法库已加载 %d 条启用规则", len(ads))
	} else {
		needsInd(o.Strategy)
		ad, aerr := newAdapter(o.Strategy, useIndustry, o.D1Score)
		if aerr != nil {
			return nil, false, aerr
		}
		ads = []adapter{ad}
		// 单内置战法回放本来就不读库：门状态记 not_applicable，出门时读者一眼看到"这轮与库无关"。
		o.Library = LibraryLoad{Gate: "not_applicable", Dir: o.DataDir, DirFrom: resolveDirFrom(o.DataDir)}
	}
	return ads, useIndustry, nil
}

// BuiltinStrategies 内置形态战法枚举（**写了回放适配器**的五个）：buildAdapters 的 all 模式与
// strategy-survey 排摸共用这一份清单——排摸覆盖面必须与生产回测同源，不许两处各写各的。
// 2026-09-24 起五个都真跑数字：动量此前是"适配器在位但 Trigger 恒不触发"的排摸盲区，已按实盘
// 语义（兜底互斥 + 当日撮合 + 买入档才计交易）重写判据，残余近似由 ReplayApproxNote("momentum")
// 随数字一起出门。
// English: built-in strategies that HAVE a replay adapter — all five now produce numbers; momentum's
// criteria were rewritten to live semantics on 2026-09-24 (see momentumAdapter).
func BuiltinStrategies() []string {
	return []string{"double_bump", "dragon", "dragon_return", "momentum", "n_shape"}
}

// DefaultDisabledBuiltins 返回"适配器已实现、但按实盘语义默认不参与回放"的内置战法 ID。
// **当前为空**（momentum 于 2026-09-24 按实盘语义重写判据后回到默认可回放集合）。
// 机制必须保留而不是删掉：将来再有"实盘能下单、回放框架对不上"的战法，正确处置是登记进这份
// 清单并让 UnsurveyedLiveFormStatus 报成 "adapter_disabled_by_default"，而不是从 BuiltinStrategies
// 里删掉——删掉＝"没有适配器"，会把"写好了但按语义停用"和"根本没写"这两种运维处置完全不同的
// 状态压成同一个信号。
// English: built-ins whose adapters exist but do not replay by default. Currently empty — the
// mechanism stays so a future intraday-only strategy is reported as "implemented but disabled"
// rather than "not implemented".
func DefaultDisabledBuiltins() []string {
	return nil
}

// UnsurveyedLiveFormStatus 返回"实盘白名单战法未被排摸"的原因状态（ASCII，供锚点行与产物 notes 用）：
//   - "no_replay_adapter"                 适配器根本不存在（缺代码，要补实现）
//   - "adapter_disabled_by_default"       适配器已实现但默认停用（缺的是可重放的实盘语义，不是代码）
//   - ""                                  该战法默认就被排摸覆盖（不该出现在差集里）
//
// 两句话的区别很重要：前者要写代码，后者要么按实盘兜底语义重写判据、要么就承认量不了——
// 混成一个计数会把"已经尽力近似"的战法读成"还没人管"。
// English: why a live form strategy is not surveyed — missing adapter vs. implemented-but-disabled.
func UnsurveyedLiveFormStatus(id string) string {
	isBuiltin := false
	for _, b := range BuiltinStrategies() {
		if b == id {
			isBuiltin = true
			break
		}
	}
	if !isBuiltin {
		return "no_replay_adapter"
	}
	for _, b := range DefaultDisabledBuiltins() {
		if b == id {
			return "adapter_disabled_by_default"
		}
	}
	return ""
}

// LiveFormStrategies 实盘白名单里的**形态战法全集**（内置四形态 + 动量）。
// 与 internal/server/qmt.go 的 knownStrategyList 同源——那边是带中文显示名的 UI 视图，
// 这里是"可交易 ID"的机器口径；两边一致性由 internal/server 的等值测试钉住
// （server 测试引用本包，生产依赖方向不变）。
// **两份清单各自保留**：前者是"能不能实盘下单"，后者是"有没有回放适配器"，
// 谁先动都会由下面的差集锚点行报出来。
// English: the canonical set of form-strategy IDs that may trade live (four builtins + momentum).
// Kept in step with server's knownStrategyList by an equality test in internal/server.
func LiveFormStrategies() []string {
	return []string{"double_bump", "dragon", "dragon_return", "n_shape", "momentum"}
}

// UnsurveyedLiveForms 返回「实盘白名单里有、但 btreplay 默认不回放因而量不到」的形态战法 ID：
// 覆盖集 = BuiltinStrategies 扣掉 DefaultDisabledBuiltins。
// 这些战法在排摸表里**拿不出可比的数字**——不显式计数的话，"没查到"会被读成"没问题"，
// 正是本轮 §ADJ 口径漂移最想要人看见的那类盲区。2026-09-24 动量判据按实盘语义重写后本函数
// 返回空集（**这不是可以删掉它的理由**）：下一个进实盘白名单却没有回放适配器的战法、或适配器
// 又因语义对不上被停用的战法，仍必须由它显形，本函数与 survey 侧的差集锚点行不得删除。
// English: live form strategies that btreplay does not replay by default (missing adapter OR
// adapter disabled) — surfaced as a non-zero survey anchor so "not measured" can never be read
// as "not a problem"; each id carries its own status via UnsurveyedLiveFormStatus.
func UnsurveyedLiveForms() []string {
	covered := map[string]bool{}
	for _, id := range BuiltinStrategies() {
		covered[id] = true
	}
	for _, id := range DefaultDisabledBuiltins() {
		delete(covered, id)
	}
	var out []string
	for _, id := range LiveFormStrategies() {
		if !covered[id] {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}
