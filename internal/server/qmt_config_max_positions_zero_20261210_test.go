// qmt_config_max_positions_zero_20261210_test.go — §CLOUD-BOX-UNIFY ITEM-3 的写面行为锁。
//
// 这一条是「出厂值改了、生产账号还卡着」的典型形态：2026-12-10 把 `DefaultQMTConfig`
// 的 `MaxPositions` 从 10 改成 0（0=不限，`risk.checkMaxPositions` 判 `<=0` 直接放行），
// 但**账号级文档里残留显式 6**（`auth.json` 的 `quant_config_json_v1.rules.qmt.max_positions`），
// 而 `POST /api/config/qmt` 当时把下界卡在 1 ⇒ 0 回 400 ⇒ 这个账号永远被 6 只卡住，
// 读面还会显示「最大持仓已取消」。`GET /api/config/qmt` 回的是账号生效值，所以从读面
// 看不出来，只有下单时才暴露（第 7 只票被拒，理由 max_positions）。
//
// 本文件钉三件事：
//  1. `max_positions=0` 必须 200 且落盘生效（这是唯一能覆盖老账号显式 6 的通道）；
//  2. 越界仍必须 400（51 不能悄悄写进去，负值同理）；
//  3. 写 0 不得顺带改动同一个 patch 里的其它键（稀疏 merge 语义）。
//
// English: locks the write channel for the "0 = unlimited" position cap — 0 must persist
// (it is the only way to release accounts holding an explicit legacy value), while
// out-of-range values stay rejected and sibling keys survive the patch untouched.
package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"quant-trading-v2/internal/auth"
)

// postQMTMaxPositions 用管理员的会话令牌打一次 POST /api/config/qmt，返回状态码与响应体。
// English: sends one authenticated POST /api/config/qmt and returns status + body.
func postQMTMaxPositions(t *testing.T, s *Server, admin *auth.User, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/config/qmt", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+admin.Token)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// TestSetQMTConfigMaxPositionsZeroAccepted 0 必须被接受并落盘（否则本批 ITEM-3 在生产无效）。
func TestSetQMTConfigMaxPositionsZeroAccepted(t *testing.T) {
	s, admin, _ := newRegimeTestServer(t)
	uid := admin.ID
	// 先把账号打成显式 6（模拟生产现状：老账号残留值），再验证 0 能覆盖它。
	code, body := postQMTMaxPositions(t, s, admin, `{"max_positions":6}`)
	if code != http.StatusOK {
		t.Fatalf("seed max_positions=6: code=%d body=%s", code, body)
	}
	if got := s.cfg.GetQMTConfigFor(uid).MaxPositions; got != 6 {
		t.Fatalf("seed 未生效: got=%d want=6", got)
	}

	code, body = postQMTMaxPositions(t, s, admin, `{"max_positions":0}`)
	if code != http.StatusOK {
		t.Fatalf("max_positions=0 应被接受（0=不限），实际 code=%d body=%s", code, body)
	}
	if got := s.cfg.GetQMTConfigFor(uid).MaxPositions; got != 0 {
		t.Fatalf("落盘值: got=%d want=0（0=不限，须能覆盖老账号的显式 6）", got)
	}
}

// TestSetQMTConfigMaxPositionsOutOfRangeRejected 越界仍拒（半套配置比不改更难排查）。
func TestSetQMTConfigMaxPositionsOutOfRangeRejected(t *testing.T) {
	s, admin, _ := newRegimeTestServer(t)
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"max_positions":51}`, http.StatusBadRequest},
		{`{"max_positions":-1}`, http.StatusBadRequest},
	} {
		if code, body := postQMTMaxPositions(t, s, admin, tc.body); code != tc.want {
			t.Fatalf("%s: code=%d want=%d body=%s", tc.body, code, tc.want, body)
		}
	}
}

// TestSetQMTConfigMaxPositionsZeroKeepsSiblings 写 0 不得顺带清掉同 patch 的兄弟键。
func TestSetQMTConfigMaxPositionsZeroKeepsSiblings(t *testing.T) {
	s, admin, _ := newRegimeTestServer(t)
	uid := admin.ID
	code, body := postQMTMaxPositions(t, s, admin,
		`{"max_positions":0,"daily_budget_amount":0,"risk_gate":{"single_stock_value_pct":35,"day_loss_limit_pct":0}}`)
	if code != http.StatusOK {
		t.Fatalf("组合 patch: code=%d body=%s", code, body)
	}
	cfg := s.cfg.GetQMTConfigFor(uid)
	if cfg.MaxPositions != 0 || cfg.DailyBudgetAmount != 0 {
		t.Fatalf("qmt 段: max=%d budget=%v", cfg.MaxPositions, cfg.DailyBudgetAmount)
	}
	if cfg.RiskGate.SingleStockValuePct != 35 || cfg.RiskGate.DayLossLimitPct != 0 {
		t.Fatalf("risk_gate 段: single=%v dayloss=%v", cfg.RiskGate.SingleStockValuePct, cfg.RiskGate.DayLossLimitPct)
	}
}
