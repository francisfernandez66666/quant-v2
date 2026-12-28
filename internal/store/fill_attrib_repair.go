// fill_attrib_repair.go — 成交归因历史回填的读写面（§FILL-ATTRIB-T0）。
//
// 只给 cmd/trade-results-repair 使用：读候选行走只读连接（QueryRows），
// 写回四列按批次各自事务提交（不做外层嵌套事务），台账重放转调
// RebuildTradeResultsForCode（自带 BEGIN/COMMIT）。
package store

import (
	"fmt"
	"strings"
)

// FillAttribCandidate 一条待归因/待修复的成交候选行（fills 原文 + 当前归因四列）。
type FillAttribCandidate struct {
	FillID            int64
	UserID            string
	Code              string
	Side              string
	TradedAt          string
	Remark            string
	OrderID           string
	TradeID           string
	SignalID          string
	SignalKind        string
	SignalLabel       string
	SignalPriceSource string
}

// FillAttribUpdate 一批 fills 归因列写回项（rollback 复用同一形状）。
type FillAttribUpdate struct {
	FillID            int64  `json:"fill_id"`
	UserID            string `json:"user_id"`
	Code              string `json:"code"`
	SignalID          string `json:"signal_id"`
	SignalKind        string `json:"signal_kind"`
	SignalLabel       string `json:"signal_label"`
	SignalPriceSource string `json:"signal_price_source"`
}

// ListFillAttribCandidates 读取候选成交：空 signal_id 或旧 bug 写出的 `buy:<码>:做T...`。
// users 为空表示全部用户（由调用方参数校验闸约束）；code 非空再按代码过滤。
func (d *DB) ListFillAttribCandidates(users []string, code string) ([]FillAttribCandidate, error) {
	var sb strings.Builder
	sb.WriteString(`SELECT id,
		COALESCE(user_id,'') AS user_id, COALESCE(code,'') AS code, COALESCE(side,'') AS side,
		COALESCE(traded_at,'') AS traded_at, COALESCE(signal_remark,'') AS signal_remark,
		COALESCE(order_id,'') AS order_id, COALESCE(trade_id,'') AS trade_id,
		COALESCE(signal_id,'') AS signal_id, COALESCE(signal_kind,'') AS signal_kind,
		COALESCE(signal_label,'') AS signal_label,
		COALESCE(signal_price_source,'') AS signal_price_source
		FROM fills
		WHERE (signal_id IS NULL OR signal_id = '' OR signal_id LIKE 'buy:%:做T%')`)
	// 只统计未归因的做T买入行；按 userID 过滤时动态拼占位符，避免字符串拼接注入。
	args := make([]any, 0, len(users)+1)
	if len(users) > 0 {
		sb.WriteString(` AND user_id IN (`)
		for i, u := range users {
			if i > 0 {
				sb.WriteString(",")
			}
			sb.WriteString("?")
			args = append(args, u)
		}
		sb.WriteString(`)`)
	}
	if strings.TrimSpace(code) != "" {
		sb.WriteString(` AND code = ?`)
		args = append(args, strings.TrimSpace(code))
	}
	sb.WriteString(` ORDER BY id`)
	rows, err := d.QueryRows(sb.String(), args...)
	if err != nil {
		return nil, err
	}
	out := make([]FillAttribCandidate, 0, len(rows))
	for _, r := range rows {
		out = append(out, FillAttribCandidate{
			FillID:            asInt64(r["id"]),
			UserID:            asString(r["user_id"]),
			Code:              asString(r["code"]),
			Side:              asString(r["side"]),
			TradedAt:          asString(r["traded_at"]),
			Remark:            asString(r["signal_remark"]),
			OrderID:           asString(r["order_id"]),
			TradeID:           asString(r["trade_id"]),
			SignalID:          asString(r["signal_id"]),
			SignalKind:        asString(r["signal_kind"]),
			SignalLabel:       asString(r["signal_label"]),
			SignalPriceSource: asString(r["signal_price_source"]),
		})
	}
	return out, nil
}

// CountTradeResultRows 只读统计某 (user, code) 的台账行/卖出腿行数，用于 dry-run 预计影响。
// 表不存在（旧库/未重放）返回 0，不报错。
func (d *DB) CountTradeResultRows(userID, code string) (results, legs int64, err error) {
	if userID == "" || code == "" {
		return 0, 0, fmt.Errorf("scopedRead: empty user_id/code refused")
	}
	if rows, qerr := d.QueryRows(`SELECT COUNT(*) AS n FROM trade_results WHERE user_id=? AND code=?`, userID, code); qerr == nil && len(rows) > 0 {
		results = asInt64(rows[0]["n"])
	}
	if rows, qerr := d.QueryRows(`SELECT COUNT(*) AS n FROM trade_result_legs WHERE user_id=? AND code=?`, userID, code); qerr == nil && len(rows) > 0 {
		legs = asInt64(rows[0]["n"])
	}
	return results, legs, nil
}

// UpdateFillAttribBatch 原子写回一批 fills 的归因四列（每批独立事务，禁止外层嵌套）。
// 不改 signal_price / 成交价量；按 fill_id + user_id 限定防越界。
func (d *DB) UpdateFillAttribBatch(items []FillAttribUpdate) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	done := 0
	for _, it := range items {
		if it.FillID <= 0 || it.UserID == "" {
			return done, fmt.Errorf("fill attrib update: invalid fill_id/user_id")
		}
		res, err := tx.Exec(`UPDATE fills SET signal_id=?, signal_kind=?, signal_label=?, signal_price_source=?
			WHERE id=? AND user_id=?`,
			it.SignalID, it.SignalKind, it.SignalLabel, it.SignalPriceSource, it.FillID, it.UserID)
		if err != nil {
			return done, err
		}
		n, _ := res.RowsAffected()
		done += int(n)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return done, nil
}

func asString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	return fmt.Sprint(v)
}

// asInt64 在 SQLite 驱动可能返回 int64/int/float64/string 时统一转整型，无法转换则归零而不 panic。
func asInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	case []byte:
		var n int64
		_, _ = fmt.Sscan(string(x), &n)
		return n
	case string:
		var n int64
		_, _ = fmt.Sscan(x, &n)
		return n
	}
	return 0
}
