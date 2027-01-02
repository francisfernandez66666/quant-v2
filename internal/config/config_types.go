// Package config 提供配置管理：加载/保存 JSON 配置文件，支持策略、风控、板块、LLM 等配置。
// 本文件定义了量化交易系统所需的全部配置结构体，包括：
//   - 情绪周期阶段阈值（冰点/启动/发酵/高潮/背离/退潮）
//   - 四大战法（龙头/双响炮/N形/龙回头）的独立参数
//   - D1 事件评分规则集
//   - 风控/止损/仓位管理参数
//   - 模拟盘/实盘 QMT 交易配置
//   - 运行时内存治理/数据源/调度器/通知推送等
//
// 顶层 Rules 结构体聚合所有配置，Manager 负责加载/保存/按账号隔离。
//
// 本包职责概览：
//   - 配置加载：Load 从 JSON 文件读取 rules/d1 两段（文件缺失/损坏时保留内存现状）。
//   - 配置保存：Save 以原子写（fsync+唯一临时名）落盘，quant 与 researchd 双进程共享同一文件。
//   - 配置热更新：Watch 轮询文件内容变化（sha256 比对，默认 30s）自动重载，免重启生效。
//   - 多账号隔离：Manager 借助 KVStore（auth.Manager 实现）为每个账号保存独立的 Rules 快照，
//     读走 userRules（账号覆盖→系统级""键兼容回退→全局副本），写走各 SetXxxConfigFor 落库。
//   - 运营数据归属：SetOperatorID 注入管理员 ID，运营配置（策略/LLM/D1/模拟盘等）系统级
//     共享归属管理员；逐账号独享配置（QMT 实盘）走 GetQMTConfigFor/SetQMTConfigFor 按 ID 隔离。
//   - 模拟盘配置更新：SetPaperStrategyFor 只改战法白名单+个股黑名单（§SIGNAL_CONTROLLER），
//     SetPaperConfigFor（§F-4 20260917 缺陷修复批）按回调局部更新其余 paper 字段
//     （总开关/自动卖出/资金规模/做空侧等），两者语义分离、互不踩踏。
//   - 出厂默认：DefaultRules/DefaultSchedulerConfig/DefaultQMTConfig/DefaultDisciplineConfig
//     提供零配置可运行的合理默认值；LoadSchedulerConfig 供独立研究服务按键增量解析。
package config

import (
	"strings"
)

// LaodengConfig Laodeng 评分系统配置。
// （LaodengConfig is the configuration for the Laodeng scoring system.）
type LaodengConfig struct {
	// 是否启用 Laodeng 评分修正
	Enabled bool `json:"enabled"`
	// 最低流通市值（亿）
	MarketCapMin float64 `json:"market_cap_min"`
	// 最大市盈率阈值
	PeMax float64 `json:"pe_max"`
	// 最低换手率
	TurnoverMin float64 `json:"turnover_min"`
	// 技术面扣分系数
	TechPenalty float64 `json:"tech_penalty"`
	// 评分权重
	WeightScore float64 `json:"weight_score"`
}

// Rules 顶层规则配置，包含情绪周期、策略、板块、风控等完整配置。
// （Rules is the top-level rules config aggregating emotion cycle, strategy, sector, risk control, etc.）
type Rules struct {
	// 情绪周期阶段阈值
	Emotion EmotionConfig `json:"emotion_cycle"`
	// 各策略参数
	Strategy StrategyConfig `json:"strategy"`
	// Laodeng 评分
	Laodeng LaodengConfig `json:"laodeng"`
	// 主线板块配置
	MainSector MainSectorConfig `json:"main_sector"`
	// LLM 客户端配置
	LLM LLMConfig `json:"llm"`
	// 主题/黑名单配置
	Theme ThemeConfig `json:"theme"`
	// 风控参数
	RiskCtrl RiskCtrlConfig `json:"risk_ctrl"`
	// 仓位管理参数
	Position PositionConfig `json:"position"`
	// 通知推送参数
	Notify NotifyConfig `json:"notify"`
	// 研究调度器配置（quant-research 服务读取）
	Scheduler SchedulerConfig `json:"scheduler"`
	// 模拟盘/纸面交易配置
	Paper PaperConfig `json:"paper"`
	// 东莞证券 MiniQMT 实盘交易配置
	QMT QMTConfig `json:"qmt"`
	// AppRelease §APPVER 2026-09-22 C批：APK 服务端驱动强制更新发布单（公开端点
	// GET /api/app/version 的唯一数据源）。零值=未发布（min=0 时客户端不拦，行为与无此
	// 配置完全一致）；强制更新自 versionCode≥2 的 APK 起生效（v1 包不发版本头、无法自报
	// 版本，只能由 owner 重装过渡）。供 APK 原生壳在**登录前**拉取做更新检查，故该端点
	// 必须免鉴权（见 server.registerRoutes 注释）。
	// English: §APPVER APK release manifest backing the public GET /api/app/version endpoint.
	// Zero value = nothing published (min=0 → client never blocks); enforcement only applies from
	// versionCode 2 upward; the endpoint stays auth-free because the native shell checks before login.
	AppRelease AppReleaseConfig `json:"app_release,omitempty"`
	// 运行时内存治理配置
	Runtime RuntimeConfig `json:"runtime"`
	// 数据源配置（§HITHINK_DATA_SOURCE_PLAN）
	Data DataConfig `json:"data"`
	// 宏观日历补充事件（§R3-8 P1-J 接线：此前类型定义存在但从未挂到 Rules）
	Calendar CalendarConfig `json:"calendar"`
	// 信号与战法增强开关组（§SIGNAL_EDGE_ENHANCEMENT_PLAN）：全部默认关闭，
	// 关闭时对应逻辑零行为变化（零值 = 全禁用，向后兼容存量配置）。
	// English: signal & tactic enhancement toggles (see SIGNAL_EDGE_ENHANCEMENT_PLAN).
	// All default off; zero value = all disabled, backward compatible with existing configs.
	Enhance EnhanceConfig `json:"enhance"`
	// 信号控制器灰度配置（§SIGNAL_CONTROLLER_PLAN_20260917）：准入/持续性监测统一组件的
	// 新行为观察期开关。战法白名单不受影响（始终硬拦），仅黑名单补齐类新行为可灰度。
	// English: signal-controller rollout knobs — shadow-observation for newly enforced gates
	// (blacklists on the signal side); strategy whitelist is always hard, unaffected.
	SignalCtl SignalCtlConfig `json:"signal_ctl"`
	// §ADJ-BASIS-2 研究产物（已应用因子战法）配置：复权口径基线失效时的处置策略。
	// English: research-product knobs — what to do with applied factor strategies whose fitted
	// parameters were derived on a now-invalid price-adjustment basis.
	Research ResearchConfig `json:"research"`
	// §DYN-SIZE 动态仓位合成配置（docs/DYN_SIZE_FINAL_PLAN_20261016.md）：把"每笔买多少"从
	// 固定金额改成由「个股信号 × 宏观事件 × 大盘情绪 × 节假日 × 个股波动率」合成的动态权重决定。
	// 全部默认安全：Enabled=false 时 signalctl 零行为变更（只走 shadow 读数）。
	// English: §DYN-SIZE dynamic position-sizing config. Safe by default — Enabled=false keeps every
	// admission verdict unchanged (shadow readouts only).
	Sizing SizingConfig `json:"sizing"`
	// Concept §C1-V2 概念库每日同步与敞口开关（独立于 SizingConfig，避免 0 被 WithDefaults 补默认）。
	// English: §C1-V2 concept-library sync/exposure switches, independent of SizingConfig.
	Concept ConceptConfig `json:"concept"`
	// 黄金ETF品种识别扩展码（新增不改代码）与信号阈值配置（§3.1 / §A5）。
	// English: gold ETF code extension and signal thresholds; additive only.
	GoldETF    GoldETFConfig    `json:"gold_etf"`
	GoldSignal GoldSignalConfig `json:"gold_signal"`
	// §FUYAO-LLM-WIRING 阶段 2：fuyao LLM 负向分融合进 D1 的云端配置（默认全关/0，逐字节保持旧路径）。
	// 匿名嵌入使四个键平铺在 config.json 的 rules 下：fuyao_d1_enabled 等，不进载体静态键。
	FuyaoD1Config
}

// FuyaoD1Config §FUYAO-LLM-WIRING 阶段 2 云端 D1 融合配置（默认关/0）。
// 口径：只对 src=llm 的 negative abs_score 按 -ceil(scale*abs_score) 取 min 叠加到既有 D1，
// MaxAgeDays 做紧凑日级 PIT 年龄约束（0=仅当日）。
type FuyaoD1Config struct {
	Enabled     bool    `json:"fuyao_d1_enabled"`
	MinAbsScore float64 `json:"fuyao_d1_min_abs_score"`
	Scale       float64 `json:"fuyao_d1_scale"`
	MaxAgeDays  int     `json:"fuyao_d1_max_age_days"`
}

// GoldETFConfig 黄金ETF配置扩展：只增不减，内置 20 只不受配置影响。
// English: additive-only gold ETF code extension; built-in 20 codes are immutable.
type GoldETFConfig struct {
	// ExtraCodes 追加的黄金ETF裸码 -> 市场（SH/SZ）；非法项由 assetclass 忽略。
	ExtraCodes map[string]string `json:"extra_codes"`
}

// GoldSignalConfig 黄金信号阈值（§A5 盈利卖出默认 +8%）。
// English: gold signal thresholds; profit-taking defaults to +8%.
type GoldSignalConfig struct {
	// TakeProfitPct 盈利卖出阈值（百分比），默认 8.0。
	TakeProfitPct float64 `json:"take_profit_pct"`
}

// ConceptConfig §C1-V2 概念库同步与自动接线。
// 默认关闭；覆盖率达阈值且数据未过期后，由后台任务或 admin 显式开启。
// English: §C1-V2 concept sync; off by default, enabled only after coverage/staleness checks.
type ConceptConfig struct {
	Enabled           bool    `json:"enabled"`
	Shadow            bool    `json:"shadow"`
	MinCoveragePct    float64 `json:"min_coverage_pct"`
	MaxStalenessHours int     `json:"max_staleness_hours"`
}

// MinCoverage §C1-V2 覆盖率阈值（<=0 回退 95%）。
// English: coverage threshold (<=0 → 95%).
func (c ConceptConfig) MinCoverage() float64 {
	if c.MinCoveragePct <= 0 {
		return 95
	}
	return c.MinCoveragePct
}

// MaxStaleness §C1-V2 数据最大陈旧小时数（<=0 回退 48h）。
// English: max data staleness (<=0 → 48h).
func (c ConceptConfig) MaxStaleness() int {
	if c.MaxStalenessHours <= 0 {
		return 48
	}
	return c.MaxStalenessHours
}

// ResearchConfig §ADJ-BASIS-2（2026-09-23）研究战法库相关配置。目前只有一项：
// 复权口径基线失效后的处置动作。
// English: research-library config; today only the stale-adjustment-basis action.
type ResearchConfig struct {
	// StaleAdjBasisActionConfig 已应用因子战法的复权口径基线失效时怎么办（JSON 键 stale_adj_basis_action）：
	//   - "shadow"（缺省：nil / 空串 / 未知值都落这里）= 只标记 + 告警，照旧参与实盘；
	//   - "disable" =  fail-close，把基线失效的战法从 enabled 集合里剔除（不再产生新买入信号）。
	// 为什么默认是 shadow（**这里刻意不做资本行为变更**）：§ADJ 修复后重算实测，fac_1 的四个
	// 分量里三个的分层能力从 3~4pp 塌到 ≈0 甚至反号（STOA −2.609%→+0.372%），也就是说它的
	// weights/buy_threshold 已经没有成立的历史依据——但"停掉一条正在跑的战法"是直接改资金行为，
	// 必须由 owner 看过重跑结果后拍板，不能由一次口径修复顺带替 owner 决定。故本仓只把失效
	// 状态显性化（战法库红标 + p1 告警），处置权留在 owner 手里。
	// English: "shadow" (default for nil/empty/unknown) keeps trading and only marks+alerts; "disable"
	// fail-closes stale entries out of the enabled set. Default stays shadow on purpose: dropping a
	// live strategy changes capital behaviour and is the owner's call, not a side effect of a data fix.
	// 用 *string 而非 string：让"配置里没有这一项"与"显式写了 shadow"可区分（本仓 *bool/*string
	// 可选位的既有约定，见 SignalCtlConfig.ShadowBlacklist）。
	// 字段名带 Config 后缀：归一化取值走方法 StaleAdjBasisOrDefault()（Go 不允许字段与方法重名，
	// 2026-09-23 修编译冲突时定的）；JSON 键仍是 stale_adj_basis_action，配置零变化。
	// English: the raw pointer field is *Config-suffixed because the normalized accessor keeps the plain
	// concept name; the JSON key (and thus every existing config file) is unchanged.
	StaleAdjBasisActionConfig *string `json:"stale_adj_basis_action,omitempty"`
	// AutoAdjudicateEnabled §5.17 自动审批总开关（JSON 键 auto_adjudicate_enabled，缺省开、显式 false 关）：
	// 仅 cmd/research auto-adjudicate 读取；HTTP 人工审批永远可用，不受本开关控制。
	// 2026-12-30 owner 裁决改为默认开启：用 *bool + AutoAdjudicateOn() 实现缺键=开、显式 false=关
	// （回滚只需在 config.json 显式写 false，不必回退发版）。
	// English: auto-approval master switch (default ON via nil pointer; explicit false disables);
	// only the CLI reads it, manual HTTP approval is unaffected.
	AutoAdjudicateEnabled *bool `json:"auto_adjudicate_enabled,omitempty"`
	// AutoSwitchEnabled §446 自动审批通过后自动刷两账号战法开关的二级开关（JSON 键 auto_switch_enabled，
	// 缺省开、显式 false 关）：控制 CLI 入队、server 队列消费与人工审批后的自动追加开关；
	// 显式 false 时保持纯人工路径。English: secondary switch for approved-rule auto switch sync (default ON;
	// explicit false disables).
	AutoSwitchEnabled *bool `json:"auto_switch_enabled,omitempty"`
}

// StaleAdjBasisOrDefault 归一化 rules.research.stale_adj_basis_action 的取值。
// 任何无法识别的值（含未配置）都回退 "shadow"——未知值绝不能变成停战法。
// 字面量与 internal/research 的 StaleAdjBasisDisable/StaleAdjBasisShadow 保持一致。
// English: normalizes the config value; unknown/absent always falls back to "shadow" (an unknown
// string must never be interpreted as "stop trading").
func (r ResearchConfig) StaleAdjBasisOrDefault() string {
	if r.StaleAdjBasisActionConfig == nil {
		return "shadow"
	}
	switch strings.TrimSpace(*r.StaleAdjBasisActionConfig) {
	case "disable":
		return "disable"
	case "shadow":
		return "shadow"
	default:
		return "shadow"
	}
}

// AutoAdjudicateOn §5.17 自动审批开关生效值（缺键/零值=开，显式 false=关）。
// 与行情默认开开关共用 feedOn 语义，避免各处重复解释 nil/false。
// English: effective auto-approval switch; absent/nil means ON, explicit false disables.
func (r ResearchConfig) AutoAdjudicateOn() bool { return feedOn(r.AutoAdjudicateEnabled) }

// AutoSwitchOn §446 自动开关同步生效值（缺键/零值=开，显式 false=关）。
// English: effective auto-switch sync switch; absent/nil means ON, explicit false disables.
func (r ResearchConfig) AutoSwitchOn() bool { return feedOn(r.AutoSwitchEnabled) }

// AppReleaseConfig §APPVER 2026-09-22 C批：APK 版本发布单，经公开端点
// GET /api/app/version 暴露给原生壳做登录前强制更新检查。
// （§APPVER APK release manifest, served by the public pre-auth version endpoint.）
type AppReleaseConfig struct {
	// MinVersionCode 最低可接受 versionCode：客户端 BuildConfig.VERSION_CODE 低于此值即弹
	// 不可取消的强制更新框。0=未发布/不拦（默认，旧配置零行为变化）。
	// 强制更新自 versionCode≥2 的 APK 起生效（v1 无版本头，服务端无法远程识别）。
	// Minimum acceptable versionCode; 0 = nothing enforced (unpublished default).
	MinVersionCode int `json:"min_version_code"`
	// LatestVersionCode 当前最新发布 versionCode（客户端展示"最新版"用，不参与拦截判定）。
	// Latest published versionCode (informational; never blocks by itself).
	LatestVersionCode int `json:"latest_version_code"`
	// ApkURL 新版 APK 下载地址（如 https://…/dl/quant-latest.apk）；空则客户端不显示下载按钮。
	// Download URL of the latest APK; empty hides the download action in the update dialog.
	ApkURL string `json:"apk_url"`
	// Note 更新说明（弹窗文案，如"安全更新：登录凭据迁入系统级加密存储，请升级"）。
	// Release note shown verbatim in the forced-update dialog.
	Note string `json:"note"`
}

