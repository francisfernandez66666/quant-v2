// fill_order.go — §CANONICAL-FILL-REPLAY 单一成交排序口径（2026-12-31）。
//
// 所有方向敏感的 read-side 重放（成本、trade_results、守恒）共用同一排序：
//
//	traded_at → 已验证的券商数字 trade_id → fills.id（仅作稳定展示 tie-break）。
//
// 关键纪律：绝不把 SQLite `CAST('abc' AS INTEGER) == 0` 伪称为券商顺序证据。
// 非数字/缺失/重复 trade_id 在同秒内出现时，CanonicalOrderProven 返回 false，
// 调用方把该账户/股票标为账务 unknown，而不是猜一个先后顺序。
package store

import (
	"sort"
	"strings"
)

// CanonicalTradeIDNumericExpr 判断 trade_id 是否为纯数字券商编号（空白不算）。
const CanonicalTradeIDNumericExpr = "CASE WHEN trim(COALESCE(trade_id,'')) <> '' " +
	"AND trim(trade_id) NOT GLOB '*[^0-9]*' THEN 1 ELSE 0 END"

// CanonicalFillOrder 为所有方向敏感重放共用的唯一 ORDER BY 片段。
// 非数字 trade_id 排 NULL，不参与数字序号比较，只由 fills.id 稳定展示。
const CanonicalFillOrder = "ORDER BY traded_at, " +
	"CASE WHEN " + CanonicalTradeIDNumericExpr + " = 1 " +
	"THEN CAST(trim(trade_id) AS INTEGER) ELSE NULL END, id"

// CanonicalFillRow 仅需时间 + 券商编号即可判定同秒顺序是否可证。
type CanonicalFillRow struct {
	TradedAt string
	TradeID  string
}

// IsCanonicalNumericTradeID 判断是否为纯 ASCII 数字券商编号。
// 业务含义：只有确认属于数字编号命名空间的 trade_id 才配当同秒先后证据，
// 绝不用 SQLite CAST('abc' AS INTEGER)==0 伪造券商顺序。
func IsCanonicalNumericTradeID(id string) bool {
	s := strings.TrimSpace(id)
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// CanonicalOrderProven 判断同秒组内是否存在可证的唯一数字 trade_id 顺序。
// 任一同秒组含非数字/缺失/重复 trade_id 即返回 false（顺序 unknown，不伪称有序）。
func CanonicalOrderProven(rows []CanonicalFillRow) bool {
	type item struct {
		day string
		id  string
	}
	buckets := map[string][]item{}
	for _, r := range rows {
		sec := r.TradedAt
		if len(sec) > 19 {
			sec = sec[:19]
		}
		buckets[sec] = append(buckets[sec], item{day: r.TradedAt, id: strings.TrimSpace(r.TradeID)})
	}
	secs := make([]string, 0, len(buckets))
	for k := range buckets {
		secs = append(secs, k)
	}
	sort.Strings(secs)
	for _, sec := range secs {
		group := buckets[sec]
		if len(group) < 2 {
			continue
		}
		seen := map[string]bool{}
		for _, it := range group {
			if !IsCanonicalNumericTradeID(it.id) || seen[it.id] {
				return false
			}
			seen[it.id] = true
		}
	}
	return true
}

// CanonicalFillOrderProven 暴露给 server 层只读账户/代码的同秒顺序证据。
func (d *DB) CanonicalFillOrderProven(userID, code string) (bool, error) {
	return CanonicalReplayProven(d.db, userID, code)
}

// ReplayPositionQtyOnDay 从活动 checkpoint + 规范顺序 fills 重算指定交易日 EOD 股数。
// checkpoint 缺失、覆盖不到当日或顺序不可证时返回 ok=false（不猜历史市值）。
func (d *DB) ReplayPositionQtyOnDay(userID, code, day string) (int, bool, error) {
	cp, err := d.ActiveCheckpointFor(userID, code)
	if err != nil || cp.AsOf > day {
		return 0, false, nil
	}
	proven, err := CanonicalReplayProven(d.db, userID, code)
	if err != nil || !proven {
		return 0, false, err
	}
	rows, err := d.db.Query(`SELECT side, qty FROM fills_effective
		WHERE user_id=? AND code=? AND traded_at > ? AND substr(traded_at,1,10) <= ? `+
		CanonicalFillOrder, userID, code, cp.AsOf+"T23:59:59", day)
	if err != nil {
		return 0, false, err
	}
	defer rows.Close()
	qty := cp.Qty
	for rows.Next() {
		var side string
		var fqty int
		if err := rows.Scan(&side, &fqty); err != nil {
			return 0, false, err
		}
		if fqty <= 0 {
			return 0, false, nil
		}
		if strings.Contains(side, "买") || strings.EqualFold(side, "buy") {
			qty += fqty
		} else if strings.Contains(side, "卖") || strings.EqualFold(side, "sell") {
			qty -= fqty
			if qty < 0 {
				return 0, false, nil
			}
		} else {
			return 0, false, nil
		}
	}
	return qty, true, rows.Err()
}

// CanonicalReplayProven 从 fills 读指定账户/代码的顺序证据；空/单笔视为可证。
func CanonicalReplayProven(q rowQueryer, userID, code string) (bool, error) {
	rows, err := q.Query(
		`SELECT traded_at, COALESCE(trade_id,'') FROM fills
		 WHERE code = ? AND (user_id = '' OR user_id = ?)`, code, userID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var items []CanonicalFillRow
	for rows.Next() {
		var r CanonicalFillRow
		if err := rows.Scan(&r.TradedAt, &r.TradeID); err != nil {
			return false, err
		}
		items = append(items, r)
	}
	return CanonicalOrderProven(items), rows.Err()
}
