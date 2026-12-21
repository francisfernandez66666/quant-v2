package server

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	"quant-trading-v2/internal/metrics"
)

// muxWithJSONErrors §F3（2026-09-22 修复批）：给路由表套一层 404/405 JSON 信封出口。
// 背景：全仓 API 错误统一走 writeError（{"error":…}，application/json），但 Go ServeMux
// 对「未注册路径/方法不匹配」兜底回 text/plain（"404 page not found"）——前端 request()
// JSON 解析抛语法错、E2E Content-Type 断言在此分裂。FIX_PLAN §6.3 的修法本应直挂
// s.mux.NotFound/MethodNotAllowed，但本工具链（go1.26 路由重构版）已移除该字段，
// 改为用 mux.Handler(r) 预判：命中注册 pattern 的请求原样直通透传（SSE 流式响应零扰动）；
// 未命中（pattern==""）时先在缓冲里跑兜底 handler——3xx（路径规范化重定向）原样放行，
// 其余（plain-text 404/405）替换为同状态码的 JSON 信封。
// English: §F3 — wraps the mux so unmatched routes (404) and wrong methods (405) answer with
// the standard {"error":…} JSON envelope; matched requests pass through untouched (streaming
// included), and canonicalization redirects still flow as-is.
func (s *Server) muxWithJSONErrors() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// "*" 请求与非法 URI 交由 mux 自身的 400 早退分支，不做兜底预判。
		if r.RequestURI == "*" {
			s.mux.ServeHTTP(w, r)
			return
		}
		h, pattern := s.mux.Handler(r)
		if pattern != "" {
			s.mux.ServeHTTP(w, r) // 命中注册路由：原样直通（不缓冲、不影响 SSE 流式写出）
			return
		}
		if h == nil {
			writeError(w, http.StatusNotFound, "接口不存在: "+r.Method+" "+r.URL.Path)
			return
		}
		// 未命中：兜底 handler 无副作用（只写状态码/文本），先在缓冲里跑一遍拿状态码，
		// 以区分「规范化重定向(3xx，放行)」与「404/405（改走 JSON 信封）」。
		buf := &statusCapture{header: w.Header()}
		h.ServeHTTP(buf, r)
		switch {
		case buf.status >= 300 && buf.status < 400:
			w.WriteHeader(buf.status)
			_, _ = w.Write(buf.body.Bytes())
		case buf.status == http.StatusMethodNotAllowed:
			writeError(w, http.StatusMethodNotAllowed, "方法不允许: "+r.Method+" "+r.URL.Path)
		default:
			writeError(w, http.StatusNotFound, "接口不存在: "+r.Method+" "+r.URL.Path)
		}
	})
}

// statusCapture §F3 辅助：捕获式 ResponseWriter（Header 与真实 writer 共享，状态码/体先落缓冲）。
type statusCapture struct {
	header http.Header
	status int
	body   bytes.Buffer
}

// Header 复用真实 writer 的 header map（不缓冲）：中间件在 WriteHeader 前塞进去的头必须原样透传。
// English: shares the real writer's header map so headers set before WriteHeader still land.
func (c *statusCapture) Header() http.Header { return c.header }

// WriteHeader 只认第一次调用的状态码（http.ResponseWriter 契约：重复调用应被忽略）。
// English: keeps only the first status code, per the ResponseWriter contract.
func (c *statusCapture) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
}

// Write 把响应体先落缓冲：兜底 handler 要跑完才知道状态码——3xx 原样回写这条体，
// 404/405 丢弃它改走 JSON 信封（分支见 :914）。未显式 WriteHeader 时按 200 记，
// 与 net/http 的隐式行为一致（否则成功请求会被误判成异常）。
// English: buffers the body because the fallback handler reveals its status only after running;
// 3xx replays the buffered body, 404/405 replaces it with the JSON envelope, absent header => 200.
func (c *statusCapture) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	return c.body.Write(p)
}

