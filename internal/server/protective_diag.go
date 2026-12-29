// protective_diag.go — §PROTECTIVE-DIAG-UPLINK（2026-12-29）保护诊断日志云端落盘腿。
//
// 盒端策略日志的 PROTECTIVE_COST / PROTECTIVE_WATERLINE / PROTECTIVE_FRESH_CHECK
// 三类固定 ASCII 行由 report_uplink.py 聚合为 protective_diag 事件，经既有
// POST /api/qmt/report 上行。云端只把聚合结果落到账号目录的独立观测文件
// protective_diag.json，并经 GET /api/qmt/state 的 protective_diag 纯增量下发。
// 纯观测：不落账、不下单、不改风控、不推 SSE；归属只按盒子 key，回报体 user_id 一律不信。
package server

import (
	"encoding/json"
	"errors"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/cntime"
)

const (
	// 保护诊断事件字节/行数/计数上界：与盒端 PROTECTIVE_DIAG_MAX_BYTES / MAX_ROWS 同口径。
	protectiveDiagMaxBytes  = 8192
	protectiveDiagMaxRows   = 32
	protectiveDiagMaxCount  = 1000000000
	protectiveDiagMaxStrLen = 64
	// 行内字符串允许的安全字符集（与盒端 safe_re 对齐，拒绝控制字符与非 ASCII）。
	protectiveDiagSafeFmt = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.:+-%"
)

// protectiveDiagAllowedCounts 计数桶白名单：cost/waterline/fresh_check/veto 四键。
var protectiveDiagAllowedCounts = map[string]bool{
	"cost": true, "waterline": true, "fresh_check": true, "veto": true,
}

// protectiveDiagAllowedKinds 诊断行类型白名单：对应三类策略日志行。
var protectiveDiagAllowedKinds = map[string]bool{
	"cost": true, "waterline": true, "fresh": true,
}

// protectiveDiagRow 一条诊断行。cost/line/last/fresh 兼容数字或 "-" 字符串
// （盒端缺失价格写 "-"），用 any 保留 JSON 往返回读稳定。
type protectiveDiagRow struct {
	K      string `json:"k"`
	Sym    string `json:"sym"`
	Leg    string `json:"leg"`
	Src    string `json:"src"`
	Cost   any    `json:"cost"`
	Line   any    `json:"line"`
	Last   any    `json:"last"`
	Fresh  any    `json:"fresh"`
	Result string `json:"result"`
	Reason string `json:"reason"`
	At     string `json:"at"`
}

// protectiveDiagRecord 落盘/读口记录。事件、落盘文件、/api/qmt/state 读口与前端
// 统一用 protective_rows 键（绝不复用既有事件信封的 rows 键）。
type protectiveDiagRecord struct {
	Day            string              `json:"day"`
	At             string              `json:"at"`
	ReceivedAt     string              `json:"received_at"`
	Version        int                 `json:"version"`
	Counts         map[string]int      `json:"counts"`
	ProtectiveRows []protectiveDiagRow `json:"protective_rows"`
	More           int                 `json:"more"`
	Dropped        int                 `json:"dropped"`
}

// protectiveDiagLocks 按 uid 串行化同一账号的原子写，避免并发走出半文件。
var protectiveDiagLocks sync.Map

// protectiveDiagASCII 校验纯可打印 ASCII（拒绝控制字符与非 ASCII 字节）。
func protectiveDiagASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// protectiveDiagSafeString 校验行内字符串：长度有界、纯 ASCII、只含白名单字符。
func protectiveDiagSafeString(s string) bool {
	if len(s) == 0 || len(s) > protectiveDiagMaxStrLen {
		return false
	}
	if !protectiveDiagASCII(s) {
		return false
	}
	return shadowCharsAllowed(s, protectiveDiagSafeFmt)
}

// protectiveDiagValueOK 校验数值字段：接受有限数字或 "-" 字符串，其余一律拒绝。
func protectiveDiagValueOK(v any) bool {
	switch x := v.(type) {
	case string:
		return x == "-"
	case float64:
		return !math.IsNaN(x) && !math.IsInf(x, 0)
	case float32:
		f := float64(x)
		return !math.IsNaN(f) && !math.IsInf(f, 0)
	case int, int64:
		return true
	case json.Number:
		_, err := x.Float64()
		return err == nil
	default:
		return false
	}
}

// validateProtectiveDiagRow 校验单行诊断：k 三值白名单 + 字符串安全 + 数值兼容。
// 返回空串表示合法，否则返回丢弃原因。
func validateProtectiveDiagRow(r protectiveDiagRow) string {
	if !protectiveDiagAllowedKinds[r.K] {
		return "invalid_row"
	}
	for _, s := range []string{r.Sym, r.Leg, r.Src, r.Result, r.Reason, r.At} {
		if !protectiveDiagASCII(s) {
			return "invalid_ascii"
		}
		if !protectiveDiagSafeString(s) {
			return "invalid_row"
		}
	}
	for _, v := range []any{r.Cost, r.Line, r.Last, r.Fresh} {
		if s, ok := v.(string); ok && s != "-" && !protectiveDiagASCII(s) {
			return "invalid_ascii"
		}
		if !protectiveDiagValueOK(v) {
			return "invalid_row"
		}
	}
	return ""
}

