// flow_ingest.go — §FLOW-INGEST-PUSH（S5）4 路由：平台管理面 + 采集点控制面/上传面。
//
// 两套 token 域严格分家：用户会话走 authMiddleware，采集点走 flowCollectorMiddleware；
// 请求体里的 collector_id/user_id 一律不信，身份只从 token 解析并注入 context。
// English: collector control/ingest HTTP surface with independent token domain.
package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/store"
)

// flowIngestMaxBytes 单一常量：上传体上限 48KB（独立于全站 64KB）。
const flowIngestMaxBytes = 48 << 10

var (
	flowIDRE   = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)
	flowDateRE = regexp.MustCompile(`^\d{8}$`)
	flowBKRE   = regexp.MustCompile(`^BK\d{2,6}$`)
	flowCodeRE = regexp.MustCompile(`^\d{6}\.(SH|SZ)$`)
	// dummyHash 固定 64 位 hex：查不到 collector_id 时仍做一次常量时间比较，消除时序侧信道。
	dummyFlowTokenHash = "0000000000000000000000000000000000000000000000000000000000000000"
)

type flowCollectorIDKey struct{}

// flowCollectorMiddleware 采集 token 鉴权：fcol_<id>.<secret>，只注入 collector_id。
func (s *Server) flowCollectorMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.researchDB == nil {
			writeJSON(w, 503, map[string]string{"error": "collector_unavailable"})
			return
		}
		raw := bearerToken(r)
		if !strings.HasPrefix(raw, "fcol_") {
			writeJSON(w, 401, map[string]string{"error": "unauthorized"})
			return
		}
		body := strings.TrimPrefix(raw, "fcol_")
		dot := strings.IndexByte(body, '.')
		if dot <= 0 || dot == len(body)-1 {
			writeJSON(w, 401, map[string]string{"error": "unauthorized"})
			return
		}
		id, secret := body[:dot], body[dot+1:]
		if !flowIDRE.MatchString(id) || secret == "" {
			writeJSON(w, 401, map[string]string{"error": "unauthorized"})
			return
		}
		sum := sha256.Sum256([]byte(raw))
		calc := hex.EncodeToString(sum[:])
		c, found, err := s.researchDB.GetFlowCollectorByTokenHash(id, calc)
		stored := dummyFlowTokenHash
		if err != nil {
			writeJSON(w, 401, map[string]string{"error": "unauthorized"})
			return
		}
		if found {
			stored = c.TokenSHA256
		}
		if subtle.ConstantTimeCompare([]byte(stored), []byte(calc)) != 1 || !found || c.Revoked() {
			writeJSON(w, 401, map[string]string{"error": "unauthorized"})
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), flowCollectorIDKey{}, id)))
	}
}

func flowCollectorFrom(r *http.Request) string {
	v, _ := r.Context().Value(flowCollectorIDKey{}).(string)
	return v
}

// decodeFlowStrict 未知字段即 400；拒尾随 JSON/垃圾字节；使用独立严格解码器。
func decodeFlowStrict(raw []byte, v any) error {
	if len(raw) == 0 {
		return errors.New("bad_request")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errors.New("bad_request")
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("bad_request")
	}
	return nil
}

func flowErr(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"error": code, "message": message})
}

// flowTail 日志只打标识后缀，既便于对账又不把完整标识/请求体摊进日志。
func flowTail(s string) string {
	if len(s) > 8 {
		return s[len(s)-8:]
	}
	return s
}

// logFlowIngestBatch 每批接收/拒绝的结构化日志（不含 token/payload/Authorization）。
func logFlowIngestBatch(collectorID, kind, phase, batchID, snapshotID string, status int, reason string) {
	if kind == "" {
		kind = "-"
	}
	if phase == "" {
		phase = "-"
	}
	if reason == "" {
		reason = "-"
	}
	log.Printf("§FLOW-INGEST collector=%s kind=%s phase=%s batch=%s snapshot=%s status=%d reason=%s",
		collectorID, kind, phase, flowTail(batchID), flowTail(snapshotID), status, reason)
}

