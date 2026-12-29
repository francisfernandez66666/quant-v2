// internal/config/protective_waterline_knobs_test.go — §PROTECTIVE-WATERLINE 八枚静态旋钮默认值锁（2026-12-29）。
//
// 锁八件事：四保护开关 + 高频通道总闸出厂 true，轮询间隔 2.0，全市场分片 120 票/次、
// 每 tick 推进 1 片。访问器是唯一真源，派生层 Python 侧只消费派生结果。
//
// English: default-value locks for the eight protective-waterline / held-protect knobs.
package config

import (
	"math"
	"testing"
)

// TestProtectiveWaterlineKnobDefaults 校验八枚旋钮出厂值。
func TestProtectiveWaterlineKnobDefaults(t *testing.T) {
	if !CarrierProtectiveCostFreezeEnabled() {
		t.Fatal("protective_cost_freeze_enabled 默认必须 true")
	}
	if !CarrierProtectiveWaterlineEnabled() {
		t.Fatal("protective_waterline_enabled 默认必须 true")
	}
	if !CarrierProtectiveFreshRecheckEnabled() {
		t.Fatal("protective_fresh_recheck_enabled 默认必须 true")
	}
	if !CarrierProtectiveHeldFreshTickEnabled() {
		t.Fatal("protective_held_fresh_tick_enabled 默认必须 true")
	}
	if !CarrierHeldProtectChannelEnabled() {
		t.Fatal("held_protect_channel_enabled 默认必须 true")
	}
	if math.Abs(CarrierHeldProtectPollIntervalSec()-2.0) > 1e-9 {
		t.Fatalf("held_protect_poll_interval_sec 默认必须 2.0，实得 %v", CarrierHeldProtectPollIntervalSec())
	}
	if CarrierFullScanBatchSymbols() != 120 {
		t.Fatalf("full_scan_batch_symbols 默认必须 120，实得 %d", CarrierFullScanBatchSymbols())
	}
	if CarrierFullScanSlicesPerTick() != 1 {
		t.Fatalf("full_scan_slices_per_tick 默认必须 1，实得 %d", CarrierFullScanSlicesPerTick())
	}
}
