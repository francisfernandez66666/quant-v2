package server

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"time"
)

// handleSSETicket 处理 POST /api/events/ticket（需认证）：签发一个 60s 有效、绑定当前账号的
// SSE 建链票据；§M5 起票据在 TTL 内可复用（原生重连原样重发同 URL，消费即废会让其必然 401）。
// 理由：浏览器 EventSource 无法自定义 Authorization 头，直接走 URL query token 会进 access log
// 且长期有效；票据把暴露面收敛到 ≤60s、只授予本账号只读事件流。
// English: §M5 — mint a 60s ticket bound to the authenticated user, reusable within the TTL so the
// browser's native EventSource reconnect (same URL) keeps working and can carry Last-Event-ID.
func (s *Server) handleSSETicket(w http.ResponseWriter, r *http.Request) {
	uid := userIDFor(r)
	s.sweepSSETickets()
	tk := s.newSSETicket(uid)
	writeJSON(w, 200, map[string]interface{}{
		"ticket":     tk,
		"expires_in": int(sseTicketTTL / time.Second),
	})
}

// handleFixSSE 处理 GET /api/events 请求，建立 Server-Sent Events (SSE) 连接。
// 用于向前端推送实时事件更新。需要 token 认证。
// 连接建立后：15 秒发送一次心跳保活，有数据时立即推送。
// 账号隔离：按 token 解析 userID，仅订阅该账号定向事件；断线续传：读取 Last-Event-ID 补发漏掉的事件。
// ctxSSEUserKey SSE 建链已认证账号的上下文键（由 sseTicketMiddleware 写入）。
//
// §P2-1（2026-11-01）：此前鉴权写在 handleFixSSE 体内，**注册层看不出它有鉴权**——
// `s.mux.HandleFunc("GET /api/events", s.handleFixSSE)` 和一条完全公开的路由长得一模一样，
// 未来新增同风格路由时极易漏检。现在把解析提到中间件层，注册行自己就说明了它有门槛。
type ctxSSEUserKey struct{}

// sseUserIDFromContext 取中间件已解析的账号；空串表示未经中间件（直调/测试路径）。
func sseUserIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(ctxSSEUserKey{}).(string); ok {
		return v
	}
	return ""
}

// resolveSSEUserID 解析 SSE 建链凭证，返回 (账号ID, 失败文案)；账号为空即失败。
//
// §WS-F C4a 鉴权：优先短时效票据（推荐，URL 不留长期 token；§M5 起 TTL 内可复用，
// 原生重连不再必然 401）；兼容旧客户端 token query 回退。无票据亦无 token → 401；
// 票据过期/伪造 → 401。
// §0926E2E-W2B：token query 回退带**退役截止**（sseQueryTokenDeadline，2026-10-15 CST）——
// 长期凭证进 URL 的形态不能无限期存在，到期后该分支只拒不鉴。
// English: resolves the SSE credential — 60s ticket first (reusable within TTL since §M5), then the
// legacy `?token=` fallback until its retirement deadline. Empty id means rejected.
func (s *Server) resolveSSEUserID(r *http.Request) (string, string) {
	if tk := r.URL.Query().Get("ticket"); tk != "" {
		s.sweepSSETickets()
		if uid, ok := s.useSSETicket(tk); ok && uid != "" {
			return uid, ""
		}
		return "", "invalid or expired ticket"
	}
	if tokenStr := r.URL.Query().Get("token"); tokenStr != "" {
		// §0926E2E-W2B 退场闸：过截止点后**不再走 ValidateToken**——即便手里是有效长期凭证也 401。
		// 每次命中打 [security] 告警日志（带截止日与 IP）：退役若误伤未升级客户端，日志是
		// 唯一的取证面；owner 按该日志确认零残留前不得再放宽（宁缺勿滥的收口纪律）。
		if !sseQueryTokenDeadline.After(time.Now()) {
			log.Printf("[security] SSE 遗留 ?token= 通道已到期退役（deadline=%s）：ip=%s 仍在使用，请升级客户端改走 /api/events/ticket",
				sseQueryTokenDeadline.Format("2006-01-02 15:04:05 MST"), clientIP(r))
			return "", "token query channel retired; use POST /api/events/ticket"
		}
		if u := s.auth.ValidateToken(tokenStr); u != nil {
			return u.ID, ""
		}
		return "", "invalid token"
	}
	return "", "missing ticket or token"
}

