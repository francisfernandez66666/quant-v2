// research_auto_switch_test.go §446：人工审批后自动刷两账号战法开关的默认开/显式关行为锁。
package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

// newServerAutoSwitchFixture 造带 auth/config/两白名单账号与 applied_factors 的 Server。
func newServerAutoSwitchFixture(t *testing.T, configJSON string) (*Server, *config.Manager, string) {
	t.Helper()
	dir := t.TempDir()
	authDoc := map[string]any{
		"users": []map[string]any{
			{"id": research.SwitchSyncAdminUID, "username": "admin", "password_hash": "x", "role": auth.RoleAdmin, "enabled": true, "created_at": 1},
			{"id": research.SwitchSyncFacaiUID, "username": "facai2026", "password_hash": "x", "role": auth.RoleUser, "enabled": true, "created_at": 1},
		},
		"configs": []any{},
	}
	raw, _ := json.Marshal(authDoc)
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), raw, 0o600); err != nil {
		t.Fatalf("写 auth.json: %v", err)
	}
	au := auth.NewManager(dir)
	if err := au.Init(); err != nil {
		t.Fatalf("auth.Init: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(configJSON), 0o600); err != nil {
		t.Fatalf("写 config.json: %v", err)
	}
	cfg := config.NewManager(filepath.Join(dir, "config.json"))
	cfg.SetStore(au)
	cfg.SetOperatorID(research.SwitchSyncAdminUID)
	for _, uid := range []string{research.SwitchSyncAdminUID, research.SwitchSyncFacaiUID} {
		q := config.DefaultQMTConfig()
		q.Enabled = true
		q.Strategies = []string{"dragon"}
		if err := cfg.SetQMTConfigFor(uid, &q); err != nil {
			t.Fatalf("seed qmt %s: %v", uid, err)
		}
	}
	applied := `[{"id":"fac_9","name":"因子战法#9","enabled":true,"candidate_id":9,` +
		`"factors":["RDRatio"],"weights":{"RDRatio":1},"directions":{"RDRatio":1},"buy_threshold":70}]`
	if err := os.WriteFile(filepath.Join(dir, "applied_factors.json"), []byte(applied), 0o644); err != nil {
		t.Fatalf("写 applied_factors.json: %v", err)
	}
	s := &Server{auth: au, cfg: cfg, researchDir: dir}
	return s, cfg, dir
}

// TestServerManualApproveAutoSwitchDefaultOn 覆盖缺键默认开（人工审批后追加 fac_9）
// 与显式 false（不追加）。
func TestServerManualApproveAutoSwitchDefaultOn(t *testing.T) {
	cases := []struct {
		name   string
		config string
		want   bool
	}{
		{"missing_key_defaults_on", `{"rules":{"research":{}}}`, true},
		{"explicit_false_off", `{"rules":{"research":{"auto_switch_enabled":false}}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, cfg, _ := newServerAutoSwitchFixture(t, tc.config)
			s.syncApprovedRuleToAccounts(&store.Candidate{ID: 9, Kind: "factor"}, "tester")
			for _, uid := range research.SwitchSyncUIDs {
				own, _ := cfg.StoredQMTConfigFor(uid)
				found := false
				for _, id := range own.Strategies {
					if id == "fac_9" {
						found = true
					}
				}
				if found != tc.want {
					t.Fatalf("uid=%s 含 fac_9=%v 期望 %v (strategies=%v)", uid, found, tc.want, own.Strategies)
				}
			}
		})
	}
}
