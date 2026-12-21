package server

import (
	"log"
	"net/http"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/trading"
	"strings"
	"time"
)

// handleGetQMTConfig 处理 GET /api/config/qmt：返回当前账号实盘配置。
// token 只回脱敏形态（§GAP2-W2 同口径），提交脱敏哨兵或空串时后端保持原值。
// English: GET /api/config/qmt returns the account's live-trading config with the token masked.
func (s *Server) handleGetQMTConfig(w http.ResponseWriter, r *http.Request) {
	t0 := time.Now()
	cfgVal := *s.cfg.GetQMTConfigFor(userIDFor(r))
	// §7.5.1 owner 2026-12-16：缺省/空白名单回显 admin 的有效量化白名单（不再显示空/旧硬编码全集）。
	if len(cfgVal.Strategies) == 0 {
		cfgVal.Strategies = s.effectiveQMTStrategies(userIDFor(r))
	}
	cfg := &cfgVal
	// 诊断日志：排查「开关刷新后变回关闭」——记录每次读取的真实账号与 enabled 值。
	log.Printf("[diag-qmt] GET /api/config/qmt user=%s operator=%s enabled=%v", userIDFor(r), s.operatorID(), cfg.Enabled)
	view := qmtConfigView(cfg, s.knownStrategyList())
	// §GOLD-ACCOUNT-SWITCH（2026-12-03）：黄金实盘是**两把锁的与**——本账号开关 +
	// 平台白名单。两枚都回显：只回显账号开关会让运营者开了开关却看到"没放行"，
	// 只回显白名单则前端无法知道账号自己有没有开。资产门由 tradableLiveFor 单点把守。
	// 白名单是平台级配置，前端只读展示，写面在 /api/config/runtime 且仅平台运营者可写。
	uid := userIDFor(r)
	view["gold_live_enabled"] = cfg.GoldLiveEnabled
	view["gold_live_approved"] = s.cfg != nil && s.cfg.GoldLiveApprovedFor(uid)
	// §FIX-20261028-F05（2026-10-29）：把**生效的**禁撤/禁挂窗口一并回显。
	// 此前视图里根本没有这两个键，界面也就无从提示——14:57 点撤单只能收到事后 409。
	// 取值真源是控制器里那份 SessionWindows（Describe 已把空串回落成出厂默认）；
	// 未接实盘的账号回落到出厂默认，保证"没有控制器"也能看到规则本身。
	if ctrl := s.qmtCtrlFor(userIDFor(r)); ctrl != nil {
		// §SIGNAL-GONE / §BUY-REPRICE（2026-11-05）：两枚钱路径旋钮与窗口同口径，必须回显
		// **生效值**——闸门实际读的是控制器里那份 cfg，不是配置文档里的愿望。这两条腿走
		// "保存即生效"白名单（见 applySetQMTConfig），若这里只回显落库值，则在"已落库、
		// 控制器尚未对齐"的窗口里，设置页会显示一个闸根本没读到的数。
		// 未接实盘的账号没有控制器，落库值就是唯一读数，保持不覆盖。
		applied := ctrl.Config()
		view["signal_gone_cancel_sec"] = applied.SignalGoneCancelSec
		view["sell_signal_gone_cancel_sec"] = applied.SellSignalGoneCancelSec
		view["vwap_reprice_pct"] = applied.VWAPRepricePct
		for k, v := range ctrl.SessionWindowsSnapshot() {
			view[k] = v
		}
	} else {
		for k, v := range trading.DefaultSessionWindows().Describe() {
			view[k] = v
		}
	}
	// 2026-11-10 Q10：服务端耗时读数（与前端 [q10-timing] 两侧对比定位「前端超时但服务端即时返回」）。
	log.Printf("[diag-qmt] GET /api/config/qmt user=%s 耗时=%dms（handler 内）", userIDFor(r), time.Since(t0).Milliseconds())
	writeJSON(w, 200, view)
}

