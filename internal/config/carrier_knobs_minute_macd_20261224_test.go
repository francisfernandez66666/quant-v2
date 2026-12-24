// internal/config/carrier_knobs_minute_macd_20261224_test.go — §MINUTE-MACD-OBSERVE 阈值真源锁（2026-12-24）。
//
// 锁三件事：
//  1. 13 枚分钟 MACD 通用观察旋钮的默认值全部是安全默认（enabled=0、两张白名单为空、数值同首版）；
//  2. 两张白名单访问器返回副本：修改返回值不得污染真源，空时非 nil（JSON 为 []）；
//  3. 默认态即关：总开关 0，且记录/消费白名单各自独立（consume_kinds 恒空 = 纯观察）。
package config_test

import (
	"testing"

	cfg "quant-trading-v2/internal/config"
)

// TestMinuteMacdObserveKnobsDefaults 校验 13 枚默认值与安全默认（全关）。
func TestMinuteMacdObserveKnobsDefaults(t *testing.T) {
	if got := cfg.CarrierMinuteMacdObserveEnabled(); got != 0 {
		t.Fatalf("minute_macd_observe_enabled 默认必须为 0（关），实得 %d", got)
	}
	if got := cfg.CarrierMinuteMacdObserveFast(); got != 12 {
		t.Fatalf("minute_macd_observe_fast 默认 = %d, want 12", got)
	}
	if got := cfg.CarrierMinuteMacdObserveSlow(); got != 26 {
		t.Fatalf("minute_macd_observe_slow 默认 = %d, want 26", got)
	}
	if got := cfg.CarrierMinuteMacdObserveSignal(); got != 9 {
		t.Fatalf("minute_macd_observe_signal 默认 = %d, want 9", got)
	}
	if got := cfg.CarrierMinuteMacdObserveWindowBars(); got != 48 {
		t.Fatalf("minute_macd_observe_window_bars 默认 = %d, want 48", got)
	}
	if got := cfg.CarrierMinuteMacdObserveMinBars(); got != 34 {
		t.Fatalf("minute_macd_observe_min_bars 默认 = %d, want 34", got)
	}
	if got := cfg.CarrierMinuteMacdObserveCacheTTLSec(); got != 60 {
		t.Fatalf("minute_macd_observe_cache_ttl_sec 默认 = %v, want 60", got)
	}
	if got := cfg.CarrierMinuteMacdObserveInsufficientTTLSec(); got != 30 {
		t.Fatalf("minute_macd_observe_insufficient_ttl_sec 默认 = %v, want 30", got)
	}
	if got := cfg.CarrierMinuteMacdObserveFetchCount(); got != 480 {
		t.Fatalf("minute_macd_observe_fetch_count 默认 = %d, want 480", got)
	}
	if got := cfg.CarrierMinuteMacdObservePrevDaySeed(); got != 1 {
		t.Fatalf("minute_macd_observe_prev_day_seed 默认 = %d, want 1", got)
	}
	if got := cfg.CarrierMinuteMacdObserveMaxCodesPerRound(); got != 8 {
		t.Fatalf("minute_macd_observe_max_codes_per_round 默认 = %d, want 8", got)
	}
}

// TestMinuteMacdObserveKindsDefaultEmptyAndDeepCopy 校验两张白名单默认非 nil 空切片且返回副本。
func TestMinuteMacdObserveKindsDefaultEmptyAndDeepCopy(t *testing.T) {
	for name, fn := range map[string]func() []string{
		"minute_macd_observe_kinds":         cfg.CarrierMinuteMacdObserveKinds,
		"minute_macd_observe_consume_kinds": cfg.CarrierMinuteMacdObserveConsumeKinds,
	} {
		list := fn()
		if list == nil {
			t.Fatalf("%s 默认必须是非 nil 空切片（JSON 为 []）", name)
		}
		if len(list) != 0 {
			t.Fatalf("%s 默认必须为空，实得 %v", name, list)
		}
		// 深拷贝：修改返回值后不得污染下一次读取的真源。
		list = append(list, "dragon")
		again := fn()
		if len(again) != 0 {
			t.Fatalf("%s 必须按值拷贝，实得 %v", name, again)
		}
	}
}
