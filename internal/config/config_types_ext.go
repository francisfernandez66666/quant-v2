package config

import (
	"math"
	"strings"
)

// DataConfig 数据源配置（§HITHINK_DATA_SOURCE_PLAN）。
// PrimarySource：回测/研究取数的主源——hithink=同花顺（新）ths_ 表优先、缺口回退 baostock 旧表；
// baostock=完全走旧表（一键切回开关）。
// ThsFactorsReady：同花顺复权因子对账门禁——未通过(false)时 HfqBars 仍走旧表。
type DataConfig struct {
	// hithink(同花顺(新)优先) | baostock(旧表)
	PrimarySource string `json:"primary_source"`
	// 复权因子对账门禁（默认 false）
	ThsFactorsReady bool `json:"ths_factors_ready"`
	// 夜间链自动追加全库寻优步骤（默认 false=推荐制手动触发）
	OptimizeEnabled bool `json:"optimize_enabled"`
	// （已删除 §0926E2E-16）原 OptimizeAutoApply `json:"optimize_auto_apply"`：定义后全仓
	// 零读取点的死开关——注释承诺"择优自动应用"从未接线。删除而非实装：owner 既有裁决是
	// "研究→实盘必过人工审批"，实装等于新开自动通道（危险方向）。旧 config.json 里若仍带
	// optimize_auto_apply 键，encoding/json 对未知键静默忽略（全仓无 DisallowUnknownFields），
	// 读取不报错、值无处生效——与死开关时期的真实行为逐字一致。
	// RiskSourceHithink 风险因子盘口主源开关（§MARKET_RISK_GATE P0）：
	// nil 或 true = 涨停/跌停/炸板池与涨跌家数以同花顺（新）hithink 为主源、东财兜底；
	// 显式 false = 应急回退阀，全部改走旧的东财直连（行为与本方案前一致）。
	// English: risk-factor board primary-source switch — nil/true = hithink primary + EastMoney
	// fallback; explicit false = emergency rollback to the old EastMoney-direct path.
	RiskSourceHithink *bool `json:"risk_source_hithink,omitempty"`
	// §514 §BOX-KLINE-PRIMARY（2027-01-02）：盒端 K 线主源四键（均放 rules.data；
	// rules.scheduler 段同名键是死键不解析）。KlineSource="box" 才启用盒源；
	// KlineFallback 默认 ["hithink","legacy"]；KlineRequireAudit 缺省 true（必须 qmt 正式
	// full ok 审计且 lag=0）；KlineSourceScope 默认 "all"（"research" 时 engine 进程不激活）。
	KlineSource       string   `json:"kline_source"`
	KlineFallback     []string `json:"kline_fallback"`
	KlineRequireAudit *bool    `json:"kline_require_audit"`
	KlineSourceScope  string   `json:"kline_source_scope"`
}

// KlineRequireAuditOn §514 返回 kline_require_audit 生效值（缺键/nil 视为 true）。
func (d DataConfig) KlineRequireAuditOn() bool {
	return d.KlineRequireAudit == nil || *d.KlineRequireAudit
}

// RiskHithinkPrimary 返回风险盘口是否以同花顺为主源（nil 视为默认 true）。
// English: whether the risk boards use hithink as primary (nil defaults to true).
func (d DataConfig) RiskHithinkPrimary() bool {
	return d.RiskSourceHithink == nil || *d.RiskSourceHithink
}

// SchedulerConfig 按时段切换的研究调度器配置（由独立的 quant-research 服务读取）。
// 交易时段：只做 dataload 增量下载（绝不回测/研究）；盘后/周末：跑完整夜间研究作业。
// English: session-based research scheduler config (read by the standalone quant-research service).
// Trading hours run dataload incremental download only (never backtest/research); after-hours and
// weekends run the full nightly research job.
type SchedulerConfig struct {
	// 总开关（默认 true）
	Enabled bool `json:"enabled"`
	// AllDayResearch §DEPRECATED（2026-11-12 owner 更正）：11-09 的「全天研究」开关已废弃，
	// 代码不再读取它来绕过交易窗口门控。11-12 现网实证白天研究抢占 2 核 4G 小机资源、
	// 队列积压 63 条 queued 且云端前端加载变慢，故恢复 quant↔research 按交易时段互相退避。
	// 字段保留仅为兼容存量 config.json / 账号级规则投影（解析不报错），写 true 也不再生效。
	// English: deprecated — the all-day bypass is retired; kept only for config compatibility.
	AllDayResearch bool `json:"all_day_research"`
	// MoneyflowGateEnabled §REPLAY-INPUTS 2026-11-28（档 3b）：夜间链里"吃个股资金流的步骤"
	// 是否等当日采集标记（moneyflow_run.json）再出队。**指针位、缺键＝开**。
	//
	// 为什么挂在 rules.scheduler 而不是 rules.runtime：调度器进程（quant-research）
	// 只装载 SchedulerConfig，读不到 RuntimeConfig——放错层的结果是"配置页能改、
	// 运行时永远读默认"，这种死键本仓已经登记过（根级 qmt 死键、all_day_research）。
	// 为什么缺键=开：这条闸的方向是"晚一点跑研究"，而默认不等会让 fac_175/179
	// 每天拿昨天的资金流末行测出看着正常的数字（与 §BUY-ROOM-GUARD 同取向：
	// 缺陷修复不是新功能）。显式 false 是回滚出口（方案 §9）。
	MoneyflowGateEnabled *bool `json:"moneyflow_gate_enabled,omitempty"`
	// MaxQueuedTasks §QUEUE-CAP-20261112：自动夜间链入队前的队列深度上限（0=用默认 20）。
	// 超过上限就不排当晚新链并留痕，防止任务无限堆积拖慢前端与 researchd 启动扫描。
	// English: cap on queued research tasks before a new nightly chain is enqueued.
	MaxQueuedTasks int `json:"max_queued_tasks"`
	// research 二进制路径
	ResearchBin string `json:"research_bin"`
	// dataload 二进制路径
	DataloadBin string `json:"dataload_bin"`
	// 研究库路径（trading.db）
	DB string `json:"db"`
	// baostock sidecar 地址（默认 http://127.0.0.1:8787）
	PyURL string `json:"pyurl"`
	// HithinkKey §PRECALC/研究库主源（2026-11-11 owner）：同花顺（新）API key——
	// 前台（admin 设置）可配，调度器拉起 dataload/hithink-sync 子进程时注入
	// HITHINK_FINANCE_API_KEY 环境变量。空=注入跳过（子进程按原语义报未认证）。
	HithinkKey string `json:"hithink_api_key"`
	// 盘后/周末夜间作业
	Nightly NightlyConfig `json:"nightly"`
	// 交易时段增量下载
	DataloadDuringTrade DataloadDuringTradeConfig `json:"dataload_during_trading"`
	// StepTimeoutMin 夜间作业单步超时（分钟，默认 90，0=用默认）：超时 kill 子进程并记 error，
	// 防止单步挂死拖死整链（曾发生 dataload 因 baostock 封 IP 卡 21h、step_index 停在 0）。
	// English: per-step timeout for the nightly job (minutes, default 90, 0 = default): on expiry the
	// child is killed and the step errors out, so one hung step can't stall the whole chain (a dataload
	// once hung 21h on a baostock IP ban with step_index stuck at 0).
	// 夜间作业单步超时（分钟）
	StepTimeoutMin int `json:"step_timeout_min"`
	// TrimIntervalMin 盘中内存释放节流间隔（分钟，默认 15）：活跃时段 researchd 自身
	// 定时 runtime.GC()+debug.FreeOSMemory() 并防御性清理残留的 research/discover 子进程，
	// 保证研究绝不残留盘中（物理内存让给盘中的 quant 常驻服务）。
	// English: in-session trim throttle in minutes (default 15): during active sessions the researchd
	// daemon periodically GC+FreeOSMemory itself and defensively kills leftover research/discover child
	// processes, so research never lingers during trading hours (leaving RAM to the quant engine).
	// 盘中内存释放节流间隔（分钟）
	TrimIntervalMin int `json:"trim_interval_min"`
	// MinFreeMemMB 内存总闸阈值(MB)：系统可用内存低于该值时调度器不出队，任务留队列。
	// English: memory gate — tasks stay queued when system MemAvailable drops below this.
	// 内存总闸阈值（MB）
	MinFreeMemMB int `json:"min_free_mem_mb"`
	// PerTaskNightMaxMin §NIGHTCAP（2026-10-14）单条任务单夜占用上限（分钟）：0=用内置默认
	// 360（store.NightCapDefaultMin，两处等值由门禁 §117 锁）；负数=不限（逃生口，不建议）；
	// 仅对 low 优先级生效。夜窗只有一个消费槽，历史上一条三年窗因子发现每夜吃光 8 小时步长
	// 却永不落终态，队首后面 54 条一条都排不动。上限落地后单条任务一夜最多占一个上限值，
	// 到点让位（进度/断点缓存保留，顺延下一夜续跑），后面的链任务得以排水；起跑前余额
	// 不足 MinNightStartMin（15 分钟）时同样直接让位。
	// 240→360（§QRESUME 2026-10-17 owner 裁决）：权重优化阶段补齐 trial 级断点后续跑语义
	// 从"整阶段作废"变为"次夜从断点继续"——长任务占满 6h 的占用有缓存收益而非零产出；
	// 同时仍给链上其余任务留半窗以上，不重蹈 #416"8h 单步独占队首"覆辙。
	// English: per-task nightly occupancy cap (minutes): 0 = built-in default 360, negative =
	// uncapped escape hatch; low priority only. One never-finishing task used to monopolise
	// whole nights on the single worker slot; the cap turns it into a bounded share with a
	// yield-and-resume hand-off. 240→360 (§QRESUME 2026-10-17) — with trial-level checkpoint
	// resume, a longer share now leaves cache instead of wasted work.
	PerTaskNightMaxMin int `json:"per_task_night_max_min"`
	// ReplayThrottleMs 战法库全量回放逐股节流（毫秒/只）：>0 时回放循环每处理完一只股票
	// sleep 该时长——盘后十几个小时足够，用拉长总时长换取对 quant/系统的瞬时 CPU 挤压最小化
	// （2 核 4G 服务器上全池回放瞬时会把可用内存打到熔断线以下）。0=不节流。
	// English: per-stock throttle (ms) for full-library replay — sleeping between stocks stretches
	// the runtime over the long post-close window in exchange for much smaller instantaneous CPU/mem
	// pressure on the box (a 2-core/4G server). 0 = no throttling.
	ReplayThrottleMs int `json:"replay_throttle_ms"`
	// BacktestCandidateConcurrency §BATCH-BT-PARALLEL（2026-11-29 owner）：夜间批量候选回测
	// 与战法库全量回放共用（owner 2026-11-29 裁决：research 都并发）。默认 1＝旧行为；
	// 硬钳 1..3，永不越界。只影响单个 run-task 子进程内的循环并发——worker 的
	// busy/CAS/抢占仍是单槽，发现类不并发。配置页/JSON 改错值（0/负数/超大）一律回落安全值。
	// English: bounded candidate-level concurrency inside one nightly backtest child;
	// the scheduler worker slot stays single; discovery tasks stay serial.
	BacktestCandidateConcurrency int `json:"backtest_candidate_concurrency"`
	// §数据源路由（§HITHINK_DATA_SOURCE_PLAN）：研究/回测取数主源与复权门禁。
	// hithink | baostock（默认 baostock=旧表，安全）
	PrimarySource string `json:"primary_source"`
	// 复权对账门禁：通过后置 true，HfqBars 才走 ths 因子
	ThsFactorsReady bool `json:"ths_factors_ready"`
	// 夜间自动寻优开关（默认 true，推荐制）
	OptimizeEnabled bool `json:"optimize_enabled"`
	// §514 盒端 K 线主源四键（与 DataConfig 同源；缺省 kline_source=""、require_audit=true、scope="all"）。
	KlineSource       string   `json:"kline_source"`
	KlineFallback     []string `json:"kline_fallback"`
	KlineRequireAudit bool     `json:"kline_require_audit"`
	KlineSourceScope  string   `json:"kline_source_scope"`
}

// MoneyflowGateOn 夜间链是否等当日个股资金流采集标记（缺键=开，显式 false 才关）。
// 语义与行情四键同款 feedOn：config.json 里没有这个键＝开。
func (c SchedulerConfig) MoneyflowGateOn() bool { return feedOn(c.MoneyflowGateEnabled) }

// DiscoverConfig 因子/形态发现 + B4 回测 + 护栏参数（rules.nightly.discover）。
// 2026-09-05 多轮自动发现：每夜按 variants 个变体任务 × 每变体 top_n 个排他最优组合产出互异候选。
// English: factor/pattern discovery, B4 backtest and guardrail parameters (rules.nightly.discover).
// Since 2026-09-05 multi-round discovery: `variants` variant tasks per night × `top_n` exclusive
// top combos per variant produce mutually-distinct candidates.
type DiscoverConfig struct {
	// Horizons 多轮变体参数：前瞻天数列表（轮次 i 用 Horizons[i]，越界用默认 5）。
	Horizons []int `json:"horizons"`
	// StartWindows 多轮变体参数：窗口年数列表（1/2/3=近 N 年）。窗轮换使样本内每夜真前进，从源头避免滑窗贪心每晚选同一组合。
	StartWindows []int `json:"start_windows"`
	// Metrics 多轮变体参数：优化目标列表（ir|ic），轮次 i 用 Metrics[i]。
	Metrics []string `json:"metrics"`
	// FactorPools 多轮变体参数：风格子池名列表（""=全池；预设见 cmd/research 的 resolveFactorPool）。
	FactorPools []string `json:"factor_pools"`
	// TopN §S1 每变体排他重跑产出的互异最优组合数（默认 2）。与 variants 相乘 = 每晚候选数。
	TopN int `json:"top_n"`
	// MinStocks 每日最小样本（默认 20）
	MinStocks int `json:"min_stocks"`
	// MaxFactors 组合最大因子数（默认 8）
	MaxFactors int `json:"max_factors"`
	// Split 样本内占比（默认 0.7）
	Split float64 `json:"split"`
	// MinIR 护栏 |IR| 下限（默认 0.3）
	MinIR float64 `json:"min_ir"`
	// MinDays 护栏有效日下限（默认 30）
	MinDays int `json:"min_days"`
	// MinGenT 反推泛化 Welch t 护栏（默认 -2）
	MinGenT float64 `json:"min_gen_t"`
	// MinTrigger 形态战法最小触发次数（默认 20）
	MinTrigger int `json:"min_trigger"`
	// MinExcess 形态战法护栏最小平均超额（默认 0.01）
	MinExcess float64 `json:"min_excess"`
	// MinLimitUps B4 合成事件行业涨停家数下限（默认 3）
	MinLimitUps int `json:"min_limit_ups"`
	// TopK B4 每事件选股数（默认 5）
	TopK int `json:"top_k"`
	// MaxPerDay B4 每交易日最多事件数（默认 3，对齐 backtest.DefaultOptions。>1 才有多事件）。
	MaxPerDay int `json:"max_per_day"`
	// GuardStrong §C2 护栏分级：|IR| ≥ 记 strong（可审批）
	GuardStrong float64 `json:"guard_strong"`
	// GuardWeak §C2 护栏分级：|IR| ≥ 记 weak（进灰度观察区）
	GuardWeak float64 `json:"guard_weak"`
	// MinYrSign §C3a 分年度 IR 符号一致最少年数（0=不启用）
	MinYrSign int `json:"min_yr_sign"`
	// MinBtEvents §C3b B4 回测事件数护栏（< 则 reason 标注统计意义弱；0=不启用）
	MinBtEvents int `json:"min_bt_events"`
	// DedupJaccard §S2 近似重复 Jaccard 阈值（集合交/并 ≥ 则判定重复候选，默认 0.8）
	DedupJaccard float64 `json:"dedup_jaccard"`
	// ChangeGate §S3 变化门：最优组合与最近 pending 候选相同且新鲜时跳过（默认关→经观察后开）
	ChangeGate bool `json:"change_gate"`
	// StalenessDays §S3 变化门冷却（组合相同但候选超过该天数可重发，默认 30）
	StalenessDays int `json:"staleness_days"`
	// Hysteresis §C4 滞回：与已应用候选组合相同且 |ΔIR| < 时跳过（防边际改进顶掉已应用战法，默认 0.05）
	Hysteresis float64 `json:"hysteresis"`
	// —— §DATA-WINDOW-ALIGN / §WALK-FORWARD / §COMBO-SEARCH / §VAG-GATE / §SCHED-HEALTH（2026-12-07）——
	// 这 11 个字段全部**默认零值＝今天的行为**：availability_policy 空串按 strict、
	// wf_policy 空串按 legacy-split、sampler 空串按 grid、protect_new_days/fsa_max_freq 0 关闭、
	// vag_llm false 不调 LLM、sched_health_max_stale_days 0 按 2 天。写入 config.json 才改变。
	// English: eleven 2026-12-07 knobs; every zero value means "legacy behavior".
	AvailabilityPolicy string  `json:"availability_policy"` // strict（缺省）| align
	WFPolicy           string  `json:"wf_policy"`           // legacy-split（缺省）| rolling
	TrainDays          int     `json:"train_days"`          // 滚动折训练窗（默认 252）
	TestDays           int     `json:"test_days"`           // 滚动折测试窗（默认 63）
	StepDays           int     `json:"step_days"`           // 滚动折步长（默认 63）
	PurgeDays          int     `json:"purge_days"`          // 训练尾 purge（0=取 h）
	EmbargoDays        int     `json:"embargo_days"`        // 测试前 embargo（默认 0）
	Sampler            string  `json:"sampler"`             // grid（缺省）| random | bayes
	SamplerSeed        int64   `json:"sampler_seed"`        // random/bayes 种子（进断点键）
	ProtectNewDays     int     `json:"protect_new_days"`    // 新因子保护窗口（0=关）
	FSAMaxFreq         float64 `json:"fsa_max_freq"`        // FSA 骨架频次阈值（0=关）
	VagLLM             bool    `json:"vag_llm"`             // VaG 语义闸门是否调 LLM（默认关）
	// DedupCrossBatchExact §COMBO-SEARCH 跨批次去重只拦完全相同组合（默认 false＝老口径 Jaccard）。
	// 之前只有 CLI `--dedup-crossbatch-exact`，调度链不传 ⇒ 配置里写了也不生效；此处补上配置面。
	// English: cross-batch dedup exact-only (default false = legacy Jaccard); wired through config+scheduler.
	DedupCrossBatchExact bool `json:"dedup_crossbatch_exact"`
	// SchedHealthMaxStaleDays §SCHED-HEALTH 判定 stale 的最大闲置自然日数（0=默认 2）。
	SchedHealthMaxStaleDays int `json:"sched_health_max_stale_days"`
}

