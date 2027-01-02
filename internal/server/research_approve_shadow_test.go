// research_approve_shadow_test.go §FUYAO-S3-SHADOW-APPROVAL（§436）HTTP 层行为锁。
// English: HTTP-layer tests for explicit rule_arm approval body parsing/conflict and grayscale isolation.
package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

// newShadowApproveCandidate 建一条可审批的 factor 候选并返回 ID。
func newShadowApproveCandidate(t *testing.T, db *store.DB) int64 {
	t.Helper()
	id, err := db.SaveCandidate(&store.Candidate{
		Kind: "factor", Status: store.CandProposed,
		Factors: `["RDRatio"]`,
		Weights: `{"weights":{"RDRatio":1.0},"directions":{"RDRatio":1},"buy_threshold":70}`,
		Params:  `{}`, Horizon: 5,
	})
	if err != nil || id <= 0 {
		t.Fatalf("SaveCandidate: id=%d err=%v", id, err)
	}
	return id
}

// postShadowApprove 走 handleResearchApprove 并返回响应记录器。
func postShadowApprove(s *Server, id int64, body string) *httptest.ResponseRecorder {
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(http.MethodPost, "/api/research/candidates/1/approve", nil)
	} else {
		req = httptest.NewRequest(http.MethodPost, "/api/research/candidates/1/approve", strings.NewReader(body))
	}
	req.SetPathValue("id", itoa(id))
	rr := httptest.NewRecorder()
	s.handleResearchApprove(rr, req)
	return rr
}

// TestResearchApproveShadowBody 覆盖显式 shadow JSON body、空 body legacy、非法 body 400、
// 冲突 409 与离线/自动开关存在时人工审批仍可用。
func TestResearchApproveShadowBody(t *testing.T) {
	s, db, dir := newTestResearchServer(t)
	id := newShadowApproveCandidate(t, db)

	// 显式 shadow → 200 + rule_arm 回显 + 落盘 shadow/rule_arm。
	rr := postShadowApprove(s, id, `{"rule_arm":"shadow"}`)
	if rr.Code != 200 {
		t.Fatalf("shadow 审批应 200，got %d body=%s", rr.Code, rr.Body.String())
	}
	var resp map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if resp["rule_arm"] != "shadow" || resp["status"] != "ok" {
		t.Fatalf("响应回显不符: %v", resp)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "applied_factors.json"))
	if err != nil {
		t.Fatalf("applied_factors.json 未生成: %v", err)
	}
	var entries []research.AppliedFactorEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("解析 applied_factors 失败: %v", err)
	}
	if len(entries) != 1 || !entries[0].Shadow || entries[0].RuleArm != "shadow" {
		t.Fatalf("落盘条目不符: %+v", entries)
	}

	// 空 body legacy → 200 且不写 rule_arm 回显（同一候选第二次审批保持旧行为）。
	id2 := newShadowApproveCandidate(t, db)
	rr = postShadowApprove(s, id2, "")
	if rr.Code != 200 {
		t.Fatalf("空 body legacy 应 200，got %d body=%s", rr.Code, rr.Body.String())
	}
	resp = map[string]string{}
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if _, has := resp["rule_arm"]; has {
		t.Fatalf("legacy 空 body 不应回显 rule_arm: %v", resp)
	}

	// 非法值/未知字段/空对象/类型不符/多 JSON 对象/超 4KB → 400，且不写盘。
	id3 := newShadowApproveCandidate(t, db)
	for name, body := range map[string]string{
		"off":       `{"rule_arm":"off"}`,
		"unknown":   `{"rule_arm":"shadow","x":1}`,
		"empty_obj": `{}`,
		"wrongtype": `{"rule_arm":123}`,
		"two_objs":  `{"rule_arm":"shadow"}{"rule_arm":"live"}`,
		"garbage":   `{"rule_arm":"shadow"} trailing`,
		"too_big":   `{"rule_arm":"` + strings.Repeat("a", 5000) + `"}`,
	} {
		rr = postShadowApprove(s, id3, body)
		if rr.Code != 400 {
			t.Fatalf("%s 应 400，got %d body=%s", name, rr.Code, rr.Body.String())
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "applied_factors.json")); err != nil {
		t.Fatalf("前置落盘消失: %v", err)
	}
	entries, _ = research.ListAppliedFactorRules(dir)
	for _, e := range entries {
		if e.ID == "fac_"+itoa(id3) {
			t.Fatalf("非法 body 不得落盘候选 %d 条目", id3)
		}
	}

	// 冲突 409：已存在同 ID 但不同 CandID 的条目。
	id4 := newShadowApproveCandidate(t, db)
	entries, _ = research.ListAppliedFactorRules(dir)
	entries = append(entries, research.AppliedFactorEntry{
		ID: "fac_" + itoa(id4), Name: "冲突条目", Enabled: true, CandID: 999999,
		Factors: []string{"RDRatio"}, Weights: map[string]float64{"RDRatio": 1},
		Directions: map[string]int{"RDRatio": 1}, BuyThreshold: 70,
		AdjBasis: "x", Shadow: true, RuleArm: "shadow",
	})
	seed, _ := json.Marshal(entries)
	if err := os.WriteFile(filepath.Join(dir, "applied_factors.json"), seed, 0600); err != nil {
		t.Fatalf("预置冲突条目失败: %v", err)
	}
	rr = postShadowApprove(s, id4, `{"rule_arm":"shadow"}`)
	if rr.Code != 409 {
		t.Fatalf("冲突应 409，got %d body=%s", rr.Code, rr.Body.String())
	}
}

