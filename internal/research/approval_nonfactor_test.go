// approval_nonfactor_test.go — §NONFACTOR-CORE-METRIC（§445）非 factor 判据/分派/G0–G7 硬门槛测试。
package research

import (
	"math"
	"testing"

	"quant-trading-v2/internal/store"
)

func boolPtr(v bool) *bool { return &v }

// validNonFactorEvidence 返回一份 G0–G7 全过的非 factor 证据包（供门槛单测变异）。
func validNonFactorEvidence() *CandidateEvidence {
	return &CandidateEvidence{
		CandidateID:         7,
		AdjBasisCurrent:     "hfq-forward-fill-2:dv=dv-1:ev=01234567",
		WindowStart:         "2025-07-01",
		WindowEnd:           "2026-06-30",
		NOOS:                60,
		MinTriggers:         EvidenceMinTriggers,
		LowSample:           0,
		ExpectancyOOSPct:    0.25,
		TOOS:                3.5,
		DSROOS:              0.97,
		TestedCombos:        5,
		PValueBonf:          0.01,
		SharpeOOS:           2.5,
		MDDOOS:              8.0,
		CalmarOOS:           1.2,
		Expectancy2xCostPct: 0.10,
		CorrExisting:        0.4,
		WFE:                 0.8,
		HoldoutUsed:         false,
		OOSStart:            "2026-01-01",
		OOSEnd:              "2026-05-01",
		PBO:                 0.1,
		TrialsPrescreen:     1,
		TrialsGreedy:        1,
		TrialsCoord:         1,
		TrialsRounds:        1,
		VerifyOK:            boolPtr(true),
		ParetoOK:            boolPtr(true),
		WinRate:             55,
		ProfitFactor:        1.5,
	}
}

// TestAutoDecisionForNonFactor 核心判据：t_oos<0 驳回；t_oos≥3 且 DSR≥0.95 通过；其余跳过。
func TestAutoDecisionForNonFactor(t *testing.T) {
	cases := []struct {
		t, dsr float64
		action string
		reason string
	}{
		{3.5, 0.97, "approve", ""},
		{2.0, 0.99, "skip", "core_metric_below_gate"},
		{3.5, 0.90, "skip", "core_metric_below_gate"},
		{-0.1, 0.99, "reject", ""},
		{math.NaN(), 0.99, "skip", "skipped_no_metric"},
		{3.5, math.Inf(1), "skip", "skipped_no_metric"},
	}
	for _, c := range cases {
		act, reason := AutoDecisionForNonFactor(c.t, c.dsr)
		if act != c.action || reason != c.reason {
			t.Fatalf("AutoDecisionForNonFactor(%v,%v)=(%q,%q) want (%q,%q)", c.t, c.dsr, act, reason, c.action, c.reason)
		}
	}
}

// TestAutoDecisionForCandidate 唯一总入口：按 kind 分派，禁止跨指标混用。
func TestAutoDecisionForCandidate(t *testing.T) {
	if act, reason := AutoDecisionForCandidate(&store.Candidate{Kind: "factor", AvgExcess: 0.02}, &CandidateEvidence{TOOS: -5}); act != "approve" || reason != "" {
		t.Fatalf("factor 只看 B4 avg_excess: got %q %q", act, reason)
	}
	if act, _ := AutoDecisionForCandidate(&store.Candidate{Kind: "factor", AvgExcess: -0.02}, nil); act != "reject" {
		t.Fatalf("factor 负值应 reject: %q", act)
	}
	ev := validNonFactorEvidence()
	if act, reason := AutoDecisionForCandidate(&store.Candidate{Kind: "pattern"}, ev); act != "approve" || reason != "" {
		t.Fatalf("pattern 合格证据应 approve: %q %q", act, reason)
	}
	if act, reason := AutoDecisionForCandidate(&store.Candidate{Kind: "pattern"}, nil); act != "skip" || reason != "skipped_no_metric" {
		t.Fatalf("pattern 缺证据应 skipped_no_metric: %q %q", act, reason)
	}
	hold := *ev
	hold.HoldoutUsed = true
	if act, reason := AutoDecisionForCandidate(&store.Candidate{Kind: "pattern"}, &hold); act != "skip" || reason != "holdout_reused" {
		t.Fatalf("holdout reused 应跳过: %q %q", act, reason)
	}
	cost := *ev
	cost.Expectancy2xCostPct = 0
	if act, reason := AutoDecisionForCandidate(&store.Candidate{Kind: "pattern"}, &cost); act != "reject" || reason != "cost_2x_negative" {
		t.Fatalf("2x 成本转负应 reject: %q %q", act, reason)
	}
	if act, reason := AutoDecisionForCandidate(&store.Candidate{Kind: "weights"}, &CandidateEvidence{IncSharpe: 0.2, IncIR: 0.1}); act != "approve" || reason != "" {
		t.Fatalf("weights 增量 Sharpe/IR 应通过: %q %q", act, reason)
	}
	if act, reason := AutoDecisionForCandidate(&store.Candidate{Kind: "d1rule"}, &CandidateEvidence{RankICt: 3.5, ICIR: 0.8}); act != "approve" || reason != "" {
		t.Fatalf("d1rule Rank IC 应通过: %q %q", act, reason)
	}
	if act, reason := AutoDecisionForCandidate(&store.Candidate{Kind: "depth"}, ev); act != "skip" || reason != "skipped_no_metric" {
		t.Fatalf("depth 无核心指标应跳过: %q %q", act, reason)
	}
}