// NightlyConfig 夜间研究作业配置（盘后/周末触发）。
type NightlyConfig struct {
	// 交易日盘后启动时间 HHMM（默认 1530）
	StartHHMM int `json:"start_hhmm"`
	// 周末启动时间 HHMM（默认 1530，周六周日各跑一次）
	WeekendStartHHMM int `json:"weekend_start_hhmm"`
	// 步骤序列（dataload/sector_rebuild/discover_factors/discover_patterns/list）
	Steps []string `json:"steps"`
	// 单步失败是否终止整链（默认 false=记录后继续）
	AbortOnError bool `json:"abort_on_error"`
	// BacktestEnabled 是否在发现因子候选后追加一次 B4 全链路回测，把候选的「回测超额」
	// （avg_excess）填上（前端原本显示"未测"）。默认 false（省时省 CPU）。
	// English: when true, after factor discovery the nightly job also runs a B4 full-chain backtest
	// on the newest proposed factor candidate, filling in its "回测超额" (avg_excess) — the field the
	// UI shows as "未测" otherwise. Default false to save time/CPU.
	// Backtest是否启用
	BacktestEnabled bool `json:"backtest_enabled"`
	// EvoEnabled §SIZING-EVO 是否把仓位进化步骤（evo_l1/evo_l2/evo_r4/evo_r08）挂入夜间链，
	// 与自动研究共用同一套闸门/退避并自动轮流。默认 false（与 BacktestEnabled 同口径，按需开启）。
	// evo 开关（sizing.evo.enabled）未开时即使本项开启，任务仍由 CLI 内部 EvoOn 守卫 no-op。
	// English: when true, append the sizing-evo steps to the nightly chain so they share the same gate
	// chain and alternate with research. Default false (opt-in, like BacktestEnabled).
	EvoEnabled bool `json:"evo_enabled"`
	// BacktestEvents B4 回测事件数上限（backtest_enabled 时生效；0=用默认合理值）。
	// B4 回测事件数上限
	BacktestEvents int `json:"backtest_events"`
	// ResearchRounds 每晚因子发现候选轮数（默认 4 = 2 变体 × top_n=2 排他）。
	// English: nightly factor-discovery candidate rounds (default 4 = 2 variants × top_n=2 exclusive).
	ResearchRounds int `json:"research_rounds"`
	// Discover 发现/护栏参数（多轮变体 + 护栏分级 + 去重阈值）。
	Discover DiscoverConfig `json:"discover"`
	// Lifecycle §GAP-P1 20260915：steps 含 "lifecycle" 时的衰退降级阈值
	// （零值 = research.DemoteOpts 内置默认：连续 3 日低于线/胜率<35%/样本<3）。
	// English: thresholds for the nightly lifecycle step (zero = evaluator defaults).
	Lifecycle LifecycleConfig `json:"lifecycle"`
}

// LifecycleConfig 夜间生命周期任务（衰退自动降级）阈值；零值回落内置默认。
// English: nightly lifecycle (strategy demotion) thresholds; zero values use built-in defaults.
type LifecycleConfig struct {
	// ConsecDays 连续低于阈值的交易日数（默认 3）
	ConsecDays int `json:"consec_days"`
	// MinIR 滚动 IR 下限（默认 0）
	MinIR float64 `json:"min_ir"`
	// MinWinRate 胜率下限（%，默认 35）
	MinWinRate float64 `json:"min_win_rate"`
	// MinDailyTrades 单日样本下限（默认 3）
	MinDailyTrades int `json:"min_daily_trades"`
	// DryRun 只报告不落库（上线初期观察用；确认误杀率后再关）
	DryRun bool `json:"dry_run"`
	// ZeroObsDays §RFIX-3 零观测告警阈值（天）：已启用战法连续零成交 ≥ 该天数 → 推送告警。
	// 0=走 research 内置默认 30，负数=关闭告警。
	ZeroObsDays int `json:"zero_obs_days"`
	// PendingExpireDays §RFIX-4 寻优 pending 过期天数：夜间 lifecycle 步骤把超过该天数
	// 仍未审批的 optimization_results 行置 expired。0=默认 30。
	PendingExpireDays int `json:"pending_expire_days"`
}

// DataloadDuringTradeConfig 交易时段增量下载配置（只下载，不含任何研究/回测）。
type DataloadDuringTradeConfig struct {
	// 开关（默认 true）
	Enabled bool `json:"enabled"`
	// 间隔分钟（默认 30）
	IntervalMinutes int `json:"interval_minutes"`
}

// DefaultSchedulerConfig 返回研究调度器出厂默认配置。
// English: returns factory-default research-scheduler config.
func DefaultSchedulerConfig() SchedulerConfig {
	return SchedulerConfig{
		Enabled:         true,
		ResearchBin:     "research",
		DataloadBin:     "dataload",
		PrimarySource:   "baostock", // 安全默认：旧表；对账门禁通过后配置切 hithink
		ThsFactorsReady: false,
		// §514：盒源出厂不启用（kline_source 空），审计门禁默认 true、scope 默认 all。
		KlineRequireAudit: true,
		KlineSourceScope:  "all",
		OptimizeEnabled:   true, // §O1 夜间自动寻优默认开启（推荐制——结果需人工审批应用）
		// §BATCH-BT-PARALLEL：默认单并发；日常并发由配置显式开启，硬上限见 LoadSchedulerConfig。
		BacktestCandidateConcurrency: 1,
		PyURL:                        "http://127.0.0.1:8787",
		Nightly: NightlyConfig{
			StartHHMM:        1530,
			WeekendStartHHMM: 1530,
			// 默认夜间研究步骤序列：行情装载 → 分钟 K 日增（§MINUTE-K，收盘后只补库里已有的票，
			// 分钟表为空时该环自动跳过并如实打印）→ 板块重建 → 因子挖掘 → 形态挖掘 → 模拟盘研究
			// （读取盘后落库的模拟盘成交/净值生成信号质量报告）→ 生命周期评估（§GAP-P1
			// 20260915：实盘战法衰退自动降级 + 灰度晋升候选生成）→ 候选列表汇总。
			// backtest 由 BacktestEnabled 开关控制追加。
			// English: default nightly steps — dataload → minute-bar sync (incremental) → sector rebuild
			// → factor discovery → pattern discovery → paper research → lifecycle (auto-demote declining
			// strategies + promotion candidates) → candidate listing. The backtest step is appended by
			// BacktestEnabled.
			Steps:           []string{"dataload", "minute_sync", "sector_rebuild", "discover_factors", "discover_patterns", "paper_research", "lifecycle", "list"},
			AbortOnError:    false,
			BacktestEnabled: false,
			BacktestEvents:  0,
			// §SIZING-EVO 默认开启：evo 步骤挂入夜间链尾部（战法回测/library_replay 之后），
			// 与自动研究共用闸门/退避并自动轮流；开盘前（盘前门）由 drainAllowed 拦截停摆，
			// 被抢占遗留经 TaskPreempted 断点续跑。evo 开关未开时 CLI 内部 EvoOn 守卫 no-op。
			// English: evo steps are on by default, appended after the research chain; gated by the same
			// gate chain and resumable via TaskPreempted.
			EvoEnabled: true,
			// 多轮自动发现：默认 4 轮 = 2 变体 × top_n=2 排他。
			// English: multi-round default 4 = 2 variants × top_n=2 exclusive reruns.
			ResearchRounds: 4,
			Discover: DiscoverConfig{
				Horizons:      []int{5, 10},
				StartWindows:  []int{3, 1},
				Metrics:       []string{"ir", "ir"},
				FactorPools:   []string{"", "mom_liq"},
				TopN:          2,
				MinStocks:     20,
				MaxFactors:    8,
				Split:         0.7,
				MinIR:         0.3,
				MinDays:       30,
				MinGenT:       -2,
				MinTrigger:    20,
				MinExcess:     0.01,
				MinLimitUps:   3,
				TopK:          5,
				MaxPerDay:     3,
				GuardStrong:   0.45,
				GuardWeak:     0.20,
				MinYrSign:     0,
				MinBtEvents:   0,
				DedupJaccard:  0.8,
				ChangeGate:    false,
				StalenessDays: 30,
				Hysteresis:    0.05,
			},
		},
		DataloadDuringTrade: DataloadDuringTradeConfig{
			Enabled:         true,
			IntervalMinutes: 30,
		},
		TrimIntervalMin: 15,
		// §NIGHTCAP（2026-10-14）单条任务单夜占用上限默认 360 分钟：与 store.NightCapDefaultMin
		// 同源（门禁 §117 等值锁钉两处一致）。默认即开启——夜窗只有唯一消费槽，不设上限就是
		// 允许一条跑不完的任务占光整夜（现网 #416 实录：六夜排不出一条）。
		// 240→360（§QRESUME 2026-10-17）：trial 级断点补齐后让位=有缓存收益，长任务 6h
		// 占用两夜可完成三年全池发现；仍留半窗以上给链上其余任务。
		// English: per-task nightly occupancy cap default 360 minutes, kept equal to
		// store.NightCapDefaultMin (gate-locked); on by default because the night has a single
		// consumer slot. 240→360 (§QRESUME 2026-10-17): with trial-level checkpoint resume, a
		// longer share leaves cache instead of waste and still leaves half the night for the chain.
		PerTaskNightMaxMin: 360,
	}
}

// NotifyConfig 通知推送配置：Webhook 回调地址列表（P1 清仓/止损强提醒时异步回调）。
// （NotifyConfig holds notification settings, e.g. the Webhook callback URLs used when P1
// close-out/stop-loss alerts fire.）
type NotifyConfig struct {
	// Webhook 地址列表（空则只走桌面/SSE）
	WebhookURLs []string `json:"webhook_urls,omitempty"`
	// 外部推送网关配置（APK 后台/离线触达）
	Push PushConfig `json:"push,omitempty"`
	// §GAP5.2 静默时段："HH:MM"~"HH:MM"（可跨午夜，如 22:00~08:00）；任一为空=不启用。
	// 窗口内仅高级别（LevelHigh：交易信号/清仓/止损）放行，低/中级别本地日志留痕不推送。
	// 静默时段开始（HH:MM）
	QuietStart string `json:"quiet_start,omitempty"`
	// 静默时段结束（HH:MM）
	QuietEnd string `json:"quiet_end,omitempty"`
	// §HARDENING ntfy 运维告警通道（与 APK 推送网关并行的独立冗余通道）：
	// 主题名即凭证（随机串）；Topic 为空=不启用。URL 空默认公共服务器 https://ntfy.sh，
	// 自托管后改此处即可，代码零改动。
	NtfyURL string `json:"ntfy_url,omitempty"`
	// ntfy 订阅主题（随机串，泄露=可伪造告警，勿入日志/前端）
	NtfyTopic string `json:"ntfy_topic,omitempty"`
}

// PushConfig 外部推送网关配置。
// Provider 为 "jpush" 时使用极光 REST API（AppKey+Secret 鉴权，Alias 指定推送目标设备别名）；
// 否则使用通用 webhook 网关（URL 指向接收 JSON 的推送地址）。
// Enabled 关闭时不启用推送网关。
// （PushConfig configures the external push gateway. Provider "jpush" uses the JPush REST API
// (AppKey+Secret auth, Alias targets the device alias); otherwise the generic webhook gateway
// POSTs JSON to URL. Enabled=false disables the gateway.）
type PushConfig struct {
	// 是否启用外部推送网关
	Enabled bool `json:"enabled"`
	// 网关类型：jpush | webhook（默认 webhook）
	Provider string `json:"provider"`
	// webhook 推送接收地址（JSON POST）
	URL string `json:"url,omitempty"`
	// 极光 AppKey（服务端推送鉴权用）
	AppKey string `json:"app_key,omitempty"`
	// 极光 Master Secret（服务端推送鉴权用，勿入库/勿进 APK）
	Secret string `json:"secret,omitempty"`
	// 极光推送目标设备别名（默认 quant_owner）
	Alias string `json:"alias,omitempty"`
}

