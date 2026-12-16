// report_stamp_20261216_test.go — §REPORT-STAMP（2026-12-16）未来戳拒收 + §ORDER-ATTR 读面标签。
//
// 本文件钉住 F-1 与 F-3 的 Go 侧边界：
//  1. reportStampStrict：带日期的旧网关口径逐字节放行；缺日期才做"未来"裁决，
//     容忍窗 10 分钟（now+10min 恰好相等放行、再多 1 秒拒收），昨日粘滞导出的未来时刻不放行；
//  2. 真实 handler：未来戳委托/成交都回 200 + skipped=stale_row（2xx 避免网关死信重推），
//     且 orders/fills/real_positions 一行不增，同时累加 report_stale_rows 指标；
//  3. GET /api/qmt/orders 读面派生：sys（云端派发）行的 signal_label 为空时按 signal_id
//     派生战法·腿标签，ext: 载体单不猜、不伪造（其标签只来自备注反解）。
//
// English: §REPORT-STAMP regression — strict future-stamp rejection with a 10-minute tolerance
// (full-timestamp legacy rows pass untouched), handler returns 2xx skipped + metric increment
// without touching any book, and the orders read face derives signal_label for sys rows only.
package server

import (
	"bytes"
	"encoding/json"
	"expvar"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/store"
)

// staleRowsMetric 读 expvar 指标 report_stale_rows，用于断言拒收计数只涨在真拒收路径上。
func staleRowsMetric(t *testing.T) int64 {
	t.Helper()
	v := expvar.Get("quant.metrics")
	sv, ok := v.(*expvar.String)
	if !ok || sv == nil {
		t.Fatalf("拿不到 quant.metrics expvar: %T", v)
	}
	var m map[string]int64
	if err := json.Unmarshal([]byte(sv.Value()), &m); err != nil {
		t.Fatalf("解析 quant.metrics 失败: %v raw=%s", err, sv.Value())
	}
	return m["report_stale_rows"]
}

// TestReportStampStrictBoundary 纯内核边界：tolerance = 10min，含等号放行、超 1 秒拒收。
func TestReportStampStrictBoundary(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 6, 0, 0, cntime.Loc)
	atNow := "2026-12-16T10:06:00+08:00"
	cases := []struct {
		name     string
		raw      string
		at       string
		wantOK   bool
		wantText string
	}{
		{"most-raw-todays-yesterday-export", "14:51:48", atNow, false, ""},
		{"full-date-yesterday-passes", "2026-12-15 14:51:48", atNow, true, "2026-12-15 14:51:48"},
		{"earlier-today-passes", "09:00:00", atNow, true, "2026-12-16 09:00:00"},
		{"exact-tolerance-boundary-passes", "10:16:00", atNow, true, "2026-12-16 10:16:00"},
		{"one-second-past-boundary-rejected", "10:16:01", atNow, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := reportStampStrict(c.raw, c.at, now)
			if ok != c.wantOK {
				t.Fatalf("reportStampStrict(%q,%q) ok=%v want %v (got=%q)", c.raw, c.at, ok, c.wantOK, got)
			}
			if ok && got != c.wantText {
				t.Fatalf("stamp=%q want %q", got, c.wantText)
			}
		})
	}
}

// TestReportStaleOrderRejectedByHandler 未来戳委托：200+skipped、orders 不增行、指标 +1。
func TestReportStaleOrderRejectedByHandler(t *testing.T) {
	s, db, _ := newTestResearchServer(t)
	now := cntime.Now()
	atTomorrow := now.Add(24 * time.Hour).Format(time.RFC3339)
	beforeMetric := staleRowsMetric(t)

	body := `{"type":"order","order_id":"FUT-ORDER-1","code":"000034.SZ","side":"买入",` +
		`"status":"已报","price":21.89,"qty":900,"created_at":"09:00:00","at":"` + atTomorrow + `"}`
	rr := httptest.NewRecorder()
	s.handleQMTReport(rr, withReportUser(httptest.NewRequest(http.MethodPost, "/api/qmt/report",
		bytes.NewBufferString(body))))
	if rr.Code != http.StatusOK {
		t.Fatalf("未来戳拒收应回 2xx（避免网关死信重推）, got %d body=%s", rr.Code, rr.Body.String())
	}
	var resp map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应不是 JSON: %v body=%s", err, rr.Body.String())
	}
	if resp["ok"] != "1" || resp["skipped"] != "stale_row" {
		t.Fatalf("应 200 {ok:1,skipped:stale_row}, got %v", resp)
	}
	orders, err := db.RealOrders()
	if err != nil {
		t.Fatalf("read orders: %v", err)
	}
	if len(orders) != 0 {
		t.Fatalf("未来戳委托不得落库, got %+v", orders)
	}
	if got := staleRowsMetric(t); got != beforeMetric+1 {
		t.Fatalf("report_stale_rows 应 +1: before=%d after=%d", beforeMetric, got)
	}
}