func flowBool(v any) (bool, bool) {
	b, ok := v.(bool)
	return b, ok
}

func flowString(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok
}

// flowIsNull 判断原始 JSON token 是否为 null（encoding/json 把 null 写入零值而不报错）。
func flowIsNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// flowDecodeObject 严格解出 JSON 对象并按 allowed/required 校验键集（缺键/多键都算 400）。
func flowDecodeObject(raw []byte, allowed, required []string) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("bad_request")
	}
	var m map[string]json.RawMessage
	if err := decodeFlowStrict(raw, &m); err != nil || m == nil {
		return nil, errors.New("bad_request")
	}
	allowSet := make(map[string]bool, len(allowed))
	for _, k := range allowed {
		allowSet[k] = true
	}
	for k := range m {
		if !allowSet[k] {
			return nil, errors.New("bad_request")
		}
	}
	for _, k := range required {
		if _, ok := m[k]; !ok {
			return nil, errors.New("bad_request")
		}
	}
	return m, nil
}

func flowCheckNonNull(m map[string]json.RawMessage, keys ...string) error {
	for _, k := range keys {
		if raw, ok := m[k]; !ok || flowIsNull(raw) {
			return errors.New("bad_request")
		}
	}
	return nil
}

var (
	flowEnvelopeKeys = []string{"batch_id", "snapshot_id", "kind", "phase", "trade_date", "seq", "is_last", "payload", "progress"}
	flowEnvelopeReq  = []string{"batch_id", "snapshot_id", "kind", "phase", "trade_date", "seq", "is_last", "payload"}
	flowProgressKeys = []string{"codes_total", "codes_no_data", "codes_error", "skipped_bse", "elapsed_sec", "aborted_reason"}
	flowMarketTop    = []string{"flow"}
	flowMarketKeys   = []string{"date", "main_net", "main_pct", "small_net", "medium_net", "large_net", "super_large_net"}
	flowSectorTop    = []string{"expected_total", "sectors"}
	flowSectorRow    = []string{"code", "name", "change_pct", "limitup_cnt", "volume_rank", "amount", "net_inflow", "turnover", "flow_pct_bps"}
	flowStockTop     = []string{"rows"}
	flowStockRow     = []string{"ts_code", "trade_date", "main_net", "main_pct", "amount", "small_net", "medium_net", "large_net", "super_large_net"}
)

// decodeFlowIngestRequest 严格解出信封：未知/缺必备键/禁用字段/null 非可空字段均 400；
// progress 仅 stock 顶层允许且必须为含固定六键的对象，market/sector 出现即 400。
func decodeFlowIngestRequest(raw []byte) (flowIngestRequest, string, string) {
	var req flowIngestRequest
	m, err := flowDecodeObject(raw, flowEnvelopeKeys, flowEnvelopeReq)
	if err != nil {
		return req, "bad_request", "请求体非法"
	}
	if err := flowCheckNonNull(m, flowEnvelopeReq...); err != nil {
		return req, "bad_request", "信封字段不可为 null"
	}
	var kind string
	if err := json.Unmarshal(m["kind"], &kind); err != nil {
		return req, "bad_request", "kind 非法"
	}
	progRaw, hasProg := m["progress"]
	if hasProg && (kind == "market" || kind == "sector") {
		return req, "bad_request", "market/sector 不许带 progress"
	}
	if hasProg {
		pm, err := flowDecodeObject(progRaw, flowProgressKeys, flowProgressKeys)
		if err != nil {
			return req, "bad_request", "progress 结构非法"
		}
		if err := flowCheckNonNull(pm, flowProgressKeys...); err != nil {
			return req, "bad_request", "progress 字段不可为 null"
		}
	} else if kind == "stock" {
		return req, "bad_request", "stock 必须带 progress"
	}
	if err := decodeFlowStrict(raw, &req); err != nil {
		return req, "bad_request", "请求体非法"
	}
	return req, "", ""
}

