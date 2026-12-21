// advice_per_account_20261207_test.go — §ADVICE-PER-ACCOUNT（2026-12-07）读面归属锁。
//
// 事故：facai2027 的 `/api/positions/advice` 在自己缓存为空时回落到运营账号，
// 屏上显示 admin 的票（皇台酒业/华东重机）。本文件锁两件事：
//  1. 行为：A 账号缓存空、B 账号缓存有值时，A 只得到空表（不串 B 的建议）；
//  2. 结构：handleRealAdvice 内不许再出现 operatorID() 回落（回潮即红）。
package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/store"
)

func TestAdviceReadIsPerAccount(t *testing.T) {
	s, _ := newAdminTestServer(t)
	db, err := store.Open(filepath.Join(t.TempDir(), "live.db"))
	if err != nil {
		t.Fatalf("open live db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	s.liveDB = db
	s.SetEngineController(fakeCtrl{})
	s.sse = NewSSEBroker()

	// B 账号有一轮建议（code 000995），A 账号没有。
	s.sse.BroadcastTo("u_b", map[string]interface{}{
		"type":    "real_advice",
		"advices": []map[string]interface{}{{"code": "000995", "name": "皇台酒业"}},
	})

	// read 用指定账号的请求上下文调真 handler，返回该账号看到的建议数组。
	read := func(uid string) []interface{} {
		req := f2WithUser(httptest.NewRequest(http.MethodGet, "/api/positions/advice", nil), uid)
		rec := httptest.NewRecorder()
		s.handleRealAdvice(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("uid=%s status=%d body=%s", uid, rec.Code, rec.Body.String())
		}
		var body struct {
			Advices []interface{} `json:"advices"`
			At      string        `json:"cached_at"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("uid=%s decode: %v body=%s", uid, err, rec.Body.String())
		}
		return body.Advices
	}

	if got := read("u_a"); len(got) != 0 {
		t.Fatalf("u_a must NOT see u_b's advice, got %v", got)
	}
	if got := read("u_b"); len(got) != 1 {
		t.Fatalf("u_b must see its own advice, got %v", got)
	}
}

// TestHandleRealAdviceHasNoOperatorFallback 结构锁：读面不许再回落运营账号
// （回潮后 A 账号的空缓存会拿到 B/admin 的建议，屏上就是别人的票）。
func TestHandleRealAdviceHasNoOperatorFallback(t *testing.T) {
	rawBytes, err := os.ReadFile("qmt_client.go")
	if err != nil {
		t.Fatalf("read qmt_client.go: %v", err)
	}
	raw := string(rawBytes)
	body := raw[strings.Index(raw, "func (s *Server) handleRealAdvice("):]
	body = body[:strings.Index(body, "\nfunc ")]
	if strings.Contains(body, "operatorID()") {
		t.Fatal("handleRealAdvice must not fall back to the operator account")
	}
	if !strings.Contains(body, "LastRealAdvice(uid)") {
		t.Fatal("handleRealAdvice must read the caller's own advice cache")
	}
}
