// sell_line_shift_20261201_test.go — 信号位移（"挪线"）守护测试（§SELL-LEG-GUARD §6.0/§6.3 G）。
//
// 背景（owner 2026-12-01 裁决，覆盖 2026-10-12 的"延持次数上限"口径）：
// 旧的"延持"是**价格越过线之后还待在线外等信号**，语义缺陷只能靠次数上限兜底（000063 事故：
// −6.4% 一路延持 22 次拿到收盘）。新口径是**把线搬到别处**：
//
//	做多（新鲜）⇒ 止盈点调高、止损/减仓点调低（更宽）——让利润跑
//	做空（确认）⇒ 止盈点调低、止损/减仓点调高（更紧）——早落袋、早离场
//	无信号      ⇒ 出厂线，到线就执行
//
// 统一式 `XEff = X + dir*ΔX`（方向只在 dir 里出现一次，所有 Δ 都是正数）。
// 延持（`Extends`）随之退役：字段恒 0，`MaxExtends` 键保留解析但不再参与判定。
//
// 七条断言对应方案 §6.3 G（dir=0 零行为 / +1 / −1 / 清仓封顶 / 减仓兜底 / 深破不位移 /
// 延持已退役），另加两条本批施工期必须钉住的行为：**窗解锁**（线挪开后价格回到线内 ⇒ 解窗）与
// **深破压过一切**（单向棘轮，信号解不开）。
//
// English: guard tests for the signal line shift (owner 2026-12-01). The old "deferral" is retired:
// signals now move the lines themselves (bull widens, bear tightens), the shift is a pure function of
// direction, and deep breach stays a one-way ratchet. An open window is released once the price is
// back on the correct side of the *shifted* line.
package signalctl

import (
	"strings"
	"testing"

	"quant-trading-v2/internal/config"
)

// shiftOf 用出厂纪律算一条持仓的信号位移（同包测试特权：直接调纯函数）。
// §14.1（2026-12-10）起出厂止盈默认 0（关闭）；位移表仍按「显式 15% 止盈」考核，
// 因为那张表描述的是有固定止盈点时的挪线行为，关闭态另有断言。
func shiftOf(dir int) lineShift {
	cfg := config.DefaultDisciplineConfig()
	cfg.TakeProfitPct = 15
	return signalLineShift(dir, sellParamsOf(cfg))
}

// TestSellLineShiftNoSignalIsByteIdentical dir=0 必须与出厂档**逐字段**一致：
// 无信号轮次的行为一个字节都不许变（这是位移上线的基准态反证锁）。
func TestSellLineShiftNoSignalIsByteIdentical(t *testing.T) {
	cfg := config.DefaultDisciplineConfig()
	cfg.TakeProfitPct = 15 // §14.1 出厂止盈默认 0；本条考核的是「有显式止盈点」时的基准态
	sh := signalLineShift(0, sellParamsOf(cfg))
	if sh.Dir != 0 || sh.Capped || sh.Reduced {
		t.Fatalf("无信号不该有方向/封顶/兜底标记，得 %+v", sh)
	}
	if sh.TP != cfg.TakeProfitPct || sh.SL != cfg.StopLossPct ||
		sh.Reduce != cfg.ReducePct || sh.PB != cfg.MaxPullbackPct {
		t.Fatalf("dir=0 四线必须等于出厂档 %v/%v/%v/%v，得 %v/%v/%v/%v",
			cfg.TakeProfitPct, cfg.StopLossPct, cfg.ReducePct, cfg.MaxPullbackPct,
			sh.TP, sh.SL, sh.Reduce, sh.PB)
	}
	if sh.TP != 15 || sh.SL != 7 || sh.Reduce != 4 || sh.PB != 7 {
		t.Fatalf("出厂档应为 15/7/4/7，得 %v/%v/%v/%v", sh.TP, sh.SL, sh.Reduce, sh.PB)
	}
}

