// gate_zero_caps_20261210_test.go — §CLOUD-BOX-UNIFY ITEM-3 / ITEM-6 的「0=关」行为腿（云端侧）。
//
// 这一批把三个闸的出厂值写成 0，而三处的放行判据各不相同，不能靠"看起来都判了 <=0"过关：
//   - MaxPositions：`checkMaxPositions` 先看 DynamicBudget，再看 `cfg.MaxPositions<=0`；
//   - DailyMaxBuys：只有 `>0` 才数当日已成交笔数；
//   - DailyBudgetAmount：只有 `>0` 才算当日占用金额。
//
// 只改值不改判据的形态在这里不会红（值已经变 0），所以本文件锁的是**行为**：
// 0 必须放行任意只数 / 任意笔数 / 任意金额，而正数档必须照旧拦住。
//
// English: behaviour legs for the 0-means-off semantics on MaxPositions / DailyMaxBuys /
// DailyBudgetAmount — 0 must not gate anything, while a positive value still refuses.
package risk

import (
	"testing"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/store"
)

// TestGateMaxPositionsZeroMeansUnlimited 0 = 不限只数：账本里已经有 3 只，第 4 只仍要放行。
// 反向锁：同一账本把上限调成 1 时，第 4 只必须被拦（否则本用例只是恒绿的空壳）。
func TestGateMaxPositionsZeroMeansUnlimited(t *testing.T) {
	db := gateDB(t)
	g := NewGate(db, "u_z", nil)
	// 先落 3 只持仓；仓位上限闸在"已有持仓数 >= 上限"时拒新买。
	if _, err := db.UpsertRealPositions([]store.RealPosition{
		{TsCode: "600519.SH", Name: "茅台", Qty: 100, CostPrice: 100},
		{TsCode: "600520.SH", Name: "甲", Qty: 100, CostPrice: 10},
		{TsCode: "600521.SH", Name: "乙", Qty: 100, CostPrice: 10},
	}); err != nil {
		t.Fatalf("pos: %v", err)
	}
	cfg := qmtCfg()
	cfg.MaxPositions = 0
	o := liveOrder(SideBuy)
	if v := g.CheckLiveOrder(cfg, o); !v.Pass {
		t.Fatalf("MaxPositions=0 表示不限只数，持仓 3 只后仍应放行, got %+v", v)
	}
	// 反向锁：上限 1 ⇒ 已持 3 只，必须拦。
	cfg.MaxPositions = 1
	if v := g.CheckLiveOrder(cfg, o); v.Pass {
		t.Fatalf("MaxPositions=1 且已持 3 只时必须拦住新买（负锁不能恒绿）, got %+v", v)
	}
}

// TestGateDailyBuyCapsZeroMeansOff 当日笔数帽与当日金额帽在 0 时都必须放行。
// 这两条闸此前只在 `>0` 分支里生效，本用例用**大量成交 + 大金额**把"0 其实是上限"的
// 半改形态逼出来：只要有人把判据改成 `>=0` 或去掉 `>0` 守卫，这里立刻红。
func TestGateDailyBuyCapsZeroMeansOff(t *testing.T) {
	db := gateDB(t)
	g := NewGate(db, "u_z", nil)
	today := cntime.In(cntime.Now()).Format("2006-01-02")
	// 当日已成交 30 笔买单（远超旧出厂 DailyMaxBuys=20），累计金额 300 万（远超旧 10 万预算）。
	for i := 0; i < 30; i++ {
		if err := db.ApplyRealFill(store.RealFill{
			OrderID: "Z" + string(rune('A'+i%26)) + string(rune('0'+i/26)),
			Code:    "60000" + string(rune('0'+i%10)) + ".SH",
			Side:    "买入", Price: 10, Qty: 10000, Amount: 100000,
			UserID: "u_z", TradedAt: today + " 09:3" + string(rune('0'+i%10)) + ":00",
		}); err != nil {
			t.Fatalf("fill #%d: %v", i, err)
		}
	}
	cfg := qmtCfg()
	cfg.DailyMaxBuys = 0
	cfg.DailyBudgetAmount = 0
	// 现金闸不在这条用例的考察范围：给一个足够大的可用现金，避免它抢先把单拦掉
	// （否则本用例读到的是「可用资金不足」，看起来红但其实与 0=关 无关）。
	if err := db.UpsertRealAccount(store.RealAccount{
		UserID: "u_z", AvailableCash: 10000000,
		UpdatedAt: cntime.In(cntime.Now()).Format("2006-01-02 15:04:05"),
	}); err != nil {
		t.Fatalf("account: %v", err)
	}
	o := liveOrder(SideBuy)
	o.Amount = 500000
	if v := g.CheckLiveOrder(cfg, o); !v.Pass {
		t.Fatalf("DailyMaxBuys=0 且 DailyBudgetAmount=0 时必须放行（已成交 30 笔/300 万）, got %+v", v)
	}
	// 反向锁：笔数帽设成 1 ⇒ 已成交 30 笔，必须拦。
	cfg.DailyMaxBuys = 1
	if v := g.CheckLiveOrder(cfg, o); v.Pass {
		t.Fatalf("DailyMaxBuys=1 时必须拦住（负锁不能恒绿）, got %+v", v)
	}
	// 反向锁：金额帽设成 1000 ⇒ 当日已用 300 万，必须拦。
	cfg.DailyMaxBuys = 0
	cfg.DailyBudgetAmount = 1000
	if v := g.CheckLiveOrder(cfg, o); v.Pass {
		t.Fatalf("DailyBudgetAmount=1000 时必须拦住（负锁不能恒绿）, got %+v", v)
	}
}