// SignalCtlConfig 信号控制器灰度配置（§SIGNAL_CONTROLLER_PLAN_20260917 §八）。
// （Rollout knobs for the unified signal controller.）
type SignalCtlConfig struct {
	// ShadowBlacklist 黑名单影子模式（nil/true=默认影子）：个股/板块黑名单在信号控制器的命中
	// 仅留痕观察不拦截——黑名单此前只在实盘下单侧消费，补齐到两通道属新行为，按方案要求
	// 影子期验证后再切正式。战法白名单/确认窗不受本标志影响。
	// 置 false 后控制器与风控闸的黑名单命中立即生效（重启/热更下一轮即达）。
	// English: nil/true = blacklist hits on the signal side are recorded but not enforced (new
	// behavior under observation per the plan); strategy whitelist & confirm windows are unaffected.
	ShadowBlacklist *bool `json:"shadow_blacklist,omitempty"`
}

// BlacklistShadow 黑名单影子标志（nil 默认开=只留痕不拦）。
// （Reports whether blacklist enforcement is still in shadow mode; nil defaults to shadow-on.）
func (s SignalCtlConfig) BlacklistShadow() bool {
	return s.ShadowBlacklist == nil || *s.ShadowBlacklist
}

// RuntimeConfig 运行时内存治理配置：盘后释放常驻服务内存，避免与夜间研究作业叠加触发 OOM。
// 服务器物理内存仅 1.6GiB：quant 常驻服务盘后仅需展示数据快照（无需跑全量性能），
// 主动把 Go 堆/缓存归还 OS，把物理内存让给盘后 research 作业。
// English: runtime memory-governance config — releases the resident engine's memory after hours so it
// doesn't stack with the nightly research job on the 1.6GiB box. After hours the engine only serves
// data snapshots (no heavy work), so the Go heap/cache is returned to the OS for research to use.
type RuntimeConfig struct {
	// TrimAfterHours 盘后内存释放总开关（默认 true）：非活跃时段（盘后/休市）定时
	// runtime.GC()+debug.FreeOSMemory() 把堆归还 OS；盘中不触发，不影响性能。
	// English: after-hours memory-trim master switch (default true): outside active sessions the engine
	// periodically runs runtime.GC()+debug.FreeOSMemory() to return the heap to the OS; never during
	// trading hours, so live performance is unaffected.
	// 盘后内存释放总开关
	TrimAfterHours bool `json:"trim_after_hours"`
	// TrimIntervalMin 盘后释放节流间隔（分钟，默认 15）。
	// English: after-hours trim throttle interval in minutes (default 15).
	// 盘后释放节流间隔（分钟）
	TrimIntervalMin int `json:"trim_interval_min"`
	// FeedIntervalSec 行情快照刷新间隔（秒，默认 0 → 回退 5s）。
	// 降低可缩短"行情变化→信号检测"的感知延迟（信号→交易链路优化 A+B 之 B 快速执行器）。
	// 注意：过低会加大上游行情源请求频率与 CPU 占用，生产需结合服务器资源验证后再启用。
	// English: quote-snapshot refresh interval in seconds (0 → fallback 5s). Lowering it shortens the
	// market-change → signal-detection latency (signal→trade optimization A+B / B: fast executor).
	// Too-low values raise upstream request rate & CPU; validate against server resources in prod.
	FeedIntervalSec int `json:"feed_interval_sec"`
	// QMTFeedEnabled §ENH-5 批E：QMT Level-1 全推行情 feed 总开关。
	// §SUBSCRIPTION-A（2026-11-01 owner 改判）出厂默认 **开**：券商是自有账户通道，
	// 价格直接来自交易所推送，比第三方网页源少一层；配套的量纲自动对齐、覆盖率闸、
	// J1/J2/J3 自身读数判据与 auth_failed 状态位是这次"默认开"的前置条件，缺一条都不许开。
	// 注意存量 config.json 里显式写了 false 的账号仍是关（稀疏语义），改现网值要走设置页/配置文件。
	// 开启（缺省即开启，指针位）且 qmt.gateway_url 非空时，引擎按 qmt_feed_interval_sec 轮询网关 /quotes，
	// 命中代码覆盖行情快照（Source=QMT-L1）；feed 故障静默回退既有 5s 新浪链，不参与交易熔断。
	// 仅生产决策机（Windows + qmt_gateway + xtquant）有实际数据可喂；mac 开发态连上网关也只是
	// 覆盖率 0、由降级判据自动退回现行链，不需要额外按键。
	// English: §ENH-5 master switch for the QMT Level-1 quote feed. Factory-on per the owner ruling of
	// 2026-11-01 (pointer bool: absent key = on, explicit false = off); an existing config.json that
	// literally says false stays off. Prod decision machine only in practice; elsewhere it just reports
	// zero coverage and the degradation rules hand pricing back to the existing chain.
	QMTFeedEnabled *bool `json:"qmt_feed_enabled,omitempty"`
	// ManualHighWaterEnabled §MANUAL-ANCHOR-HIGH（2026-12-04 owner 裁决「应该开」）：手动账的
	// 最高价要不要由云端每轮按行情自己抬高。指针位＝缺键开、显式 false 才关（与行情四键同族）。
	// 关掉只停写，不回滚已经抬上去的值（那是当日真实读数，擦掉等于伪造历史）。
	// English: pointer bool (absent = on) for the manual book's cloud-computed high-water mark.
	ManualHighWaterEnabled *bool `json:"manual_high_water_enabled,omitempty"`
	// QMTFeedIntervalSec L1 feed 轮询间隔（秒，默认 0 → 取 3s；建议 1~3）。
	// English: L1 feed polling interval in seconds (0 → 3s default; 1-3 recommended).
	QMTFeedIntervalSec int `json:"qmt_feed_interval_sec"`
	// QMTFeedPrimary §SUBSCRIPTION-A（2026-11-01 裁决 1/5；同日改判「出厂默认开」）：券商 L1 是否
	// **改写**行情快照里的价格。
	// 指针位＝缺键开、显式 false 关。关时是观察模式：feed 照轮询、照报覆盖率/新鲜度/降级状态，但一个价格都不改，
	// 快照仍完全由现行链（hithink→新浪→腾讯→东财）决定。
	// 为什么要这一档而不是"enabled 一档定生死"：`enabled=true` 就直接接管价格，等于把
	// "先连上看看数对不对"和"让它当家"绑成同一个动作，出问题时分不清是通道坏还是判据错。
	// 出厂档（2026-11-01 owner 改判「默认把这破券商的信息源开关打开」）＝开；这一档保留的是
	// **回滚通道**：现场发现券商价不对，设置页关掉即可退回观察模式，不用回退二进制。
	// 关掉后的观察读数（覆盖率/新鲜度/降级状态）与开时完全一样，见 docs/IMPL_QMT_DATA_SUBSCRIPTION_20261101.md §5。
	// English: whether broker Level-1 ticks may override snapshot prices. Factory-on per the owner
	// ruling of 2026-11-01; the off mode remains the one-click rollback (observe mode: poll and report
	// coverage/freshness/degradation without touching a single price).
	QMTFeedPrimary *bool `json:"qmt_feed_primary,omitempty"`
	// QMTFeedCoverageMinPct §SUBSCRIPTION-A：券商 feed 覆盖率（有效 tick 只数 ÷ 当日可交易标的数）
	// 达到该百分比才允许刷新**全局**行情新鲜度基线（lastOK）。
	// 缺陷本体：整条链只有一个"最近成功时刻"，而旧实现只要命中 **1 只**就整份注入并把它归零
	// （internal/data/fetcher.go IngestSnapshot），可它喂的是发单前的行情新鲜度硬闸
	// （StalenessMs → executor.StaleQuoteGuard）——**一只票的新鲜替全池 200 只作了保**，
	// 闸以为行情刚更新过，实际别的票是几分钟前的。这与 §M2 修过的"全挂仍换快照+归零新鲜度"
	// 是同族第二个入口。
	// 0＝取出厂默认 80（owner 裁决 4）；负数＝显式关闭阈值判断（回到旧行为，只用于排障对比）。
	// English: minimum broker-feed coverage (hits ÷ tradable universe) required to refresh the GLOBAL
	// quote-freshness baseline. 0 = factory default 80 (owner ruling); negative = explicitly disable
	// the gate (legacy behavior, for A/B troubleshooting only).
	QMTFeedCoverageMinPct int `json:"qmt_feed_coverage_min_pct"`
	// QMTFeedVolumeToShares §SUBSCRIPTION-A 量纲系数：券商 tick 的 volume 字段 → 股 的换算倍数。
	// 这条是钱的问题不是洁癖：VWAP＝成交额÷成交量（data.VWAPOf），而 VWAP 喂给委托装配、
	// 做 T 成本分解与滑点符号、纸面买卖点，以及"VWAP 不合理就不买"那条 fail-closed 闸。
	// 真值算一遍量级：现价 7.30 元、成交 73 万股、额 532.9 万元 ⇒ 正确 VWAP 7.30；
	// 若券商 volume 是手（7300）而系数留 1 ⇒ VWAP＝5329000÷7300＝**730 元**，差 100 倍。
	// 取值必须由盘中探针判读（scripts/probe_xtquant.py 的 amount/(price*volume) 比值）固化，
	// 不许拍脑袋：0＝取默认 1（＝按"单位是股"处理，与现行链一致），100＝单位是手。
	// English: broker tick volume → shares factor. It feeds VWAP (amount/volume) and therefore the
	// order-assembly audit trail, T-cost slippage and paper buy/sell points; the value must come from
	// the intraday probe reading, never from a guess. 0 = default 1 (shares), 100 = lots.
	QMTFeedVolumeToShares float64 `json:"qmt_feed_volume_to_shares"`
	// QuotePerCodeSource §SUBSCRIPTION-A（裁决 1/5）：是否给每只票标"这个价来自哪个源、几秒前"。
	// 混源是"券商为主 + 现行链为后备"的必然结果（客户端 15:05 关、盘前未起、随时可能断），
	// 而整份快照只有一个 Source ⇒ 它会说整份都是 QMT-L1，其实有几十只来自新浪。
	// 指针位：缺键=开。显式关掉时两个字段为空（omitempty）⇒ 快照落盘、SSE、行情接口回到今天的字节形状。
	// English: stamp per-symbol source/as-of provenance; factory-on (absent key = on). Explicitly
	// disabled leaves both fields empty (omitempty) so payloads stay byte-identical to the old shape.
	QuotePerCodeSource *bool `json:"quote_per_code_source,omitempty"`
	// QuoteHubConsult §SUBSCRIPTION-A（owner 裁决 13；同日改判出厂默认开）：咨询与自选补价走"快照优先"。
	// 不做这件事，同一个票在自选卡、量化页、咨询面板上会来自不同源不同时刻——那正是
	// "现价一片「—」"与"两个页面价格不一致"两连带的根因（装配点分散 + 无单一出口）。
	// 指针位：缺键=开；显式 false＝每问一次仍打一次外部 HTTP（今天的形态，保留作回滚位）。
	// English: snapshot-first for consult and watchlist price filling; factory-on (absent key = on).
	// Explicit false keeps today's per-question upstream fetch as the rollback position.
	QuoteHubConsult *bool `json:"quote_hub_consult,omitempty"`
	// ConsultDataRound §CONSULT-DATARICH(2026-11-10) A 期：咨询「补数轮」开关。
	// 主数据块拼好后，先用一次短调用问模型"还缺哪些字段"（只能从白名单里选），Go 侧按需补取
	// 近5日逐日主力净流入 / MA20·MA60 中期均线，追加进同一个 ⟦DATA⟧ 边界再正式作答。
	// 指针位：缺键=开；显式 false=关（回到今天"一轮一次调用"的形态，作为回滚位）。
	// 为什么要有这一枚：A 轮把咨询的调用数与 token 消耗翻倍、并在同步接口上串行增加最多
	// consultDataRoundTimeout 的等待。现场若觉得贵/慢，设置页拨回关闭即可，不必回退发版。
	// 任何失败（超时/解析不出/预算只够一次/取数失败）都静默跳过，主回答不受影响。
	// English: optional pre-answer "supplement round" for stock consult; factory-on pointer switch.
	// It doubles consult call/token spend and adds serial latency, so it must be flip-able without
	// a redeploy; every failure path silently falls back to the main answer.
	ConsultDataRound *bool `json:"consult_data_round,omitempty"`
	// SidePolicyEnabled §SIDE-POLICY-20261124：熊市左右侧比例总闸。nil=false；
	// 显式 true 才启用新增准入、目标乘子、T bear 条件放行与加急发布。
	SidePolicyEnabled *bool `json:"side_policy_enabled,omitempty"`
	// ── §POSITION-LAYER A5（2026-12-02 owner D1）：引擎共享与否从代码判定改成运营开关 ──
	// ShareEngineLive 实盘账号是否仍可**共享**同一套引擎（缺省 true ＝今天的行为）。
	// false ⇒ `qmt.Enabled==true` 的账号各自一套引擎（指纹含账号身份）。
	// 指针位：裸 bool 的 false 会被稀疏 merge 当成"用户显式关了"，一进设置页保存就把出厂档改掉。
	ShareEngineLive *bool `json:"share_engine_live,omitempty"`
	// ShareEngineLiveMax 实盘**专属**引擎的最大套数（缺省 4，硬钳 1..8）。
	// 达到上限的账号回落共享并打点名日志——禁止"超限就悄悄每账号一套"（无界增长），
	// 也禁止"超限就拒服务"（停摆）。
	ShareEngineLiveMax int `json:"share_engine_live_max,omitempty"`
	// ShareEnginePaper 模拟盘账号是否共享引擎（缺省 true）。关掉＝每账号一套（内存 ×N，
	// 仅排障用）；正确性由侧策略的单采样者租约兜住，但上游请求数会涨。
	ShareEnginePaper *bool `json:"share_engine_paper,omitempty"`
	// GoldLiveApprovedUIDs 黄金实盘的**平台白名单**（缺省空表＝谁都不批，fail-closed）。
	// 与账号级 `qmt.gold_live_enabled` 是"与"关系：两者都成立才放行（D5）。
	GoldLiveApprovedUIDs []string `json:"gold_live_approved_uids,omitempty"`
	// IndexFallbackSources §INDEX-BLIND（2026-11-02 owner 裁决「出厂即开」）：大盘指数实时不再只吃东财一族，
	// 主链失败后依次试新浪、腾讯的**指数专用**腿（指数字段位次与个股逐位相同，但市场前缀必须独立判定）。
	// 成因是现网读数，不是设想：11-02 东财 push2/push2delay 对这台机器间歇 TLS 重置（EOF），
	// 而指数量只有东财一条腿 + 10 分钟 last-known-good ⇒ 14:36 起 IndexChangePct=NaN，
	// 目标仓位封顶半仓、当天不做 T，全天 545/859 条决策快照在盲区态；同机实测新浪与腾讯的指数接口都 200。
	// 指针位：缺键=开（与行情四键同语义，回滚＝设置页拨回关闭，不必回退发版）。
	// English: multi-source live index readings (EastMoney first, then Sina and Tencent via an
	// index-only code prefix); factory-on. Without it a transient EastMoney outage silently caps the
	// target position at half and disables intraday T for the whole day.
	IndexFallbackSources *bool `json:"index_fallback_sources,omitempty"`
	// IndexBreakerScope §INDEX-BLIND（owner 裁决 1）：指数请求走**独立熔断域**。
	// 东财熔断的 scope 是 host+path（getWithHeaders），而指数 URL 与个股实时价同 host 同 path
	// `/api/qt/stock/get` ⇒ 个股那几百次/轮的连败会把指数这条腿一起 fast-fail 掉
	// （11-02 14:33:11 现网错误原文就是 circuit-breaker open (.../api/qt/stock/get): fast-fail (cooldown)）。
	// 指针位：缺键=开；关掉＝回到今天共享名额的形态。
	// English: give live-index requests their own breaker scope so per-stock failures no longer burn the
	// index leg's quota; factory-on, explicit false restores the shared-counter behavior.
	IndexBreakerScope *bool `json:"index_breaker_scope,omitempty"`
	// QuoteFeedIndexEnabled §A7-3（owner 裁决 4：白名单与用例先写、开关打开，等 QMT 行情服务起来）：
	// 券商 L1 侧按**独立指数后缀白名单**取上证指数点位，与个股后缀函数（000001→.SZ＝平安银行）彻底分家。
	// 现网这条通道此刻不通（/quotes 回 ticks:{}、xtdata_connect=FAIL），所以本开关**今天不产生任何价格影响**；
	// 它先到位是为了等 QMT 起来那天能当场判读，而不是再补一轮施工。
	// 指针位：缺键=开；指数 tick 只走独立通道，**不进监控池、不进覆盖率分母、不进混源账**。
	// English: broker-side (QMT L1) index quotes via an index-only suffix whitelist, kept off the
	// monitor pool so it never dilutes the coverage denominator; factory-on but inert until the
	// broker's quote service is reachable (measured blocked on 2026-11-02).
	QuoteFeedIndexEnabled *bool `json:"quote_feed_index_enabled,omitempty"`
	// AdaptiveThrottleEnabled §ADAPTIVE-THROTTLE（2026-12-12 owner 拍板「缺省开」）：上游自适应节流总闸。
	// 健康的上游会被**主动提速**（TTL 缩到 Fast 档、速率回到并越过基准），失败的上游按 scope
	// （upstream×endpoint）进冷却/降档；冷却**永不全局**，且 registry 只调速不停请求
	// （停请求仍是 emBreakers 的事）。
	// **这是仓库惯例「新功能缺省＝今天字节行为」的唯一豁免**：本键只碰取数节奏，不碰任何钱判据，
	// 而 owner 的诉求就是"提速"——缺省关等于没做。豁免只登记在门禁 §338 ⑰，别处不许援引。
	// 指针位：nil=开；显式 false＝逐字节回到今天的行为（TTL 用各腿常量、速率=base、Fetcher 间隔不变）。
	// English: §ADAPTIVE-THROTTLE master switch. Default-on per the owner ruling of 2026-12-12 — the
	// only registered exception to "new features default to today's bytes" — because it touches fetch
	// cadence only, never money judgement. Explicit false restores today's behavior byte-for-byte.
	AdaptiveThrottleEnabled *bool `json:"adaptive_throttle_enabled,omitempty"`
	// AdaptiveThrottleFastFactor 幅度旋钮：Fast 档 TTL = Normal 档 × 此值（缺省 0.5，夹 [0.25,1.0]）。
	// 0 或越界一律按 0.5 生效（静默夹位比失败更危险：一个填错的 0.01 会让上游被打爆）。
	// English: amplitude knob for the Fast tier (TTL = Normal × factor); 0/out-of-range falls back to 0.5.
	AdaptiveThrottleFastFactor float64 `json:"adaptive_throttle_fast_factor,omitempty"`
	// MonitorPoolHotMax §SUBSCRIPTION-A（owner 裁决 12）：券商为主源时的热点监控池上限。
	// 缺省 0 → 出厂 400；降级档（现行链当家时）仍是既有常数 60——扩容只在券商这条本地通道扛得住
	// 的时候发生，退回外部源就收回，因为新浪是 80 只一片、池越大后备链请求越多。
	// 扩池慢、收池快（迟滞 ≥5 分钟稳定）：源在两个档位之间抖会让热点池每轮换血、缺价代码进进出出。
	// English: hot-pool cap while broker quotes are primary (default 400); the fallback tier keeps
	// the historical 60 because external sources batch at 80 codes per request. Expansion is slow
	// (5 min stability) while shrinking is immediate.
	MonitorPoolHotMax int `json:"monitor_pool_hot_max"`
	// ScoringIntervalSec 近实时 8a/8b 打分循环间隔（秒，默认 0 → 回退 5s）。
	// 降低可让战法信号翻转更快被检出并触发下单（信号→交易链路优化 A+B 之 B）。
	// English: near-realtime 8a/8b scoring-loop interval in seconds (0 → fallback 5s). Lowering it
	// detects strategy signal flips (and fires orders) sooner (signal→trade optimization A+B / B).
	ScoringIntervalSec int `json:"scoring_interval_sec"`
	// ReviewEnabled §DAILY_REVIEW 盘后持仓综合复盘总开关（默认开）：交易日收盘后对
	// "自选 ∪ 实盘持仓 ∪ 模拟盘持仓 ∪ 当日信号股"逐票算量化事实（量能/MACD/量价/均线/位置）
	// 交 LLM 生成综合复盘正文 + 后市倾向，写入消息中心（每日一份、按日去重覆盖）。
	// 需配置 LLM Key 才实际调用；无 Key 时静默跳过。显式 false 关闭盘后复盘。
	// English: §DAILY_REVIEW per-account after-hours LLM position review. Once per trading day after
	// close it reviews watchlist ∪ real held ∪ paper held ∪ today's signals with a merged LLM call
	// (facts computed in Go: volume/MACD/price-volume/MA/position) into a review card per stock in the
	// message center. No-ops when no LLM key is configured.
	ReviewEnabled *bool `json:"review_enabled,omitempty"`
	// ReviewMaxStocks §DAILY_REVIEW 单次复盘最多覆盖的股票数（默认 24，上限 50，<=0 用默认）：
	// 持仓/信号/自选去重后按优先级（实盘>模拟>信号>自选）截断，约束单次合并 LLM 调用的上下文规模。
	// English: max distinct stocks per review run (default 24, capped 50); truncates the deduped universe
	// by priority real>paper>signal>watchlist to bound the merged LLM prompt size.
	ReviewMaxStocks int `json:"review_max_stocks"`
}

