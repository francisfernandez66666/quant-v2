package paper

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/signalctl"
)

// New 创建模拟盘引擎并加载历史持久化数据。
// English: creates the paper engine and loads persisted state when present.
func New(cfg Config, path string) *Engine {
	if cfg.FixedAmount <= 0 {
		cfg.FixedAmount = 10000
	}
	if cfg.InitialCapital <= 0 {
		cfg.InitialCapital = 100000
	}
	e := &Engine{
		cfg:            cfg,
		cash:           cfg.InitialCapital,
		pools:          map[string]float64{"": cfg.InitialCapital}, // 默认单池（未分仓）兼容
		poolPerf:       make(map[string]*PoolPerf),
		poolMaxPos:     make(map[string]int),
		poolBuyRules:   make(map[string]*PoolBuyRule),
		poolGrp:        make(map[string]string),
		poolIR:         make(map[string]float64),
		poolDiscipline: make(map[string]poolDiscipline),
		extraPoolKeys:  make(map[string]bool),
		positions:      make(map[string]*Position),
		trimDone:       make(map[string]string),
		pendingExits:   make(map[string]*PendingExit),    // §T1-PARTIAL 残量退出意图表（load 时按盘重建）
		reEntry:        newReEntryTracker(),              // §R1.4 再入场冷却追踪器（默认 0=不限制，仍构造以复用逻辑）
		anchorBook:     make(map[string]anchorBookEntry), // §ANCHOR-T1 首买锚点簿（清仓当天回买不漂移）
		lastBuyReject:  make(map[string]string),
		// §SHORT-3 做空侧初始化：shortCash 预算仅在 ShortCapital>0 时开设（默认 0=关闭）。
		// load() 若磁盘已有做空持仓则保留恢复值不覆盖（见 paper.go load）。
		// English: §SHORT-3 — seed the short budget only when ShortCapital>0; load() overrides with
		// persisted state when a short book already exists.
		shorts:        make(map[string]*ShortPosition),
		shortCash:     cfg.ShortCapital,
		shortFeeDone:  make(map[string]string),
		shortOpenSeen: make(map[string]string),
		path:          path,
	}
	if path != "" {
		e.load()
	}
	return e
}

// Enabled 返回模拟盘开关。
// §修复 FIX#6（2026-09-04）：持锁读——旧实现裸读 e.cfg.Enabled，与 UpdateConfig 有锁整字段写并发
// 构成数据竞态（go test -race 可复现）。走 Cfg() 副本即与写侧同锁。
// English: reports whether paper trading is enabled. §FIX#6 — read under the lock (via the Cfg() copy)
// to remove the data race with UpdateConfig's whole-struct write.
func (e *Engine) Enabled() bool { return e.Cfg().Enabled }

// HasFilled 返回引擎是否发生过任何成交（用于诊断净值曲线为何为空）。
// English: returns whether any fill has happened (used to diagnose empty equity curve).
func (e *Engine) HasFilled() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.hasFilled
}

// Path 返回持久化文件路径（用于诊断 paper.json 是否存在/大小/修改时间）。
// English: returns the persistence file path (for diagnostics: exists/size/mtime).
func (e *Engine) Path() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.path
}

// Cfg 返回当前生效的配置副本。
// English: returns a copy of the effective config.
func (e *Engine) Cfg() Config {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg
}

// DynamicBudgetWithoutScale §DYN-GLOBAL 半开态识别：预算口径已经切到 dynamic（持仓数量上限等
// legacy 闸门全部退场），但动态缩放本身没有交付（账号总开关关着或仍影子）。
// 这个组合既拿不到 legacy 的数量约束，也拿不到 dynamic 的风险收缩——撮合按中性 scale=1.0
// 直接吃满 35% 额度，是所有口径里最激进的一档，且不会有任何报错。
// 出厂默认 enabled=true/budget_mode=dynamic/shadow=false 三者同向，只有账号级显式退路
// （enabled=false 或 shadow=true）而忘切 budget_mode 时才会落到这里，因此必须留痕。
// English: detects the half-open state — v3 dynamic budget active (legacy count caps retired) while the
// risk scale itself is not delivered (account switch off or still shadow). That combination keeps
// neither the legacy caps nor the dynamic shrink and fills at neutral scale 1.0, the most aggressive
// setting, silently.
func (c Config) DynamicBudgetWithoutScale() bool {
	if !strings.EqualFold(strings.TrimSpace(c.BudgetMode), "dynamic") {
		return false
	}
	return !(c.SizingEnabled && !c.SizingShadow)
}

// dynamicBudgetOn 动态预算是否开启（调用方通常已持 e.mu；仅读 cfg 标量，不额外加锁）。
// English: whether the v3 dynamic budget is active (callers generally already hold e.mu).
func (e *Engine) dynamicBudgetOn() bool {
	return strings.EqualFold(strings.TrimSpace(e.cfg.BudgetMode), "dynamic")
}

// atDistinctStockCapLocked 判断"持有股票种类数硬上限"是否已满（调用方须持 e.mu）。
// 与 MaxPositions 的本质区别：本上限不受预算模式影响，legacy/dynamic 一律生效；
// 0=不设限。统计口径是 e.positions 的键数（每只票一个键）= 当前持有的不同股票数。
// English: whether the distinct-stock hard cap is reached; mode-agnostic, 0 = unlimited.
func (e *Engine) atDistinctStockCapLocked() bool {
	return e.cfg.MaxDistinctStocks > 0 && len(e.positions) >= e.cfg.MaxDistinctStocks
}

// clockNow 取"现在"：测试注入 nowFn 时用注入值，生产路径回落 time.Now。
// English: "now" — the injected test clock when set, time.Now in production.
func (e *Engine) clockNow() time.Time {
	if e.nowFn != nil {
		return e.nowFn()
	}
	return time.Now()
}

// warnBudgetWithoutScaleLocked §DYN-GLOBAL 半开态每日一次留痕（调用方须持 e.mu）。
// 只打日志、不改任何撮合口径：告警的意义是"这个账号此刻既没有 legacy 数量闸、也没有动态风险收缩"，
// 需要人工决定是把 budget_mode 退回 legacy，还是把 enabled/shadow 交付到位。
// English: once-per-day audit log for the half-open state (caller holds e.mu). Log only — no behavior
// change; a human decides whether to roll budget_mode back to legacy or deliver enabled/shadow.
func (e *Engine) warnBudgetWithoutScaleLocked(now time.Time) {
	if !e.cfg.DynamicBudgetWithoutScale() {
		return
	}
	day := cntime.DayOf(now) // §TZ1
	if e.budgetWarnDay == day {
		return
	}
	e.budgetWarnDay = day
	log.Printf("[paper] §DYN-GLOBAL 半开态：%s 预算口径=budget_mode=%s(dynamic) 但缩放未交付"+
		"(enabled=%v shadow=%v)——legacy 数量上限已退场、动态风险收缩未生效，本日撮合按中性 scale=1.0 全额执行",
		day, strings.TrimSpace(e.cfg.BudgetMode), e.cfg.SizingEnabled, e.cfg.SizingShadow)
}

// SetSingleStockCap §DYN-SIZE-v3 注入单票集中度上限（%）；<=0 时动态预算回退 35。
// English: injects the single-stock concentration cap (%; <=0 falls back to 35 in dynamic mode).
func (e *Engine) SetSingleStockCap(pct float64) {
	e.mu.Lock()
	e.singleStockLimitPct = pct
	e.mu.Unlock()
}

// UpdateConfig §修复 S2（2026-08-29）：后台改账户级模拟盘配置（费率/滑点/开关等）后热同步到运行实例，
// 无需重建引擎即可生效（此前配置在创建时一次性快照，改配置不反映到已运行账号）。
// English: S2 hot-sync — push updated account-level paper config into a running engine without rebuild.
func (e *Engine) UpdateConfig(cfg Config) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cfg = cfg
	// §SHORT-3 预算后配：做空池尚未开设（现金 0 且无负债）且新配置给了预算 → 即时开设。
	// 已有空头持仓时不重播预算（磁盘恢复的 shortCash 为准，防资金凭空放大）。
	// English: §SHORT-3 — a later-funded short budget opens the pool lazily when it is still empty;
	// never replayed while shorts are open (persisted cash rules, no phantom capital).
	if e.shortCash == 0 && cfg.ShortCapital > 0 && len(e.shorts) == 0 {
		e.shortCash = cfg.ShortCapital
	}
}

// SetMirror 注入账本镜像回调（阶段1.2 两本账合一，由 engine/registry 在创建账号模拟盘时调用）。
// open 在新开仓后触发（手动买入含、加仓不含）；close 仅整笔清仓触发（部分减仓不含）。
// 回调内部不得再调用本引擎方法（避免锁递归）；nil 安全。
// English: injects the book-mirror callbacks (unified books; called by engine/registry when creating an
// account's paper engine). open fires after a NEW open (manual buys included, add-ons excluded); close
// fires only on full closes. Callbacks must not call back into this engine (no recursive locking); nil-safe.
func (e *Engine) SetMirror(open func(p Position), close func(code string, price, qty float64, reason string)) {
	e.mu.Lock()
	e.onOpen, e.onClose = open, close
	e.mu.Unlock()
}