// TestReportStaleFillRejectedByHandler 未来戳成交：200+skipped、fills 不增行、持仓不动、指标 +1。
func TestReportStaleFillRejectedByHandler(t *testing.T) {
	s, db, _ := newTestResearchServer(t)
	now := cntime.Now()
	atTomorrow := now.Add(24 * time.Hour).Format(time.RFC3339)
	beforeMetric := staleRowsMetric(t)

	body := `{"type":"trade","order_id":"FUT-FILL-1","trade_id":"T-FUT-1","code":"000034.SZ",` +
		`"side":"买入","price":21.89,"qty":100,"amount":2189,"traded_at":"09:00:00","at":"` + atTomorrow + `"}`
	rr := httptest.NewRecorder()
	s.handleQMTReport(rr, withReportUser(httptest.NewRequest(http.MethodPost, "/api/qmt/report",
		bytes.NewBufferString(body))))
	if rr.Code != http.StatusOK {
		t.Fatalf("未来戳成交拒收应回 2xx, got %d body=%s", rr.Code, rr.Body.String())
	}
	var resp map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应不是 JSON: %v body=%s", err, rr.Body.String())
	}
	if resp["ok"] != "1" || resp["skipped"] != "stale_row" {
		t.Fatalf("应 200 {ok:1,skipped:stale_row}, got %v", resp)
	}
	fills, err := db.RealFills()
	if err != nil {
		t.Fatalf("read fills: %v", err)
	}
	if len(fills) != 0 {
		t.Fatalf("未来戳成交不得入 fills, got %+v", fills)
	}
	positions, err := db.RealPositionsForUser(reportTestUser)
	if err != nil {
		t.Fatalf("read positions: %v", err)
	}
	if len(positions) != 0 {
		t.Fatalf("未来戳成交不得改持仓, got %+v", positions)
	}
	if got := staleRowsMetric(t); got != beforeMetric+1 {
		t.Fatalf("report_stale_rows 应 +1: before=%d after=%d", beforeMetric, got)
	}
}

// TestQMTOrdersDerivesSignalLabelForSysRows F-3 读面：sys 行补"战法·腿"，已有标签不覆盖，
// ext: 行不补（手工字面量判定依赖 signal_label 为空，伪造标签会把手工单错标成战法单）。
func TestQMTOrdersDerivesSignalLabelForSysRows(t *testing.T) {
	s, db, dir := newTestResearchServer(t)
	s.cfg = config.NewManager(filepath.Join(dir, "config.json"))
	today := cntime.Now().Format("2006-01-02")
	rows := []store.RealOrder{
		{
			OrderID: "SYS-1", SignalID: "buy:600000.SH:dragon:20261216", Code: "600000.SH",
			Side: "买入", Status: "已报", Price: 10, Qty: 100,
			CreatedAt: today + " 09:31:00", UserID: reportTestUser, SignalLabel: "",
		},
		{
			OrderID: "SYS-KEEP", SignalID: "sell:600000.SH:tp:20261216", Code: "600000.SH",
			Side: "卖出", Status: "已报", Price: 10, Qty: 100,
			CreatedAt: today + " 09:32:00", UserID: reportTestUser, SignalLabel: "已有标签",
		},
		{
			OrderID: "EXT-1", SignalID: "ext:20261216:1253", Code: "000034.SZ",
			Side: "买入", Status: "已报", Price: 21.89, Qty: 900,
			CreatedAt: today + " 09:33:00", UserID: reportTestUser, SignalLabel: "",
		},
	}
	for _, o := range rows {
		if _, err := db.UpsertRealOrder(o); err != nil {
			t.Fatalf("seed %s: %v", o.OrderID, err)
		}
	}
	rr := httptest.NewRecorder()
	s.handleQMTOrders(rr, withReportUser(httptest.NewRequest(http.MethodGet, "/api/qmt/orders", nil)))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET orders → %d body=%s", rr.Code, rr.Body.String())
	}
	var got []store.RealOrder
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析失败: %v body=%s", err, rr.Body.String())
	}
	byID := map[string]store.RealOrder{}
	for _, o := range got {
		byID[o.OrderID] = o
	}
	wantLabel := fillSignalLabel("dragon", store.SignalLegName(store.SignalKindOf("buy:600000.SH:dragon:20261216")))
	if o, ok := byID["SYS-1"]; !ok || o.SignalLabel != wantLabel {
		t.Fatalf("sys 行应派生 %q, got %+v", wantLabel, o)
	}
	if o, ok := byID["SYS-KEEP"]; !ok || o.SignalLabel != "已有标签" {
		t.Fatalf("已有标签不得被覆盖, got %+v", o)
	}
	if o, ok := byID["EXT-1"]; !ok || o.SignalLabel != "" {
		t.Fatalf("ext: 行不得派生标签（仍只来自备注反解）, got %+v", o)
	}
}
