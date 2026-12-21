package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/opslog"
)

// writeJSON 以 JSON 格式写入响应：设置 Content-Type、状态码并编码序列化 v。
// §GAP-20260826 补 Cache-Control: no-store：行情/信号类接口数据每 5s 变化，禁止任何缓存——
// Android WebView 与运营商透明代理对无缓存头的 GET JSON 可能启发式缓存，导致 APK 端
// 「股价不自动刷新/显示陈旧价」。所有 JSON API 统一走本函数出口，一处设置全站生效。
// English: writeJSON emits JSON with Content-Type, status code and Cache-Control: no-store.
// English: Quote/signal payloads change every 5s; without explicit no-store, Android WebView and
// English: carrier transparent proxies may heuristically cache GET JSON, freezing prices on the APK.
func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// loginFailureCode 把 auth.Manager.Login 的错误串映射成"可对客户言明"的分码。
//
// §FIX-20261028-F04（2026-10-29）：到期/停用与口令错同形是 UAT 里真实踩到的锁死形态
// （账号到期 → 屏上只显示"账号或密码不正确" → 用户与管理員都不知道该续期）。
// 返回空 code 表示"必须保持 401 invalid credentials"（用户名不存在/口令错/临时号），
// 防枚举底线（§F6-20261114 口径，与 auth.go Login 顺序一致）：**分码仅在口令校验通过后产生**
// ——错口令一律 401 invalid credentials（与不存在用户同形），不再能探出账号是否被停用/过期。
// 抽成纯函数是为了让分码规则可被单测直接钉住（不必为测试去改 auth 的建号 API）。
func loginFailureCode(err error) (code, message string) {
	if err == nil {
		return "", ""
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "account expired"):
		return "account_expired", "账号已过期，请联系管理员续期"
	case strings.Contains(msg, "account disabled"):
		return "account_disabled", "账号已停用，请联系管理员"
	}
	return "", ""
}

// writeError 以标准错误结构 {"error": msg} 写入响应。
func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// decodeOptJSON §0926E2E-W1C/D（2026-09-26 全量审计批）"请求体可选"端点的统一解码口径：
//   - 空请求体（io.EOF，老客户端/curl 裸发）→ 返回 nil，字段维持零值语义（合法形态）；
//   - 非法 JSON（语法错/类型错）→ 返回 error，调用方必须 400 中止。
//
// 缺陷原文：清理账号/清盘/settle 等破坏性动作此前写 `_ = Decode(&req)`——畸形 JSON 被
// 解析成零值继续执行（想 dry_run=true 预览的调用因手滑坏了一个括号，直接收到"清理完成"）。
// "可选"只豁免"不带"，绝不豁免"带坏了"。
// English: optional-body JSON decode — empty body keeps zero-value semantics, malformed
// body is an error the handler must surface as 400 (destructive actions must never run on
// silently-zeroed params).
func decodeOptJSON(r *http.Request, v any) error {
	err := json.NewDecoder(r.Body).Decode(v)
	if errors.Is(err, io.EOF) {
		return nil // 空体=未携带，属合法形态
	}
	return err
}

// auditActorID §0926E2E-W1D：审计主体的 nil-safe 取法。userFromContext 在上下文缺位时
// 返回 nil，旧写法链上 `.ID` 即 panic——中间件形态理论上保证可达性，但防未来挂错中间件
// 时把"记不下主体"升级成"整条请求 500 panic"。
func auditActorID(r *http.Request) string {
	if u := userFromContext(r); u != nil {
		return u.ID
	}
	return ""
}

// ── §A4 匿名端点 IP 频控 ────────────────────────────────────────────────
// register/temp/login/setup 完全开放且无频控：可被脚本灌号+撞库。进程内滑动窗口
// 计数器（单实例部署足够；多实例需外置网关）。

