// side_full_release_target_20261201_test.go — 14:00 后侧策略乘子中性化行为锁。
//
// owner 2026-12-01 终版：bear / range / bull 三态在黄金坑回购期一律不再缩放
// 目标与单笔金额，上限就是动态仓位上限（MS × ceiling）。
package engine

import (
	"testing"
	"time"

	"quant-trading-v2/internal/combat_agent"
)

func fullReleaseAt(hour, min int) time.Time {
	return time.Date(2026, 12, 1, hour, min, 0, 0, time.Local)
}

func TestBudgetContextTargetMultiplierFullRelease(t *testing.T) {
	after := dynBudgetCtx{TargetMultiplier: 0.85, At: fullReleaseAt(14, 30)}
	if got := after.targetMultiplier(); got != 1.0 {
		t.Fatalf("14:30 bear TM must be 1.0, got %.2f", got)
	}
	before := dynBudgetCtx{TargetMultiplier: 0.85, At: fullReleaseAt(13, 59)}
	if got := before.targetMultiplier(); got != 0.85 {
		t.Fatalf("13:59 bear TM must stay 0.85, got %.2f", got)
	}
	// bull 的额外乘子在午后同样归 1.0（mode 无关）。
	bull := dynBudgetCtx{TargetMultiplier: 1.15, At: fullReleaseAt(14, 30)}
	if got := bull.targetMultiplier(); got != 1.0 {
		t.Fatalf("14:30 bull TM must be 1.0, got %.2f", got)
	}
}

func TestSizingContextTargetMultiplierFullRelease(t *testing.T) {
	after := sizingCtx{TargetMultiplier: 1.15, At: fullReleaseAt(14, 30)}
	if got := after.targetMultiplier(); got != 1.0 {
		t.Fatalf("14:30 sizing TM must be 1.0, got %.2f", got)
	}
	before := sizingCtx{TargetMultiplier: 1.15, At: fullReleaseAt(13, 59)}
	if got := before.targetMultiplier(); got != 1.15 {
		t.Fatalf("13:59 sizing TM must stay 1.15, got %.2f", got)
	}
}

func TestSideStyleWeightFullRelease(t *testing.T) {
	e := &Engine{}
	if got := e.sideStyleWeight(combat_agent.Signal{EntryStyle: "right"}, fullReleaseAt(14, 30)); got != 1.0 {
		t.Fatalf("14:30 style weight must be neutral 1.0, got %.2f", got)
	}
}
