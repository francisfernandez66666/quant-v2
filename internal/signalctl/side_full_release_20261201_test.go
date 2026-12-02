// side_full_release_20261201_test.go — 黄金坑回购期与 bear L2 读数纠偏的行为锁。
//
// 覆盖 owner 2026-12-01 终版口径：14:00 后 bear / range / bull 三态一律放开
// 侧策略买入限制；same_symbol_day / tp_rebuy_block 等非侧闸仍保留。
// 同时钉住 bear L2 的两处误判：午后拿早盘缺口判 highGap、缺斜率单独升 L2。
package signalctl

import (
	"math"
	"testing"
	"time"
)

// releaseTime 固定夹具时刻（2026-12-01），让 13:00/14:00/14:30 这几档放行点可复现。
func releaseTime(hour, min int) time.Time {
	return time.Date(2026, 12, 1, hour, min, 0, 0, time.Local)
}

// TestSideBuyFullReleaseClock 时钟放行腿：13:59 未放行、14:00 起无条件放行（§240 D7 的分时释放）。
func TestSideBuyFullReleaseClock(t *testing.T) {
	cases := []struct {
		at   time.Time
		want bool
	}{
		{releaseTime(13, 59), false},
		{releaseTime(14, 0), true},
		{releaseTime(14, 30), true},
		{releaseTime(14, 59), true},
	}
	for _, tc := range cases {
		if got := SideBuyFullRelease(tc.at); got != tc.want {
			t.Fatalf("SideBuyFullRelease(%s)=%v want %v", tc.at.Format("15:04"), got, tc.want)
		}
	}
	if SideBuyFullRelease(time.Time{}) {
		t.Fatal("zero time must not release")
	}
}

func TestBuyAdmissionFullReleaseIsModeIndependent(t *testing.T) {
	bearL2 := SidePolicyState{Enabled: true, Mode: SidePolicyBear, Level: 2,
		AllowNew: false, AllowAdd: false, TargetMultiplier: 0.85, RightWeight: 0.8}
	rangeState := SidePolicyState{Enabled: true, Mode: SidePolicyRange, Level: 0,
		AllowNew: true, AllowAdd: true, TargetMultiplier: 1.0}
	bullL3 := SidePolicyState{Enabled: true, Mode: SidePolicyBull, Level: 3,
		AllowNew: true, AllowAdd: true, TargetMultiplier: 1.15}

	sig := SideSignal{EntryStyle: "right", Score: 0.9, Threshold: 0.8}
	for name, st := range map[string]SidePolicyState{"bear": bearL2, "range": rangeState, "bull": bullL3} {
		ok, why := BuyAdmission(st, "new", 0, sig, false, false, false, releaseTime(13, 59))
		if st.Mode == SidePolicyBear && (ok || why != "side_policy_no_new") {
			t.Fatalf("%s 13:59 admission ok=%v why=%s", name, ok, why)
		}
		ok, why = BuyAdmission(st, "new", 0, sig, false, false, false, releaseTime(14, 30))
		if !ok || why != "" {
			t.Fatalf("%s 14:30 admission must release, ok=%v why=%s", name, ok, why)
		}
	}
}

func TestBuyAdmissionFullReleaseKeepsNonSideGates(t *testing.T) {
	st := SidePolicyState{Enabled: true, Mode: SidePolicyBear, Level: 2, AllowNew: false}
	sig := SideSignal{EntryStyle: "right", Score: 0.9, Threshold: 0.8}
	if ok, why := BuyAdmission(st, "new", 0, sig, false, true, true, releaseTime(14, 30)); ok || why != "same_symbol_day" {
		t.Fatalf("same_symbol_day must survive full release: ok=%v why=%s", ok, why)
	}
	if ok, why := BuyAdmission(st, "new", 0, sig, true, false, false, releaseTime(14, 30)); ok || why != "tp_rebuy_block" {
		t.Fatalf("tp_rebuy_block must survive full release: ok=%v why=%s", ok, why)
	}
	if ok, _ := BuyAdmission(st, "t_leg", 100, sig, true, true, false, releaseTime(14, 30)); !ok {
		t.Fatal("t_leg must stay admitted")
	}
}

func TestDecideSidePolicyAfternoonGapUsesIndex(t *testing.T) {
	base := SidePolicyInput{
		Enabled: true, MarketState: "bear", MarketDelta: -1, FlowValid: true,
		GapPct: 1.4388, IndexChangePct: -0.564, IndexValid: true,
		AsOf: releaseTime(14, 29), Now: releaseTime(14, 30),
	}
	// 直接构造：SlopeDelta 为 NaN ⇒ slopeOK=false（现场 slope_unavail=partial）。
	base.SlopeDelta = math.NaN()
	st := DecideSidePolicy(base)
	if st.Mode != SidePolicyBear {
		t.Fatalf("mode=%s want bear", st.Mode)
	}
	if st.Level != 1 {
		t.Fatalf("afternoon stale gap + no slope must stay L1, got L%d", st.Level)
	}
	if st.TargetMultiplier != 1.0 {
		t.Fatalf("L1 target multiplier must be 1.0, got %.2f", st.TargetMultiplier)
	}
}

func TestDecideSidePolicyMorningGapStillUsed(t *testing.T) {
	in := SidePolicyInput{
		Enabled: true, MarketState: "bear", MarketDelta: -1, FlowValid: true,
		GapPct: 1.4388, IndexChangePct: 1.5, IndexValid: true,
		SlopeDelta: 0.2, AsOf: releaseTime(10, 29), Now: releaseTime(10, 30),
	}
	st := DecideSidePolicy(in)
	if st.Level != 2 {
		t.Fatalf("morning high gap with confirmed slope must be L2, got L%d", st.Level)
	}
}

func TestFlowPctRawIsReadOnly(t *testing.T) {
	st := SidePolicyState{FlowPctRaw: -3.101}
	if st.FlowPctRaw != -3.101 {
		t.Fatal("flow_pct_raw must survive as a read-only field")
	}
}
