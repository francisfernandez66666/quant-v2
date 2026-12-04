// pattern_pool_20261204_test.go — §PATTERN-TPOOL（2026-12-04）T 池第三项。
//
// 锁三档（方案 §300 第 10 条）：
//   - StratNet ≤ max(D,S) ⇒ 与旧公式**逐值相同**（零回归）；
//   - StratNet > max(D,S) ⇒ pool = A − StratNet；
//   - 熊市 S < D < StratNet ⇒ 仍按 max(D,S,StratNet)=StratNet 收，**不双扣**（不能拿 S 当基座）。
package book

import (
	"math"
	"testing"
)

func TestTPoolRoomStratNet(t *testing.T) {
	base := TPoolInput{Total: 100, Ceiling: 1, MS: 0.5, TM: 1.0, Ramp: 1.0}
	cases := []struct {
		name string
		in   TPoolInput
		want float64
	}{
		// D=50, S=50 ⇒ 旧值 A−D=50；StratNet=30 不影响。
		{"StratNet 低于 max", func() TPoolInput { x := base; x.StratNet = 30; return x }(), 50},
		// 熊市：D=50, ramp=0.35 ⇒ S=17.5；StratNet=70（形态战法把仓位顶到 70）。
		// 必须 = 100−70=30，而不是 100−max(50,17.5)−(70−17.5) 这种"拿 S 当基座"的双扣。
		{"熊市不双扣", func() TPoolInput { x := base; x.Ramp = 0.35; x.StratNet = 70; return x }(), 30},
		// 牛市顶穿：D=50, ramp=1.15 ⇒ S=57.5；StratNet=40 ⇒ 仍按 S 收池 = 42.5。
		{"牛市顶穿收池", func() TPoolInput { x := base; x.Ramp = 1.15; x.StratNet = 40; return x }(), 42.5},
		// StratNet 超过总资产 ⇒ 池按 0（负数不返回）。
		{"超额归零", func() TPoolInput { x := base; x.StratNet = 130; return x }(), 0},
	}
	for _, c := range cases {
		if got := TPoolRoomOf(c.in); math.Abs(got-c.want) > 1e-9 {
			t.Fatalf("%s: got %.4f want %.4f", c.name, got, c.want)
		}
	}
}