// TestResearchGrayscaleDoesNotAcceptArm 灰度接口即使带 body 也不产生 applied_factors.json 改动。
func TestResearchGrayscaleDoesNotAcceptArm(t *testing.T) {
	s, db, dir := newTestResearchServer(t)
	id := newShadowApproveCandidate(t, db)
	req := httptest.NewRequest(http.MethodPost, "/api/research/candidates/1/grayscale", strings.NewReader(`{"rule_arm":"shadow"}`))
	req.SetPathValue("id", itoa(id))
	rr := httptest.NewRecorder()
	s.handleResearchGrayscale(rr, req)
	if rr.Code != 200 {
		t.Fatalf("灰度应 200，got %d body=%s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "applied_factors.json")); err == nil {
		t.Fatalf("灰度接口带 arm 不得写 applied_factors.json")
	}
	if _, err := os.Stat(filepath.Join(dir, "grayscale_rules.json")); err != nil {
		t.Fatalf("灰度应写 grayscale_rules.json: %v", err)
	}
	if _, err := research.ListAppliedFactorRules(dir); err != nil {
		t.Fatalf("读取 applied_factors 失败: %v", err)
	}
	entries, _ := research.ListAppliedFactorRules(dir)
	if len(entries) != 0 {
		t.Fatalf("灰度不得产生因子条目: %+v", entries)
	}
}

// TestResearchGrayscaleUnifiedManualLock §500 A4：灰度经统一审批服务后人工锁齐备，
// 自动裁决对该候选报 manual_locked（灰度不再绕过 DecideCandidate）。
func TestResearchGrayscaleUnifiedManualLock(t *testing.T) {
	s, db, dir := newTestResearchServer(t)
	id := newShadowApproveCandidate(t, db)
	req := httptest.NewRequest(http.MethodPost, "/api/research/candidates/1/grayscale", nil)
	req.SetPathValue("id", itoa(id))
	rr := httptest.NewRecorder()
	s.handleResearchGrayscale(rr, req)
	if rr.Code != 200 {
		t.Fatalf("灰度应 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	c, err := db.CandidateByID(id)
	if err != nil || c == nil {
		t.Fatalf("candidate: %v", err)
	}
	if c.Status != research.StatusGrayscale {
		t.Fatalf("状态应 grayscale, got %s", c.Status)
	}
	if c.DecisionSource != "manual" || c.ManualDecidedAt == "" {
		t.Fatalf("灰度后人工锁应齐备, got source=%s at=%q", c.DecisionSource, c.ManualDecidedAt)
	}
	if _, err := os.Stat(filepath.Join(dir, "grayscale_rules.json")); err != nil {
		t.Fatalf("grayscale_rules.json 应存在: %v", err)
	}
	// auto-adjudicate 对该候选必须报 manual_locked（不再把 grayscale 状态当可推进白名单）。
	_, derr := research.DecideCandidate(db, dir, research.DecisionRequest{
		CandidateID: id, Action: research.DecisionApprove, Source: "auto"})
	if derr == nil || derr.Error() != research.ErrManualDecisionLocksAuto.Error() {
		t.Fatalf("自动裁决应报人工锁, got %v", derr)
	}
}