// ReviewOn §DAILY_REVIEW 盘后复盘是否启用（*bool 语义：未配置=默认开启，显式 false 关闭）。
// English: §DAILY_REVIEW switch — nil (absent in config) means ON; explicit false disables.
func (r RuntimeConfig) ReviewOn() bool { return r.ReviewEnabled == nil || *r.ReviewEnabled }

// ── §SUBSCRIPTION-A（2026-11-01）行情中间件三个生效读数的单点口径 ──────────────────
// 与 EffectiveMinBuyPrice 同一取向：**兜底只写一处**，否则"存量配置缺键＝0"这件事会在
// 每个消费点被解释成不同含义（0 到底是"关"还是"默认值"），而这类歧义正是静默失效的入口。

// FeedCoverageDefault 券商 feed 覆盖率的出厂阈值（owner 裁决 4：先按 80%）。
// ── §SUBSCRIPTION-A（2026-11-01 owner 改判"券商信息源默认开"）开关的生效读数 ──
// 用指针位而不是裸 bool：照 OrderStatePullCloseMissing 的先例——**缺键=开、显式 false=关**。
// 为什么不能用裸 bool：裸 bool 零值是 false，那要么让「没配过的老配置」整个关掉（达不到默认开），
// 要么逼每个消费点自己写"零值当 true"（零值歧义正是本仓静默失效的老根）。
// 显式关掉仍然有效：回滚只需把设置页那一个开关拨回关闭，不必回退发版。
// §INDEX-BLIND（2026-11-02 owner 裁决「出厂即开」）新增的三枚指数键共用同一个 feedOn，
// 因此这一条纪律**同批扩到七枚**：行情四键 + 降级链 + 独立熔断域 + 券商侧指数白名单。
// English: pointer switches — absent keys mean ON, an explicit false means OFF, so rollback is a
// config flip rather than a redeploy.
func feedOn(v *bool) bool { return v == nil || *v }

// QMTFeedOn 行情 feed 是否轮询（缺省开）。
func (r RuntimeConfig) QMTFeedOn() bool { return feedOn(r.QMTFeedEnabled) }

// ManualHighWaterOn 手动账最高价是否由云端抬高（缺省开）。
// 走同一个 feedOn 助手，是为了让"缺键即开"这条语义全仓只有一处实现——
// 各写一份 `v == nil || *v` 迟早会有一处写成 `v != nil && *v`。
func (r RuntimeConfig) ManualHighWaterOn() bool { return feedOn(r.ManualHighWaterEnabled) }

// QMTFeedPrimaryOn 券商 tick 是否可改写快照价格（缺省开）。
func (r RuntimeConfig) QMTFeedPrimaryOn() bool { return feedOn(r.QMTFeedPrimary) }

// QuotePerCodeSourceOn 是否逐票标 Src/AsOfMs（缺省开；混源时不说谎的前提）。
func (r RuntimeConfig) QuotePerCodeSourceOn() bool { return feedOn(r.QuotePerCodeSource) }

// QuoteHubConsultOn 咨询与自选价是否走快照优先（缺省开）。
func (r RuntimeConfig) QuoteHubConsultOn() bool { return feedOn(r.QuoteHubConsult) }

// ConsultDataRoundOn 咨询是否跑「补数轮」（缺省开，§CONSULT-DATARICH A 期）。
// 与行情七枚共用 feedOn 的指针语义（缺键=开、显式 false=关），但它管的是 LLM 调用次数与
// 咨询延迟，不参与任何行情装配/价格改写——关掉只影响"要不要多问模型一次"。
// English: whether the consult supplement round runs; same pointer semantics as the feed
// switches (absent = on), but it only governs an extra LLM call, never quote assembly.
func (r RuntimeConfig) ConsultDataRoundOn() bool { return feedOn(r.ConsultDataRound) }

// SidePolicyEnabledOn 返回熊市左右侧策略是否启用；未配置=关，显式 true 才开。
func (r RuntimeConfig) SidePolicyEnabledOn() bool {
	return r.SidePolicyEnabled != nil && *r.SidePolicyEnabled
}

// ShareEngineLiveOn 实盘账号是否仍可共享引擎（缺省开＝今天的行为）。
// English: whether live-enabled accounts may still share one engine (factory on).
func (r RuntimeConfig) ShareEngineLiveOn() bool { return feedOn(r.ShareEngineLive) }

// ShareEnginePaperOn 模拟盘账号是否共享引擎（缺省开）。
func (r RuntimeConfig) ShareEnginePaperOn() bool { return feedOn(r.ShareEnginePaper) }

// ShareEngineLiveMaxEffective 实盘专属引擎套数的**生效值**：缺省 4，硬钳 1..8。
// 硬钳写在代码里而不是只写配置：越界按钳位值生效（并打点名日志），既不静默也不停摆。
const (
	shareEngineLiveMaxDefault = 4
	shareEngineLiveMaxFloor   = 1
	shareEngineLiveMaxCeil    = 8
)

// ShareEngineLiveMaxEffective 返回实盘专属引擎套数的生效值（缺省 4，硬钳 1..8）。
func (r RuntimeConfig) ShareEngineLiveMaxEffective() int {
	v := r.ShareEngineLiveMax
	if v <= 0 {
		return shareEngineLiveMaxDefault
	}
	if v < shareEngineLiveMaxFloor {
		return shareEngineLiveMaxFloor
	}
	if v > shareEngineLiveMaxCeil {
		return shareEngineLiveMaxCeil
	}
	return v
}

// ShareEngineLiveMaxOutOfRange 报告配置值是否越界（调用方据此打一条点名日志）。
func (r RuntimeConfig) ShareEngineLiveMaxOutOfRange() bool {
	if r.ShareEngineLiveMax <= 0 {
		return false // 0/缺键＝用出厂值，不算越界
	}
	return r.ShareEngineLiveMax < shareEngineLiveMaxFloor || r.ShareEngineLiveMax > shareEngineLiveMaxCeil
}

// GoldLiveApproved 报告该 uid 是否在黄金实盘平台白名单里（空表＝谁都不批）。
// 逐字比较，不做前缀/大小写归一：uid 写错必须"就是不批"，不是"差不多匹配"。
func (r RuntimeConfig) GoldLiveApproved(uid string) bool {
	if uid == "" {
		return false
	}
	for _, v := range r.GoldLiveApprovedUIDs {
		if v == uid {
			return true
		}
	}
	return false
}

// ShareEngineLiveMaxBounds 返回硬钳边界（前端提示与门禁读同一组数）。
func ShareEngineLiveMaxBounds() (int, int) { return shareEngineLiveMaxFloor, shareEngineLiveMaxCeil }

// MoneyflowGateGraceHHMM 夜间链等个股资金流采集标记的**兜底时限**（北京时 HH:MM）。
//
// 这是保险丝，不是排程时刻：采集器 15:35 起一轮（现网派生估算 25–40 分钟，
// 锚点=quant-sector-map 同量级实测 5–8 分钟/1050 次中继请求），到 17:00 仍没有当日标记
// 就照常放行研究并留痕 moneyflow_gate_timeout。
// 没有这把保险丝的后果：中继抖一次 → 采集没写标记 → 当晚研究整晚不出队。
// 真源只有这一处，调度器不得内联第二个钟点（方案 §5.3 / §261 ⑪ 负锁）。
const MoneyflowGateGraceHHMM = "17:00"

// IndexFallbackSourcesOn 指数实时是否允许多源兜底（缺省开，§INDEX-BLIND）。
func (r RuntimeConfig) IndexFallbackSourcesOn() bool { return feedOn(r.IndexFallbackSources) }

// IndexBreakerScopeOn 指数请求是否走独立熔断域（缺省开，§INDEX-BLIND）。
func (r RuntimeConfig) IndexBreakerScopeOn() bool { return feedOn(r.IndexBreakerScope) }

// QuoteFeedIndexOn 券商 L1 侧是否请求指数点位（缺省开，§A7-3；通道不通时不产生价格影响）。
func (r RuntimeConfig) QuoteFeedIndexOn() bool { return feedOn(r.QuoteFeedIndexEnabled) }

// AdaptiveThrottleOn 上游自适应节流是否启用（缺省开，§ADAPTIVE-THROTTLE §3.8）。
// 关态必须逐字节等于今天的行为：TTL 走各腿常量、速率=base、Fetcher 间隔不变（门禁 §338 ⑰ 行为腿）。
func (r RuntimeConfig) AdaptiveThrottleOn() bool { return feedOn(r.AdaptiveThrottleEnabled) }

// AdaptiveThrottleFastFactorDefault Fast 档幅度出厂值（owner 2026-12-12 拍板 0.5）。
const AdaptiveThrottleFastFactorDefault = 0.5

// AdaptiveThrottleFastFactorEffective Fast 档幅度生效值：0/越界 → 0.5；夹 [0.25, 1.0]。
// 0 不能解释成"提速到 0 秒"：那样 K 线腿会变成死循环打上游。夹取而不是报错，是因为这个数
// 只影响取数节奏（不进钱判据），夹住比让整条链因为一个配置笔误停摆更安全。
// English: effective Fast-tier factor — 0/out-of-range → 0.5, clamped to [0.25, 1.0].
func (r RuntimeConfig) AdaptiveThrottleFastFactorEffective() float64 {
	f := r.AdaptiveThrottleFastFactor
	if f < 0.25 || f > 1.0 {
		return AdaptiveThrottleFastFactorDefault
	}
	return f
}

const FeedCoverageDefault = 80

// EffectiveFeedCoverageMinPct 覆盖率阈值的生效值：0→80；负数→-1（＝关闭阈值判断，
// 命中 1 只就刷新鲜度的旧行为，只用于排障对比）；>100 夹紧到 100（100% 要求全池覆盖）。
// English: effective coverage threshold — 0 → 80, negative → -1 (gate disabled, legacy behavior),
// values above 100 clamped to 100.
func (r RuntimeConfig) EffectiveFeedCoverageMinPct() int {
	if r.QMTFeedCoverageMinPct < 0 {
		return -1
	}
	if r.QMTFeedCoverageMinPct == 0 {
		return FeedCoverageDefault
	}
	if r.QMTFeedCoverageMinPct > 100 {
		return 100
	}
	return r.QMTFeedCoverageMinPct
}

// EffectiveFeedVolumeToShares 量纲系数的生效值：0→1（股）；负数或荒谬值（>1000）→1。
// 只接受"单位是股(1)或手(100)"这一物理事实区间，其它值一律退回默认并让调用方告警
// ——系数错是资损相关（VWAP 差 100 倍），宁可按已知安全的旧口径跑，也不要按一个填错的数跑。
// English: effective volume→shares factor; 0 → 1, implausible values fall back to 1 (the factor
// feeds VWAP, so a typo is a money-path error — better to keep the known legacy unit).
func (r RuntimeConfig) EffectiveFeedVolumeToShares() float64 {
	if r.QMTFeedVolumeToShares <= 0 || r.QMTFeedVolumeToShares > 1000 {
		return 1
	}
	return r.QMTFeedVolumeToShares
}

// FeedHotPoolDefault 券商主源档的热点池出厂上限（owner 裁决 12：先 400）。
const FeedHotPoolDefault = 400

// EffectiveMonitorPoolHotMax 扩容档的生效值：0→400；下限夹到 60（不得比降级档还小，
// 否则"开了券商源反而池子更小"）；上限 2000（后备链 80 只一片，2000 只＝每轮 25 个请求，
// 未实测前不放更宽）。
// English: effective hot-pool cap for the broker tier: 0 → 400, floored at the 60 fallback tier,
// capped at 2000 (fallback chain batches 80 codes per request; wider is unmeasured).
func (r RuntimeConfig) EffectiveMonitorPoolHotMax() int {
	if r.MonitorPoolHotMax <= 0 {
		return FeedHotPoolDefault
	}
	if r.MonitorPoolHotMax < 60 {
		return 60
	}
	if r.MonitorPoolHotMax > 2000 {
		return 2000
	}
	return r.MonitorPoolHotMax
}

