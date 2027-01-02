// backtest_list_scheduler_20270102_test.go — §516 §QUEUE-REASON-UI 后端行为锁：
// /api/research/backtest/list 带 scheduler/scheduler_stale/busy_task，且旧形状 jobs 不变。
package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
)

func getBacktestList(t *testing.T, s *Server) map[string]any {
	t.Helper()
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/research/backtest/list", nil)
	s.handleBacktestList(rr, req)
	if rr.Code != 200 {
		t.Fatalf("backtest list code=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp
}

func TestBacktestListIncludesSchedulerReason(t *testing.T) {
	s, _, dir := newTestResearchServer(t)
	status := map[string]any{
		"ts":           float64(cntime.Now().Unix()),
		"enabled":      true,
		"busy":         true,
		"busy_task":    "#42(dataload)",
		"reason":       "槽位被非回测任务占用",
		"mem_avail_mb": 512,
	}
	raw, _ := json.Marshal(status)
	if err := os.WriteFile(filepath.Join(dir, "scheduler_status.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	resp := getBacktestList(t, s)
	if _, ok := resp["jobs"]; !ok {
		t.Fatal("jobs 字段必须保留（向后兼容）")
	}
	if resp["scheduler_stale"] != false {
		t.Fatalf("新快照 scheduler_stale 应 false, got %v", resp["scheduler_stale"])
	}
	sched, ok := resp["scheduler"].(map[string]any)
	if !ok || sched["reason"] != "槽位被非回测任务占用" {
		t.Fatalf("scheduler.reason 应透传, got %v", resp["scheduler"])
	}
	bt, ok := resp["busy_task"].(map[string]any)
	if !ok || bt["type"] != "dataload" || bt["is_backtest"] != false {
		t.Fatalf("busy_task 应为 dataload/非回测, got %v", resp["busy_task"])
	}
}

func TestBacktestListSchedulerMissingAndStale(t *testing.T) {
	s, _, dir := newTestResearchServer(t)
	// 缺失 → scheduler=null, scheduler_stale=true, busy_task=null（不伪造 reason）。
	resp := getBacktestList(t, s)
	if resp["scheduler"] != nil || resp["scheduler_stale"] != true || resp["busy_task"] != nil {
		t.Fatalf("缺失态形状不符: %v", resp)
	}
	// 旧 ts（>120s）→ stale=true，快照仍透传。
	old := map[string]any{"ts": float64(cntime.Now().Add(-10 * time.Minute).Unix()), "reason": "memory_low",
		"busy_task": "#7(backtest_nightly)"}
	raw, _ := json.Marshal(old)
	if err := os.WriteFile(filepath.Join(dir, "scheduler_status.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	resp2 := getBacktestList(t, s)
	if resp2["scheduler_stale"] != true {
		t.Fatalf("旧 ts 应 scheduler_stale=true, got %v", resp2["scheduler_stale"])
	}
	bt, ok := resp2["busy_task"].(map[string]any)
	if !ok || bt["is_backtest"] != true {
		t.Fatalf("backtest_nightly 应 is_backtest=true, got %v", resp2["busy_task"])
	}
	// busy_task 串异常 → null（不伪造）。
	bad := map[string]any{"ts": float64(cntime.Now().Unix()), "busy_task": "garbage"}
	raw3, _ := json.Marshal(bad)
	if err := os.WriteFile(filepath.Join(dir, "scheduler_status.json"), raw3, 0o644); err != nil {
		t.Fatal(err)
	}
	resp3 := getBacktestList(t, s)
	if resp3["busy_task"] != nil {
		t.Fatalf("异常 busy_task 串应返回 null, got %v", resp3["busy_task"])
	}
}
