// data_quality_test.go §ADJ-OPS（2026-12-26）：只读质量看板 handler 测试。
package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"quant-trading-v2/internal/store"
)

// TestDataQualityAdjHandlerAuthAndShape 看板返回 adj-quality/v1 快照；无研究库/读失败 503。
func TestDataQualityAdjHandlerAuthAndShape(t *testing.T) {
	s, db, _ := newTestResearchServer(t)
	if _, err := db.RecordAuditRun(store.AdjAuditReport{
		Scope: []string{"full"}, Verdict: "ok", CheckedRows: 5,
		ShadowStatus: "unavailable", ShadowProvider: "none",
	}, "full"); err != nil {
		t.Fatalf("RecordAuditRun: %v", err)
	}
	rr := httptest.NewRecorder()
	s.handleDataQualityAdj(rr, httptest.NewRequest(http.MethodGet, "/api/data_quality/adj", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rr.Code, rr.Body.String())
	}
	var snap store.AdjQualitySnapshot
	if err := json.Unmarshal(rr.Body.Bytes(), &snap); err != nil {
		t.Fatalf("响应非 JSON: %v", err)
	}
	if snap.SchemaVersion != "adj-quality/v1" {
		t.Fatalf("schema=%q", snap.SchemaVersion)
	}
	if snap.AuditFull == nil || snap.AuditFull.Verdict != "ok" {
		t.Fatalf("audit_full=%+v", snap.AuditFull)
	}
	if snap.Shadow == nil || snap.Shadow.Status != "unavailable" {
		t.Fatalf("shadow=%+v", snap.Shadow)
	}
	// 未接入研究库必须 503 fail-closed，不返回空快照。
	empty := &Server{}
	rr2 := httptest.NewRecorder()
	empty.handleDataQualityAdj(rr2, httptest.NewRequest(http.MethodGet, "/api/data_quality/adj", nil))
	if rr2.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil researchDB should 503, got %d", rr2.Code)
	}
	if !strings.Contains(rr2.Body.String(), `"ok":"0"`) {
		t.Fatalf("503 body unexpected: %s", rr2.Body.String())
	}
}

// TestDataQualityAdjHandlerReadOnly 看板读取不改库字节，且响应不带任何写入口。
func TestDataQualityAdjHandlerReadOnly(t *testing.T) {
	s, db, dir := newTestResearchServer(t)
	path := dir + "/trading.db"
	if _, err := db.RecordAuditRun(store.AdjAuditReport{
		Scope: []string{"incremental"}, Verdict: "warn", CheckedRows: 3,
	}, "incremental"); err != nil {
		t.Fatalf("RecordAuditRun: %v", err)
	}
	before := fileSHA(t, path)
	for i := 0; i < 3; i++ {
		rr := httptest.NewRecorder()
		s.handleDataQualityAdj(rr, httptest.NewRequest(http.MethodGet, "/api/data_quality/adj", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("code=%d body=%s", rr.Code, rr.Body.String())
		}
		var decoded map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &decoded); err != nil {
			t.Fatalf("json: %v", err)
		}
		if _, hasWrite := decoded["write"]; hasWrite {
			t.Fatalf("read-only snapshot must not expose write")
		}
	}
	after := fileSHA(t, path)
	if before != after {
		t.Fatalf("data_quality handler mutated DB file")
	}
}
