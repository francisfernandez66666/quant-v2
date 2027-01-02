// Package store — settlement.go §WS-B 券商交割单三方对账存储。
// 与实盘账本（real_positions/orders/fills）同库：
//   - ListFillsByDay：按交易日拉取某账号成交（对账源 A=本地账本）；
//   - 对账差异（SettlementDiff）写入 settlement_diff 表（report_only 落账 / sync_fills 纠偏留痕）。
//
// English: §WS-B settlement three-way reconciliation storage — per-day fills lookup for the local
// leg, and persistence of reconciliation diffs for audit/alerting.
package store

import (
	"database/sql"
	"encoding/json"
	"quant-trading-v2/internal/cntime"
)

// SettlementDiff 单日三方对账差异摘要（JSON 存 settlement_diff.diff_json）。
// §501 三态分工注释（防止把 Verified 误读为"零未解释项"）：
//   - SettleOutcomeVerified 只表达"比对流程真跑完"；
//   - UnknownSideCount>0 表达"存在无法归一的未比对项"（不自动补账、不进事实键匹配、不参与费用合计）；
//   - CashChecked=false + CashSkipReason 表达"现金维度本轮未比对"（任一腿缺失 presence）。
//
// 三者互不替代：outcome=verified 时仍可能 UnknownSideCount>0 或 CashChecked=false。
// English: one day's three-way reconciliation diff summary (JSON in settlement_diff.diff_json).
// The tri-state fields (unknown side / cash presence) are explicit so "verified" never implies
// "zero unexplained items".
type SettlementDiff struct {
	Day            string   `json:"day"`              // 交易日
	MissingInLocal []string `json:"missing_in_local"` // 券商有、本地无的成交（可 sync_fills 补记）
	ExtraInLocal   []string `json:"extra_in_local"`   // 本地有、券商无的成交（标 phantom 待人工）
	Mismatch       []string `json:"mismatch"`         // 数量/价格/费用不符
	FeeDiff        float64  `json:"fee_diff"`         // 券商费用合计 − 本地费用合计
	CashDiff       float64  `json:"cash_diff"`        // 券商期末现金 − 本地 real_account
	LocalFeeTotal  float64  `json:"local_fee_total"`
	BrokerFeeTotal float64  `json:"broker_fee_total"`
	Mode           string   `json:"mode"` // report_only | sync_fills
	// §501 §SETTLE-TRI-STATE：未知方向成交显式计数与脱敏样本（code|qty|raw_side，≤5 条）。
	// 这些行不参与 Missing/Extra/Mismatch 多重集合，也不计入 BrokerFeeTotal；不自动补账。
	UnknownSideCount   int      `json:"unknown_side_count"`
	UnknownSideSamples []string `json:"unknown_side_samples,omitempty"`
	// §501 现金维度是否真正比对（双 presence 才比较，有效 0 参与差额）；未比对时给出原因。
	CashChecked    bool   `json:"cash_checked"`
	CashSkipReason string `json:"cash_skip_reason,omitempty"`
	// AutoHalted §OPS-MATURITY ④：该日差异是否触发了"自动停单"（false=未触发/只告警）。
	// 单独一列而非进 diff_json——它是"对该次差异做了什么"的处置结论，不是差异本身的事实。
	// English: whether this day's diff triggered the auto-halt (false = alert-only).
	AutoHalted bool `json:"auto_halted"`
}

