// internal/config/carrier_knobs_daily_bars_pump_20261229_test.go — 盒端日 K 上传泵吞吐出厂值锁（2026-12-29）。
//
// 锁两件事：单轮预算 8.0 秒、单轮最多 20 只；访问器返回类型分别为 float64 / int。
// 旧缺省 2 只/2 秒使 1512 只回填拖 16 个交易日，新值保证一个交易日内覆盖全池。
//
// English: factory default locks for the box-side daily-K upload pump throughput knobs.
package config

import (
	"math"
	"testing"
)

// TestCarrierDailyBarsPumpKnobDefaults 校验泵吞吐两枚旋钮的出厂值与类型。
func TestCarrierDailyBarsPumpKnobDefaults(t *testing.T) {
	if carrierDailyBarsPumpBudgetSec != 8.0 {
		t.Fatalf("carrierDailyBarsPumpBudgetSec 出厂值必须为 8.0，实得 %v", carrierDailyBarsPumpBudgetSec)
	}
	if carrierDailyBarsPumpMaxItems != 20 {
		t.Fatalf("carrierDailyBarsPumpMaxItems 出厂值必须为 20，实得 %d", carrierDailyBarsPumpMaxItems)
	}
	budget := CarrierDailyBarsPumpBudgetSec()
	if math.Abs(budget-8.0) > 1e-9 {
		t.Fatalf("CarrierDailyBarsPumpBudgetSec() 必须返回 8.0，实得 %v", budget)
	}
	if CarrierDailyBarsPumpMaxItems() != 20 {
		t.Fatalf("CarrierDailyBarsPumpMaxItems() 必须返回 20，实得 %d", CarrierDailyBarsPumpMaxItems())
	}
}
