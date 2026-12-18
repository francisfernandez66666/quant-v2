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
	"math"
	"net/http"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"quant-trading-v2/internal/assetclass"
	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/book"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/trading"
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
	signalID := "manual@" + req.Code + "@" + time.Now().Format("20060102150405")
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
		CreatedAt: time.Now().Format(time.RFC3339),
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
			oreq.VWAPAsOf = time.Now().Format(time.RFC3339)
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
			"time":     time.Now().Format("15:04:05"),
		})
	}
	writeJSON(w, 200, res)
}

// normalizeTsCode 把前端传入的股票代码补成带后缀形式（600000 → 600000.SH）。
// §P1-6（2026-09-15）：实现收口到 data.ExchangeSuffix——旧内联 switch 把 `9` 前缀一律 .SH，
// 920xxx 北交所新股会被补成 .SH 下发网关（发错交易所/写错账本代码），与 data.LimitUpPct
// 的 92=北交所 30% 涨跌幅口径矛盾。
// English: normalizeTsCode appends the exchange suffix to a bare code, delegating to
// data.ExchangeSuffix (§P1-6) so the 920 BJ segment is no longer misrouted to .SH.
func normalizeTsCode(code string) string {
	if code == "" {
		return code
	}
	upper := strings.ToUpper(strings.TrimSpace(code))
	return data.ExchangeSuffix(upper)
}

// normalizeReportSide 将网关回报的 side 字段归一为账本内部标准串（"买入"/"卖出"）。
// §安全 T3（2026-08-29）：网关若回报 buy/BUY/买入（含首尾空格）等非精确串，ApplyRealFill 仅认
// "买入"/"卖出"，非精确串会全部走 else（卖）分支 → 持仓被静默清零。此处先归一，非预期值直接报错，
// 绝不默认走卖。
func normalizeReportSide(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	switch strings.ToLower(s) {
	case "buy", "b", "买入", "买":
		return "买入", nil
	case "sell", "s", "卖出", "卖":
		return "卖出", nil
	}
	return "", fmt.Errorf("未知回报方向(side=%q)", raw)
}

// qmtReportEvent 网关回报（POST /api/qmt/report）的载荷结构。
// §F2（2026-09-22 修复批）：由 handleQMTReport 内匿名结构升级为具名类型——回报字段面是
// Go↔网关的对外契约，golden 回归测（report_contract_test.go ↔ qmt_gateway/contract/
// report_fields.json）通过反射本结构锁定字段集，任何一侧加/删字段漏改即测试红。
// English: named report payload (was an anonymous struct) so the golden contract test can
// reflect over its JSON tags; event types trade/order/positions/account share this envelope.
// §M4（2026-09-22 PM 批）双向契约收口：golden 现在同时记录"网关实际发出的字段"，
// 测试要求**发出集 ⊆ 信封集**——旧契约只反射 Go 这一侧，于是网关常年发的
// trade_id / name 在 Go 无 tag、被 encoding/json 静默丢弃（"丢腿"），单看 Go 侧永远不自洽。
// English: §M4 — the golden now also records the fields the gateway actually emits, and the test
// asserts emitted ⊆ envelope. The old one-sided lock let trade_id/name fall off the floor because
// encoding/json drops untagged keys without any error.
type qmtReportEvent struct {
	Type    string `json:"type"`
	OrderID string `json:"order_id"`
	TradeID string `json:"trade_id"` // §M4 券商成交编号（成交判重的精确身份锚）
	Code    string `json:"code"`
	Name    string `json:"name"` // §M4 证券名称（网关成交回报携带，建仓回填）
	Side    string `json:"side"`
	// SideUnverified §SIDE-AUTH-2（2026-09-23 夜间批）：网关未查到派发行（或派发行为空方向）
	// 时置 true——此时 side 只是桥/柜台多枚举空间的**猜测**（本项目已两次踩坑判反，
	// 2026-09-22 603468.SH 真实卖出记成买入即此链条）。为什么 Go 必须认这个字段：
	// 猜错的方向一旦入账就污染持仓/回款/已实现盈亏三本账且事后难发现；网关侧已把该笔
	// 转「待核对」通道，这里对应**不入库不动持仓**，只留痕（opslog+计数）等人工核对。
	// 命中派发行的回报不带该键（网关已用派发项覆盖），false 路径处理完全不变。
	// English: §SIDE-AUTH-2 — set by the gateway when no dispatch row vouches for the side
	// (bridge enum guess only). Such fills are journaled (opslog + counter), never booked:
	// a wrong guess would silently poison positions/cash-out/realized P&L.
	SideUnverified bool    `json:"side_unverified"`
	Status         string  `json:"status"`
	Price          float64 `json:"price"`
	Qty            int     `json:"qty"`
	Amount         float64 `json:"amount"`
	TradedAt       string  `json:"traded_at"`
	// CreatedAt §M4：order 回报的委托创建时间。网关 on_stock_order 一直同时发 at 与
	// created_at（双字段兼容契约），旧信封只有 at → created_at 被静默丢弃，委托行的
	// created_at 实际记成了回报时刻。现在优先取 created_at，缺失才退回 at。
	// English: §M4 — the gateway sends both `at` and `created_at`; the old envelope only had `at`,
	// so created_at was dropped and order rows stored the report time as creation time.
	CreatedAt string `json:"created_at"`
	SignalID  string `json:"signal_id"`
	// SignalPrice §SIGNAL-ATTRIBUTION（2026-12-03）：载体在委托备注里回传的决策价（p<价> 段）。
	// 0/缺键=未回传（probe 未通过或旧载体），落库时由云端推导价兜底并标 line/decision。
	SignalPrice float64 `json:"signal_price,omitempty"`
	Reason      string  `json:"reason"`    // §FIX-0921 柜台废单/拒单原因（网关尽力透传 status_msg）
	Fee         float64 `json:"fee"`       // §P2-FEE 20260918 经手费/佣金（尽力透传，缺=0）
	StampTax    float64 `json:"stamp_tax"` // 印花税（卖方单边，缺=0）
	// Positions §0925EVE-W2-A1（2026-09-26）：解码目标 store.RealPosition 本批起携带
	// can_use_qty（*int，缺键=nil=未知）——网关 broker.py 每行持仓一直发该键，旧结构无 tag
	// 被 encoding/json 静默丢弃（断腿）。经 ReconcilePositionsForUser 透传落库，
	// checkT1Sellable 据此柜台值优先判定。English: §A1 — the positions leg now lands:
	// RealPosition carries can_use_qty (nil when the channel omits it) through this decode.
	Positions []store.RealPosition `json:"positions"`
	Asset     map[string]float64   `json:"asset"` // §可用资金：账户资产（cash/frozen_cash/total_asset/market_value）
	At        string               `json:"at"`
	UserID    string               `json:"user_id"` // §GAP1.10 网关配置的归属账号
	// Synced/DataTS §DYN-SIZE-v3 §8.7：桥侧会话新鲜度。
	// Synced=nil 表示旧桥未上报（按旧口径处理）；false=会话未同步，快照不可信；
	// DataTS 是快照生成时刻（RFC3339），超过 qmtSnapshotMaxAge 视为数据停滞。
	// English: bridge session freshness. nil = legacy bridge (old behavior); false = snapshot from
	// an unsynced session; DataTS older than qmtSnapshotMaxAge is treated as stale.
	Synced *bool  `json:"synced"`
	DataTS string `json:"data_ts"`
	Broker string `json:"broker"` // §QMT-DUAL 通道切换事件：目标通道
	From   string `json:"from"`   // §QMT-DUAL 通道切换事件：来源通道
	// StrategyVersion §EXT-BRAIN-UP（2026-11-05 外脑上行腿）：本地普通 Python 进程
	// （qmt_gateway/report_uplink.py）从**已安装的内置策略文件**读出的 STRATEGY_VERSION，
	// 由 heartbeat（及其它读数事件）携带上行——回答"我装的构建是不是正在跑的那份"。
	// omitempty：旧网关/旧桥不发该键时零影响；执行器自身版本与指纹走 reason（heartbeat
	// 分支不消费 reason，不会误进任何账），信封契约照 §170 纪律只扩这一枚字段。
	// English: §EXT-BRAIN-UP — version of the installed built-in strategy, reported by the
	// box-local uplink process; answers "is the running build the installed build?".
	StrategyVersion string `json:"strategy_version,omitempty"`
	// §BOX-HEARTBEAT（2026-11-23）：心跳另带两枚只读读数——XtItClient 三态与最近一份
	// 策略日志的 mtime/年龄。落到 accounts/<uid>/box_heartbeat.json，只经 /api/qmt/state
	// 下发；不碰任何账本、不参与熔断（观测腿不许有钱的动作）。
	// English: §BOX-HEARTBEAT — read-only liveness extras on the heartbeat; persisted to a
	// per-account observation file and never booked.
	ClientProc        string `json:"client_proc,omitempty"`
	StrategyLogAt     string `json:"strategy_log_at,omitempty"`
	StrategyLogAgeSec *int64 `json:"strategy_log_age_sec,omitempty"`
	// Shadow §CARRIER-SHADOW（2026-11-05 载体影子对照批）：本地执行器（local_executor.py）在
	// shadow 档算出的判定，由盒子普通进程（report_uplink.py）按"今天有行才报、没行一个都不发"
	// 的口径上行（事件类型 carrier_shadow）。与 positions 同姿势——数组进信封一枚键，
	// 行内字段面由 golden 的 shadow_row_fields / shadow_row_emitted_fields 两面钉
	// （发出集 ⊆ 反射集，漏一侧即 §M4 那种"静默丢腿"）。
	// 为什么是**数组进一枚键**而不是把每行摊平到信封：一天几十条判定会当场把信封字段面撑成
	// 逐日漂移的自由文本域，golden 就失去了"两侧同一把尺子"的能力。
	// 落库只进 carrier_shadow_decisions 一张观测表：不动持仓/委托/资金、不参与熔断与健康线
	// （§OBS-GUARD：观测腿不许有钱的动作）。
	// English: §CARRIER-SHADOW — the carrier's shadow-mode decisions, uploaded by the box-local
	// uplink (event type carrier_shadow). Observation only: one table, no money, no breaker.
	Shadow []store.CarrierShadowDecision `json:"shadow"`
	// Skips §C3（2026-11-13）：上行观测诊断事件（type=diagnostic）携带的「本轮跳过清单」——
	// uplink 每类读数 missing/parse_fail/file_not_found 时旧实现只在盒子本地记一笔，
	// 云端完全静默（#5 四候选根因迟迟无法定案的直接原因）。现随报上行，Go 只留痕
	// （opslog + 日志），不落账、不触发任何账面动作（观测腿不许有钱的动作）。
	// English: §C3 — the uplink's per-round skip list (type=diagnostic); logged only, never booked.
	Skips []map[string]interface{} `json:"skips,omitempty"`
	// Remark §TRADE-LEDGER（2026-11-13）：柜台委托备注（`<载体版本>-<信号短码>`，
	// 如 v24-FC600519）。载体自闭环的成交/委托导出没有 signal_id，备注是唯一战法归因源
	// （AGENTS.md：「委托来源/投资备注是单据归属第一证据」）。Go 在成交落库前反解短码
	// 补 signal_id（见 carrierRemarkStrategy），不改导出原文。
	Remark string `json:"remark,omitempty"`
	// §HUANGTAI P4（2026-12-07）：holdings_watch 观测行。只进 holding_watch_ticks 一张表，
	// 不参与任何下单裁决（§OBS-GUARD）。code/qty 复用信封同名键；其余十枚为本事件专用。
	// 缺价词 price_source=missing/fill/cloud_quote；0 值一律读成"未取到"，不编造行情。
	Ts           string  `json:"ts,omitempty"`
	Last         float64 `json:"last,omitempty"`
	Vwap         float64 `json:"vwap,omitempty"`
	DayHigh      float64 `json:"day_high,omitempty"`
	DayLow       float64 `json:"day_low,omitempty"`
	Cost         float64 `json:"cost,omitempty"`
	LineTP       float64 `json:"line_tp,omitempty"`
	LineSL       float64 `json:"line_sl,omitempty"`
	ConfirmState string  `json:"confirm_state,omitempty"`
	PriceSource  string  `json:"price_source,omitempty"`
	// §SELL-OBS-HOTRELOAD（2026-12-18）：同日 sell_obs 观察窗快照。只进账号目录
	// 的观测文件，不碰账本/持仓/委托/SSE；归属只按盒子 key，不信回报体 user_id。
	Day      string `json:"day,omitempty"`
	Snapshot string `json:"snapshot,omitempty"`
}

// qmtSnapshotMaxAge 已于 2026-11-13 停用（owner 裁决 A7）：柜台帧是稀疏上报，
// 08:54 的开盘帧不该在 09:54 被误判过期而拦住全天买入/对账。现按北京自然日判档，
// 仅跨日帧判 stale。常量保留仅为兼容既有引用，不再参与判定。
// English: retired fixed age window; freshness is now decided by Beijing calendar day.
const qmtSnapshotMaxAge = 10 * time.Minute

// assetFrameAllZero 判断一帧账户资产读数是否**全 0**（四个字段都没有非 0 值）。
// 缺失的键按 0 处理：载体只发四个键，缺键不等于"有读数"。
// English: true when every asset field is zero/absent (i.e. the frame carries no reading).
func assetFrameAllZero(a map[string]float64) bool {
	for _, k := range [...]string{"cash", "frozen_cash", "total_asset", "market_value"} {
		if v, ok := a[k]; ok && v != 0 {
			return false // 任何一项非 0（含负值＝透支/欠款）都是真读数
		}
	}
	return true
}

// accountFrameContradicts 判断一帧全 0 的资产读数是否与我方**已知事实**冲突。
//
// 冲突＝本账号已有一笔正数资金读数，或账上还有 qty>0 的持仓。两种情形下"可用 0 + 总资产 0
// + 市值 0"在数学上不可能同时成立，所以这帧只能是查询未同步时的占位值。
// English: an all-zero asset frame contradicts a known positive balance or any held position.
func (s *Server) accountFrameContradicts(db *store.DB, uid string) bool {
	if db == nil {
		return false
	}
	if prev, err := db.GetRealAccountOwn(uid); err == nil &&
		(prev.AvailableCash > 0 || prev.TotalAsset > 0 || prev.MarketValue > 0) {
		return true
	}
	if pos, err := db.RealPositionsForUser(uid); err == nil {
		for i := range pos {
			if pos[i].Qty > 0 {
				return true
			}
		}
	}
	return false
}

// qmtReportFreshness 判定快照是否可信：显式 synced=false → 不可信；data_ts 可解析且过旧 → 不可信。
// data_ts 缺失/不可解析按旧桥口径放行（向后兼容），由调用方的其余守卫兜底。
// English: snapshot trust check — explicit synced=false or a parseable-but-stale data_ts is
// untrusted; a missing/unparseable data_ts falls back to legacy behavior.
func qmtReportFreshness(ev qmtReportEvent, now time.Time) (bool, time.Time) {
	ts := now
	if raw := strings.TrimSpace(ev.DataTS); raw != "" {
		if p, err := time.Parse(time.RFC3339, raw); err == nil {
			ts = p.In(cntime.Loc)
		}
	}
	if ev.Synced != nil && !*ev.Synced {
		return false, ts
	}
	// 2026-11-13 owner ruling A7: counter frames are SPARSE uploads, not a
	// heartbeat. A frame stamped 08:54 must stay usable at 14:00 on the same
	// Beijing calendar day; the old 10-minute rolling window silently rejected
	// every later frame of the morning and left the positions page empty.
	// Only a CROSS-DAY (or future-dated) frame is stale. synced=false above
	// remains an unconditional veto.
	if ts.After(now) {
		return false, ts
	}
	if cntime.DayOf(ts) != cntime.DayOf(now) {
		return false, ts
	}
	return true, ts
}

