// qmt.go — 实盘交易（AUTO_TRADING_PLAN M1）HTTP 端点。
// 持仓页实盘 tab：拉取真实持仓（real_positions）、持仓建议（advice）、执行 manual 下单；
// 网关回报接收（POST /api/qmt/report，token 鉴权）：成交/委托/持仓/断线 → 落库 → SSE → 告警；
// 网关状态查询（/api/qmt/state）。
// English: live-trading (AUTO_TRADING_PLAN M1) HTTP endpoints — the live tab pulls real positions and
// position advice, executes manual orders; POST /api/qmt/report receives gateway reports (fills/orders/
// positions/disconnect) → persist → SSE → alert; GET /api/qmt/state reads gateway status.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/trading"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ── §SELL-EXIT W8（2026-12-08）：在途卖单锁死可卖量的云端计数 ─────────────────
// 盒侧对 can_use==0 的 skip 已带 code（§316 ⑧），上行 diagnostic 事件把 skip 清单带上来。
// 这里聚合成当日计数并喂给告警第 30 条（sell_blocked_by_frozen_qty）：手动挂单锁死
// 可卖量就是 2026-12-08 的原形，云端不出声＝owner 要到复盘时才知道止损停了一上午。
// 只计数，不落账、不动账本（观测腿不许有钱的动作）。
var frozenQtySkips struct {
	mu  sync.Mutex
	day string
	n   int64
}

// recordFrozenQtySkips 累加当日 can_use_zero 跳过条数并喂量规（跨日自动归零）。
func recordFrozenQtySkips(skips []map[string]interface{}) {
	n := 0
	for _, sk := range skips {
		if strings.EqualFold(fmt.Sprint(sk["reason"]), "can_use_zero") {
			n++
		}
	}
	if n == 0 {
		return
	}
	today := cntime.DayOf(cntime.Now())
	frozenQtySkips.mu.Lock()
	if frozenQtySkips.day != today {
		frozenQtySkips.day = today
		frozenQtySkips.n = 0
	}
	frozenQtySkips.n += int64(n)
	total := frozenQtySkips.n
	frozenQtySkips.mu.Unlock()
	metrics.SetGauge("sell_frozen_qty_skips_today", total)
}

// knownStrategyInfo 实盘战法白名单中的单条战法元信息（供前端分组展示与切换）。
// kind 取值：form=内置形态战法，factor=因子战法（fac_*），pattern=形态自动发现战法（pat_*）。
type knownStrategyInfo struct {
	ID               string `json:"id"`                // 战法 ID（如 dragon/fac_1/pat_2）
	Name             string `json:"name"`              // 显示名
	Kind             string `json:"kind"`              // form/factor/pattern（内置形态/因子/形态自动发现）
	CarrierSupported bool   `json:"carrier_supported"` // 载体（QMT 内置策略）是否实现；false = 盒上永不下单
}

// carrierUnsupportedStrategies 是「白名单能开、载体没有实现」的战法。
// 真源 = qmt_gateway/local_executor_params.json 的 unmapped_strategies，
// 门禁 §326 ② 逐键比对两侧；改一处必须同批改另一处。
//
// §CLOUD-BOX-UNIFY ITEM-10（owner 2026-12-10）：n_shape 的载体执行腿已落地
// （qmt_gateway/rules_nshape.py），集合因此为空。**保留这个变量而不是删掉它**：
// 它是「未支持」的唯一真源，§326 ① 的锚点、§326 ② 的两侧同源判据都挂在它上面；
// 删掉变量就得同时删两处门禁锚点，将来再出现「tab 能开、盒子没实现」的战法时
// 还得重新造一个同形的东西。空集合的含义是「当前没有未支持战法」，不是「这个机制没了」。
// English: the single source of "whitelisted but not implemented in the carrier"; empty
// today because n_shape now has an execution leg.
var carrierUnsupportedStrategies = map[string]bool{}

// knownStrategyList 返回实盘战法白名单全集：内置四形态战法 + 动量战法 + 已应用的因子/形态战法（fac_*/pat_*）。
// 因子/形态战法审批注入 applied_factors.json / applied_patterns.json 后即出现在实盘准入列表，
// 可独立开关并参与实盘量化交易（与模拟盘分池口径一致）。
// §20260917：动量战法显式入列——此前它不在白名单全集里、没有用户开关，却在动量分达阈值时
// 自动产 buy 信号并被"空白名单=全部允许"放行实盘下单（误交易根因）。现入列受开关管控，
// 且信号端 rules.strategy.momentum.enabled 默认关，双重严格 opt-in。
// English: the full live-whitelist — four built-in form strategies plus momentum and any approved
// factor/pattern rules (fac_*/pat_*), each toggleable for live trading. §20260917: momentum is now
// explicitly listed — previously it had no toggle yet could auto-fill through the empty-whitelist
// "allow all" default (the mis-trade root cause).
func (s *Server) knownStrategyList() []knownStrategyInfo {
	list := []knownStrategyInfo{
		// 内置形态战法五件套：kind 统一为 form（§20260917 动量战法显式入列受开关管控）。
		{ID: "dragon", Name: "龙头战法 Dragon", Kind: "form", CarrierSupported: true},
		{ID: "double_bump", Name: "双响炮 DoubleBump", Kind: "form", CarrierSupported: true},
		{ID: "n_shape", Name: "N形超短 NShape", Kind: "form", CarrierSupported: !carrierUnsupportedStrategies["n_shape"]},
		{ID: "dragon_return", Name: "龙回头(中线) DragonReturn", Kind: "form", CarrierSupported: true},
		{ID: "momentum", Name: "动量战法 Momentum", Kind: "form", CarrierSupported: false}, // 2026-12-16 §7.5.1：载体无动量规则，与 derive 接受集一致
	}
	// 追加战法库已启用的规则进白名单（因子 fac_ 与形态 pat_）。
	// researchDir 为空（研究库未配置）时跳过，白名单退化为仅内置战法。
	if s.researchDir != "" {
		// 因子规则：只透出 Enabled=true 的（停用规则不允许实盘准入）。
		if es, err := research.ListAppliedFactorRules(s.researchDir); err == nil {
			for _, e := range es {
				if e.Enabled {
					list = append(list, knownStrategyInfo{ID: e.ID, Name: e.Name, Kind: "factor", CarrierSupported: true})
				}
			}
		}
		// 形态规则同样按启用状态透出。
		if ps, err := research.ListAppliedPatternRules(s.researchDir); err == nil {
			for _, p := range ps {
				if p.Enabled {
					list = append(list, knownStrategyInfo{ID: p.ID, Name: p.Name, Kind: "pattern", CarrierSupported: true})
				}
			}
		}
	}
	// 波动突破战法（因子战法）是系统内置的因子策略入口：即便战法库尚未审批出启用规则，
	// 也把它作为可选入口展示在实盘战法白名单，便于用户开启因子实盘；
	// 真实规则经研究审批注入 applied_factors.json 后会以各自 fac_*/pat_* ID 接管并自动出现。
	// 避免与已存在的因子/形态条目重复添加。
	hasFactorEntry := false
	for _, k := range list {
		if k.Kind == "factor" || k.Kind == "pattern" {
			hasFactorEntry = true // 已有因子/形态条目则无需再放"波动突破"入口
			break
		}
	}
	if !hasFactorEntry {
		list = append(list, knownStrategyInfo{ID: "factor", Name: "波动突破战法", Kind: "factor", CarrierSupported: true})
	}
	return list
}

