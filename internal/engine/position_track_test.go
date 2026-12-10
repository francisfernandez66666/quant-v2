// C3 纸面开仓止盈/止损映射测试（阶段1.2 两本账合一后保留：paperOpenBuy 已由
// registry.paperMirror 镜像取代，映射函数仍供镜像与百分比止盈/止损提醒使用）。
// English: C3 TP/SL mapping tests (kept after the unified-book refactor — paperOpenBuy was superseded
// by the registry.paperMirror; the mapping still serves the mirror and percentage TP/SL alerts).
package engine

import (
	"testing"

	"quant-trading-v2/internal/config"
)

// TestPaperOpenTpSl 统一纪律止盈/止损映射：镜像开仓统一走 rules.paper.discipline 总纪律
// （**止盈默认 0＝关闭**、止损 −7）；§14.1 取消固定止盈后 0 必须原样透传、绝不回落 15。
// English: TestPaperOpenTpSl unified-discipline TP/SL mapping — the paper mirror uses the unified
// rules.paper.discipline (TP default 0 = disabled, SL −7); §14.1 requires 0 to pass through unchanged.
func TestPaperOpenTpSl(t *testing.T) {
	disc := config.DefaultDisciplineConfig()
	if tp, sl := paperOpenTpSl(disc); tp != 0 || sl != 7 {
		t.Errorf("统一纪律应 止盈关闭(0)/止损7, got %.0f/%.0f", tp, sl)
	}
	// 自定义纪律（后台可配）：显式正数止盈仍生效
	custom := config.DefaultDisciplineConfig()
	custom.TakeProfitPct, custom.StopLossPct = 20, 8
	if tp, sl := paperOpenTpSl(custom); tp != 20 || sl != 8 {
		t.Errorf("自定义纪律应 20/8, got %.0f/%.0f", tp, sl)
	}
	// 空配置：止盈保持 0（不回落），止损兜底 7。
	if tp, sl := paperOpenTpSl(config.DisciplineConfig{}); tp != 0 || sl != 7 {
		t.Errorf("空纪律应 止盈0/兜底止损7, got %.0f/%.0f", tp, sl)
	}
}
