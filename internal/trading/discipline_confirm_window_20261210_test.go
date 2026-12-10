// discipline_confirm_window_20261210_test.go — §CLOUD-BOX-UNIFY ITEM-1 兜底口径（2026-12-10）。
//
// 现网多数账号的纪律快照里**没有** trail_confirm_min 这个键（稀疏 merge ⇒ 缺键走兜底）。
// 兜底值必须是 30，而不是历史默认 45：两处口径打架的形态是「配置页看着 30、
// 缺键账号实际按 45 等」，读面上完全看不出来（方案 §2.4 同族静默失效）。
//
// English: the missing-key fallback must match the new factory default (30), not the legacy 45.
package trading

import (
	"testing"

	"quant-trading-v2/internal/config"
)

// TestProbeTrailingStopFallbackConfirmIsThirty 缺键账号：移动止盈窗兜底 30 分钟（不是 45）。
func TestProbeTrailingStopFallbackConfirmIsThirty(t *testing.T) {
	// 全零配置＝所有键都缺的账号；probeDiscipline 走各档兜底。
	cfg := config.DisciplineConfig{}
	// entry=100 / high=130 / cur=120 ⇒ 回撤 7.7% 触发 LineTrail。
	st, d := probeDiscipline(nil, "600000", 100, 130, 120, false, false, at(2026, 10, 30), cfg)
	if st.Line != LineTrail || d == nil || d.Action != ActionConfirm {
		t.Fatalf("最高价回撤 ≥7%% 应触发移动止盈观察窗, got line=%v action=%v", st.Line, d)
	}
	if st.WindowMin != 30 {
		t.Fatalf("缺键时移动止盈窗兜底应为 30 分钟（旧 45 已退役），实际 %d", st.WindowMin)
	}
}
