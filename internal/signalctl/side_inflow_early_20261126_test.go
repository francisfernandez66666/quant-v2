// side_inflow_early_20261126_test.go — §SIDE-INFLOW-EARLY 纯函数锁（2026-11-26）。
//
// 背景：09:30–11:00 斜率成不了桶（需要两个相邻完整 30 分钟桶），冷启动分支一律返回
// `cold_start_bear` ⇒ 动态目标被压在 35%。可"净流入 + 放量"这两条读数当时是有的，
// 于是 owner 裁了一条有界早释：成立即落 `range`（ramp 恒 1.0），但不落 bull——
// bull 还要求斜率"改善"，而斜率此刻根本不存在。
//
// 这一批锁钉的是**边界**：缺量能/缺指数/已回落/当日已释放过，一个都不能放开；
// 而释放之后净流入仍在（≥ fade）不许被 bear 剧本收回。
//
// English: pure-function locks for the cold-start early release (inflow + volume surge),
// its hard prerequisites, the sticky fade flag and the latch precedence.
package signalctl

import (
	"math"
	"testing"

	"quant-trading-v2/internal/config"
)

// TestSideInflowEarlyYieldsToConfirmedBull 2026-11-30 §SIDE-BULL-OVER-EARLY：
// 早释原本无条件先返回，而它的条件（净流入 + 放量 + 指数）下午比 bull 更早成立 ⇒
// 状态机已翻 bull、斜率也确认改善时剧本仍被钉在 range/1.00，bull 的 L3 乘子
// 结构性拿不到（现网 2026-11-30 13:2x：market_delta=0.5488、状态 bull 却仍是 range）。
func TestSideInflowEarlyYieldsToConfirmedBull(t *testing.T) {
	in := sideInput()
	in.MarketState = "bull"
	in.MarketDelta = 0.55
	in.SlopeDelta = config.CarrierSideFlowSlopeStep() // 改善确认（>= +0.15）
	in.VolSurgeDelta = 1.0
	in.VolValid = true
	in.InflowReleased = true
	in.IndexChangePct = config.CarrierSidePMIndexRisePct()
	in.GapPct = config.CarrierSideGapHighPct()
	st := DecideSidePolicy(in)
	if st.Mode != SidePolicyBull || st.Reason != "bull_mirror" {
		t.Fatalf("confirmed bull must win over early release, got mode=%s reason=%s tm=%v",
			st.Mode, st.Reason, st.TargetMultiplier)
	}
	if st.TargetMultiplier != config.CarrierSideBullTargetL3() {
		t.Fatalf("index rise + high gap must be bull L3 (%v), got %v",
			config.CarrierSideBullTargetL3(), st.TargetMultiplier)
	}
}

// TestSideInflowEarlyHoldsWhenBullUnconfirmed 斜率缺失时 bull 本就不成立（那正是早释
// 存在的理由）⇒ 让位规则不许把这条退路一起吃掉。
func TestSideInflowEarlyHoldsWhenBullUnconfirmed(t *testing.T) {
	in := earlyInput(0.55, 1.0) // SlopeDelta=NaN
	in.MarketState = "bull"
	st := DecideSidePolicy(in)
	if st.Mode != SidePolicyRange || st.Reason != "inflow_reversal_early" || st.TargetMultiplier != 1 {
		t.Fatalf("no slope = no confirmed bull = early release must still hold range/1.0, got mode=%s reason=%s tm=%v",
			st.Mode, st.Reason, st.TargetMultiplier)
	}
}

// earlyInput 造一份"资金流有数、斜率缺、指数有效"的冷启动输入（今天 09:30–11:00 的现场形状）。
func earlyInput(delta, vol float64) SidePolicyInput {
	in := sideInput() // 10:30，落在早释窗口内
	in.MarketDelta = delta
	in.SlopeDelta = math.NaN()
	in.VolSurgeDelta = vol
	in.VolValid = true
	return in
}

// TestSideInflowEarlyReleasesRange 「净流入 + 放量」成立 ⇒ range 100%。
func TestSideInflowEarlyReleasesRange(t *testing.T) {
	st := DecideSidePolicy(earlyInput(0.55, 1.0))
	if st.Mode != SidePolicyRange || st.TargetMultiplier != 1 || st.Reason != "inflow_reversal_early" {
		t.Fatalf("early release must land on range/1.0, got mode=%s tm=%v reason=%s",
			st.Mode, st.TargetMultiplier, st.Reason)
	}
	if !st.AllowNew || !st.AllowAdd {
		t.Fatalf("early release must not tighten the gate, got new=%v add=%v", st.AllowNew, st.AllowAdd)
	}
	// 刻意不是 bull：bull 的 AM 档只有 70%，且要求斜率确认"改善"。
	if st.Mode == SidePolicyBull {
		t.Fatal("early release must never be reported as bull")
	}
}

