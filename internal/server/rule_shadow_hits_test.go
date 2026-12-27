// rule_shadow_hits_test.go — §RULE-SHADOW-HITS-CLOUD（2026-12-27）Go 行为锁。
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/cntime"
)

func validRuleShadowLine(day, at string) string {
	return "RULE_SHADOW_HITS v=1 day=" + day + " at=" + at +
		" n=5 codes=600519.SH,000001 k=2 buy|fac_1|3 factor|fac_2|2 more=4"
}

func TestParseRuleShadowHitsLine(t *testing.T) {
	line := validRuleShadowLine("20261227", "1798339200")
	rec, reason := parseRuleShadowHitsLine(line)
	if reason != "" {
		t.Fatalf("合法行不应拒绝: %s", reason)
	}
	if rec.Day != "20261227" || rec.At != "1798339200" || rec.N != 5 || rec.More != 4 {
		t.Errorf("字段解析不符: %+v", rec)
	}
	if len(rec.Codes) != 2 || rec.Codes[0] != "600519.SH" || rec.Codes[1] != "000001" {
		t.Errorf("codes 解析不符: %+v", rec.Codes)
	}
	if len(rec.Rules) != 2 || rec.Rules[0].Kind != "buy" || rec.Rules[0].RuleID != "fac_1" ||
		rec.Rules[0].N != 3 || rec.Rules[1].Kind != "factor" || rec.Rules[1].N != 2 {
		t.Errorf("rules 解析不符: %+v", rec.Rules)
	}
	if rec.Snapshot != line {
		t.Errorf("snapshot 应原样保留")
	}

	noRules := "RULE_SHADOW_HITS v=1 day=20261227 at=1798339200 n=1 codes=- k=0"
	rec, reason = parseRuleShadowHitsLine(noRules)
	if reason != "" || rec.N != 1 || len(rec.Codes) != 0 || len(rec.Rules) != 0 || rec.More != 0 {
		t.Errorf("k=0 合法行解析失败: rec=%+v reason=%s", rec, reason)
	}

	// 中文：边界用例表覆盖空行、超长、非 ASCII、缺字段、乱序与重复等拒收原因。
	cases := []struct {
		name string
		line string
		want string
	}{
		{"empty", "", "invalid_line"},
		{"too-large", "RULE_SHADOW_HITS v=1 " + strings.Repeat("a", 2048), "too_large"},
		{"non-ascii", "RULE_SHADOW_HITS v=1 day=20261227 at=1 n=1 codes=- k=0 \x01", "invalid_ascii"},
		{"bad-prefix", strings.Replace(validRuleShadowLine("20261227", "1"), "v=1", "v=2", 1), "invalid_prefix"},
		{"missing-field", "RULE_SHADOW_HITS v=1 day=20261227 at=1 n=1 codes=-", "invalid_line"},
		{"shuffled", "RULE_SHADOW_HITS v=1 at=1 day=20261227 n=1 codes=- k=0", "invalid_line"},
		{"bad-day", "RULE_SHADOW_HITS v=1 day=2026122 at=1 n=1 codes=- k=0", "invalid_day"},
		{"n-zero", "RULE_SHADOW_HITS v=1 day=20261227 at=1 n=0 codes=- k=0", "bad_count"},
		{"n-nan", "RULE_SHADOW_HITS v=1 day=20261227 at=1 n=abc codes=- k=0", "bad_count"},
		{"k-mismatch", "RULE_SHADOW_HITS v=1 day=20261227 at=1 n=1 codes=- k=2 buy|fac|1", "bad_count"},
		{"rule-pipe", "RULE_SHADOW_HITS v=1 day=20261227 at=1 n=1 codes=- k=1 buy|fac|1|2", "invalid_line"},
		{"rule-space", "RULE_SHADOW_HITS v=1 day=20261227 at=1 n=1 codes=- k=1 buy|fac id|1", "invalid_line"},
		{"rule-n-zero", "RULE_SHADOW_HITS v=1 day=20261227 at=1 n=1 codes=- k=1 buy|fac|0", "bad_count"},
		{"codes-too-many", "RULE_SHADOW_HITS v=1 day=20261227 at=1 n=1 codes=a,b,c,d,e,f,g k=0", "invalid_line"},
		{"codes-bad-char", "RULE_SHADOW_HITS v=1 day=20261227 at=1 n=1 codes=600519|SH k=0", "invalid_line"},
		{"tail-unknown", "RULE_SHADOW_HITS v=1 day=20261227 at=1 n=1 codes=- k=0 more=x", "invalid_line"},
		{"more-bad", "RULE_SHADOW_HITS v=1 day=20261227 at=1 n=1 codes=- k=0 more=-1", "invalid_line"},
	}
	for _, tc := range cases {
		_, got := parseRuleShadowHitsLine(tc.line)
		if got != tc.want {
			t.Errorf("%s: reason=%q want %q", tc.name, got, tc.want)
		}
	}
}

