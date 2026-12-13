// paper_config.go — §F-4（20260917 缺陷修复批）模拟盘撮合配置读写端点。
// 背景：rules.paper.enabled/自动卖出/单笔资金/做空预算等此前只在进程启动时装配一次
// （cmd/quant/main.go），Registry.SetPaperConfig 热同步函数零调用（死代码），改配置必须
// 重启 quant；且实盘有 /api/config/qmt 开关而模拟盘没有任何开关端点。
// 本文件补齐：GET 读当前配置（含引擎实时生效值回显）+ POST 局部更新（指针字段语义，
// 与 /api/config/qmt 一致）并立即热同步全局引擎 + 注册表模板与所有账号引擎。
// English: §F-4 — paper matching-config read/write endpoints. rules.paper was only read once at
// process start (Registry.SetPaperConfig sat dead with zero callers); these handlers persist
// pointer-field updates and hot-apply them to the global engine, the registry template and every
// per-account engine immediately — same partial-update contract as /api/config/qmt.
package server

import (
	"fmt"
	"log"
	"net/http"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/paper"
)

// paperConfigView 模拟盘撮合配置的响应视图（rules 层字段 + 引擎实时值）。
type paperConfigView struct {
	Enabled           bool    `json:"enabled"`             // 总开关（rules 层）
	AutoSell          bool    `json:"auto_sell"`           // 自动卖出（nil=开，回显归一后值）
	FixedAmount       float64 `json:"fixed_amount"`        // 每票固定买入资金
	MaxPositions      int     `json:"max_positions"`       // 持仓上限
	MaxDistinctStocks int     `json:"max_distinct_stocks"` // 持有股票种类数硬上限（0=不设限）
	// 初始资金（新清盘重置基准；不影响既有账本现金）
	InitialCapital float64 `json:"initial_capital"`
	ShortEnabled   bool    `json:"short_enabled"`    // 融券开关（归一后值）
	ShortCapital   float64 `json:"short_capital"`    // 做空池预算（0=整侧关闭）
	EngineEnabled  bool    `json:"engine_enabled"`   // 引擎当前实际生效值（热更新回显）
	EngineAutoSell bool    `json:"engine_auto_sell"` // 引擎当前自动卖出实况
}

// handleGetPaperConfig 处理 GET /api/paper/config：返回本人 rules.paper 快照与引擎实况。
func (s *Server) handleGetPaperConfig(w http.ResponseWriter, r *http.Request) {
	uid := userIDFor(r)
	if s.cfg == nil {
		writeError(w, http.StatusServiceUnavailable, "配置未接入")
		return
	}
	var v paperConfigView
	// rules 层快照：AutoSell/ShortEnabled 的 nil 按"开"回显（与引擎装配缺省语义一致，
	// 前端拿到的永远是布尔值，不再二次判 nil）。
	if rules := s.cfg.GetRulesFor(uid); rules != nil {
		v = paperConfigView{
			Enabled:           rules.Paper.Enabled,
			AutoSell:          rules.Paper.AutoSell == nil || *rules.Paper.AutoSell,
			ShortEnabled:      rules.Paper.ShortEnabled == nil || *rules.Paper.ShortEnabled,
			FixedAmount:       rules.Paper.FixedAmount,
			MaxPositions:      rules.Paper.MaxPositions,
			MaxDistinctStocks: rules.Paper.MaxDistinctStocks,
			InitialCapital:    rules.Paper.InitialCapital,
			ShortCapital:      rules.Paper.ShortCapital,
		}
	}
	if pe := s.paperEngineFor(uid); pe != nil {
		v.EngineEnabled, v.EngineAutoSell = pe.Enabled(), pe.Cfg().AutoSell
	}
	writeJSON(w, 200, v)
}

// setPaperConfigReq POST /api/paper/config 请求体：指针字段=本次要改的，nil=保持原值
// （与 setPaperStrategiesReq /api/config/qmt 同契约）。
type setPaperConfigReq struct {
	Enabled           *bool    `json:"enabled,omitempty"`
	AutoSell          *bool    `json:"auto_sell,omitempty"`
	FixedAmount       *float64 `json:"fixed_amount,omitempty"`
	MaxPositions      *int     `json:"max_positions,omitempty"`
	MaxDistinctStocks *int     `json:"max_distinct_stocks,omitempty"`
	InitialCapital    *float64 `json:"initial_capital,omitempty"`
	ShortEnabled      *bool    `json:"short_enabled,omitempty"`
	ShortCapital      *float64 `json:"short_capital,omitempty"`
}

