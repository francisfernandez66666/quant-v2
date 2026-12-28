// fill_attrib_20261228_test.go — §FILL-ATTRIB-T0 云端成交归因端到端锁。
package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"quant-trading-v2/internal/book"
	"quant-trading-v2/internal/store"
)

func postTradeReport(t *testing.T, s *Server, ev map[string]any) {
	t.Helper()
	ev["type"] = "trade"
	b, _ := json.Marshal(ev)
	rr := httptest.NewRecorder()
	s.handleQMTReport(rr, withReportUser(httptest.NewRequest(http.MethodPost, "/api/qmt/report", bytes.NewBuffer(b))))
	if rr.Code != http.StatusOK {
		t.Fatalf("report HTTP %d: %s", rr.Code, rr.Body.String())
	}
}

func fillRowByOrder(t *testing.T, db *store.DB, orderID string) map[string]any {
	t.Helper()
	rows, err := db.QueryRows(`SELECT id, code, side, signal_id, signal_kind, signal_label,
		signal_price, signal_price_source, signal_remark FROM fills WHERE order_id=?`, orderID)
	if err != nil {
		t.Fatalf("query fills: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("fills for order %s: got %d rows", orderID, len(rows))
	}
	return rows[0]
}

func strOf(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

// TestFillAttribExactPriceKeepsExactAndFillsLabelKind 精确价时 SignalPriceExact 不被覆盖，且 label/kind 仍补齐。
func TestFillAttribExactPriceKeepsExactAndFillsLabelKind(t *testing.T) {
	s, db, _ := newTestResearchServer(t)
	postTradeReport(t, s, map[string]any{
		"order_id": "O-SL-EXACT", "trade_id": "T-SL-EXACT", "code": "600519.SH",
		"side": "卖出", "price": 10.0, "qty": 100, "amount": 1000.0,
		"traded_at": "2026-11-13 09:31:05", "remark": "v168-20261124-SL600519",
		"signal_price": 11.2,
	})
	row := fillRowByOrder(t, db, "O-SL-EXACT")
	if got := strOf(row["signal_id"]); got != "sell:600519.SH:sl:2026-11-13" {
		t.Fatalf("signal_id = %q", got)
	}
	if got := strOf(row["signal_kind"]); got != store.SignalKindSellStop {
		t.Fatalf("signal_kind = %q, want %q", got, store.SignalKindSellStop)
	}
	if got := strOf(row["signal_label"]); got == "" || strings.Contains(got, "做T") {
		t.Fatalf("signal_label must be filled and not T-leg: %q", got)
	}
	if got := strOf(row["signal_price_source"]); got != store.SignalPriceExact {
		t.Fatalf("signal_price_source = %q, want exact", got)
	}
	if got := row["signal_price"]; fmt.Sprint(got) != fmt.Sprint(11.2) {
		t.Fatalf("signal_price = %v, want exact 11.2", got)
	}
}

// TestFillAttribFullChainTBTSellRD 全链路：TB 买入 → t0 buy_first/t_buy；T 卖出 → t0 sell_first/t_sell；
// RD 卖出 → sell:...:rd；台账 strategy 不再出现"做T"。
func TestFillAttribFullChainTBTSellRD(t *testing.T) {
	s, db, _ := newTestResearchServer(t)
	postTradeReport(t, s, map[string]any{
		"order_id": "O-TB", "trade_id": "T-TB", "code": "000506.SZ",
		"side": "买入", "price": 5.0, "qty": 1000, "amount": 5000.0,
		"traded_at": "2026-11-13 09:31:05", "remark": "v2504-20261113-TB000506",
	})
	postTradeReport(t, s, map[string]any{
		"order_id": "O-XB", "trade_id": "T-XB", "code": "000506.SZ",
		"side": "卖出", "price": 5.2, "qty": 500, "amount": 2600.0,
		"traded_at": "2026-11-13 10:00:05", "remark": "v2504-20261113-XB000506",
	})
	postTradeReport(t, s, map[string]any{
		"order_id": "O-RD", "trade_id": "T-RD", "code": "000700.SZ",
		"side": "卖出", "price": 8.0, "qty": 200, "amount": 1600.0,
		"traded_at": "2026-11-13 10:01:05", "remark": "linstrument-RD000700",
	})
	row := fillRowByOrder(t, db, "O-TB")
	wantTB := book.KeyForDay(book.NsT0, "000506.SZ", "buy_first", "20261113", carrierT0FillSeq("O-TB", "T-TB"))
	if got := strOf(row["signal_id"]); got != wantTB {
		t.Fatalf("TB signal_id = %q, want %q", got, wantTB)
	}
	if got := strOf(row["signal_kind"]); got != store.SignalKindTBuy {
		t.Fatalf("TB signal_kind = %q, want t_buy", got)
	}
	row = fillRowByOrder(t, db, "O-XB")
	wantXB := book.KeyForDay(book.NsT0, "000506.SZ", "sell_first", "20261113", carrierT0FillSeq("O-XB", "T-XB"))
	if got := strOf(row["signal_id"]); got != wantXB {
		t.Fatalf("XB signal_id = %q, want %q", got, wantXB)
	}
	if got := strOf(row["signal_kind"]); got != store.SignalKindTSell {
		t.Fatalf("XB signal_kind = %q, want t_sell", got)
	}
	row = fillRowByOrder(t, db, "O-RD")
	if got := strOf(row["signal_id"]); got != "sell:000700.SZ:rd:2026-11-13" {
		t.Fatalf("RD signal_id = %q", got)
	}
	if got := strOf(row["signal_kind"]); got != store.SignalKindSellReduce {
		t.Fatalf("RD signal_kind = %q, want sell_reduce", got)
	}
	rows, _, err := db.TradeResultsForUser(reportTestUser, "", "", "", 50, 0)
	if err != nil {
		t.Fatalf("trade results: %v", err)
	}
	if len(rows) == 0 {
		t.Fatal("expected trade_results row for TB buy")
	}
	for _, r := range rows {
		if strings.Contains(r.Strategy, "做T") {
			t.Fatalf("trade_results.strategy must not be a T leg name: %+v", r)
		}
	}
}

// TestFillAttribLabelRejectsTLegStrategy fillSignalLabel/fillSignalAttribution 拒绝中文做T腿名。
func TestFillAttribLabelRejectsTLegStrategy(t *testing.T) {
	if got := fillSignalLabel("做T买入腿", "止损"); got != "止损" {
		t.Fatalf("T leg strategy name must be dropped from label: %q", got)
	}
	if got := fillSignalLabel("dragon", "止损"); !strings.Contains(got, "止损") || strings.Contains(got, "做T") {
		t.Fatalf("normal label broken: %q", got)
	}
}
