// mte_preflight_test.go §TQ-MTE-CONTROL（2026-12-30）：自动审批前置闸与兼容性测试。
// English: MTE preflight fail-closed, kind dispatch preservation and legacy evidence compat.
package main

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

// TestMTEPreflightFailsClosed legacy summary/缺 spec hash/缺 N_eff/缺签名/密钥不可用/错误概率
// 均 skip mte_not_checked，不调用 approve/apply。
func TestMTEPreflightFailsClosed(t *testing.T) {
	patternFactors := `[{"factor":"RDRatio","min":1}]`
	cases := []struct {
		name string
		mut  func(f *autoAdjFixture, ev *research.CandidateEvidence)
	}{
		{
			name: "legacy_summary",
			mut: func(f *autoAdjFixture, ev *research.CandidateEvidence) {
				ev.ResearchContractID = ""
				ev.NEff = nil
				ev.HighWaterBar = nil
				ev.MTEChecked = nil
				ev.SealedEvaluated = nil
			},
		},
		{
			name: "missing_neff",
			mut:  func(f *autoAdjFixture, ev *research.CandidateEvidence) { ev.NEff = nil },
		},
		{
			name: "missing_contract",
			mut:  func(f *autoAdjFixture, ev *research.CandidateEvidence) { ev.ResearchContractID = "" },
		},
		{
			name: "mte_checked_false",
			mut: func(f *autoAdjFixture, ev *research.CandidateEvidence) {
				v := false
				ev.MTEChecked = &v
			},
		},
		{
			name: "sealed_evaluated_false",
			mut: func(f *autoAdjFixture, ev *research.CandidateEvidence) {
				v := false
				ev.SealedEvaluated = &v
			},
		},
		{
			name: "wrong_dsr_probability",
			mut:  func(f *autoAdjFixture, ev *research.CandidateEvidence) { ev.DSROOS = 0.50 },
		},
		{
			name: "missing_signature",
			mut:  func(f *autoAdjFixture, ev *research.CandidateEvidence) { ev.ResearchContractID = "no-such-contract" },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := seedAutoAdjFixture(t, true, "ok", "ok")
			id := f.seedNonFactorCandidate(t, "pattern", patternFactors, func(ev *research.CandidateEvidence) {
				tc.mut(f, ev)
			})
			sum, err := runAutoAdjudicate(f.db, autoAdjudicateOptions{DataDir: f.dir})
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			found := false
			for _, it := range sum.Items {
				if it.CandidateID != id {
					continue
				}
				found = true
				if it.Action != store.AutoActSkipped || it.Reason != "mte_not_checked" {
					t.Fatalf("期望 skip mte_not_checked: %+v", it)
				}
			}
			if !found {
				t.Fatalf("未找到候选 #%d 结果", id)
			}
			c, _ := f.db.CandidateByID(id)
			if c.Status != store.CandProposed || c.DecisionSource == "auto" && c.AutoDecision == store.CandAutoApproved {
				t.Fatalf("fail-closed 不得推进候选: %+v", c)
			}
		})
	}
}

