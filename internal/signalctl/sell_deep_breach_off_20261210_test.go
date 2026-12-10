// sell_deep_breach_off_20261210_test.go — §CLOUD-BOX-UNIFY ITEM-8「深破腿取消」行为腿（2026-12-10）。
//
// 背景：owner 2026-12-10 裁定（方案 docs/PLAN_CLOUD_BOX_UNIFY_20261210.md §10.2 ITEM-8）
// 只保留 −7% 止损，删掉 −14% 深破兜底（DeepStopMult 出厂 2 → 0）。这条改动最容易以
// 三种方式静默回潮，本文件各钉一枚行为腿：
//
//  1. **「0 值陷阱」**：`sellParamsOf` 必须把 0 读成「这条腿不存在」（dm=0），
//     回落成「默认 2」会让 −15% 的票继续被判深破；
//  2. **判据前置**：`sellProbe` 的深破分支必须有 `p.dm > 0` 前置——写成 `pnl <= -sl*dm`
//     在 dm=0 时等价于「任何浮亏都是深破」，会把所有亏损票一次性清仓；
//  3. **锚点对照表**：`anchorLineAt` 同一条判据，缺前置会让对照表把浮亏票全标成深破。
//
// 显式给出 DeepStopMult>0 时行为必须与改前逐字节一致（那条腿仍然可用，只是不再出厂打开），
// 这一点由 sell_test.go / sell_boost_test.go 的既有矩阵负责，本文件不重复。
package signalctl

import (
	"testing"
	"time"

	"quant-trading-v2/internal/config"
)

// TestSellParamsDeepBreachDefaultOff 出厂深破倍数必须为 0（腿关闭），负值同样读成关闭。
func TestSellParamsDeepBreachDefaultOff(t *testing.T) {
	if def := sellParamsOf(config.DefaultDisciplineConfig()); def.dm != 0 {
		t.Fatalf("ITEM-8 出厂深破倍数必须为 0（腿关闭），得 dm=%v", def.dm)
	}
	if got := sellParamsOf(config.DisciplineConfig{StopLossPct: 7, DeepStopMult: -2}).dm; got != 0 {
		t.Fatalf("负值深破倍数必须读成关闭（dm=0），得 dm=%v", got)
	}
	if got := sellParamsOf(config.DisciplineConfig{StopLossPct: 7, DeepStopMult: 2}).dm; got != 2 {
		t.Fatalf("显式 2 倍深破必须被采纳，得 dm=%v", got)
	}
}

// TestSellDeepBreachOffKeepsStopLossOnly 关闭态下 −15% 与 −17% 都只落 −7% 止损线，
// 绝不会被判成深破；且观察窗走完照样清仓（保护腿不因取消深破而消失）。
func TestSellDeepBreachOffKeepsStopLossOnly(t *testing.T) {
	pol := Policy{Discipline: config.DisciplineConfig{StopLossPct: 7}} // 出厂 tp=0 / dm=0
	for _, px := range []float64{8.5, 8.3} {                           // −15% / −17%，都在旧深破线（−14%）外侧
		c := New()
		in := sellIn("600020", px)
		in.Bull = freshBull(st(10, 0))
		if d := judgeOff(c, "600020", in, pol, st(10, 0)); d != nil {
			t.Fatalf("px=%v 首触不应处置，得 %+v", px, d)
		}
		if s := stateOf(t, c, "600020"); s.Line != SellLineStopLoss {
			t.Fatalf("px=%v 深破腿关闭后必须落止损线（不是深破），得 %v", px, s.Line)
		}
		// 观察窗走完 + 浮亏优先 ⇒ 照旧清仓。
		d := judgeOff(c, "600020", in, pol, st(10, 30))
		if d == nil || d.Action != SellActionClose {
			t.Fatalf("px=%v 止损线窗结算必须清仓，得 %+v", px, d)
		}
	}
}

// TestSellDeepBreachOffAnchorLine 锚点对照表同样不得在关闭态报深破线。
func TestSellDeepBreachOffAnchorLine(t *testing.T) {
	p := sellParamsOf(config.DisciplineConfig{StopLossPct: 7}) // dm=0
	// 签名是 (basis, cur, high, p)：成本 10、现价 8.3（−17%）。
	if line := anchorLineAt(10, 8.3, 10, p); line == SellLineDeepBreach {
		t.Fatalf("深破腿关闭时锚点口径不得判深破线，得 %v", line)
	}
	if line := anchorLineAt(10, 8.3, 10, p); line != SellLineStopLoss {
		t.Fatalf("−17%% 在关闭态应落止损线，得 %v", line)
	}
	// 显式打开后同一组输入照旧能判出深破（证明前置没把整条腿废掉）。
	p2 := sellParamsOf(config.DisciplineConfig{StopLossPct: 7, DeepStopMult: 2})
	if line := anchorLineAt(10, 8.3, 10, p2); line != SellLineDeepBreach {
		t.Fatalf("显式 2 倍深破必须仍然判得出，得 %v", line)
	}
}

// judgeOff 与 sell_test.go 的 judge 同形，但用调用方给定的 Policy（本文件要的公正是关闭态），
// 避免借用那个显式写回 tp=15/dm=2 的夹具而把要测的东西绕过去。
func judgeOff(c *Controller, code string, in SellInput, pol Policy, now time.Time) *SellDisposal {
	return c.JudgeSell(ChannelLive, "u1", in, pol, now)
}