// knownStrategyIDSet 返回白名单战法 ID 集合，供保存时校验未知战法。
func (s *Server) knownStrategyIDSet() map[string]bool {
	set := map[string]bool{}
	for _, k := range s.knownStrategyList() {
		set[k.ID] = true
	}
	return set
}

// qmtReportMiddleware 认证网关回报（POST /api/qmt/report）：
// §GAP2-W1 收权修复（P0）：只接受 QMT 网关 Bearer token（qmt.token，配置在账号 QMT 配置里），
// 并解析为持有该 token 的账号（供 SSE 定向推送 / 熔断控制器使用）。
// 旧实现"优先接受任意合法用户 token"——而 /auth/temp 匿名即可领取 14 天有效 token，
// 等于公网任何人都能伪造 trade/positions 回报：空数组 positions 直接清空 real_positions 全表、
// 伪造成交可改写他人账本（资损级数据面）。现一律 401，仅网关 token 放行。
// English: §GAP2-W1 (P0) authz fix for POST /api/qmt/report: ONLY the QMT gateway Bearer token
// (qmt.token in an account's QMT config) is accepted, resolved to the owning account. The old
// "accept any valid user token first" behavior — combined with the anonymous /auth/temp endpoint —
// let anyone on the internet forge fills or wipe the whole real_positions table with an empty
// positions array. Everything else gets 401.
func (s *Server) qmtReportMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		token = strings.TrimSpace(token)
		if token == "" {
			writeError(w, 401, "missing authorization token")
			return
		}
		// 仅允许携带「网关 token」的请求（回报/对账），普通用户 token 一律拒绝。
		// 命中时把解析出的账号写入请求上下文（ctxUserKey），后续 handler 用 userIDFor 取用，
		// 等价于普通用户鉴权中间件的效果，但身份来源是网关 token 而非会话。
		if uid := s.userForQMTToken(token); uid != "" {
			u := &auth.User{ID: uid}
			next(w, r.WithContext(context.WithValue(r.Context(), ctxUserKey{}, u)))
			return
		}
		writeError(w, 401, "invalid or expired token")
	}
}

// tokenInheritedAttributionWarn 守"归属走了继承那条腿"这条告警只打一次（进程级）。
// 为什么必须一次性：旧形态单账号部署里每条回报都会走继承腿，逐条打会把日志刷满、
// 反而把真正的一次性异常淹掉；持续告警的活儿属于部署第 20 探针 R3，不属于这里。
var tokenInheritedAttributionWarn sync.Once

// userForQMTToken 返回持有给定 QMT 网关 token 的账号 ID（遍历账号的 QMT 配置）；无匹配返回空串。
// §GAP2-W1 比对方式改为 subtle.ConstantTimeCompare（常量时间），与 auth.go 的 token 校验同口径，
// 消除字节级时序侧信道；同时跳过未配置 token 的账号（空串配置不应匹配空请求头之外的任何值）。
// English: returns the account ID whose QMT config carries the given gateway token; "" when none.
// §GAP2-W1: comparison switched to subtle.ConstantTimeCompare (constant-time, same as auth.go),
// removing the byte-level timing side channel; accounts without a configured token are skipped.
//
// §TOKEN-PERAACCT（2026-10-31，拆 first-match 那半颗雷）：**先只认"这把钥匙写在这个账号自己的
// 快照里"**——那是逐账号形态的正常来源。旧实现只有一趟 `GetRulesFor()`，而它对"没落过账号覆盖"的
// 账号会回退到系统级键/全局 `rules.qmt`（[internal/config/config.go:3354](../internal/config/config.go#L3354)），
// 于是全局兜底位一旦有值，**所有无覆盖的账号都"持有"同一把**，反查命中谁全看 users 顺序——
// 10-30 双份账就是这么归到 admin 名下的。现把两趟分开：自有钥匙优先；只有谁也自有这把钥匙时
// 才允许走继承那条老路（单账号旧部署的行为一字不变，不制造"改了配置就 401"的半态）。
// 继承命中同时打一条日志：它等于 N1（全局兜底不该持有实盘凭证）被破坏的现场信号，
// 现网正常情况下永远不该出现这条（第 20 探针 R3 也会判红）。
func (s *Server) userForQMTToken(token string) string {
	if s.cfg == nil || token == "" {
		return "" // 配置层未接入/请求未带 token：直接无匹配
	}
	// 第一趟：账号**自己落过盘**的那把钥匙才算归属（逐账号形态）。
	for _, u := range s.auth.ListUsers() {
		own, stored := s.cfg.StoredQMTConfigFor(u.ID)
		if !stored || strings.TrimSpace(own.Token) == "" {
			continue // 它没有自有凭证，参与比对只会把继承值当成"它的钥匙"
		}
		if subtle.ConstantTimeCompare([]byte(own.Token), []byte(token)) == 1 {
			return u.ID
		}
	}
	// 第二趟：兼容"只有全局兜底、没有任何账号覆盖"的旧形态（单账号部署）。
	//
	// §A3-5（2026-12-02）：**多实盘账号**部署下，继承只允许落到平台运营者。
	// 理由：全局兜底位一旦有值，任何"没落过自己钥匙"的账号都能凭它认领网关回报，
	// 那是 N1（全局兜底不该持有实盘凭证）被破坏时的串账入口。单实盘账号/纯模拟盘
	// 部署不受影响（保持旧形态，避免升级即 401）。
	multiLive := s.liveQMTAccountCount() > 1
	for _, u := range s.auth.ListUsers() {
		if own, stored := s.cfg.StoredQMTConfigFor(u.ID); stored && strings.TrimSpace(own.Token) != "" {
			continue // 已有自有钥匙的账号不参与继承匹配，免得抢走别人的归属
		}
		if multiLive && u.ID != s.operatorID() {
			continue // 多实盘账号：继承腿只留给平台运营者（非运营者必须自带钥匙）
		}
		eff := strings.TrimSpace(s.cfg.GetRulesFor(u.ID).QMT.Token)
		if eff == "" {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(eff), []byte(token)) == 1 {
			// 只打一次：旧形态单账号部署里**每条回报**都会走这条腿，逐条打会把日志刷满
			// 反而看不见真正的一次性异常；持续告警由第 20 探针 R3 负责，不是靠这里刷日志。
			tokenInheritedAttributionWarn.Do(func() {
				log.Printf("[qmt] §TOKEN-PERAACCT 归属走的是**继承**那条腿 target=%s：全局/系统级兜底位"+
					"仍持有这把凭证（N1 被破坏的现场信号，应 -ClearGlobal；持续判定交给第 20 探针 R3）", u.ID)
			})
			return u.ID
		}
	}
	return ""
}

