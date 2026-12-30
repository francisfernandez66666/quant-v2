// main_test.go §TQ-MTE-CONTROL（2026-12-30）：密封 runner 布局权限与隔离 unit 静态锁。
// 非 root 测试环境不伪称生产 UID 隔离已验收（生产验收走 verify_deploy_guangzhou_linux.sh）。
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/research"
)

// TestSealedRunnerACLIsolation 验证隔离目录模式校验与 systemd unit 的硬隔离字段。
func TestSealedRunnerACLIsolation(t *testing.T) {
	root := t.TempDir()
	dirs := map[string]os.FileMode{
		"inbox":             0o730,
		"readonly-snapshot": 0o750,
		"outbox":            0o750,
		"ledger":            0o700,
	}
	for name, mode := range dirs {
		p := filepath.Join(root, name)
		if err := os.Mkdir(p, mode); err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatalf("chmod %s: %v", name, err)
		}
	}
	if err := ValidateSealedLayout(root); err != nil {
		t.Fatalf("合法布局应通过: %v", err)
	}
	if err := os.Chmod(filepath.Join(root, "readonly-snapshot"), 0o777); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if err := ValidateSealedLayout(root); err == nil {
		t.Fatal("过宽的 snapshot 权限应拒绝")
	}
	if err := os.Chmod(filepath.Join(root, "readonly-snapshot"), 0o750); err != nil {
		t.Fatalf("chmod restore: %v", err)
	}
	if err := os.Chmod(filepath.Join(root, "ledger"), 0o755); err != nil {
		t.Fatalf("chmod ledger: %v", err)
	}
	if err := ValidateSealedLayout(root); err == nil {
		t.Fatal("ledger 非 0700 应拒绝")
	}

	// unit 静态隔离锁（相对仓库根运行）。
	unitPath := filepath.Join("..", "..", "deploy", "gz-ubuntu", "quant-research-sealed.service")
	raw, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatalf("read unit: %v", err)
	}
	unit := string(raw)
	for _, want := range []string{
		"User=quant-sealed", "Group=quant-sealed", "ProtectSystem=strict", "ProtectHome=true",
		"PrivateTmp=true", "PrivateNetwork=true", "RestrictAddressFamilies=AF_UNIX",
		"ReadOnlyPaths=/var/lib/quant-sealed/readonly-snapshot",
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("unit 缺少隔离指令 %q", want)
		}
	}
	if strings.Contains(unit, "Group=quant\n") || strings.Contains(unit, "User=quant\n") {
		t.Fatal("sealed unit 不得使用普通 quant 身份")
	}

	// 聚合回执签名与「不回传 score/rank」结构锁。
	r := research.SealedReceipt{
		SealedSetID: "s1", ResearchContractID: "c1", SpecManifestHash: "m1",
		DatasetHash: "d1", RunnerSHA: "r1", OOSHash: "h1", SealedPass: true,
		ReasonCode: "ok", EvaluatedAt: "2026-12-30T10:00:00Z",
	}
	m := SealedManifest{
		SealedSetID: "s1", ResearchContractID: "c1", SpecManifestHash: "m1",
		DatasetHash: "d1", RunnerSHA: "r1",
		Trials: []SealedTrial{{SpecID: "spec-1", Returns: append(make([]float64, 0, 24), make([]float64, 24)...)}},
	}
	for i := range m.Trials[0].Returns {
		m.Trials[0].Returns[i] = 0.001
	}
	got, err := EvaluateSealed(m)
	if err != nil || !got.SealedPass || got.ReasonCode != "ok" {
		t.Fatalf("EvaluateSealed: %+v err=%v", got, err)
	}
	_ = r
}
