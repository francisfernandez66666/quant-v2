// flow_ingest_test.go — §FLOW-INGEST-PUSH HTTP 行为腿：
// 两套 token 域隔离 / 严格解码与 48KB / 禁用 403 与 enable 后完成落库 / 采集点管理面。
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/store"
)

func newFlowTestServer(t *testing.T) (*Server, *store.DB, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "trading.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mgr := auth.NewManager(t.TempDir())
	if err := mgr.Init(); err != nil {
		t.Fatal(err)
	}
	return &Server{auth: mgr, researchDB: db, researchDir: dir}, db, dir
}

func flowReq(handler http.HandlerFunc, method, path, token string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	return rr
}

func flowPost(t *testing.T, s *Server, token string, obj map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return flowReq(s.flowCollectorMiddleware(s.handlePostFlowIngest), http.MethodPost, "/api/flow/ingest", token, raw)
}

func flowCode(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	var m map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &m)
	s, _ := m["error"].(string)
	return s
}

func TestFlowIngestTokenDomainAndControl(t *testing.T) {
	s, db, _ := newFlowTestServer(t)
	view, token, err := db.CreateFlowCollector("facai-test", "http://box.example:8789/", false, true)
	if err != nil {
		t.Fatal(err)
	}
	cid := view["collector_id"].(string)
	if !strings.HasPrefix(token, "fcol_"+cid+".") {
		t.Fatalf("token 形状不符: %q", token)
	}
	control := s.flowCollectorMiddleware(s.handleGetFlowCollectorControl)
	// 未启用也可读 control，返回 enabled=false 且不泄露敏感字段。
	rr := flowReq(control, http.MethodGet, "/api/flow/collector/control", token, nil)
	if rr.Code != 200 {
		t.Fatalf("control 应 200，got %d %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("control 响应必须 no-store，got %q", rr.Header().Get("Cache-Control"))
	}
	var got map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"token", "token_sha256", "last_remote_ip", "hash"} {
		if _, ok := got[bad]; ok {
			t.Fatalf("control 不得返回 %q: %v", bad, got)
		}
	}
	if got["enabled"] != false || got["max_body_bytes"].(float64) != 49152 ||
		got["collector_id"] != cid || got["stock_universe_revision"] == "" {
		t.Fatalf("control 字段不符: %v", got)
	}
	if _, ok := got["stock_universe"].([]any); !ok {
		t.Fatalf("stock_universe 应为数组: %v", got["stock_universe"])
	}
	// control 触达后 last_seen_at 应更新；列表仍不返回哈希/IP。
	c, _ := db.GetFlowCollector(cid)
	if c.LastSeenAt == "" {
		t.Fatal("control 后 last_seen_at 应有值")
	}

	// 令牌域隔离：用户会话 token 打 control/ingest 401；采集 token 打管理面 requirePlatform 403（无用户上下文）。
	if rr := flowReq(control, http.MethodGet, "/api/flow/collector/control", "user-session-token", nil); rr.Code != 401 {
		t.Fatalf("用户会话 token 不得通过采集鉴权: %d", rr.Code)
	}
	if rr := flowReq(s.authMiddleware(s.handleGetFlowCollectors), http.MethodGet, "/api/flow/collectors", token, nil); rr.Code != 401 {
		t.Fatalf("采集 token 不得通过用户鉴权: %d", rr.Code)
	}
	// 未启用 ingest 403 且不落批次。
	day := cntime.DayCompactOf(time.Now())
	body := map[string]any{
		"batch_id": "batch_mkt_0001", "snapshot_id": "snap_mkt_0001", "kind": "market",
		"phase": "intraday", "trade_date": day, "seq": 0, "is_last": true,
		"payload": map[string]any{"flow": map[string]any{
			"date": day, "main_net": -1.0, "main_pct": nil, "small_net": 1.0,
			"medium_net": 2.0, "large_net": 3.0, "super_large_net": -4.0,
		}},
	}
	if rr := flowPost(t, s, token, body); rr.Code != 403 || flowCode(t, rr) != "collector_disabled" {
		t.Fatalf("disabled ingest 应 403 collector_disabled: %d %s", rr.Code, rr.Body.String())
	}
	if _, ok := db.GetCompleteFlowMarketSnapshot(day, time.Now()); ok {
		t.Fatal("disabled ingest 不得落完成快照")
	}

	// 打开 enabled 后同一批可完成且幂等。
	if _, err := db.SetFlowCollectorEnabled(cid, true); err != nil {
		t.Fatal(err)
	}
	rr = flowPost(t, s, token, body)
	if rr.Code != 200 {
		t.Fatalf("enabled ingest 应 200: %d %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), token) || strings.Contains(rr.Body.String(), "payload") {
		t.Fatalf("ingest 响应不得回显 token/payload: %s", rr.Body.String())
	}
	var res map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &res)
	if res["ok"] != true || res["complete"] != true || res["duplicate"] != false {
		t.Fatalf("ingest 响应不符: %v", res)
	}
	if _, ok := db.GetCompleteFlowMarketSnapshot(day, time.Now()); !ok {
		t.Fatal("完成快照应可读")
	}
	// 同 batch 不同字节 -> 409 batch_conflict
	changed := map[string]any{}
	for k, v := range body {
		changed[k] = v
	}
	changed["phase"] = "final"
	if rr := flowPost(t, s, token, changed); rr.Code != 409 || flowCode(t, rr) != "batch_conflict" {
		t.Fatalf("异字节重复 batch 应 409 batch_conflict: %d %s", rr.Code, rr.Body.String())
	}
	// 尾随字节/未知字段/超限/非今日。
	cases := []struct {
		name string
		raw  []byte
		want int
		code string
	}{
		{"unknown", []byte(`{"batch_id":"batch_x_0001","snapshot_id":"snap_x_0001","kind":"market","phase":"intraday","trade_date":"` + day + `","seq":0,"is_last":true,"payload":{},"collector_id":"fc_x"}`), 400, "bad_request"},
		{"progress_on_market", []byte(`{"batch_id":"batch_x_0002","snapshot_id":"snap_x_0001","kind":"market","phase":"intraday","trade_date":"` + day + `","seq":0,"is_last":true,"payload":{},"progress":{"codes_total":1,"codes_no_data":0,"codes_error":0,"skipped_bse":0,"elapsed_sec":0,"aborted_reason":""}}`), 400, "bad_request"},
		{"trailing", []byte(`{} {}`), 400, "bad_request"},
		{"too_large", []byte(`{"x":"` + strings.Repeat("a", 49153) + `"}`), 413, "payload_too_large"},
		{"old_date", []byte(`{"batch_id":"batch_x_0003","snapshot_id":"snap_x_0001","kind":"market","phase":"intraday","trade_date":"20200101","seq":0,"is_last":true,"payload":{}}`), 422, "trade_date_not_today"},
	}
	for _, tc := range cases {
		rr := flowReq(s.flowCollectorMiddleware(s.handlePostFlowIngest), http.MethodPost, "/api/flow/ingest", token, tc.raw)
		if rr.Code != tc.want || flowCode(t, rr) != tc.code {
			t.Fatalf("%s: want %d/%s got %d/%s (%s)", tc.name, tc.want, tc.code, rr.Code, flowCode(t, rr), rr.Body.String())
		}
	}
	// 无效/空 token 401。
	for _, tok := range []string{"", "fcol_bad.token", "fcol_" + cid + ".wrong"} {
		if rr := flowReq(control, http.MethodGet, "/api/flow/collector/control", tok, nil); rr.Code != 401 {
			t.Fatalf("bad token %q 应 401，got %d", tok, rr.Code)
		}
	}
}

