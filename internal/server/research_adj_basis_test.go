// research_adj_basis_test.go §ADJ-DYN-BASIS（2026-12-26）：候选列表端点必须在顶层透出
// 当前完整动态复权口径（adj_basis_current/adj_data_version/adj_tail_seq），未解析时
// fail-closed 返回 basis_resolution_error；候选级同步带当前 tag 与 stale 判定，修复前端
// 候选卡长期显示「口径未解析（fail-closed）」的接线缺口。
package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

// TestCandidateListExposesAdjBasisDynamic 校验候选列表顶层与候选级动态口径字段。
func TestCandidateListExposesAdjBasisDynamic(t *testing.T) {
	s, db, _ := newTestResearchServer(t)
	// 未 seed data_versions：必须 fail-closed（current 为空 + 错误原因，不拿静态基线冒充）。
	freshID, err := db.SaveCandidate(&store.Candidate{
		Kind: "factor", Status: "proposed", Factors: `["Mom20"]`, Weights: `{}`,
		AdjBasis: "hfq-forward-fill-2:dv=dv-server-1:ev=01234567",
	})
	if err != nil || freshID <= 0 {
		t.Fatalf("SaveCandidate fresh: id=%d err=%v", freshID, err)
	}
	oldID, err := db.SaveCandidate(&store.Candidate{
		Kind: "factor", Status: "proposed", Factors: `["Mom20"]`, Weights: `{}`,
		AdjBasis: "hfq-forward-fill-1:dv=old:ev=deadbeef",
	})
	if err != nil || oldID <= 0 {
		t.Fatalf("SaveCandidate old: id=%d err=%v", oldID, err)
	}
	fetch := func() map[string]any {
		rr := httptest.NewRecorder()
		s.handleResearchCandidates(rr, httptest.NewRequest(http.MethodGet, "/api/research/candidates", nil))
		if rr.Code != 200 {
			t.Fatalf("code=%d body=%s", rr.Code, rr.Body.String())
		}
		var resp map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("响应非 JSON: %v", err)
		}
		return resp
	}
	resp := fetch()
	if got, _ := resp["adj_basis_current"].(string); got != "" {
		t.Fatalf("缺 data_versions 时 adj_basis_current 必须为空, got %q", got)
	}
	errStr, _ := resp["basis_resolution_error"].(string)
	if !strings.Contains(errStr, research.ErrAdjBasisUnavailable.Error()) {
		t.Fatalf("缺 basis_resolution_error: %v", resp["basis_resolution_error"])
	}

	// seed 当前数据版本：顶层透出完整 tag/dv/tail_seq；候选级区分 fresh / stale。
	if err := db.UpsertDataVersion(store.DataVersion{
		Scope: "ths_adj_factor", Version: "dv-server-1", BuiltAt: "2026-12-26 23:00:00",
		EventsHash: "0123456789abcdef", RowCount: 10, TailSeq: 7, LastDate: "20261226",
	}); err != nil {
		t.Fatalf("UpsertDataVersion: %v", err)
	}
	resp = fetch()
	wantTag := "hfq-forward-fill-2:dv=dv-server-1:ev=01234567"
	if got, _ := resp["adj_basis_current"].(string); got != wantTag {
		t.Fatalf("adj_basis_current=%q 期望 %q", got, wantTag)
	}
	if got, _ := resp["adj_data_version"].(string); got != "dv-server-1" {
		t.Fatalf("adj_data_version=%q", got)
	}
	if got, _ := resp["adj_basis_data_version"].(string); got != "dv-server-1" {
		t.Fatalf("adj_basis_data_version=%q", got)
	}
	if got, _ := resp["adj_tail_seq"].(float64); got != 7 {
		t.Fatalf("adj_tail_seq=%v 期望 7", resp["adj_tail_seq"])
	}
	if _, exists := resp["basis_resolution_error"]; exists {
		t.Fatalf("口径已解析不应带 basis_resolution_error: %v", resp["basis_resolution_error"])
	}
	cands, _ := resp["candidates"].([]any)
	seen := map[int64]map[string]any{}
	for _, raw := range cands {
		m, _ := raw.(map[string]any)
		if id, ok := m["id"].(float64); ok {
			seen[int64(id)] = m
		}
	}
	fresh := seen[freshID]
	if fresh == nil {
		t.Fatalf("未找到 fresh 候选 #%d", freshID)
	}
	if fresh["adj_basis_current"] != wantTag || fresh["adj_data_version"] != "dv-server-1" {
		t.Fatalf("候选级口径字段缺失: %+v", fresh)
	}
	if fresh["adj_tail_seq"].(float64) != 7 {
		t.Fatalf("候选级 adj_tail_seq=%v", fresh["adj_tail_seq"])
	}
	if fresh["stale_adj_basis"] != false {
		t.Fatalf("匹配当前 tag 的候选不应 stale: %v", fresh["stale_adj_basis"])
	}
	old := seen[oldID]
	if old == nil {
		t.Fatalf("未找到 old 候选 #%d", oldID)
	}
	if old["stale_adj_basis"] != true {
		t.Fatalf("旧口径候选应 stale: %v", old["stale_adj_basis"])
	}
	if old["adj_basis_stored"] != "hfq-forward-fill-1:dv=old:ev=deadbeef" {
		t.Fatalf("adj_basis_stored 应原样透出: %v", old["adj_basis_stored"])
	}
}