// handleQMTReport 接收网关回报（POST /api/qmt/report，Bearer token 鉴权）。
// 事件类型：trade（成交）/ order（委托）/ positions（全量对账）/ disconnect（断线）。
// 落库 → SSE 推前端 → 断线触发熔断并告警。
// English: receives gateway reports (POST /api/qmt/report, Bearer auth). Event types: trade/order/
// positions/disconnect. Persists → SSE to frontend; disconnect trips the breaker and alerts.
func (s *Server) handleQMTReport(w http.ResponseWriter, r *http.Request) {
	uid := userIDFor(r)
	// §L2 2026-11-13: every report write must carry a real token-derived
	// account scope. Refuse an empty one instead of writing into the legacy
	// user_id='' global bucket (the 11-12 cross-account wipe). 统一走 scopedWriteOK（F2-②）。
	if !scopedWriteOK(w, uid, "qmt report") {
		return
	}
	db := s.realDB()
	if db == nil {
		writeError(w, 500, "real book not available")
		return
	}
	var ev qmtReportEvent
	if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
		writeError(w, 400, "invalid report body")
		return
	}
	// §OWNER-SCOPE-20261112：回报体必须带 user_id（盒子回传侧的归属声明）。
	// 归属判据仍然只信网关 token（§安全 T1，防越权写面）；声明不一致不改归属，
	// 但必须留痕告警——这说明盒子贴了别的账号的配置/钥匙，是串号事故的前兆。
	if ev.UserID == "" {
		opslog.DayOnce("report-no-uid:"+uid, func() {
			opslog.Logf("quant", "柜台回报未带 user_id（token=%s）：归属按 token 判定，请检查盒子 config.xt.json 的 user_id/owner_user_id", uid)
		})
	} else if ev.UserID != uid {
		opslog.DayOnce("report-uid-mismatch:"+uid+":"+ev.UserID, func() {
			opslog.Logf("quant", "柜台回报 user_id 与网关 token 归属不一致：token=%s body=%s（归属以 token 为准）", uid, ev.UserID)
		})
		log.Printf("[trading] ⚠ 柜台回报归属声明不一致 token=%s body=%s（以 token 为准）", uid, ev.UserID)
	}
	ctrl := s.qmtCtrlFor(uid)
	if ctrl != nil {
		// 上行通道新鲜度：任何回报到达都刷新 last_report_at（互通健康展示用）。
		// SetLastReport 同时记录事件类型，/api/qmt/state 据此渲染上行新鲜度与最近事件。
		ctrl.SetLastReport(ev.Type)
	}
	// §EXT-BRAIN-UP（2026-11-05 外脑上行腿）：本地普通进程携带的策略版本/执行器指纹落账号目录
	// 观测文件（纯观测：空版本不覆盖已知、失败只打日志、不参与任何落账/熔断判定，见 leg_status.go）。
	s.recordLegStatus(uid, ev, cntime.Now())

	switch ev.Type {
	case "positions":
		// 全量对账（按用户 reconcile）：以本次快照为准写入该账号持仓，并移除该账号范围内已不在
		// 快照中的旧持仓。使用 ReconcilePositionsForUser 而非 UpsertRealPositions —— 后者是
		// 全表覆盖（空快照会 DELETE FROM real_positions 清全表），多账号下会误删他人持仓、造成
		// 跨账号持仓泄漏甚至误卖。按用户 reconcile 后，空快照只清空本账号；
		// §OWNER-SCOPE-20261112 起走严格模式（strict=true），连 user_id='' 的遗留全局行
		// 也不再 claim/删除 —— 那一桶可能属于别的账号，绝不波及任何其它账号的数据。
		// §安全 T1（2026-08-29）：归属账号一律以网关 token 解析出的 uid 为准，
		// 忽略 body 携带的 user_id——防止持有 A 账号网关 token 者借 ev.UserID 越权写入/清空任意账号持仓。
		// 此前"网关 user_id > token uid"的优先级是越权写面。
		owner := uid
		// §DYN-SIZE-v3 §8.7：会话未同步/数据停滞的快照不可信——不得用它清账或覆盖持仓。
		// 返回 200 让网关 outbox 正常结算，避免同一条不可信快照被反复重推。
		// English: an unsynced/stale snapshot must not clear or overwrite the book; ACK 200 so the
		// durable outbox settles instead of retrying the same untrusted event.
		fresh, _ := qmtReportFreshness(ev, cntime.Now())
		if !fresh {
			log.Printf("[trading] ⚠ positions 快照不可信(用户=%s synced=%v data_ts=%s)，跳过对账", owner, ev.Synced, ev.DataTS)
			opslog.DayOnce("positions-unsynced:"+owner, func() {
				opslog.Logf("quant", "持仓快照未同步/停滞 用户=%s synced=%v data_ts=%s，本次跳过对账",
					owner, ev.Synced, ev.DataTS)
			})
			// §C2（2026-11-13）：跳过也要让前端知道——SSE 定向通知触发实盘页重读，
			// 让「暂无持仓」显示成「柜台快照未同步」而不是死寂的空白。
			if s.sse != nil {
				s.sse.BroadcastTo(owner, map[string]interface{}{
					"type": "qmt_report", "event": "positions", "skipped": "unsynced",
					"time": time.Now().Format("15:04:05"),
				})
			}
			writeJSON(w, 200, map[string]interface{}{"ok": true, "skipped": "unsynced"})
			return
		}
		// 空快照 + 券商仍报有市值 → 推断会话未同步（桥侧可能漏报 synced，不能就此清账）。
		if len(ev.Positions) == 0 {
			if acc, aerr := s.realAccountFor(owner); aerr == nil && acc.MarketValue > 0 {
				log.Printf("[trading] ⚠ positions 空快照但账户市值 %.0f>0(用户=%s)——推断未同步，跳过对账", acc.MarketValue, owner)
				opslog.DayOnce("positions-empty-mv:"+owner, func() {
					opslog.Logf("quant", "持仓空快照但账户市值 %.0f>0 用户=%s，推断会话未同步，跳过对账", acc.MarketValue, owner)
				})
				// §C2（2026-11-13）：同上——跳过对账必须定向前端广播，不得静默。
				if s.sse != nil {
					s.sse.BroadcastTo(owner, map[string]interface{}{
						"type": "qmt_report", "event": "positions", "skipped": "market_value_conflict",
						"time": time.Now().Format("15:04:05"),
					})
				}
				writeJSON(w, 200, map[string]interface{}{"ok": true, "skipped": "market_value_conflict"})
				return
			}
		}
		// §AUDIT-PM 2026-09-15 空快照纵深守卫（第三层）：positions 语义是全量替换，而 broker.py
		// 在通道断连时同样返回空列表——若仅靠 网关token(第一层)+网关 clear_guard(第二层)，
		// Go 侧一个畸形/伪造的空数组仍会清空本账号持仓。规则：本地该账号仍有持仓而快照为空 →
		// 不可信，拒收并告警（409=永久拒绝进 outbox_dead 隔离，不无限重推）。合法全平不受影响：
		// 先经 trade 回报逐笔清零持仓行，或由 /state 周期对账（Controller.Reconcile 带 connected 守卫）落账。
		// 注意守卫只对"空快照"生效——非空快照仍按全量 reconcile 正常落账。
		if len(ev.Positions) == 0 {
			// 先查本地该账号当前持仓：仍有持仓却收到空快照 → 判定不可信。
			if held, herr := db.RealPositionsForUser(owner); herr == nil && len(held) > 0 {
				// 三路告警：服务端日志 + 运维日志 + 定向前端 SSE（positions_clear_guard 事件）。
				log.Printf("[trading] ⚠ positions 空快照但本地仍有 %d 持仓(用户=%s)——判定不可信，拒绝全清", len(held), owner)
				opslog.Logf("quant", "持仓全清守卫触发 用户=%s 本地持仓=%d 空快照被拒（若为真实全平请走成交回报/对账通道）", owner, len(held))
				if s.sse != nil {
					s.sse.BroadcastTo(owner, map[string]interface{}{
						"type": "positions_clear_guard", "held": len(held),
						"time": time.Now().Format("15:04:05"),
					})
				}
				writeError(w, 409, "positions 空快照但本地有持仓，拒绝全清（防断连空列表误清账；合法清仓走成交回报）")
				return
			}
		}
		// 守卫通过（空快照且本地确实无持仓，或非空快照）：按用户范围全量对账落库。
		// ReconcilePositionsForUser 以本账号为界做 upsert+删除，绝不触碰其它账号数据。
		// §OWNER-SCOPE-20261112：柜台回报严格按 token 归属，只增删 owner 自己 scoped 的行，
		// 绝不碰 user_id='' 的遗留全局桶（否则一帧 admin 快照会清掉其它账号的持仓）。
		if n, err := db.ReconcilePositionsForUser(owner, ev.Positions, true); err != nil {
			// §F2（2026-09-22 修复批）：store 入口的字段级校验失败（任一行 ts_code 空/非法格式）
			// → 整批拒收 400（留痕已在 store 侧 opslog 完成）。4xx 会被网关 outbox 按永久拒绝
			// 移入死信表，不会无限重推刷屏；其余落库错误仍回 500 触发重推。
			if errors.Is(err, store.ErrInvalidPositionReport) {
				log.Printf("[trading] ⚠ positions 快照字段校验整批拒收(用户=%s): %v", owner, err)
				writeError(w, 400, err.Error())
				return
			}
			writeError(w, 500, "reconcile positions: "+err.Error())
			return
		} else {
			log.Printf("[trading] 网关全量对账(用户=%s): %d 持仓", owner, n)
			// §MANUAL-BOOK-UNIFY（2026-11-06 裁决 5）：柜台持仓真的落库了 ⇒ 给手动账打接管指针。
			// 位置必须在成功分支里：回报失败也打标会让下次桥断时那本手动账"读不到"，
			// 而它本来是唯一的兜底——这是把止血通道自己关掉。
			markManualTakenOver(db, owner, "positions_report")
			// §DAILY_OPSLOG 每日至首次对账记一行（对账每分钟跑，全记会淹没核心记录）。
			// DayOnce 以 "reconcile:<uid>" 为当日去重键，同日重复对账只记首次。
			opslog.DayOnce("reconcile:"+owner, func() {
				opslog.Logf("quant", "首次持仓对账 用户=%s 持仓=%d", owner, n)
			})
		}
	case "order":
		// §安全 T3：委托方向同样归一（仅用于展示，但保持口径一致，避免"BUY"等串污染委托行）。
		// §2026-09-11 生产实录放宽：委托状态回报里 side 属"仅展示"语义，桥侧干跑探测
		// 单（TEST-DRY…）side="???" 会被拒 400 并在 outbox 反复重推刷屏——order 事件
		// 不动账本，未知方向改为原样保留 + 告警日志，不再拒收（trade 仍保持强校验）。
		orderSide, oErr := normalizeReportSide(ev.Side)
		if oErr != nil {
			log.Printf("[trading] 委托回报方向异常(signal=%s status=%s): %v，按原样落库仅展示", ev.SignalID, ev.Status, ev.Side)
			orderSide = ev.Side
		}
		// §M4/§F5（2026-09-22 修复批）委托状态回报接入段重构，同块并修两病：
		//  §M4 旧实现 ApplyOrderReportTx 出错只打日志、末尾仍回 200 ok——网关 outbox 据此
		//     标记投递成功不再重推，状态回报在落库失败时永久丢失（成交腿正确姿势是回 500）。
		//     现落库失败回 500，让 outbox 按可重试路径重推。
		//  §F5 旧实现要求 signal_id/order_id 齐全才进块、缺键回报无 else 无日志静默丢弃——
		//     手工单（无 signal_id）委托状态永久隐身。语义选择：
		//     ① order_id 是 orders 表主键，缺失时既无法定位也无法幂等落行 → 显式拒收 400
		//        （网关 outbox 对 4xx 走死信留痕，不无限重推），并 log+opslog 双留痕；
		//     ② 仅缺 signal_id 时不再丢弃：用 `ext:<order_id>` 占位信号键落一条可查的最小
		//        状态行（orders.signal_id 有 UNIQUE(user_id,signal_id) 约束，空串会互撞，
		//        ext: 前缀按单号天然唯一且不与业务信号前缀 buy:/sell:/pend: 冲突），
		//        同一单号的后续状态回报经秩守卫正常推进，撤单/对账面板可见可查。
		if ev.OrderID == "" {
			log.Printf("[trading] ⚠ order 回报缺主键 order_id(signal=%s code=%s status=%s)——拒收留痕",
				ev.SignalID, ev.Code, ev.Status)
			opslog.Logf("quant", "委托状态回报缺 order_id 被拒收(§F5) signal=%s code=%s status=%s",
				ev.SignalID, ev.Code, ev.Status)
			writeError(w, 400, "order 回报缺 order_id，拒收留痕")
			return
		}
		orderSignalID := ev.SignalID
		// §REPORT-STAMP（2026-11-19）：占位键必须带当日，因为**柜台委托号按会话递增、跨日会复用**
		// （现网：11-04 那天的 ext:1703…3673 与 11-19 的 ext:1253/1285 同一号段）。orders 的
		// UNIQUE(user_id, signal_id) 让"昨天那笔 ext:1253"吃掉"今天这笔 ext:1253"——状态秩守卫
		// 只推进旧行，今天的委托连一行都不存在（漏账方向）。日期进键后同号不同日各成一行，
		// 而所有消费方判的都是 `HasPrefix("ext:")`，前缀语义不变。
		// §REPORT-STAMP（2026-12-16）：未来戳拒收——缺日期且拼出的时刻晚于 now+10min 的回报
		// 不属于今天（昨日粘滞导出）；永久丢弃并回 2xx（4xx 会进网关死信无限重推）。
		orderCreated, ok := reportStampStrict(ev.CreatedAt, ev.At, cntime.Now())
		if !ok {
			metrics.ReportStaleRowsSkipped()
			opslog.Logf("quant", "§REPORT-STAMP 未来戳拒收(委托) code=%s status=%s order=%s raw=%q at=%q",
				ev.Code, ev.Status, ev.OrderID, ev.CreatedAt, ev.At)
			writeJSON(w, 200, map[string]string{"ok": "1", "skipped": "stale_row"})
			return
		}
		if orderSignalID == "" {
			orderSignalID = "ext:" + reportDayKey(orderCreated) + ":" + ev.OrderID // §F5 手工单占位信号键
			log.Printf("[trading] §F5 order 回报缺 signal_id，以占位键 %s 落最小状态行(code=%s status=%s)",
				orderSignalID, ev.Code, ev.Status)
		}
		{
			// §R4-4 委托状态推进：回报的 部成/已成/已撤/部撤/废单 必须写入本地行——
			// 旧实现 UpsertRealOrder 是 INSERT OR IGNORE（signal_id 冲突即忽略），状态回报被
			// 静默吞掉、本地永远停留"已报"，撤单闭环/对账全部失真。现走单调守卫的
			// 秩比较：秩高于本地才更新，乱序/重放/回退绝不覆盖真实进度。
			// §A4（20260918 全栈审计批）：旧实现"AdvanceRealOrderStatus 未命中 → 再 UpsertRealOrder
			// 补插"是两步独立写，崩溃/并发插队会整体丢掉这条回报；现合并为单事务
			// ApplyOrderReportTx（推进/补插/幂等 no-op 三选一，判定共享同一事务快照）。
			// English: §A4 — advance-then-insert-if-absent folded into one atomic transaction call.
			// §REPORT-STAMP（2026-11-19）：柜台导出只有时分秒，orderCreated 已补成完整北京时间戳；
			// 否则 day-keyed 读面（当日委托/日报花费/收盘对账）整天读不到这一行。
			created := orderCreated
			// §REPORT-STAMP（2026-11-19）：委托号跨日复用 + orders 主键是 order_id + 插入是
			// INSERT OR IGNORE ⇒ 同号的"今天这笔"会被昨天那行静默吃掉。命中冲突时给新一天的
			// 行换 `<号>@<yyyymmdd>`（仍可读、仍带原始委托号），并留一条日志供人工对账。
			orderKey := ev.OrderID
			orderDay := orderCreated[:10] // orderCreated 恒为 "YYYY-MM-DD HH:MM:SS"
			if prevDay, ok, qerr := db.OrderDayByID(ev.OrderID); qerr == nil && ok &&
				prevDay != "" && prevDay != orderDay {
				orderKey = ev.OrderID + "@" + reportDayKey(orderCreated)
				log.Printf("[trading] §REPORT-STAMP 委托号跨日复用：%s 已属 %s，今日行改用键 %s(code=%s status=%s)",
					ev.OrderID, prevDay, orderKey, ev.Code, ev.Status)
			}
			// §ORDER-ATTR（2026-12-15）：委托行补齐 signal_* 四列——与成交腿同口径：
			//   - 信号价来自载体备注反解（ev.SignalPrice，>0 来源记 exact，否则 missing）；
			//   - 战法归因从 ev.Remark 反解（D-3=3a 只存反解结果，不加 signal_remark 列）；
			//   - **绝不改 signal_id**：委托行的 signal_id 必须继续是 ext:<日>:<单号> 占位键
			//     （orders 有 UNIQUE(user_id, signal_id)，抢占用业务键会让后续状态回报串行）。
			orderSignalPrice := ev.SignalPrice
			orderPriceSource := store.SignalPriceMissing
			if orderSignalPrice > 0 {
				orderPriceSource = store.SignalPriceExact
			}
			orderLabel, orderKind := orderReportSignalAttribution(ev.Remark, orderSide)
			action, err := db.ApplyOrderReportTx(store.RealOrder{
				OrderID: orderKey, SignalID: orderSignalID, Code: ev.Code,
				Side: orderSide, Status: ev.Status, Price: ev.Price, Qty: ev.Qty,
				CreatedAt: created,
				UserID:    uid, // §W2-10 委托行打归属账号
				// §ORDER-ATTR：四枚信号归因列（此前字面量只有 9 字段，回报补插永远查不到战法名）
				SignalPrice:       orderSignalPrice,
				SignalLabel:       orderLabel,
				SignalKind:        orderKind,
				SignalPriceSource: orderPriceSource,
			})
			if err != nil {
				// §M4：状态腿落库失败绝不再吞错回 ok——500 让网关 outbox 重推（成交腿同口径）。
				log.Printf("[trading] apply order report(signal=%s): %v", orderSignalID, err)
				writeError(w, 500, "apply order report: "+err.Error())
				return
			}
			switch action {
			case store.OrderReportAdvanced:
				if ev.Status == "已报" {
					break
				}
				// 状态有实际推进（非停留在"已报"）：打日志留痕；Reason 是柜台废单/拒单原因（尽力透传）。
				log.Printf("[trading] 委托状态推进 %s: %s (order=%s%s)", ev.SignalID, ev.Status, ev.OrderID,
					func() string {
						if ev.Reason != "" {
							return " 拒因=" + ev.Reason
						}
						return ""
					}())
				// §DAILY_OPSLOG 状态推进是委托生命周期的核心节点（已成/已撤/废单…）
				opslog.Logf("quant", "委托状态推进 %s %s %s qty=%d status=%s order=%s%s",
					orderSignalID, orderSide, ev.Code, ev.Qty, ev.Status, ev.OrderID,
					func() string {
						if ev.Reason != "" {
							return " 拒因=" + ev.Reason
						}
						return ""
					}())
			case store.OrderReportQtyFilled:
				// §ORDER-QTY（2026-12-16）：状态未推进、只补了委托量（如已报→已报重放/已撤终态）。
				// 不是状态推进，不得写"委托状态推进"那行 opslog。
				log.Printf("[trading] §ORDER-QTY 委托量补空 %s: qty=%d status=%s order=%s",
					orderSignalID, ev.Qty, ev.Status, ev.OrderID)
			case store.OrderReportInserted:
				// 本地无单（网侧重放/回报先于下单回填到达）：补插留痕，便于次日取证还原时间线
				log.Printf("[trading] 委托回报本地无单，补插 %s %s status=%s order=%s", orderSignalID, ev.Code, ev.Status, ev.OrderID)
			}
		}
	case "trade":
		// 成交回报应用到实盘账本（建仓/加仓加权/减仓/清仓）+ 写 fills
		// §安全 T3：先归一方向，非预期值直接报错，避免误走卖分支清零持仓。
		tradeSide, sErr := normalizeReportSide(ev.Side)
		if sErr != nil {
			// trade 直接拒收（400）：方向不明绝不能默认按卖处理，否则会静默清零持仓。
			writeError(w, 400, sErr.Error())
			return
		}
		// §SIDE-AUTH-2（2026-09-23 夜间批）方向未获派发行证实的成交：**不入库、不动持仓账**，
		// 只留痕（opslog 审计行 + 计数指标）并回 200 幂等吞掉。为什么不入账：
		// 此刻 side 只是桥/柜台枚举猜测（23/24 vs 1101/1102 vs 48/50 多空间反推，
		// 已两次实锤判反），猜错就是把卖出记成买入——持仓/回款/已实现盈亏三本账当场被污
		// 且事后无从分辨；网关已把同笔证据落「待核对」通道（/settlement 可见），人工核对
		// 后再勘误，两侧各管各账、不算双改（比对既有已入库行的处理路径一字未动）。
		// 为什么回 200 而不是 4xx：4xx 会进网关死信表永久隔离，证据链反而更难凑齐；
		// 留痕行带全部可复核字段，运维据此走人工勘误通道。
		// English: §SIDE-AUTH-2 — a side-unverified fill is journaled (opslog + counter) and
		// NOT booked; the gateway already keeps the 待核对 evidence row. ACK 200 so the durable
		// outbox does not dead-letter the event.
		if ev.SideUnverified {
			metrics.FillsSideUnverified()
			log.Printf("[trading] ⚠ §SIDE-AUTH-2 成交方向未证实（网关未命中派发行），留痕不入账: "+
				"用户=%s code=%s inferred_side=%s qty=%d price=%.2f order=%s trade_id=%s signal=%s",
				uid, ev.Code, tradeSide, ev.Qty, ev.Price, ev.OrderID, ev.TradeID, ev.SignalID)
			opslog.Audit("live_fill_side_unverified", uid, ev.Code,
				fmt.Sprintf("方向未获派发行证实-未入账 side=%q qty=%d price=%.2f order=%s trade_id=%s signal=%s amount=%.2f traded_at=%s",
					tradeSide, ev.Qty, ev.Price, ev.OrderID, ev.TradeID, ev.SignalID, ev.Amount, ev.TradedAt))
			opslog.Logf("quant", "成交方向待核对（§SIDE-AUTH-2，未入本地账）%s %s qty=%d price=%.2f order=%s trade_id=%s——请到网关「待核对」流水人工核对后勘误",
				tradeSide, ev.Code, ev.Qty, ev.Price, ev.OrderID, ev.TradeID)
			writeJSON(w, 200, map[string]string{"ok": "1", "side_unverified": "1"})
			return
		}
		// ApplyRealFill 事务内完成：成交流水插入（signal_id 幂等，重复回报整体回滚）
		// + 持仓更新（买入加权成本 / 卖出按加权成本实现盈亏 / 清仓删行）。
		// §TRADE-LEDGER（2026-11-13）战法归因补链：载体自闭环的成交导出没有 signal_id，
		// 委托备注（remark = <载体版本>-<信号短码>）是唯一归因源。signal_id 缺失且带备注时，
		// 反解短码补 `buy:<码>:<战法>:<日>`（仅买入腿；卖出的退出归因按持仓入场战法，
		// 与 qmtStrategyOf 注释同一语义）。导出原文不改，只在落库前补归因。
		fillSignalID := ev.SignalID
		// §REPORT-STAMP（2026-11-19）：成交导出的 traded_at 同样只有时分秒（现网 fills 表 45 行
		// 形如 `10:01:51`）。它不只是显示问题：日报盈亏、当日成交读面、`tradeDayOfTradedAt`
		// 反解战法归因的日期全部吃这个前缀 ⇒ 当日成交整天读不到。先归一，再落库与归因。
		// §REPORT-STAMP（2026-12-16）：成交腿同样在 ApplyRealFill 之前拒收未来戳——一笔昨日
		// 成交被当成今日成交入账会直接改持仓/成本/已实现盈亏三本账；永久丢弃 + 回 2xx。
		tradedAt, ok := reportStampStrict(ev.TradedAt, ev.At, cntime.Now())
		if !ok {
			metrics.ReportStaleRowsSkipped()
			opslog.Logf("quant", "§REPORT-STAMP 未来戳拒收(成交) code=%s side=%s qty=%d order=%s trade_id=%s raw=%q at=%q",
				ev.Code, tradeSide, ev.Qty, ev.OrderID, ev.TradeID, ev.TradedAt, ev.At)
			writeJSON(w, 200, map[string]string{"ok": "1", "skipped": "stale_row"})
			return
		}
		// §SIGNAL-ATTRIBUTION：做 T 的五枚短码单独走一条归因——它们既不是 buy 也不是
		// 战略 sell，硬塞进 buy: 会把"做 T 买入"记成"战法加仓"（目标仓位模型会把 T 腿
		// 当战略建仓剔不出去）。这里落 t0:<码>:<方向>:<日>:0，方向按"首腿"口径。
		fillKind := ""
		if fillSignalID == "" && strings.TrimSpace(ev.Remark) != "" {
			if short := carrierRemarkShortCode(ev.Remark); short != "" {
				if dir, ok := carrierTShortDir(short); ok {
					fillSignalID = book.KeyForDay(book.NsT0, ev.Code, dir,
						tradeDayOfTradedAt(tradedAt), 0)
					fillKind = store.SignalKindOf(fillSignalID)
				}
			}
		}
		if fillSignalID == "" && strings.TrimSpace(ev.Remark) != "" {
			if strat := carrierRemarkStrategy(ev.Remark); strat != "" && tradeSide == "买入" {
				fillSignalID = book.KeyForDay(book.NsBuy, ev.Code, strat,
					tradeDayOfTradedAt(tradedAt), 0)
			}
		}
		// §TP-LADDER-20261124 卖出成交补归因：载体卖出原来**恒为空 signal_id**
		// （上面那条补链只认买入）⇒ 云端无从证明"这只票的另一半今天已经卖过"，
		// 载体重启后阶梯退回 Stage 0，会把剩下的那一半再卖一次。TP（卖半）/TT（清剩余）
		// 在这里补成 `sell:<码>:<tp|tt>:<日>`。只补 fills、不碰 orders（orders 有
		// UNIQUE(user_id,signal_id)，且历史上已按买意向占位）；认不出短码就不补——
		// 假归因比空归因更贵（会凭空造出一次没发生过的止盈，直接改阶梯阶段）。
		if fillSignalID == "" && tradeSide == "卖出" && strings.TrimSpace(ev.Remark) != "" {
			if short := carrierRemarkShortCode(ev.Remark); short != "" {
				fillSignalID = carrierSellFillSignalID(ev.Code, carrierTPLegOfShort(short), tradedAt)
			}
		}
		fillSource := ""
		if ev.SignalPrice > 0 {
			fillSource = store.SignalPriceExact
		}
		// §SIGNAL-PRICE-DERIVE（2026-12-03）：载体自闭环成交**没有 orders 行**，四列在
		// ApplyRealFill 里恒空。这里在落库之前补齐：委托行有价则以委托行为准（真值），
		// 否则按当日烘焙线反推（止损/减仓/止盈/清剩余）、当日决策价（买入/战法卖出）、
		// T 账本开腿价（做 T）；都取不到就 0 + missing。**绝不用成交价/现价顶替**。
		sigPrice, sigSource, sigLabel, sigKind := ev.SignalPrice, fillSource, "", fillKind
		if ev.SignalPrice <= 0 {
			sigPrice, sigSource, sigLabel, sigKind = s.fillSignalAttribution(db, uid, ev.OrderID, ev.Code, fillSignalID, tradedAt)
		}
		if err := db.ApplyRealFill(store.RealFill{
			OrderID: ev.OrderID, Code: ev.Code, Side: tradeSide, Price: ev.Price,
			Qty: ev.Qty, Amount: ev.Amount, TradedAt: tradedAt, SignalID: fillSignalID,
			// §M4（2026-09-22 PM 批）两条腿接进账本：name 回填建仓持仓（R8 回填路径一直在等它，
			// 但信封没 tag 所以恒空），trade_id 成交判重精确锚（同委托同秒同价同量的两笔真实
			// 部成不再被复合键误判为重放）。
			// English: §M4 — carry the two legs the old envelope dropped: name feeds the position
			// backfill path, trade_id gives fills an exact replay anchor.
			Name: ev.Name, TradeID: ev.TradeID,
			// §SIGNAL-ATTRIBUTION：腿身份 + 展示标签；做 T 显式 kind（其余腿由 ApplyRealFill 反解）。
			SignalKind: sigKind, SignalLabel: sigLabel, SignalRemark: ev.Remark,
			// 载体回传的精确价优先（probe 通过后才有）；没有就走上面的推导/委托行继承。
			SignalPrice: sigPrice, SignalPriceSource: sigSource,
			UserID: uid, // §W2-10 成交流水打归属账号（幂等键冲突时整体回滚，持仓不重复累加）
			// §P2-FEE 20260918：成交费用腿透传入本地 fills（网关回报缺省时为 0，与旧口径一致）。
			Fee: ev.Fee, StampTax: ev.StampTax,
		}); err != nil {
			writeError(w, 500, "apply fill: "+err.Error())
			return
		}
		log.Printf("[trading] 成交回报 %s %s qty=%d price=%.2f trade_id=%s", ev.Side, ev.Code, ev.Qty, ev.Price, ev.TradeID)
		// §DAILY_OPSLOG 成交是每日核心记录的第一等事件（信号归因一并落档）
		opslog.Logf("quant", "成交 %s %s qty=%d price=%.2f 金额=%.2f signal=%s order=%s",
			tradeSide, ev.Code, ev.Qty, ev.Price, ev.Amount, ev.SignalID, ev.OrderID)
	case "disconnect":
		// 断线回报 → 熔断暂停下单并告警
		if ctrl != nil {
			// 直接置熔断（回报即事实，不等心跳超时）
			ctrl.SetTripped("网关断线回报（disconnect）")
		}
		log.Printf("[trading] 网关断线回报，实盘下单已熔断")
		opslog.Logf("quant", "网关断线回报，已熔断暂停全部下单")
	case "account":
		// 账户资产回报（可用资金等）：归属账号同 positions，一律以网关 token 解析出的 uid 为准（§安全 T1）。
		owner := uid
		if len(ev.Asset) == 0 {
			writeError(w, 400, "empty account asset")
			return
		}
		// §ZERO-FRAME（2026-11-20 现网实录）：全 0 的资产帧不是读数。
		//
		// 现场：`账户资产上报 … 可用=0.00 冻结=0.00 总值=0.00 市值=0.00` 每 ~30 分钟出现一次，
		// 每次都通过 qmtReportFreshness（synced=true、data_ts=当日），于是把 48,565.54 的可用资金
		// 覆盖成 0；前端 10s 轮询必然撞上 ⇒ 页面上就是「可用资金 ¥0.00」。
		// 成因在载体侧：`periodic_reconcile` 每 60s 把 `broker.query_asset()` 原样上报并把 synced
		// 写死 True，而 QMT 会话重载/未同步时 query_stock_asset 返回全 0 的 XtAsset。
		//
		// 判据只问一件事：「这帧能不能当读数」。与已知账本矛盾（已有正数资金或仍有持仓）⇒ 弃权，
		// 不落库、不刷新 updated_at，保留上一帧直到 30 分钟窗自然过期（过期后如实报「读数未知」，
		// 绝不用旧余额冒充今天的可用资金）。本来就是空账 ⇒ 接受，那是真 0。
		// English: an all-zero asset frame that contradicts the known book is treated as "no reading"
		// (skipped, updated_at untouched) instead of overwriting a good balance with 0.
		if assetFrameAllZero(ev.Asset) && s.accountFrameContradicts(db, owner) {
			log.Printf("[trading] ⚠ account 全 0 帧与已知账本矛盾(用户=%s)，判弃权不落库（载体查询未同步的占位读数）", owner)
			opslog.DayOnce("account-zero-frame:"+owner, func() {
				opslog.Logf("quant", "账户资产全 0 帧（查询未同步的占位读数）用户=%s，本次不落库；保留上一帧直至 30 分钟窗过期", owner)
			})
			writeJSON(w, 200, map[string]interface{}{"ok": true, "skipped": "zero_frame"})
			return
		}
		// §DYN-SIZE-v3 §8.7：未同步/停滞的资产快照不得刷新 updated_at——否则资金口径会被
		// 伪造成“新鲜”，动态预算会拿过期资金自动开仓。跳过即让 AvailableCash 自然过期 fail-close。
		// English: unsynced/stale asset snapshots must not refresh updated_at, otherwise the dynamic
		// budget would treat stale cash as fresh; skipping lets AvailableCash expire (fail-closed).
		fresh, dataTS := qmtReportFreshness(ev, cntime.Now())
		if !fresh {
			log.Printf("[trading] ⚠ account 快照不可信(用户=%s synced=%v data_ts=%s)，不刷新资产时间", owner, ev.Synced, ev.DataTS)
			opslog.DayOnce("account-unsynced:"+owner, func() {
				opslog.Logf("quant", "账户资产快照未同步/停滞 用户=%s synced=%v data_ts=%s，本次不落库",
					owner, ev.Synced, ev.DataTS)
			})
			writeJSON(w, 200, map[string]interface{}{"ok": true, "skipped": "unsynced"})
			return
		}
		updatedAt := dataTS.Format("2006-01-02 15:04:05")
		if err := db.UpsertRealAccount(store.RealAccount{
			UserID:        owner,
			AvailableCash: ev.Asset["cash"],
			FrozenCash:    ev.Asset["frozen_cash"],
			TotalAsset:    ev.Asset["total_asset"],
			MarketValue:   ev.Asset["market_value"],
			UpdatedAt:     updatedAt,
		}); err != nil {
			writeError(w, 500, "upsert account: "+err.Error())
			return
		}
		log.Printf("[trading] 账户资产上报(用户=%s): 可用=%.2f 冻结=%.2f 总值=%.2f 市值=%.2f",
			owner, ev.Asset["cash"], ev.Asset["frozen_cash"], ev.Asset["total_asset"], ev.Asset["market_value"])
		// §MANUAL-BOOK-UNIFY（2026-11-06 裁决 5）：柜台资金真的落库了 ⇒ 手动账打接管指针。
		// 资金维与持仓维各自独立报数，所以两条成功分支都要打（只打一条会出现"资金已接管、持仓还在用旧手动账"）。
		markManualTakenOver(db, owner, "account_report")
		// §DAILY_OPSLOG 每日至首次资产上报=开盘快照（每分钟全记会淹没核心记录）
		opslog.DayOnce("asset:"+owner, func() {
			opslog.Logf("quant", "开盘资产快照 用户=%s 可用=%.2f 冻结=%.2f 总值=%.2f 市值=%.2f",
				owner, ev.Asset["cash"], ev.Asset["frozen_cash"], ev.Asset["total_asset"], ev.Asset["market_value"])
		})
	case "heartbeat":
		// §ROBUST 上行心跳：last_report_at 已在 switch 前统一刷新——它就是心跳的全部意义
		// （无交易时段证明 广州→首尔 回程连通），无任何账本副作用。
		// §BOX-HEARTBEAT：顺带落一份进程/策略日志读数（只读观测文件，见 box_heartbeat.go）。
		s.recordBoxHeartbeat(uid, ev, cntime.Now())
	case "broker":
		// §QMT-DUAL 通道切换事件（xt↔queued）：仅观察用，不动账本。旧实现没有本 case
		// 导致 outbox 里的切换回报反复 400 重推刷屏（2026-09-11 生产实录）。
		log.Printf("[trading] 网关节点通道切换事件: %s -> %s at=%s", ev.From, ev.Broker, ev.At)
	case "carrier_shadow":
		// §HUANGTAI §3.6（owner 裁决 #7）：没有分配过盒子 key 的账号不回传影子判定。
		// 返回 200 + discarded（不是 400）：盒子重试风暴比"少收一批观测"更贵，
		// 而这条腿本来就是观测面（丢了不影响账本）。判据与扇出/烘焙同源。
		if !s.boxKeyAllocated(uid) {
			log.Printf("[server] CARRIER_REPORT_NO_KEY uid=%s type=carrier_shadow dropped", uid)
			writeJSON(w, 200, map[string]interface{}{"ok": true, "discarded": 1, "reason": "no_box_key"})
			return
		}
		// §CARRIER-SHADOW（2026-11-05 载体影子对照批）：载体 shadow 档的判定上行，只落观测表。
		// 四条边界都写在 ingestCarrierShadow（同包 carrier_shadow_ingest.go），这里只挂接线：
		// 归属 uid 由**那把钥匙**反查（§安全 T1，与 positions/account 同一口径，回报体自报的
		// user_id 一律不信）；空批次整条拒收（上行侧本来就不该发——missing≠empty 的两侧锁）；
		// **不碰 ctrl、不碰持仓/委托/资金、不推熔断**（§OBS-GUARD：观测腿不许有钱的动作）。
		// English: §CARRIER-SHADOW ingest — key-derived attribution, empty batch refused,
		// no controller / no book / no breaker touched (observation leg).
		s.ingestCarrierShadow(w, db, uid, ev, cntime.Now())
		return
	case "holdings_watch":
		// §HUANGTAI P4（2026-12-07）：持仓观测证据。与 carrier_shadow 同一把盒子 key 判据，
		// 未分配 key 的账号 200+discarded（不 400，避免盒子重试风暴）。
		if !s.boxKeyAllocated(uid) {
			log.Printf("[server] CARRIER_REPORT_NO_KEY uid=%s type=holdings_watch dropped", uid)
			writeJSON(w, 200, map[string]interface{}{"ok": true, "discarded": 1, "reason": "no_box_key"})
			return
		}
		// 只落 holding_watch_ticks 一张观测表，按 (user_id, code, ts) 幂等；
		// 不读仓、不下单、不触发任何熔断（§OBS-GUARD）。
		if ev.Code == "" || ev.Ts == "" {
			writeError(w, 400, "holdings_watch requires code and ts")
			return
		}
		written, err := db.InsertHoldingWatchTick(uid, store.HoldingWatchTick{
			Code: ev.Code, Ts: ev.Ts, Last: ev.Last, Vwap: ev.Vwap,
			DayHigh: ev.DayHigh, DayLow: ev.DayLow, Cost: ev.Cost,
			LineTP: ev.LineTP, LineSL: ev.LineSL, Qty: ev.Qty,
			ConfirmState: ev.ConfirmState, PriceSource: ev.PriceSource,
		})
		if err != nil {
			writeError(w, 500, "holdings_watch store: "+err.Error())
			return
		}
		writeJSON(w, 200, map[string]interface{}{"ok": true, "written": written})
		return
	case "sell_obs_snapshot":
		// §SELL-OBS-HOTRELOAD（2026-12-18）：同日卖出观察窗快照只落观测文件。
		// 与 carrier_shadow/holdings_watch 同一把盒子 key 判据；未分配 key 返回
		// 200 discarded（不 400，避免盒子重试风暴）。每条出口显式 return，
		// 绝不落入下方 SSE 广播。
		if !s.boxKeyAllocated(uid) {
			log.Printf("[server] CARRIER_REPORT_NO_KEY uid=%s type=sell_obs_snapshot dropped", uid)
			writeJSON(w, 200, map[string]interface{}{"ok": true, "discarded": 1, "reason": "no_box_key"})
			return
		}
		if s.cacheDir == "" || uid == "" || filepath.Base(uid) != uid {
			writeError(w, 500, "sell_obs_snapshot account dir unavailable")
			return
		}
		saved, reason, err := saveSellObsSnapshot(s.cacheDir, uid, ev, cntime.Now())
		if err != nil {
			log.Printf("[server] sell_obs_snapshot store failed uid=%s: %v", uid, err)
			writeError(w, 500, "sell_obs_snapshot store")
			return
		}
		if !saved {
			writeJSON(w, 200, map[string]interface{}{"ok": true, "discarded": 1, "reason": reason})
			return
		}
		writeJSON(w, 200, map[string]interface{}{"ok": true, "saved": 1})
		return
	case "diagnostic":
		// §C3（2026-11-13）：上行观测诊断——uplink 本轮哪些读数类为什么一个事件都没发
		// （file_not_found / parse_fail / fund_account_mismatch…）。只留痕（日志 + opslog），
		// 不落库、不动账本、不推熔断。没有本 case 时该事件会进 default 400 → outbox 死信，
		// 诊断链自己先断（与 broker 事件 2026-09-11 的教训同形）。
		for _, sk := range ev.Skips {
			log.Printf("[trading] 上行诊断(用户=%s): kind=%v reason=%v at=%v",
				uid, sk["kind"], sk["reason"], sk["at"])
		}
		// §SELL-EXIT W8：can_use_zero 的跳过计数喂告警第 30 条（其它 reason 不计数）。
		recordFrozenQtySkips(ev.Skips)
		opslog.DayOnce("diagnostic:"+uid, func() {
			opslog.Logf("quant", "上行诊断事件 用户=%s 跳过类别数=%d（明细见应用日志）", uid, len(ev.Skips))
		})
	default:
		writeError(w, 400, "unknown report type")
		return
	}

	// SSE 推前端：无论事件类型，统一以 qmt_report 事件向归属账号定向广播摘要
	// （前端实盘页据此即时刷新；完整明细以 DB/各专用事件为准）。
	// §M13（2026-09-22 修复批）载荷补 tripped：Positions.jsx 用 `!!msg.tripped` 直接覆盖熔断位，
	// 而旧载荷**根本没有 tripped 字段** → 任意一笔成交/委托回报都会把「熔断中」徽标瞬清成
	// 「正常」，要等同账号下一次 loadReal（一个 RTT）才纠回来。资金拦截本身没失守
	// （下单口有权威闸），坏的是呈现层——所以后端必须把权威熔断状态随广播带出去。
	// 只读语义：ctrl.Tripped() 是 RLock 读，不改变任何熔断状态；无控制器（未启用实盘）时为 false，
	// 与 REST 侧 ctrlTripped 的口径完全一致。event/at 两个键保留既有形状（type 已是 event 值、
	// time 仍是 HH:MM:SS），此处只增字段、不改名不删字段，前端旧消费者零影响。
	// English: §M13 — the qmt_report payload now carries the authoritative breaker state (read-only)
	// so the frontend badge can't be silently cleared by an unrelated report; fields are additive only.
	// §UPDLINK（2026-09-22 H-4）：这里用**有界广播**（2s 预算）。账本已经落库、前端刷新只是
	// 尽力而为（轮询/REST 兜底在位），而 2026-09-22 的生产实录证明无界等待会把整条上行入口
	// 陪葬：SSE 广播锁被一次 double-close panic 永久占住后，每个回报 POST 都堵在 BroadcastTo 上，
	// positions/account 冻结 1h45m、资金闸拿着上午的碎钱值把当日买入全拦。宁可丢推送不丢账。
	if s.sse != nil {
		s.sse.BroadcastToWithin(uid, map[string]interface{}{
			"type":    "qmt_report",
			"event":   ev.Type,
			"code":    ev.Code,
			"side":    ev.Side,
			"price":   ev.Price,
			"qty":     ev.Qty,
			"time":    time.Now().Format("15:04:05"),
			"at":      time.Now().Format(time.RFC3339),
			"tripped": ctrl != nil && ctrl.Tripped(),
		}, 2*time.Second)
	}
	// 回报受理成功，返回 ok 让网关 outbox 标记完成（否则会重推）。
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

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

