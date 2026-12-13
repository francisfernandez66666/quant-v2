// paper_distinct_api_test.go — 第 3 步验收：max_distinct_stocks 的 API 设置→回显链路。
//
// 验证用户在前端「仓位上限」标签页填的值，经 POST /api/paper/pool/config 落到引擎，
// 并能立刻从 GET /api/paper/state 读回（写后读一致）。这与 max_positions 走同一入口。
package server

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/paper"
)

func TestPaperDistinctStocksAPIRoundTrip(t *testing.T) {
	s, admin := newAdminTestServer(t)
	pe := paper.New(paper.Config{Enabled: true, FixedAmount: 10000, InitialCapital: 100000},
		filepath.Join(t.TempDir(), "paper.json"))
	s.paper = pe
	invalidatePaperStateCacheAll()
	t.Cleanup(invalidatePaperStateCacheAll)

	readDistinct := func() int {
		t.Helper()
		rr := adminDo(s, adminReq(s, admin, http.MethodGet, "/api/paper/state", ""))
		if rr.Code != 200 {
			t.Fatalf("GET /api/paper/state 应 200, got %d body=%s", rr.Code, rr.Body.String())
		}
		var body struct {
			MaxDistinctStocks int `json:"max_distinct_stocks"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
			t.Fatalf("解 state 失败: %v body=%s", err, rr.Body.String())
		}
		return body.MaxDistinctStocks
	}
	post := func(body string) {
		t.Helper()
		rr := adminDo(s, adminReq(s, admin, http.MethodPost, "/api/paper/pool/config", body))
		if rr.Code != 200 {
			t.Fatalf("POST pool/config 应 200, got %d body=%s", rr.Code, rr.Body.String())
		}
	}

	// 初始 0=不设限（零值兼容）
	if got := readDistinct(); got != 0 {
		t.Fatalf("初始应 0（不设限）, got %d", got)
	}
	// 设置 3 → 立刻回显 3（写后读一致，缓存已失效）
	post(`{"max_distinct_stocks":3}`)
	if got := readDistinct(); got != 3 {
		t.Fatalf("设置 3 后应回显 3, got %d", got)
	}
	// 设为 0 → 回到不设限（0 必须能被显式写回，不能被当成"未携带"忽略）
	post(`{"max_distinct_stocks":0}`)
	if got := readDistinct(); got != 0 {
		t.Fatalf("设置 0（不设限）后应回显 0, got %d", got)
	}
	// 不带该字段 → 保持原值（宽松语义：不触碰就不改）
	post(`{"max_distinct_stocks":2}`)
	post(`{"pool_caps":{}}`)
	if got := readDistinct(); got != 2 {
		t.Fatalf("未携带 max_distinct_stocks 时应保持 2, got %d", got)
	}
}
