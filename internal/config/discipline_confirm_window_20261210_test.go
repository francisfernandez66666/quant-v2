// discipline_confirm_window_20261210_test.go — §CLOUD-BOX-UNIFY ITEM-1 观察窗口径锁（2026-12-10）。
//
// owner 裁决（方案 §2）：云端与盒子的卖出观察窗必须用**同一把尺（分钟）**。
// 云端 `TrailConfirmMin` 从 45 收到 30，与盒子新键 `sell_confirm_window_cap_min=30`
// 是同一条「最多观察 30 分钟」的上限；`ExitConfirmMin` 保持 15（止损/止盈结算窗）。
//
// 这里钉三件事：
//
//	① 出厂 TrailConfirmMin 必须是 30（不是 45）——云端从 45 改成 30 是一次 owner 裁决，
//	   回退到 45 会让「云端 30 / 盒子 30」的口径重新分叉；
//	② ExitConfirmMin 保持 15，且 15 < 30（结算窗必须早于移动止盈的抗插针上限）；
//	③ 线上键名是 trail_confirm_min / exit_confirm_min（稀疏 merge 下写错键名＝静默走默认）。
//
// English: pins the cloud half of ITEM-1 — the observation window must be measured in the same
// unit (minutes) and bounded by the same 30-minute ceiling the box bakes.
package config

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestDefaultDisciplineTrailConfirm30 出厂移动止盈观察窗 30 分钟、结算窗 15 分钟。
func TestDefaultDisciplineTrailConfirm30(t *testing.T) {
	d := DefaultDisciplineConfig()
	if d.TrailConfirmMin != 30 {
		t.Fatalf("移动止盈观察窗出厂应为 30 分钟（§CLOUD-BOX-UNIFY ITEM-1，owner 2026-12-10），实际 %d",
			d.TrailConfirmMin)
	}
	if d.ExitConfirmMin != 15 {
		t.Fatalf("止损/止盈结算窗出厂应保持 15 分钟，实际 %d", d.ExitConfirmMin)
	}
	// 结算窗必须早于移动止盈的抗插针上限：等到上限才结算等于把止损拖成 30 分钟。
	if d.ExitConfirmMin >= d.TrailConfirmMin {
		t.Fatalf("结算窗（%d）必须严格早于移动止盈窗（%d）", d.ExitConfirmMin, d.TrailConfirmMin)
	}
	// 30 是盒子 `sell_confirm_window_cap_min` 的硬上限，云端不许越过它。
	if d.TrailConfirmMin > 30 {
		t.Fatalf("移动止盈观察窗（%d）超过了盒子侧 30 分钟反插针上限", d.TrailConfirmMin)
	}
}

// TestDisciplineConfirmWindowWireKey 键名锁：trail_confirm_min / exit_confirm_min。
func TestDisciplineConfirmWindowWireKey(t *testing.T) {
	b, err := json.Marshal(DefaultDisciplineConfig())
	if err != nil {
		t.Fatalf("纪律配置无法序列化: %v", err)
	}
	s := string(b)
	if !strings.Contains(s, `"trail_confirm_min":30`) {
		t.Fatalf("JSON 里没有 trail_confirm_min:30：%s", s)
	}
	if !strings.Contains(s, `"exit_confirm_min":15`) {
		t.Fatalf("JSON 里没有 exit_confirm_min:15：%s", s)
	}
}
