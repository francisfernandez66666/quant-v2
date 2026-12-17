// account_default_align_admin_20261216_test.go — §7.5.1 owner 补充：账号级配置缺省对齐 admin。
package config

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

// TestAccountLevelDefaultsAlignAdminConfig config 层 getter 链：本账号 stored → admin stored → 全局。
func TestAccountLevelDefaultsAlignAdminConfig(t *testing.T) {
	m := NewManager(filepath.Join(t.TempDir(), "config.json"))
	m.SetStore(&memKVStore{})
	m.SetOperatorID("u_admin")
	// admin 写入 QMT / paper / legacy sizing（账号级 rules.sizing）
	adm := DefaultQMTConfig()
	adm.Enabled = true
	adm.Strategies = []string{"dragon", "n_shape"}
	if err := m.SetQMTConfigFor("u_admin", &adm); err != nil {
		t.Fatalf("admin qmt: %v", err)
	}
	if err := m.SetPaperStrategyFor("u_admin", []string{"dragon", "n_shape"}, nil); err != nil {
		t.Fatalf("admin paper: %v", err)
	}
	r := m.userRules("u_admin")
	r.Sizing.MaxTotalPositionPct = 0.33
	if err := m.saveUserRules("u_admin", r); err != nil {
		t.Fatalf("admin sizing: %v", err)
	}
	// 子账号缺省：三项 getter 都对齐 admin 当前生效值
	if got := m.GetQMTConfigFor("u_sub"); got == nil || len(got.Strategies) != 2 || got.Strategies[0] != "dragon" {
		t.Fatalf("缺省子账号 qmt 未对齐 admin: %+v", got)
	}
	if got := m.GetRulesFor("u_sub"); got == nil || len(got.Paper.Strategies) != 2 {
		t.Fatalf("缺省子账号 paper 未对齐 admin: %+v", got)
	}
	if got, _ := m.GetSizingConfigFor("u_sub"); got.MaxTotalPositionPct != 0.33 {
		t.Fatalf("缺省子账号 sizing 未对齐 admin: %.4f", got.MaxTotalPositionPct)
	}
	// 子账号自己存了覆盖则用自己（不被 admin 覆盖）
	if err := m.SetPaperStrategyFor("u_sub", []string{"dragon"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := m.GetRulesFor("u_sub").Paper.Strategies; len(got) != 1 || got[0] != "dragon" {
		t.Fatalf("子账号自有覆盖未生效: %v", got)
	}
	// admin 自己的 stored 不受子账号保存影响
	if got := m.GetRulesFor("u_admin").Paper.Strategies; len(got) != 2 {
		t.Fatalf("admin paper 被波及: %v", got)
	}
	// 专用 sizing 键的 admin fallback
	var rawDoc map[string]any
	raw, _ := m.AccountKVRaw("u_admin", perUserKey)
	_ = json.Unmarshal(raw, &rawDoc)
	// 用 MergeSizingConfigFor 写 admin 专用 sizing
	patch := map[string]json.RawMessage{}
	for k, v := range map[string]any{"max_total_position_pct": 0.22} {
		b, _ := json.Marshal(v)
		patch[k] = b
	}
	if _, err := m.MergeSizingConfigFor("u_admin", patch); err != nil {
		t.Fatalf("admin merge sizing: %v", err)
	}
	if got, _ := m.GetSizingConfigFor("u_sub2"); got.MaxTotalPositionPct != 0.22 {
		t.Fatalf("缺省子账号专用 sizing 未对齐 admin: %.4f", got.MaxTotalPositionPct)
	}
}
