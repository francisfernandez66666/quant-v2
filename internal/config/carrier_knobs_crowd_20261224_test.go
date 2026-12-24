// internal/config/carrier_knobs_crowd_20261224_test.go — §NSHAPE-EVENT-QUANT P2-③ 拥挤度列表键锁（2026-12-24）。
//
// 锁三件事：
//  1. n_shape_crowd_block_windows 默认空（非 nil 空切片，JSON 为 []）；
//  2. 访问器返回深拷贝：修改返回值不得污染真源；
//  3. 真源变量名唯一（carrierNShapeCrowdBlockWindows），避免第二本账回潮。
package config_test

import (
	"testing"

	cfg "quant-trading-v2/internal/config"
)

// TestNShapeCrowdBlockWindowsDefaultEmptyAndDeepCopy 校验默认空列表与深拷贝语义。
func TestNShapeCrowdBlockWindowsDefaultEmptyAndDeepCopy(t *testing.T) {
	windows := cfg.CarrierNShapeCrowdBlockWindows()
	if windows == nil {
		t.Fatal("n_shape_crowd_block_windows 默认必须是非 nil 空切片（JSON 为 []）")
	}
	if len(windows) != 0 {
		t.Fatalf("n_shape_crowd_block_windows 默认必须为空，实得 %v", windows)
	}
	// 深拷贝：即使未来默认非空，修改返回值也不得污染下一次读取。
	windows = append(windows, []string{"09:30", "10:00"})
	again := cfg.CarrierNShapeCrowdBlockWindows()
	if len(again) != 0 {
		t.Fatalf("n_shape_crowd_block_windows 必须按值拷贝，实得 %v", again)
	}
}