// TestSellLineShiftDirectionTable 表驱动逐行对 §6.0 那张表：
// 做多 18/8/5/8（止盈更远、清仓更深、减半更深、回撤容忍更大）；
// 做空 12/6/3/6（全部反向收紧）。
func TestSellLineShiftDirectionTable(t *testing.T) {
	cases := []struct {
		name               string
		dir                int
		tp, sl, reduce, pb float64
	}{
		{"bull", +1, 18, 8, 5, 8},
		{"bear", -1, 12, 6, 3, 6},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sh := shiftOf(tc.dir)
			if sh.Dir != tc.dir {
				t.Fatalf("方向应为 %d，得 %d", tc.dir, sh.Dir)
			}
			if sh.TP != tc.tp || sh.SL != tc.sl || sh.Reduce != tc.reduce || sh.PB != tc.pb {
				t.Fatalf("%s 应为 %v/%v/%v/%v，得 %v/%v/%v/%v",
					tc.name, tc.tp, tc.sl, tc.reduce, tc.pb, sh.TP, sh.SL, sh.Reduce, sh.PB)
			}
			if sh.Reduced {
				t.Fatalf("%s 不该触发减仓兜底，得 %+v", tc.name, sh)
			}
		})
	}
}

// TestSellLineShiftClearLineCap 清仓线单独封顶（D-6：四板统一最多挪 1 个点）：
// 即使把 `sig_shift_sl_pts` 配成 3，`slEff` 仍必须是 7+1=8，且 Capped 必须为真（读数要看得见）。
func TestSellLineShiftClearLineCap(t *testing.T) {
	cfg := config.DefaultDisciplineConfig()
	cfg.SigShiftSLPts = 3 // 显式想挪 3 个点
	sh := signalLineShift(+1, sellParamsOf(cfg))
	if sh.SL != 8 {
		t.Fatalf("清仓线封顶 1 个点后应为 8，得 %v", sh.SL)
	}
	if !sh.Capped {
		t.Fatalf("撞到清仓封顶必须留痕，得 %+v", sh)
	}
}

// TestSellLineShiftReduceFallback 减仓线兜底（边界①）：把 `sig_shift_reduce_pts` 配成 5 ⇒
// redEff=4+5=9 >= slEff=8 ⇒ 必须回落 `slEff*0.5=4`，且 `Reduced=true`。
// 这条兜底是"半仓与全平绝不落在同一个价位"的最后一道。
func TestSellLineShiftReduceFallback(t *testing.T) {
	cfg := config.DefaultDisciplineConfig()
	cfg.SigShiftReducePts = 5
	cfg.SigShiftMaxPts = 10 // 放开总量上限，否则 Δ 会先被夹到 3、到不了兜底分支
	sh := signalLineShift(+1, sellParamsOf(cfg))
	if sh.SL != 8 {
		t.Fatalf("清仓线应仍为 8，得 %v", sh.SL)
	}
	if sh.Reduce != 4 {
		t.Fatalf("减仓线兜底应为 slEff*0.5=4，得 %v", sh.Reduce)
	}
	if !sh.Reduced {
		t.Fatalf("走了兜底必须留痕，得 %+v", sh)
	}
}

// TestSellLineShiftDeepBreachFollowsClearLine 深破线跟着清仓线走（`deepEff = 2*slEff`），
// 但深破**本身不看信号**：做多把清仓线挪到 −8%，深破随之到 −16%（而不是"信号把深破减半"）。
// 行为腿：同一价位 −15% 在无信号时是深破（−15 <= −14），有做多信号时只是清仓线（−15 > −16）。
func TestSellLineShiftDeepBreachFollowsClearLine(t *testing.T) {
	if sh := shiftOf(0); sh.SL*2 != 14 {
		t.Fatalf("无信号深破应为 2*7=14，得 %v", sh.SL*2)
	}
	if sh := shiftOf(+1); sh.SL*2 != 16 {
		t.Fatalf("做多深破应为 2*8=16，得 %v", sh.SL*2)
	}

	// 无信号 + −15% ⇒ 深破。
	c := New()
	in := sellIn("600071", 8.5) // −15%
	if d := judge(c, "600071", in, st(10, 0)); d != nil {
		t.Fatalf("首触不应处置，得 %+v", d)
	}
	if s := stateOf(t, c, "600071"); s.Line != SellLineDeepBreach {
		t.Fatalf("无信号 −15%% 应锁定深破线，得 %v", s.Line)
	}

	// 做多信号 + −15% ⇒ 只是清仓线（深破在 −16%）。
	c2 := New()
	in2 := sellIn("600072", 8.5)
	in2.Bull = freshBull(st(10, 0))
	if d := judge(c2, "600072", in2, st(10, 0)); d != nil {
		t.Fatalf("首触不应处置，得 %+v", d)
	}
	if s := stateOf(t, c2, "600072"); s.Line != SellLineStopLoss {
		t.Fatalf("做多信号下 −15%% 应落在清仓线（−8%%）而非深破（−16%%），得 %v", s.Line)
	}
}