// ipLimiter 进程内滑动窗口频控器（单实例部署足够；多实例需外置网关）。
// 用于 register/temp/login/setup 等匿名端点的防刷与防撞库。
// §WS-F P3 加固：map 增 TTL 清理（超过 maxIPs 时淘汰过期条目，防 IP 放大内存）。
// §S05-20261220 single-instance: restart resets counters（限流窗口在进程内存，quant 重启后
//
//	匿名口 10 次/分窗口清零；单机形态以强口令+HTTPS 兜底，多实例/扩容前必须先外置限流与会话）。
//
// English: in-process sliding-window rate limiter for anonymous endpoints; hardened with a TTL sweep so
// a rotating-IP flood cannot grow the map unboundedly. single-instance only; restart resets counters.
type ipLimiter struct {
	mu       sync.Mutex
	hits     map[string][]time.Time // key=IP，value=该 IP 近期的请求时间戳序列
	maxIPs   int                    // map 上限（0=默认 10000）
	sweepMod int                    // 每 N 次 allow 清扫一次（0=默认 256）
	ops      int                    // allow 调用计数（清扫节拍）
}

// allow 滑动窗口判定：window 内该 IP 已达 max 次则拒绝。
// 首次调用惰性初始化 map；每 sweepMod 次调用触发一次过期清扫，防止长期运行内存膨胀。
func (l *ipLimiter) allow(ip string, max int, window time.Duration) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.hits == nil {
		l.hits = make(map[string][]time.Time)
	}
	l.ops++
	if l.sweepMod <= 0 {
		l.sweepMod = 256
	}
	// §WS-F TTL 清理：每 sweepMod 次调用清扫一次（淘汰超过 MaxWindow 的整段旧数据 + 超上限截断）。
	if l.ops%l.sweepMod == 0 {
		l.sweep(now, 24*time.Hour)
	}
	recent := l.hits[ip][:0]
	// 原地过滤：仅保留窗口内的请求时间戳（复用底层数组，避免每请求分配）
	for _, t := range l.hits[ip] {
		if now.Sub(t) < window {
			recent = append(recent, t)
		}
	}
	if len(recent) >= max {
		l.hits[ip] = recent
		return false
	}
	l.hits[ip] = append(recent, now)
	return true
}

// sweep 淘汰超过 maxAge 的全部条目；仍超 maxIPs 则保留最活跃的 maxIPs 个 IP。
// English: sweep drops entries older than maxAge, then keeps only the most-recent maxIPs IPs.
func (l *ipLimiter) sweep(now time.Time, maxAge time.Duration) {
	for ip, ts := range l.hits {
		cut := 0
		for _, t := range ts {
			if now.Sub(t) < maxAge {
				ts[cut] = t
				cut++
			}
		}
		if cut == 0 {
			delete(l.hits, ip)
		} else {
			l.hits[ip] = ts[:cut]
		}
	}
	if l.maxIPs <= 0 {
		l.maxIPs = 10000
	}
	if len(l.hits) <= l.maxIPs {
		return
	}
	// 按最近时间戳排序，保留最新的 maxIPs 个 IP
	type kv struct {
		ip string
		at time.Time
	}
	var all []kv
	for ip, ts := range l.hits {
		var last time.Time
		for _, t := range ts {
			if t.After(last) {
				last = t
			}
		}
		all = append(all, kv{ip, last})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at.After(all[j].at) })
	for _, e := range all[l.maxIPs:] {
		delete(l.hits, e.ip)
	}
}

// ── §GAP2-W1 客户端 IP 提取（可信代理收口）─────────────────────────────────────
// 旧实现无条件信任 X-Forwarded-For 第一个值——公网直连 8080 的攻击者可随请求伪造该头，
// 每次都伪装成全新 IP，register/temp/login/setup 的匿名限流全部失效（撞库+灌号+内存放大）。
// 新语义：
//   1. TCP 对端（RemoteAddr）不在可信代理网段内 → 直接采用对端 IP，完全无视 XFF（不可伪造）；
//   2. 对端是可信代理（同机 Caddy 反代的 127.0.0.1 等）→ 从 XFF 自右向左跳过可信跳，
//      取第一个不可信地址作为真实客户端 IP（标准 XFF 解析方向）；
//   3. 全部条目均可信/解析失败 → 回退对端 IP。
// 可信网段默认覆盖环回 + 内网段（Caddy 与应用同机的部署形态），可用环境变量
// QUANT_TRUSTED_PROXIES 覆盖（逗号分隔 CIDR）。
// English: §GAP2-W1 client-IP extraction with trusted-proxy handling. The old code blindly trusted
// the first X-Forwarded-For value, so direct-to-8080 attackers could rotate fake IPs per request and
// defeat every anonymous rate limit. Now: untrusted peer → use peer address only; trusted proxy →
// walk XFF right-to-left skipping trusted hops; QUANT_TRUSTED_PROXIES overrides the default CIDR set.

