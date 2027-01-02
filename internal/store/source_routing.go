// 复权/行情数据源路由的唯一装配入口（§P0-A 三轮补强·范围盲区）。
//
// 背景：PrimarySourceThsDaily / ThsFactorsReady 曾是**包级导出变量**，装配点只有
// cmd/quant 与 internal/scheduler 两处，其余同样读 HfqBars 的 main（cmd/replay、
// cmd/research、cmd/dataload …）全部不装配 → 同一支票同一区间，手工回测与引擎打分
// 走两套复权体系。本文件把这两个开关收为**包内私有 + 单一写入口**：
//   - 任何进程只能经 ConfigureSource / ConfigureSourceFromFile 装配，物理上无法
//     "各 main 自己 set 包级变量"（变量已不导出）。
//   - ConfigureSource 统一 "hithink" 大小写匹配语义（此前 cmd/quant 用 strings.EqualFold、
//     scheduler 亦用 EqualFold，两处重复），并打印生效日志供排障比对。
//   - ConfigureSourceFromFile 供【手上没有配置对象】的 cmd 使用：直接读 config.json 的
//     rules.data 段。这里刻意不 import internal/config（保持存储层零配置依赖，键名与
//     internal/config.DataConfig 对齐，注释处已标注），只取路由两字段。
//
// （Single assembly entry for the data-source routing switches: the two flags are now
// package-private and writable only through ConfigureSource / ConfigureSourceFromFile, so every
// binary that reads HfqBars/RawBars resolves the same adjustment system.）
package store

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"

	"quant-trading-v2/internal/cntime"
)

// cntimeNowDayCompact 北京墙钟今日紧凑日（YYYYMMDD）；盒源就绪缓存跨日失效用。
func cntimeNowDayCompact() string { return cntime.DayCompactOf(cntime.Now()) }

// routingMu 保护两个路由开关：scheduler 每 tick 热重载（写），查询协程并发读。
var routingMu sync.RWMutex

// primarySourceThsDaily 数据源路由开关：true 时 RawBars 优先读 ths_daily（同花顺（新）），
// 该股无数据回退旧 daily 表。由 config rules.data.primary_source 经 ConfigureSource 装配。
var primarySourceThsDaily = false

// thsFactorsReady 同花顺复权因子对账门禁：true 时 HfqBars 走 ths_daily×ths_adj_factor；
// false（默认）时 hfq 仍走旧表——门禁未过前禁止消费（docs/HITHINK_DATA_SOURCE_PLAN §6.3）。
var thsFactorsReady = false

// ConfigureSource 数据源路由唯一写入口。primarySource 取 config 的 rules.data.primary_source
// （"hithink"=同花顺新表优先，其余值/空=旧 baostock 表）；factorsReady 为复权对账门禁。
// 幂等：与当前值相同时不重复打日志。
// （ConfigureSource is the only writer of the routing switches.）
func ConfigureSource(primarySource string, factorsReady bool) {
	ths := strings.EqualFold(strings.TrimSpace(primarySource), "hithink")
	routingMu.Lock()
	changed := ths != primarySourceThsDaily || factorsReady != thsFactorsReady
	primarySourceThsDaily, thsFactorsReady = ths, factorsReady
	routingMu.Unlock()
	if changed {
		log.Printf("[store] 数据源路由装配：primary_source=%q → ths_daily=%v ths_factors_ready=%v",
			primarySource, ths, factorsReady)
	}
}