// TestEvidenceGateFromTask G0–G7 逐关变异：任一硬门槛不过都必须 skip/reject 并给细因。
func TestEvidenceGateFromTask(t *testing.T) {
	base := validNonFactorEvidence()
	basis := base.AdjBasisCurrent
	if act, reason := EvidenceGateFromTask(base, basis, 0); act != "approve" || reason != "" {
		t.Fatalf("基准证据应全过: %q %q", act, reason)
	}
	type mut struct {
		name   string
		change func(*CandidateEvidence)
		action string
		reason string
	}
	muts := []mut{
		{"basis", func(e *CandidateEvidence) { e.AdjBasisCurrent = "old-basis" }, "skip", "adj_basis_mismatch"},
		{"stale", func(e *CandidateEvidence) { e.StaleAdjBasis = true }, "skip", "adj_basis_mismatch"},
		{"fidelity", func(e *CandidateEvidence) { e.Fidelity = "unverified" }, "skip", "fidelity_undeclared"},
		{"low_sample", func(e *CandidateEvidence) { e.LowSample = 1 }, "skip", "insufficient_triggers"},
		{"n_oos", func(e *CandidateEvidence) { e.NOOS = 10 }, "skip", "insufficient_triggers"},
		{"window", func(e *CandidateEvidence) { e.OOSEnd = "2026-01-15" }, "skip", "insufficient_triggers"},
		{"wfe", func(e *CandidateEvidence) { e.WFE = 0.2 }, "skip", "walk_forward_missing"},
		{"holdout", func(e *CandidateEvidence) { e.HoldoutUsed = true }, "skip", "holdout_reused"},
		{"verify", func(e *CandidateEvidence) { e.VerifyOK = boolPtr(false) }, "skip", "verify_mismatch"},
		{"cost2x", func(e *CandidateEvidence) { e.Expectancy2xCostPct = -0.01 }, "reject", "cost_2x_negative"},
		{"t_neg", func(e *CandidateEvidence) { e.TOOS = -0.5 }, "reject", "core_metric_below_gate"},
		{"pbo", func(e *CandidateEvidence) { e.PBO = 0.9 }, "skip", "pbo_reject"},
		{"bonf", func(e *CandidateEvidence) { e.PValueBonf = 0.2 }, "skip", "mcc_not_significant"},
		{"calmar", func(e *CandidateEvidence) { e.CalmarOOS = 0.1 }, "skip", "pareto_gate_failed"},
		{"pareto_flag", func(e *CandidateEvidence) { e.ParetoOK = boolPtr(false) }, "skip", "pareto_gate_failed"},
		{"corr", func(e *CandidateEvidence) { e.CorrExisting = 0.95; e.IncSharpe = 0 }, "skip", "redundant_correlation"},
		{"dsr", func(e *CandidateEvidence) { e.DSROOS = 0.90 }, "skip", "core_metric_below_gate"},
		{"demoted", func(e *CandidateEvidence) { e.DemotedDisabled = true }, "skip", "demoted_disabled"},
	}
	for _, m := range muts {
		ev := *base
		m.change(&ev)
		act, reason := EvidenceGateFromTask(&ev, basis, 0)
		if act != m.action || reason != m.reason {
			t.Fatalf("%s: got (%q,%q) want (%q,%q)", m.name, act, reason, m.action, m.reason)
		}
	}
	if act, reason := EvidenceGateFromTask(nil, basis, 0); act != "skip" || reason != "evidence_stale" {
		t.Fatalf("nil evidence should skip evidence_stale: %q %q", act, reason)
	}
}