// EmotionConfig 情绪周期六个阶段（冰点/启动/发酵/高潮/背离/退潮）的判定阈值。
// 各阶段由涨停家数、炸板率、连板高度等市场情绪指标的上下限共同判定。
// （EmotionConfig holds thresholds for the six emotion-cycle stages (ice/start/ferment/climax/
// divergence/retreat), jointly determined by bounds on limit-up count, open-board rate, etc.）
type EmotionConfig struct {
	// 冰点期：涨停家数上限
	EmoIceBoardMax int `json:"emo_ice_board_max"`
	// 冰点期：连板高度上限
	EmoIceLimitupMax int `json:"emo_ice_limitup_max"`
	// 冰点期：炸板率下限
	EmoIceBlastMin float64 `json:"emo_ice_blast_min"`
	// 启动期：涨停家数上限
	EmoStartBoardMax int `json:"emo_start_board_max"`
	// 启动期：连板高度下限
	EmoStartLimitupMin int `json:"emo_start_limitup_min"`
	// 启动期：连板高度上限
	EmoStartLimitupMax int `json:"emo_start_limitup_max"`
	// 启动期：炸板率下限
	EmoStartBlastMin float64 `json:"emo_start_blast_min"`
	// 启动期：炸板率上限
	EmoStartBlastMax float64 `json:"emo_start_blast_max"`
	// 发酵期：涨停家数上限
	EmoFermentBoardMax int `json:"emo_ferment_board_max"`
	// 发酵期：连板高度下限
	EmoFermentLimitupMin int `json:"emo_ferment_limitup_min"`
	// 发酵期：连板高度上限
	EmoFermentLimitupMax int `json:"emo_ferment_limitup_max"`
	// 发酵期：炸板率上限
	EmoFermentBlastMax float64 `json:"emo_ferment_blast_max"`
	// 高潮期：涨停家数下限
	EmoClimaxBoardMin int `json:"emo_climax_board_min"`
	// 高潮期：连板高度下限
	EmoClimaxLimitupMin int `json:"emo_climax_limitup_min"`
	// 高潮期：炸板率上限
	EmoClimaxBlastMax float64 `json:"emo_climax_blast_max"`
	// 背离期：涨停家数相对峰值回落家数
	EmoDivergeBoardDrop int `json:"emo_diverge_board_drop"`
	// 背离期：连板高度相对峰值回落
	EmoDivergeLimitupDrop int `json:"emo_diverge_limitup_drop"`
	// 背离期：炸板率抬升幅度
	EmoDivergeBlastRise float64 `json:"emo_diverge_blast_rise"`
	// 退潮期：涨停家数上限
	EmoRetreatBoardMax int `json:"emo_retreat_board_max"`
	// 退潮期：连板高度上限
	EmoRetreatLimitupMax int `json:"emo_retreat_limitup_max"`
	// 退潮期：炸板率下限
	EmoRetreatBlastMin float64 `json:"emo_retreat_blast_min"`
	// §MARKET_RISK_GATE P1 情绪广度纠偏（涨停池口径只看涨停家数/连板，看不到全市场普跌）：
	// 以下跌幅占比阈值 >0 时才生效（0/未配置=不纠偏，保持既有行为）；涨跌家数缺失时同样弃权。
	//   下跌家数/(涨+跌) ≥ IceDownRatio → 强制"冰点"；≥ RetreatDownRatio → 至少降为"退潮"。
	// English: P1 breadth correction — the limit-up-pool phase ignores market-wide declines. These
	// thresholds only apply when >0 (0/unset = no correction, preserving existing behavior), and the
	// correction abstains when up/down counts are missing. down/(up+down) ≥ Ice → force "ice";
	// ≥ Retreat → demote to at least "retreat".
	EmoBreadthIceDownRatio     float64 `json:"emo_breadth_ice_down_ratio"`     // 下跌占比达到此值强制判定"冰点"（0/未配置=不启用）
	EmoBreadthRetreatDownRatio float64 `json:"emo_breadth_retreat_down_ratio"` // 下跌占比达到此值降级至少为"退潮"（0/未配置=不启用）
	// BlockBuyPhases 禁止开仓的情绪周期阶段列表（C5）：这些阶段下四战法均不发买入信号
	// （降级为 watch 观察）。空列表时默认仅 ["衰退"]（与 N 形既有情绪硬闸一致）。
	// English: emotion phases in which buying is forbidden (C5) — all four strategies downgrade buy
	// signals to watch under these phases. Empty falls back to ["衰退"] (matching N-shape's hard gate).
	// 禁止开仓的情绪周期阶段列表
	BlockBuyPhases []string `json:"block_buy_phases,omitempty"`
}

// MainSectorConfig 主线板块识别配置：涨停家数、成交量排名、涨幅等阈值。
// Bull/Shock 两套阈值分别对应牛市强势行情与震荡行情的板块强度判定。
// （MainSectorConfig configures main-sector identification via limit-up count, volume rank, gain
// thresholds, etc.; Bull/Shock presets match strong bull vs. choppy sideways markets.）
type MainSectorConfig struct {
	// SectorConstituentTopN 每板块纳入可操作成分股的数量（板块→个股传播/成分股评分）。
	// 默认 20：扩大覆盖使同板块强势股（如剑桥科技）能进打分池，避免只覆盖龙头前10而漏选。
	// English: number of constituents per sector treated as actionable (sector→stock propagation /
	// constituent scoring). Default 20 to widen coverage so more same-sector leaders like Cambridge reach
	// the pool instead of only the top-10 leaders.
	// 每板块纳入可操作成分股数量
	SectorConstituentTopN int `json:"sector_constituent_top_n"`
}

// LLMConfig LLM 客户端连接配置。
// （LLMConfig is the LLM client connection configuration.）
type LLMConfig struct {
	// LLM API 地址
	APIURL string `json:"api_url"`
	// 模型名称
	Model string `json:"model"`
	// 单次请求超时（秒），缺省 60
	TimeoutSec int `json:"timeout_sec"`
	// Stream 流式（SSE）响应开关。nil（缺省/未配置）= 开启（推理模型非流式首字极慢，
	// 恒开流式 + 内部回落为默认策略）；显式 false = 关闭，走一次性非流式。
	// 是否启用流式响应
	Stream *bool `json:"stream,omitempty"`
	// MaxRetryTimes D1 评分 LLM 调用轮询重试次数（含首次）。<=0 时回退默认 2（§信号速度 S5）。
	// 当轮不反复死磕：失败股置 RetryPending 并入下轮重试队列，不丢分；配合增量 D1 提速。
	// 重试防丢信号：LLM 偶发超时/限流时不再轻易丢弃重要 D1 评分。
	// LLM 调用最大重试次数
	MaxRetryTimes int `json:"max_retry_times"`
	// BatchConcurrency 新闻归因（Stage0/Stage2）LLM 批量分析的最大并发批次数量。
	// <=0 时回退默认 8；API 配额充足时调高可加快盘前新闻归因吞吐，前端可热改。
	// LLM 批量分析最大并发批次
	BatchConcurrency int `json:"batch_concurrency"`
	// D1MaxTokens D1 评分 LLM 单次调用的 max_tokens（推理长度上限，§信号速度 S3）。
	// <=0 时回退默认 2048。D1 评分输出为结构化 JSON，无需过长思维链，
	// 限制长度可显著降低单股评分耗时（原非流式硬编码 4096）。前端可热改。
	// English: max_tokens for D1 scoring LLM calls (reasoning-length cap, §speed S3). <=0 falls back to the
	// default 2048. D1 outputs structured JSON needing no long chain-of-thought, so capping length cuts
	// per-stock latency (previously hardcoded 4096 on the non-streaming path). Hot-adjustable in the UI.
	D1MaxTokens int `json:"d1_max_tokens"`
	// ClassifierModel 可选：新闻归因分类（Stage0/1 合并调用等"快速分类/初筛"）专用模型。
	// 配置轻量/快速模型可显著加快分类吞吐，把主模型留给 D1/Stage2 等深度分析；留空与主模型一致。
	// English: optional dedicated model for news-attribution classification (Stage0/1 combined calls and
	// other cheap screening). A lighter/faster model speeds classification while the main model stays on
	// deep work (D1/Stage2); empty falls back to the main model.
	// 新闻分类专用模型
	ClassifierModel string `json:"classifier_model"`
	// §GAP5.1 成本治理：当日调用次数 / token 总量预算（0=不设限）。超限后当日新请求熔断，
	// 次日自动恢复。LLM 是系统最大可变成本，此前用量完全不可见、无任何上限。
	// 当日 LLM 调用次数预算
	DailyCallBudget int64 `json:"daily_call_budget"`
	// 当日 token 总量预算（0=不设限），超限当日熔断、次日自动恢复（§FIX-7 接线）。
	// Daily token budget; 0 = unlimited; trips today, auto-recovers next day.
	DailyTokenBudget int64 `json:"daily_token_budget"`
	// StreamIdleTimeoutSec 流式"相邻分片空闲"阈值（秒）。<=0 时 llm 包回落默认 60s。
	// §FIX-3(20260919) 语义修正后该值恢复本义：分片到达即重置，只掐"真的停止吐字"的卡流，
	// 不再是整段硬超时（旧实现把慢而正常的长推理流式误杀）。
	// Stream idle timeout in seconds
	StreamIdleTimeoutSec int `json:"stream_idle_timeout_sec"`
	// ConsultDailyCalls §FIX-7(20260919)：AI 顾问（咨询）单独的当日调用预算（0=不设限）。
	// 咨询出呼走运营账号统一密钥、全体用户共用，总日预算之外再给咨询封顶，
	// 防高频问答吃光新闻归因/D1 当日配额。超限当日 429，次日自动恢复。
	// Consultation daily call budget
	ConsultDailyCalls int64 `json:"consult_daily_calls"`
}

// StreamingEnabled 返回流式响应是否启用：未显式配置（nil）时默认开启。
// （StreamingEnabled reports whether streaming is enabled; nil (unset) means enabled by default.）
func (c *LLMConfig) StreamingEnabled() bool {
	if c == nil || c.Stream == nil {
		return true
	}
	return *c.Stream
}

// ThemeConfig 主题白名单和黑名单。
// （ThemeConfig is the theme watch-list and black-list configuration.）
type ThemeConfig struct {
	// 排除主题黑名单
	BlackList []string `json:"black_list"`
}

// DrawdownRule 回撤规则：触发阈值时执行对应操作。
// （DrawdownRule defines a drawdown rule: when the threshold is hit, the action fires.）
type DrawdownRule struct {
	// 回撤百分比阈值
	Pct float64 `json:"pct"`
	// 触发操作（如 "减仓"/"清仓"）
	Action string `json:"action"`
}

// ComplianceConfig 合规配置。
// （ComplianceConfig is the compliance configuration.）
type ComplianceConfig struct {
	// 是否启用合规模式
	ComplianceMode bool `json:"compliance_mode"`
}

// RiskCtrlConfig 风控配置：止损规则、合规模式、组合回撤限制等。
// （RiskCtrlConfig is the risk-control config: stop-loss rules, compliance mode, portfolio drawdown cap, etc.）
type RiskCtrlConfig struct {
	// 合规模式
	Compliance ComplianceConfig `json:"compliance"`
	// 是否启用 M8 风控
	M8Enabled bool `json:"m8_enabled"`
	// 组合最大回撤百分比
	M8PortfolioDrawdownPct float64 `json:"m8_portfolio_drawdown_pct"`
	// 单只股票最大仓位比例
	PerStockMax float64 `json:"per_stock_max"`
}

// StopLossConfig 止损配置：买入后回撤阶梯规则。
// （StopLossConfig holds stop-loss rules as a ladder of post-buy drawdown thresholds.）
type StopLossConfig struct {
}

// PositionConfig 仓位配置：总仓位上限 + 持仓当日跌幅提醒阈值。
// （PositionConfig caps the total portfolio position and sets the daily-drop alert threshold.）
type PositionConfig struct {
	// 最大总仓位比例
	MaxTotalPositionPct float64 `json:"max_total_position_pct"`
	// AutoTrackSignals 买入信号自动纸面开仓（C3）：置真时引擎把 buy 信号写入持仓记录，
	// 激活 CheckPositionsExits 离场路径（止盈/止损/超期提醒）。仅纸面记录，不真实下单。
	// （AutoTrackSignals auto-paper-opens a position on buy signals (C3): the engine writes the buy into
	// the holding log so the CheckPositionsExits exit path activates. Paper-only, never really orders.）
	// 买入信号自动纸面开仓
	AutoTrackSignals bool `json:"auto_track_signals"`
	// ATREnabled ATR 动态止损开关（C4）：置真时以 ATRStopMult×ATR 替代固定百分比止损
	// （龙头全出/双凸硬止损/N形硬止损/龙回头止损）。默认开。
	// （ATREnabled turns on ATR-based dynamic stops (C4): ATRStopMult×ATR replaces the fixed-percentage
	// stops — dragon full-out / double-bump hard stop / n-shape hard stop / dragon-return stop-loss.）
	// ATR是否启用
	ATREnabled bool `json:"atr_enabled"`
	// ATRStopMult ATR 止损倍数（止损距离 = 该倍数 × ATR，默认 2.5）。
	// （ATRStopMult is the ATR stop multiplier — stop distance = multiplier × ATR, default 2.5.）
	// ATR 止损倍数
	ATRStopMult float64 `json:"atr_stop_mult"`
	// DailyDropAlertPct 持仓当日跌幅(%)提醒阈值：当日涨跌幅 ≤ -该值 时，
	// 无论成本盈亏是否触及止损线，都在持仓提醒中提示（<=0 用默认 5）。
	// （DailyDropAlertPct is the intraday daily-drop alert threshold for holdings: when a held stock's
	// daily change ≤ -threshold, a holding alert fires regardless of cost-based P/L (<=0 defaults to 5).）
	// 持仓当日跌幅提醒阈值(%)
	DailyDropAlertPct float64 `json:"daily_drop_alert_pct"`
}