// genTraceID 生成 16 字节十六进制 trace-id（crypto/rand，不可预测），用于把一次请求
// 的 panic/500 与排障日志关联。crypto/rand 失败（极罕见）时退化为时间戳串，不阻断。
// English: genTraceID returns a 16-byte hex trace id for correlating a request's 500/panic with logs.
func genTraceID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("t-fallback-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// recoverMiddleware 恢复中间件：捕获请求处理链中的 panic，记录日志并返回 500，
// 避免单个 handler 崩溃把整个 HTTP 服务进程打挂（配合 systemd Restart=always 双保险）。
// 已开始写入的响应无法再改状态码，此时仅记录日志并中止该连接。§FIX-4：panic 时生成 trace-id
// 并回写响应头 X-Trace-Id 与 body，便于把 500 与排障日志关联。
// （recoverMiddleware catches panics in the request chain, logs them and returns 500
// so a single handler crash cannot take down the whole HTTP process.）
func (s *Server) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				traceID := genTraceID()
				stack := make([]byte, 1<<16)
				n := runtime.Stack(stack, false)
				// §FIX-4：结构化日志带 trace-id，便于把 500 与排障日志关联（此前只能看到裸 stack）。
				log.Printf("[server] PANIC recovered trace_id=%s path=%s method=%s: %v\n%s",
					traceID, r.URL.Path, r.Method, rec, stack[:n])
				// 响应尚未写入时返回 500；已写入则放弃改写状态码
				if rw, ok := w.(http.Hijacker); ok && rw != nil {
					_ = rw
				}
				// 尽力尝试写入错误响应（若头已发送则 WriteHeader 无效，不报错）
				defer func() {
					if rec2 := recover(); rec2 != nil {
						log.Printf("[server] panic-response write also panicked trace_id=%s: %v", traceID, rec2)
					}
				}()
				w.Header().Set("Content-Type", "application/json")
				// 把 trace-id 同时写响应头与 body，前端 500 页可展示供用户/排障回传。
				w.Header().Set("X-Trace-Id", traceID)
				w.WriteHeader(500)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error":    "internal server error",
					"trace_id": traceID,
				})
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// corsMiddleware 跨域中间件：为所有响应添加 CORS 头，并直接终结 OPTIONS 预检请求。
// §WS-F B4 收紧：不再恒发 `Allow-Origin:*`——仅放行「同源」（Origin 与 Host 匹配）或
// `ALLOWED_ORIGINS` 白名单（逗号分隔 host，可带 scheme，如
// https://trade.example.com,http://127.0.0.1:8080）中的源；无 Origin 头的非浏览器请求回退 `*`。
// 跨域源不写 Allow-Origin 头 → 浏览器直接拦截（fetch 被拒）。用 token header 鉴权，无 cookie，
// 故不开 Allow-Credentials。
// English: §WS-F B4 CORS hardening — echo the origin only when it is same-origin (Origin host matches
// request Host) or on the ALLOWED_ORIGINS whitelist; non-browser requests without an Origin header
// fall back to "*". Cross-origin requests get no Allow-Origin header, so browsers block them.
func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	// 启动时一次性解析 ALLOWED_ORIGINS 环境变量，构建放行源白名单（精确匹配 origin 或其 host）
	allowed := map[string]bool{}
	for _, o := range strings.Split(os.Getenv("ALLOWED_ORIGINS"), ",") {
		if o = strings.TrimSpace(o); o != "" {
			allowed[o] = true
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// §N-05：ACAO 按请求 Origin 回显，必须带 Vary: Origin——
		// 否则共享缓存可能把 A 源的响应喂给 B 源（浏览器侧表现为"有时跨域可用有时不可用"）。
		w.Header().Add("Vary", "Origin")
		// 逐请求判定放行策略：无 Origin（非浏览器）回退 *；
		// 命中白名单（完整源 / host / 与 Host 同源）则回显该源；跨域一律不写 Allow-Origin。
		origin := r.Header.Get("Origin")
		allow := ""
		switch {
		case origin == "":
			allow = "*" // 非浏览器（curl/探针）无 Origin 头，回退全放行
		case allowed[origin], allowed[originHost(origin)], originMatchesHost(r, origin):
			allow = origin
		}
		if allow != "" {
			w.Header().Set("Access-Control-Allow-Origin", allow)
		}
		// §N-05：方法/请求头只在预检分支写，不再挂在所有 GET/POST 响应上
		// §FIX-20261028-F13：分页元信息走响应头，跨域（APK 内嵌页 → 服务端）必须放行读取，
		// 否则前端永远读不到 X-Total-Count（同源部署不受影响，但 APK 是跨域）。
		if allow != "" {
			w.Header().Set("Access-Control-Expose-Headers", "X-Total-Count")
		}
		if r.Method == "OPTIONS" {
			w.Header().Add("Vary", "Access-Control-Request-Method")
			w.Header().Add("Vary", "Access-Control-Request-Headers")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
			w.WriteHeader(204)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// originHost 提取 Origin 的 host 段（https://a.com:8443 → a.com）。
// English: originHost extracts the hostname from an origin URL.
func originHost(origin string) string {
	u, err := url.Parse(origin)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// originMatchesHost Origin 与请求 Host 是否同源（忽略端口，适配反代场景）。
// English: reports whether the Origin and the request Host share a hostname (port-insensitive, reverse-proxy friendly).
func originMatchesHost(r *http.Request, origin string) bool {
	oh := originHost(origin)
	if oh == "" {
		return false
	}
	rh := r.Host
	if h, _, e := net.SplitHostPort(r.Host); e == nil {
		rh = h
	}
	return oh == rh
}

// chain 将多个中间件按顺序包装 next（外层 → 内层）。
// recoverMiddleware 在最外层兜底 panic。
func (s *Server) chain(next http.Handler) http.Handler {
	// 中间件链由外到内：recover（兜底 panic）→ CORS → bodyLimit（§FIX-6 全局请求体闸）→
	// http5xxMetrics（§EVAL01 Prometheus 5xx 计数）→ 业务路由。
	return s.recoverMiddleware(s.corsMiddleware(bodyLimit(http5xxMetrics(next))))
}

// metricsStatusWriter §EVAL01-20261220：只观测状态码，透传 Flusher/Unwrap（SSE 流式不受影响）。
type metricsStatusWriter struct {
	http.ResponseWriter
	status int
}

// WriteHeader 记录首次响应状态码（后续重复调用不覆盖首个状态）。
func (w *metricsStatusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

// Flush 透传 http.Flusher，保证 SSE 流式推送不被观测包装阻断。
func (w *metricsStatusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap 暴露底层 ResponseWriter，供 http.ResponseController 等按接口探测。
func (w *metricsStatusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// http5xxMetrics 统计 HTTP 5xx 响应（≥500 时 metrics.HTTP5xx() 自增）。
func http5xxMetrics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mw := &metricsStatusWriter{ResponseWriter: w}
		next.ServeHTTP(mw, r)
		if mw.status >= 500 {
			metrics.HTTP5xx()
		}
		if mw.status == http.StatusTooManyRequests {
			metrics.HTTP429()
		}
	})
}

// bodyLimit §FIX-6(20260919 批四)：全局请求体上限 64KB。此前 170 条路由仅 4 处各自包了
// MaxBytesReader，其余端点（含 /api/consult）裸读 r.Body——超大 body 直打内存与解码器。
// 全仓端点均为 JSON 请求体（无文件上传类大 body 端点，已逐处核对），统一封顶安全；
// 已知 ContentLength 超限直接 413 拒掉（不读 body），chunked 传输由 MaxBytesReader
// 在读取越限时令解码失败兜底。处理器内自包的 MaxBytesReader 不受影响（内层更严者生效）。
// English: global 64KB request-body cap; all endpoints are JSON-only, so no upload exemption exists.
func bodyLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > maxBodyBytes {
			writeError(w, http.StatusRequestEntityTooLarge, "请求体超过 64KB 上限")
			return
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}