func TestSaveRuleShadowHitsValidation(t *testing.T) {
	dir := t.TempDir()
	day := "20261227"
	now := time.Date(2026, 12, 27, 14, 0, 0, 0, cntime.Loc)
	at := now.Add(-10 * time.Minute).In(cntime.Loc).Format(time.RFC3339)
	ev := qmtReportEvent{
		Day:             day,
		At:              at,
		Snapshot:        validRuleShadowLine(day, "1798339200"),
		StrategyVersion: "vtest",
	}
	saved, reason, err := saveRuleShadowHits(dir, "u_rsh", ev, now)
	if err != nil || !saved || reason != "" {
		t.Fatalf("合法事件应落盘: saved=%v reason=%s err=%v", saved, reason, err)
	}
	path := filepath.Join(dir, "accounts", "u_rsh", "rule_shadow_hits.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("rule_shadow_hits.json 未写入: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("观测文件权限应为 0600，实际 %v", info.Mode().Perm())
	}
	doc, err := readRuleShadowHits(dir, "u_rsh")
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	if doc.Day != day || doc.At != at || doc.StrategyVersion != "vtest" ||
		doc.Snapshot != ev.Snapshot || doc.N != 5 || len(doc.Rules) != 2 || doc.More != 4 {
		t.Errorf("落盘字段与事件不一致: %+v", doc)
	}
	if _, err := time.Parse(time.RFC3339, doc.ReceivedAt); err != nil {
		t.Errorf("received_at 不是 RFC3339: %s", doc.ReceivedAt)
	}

	// 同秒重复与更旧 at 一律 stale_at；更晚 at 覆盖写。
	saved, reason, err = saveRuleShadowHits(dir, "u_rsh", ev, now)
	if err != nil || saved || reason != "stale_at" {
		t.Errorf("同秒重复应 stale_at: saved=%v reason=%s err=%v", saved, reason, err)
	}
	older := ev
	older.At = now.Add(-20 * time.Minute).In(cntime.Loc).Format(time.RFC3339)
	saved, reason, err = saveRuleShadowHits(dir, "u_rsh", older, now)
	if err != nil || saved || reason != "stale_at" {
		t.Errorf("更旧 at 应 stale_at: saved=%v reason=%s err=%v", saved, reason, err)
	}
	newer := ev
	newer.At = now.Add(-5 * time.Minute).In(cntime.Loc).Format(time.RFC3339)
	newer.Snapshot = validRuleShadowLine(day, "1798340000")
	saved, reason, err = saveRuleShadowHits(dir, "u_rsh", newer, now)
	if err != nil || !saved || reason != "" {
		t.Errorf("更晚 at 应覆盖写: saved=%v reason=%s err=%v", saved, reason, err)
	}
	doc, _ = readRuleShadowHits(dir, "u_rsh")
	if doc == nil || doc.At != newer.At {
		t.Errorf("覆盖写未生效: %+v", doc)
	}

	// 跨日、非法字段、超长、非 ASCII、坏 at 均 200 discarded。
	cross := ev
	cross.Day = "20261226"
	cross.At = now.Add(-1 * time.Minute).In(cntime.Loc).Format(time.RFC3339)
	cross.Snapshot = validRuleShadowLine("20261226", "1798339200")
	if saved, reason, err = saveRuleShadowHits(dir, "u_cross", cross, now); err != nil || saved || reason != "day_mismatch" {
		t.Errorf("跨日应 day_mismatch: saved=%v reason=%s err=%v", saved, reason, err)
	}
	badDay := ev
	badDay.Day = "2026-12-27"
	if saved, reason, err = saveRuleShadowHits(dir, "u_bad", badDay, now); err != nil || saved || reason != "invalid_day" {
		t.Errorf("坏 day 应 invalid_day: saved=%v reason=%s err=%v", saved, reason, err)
	}
	badAscii := ev
	badAscii.Day = day
	badAscii.Snapshot = strings.Replace(ev.Snapshot, "fac_1", "fac_\u00e9", 1)
	if saved, reason, err = saveRuleShadowHits(dir, "u_ascii", badAscii, now); err != nil || saved || reason != "invalid_ascii" {
		t.Errorf("非 ASCII 应 invalid_ascii: saved=%v reason=%s err=%v", saved, reason, err)
	}
	tooLong := ev
	tooLong.Snapshot = "RULE_SHADOW_HITS v=1 day=20261227 at=1 n=1 codes=- k=0 " + strings.Repeat("x", 2100)
	if saved, reason, err = saveRuleShadowHits(dir, "u_long", tooLong, now); err != nil || saved || reason != "too_large" {
		t.Errorf("超长应 too_large: saved=%v reason=%s err=%v", saved, reason, err)
	}
	badAt := ev
	badAt.At = "not-rfc3339"
	if saved, reason, err = saveRuleShadowHits(dir, "u_at", badAt, now); err != nil || saved || reason != "invalid_line" {
		t.Errorf("坏 at 应 invalid_line: saved=%v reason=%s err=%v", saved, reason, err)
	}
}

