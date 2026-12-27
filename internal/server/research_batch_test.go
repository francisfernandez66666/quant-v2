// research_batch_test.go §CAND-BATCH（§438）：候选批量端点行为测试。
// 覆盖坏参 400、逐条结果/部分失败、一次热重载、灰度仅 factor/pattern、与单条审批同语义。
package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"quant-trading-v2/internal/store"
)

// batchTestCandidate 在测试库种入指定 kind/status 的候选并返回 ID。
func batchTestCandidate(t *testing.T, db *store.DB, kind, status, factors, weights string) int64 {
	t.Helper()
	id, err := db.SaveCandidate(&store.Candidate{
		Kind: kind, Status: status, Factors: factors, Weights: weights, Horizon: 5,
	})
	if err != nil || id <= 0 {
		t.Fatalf("SaveCandidate kind=%s: id=%d err=%v", kind, id, err)
	}
	return id
}

// callBatch 直接调用批量 handler 并返回响应记录器。
func callBatch(s *Server, body string) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/research/candidates/batch", strings.NewReader(body))
	s.handleResearchCandidatesBatch(rr, req)
	return rr
}

// TestResearchCandidatesBatch 覆盖 D3–D6：
// 坏参 400；逐条汇总 + 部分失败不回滚；reload 只触发一次；
// 灰度对非 factor/pattern 逐条 skipped 不整批 400；批量与单条审批同语义。
func TestResearchCandidatesBatch(t *testing.T) {
	t.Run("bad_params_400", func(t *testing.T) {
		s, _, _ := newTestResearchServer(t)
		cases := []string{
			`{"action":"approve","ids":[]}`,
			`{"action":"approve","ids":[0]}`,
			`{"action":"approve","ids":[-1]}`,
			`{"action":"approve","ids":[1,1]}`,
			`{"action":"unknown","ids":[1]}`,
			`{"action":"approve","ids":[` + strings.Repeat("1,", 51) + `1]}`,
			`{bad json`,
		}
		for _, body := range cases {
			rr := callBatch(s, body)
			if rr.Code != 400 {
				t.Fatalf("坏参应 400，body=%s code=%d resp=%s", body, rr.Code, rr.Body.String())
			}
		}
		// 研究库未接入 503。
		s2 := &Server{}
		if rr := callBatch(s2, `{"action":"approve","ids":[1]}`); rr.Code != 503 {
			t.Fatalf("未接入研究库应 503, got %d", rr.Code)
		}
	})

	t.Run("approve_partial_failure_single_reload", func(t *testing.T) {
		s, db, _ := newTestResearchServer(t)
		reloads := 0
		s.libraryReloadHook = func() error { reloads++; return nil }
		// 两条合法 factor（成功且都要求 reload）+ 一条不存在 ID（failed）→ 部分失败不回滚。
		f1 := batchTestCandidate(t, db, "factor", store.CandProposed, `["Mom20"]`,
			`{"weights":{"Mom20":1},"directions":{"Mom20":1},"buy_threshold":70}`)
		f2 := batchTestCandidate(t, db, "factor", store.CandProposed, `["EP_ttm"]`,
			`{"weights":{"EP_ttm":1},"directions":{"EP_ttm":1},"buy_threshold":70}`)
		body, _ := json.Marshal(map[string]any{"action": "approve", "ids": []int64{f1, 999999, f2}})
		rr := callBatch(s, string(body))
		if rr.Code != 200 {
			t.Fatalf("批量 approve 应 200，code=%d body=%s", rr.Code, rr.Body.String())
		}
		var resp struct {
			Action         string `json:"action"`
			Requested      int    `json:"requested"`
			Succeeded      int    `json:"succeeded"`
			Failed         int    `json:"failed"`
			Skipped        int    `json:"skipped"`
			ReloadRequired bool   `json:"reload_required"`
			Results        []struct {
				ID             int64  `json:"id"`
				Status         string `json:"status"`
				OldStatus      string `json:"old_status"`
				NewStatus      string `json:"new_status"`
				ReloadRequired bool   `json:"reload_required"`
				Error          string `json:"error"`
			} `json:"results"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("解析响应失败: %v", err)
		}
		if resp.Action != "approve" || resp.Requested != 3 || resp.Succeeded != 2 || resp.Failed != 1 || resp.Skipped != 0 || !resp.ReloadRequired {
			t.Fatalf("汇总不符: %+v", resp)
		}
		if len(resp.Results) != 3 {
			t.Fatalf("results 长度=%d 期望 3", len(resp.Results))
		}
		if resp.Results[1].ID != 999999 || resp.Results[1].Status != "failed" || resp.Results[1].Error == "" {
			t.Fatalf("失败项未如实回报: %+v", resp.Results[1])
		}
		if reloads != 1 {
			t.Fatalf("批量应只触发一次热重载，got %d", reloads)
		}
		// 部分失败不回滚已成功项；批量与单条审批同语义（status=applied, decision_source=manual）。
		for _, id := range []int64{f1, f2} {
			c, err := db.CandidateByID(id)
			if err != nil || c.Status != store.CandApplied || c.DecisionSource != "manual" || c.ManualDecidedAt == "" {
				t.Fatalf("候选 #%d 批量审批后状态不符: %+v err=%v", id, c, err)
			}
		}
	})

	t.Run("grayscale_skips_non_factor_pattern", func(t *testing.T) {
		s, db, _ := newTestResearchServer(t)
		wid := batchTestCandidate(t, db, "weights", store.CandProposed, `["Mom20"]`, `{"Mom20":1}`)
		fid := batchTestCandidate(t, db, "factor", store.CandProposed, `["Mom20"]`,
			`{"weights":{"Mom20":1},"directions":{"Mom20":1},"buy_threshold":70}`)
		body, _ := json.Marshal(map[string]any{"action": "grayscale", "ids": []int64{wid, fid}})
		rr := callBatch(s, string(body))
		if rr.Code != 200 {
			t.Fatalf("批量 grayscale 应 200，code=%d body=%s", rr.Code, rr.Body.String())
		}
		var resp struct {
			Succeeded int `json:"succeeded"`
			Skipped   int `json:"skipped"`
			Results   []struct {
				ID     int64  `json:"id"`
				Status string `json:"status"`
				Reason string `json:"reason"`
			} `json:"results"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("解析响应失败: %v", err)
		}
		if resp.Succeeded != 1 || resp.Skipped != 1 || len(resp.Results) != 2 {
			t.Fatalf("灰度汇总不符: %+v", resp)
		}
		if resp.Results[0].ID != wid || resp.Results[0].Status != "skipped" || resp.Results[0].Reason != "grayscale_only_factor_pattern" {
			t.Fatalf("weights 灰度应逐条 skipped: %+v", resp.Results[0])
		}
		if resp.Results[1].ID != fid || resp.Results[1].Status != "ok" {
			t.Fatalf("factor 灰度应成功: %+v", resp.Results[1])
		}
		if c, _ := db.CandidateByID(fid); c.Status != "grayscale" {
			t.Fatalf("factor 灰度后状态=%s", c.Status)
		}
		if c, _ := db.CandidateByID(wid); c.Status != store.CandProposed {
			t.Fatalf("weights 灰度被跳过状态不应变: %s", c.Status)
		}
	})

	t.Run("backtest_routes_by_kind", func(t *testing.T) {
		s, db, _ := newTestResearchServer(t)
		fid := batchTestCandidate(t, db, "factor", store.CandProposed, `["Mom20"]`, `{}`)
		pid := batchTestCandidate(t, db, "pattern", store.CandProposed, `[{"factor":"Brk20","min":0.5,"max":1.5}]`, `{}`)
		body, _ := json.Marshal(map[string]any{"action": "backtest", "ids": []int64{fid, pid}})
		rr := callBatch(s, string(body))
		if rr.Code != 200 {
			t.Fatalf("批量 backtest 应 200，code=%d body=%s", rr.Code, rr.Body.String())
		}
		var resp struct {
			Succeeded int `json:"succeeded"`
			Results   []struct {
				ID       int64  `json:"id"`
				Status   string `json:"status"`
				TaskID   int64  `json:"task_id"`
				TaskStat string `json:"task_status"`
			} `json:"results"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("解析响应失败: %v", err)
		}
		if resp.Succeeded != 2 || len(resp.Results) != 2 {
			t.Fatalf("回测汇总不符: %+v", resp)
		}
		tf, err := db.LatestTaskByRef(store.TaskBacktestCandidate, fid)
		if err != nil || tf == nil {
			t.Fatalf("factor 回测任务缺失: %+v err=%v", tf, err)
		}
		tp, err := db.LatestTaskByRef(store.TaskBacktestStrategy, pid)
		if err != nil || tp == nil {
			t.Fatalf("pattern 回测任务缺失: %+v err=%v", tp, err)
		}
		if !strings.Contains(tp.Payload, `"candidate_id"`) || !strings.Contains(tp.Payload, `"pattern"`) {
			t.Fatalf("pattern payload 不符: %s", tp.Payload)
		}
	})

	t.Run("reject_matches_single_semantics", func(t *testing.T) {
		s, db, _ := newTestResearchServer(t)
		s.libraryReloadHook = func() error { return nil }
		// 单条 reject 一条，批量 reject 另一条，核对 status/decision_source 同语义。
		single := batchTestCandidate(t, db, "factor", store.CandProposed, `["Mom20"]`, `{}`)
		batch := batchTestCandidate(t, db, "factor", store.CandProposed, `["Mom20"]`, `{}`)
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/research/candidates/"+itoa(single)+"/reject", nil)
		req.SetPathValue("id", itoa(single))
		s.handleResearchReject(rr, req)
		if rr.Code != 200 {
			t.Fatalf("单条 reject code=%d body=%s", rr.Code, rr.Body.String())
		}
		body, _ := json.Marshal(map[string]any{"action": "reject", "ids": []int64{batch}})
		rr2 := callBatch(s, string(body))
		if rr2.Code != 200 {
			t.Fatalf("批量 reject code=%d body=%s", rr2.Code, rr2.Body.String())
		}
		c1, _ := db.CandidateByID(single)
		c2, _ := db.CandidateByID(batch)
		if c1.Status != store.CandRejected || c2.Status != store.CandRejected ||
			c1.DecisionSource != "manual" || c2.DecisionSource != "manual" ||
			c1.ManualDecidedAt == "" || c2.ManualDecidedAt == "" {
			t.Fatalf("批量与单条 reject 语义不一致: single=%+v batch=%+v", c1, c2)
		}
	})
}
