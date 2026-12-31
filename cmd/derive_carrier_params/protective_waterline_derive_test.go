// cmd/derive_carrier_params/protective_waterline_derive_test.go — §PROTECTIVE-WATERLINE 派生同源锁（2026-12-29）。
//
// 锁三件事：
//  1. collectProtectiveWaterline 恰好打出八枚静态键（四保护 + 四高频通道）；
//  2. 每枚值与 internal/config 访问器同源，且出厂值精确为 true×5 / 2.0 / 120 / 1；
//  3. 全量派生链（与 main 同一组 collector）包含这八枚键，并如实锁定全量派生键总数。
//
// 口径说明：方案里的 "48" 是投递探针静态键清单（既有 40 + 新增 8），不是 Go 全量派生键数；
// Go 全量派生键还包括 scaling/T/n_shape/fuyao 等其他族，当前实际总数为 717。
//
// English: locks the eight protective-waterline derived keys, their exact factory defaults,
// and the truthful full-derivation key count.
package main

import (
	"math"
	"testing"

	cfg "quant-trading-v2/internal/config"
)

const fullDerivedKeyCount = 727 // 2026-12-31 §IDLE-EXIT/§VWAP-FILL/§SIGNAL-HEAT/§SEESAW 新增 5 枚静态键（722→727）

// collectAllDerived 按 main() 的顺序跑完全部 collector。
func collectAllDerived(c *collector) {
	collectSizing(c)
	collectTConfig(c)
	collectQMT(c)
	collectEmotion(c)
	collectFlow(c)
	collectPaperCost(c)
	collectSignalctl(c)
	collectBoards(c)
	collectEngineTimings(c)
	collectBearTactics(c)
	collectNShape(c)
	collectScoreScale(c)
	collectFactorScoring(c)
	collectCarrierVocabulary(c)
	collectCarrierShape(c)
	collectMinuteMacdObserve(c)
	collectProtectiveWaterline(c)
	collectDailyBarsPump(c)
	collectFuyao(c)
}

// TestDeriveProtectiveWaterlineKeys 校验八枚保护/高频通道键在派生表中且值与访问器同源。
func TestDeriveProtectiveWaterlineKeys(t *testing.T) {
	// 单组派生：collectProtectiveWaterline 恰好八枚键。
	group := newCollector()
	collectProtectiveWaterline(group)
	if len(group.params) != 8 {
		t.Fatalf("collectProtectiveWaterline key count = %d, want 8", len(group.params))
	}

	// 全量派生：包含八枚键，值与访问器同源。
	c := newCollector()
	collectAllDerived(c)
	if len(c.params) != fullDerivedKeyCount {
		t.Fatalf("full derivation key count = %d, want %d", len(c.params), fullDerivedKeyCount)
	}

	// 布尔访问器与派生结果双向一致，五枚保护开关均应为 true。
	bools := map[string]bool{
		"protective_cost_freeze_enabled":     cfg.CarrierProtectiveCostFreezeEnabled(),
		"protective_waterline_enabled":       cfg.CarrierProtectiveWaterlineEnabled(),
		"protective_fresh_recheck_enabled":   cfg.CarrierProtectiveFreshRecheckEnabled(),
		"protective_held_fresh_tick_enabled": cfg.CarrierProtectiveHeldFreshTickEnabled(),
		"held_protect_channel_enabled":       cfg.CarrierHeldProtectChannelEnabled(),
	}
	for key, want := range bools {
		if want != true {
			t.Fatalf("accessor %s = %v, want true", key, want)
		}
		for _, col := range []*collector{group, c} {
			got, ok := col.params[key]
			if !ok {
				t.Fatalf("derived output missing key %q", key)
			}
			if got != true {
				t.Fatalf("%s = %v (%T), want true", key, got, got)
			}
		}
	}

	if got := cfg.CarrierHeldProtectPollIntervalSec(); math.Abs(got-2.0) > 1e-9 {
		t.Fatalf("CarrierHeldProtectPollIntervalSec = %v, want 2.0", got)
	}
	if got := cfg.CarrierFullScanBatchSymbols(); got != 120 {
		t.Fatalf("CarrierFullScanBatchSymbols = %d, want 120", got)
	}
	if got := cfg.CarrierFullScanSlicesPerTick(); got != 1 {
		t.Fatalf("CarrierFullScanSlicesPerTick = %d, want 1", got)
	}

	// 数值键类型与取值锁：轮询 2s、批量 120、每拍 1 片。
	for _, col := range []*collector{group, c} {
		rawFloat, ok := col.params["held_protect_poll_interval_sec"]
		if !ok {
			t.Fatal("derived output missing key held_protect_poll_interval_sec")
		}
		gotFloat, ok := rawFloat.(float64)
		if !ok || math.Abs(gotFloat-2.0) > 1e-9 {
			t.Fatalf("held_protect_poll_interval_sec = %v (%T), want 2.0", rawFloat, rawFloat)
		}
		rawBatch, ok := col.params["full_scan_batch_symbols"]
		if !ok {
			t.Fatal("derived output missing key full_scan_batch_symbols")
		}
		gotBatch, ok := rawBatch.(int)
		if !ok || gotBatch != 120 {
			t.Fatalf("full_scan_batch_symbols = %v (%T), want 120", rawBatch, rawBatch)
		}
		rawSlices, ok := col.params["full_scan_slices_per_tick"]
		if !ok {
			t.Fatal("derived output missing key full_scan_slices_per_tick")
		}
		gotSlices, ok := rawSlices.(int)
		if !ok || gotSlices != 1 {
			t.Fatalf("full_scan_slices_per_tick = %v (%T), want 1", rawSlices, rawSlices)
		}
	}
}
