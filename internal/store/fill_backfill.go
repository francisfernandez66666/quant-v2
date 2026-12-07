// fill_backfill.go — §HUANGTAI-P0（2026-12-07）成交证据补录的存储面。
//
// 事故形态：`trade_results` 里有成交、`fills` 里没有（漏回报），成本重放缺股数 ⇒
// `COST_BASIS_UNEXPLAINED` 之后「保留现值」，屏上成本停在一个错数上（000995 的
// 16.480769 就是这么来的）。本文件只做三件事，且都刻意做窄：
//
//  1. `BackfillFill` 补录**一条**成交：按券商成交编号（`trade_id`）与幂等复合键
//     `(order_id,traded_at,price,qty)` 双重去重；`apply=false` 时只判重不写（dry-run）。
//  2. `MissingFillRowsFromTradeResults` 从台账反查「有台账行、没有成交行」的买入成交，
//     作为补录候选——这是不依赖券商导出也能自证的一侧。
//  3. `ApplyBackfilledCost` 补录完成后按 fills 重放成本，**仅当重放股数 == 账上股数**才回写；
//     不相等只报读数（宁可保留现值，也不把缺证据伪装成"算出来了"）。
//
// 纪律：补录**不触碰** `real_positions.qty`（成交回报缺失不等于持仓缺失），也不改
// `anchor_price`（首买锚点是风险线基准，不是成本）。
//
// English: storage layer for one-shot fill backfill — dedupe by broker trade id, dry-run
// by default, and never fabricate a cost when replayed qty != ledger qty.
package store

import (
	"database/sql"
	"fmt"
	"math"
	"strings"
)

// FillBackfillRow 一条待补录成交（来源：券商导出 CSV 或 trade_results 缺行）。
type FillBackfillRow struct {
	OrderID  string  `json:"order_id"`
	Code     string  `json:"code"` // ts_code（6 位 + .SH/.SZ/.BJ）
	Side     string  `json:"side"` // 买入 / 卖出
	Price    float64 `json:"price"`
	Qty      int     `json:"qty"`
	Amount   float64 `json:"amount"`    // 0 = 按 price*qty 推（不编费用）
	TradedAt string  `json:"traded_at"` // yyyy-MM-dd HH:MM:SS
	SignalID string  `json:"signal_id"`
	Fee      float64 `json:"fee"`
	StampTax float64 `json:"stamp_tax"`
	TradeID  string  `json:"trade_id"`
	Serial   string  `json:"serial"`
}

// normalizeFillSide 方向归一：券商导出的「证券买入 / 买 / B / buy」都认；
// 认不出返回空串（**不猜**），调用方据此判无效行。
func normalizeFillSide(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	up := strings.ToUpper(s)
	if strings.Contains(s, "买") || up == "B" || up == "BUY" {
		return "买入"
	}
	if strings.Contains(s, "卖") || up == "S" || up == "SELL" {
		return "卖出"
	}
	return ""
}

// FillTradeIDExists 券商成交编号是否已在册（补录去重的第一把尺）。
// trade_id 是券商全局编号，跨账号唯一——不按 user_id 过滤，避免同一笔成交被两个账号各补一次。
func (d *DB) FillTradeIDExists(tradeID string) (bool, error) {
	return fillTradeIDExists(d.db, tradeID)
}