func postRuleShadowHits(t *testing.T, s *Server, uid string, body map[string]any) *httptest.ResponseRecorder {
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

func decodeRuleShadowResp(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是 JSON: %v body=%s", err, rec.Body.String())
	}
	return out
}

func TestRuleShadowHitsRoutes(t *testing.T) {
	s, _ := newCarrierShadowServer(t)
	s.sse = NewSSEBroker()
	now := cntime.Now()
	day := now.In(cntime.Loc).Format("20060102")
	at := now.Add(-2 * time.Minute).In(cntime.Loc).Format(time.RFC3339)
	body := map[string]any{
		"type":             "rule_shadow_hits",
		"user_id":          "u_other",
		"day":              day,
		"at":               at,
		"strategy_version": "vtest",
		"snapshot":         validRuleShadowLine(day, "1798339200"),
	}

	// 未分配盒子 key：200 discarded no_box_key，且不落文件、不推 SSE。
	noKey := postRuleShadowHits(t, s, "u_rule_nokey", body)
	if noKey.Code != 200 {
		t.Fatalf("no_key 应 200，got %d body=%s", noKey.Code, noKey.Body.String())
	}
	resp := decodeRuleShadowResp(t, noKey)
	if resp["discarded"] != float64(1) || resp["reason"] != "no_box_key" {
		t.Errorf("no_key 响应不符: %+v", resp)
	}
	if _, err := os.Stat(filepath.Join(s.cacheDir, "accounts", "u_rule_nokey", "rule_shadow_hits.json")); !os.IsNotExist(err) {
		t.Errorf("no_key 不应落文件: %v", err)
	}

	// 分配 key 后合法：200 saved=1；同秒重复 200 discarded stale_at；body user_id 不参与归属。
	uid := "u_rule_ok"
	ch := s.sse.SubscribeFor(uid, 0)
	t.Cleanup(func() { s.sse.UnsubscribeFor(uid, ch) })
	rec := carrierPostReport(t, s, uid, body)
	if rec.Code != 200 {
		t.Fatalf("合法上报应 200，got %d body=%s", rec.Code, rec.Body.String())
	}
	resp = decodeRuleShadowResp(t, rec)
	if resp["saved"] != float64(1) {
		t.Errorf("合法上报应 saved=1: %+v", resp)
	}
	path := filepath.Join(s.cacheDir, "accounts", uid, "rule_shadow_hits.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("落盘文件不存在: %v", err)
	}
	var stored ruleShadowHitsRecord
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("落盘 JSON 损坏: %v", err)
	}
	if stored.Day != day || stored.At != at || stored.N != 5 || len(stored.Rules) != 2 {
		t.Errorf("落盘记录不符: %+v", stored)
	}
	if stored.StrategyVersion != "vtest" {
		t.Errorf("strategy_version 应来自信封: %q", stored.StrategyVersion)
	}
	dup := carrierPostReport(t, s, uid, body)
	if dup.Code != 200 {
		t.Fatalf("重复上报应 200，got %d", dup.Code)
	}
	resp = decodeRuleShadowResp(t, dup)
	if resp["discarded"] != float64(1) || resp["reason"] != "stale_at" {
		t.Errorf("重复上报应 discarded stale_at: %+v", resp)
	}
	// 另一账号不得因 body.user_id 串号：其文件不应出现。
	if _, err := os.Stat(filepath.Join(s.cacheDir, "accounts", "u_other", "rule_shadow_hits.json")); !os.IsNotExist(err) {
		t.Errorf("body user_id 不应决定归属: %v", err)
	}
	// 不产生 SSE 广播。
	select {
	case ev := <-ch:
		t.Fatalf("rule_shadow_hits 不应推 SSE: %s", string(ev.Data))
	default:
	}

	// 畸形事件按 discarded 返回，不是 500。
	bad := map[string]any{
		"type": "rule_shadow_hits", "day": day, "at": at,
		"snapshot": "RULE_SHADOW_HITS v=1 day=" + day + " at=1 n=0 codes=- k=0",
	}
	rec = carrierPostReport(t, s, "u_rule_bad", bad)
	if rec.Code != 200 {
		t.Fatalf("畸形事件应 200 discarded，got %d body=%s", rec.Code, rec.Body.String())
	}
	resp = decodeRuleShadowResp(t, rec)
	if resp["discarded"] != float64(1) || resp["reason"] != "bad_count" {
		t.Errorf("畸形事件应 discarded bad_count: %+v", resp)
	}
}