// TestSellLineShiftReleasesWindowWhenPriceBackInside 窗解锁（§6.0 施工期定的语义）：
// 窗已按 −7% 开好，随后做多信号把清仓线挪到 −8%，现价 −7.5% 已在线的正确一侧 ⇒ 必须解锁，
// 本轮不处置。没有这一步，"信号在就把线挪走"对已开窗的仓位等于零效果。
func TestSellLineShiftReleasesWindowWhenPriceBackInside(t *testing.T) {
	c := New()
	in := sellIn("600073", 9.25) // −7.5%，无信号 ⇒ 触 −7% 清仓线
	if d := judge(c, "600073", in, st(10, 0)); d != nil {
		t.Fatalf("首触不应处置，得 %+v", d)
	}
	if s := stateOf(t, c, "600073"); s.Line != SellLineStopLoss {
		t.Fatalf("首触应锁定清仓线，得 %v", s.Line)
	}

	// 做多信号出现：清仓线挪到 −8%，现价 −7.5% 回到线内 ⇒ 解锁，不处置。
	in.Bull = freshBull(st(10, 5))
	if d := judge(c, "600073", in, st(10, 5)); d != nil {
		t.Fatalf("位移后现价回到线内不应处置，得 %+v", d)
	}
	s := stateOf(t, c, "600073")
	if s.Line != SellLineNone || !s.SettleStart.IsZero() || s.WindowMin != 0 {
		t.Fatalf("位移后应解除观察窗（线/结算点/窗长清零），得 %+v", s)
	}
	if s.ShiftDir != +1 {
		t.Fatalf("位移方向应留痕为 +1，得 %d", s.ShiftDir)
	}

	// 无信号轮次不许因价格自己飘回线内而解锁（边界⑤插针过滤原样保留）：
	c2 := New()
	in2 := sellIn("600074", 9.25)
	if d := judge(c2, "600074", in2, st(10, 0)); d != nil {
		t.Fatalf("首触不应处置，得 %+v", d)
	}
	in2.CurPrice = 9.4 // −6%，回到 −7% 线内
	if d := judge(c2, "600074", in2, st(10, 5)); d != nil {
		t.Fatalf("无信号窗内不应处置，得 %+v", d)
	}
	if s2 := stateOf(t, c2, "600074"); s2.Line != SellLineStopLoss {
		t.Fatalf("无信号时窗内线不许解锁（边界⑤），得 %v", s2.Line)
	}
}

// TestSellLineShiftDeferralRetired 延持已退役（D-8）：
// `Extends` 恒 0；连续 5 轮"信号在 + 已越线"仍**直接给出处置**（不再 `Extends++` 后 hold）。
// 五个独立代码各跑一遍，避免"确认后重放"混淆"是否真的在判定"。
func TestSellLineShiftDeferralRetired(t *testing.T) {
	codes := []string{"600081", "600082", "600083", "600084", "600085"}
	for _, code := range codes {
		c := New()
		in := sellIn(code, 9.15) // −8.5%：做多位移后（清仓 −8%）仍在线的外侧
		in.Bull = freshBull(st(10, 0))
		if d := judge(c, code, in, st(10, 0)); d != nil {
			t.Fatalf("%s 首触不应处置，得 %+v", code, d)
		}
		in.Bull = freshBull(st(10, 15))
		d := judge(c, code, in, st(10, 15))
		if d == nil || d.Action != SellActionClose {
			t.Fatalf("%s 窗结算应直接全平（延持已退役），得 %+v", code, d)
		}
		if !strings.Contains(d.Reason, "止损清仓线窗结算") {
			t.Fatalf("%s 理由应为清仓线结算，得 %q", code, d.Reason)
		}
		if s := stateOf(t, c, code); s.Extends != 0 {
			t.Fatalf("%s Extends 应恒 0（延持退役），得 %d", code, s.Extends)
		}
	}
}

