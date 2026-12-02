package store

import (
	"testing"
)

// TestFillsIdemKeyIncludesUser A3-6：两账号同委托号/同成交口径必须各留一笔；
// 同账号重放仍被唯一索引挡住（幂等保护没有因为加 uid 而失效）。
func TestFillsIdemKeyIncludesUser(t *testing.T) {
	db := testDB(t)
	insert := func(uid string) error {
		_, err := db.db.Exec(`INSERT INTO fills(order_id, code, side, price, qty, amount, traded_at, user_id)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?)`, "ORD-SAME", "600000.SH", "买入", 10.0, 100,
			1000.0, "2026-12-02 10:00:00", uid)
		return err
	}
	if err := insert("u_a"); err != nil {
		t.Fatalf("first account insert: %v", err)
	}
	if err := insert("u_b"); err != nil {
		t.Fatalf("second account must keep its own fill: %v", err)
	}
	if err := insert("u_a"); err == nil {
		t.Fatal("same-account replay must still be rejected by the unique index")
	}
	var n int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM fills WHERE order_id='ORD-SAME'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("want 2 fills across accounts, got %d err=%v", n, err)
	}
}