// TestFlowIngestCollectorAdminAPIAndRevoke 平台管理员采集点 CRUD/轮换/吊销与旧 token 立即失效。
func TestFlowIngestCollectorAdminAPIAndRevoke(t *testing.T) {
	s, db, dir := newFlowTestServer(t)
	admin, err := s.auth.CreateUser("rootflow", testServerPW, auth.RoleAdmin, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path string, obj any) *httptest.ResponseRecorder {
		var raw []byte
		if obj != nil {
			raw, _ = json.Marshal(obj)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		req = req.WithContext(context.WithValue(req.Context(), ctxUserKey{}, admin))
		rr := httptest.NewRecorder()
		s.handlePostFlowCollectors(rr, req)
		return rr
	}
	// 非平台用户（无上下文）403。
	rrBad := httptest.NewRecorder()
	s.handleGetFlowCollectors(rrBad, httptest.NewRequest(http.MethodGet, "/api/flow/collectors", nil))
	if rrBad.Code != 403 {
		t.Fatalf("未认证应 403, got %d", rrBad.Code)
	}
	// create：一次性 token + no-store，列表不返回哈希/IP。
	rr := call(http.MethodPost, "/api/flow/collectors", map[string]any{
		"action": "create", "name": "facai2026", "gateway_url": "http://box.example:8789/",
		"relay_enabled": true,
	})
	if rr.Code != 200 {
		t.Fatalf("create 应 200: %d %s", rr.Code, rr.Body.String())
	}
	var created map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &created)
	token, _ := created["token"].(string)
	cid, _ := created["collector_id"].(string)
	if !strings.HasPrefix(token, "fcol_"+cid+".") || created["enabled"] != false ||
		created["relay_enabled"] != true || created["gateway_url"] != "http://box.example:8789" {
		t.Fatalf("create 响应不符: %v", created)
	}
	if strings.Contains(rr.Body.String(), "token_sha256") || strings.Contains(rr.Body.String(), "last_remote_ip") {
		t.Fatalf("create 响应泄露内部列: %s", rr.Body.String())
	}
	// create 带 collector_id -> 400；set_enabled/set_relay/rotate/revoke。
	if rr := call(http.MethodPost, "/api/flow/collectors", map[string]any{
		"action": "create", "name": "bad", "collector_id": "fc_12345678",
	}); rr.Code != 400 {
		t.Fatalf("create 带 collector_id 应 400: %d", rr.Code)
	}
	if rr := call(http.MethodPost, "/api/flow/collectors", map[string]any{
		"action": "set_enabled", "collector_id": cid, "enabled": true,
	}); rr.Code != 200 {
		t.Fatalf("set_enabled 应 200: %d %s", rr.Code, rr.Body.String())
	}
	if c, _ := db.GetFlowCollector(cid); !c.Enabled || c.ControlRevision < 2 {
		t.Fatalf("set_enabled 后状态不符: %+v", c)
	}
	if rr := call(http.MethodPost, "/api/flow/collectors", map[string]any{
		"action": "rotate_token", "collector_id": cid,
	}); rr.Code != 200 || strings.Contains(rr.Body.String(), "token_sha256") {
		t.Fatalf("rotate_token 应 200 且不回显哈希: %d %s", rr.Code, rr.Body.String())
	} else {
		var rot map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &rot)
		newTok, _ := rot["token"].(string)
		if newTok == "" || newTok == token {
			t.Fatalf("rotate 应返回新一次性 token: %v", rot)
		}
		// 旧 token 立即失效；enabled 不因轮换隐式改写。
		control := s.flowCollectorMiddleware(s.handleGetFlowCollectorControl)
		if rr := flowReq(control, http.MethodGet, "/api/flow/collector/control", token, nil); rr.Code != 401 {
			t.Fatalf("旧 token 轮换后应 401: %d", rr.Code)
		}
		if rr := flowReq(control, http.MethodGet, "/api/flow/collector/control", newTok, nil); rr.Code != 200 {
			t.Fatalf("新 token 应 200: %d", rr.Code)
		}
	}
	// 列表：公开字段齐全、无敏感列；last_seen_at 来自 control 触达。
	rrList := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/flow/collectors", nil)
	req = req.WithContext(context.WithValue(req.Context(), ctxUserKey{}, admin))
	s.handleGetFlowCollectors(rrList, req)
	if rrList.Code != 200 || strings.Contains(rrList.Body.String(), "token_sha256") ||
		strings.Contains(rrList.Body.String(), "last_remote_ip") {
		t.Fatalf("collectors 列表异常: %d %s", rrList.Code, rrList.Body.String())
	}
	var listed struct {
		Collectors []map[string]any `json:"collectors"`
	}
	_ = json.Unmarshal(rrList.Body.Bytes(), &listed)
	if len(listed.Collectors) != 1 || listed.Collectors[0]["last_seen_at"] == "" {
		t.Fatalf("列表应含采集点与 last_seen_at: %+v", listed)
	}
	// revoke 幂等 409 后续动作；状态读数不补假值。
	if rr := call(http.MethodPost, "/api/flow/collectors", map[string]any{
		"action": "revoke", "collector_id": cid,
	}); rr.Code != 200 {
		t.Fatalf("revoke 应 200: %d %s", rr.Code, rr.Body.String())
	}
	if rr := call(http.MethodPost, "/api/flow/collectors", map[string]any{
		"action": "revoke", "collector_id": cid,
	}); rr.Code != 200 {
		t.Fatalf("重复 revoke 应幂等 200: %d", rr.Code)
	}
	if rr := call(http.MethodPost, "/api/flow/collectors", map[string]any{
		"action": "set_enabled", "collector_id": cid, "enabled": true,
	}); rr.Code != 409 || !strings.Contains(rr.Body.String(), "collector_revoked") {
		t.Fatalf("吊销后 set_enabled 应 409: %d %s", rr.Code, rr.Body.String())
	}
	if rr := call(http.MethodPost, "/api/flow/collectors", map[string]any{
		"action": "set_enabled", "collector_id": "fc_missing_0001", "enabled": true,
	}); rr.Code != 404 {
		t.Fatalf("未知 collector 应 404: %d", rr.Code)
	}
	// status.flow 读数：12 键存在/缺数 known=false 不补 0。
	out := map[string]interface{}{}
	now := time.Now()
	s.fillCloudFlowReadout(out, now)
	if out["flow_cloud_market_known"] != false || out["flow_cloud_sector_known"] != false {
		t.Fatalf("无快照应 known=false: %v", out)
	}
	if _, ok := out["flow_cloud_market_age_sec"]; ok {
		t.Fatalf("缺失时不得补年龄 0: %v", out)
	}
	if out["flow_collector_registered"] != 1 || out["flow_collector_enabled"] != 0 {
		t.Fatalf("采集点计数不符: %v", out)
	}
	_ = dir
}