// ReviewMax §DAILY_REVIEW 单次复盘股票数上限（<=0 回退默认 24，硬上限 50 护栏）。
// English: review universe cap per run; <=0 → default 24, hard-capped at 50.
func (r RuntimeConfig) ReviewMax() int {
	if r.ReviewMaxStocks <= 0 {
		return 24
	}
	if r.ReviewMaxStocks > 50 {
		return 50
	}
	return r.ReviewMaxStocks
}

// EnhanceConfig 信号与战法增强开关组（§SIGNAL_EDGE_ENHANCEMENT_PLAN_20260909 §7）。
// 全部默认关闭；开启后才注入对应信号/战术逻辑，关闭路径零行为变化。
// English: signal & tactic enhancement toggles. All default off; enabled toggles inject the
// corresponding signal/tactic logic, disabled paths keep zero behavior change.
type EnhanceConfig struct {
	// NewsDecay 新闻时效衰减（P1.1）：事件按类型半衰期随年龄降权。
	NewsDecay bool `json:"news_decay_enabled"`
	// NewsDecayHalfLifeMin 半衰期覆盖（分钟，0=用类型默认表）。
	NewsDecayHalfLifeMin int `json:"news_decay_half_life_min"`
	// AuctionSignal 竞价信号（P1.2）：竞价强度分进打分池预排名/开盘确认。
	AuctionSignal bool `json:"auction_signal_enabled"`
	// FactorDedup 因子相关度去重（P1.3）。
	FactorDedup bool `json:"factor_dedup_enabled"`
	// NewsImpact 新闻影响率模型（P2.1）。
	NewsImpact bool `json:"news_impact_enabled"`
	// SectorLinkage 板块联动交易（P2.2）。
	SectorLinkage bool `json:"sector_linkage_enabled"`
	// MarketState 市场状态机（P2.3）。
	MarketState bool `json:"market_state_enabled"`
	// OrderFlow 盘口微观结构（P2.4）。
	OrderFlow bool `json:"orderflow_enabled"`
	// DynWeight 信号质量动态权重（P2.5）。
	DynWeight bool `json:"dynweight_enabled"`
	// T0 底仓 T+0（P3）。
	T0 bool `json:"t0_enabled"`
	// RiskPoolShadow §C6 跌停池/炸板池影子读数（nil/true=默认只读影子）：只记录家数与
	// “若纳入风险合成是否会改档”，不改变 RiskTier。缺失数据弃权，不把取不到当 0。
	// English: §C6 risk-pool shadow readout (nil/true = shadow by default) — records counts and
	// whether the tier would change; missing data abstains.
	RiskPoolShadow *bool `json:"risk_pool_shadow,omitempty"`
	// TechFilter §C4 KDJ/长均线买入过滤（默认关/影子）。
	// English: §C4 KDJ / long-MA buy filter (off / shadow by default).
	TechFilter TechFilterConfig `json:"tech_filter,omitempty"`
}

// RiskPoolShadowOn §C6 风险池影子读数是否开启（nil/true=开，显式 false 关）。
// English: §C6 risk-pool shadow switch (nil/true = on).
func (e EnhanceConfig) RiskPoolShadowOn() bool { return e.RiskPoolShadow == nil || *e.RiskPoolShadow }

// TechFilterConfig §C4 买入技术过滤配置。
//   - KDJJMax >0：J 值高于该阈值 → 不新开仓；
//   - MAFilter：off / ma20 / ma60 / ma120_250；
//   - Shadow：nil/true=只记录“本应拦截”，不改裁定。
//
// English: §C4 buy-side technical filter. KDJJMax rejects J above the threshold; MAFilter selects
// the MA rule; Shadow (nil/true) records-only, explicit false enforces.
type TechFilterConfig struct {
	KDJJMax  float64 `json:"kdj_j_max"`
	MAFilter string  `json:"ma_filter"`
	Shadow   *bool   `json:"shadow,omitempty"`
}

// ShadowOn §C4 是否影子模式（nil/true=影子）。
// English: §C4 whether the filter is shadow-only (nil/true = shadow).
func (t TechFilterConfig) ShadowOn() bool { return t.Shadow == nil || *t.Shadow }

// MAFilterOf §C4 归一化均线过滤档位：off/ma20/ma60/ma120_250；未知值回退 off（不误拦）。
// English: §C4 normalizes the MA filter; unknown values fall back to off (never over-block).
func (t TechFilterConfig) MAFilterOf() string {
	switch strings.ToLower(strings.TrimSpace(t.MAFilter)) {
	case "ma20", "ma60", "ma120_250", "ma120250":
		if strings.EqualFold(strings.TrimSpace(t.MAFilter), "ma120250") {
			return "ma120_250"
		}
		return strings.ToLower(strings.TrimSpace(t.MAFilter))
	}
	return "off"
}

// Enabled §C4 过滤是否配置了至少一条规则（两条都未配=关闭，零行为变化）。
// English: §C4 reports whether at least one rule is configured (both unset = disabled).
func (t TechFilterConfig) Enabled() bool {
	return t.KDJJMax > 0 || t.MAFilterOf() != "off"
}

// PaperConfig 模拟盘（纸面交易）配置：把 buy 信号按实时价自动撮合成虚拟持仓，独立于真实持仓。
// 默认关闭（Enabled=false），开启后引擎在每轮信号产出时自动撮合。
// English: paper-trading config — auto-fills buy signals at the live price into virtual positions,
// isolated from the real book. Off by default; when enabled the engine fills each signal round.
type PaperConfig struct {
	// 总开关（默认 false）
	Enabled bool `json:"enabled"`
	// 每票固定买入资金（元，默认 10000）
	FixedAmount float64 `json:"fixed_amount"`
	// 最大并行持仓数（默认 10）
	MaxPositions int `json:"max_positions"`
	// MaxDistinctStocks 持有股票种类数硬上限（0=不设限）：与 MaxPositions 不同，
	// 本上限在 dynamic 动态预算模式下同样生效，与预算口径无关。
	MaxDistinctStocks int `json:"max_distinct_stocks"`
	// 初始资金（元，默认 100000）
	InitialCapital float64 `json:"initial_capital"`
	// AutoSell 卖出信号自动成交开关（阶段1.1 全自动执行）：nil/未配置=开启。开启时 清仓/减仓/
	// 硬止盈/硬止损 告警直接在模拟盘自动平仓；关闭则卖出仅提醒、仍需手动。
	// English: auto-sell switch (full-auto execution); nil/unset = on. When on, 清仓/减仓/hard-TP/hard-SL
	// alerts close paper positions automatically; when off, sells stay reminder-only (manual).
	// 自动卖出
	AutoSell *bool `json:"auto_sell,omitempty"`
	// Discipline 统一止盈止损纪律（探针+扳机）参数。实盘与模拟盘共用同一套口径。
	// English: unified stop-loss/take-profit discipline (probe+trigger) parameters; shared by real and paper.
	Discipline DisciplineConfig `json:"discipline,omitempty"`
	// §SIGNAL_CONTROLLER 模拟盘战法白名单（20260917，与实盘 /api/config/qmt.strategies 同构语义）：
	// 空=默认全集（内置四形态+已启用库规则），动量/未知来源战法必须显式列名才允许撮合；
	// 非空=显式权威（只有列名的战法买入信号可进模拟盘）。由信号控制器（internal/signalctl）
	// 在 paper 通道执行准入，模拟盘引擎不再持有交易裁决逻辑。
	// 战法池资金分配模板同步跟随：momentum 仅在显式列名时开立动量池（不再恒开）。
	// English: paper-side strategy whitelist mirroring the live one (§SIGNAL_CONTROLLER_PLAN):
	// empty = default set (4 built-in forms + enabled library rules; momentum must be explicit);
	// non-empty = only listed strategies may fill. Drives the pool template too (momentum pool
	// opened only when explicitly named).
	Strategies []string `json:"strategies,omitempty"`
	// §SIGNAL_CONTROLLER 模拟盘个股黑名单（纯代码比对，与实盘同口径 config.CodeInBlacklist）。
	// 此前黑名单仅实盘下单侧消费；信号控制器把它统一进两通道（灰度由 rules.signal_ctl.shadow_blacklist 控制）。
	// English: paper-side code blacklist, enforced on the signal-controller paper channel (shadow-rolled).
	Blacklist []string `json:"blacklist,omitempty"`
	// §SHORT-3 融券做空侧（决策④）：ShortCapital>0 才开设做空池（默认 0=整侧关闭，影子期安全）。
	// 保证金率/年化费率/单笔名义预算/止损涨幅可配，零值走 paper.DefaultConfig 真实券商口径。
	// English: §SHORT-3 margin-short side — the pool is funded only when ShortCapital>0 (0 = side off,
	// the safe shadow default); rate/budget/stop normalize to broker-real defaults when zero.
	ShortEnabled     *bool   `json:"short_enabled,omitempty"` // 融券开关（nil=启用，配合 ShortCapital>0）
	ShortCapital     float64 `json:"short_capital"`           // 做空池预算（元；0=不开设）
	ShortMarginRate  float64 `json:"short_margin_rate"`       // 保证金率（默认 0.5）
	ShortFeeAnnual   float64 `json:"short_fee_annual"`        // 融券年化费率（默认 0.083）
	ShortFixedAmount float64 `json:"short_fixed_amount"`      // 单笔融券名义预算（元；0=回退 FixedAmount）
	ShortStopLossPct float64 `json:"short_stop_loss_pct"`     // 做空止损涨幅%（默认 8）
}

// QMTAdviceConfig 持仓处理分析层（实盘持仓）规则参数：加仓/格局判定阈值。
// English: position-advice layer rules for the real book: add-position and hold(格局) thresholds.
type QMTAdviceConfig struct {
	// AddReopenDrawdownPct 加仓判定：现价相对持仓最高价（highest_price）回撤不超过该值才允许加仓
	// （负值表示回撤幅度上限，如 -5 表示回撤超 5% 后不再建议加仓）。
	// 加仓判定：现价相对最高价回撤上限(%)
	AddReopenDrawdownPct float64 `json:"add_reopen_drawdown_pct"`
	// AddSignalActive 加仓判定：是否要求该股信号仍活跃（StockScores.SignalActive）。
	// 加仓是否要求信号仍活跃
	AddSignalActive bool `json:"add_signal_active"`
	// HoldMinProfitPct 格局判定：现价相对成本盈利不低于该值（%）才建议格局（继续持有）。
	// 格局判定：相对成本最低盈利(%)
	HoldMinProfitPct float64 `json:"hold_min_profit_pct"`
}

