// llm_gov_test.go §TQ-LLM-GOV（2026-12-30）：离线治理命令 schema/账本/掩码/无生产接线。
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/store"
)

func llmGovFixtureOpts(t *testing.T) llmGovOptions {
	t.Helper()
	return llmGovOptions{
		Provider: "provider-a", Model: "model-x", ModelVersion: "2026-12-30-snap",
		DeployDay: "2026-12-30", CorpusID: "pub-001", SourceHash: "src-a",
		SourceSnapshotHash: "snap-a", PromptHash: "prompt-a", ParserVersion: "parser-v1",
		LexiconHash: "lex-a", ExecutedAt: "2026-12-30 10:00:00", Authorized: true,
		SyntheticHarness: true,
	}
}

// TestResearchLLMGovRedactsEntityMap 掩码后报告不含原始公司别名，只留 hits 与本地映射 hash；
// 无授权/缺模型字段返回 unavailable。
func TestResearchLLMGovRedactsEntityMap(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	opts := llmGovFixtureOpts(t)
	rep, err := runLLMGov(db, opts, nil)
	if err != nil {
		t.Fatalf("runLLMGov: %v", err)
	}
	if rep.MaskHits == 0 {
		t.Fatal("应命中可见实体别名")
	}
	if strings.Contains(rep.MaskedSample, "示例科技") {
		t.Fatalf("掩码文本仍含决策日可见别名: %q", rep.MaskedSample)
	}
	// 未来实体（KnownFrom=2099）不在决策日 PIT 词典里，不应用未来词典反推掩码。
	if !strings.Contains(rep.MaskedSample, "未来样本") {
		t.Fatalf("未来实体不应被 asof 词典掩码: %q", rep.MaskedSample)
	}
	if !strings.Contains(rep.MaskedSample, "[ENTITY:E1]") {
		t.Fatalf("掩码应输出固定占位符: %q", rep.MaskedSample)
	}
	if rep.EntityMapHash == "" || strings.Contains(rep.EntityMapHash, "示例") {
		t.Fatalf("实体映射只应留 hash: %q", rep.EntityMapHash)
	}
	bad := opts
	bad.Authorized = false
	if _, err := runLLMGov(db, bad, nil); err != errLLMGovUnavailable {
		t.Fatalf("无授权应 unavailable: %v", err)
	}
	bad2 := opts
	bad2.ModelVersion = ""
	if _, err := runLLMGov(db, bad2, nil); err != errLLMGovUnavailable {
		t.Fatalf("缺模型版本应 unavailable: %v", err)
	}
}

// TestResearchLLMGovRecordsModelVersion 报告与不可变账本记录模型供应商/名称/版本/hash/
// 执行时间/部署起点；部署前样本计 pre_deploy_contaminated，账本冲突拒绝覆写。
func TestResearchLLMGovRecordsModelVersion(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	opts := llmGovFixtureOpts(t)
	rep, err := runLLMGov(db, opts, func(prompt string) (string, error) {
		if strings.Contains(prompt, "负对照") {
			return "neutral", nil
		}
		return "observed_direction", nil
	})
	if err != nil {
		t.Fatalf("runLLMGov: %v", err)
	}
	if rep.ModelID != "provider-a/model-x@2026-12-30-snap" || rep.PromptHash != "prompt-a" ||
		rep.ParserVersion != "parser-v1" || rep.ExecutedAt != "2026-12-30 10:00:00" ||
		rep.DeployDay != "2026-12-30" || rep.LexiconHash != "lex-a" {
		t.Fatalf("报告元数据不全: %+v", rep)
	}
	if rep.PreDeploySamples != 1 || rep.PostDeploySamples != 2 {
		t.Fatalf("前瞻起点过滤不符: pre=%d post=%d", rep.PreDeploySamples, rep.PostDeploySamples)
	}
	if rep.RealModelEvaluated {
		t.Fatal("测试注入 mock 不得标为真实模型评估")
	}
	if rep.PositiveControl == "unavailable" || rep.NegativeControl == "unavailable" {
		t.Fatalf("适配器结果未记录: %+v", rep)
	}
	entry, err := db.GetResearchCorpusEntry("pub-001")
	if err != nil || entry == nil || entry.ModelID != rep.ModelID || entry.PromptHash != "prompt-a" || entry.DeployDay != "2026-12-30" {
		t.Fatalf("账本未记录模型版本: %+v err=%v", entry, err)
	}
	// 同 corpus_id 改内容必须冲突（不能覆写首见）。
	conflict := opts
	conflict.SourceHash = "src-b"
	if _, err := runLLMGov(db, conflict, nil); err == nil {
		t.Fatal("账本冲突应报错")
	}
}

// TestResearchLLMGovNoProductionWiring 负锁：llm_gov.go 不碰 newsagent/combat_agent 生产链，
// main.go 注册的是显式 llm-governance 子命令。
func TestResearchLLMGovNoProductionWiring(t *testing.T) {
	raw, err := os.ReadFile("llm_gov.go")
	if err != nil {
		t.Fatalf("read llm_gov.go: %v", err)
	}
	var code strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "//") {
			continue
		}
		code.WriteString(line)
		code.WriteString("\n")
	}
	src := code.String()
	for _, forbidden := range []string{"newsagent", "combat_agent", "analyzeDeep", "BatchScore", "D1Scorer"} {
		if strings.Contains(src, forbidden) {
			t.Fatalf("llm_gov.go 代码不得引用生产信号链 %q", forbidden)
		}
	}
	mainRaw, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	if !strings.Contains(string(mainRaw), `case "llm-governance":`) ||
		!strings.Contains(string(mainRaw), "cmdResearchLLMGov(db, args[1:])") {
		t.Fatal("main.go 未注册 llm-governance 子命令")
	}
}