// qmtConfigView 把 QMT 实盘配置渲染为对外响应形状（token 脱敏、附已知战法列表）。
// English: renders a QMT live-trading config as the API response shape (token masked).
func qmtConfigView(cfg *config.QMTConfig, known []knownStrategyInfo) map[string]interface{} {
	// 注：§FIX-20261028-F05 的两个窗口键默认值也在这里给出（handler 会用控制器的生效快照
	// 覆盖），这样"拿不到控制器"的装配与单测也能看到非空窗口，不会出现缺键。
	tokenMasked := ""
	if cfg.Token != "" {
		tokenMasked = maskSecret(cfg.Token)
	}
	return map[string]interface{}{
		"enabled":             cfg.Enabled,
		"mode":                cfg.Mode,
		"gateway_url":         cfg.GatewayURL,
		"token_masked":        tokenMasked,
		"price_type":          cfg.PriceType,
		"fixed_amount":        cfg.FixedAmount,
		"max_positions":       cfg.MaxPositions,
		"initial_capital":     cfg.InitialCapital,
		"strategies":          cfg.Strategies,
		"strategy_amounts":    cfg.StrategyAmounts,
		"strategy_allocs":     cfg.StrategyAllocs,
		"daily_max_buys":      cfg.DailyMaxBuys,
		"daily_budget_amount": cfg.DailyBudgetAmount,
		// owner 2026-10-12 裁决两闸（原值透出；0=出厂默认，负数=显式关闭，语义见 config.go）
		"min_buy_price":                  cfg.MinBuyPrice,
		"min_order_amount":               cfg.MinOrderAmount,
		"max_extends":                    cfg.Discipline.MaxExtends, // 延持次数上限（默认 2，负数=无上限）
		"auto_sell":                      cfg.AutoSell,
		"auto_sell_all_sources":          cfg.AutoSellAllSourcesOn(),
		"auto_risk_caution":              cfg.AutoCautionOn(),
		"sell_unified_mode":              cfg.SellUnifiedMode,
		"entry_pullback_pct":             cfg.EntryPullbackPct,
		"entry_pullback_max_gap_pct":     cfg.EntryPullbackMaxGapPct,
		"entry_timeout_sec":              cfg.EntryTimeoutSec,
		"max_signal_vwap_premium_pct":    cfg.MaxSignalVWAPPremiumPct,
		"max_signal_vwap_premium_shadow": cfg.VWAPPremiumShadowOn(),
		// §SUBSCRIPTION 两个开关必须回显**生效值**（F-05 的教训：只接受写入而不回显，
		// 前端就会显示一个没人验证过的默认态，用户以为开了其实没开）。
		"subscription_recognize":    cfg.SubscriptionRecognize,
		"subscription_cancel_guard": cfg.SubscriptionCancelGuard,
		"risk_gate": map[string]interface{}{
			"sector_value_pct":       cfg.RiskGate.SectorValuePct,
			"sector_value_shadow":    cfg.RiskGate.SectorValueShadowOn(),
			"concept_value_pct":      cfg.RiskGate.ConceptValuePct,
			"concept_value_shadow":   cfg.RiskGate.ConceptValueShadowOn(),
			"risk_per_trade_pct":     cfg.RiskGate.RiskPerTradePct,
			"risk_budget_shadow":     cfg.RiskGate.RiskBudgetShadowOn(),
			"limit_up_block_buy":     cfg.RiskGate.LimitUpBlockBuy,
			"limit_down_block_sell":  cfg.RiskGate.LimitDownBlockSellEnabled(),
			"day_loss_limit_pct":     cfg.RiskGate.DayLossLimitPct,
			"single_stock_value_pct": cfg.RiskGate.SingleStockValuePct,
			"stale_quote_ms":         cfg.RiskGate.StaleQuoteMs,
			"cross_check_pct":        cfg.RiskGate.CrossCheckPct,
		},
		"miss_heartbeat_sec": cfg.MissHeartbeatSec,
		// §R4-1 kill-switch 与撤单闭环参数
		"halted":           cfg.Halted,
		"cancel_stale_sec": cfg.CancelStaleSec,
		// §SIGNAL-GONE（2026-11-05）买入挂单"信号消失即撤"的宽限秒数（0=关，缺省关）。
		// 读面必须点名生效值：这条腿关掉与"今天没有任何信号消失"在屏上是同一种安静，
		// 没有这个键就分不清是没开还是没发生。
		"signal_gone_cancel_sec": cfg.SignalGoneCancelSec,
		// §SIGNAL-WATCH（2026-12-16）卖出挂单"信号消失即撤"的宽限秒数（0=关，缺省关）。
		// 读面必须点名生效值：卖侧关着与"今天没有卖单信号消失"在屏上是同一种安静。
		"sell_signal_gone_cancel_sec": cfg.SellSignalGoneCancelSec,
		// §BUY-REPRICE（2026-11-05）买入挂单跟 VWAP 改价的偏离阈值（%，0＝关）。
		// 读面必须点名生效值：这条腿关着与"今天所有挂单都贴得住参考价"在屏上是同一种安静。
		"vwap_reprice_pct": cfg.VWAPRepricePct,
		// §FIX-20261028-F05：生效窗口的默认值（handler 会用控制器快照覆盖为真实生效值）
		"no_cancel_windows":    trading.DefaultNoCancelWindows,
		"no_new_order_windows": trading.DefaultNoNewOrderWindows,
		"close_sweep_at":       cfg.CloseSweepAt,
		// §AUDIT-PM 2026-09-15 单笔金额绝对帽（风控闸 risk_gate.max_order_amount，0=关）
		"max_order_amount": cfg.RiskGate.MaxOrderAmount,
		"known_strategies": known,
	}
}