// QMTConfig 东莞证券 MiniQMT 实盘交易配置：把首尔侧的决策（信号/持仓建议）转发给国内 Windows 网关执行真实下单，
// 网关回报（成交/持仓/断线）经 /api/qmt/report 回传。与纸面账本（PaperConfig）完全独立（双账本并存）。
// English: Guoxin MiniQMT live-trading config — forwards Seoul-side decisions (signals / position advice)
// to the domestic Windows gateway for real orders; gateway reports (fills/positions/disconnect) come back
// via /api/qmt/report. Fully independent of the paper book (PaperConfig); the two books coexist.
type QMTConfig struct {
	// Enabled 总开关：是否传递信号/建议给交易服务器（热加载）。false 时实盘链路整体停用，纸面不受影响。
	// 是否启用
	Enabled bool `json:"enabled"`
	// GoldLiveEnabled §POSITION-LAYER A6（2026-12-02 owner D3）：**账号级**黄金实盘开关。
	// 缺省 false ⇒ §274 的三道闸仍拦住所有人（今天的行为逐字节不变）。
	// 与平台白名单 `rules.runtime.gold_live_approved_uids` 是**与**关系：两者都成立才放行。
	// 放这里而不是新开 rules.gold_live：SetQMTConfigFor 已经把"每账号一份配置文档"的
	// 落库/快照/审计做完了（A6-1 的理由）。
	GoldLiveEnabled bool `json:"gold_live_enabled"`
	// Mode auto=全自动（信号 emit 直接下单）/ manual=半自动（前端确认后下单）。默认 manual。
	// 模式
	Mode string `json:"mode"`
	// GatewayURL 国内网关地址（如 https://<国内IP>:8789）。
	// 国内 QMT 网关地址
	GatewayURL string `json:"gateway_url"`
	// Token 与网关双向鉴权的 Bearer token。
	// 鉴权Token
	Token string `json:"token"`
	// PriceType market=对手价（网关取实时盘口）/ limit=按信号参考价限价。默认 market。
	// 价格类型
	PriceType string `json:"price_type"`
	// FixedAmount 单票买入金额（元，默认 10000）。
	// 固定金额
	FixedAmount float64 `json:"fixed_amount"`
	// MaxPositions 最大并行实盘持仓数（默认 10，双端校验）。
	// 最大持仓数
	MaxPositions int `json:"max_positions"`
	// InitialCapital 初始实盘资金（元，默认 100000，用于仓位约束预检）。
	// 初始资金
	InitialCapital float64 `json:"initial_capital"`
	// Strategies 转发策略白名单（空=全部）。
	// 策略白名单
	Strategies []string `json:"strategies"`
	// StrategyAmounts 每战法单票金额覆盖（元）：键=战法名（与 strategies 白名单同源），
	// 缺省或 <=0 时回落全局 fixed_amount。供量化交易页「每个战法独立仓位大小」。
	// 战法Amounts
	StrategyAmounts map[string]float64 `json:"strategy_amounts,omitempty"`
	// TimeoutSec 下单请求超时秒数（默认 10）。
	// 超时秒数
	TimeoutSec int `json:"timeout_sec"`
	// OrderStatePullCloseMissing §ORDER-STATE-PULL 阶段二（2026-10-30，owner 裁决**默认开**）：
	// 本地「撤单中」且持有真实委托号的单，连续 N 轮在网关当日委托状态里查无此单时判终态放额度。
	// nil=开（今天之前的形态是"没有任何一条腿能收掉这种幻影单"，代价是整天锁死额度）。
	// 默认开的前提是三道质量闸（见 Controller.reconcileMissingOrders）：
	//   ① 只认真实委托号（pend:/seq: 占位不参与）；
	//   ② 必须有**新鲜且非空**的券商委托表快照（snapshot_n>0 且 snapshot_age 在窗口内），
	//      网关整本委托表都可能被重置/未落地时，"缺失"不是证据；
	//   ③ 单轮只收零星几笔；一次要收 3 笔以上＝更像网关账坏了而不是幻影，改为只告警不动。
	// English: phase 2 of the pull reconciliation, default ON (owner ruling 2026-10-30), gated on
	// real order ids, a fresh non-empty broker order-table snapshot, and a per-round cap.
	OrderStatePullCloseMissing *bool `json:"order_state_pull_close_missing,omitempty"`
	// OrderStatePullStale §ORDER-STATE-PULL-STALE（2026-11-02 owner 令）：是否把拉取收敛也用到
	// **跨交易日**的历史在途行上。
	// 为什么需要：阶段一与阶段二的候选集合都来自网关**当日**委托表（controller.go 里 day=今天），
	// 于是历史日的非终态行永远进不了判据——现网实测两笔 10-30 的 600362「撤单中」挂了三个交易日
	// 没收敛，运维面只剩一条 CANCEL_UNRESOLVED 告警，没有后续动作。
	// 缺省**关**（nil=false＝今天行为逐字节不变）：这条腿的方向是"放额度"，误判就是多买一笔，
	// 必须 owner 在场按下；三条安全边界（真实号／该日网关账非空／非成片缺失）与阶段二同源。
	// English: also reconcile local non-terminal rows from *previous* trading days against the
	// gateway's per-day ledger. Default OFF (nil = today's exact behaviour) because the direction
	// releases budget; reuses phase-two's three quality gates.
	OrderStatePullStale *bool `json:"order_state_pull_stale,omitempty"`
	// SubscriptionRecognize §SUBSCRIPTION（2026-11-01 裁决 7 + 本批「要开关、不能直接上」）：
	// 是否识别申购类委托行并让它们在委托列表里可见（带 subscription 标注）。
	// **缺省 false＝与今天逐字节一致**：申购行仍被网关"状态读不懂"那条分支吞掉，Go 侧读面
	// 也不加字段。打开后申购行才落进委托账并带 `subscription`/`subscription_reason` 标注。
	// 与网关 config.xt.json 的同名键是两个独立开关（两边都缺省 false）；漂移的方向是
	// 「网关吞行、Go 没得标」＝少标注，绝不会标错，属 fail-safe 一侧。
	// English: recognize IPO-subscription order rows and expose them (labeled) in the order list.
	// Default false keeps today's byte-for-byte behavior; drift between the two switches can only
	// under-label, never mis-label.
	// 申购行识别开关
	SubscriptionRecognize bool `json:"subscription_recognize"`
	// SubscriptionCancelGuard §SUBSCRIPTION（2026-11-01 裁决 6）：撤单护栏——紧急停止与例行
	// 超时撤单/收盘清场不再对「仅申购段 ∧ 0 值登记形态」的行发撤单（柜台不接受撤它，发过去
	// 只得到拒单噪声）。**判据是白名单跳过**（只这一类可以不撤），陌生前缀、字段脏的真实委托
	// 一律照撤，防止把"跳过申购"换成"紧急停止漏撤一笔真单"。
	// 缺省 false＝今天行为（全都发撤单），与"紧急停止仍撤全部可撤真实委托"那条既有规矩同形。
	// 单独成键而不并进 SubscriptionRecognize：标注是无损的，护栏碰撤单路径，回滚半径不同。
	// English: cancel-path guard for subscription registration rows, default off (= today's
	// behavior). Its own key because labeling is lossless while this one touches the cancel path.
	// 撤单护栏开关
	SubscriptionCancelGuard bool `json:"subscription_cancel_guard"`
	// MissHeartbeatSec 心跳超时秒数：网关 /health 连续失联超过该值 → 熔断暂停下单并告警（默认 120）。
	// 心跳超时秒数
	MissHeartbeatSec int `json:"miss_heartbeat_sec"`
	// DailyMaxBuys 单日累计买入笔数上限（§GAP1.4 实盘买入纪律；0=不设限，默认 20）。
	// **按今日已成交笔数计**（fills 表，同一委托的多次部分成交算 1 笔）——2026-09-18 口径修正：
	// 原按「今日已报」委托数计，报单即占额度，一笔被券商废掉或挂着没成交的报单同样吃掉一天额度，
	// 会把买入权锁死。金额类闸（DailyBudgetAmount 与可用资金）仍按已报金额+在途冻结占用额度，
	// 信号风暴由金额闸兜住。
	// English: daily cap on *filled* buys for the real book (0 = unlimited, default 20) — counts
	// today's fills, deduped per order, so an unfilled/rejected submission does not burn the quota;
	// the amount-based gates still reserve in-flight submissions.
	// 日最大买入笔数
	DailyMaxBuys int `json:"daily_max_buys"`
	// DailyBudgetAmount 单日累计买入金额预算（元；0=不设限，默认 100000）。
	// 按当日已报买单 Price×Qty 累计，超出后拒绝新买入（卖出不受影响）。
	// English: daily buy budget in yuan (0 = unlimited, default 100000); accumulates today's placed
	// buy orders (Price×Qty) and rejects new buys past the cap (sells unaffected).
	// 日买入预算
	DailyBudgetAmount float64 `json:"daily_budget_amount"`
	// MinBuyPrice 最低买入价闸（元；owner 2026-10-12 裁决）：现价低于该值的"杂毛股"不做自动买入。
	// 0=按出厂默认 5 生效（存量配置快照没有该键时反序列化得 0，必须兜到默认而非旁路）；
	// 负数=显式关闭本闸。生效读数走 EffectiveMinBuyPrice（两处兜底口径单点收敛）。
	// English: minimum buy price floor (owner ruling 2026-10-12) — skip auto-buys priced below it.
	// 0 = factory default 5 (old config snapshots lack the key and would silently bypass the gate
	// if 0 meant "off"); negative = explicitly disable. Read via EffectiveMinBuyPrice.
	// 最低买入价
	MinBuyPrice float64 `json:"min_buy_price"`
	// EntryPullbackPct 软回踩 v2 目标（%，默认 0.6；0=关）。
	// 委托价 = max(VWAP×(1−p), 现价×(1−max_gap))，再被现价+1tick 封顶；只在连续竞价挂。
	// **旧实现（min(信号价, VWAP×(1−p))）已在 2026-10-26 下线**：没有让价上限、没有时段门，
	// 委托价最远可以比现价低 8%，生产上留下 14:06–14:10 一整排「已撤」。v2 必须同时有
	// EntryPullbackMaxGapPct 与时段门，缺一个就退回事故形态。
	// 2026-12-15（owner）：出厂 1.0→0.6，盒子侧 `vwap_pullback_pct` 同值同批下发，两侧不再各写一份。
	// English: soft pullback target in percent (default 0.6; 0 = off). v2 pricing is
	// max(VWAP×(1−p), price×(1−max_gap)) capped at price+1tick, continuous session only.
	EntryPullbackPct float64 `json:"entry_pullback_pct"`
	// EntryPullbackMaxGapPct 让价上限（%，默认 1.0）：委托价最多比现价低这么多。
	// 0=出厂默认 1.0；负数=显式取消上限（**等同恢复 10-26 的事故形态，只允许显式写**）。
	// English: max distance below the current price (default 1.0); 0 → default; negative = explicit no cap.
	EntryPullbackMaxGapPct float64 `json:"entry_pullback_max_gap_pct"`
	// EntryTimeoutSec 回踩单超时秒数（默认 120）：到点未成交即撤，同日同票同战法不重挂
	// （靠既有 buy 幂等键）。0=出厂默认 120；负数=沿用 qmt.cancel_stale_sec 的旧撤单闭环。
	// English: pullback order timeout (default 120s); negative = fall back to cancel_stale_sec sweep.
	EntryTimeoutSec int `json:"entry_timeout_sec"`
	// MaxSignalVWAPPremiumPct §C2 硬过滤：信号价高于 VWAP 超过该 % 时放弃本次买入；0=关（默认）。
	// 上线前先影子统计误杀率。
	// English: §C2 hard filter — skip the buy when the signal price is above VWAP by more than this
	// percent; 0 = off (default).
	MaxSignalVWAPPremiumPct float64 `json:"max_signal_vwap_premium_pct"`
	// MaxSignalVWAPPremiumShadow §C2 硬过滤影子模式（nil/true=默认影子）：命中只记录“本应放弃”，
	// 不真的跳过；显式 false 才硬过滤。先影子统计误杀率。
	// English: §C2 hard-filter shadow (nil/true = shadow by default): record the would-be skip only;
	// explicit false enforces it.
	MaxSignalVWAPPremiumShadow *bool `json:"max_signal_vwap_premium_shadow,omitempty"`
	// MinOrderAmount 单笔买入最低成交额闸（元；owner 2026-10-12 裁决）：成交额=股价×最终买入股数，
	// 低于该值的单子（典型=降档后的 1 手 2 手碎单）不做自动买入。判据在现金降档**之后**、
	// 组单之前取最终股数核算。0=按出厂默认 5000 生效（同上：存量快照缺键必须兜默认而非旁路）；
	// 负数=显式关闭本闸。生效读数走 EffectiveMinOrderAmount。
	// English: per-order minimum notional floor (owner ruling 2026-10-12) — notional = price × FINAL
	// lot count, checked AFTER the cash-downgrade block and BEFORE order assembly. 0 = factory
	// default 10000 (owner 2026-10-27 raised it from 5000: sub-10k orders are the "碎单" shape);
	// negative = explicitly disable. Applies to add-ons too (no held exemption).
	// 单笔最低成交额
	MinOrderAmount float64 `json:"min_order_amount"`
	// AutoSellAllSources §B7（owner 2026-10-22）全卖出自动化开关（nil/false=保持旧行为）：
	// true 时战法自带来源的止盈/减仓也自动执行（止损本就任意来源自动）。默认 false 便于回滚。
	// English: §B7 all-source auto-sell (nil/false = legacy): when true, strategy-native TP/trim
	// sources also auto-execute (stop-loss already auto from any source). Off by default for rollback.
	AutoSellAllSources *bool `json:"auto_sell_all_sources,omitempty"`
	// CostBasisReplay §COST-BASIS（2026-12-04）成本口径回滚开关：指针位＝缺键开、显式 false 才关。
	// 开：成本一律由 fills 重放（含费移动加权），任何写口只触发重算；
	// 关：退回"增量加权"的旧算法（仅用于回滚，默认路径永远是重放）。
	// English: pointer bool (absent = on) for replaying the cost basis from fills.
	CostBasisReplay *bool `json:"cost_basis_replay,omitempty"`
	// AutoSell 实盘卖出自动化开关（§GAP1.1，默认开启）：mode=auto 时，止损级建议
	// （止损/清仓类）自动全仓卖出，止盈/减仓保持提醒半自动。signal_id 按日幂等防重。
	// English: auto-sell switch for the real book (default on): in auto mode, stop-loss-class advice
	// closes the position automatically; TP/trim stay reminder-only. Idempotent per day via signal_id.
	// 自动卖出
	AutoSell bool `json:"auto_sell"`
	// SellUnifiedMode §SELLPOINT-UNIFY（2026-09-21）卖出统一裁决灰度开关：
	// shadow（默认）=signalctl 卖出裁决层影子运行，只留痕对照、不改现行展示与执行；
	// on = 卖出建议/自动卖出全部改由裁决层 pass 处置驱动（五路直连拼装退役）。
	// English: §SELLPOINT-UNIFY staged rollout — "shadow" (default) runs the unified sell judge in
	// signalctl for audit comparison only; "on" switches advice + auto-sell to judge-driven disposals.
	// 卖出统一裁决模式
	SellUnifiedMode string `json:"sell_unified_mode,omitempty"`
	// Blacklist §GAP1.7 下单黑名单（纯数字或带后缀代码均可）：命中即拒绝下单。
	// 引擎每轮把 Theme.BlackList 一并同步进来；也可在 qmt 段单独配置。
	// English: §GAP1.7 order blacklist; the engine merges Theme.BlackList in every cycle.
	// 黑名单
	Blacklist []string `json:"blacklist,omitempty"`
	// Advice 持仓处理分析层（实盘持仓）规则参数。
	// 持仓处理分析层规则参数
	Advice QMTAdviceConfig `json:"advice"`
	// Discipline 统一止盈止损纪律（探针+扳机）参数，实盘与模拟盘共用同一套口径。
	// English: unified stop-loss/take-profit discipline (probe+trigger) params, shared with the paper book.
	Discipline DisciplineConfig `json:"discipline,omitempty"`
	// Halted §R4-1 kill-switch（人工紧急停止）：true 时拒绝一切新下单（auto 与手动全路径），
	// 已报未成交委托由撤单闭环/停机清单处理。经 POST /api/qmt/halt 切换并持久化。
	// English: §R4-1 kill switch — when true every new order (auto & manual) is rejected;
	// unfilled tickets are handled by the cancel sweep / close list. Toggled via POST /api/qmt/halt.
	Halted bool `json:"halted"`
	// RemoteLeg §FRIEND-LEG（2026-11-02）：该账号的执行腿是否在**远端机器**上
	// （朋友自己那台机器上的 QMT + 网关，决策机只能经 overlay 链路打过去）。
	// 缺省 false＝今天形态逐字节不变（本机腿）：不产生任何新读数、不喂任何新量规，
	// 现网 config.json / 账号快照里没有 remote_leg 这个键时走的就是这一档。
	// 为什么只做观测位、不碰下单/熔断/健康线：远端腿独有的失效形态是
	// 「它还在往上报成交与持仓（数字看着很新），但指令已经送不到」——本机腿不存在这一族
	// （连不上就等于下不了单，读数与事实同源）。所以要补的是**看得见**，不是新闸门；
	// 观测腿一律不许有停机权限（§OBS-GUARD 同规），也不许写 st.Degrade / /health.ok / 熔断语义。
	// 用裸 bool 而不是 *bool：false 与"没配"在这里是同一个意思（都不产生读数），
	// 分不清反而无害——与 OrderStatePullStaleOn 那种"两端处置方向不同"的键正相反。
	// English: §FRIEND-LEG — marks this account's execution leg as living on a remote machine
	// (the friend's own QMT + gateway, reachable only through the overlay link). Default false keeps
	// today's byte-for-byte behavior (local leg, no new readout at all). Observability only: it never
	// touches order placement, the circuit breaker, or /health.ok, because the remote-specific failure
	// mode is "it keeps reporting fresh fills while instructions no longer arrive".
	// 远端执行腿标记（仅观测）
	RemoteLeg bool `json:"remote_leg,omitempty"`
	// CancelStaleSec §R4-1 未成交自动撤单阈值（秒）：已报超过该秒数仍未成交/未推进状态即自动撤单
	//（0=默认 120；-1=关闭自动撤单，仅保留收盘清单）。
	// English: §R4-1 stale-order auto-cancel threshold in seconds (0 = default 120; -1 disables).
	// SignalGoneCancelSec §SIGNAL-GONE（2026-11-05）：买入挂单的"信号消失即撤"宽限秒数。
	// 0＝关（＝今天的行为，一单都不因消失而撤）；>0＝该单的信号在最后 N 秒内没有再被算出来
	// （以当日动态仓位快照的 at 为活跃度真源，见 controller 的 sweepSignalGoneLocked 注释）
	// 且打分链本轮确实在跑时，撤掉这笔挂单。
	// 为什么用秒而不是"轮数"：轮长是 runtime.scoring_interval_sec 可调的，把轮数写进这里
	// 等于把两个键捆成一个隐式乘积——改一个、动另一个，谁也说不清窗口实际多长。
	// 为什么缺省是关：方向是**少下单**，看着安全，但误判一次就撤掉一笔本来会成交的合规挂单，
	// 而"撤了没重挂"在当日幂等键下不会补回来（§ORDER-STATE-PULL 那条同一意图不重发的纪律）。
	// English: 0 = off (today's behaviour); >0 = grace seconds after which a resting BUY order is
	// cancelled because its signal stopped being recomputed -- seconds, not round counts, because
	// the round length is itself a tunable knob.
	SignalGoneCancelSec int `json:"signal_gone_cancel_sec"`
	// SellSignalGoneCancelSec §SIGNAL-WATCH（2026-12-16）：卖出挂单的"信号消失即撤"宽限秒数。
	// 0＝关（＝今天的行为，卖单不因信号消失被撤）；>0＝该卖出委托的判据超过 N 秒未再被算出即撤。
	// 反转口径见 §1 I-3：卖单方向绝不因多头信号撤（判据线回穿 ⇒ 不再产出 ⇒ 走消失这条腿）。
	SellSignalGoneCancelSec int `json:"sell_signal_gone_cancel_sec"`
	// VWAPRepricePct §BUY-REPRICE（2026-11-05，owner 令「根据 VWAP 动态更新买入价格，
	// 信号消失后就撤下来」）：买入挂单的限价相对**市场 VWAP** 偏离超过该百分比时，撤掉这一笔，
	// 让买入信号按新价重挂。0＝关（＝今天的行为，一笔都不因改价被撤）。
	// 为什么走"撤单 + 同键重放"而不是改委托：QMT/柜台没有改价这条通道，已报出去的单只能撤；
	// 而 §H1-MG 的"零成交已撤同键可重放"本来就在（controller.go 的 existed 分支），
	// 撤掉之后下一轮的同一信号会按当时的价自己补上——不需要再造第二套挂单账。
	// 为什么缺省是关：撤单吃柜台次数额度，且**部成单绝不能撤**（撤的只是未成交部分，
	// 但本地幂等键会连带把已成交那部分的重挂机会一起关掉）；阈值要盘中真实读数才定得准。
	// English: percent deviation of a resting BUY limit from market VWAP that triggers a cancel
	// so the same signal re-places at the current price. 0 = off (today's behaviour); partial
	// fills never reprice.
	VWAPRepricePct float64 `json:"vwap_reprice_pct,omitempty"`
	CancelStaleSec int     `json:"cancel_stale_sec"`
	// CloseSweepAt §R4-1 收盘清单时刻（北京时 HHMM）：到达后对当日全部"已报"未成交委托撤单
	//（0=默认 1452；-1=关闭收盘清单）。
	// English: §R4-1 close-list time (Beijing HHMM) — cancels all unfilled 已报 orders of the day
	// (0 = default 1452; -1 disables).
	CloseSweepAt int `json:"close_sweep_at"`
	// NoCancelWindows §CANCEL-STATE（2026-10-28）禁撤单时段（北京时间，"HH:MM-HH:MM" 逗号分隔）：
	// 开盘集合竞价后段与收盘集合竞价期间交易所不接受撤单，系统不应发起（发起只会被拒）。
	// 空串＝用出厂默认（见 trading.DefaultNoCancelWindows）。**不要**为了"让撤单通过"而清空：
	// 清空后本地会重演 2026-10-28 的 600362 事故（请求受理即标已撤，实际成交丢失）。
	// English: time windows during which cancel requests must not be sent (Beijing time).
	NoCancelWindows string `json:"no_cancel_windows,omitempty"`
	// NoNewOrderWindows §CANCEL-STATE（2026-10-28）禁新挂单时段（北京时间，格式同上）：
	// 集合竞价期间与尾盘收盘清单之后不再产生新委托。空串＝用出厂默认。
	// English: time windows during which new orders must not be placed (Beijing time).
	NoNewOrderWindows string `json:"no_new_order_windows,omitempty"`
	// EnforceT1 §WS-A T+1 可卖量守卫开关：nil=默认开启（A 股 T+1 制度恒真）；显式 false 关闭，
	// 退回券商柜台终裁（当日买入误卖会收到废单回报，不作为本地硬闸）。
	// English: §WS-A T+1 sell-guard switch — nil means enabled by default (A-share T+1 is universal);
	// explicit false disables the local hard gate and falls back to the broker's rejection.
	EnforceT1 *bool `json:"enforce_t1,omitempty"`
	// T1ClampQty §T1-PARTIAL-W5（2026-10-24 owner 裁决 Q7）T+1 可卖量不足时的处置档位：
	// nil/false＝**整单拒**（旧行为，保持默认）；true＝**减量放行**——按可卖量把本单钳到能卖的
	// 那一截真实报出，残量由调用方（自动卖出腿）登记"未卖完"并按次日重试。
	// 为什么要有开关而不是直接改语义：这是资金路径上"拒单 / 部分成交"两种截然不同的处置，
	// 拒绝会让止损挂整天不执行（#3 要收掉的形态），减量则可能把一次完整退出拆成两天。
	// 两种都有正当场景，所以做成可拨的双态并各自留读数，不做单边替换。
	// English: §T1-PARTIAL-W5 — nil/false keeps the legacy whole-order rejection; true clamps the
	// order down to the sellable slice and lets the caller park the remainder for the next session.
	T1ClampQty *bool `json:"t1_clamp_qty,omitempty"`
	// AnchorHard §ANCHOR-FIRST-W3 风险线基准：nil/true＝按**首次买入价锚点**判线；显式 false 才回到摊薄成本。
	// 2026-10-26 §DYN-T（方案 §0 第 10 条）把默认翻成"锚点口径"，理由不是风格：
	// 正 T 买腿走 `addToPositionLocked`（与手动加仓同一条路径，刻意不旁路），一成交就摊薄整仓
	// `CostPrice`；如果风险线继续按摊薄成本算，**一次日内低吸就偷偷把该股的止盈/止损线整体下移**，
	// 等于让 T 腿改写了风控参数。锚点在建仓时冻结、后续一律不改，才是 T 改造能安全落地的前提。
	// 代价如实登记（§1.6a）：加仓后成本低于首买价的持仓，切锚点后**止损线会抬高**（离现价更近），
	// 因此回填必须 dry-run 逐票打印前后触发价、owner 签字后才写盘。
	// English: risk-line basis now defaults to the frozen first-buy anchor; diluted cost would let an
	// intraday buy leg silently move a position's stop/profit lines, which is exactly the defect §0-10 records.
	AnchorHard *bool `json:"anchor_hard,omitempty"`
	// Money §WS-M 资金管理：现金缓冲 + 本地在途冻结动态占用。
	// Money = capital buffer + dynamic local frozen-in-transit accounting (§WS-M).
	Money MoneyMgmtConfig `json:"money,omitempty"`
	// Settle §WS-B 券商交割单三方对账（默认关闭：启用后才拉交割单+告警+可选补记）。
	// English: §WS-B daily three-way settlement reconciliation (off by default; enabling pulls the
	// broker settlement, persists diffs, alerts, and optionally backfills missing fills).
	Settle SettleConfig `json:"settle,omitempty"`
	// RiskGate §WS-C 风控闸口参数（零值=全部关闭，保持现状行为；开启的闸命中即拒单+记录+告警）。
	// English: §WS-C risk-gate params (zero-value = all off, legacy behavior; an enabled gate that
	// trips rejects the order, records a hit and alerts).
	RiskGate RiskGateConfig `json:"risk_gate,omitempty"`
	// AutoRiskCaution §MARKET_RISK_GATE P4 auto-buy 谨慎层第二道闸（裁决④：默认关闭，需影子验证后开启）。
	// 开启后 auto 模式对做多买入叠加风险档处置：Red 当日拒开新仓、Yellow 按仓位档缩放买入金额。
	// 与信号侧风险档（P3，默认开）独立——这里是"真金白银下单层"，保守默认关。
	// English: P4 auto-buy caution layer (ruling ④: default OFF until shadow-validated). When on, auto mode
	// adds tier handling to real buy orders — reject new opens on Red, scale buy amount on Yellow. Independent
	// of the signal-side tier (P3, default on): this is the money path, so it stays conservative by default.
	// 自动买谨慎层开关
	AutoRiskCaution *bool `json:"auto_risk_caution,omitempty"`
	// StrategyAllocs 每战法每日资金分配（元）：键=**规范战法 ID**（内置五件套 dragon /
	// double_bump / n_shape / dragon_return / momentum，与战法库已启用规则的 fac_*/pat_* ID），
	// 值=该战法单日可花费的最高预算额。未配置或 =0 时不限制该战法。
	// Σallocs 不需要等于任何总额——总预算仍由 DailyBudgetAmount 控制；
	// StrategyAllocs 只是"切蛋糕"：每个战法单独封顶，超出「当日该战法已成交 + 在途冻结 + 本次」即拒绝。
	//
	// §STRATEGY-FIX（2026-10-06 波 1）铲掉两条与实现不符的口径：
	//   - 旧注释写「键=战法 ID / 战法名」并列出「匹配顺序：先按 StrategyID，回退到显示名」——
	//     显示名那一支**从来就不是一条可用路径**：写入侧按 knownStrategyIDSet 白名单校验，
	//     非规范 ID 的键（含任何中文显示名）直接 400，配置里存不出来；而匹配侧拿显示名去查
	//     规范键的表必然恒不命中。两支合起来的实际效果是「五个内置战法的日预算恒不触发」，
	//     而这条注释是该错误口径的出处之一（幻觉注释族）。
	//   - 现取键单点：signalctl.StrategyKeyOf（规范 ID → 库规则 ID → 显示名**归一映射**到规范键），
	//     与买入幂等键、实盘准入探针同源（§C6 约定的第三处收编）。
	//     "显示名"仍可作为订单字段出现，但它只作为**映射输入**，不再作为存储键。
	// 与 StrategyAmounts 正交：后者管"每次买多少"，前者管"今天这个战法最多能花多少"。
	// English: per-strategy daily budget allocation in yuan; key = the CANONICAL strategy id (five
	// built-ins plus enabled fac_*/pat_* library rules), value = that strategy's max spend for the
	// day. Missing or zero means no cap. The old "id or display name" wording was wrong twice over:
	// the write path rejects non-canonical keys with a 400, so a display name can never be stored,
	// while the match path looked the display name up in the canonical table — which together made
	// the gate silently inert for all five built-in strategies. Lookup now derives from
	// signalctl.StrategyKeyOf, the same single source as the buy idempotency key and the admission probe.
	StrategyAllocs map[string]float64 `json:"strategy_allocs,omitempty"`
	// YellowPosScale Yellow 档买入金额缩放系数（默认 0.35，对齐状态机 range 档；0=用默认）。
	// 实际系数优先取状态机 MaxPosPct（>0 时），否则回退本值。
	// YellowPosScale buy-amount scale on Yellow (default 0.35, aligned with the range tier; the live
	// state-machine MaxPosPct takes precedence when >0).
	// Yellow 档降额系数
	YellowPosScale float64 `json:"yellow_pos_scale,omitempty"`
	// MaxBuyQueueRestoreAgeSec §503 异步买单队列重启恢复最大陈旧秒数：缺省 0=禁止恢复，
	// 显式 >0 才允许同日恢复（跨日一律丢弃，绝不跨日自动发）。
	MaxBuyQueueRestoreAgeSec int `json:"max_buy_queue_restore_age_sec"`
}

