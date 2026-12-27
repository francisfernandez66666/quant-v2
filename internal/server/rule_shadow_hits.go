// rule_shadow_hits.go — §RULE-SHADOW-HITS-CLOUD（2026-12-27）观测落盘腿。
//
// 盒端上行 rule_shadow_hits 事件把策略日志的 RULE_SHADOW_HITS v=1 聚合行写到
// 账号目录的独立观测文件 rule_shadow_hits.json。纯观测：不落账、不下单、
// 不改风控、不推 SSE；归属只按盒子 key，回报体 user_id 一律不信。
package server

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/cntime"
)

const (
	ruleShadowHitsMaxBytes = 2048
	ruleShadowHitsMaxRules = 16
	ruleShadowHitsMaxCodes = 6
	ruleShadowHitsMaxCount = 1000000000
	ruleShadowHitsMarker   = "RULE_SHADOW_HITS v=1 "
	ruleShadowHitsSafeFmt  = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.:-"
	ruleShadowHitsCodeFmt  = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.-"
)

type ruleShadowHitRule struct {
	Kind   string `json:"kind"`
	RuleID string `json:"rule_id"`
	N      int    `json:"n"`
}

type ruleShadowHitsRecord struct {
	Day             string              `json:"day"`
	At              string              `json:"at"`
	ReceivedAt      string              `json:"received_at"`
	StrategyVersion string              `json:"strategy_version"`
	Snapshot        string              `json:"snapshot"`
	N               int                 `json:"n"`
	Codes           []string            `json:"codes"`
	Rules           []ruleShadowHitRule `json:"rules"`
	More            int                 `json:"more,omitempty"`
}

// ruleShadowHitsLocks 按 uid 串行化同一账号的原子写，避免并发走出半文件。
var ruleShadowHitsLocks sync.Map

func shadowCharsAllowed(s, allowed string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !strings.ContainsRune(allowed, r) {
			return false
		}
	}
	return true
}