// handleSetPaperConfig 处理 POST /api/paper/config（admin）：校验→局部落库→即时热同步。
// 热同步三层：全局模板引擎 s.paper、注册表 opts.Paper 模板（新懒加载账号继承）、
// 所有已创建账号引擎（Registry.SetPaperConfig 自本批起从死代码转正）。
// 说明：持仓上限/资金池的分池口径仍走 /api/paper/pool/config（本端点只管账户级参数）；
// 战法白名单走 /api/paper/strategies；这里改 initial_capital 不回溯既有账本。
func (s *Server) handleSetPaperConfig(w http.ResponseWriter, r *http.Request) {
	uid := userIDFor(r)
	if s.cfg == nil {
		writeError(w, http.StatusServiceUnavailable, "配置未接入")
		return
	}
	var req setPaperConfigReq
	if _, ok := decodeStrictB(w, r, &req); !ok {
		return
	}
	// 落库前的四项数值参数校验：负值一律 400 拒绝（fixed_amount/初始资金为金额、
	// max_positions 为数量、short_capital 为做空池预算，负数均无业务含义）。
	if req.FixedAmount != nil && *req.FixedAmount < 0 {
		writeError(w, http.StatusBadRequest, "fixed_amount 不能为负")
		return
	}
	if req.MaxPositions != nil && *req.MaxPositions < 0 {
		writeError(w, http.StatusBadRequest, "max_positions 不能为负")
		return
	}
	if req.MaxDistinctStocks != nil && *req.MaxDistinctStocks < 0 {
		writeError(w, http.StatusBadRequest, "max_distinct_stocks 不能为负")
		return
	}
	if req.InitialCapital != nil && *req.InitialCapital < 0 {
		writeError(w, http.StatusBadRequest, "initial_capital 不能为负")
		return
	}
	if req.ShortCapital != nil && *req.ShortCapital < 0 {
		writeError(w, http.StatusBadRequest, "short_capital 不能为负")
		return
	}
	// §0929CFG-HIST：模拟盘账户级参数住在账号级主配置文档（rules.paper）里，此前这条通道
	// 改坏了没有写前快照也没有字段级审计——初始资金/做空预算/总开关都是会影响撮合结果的量。
	trace := s.snapshotConfigWrite(userIDFor(r), uid, "paper")
	// 局部落库：只覆盖本次显式携带的指针字段，未传字段保持原值（与 /api/config/qmt 同契约）。
	// SetPaperConfigFor 原子更新该账号 rules.paper 并持久化到 config.json。
	// §0926E2E-W1B：持久化失败（含写后复读不匹配）即中止回 500——不再带着未落盘的配置继续热同步，
	// 避免"前端显示已保存、重启回退旧值"的静默降级。
	if err := s.cfg.SetPaperConfigFor(uid, func(p *config.PaperConfig) {
		if req.Enabled != nil { // 总开关：立即决定引擎是否继续接收信号/撮合
			p.Enabled = *req.Enabled
		}
		if req.AutoSell != nil { // 自动卖出：指针直传，保留 nil（未配置=默认开）语义
			p.AutoSell = req.AutoSell
		}
		if req.FixedAmount != nil { // 每票固定买入资金（元）
			p.FixedAmount = *req.FixedAmount
		}
		if req.MaxPositions != nil { // 持仓上限（只约束新开仓，不减既有持仓）
			p.MaxPositions = *req.MaxPositions
		}
		if req.MaxDistinctStocks != nil { // 种类数硬上限（不受预算模式影响）
			p.MaxDistinctStocks = *req.MaxDistinctStocks
		}
		if req.InitialCapital != nil { // 初始资金：仅作为新清盘的基准，不回溯既有账本现金
			p.InitialCapital = *req.InitialCapital
		}
		if req.ShortEnabled != nil { // 融券做空总开关（指针直传保留 nil 语义）
			p.ShortEnabled = req.ShortEnabled
		}
		if req.ShortCapital != nil { // 做空池预算（0=整侧关闭）
			p.ShortCapital = *req.ShortCapital
		}
	}); err != nil {
		log.Printf("[paper] 账号 %s 模拟盘配置保存失败: %v", uid, err)
		writeError(w, http.StatusInternalServerError, "配置保存失败（未落盘，本次修改不会在重启后保留）: "+err.Error())
		return
	}
	trace.audit(s) // §0929CFG-HIST：落盘成功后记字段级 diff（未落盘的变更不留"已变更"假账）
	log.Printf("[paper] 账号 %s 模拟盘配置已保存 %s", uid, trace.detail())
	// 热同步：以落库后的账号规则重建引擎配置（装配口径与 main.go 完全一致）。
	// ConfigFromRules 会把 AutoSell/ShortEnabled 的 nil 归一为默认值，得到引擎可直接消费的 Config。
	// §F-4（2026-11-01）：risk_gate 一并交给构建器——热更走的是同一份 Config，帽必须跟着一起来，
	// 否则"改一次模拟盘配置"会把单笔金额绝对帽悄悄清成 0（热更即失效，从读数上看不出来）。
	pc := paper.Config{}
	if rules := s.cfg.GetRulesFor(uid); rules != nil {
		sc, _ := s.cfg.GetSizingConfigFor(uid)
		pc = paper.ConfigFromRules(rules.Paper, s.paperRiskGate(uid), sc)
	}
	// 热同步第①层：全局模板引擎（旧单引擎路径）立即换用新配置，不动持仓/账本数据。
	if s.paperEngine() != nil {
		s.paperEngine().UpdateConfig(pc)
	}
	// 热同步第②层：注册表模板（Registry.SetPaperConfig 自 §F-4 起从死代码转正）——
	// 后续懒加载创建的账号引擎都继承这份配置；registry 内部会同步扩散到所有已创建账号引擎。
	if s.registry != nil {
		s.registry.SetPaperConfig(pc)
	}
	log.Printf("[paper] §F-4 账号 %s 撮合配置已热更新: enabled=%v auto_sell=%v fixed=%.0f max_pos=%d max_distinct=%d short_cap=%.0f",
		uid, pc.Enabled, pc.AutoSell, pc.FixedAmount, pc.MaxPositions, pc.MaxDistinctStocks, pc.ShortCapital)
	// §PAPER-STATE-FRESH：热同步经 Registry.SetPaperConfig 扩散到**所有已建账号引擎**，
	// 因此必须整表失效——只失效本人会让其他账号继续拿到旧 enabled（页面显示「未启用」并清空持仓）。
	invalidatePaperStateCacheAll()
	// 审计留痕（adminMiddleware 正常保证 user 非空；直调测试路径下防御 nil）。
	actor := ""
	if u := userFromContext(r); u != nil {
		actor = u.ID
	}
	opslog.Audit("paper_config", actor, uid,
		fmt.Sprintf("enabled=%v auto_sell=%v fixed_amount=%v max_positions=%v initial_capital=%v short=%v",
			req.Enabled, req.AutoSell, req.FixedAmount, req.MaxPositions, req.InitialCapital, req.ShortCapital))
	// 响应回显：以刚热更的引擎配置为准（pc 已是归一后的值），并叠加引擎实况
	// （engine_enabled/engine_auto_sell）供前端确认热更新是否已生效。
	var v paperConfigView
	v.Enabled, v.AutoSell, v.ShortEnabled = pc.Enabled, pc.AutoSell, pc.ShortEnabled
	v.FixedAmount, v.MaxPositions, v.InitialCapital, v.ShortCapital = pc.FixedAmount, pc.MaxPositions, pc.InitialCapital, pc.ShortCapital
	if pe := s.paperEngineFor(uid); pe != nil {
		v.EngineEnabled, v.EngineAutoSell = pe.Enabled(), pe.Cfg().AutoSell
	}
	writeJSON(w, 200, v)
}