// handleGetFlowCollectors GET /api/flow/collectors（平台管理员）。
func (s *Server) handleGetFlowCollectors(w http.ResponseWriter, r *http.Request) {
	if !s.requirePlatform(w, r) {
		return
	}
	if s.researchDB == nil {
		flowErr(w, 503, "collector_unavailable", "采集点存储不可用")
		return
	}
	list, err := s.researchDB.ListFlowCollectors()
	if err != nil {
		flowErr(w, 500, "storage_error", "采集点列表读取失败")
		return
	}
	writeJSON(w, 200, map[string]any{"collectors": list, "server_time": time.Now().UTC().Format(time.RFC3339)})
}

// handlePostFlowCollectors POST /api/flow/collectors：create/set_enabled/set_relay/rotate_token/revoke。
func (s *Server) handlePostFlowCollectors(w http.ResponseWriter, r *http.Request) {
	if !s.requirePlatform(w, r) {
		return
	}
	if s.researchDB == nil {
		flowErr(w, 503, "collector_unavailable", "采集点存储不可用")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, flowIngestMaxBytes))
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) || len(raw) > flowIngestMaxBytes {
		flowErr(w, 413, "payload_too_large", "请求体超限")
		return
	}
	if err != nil && !errors.Is(err, io.EOF) {
		flowErr(w, 400, "bad_request", "请求体非法")
		return
	}
	if len(raw) == 0 {
		flowErr(w, 400, "bad_request", "请求体非法")
		return
	}
	var input map[string]any
	if err := decodeFlowStrict(raw, &input); err != nil {
		flowErr(w, 400, "bad_request", "请求体非法")
		return
	}
	action, ok := flowString(input["action"])
	if !ok || action == "" {
		flowErr(w, 400, "bad_request", "action 必填")
		return
	}
	actor := userIDFor(r)
	allowed := func(keys ...string) bool {
		for k := range input {
			if k == "action" {
				continue
			}
			hit := false
			for _, want := range keys {
				if k == want {
					hit = true
					break
				}
			}
			if !hit {
				return false
			}
		}
		return true
	}
	switch action {
	case "create":
		if !allowed("name", "gateway_url", "enabled", "relay_enabled") {
			flowErr(w, 400, "bad_request", "create 含不允许字段")
			return
		}
		name, ok := flowString(input["name"])
		if !ok || utf8.RuneCountInString(name) < 1 || utf8.RuneCountInString(name) > 64 {
			flowErr(w, 400, "bad_request", "name 必须 1..64 字符")
			return
		}
		gw := ""
		if v, has := input["gateway_url"]; has {
			gw, ok = flowString(v)
			if !ok || len(gw) > 512 || utf8.RuneCountInString(gw) > 512 {
				flowErr(w, 400, "bad_request", "gateway_url 非法")
				return
			}
			u, e := url.Parse(gw)
			if e != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
				(u.Path != "" && u.Path != "/") || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
				u.Opaque != "" || u.Hostname() == "" {
				flowErr(w, 400, "bad_request", "gateway_url 非法")
				return
			}
			gw = strings.TrimRight(gw, "/")
		}
		enabled, relay := false, false
		if v, has := input["enabled"]; has {
			if enabled, ok = flowBool(v); !ok {
				flowErr(w, 400, "bad_request", "enabled 必须为布尔")
				return
			}
		}
		if v, has := input["relay_enabled"]; has {
			if relay, ok = flowBool(v); !ok {
				flowErr(w, 400, "bad_request", "relay_enabled 必须为布尔")
				return
			}
		}
		// 默认关闭；显式 enabled 可选且仍走同一审计动作。
		view, token, err := s.researchDB.CreateFlowCollector(name, gw, enabled, relay)
		if err != nil {
			flowErr(w, 500, "storage_error", "创建失败")
			return
		}
		opslog.Audit("flow_collector_create", actor, name, "ok")
		view["token"] = token
		writeJSON(w, 200, view)
		return
	case "set_enabled", "set_relay":
		keys := []string{"collector_id"}
		if action == "set_enabled" {
			keys = append(keys, "enabled")
		} else {
			keys = append(keys, "relay_enabled")
		}
		if !allowed(keys...) || len(input) != len(keys)+1 { // +1 为 action
			flowErr(w, 400, "bad_request", action+" 字段不合法")
			return
		}
		id, ok := flowString(input["collector_id"])
		if !ok || !flowIDRE.MatchString(id) {
			flowErr(w, 400, "bad_request", "collector_id 非法")
			return
		}
		var view map[string]any
		if action == "set_enabled" {
			v, ok := flowBool(input["enabled"])
			if !ok {
				flowErr(w, 400, "bad_request", "enabled 必须为布尔")
				return
			}
			view, err = s.researchDB.SetFlowCollectorEnabled(id, v)
		} else {
			v, ok := flowBool(input["relay_enabled"])
			if !ok {
				flowErr(w, 400, "bad_request", "relay_enabled 必须为布尔")
				return
			}
			view, err = s.researchDB.SetFlowCollectorRelay(id, v)
		}
		if errors.Is(err, store.ErrFlowCollectorNotFound) {
			flowErr(w, 404, "not_found", "采集点不存在")
			return
		}
		if err != nil && strings.Contains(err.Error(), "collector_revoked") {
			flowErr(w, 409, "collector_revoked", "采集点已吊销")
			return
		}
		if err != nil {
			flowErr(w, 500, "storage_error", "更新失败")
			return
		}
		opslog.Audit("flow_collector_"+action, actor, id, "ok")
		writeJSON(w, 200, view)
		return
	case "rotate_token", "revoke":
		if !allowed("collector_id") || len(input) != 2 {
			flowErr(w, 400, "bad_request", action+" 字段不合法")
			return
		}
		id, ok := flowString(input["collector_id"])
		if !ok || !flowIDRE.MatchString(id) {
			flowErr(w, 400, "bad_request", "collector_id 非法")
			return
		}
		var view map[string]any
		if action == "rotate_token" {
			var token string
			view, token, err = s.researchDB.RotateFlowCollectorToken(id)
			if err == nil {
				view["token"] = token
			}
		} else {
			view, err = s.researchDB.RevokeFlowCollector(id)
		}
		if errors.Is(err, store.ErrFlowCollectorNotFound) {
			flowErr(w, 404, "not_found", "采集点不存在")
			return
		}
		if err != nil && strings.Contains(err.Error(), "collector_revoked") {
			flowErr(w, 409, "collector_revoked", "采集点已吊销")
			return
		}
		if err != nil {
			flowErr(w, 500, "storage_error", "更新失败")
			return
		}
		opslog.Audit("flow_collector_"+action, actor, id, "ok")
		writeJSON(w, 200, view)
		return
	default:
		flowErr(w, 400, "bad_request", "未知 action")
	}
}

