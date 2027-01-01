// conservation_scope_20270101_test.go -- WP7/WQ3 账号范围锁：
//   1) 守恒报告的 applied_amendments 只统计本账号（含 legacy 空归属）；
//   2) 遗留空归属 fills 不得改变任何账号的成本重放结果（P1-LEGACY-FILL-SCOPE）。
package store

import (
	"math"
	"testing"
)

func TestConservationAppliedAmendmentsScopedToAccount(t *testing.T) {
	db := newConservationDB(t)
	mk := func(uid, code, oid, tid string) {
		f := RealFill{OrderID: oid, Code: code, Name: "x", Side: "买入",
			Price: 10.0, Qty: 100, Amount: 1000, TradedAt: "2026-09-22 10:00:00",
			SignalID: "buy:" + code + ":" + uid, TradeID: tid, UserID: uid}
		if err := db.ApplyRealFill(f); err != nil {
			t.Fatalf("seed %s: %v", uid, err)
		}
		var id int64
		if err := db.db.QueryRow(`SELECT id FROM fills WHERE trade_id=?`, tid).Scan(&id); err != nil {
			t.Fatalf("lookup %s: %v", tid, err)
		}
		am, err := db.CreateFillAmendment(id, "卖出", "scope-test", "boss")
		if err != nil {
			t.Fatalf("amend %s: %v", uid, err)
		}
		if _, err := db.ApplyFillAmendment(am.ID, "boss"); err != nil {
			t.Fatalf("apply %s: %v", uid, err)
		}
	}
	mk("u_a", "600001.SH", "OA", "TA")
	mk("u_b", "600002.SH", "OB", "TB")
	ra, err := db.CheckBookConservation("u_a", "2026-09-22", 0)
	if err != nil {
		t.Fatalf("check a: %v", err)
	}
	if ra.AppliedAmendments != 1 {
		t.Fatalf("u_a applied_amendments=%d, want 1", ra.AppliedAmendments)
	}
	rb, err := db.CheckBookConservation("u_b", "2026-09-22", 0)
	if err != nil {
		t.Fatalf("check b: %v", err)
	}
	if rb.AppliedAmendments != 1 {
		t.Fatalf("u_b applied_amendments=%d, want 1", rb.AppliedAmendments)
	}
	rc, err := db.CheckBookConservation("u_c", "2026-09-22", 0)
	if err != nil {
		t.Fatalf("check c: %v", err)
	}
	if rc.AppliedAmendments != 0 {
		t.Fatalf("u_c applied_amendments=%d, want 0", rc.AppliedAmendments)
	}
}

func TestLegacyUnassignedFillDoesNotAlterAccountCostBasis(t *testing.T) {
	db := newAmendTestDB(t)
	const code = "603999.SH"
	if _, err := db.db.Exec(`INSERT INTO fills(order_id, code, side, price, qty, amount, traded_at, signal_id, user_id, fee, trade_id)
		VALUES('LEG1', ?, '买入', 10.0, 100, 1000, '2026-09-20 10:00:00', 'legacy', '', 0, 'L1')`, code); err != nil {
		t.Fatalf("insert legacy fill: %v", err)
	}
	if err := db.ApplyRealFill(RealFill{OrderID: "OA1", Code: code, Side: "买入",
		Price: 20.0, Qty: 100, Amount: 2000, TradedAt: "2026-09-21 10:00:00",
		SignalID: "buy:a", TradeID: "A1", UserID: "u_costscope"}); err != nil {
		t.Fatalf("seed account fill: %v", err)
	}
	det, err := db.RecomputeCostBasisDetailed("u_costscope", code)
	if err != nil {
		t.Fatalf("recompute: %v", err)
	}
	if !det.OK || det.HeldQty != 100 || math.Abs(det.Cost-20.0) > 0.001 {
		t.Fatalf("legacy empty-uid fill leaked into account replay: %+v", det)
	}
	det2, err := db.RecomputeCostBasisDetailed("u_other", code)
	if err != nil {
		t.Fatalf("recompute other: %v", err)
	}
	if det2.OK || det2.HeldQty != 0 {
		t.Fatalf("other account must not see legacy fill: %+v", det2)
	}
}
