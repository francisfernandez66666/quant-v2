// fill_backfill_20261207_test.go — §HUANGTAI-P0（2026-12-07）成交补录的行为锁。
//
// 三件事（对应方案 §3.3 的 A0-1/A0-2/A0-3）：
//   - 补齐缺失成交后，fills 重放股数回到账上股数，成本回到含费真值；
//   - dry-run 一个字节都不写，且判定与真写同源；
//   - 同一 trade_id 只入账一次（重复调用/重复台账行都只补一笔）。
package store

import (
	"math"
	"testing"
)

// TestFillBackfillReplayRestoresCost A0-1/A0-2：缺两笔成交 ⇒ 重放股数少 600；
// 补录后股数=4000、成本=16.6934375（fee=0），且只有"重放股数==账上股数"才回写。
func TestFillBackfillReplayRestoresCost(t *testing.T) {
	db := testDB(t)
	uid := "u_huangtai"
	code := "000995.SZ"

	// 已入账的成交（漏回报之后的形态）：
	//   买 1400@15.97（12-03，原本 1500 里缺了 100）
	//   买 2000@16.98（12-04，原本 2500 里缺了 500）
	//   卖 1000@16.53（12-07 09:35 的止盈腿）
	//   买 1000@16.97（12-07 卖出后回买）
	// 补齐缺失的两笔后，按 WeightedCost 重放 = 66773.75/4000 = 16.6934375（fee=0，见方案 §3.1）。
	chain := []RealFill{
		{OrderID: "o1", Code: code, Side: "买入", Price: 15.97, Qty: 1400, TradedAt: "2026-12-03 14:43:28", UserID: uid, TradeID: "106000000000001"},
		{OrderID: "o2", Code: code, Side: "买入", Price: 16.98, Qty: 2000, TradedAt: "2026-12-04 10:34:34", UserID: uid, TradeID: "106000000000002"},
		{OrderID: "o3", Code: code, Side: "卖出", Price: 16.53, Qty: 1000, TradedAt: "2026-12-07 09:35:35", UserID: uid, TradeID: "106000000000003"},
		{OrderID: "o4", Code: code, Side: "买入", Price: 16.97, Qty: 1000, TradedAt: "2026-12-07 10:30:00", UserID: uid, TradeID: "106000000000004"},
	}
	for _, f := range chain {
		if err := db.ApplyRealFill(f); err != nil {
			t.Fatalf("apply fill %s: %v", f.OrderID, err)
		}
	}
	// 台账里保留两笔"有台账行、没有成交行"的漏回报（000995 的 fill 367 与 404）。
	if _, err := db.db.Exec(`INSERT INTO trade_results
		(user_id, fill_id, order_id, trade_id, signal_id, code, name, strategy, day, price, qty, amount,
		 fee, stamp_tax, limit_price, matched_qty, status, traded_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		uid, 367, "o367", "106000054162605", "", code, "皇台酒业", "manual", "2026-12-03",
		15.97, 100, 1597.0, 0, 0, 0, 0, "open", "2026-12-03 14:43:28", "2026-12-03 14:43:28"); err != nil {
		t.Fatalf("seed trade_results 367: %v", err)
	}

	// 柜台回报的持仓是真值 4000（漏的只是成交回报，不是持仓）：这正是
	// "重放 3400 ≠ 账上 4000 ⇒ 保留现值"的现场形态，也是补录存在的理由。
	if _, err := db.db.Exec(`UPDATE real_positions SET qty=4000, amount=? WHERE ts_code=? AND user_id=?`,
		4000*16.480769, code, uid); err != nil {
		t.Fatalf("pin ledger qty: %v", err)
	}

	// 缺证据时重放股数必须少于账上股数（这正是 §COST-BASIS 保留现值的原因）。
	if _, qty, ok, err := db.RecomputeCostBasis(uid, code); err != nil || !ok || qty != 3400 {
		t.Fatalf("缺两笔时重放股数应为 3400，got qty=%d ok=%v err=%v", qty, ok, err)
	}
	// 补录前预览：重放股数与账上不等 ⇒ 不许回写（保留现值）。
	if prev, err := db.PreviewBackfilledCost(uid, code); err != nil || prev.Reason != "qty_mismatch" {
		t.Fatalf("补录前预览应判 qty_mismatch，got %+v err=%v", prev, err)
	}

	// dry-run：判定 would_insert，且一行都不写。
	row367 := FillBackfillRow{OrderID: "o367", Code: code, Side: "买入", Price: 15.97, Qty: 100,
		TradedAt: "2026-12-03 14:43:28", TradeID: "106000054162605"}
	if inserted, reason, err := db.BackfillFillForUser(uid, row367, false); err != nil || inserted || reason != "would_insert" {
		t.Fatalf("dry-run 应只判 would_insert，got inserted=%v reason=%s err=%v", inserted, reason, err)
	}
	if exists, _ := db.FillTradeIDExists("106000054162605"); exists {
		t.Fatalf("dry-run 不许写库")
	}

	// 台账反查应只给出缺的那一笔（另一笔已在 fills 里）。
	missing, err := db.MissingFillRowsFromTradeResults(uid, code)
	if err != nil {
		t.Fatalf("missing query: %v", err)
	}
	if len(missing) != 1 || missing[0].TradeID != "106000054162605" {
		t.Fatalf("台账反查应只命中 106000054162605，got %+v", missing)
	}

	// 真补两笔（367 来自台账；404 来自券商导出形态）。
	if _, reason, err := db.BackfillFillForUser(uid, row367, true); err != nil || reason != "inserted" {
		t.Fatalf("补 367 失败: reason=%s err=%v", reason, err)
	}
	row404 := FillBackfillRow{OrderID: "o404", Code: code, Side: "买入", Price: 16.98, Qty: 500,
		TradedAt: "2026-12-04 10:34:34", TradeID: "106000026531001"}
	if _, reason, err := db.BackfillFillForUser(uid, row404, true); err != nil || reason != "inserted" {
		t.Fatalf("补 404 失败: reason=%s err=%v", reason, err)
	}

	out, err := db.ApplyBackfilledCost(uid, code)
	if err != nil {
		t.Fatalf("apply cost: %v", err)
	}
	if !out.Written || out.Reason != "written" {
		t.Fatalf("补齐后应回写成本，got %+v", out)
	}
	if out.ReplayQty != 4000 || out.LedgerQty != 4000 {
		t.Fatalf("重放/账上股数都应为 4000，got %+v", out)
	}
	want := 66773.75 / 4000.0 // 16.6934375
	if math.Abs(out.CostAfter-want) > 1e-9 {
		t.Fatalf("成本应为 %.7f，got %.7f", want, out.CostAfter)
	}
	p, err := db.RealPositionByCodeForUser(uid, code)
	if err != nil {
		t.Fatalf("read position: %v", err)
	}
	if math.Abs(p.CostPrice-want) > 1e-9 {
		t.Fatalf("屏上成本必须等于重放值：%.7f vs %.7f", p.CostPrice, want)
	}
	if math.Abs(p.Amount-want*4000) > 1e-6 {
		t.Fatalf("amount 必须 = 成本 × 数量，got %.4f", p.Amount)
	}
}

// TestFillBackfillDedupByTradeID A0-3：同一 trade_id 只入账一次（重复调用与台账重复行都不重复补）。
func TestFillBackfillDedupByTradeID(t *testing.T) {
	db := testDB(t)
	uid := "u_dedup"
	code := "600000.SH"
	row := FillBackfillRow{OrderID: "o1", Code: code, Side: "买入", Price: 10, Qty: 100,
		TradedAt: "2026-12-07 10:00:00", TradeID: "T-DUP-1"}
	if _, reason, err := db.BackfillFillForUser(uid, row, true); err != nil || reason != "inserted" {
		t.Fatalf("首次补录失败: %s %v", reason, err)
	}
	if _, reason, err := db.BackfillFillForUser(uid, row, true); err != nil || reason != "trade_id_exists" {
		t.Fatalf("重复补录应被 trade_id 挡住，got %s %v", reason, err)
	}
	var n int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM fills WHERE trade_id=?`, "T-DUP-1").Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("同 trade_id 只许一行，got %d", n)
	}
}