// trustedProxyCIDRs 可信代理网段列表（§GAP2-W1）：
// 默认覆盖环回 + RFC1918 内网 + 链路本地（适配 Caddy 与应用同机的反代部署），
// 可用环境变量 QUANT_TRUSTED_PROXIES（逗号分隔 CIDR）整体覆盖；
// 仅当 TCP 对端落在这此网段内时，才会采信其 X-Forwarded-For 头。
// English: trusted proxy CIDR set (loopback/RFC1918/link-local by default, overridable via
// QUANT_TRUSTED_PROXIES); XFF is honored only when the TCP peer is inside this set.
var trustedProxyCIDRs = func() []*net.IPNet {
	// 默认网段：环回（同机 Caddy 反代）+ RFC1918 内网 + 链路本地
	cidrs := []string{
		"127.0.0.0/8", "::1/128", // 环回（Caddy 同机反代）
		"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", // RFC1918 内网
		"169.254.0.0/16", "fe80::/10", // 链路本地
	}
	if env := os.Getenv("QUANT_TRUSTED_PROXIES"); env != "" {
		cidrs = strings.Split(env, ",")
	}
	return parseTrustedProxyCIDRs(cidrs)
}()

// parseTrustedProxyCIDRs 解析可信代理 CIDR 列表（§S06-20261220 抽出便于表驱动测试）。
// 全通配 0.0.0.0/0 或 ::/0 会打 opslog+stderr 警告：仅同机/内网反代才安全，公网反代必须列真实网段。
func parseTrustedProxyCIDRs(cidrs []string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		c = strings.TrimSpace(c)
		_, ipnet, err := net.ParseCIDR(c)
		if err != nil {
			log.Printf("[server] QUANT_TRUSTED_PROXIES 条目无效，已忽略: %q (%v)", c, err)
			continue
		}
		if ones, bits := ipnet.Mask.Size(); bits > 0 && ones == 0 {
			msg := fmt.Sprintf("[server] QUANT_TRUSTED_PROXIES 含全通配网段 %s：XFF 可被任意请求伪造，禁止用于公网反代（只应列真实代理网段）", c)
			log.Print(msg)
			opslog.Logf("server", "%s", msg)
		}
		out = append(out, ipnet)
	}
	return out
}

// isTrustedProxy 判断给定 IP 是否属于可信代理网段。
// English: reports whether the IP falls within a trusted proxy CIDR.
func isTrustedProxy(ipStr string) bool {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false
	}
	for _, n := range trustedProxyCIDRs {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// clientFromXFF 从 X-Forwarded-For 中自右向左取第一个不可信地址（真实客户端）。
// 全部可信或无有效条目时返回空串，由调用方回退 RemoteAddr。
// English: picks the right-most untrusted (real client) entry from XFF; "" when nothing usable.
func clientFromXFF(xff string) string {
	parts := strings.Split(xff, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		cand := strings.TrimSpace(parts[i])
		if cand == "" {
			continue
		}
		if !isTrustedProxy(cand) {
			return cand
		}
	}
	return ""
}

// clientIP 提取请求来源 IP（§GAP2-W1 可信代理收口版，语义见上方块注释）。
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	// 直连（非可信代理）：XFF 是攻击者可控的任意字符串，一律不采信。
	if !isTrustedProxy(host) {
		return host
	}
	// 经可信代理转发：解析 XFF 取真实客户端；拿不到则退回代理自身地址（限流粒度降级但安全）。
	if xf := r.Header.Get("X-Forwarded-For"); xf != "" {
		if client := clientFromXFF(xf); client != "" {
			return client
		}
	}
	return host
}

// ── API middleware ──

// authMiddleware 认证中间件：从 Authorization 头提取 token（兼容 Bearer 前缀），
// 校验通过后放行请求，否则返回 401。
// ctxUserKey 认证用户上下文键，authMiddleware 将校验通过的用户写入 request context。
type ctxUserKey struct{}

