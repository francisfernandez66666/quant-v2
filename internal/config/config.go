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
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/fileutil"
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
		OptimizeEnabled: true, // §O1 夜间自动寻优默认开启（推荐制——结果需人工审批应用）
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
	// MaxDrawdownPct 账户权益回撤熔断（默认 0.10；0=不启用）：回撤达此比例时按 pysystemtrade
	// risk_overlay 口径缩仓（mult = limit/max(limit, drawdown)）。
	MaxDrawdownPct float64 `json:"max_drawdown_pct"`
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
		MaxDrawdownPct:          0.10,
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
	if out.MaxDrawdownPct <= 0 {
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

// StrategyConfig 各策略的独立参数配置。
// （StrategyConfig holds the per-strategy parameter configuration.）
type StrategyConfig struct {
	// §3.3 组合层横截面分位下限（0=off，缺省/负=不走分位闸，字节行为同今天）。
	// 只在 combat_agent 当日候选池统一计算一次；战法包不改自己的绝对分。
	// omitempty：存量配置回显不因新增字段产生字节差异。
	RankMinPct float64 `json:"rank_min_pct,omitempty"`
	// 龙头战法配置
	Dragon DragonConfig `json:"dragon"`
	// 双响炮战法配置
	DoubleBump DoubleBumpConfig `json:"double_bump"`
	// N 形战法配置
	NShape NShapeConfig `json:"n_shape"`
	// 龙回头战法配置
	DragonReturn DragonReturnConfig `json:"dragon_return"`
	// 动量分权重配置
	Momentum MomentumConfig `json:"momentum"`
	// 宏观利空门控配置
	MacroGate MacroGateConfig `json:"macro_gate"`
	// §SHORT-1 做空四战法配置（高位滞涨/放量破位/龙头断板/利好兑现砸盘）
	Short ShortStrategiesConfig `json:"short"`
	// UpdatedAt §中-6 配置版本戳（2026-09-22 傍晚批）：最近一次服务端写入时间（RFC3339Nano，UTC）。
	// 由 MergeStrategyConfig/SetStrategyConfig 统一盖戳，**客户端提交值不参与 merge**（只用于
	// 写请求的乐观锁比对）——两个管理员先后保存时，后写者版本对不上即回 409，不再静默覆盖。
	// 空串=历史配置尚无版本，首个写请求跳过比对并补盖。
	// English: §mid-6 server-stamped version of the strategy config; POST bodies echo it back for
	// optimistic-locking (mismatch → 409 instead of silent last-write-wins overwrite).
	UpdatedAt string `json:"updated_at,omitempty"`
}

// ShortStrategiesConfig §SHORT-1 做空战法配置（docs/SHORT_STRATEGIES_PLAN_20260912.md）。
// 做空信号定位=卖出侧决策：受全局 short_enabled 门控，本配置为战法层参数。
// 阈值字段 ≤0 时走代码默认（70/60/65/60），保证旧配置零迁移兼容。
// §HIGH-CHURN-FIX 2026-12-03：高位滞涨门槛 60→70（单边背离不再给分）。
// （ShortStrategiesConfig configures the four bear-side tactics; zero thresholds fall back to code
// defaults so existing configs need no migration.）
type ShortStrategiesConfig struct {
	// Enabled 做空战法层开关（缺省 nil=启用；实际还受全局 short_enabled 总闸门控）
	Enabled *bool `json:"enabled"`
	// HighChurnMin 高位滞涨通过门槛（默认 70）
	HighChurnMin float64 `json:"high_churn_min"`
	// BreakDownMin 放量破位通过门槛（默认 60）
	BreakDownMin float64 `json:"break_down_min"`
	// LeaderDecayMin 龙头断板通过门槛（默认 65，四战法最严——断板有反包风险）
	LeaderDecayMin float64 `json:"leader_decay_min"`
	// GoodNewsFadeMin 利好兑现砸盘通过门槛（默认 60）
	GoodNewsFadeMin float64 `json:"good_news_fade_min"`
	// MarginRate 模拟盘融券开仓保证金率（默认 0.5=50%，占用=数量×开仓价×保证金率）
	MarginRate float64 `json:"margin_rate"`
	// AnnualFeeRate 融券年化费率（默认 0.083=8.3%，按自然日对开仓名义额计提）
	AnnualFeeRate float64 `json:"annual_fee_rate"`
}

// ShortTacticsEnabled 返回做空战法层开关（nil=默认启用）。
// （ShortTacticsEnabled reports the tactic-layer switch; nil defaults to enabled.）
func (s *ShortStrategiesConfig) ShortTacticsEnabled() bool {
	return s.Enabled == nil || *s.Enabled
}

// MacroGateConfig 宏观利空门控（E1）：股指期货交割日等高影响宏观事件作为整体利空，
// 当日处于影响期时买入信号统一降级，仅超高置信度（"特别高质量信号"）放行。
// 默认：交割日（contract）开启门控，放行置信度 ≥0.85，N 形超短在交割日一律 watch。
// （MacroGateConfig configures the E1 macro bearish gate: on contract-delivery (交割日) or other
// high-impact macro days, buy signals are downgraded as a whole unless they are exceptionally
// high-confidence ("特别高质量信号"). Defaults: gate on for contract days, allow-through confidence
// ≥0.85, and N-shape ultra-short is always watch on delivery days.）
type MacroGateConfig struct {
	// Enabled 总开关（默认 false：未配置时行为不变，保证向后兼容）。
	// English: master switch (default false — no config means no behavior change, backward compatible).
	// 是否启用
	Enabled bool `json:"enabled"`
	// Levels 触发门控的宏观事件级别（如 ["contract"]）；空时默认 ["contract"]。
	// English: macro-event levels that trigger the gate (e.g. ["contract"]); empty defaults to ["contract"].
	// 触发门控的宏观事件级别列表
	Levels []string `json:"levels"`
	// MinConfidence 放行买入信号的最低置信度（0~1，默认 0.85；低于此置信度的买入降级为 watch）。
	// English: minimum confidence for a buy signal to pass the gate (0~1, default 0.85); buys below are downgraded to watch.
	// 宏观门控放行买入最低置信度
	MinConfidence float64 `json:"min_confidence"`
	// BlockNShape 交割日是否对 N 形超短一律拦截（默认 true：超短对交割日波动最敏感）。
	// nil 表示使用默认 true；显式 false 才取消拦截。
	// English: whether N-shape ultra-short is always blocked on delivery days (default true — ultra-short is most sensitive to delivery-day swings). nil means default true; only an explicit false disables it.
	// 交割日是否拦截 N 形超短
	BlockNShape *bool `json:"block_n_shape,omitempty"`
	// BlockMomentum 交割日是否拦截动量 watch 观察信号（默认 true）。
	// nil 表示使用默认 true；显式 false 才取消拦截。
	// English: whether the momentum watch signal is also blocked on delivery days (default true). nil means default true; only an explicit false disables it.
	// 交割日是否拦截动量观察信号
	BlockMomentum *bool `json:"block_momentum,omitempty"`
	// RedBlockNewBuy Red 档是否禁止一切新开仓买入（默认 false：owner 2026-10-21 裁决「更倾向提高
	// 信号门槛收束，而不是直接全部拒绝」）。true 时 Red 日全部 buy（含龙头/N 形/策略）在**信号生成层**
	// 降级 watch；执行层不感知该开关，仍只执行信号给出的动作。
	// English: Red-day new-buy kill switch (default false — the owner prefers raising signal thresholds
	// over blanket rejection). When true, every buy is degraded to watch at the signal-generation layer;
	// execution stays dumb and only acts on the final action.
	// Red 档禁止新开仓
	RedBlockNewBuy *bool `json:"red_block_new_buy,omitempty"`

	// ── §MARKET_RISK_GATE P3 风险档扩展（全部向后兼容：未配置即取下方默认）──

	// RiskGateEnabled 分层风险档总开关（裁决④/§九：默认 true=上线即保护）。
	// nil 或 true=启用 Red/Yellow 风险档收紧；显式 false=应急一键回退（风险档不参与信号降级，退回旧 E1 纯宏观门控语义）。
	// English: master switch for the tiered risk gate. nil/true = Red/Yellow tightening active (protection on by default); an explicit false = emergency rollback to the old E1 pure-macro-gate behavior.
	// 风险档总开关
	RiskGateEnabled *bool `json:"risk_gate_enabled,omitempty"`
	// EmotionEnabled 情绪相位是否参与风险档合成（裁决④：默认 true）。false 时仅宏观事件+市场状态定档，
	// 冰点/退潮/背离不再触发降级——这是"情绪维度误伤"的独立热回退阀。
	// English: whether the emotion phase feeds the tier. false = only macro events + market state decide, i.e. an independent hot-rollback for over-eager emotion downgrades.
	// 情绪相位参与风险档开关
	EmotionEnabled *bool `json:"emotion_enabled,omitempty"`
	// EmotionLevels 参与风险档合成的情绪相位集合（默认 ["冰点","退潮","背离"]）。
	// EmotionLevels emotion phases that feed tier synthesis (default ice/retreat/divergence).
	// 参与合成的情绪相位列表
	EmotionLevels []string `json:"emotion_levels,omitempty"`
	// YellowConfidence Yellow 档放行买入的最低置信度（默认 0.90；低于此降级 watch）。
	// YellowConfidence minimum buy confidence to pass a Yellow day (default 0.90).
	// Yellow 档放行置信度门槛
	YellowConfidence float64 `json:"yellow_confidence,omitempty"`
	// RedConfidence Red 档放行买入的最低置信度（默认 0.92；系统性风险日门槛更高）。
	// RedConfidence minimum buy confidence to pass a Red day (default 0.92 — stricter on systemic-risk days).
	// Red 档放行置信度门槛
	RedConfidence float64 `json:"red_confidence,omitempty"`
	// BreadthWeakUpRatio "震荡且上涨占比偏弱"判定的上涨占比阈值（默认 0.40；range 且 up/(up+down) < 此值 → Yellow）。
	// 家数缺失（upRatio=NaN）时该条件弃权，不触发。
	// BreadthWeakUpRatio up-share threshold for the "range + weak breadth" Yellow trigger (default 0.40); abstains when the ratio is NaN (counts missing).
	// range 弱势广度阈值
	BreadthWeakUpRatio float64 `json:"breadth_weak_up_ratio,omitempty"`
	// MacroSectorMap 板块级映射（中观层，差距5）：宏观事件级别/情绪 → 受影响板块名列表；
	// 风险日命中这些板块的买入信号门槛再上浮一档（Yellow→按 Red 对待）。默认空=板块层不生效（显式配置才启用，避免上线即误伤）。
	// MacroSectorMap maps a macro level / emotion to affected sector names; on risk days buys in those
	// sectors take one tier stricter (Yellow→treated as Red). Default empty = sector layer off until configured.
	// 板块级风险映射
	MacroSectorMap map[string][]string `json:"macro_sector_map,omitempty"`
	// HighImpactLevels 视为"高影响"的宏观事件级别（默认 ["cpi","fomc","nfp"]；用于 Red 的"高影响事件×退潮/背离"组合与 Yellow）。
	// HighImpactLevels event levels treated as high-impact (default cpi/fomc/nfp) for the Red combo and Yellow.
	// 高影响宏观事件级别列表
	HighImpactLevels []string `json:"high_impact_levels,omitempty"`
	// ContractLevel 股指期货交割日的事件级别名（默认 "contract"）——Red 的"交割日当日"与 Yellow 的"交割影响期"据此识别。
	// ContractLevel is the event-level name for index-futures delivery day (default "contract").
	// 交割日事件级别名
	ContractLevel string `json:"contract_level,omitempty"`
	// CalibrateEnabled §MARKET_RISK_GATE P6 日历校准开关（默认 true）：true=每日一次用外部API/LLM 校准
	// CPI/FOMC/NFP/交割日真实发布日（失败静默降级公式，不阻断）；false=纯公式估算（行为=校准前）。
	// nil 视为默认 true。
	// English: P6 calendar-calibration switch (nil/true = calibrate real CPI/FOMC/delivery dates once per
	// day via external API/LLM with silent formula fallback; false = formula-only, the pre-calibration behavior).
	// 日历校准开关
	CalibrateEnabled *bool `json:"calibrate_enabled,omitempty"`
	// CalibrateMonths 校准前瞻月数（默认 3，仅取未来 N 个月事件节省 LLM token）。
	// CalibrateMonths is the forward horizon in months for calibration (default 3).
	// 校准前瞻月数
	CalibrateMonths int `json:"calibrate_months,omitempty"`
	// CalibrateAPIURL 外部宏观日历 API（返回 JSON 事件数组；空=不用 API，仅走 LLM）。
	// CalibrateAPIURL is an optional external macro-calendar API (JSON array); empty = LLM only.
	// 外部日历API地址
	CalibrateAPIURL string `json:"calibrate_api_url,omitempty"`
	// WarnDays §三 作用层6（差距4）前瞻预警窗口：距高影响事件（交割日/CPI/FOMC/NFP）≤ 该天数时，
	// 每日出一条"临近高影响事件"提醒（默认 3；<=0 回退 3，上限 7）。
	// English: the P5 forward-warning window — when a high-impact event (delivery/CPI/FOMC/NFP) is at most
	// this many days away (default 3, clamped 1~7), a daily "upcoming event" reminder is emitted.
	// 前瞻预警窗口天数
	WarnDays int `json:"warn_days,omitempty"`
}

// WarnWindow 前瞻预警窗口（默认 3，夹在 1~7）。
func (m MacroGateConfig) WarnWindow() int {
	if m.WarnDays <= 0 {
		return 3
	}
	if m.WarnDays > 7 {
		return 7
	}
	return m.WarnDays
}

// CalibrateOn 日历校准是否启用（nil 默认 true）。
func (m MacroGateConfig) CalibrateOn() bool { return m.CalibrateEnabled == nil || *m.CalibrateEnabled }

// CalibrateHorizonMonths 校准前瞻月数（默认 3）。
func (m MacroGateConfig) CalibrateHorizonMonths() int {
	if m.CalibrateMonths <= 0 || m.CalibrateMonths > 12 {
		return 3
	}
	return m.CalibrateMonths
}

// ── §MARKET_RISK_GATE P3 默认值访问器（nil/零值 → 出厂默认，保证向后兼容且默认 ON）──

// RiskGateOn 风险档总开关（nil 默认 true）。
func (m MacroGateConfig) RiskGateOn() bool { return m.RiskGateEnabled == nil || *m.RiskGateEnabled }

// EmotionOn 情绪维度是否参与合成（nil 默认 true）。
func (m MacroGateConfig) EmotionOn() bool { return m.EmotionEnabled == nil || *m.EmotionEnabled }

// EmotionLevelSet 参与合成的情绪相位集合（默认 冰点/退潮/背离）。
func (m MacroGateConfig) EmotionLevelSet() map[string]bool {
	levels := m.EmotionLevels
	if len(levels) == 0 {
		levels = []string{"冰点", "退潮", "背离"}
	}
	set := make(map[string]bool, len(levels))
	for _, l := range levels {
		set[l] = true
	}
	return set
}

// YellowMinConf Yellow 档放行置信度（默认 0.90）。
func (m MacroGateConfig) YellowMinConf() float64 {
	if m.YellowConfidence <= 0 {
		return 0.90
	}
	return m.YellowConfidence
}

// RedMinConf Red 档放行置信度（默认 0.92）。
func (m MacroGateConfig) RedMinConf() float64 {
	if m.RedConfidence <= 0 {
		return 0.92
	}
	return m.RedConfidence
}

// RedBlockNewBuyOn Red 档是否禁止新开仓（nil 默认 false）。
// English: Red-day new-buy block (nil defaults to false).
func (m MacroGateConfig) RedBlockNewBuyOn() bool {
	return m.RedBlockNewBuy != nil && *m.RedBlockNewBuy
}

// WeakBreadthUpRatio range 弱势广度阈值（默认 0.40）。
func (m MacroGateConfig) WeakBreadthUpRatio() float64 {
	if m.BreadthWeakUpRatio <= 0 {
		return 0.40
	}
	return m.BreadthWeakUpRatio
}

// HighImpactSet 高影响事件级别集合（默认 cpi/fomc/nfp）。
func (m MacroGateConfig) HighImpactSet() map[string]bool {
	levels := m.HighImpactLevels
	if len(levels) == 0 {
		levels = []string{"cpi", "fomc", "nfp"}
	}
	set := make(map[string]bool, len(levels))
	for _, l := range levels {
		set[l] = true
	}
	return set
}

// ContractLevelName 交割日级别名（默认 contract）。
func (m MacroGateConfig) ContractLevelName() string {
	if m.ContractLevel == "" {
		return "contract"
	}
	return m.ContractLevel
}

// MomentumConfig 动量分权重配置（默认 量价40 + MACD30 + 走势30，合计≤100）。
// （MomentumConfig defines momentum-score weights; defaults: price-volume 40 + MACD 30 + trend 30, total ≤ 100.）
type MomentumConfig struct {
	// 量价分权重（0~100）
	VolumePriceWeight float64 `json:"volume_price_weight"`
	// MACD分权重（0~100）
	MACDWeight float64 `json:"macd_weight"`
	// 走势分权重（0~100）
	TrendWeight float64 `json:"trend_weight"`
	// 动量分触发信号阈值（默认 60）
	SignalThreshold float64 `json:"signal_threshold"`
	// BuySignalThreshold 动量买入阈值：动量分 ≥ 此值且数据有效时发 buy 级信号（经信号控制器
	// 白名单准入后归动量池撮合；动量永不在默认白名单全集内，需在战法开关面板显式开启）。
	// 默认 75（高于 watch 阈值 60 一档，避免动量信号大量直接转买单）；≤0 时回退默认。
	// English: momentum BUY threshold — score at/above this (with valid data) emits a buy signal that,
	// once admitted by the signal controller whitelist (momentum is never in the default set), routes
	// to the momentum pool. Default 75; <=0 falls back to default.
	// 动量买入阈值
	BuySignalThreshold float64 `json:"buy_signal_threshold"`
	// MomentumGateEnabled 动量分"提升才提醒"门槛开关：开启后仅当动量分明显提升时
	// 才放行 double_bump/龙头/龙回头 战法信号（N 形不套用）。可热更新，前端 Settings 动量分组内开关控制。
	// English: momentum-gate switch — when on, only a meaningful momentum-score improvement lets the
	// double-bump / dragon / dragon-return strategies pass their signal (N-shape is exempt).
	// MomentumGate是否启用
	MomentumGateEnabled bool `json:"momentum_gate_enabled"`
	// MomentumDeltaTol 动量分回落容忍差：当前动量分 ≥ 上一轮 − 该值 视为"未明显回落"，仍算提升。
	// 默认 5 分。English: momentum delta tolerance — current score >= prior - tolerance still counts as
	// an improvement (no obvious fall). Default 5.
	// 动量分回落容忍差
	MomentumDeltaTol float64 `json:"momentum_delta_tol"`
	// ── §FIVE-STRATEGIES 2026-12-16：动量优化新键（全部默认 0/false = 旧 40/30/30 路径）──
	ResidualMomentumEnabled   bool    `json:"residual_momentum_enabled"`
	MomentumWindow            int     `json:"momentum_window"`
	SkipRecentDays            int     `json:"skip_recent_days"`
	TsMomentumEnabled         bool    `json:"ts_momentum_enabled"`
	TsMomentumWindow          int     `json:"ts_momentum_window"`
	TurnoverZEnabled          bool    `json:"turnover_z_enabled"`
	MinVolRatio               float64 `json:"min_vol_ratio"`
	MaxIntradayGainPct        float64 `json:"max_intraday_gain_pct"`
	ChaseMaxGapPct            float64 `json:"chase_max_gap_pct"`
	FailExitDays              int     `json:"fail_exit_days"`
	ExitScoreDrop             float64 `json:"exit_score_drop"`
	MinAmount                 float64 `json:"min_amount"`
	MomentumStandaloneEnabled bool    `json:"momentum_standalone_enabled"`
	MomentumRegimeGate        bool    `json:"momentum_regime_gate"`
}

// DragonConfig 龙头战法参数：多因子权重、回撤止盈止损阈值、买入条件等。
// （DragonConfig tunes the dragon-leader strategy: multi-factor weights, drawdown/take-profit/stop-loss thresholds, buy conditions.）
type DragonConfig struct {
	// F1 封单强度权重
	F1SealWeight float64 `json:"f1_seal_weight"`
	// F2 板块共振权重
	F2ResonanceWeight float64 `json:"f2_resonance_weight"`
	// F3 溢价权重
	F3PremiumWeight float64 `json:"f3_premium_weight"`
	// F4 相对强度(RS)权重
	F4RsWeight float64 `json:"f4_rs_weight"`
	// 买入后最大回撤容忍比例
	PullbackMaxPct float64 `json:"pullback_max_pct"`
	// 破板跌幅达此值减半仓
	BreakerSellHalfPct float64 `json:"breaker_sell_half_pct"`
	// 破板跌幅达此值清仓
	BreakerSellAllPct float64 `json:"breaker_sell_all_pct"`
	// 买入后回撤减半仓阈值
	BuyPullbackSellHalfPct float64 `json:"buy_pullback_sell_half_pct"`
	// 买入后回撤清仓阈值
	BuyPullbackSellAllPct float64 `json:"buy_pullback_sell_all_pct"`
	// 买入日收盘低于买入价比例止损
	BuyDayCloseBelow float64 `json:"buy_day_close_below"`
	// 次日开盘低于此比例则卖出
	NextOpenIfBelow float64 `json:"next_open_if_below"`
	// 止盈比例(%)，浮盈达此值落袋（默认 10）
	TakeProfitPct float64 `json:"take_profit_pct"`
	// §扫参应用（STRATEGY_OPTIMIZE_PLAN）：移动止盈回撤%(从阶段高点)与最长持仓天数。
	// 0=不启用（保持既有退出规则不变）；>0 时由 CheckExit 在既有规则之前执行——
	// 与扫参的统一出场引擎同语义，寻优冠军参数可一键应用到实盘且口径一致。
	// English: sweep-aligned trailing-stop %% and max-hold-days knobs; 0 = disabled (legacy rules only).
	// 移动止盈回撤幅度(%)
	TrailingDrawbackPct float64 `json:"trailing_drawback_pct,omitempty"`
	// 最长持仓天数
	MaxHoldDays int `json:"max_hold_days,omitempty"`
	// ── §FIVE-STRATEGIES 2026-12-16：龙头优化新键（默认 0/false = 旧判据）──
	ClosedBarsOnly       bool    `json:"closed_bars_only"`
	SealVolumeMode       int     `json:"seal_volume_mode"`
	SectorBreadthMode    int     `json:"sector_breadth_mode"`
	SectorMinLimitup     int     `json:"sector_min_limitup"`
	RsMode               int     `json:"rs_mode"`
	MaxConsecutiveBoards int     `json:"max_consecutive_boards"`
	OverheatMaxGainPct   float64 `json:"overheat_max_gain_pct"`
	ChaseMaxGapPct       float64 `json:"chase_max_gap_pct"`
	FailExitBars         int     `json:"fail_exit_bars"`
	MinAmount            float64 `json:"min_amount"`
}

// DoubleBumpConfig 双响炮战法参数：一突/二突放量倍数、调整周期、仓位比例等。
// （DoubleBumpConfig tunes the double-bump strategy: first/second breakout volume multiples, adjustment window, position ratios.）
type DoubleBumpConfig struct {
	// 一突放量倍数阈值
	FirstBreakVolumeMultiple float64 `json:"first_break_volume_multiple"`
	// 二突放量倍数阈值
	SecondBreakVolumeMultiple float64 `json:"second_break_volume_multiple"`
	// 调整期最大量比
	AdjustVolRatioMax float64 `json:"adjust_vol_ratio_max"`
	// 调整超期天数（超期判弱）
	AdjustDaysOverflow int `json:"adjust_days_overflow"`
	// 第二波当日最低涨跌幅(%)：<=该值判无效，水下不评买入
	MinChangePct float64 `json:"min_change_pct"`
	// 仓位因子权重
	PositionWeight float64 `json:"position_weight"`
	// 均线因子权重
	MAWeight float64 `json:"ma_weight"`
	// 量能因子权重
	VolumeWeight float64 `json:"volume_weight"`
	// 双响炮止盈比例
	DoubleBumpTakeProfitPct float64 `json:"double_bump_take_profit_pct"`
	// §扫参应用（STRATEGY_OPTIMIZE_PLAN）：移动止盈回撤%(从阶段高点)与最长持仓天数。
	// 0=不启用（保持既有退出规则不变）；>0 时由 CheckExit 在既有规则之前执行——
	// 与扫参的统一出场引擎同语义，寻优冠军参数可一键应用到实盘且口径一致。
	// English: sweep-aligned trailing-stop %% and max-hold-days knobs; 0 = disabled (legacy rules only).
	// 移动止盈回撤幅度(%)
	TrailingDrawbackPct float64 `json:"trailing_drawback_pct,omitempty"`
	// 最长持仓天数
	MaxHoldDays int `json:"max_hold_days,omitempty"`
	// ── §FIVE-STRATEGIES 2026-12-16：双凸优化新键（默认 0/false = 旧路径）──
	ClosedBarsOnly            bool    `json:"closed_bars_only"`
	SecondWaveRequireBullBody bool    `json:"second_wave_require_bull_body"`
	SecondWaveMinCLV          float64 `json:"second_wave_min_clv"`
	AdjustMinDepthPct         float64 `json:"adjust_min_depth_pct"`
	AdjustMaxDepthPct         float64 `json:"adjust_max_depth_pct"`
	AdjustVolShrinkMax        float64 `json:"adjust_vol_shrink_max"`
	AdjustMaxDays             int     `json:"adjust_max_days"`
	MaxConsecutiveBoards      int     `json:"max_consecutive_boards"`
	OverheatMaxGainPct        float64 `json:"overheat_max_gain_pct"`
	OverheatWarnPct           float64 `json:"overheat_warn_pct"`
	ChaseMaxGapPct            float64 `json:"chase_max_gap_pct"`
	FailExitDays              int     `json:"fail_exit_days"`
	FailExitDrawdownPct       float64 `json:"fail_exit_drawdown_pct"`
	MinAmount                 float64 `json:"min_amount"`
}

// NShapeConfig N 形战法参数：D1~D4 评分阈值、旗形整理区间、突破量比等。
// （NShapeConfig tunes the N-shape strategy: D1-D4 score thresholds, flag-consolidation window, breakout volume ratios.）
type NShapeConfig struct {
	// N 形形态总分阈值
	NPatternScoreThreshold float64 `json:"n_pattern_score_threshold"`
	// 硬止损比例
	HardStopLoss float64 `json:"hard_stop_loss"`
	// §扫参应用（STRATEGY_OPTIMIZE_PLAN）：移动止盈回撤%(从阶段高点)与最长持仓天数。
	// 0=不启用（保持既有退出规则不变）；>0 时由 CheckExit 在既有规则之前执行——
	// 与扫参的统一出场引擎同语义，寻优冠军参数可一键应用到实盘且口径一致。
	// English: sweep-aligned trailing-stop %% and max-hold-days knobs; 0 = disabled (legacy rules only).
	// 移动止盈回撤幅度(%)
	TrailingDrawbackPct float64 `json:"trailing_drawback_pct,omitempty"`
	// 最长持仓天数
	MaxHoldDays int `json:"max_hold_days,omitempty"`
	// ── §FIVE-STRATEGIES 2026-12-16：N 形优化新键（closed_bars_only 缺省 true=影子期完成 K）──
	ClosedBarsOnly        *bool   `json:"closed_bars_only,omitempty"`
	MorphologyGateEnabled bool    `json:"morphology_gate_enabled"`
	BlockSectorCold       bool    `json:"block_sector_cold"`
	SectorColdMult        float64 `json:"sector_cold_mult"`
	BlockPreOverdrawn     bool    `json:"block_pre_overdrawn"`
	PreOverdrawnPct       float64 `json:"pre_overdrawn_pct"`
	OverheatMaxGainPct    float64 `json:"overheat_max_gain_pct"`
	OverheatAtrMult       float64 `json:"overheat_atr_mult"`
	ChaseMaxGapPct        float64 `json:"chase_max_gap_pct"`
	FailExitDays          int     `json:"fail_exit_days"`
	FailExitDrawdownPct   float64 `json:"fail_exit_drawdown_pct"`
	MinAmount             float64 `json:"min_amount"`
	D1Calibration         bool    `json:"d1_calibration"`
}

// ClosedBarsOnlyEnabled N 形形态窗口是否只用完成 K：缺省（nil）= true（影子期默认开），
// 显式 false 才走旧路径（§3.1 唯一例外）。
func (c NShapeConfig) ClosedBarsOnlyEnabled() bool {
	if c.ClosedBarsOnly == nil {
		return true
	}
	return *c.ClosedBarsOnly
}

// DragonReturnConfig 龙回头战法参数：回调幅度、量缩比、止盈止损、持仓天数等。
// （DragonReturnConfig tunes the dragon-return strategy: pullback depth, volume-shrink ratio, take-profit/stop-loss, hold days.）
type DragonReturnConfig struct {
	// 止损比例
	StopLossPct float64 `json:"stop_loss_pct"`
	// 止盈比例
	TakeProfitPct float64 `json:"take_profit_pct"`
	// 最长持仓天数
	MaxHoldDays int `json:"max_hold_days"`
	// 目标价 1 倍数
	Target1Multiplier float64 `json:"target1_multiplier"`
	// 目标价 2 倍数
	Target2Multiplier float64 `json:"target2_multiplier"`
	// 移动止盈回撤幅度
	TrailingDrawback float64 `json:"trailing_drawback"`
	// ── §FIVE-STRATEGIES 2026-12-16：龙回头优化新键（默认 0/false = 旧路径）──
	ClosedBarsOnly     bool    `json:"closed_bars_only"`
	FirstRiseMin       float64 `json:"first_rise_min"`
	FirstRiseMax       float64 `json:"first_rise_max"`
	SectorRpsMin       float64 `json:"sector_rps_min"`
	PullbackMinPct     float64 `json:"pullback_min_pct"`
	PullbackMaxPct     float64 `json:"pullback_max_pct"`
	PullbackAtrMult    float64 `json:"pullback_atr_mult"`
	PullbackDaysMin    int     `json:"pullback_days_min"`
	PullbackDaysMax    int     `json:"pullback_days_max"`
	ShrinkMax          float64 `json:"shrink_max"`
	ConfirmBars        int     `json:"confirm_bars"`
	ConfirmMinVolRatio float64 `json:"confirm_min_vol_ratio"`
	DuckSlopeMode      int     `json:"duck_slope_mode"`
	DuckSlopeMin       float64 `json:"duck_slope_min"`
	OverheatMaxGainPct float64 `json:"overheat_max_gain_pct"`
	OverheatAtrMult    float64 `json:"overheat_atr_mult"`
	ChaseMaxGapPct     float64 `json:"chase_max_gap_pct"`
	FailExitDays       int     `json:"fail_exit_days"`
	MinAmount          float64 `json:"min_amount"`
}

// D1Rule D1 事件匹配规则：模式匹配、方向、评分、是否阻断。
// （D1Rule is an event-matching rule for D1 scoring: pattern, direction, score and block flag.）
type D1Rule struct {
	// 方向：利好/利空
	Direction string `json:"direction"`
	// 匹配得分
	Score float64 `json:"score"`
	// 是否阻断（负面事件）
	Blocked bool `json:"blocked,omitempty"`
}

// D1Config D1 事件匹配规则集 + 四战法软加成配置。
// （D1Config is the set of D1 event-matching rules plus the C1 cross-strategy soft-boost settings.）
type D1Config struct {
	// D1 规则列表
	Rules []D1Rule `json:"rules"`

	// BoostWeight 四战法 D1 软加成权重（C1）：非 N 战法总分 ×(1+BoostWeight×D1/40)，封顶 100。
	// ≤0 表示关闭加成（默认 0.15）。
	// （BoostWeight is the C1 soft-boost weight applied to non-N strategy totals; ≤0 disables it.）
	// 四战法 D1 软加成权重
	BoostWeight float64 `json:"boost_weight,omitempty"`
	// BoostThreshold 加成门槛：D1 分（0~40）低于该值时不做加成（默认 8）。
	// （BoostThreshold is the minimum D1 score (0~40) to trigger the soft boost.）
	// D1 软加成门槛
	BoostThreshold float64 `json:"boost_threshold,omitempty"`

	// ── §NEWS-GATE 2026-11-12（owner 裁决 R5/R6/R8/R9，docs/PLAN_D1_SIGNED_NEWS_GATE_20261112.md）──
	// D1 带符号化后的资讯闸旋钮，全部设置页可调（/api/config/d1 稀疏 merge，热生效）。

	// NewsGateDisable 资讯闸总开关（nil/false=开启；owner 2026-11-12 裁决默认开启）。
	// English: master switch for the news gate (nil/false = enabled).
	NewsGateDisable *bool `json:"news_gate_disable,omitempty"`
	// NewsGateBoostGood 正分通用系数上限：买入信号 Confidence ×(1+boost×D1/40)（默认 0.25，
	// D1=40 → ×1.25；≤0 回落默认）。资讯加权更重落在所有战法的买入决策上（R1/R5）。
	// English: cap of the positive-D1 universal coefficient applied to every strategy's buy confidence.
	NewsGateBoostGood float64 `json:"news_gate_boost_good,omitempty"`
	// NewsGateNegativeCap 强制负分上限（绝对值，默认 40；≤0 回落默认）。负面过滤命中的
	// 负分量级天花板——与正向档位对称（R8：打分与正分对称，上限 −40）。
	// English: magnitude cap of forced negative D1 scores (symmetric with the positive scale).
	NewsGateNegativeCap float64 `json:"news_gate_negative_cap,omitempty"`
	// NewsGateBlockBelow 拒买阈值：D1 < 本值 → 一票否决买入（指针；nil/0 = 任何负分都拦截，
	// owner 裁决 R9「负分直接拦截」）。
	// English: buy-veto threshold — D1 below this vetoes the buy (nil/0 = any negative blocks).
	NewsGateBlockBelow *float64 `json:"news_gate_block_below,omitempty"`
	// NewsGateSectorBlock 板块级强利空也拒买（默认 true，owner 裁决 R4「板块级也拒买」）。
	// English: sector-level severe bearish also vetoes buys (default true per owner).
	NewsGateSectorBlock *bool `json:"news_gate_sector_block,omitempty"`
	// NewsGateSectorScoreMin 板块利空事件分阈值：newsagent 事件 Direction=利空 且
	// Score ≤ 本值 → 映射行业成分股全部拒买（默认 −0.5）。
	// English: sector bearish event score threshold for the sector-level veto.
	NewsGateSectorScoreMin float64 `json:"news_gate_sector_score_min,omitempty"`
}

// normalizeD1 填充 D1Config 缺失的默认值（零值视为未配置）。
// （normalizeD1 fills D1Config defaults when fields are left at zero.）
func normalizeD1(d *D1Config) {
	if d.BoostWeight <= 0 {
		d.BoostWeight = 0.15
	}
	if d.BoostThreshold <= 0 {
		d.BoostThreshold = 8
	}
	// §NEWS-GATE 2026-11-12：资讯闸旋钮默认值（owner §6 裁决定稿）。
	if d.NewsGateBoostGood <= 0 {
		d.NewsGateBoostGood = 0.25
	}
	if d.NewsGateNegativeCap <= 0 {
		d.NewsGateNegativeCap = 40
	}
	if d.NewsGateBlockBelow == nil {
		zero := 0.0
		d.NewsGateBlockBelow = &zero // 默认任何负分都拦截（R9「负分直接拦截」）
	}
	if d.NewsGateSectorBlock == nil {
		tr := true
		d.NewsGateSectorBlock = &tr // 默认板块级也拒买（R4）
	}
	if d.NewsGateSectorScoreMin == 0 {
		d.NewsGateSectorScoreMin = -0.5
	}
}

// Normalized 返回填充默认值后的副本（不改原指针，读侧安全——§NEWS-GATE 引擎读旋钮用）。
// English: returns a defaults-filled copy without mutating the receiver (read-side safe).
func (d *D1Config) Normalized() *D1Config {
	c := *d
	normalizeD1(&c)
	return &c
}

// KVStore 配置持久化抽象：按 userID 读写任意 key-value。
// 由 auth.Manager 实现（其 auth.json 已支持 per-user 配置项），使 config.Manager
// 可为每个账号保存独立的 Rules/D1 快照，实现多账号多配置。
// （KVStore abstracts per-user key-value persistence, implemented by auth.Manager so that
// config.Manager can keep an independent Rules/D1 snapshot per account.）
type KVStore interface {
	// SetConfig 写入某账号指定 key 的配置值。
	SetConfig(userID, key, value string) error
	// GetConfig 读取某账号指定 key 的配置值（不存在时 ok=false）。
	GetConfig(userID, key string) (string, bool)
}

// perUserKey 每账号配置在 KVStore 中的键。
// （perUserKey is the KVStore key holding a per-account config snapshot.）
const perUserKey = "quant_config_json_v1"

// perUserD1Key 每账号 D1 规则在 KVStore 中的键。
// （perUserD1Key is the KVStore key holding a per-account D1 rules snapshot.）
const perUserD1Key = "quant_config_d1_v1"

// perUserLongShortKey 每账号做多/做空开关在 KVStore 中的键。
// （perUserLongShortKey is the KVStore key holding a per-account long/short toggle snapshot.）
const perUserLongShortKey = "quant_config_longshort_v1"

// perUserSizingKey §A0（2026-10-22）账号级仓位配置专用键。
// 只存 SizingConfig 原始值，不写完整 Rules，避免把该账号其余配置一并冻结。
// English: §A0 account-scoped sizing config key — stores SizingConfig only, never a full Rules
// snapshot, so saving sizing cannot freeze the account's other config sections.
const perUserSizingKey = "quant_config_sizing_v1"

// LongShortConfig 每账号做多/做空开关状态。
// （LongShortConfig holds the per-account long/short toggle state.）
type LongShortConfig struct {
	// 做多开关（默认开）
	LongEnabled bool `json:"long_enabled"`
	// 做空开关（默认关）
	ShortEnabled bool `json:"short_enabled"`
}

// Manager 配置管理器，负责 JSON 配置文件的加载、保存和查询。
// 全局默认配置来自文件；每个账号可在 KVStore 中保存独立覆盖（多账号多配置）。
// （Manager is the config manager responsible for loading, saving and querying the JSON config file.
// Global defaults come from the file; each account may store its own override in the KVStore.）
type Manager struct {
	// §0925EVE-D1（2026-09-25 晚批）：Rules/D1 由导出字段转私有（rules/d1），指针的发布
	// （Load 热重载 / SetD1Config 族整体替换）与读取统一收进 m.mu 保护的访问器
	// （Get / GetD1Config / GetRulesFor 等）。旧写法下 Watch 后台协程调 Load() 无锁裸重赋值
	// m.Rules、m.D1 指针、读方（打分循环、HTTP handler、cmd 装配）同样无锁取值，是锤实的
	// data race——§CFGSMASH 那轮修的是 Strategy 族热更通道，Load/Watch 这条没进扫描面。
	// 锁口径沿用 §CFGSMASH 既有约定：m.mu 只保护**指针替换与结构体读写**；跨 goroutine
	// 长期持有活体指针再逐字段读的通道，热字段一律走拷贝式 getter（GetStrategyConfig 等）。
	// English: rules/d1 are now unexported and every pointer publish/read goes through
	// m.mu-protected accessors, closing the Watch(Load) vs readers data race.
	rules *Rules
	// D1 事件匹配规则
	d1    *D1Config
	path  string       // 配置文件路径（全局默认）
	mu    sync.RWMutex // 保护 store/规则指针的读写锁
	store KVStore      // per-user 配置存储（可为 nil，表示不支持账号级隔离）
	// operatorID 运营数据归属账号（管理员）ID。所有运营数据（量化/模拟盘/看板/告警/LLM）
	// 统一归属该账号，后端按角色做访问控制：管理员可读写，子账号仅可读公开部分。
	// 由 main 在启动后注入 auth.AdminID()。为空时回退到调用方传入的 userID（兼容旧路径）。
	operatorID string
}

// cloneDefaultRules 给每个 Manager 一份**独立**的出厂规则实例。
// §DEFECT-CLONE（2026-10-21 §N6-RISK 测试批锤出）：此前 NewManager 直接把进程级全局
// `DefaultRules` 指针存进实例，而全部 setter 都是 `m.rules.<段> = next` 这种**字段重绑**
// （strategy/llm/qmt/scheduler/notify/enhance/sizing 共 10 处）——配置文件不存在时 Load()
// 会原样保留这个别名指针，于是第一次配置写就把"出厂默认表"本身改掉了：同进程里后建的
// Manager 会把自己的起点认成"别人刚写的值"，测试串跑时前一条用例写 Red 权重 0.25、后一条
// 用例读到的"默认"就变成 0.25（单跑各自绿、串跑必红＝跨实例状态泄漏的指纹）。
// 浅拷贝足够：全仓没有任何就地改写 rules 内层 map/slice 的写法（已核），字段重绑只动
// 实例自己那份结构体。
// English: each Manager now owns a private copy of the factory rules. The old code aliased the
// process-global DefaultRules pointer, so the first write on a fresh install mutated the factory
// defaults themselves and leaked state into every later manager in the same process.
func cloneDefaultRules() *Rules {
	cp := *DefaultRules
	return &cp
}

// NewManager 创建配置管理器，加载指定路径的 JSON 配置文件。
// （NewManager creates a config manager and loads the JSON config from the given path.）
func NewManager(path string) *Manager {
	m := &Manager{
		rules: cloneDefaultRules(),
		d1:    &D1Config{},
		path:  path,
	}
	normalizeD1(m.d1)
	m.Load()
	normalizeD1(m.d1)
	return m
}

// NewManagerWithRules 以调用方给定的全局规则快照构造 Manager（D1 用出厂默认）。
// §0925EVE-D1：rules/d1 转私有后，测试与程序化装配不再直接构造 config.Manager{Rules:...}
// 字面量，统一经本构造函数注入快照，保证读侧只有一个口径（Get/GetD1Config）。
// English: builds a Manager from a caller-supplied global rules snapshot — the sanctioned
// programmatic/test constructor now that the fields are unexported.
func NewManagerWithRules(rules *Rules) *Manager {
	if rules == nil {
		rules = cloneDefaultRules()
	}
	d1 := &D1Config{}
	normalizeD1(d1) // 与 NewManager 同口径：空 D1 补出厂规则集
	return &Manager{rules: rules, d1: d1}
}

// SetStore 注入 per-user 配置存储（auth.Manager）。
// （SetStore injects the per-user config store, i.e. the auth.Manager.）
func (m *Manager) SetStore(s KVStore) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.store = s
}

