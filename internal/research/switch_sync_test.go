// switch_sync_test.go — §APPROVED-SWITCH-AUTOBAKE（§446）审批通过 → 两账号开关同步与队列测试。
package research

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/carrier"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
)

type switchSyncFixture struct {
	dir  string
	cfg  *config.Manager
	auth *auth.Manager
}

// newSwitchSyncFixture 构造带两白名单 UID 账号与 config.json 的测试夹具。
func newSwitchSyncFixture(t *testing.T, withBoxKey, qmtEnabled bool) *switchSyncFixture {
	t.Helper()
	return newSwitchSyncFixtureWithConfig(t, withBoxKey, qmtEnabled, `{"rules":{"research":{"auto_switch_enabled":true}}}`)
}

// newSwitchSyncFixtureWithConfig 允许指定 config.json 内容（用于缺键默认开/显式 false 锁）。
func newSwitchSyncFixtureWithConfig(t *testing.T, withBoxKey, qmtEnabled bool, configJSON string) *switchSyncFixture {
	t.Helper()
	dir := t.TempDir()
	authDoc := map[string]any{
		"users": []map[string]any{
			{"id": SwitchSyncAdminUID, "username": "admin", "password_hash": "x", "role": auth.RoleAdmin, "enabled": true, "created_at": 1},
			{"id": SwitchSyncFacaiUID, "username": "facai2026", "password_hash": "x", "role": auth.RoleUser, "enabled": true, "created_at": 1},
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
	cfg.SetOperatorID(SwitchSyncAdminUID)
	for _, uid := range []string{SwitchSyncAdminUID, SwitchSyncFacaiUID} {
		if withBoxKey {
			p := filepath.Join(dir, "accounts", uid, "box_key.json")
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(`{"uid":"`+uid+`","key_id":"k1"}`), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		q := config.DefaultQMTConfig()
		q.Enabled = qmtEnabled
		q.Strategies = []string{"dragon"}
		if err := cfg.SetQMTConfigFor(uid, &q); err != nil {
			t.Fatalf("seed qmt %s: %v", uid, err)
		}
	}
	return &switchSyncFixture{dir: dir, cfg: cfg, auth: au}
}

// TestResearchApprovedSwitchSync §446 F4：覆盖 box_key.json / qmt_disabled / grayscale /
// unchanged / outside_window / pending_queue 六个边界。
func TestResearchApprovedSwitchSync(t *testing.T) {
	t.Run("box_key.json", func(t *testing.T) {
		f := newSwitchSyncFixture(t, false, true)
		ok, reason, err := ApplyStrategyAppend(f.cfg, f.auth, f.dir, "tester", SwitchSyncAdminUID, "fac_9", func(string) bool { return true })
		if err != nil || !ok || reason != "appended" {
			t.Fatalf("无 box_key 时配置追加仍应成功（仅不排烘）: ok=%v reason=%s err=%v", ok, reason, err)
		}
		out := carrier.EnqueueDirtyForAccount(f.cfg, f.auth, SwitchSyncAdminUID, "test")
		if q, _ := out["queued"].(bool); q {
			t.Fatalf("无 box_key 不应排烘: %v", out)
		}
		if why, _ := out["reason"].(string); why != "no_box_key" {
			t.Fatalf("无 box_key reason=%q", why)
		}
	})
	t.Run("qmt_disabled", func(t *testing.T) {
		f := newSwitchSyncFixture(t, true, false)
		ok, reason, err := ApplyStrategyAppend(f.cfg, f.auth, f.dir, "tester", SwitchSyncAdminUID, "fac_9", func(string) bool { return true })
		if err != nil || ok || reason != "qmt_disabled" {
			t.Fatalf("qmt 关应拒绝追加: ok=%v reason=%s err=%v", ok, reason, err)
		}
		own, _ := f.cfg.StoredQMTConfigFor(SwitchSyncAdminUID)
		for _, s := range own.Strategies {
			if s == "fac_9" {
				t.Fatalf("qmt 关时不应改动白名单")
			}
		}
	})
	t.Run("grayscale", func(t *testing.T) {
		f := newSwitchSyncFixture(t, true, true)
		// 灰度/未在启用已知战法集合中的规则不得进白名单（known=false）。
		ok, reason, err := ApplyStrategyAppend(f.cfg, f.auth, f.dir, "tester", SwitchSyncFacaiUID, "pat_9", func(string) bool { return false })
		if err != nil || ok || reason != "unknown_rule" {
			t.Fatalf("非启用/灰度规则应跳过: ok=%v reason=%s err=%v", ok, reason, err)
		}
	})
	t.Run("unchanged", func(t *testing.T) {
		f := newSwitchSyncFixture(t, true, true)
		known := func(string) bool { return true }
		if ok, reason, err := ApplyStrategyAppend(f.cfg, f.auth, f.dir, "tester", SwitchSyncAdminUID, "fac_9", known); err != nil || !ok || reason != "appended" {
			t.Fatalf("首次追加应成功: ok=%v reason=%s err=%v", ok, reason, err)
		}
		if ok, reason, err := ApplyStrategyAppend(f.cfg, f.auth, f.dir, "tester", SwitchSyncAdminUID, "fac_9", known); err != nil || ok || reason != "unchanged" {
			t.Fatalf("已存在规则应 unchanged: ok=%v reason=%s err=%v", ok, reason, err)
		}
		own, _ := f.cfg.StoredQMTConfigFor(SwitchSyncAdminUID)
		n := 0
		for _, s := range own.Strategies {
			if s == "fac_9" {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("unchanged 不得重复追加: %v", own.Strategies)
		}
	})
	t.Run("outside_window", func(t *testing.T) {
		f := newSwitchSyncFixture(t, true, true)
		if err := EnqueueSwitchSync(f.dir, SwitchSyncAdminUID, "fac_9", "auto_adjudicate"); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
		known := func(string) bool { return true }
		outside := time.Date(2026, 12, 28, 10, 0, 0, 0, cntime.Loc)
		if err := ConsumeSwitchSyncAt(f.cfg, f.auth, f.dir, known, outside); err != nil {
			t.Fatalf("consume outside: %v", err)
		}
		own, _ := f.cfg.StoredQMTConfigFor(SwitchSyncAdminUID)
		for _, s := range own.Strategies {
			if s == "fac_9" {
				t.Fatalf("写窗口外不得消费队列")
			}
		}
		raw, err := os.ReadFile(switchSyncQueuePath(f.dir, SwitchSyncAdminUID))
		if err != nil || !strings.Contains(string(raw), "fac_9") {
			t.Fatalf("写窗口外队列应保留: %v %s", err, raw)
		}
	})
	t.Run("default_on_missing_key", func(t *testing.T) {
		f := newSwitchSyncFixtureWithConfig(t, true, true, `{"rules":{"research":{}}}`)
		if !f.cfg.Get().Research.AutoSwitchOn() {
			t.Fatal("缺键 auto_switch_enabled 必须默认开")
		}
		for _, uid := range []string{SwitchSyncAdminUID, SwitchSyncFacaiUID} {
			if err := EnqueueSwitchSync(f.dir, uid, "fac_9", "auto_adjudicate"); err != nil {
				t.Fatalf("enqueue: %v", err)
			}
		}
		known := func(string) bool { return true }
		inside := time.Date(2026, 12, 28, 15, 30, 0, 0, cntime.Loc)
		if err := ConsumeSwitchSyncAt(f.cfg, f.auth, f.dir, known, inside); err != nil {
			t.Fatalf("consume inside: %v", err)
		}
		for _, uid := range []string{SwitchSyncAdminUID, SwitchSyncFacaiUID} {
			own, _ := f.cfg.StoredQMTConfigFor(uid)
			found := false
			for _, s := range own.Strategies {
				if s == "fac_9" {
					found = true
				}
			}
			if !found {
				t.Fatalf("缺键默认开时账号 %s 应消费队列并追加 fac_9: %v", uid, own.Strategies)
			}
			raw, _ := os.ReadFile(switchSyncQueuePath(f.dir, uid))
			if strings.Contains(string(raw), "fac_9") {
				t.Fatalf("缺键默认开消费成功后队列应清空: %s", raw)
			}
		}
	})
	t.Run("explicit_false_no_consume", func(t *testing.T) {
		f := newSwitchSyncFixtureWithConfig(t, true, true, `{"rules":{"research":{"auto_switch_enabled":false}}}`)
		if f.cfg.Get().Research.AutoSwitchOn() {
			t.Fatal("显式 auto_switch_enabled=false 必须关闭")
		}
		for _, uid := range []string{SwitchSyncAdminUID, SwitchSyncFacaiUID} {
			if err := EnqueueSwitchSync(f.dir, uid, "fac_9", "auto_adjudicate"); err != nil {
				t.Fatalf("enqueue: %v", err)
			}
		}
		known := func(string) bool { return true }
		inside := time.Date(2026, 12, 28, 15, 30, 0, 0, cntime.Loc)
		if err := ConsumeSwitchSyncAt(f.cfg, f.auth, f.dir, known, inside); err != nil {
			t.Fatalf("consume inside: %v", err)
		}
		for _, uid := range []string{SwitchSyncAdminUID, SwitchSyncFacaiUID} {
			own, _ := f.cfg.StoredQMTConfigFor(uid)
			for _, s := range own.Strategies {
				if s == "fac_9" {
					t.Fatalf("显式关闭时账号 %s 不得追加 fac_9: %v", uid, own.Strategies)
				}
			}
			raw, err := os.ReadFile(switchSyncQueuePath(f.dir, uid))
			if err != nil || !strings.Contains(string(raw), "fac_9") {
				t.Fatalf("显式关闭时队列必须保留: %v %s", err, raw)
			}
		}
	})
	t.Run("pending_queue", func(t *testing.T) {
		f := newSwitchSyncFixture(t, true, true)
		for _, uid := range []string{SwitchSyncAdminUID, SwitchSyncFacaiUID} {
			if err := EnqueueSwitchSync(f.dir, uid, "fac_9", "auto_adjudicate"); err != nil {
				t.Fatalf("enqueue: %v", err)
			}
			if err := EnqueueSwitchSync(f.dir, uid, "fac_9", "auto_adjudicate"); err != nil {
				t.Fatalf("enqueue dedup: %v", err)
			}
		}
		raw, err := os.ReadFile(switchSyncQueuePath(f.dir, SwitchSyncAdminUID))
		if err != nil || !strings.Contains(string(raw), `"rule_id": "fac_9"`) || !strings.Contains(string(raw), `"source": "auto_adjudicate"`) {
			t.Fatalf("待同步队列形状不符: %v %s", err, raw)
		}
		known := func(string) bool { return true }
		inside := time.Date(2026, 12, 28, 15, 30, 0, 0, cntime.Loc)
		outside := time.Date(2026, 12, 28, 10, 0, 0, 0, cntime.Loc)
		if err := ConsumeSwitchSyncAt(f.cfg, f.auth, f.dir, known, inside); err != nil {
			t.Fatalf("consume inside: %v", err)
		}
		for _, uid := range []string{SwitchSyncAdminUID, SwitchSyncFacaiUID} {
			own, _ := f.cfg.StoredQMTConfigFor(uid)
			found := false
			for _, s := range own.Strategies {
				if s == "fac_9" {
					found = true
				}
			}
			if !found {
				t.Fatalf("账号 %s 未追加 fac_9: %v", uid, own.Strategies)
			}
		}
		raw2, _ := os.ReadFile(switchSyncQueuePath(f.dir, SwitchSyncAdminUID))
		if strings.Contains(string(raw2), "fac_9") {
			t.Fatalf("消费成功后队列应清空: %s", raw2)
		}
		// G7 退役撤开关：写撤开关队列后消费，两账号都应移除 fac_9。
		if err := EnqueueSwitchWithdraw(f.dir, "fac_9"); err != nil {
			t.Fatalf("withdraw enqueue: %v", err)
		}
		if err := ConsumeSwitchSyncAt(f.cfg, f.auth, f.dir, known, outside); err != nil {
			t.Fatalf("withdraw consume: %v", err)
		}
		for _, uid := range []string{SwitchSyncAdminUID, SwitchSyncFacaiUID} {
			own, _ := f.cfg.StoredQMTConfigFor(uid)
			for _, s := range own.Strategies {
				if s == "fac_9" {
					t.Fatalf("退役后账号 %s 仍含 fac_9: %v", uid, own.Strategies)
				}
			}
		}
	})
}

// TestRejectedRuleWhitelistSync 锁人工否决 → 白名单移除 + carrier_urgent 热更联动（§P1-CLI-APPROVAL-MANUAL-LOCK-MISSING）。
func TestRejectedRuleWhitelistSync(t *testing.T) {
	f := newSwitchSyncFixture(t, true, true)
	for _, uid := range SwitchSyncUIDs {
		if _, reason, err := ApplyStrategyAppend(f.cfg, f.auth, f.dir, "tester", uid, "fac_222", func(string) bool { return true }); err != nil || reason != "appended" {
			t.Fatalf("append uid=%s reason=%s err=%v", uid, reason, err)
		}
	}
	// 单写者立即撤（HTTP 人工否决路径）。
	res := SyncRejectedRuleNow(f.cfg, f.auth, "fac_222")
	for _, uid := range SwitchSyncUIDs {
		if res[uid] != "removed" {
			t.Fatalf("SyncRejectedRuleNow uid=%s = %s", uid, res[uid])
		}
		back, ok := f.cfg.StoredQMTConfigFor(uid)
		if !ok {
			t.Fatalf("config unreadable uid=%s", uid)
		}
		for _, s := range back.Strategies {
			if s == "fac_222" {
				t.Fatalf("rejected rule still in whitelist uid=%s", uid)
			}
		}
	}
	// 幂等：再次调用返回 unchanged，不重复排烘。
	res = SyncRejectedRuleNow(f.cfg, f.auth, "fac_222")
	for _, uid := range SwitchSyncUIDs {
		if res[uid] != "unchanged" {
			t.Fatalf("second sync uid=%s = %s", uid, res[uid])
		}
	}
	// CLI/自动否决队列路径：入队 → ConsumeSwitchSyncAt 撤两账号。
	if _, reason, err := ApplyStrategyAppend(f.cfg, f.auth, f.dir, "tester", SwitchSyncAdminUID, "fac_189", func(string) bool { return true }); err != nil || reason != "appended" {
		t.Fatalf("append fac_189 reason=%s err=%v", reason, err)
	}
	if err := EnqueueSwitchWithdraw(f.dir, "fac_189"); err != nil {
		t.Fatal(err)
	}
	if err := ConsumeSwitchSyncAt(f.cfg, f.auth, f.dir, func(string) bool { return true }, time.Date(2026, 12, 31, 16, 0, 0, 0, cntime.Loc)); err != nil {
		t.Fatal(err)
	}
	back, _ := f.cfg.StoredQMTConfigFor(SwitchSyncAdminUID)
	for _, s := range back.Strategies {
		if s == "fac_189" {
			t.Fatal("queued withdraw did not remove fac_189")
		}
	}
}