// OrderStatePullCloseMissingOn §ORDER-STATE-PULL 阶段二是否生效：未配置（nil）=生效
// （2026-10-30 owner 裁决默认开）。为什么用 *bool：裸 bool 的 false 分不清"没配"与
// "显式关掉"，那样默认值就成了永远关不掉/永远打不开的一端。
func (q QMTConfig) OrderStatePullCloseMissingOn() bool {
	if q.OrderStatePullCloseMissing == nil {
		return true
	}
	return *q.OrderStatePullCloseMissing
}

// OrderStatePullStaleOn 跨交易日在途行的拉取收敛是否生效。
// 未配置（nil）＝**不生效**＝今天行为：这条腿放额度，缺省必须保守（与阶段二缺省开相反，
// 因为阶段二只收当日、这里要收历史日，证据链更长一档）。显式 true 才开。
func (q QMTConfig) OrderStatePullStaleOn() bool {
	return q.OrderStatePullStale != nil && *q.OrderStatePullStale
}

// AutoCautionOn P4 自动买谨慎层是否启用（nil 默认 false=保守关闭，需显式开启）。
// English: whether the P4 auto-buy caution layer is on (nil = false, conservative; must be enabled explicitly).
func (q QMTConfig) AutoCautionOn() bool { return q.AutoRiskCaution != nil && *q.AutoRiskCaution }

// RemoteLegOn §FRIEND-LEG（2026-11-02）该账号的执行腿是否在远端机器上（朋友自己的 QMT+网关）。
// 缺省 false＝今天形态（本机腿，不产生任何新读数）：本函数只是**读数的分档入口**，
// 消费点唯一（trading.Controller.FriendLegState），不参与下单、熔断或健康线判定——
// 观测腿不许有停机权限（§OBS-GUARD 同规）。
// English: §FRIEND-LEG — whether this account's execution leg sits on a remote machine; false keeps
// today's local-leg behavior with no new readout. Consumed only by FriendLegState (observability),
// never by the order/breaker paths.
func (q QMTConfig) RemoteLegOn() bool { return q.RemoteLeg }

// VWAPPremiumShadowOn §C2 VWAP 硬过滤是否仍处影子期（nil/true=只记录）。
// English: §C2 whether the VWAP premium hard filter is shadow-only (nil/true = record only).
func (q QMTConfig) VWAPPremiumShadowOn() bool {
	return q.MaxSignalVWAPPremiumShadow == nil || *q.MaxSignalVWAPPremiumShadow
}

// AutoSellAllSourcesOn §B7 是否放开战法自带来源的止盈/减仓自动执行（nil/false=旧行为）。
// English: §B7 whether strategy-native TP/trim sources may auto-execute (nil/false = legacy).
func (q QMTConfig) AutoSellAllSourcesOn() bool {
	return q.AutoSellAllSources != nil && *q.AutoSellAllSources
}

// YellowScale Yellow 档降额系数（默认 0.35）。
func (q QMTConfig) YellowScale() float64 {
	if q.YellowPosScale <= 0 || q.YellowPosScale > 1 {
		return 0.35
	}
	return q.YellowPosScale
}

// RiskGateConfig §WS-C 机构级风控闸口参数。零值 = 闸全部关闭（现状行为不变，可随时开启、可回滚）。
// 唯一例外（owner 裁决 2026-09-26）：LimitDownBlockSell 跌停追卖闸为常开默认（nil=开，显式 false 关）。
// 目标补齐：日内已实现亏损熔断、单票市值集中度、涨停/跌停不可追单、行情新鲜度硬闸——
// 全部经 RiskGate.CheckLiveOrder 单一权威入口消费，命中即拒单并记录 risk_gates 命中计数。
// English: §WS-C institutional risk-gate params. Zero-value = all gates off (legacy behavior; each
// gate can be enabled independently and reverted). Sole exception (owner ruling 2026-09-26): the
// limit-down sell-chase gate is on by default (nil = on, explicit false = off). Covers: intraday
// realized-loss circuit breaker, single-stock value concentration, limit-up/down chase blocking,
// and quote-staleness hard gate — all consumed by the single authoritative RiskGate.CheckLiveOrder
// entry point, recording hits.
type RiskGateConfig struct {
	// DayLossLimitPct 日内已实现亏损熔断阈值（%）：0=关（默认）。
	// 已实现亏损 = Σ今日卖出成交(fill价−成本)×数量；达到阈值 → 熔断当日新买入（卖出/清仓放行）+ P1 告警。
	// English: intraday realized-loss circuit breaker threshold (%). 0 = off (default). Realized loss =
	// Σ today's sell fills (fillPrice − cost)×qty; at threshold the day's new buys are circuit-broken
	// (sells/liquidation stay open) with a P1 alert.
	DayLossLimitPct float64 `json:"day_loss_limit_pct"`
	// SectorValuePct §C1 行业敞口上限（%）：买入后目标行业预计市值/总资产超阈值 → 拒新买。
	// 0=关（默认）。未知行业/总资产不可得 → fail-open（弃权，不误拦）。
	// English: §C1 sector exposure cap (%) — projected sector market value / total assets; 0 = off.
	// Unknown industry or unavailable total assets fail open.
	SectorValuePct float64 `json:"sector_value_pct"`
	// SectorValueShadow §C1 行业敞口影子模式（nil/true=默认影子）：命中仅 risk_gates 留痕并放行；
	// 显式 false 才硬拒。与 cross_check_shadow 同款灰度约定。
	SectorValueShadow *bool `json:"sector_value_shadow,omitempty"`
	// ConceptValuePct §C1-V2 概念敞口上限（%）：0=关（默认）。一只股票多概念时取命中的
	// **最大敞口概念**检查，不做重叠求和；概念未知/覆盖率不足/数据过期 → 弃权。
	// English: §C1-V2 concept exposure cap (%); 0 = off. Multi-concept stocks are checked against
	// the single largest exposure (no overlap sum); unknown/low-coverage/stale data abstains.
	ConceptValuePct float64 `json:"concept_value_pct"`
	// ConceptValueShadow §C1-V2 概念敞口影子模式（nil/true=默认影子）。
	ConceptValueShadow *bool `json:"concept_value_shadow,omitempty"`
	// RiskPerTradePct §C3 单笔交易风险预算（% 账户权益）：0=关（默认）。
	// 股数 = equity × risk_pct/100 / (ATR × ATRStopMult)，再与金额股数取 min；ATR/权益缺失弃权。
	// English: §C3 per-trade risk budget (% of equity); 0 = off. Qty is capped by
	// equity×pct/(ATR×stopMult) and min()'d with the amount-derived qty; missing inputs abstain.
	RiskPerTradePct float64 `json:"risk_per_trade_pct"`
	// RiskBudgetShadow §C3 影子模式（nil/true=默认影子）：只记录“原本会缩到多少”，不改 qty；
	// 显式 false 才真正收紧股数。
	RiskBudgetShadow *bool `json:"risk_budget_shadow,omitempty"`
	// SingleStockValuePct 单票市值/总资产 集中度上限（%）：0=关（默认）。
	// 买入后该股预计市值（持仓+本单）/ 总资产（可用现金+持仓市值）超过阈值 → 拒新买。
	// English: single-stock market value / total assets concentration cap (%). 0 = off (default).
	// If the projected value of the stock after this buy (held + this order) over total assets
	// (available cash + held value) exceeds the cap, the buy is rejected.
	SingleStockValuePct float64 `json:"single_stock_value_pct"`
	// StaleQuoteMs 行情新鲜度硬闸（毫秒）：0=关（默认）。下单时快照陈旧度超过该值 → 拒单 + 告警
	// （原 fetcher 只打日志不拦单）。
	// English: quote-staleness hard gate (ms). 0 = off (default). If the snapshot staleness at order
	// time exceeds this, the order is rejected + alerted (the fetcher used to only log).
	StaleQuoteMs int64 `json:"stale_quote_ms"`
	// LimitUpBlockBuy 涨停不可追买（默认关）：买入参考价 ≥ 昨收×(1+板感知涨停%) → 拒单。
	// English: block chasing a limit-up buy (default off): buy reference price ≥ prevClose×(1+board
	// limit-up%) → reject.
	LimitUpBlockBuy bool `json:"limit_up_block_buy"`
	// LimitDownBlockSell 跌停不可追卖：**常开**（owner 裁决 2026-09-26「跌停追卖闸是否常开：是」）。
	// 语义与 EnforceT1 同款 *bool：nil（未配置）→ 默认开；显式 false 才关闭。判定：卖出参考价
	// ≤ 昨收×(1−板感知涨停%) → 拒单（防在跌停板上割肉追卖）。注意 fail-open 语义不变：
	// 无昨收（PrevClose≤0）时仍跳过交由柜台判定——所以打分链路必须注入昨收（见
	// scoring_loop 的 PrevClose 腿），否则本闸形同虚设。
	// English: block chasing a limit-down sell — ON by default (owner ruling 2026-09-26). Same *bool
	// convention as EnforceT1: unset = on, explicit false opts out. Fail-open on unknown prevClose
	// is unchanged, so the scoring loop must carry PrevClose for this gate to have teeth.
	LimitDownBlockSell *bool `json:"limit_down_block_sell,omitempty"`
	// MaxOrderAmount 单笔委托金额绝对帽（元，默认 0=关）：本单金额（qty×参考价，缺省回退）
	// 超过该值 → 拒一切新委托（买卖双向）。定位：手动下单入口（/api/positions/execute）不设
	// sizing 通道天然限额，胖手误（多打一个 0）唯一封顶手段；自动单同享此帽做双保险。
	// English: absolute per-order amount cap (0 = off). Rejects any new order whose amount
	// (qty × ref price) exceeds it — the only hard ceiling on the manual entry point.
	MaxOrderAmount float64 `json:"max_order_amount"`
	// CrossCheckPct §XCHECK 2026-09-22 C批：价格复核闸阈值（%），0=关（默认）。
	// 委托参考价与独立复核源价（DataCoordinator.CrossCheckPrice，多源行情链独立于本单快照）
	// 的偏离上限：|参考价−复核价|/复核价×100 超过该值即命中。为什么要这道闸：既有闸只判
	// 「快照陈旧度」，判不了「两源同刻价差」（单源脏数据/除权错位价），复核闸补上这一维。
	// 注意执行位点：本闸在 controller orderMu 锁内同步调一次行情 HTTP（GetRealtimeQuote 自带
	// 超时链），低频可接受（下单本身即低频动作，一次秒级超时远小于锁内其它 DB 往返的累计耗时）。
	// 影子期语义见 CrossCheckShadow：默认影子=命中仅 risk_gates 留痕放行，正式化后才拒单。
	// English: §XCHECK price cross-check threshold in % (0 = off, default). Deviation cap between
	// the order reference price and an independent quote source; runs synchronously inside the
	// controller orderMu lock as one HTTP call with its own timeout — acceptable at order frequency.
	CrossCheckPct float64 `json:"cross_check_pct"`
	// CrossCheckShadow §XCHECK 2026-09-22 C批：价格复核闸影子模式（nil/true=默认影子）：
	// 命中仅写 risk_gates 留痕（原因带 [shadow] 前缀）并放行，供 owner 观察误拦率；
	// 置 false 切正式——命中即拒单+高优告警。仿 SignalCtlConfig.ShadowBlacklist 惯例：
	// 新行为先影子验证再硬拦，零配置永不改变现有下单行为，可随时回滚。
	// English: nil/true = cross-check hits are recorded ([shadow]-prefixed) but not enforced;
	// explicit false turns the gate into a hard reject. Mirrors the shadow_blacklist convention.
	CrossCheckShadow *bool `json:"cross_check_shadow,omitempty"`
	// SettleDiffAutoHalt 对账差异联动停单开关（§OPS-MATURITY ④，指针位：缺省 nil＝关）。
	// **方向刻意是"只告警不停单"**：对账差异常见成因是交割单未同步/券商日终未结，并非真账错；
	// 收盘后自动停单容易误伤次日开盘，真要停必须显式 true（与"观测腿不许有停机权限"一致）。
	// English: settlement-diff auto-halt switch (§OPS-MATURITY ④). Pointer, default nil = OFF: a diff
	// often means "broker day-close not finished yet", so auto-halting must be explicitly opted in.
	SettleDiffAutoHalt *bool `json:"settle_diff_auto_halt,omitempty"`
	// SettleDiffCashTolYuan 现金差容忍阈值（元）：|CashDiff| 超过该值即算"实质差异"。
	// **0/负值＝严格（任何现金差都算）**，不是"关掉这一维"——这是 0 值语义的例外，已登记
	// docs/TRADING_LOGIC_BUSINESS_20261210.md §10.1。缺省 0 时因自动停单缺省关，实际不会误停。
	// English: cash-diff tolerance in yuan. 0/negative means STRICT (any cash diff counts), not
	// "dimension off" — a zero-value exception registered in §10.1.
	SettleDiffCashTolYuan float64 `json:"settle_diff_cash_tol_yuan"`
	// SettleDiffMinMismatch 行级不符容忍条数：Missing+Extra+Mismatch 合计超过该值即算实质差异。
	// **0＝严格（任何一条不符都算）**，同样不是"关"，与上面同一条例外登记。
	// English: row-level mismatch tolerance. 0 means STRICT (every mismatch counts) — same exception.
	SettleDiffMinMismatch int `json:"settle_diff_min_mismatch"`
	// SettleFeeDiffHaltAbsYuan §501 纯费用差联动停单阈值（元，绝对差）：缺省 0=只告警不停单，
	// 显式 >0 时 |FeeDiff| 超过该值才把纯费用差纳入自动停单判据（告警始终照发）。
	// English: §501 fee-only diff halt threshold in yuan; 0 (default) = alert-only, >0 enables halt.
	SettleFeeDiffHaltAbsYuan float64 `json:"settle_fee_diff_halt_abs_yuan"`
}

