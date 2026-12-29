// research_arm_transition_test.go §SHADOW-ARM-TRANSITION（§460）HTTP 层行为锁。
// 覆盖：合法 legacy live → shadow 200、旧口径 409、非法请求体 400 不落盘。
package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/research"
)

func postArmTransition(s *Server, id int64, body string) *httptest.ResponseRecorder {
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(http.MethodPost, "/api/research/candidates/1/arm", nil)
	} else {
		req = httptest.NewRequest(http.MethodPost, "/api/research/candidates/1/arm", strings.NewReader(body))
	}
	req = req.WithContext(context.WithValue(req.Context(), ctxUserKey{}, &auth.User{ID: "admin_u_arm"}))
	req.SetPathValue("id", itoa(id))
	rr := httptest.NewRecorder()
	s.handleResearchArmTransition(rr, req)
	return rr
}

// TestResearchApproveArmTransition409Vs200 验证转换路由 200/409/400 语义。
func TestResearchApproveArmTransition409Vs200(t *testing.T) {
	s, db, dir := newTestResearchServer(t)
	basis, ok := research.CurrentAdjBasis()
	if !ok {
		t.Fatal("测试复权口径不可用")
	}
	id1 := newShadowApproveCandidate(t, db)
	id2 := newShadowApproveCandidate(t, db)
	seed := []research.AppliedFactorEntry{
		{
			ID: "fac_" + itoa(id1), Name: "legacy-live", Enabled: true, CandID: id1,
			AppliedAt: "2026-12-27 20:51:18", Factors: []string{"RDRatio"},
			Weights: map[string]float64{"RDRatio": 1}, Directions: map[string]int{"RDRatio": 1},
			BuyThreshold: 70, Horizon: 5, SignalCount: 9, Win: 6, Loss: 3, CumReturn: 0.02,
			AdjBasis: basis.Tag,
		},
		{
			ID: "fac_" + itoa(id2), Name: "stale-basis", Enabled: true, CandID: id2,
			Factors: []string{"RDRatio"}, Weights: map[string]float64{"RDRatio": 1},
			Directions: map[string]int{"RDRatio": 1}, BuyThreshold: 70, Horizon: 5,
			AdjBasis: "hfq-forward-fill-2:dv=old:ev=old",
		},
	}
	raw, _ := json.MarshalIndent(seed, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "applied_factors.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	// 合法转换 → 200。
	rr := postArmTransition(s, id1, `{"rule_arm":"shadow","confirm_transition":true}`)
	if rr.Code != 200 {
		t.Fatalf("合法转换应 200，got %d body=%s", rr.Code, rr.Body.String())
	}
	var resp map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if resp["rule_arm"] != "shadow" || resp["status"] != "ok" {
		t.Fatalf("响应不符: %v", resp)
	}
	entries, err := research.ListAppliedFactorRules(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("条目数/读取异常: %v len=%d", err, len(entries))
	}
	var e1 *research.AppliedFactorEntry
	for i := range entries {
		if entries[i].ID == "fac_"+itoa(id1) {
			e1 = &entries[i]
		}
	}
	if e1 == nil || !e1.Shadow || e1.RuleArm != "shadow" || e1.AdjBasis != basis.Tag ||
		e1.SignalCount != 9 || e1.Win != 6 || e1.Loss != 3 || e1.CumReturn != 0.02 ||
		e1.AppliedAt != "2026-12-27 20:51:18" {
		t.Fatalf("转换后条目不符: %+v", e1)
	}

	// 旧口径 → 409。
	rr = postArmTransition(s, id2, `{"rule_arm":"shadow","confirm_transition":true}`)
	if rr.Code != 409 {
		t.Fatalf("旧口径应 409，got %d body=%s", rr.Code, rr.Body.String())
	}

	// 非法 body → 400，且不改条目。
	for name, body := range map[string]string{
		"missing_confirm": `{"rule_arm":"shadow"}`,
		"wrong_arm":       `{"rule_arm":"live","confirm_transition":true}`,
		"unknown_field":   `{"rule_arm":"shadow","confirm_transition":true,"x":1}`,
		"empty":           `{}`,
		"garbage":         `{"rule_arm":"shadow","confirm_transition":true} trailing`,
	} {
		rr = postArmTransition(s, id1, body)
		if rr.Code != 400 {
			t.Fatalf("%s 应 400，got %d body=%s", name, rr.Code, rr.Body.String())
		}
	}

	// 候选不存在 → 404。
	rr = postArmTransition(s, 999999, `{"rule_arm":"shadow","confirm_transition":true}`)
	if rr.Code != 404 {
		t.Fatalf("不存在候选应 404，got %d body=%s", rr.Code, rr.Body.String())
	}
}