// SetOperatorID 设置运营数据归属账号（管理员）ID。注入后，量化/模拟盘等运营配置统一
// 归属该账号，后端按角色鉴权：管理员可读写，子账号按权限仅可读公开部分。
// （SetOperatorID sets the operator (admin) account that owns all operational data.）
func (m *Manager) SetOperatorID(id string) {
	m.mu.Lock()
	m.operatorID = id
	m.mu.Unlock()
}

// OperatorID 返回运营数据归属账号 ID（main 在装配期注入；空串表示未注入）。
func (m *Manager) OperatorID() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.operatorID
}

// ownerOf 返回运营数据归属账号：已注入 operatorID 时优先，否则回退到调用方传入的 userID。
// 这是“运营数据系统级共享、后端按角色鉴权”的核心：所有账号看到的量化/模拟盘/看板/告警/LLM
// 都是同一份（归属管理员），前端只负责展示，权限由后端在接口层判定。
// （ownerOf resolves the operational-data owner: injected operatorID first, else the caller's userID.）
func (m *Manager) ownerOf(userID string) string {
	if m.operatorID != "" {
		return m.operatorID
	}
	return userID
}

// userRules 返回指定账号的规则快照；未配置账号级覆盖时回退全局 Rules。
// 快照来自 KVStore 中的 JSON，反序列化为副本，避免污染全局。
// （userRules returns the rules snapshot for a user, falling back to global Rules when
// the account has no override; the snapshot is a deserialized copy.）
// userRules 返回账号级规则快照（账号级覆盖优先，否则返回全局配置的堆副本）。
// 关键不变量：
//  1. 始终返回堆分配的 *Rules，避免调用方通过 &userRules(userID).X 取到悬垂指针（此前反序列化分支返回局部变量地址，属未定义行为）。
//  2. 无账号级覆盖时返回全局 m.Rules 的副本而非其地址，避免 SetXxxConfigFor 改账号级配置时副作用改写全局（§全局指针副作用）。
//
// English: returns the account's rules snapshot (per-user override first, else a heap copy of global).
// Invariants: (1) always heap-allocated so &userRules(userID).X is never dangling; (2) when there is no
// per-user override we return a COPY of global (not its address) so account-scoped setters never mutate the
// global rules as a side effect.
// storedUserRules 读取账号自身已持久化的规则快照（不含回退）；无覆盖或解析失败返回 (nil,false)。
// §2026-09-07 多账号实盘：供 GetQMTConfigFor 等区分「账号自身覆盖」与「回退」，实现逐账号实盘配置。
// English: reads an account's own persisted rules snapshot without fallbacks — lets per-account
// readers (e.g. QMT config) tell "account override exists" apart from "fall back".
func (m *Manager) storedUserRules(userID string) (*Rules, bool) {
	if m.store == nil || userID == "" {
		return nil, false
	}
	m.mu.RLock()
	raw, ok := m.store.GetConfig(userID, perUserKey)
	m.mu.RUnlock()
	if !ok || raw == "" {
		return nil, false
	}
	r := new(Rules)
	if err := json.Unmarshal([]byte(raw), r); err != nil {
		log.Printf("[config] 账号 %s 配置反序列化失败, 回退全局: %v", userID, err)
		return nil, false
	}
	return r, true
}