func TestRuleShadowHitsTimezone(t *testing.T) {
	dir := t.TempDir()
	// UTC 2026-12-26 20:00 == Beijing 2026-12-27 04:00.
	now := time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC)
	day := "20261227"
	ev := qmtReportEvent{
		Day:      day,
		At:       "2026-12-27T03:55:00+08:00",
		Snapshot: validRuleShadowLine(day, "1798339200"),
	}
	saved, reason, err := saveRuleShadowHits(dir, "u_tz", ev, now)
	if err != nil || !saved || reason != "" {
		t.Fatalf("北京日判据应通过: saved=%v reason=%s err=%v", saved, reason, err)
	}
	doc, err := readRuleShadowHits(dir, "u_tz")
	if err != nil {
		t.Fatal(err)
	}
	if doc.ReceivedAt != "2026-12-27T04:00:00+08:00" {
		t.Errorf("received_at 应按北京时区: %s", doc.ReceivedAt)
	}
	old := ev
	old.Day = "20261226"
	old.Snapshot = validRuleShadowLine("20261226", "1798339200")
	if saved, reason, err = saveRuleShadowHits(dir, "u_tz_old", old, now); err != nil || saved || reason != "day_mismatch" {
		t.Errorf("UTC 同日但北京次日应 day_mismatch: saved=%v reason=%s err=%v", saved, reason, err)
	}
}
