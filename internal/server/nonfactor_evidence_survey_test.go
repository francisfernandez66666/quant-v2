package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/store"
)

// TestResearchCandidatesExposeNonFactorEvidence §NONFACTOR-CORE-METRIC（2026-12-28）：
// 候选列表必须透出非因子回放证据包（evidence + 顶层 t_oos/dsr_oos/n_oos），
// 畸形 JSON / 串候选证据一律 fail-closed 不伪造。
func TestResearchCandidatesExposeNonFactorEvidence(t *testing.T) {
	s, db, _ := newTestResearchServer(t)
	id, err := db.SaveCandidate(&store.Candidate{
		Kind: "pattern", Status: "proposed", Factors: `[{"factor":"Drawdown20","min":0.15,"max":0.30}]`,
		Weights: "{}", Horizon: 5, Params: `{"start":"20230801"}`,
	})
	if err != nil || id <= 0 {
		t.Fatalf("SaveCandidate: id=%d err=%v", id, err)
	}
	ev := map[string]any{
		"candidate_id": id, "t_oos": 3.6, "dsr_oos": 0.97, "n_oos": 80,
		"expectancy_oos_pct": 1.25, "expectancy_2x_cost_pct": 0.4,
		"wfe": 0.8, "tested_combos": 12, "adj_basis_current": "hfq-forward-fill-2:dv=x",
	}
	raw, _ := json.Marshal(ev)
	tid, err := db.EnqueueResearchTask(&store.ResearchTask{
		Type: store.TaskBacktestStrategy, RefID: id, Status: store.TaskQueued,
		Priority: "high",
	})
	if err != nil || tid <= 0 {
		t.Fatalf("EnqueueResearchTask: tid=%d err=%v", tid, err)
	}
	if err := db.UpdateTaskRunState(tid, store.TaskDone, "done", 3.6, string(raw), ""); err != nil {
		t.Fatalf("UpdateTaskRunState: %v", err)
	}

	// list 调候选读面并断言 200，返回单条候选对象供字段检查。
	list := func() map[string]any {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/research/candidates", nil)
		s.handleResearchCandidates(rr, req)
		if rr.Code != 200 {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		cands, _ := body["candidates"].([]any)
		if len(cands) != 1 {
			t.Fatalf("candidates=%v", body["candidates"])
		}
		return cands[0].(map[string]any)
	}
	c := list()
	if c["backtest_result_kind"] != "evidence" {
		t.Fatalf("backtest_result_kind=%v", c["backtest_result_kind"])
	}
	evm, ok := c["evidence"].(map[string]any)
	if !ok || evm["t_oos"] != 3.6 || evm["dsr_oos"] != 0.97 {
		t.Fatalf("evidence=%v", c["evidence"])
	}
	if c["t_oos"] != 3.6 || c["dsr_oos"] != 0.97 || c["n_oos"] != float64(80) {
		t.Fatalf("top-level core metrics missing: t=%v dsr=%v n=%v", c["t_oos"], c["dsr_oos"], c["n_oos"])
	}

	// 串候选证据（candidate_id 非本候选项）必须 fail-closed 不透出 evidence。
	id2, err := db.SaveCandidate(&store.Candidate{Kind: "pattern", Status: "proposed", Factors: "[]", Weights: "{}", Horizon: 5})
	if err != nil {
		t.Fatal(err)
	}
	bad := map[string]any{"candidate_id": id, "t_oos": 9.9, "dsr_oos": 0.99}
	rawBad, _ := json.Marshal(bad)
	tid2, err := db.EnqueueResearchTask(&store.ResearchTask{Type: store.TaskBacktestStrategy, RefID: id2, Status: store.TaskQueued, Priority: "high"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateTaskRunState(tid2, store.TaskDone, "done", 9.9, string(rawBad), ""); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	s.handleResearchCandidates(rr, httptest.NewRequest(http.MethodGet, "/api/research/candidates", nil))
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for _, rawC := range body["candidates"].([]any) {
		m := rawC.(map[string]any)
		if int64(m["id"].(float64)) == id2 && m["evidence"] != nil {
			t.Fatalf("串候选证据不应透出: %v", m["evidence"])
		}
	}
}

func TestParseCandidateEvidenceFailClosed(t *testing.T) {
	if parseCandidateEvidence("") != nil || parseCandidateEvidence("胜率 55%") != nil {
		t.Fatal("legacy text must not be evidence")
	}
	if parseCandidateEvidence(`{"candidate_id":1}`) != nil {
		t.Fatal("object without t_oos/dsr_oos must be rejected")
	}
	if parseCandidateEvidence(`{"t_oos":`) != nil {
		t.Fatal("malformed JSON must be rejected")
	}
	if ev := parseCandidateEvidence(`{"t_oos":0,"dsr_oos":0}`); ev == nil {
		t.Fatal("zero t/DSR evidence must still be recognized")
	}
}

// TestStrategySurveyEndpointReadOnly §STRATEGY-SURVEY-UI：只读返回最新 strategy_survey.json，
// 缺失 404 / 合法 200 / 损坏 500，fail-closed 不伪造空壳。
func TestStrategySurveyEndpointReadOnly(t *testing.T) {
	s, _, dir := newTestResearchServer(t)
	rr := httptest.NewRecorder()
	s.handleStrategySurvey(rr, httptest.NewRequest(http.MethodGet, "/api/research/strategy-survey", nil))
	if rr.Code != 404 {
		t.Fatalf("missing file status=%d want 404", rr.Code)
	}
	sub := filepath.Join(dir, "reports", "adj-rerun-20261227")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	art := `{"generated_at":"2026-12-28T17:16:33+08:00","unhealthy":25,"records":[{"id":"fac_1","kind":"factor","verdict":"ok"}]}`
	if err := os.WriteFile(filepath.Join(sub, "strategy_survey.json"), []byte(art), 0o644); err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	s.handleStrategySurvey(rr, httptest.NewRequest(http.MethodGet, "/api/research/strategy-survey", nil))
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"unhealthy":25`) {
		t.Fatalf("valid file status=%d body=%s", rr.Code, rr.Body.String())
	}
	// 损坏 JSON fail-closed
	if err := os.WriteFile(filepath.Join(sub, "strategy_survey.json"), []byte(`{"records":`), 0o644); err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	s.handleStrategySurvey(rr, httptest.NewRequest(http.MethodGet, "/api/research/strategy-survey", nil))
	if rr.Code != 500 {
		t.Fatalf("corrupt file status=%d want 500", rr.Code)
	}
}
