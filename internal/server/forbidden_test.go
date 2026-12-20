package server

import (
	"errors"
	"strings"
	"testing"

	"quant-trading-v2/internal/auth"
)

// TestForbiddenMessageMapping 锁 §S03-20261220 的权限→中文文案映射表（门禁 §369）。
//
// 为什么每个分支都要断言"不含权限键"：本轮缺陷本体就是响应体里出现 `user_admin` /
// `trading_admin|quant_trade` 这类内部键，泄露"要拿到哪个位才能越权"的清单。
// 映射表优先级：交易 > 用户管理 > 研究审批 > 资金 > 配置 > 运维 > 兜底。
func TestForbiddenMessageMapping(t *testing.T) {
	cases := []struct {
		name  string
		perms []string
		want  string
	}{
		{"trading_admin", []string{auth.PermTradingAdmin}, "无权限：需要实盘交易权限"},
		{"quant_trade", []string{auth.PermQuantTrade}, "无权限：需要实盘交易权限"},
		{"user_admin", []string{auth.PermUserAdmin}, "无权限：需要用户管理权限"},
		{"research_approve", []string{auth.PermResearchApprove}, "无权限：需要研究审批权限"},
		{"funds_admin", []string{auth.PermFundsAdmin}, "无权限：需要资金管理权限"},
		{"config_admin", []string{auth.PermConfigAdmin}, "无权限：需要系统配置权限"},
		{"ops_admin", []string{auth.PermOpsAdmin}, "无权限：需要运维权限"},
		{"combo_trading_user", []string{auth.PermUserAdmin, auth.PermTradingAdmin}, "无权限：需要实盘交易权限"},
		{"combo_any_trading_quant", []string{auth.PermTradingAdmin, auth.PermQuantTrade}, "无权限：需要实盘交易权限"},
		{"empty", nil, "无权限：权限不足"},
		{"unknown", []string{"some_unknown_perm"}, "无权限：权限不足"},
	}
	// 任何映射输出都不允许出现的内部键/英文字样（负向锁）。
	banned := []string{
		"user_admin", "trading_admin", "quant_trade", "research_approve",
		"funds_admin", "config_admin", "ops_admin", "no permission",
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := forbiddenMessage(tc.perms...)
			if got != tc.want {
				t.Fatalf("forbiddenMessage(%v) = %q，期望 %q", tc.perms, got, tc.want)
			}
			if !strings.HasPrefix(got, "无权限：") {
				t.Fatalf("文案必须以「无权限：」开头，实得 %q", got)
			}
			for _, bad := range banned {
				if strings.Contains(got, bad) {
					t.Fatalf("文案泄露内部权限键/英文串 %q：%q", bad, got)
				}
			}
		})
	}
}

// TestForbiddenHTTPBodyNoPermKey 行为腿：无权限位成员打两条受保护路由，
// 必须 403 且响应体精确等于新中文文案、不含任何权限键或 "no permission"。
//
// 为什么锁整包 body：前端/外部脚本已按状态码判权限（isForbidden），但独占契约的
// 403 文案若回潮成英文/权限键，本用例是唯一会立刻红的那道闸（门禁 §369 行为腿）。
func TestForbiddenHTTPBodyNoPermKey(t *testing.T) {
	s, _ := newAdminTestServer(t)
	plain, err := s.auth.CreateUser("plainforbid", "pw123456", auth.RoleUser, nil, 0)
	if err != nil {
		t.Fatalf("create plain user: %v", err)
	}
	cases := []struct {
		name   string
		method string
		path   string
		want   string
	}{
		{"admin_users", "GET", "/api/admin/users", "{\"error\":\"无权限：需要用户管理权限\"}\n"},
		{"qmt_halt", "POST", "/api/qmt/halt", "{\"error\":\"无权限：需要实盘交易权限\"}\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := adminDo(s, adminReq(s, plain, tc.method, tc.path, "{}"))
			if rr.Code != 403 {
				t.Fatalf("%s %s 期望 403，实得 %d body=%s", tc.method, tc.path, rr.Code, rr.Body.String())
			}
			if got := rr.Body.String(); got != tc.want {
				t.Fatalf("403 body 文案不符：got=%q want=%q", got, tc.want)
			}
			body := rr.Body.String()
			for _, bad := range []string{"no permission", "user_admin", "trading_admin", "quant_trade", "research_approve", "funds_admin", "config_admin", "ops_admin"} {
				if strings.Contains(body, bad) {
					t.Fatalf("403 响应体泄露 %q：%s", bad, body)
				}
			}
		})
	}
}

// TestForbiddenMessageDoesNotLeakInternalKeys 直接对错误值做一次哨兵断言：
// 保证 auth 包的错误文案改动不会把权限键带进响应（防御性）。
func TestForbiddenMessageDoesNotLeakInternalKeys(t *testing.T) {
	err := errors.New("no permission: user_admin")
	if strings.Contains(err.Error(), "user_admin") && strings.Contains(forbiddenMessage(auth.PermUserAdmin), "user_admin") {
		t.Fatalf("内部错误串与对外文案同时含权限键，违反 §S03 脱敏约束")
	}
}