// ── §DYN-SIZE 动态仓位合成配置 ──────────────────────────────────────────────────
//
// SizingConfig 动态仓位合成配置（docs/DYN_SIZE_FINAL_PLAN_20261016.md §4）。
//
// 分层合成（这是本方案的核心口径，勿改成纯连乘）：
//
//		BuyScale  = clamp( min( Π权重因子 , m_上限因子1 , m_上限因子2 , ... ) , Floor , Cap )
//		Downgrade = 任一硬拦因子命中（情绪冰点 / 风险档Red / D1利空且风险档≥Yellow / 连续止损熔断）
//
//	  - 权重/倾向类（信号质量、Kelly、波动率、情绪、状态、风险档、宏观影响期/前瞻、节前、大盘跌幅、
//	    LLM利空、广度）**乘性连乘 Π**——它们各自描述"这件事让仓位该多大"；
//	  - 上限类（总仓位、权益回撤）各自算一个 0~1 乘子后**取 min**——它们描述"不能超过某条线"，
//	    连乘会把同一风险（波动高与相关性高常是同一件事的投影）惩罚两次。
//
// §DYN-GLOBAL（2026-10-24 owner 裁决一）起出厂默认改为**下发态**：Enabled=true、
// BudgetMode=dynamic、Shadow=false。三把键必须同时成立才算真下发（见 EnabledOn/
// BudgetModeOf/ShadowOn），任何一把没到位都只是影子读数。
// 零值字段一律由 WithDefaults 补出厂默认（缺键=跟随新全局口径；显式 legacy/false=账号级退路）。
//
// English: since §DYN-GLOBAL (owner ruling 1, 2026-10-24) the factory default is the *delivering*
// state: Enabled=true, BudgetMode=dynamic, Shadow=false. All three keys must hold for the scale to
// reach real orders; any one missing leaves shadow-only reads. WithDefaults fills missing keys with
// the new defaults, while an explicit legacy/false stays as the account-level escape hatch.
type SizingConfig struct {
	// BuyRoomGuard §BUY-ROOM-GUARD（2026-11-05）发送前预算复核的退路开关。
	// nil（缺省）＝开：这笔买单在发出前必须过"目标剩余或可用资金 − 同轮他人预占"这道算术。
	// 显式 false 才回到今天的形态——今天那行算术是 `限 = 剩余 + 他人预占`，
	// 别人的额度把自己的上限抬高，同轮两笔各花全额把仓位控制打穿（owner 11-05 令补）。
	// 这是缺陷修复的即时退路，不是新功能，所以缺省不守"缺省＝今天"的惯例。
	// English: kill-switch for the pre-send budget backstop; nil = on. Default-on because the
	// behaviour it replaces was an arithmetic inversion on the money path, not a feature.
	BuyRoomGuard *bool `json:"buy_room_guard,omitempty"`
	// Enabled 总开关。§DYN-GLOBAL 后默认开（nil=开，见 EnabledOn）。
	// 改成指针的原因：旧 `bool` 让 WithDefaults 无法区分"这个键没写过"和"显式关了"——
	// 而 `json:"enabled"` 无 omitempty，任何物化过的账号载荷里都躺着 `"enabled":false`。
	// 若只把出厂默认翻成 true，存量账号会**静默留在关闭态**，正是本项目最忌的
	// "以为开了其实没开"。指针 + 访问器把这两态真正分开。
	// English: master switch, on by default (nil = on). A pointer is required because the old plain
	// bool could not tell "key absent" from "explicitly false" — and every materialized payload
	// carries "enabled":false, so flipping the factory default alone would silently leave existing
	// accounts disabled.
	Enabled *bool `json:"enabled,omitempty"`
	// BudgetMode 预算口径（账号级）：dynamic=动态仓位是唯一预算决策者（v3 定稿，新默认）；
	// legacy=旧固定金额/战法分配/每日闸，只作为**账号级显式退路**保留。
	// 空串按新默认 dynamic；其余无法识别的取值按 legacy 处理并由 BudgetModeDrift 出声报警。
	// English: account-scoped budget pipeline. "dynamic" (the new default) makes dynamic sizing the
	// sole budget authority; "legacy" is kept only as an explicit per-account escape hatch. An empty
	// value follows the new default; any other unrecognized value is treated as legacy and reported.
	BudgetMode string `json:"budget_mode,omitempty"`
	// Mode 动态仓位合成口径：product=旧连乘（默认，逐字回归）；power_mean=分组幂平均（v3）。
	// English: factor synthesis mode — "product" is the legacy byte-identical path, "power_mean"
	// is the v3 grouped power mean.
	Mode string `json:"mode,omitempty"`
	// PowerP 幂平均指数（默认 0.5；0=几何平均）。仅 power_mean 生效。
	// 用指针区分“未设置”（nil→0.5）与显式 0（几何平均）——旧 float 实现把 0 当缺省，
	// 导致 v3 文档承诺的 p=0 永远无法生效。
	// English: power-mean exponent (nil defaults to 0.5; explicit 0 = geometric mean). A pointer is
	// required to tell "unset" apart from the meaningful zero.
	PowerP *float64 `json:"power_p,omitempty"`
	// GroupFloors 分组低于此值时抬到地板，避免单组全军覆没把仓位压到不可交易。
	// 键：market（市场组，默认 0.45）/ stock（个股组，默认 0.35）。
	// English: per-group floors — market (0.45) and stock (0.35) by default.
	GroupFloors map[string]float64 `json:"group_floors,omitempty"`
	// Shadow 影子模式（§DYN-GLOBAL 后出厂默认 false=真下发；nil 由 WithDefaults 补成出厂值）。
	// 与 Enabled 相互独立：Enabled=true 且 Shadow=true 时合成照算、只留痕不下发，用于灰度对照。
	// English: shadow mode; the factory default is now false (deliver). Independent from Enabled —
	// Enabled=true with Shadow=true still computes the scale but only logs it, for gray comparison.
	Shadow *bool `json:"shadow,omitempty"`
	// PolicyVersion §DYN-GLOBAL 迁移标记：由 MigrateSizingToGlobalDefault 写入（=1），
	// 作用是**只迁一次**——迁移之后账号再显式改回 legacy，重启不会被再次抬走。
	// English: §DYN-GLOBAL migration marker, written once by the startup migration so that a later
	// deliberate account-level switch back to legacy is never overwritten again on restart.
	PolicyVersion int `json:"policy_version,omitempty"`
	// Floor 合成缩放地板（默认 0.15）——任何利空叠加也不会把单笔仓位压到该值以下。
	Floor float64 `json:"floor"`
	// Cap 合成缩放上限（默认 1.15）——允许"进攻档"（比基准加仓）但设硬顶。
	Cap float64 `json:"cap"`
	// KellyLambda Fractional Kelly 系数 λ（默认 0.5，López de Prado 半凯利）。
	KellyLambda float64 `json:"kelly_lambda"`
	// KellyMinProb 最小优势概率（默认 0.52）：置信度低于此值视为"无优势"→固定 0.6 缩放。
	KellyMinProb float64 `json:"kelly_min_prob"`
	// VolTargetPct 个股波动率目标（ATR 占现价百分比，默认 2.0）：低波动股放大、高波动股缩小。
	VolTargetPct float64 `json:"vol_target_pct"`
	// VolClampLo/VolClampHi 波动率乘子限幅（默认 0.5 / 1.5）。
	VolClampLo float64 `json:"vol_clamp_lo"`
	VolClampHi float64 `json:"vol_clamp_hi"`
	// EmotionScales 情绪相位映射（键：退潮/背离/高潮/发酵/启动；冰点走硬拦不进本表）。
	EmotionScales map[string]float64 `json:"emotion_scales,omitempty"`
	// StateScales 市场状态映射（键：bull/range/bear；状态机关闭时该因子弃权）。
	StateScales map[string]float64 `json:"state_scales,omitempty"`
	// TierScales 风险档金额权重（键：Yellow/Red）。Red 默认 0.30（§N6-RISK 2026-10-21 owner 裁决：
	// 用权重收束而不是一刀切硬拦；只有 red_block_new_buy=true 才在信号层整笔拒绝）。
	// English: risk-tier money weights (Yellow/Red). Red defaults to 0.30 — the owner prefers
	// tightening over blanket rejection; full rejection only when red_block_new_buy is on.
	TierScales map[string]float64 `json:"tier_scales,omitempty"`
	// BreadthMissingScale 广度读数缺失时的小幅降权乘子（默认 0.90 = 10%，owner 2026-10-21 裁决：
	// 不按 bull→range→bear 整档下调，只做小百分比因子降权；数据恢复即回到真实广度乘子）。
	// English: small multiplicative haircut when breadth data is missing (default 0.90 = 10%);
	// restored to the real breadth factor as soon as the reading returns.
	BreadthMissingScale float64 `json:"breadth_missing_scale"`
	// MacroWindowScales 宏观影响期缩放（键：high/medium/low）。
	MacroWindowScales map[string]float64 `json:"macro_window_scales,omitempty"`
	// MacroLeadDays 事件前瞻交易日数（默认 5）：事件前 N 个交易日起渐进收仓。
	MacroLeadDays int `json:"macro_lead_days"`
	// MacroLeadCurve 前瞻曲线，下标 0 = 距事件 MacroLeadDays 个交易日（默认 [0.9,0.85,0.8,0.7,0.5]）。
	MacroLeadCurve []float64 `json:"macro_lead_curve,omitempty"`
	// MacroEventDayScale 事件当日（T日）缩放（默认 0.30）——与前瞻曲线尾部相接。
	MacroEventDayScale float64 `json:"macro_event_day_scale"`
	// HolidayScales 节前分级（键：weekend/small1/small2/long1/long2/long3，数字=节前第 N 个交易日）。
	// 未加载日历（CalendarLoaded=false）时该因子**弃权**（绝不把"未知"当"普通日"）。
	HolidayScales map[string]float64 `json:"holiday_scales,omitempty"`
	// HolidayBlockNew 长假前最后一日禁止新开仓（默认 false，owner 风险偏好项）。
	HolidayBlockNew *bool `json:"holiday_block_new,omitempty"`
	// IndexScaleThresholds 大盘跌幅映射（键：-1 / -2 / deep，deep 表示 ≤-2% 档）。
	IndexScaleThresholds map[string]float64 `json:"index_scale_thresholds,omitempty"`
	// LLMBearishScale 个股 LLM 利空缩放（默认 0.5，首次接入买入侧）。
	LLMBearishScale float64 `json:"llm_bearish_scale"`
	// MaxTotalPositionPct **目标仓位天花板**（默认 1.00；0=不启用＝不额外封顶）。
	// §DYN-SIZE v4（2026-10-26）：语义从"逐笔缩放乘子"改为"目标仓位的天花板"——
	// 0.80 作为缩放乘子在半仓时恒等于 1.0（永不约束），正是 owner 报的"一笔打满"的根因之一；
	// 现在账户级约束由 `Tgt=总资产×min(MarketScale, 本值)` 与 ordbudget 的 TargetRoom 承担，
	// 本值只做**极端行情下的额外上限**（owner：大牛市满仓也不是不行，故默认放到 1.00）。
	// English: now the ceiling of the account target position, not a per-trade multiplier.
	MaxTotalPositionPct float64 `json:"max_total_position_pct"`
	// TPoolIdentityEnabled **T 池恒等式开关**（owner 2026-12-02 18:1x 裁决，缺省 false）。
	// true 才把"T 仓 = 总资产 − max(动态仓, 战略仓)"接进下单口；false 时恒等式只出读数，
	// 下单逐字走今天的每票比例口径。必须是指针：缺键读 false，稀疏 merge 不会悄悄翻出厂档。
	TPoolIdentityEnabled *bool `json:"t_pool_identity_enabled,omitempty"`
	// PerTradePositionPct 单笔基准仓位（占**总资产**比例，默认 0.10）。
	// §DYN-SIZE v4 新增：旧模型没有这个数——单笔金额＝总资产×Base×Scale，Scale 中性 1.0 时
	// 单笔可用满权益（owner 报的"新委托将近半仓、成交即满仓"）。现在单笔上限先由本键钉死，
	// 再乘 MarketScale×StockScale，最后与目标剩余空间取小。
	// English: the per-trade base weight (share of total assets) that anchors one order before scaling.
	PerTradePositionPct float64 `json:"per_trade_position_pct"`
	// PerTradePositionMaxPct 单笔上限（占**总资产**比例，默认 0.30）。
	// owner 2026-10-27：「单笔占比按因子在 10%~30% 之间动」——下限是本键上一行的
	// PerTradePositionPct，生效值由 signalctl.PerTradePct 算出：
	// eff = lo + (hi−lo)×(MarketScale×StockScale)，再硬夹 [lo,hi]。
	// 为什么必须有上限：只有下限时，因子再好也只是 10%——账户小的时候单笔偏碎；
	// 只有上限时，弱市也会满额——所以两端都要钉住。两值都钳到 ≤0.5：
	// 单笔超过半仓在任何风控口径下都没有意义。
	// English: per-trade upper bound (default 30%); the effective share is
	// lo + (hi−lo)×(MS×SS) clamped into [lo,hi] (owner 2026-10-27: 10%~30% by factors).
	PerTradePositionMaxPct float64 `json:"per_trade_position_max_pct"`
	// ClusterCapPct §T-COST B3 相关性簇上限（占**总资产**百分数，默认 40；显式 0=关）。
	// 簇＝"同一注赌注"：近 60 日收益 ρ≥ClusterRho 或同行业（见 internal/cluster）。
	// 它管的是单票 35% / 行业 35% 管不到的形态——不同行业、走势却几乎一样的三四只票。
	// 用指针而不是 float64 是必须的：**缺键**要读成出厂 40（新账号默认有这条帽），
	// **显式 0** 要读成"关"（热生效回滚位）。平面 float 分不开这两件事——那正是
	// `enabled *bool` 在 TConfig 里用指针的同一个理由。
	// English: pointer on purpose — an absent key means the factory 40, an explicit 0 means off.
	ClusterCapPct *float64 `json:"cluster_cap_pct,omitempty"`
	// ClusterRho 相关性簇的合并阈值（默认 0.70；≤0 走出厂默认）。
	// 0.7 是 owner 2026-10-27 拍板值：低于它多是"同板块轮动"，高于它才像"同一注"。
	// English: correlation threshold for merging two codes into one cluster (default 0.70).
	ClusterRho float64 `json:"cluster_rho"`
	// MaxDrawdownPct 账户权益回撤熔断（默认 0.10；显式 0=关闭）：回撤达此比例时按 pysystemtrade
	// risk_overlay 口径计算账户级读数/诊断（account_scale）；它不参与市场因子、动态仓位或 T。
	// 用指针是三态：nil=缺键取默认 0.10，非 nil=原值（显式 0 关闭）。
	MaxDrawdownPct *float64 `json:"max_drawdown_pct,omitempty"`
	// StoplossGuardCount 连续止损熔断次数（默认 4；0=不启用）：回看窗内止损达该次数即硬拦新开仓。
	StoplossGuardCount int `json:"stoploss_guard_count"`
	// StoplossGuardWindowDays 连续止损回看窗（交易日，默认 1）。
	StoplossGuardWindowDays int `json:"stoploss_guard_window_days"`
	// SLOffsetPerPct 止损放宽系数（pt / 大盘每跌 1%，默认 3.0）：大盘 -2% → 止损下浮 3pt。
	SLOffsetPerPct float64 `json:"sl_offset_per_pct"`
	// SLOffsetCap 止损放宽上限（pt，默认 4.0）。
	SLOffsetCap float64 `json:"sl_offset_cap"`
	// TPOffsetPerPct 止盈上浮系数（pt / 大盘每跌 1%，默认 3.0）。
	TPOffsetPerPct float64 `json:"tp_offset_per_pct"`
	// TPOffsetCap 止盈上浮上限（pt，默认 5.0）。
	TPOffsetCap float64 `json:"tp_offset_cap"`
	// SLOffsetMinIndexDrop 触发止损放宽的大盘跌幅门槛（%，默认 1.0）。
	SLOffsetMinIndexDrop float64 `json:"sl_offset_min_index_drop"`
	// BearSLTightenPt 趋势破位时止损收紧（pt，默认 1.0）——两态判别中的"趋势下跌"腿。
	BearSLTightenPt float64 `json:"bear_sl_tighten_pt"`
	// SLOffsetRiskBudgetKeep 放宽止损强制同比例缩仓（默认 true）：止损 6%→9% ⇒ 仓位 ×6/9。
	// 不缩仓等于股灾日把单笔最大亏损放大 50%（owner 已裁决强制）。
	SLOffsetRiskBudgetKeep *bool `json:"sl_offset_risk_budget_keep,omitempty"`
	// SectorFactorEnabled §SECTOR-FACTOR 板块四象限因子总开关。**出厂开**（nil=true，与
	// EnabledOn 同语义）：owner 2026-12-09 令「开关出厂要开」，交付即参与 stock 组第 7 项；
	// 稀疏语义下显式写 false 才是账号级退路。**observe 仍只活在云端**（不烘载体）。
	// English: §SECTOR-FACTOR master switch for the sector-quadrant factor. On by default
	// (nil=true, same semantics as EnabledOn); an explicit false is the per-account opt-out.
	SectorFactorEnabled *bool `json:"sector_factor_enabled,omitempty"`
	// SectorFactorAmp 板块因子幅度（±）。出厂 0.30；读侧硬夹 [0.05,0.50]。
	// 为什么 0.30：`stock` 组 power_p=0.5、n=7 时，amp=0.30 才给出 ×1.0405 / ×0.9539 的
	// 真实效应（amp=0.10 只有 ±1.5%，比噪声还小）。上限 0.50 保证 1−amp 仍高于
	// group_floor_stock=0.35，单因子永不把组值压到地板（§3.4）。
	// English: perturbation amplitude, factory 0.30, hard-clamped to [0.05,0.50] on read.
	SectorFactorAmp *float64 `json:"sector_factor_amp,omitempty"`
	// SectorFactorObserve P2 观察开关（**仅云端**）。observe 时照算板块因子但不进 vals、
	// 不改 StockScale，只在 reason 带一段读数。出厂 false；**不进三处同改链、不烘载体**——
	// 加进 SIZING_DEFAULTS 会让载体 g9 闸去找那个键并 ABORT（§4.1 / §8 ⑫）。
	// English: P2 observe-only switch, cloud-only. Computes the factor but never feeds vals or
	// StockScale; the reading goes into reason. Deliberately not in the carrier same-change chain.
	SectorFactorObserve *bool `json:"sector_factor_observe,omitempty"`
	// SellBoostLevel 卖出加权档位（L1/L2/L3，默认 L2）。
	SellBoostLevel string `json:"sell_boost_level"`
	// T §T-MODE 做 T（正 T / 反 T）的账号级参数（2026-10-24 owner 裁决四，施工波次 W6/W7）。
	// 挂在本结构而不是新开键空间：做 T 的开关与预算口径强耦合（Q5 明确 legacy 档下必须禁用），
	// 两套配置分居两个键就会出现"预算已回退 legacy、做 T 还开着"的不可表达组合。
	// English: §T-MODE per-account T-round parameters, kept inside the sizing payload on purpose —
	// the T switch is coupled to the budget pipeline (Q5 forbids T under legacy), so splitting them
	// across two keys would make the illegal combination representable.
	T TConfig `json:"t,omitempty"`
	// FlowFactor §FLOW-FACTOR（2026-10-25）：净流入 dynamic 因子配置（5 日/当日买入 +
	// 净流出卖出加权，docs/MODPLAN_UAT_FLOWFACTOR_20261025.md §2.6）。挂在 SizingConfig
	// 而不是新开键空间：因子加权与预算口径强耦合（legacy 档下 dynamic 不生效，因子同样不生效）。
	// English: net-inflow dynamic-factor config; kept inside the sizing payload on purpose —
	// factor weighting is coupled to the budget pipeline, so a separate key would make the
	// illegal "legacy budget + flow factor" combination representable.
	FlowFactor FlowFactorConfig `json:"flow_factor,omitempty"`
	// Evo §SIZING-EVO（2026-10-25）：动态仓位+因子加权的自动回测研究配置（独立回路，
	// 方法论同构自动研究但零 import internal/research，方案 §2.7.0）。
	// English: auto-backtest-research config for the sizing synthesizer (independent loop).
	Evo EvoConfig `json:"evo,omitempty"`
}

