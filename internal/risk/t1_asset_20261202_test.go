// t1_asset_20261202_test.go — §POSITION-LAYER B10 行为锁：T+N 由**资产规格**决定。
//
// owner 2026-12-02 裁决（D6）：黄金实盘要开，而**实物金 ETF 是 T+0**（当日买当日卖
// 就是它的核心玩法）；黄金股 ETF 仍是 T+1（标的是 A 股金矿股）。两者同在 `gold_etf`
// 类里，所以判据必须落在 `AssetSpec.TPlusN`，不许按"类"一刀切。
//
// 三条断言：
//
//	① 实物金 ETF（518880）当日买入 600 后，当日可卖量 = **全部持仓**（T+0）；
//	② 黄金股 ETF（517400，`TPlusN=1`）同样种法下当日可卖量仍只剩底仓（T+1 不变）；
//	③ A 股（600000）逐字不变（改造不许顺手动默认资产）。
package risk

import (
	"testing"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/store"
)

// t1SeedCode 与 t1Seed 同形，但可指定代码（B10 要按资产分叉）。
func t1SeedCode(t *testing.T, db *store.DB, userID, code string, baseQty, todayQty int) {
	t.Helper()
	now := cntime.Now()
	yesterday := cntime.In(now).AddDate(0, 0, -1).Format("2006-01-02") + " 14:00:00"
	today := cntime.In(now).Format("2006-01-02") + " 09:35:00"
	if baseQty > 0 {
		if err := db.ApplyRealFill(store.RealFill{
			OrderID: "O-Y-" + code, Code: code, Side: "买入", Price: 10, Qty: baseQty,
			Amount: 10 * float64(baseQty), TradedAt: yesterday, SignalID: "SIG-Y", UserID: userID,
		}); err != nil {
			t.Fatalf("种昨日底仓 %s: %v", code, err)
		}
	}
	if todayQty > 0 {
		if err := db.ApplyRealFill(store.RealFill{
			OrderID: "O-T-" + code, Code: code, Side: "买入", Price: 11, Qty: todayQty,
			Amount: 11 * float64(todayQty), TradedAt: today, SignalID: "SIG-T", UserID: userID,
		}); err != nil {
			t.Fatalf("种当日买入 %s: %v", code, err)
		}
	}
}

func TestT1SellableFollowsAssetSpec(t *testing.T) {
	cases := []struct {
		code string
		pass bool
		why  string
	}{
		{"518880", true, "实物金 ETF 是 T+0：当日买入不占可卖量（请求 1000 == 持仓 1000）"},
		{"517400", false, "黄金股 ETF 仍是 T+1：与实物金同在 gold_etf 类但不许一起放"},
		{"600000", false, "A 股逐字不变"},
	}
	for _, c := range cases {
		db := t1DB(t)
		uid := "u_t1_" + c.code
		t1SeedCode(t, db, uid, c.code, 400, 600)
		g := NewGate(db, uid, nil)
		// 账本口径（BuyableQtyForUserSell）**不按资产分叉**，恒 400：T+0 的分叉只发生在
		// 风控闸里（改账本口径会影响纸面/报表等一串读面，B10 明确只动闸）。
		if got := db.BuyableQtyForUserSell(uid, c.code, g.today()); got != 400 {
			t.Fatalf("%s 账本可卖量应为 400, got %d", c.code, got)
		}
		o := liveOrder(SideSell)
		o.Code = c.code
		o.Qty = 1000
		o.Amount = 10000
		v := g.CheckLiveOrder(qmtCfg(), o)
		if v.Pass != c.pass {
			t.Fatalf("%s pass=%v want %v：%s（裁决=%+v）", c.code, v.Pass, c.pass, c.why, v)
		}
		if !c.pass && v.Gate != "t1_sellable" {
			t.Fatalf("%s 应命中 t1_sellable, got %q（%s）", c.code, v.Gate, c.why)
		}
	}
}

// TestT0AssetPassesSameDaySell 单独把 T+0 的"放行"那一半钉住（上面那组是"拦"的等值锁）。
func TestT0AssetPassesSameDaySell(t *testing.T) {
	db := t1DB(t)
	t1SeedCode(t, db, "u_t0", "518880", 400, 600)
	g := NewGate(db, "u_t0", nil)
	o := liveOrder(SideSell)
	o.Code = "518880"
	o.Qty = 1000
	o.Amount = 10000
	if v := g.CheckLiveOrder(qmtCfg(), o); !v.Pass {
		t.Fatalf("实物金 ETF 当日 1000 股应可卖（T+0），实得 %+v", v)
	}
}
