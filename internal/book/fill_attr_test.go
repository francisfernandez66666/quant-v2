// fill_attr_test.go — §FILL-ATTRIB-T0 归因纯函数锁。
package book

import (
	"strings"
	"testing"
)

func TestSignalCodesTable(t *testing.T) {
	if got := SignalCodes["RD"]; got != "reduce_position" {
		t.Fatalf("RD must map to reduce_position, got %q", got)
	}
	if got := SignalCodes["SL"]; got != "stop_loss" {
		t.Fatalf("SL must map to stop_loss, got %q", got)
	}
	if got := SignalCodes["TT"]; got != "take_profit_clear" {
		t.Fatalf("TT must map to take_profit_clear, got %q", got)
	}
	// T 短码保留中文腿名作为识别值。
	if got := SignalCodes["TB"]; got != "做T买入腿" {
		t.Fatalf("TB recognition value changed: %q", got)
	}
	if got := SignalCodes["TC"]; got != "做T收盘清" {
		t.Fatalf("TC recognition value changed: %q", got)
	}
	if got := SignalCodes["NS"]; got != "n_shape" {
		t.Fatalf("NS must map to n_shape (17th), got %q", got)
	}
	if got := SignalCodes["IX"]; got != "idle_exit" {
		t.Fatalf("IX must map to idle_exit (18th), got %q", got)
	}
}

// 锁定 T 方向短码映射：买/卖短码与方向一一对应，未知短码不得猜成有效方向。
func TestTShortDir(t *testing.T) {
	cases := map[string]struct {
		dir string
		ok  bool
	}{
		"TB000506": {"buy_first", true},
		"TS000506": {"buy_first", true},
		"TC000506": {"buy_first", true},
		"XB000506": {"sell_first", true},
		"XS000506": {"sell_first", true},
		"TP000506": {"", false},
		"":         {"", false},
		"T":        {"", false},
	}
	for short, want := range cases {
		dir, ok := TShortDir(short)
		if dir != want.dir || ok != want.ok {
			t.Fatalf("TShortDir(%q) = (%q,%v), want (%q,%v)", short, dir, ok, want.dir, want.ok)
		}
	}
}

// 锁定短码右剥规则：按连字符分段取末段，兼容 linstrument-RD600721 这类带前缀的备注。
func TestRemarkShortCode(t *testing.T) {
	cases := []struct{ remark, want string }{
		{"v168-20261124-TP600519", "TP600519"},
		{"v168-20261124-TT600519", "TT600519"},
		{"v168-20261124-BK000797", "BK000797"},
		{"v168-20261124-fac_160-FC000034", "FC000034"},
		{"v168-20261124-LD1600362", "LD1600362"},
		{"v2504-20261228-TB000506", "TB000506"},
		{"linstrument-RD600721", "RD600721"},
		{"linstrument-SL600721", "SL600721"},
		{"v168-20261124-600519", ""},
		{"v168-20261124", ""},
		{"v168-20261124-TP600519x", ""},
		{"", ""},
		{"manual-app-buy", ""},
	}
	for _, tc := range cases {
		if got := RemarkShortCode(tc.remark); got != tc.want {
			t.Fatalf("RemarkShortCode(%q) = %q, want %q", tc.remark, got, tc.want)
		}
	}
}