// TConfig §T-MODE 做 T 参数（2026-10-24 owner 裁决四）。
//
// 做 T 是**执行手法不是新战法**（Q12）：不注册进 strategy 枚举、不进战法白名单、不进战法统计、
// 不进契约台账的战法面——它只作为持仓上的一种"当日回转"操作挂在模拟盘执行器里。
// 之所以不给每个字段设出厂非零值：整块默认关（Enabled=nil），所有阈值都由访问器兜底，
// 这样"账号从没配过"与"账号显式配成默认值"在落盘上仍可区分（与 §DYN-GLOBAL 的三态口径同源）。
// English: §T-MODE — T is an execution technique, not a strategy (ruling Q12), so it never enters the
// strategy enum / whitelist / statistics. The whole block defaults to off; every threshold is
// resolved by an accessor so "never configured" stays distinguishable from "configured to default".
type TConfig struct {
	// Enabled 总开关：**nil＝出厂开**；显式 false 才关（一键止血）。
	// 2026-10-26 六轮裁决 T4-12（owner：「T 生产打开」）**推翻**旧 Q14「先只在模拟盘开、
	// 跑够交易日再谈实盘灰度」：本批发版后实盘日内回转直接生效，不设纸面观察期。
	// 补偿控制不是把开关关回去，而是方案 §8.11.5 的四条：配置热停一键止血、`mode` 可临时降
	// buy_first、发版当日 §6.3 B 组逐条签字不过就当晚回退、纸面账号先做回滚演练。
	// English: shipped default is ON (owner overturned the paper-only ramp); the safety net moved
	// from "off by default" to hot-stop plus same-day acceptance checks.
	// 注意 nil 与显式 false 必须可分：面板要能区分"没配过"与"owner 主动关掉"。
	Enabled *bool `json:"enabled,omitempty"`
	// ShadowNoT §T-COST B5（2026-10-27）"做 T vs 不做 T"影子账开关（默认 false，观察期由 owner 打开）。
	// 影子账与真实账同信号/同资金/同仓位模型，唯一差别是不执行 T 腿；它**不参与任何判定**，
	// 打开无资金风险（Room/预算/风控零引用，由纸面包的静态扫描测试兜底）。关掉即停镜像。
	// English: §T-COST B5 no-T shadow switch (default off). The shadow book mirrors every non-T fill
	// and skips T legs only; it never feeds Room/budget/risk decisions.
	ShadowNoT bool `json:"shadow_no_t,omitempty"`
	// Mode 允许的方向：""/"both"＝正反都做；"buy_first"＝只做正 T（先买后卖）；
	// "sell_first"＝只做反 T（先卖后买）。无法识别的取值按"都不做"处理（资金路径宁可不做）。
	// English: which directions are allowed — ""/both, buy_first, sell_first; unknown means neither.
	Mode string `json:"mode,omitempty"`
	// MaxRoundsPerCodePerDay 单码单日最大回转次数（默认 1）：一次回转＝两腿都成交才算。
	// 限次是为了让手续费/滑点可控——日内回转的成本是确定支出，价差是不确定收入。
	// English: max completed rounds per code per trading day (default 1).
	MaxRoundsPerCodePerDay int `json:"max_rounds_per_code_per_day,omitempty"`
	// IntradayCapPct 机动仓上限（占总持仓百分比，默认 30，沿用 paper.T0Cap 口径）。
	// English: intraday layer cap as a percentage of the position (default 30, same as T0Cap).
	IntradayCapPct float64 `json:"intraday_cap_pct,omitempty"`
	// MinSpreadPct 最小价差（%，默认 1.0）：第二腿相对第一腿的**有利**变动达到该幅度才配对。
	// 反 T 的买回腿与正 T 的卖出腿共用这一个阈值——两腿都是"把第一腿的浮盈落袋"。
	// English: minimum favourable move (%, default 1.0) before the pairing leg fires; shared by both modes.
	MinSpreadPct float64 `json:"min_spread_pct,omitempty"`
	// ── §DYN-T 日内口径与保护阈值（2026-10-26 四轮/五轮/六轮裁决；全部可配，见方案 §8.8）──
	// 设计约束（owner 四轮 C 组第 12 条：「保护阈值还是做配置」，推翻我原本的常量方案）：
	// 保护不再靠"不给人配"，改成三条硬纪律——① 每键有合法区间，越界/非法/NaN 一律回落安全默认；
	// ② 区间**非对称**：收紧方向给足空间，放宽方向封顶（不允许把熔断设成 0、把近极值带设成 0）；
	// ③ 回落必须可观测：TFallbacks() 逐轮上报"哪些键被回落、生效值是多少"，写进日志与面板。
	// English: all thresholds are configurable; protection now comes from asymmetric legal ranges,
	// fail-safe fallbacks, and observable reporting of every fallback rather than from hidden constants.
	VWAPDevPct      float64 `json:"vwap_dev_pct,omitempty"`      // 现价相对分时均线的偏离门（%）
	MinAmplitudePct float64 `json:"min_amplitude_pct,omitempty"` // 日内振幅下限（%）
	LastOpenAt      string  `json:"last_open_at,omitempty"`      // 最后开新腿时刻（HHMM）
	// 下面六个键刻意用指针：这些维度上 **0 是合法配置**（＝不设门/不设该条），而平面字段的零值
	// 分不清"没配"与"配了 0"，会让出厂默认永远不生效（正 T 环境门形同虚设）。
	// English: pointer = tri-state, because 0 is legal here; a plain field could not tell "unset"
	// from "explicitly zero", so the shipped default would never apply.
	MinMarketScale          *float64 `json:"min_market_scale,omitempty"`            // 正 T 环境门
	SellEnvMinMarketScale   *float64 `json:"sell_env_min_market_scale,omitempty"`   // 反 T 环境门（六轮 T6-1：极端弱势就是不做 T）
	IntradaySellCapTotalPct float64  `json:"intraday_sell_cap_total_pct,omitempty"` // 当日反 T 卖腿市值帽（分母 min(总资产,持仓市值)）
	MarketPlungePct         *float64 `json:"market_plunge_pct,omitempty"`           // 大盘急跌停正 T（负值；0＝不设该门）
	NearExtremePct          float64  `json:"near_extreme_pct,omitempty"`            // 近极值带（%）
	LimitDistancePct        float64  `json:"limit_distance_pct,omitempty"`          // 距涨/跌停最小距离（%）
	OpenCoolingMin          float64  `json:"open_cooling_min,omitempty"`            // 开盘冷静期（分钟）
	StopGuardPct            float64  `json:"stop_guard_pct,omitempty"`              // 反 T 否决门的止盈止损距离（%）
	LossBreakerPct          float64  `json:"loss_breaker_pct,omitempty"`            // 买回熔断阈值（%）—— §W-06 起**降级为兼容键**，判定侧不再读取
	// RoundStopPct 本笔 T 止损（**价差率 %，不含费用**）。§W-06-R4（owner 2026-10-29）新增：
	// 价差率 ≤ −该值 ⇒ 跳过价差门立即配平（accelReason 的 "stop"），尾盘买回许可也改读它。
	// 口径是"纯价差"，不是到手盈亏——真实到手还要再减约 0.05~0.1% 的费用。
	// 赔率：min_spread_pct=2.0 与它 2.0 相等 ⇒ 1:1，打平需胜率 50%。
	// English: per-round stop-loss in **spread %** (fees excluded); drives accelReason's "stop"
	// trigger and the end-of-day buy-back permit. Odds are 1:1 against min_spread_pct=2.0.
	RoundStopPct float64 `json:"round_stop_pct,omitempty"`
	// VolRatioMax 个股量能门（§W-09）：折算量比 ≥ 该值 ⇒ 不做该票的 T。**0 合法＝不设该条**。
	// 默认 1.8 = 本仓既有分档的"显著放量"线（position_review.go:215-222），刻意不取 1.2——
	// 1.2 会把"温和放量"也拦掉，盘整市里大半时间都开不了腿。
	// English: per-name volume gate (0 = disabled); 1.8 matches the repo's "significant expansion" tier.
	VolRatioMax *float64 `json:"vol_ratio_max,omitempty"`
	// RegimeGateEnabled T 行情门总开关（§W-09，**默认 true**）。**必须是 *bool**：
	// bool 分不清"没配"与"配了 false"，默认 true 就变成永远 true、关不掉。
	// 它只管 T，与 enhance.market_state_enabled（全局定权维度）是两个东西——后者一旦打开
	// 会让全账户仓位乘 state_scales（range×0.70 / bear×0.40），不是 T 的开关。
	// English: T-only regime gate switch (default true). Deliberately *bool so "unset" stays
	// distinguishable from "explicitly off"; unrelated to enhance.market_state_enabled.
	RegimeGateEnabled *bool    `json:"regime_gate_enabled,omitempty"`
	MinAmountWan      *float64 `json:"min_amount_wan,omitempty"`   // 流动性前置：当日成交额（万元；0＝不设该条）
	MinTurnoverPct    *float64 `json:"min_turnover_pct,omitempty"` // 流动性前置：换手率（%；0＝不设该条）
	MinListedDays     *float64 `json:"min_listed_days,omitempty"`  // 流动性前置：上市天数（0＝不设该条）
	// MinTurnoverTiers §T-TURNOVER-TIER（owner 2026-11-20）：换手率门槛**按流通市值分档**。
	// 大票的日常换手本来就低（500 亿以上日换手 0.3~0.5% 常见），一条 1.5% 的平铺线等于
	// "只许小票做 T"——现网 `t_round skips=step0.5 turnover 0.69% < 1.50%` 就是这条线在拒
	// 一只正常活跃的大票。分档后门槛随票的盘子走：500 亿以上 0.40%、100–500 亿 0.60%、
	// 100 亿以下沿用 1.50%（小票行为**一个字节都没变**）。
	// 语义优先级（不许反过来）：
	//   * 显式配了 MinTurnoverPct（非 nil）⇒ 那枚平铺值就是全局口径，分档整块不生效
	//     （存量手调过的账号不被悄悄改行为；0 仍合法＝不设该条）；
	//   * 否则走本切片（缺省见 defaultTMinTurnoverTiers），按流通市值**从高到低**取第一个命中档；
	//   * 流通市值读不到 ⇒ 退回平铺值（最严档 1.5%），fail-closed 而不是"读不到就放行"。
	// English: §T-TURNOVER-TIER — turnover floor keyed by float market cap. An explicit
	// min_turnover_pct wins and disables the ladder; unknown float cap falls back to the strictest spread.
	MinTurnoverTiers []TTurnoverTier `json:"min_turnover_tiers,omitempty"`
	VWAPCheckTolPct  float64         `json:"vwap_check_tol_pct,omitempty"` // 分时均线主源与分钟链复算的允许偏差（%）
	// ForceUnwindAt 尾盘强制配平时刻（HHMM，默认 "1450"）：正 T 的买腿到点仍未配对 ⇒ 卖出等量
	// 底仓回到原仓位，绝不把机动仓留过夜（机动仓的定义就是"当日买、当日平"）。
	// 反 T 的卖腿到点仍未买回 ⇒ 按 Q8 收摊（不追买），所以这个时刻对它只是"停止新开"的界线。
	// English: end-of-day forced pairing time (HHMM, default 1450). An unpaired buy-first leg sells an
	// equal base amount instead of leaving the intraday layer overnight; for sell-first it only stops
	// new rounds (Q8 forbids chasing the buy-back).
	ForceUnwindAt string `json:"force_unwind_at,omitempty"`

	// fallbacks 是**非导出**的运行时诊断队列（不参与 JSON 序列化）：记录本轮被区间校验挡掉的键
	// 与实际生效值。刻意不放 DefaultSizingConfig，也不落盘——它是"这一轮配置的生效情况"，不是配置本身。
	fallbacks map[string]float64
}

// TTurnoverTier 一档换手率下限（§T-TURNOVER-TIER）：流通市值 ≥ MinCapYi（亿元，含端点）⇒ 用 Pct（%）。
// 分档表按 MinCapYi **从高到低**排列，取第一个命中档；0 仍表示"这一档不设门槛"。
// English: one turnover-floor tier keyed by float market cap (CNY 100M, inclusive lower bound).
type TTurnoverTier struct {
	MinCapYi float64 `json:"min_cap_yi"` // 该档起算流通市值（亿元）
	Pct      float64 `json:"pct"`        // 这档的换手率下限（%）
}

// T 做 T 的出厂阈值（访问器兜底用；刻意不写进 DefaultSizingConfig，理由见 TConfig 注释）。
// English: factory thresholds used by the accessors (deliberately not materialized into defaults).
const (
	// defaultTIntradayCapPct 反 T 底仓比例上限（百分比，总资产口径）：owner 2026-12-10 裁定由 50 回到 **30**
	// （§CLOUD-BOX-UNIFY ITEM-2：50 会留一半仓不能做 T，节奏太慢；30 与 `IntradaySellCapTotalPct=20` 配合，
	// 反 T 可动用 30%、卖出累计封顶 20%）。夹取区间仍 [25,50]，TConfig 整块没被 DefaultSizingConfig 物化，
	// 所以"没配过"的账号自动吃新默认、显式配过的不动。
	// defaultTMinSpreadPct 由 1.0 提到 **2.0**（owner：日内 2% 及以上价差才值得做 T）。
	defaultTIntradayCapPct = 30.0
	defaultTMinSpreadPct   = 2.0
	// 2026-12-08 W6.5：一天一次抓不到节奏（owner 裁决）。硬顶 5 仍在 TMaxRounds() 里。
	defaultTMaxRounds     = 2
	defaultTForceUnwindAt = "1450"
	// defaultTMode 回显用：Mode 空串在语义上等于 both（TSellFirst/TBuyFirst 都放行），
	// 面板若显示空串会被读成"没配方向"，这里显影成 both。
	defaultTMode = "both"
)

// TEnabled 做 T 总开关：**nil 视为出厂开**，只有显式 false 才关（六轮 T4-12 改的默认方向）。
// 关仍然是热生效的止血路径：引擎每轮重读配置，下一轮即停开新腿，在途腿照常配平/收摊。
// English: nil now means on (shipped default); an explicit false is the one-key stop.
func (c TConfig) TEnabled() bool { return c.Enabled == nil || *c.Enabled }

// TShadowNoTOf 影子对照账开关（B5）。布尔无区间可钳，缺失即 false（观察期由 owner 显式打开）。
func (c TConfig) TShadowNoTOf() bool { return c.ShadowNoT }

// TBuyFirst 是否允许正 T（先买后卖）。空串/"both" 都允许，未知取值一律不允许。
// English: whether buy-first rounds are allowed (""/"both" yes, unknown no).
func (c TConfig) TBuyFirst() bool {
	switch c.Mode {
	case "", "both", "buy_first":
		return true
	}
	return false
}

// TSellFirst 是否允许反 T（先卖后买）。空串/"both" 都允许，未知取值一律不允许。
// English: whether sell-first rounds are allowed (""/"both" yes, unknown no).
func (c TConfig) TSellFirst() bool {
	switch c.Mode {
	case "", "both", "sell_first":
		return true
	}
	return false
}

// TIntradayCapPct 单票做 T 上限（占该股当前持仓 %）：合法区间 **[25, 50]**（owner 2026-12-02 18:58）。
// ≤0 回落出厂 50；>50 钳 50（不许放宽到卖光底仓）；0<v<25 钳 25（不许把每票额度压到形同虚设）。
// 这是**单票申请额度**，不是账户总额度——total 由 `Book.TPoolRoomOf` 的 T 池批准。
func (c *TConfig) TIntradayCapPct() float64 {
	if c.IntradayCapPct > 50 {
		c.noteFallback("intraday_cap_pct", 50)
		return 50
	}
	if c.IntradayCapPct <= 0 {
		return defaultTIntradayCapPct
	}
	if c.IntradayCapPct < 25 {
		c.noteFallback("intraday_cap_pct", 25)
		return 25
	}
	return c.IntradayCapPct
}

