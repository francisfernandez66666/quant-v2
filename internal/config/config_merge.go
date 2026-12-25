package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"quant-trading-v2/internal/cntime"
	"strings"
	"sync"
	"time"
)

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
	day := cntime.Now().Format("2006-01-02")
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
