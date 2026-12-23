// cmd/export_account_risk —— 单账号账户风险读数白名单导出（§MARKET-SCALE-ACCOUNT-CAP 2026-12-23）。
//
// 只读 live.db，逐账号输出固定白名单 JSON（≤4 KiB）：权益回撤、回撤窗内最新权益、回看窗止损
// 次数、止损偏移/基准止损（供盒端独立计算 account_scale 与 riskBudgetCap）。绝不导出日权益
// 数组、manual_flows 明细、账号配置或凭据。输出走同目录临时文件 + rename 原子写，失败不留
// 半成品。日期/时刻统一 UTC+8（cntime），不依赖宿主机时区。
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// maxAccountRiskBytes 导出 JSON 硬上限（方案 §3.5.4）。
const maxAccountRiskBytes = 4096

// AccountRiskDoc 是 account_risk 的固定字段白名单（多余字段一律不输出）。
type AccountRiskDoc struct {
	SchemaVersion     int     `json:"schema_version"`
	UserID            string  `json:"user_id"`
	Day               string  `json:"day"`
	GeneratedAt       string  `json:"generated_at"`
	AsOf              string  `json:"asof"`
	AsOfAgeSec        float64 `json:"asof_age_sec"`
	Equity            float64 `json:"equity"`
	EquityDrawdown    float64 `json:"equity_drawdown"`
	WindowStopLosses  int     `json:"window_stop_losses"`
	StopLossOffsetPct float64 `json:"stop_loss_offset_pct"`
	BaseStopLossPct   float64 `json:"base_stop_loss_pct"`
	OK                bool    `json:"ok"`
	Reason            string  `json:"reason"`
}

var accountRiskAllowedKeys = map[string]bool{
	"schema_version": true, "user_id": true, "day": true, "generated_at": true,
	"asof": true, "asof_age_sec": true, "equity": true, "equity_drawdown": true,
	"window_stop_losses": true, "stop_loss_offset_pct": true, "base_stop_loss_pct": true,
	"ok": true, "reason": true,
}

// Options 导出参数（可测试注入）。
type Options struct {
	DBPath           string
	UserID           string
	Day              string
	Now              time.Time
	IndexChangePct   float64
	IndexTrendBroken bool
}

// validateDoc 输出前校验：字段名逐项白名单、账号/日与入参一致、数值有限。
func validateDoc(doc AccountRiskDoc, uid, day string) error {
	if doc.UserID != uid || doc.Day != day {
		return fmt.Errorf("doc identity mismatch: uid=%q day=%q", doc.UserID, doc.Day)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	for k := range m {
		if !accountRiskAllowedKeys[k] {
			return fmt.Errorf("non-whitelist field %q", k)
		}
	}
	if len(m) != len(accountRiskAllowedKeys) {
		return fmt.Errorf("field count mismatch: got=%d want=%d", len(m), len(accountRiskAllowedKeys))
	}
	for _, v := range []float64{doc.AsOfAgeSec, doc.Equity, doc.EquityDrawdown, doc.StopLossOffsetPct, doc.BaseStopLossPct} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return errors.New("non-finite numeric field")
		}
	}
	if len(raw) > maxAccountRiskBytes {
		return fmt.Errorf("export too large: %d > %d", len(raw), maxAccountRiskBytes)
	}
	return nil
}

// BuildAccountRisk 计算单账号导出读数（纯出口复用 store/config/combat_agent）。
func BuildAccountRisk(db *store.DB, opt Options) (AccountRiskDoc, error) {
	if db == nil {
		return AccountRiskDoc{}, errors.New("db is nil")
	}
	uid := strings.TrimSpace(opt.UserID)
	if uid == "" {
		return AccountRiskDoc{}, errors.New("uid is required")
	}
	day := strings.TrimSpace(opt.Day)
	if !store.ValidEquityDay(day) {
		return AccountRiskDoc{}, fmt.Errorf("invalid day %q (want UTC+8 YYYY-MM-DD)", opt.Day)
	}
	now := opt.Now
	if now.IsZero() {
		now = cntime.Now()
	}
	now = cntime.In(now)
	dayTime, err := time.ParseInLocation("2006-01-02", day, cntime.Loc)
	if err != nil {
		return AccountRiskDoc{}, fmt.Errorf("parse day %q: %w", day, err)
	}
	cfg := config.DefaultSizingConfig().WithDefaults()
	// 回撤窗：与引擎 accountSizingProbe 同口径（60 交易日折算自然日跨度）。
	compact := strings.ReplaceAll(day, "-", "")
	ddSpan := data.TradingDaySpan(compact, 60)
	if ddSpan < 1 {
		ddSpan = 60
	}
	ddSince := dayTime.AddDate(0, 0, -ddSpan).Format("2006-01-02")
	// 止损回看窗：账号级默认配置缺省（导出命令不读账号配置管理器），与默认一致。
	guardSpan := data.TradingDaySpan(compact, cfg.StoplossGuardWindowDays)
	if guardSpan < 1 {
		guardSpan = cfg.StoplossGuardWindowDays
	}
	slSince := dayTime.AddDate(0, 0, -guardSpan).Format("2006-01-02")

	doc := AccountRiskDoc{
		SchemaVersion: 1,
		UserID:        uid,
		Day:           day,
		GeneratedAt:   now.Format(time.RFC3339),
	}
	// 最新权益点（窗口内有效点；用于 equity/asof）。
	eq, eqDay, updatedAt, hasEq, err := db.LatestEquitySnapshot(uid, ddSince, day)
	if err != nil {
		return AccountRiskDoc{}, err
	}
	if hasEq {
		doc.Equity = eq
		asof := parseEquityAsOf(eqDay, updatedAt)
		doc.AsOf = asof.Format(time.RFC3339)
		age := now.Sub(asof).Seconds()
		if age < 0 {
			age = 0
		}
		doc.AsOfAgeSec = math.Round(age*1000) / 1000
	} else {
		doc.AsOf = now.Format(time.RFC3339)
		doc.AsOfAgeSec = 0
	}
	dd, got, err := db.EquityDrawdown(uid, ddSince, day)
	if err != nil {
		return AccountRiskDoc{}, err
	}
	sl, err := db.StopLossExitCount(uid, slSince, day)
	if err != nil {
		return AccountRiskDoc{}, err
	}
	doc.WindowStopLosses = sl
	doc.EquityDrawdown = dd
	// 止损偏移：与引擎同函数；大盘读数由调用方注入（缺省 NaN=不可得→偏移 0）。
	idxPct := opt.IndexChangePct
	if idxPct == 0 && !math.Signbit(idxPct) {
		// 0 视为"未注入"与 NaN 同义（指数 0% 不会触发偏移，结果等价）。
		idxPct = math.NaN()
	}
	offs := combat_agent.ComputeStopOffsets(combat_agent.StopOffsetInput{
		IndexChangePct:   idxPct,
		IndexTrendBroken: opt.IndexTrendBroken,
		StockChangePct:   math.NaN(),
	}, cfg)
	doc.StopLossOffsetPct = offs.SL
	doc.BaseStopLossPct = config.DefaultDisciplineConfig().StopLossPct
	if got && hasEq && doc.Equity > 0 {
		doc.OK = true
		doc.Reason = ""
	} else {
		doc.OK = false
		doc.Reason = "equity_unavailable"
		doc.EquityDrawdown = 0
		doc.Equity = 0
	}
	if err := validateDoc(doc, uid, day); err != nil {
		return AccountRiskDoc{}, err
	}
	return doc, nil
}