// TMinSpreadPct 配对价差（%）：≤0 回落出厂 2.0；合法区间 [0.5, 8]，越界回落并记可观测回落。
// 它是**第二腿配对**门槛，与开腿门槛（§8.4.1 偏离门/振幅门）完全分离——旧实现两腿共用一个数，
// 会让"开一条注定配不上对的腿"成为默认行为（方案 §8.4.5 / 评审 P1-6）。
func (c *TConfig) TMinSpreadPct() float64 {
	if c.MinSpreadPct <= 0 {
		return defaultTMinSpreadPct
	}
	if c.MinSpreadPct < 0.5 || c.MinSpreadPct > 8 {
		c.noteFallback("min_spread_pct", defaultTMinSpreadPct)
		return defaultTMinSpreadPct
	}
	return c.MinSpreadPct
}

// TMaxRounds 单码单日最大回转次数（≤0 回落到 1；硬顶 5，防止配置手滑把日内换手放大到成本失控）。
// English: max rounds per code per day (default 1, hard-capped at 5).
func (c TConfig) TMaxRounds() int {
	n := c.MaxRoundsPerCodePerDay
	if n <= 0 {
		n = defaultTMaxRounds
	}
	if n > 5 {
		n = 5
	}
	return n
}

// TForceUnwindHM 尾盘强制配平时刻，返回 4 位 HHMM；格式非法一律回落到 1450
// （宁可早一点平，也不要把机动仓留过夜）。
// English: the forced-pairing time as HHMM, falling back to 1450 on malformed input.
func (c TConfig) TForceUnwindHM() string {
	s := strings.TrimSpace(c.ForceUnwindAt)
	if len(s) != 4 {
		return defaultTForceUnwindAt
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return defaultTForceUnwindAt
		}
	}
	return s
}

// ── §DYN-T 访问器：合法区间 + 非对称封顶 + 回落可观测（方案 §8.8）─────────────────────
//
// 每个键都走 tClamp：值落在 [lo, hi] 内才生效，否则**忽略该值并回落默认**，同时把键名记进
// fallback 上报队列（引擎每轮打一条 `t-config-fallback`）。这样"保护"不再依赖不给配，
// 而是依赖：越界无效 + 放宽有封顶 + 生效值可回显。
// English: every threshold goes through tClamp — out-of-range values are ignored in favour of the
// safe default and reported, so protection comes from validation plus observability, not secrecy.

// T 侧出厂默认（与方案 §8.8 表一一对应；改默认只改这里，不散落在调用点）。
const (
	// defaultSectorFactorAmp §SECTOR-FACTOR 板块因子出厂幅度 ±0.30。
	// 不放 DefaultSizingConfig() 的字面量：那两个键的出厂语义是"不写"（nil＝关/未配），
	// 写进字面量就等于出厂就把开关打开。这里只给出读侧兜底值（§4.1）。
	// English: factory amplitude for the sector factor, used only as a read-side fallback.
	defaultSectorFactorAmp          = 0.30
	defaultTVWAPDevPct              = 0.8
	defaultTMinAmplitudePct         = 2.5
	defaultTLastOpenAt              = "1400"
	defaultTMinMarketScale          = 0.40
	defaultTSellEnvMinMarketScale   = 0.20
	defaultTIntradaySellCapTotalPct = 20.0
	defaultTMarketPlungePct         = -2.0
	defaultTNearExtremePct          = 0.3
	// defaultTLimitDistancePct §C1（2026-10-26）：本批**从常量转成配置键**，但默认值沿用既有常量
	// tRLimitDistancePct（internal/paper/t_rounds.go），不借转配置之机把 1.0% 改小放宽。
	defaultTLimitDistancePct = 1.0
	defaultTOpenCoolingMin   = 15.0
	defaultTStopGuardPct     = 1.5
	defaultTLossBreakerPct   = 3.0
	// defaultTRoundStopPct §W-06-R4（owner 2026-10-29 第 7 条追加裁决）：本笔 T 止损 2.0（价差率）。
	// 定 2.0 而不是 2.5 的理由是**赔率**：min_spread_pct 也是 2.0，一笔好 T 赚 2.0、一笔坏 T 亏 2.5
	// ⇒ 打平需胜率 55.6%（1:1.25 的赔率倒挂）；改成 2.0 后是 1:1、打平需 50%。
	defaultTRoundStopPct = 2.0
	// defaultTVolRatioMax §W-09：1.8 = 既有分档的"显著放量"线。0 合法（＝不设该条）。
	defaultTVolRatioMax = 1.8
	// defaultTRegimeGateEnabled §W-09：行情门默认生效（owner 2026-10-29 裁决"默认改成 true"）。
	// 注意这不是 enhance.market_state_enabled 的默认值——那个键改不得，见 §W-09「0）」。
	defaultTRegimeGateEnabled = true
	defaultTMinAmountWan      = 3000.0
	defaultTMinTurnoverPct    = 1.5
	defaultTMinListedDays     = 60.0
	defaultTVWAPCheckTolPct   = 0.1
	// tLastOpenAtHardTopHM 唯一保留的硬顶：14:45 之后开腿基本配不上对，只能带半态进收盘竞价。
	// 它由竞价结构决定而非风险偏好，因此**不随"保护阈值改配置"一起放开**（方案 §8.4.4）。
	tLastOpenAtHardTopHM = 1445
)

// defaultTMinTurnoverTiers §T-TURNOVER-TIER 出厂三档（owner 2026-11-20）：
// 流通市值 ≥500 亿 ⇒ 0.40%；100–500 亿 ⇒ 0.60%；<100 亿 ⇒ 1.50%（＝旧平铺值，小票行为一字未改）。
// 顺序**必须从高到低**：解析取"第一个 MinCapYi 命中"的档，倒序会让所有票都落到最低档。
// English: factory turnover ladder, ordered high→low; the first matching tier wins.
var defaultTMinTurnoverTiers = []TTurnoverTier{
	{MinCapYi: 500, Pct: 0.40},
	{MinCapYi: 100, Pct: 0.60},
	{MinCapYi: 0, Pct: 1.50},
}

// §SELL-LEG-GUARD D-3（owner 2026-12-01）：T 腿的 VWAP 偏离与日内振幅也按
// 流通市值分档，形状与 T-TURNOVER-TIER 完全相同（高→低，首个命中档胜出）。
// 市值读不到时载体退回最严档（平铺值），绝不因为"看不见"而放宽。
// English: float-cap tiers for the T leg's VWAP-deviation and amplitude gates.
var defaultTVWAPDevTiers = []TTurnoverTier{
	{MinCapYi: 500, Pct: 0.5},
	{MinCapYi: 100, Pct: 0.6},
	{MinCapYi: 0, Pct: 0.8},
}

var defaultTAmplitudeTiers = []TTurnoverTier{
	{MinCapYi: 500, Pct: 2.0},
	{MinCapYi: 100, Pct: 2.2},
	{MinCapYi: 0, Pct: 2.5},
}

// TVWAPDevTiersOf 返回 T 腿 VWAP 偏离的出厂市值分档表。与换手率分档不同，
// 本批不接受账号级覆盖：三道闸必须读同一条市值尺子，单独放宽会破坏同向性。
func (c *TConfig) TVWAPDevTiersOf() []TTurnoverTier { return defaultTVWAPDevTiers }

// TMinAmplitudeTiersOf 返回 T 腿日内振幅的出厂市值分档表，口径与 VWAP 偏离分档一致。
func (c *TConfig) TMinAmplitudeTiersOf() []TTurnoverTier { return defaultTAmplitudeTiers }

// tRange 一个键的合法区间（lo/hi 为**含端点**的可生效范围）。
type tRange struct {
	def float64
	lo  float64
	hi  float64
}

// tClamp 取值并做区间校验；命中回落时把键名记进 c.fallbacks（由 TFallbacks 消费）。
// NaN/0 值与越界同处置：这些键的"没配"与"配坏"都必须落到同一个安全默认上。
func (c *TConfig) tClamp(key string, v float64, r tRange) float64 {
	// v==0 且该键的下界为正 ⇒ 这是"账号根本没配这个键"（JSON 缺省就是零值），静默用出厂默认，
	// **不记回落**——回落日志要留给"配了但配错"，否则每个老账号每轮都会刷出十几个假回落。
	if v == 0 && r.lo > 0 {
		return r.def
	}
	if math.IsNaN(v) || v < r.lo || v > r.hi {
		c.noteFallback(key, r.def)
		return r.def
	}
	return v
}

// noteFallback 记录"该键的落盘值被忽略、实际生效值是 X"。
// 队列长度设上限（16）：这是同一份配置每轮重复命中的诊断信息，不需要无限增长。
func (c *TConfig) noteFallback(key string, eff float64) {
	if c.fallbacks == nil {
		c.fallbacks = map[string]float64{}
	}
	if len(c.fallbacks) >= 16 {
		return
	}
	c.fallbacks[key] = eff
}

// TFallbacks 返回本轮被回落的键 → 实际生效值（引擎据此打 `t-config-fallback` 日志并送面板）。
// 调用后队列清空，避免同一键每 5 秒重复刷屏。
// English: drains the fallback report so the engine can log/echo the effective values once.
func (c *TConfig) TFallbacks() map[string]float64 {
	m := c.fallbacks
	c.fallbacks = nil
	if len(m) == 0 {
		return nil
	}
	return m
}

// VWAPDevPctOf 现价相对分时均线的偏离门（%）。
func (c *TConfig) VWAPDevPctOf() float64 {
	return c.tClamp("vwap_dev_pct", c.VWAPDevPct, tRange{defaultTVWAPDevPct, 0.3, 5})
}

// TMinAmplitudePctOf 日内振幅下限（%）：开腿门槛必须给配对留出空间，否则就是开一条注定配不上的腿。
func (c *TConfig) TMinAmplitudePctOf() float64 {
	return c.tClamp("min_amplitude_pct", c.MinAmplitudePct, tRange{defaultTMinAmplitudePct, 1, 10})
}

// TLastOpenHM 最后开新腿时刻（HHMM）。格式非法回落 "1400"；**晚于 1445 一律钳到 1445**（唯一硬顶）。
func (c *TConfig) TLastOpenHM() string {
	s := strings.TrimSpace(c.LastOpenAt)
	if len(s) != 4 {
		c.noteFallback("last_open_at", 1400)
		return defaultTLastOpenAt
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			c.noteFallback("last_open_at", 1400)
			return defaultTLastOpenAt
		}
		n = n*10 + int(r-'0')
	}
	if n < 945 || n > 1445 {
		// 越界不是"按默认"而是"按最近可行值"：配成 1500 的人想要的是"尽量晚"，钳到 1445 比跳回 1400 更符合意图。
		if n > 1445 {
			c.noteFallback("last_open_at", tLastOpenAtHardTopHM)
			return "1445"
		}
		c.noteFallback("last_open_at", 1400)
		return defaultTLastOpenAt
	}
	return s
}

// TMinMarketScaleOf 正 T 环境门（MS 低于此值不开买腿）。0 是合法配置（＝不设门），用负值/NaN 判缺失。
func (c *TConfig) TMinMarketScaleOf() float64 {
	v := c.MinMarketScale
	if v == nil {
		return defaultTMinMarketScale // 没配＝出厂门限 0.40
	}
	if math.IsNaN(*v) || *v < 0 || *v > 1 {
		c.noteFallback("min_market_scale", defaultTMinMarketScale)
		return defaultTMinMarketScale
	}
	return *v
}

// TSellEnvMinMarketScaleOf 反 T 环境门。刻意允许 0（＝不加门，回到三轮时的行为），
// 但若配成高于正 T 门限（反直觉），按"取两者较小值"生效并记回落，避免反 T 比正 T 更难做。
func (c *TConfig) TSellEnvMinMarketScaleOf() float64 {
	v := defaultTSellEnvMinMarketScale
	if p := c.SellEnvMinMarketScale; p != nil {
		if math.IsNaN(*p) || *p < 0 || *p > 1 {
			c.noteFallback("sell_env_min_market_scale", defaultTSellEnvMinMarketScale)
		} else {
			v = *p
		}
	}
	if ms := c.TMinMarketScaleOf(); v > ms {
		c.noteFallback("sell_env_min_market_scale", ms)
		v = ms
	}
	return v
}

// TIntradaySellCapTotalPctOf 当日反 T 卖腿市值帽（%，分母由调用方按 min(总资产, 持仓市值) 给）。
func (c *TConfig) TIntradaySellCapTotalPctOf() float64 {
	return c.tClamp("intraday_sell_cap_total_pct", c.IntradaySellCapTotalPct, tRange{defaultTIntradaySellCapTotalPct, 5, 50})
}

// TMarketPlungePctOf 大盘急跌停（负值）。区间 [-10, 0]：0 合法（＝不设此门）。
func (c *TConfig) TMarketPlungePctOf() float64 {
	v := c.MarketPlungePct
	if v == nil {
		return defaultTMarketPlungePct
	}
	if math.IsNaN(*v) || *v > 0 || *v < -10 {
		c.noteFallback("market_plunge_pct", defaultTMarketPlungePct)
		return defaultTMarketPlungePct
	}
	return *v
}

// TNearExtremePctOf 近极值带（%）：下限 0.1，防止配成 0 变成"贴着日内极值也敢开腿"。
func (c *TConfig) TNearExtremePctOf() float64 {
	return c.tClamp("near_extreme_pct", c.NearExtremePct, tRange{defaultTNearExtremePct, 0.1, 2})
}

// TLimitDistancePctOf 距涨/跌停最小距离（%）。
func (c *TConfig) TLimitDistancePctOf() float64 {
	return c.tClamp("limit_distance_pct", c.LimitDistancePct, tRange{defaultTLimitDistancePct, 0.5, 5})
}

// TOpenCoolingMinOf 开盘冷静期（分钟）：下限 10 保证覆盖样本不足的早盘初段。
func (c *TConfig) TOpenCoolingMinOf() float64 {
	return c.tClamp("open_cooling_min", c.OpenCoolingMin, tRange{defaultTOpenCoolingMin, 10, 60})
}

// TStopGuardPctOf 反 T 否决门的止盈止损距离（%）。
func (c *TConfig) TStopGuardPctOf() float64 {
	return c.tClamp("stop_guard_pct", c.StopGuardPct, tRange{defaultTStopGuardPct, 0.5, 5})
}

// TLossBreakerPctOf 买回熔断阈值（%）：下限 1，杜绝"设成 0 = 永不熔断"这种放宽。
//
// Deprecated: §W-06（2026-10-29）起已并入 TRoundStopPctOf，**判定侧不再读取本键**。
// 字段与访问器保留只为兼容历史配置与前端表单（删了会让老配置反序列化丢字段、
// 前端取值变 undefined、regime_config_api_test 直接红）。
func (c *TConfig) TLossBreakerPctOf() float64 {
	return c.tClamp("loss_breaker_pct", c.LossBreakerPct, tRange{defaultTLossBreakerPct, 1, 10})
}

// TRoundStopPctOf 本笔 T 止损（**价差率 %，不含费用**）。§W-06-R4 新增，全系统唯一的止损口径。
// 用 tClamp：0/未配 ⇒ 默认 2.0；越界/NaN ⇒ 回落并出声（TFallbacks 会带出来）。
func (c *TConfig) TRoundStopPctOf() float64 {
	return c.tClamp("round_stop_pct", c.RoundStopPct, tRange{defaultTRoundStopPct, 0.5, 5})
}