// §SIGNAL_CONTROLLER 20260917：SetDiscipline（买入确认注入）随状态机一并移除——
// 买入持续性确认窗参数改由信号控制器 paper 通道从 rules.paper.discipline 直读（引擎侧装配）。
// English: SetDiscipline removed with the state machine; discipline is now read by the signal
// controller's paper policy builder from rules.paper.discipline.

// mirrorOpenLocked 触发开仓镜像（须持锁调用；副本传值防回调侧读到后续变更）。
// English: fires the open mirror (caller must hold the lock; passes a copy so the callback never sees later mutations).
func (e *Engine) mirrorOpenLocked(p *Position) {
	if e.onOpen == nil || p == nil {
		return
	}
	cp := *p
	e.onOpen(cp)
}

// mirrorCloseLocked 触发清仓镜像（须持锁调用）。
// English: fires the close mirror (caller must hold the lock).
func (e *Engine) mirrorCloseLocked(code string, price, qty float64, reason string) {
	if e.onClose == nil {
		return
	}
	e.onClose(code, price, qty, reason)
}

// persistedState 持久化状态快照（persist/load 共享）。
// 直接序列化 Engine 会因 cash/positions 等私有字段被 json 忽略而写入空对象，
// 导致 load 读到 cash=0、模拟盘永久无法买入（errCash）。故显式落盘状态字段。
// English: the persisted-state snapshot shared by persist/load. Marshaling the Engine directly would
// drop the private fields (cash/positions/…), writing an empty object and loading cash=0 so the paper
// book could never fill. State fields are therefore persisted explicitly.
type persistedState struct {
	Cash           float64 `json:"cash"`                      // 可用现金
	InitialCapital float64 `json:"initial_capital,omitempty"` // 自定义初始资金（reset 设置；空历史时保留，重启后恢复）
	// 自定义持仓上限：>0 生效，0=不设限（由资金自然决定）。不用 omitempty，
	// 保证 0（不设限）也明确落盘可见，避免"上限设置没固化"的排查困惑。
	// English: custom position cap — applies when > 0, 0 = unlimited (driven by the balance).
	// No omitempty so that 0 (unlimited) is explicitly written to disk, avoiding "cap not persisted" confusion.
	MaxPositions      int                  `json:"max_positions"`
	MaxDistinctStocks int                  `json:"max_distinct_stocks"` // 种类数硬上限（0=不设限）
	Positions         map[string]*Position `json:"positions"`           // 持仓（key=代码）
	Trades            []Trade              `json:"trades"`              // 成交记录
	Orders            []Order              `json:"orders,omitempty"`    // 订单生命周期（旧数据无此字段，load 兼容为空）
	Equity            []EquityPoint        `json:"equity"`              // 净值序列
	Realized          float64              `json:"realized"`            // 已实现盈亏
	// Pools 战法资金池（key=策略类型，""=其他池；Pools 与 PoolTypes 同时落盘，跨重启保留各池现金）。
	// 旧数据（无 Pools）兼容：load 时按现金建单池 {"": cash}，行为与分仓前完全一致。
	// English: strategy cash pools (key = strategy type, "" = the other pool; both Pools and PoolTypes are
	// persisted so per-pool cash survives restarts). Legacy data without Pools is compatible: load falls
	// back to the single pool {"": cash}, identical to pre-allocation behavior.
	Pools     map[string]float64 `json:"pools,omitempty"`
	PoolTypes []string           `json:"pool_types,omitempty"` // 池类型列表
	// PoolMaxPos 每池持仓上限（key=策略类型，0=该池不单独设限；跨重启保留）。
	// English: per-pool position caps (key = strategy type, 0 = no per-pool limit; survives restarts).
	PoolMaxPos map[string]int `json:"pool_max_pos,omitempty"`
	// PoolPerf 战法资金池持久化表现（累计买入成本/已实现盈亏；按买入后计数，卖出仍记本池）。
	// 旧数据（无 PoolPerf）兼容：load 时按池类型初始化空记录。
	// English: persisted per-pool performance (cumulative buy cost / realized P&L; counted after buy,
	// sells still attribute to the pool). Legacy data without PoolPerf initializes empty records on load.
	PoolPerf map[string]*PoolPerf `json:"pool_perf,omitempty"`
	// §Phase3 paper A/B 对照组：池级实验组标记（key=池 key，值=A/B/任意标签）。
	// 回测最优（A 组，实盘参数验证）与灰度候选（B 组，新战法观察）同关键盘对照。
	// English: Phase-3 paper A/B control — per-pool experiment group tag (key=pool key). The backtest
	// champion (group A, live-params validation) runs head-to-head with grayscale candidates (group B).
	PoolGrp map[string]string `json:"pool_grp,omitempty"`
	// §Phase4 IR 动态仓位：per-pool 参考 IR（信息比率，扫参排名行 IR 下发）。买入自动金额按
	// IR 缩放（高 IR 战法加大单笔预算、低 IR 缩仓），持久化跨重启保留。
	// English: Phase-4 IR-scaled position sizing — per-pool reference IR (issued from sweep rows); the
	// auto buy amount scales by IR (higher IR → larger per-trade budget, lower IR → smaller), persisted.
	PoolIR       map[string]float64      `json:"pool_ir,omitempty"`
	HasFilled    bool                    `json:"has_filled"`               // 是否已发生成交
	PoolBuyRules map[string]*PoolBuyRule `json:"pool_buy_rules,omitempty"` // 每池买入规则
	// §SHORT-3 融券做空侧持久化：负持仓表 / 做空池现金 / 做空已实现 / 利息计提与开仓去重表。
	// 旧文件无这些字段 → load 零值兼容（做空池未开设，行为与纯做多账本完全一致）。
	// English: §SHORT-3 — persisted short book (positions / margin pool cash / realized / fee & open
	// dedup). Legacy files without them load as "short book never opened", identical to long-only.
	Shorts        map[string]*ShortPosition `json:"shorts,omitempty"`
	ShortCash     float64                   `json:"short_cash,omitempty"`
	ShortRealized float64                   `json:"short_realized,omitempty"`
	ShortFeeDone  map[string]string         `json:"short_fee_done,omitempty"`
	ShortOpenSeen map[string]string         `json:"short_open_seen,omitempty"`
	// PendingExits §T1-PARTIAL（裁决三 W4）残量退出意图表：跨重启必须保留，否则"昨日裁决欠下的
	// 那部分卖出"会随进程重启静默消失（敞口留在仓上却再没人负责卖掉）。
	// 旧文件无此字段 → 空表，行为与本批之前完全一致。
	// English: residual exit intents; must survive restarts, otherwise a quit-and-restart silently drops the
	// obligation to finish yesterday's exit. Legacy files load as an empty table.
	PendingExits map[string]*PendingExit `json:"pending_exits,omitempty"`
	// TRounds §T-MODE（裁决四 W6/W7）做 T 回转账：跨重启必须保留，否则"昨日已开腿、今日该配对"
	// 的回转会在重启后凭空消失，机动仓（正 T）或已减掉的底仓（反 T）就没人负责收尾。
	// 旧文件无此字段 → 空表，行为与本批之前完全一致。
	// English: T-round ledger; must survive restarts, otherwise a round opened yesterday loses its
	// obligation to pair today and the intraday layer / trimmed base silently goes unaccounted for.
	TRounds []TRound `json:"t_rounds,omitempty"`
	// AnchorBook §ANCHOR-T1（owner 2026-11-19）首买锚点簿：清仓当天再买回来要沿用同一个首买价，
	// 而锚点是挂在持仓对象上的、清仓即删。跨重启必须保留（中午重启一次就把当天的首买价丢了）。
	// 旧文件无此字段 → 空簿，行为与本批之前一致（下次建仓按当笔成交冻结）。
	// English: the first-buy anchor book — survives restarts, otherwise a mid-day restart loses the
	// same-day anchor and the re-buy freezes a drifted one.
	AnchorBook map[string]anchorBookEntry `json:"anchor_book,omitempty"`
}

// tradeRetention 成交日志保留时长：3 个月，供战法效果/滑点/延迟分析。
// English: how long fill records are kept — 3 months, for strategy-effect / slippage / latency analysis.
const tradeRetention = 90 * 24 * time.Hour

