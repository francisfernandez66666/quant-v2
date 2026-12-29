// qmt_report_protective_diag_test.go — §PROTECTIVE-DIAG-UPLINK（2026-12-29）上报入口行为锁。
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/cntime"
)

// postProtectiveDiag 不写 box_key 的裸上报（用于验证未分配 key 的 200 discarded）。
func postProtectiveDiag(t *testing.T, s *Server, uid string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/qmt/report", bytes.NewReader(raw))
	r = r.WithContext(context.WithValue(r.Context(), ctxUserKey{}, &auth.User{ID: uid}))
	rec := httptest.NewRecorder()
	s.handleQMTReport(rec, r)
	return rec
}

func decodeProtectiveResp(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是 JSON: %v body=%s", err, rec.Body.String())
	}
	return out
}

// TestHandleQMTReportProtectiveDiag 验证上报入口全出口：no_key/落盘/去重/畸形丢弃/目录不可用 500/不推 SSE。
func TestHandleQMTReportProtectiveDiag(t *testing.T) {
	s, _ := newCarrierShadowServer(t)
	s.sse = NewSSEBroker()
	now := cntime.Now()
	day := now.In(cntime.Loc).Format("20060102")
	at := now.Add(-2 * time.Minute).In(cntime.Loc).Format(time.RFC3339)
	rows := []map[string]any{
		{"k": "waterline", "sym": "600721.SH", "leg": "-", "src": "-",
			"cost": 9.17, "line": 8.39, "last": 8.55, "fresh": "-",
			"result": "veto", "reason": "above_water", "at": "09:41:18"},
		{"k": "cost", "sym": "600721.SH", "leg": "-", "src": "tp_plan",
			"cost": 9.17, "line": "-", "last": "-", "fresh": "-",
			"result": "-", "reason": "-", "at": "09:41:18"},
	}
	body := map[string]any{
		"type": "protective_diag", "user_id": "u_other",
		"version": 1, "day": day, "at": at,
		"counts":          map[string]any{"cost": 1, "waterline": 1, "fresh_check": 0, "veto": 1},
		"protective_rows": rows, "more": 0, "dropped": 1,
	}

	// 未分配盒子 key：200 discarded no_box_key，不落文件、不推 SSE。
	noKey := postProtectiveDiag(t, s, "u_pd_nokey", body)
	if noKey.Code != 200 {
		t.Fatalf("no_key 应 200，got %d body=%s", noKey.Code, noKey.Body.String())
	}
	resp := decodeProtectiveResp(t, noKey)
	if resp["discarded"] != float64(1) || resp["reason"] != "no_box_key" {
		t.Errorf("no_key 响应不符: %+v", resp)
	}
	if _, err := os.Stat(filepath.Join(s.cacheDir, "accounts", "u_pd_nokey", "protective_diag.json")); !os.IsNotExist(err) {
		t.Errorf("no_key 不应落文件: %v", err)
	}

	// 分配 key 后合法：200 saved=1；同秒重复 200 discarded stale_at；body user_id 不参与归属。
	uid := "u_pd_ok"
	ch := s.sse.SubscribeFor(uid, 0)
	t.Cleanup(func() { s.sse.UnsubscribeFor(uid, ch) })
	rec := carrierPostReport(t, s, uid, body)
	if rec.Code != 200 {
		t.Fatalf("合法上报应 200，got %d body=%s", rec.Code, rec.Body.String())
	}
	resp = decodeProtectiveResp(t, rec)
	if resp["saved"] != float64(1) {
		t.Errorf("合法上报应 saved=1: %+v", resp)
	}
	path := filepath.Join(s.cacheDir, "accounts", uid, "protective_diag.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("落盘文件不存在: %v", err)
	}
	var storedMap map[string]any
	if err := json.Unmarshal(raw, &storedMap); err != nil {
		t.Fatalf("落盘 JSON 损坏: %v", err)
	}
	if _, hasRows := storedMap["rows"]; hasRows {
		t.Error("落盘记录不得有 rows 键（应为 protective_rows）")
	}
	var stored protectiveDiagRecord
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("落盘记录结构不符: %v", err)
	}
	if stored.Day != day || stored.At != at || stored.Version != 1 || len(stored.ProtectiveRows) != 2 || stored.Dropped != 1 {
		t.Errorf("落盘记录不符: %+v", stored)
	}
	if stored.Counts["veto"] != 1 || stored.Counts["fresh_check"] != 0 {
		t.Errorf("counts 不符: %+v", stored.Counts)
	}
	if v, ok := stored.ProtectiveRows[0].Line.(float64); !ok || v != 8.39 {
		t.Errorf("行数字字段回读不符: %#v", stored.ProtectiveRows[0].Line)
	}
	if v, ok := stored.ProtectiveRows[1].Line.(string); !ok || v != "-" {
		t.Errorf("行缺失占位应保留 \"-\": %#v", stored.ProtectiveRows[1].Line)
	}
	dup := carrierPostReport(t, s, uid, body)
	if dup.Code != 200 {
		t.Fatalf("重复上报应 200，got %d", dup.Code)
	}
	resp = decodeProtectiveResp(t, dup)
	if resp["discarded"] != float64(1) || resp["reason"] != "stale_at" {
		t.Errorf("重复上报应 discarded stale_at: %+v", resp)
	}
	// 另一账号不得因 body.user_id 串号：其文件不应出现。
	if _, err := os.Stat(filepath.Join(s.cacheDir, "accounts", "u_other", "protective_diag.json")); !os.IsNotExist(err) {
		t.Errorf("body user_id 不应决定归属: %v", err)
	}
	// 不产生 SSE 广播。
	select {
	case ev := <-ch:
		t.Fatalf("protective_diag 不应推 SSE: %s", string(ev.Data))
	default:
	}

	// 畸形/跨日/版本不符/非 ASCII 按 200 discarded 返回，不是 500。
	cross := map[string]any{}
	for k, v := range body {
		cross[k] = v
	}
	otherDay := "20000101"
	if day == otherDay {
		otherDay = "20000102"
	}
	cross["day"] = otherDay
	rec = carrierPostReport(t, s, "u_pd_cross", cross)
	if rec.Code != 200 {
		t.Fatalf("跨日应 200 discarded，got %d body=%s", rec.Code, rec.Body.String())
	}
	resp = decodeProtectiveResp(t, rec)
	if resp["discarded"] != float64(1) || resp["reason"] != "day_mismatch" {
		t.Errorf("跨日应 discarded day_mismatch: %+v", resp)
	}
	badVer := map[string]any{}
	for k, v := range body {
		badVer[k] = v
	}
	badVer["version"] = 2
	rec = carrierPostReport(t, s, "u_pd_ver", badVer)
	if rec.Code != 200 {
		t.Fatalf("坏 version 应 200 discarded，got %d", rec.Code)
	}
	resp = decodeProtectiveResp(t, rec)
	if resp["discarded"] != float64(1) || resp["reason"] != "invalid_version" {
		t.Errorf("坏 version 应 discarded invalid_version: %+v", resp)
	}
	badASCII := map[string]any{}
	for k, v := range body {
		badASCII[k] = v
	}
	badASCII["protective_rows"] = []map[string]any{
		{"k": "cost", "sym": "600721.SH\u00e9", "leg": "-", "src": "tp_plan",
			"cost": 9.17, "line": "-", "last": "-", "fresh": "-",
			"result": "-", "reason": "-", "at": "09:41:18"},
	}
	rec = carrierPostReport(t, s, "u_pd_ascii", badASCII)
	if rec.Code != 200 {
		t.Fatalf("非 ASCII 应 200 discarded，got %d", rec.Code)
	}
	resp = decodeProtectiveResp(t, rec)
	if resp["discarded"] != float64(1) || resp["reason"] != "invalid_ascii" {
		t.Errorf("非 ASCII 应 discarded invalid_ascii: %+v", resp)
	}

	// 账号目录不可用（cacheDir 空 / uid 含路径分隔符）=> 500。
	sNoCache, _ := newCarrierShadowServer(t)
	sNoCache.cacheDir = ""
	rec = carrierPostReport(t, sNoCache, "u_pd_nocache", body)
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "protective_diag account dir unavailable") {
		t.Errorf("cacheDir 空应 500 account dir unavailable，got %d body=%s", rec.Code, rec.Body.String())
	}
	sBadUID, _ := newCarrierShadowServer(t)
	rec = carrierPostReport(t, sBadUID, "bad/uid", body)
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "protective_diag account dir unavailable") {
		t.Errorf("uid 含分隔符应 500 account dir unavailable，got %d body=%s", rec.Code, rec.Body.String())
	}
}