// userRateLimit §UAT-D6（2026-09-16）：高成本认证端点的按用户频控。
// 旧 ipLimiter 只挂 login/setup 两个匿名口——登录用户可以单账号无限打 LLM 咨询/参数寻优/
// 新闻补推/持仓复盘（每请求背后是数十秒 LLM/全参回测），成本放大且饿死他人。复用同一
// 滑动窗实现，键优先用户 ID（未登录回落 IP）。超限返回 false，调用侧回 429。
// English: §UAT-D6 — per-user sliding-window throttle for expensive authenticated endpoints
// (LLM consult / backtest optimize / news re-analyze / position review), reusing ipLimiter.
func (s *Server) userRateLimit(r *http.Request, bucket string, max int, window time.Duration) bool {
	uid := requestUserID(r)
	key := bucket + "|ip:" + clientIP(r)
	if uid != "" {
		key = bucket + "|u:" + uid
	}
	return s.limiter.allow(key, max, window)
}

// rejectRateLimit 统一 429 出口（带 Retry-After 提示窗口长度）。
func rejectRateLimit(w http.ResponseWriter, window time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(int(window.Seconds())))
	writeError(w, 429, fmt.Sprintf("请求过于频繁，请 %s 后再试", window))
}

// userFromContext 从请求上下文取出认证用户（由 authMiddleware 注入），未注入返回 nil。
func userFromContext(r *http.Request) *auth.User {
	u, _ := r.Context().Value(ctxUserKey{}).(*auth.User)
	return u
}

// authMiddleware 认证中间件：校验 Authorization Bearer 令牌（兼容有无 "Bearer " 前缀），
// 有效时将用户注入请求上下文（ctxUserKey）后放行，否则 401。
func (s *Server) authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// §EVAL07：Authorization 头优先；无头时回落 httpOnly 会话 cookie。
		h := r.Header.Get("Authorization")
		token := ""
		fromCookie := false
		if h == "" {
			if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
				token = c.Value
				fromCookie = true
			}
			if token == "" {
				writeError(w, 401, "missing authorization token")
				return
			}
		} else {
			token = strings.TrimPrefix(h, "Bearer ")
		}
		user := s.auth.ValidateToken(token)
		if user == nil {
			writeError(w, 401, "invalid or expired token")
			return
		}
		// §EVAL07 CSRF：cookie 鉴权的写方法若携带跨源 Origin 直接 403（无 Origin 的旧客户端/脚本放行）。
		if fromCookie && isMutatingMethod(r.Method) && !cookieOriginAllowed(r) {
			writeError(w, 403, "cross-origin request rejected")
			return
		}
		// §MT 租户级频控：同一租户成员业务 API 合计超过配额 → 429（滑动窗口 1 分钟）。
		if tid := s.auth.TenantOf(user.ID); tid != "" {
			if !s.tenantLimiter.allow(tid, s.auth.TenantAPIRate(tid), time.Minute) {
				// §FIX-3：与匿名滑动窗限流一致，统一走 rejectRateLimit 带 Retry-After，
				// 避免租户级 429 缺头导致前端无法判定重试窗口。
				rejectRateLimit(w, time.Minute)
				return
			}
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxUserKey{}, user)))
	}
}

// bearerToken 从 Authorization 头取原始令牌（去 "Bearer " 前缀，与 authMiddleware 同口径）。
// English: bearerToken extracts the raw bearer credential from the Authorization header, same
// normalization as authMiddleware.
func bearerToken(r *http.Request) string {
	t := r.Header.Get("Authorization")
	if t == "" {
		return ""
	}
	return strings.TrimPrefix(t, "Bearer ")
}

// adminMiddleware 管理员中间件：在认证基础上要求当前用户为管理员角色，否则返回 403。
//
// ⚠️ §F-6（2026-11-01）：**本中间件已无任何路由使用**（注册面清零，见 perm_surface_test.go I1）。
// 保留它的原因只有一条：它是"角色级"语义的唯一实现，将来若真需要"任何管理员可进"的运维口，
// 必须在这里显式加回来并说明为什么角色级是对的——而不是像过去那样靠"没人想清楚"默认挂上。
// 新路由请用 strictPermMiddleware（显式权限位）：`role=admin` 不隐式授予任何能力。
//
// 为什么淘汰角色级：迁移只给**首个** admin 发五权限位，第二个 admin 可以零权限位却仍叫 admin；
// 角色级门槛会把这种账号当成"能看一切"，而敏感端点在严格位下对它一律 403——两套口径互相打脸。
// English: §F-6 — no route uses this any more; kept only as the one implementation of the role-level
// semantics, to be re-added explicitly (with justification) if such a gate is ever truly needed.
// New routes must use strictPermMiddleware: `role=admin` grants nothing implicitly.
func (s *Server) adminMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return s.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		user := userFromContext(r)
		if user == nil || !user.IsAdmin() {
			opslog.Logf("quant", "越权访问拒绝 uid=%s %s %s（仅管理员可用）", userIDFor(r), r.Method, r.URL.Path)
			writeError(w, 403, "无权限：该接口仅管理员账号可用")
			return
		}
		next(w, r)
	})
}