// persist 将当前状态写入 JSON（幂等，失败仅记录日志）。
// 写入前先清理超过保留期（3 个月）的成交日志，避免无限膨胀。
// English: writes current state to the JSON file (best-effort; failures only log), trimming fills
// older than the retention window first so the log can't grow without bound.
func (e *Engine) persist() {
	if e.path == "" {
		return
	}
	e.trimTradesLocked()
	st := persistedState{
		Cash:              e.cash,
		InitialCapital:    e.cfg.InitialCapital,
		MaxPositions:      e.cfg.MaxPositions,
		MaxDistinctStocks: e.cfg.MaxDistinctStocks,
		Positions:         e.positions,
		Trades:            e.trades,
		Orders:            e.orders,
		Equity:            e.equity,
		Realized:          e.realized,
		Pools:             e.pools,
		PoolTypes:         e.poolTypes,
		PoolMaxPos:        e.poolMaxPos,
		PoolPerf:          e.poolPerf,
		HasFilled:         e.hasFilled,
		PoolBuyRules:      e.poolBuyRules,
		PoolGrp:           e.poolGrp,
		PoolIR:            e.poolIR,
		// §SHORT-3 做空侧落盘（负持仓/池现金/已实现/计提与去重表）
		Shorts:        e.shorts,
		ShortCash:     e.shortCash,
		ShortRealized: e.shortRealized,
		ShortFeeDone:  e.shortFeeDone,
		ShortOpenSeen: e.shortOpenSeen,
		// §T1-PARTIAL 残量退出意图随状态落盘（重启后次日仍要把欠下的那部分卖掉）
		PendingExits: e.pendingExits,
		// §T-MODE 做 T 回转账随状态落盘（跨重启要能继续配对/收摊）
		TRounds: e.tRounds,
		// §ANCHOR-T1 首买锚点簿随状态落盘（清仓当天回买要沿用同一个首买价；中午重启也不能丢）
		AnchorBook: e.anchorBook,
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		log.Printf("[paper] 序列化失败: %v", err)
		return
	}
	// §R0.1 原子写：temp+rename+fsync，崩溃/断电不再截断 JSON
	tmp := e.path + ".tmp"
	if werr := os.WriteFile(tmp, data, 0644); werr != nil {
		log.Printf("[paper] 写临时文件失败: %v", werr)
		return
	}
	if ff, ferr := os.Open(tmp); ferr == nil {
		ff.Sync()
		ff.Close()
	}
	if rerr := os.Rename(tmp, e.path); rerr != nil {
		log.Printf("[paper] 原子重命名失败: %v", rerr)
	}
}

// load 从 JSON 恢复状态。
// English: restores state from the JSON file.
func (e *Engine) load() {
	raw, err := os.ReadFile(e.path)
	if err != nil {
		return
	}
	var st persistedState
	if err := json.Unmarshal(raw, &st); err != nil {
		log.Printf("[paper] 解析 %s 失败: %v", e.path, err)
		return
	}
	// 空/旧格式历史（无有效状态）：保留初始资金，避免 cash=0 导致永久无法买入。
	// English: empty/legacy history (no valid state) keeps the initial capital, avoiding a permanent
	// cash=0 that makes the paper book unable to fill.
	if st.Cash <= 0 && len(st.Positions) == 0 && len(st.Trades) == 0 {
		return
	}
	if st.InitialCapital > 0 {
		e.cfg.InitialCapital = st.InitialCapital
	}
	if st.MaxPositions > 0 {
		e.cfg.MaxPositions = st.MaxPositions
	}
	// 种类数硬上限落盘恢复：与 MaxPositions 同口径，仅 >0 时覆盖。
	// 老 paper.json 无此字段（反序列化为 0）时保留 ConfigFromRules 装配值，向后兼容。
	if st.MaxDistinctStocks > 0 {
		e.cfg.MaxDistinctStocks = st.MaxDistinctStocks
	}
	e.cash = st.Cash
	e.realized = st.Realized
	if st.Positions != nil {
		e.positions = st.Positions
	}
	e.trades = st.Trades
	e.equity = st.Equity
	// 恢复战法资金池：旧数据（无 Pools）按现金建单池（分仓前行为一致）；有 Pools 时还原各池现金，
	// 并按其求和兜底现金（历史现金字段与池和一致性修正）。
	// English: restore strategy pools — legacy data without Pools becomes the single pool {"": cash} (same as
	// before allocation); with Pools, per-pool cash is restored and the aggregate cash is reconciled to it.
	if st.Pools != nil && len(st.Pools) > 0 {
		e.pools = st.Pools
		e.poolTypes = st.PoolTypes
		sum := 0.0
		for _, v := range e.pools {
			sum += v
		}
		if sum > 0 {
			e.cash = sum
		}
	} else {
		e.pools = map[string]float64{"": e.cash}
	}
	// 恢复战法资金池持久化表现：旧数据无 PoolPerf 时按池类型初始化空记录。
	// English: restore persisted pool performance; legacy data without PoolPerf gets empty records.
	if st.PoolPerf != nil {
		e.poolPerf = st.PoolPerf
	}
	// 恢复每池持仓上限（旧数据无则留空，各池不单独设限）。
	// English: restore per-pool position caps (legacy data leaves them empty — no per-pool limits).
	if st.PoolMaxPos != nil {
		e.poolMaxPos = st.PoolMaxPos
	}
	// §R0.2 恢复 hasFilled 和 poolBuyRules
	e.hasFilled = st.HasFilled
	if st.PoolBuyRules != nil {
		e.poolBuyRules = st.PoolBuyRules
	}
	// §Phase3 恢复 A/B 对照组标记（旧数据无则初始化空表）
	// English: Phase-3 restore A/B group tags (legacy data initializes an empty table).
	if st.PoolGrp != nil {
		e.poolGrp = st.PoolGrp
	}
	// §Phase4 恢复每池参考 IR（旧数据无则初始化为空表）
	// English: Phase-4 restore per-pool reference IR (legacy data initializes an empty table).
	if st.PoolIR != nil {
		e.poolIR = st.PoolIR
	}
	// §C 从持久化的 poolTypes 还原规则细分池标记（fac_/pat_ 前缀）
	for _, k := range e.poolTypes {
		if IsRulePoolKey(k) {
			e.extraPoolKeys[k] = true
		}
	}
	// 恢复订单生命周期（旧数据无此字段 → 空列表，兼容）。
	// English: restore order lifecycle (legacy data without the field → empty list).
	if st.Orders != nil {
		e.orders = st.Orders
	}
	// §T1-PARTIAL 恢复残量退出意图（旧数据无此字段 → 保持 New 建好的空表）。
	// 逐条按持仓表自愈：持仓已不在账或数量已归零的意图直接丢弃，避免重启后拿一条指向空仓的
	// 欠账去下单（runPendingExitsLocked 也有同一道守卫，这里是让它无活可派）。
	// English: restore residual exits; intents whose position no longer exists are dropped on load so a
	// restart never carries an obligation against a flat book.
	if st.PendingExits != nil {
		e.pendingExits = make(map[string]*PendingExit, len(st.PendingExits))
		for code, pe := range st.PendingExits {
			if pe == nil || pe.WantQty <= 0 {
				continue
			}
			if p := e.positions[code]; p == nil || p.Qty <= 0 {
				continue
			}
			pe.Code = code
			e.pendingExits[code] = pe
		}
	}
	// §SHORT-3 恢复做空侧：存在持久化空头/池现金时以磁盘为准覆盖 New 的预算初值
	// （shortCash 在 New 用 cfg.ShortCapital 播种，重启后必须以实际余额恢复，防预算重置资金凭空放大）。
	// English: §SHORT-3 — restore the short book; persisted cash overrides the New-time budget seed
	// so restarts never inflate the margin pool back to its configured capital.
	if st.Shorts != nil {
		e.shorts = st.Shorts
	}
	if st.ShortCash > 0 || len(st.Shorts) > 0 || st.ShortRealized != 0 {
		e.shortCash = st.ShortCash
	}
	e.shortRealized = st.ShortRealized
	if st.ShortFeeDone != nil {
		e.shortFeeDone = st.ShortFeeDone
	}
	if st.ShortOpenSeen != nil {
		e.shortOpenSeen = st.ShortOpenSeen
	}
	// §T-MODE 恢复做 T 回转账（旧数据无此字段 → 空表，行为与本批之前完全一致）。
	// 不做逐条自愈：一条 open 态回转跨重启后仍要按"次日配对/收摊"处理，那正是它存在的意义；
	// 真的失去对象时（持仓已被清盘重置）rollTRoundsLocked 会在下一轮明确留痕收摊。
	// English: restore the T-round ledger. Open rounds are deliberately NOT pruned on load — carrying
	// them across a restart is the point; a round whose position disappeared is unwound with a reason
	// on the next round instead of vanishing silently.
	if st.TRounds != nil {
		e.tRounds = st.TRounds
	}
	// §ANCHOR-T1 恢复首买锚点簿（旧数据无此字段 → 空簿，行为与本批之前一致：
	// 下次建仓按本笔成交冻结）。过期的行不在这里清——判据是"同一交易日才沿用"，
	// 下一次建仓的写路径会顺手清掉更早的日子。
	// English: restore the anchor book; stale days are pruned on the next freeze, not here.
	if st.AnchorBook != nil {
		e.anchorBook = st.AnchorBook
	}
	// §ANCHOR-FIRST W3 存量锚点回填：加载完成、持仓就位后立刻补一次（幂等，只有真的补了才落盘）。
	// 放在 load 而不是启动期一次性迁移里：纸面账本是**按账号懒加载**的，启动时那些账本还没被读进来，
	// 挂在启动钩子上会漏掉所有"启动后才第一次被访问"的账号。
	// English: W3 legacy anchor backfill runs right after the positions are restored. It belongs here and
	// not in a startup migration because paper books are lazily loaded per account — a startup hook would
	// miss every book first touched after boot.
	// §DYN-T 口径收紧：加载时只回填**层账可证的首买价**；成本回落档必须走 owner 签字后的
	// BackfillAnchors（见 anchor_backfill.go 头注），否则"打开账本"就等于把摊薄成本写成锚点。
	if filled, skipped := e.BackfillAnchorsOnLoad(); filled > 0 || skipped > 0 {
		log.Printf("[paper] §DYN-T 加载期锚点回填 %s：首买价回填%d 无价可回填%d（成本档须走签字回填）",
			e.path, filled, skipped)
	}
	e.backfillPoolPerfLocked()
	e.trimTradesLocked()
}

