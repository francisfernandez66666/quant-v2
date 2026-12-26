// factor_health_alert_test.go — §FACTOR-LIFECYCLE（2026-12-07）第 28 条告警规则锁。
//
// 三件必须同时成立（漏一件就是"加了规则没人知道 / 规则永远不触发 / 该进日汇总的进了必推"）：
//  1. 规则条数与形状：30 条（§SELL-EXIT W8 起，2026-12-08 加第 30 条 sell_blocked_by_frozen_qty）；
//  2. 路由归属：走日汇总（周尺度趋势，持续状态不该每 30 分钟推一条）；
//  3. 量规键名与规则 Metric 同源（写成 factor_health_staled 这种死规则不会有任何报错）。
//
// English: locks the 28th alert rule (§FACTOR-LIFECYCLE): count, shape, route and gauge-key alignment.
package metrics

import "testing"

// TestDefaultAlertRulesCount 规则总数与第 28 条形状（28→29 之后这里必须同批为 29）。
// English: asserts 28 rules and the shape of the 28th.
func TestDefaultAlertRulesCount(t *testing.T) {
	rules := DefaultAlertRules()
	if len(rules) != 34 {
		t.Fatalf("告警规则应为 34 条（§ADJ-OPS 2026-12-26 起，第 32-34 条 adj_audit_failed/adj_audit_stale/adj_shadow_mismatch），实际 %d 条", len(rules))
	}
	var hit *AlertRule
	for i := range rules {
		if rules[i].Name == "factor_health_stale" {
			hit = &rules[i]
			break
		}
	}
	if hit == nil {
		t.Fatal("第 28 条 factor_health_stale 缺席")
	}
	if hit.Metric != "factor_health_stale" {
		t.Fatalf("规则 Metric 应与量规键同源（factor_health_stale），实际 %q", hit.Metric)
	}
	if hit.Op != "ge" || hit.Threshold != 1 {
		t.Fatalf("判据应为 ge 1（异常因子数 ≥1），实际 %s %.0f", hit.Op, hit.Threshold)
	}
	if hit.Level != "p2" {
		t.Fatalf("等级应为 p2，实际 %q", hit.Level)
	}
}

// TestFactorHealthAlertRoutedDaily 第 28 条必须进日汇总——进必推就是"因子衰减每天 30 分钟响一次"。
// English: the 28th rule must be routed to the daily summary, not the push channel.
func TestFactorHealthAlertRoutedDaily(t *testing.T) {
	cfg := DefaultAlertRouting()
	if got := cfg.Routes["factor_health_stale"]; got != RouteDaily {
		t.Fatalf("factor_health_stale 应走日汇总（RouteDaily），实际 %q", got)
	}
}
