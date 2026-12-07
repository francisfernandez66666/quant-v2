// fills_same_second_20261207_test.go — §HUANGTAI-P0（2026-12-07）同秒多笔成交的存活锁。
//
// 真缺陷：启动迁移按 (order_id, traded_at, price, qty) 去重、不看 trade_id，把券商在
// 同一秒拆出的多笔同价同量成交删成一条。现场 000995 重启后 500 股卖出直接消失，
// 重放股数从 4000 掉到 3900，成本回写被判 qty_mismatch。
// 本文件锁两件事：
//  1. 有 trade_id 的同秒多笔（不同编号）重启后**全部存活**；
//  2. 没有 trade_id 的历史重复行仍会被清成一条（旧保护不许一起丢）。
package store

import (
	"path/filepath"
	"testing"
)

func TestSameSecondFillsWithTradeIDsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "same.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	seed := []RealFill{
		{OrderID: "o1", Code: "000995.SZ", Side: "买入", Price: 15.97, Qty: 100,
			TradedAt: "2026-12-03 14:43:28", UserID: "u1", TradeID: "106000054160722"},
		{OrderID: "o1", Code: "000995.SZ", Side: "买入", Price: 15.97, Qty: 100,
			TradedAt: "2026-12-03 14:43:28", UserID: "u1", TradeID: "106000054162605"},
		{OrderID: "o1", Code: "000995.SZ", Side: "买入", Price: 15.97, Qty: 100,
			TradedAt: "2026-12-03 14:43:28", UserID: "u1", TradeID: "106000054162684"},
	}
	for _, f := range seed {
		if err := db.ApplyRealFill(f); err != nil {
			t.Fatalf("seed %s: %v", f.TradeID, err)
		}
	}
	db.Close()

	// 重开 ⇒ 迁移再跑一遍；三笔不同 trade_id 的同秒成交必须都在。
	db2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()
	var n int
	if err := db2.db.QueryRow(`SELECT COUNT(*) FROM fills WHERE code='000995.SZ'`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 3 {
		t.Fatalf("同秒不同 trade_id 的三笔成交必须全部存活，got %d", n)
	}
}

func TestSameSecondFillsWithoutTradeIDStillDeduped(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "notid.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// 先摘掉部分唯一索引，才能造出"历史重复行"（迁移必须自己能清掉它们）。
	if _, err := db.db.Exec(`DROP INDEX IF EXISTS idx_fills_idem_notid_v2`); err != nil {
		t.Fatalf("drop index: %v", err)
	}
	for i := 0; i < 2; i++ {
		if _, err := db.db.Exec(`INSERT INTO fills
			(order_id, code, side, price, qty, amount, traded_at, user_id, trade_id)
			VALUES ('o2','000995.SZ','买入',15.97,100,1597,'2026-12-03 14:43:28','u1','')`); err != nil {
			t.Fatalf("seed notid %d: %v", i, err)
		}
	}
	db.Close()

	db2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()
	var n int
	if err := db2.db.QueryRow(`SELECT COUNT(*) FROM fills WHERE order_id='o2'`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("无 trade_id 的历史重复行仍须去重为 1，got %d", n)
	}
}