// saveProtectiveDiag 校验并原子落盘。返回 (saved, reason, err)：
// reason 为格式/跨日/单调丢弃时返回 200 discarded；err 对应 500。
func saveProtectiveDiag(cacheDir, uid string, ev qmtReportEvent, now time.Time) (bool, string, error) {
	if now.IsZero() {
		now = cntime.Now()
	}
	day := strings.TrimSpace(ev.Day)
	if len(day) != 8 || !allDigits(day) {
		return false, "invalid_day", nil
	}
	if ev.Version != 1 {
		return false, "invalid_version", nil
	}
	today := now.In(cntime.Loc).Format("20060102")
	if day != today { // Day != today：北京日不符按 200 discarded 丢弃，避免重试风暴
		return false, "day_mismatch", nil
	}
	atText := strings.TrimSpace(ev.At)
	at, err := time.Parse(time.RFC3339, atText)
	if err != nil {
		return false, "invalid_at", nil
	}
	// 计数桶白名单 + 上界校验：未知键、负数、超 1e9 一律丢弃。
	if len(ev.Counts) > len(protectiveDiagAllowedCounts) {
		return false, "bad_count", nil
	}
	counts := make(map[string]int, len(ev.Counts))
	for k, v := range ev.Counts {
		if !protectiveDiagAllowedCounts[k] || v < 0 || v > protectiveDiagMaxCount {
			return false, "bad_count", nil
		}
		counts[k] = v
	}
	if ev.More < 0 || ev.More > protectiveDiagMaxCount || ev.Dropped < 0 || ev.Dropped > protectiveDiagMaxCount {
		return false, "bad_count", nil
	}
	if len(ev.ProtectiveRows) > protectiveDiagMaxRows {
		return false, "too_many_rows", nil
	}
	rows := make([]protectiveDiagRow, 0, len(ev.ProtectiveRows))
	for _, r := range ev.ProtectiveRows {
		if reason := validateProtectiveDiagRow(r); reason != "" {
			return false, reason, nil
		}
		rows = append(rows, r)
	}
	rec := protectiveDiagRecord{
		Day:            day,
		At:             atText,
		ReceivedAt:     now.In(cntime.Loc).Format(time.RFC3339),
		Version:        ev.Version,
		Counts:         counts,
		ProtectiveRows: rows,
		More:           ev.More,
		Dropped:        ev.Dropped,
	}
	body, err := json.Marshal(rec)
	if err != nil {
		return false, "", err
	}
	if len(body) > protectiveDiagMaxBytes {
		return false, "too_large", nil
	}
	path := filepath.Join(cacheDir, "accounts", uid, "protective_diag.json")
	lock, _ := protectiveDiagLocks.LoadOrStore(uid, &sync.Mutex{})
	mu := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	// 同日内只接受更晚的 at：同秒重复或回退一律 stale_at，防乱序覆盖。
	if old, e := readProtectiveDiagFile(path); e == nil && old != nil && old.Day == day {
		if oldAt, pe := time.Parse(time.RFC3339, old.At); pe == nil && !at.After(oldAt) {
			return false, "stale_at", nil
		}
	}
	indented, err := json.MarshalIndent(rec, "", " ")
	if err != nil {
		return false, "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return false, "", err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return false, "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(append(indented, '\n')); err != nil {
		f.Close()
		return false, "", err
	}
	if err := f.Close(); err != nil {
		return false, "", err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return false, "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		return false, "", err
	}
	cleanup = false
	log.Printf("PROTECTIVE_DIAG uid=%s day=%s at=%s protective_rows=%d dropped=%d",
		uid, day, rec.At, len(rec.ProtectiveRows), rec.Dropped)
	return true, "", nil
}

// readProtectiveDiagFile 读取单个落盘文件；缺失/坏 JSON 返回错误（调用方按无旧文件处理）。
func readProtectiveDiagFile(path string) (*protectiveDiagRecord, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc protectiveDiagRecord
	if err := json.Unmarshal(raw, &doc); err != nil {
		log.Printf("[server] protective_diag file unreadable: %v", err)
		return nil, err
	}
	return &doc, nil
}

// readProtectiveDiag 观测读口：缺失/坏 JSON 一律返回 error，由 Server 读口折成 nil。
func readProtectiveDiag(cacheDir, uid string) (*protectiveDiagRecord, error) {
	if cacheDir == "" || uid == "" || filepath.Base(uid) != uid {
		return nil, errors.New("protective_diag account dir unavailable")
	}
	return readProtectiveDiagFile(filepath.Join(cacheDir, "accounts", uid, "protective_diag.json"))
}

// readProtectiveDiag 服务端读面包装：读不到/坏文件折 nil 只留日志，绝不 500。
func (s *Server) readProtectiveDiag(uid string) *protectiveDiagRecord {
	if s == nil || s.cacheDir == "" || strings.TrimSpace(uid) == "" || filepath.Base(uid) != uid {
		return nil
	}
	rec, err := readProtectiveDiag(s.cacheDir, uid)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("[server] protective_diag readout unavailable uid=%s: %v", uid, err)
		}
		return nil
	}
	return rec
}