// handleGetFlowCollectorControl GET /api/flow/collector/control（采集 token）。
func (s *Server) handleGetFlowCollectorControl(w http.ResponseWriter, r *http.Request) {
	id := flowCollectorFrom(r)
	if s.researchDB == nil {
		flowErr(w, 503, "collector_unavailable", "采集点存储不可用")
		return
	}
	c, err := s.researchDB.GetFlowCollector(id)
	if err != nil {
		if errors.Is(err, store.ErrFlowCollectorNotFound) {
			flowErr(w, 401, "unauthorized", "采集点不存在")
		} else {
			flowErr(w, 503, "collector_unavailable", "采集点存储不可用")
		}
		return
	}
	s.researchDB.UpdateFlowCollectorSeen(id, r.RemoteAddr)
	all, err := s.researchDB.StockCodes()
	if err != nil {
		flowErr(w, 503, "universe_unavailable", "股票池查询失败")
		return
	}
	codes := store.SortFlowCodes(all)
	joined := strings.Join(codes, "\n")
	sum := sha256.Sum256([]byte(joined))
	now := time.Now()
	writeJSON(w, 200, map[string]any{
		"collector_id": c.CollectorID, "name": c.Name, "enabled": c.Enabled,
		"control_revision": c.ControlRevision, "server_time": now.UTC().Format(time.RFC3339),
		"ingest_url": "/api/flow/ingest", "max_body_bytes": flowIngestMaxBytes,
		"schedule": map[string]any{
			"intraday_interval_sec": 60,
			"intraday_sessions":     []string{"09:30-11:30", "13:00-15:00"},
			"final_after":           "15:35",
			"stock_after":           "15:35",
		},
		"is_trading_day":          data.IsTradingDay(now),
		"trade_date":              cntime.DayCompactOf(now),
		"stock_universe":          codes,
		"stock_universe_revision": hex.EncodeToString(sum[:]),
	})
}

