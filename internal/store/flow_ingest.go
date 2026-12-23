// flow_ingest.go — §FLOW-INGEST-PUSH（S5）采集点注册表、批次幂等/完成事务与读快照。
//
// 为什么是独立文件：不改 store.migrate()/schemaVersion，首次读写前惰性建 5 张表；
// 旧二进制开新库时这些表只是"不认识的表"，不会被迁移逻辑改坏，回滚只需换回旧 quant。
// 个股不新建日频表：完成事务在同一 *sql.Tx 内写 stock_moneyflow_daily（见 upsertStockMoneyFlowTx）。
// English: collector registry, idempotent batch ingest and complete-only read snapshots.
package store

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"quant-trading-v2/internal/cntime"
)

// FlowCollector 采集点注册行。token_sha256 只在表内出现，公开视图由 Public() 派生。
type FlowCollector struct {
	CollectorID     string `json:"collector_id"`
	Name            string `json:"name"`
	TokenSHA256     string `json:"-"` // 仅内部鉴权，绝不出现在 JSON
	GatewayURL      string `json:"gateway_url"`
	Enabled         bool   `json:"enabled"`
	RelayEnabled    bool   `json:"relay_enabled"`
	ControlRevision int    `json:"control_revision"`
	TokenIssuedAt   string `json:"token_issued_at"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
	LastSeenAt      string `json:"last_seen_at"`
	LastRemoteIP    string `json:"-"` // 运维内部列，公开/列表 JSON 不返回
	RevokedAt       string `json:"revoked_at"`
}

// Revoked 非空吊销时间＝不可恢复的吊销态。
func (c FlowCollector) Revoked() bool { return strings.TrimSpace(c.RevokedAt) != "" }

// Public 控制面公开视图：绝不返回 token_sha256 / last_remote_ip。
func (c FlowCollector) Public() map[string]any {
	return map[string]any{
		"collector_id": c.CollectorID, "name": c.Name,
		"gateway_url": c.GatewayURL, "enabled": c.Enabled,
		"relay_enabled": c.RelayEnabled, "control_revision": c.ControlRevision,
		"has_token":  strings.TrimSpace(c.TokenSHA256) != "",
		"created_at": c.CreatedAt, "updated_at": c.UpdatedAt,
		"last_seen_at": c.LastSeenAt, "revoked": c.Revoked(),
	}
}

// FlowSnapshot 快照头。只有 status=complete 才对读侧可见。
type FlowSnapshot struct {
	CollectorID string `json:"collector_id"`
	SnapshotID  string `json:"snapshot_id"`
	Kind        string `json:"kind"`
	Phase       string `json:"phase"`
	TradeDate   string `json:"trade_date"`
	Status      string `json:"status"`
	LastSeq     int    `json:"last_seq"`
	BatchCount  int    `json:"batch_count"`
	StartedAt   string `json:"started_at"`
	CompleteAt  string `json:"complete_at"`
	StatsJSON   string `json:"stats_json"`
}

// FlowMarketPayload 大盘快照载荷；source 由服务端固定，客户端不传。
type FlowMarketPayload struct {
	Flow struct {
		Date          string   `json:"date"`
		MainNet       float64  `json:"main_net"`
		MainPct       *float64 `json:"main_pct"`
		SmallNet      float64  `json:"small_net"`
		MediumNet     float64  `json:"medium_net"`
		LargeNet      float64  `json:"large_net"`
		SuperLargeNet float64  `json:"super_large_net"`
	} `json:"flow"`
}

// FlowSectorRow 板块快照一行；gain_2d/event_desc 不上行，云端留零值。
type FlowSectorRow struct {
	Code       string  `json:"code"`
	Name       string  `json:"name"`
	ChangePct  float64 `json:"change_pct"`
	LimitupCnt int     `json:"limitup_cnt"`
	VolumeRank int     `json:"volume_rank"`
	Amount     float64 `json:"amount"`
	NetInflow  float64 `json:"net_inflow"`
	Turnover   float64 `json:"turnover"`
	FlowPctBps float64 `json:"flow_pct_bps"`
}

// FlowSectorPayload 板块快照载荷，expected_total 每批必须一致。
type FlowSectorPayload struct {
	ExpectedTotal int             `json:"expected_total"`
	Sectors       []FlowSectorRow `json:"sectors"`
}

// FlowStockRow 个股快照一行（不落新表，复用 stock_moneyflow_daily）。
type FlowStockRow struct {
	TsCode        string   `json:"ts_code"`
	TradeDate     string   `json:"trade_date"`
	MainNet       float64  `json:"main_net"`
	MainPct       *float64 `json:"main_pct"`
	Amount        *float64 `json:"amount"`
	SmallNet      float64  `json:"small_net"`
	MediumNet     float64  `json:"medium_net"`
	LargeNet      float64  `json:"large_net"`
	SuperLargeNet float64  `json:"super_large_net"`
}

// FlowStockPayload 个股快照载荷。
type FlowStockPayload struct {
	Rows []FlowStockRow `json:"rows"`
}

// FlowIngestProgress 采集端累计进度（云端不信 codes_ok，按实写重算）。
type FlowIngestProgress struct {
	CodesTotal    int     `json:"codes_total"`
	CodesNoData   int     `json:"codes_no_data"`
	CodesError    int     `json:"codes_error"`
	SkippedBSE    int     `json:"skipped_bse"`
	ElapsedSec    float64 `json:"elapsed_sec"`
	AbortedReason string  `json:"aborted_reason"`
}

// FlowIngestEnvelope 严格解码后的通用信封。Payload 由 handler 按 kind 再解码。
type FlowIngestEnvelope struct {
	BatchID    string              `json:"batch_id"`
	SnapshotID string              `json:"snapshot_id"`
	Kind       string              `json:"kind"`
	Phase      string              `json:"phase"`
	TradeDate  string              `json:"trade_date"`
	Seq        int                 `json:"seq"`
	IsLast     bool                `json:"is_last"`
	Payload    json.RawMessage     `json:"payload"`
	Progress   *FlowIngestProgress `json:"progress,omitempty"`
}

// FlowIngestResult 批次响应载荷（不含 token/payload）。
type FlowIngestResult struct {
	OK         bool   `json:"ok"`
	Duplicate  bool   `json:"duplicate"`
	Complete   bool   `json:"complete"`
	SnapshotID string `json:"snapshot_id"`
	Seq        int    `json:"seq"`
	BatchID    string `json:"batch_id"`
	StatsJSON  string `json:"-"`
}

// FlowMarketSnapshot 已归档的大盘快照（读侧用）。
type FlowMarketSnapshot struct {
	CollectorID   string   `json:"collector_id"`
	SnapshotID    string   `json:"snapshot_id"`
	TradeDate     string   `json:"trade_date"`
	Phase         string   `json:"phase"`
	CompleteAt    string   `json:"complete_at"`
	FlowDate      string   `json:"flow_date"`
	MainNet       float64  `json:"main_net"`
	MainPct       *float64 `json:"main_pct"`
	SmallNet      float64  `json:"small_net"`
	MediumNet     float64  `json:"medium_net"`
	LargeNet      float64  `json:"large_net"`
	SuperLargeNet float64  `json:"super_large_net"`
	Source        string   `json:"source"`
}

// FlowSectorSnapshotForRead 已归档的板块快照（读侧用），保留全部 9 列。
type FlowSectorSnapshotForRead struct {
	CollectorID string  `json:"collector_id"`
	SnapshotID  string  `json:"snapshot_id"`
	TradeDate   string  `json:"trade_date"`
	Phase       string  `json:"phase"`
	CompleteAt  string  `json:"complete_at"`
	Code        string  `json:"code"`
	Name        string  `json:"name"`
	ChangePct   float64 `json:"change_pct"`
	LimitupCnt  int     `json:"limitup_cnt"`
	VolumeRank  int     `json:"volume_rank"`
	Amount      float64 `json:"amount"`
	NetInflow   float64 `json:"net_inflow"`
	Turnover    float64 `json:"turnover"`
	FlowPctBps  float64 `json:"flow_pct_bps"`
}

// MoneyflowRunMarker 与旧采集器/调度闸兼容的 marker 结构（多出字段读侧忽略）。
type MoneyflowRunMarker struct {
	Day         string  `json:"day"`
	Mode        string  `json:"mode"`
	Status      string  `json:"status"`
	CodesTotal  int     `json:"codes_total"`
	CodesOK     int     `json:"codes_ok"`
	CodesNoData int     `json:"codes_no_data"`
	CodesError  int     `json:"codes_error"`
	SkippedBSE  int     `json:"skipped_bse"`
	RowsWritten int     `json:"rows_written"`
	CoveragePct float64 `json:"coverage_pct"`
	ElapsedSec  float64 `json:"elapsed_sec"`
	StartedAt   string  `json:"started_at"`
	FinishedAt  string  `json:"finished_at"`
	Note        string  `json:"note"`
}

// ErrFlowCollectorNotFound 采集点不存在（控制面映射 404）。
var ErrFlowCollectorNotFound = errors.New("flow_collector_not_found")

// ensureFlowIngestSchema 惰性建 5 表 + 1 索引（不改 schemaVersion）。
// 按 DB 实例缓存成功态；首次失败不永久缓存，下次调用可重试。
func (d *DB) ensureFlowIngestSchema() error {
	d.flowIngestMu.Lock()
	defer d.flowIngestMu.Unlock()
	if d.flowIngestReady {
		return nil
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS flow_collector (
				collector_id TEXT PRIMARY KEY,
				name TEXT NOT NULL DEFAULT '',
				token_sha256 TEXT NOT NULL UNIQUE,
				gateway_url TEXT NOT NULL DEFAULT '',
				enabled INTEGER NOT NULL DEFAULT 0,
				relay_enabled INTEGER NOT NULL DEFAULT 0,
				control_revision INTEGER NOT NULL DEFAULT 1,
				token_issued_at TEXT NOT NULL,
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL,
				last_seen_at TEXT NOT NULL DEFAULT '',
				last_remote_ip TEXT NOT NULL DEFAULT '',
				revoked_at TEXT NOT NULL DEFAULT ''
			)`,
		`CREATE TABLE IF NOT EXISTS flow_snapshot (
				collector_id TEXT NOT NULL,
				snapshot_id TEXT NOT NULL,
				kind TEXT NOT NULL CHECK(kind IN ('market','sector','stock')),
				phase TEXT NOT NULL CHECK(phase IN ('intraday','final')),
				trade_date TEXT NOT NULL,
				status TEXT NOT NULL CHECK(status IN ('open','complete')),
				last_seq INTEGER NOT NULL DEFAULT -1,
				batch_count INTEGER NOT NULL DEFAULT 0,
				started_at TEXT NOT NULL,
				complete_at TEXT NOT NULL DEFAULT '',
				stats_json TEXT NOT NULL DEFAULT '{}',
				PRIMARY KEY (collector_id, snapshot_id)
			)`,
		`CREATE INDEX IF NOT EXISTS idx_flow_snapshot_read ON flow_snapshot(trade_date, kind, status, complete_at)`,
		`CREATE TABLE IF NOT EXISTS flow_ingest_batch (
				collector_id TEXT NOT NULL,
				batch_id TEXT NOT NULL,
				snapshot_id TEXT NOT NULL,
				seq INTEGER NOT NULL,
				is_last INTEGER NOT NULL DEFAULT 0,
				kind TEXT NOT NULL,
				phase TEXT NOT NULL,
				trade_date TEXT NOT NULL,
				request_sha256 TEXT NOT NULL,
				payload_json TEXT NOT NULL,
				received_at TEXT NOT NULL,
				PRIMARY KEY (collector_id, batch_id),
				UNIQUE (collector_id, snapshot_id, seq)
			)`,
		`CREATE TABLE IF NOT EXISTS flow_market_snapshot (
				collector_id TEXT NOT NULL,
				snapshot_id TEXT NOT NULL,
				trade_date TEXT NOT NULL,
				phase TEXT NOT NULL,
				flow_date TEXT NOT NULL,
				main_net REAL NOT NULL,
				main_pct REAL,
				small_net REAL NOT NULL,
				medium_net REAL NOT NULL,
				large_net REAL NOT NULL,
				super_large_net REAL NOT NULL,
				source TEXT NOT NULL,
				PRIMARY KEY (collector_id, snapshot_id)
			)`,
		`CREATE TABLE IF NOT EXISTS flow_sector_snapshot (
				collector_id TEXT NOT NULL,
				snapshot_id TEXT NOT NULL,
				trade_date TEXT NOT NULL,
				phase TEXT NOT NULL,
				code TEXT NOT NULL,
				name TEXT NOT NULL,
				change_pct REAL NOT NULL,
				limitup_cnt INTEGER NOT NULL,
				volume_rank INTEGER NOT NULL,
				amount REAL NOT NULL,
				net_inflow REAL NOT NULL,
				turnover REAL NOT NULL,
				flow_pct_bps REAL NOT NULL DEFAULT 0,
				PRIMARY KEY (collector_id, snapshot_id, code)
			)`,
	}
	for _, stmt := range stmts {
		if _, err := d.db.Exec(stmt); err != nil {
			return fmt.Errorf("flow ingest schema: %w", err)
		}
	}
	d.flowIngestReady = true
	return nil
}

