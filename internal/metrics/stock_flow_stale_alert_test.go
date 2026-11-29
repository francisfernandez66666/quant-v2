// stock_flow_stale_alert_test.go — §ALERT-26（2026-11-29 owner 裁决 2）第 26 条告警规则锁。
//
// 钉三件与"能不能叫醒人"直接相关的事：
//   - 规则五元组（gt 2 / For 0s / p1）+ 键名与写端字面量同源（§DEADGAUGE 死规则负锁）；
//   - 路由必须是 RoutePush（资金流整条链断了，无人值守时没人知道）；
//   - 四舍五入不得漂移：阈值 2 对应"落后 3 个交易日"，timer Mon..Fri 15:35 正常最多落后 1 天。
//
// English: rule-shape and routing lock for the 26th alert (stock moneyflow stale >=3 trading days).
package metrics

import (
	"strings"
	"testing"
	"time"
)

// stockFlowStaleGauge 与 engine/heartbeat.go 的写端字面量逐字同名。
const stockFlowStaleGauge = "stock_flow_stale_trading_days"

// TestStockFlowStaleRuleRegisteredAndKeyAligned 规则在册 + 键名同源 + 五元组 + 路由。
func TestStockFlowStaleRuleRegisteredAndKeyAligned(t *testing.T) {
	var rule AlertRule
	n := 0
	for _, r := range DefaultAlertRules() {
		if r.Name == "stock_flow_stale" {
			rule = r
			n++
		}
	}
	if n != 1 {
		t.Fatalf("stock_flow_stale 命中 %d 条（应为 1：第 26 条告警，漏了没人知道采集链断了）", n)
	}
	if rule.Metric != stockFlowStaleGauge {
		t.Fatalf("规则读的键 %q ≠ 写端 %q（§DEADGAUGE：键名漂移＝永不触发）", rule.Metric, stockFlowStaleGauge)
	}
	if rule.Op != "gt" || rule.Threshold != 2 {
		t.Fatalf("判据应为 gt 2（落后 ≥3 交易日），got %s %v", rule.Op, rule.Threshold)
	}
	if rule.For != "0s" {
		t.Fatalf("For 应为 0s（三交易日不采已是事实，不是取数抖动），got %q", rule.For)
	}
	if rule.Level != "p1" {
		t.Fatalf("Level 应为 p1（打分腿在拿陈旧读数），got %q", rule.Level)
	}
	for _, needle := range []string{"/api/status.flow", "quant-moneyflow.timer"} {
		if !strings.Contains(rule.Message, needle) {
			t.Fatalf("文案缺处置方向 %q：%s", needle, rule.Message)
		}
	}
	if got := DefaultAlertRouting().Routes["stock_flow_stale"]; got != RoutePush {
		t.Fatalf("stock_flow_stale 必须 RoutePush（got %v）：整条采集链断时不能只进日汇总", got)
	}
}

// TestStockFlowStaleFiresAtThreeTradingDays 行为腿：值=2 不触发，值=3 首轮 fire，回 0 销案。
func TestStockFlowStaleFiresAtThreeTradingDays(t *testing.T) {
	a := NewAlerter()
	now := time.Date(2026, 11, 25, 9, 31, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	rules := []AlertRule{{
		Name: "stock_flow_stale", Metric: stockFlowStaleGauge,
		Op: "gt", Threshold: 2, For: "0s", Level: "p1", Message: "test",
	}}
	if ev := a.Evaluate(rules, map[string]int64{stockFlowStaleGauge: 2}); len(ev) != 0 {
		t.Fatalf("落后 2 个交易日（timer 晚跑的正常上界）不得触发，got %+v", ev)
	}
	ev := a.Evaluate(rules, map[string]int64{stockFlowStaleGauge: 3})
	if len(ev) != 1 || ev[0].Name != "stock_flow_stale" || ev[0].Kind != "fire" {
		t.Fatalf("落后 3 个交易日应首轮 fire，got %+v", ev)
	}
	now = now.Add(31 * time.Minute)
	if ev := a.Evaluate(rules, map[string]int64{stockFlowStaleGauge: 0}); len(ev) != 1 || ev[0].Kind != "recover" {
		t.Fatalf("回 0 应成对销案，got %+v", ev)
	}
}