// TVolRatioMaxOf 个股量能门阈值（§W-09）。**0 合法＝不设该条**，所以不能用 tClamp
// （tClamp 会把 0 钳到下限，等于把"关掉这条门"变成"设成 1.0 最严"）。照 TMinAmountWanOf 手写。
func (c *TConfig) TVolRatioMaxOf() float64 {
	v := c.VolRatioMax
	if v == nil {
		return defaultTVolRatioMax
	}
	// 合法域 = 0 或 [1.0, 6.0]。0 与负数是两件事：负数一律回落（那是手滑），0 是显式关闭。
	if *v == 0 {
		return 0
	}
	if math.IsNaN(*v) || *v < 1.0 || *v > 6.0 {
		c.noteFallback("vol_ratio_max", defaultTVolRatioMax)
		return defaultTVolRatioMax
	}
	return *v
}

// TRegimeGateEnabledOf T 行情门是否生效（§W-09）。nil ⇒ 默认 true（"没配"＝按出厂默认生效）。
// 注意：**不能**用 tClamp（那是 float 区间钳制，bool 没有越界概念）。
func (c *TConfig) TRegimeGateEnabledOf() bool {
	if c.RegimeGateEnabled == nil {
		return defaultTRegimeGateEnabled
	}
	return *c.RegimeGateEnabled
}

// TMinAmountWanOf 流动性前置：当日成交额下限（万元）。0 合法＝不设该条。
func (c *TConfig) TMinAmountWanOf() float64 {
	v := c.MinAmountWan
	if v == nil {
		return defaultTMinAmountWan
	}
	if math.IsNaN(*v) || *v < 0 || *v > 1e6 {
		c.noteFallback("min_amount_wan", defaultTMinAmountWan)
		return defaultTMinAmountWan
	}
	return *v
}

// TMinTurnoverPctOf 流动性前置：换手率下限（%）。0 合法＝不设该条。
//
// §T-TURNOVER-TIER：当 MinTurnoverPct 为 nil 且分档表生效时，这个平铺值只是"最严档"
// （市值读不到/分档全部越界时的兜底），实际门槛按票取 TMinTurnoverPctFor。
// English: flat floor; with the ladder active it is the strictest fallback, not the only gate.
func (c *TConfig) TMinTurnoverPctOf() float64 {
	v := c.MinTurnoverPct
	if v == nil {
		return defaultTMinTurnoverPct
	}
	if math.IsNaN(*v) || *v < 0 || *v > 25 {
		c.noteFallback("min_turnover_pct", defaultTMinTurnoverPct)
		return defaultTMinTurnoverPct
	}
	return *v
}

// TMinTurnoverTiersOf 生效的分档表（§T-TURNOVER-TIER）。返回 nil 表示"走平铺值"：
//   - 显式配了 MinTurnoverPct（含显式 0＝关掉这条门）⇒ 分档整块不生效，语义只认那枚平铺值；
//   - 没配 ⇒ 用 MinTurnoverTiers，缺省即 defaultTMinTurnoverTiers。
//
// 分档表的合法性按**整表**判：任一档 MinCapYi<0 / Pct 越界 [0,25] / 未按市值降序 / 缺 0 档兜底，
// 一律整表回落出厂档并记可观测回落——半张表比没有表更危险（会让一部分票拿到错的档）。
// English: resolves the ladder; nil means "flat floor only". An invalid table falls back wholesale.
func (c *TConfig) TMinTurnoverTiersOf() []TTurnoverTier {
	if c.MinTurnoverPct != nil {
		return nil
	}
	if len(c.MinTurnoverTiers) == 0 {
		return defaultTMinTurnoverTiers
	}
	prev := math.Inf(1)
	for _, t := range c.MinTurnoverTiers {
		bad := math.IsNaN(t.MinCapYi) || math.IsNaN(t.Pct) ||
			t.MinCapYi < 0 || t.Pct < 0 || t.Pct > 25 || t.MinCapYi > 1e7
		if bad || t.MinCapYi >= prev {
			c.noteFallback("min_turnover_tiers", defaultTMinTurnoverPct)
			return defaultTMinTurnoverTiers
		}
		prev = t.MinCapYi
	}
	return c.MinTurnoverTiers
}

// TMinTurnoverPctFor 按流通市值（亿元）取该票的换手率下限（%）。
// 市值读不到（≤0/NaN）⇒ 退回平铺值（最严档），fail-closed；分档为空同理。
// English: turnover floor for one name's float cap (CNY 100M); unknown cap => strictest flat floor.
func (c *TConfig) TMinTurnoverPctFor(mcapYi float64) float64 {
	tiers := c.TMinTurnoverTiersOf()
	if len(tiers) == 0 || math.IsNaN(mcapYi) || mcapYi <= 0 {
		return c.TMinTurnoverPctOf()
	}
	for _, t := range tiers {
		if mcapYi >= t.MinCapYi {
			return t.Pct
		}
	}
	return c.TMinTurnoverPctOf()
}

// TMinListedDaysOf 流动性前置：上市天数下限。0 合法＝不设该条。
func (c *TConfig) TMinListedDaysOf() float64 {
	v := c.MinListedDays
	if v == nil {
		return defaultTMinListedDays
	}
	if math.IsNaN(*v) || *v < 0 || *v > 3650 {
		c.noteFallback("min_listed_days", defaultTMinListedDays)
		return defaultTMinListedDays
	}
	return *v
}

// TVWAPCheckTolPctOf 分时均线主源与分钟链复算的允许偏差（%）：下限 0.05，防"0＝永不校验"。
func (c *TConfig) TVWAPCheckTolPctOf() float64 {
	return c.tClamp("vwap_check_tol_pct", c.VWAPCheckTolPct, tRange{defaultTVWAPCheckTolPct, 0.05, 1})
}

// FillEffective 把 T 段的**生效值**就地填好，只用于对外回显（面板/接口），**不得**用在写盘路径上。
//
// 为什么单独一个方法而不是并进 WithDefaults：WithDefaults 的结果会被
// MergeSizingConfigFor 当作"写前基值"再落盘，一旦在这里把默认值物化，就等于把出厂默认
// 变成每个账号的显式配置——以后改默认再也传不下去（`mode`/`max_total_position_pct`
// 那两个被物化坑过的键就是这么丢的，方案 §1.7）。
// 指针键在这里也被填成数值：它们代表"引擎这一轮真正按多少在跑"，回显 null 会让面板显示
// "没配"而引擎其实在按 0.40 收门，属同一类撒谎形态。
// English: fills the T block with its effective values for **display only**; persisting it would
// pin today's defaults as per-account config and break future default changes.
func (c *TConfig) FillEffective() {
	enabled := c.TEnabled()
	c.Enabled = &enabled
	if c.Mode == "" {
		c.Mode = defaultTMode
	}
	c.MaxRoundsPerCodePerDay = c.TMaxRounds()
	c.IntradayCapPct = c.TIntradayCapPct()
	c.MinSpreadPct = c.TMinSpreadPct()
	c.ForceUnwindAt = c.TForceUnwindHM()
	c.VWAPDevPct = c.VWAPDevPctOf()
	c.MinAmplitudePct = c.TMinAmplitudePctOf()
	c.LastOpenAt = c.TLastOpenHM()
	c.MinMarketScale = refOf(c.TMinMarketScaleOf())
	c.SellEnvMinMarketScale = refOf(c.TSellEnvMinMarketScaleOf())
	c.IntradaySellCapTotalPct = c.TIntradaySellCapTotalPctOf()
	c.MarketPlungePct = refOf(c.TMarketPlungePctOf())
	c.NearExtremePct = c.TNearExtremePctOf()
	c.LimitDistancePct = c.TLimitDistancePctOf()
	c.OpenCoolingMin = c.TOpenCoolingMinOf()
	c.StopGuardPct = c.TStopGuardPctOf()
	c.LossBreakerPct = c.TLossBreakerPctOf()
	c.RoundStopPct = c.TRoundStopPctOf()
	c.VolRatioMax = refOf(c.TVolRatioMaxOf())
	c.MinAmountWan = refOf(c.TMinAmountWanOf())
	c.MinTurnoverPct = refOf(c.TMinTurnoverPctOf())
	c.MinListedDays = refOf(c.TMinListedDaysOf())
	c.VWAPCheckTolPct = c.TVWAPCheckTolPctOf()
}

// SizingConfig.WithTEffective 返回**仅供回显**的副本：T 段填成生效值，其余保持 WithDefaults 结果。
// 调用方必须是读侧（GET /api/config/regime、T 状态接口），写侧一律用 WithDefaults。
func (c SizingConfig) WithTEffective() SizingConfig {
	out := c
	out.T.FillEffective()
	return out
}

// refOf 数值取指针（回显填充专用）。
func refOf(v float64) *float64 { return &v }

// sizingBool 返回布尔值的指针，供 §DYN-GLOBAL 出厂默认区分"显式开/关"与"键缺失"。
// English: pointer factory for the tri-state bool switches (explicit on/off vs absent).
func sizingBool(v bool) *bool { return &v }

// sizingFloat 指针化浮点的辅助（与 sizingBool 同族：三态字段的出厂值注入点）。
// English: pointer helper for tri-state floats, same family as sizingBool.
func sizingFloat(v float64) *float64 { return &v }

// DefaultSizingConfig §DYN-SIZE 出厂默认。
//
// §DYN-GLOBAL（2026-10-24 owner 裁决一「dynamic 全局，legacy 开关账户级别」）把三把下发键从
// "安全侧" 抬到 "下发侧"：Enabled=true / BudgetMode=dynamic / Shadow=false。
// 其余因子参数一律保持原值——本次裁决只改**是否生效**，不改**生效时怎么算**。
// Mode 留在 "product"（Q1 推荐项：先把口径切换做干净，幂平均另批再谈，避免一次动两个变量）。
//
// English: §DYN-SIZE factory defaults. §DYN-GLOBAL (owner ruling 1) moves the three delivery keys
// from the safe side to the delivering side (enabled/budget_mode=dynamic/shadow=false) and changes
// nothing else — the ruling changes whether the scale applies, not how it is computed. Mode stays
// "product" so only one variable moves per batch.
func DefaultSizingConfig() SizingConfig {
	defaultP := 0.5
	return SizingConfig{
		Enabled:    sizingBool(true),
		BudgetMode: "dynamic",
		// §DYN-SIZE v4（owner 2026-10-26 裁决，**明确推翻旧裁决 Q1「本批只切是否生效、不切怎么算」**）：
		// 出厂默认切到 power_mean。理由是惩罚不叠加——同一组因子 product 连乘≈0.378、power_mean 市场组≈0.79，
		// 在新模型里就是"目标 38% vs 79%"，后者才符合 owner 对"按因子综合决定"的期望。
		// 代价如实登记：目标上移、T 池相应变小；控制项＝迁移 dry-run 未签字不写盘、回滚只改配置。
		// English: shipped default is power_mean now (owner overturned the earlier "mode in a later batch" ruling);
		// it de-stacks penalties so the target reflects the factor set rather than their product.
		Mode:                 "power_mean",
		Shadow:               sizingBool(false),
		PowerP:               &defaultP,
		GroupFloors:          map[string]float64{"market": 0.45, "stock": 0.35},
		Floor:                0.15,
		Cap:                  1.15,
		KellyLambda:          0.5,
		KellyMinProb:         0.52,
		VolTargetPct:         2.0,
		VolClampLo:           0.5,
		VolClampHi:           1.5,
		EmotionScales:        map[string]float64{"退潮": 0.50, "背离": 0.60, "高潮": 0.80, "发酵": 1.00, "启动": 1.00},
		StateScales:          map[string]float64{"bull": 1.00, "range": 0.70, "bear": 0.40},
		TierScales:           map[string]float64{"Yellow": 0.60, "Red": 0.30},
		BreadthMissingScale:  0.90,
		MacroWindowScales:    map[string]float64{"high": 0.50, "medium": 0.80, "low": 1.00},
		MacroLeadDays:        5,
		MacroLeadCurve:       []float64{0.90, 0.85, 0.80, 0.70, 0.50},
		MacroEventDayScale:   0.30,
		HolidayScales:        map[string]float64{"weekend": 0.85, "small1": 0.70, "small2": 0.85, "long1": 0.40, "long2": 0.60, "long3": 0.75},
		IndexScaleThresholds: map[string]float64{"-1": 1.00, "-2": 0.70, "deep": 0.40},
		LLMBearishScale:      0.5,
		MaxTotalPositionPct:  1.00, // 目标仓位天花板（v4：不再是逐笔乘子）
		PerTradePositionPct:  0.10,
		// §B0（owner 2026-10-27）：单笔上限 30%。下限 10% + 因子 k=MS×SS 线性映射，
		// 目的是让"信号仓的单笔"随行情/个股质量在 10%~30% 之间动，而不是固定 10% 切出一堆碎单。
		PerTradePositionMaxPct: 0.30,
		// §T-COST B3：相关性簇帽 40%（owner 2026-10-27 拍板）+ 合并阈值 0.70。
		// 出厂即开是有意的：这条帽只在"多只票其实是同一注"时才拦单，常态下不参与；
		// 关掉它的热开关是显式写 `cluster_cap_pct=0`（见 ClusterCapPctOf 的注释）。
		ClusterCapPct:           sizingFloat(defaultClusterCapPct),
		ClusterRho:              0.70,
		MaxDrawdownPct:          sizingFloat(0.10),
		StoplossGuardCount:      4,
		StoplossGuardWindowDays: 1,
		SLOffsetPerPct:          3.0,
		SLOffsetCap:             4.0,
		TPOffsetPerPct:          3.0,
		TPOffsetCap:             5.0,
		SLOffsetMinIndexDrop:    1.0,
		BearSLTightenPt:         1.0,
		SellBoostLevel:          "L2",
		FlowFactor:              DefaultFlowFactorConfig(),
		Evo:                     DefaultEvoConfig(),
	}
}

// NormalizeLegacyTotalPosPct §DYN-SIZE P6：把既有死字段 `PositionConfig.MaxTotalPositionPct`
// 归一化为**比例**（0~1]，供 `SizingConfig.MaxTotalPositionPct` 回落使用。
//
// 为什么需要归一化：该字段是历史遗留，校验只查 0~100（validate.go:85），而 `backtest_params.json`
// 里写的是 0.8——两种写法都在"合法"区间内。若把 80 当比例传进 `totalPosCap`，`limit/max(limit,risk)`
// 会恒等于 1.0（限额大到永远不约束），接了个寂寞。约定：>1 视为百分数，÷100。
// 返回 0 表示"未设置"（调用方应回落到 `SizingConfig` 自己的默认 0.80）。
// English: normalizes the legacy dead field to a ratio in (0,1]. The validator accepts 0..100 while
// the shipped config writes 0.8, so both conventions are "legal"; a raw 80 would make the cap a
// permanent no-op. Values >1 are therefore read as percentages. 0 means "unset".
func NormalizeLegacyTotalPosPct(v float64) float64 {
	if v <= 0 {
		return 0
	}
	if v > 1 {
		return v / 100
	}
	return v
}

// EnabledOn 动态仓位合成是否处于"允许生效"态（nil = 出厂默认 = 开）。
// English: whether the sizing synthesis is allowed to take effect (nil = factory default = on).
func (s SizingConfig) EnabledOn() bool { return s.Enabled == nil || *s.Enabled }

// MaxDrawdownPctOf 权益回撤熔断的生效值（三态：nil/缺键→0.10，显式 0→0=关闭，负值原样返回由 drawdownCap 弃权）。
// 该值只影响 AccountScale 账户读数/诊断，不影响 MarketFactor/MarketScale/Scale/T。
func (s SizingConfig) MaxDrawdownPctOf() float64 {
	if s.MaxDrawdownPct == nil {
		return 0.10
	}
	return *s.MaxDrawdownPct
}

// BudgetModeOf 归一化预算口径。§DYN-GLOBAL 后的判据：
//   - 空串/未设置 → "dynamic"（新全局默认：动态仓位是唯一预算决策者）；
//   - "dynamic"（大小写不敏感）→ "dynamic"；
//   - 其余一律 "legacy" —— 含显式 "legacy"（账号级退路，owner 裁决一保留）与脏值。
//     脏值按 legacy 是**保守侧**（旧闸全部继续生效），并由 BudgetModeDrift 单独出声。
//
// English: normalizes the budget pipeline. Empty means the new global default "dynamic";
// "dynamic" is dynamic; everything else is legacy — both the explicit account-level escape hatch
// and any dirty value. Dirty values fall to the conservative side and are reported by BudgetModeDrift.
func (s SizingConfig) BudgetModeOf() string {
	v := strings.ToUpper(strings.TrimSpace(s.BudgetMode))
	switch v {
	case "":
		return "dynamic"
	case "DYNAMIC":
		return "dynamic"
	default:
		return "legacy"
	}
}