// TestMTEPreflightBadReceiptSignature 签名无效/缺失的密封回执必须 fail-closed。
func TestMTEPreflightBadReceiptSignature(t *testing.T) {
	f := seedAutoAdjFixture(t, true, "ok", "ok")
	id, err := f.db.SaveCandidate(&store.Candidate{
		Kind: "pattern", Status: store.CandProposed, Factors: `[{"factor":"RDRatio","min":1}]`,
		Weights: "{}", Params: "{}", Horizon: 5,
	})
	if err != nil {
		t.Fatalf("SaveCandidate: %v", err)
	}
	contract := "contract-badsig"
	specHash := "spec-" + contract
	datasetHash := "dataset-" + contract
	lockedAt := "2026-12-30 10:00:00"
	if err := f.db.LockTrialSpecs(contract, []store.TrialSpec{{
		ResearchContractID: contract, SpecHash: specHash, DatasetHash: datasetHash,
		LockedAt: lockedAt,
	}}, lockedAt); err != nil {
		t.Fatalf("LockTrialSpecs: %v", err)
	}
	if err := f.db.AppendTrialResult(store.TrialResult{
		TrialID: "trial-" + contract, ResearchContractID: contract, SpecHash: specHash,
		ReturnVectorHash: "ret-" + contract, Status: "ok", CreatedAt: lockedAt,
	}); err != nil {
		t.Fatalf("AppendTrialResult: %v", err)
	}
	nEff := 1
	hw := 0.97
	if err := f.db.CASUpdateMTEState(contract, &nEff, &hw, "trial-"+contract, "", lockedAt); err != nil {
		t.Fatalf("CASUpdateMTEState: %v", err)
	}
	row := store.SealedReceiptRow{
		SealedSetID: "set-" + contract, ResearchContractID: contract,
		SpecManifestHash: "manifest-" + contract, DatasetHash: datasetHash,
		RunnerSHA: "runner", OOSHash: "oos", SealedPass: true, ReasonCode: "ok",
		Signature: "deadbeef", EvaluatedAt: "2026-12-30 11:00:00",
	}
	if err := f.db.RecordSealedReceipt(row, "2026-12-30 11:00:00"); err != nil {
		t.Fatalf("RecordSealedReceipt: %v", err)
	}
	okTrue := true
	ev := &research.CandidateEvidence{
		CandidateID: id, ResearchContractID: contract, NEff: &nEff, HighWaterBar: &hw,
		MTEChecked: &okTrue, SealedEvaluated: &okTrue,
		AdjBasisCurrent: f.basis.Tag, WindowStart: "2025-07-01", WindowEnd: "2026-06-30",
		NOOS: 80, MinTriggers: research.EvidenceMinTriggers, ExpectancyOOSPct: 0.2,
		TOOS: 3.6, DSROOS: research.DSRProbabilityFromNEff(2.5, 1, 80, 0, 3),
		TestedCombos: 5, PValueBonf: 0.01, SharpeOOS: 2.5, MDDOOS: 8, CalmarOOS: 1.2,
		Expectancy2xCostPct: 0.12, CorrExisting: 0.3, WFE: 0.8,
		OOSStart: "2026-01-01", OOSEnd: "2026-05-01", PBO: 0.1,
		TrialsPrescreen: 1, TrialsGreedy: 1, TrialsCoord: 1, TrialsRounds: 1,
		VerifyOK: &okTrue, ParetoOK: &okTrue, WinRate: 55, ProfitFactor: 1.5,
	}
	body, _ := json.Marshal(ev)
	if _, terr := f.db.EnqueueResearchTask(&store.ResearchTask{
		Type: store.TaskBacktestStrategy, RefID: id, Status: store.TaskDone,
		ResultNum: ev.TOOS, ResultText: string(body), Payload: `{}`,
	}); terr != nil {
		t.Fatalf("EnqueueResearchTask: %v", terr)
	}
	sum, err := runAutoAdjudicate(f.db, autoAdjudicateOptions{DataDir: f.dir})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(sum.Items) != 1 || sum.Items[0].Action != store.AutoActSkipped || sum.Items[0].Reason != "mte_not_checked" {
		t.Fatalf("坏签名回执必须 skip mte_not_checked: %+v", sum.Items)
	}
	// 公钥不可用同样 fail-closed。
	t.Setenv("RESEARCH_SEALED_PUBKEY", filepath.Join(t.TempDir(), "missing.pub"))
	if why := autoAdjudicateNonFactorIneligible(f.db, mustCandidate(t, f.db, id), f.basis, ""); why != "mte_not_checked" {
		t.Fatalf("公钥缺失应 mte_not_checked: %q", why)
	}
}

func mustCandidate(t *testing.T, db *store.DB, id int64) *store.Candidate {
	t.Helper()
	c, err := db.CandidateByID(id)
	if err != nil || c == nil {
		t.Fatalf("CandidateByID(%d): %v", id, err)
	}
	return c
}

