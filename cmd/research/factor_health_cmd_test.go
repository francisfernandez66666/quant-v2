// factor_health_cmd_test.go — §FACTOR-LIFECYCLE（2026-12-07）夜间包装的端到端用例。
//
// 覆盖方案 §7.4 的两条命令层断言：
//   - TestFactorHealthFromSignalDecisions 写 2 天 signal_decisions（strategy_key='fac_1'），
//     断言 evaluateFactorHealth 真的把行数聚合进 hist（锁数据源 A 生效，不是空跑）；
//   - TestFactorHealthMapsStrategyToFactor 战法条目没带 factors 时回落到 research_candidates.factors，
//     零信号 → 该因子判 stale（战法级→因子级映射）。
//
// English: end-to-end tests for the nightly factor-health wrapper (data-source route A + mapping).
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

// seedTradeCal 把最近 n 个自然日全部标成开市日（健康度只按自然日骨架判，口径与方案 §8 一致）。
// 之所以不放宽成"有空日"：TradeDates 只取 is_open=1，写入即代表可用骨架。
// English: marks the last n calendar days as open in trade_cal.
func seedTradeCal(t *testing.T, db *store.DB, n int) []string {
	t.Helper()
	now := cntime.Now()
	rows := make([]map[string]any, 0, n)
	dates := make([]string, 0, n)
	for i := n - 1; i >= 0; i-- {
		d := now.AddDate(0, 0, -i).Format("20060102")
		dates = append(dates, d)
		rows = append(rows, map[string]any{"cal_date": d, "is_open": 1})
	}
	if _, err := db.InsertRows("trade_cal", []string{"cal_date", "is_open"}, rows); err != nil {
		t.Fatalf("InsertRows trade_cal: %v", err)
	}
	return dates
}

// seedSignalDecisions 给指定 strategy_key 在指定交易日写一行 signal_decisions。
// English: writes one signal_decisions row for a given strategy key and day.
func seedSignalDecisions(t *testing.T, db *store.DB, day, key string) {
	t.Helper()
	row := map[string]any{
		"user_id": "", "day": day, "channel": "live", "signal_id": "sig_" + day,
		"code": "600000.SH", "strategy_key": key, "at": day + " 10:00:00",
		"stage": "evaluated", "qty": 100, "notional": 1000.0,
	}
	if _, err := db.InsertRows("signal_decisions", []string{
		"user_id", "day", "channel", "signal_id", "code", "strategy_key", "at", "stage", "qty", "notional",
	}, []map[string]any{row}); err != nil {
		t.Fatalf("InsertRows signal_decisions: %v", err)
	}
}