// userRules 返回指定账号的规则快照（账号级覆盖优先，否则回退系统级键/全局副本）。
func (m *Manager) userRules(userID string) *Rules {
	if m.store == nil || userID == "" {
		return m.Get()
	}
	if r, ok := m.storedUserRules(userID); ok {
		return r
	}
	// §7.5.1 owner 2026-12-16 补充：账号级配置缺省统一对齐 admin（运营账号）当前生效值。
	// 本账号未落过账号级配置时，先取 admin stored 作为模板基线，再退历史系统级/全局。
	if oid := m.ownerOf(userID); oid != "" && oid != userID {
		if r, ok := m.storedUserRules(oid); ok {
			return r
		}
	}
	// §回退系统级覆盖：历史版本曾把账号级配置写到 userID="" 的键下。
	// 若本账号无独立覆盖，则回退到系统级键，避免配置在重启/重载后“丢失”
	// （表现为开关被自动关闭）。这属于兼容回退，不影响正常账号级覆盖优先级。
	// English: fall back to the system-level (empty userID) override so legacy
	// configs written under "" are still honored and survive restarts.
	if r, ok := m.storedUserRules(""); ok {
		return r
	}
	cp := new(Rules)
	m.mu.RLock() // §0925EVE-D1：拷贝全局快照须在 RLock 内，与 Load 的指针发布配对
	*cp = *m.rules
	m.mu.RUnlock()
	return cp
}

// setConfigVerifiedLocked §0926E2E-W1B（2026-09-26 全量审计批，owner 令按推荐执行）：
// 账号级 KV 持久化的**统一自证出口**——SetConfig 写完立刻 GetConfig 复读并逐字节比对，
// 写失败或复读不匹配一律返回 error。背景：旧 saveUserRules/SetD1/SetLongShort 三处都是
// "SetConfig 出错只 log 照回 200"，前端显示"已保存"、磁盘没落——正是 §ROBUST 明令消灭的
// "降级报成功"家族；口径仿 §0926ROT 写后复读自证。
// 锁纪律：调用方必须已持有 m.mu 写锁（SetConfig/GetConfig 都走 store 自身互斥，
// 且经 m.mu 与读路径 RLock 互斥；本函数绝不再取 m.mu，防自死锁）。
// English: single verified-write exit for per-user KV persistence — re-read and
// byte-compare right after SetConfig; any mismatch is an error (killing the
// "swallow failure, still answer 200" family). Caller must already hold m.mu.
func (m *Manager) setConfigVerifiedLocked(userID, key string, data []byte) error {
	if err := m.store.SetConfig(userID, key, string(data)); err != nil {
		return fmt.Errorf("持久化失败: %w", err)
	}
	raw, ok := m.store.GetConfig(userID, key)
	if !ok {
		return fmt.Errorf("写后复读缺失该键（key=%s）", key)
	}
	if raw != string(data) {
		return fmt.Errorf("写后复读与写入不一致（key=%s，写入 %d 字节/复读 %d 字节）", key, len(data), len(raw))
	}
	return nil
}