// backfillPoolPerfLocked 兼容迁移：保证每个池的累计成本基准 ≥ 当前持仓成本合计。
// 旧数据（分仓性能统计上线前建的池）没有完整 PoolPerf.Cost：即使有少量新买入累计了成本，
// 历史持仓的成本从未记入池，导致分母偏小、浮盈/浮亏被异常放大（如 -150%）。
// 回填 = max(池已记成本, 当前持仓成本合计)，只补足缺失部分：
//   - 正常按新代码累计的池（Cost 已含全部买入，≥ 持仓成本）不受影响；
//   - 只有持仓成本未记入的旧池会补到持仓成本合计（作为部署资本的下限基准）。
//
// 调用方须持锁；有变更则落盘。
// English: compatibility migration — guarantees every pool's cumulative-cost basis ≥ the sum of its
// open positions' cost. Legacy pools (created before the pool-performance feature) lack a complete
// PoolPerf.Cost: even if a few post-upgrade buys accrued cost, the historical positions' cost was never
// recorded, shrinking the denominator and blowing up floating P&L into absurd percentages (e.g. -150%).
// Backfill = max(recorded cost, open-position cost sum), only topping up the shortfall:
//   - pools already accruing full cost under the new code (Cost ≥ position cost) are untouched;
//   - only legacy pools whose position cost was never recorded get topped up to their position-cost sum
//     (a floor basis for the actually deployed capital).
//
// Caller must hold the lock; persists on any change.
func (e *Engine) backfillPoolPerfLocked() {
	if len(e.positions) == 0 {
		return
	}
	if e.poolPerf == nil {
		e.poolPerf = make(map[string]*PoolPerf)
	}
	changed := false
	// 按池汇总当前持仓成本
	posCost := map[string]float64{}
	for _, p := range e.positions {
		posCost[p.StrategyType] += p.Cost
	}
	for k, cost := range posCost {
		perf := e.poolPerf[k]
		if perf == nil {
			e.poolPerf[k] = &PoolPerf{Cost: cost}
			changed = true
			continue
		}
		if perf.Cost < cost {
			perf.Cost = cost
			changed = true
		}
	}
	if changed {
		e.persist()
	}
}

// trimTradesLocked 清理超过保留期（3 个月）的成交记录（调用方须持锁）。
// 按成交时间过滤；trades 数组长度变化时原地压缩。供成交日志长期留档、分析用。
// English: drops fills older than the retention window (3 months); caller must hold the lock.
// Filters by fill time and compacts in place when the length changes. Keeps the trade log for analysis.
func (e *Engine) trimTradesLocked() {
	if len(e.trades) == 0 {
		return
	}
	cutoff := time.Now().Add(-tradeRetention)
	out := e.trades[:0]
	for _, t := range e.trades {
		if t.Time.After(cutoff) {
			out = append(out, t)
		}
	}
	if len(out) != len(e.trades) {
		e.trades = out
	}
	// 订单生命周期同窗口清理 + 绝对上限（防拒绝风暴撑爆文件）。
	// English: order lifecycle trimmed on the same window plus an absolute cap (reject storms can't bloat the file).
	if len(e.orders) > 0 {
		oout := e.orders[:0]
		for _, o := range e.orders {
			if o.CreatedAt.After(cutoff) {
				oout = append(oout, o)
			}
		}
		e.orders = oout
	}
	if capOrderLimit > 0 && len(e.orders) > capOrderLimit {
		e.orders = e.orders[len(e.orders)-capOrderLimit:]
	}
}

// capOrderLimit 订单记录绝对上限（超出丢最旧）。
// English: absolute order-record cap (oldest dropped beyond it).
const capOrderLimit = 2000

// recordOrderLocked 追加一条订单生命周期记录（须持锁调用；不主动 persist，由成交路径统一落盘）。
// English: appends one order-lifecycle record (caller holds the lock; no persist here — fill paths persist).
func (e *Engine) recordOrderLocked(o Order) {
	if o.ID == "" {
		o.ID = newOrderID()
	}
	if o.CreatedAt.IsZero() {
		o.CreatedAt = time.Now()
	}
	e.orders = append(e.orders, o)
}

// recordBuyRejectLocked 记录一笔「自动撮合买入被拒」订单留痕，同一原因按码去重。
// §统一纪律·探针改为每轮重放全量活跃买入信号后，不可撮合信号（持仓上限/涨停/无行情/
// 池未启用/资金不足等）会每 5s 触达一次——同一原因只留痕一次，防止 orders 表与磁盘写被刷爆；
// 成功成交路径会清除该码记录（见 OnSignals fillLocked 成功后 delete）。
// English: records a rejected auto-buy order, deduplicated by (code, reason). With the probe re-feeding
// the full active buy set every round, an unfillable code would otherwise log a rejected order every 5s;
// the same reason is audited once. Cleared on a successful fill (see OnSignals).
func (e *Engine) recordBuyRejectLocked(o Order, reason string) {
	if e.lastBuyReject == nil {
		e.lastBuyReject = map[string]string{}
	}
	if e.lastBuyReject[o.Code] == reason {
		return
	}
	e.lastBuyReject[o.Code] = reason
	o.Reason = reason
	e.recordOrderLocked(o)
}

// SetSideAdmission 注入本轮侧策略与准入回调；手动买入/加仓不调用此入口。
func (e *Engine) SetSideAdmission(st signalctl.SidePolicyState, admit BuyAdmissionFunc) {
	e.mu.Lock()
	e.sidePolicy, e.sideAdmission = st, admit
	e.mu.Unlock()
}

// sideSameDayLocked 只认纸面自动买入意图；侧策略自己拒绝的订单尚未建立买入意图，不回流成
// same_symbol_day，否则第一次 L1 拒绝会把后续真实原因改写成另一条硬闸。
func (e *Engine) sideSameDayLocked(code string, now time.Time) bool {
	day := cntime.DayCompactOf(now)
	for _, o := range e.orders {
		if o.Code != code || o.Side != "buy" || cntime.DayCompactOf(o.CreatedAt) != day {
			continue
		}
		if o.Kind != "自动撮合" && o.Kind != "自动加仓" {
			continue
		}
		if strings.HasPrefix(o.Reason, "side_policy_") {
			continue
		}
		return true
	}
	return false
}

// sideAdmitLocked 在纸面撮合前按真实持仓区分新开/加仓，并注入逐票左右侧权重。
func (e *Engine) sideAdmitLocked(s *combat_agent.Signal, now time.Time) (bool, string) {
	if !e.sidePolicy.Enabled {
		return true, ""
	}
	if e.sideAdmission == nil {
		return false, "side_policy_evidence_unavailable"
	}
	heldQty := 0.0
	if p := e.positions[s.Code]; p != nil && p.Qty > 0 {
		heldQty = float64(p.Qty)
	}
	intent := "new"
	if heldQty > 0 {
		intent = "add"
	}
	if s.SideWeight <= 0 || math.IsNaN(s.SideWeight) {
		weight := 1.0
		if s.EntryStyle == "left" {
			weight = e.sidePolicy.LeftWeight
		} else if s.EntryStyle == "right" {
			weight = e.sidePolicy.RightWeight
		}
		s.SideWeight = signalctl.CombineSideWeight(1, weight)
	}
	return e.sideAdmission(*s, intent, heldQty, e.sideSameDayLocked(s.Code, now), now)
}

// SetStrategyPools 设置启用的战法资金池（按当前现金均分，key 集合 = types + ""）。
// 幂等：types 集合未变化时保留各池现金（热加载/重复注入安全）；
// 集合变化时按当前总现金重新均分并持久化。
// 注入路径：engine.ActivePoolTypes → registry.SetPaperPools → 各账号 pe.SetStrategyPools。
// English: configures the enabled strategy cash pools (split the current cash evenly, key set = types +
// ""). Idempotent: an unchanged type set keeps per-pool cash intact (safe for hot reload / repeated
// injection); a changed set re-splits the current total cash evenly and persists. Injected via
// engine.ActivePoolTypes → registry.SetPaperPools → each account's pe.SetStrategyPools.
func (e *Engine) SetStrategyPools(types []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	// 规范化排序比较，集合比较与输入顺序无关
	// English: normalized sorted comparison makes the set comparison order-insensitive.
	// §C 合并保留规则细分池（fac_1/pat_2…）——引擎配置同步只管基础类型，
	// 规则池由 EnsurePool 生命周期管理，重建/比较时都必须并入集合。
	merged := append([]string(nil), types...)
	for k := range e.extraPoolKeys {
		if !containsStr(merged, k) {
			merged = append(merged, k)
		}
	}
	sorted := append([]string(nil), merged...)
	sort.Strings(sorted)
	cur := append([]string(nil), e.poolTypes...)
	sort.Strings(cur)
	if equalStrings(sorted, cur) {
		return // 集合未变：保留各池现金
	}
	e.poolTypes = merged
	e.rebuildPoolsLocked()
	log.Printf("[paper] 战法资金池已按 %v 均分：每池 %.2f", e.poolTypes, e.pools[""])
}

