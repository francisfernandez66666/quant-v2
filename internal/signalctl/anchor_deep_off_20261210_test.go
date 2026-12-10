// anchor_deep_off_20261210_test.go — §CLOUD-BOX-UNIFY ITEM-8 的线位侧行为腿。
//
// 关掉一条腿有三件事要同时成立：判据不再产出该线、出厂默认是 0、**对外读数不再给一条价**。
// 前两件在 sell.go / discipline.go 已有行为腿；这一件锁第三件：深破腿关闭（`DeepStopMult<=0`）时
// `DeepPriceByCost` / `DeepPriceByAnchor` 必须留 0（"算不出来"），**不能**写成
// `EntryPrice*(1 - sl*0/100) = 成本价` —— 那会让签认的人把"成本价"读成"深破线挂在成本上"，
// 与止盈关闭时把止盈线写成成本价是同一个谎言（§14.1 已按这条口径处理止盈）。
//
// English: when the deep-breach leg is off (`DeepStopMult<=0`), the shadow table must report the deep
// price as 0 ("not computable") instead of silently writing the entry price back, and a positive
// multiplier must restore the real line (the negative lock — otherwise this file is a hollow green).
package signalctl

import (
	"testing"

	"quant-trading-v2/internal/config"
)

// TestAnchorDeepPriceZeroWhenLegOff 关闭态：两侧深破价都必须是 0，且不得等于基准价。
func TestAnchorDeepPriceZeroWhenLegOff(t *testing.T) {
	pol := Policy{Discipline: config.DisciplineConfig{StopLossPct: 7, ReducePct: 4, MaxPullbackPct: 7, DeepStopMult: 0}}
	in := SellInput{Code: "600519.SH", EntryPrice: 10, AnchorPrice: 9, HighPrice: 10, CurPrice: 9.8}
	row := CompareAnchor(in, pol, "live")
	if row.DeepMult != 0 {
		t.Fatalf("阈值回显须如实给 0（该腿关闭），got %v", row.DeepMult)
	}
	if row.DeepPriceByCost != 0 || row.DeepPriceByAnchor != 0 {
		t.Fatalf("深破腿关闭时两侧深破价必须留 0（算不出来），不得写成基准价: cost=%v anchor=%v",
			row.DeepPriceByCost, row.DeepPriceByAnchor)
	}
	if row.DeepPriceByCost == in.EntryPrice || row.DeepPriceByAnchor == in.AnchorPrice {
		t.Fatalf("关闭态把深破价写成了基准价（成本 %.2f / 锚点 %.2f）", in.EntryPrice, in.AnchorPrice)
	}
}

// TestAnchorDeepPriceBackWhenLegOn 反向锁：倍数 >0 时线位必须回来（−7%×2 与 −7%×1.5 各算一遍）。
func TestAnchorDeepPriceBackWhenLegOn(t *testing.T) {
	pol := Policy{Discipline: config.DisciplineConfig{StopLossPct: 7, ReducePct: 4, MaxPullbackPct: 7, DeepStopMult: 2}}
	row := CompareAnchor(SellInput{Code: "600519.SH", EntryPrice: 10, AnchorPrice: 8, HighPrice: 10, CurPrice: 8.5}, pol, "live")
	if row.DeepMult != 2 {
		t.Fatalf("阈值回显须为 2, got %v", row.DeepMult)
	}
	if absDiff(row.DeepPriceByCost, 10*(1-0.07*2)) > 1e-9 {
		t.Fatalf("成本侧深破价 = %v，期望 %.4f", row.DeepPriceByCost, 10*(1-0.07*2))
	}
	if absDiff(row.DeepPriceByAnchor, 8*(1-0.07*2)) > 1e-9 {
		t.Fatalf("锚点侧深破价 = %v，期望 %.4f", row.DeepPriceByAnchor, 8*(1-0.07*2))
	}
}