// flowIngestRequest 严格信封（未知字段即 400）。
type flowIngestRequest struct {
	BatchID    string                    `json:"batch_id"`
	SnapshotID string                    `json:"snapshot_id"`
	Kind       string                    `json:"kind"`
	Phase      string                    `json:"phase"`
	TradeDate  string                    `json:"trade_date"`
	Seq        int                       `json:"seq"`
	IsLast     bool                      `json:"is_last"`
	Payload    json.RawMessage           `json:"payload"`
	Progress   *store.FlowIngestProgress `json:"progress,omitempty"`
}

// handlePostFlowIngest POST /api/flow/ingest（采集 token）。
func (s *Server) handlePostFlowIngest(w http.ResponseWriter, r *http.Request) {
	id := flowCollectorFrom(r)
	if s.researchDB == nil {
		flowErr(w, 503, "collector_unavailable", "采集点存储不可用")
		return
	}
	c, err := s.researchDB.GetFlowCollector(id)
	if err != nil || c.Revoked() {
		flowErr(w, 401, "unauthorized", "采集点不存在")
		return
	}
	if !c.Enabled {
		flowErr(w, 403, "collector_disabled", "采集点已关闭")
		return
	}
	// ① 已知超长直接 413，不读 body。
	if r.ContentLength > flowIngestMaxBytes {
		flowErr(w, 413, "payload_too_large", "请求体超限")
		return
	}
	// ② MaxBytesReader + ③ 复核 len(raw)：chunked(-1) 由这两步兜住。
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, flowIngestMaxBytes))
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) || (err != nil && len(raw) > flowIngestMaxBytes) ||
		(err != nil && !errors.Is(err, io.EOF)) || len(raw) > flowIngestMaxBytes {
		flowErr(w, 413, "payload_too_large", "请求体超限")
		return
	}
	req, code, msg := decodeFlowIngestRequest(raw)
	if code != "" {
		logFlowIngestBatch(id, "", "", "", "", 400, code)
		flowErr(w, 400, code, msg)
		return
	}
	code, msg = validateFlowIngest(&req)
	if code != "" {
		status := 400
		if code == "payload_invalid" || code == "trade_date_not_today" {
			status = 422
		}
		logFlowIngestBatch(id, req.Kind, req.Phase, req.BatchID, req.SnapshotID, status, code)
		flowErr(w, status, code, msg)
		return
	}
	env := store.FlowIngestEnvelope{
		BatchID: req.BatchID, SnapshotID: req.SnapshotID, Kind: req.Kind,
		Phase: req.Phase, TradeDate: req.TradeDate, Seq: req.Seq,
		IsLast: req.IsLast, Payload: req.Payload, Progress: req.Progress,
	}
	res, err := s.researchDB.IngestFlowBatch(id, raw, env, r.RemoteAddr)
	if err != nil {
		status, ecode := flowIngestError(err)
		logFlowIngestBatch(id, req.Kind, req.Phase, req.BatchID, req.SnapshotID, status, ecode)
		flowErr(w, status, ecode, "批次拒绝")
		return
	}
	logFlowIngestBatch(id, req.Kind, req.Phase, req.BatchID, req.SnapshotID, 200,
		flowResultReason(res))
	// 完成态 stock/final/last：提交后补写/幂等修复 marker；写失败 503 可重放 last 批。
	if res.Complete && req.Kind == "stock" && req.Phase == "final" && req.IsLast {
		if e := s.researchDB.ReconcileFlowMarker(s.researchDir); e != nil {
			opslog.Logf("quant", "§FLOW-INGEST marker 写失败 %s", e.Error())
			flowErr(w, 503, "marker_write_failed", "marker 写失败")
			return
		}
	}
	writeJSON(w, 200, res)
}