// rebuildPoolsLocked 按当前 poolTypes 重建资金池：总现金均分到 types + "" 每池（须持锁调用）。
// 未分仓（poolTypes 为空）时退化为单池 {"": cash}，与分仓前行为一致。
// English: rebuilds the pools from poolTypes: the total cash is split evenly across types + "" (caller
// must hold the lock). With no allocation (empty poolTypes) it degrades to the single pool {"": cash},
// identical to pre-allocation behavior.
func (e *Engine) rebuildPoolsLocked() {
	if len(e.poolTypes) == 0 {
		e.pools = map[string]float64{"": e.cash}
	} else {
		keys := append([]string(nil), e.poolTypes...)
		keys = append(keys, "") // 其他/手动池
		share := e.cash / float64(len(keys))
		e.pools = make(map[string]float64, len(keys))
		for _, k := range keys {
			e.pools[k] = share
		}
	}
	// 池集合变化：为每个池确保持久化表现记录存在（保留已有 Cost/Realized）。
	// English: on a pool-set change, ensure each pool has a persisted-performance record (keeps any
	// existing Cost/Realized).
	if e.poolPerf == nil {
		e.poolPerf = make(map[string]*PoolPerf)
	}
	for k := range e.pools {
		if e.poolPerf[k] == nil {
			e.poolPerf[k] = &PoolPerf{}
		}
	}
	// 池集合变化：为每个池初始化持仓上限记录（0=该池不单独设限）。
	// English: ensure each pool has a position-cap entry (0 = no per-pool limit).
	if e.poolMaxPos == nil {
		e.poolMaxPos = make(map[string]int)
	}
	for k := range e.pools {
		if _, ok := e.poolMaxPos[k]; !ok {
			e.poolMaxPos[k] = 0
		}
	}
}

// equalStrings 顺序无关的字符串切片相等比较（SetStrategyPools 幂等判断用）。
// English: order-insensitive string-slice equality (used for SetStrategyPools idempotency).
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

// StrategyPools 返回各战法资金池的展示快照（前端分仓条：池余量/占比/持仓数/累计表现）。
// English: returns each strategy pool's display snapshot (frontend allocation strip:
// balance/ratio/positions/cumulative performance).
func (e *Engine) StrategyPools() []StrategyPoolState {
	e.mu.Lock()
	defer e.mu.Unlock()
	total := 0.0
	for _, v := range e.pools {
		total += v
	}
	keys := append([]string(nil), e.poolTypes...)
	keys = append(keys, "")
	sort.Strings(keys)
	out := make([]StrategyPoolState, 0, len(keys))
	for _, k := range keys {
		cash := e.pools[k]
		ratio := 0.0
		if total > 0 {
			ratio = cash / total * 100
		}
		cnt := 0
		floating := 0.0
		for _, p := range e.positions {
			if p.StrategyType == k {
				cnt++
				floating += p.PnL()
			}
		}
		perf := e.poolPerf[k]
		var cost, realized float64
		if perf != nil {
			cost = perf.Cost
			realized = perf.Realized
		}
		retPct := 0.0
		if cost > 0 {
			retPct = (realized + floating) / cost * 100
		}
		out = append(out, StrategyPoolState{
			Key:       k,
			Label:     e.poolLabelOf(k),
			Cash:      cash,
			RatioPct:  ratio,
			Positions: cnt,
			MaxPos:    e.poolMaxPos[k],
			Cost:      round2(cost),
			Realized:  round2(realized),
			Floating:  round2(floating),
			ReturnPct: round2(retPct),
			Stats:     e.statsFor(&k),
			BuyRule:   e.poolBuyRules[k],
		})
	}
	return out
}

// Reconfigure 确认资金：按新初始资金/持仓上限重开模拟盘，并落盘固化。
// 语义（对应前端"确认资金"按钮）：
//   - initialCapital > 0 时设置新初始资金（否则沿用当前初始资金）
//   - maxPositions >= 0 时设置新持仓上限（0 = 不设限，由资金自然决定）
//   - 现金重置为新初始资金，清空当前持仓与已实现盈亏
//   - 净值曲线从新资金重新记录（equity 清空，重新按日 Snapshot）
//   - 成交日志保留（trades 不清，3 个月自动清理继续生效）——历史交易固化，改资金不丢
//
// English: Reconfigure reopens the paper book with a new starting capital / position cap and persists.
// Semantics (the frontend "confirm capital" action):
//   - a positive initialCapital sets the new starting capital (otherwise the current one is kept)
//   - a non-negative maxPositions sets the new position cap (0 = unlimited, driven by the balance)
//   - cash resets to the new starting capital; current positions and realized P/L are cleared
//   - the equity curve restarts from the new capital (equity cleared, re-snapshotted daily)
//   - the fill log is preserved (trades kept; the 3-month retention still applies) — history survives a
//     capital change instead of being wiped.
func (e *Engine) Reconfigure(initialCapital float64, maxPositions int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if initialCapital > 0 {
		e.cfg.InitialCapital = initialCapital
	}
	if maxPositions >= 0 {
		e.cfg.MaxPositions = maxPositions
	}
	// §R9 留痕修复：清存量持仓必须写审计订单并镜像平仓——此前静默清空，
	// 线上实证出现"早间 7 笔成交凭空变 2 笔持仓"无法追溯的事故。
	// English: R9 fix — clearing holdings now writes audit orders and fires the close mirror; the
	// silent wipe previously made positions vanish without a trace (confirmed in production).
	cleared := make([]*Position, 0, len(e.positions))
	for _, p := range e.positions {
		cleared = append(cleared, p)
	}
	for _, p := range cleared {
		price := p.Mark
		if price <= 0 {
			price = p.CostPrice
		}
		qty := p.Qty
		e.recordOrderLocked(Order{Code: p.Code, Name: p.Name, Strategy: p.Strategy,
			StrategyType: p.StrategyType, Side: "sell", Kind: "重配资金清仓",
			Price: price, Qty: qty, Status: "filled", Reason: "确认资金/改上限清存量", CreatedAt: time.Now()})
		e.mirrorCloseLocked(p.Code, price, float64(qty), "模拟盘重配资金")
		log.Printf("[paper] 重配资金清仓留痕 %s(%s) %d股 @%.2f", p.Code, p.Name, qty, price)
	}
	e.cash = e.cfg.InitialCapital
	e.positions = make(map[string]*Position)
	// §T1-PARTIAL：重配资金清空持仓时必须同批注销残量意图——意图按 code 记，若留着，之后重新买入
	// 同一只票会被一条属于上一个仓的旧意图在次日卖掉。
	// English: the capital-reset wipe must also drop residual-exit intents — they are keyed by code, so a
	// stale one would sell a freshly re-opened position in it next day.
	e.pendingExits = make(map[string]*PendingExit)
	e.equity = nil
	e.realized = 0
	e.poolPerf = make(map[string]*PoolPerf)
	e.rebuildPoolsLocked() // 新资金按当前池集合重新均分
	e.persist()
}