// handleQMTState 返回网关互通健康快照（GET /api/qmt/state）。
// 下行=首尔探测广州网关（时延/最近探测），上行=网关回报到首尔的新鲜度；含熔断详情。
// English: returns the connectivity snapshot (downlink probe latency/state, uplink report
// freshness, breaker details) for the dashboard system row and the quant page.
func (s *Server) handleQMTState(w http.ResponseWriter, r *http.Request) {
	uid := userIDFor(r)
	// §EXT-BRAIN-UP：leg_status 以**纯增量**并进本响应——两分支既有键值一字不动，
	// 只多一枚 leg_status 键（无读数为 null）。superset 锁见 leg_status_test.go。
	// §CARRIER-UPDATE：同姿势再并一枚 carrier（载体清单的期望版/请求态/最近回执），
	// 读不到时期望段一律空串 + request_state="unknown"，**绝不折成"已是最新"**。
	leg := s.readLegStatus(uid)
	carrier := s.carrierStateReadout(uid)
	// §CARRIER-SHADOW：第三枚纯增量读数（载体 shadow 判定 vs 引擎的按日对照，?shadow_days=N 控窗口）。
	// 只读三张表、不参与任何判定；读不出时 Known=false + 原因，前端只能显示"读数未知"
	// （绝不把"读不出"渲染成"今天没有影子决策"——那是 missing 折成 empty 的老形状）。
	shadow := s.carrierShadowReadout(uid, parseCarrierShadowDays(r), cntime.Now())
	// §BOX-HEARTBEAT：第四枚纯增量观测（进程三态/策略日志新鲜度），读不到即 known=false。
	heartbeat := s.boxHeartbeatReadout(uid, cntime.Now())
	// §POSITION-LAYER A4-5：第五枚纯增量（**只给平台运营者**）——账号花名册。
	// 非运营者拿到 nil：空表会被前端读成"一个账号都没有"，nil 才会走"没有这块读数"。
	// 无新路由（复用本端点）⇒ §115 五组派生计数与 §144 严格路由计数一个都不动。
	var roster []carrierAccountRow
	if s.isPlatformAdmin(r) {
		roster = s.carrierAccountsReadout(cntime.Now())
	}
	ctrl := s.qmtCtrlFor(uid)
	if ctrl == nil {
		// 未接入实盘：保留旧字段形状，前端据此隐藏实盘区块。
		writeJSON(w, 200, map[string]interface{}{
			"enabled": false, "mode": "manual", "tripped": false, "gateway_url": "",
			"leg_status":       leg,
			"carrier":          carrier,
			"carrier_shadow":   shadow,
			"box_heartbeat":    heartbeat,
			"carrier_accounts": roster,
		})
		return
	}
	// 已接入：直接透出控制器健康快照（下行探测/上行回报新鲜度/熔断详情/资金等），附腿状态。
	writeJSON(w, 200, qmtStateWithLeg{StateSnapshot: ctrl.Snapshot(), LegStatus: leg,
		Carrier: carrier, CarrierShadow: shadow, BoxHeartbeat: heartbeat,
		CarrierAccounts: roster})
}