// saveUserRules 将账号规则快照持久化到 KVStore，并做写后复读自证（§0926E2E-W1B 起返回 error：
// 序列化失败/落库失败/复读不匹配都不再吞错，调用方必须把失败如实透出到 HTTP 500）。
// （saveUserRules persists an account's rules snapshot to the KVStore with read-back verification;
// since §0926E2E-W1B it returns error instead of logging-and-forgetting.）
func (m *Manager) saveUserRules(userID string, r *Rules) error {
	if m.store == nil || userID == "" {
		return nil
	}
	data, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("账号 %s 配置序列化失败: %w", userID, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.setConfigVerifiedLocked(userID, perUserKey, data); err != nil {
		return fmt.Errorf("账号 %s 配置%w", userID, err)
	}
	return nil
}

// AccountKVRaw 返回账号级 KV 里某个配置键的**原始字节**与其是否存在
// （§0929CFG-HIST：账号级配置的写前快照/字段级 diff 必须拿原始文档，不能拿反序列化再
// 序列化过的副本——那样"快照"与"当前值"会因字段顺序/缺省省略而产生一堆假差异行）。
// English: raw bytes of one account-level KV config document (for snapshot/diff), so the two
// compared sides are byte-homomorphic rather than re-serialized copies.
func (m *Manager) AccountKVRaw(userID, key string) ([]byte, bool) {
	if m.store == nil || userID == "" || key == "" {
		return nil, false
	}
	m.mu.RLock()
	raw, ok := m.store.GetConfig(userID, key)
	m.mu.RUnlock()
	if !ok || raw == "" {
		return nil, false
	}
	return []byte(raw), true
}

// SetAccountKVRaw 原样写入账号级某个配置键（回滚恢复专用），带写后复读自证。
// 与 saveUserRules / SetD1ConfigFor 的区别只在"不再序列化"：回滚必须把快照字节原样放回，
// 否则回滚本身就成了一次改写。写失败/复读不匹配一律返回 error 透出（同 §0926E2E-W1B 口径）。
// English: writes exact bytes into one account KV slot with read-back verification — used by
// rollback, where re-serializing would itself be a mutation.
func (m *Manager) SetAccountKVRaw(userID, key string, data []byte) error {
	if m.store == nil {
		return fmt.Errorf("账号级配置存储不可用")
	}
	if userID == "" || key == "" {
		return fmt.Errorf("需要账号与配置键")
	}
	// 先验 JSON 合法：回滚载荷来自磁盘，坏文件不该把该键整键写坏
	// （读侧解析失败会静默回退全局，用户看到的是"回滚没生效"而不是"回滚失败"）。
	var probe any
	if err := json.Unmarshal(data, &probe); err != nil {
		return fmt.Errorf("快照内容不是合法 JSON: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.setConfigVerifiedLocked(userID, key, data); err != nil {
		return fmt.Errorf("账号 %s 配置键 %s 回滚%w", userID, key, err)
	}
	return nil
}

// Get 返回当前全局规则配置指针。
// §0925EVE-D1：本方法是 rules 指针的**唯一全局读口径**（原导出字段 Rules 转私有），
// RLock 只保证「取到的指针」与 Watch/Load 的指针发布无竞态；返回的仍是活体指针，
// 跨 goroutine 逐字段读热更新敏感字段请继续走 §CFGSMASH 的拷贝式 getter。
// English: the single accessor for the global rules pointer, read under RLock so it can
// never race with hot-reload publication.
func (m *Manager) Get() *Rules {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.rules
}

// GetRulesFor 返回指定账号的交易规则快照（账号级覆盖优先，否则全局）。
// English: returns the trading-rules snapshot for a user (per-user override first, else global).
func (m *Manager) GetRulesFor(userID string) *Rules {
	if m.store == nil || userID == "" {
		return m.Get() // §0925EVE-D1：统一走加锁访问器，不再裸读字段
	}
	return m.userRules(userID)
}

// GetStrategyConfigFor 返回运营数据归属账号（管理员）的策略参数（运营配置系统级共享）。
// §N-4/§CFGSMASH-concurrency（2026-09-22 傍晚批）：与 GetStrategyConfig 同口径，返回**快照
// 拷贝的指针**而非内部活体——store 未注入时 userRules 直接回别名 m.Rules，旧写法等于把全局
// Rules.Strategy 的活体指针交给打分循环跨 goroutine 持有。拷贝语义钉死在方法上，调用方零改动。
// English: per-owner strategy config, returned as a pointer to a snapshot COPY (never the live
// internal field) so long-held pointers cannot race the config writers.
func (m *Manager) GetStrategyConfigFor(userID string) *StrategyConfig {
	r := m.userRules(m.ownerOf(userID))
	cp := r.Strategy
	return &cp
}

// SetStrategyConfigFor 更新运营数据归属账号（管理员）的策略参数并持久化（系统级共享）。
// §CFGSMASH-concurrency：无 store 的 fallback 分支旧实现裸写 m.Rules.Strategy 不持 m.mu
// （三轮补强锤实的不对称锁遗漏），现补锁 + 统一盖 §中-6 版本戳。HTTP 管理端整份 POST 的
// 全量替换语义暂保留（见 N-4 报告的同族漏网清单），但不再是无锁裸写。
// English: per-owner full-replace writer; the no-store fallback branch now takes m.mu (it was an
// unguarded cross-goroutine write) and stamps the mid-6 version.
// §0926E2E-W1B：返回 error（持久化失败如实透出，HTTP 端点据此回 500）。
func (m *Manager) SetStrategyConfigFor(userID string, cfg *StrategyConfig) error {
	if cfg == nil {
		return fmt.Errorf("策略配置为空，未保存")
	}
	oid := m.ownerOf(userID)
	next := *cfg
	next.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano) // §中-6 任何服务端写入都推进版本
	if m.store == nil || oid == "" {
		m.mu.Lock()
		m.rules.Strategy = next
		m.mu.Unlock()
		return m.Save()
	}
	r := m.userRules(oid)
	r.Strategy = next
	return m.saveUserRules(oid, r)
}

// SetSchedulerHithinkKey §PRECALC（2026-11-11 owner）／§HITHINK-WIRING（2026-11-13 owner 修复）：
// 把同花顺 API key 落进运营归属账号的 per-user 调度配置（前台 admin 可见可改，回显走这里），
// **同时**同步进全局调度配置（config.json 顶层 rules.scheduler.hithink_api_key）并落盘。
// 为什么必须双写：worker 拉起 hithink-sync 子进程注入凭据走的是**全局**字段
// （worker.go:1379 的 cfg.HithinkKey 来自全局 rules.scheduler），旧实现只写 per-user 会令
// ① THS 扒取实际拿不到 key（ths_* 数据回补失效）；② per-user 值未落盘到全局 config.json，
// 进程重启即丢、需重存。运营归属账号（owner）的 key 即平台级 key，双写语义一致。
// researchd 30s tick 重读 config.json 热生效。English: dual-write (per-user + global) so the
// scheduler's hithink-sync injection source is actually populated.
func (m *Manager) SetSchedulerHithinkKey(userID, key string) error {
	oid := m.ownerOf(userID)
	r := m.userRules(oid)
	r.Scheduler.HithinkKey = key
	if err := m.saveUserRules(oid, r); err != nil {
		return err
	}
	// 同步进全局调度配置（hithink_sync 注入凭据的唯一来源），并原子落盘 config.json。
	m.mu.Lock()
	m.rules.Scheduler.HithinkKey = key
	m.mu.Unlock()
	if err := m.Save(); err != nil {
		return err
	}
	// §HITHINK-KEY-SINGLE（owner 2026-11-20）：主进程内的 data.NewHithinkClient() 只读环境变量，
	// 所以「保存即生效」还必须把新 key 写进进程环境——否则要重启 quant 才能让行情第一顺位/
	// 涨停池/资金流快照用上新 key（用户视角就是"配了没用"）。空值表示撤销：一并清掉环境变量，
	// 免得撤销后旧 key 仍被主进程持有。
	// ⚠️ 字符串必须与 data.HithinkAPIKeyEnv 同值（config 不 import data，避免包循环；门禁有锁）。
	if key == "" {
		_ = os.Unsetenv("HITHINK_FINANCE_API_KEY")
	} else {
		_ = os.Setenv("HITHINK_FINANCE_API_KEY", key)
	}
	return nil
}

// GetSchedulerHithinkKey 返回运营归属账号配置的同花顺 key（空串=未配置）。
func (m *Manager) GetSchedulerHithinkKey(userID string) string {
	return m.userRules(m.ownerOf(userID)).Scheduler.HithinkKey
}

// GetLLMConfigFor 返回运营数据归属账号（管理员）的 LLM 配置（运营配置系统级共享）。
//
// §警告 返回的是**内部结构的指针**，不是拷贝：调用方必须**立即取值拷贝**再使用，
// 更不能通过它写字段（那样会绕过持久化，只在内存里生效，进程重启即丢）。
// 需要改配置一律走 SetLLMConfigFor（传值拷贝进去）。
// English: returns a pointer INTO the live config — copy the value out immediately and never
// mutate through it; all writes must go through SetLLMConfigFor.
func (m *Manager) GetLLMConfigFor(userID string) *LLMConfig {
	return &m.userRules(m.ownerOf(userID)).LLM
}

// ConfigOwnerID 返回该账号的运营数据归属账号：所有账号的 LLM / 量化 / 看板配置都写入
// 归属账号名下（见 ownerOf）。管理端在改某个账号的 LLM 配置前必须据此判断"这次写入到底
// 会不会改变全局运行时配置"——归属账号就是运营账号时，它与设置页改的是同一份配置，
// 就必须走同一套「探测 → 热切换 → 落库」，否则会出现"管理端改了不生效"的第二个入口。
// English: resolves which account actually owns the config; used by the admin endpoint to tell
// whether a write touches the global runtime LLM config (and therefore must hot-apply too).
func (m *Manager) ConfigOwnerID(userID string) string {
	return m.ownerOf(userID)
}

// SetLLMConfigFor 更新运营数据归属账号（管理员）的 LLM 配置并持久化（系统级共享）。
// §0926E2E-W1B：返回 error（持久化失败/写后复读不匹配如实透出）。
func (m *Manager) SetLLMConfigFor(userID string, cfg *LLMConfig) error {
	oid := m.ownerOf(userID)
	if m.store == nil || oid == "" {
		m.mu.Lock() // §0925EVE-D1：全局回退分支写活体字段补锁（与 §CFGSMASH setter 同口径）
		m.rules.LLM = *cfg
		m.mu.Unlock()
		return m.Save()
	}
	r := m.userRules(oid)
	r.LLM = *cfg
	return m.saveUserRules(oid, r)
}

// StoredLLMConfig 返回该账号（解析到运营归属账号）是否显式保存过 LLM 配置及其快照。
// 供启动装配区分「UI 真实保存过」与「无保存回退全局」——§UI-AUTHORITATIVE 修复：
// 设置页保存过的配置重启后必须优先于环境变量，不再被 NSSM 里硬编码的旧 LLM_* 顶掉。
// English: reports whether the account (resolved to its operator owner) explicitly saved an
// LLM config, plus the snapshot; used to give UI-saved config precedence over env at startup.
func (m *Manager) StoredLLMConfig(userID string) (*LLMConfig, bool) {
	oid := m.ownerOf(userID)
	if m.store == nil || oid == "" {
		return nil, false
	}
	if r, ok := m.storedUserRules(oid); ok {
		cp := r.LLM // 拷贝返回，避免调用方改写内存快照
		return &cp, true
	}
	return nil, false
}

// GetQMTConfigFor 返回指定账号的 QMT 实盘配置（§2026-09-07 多账号实盘）。
// 解析优先级：① 账号自身覆盖 → ② 运营账号覆盖（存量单账号行为：所有账号共享运营账号配置）
// → ③ 全局 rules.qmt。引擎构建/热同步（registry.go:706、engine.go syncAccountConfig）按此
// 取每账号独立 gateway/token/资金，逐账号独立下单。
// English: returns an account's QMT live-trading config — account override first, then the operator's
// (legacy single-account behavior), then global. Every engine's controller is wired from this so each
// account can trade against its own gateway/capital.
// GoldLiveEnabledFor 账号是否自己打开了黄金实盘（缺省 false＝关）。
// 只回答"这个账号想不想"，**是否真的放行**还要看平台白名单（见 engine/server 的
// tradableLiveFor）：把两件事分开，读面上才能回答"是他没开还是平台没批"。
func (m *Manager) GoldLiveEnabledFor(userID string) bool {
	q := m.GetQMTConfigFor(userID)
	return q != nil && q.GoldLiveEnabled
}

// GoldLiveApprovedFor 该账号是否在平台黄金白名单里（缺省空表＝谁都不批）。
func (m *Manager) GoldLiveApprovedFor(userID string) bool {
	return m.Get().Runtime.GoldLiveApproved(userID)
}

// GetQMTConfigFor 返回指定账号的 QMT 实盘配置（账号未覆盖时回退全局）。
func (m *Manager) GetQMTConfigFor(userID string) *QMTConfig {
	if m.store == nil || userID == "" {
		return &m.Get().QMT // §0925EVE-D1：指针经加锁访问器取得，字段地址跟随该快照不变
	}
	if r, ok := m.storedUserRules(userID); ok {
		return &r.QMT
	}
	if oid := m.ownerOf(userID); oid != "" && oid != userID {
		if r, ok := m.storedUserRules(oid); ok {
			return &r.QMT
		}
	}
	return &m.Get().QMT
}

// StoredQMTConfigFor 返回该账号**自己落过盘**的 QMT 配置（第二返回值 false=它没有自己的文档，
// 现在读到的都是继承来的：运营账号覆盖或全局 rules.qmt）。§TOKEN-PERAACCT（2026-10-30）
// 专用于配置写面判断"这份凭证是不是这个账号自己的"——继承来的实盘钥匙绝不允许被顺手抄进
// 该账号的快照（一次保存就把生产凭证扩散到一个新账号，正是 10-30 现网七个账号共用一把的成因）。
// English: returns the account's own persisted QMT config (bool=false ⇒ it has none and is reading
// an inherited one); used by the config-write surface to refuse cloning inherited credentials.
func (m *Manager) StoredQMTConfigFor(userID string) (QMTConfig, bool) {
	if m.store == nil || userID == "" {
		return m.Get().QMT, false
	}
	r, ok := m.storedUserRules(userID)
	if !ok {
		return QMTConfig{}, false
	}
	return r.QMT, true
}

// SetQMTConfigFor 更新指定账号的 QMT 实盘配置并持久化到该账号的规则快照（5s 热加载生效）。
// §2026-09-07 从「运营账号系统级共享」改为「按账号落库」：管理员经
// /api/admin/users/{id}/config/qmt 逐账号配置；账号所有者经 /api/config/qmt 配自己的。
// 调用方负责校验取值合法性（mode/price_type 枚举、白名单过滤等），这里只做落库。
// English: persists an account's QMT live-trading config to that account's rules snapshot
// (hot-reloaded within 5s). Callers must validate enum/whitelist values — this method only stores.
// §0926E2E-W1B：返回 error（含写后复读自证），applySetQMTConfig 据此回 500——
// 旧行为"写失败只 log 照回 200"会让安全参数（enabled/熔断/预算）磁盘没落而前端显示已保存，
// 重启即回退旧值。
func (m *Manager) SetQMTConfigFor(userID string, cfg *QMTConfig) error {
	if m.store == nil || userID == "" {
		m.mu.Lock() // §0925EVE-D1：无 store 全局回退分支写活体字段补锁
		m.rules.QMT = *cfg
		m.mu.Unlock()
		return m.Save()
	}
	r := m.userRules(userID)
	r.QMT = *cfg
	return m.saveUserRules(userID, r)
}

// SetPaperStrategyFor 更新指定账号的模拟盘战法准入配置（§SIGNAL_CONTROLLER P3：
// rules.paper.strategies 白名单 + rules.paper.blacklist 个股黑名单），仅改这两个字段、
// 其余 paper 配置保持原值，落该账号规则快照（信号控制器 paper 通道 5s 内读到新值）。
// 调用方负责白名单条目合法性校验（knownStrategyIDSet），这里只做落库。
// English: persists an account's paper-side strategy admission (whitelist + code blacklist),
// leaving the rest of rules.paper untouched; the signal controller picks it up on its next feed.
// §0926E2E-W1B：返回 error（持久化失败如实透出）。
func (m *Manager) SetPaperStrategyFor(userID string, strategies, blacklist []string) error {
	if m.store == nil || userID == "" {
		m.mu.Lock() // §0925EVE-D1：全局回退分支写活体字段补锁
		m.rules.Paper.Strategies = strategies
		m.rules.Paper.Blacklist = blacklist
		m.mu.Unlock()
		return m.Save()
	}
	r := m.userRules(userID)
	r.Paper.Strategies = strategies
	r.Paper.Blacklist = blacklist
	return m.saveUserRules(userID, r)
}

// SetPaperConfigFor §F-4（20260917 缺陷修复批）：按回调局部更新指定账号的 rules.paper
// （总开关/自动卖出/单笔资金/初始资金/做空侧参数等），战法白名单与黑名单不经此路径
// （走 SetPaperStrategyFor，语义已独立）。store 缺席时落全局快照（测试/单文件部署）。
// English: §F-4 — mutator-style partial update of an account's rules.paper (master switch,
// auto-sell, sizing, short-side params); strategies/blacklist keep their dedicated setter.
// §0926E2E-W1B：返回 error（持久化失败/写后复读不匹配如实透出）。
func (m *Manager) SetPaperConfigFor(userID string, mutate func(*PaperConfig)) error {
	if mutate == nil {
		return nil
	}
	if m.store == nil || userID == "" {
		m.mu.Lock() // §0925EVE-D1：全局回退分支的 mutate 持锁执行，与 Save 的 RLock marshal 配对
		mutate(&m.rules.Paper)
		m.mu.Unlock()
		return m.Save()
	}
	r := m.userRules(userID)
	mutate(&r.Paper)
	return m.saveUserRules(userID, r)
}

// GetD1ConfigFor 返回运营数据归属账号（管理员）的 D1 事件匹配规则（运营配置系统级共享）。
func (m *Manager) GetD1ConfigFor(userID string) *D1Config {
	oid := m.ownerOf(userID)
	if m.store == nil || oid == "" {
		return m.GetD1Config() // §0925EVE-D1：统一走加锁访问器
	}
	m.mu.RLock()
	raw, ok := m.store.GetConfig(oid, perUserD1Key)
	m.mu.RUnlock()
	if !ok || raw == "" {
		return m.GetD1Config()
	}
	var d D1Config
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		log.Printf("[config] 账号 %s D1 配置反序列化失败, 回退全局: %v", oid, err)
		return m.GetD1Config()
	}
	normalizeD1(&d)
	return &d
}

// SetD1ConfigFor 更新运营数据归属账号（管理员）的 D1 规则并持久化（系统级共享）。
// §0926E2E-W1B：返回 error，且落库走 setConfigVerifiedLocked 写后复读自证（旧写法 SetConfig
// 出错只 log 照回 200，属"降级报成功"家族）。
func (m *Manager) SetD1ConfigFor(userID string, cfg *D1Config) error {
	oid := m.ownerOf(userID)
	if m.store == nil || oid == "" {
		m.mu.Lock() // §0925EVE-D1：D1 指针整体替换是发布动作，必须持锁（与 Load 同口径）
		m.d1 = cfg
		m.mu.Unlock()
		return m.Save()
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("账号 %s D1 配置序列化失败: %w", oid, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.setConfigVerifiedLocked(oid, perUserD1Key, data); err != nil {
		return fmt.Errorf("账号 %s D1 配置%w", oid, err)
	}
	return nil
}

// GetLongShortConfigFor 返回运营数据归属账号（管理员）的做多/做空开关（运营配置系统级共享，
// 默认做多开/做空关）。
func (m *Manager) GetLongShortConfigFor(userID string) LongShortConfig {
	def := LongShortConfig{LongEnabled: true, ShortEnabled: false}
	oid := m.ownerOf(userID)
	if m.store == nil || oid == "" {
		return def
	}
	m.mu.RLock()
	raw, ok := m.store.GetConfig(oid, perUserLongShortKey)
	m.mu.RUnlock()
	if !ok || raw == "" {
		return def
	}
	var c LongShortConfig
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		log.Printf("[config] 账号 %s 做多/做空配置反序列化失败, 回退默认: %v", oid, err)
		return def
	}
	return c
}

// SetLongShortConfigFor 更新运营数据归属账号（管理员）的做多/做空开关并持久化（系统级共享）。
// §0926E2E-W1B：返回 error，且落库走 setConfigVerifiedLocked 写后复读自证。
func (m *Manager) SetLongShortConfigFor(userID string, c LongShortConfig) error {
	oid := m.ownerOf(userID)
	if m.store == nil || oid == "" {
		return nil
	}
	data, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("账号 %s 做多/做空配置序列化失败: %w", oid, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.setConfigVerifiedLocked(oid, perUserLongShortKey, data); err != nil {
		return fmt.Errorf("账号 %s 做多/做空配置%w", oid, err)
	}
	return nil
}

// perUserBoardFilterKey 每账号板块过滤三开关在 KVStore 中的键（2026-11-10 owner 需求）。
// 独立小节落 auth.json 的 per-user 配置存储（与 quant_config_longshort_v1 同一册账、各占一键），
// 不写进 quant_config_json_v1 那份 Rules 快照——避免破坏既有键的解析与快照/回滚语义。
// English: per-account board-filter toggles live in their own KV key inside the same per-user
// config document; the existing quant_config_json_v1 Rules snapshot is untouched.
const perUserBoardFilterKey = "quant_config_boardfilter_v1"

// BoardFilterConfig 每账号板块过滤三开关（2026-11-10 owner 需求）。
// 语义：true＝该板块照常显示/参与交易推荐与提醒；false＝在交易推荐卡（/api/signals 及其
// 信号卡）与交易提醒（消息中心）两个 surfaces 过滤该板块的个股。
// （BoardFilterConfig holds the per-account STAR/ChiNext/BSE filter switches.）
type BoardFilterConfig struct {
	// 科创板（688/689 开头）
	StarEnabled bool `json:"star_enabled"`
	// 创业板（300/301 开头）
	ChiNextEnabled bool `json:"chinext_enabled"`
	// 北交所（43/83/87/88/92 及以 4/8 开头）
	BseEnabled bool `json:"bse_enabled"`
}

// DefaultBoardFilterConfig 出厂态：三个板块全开（未配置过开关的账号行为与从前一致）。
func DefaultBoardFilterConfig() BoardFilterConfig {
	return BoardFilterConfig{StarEnabled: true, ChiNextEnabled: true, BseEnabled: true}
}

// StockBoardOf 板块判定的**统一工具函数**（2026-11-10 owner 需求：前后端共用一份判定口径，
// 前端镜像实现见 web/src/utils/boardFilter.js，两处必须同判——漂了就会出现"后端滤了前端又放回
// 来"或反向漏网）。
// 参数 code 兼容 "688001.SH"（带市场后缀）与 "688001"（裸六位）两种形态。
// 返回 "star"（科创板：688/689 开头）/ "chinext"（创业板：300/301 开头）/
// "bse"（北交所：43/83/87/88/92 明确列出，另按 owner 口径以 4/8 开头整体归入）/ ""（主板/未知）。
func StockBoardOf(code string) string {
	// 去掉 .SH/.SZ/.BJ 等市场后缀，取连续数字前缀
	s := code
	if i := strings.IndexByte(s, '.'); i >= 0 {
		s = s[:i]
	}
	n := 0
	for n < len(s) && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	p := s[:n]
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "688") || strings.HasPrefix(p, "689") {
		return "star"
	}
	if strings.HasPrefix(p, "300") || strings.HasPrefix(p, "301") {
		return "chinext"
	}
	if p[0] == '4' || p[0] == '8' || strings.HasPrefix(p, "92") {
		return "bse"
	}
	return ""
}

// Allows 该代码是否通过板块过滤（板内开关关闭即拦；主板/未知代码不受开关影响恒放行）。
func (c BoardFilterConfig) Allows(code string) bool {
	switch StockBoardOf(code) {
	case "star":
		return c.StarEnabled
	case "chinext":
		return c.ChiNextEnabled
	case "bse":
		return c.BseEnabled
	}
	return true
}

// GetBoardFilterConfigFor 返回运营数据归属账号的板块过滤三开关（运营配置系统级共享，
// 与做多/做空开关同一归属口径；未配置时三板块全开）。
func (m *Manager) GetBoardFilterConfigFor(userID string) BoardFilterConfig {
	def := DefaultBoardFilterConfig()
	oid := m.ownerOf(userID)
	if m.store == nil || oid == "" {
		return def
	}
	m.mu.RLock()
	raw, ok := m.store.GetConfig(oid, perUserBoardFilterKey)
	m.mu.RUnlock()
	if !ok || raw == "" {
		return def
	}
	var c BoardFilterConfig
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		log.Printf("[config] 账号 %s 板块过滤配置反序列化失败, 回退默认(全开): %v", oid, err)
		return def
	}
	return c
}

