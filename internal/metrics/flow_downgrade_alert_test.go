// flow_downgrade_alert_test.go — §292 A8-3（2026-12-02）第 27 条告警规则锁。
//
// 钉四件与"资金流腿长期降频能不能被看见"直接相关的事：
//   - 规则五元组（ge 2 / For 900s / p2）+ 键名与写端字面量同源（§DEADGAUGE 死规则负锁）；
//   - 路由必须是 RouteDaily 而**不是** RoutePush（§292 判定点 ⑩ 的负锁：一档降频是主动让路，
//     兜底档也只是"少一个金额乘子"，不该占必推位把人训练成忽略）；
//   - 阈值 2 与 engine 的档位语义同源：0 满速 / 1 降频一档（180s）/ 2 兜底档（600s）；
//   - 写端只在盘中喂（非交易日与非盘中写 0），所以这条规则不会在收盘后自己响。
//
// English: rule-shape, routing and key-alignment lock for the 27th alert (money-flow leg stuck at the 600s floor).
package metrics

import (
	"strings"
	"testing"
)

// flowDowngradeGauge 与 engine/scoring_loop.go 的写端字面量逐字同名。
const flowDowngradeGauge = "flow_downgrade_state"

// TestFlowDowngradeRuleRegisteredAndKeyAligned 规则在册 + 键名同源 + 五元组 + 路由。
func TestFlowDowngradeRuleRegisteredAndKeyAligned(t *testing.T) {
	var rule AlertRule
	n := 0
	for _, r := range DefaultAlertRules() {
		if r.Name == "flow_downgraded" {
			rule = r
			n++
		}
	}
	if n != 1 {
		t.Fatalf("flow_downgraded 命中 %d 条（应为 1：第 27 条告警，漏了没人知道资金流腿整天在兜底档）", n)
	}
	if rule.Metric != flowDowngradeGauge {
		t.Fatalf("规则读的键 %q ≠ 写端 %q（§DEADGAUGE：键名漂移＝永不触发）", rule.Metric, flowDowngradeGauge)
	}
	if rule.Op != "ge" || rule.Threshold != 2 {
		t.Fatalf("判据应为 ge 2（兜底档才报，一档降频不打扰人），got %s %v", rule.Op, rule.Threshold)
	}
	if rule.For != "900s" {
		t.Fatalf("For 应为 900s（连续降频 15 分钟才算长期），got %q", rule.For)
	}
	if rule.Level != "p2" {
		t.Fatalf("Level 应为 p2（这条腿缺数只少一个金额乘子，不是停摆），got %q", rule.Level)
	}
	if strings.TrimSpace(rule.Message) == "" {
		t.Fatal("Message 为空（告警文案必须给出处置方向）")
	}
}

// TestFlowDowngradedRoutesDailyNotPush §292 判定点 ⑩ 负锁：不许进必推白名单。
func TestFlowDowngradedRoutesDailyNotPush(t *testing.T) {
	cfg := DefaultAlertRouting()
	got, ok := cfg.Routes["flow_downgraded"]
	if !ok {
		t.Fatal("flow_downgraded 未在路由表中显式列出（会走默认分支，等于没定义）")
	}
	if got == RoutePush {
		t.Fatal("flow_downgraded 不许进必推白名单：一档降频是主动让路、兜底档只少一个乘子，必推会把人训练成忽略真告警")
	}
	if got != RouteDaily {
		t.Fatalf("flow_downgraded 应走日汇总（与 market_data_stale 同族：持续状态），got %s", got)
	}
}

// TestFlowDowngradeThresholdMatchesEngineLadder 阈值 2 必须与 engine 的档位语义同源。
//
// 这条是"两边各写一个数"的经典陷阱：engine 里 3 轮 ⇒ 档 1、5 轮 ⇒ 档 2，
// 规则如果写成 ge 1，第一次退避（180s）就会进日汇总；写成 ge 3 则永远不会触发。
func TestFlowDowngradeThresholdMatchesEngineLadder(t *testing.T) {
	var rule AlertRule
	for _, r := range DefaultAlertRules() {
		if r.Name == "flow_downgraded" {
			rule = r
		}
	}
	if rule.Threshold != 2 {
		t.Fatalf("阈值必须等于 engine 的兜底档号 2（0 满速 / 1 180s / 2 600s），got %v", rule.Threshold)
	}
}
