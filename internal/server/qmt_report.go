package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"quant-trading-v2/internal/book"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/store"
	"strings"
	"time"
)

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
	// §MINUTE-K-BOX（2026-12-22 P4）：盒端 1m->5m 分钟 K 上行。Scale 本批固定 5；
	// Rows 每行一个 code-day（bars 位置数组 7 列），只落 minute_klines 全局表并写
	// minute_ingest_state.json 观测统计；不碰账本/持仓/熔断/SSE。
	Scale int            `json:"scale,omitempty"`
	Rows  []dailyBarsRow `json:"rows,omitempty"`
	// §DAILY-BARS-BOX（2026-12-28）：盒端日线上行事件（type=daily_bars）。
	// basis 固定 front、volume_unit 固定 share、source 为 qmt 或 hithink；
	// 仅落 box_daily_bars 全局表并按 source 分行，不碰账本/持仓/熔断/SSE。
	Basis      string `json:"basis,omitempty"`
	VolumeUnit string `json:"volume_unit,omitempty"`
	Source     string `json:"source,omitempty"`
	// §PROTECTIVE-DIAG-UPLINK（2026-12-29）：保护诊断日志上行事件（type=protective_diag）。
	// 行数组统一用 protective_rows 键（不复用既有 rows，避免与 minute_bars 的 Rows 冲突）；
	// 只落账号目录观测文件并经 /api/qmt/state 纯增量下发，不碰账本/持仓/熔断/SSE。
	Version        int                 `json:"version"`
	Counts         map[string]int      `json:"counts"`
	ProtectiveRows []protectiveDiagRow `json:"protective_rows"`
	More           int                 `json:"more"`
	Dropped        int                 `json:"dropped"`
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
			// §497：不可信判据同步进 /api/qmt/state，前端不得把空持仓画成已确认空仓。
			if ctrl != nil {
				ctrl.SetPositionsTrust("untrusted", "unsynced_or_stale")
			}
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
					"time": cntime.Now().Format("15:04:05"),
				})
			}
			writeJSON(w, 200, map[string]interface{}{"ok": true, "skipped": "unsynced"})
			return
		}
		// 空快照 + 券商仍报有市值 → 推断会话未同步（桥侧可能漏报 synced，不能就此清账）。
		if len(ev.Positions) == 0 {
			if acc, aerr := s.realAccountFor(owner); aerr == nil && acc.MarketValue > 0 {
				if ctrl != nil {
					ctrl.SetPositionsTrust("untrusted", "market_value_conflict")
				}
				log.Printf("[trading] ⚠ positions 空快照但账户市值 %.0f>0(用户=%s)——推断未同步，跳过对账", acc.MarketValue, owner)
				opslog.DayOnce("positions-empty-mv:"+owner, func() {
					opslog.Logf("quant", "持仓空快照但账户市值 %.0f>0 用户=%s，推断会话未同步，跳过对账", acc.MarketValue, owner)
				})
				// §C2（2026-11-13）：同上——跳过对账必须定向前端广播，不得静默。
				if s.sse != nil {
					s.sse.BroadcastTo(owner, map[string]interface{}{
						"type": "qmt_report", "event": "positions", "skipped": "market_value_conflict",
						"time": cntime.Now().Format("15:04:05"),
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
				if ctrl != nil {
					ctrl.SetPositionsTrust("untrusted", "positions_clear_guard")
				}
				// 三路告警：服务端日志 + 运维日志 + 定向前端 SSE（positions_clear_guard 事件）。
				log.Printf("[trading] ⚠ positions 空快照但本地仍有 %d 持仓(用户=%s)——判定不可信，拒绝全清", len(held), owner)
				opslog.Logf("quant", "持仓全清守卫触发 用户=%s 本地持仓=%d 空快照被拒（若为真实全平请走成交回报/对账通道）", owner, len(held))
				if s.sse != nil {
					s.sse.BroadcastTo(owner, map[string]interface{}{
						"type": "positions_clear_guard", "held": len(held),
						"time": cntime.Now().Format("15:04:05"),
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
			// §497：通过全部空快照/新鲜度守卫且成功全量对账，快照可信（含已确认空仓）。
			if ctrl != nil {
				ctrl.SetPositionsTrust("trusted", "")
			}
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
				// §495 / §7 #44：跨账号 order_id 冲突是永久拒绝（409 让 outbox 进死信），
				// 不无限重推，也绝不把 A 账号委托状态写进 B 账号。
				if errors.Is(err, store.ErrOrderAccountMismatch) {
					opslog.Logf("quant", "委托号跨账号归属冲突拒收(§495) uid=%s order=%s: %v", uid, orderKey, err)
					writeError(w, 409, "order_id belongs to another account")
					return
				}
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
				if _, ok := carrierTShortDir(short); ok {
					fillSignalID = carrierT0FillSignalID(ev.Code, tradeSide, tradedAt, ev.OrderID, ev.TradeID)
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
		aPrice, aSource, aLabel, aKind := s.fillSignalAttribution(db, uid, ev.OrderID, ev.Code, fillSignalID, tradedAt)
		sigPrice, sigSource, sigLabel, sigKind := ev.SignalPrice, fillSource, aLabel, fillKind
		if ev.SignalPrice <= 0 {
			sigPrice, sigSource = aPrice, aSource
		}
		if sigKind == "" {
			sigKind = aKind
		}
		if sigLabel == "" {
			sigLabel = aLabel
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
	case "rule_shadow_hits":
		// §RULE-SHADOW-HITS-CLOUD（2026-12-27）：影子命中聚合行只落观测文件。
		// 与 sell_obs_snapshot 同一把盒子 key 判据；未分配 key 返回 200 discarded；
		// 每条出口显式 return，绝不落入下方 SSE 广播；不碰账本/持仓/委托/熔断。
		if !s.boxKeyAllocated(uid) {
			log.Printf("[server] CARRIER_REPORT_NO_KEY uid=%s type=rule_shadow_hits dropped", uid)
			writeJSON(w, 200, map[string]interface{}{"ok": true, "discarded": 1, "reason": "no_box_key"})
			return
		}
		if s.cacheDir == "" || uid == "" || filepath.Base(uid) != uid {
			writeError(w, 500, "rule_shadow_hits account dir unavailable")
			return
		}
		saved, reason, err := saveRuleShadowHits(s.cacheDir, uid, ev, cntime.Now())
		if err != nil {
			log.Printf("[server] rule_shadow_hits store failed uid=%s: %v", uid, err)
			writeError(w, 500, "rule_shadow_hits store")
			return
		}
		if !saved {
			writeJSON(w, 200, map[string]interface{}{"ok": true, "discarded": 1, "reason": reason})
			return
		}
		writeJSON(w, 200, map[string]interface{}{"ok": true, "saved": 1})
		return
	case "protective_diag":
		// §PROTECTIVE-DIAG-UPLINK（2026-12-29）：保护诊断日志聚合只落观测文件。
		// 与 rule_shadow_hits 同一把盒子 key 判据；未分配 key 返回 200 discarded；
		// 每个出口显式 return，绝不落入下方 SSE 广播；不碰账本/持仓/委托/熔断。
		if !s.boxKeyAllocated(uid) {
			log.Printf("[server] CARRIER_REPORT_NO_KEY uid=%s type=protective_diag dropped", uid)
			writeJSON(w, 200, map[string]interface{}{"ok": true, "discarded": 1, "reason": "no_box_key"})
			return
		}
		if s.cacheDir == "" || uid == "" || filepath.Base(uid) != uid {
			writeError(w, 500, "protective_diag account dir unavailable")
			return
		}
		saved, reason, err := saveProtectiveDiag(s.cacheDir, uid, ev, cntime.Now())
		if err != nil {
			log.Printf("[server] protective_diag store failed uid=%s: %v", uid, err)
			writeError(w, 500, "protective_diag store")
			return
		}
		if !saved {
			writeJSON(w, 200, map[string]interface{}{"ok": true, "discarded": 1, "reason": reason})
			return
		}
		writeJSON(w, 200, map[string]interface{}{"ok": true, "saved": 1})
		return
	case "signal_heat":
		// §CAPITAL-TURNOVER-OBS（2026-12-31）：热度候选只读观测文件，
		// 不写账本/持仓/现金、不推 SSE；归属只按盒子 key。
		if !s.boxKeyAllocated(uid) {
			log.Printf("[server] CARRIER_REPORT_NO_KEY uid=%s type=signal_heat dropped", uid)
			writeJSON(w, 200, map[string]interface{}{"ok": true, "discarded": 1, "reason": "no_box_key"})
			return
		}
		if s.cacheDir == "" || uid == "" || filepath.Base(uid) != uid {
			writeError(w, 500, "signal_heat account dir unavailable")
			return
		}
		saved, reason, err := saveSignalHeat(s.cacheDir, uid, ev, cntime.Now())
		if err != nil {
			log.Printf("[server] signal_heat store failed uid=%s: %v", uid, err)
			writeError(w, 500, "signal_heat store")
			return
		}
		if !saved {
			writeJSON(w, 200, map[string]interface{}{"ok": true, "discarded": 1, "reason": reason})
			return
		}
		writeJSON(w, 200, map[string]interface{}{"ok": true, "saved": 1})
		return
	case "minute_bars":
		// §MINUTE-K-BOX（2026-12-22 P4）：盒端 1m->5m 分钟 K 上行落 minute_klines。
		// 归属只按盒子 key（qmtReportMiddleware + boxKeyAllocated），忽略 body user_id；
		// 每个出口显式 return，绝不落入下方 SSE 广播；不碰账本/持仓/委托/熔断。
		if !s.boxKeyAllocated(uid) {
			log.Printf("[server] CARRIER_REPORT_NO_KEY uid=%s type=minute_bars dropped", uid)
			logMinuteIngest(uid, ev, 0, len(ev.Rows))
			writeJSON(w, 200, map[string]interface{}{"ok": true, "discarded": 1, "reason": "no_box_key"})
			return
		}
		// 全局市场表 minute_klines 在研究库（trading.db）：与引擎预烘/回放/研究同库，
		// 不能沿用外层 realDB() 的 live.db（2026-12-22 复核修）。
		db = s.marketDB()
		if db == nil {
			writeError(w, 500, "market db not available")
			return
		}
		now := cntime.Now()
		bars, formatReason, discardReason := parseMinuteBarsEvent(ev, now)
		if formatReason != "" {
			logMinuteIngest(uid, ev, 0, len(ev.Rows))
			writeError(w, 400, "minute_bars invalid: "+formatReason)
			return
		}
		if discardReason != "" {
			logMinuteIngest(uid, ev, 0, len(ev.Rows))
			writeJSON(w, 200, map[string]interface{}{"ok": true, "discarded": 1, "reason": discardReason})
			return
		}
		written, err := db.UpsertMinuteBars(bars)
		if err != nil {
			log.Printf("[server] minute_bars store failed uid=%s: %v", uid, err)
			logMinuteIngest(uid, ev, 0, len(ev.Rows))
			writeError(w, 500, "minute_bars store")
			return
		}
		if s.cacheDir == "" {
			log.Printf("[server] minute_ingest state skipped uid=%s: cacheDir empty", uid)
		} else if err := updateMinuteIngestState(s.cacheDir, uid, ev, now); err != nil {
			log.Printf("[server] minute_ingest state write failed uid=%s: %v", uid, err)
		}
		logMinuteIngest(uid, ev, len(bars), 0)
		writeJSON(w, 200, map[string]interface{}{"ok": true, "written": written, "bars": len(bars)})
		return
	case "daily_bars":
		// §DAILY-BARS-BOX（2026-12-28）：盒端日线上行落 box_daily_bars。
		// 归属只按盒子 key（qmtReportMiddleware + boxKeyAllocated），忽略 body user_id；
		// 每个出口显式 return，绝不落入下方 SSE 广播；不碰账本/持仓/委托/熔断。
		if !s.boxKeyAllocated(uid) {
			log.Printf("[server] CARRIER_REPORT_NO_KEY uid=%s type=daily_bars dropped", uid)
			logDailyIngest(uid, ev, 0, len(ev.Rows))
			writeJSON(w, 200, map[string]interface{}{"ok": true, "discarded": 1, "reason": "no_box_key"})
			return
		}
		db = s.marketDB()
		if db == nil {
			writeError(w, 500, "market db not available")
			return
		}
		now := cntime.Now()
		bars, formatReason, discardReason := parseDailyBarsEvent(ev, now)
		if formatReason != "" {
			logDailyIngest(uid, ev, 0, len(ev.Rows))
			writeError(w, 400, "daily_bars invalid: "+formatReason)
			return
		}
		if discardReason != "" {
			logDailyIngest(uid, ev, 0, len(ev.Rows))
			writeJSON(w, 200, map[string]interface{}{"ok": true, "discarded": 1, "reason": discardReason})
			return
		}
		if err := db.UpsertBoxDailyBars(uid, bars, now); err != nil {
			log.Printf("[server] daily_bars store failed uid=%s: %v", uid, err)
			logDailyIngest(uid, ev, 0, len(ev.Rows))
			writeError(w, 500, "daily_bars store")
			return
		}
		if s.cacheDir == "" {
			log.Printf("[server] daily_ingest state skipped uid=%s: cacheDir empty", uid)
		} else if err := updateDailyIngestState(s.cacheDir, uid, ev, now); err != nil {
			log.Printf("[server] daily_ingest state write failed uid=%s: %v", uid, err)
		}
		logDailyIngest(uid, ev, len(bars), 0)
		writeJSON(w, 200, map[string]interface{}{"ok": true, "written": len(bars), "bars": len(bars)})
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

	// WQ5 / §494：只有成功走完入账分支才刷新 applied 健康；早退的 4xx/丢弃不刷新。
	if ctrl != nil {
		ctrl.SetLastReportApplied(ev.Type)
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
			"time":    cntime.Now().Format("15:04:05"),
			"at":      cntime.Now().Format(time.RFC3339),
			"tripped": ctrl != nil && ctrl.Tripped(),
		}, 2*time.Second)
	}
	// 回报受理成功，返回 ok 让网关 outbox 标记完成（否则会重推）。
	writeJSON(w, 200, map[string]string{"ok": "1"})
}