// syncPaperSizing §DYN-SIZE-v3 账号 sizing 变更后，把操作员模拟盘的预算口径/缩放开关热同步到
// 共享模拟盘引擎。模拟盘账本是操作员级共享账本，因此只对操作员账号的 sizing 变更生效。
// English: hot-syncs the operator paper book's v3 budget mode/switch after a sizing change.
// The paper book is operator-scoped, so only the operator account's sizing matters.
func (s *Server) syncPaperSizing(target string) {
	if target == "" || target != s.operatorID() {
		return
	}
	rules := s.cfg.GetRulesFor(target)
	if rules == nil {
		return
	}
	sc, _ := s.cfg.GetSizingConfigFor(target)
	pc := paper.ConfigFromRules(rules.Paper, s.paperRiskGate(target), sc)
	if s.paperEngine() != nil {
		s.paperEngine().UpdateConfig(pc)
	}
	if s.registry != nil {
		s.registry.SetPaperConfig(pc)
	}
	log.Printf("[paper] §DYN-SIZE-v3 模拟盘预算口径已热更新: budget_mode=%s sizing_enabled=%v shadow=%v",
		pc.BudgetMode, pc.SizingEnabled, pc.SizingShadow)
	// 同一份模板配置扩散到所有账号引擎 ⇒ state 缓存整表失效（与 handleSetPaperConfig 同源）。
	invalidatePaperStateCacheAll()
}

// paperRiskGate §F-4（2026-11-01）：取某账号的 qmt.risk_gate，供纸面装配使用。
//
// 解析链刻意与实盘控制器**完全一致**（GetQMTConfigFor：账号自身 → 运营账号 → 全局 rules.qmt）。
// 这不是"顺手复用"，而是口径要求：该账号的实盘委托面对的正是这条链解析出来的闸门。若改成
// "只认账号自身、否则零值"，成员账号的纸面就会在实盘有帽的情况下裸奔——两本账的单笔上限不同，
// 而纸面页只显示 enabled/fixed_amount，从任何读数上都看不出来。
// English: resolves through the same chain as the live controller (own → operator → global),
// because that is the gate this account's live orders actually face; a zero-value fallback would
// let paper run uncapped while live is capped, invisibly.
func (s *Server) paperRiskGate(uid string) config.RiskGateConfig {
	if s.cfg == nil || uid == "" {
		return config.RiskGateConfig{}
	}
	if q := s.cfg.GetQMTConfigFor(uid); q != nil {
		return q.RiskGate
	}
	return config.RiskGateConfig{}
}
