package store

import "strings"

// orderFillLookupWhere 构造「按成交定位委托行」的 WHERE 片段与参数。
// §REPORT-STAMP（2026-11-19）委托号跨日复用：orders 把当日冲突行改存 <号>@YYYYMMDD，
// 成交回报的 order_id 仍是裸号；裸查会命中旧日同号，导致挂单价/信号价/VWAP 串账。
// 口径：优先按成交日拼 dated 键；裸键只在 created_at 与成交日同日时采信（无成交日时
// 保持旧行为）。user_id 作用域同既有口径（空串或本账号）。
// English: resolve the order row for a fill across cross-day reused broker ids: dated key
// first, bare key only on the fill's own trading day; same user_id scoping as before.
func orderFillLookupWhere(orderID, userID, code, tradedAt string) (string, []any) {
	orderID = strings.TrimSpace(orderID)
	day := buyDateOf(tradedAt)
	validDay := len(day) == 10 && day[4] == '-' && day[7] == '-'
	dated := orderID
	if !strings.Contains(orderID, "@") && validDay {
		dated = orderID + "@" + strings.ReplaceAll(day, "-", "")
	}
	var cond string
	var args []any
	if strings.Contains(orderID, "@") || !validDay {
		cond = `order_id=?`
		args = append(args, orderID)
	} else {
		cond = `(order_id=? OR (order_id=? AND (substr(created_at,1,10)=? OR COALESCE(created_at,'')='')))`
		args = append(args, dated, orderID, day)
	}
	if userID != "" {
		cond += ` AND (user_id='' OR user_id=?)`
		args = append(args, userID)
	}
	// dated 键优先；同候选再按本账号行、代码一致行定序，避免 LIMIT 1 随机命中。
	cond += ` ORDER BY CASE WHEN order_id=? THEN 0 ELSE 1 END,
		CASE WHEN user_id=? THEN 0 ELSE 1 END,
		CASE WHEN code=? THEN 0 ELSE 1 END LIMIT 1`
	args = append(args, dated, userID, code)
	return cond, args
}
