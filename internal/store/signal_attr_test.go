// signal_attr_test.go —— §SIGNAL-ATTRIBUTION 腿归类单点（2026-12-03）。
//
// 只锁"从 id 认腿"，不锁中文展示名（那个由 combat_agent 决定，别在这里二次定义）。
// 认不出的 id 必须落 manual：假归因比空归因更贵（会凭空造出一次没发生过的减仓/止盈）。
package store

import "testing"

func TestSignalKindOf(t *testing.T) {
	cases := []struct {
		id   string
		want string
	}{
		{"buy:600000:dragon:20261203", SignalKindBuyStrategy},
		{"buy:600000:fac_160:20261203", SignalKindBuyStrategy},
		{"sell:600000:sl:20261203", SignalKindSellStop},
		{"sell:600000:止损:20261203", SignalKindSellStop},
		{"sell:600000:tp:20261203", SignalKindSellTP},
		{"sell:600000:tt:20261203", SignalKindSellTPClear},
		{"sell:600000:rd:20261203", SignalKindSellReduce},
		{"sell:600000:m8:20261203", SignalKindSellLegacy},
		{"sell:600000:idle_exit:20261203", SignalKindSellIdleExit},
		{"sell:600000:hc:20261203", SignalKindSellHighChurn},
		{"t0:600000:buy_first:20261203:1", SignalKindTBuy},
		{"t0:600000:sell_first:20261203:1", SignalKindTSell},
		{"", SignalKindManual},
		{"garbage", SignalKindManual},
		{"ext:123456", SignalKindManual},
	}
	for _, c := range cases {
		if got := SignalKindOf(c.id); got != c.want {
			t.Fatalf("SignalKindOf(%q) = %q，期望 %q", c.id, got, c.want)
		}
	}
}

// TestSignalLabelOf 一次性归因三件套：kind/腿中文名/战法稳定键。
// 战法稳定键只在 buy 腿上给（卖出腿的来源战法属于持仓入场战法，由调用方补），
// 认不出的 id 必须落到 manual + 手工 + 空键——绝不猜一个战法出来。
func TestSignalLabelOf(t *testing.T) {
	cases := []struct {
		id        string
		wantKind  string
		wantLeg   string
		wantStrat string
	}{
		{"buy:600000:dragon:20261203", SignalKindBuyStrategy, "买入", "dragon"},
		{"buy:600000:fac_160:20261203", SignalKindBuyStrategy, "买入", "fac_160"},
		{"buy:600000::20261203", SignalKindBuyStrategy, "买入", ""},
		{"sell:600000:sl:20261203", SignalKindSellStop, "止损", ""},
		{"sell:600000:tp:20261203", SignalKindSellTP, "止盈", ""},
		{"sell:600000:tt:20261203", SignalKindSellTPClear, "止盈清仓", ""},
		{"sell:600000:rd:20261203", SignalKindSellReduce, "减仓", ""},
		{"sell:600000:idle_exit:20261203", SignalKindSellIdleExit, "低波离场", ""},
		{"sell:600000:hc:20261203", SignalKindSellHighChurn, "高换手卖出", ""},
		{"t0:600000:buy_first:20261203:1", SignalKindTBuy, "做T买入腿", ""},
		{"t0:600000:sell_first:20261203:1", SignalKindTSell, "做T卖出腿", ""},
		{"", SignalKindManual, "手工", ""},
		{"garbage", SignalKindManual, "手工", ""},
	}
	for _, c := range cases {
		k, leg, strat := SignalLabelOf(c.id)
		if k != c.wantKind || leg != c.wantLeg || strat != c.wantStrat {
			t.Fatalf("SignalLabelOf(%q) = (%q,%q,%q)，期望 (%q,%q,%q)",
				c.id, k, leg, strat, c.wantKind, c.wantLeg, c.wantStrat)
		}
	}
}

// TestSignalLegName 每个 kind 都必须有中文名（前端直接渲染，空串会变成空气泡）。
func TestSignalLegName(t *testing.T) {
	for _, k := range []string{
		SignalKindBuyStrategy, SignalKindSellStop, SignalKindSellTP, SignalKindSellTPClear,
		SignalKindSellReduce, SignalKindSellIdleExit, SignalKindSellHighChurn,
		SignalKindSellFactor, SignalKindSellLegacy,
		SignalKindTBuy, SignalKindTSell, SignalKindManual,
	} {
		if got := SignalLegName(k); got == "" {
			t.Fatalf("kind %q 没有中文腿名", k)
		}
	}
}