// TestSideInflowEarlyNeedsVolume 平量（vol=0）不构成"净流入 + 放量"。
func TestSideInflowEarlyNeedsVolume(t *testing.T) {
	st := DecideSidePolicy(earlyInput(0.55, 0))
	if st.Reason == "inflow_reversal_early" || st.Mode != SidePolicyRange || st.Reason != "range_regime" {
		t.Fatalf("flat volume must not early-release; with valid flow and no slope it goes range_regime, got mode=%s reason=%s", st.Mode, st.Reason)
	}
}

// TestSideInflowEarlyNeedsIndex 指数读数缺失时早释也必须弃权（那是"抄底"判据的一半）。
func TestSideInflowEarlyNeedsIndex(t *testing.T) {
	in := earlyInput(0.55, 1.0)
	in.IndexValid = false
	if st := DecideSidePolicy(in); st.Reason == "inflow_reversal_early" || st.Mode != SidePolicyRange {
		t.Fatalf("missing index must block early release, got %s (%s)", st.Mode, st.Reason)
	}
}

// TestSideInflowFadedBlocksRelease 当日已回落 ⇒ 再满足触发条件也不放开（纯函数只认 bool）。
func TestSideInflowFadedBlocksRelease(t *testing.T) {
	in := earlyInput(0.55, 1.0)
	in.InflowFaded = true
	if st := DecideSidePolicy(in); st.Reason == "inflow_reversal_early" || st.Mode != SidePolicyRange {
		t.Fatalf("faded day must not release again; with valid flow it falls through to range_regime, got %s (%s)", st.Mode, st.Reason)
	}
}

// TestSideInflowHoldOverridesBear 已释放后净流入仍在（≥ fade）⇒ bear 剧本不许收回。
func TestSideInflowHoldOverridesBear(t *testing.T) {
	in := sideInput()
	in.MarketState = "bear"
	in.MarketDelta = 0.40
	in.SlopeDelta = 0.05 // 斜率已可用且不恶化
	in.InflowReleased = true
	st := DecideSidePolicy(in)
	if st.Mode != SidePolicyRange || st.Reason != "inflow_reversal_early" || st.TargetMultiplier != 1 {
		t.Fatalf("released day must hold range while inflow holds, got mode=%s reason=%s tm=%v",
			st.Mode, st.Reason, st.TargetMultiplier)
	}
}

// TestSideInflowFadeDropsBackToBear 释放后跌破 fade 阈值 ⇒ 回落 bear（Faded 由引擎置位）。
func TestSideInflowFadeDropsBackToBear(t *testing.T) {
	in := sideInput()
	in.MarketState = "bear"
	in.MarketDelta = 0.10
	in.SlopeDelta = 0.05
	in.InflowReleased = true
	if st := DecideSidePolicy(in); st.Mode != SidePolicyBear {
		t.Fatalf("inflow below fade must drop back to bear, got %s (%s)", st.Mode, st.Reason)
	}
}

// TestSideInflowEarlyRespectsLatch 13:00 的 no-new 是钱路径硬闸，早释不能穿透它。
func TestSideInflowEarlyRespectsLatch(t *testing.T) {
	in := earlyInput(0.55, 1.0)
	in.Now = rampAt("13:10")
	in.AsOf = in.Now
	in.Latch = SidePolicyLatch{Kind: "no_new", Until: "14:00", Reason: "pm1300_index_drop"}
	st := DecideSidePolicy(in)
	if st.AllowNew || st.Reason != "pm1300_latch" {
		t.Fatalf("latch must beat the early release, got new=%v reason=%s", st.AllowNew, st.Reason)
	}
}

// TestColdStartBearRespectsLatch 冷启动分支原本直接 AllowNew=true，会把 13:00 的锁静默丢掉。
func TestColdStartBearRespectsLatch(t *testing.T) {
	in := sideInput()
	in.Now = rampAt("13:10")
	in.AsOf = in.Now
	in.FlowValid = false
	in.Latch = SidePolicyLatch{Kind: "no_new", Until: "14:00", Reason: "pm1300_index_drop"}
	st := DecideSidePolicy(in)
	if st.Mode != SidePolicyBear || st.AllowNew || st.Reason != "pm1300_latch" {
		t.Fatalf("cold start must honour the latch, got mode=%s new=%v reason=%s", st.Mode, st.AllowNew, st.Reason)
	}
}