// fillTradeIDExists 是 FillTradeIDExists 的事务内实现。
func fillTradeIDExists(q fillBackfillExecer, tradeID string) (bool, error) {
	tradeID = strings.TrimSpace(tradeID)
	if tradeID == "" {
		return false, nil
	}
	var n int
	if err := q.QueryRow(`SELECT COUNT(*) FROM fills WHERE trade_id=?`, tradeID).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// FillKeyExists 幂等复合键是否已在册（第二把尺，覆盖券商没给编号的行）。
func (d *DB) FillKeyExists(orderID, tradedAt string, price float64, qty int) (bool, error) {
	return fillKeyExists(d.db, orderID, tradedAt, price, qty)
}

// fillKeyExists 是 FillKeyExists 的事务内实现。
func fillKeyExists(q fillBackfillExecer, orderID, tradedAt string, price float64, qty int) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM fills
		WHERE order_id=? AND traded_at=? AND price=? AND qty=?`,
		orderID, tradedAt, price, qty).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// fillBackfillExecer 让补录在同一份代码里既能跑 *sql.DB（dry-run 只读判重）也能跑 *sql.Tx
// （真写时"插入 + 归属"必须原子，不许留下 user_id=” 的半态）。
type fillBackfillExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

// BackfillFill 补录一条成交（无账号归属的底层形态；命令侧请用 BackfillFillForUser）。
//
// 返回 (inserted, reason, err)：`reason` 是给操作人看的判定，
// 取值 `inserted` / `would_insert` / `trade_id_exists` / `idem_exists` /
// `bad_code` / `bad_side` / `bad_price` / `bad_qty` / `bad_traded_at`。
// `apply=false` 时只判重不写，命中可写的行返回 `would_insert`。
func (d *DB) BackfillFill(f FillBackfillRow, apply bool) (bool, string, error) {
	return backfillFill(d.db, f, "", apply)
}

// backfillFill 补录唯一实现体：userID 非空时直接写进该账号，避免"先写空串再认领"的窗口。
func backfillFill(q fillBackfillExecer, f FillBackfillRow, userID string, apply bool) (bool, string, error) {
	code := strings.TrimSpace(f.Code)
	if !validManualTsCode(code) {
		return false, "bad_code", nil
	}
	side := normalizeFillSide(f.Side)
	if side == "" {
		return false, "bad_side", nil
	}
	if !(f.Price > 0) || math.IsNaN(f.Price) || math.IsInf(f.Price, 0) {
		return false, "bad_price", nil
	}
	if f.Qty <= 0 {
		return false, "bad_qty", nil
	}
	tradedAt := strings.TrimSpace(f.TradedAt)
	// traded_at 必须是带日期的形态（yyyy-MM-dd 开头）：只有 HH:MM:SS 的历史残行
	// 正是本批要修的形态，补录不许再写一条没日期的。
	if len(tradedAt) < 10 || tradedAt[4] != '-' || tradedAt[7] != '-' {
		return false, "bad_traded_at", nil
	}
	amount := f.Amount
	if !(amount > 0) {
		amount = f.Price * float64(f.Qty)
	}
	orderID := strings.TrimSpace(f.OrderID)
	if orderID == "" {
		// 没有委托号时给一个可追溯的占位：`backfill:<trade_id>`，不冒充真实委托号。
		orderID = "backfill:" + strings.TrimSpace(f.TradeID)
		if orderID == "backfill:" {
			orderID = "backfill:manual"
		}
	}
	signalID := strings.TrimSpace(f.SignalID)
	kind := SignalKindOf(signalID)
	source := SignalPriceMissing

	// 第一把尺：券商成交编号。命中即弃权（幂等，且不让同一笔成交被补两次）。
	exists, err := fillTradeIDExists(q, f.TradeID)
	if err != nil {
		return false, "check_failed", err
	}
	if exists {
		return false, "trade_id_exists", nil
	}
	// 第二把尺：委托号 + 时间 + 价 + 量（与 idx_fills_idem 同口径）。
	//
	// 只在**没有券商成交编号**时才用：有了 trade_id 时它是唯一权威——同一秒同价同量的
	// 多笔成交在券商侧是合法的（皇台 000995 12-03 14:43:28 就有 100/100/100/400 四笔），
	// 拿幂等复合键去挡会把其中一笔判成重复，重放永远差 100 股（本批现场就是这样）。
	// idx_fills_idem_notid_v2 也只在 trade_id 为空时生效，两处口径必须一致。
	if strings.TrimSpace(f.TradeID) == "" {
		exists, err = fillKeyExists(q, orderID, tradedAt, f.Price, f.Qty)
		if err != nil {
			return false, "check_failed", err
		}
		if exists {
			return false, "idem_exists", nil
		}
	}
	if !apply {
		return false, "would_insert", nil
	}
	res, err := q.Exec(`INSERT OR IGNORE INTO fills
		(order_id, code, side, price, qty, amount, traded_at, signal_id, user_id,
		 fee, stamp_tax, serial, trade_id, signal_kind, signal_price_source)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		orderID, code, side, f.Price, f.Qty, amount, tradedAt, signalID, userID,
		f.Fee, f.StampTax, f.Serial, strings.TrimSpace(f.TradeID), kind, source)
	if err != nil {
		return false, "insert_failed", err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, "insert_failed", err
	}
	if n == 0 {
		// 唯一索引兜住了（并发/重跑），与"已在册"同义。
		return false, "idem_exists", nil
	}
	return true, "inserted", nil
}

// BackfillFillForUser 是 BackfillFill 的账号级入口：真写时「插入 + 归属」在同一事务内完成，
// 成交必须归属明确，不许再落 user_id=” 的全局桶（dry-run 不开事务，只读判重）。
func (d *DB) BackfillFillForUser(userID string, f FillBackfillRow, apply bool) (bool, string, error) {
	if strings.TrimSpace(userID) == "" {
		return false, "bad_user", fmt.Errorf("user_id 为空：拒绝无归属补录")
	}
	if !apply {
		return backfillFill(d.db, f, userID, false)
	}
	tx, err := d.db.Begin()
	if err != nil {
		return false, "begin_failed", err
	}
	defer tx.Rollback()
	inserted, reason, err := backfillFill(tx, f, userID, true)
	if err != nil {
		return false, reason, err
	}
	if !inserted {
		return false, reason, nil
	}
	if err := tx.Commit(); err != nil {
		return false, "commit_failed", err
	}
	return true, reason, nil
}