// SetBoardFilterConfigFor 更新运营数据归属账号的板块过滤三开关并持久化（写后复读自证，
// 与做多/做空开关同姿势）。
func (m *Manager) SetBoardFilterConfigFor(userID string, c BoardFilterConfig) error {
	oid := m.ownerOf(userID)
	if m.store == nil || oid == "" {
		return nil
	}
	data, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("账号 %s 板块过滤配置序列化失败: %w", oid, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.setConfigVerifiedLocked(oid, perUserBoardFilterKey, data); err != nil {
		return fmt.Errorf("账号 %s 板块过滤配置%w", oid, err)
	}
	return nil
}

// GetStrategyConfig 返回全局策略参数配置（无账号隔离时使用）。
// §N-4/§CFGSMASH-concurrency（2026-09-22 傍晚批）：本 getter 起返回**快照拷贝的指针**，
// 不再别名内部活体 —— 旧实现 `return &m.Rules.Strategy` 让跨 goroutine 的持有者
// （combat_agent 打分循环、engine registry）与 setter 的裸写构成数据 race；拷贝语义下
// 调用方可自由解引用/长期持有，看到的热更新由 config.json fsnotify 通道（Agent.StartHotReload）
// 与 registry 指纹重建保证，不依赖别名实时透写。签名保持 *StrategyConfig，波及面为零。
// English: returns a pointer to a SNAPSHOT COPY (not the live internal field) — holders may
// dereference/retain across goroutines without racing the setters.
func (m *Manager) GetStrategyConfig() *StrategyConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cp := m.rules.Strategy
	return &cp
}

// StrategyConfigSnapshot 返回全局策略参数配置的深拷贝值（推荐的新读取入口，语义与
// GetStrategyConfig 相同，命名上明确"这是快照"）。
// English: value-form snapshot of the global strategy config (preferred new read entry).
func (m *Manager) StrategyConfigSnapshot() StrategyConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.rules.Strategy
}

// ErrStrategyVersionConflict §中-6 乐观锁哨兵：写请求携带的 updated_at 与服务端当前版本
// 不一致（另一个管理员先落了一步）时 MergeStrategyConfig 返回本错误，handler 映射为 409。
// English: sentinel for the §mid-6 optimistic-lock conflict (client base version != server).
var ErrStrategyVersionConflict = errors.New("strategy config version conflict")

// SetStrategyConfig 更新全局策略参数并持久化到文件（**全量替换**语义，供内部程序化入口
// 使用，如寻优一键应用 optimizations.go）。
// §CFGSMASH-concurrency 补锁：旧实现裸写 `m.Rules.Strategy = *cfg` 不持 m.mu，而同文件
// 其余 6 处 setter 是加锁的——加锁不对称属遗漏而非设计（三轮补强锤实）。HTTP 端点不再走
// 本方法（改走 MergeStrategyConfig 稀疏 merge），但保留全量语义给"构造完整快照后落盘"的调用方。
// English: full-replace global strategy config under m.mu (internal programmatic entry; the
// HTTP endpoint now uses MergeStrategyConfig instead).
func (m *Manager) SetStrategyConfig(cfg *StrategyConfig) {
	if cfg == nil {
		return
	}
	m.mu.Lock()
	next := *cfg
	next.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano) // §中-6 服务端统一盖版本戳
	m.rules.Strategy = next
	m.mu.Unlock()
	m.Save()
}

// MergeStrategyConfig §N-4（2026-09-22 傍晚批 §CFGSMASH）稀疏 merge 写入口：
// 只更新 patch 中出现的键，未出现的键保留旧值——修复「前端一次失败加载 + 一次整份保存 =
// 五套战法阈值落 0 且已落库、重启救不回」的写端点半边（§LLM 族已钉过"缺失/空值不得折叠成
// 写 0"，strategy 端点是该族漏网）。判定粒度=**逐字段递归**（JSON 语义深合并）：
//  1. 当前配置 marshal 成 map 基底，patch（body 顶层键→原始 JSON）逐层覆盖——
//     对象遇对象递归合并，标量/数组整体替换；
//  2. 合并结果 typed-unmarshal 回 StrategyConfig：body 里的未知键被自然丢弃，等效白名单，
//     无需手写反射或字段清单（战法分组以后增删字段这里零维护）；
//  3. updated_at 为服务端专属字段：从 patch 剔除、由本方法盖戳，body 值只作 §中-6 版本比对。
//
// baseVersion（客户端 GET 到的 updated_at）非空且与服务端不一致 → 返回 (当前快照,
// ErrStrategyVersionConflict)，**不落盘**；baseVersion 为空 = 不比对（兼容旧调用方/脚本直 POST）。
// 全程持 m.mu（写侧互斥 + 与快照读配对），落盘 Save 在锁外（与 SetSchedulerConfig 同范式）。
// English: sparse-merge writer for the global strategy config — only keys present in `patch`
// are updated (object-into-object merges recursively; scalars/arrays replace wholesale; unknown
// keys are dropped by the final typed unmarshal). baseVersion implements the §mid-6 optimistic
// lock: mismatch => ErrStrategyVersionConflict without persisting.
func (m *Manager) MergeStrategyConfig(patch map[string]json.RawMessage, baseVersion string) (StrategyConfig, error) {
	delete(patch, "updated_at") // 版本字段服务端所有：body 值只用于比对，绝不参与 merge
	m.mu.Lock()
	cur := m.rules.Strategy
	if baseVersion != "" && cur.UpdatedAt != "" && baseVersion != cur.UpdatedAt {
		m.mu.Unlock()
		return cur, ErrStrategyVersionConflict
	}
	// ① 当前值 → map 基底（json round-trip，保证与 patch 同域可递归合并）
	baseMap := map[string]any{}
	if raw, err := json.Marshal(cur); err == nil {
		if err := json.Unmarshal(raw, &baseMap); err != nil {
			m.mu.Unlock()
			return cur, fmt.Errorf("当前策略配置序列化异常: %w", err)
		}
	}
	// ② patch 原始 JSON → any，任一顶层键 JSON 非法即 400（不吞、不带病落盘）
	patchMap := make(map[string]any, len(patch))
	for k, raw := range patch {
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			m.mu.Unlock()
			return cur, fmt.Errorf("字段 %s 不是合法 JSON: %w", k, err)
		}
		patchMap[k] = v
	}
	deepMergeAny(baseMap, patchMap)
	// ③ 合并结果回 typed struct：类型不符/结构非法 → 400，旧配置原样保留
	mergedRaw, err := json.Marshal(baseMap)
	if err != nil {
		m.mu.Unlock()
		return cur, fmt.Errorf("合并结果序列化失败: %w", err)
	}
	var next StrategyConfig
	if err := json.Unmarshal(mergedRaw, &next); err != nil {
		m.mu.Unlock()
		return cur, fmt.Errorf("策略参数校验失败: %w", err)
	}
	next.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	m.rules.Strategy = next
	m.mu.Unlock()
	m.Save()
	return next, nil
}

// GetEnhanceConfig 返回全局增强开关（rules.enhance）快照。
// English: returns the global enhance switches (rules.enhance).
func (m *Manager) GetEnhanceConfig() EnhanceConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.rules.Enhance
}

// GetSizingConfig 返回动态仓位/卖出加权配置（rules.sizing），零值字段按出厂默认补齐——
// 前端展示必须看到"实际生效值"，而不是配置文件里没写的 0。
// English: returns rules.sizing with factory defaults filled in, so the UI shows effective values.
func (m *Manager) GetSizingConfig() SizingConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.rules.Sizing.WithDefaults()
}

// MergeEnhanceConfig 稀疏 merge rules.enhance：只改 patch 中出现的键，未出现=保留旧值。
// English: sparse-merge writer for rules.enhance (absent keys keep the stored value).
func (m *Manager) MergeEnhanceConfig(patch map[string]json.RawMessage) (EnhanceConfig, error) {
	m.mu.Lock()
	base := m.rules.Enhance
	var next EnhanceConfig
	if err := mergeStructPatch(base, patch, &next); err != nil {
		m.mu.Unlock()
		return base, err
	}
	// §C4：技术过滤阈值/档位在写入口校验，非法值 400 而不是静默落库。
	if err := validateEnhance(&next); err != nil {
		m.mu.Unlock()
		return base, err
	}
	m.rules.Enhance = next
	m.mu.Unlock()
	m.Save()
	return next, nil
}

// MergeSizingConfig 稀疏 merge rules.sizing（与 Enhance 同一语义）。落盘保留"只写过的键"，
// 展示层由 GetSizingConfig 补默认。
// English: sparse-merge writer for rules.sizing; stored raw, defaults filled on read.
func (m *Manager) MergeSizingConfig(patch map[string]json.RawMessage) (SizingConfig, error) {
	m.mu.Lock()
	base := m.rules.Sizing
	var next SizingConfig
	if err := mergeStructPatch(base, patch, &next); err != nil {
		m.mu.Unlock()
		return base, err
	}
	m.rules.Sizing = next
	m.mu.Unlock()
	m.Save()
	return next, nil
}

// storedSizing 读取账号专用 sizing 原始值（无回退、不补默认）。
// §A0：专用键只存 SizingConfig，解析失败按“无专用配置”处理（读侧继续回退旧账号/全局），
// 不让一份坏文件把该账号的仓位配置整块拉黑。
// English: reads the account's dedicated sizing document without fallback/defaults; a parse
// failure is treated as "no dedicated config" so the caller can fall back safely.
func (m *Manager) storedSizing(userID string) (SizingConfig, bool) {
	if m.store == nil || userID == "" {
		return SizingConfig{}, false
	}
	m.mu.RLock()
	raw, ok := m.store.GetConfig(userID, perUserSizingKey)
	m.mu.RUnlock()
	if !ok || raw == "" {
		return SizingConfig{}, false
	}
	var sc SizingConfig
	if err := json.Unmarshal([]byte(raw), &sc); err != nil {
		log.Printf("[config] 账号 %s sizing 专用键反序列化失败，回退旧配置: %v", userID, err)
		return SizingConfig{}, false
	}
	return sc, true
}

// accountRulesSnapshot 返回账号自身规则快照（账号键优先，兼容历史系统级 "" 键），无覆盖返回 nil。
// 与 userRules 的区别：这里不返回全局副本，调用方需要区分“账号有覆盖”与“纯全局”。
// English: returns the account's own rules snapshot (per-account key, then legacy system-level
// key), or nil when there is no account override — callers need to tell override from global.
func (m *Manager) accountRulesSnapshot(userID string) *Rules {
	if m.store == nil || userID == "" {
		return nil
	}
	if r, ok := m.storedUserRules(userID); ok {
		return r
	}
	if r, ok := m.storedUserRules(""); ok {
		return r
	}
	return nil
}

// sizingBaseRaw 返回账号 sizing 的原始基准（专用键 → 账号旧 sizing → 全局），不补默认。
// 返回值 dedicated 表示是否存在账号专用键，供 API 回显 sizing_scope/是否有覆盖。
// English: raw sizing base (dedicated key → account legacy sizing → global) without defaults.
func (m *Manager) sizingBaseRaw(userID string) (sc SizingConfig, acct *Rules, dedicated bool) {
	if v, ok := m.storedSizing(userID); ok {
		return v, m.accountRulesSnapshot(userID), true
	}
	if a := m.accountRulesSnapshot(userID); a != nil {
		return a.Sizing, a, false
	}
	// §7.5.1 补充：账号未存 sizing 时默认对齐 admin（ownerOf）当前生效账号级 sizing。
	// dedicated 仍为 false：admin 继承来的值不是本账号的专用覆盖。
	if oid := m.ownerOf(userID); oid != "" && oid != userID {
		if v, ok := m.storedSizing(oid); ok {
			return v, m.accountRulesSnapshot(oid), false
		}
		if a := m.accountRulesSnapshot(oid); a != nil {
			return a.Sizing, a, false
		}
	}
	m.mu.RLock()
	sc = m.rules.Sizing
	m.mu.RUnlock()
	return sc, nil, false
}

// legacySizingBridgeLog 记录“旧 position 字段被桥接为 sizing 上限”的日级证据。
// 只在读到百分数写法（>1）时记录一次/账号/日，避免每 5 秒刷一行。
var (
	legacySizingBridgeMu  sync.Mutex
	legacySizingBridgeDay = map[string]string{}
)

// logLegacySizingBridge 记一行"旧 position 字段被桥接成 sizing 上限"的日级证据。
//
// 只在 legacy>1（百分数写法）时记，且**每个账号每天至多一行**：这条日志的读者是运维，
// 目的是让人知道"你写的 30 被当成 30% 归一成了 0.30"，而不是让人在 5 秒轮询里刷屏。
// 归一化本身由调用方完成，本函数不改任何配置。
func logLegacySizingBridge(userID string, legacy, normalized float64) {
	if legacy <= 1 {
		return
	}
	day := time.Now().Format("2006-01-02")
	legacySizingBridgeMu.Lock()
	if legacySizingBridgeDay[userID] == day {
		legacySizingBridgeMu.Unlock()
		return
	}
	legacySizingBridgeDay[userID] = day
	legacySizingBridgeMu.Unlock()
	log.Printf("[config] §A0 总仓位上限桥接 账号=%s rules.position.max_total_position_pct=%.4g 按百分数归一为 %.4f（rules.sizing.max_total_position_pct 或账号专用键可显式覆盖）",
		userID, legacy, normalized)
}

// GetSizingConfigFor §A0 返回账号的 effective sizing 配置。
//
// 读取优先级：`quant_config_sizing_v1` 专用键 → 账号旧 `rules.sizing` → 全局 `rules.sizing` →
// 出厂默认。`max_total_position_pct<=0` 时在 `WithDefaults` **之前**回退账号/全局
// `rules.position.max_total_position_pct`，否则 0 会先被补成 0.80，旧字段永远读不到。
// 第二个返回值表示是否存在账号专用键（API 回显用），不影响配置内容。
// English: effective account sizing — dedicated key → account legacy sizing → global; the legacy
// position cap is bridged BEFORE WithDefaults so a zero never masks the old field.
func (m *Manager) GetSizingConfigFor(userID string) (SizingConfig, bool) {
	sc, acct, dedicated := m.sizingBaseRaw(userID)
	if sc.MaxTotalPositionPct <= 0 {
		legacy := 0.0
		if acct != nil {
			legacy = acct.Position.MaxTotalPositionPct
		}
		if legacy <= 0 {
			m.mu.RLock()
			legacy = m.rules.Position.MaxTotalPositionPct
			m.mu.RUnlock()
		}
		sc.MaxTotalPositionPct = NormalizeLegacyTotalPosPct(legacy)
		logLegacySizingBridge(userID, legacy, sc.MaxTotalPositionPct)
	}
	return sc.WithDefaults(), dedicated
}

// MergeSizingConfigFor §A0 稀疏 merge 账号级 sizing 并持久化到专用键。
//
// 基准取“当前 effective 原始值”（专用键 → 账号旧 sizing → 全局），只应用 patch 中出现的键；
// 然后整体写入 `quant_config_sizing_v1`。首次保存会把当前继承值物化到账号键，此后该账号
// sizing 独立于全局——这是 R2 账号独立的预期语义，面板与运维文档已注明。
// 落库走 setConfigVerifiedLocked：写失败/复读不一致如实返回 error，不静默成功。
// English: sparse-merge the account's sizing into the dedicated key. The base is the current
// effective raw value; the first save materializes the inherited values, after which the account
// is independent of global sizing (the R2 semantics). Persistence is read-back verified.
func (m *Manager) MergeSizingConfigFor(userID string, patch map[string]json.RawMessage) (SizingConfig, error) {
	if m.store == nil {
		return SizingConfig{}, fmt.Errorf("账号级配置存储不可用")
	}
	if userID == "" {
		return SizingConfig{}, fmt.Errorf("需要账号 ID")
	}
	base, _, _ := m.sizingBaseRaw(userID)
	var next SizingConfig
	if err := mergeStructPatch(base, patch, &next); err != nil {
		return base, err
	}
	// §SECTOR-FACTOR 写侧校验：幅度越界要吵（400），读侧 SectorFactorAmpOf 静默夹取。
	// 与同文件 MergeConceptConfig 的越界校验同姿势；enabled/observe 是 *bool 原样透传，不校验。
	// English: write-side amplitude validation (400 on out-of-range); the read side clamps silently.
	if next.SectorFactorAmp != nil {
		amp := *next.SectorFactorAmp
		if amp < 0.05 || amp > 0.50 {
			return base, fmt.Errorf("sizing.sector_factor_amp 超出范围 0.05-0.50（实际 %.3f）", amp)
		}
	}
	data, err := json.Marshal(next)
	if err != nil {
		return base, fmt.Errorf("sizing 序列化失败: %w", err)
	}
	m.mu.Lock()
	err = m.setConfigVerifiedLocked(userID, perUserSizingKey, data)
	m.mu.Unlock()
	if err != nil {
		return base, fmt.Errorf("账号 %s sizing 配置%w", userID, err)
	}
	return next, nil
}

