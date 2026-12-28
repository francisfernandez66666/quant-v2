package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"quant-trading-v2/internal/store"
)

// TestBacktestJobResultKindNeverTreatsTOOSAsExcess §BACKTEST-JOB-T-OOS-LABEL：
// 回测任务表/任务状态接口必须按 result_num_kind 分家：证据包 t_oos 绝不进入 avg_excess，
// 真实 B4 超额不变，串候选 fail-closed，畸形/旧摘要文本不崩不伪造。
func TestBacktestJobResultKindNeverTreatsTOOSAsExcess(t *testing.T) {
	s, db, _ := newTestResearchServer(t)

	// 建一个 pattern 候选，供任务绑定 candidate_id（§447 同源证据归属）。
	cid, err := db.SaveCandidate(&store.Candidate{
		Kind: "pattern", Status: "proposed", Factors: `[]`, Weights: "{}", Horizon: 5,
	})
	if err != nil || cid <= 0 {
		t.Fatalf("SaveCandidate: cid=%d err=%v", cid, err)
	}
	mkTask := func(refID int64, typ, resultText string, resultNum float64, payload string) {
		t.Helper()
		if payload == "" {
			payload = `{"kind":"pattern","candidate_id":` + strconv.FormatInt(refID, 10) + `}`
		}
		tid, err := db.EnqueueResearchTask(&store.ResearchTask{
			Type: typ, RefID: refID, Status: store.TaskQueued, Priority: "high", Payload: payload,
		})
		if err != nil || tid <= 0 {
			t.Fatalf("EnqueueResearchTask: tid=%d err=%v", tid, err)
		}
		if err := db.UpdateTaskRunState(tid, store.TaskDone, "done", resultNum, resultText, ""); err != nil {
			t.Fatalf("UpdateTaskRunState: %v", err)
		}
	}
	// 读取任务列表接口，按 candidate_id 定位目标任务（列表顺序不保证按创建序）。
	listJob := func(refID int64) map[string]any {
		rr := httptest.NewRecorder()
		s.handleBacktestList(rr, httptest.NewRequest(http.MethodGet, "/api/research/backtest/list", nil))
		if rr.Code != 200 {
			t.Fatalf("list status=%d body=%s", rr.Code, rr.Body.String())
		}
		var body struct {
			Jobs []map[string]any `json:"jobs"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal list: %v", err)
		}
		for _, j := range body.Jobs {
			if j["candidate_id"] == float64(refID) {
				return j
			}
		}
		t.Fatalf("jobs 中未见 candidate_id=%d: %v", refID, body.Jobs)
		return nil
	}

	// T1 任务列表：证据包 t_oos=0.8375 不得出现在 avg_excess。
	ev208 := map[string]any{"candidate_id": cid, "t_oos": 0.8375, "dsr_oos": 1.0, "n_oos": 2}
	raw208, _ := json.Marshal(ev208)
	mkTask(cid, store.TaskBacktestStrategy, string(raw208), 0.8375, "")
	job := listJob(cid)
	if job["avg_excess"] != float64(0) {
		t.Fatalf("T1 avg_excess=%v，t_oos 不得当超额", job["avg_excess"])
	}
	if job["result_num_kind"] != "t_oos" || job["t_oos"] != 0.8375 {
		t.Fatalf("T1 kind=%v t_oos=%v", job["result_num_kind"], job["t_oos"])
	}

	// T2 任务状态接口：同一任务返回相同口径三字段。
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/research/backtest/"+strconv.FormatInt(cid, 10), nil)
	req.SetPathValue("id", strconv.FormatInt(cid, 10))
	s.handleBacktestStatus(rr, req)
	if rr.Code != 200 {
		t.Fatalf("T2 status=%d body=%s", rr.Code, rr.Body.String())
	}
	var st map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &st); err != nil {
		t.Fatalf("T2 unmarshal: %v", err)
	}
	if st["avg_excess"] != float64(0) || st["result_num_kind"] != "t_oos" || st["t_oos"] != 0.8375 {
		t.Fatalf("T2 status=%v", st)
	}

	// T3 t_oos=0 存量形态：指针非空，result_num_kind 仍为 t_oos，avg_excess=0。
	cid2, err := db.SaveCandidate(&store.Candidate{Kind: "pattern", Status: "proposed", Factors: `[]`, Weights: "{}", Horizon: 5})
	if err != nil {
		t.Fatal(err)
	}
	rawZero, _ := json.Marshal(map[string]any{"candidate_id": cid2, "t_oos": 0, "n_oos": 1})
	mkTask(cid2, store.TaskBacktestStrategy, string(rawZero), 0, "")
	job = listJob(cid2)
	if job["avg_excess"] != float64(0) || job["result_num_kind"] != "t_oos" {
		t.Fatalf("T3 kind=%v avg=%v", job["result_num_kind"], job["avg_excess"])
	}
	if v, ok := job["t_oos"]; !ok || v != float64(0) {
		t.Fatalf("T3 t_oos 缺省或错值: %v ok=%v", v, ok)
	}

	// T4 真 B4 超额不误伤：result_num_kind=avg_excess 且没有 t_oos 字段。
	cid3, err := db.SaveCandidate(&store.Candidate{Kind: "weights", Status: "proposed", Factors: `[]`, Weights: "{}", Horizon: 5})
	if err != nil {
		t.Fatal(err)
	}
	mkTask(cid3, store.TaskBacktestCandidate, "平均超额=0.0312", 0.0312, `{"h":5}`)
	job = listJob(cid3)
	if job["avg_excess"] != 0.0312 || job["result_num_kind"] != "avg_excess" {
		t.Fatalf("T4 job=%v", job)
	}
	if _, has := job["t_oos"]; has {
		t.Fatalf("T4 真超额不应带 t_oos: %v", job)
	}

	// T5 串候选 fail-closed：证件包 candidate_id 指向别的候选。
	cid4, err := db.SaveCandidate(&store.Candidate{Kind: "pattern", Status: "proposed", Factors: `[]`, Weights: "{}", Horizon: 5})
	if err != nil {
		t.Fatal(err)
	}
	rawOther, _ := json.Marshal(map[string]any{"candidate_id": cid + 99999, "t_oos": 9.9, "dsr_oos": 0.99})
	mkTask(cid4, store.TaskBacktestStrategy, string(rawOther), 9.9, "")
	job = listJob(cid4)
	if job["avg_excess"] != float64(0) || job["result_num_kind"] != "evidence_mismatch" {
		t.Fatalf("T5 job=%v", job)
	}
	if _, has := job["t_oos"]; has {
		t.Fatalf("T5 evidence_mismatch 不应带 t_oos: %v", job)
	}

	// T6 畸形/旧摘要文本：按 avg_excess 原样透出，不崩不伪造。
	cid5, err := db.SaveCandidate(&store.Candidate{Kind: "weights", Status: "proposed", Factors: `[]`, Weights: "{}", Horizon: 5})
	if err != nil {
		t.Fatal(err)
	}
	mkTask(cid5, store.TaskBacktestCandidate, "胜率 55.2%", 0.0211, `{"h":5}`)
	job = listJob(cid5)
	if job["avg_excess"] != 0.0211 || job["result_num_kind"] != "avg_excess" {
		t.Fatalf("T6 job=%v", job)
	}
}