// setQMTConfigReq 局部更新请求：指针字段=「本次要改的」，nil=保持不变。
type setQMTConfigReq struct {
	Enabled *bool `json:"enabled"` // 是否启用量化实盘
	// §POSITION-LAYER A6-2（2026-12-02 owner D3）：账号级黄金实盘开关。
	// **必须是指针**：nil＝本次不改；非指针会让一次无关保存把用户打开的开关悄悄关掉。
	GoldLiveEnabled   *bool               `json:"gold_live_enabled"`
	Mode              *string             `json:"mode"`                // 运行模式（实盘/模拟等）
	GatewayURL        *string             `json:"gateway_url"`         // 券商网关地址
	Token             *string             `json:"token"`               // 网关鉴权令牌
	PriceType         *string             `json:"price_type"`          // 委托价格类型（市价/限价）
	FixedAmount       *float64            `json:"fixed_amount"`        // 单笔固定买入金额
	MaxPositions      *int                `json:"max_positions"`       // 最大持仓数（0=不限）
	InitialCapital    *float64            `json:"initial_capital"`     // 初始资金
	Strategies        *[]string           `json:"strategies"`          // 启用战法列表
	StrategyAmounts   *map[string]float64 `json:"strategy_amounts"`    // 各战法分配资金
	StrategyAllocs    *map[string]float64 `json:"strategy_allocs"`     // 各战法日预算
	DailyMaxBuys      *int                `json:"daily_max_buys"`      // 每日最大买入笔数（按当日已成交计，2026-09-18 口径修正）
	DailyBudgetAmount *float64            `json:"daily_budget_amount"` // 每日买入预算
	AutoSell          *bool               `json:"auto_sell"`           // 是否自动卖出
	MissHeartbeatSec  *int                `json:"miss_heartbeat_sec"`  // 心跳超时秒数
	// §R4-1 kill-switch 与撤单闭环参数
	Halted         *bool `json:"halted"`           // 全局熔断暂停
	CancelStaleSec *int  `json:"cancel_stale_sec"` // 未成交撤单超时秒数
	// §SIGNAL-GONE：买入挂单"信号消失即撤"宽限秒数（nil=本次不改；0=关；30-3600=开）。
	// 指针语义在这条键上格外要紧：非指针的 0 会让"没带这个字段"被读成"显式关掉"，
	// 一次无关的保存就把 owner 按下过的开关悄悄摘掉。
	SignalGoneCancelSec *int `json:"signal_gone_cancel_sec"`
	// §SIGNAL-WATCH（2026-12-16）：卖出挂单"信号消失即撤"宽限秒数（nil=本次不改；0=关；30-3600=开）。
	// 指针语义同 SignalGoneCancelSec：非指针 0 会让无关保存把卖侧开关悄悄关掉。
	SellSignalGoneCancelSec *int `json:"sell_signal_gone_cancel_sec"`
	// §BUY-REPRICE：买入挂单跟 VWAP 改价的偏离阈值（百分比）。同样必须是指针——
	// 非指针的 0 会让"这次没带这个字段"被读成"显式关掉"，一次无关保存就把 owner 按下的阈值摘成 0。
	VWAPRepricePct *float64 `json:"vwap_reprice_pct"`
	CloseSweepAt   *int     `json:"close_sweep_at"` // 尾盘清仓时间（分钟）
	// §AUDIT-PM 2026-09-15 单笔委托金额绝对帽（元；0=关）——安全封顶闸，保存即生效，
	// 不随开关队列滞留到次日（与 §U-3 halted 即时语义同口径）。
	MaxOrderAmount *float64 `json:"max_order_amount"`
	// owner 2026-10-12 裁决两闸 + 延持上限（指针=nil 本次不改；0=出厂默认，负数=显式关闭）。
	MinBuyPrice    *float64 `json:"min_buy_price"`    // 最低买入价（元，默认 5）
	MinOrderAmount *float64 `json:"min_order_amount"` // 单笔最低成交额（元，默认 10000，§B0 起）
	MaxExtends     *int     `json:"max_extends"`      // 卖出延持次数上限（默认 2，负数=无上限）
	// §B7 全卖出自动化：true=战法自带止盈/减仓也自动执行（默认 false）。
	AutoSellAllSources *bool `json:"auto_sell_all_sources"`
	// §C6 自动买谨慎层（nil=不改；显式 true/false 落库）。
	AutoRiskCaution *bool `json:"auto_risk_caution"`
	// §SELLPOINT-UNIFY 卖出统一裁决模式（shadow/on/off；空=shadow 缺省语义）。
	SellUnifiedMode *string `json:"sell_unified_mode"`
	// §C2 VWAP 执行质量（0=关）。
	EntryPullbackPct *float64 `json:"entry_pullback_pct"`
	// §B6 让价上限（%）：回踩委托价最多比现价低这么多；0=出厂默认 1.0；负数=显式取消上限。
	EntryPullbackMaxGapPct  *float64 `json:"entry_pullback_max_gap_pct"`
	EntryTimeoutSec         *int     `json:"entry_timeout_sec"`
	MaxSignalVWAPPremiumPct *float64 `json:"max_signal_vwap_premium_pct"`
	// §C2 VWAP 硬过滤影子模式（nil=不改）。
	MaxSignalVWAPPremiumShadow *bool `json:"max_signal_vwap_premium_shadow"`
	// §SUBSCRIPTION（2026-11-01）申购识别与撤单护栏两个开关（nil=本次不改，显式 true/false 落库）。
	// 两个键分开而不是一把总闸：标注是无损的，护栏碰撤单路径（紧急停止），回滚半径不同。
	// 缺省都是 false＝今天的字节行为，所以"没点开的账号"不会因本批改变任何行为。
	SubscriptionRecognize   *bool `json:"subscription_recognize"`
	SubscriptionCancelGuard *bool `json:"subscription_cancel_guard"`
	// §C1/C3 风控闸参数（嵌套对象，指针=nil 本次不改）。
	RiskGate *riskGatePatch `json:"risk_gate"`
}

// riskGatePatch §C1/C3 风控闸局部更新（仅显式出现的键生效）。
// English: §C1/C3 partial risk-gate patch — only present keys are applied.
type riskGatePatch struct {
	SectorValuePct      *float64 `json:"sector_value_pct"`
	SectorValueShadow   *bool    `json:"sector_value_shadow"`
	ConceptValuePct     *float64 `json:"concept_value_pct"`
	ConceptValueShadow  *bool    `json:"concept_value_shadow"`
	RiskPerTradePct     *float64 `json:"risk_per_trade_pct"`
	RiskBudgetShadow    *bool    `json:"risk_budget_shadow"`
	LimitUpBlockBuy     *bool    `json:"limit_up_block_buy"`
	LimitDownBlockSell  *bool    `json:"limit_down_block_sell"`
	DayLossLimitPct     *float64 `json:"day_loss_limit_pct"`
	SingleStockValuePct *float64 `json:"single_stock_value_pct"`
	StaleQuoteMs        *int64   `json:"stale_quote_ms"`
	CrossCheckPct       *float64 `json:"cross_check_pct"`
}

// handleSetQMTConfig 处理 POST /api/config/qmt：局部合并保存当前账号实盘配置并热加载生效。
// 校验：mode/price_type 枚举；gateway_url 走 §GAP2-W2 外呼校验；白名单过滤到已知战法
// （空数组=全部允许，与引擎语义一致）；数值参数做范围钳制。token 提交脱敏哨兵/空串则不变。
func (s *Server) handleSetQMTConfig(w http.ResponseWriter, r *http.Request) {
	var req setQMTConfigReq
	if _, ok := decodeStrictB(w, r, &req); !ok {
		return
	}
	s.applySetQMTConfig(w, userIDFor(r), userIDFor(r), req)
}