// Reset 清盘重置：不改资金/持仓上限，按当前初始资金恢复现金，清空持仓/成交/净值/已实现盈亏。
// 对应前端"清盘重置"按钮——只清空重开，不修改用户已自定义的资金与上限设置。
// English: Reset liquidates the whole book without touching capital/cap: cash restores to the current
// initial capital, while positions/trades/equity/realized are all cleared. Backs the frontend
// "清盘重置" button — it only clears, never changes the user's customized capital and cap.
func (e *Engine) Reset() {
	e.mu.Lock()
	defer e.mu.Unlock()
	// 全局重置镜像（阶段1.2）：report 账中 pap_ 开头的模拟盘记录一并平仓（按估值价），
	// 手动录入的非镜像记录不动。
	// English: global-reset mirror (unified books) — pap_-prefixed report records close at mark price;
	// manually entered non-mirrored records are untouched.
	if e.onClose != nil {
		for _, p := range e.positions {
			e.onClose(p.Code, p.Mark, float64(p.Qty), "模拟盘重置")
		}
	}
	e.cash = e.cfg.InitialCapital
	e.positions = make(map[string]*Position)
	e.trades = nil
	e.equity = nil
	e.hasFilled = false // 清盘后回到"未成交不记净值"状态，直到再产生成交
	e.realized = 0
	e.poolPerf = make(map[string]*PoolPerf)
	e.trimDone = make(map[string]string)
	// §T1-PARTIAL：清盘同样注销全部残量退出意图（持仓已清，意图指向的 code 不复存在；留着会在
	// 重新买入同码后被次日补卖）。
	// English: 清盘重置 also drops every residual-exit intent, so a re-bought code can't inherit an old book's intent.
	e.pendingExits = make(map[string]*PendingExit)
	// §修复 P2#21：清盘重开应重置运行时纪律——旧实现残留 on-buy 计费/dayStartCash（poolDiscipline）
	// 与清仓冷却（reEntry）到下次清盘：重置后立刻买入会被"重置前的今日计数/预算分母"与
	// 已在冷跟踪中但本次清空的记录拦截，和"只清空重开"的语义冲突。
	// English: P2#21 — a fresh book should also clear the runtime discipline: the old Reset left the
	// per-pool buy counters/budget denominator (poolDiscipline) and the close-cooldown map (reEntry)
	// intact, so a buy right after 清盘重置 could be blocked by pre-reset tallies — contradicting the
	// "liquidate and restart clean" contract.
	e.poolDiscipline = make(map[string]poolDiscipline)
	e.reEntry = newReEntryTracker()
	// §ANCHOR-T1：清盘是账本重开（不是市场行为），锚点簿一并清空——否则重置后新建的仓会带着
	// 上一本账的首买价当风险线（"清盘了但止损线还是旧的"）。
	e.anchorBook = make(map[string]anchorBookEntry)
	// §SHORT-3 做空侧同步清盘：空头清零、池现金按预算重新开设（融券负债随持仓一并注销，
	// 纸面无真实对手方）。
	// English: §SHORT-3 — the global reset also liquidates the short book and re-funds the margin
	// pool from configured capital (paper-only, no real counterparty).
	e.shorts = make(map[string]*ShortPosition)
	e.shortCash = e.cfg.ShortCapital
	e.shortRealized = 0
	e.shortFeeDone = make(map[string]string)
	e.shortOpenSeen = make(map[string]string)
	e.rebuildPoolsLocked() // 现金恢复后按当前池集合重新均分
	e.persist()
}

// ResetPool 单池清盘：只清该战法资金池的持仓与持久化表现（按最后估值价平仓回补池现金，
// 累计成本/已实现盈亏归零），其余池与全局净值/成交日志不受影响。
// 对应前端"清盘本池"按钮（选中某分仓 tab 时出现）。
// English: ResetPool liquidates a single strategy pool only — closes its positions at the last mark
// price (proceeds return to the pool), zeroing that pool's cumulative cost/realized, while other pools
// and the global equity/fill log are untouched. Backs the frontend "清盘本池" button (shown when a
// pool tab is selected).
func (e *Engine) ResetPool(key string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	proceeds := 0.0
	closed := 0
	var clearedCodes []string
	for code, p := range e.positions {
		if p.StrategyType == key {
			// §修复 S6（2026-08-29）：清盘回补现金优先用估值价(Mark)，未估值(Mark<=0，盘后/
			// 未快照)按成本(Cost)回补，避免现金凭空消失、破坏分仓守恒。
			mv := p.MarketValue()
			markPrice := p.Mark
			if p.Mark <= 0 && p.Cost > 0 {
				mv = p.Cost
				if p.CostPrice > 0 {
					markPrice = p.CostPrice
				}
			}
			proceeds += mv
			delete(e.positions, code)
			// §T1-PARTIAL：本池清盘也注销该码的残量意图（池已清，意图不能再在次日替用户卖出重开的仓）。
			// English: single-pool liquidation drops that code's residual intent for the same reason.
			delete(e.pendingExits, code)
			// §ANCHOR-T1：单池清盘同样是账本重开，锚点簿里这个码的旧行一并清掉。
			clearedCodes = append(clearedCodes, code)
			closed++
			// 清盘镜像（阶段1.2）：report 账对应记录同步平仓（按估值价/成本价结算）。
			// English: liquidation mirror (unified books) — the report-book record closes in sync
			// (settled at the mark/cost price).
			e.mirrorCloseLocked(code, markPrice, float64(p.Qty), "分仓清盘")
		}
	}
	if proceeds > 0 {
		e.pools[key] += proceeds
		e.cash += proceeds
	}
	e.clearAnchorBookLocked(clearedCodes) // §ANCHOR-T1：清盘不是市场行为，旧锚点不许带进新账
	if e.poolPerf[key] != nil {
		// §P1-I 一致性：单池清盘后该池累计表现（含胜率计数/成本/已实现）整块归零，
		// 此前只清了 Cost/Realized，WinRate 等派生计数残留导致清盘后统计失真。
		e.poolPerf[key] = &PoolPerf{}
	}
	// §P1-I 一致性：清掉该池当日纪律计数（次数/花费/冷却），否则同日再次清盘后
	// 旧 spentToday/lastBuyAt 仍生效 → 预算/冷却误判把新开仓挡在门外。
	delete(e.poolDiscipline, key)
	// 清掉该池成交记录（该池已清盘，避免统计仍从全局日志累出信号数）
	// English: drop the pool's fills (the pool is liquidated, so stats must not count its fills again).
	if len(e.trades) > 0 {
		out := e.trades[:0]
		for _, t := range e.trades {
			if t.StrategyType != key {
				out = append(out, t)
			}
		}
		e.trades = out
	}
	log.Printf("[paper] 单池清盘 %s：平仓 %d 笔回池 %.2f", strategyPoolLabel(key), closed, proceeds)
	e.persist()
}

// Deposit 注入资金（增量）：现金 += amount，并按当前各池占比分配新增资金，保留全部持仓/净值/成交日志。
// 收益基准 initial_capital 同步累计（+amount），使总收益基于真实累计投入计算，而非被注入稀释。
// 对应前端"注入资金"按钮（区别于清盘重置：只加钱、不清仓）。
// English: Deposit adds capital incrementally — cash += amount, distributed to the pools by their current
// share; positions / equity / fill log are all kept. The return basis (initial_capital) accumulates so
// total_return is computed against the true cumulative investment instead of being diluted by deposits.
// Backs the frontend "注入资金" action (unlike a liquidation reset: it only adds money, never clears).
func (e *Engine) Deposit(amount float64) {
	if amount <= 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	total := 0.0
	for _, v := range e.pools {
		total += v
	}
	e.cash += amount
	e.cfg.InitialCapital += amount
	if total > 0 {
		for k, v := range e.pools {
			e.pools[k] = v + amount*(v/total)
		}
	} else if len(e.pools) > 0 {
		share := amount / float64(len(e.pools))
		for k := range e.pools {
			e.pools[k] = share
		}
	}
	log.Printf("[paper] 注入资金 +%.2f → 现金=%.2f 累计投入=%.2f 持仓保留=%d",
		amount, e.cash, e.cfg.InitialCapital, len(e.positions))
	e.persist()
}

// SetMaxPositions 设置自定义持仓上限（>0 生效；0/负数=不设限，由资金自然决定），并持久化。
// English: sets the custom position cap (>0 applies; <=0 means unlimited, driven by the balance) and persists it.
func (e *Engine) SetMaxPositions(n int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if n < 0 {
		n = 0
	}
	e.cfg.MaxPositions = n
	e.persist()
}

// SetMaxDistinctStocks 设置持有股票种类数硬上限（>0 生效；0/负数=不设限），并持久化。
// 与 SetMaxPositions 的区别：本上限在 dynamic 预算模式下同样生效。
// English: sets the distinct-stock hard cap (mode-agnostic) and persists it.
func (e *Engine) SetMaxDistinctStocks(n int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if n < 0 {
		n = 0
	}
	e.cfg.MaxDistinctStocks = n
	e.persist()
}

// SetPoolCaps 设置每池持仓上限（key=策略类型；n<=0 = 该池不单独设限）。
// 与全局持仓上限解耦：池上限是全局上限之内的子约束，Σ池上限 ≤ 全局上限由调用方（前端）守恒校验。
// 池集合变化的池自动初始化；仅覆盖传入的池，其余保留。持久化。
// English: sets per-pool position caps (key = strategy type; n<=0 = no per-pool limit). Decoupled from
// the global cap — pool caps are sub-constraints within it; Σpool caps ≤ the global cap is conserved by
// the caller (frontend). Only the given pools are set; others keep their values. Persisted.
func (e *Engine) SetPoolCaps(caps map[string]int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.poolMaxPos == nil {
		e.poolMaxPos = make(map[string]int) // 首建时初始化每池持仓上限表
	}
	for k, n := range caps {
		if n < 0 {
			n = 0 // 负数视为不设限（0）
		}
		e.poolMaxPos[k] = n
	}
	e.persist()
}

