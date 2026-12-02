// side_full_release_target_20261201_test.go — 14:00 后侧策略乘子中性化行为锁。
//
// owner 2026-12-01 终版：bear / range / bull 三态在黄金坑回购期不再**压**目标与单笔金额。
// 2026-12-02 二次裁决：这个释放**只抬不压**——bull 的 TM>1 保留（"牛市就是可以顶穿
// 14:00 的 TM 中性化"），只有 bear 的 TM<1 被放回 1.0。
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
	// bull 的额外乘子在午后**保留**（2026-12-02：只抬不压）。
	bull := dynBudgetCtx{TargetMultiplier: 1.15, At: fullReleaseAt(14, 30)}
	if got := bull.targetMultiplier(); got != 1.15 {
		t.Fatalf("14:30 bull TM must stay 1.15, got %.2f", got)
	}
}

func TestSizingContextTargetMultiplierFullRelease(t *testing.T) {
	after := sizingCtx{TargetMultiplier: 1.15, At: fullReleaseAt(14, 30)}
	if got := after.targetMultiplier(); got != 1.15 {
		t.Fatalf("14:30 sizing TM must stay 1.15, got %.2f", got)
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
