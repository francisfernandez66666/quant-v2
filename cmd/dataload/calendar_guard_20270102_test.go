// calendar_guard_20270102_test.go — §512 §DATALOAD-CAL-GUARD 行为锁：
// clampEndToLastClosedDayAt 紧凑日期语义、hasTradingDayBetween 无交易日判定、
// bsLoadStockTables 无交易日零网络请求。
package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
)

func bjAt(y, mo, d, h, mi int) time.Time {
	return time.Date(y, time.Month(mo), d, h, mi, 0, 0, cntime.Loc)
}

func TestClampEndToLastClosedDayAt(t *testing.T) {
	// 2027-01-01（周五）元旦休市：注入 supplement 让 IsTradingDay 感知。
	data.SetClosedDaysSupplement([]string{"20270101"}, "20271231")
	cases := []struct {
		end  string
		now  time.Time
		want string
	}{
		{"20270102", bjAt(2027, 1, 2, 10, 0), "20261231"},   // 周六→元旦休市→前一开市日
		{"20270104", bjAt(2027, 1, 4, 10, 0), "20261231"},   // 周一盘中→前开市日
		{"20270104", bjAt(2027, 1, 4, 15, 30), "20270104"},  // 收盘后不改
		{"20270102", bjAt(2027, 1, 2, 16, 0), "20270102"},   // 非交易日收盘后原样（由无交易日跳过兜底）
		{"20261231", bjAt(2027, 1, 2, 10, 0), "20261231"},   // end != today 原样
		{"2027-01-02", bjAt(2027, 1, 2, 10, 0), "20261231"}, // 带横线输入归一为紧凑
	}
	for _, c := range cases {
		if got := clampEndToLastClosedDayAt(c.end, c.now); got != c.want {
			t.Errorf("clampEndToLastClosedDayAt(%q,%s)=%q want %q", c.end, c.now.Format("2006-01-02 15:04"), got, c.want)
		}
	}
}

func TestHasTradingDayBetween(t *testing.T) {
	data.SetClosedDaysSupplement([]string{"20270101"}, "20271231")
	if hasTradingDayBetween("20270101", "20270102", nil) {
		t.Fatal("20270101(元旦)+20270102(周六) 无交易日")
	}
	if !hasTradingDayBetween("20261231", "20270102", nil) {
		t.Fatal("含 20261231 开市日应为 true")
	}
	if !hasTradingDayBetween("20270104", "20270104", nil) {
		t.Fatal("20270104 周一应为交易日")
	}
	if hasTradingDayBetween("20270101", "20270101", nil) {
		t.Fatal("20270101 元旦应为 false")
	}
	if hasTradingDayBetween("20270105", "20270104", nil) {
		t.Fatal("from>end 应为 false")
	}
}

// TestBSLoadStockTablesNoTradingDayZeroRequests 无交易日区间（元旦+周末）装载必须零网络请求。
func TestBSLoadStockTablesNoTradingDayZeroRequests(t *testing.T) {
	data.SetClosedDaysSupplement([]string{"20270101"}, "20271231")
	db := openDB(t)
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(200)
	}))
	t.Cleanup(srv.Close)
	client := data.NewBaostockClient(srv.URL)
	n, err := bsLoadStockTables(db, client, "600000.SH", "20270101", "20270102", true)
	if err != nil {
		t.Fatalf("bsLoadStockTables: %v", err)
	}
	if n != 0 || atomic.LoadInt32(&hits) != 0 {
		t.Fatalf("无交易日区间应零网络请求, got rows=%d hits=%d", n, hits)
	}
}