// SetPoolAllocs 设置每池资金分配（key=策略类型 → 目标现金额），并按总和守恒重排：Σ池现金=总现金，
// 各池目标额缩放为与总现金一致（总现金含持仓占用，故按当前现金占比分配可用现金）。
// 仅覆盖传入的池；未传的池按剩余现金均分。持久化。
// English: sets per-pool cash allocations (key → target cash) with conservation: Σpool cash = total
// cash, targets scaled to the total. Only the given pools are set; unmentioned pools split the rest
// evenly. Persisted.
func (e *Engine) SetPoolAllocs(allocs map[string]float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(allocs) == 0 || len(e.pools) == 0 {
		return
	}
	total := 0.0
	for _, v := range e.pools {
		total += v
	}
	// 先按传入目标分配，剩余现金再均分给未指定的池
	assigned := 0.0
	rest := make([]string, 0, len(e.pools))
	for k := range e.pools {
		if v, ok := allocs[k]; ok && v > 0 {
			e.pools[k] = v
			assigned += v
		} else {
			rest = append(rest, k)
		}
	}
	if assigned >= total {
		// 目标合计超总现金：等比压缩（守恒）
		for k := range e.pools {
			e.pools[k] = e.pools[k] / assigned * total
		}
	} else if len(rest) > 0 {
		remain := total - assigned
		share := remain / float64(len(rest))
		for _, k := range rest {
			e.pools[k] = share
		}
	}
	e.cash = total
	log.Printf("[paper] 资金分配已自定义：%v 总现金 %.2f", e.pools, total)
	e.persist()
}

// ResetPoolAllocs 恢复资金分配为均分（清空自定义分配）：按当前池集合把总现金均分到各池。
// 保留每池持仓上限（poolMaxPos 不动）。持久化。
// English: restores the cash allocation to an even split (clears custom allocations): the total cash is
// split evenly across the current pool set. Per-pool position caps (poolMaxPos) are kept. Persisted.
func (e *Engine) ResetPoolAllocs() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.pools) == 0 {
		return
	}
	total := 0.0
	for _, v := range e.pools {
		total += v
	}
	share := total / float64(len(e.pools))
	for k := range e.pools {
		e.pools[k] = share
	}
	e.cash = total
	log.Printf("[paper] 资金分配已恢复均分：每池 %.2f 总现金 %.2f", share, total)
	e.persist()
}

// Trades 返回成交记录（最新在前）。
// English: returns the fill records (newest first).
func (e *Engine) Trades() []Trade {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Trade, len(e.trades))
	copy(out, e.trades)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out
}

// Orders 返回订单生命周期记录（最新在前；阶段1.3 信号→订单→成交/拒绝 全留痕）。
// English: returns order-lifecycle records (newest first; full signal→order→outcome audit).
func (e *Engine) Orders() []Order {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Order, len(e.orders))
	copy(out, e.orders)
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// Equity 返回净值序列。
// English: returns the equity curve.
func (e *Engine) Equity() []EquityPoint {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]EquityPoint, len(e.equity))
	copy(out, e.equity)
	return out
}

// PoolStats 返回某战法资金池的独立绩效/信号质量汇总（前端分仓 tab 统计卡用）。
// 收益基准 = 该池累计买入成本（按买入后计数），已实现盈亏 = 该池持久化 realized。
// English: returns a strategy pool's own performance/signal-quality summary (used by the frontend
// stat cards when that pool tab is selected). The return basis is the pool's cumulative buy cost
// (counted after buy); realized P&L is the pool's persisted realized value.
func (e *Engine) PoolStats(key string) Stats {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.statsFor(&key)
}

// statsFor 汇总绩效与信号质量。poolKey 为 nil = 全账号；否则仅统计该战法池
// （现金=池余量、持仓=池内持仓、成交=池内成交、收益基准=池累计买入成本）。
// 调用方须持锁。English: aggregates performance/signal quality. nil poolKey = whole account;
// otherwise scoped to that strategy pool (cash=pool balance, positions=fills scoped to the pool,
// return basis=pool cumulative buy cost). Caller must hold the lock.
func (e *Engine) statsFor(poolKey *string) Stats {
	global := poolKey == nil
	matches := func(t string) bool { return global || t == *poolKey }
	cash := e.cash
	if !global {
		cash = e.pools[*poolKey]
	}
	mv := 0.0
	openPos := 0
	for _, p := range e.positions {
		if matches(p.StrategyType) {
			mv += p.MarketValue()
			openPos++
		}
	}
	total := cash + mv
	st := Stats{
		Cash:          cash,
		MarketValue:   mv,
		TotalValue:    total,
		OpenPositions: openPos,
	}
	// §SHORT-3 做空侧统计并入全局总账（分池统计不动，融券是账户级而非战法池级）。
	// 启用时把做空权益计入 TotalValue/收益基准，并把做空池预算并入初始资金分母。
	// English: §SHORT-3 — fold short-book stats into the account-level summary (pools are per-strategy
	// and stay untouched). When funded, short equity is added to TotalValue and the short budget to
	// the initial-capital denominator, so returns stay honest about the extra deployed capital.
	if e.shortBookEnabledLocked() {
		shortEq := e.shortEquityLocked()
		margins, floatPnl := 0.0, 0.0
		for _, s := range e.shorts {
			margins += s.MarginUsed
			floatPnl += s.FloatPnl()
		}
		total += shortEq
		st.TotalValue = round2(total)
		st.ShortEnabled = true
		st.ShortCash = round2(e.shortCash)
		st.ShortMarginUsed = round2(margins)
		st.ShortFloatPnl = round2(floatPnl)
		st.ShortRealized = round2(e.shortRealized)
		st.ShortPositions = len(e.shorts)
		st.ShortEquity = round2(shortEq)
	}
	if global {
		st.InitialCapital = e.cfg.InitialCapital
		st.RealizedPnl = e.realized
		if e.shortBookEnabledLocked() {
			st.InitialCapital += e.cfg.ShortCapital // 融券预算计入总本金（收益分母与实际部署资金一致）
			st.RealizedPnl += e.shortRealized       // 已实现盈亏含融券侧结算
		}
		if st.InitialCapital > 0 {
			st.TotalReturnPct = (total - st.InitialCapital) / st.InitialCapital * 100
		}
		// 当日收益：最新净值 vs 前一交易日净值
		if len(e.equity) >= 2 {
			prev := e.equity[len(e.equity)-2].Value
			cur := e.equity[len(e.equity)-1].Value
			if prev > 0 {
				st.TodayReturnPct = (cur - prev) / prev * 100
			}
		}
		st.EquityCurvePoints = len(e.equity)
	} else {
		perf := e.poolPerf[*poolKey]
		if perf != nil {
			st.InitialCapital = perf.Cost
			st.RealizedPnl = perf.Realized
		}
		if st.InitialCapital > 0 {
			floating := 0.0
			for _, p := range e.positions {
				if p.StrategyType == *poolKey {
					floating += p.PnL()
				}
			}
			st.TotalReturnPct = (st.RealizedPnl + floating) / st.InitialCapital * 100
		}
	}

	// 胜率：按卖出记录相对对应持仓成本估算（简化：盈利卖出笔数 / 卖出笔数）
	wins, sells := 0, 0
	// 滑点统计：遍历买入成交，取每个买入的滑点与延迟
	var sumSlip, sumLat float64
	var maxLat int64
	for _, t := range e.trades {
		if !matches(t.StrategyType) {
			continue
		}
		if t.Side == "buy" {
			if t.SignalPrice > 0 {
				sumSlip += (t.Price - t.SignalPrice) / t.SignalPrice * 100
			}
			sumLat += float64(t.LatencySec)
			if t.LatencySec > maxLat {
				maxLat = t.LatencySec
			}
			st.FilledBuys++
			if t.SignalPrice > 0 {
				st.SlippageCost += (t.Price - t.SignalPrice) * float64(t.Qty)
			}
		} else {
			sells++
			// 查找对应买入价：按代码向前匹配最近一笔 buy
			for i := len(e.trades) - 1; i >= 0; i-- {
				bt := e.trades[i]
				if bt.Side == "buy" && matches(bt.StrategyType) && bt.Code == t.Code && bt.Time.Before(t.Time) {
					if (t.Price-bt.Price)*float64(t.Qty) > 0 {
						wins++
					}
					break
				}
			}
		}
	}
	if st.FilledBuys > 0 {
		st.AvgSlippagePct = sumSlip / float64(st.FilledBuys)
		st.AvgLatencySec = sumLat / float64(st.FilledBuys)
	}
	st.MaxLatencySec = maxLat
	if st.InitialCapital > 0 {
		st.SignalAmountPct = st.SlippageCost / st.InitialCapital * 100
	}
	if sells > 0 {
		st.WinRatePct = float64(wins) / float64(sells) * 100
	}
	st.TotalReturnPct = round2(st.TotalReturnPct)
	st.TodayReturnPct = round2(st.TodayReturnPct)
	st.AvgSlippagePct = round2(st.AvgSlippagePct)
	st.AvgLatencySec = math.Round(st.AvgLatencySec)
	st.SignalAmountPct = round2(st.SignalAmountPct)

	// §R2.2 绩效指标：从净值序列计算 Sharpe/最大回撤/Calmar
	eq := make([]float64, 0, len(e.equity))
	for _, ep := range e.equity {
		eq = append(eq, ep.Value)
	}
	pm := computePerfMetrics(eq, 244)
	st.SharpeRatio = math.Round(pm.Sharpe*100) / 100
	st.MaxDrawdown = math.Round(pm.MaxDrawdown*100) / 100
	st.Calmar = math.Round(pm.Calmar*100) / 100

	// §期望收益：总收益率 ÷ 成交笔数 = 每笔平均收益率（简化版，够用于趋势判断）
	if st.FilledBuys > 0 {
		st.Expectancy = math.Round(st.TotalReturnPct/float64(st.FilledBuys)*100) / 100
	}

	return st
}

