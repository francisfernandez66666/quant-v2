// stock_flow_stale_heartbeat_test.go — §ALERT-26（2026-11-29 owner 裁决 2）资金流停更心跳行为腿。
//
// 钉三件会决定"该响的时候响不响、不该响的时候瞎不瞎叫"的事：
//   - 交易日龄按**交易日**倒数（周末不算两天），落后 3 交易日必须报 3；
//   - 非交易日（周末/节假日）恒写 0——拿自然日龄在周末造假红是 §0929HB-4 明令禁止的；
//   - 库空/取数失败写 0——首采前没有"停更"这回事，宁可不报也不制造假故障。
//
// 纯函数 stockFlowStaleTradingDays 直接喂日期，不依赖日历是否加载（缺省日历只认周末，
// 2026-11-20 周五往前倒 3 个交易日正好是 11-17 周二，中间两天是周末，恰好能验证口径）。
// English: behaviour lock for the stock-moneyflow stale gauge: trading-day age, closed-day 0, empty DB 0.
package engine

import (
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/store"
)

// staleNow 固定在一个普通周五（2026-11-20），往前 3 个交易日是 11-17 周二。
func staleNow() time.Time { return time.Date(2026, 11, 20, 15, 40, 0, 0, cntime.Loc) }

// TestRefreshStockFlowHeartbeatTradingDayAge 行为腿：落后 3 交易日 → gauge=3。
func TestRefreshStockFlowHeartbeatTradingDayAge(t *testing.T) {
	now := staleNow()
	// 11-17 (= T-3)、11-18 (= T-2)、11-19 (= T-1) 三种截面逐一验算。
	for _, tc := range []struct {
		last string
		want int64
	}{
		{"20261120", 0}, // 当日已采：resolved
		{"20261119", 1},
		{"20261118", 2},
		{"20261117", 3}, // 阈值 2 之上：必推
		{"20261113", 5}, // 跨周末：11-16..20 中 16/17/18/19 四个交易日 + 20 当天不计 = 5
	} {
		if got := stockFlowStaleTradingDays(now, tc.last, true); got != tc.want {
			t.Errorf("last=%s 交易日龄=%d，期望 %d（自然日龄会把周末算进来，正是本函数要防的）", tc.last, got, tc.want)
		}
	}
	// 喂数函数把库里的日期搬到量规：写一行 T-3 的数据，gauge 必须=3。
	db, err := store.Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	n, err := db.UpsertStockMoneyFlow([]store.StockFlowRow{{TsCode: "600001.SH", TradeDate: "20261117", Source: "test"}})
	if err != nil || n == 0 {
		t.Fatalf("写入测试资金流行失败 n=%d err=%v", n, err)
	}
	e := &Engine{}
	e.SetD1Store(db)
	e.feedStockFlowHeartbeat(now)
	if v, _ := metrics.GetGauge("stock_flow_stale_trading_days"); v != 3 {
		t.Fatalf("落后 3 个交易日 gauge 应为 3，got %d", v)
	}
}

// TestRefreshStockFlowHeartbeatNonTradingDayWritesZero 非交易日写 0（周末不造假红）。
func TestRefreshStockFlowHeartbeatNonTradingDayWritesZero(t *testing.T) {
	sat := time.Date(2026, 11, 21, 10, 0, 0, 0, cntime.Loc) // 周六
	metrics.SetGauge("stock_flow_stale_trading_days", 9)    // 哨兵：模拟周五真报过
	e := &Engine{}
	e.feedStockFlowHeartbeat(sat)
	if v, _ := metrics.GetGauge("stock_flow_stale_trading_days"); v != 0 {
		t.Fatalf("周六必须收案写 0，got %d（周末龄会造假故障）", v)
	}
	// 纯函数同口径：tradingDay=false 时无论 last 多旧都返回 0。
	if got := stockFlowStaleTradingDays(staleNow(), "20261101", false); got != 0 {
		t.Fatalf("非交易日纯函数必须返回 0，got %d", got)
	}
}

// TestRefreshStockFlowHeartbeatEmptyDbWritesZero 库空/未注入写 0（首采前不叫停更）。
func TestRefreshStockFlowHeartbeatEmptyDbWritesZero(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	metrics.SetGauge("stock_flow_stale_trading_days", 7) // 哨兵
	e := &Engine{}
	e.SetD1Store(db)
	e.feedStockFlowHeartbeat(staleNow())
	if v, _ := metrics.GetGauge("stock_flow_stale_trading_days"); v != 0 {
		t.Fatalf("空表写 0（首采前不是停更），got %d", v)
	}
	// 未注入研究库的引擎同样写 0，不得把哨兵留着冒充故障。
	metrics.SetGauge("stock_flow_stale_trading_days", 8)
	(&Engine{}).feedStockFlowHeartbeat(staleNow())
	if v, _ := metrics.GetGauge("stock_flow_stale_trading_days"); v != 0 {
		t.Fatalf("无研究库写 0，got %d", v)
	}
}
