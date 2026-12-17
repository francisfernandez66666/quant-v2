// limit_up_down_st_20261217_test.go — §DRAGON-UPSTOP-FIX：ST 涨跌幅口径
// （2026-07-06 起沪深主板 ST 10%，双创 ST 20%、北交 ST 30%，历史主板 ST 5% 仅保留在旧日行）。
package main

import (
	"math"
	"testing"
)

// TestLimitUpDownSTBandByDate 锁住日期分界与新口径三档（主板/双创/北交）。
func TestLimitUpDownSTBandByDate(t *testing.T) {
	cases := []struct {
		name     string
		preClose float64
		isST     int
		code     string
		date     string
		wantUp   float64
		wantDown float64
	}{
		{"main_st_old", 10, 1, "600000", "20260703", 10.5, 9.5},
		{"main_st_new", 10, 1, "600000", "20260706", 11.0, 9.0},
		{"main_normal", 10, 0, "600000", "20260706", 11.0, 9.0},
		{"wide_st", 10, 1, "300001", "20260706", 12.0, 8.0},
		{"star_st", 10, 1, "688001", "20260706", 12.0, 8.0},
		{"bse_st", 10, 1, "830000", "20260706", 13.0, 7.0},
	}
	for _, tc := range cases {
		up, down := limitUpDown(tc.preClose, tc.isST, tc.code, tc.date)
		if math.Abs(up-tc.wantUp) > 1e-9 || math.Abs(down-tc.wantDown) > 1e-9 {
			t.Fatalf("%s: got (%v,%v) want (%v,%v)", tc.name, up, down, tc.wantUp, tc.wantDown)
		}
	}
	if up, down := limitUpDown(0, 1, "600000", "20260706"); up != 0 || down != 0 {
		t.Fatalf("preClose<=0 应返回 0, got (%v,%v)", up, down)
	}
}