// liveQMTAccountCount 统计"实盘通道已启用"的账号数（§A3-5 的判据输入）。
//
// 只在归属解析的兼容腿里调用：每台盒子每分钟一次回报，账号数是个位数，
// 代价可接受；换来的是"多实盘账号时继承腿不再落到非运营者"这条结构性收窄。
func (s *Server) liveQMTAccountCount() int {
	if s == nil || s.cfg == nil || s.auth == nil {
		return 0
	}
	n := 0
	for _, u := range s.auth.ListUsers() {
		if s.cfg.GetRulesFor(u.ID).QMT.Enabled {
			n++
		}
	}
	return n
}

// userIDFor 返回当前请求账号 ID（鉴权中间件未置用户时返回空串，网关回报等直连场景安全）。
// English: userIDFor returns the account ID for the request ("" when the auth middleware hasn't set a
// user — safe for direct gateway-report calls in tests).
func userIDFor(r *http.Request) string {
	if u := userFromContext(r); u != nil {
		return u.ID
	}
	return ""
}

// scopedWriteOK §L2 F2-②（2026-11-13）：持仓/资金**写面**的统一账号级鉴权入口。
// F2-①（11-12 事故）之后写面鉴权散落在各 handler、各写各的判据——本 helper 收敛成
// 一处：空账号一律 403 + opslog 留痕，绝不允许写进 user_id=” 遗留全局桶。
// 读面（列表/展示）不走这里——展示层允许跨日快照只读展示（§L1），那是另一个口径。
// English: §L2 F2-② — the single authorization gate for every scoped WRITE surface:
// an empty account is refused 403 with an opslog trace, never landing in the global bucket.
func scopedWriteOK(w http.ResponseWriter, uid, what string) bool {
	if uid != "" {
		return true
	}
	opslog.Logf("quant", "scopedWrite 拒收 %s：请求未携带账号归属（token 解析为空），写面封死", what)
	writeError(w, 403, "scopedWrite: "+what+" has no account scope")
	return false
}

// qmtCtrlFor 返回指定账号的 QMT 执行控制器（可空=未接入实盘）。
// §2026-09-07 多账号实盘：走 liveCtrlFor 按调用方账号自身路由——每个账号读到自己引擎
// 的控制器（其 gateway/token 由该账号 QMT 配置决定），运营账号行为与旧路径一致。
// English: returns an account's QMT controller (nil when the live chain isn't wired) — routed to the
// caller's own engine so each account sees its own gateway/capital.
func (s *Server) qmtCtrlFor(userID string) *trading.Controller {
	c := s.liveCtrlFor(userID)
	if c == nil {
		return nil
	}
	return c.QMTController()
}

// handleRealPositions 返回实盘持仓（real_positions，含建议徽标由前端按 advice 叠加）。
// GET /api/positions/real
func (s *Server) handleRealPositions(w http.ResponseWriter, r *http.Request) {
	db := s.realDB()
	if db == nil {
		// §白板修复：此前 writeError(w, 200, …) 返回 HTTP 200 + {"error":…}——前端 request()
		// 只把非 2xx 当失败，成功路径把 {error} 塞给模板渲染 undefined 属性直接白屏。
		// 错误必须配错误状态码，让前端 try/catch 生效。
		writeError(w, http.StatusServiceUnavailable, "real book not available")
		return
	}
	// §GAP1.10 按账号过滤（遗留全局行 user_id='' 对所有人可见，兼容存量部署）
	positions, err := db.RealPositionsForUser(userIDFor(r))
	if err != nil {
		writeError(w, 500, "read real positions: "+err.Error())
		return
	}
	uid := userIDFor(r)
	ctrl := s.qmtCtrlFor(uid)
	// §可用资金：广州实盘账户资产（可用/冻结/总值/市值），随持仓接口一并返回供前端展示。
	acc, accErr := s.realAccountFor(uid)
	// §MANUAL-BOOK-UNIFY（2026-11-06 裁决 1/2/5，2026-11-18 改判选源优先级）：这一张表就是"一本账"。
	// 手动账该维可用就用手动（跨日也可用），否则柜台该维在报数就用柜台，两者皆否标 unknown 且不下发旧行。
	// 两维各自判、各自标来源。
	// 选源规则与引擎 resolver 共用 store.SelectBookSources（两处各写一份迟早一处严一处松，
	// 而松的那一处会放行买入、严的那一处会让这张表凭空变成空表，两个方向都是事故）。
	//
	// 为什么合并在**读侧**而不是让前端各读一本：屏上这张表是要被人拿去下单的。
	// 前端自己拼两本账＝同一只票可能在两张卡上各长一个数量，而这两个数谁也不报错。
	manualView, manualViewErr := db.ManualBookViewFor(uid, cntime.DayOf(cntime.Now()))
	bookSource := map[string]interface{}{
		"cash": store.BookSourceUnknown, "positions": store.BookSourceUnknown,
		"cash_asof": "", "positions_asof": "", "taken_over_at": manualView.TakenOverAt,
	}
	if manualViewErr != nil {
		// 可用性读不到 ⇒ 按"手动这一维不参与"选源（读侧不许因为旁路坏掉而改变主链读数），
		// 但要把"没判成"这件事留在响应里。空的 manualView 让 SelectBookSources 自然落到
		// 柜台/unknown 两支，而不是在这里另写一套默认值。
		log.Printf("[server] §MANUAL-BOOK 手动账可用性读取失败（实仓读数按柜台/未知口径）user=%s: %v", uid, manualViewErr)
		bookSource["manual_unavailable"] = true
		manualView = store.ManualBookView{Day: cntime.DayOf(cntime.Now())}
	}
	sel := store.SelectBookSources(acc, accErr, positions, nil, manualView,
		cntime.DayOf(cntime.Now()), cntime.Now(), ctrl != nil)
	bookSource["cash"] = sel.Cash
	bookSource["positions"] = sel.Positions
	bookSource["cash_asof"] = sel.CashAsOf
	bookSource["positions_asof"] = sel.PositionsAsOf
	// 跨日携带：可用但不是今天的账 ⇒ 前端必须写「非今日」，不许看起来像今早核对过的。
	bookSource["cash_carried"] = sel.CashCarried
	bookSource["positions_carried"] = sel.PositionsCarried
	// §未知不冒充（2026-11-18 owner 裁决 2）：来源 unknown 的维度**不下发任何旧行/旧余额**。
	// 11-18 的现场是屏上写「柜台：可达」却挂着 11-16 冻住的旧行，被当成今天的持仓去改账。
	// 空表 + unavailable 比"看起来像真账的旧账"安全；最近一次手动账快照另走 last_manual_snapshot。
	if sel.Positions == store.BookSourceManual {
		converted := make([]store.RealPosition, 0, len(manualView.Positions))
		for _, p := range manualView.Positions {
			// UpdatedAt 取手动 asof：这张表右上角那句"持仓数据截至"必须跟着换成**人敲的时刻**，
			// 继续显示柜台回报时刻会让"这份清单是我早上手敲的"看起来像"券商刚报的"。
			// CanUseQty 留 nil：手动账没有柜台 T+1 可卖量（展示层也不许伪造）。
			// §MANUAL-ANCHOR-HIGH：锚点/最高价随行下发（只读展示）。来源同批带上，
			// 前端据此决定「锚点」这一格显示数值还是「—」，不需要再判一次新鲜度。
			converted = append(converted, store.RealPosition{
				TsCode: p.TsCode, Name: p.Name, Qty: p.Qty, CostPrice: p.CostPrice,
				AnchorPrice: p.AnchorPrice, AnchorSource: p.AnchorSource, HighestPrice: p.HighestPrice,
				UpdatedAt: p.AsOf, UserID: uid,
			})
		}
		positions = converted
	} else if sel.Positions == store.BookSourceUnknown {
		positions = []store.RealPosition{}
	}
	if sel.Cash == store.BookSourceManual {
		acc = store.RealAccount{
			UserID:        uid,
			AvailableCash: manualView.Cash.Account.AvailableCash,
			TotalAsset:    manualView.Cash.Account.TotalAsset,
			UpdatedAt:     manualView.CashAsOf,
		}
	} else if sel.Cash == store.BookSourceUnknown {
		// 零值 + 空 UpdatedAt：前端据"网关未上报"渲染破折号，绝不用旧余额冒充今天的可用资金。
		acc = store.RealAccount{UserID: uid}
	}
	// §UNKNOWN-HONEST：任一维读不到 ⇒ 显式标记，并把"最近手动账数据截至"随响应下发。
	// 前端因此显示「读数未知」+ 空表 + 最近快照，而不是把旧柜台行当真账。
	if sel.Cash == store.BookSourceUnknown || sel.Positions == store.BookSourceUnknown {
		bookSource["unavailable"] = true
	}
	if asof := manualView.CashAsOf; asof != "" {
		bookSource["last_manual_asof"] = asof
	} else if asof := manualView.PositionsAsOf; asof != "" {
		bookSource["last_manual_asof"] = asof
	}
	cashUnknown := sel.Cash == store.BookSourceUnknown
	// §L1 2026-11-13（T6.9/T6.10）：额外下发「最近一次 manual 快照」作只读展示数据——
	// 柜台无源 + 手动账跨日失效时（无物理机账号的每个交易日），空 tab 不再只是文案，
	// 而是能显示快照里的持仓行 + 「数据截至」时刻。展示层专用：引擎 resolver / 风控
	// 两闸不消费本字段，决策口径仍由 manualAsofUsable fail-closed，一字未动。
	if snap, ok, err := db.LatestManualSnapshot(uid); err == nil && ok {
		bookSource["last_manual_snapshot"] = snap
		if bookSource["last_manual_asof"] == nil || bookSource["last_manual_asof"] == "" {
			bookSource["last_manual_asof"] = snap.AsOf
		}
	} else if err != nil {
		log.Printf("[server] §L1 最近手动账快照读取失败（展示层旁路，不影响主读数）user=%s: %v", uid, err)
	}
	// §ZERO-QTY-FILTER（2026-11-12 owner 需求）：已清仓（qty<=0）的行不属于「持仓清单」，
	// 柜台导出在清仓当日仍会保留该票一行（数量 0 / 成本 0），uplink 原样上报后
	// ReconcilePositionsForUser 又把它 upsert 回来 → 实盘持仓页挂着「数量 0」的僵尸行。
	// 在这里统一过滤响应，counter 与 manual 两条来源都汇入同一个 positions 变量，
	// 一处覆盖 web / mobile / e2e 全部消费端；不改 real_positions 表的证据链，
	// 也不影响空快照守卫、风控 T+1 判定等其它读口。
	// §OWNER-SCOPE-20261112：遗留全局行（user_id=''）只对运营账号本人可见，
	// 其它账号一律只认自己 user_id 的行 —— 柜台持仓/金额只属于持有物理机的 admin。
	allowLegacy := uid == s.operatorID()
	filtered := make([]store.RealPosition, 0, len(positions))
	for _, p := range positions {
		if p.Qty > 0 && (p.UserID == uid || (allowLegacy && p.UserID == "")) {
			filtered = append(filtered, p)
		}
	}
	positions = filtered
	// §联调修复：装配实时现价（CurPrice）供前端实盘持仓"现价/浮动盈亏"列展示。
	// 网关回报仅含 cost_price，实时价取自 fetcher 5s 快照（缺则按 TS 代码变换重试一次）。
	// 不影响持久化（real_positions 仍按网关为准 upsert），仅响应层补充展示字段。
	// §F2 名称兜底：网关对账回报常不带 name（real_positions.name 为空）——用行情快照的
	// Name 补全展示名，避免前端实盘持仓只显示代码不显示名称。
	// English: §F2 name backfill — gateway reconciliation omits name; fill it from the quote
	// snapshot so the real-positions table shows stock names, response-layer only (no persist).
	// 手动行也走这同一段：现价/名称来自行情链，与账本来源无关，缺了它这张表连盈亏都算不出来。
	// §5(c)（2026-11-13）：现价快照不同步的诚实化——收集本批现价的最大 AsOfMs（逐票价
	// 时刻，§SUBSCRIPTION-A），响应顶层带 cur_price_asof，前端标「行情截至」；
	// 偏差 >1% 标 stale 的比对由前端按既有 latestUpdatedAt 姿势处理，这里只供读数。
	var curPriceAsofMs int64
	for i := range positions {
		// 名称兜底优先级：DB 已有名称 → stockName（基础信息表）→ quoteDisplay（行情快照）。
		if positions[i].Name == "" {
			if n := s.stockName(positions[i].TsCode); n != "" {
				positions[i].Name = n
			} else if si := s.quoteDisplay(positions[i].TsCode); si != nil && si.Name != "" {
				positions[i].Name = si.Name
			}
		}
		// 现价兜底：行情快照有价才覆盖（快照缺失时保留 DB 侧 CurPrice，前端至少不显示 0）。
		if si := s.quoteDisplay(positions[i].TsCode); si != nil && si.Price > 0 {
			positions[i].CurPrice = si.Price
			if si.AsOfMs > curPriceAsofMs {
				curPriceAsofMs = si.AsOfMs
			}
		}
	}
	// §5(c) 兜底：逐票 AsOfMs 全缺（quote_per_code_source 显式关闭）时用 5s 快照的批次
	// 时刻——quoteDisplay 读的就是 fetcher.Snapshot()（无额外 TTL 缓存层，快照每 5s 重建），
	// Snapshot.Time 即这批价的生成时刻，语义正确且不冒充请求时刻。
	if curPriceAsofMs == 0 && s.fetcher != nil {
		if snap := s.fetcher.Snapshot(); snap != nil && !snap.Time.IsZero() {
			curPriceAsofMs = snap.Time.UnixMilli()
		}
	}
	// §实盘账户兜底：网关未上报 account 事件（或上报异常）时 GetRealAccount 返回零值行，
	// 前端"可用资金 ¥0.00/总值 ¥0.00"失真。此时用持仓市值（实时价优先、缺则成本价）补总值/
	// 市值，可用资金未知则保持 0（无法凭空造现金，前端按 updated_at 区分展示）。
	// English: account fallback — when the gateway hasn't reported an account event, GetRealAccount
	// returns a zero row and the frontend shows ¥0.00. We backfill total_asset/market_value from the
	// positions (live price first, cost price as fallback); available cash stays 0 (unknowable here —
	// the frontend distinguishes by updated_at).
	if !cashUnknown && acc.UpdatedAt == "" && len(positions) > 0 {
		// 兜底估值循环：逐只累加"现价×数量"（现价缺失回退成本价），得到近似市值/总值。
		// 可用资金无法推算（本地无从知道冻结现金），保持 0 由前端按 updated_at 区分展示。
		var mv float64
		for i := range positions {
			price := positions[i].CurPrice
			if price <= 0 {
				price = positions[i].CostPrice
			}
			mv += price * float64(positions[i].Qty)
		}
		acc.MarketValue = mv
		acc.TotalAsset = mv
	}
	// §2.12 手动账读数装配。**装配失败不许把实盘持仓整张页面打死**：
	// 手动账是旁路输入，它坏了只该让"手动维护"这块标注消失并留痕，不该让人看不见柜台持仓。
	manualBlock, manualErr := s.manualBookReadout(uid)
	if manualErr != nil {
		log.Printf("[server] §2.12 手动账读数装配失败（实盘持仓照常返回，manual 标 unavailable）user=%s: %v", uid, manualErr)
		manualBlock = map[string]interface{}{"present": false, "unavailable": true, "note": "手动维护账读取失败（不代表没有手动账）"}
	}
	// §LEDGER-FROZEN-BANNER（2026-11-09 实锤后的诚实化）：柜台帧的最新读数时刻与「冻结」判定
	// 随响应下发——11-09 的形态是整本柜台账冻结在 11-05，却被一行被后台任务摸新的行顶出
	// "回报于 14:15"的假新鲜。前端据此在页头挂「数据冻结，以券商 App 为准」的横幅，
	// 不再把冻结账当可信柜台展示。
	frameAt, frameFrozen := counterFrameReadout(acc, positions, cntime.DayOf(cntime.Now()))
	// §HUANGTAI P6（2026-12-07）：今日卖出腿汇总随持仓接口下发——持仓页要能直接看到
	// 「今天卖了什么、赚没赚、成本是多少」，而不是只有持仓行（卖掉的票在持仓表里已经不在了，
	// 皇台事故当天页面上"什么也没发生"就是这么来的）。
	// 读失败不打死页面：legs_known=false，前端显示「今日卖出腿读数未知」而不是画 0。
	todaySellLegs, legsErr := db.SellLegsSummaryFor(uid, cntime.DayOf(cntime.Now()))
	if legsErr != nil {
		log.Printf("[server] §HUANGTAI P6 今日卖出腿汇总失败 user=%s: %v", uid, legsErr)
	}
	writeJSON(w, 200, map[string]interface{}{
		"positions":        positions,   // 持仓列表（已补名称/现价；来源见 book_source.positions）
		"account":          acc,         // 账户资产快照（来源见 book_source.cash）
		"counter_frame_at": frameAt,     // 柜台读数的最新时刻（两维里较新的那个；空=柜台从未报过）
		"counter_frozen":   frameFrozen, // true=最新柜台读数不属于当前交易日（冻结账）
		// §5(c)（2026-11-13）：现价批次的行情截至时刻（逐票 AsOfMs 的最大值，HH:MM:SS；
		// 空=本批没有一行拿到带时刻的行情）——不让 5s 快照的价冒充实时。
		"cur_price_asof": func() string {
			if curPriceAsofMs <= 0 {
				return ""
			}
			return time.UnixMilli(curPriceAsofMs).In(cntime.Loc).Format("15:04:05")
		}(),
		"enabled": ctrl != nil && ctrl.Enabled(), // 实盘链路是否启用
		"tripped": ctrl != nil && ctrl.Tripped(), // 熔断是否触发
		"mode":    ctrlMode(ctrl),                // 执行模式 manual/auto
		// §MANUAL-BOOK-UNIFY 读侧来源：这一张表里，资金与持仓两维各自是谁给的。
		// 前端按它决定"操作"列点下去是下真单还是改账，也按它挂来源角标——
		// 判据只在这里装配一次，前端不许再读一次新鲜度（两处判一个时间迟早不一致）。
		"book_source": bookSource,
		// §HUANGTAI P6：今日卖出腿（含止盈腿亏钱的腿数 tp_below_cost_legs）。
		// legs_known=false ⇒ 读失败，前端必须显示「读数未知」，不许把零值当"今天没卖"。
		"today_sell_legs": todaySellLegs,
		"legs_known":      legsErr == nil,
		// §2.12（2026-11-04 外脑化）手动维护账明细：改账流水、可用性三态、接管时刻。
		// 与 book_source 分开是因为职责不同：book_source 说"这张表当前用谁"，
		// manual 说"人敲的那本账长什么样"——后者是审计与回看面，不许被并进表里冒充柜台行。
		"manual": manualBlock,
	})
}

// counterFrameTime 解析柜台读数的两种历史时刻形态（live.db 旧行 ISO 带时区、新行北京墙钟）。
// 两种并存是实库现状，解析失败的串按"没有这个读数"处理（不猜）。
func counterFrameTime(ts string) (time.Time, bool) {
	for _, layout := range []string{"2006-01-02T15:04:05Z07:00", "2006-01-02 15:04:05"} {
		if t, err := time.ParseInLocation(layout, ts, cntime.Loc); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// counterFrameReadout 柜台帧读数（§LEDGER-FROZEN-BANNER）：返回最新非空读数时刻与「冻结」判定。
// 冻结判据与 W2 同源同口径（绝不再造第二把尺）：资金帧属今日 **或** 持仓全行属今日
// （CounterPositionsReporting）任一成立 ⇒ 柜台活着；两者皆否且确有旧读数 ⇒ 冻结。
// 若只看"最新时间戳属不属今日"，会复刻 11-09 的单行摸新漏洞——一行被摸新就又把冻结账洗白。
// English: frozen iff neither the account frame nor the positions table belongs to today,
// reusing the same predicates selected by book_source (never a second ruler).
func counterFrameReadout(acc store.RealAccount, positions []store.RealPosition, day string) (string, bool) {
	best, bestT, seen := "", time.Time{}, false
	for _, ts := range append([]string{acc.UpdatedAt}, func() []string {
		out := make([]string, 0, len(positions))
		for i := range positions {
			out = append(out, positions[i].UpdatedAt)
		}
		return out
	}()...) {
		if ts == "" {
			continue
		}
		t, ok := counterFrameTime(ts)
		if !ok {
			continue
		}
		if !seen || t.After(bestT) {
			best, bestT, seen = ts, t, true
		}
	}
	if !seen {
		return "", false
	}
	accToday := acc.UpdatedAt != "" && store.SnapshotBelongsToDay(acc.UpdatedAt, day)
	posReporting := store.CounterPositionsReporting(positions, day)
	return best, !accToday && !posReporting
}

// ctrlMode 返回控制器执行模式（manual/auto，nil → manual）。
// （ctrlMode returns the controller execution mode; nil → manual.）
func ctrlMode(c *trading.Controller) string {
	if c == nil {
		return "manual"
	}
	return c.Mode()
}

// sameTradingDay 两个时刻是否落在同一个交易日（北京时，含周末/休市回滚到上一交易日）。
// 抽成函数而不是内联两次 data.TradingDayDate：跨日判据与写入口必须同源，内联两处迟早漂。
func sameTradingDay(a, b time.Time) bool {
	if a.IsZero() || b.IsZero() {
		return false
	}
	return data.TradingDayDate(a) == data.TradingDayDate(b)
}

// handleRealAdvice 返回实盘持仓处理建议（实时计算，供持仓页实盘 tab 展示）。
// GET /api/positions/advice
// §2026-09-07 多账号实盘：引擎可用性按调用方账号自身路由（liveCtrlFor），子账号只读自己的实盘建议。
// English: handles GET /api/positions/advice — engine availability is routed to the CALLER's own account.
func (s *Server) handleRealAdvice(w http.ResponseWriter, r *http.Request) {
	c := s.liveCtrlFor(userIDFor(r))
	if c == nil {
		writeError(w, http.StatusServiceUnavailable, "engine not available")
		return
	}
	db := s.realDB()
	if db == nil {
		writeError(w, http.StatusServiceUnavailable, "real book not available")
		return
	}
	positions, err := db.RealPositions()
	if err != nil {
		writeError(w, 500, "read real positions: "+err.Error())
		return
	}
	// §ADVICE-COMPLETE E（2026-12-04）：这里**不再**按 `len(positions)==0` 早退。
	// 旧实现在读缓存之前就判 `real_positions` 空 ⇒ 回空表，而手动账模式下 `real_positions`
	// 恒空（改账永不写它）——owner 一切到手动维护，"刷新页面/断线重连后建议列全空"就是必然，
	// 与"10 分钟过期"无关。缓存 payload 是当时那本账的建议数组，前端按 ts_code 逐行取，
	// 持仓已消失的行根本不会渲染，所以不需要再用 real_positions 复核一遍。
	_ = positions
	// §F-6（20260917 缺陷修复批）REST 回填：返回 SSE 中心留存的最近一轮 real_advice 广播
	// （断线超出补发缓冲或页面重载后不再丢建议；旧实现恒返空表只能等下一次 5s 广播）。
	// 新鲜度：建议按 5s 循环滚动，超过 10 分钟视为过期回空表（休市陈旧快照不当作现值建议）。
	// English: §F-6 — return the broker's last real_advice broadcast snapshot (reconnect/reload
	// backfill); payloads older than 10 minutes are treated as stale and reported empty.
	// §ADVICE-PER-ACCOUNT §3.2（2026-12-07）：建议读面**只查调用方自己的 key**，不再回落运营账号。
	// 旧实现依次试「uid → operatorID」两个缓存键，于是非 owner 账号（facai2027）自己的 key 恒空
	// 时回落到 admin 的建议 —— 屏上显示的是别人的票（皇台酒业/华东重机）。去掉回落之后，
	// 自己的 key 空就如实返回空表（前端按 cached_at 显示「建议读数截至 HH:MM」，空帧显示「无建议」）。
	// 这是「建议归属」与「实盘 owner（下单身份）」解耦的读面那一半（写面见 pushRealAdvice 的成员遍历）。
	uid := userIDFor(r)
	if uid != "" {
		raw, at, ok := s.sse.LastRealAdvice(uid)
		// 新鲜度改成**按交易日**：旧判据是"超过 10 分钟就回空表"，于是引擎停过 10 分钟、
		// 或已收盘，屏上就是空表——而空表与"系统算过、算出来没有"长得一模一样。
		// 现在只要缓存落在**同一交易日**就返回（跨日才回空表），并把 cached_at 一并下发，
		// 由前端显示"建议读数截至 HH:MM"（显示层判断，不进任何判据）。
		if ok && sameTradingDay(at, time.Now()) {
			// 解包广播 payload 中真正给前端的 advices 数组；解包失败视为缓存损坏，回空表。
			var payload struct {
				Advices []trading.PositionAdvice `json:"advices"`
				// §ADVICE-TACTICS A：这一轮被战法开关滤掉的加仓条数。用 **指针** 而不是 int：
				// 旧载荷（升级前落的那一轮）根本没有这个键，折成 0 会让屏上显示"没有建议被过滤"，
				// 而真实情况是"这轮还没带过滤读数"——两种"没有"必须分开（missing ≠ 0）。
				FilteredBySwitch *int `json:"filtered_by_switch"`
			}
			if err := json.Unmarshal(raw, &payload); err == nil {
				// 命中：返回缓存建议 + 缓存时间（cached_at 供前端展示新鲜度）。
				resp := map[string]interface{}{
					"advices":   payload.Advices,
					"tripped":   ctrlTripped(s, uid),
					"cached_at": at.Format(time.RFC3339),
				}
				// 载荷带过滤读数才回传（不带就**不写这个键**，让前端如实显示"读数未知"而不是 0）。
				if payload.FilteredBySwitch != nil {
					resp["filtered_by_switch"] = *payload.FilteredBySwitch
				}
				writeJSON(w, 200, resp)
				return
			}
		}
	}
	// 从未广播过（引擎未跑/无建议轮次/跨日）：维持空表形状。
	writeJSON(w, 200, map[string]interface{}{"advices": []trading.PositionAdvice{}, "tripped": ctrlTripped(s, uid)})
}

// ctrlTripped 返回某账号 QMT 控制器熔断状态。
// English: ctrlTripped reports an account's QMT circuit-breaker state.
func ctrlTripped(s *Server, userID string) bool {
	c := s.qmtCtrlFor(userID)
	return c != nil && c.Tripped()
}

// regClientID §P1-7 客户端幂等键格式：UUID/字母数字-下划线，≤64 字符（入 signal_id 前校验，
// 拒绝把任意用户串拼进幂等键）。
// English: §P1-7 client idempotency key pattern (alnum + dash/underscore, ≤64 chars).
var regClientID = regexp.MustCompile(`^[A-Za-z0-9_\-]{1,64}$`)

// fetchQuoteForOrder §0926E2E-W1C：手动单取实时现价的统一口径——生产走 market.GetRealtimeQuote，
// 包内测试缝 quoteForOrderFn 注入时优先用缝（伪造"行情链在场但取价失败/成功"两种形态）。
// English: single quote-fetch entry for the manual-order price sanity check.
func (s *Server) fetchQuoteForOrder(code string) (*data.StockInfo, error) {
	if s.quoteForOrderFn != nil {
		return s.quoteForOrderFn(code)
	}
	if s.market == nil {
		return nil, errors.New("行情源未接入")
	}
	return s.market.GetRealtimeQuote(code)
}

// handleExecuteAction 执行 manual 下单（POST /api/positions/execute）。
// 请求体：{code, side(必填，只接受 买入/卖出——§SIDE-AUTH-2 起空串也拒), action(加仓/减仓/止盈/止损/清仓),
// qty, price, strategy, reason}
// 熔断中/未启用 → 拒绝；写入 orders 表（signal_id 幂等）。
// English: manual order execution (POST /api/positions/execute). Rejects while tripped/disabled; persists
// to the orders table (signal_id idempotency).
func (s *Server) handleExecuteAction(w http.ResponseWriter, r *http.Request) {
	uid := userIDFor(r)
	var req struct {
		Code     string  `json:"code"`
		Side     string  `json:"side"`     // 买入/卖出
		Action   string  `json:"action"`   // 加仓/减仓/止盈/止损/清仓
		Qty      int     `json:"qty"`      // 手数→股数由前端换算（或直接股数）
		Price    float64 `json:"price"`    // 参考价
		Strategy string  `json:"strategy"` // 战法（白名单过滤用）
		Reason   string  `json:"reason"`
		// §P1-7（2026-09-15）客户端幂等键：旧实现 signalID=manual@code@秒级时间戳，跨秒双击/重试
		// 生成两个不同键 → 两笔真实订单。前端对一次「确认」生成一次 UUID 并随重试复用，
		// 服务端按其幂等（signal_id 唯一键天然拦截）。缺省时回退旧键（兼容旧客户端）。
		ClientID string `json:"client_id"`
		// §P1-7 限价偏离确认：参考价偏离实时价超 ±15% 时必须显式确认才受理（防手滑输错价
		// 真金白银成交）。行情不可用时跳过校验（fail-open，与风控闸哲学一致）。
		ConfirmDeviation bool `json:"confirm_deviation"`
		// §0926E2E-W1C（2026-09-26 全量审计批）：实时现价**取不到**时的显式确认位。
		// 旧形态 q==nil 直接跳过 ±15% 偏离校验＝真钱路径上"行情故障=错价可成交"（数据缺口→放行
		// 家族）；现改为：行情链在场而取价失败 → 必须带 confirm_no_quote=true 才受理，
		// 且落 opslog 留痕（谁确认的、什么价）。
		ConfirmNoQuote bool `json:"confirm_no_quote"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	ctrl := s.qmtCtrlFor(uid)
	if ctrl == nil || !ctrl.Enabled() {
		writeError(w, 400, "qmt not enabled")
		return
	}
	// §SIDEGATE-GO（2026-09-22 修复批，M-1/N-4 Go 层收口）方向白名单：只接受 买入/卖出 两值。
	// 缺陷原文：旧实现 `side := req.Side; if side == "" { side = trading.SideBuy }` 只把**空串**
	// 缺省成买入，其余任意字符串（"buy"/"SELL"/"卖出 "带空格/"买"）都原样透传到控制器→网关→broker，
	// 而 broker 的语义是「side 不等于 '买入' 就下卖单」——用户在前端选了买入、请求体里方向被写成
	// "BUY"，实际落到柜台的是一张**卖单**（方向翻转），同时因 risk.Gate 各闸按精确串匹配而连带
	// 跳过 T+1/涨停/跌停三道方向闸（该族失效已在 §N-4 于闸内 fail-close 兜底）。
	// 为何在 HTTP 入口就拒：方向翻转属于资金安全级错误，必须在最外层以 400 明确告知调用方
	// 「你传的方向我们不认」，而不是猜一个默认值继续往下走。（§SIDE-AUTH-2 起空串同样拒，
	// 方向必填——下面紧邻的缺方向分支。）
	// English: §SIDEGATE-GO — hard whitelist at the manual-order HTTP entry. Anything other than the
	// two canonical sides is rejected with 400 (since §SIDE-AUTH-2 the empty string too — side is
	// mandatory), because downstream the broker treats "not 买入" as a SELL: a non-canonical side
	// would flip the direction and simultaneously skip every directional risk gate.
	// §SIDE-AUTH-2（2026-09-23 夜间批）残余 fail-open 清零：方向**必填**——空串不再缺省成买入。
	// 为什么：上一条注释里保留的"空串缺省买入"本身仍是 fail-open——调用方一旦漏传 side
	// （脚本/旧客户端/序列化丢字段），系统就替用户决定"买"，而这个决定花的是真钱；
	// 603468.SH 事故链证明方向错的连锁污染极深（回款 0→预算占满→纪律闸当日拒 4793 次），
	// 入口宁可多一次 400 也不替任何人猜方向。前端调用点已同步显式传方向（Positions.jsx
	// 手动下单本就按用户点击传 买入/卖出），vitest 锁"发出的请求必带方向"。
	// English: §SIDE-AUTH-2 — side is now mandatory; the old empty-string default of 买入 was
	// itself a fail-open (a dropped field silently became a real buy). Entry rejects with 400
	// instead of guessing, and the audit line keeps the rejected attempt forensible.
	if req.Side == "" {
		log.Printf("[security] 手动下单缺方向被拒（§SIDE-AUTH-2 必填）用户=%s code=%s", uid, req.Code)
		opslog.Audit("live_order_side_missing", uid, req.Code, "side 为空被拒：必须显式传 买入/卖出")
		writeError(w, 400, "缺少下单方向(side)：必须显式传 买入/卖出")
		return
	}
	side := req.Side
	if side != trading.SideBuy && side != trading.SideSell {
		log.Printf("[security] 手动下单方向非法被拒 用户=%s code=%s side=%q", uid, req.Code, req.Side)
		opslog.Audit("live_order_side_reject", uid, req.Code, fmt.Sprintf("side=%q 只接受 %s/%s", req.Side, trading.SideBuy, trading.SideSell))
		writeError(w, 400, fmt.Sprintf("非法下单方向(side=%q)：只接受 %s/%s", req.Side, trading.SideBuy, trading.SideSell))
		return
	}
	// 基础参数校验：代码/数量/价格三者缺一不可（价格是限价参考价，0 价无意义）。
	if req.Code == "" || req.Qty <= 0 || req.Price <= 0 {
		writeError(w, 400, "code/qty/price required")
		return
	}
	qty := req.Qty
	// §D4 修复：卖出侧 qty<100 静默放大到 100 会把「用户手滑输 50」变成「按 100 股下单」，
	// 持仓 80 股时卖 100 会失败（sell exceeds holding）；持仓 500 股时想清 50 结果清 100——
	// 语义与用户输入不一致。卖出直接 400 拒单，清残股请走「清仓」动作；买入侧凑整保留。
	// English: silent round-up on sell is removed; sub-lot sells are rejected 400. Buys keep the
	// <100→100 clamp because A-share 最小申购单位为一手.
	if qty < 100 {
		if side == trading.SideSell {
			writeError(w, 400, "卖出不支持零股（qty<100）；如需清仓请用清仓动作")
			return
		}
		qty = 100 // 不足一手按一手（100 股）
	}
	// 卖出侧校验：减仓数量不得超过当前持仓（超卖会被网关拒，这里前置拦截给用户明确报错）。
	if side == trading.SideSell {
		if db := s.realDB(); db != nil {
			// 只在能查到持仓且持仓 >0 时校验（DB 不可用/无持仓行时放行给引擎/网关裁决）。
			if p, err := db.RealPositionByCodeForUser(uid, normalizeTsCode(req.Code)); err == nil && p.Qty > 0 && qty > p.Qty {
				writeError(w, 400, "sell qty exceeds holding")
				return
			}
		}
	}
	// §P1-7 手动单行情上下文 + 价格合理性：拉一次实时行情（best-effort，失败即 fail-open
	// 不阻断——与风控闸"无行情弃权"哲学一致）。成功时同时修掉三个历史缺口：
	//   - checkLimitPrice 因手动单 PrevClose=0 恒 fail-open；
	//   - 限价偏离市价 ±20% 也直发（手滑输错价 = 真金白银）；
	//   - 陈旧度未提供（StaleQuoteGuard 恒跳过）。
	var q *data.StockInfo
	var staleMs int64 = -1                                        // -1=无行情（StalenessMs 未知，守卫跳过）；取到行情后置 0（新鲜）
	quoteAvailable := s.market != nil || s.quoteForOrderFn != nil // 行情链在场（含测试缝注入）
	if quoteAvailable {
		// best-effort 拉实时行情：失败/无价不再静默放行（见下方 §0926E2E-W1C 分支）。
		if qq, qerr := s.fetchQuoteForOrder(normalizeTsCode(req.Code)); qerr == nil && qq != nil && qq.Price > 0 {
			q = qq
		}
	}
	if q != nil {
		// §P1-7 限价偏离检查：委托价偏离现价超 ±15% 且未显式确认 → 400 拒绝（防手滑输错价）。
		if dev := (req.Price - q.Price) / q.Price; (dev > 0.15 || dev < -0.15) && !req.ConfirmDeviation {
			writeError(w, 400, fmt.Sprintf("委托价 %.2f 偏离现价 %.2f 超 ±15%%（%.1f%%），请核对价格后确认提交",
				req.Price, q.Price, dev*100))
			return
		}
	} else if quoteAvailable && !ctrl.Config().Halted {
		// §0926E2E-W1C（2026-09-26 全量审计批，owner 令按推荐执行）：行情链在场却取不到现价，
		// 旧行为是**跳过 ±15% 偏离校验直接放行**——真钱路径上"行情故障=手滑错价可成交"，
		// 与闸1（已实现盈亏吞 0 放水）同族（数据缺口→放行）。现改为显式确认制：
		// 未带 confirm_no_quote → 400（报错文案带固定前缀，前端据此弹二次确认）；
		// 带确认 → 受理并落 opslog 留痕（紧急行情故障时操作员仍可下单，留痕可追责）。
		// halted 短路：kill-switch 置位时本分支让位——PlaceOrder 会以更权威的
		// "kill-switch engaged"理由拒单，确认闸不得抢走/掩盖紧急停止的拒单文案。
		if !req.ConfirmNoQuote {
			log.Printf("[security] 手动单现价不可得被拒（§0926E2E-W1C 需显式确认）用户=%s code=%s price=%.2f", uid, req.Code, req.Price)
			opslog.Audit("live_order_quote_unavailable", uid, req.Code, fmt.Sprintf("现价不可得，未确认被拒：side=%s qty=%d price=%.2f", side, qty, req.Price))
			writeError(w, 400, "无法获取实时现价：本次委托价未经价格偏离校验。请核对行情链路后重试；若确认行情确实不可达仍需下单，请在弹窗中确认继续")
			return
		}
		opslog.Audit("live_order_no_quote_confirmed", uid, req.Code, fmt.Sprintf("行情不可用态显式确认下单（跳过价格偏离校验）：side=%s qty=%d price=%.2f", side, qty, req.Price))
	}
	// 幂等键构造：客户端 UUID 合法（格式/长度通过）则以 clientID 组键（重试复用同键防重复下单）；
	// 缺省/非法回退秒级时间戳键（兼容旧客户端，双击跨秒会各自成单——旧行为）。
	// §CANCEL-STATE（2026-10-28）+ 交易日维度（2026-10-31）：手动挂单走统一前置闸——
	// 休市日给"今日休市"、交易日给窗口原文案（不让 PlaceOrder 的一般性拒单吞掉可操作信息）。
	if msg := ctrl.ManualOrderRefusal(ctrl.Now(), false); msg != "" {
		writeError(w, 409, msg)
		return
	}
	clientID := ""
	if cid := strings.TrimSpace(req.ClientID); cid != "" && len(cid) <= 64 && regClientID.MatchString(cid) {
		clientID = cid
	}
	signalID := "manual@" + req.Code + "@" + cntime.Now().Format("20060102150405")
	if clientID != "" {
		signalID = "manual@" + req.Code + "@" + clientID
	}
	// §GOLD-LIVE-EXCLUSION：黄金相关ETF只支持信号与模拟盘，不开放实盘委托。
	// 买卖双向都经过本 handler，此处一处拦截；个股仍原样走到 PlaceOrder。
	// 放在 oreq 构造之前，确保不产生任何订单对象与幂等键副作用。
	// §POSITION-LAYER A6-6：判据从"黄金一律拒"改成"该账号的资产门"（与引擎同源）。
	// 文案也必须换——它现在回答的是"这只资产没在本账号开启实盘通道"，不是"黄金不支持实盘"。
	if !s.tradableLiveFor(uid, normalizeTsCode(req.Code), s.stockName(req.Code)) {
		writeError(w, 403, "该资产未在本账号开启实盘通道（黄金类需账号开关 + 平台白名单同时成立）")
		return
	}
	oreq := trading.OrderRequest{
		SignalID:  signalID,
		Code:      normalizeTsCode(req.Code),
		Name:      s.stockName(req.Code),
		Strategy:  req.Strategy,
		Side:      side,
		PriceType: ctrl.Config().PriceType,
		Price:     req.Price,
		Qty:       qty,
		Amount:    float64(qty) * req.Price,
		CreatedAt: cntime.Now().Format(time.RFC3339),
	}
	if q != nil {
		// 装配行情上下文：现价供风控闸；PrevClose 供涨跌幅校验（§P1-5 显式昨收，
		// 源未提供时回退旧 Close 字段语义）；staleMs=0 表示行情新鲜。
		oreq.CurrentPrice = q.Price
		oreq.PrevClose = q.PrevClose // §P1-5 显式昨收；未装配的源回退旧 Close 语义
		if oreq.PrevClose <= 0 {
			oreq.PrevClose = q.Close
		}
		// §C2 手动单同样记录下单时点 VWAP（缺失保持 0/空，不伪造）。
		if v, ok := data.VWAPOf(q); ok {
			oreq.MarketVWAP = v
			oreq.VWAPSource = "quote"
			oreq.VWAPAsOf = cntime.Now().Format(time.RFC3339)
			oreq.SignalVWAPPremiumPct = (req.Price - v) / v * 100
		}
		staleMs = 0
	}
	oreq.StalenessMs = staleMs
	// 提交订单：走控制器全链路风控（风控闸/熔断/预算/白名单），拒绝原因原样回给前端。
	res, err := ctrl.PlaceOrder(oreq)
	if err != nil {
		writeError(w, 400, "order rejected: "+err.Error())
		return
	}
	log.Printf("[trading] manual %s %s(%s) qty=%d price=%.2f → %+v", side, req.Code, s.stockName(req.Code), qty, req.Price, res)
	// SSE 通知前端
	if s.sse != nil {
		s.sse.BroadcastTo(uid, map[string]interface{}{
			"type":     "real_order",
			"code":     req.Code,
			"side":     side,
			"order_id": res.OrderID,
			"ok":       res.OK,
			"time":     cntime.Now().Format("15:04:05"),
		})
	}
	writeJSON(w, 200, res)
}