// writeApplied 把一条已应用因子战法写进 dataDir 的 applied_factors.json。
// English: writes one applied factor strategy into dataDir/applied_factors.json.
func writeApplied(t *testing.T, dataDir string, entry research.AppliedFactorEntry) {
	t.Helper()
	raw, err := json.Marshal([]research.AppliedFactorEntry{entry})
	if err != nil {
		t.Fatalf("marshal applied: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "applied_factors.json"), raw, 0o644); err != nil {
		t.Fatalf("write applied_factors.json: %v", err)
	}
}

// healthRowsByFactor 读回某因子最近写入的健康度行（按 created_at 倒序取最新一批）。
// English: reads back the health rows for one factor.
func healthRowsByFactor(t *testing.T, db *store.DB, factorID string) []store.FactorHealthRow {
	t.Helper()
	from := cntime.Now().AddDate(0, 0, -2).Format("2006-01-02")
	to := cntime.Now().AddDate(0, 0, 2).Format("2006-01-02")
	rows, err := db.FactorHealthRange(from, to)
	if err != nil {
		t.Fatalf("FactorHealthRange: %v", err)
	}
	out := make([]store.FactorHealthRow, 0, len(rows))
	for _, r := range rows {
		if r.FactorID == factorID {
			out = append(out, r)
		}
	}
	return out
}

// TestFactorHealthFromSignalDecisions 写 2 天真信号 → 聚合出非空 hist（zero_signal_days=0 落库）。
// 反向对照：同库另一个从未有信号的因子必须落 stale，证明"零信号"不是空跑出来的。
func TestFactorHealthFromSignalDecisions(t *testing.T) {
	db := openTestDB(t)
	dir := t.TempDir()
	dates := seedTradeCal(t, db, 40)
	// 最近两天给 fac_1 各写一行 → 尾部零信号天数应为 0。
	seedSignalDecisions(t, db, dates[len(dates)-1], "fac_1")
	seedSignalDecisions(t, db, dates[len(dates)-2], "fac_1")

	writeApplied(t, dir, research.AppliedFactorEntry{
		ID: "fac_1", Enabled: true, Factors: []string{"FlowToday"},
	})
	writeApplied2(t, dir, research.AppliedFactorEntry{
		ID: "fac_2", Enabled: true, Factors: []string{"Mom20"},
	})

	evaluateFactorHealth(db, dir)

	live := healthRowsByFactor(t, db, "FlowToday")
	if len(live) == 0 {
		t.Fatal("FlowToday 没有落库行：signal_decisions 聚合链路没跑（数据源 A 失效）")
	}
	latest := live[len(live)-1]
	if latest.ZeroSignalDays != 0 {
		t.Fatalf("最近两天有信号，尾部零信号天数应为 0，实际 %d", latest.ZeroSignalDays)
	}
	if latest.Verdict != "healthy" {
		t.Fatalf("有信号的因子应为 healthy，实际 %q", latest.Verdict)
	}
	dead := healthRowsByFactor(t, db, "Mom20")
	if len(dead) == 0 {
		t.Fatal("Mom20 没有落库行")
	}
	if got := dead[len(dead)-1]; got.Verdict != "stale" {
		t.Fatalf("零信号因子应判 stale，实际 %q（zero_days=%d）", got.Verdict, got.ZeroSignalDays)
	}
}

// writeApplied2 把第二条战法追加进 applied_factors.json（保持列表形态）。
// English: appends a second applied entry to the same file.
func writeApplied2(t *testing.T, dataDir string, entry research.AppliedFactorEntry) {
	t.Helper()
	path := filepath.Join(dataDir, "applied_factors.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read applied: %v", err)
	}
	var entries []research.AppliedFactorEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("unmarshal applied: %v", err)
	}
	entries = append(entries, entry)
	out, err := json.Marshal(entries)
	if err != nil {
		t.Fatalf("marshal applied: %v", err)
	}
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatalf("write applied: %v", err)
	}
}

// TestFactorHealthMapsStrategyToFactor 战法条目 Factors 为空 → 回落 research_candidates.factors；
// 零信号 → 该因子判 stale（战法级→因子级映射，方案 §7.2 映射两跳）。
func TestFactorHealthMapsStrategyToFactor(t *testing.T) {
	db := openTestDB(t)
	dir := t.TempDir()
	seedTradeCal(t, db, 40)

	// 候选里存 factors；战法条目只带 CandID，故意不带 Factors（老条目形态）。
	candID, err := db.SaveCandidate(&store.Candidate{
		CreatedAt: time.Now().Format("2006-01-02 15:04:05"),
		Kind:      "factor", Status: store.CandApplied,
		Factors: `["FlowToday"]`, Weights: `{}`,
	})
	if err != nil {
		t.Fatalf("SaveCandidate: %v", err)
	}
	writeApplied(t, dir, research.AppliedFactorEntry{
		ID: "fac_" + fmt.Sprint(candID), Enabled: true, CandID: candID,
	})

	evaluateFactorHealth(db, dir)

	rows := healthRowsByFactor(t, db, "FlowToday")
	if len(rows) == 0 {
		t.Fatal("FlowToday 没有落库行：战法→因子映射（候选回落）没生效")
	}
	if got := rows[len(rows)-1]; got.Verdict != "stale" {
		t.Fatalf("零信号应判 stale，实际 %q", got.Verdict)
	}
}