// flowResultReason 日志用结果摘要（duplicate/complete 状态，无 payload）。
func flowResultReason(res store.FlowIngestResult) string {
	if res.Duplicate {
		if res.Complete {
			return "duplicate_complete"
		}
		return "duplicate"
	}
	if res.Complete {
		return "complete"
	}
	return "accepted"
}

func flowIngestError(err error) (int, string) {
	msg := err.Error()
	for _, code := range []string{"batch_conflict", "seq_conflict", "seq_gap",
		"snapshot_mismatch", "snapshot_complete"} {
		if strings.Contains(msg, code) {
			return 409, code
		}
	}
	if strings.Contains(msg, "payload_invalid") {
		return 422, "payload_invalid"
	}
	opslog.Logf("quant", "§FLOW-INGEST 批次存储失败 %s", msg)
	return 500, "storage_error"
}

// validateFlowIngest 信封/载荷严格校验（未知字段由 DisallowUnknownFields 处理）。
func validateFlowIngest(req *flowIngestRequest) (string, string) {
	if !flowIDRE.MatchString(req.BatchID) || !flowIDRE.MatchString(req.SnapshotID) {
		return "bad_request", "batch_id/snapshot_id 非法"
	}
	if !flowDateRE.MatchString(req.TradeDate) || req.TradeDate != cntime.DayCompactOf(time.Now()) {
		return "trade_date_not_today", "trade_date 非北京今日"
	}
	if req.Seq < 0 {
		return "bad_request", "seq 非法"
	}
	switch req.Kind {
	case "market", "sector":
		if req.Phase != "intraday" && req.Phase != "final" {
			return "bad_request", "phase 非法"
		}
		if req.Progress != nil {
			return "bad_request", "market/sector 不许带 progress"
		}
	case "stock":
		if req.Phase != "final" {
			return "bad_request", "stock 仅允许 final"
		}
		if req.Progress == nil {
			return "bad_request", "stock 必须带 progress"
		}
		p := req.Progress
		if !store.ValidateFlowProgress(*p) {
			return "payload_invalid", "progress 非法"
		}
	default:
		return "bad_request", "kind 非法"
	}
	if len(req.Payload) == 0 {
		return "bad_request", "payload 必填"
	}
	switch req.Kind {
	case "market":
		top, e := flowDecodeObject(req.Payload, flowMarketTop, flowMarketTop)
		if e != nil {
			return "bad_request", "market payload 非法"
		}
		fm, e := flowDecodeObject(top["flow"], flowMarketKeys, flowMarketKeys)
		if e != nil {
			return "bad_request", "flow 字段非法"
		}
		if e = flowCheckNonNull(fm, "date", "main_net", "small_net", "medium_net", "large_net", "super_large_net"); e != nil {
			return "bad_request", "flow 必填字段缺失/null"
		}
		var p store.FlowMarketPayload
		if e := decodeFlowStrict(req.Payload, &p); e != nil {
			return "bad_request", "market payload 类型非法"
		}
		if cntime.CompactDay(p.Flow.Date) != req.TradeDate {
			return "trade_date_not_today", "flow.date 与 trade_date 不一致"
		}
		if !finiteFloat(p.Flow.MainNet) || !finiteFloat(p.Flow.SmallNet) || !finiteFloat(p.Flow.MediumNet) ||
			!finiteFloat(p.Flow.LargeNet) || !finiteFloat(p.Flow.SuperLargeNet) {
			return "payload_invalid", "market 数值非法"
		}
		if p.Flow.MainPct != nil && !finiteFloat(*p.Flow.MainPct) {
			return "payload_invalid", "main_pct 非法"
		}
		if req.Seq != 0 || !req.IsLast {
			return "payload_invalid", "market 必须单批 seq=0 && is_last=true"
		}
	case "sector":
		top, e := flowDecodeObject(req.Payload, flowSectorTop, flowSectorTop)
		if e != nil {
			return "bad_request", "sector payload 非法"
		}
		if e = flowCheckNonNull(top, flowSectorTop...); e != nil {
			return "bad_request", "sector 必填字段缺失/null"
		}
		var raws []json.RawMessage
		if e := json.Unmarshal(top["sectors"], &raws); e != nil {
			return "bad_request", "sectors 必须为数组"
		}
		for _, rr := range raws {
			rm, e := flowDecodeObject(rr, flowSectorRow, flowSectorRow)
			if e != nil {
				return "bad_request", "sector 行结构非法"
			}
			if e = flowCheckNonNull(rm, flowSectorRow...); e != nil {
				return "bad_request", "sector 行字段缺失/null"
			}
		}
		var p store.FlowSectorPayload
		if e := decodeFlowStrict(req.Payload, &p); e != nil {
			return "bad_request", "sector payload 类型非法"
		}
		if p.ExpectedTotal < 1 || p.ExpectedTotal > 2000 || len(p.Sectors) == 0 {
			return "payload_invalid", "sector expected_total/sectors 非法"
		}
		seen := map[string]bool{}
		for _, row := range p.Sectors {
			if seen[row.Code] || !flowBKRE.MatchString(row.Code) || strings.TrimSpace(row.Name) == "" ||
				utf8.RuneCountInString(row.Name) > 64 ||
				!finiteFloat(row.ChangePct) || row.LimitupCnt < 0 || row.VolumeRank < 0 ||
				!finiteFloat(row.Amount) || row.Amount < 0 || !finiteFloat(row.NetInflow) ||
				!finiteFloat(row.Turnover) || row.Turnover < 0 || !finiteFloat(row.FlowPctBps) {
				return "payload_invalid", "sector 行非法"
			}
			seen[row.Code] = true
		}
	case "stock":
		top, e := flowDecodeObject(req.Payload, flowStockTop, flowStockTop)
		if e != nil {
			return "bad_request", "stock payload 非法"
		}
		if e = flowCheckNonNull(top, flowStockTop...); e != nil {
			return "bad_request", "stock payload 字段缺失/null"
		}
		var raws []json.RawMessage
		if e := json.Unmarshal(top["rows"], &raws); e != nil {
			return "bad_request", "rows 必须为数组"
		}
		for _, rr := range raws {
			rm, e := flowDecodeObject(rr, flowStockRow, flowStockRow)
			if e != nil {
				return "bad_request", "stock 行结构非法"
			}
			if e = flowCheckNonNull(rm, "ts_code", "trade_date", "main_net", "small_net",
				"medium_net", "large_net", "super_large_net"); e != nil {
				return "bad_request", "stock 行字段缺失/null"
			}
		}
		var p store.FlowStockPayload
		if e := decodeFlowStrict(req.Payload, &p); e != nil {
			return "bad_request", "stock payload 类型非法"
		}
		seen := map[string]bool{}
		for _, row := range p.Rows {
			if seen[row.TsCode] || !flowCodeRE.MatchString(row.TsCode) || row.TradeDate != req.TradeDate ||
				!finiteFloat(row.MainNet) || !finiteFloat(row.SmallNet) || !finiteFloat(row.MediumNet) ||
				!finiteFloat(row.LargeNet) || !finiteFloat(row.SuperLargeNet) {
				return "payload_invalid", "stock 行非法"
			}
			seen[row.TsCode] = true
			if row.MainPct != nil && !finiteFloat(*row.MainPct) {
				return "payload_invalid", "main_pct 非法"
			}
			if row.Amount != nil && (!finiteFloat(*row.Amount) || *row.Amount < 0) {
				return "payload_invalid", "amount 非法"
			}
		}
	}
	return "", ""
}

func finiteFloat(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }
