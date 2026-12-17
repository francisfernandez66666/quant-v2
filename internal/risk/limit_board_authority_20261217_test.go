package risk

// limit_board_authority_20261217_test.go — §DRAGON-UPSTOP-FIX 风控闸板价权威锁。
// 当日 stk_limit 行存在时按行内 Up/Down 判定；ST 无当日行时按板块前缀兜底
// （2026-07-06 起沪深主板 ST 10% → 9.9，不再猜 4.9 也不按名称 fail-closed）。

import (
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/store"
)

// TestGateLimitPriceUsesTodayLimitRow 当日权威行优先且 ST 不按名称猜板宽。
func TestGateLimitPriceUsesTodayLimitRow(t *testing.T) {
	db := gateDB(t)
	fixed := time.Date(2026, 12, 17, 10, 0, 0, 0, cntime.Loc)
	g := NewGate(db, "u_g", nil)
	g.now = func() time.Time { return fixed }
	// 昨日历史行（不应被采用）与今日权威行（ST 实际 10% 板：昨收 10 → 12/8）
	if _, err := db.InsertRows("stk_limit", store.TableColumns("stk_limit"), []map[string]any{
		{"ts_code": "600001.SH", "trade_date": "20261216", "up_limit": 10.5, "down_limit": 9.5},
		{"ts_code": "600001.SH", "trade_date": "20261217", "up_limit": 12.0, "down_limit": 8.0},
	}); err != nil {
		t.Fatalf("insert stk_limit: %v", err)
	}
	cfg := qmtCfg()
	cfg.RiskGate.LimitUpBlockBuy = true
	cfg.RiskGate.LimitDownBlockSell = boolPtr(true)
	o := LiveOrder{Code: "600001.SH", Name: "*ST某某", Side: SideBuy, PrevClose: 10, Price: 11.9, Qty: 100, Amount: 1190, StalenessMs: -1}
	if why := g.checkLimitPrice(cfg, o); why != "" {
		t.Fatalf("当日行 up=12，11.9 不应拦: %s", why)
	}
	o.Price = 12.0
	if why := g.checkLimitPrice(cfg, o); !strings.Contains(why, "涨停不可追买") {
		t.Fatalf("当日行 up=12，12.0 应拦: %q", why)
	}
	o.Side = SideSell
	o.Price = 8.0
	if why := g.checkLimitPrice(cfg, o); !strings.Contains(why, "跌停不可追卖") {
		t.Fatalf("当日行 down=8，8.0 应拦: %q", why)
	}
	o.Price = 8.5
	if why := g.checkLimitPrice(cfg, o); why != "" {
		t.Fatalf("当日行 down=8，8.5 不应拦: %s", why)
	}
}

// TestGateLimitPriceSTWithoutTodayRowUsesBoardPrefix ST 无当日行：昨日旧行不采用，
// 2026-07-06 起主板 ST 与普通股同用 9.9% 前缀兜底（买 10.99 拦、卖 9.01 拦）。
func TestGateLimitPriceSTWithoutTodayRowUsesBoardPrefix(t *testing.T) {
	db := gateDB(t)
	fixed := time.Date(2026, 12, 17, 10, 0, 0, 0, cntime.Loc)
	g := NewGate(db, "u_g", nil)
	g.now = func() time.Time { return fixed }
	// 只有昨日历史行（up=10.5/down=9.5），今日无行 → 不得拿昨日充数
	if _, err := db.InsertRows("stk_limit", store.TableColumns("stk_limit"), []map[string]any{
		{"ts_code": "600002.SH", "trade_date": "20261216", "up_limit": 10.5, "down_limit": 9.5},
	}); err != nil {
		t.Fatalf("insert stk_limit: %v", err)
	}
	cfg := qmtCfg()
	cfg.RiskGate.LimitUpBlockBuy = true
	cfg.RiskGate.LimitDownBlockSell = boolPtr(true)
	o := LiveOrder{Code: "600002.SH", Name: "*ST测试", Side: SideBuy, PrevClose: 10, Price: 10.6, Qty: 100, Amount: 1060, StalenessMs: -1}
	if why := g.checkLimitPrice(cfg, o); why != "" {
		t.Fatalf("ST 无当日行按 9.9%% 前缀，10.6 不应拦（不得误用昨日 10.5 行）: %s", why)
	}
	o.Price = 10.99
	if why := g.checkLimitPrice(cfg, o); !strings.Contains(why, "涨停不可追买") {
		t.Fatalf("ST 无当日行按 9.9%% 前缀，10.99 应拦: %q", why)
	}
	o.Side = SideSell
	o.Price = 9.01
	if why := g.checkLimitPrice(cfg, o); !strings.Contains(why, "跌停不可追卖") {
		t.Fatalf("ST 无当日行按 9.9%% 前缀，9.01 应拦: %q", why)
	}
	o.Price = 9.1
	if why := g.checkLimitPrice(cfg, o); why != "" {
		t.Fatalf("ST 无当日行按 9.9%% 前缀，9.1 不应拦: %s", why)
	}
}
