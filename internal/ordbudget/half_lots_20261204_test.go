// half_lots_20261204_test.go — §ADVICE-COMPLETE（2026-12-04）整手算术的唯一行为夹具。
//
// 卖出建议量（减仓）与执行侧 trim 共用 HalfLots 这一份口径：不足一手向下取整，
// 半仓不足一手时补一手＝整仓（执行侧既有语义），持仓本身不足一手则 0（前端据此缺席）。
// 五例逐值钉住，避免有人把 `/2/lot*lot` 就地写回三处生产者。
package ordbudget

import "testing"

func TestHalfLotsTable20261204(t *testing.T) {
	cases := []struct {
		base int
		want int
	}{
		{1000, 500}, // 10 手 → 5 手
		{300, 100},  // 3 手 → 向下取 1 手
		{200, 100},  // 2 手 → 1 手
		{100, 100},  // 半仓不足一手 ⇒ 补齐一手＝整仓（执行侧今天的行为）
		{50, 0},     // 持仓本身不足一手 ⇒ 0（调用方不写 SuggestQty）
	}
	for _, c := range cases {
		if got := HalfLots(c.base); got != c.want {
			t.Fatalf("HalfLots(%d)=%d want %d", c.base, got, c.want)
		}
	}
}