// round2 四舍五入到分（两位小数），避免浮点尾差导致金额不一致。
func round2(v float64) float64 { return math.Round(v*100) / 100 }

// 撮合错误定义：全部为中文可读消息，直接透传给前端弹窗/接口返回。
// （Fill errors: human-readable Chinese messages surfaced to the frontend directly.）
var (
	errDisabled    = errMsg("模拟盘未启用")
	errNotHeld     = errMsg("未持有该股票")
	errNoQuote     = errMsg("无实时行情，无法成交")
	errHeld        = errMsg("已持有该股票")
	errMaxPos      = errMsg("已达持仓数量上限")
	errMaxDistinct = errMsg("已达持有股票种类数上限")
	errLotTooSmall = errMsg("预算不足以买入一手（整手/额度不足）")
	errCash        = errMsg("可用资金不足")
	errTPlusOne    = errMsg("T+1限制：当日买入次日方可卖出")
)

// errMsg 让普通字符串可充当 error，避免为每个错误单独建类型。
// （errMsg lets a plain string act as an error without a dedicated type per case.）
type errMsg string

// Error 实现 error 接口（errMsg 为字符串类型的轻量错误包装）。
func (e errMsg) Error() string { return string(e) }

// SetInitialCapital 显式设定初始资金额（§反馈修复：配合 Reset 使用，
// 解决多次 Deposit 累加导致 cfg.InitialCapital 被抬高后清盘基数不对的问题）。
func (e *Engine) SetInitialCapital(v float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if v > 0 {
		e.cfg.InitialCapital = v
	}
}

// ── 分仓纪律引擎（§用户反馈：因子战法触发太快打满预算；分仓买入没有严格规则）──

// PoolBuyRule 单个资金池的买入纪律规则。
// 所有字段为零值时该池不做额外限制（仅受全局持仓上限和池资金约束）。
type PoolBuyRule struct {
	MaxDailyBuys    int     `json:"max_daily_buys"`     // 每日最大买入次数（0=不限）
	CooldownMinutes int     `json:"cooldown_minutes"`   // 两次买入最小间隔分钟（0=不限）
	MinScore        float64 `json:"min_score"`          // 入场最低评分（0=不过滤；信号 Confidence≥此值才买）
	BudgetPctPerDay float64 `json:"budget_pct_per_day"` // 每日最多动用池资金的%（0=不限，如30=一天最多花池的30%）
}

// poolDiscipline 每池买入纪律运行时状态（不持久化，重启重置——保守安全）。
type poolDiscipline struct {
	buysToday    int       // 今日已买次数
	lastBuyAt    time.Time // 最近一次买入时间
	spentToday   float64   // 今日已花费金额（元）
	dayStartCash float64   // §修复 S7：本日开始时池现金（预算分母，避免越买分母越小越松）
	day          string    // 当前日期（跨日自动重置）
}

// checkPoolDisciplinePre 分仓纪律预检查（不需要 cost）：日限次数+冷却+评分门槛。
// §R7 修复：MinScore 此前从未被读取（寻优管线持续写入的门槛静默放行）。confidence 为信号
// 置信度（0~1）；manual=true 表示手动买入/加仓（用户自主决策，不受评分门槛约束）。
// §修复 P2#22：手动不再用 confidence==1.0 编码判别——真实高置信信号（置信度恰为 1.0）
// 会被旧判别误当成手动、绕过 MinScore；现以显式 manual 参数区分，刻度单标准。
// 口径兼容：MinScore>1 视为百分制评分（对比 confidence×100），≤1 视为 0~1 置信度。
// English: pool-discipline pre-check (daily count + cooldown + score gate). R7 fix: MinScore is now
// actually enforced — MinScore>1 is treated as a 0-100 scale vs confidence×100, otherwise 0-1.
// P2#22: manual is now an explicit flag instead of "confidence==1.0" — a genuine signal whose
// confidence just happens to be 1.0 was misread as manual and skipped the score gate.
func (e *Engine) checkPoolDisciplinePre(poolKey string, confidence float64, manual bool) string {
	now := time.Now()
	today := cntime.DayOf(now) // §TZ1

	d, ok := e.poolDiscipline[poolKey]
	if !ok || d.day != today {
		// §修复 S7（2026-08-29）+ FIX#4（2026-09-04）：跨日/首建条目在此刻记录"本日开始时池现金"
		// 作为预算分母。旧实现仅填 day、dayStartCash 恒为 0——首个买入当天 checkPoolBudget 读到的
		// 基准恒回退当前缩水池现金，S7 分母修复从未真正生效（越买分母越小越松）。
		// English: §FIX#4 — capture the pool's day-start cash right here, at the first buy pre-check of
		// the day (before any debit), so the budget denominator stays fixed for the whole day. The old
		// code only set `day`, leaving dayStartCash 0 and silently falling back to the shrinking pool.
		e.poolDiscipline[poolKey] = poolDiscipline{day: today, dayStartCash: e.pools[poolKey]}
		d = e.poolDiscipline[poolKey]
	}

	rule := e.poolBuyRules[poolKey]
	if rule == nil {
		return ""
	}

	// §DYN-SIZE-v3：dynamic 模式下每日买入次数退场；冷却/最低评分仍保留。
	if !e.dynamicBudgetOn() && rule.MaxDailyBuys > 0 && d.buysToday >= rule.MaxDailyBuys {
		return fmt.Sprintf("日买次数达上限(%d/%d)", d.buysToday, rule.MaxDailyBuys)
	}
	if rule.CooldownMinutes > 0 && !d.lastBuyAt.IsZero() {
		elapsed := now.Sub(d.lastBuyAt).Minutes()
		if elapsed < float64(float64(rule.CooldownMinutes)) {
			return fmt.Sprintf("冷却中(%.0f/%.0f分钟)", elapsed, float64(rule.CooldownMinutes))
		}
	}
	if rule.MinScore > 0 && !manual { // 手动买入/加仓不受评分门槛约束
		score := confidence
		if rule.MinScore > 1 {
			score = confidence * 100
		}
		if score < rule.MinScore {
			return fmt.Sprintf("评分低于门槛(%.0f<%.0f)", score, rule.MinScore)
		}
	}
	return ""
}

// checkPoolBudget 预算占比检查（需要 cost）。
func (e *Engine) checkPoolBudget(poolKey string, cost float64) string {
	if e.dynamicBudgetOn() {
		return ""
	}
	rule := e.poolBuyRules[poolKey]
	if rule == nil || rule.BudgetPctPerDay <= 0 || rule.BudgetPctPerDay >= 100 {
		return ""
	}
	d := e.poolDiscipline[poolKey]
	// §修复 S7（2026-08-29）：预算分母用"本日开始时池现金"而非当前缩水池现金，
	// 否则越买分母越小、限制越松，违背"全天动用≤池资金 X%"语义。
	baseCash := d.dayStartCash
	if baseCash <= 0 {
		baseCash = e.pools[poolKey] // 尚未记录日初现金时退回当前池现金
	}
	budget := baseCash * rule.BudgetPctPerDay / 100
	if d.spentToday+cost > budget {
		return fmt.Sprintf("日内预算超限(%.0f+%.0f>%.0f)", d.spentToday, cost, budget)
	}
	return ""
}

// recordPoolBuy 纪律检查通过后记录买入事件（更新计数和时间戳）。
func (e *Engine) recordPoolBuy(poolKey string, cost float64) {
	now := time.Now()
	today := cntime.DayOf(now) // §TZ1
	d, ok := e.poolDiscipline[poolKey]
	if !ok || d.day != today {
		// §修复 S7：跨日重置时记录本日开始时池现金作为预算分母基准。
		e.poolDiscipline[poolKey] = poolDiscipline{day: today, dayStartCash: e.pools[poolKey]}
		d = e.poolDiscipline[poolKey]
	}
	d.buysToday++
	d.spentToday += cost
	d.lastBuyAt = now
	e.poolDiscipline[poolKey] = d
}

// SetPoolBuyRule 设置单池买入纪律规则（nil=清除该池规则）。持久化。
// §A1 修复：此前缺 persist() 导致 API 下发的纪律重启即丢（与 SetPoolCaps/Allocs 不一致）。
func (e *Engine) SetPoolBuyRule(poolKey string, rule *PoolBuyRule) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if rule == nil {
		delete(e.poolBuyRules, poolKey)
	} else {
		e.poolBuyRules[poolKey] = rule
	}
	e.persist()
}

// errPoolDiscipline 分仓纪律拒绝（冷却/日限/门槛/预算）。
var errPoolDiscipline = errors.New("分仓纪律拒绝")