// parseEquityAsOf 把快照 updated_at（北京墙钟 "2006-01-02 15:04:05"）解析为北京时区时刻；
// 解析失败时用该日 00:00+08:00 兜底（保守视为更旧，供上层新鲜度裁决）。
func parseEquityAsOf(day, updatedAt string) time.Time {
	ua := strings.TrimSpace(updatedAt)
	for _, layout := range []string{"2006-01-02 15:04:05", time.RFC3339} {
		if t, err := time.ParseInLocation(layout, ua, cntime.Loc); err == nil {
			return cntime.In(t)
		}
	}
	if t, err := time.ParseInLocation("2006-01-02", day, cntime.Loc); err == nil {
		return cntime.In(t)
	}
	return cntime.Now()
}

// marshalDoc 序列化并做大小上限复检。
func marshalDoc(doc AccountRiskDoc) ([]byte, error) {
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	raw = append(raw, '\n')
	if len(raw) > maxAccountRiskBytes {
		return nil, fmt.Errorf("export too large: %d > %d", len(raw), maxAccountRiskBytes)
	}
	return raw, nil
}

// writeAtomic 同目录临时文件 + rename；任何失败清理临时文件，不留下半成品。
func writeAtomic(path string, raw []byte) error {
	if path == "" {
		_, err := os.Stdout.Write(raw)
		return err
	}
	dir := filepath.Dir(path)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// main 解析命令行参数，读取单账号账本并原子写出白名单账户风险 JSON。
func main() {
	var dbPath, uid, day, outPath, nowArg string
	var idxPct float64
	var trendBroken bool
	flag.StringVar(&dbPath, "db", "/var/lib/quant-trading-v2/live.db", "live ledger sqlite db path")
	flag.StringVar(&uid, "uid", "", "target account uid (single account)")
	flag.StringVar(&day, "day", "", "trading day YYYY-MM-DD (UTC+8; default Beijing today)")
	flag.StringVar(&outPath, "out", "", "output JSON path (temp+rename atomic; default stdout)")
	flag.StringVar(&nowArg, "now", "", "RFC3339 now injection (tests)")
	flag.Float64Var(&idxPct, "index-change-pct", math.NaN(), "market index change pct (optional)")
	flag.BoolVar(&trendBroken, "index-trend-broken", false, "market index trend broken (optional)")
	flag.Parse()
	if strings.TrimSpace(uid) == "" {
		fmt.Fprintln(os.Stderr, "export_account_risk: --uid is required")
		os.Exit(2)
	}
	if day == "" {
		day = cntime.DayOf(cntime.Now())
	}
	if !store.ValidEquityDay(day) {
		fmt.Fprintln(os.Stderr, "export_account_risk: --day must be YYYY-MM-DD")
		os.Exit(2)
	}
	now := cntime.Now()
	if strings.TrimSpace(nowArg) != "" {
		t, err := time.Parse(time.RFC3339, nowArg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "export_account_risk: bad --now: %v\n", err)
			os.Exit(2)
		}
		now = t
	}
	db, err := store.Open(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "export_account_risk: open db: %v\n", err)
		os.Exit(1)
	}
	doc, err := BuildAccountRisk(db, Options{
		DBPath: dbPath, UserID: uid, Day: day, Now: now,
		IndexChangePct: idxPct, IndexTrendBroken: trendBroken,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "export_account_risk: build: %v\n", err)
		os.Exit(1)
	}
	raw, err := marshalDoc(doc)
	if err != nil {
		fmt.Fprintf(os.Stderr, "export_account_risk: marshal: %v\n", err)
		os.Exit(1)
	}
	if err := writeAtomic(outPath, raw); err != nil {
		fmt.Fprintf(os.Stderr, "export_account_risk: write: %v\n", err)
		os.Exit(1)
	}
}

// sortedKeys 供测试/诊断稳定遍历白名单。
func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