// applySetQMTConfig 局部合并 QMT 实盘配置并保存到目标账号（§2026-09-07 多账号实盘）：
// 运营账号经 /api/config/qmt、管理员代配经 /api/admin/users/{id}/config/qmt 都走这里，
// 校验与落库语义一致（指针字段=本次要改的，nil=保持原值）。
// English: merges and persists a QMT config patch for the target account — shared by the operator
// endpoint and the admin per-account endpoint so validation/save semantics stay identical.
func (s *Server) applySetQMTConfig(w http.ResponseWriter, actor, target string, req setQMTConfigReq) {
	// §0929CFG-HIST（2026-09-29 全量审计批，owner 令按推荐执行）：写前快照改走
	// config.SnapshotBeforeWrite 单入口。本通道的落库函数 SetQMTConfigFor 在 store 在场时写的是
	// **账号级主配置文档**，旧实现却固定快照全局 config.json、写后 diff 也比的是全局文档，
	// 于是账号文档里的 enabled/熔断/预算等安全参数既没被快照（回滚回不到这次变更），
	// DiffRules 又恒等于"(无变更)"把审计行整条压掉——留下的是一条**假记录**。
	// 快照失败不阻断保存（磁盘抖动时运维必须还能改配置），但必须把"本次无快照"如实记成告警。
	// English: snapshot the document this channel actually writes (the per-account rules document when
	// a store exists) via the single pre-write entry point; failures are logged and never block the save.
	trace := s.snapshotConfigWrite(actor, target, "qmt")
	// 以目标账号当前配置为基线做局部合并（值拷贝，改完一次性写回）。
	cfg := *(s.cfg.GetQMTConfigFor(target))
	// §TOKEN-PERAACCT N4（2026-10-30）：先判定这份 token 是不是该账号**自己落过盘**的钥匙。
	// 判定必须发生在合并之前——合并会把继承来的值写进 cfg，之后就再也问不出"原本有没有"。
	// 继承而来的实盘钥匙随后会被擦掉（见落库前那段）：一个账号点一次「保存」就把生产凭证
	// 抄进自己的快照，正是现网七个账号共用同一把、回报只能靠 users 顺序猜归属的成因。
	ownQMT, ownQMTStored := s.cfg.StoredQMTConfigFor(target)
	tokenInherited := !ownQMTStored || strings.TrimSpace(ownQMT.Token) == ""

	// ---- 以下逐字段按「指针非 nil 才生效」合并，枚举/范围非法直接 400 拒绝 ----
	if req.Mode != nil {
		m := strings.TrimSpace(*req.Mode)
		if m != "manual" && m != "auto" { // 枚举校验：只允许手动/自动两种执行模式
			writeError(w, 400, "mode 仅允许 manual/auto")
			return
		}
		cfg.Mode = m
	}
	if req.PriceType != nil {
		p := strings.TrimSpace(*req.PriceType)
		if p != "market" && p != "limit" { // 枚举校验：市价/限价
			writeError(w, 400, "price_type 仅允许 market/limit")
			return
		}
		cfg.PriceType = p
	}
	if req.GatewayURL != nil {
		u := strings.TrimSpace(*req.GatewayURL)
		// 仅对"非空且发生变更"的新地址做校验，避免每次保存都外呼。
		if u != "" && u != cfg.GatewayURL {
			// 网关为内部可信端点（本机/局域网），用宽松校验（允许环回/私网），
			// 不能用公网外呼的 validatePublicURL（会拒绝 127.0.0.1/内网地址）。
			if err := validateGatewayURL(u); err != nil {
				writeError(w, 400, "gateway_url "+err.Error())
				return
			}
		}
		cfg.GatewayURL = u
	}
	if req.Token != nil && *req.Token != "" && !isMaskedSecret(*req.Token) {
		// token 三重条件：显式携带、非空、非脱敏哨兵（前端回显的掩码串不回写覆盖真值）。
		cfg.Token = strings.TrimSpace(*req.Token)
	} else if req.Token != nil && strings.TrimSpace(*req.Token) == "" {
		// §TOKEN-PERAACCT 撤销通道：`"token":""` 是**显式**清空（不是"没带"）。
		// 旧语义把空串和缺键混为一谈（都当作"保持原值"），于是没有任何通道能把一把已经
		// 扩散出去的实盘钥匙从某个账号快照里摘掉——而摘掉它才是今天要做的事。
		// 明文绝不落日志：审计行只记"谁撤了谁的凭证"。
		cfg.Token = ""
		opslog.Audit("qmt_token_revoke", actor, target, "explicit empty token ⇒ 该账号实盘凭证已清空")
		log.Printf("[qmt] §TOKEN-PERAACCT 撤销实盘凭证 target=%s actor=%s", target, actor)
	}
	if req.Enabled != nil {
		cfg.Enabled = *req.Enabled // 实盘总开关（热同步走 §QMT-PENDING 队列，halted 例外见后）
	}
	// §POSITION-LAYER A6-2：账号级黄金实盘开关（指针＝nil 不改，稀疏 merge 同规）。
	// 它只表达"这个账号想开"；是否真的放行还要过平台白名单（见 tradableLiveFor）。
	if req.GoldLiveEnabled != nil {
		cfg.GoldLiveEnabled = *req.GoldLiveEnabled
	}
	if req.AutoSell != nil {
		cfg.AutoSell = *req.AutoSell // 自动卖出开关（尾盘清仓等）
	}
	if req.AutoSellAllSources != nil {
		cfg.AutoSellAllSources = req.AutoSellAllSources
	}
	if req.AutoRiskCaution != nil {
		cfg.AutoRiskCaution = req.AutoRiskCaution
	}
	if req.SellUnifiedMode != nil {
		m := strings.ToLower(strings.TrimSpace(*req.SellUnifiedMode))
		if m != "" && m != "shadow" && m != "on" && m != "off" {
			writeError(w, 400, "sell_unified_mode 仅允许 shadow/on/off/空")
			return
		}
		cfg.SellUnifiedMode = m
	}
	if req.EntryPullbackPct != nil {
		if *req.EntryPullbackPct < 0 || *req.EntryPullbackPct > 100 {
			writeError(w, 400, "entry_pullback_pct 超出范围 0-100")
			return
		}
		cfg.EntryPullbackPct = *req.EntryPullbackPct
	}
	if req.EntryPullbackMaxGapPct != nil {
		// 上限只允许 -1（显式取消）或 0~100：0=出厂默认 1%。>100 没有意义（等于不限）。
		if *req.EntryPullbackMaxGapPct < -1 || *req.EntryPullbackMaxGapPct > 100 {
			writeError(w, 400, "entry_pullback_max_gap_pct 超出范围（-1 或 0-100）")
			return
		}
		cfg.EntryPullbackMaxGapPct = *req.EntryPullbackMaxGapPct
	}
	if req.EntryTimeoutSec != nil {
		if *req.EntryTimeoutSec < 0 {
			writeError(w, 400, "entry_timeout_sec 不能为负")
			return
		}
		cfg.EntryTimeoutSec = *req.EntryTimeoutSec
	}
	if req.MaxSignalVWAPPremiumPct != nil {
		if *req.MaxSignalVWAPPremiumPct < 0 || *req.MaxSignalVWAPPremiumPct > 100 {
			writeError(w, 400, "max_signal_vwap_premium_pct 超出范围 0-100")
			return
		}
		cfg.MaxSignalVWAPPremiumPct = *req.MaxSignalVWAPPremiumPct
	}
	if req.MaxSignalVWAPPremiumShadow != nil {
		cfg.MaxSignalVWAPPremiumShadow = req.MaxSignalVWAPPremiumShadow
	}
	// §SUBSCRIPTION（2026-11-01）两个开关按"指针非 nil 才生效"合并，与其它键同一姿势。
	// 这里不做任何"顺手默认打开"的处理：缺省 false 是 owner「这批要做开关、不能直接上」的兑现点，
	// 也是每条 EqualsLegacyWhenOff 用例的前提。
	if req.SubscriptionRecognize != nil {
		cfg.SubscriptionRecognize = *req.SubscriptionRecognize
	}
	if req.SubscriptionCancelGuard != nil {
		cfg.SubscriptionCancelGuard = *req.SubscriptionCancelGuard
	}
	if p := req.RiskGate; p != nil {
		// pct 百分比字段的统一校验闭包：nil＝本次不改（返回 true 继续），越界＝回 400 并返回 false，
		// 合法才写进目标字段。抽成闭包是因为下面六七个字段的规则完全相同，逐个手写必漏一处校验。
		// English: shared validator for the percentage fields — nil means "not patched", out-of-range
		// answers 400, and only valid values are written.
		pct := func(name string, v *float64, dst *float64) bool {
			// nil＝本次补丁没带这个键 ⇒ 原样保留（返回 true 让调用方继续处理后面的键）。
			if v == nil {
				return true
			}
			if *v < 0 || *v > 100 {
				writeError(w, 400, name+" 超出范围 0-100")
				return false
			}
			*dst = *v
			return true
		}
		// 六个百分比字段逐个校验：任一个越界就回 400 并停止（不要"改了一半"——半套配置比不改更难排查）。
		// English: validate every percentage field first; a single out-of-range value aborts the whole patch.
		if !pct("risk_gate.sector_value_pct", p.SectorValuePct, &cfg.RiskGate.SectorValuePct) ||
			!pct("risk_gate.concept_value_pct", p.ConceptValuePct, &cfg.RiskGate.ConceptValuePct) ||
			!pct("risk_gate.risk_per_trade_pct", p.RiskPerTradePct, &cfg.RiskGate.RiskPerTradePct) ||
			!pct("risk_gate.day_loss_limit_pct", p.DayLossLimitPct, &cfg.RiskGate.DayLossLimitPct) ||
			!pct("risk_gate.single_stock_value_pct", p.SingleStockValuePct, &cfg.RiskGate.SingleStockValuePct) ||
			!pct("risk_gate.cross_check_pct", p.CrossCheckPct, &cfg.RiskGate.CrossCheckPct) {
			return
		}
		if p.SectorValueShadow != nil {
			cfg.RiskGate.SectorValueShadow = p.SectorValueShadow
		}
		if p.ConceptValueShadow != nil {
			cfg.RiskGate.ConceptValueShadow = p.ConceptValueShadow
		}
		if p.RiskBudgetShadow != nil {
			cfg.RiskGate.RiskBudgetShadow = p.RiskBudgetShadow
		}
		if p.LimitUpBlockBuy != nil {
			cfg.RiskGate.LimitUpBlockBuy = *p.LimitUpBlockBuy
		}
		if p.LimitDownBlockSell != nil {
			cfg.RiskGate.LimitDownBlockSell = p.LimitDownBlockSell
		}
		if p.StaleQuoteMs != nil {
			if *p.StaleQuoteMs < 0 {
				writeError(w, 400, "risk_gate.stale_quote_ms 不能为负")
				return
			}
			cfg.RiskGate.StaleQuoteMs = *p.StaleQuoteMs
		}
	}
	if req.FixedAmount != nil {
		if *req.FixedAmount < 0 {
			writeError(w, 400, "fixed_amount 不能为负")
			return
		}
		cfg.FixedAmount = *req.FixedAmount
	}
	if req.InitialCapital != nil {
		if *req.InitialCapital < 0 {
			writeError(w, 400, "initial_capital 不能为负")
			return
		}
		cfg.InitialCapital = *req.InitialCapital
	}
	if req.MaxPositions != nil {
		// 0 = 不限（2026-12-10 §CLOUD-BOX-UNIFY ITEM-3：云端与盒子同时取消最大持仓只数）。
		// 下界必须是 0 而不是 1：出厂默认已改 0，但老账号文档里残留显式 6，只能靠本通道写 0
		// 覆盖——写不进去这个账号就永远被 6 只卡住，读面还会显示"已取消"。前端上限输入框
		// 早就允许 0（ExecutionRiskPanel.jsx 判 `< 0`），此处收窄纯属后端与前端口径不一致。
		// English: 0 means unlimited; the lower bound must be 0 or legacy accounts stuck at
		// an explicit 6 can never be released through this channel.
		if *req.MaxPositions < 0 || *req.MaxPositions > 50 {
			writeError(w, 400, "max_positions 超出范围（0-50，0=不限）")
			return
		}
		cfg.MaxPositions = *req.MaxPositions
	}
	if req.DailyMaxBuys != nil {
		if *req.DailyMaxBuys < 0 {
			writeError(w, 400, "daily_max_buys 不能为负")
			return
		}
		cfg.DailyMaxBuys = *req.DailyMaxBuys
	}
	if req.DailyBudgetAmount != nil {
		if *req.DailyBudgetAmount < 0 {
			writeError(w, 400, "daily_budget_amount 不能为负")
			return
		}
		cfg.DailyBudgetAmount = *req.DailyBudgetAmount
	}
	// owner 2026-10-12 裁决两闸 + 延持上限（nil=本次不改）。取值语义与引擎一致：
	// 0=出厂默认（min_buy_price 5 元 / min_order_amount 5000 元 / max_extends 2 次）、
	// 负数=显式关闭该闸（max_extends 负数=恢复无上限旧行为）；上限钳到 1e6 防误输天文数字。
	if req.MinBuyPrice != nil {
		v := *req.MinBuyPrice
		if v > 1e6 {
			writeError(w, 400, "min_buy_price 超出范围（≤1000000）")
			return
		}
		cfg.MinBuyPrice = v
	}
	if req.MinOrderAmount != nil {
		v := *req.MinOrderAmount
		if v > 1e6 {
			writeError(w, 400, "min_order_amount 超出范围（≤1000000）")
			return
		}
		cfg.MinOrderAmount = v
	}
	if req.MaxExtends != nil {
		v := *req.MaxExtends
		if v > 1e6 {
			writeError(w, 400, "max_extends 超出范围（≤1000000）")
			return
		}
		cfg.Discipline.MaxExtends = v
	}
	// §AUDIT-PM 2026-09-15 单笔金额绝对帽（0=关；上限 1e9 防误输成"天文数字"失去封顶意义）
	if req.MaxOrderAmount != nil {
		v := *req.MaxOrderAmount
		if v < 0 {
			writeError(w, 400, "max_order_amount 不能为负")
			return
		}
		if v > 1000000000 {
			writeError(w, 400, "max_order_amount 超出范围（0-1000000000）")
			return
		}
		cfg.RiskGate.MaxOrderAmount = v
	}
	if req.MissHeartbeatSec != nil {
		if *req.MissHeartbeatSec < 30 || *req.MissHeartbeatSec > 3600 {
			writeError(w, 400, "miss_heartbeat_sec 超出范围（30-3600 秒）")
			return
		}
		cfg.MissHeartbeatSec = *req.MissHeartbeatSec
	}
	// §R4-1 kill-switch 与撤单闭环参数（范围校验：cancel_stale_sec -1/0/30-3600；close_sweep_at -1/0/1300-1500）
	if req.Halted != nil {
		cfg.Halted = *req.Halted
	}
	if req.CancelStaleSec != nil {
		v := *req.CancelStaleSec
		if v != -1 && v != 0 && (v < 30 || v > 3600) {
			writeError(w, 400, "cancel_stale_sec 仅允许 -1(关闭)/0(默认120)/30-3600")
			return
		}
		cfg.CancelStaleSec = v
	}
	if req.SignalGoneCancelSec != nil {
		v := *req.SignalGoneCancelSec
		// 范围与 cancel_stale_sec 同档：下限 30s 是"一轮打分 + 一次回报"的量级，
		// 再短就是把打分抖动当信号消失；上限 3600s 之外这条腿已经不如超时撤单那条有用。
		if v != 0 && (v < 30 || v > 3600) {
			writeError(w, 400, "signal_gone_cancel_sec 仅允许 0(关闭)/30-3600")
			return
		}
		cfg.SignalGoneCancelSec = v
	}
	if req.SellSignalGoneCancelSec != nil {
		v := *req.SellSignalGoneCancelSec
		// 范围与 signal_gone_cancel_sec 同档：0=关，30-3600 秒；短线口径之外一律 400 不落盘。
		if v != 0 && (v < 30 || v > 3600) {
			writeError(w, 400, "sell_signal_gone_cancel_sec 仅允许 0(关闭)/30-3600")
			return
		}
		cfg.SellSignalGoneCancelSec = v
	}
	if req.VWAPRepricePct != nil {
		v := *req.VWAPRepricePct
		// 下限 0.2%：比这更小的偏离天天都会发生，撤单次数会被行情噪声吃光；
		// 上限 10%：超过这个量级这张单本来就该由超时撤单那条腿收掉，而不是靠改价。
		if v != 0 && (v < 0.2 || v > 10) {
			writeError(w, 400, "vwap_reprice_pct 仅允许 0(关闭)/0.2-10（百分比）")
			return
		}
		cfg.VWAPRepricePct = v
	}
	if req.CloseSweepAt != nil {
		v := *req.CloseSweepAt
		if v != -1 && v != 0 && (v < 1300 || v > 1500) {
			writeError(w, 400, "close_sweep_at 仅允许 -1(关闭)/0(默认1452)/1300-1500（北京时 HHMM）")
			return
		}
		cfg.CloseSweepAt = v
	}
	if req.Strategies != nil {
		// 战法白名单：逐项去空格、去重、校验必须在已知战法集合内（未知战法 400 拒绝）。
		// §7.5.1/§7.5.2（2026-12-16）：空数组缺省按"账号级默认对齐 admin"取 admin 的有效
		// 量化白名单（前端全选发显式全集、至少保留一项）；admin 默认也为空时拒绝，不再落
		// 空数组让载体 derive 撞 snapshot_strategies_empty_or_broken。
		seen := map[string]bool{}
		out := make([]string, 0, len(*req.Strategies))
		knownSet := s.knownStrategyIDSet()
		for _, v := range *req.Strategies {
			v = strings.TrimSpace(v)
			if v == "" || seen[v] {
				continue // 空串/重复项跳过
			}
			if !knownSet[v] {
				writeError(w, 400, "未知战法: "+v)
				return
			}
			seen[v] = true
			out = append(out, v)
		}
		if len(out) == 0 {
			out = s.defaultQMTStrategiesFor(target, cfg.Strategies)
			if len(out) == 0 {
				writeError(w, 400, "策略白名单至少保留一项")
				return
			}
		}
		cfg.Strategies = out
	}
	if req.StrategyAmounts != nil {
		// 各战法资金覆盖：key 同样必须在白名单集合内；金额范围 0-1000000。
		out := map[string]float64{}
		knownSet := s.knownStrategyIDSet()
		for k, v := range *req.StrategyAmounts {
			k = strings.TrimSpace(k)
			if k == "" {
				continue // 空 key 忽略
			}
			if !knownSet[k] {
				writeError(w, 400, "未知战法: "+k)
				return
			}
			if v < 0 || v > 1000000 {
				writeError(w, 400, "战法仓位大小超出范围（0-1000000）: "+k)
				return
			}
			if v > 0 { // 0/负数=清除该战法覆盖，回落全局 fixed_amount
				out[k] = v
			}
		}
		cfg.StrategyAmounts = out
	}
	if req.StrategyAllocs != nil {
		// 各战法日预算覆盖：key 同样必须在白名单集合内；金额范围 0-10,000,000。
		out := map[string]float64{}
		knownSet := s.knownStrategyIDSet()
		for k, v := range *req.StrategyAllocs {
			k = strings.TrimSpace(k)
			if k == "" {
				continue // 空 key 忽略
			}
			if !knownSet[k] {
				writeError(w, 400, "未知战法: "+k)
				return
			}
			if v < 0 || v > 10000000 {
				writeError(w, 400, "战法日预算超出范围（0-10000000）: "+k)
				return
			}
			if v > 0 { // 0/负数=清除该战法覆盖，回落全局预算
				out[k] = v
			}
		}
		cfg.StrategyAllocs = out
	}

	// §TOKEN-PERAACCT N4：本次没有显式换发钥匙（未带 token / 带空 / 带前端回显的掩码串），
	// 而 cfg 里这把又是从运营账号或全局继承来的 ⇒ 擦掉它再落盘。
	// 效果：成员账号保存任何其它字段（战法/预算/开关）都不会再带走实盘凭证，它的有效 token
	// 为空 ⇒ 即使误开实盘开关，敲到网关也只是 401，下不出真单。
	// 显式携带真 token 的保存不受影响——那是 owner 在给这个账号签发钥匙。
	explicitToken := req.Token != nil && *req.Token != "" && !isMaskedSecret(*req.Token)
	if tokenInherited && !explicitToken && strings.TrimSpace(cfg.Token) != "" {
		cfg.Token = ""
		opslog.Logf("quant", "§TOKEN-PERAACCT 账号 %s 保存配置未带走继承来的实盘凭证（本次只清 token，其余字段照常保存）", target)
		log.Printf("[qmt] §TOKEN-PERAACCT target=%s actor=%s：继承凭证不落盘（token 置空）", target, actor)
	}

	// §MULTI-ADMIN：非运营账号启用实盘必须持有**自己的**网关 token；空凭证/继承凭证一律拒绝。
	// 运营账号（owner admin）保留 legacy 全局兜底，兼容单账号旧部署。
	if req.Enabled != nil && *req.Enabled && target != s.operatorID() {
		own, stored := s.cfg.StoredQMTConfigFor(target)
		hasOwn := stored && strings.TrimSpace(own.Token) != ""
		if !hasOwn && !explicitToken {
			writeError(w, http.StatusBadRequest,
				"启用实盘前必须先为该账号配置自己的网关 token（不接受继承/空凭证）")
			return
		}
	}

	// §WS-K 维4 保存前 schema 校验：非法配置返回 400，不再静默排队/落库。
	// English: WS-K 维4 — schema-validate before persisting; invalid configs get an explicit 400.
	if verr := config.Validate(&config.Rules{QMT: cfg}); verr != nil {
		writeError(w, 400, "非法配置: "+verr.Error())
		return
	}
	// §0926E2E-W1B（2026-09-26 全量审计批，owner 令按推荐执行）：持久化失败（含写后复读不匹配）
	// 即中止回 500——旧行为是 SetQMTConfigFor 吞错后本端点无条件 200"已保存"，磁盘没落、
	// 重启后 enabled/熔断/预算等安全参数回退旧值，正是 §ROBUST 要消灭的"降级报成功"。
	// 中止放在落库当步：kill-switch/金额帽等"保存即生效"副作用只在确认落盘后执行，
	// 避免"运行时已翻转、磁盘回退旧值"的半态。
	if err := s.cfg.SetQMTConfigFor(target, &cfg); err != nil {
		log.Printf("[qmt] 配置持久化失败 target=%s operator=%s: %v", target, s.operatorID(), err)
		opslog.Audit("qmt_config_save_failed", actor, target, err.Error())
		writeError(w, 500, "配置保存失败（未落盘，本次修改不会在重启后保留）: "+err.Error())
		return
	}
	// §U-3（2026-09-14 像素级 UAT）：本端点其余字段走开关队列（休市不翻转实盘行为，§QMT-PENDING），
	// 但请求显式携带 halted 属 kill-switch 语义——必须与 /api/qmt/halt 同口径立即生效，
	// 否则"保存即熔断"会静默滞留到次日开盘（fail-stop 漏洞）。
	if req.Halted != nil {
		s.applyKillSwitchNow(target, &cfg, "config_save")
	}
	// §AUDIT-PM 2026-09-15：单笔金额绝对帽同样"保存即生效"——安全封顶闸若滞留开关队列到
	// 次日，等于收盘设置的上限在次日开盘前形同虚设。UpdateConfig 只换 c.cfg 不动 executor，
	// 引擎热同步下一轮仍会以 QueueConfigUpdate 对齐（同值幂等，无竞争）。
	// §SIGNAL-GONE / §BUY-REPRICE（2026-11-05）：信号消失撤单与 VWAP 改价都是**在途买单的
	// 钱路径闸门**，不是翻模式。滞留开关队列到次日＝owner 盘后按下的宽限/阈值当天不动，
	// 而设置页还会显示"已按下"（GET 回显落库值）——那是"设置页自己会骗人"的形状。
	// 因此与 halted / 金额帽同列即时生效；判据只看本次是否显式携带这两枚键，其余字段
	// 照旧走 §QMT-PENDING 开关队列，不扩大即时生效面。UpdateConfig 只换 c.cfg 不动
	// executor，引擎热同步下一轮仍会以 QueueConfigUpdate 对齐（同值幂等，无竞争）。
	if req.MaxOrderAmount != nil || req.SignalGoneCancelSec != nil || req.SellSignalGoneCancelSec != nil || req.VWAPRepricePct != nil {
		if ctrl := s.qmtCtrlFor(target); ctrl != nil {
			ctrl.UpdateConfig(cfg)
		}
	}
	// §WS-K 维4 变更 diff → opslog 审计（可下载/前端历史可见）。
	// §AUDIT-UNIFY（owner 裁决 2026-09-26）+ §0929CFG-HIST：一律经 config.AuditConfigWrite
	// 单入口落账——真实操作者进参、变更面点名（落账后形如 "qmt(account:rules)"）、diff 两侧
	// 同账同构。旧形态在这里用 RestoreRulesContentCurrent 自取"写后内容"再手工 diff，并带一条
	// `d != "(无变更)"` 判据：由于比的是全局账而写的是账号账，diff 永远是"(无变更)"，
	// 审计行被那条判据永久吞掉（静默改配置不留痕）。现在无变更也照样留一行，
	// 因为"这条通道有真在跑"本身就是需要证据的验收项。
	trace.audit(s)
	// §WS-F C1 审计：QMT 配置变更留痕（enabled 翻转为"上线/下线"，其余为"hot_reload"）。
	// 事件名映射：本次携带 enabled 字段时按落库后的 cfg.Enabled 定为上线(qmt_go_live)/
	// 下线(qmt_shutdown)；未携带则统一记热更新。
	// §0929CFG-HIST：details 带上本笔落的是哪本账与写前快照名，出问题时可直接按 ts 回滚。
	event := "qmt_config_hot_reload"
	if req.Enabled != nil {
		event = map[bool]string{true: "qmt_go_live", false: "qmt_shutdown"}[cfg.Enabled]
	}
	opslog.Audit(event, actor, target, trace.detail())
	// 诊断日志：记录每次保存的真实账号、目标 enabled 与落盘后回读值，确认是否真正写盘。
	// saved 是落库后回读值（持久化配置，立即生效口径）；ctrlEnabled 是控制器当前 applied 值
	// （§QMT-PENDING 延迟到下一交易时段才翻转）。两者在休市期间本就不同——区分它俩可避免把
	// "延迟生效" 误判为 "开关变回关闭 / 写盘失败"（§FIX-2）。
	saved := s.cfg.GetQMTConfigFor(target)
	ctrlEnabled := false
	if ctrl := s.qmtCtrlFor(target); ctrl != nil {
		ctrlEnabled = ctrl.Enabled()
	}
	log.Printf("[diag-qmt] POST qmt config target=%s operator=%s reqEnabled=%v savedEnabled=%v ctrlEnabled=%v", target, s.operatorID(), cfg.Enabled, saved.Enabled, ctrlEnabled)
	log.Printf("[trading] qmt 配置已更新: enabled=%v mode=%s price=%s max_pos=%d fixed=%.0f strategies=%v",
		cfg.Enabled, cfg.Mode, cfg.PriceType, cfg.MaxPositions, cfg.FixedAmount, cfg.Strategies)
	// 2026-12-16 §7.5.2：落库/审计成功后给目标账号排一次用户级重烘（只影响本账号）。
	delivery := s.carrierDirtyForAccount(target, "qmt_config_saved")
	if queued, _ := delivery["queued"].(bool); queued {
		opslog.Audit("carrier_dirty_enqueued", actor, target, "kind=strategy_switch")
	} else if why, _ := delivery["reason"].(string); why != "" {
		opslog.Audit("carrier_dirty_skipped", actor, target, why)
	}
	writeJSON(w, 200, map[string]interface{}{"ok": "1", "carrier_delivery": delivery})
}
