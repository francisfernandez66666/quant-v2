// sell_take_profit_off_20261210_test.go — §14.1「固定止盈默认关闭」行为腿（2026-12-10）。
//
// 背景：owner 2026-12-10 裁定取消固定止盈（方案 docs/PLAN_CLOUD_BOX_UNIFY_20261210.md §14.1）：
// 出厂 `TakeProfitPct` 由 15 改为 0，且**所有消费点把 0 读成「这条线不存在」**，不再回落 15。
// 这条改动最容易以两种方式静默回潮，本文件各钉一枚行为腿：
//
//  1. `sellParamsOf` 对 0/负值的解析：必须落到 tp=0（关闭），只有显式正数才启用；
//  2. `sellProbe` 的固定止盈分支：tp=0 时绝不能把「盈亏 ≥ 0」当成止盈线（平价以上的票
//     全被误触发）；显式给出止盈点时行为与改前逐字节一致。
//
// 另外钉住 `signalLineShift` 在关闭态不会把止盈点从 0 抬起来——否则一次做多信号就会
// 凭空造出一条止盈线（`shiftOne` 的 `base<=0` 早退是这件事的结构性保证，这里把它变成可测）。
//
// 刻意不测：移动止盈（`SellLineTrail`）仍独立工作，由 sell_test.go 既有的回撤用例覆盖；
// 关闭固定止盈后「止盈不断腿」的证据在载体侧（Stage-0 依赖 tp_plan/峰值，与本内核无关）。
package signalctl

import (
	"testing"

	"quant-trading-v2/internal/config"
)

// TestSellParamsTakeProfitDefaultOff 出厂必须关闭固定止盈，0 与负值一律读成关闭，
// 只有显式正数才启用（这是内核「尊重账号显式值」的唯一入口）。
func TestSellParamsTakeProfitDefaultOff(t *testing.T) {
	def := sellParamsOf(config.DefaultDisciplineConfig())
	if def.tp != 0 {
		t.Fatalf("§14.1 出厂固定止盈必须关闭（tp=0），得 tp=%v", def.tp)
	}
	if got := sellParamsOf(config.DisciplineConfig{TakeProfitPct: -5}).tp; got != 0 {
		t.Fatalf("负值止盈必须读成关闭（tp=0），得 tp=%v", got)
	}
	if got := sellParamsOf(config.DisciplineConfig{TakeProfitPct: 15}).tp; got != 15 {
		t.Fatalf("显式 15%% 止盈必须被采纳，得 tp=%v", got)
	}
}

// TestSellProbeFixedTakeProfitDisabled 关闭态（空 Policy ⇒ tp=0）下，+20% 浮盈不得
// 产出固定止盈线：0 不是「立即止盈」，是「无此线」。峰值与现价持平，排除移动止盈干扰。
func TestSellProbeFixedTakeProfitDisabled(t *testing.T) {
	c := New()
	in := SellInput{Code: "600002", EntryPrice: 10, HighPrice: 12, CurPrice: 12}
	pol := Policy{} // 无 Discipline ⇒ TakeProfitPct=0 ⇒ 固定止盈关闭
	if d := c.JudgeSell(ChannelLive, "u1", in, pol, st(10, 0)); d != nil {
		t.Fatalf("止盈关闭 + 浮盈 20%% 不得触发任何卖出，得 %+v", d)
	}
	s := stateOf(t, c, "600002")
	if s.Line != SellLineNone {
		t.Fatalf("止盈关闭时判定线应保持 none，得 %v", s.Line)
	}
}

// TestSellProbeFixedTakeProfitExplicit 显式给出止盈点时行为不变：+16% 触 15% 止盈线，
// 首触进入观察窗（不立即卖）。这条与 TestSellProbeFixedTakeProfitDisabled 构成正反两向锁。
func TestSellProbeFixedTakeProfitExplicit(t *testing.T) {
	c := New()
	in := SellInput{Code: "600003", EntryPrice: 10, HighPrice: 11.6, CurPrice: 11.6}
	pol := Policy{Discipline: config.DisciplineConfig{TakeProfitPct: 15}}
	if d := c.JudgeSell(ChannelLive, "u1", in, pol, st(10, 0)); d != nil {
		t.Fatalf("首触止盈线不应立即卖，得 %+v", d)
	}
	s := stateOf(t, c, "600003")
	if s.Line != SellLineTakeProfit {
		t.Fatalf("显式 15%% 止盈 + 浮盈 16%% 应判止盈线，得 %v", s.Line)
	}
}

// TestSellLineShiftKeepsTakeProfitOff 关闭态下做多/做空信号都不得把止盈点从 0 抬起：
// 一旦抬起，就等于用「信号」绕过 owner 的关闭裁定（shiftOne 的 base<=0 早退是保证）。
func TestSellLineShiftKeepsTakeProfitOff(t *testing.T) {
	p := sellParamsOf(config.DefaultDisciplineConfig())
	if p.tp != 0 {
		t.Fatalf("夹具前置：出厂止盈必须关闭")
	}
	for _, dir := range []int{0, 1, -1} {
		sh := signalLineShift(dir, p)
		if sh.TP != 0 {
			t.Fatalf("dir=%d 关闭态止盈点被抬到 %v（必须保持 0）", dir, sh.TP)
		}
	}
}