// MissingFillRowsFromTradeResults 从台账反查「有买入台账行、但 fills 里没有同 trade_id 行」的成交。
// 只取买入行（trade_results 的颗粒度就是买入成交），按 trade_id 去重（同编号多行只取最早一笔）。
func (d *DB) MissingFillRowsFromTradeResults(userID, code string) ([]FillBackfillRow, error) {
	if err := d.ensureTradeResults(); err != nil {
		return nil, err
	}
	rows, err := d.db.Query(`SELECT t.order_id, t.trade_id, t.signal_id, t.code, t.price, t.qty,
			t.amount, t.fee, t.stamp_tax, t.traded_at
		FROM trade_results t
		WHERE t.user_id=? AND t.code=?
		  AND TRIM(COALESCE(t.trade_id,'')) <> ''
		  AND NOT EXISTS (SELECT 1 FROM fills f WHERE f.trade_id = t.trade_id)
		ORDER BY t.traded_at ASC, t.fill_id ASC`, userID, code)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]FillBackfillRow, 0, 8)
	seen := map[string]bool{}
	for rows.Next() {
		var r FillBackfillRow
		if err := rows.Scan(&r.OrderID, &r.TradeID, &r.SignalID, &r.Code, &r.Price, &r.Qty,
			&r.Amount, &r.Fee, &r.StampTax, &r.TradedAt); err != nil {
			return nil, err
		}
		key := strings.TrimSpace(r.TradeID)
		if key != "" {
			if seen[key] {
				// 台账里同 trade_id 的重复行（000995 的 fill 383 与 367 就是这种）只补一次。
				continue
			}
			seen[key] = true
		}
		r.Side = "买入"
		out = append(out, r)
	}
	return out, rows.Err()
}

// BackfillCostOutcome 补录后的成本回写读数（给命令输出与人工核对用）。
type BackfillCostOutcome struct {
	CostBefore float64 `json:"cost_before"`
	CostAfter  float64 `json:"cost_after"`
	LedgerQty  int     `json:"ledger_qty"`
	ReplayQty  int     `json:"replay_qty"`
	ReplayOK   bool    `json:"replay_ok"`
	Written    bool    `json:"written"`
	Reason     string  `json:"reason"`
}

// ApplyBackfilledCost 补录后按 fills 重放成本，仅当重放股数 == 账上股数才回写。
//
// 这是 §304 ⑨ 的同一个口径（成本只由 fills 重放得出），不新开第二份算法：
// 回写值与屏上巡检值都来自 `replayCostBasisDetailed`。
func (d *DB) ApplyBackfilledCost(userID, code string) (BackfillCostOutcome, error) {
	return d.backfillCost(userID, code, true)
}

// PreviewBackfilledCost 是 ApplyBackfilledCost 的只读形态（dry-run 用）：判定与读数同源，
// 只是不写库。让操作人在 -apply 之前就能看到"补完会得到哪个成本"。
func (d *DB) PreviewBackfilledCost(userID, code string) (BackfillCostOutcome, error) {
	return d.backfillCost(userID, code, false)
}

// backfillCost 成本回写的唯一实现体（apply=false 只算不写）。
func (d *DB) backfillCost(userID, code string, apply bool) (BackfillCostOutcome, error) {
	var out BackfillCostOutcome
	var ledgerQty int
	var curCost float64
	err := d.db.QueryRow(`SELECT COALESCE(qty,0), COALESCE(cost_price,0) FROM real_positions
		WHERE ts_code=? AND (user_id='' OR user_id=?) ORDER BY user_id=? DESC LIMIT 1`,
		code, userID, userID).Scan(&ledgerQty, &curCost)
	if err == sql.ErrNoRows {
		out.Reason = "no_position"
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.CostBefore = curCost
	out.LedgerQty = ledgerQty
	det, err := replayCostBasisDetailed(d.db, userID, code)
	if err != nil {
		return out, err
	}
	out.CostAfter = det.Cost
	out.ReplayQty = det.HeldQty
	out.ReplayOK = det.OK
	if !det.OK || det.HeldQty <= 0 {
		out.Reason = "replay_not_ok"
		return out, nil
	}
	if det.HeldQty != ledgerQty {
		// 缺证据：重放股数与账上股数不等 ⇒ 保留现值（与写口 §COST-BASIS 同判据）。
		out.Reason = "qty_mismatch"
		return out, nil
	}
	if math.Abs(curCost-det.Cost) < 1e-9 {
		out.Reason = "already_equal"
		return out, nil
	}
	if !apply {
		out.Reason = "would_write"
		return out, nil
	}
	if _, err := d.db.Exec(`UPDATE real_positions SET cost_price=?, amount=?
		WHERE ts_code=? AND (user_id='' OR user_id=?)`,
		det.Cost, det.Cost*float64(det.HeldQty), code, userID); err != nil {
		return out, err
	}
	out.Written = true
	out.Reason = "written"
	return out, nil
}
