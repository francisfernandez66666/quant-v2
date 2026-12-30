// governance_test.go §TQ-LLM-GOV（2026-12-30）：名称掩码确定性、前瞻账本起点、DAG 严格顺序。
package llm

import "testing"

// TestMaskCompanyNamesDeterministic 同输入同日期结果稳定；长别名优先；未来实体不参与；
// 映射不泄漏到掩码后文本以外（仅占位符）。
func TestMaskCompanyNamesDeterministic(t *testing.T) {
	lex := []Entity{
		{StableID: "E1", Aliases: []string{"浦发银行", "浦发"}, KnownFrom: "2020-01-01"},
		{StableID: "E2", Aliases: []string{"未来科技"}, KnownFrom: "2027-01-01"},
		{StableID: "E3", Aliases: []string{"浦发"}, KnownFrom: "2020-01-01"},
	}
	in := "浦发银行与未来科技签署协议，浦发董事会公告。"
	m1, h1 := MaskCompanyNames(in, lex, "2026-12-30")
	m2, h2 := MaskCompanyNames(in, lex, "2026-12-30")
	if m1 != m2 || h1 != h2 {
		t.Fatalf("掩码不确定: %q/%d vs %q/%d", m1, h1, m2, h2)
	}
	if h1 != 2 {
		t.Fatalf("命中数=%d 期望 2（浦发银行+浦发；未来科技在 asof 不可见）", h1)
	}
	if want := "[ENTITY:E1]与未来科技签署协议，[ENTITY:E1]董事会公告。"; m1 != want {
		t.Fatalf("掩码=%q 期望 %q", m1, want)
	}
	// 日期越过可见起点后，未来实体才参与掩码（确定性仍成立）。
	_, h3 := MaskCompanyNames("未来科技", lex, "2027-06-01")
	if h3 != 1 {
		t.Fatalf("可见日期命中=%d 期望 1", h3)
	}
	// 已退市/更名窗口 KnownUntil 生效。
	_, h4 := MaskCompanyNames("浦发银行", lex, "2019-12-31")
	if h4 != 0 {
		t.Fatalf("KnownFrom 之前不应掩码, hits=%d", h4)
	}
}

// TestForwardLedgerRejectsPreDeploy 部署日之前样本拒绝、部署日当天及之后接收、空值拒绝。
func TestForwardLedgerRejectsPreDeploy(t *testing.T) {
	if ForwardLedgerStartsAtDeploy("2026-12-29", "2026-12-30") {
		t.Fatal("部署日前样本必须拒绝")
	}
	if !ForwardLedgerStartsAtDeploy("2026-12-30", "2026-12-30") {
		t.Fatal("部署日当天样本应接收")
	}
	if !ForwardLedgerStartsAtDeploy("2027-01-01", "2026-12-30") {
		t.Fatal("部署日后样本应接收")
	}
	if ForwardLedgerStartsAtDeploy("", "2026-12-30") || ForwardLedgerStartsAtDeploy("2026-12-30", "") {
		t.Fatal("空日期必须拒绝")
	}
}

// TestDAGOrderStrict 完整固定顺序通过；乱序/跳阶段/缺 pre_register/缺 freeze/重复均拒绝。
func TestDAGOrderStrict(t *testing.T) {
	if !ValidateDAGOrder(CanonicalDAGStages) {
		t.Fatal("规范顺序应通过")
	}
	cases := [][]DAGStage{
		{},
		{StagePreRegister},
		{StagePreRegister, StageHypothesis, StageEvidenceFreeze, StageCounterfactual, StageModelRun, StageBlindScore, StageRedteam, StageReport},
		{StagePreRegister, StageEvidenceFreeze, StageHypothesis, StageModelRun, StageBlindScore, StageRedteam, StageReport},
		{StageEvidenceFreeze, StagePreRegister, StageHypothesis, StageCounterfactual, StageModelRun, StageBlindScore, StageRedteam, StageReport},
		{StagePreRegister, StageEvidenceFreeze, StageHypothesis, StageCounterfactual, StageModelRun, StageBlindScore, StageRedteam, StageReport, StageReport},
	}
	for i, c := range cases {
		if ValidateDAGOrder(c) {
			t.Fatalf("用例 %d 应拒绝: %v", i, c)
		}
	}
}