// GetConceptConfig §C1-V2 返回全局概念库配置快照。
// English: §C1-V2 returns the global concept-library config snapshot.
func (m *Manager) GetConceptConfig() ConceptConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.rules.Concept
}

// MergeConceptConfig §C1-V2 稀疏 merge rules.concept（系统级，仅 admin 写）。
// English: §C1-V2 sparse-merges the system-level rules.concept section.
func (m *Manager) MergeConceptConfig(patch map[string]json.RawMessage) (ConceptConfig, error) {
	m.mu.Lock()
	base := m.rules.Concept
	var next ConceptConfig
	if err := mergeStructPatch(base, patch, &next); err != nil {
		m.mu.Unlock()
		return base, err
	}
	if next.MinCoveragePct < 0 || next.MinCoveragePct > 100 {
		m.mu.Unlock()
		return base, fmt.Errorf("concept.min_coverage_pct 超出范围 0-100（实际 %.2f）", next.MinCoveragePct)
	}
	if next.MaxStalenessHours < 0 || next.MaxStalenessHours > 720 {
		m.mu.Unlock()
		return base, fmt.Errorf("concept.max_staleness_hours 超出范围 0-720（实际 %d）", next.MaxStalenessHours)
	}
	m.rules.Concept = next
	m.mu.Unlock()
	m.Save()
	return next, nil
}

// mergeStructPatch 把 base 序列化成 map 后按 patch 深合并，再反序列化回 out（类型不符即报错）。
// English: deep-merges patch onto base's JSON map, then decodes back into out (type mismatch errors).
func mergeStructPatch(base any, patch map[string]json.RawMessage, out any) error {
	baseMap := map[string]any{}
	raw, err := json.Marshal(base)
	if err != nil {
		return fmt.Errorf("当前配置序列化异常: %w", err)
	}
	if err := json.Unmarshal(raw, &baseMap); err != nil {
		return fmt.Errorf("当前配置解析异常: %w", err)
	}
	patchMap := make(map[string]any, len(patch))
	for k, pr := range patch {
		var v any
		if err := json.Unmarshal(pr, &v); err != nil {
			return fmt.Errorf("字段 %s 不是合法 JSON: %w", k, err)
		}
		patchMap[k] = v
	}
	deepMergeAny(baseMap, patchMap)
	merged, err := json.Marshal(baseMap)
	if err != nil {
		return fmt.Errorf("合并结果序列化失败: %w", err)
	}
	if err := json.Unmarshal(merged, out); err != nil {
		return fmt.Errorf("配置校验失败: %w", err)
	}
	return nil
}

// deepMergeAny 递归合并 src 进 dst：两侧同为对象→逐键递归；否则 src 整体替换
// （数组与标量不做元素级合并——阈值数组这类字段半合更危险）。nil 值按"显式 null"处理，
// 由下游 typed-unmarshal 决定语义（数值字段 null 会被 Go json 忽略=保留旧值，不折叠成 0）。
// English: recursive JSON-map merge; object×object merges key-by-key, anything else replaces.
func deepMergeAny(dst, src map[string]any) {
	for k, sv := range src {
		if sm, ok := sv.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				deepMergeAny(dm, sm)
				continue
			}
		}
		dst[k] = sv
	}
}

// GetD1Config 返回全局 D1 事件匹配规则配置。
// §0925EVE-D1：d1 指针的唯一全局读口径（原导出字段 D1 转私有），RLock 保证与
// Watch/Load 的指针发布无竞态；返回活体指针，整体替换一律走 SetD1Config 族 setter。
// （GetD1Config returns the global D1 event-matching rules config under RLock.）
func (m *Manager) GetD1Config() *D1Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.d1
}

// SetSchedulerConfig 更新全局研究调度器配置（rules.scheduler）并持久化到文件。
// 用于前端"全量回测全局开关"等调度选项的读写。
// §0929CFG-D1：起返回 error（同 §0926E2E-W1B 对 Strategy/D1 两条 setter 的收口口径）——
// 旧写法把 Save 的错误吞掉，调用方与用户都只能看见"已保存"，磁盘上到底落没落无人知晓。
// 调用方作为语句调用（不接返回值）在 Go 里合法，因此既有测试与脚本无需改动即可编译，
// 但**新增**调用方必须像 HTTP 层那样把失败如实透出，别把这条 error 再吞一遍。
// English: updates the global scheduler config and persists it; since §0929CFG-D1 the persistence
// error is surfaced instead of swallowed (the caller must answer 500 on failure).
func (m *Manager) SetSchedulerConfig(cfg *SchedulerConfig) error {
	if cfg == nil {
		return fmt.Errorf("调度配置为空，未保存")
	}
	m.mu.Lock()
	m.rules.Scheduler = *cfg
	m.mu.Unlock()
	return m.Save()
}

// SetD1Config 更新全局 D1 规则并持久化到文件。
// §0925EVE-D1：D1 指针整体替换属于「发布」动作，旧实现无锁赋值与 Watch/Load 的
// 重载通道同族，现持 Lock 写入（与 Load 的发布段同口径）。
// （SetD1Config updates the global D1 rules under m.mu and persists them.）
func (m *Manager) SetD1Config(cfg *D1Config) {
	m.mu.Lock()
	m.d1 = cfg
	m.mu.Unlock()
	m.Save()
}

// RuntimeConfigForWrite 返回 runtime 段的**值拷贝**（写面前先取拷贝，再整体替换回去）。
// 为什么要单独一个取拷贝口而不是让调用方改 Get() 的结果：Get() 交出的是活体 rules 指针，
// 就地改等于绕过锁写配置（§0925EVE-D1 那一族），而这条通道管的是"能不能让券商改写行情价"。
// English: returns a copy of the runtime section so callers never mutate the live rules pointer.
func (m *Manager) RuntimeConfigForWrite() RuntimeConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.rules.Runtime
}

// SetRuntimeConfig 更新全局 runtime 段并持久化（§SUBSCRIPTION-A 的写面通道）。
// 为什么必须走 setter 而不是改 Get() 返回的活体指针：Get 交出的是 m.rules 本体，
// 调用方就地改字段等于绕过锁写活配置（§0925EVE-D1 修的就是这一族），
// 而 runtime 段里现在住着行情开关——写坏了会让主源档在不该开的时候被打开。
// English: replaces the global runtime section under m.mu and persists it; mutating the pointer
// returned by Get() would be an unlocked write into live config.
func (m *Manager) SetRuntimeConfig(rc *RuntimeConfig) error {
	if rc == nil {
		return errors.New("SetRuntimeConfig: nil runtime config")
	}
	m.mu.Lock()
	m.rules.Runtime = *rc
	m.mu.Unlock()
	return m.Save()
}

// MergeD1Config §0929CFG-D1（09-29 全量审计批 P1-1，owner 令照推荐项执行）：
// D1 规则通道的**稀疏 merge**——「没传=保留旧值」，与 §N-4/§CFGSMASH 的战法参数通道同族同口径。
//
// 为什么必须有这一条：旧 handleSetD1Config 把 body 解成强类型 config.D1Config 后交
// SetD1Config 整体指针替换，而解码器没开 DisallowUnknownFields（全仓该调用为 0 处）⇒
// 一份只含未知键的补丁会把已配置的规则与权重全部折叠成零值再落盘。本轮在正规 UAT 栈实测复现：
// 先写一份真配置，再发 {"totally_unknown_key":1} → HTTP 200 ok，读回 {"rules": null}
// （证据日志 /tmp/probe3_0929.log）。这次事故 09-22 傍晚在战法阈值上锤过一次并已修，
// D1 这条通道当时留在了事故之前的语义上。
//
// 语义边界（钉死在这里，别在调用方各解一遍）：
//   - 未知顶层键**不参与** merge，只作为 ignored_keys 回报给调用方（拼错键名不再等于清零）；
//   - 显式传某个键一定更新该键（要关加成请明写 boost_weight:0）；merge 后**不跑** normalizeD1，
//     否则"明写 0"会被出厂默认顶掉，与本文件 §N-4 的口径一致；
//   - rules 是数组：整键替换（不做元素级合并）——规则集是一份清单，合并语义会造出重复规则；
//   - 合并结果回 typed struct 失败＝400 级错误，旧配置原样保留、一个字节都不落盘。
//
// English: sparse merge for the D1 rules channel (§0929CFG-D1). Absent keys keep the stored value;
// unknown keys are reported as ignored instead of zeroing the whole document; no normalizeD1 run
// after merge so an explicit zero stays zero; arrays replace wholesale.
func (m *Manager) MergeD1Config(patch map[string]json.RawMessage) (next D1Config, ignored []string, err error) {
	// 取当前值（RLock 内拷贝，与 Load 的指针发布互斥）
	m.mu.RLock()
	cur := D1Config{}
	if m.d1 != nil {
		cur = *m.d1
	}
	m.mu.RUnlock()

	// ① 当前值 → map 基底（json round-trip，保证与 patch 同域可递归合并）
	raw, err := json.Marshal(cur)
	if err != nil {
		return cur, nil, fmt.Errorf("当前 D1 配置序列化异常: %w", err)
	}
	mergedRaw, ignored, err := mergeRawWithPatch(raw, patch, knownD1TopLevelKeys())
	if err != nil {
		return cur, ignored, err
	}
	if err := json.Unmarshal(mergedRaw, &next); err != nil {
		return cur, ignored, fmt.Errorf("D1 规则校验失败: %w", err)
	}
	// ② 持锁整体替换 + 落盘（SetD1Config 旧实现吞 Save 错误，这里如实透出）
	m.mu.Lock()
	m.d1 = &next
	m.mu.Unlock()
	if err := m.Save(); err != nil {
		return next, ignored, fmt.Errorf("D1 配置持久化失败: %w", err)
	}
	return next, ignored, nil
}

// mergeRawWithPatch 稀疏合并的共用内核：基准 JSON 文档 + 「顶层键→原始补丁」→ 合并后的 JSON 文档，
// 外加被判定为未知的键清单。战法参数、D1 两族 merge 都走这里，避免同一套"未知键/非法 JSON/
// 递归合并"的规则在两处各自演化（§N-4 之后每一次新增 merge 通道都必须经这个内核）。
// 未知键只登记不合并；已知键的 JSON 非法立即报错（不吞、不带病落盘）；数组整键替换。
// English: the shared sparse-merge kernel (base document + top-level raw patch → merged document
// plus the list of unknown keys); every merge channel must go through it.
func mergeRawWithPatch(baseRaw []byte, patch map[string]json.RawMessage, known map[string]bool) ([]byte, []string, error) {
	baseMap := map[string]any{}
	if err := json.Unmarshal(baseRaw, &baseMap); err != nil {
		return nil, nil, fmt.Errorf("基准配置解析异常: %w", err)
	}
	var ignored []string
	patchMap := make(map[string]any, len(patch))
	for k, v := range patch {
		if known != nil {
			if _, ok := known[k]; !ok {
				ignored = append(ignored, k)
				continue
			}
		}
		var av any
		if err := json.Unmarshal(v, &av); err != nil {
			return nil, sortedStrings(ignored), fmt.Errorf("字段 %s 不是合法 JSON: %w", k, err)
		}
		patchMap[k] = av
	}
	sort.Strings(ignored)
	deepMergeAny(baseMap, patchMap)
	out, err := json.Marshal(baseMap)
	if err != nil {
		return nil, ignored, fmt.Errorf("合并结果序列化失败: %w", err)
	}
	return out, ignored, nil
}

// D1WriteTargetFor 判定"这次 D1 写入应该落哪本账"（§0929CFG-D1 写读同源收口）。
// 运行时读侧 GetD1ConfigFor 的优先级是：**账号级 perUserD1Key 覆盖 → 全局 m.d1**。
// 旧写通道 POST /api/config/d1 无条件写全局，于是只要该账号存在过任何一次账号级 D1 覆盖
// （由 /api/admin/users/{id}/config/d1 那条代配通道创建），设置页保存就成了
// "界面照常显示已保存、引擎照旧吃旧副本"的静默空写——这正是 09-26 网关口令五源里
// 「只洗到全局、账号覆盖层留旧值」的同族形态，区别是那次是钥匙、这次是打分规则。
// 本函数把这个优先级显式化：写侧按读侧的落点走，两侧不可能再分叉。
// 返回 key=="" 表示落全局文件（现有行为），否则返回该账号级 KV 键。
// English: resolves where a D1 write must land so the writer and the engine's reader can never
// diverge again (account override present => write the override, else the global file).
func (m *Manager) D1WriteTargetFor(userID string) (oid string, key string) {
	oid = m.ownerOf(userID)
	if m.store == nil || oid == "" {
		return oid, "" // 无账号级存储：本来就只有全局这一本账
	}
	if _, ok := m.AccountKVRaw(oid, perUserD1Key); ok {
		return oid, perUserD1Key
	}
	return oid, ""
}

// MergeD1ConfigScoped 按 D1WriteTargetFor 判定的落点做稀疏 merge，并回报本次真实落点。
// target 取值为 "global" 或 "account"，供 HTTP 层写审计与前端如实展示（绝不回报一个没写过的地方）。
// §0929CFG-D1：账号级分支的合并基准是**该键的原始 JSON**（含历史遗留的未知字段，原样保留），
// 全局级分支复用 MergeD1Config 的 typed 口径。
// English: sparse-merges D1 into whichever document the runtime actually reads, and reports
// which one that was — so a write can never silently land where nobody reads.
func (m *Manager) MergeD1ConfigScoped(userID string, patch map[string]json.RawMessage) (next D1Config, ignored []string, target string, err error) {
	oid, key := m.D1WriteTargetFor(userID)
	if key == "" {
		merged, ign, merr := m.MergeD1Config(patch)
		if merr != nil {
			return merged, ign, "global", merr
		}
		return merged, ign, "global", nil
	}
	base, _ := m.AccountKVRaw(oid, key)
	mergedRaw, ign, merr := mergeRawWithPatch(base, patch, knownD1TopLevelKeys())
	if merr != nil {
		var cur D1Config
		_ = json.Unmarshal(base, &cur)
		return cur, ign, "account", merr
	}
	var parsed D1Config
	if err := json.Unmarshal(mergedRaw, &parsed); err != nil {
		return D1Config{}, ign, "account", fmt.Errorf("D1 规则校验失败: %w", err)
	}
	m.mu.Lock()
	perr := m.setConfigVerifiedLocked(oid, key, mergedRaw)
	m.mu.Unlock()
	if perr != nil {
		return parsed, ign, "account", fmt.Errorf("账号 %s D1 配置%w", oid, perr)
	}
	return parsed, ign, "account", nil
}

// MergeD1ConfigForAccount §0929CFG-D1：管理员**指名某账号**代配 D1 时的稀疏合并通道。
// 落点仍经 ownerOf 归并到运营数据归属账号（与读侧 GetD1ConfigFor 完全同口径）——这不是简化，
// 而是本系统的既有设计：量化/LLM/D1 这类运营配置**系统级共享**，"代配某个成员"实际写的是
// 归属账号那份。若这里按传入 id 原样写键，就会造出一把"没有任何读腿会去读"的死配置，
// 而界面照样回 200（正是 §0929CFG-D1 要消灭的写读分叉形态）。
// 该归属账号尚无 D1 覆盖时，以"它当前生效的那份"为基准建立覆盖：这既保留了旧实现"写账号键"
// 的落点，又消灭了同一个抹平形态（旧实现同样是 typed 解码后整份替换，一个未知键就把规则清零）。
// created 回报本次是否新建了覆盖，供审计与前端如实说明"从此全局改动影响不到这份配置"。
// English: sparse merge for the account slot named by an admin proxy edit; the destination still
// resolves through ownerOf because operational config is system-shared — writing the raw caller id
// would create a document no reader ever consults.
func (m *Manager) MergeD1ConfigForAccount(accountID string, patch map[string]json.RawMessage) (next D1Config, ignored []string, created bool, err error) {
	oid := m.ownerOf(accountID)
	if m.store == nil || oid == "" {
		return D1Config{}, nil, false, fmt.Errorf("账号级配置存储不可用，无法代配 D1")
	}
	base, existed := m.AccountKVRaw(oid, perUserD1Key)
	if !existed {
		// 无覆盖：基准取该账号当前生效值（走读侧同一口径），保证"只改传进来的键"成立。
		base, err = m.effectiveAccountValue(oid, perUserD1Key)
		if err != nil {
			return D1Config{}, nil, false, err
		}
	}
	mergedRaw, ign, merr := mergeRawWithPatch(base, patch, knownD1TopLevelKeys())
	if merr != nil {
		var cur D1Config
		_ = json.Unmarshal(base, &cur)
		return cur, ign, false, merr
	}
	if err := json.Unmarshal(mergedRaw, &next); err != nil {
		return D1Config{}, ign, false, fmt.Errorf("D1 规则校验失败: %w", err)
	}
	m.mu.Lock()
	perr := m.setConfigVerifiedLocked(oid, perUserD1Key, mergedRaw)
	m.mu.Unlock()
	if perr != nil {
		return next, ign, false, fmt.Errorf("账号 %s D1 配置%w", oid, perr)
	}
	return next, ign, !existed, nil
}

// GetD1EffectiveSource 回报当前生效的 D1 来自哪本账（"global"/"account"），供 GET 侧如实回显。
// §0929CFG-D1：设置页拿到这个字段才能区分"我改的这份就是引擎吃的那份"和"引擎吃的是账号副本"，
// 也给了运维一条不用翻 auth.json 就能自证接线的读腿。
// English: which ledger the runtime D1 currently resolves from, surfaced on the GET side.
func (m *Manager) GetD1EffectiveSource(userID string) string {
	_, key := m.D1WriteTargetFor(userID)
	if key != "" {
		return "account"
	}
	return "global"
}

// knownD1TopLevelKeys 返回 D1Config 的顶层 JSON 键集合（稀疏 merge 的白名单）。
// 与结构体 tag 手工对齐是刻意的：宁可这里漏一个键（merge 会把它报成 ignored、调用方当场发现），
// 也不要靠反射把 omitempty 的缺省语义卷进白名单判定。改 D1Config 字段必须同步改这张表
// ——本批门禁有一条两侧键集合等值锁兜住漂移。
// English: the whitelist of top-level D1 keys, kept in sync with the struct tags by a gate lock.
func knownD1TopLevelKeys() map[string]bool {
	return map[string]bool{
		"rules":           true,
		"boost_weight":    true,
		"boost_threshold": true,
	}
}

