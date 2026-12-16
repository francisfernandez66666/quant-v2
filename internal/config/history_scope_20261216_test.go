// history_scope_20261216_test.go — §F-5（2026-12-16）配置写快照作用域行为锁。
//
// 背景：旧 resolveWriteScope 在 switch 之前统一做 ownerOf(userID)，而 QMT/paper/sizing 三个
// setter 实际按 userID 落库 ⇒ 子账号保存时快照翻到 admin 文档、写后 DiffRules 恒 "(无变更)"，
// 审计行被整条压掉（假留痕比无留痕更坏）。本文件锁两件事：
//  1. 子账号 QMT 写前快照落在 accounts/<子账号>/、内容就是子账号自己的文档，审计 diff 非空；
//  2. 七个配置面的快照落点 uid 与对应 setter 实际写 KV 的 uid 逐面一致（operator / 子账号两视角），
//     错的那一侧既不能出现快照文件、也不能出现该键的写入。
//
// English: §F-5 regression — snapshot scope must mirror each setter's actual KV write target
// (QMT/paper/sizing use userID directly; strategy/LLM/long-short/D1 resolve ownerOf), verified
// both by sub-account QMT snapshot content and a surface × actor table test.
package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/opslog"
)

// newScopedManager 造一个带 KVStore + operatorID 的 Manager，并种好 u_op 的 D1 覆盖键
// （让 D1WriteTargetFor 解析到账号级键，表里七面全部落账号账，不走需要 config.json 的全局账）。
func newScopedManager(t *testing.T) *Manager {
	t.Helper()
	m := NewManager(filepath.Join(t.TempDir(), "config.json"))
	m.SetStore(&memKVStore{})
	m.SetOperatorID("u_op")
	if err := m.SetD1ConfigFor("u_op", &D1Config{}); err != nil {
		t.Fatalf("种 u_op D1 覆盖失败: %v", err)
	}
	return m
}

