// gold_window_test.go — 黄金交易窗口的北京时间口径断言（§GOLD-LINKAGE）。
// 新增文件，不改 main.go 既有测试；验证 inGoldTradingWindow 接收 cntime 视图时刻。
package main

import (
	"testing"
	"time"

	"quant-trading-v2/internal/assetclass"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/goldsignal"
)

// TestGoldTradingWindowBeijing 验证 UTC 时刻转北京视图后窗口判定正确。
func TestGoldTradingWindowBeijing(t *testing.T) {
	cases := []struct {
		utc  time.Time
		want bool
		desc string
	}{
		{time.Date(2026, 11, 30, 1, 30, 0, 0, time.UTC), true, "UTC 01:30 = 北京 09:30 日盘"},
		{time.Date(2026, 11, 30, 13, 30, 0, 0, time.UTC), true, "UTC 13:30 = 北京 21:30 夜盘"},
		{time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC), false, "UTC 09:00 = 北京 17:00 空档"},
	}
	for _, c := range cases {
		if got := inGoldTradingWindow(cntime.In(c.utc)); got != c.want {
			t.Errorf("%s: got %v want %v", c.desc, got, c.want)
		}
	}
}

// TestGoldConfigReloadInTick §275 ⑦ 行为腿：改配置后"下一 tick"即生效。
// 直接驱动 tick 内那段热更逻辑（applyGoldRuntimeConfig），不必起整个 goroutine：
// 止盈阈值非正值不得把已有值归零；扩展码整表替换（删码也生效）；内置 20 只不受影响。
func TestGoldConfigReloadInTick(t *testing.T) {
	dir := t.TempDir()
	r := goldsignal.NewRunner(nil, nil, nil, dir)
	if got := r.TakeProfitPct(); got != 8.0 {
		t.Fatalf("默认止盈阈值须 8.0，实到 %g", got)
	}

	rules := &config.Rules{}
	rules.GoldSignal.TakeProfitPct = 12.5
	rules.GoldETF.ExtraCodes = map[string]string{"159999": "SZ"}
	applyGoldRuntimeConfig(rules, r)
	if got := r.TakeProfitPct(); got != 12.5 {
		t.Fatalf("改 pct 后下一 tick 应生效为 12.5，实到 %g", got)
	}
	if m := assetclass.GoldETFMarket("159999"); m != "SZ" {
		t.Fatalf("扩展码 159999 应被识别为 SZ，实到 %q", m)
	}

	// 阈值 0 = 未配置，不得归零（防老配置缺字段把 12.5 抹掉）。
	rules.GoldSignal.TakeProfitPct = 0
	applyGoldRuntimeConfig(rules, r)
	if got := r.TakeProfitPct(); got != 12.5 {
		t.Fatalf("pct=0 不得归零，实到 %g", got)
	}

	// 扩展码整表替换：清空后该码失效；内置 518880 仍是黄金 ETF。
	rules.GoldETF.ExtraCodes = nil
	applyGoldRuntimeConfig(rules, r)
	if m := assetclass.GoldETFMarket("159999"); m != "" {
		t.Fatalf("扩展码删除后不应再命中，实到 %q", m)
	}
	if m := assetclass.GoldETFMarket("518880"); m != "SH" {
		t.Fatalf("内置 518880 不应受扩展表替换影响，实到 %q", m)
	}

	// 非法扩展码（个股段）被静默忽略，不得进表。
	rules.GoldETF.ExtraCodes = map[string]string{"600000": "SH"}
	applyGoldRuntimeConfig(rules, r)
	if m := assetclass.GoldETFMarket("600000"); m != "" {
		t.Fatalf("个股码不得进扩展表，实到 %q", m)
	}
}
