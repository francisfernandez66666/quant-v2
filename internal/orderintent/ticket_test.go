// ticket_test.go §TQ-ORDER-INTENT（2026-12-30）：强类型票据必填字段与确定性 ID。
package orderintent

import (
	"strings"
	"testing"
)

// 完整合法票据输入夹具（含账户别名哈希与有效限价保护）。
func validInput() BuildInput {
	tw := 0.05
	qty := 200
	return BuildInput{
		AccountAliasHash: AccountAliasHash("u_123"),
		StrategyID:       "dragon",
		TradeDay:         "20261230",
		BatchID:          "b1",
		Symbol:           "600000.SH",
		Side:             "buy",
		SignalID:         "ext:20261230:0001",
		SnapshotHash:     "snap-abc",
		ModelVersion:     "v1",
		TargetWeight:     &tw,
		ProposedQty:      &qty,
		TopContributors:  []Contrib{{Factor: "fac_160", ContribBps: 12.3}},
		LimitPriceGuard:  &LimitPriceGuard{Valid: true},
	}
}

// TestOrderIntentRequiredFields：缺 SnapshotHash / LimitPriceGuard.Valid=false / 无 SignalID
// ⇒ Build 返回 false。
func TestOrderIntentRequiredFields(t *testing.T) {
	if _, ok := Build(validInput()); !ok {
		t.Fatal("完整输入应 ok=true")
	}
	cases := []struct {
		name string
		mut  func(*BuildInput)
	}{
		{"no_snapshot_hash", func(in *BuildInput) { in.SnapshotHash = "" }},
		{"guard_invalid", func(in *BuildInput) { in.LimitPriceGuard.Valid = false }},
		{"guard_nil", func(in *BuildInput) { in.LimitPriceGuard = nil }},
		{"no_signal_id", func(in *BuildInput) { in.SignalID = "" }},
		{"no_account_hash", func(in *BuildInput) { in.AccountAliasHash = "" }},
		{"no_symbol", func(in *BuildInput) { in.Symbol = "" }},
		{"no_side", func(in *BuildInput) { in.Side = "" }},
		{"no_trade_day", func(in *BuildInput) { in.TradeDay = "" }},
		{"no_batch", func(in *BuildInput) { in.BatchID = "" }},
		{"no_strategy", func(in *BuildInput) { in.StrategyID = "" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := validInput()
			c.mut(&in)
			if _, ok := Build(in); ok {
				t.Fatalf("%s 应返回 false", c.name)
			}
		})
	}
	// 非核心估值缺失保持 nil 指针（不伪造 0）。
	in := validInput()
	in.TargetWeight = nil
	in.ProposedQty = nil
	in.NetMarginalAlphaBps = nil
	o, ok := Build(in)
	if !ok {
		t.Fatal("缺非核心字段仍应 ok")
	}
	if o.TargetWeight != nil || o.ProposedQty != nil || o.NetMarginalAlphaBps != nil {
		t.Fatalf("非核心缺失应 nil: %+v", o)
	}
	if o.SignalID != "ext:20261230:0001" {
		t.Fatalf("signal_id 必须原样保留（绝不改写）: %q", o.SignalID)
	}
	if o.ApprovalState != "not_requested" {
		t.Fatalf("缺省审批态必须 not_requested，绝不推断已批准: %q", o.ApprovalState)
	}
}

// TestOrderIntentDeterministicID：同输入两次 IntentID 一致，改交易日即变；
// 别名哈希不暴露 raw userID。
func TestOrderIntentDeterministicID(t *testing.T) {
	in := validInput()
	a, ok := Build(in)
	if !ok {
		t.Fatal("build a failed")
	}
	b, ok := Build(in)
	if !ok {
		t.Fatal("build b failed")
	}
	if a.IntentID != b.IntentID || len(a.IntentID) != 32 {
		t.Fatalf("同输入 IntentID 应一致且为 32 hex: %q vs %q", a.IntentID, b.IntentID)
	}
	in2 := in
	in2.TradeDay = "20261231"
	c, _ := Build(in2)
	if c.IntentID == a.IntentID {
		t.Fatal("改交易日 IntentID 必须变化")
	}
	// 改快照哈希不改 IntentID（IntentID 身份维度固定），但 SnapshotHash 独立变化。
	in3 := in
	in3.SnapshotHash = "snap-xyz"
	d, _ := Build(in3)
	if d.IntentID != a.IntentID || d.SnapshotHash == a.SnapshotHash {
		t.Fatalf("SnapshotHash 不应参与 IntentID: %+v vs %+v", a, d)
	}
	if strings.Contains(a.AccountAliasHash, "u_123") || strings.Contains(CanonicalSummary(a), "u_123") {
		t.Fatal("别名哈希不得暴露 raw userID")
	}
	if AccountAliasHash("u_123") != in.AccountAliasHash {
		t.Fatal("别名哈希应稳定")
	}
}
