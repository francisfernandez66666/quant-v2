package server

import (
	"net/http"
	"strings"
	"testing"

	"quant-trading-v2/internal/auth"
)

// TestSetupWeakPasswordReturns400 §S01：/setup 弱口令必须 400（旧口径落到 500），且成功后合规口令 200。
func TestSetupWeakPasswordReturns400(t *testing.T) {
	s := newW2aSetupServer(t, "")
	rr := w2aPost(t, s, `{"username":"root","password":"123"}`, "")
	if rr.Code != 400 {
		t.Fatalf("弱口令 /setup 应 400，实得 %d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "至少 8 位") {
		t.Fatalf("400 body 应含策略文案「至少 8 位」，实得 %s", rr.Body.String())
	}
	rr = w2aPost(t, s, `{"username":"root","password":"test-only-pw"}`, "")
	if rr.Code != 200 {
		t.Fatalf("合规口令 /setup 应 200，实得 %d body=%s", rr.Code, rr.Body.String())
	}
}

// TestAdminCreateUserWeakPasswordReturns400 §S01：开户弱口令 400 而非 409，且不创建用户。
func TestAdminCreateUserWeakPasswordReturns400(t *testing.T) {
	s, admin := newAdminTestServer(t)
	rr := adminDo(s, adminReq(s, admin, http.MethodPost, "/api/admin/users",
		`{"username":"weakling","password":"123","role":"user","perms":[]}`))
	if rr.Code != 400 {
		t.Fatalf("弱口令开户应 400，实得 %d body=%s", rr.Code, rr.Body.String())
	}
	for _, u := range s.auth.ListUsers() {
		if u.Username == "weakling" {
			t.Fatalf("弱口令开户不应落库用户：%+v", u)
		}
	}
}

// TestTenantCreateWeakAdminPasswordReturns400AndNoTenant §S01：租户管理员弱口令 400，
// 且租户**不会被先建出来**（避免留下有租户无管理员的半成品）。
func TestTenantCreateWeakAdminPasswordReturns400AndNoTenant(t *testing.T) {
	s, platform := newAdminTestServer(t)
	before := len(s.auth.ListTenants())
	rr := adminDo(s, adminReq(s, platform, http.MethodPost, "/api/tenants",
		`{"name":"弱口令租户","quota":{"max_users":3,"api_rate_per_min":30},"admin":{"username":"tc","password":"123"}}`))
	if rr.Code != 400 {
		t.Fatalf("租户管理员弱口令应 400，实得 %d body=%s", rr.Code, rr.Body.String())
	}
	if after := len(s.auth.ListTenants()); after != before {
		t.Fatalf("弱口令不得创建租户：before=%d after=%d", before, after)
	}
}

// TestAdminResetPasswordWeakReturns400 §S01：重置密码弱口令 400，旧口令仍可登录。
func TestAdminResetPasswordWeakReturns400(t *testing.T) {
	s, admin := newAdminTestServer(t)
	u, err := s.auth.CreateUser("resetme", testServerPW, auth.RoleUser, nil, 0)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	rr := adminDo(s, adminReq(s, admin, http.MethodPost, "/api/admin/users/"+u.ID+"/password",
		`{"password":"123"}`))
	if rr.Code != 400 {
		t.Fatalf("弱口令重置应 400，实得 %d body=%s", rr.Code, rr.Body.String())
	}
	if _, err := s.auth.Login("resetme", testServerPW); err != nil {
		t.Fatalf("弱口令重置失败后旧口令应仍可登录：%v", err)
	}
}