// TestSellLineShiftDeepBreachOverridesWindow 深破压过一切（边界④，单向棘轮）：
// 窗已按清仓线开好，随后砸穿深破（−20%），即使有做多信号也必须无条件全平；窗解锁不许把它解开。
func TestSellLineShiftDeepBreachOverridesWindow(t *testing.T) {
	c := New()
	in := sellIn("600091", 9.25) // −7.5% 触清仓线
	if d := judge(c, "600091", in, st(10, 0)); d != nil {
		t.Fatalf("首触不应处置，得 %+v", d)
	}
	in.CurPrice = 8.0 // −20%，做多位移后深破在 −16%
	in.Bull = freshBull(st(10, 15))
	d := judge(c, "600091", in, st(10, 15))
	if d == nil || d.Action != SellActionClose || !strings.Contains(d.Reason, "深破") {
		t.Fatalf("深破应无条件全平（信号解不开单向棘轮），得 %+v", d)
	}
}

// TestSellLineShiftBearTightensLines 做空信号收紧（不是放宽）：
// −6.5% 在无信号时只是减仓线（−4%），做空信号把清仓线挪到 −6% ⇒ 直接落在清仓线。
func TestSellLineShiftBearTightensLines(t *testing.T) {
	// 基准：无信号 −6.5% 落在减仓线。
	c1 := New()
	in1 := sellIn("600101", 9.35)
	if d := judge(c1, "600101", in1, st(10, 0)); d != nil {
		t.Fatalf("首触不应处置，得 %+v", d)
	}
	if s := stateOf(t, c1, "600101"); s.Line != SellLineReduce {
		t.Fatalf("无信号 −6.5%% 应落在减仓线，得 %v", s.Line)
	}

	// 单源利空（不足以即时硬清）但方向为做空 ⇒ 清仓线收紧到 −6%，同一价位落在清仓线。
	c2 := New()
	in2 := SellInput{Code: "600102", EntryPrice: 10, CurPrice: 9.35,
		Bear: BearConfirm{Hit: true, Verified: BearVerifiedSingle}}
	if d := judge(c2, "600102", in2, st(10, 0)); d != nil {
		t.Fatalf("单源利空首触不应即时硬清，得 %+v", d)
	}
	if s := stateOf(t, c2, "600102"); s.Line != SellLineStopLoss {
		t.Fatalf("做空位移下 −6.5%% 应落在清仓线（−6%%），得 %v", s.Line)
	}
	if s := stateOf(t, c2, "600102"); s.ShiftDir != -1 {
		t.Fatalf("做空方向应留痕为 −1，得 %d", s.ShiftDir)
	}
}

// TestSellLineShiftBearDualStillHardClears 双源利空 + 触清仓线 ⇒ 语义①当轮硬清（不等窗）。
// 这是"做空加速"的极致形态，位移不许把它降级成观察窗。
func TestSellLineShiftBearDualStillHardClears(t *testing.T) {
	c := New()
	in := SellInput{Code: "600103", EntryPrice: 10, CurPrice: 9.35,
		Bear: BearConfirm{Hit: true, Verified: BearVerifiedDual}}
	d := judge(c, "600103", in, st(10, 0))
	if d == nil || d.Action != SellActionClose {
		t.Fatalf("双源利空触清仓线应即时硬清，得 %+v", d)
	}
	if !strings.Contains(d.Reason, "即时硬清") {
		t.Fatalf("理由应点明即时硬清，得 %q", d.Reason)
	}
}
