package server

import "quant-trading-v2/internal/auth"

// forbiddenMessage 把内部权限键映射为对外的中文可读文案（§S03-20261220）。
//
// 为什么需要这一层：2026-12-20 上线前复验实测，普通用户打 /api/admin/users 拿到
// `{"error":"no permission: user_admin"}`、打 /api/qmt/halt 拿到
// `{"error":"no permission: trading_admin|quant_trade"}`——响应体直接泄露了内部权限键的
// 命名与组合关系，等于把"要拿到哪个位才能越权"的清单交给对方。前端的权限判定早已改成
// 只看 HTTP 状态码（web/src/api/index.js 的 isForbidden），所以这里只换文案、不动判定。
//
// 规则（硬约束，门禁 §369 钉住）：
//  1. 任何情况下不得把权限键名（user_admin/trading_admin/quant_trade/...）或英文
//     "no permission" 写进响应体；
//  2. 完整权限键只进 opslog（各 strict* 中间件在拒绝时已记录，permMiddleware 本次补上）；
//  3. 多权限场景按"最贴近用户动作"的优先级取第一条命中；无命中统一兜底"权限不足"。
//
// 优先级顺序的理由：交易/实盘是钱相关动作，用户最需要知道的是"我没有实盘权限"，
// 而不是组合里的第二个键；资金、配置、运维同理；user_admin 与 research_approve 相对
// 温和，排在后面。跨权限组合如 strictAllPermsMiddleware(user_admin, trading_admin)
// 会先命中交易权限——若 owner 以后希望组合统一为"权限不足"，只改本函数一处即可。
func forbiddenMessage(perms ...string) string {
	// has 判断本次要求里是否含某个权限位（空参返回 false，走兜底）。
	has := func(want string) bool {
		for _, p := range perms {
			if p == want {
				return true
			}
		}
		return false
	}
	switch {
	case has(auth.PermTradingAdmin) || has(auth.PermQuantTrade):
		return "无权限：需要实盘交易权限"
	case has(auth.PermUserAdmin):
		return "无权限：需要用户管理权限"
	case has(auth.PermResearchApprove):
		return "无权限：需要研究审批权限"
	case has(auth.PermFundsAdmin):
		return "无权限：需要资金管理权限"
	case has(auth.PermConfigAdmin):
		return "无权限：需要系统配置权限"
	case has(auth.PermOpsAdmin):
		return "无权限：需要运维权限"
	default:
		return "无权限：权限不足"
	}
}
