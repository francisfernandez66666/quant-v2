// capital_health_test.go — §CAPITAL-TURNOVER-OBS 账号隔离与只读事件存储锁（2026-12-31）。
package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/cntime"
)

func TestCapitalHealthHandlerAccountScope(t *testing.T) {
	s := &Server{cacheDir: t.TempDir()}
	// 为 u_a 烘入持仓年龄，u_b 不烘；两账号读数必须隔离，缺数 null 不画 0。
	day := cntime.DayCompactOf(cntime.Now())
	heat := 7
	complete := true
	writeCarrierPlan(t, s.cacheDir, "u_a", `{"params":{"tp_plan":{"`+day+`":{
		"000513":{"idle_hold_sessions":7,"idle_calendar_complete":true,
		          "idle_calendar_asof":"`+day+`","idle_calendar_version":"v1"}}}}}`)
	for _, uid := range []string{"u_a", "u_b"} {
		req := httptest.NewRequest("GET", "/api/positions/capital-health?uid=u_other", nil)
		req = req.WithContext(context.WithValue(req.Context(), ctxUserKey{}, &auth.User{ID: uid}))
		rr := httptest.NewRecorder()
		s.handleCapitalHealth(rr, req)
		if rr.Code != 403 {
			t.Fatalf("uid override must be denied for %s, got %d", uid, rr.Code)
		}
	}
	for _, uid := range []string{"u_a", "u_b"} {
		req := httptest.NewRequest("GET", "/api/positions/capital-health", nil)
		req = req.WithContext(context.WithValue(req.Context(), ctxUserKey{}, &auth.User{ID: uid}))
		rr := httptest.NewRecorder()
		s.handleCapitalHealth(rr, req)
		if rr.Code != 200 {
			t.Fatalf("handler status = %d", rr.Code)
		}
		var doc capitalHealthViewDoc
		if err := json.Unmarshal(rr.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		if doc.UserID != uid || doc.Turnover20 != nil {
			t.Fatalf("scope or null semantics broken: %+v", doc)
		}
		if uid == "u_a" && (len(doc.HoldingAges) != 1 || doc.HoldingAges[0].HoldSessions == nil ||
			*doc.HoldingAges[0].HoldSessions != heat || doc.HoldingAges[0].CalendarComplete == nil ||
			!*doc.HoldingAges[0].CalendarComplete) {
			t.Fatalf("u_a holding age missing: %+v", doc.HoldingAges)
		}
		if uid == "u_b" && len(doc.HoldingAges) != 0 {
			t.Fatalf("u_b leaked u_a plan: %+v", doc.HoldingAges)
		}
		_ = complete
	}
}

// TestSignalHeatStoreKeyIsolated 校验热度只读事件按账号隔离、单调时间与路径穿越拒绝。
func TestSignalHeatStoreKeyIsolated(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	day := now.In(cntime.Loc).Format("20060102")
	ev := qmtReportEvent{
		Type: "signal_heat", UserID: "u_a", Day: day,
		Snapshot: "SIGNAL_HEAT v=1 day=" + day + " sym=000513 short=DR000513 gen=5 reason=recorded",
	}
	saved, why, err := saveSignalHeat(dir, "u_a", ev, now)
	if err != nil || !saved || why != "ok" {
		t.Fatalf("save failed: saved=%v why=%s err=%v", saved, why, err)
	}
	rec, err := readSignalHeat(dir, "u_a")
	if err != nil || rec == nil || len(rec.Lines) != 1 {
		t.Fatalf("read u_a failed: %+v err=%v", rec, err)
	}
	other, err := readSignalHeat(dir, "u_b")
	if err != nil || other != nil {
		t.Fatalf("u_b isolation broken: %+v err=%v", other, err)
	}
	// 单调性：旧时间戳不得覆盖新文件。
	saved, why, err = saveSignalHeat(dir, "u_a", ev, now.Add(-time.Minute))
	if err != nil || saved || why != "non_monotonic" {
		t.Fatalf("non-monotonic accepted: saved=%v why=%s err=%v", saved, why, err)
	}
	// path traversal uid 被拒。
	if _, _, err := saveSignalHeat(dir, "../escape", ev, now); err == nil {
		t.Fatal("unsafe uid accepted")
	}
	_ = filepath.Join(dir, "accounts", "u_a", "signal_heat.json")
}
