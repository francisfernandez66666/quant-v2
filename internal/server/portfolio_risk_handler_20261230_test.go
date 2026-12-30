// portfolio_risk_handler_20261230_test.go §TQ-RISKMODEL：账号级只读风险日报权限与隔离锁。
package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/riskmodel"
)

// TestPortfolioRiskHandlerAccountScope：未认证 401；用户 A 请求 B 或家庭聚合 403；
// 用户 A 只收到 A 的报告（B 的标记不可见）；无 A 报告时返回 available=false。
func TestPortfolioRiskHandlerAccountScope(t *testing.T) {
	s := newTestServerAuth(t)
	dir := t.TempDir()
	s.researchDir = dir
	reportDir := filepath.Join(dir, "reports")
	if err := os.MkdirAll(reportDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	alice, err := s.auth.CreateUser("risk_alice", testServerPW, "", nil, 30)
	if err != nil || alice == nil {
		t.Fatalf("create alice: %v", err)
	}
	bob, err := s.auth.CreateUser("risk_bob", testServerPW, "", nil, 30)
	if err != nil || bob == nil {
		t.Fatalf("create bob: %v", err)
	}
	day := "20261230"
	aliceAlias := riskmodel.UserAliasHash(alice.ID)
	bobAlias := riskmodel.UserAliasHash(bob.ID)
	if err := os.WriteFile(filepath.Join(reportDir, "portfolio_risk_"+day+"_"+aliceAlias+".json"),
		[]byte(`{"trade_date":"20261230","scope":"account","user_alias_hash":"`+aliceAlias+`","available":true,"marker":"ALICE_ONLY","pred_vol":0.12}`), 0o644); err != nil {
		t.Fatalf("write alice report: %v", err)
	}
	if err := os.WriteFile(filepath.Join(reportDir, "portfolio_risk_"+day+"_"+bobAlias+".json"),
		[]byte(`{"trade_date":"20261230","scope":"account","user_alias_hash":"`+bobAlias+`","available":true,"marker":"BOB_SECRET"}`), 0o644); err != nil {
		t.Fatalf("write bob report: %v", err)
	}
	call := func(token, query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/research/portfolio-risk"+query, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rr := httptest.NewRecorder()
		s.authMiddleware(s.handleResearchPortfolioRisk)(rr, req)
		return rr
	}
	// 未认证 401。
	if rr := call("", "?day="+day); rr.Code != 401 {
		t.Fatalf("未认证应 401，got %d", rr.Code)
	}
	// 越权 user/uid/user_id/account 与 family scope 一律 403。
	for _, q := range []string{
		"?day=" + day + "&user=" + bob.ID,
		"?day=" + day + "&uid=" + bob.ID,
		"?day=" + day + "&user_id=" + bob.ID,
		"?day=" + day + "&account=" + bob.ID,
		"?day=" + day + "&scope=family",
	} {
		if rr := call(alice.Token, q); rr.Code != 403 {
			t.Fatalf("越权请求 %s 应 403，got %d", q, rr.Code)
		}
	}
	// 自己可以带自己的 user 参数；只拿到 A 的报告。
	rr := call(alice.Token, "?day="+day+"&user="+alice.ID)
	if rr.Code != 200 {
		t.Fatalf("本人请求应 200，got %d body=%s", rr.Code, rr.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应: %v", err)
	}
	if body["marker"] != "ALICE_ONLY" || body["scope"] != "account" || body["user_alias_hash"] != aliceAlias || body["available"] != true {
		t.Fatalf("A 只应看到自己的报告: %+v", body)
	}
	if strings.Contains(rr.Body.String(), "BOB_SECRET") || strings.Contains(rr.Body.String(), bob.ID) {
		t.Fatalf("响应不得泄露 B 的数据/raw uid: %s", rr.Body.String())
	}
	// Bob 只看得到 B 的报告；A 的另一天缺报告时返回 available=false 而非 B 的报告。
	rrB := call(bob.Token, "?day="+day)
	if rrB.Code != 200 || !strings.Contains(rrB.Body.String(), "BOB_SECRET") {
		t.Fatalf("B 应看到自己的报告: %d %s", rrB.Code, rrB.Body.String())
	}
	rrMiss := call(alice.Token, "?day=20261229")
	if rrMiss.Code != 200 || !strings.Contains(rrMiss.Body.String(), `"available":false`) {
		t.Fatalf("缺报告应 available=false: %d %s", rrMiss.Code, rrMiss.Body.String())
	}
	// 非法 day 400。
	if rrBad := call(alice.Token, "?day=2026123x"); rrBad.Code != 400 {
		t.Fatalf("非法 day 应 400，got %d", rrBad.Code)
	}
}