// BudgetModeDrift 报告 budget_mode 里"既不是空、也不是 legacy/dynamic 认得写法"的脏值。
// 脏值被 BudgetModeOf 保守地当成 legacy，但那是"配置写错了"而不是"账号选了 legacy"，
// 必须出声——本项目历史上吃过多次"配置错误被伪装成网络抖动/静默失效"的亏。
// 返回空串表示无漂移。
// English: surfaces a budget_mode value that is neither absent nor a recognized spelling. Such a
// value is treated as legacy (conservative) but is a typo, not a choice, and must be logged.
func (s SizingConfig) BudgetModeDrift() string {
	v := strings.TrimSpace(s.BudgetMode)
	if v == "" {
		return ""
	}
	switch strings.ToUpper(v) {
	case "LEGACY", "DYNAMIC":
		return ""
	}
	return v
}

// DynamicBudgetOn 动态预算是否开启。
// English: whether the dynamic budget pipeline is active.
func (s SizingConfig) DynamicBudgetOn() bool { return s.BudgetModeOf() == "dynamic" }

// TPoolIdentityEnabledOf T 池恒等式开关的生效值：缺键/显式 false 都是关。
// 这是钱路径开关，缺省必须保守（关）；owner 要看过盘中读数再显式打开。
func (s SizingConfig) TPoolIdentityEnabledOf() bool {
	return s.TPoolIdentityEnabled != nil && *s.TPoolIdentityEnabled
}

// ModeOf 归一化合成口径：仅 "power_mean" 走新合成，其余按 product。
// English: normalizes the synthesis mode; anything other than "power_mean" is product.
func (s SizingConfig) ModeOf() string {
	if strings.EqualFold(strings.TrimSpace(s.Mode), "power_mean") {
		return "power_mean"
	}
	return "product"
}

// PowerPOf 返回幂平均指数（未设置时用默认 0.5；显式 0 = 几何平均）。
// English: returns the power-mean exponent; nil defaults to 0.5 while an explicit 0 is kept
// (geometric mean).
func (s SizingConfig) PowerPOf() float64 {
	if s.PowerP != nil {
		return *s.PowerP
	}
	return 0.5
}

// clampF 本包内的小夹取（config 包**没有** signalctl 的 clampF，别跨包引用）。
// English: package-local clamp; config has no signalctl clampF and must not import it.
func clampF(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// SectorFactorOn 板块因子是否参与。**出厂开**：nil = 参与（与 EnabledOn 同语义，
// owner 2026-12-09 令开关出厂即开）；显式 false 才是关。§SECTOR-FACTOR。
// English: whether the sector factor participates; nil = on (same as EnabledOn, owner
// 2026-12-09 shipped it enabled); an explicit false turns it off.
func (s SizingConfig) SectorFactorOn() bool {
	return s.SectorFactorEnabled == nil || *s.SectorFactorEnabled
}

// SectorFactorAmpOf 板块因子幅度，硬夹 [0.05,0.50]。
// 夹取而不是报错：读侧永远要给出一个可用的数；写侧（MergeSizingConfigFor）负责 400 拒非法值。
// English: amplitude, hard-clamped to [0.05,0.50]; write side rejects out-of-range values with 400.
func (s SizingConfig) SectorFactorAmpOf() float64 {
	if s.SectorFactorAmp == nil || *s.SectorFactorAmp <= 0 {
		return defaultSectorFactorAmp // 0.30
	}
	return clampF(*s.SectorFactorAmp, 0.05, 0.50)
}

// SectorFactorObserveOn P2 观察开关。缺省关（nil=false）。**仅云端**，不烘载体。
// English: P2 observe-only switch; nil = off, cloud-only (never baked to the carrier).
func (s SizingConfig) SectorFactorObserveOn() bool {
	return s.SectorFactorObserve != nil && *s.SectorFactorObserve
}

// GroupFloor 返回分组 floor（未设置时 market=0.45、stock=0.35，其余=0）。
// English: per-group floor (market 0.45 / stock 0.35 by default; other groups 0).
func (s SizingConfig) GroupFloor(group string) float64 {
	if v, ok := s.GroupFloors[group]; ok && v > 0 {
		if v > 1 {
			return 1 // §5.6：组 floor 是“下限”，>1 等于凭空加杠杆，钳到 1。
		}
		return v
	}
	switch group {
	case "market":
		return 0.45
	case "stock":
		return 0.35
	}
	return 0
}

// ShadowOn 影子模式是否开启。
//
// 注意分层：这里是**未归一结构体**的兜底（nil=影子开，宁可只留痕），不是出厂默认——
// 出厂默认是 Shadow=false（真下发），由 WithDefaults 在键缺失时补上。因此真下发需要
// 走归一化入口（GetSizingConfigFor/DefaultSizingConfig），而不是裸结构体。
// English: shadow flag for a *non-normalized* struct — nil defaults to ON (prefer logging over
// trading). The factory default is the opposite (Shadow=false) and is applied by WithDefaults, so
// real delivery requires going through the normalizing entry points, not a bare struct.
func (s SizingConfig) ShadowOn() bool { return s.Shadow == nil || *s.Shadow }

// HolidayBlockNewOn 长假前最后一日是否禁止新开仓（nil = 默认 false）。
// English: whether new opens are banned on the last trading day before a long holiday (nil = false).
func (s SizingConfig) HolidayBlockNewOn() bool { return s.HolidayBlockNew != nil && *s.HolidayBlockNew }

// RiskBudgetKeepOn 放宽止损是否强制同比例缩仓（nil = 默认 true）。
// English: whether loosening the stop must shrink the position proportionally (nil = true).
func (s SizingConfig) RiskBudgetKeepOn() bool {
	return s.SLOffsetRiskBudgetKeep == nil || *s.SLOffsetRiskBudgetKeep
}

// defaultClusterCapPct §T-COST B3 相关性簇帽的出厂值（40%，owner 2026-10-27 拍板）。
const defaultClusterCapPct = 40.0

// ClusterCapPctOf 相关性簇帽的生效值（百分数）：**缺键 ⇒ 出厂 40**，显式 0 ⇒ 关闭（返回 0）。
// 为什么不用 `<=0 → 40` 这种兜底：显式 0 是回滚位（§9 回滚矩阵），兜成 40 会让"关掉这条帽"
// 在配置层根本表达不出来——那正是本仓在 breadth/scale 那几个键上反复踩过的坑。
// 负数与脏值（>100）按关闭/夹取处理：>100 的帽等于没有，夹到 100 比留着 300 更诚实。
// English: the effective cluster cap in percent — an absent key means the factory 40, an explicit
// 0 means off. Negative or dirty values are treated as off/100 rather than silently reopened.
func (s SizingConfig) ClusterCapPctOf() float64 {
	if s.ClusterCapPct == nil {
		return defaultClusterCapPct
	}
	v := *s.ClusterCapPct
	if v <= 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

// ClusterRhoOf 相关性簇的合并阈值（缺键/脏值 ⇒ 0.70）。
// English: the cluster merge threshold (absent or dirty values fall back to 0.70).
func (s SizingConfig) ClusterRhoOf() float64 {
	v := s.ClusterRho
	if v <= 0 || v > 1 {
		return 0.70
	}
	return v
}

// SellBoostLevelOf 归一化卖出加权档位：返回 "L1"/"L2"/"L3"，空串表示**显式关闭**（"off"/"none"/"0"）。
// 未识别值（含空串，若调用方未走 WithDefaults）→ 回退默认 "L2"。大小写不敏感、容忍空白。
// English: normalizes the sell-boost tier to L1/L2/L3; an explicit off/none/0 disables it; any
// unrecognized value falls back to the default L2.
func (s SizingConfig) SellBoostLevelOf() string {
	switch strings.ToUpper(strings.TrimSpace(s.SellBoostLevel)) {
	case "L1", "L2", "L3":
		return strings.ToUpper(strings.TrimSpace(s.SellBoostLevel))
	case "OFF", "NONE", "NO", "0":
		return ""
	}
	return "L2"
}

// WithDefaults 返回补齐出厂默认后的副本：所有数值字段 <=0 用默认，映射字段与默认**合并**
// （用户只需覆盖关心的键），Enabled/Shadow 两把下发键在**键缺失**时补出厂值（§DYN-GLOBAL），
// 其余指针开关（HolidayBlockNew/RiskBudgetKeepOn/PowerP）仍由各自访问器解析。
// 引擎装配 Regime 时调用一次，signalctl 侧因此可直接读平字段、无需逐字段兜默认。
// English: returns a copy with every zero numeric field defaulted and every map merged over the
// defaults; the Enabled/Shadow delivery switches take the factory value only when the key is absent
// (§DYN-GLOBAL), other pointer switches keep their own *On accessors. Called once by the engine.
func (s SizingConfig) WithDefaults() SizingConfig {
	d := DefaultSizingConfig()
	out := s
	if strings.TrimSpace(out.BudgetMode) == "" {
		out.BudgetMode = d.BudgetMode
	}
	// §DYN-GLOBAL：两把指针开关的"键缺失"态必须补成出厂值。不补的话存量/新建载荷里
	// Shadow==nil 会永远读成影子开，出厂默认 Shadow=false 就成了写在纸上却走不到的分支。
	// 显式写过的值（含显式 false/true）一律原样保留——那是账号自己的选择。
	// English: absent pointer switches inherit the factory defaults; explicit values are kept.
	if out.Enabled == nil {
		out.Enabled = d.Enabled
	}
	if out.Shadow == nil {
		out.Shadow = d.Shadow
	}
	if strings.TrimSpace(out.Mode) == "" {
		out.Mode = d.Mode
	}
	if out.PowerP == nil {
		out.PowerP = d.PowerP
	}
	// §SECTOR-FACTOR：**只补幅度、绝不补开关**。开关出厂已经是开（nil 即开，见
	// SectorFactorOn），补它只是把每个账号的配置里都物化出一枚 true——稀疏语义下
	// "继承出厂"与"显式开"从此分不开，账号显式写下的 false 也会被盖掉。
	// English: only backfill the amplitude, never the switch. The switch already reads as on
	// when nil (see SectorFactorOn); materializing it would erase the difference between
	// "inherit the factory default" and "explicitly on" and clobber an explicit false.
	if out.SectorFactorAmp == nil || *out.SectorFactorAmp <= 0 {
		out.SectorFactorAmp = sizingFloat(defaultSectorFactorAmp)
	}
	out.GroupFloors = mergeScales(d.GroupFloors, out.GroupFloors)
	if out.Floor <= 0 {
		out.Floor = d.Floor
	}
	if out.Cap <= 0 {
		out.Cap = d.Cap
	}
	if out.KellyLambda <= 0 {
		out.KellyLambda = d.KellyLambda
	}
	if out.KellyMinProb <= 0 {
		out.KellyMinProb = d.KellyMinProb
	}
	if out.VolTargetPct <= 0 {
		out.VolTargetPct = d.VolTargetPct
	}
	if out.VolClampLo <= 0 {
		out.VolClampLo = d.VolClampLo
	}
	if out.VolClampHi <= 0 {
		out.VolClampHi = d.VolClampHi
	}
	if out.BreadthMissingScale <= 0 {
		out.BreadthMissingScale = d.BreadthMissingScale
	}
	out.EmotionScales = mergeScales(d.EmotionScales, out.EmotionScales)
	out.StateScales = mergeScales(d.StateScales, out.StateScales)
	out.TierScales = mergeScales(d.TierScales, out.TierScales)
	out.MacroWindowScales = mergeScales(d.MacroWindowScales, out.MacroWindowScales)
	out.HolidayScales = mergeScales(d.HolidayScales, out.HolidayScales)
	out.IndexScaleThresholds = mergeScales(d.IndexScaleThresholds, out.IndexScaleThresholds)
	if out.MacroLeadDays <= 0 {
		out.MacroLeadDays = d.MacroLeadDays
	}
	if len(out.MacroLeadCurve) == 0 {
		out.MacroLeadCurve = d.MacroLeadCurve
	}
	if out.MacroEventDayScale <= 0 {
		out.MacroEventDayScale = d.MacroEventDayScale
	}
	if out.LLMBearishScale <= 0 {
		out.LLMBearishScale = d.LLMBearishScale
	}
	if out.MaxTotalPositionPct <= 0 {
		out.MaxTotalPositionPct = d.MaxTotalPositionPct
	}
	// §DYN-SIZE v4：单笔基准仓位。≤0 补默认；>1 是配置手滑（把 10% 写成 10 之类），
	// 按 1.0 钳死——它乘在总资产上，越界等于允许单笔超过全账户，必须在配置层就拦掉。
	if out.PerTradePositionPct <= 0 {
		out.PerTradePositionPct = d.PerTradePositionPct
	}
	if out.PerTradePositionPct > 1 {
		out.PerTradePositionPct = 1
	}
	// §B0：单笔上限。≤0 补默认；>0.5 钳到 0.5；小于下限时**抬到下限**
	// （区间反了会让 eff 变成负数或恒等于上限，那是比不配更糟的形态）。
	if out.PerTradePositionMaxPct <= 0 {
		out.PerTradePositionMaxPct = d.PerTradePositionMaxPct
	}
	if out.PerTradePositionMaxPct > 0.5 {
		out.PerTradePositionMaxPct = 0.5
	}
	if out.PerTradePositionPct > out.PerTradePositionMaxPct {
		out.PerTradePositionPct = out.PerTradePositionMaxPct
	}
	// 三态：仅缺键(nil)补出厂默认；显式 0/负值原样保留（0=关闭，负值由 drawdownCap 判 <=0 弃权）。
	if out.MaxDrawdownPct == nil {
		out.MaxDrawdownPct = d.MaxDrawdownPct
	}
	if out.StoplossGuardCount <= 0 {
		out.StoplossGuardCount = d.StoplossGuardCount
	}
	if out.StoplossGuardWindowDays <= 0 {
		out.StoplossGuardWindowDays = d.StoplossGuardWindowDays
	}
	if out.SLOffsetPerPct <= 0 {
		out.SLOffsetPerPct = d.SLOffsetPerPct
	}
	if out.SLOffsetCap <= 0 {
		out.SLOffsetCap = d.SLOffsetCap
	}
	if out.TPOffsetPerPct <= 0 {
		out.TPOffsetPerPct = d.TPOffsetPerPct
	}
	if out.TPOffsetCap <= 0 {
		out.TPOffsetCap = d.TPOffsetCap
	}
	if out.SLOffsetMinIndexDrop <= 0 {
		out.SLOffsetMinIndexDrop = d.SLOffsetMinIndexDrop
	}
	if out.BearSLTightenPt <= 0 {
		out.BearSLTightenPt = d.BearSLTightenPt
	}
	if strings.TrimSpace(out.SellBoostLevel) == "" {
		out.SellBoostLevel = d.SellBoostLevel
	}
	// §FLOW 因子层与自进化层：各自 WithDefaults 补缺（Scale 表按 default→user 合并，
	// 指针三态保留"键缺失补出厂、显式 false=账号级关"）。FlowFactor 缺省**开**（默认档位
	// 全为中性 1.0 集合，等效关闭但不弃权）；Evo 缺省**关**（nil=关，须显式打开）。
	// English: the flow-factor and sizing-evolution sub-configs self-heal via their own
	// WithDefaults; FlowFactor defaults on (neutral scales), Evo defaults off (nil = off).
	out.FlowFactor = out.FlowFactor.WithDefaults()
	out.Evo = out.Evo.WithDefaults()
	return out
}

// mergeScales 把 override 覆盖到 base 之上（base 先拷贝，override 的键优先）；返回新映射，不改入参。
// English: overlays override onto a copy of base (override wins); returns a fresh map.
func mergeScales(base, override map[string]float64) map[string]float64 {
	out := make(map[string]float64, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range override {
		out[k] = v
	}
	return out
}
