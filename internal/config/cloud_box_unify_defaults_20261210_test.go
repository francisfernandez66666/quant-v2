// cloud_box_unify_defaults_20261210_test.go — §CLOUD-BOX-UNIFY 出厂值锁（2026-12-10）。
//
// 本批 owner 裁定的共同形态是「把某个数改成 0，用 0 表示该闸/该腿关闭」。这类改动有一个
// 统一的风险：**值改了、判据没跟上**，或者反过来（判据加了 >0 前置、值忘了归零）。
// 这里把「值」这一半钉死在 config 包（判据那一半分别由 signalctl/trading/载体用例覆盖）：
//
//   - ITEM-3：实盘 MaxPositions 10 → 0（不按只数限仓）；
//   - ITEM-6：DailyMaxBuys 20 → 0、DailyBudgetAmount 100000 → 0；
//   - ITEM-8：DeepStopMult 2 → 0（−14% 深破腿取消，只留 −7% 止损）；
//   - §14.1：TakeProfitPct 15 → 0（固定止盈取消，改由移动止盈接管）；
//   - ITEM-2：T 战略仓上限 50 → 30（夹取区间 [25,50] 不变）。
//
// 同时钉住「0 不是新出厂默认值被别的默认值盖掉」：模拟盘 PaperConfig.MaxPositions 仍是 10
// （纸面风控与实盘敞口是两件事，本批没有动它），避免有人看到一个 MaxPositions=0 就把两处一起改。
package config

import "testing"

// TestCloudBoxUnifyFactoryZeros ITEM-3/6/8/§14.1 的出厂归零必须在场且可序列化回读。
func TestCloudBoxUnifyFactoryZeros(t *testing.T) {
	q := DefaultQMTConfig()
	if q.MaxPositions != 0 {
		t.Fatalf("ITEM-3 实盘 MaxPositions 出厂应为 0（不按只数限仓），得 %d", q.MaxPositions)
	}
	if q.DailyMaxBuys != 0 {
		t.Fatalf("ITEM-6 DailyMaxBuys 出厂应为 0，得 %d", q.DailyMaxBuys)
	}
	if q.DailyBudgetAmount != 0 {
		t.Fatalf("ITEM-6 DailyBudgetAmount 出厂应为 0，得 %v", q.DailyBudgetAmount)
	}
	// 模拟盘不受 ITEM-3 影响：两处同名异义，保持 10。
	if p := (PaperConfig{}); p.MaxPositions != 0 {
		t.Fatalf("PaperConfig 零值 MaxPositions 应为 0（无人显式配置时不做纸面限仓）")
	}
	if Paper := DefaultRules.Paper; Paper.MaxPositions != 10 {
		t.Fatalf("模拟盘 PaperConfig.MaxPositions 出厂仍应为 10（ITEM-3 只动实盘），得 %d", Paper.MaxPositions)
	}

	d := DefaultDisciplineConfig()
	if d.DeepStopMult != 0 {
		t.Fatalf("ITEM-8 DeepStopMult 出厂应为 0（深破腿取消），得 %v", d.DeepStopMult)
	}
	if d.TakeProfitPct != 0 {
		t.Fatalf("§14.1 TakeProfitPct 出厂应为 0（固定止盈关闭），得 %v", d.TakeProfitPct)
	}
	// 止损必须仍在：ITEM-8 删的是深破，不是止损。
	if d.StopLossPct != 7 {
		t.Fatalf("ITEM-8 只删深破腿，止损仍应为 7%%，得 %v", d.StopLossPct)
	}
	if d.ReducePct != 4 {
		t.Fatalf("ITEM-8 不动减仓腿，减仓仍应为 4%%，得 %v", d.ReducePct)
	}
}

// TestCloudBoxUnifyTIntradayCap30 ITEM-2：默认 30，显式正数仍按 [25,50] 夹取。
func TestCloudBoxUnifyTIntradayCap30(t *testing.T) {
	if got := (&TConfig{}).TIntradayCapPct(); got != 30 {
		t.Fatalf("ITEM-2 T 战略仓上限出厂应为 30，得 %v", got)
	}
	// 夹取区间不变：10 → 25、80 → 50（越界只夹不改架构）。
	if got := (&TConfig{IntradayCapPct: 10}).TIntradayCapPct(); got != 25 {
		t.Fatalf("低于下限应夹到 25，得 %v", got)
	}
	if got := (&TConfig{IntradayCapPct: 80}).TIntradayCapPct(); got != 50 {
		t.Fatalf("高于上限应夹到 50，得 %v", got)
	}
}