// SettleDiffAutoHaltEnabled §OPS-MATURITY ④：只有显式 true 才启用对账差异联动停单；
// nil（未配置）/false 均维持"只告警"（与 CrossCheckEnforce 相反的指针默认方向，理由见字段注释）。
// English: only an explicit true enables settle-diff auto-halt; unset/false keep alert-only.
func (r RiskGateConfig) SettleDiffAutoHaltEnabled() bool {
	return r.SettleDiffAutoHalt != nil && *r.SettleDiffAutoHalt
}

// SettleDiffCashTol 返回现金差容忍阈值的"生效值"：<=0 收敛为 0（严格），与 §10.1 例外一致。
// English: effective cash-diff tolerance; <=0 collapses to 0 (strict) per the §10.1 exception.
func (r RiskGateConfig) SettleDiffCashTol() float64 {
	if r.SettleDiffCashTolYuan > 0 {
		return r.SettleDiffCashTolYuan
	}
	return 0
}

// SettleDiffMinMismatchOf 返回行级不符容忍条数的"生效值"：负值收敛为 0（严格）。
// English: effective row-level mismatch tolerance; negative collapses to 0 (strict).
func (r RiskGateConfig) SettleDiffMinMismatchOf() int {
	if r.SettleDiffMinMismatch > 0 {
		return r.SettleDiffMinMismatch
	}
	return 0
}

// SettleFeeDiffHaltAbs §501 返回纯费用差联动停单阈值的"生效值"：<=0 收敛为 0＝不联动（仅告警）。
// English: effective fee-only diff halt threshold; <=0 collapses to 0 (alert-only).
func (r RiskGateConfig) SettleFeeDiffHaltAbs() float64 {
	if r.SettleFeeDiffHaltAbsYuan > 0 {
		return r.SettleFeeDiffHaltAbsYuan
	}
	return 0
}

// CrossCheckEnforce §XCHECK 价格复核闸是否已切正式（拒单）模式：仅显式 false 时为 true；
// nil/true 均维持影子（命中留痕放行）。判定姿势与 ShadowBlacklist 同款。
// English: reports whether the cross-check gate has left shadow mode and hard-rejects — only an
// explicit cross_check_shadow=false enforces; unset/true keep record-and-pass behavior.
func (r RiskGateConfig) CrossCheckEnforce() bool {
	return r.CrossCheckShadow != nil && !*r.CrossCheckShadow
}

// SectorValueShadowOn §C1 行业敞口是否仍处影子期：nil/true = 影子（留痕放行），显式 false = 硬拒。
// English: §C1 sector gate shadow switch — nil/true means record-and-pass; explicit false enforces.
func (r RiskGateConfig) SectorValueShadowOn() bool {
	return r.SectorValueShadow == nil || *r.SectorValueShadow
}

// RiskBudgetShadowOn §C3 ATR 风险预算是否仍处影子期：nil/true=只记录，显式 false=真收紧。
// English: §C3 risk-budget shadow switch — nil/true records only; explicit false enforces.
func (r RiskGateConfig) RiskBudgetShadowOn() bool {
	return r.RiskBudgetShadow == nil || *r.RiskBudgetShadow
}

// ConceptValueShadowOn §C1-V2 概念敞口影子开关（nil/true=影子）。
// English: §C1-V2 concept exposure shadow switch (nil/true = shadow).
func (r RiskGateConfig) ConceptValueShadowOn() bool {
	return r.ConceptValueShadow == nil || *r.ConceptValueShadow
}

// LimitDownBlockSellEnabled §A5-常开（owner 裁决 2026-09-26）返回跌停追卖拒单闸是否生效：
// nil（未配置）→ true 常开；显式布尔按值。判定姿势与 EnforceT1Enabled 同款。
// English: reports whether the limit-down sell-chase block is active — unset defaults to true
// (always-on per owner ruling 2026-09-26); an explicit bool wins. Same convention as EnforceT1.
func (r RiskGateConfig) LimitDownBlockSellEnabled() bool {
	if r.LimitDownBlockSell == nil {
		return true
	}
	return *r.LimitDownBlockSell
}

// AnyEnabled 是否开启了至少一道 RiskGate（供 UI/健康展示与短路）。
// 注意：跌停追卖闸自 §A5-常开起默认生效，故零值配置下 AnyEnabled 恒为 true——
// 该值只表示"至少一道闸开"，不再等价于"全部闸关"。
//
// §GATES-COVERAGE（2026-11-01）：**RiskPerTradePct 已从这里移除**。它是 engine.go:2308 的
// **仓位算法参数**（按 ATR 风险预算缩减股数），不是 checks 链里的拒单闸；留在 AnyEnabled 里
// 会让"只配了单笔风险预算、一道闸都没开"被误报成"至少一道闸开着"。
// English: AnyEnabled reports whether at least one risk gate is enabled. Since §A5-always-on the
// limit-down gate defaults to on, so zero config now reports true — the flag means "at least one
// gate active", no longer "all gates off". §GATES-COVERAGE: RiskPerTradePct was removed — it is a
// position-sizing input (engine.go:2308), not a rejecting gate in the checks chain.
func (r RiskGateConfig) AnyEnabled() bool {
	return r.DayLossLimitPct > 0 || r.SingleStockValuePct > 0 || r.StaleQuoteMs > 0 ||
		r.LimitUpBlockBuy || r.LimitDownBlockSellEnabled() || r.MaxOrderAmount > 0 ||
		r.CrossCheckPct > 0 || r.SectorValuePct > 0 || r.ConceptValuePct > 0
}

// defaultOffGateEntries §0926E2E-4B（2026-09-26 全量评价批，裁决=选项B）：八道"出厂默认关"
// 风控闸的键名与判定闭包（键名与 /api/risk/gates 的 switches 口径逐一对齐，前端按键取中文名）。
// 跌停追卖闸不列入默认关组——§A5-常开起其未配置即生效，"没配置"≠"没防守"。
//
// §GATES-COVERAGE（2026-11-01）：原表只有六道，**漏了行业敞口与概念敞口**——这两道在
// internal/risk/gate.go 的 checks 链里同样是"零值即 return ""（不评估）"（:696 / :759），
// 与六道同族，却没进健康信号。后果：owner 只配了 max_order_amount 时，界面亮 5 道黄条，
// 实际裸奔 7 道——**裸奔程度被低报 2 道**。现补齐为八道。
// English: the eight factory-default-closed gates. §GATES-COVERAGE adds sector/concept exposure,
// which were gated by the same "zero means skip" rule (gate.go:696/:759) but missing from the
// health signal — under-reporting the unguarded surface by two.
var defaultOffGateEntries = []struct {
	Key    string
	Closed func(r RiskGateConfig) bool
}{
	{"day_loss", func(r RiskGateConfig) bool { return r.DayLossLimitPct <= 0 }},
	{"concentration", func(r RiskGateConfig) bool { return r.SingleStockValuePct <= 0 }},
	{"stale_quote", func(r RiskGateConfig) bool { return r.StaleQuoteMs <= 0 }},
	{"limit_up_block_buy", func(r RiskGateConfig) bool { return !r.LimitUpBlockBuy }},
	{"max_order_amount", func(r RiskGateConfig) bool { return r.MaxOrderAmount <= 0 }},
	{"cross_check", func(r RiskGateConfig) bool { return r.CrossCheckPct <= 0 }},
	// §GATES-COVERAGE 新增两道：与 gate.go 的 checkSectorExposure / checkConceptExposure 同判据。
	{"sector_exposure", func(r RiskGateConfig) bool { return r.SectorValuePct <= 0 }},
	{"concept_exposure", func(r RiskGateConfig) bool { return r.ConceptValuePct <= 0 }},
}

// DisabledGates 返回当前**关闭**的风控闸键名（默认关六闸按现值判定；跌停追卖闸仅在显式
// 配 false 时计入——未配置=常开不算关）。供 /api/risk/gates 数据面与"缺配置"告警卡消费。
// English: lists currently-closed risk-gate keys; the limit-down gate only appears when explicitly
// disabled (unset means always-on per §A5).
func (r RiskGateConfig) DisabledGates() []string {
	out := []string{}
	for _, e := range defaultOffGateEntries {
		if e.Closed(r) {
			out = append(out, e.Key)
		}
	}
	if !r.LimitDownBlockSellEnabled() {
		out = append(out, "limit_down_block_sell")
	}
	return out
}

// GatesConfigUnset 六道默认关闸是否**全部仍处默认关**（= 该账号一条都没配过风控闸）。
// §0926E2E-4B 的健康度信号：保持"默认关"出厂语义不动（开闸会在存量账号上产生新拒单，
// 风险>收益，owner 裁决），但把"裸奔"状态从无人可见变成一屏告警——前端据此亮黄条，
// 开闸建议见 docs/RUNBOOK_QMT_DAILY.md §4.3。
// English: true when all six default-closed gates are still closed — the account never configured
// any of them. Kept default-closed by owner ruling; surfaced as a UI health warning instead.
func (r RiskGateConfig) GatesConfigUnset() bool {
	for _, e := range defaultOffGateEntries {
		if !e.Closed(r) {
			return false
		}
	}
	return true
}

// SettleConfig §WS-B 交割单三方对账参数。
// English: §WS-B settlement params.
type SettleConfig struct {
	// Enabled 启用每日盘后交割单对账（默认 false）。
	Enabled bool `json:"enabled"`
	// Mode report_only=只出差异+告警（默认）；sync_fills=同时补记券商有本地无的成交。
	Mode string `json:"mode"`
	// At 每日对账时刻（北京时 HHMM，默认 1530）。
	At int `json:"at"`
}

// MoneyMgmtConfig §WS-M 资金管理参数（默认零值=现状行为：无缓冲、无本地冻结叠加）。
// 目标：①可配置"最低保留现金"（防把可用打到 0 满仓）；②在券商口径不可信时，
// 用本地账本（已报未成交买单）显式计冻结，防止并发多信号超买；③明确不双扣——
// 券商口径新鲜时信任其侧冻结，本地冻结仅在券商口径过期/缺失分支生效。
// English: §WS-M money-management params (zero-value = legacy behavior). Adds an optional cash
// reserve and, when broker cash is stale/missing, an explicit local frozen-in-transit deduction
// (never double-counts — the broker's own freeze is trusted while its report is fresh).
type MoneyMgmtConfig struct {
	// CashReserveRatio 保留现金比例（0~1）：可下单资金 = 可用 × (1−ratio)。0=无缓冲（现状）。
	// English: fraction of available cash held as a reserve (0~1). 0 = no buffer (legacy).
	CashReserveRatio float64 `json:"cash_reserve_ratio"`
	// MinReserveAmount 最低保留现金绝对值（元）：生效值取 max(ratio×可用, MinReserveAmount)。
	// English: absolute floor for the cash reserve (yuan); effective reserve = max(ratio, min).
	MinReserveAmount float64 `json:"min_reserve_amount"`
	// TrustBrokerFreeze 券商口径新鲜（≤10min）时信任其侧已含冻结，不再叠加本地在途冻结。
	// 默认 true（避免双扣）；false 时始终叠加本地冻结（更保守）。
	// English: when the broker cash snapshot is fresh, trust that it already nets its own freeze and
	// skip the local frozen-in-transit deduction. Default true (no double count); false always deducts.
	TrustBrokerFreeze *bool `json:"trust_broker_freeze,omitempty"`
}

// TrustBrokerFreezeEnabled §WS-M：是否信任券商侧冻结（nil 默认 true）。
// English: reports whether the broker-side freeze is trusted; unset defaults to true.
func (m MoneyMgmtConfig) TrustBrokerFreezeEnabled() bool {
	if m.TrustBrokerFreeze == nil {
		return true
	}
	return *m.TrustBrokerFreeze
}