// sseTicketMiddleware 把 SSE 建链鉴权提到注册层：解析失败即 401，成功则把账号写进上下文。
// 行为与原 handler 内联实现逐字一致（fail-closed、票据优先、遗留 token 有退役截止）。
func (s *Server) sseTicketMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uid, msg := s.resolveSSEUserID(r)
		if uid == "" {
			writeError(w, http.StatusUnauthorized, msg)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxSSEUserKey{}, uid)))
	}
}

// handleFixSSE 消息中心 SSE 长连接入口（/api/fix/sse）。
//
// 身份两道：正常路径由 sseTicketMiddleware 把 userID 塞进 context；直调（测试/旧注册形态）
// 时在这里兜底解析，保证"注册层有门槛"与"handler 自己不裸奔"同时成立——只靠中间件的话，
// 任何绕过注册表的调用都会变成无鉴权的长连接。
// 拿不到身份一律 401 直接返回，绝不下发事件流（空流会让前端以为"连上了但没消息"）。
func (s *Server) handleFixSSE(w http.ResponseWriter, r *http.Request) {
	// §P2-1：正常路径由 sseTicketMiddleware 注入；直调（测试/旧注册形态）时在此兜底解析，
	// 保证"注册层有门槛"与"handler 自身也不会裸奔"两件事同时成立。
	userID := sseUserIDFromContext(r.Context())
	if userID == "" {
		uid, msg := s.resolveSSEUserID(r)
		if uid == "" {
			writeError(w, http.StatusUnauthorized, msg)
			return
		}
		userID = uid
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, 500, "streaming not supported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	// 读取 Last-Event-ID 头实现断线续传：>0 时按账号补发历史中该序号之后的事件。
	// §M5：手动换票重建的新 EventSource 附加不了请求头（该头只有浏览器原生重连会自动携带），
	// 故补发序号另收 query 形态 `?last_event_id=`——仅在请求头缺席时生效，头优先保持
	// SSE 协议原生语义。补发环本就按 (userID, lastID) 在服务端查询（SubscribeFor），
	// 两种载体共用同一条补发路径。
	// English: §M5 — accept the resume position as ?last_event_id= when the native header is absent
	// (manual rebuild cannot set headers); the header keeps precedence for protocol semantics.
	var lastID uint64
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		fmt.Sscanf(v, "%d", &lastID)
	} else if v := r.URL.Query().Get("last_event_id"); v != "" {
		fmt.Sscanf(v, "%d", &lastID)
	}
	ch := s.sse.SubscribeFor(userID, lastID)
	defer s.sse.UnsubscribeFor(userID, ch)

	// §D2 修复：priming flush——Go ResponseWriter 有默认 2KB 缓冲，SubscribeFor 后若无事件
	// 抵达，浏览器 EventSource 的 onopen 要等到 15s 心跳或第一条真实事件才触发；期间 UI
	// 显示"连接中"、后端 SSE tickets 已消耗但未真正确认，用户以为服务卡住。
	// 立即写一行 SSE 注释帧 + retry 提示 + flush，客户端 Event 通道进入 OPEN 状态；
	// 注释帧浏览器不派发事件（只作 keepalive 语义）。
	// English: D2 — priming flush immediately after subscribe so EventSource.onopen fires now
	// instead of up to 15s later; retry hint tells the browser how fast to reconnect.
	fmt.Fprintf(w, "retry: 5000\n: quant-sse ready\n\n")
	flusher.Flush()

	ctx := r.Context()
	// 发送心跳保活
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-ch:
			// 先写事件序号（供客户端断线续传），再写数据与空行
			if ev.ID > 0 {
				fmt.Fprintf(w, "id: %d\n", ev.ID)
			}
			fmt.Fprintf(w, "data: %s\n\n", ev.Data)
			flusher.Flush()
		case <-ticker.C:
			fmt.Fprintf(w, ": heartbeat\n\n")
			flusher.Flush()
		}
	}
}
