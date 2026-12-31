// fill_order_test.go — §CANONICAL-FILL-REPLAY 单一排序与 checkpoint 锁（2026-12-31）。
package store

import (
	"math"
	"path/filepath"
	"testing"
)

// TestCanonicalOrderProven 锁定同秒成交顺序可证判据：数字且唯一才可证，非数字/缺失/重复一律 unknown。
func TestCanonicalOrderProven(t *testing.T) {
	cases := []struct {
		name string
		rows []CanonicalFillRow
		want bool
	}{
		{"empty", nil, true},
		{"numeric_same_second", []CanonicalFillRow{
			{"2026-12-31 10:00:00", "10"}, {"2026-12-31 10:00:00", "2"}}, true},
		{"nonnumeric_same_second", []CanonicalFillRow{
			{"2026-12-31 10:00:00", "10"}, {"2026-12-31 10:00:00", "abc"}}, false},
		{"missing_same_second", []CanonicalFillRow{
			{"2026-12-31 10:00:00", "10"}, {"2026-12-31 10:00:00", ""}}, false},
		{"duplicate_same_second", []CanonicalFillRow{
			{"2026-12-31 10:00:00", "10"}, {"2026-12-31 10:00:00", "10"}}, false},
		{"different_seconds_nonnumeric", []CanonicalFillRow{
			{"2026-12-31 10:00:00", "abc"}, {"2026-12-31 10:00:01", "abc"}}, true},
	}
	for _, c := range cases {
		if got := CanonicalOrderProven(c.rows); got != c.want {
			t.Fatalf("%s: CanonicalOrderProven = %v, want %v", c.name, got, c.want)
		}
	}
	if !IsCanonicalNumericTradeID("000123") || IsCanonicalNumericTradeID("12a") || IsCanonicalNumericTradeID("") {
		t.Fatal("IsCanonicalNumericTradeID numeric guard broken")
	}
}

func TestValidateRealFillValue(t *testing.T) {
	base := RealFill{Code: "000513.SZ", Side: "买入", Qty: 100, Price: 10, Amount: 1000, Fee: 5}
	if err := ValidateRealFillValue(base); err != nil {
		t.Fatalf("valid fill rejected: %v", err)
	}
	bad := []RealFill{
		func() RealFill { f := base; f.Qty = 0; return f }(),
		func() RealFill { f := base; f.Qty = -100; return f }(),
		func() RealFill { f := base; f.Price = math.NaN(); return f }(),
		func() RealFill { f := base; f.Amount = math.Inf(1); return f }(),
		func() RealFill { f := base; f.Fee = math.NaN(); return f }(),
	}
	for i, f := range bad {
		if err := ValidateRealFillValue(f); err == nil {
			t.Fatalf("bad fill #%d accepted", i)
		}
	}
	db, err := Open(filepath.Join(t.TempDir(), "fill_validate.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.ApplyRealFill(bad[1]); err == nil {
		t.Fatal("negative qty fill must be refused")
	}
	var n int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM fills`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("bad fill wrote rows: n=%d err=%v", n, err)
	}
}

func TestCheckpointAndExplicitRebuild(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "ckpt.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// 无 checkpoint 时：unknown，不覆盖 real_positions / anchor_book。
	prev, err := db.PreviewPositionRebuild("u1", "000513.SZ")
	if err != nil || prev.Allowed || prev.SkipReason != "checkpoint_absent" {
		t.Fatalf("expected checkpoint_absent, got %+v err=%v", prev, err)
	}
	if err := db.ApplyPositionRebuild("u1", "000513.SZ", "op", "reason", ""); err == nil {
		t.Fatal("rebuild without checkpoint must be refused")
	}
	cp := PositionReplayCheckpoint{
		CheckpointID: "ckpt-1", UserID: "u1", Code: "000513.SZ", Qty: 1000,
		CostAmount: 10000, AsOf: "2026-12-30", BrokerSource: "broker_snapshot",
		AccountRef: "acct-u1", TradeWatermark: "100", CoverageStart: "2026-12-30",
		CoverageEnd: "2026-12-30", SourceHash: "sha-x", Operator: "op", Status: "active",
	}
	if err := db.CreatePositionReplayCheckpoint(cp); err != nil {
		t.Fatal(err)
	}
	// 缺身份来源的 checkpoint 必须拒。
	badcp := cp
	badcp.CheckpointID, badcp.BrokerSource = "ckpt-bad", ""
	if err := db.CreatePositionReplayCheckpoint(badcp); err == nil {
		t.Fatal("checkpoint without broker_source accepted")
	}
	// checkpoint 之后一笔合法买入成交。
	f := RealFill{Code: "000513.SZ", Side: "买入", Qty: 100, Price: 11, Amount: 1100,
		Fee: 0, TradeID: "200", TradedAt: "2026-12-31 10:00:00", UserID: "u1"}
	if err := db.ApplyRealFill(f); err != nil {
		t.Fatal(err)
	}
	prev, err = db.PreviewPositionRebuild("u1", "000513.SZ")
	if err != nil {
		t.Fatal(err)
	}
	if !prev.Allowed || prev.NewQty != 1100 || prev.OldQty != 1000 {
		t.Fatalf("unexpected preview: %+v", prev)
	}
	if err := db.ApplyPositionRebuild("u1", "000513.SZ", "op", "reconcile", "ckpt-1"); err != nil {
		t.Fatal(err)
	}
	var qty int
	if err := db.db.QueryRow(`SELECT qty FROM real_positions WHERE user_id='u1' AND ts_code='000513.SZ'`).Scan(&qty); err != nil || qty != 1100 {
		t.Fatalf("rebuild qty = %d err=%v", qty, err)
	}
}

func TestCanonicalFillOrderReadersAgree(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "order.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// 同秒一买一卖，trade_id 数值 "10" 在 "2" 之后：必须按券商顺序重放而非到达顺序。
	for _, f := range []RealFill{
		{Code: "000513.SZ", Side: "卖出", Qty: 100, Price: 11, Amount: 1100,
			TradeID: "10", TradedAt: "2026-12-31 10:00:00", UserID: "u1"},
		{Code: "000513.SZ", Side: "买入", Qty: 100, Price: 10, Amount: 1000,
			TradeID: "2", TradedAt: "2026-12-31 10:00:00", UserID: "u1"},
	} {
		if err := db.ApplyRealFill(f); err != nil {
			t.Fatal(err)
		}
	}
	detail, err := db.RecomputeCostBasisDetailed("u1", "000513.SZ")
	if err != nil {
		t.Fatal(err)
	}
	// 数值 trade_id 顺序 2(买) → 10(卖)，重放后空仓且顺序证据为 ["2","10"]。
	if detail.HeldQty != 0 || len(detail.TradeIDs) != 2 ||
		detail.TradeIDs[0] != "2" || detail.TradeIDs[1] != "10" {
		t.Fatalf("canonical numeric order should replay buy(id=2) then sell(id=10), got %+v", detail)
	}
	proven, err := CanonicalReplayProven(db.db, "u1", "000513.SZ")
	if err != nil || !proven {
		t.Fatalf("numeric trade IDs must be proven: %v %v", proven, err)
	}
}