// sortedStrings 返回升序副本（错误路径上也要给调用方稳定顺序，便于逐字节断言）。
// English: ascending copy — stable ordering matters on the error path too.
func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// HasD1Override 报告该账号是否存在**账号级 D1 覆盖**（即"全局改动已经影响不到这个账号"）。
// §0929CFG-D1：这个布尔值必须能在 HTTP 侧读到——代配通道一旦建立覆盖，设置页后续所有全局改动
// 对该账号都不再生效，而这在旧形态下只体现在 auth.json 里多了一个键，界面上完全看不出来。
// English: whether the account has its own D1 override (i.e. global edits no longer reach it).
func (m *Manager) HasD1Override(userID string) bool {
	oid := m.ownerOf(userID)
	if m.store == nil || oid == "" {
		return false
	}
	_, ok := m.AccountKVRaw(oid, perUserD1Key)
	return ok
}

// HasAccountOverrideFor 报告该账号在 KV 里是否**已有**某个配置键的独立覆盖
// （§0929CFG-HIST：回滚端点要据此如实回报"本次是否新建了覆盖"——新建覆盖意味着此后
// 全局改动不再自动影响这个账号，这个副作用必须可见，不能等人事后翻 auth.json 才发现）。
// English: whether an account already has its own override for a KV key (rollback reports the
// side effect of creating one).
func (m *Manager) HasAccountOverrideFor(userID, key string) bool {
	if m.store == nil || userID == "" || key == "" {
		return false
	}
	_, ok := m.AccountKVRaw(userID, key)
	return ok
}

// GetLLMConfig 返回全局 LLM 客户端配置。
// §0925EVE-D1：rules 指针经加锁访问器 Get() 取得后再取字段地址，语义不变（活体字段指针）。
// （GetLLMConfig returns the global LLM client config.）
func (m *Manager) GetLLMConfig() *LLMConfig {
	return &m.Get().LLM
}

// GetNotifyConfig 返回通知推送配置。
// §0925EVE-D1：同 GetLLMConfig，指针读取收进 Get()。
// （GetNotifyConfig returns the notification config.）
func (m *Manager) GetNotifyConfig() *NotifyConfig {
	return &m.Get().Notify
}

// SetNotifyConfig 更新通知配置并持久化到文件。
// §0925EVE-D1：全局活体字段的无锁裸写补持 m.mu（与 §CFGSMASH setter 锁口径对齐，
// 也与 Save 的 RLock marshal 形成互斥）。
// （SetNotifyConfig updates the notification config and persists it.）
func (m *Manager) SetNotifyConfig(cfg *NotifyConfig) {
	m.mu.Lock()
	m.rules.Notify = *cfg
	m.mu.Unlock()
	m.Save()
}

// SetLLMConfig 更新全局 LLM 配置并持久化到文件。
// §0925EVE-D1：同 SetNotifyConfig，无锁裸写补锁。
// （SetLLMConfig updates the global LLM config and persists it.）
func (m *Manager) SetLLMConfig(cfg *LLMConfig) {
	m.mu.Lock()
	m.rules.LLM = *cfg
	m.mu.Unlock()
	m.Save()
}

// Load 从配置文件读取并解析 JSON，更新 Rules 和 D1 配置。
// 文件缺失/不可读时静默保留内存现状（首次启动即用 DefaultRules）；
// 解析失败仅记日志不清空已有配置；未出现的段不覆盖。
// §0925EVE-D1（本缺陷主体）：指针发布段收进**单次 m.mu.Lock 临界区**——rules 与 d1
// 要么一起保持旧值、要么一起换上本次解析出的新值，不存在「半新一旧」被读到的窗口。
// 注意边界：wrapper 语义本身允许文件里只写 rules 段或只写 d1 段——此时只有出现的段被
// 替换，另一个保持旧值，这是**配置语义**使然而非并发破口；「成对一致」保证的是
// 同一次 Load 内两段发布原子完成。读方若在同一次业务里先后各取一次 Get()/GetD1Config()，
// 跨两次调用可能被夹入一次新的 Load（各次调用内部无竞态，跨调用不保证成对）；
// 需要严格成对时用 RulesD1Snapshot 一次取回。
// English: publishes the reloaded rules/d1 pointers inside ONE m.mu.Lock critical
// section, so readers holding m.mu (Get/GetD1Config/Save/RulesD1Snapshot) never observe a
// torn pointer swap. Re-reads of GetD1Config etc. are lock-free field derefs of immutable
// snapshots: Load only swaps pointers, never mutates the previously published structs.
func (m *Manager) Load() {
	data, err := os.ReadFile(m.path)
	if err != nil {
		return // 文件不存在/不可读：保留内存中的当前配置（首次启动即用出厂默认）
	}
	// wrapper 外层包装：JSON 根对象按 {"rules":..., "d1":...} 两段解析，未出现的段保留原值。
	var wrapper struct {
		Rules *Rules    `json:"rules"`
		D1    *D1Config `json:"d1"`
	}
	if err := json.Unmarshal(data, &wrapper); err != nil {
		log.Printf("[config] 解析配置文件失败: %v", err)
		return
	}
	// §0925EVE-D1 发布段：新结构体（json.Unmarshal 私有对象）解析完成后才入锁，锁内只做
	// 指针赋值，不触发任何回调/IO——与 Get/GetD1Config/Save 的 RLock 读侧严格配对。
	m.mu.Lock()
	if wrapper.Rules != nil {
		m.rules = wrapper.Rules
	}
	if wrapper.D1 != nil {
		m.d1 = wrapper.D1
	}
	m.mu.Unlock()
	log.Printf("[config] 已加载配置文件: %s", m.path)
}

// RulesD1Snapshot 一次 RLock 同取 rules 与 d1 两份全局快照指针。
// §0925EVE-D1：供「同一轮判断里必须同时看两份配置」的调用方使用——Load 的发布段是
// 单临界区，本方法也是，因此返回值对必然来自同一版本（或同为更早版本），不会跨版本混搭。
// English: returns both global snapshots under a single RLock — guaranteed pair-consistent.
func (m *Manager) RulesD1Snapshot() (*Rules, *D1Config) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.rules, m.d1
}

// Save 将当前配置序列化为 JSON 并写入文件。
// §N-4/并发补强（2026-09-22 傍晚批）：marshal 阶段收进 m.mu.RLock——序列化会逐字段遍历
// Rules/D1 活体内存，旧实现在锁外 marshal，与「A 持锁写、B 已解锁进 Save」的并发保存构成
// 数据 race（-race「边保存边打分」用例实测触发）。全部既有调用点都是**先解锁再 Save**，
// 此处取 RLock 无重入死锁风险；磁盘 IO 留在锁外，读路径（打分循环）不被写盘拖住。
// English: marshalling now runs under RLock (it walks the live Rules tree); the atomic file
// write stays outside the lock. All existing call sites already release the lock before Save.
// §0926E2E-W1B：返回 error（序列化/原子写失败如实透出；旧写法只 log，全局回退分支的
// HTTP 保存路径同样"降级报成功"）。既有语句式调用点（cmd/测试/内部程序化入口）忽略
// 返回值在 Go 里合法，行为不变；HTTP 端点侧已逐个接错。
func (m *Manager) Save() error {
	wrapper := struct {
		Rules *Rules    `json:"rules"` // 全局规则配置段
		D1    *D1Config `json:"d1"`    // D1 事件匹配规则段
	}{}
	m.mu.RLock()
	wrapper.Rules = m.rules
	wrapper.D1 = m.d1
	data, err := json.MarshalIndent(wrapper, "", "  ")
	m.mu.RUnlock()
	if err != nil {
		log.Printf("[config] 序列化失败: %v", err)
		return fmt.Errorf("配置序列化失败: %w", err)
	}
	// §W3-c 统一原子写（fsync+唯一临时名）：config.json 由 quant 与 researchd 双进程写，
	// 固定 .tmp 名会互相踩踏；截断则全部账号配置回退默认。
	if err := fileutil.AtomicWrite(m.path, data, 0644); err != nil {
		log.Printf("[config] 写入失败: %v", err)
		return fmt.Errorf("配置文件写入失败: %w", err)
	}
	log.Printf("[config] 已保存配置文件: %s", m.path)
	return nil
}

// Watch §P1-6 配置热重载：轮询配置文件（默认 30s），内容变更（sha256 比对）时自动调用 Load()
// 重载全局 rules/d1，无需重启进程。ctx 取消即停止轮询。采用轮询而非 fsnotify 以避免引入额外依赖，
// 且对网络挂载/容器卷等 inotify 不可靠场景更稳健。
// English: P1-6 hot-reload — polls the config file (default 30s); on content change (sha256 compare)
// it reloads global rules/d1 without a restart. Polling avoids extra deps and works on volumes where
// inotify is unreliable. Stop on ctx cancellation.
func (m *Manager) Watch(ctx context.Context, interval time.Duration) {
	if m.path == "" {
		return // 无配置文件路径则无需监听
	}
	if interval <= 0 {
		interval = 30 * time.Second // 默认轮询周期 30s
	}
	last := m.checksum()
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return // 上下文取消即停止监听
			case <-ticker.C:
				cur := m.checksum()
				if cur == "" || cur == last {
					continue // 未变化或读取失败则跳过
				}
				last = cur
				m.Load() // 内容变更 → 热重载
			}
		}
	}()
}

// checksum 返回配置文件的 sha256（用于变更检测）；文件不可读时返回空串。
func (m *Manager) checksum() string {
	data, err := os.ReadFile(m.path)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return string(sum[:])
}