// TestSubAccountQMTSnapshotAndAuditDiff 子账号 QMT 快照落子账号目录、内容为子账号文档、
// AuditConfigWrite 产出真实字段 diff（绝非 "(无变更)"）。
func TestSubAccountQMTSnapshotAndAuditDiff(t *testing.T) {
	m := newScopedManager(t)
	opCfg := DefaultQMTConfig()
	opCfg.FixedAmount = 20000
	if err := m.SetQMTConfigFor("u_op", &opCfg); err != nil {
		t.Fatalf("保存运营账号 QMT: %v", err)
	}
	subCfg := DefaultQMTConfig()
	subCfg.FixedAmount = 10000
	if err := m.SetQMTConfigFor("u_sub", &subCfg); err != nil {
		t.Fatalf("保存子账号 QMT: %v", err)
	}

	// 子账号写前快照：必须落 accounts/u_sub/，且内容是子账号文档（FixedAmount=10000 不是 20000）。
	name, target, err := SnapshotBeforeWrite(m, "u_sub", "qmt")
	if err != nil {
		t.Fatalf("SnapshotBeforeWrite(u_sub,qmt): %v", err)
	}
	if target != "account:rules" {
		t.Fatalf("子账号 QMT 目标描述应为 account:rules, got %q", target)
	}
	snapPath := filepath.Join(accountHistoryDir(m.path, "u_sub"), name+".json")
	raw, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatalf("子账号快照应落在 %s: %v", snapPath, err)
	}
	var doc struct {
		QMT QMTConfig `json:"qmt"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("解析子账号快照失败: %v", err)
	}
	if doc.QMT.FixedAmount != 10000 {
		t.Fatalf("快照内容应是子账号文档(FixedAmount=10000), got %.2f", doc.QMT.FixedAmount)
	}
	if list, err := ListAccountSnapshots(m, "u_op"); err != nil || len(list) != 0 {
		t.Fatalf("子账号快照不应翻到运营账号目录, got %v err=%v", list, err)
	}

	// 写后审计：before 取真实子账号文档，diff 必须非 "(无变更)" 且点名 qmt.fixed_amount。
	logDir := t.TempDir()
	opslog.Init(logDir, 0)
	before, _, err := EffectiveConfigDoc(m, "u_sub", "qmt")
	if err != nil {
		t.Fatalf("EffectiveConfigDoc: %v", err)
	}
	next := *m.GetQMTConfigFor("u_sub")
	next.FixedAmount = 12345
	if err := m.SetQMTConfigFor("u_sub", &next); err != nil {
		t.Fatalf("改子账号 QMT: %v", err)
	}
	AuditConfigWrite(m, "admin", "u_sub", "qmt", target, before)

	files, _ := filepath.Glob(filepath.Join(logDir, "audit-*.log"))
	if len(files) == 0 {
		t.Fatal("审计文件未生成")
	}
	var auditText string
	for _, f := range files {
		b, _ := os.ReadFile(f)
		auditText += string(b)
	}
	if !strings.Contains(auditText, "target=qmt(account:rules)") {
		t.Fatalf("审计行 target 应点名子账号账本, got:\n%s", auditText)
	}
	if strings.Contains(auditText, "result=(无变更)") {
		t.Fatalf("子账号 QMT 变更不得写成 (无变更)（旧假留痕形态）, got:\n%s", auditText)
	}
	if !strings.Contains(auditText, "qmt.fixed_amount") {
		t.Fatalf("审计 diff 应点名 qmt.fixed_amount 变更, got:\n%s", auditText)
	}
	if got := m.GetQMTConfigFor("u_sub").FixedAmount; got != 12345 {
		t.Fatalf("子账号新值应落库为 12345, got %.2f", got)
	}
	if got := m.GetQMTConfigFor("u_op").FixedAmount; got != 20000 {
		t.Fatalf("运营账号值不应被子账号写入波及, got %.2f", got)
	}
}

// TestResolveWriteScopeMatchesSetterTarget 七面 × {operator, 子账号} 表驱动：
// 快照文件落点 uid == setter 实际写 KV 的 uid；另一侧目录既无快照也无该键。
func TestResolveWriteScopeMatchesSetterTarget(t *testing.T) {
	type surfaceCase struct {
		surface     string
		kvKey       string
		expectedUID func(uid string) string
		setter      func(m *Manager, uid string) error
	}
	cases := []surfaceCase{
		{
			surface: "qmt", kvKey: perUserKey,
			expectedUID: func(uid string) string { return uid },
			setter: func(m *Manager, uid string) error {
				cfg := DefaultQMTConfig()
				cfg.FixedAmount = 11111
				return m.SetQMTConfigFor(uid, &cfg)
			},
		},
		{
			surface: "paper", kvKey: perUserKey,
			expectedUID: func(uid string) string { return uid },
			setter: func(m *Manager, uid string) error {
				return m.SetPaperStrategyFor(uid, []string{"dragon"}, nil)
			},
		},
		{
			surface: "regime_sizing", kvKey: perUserSizingKey,
			expectedUID: func(uid string) string { return uid },
			setter: func(m *Manager, uid string) error {
				_, err := m.MergeSizingConfigFor(uid, map[string]json.RawMessage{})
				return err
			},
		},
		{
			surface: "strategy", kvKey: perUserKey,
			expectedUID: func(string) string { return "u_op" },
			setter: func(m *Manager, uid string) error {
				return m.SetStrategyConfigFor(uid, &StrategyConfig{})
			},
		},
		{
			surface: "llm", kvKey: perUserKey,
			expectedUID: func(string) string { return "u_op" },
			setter: func(m *Manager, uid string) error {
				return m.SetLLMConfigFor(uid, &LLMConfig{Model: "m-wl"})
			},
		},
		{
			surface: "longshort", kvKey: perUserLongShortKey,
			expectedUID: func(string) string { return "u_op" },
			setter: func(m *Manager, uid string) error {
				return m.SetLongShortConfigFor(uid, LongShortConfig{LongEnabled: true, ShortEnabled: true})
			},
		},
		{
			surface: "d1", kvKey: perUserD1Key,
			expectedUID: func(string) string { return "u_op" },
			setter: func(m *Manager, uid string) error {
				return m.SetD1ConfigFor(uid, &D1Config{BoostWeight: 0.2})
			},
		},
	}
	for _, c := range cases {
		for _, uid := range []string{"u_op", "u_sub"} {
			t.Run(c.surface+"/"+uid, func(t *testing.T) {
				m := newScopedManager(t)
				expect := c.expectedUID(uid)
				wrong := "u_op"
				if expect == "u_op" {
					wrong = "u_sub"
				}

				name, target, err := SnapshotBeforeWrite(m, uid, c.surface)
				if err != nil {
					t.Fatalf("SnapshotBeforeWrite(%s,%s): %v", uid, c.surface, err)
				}
				if !strings.HasPrefix(target, "account:") {
					t.Fatalf("七面都应落账号账, got target=%q", target)
				}
				snapPath := filepath.Join(accountHistoryDir(m.path, expect), name+".json")
				if _, err := os.Stat(snapPath); err != nil {
					t.Fatalf("快照应落在 %s（expect uid=%s）: %v", snapPath, expect, err)
				}
				if list, err := ListAccountSnapshots(m, wrong); err != nil || len(list) != 0 {
					t.Fatalf("错误账号目录 %s 不应出现快照: %v err=%v", wrong, list, err)
				}

				// 先确认快照解析出的 uid 与 setter 写库 uid 一致：调用 setter 后 KV 必须出现在 expect 下。
				if err := c.setter(m, uid); err != nil {
					t.Fatalf("setter(%s,%s): %v", c.surface, uid, err)
				}
				raw, ok := m.AccountKVRaw(expect, c.kvKey)
				if !ok || len(raw) == 0 {
					t.Fatalf("setter 应写 KV uid=%s key=%s（与快照同构）", expect, c.kvKey)
				}
				if _, ok := m.AccountKVRaw(wrong, c.kvKey); ok {
					t.Fatalf("setter 不应写到另一账号 %s key=%s", wrong, c.kvKey)
				}
			})
		}
	}
}