// TestP0AutoKindDispatchPreserved pattern/weights/d1rule 先跑 MTE Preflight 再各自原指标；
// factor/B4 指标路径与既有一致（不走 MTE）。
func TestP0AutoKindDispatchPreserved(t *testing.T) {
	f := seedAutoAdjFixture(t, true, "ok", "ok")
	patternID := f.seedNonFactorCandidate(t, "pattern", `[{"factor":"RDRatio","min":1}]`, nil)
	weightsID := f.seedNonFactorCandidate(t, "weights", `[]`, func(ev *research.CandidateEvidence) {
		ev.IncSharpe = 0.4
		ev.IncIR = 0.6
	})
	d1ID := f.seedNonFactorCandidate(t, "d1rule", `[]`, func(ev *research.CandidateEvidence) {
		ev.RankICt = 3.5
		ev.ICIR = 0.8
	})
	factorID := f.seedProofCandidate(t, "factor", 0.02, "")
	noMTEID := f.seedNonFactorCandidate(t, "pattern", `[{"factor":"RDRatio","min":1}]`, func(ev *research.CandidateEvidence) {
		ev.NEff = nil
		ev.NOOS = 5 // 指标本身也不合格，但必须优先报 mte_not_checked
	})
	sum, err := runAutoAdjudicate(f.db, autoAdjudicateOptions{DataDir: f.dir})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	byID := map[int64]autoAdjudicateItem{}
	for _, it := range sum.Items {
		byID[it.CandidateID] = it
	}
	if it := byID[patternID]; it.Action != store.AutoActApplied {
		t.Fatalf("pattern 合格应 applied: %+v", it)
	}
	if it := byID[weightsID]; it.Action != store.AutoActApplied {
		t.Fatalf("weights 合格应 applied: %+v", it)
	}
	if it := byID[d1ID]; it.Action != store.AutoActApproved {
		t.Fatalf("d1rule 合格应 approved: %+v", it)
	}
	if it := byID[factorID]; it.Action != store.AutoActApplied {
		t.Fatalf("factor/B4 路径应保持 applied: %+v", it)
	}
	if it := byID[noMTEID]; it.Action != store.AutoActSkipped || it.Reason != "mte_not_checked" {
		t.Fatalf("MTE 缺失必须先于指标阻断: %+v", it)
	}
}

// TestLegacyEvidenceCompat 老 EVIDENCE_JSON 能解码展示，自动审批只 skip mte_not_checked；
// 手动审批路径仍兼容可用。
func TestLegacyEvidenceCompat(t *testing.T) {
	legacy := `{"candidate_id":7,"adj_basis_current":"tag","n_oos":80,"expectancy_oos_pct":0.2,` +
		`"t_oos":3.6,"dsr_oos":0.97,"tested_combos":1,"wfe":0.8,"holdout_used":false}`
	var ev research.CandidateEvidence
	if err := json.Unmarshal([]byte(legacy), &ev); err != nil {
		t.Fatalf("旧证据包解码失败: %v", err)
	}
	if ev.TOOS != 3.6 || ev.DSROOS != 0.97 || ev.ResearchContractID != "" ||
		ev.NEff != nil || ev.HighWaterBar != nil || ev.MTEChecked != nil || ev.SealedEvaluated != nil {
		t.Fatalf("旧证据包兼容字段不符: %+v", ev)
	}
	f := seedAutoAdjFixture(t, true, "ok", "ok")
	id, err := f.db.SaveCandidate(&store.Candidate{
		Kind: "pattern", Status: store.CandProposed, Factors: `[{"factor":"RDRatio","min":1}]`,
		Weights: "{}", Params: "{}", Horizon: 5,
	})
	if err != nil {
		t.Fatalf("SaveCandidate: %v", err)
	}
	legacy = `{"candidate_id":` + itoaAutoAdj(id) + `,"adj_basis_current":"` + f.basis.Tag + `","n_oos":80,"min_triggers":30,"expectancy_oos_pct":0.2,"t_oos":3.6,"dsr_oos":0.97,"tested_combos":1,"p_value_bonf":0.01,"sharpe_oos":2.5,"mdd_oos":8,"calmar_oos":1.2,"expectancy_2x_cost_pct":0.12,"wfe":0.8,"holdout_used":false,"pbo":0.1,"oos_start":"2026-01-01","oos_end":"2026-05-01","win_rate":55,"profit_factor":1.5,"verify_ok":true,"pareto_ok":true}`
	if _, terr := f.db.EnqueueResearchTask(&store.ResearchTask{
		Type: store.TaskBacktestStrategy, RefID: id, Status: store.TaskDone,
		ResultNum: ev.TOOS, ResultText: legacy, Payload: `{}`,
	}); terr != nil {
		t.Fatalf("EnqueueResearchTask: %v", terr)
	}
	sum, err := runAutoAdjudicate(f.db, autoAdjudicateOptions{DataDir: f.dir})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(sum.Items) != 1 || sum.Items[0].Action != store.AutoActSkipped || sum.Items[0].Reason != "mte_not_checked" {
		t.Fatalf("旧证据包自动审批应 skip mte_not_checked: %+v", sum.Items)
	}
	// 手动审批仍可用（不因 MTE 缺失被阻断）。
	res, derr := research.DecideCandidate(f.db, f.dir, research.DecisionRequest{
		CandidateID: id, Action: research.DecisionApprove, Source: "manual",
	})
	if derr != nil {
		t.Fatalf("手动审批不应被 MTE 阻断: %v", derr)
	}
	if res.NewStatus != store.CandApplied {
		t.Fatalf("手动审批状态=%s 期望 applied", res.NewStatus)
	}
}