// ListFillsByDay 返回某账号指定交易日（traded_at 前缀 yyyy-MM-dd）的全部成交，按 traded_at 升序。
// §FILL-AMEND（2026-09-23）：改读 fills_effective 视图。本函数是两处的共同输入——
//   - TodayRealizedPnl（熔断闸的日内已实现盈亏）：它和 /api/qmt/trades 的已实现盈亏必须是
//     同一个数，否则"改判后 trades 页有盈亏、熔断闸仍按 0 算"这种自相矛盾比错账更难查；
//   - 券商交割单三方对账的本地腿：按 代码|方向|数量|价格 事实键与券商成交配对。人工勘误把
//     方向改对之后，本地腿才应该和券商腿对上（改前它恰好报出"本地缺失+本地多余"一对假差异）。
//
// English: lists a user's fills for one trading day (traded_at prefix), ascending by time — read
// through the amendment view so the realized-P&L breaker and the settlement local leg agree with
// the discipline gates.
func (d *DB) ListFillsByDay(userID, day string) ([]RealFill, error) {
	// §C2-VWAP-READ（2026-10-26）：fills 表一直有 VWAP 四列，fills_effective 视图与
	// 本查询此前都没带出来，成交列表永远看不到 VWAP/偏差。补齐读取列。
	rows, err := d.db.Query(`SELECT id, order_id, code, side, price, qty, amount, traded_at,
		COALESCE(signal_id,''), COALESCE(user_id,''), COALESCE(fee,0), COALESCE(stamp_tax,0), COALESCE(serial,''),
		COALESCE(trade_id,''), COALESCE(orig_side,''), COALESCE(amend_id,0),
		COALESCE(market_vwap,0), COALESCE(fill_vwap_premium_pct,0), COALESCE(vwap_source,''), COALESCE(vwap_as_of,'')
		FROM fills_effective WHERE user_id=? AND substr(traded_at,1,10)=? ORDER BY traded_at ASC`, userID, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RealFill
	for rows.Next() {
		var f RealFill
		if err := rows.Scan(&f.ID, &f.OrderID, &f.Code, &f.Side, &f.Price, &f.Qty, &f.Amount,
			&f.TradedAt, &f.SignalID, &f.UserID, &f.Fee, &f.StampTax, &f.Serial,
			&f.TradeID, &f.OrigSide, &f.AmendID,
			&f.MarketVWAP, &f.FillVWAPPremiumPct, &f.VWAPSource, &f.VWAPAsOf); err != nil {
			return nil, err
		}
		f.AmendKey = FillAmendKey(f.TradeID, f.OrderID, f.Code, f.TradedAt, f.Price, f.Qty)
		out = append(out, f)
	}
	return out, rows.Err()
}

// FillKey 成交三方对账的关联键（券商交割流水号优先，缺则退回 order_id+traded_at+side）。
// English: cross-leg fill correlation key — broker serial when present, else order_id+time+side.
func FillKey(f RealFill) string {
	if f.Serial != "" {
		return "s:" + f.Serial
	}
	return "f:" + f.OrderID + "@" + f.TradedAt + "@" + f.Side
}

// SaveSettlementDiff 落一条对账差异（同 (user_id,day) 覆盖）。
// English: persists one day's reconciliation diff (upsert by user+day).
func (d *DB) SaveSettlementDiff(userID string, sd SettlementDiff) error {
	raw, err := json.Marshal(sd)
	if err != nil {
		return err
	}
	_, err = d.db.Exec(`INSERT INTO settlement_diff (user_id, day, diff_json, fee_diff, cash_diff, mode, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id, day) DO UPDATE SET diff_json=excluded.diff_json,
			fee_diff=excluded.fee_diff, cash_diff=excluded.cash_diff, mode=excluded.mode, created_at=excluded.created_at`,
		userID, sd.Day, string(raw), sd.FeeDiff, sd.CashDiff, sd.Mode, cntime.Now().Format("2006-01-02 15:04:05"))
	if err != nil {
		// 无 (user_id,day) 唯一键的旧库：退化为插入（幂等弱，仅在极端迁移期出现）
		if _, err2 := d.db.Exec(`INSERT INTO settlement_diff (user_id, day, diff_json, fee_diff, cash_diff, mode, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, userID, sd.Day, string(raw), sd.FeeDiff, sd.CashDiff, sd.Mode,
			cntime.Now().Format("2006-01-02 15:04:05")); err2 != nil {
			return err2
		}
	}
	return nil
}

// ListSettlementDiffs 返回最近 N 天对账差异（倒序）。
// English: lists recent settlement diffs, newest first.
func (d *DB) ListSettlementDiffs(limit int) ([]SettlementDiff, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := d.db.Query(`SELECT diff_json, COALESCE(auto_halted,0) FROM settlement_diff ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SettlementDiff
	for rows.Next() {
		var raw string
		var autoHalted int
		if err := rows.Scan(&raw, &autoHalted); err != nil {
			return nil, err
		}
		var sd SettlementDiff
		if json.Unmarshal([]byte(raw), &sd) == nil {
			// auto_halted 是独立列（处置结论），以列为准覆盖 JSON 里的值。
			sd.AutoHalted = autoHalted != 0
			out = append(out, sd)
		}
	}
	return out, rows.Err()
}

// UpdateSettlementAutoHalt §OPS-MATURITY ④：把某日对账差异行的"是否已自动停单"标记为 halted。
// 只动处置列、不改差异事实（diff_json）；该行不存在时不做插入（自动停单一定发生在差异已落库之后）。
// English: flips the auto_halted处置 column for one (user, day); never inserts (a halt always
// follows a persisted diff).
func (d *DB) UpdateSettlementAutoHalt(userID, day string, halted bool) error {
	v := 0
	if halted {
		v = 1
	}
	_, err := d.db.Exec(`UPDATE settlement_diff SET auto_halted=? WHERE user_id=? AND day=?`, v, userID, day)
	return err
}

// ApplySettlementFill §WS-B sync_fills 纠偏：补记券商有、本地无的成交（幂等）。
// English: sync_fills reconciliation — backfills a broker-only fill idempotently.
func (d *DB) ApplySettlementFill(f RealFill) error {
	return d.ApplyRealFill(f)
}

// SettlementForeignFills §WS-B 供 sync_fills 判断券商成交是否已在本地：按 (order_id,traded_at,price,qty) 判重。
// English: reports whether a broker fill already exists locally (used by sync_fills).
func (d *DB) FillExists(f RealFill) (bool, error) {
	var n int
	err := d.db.QueryRow(`SELECT COUNT(*) FROM fills WHERE order_id=? AND traded_at=? AND price=? AND qty=?`,
		f.OrderID, f.TradedAt, f.Price, f.Qty).Scan(&n)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// _ 哨兵：确保 settlement_diff 的 (user_id,day) 在旧库无唯一索引时仍可工作（编译期注释）。
// English: compile-time no-op sentinel.
var _ = sql.ErrNoRows
