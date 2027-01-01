// data_quality_test.go §ADJ-OPS（2026-12-26）：只读质量看板 handler 测试。
package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func adjQualityFixedClock(t *testing.T, now *time.Time) {
	t.Helper()
	orig := adjQualityNow
	adjQualityNow = func() time.Time { return *now }
	t.Cleanup(func() { adjQualityNow = orig })
}

func adjQualityCallCounter(t *testing.T) *int64 {
	t.Helper()
	orig := adjQualitySnapshotOf
	var n int64
	adjQualitySnapshotOf = func(db *store.DB) (store.AdjQualitySnapshot, error) {
		atomic.AddInt64(&n, 1)
		return orig(db)
	}
	t.Cleanup(func() { adjQualitySnapshotOf = orig })
	return &n
}

func adjQualityGet(t *testing.T, s *Server) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	s.handleDataQualityAdj(rr, httptest.NewRequest(http.MethodGet, "/api/data_quality/adj", nil))
	return rr
}

// TestDataQualityAdjCacheHit §ADJ-QUALITY-LATENCY A7：60s TTL 内命中缓存，不重复读库。
func TestDataQualityAdjCacheHit(t *testing.T) {
	s, db, _ := newTestResearchServer(t)
	now := time.Unix(1800000000, 0)
	adjQualityFixedClock(t, &now)
	calls := adjQualityCallCounter(t)
	if r := adjQualityGet(t, s); r.Code != http.StatusOK {
		t.Fatalf("first code=%d body=%s", r.Code, r.Body.String())
	}
	// TTL 内改库：缓存应仍返回旧快照（证明没有二次读库）。
	if _, err := db.RecordAuditRun(store.AdjAuditReport{
		Scope: []string{"full"}, Verdict: "ok", CheckedRows: 7,
	}, "full"); err != nil {
		t.Fatalf("RecordAuditRun: %v", err)
	}
	if r := adjQualityGet(t, s); r.Code != http.StatusOK {
		t.Fatalf("second code=%d body=%s", r.Code, r.Body.String())
	}
	if got := atomic.LoadInt64(calls); got != 1 {
		t.Fatalf("TTL 内应只读库 1 次，got=%d", got)
	}
	// 过期后必须重算并看到新审计行。
	now = now.Add(adjQualityCacheTTL + time.Second)
	if r := adjQualityGet(t, s); r.Code != http.StatusOK {
		t.Fatalf("expired code=%d body=%s", r.Code, r.Body.String())
	}
	if got := atomic.LoadInt64(calls); got != 2 {
		t.Fatalf("TTL 过期应重算 1 次（累计 2），got=%d", got)
	}
}

// TestDataQualityAdjSingleflight §ADJ-QUALITY-LATENCY A8：并发重算只跑一次快照查询。
func TestDataQualityAdjSingleflight(t *testing.T) {
	s, _, _ := newTestResearchServer(t)
	now := time.Unix(1800000000, 0)
	adjQualityFixedClock(t, &now)
	calls := adjQualityCallCounter(t)
	if r := adjQualityGet(t, s); r.Code != http.StatusOK {
		t.Fatalf("seed code=%d", r.Code)
	}
	now = now.Add(adjQualityCacheTTL + time.Second)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r := adjQualityGet(t, s); r.Code != http.StatusOK {
				t.Errorf("concurrent code=%d body=%s", r.Code, r.Body.String())
			}
		}()
	}
	wg.Wait()
	if got := atomic.LoadInt64(calls); got != 2 {
		t.Fatalf("单飞应仅新增 1 次快照查询（累计 2），got=%d", got)
	}
}

// TestDataQualityAdjFailureNotCached §ADJ-QUALITY-LATENCY A9：失败不缓存、不抹旧快照。
func TestDataQualityAdjFailureNotCached(t *testing.T) {
	s, db, _ := newTestResearchServer(t)
	now := time.Unix(1800000000, 0)
	adjQualityFixedClock(t, &now)
	orig := adjQualitySnapshotOf
	adjQualitySnapshotOf = func(db *store.DB) (store.AdjQualitySnapshot, error) {
		return store.AdjQualitySnapshot{}, nil
	}
	if r := adjQualityGet(t, s); r.Code != http.StatusOK {
		t.Fatalf("seed code=%d", r.Code)
	}
	// TTL 过期后第一次失败：旧快照保留，发起者 503。
	now = now.Add(adjQualityCacheTTL + time.Second)
	adjQualitySnapshotOf = func(db *store.DB) (store.AdjQualitySnapshot, error) {
		return store.AdjQualitySnapshot{}, errors.New("transient lock")
	}
	if r := adjQualityGet(t, s); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on failure, got %d body=%s", r.Code, r.Body.String())
	}
	// 恢复后应立即重新真读库成功（失败未被缓存 60s，也没有抹掉旧 at）。
	adjQualitySnapshotOf = orig
	if r := adjQualityGet(t, s); r.Code != http.StatusOK {
		t.Fatalf("失败被错误缓存: code=%d body=%s", r.Code, r.Body.String())
	}
	_ = db
}

// TestDataQualityAdjCacheKeyedByDB §ADJ-QUALITY-LATENCY A10：切换 *store.DB 不串库。
func TestDataQualityAdjCacheKeyedByDB(t *testing.T) {
	_, db1, _ := newTestResearchServer(t)
	s2, db2, _ := newTestResearchServer(t)
	if db1 == db2 {
		t.Fatalf("测试夹具应产生两个不同 DB 指针")
	}
	if _, err := db1.RecordAuditRun(store.AdjAuditReport{Scope: []string{"full"}, Verdict: "ok", CheckedRows: 11}, "full"); err != nil {
		t.Fatalf("RecordAuditRun db1: %v", err)
	}
	if _, err := db2.RecordAuditRun(store.AdjAuditReport{Scope: []string{"incremental"}, Verdict: "warn", CheckedRows: 2}, "incremental"); err != nil {
		t.Fatalf("RecordAuditRun db2: %v", err)
	}
	s2.researchDB = db1
	if r := adjQualityGet(t, s2); r.Code != http.StatusOK {
		t.Fatalf("db1 code=%d body=%s", r.Code, r.Body.String())
	}
	s2.researchDB = db2
	r := adjQualityGet(t, s2)
	if r.Code != http.StatusOK {
		t.Fatalf("db2 code=%d body=%s", r.Code, r.Body.String())
	}
	var snap store.AdjQualitySnapshot
	if err := json.Unmarshal(r.Body.Bytes(), &snap); err != nil {
		t.Fatalf("json: %v", err)
	}
	if snap.AuditFull != nil || snap.AuditIncremental == nil {
		t.Fatalf("切库后返回了旧库快照: full=%+v incr=%+v", snap.AuditFull, snap.AuditIncremental)
	}
}
