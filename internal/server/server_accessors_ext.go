// server_accessors_ext.go — 自 server.go 拆出的只读访问器（§B01-CODE-SIZE，2026-12-26；仅代码移动，不改语义）。
package server

import (
	"net/http"

	"quant-trading-v2/internal/auth"
)

// GetSSE 返回 SSE 事件推送器。
func (s *Server) GetSSE() *SSEBroker { return s.sse }

// GetServeMux 返回路由注册表。
func (s *Server) GetServeMux() *http.ServeMux { return s.mux }

// GetAuthManager 返回认证管理器。
func (s *Server) GetAuthManager() *auth.Manager { return s.auth }
