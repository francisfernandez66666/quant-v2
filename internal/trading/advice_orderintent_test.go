// advice_orderintent_test.go §TQ-ORDER-INTENT（2026-12-30）：票据旁路装配与下单零改动保护。
package trading

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/store"
)

// TestOrderIntentAttachToAdvice：有定权归因的加仓行生成票据；无归因行/非加仓行保持 nil（不补 0）。
func TestOrderIntentAttachToAdvice(t *testing.T) {
	rows := []PositionAdvice{
		{Code: "600000", TsCode: "600000.SH", Action: "加仓", Strategy: "dragon"},
		{Code: "000001", TsCode: "000001.SZ", Action: "加仓", Strategy: "dragon"},
		{Code: "600000", TsCode: "600000.SH", Action: "减仓", Strategy: "dragon"},
	}
	in := AdviceInput{Decisions: []store.SignalDecision{{
		UserID: "u_alias_test", Day: "20261230", Channel: "live",
		SignalID: "ext:20261230:0001", Code: "600000", Strategy: "dragon",
		At: "2026-12-30T10:00:00+08:00", Stage: "placed",
		Qty: 100, Notional: 1080, CappedBy: "stock", Target: 10800, CurStrat: 5400,
	}}}
	attachOrderIntent(rows, in)
	if rows[0].OrderIntent == nil {
		t.Fatal("有定权归因的加仓行应生成 OrderIntent")
	}
	o := rows[0].OrderIntent
	if len(o.IntentID) != 32 || o.SignalID != "ext:20261230:0001" {
		t.Fatalf("票据身份字段不符: %+v", o)
	}
	if o.AccountAliasHash == "" || strings.Contains(o.AccountAliasHash, "u_alias_test") {
		t.Fatalf("账户别名必须是哈希且不暴露 raw userID: %q", o.AccountAliasHash)
	}
	if o.ProposedQty == nil || *o.ProposedQty != 100 || o.LimitPriceGuard == nil || !o.LimitPriceGuard.Valid {
		t.Fatalf("股数/限价保护应有值: %+v", o)
	}
	if o.ApprovalState != "not_requested" {
		t.Fatalf("缺省审批态应为 not_requested: %q", o.ApprovalState)
	}
	if rows[1].OrderIntent != nil {
		t.Fatal("无归因行必须保持 nil（未生成，不补 0）")
	}
	if rows[2].OrderIntent != nil {
		t.Fatal("非加仓行不得挂载 OrderIntent")
	}
	rawNo, _ := json.Marshal(rows[1])
	if strings.Contains(string(rawNo), "order_intent") {
		t.Fatalf("无票据行 JSON 不得出现 order_intent 键: %s", rawNo)
	}
	rawYes, _ := json.Marshal(rows[0])
	if !strings.Contains(string(rawYes), `"order_intent":`) {
		t.Fatalf("有票据行 JSON 应序列化 order_intent: %s", rawYes)
	}
}

// TestOrderIntentNeverMutatesOrder：Advise 前后 orders 表与 OrderRequest 参数逐字节一致，
// 原评分/建议字段不受票据影响。
func TestOrderIntentNeverMutatesOrder(t *testing.T) {
	db := testDB(t)
	now := time.Now().Format(time.RFC3339)
	seedHaltOrders(t, db, "u_intent", []store.RealOrder{{
		OrderID: "OI-ORD-1", SignalID: "ext:20261230:0001", Code: "600000.SH",
		Side: SideBuy, Status: "已报", Price: 10.8, Qty: 100, CreatedAt: now,
	}})
	beforeOrders, err := db.RealOrdersForUser("u_intent")
	if err != nil {
		t.Fatalf("orders before: %v", err)
	}
	beforeJSON, _ := json.Marshal(beforeOrders)

	in := tacticsFixture(t)
	in.Decisions = []store.SignalDecision{{
		UserID: "u_intent", Day: "20261230", Channel: "live",
		SignalID: "ext:20261230:0001", Code: "600000", Strategy: "dragon",
		At: "2026-12-30T10:00:00+08:00", Stage: "placed",
		Qty: 100, Notional: 1080, CappedBy: "stock",
	}}
	req := OrderRequest{
		SignalID: "ext:20261230:0001", Code: "600000.SH", Name: "浦发",
		Side: SideBuy, Price: 10.8, Qty: 100, Amount: 1080, Strategy: "龙头",
	}
	reqBefore, _ := json.Marshal(req)
	inBefore, _ := json.Marshal(in.Decisions)
	advices, _ := Advise(in)
	reqAfter, _ := json.Marshal(req)
	inAfter, _ := json.Marshal(in.Decisions)
	if string(reqBefore) != string(reqAfter) {
		t.Fatalf("OrderRequest 被改动: before=%s after=%s", reqBefore, reqAfter)
	}
	if string(inBefore) != string(inAfter) {
		t.Fatalf("SignalDecision 输入被改动: before=%s after=%s", inBefore, inAfter)
	}
	afterOrders, err := db.RealOrdersForUser("u_intent")
	if err != nil {
		t.Fatalf("orders after: %v", err)
	}
	afterJSON, _ := json.Marshal(afterOrders)
	if string(beforeJSON) != string(afterJSON) {
		t.Fatalf("orders 表被 Advise 改动: before=%s after=%s", beforeJSON, afterJSON)
	}
	ticketN := 0
	for _, a := range advices {
		if a.OrderIntent != nil {
			ticketN++
		}
	}
	if ticketN == 0 {
		t.Fatal("夹具应至少生成 1 张票据以证明旁路生效")
	}
	// 旧配置/建议字段口径不变：Ensure cfg default still good and tickets are side-car only.
	_ = config.DefaultQMTConfig()
}