func TestRemarkStrategySkipsTShortCodes(t *testing.T) {
	cases := []struct{ remark, want string }{
		{"v24-FC600519", "factor_composite"},
		{"v24-LD100519", "leader_decay_v2"},
		{"v121-20261119-fac_160-FC000034", "fac_160"},
		{"v1-fac_x9-FC000034", "factor_composite"},
		{"v168-20261124-TP600519", "take_profit"},
		{"linstrument-RD600721", "reduce_position"},
		// 负锁：T 短码永远不得被当成战法名返回。
		{"v2504-20261228-TB000506", ""},
		{"v2504-20261228-XS000506", ""},
		{"v2504-20261228-TS000506", ""},
		{"v2504-20261228-XB000506", ""},
		{"v2504-20261228-TC000506", ""},
		{"v24-ZZ999999", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := RemarkStrategy(tc.remark); got != tc.want {
			t.Fatalf("RemarkStrategy(%q) = %q, want %q", tc.remark, got, tc.want)
		}
	}
}

func TestSellLegOfShort(t *testing.T) {
	cases := map[string]string{
		"TP600519":    "tp",
		"TPR600519":   "tp",
		"TT600519":    "tt",
		"SL600519":    "sl",
		"RD600721":    "rd",
		"IX100000513": "idle_exit",
		"IX200000513": "idle_exit",
		"HC600519":    "hc",
		// 非卖出腿 / 未知一律空。
		"TB600519":  "",
		"TS600519":  "",
		"XB600519":  "",
		"XS600519":  "",
		"TC600519":  "",
		"BK600519":  "",
		"BD600519":  "",
		"FC600519":  "",
		"":          "",
		"RD600721x": "",
	}
	for short, want := range cases {
		if got := SellLegOfShort(short); got != want {
			t.Fatalf("SellLegOfShort(%q) = %q, want %q", short, got, want)
		}
	}
}

// TestSellFillSignalID 锁定卖出成交归因键：日期取行内成交时刻，坏日期/缺腿一律空串不猜。
func TestSellFillSignalID(t *testing.T) {
	if got, want := SellFillSignalID("600519", "tp", "2026-11-23 14:20:00"),
		"sell:600519:tp:2026-11-23"; got != want {
		t.Fatalf("SellFillSignalID = %q, want %q", got, want)
	}
	if got, want := SellFillSignalID("600519.SH", "rd", "2026-12-28 10:01:51"),
		"sell:600519.SH:rd:2026-12-28"; got != want {
		t.Fatalf("SellFillSignalID = %q, want %q", got, want)
	}
	if got, want := SellFillSignalID("600519.SH", "sl", "2026-12-28 10:01:51"),
		"sell:600519.SH:sl:2026-12-28"; got != want {
		t.Fatalf("SellFillSignalID = %q, want %q", got, want)
	}
	if got, want := SellFillSignalID("000513.SZ", "idle_exit", "2026-12-31 10:01:51"),
		"sell:000513.SZ:idle_exit:2026-12-31"; got != want {
		t.Fatalf("SellFillSignalID idle_exit = %q, want %q", got, want)
	}
	if got, want := SellFillSignalID("600519.SH", "hc", "2026-12-31 10:01:51"),
		"sell:600519.SH:hc:2026-12-31"; got != want {
		t.Fatalf("SellFillSignalID hc = %q, want %q", got, want)
	}
	// 坏日期/缺码/缺腿一律返空。
	for _, tc := range []struct{ code, leg, at string }{
		{"600519", "", "2026-11-24 10:10:31"},
		{"", "tp", "2026-11-24 10:10:31"},
		{"600519", "tp", "10:10:31"},
		{"600519", "tp", ""},
		{"600519", "tp", "2026/11/24 10:10:31"},
		{"600519", "tp", "20261124 10:10:31"},
	} {
		if got := SellFillSignalID(tc.code, tc.leg, tc.at); got != "" {
			t.Fatalf("SellFillSignalID(%q,%q,%q) = %q, want empty", tc.code, tc.leg, tc.at, got)
		}
	}
}

// 锁定 T0 序列号稳定性：同一开仓/平仓成交对在不同备注后缀下必须生成相同的 signal_id。
func TestT0FillSeqStableHighRange(t *testing.T) {
	a := T0FillSeq("O-1", "T-1")
	if a != T0FillSeq("O-1", "T-X") {
		t.Fatal("same order must map to the same seq even with different trade_id")
	}
	b := T0FillSeq("O-2", "T-2")
	if a == b {
		t.Fatalf("different order ids collided: %d", a)
	}
	if a <= 99999 || b <= 99999 {
		t.Fatalf("fill seq must stay above engine rounds (seq>99999), got %d / %d", a, b)
	}
	if a < 100000 || a > 100000+899000000-1 {
		t.Fatalf("seq out of configured range: %d", a)
	}
	if got := T0FillSeq("", "T-ONLY"); got <= 99999 {
		t.Fatalf("empty order falls back to trade_id and still high: %d", got)
	}
	if got := T0FillSeq("", ""); got != 0 {
		t.Fatalf("empty order+trade must return 0, got %d", got)
	}
}

func TestT0FillSignalID(t *testing.T) {
	buy := T0FillSignalID("000506.SZ", "买入", "2026-12-28 09:31:05", "O-TB", "T-1")
	if !strings.HasPrefix(buy, "t0:000506.SZ:buy_first:20261228:") {
		t.Fatalf("buy fill id = %q", buy)
	}
	seq := T0FillSeq("O-TB", "T-1")
	if buy != KeyForDay(NsT0, "000506.SZ", "buy_first", "20261228", seq) {
		t.Fatalf("buy fill id shape mismatch: %q", buy)
	}
	sell := T0FillSignalID("000506.SZ", "卖出", "2026-12-28 09:40:00", "O-XB", "T-2")
	if !strings.HasPrefix(sell, "t0:000506.SZ:sell_first:20261228:") {
		t.Fatalf("sell fill id = %q", sell)
	}
	// 同委托多笔部成共享同键。
	sell2 := T0FillSignalID("000506.SZ", "卖出", "2026-12-28 09:40:01", "O-XB", "T-3")
	if sell != sell2 {
		t.Fatalf("same order partial fills must share key: %q vs %q", sell, sell2)
	}
	// 负锁：坏方向/缺字段/坏日期一律空。
	for _, tc := range []struct{ code, side, at, oid, tid string }{
		{"000506.SZ", "买入", "2026-12-28 09:31:05", "", ""},
		{"000506.SZ", "buy", "2026-12-28 09:31:05", "O-1", "T-1"},
		{"000506.SZ", "买入", "09:31:05", "O-1", "T-1"},
		{"000506.SZ", "买入", "", "O-1", "T-1"},
		{"", "买入", "2026-12-28 09:31:05", "O-1", "T-1"},
		{"000506.SZ", "买入", "2026/12/28 09:31:05", "O-1", "T-1"},
	} {
		if got := T0FillSignalID(tc.code, tc.side, tc.at, tc.oid, tc.tid); got != "" {
			t.Fatalf("T0FillSignalID(%+v) = %q, want empty", tc, got)
		}
	}
}
