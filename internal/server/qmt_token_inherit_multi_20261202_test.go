// qmt_token_inherit_multi_20261202_test.go — §A3-5 行为锁（2026-12-02）。
//
// 口径：**多实盘账号**部署下，`userForQMTToken` 的"继承腿"只允许落到平台运营者。
// 单实盘账号/纯模拟盘部署保持旧形态（升级不许变成全员 401）。
package server

import (
	"net/http"
	"testing"
)

// TestInheritedTokenOnlyResolvesToOperatorWhenMultiLive 两个实盘账号都没有自有钥匙时，
// 全局兜底那把只能解析到运营者，不许被任意成员账号认领（串账入口）。
func TestInheritedTokenOnlyResolvesToOperatorWhenMultiLive(t *testing.T) {
	s, admin := newAdminTestServer(t)
	seedGlobalQMTKey(t, s, "MULTI-PROD-KEY")

	m1, err := s.auth.CreateUser("multi1", "pw-multi1", "user", nil, 0)
	if err != nil {
		t.Fatalf("create m1: %v", err)
	}
	m2, err := s.auth.CreateUser("multi2", "pw-multi2", "user", nil, 0)
	if err != nil {
		t.Fatalf("create m2: %v", err)
	}
	// 两个账号各自签发自己的钥匙并开实盘（多实盘账号形态）。
	for i, u := range []string{m1.ID, m2.ID} {
		body := `{"enabled":true,"token":"OWN-KEY-` + string(rune('A'+i)) + `"}`
		if rr := adminDo(s, adminReq(s, admin, http.MethodPost,
			"/api/admin/users/"+u+"/config/qmt", body)); rr.Code != 200 {
			t.Fatalf("启用实盘 %s 期望 200, got %d body=%s", u, rr.Code, rr.Body.String())
		}
	}
	if got := s.liveQMTAccountCount(); got < 2 {
		t.Fatalf("前置条件不成立：应至少两个实盘账号, got %d", got)
	}
	// 摘掉两把自有钥匙（enabled 保持 true）⇒ 只剩全局兜底位持有 MULTI-PROD-KEY。
	for _, u := range []string{m1.ID, m2.ID} {
		if rr := adminDo(s, adminReq(s, admin, http.MethodPost,
			"/api/admin/users/"+u+"/config/qmt", `{"token":""}`)); rr.Code != 200 {
			t.Fatalf("撤销自有钥匙 %s 期望 200, got %d body=%s", u, rr.Code, rr.Body.String())
		}
	}
	got := s.userForQMTToken("MULTI-PROD-KEY")
	if got == m1.ID || got == m2.ID {
		t.Fatalf("§A3-5 违例：多实盘账号下继承腿落到了成员账号 %q（应只允许运营者 %q）", got, admin.ID)
	}
	if got != "" && got != admin.ID {
		t.Fatalf("继承腿只允许解析到运营者，got %q", got)
	}
}