// EffectiveReserve 计算生效保留额：max(可用×ratio, MinReserveAmount)。
// English: effective reserve = max(available×ratio, MinReserveAmount).
func (m MoneyMgmtConfig) EffectiveReserve(available float64) float64 {
	r := m.CashReserveRatio
	if r > 1 {
		r = 1
	}
	if r < 0 {
		r = 0
	}
	byRatio := available * r
	if m.MinReserveAmount > byRatio {
		return m.MinReserveAmount
	}
	return byRatio
}

// CostBasisReplayOn §COST-BASIS（2026-12-04）成本是否由 fills 重放（缺省开）。
// 指针位语义与行情四键同族：缺键=开，显式 false 才回到旧的增量加权算法（回滚出口）。
func (c QMTConfig) CostBasisReplayOn() bool { return c.CostBasisReplay == nil || *c.CostBasisReplay }

// EnforceT1Enabled §WS-A 返回 T+1 守卫是否生效：nil（未配置）→ true（默认开）；显式布尔按值。
// English: §WS-A reports whether the T+1 sell guard is active; unset defaults to true.
func (c QMTConfig) EnforceT1Enabled() bool {
	if c.EnforceT1 == nil {
		return true
	}
	return *c.EnforceT1
}

// T1ClampEnabled §T1-PARTIAL-W5 返回 T+1 可卖量不足时是否减量放行：nil/显式 false → false（整单拒，
// 旧行为）；只有显式 true 才减量。方向与 EnforceT1Enabled 相反——那条是"制度恒真所以默认开"，
// 这条是"两种处置都正当所以默认保守（不改变既有行为）"，要开必须显式表态。
// English: §T1-PARTIAL-W5 — clamps only when explicitly enabled; unset/false keeps the legacy
// whole-order rejection (opposite default of EnforceT1Enabled on purpose: this changes the money path).
func (c QMTConfig) T1ClampEnabled() bool {
	return c.T1ClampQty != nil && *c.T1ClampQty
}

// AnchorHardEnabled 风险线基准：**nil 视为已切硬**（按首买价锚点判线），显式 false 才回摊薄成本。
// 默认方向在 2026-10-26 §DYN-T 翻转（方案 §0 第 10 条：T 腿摊薄成本会偷偷移动止盈止损线）；
// 显式 false 保留为回滚位——回填或判线出问题时，配置改一项即可退回旧口径，不必回退代码。
// English: nil now means the anchor basis is on; an explicit false is the documented rollback switch.
func (c QMTConfig) AnchorHardEnabled() bool {
	return c.AnchorHard == nil || *c.AnchorHard
}

// DisciplineConfig 统一止盈止损纪律参数（探针5s扫描 + 扳机确认窗）。
// 判定线全部相对买入价：止损-7（最后一道）/ 固定止盈关闭 / 移动止盈=最高价-7 · 回撤 7 /
// 深破关闭（2026-12-10 §CLOUD-BOX-UNIFY ITEM-8 起出厂 0，不再有 −14% 那一档）。
// 触发后进入固定观察窗（不滚动）：窗内持续有同向信号→跟随；窗结算仍无信号→离场。
// 实盘与模拟盘统一严格执行；战法自带止盈止损降级为触发通知。
type DisciplineConfig struct {
	// 止损线（%）：浮亏达此值触发止损判定（默认 7，2026-12-01 由 6 改档）。
	// §STOP-LADDER（owner 2026-11-20 裁决）：本档是**清仓线**——窗结算无条件全平，
	// 做多信号不得延持；减仓档见 ReducePct（默认 4）。
	StopLossPct float64 `json:"stop_loss_pct"`
	// ReducePct 减仓线（%）：浮亏达此值先减半仓（默认 4，2026-12-01 由 3 改档）。
	// §STOP-LADDER（owner 2026-11-20 裁决；2026-12-01 改档为「4 个点减仓、7 个点清仓」）：
	// 做多信号可压过**减仓**、
	// 不压过清仓）：本档是阶梯的第一级，窗结算时若仍有新鲜做多信号则延持（信号强度压过减仓），
	// 无信号才半平。必须严格轻于 StopLossPct——两线冲突（ReducePct ≥ StopLossPct）时本档不成立，
	// 只走清仓线，宁可不清也不乱清。0 或缺键＝出厂默认 4（存量纪律快照没有该键，必须兜默认）。
	// English: the trim step of the stop ladder (owner ruling 2026-11-20, retuned 2026-12-01:
	// trim at 4%, clear at 7%; a bull signal may override the trim but never the clear). Must be
	// strictly lighter than StopLossPct — a conflicting pair disables this step entirely. Zero
	// falls back to 4 because legacy per-account discipline snapshots lack the key.
	ReducePct float64 `json:"reduce_pct"`
	// 止盈线（%）：盈利达此值触发止盈判定（默认 15）
	TakeProfitPct float64 `json:"take_profit_pct"`
	// 移动止盈最大回撤（%）：突破止盈线后，按最高价-此值动态上移止盈点（默认 7，2026-12-01 由 6 改档）
	MaxPullbackPct float64 `json:"max_pullback_pct"`
	// 深破倍数：浮亏达 止损线×此倍数 触发深破判定，同样走观察窗确认。
	// §CLOUD-BOX-UNIFY ITEM-8（owner 2026-12-10）：**出厂 0＝关闭**。0/缺键一律读成
	// 「这条线不存在」，判线处用 `dm > 0` 前置断掉整条腿；**绝不**再回落 2——回落会让
	// 「写 0 想取消」变成「还是 −14%」。−7% 清仓线已是最后一道保护。
	DeepStopMult float64 `json:"deep_stop_mult"`
	// ClearRetracePct 尾随清仓线（%）：峰值武装后自峰值回撤达此值 → 整仓清仓（默认 7）。
	// 与 MaxPullbackPct 的区别：移动止盈**要求已有浮盈**，尾随清仓不要求——跌破成本后
	// 它仍是唯一还在的保护腿（2026-12-08 000995 跌停时"一张牌都没有"就是缺这一条）。
	// 0 或缺键＝出厂默认 7（存量纪律快照没有该键）。
	ClearRetracePct float64 `json:"clear_retrace_pct"`
	// PeakArmPct 峰值武装（%）：最高价必须先达到 成本×(1+此值) 才允许尾随清仓成立
	// （默认 3）。没有它，新建仓的一次小回撤就会触发清仓。
	PeakArmPct float64 `json:"peak_arm_pct"`
	// CostGateEnabled 止盈成本闸：止盈线在"现价 ≤ 成本×(1+费用缓冲)"时不成立
	// （默认 true）。只约束**止盈**，不约束清仓/减仓/止损——保护腿必须走得掉。
	CostGateEnabled *bool `json:"cost_gate_enabled"`
	// 低置信买入确认（分钟）：置信度<高置信阈值的买入信号需持续存在该时长才下单（默认 5）
	BuyConfirmMin int `json:"buy_confirm_min"`
	// 高置信买入观察（秒）：置信度≥高置信阈值的买入信号至少观察该秒数才下单（默认 30）
	BuyConfirmHighSec int `json:"buy_confirm_high_sec"`
	// 止损/止盈结算窗（分钟）：首触判定线锁死一个固定窗口，结算仍无信号即离场（默认 15）
	ExitConfirmMin int `json:"exit_confirm_min"`
	// 移动止盈洗盘过滤窗（分钟）：移动止盈用更长窗过滤主升浪中的回撤洗盘（默认 45，30-60 可选）
	TrailConfirmMin int `json:"trail_confirm_min"`
	// 探针频率（秒）：实时快照扫描间隔（默认 5）
	ProbeSec int `json:"probe_sec"`
	// 高置信度阈值（百分数）：≥此值视为高置信买入（默认 85）
	HighConfThreshold float64 `json:"high_conf_threshold"`
	// SellSignalMaxAgeSec §SELLPOINT-UNIFY 边界⑥（延持信号必须新鲜）：卖出观察窗内用做多
	// SignalActive 判定延持时，信号产出时刻超过该秒数即按"无信号"处理（默认 300=一个打分周期，
	// 防 5s 探针读到陈旧缓存信号导致该离场不退）。
	// English: §unify boundary ⑥ — a bull signal older than this many seconds (default 300, one scoring
	// cycle) counts as absent when the sell window decides whether to extend the hold.
	// 卖出延持信号新鲜度上限秒数
	SellSignalMaxAgeSec int `json:"sell_signal_max_age_sec"`
	// MaxExtends 延持次数上限（owner 2026-10-12 裁决）：卖出观察窗结算时，"仍有新鲜做多信号→延持"
	// 最多执行该次数；超限后即使信号仍在也按无信号处置（止损线→半平、止盈/移动止盈→全平）。
	// 背景：000063 中兴通讯止损触线（-6.4%）后战法 fac_138 持续喊买，旧口径"反复延持=按设计拿着"
	// 一路延持 22 次（10:00→15:15），要等 -12% 深破线才无条件兜底，回撤成本过高。
	// 0=按出厂默认 2 生效（存量纪律快照没有该键时反序列化得 0，必须兜到默认而非旁路）；
	// 负数=显式恢复"无上限"旧行为（逃生阀，不推荐）。
	// English: extension cap for the sell-hold window (owner ruling 2026-10-12) — "fresh bull signal →
	// extend" may run at most this many times; past the cap the settle treats the signal as absent
	// (stop-loss → trim half; TP/trail → close). 0 = factory default 2 (legacy discipline snapshots
	// lack the key); negative = restore the old unlimited behavior (escape hatch, discouraged).
	// 延持次数上限
	//
	// §SELL-LEG-GUARD D-8（owner 2026-12-01 裁决）：**延持已退役**。本键保留解析
	// （老参数文件里还有它，删键会让 `derive --check` 报 orphan），但不再参与判定——
	// "信号在就再等一格"与"把线挪到别处"是同一件事的两种写法，后者可解释、可复算、
	// 可回滚，且价格不会停在线的错误一侧。判定改由下面的六枚位移键承担。
	// English: the extension cap is RETIRED as of 2026-12-01 (D-8). The key is still parsed
	// for backward compatibility but no longer influences adjudication; the six shift knobs
	// below took over ("move the line" instead of "keep waiting past it").
	MaxExtends int `json:"max_extends"`

	// ── §SELL-LEG-GUARD 信号位移（owner 2026-12-01 裁决，D-7） ──
	//
	// 口径：做多信号**调高止盈点、调低止损/减仓点**（让利润跑、给正常回撤留空间）；
	// 做空信号**调低止盈点、调高止损/减仓点**（早落袋、早离场）。这是"把线搬到别处"，
	// **不是**"越了线还不出、等没信号再出"——旧延持的语义缺陷正是后者。
	//
	// 六枚一律是**正数量级**（`SigShiftSLPts=1` 表示"清仓线向深处挪 1 个百分点"），
	// 方向由信号本身决定，统一成 `XEff = X + dir*ΔX`（dir=+1 做多 / −1 做空 / 0 无信号）。
	// 拆成 bull/bear 两份符号是方向写反的唯一根源，刻意不拆。
	// English: six positive-magnitude shift knobs; direction lives in `dir` (not in the sign),
	// so the single formula is XEff = X + dir*ΔX.
	//
	// 止盈点位移（百分点，默认 3）：做多 15→18，做空 15→12。
	SigShiftTPPts float64 `json:"sig_shift_tp_pts"`
	// 清仓线位移（百分点，默认 1）：做多 −7→−8，做空 −7→−6。
	// **单独封顶**见 SigShiftSLCapPts（D-6：清仓最多挪 1 个点，四板统一）。
	SigShiftSLPts float64 `json:"sig_shift_sl_pts"`
	// 减仓线位移（百分点，默认 1）：做多 −4→−5，做空 −4→−3。
	SigShiftReducePts float64 `json:"sig_shift_reduce_pts"`
	// 峰值回撤容忍位移（百分点，默认 1）：做多 7→8，做空 7→6。
	SigShiftPBPts float64 `json:"sig_shift_pb_pts"`
	// 清仓线位移**单独封顶**（百分点，默认 1.0，D-6）。
	// 为什么敢让清仓线参与位移（覆盖 2026-11-20「做多信号压不过清仓线」）：因为幅度被封在
	// 1 个点——单笔最大亏损从 7% 变成 8%，而不是"清仓线变成第二个止盈"。
	// English: D-6 — the clear line DOES shift now, but never by more than one point
	// (max loss 7% → 8%), so it can never become a second take-profit.
	SigShiftSLCapPts float64 `json:"sig_shift_sl_cap_pts"`
	// 位移总量硬上限（百分点，默认 3）：任何一条线的位移量都不得超过它（取与单项封顶更严者）。
	SigShiftMaxPts float64 `json:"sig_shift_max_pts"`
	// 做多信号新鲜度窗口（秒）。0＝复用 SellSignalMaxAgeSec（默认 300）。
	// 单独留键是为了将来"止盈止损看更长/更短的信号窗"能一次显式改动，
	// 现在填 0 即与延持时代同一个窗口，避免上线时多出一个没人标定过的数。
	// English: freshness window (seconds) for the bull signal that drives the shift;
	// 0 reuses SellSignalMaxAgeSec so the rollout introduces no un-calibrated number.
	SigShiftSignalMaxAgeSec int `json:"sig_shift_signal_max_age_sec"`
}

// DefaultQMTConfig 返回 QMT 实盘配置出厂默认：enabled=false（默认关闭）、manual 半自动、对手价。
// English: returns factory-default QMT live-trading config: disabled, manual mode, market price.
func DefaultQMTConfig() QMTConfig {
	return QMTConfig{
		Enabled:     false,
		Mode:        "manual",
		PriceType:   "market",
		FixedAmount: 10000,
		// MaxPositions/DailyMaxBuys/DailyBudgetAmount：owner 2026-12-10 裁定归零＝关闭该闸
		// （§CLOUD-BOX-UNIFY ITEM-3/ITEM-6）。判据侧本就按 <=0 放行（checkMaxPositions 直接 return、
		// checkBuyDiscipline 只判 >0），故只改值不改判据。注意 MaxPositions=0 不等于「不许开仓」，
		// 它表示「不按只数限制」，真正的敞口由集中度三帽与动态目标空间管住。
		MaxPositions:      0,
		InitialCapital:    100000,
		TimeoutSec:        10,
		MissHeartbeatSec:  120,
		DailyMaxBuys:      0,
		DailyBudgetAmount: 0,
		MinBuyPrice:       5,
		MinOrderAmount:    10000,
		// §B6（owner 2026-10-27）：软回踩 v2 出厂开 0.6%，让价上限 1%，超时 120s。
		// 三个数一起出厂才安全：只给 pct 不给 max_gap，就是 10-26 那次「已撤」的形态。
		// 2026-12-15（owner）：pct 1.0→0.6，与盒子侧 `vwap_pullback_pct` 同值（本批之前两处各写一份 0.7/1.0）。
		EntryPullbackPct:       0.6,
		EntryPullbackMaxGapPct: 1.0,
		EntryTimeoutSec:        120,
		AutoSell:               true,
		Advice: QMTAdviceConfig{
			AddReopenDrawdownPct: -5,
			AddSignalActive:      true,
			HoldMinProfitPct:     0,
		},
		Discipline: DefaultDisciplineConfig(),
		// §C1-V2 概念敞口上限出厂 **40%**（owner 2026-10-27：「概念库已经 100% 了，可以实装了」）。
		// 语义（已在 risk.Gate 实现）：多概念取**命中的最大敞口概念**检查、不做重叠求和；
		// 覆盖率 <95% / 概念未知 / 总资产不可得 一律弃权；影子开关仍按既有约定（nil=只留痕），
		// 要真拦需显式 concept_value_shadow=false——默认先留痕是既有灰度纪律，不因本批推翻。
		RiskGate: RiskGateConfig{ConceptValuePct: 40},
		// §CANCEL-STATE（owner 2026-10-28 拍板）：禁撤/禁挂时段出厂值。
		// 出厂即开启是刻意的：默认安全 > 默认方便。这两个窗口堵住的是「请求受理即标已撤」
		// 这类资损形态（2026-10-28 的 600362 尾盘单），关掉闸门等于把闸门撤了。
		// §SESSION-WINDOW（owner 2026-11-05 令）：禁挂窗起点 09:20 → 09:15，整段开盘集合竞价
		// 都不许新挂——09:25 才撮合出开盘价，挂早了等于**按没人愿意认的开盘价成交**
		// （当天德尔未来大幅低开，挂早的那一笔把后面涨上去的筹码换掉了），而 09:20 之后
		// 挂出去的又落进禁撤窗、撤无可撤。与 trading.DefaultNoNewOrderWindows 是同一条口径的两份
		// 字面量（config 不能 import trading，会成环），门禁 §138 逐字钉住这两处必须同值。
		NoCancelWindows:   "09:20-09:30,14:57-15:00",
		NoNewOrderWindows: "09:15-09:30,14:52-15:00",
	}
}