func parseShadowPositive(s string) (int, bool) {
	if s == "" || len(s) > 10 || !allDigits(s) {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 || n > ruleShadowHitsMaxCount {
		return 0, false
	}
	return n, true
}

func parseShadowNonNeg(s string) (int, bool) {
	if s == "" || len(s) > 10 || !allDigits(s) {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || n > ruleShadowHitsMaxCount {
		return 0, false
	}
	return n, true
}

// parseRuleShadowHitsLine 严格解析策略侧聚合行，返回记录与丢弃原因（空=合法）。
// 固定字段顺序：v=1 day at n codes k [kind|rule_id|n]... [more=N]。
func parseRuleShadowHitsLine(snap string) (ruleShadowHitsRecord, string) {
	var rec ruleShadowHitsRecord
	if snap == "" {
		return rec, "invalid_line"
	}
	if len(snap) > ruleShadowHitsMaxBytes {
		return rec, "too_large"
	}
	for _, r := range snap {
		if r < 0x20 || r > 0x7e {
			return rec, "invalid_ascii"
		}
	}
	if !strings.HasPrefix(snap, ruleShadowHitsMarker) {
		return rec, "invalid_prefix"
	}
	tokens := strings.Split(snap, " ")
	if len(tokens) < 7 {
		return rec, "invalid_line"
	}
	if !strings.HasPrefix(tokens[2], "day=") ||
		!strings.HasPrefix(tokens[3], "at=") ||
		!strings.HasPrefix(tokens[4], "n=") ||
		!strings.HasPrefix(tokens[5], "codes=") ||
		!strings.HasPrefix(tokens[6], "k=") {
		return rec, "invalid_line"
	}
	day := strings.TrimPrefix(tokens[2], "day=")
	if len(day) != 8 || !allDigits(day) {
		return rec, "invalid_day"
	}
	at := strings.TrimPrefix(tokens[3], "at=")
	if at == "" || len(at) > 12 || !allDigits(at) {
		return rec, "invalid_line"
	}
	total, ok := parseShadowPositive(strings.TrimPrefix(tokens[4], "n="))
	if !ok {
		return rec, "bad_count"
	}
	codes := []string{}
	codesStr := strings.TrimPrefix(tokens[5], "codes=")
	if codesStr != "-" {
		parts := strings.Split(codesStr, ",")
		if len(parts) == 0 || len(parts) > ruleShadowHitsMaxCodes {
			return rec, "invalid_line"
		}
		seen := map[string]bool{}
		for _, p := range parts {
			if !shadowCharsAllowed(p, ruleShadowHitsCodeFmt) || seen[p] {
				return rec, "invalid_line"
			}
			seen[p] = true
			codes = append(codes, p)
		}
	}
	kStr := strings.TrimPrefix(tokens[6], "k=")
	if kStr == "" || len(kStr) > 2 || !allDigits(kStr) {
		return rec, "bad_count"
	}
	k, err := strconv.Atoi(kStr)
	if err != nil || k < 0 || k > ruleShadowHitsMaxRules {
		return rec, "bad_count"
	}
	rest := tokens[7:]
	if len(rest) != k && len(rest) != k+1 {
		return rec, "bad_count"
	}
	rules := make([]ruleShadowHitRule, 0, k)
	for i := 0; i < k; i++ {
		parts := strings.Split(rest[i], "|")
		if len(parts) != 3 {
			return rec, "invalid_line"
		}
		kind, ruleID, nStr := parts[0], parts[1], parts[2]
		if !shadowCharsAllowed(kind, ruleShadowHitsSafeFmt) ||
			!shadowCharsAllowed(ruleID, ruleShadowHitsSafeFmt) {
			return rec, "invalid_line"
		}
		n, ok := parseShadowPositive(nStr)
		if !ok {
			return rec, "bad_count"
		}
		rules = append(rules, ruleShadowHitRule{Kind: kind, RuleID: ruleID, N: n})
	}
	more := 0
	if len(rest) == k+1 {
		tail := rest[k]
		if !strings.HasPrefix(tail, "more=") {
			return rec, "invalid_line"
		}
		m, ok := parseShadowNonNeg(strings.TrimPrefix(tail, "more="))
		if !ok {
			return rec, "invalid_line"
		}
		more = m
	}
	rec = ruleShadowHitsRecord{
		Day:      day,
		At:       at,
		Snapshot: snap,
		N:        total,
		Codes:    codes,
		Rules:    rules,
		More:     more,
	}
	return rec, ""
}

// saveRuleShadowHits 校验并原子落盘。返回 (saved, reason, err)：
// reason 为格式/跨日/单调丢弃时返回 200 discarded；err 对应 500。
func saveRuleShadowHits(cacheDir, uid string, ev qmtReportEvent, now time.Time) (bool, string, error) {
	if now.IsZero() {
		now = cntime.Now()
	}
	day := strings.TrimSpace(ev.Day)
	if len(day) != 8 || !allDigits(day) {
		return false, "invalid_day", nil
	}
	snap := ev.Snapshot
	if snap == "" {
		return false, "invalid_line", nil
	}
	if len(snap) > ruleShadowHitsMaxBytes {
		return false, "too_large", nil
	}
	rec, reason := parseRuleShadowHitsLine(snap)
	if reason != "" {
		return false, reason, nil
	}
	if rec.Day != day {
		return false, "invalid_day", nil
	}
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(ev.At))
	if err != nil {
		return false, "invalid_line", nil
	}
	today := now.In(cntime.Loc).Format("20060102")
	if day != today {
		return false, "day_mismatch", nil
	}
	path := filepath.Join(cacheDir, "accounts", uid, "rule_shadow_hits.json")
	lock, _ := ruleShadowHitsLocks.LoadOrStore(uid, &sync.Mutex{})
	mu := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	if old, e := readRuleShadowHitsFile(path); e == nil && old != nil && old.Day == day {
		if oldAt, pe := time.Parse(time.RFC3339, old.At); pe == nil && !at.After(oldAt) {
			return false, "stale_at", nil
		}
	}
	rec.At = strings.TrimSpace(ev.At)
	rec.ReceivedAt = now.In(cntime.Loc).Format(time.RFC3339)
	rec.StrategyVersion = strings.TrimSpace(ev.StrategyVersion)
	body, err := json.MarshalIndent(rec, "", " ")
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
	if _, err := f.Write(append(body, '\n')); err != nil {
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
	log.Printf("RULE_SHADOW_HITS uid=%s day=%s at=%s n=%d rules=%d len=%d",
		uid, day, rec.At, rec.N, len(rec.Rules), len(snap))
	return true, "", nil
}

func readRuleShadowHitsFile(path string) (*ruleShadowHitsRecord, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc ruleShadowHitsRecord
	if err := json.Unmarshal(raw, &doc); err != nil {
		log.Printf("[server] rule_shadow_hits old file unreadable, overwrite: %v", err)
		return nil, err
	}
	return &doc, nil
}

func readRuleShadowHits(cacheDir, uid string) (*ruleShadowHitsRecord, error) {
	return readRuleShadowHitsFile(filepath.Join(cacheDir, "accounts", uid, "rule_shadow_hits.json"))
}