// LoadSchedulerConfig 从配置文件读取 rules.scheduler（供独立研究服务 quant-research 使用）。
// 只覆盖 JSON 中显式出现的字段，其余回退 DefaultSchedulerConfig；文件缺失/解析失败整体回退默认。
// 解析策略：先读 rules.data（数据源路由），再按 key 逐个解析 scheduler 段内的子对象。
// English: reads rules.scheduler from the config file (for the standalone quant-research service).
// Only fields explicitly present in JSON are applied; the rest fall back to DefaultSchedulerConfig;
// a missing/unparseable file returns defaults wholesale.
func LoadSchedulerConfig(path string) SchedulerConfig {
	def := DefaultSchedulerConfig()
	data, err := os.ReadFile(path)
	if err != nil {
		log.Printf("[scheduler] 读取配置 %s 失败(用默认): %v", path, err)
		return def
	}
	// wrapper 解析根对象：rules.scheduler 段留作原始 JSON 逐键覆盖，rules.data 段做数据源路由。
	var wrapper struct {
		Rules struct {
			Scheduler json.RawMessage `json:"scheduler"` // scheduler 段原文（延迟解析，保缺省字段不覆盖默认）
			Data      struct {
				PrimarySource   string  `json:"primary_source"`    // 研究取数主源：hithink | baostock
				ThsFactorsReady bool    `json:"ths_factors_ready"` // 复权因子对账门禁
				OptimizeEnabled *bool   `json:"optimize_enabled"`  // 夜间自动寻优开关（nil=未配置，不覆盖默认）
				HithinkQPS      float64 `json:"hithink_qps"`       // 同花顺源限流阈值（本段未消费，仅解析透传）
			} `json:"data"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(data, &wrapper); err != nil {
		log.Printf("[scheduler] 解析配置 %s 失败(用默认): %v", path, err)
		return def
	}
	// 覆盖 data 段字段（仅显式出现的项生效）。
	if wrapper.Rules.Data.OptimizeEnabled != nil {
		def.OptimizeEnabled = *wrapper.Rules.Data.OptimizeEnabled
	}
	if wrapper.Rules.Data.PrimarySource != "" {
		def.PrimarySource = wrapper.Rules.Data.PrimarySource
	}
	def.ThsFactorsReady = wrapper.Rules.Data.ThsFactorsReady
	// scheduler 段缺失/为 null 时直接返回默认值。
	raw := wrapper.Rules.Scheduler
	if len(raw) == 0 || string(raw) == "null" {
		return def
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		log.Printf("[scheduler] 解析 scheduler 段失败(用默认): %v", err)
		return def
	}
	// 逐项覆盖顶层 scheduler 字段与嵌套 nightly / dataload_during_trading 子段。
	out := def
	if v, ok := cfgBool(m, "enabled"); ok {
		out.Enabled = v
	}
	if v, ok := cfgBool(m, "optimize_enabled"); ok {
		out.OptimizeEnabled = v
	}
	// §MONEYFLOW-GATE（2026-11-28）：显式 false 是文档承诺的回滚出口，
	// 但本函数是逐键覆盖而非 json.Unmarshal——漏解析会让「关闸」永远不生效（缺键=开）。
	if v, ok := cfgBool(m, "moneyflow_gate_enabled"); ok {
		out.MoneyflowGateEnabled = &v
	}
	if v, ok := cfgStr(m, "research_bin"); ok && v != "" {
		out.ResearchBin = v
	}
	if v, ok := cfgStr(m, "dataload_bin"); ok && v != "" {
		out.DataloadBin = v
	}
	if v, ok := cfgStr(m, "db"); ok && v != "" {
		out.DB = v
	}
	if v, ok := cfgStr(m, "pyurl"); ok && v != "" {
		out.PyURL = v
	}
	if v, ok := cfgStr(m, "hithink_api_key"); ok {
		out.HithinkKey = v
	}
	if sub, ok := cfgObject(m, "nightly"); ok {
		if v, ok := cfgInt(sub, "start_hhmm"); ok {
			out.Nightly.StartHHMM = v
		}
		if v, ok := cfgInt(sub, "weekend_start_hhmm"); ok {
			out.Nightly.WeekendStartHHMM = v
		}
		if v, ok := cfgBool(sub, "abort_on_error"); ok {
			out.Nightly.AbortOnError = v
		}
		if v, ok := cfgBool(sub, "backtest_enabled"); ok {
			out.Nightly.BacktestEnabled = v
		}
		// §SIZING-EVO evo 步骤入链开关：JSON 显式值（含 false）必须覆盖默认（默认 true），
		// 否则配置里关不掉、测试夹具也关不掉。English: evo_enabled in the nightly block must
		// override the default (true) when explicitly set — including an explicit false.
		if v, ok := cfgBool(sub, "evo_enabled"); ok {
			out.Nightly.EvoEnabled = v
		}
		if v, ok := cfgInt(sub, "backtest_events"); ok {
			out.Nightly.BacktestEvents = v
		}
		if v, ok := cfgInt(sub, "research_rounds"); ok && v > 0 {
			out.Nightly.ResearchRounds = v
		}
		if v, ok := cfgStrs(sub, "steps"); ok && len(v) > 0 {
			out.Nightly.Steps = v
		}
		// §2026-09-05 多轮发现/护栏参数子块 rules.nightly.discover。
		// English: multi-round discovery + guardrail parameter block rules.nightly.discover.
		if dsub, ok := cfgObject(sub, "discover"); ok {
			applyDiscoverConfig(&out.Nightly.Discover, dsub)
		}
	}
	if sub, ok := cfgObject(m, "dataload_during_trading"); ok {
		if v, ok := cfgBool(sub, "enabled"); ok {
			out.DataloadDuringTrade.Enabled = v
		}
		if v, ok := cfgInt(sub, "interval_minutes"); ok {
			out.DataloadDuringTrade.IntervalMinutes = v
		}
	}
	// 单步超时（分钟）：此前漏解析导致配置值永远不生效、worker 恒走 90min 兜底，
	// discover_factors 全市场窗口在 90min 处被误杀（实录 #45/#66 两次超时）。
	if v, ok := cfgInt(m, "step_timeout_min"); ok {
		out.StepTimeoutMin = v
	}
	if v, ok := cfgInt(m, "trim_interval_min"); ok {
		out.TrimIntervalMin = v
	}
	// 内存总闸阈值（MB）：此前遗漏解析导致配置值永远不生效、恒走默认 400——
	// 服务器实际空闲可用内存仅几百 MB，400 兜底无法按需留足 quant 余量。
	if v, ok := cfgInt(m, "min_free_mem_mb"); ok {
		out.MinFreeMemMB = v
	}
	// §NIGHTCAP（2026-10-14）单条任务单夜占用上限（分钟）：同上，解析遗漏＝配置值永远不
	// 生效——这里必须与字段默认值（240，见 DefaultSchedulerConfig）分开写，等值由门禁 §117 锁。
	// English: per-task nightly occupancy cap (minutes) — parse here so the JSON key actually
	// takes effect; the built-in default lives in DefaultSchedulerConfig.
	if v, ok := cfgInt(m, "per_task_night_max_min"); ok {
		out.PerTaskNightMaxMin = v
	}
	if v, ok := cfgInt(m, "replay_throttle_ms"); ok {
		out.ReplayThrottleMs = v
	}
	// §BATCH-BT-PARALLEL（2026-11-29）：并发键必须逐键解析并硬钳 1..3——
	// 漏解析＝配置页能改、运行时不读的死键；不钳制＝小机上无限 goroutine 挤爆研究配额。
	if v, ok := cfgInt(m, "backtest_candidate_concurrency"); ok {
		if v < 1 {
			v = 1
		}
		if v > 3 {
			v = 3
		}
		out.BacktestCandidateConcurrency = v
	}
	return out
}

// cfgStr 返回字符串字段（非字符串或不存在时 ok=false）。
func cfgStr(m map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := m[key]
	if !ok {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// cfgBool 返回布尔字段（非布尔或不存在时 ok=false）。
func cfgBool(m map[string]json.RawMessage, key string) (bool, bool) {
	raw, ok := m[key]
	if !ok {
		return false, false
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		return false, false
	}
	return v, true
}

// cfgInt 返回整数字段（非整数或不存在时 ok=false）。
func cfgInt(m map[string]json.RawMessage, key string) (int, bool) {
	raw, ok := m[key]
	if !ok {
		return 0, false
	}
	var v int
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, false
	}
	return v, true
}

// cfgStrs 返回字符串数组字段（非数组或不存在时 ok=false）。
func cfgStrs(m map[string]json.RawMessage, key string) ([]string, bool) {
	raw, ok := m[key]
	if !ok {
		return nil, false
	}
	var v []string
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, false
	}
	return v, true
}

// cfgInts 返回整数数组字段（非数组或不存在时 ok=false）。
// English: reads an int-array field; ok=false when missing or not an int array.
func cfgInts(m map[string]json.RawMessage, key string) ([]int, bool) {
	raw, ok := m[key]
	if !ok {
		return nil, false
	}
	var v []int
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, false
	}
	return v, true
}

// cfgFloats 返回浮点数组字段（非数组或不存在时 ok=false）。
// English: reads a float-array field; ok=false when missing or not a float array.
func cfgFloats(m map[string]json.RawMessage, key string) ([]float64, bool) {
	raw, ok := m[key]
	if !ok {
		return nil, false
	}
	var v []float64
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, false
	}
	return v, true
}

// cfgFloat 返回浮点字段（非数值或不存在时 ok=false）。
func cfgFloat(m map[string]json.RawMessage, key string) (float64, bool) {
	raw, ok := m[key]
	if !ok {
		return 0, false
	}
	var v float64
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, false
	}
	return v, true
}

// applyDiscoverConfig 把 rules.nightly.discover 子块各字段覆盖到默认 DiscoverConfig。
// 仅显式出现的 JSON 键生效；负数/空数组跳过（保留默认）。
// English: overlays rules.nightly.discover onto the default DiscoverConfig; only explicitly
// present keys apply, empty/negative values keep factory defaults.
func applyDiscoverConfig(d *DiscoverConfig, m map[string]json.RawMessage) {
	if v, ok := cfgInts(m, "horizons"); ok && len(v) > 0 {
		d.Horizons = v
	}
	if v, ok := cfgInts(m, "start_windows"); ok && len(v) > 0 {
		d.StartWindows = v
	}
	if v, ok := cfgStrs(m, "metrics"); ok && len(v) > 0 {
		d.Metrics = v
	}
	if v, ok := cfgStrs(m, "factor_pools"); ok && len(v) > 0 {
		d.FactorPools = v
	}
	if v, ok := cfgInt(m, "top_n"); ok && v > 0 {
		d.TopN = v
	}
	if v, ok := cfgInt(m, "min_stocks"); ok && v > 0 {
		d.MinStocks = v
	}
	if v, ok := cfgInt(m, "max_factors"); ok && v > 0 {
		d.MaxFactors = v
	}
	if v, ok := cfgFloat(m, "split"); ok && v > 0 && v < 1 {
		d.Split = v
	}
	if v, ok := cfgFloat(m, "min_ir"); ok && v > 0 {
		d.MinIR = v
	}
	if v, ok := cfgInt(m, "min_days"); ok && v > 0 {
		d.MinDays = v
	}
	if v, ok := cfgFloat(m, "min_gen_t"); ok && v < 0 {
		d.MinGenT = v
	}
	if v, ok := cfgInt(m, "min_trigger"); ok && v > 0 {
		d.MinTrigger = v
	}
	if v, ok := cfgFloat(m, "min_excess"); ok {
		d.MinExcess = v
	}
	if v, ok := cfgInt(m, "min_limit_ups"); ok && v > 0 {
		d.MinLimitUps = v
	}
	if v, ok := cfgInt(m, "top_k"); ok && v > 0 {
		d.TopK = v
	}
	if v, ok := cfgInt(m, "max_per_day"); ok && v > 0 {
		d.MaxPerDay = v
	}
	if v, ok := cfgFloat(m, "guard_strong"); ok && v >= 0 {
		d.GuardStrong = v
	}
	if v, ok := cfgFloat(m, "guard_weak"); ok && v >= 0 {
		d.GuardWeak = v
	}
	if v, ok := cfgInt(m, "min_yr_sign"); ok {
		d.MinYrSign = v
	}
	if v, ok := cfgInt(m, "min_bt_events"); ok {
		d.MinBtEvents = v
	}
	if v, ok := cfgFloat(m, "dedup_jaccard"); ok && v > 0 && v <= 1 {
		d.DedupJaccard = v
	}
	if v, ok := cfgBool(m, "change_gate"); ok {
		d.ChangeGate = v
	}
	if v, ok := cfgInt(m, "staleness_days"); ok && v > 0 {
		d.StalenessDays = v
	}
	if v, ok := cfgFloat(m, "hysteresis"); ok && v >= 0 {
		d.Hysteresis = v
	}
	// §2026-12-07 十一键（缺省零值＝今天行为；只接受白名单值，未知值忽略而非猜）。
	// English: eleven 2026-12-07 knobs; unknown enum values are ignored rather than guessed.
	if v, ok := cfgStr(m, "availability_policy"); ok && (v == "strict" || v == "align") {
		d.AvailabilityPolicy = v
	}
	if v, ok := cfgStr(m, "wf_policy"); ok && (v == "legacy-split" || v == "rolling") {
		d.WFPolicy = v
	}
	if v, ok := cfgInt(m, "train_days"); ok && v > 0 {
		d.TrainDays = v
	}
	if v, ok := cfgInt(m, "test_days"); ok && v > 0 {
		d.TestDays = v
	}
	if v, ok := cfgInt(m, "step_days"); ok && v > 0 {
		d.StepDays = v
	}
	if v, ok := cfgInt(m, "purge_days"); ok && v >= 0 {
		d.PurgeDays = v
	}
	if v, ok := cfgInt(m, "embargo_days"); ok && v >= 0 {
		d.EmbargoDays = v
	}
	if v, ok := cfgStr(m, "sampler"); ok && (v == "grid" || v == "random" || v == "bayes") {
		d.Sampler = v
	}
	if v, ok := cfgFloat(m, "sampler_seed"); ok {
		d.SamplerSeed = int64(v)
	}
	if v, ok := cfgInt(m, "protect_new_days"); ok && v >= 0 {
		d.ProtectNewDays = v
	}
	if v, ok := cfgFloat(m, "fsa_max_freq"); ok && v >= 0 && v <= 1 {
		d.FSAMaxFreq = v
	}
	if v, ok := cfgBool(m, "vag_llm"); ok {
		d.VagLLM = v
	}
	// §COMBO-SEARCH 跨批次去重精确口径（配置面，缺省 false＝老口径）。English: exact-only cross-batch dedup.
	if v, ok := cfgBool(m, "dedup_crossbatch_exact"); ok {
		d.DedupCrossBatchExact = v
	}
	if v, ok := cfgInt(m, "sched_health_max_stale_days"); ok && v > 0 {
		d.SchedHealthMaxStaleDays = v
	}
}

// cfgObject 返回子对象字段的 map（不存在或非对象时 ok=false）。
func cfgObject(m map[string]json.RawMessage, key string) (map[string]json.RawMessage, bool) {
	raw, ok := m[key]
	if !ok {
		return nil, false
	}
	var sub map[string]json.RawMessage
	if err := json.Unmarshal(raw, &sub); err != nil {
		return nil, false
	}
	return sub, true
}

// CalendarEvent 宏观日历事件条目。
// （CalendarEvent is an entry of a macro-calendar event.）
type CalendarEvent struct {
	// 事件日期（YYYY-MM-DD）
	Date string `json:"date"`
	// 事件标题
	Title string `json:"title"`
	// 影响程度（high/medium/low）
	Impact string `json:"impact"`
	// 提前提醒天数
	DaysAdvance int `json:"days_advance"`
}

// CalendarConfig 宏观日历配置。
// （CalendarConfig is the macro-calendar configuration.）
type CalendarConfig struct {
	// 是否启用日历告警
	Enabled bool `json:"enabled"`
	// 事件列表
	Events []CalendarEvent `json:"events"`
}

// DefaultRules 默认交易规则实例（未初始化字段为零值）。
// （DefaultRules is the default trading-rules instance; unset fields retain zero values.）
var DefaultRules = &Rules{
	Strategy: defaultStrategyConfig(),
	Position: PositionConfig{
		AutoTrackSignals:  true,
		ATREnabled:        true,
		ATRStopMult:       2.5,
		DailyDropAlertPct: 5,
	},
	Scheduler:  DefaultSchedulerConfig(),
	Paper:      PaperConfig{Enabled: false, FixedAmount: 10000, MaxPositions: 10, InitialCapital: 100000, Discipline: DefaultDisciplineConfig()},
	QMT:        DefaultQMTConfig(),
	Runtime:    RuntimeConfig{TrimAfterHours: true, TrimIntervalMin: 15, ReviewMaxStocks: 24},
	GoldSignal: GoldSignalConfig{TakeProfitPct: 8.0},
}

// DefaultDisciplineConfig 统一止盈止损纪律的出厂默认（可后台配置覆盖）：
// 止损-7 / **固定止盈关闭（0）** / 移动回撤-7 / **深破关闭（0）** / 低置信买入确认5min /
// 高置信观察30s / 止损止盈结算窗15min / 移动止盈洗盘过滤30min / 探针5s / 高置信阈值85 /
// 延持上限2次。
//
// 2026-12-01 owner 裁决（§SELL-LEG-GUARD）：止损清仓点 6→7、止损减半点 3→4、
// 止盈回撤清仓点 6→7（MaxPullbackPct）。单调性必须保持 4 < 7：减半点永远早于清仓点，
// 否则 sellParamsOf 会把该档置 0（半平/全平不许落在同一价位）。
//
// 2026-12-10 owner 裁决（§14.1 取消固定止盈）：TakeProfitPct 15→**0**，语义改成
// 「0/负值＝关闭固定止盈点」，今后止盈唯一触发是**峰值回撤**（MaxPullbackPct / 载体
// tp_trail_*_retr_pct）。三处消费点（sell.go::sellParamsOf、discipline.go::probeDiscipline、
// anchor_shadow.go）都必须把 0 读成「关闭」，**不许**再回落 15——否则写 0 仍是 15，止盈点照旧。
func DefaultDisciplineConfig() DisciplineConfig {
	return DisciplineConfig{
		StopLossPct:       7,
		ReducePct:         4,
		TakeProfitPct:     0, // 0＝关闭固定止盈点；止盈只走峰值回撤（§14.1）
		MaxPullbackPct:    7,
		DeepStopMult:      0, // §CLOUD-BOX-UNIFY ITEM-8：深破腿取消（0＝这条线不存在，不回落 2）
		BuyConfirmMin:     5,
		BuyConfirmHighSec: 30,
		ExitConfirmMin:    15,
		// §CLOUD-BOX-UNIFY ITEM-1（owner 2026-12-10）：移动止盈的抗插针观察窗 45→30 分钟。
		// 云端「最多观察 30 分钟」与盒子的 `sell_confirm_window_cap_min=30` 同为一条上限：
		// 插针后价格回抽不再让移动止盈无限等待。ExitConfirmMin=15 天然 < 30，符合上限。
		TrailConfirmMin:   30,
		ProbeSec:          5,
		HighConfThreshold: 85,
		// §SELLPOINT-UNIFY 边界⑥：延持信号默认一个打分周期（5min）内有效
		SellSignalMaxAgeSec: 300,
		// 延持次数上限（owner 2026-10-12 裁决，000063 事故）：默认最多延持 2 次
		// §SELL-LEG-GUARD D-8：本键已退役（保留解析、不再参与判定），判定改由下面六枚位移键承担。
		MaxExtends: 2,
		// §SELL-LEG-GUARD D-7（owner 2026-12-01 裁决）：信号位移出厂值
		// tp=3 / sl=1 / reduce=1 / pb=1、清仓单独封顶 1 个点、总量上限 3 个点。
		// 做多 ⇒ 18/8/5/8；无信号 ⇒ 15/7/4/7；做空 ⇒ 12/6/3/6。
		SigShiftTPPts:           3,
		SigShiftSLPts:           1,
		SigShiftReducePts:       1,
		SigShiftPBPts:           1,
		SigShiftSLCapPts:        1.0,
		SigShiftMaxPts:          3,
		SigShiftSignalMaxAgeSec: 0, // 0＝复用 SellSignalMaxAgeSec
	}
}

// EffectiveMinBuyPrice 最低买入价闸的生效读数（单点收敛，engine 下单路径只吃这里）：
// >0=闸开（返回值即阈值）；0=关闭（负数显式关闭 或 未配置且默认也被关）。缺省 5 元。
// 为什么 0 兜默认而不是当"未配置"旁路：存量账号规则快照（DB 里的 per-user rules JSON）
// 没有该键，typed-unmarshal 得 0——若 0 语义为"关"，发版即静默放行全部低价杂毛股，
// 正是"有代码无生效"的事故家族。
// English: effective min-buy-price floor (>0 = gate on; 0 = off). Zero falls back to the
// factory default 5 because legacy per-account rule snapshots lack the key — treating 0 as
// "off" would silently disable the gate on deploy.
func (c QMTConfig) EffectiveMinBuyPrice() float64 {
	switch {
	case c.MinBuyPrice > 0:
		return c.MinBuyPrice
	case c.MinBuyPrice < 0:
		return 0 // 显式负数=关闭本闸
	}
	return 5
}

// EffectiveMinOrderAmount 单笔买入最低成交额闸的生效读数（单点收敛）：>0=闸开；0=关闭。
// 缺省 **10000 元**（owner 2026-10-27：「不满 1 万的小单碎单」正是要拒的形状）。
// **本闸对加仓同样生效**（owner 同一裁决：闸不豁免加仓，小额一律由 T 腿承担）。
// 判据口径=股价×**最终**买入股数（现金降档之后核算），与 owner 原话「成交额=股价*手数」一致。
// English: effective per-order minimum notional floor (>0 = gate on; 0 = off; default 5000).
// Notional = price × FINAL lot count (checked after the cash downgrade), matching the owner's
// definition 成交额=股价*手数.
func (c QMTConfig) EffectiveMinOrderAmount() float64 {
	switch {
	case c.MinOrderAmount > 0:
		return c.MinOrderAmount
	case c.MinOrderAmount < 0:
		return 0
	}
	return 10000
}

// EffectiveEntryPullbackMaxGapPct 回踩让价上限的生效读数（%）：>0=最多比现价低这么多；
// 0=出厂默认 1.0；负数=显式取消上限（等同恢复 10-26 的事故形态，只允许显式写）。
// 为什么必须有这个数：回踩目标锚在 VWAP 上，而 VWAP 可能离现价很远；没有上限时委托价
// 会落在"永远不可能成交"的位置——那正是 2026-10-26 14:06–14:10 整批已撤的成因。
// English: effective max pullback distance below the current price (default 1.0%; negative = no cap).
func (c QMTConfig) EffectiveEntryPullbackMaxGapPct() float64 {
	switch {
	case c.EntryPullbackMaxGapPct > 0:
		return c.EntryPullbackMaxGapPct
	case c.EntryPullbackMaxGapPct < 0:
		return 0 // 显式取消上限（0 在调用侧表示"不设下限价"，见 autoPlaceScaled）
	}
	return 1.0
}

// EffectiveEntryTimeoutSec 回踩单超时秒数：>0 用它；0=出厂默认 120；负数=沿用 cancel_stale_sec 旧闭环。
// English: pullback order timeout (default 120s; negative = fall back to cancel_stale_sec).
func (c QMTConfig) EffectiveEntryTimeoutSec() int {
	switch {
	case c.EntryTimeoutSec > 0:
		return c.EntryTimeoutSec
	case c.EntryTimeoutSec < 0:
		return 0
	}
	return 120
}

// DefaultStrategyConfig 打出四战法的**出厂**策略参数（只读）。
//
// 为什么加这一处（2026-11-05）：载体（QMT 内置策略 / 本地执行器）要烘的阈值里有一族是
// 账号级策略配置（dragon 的 F1~F4 权重、double_bump 的放量倍数与三维权重），它们没有
// "包内常量"这个主人——真源就是这里的出厂表。导出工具因此必须能**在没有 Manager、
// 不读任何配置文件**的情况下拿到这张表，否则它只能人手抄一份，而抄的那份没有主人。
// 本函数只转调既有的 defaultStrategyConfig，不定义任何一个数。
// English: read-only accessor for the factory strategy table; the carrier exporter reads
// factory defaults through it instead of copying numbers.
func DefaultStrategyConfig() StrategyConfig { return defaultStrategyConfig() }

// defaultStrategyConfig 四战法出厂默认参数（可在前端 Settings 调整并持久化）。
// Dragon 权重为 e2e 验证过的 F1~F4 组合；DoubleBump 权重用于总分构成（Volume/Position/MA）。
// （defaultStrategyConfig returns the factory-default parameters for the four strategies, tunable
// and persistable from the frontend Settings. Dragon weights are the e2e-verified F1-F4 combo.）
func defaultStrategyConfig() StrategyConfig {
	return StrategyConfig{
		Dragon: DragonConfig{
			F1SealWeight:           0.30,
			F2ResonanceWeight:      0.25,
			F3PremiumWeight:        0.20,
			F4RsWeight:             0.25,
			PullbackMaxPct:         0.05,
			BreakerSellHalfPct:     0.08,
			BreakerSellAllPct:      0.12,
			BuyPullbackSellHalfPct: 0.05,
			BuyPullbackSellAllPct:  0.08,
			BuyDayCloseBelow:       0.03,
			NextOpenIfBelow:        0.05,
			TakeProfitPct:          10,
		},
		DoubleBump: DoubleBumpConfig{
			FirstBreakVolumeMultiple:  1.5,
			SecondBreakVolumeMultiple: 1.5,
			AdjustVolRatioMax:         3,
			AdjustDaysOverflow:        6,
			MinChangePct:              0,
			PositionWeight:            0.3,
			MAWeight:                  0.3,
			VolumeWeight:              0.4,
		},
		NShape: NShapeConfig{
			NPatternScoreThreshold: 60,
			HardStopLoss:           0.08,
		},
		DragonReturn: DragonReturnConfig{
			StopLossPct:       0.05,
			TakeProfitPct:     0.25,
			MaxHoldDays:       8,
			Target1Multiplier: 1.0,
			Target2Multiplier: 1.25,
			TrailingDrawback:  0.08,
		},
		Momentum: MomentumConfig{
			VolumePriceWeight:   40,
			MACDWeight:          30,
			TrendWeight:         30,
			SignalThreshold:     60,
			BuySignalThreshold:  75,   // 动量买入阈值：≥75 发 buy 进模拟盘动量池（§动量入模拟盘）
			MomentumGateEnabled: true, // 动量"提升才提醒"默认开启
			MomentumDeltaTol:    5,
		},
	}
}