// permMiddleware 权限位中间件：要求当前用户拥有指定权限位（管理员隐式拥有全部）。
func (s *Server) permMiddleware(perm string, next http.HandlerFunc) http.HandlerFunc {
	return s.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		user := userFromContext(r)
		if user == nil || !user.HasPerm(perm) {
			// §S03-20261220：原先这里只有 403 响应、没有审计行；补一条 opslog，完整权限键只落日志。
			opslog.Logf("quant", "权限拒绝 uid=%s perm=%s %s %s", userIDFor(r), perm, r.Method, r.URL.Path)
			writeError(w, 403, forbiddenMessage(perm))
			return
		}
		next(w, r)
	})
}

// strictPermMiddleware 要求显式权限位：admin 角色不再隐式放行五组敏感动作。
// 资金/交易/用户/配置/运维统一走这里；research_approve 继续走 permMiddleware（兼容旧口径）。
// English: explicit-permission middleware for the five sensitive groups (no admin-role bypass).
func (s *Server) strictPermMiddleware(perm string, next http.HandlerFunc) http.HandlerFunc {
	return s.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		user := userFromContext(r)
		if user == nil || !user.HasExplicitPerm(perm) {
			opslog.Logf("quant", "严格权限拒绝 uid=%s perm=%s %s %s",
				userIDFor(r), perm, r.Method, r.URL.Path)
			writeError(w, http.StatusForbidden, forbiddenMessage(perm))
			return
		}
		next(w, r)
	})
}

// strictAllPermsMiddleware 要求全部显式权限位命中（如跨账号 QMT 配置要 user_admin+trading_admin）。
// English: requires every listed explicit permission bit.
func (s *Server) strictAllPermsMiddleware(perms ...string) func(http.HandlerFunc) http.HandlerFunc {
	return func(next http.HandlerFunc) http.HandlerFunc {
		return s.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
			user := userFromContext(r)
			if user == nil {
				writeError(w, http.StatusForbidden, forbiddenMessage())
				return
			}
			for _, perm := range perms {
				if !user.HasExplicitPerm(perm) {
					opslog.Logf("quant", "严格权限拒绝 uid=%s perm=%s %s %s",
						userIDFor(r), perm, r.Method, r.URL.Path)
					writeError(w, http.StatusForbidden, forbiddenMessage(perm))
					return
				}
			}
			next(w, r)
		})
	}
}

// strictAnyPermsMiddleware 要求**任一**显式权限位命中（§MULTI-ACCT-B 批5，2026-11-02）。
//
// 为什么要有"any"这一档：quant_trade（「量化交易」）的语义是"只看见、只动**自己的**实盘账"，
// 而 trading_admin 是运营级的大权限（含勘误/通道切换/人工改判/结算/风险闸）。
// 朋友账号拿到 quant_trade 之后**不该**再被迫申请 trading_admin——那等于把一个只能管自己账的
// 人升级成能改别人账的人；这批就是把 11 条"自己的实盘读面 + 自己的实盘动作"路由改成
// 「trading_admin 或 quant_trade 之一」。
//
// 为什么**不**改成按 role 放行：本仓的权限模型是"role 不授予任何能力"（§F-6 已把注册面的
// adminMiddleware 清零，见 perm_surface_test.go I1），退回角色级会让第二个 admin 零权限位
// 也能进实盘面，正是上一批辛苦收口掉的那颗雷。所以只加"任一显式位"，判定仍走 HasExplicitPerm。
//
// 拒绝时的日志必须点名**这一次尝试要求的全部位**——运维排障看到的是一条 403，
// 如果只打第一个位，会误判成"缺 trading_admin"，而真实缺口可能是两个位都没有。
//
// English: explicit "any of these bits" gate (no role bypass), used to open the self-scoped
// live-trading surface to quant_trade as an alternative to trading_admin.
func (s *Server) strictAnyPermsMiddleware(perms ...string) func(http.HandlerFunc) http.HandlerFunc {
	return func(next http.HandlerFunc) http.HandlerFunc {
		return s.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
			user := userFromContext(r)
			if user != nil {
				for _, perm := range perms {
					if user.HasExplicitPerm(perm) {
						next(w, r)
						return
					}
				}
			}
			opslog.Logf("quant", "严格权限拒绝 uid=%s perms=%s %s %s",
				userIDFor(r), strings.Join(perms, "|"), r.Method, r.URL.Path)
			writeError(w, http.StatusForbidden, forbiddenMessage(perms...))
			return
		})
	}
}