// ConfigureSourceFromFile 从 config.json 读 rules.data 段装配路由——供【没有配置对象】的
// cmd（replay / research / dataload 等只拿到 -db/-config 的入口）统一走同一入口。
// cfgPath 为空时回退 DefaultConfigPath()；文件缺失/解析失败 → 保持出厂默认（旧表）并告警，
// 绝不静默用一套未声明的口径。
// （ConfigureSourceFromFile reads rules.data straight from config.json so every binary shares
// one routing entry point; a missing file keeps the safe default and logs.）
func ConfigureSourceFromFile(cfgPath string) error {
	path := strings.TrimSpace(cfgPath)
	if path == "" {
		path = DefaultConfigPath()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		// 读不到配置：显式装配为出厂默认（baostock 旧表 + 门禁关），避免继承上一进程的残留态。
		ConfigureSource("", false)
		ConfigureKlineSource("", nil, true, "")
		log.Printf("[store] 数据源配置 %s 读取失败，按默认（旧表 baostock）装配: %v", path, err)
		return fmt.Errorf("store: 读取数据源配置 %s 失败（已按默认 baostock 旧表装配）: %w", path, err)
	}
	var wrapper struct {
		Rules struct {
			Data struct {
				PrimarySource   string `json:"primary_source"`    // 与 internal/config.DataConfig 同键
				ThsFactorsReady bool   `json:"ths_factors_ready"` // 与 internal/config.DataConfig 同键
				// §514 盒端 K 线主源四键（均放 rules.data；rules.scheduler 同名键是死键不解析）。
				KlineSource       string   `json:"kline_source"`
				KlineFallback     []string `json:"kline_fallback"`
				KlineRequireAudit *bool    `json:"kline_require_audit"`
				KlineSourceScope  string   `json:"kline_source_scope"`
			} `json:"data"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(data, &wrapper); err != nil {
		ConfigureSource("", false)
		ConfigureKlineSource("", nil, true, "")
		return fmt.Errorf("store: 解析数据源配置 %s 失败（按默认 baostock 旧表装配）: %w", path, err)
	}
	ConfigureSource(wrapper.Rules.Data.PrimarySource, wrapper.Rules.Data.ThsFactorsReady)
	requireAudit := true
	if wrapper.Rules.Data.KlineRequireAudit != nil {
		requireAudit = *wrapper.Rules.Data.KlineRequireAudit
	}
	ConfigureKlineSource(wrapper.Rules.Data.KlineSource, wrapper.Rules.Data.KlineFallback,
		requireAudit, wrapper.Rules.Data.KlineSourceScope)
	return nil
}

// DefaultConfigPath 缺省配置路径：QUANT_DATA_DIR 优先，否则 $HOME/.quant-trading-v2/config.json
// （与仓内各 main 的 dataDir 约定一致：config.json 与 trading.db 同目录）。
func DefaultConfigPath() string {
	dir := os.Getenv("QUANT_DATA_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			dir = ".quant-trading-v2"
		} else {
			dir = home + "/.quant-trading-v2"
		}
	}
	return dir + "/config.json"
}

// CurrentSource 返回当前生效的路由（诊断/测试用）。
func CurrentSource() (primaryThsDaily bool, factorsReady bool) {
	routingMu.RLock()
	defer routingMu.RUnlock()
	return primarySourceThsDaily, thsFactorsReady
}

// useThsDaily / useThsHfq 查询侧的带锁读取（HfqBars、RawBars 用）。
func useThsDaily() bool {
	routingMu.RLock()
	defer routingMu.RUnlock()
	return primarySourceThsDaily
}

func useThsHfq() bool {
	routingMu.RLock()
	defer routingMu.RUnlock()
	return primarySourceThsDaily && thsFactorsReady
}

// ── §514 §BOX-KLINE-PRIMARY（2027-01-02）：盒端 K 线主源路由状态 ──────────────────
//
// klineSourceMode：""/"legacy"（既有 hithink/legacy 路由不变）、"box"（盒端 qmt_* 表主源）、
// "hithink"（显式走 ths 表）；klineFallbackList 默认 ["hithink","legacy"]（legacy 仅表示
// ErrAdjSourceNotReady，不复活旧 daily×adj_factor）；klineRequireAuditFlag 默认 true（盒源必须
// 有 qmt 正式 full ok 审计且交易日 lag=0 才激活）；klineSourceScope 默认 "all"，"research" 时
// role=engine 进程不激活盒源；klineRole 默认 "research"（cmd/quant 显式设 "engine"）。
// 所有字段只能经 ConfigureKlineSource / ConfigureKlineRole 写入（与 ConfigureSource 同款单写入口）。
var (
	klineSourceMode       string
	klineFallbackList     []string
	klineRequireAuditFlag = true
	klineSourceScope      = "all"
	klineRole             = "research"
)

// defaultKlineFallback 盒源未就绪时的默认回退顺序（legacy 仍是 fail-closed）。
func defaultKlineFallback() []string { return []string{"hithink", "legacy"} }

// ConfigureKlineSource §514 盒端 K 线主源路由唯一写入口（幂等：值不变不重复打日志）。
// source 取 "box" 才启用盒源；fallback 为空按默认 ["hithink","legacy"]；scope 为空按 "all"。
func ConfigureKlineSource(source string, fallback []string, requireAudit bool, scope string) {
	src := strings.ToLower(strings.TrimSpace(source))
	fb := make([]string, 0, len(fallback))
	for _, f := range fallback {
		if v := strings.ToLower(strings.TrimSpace(f)); v != "" {
			fb = append(fb, v)
		}
	}
	if len(fb) == 0 {
		fb = defaultKlineFallback()
	}
	sc := strings.ToLower(strings.TrimSpace(scope))
	if sc == "" {
		sc = "all"
	}
	routingMu.Lock()
	changed := src != klineSourceMode || !equalStrings(fb, klineFallbackList) ||
		requireAudit != klineRequireAuditFlag || sc != klineSourceScope
	klineSourceMode, klineFallbackList, klineRequireAuditFlag, klineSourceScope = src, fb, requireAudit, sc
	routingMu.Unlock()
	if changed {
		log.Printf("[store] §514 K 线主源路由装配：kline_source=%q fallback=%v require_audit=%v scope=%q",
			src, fb, requireAudit, sc)
	}
}

// ConfigureKlineRole §514 进程角色（engine|research）：scope="research" 时 engine 进程不激活盒源。
func ConfigureKlineRole(role string) {
	r := strings.ToLower(strings.TrimSpace(role))
	if r != "engine" {
		r = "research"
	}
	routingMu.Lock()
	changed := r != klineRole
	klineRole = r
	routingMu.Unlock()
	if changed {
		log.Printf("[store] §514 K 线主源进程角色：role=%q", r)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func klineSourceIsBox() bool {
	routingMu.RLock()
	defer routingMu.RUnlock()
	return klineSourceMode == "box"
}

func klineFallbackHas(name string) bool {
	routingMu.RLock()
	defer routingMu.RUnlock()
	for _, f := range klineFallbackList {
		if f == name {
			return true
		}
	}
	return false
}

func klineScopeAllows() bool {
	routingMu.RLock()
	defer routingMu.RUnlock()
	switch klineSourceScope {
	case "", "all":
		return true
	case "research":
		return klineRole == "research"
	case "engine":
		return klineRole == "engine"
	}
	return false
}

// klineReadyCache 按 DB 句柄 + 北京日缓存盒源就绪判定（跨日失效；导入/审计后调
// InvalidateKlineReadiness 立即失效）。避免每票每次 HfqBars 都打 data_versions/审计查询。
type klineReadyEntry struct {
	day   string
	ready bool
}

var (
	klineReadyMu    sync.Mutex
	klineReadyCache = map[*DB]klineReadyEntry{}
)

// InvalidateKlineReadiness §514 清空盒源就绪缓存（导入激活/审计落库/配置变更后调用）。
func InvalidateKlineReadiness() {
	klineReadyMu.Lock()
	klineReadyCache = map[*DB]klineReadyEntry{}
	klineReadyMu.Unlock()
}

// klineReady §514 盒源是否就绪（按 DB 句柄+北京日缓存）：
// ActiveDataVersion("qmt_adj_factor") 存在，且（require_audit=false 或 qmt 正式 full ok 审计存在
// 且 qmt_daily_bars 交易日 lag=0）。
func (d *DB) klineReady() bool {
	if d == nil {
		return false
	}
	day := cntimeNowDayCompact()
	klineReadyMu.Lock()
	if e, ok := klineReadyCache[d]; ok && e.day == day {
		klineReadyMu.Unlock()
		return e.ready
	}
	klineReadyMu.Unlock()
	ready := d.computeKlineReady()
	klineReadyMu.Lock()
	klineReadyCache[d] = klineReadyEntry{day: day, ready: ready}
	klineReadyMu.Unlock()
	return ready
}

// computeKlineReady §514 盒源就绪判定：qmt_adj_factor 版本存在 +（require_audit=false 或
// qmt 正式 full ok 审计存在且 qmt_daily_bars 交易日 lag=0）。
func (d *DB) computeKlineReady() bool {
	dv, err := d.ActiveDataVersion("qmt_adj_factor")
	if err != nil {
		return false
	}
	routingMu.RLock()
	requireAudit := klineRequireAuditFlag
	routingMu.RUnlock()
	if !requireAudit {
		return true
	}
	if _, err := d.LatestFormalFullAuditRunIDIn("qmt", dv.Version); err != nil {
		return false
	}
	lag, err := d.AdjDatasetLagTradingDays("qmt_daily_bars", cntimeNowDayCompact(), nil)
	if err != nil || lag != 0 {
		return false
	}
	return true
}

// klineBoxActive §514 生效判定：kline_source=="box" 且 scope 允许 且 klineReady。
func (d *DB) klineBoxActive() bool {
	if d == nil || !klineSourceIsBox() || !klineScopeAllows() {
		return false
	}
	return d.klineReady()
}

// KlineSourceInUse §514 诊断读数：当前实际生效的 K 线源（"qmt" | "hithink" | "legacy"）。
func (d *DB) KlineSourceInUse() string {
	if d.klineBoxActive() {
		return "qmt"
	}
	if klineFallbackHas("hithink") && useThsDaily() {
		return "hithink"
	}
	return "legacy"
}

// klineDailyTable §514 读侧日线表随源：box 激活→qmt_daily_bars；hithink→ths_daily；legacy→daily。
func (d *DB) klineDailyTable() string {
	if d.klineBoxActive() {
		return "qmt_daily_bars"
	}
	if useThsDaily() {
		return "ths_daily"
	}
	return "daily"
}

// ActiveAdjDataset §514 当前生效复权数据集标识（"qmt" | "ths"），供审计/清单/链路口径选用。
func (d *DB) ActiveAdjDataset() string {
	if d.klineBoxActive() {
		return "qmt"
	}
	return "ths"
}

// ActiveAdjDataVersion §514 当前生效复权 data_version：box 且就绪→qmt_adj_factor，否则 ths_adj_factor。
func (d *DB) ActiveAdjDataVersion() (DataVersion, error) {
	if d.klineBoxActive() {
		return d.ActiveDataVersion("qmt_adj_factor")
	}
	return d.ActiveDataVersion("ths_adj_factor")
}
