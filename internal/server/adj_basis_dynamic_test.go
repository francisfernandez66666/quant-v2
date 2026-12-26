// adj_basis_dynamic_test.go §ADJ-DYN-BASIS（2026-12-26）：战法库端点与情绪矩阵端点
// 必须回传当前完整动态口径 tag（data_version + events_hash），未解析时 fail-closed。
// English: the research library and emotion matrix endpoints must expose the current
// dynamic adjustment-basis tag and fail closed when the basis is unresolved.
package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"quant-trading-v2/internal/research"
)

// TestLibraryAdjBasisCurrentDynamicTag 战法库响应透出动态 tag + data_version；
// 未注入/未解析时 current 为空且带 basis_resolution_error（不拿静态基线冒充）。
func TestLibraryAdjBasisCurrentDynamicTag(t *testing.T) {
	s, _, _ := newTestResearchServer(t)
	basis, _ := research.CurrentAdjBasis()
	fetch := func() map[string]any {
		rr := httptest.NewRecorder()
		s.handleResearchLibrary(rr, httptest.NewRequest(http.MethodGet, "/api/research/library", nil))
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
	if got, _ := resp["adj_basis_current"].(string); got != basis.Tag {
		t.Fatalf("adj_basis_current=%q 期望 %q", got, basis.Tag)
	}
	if got, _ := resp["adj_basis_data_version"].(string); got != basis.DataVersion {
		t.Fatalf("adj_basis_data_version=%q 期望 %q", got, basis.DataVersion)
	}
	if _, exists := resp["basis_resolution_error"]; exists {
		t.Fatalf("口径已就绪不应带 basis_resolution_error: %v", resp["basis_resolution_error"])
	}
	// 清空当前口径 ⇒ fail-closed 暴露错误，不伪装成静态基线。
	research.ResetAdjBasis()
	resp2 := fetch()
	if got, _ := resp2["adj_basis_current"].(string); got != "" {
		t.Fatalf("未解析时 adj_basis_current 必须为空, got %q", got)
	}
	errStr, _ := resp2["basis_resolution_error"].(string)
	if !strings.Contains(errStr, research.ErrAdjBasisUnavailable.Error()) {
		t.Fatalf("缺 basis_resolution_error: %v", resp2["basis_resolution_error"])
	}
}

// TestMarketEmotionAdjBasisUnresolvedFailClosed 矩阵在无当前口径时返回 503 且 adj_basis 为空；
// 注入后返回 200 并回显动态 tag。
func TestMarketEmotionAdjBasisUnresolvedFailClosed(t *testing.T) {
	db := newEmotionDB(t)
	basis, _ := research.CurrentAdjBasis()
	s := &Server{researchDB: db}
	rr := httptest.NewRecorder()
	s.handleEmotionStrategyMatrix(rr, httptest.NewRequest(http.MethodGet, "/api/research/emotion-strategy-matrix", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rr.Code, rr.Body.String())
	}
	var okResp struct {
		AdjBasis string `json:"adj_basis"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &okResp); err != nil {
		t.Fatalf("响应非 JSON: %v", err)
	}
	if okResp.AdjBasis != basis.Tag {
		t.Fatalf("adj_basis=%q 期望 %q", okResp.AdjBasis, basis.Tag)
	}
	research.ResetAdjBasis()
	rr2 := httptest.NewRecorder()
	s.handleEmotionStrategyMatrix(rr2, httptest.NewRequest(http.MethodGet, "/api/research/emotion-strategy-matrix", nil))
	if rr2.Code != http.StatusServiceUnavailable {
		t.Fatalf("未解析口径应 503, got %d body=%s", rr2.Code, rr2.Body.String())
	}
	var failResp struct {
		AdjBasis string `json:"adj_basis"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal(rr2.Body.Bytes(), &failResp); err != nil {
		t.Fatalf("失败响应非 JSON: %v", err)
	}
	if failResp.AdjBasis != "" || !strings.Contains(failResp.Reason, research.ErrAdjBasisUnavailable.Error()) {
		t.Fatalf("fail-closed 响应不符: %+v", failResp)
	}
}