// streamingEnabled 解析流式开关：nil（请求未携带）时保持默认开启。
func streamingEnabled(s *bool) bool {
	if s == nil {
		return true
	}
	return *s
}

// targetSnapshotTarget 把快照目标描述归一成写侧目标描述（两者来自同一次作用域解析，
// 这里只做字面对齐：快照侧写 "account:d1"/"account:rules"/"global"，写侧回报 "account"/"global"）。
// English: normalizes the snapshot target wording against the write-side wording.
func targetSnapshotTarget(target string) string {
	if strings.HasPrefix(target, "account") {
		return "account"
	}
	return "global"
}

// splitLLMKeys 解析逗号分隔（含空白）的 API 密钥列表为去空去重数组。
// （splitLLMKeys splits a comma-separated key string into a trimmed, deduplicated list.）
func splitLLMKeys(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// requestUserIDSafe requestUserID 的 nil 安全版：测试可直传 nil request。
func requestUserIDSafe(r *http.Request) string {
	if r == nil {
		return ""
	}
	return requestUserID(r)
}

// requestUserID 从请求上下文取出当前登录用户 ID；未认证返回空串（走全局配置）。
// （requestUserID returns the authenticated user ID, or "" for unauthenticated requests.）
func requestUserID(r *http.Request) string {
	u := userFromContext(r)
	if u == nil {
		return ""
	}
	return u.ID
}

// operatorID 返回运营数据归属账号（管理员）ID。所有运营数据（量化/模拟盘/看板/告警/LLM）
// 统一归属该账号，后端按角色做访问控制，前端只负责展示与交互。
// （operatorID returns the operator (admin) account that owns all operational data.）
func (s *Server) operatorID() string {
	if s.auth == nil {
		return ""
	}
	return s.auth.AdminID()
}

// maskSecret §GAP2-W2 密钥脱敏（P2-4）：保留前 4 后 4，中段以 … 掩盖；短密钥全掩。
// English: masks a secret, keeping first/last 4 chars; short secrets are fully masked.
func maskSecret(k string) string {
	k = strings.TrimSpace(k)
	if k == "" {
		return ""
	}
	if len(k) < 12 {
		return "***"
	}
	return k[:4] + "…" + k[len(k)-4:]
}

// isMaskedSecret 判断提交值是否为脱敏哨兵（GET 回显形态）——是则保持原值不变。
// English: reports whether the submitted value is a masked sentinel echoed from GET.
func isMaskedSecret(k string) bool {
	return k == "***" || strings.Contains(k, "…")
}

// validateGatewayURL 校验量化实盘网关地址（内部可信端点，与公网外呼不同）：
// 仅要求 http/https 协议，允许环回/私网地址（网关就部署在首尔机本机 127.0.0.1 或
// 广州执行机内网，属预期内网拓扑，不能按公网外呼的 fail-closed 标准拒绝）。
// 用于 POST /api/config/qmt 的 gateway_url 字段。
// English: validates the (internal, trusted) QMT gateway URL — http(s) only, and loopback/
// private addresses are permitted because the gateway intentionally lives on localhost/LAN.
func validateGatewayURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("URL 解析失败")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("仅允许 http/https")
	}
	if u.Hostname() == "" {
		return fmt.Errorf("缺少主机名")
	}
	return nil
}