// nowRFC3339 统一 UTC RFC3339（秒精度），与表注释/契约一致。
func flowNow() string { return time.Now().UTC().Format(time.RFC3339) }

// flowCollectorTokenForID 用既有 collector_id 派生秘密：fcol_<id>.<base64url(32B)>。
// 轮换必须复用原 collector_id，否则 token 前缀会指向不存在的采集点。
func flowCollectorTokenForID(id string) (token, tokenHash string, err error) {
	secret := make([]byte, 32)
	if _, err = rand.Read(secret); err != nil {
		return
	}
	token = "fcol_" + id + "." + base64.RawURLEncoding.EncodeToString(secret)
	sum := sha256.Sum256([]byte(token))
	tokenHash = hex.EncodeToString(sum[:])
	return
}

// newFlowCollectorToken 生成新 collector_id 与一次性 token。
func newFlowCollectorToken() (id, token, tokenHash string, err error) {
	raw := make([]byte, 16)
	if _, err = rand.Read(raw); err != nil {
		return
	}
	id = "fc_" + hex.EncodeToString(raw)
	token, tokenHash, err = flowCollectorTokenForID(id)
	return
}

// FlowHashToken 与 auth.hashToken 同算法（SHA-256 hex），供 middleware 常量比较使用。
func FlowHashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// CreateFlowCollector 创建采集点（默认关闭，可由显式 enabled 打开），返回公开视图 + 一次性 token。
func (d *DB) CreateFlowCollector(name, gatewayURL string, enabled, relay bool) (map[string]any, string, error) {
	if err := d.ensureFlowIngestSchema(); err != nil {
		return nil, "", err
	}
	id, token, hash, err := newFlowCollectorToken()
	if err != nil {
		return nil, "", err
	}
	now := flowNow()
	_, err = d.db.Exec(`INSERT INTO flow_collector
		(collector_id,name,token_sha256,gateway_url,enabled,relay_enabled,control_revision,token_issued_at,created_at,updated_at)
		VALUES (?,?,?,?,?,?,1,?,?,?)`, id, name, hash, gatewayURL, boolInt(enabled), boolInt(relay), now, now, now)
	if err != nil {
		return nil, "", err
	}
	c, err := d.GetFlowCollector(id)
	if err != nil {
		return nil, "", err
	}
	return c.Public(), token, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// GetFlowCollector 按主键取（含哈希，仅内部使用）。
func (d *DB) GetFlowCollector(id string) (FlowCollector, error) {
	if err := d.ensureFlowIngestSchema(); err != nil {
		return FlowCollector{}, err
	}
	var c FlowCollector
	var enabled, relay, rev int
	err := d.db.QueryRow(`SELECT collector_id,name,token_sha256,gateway_url,enabled,relay_enabled,
		control_revision,token_issued_at,created_at,updated_at,last_seen_at,last_remote_ip,revoked_at
		FROM flow_collector WHERE collector_id=?`, id).Scan(
		&c.CollectorID, &c.Name, &c.TokenSHA256, &c.GatewayURL, &enabled, &relay,
		&c.ControlRevision, &c.TokenIssuedAt, &c.CreatedAt, &c.UpdatedAt,
		&c.LastSeenAt, &c.LastRemoteIP, &c.RevokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return FlowCollector{}, ErrFlowCollectorNotFound
	}
	if err != nil {
		return FlowCollector{}, err
	}
	c.Enabled, c.RelayEnabled = enabled != 0, relay != 0
	_ = rev
	return c, nil
}

// GetFlowCollectorByTokenHash 按 token 前缀解析出的 id 定位并比对哈希；
// 不存在或哈希不匹配都返回 found=false（不区分原因，避免侧信道）。
func (d *DB) GetFlowCollectorByTokenHash(id, hash string) (FlowCollector, bool, error) {
	c, err := d.GetFlowCollector(id)
	if errors.Is(err, ErrFlowCollectorNotFound) {
		return FlowCollector{}, false, nil
	}
	if err != nil {
		return FlowCollector{}, false, err
	}
	if subtle.ConstantTimeCompare([]byte(c.TokenSHA256), []byte(hash)) != 1 {
		return FlowCollector{}, false, nil
	}
	return c, true, nil
}

// ListFlowCollectors 返回公开视图列表（按 created_at/collector_id 稳定排序）。
func (d *DB) ListFlowCollectors() ([]map[string]any, error) {
	if err := d.ensureFlowIngestSchema(); err != nil {
		return nil, err
	}
	rows, err := d.db.Query(`SELECT collector_id,name,token_sha256,gateway_url,enabled,relay_enabled,
		control_revision,token_issued_at,created_at,updated_at,last_seen_at,last_remote_ip,revoked_at
		FROM flow_collector ORDER BY created_at,collector_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var c FlowCollector
		var enabled, relay int
		if err := rows.Scan(&c.CollectorID, &c.Name, &c.TokenSHA256, &c.GatewayURL, &enabled, &relay,
			&c.ControlRevision, &c.TokenIssuedAt, &c.CreatedAt, &c.UpdatedAt,
			&c.LastSeenAt, &c.LastRemoteIP, &c.RevokedAt); err != nil {
			return nil, err
		}
		c.Enabled, c.RelayEnabled = enabled != 0, relay != 0
		out = append(out, c.Public())
	}
	return out, rows.Err()
}

// SetFlowCollectorEnabled 启停并递增 control_revision；吊销态拒绝。
func (d *DB) SetFlowCollectorEnabled(id string, enabled bool) (map[string]any, error) {
	c, err := d.GetFlowCollector(id)
	if err != nil {
		return nil, err
	}
	if c.Revoked() {
		return nil, errors.New("collector_revoked")
	}
	if enabled && strings.TrimSpace(c.TokenSHA256) == "" {
		return nil, errors.New("collector_token_missing")
	}
	_, err = d.db.Exec(`UPDATE flow_collector SET enabled=?,control_revision=control_revision+1,updated_at=? WHERE collector_id=?`,
		boolInt(enabled), flowNow(), id)
	if err != nil {
		return nil, err
	}
	c, err = d.GetFlowCollector(id)
	if err != nil {
		return nil, err
	}
	return c.Public(), nil
}

// SetFlowCollectorRelay 改中继参与位并递增 revision。
func (d *DB) SetFlowCollectorRelay(id string, relay bool) (map[string]any, error) {
	c, err := d.GetFlowCollector(id)
	if err != nil {
		return nil, err
	}
	if c.Revoked() {
		return nil, errors.New("collector_revoked")
	}
	if _, err = d.db.Exec(`UPDATE flow_collector SET relay_enabled=?,control_revision=control_revision+1,updated_at=? WHERE collector_id=?`,
		boolInt(relay), flowNow(), id); err != nil {
		return nil, err
	}
	c, err = d.GetFlowCollector(id)
	if err != nil {
		return nil, err
	}
	return c.Public(), nil
}

// RotateFlowCollectorToken 轮换 token（旧 token 立即失效），返回一次性新 token。
func (d *DB) RotateFlowCollectorToken(id string) (map[string]any, string, error) {
	c, err := d.GetFlowCollector(id)
	if err != nil {
		return nil, "", err
	}
	if c.Revoked() {
		return nil, "", errors.New("collector_revoked")
	}
	token, hash, err := flowCollectorTokenForID(id)
	if err != nil {
		return nil, "", err
	}
	now := flowNow()
	// 只替换 token 哈希并递增 revision；enabled 不由轮换隐式改写。
	if _, err = d.db.Exec(`UPDATE flow_collector SET token_sha256=?,token_issued_at=?,
		control_revision=control_revision+1,updated_at=? WHERE collector_id=?`, hash, now, now, id); err != nil {
		return nil, "", err
	}
	c, err = d.GetFlowCollector(id)
	if err != nil {
		return nil, "", err
	}
	return c.Public(), token, nil
}

// RevokeFlowCollector 吊销（不可恢复），重复调用幂等。
func (d *DB) RevokeFlowCollector(id string) (map[string]any, error) {
	c, err := d.GetFlowCollector(id)
	if err != nil {
		return nil, err
	}
	if !c.Revoked() {
		now := flowNow()
		if _, err = d.db.Exec(`UPDATE flow_collector SET revoked_at=?,enabled=0,
			control_revision=control_revision+1,updated_at=? WHERE collector_id=?`, now, now, id); err != nil {
			return nil, err
		}
		c, err = d.GetFlowCollector(id)
		if err != nil {
			return nil, err
		}
	}
	return c.Public(), nil
}

// UpdateFlowCollectorSeen 更新 last_seen_at/last_remote_ip（小事务，失败不影响批次）。
func (d *DB) UpdateFlowCollectorSeen(id, remoteIP string) {
	if _, err := d.db.Exec(`UPDATE flow_collector SET last_seen_at=?,last_remote_ip=? WHERE collector_id=?`,
		flowNow(), remoteIP, id); err != nil {
		log.Printf("§FLOW-INGEST collector seen update failed: %v", err)
	}
}

// normalizeGatewayURL 节点链排除用的地址归一：去尾斜杠 + host 小写。
func normalizeGatewayURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return strings.TrimRight(s, "/")
	}
	u.Host = strings.ToLower(u.Host)
	u.RawQuery, u.Fragment = "", ""
	return strings.TrimRight(u.String(), "/")
}

// NormalizeFlowGatewayURL 对外暴露同一归一（节点排除与装配判据不得各写一份）。
func NormalizeFlowGatewayURL(raw string) string { return normalizeGatewayURL(raw) }

// FlowRelayExclusionURLs 返回 relay_enabled=0 且未吊销的采集点地址（规范化）。
func (d *DB) FlowRelayExclusionURLs() ([]string, error) {
	if err := d.ensureFlowIngestSchema(); err != nil {
		return nil, err
	}
	rows, err := d.db.Query(`SELECT gateway_url FROM flow_collector
		WHERE relay_enabled=0 AND revoked_at='' AND gateway_url<>'' ORDER BY gateway_url`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	seen := map[string]bool{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		n := normalizeGatewayURL(raw)
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out, rows.Err()
}

// flowBatchRow 完成事务重放时的一批记录。
type flowBatchRow struct {
	SnapshotID string
	Seq        int
	IsLast     bool
	Kind       string
	Phase      string
	TradeDate  string
	Hash       string
	Payload    string
}

// IngestFlowBatch 单批入库；严格幂等/seq/快照状态校验与完成事务都在这里。
// raw 是完整原始请求体字节（用于 request_sha256）；env 已经 handler 严格校验。
func (d *DB) IngestFlowBatch(collectorID string, raw []byte, env FlowIngestEnvelope, remoteIP string) (FlowIngestResult, error) {
	if err := d.ensureFlowIngestSchema(); err != nil {
		return FlowIngestResult{}, err
	}
	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:])
	tx, err := d.db.Begin()
	if err != nil {
		return FlowIngestResult{}, err
	}
	defer tx.Rollback()

	// 重复批次：同哈希 + 同元数据 → duplicate；异字节/异元数据 → batch_conflict。
	var bHash, bSnap, bKind, bPhase, bDate string
	var bSeq, bLast int
	err = tx.QueryRow(`SELECT request_sha256,snapshot_id,kind,phase,trade_date,seq,is_last
		FROM flow_ingest_batch WHERE collector_id=? AND batch_id=?`, collectorID, env.BatchID).Scan(
		&bHash, &bSnap, &bKind, &bPhase, &bDate, &bSeq, &bLast)
	if err == nil {
		if bHash != hash || bSnap != env.SnapshotID || bKind != env.Kind || bPhase != env.Phase ||
			bDate != env.TradeDate || bSeq != env.Seq || bLast != boolInt(env.IsLast) {
			return FlowIngestResult{}, errors.New("batch_conflict")
		}
		snap, sErr := loadFlowSnapshot(tx, collectorID, env.SnapshotID)
		if sErr != nil {
			return FlowIngestResult{}, sErr
		}
		// 完成态 last 批重发：按 stats_json 补写 marker（幂等修复），由调用方提交后补写文件。
		res := FlowIngestResult{OK: true, Duplicate: true, Complete: snap.Status == "complete",
			SnapshotID: env.SnapshotID, Seq: env.Seq, BatchID: env.BatchID, StatsJSON: snap.StatsJSON}
		if err = tx.Commit(); err != nil {
			return FlowIngestResult{}, err
		}
		d.UpdateFlowCollectorSeen(collectorID, remoteIP)
		return res, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return FlowIngestResult{}, err
	}

	// 首个批次创建 open 快照；后续批次只复用同一 collector+snapshot 状态机。
	snap, err := loadFlowSnapshot(tx, collectorID, env.SnapshotID)
	if errors.Is(err, sql.ErrNoRows) {
		if env.Seq != 0 {
			return FlowIngestResult{}, errors.New("seq_gap")
		}
		if _, err = tx.Exec(`INSERT INTO flow_snapshot
			(collector_id,snapshot_id,kind,phase,trade_date,status,last_seq,batch_count,started_at)
			VALUES (?,?,?,?,?,'open',-1,0,?)`, collectorID, env.SnapshotID, env.Kind, env.Phase,
			env.TradeDate, flowNow()); err != nil {
			return FlowIngestResult{}, err
		}
		snap, err = loadFlowSnapshot(tx, collectorID, env.SnapshotID)
		if err != nil {
			return FlowIngestResult{}, err
		}
	} else if err != nil {
		return FlowIngestResult{}, err
	}
	if snap.Kind != env.Kind || snap.Phase != env.Phase || snap.TradeDate != env.TradeDate {
		return FlowIngestResult{}, errors.New("snapshot_mismatch")
	}
	if snap.Status == "complete" {
		return FlowIngestResult{}, errors.New("snapshot_complete")
	}
	if env.Seq != snap.LastSeq+1 {
		if env.Seq <= snap.LastSeq {
			return FlowIngestResult{}, errors.New("seq_conflict")
		}
		return FlowIngestResult{}, errors.New("seq_gap")
	}
	payloadJSON, err := json.Marshal(env.Payload)
	if err != nil {
		return FlowIngestResult{}, err
	}
	if _, err = tx.Exec(`INSERT INTO flow_ingest_batch
		(collector_id,batch_id,snapshot_id,seq,is_last,kind,phase,trade_date,request_sha256,payload_json,received_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`, collectorID, env.BatchID, env.SnapshotID, env.Seq,
		boolInt(env.IsLast), env.Kind, env.Phase, env.TradeDate, hash, string(payloadJSON), flowNow()); err != nil {
		return FlowIngestResult{}, err
	}
	if _, err = tx.Exec(`UPDATE flow_snapshot SET last_seq=?,batch_count=batch_count+1 WHERE collector_id=? AND snapshot_id=?`,
		env.Seq, collectorID, env.SnapshotID); err != nil {
		return FlowIngestResult{}, err
	}
	complete := false
	stats := "{}"
	if env.IsLast {
		stats, err = d.completeFlowSnapshotTx(tx, collectorID, &snap, env, payloadJSON)
		if err != nil {
			return FlowIngestResult{}, err
		}
		complete = true
	}
	res := FlowIngestResult{OK: true, Duplicate: false, Complete: complete,
		SnapshotID: env.SnapshotID, Seq: env.Seq, BatchID: env.BatchID, StatsJSON: stats}
	if err = tx.Commit(); err != nil {
		return FlowIngestResult{}, err
	}
	d.UpdateFlowCollectorSeen(collectorID, remoteIP)
	return res, nil
}

func loadFlowSnapshot(tx *sql.Tx, collectorID, snapshotID string) (FlowSnapshot, error) {
	var s FlowSnapshot
	err := tx.QueryRow(`SELECT collector_id,snapshot_id,kind,phase,trade_date,status,last_seq,batch_count,started_at,complete_at,stats_json
		FROM flow_snapshot WHERE collector_id=? AND snapshot_id=?`, collectorID, snapshotID).Scan(
		&s.CollectorID, &s.SnapshotID, &s.Kind, &s.Phase, &s.TradeDate, &s.Status,
		&s.LastSeq, &s.BatchCount, &s.StartedAt, &s.CompleteAt, &s.StatsJSON)
	return s, err
}

// completeFlowSnapshotTx 按 seq 重放全部批次，校验后在同一事务写正式表并封口。
func (d *DB) completeFlowSnapshotTx(tx *sql.Tx, collectorID string, snap *FlowSnapshot, env FlowIngestEnvelope, lastPayload []byte) (string, error) {
	rows, err := tx.Query(`SELECT snapshot_id,seq,is_last,kind,phase,trade_date,request_sha256,payload_json
		FROM flow_ingest_batch WHERE collector_id=? AND snapshot_id=? ORDER BY seq`, collectorID, env.SnapshotID)
	if err != nil {
		return "", err
	}
	batches := []flowBatchRow{}
	for rows.Next() {
		var b flowBatchRow
		var last int
		if err := rows.Scan(&b.SnapshotID, &b.Seq, &last, &b.Kind, &b.Phase, &b.TradeDate, &b.Hash, &b.Payload); err != nil {
			rows.Close()
			return "", err
		}
		b.IsLast = last != 0
		batches = append(batches, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(batches) == 0 || len(batches) != snap.BatchCount+1 || len(batches) != env.Seq+1 {
		return "", errors.New("payload_invalid")
	}
	for i, b := range batches {
		if b.Seq != i {
			return "", errors.New("seq_gap")
		}
	}
	if !batches[len(batches)-1].IsLast {
		return "", errors.New("seq_gap")
	}
	for _, b := range batches {
		if b.Kind != env.Kind || b.Phase != env.Phase || b.TradeDate != env.TradeDate || b.SnapshotID != env.SnapshotID {
			return "", errors.New("snapshot_mismatch")
		}
	}
	stats := map[string]any{}
	finished := flowNow()
	switch env.Kind {
	case "market":
		if len(batches) != 1 || batches[0].Seq != 0 {
			return "", errors.New("payload_invalid")
		}
		var p FlowMarketPayload
		if err := json.Unmarshal([]byte(batches[0].Payload), &p); err != nil {
			return "", errors.New("payload_invalid")
		}
		if cntime.CompactDay(p.Flow.Date) != env.TradeDate || !finite(p.Flow.MainNet) ||
			!finite(p.Flow.SmallNet) || !finite(p.Flow.MediumNet) || !finite(p.Flow.LargeNet) ||
			!finite(p.Flow.SuperLargeNet) || (p.Flow.MainPct != nil && !finite(*p.Flow.MainPct)) {
			return "", errors.New("payload_invalid")
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO flow_market_snapshot
			(collector_id,snapshot_id,trade_date,phase,flow_date,main_net,main_pct,small_net,medium_net,large_net,super_large_net,source)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,'eastmoney_flow_push')`, collectorID, env.SnapshotID,
			env.TradeDate, env.Phase, cntime.CompactDay(p.Flow.Date), p.Flow.MainNet, p.Flow.MainPct,
			p.Flow.SmallNet, p.Flow.MediumNet, p.Flow.LargeNet, p.Flow.SuperLargeNet); err != nil {
			return "", err
		}
		stats["started_at"], stats["finished_at"] = snap.StartedAt, finished
	case "sector":
		seen := map[string]bool{}
		all := []FlowSectorRow{}
		positive := 0
		expected := -1
		for _, b := range batches {
			var p FlowSectorPayload
			if err := json.Unmarshal([]byte(b.Payload), &p); err != nil {
				return "", errors.New("payload_invalid")
			}
			if p.ExpectedTotal < 1 || p.ExpectedTotal > 2000 || len(p.Sectors) == 0 {
				return "", errors.New("payload_invalid")
			}
			if expected < 0 {
				expected = p.ExpectedTotal
			} else if p.ExpectedTotal != expected {
				return "", errors.New("payload_invalid")
			}
			for _, row := range p.Sectors {
				if !validFlowBKSectorCode(row.Code) || strings.TrimSpace(row.Name) == "" ||
					utf8.RuneCountInString(row.Name) > 64 || seen[row.Code] ||
					!finite(row.ChangePct) || row.LimitupCnt < 0 || row.VolumeRank < 0 ||
					!finite(row.Amount) || row.Amount < 0 || !finite(row.NetInflow) ||
					!finite(row.Turnover) || row.Turnover < 0 || !finite(row.FlowPctBps) {
					return "", errors.New("payload_invalid")
				}
				seen[row.Code] = true
				if row.Turnover > 0 {
					positive++
				}
				all = append(all, row)
			}
		}
		if len(all) != expected || positive < 20 {
			return "", errors.New("payload_invalid")
		}
		for _, row := range all {
			if _, err := tx.Exec(`INSERT OR REPLACE INTO flow_sector_snapshot
				(collector_id,snapshot_id,trade_date,phase,code,name,change_pct,limitup_cnt,volume_rank,amount,net_inflow,turnover,flow_pct_bps)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, collectorID, env.SnapshotID, env.TradeDate, env.Phase,
				row.Code, row.Name, row.ChangePct, row.LimitupCnt, row.VolumeRank, row.Amount,
				row.NetInflow, row.Turnover, row.FlowPctBps); err != nil {
				return "", err
			}
		}
		stats["expected_total"], stats["turnover_positive"] = expected, positive
		stats["started_at"], stats["finished_at"] = snap.StartedAt, finished
	case "stock":
		if env.Phase != "final" || env.Progress == nil || !ValidateFlowProgress(*env.Progress) {
			return "", errors.New("payload_invalid")
		}
		seen := map[string]bool{}
		rowsOut := []StockFlowRow{}
		fetchedAt := cntime.Now().Format("2006-01-02 15:04:05")
		for _, b := range batches {
			var p FlowStockPayload
			if err := json.Unmarshal([]byte(b.Payload), &p); err != nil {
				return "", errors.New("payload_invalid")
			}
			for _, row := range p.Rows {
				if !validFlowStockCode(row.TsCode) || row.TradeDate != env.TradeDate || seen[row.TsCode] ||
					!finite(row.MainNet) || !finite(row.SmallNet) || !finite(row.MediumNet) ||
					!finite(row.LargeNet) || !finite(row.SuperLargeNet) ||
					(row.MainPct != nil && !finite(*row.MainPct)) ||
					(row.Amount != nil && (!finite(*row.Amount) || *row.Amount < 0)) {
					return "", errors.New("payload_invalid")
				}
				seen[row.TsCode] = true
				rowsOut = append(rowsOut, StockFlowRow{
					TsCode: row.TsCode, TradeDate: env.TradeDate, MainNet: row.MainNet, HasMainNet: true,
					MainPct: derefFloat(row.MainPct), HasMainPct: row.MainPct != nil,
					Amount: derefFloat(row.Amount), HasAmount: row.Amount != nil,
					SmallNet: row.SmallNet, MediumNet: row.MediumNet, LargeNet: row.LargeNet,
					SuperLargeNet: row.SuperLargeNet, Source: "eastmoney_fflow_relay_live",
					FetchedAt: fetchedAt,
				})
			}
		}
		written, err := d.upsertStockMoneyFlowTx(tx, rowsOut)
		if err != nil {
			return "", err
		}
		codesOK := len(seen)
		if codesOK+env.Progress.CodesNoData+env.Progress.CodesError > env.Progress.CodesTotal {
			return "", errors.New("payload_invalid")
		}
		cov := float64(codesOK) / float64(env.Progress.CodesTotal) * 100
		if cov < 0 {
			cov = 0
		}
		if cov > 100 {
			cov = 100
		}
		stats["progress"] = env.Progress
		stats["codes_ok"], stats["rows_written"], stats["coverage_pct"] = codesOK, written, cov
		stats["started_at"], stats["finished_at"] = snap.StartedAt, finished
	default:
		return "", errors.New("payload_invalid")
	}
	statBytes, err := json.Marshal(stats)
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(`UPDATE flow_snapshot SET status='complete',complete_at=?,stats_json=? WHERE collector_id=? AND snapshot_id=?`,
		finished, string(statBytes), collectorID, env.SnapshotID)
	return string(statBytes), err
}

func derefFloat(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

var (
	flowBKSectorCodeRE = regexp.MustCompile(`^BK\d{2,6}$`)
	flowStockCodeRE    = regexp.MustCompile(`^\d{6}\.(SH|SZ)$`)
)

func validFlowBKSectorCode(code string) bool { return flowBKSectorCodeRE.MatchString(code) }
func validFlowStockCode(code string) bool    { return flowStockCodeRE.MatchString(code) }

// ValidateFlowProgress 校验采集端累计 progress 六键值域（服务端与存储完成事务同源）。
func ValidateFlowProgress(p FlowIngestProgress) bool {
	if p.CodesTotal <= 0 || p.CodesNoData < 0 || p.CodesError < 0 || p.SkippedBSE < 0 {
		return false
	}
	if p.CodesNoData+p.CodesError > p.CodesTotal {
		return false
	}
	if !finite(p.ElapsedSec) || p.ElapsedSec < 0 {
		return false
	}
	if utf8.RuneCountInString(p.AbortedReason) > 200 {
		return false
	}
	return true
}

// GetCompleteFlowMarketSnapshot 当日 complete 大盘快照：final 优先，intraday 限 3 分钟。
func (d *DB) GetCompleteFlowMarketSnapshot(day string, now time.Time) (FlowMarketSnapshot, bool) {
	if err := d.ensureFlowIngestSchema(); err != nil {
		return FlowMarketSnapshot{}, false
	}
	rows, err := d.db.Query(`SELECT s.collector_id,s.snapshot_id,s.trade_date,s.phase,s.complete_at,
		m.flow_date,m.main_net,m.main_pct,m.small_net,m.medium_net,m.large_net,m.super_large_net,m.source
		FROM flow_snapshot s JOIN flow_market_snapshot m
		  ON m.collector_id=s.collector_id AND m.snapshot_id=s.snapshot_id
		WHERE s.trade_date=? AND s.kind='market' AND s.status='complete'
		ORDER BY s.complete_at DESC`, day)
	if err != nil {
		return FlowMarketSnapshot{}, false
	}
	defer rows.Close()
	var fallback FlowMarketSnapshot
	for rows.Next() {
		var s FlowSnapshot
		var m FlowMarketSnapshot
		if err := rows.Scan(&s.CollectorID, &s.SnapshotID, &s.TradeDate, &s.Phase, &s.CompleteAt,
			&m.FlowDate, &m.MainNet, &m.MainPct, &m.SmallNet, &m.MediumNet, &m.LargeNet,
			&m.SuperLargeNet, &m.Source); err != nil {
			return FlowMarketSnapshot{}, false
		}
		m.CollectorID, m.SnapshotID, m.TradeDate, m.Phase, m.CompleteAt =
			s.CollectorID, s.SnapshotID, s.TradeDate, s.Phase, s.CompleteAt
		if s.Phase == "final" {
			return m, true
		}
		if fallback.CollectorID == "" {
			fallback = m
		}
	}
	if err := rows.Err(); err != nil {
		return FlowMarketSnapshot{}, false
	}
	if fallback.CollectorID == "" {
		return FlowMarketSnapshot{}, false
	}
	completed, err := time.Parse(time.RFC3339, fallback.CompleteAt)
	if err != nil {
		return FlowMarketSnapshot{}, false
	}
	age := now.Sub(completed)
	if age < 0 || age > 3*time.Minute {
		return FlowMarketSnapshot{}, false
	}
	return fallback, true
}

// GetCompleteFlowSectorSnapshot 当日 complete 板块快照：行数/expected_total/非空/无重复/非 NaN 全检。
func (d *DB) GetCompleteFlowSectorSnapshot(day string, now time.Time) ([]FlowSectorSnapshotForRead, bool) {
	if err := d.ensureFlowIngestSchema(); err != nil {
		return nil, false
	}
	rows, err := d.db.Query(`SELECT collector_id,snapshot_id,complete_at,phase,stats_json FROM flow_snapshot
		WHERE trade_date=? AND kind='sector' AND status='complete' ORDER BY complete_at DESC`, day)
	if err != nil {
		return nil, false
	}
	defer rows.Close()
	type cand struct {
		cid, sid, completeAt, phase, stats string
	}
	cands := []cand{}
	for rows.Next() {
		var cid, sid, cat, phase, stats string
		if err := rows.Scan(&cid, &sid, &cat, &phase, &stats); err != nil {
			return nil, false
		}
		cands = append(cands, cand{cid, sid, cat, phase, stats})
	}
	if err := rows.Err(); err != nil {
		return nil, false
	}
	for _, c := range cands {
		var meta struct {
			ExpectedTotal int `json:"expected_total"`
		}
		if json.Unmarshal([]byte(c.stats), &meta) != nil || meta.ExpectedTotal < 1 {
			continue
		}
		expected := meta.ExpectedTotal
		r, err := d.db.Query(`SELECT collector_id,snapshot_id,trade_date,phase,code,name,change_pct,limitup_cnt,volume_rank,amount,net_inflow,turnover,flow_pct_bps
			FROM flow_sector_snapshot WHERE collector_id=? AND snapshot_id=? ORDER BY code`, c.cid, c.sid)
		if err != nil {
			continue
		}
		out := []FlowSectorSnapshotForRead{}
		seen := map[string]bool{}
		ok := true
		for r.Next() {
			var row FlowSectorSnapshotForRead
			if err := r.Scan(&row.CollectorID, &row.SnapshotID, &row.TradeDate, &row.Phase, &row.Code,
				&row.Name, &row.ChangePct, &row.LimitupCnt, &row.VolumeRank, &row.Amount,
				&row.NetInflow, &row.Turnover, &row.FlowPctBps); err != nil {
				ok = false
				break
			}
			if row.TradeDate != day || row.Code == "" || row.Name == "" || seen[row.Code] ||
				!finite(row.ChangePct) || !finite(row.Amount) || !finite(row.NetInflow) ||
				!finite(row.Turnover) || !finite(row.FlowPctBps) {
				ok = false
				break
			}
			seen[row.Code] = true
			row.CompleteAt = c.completeAt
			out = append(out, row)
		}
		if r.Err() != nil {
			ok = false
		}
		r.Close()
		if ok && len(out) == expected && len(out) > 0 {
			if c.phase == "final" {
				return out, true
			}
			completed, err := time.Parse(time.RFC3339, c.completeAt)
			if err != nil {
				continue
			}
			age := now.Sub(completed)
			if age < 0 || age > 3*time.Minute {
				continue
			}
			return out, true
		}
	}
	return nil, false
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// LastCompleteStockFlowSnapshot 最近一笔完成的 stock/final 快照（marker 对账用）。
func (d *DB) LastCompleteStockFlowSnapshot() (FlowSnapshot, bool) {
	if err := d.ensureFlowIngestSchema(); err != nil {
		return FlowSnapshot{}, false
	}
	var s FlowSnapshot
	err := d.db.QueryRow(`SELECT collector_id,snapshot_id,kind,phase,trade_date,status,last_seq,batch_count,started_at,complete_at,stats_json
		FROM flow_snapshot WHERE kind='stock' AND phase='final' AND status='complete'
		ORDER BY trade_date DESC,complete_at DESC LIMIT 1`).Scan(
		&s.CollectorID, &s.SnapshotID, &s.Kind, &s.Phase, &s.TradeDate, &s.Status,
		&s.LastSeq, &s.BatchCount, &s.StartedAt, &s.CompleteAt, &s.StatsJSON)
	if err != nil {
		return FlowSnapshot{}, false
	}
	return s, true
}

// WriteMoneyflowRunMarker 原子写 moneyflow_run.json（tmp+fsync+rename+目录 fsync）。
func WriteMoneyflowRunMarker(dir string, m MoneyflowRunMarker) error {
	path := filepath.Join(dir, "moneyflow_run.json")
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err = enc.Encode(m); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	if dh, e := os.Open(dir); e == nil {
		_ = dh.Sync()
		dh.Close()
	}
	return nil
}

// MarkerFromFlowSnapshot 从完成态 stats_json 还原 marker（UTC→北京时间 RFC3339）。
func MarkerFromFlowSnapshot(s FlowSnapshot) (MoneyflowRunMarker, error) {
	var stats struct {
		Progress    FlowIngestProgress `json:"progress"`
		CodesOK     int                `json:"codes_ok"`
		RowsWritten int                `json:"rows_written"`
		CoveragePct float64            `json:"coverage_pct"`
		StartedAt   string             `json:"started_at"`
		FinishedAt  string             `json:"finished_at"`
	}
	if err := json.Unmarshal([]byte(s.StatsJSON), &stats); err != nil {
		return MoneyflowRunMarker{}, err
	}
	toCN := func(raw string) string {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return raw
		}
		return t.In(cntime.Loc).Format(time.RFC3339)
	}
	m := MoneyflowRunMarker{
		Day: s.TradeDate, Mode: "append", CodesTotal: stats.Progress.CodesTotal,
		CodesOK: stats.CodesOK, CodesNoData: stats.Progress.CodesNoData,
		CodesError: stats.Progress.CodesError, SkippedBSE: stats.Progress.SkippedBSE,
		RowsWritten: stats.RowsWritten, CoveragePct: stats.CoveragePct,
		ElapsedSec: stats.Progress.ElapsedSec, StartedAt: toCN(stats.StartedAt),
		FinishedAt: toCN(stats.FinishedAt),
	}
	switch {
	case m.CodesOK == 0:
		m.Status = "failed"
	case m.CodesOK > 0 && (m.CodesError > 0 || m.CoveragePct < 80 || stats.Progress.AbortedReason != ""):
		m.Status = "partial"
	default:
		m.Status = "ok"
	}
	m.Note = "flow-ingest"
	if stats.Progress.AbortedReason != "" {
		reason := []rune(stats.Progress.AbortedReason)
		if len(reason) > 200 {
			reason = reason[:200]
		}
		m.Note += ":" + string(reason)
	}
	return m, nil
}

// ReconcileFlowMarker 启动对账：只补缺失/落后/不一致的同日 marker，绝不覆盖更新日。
func (d *DB) ReconcileFlowMarker(dir string) error {
	s, ok := d.LastCompleteStockFlowSnapshot()
	if !ok {
		return nil
	}
	want, err := MarkerFromFlowSnapshot(s)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "moneyflow_run.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return WriteMoneyflowRunMarker(dir, want)
	}
	var cur MoneyflowRunMarker
	if json.Unmarshal(raw, &cur) != nil {
		return WriteMoneyflowRunMarker(dir, want)
	}
	if cur.Day > want.Day {
		return nil
	}
	if cur.Day < want.Day || cur.CodesOK != want.CodesOK || cur.RowsWritten != want.RowsWritten ||
		cur.CoveragePct != want.CoveragePct || cur.Status != want.Status {
		return WriteMoneyflowRunMarker(dir, want)
	}
	return nil
}

// SortFlowCodes 研究库股票池归一：排序去重，只留 .SH/.SZ（排除北交所）。
func SortFlowCodes(codes []string) []string {
	set := map[string]bool{}
	for _, raw := range codes {
		c := strings.TrimSpace(raw)
		if !strings.HasSuffix(c, ".SH") && !strings.HasSuffix(c, ".SZ") {
			continue
		}
		set[c] = true
	}
	out := make([]string, 0, len(set))
	for c := range set {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}