// handleQMTOrders 处理 GET /api/qmt/orders（admin）：当日实盘委托列表。
// §U-2（2026-09-14 像素级 UAT）：撤单端点 /api/qmt/cancel/{order_id} 一直存在但前端零入口——
// 根因是列表缺口：前端拿不到 order_id 就无从挂"撤单"按钮。本端点把 live.db orders 行
// 按北京时间当日过滤返回（created_at 前缀 yyyy-MM-dd），终态/在途由前端按 status 呈现，
// 仅 已报/部成（含部成待撤等未终结态）允许撤单。遗留全局行（user_id=<空串>）沿用
// RealOrdersForUser 的可见性口径，不额外收权。
// English: §U-2 — today's live-book orders for the admin UI. The cancel endpoint existed with no
// frontend entry precisely because the list carried no order ids to anchor the button; this
// returns same-day rows (Beijing-time prefix filter) so the UI can render per-order cancel
// actions on non-terminal statuses.
func (s *Server) handleQMTOrders(w http.ResponseWriter, r *http.Request) {
	db := s.realDB()
	if db == nil {
		writeError(w, http.StatusServiceUnavailable, "real book not available")
		return
	}
	orders, err := db.RealOrdersForUser(userIDFor(r))
	if err != nil {
		writeError(w, 500, "list orders: "+err.Error())
		return
	}
	today := cntime.In(time.Now()).Format("2006-01-02") // 北京时间当日（created_at 以北京时间落库）
	out := make([]store.RealOrder, 0, len(orders))
	for _, o := range orders {
		// 按当日前缀过滤：created_at 形如 "2026-09-17 09:31:00"，前缀匹配即当日委托。
		if strings.HasPrefix(o.CreatedAt, today) {
			// §ORDER-ATTR（2026-12-16）：读面派生战法标签——sys（云端派发）行的 signal_label
			// 历史为空，不补的话委托卡战法列只有载体单看得到。ext: 行不猜、不伪造，
			// 其标签仍只来自备注反解（写面 orderReportSignalAttribution）。
			// 必须在 recognize 早退之前，否则识别开关关闭的账号看不到该列。
			if strings.TrimSpace(o.SignalLabel) == "" && !strings.HasPrefix(o.SignalID, "ext:") {
				if k := store.SignalKindOf(o.SignalID); k != store.SignalKindManual {
					strat := store.StrategyOfSignalID(o.SignalID)
					if strat == "manual" { // t0:/sell: 解析不出战法；传 "manual" 会拼出 "manual·做T买入腿"
						strat = ""
					}
					o.SignalLabel = fillSignalLabel(strat, store.SignalLegName(k))
				}
			}
			out = append(out, o)
		}
	}
	// §PAGING-DEFAULT（2026-11-01）：与 /api/alerts 同款缺陷——缺省 size=0 让分页等于没有。
	// 委托列表按当日过滤后仍可能上千行（高频策略 + 撤单重发），缺省改 50；上限仍 500。
	// English: same defect as /api/alerts — default 0 meant "no paging at all"; now defaults to 50.
	page, size := parsePageParams(r, 50, 500)
	total := len(out)
	start, end, _ := pageBounds(total, page, size)
	if size > 0 {
		out = out[start:end]
	}
	setPaginationHeaders(w, total, page, size)

	// §SUBSCRIPTION（2026-11-01 裁决 7 + 本批「要开关」）：申购行**要能看见，不许隐藏**，
	// 所以这里只做标注、不做过滤——隐藏形状一律不许复活（门禁有负锁盯着 continue 掉申购行的写法）。
	// 开关关闭时响应体与今天**逐字节一致**（不追加任何字段），这是"关≠新行为"的可验证边界；
	// 同时留一条 would-label 观测（追加裁决 15：关≠不存在），它还是段表校准（裁决 9）的取证源之一。
	//
	// 标注走 handler 层派生而不是给 orders 表加列：分类是 (code, qty, price) 的纯函数（同段那一半
	// 才查上市状态），落列会留下"行里写的语义与判据不同步"的第二本账，还要动 live.db DDL 与列清单。
	// English: label, never hide. Switch-off output is byte-identical to today's; classification is
	// derived at read time instead of persisted to avoid a second source of truth.
	uid := userIDFor(r)
	recognize := false
	if q := s.cfg.GetQMTConfigFor(uid); q != nil {
		recognize = q.SubscriptionRecognize
	}
	var src trading.ListingSource
	if recognize {
		src = s.subscriptionSource()
	}
	labeled := make([]qmtOrderView, 0, len(out))
	wouldLabel := 0
	for _, o := range out {
		isSub, reason := trading.ClassifySubscription(o.Code, o.Qty, o.Price, src)
		if !recognize {
			if isSub {
				wouldLabel++
			}
			continue
		}
		labeled = append(labeled, qmtOrderView{RealOrder: o, Subscription: isSub, SubscriptionReason: reason})
	}
	if !recognize {
		if wouldLabel > 0 {
			logSubscriptionWouldLabel(wouldLabel, out)
		}
		writeJSON(w, 200, out)
		return
	}
	writeJSON(w, 200, labeled)
}

// qmtOrderView §SUBSCRIPTION 委托列表的响应视图：内嵌 store.RealOrder 让既有字段逐字节不变，
// 只在其上追加两个标注字段。绝不给 store.RealOrder 加瞬态字段——那张结构体与读取列清单
// （realOrderSelectColumns + TestRealOrderReadRoundTripAllFields）是一一对应的，混进非持久字段
// 会把那条全字段回读锁判红。
type qmtOrderView struct {
	store.RealOrder
	Subscription       bool   `json:"subscription"`                  // 该行是否申购类（true 也只是标注，不是过滤条件）
	SubscriptionReason string `json:"subscription_reason,omitempty"` // 判定依据：only-segment / unlisted
}

// subWouldLabelLoggedAt 是"开关关着时的标注样本"日志节流位（60s 一条）。
// 单进程一份即可：委托列表读面本来就同一个 server 实例，跨实例竞争最多多打一条，不构成噪声形态。
var subWouldLabelLoggedAt atomic.Int64

// logSubscriptionWouldLabel 追加裁决 15 的 L2 留痕：识别逻辑关着也在跑，记"本来会标注几行、
// 都是什么代码与状态"。这些样本正是段表校准的取证通道（不依赖 bridge_report.jsonl 那个约 50 分钟的
// 5MB 轮转窗口）。只打代码与计数，**绝不打账户号/委托金额明细**，且 60s 节流、样本最多 5 个。
func logSubscriptionWouldLabel(n int, rows []store.RealOrder) {
	now := time.Now().Unix()
	prev := subWouldLabelLoggedAt.Swap(now)
	if now-prev < 60 {
		return
	}
	samples := make([]string, 0, 5)
	for _, o := range rows {
		if isSub, _ := trading.ClassifySubscription(o.Code, o.Qty, o.Price, nil); isSub {
			samples = append(samples, o.Code)
			if len(samples) >= 5 {
				break
			}
		}
	}
	log.Printf("[qmt] §SUBSCRIPTION 识别开关未启用，本应标注的申购行 n=%d samples=%s（计数继续累加，日志 60s 一条）",
		n, strings.Join(samples, ","))
}