// TestFillBackfillRejectsUndatedAndBadCode 负锁：只有时间没有日期的行、无后缀代码都不许入账。
func TestFillBackfillRejectsUndatedAndBadCode(t *testing.T) {
	db := testDB(t)
	uid := "u_bad"
	bad := []struct {
		row    FillBackfillRow
		reason string
	}{
		{FillBackfillRow{Code: "600000.SH", Side: "买入", Price: 10, Qty: 100, TradedAt: "10:00:00"}, "bad_traded_at"},
		{FillBackfillRow{Code: "600000", Side: "买入", Price: 10, Qty: 100, TradedAt: "2026-12-07 10:00:00"}, "bad_code"},
		{FillBackfillRow{Code: "600000.SH", Side: "未知", Price: 10, Qty: 100, TradedAt: "2026-12-07 10:00:00"}, "bad_side"},
	}
	for _, c := range bad {
		if inserted, reason, err := db.BackfillFillForUser(uid, c.row, true); err != nil || inserted || reason != c.reason {
			t.Fatalf("%s: got inserted=%v reason=%s err=%v", c.reason, inserted, reason, err)
		}
	}
}

// TestFillBackfillSameSecondDifferentTradeIDs §HUANGTAI P0 现场形态：
// 券商在同一秒可能有多笔同价同量的成交（000995 12-03 14:43:28 就有 100/100/100/400）。
// 有 trade_id 时它才是唯一权威；拿 (order_id, traded_at, price, qty) 去挡会把其中一笔
// 判成重复，重放永远差股数——本批在生产 dry-run 时正是这么被挡住的。
func TestFillBackfillSameSecondDifferentTradeIDs(t *testing.T) {
	db := testDB(t)
	uid := "u_same_second"
	code := "000995.SZ"

	seed := []RealFill{
		{OrderID: "o1", Code: code, Side: "买入", Price: 15.97, Qty: 100,
			TradedAt: "2026-12-03 14:43:28", UserID: uid, TradeID: "106000054160722"},
		{OrderID: "o1", Code: code, Side: "买入", Price: 15.97, Qty: 100,
			TradedAt: "2026-12-03 14:43:28", UserID: uid, TradeID: "106000054162605"},
	}
	for _, f := range seed {
		if err := db.ApplyRealFill(f); err != nil {
			t.Fatalf("seed fill %s: %v", f.TradeID, err)
		}
	}
	// 第三笔：同一秒、同一委托号、同价同量，但 trade_id 是新的 ⇒ 必须补进去。
	row := FillBackfillRow{OrderID: "o1", Code: code, Side: "买入", Price: 15.97, Qty: 100,
		TradedAt: "2026-12-03 14:43:28", TradeID: "106000054162684"}
	if inserted, reason, err := db.BackfillFillForUser(uid, row, true); err != nil || !inserted || reason != "inserted" {
		t.Fatalf("同秒不同 trade_id 的新成交必须补入，got inserted=%v reason=%s err=%v", inserted, reason, err)
	}
	// 同一 trade_id 再来一次 ⇒ 只认编号，判 trade_id_exists。
	if inserted, reason, err := db.BackfillFillForUser(uid, row, true); err != nil || inserted || reason != "trade_id_exists" {
		t.Fatalf("重复 trade_id 必须只入账一次，got inserted=%v reason=%s err=%v", inserted, reason, err)
	}
}
