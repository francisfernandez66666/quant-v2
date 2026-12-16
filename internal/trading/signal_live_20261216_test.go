// signal_live_20261216_test.go — §SIGNAL-WATCH（2026-12-16）键空间归一的契约锁。
//
// 键一律用产生委托幂等键的真实构造函数（book.KeyFor）产出再归一，不手写无关字面量：
// 活性表存的就是委托键本身，任何"活性键另拼一次"的设计都会在改名/换日尺时分叉。
package trading

import (
	"testing"
	"time"

	"quant-trading-v2/internal/book"
	"quant-trading-v2/internal/cntime"
)

// TestSignalKeyRoundTripMatchesOrderID 真实构造函数产出的买/卖委托键归一后逐字节等于原键，
// 方向（scope）必须由前缀正确判定。
func TestSignalKeyRoundTripMatchesOrderID(t *testing.T) {
	dayTime := time.Date(2026, 12, 16, 10, 0, 0, 0, cntime.Loc)
	day := "20261216"
	buy := book.KeyFor(book.NsBuy, "600000.SH", "n_shape", dayTime, 0)
	if key, scope, ok := NormalizeOrderSignalID(buy, day); !ok || key != buy || scope != SignalScopeBuy {
		t.Fatalf("买入键归一失败: in=%q got=(%q,%q,%v)", buy, key, scope, ok)
	}
	sell := book.KeyFor(book.NsSell, "600000.SH", "止损", dayTime, 0)
	if key, scope, ok := NormalizeOrderSignalID(sell, day); !ok || key != sell || scope != SignalScopeSell {
		t.Fatalf("卖出键归一失败: in=%q got=(%q,%q,%v)", sell, key, scope, ok)
	}
}

// TestSignalKeyStripsRetrySuffix 卖出减量重试键 `:r<n>` 必须剥掉，否则表里永远查不到卖侧活性。
func TestSignalKeyStripsRetrySuffix(t *testing.T) {
	in := "sell:600000:止损:20261216:r300"
	key, scope, ok := NormalizeOrderSignalID(in, "20261216")
	if !ok || scope != SignalScopeSell || key != "sell:600000:止损:20261216" {
		t.Fatalf("重试后缀未剥净: in=%q got=(%q,%q,%v)", in, key, scope, ok)
	}
	// 重试后缀不改变日期校验：today 仍必须是 day。
	if _, _, ok := NormalizeOrderSignalID(in, "20261215"); ok {
		t.Fatal("重试键的日键与本轮不符也必须判 unknown")
	}
}

// TestSignalKeyRejectsDayMismatch 跨日键与横线日键一律 unknown（横线日不是今天的单）。
func TestSignalKeyRejectsDayMismatch(t *testing.T) {
	cases := []struct {
		id  string
		day string
	}{
		{"buy:600000:n_shape:20261215", "20261216"},
		{"sell:600000:止损:20261215", "20261216"},
		{"buy:600000:n_shape:2026-12-16", "20261216"},
		{"sell:600000:止损:2026-12-16", "20261216"},
		{"buy:600000:n_shape:20261216", "2026-12-16"},
	}
	for _, c := range cases {
		if key, scope, ok := NormalizeOrderSignalID(c.id, c.day); ok {
			t.Fatalf("应拒收 %q day=%q, got key=%q scope=%q", c.id, c.day, key, scope)
		}
	}
}

// TestSignalKeyHandlesColonInLabel 战法键/类别里含冒号的形态按 SplitN(3) + 最末日键切分，不切错日。
func TestSignalKeyHandlesColonInLabel(t *testing.T) {
	for _, in := range []string{
		"buy:600000:a:b:20261216",
		"sell:600000:止:损:20261216",
	} {
		key, scope, ok := NormalizeOrderSignalID(in, "20261216")
		if !ok || key != in {
			t.Fatalf("含冒号标签归一失败: in=%q got=(%q,%q,%v)", in, key, scope, ok)
		}
		if in[0] == 'b' && scope != SignalScopeBuy {
			t.Fatalf("买入 scope 错: %q", scope)
		}
		if in[0] == 's' && scope != SignalScopeSell {
			t.Fatalf("卖出 scope 错: %q", scope)
		}
	}
	retry := "sell:600000:a:b:20261216:r300"
	key, scope, ok := NormalizeOrderSignalID(retry, "20261216")
	if !ok || scope != SignalScopeSell || key != "sell:600000:a:b:20261216" {
		t.Fatalf("含冒号标签+重试后缀归一失败: got=(%q,%q,%v)", key, scope, ok)
	}
}

// TestSignalKeyScopesAreDistinct buy=/sell= 是两个方向；T 腿/手动/占位/心跳/反向读数都不参与解析。
func TestSignalKeyScopesAreDistinct(t *testing.T) {
	if _, scope, ok := NormalizeOrderSignalID("buy:600000:n_shape:20261216", "20261216"); !ok || scope != SignalScopeBuy {
		t.Fatalf("buy: 应为买入 scope, got (%q,%v)", scope, ok)
	}
	if _, scope, ok := NormalizeOrderSignalID("sell:600000:止损:20261216", "20261216"); !ok || scope != SignalScopeSell {
		t.Fatalf("sell: 应为卖出 scope, got (%q,%v)", scope, ok)
	}
	for _, id := range []string{
		"t0:600000:buy_first:20261216:1",
		"ext:123456",
		"pend:buy:600000:n_shape:20261216",
		"@chain",
		"bear:600000",
		"random",
	} {
		if key, scope, ok := NormalizeOrderSignalID(id, "20261216"); ok {
			t.Fatalf("非委托键不得被解析: %q → key=%q scope=%q", id, key, scope)
		}
	}
}