// handleQMTHalt §R4-1 kill-switch 端点（POST /api/qmt/halt，admin 权限）：
//   - 请求体 {"halted": true}：置位人工紧急停止——立即拒绝一切新下单（auto/manual 双路径），
//     并同步撤销本地账本全部"已报"未成交委托（HaltAll），SSE 告警广播；
//   - {"halted": false}：解除停止，恢复正常下单（熔断仍按健康探测独立生效）。
//
// 持久化走 per-user QMT 配置（SetQMTConfigFor），跨重启保留。
// English: §R4-1 kill-switch endpoint (admin) — halted=true rejects every new order and cancels
// all unfilled tickets immediately (HaltAll) with an SSE alert; halted=false releases the stop.
// Persisted per-user, survives restarts.
func (s *Server) handleQMTHalt(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Halted *bool `json:"halted"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Halted == nil {
		writeError(w, 400, "invalid request body: 需要 {\"halted\": true|false}")
		return
	}
	uid := userIDFor(r) // kill-switch 作用于当前登录账号（admin 权限中间件已保证）
	// §0929CFG-HIST：halted 的持久化落点是账号级配置文档（与 /api/config/qmt 同一本账），
	// 这条专用通道此前没有写前快照——紧急停止恰恰是最需要"改前是什么、谁改的"证据的一笔。
	trace := s.snapshotConfigWrite(uid, uid, "qmt")
	cfg := *(s.cfg.GetQMTConfigFor(uid)) // 值拷贝：基于当前配置做单字段覆盖，避免读到一半被并发改写
	cfg.Halted = *req.Halted             // 本次只翻转 halted 字段，其余保持原值
	// §0926E2E-W1B：kill-switch 状态必须先确认落盘再执行——持久化失败即回 500 且不翻转
	// 运行时（否则出现"内存已熔断、磁盘没记，重启后自动恢复下单"的危险半态）。
	if err := s.cfg.SetQMTConfigFor(uid, &cfg); err != nil {
		log.Printf("[qmt] kill-switch 持久化失败 uid=%s: %v", uid, err)
		writeError(w, 500, "熔断状态保存失败（未落盘，本次停止/解除未执行）: "+err.Error())
		return
	}
	trace.audit(s) // 落盘成功才记"已变更"，字段级 diff 里能看到 halted 旧→新
	// 立即执行 kill-switch：绕过 §QMT-PENDING 开关队列（见 applyKillSwitchNow 注释），
	// 返回本次同步撤销的在途未成交委托笔数与撤单失败明细（§0925EVE-A2）。
	cancelled, failed := s.applyKillSwitchNow(uid, &cfg, "endpoint")
	// §0925EVE-A2：部分撤单失败不是请求失败——HTTP 仍 200，但失败明细必须随响应可见
	// （failed 数组恒非 nil，全成功时是 []）。操作者按下"停止交易"后若只看到成功计数，
	// 就等于系统宣称"停止已彻底执行"，而实际上还有单挂在网关——正是本仓要消灭的「降级报成功」。
	// English: §0925EVE-A2 — partial cancel failure is not a request failure (still 200), but the
	// per-order failure list rides along and is always an array, never null.
	writeJSON(w, 200, map[string]interface{}{"ok": "1", "halted": *req.Halted, "cancelled": cancelled, "failed": failed})
}

// applyKillSwitchNow §U-3（2026-09-14 像素级 UAT）：kill-switch 置位/解除的"立即生效"公共执行体，
// 供 POST /api/qmt/halt 专用端点与 POST /api/config/qmt 携带 halted 字段两条路径共用。
// 背景：普通配置变更走 §QMT-PENDING 开关队列（交易时段由 scoreCycle 消费），休市时保存的
// halted 会滞留到次日开盘才生效——与 fail-stop 语义冲突（UAT 实录：盘后 config 路径置 halted
// 等待 6s 仍可下单）。kill-switch 属紧急停止，必须绕过队列直接 ctrl.UpdateConfig 同步，
// 置位时同步 HaltAll 撤销在途未成交委托、SSE 广播、opslog 审计留痕（来源 source 区分端点）。
// 返回值：本次同步撤销的委托笔数 + 撤单失败明细（§0925EVE-A2 新增第二返回值；解除/无控制器时
// 失败明细恒为空数组非 nil，保证 JSON 序列化出 []，前端无需判 null）。
// English: §U-3 — shared immediate-effect body for the kill switch, used by both the dedicated
// /api/qmt/halt endpoint and a halted field carried by /api/config/qmt. Normal config edits ride
// the session-queued hot-sync (so an off-hours halted save would only bite at next open — a
// fail-stop violation caught in UAT); the kill switch bypasses the queue via ctrl.UpdateConfig,
// runs HaltAll on engagement, broadcasts SSE and writes the audit trail. Returns the cancelled
// count plus the §0925EVE-A2 per-order failure list (always non-nil).
func (s *Server) applyKillSwitchNow(uid string, cfg *config.QMTConfig, source string) (int, []trading.HaltAllFailure) {
	cancelled := 0
	// 预置空切片：HaltAll 未跑（解除/无控制器）时响应里的 failed 也必须是 []而不是 null
	failed := make([]trading.HaltAllFailure, 0)
	ctrl := s.qmtCtrlFor(uid)
	if ctrl != nil {
		ctrl.UpdateConfig(*cfg)
		if cfg.Halted {
			res := ctrl.HaltAll()
			cancelled, failed = res.Cancelled, res.Failed
		}
	}
	// §0925EVE-A2：日志同样带上失败数——log 留痕与响应回传是两条腿，缺一条就会复盘时查不到当时撤没撤干净
	log.Printf("[trading] ⚠️ kill-switch %s (用户=%s 来源=%s): 同步撤销未成交委托 %d 笔，撤单失败 %d 笔",
		map[bool]string{true: "置位——紧急停止一切下单", false: "解除"}[cfg.Halted], uid, source, cancelled, len(failed))
	// §DAILY_OPSLOG kill-switch 属最高优先级留档事件
	opslog.Logf("quant", "kill-switch %s 用户=%s 来源=%s 撤销未成交委托=%d 撤单失败=%d",
		map[bool]string{true: "置位(紧急停止)", false: "解除"}[cfg.Halted], uid, source, cancelled, len(failed))
	// §WS-F C1 审计：kill-switch 翻转留痕（来源区分专用端点/配置保存）
	result := "clear"
	if cfg.Halted {
		result = "set"
	}
	opslog.Audit("kill_switch", uid, "qmt:"+source, result)
	if s.sse != nil {
		// §0925EVE-A2：SSE 同样带 failed 明细，全局 Toast（web/src/utils.js sseOpsAlert）即时可见
		s.sse.BroadcastTo(uid, map[string]interface{}{
			"type":      "qmt_halt",
			"halted":    cfg.Halted,
			"cancelled": cancelled,
			"failed":    failed,
			"time":      time.Now().Format("15:04:05"),
		})
	}
	return cancelled, failed
}

// handleQMTSettle §WS-B 交割单三方对账端点（POST /api/qmt/settle，admin 权限）：
// 请求体 {"day":"2026-09-08","mode":"report_only|sync_fills"}（day 缺省今天）。
// 调用 Controller.SettleDay 拉券商交割单 ↔ 本地账本三方比对，差异落 settlement_diff + 告警。
// English: §WS-B settlement endpoint (admin) — triggers a three-way reconciliation for a day,
// persisting diffs to settlement_diff and alerting on discrepancies.
func (s *Server) handleQMTSettle(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Day  string `json:"day"`
		Mode string `json:"mode"`
	}
	// §0926E2E-W1D：settle 同形态收口——畸形 JSON 不再被吞成零值继续改判对账，400 中止。
	if err := decodeOptJSON(r, &req); err != nil {
		writeError(w, 400, "invalid request body: "+err.Error())
		return
	}
	if req.Day == "" {
		req.Day = cntime.In(time.Now()).Format("2006-01-02")
	}
	if req.Mode == "" {
		req.Mode = trading.SettleModeReportOnly
	}
	ctrl := s.qmtCtrlFor(userIDFor(r))
	if ctrl == nil {
		writeError(w, 503, "real book not available")
		return
	}
	diff, outcome, err := ctrl.SettleDay(req.Day, req.Mode)
	if err != nil {
		opslog.Audit("settle", userIDFor(r), req.Day, "fail: "+err.Error())
		writeError(w, 502, "settle failed: "+err.Error())
		return
	}
	// §P2-E（2026-10-06 修复批 波 5）：手工对账链同样必须把"本轮未验证"说出口。
	// 旧实现在这两条腿上返回 200 + `"diff": null`，点"立即对账"的人看到的是"对完了、没差异"，
	// 而事实是网关没连/执行器不支持——降级报成功（§0925EVE 报告的主题）在这条手工链上的形态。
	// 状态码保持 200（这不是请求失败，是一次有结论的尝试），但结论必须进正文且进审计留痕。
	if !outcome.Verified() {
		opslog.Audit("settle", userIDFor(r), req.Day, "skipped: "+outcome.String())
	}
	// 差异告警（与调度路径一致）
	if diff != nil && (len(diff.MissingInLocal)+len(diff.ExtraInLocal)+len(diff.Mismatch) > 0) {
		s.notifySettleDiff(userIDFor(r), diff)
	}
	// §OPS-MATURITY ④：对账差异联动停单——**唯一联动点**，独立于上面"有行级差异才告警"的判据
	// （现金差可能在行级差异为 0 时单独超阈，subst 的完整判定在函数内部自己做）。缺省只告警，
	// 只有账号显式开 settle_diff_auto_halt 才真正摁住手。返回值回显到响应，前端与运维面据此显示。
	autoHalted, autoCancelled := s.maybeHaltOnSettleDiff(userIDFor(r), diff)
	writeJSON(w, 200, map[string]interface{}{
		"ok": "1", "day": req.Day, "mode": req.Mode,
		// verified=本轮是否真完成了三方比对；outcome=三态原文（verified /
		// skipped-not-verified:gateway_not_connected / skipped-not-verified:executor_unsupported）。
		// 前端与运维面读这两把，不再靠"diff 是不是 null"猜结论。
		"verified": outcome.Verified(),
		"outcome":  outcome.String(),
		"diff":     diff,
		// §OPS-MATURITY ④：本轮是否因对账差异自动停单 + 顺带撤销的在途委托笔数。
		"auto_halted":    autoHalted,
		"auto_cancelled": autoCancelled,
	})
}

// notifySettleDiff §WS-B 对账差异告警（P1 强提醒 + opslog）。
// English: alerts a settlement diff via the notify/opslog channels.
func (s *Server) notifySettleDiff(uid string, diff *store.SettlementDiff) {
	opslog.Logf("quant", "交割单对账差异 用户=%s 日=%s 缺失=%d 多余=%d 不符=%d 费用差=%.2f 现金差=%.2f",
		uid, diff.Day, len(diff.MissingInLocal), len(diff.ExtraInLocal), len(diff.Mismatch), diff.FeeDiff, diff.CashDiff)
	if s.sse != nil {
		s.sse.BroadcastTo(uid, map[string]interface{}{
			"type": "settlement_diff",
			"diff": diff,
			"time": time.Now().Format("15:04:05"),
		})
	}
}

// maybeHaltOnSettleDiff §OPS-MATURITY ④ 对账差异联动停单——**唯一联动点**。
//
// 判据（subst＝实质差异）：行级不符合计（缺失+多余+不符）超过【容忍条数】，或现金差绝对值超过
// 【现金差容忍阈值】。两个容忍值的 0/负值语义是**严格**（任何一条/任何一分钱都算），不是"关掉该维"——
// 这是 0 值语义的例外，已在 docs/TRADING_LOGIC_BUSINESS_20261210.md §10.1 登记。
//
// 只有 subst 成立且账号显式开 settle_diff_auto_halt 才停单；否则缺省只告警（notifySettleDiff 已发）。
// **刻意不放进 notifySettleDiff**：告警函数带停机动作，会让"看一眼告警"变成"误停"。
//
// 覆盖范围：只兜手工/HTTP 对账路径（handleQMTSettle）。调度侧 MaybeSettleDay 在 engine 包里，
// 其差异同样落 settlement_diff，但联动停单只在有人值守的手工对账里做（方向保守：宁可人按）。
//
// 返回 (是否已停单, 本次顺带撤销的在途委托笔数)。已经处于停单态时不重复停（避免重复 HaltAll 与审计）。
// English: the sole settle-diff → kill-switch link. Fires only when the diff is substantive AND the
// account explicitly opted in; otherwise alert-only (default). Never lives inside notifySettleDiff.
func (s *Server) maybeHaltOnSettleDiff(uid string, diff *store.SettlementDiff) (bool, int) {
	// 复位自动停单量规：本轮若不再停单即视为"已销案"（下一次评估把告警 resolved）。
	metrics.SetGauge("settle_auto_halt_count", 0)
	if diff == nil {
		return false, 0
	}
	// 读账号配置（与 handleQMTHalt 同源：值拷贝，避免并发半读）。
	src := s.cfg.GetQMTConfigFor(uid)
	if src == nil {
		return false, 0
	}
	cfg := *src
	rg := cfg.RiskGate
	// subst：行级不符合计超过容忍条数，或现金差绝对值超过容忍阈值（<=0 收敛为 0＝严格）。
	nRow := len(diff.MissingInLocal) + len(diff.ExtraInLocal) + len(diff.Mismatch)
	subst := nRow > rg.SettleDiffMinMismatchOf() || math.Abs(diff.CashDiff) > rg.SettleDiffCashTol()
	if !subst {
		return false, 0
	}
	// 实质差异成立，但缺省只告警：只有显式开启自动停单才摁住手。
	if !rg.SettleDiffAutoHaltEnabled() {
		return false, 0
	}
	// 已是停单态：不重复停（重复 HaltAll 会刷审计、重复撤单失败告警）。
	if cfg.Halted {
		return true, 0
	}
	// 置位并**先确认落盘**再执行——持久化失败即不停单，否则出现"内存熔断、磁盘没记"的危险半态
	//（与 handleQMTHalt 的"落盘先行"同一条纪律：先确认写盘成功，再执行动作）。
	cfg.Halted = true
	if err := s.cfg.SetQMTConfigFor(uid, &cfg); err != nil {
		log.Printf("[qmt] 对账差异自动停单持久化失败 uid=%s day=%s: %v", uid, diff.Day, err)
		return false, 0
	}
	// 走与手动 halt 同一执行体（来源码 settle_diff:auto 与手动端点可在 opslog 里分辨）。
	cancelled, _ := s.applyKillSwitchNow(uid, &cfg, "settle_diff:auto")
	// 处置结论回写该日对账行（读面 auto_halted 标记）。
	if db := s.realDB(); db != nil {
		if err := db.UpdateSettlementAutoHalt(uid, diff.Day, true); err != nil {
			log.Printf("[qmt] 对账差异自动停单标记回写失败 uid=%s day=%s: %v", uid, diff.Day, err)
		}
	}
	// 独立告警名 settle_auto_halt（p1，必推）：与 settlement_diff（"有差异"）区分——这条是"已按差异停单"。
	// 量规置 1，alerter 下一轮评估即推；随后的对账把它复位为 0 即销案。
	metrics.SetGauge("settle_auto_halt_count", 1)
	if s.sse != nil {
		s.sse.BroadcastTo(uid, map[string]interface{}{
			"type":      "settle_auto_halt",
			"day":       diff.Day,
			"row_diff":  nRow,
			"cash_diff": diff.CashDiff,
			"cancelled": cancelled,
			"time":      time.Now().Format("15:04:05"),
		})
	}
	opslog.Logf("quant", "§OPS-MATURITY ④ 对账差异自动停单 用户=%s 日=%s 行级不符=%d 现金差=%.2f 撤销在途=%d",
		uid, diff.Day, nRow, diff.CashDiff, cancelled)
	return true, cancelled
}

// AttachSettleDiffObserver §OPS-MATURITY ④（2026-12-11）：把"对账差异→联动停单"的唯一实现
// 挂到**调度侧**对账腿上（引擎每轮 MaybeSettleDay 到点自动对账那条路径）。
//
// 为什么必须挂（而不是只在手工端点里做）：对账有两条腿，若只有手工那条会停单，那么"没人点按钮
// 的那天"对账差异就只会在告警里躺着——而自动对账恰恰是常态。两条腿共用 `maybeHaltOnSettleDiff`
// 这一个实现（判据不漂），手工腿自己带结果回显、不走观察者，因此同一次对账只会被处理一遍。
//
// 装配期调用一次即可（`cmd/quant/main.go`）：观察者注册在 trading 包的包级槽位上，
// 之后**懒加载新建**的账号引擎同样能命中，不存在"只覆盖启动时已存在的账号"这种半接线。
func (s *Server) AttachSettleDiffObserver() {
	trading.SetSettleDiffObserver(func(uid, _ string, diff *store.SettlementDiff) {
		// 返回值（是否停单/撤销笔数）在调度腿没有接收方：结论已经通过 settlement_diff 的
		// auto_halted 列、settle_auto_halt 告警与 SSE 广播三条腿各自上屏，这里不再重复落点。
		s.maybeHaltOnSettleDiff(uid, diff)
	})
}

// handleQMTSettleHistory §WS-B 对账历史（GET /api/qmt/settle/history，admin）。
// English: settlement history (admin).
func (s *Server) handleQMTSettleHistory(w http.ResponseWriter, r *http.Request) {
	db := s.realDB()
	if db == nil {
		writeError(w, 503, "real book not available")
		return
	}
	diffs, err := db.ListSettlementDiffs(20)
	if err != nil {
		writeError(w, 500, "list settlement diffs: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": "1", "diffs": diffs})
}

// handleQMTCancel §R4-1 手动撤单端点（POST /api/qmt/cancel/{order_id}，admin 权限）：
// 撤销指定网关委托并把本地行推进为"已撤"；失败（已成交/已撤/网关不可达）如实返回 409/502。
// English: §R4-1 manual cancel endpoint (admin) — cancels one gateway order; failures surface
// honestly (409 filled/cancelled, 502 gateway unreachable).
//
// §CANCEL-STATE（2026-10-28）两处语义更正：
//  1. 成功不再回 200「已撤」，而是 **202 + {status:"撤单中"}**——网关返回 ok 只代表撤单请求
//     被客户端受理，交易所可能拒绝（收盘集合竞价/已成交）；终态由回报/快照推进。
//  2. 禁撤窗口内直接 409，不向网关发请求（发出去注定被拒，还可能拿到一次假受理）。
func (s *Server) handleQMTCancel(w http.ResponseWriter, r *http.Request) {
	orderID := r.PathValue("order_id")
	if strings.TrimSpace(orderID) == "" {
		writeError(w, 400, "order_id required")
		return
	}
	ctrl := s.qmtCtrlFor(userIDFor(r))
	if ctrl == nil {
		writeError(w, 503, "real book not available")
		return
	}
	// §CANCEL-STATE 禁撤闸 + 交易日维度（2026-10-31）：休市日的理由必须是"今日休市"，
	// 不是"集合竞价期间不接受撤单"——后者会让人白等 09:30。紧急停止不走这条路（HaltAll 直发）。
	if msg := ctrl.ManualOrderRefusal(ctrl.Now(), true); msg != "" {
		writeError(w, 409, msg)
		return
	}
	if err := ctrl.CancelOrder(orderID); err != nil {
		// 失败分类：报文含 not connected/circuit 属网关不可达或熔断 → 502（可稍后重试）；
		// 其余（已成交/已撤/不可撤等状态冲突）→ 409（重试无意义）。
		msg := err.Error()
		if strings.Contains(msg, "not connected") || strings.Contains(msg, "circuit") {
			writeError(w, 502, "撤单失败: "+msg)
			return
		}
		writeError(w, 409, "撤单失败(已成交/已撤/不可撤): "+msg)
		return
	}
	log.Printf("[trading] 手动撤单请求已发出 %s (用户=%s)，状态=撤单中，等待交易所确认", orderID, userIDFor(r))
	// 202：请求已受理，终态未到。前端据此把该行显示为「撤单中」并禁用撤单按钮。
	writeJSON(w, 202, map[string]string{"ok": "1", "status": "撤单中", "order_id": orderID})
}

// handleQMTBroker 返回网关 active 通道与双路径状态（GET /api/qmt/broker，trading_admin 或 quant_trade）。
// §QMT-DUAL：供 admin 面板读取当前执行路径（miniqmt=xt / qmt=queued）与兜底在线态。
// 未接入实盘或网关不可达时返回 200 + {ok:false, err:...}（前端展示"未接入/不可达"）。
// English: returns the gateway's active broker and dual-path liveness (GET /api/qmt/broker).
func (s *Server) handleQMTBroker(w http.ResponseWriter, r *http.Request) {
	ctrl := s.qmtCtrlFor(userIDFor(r))
	if ctrl == nil {
		// 未接入实盘：不报错（保持 200），由前端按 ok:false 展示"未接入"。
		writeJSON(w, 200, map[string]interface{}{"ok": false, "broker": "", "err": "not enabled"})
		return
	}
	// 查询网关 active 通道状态：err=网关探测失败（200+ok:false，不当作 HTTP 错误）。
	st, err := ctrl.GatewayBrokerStatus()
	if err != nil {
		writeJSON(w, 200, map[string]interface{}{"ok": false, "broker": "", "err": err.Error()})
		return
	}
	writeJSON(w, 200, st)
}

// handleQMTBrokerSwitch 切换网关 active 通道（POST /api/qmt/broker，仅 admin）。
// 请求体 {"broker":"xt"|"queued"}；xt=miniqmt 兼容主路径，queued=QMT 内置桥兜底。
// English: admin-only gateway broker switch (POST /api/qmt/broker).
func (s *Server) handleQMTBrokerSwitch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Broker string `json:"broker"` // 目标通道：xt=miniqmt 兼容主路径 / queued=内置桥兜底
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Broker) == "" {
		writeError(w, 400, "invalid request body: 需要 {\"broker\":\"xt\"|\"queued\"}")
		return
	}
	ctrl := s.qmtCtrlFor(userIDFor(r))
	if ctrl == nil {
		writeError(w, 503, "real book not available")
		return
	}
	// 切换校验与执行在控制器侧：非法通道名/切换中失败都会带原因返回。
	if err := ctrl.SwitchGatewayBroker(req.Broker); err != nil {
		writeError(w, 502, "切换失败: "+err.Error())
		return
	}
	opslog.Logf("quant", "admin 切换网关通道 -> %s 用户=%s", req.Broker, userIDFor(r))
	writeJSON(w, 200, map[string]interface{}{"ok": "1", "broker": req.Broker})
}

// carrierSignalCodes 载体信号短码 → 战法名（真源 = local_executor_params.json 的
// signal_codes 烘参；§179 静态锁逐键核对两侧一致，改烘参必须同批改这里）。
// English: carrier short-code → strategy mapping, gate-locked against the baked params.
var carrierSignalCodes = map[string]string{
	// 2026-11-27：BK 仅用于反解历史委托备注，破位腿已退役，烘参里不再有 breakdown_sell。
	"BD": "break_down", "BK": "breakdown_sell", "DB": "double_bump",
	"D": "dragon", "DR": "dragon_return", "GN": "good_news_fade",
	"HC": "high_churn", "LD": "leader_decay", "LD1": "leader_decay_v2",
	"PT": "pattern_template", "PB": "pullback_buy", "SL": "stop_loss",
	"TP": "take_profit",
	// §TP-LADDER-20261124：止盈拆两段后多一个短码——TP 卖一半，TT 清剩余。
	// 两者都必须在这里登记，否则载体卖出的成交反解不出战法名（§179 静态锁逐键核对
	// local_executor_params.json 的 signal_codes，改名/漏登记会当场红）。
	"TT": "take_profit_clear",
	// §HUANGTAI-TP-AUDIT-20261207：止盈限价单超时重挂用独立短码 TPR（与 TP 并行计数）。
	// 归到 take_profit 腿：重挂成交卖掉的仍是"卖一半"那半仓，不推进阶梯 stage
	// （stage 只由真实成交推进）。不登记的话重挂成交在云端反解不出腿类，台账落 manual。
	"TPR": "take_profit",
	// factor_composite 家族（fac_*）共用 FC。
	"FC": "factor_composite",
	// §CLOUD-BOX-UNIFY ITEM-10（2026-12-10）：N 形战法的载体执行腿落地（rules_nshape.py），
	// 短码 NS 随烘参一起下发。不登记的话盒上 n_shape 的买入成交在云端反解不出战法名，
	// 台账会落 manual——"盒子买了、云端不知道是谁买的"正是这条表要防的形态。
	"NS": "n_shape",
	// §SIGNAL-ATTRIBUTION（2026-12-03）：做 T 的五枚短码（载体 local_executor.py 的
	// t_signal_codes 同源）。不登记的话，载体自闭环的 T 成交反解不出腿类，台账全落 manual。
	// 值刻意用**中文腿名**而不是战法名：做 T 不是战法，战法归属看底仓（见持仓页拼装）。
	"TB": "做T买入腿", "TS": "做T卖出腿", "XB": "做T卖出腿", "XS": "做T买入腿", "TC": "做T收盘清",
}

// orderReportSignalAttribution 委托回报的战法归因（§ORDER-ATTR 2026-12-15）。
//
// 与成交分支共用同一组反解函数（carrierRemarkShortCode / carrierTShortDir /
// carrierRemarkStrategy / fillSignalLabel），但**只做归因、不改 signal_id**。
// 规则：
//   - 备注为空 / 短码认不出 ⇒ 返回空（不猜）；
//   - T 腿短码（TB/TS/TC/XB/XS）：按委托方向归 t_buy（买入）/ t_sell（卖出），标签只留腿名；
//   - 战法短码：仅买入方向归 buy_strategy，标签为「战法中文名·买入」；
//   - 卖出腿不在此处归因（与成交腿既有取舍一致，退出归因仍由成交回报补齐）。
//
// English: §ORDER-ATTR — order-report strategy attribution reusing the fill-leg helpers;
// attribution only, never rewrites the order's placeholder signal_id.
func orderReportSignalAttribution(remark, orderSide string) (label, kind string) {
	text := strings.TrimSpace(remark)
	if text == "" {
		return "", ""
	}
	short := carrierRemarkShortCode(text)
	if short == "" {
		return "", ""
	}
	if _, ok := carrierTShortDir(short); ok {
		switch orderSide {
		case "买入":
			kind = store.SignalKindTBuy
		case "卖出":
			kind = store.SignalKindTSell
		default:
			return "", ""
		}
		return fillSignalLabel("", store.SignalLegName(kind)), kind
	}
	if strat := carrierRemarkStrategy(text); strat != "" && orderSide == "买入" {
		kind = store.SignalKindBuyStrategy
		return fillSignalLabel(strat, store.SignalLegName(kind)), kind
	}
	return "", ""
}

// carrierRemarkStrategy 从委托备注反解战法名：`v24-FC600519` → factor_composite。
// 规则 = 剥掉载体版本前缀（v\d+-）后，对余串做**最长前缀匹配**（LD1 三字符须压过 LD）；
// 匹配不到返回空串（未知不冒充，台账落 manual）。
// English: reverse-resolve the strategy from a carrier order remark; longest-prefix match
// after stripping the version prefix, empty when unknown.
func carrierRemarkStrategy(remark string) string {
	text := strings.TrimSpace(remark)
	// §CARRIER-ATTRIB（2026-11-19 owner「归因到具体的战法号 160」）：载体从 v122 起会把
	// 命中的因子规则号写进备注中段（`v121-20261119-fac_160-FC000034`），短码仍在**最后一段**
	// （幂等键靠它）。规则号比短码精确一档（FC 只说明"因子综合"），所以优先返回它。
	// 只认 `fac_<纯数字>`：备注是幂等键的载体，绝不解析任意字符串（中文/厂商号一律当噪声）。
	// English: prefer the `fac_<digits>` segment the carrier now writes; it is one notch more
	// precise than the FC short code, and anything else in the remark is noise.
	if tag := carrierRemarkRuleTag(text); tag != "" {
		return tag
	}
	// §REPORT-STAMP（2026-11-19）：备注形如 `v109-20261119-FC000034`——版本号自身带一个日期段，
	// 所以**不能只剥第一个连字符**（旧实现剥完剩 `20261119-FC000034`，永远匹配不到信号短码，
	// 于是载体成交的 signal_id 恒空、交易台账按战法归因全空）。这里按连字符逐段右剥，
	// 取第一个能匹配到已知短码的尾巴。
	for i := 0; i < len(text); i++ {
		if i > 0 && text[i-1] != '-' {
			continue
		}
		tail := text[i:]
		cand := ""
		for code := range carrierSignalCodes {
			if strings.HasPrefix(tail, code) && len(code) > len(cand) {
				cand = code
			}
		}
		if cand != "" {
			return carrierSignalCodes[cand]
		}
	}
	return ""
}

// carrierTShortDir 做 T 短码 → t0 的"首腿方向"（buy_first/sell_first）。
// TB（正T首买）/TS（正T配对卖）属 buy_first 轮次；XB（反T首卖）/XS（反T买回）属 sell_first；
// TC（收盘清）归 buy_first 轮次的收摊动作。返回 ok=false 表示"这不是 T 短码"。
func carrierTShortDir(short string) (string, bool) {
	code := strings.ToUpper(strings.TrimSpace(short))
	if len(code) < 2 {
		return "", false
	}
	switch code[:2] {
	case "TB", "TS", "TC":
		return "buy_first", true
	case "XB", "XS":
		return "sell_first", true
	}
	return "", false
}

// carrierRemarkShortCode 从委托备注里取出**信号短码**（`v168-20261124-TP600519` → `TP600519`）。
//
// 与 carrierRemarkStrategy 共用同一张短码表，但返回短码本身而不是战法名：卖出成交的
// 阶梯归因必须分清 TP（卖半）与 TT（清剩余），而两者在战法名上都属止盈家族。
// 取第一条「短码 + 全数字」的连字符尾巴；认不出返回空串（未知不冒充）。
func carrierRemarkShortCode(remark string) string {
	text := strings.TrimSpace(remark)
	for i := 0; i < len(text); i++ {
		if i > 0 && text[i-1] != '-' {
			continue
		}
		tail := text[i:]
		best := ""
		for code := range carrierSignalCodes {
			if strings.HasPrefix(tail, code) && len(code) > len(best) {
				best = code
			}
		}
		if best == "" {
			continue
		}
		rest := tail[len(best):]
		if rest == "" {
			continue
		}
		ok := true
		for j := 0; j < len(rest); j++ {
			if rest[j] < '0' || rest[j] > '9' {
				ok = false
				break
			}
		}
		if ok {
			return tail
		}
	}
	return ""
}

// carrierTPLegOfShort 把止盈短码归到两条腿（tp = 卖一半 / tt = 清剩余）。
// 其他短码返回空串——卖出成交的归因只在两条止盈腿上补，别的卖出不写假身份。
func carrierTPLegOfShort(short string) string {
	for code, name := range carrierSignalCodes {
		if !strings.HasPrefix(short, code) {
			continue
		}
		rest := short[len(code):]
		if rest == "" {
			continue
		}
		ok := true
		for j := 0; j < len(rest); j++ {
			if rest[j] < '0' || rest[j] > '9' {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		switch name {
		case "take_profit":
			return "tp"
		case "take_profit_clear":
			return "tt"
		}
	}
	return ""
}

// carrierSellFillSignalID 拼卖出成交的阶梯归因键 `sell:<码>:<tp|tt>:<交易日>`。
//
// 单独成函数只为让"日键取自**成交时刻**"这件事能被单测钉住：跨日时段它是载体
// 重启后回哪一档的唯一证据，若按服务器当天拼，昨天卖掉一半的票今天会被当成
// Stage 0 再卖一半。日期形态不像 `YYYY-MM-DD` 时返回空串（不补归因），
// 绝不写一个 `sell:600519:tp:10:01:51` 这种会把日键读面弄脏的键。
// English: build the ladder attribution key for a carrier sell fill; empty when the
// stamp is not a plain day, so a garbled day can never poison the replay.
func carrierSellFillSignalID(code, leg, tradedAt string) string {
	if code == "" || leg == "" {
		return ""
	}
	day := tradeDayOfTradedAt(tradedAt)
	if len(day) != 10 || day[4] != '-' || day[7] != '-' {
		return ""
	}
	// §POSITION-LAYER B6：卖出幂等键同走 `book.KeyFor`（形态逐字不变）。
	return book.KeyForDay(book.NsSell, code, leg, day, 0)
}

// carrierRemarkRuleTag 备注中段的因子规则号（`fac_160`），没有则空串。
//
// 判定只有一条：某一段是 `fac_` + 全数字。其余（版本段/日期段/短码段/任何怪串）一律跳过。
func carrierRemarkRuleTag(remark string) string {
	for _, seg := range strings.Split(remark, "-") {
		if !strings.HasPrefix(seg, "fac_") {
			continue
		}
		digits := seg[4:]
		if digits == "" {
			continue
		}
		ok := true
		for i := 0; i < len(digits); i++ {
			if digits[i] < '0' || digits[i] > '9' {
				ok = false
				break
			}
		}
		if ok {
			return seg
		}
	}
	return ""
}

// tradeDayOfTradedAt 从成交时间串提取买入交易日（前 10 位，北京日）。
func tradeDayOfTradedAt(tradedAt string) string {
	if len(tradedAt) >= 10 {
		return tradedAt[:10]
	}
	return tradedAt
}

// reportStampFromParts 把「只有时分秒」的柜台时间补成完整北京时间戳（日期取自回报时刻）。
//
// §REPORT-STAMP（2026-11-19 实盘取证）：载体自闭环这条腿的委托/成交导出只有 `HH:MM:SS`
// （`report_uplink._build_order_events` 的 `created_at = row["time"]`），而 Go 侧此前原样落库。
// 于是 orders.created_at 变成 `10:01:51` 这种形态，代价不是"显示难看"而是**整天不可见**：
//
//	· `/api/orders` 与所有 day-keyed 读面按 `strings.HasPrefix(created_at, "2026-11-19")` 过滤
//	  ⇒ 当日真实委托/成交一条都读不到（现网 11-19 实测：云端 orders today=0、fills today=0，
//	  而柜台上真下了 9 笔单）；
//	· 日报花费、当日预算、`SweepOrders(day)`、收盘对账同样按日前缀取值 ⇒ 全部漏账（漏账方向
//	  是"少算已花"，会放任重复买入）。
//
// 归一规则只在**确实缺日期**时介入：带 `YYYY-MM-DD` 前缀的原样返回（旧网关口径逐字节不变）。
// 兜底顺序 = raw 自身 → at（回报时刻，RFC3339 或已是本地格式）→ 服务器当前北京时间。
// English: §REPORT-STAMP — the carrier export only carries HH:MM:SS; combining it with the report
// time keeps every day-keyed read (orders list, day budget, sweep, close reconciliation) honest.
func reportStampFromParts(raw, at string) string {
	return reportStampAt(raw, at, cntime.Now())
}

// reportStampAt 是 reportStampFromParts 的纯函数内核：base 显式传入（旧入口传 cntime.Now()），
// 规则一字未改——带日期原样返回；缺日期才用 base 的日期拼 raw 的时刻。
// 拆出来是为了让 reportStampStrict 能按测试传入的 now 判"未来"，同时也保证旧口径只有一份实现。
func reportStampAt(raw, at string, base time.Time) string {
	t := strings.TrimSpace(raw)
	if len(t) >= 10 && t[4] == '-' && t[7] == '-' {
		return t
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
		if parsed, err := time.Parse(layout, strings.TrimSpace(at)); err == nil {
			base = parsed.In(base.Location())
			break
		}
	}
	clock := normalizeClock(t)
	if clock == "" {
		return base.Format("2006-01-02 15:04:05")
	}
	return base.Format("2006-01-02") + " " + clock
}

// staleStampTolerance 缺日期回报的"未来"容忍窗：柜面时钟偏差/批量导出/网络延迟超过 10 分钟
// 的"未来时刻"不可能是真单。只在缺日期时判，带日期的行原样放行。
const staleStampTolerance = 10 * time.Minute

// reportStampStrict 在 reportStampAt 之上加一道"未来戳"裁决。
// 只有"缺日期"的输入才会被裁决：带日期的原样返回（旧网关口径逐字节不变）。
// 缺日期 + 拼出来的时刻晚于 now+tolerance ⇒ 这一行不属于今天，拒收。
// 为什么不能"自动退一天"：我们没有证据说明它属于哪一天（可能是昨天，也可能是更早的
// 一次粘滞导出），猜错日就是把一笔历史委托记成另一天的账。宁可不入账 + 留痕。
func reportStampStrict(raw, at string, now time.Time) (string, bool) {
	t := strings.TrimSpace(raw)
	if len(t) >= 10 && t[4] == '-' && t[7] == '-' {
		return t, true // 带日期：不裁决
	}
	stamp := reportStampAt(raw, at, now)
	parsed, err := time.ParseInLocation("2006-01-02 15:04:05", stamp, now.Location())
	if err != nil {
		return stamp, true // 解析不出就不拦：兜底闸只拦"确定的未来"
	}
	if parsed.After(now.Add(staleStampTolerance)) {
		return "", false
	}
	return stamp, true
}

// normalizeClock 把 `H:MM:SS` / `HH:MM:SS` 补成两位时区无关的时刻串；不是时刻形态返回空串。
func normalizeClock(t string) string {
	if t == "" || !strings.Contains(t, ":") {
		return ""
	}
	parts := strings.Split(t, ":")
	if len(parts) != 3 {
		return ""
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	sec, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return ""
	}
	if h < 0 || h > 23 || m < 0 || m > 59 || sec < 0 || sec > 60 {
		return ""
	}
	return fmt.Sprintf("%02d:%02d:%02d", h, m, sec)
}

// reportDayKey 从完整时间戳取 yyyymmdd（用于按日唯一的占位信号键）。
func reportDayKey(stamp string) string {
	if len(stamp) >= 10 && stamp[4] == '-' && stamp[7] == '-' {
		return stamp[0:4] + stamp[5:7] + stamp[8:10]
	}
	return cntime.Now().Format("20060102")
}

// qmtStrategyOf 从 signal_id 解析战法归属：buy:<码>:<战法>:<日> → 战法名；其余（sell:/manual@）→ manual。
// 卖出盈亏按持仓当前的入场战法归因（重放状态维护），卖出自身 signal_id 里的类目是退出原因而非来源战法。
// §TRADE-LEDGER：实现下沉到 store.StrategyOfSignalID（台账写入侧同一把尺子），此处委托。
// English: derives the strategy tag from a buy signal_id; the parse lives in store so the
// ledger writer and this reader share one implementation.
func qmtStrategyOf(signalID string) string {
	return store.StrategyOfSignalID(signalID)
}

// handleTradeResults GET /api/qmt/trade-results：§TRADE-LEDGER 交易台账（一行 = 一笔买入
// 成交 + 闭环进度：战法/成交价/挂单价/笔数语义=行粒度/卖出腿/已分摊盈亏）。
// 过滤：day(yyyymmdd)/strategy/status；分页同 §F9 姿势。归属按 uid（§OWNER-SCOPE 同口径）。
func (s *Server) handleTradeResults(w http.ResponseWriter, r *http.Request) {
	db := s.realDB()
	if db == nil {
		writeError(w, http.StatusServiceUnavailable, "real book not available")
		return
	}
	uid := userIDFor(r)
	if uid == "" {
		// 台账是账面读数，无账号归属时宁可空回也不泄漏他人流水（与 fills 归属过滤同取向）。
		writeJSON(w, 200, map[string]interface{}{"total": 0, "rows": []any{}})
		return
	}
	q := r.URL.Query()
	page, pageSize := parsePageParams(r, 100, 500)
	rows, total, err := db.TradeResultsForUser(uid,
		strings.TrimSpace(q.Get("strategy")), strings.TrimSpace(q.Get("status")),
		strings.TrimSpace(q.Get("day")), pageSize, (page-1)*pageSize)
	if err != nil {
		writeError(w, 500, "read trade results: "+err.Error())
		return
	}
	// §SIGNAL-PRICE-DERIVE：台账行的 signal_label 由 store 侧只能拿到「腿中文名」——
	// 战法中文名要走 combat_agent（store 不能 import，成环）。这里补齐展示标签，
	// 与成交流水/委托页共用同一套拼法（fillSignalLabel）。
	for i := range rows {
		if rows[i].SignalLabel != "" {
			continue
		}
		kind := rows[i].SignalKind
		if kind == "" || kind == store.SignalKindManual {
			continue
		}
		rows[i].SignalLabel = fillSignalLabel(rows[i].Strategy, store.SignalLegName(kind))
	}
	// summary：按战法聚合**全过滤窗口**（SQL GROUP BY，不是当前页）——T10 的数据源，
	// 与 /api/qmt/trades 的 by_strategy 在共同时间窗内一致（同一 fills 链，T3 已锁单笔数学）。
	summary, err := db.TradeResultsSummary(uid,
		strings.TrimSpace(q.Get("strategy")), strings.TrimSpace(q.Get("status")),
		strings.TrimSpace(q.Get("day")))
	if err != nil {
		writeError(w, 500, "read trade results summary: "+err.Error())
		return
	}
	totalPages := 0
	if pageSize > 0 {
		totalPages = (total + pageSize - 1) / pageSize
	}
	// §HUANGTAI P5（2026-12-07）：卖出腿扁平化成独立行，与买入行**同一张表、同一套列语义**
	// 展示（方向列由前端按 row_kind 渲染）。为什么不让前端自己从买入行的 sell_qty 反算：
	// 一笔卖出可以摊到多条买入行，反算只能得到「买入行少赚了多少」，正是皇台事故里
	// 「亏损卖出看起来像少赚」的那个形状。
	//
	// 口径说明（写进响应体，前端不再猜）：
	//   - rows      = 买入行（分页）；sell_rows = 卖出腿（不分页，按同一 day/strategy 过滤）；
	//   - display_total = total + len(sell_rows)：页头「共 N 行」按屏幕行数算，
	//     否则卖出腿那几行会让总数对不上；
	//   - status 过滤只作用于买入行（腿没有 open/closed 语义），响应里 has_status_filter 说明。
	sellRows, lerr := db.SellLegsFilteredForUser(uid,
		strings.TrimSpace(q.Get("day")), strings.TrimSpace(q.Get("strategy")))
	if lerr != nil {
		// 卖出腿读失败不许把整张台账打死（它是新增证据面，缺了买入行仍然可读）。
		log.Printf("[server] §HUANGTAI P5 卖出腿读取失败（买入行照常返回）user=%s: %v", uid, lerr)
		sellRows = nil
	}
	// 卖出腿不需要补中文标签：Strategy 是买入行的战法键（如 dragon），与买入行同一套前端映射。
	displayTotal := total + len(sellRows)
	setPaginationHeaders(w, total, page, pageSize)
	writeJSON(w, 200, map[string]interface{}{
		"rows": rows, "total": total, "page": page, "page_size": pageSize,
		"total_pages": totalPages, "summary": summary,
		"sell_rows": sellRows, "sell_row_count": len(sellRows),
		"display_total":     displayTotal,
		"has_status_filter": strings.TrimSpace(q.Get("status")) != "",
	})
}

// handleQMTTrades 处理 GET /api/qmt/trades：交易流水 + 整体盈亏 + 按战法归因统计。
// 盈亏口径：
//   - 已实现：按时间升序重放全部成交（加权成本法），买入成本摊入佣金、卖出 pnl 扣
//     fee+stamp_tax（§F1，2026-09-22 起与 paper 含费口径一致）；
//   - 浮动：real_positions 的 市值-数量×成本（市值为最近一次网关对账快照）；
//   - 总盈亏 = 已实现 + 浮动；胜/亏按单笔卖出 pnl 正负计数。
//   - 金额统计优先取落库 Amount（§F12 单口径），旧格式回报回退 Price×Qty。
//
// 飞轮数据面：by_strategy 即「research 出战法 → 信号 → 实盘结果」回流评估的输入源，
// research 侧可直接读同一 researchDB 的 fills/orders 表或消费本端点。
//
// §FILL-AMEND（2026-09-23）：本端点的成交来源 RealFills 已改走 fills_effective 视图，即
// **按生效方向重放**（人工勘误批准后自动跟着变）。刻意不另写一套"勘误后重放"逻辑：
// 加权的成本基准、超卖钳制（sellQty 钳到重放量、超出部分按持仓账定价）这两条防线都建立在
// 同一条按时间升序的成交流上，任何旁路都会让"改判方向"绕过钳制而凭空造出已实现盈亏。
// 勘误只改方向，金额沿用落库 Amount（§F12 单口径），所以 amt 腿与钳制量都不需要特判。
// English: §FILL-AMEND — the replay consumes the amendment-resolved direction (via the
// fills_effective view) through the very same time-ordered stream, so the weighted cost basis and the
// oversell clamp keep applying to a re-booked fill; only the side changes, the amount stays the
// stored turnover.
// English: GET /api/qmt/trades — fill ledger, overall PnL (realized via weighted-cost replay,
// unrealized from the live book) and per-strategy attribution feeding the research flywheel.
func (s *Server) handleQMTTrades(w http.ResponseWriter, r *http.Request) {
	uid := userIDFor(r)
	db := s.realDB()
	if db == nil {
		// §白板修复：同 handleRealPositions——200+{"error"} 会让前端把错误体当成功数据
		// 渲染（trades.summary 为 undefined → TypeError → 整页白屏）。改 503 走前端失败分支。
		writeError(w, http.StatusServiceUnavailable, "real book not available")
		return
	}
	allFills, err := db.RealFills()
	if err != nil {
		writeError(w, 500, "read fills: "+err.Error())
		return
	}
	// 归属过滤：空 user_id = 遗留全局行，对所有人可见（§GAP1.10 口径）；
	// 非空行只保留本账号的，避免跨账号流水泄漏。
	fills := make([]store.RealFill, 0, len(allFills))
	for _, f := range allFills {
		if f.UserID == "" || f.UserID == uid {
			fills = append(fills, f)
		}
	}
	// 按成交时间升序排序：盈亏重放（加权成本法）必须按时间序计算才准确。
	sort.Slice(fills, func(i, j int) bool { return fills[i].TradedAt < fills[j].TradedAt })

	// 当前实盘账本持仓：①计算浮动盈亏（unrealized）；②为"对账来源持仓"（成交簿无买入记录）的
	// 卖出提供成本基准（§2026-09-08 验证②）。
	positions, err := db.RealPositionsForUser(uid)
	if err != nil {
		writeError(w, 500, "read positions: "+err.Error())
		return
	}
	// posCost：当前实盘持仓的每股成本（代码→成本价），供"成交簿无买入口"的卖出定价。
	posCost := make(map[string]float64, len(positions))
	for _, p := range positions {
		posCost[p.TsCode] = p.CostPrice
	}

	// posState 持仓累计状态：数量 + 成本 + 归属战法。
	type posState struct {
		qty      int
		cost     float64
		strategy string
	}
	stratState := map[string]*posState{}
	// stratStat 按战法汇总的成交统计（JSON 输出给前端）。
	type stratStat struct {
		Buys     float64 `json:"buys"`
		Sells    float64 `json:"sells"`
		Realized float64 `json:"realized_pnl"`
		Count    int     `json:"trade_count"`
	}
	byStrat := map[string]*stratStat{}
	statFor := func(k string) *stratStat {
		v := byStrat[k]
		if v == nil {
			v = &stratStat{}
			byStrat[k] = v
		}
		return v
	}

	realized := 0.0 // 累计已实现盈亏
	wins, losses := 0, 0
	for _, f := range fills {
		ps := stratState[f.Code] // 取该代码的重放状态（无则初始化空状态）
		if ps == nil {
			ps = &posState{}
			stratState[f.Code] = ps
		}
		amt := f.Price * float64(f.Qty) // 本笔成交金额（买卖同式，直接进战法统计）
		// §F12（2026-09-22 修复批）：统计金额优先取**落库 Amount**（柜台成交额口径），
		// 消除「重算 Price×Qty vs 库内 Amount」双口径漂移；旧格式回报 Amount<=0 回退重算值
		// （与 SumBuyFilledAmountByDay 的回退姿势一致）。
		if f.Amount > 0 {
			amt = f.Amount
		}
		// §F1 费用腿：买入佣金摊入重放成本（与 ApplyRealFill 同式），卖出已实现盈亏扣
		// fee+stamp_tax——与 paper 口径（buy: cost+fee；sell: net=gross-fee）对齐，
		// 实盘/模拟两账盈亏从此同基准，不再系统性偏乐观。
		switch f.Side {
		case "买入":
			// 买入：新数量摊薄加权成本 =（旧成本×旧量+本笔含费金额）/ 新量。
			newQty := ps.qty + f.Qty
			costAmt := f.Price*float64(f.Qty) + f.Fee
			if newQty > 0 {
				ps.cost = (ps.cost*float64(ps.qty) + costAmt) / float64(newQty)
			}
			ps.qty = newQty
			ps.strategy = qmtStrategyOf(f.SignalID) // 记录该持仓的入场战法（卖出据此归因）
			buyStat := statFor(ps.strategy)
			buyStat.Buys += amt
			buyStat.Count++
		case "卖出":
			// 卖出：按持仓剩余量钳制成交，计已实现盈亏（扣卖出费用腿）与胜负次数。
			sellQty := f.Qty
			if sellQty > ps.qty {
				sellQty = ps.qty // 超卖钳制（与 ApplyRealFill 同口径）
			}
			sellPnl := (f.Price-ps.cost)*float64(sellQty) - (f.Fee + f.StampTax)
			// §2026-09-08 验证②修复：超出成交簿买量的部分（对账来源持仓）无重放成本基准——
			// 旧实现 sellQty=0 → pnl=0 → 一律 wins++，把亏损退出伪造成"胜"并吞掉已实现盈亏。
			// 改用当前实盘账本成本 pricing；账本亦无该持仓（已全仓卖光）则放弃定价，不计胜/负
			// 与已实现盈亏——无基准的退出不应被当成结果计数。
			extra := f.Qty - sellQty
			pricable := sellQty > 0
			if extra > 0 {
				if pc, ok := posCost[f.Code]; ok {
					sellPnl += (f.Price - pc) * float64(extra)
					pricable = true
				}
			}
			if pricable {
				realized += sellPnl
				if sellPnl >= 0 {
					wins++
				} else {
					losses++
				}
			}
			// 战法标签：卖出单无内嵌战法时沿用买入时状态，空回退 manual。
			k := ps.strategy
			if k == "" {
				k = "manual"
			}
			sellStat := statFor(k)
			sellStat.Sells += amt
			if pricable {
				sellStat.Realized += sellPnl // 无成本基准的退出不计入战法盈亏
			}
			sellStat.Count++
			ps.qty -= sellQty // 重放扣减持仓量（可为 0，不删除状态以便后续同码成交）
		}
	}

	// 浮动盈亏 = Σ（最新市值 − 持仓量×成本价）；市值取最近一次网关对账快照的 Amount。
	unrealized := 0.0
	for _, p := range positions {
		unrealized += p.Amount - float64(p.Qty)*p.CostPrice
	}

	// §F9（2026-10-26）：流水分页读取。默认仍是最新 100 笔（保持旧行为），
	// 但 page/page_size 可继续向更早翻，响应带 total/total_pages/has_more，
	// 不再让第 101 笔静默消失。English: page/page_size paging over newest-first fills.
	page, pageSize := parsePageParams(r, 100, 500)
	total := len(fills)
	fromNewest := (page - 1) * pageSize
	lo := total - fromNewest - pageSize
	if lo < 0 {
		lo = 0
	}
	hi := total - fromNewest - 1
	hasMore := fromNewest+pageSize < total
	outFills := make([]map[string]interface{}, 0, pageSize)
	for i := hi; i >= lo && i >= 0; i-- {
		f := fills[i]
		// 标签策略：买入直接从 signal_id 解析；卖出沿用重放状态里的入场战法；兜底 manual。
		strat := stratState[f.Code]
		tag := "manual"
		if f.Side == "买入" {
			tag = qmtStrategyOf(f.SignalID)
		} else if strat != nil && strat.strategy != "" {
			tag = strat.strategy
		}
		outFills = append(outFills, map[string]interface{}{
			// §FILL-AMEND（2026-09-23）id 是勘误入口的定位锚：前端提交勘误只带 fill_id，
			// 锚点（trade_id/复合键）由服务端从原始行读出——不给 id 就没有逐笔改判入口。
			"id":       f.ID,
			"order_id": f.OrderID, "code": f.Code, "side": f.Side, "price": f.Price,
			"qty": f.Qty, "amount": f.Amount, "traded_at": f.TradedAt,
			"signal_id": f.SignalID, "strategy": tag,
			// §SIGNAL-PRICE-DERIVE（2026-12-03）：成交侧的信号四列原样透传。前端按
			// signal_price_source 决定显示数字还是「—」（missing 绝不画 0.00）。
			"signal_price":        f.SignalPrice,
			"signal_label":        f.SignalLabel,
			"signal_kind":         f.SignalKind,
			"signal_price_source": f.SignalPriceSource,
			// §F1：费用腿回显——此前 trades 含费重算但流水不展示 fee/stamp_tax，
			// 前端对不上账时无从核对；RealFills 现已带回两列。
			"fee": f.Fee, "stamp_tax": f.StampTax,
			// §FILL-AMEND 勘误回显：side 已是**生效方向**（RealFills 走 fills_effective 视图），
			// orig_side 保留柜台原始方向；amended=true 时前端把这一行标成"人工改判"，
			// 避免下一个读账的人按原始方向去核对柜台回单却找不到差异来源。
			"orig_side":    f.OrigSide,
			"amended":      f.AmendID > 0,
			"amend_id":     f.AmendID,
			"amend_reason": f.AmendReason,
			"amend_key":    f.AmendKey,
			"trade_id":     f.TradeID,
		})
	}

	// 按战法名排序输出统计列表（含胜率与已实现盈亏）。
	stratList := make([]map[string]interface{}, 0, len(byStrat))
	names := make([]string, 0, len(byStrat))
	for k := range byStrat {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		st := byStrat[k]
		stratList = append(stratList, map[string]interface{}{
			"strategy":     k,
			"buys":         math.Round(st.Buys*100) / 100,
			"sells":        math.Round(st.Sells*100) / 100,
			"realized_pnl": math.Round(st.Realized*100) / 100,
			"trade_count":  st.Count,
		})
	}
	setPaginationHeaders(w, total, page, pageSize)
	totalPages := 0
	if pageSize > 0 {
		totalPages = (total + pageSize - 1) / pageSize
	}
	// §REAL-TCA（2026-12-11）：当日实盘成交 TCA（信号价 → 成交价的 bp 偏离 + 信号到成交延迟）。
	// 只算**当日**，只读 fills_effective；读失败不去打断整个成交页（降级为缺席，前端显示"读数未知"），
	// 但绝不会伪造 0 bp——RealTCA 用指针字段，无样本时序列化即为缺席。
	tca, tcaErr := db.RealFillSlippage(cntime.DayOf(cntime.Now()), uid)
	tcaOut := interface{}(nil)
	if tcaErr == nil && tca != nil {
		tcaOut = tca
	}
	writeJSON(w, 200, map[string]interface{}{
		"summary": map[string]interface{}{
			"realized_pnl":   math.Round(realized*100) / 100,
			"unrealized_pnl": math.Round(unrealized*100) / 100,
			"total_pnl":      math.Round((realized+unrealized)*100) / 100,
			"trade_count":    len(fills),
			"wins":           wins,
			"losses":         losses,
		},
		"by_strategy": stratList,
		"tca":         tcaOut, // §REAL-TCA：nil 表示当日 TCA 不可得（读库失败），与"无样本"由字段区分
		"fills":       outFills,
		"pagination": map[string]interface{}{
			"page":        page,
			"page_size":   pageSize,
			"total":       total,
			"total_pages": totalPages,
			"has_more":    hasMore,
		},
	})
}

// tradableLiveFor §POSITION-LAYER A6-6（2026-12-02 owner D3）：该账号能否实盘这只资产。
//
//	① 资产默认可实盘（`assetclass.SpecOf(...).TradableLive`：A 股 true、黄金类 false）；
//	② 该账号自己开了黄金实盘（`qmt.gold_live_enabled`，缺省 false）；
//	③ 该 uid 在平台白名单（`rules.runtime.gold_live_approved_uids`，缺省空表）。
//
// 与引擎侧 `Engine.tradableLiveFor` 是**同一套判据的两处入口**（一个判手动单、一个判自动单），
// 参数顺序/语义必须逐字相同；门禁 §290 有一条等值锁盯着这件事。
// 非黄金资产不看 ②③：今天的行为一字不变（§274 的个股路径不受影响）。
func (s *Server) tradableLiveFor(uid, code, name string) bool {
	goldLive := s.cfg != nil && uid != "" &&
		s.cfg.GoldLiveEnabledFor(uid) && s.cfg.GoldLiveApprovedFor(uid)
	// B9：与引擎问同一个集合（持仓层单点），不许在这里再写一份"黄金类就放/就拦"。
	return book.AllowedAssetsOf(goldLive)[assetclass.SpecOf(code, name).Class]
}