// validatePublicURL §GAP2-W2 外呼地址校验（scrm P1-f 同源思路）：
// 仅允许 http/https；域名解析后逐 IP 拒绝环回/私网/链路本地(含云元数据)/未指定/组播，
// 解析失败一律拒绝（fail-closed）。用于 LLM api_url 与通知 webhook 等服务器外呼地址。
// English: validates an outbound URL: http(s) only, and every resolved IP must not be
// loopback/private/link-local/unspecified/multicast; resolution failure rejects (fail-closed).
func validatePublicURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("URL 解析失败")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("仅允许 http/https")
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("缺少主机名")
	}
	// §P2-K：走注入点，不走裸 net.LookupIP（生产默认值就是它，语义一字未变）。
	ips, err := llmURLResolver(host)
	if err != nil {
		return fmt.Errorf("主机解析失败: %v", err)
	}
	// §P2-K 补的 fail-closed 洞：`err == nil 且 零条地址` 在旧实现里等于**放行**——下面的 for 循环
	// 一次都不走，函数直接返回 nil，于是「什么都没查到」被当成「查过了、干净」。真实世界确实会出这种
	// 结果（只有 AAAA 无 A 记录、上游解析库返回空集），而这一条正是安全阀最阴的失效形态：
	// 不报错、不判红、静默允许任意外呼地址。现在与解析失败同口径拒绝。
	// English: an empty answer set is treated exactly like a resolution failure (refuse), because
	// the per-IP loop below would otherwise let the URL through without checking anything.
	if len(ips) == 0 {
		return fmt.Errorf("主机解析失败: %s 无可用地址（空结果按不通过处理，不当作已核验）", host)
	}
	for _, ip := range ips {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
			ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
			return fmt.Errorf("禁止指向内网/保留地址: %s", ip)
		}
	}
	return nil
}

// writeErrCode 标准错误结构扩展：{"error": msg, "code": 机读错误码}（§FIX-9d）。
func writeErrCode(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}

// signalLogDays 解析 /api/signal-logs?days=N：缺省/非法回落 5 个交易日，上限 30（与归档保留窗口一致）。
// English: parses the `days` query (default 5, clamped to 1..30).
func signalLogDays(r *http.Request) int {
	const (
		def = 5
		max = 30
	)
	v, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("days")))
	if err != nil || v <= 0 {
		return def
	}
	if v > max {
		return max
	}
	return v
}

// signalLogParams 解析查询参数。非法/非正数一律回落缺省，绝不静默变成"不限"。
// English: parses the query; invalid/non-positive values fall back to defaults, never to "unlimited".
func signalLogParams(r *http.Request) signalLogQuery {
	q := signalLogQuery{days: signalLogDays(r), maxBatches: signalLogDefaultBatches}
	if v, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("batches"))); err == nil && v > 0 {
		q.maxBatches = v
	}
	if q.maxBatches > signalLogMaxBatches {
		q.maxBatches = signalLogMaxBatches
	}
	if v, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("cursor")), 10, 64); err == nil && v > 0 {
		q.cursor = v
	}
	if v, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("before")), 10, 64); err == nil && v > 0 {
		q.before = v
	}
	return q
}

// trimSignalLogsToBudget 在**已倒序（最新在前）**的批次上按字节预算裁剪：从尾部（最老）丢，
// 直到整包 JSON 不超过 budget。返回裁剪后的切片与"是否真的丢过"。
//
// 实现要点：先逐批 Marshal 量体积，再从头累加——**不是**"整体序列化后反复重试"。
// 后者在 200 批时是 O(n²) 的重复序列化，实测会到秒级，正好把这个端点的病治成另一个病。
// 至少保留 1 批：返回空数组会让前端把"预算裁剪"误读成"今天没有信号"。
//
// English: trims from the oldest end under a byte budget; sizes are measured per batch to keep it O(n).
func trimSignalLogsToBudget(recs []combat_agent.SignalLog, budget int) ([]combat_agent.SignalLog, bool) {
	if len(recs) == 0 {
		return recs, false
	}
	sizes := make([]int, len(recs))
	for i := range recs {
		b, err := json.Marshal(recs[i])
		if err != nil {
			// 单批序列化失败不当作 0 体积放行——按"很大"计，宁可早裁也不返回坏包。
			sizes[i] = budget
			continue
		}
		sizes[i] = len(b)
	}
	used := 2 // 外层数组的 "[]"
	keep := 0
	for i := 0; i < len(recs); i++ {
		need := sizes[i]
		if i > 0 {
			need++ // 批次之间的逗号
		}
		// keep == 0 时无条件收下第一批：宁可单批超预算，也不能返回空包。
		if keep > 0 && used+need > budget {
			break
		}
		used += need
		keep++
	}
	if keep >= len(recs) {
		return recs, false
	}
	return recs[:keep], true
}
