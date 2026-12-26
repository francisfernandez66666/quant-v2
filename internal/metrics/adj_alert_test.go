// adj_alert_test.go §ADJ-OPS（2026-12-26）：复权审计三条告警规则与路由回归。
package metrics

import (
	"testing"
	"time"
)

// TestAdjAlertRulesAndRouting 三条规则在册且全部必推，计数与路由表同步 34/21/13。
func TestAdjAlertRulesAndRouting(t *testing.T) {
	rules := DefaultAlertRules()
	if len(rules) != 34 {
		t.Fatalf("默认规则数=%d want 34", len(rules))
	}
	byName := map[string]AlertRule{}
	for _, r := range rules {
		byName[r.Name] = r
	}
	for _, name := range []string{"adj_audit_failed", "adj_audit_stale", "adj_shadow_mismatch"} {
		r, ok := byName[name]
		if !ok {
			t.Fatalf("缺规则 %s", name)
		}
		if r.Op != "gt" || r.Threshold != 0 {
			t.Fatalf("%s 阈值语义应为 >0, got %+v", name, r)
		}
		rt, ok := DefaultAlertRouting().Routes[name]
		if !ok || rt != RoutePush {
			t.Fatalf("%s 应走必推，got %+v ok=%v", name, rt, ok)
		}
	}
	routes := DefaultAlertRouting().Routes
	push, daily := 0, 0
	for _, r := range rules {
		rt, ok := routes[r.Name]
		if !ok {
			t.Fatalf("规则 %s 未登记路由", r.Name)
		}
		if rt == RoutePush {
			push++
		} else {
			daily++
		}
	}
	if push != 21 || daily != 13 {
		t.Fatalf("必推/日汇总=%d/%d want 21/13", push, daily)
	}
}

// TestAdjAlertRuleFiresOnFlags 量规置 1 且持续超过 For 窗后，三个规则各触发一次 fire。
func TestAdjAlertRuleFiresOnFlags(t *testing.T) {
	setFlag := func(name string, v int64) { SetGauge(name, v) }
	defer func() {
		setFlag("adj_audit_failed_flag", 0)
		setFlag("adj_audit_stale_flag", 0)
		setFlag("adj_shadow_mismatch_flag", 0)
	}()
	setFlag("adj_audit_failed_flag", 1)
	setFlag("adj_audit_stale_flag", 1)
	setFlag("adj_shadow_mismatch_flag", 1)
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	a := &Alerter{states: map[string]*AlertState{}, now: func() time.Time { return now }}
	_ = EvaluateNow(a) // 首轮只记 Since
	now = now.Add(31 * time.Minute)
	events := EvaluateNow(a)
	got := map[string]bool{}
	for _, ev := range events {
		if ev.Kind == "fire" {
			got[ev.Name] = true
		}
	}
	for _, name := range []string{"adj_audit_failed", "adj_audit_stale", "adj_shadow_mismatch"} {
		if !got[name] {
			t.Fatalf("规则 %s 未触发，events=%+v", name, events)
		}
	}
}
