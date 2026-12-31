// internal/server/qmt_tp_fill_20261124_test.go — §TP-LADDER / §FILL-ATTRIB-T0 卖出成交归因锁。
package server

import (
	"testing"

	"quant-trading-v2/internal/book"
)

// TestCarrierSignalCodesHasBothTPLegs TT 必须与 TP 同表登记（§179 静态锁也逐键核对
// local_executor_params.json 的 signal_codes；这里锁的是 Go 侧那一半）。
func TestCarrierSignalCodesHasBothTPLegs(t *testing.T) {
	if got := carrierSignalCodes["TP"]; got != "take_profit" {
		t.Fatalf("TP must map to take_profit, got %q", got)
	}
	if got := carrierSignalCodes["TT"]; got != "take_profit_clear" {
		t.Fatalf("TT must map to take_profit_clear, got %q", got)
	}
	if carrierSignalCodes["TT"] == carrierSignalCodes["TP"] {
		t.Fatal("the two ladder legs must stay distinguishable in the remark vocabulary")
	}
}

// TestCarrierSignalCodesMatchBook 锁定 server 字面 map 与 book.SignalCodes 逐键一致（防漂移）。
func TestCarrierSignalCodesMatchBook(t *testing.T) {
	if len(carrierSignalCodes) != len(book.SignalCodes) {
		t.Fatalf("server map size %d != book %d", len(carrierSignalCodes), len(book.SignalCodes))
	}
	for k, v := range book.SignalCodes {
		if got, ok := carrierSignalCodes[k]; !ok || got != v {
			t.Fatalf("signal code %q mismatch: server=%q(ok=%v) book=%q", k, got, ok, v)
		}
	}
	if got := carrierSignalCodes["RD"]; got != "reduce_position" {
		t.Fatalf("RD must map to reduce_position, got %q", got)
	}
	if got := carrierSignalCodes["NS"]; got != "n_shape" {
		t.Fatalf("NS must stay the 17th code n_shape, got %q", got)
	}
	if got := carrierSignalCodes["IX"]; got != "idle_exit" {
		t.Fatalf("IX must be the 18th code idle_exit, got %q", got)
	}
}

// TestCarrierRemarkShortCode 备注反解：只认载体自己写的那一段。
func TestCarrierRemarkShortCode(t *testing.T) {
	cases := []struct {
		remark string
		want   string
	}{
		{"v168-20261124-TP600519", "TP600519"},
		{"v168-20261124-TT600519", "TT600519"},
		{"v168-20261124-BK000797", "BK000797"},
		{"v168-20261124-fac_160-FC000034", "FC000034"},
		{"v168-20261124-LD1600362", "LD1600362"}, // 最长前缀：LD1 压过 LD
		{"v277-20261231-IX100000513", "IX100000513"},
		{"v277-20261231-IX200000513", "IX200000513"},
		{"linstrument-RD600721", "RD600721"},
		{"linstrument-SL600721", "SL600721"},
		// 负锁：日期段/版本段/规则号段都不是短码；尾巴不是纯数字一律认不出。
		{"v168-20261124-600519", ""},
		{"v168-20261124", ""},
		{"v168-20261124-TP600519x", ""},
		{"", ""},
		{"manual-app-buy", ""},
	}
	for _, tc := range cases {
		if got := carrierRemarkShortCode(tc.remark); got != tc.want {
			t.Fatalf("carrierRemarkShortCode(%q) = %q, want %q", tc.remark, got, tc.want)
		}
	}
}

// TestCarrierTPLegOfShort 卖出腿短码 → 归因腿：tp/tt/sl/rd。
func TestCarrierTPLegOfShort(t *testing.T) {
	cases := map[string]string{
		"TP600519":    "tp",
		"TPR600519":   "tp",
		"TT600519":    "tt",
		"SL600519":    "sl",
		"RD600721":    "rd",
		"IX100000513": "idle_exit",
		"IX200000513": "idle_exit",
		"HC600519":    "hc",
		// 其他卖出短码不写假身份；T 短码不在此列（走 t0）。
		"BK600519":  "",
		"BD600519":  "",
		"FC600519":  "",
		"TB600519":  "",
		"TS600519":  "",
		"":          "",
		"RD600721x": "",
	}
	for short, want := range cases {
		if got := carrierTPLegOfShort(short); got != want {
			t.Fatalf("carrierTPLegOfShort(%q) = %q, want %q", short, got, want)
		}
	}
}

// TestCarrierSellFillSignalID 日键必须来自成交时刻，且坏日期不许落键。
func TestCarrierSellFillSignalID(t *testing.T) {
	if got, want := carrierSellFillSignalID("600519", "tp", "2026-11-23 14:20:00"),
		"sell:600519:tp:2026-11-23"; got != want {
		t.Fatalf("sell fill key = %q, want %q (the day must come from the trade, not the clock)", got, want)
	}
	if got, want := carrierSellFillSignalID("000797", "tt", "2026-11-24 10:10:31"),
		"sell:000797:tt:2026-11-24"; got != want {
		t.Fatalf("sell fill key = %q, want %q", got, want)
	}
	if got, want := carrierSellFillSignalID("600519.SH", "rd", "2026-12-28 10:01:51"),
		"sell:600519.SH:rd:2026-12-28"; got != want {
		t.Fatalf("reduce fill key = %q, want %q", got, want)
	}
	if got, want := carrierSellFillSignalID("600519.SH", "sl", "2026-12-28 10:01:51"),
		"sell:600519.SH:sl:2026-12-28"; got != want {
		t.Fatalf("stop fill key = %q, want %q", got, want)
	}
	if got, want := carrierSellFillSignalID("000513.SZ", "idle_exit", "2026-12-31 10:01:51"),
		"sell:000513.SZ:idle_exit:2026-12-31"; got != want {
		t.Fatalf("idle_exit fill key = %q, want %q", got, want)
	}
	if got, want := carrierSellFillSignalID("600519.SH", "hc", "2026-12-31 10:01:51"),
		"sell:600519.SH:hc:2026-12-31"; got != want {
		t.Fatalf("hc fill key = %q, want %q", got, want)
	}
	// 认不出腿/码，或时间没归一成日期，一律不补（空归因不等于假归因）。
	for _, tc := range []struct{ code, leg, at string }{
		{"600519", "", "2026-11-24 10:10:31"},
		{"", "tp", "2026-11-24 10:10:31"},
		{"600519", "tp", "10:10:31"},
		{"600519", "tp", ""},
		{"600519", "tp", "2026/11/24 10:10:31"},
	} {
		if got := carrierSellFillSignalID(tc.code, tc.leg, tc.at); got != "" {
			t.Fatalf("carrierSellFillSignalID(%q,%q,%q) = %q, want empty",
				tc.code, tc.leg, tc.at, got)
		}
	}
}
