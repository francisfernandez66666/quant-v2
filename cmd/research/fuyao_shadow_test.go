// fuyao_shadow_test.go — §FUYAO-SHADOW 只读观察子命令测试：
// 只读不改库、PIT 截断与公式精度、新闻/热榜/涨停统计口径、复权缺失 fail-closed 与降级、
// 自动判定与 band 建议 schema、applied=false（不写载体参数）。
package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"

	_ "modernc.org/sqlite"
)

var fuyaoShadowTestDays = []string{
	"20261102", "20261103", "20261104", "20261105",
	"20261106", "20261109", "20261110", "20261111",
}

func fuyaoShadowTestCodes() []string {
	return []string{"600001.SH", "600002.SH", "600003.SH", "600004.SH", "600005.SH", "600006.SH"}
}

func fshadowExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
}

func fshadowBeijingMs(t *testing.T, y int, m time.Month, d int) int64 {
	t.Helper()
	return time.Date(y, m, d, 0, 0, 0, 0, cntime.Loc).UnixMilli()
}

// seedFuyaoShadowHappy 造最小但自洽的观察库：
//
//   - 6 只票、8 个交易日（D0..D7）；信号窗 [D0,D6]（7 天），horizon=1 用 D7 作前瞻；
//   - 收益按 A/B 两个严格分层单调的横截面形态交替，IC 序列 [1, 0.9429, ...]；
//   - 财务 8 因子分别按经济方向与收益对齐（正/负向）；
//   - 新闻计数、热榜排名、涨停统计序列与收益同/反向对齐；
//   - 第 6 只票的流通股本只写 daily_basic（万股）验证回退口径。
func seedFuyaoShadowHappy(t *testing.T, db *sql.DB) {
	t.Helper()
	stmts := []string{
		`CREATE TABLE ths_daily (ts_code TEXT, trade_date TEXT, close REAL, PRIMARY KEY(ts_code, trade_date))`,
		`CREATE TABLE ths_adj_factor (ts_code TEXT, trade_date TEXT, factor REAL, PRIMARY KEY(ts_code, trade_date))`,
		`CREATE TABLE daily (ts_code TEXT, trade_date TEXT, close REAL, PRIMARY KEY(ts_code, trade_date))`,
		`CREATE TABLE ths_fin_income (ts_code TEXT, period_end TEXT, report_date_ms INTEGER,
			operating_income REAL, operating_costs REAL, research_and_development_expenses REAL,
			net_profit REAL, PRIMARY KEY(ts_code, period_end))`,
		`CREATE TABLE ths_fin_balance (ts_code TEXT, period_end TEXT, report_date_ms INTEGER,
			assets_total REAL, total_debt REAL, holder_equity_total REAL, PRIMARY KEY(ts_code, period_end))`,
		`CREATE TABLE ths_fin_cashflow (ts_code TEXT, period_end TEXT, report_date_ms INTEGER,
			act_cash_flow_net REAL, pay_fixed_assets_etc_cash REAL, PRIMARY KEY(ts_code, period_end))`,
		`CREATE TABLE ths_stock_news_daily (day TEXT, ts_code TEXT, notice_cnt INTEGER,
			flash_cnt INTEGER, neg_cnt INTEGER, PRIMARY KEY(day, ts_code))`,
		`CREATE TABLE ths_hot_rank_daily (day TEXT, ts_code TEXT, source TEXT, rank INTEGER,
			rank_change INTEGER, PRIMARY KEY(day, ts_code, source))`,
		`CREATE TABLE ths_limit_up_stats_daily (trade_date TEXT PRIMARY KEY,
			seal_rate REAL, promo_two REAL, promo_three REAL)`,
		`CREATE TABLE stock_float_share_daily (ts_code TEXT, trade_date TEXT, float_share REAL,
			source TEXT, PRIMARY KEY(ts_code, trade_date))`,
		`CREATE TABLE daily_basic (ts_code TEXT, trade_date TEXT, float_share REAL, PRIMARY KEY(ts_code, trade_date))`,
		`CREATE TABLE trade_cal (cal_date TEXT PRIMARY KEY, is_open INTEGER)`,
	}
	for _, q := range stmts {
		fshadowExec(t, db, q)
	}
	days := fuyaoShadowTestDays
	codes := fuyaoShadowTestCodes()

	// 交易日历：D0..D7 开市；周末 20261107/20261108 休市。
	for _, d := range days {
		fshadowExec(t, db, `INSERT INTO trade_cal(cal_date,is_open) VALUES(?,1)`, d)
	}
	for _, d := range []string{"20261107", "20261108"} {
		fshadowExec(t, db, `INSERT INTO trade_cal(cal_date,is_open) VALUES(?,0)`, d)
	}

	// 价格：D0 起 10+i，之后 7 天按 A/B 形态推进；D 日收益用于 D→D+1 前瞻。
	patternA := []float64{0.010, 0.020, 0.030, 0.040, 0.050, 0.060}
	patternB := []float64{0.011, 0.021, 0.040, 0.030, 0.051, 0.061}
	closes := make([][]float64, len(codes))
	for i := range codes {
		closes[i] = []float64{10 + float64(i)}
	}
	for d := 0; d < len(days)-1; d++ {
		pat := patternA
		if d%2 == 1 {
			pat = patternB
		}
		scale := 1 + 0.05*float64(d)
		for i := range codes {
			next := closes[i][d] * (1 + pat[i]*scale)
			closes[i] = append(closes[i], math.Round(next*1e6)/1e6)
		}
	}
	for i, code := range codes {
		for d, day := range days {
			c := closes[i][d]
			fshadowExec(t, db, `INSERT INTO ths_daily(ts_code,trade_date,close) VALUES(?,?,?)`, code, day, c)
			fshadowExec(t, db, `INSERT INTO ths_adj_factor(ts_code,trade_date,factor) VALUES(?,?,?)`, code, day, 1.0)
			fshadowExec(t, db, `INSERT INTO daily(ts_code,trade_date,close) VALUES(?,?,?)`, code, day, c)
		}
	}

	// 财务三表：最新可得报告期 20260930（2026-10-31 披露），另塞一条未来披露期确保 PIT 不误用。
	discMs := fshadowBeijingMs(t, 2026, 10, 31)
	futureMs := fshadowBeijingMs(t, 2027, 1, 20)
	for i, code := range codes {
		opInc := 1000.0 + 100.0*float64(i)
		opCost := opInc * (0.90 - 0.05*float64(i))
		rd := 10.0 * float64(i+1)
		netProfit := opInc * (0.05 + 0.03*float64(i))
		assets := 1500.0 - 100.0*float64(i)
		totalDebt := assets * (0.50 - 0.05*float64(i))
		equity := assets - totalDebt
		cfNet := netProfit + 20.0*float64(i+1)
		payFixed := 10.0

		fshadowExec(t, db, `INSERT INTO ths_fin_income(ts_code,period_end,report_date_ms,operating_income,
			operating_costs,research_and_development_expenses,net_profit) VALUES(?,?,?,?,?,?,?)`,
			code, "20260930", discMs, opInc, opCost, rd, netProfit)
		fshadowExec(t, db, `INSERT INTO ths_fin_balance(ts_code,period_end,report_date_ms,
			assets_total,total_debt,holder_equity_total) VALUES(?,?,?,?,?,?)`,
			code, "20260930", discMs, assets, totalDebt, equity)
		fshadowExec(t, db, `INSERT INTO ths_fin_cashflow(ts_code,period_end,report_date_ms,
			act_cash_flow_net,pay_fixed_assets_etc_cash) VALUES(?,?,?,?,?)`,
			code, "20260930", discMs, cfNet, payFixed)
		// 未来才会披露的报告期：数值故意破坏横截面排序，若被提前使用会改变判定。
		fshadowExec(t, db, `INSERT INTO ths_fin_income(ts_code,period_end,report_date_ms,operating_income,
			operating_costs,research_and_development_expenses,net_profit) VALUES(?,?,?,?,?,?,?)`,
			code, "20261231", futureMs, 1000.0, 900.0, 1.0, 10.0)
	}

	// 流通股本：前 5 票走 stock_float_share_daily（股），第 6 票仅 daily_basic（万股）。
	for i, code := range codes {
		if i < 5 {
			fshadowExec(t, db, `INSERT INTO stock_float_share_daily(ts_code,trade_date,float_share,source) VALUES(?,?,?,?)`,
				code, days[0], 10000000.0-1000000.0*float64(i), "test")
		} else {
			fshadowExec(t, db, `INSERT INTO daily_basic(ts_code,trade_date,float_share) VALUES(?,?,?)`,
				code, days[0], 500.0)
		}
	}

	// 新闻快照与热榜（每日一行 → age=0；热榜同票多源验证 hot24 优先且 hot_hour 不入）。
	for _, day := range days[:7] {
		for i, code := range codes {
			fshadowExec(t, db, `INSERT INTO ths_stock_news_daily(day,ts_code,notice_cnt,flash_cnt,neg_cnt) VALUES(?,?,?,?,?)`,
				day, code, 5+i, 2+2*i, 60-10*i)
			rc := 10*i - 20
			fshadowExec(t, db, `INSERT INTO ths_hot_rank_daily(day,ts_code,source,rank,rank_change) VALUES(?,?,?,?,?)`,
				day, code, "hot24", 6-i, rc)
			fshadowExec(t, db, `INSERT INTO ths_hot_rank_daily(day,ts_code,source,rank,rank_change) VALUES(?,?,?,?,?)`,
				day, code, "skyrocket_day", 1, 999)
			fshadowExec(t, db, `INSERT INTO ths_hot_rank_daily(day,ts_code,source,rank,rank_change) VALUES(?,?,?,?,?)`,
				day, code, "history", 99, 999)
			if i == 0 {
				fshadowExec(t, db, `INSERT INTO ths_hot_rank_daily(day,ts_code,source,rank,rank_change) VALUES(?,?,?,?,?)`,
					day, code, "hot_hour", 1, 100)
			}
		}
	}

	// 涨停统计：8 日序列让 3 日滚动分位呈 [0,0.5,1,1,1,1] 递增形态。
	seal := []float64{10, 1, 5, 20, 30, 40, 50, 60}
	p2 := []float64{0.30, 0.10, 0.20, 0.40, 0.50, 0.60, 0.70, 0.80}
	p3 := []float64{0.50, 0.20, 0.35, 0.60, 0.70, 0.80, 0.90, 0.95}
	for d, day := range days {
		fshadowExec(t, db, `INSERT INTO ths_limit_up_stats_daily(trade_date,seal_rate,promo_two,promo_three) VALUES(?,?,?,?)`,
			day, seal[d], p2[d], p3[d])
	}
}

func newFuyaoShadowFixtureDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trading.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return path, db
}

func fileSHA256(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func fuyaoShadowHappyArgs(outDir string) []string {
	return []string{
		"--from", "20261102", "--to", "20261110", "--as-of", "20261110",
		"--horizon", "1", "--quantiles", "3", "--min-samples", "3", "--min-days", "3",
		"--min-abs-ic", "0.05", "--min-ir", "0.30", "--min-t", "1.5",
		"--min-hit-ratio", "0.55", "--min-abs-rank-corr", "0.10", "--cost-bps", "50",
		"--news-max-age-days", "1", "--hotlist-max-age-days", "1",
		"--limit-stats-lookback", "3", "--series-min-samples", "2", "--out", outDir,
	}
}

func fshadowFactor(t *testing.T, rep *fuyaoShadowReport, id string) fuyaoShadowFactorReport {
	t.Helper()
	for _, f := range rep.Factors {
		if f.FactorID == id {
			return f
		}
	}
	t.Fatalf("缺少因子 %s", id)
	return fuyaoShadowFactorReport{}
}

func TestFuyaoShadowEndToEndReadOnlyAndJudgment(t *testing.T) {
	dbPath, db := newFuyaoShadowFixtureDB(t)
	seedFuyaoShadowHappy(t, db)
	if err := db.Close(); err != nil {
		t.Fatalf("close fixture: %v", err)
	}
	before := fileSHA256(t, dbPath)
	beforeInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat before: %v", err)
	}

	outDir := t.TempDir()
	var buf bytes.Buffer
	artifact, rep, err := runFuyaoShadow(dbPath, fuyaoShadowHappyArgs(outDir), &buf)
	if err != nil {
		t.Fatalf("runFuyaoShadow: %v", err)
	}
	if artifact != filepath.Join(outDir, "artifacts", "research", "fuyao_shadow_20261110.json") {
		t.Fatalf("artifact path=%s", artifact)
	}
	if !strings.Contains(buf.String(), "FUYAO_SHADOW_RESULT") ||
		!strings.Contains(buf.String(), "applied=false") ||
		!strings.Contains(buf.String(), "owner_approval_required=true") {
		t.Fatalf("stdout 摘要缺关键字段: %s", buf.String())
	}
	if after := fileSHA256(t, dbPath); after != before {
		t.Fatalf("只读 CLI 改变了源库字节: before=%s after=%s", before, after)
	}
	if afterInfo, err := os.Stat(dbPath); err != nil || afterInfo.Size() != beforeInfo.Size() {
		t.Fatalf("源库 size 变化: before=%d after=%v err=%v", beforeInfo.Size(), afterInfo, err)
	}

	// 校验产物顶层字段（applied=false 等）与源库只读不变式。
	raw, err := os.ReadFile(artifact)
	if err != nil {
		t.Fatalf("read artifact: %v", err)
	}
	var generic map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatalf("artifact JSON: %v", err)
	}
	for k, want := range map[string]any{
		"schema": "fuyao_shadow_v1", "applied": false, "owner_approval_required": true,
		"factor_params_written": false, "returns_basis": "ths_hfq", "returns_degraded": false,
		"as_of": "20261110", "from": "20261102", "to": "20261110",
	} {
		if generic[k] != want {
			t.Fatalf("artifact[%s]=%v want %v", k, generic[k], want)
		}
	}
	if rep.Schema != fuyaoShadowSchema || rep.Applied || !rep.OwnerApprovalRequired || rep.FactorParamsWritten {
		t.Fatalf("报告顶层字段异常: %+v", rep)
	}
	if rep.ReturnsBasis != "ths_hfq" || rep.ReturnsDegraded {
		t.Fatalf("returns basis=%s degraded=%v", rep.ReturnsBasis, rep.ReturnsDegraded)
	}
	if rep.SignalDays != 7 || rep.ReturnObsPairs != 42 {
		t.Fatalf("信号日/配对异常: days=%d pairs=%d", rep.SignalDays, rep.ReturnObsPairs)
	}
	if len(rep.Factors) != 16 || rep.Summary["total"] != 16 {
		t.Fatalf("因子数异常: len=%d summary=%v", len(rep.Factors), rep.Summary)
	}
	total := rep.Summary[fuyaoShadowStatusUsable] + rep.Summary[fuyaoShadowStatusWatch] +
		rep.Summary[fuyaoShadowStatusInsuffic] + rep.Summary[fuyaoShadowStatusAbstain]
	if total != 16 {
		t.Fatalf("summary 四类计数和=%d != 16: %v", total, rep.Summary)
	}
	if rep.Summary[fuyaoShadowStatusUsable] != 15 || rep.Summary[fuyaoShadowStatusWatch] != 1 ||
		rep.Summary[fuyaoShadowStatusInsuffic] != 0 || rep.Summary[fuyaoShadowStatusAbstain] != 0 {
		t.Fatalf("summary=%v 期望 usable=15 watch=1 insufficient=0 abstain=0", rep.Summary)
	}

	finIDs := []string{"RDRatio", "FCF", "FCFYield", "Accruals", "DebtRatioQ",
		"EquityMultiplier", "GrossMarginQ", "NetMarginQ"}
	for _, id := range finIDs {
		f := fshadowFactor(t, rep, id)
		if !f.Usable || f.Status != fuyaoShadowStatusUsable {
			t.Fatalf("%s 应 usable: status=%s reason=%s", id, f.Status, f.Reason)
		}
		if f.Applied || !f.OwnerApprovalRequired || f.ProposedUsage == nil {
			t.Fatalf("%s applied/approval/proposal 异常: %+v", id, f)
		}
		p := f.ProposedUsage
		if p.Action != "candidate_band" || p.Applied || !p.OwnerApprovalRequired ||
			p.SuggestedRuleDirection != 1 || p.BandEntry == nil {
			t.Fatalf("%s financial 建议异常: %+v", id, p)
		}
		scale, ok := p.BandEntry["scale"].(float64)
		if !ok || !(scale > 0) {
			t.Fatalf("%s band scale 非正/缺失: %+v", id, p.BandEntry)
		}
		if off, has := p.BandEntry["offset"]; has {
			if _, ok := off.(float64); !ok {
				t.Fatalf("%s band offset 非数值: %+v", id, p.BandEntry)
			}
		}
		if _, has := p.BandEntry["min"]; has {
			t.Fatalf("%s financial band 不应使用 scalar min/max: %+v", id, p.BandEntry)
		}
		if f.StockMetrics == nil || f.StockMetrics.ObsPairs != 42 ||
			!f.StockMetrics.Monotonic || f.StockMetrics.NetSpread == nil || *f.StockMetrics.NetSpread <= 0 {
			t.Fatalf("%s 股票级指标异常: %+v", id, f.StockMetrics)
		}
	}

	// 新闻/热榜标量因子：方向按先验或实证符号；线性 band（min<max, mode=linear）。
	for _, tc := range []struct {
		id     string
		expect int
	}{
		{"NoticeNeg", -1}, {"NoticeHeat", 1}, {"HotRank", -1},
	} {
		f := fshadowFactor(t, rep, tc.id)
		if !f.Usable || f.Status != fuyaoShadowStatusUsable {
			t.Fatalf("%s 应 usable: status=%s reason=%s", tc.id, f.Status, f.Reason)
		}
		if f.StockMetrics == nil || f.StockMetrics.ObsPairs != 42 {
			t.Fatalf("%s 观测配对异常: %+v", tc.id, f.StockMetrics)
		}
		p := f.ProposedUsage
		if p == nil || p.Action != "candidate_band" || p.Applied || !p.OwnerApprovalRequired {
			t.Fatalf("%s 建议异常: %+v", tc.id, p)
		}
		if p.SuggestedRuleDirection != tc.expect {
			t.Fatalf("%s 建议方向=%d 期望=%d", tc.id, p.SuggestedRuleDirection, tc.expect)
		}
		lo, ok1 := p.BandEntry["min"].(float64)
		hi, ok2 := p.BandEntry["max"].(float64)
		if !ok1 || !ok2 || !(hi > lo) || p.BandEntry["mode"] != "linear" {
			t.Fatalf("%s scalar band 异常: %+v", tc.id, p.BandEntry)
		}
	}

	// HotRankChg：语义未核实 → 只能 watch，band 建议仍附 notes。
	chg := fshadowFactor(t, rep, "HotRankChg")
	if chg.Usable || chg.Status != fuyaoShadowStatusWatch ||
		!strings.Contains(chg.Reason, "semantics_unverified") || !chg.SemanticsUnverified {
		t.Fatalf("HotRankChg 应 watch(semantics_unverified): status=%s reason=%s", chg.Status, chg.Reason)
	}
	if chg.ProposedUsage == nil || chg.ProposedUsage.Action != "candidate_band" ||
		len(chg.ProposedUsage.Notes) == 0 {
		t.Fatalf("HotRankChg 建议缺语义提示: %+v", chg.ProposedUsage)
	}

	// emo_seal_rate_now（§FUYAO-EMO-SEAL-NOW 2026-12-27）：旧日期串缺陷已修，
	// InputKey 改为数值键、不再结构性 BlockingDefects；按样本走正常判定（非 abstain/blocked）。
	now := fshadowFactor(t, rep, "emo_seal_rate_now")
	if now.InputKey != "fuyao_seal_rate_now" {
		t.Fatalf("emo_seal_rate_now InputKey=%q want fuyao_seal_rate_now", now.InputKey)
	}
	if len(now.BlockingDefects) != 0 {
		t.Fatalf("emo_seal_rate_now 不应再有结构性阻塞: %v", now.BlockingDefects)
	}
	if !now.Usable || now.Status != fuyaoShadowStatusUsable {
		t.Fatalf("emo_seal_rate_now 样本足够时应 usable（不再结构性弃权）: %+v", now)
	}
	if now.ProposedUsage == nil || now.ProposedUsage.Action != "candidate_band" ||
		now.ProposedUsage.Applied || !now.ProposedUsage.OwnerApprovalRequired {
		t.Fatalf("emo_seal_rate_now 建议应恢复 normal(candidate_band) 且不 applied: %+v", now.ProposedUsage)
	}
	if now.MarketMetrics == nil || now.MarketMetrics.Days != 7 {
		t.Fatalf("emo_seal_rate_now 数值候选观测异常: %+v", now.MarketMetrics)
	}

	// 3 个 series 因子：时间序列分位与前瞻市场收益正相关 → usable；建议 series_percentile_only 且无 band。
	for _, id := range []string{"emo_seal_rate", "emo_promo_two", "emo_promo_three"} {
		f := fshadowFactor(t, rep, id)
		if !f.Usable || f.Status != fuyaoShadowStatusUsable {
			t.Fatalf("%s 应 usable: status=%s reason=%s metrics=%+v", id, f.Status, f.Reason, f.MarketMetrics)
		}
		if f.MarketMetrics == nil || f.MarketMetrics.Days != 6 ||
			f.MarketMetrics.Spearman == nil || *f.MarketMetrics.Spearman <= 0 {
			t.Fatalf("%s series 指标异常: %+v", id, f.MarketMetrics)
		}
		p := f.ProposedUsage
		if p == nil || p.Action != "series_percentile_only" || p.Applied ||
			!p.OwnerApprovalRequired || p.BandEntry != nil || p.SuggestedRuleDirection != 1 {
			t.Fatalf("%s series 建议异常: %+v", id, p)
		}
	}

	// 证据备注齐备且不写载体参数。
	joined := strings.Join(rep.Notes, "\n")
	for _, want := range []string{"no_writes", "observation_cutoff", "emo_seal_rate_now_input_fixed"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("notes 缺 %q: %s", want, joined)
		}
	}
	if strings.Contains(joined, "emo_seal_rate_now_known_defect") {
		t.Fatalf("notes 不应再保留旧 known_defect 文字: %s", joined)
	}
	if rep.Horizon != 1 || rep.CostBps != 50 {
		t.Fatalf("horizon/cost 回显异常: %d/%v", rep.Horizon, rep.CostBps)
	}
}

// TestFuyaoShadowDegradedReturnsCappedAtWatch 验证复权表缺失/零覆盖时显式降级 raw close 并封顶 watch。
func TestFuyaoShadowDegradedReturnsCappedAtWatch(t *testing.T) {
	for _, tc := range []struct {
		name      string
		dropDaily bool
		wantBasis string
	}{
		{"daily_fallback", false, "daily_raw_degraded"},
		{"ths_daily_raw_fallback", true, "ths_daily_raw_degraded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, db := newFuyaoShadowFixtureDB(t)
			seedFuyaoShadowHappy(t, db)
			fshadowExec(t, db, `DROP TABLE ths_adj_factor`)
			if tc.dropDaily {
				fshadowExec(t, db, `DROP TABLE daily`)
			}
			if err := db.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}
			before := fileSHA256(t, dbPath)
			outDir := t.TempDir()
			_, rep, err := runFuyaoShadow(dbPath, fuyaoShadowHappyArgs(outDir), nil)
			if err != nil {
				t.Fatalf("runFuyaoShadow: %v", err)
			}
			if after := fileSHA256(t, dbPath); after != before {
				t.Fatalf("降级运行改动了源库")
			}
			if !rep.ReturnsDegraded || rep.ReturnsBasis != tc.wantBasis {
				t.Fatalf("basis=%s degraded=%v want %s", rep.ReturnsBasis, rep.ReturnsDegraded, tc.wantBasis)
			}
			if rep.Summary[fuyaoShadowStatusUsable] != 0 {
				t.Fatalf("降级下不得 usable: %v", rep.Summary)
			}
			// §FUYAO-EMO-SEAL-NOW：emo_seal_rate_now 缺陷已修，不再存在结构性 blocked abstain。
			if rep.Summary[fuyaoShadowStatusAbstain] != 0 {
				t.Fatalf("降级下不应再有结构性 abstain: %v", rep.Summary)
			}
			for _, f := range rep.Factors {
				if f.Usable || f.Status == fuyaoShadowStatusUsable {
					t.Fatalf("%s 降级下应封顶 watch: status=%s", f.FactorID, f.Status)
				}
				if strings.Contains(f.Reason, "blocked_input_defect") || len(f.BlockingDefects) != 0 {
					t.Fatalf("%s 不应带结构性阻塞: reason=%s defects=%v", f.FactorID, f.Reason, f.BlockingDefects)
				}
			}
			if !strings.Contains(strings.Join(rep.Notes, "\n"), "returns_basis_degraded") {
				t.Fatalf("notes 缺降级留痕")
			}
		})
	}
}

// TestFuyaoShadowMissingSourceTablesAbstain 验证缺表按因子组规范化 abstain reason 且不崩溃。
func TestFuyaoShadowMissingSourceTablesAbstain(t *testing.T) {
	dbPath, db := newFuyaoShadowFixtureDB(t)
	seedFuyaoShadowHappy(t, db)
	fshadowExec(t, db, `DROP TABLE ths_fin_income`)
	fshadowExec(t, db, `DROP TABLE ths_stock_news_daily`)
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	_, rep, err := runFuyaoShadow(dbPath, fuyaoShadowHappyArgs(t.TempDir()), nil)
	if err != nil {
		t.Fatalf("runFuyaoShadow: %v", err)
	}
	expectAbstain := map[string]string{
		"RDRatio":          "missing_source_table:ths_fin_income",
		"GrossMarginQ":     "missing_source_table:ths_fin_income",
		"NetMarginQ":       "missing_source_table:ths_fin_income",
		"Accruals":         "missing_source_table:ths_fin_income",
		"NoticeNeg":        "missing_source_table:ths_stock_news_daily",
		"NoticeHeat":       "missing_source_table:ths_stock_news_daily",
		"DebtRatioQ":       "",
		"EquityMultiplier": "",
		"FCF":              "",
		"FCFYield":         "",
	}
	for id, wantReason := range expectAbstain {
		f := fshadowFactor(t, rep, id)
		if wantReason != "" {
			if f.Status != fuyaoShadowStatusAbstain || f.Usable || f.Reason != wantReason {
				t.Fatalf("%s 应 abstain(%s): status=%s reason=%s", id, wantReason, f.Status, f.Reason)
			}
		} else if f.Status != fuyaoShadowStatusUsable {
			t.Fatalf("%s 应不受 income 缺失影响 usable: status=%s reason=%s", id, f.Status, f.Reason)
		}
	}
	if !strings.Contains(strings.Join(rep.Notes, "\n"), "missing_source_table:ths_fin_income") {
		t.Fatalf("notes 缺缺表留痕")
	}
}

func TestFuyaoShadowSourceSemantics(t *testing.T) {
	// 北京墙钟日期转换固定 UTC+8（TZ=UTC 下仍为 2026-10-31）。
	if got := fuyaoShadowMsToBeijingDay(sql.NullInt64{Int64: 1793376000000, Valid: true}); got != "20261031" {
		t.Fatalf("report_date_ms 北京日=%q want 20261031", got)
	}
	if got := fuyaoShadowMsToBeijingDay(sql.NullInt64{Int64: 0, Valid: true}); got != "" {
		t.Fatalf("0ms 应返回空: %q", got)
	}
	if got := fuyaoShadowMsToBeijingDay(sql.NullInt64{}); got != "" {
		t.Fatalf("NULL ms 应返回空: %q", got)
	}

	// PIT 选期：disc 严格晚于 period_end 且 <= signal day；未来期不得提前使用。
	mk := func(pe string, ms int64, label float64) fuyaoShadowFinPeriod {
		return fuyaoShadowFinPeriod{
			PeriodEnd: pe, ReportMs: sql.NullInt64{Int64: ms, Valid: true},
			HasInc: true,
			Inc:    fuyaoShadowIncomeRow{OpInc: sql.NullFloat64{Float64: label, Valid: true}},
		}
	}
	periods := []fuyaoShadowFinPeriod{
		mk("20261231", fshadowBeijingMs(t, 2027, 1, 20), 4),
		mk("20260930", fshadowBeijingMs(t, 2026, 10, 31), 3),
		mk("20260630", fshadowBeijingMs(t, 2026, 8, 20), 2),
	}
	for _, tc := range []struct {
		day  string
		want string
	}{
		{"20261030", "20260630"},
		{"20261031", "20260930"},
		{"20261201", "20260930"},
		{"20250101", ""},
	} {
		p := fuyaoShadowFinPick(periods, tc.day)
		got := ""
		if p != nil {
			got = p.PeriodEnd
		}
		if got != tc.want {
			t.Fatalf("FinPick(%s)=%q want %q", tc.day, got, tc.want)
		}
	}
	equalDay := []fuyaoShadowFinPeriod{mk("20260930", fshadowBeijingMs(t, 2026, 9, 30), 1)}
	if p := fuyaoShadowFinPick(equalDay, "20261201"); p != nil {
		t.Fatalf("披露日等于期末应拒绝: %+v", p)
	}
	missingMs := []fuyaoShadowFinPeriod{{PeriodEnd: "20260930", HasInc: true}}
	if p := fuyaoShadowFinPick(missingMs, "20261201"); p != nil {
		t.Fatalf("缺披露日应拒绝: %+v", p)
	}
	// 披露日回退：income 行缺 ms 时由 balance 行首个非空 report_date_ms 提供。
	fallback := []fuyaoShadowFinPeriod{{
		PeriodEnd: "20260930",
		ReportMs:  sql.NullInt64{Int64: fshadowBeijingMs(t, 2026, 10, 31), Valid: true},
		HasInc:    true, Inc: fuyaoShadowIncomeRow{},
		HasBal: true, Bal: fuyaoShadowBalanceRow{
			ReportDateMs: sql.NullInt64{Int64: fshadowBeijingMs(t, 2026, 10, 31), Valid: true},
		},
	}}
	if p := fuyaoShadowFinPick(fallback, "20261102"); p == nil {
		t.Fatalf("balance 披露日回退应可用")
	}

	// 公式精度与缺字段不补 0。
	vf := func(v float64) sql.NullFloat64 { return sql.NullFloat64{Float64: v, Valid: true} }
	period := fuyaoShadowFinPeriod{
		PeriodEnd: "20260930", HasInc: true, HasBal: true, HasCsh: true,
		Inc: fuyaoShadowIncomeRow{OpInc: vf(1000), OpCost: vf(600), Rd: vf(25), NetProfit: vf(80)},
		Bal: fuyaoShadowBalanceRow{AssetsTotal: vf(2000), TotalDebt: vf(900), Equity: vf(1100)},
		Csh: fuyaoShadowCashflowRow{CfNet: vf(120), PayFixed: vf(20)},
	}
	got := fuyaoShadowFinValues(&period, 400, 25)
	want := map[string]float64{
		"rd_ratio": 0.025, "gross_margin_q": 0.4, "net_margin_q": 0.08,
		"debt_ratio": 0.45, "equity_multiplier": 1.818182,
		"fcf": 100, "fcf_yield": 0.01, "accruals": -0.02,
	}
	if len(got) != len(want) {
		t.Fatalf("fin values=%v", got)
	}
	for k, w := range want {
		if math.Abs(got[k]-w) > 1e-9 {
			t.Fatalf("fin %s=%v want %v", k, got[k], w)
		}
	}
	period.Inc.OpInc = vf(0)
	vals := fuyaoShadowFinValues(&period, 0, 0)
	if vals["rd_ratio"] != 0 || vals["gross_margin_q"] != 0 || vals["fcf_yield"] != 0 {
		t.Fatalf("除数为 0/缺股本不应产出键: %v", vals)
	}
	if _, has := vals["fcf"]; !has {
		t.Fatalf("fcf 不依赖 op_inc，应仍产出: %v", vals)
	}

	// 时间序列分位与载体 time_series_percentile 同口径。
	for _, tc := range []struct {
		vals []float64
		min  int
		want float64
		ok   bool
	}{
		{[]float64{1}, 2, 0, false},
		{[]float64{10, 1}, 2, 0, true},
		{[]float64{10, 1, 5}, 2, 0.5, true},
		{[]float64{1, 2, 3}, 2, 1, true},
		{[]float64{1, math.NaN(), 2, 3}, 2, 1, true},
	} {
		gotV, ok := fuyaoShadowSeriesPercentile(tc.vals, tc.min)
		if ok != tc.ok || (ok && math.Abs(gotV-tc.want) > 1e-12) {
			t.Fatalf("percentile(%v,%d)=(%v,%v) want (%v,%v)", tc.vals, tc.min, gotV, ok, tc.want, tc.ok)
		}
	}

	// 快照年龄窗：最新快照日 age<=maxAge 才可用；更早快照不越过最新日回退。
	newsDays := []string{"20261102", "20261105"}
	newsByDay := map[string]map[string]fuyaoShadowNewsRow{
		"20261102": {"600001": {Notice: sql.NullInt64{Int64: 3, Valid: true}}},
		"20261105": {"600001": {Notice: sql.NullInt64{Int64: 4, Valid: true}}},
	}
	if snap, ok := fuyaoShadowNewsAt(newsDays, newsByDay, "20261103", 1); !ok || snap["600001"].Notice.Int64 != 3 {
		t.Fatalf("age=1 应命中 20261102: %v %v", snap, ok)
	}
	if _, ok := fuyaoShadowNewsAt(newsDays, newsByDay, "20261104", 1); ok {
		t.Fatalf("age=2>1 应拒用")
	}
	if snap, ok := fuyaoShadowNewsAt(newsDays, newsByDay, "20261105", 1); !ok || snap["600001"].Notice.Int64 != 4 {
		t.Fatalf("当日快照应命中: %v %v", snap, ok)
	}
	hotDays := []string{"20261102"}
	hotByDay := map[string]map[string]fuyaoShadowHotRow{"20261102": {"600001": {Rank: 3}}}
	if m, ok := fuyaoShadowHotAt(hotDays, hotByDay, "20261103", 1); !ok || m["600001"].Rank != 3 {
		t.Fatalf("热榜 age=1 应命中: %v %v", m, ok)
	}
	if _, ok := fuyaoShadowHotAt(hotDays, hotByDay, "20261104", 1); ok {
		t.Fatalf("热榜 age=2>1 应拒用")
	}

	// 涨停统计窗口：<= day 最近 lookback 行、逐列去空、latestSeal 取窗内最新非空。
	rows := []fuyaoShadowLimitRow{
		{Day: "20261102", SealRate: sql.NullFloat64{Float64: 0.70, Valid: true}, PromoTwo: sql.NullFloat64{Float64: 0.30, Valid: true}},
		{Day: "20261103", SealRate: sql.NullFloat64{Float64: 0.80, Valid: true}, Promo3: sql.NullFloat64{Float64: 0.20, Valid: true}},
		{Day: "20261104", SealRate: sql.NullFloat64{}, PromoTwo: sql.NullFloat64{Float64: 0.35, Valid: true}},
		{Day: "20261105", SealRate: sql.NullFloat64{Float64: 0.75, Valid: true}, PromoTwo: sql.NullFloat64{Float64: 0.40, Valid: true}, Promo3: sql.NullFloat64{Float64: 0.30, Valid: true}},
	}
	seal, p2, p3, latest, hasSeal, hasRow := fuyaoShadowLimitWindow(rows, "20261104", 3)
	if !hasRow || !hasSeal || latest != 0.80 {
		t.Fatalf("limit window latest=%v hasSeal=%v hasRow=%v", latest, hasSeal, hasRow)
	}
	if len(seal) != 2 || seal[0] != 0.70 || seal[1] != 0.80 {
		t.Fatalf("seal 序列=%v", seal)
	}
	if len(p2) != 2 || p2[0] != 0.30 || p2[1] != 0.35 {
		t.Fatalf("promo_two 序列=%v", p2)
	}
	if len(p3) != 1 || p3[0] != 0.20 {
		t.Fatalf("promo_three 序列=%v", p3)
	}

	// 北京日期加减不依赖宿主机时区。
	if d, ok := fuyaoShadowDayDiff("20261102", "20261103"); !ok || d != 1 {
		t.Fatalf("DayDiff=%d ok=%v", d, ok)
	}
	if gotD := fuyaoShadowAddDays("20261130", 1); gotD != "20261201" {
		t.Fatalf("AddDays=%q", gotD)
	}
	if gotD := fuyaoShadowAddDays("20261102", -180); gotD != "20260506" {
		t.Fatalf("AddDays(-180)=%q", gotD)
	}
}

func TestFuyaoShadowHfqMissingFactorFailClosedPerStock(t *testing.T) {
	dbPath, db := newFuyaoShadowFixtureDB(t)
	fshadowExec(t, db, `CREATE TABLE ths_daily (ts_code TEXT, trade_date TEXT, close REAL)`)
	fshadowExec(t, db, `CREATE TABLE ths_adj_factor (ts_code TEXT, trade_date TEXT, factor REAL)`)
	fshadowExec(t, db, `CREATE TABLE daily (ts_code TEXT, trade_date TEXT, close REAL)`)
	fshadowExec(t, db, `CREATE TABLE adj_factor (ts_code TEXT, trade_date TEXT, factor REAL)`)
	days := []string{"20261102", "20261103", "20261104"}
	for d, day := range days {
		// 600001 复权因子完整；600002 缺因子；600003 因子为 0。
		fshadowExec(t, db, `INSERT INTO ths_daily VALUES('600001.SH',?,10)`, day)
		fshadowExec(t, db, `INSERT INTO ths_adj_factor VALUES('600001.SH',?,2)`, day)
		fshadowExec(t, db, `INSERT INTO ths_daily VALUES('600002.SH',?,20)`, day)
		fshadowExec(t, db, `INSERT INTO ths_daily VALUES('600003.SH',?,30)`, day)
		fshadowExec(t, db, `INSERT INTO ths_adj_factor VALUES('600003.SH',?,0)`, day)
		fshadowExec(t, db, `INSERT INTO daily VALUES('600001.SH',?,9)`, day)
		fshadowExec(t, db, `INSERT INTO daily VALUES('600002.SH',?,0)`, day)
		fshadowExec(t, db, `INSERT INTO daily VALUES('600003.SH',?,0)`, day)
		// 旧 adj_factor 表塞垃圾，确保只读复权链绝不回退到它。
		fshadowExec(t, db, `INSERT INTO adj_factor VALUES('600001.SH',?,999)`, day)
		_ = d
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	ro, err := openCalibRO(dbPath)
	if err != nil {
		t.Fatalf("openCalibRO: %v", err)
	}
	defer ro.Close()
	series, skipped, qerr := loadFuyaoShadowHfqSeries(ro, "20261102", "20261104")
	if qerr != "" {
		t.Fatalf("qerr=%s", qerr)
	}
	if len(series) != 1 || series["600001"] == nil || skipped != 2 {
		t.Fatalf("fail-closed 逐票跳过异常: len=%d skipped=%d", len(series), skipped)
	}
	// 复权价 = close × factor = 20，不是旧 adj_factor 或 daily 的 close。
	if len(series["600001"].adjCloses) != 3 || series["600001"].adjCloses[0] != 20 {
		t.Fatalf("复权价异常: %+v", series["600001"])
	}

	notes := []string{}
	ret := loadFuyaoShadowReturns(ro, "20261102", "20261103", 1, &notes)
	if ret.basis != "ths_hfq" || ret.degraded {
		t.Fatalf("部分票可复权时应保持 ths_hfq: basis=%s degraded=%v", ret.basis, ret.degraded)
	}
	if len(ret.series) != 1 {
		t.Fatalf("应只含 600001: %v", len(ret.series))
	}
	if len(ret.dayRets) == 0 || len(ret.dayRets[0].codes) != 1 || ret.dayRets[0].codes[0] != "600001" {
		t.Fatalf("前瞻收益不应包含被跳过票: %+v", ret.dayRets)
	}
	if !strings.Contains(strings.Join(notes, "\n"), "hfq_factor_missing_or_invalid_skipped_codes=2") {
		t.Fatalf("notes 缺跳过票留痕: %v", notes)
	}
}

func TestFuyaoShadowOptionsAndJudgeBranches(t *testing.T) {
	// 非法参数早退。
	for _, args := range [][]string{
		{"--horizon", "0"}, {"--quantiles", "1"}, {"--min-samples", "2"},
		{"--min-days", "0"}, {"--cost-bps", "-1"}, {"--news-max-age-days", "-1"},
		{"--from", "20261110", "--to", "20261102"},
	} {
		if _, err := parseFuyaoShadowOptions(args); err == nil && len(args) <= 2 {
			t.Fatalf("args=%v 应报错", args)
		}
		if _, _, _, err := func() (string, string, string, error) {
			opts, err := parseFuyaoShadowOptions(args)
			if err != nil {
				return "", "", "", err
			}
			return fuyaoShadowResolveDays(opts)
		}(); err == nil {
			t.Fatalf("args=%v 应报错", args)
		}
	}

	mkPtr := func(v float64) *float64 { return &v }
	crit := fuyaoShadowCriteria{
		MinStocksPerDay: 3, MinDays: 3, MinAbsIC: 0.05, MinAbsIR: 0.3, MinTStat: 1.5,
		MinHitRatio: 0.55, MinAbsRankCorr: 0.3, CostBps: 10, Quantiles: 3,
	}
	specFin := fuyaoShadowSpec{FactorID: "X", Level: fuyaoShadowLevelStock, Kind: fuyaoShadowKindFinancial,
		BandMap: "fuyao_fin_bands", ExpectedSign: 1}
	good := &fuyaoShadowStockMetrics{
		DaysWithData: 5, DaysWithIC: 5, ObsPairs: 30, MeanIC: mkPtr(0.2), IR: mkPtr(1.0),
		TStat: mkPtr(2.2), PosICRatio: mkPtr(0.8), Monotonic: true, MonotonicDir: 1,
		NetSpread: mkPtr(0.01), Q05: mkPtr(0.1), Q50: mkPtr(0.2), Q95: mkPtr(0.5),
	}
	status, usable, reason := judgeStock(specFin, good, crit, "", false)
	if status != fuyaoShadowStatusUsable || !usable || reason != "ok" {
		t.Fatalf("good 应 usable: %s %v %s", status, usable, reason)
	}
	// 负向因子（先验 -1）且净多空对齐后为正 → usable。
	specNeg := specFin
	specNeg.ExpectedSign = -1
	neg := *good
	neg.MeanIC = mkPtr(-0.2)
	neg.MonotonicDir = -1
	neg.PosICRatio = mkPtr(0.2)
	neg.NetSpread = mkPtr(0.01)
	status, usable, reason = judgeStock(specNeg, &neg, crit, "", false)
	if status != fuyaoShadowStatusUsable || !usable || reason != "ok" {
		t.Fatalf("neg 应 usable: %s %v %s", status, usable, reason)
	}
	// 先验方向不符 → watch。
	badSign := *good
	badSign.MeanIC = mkPtr(-0.2)
	badSign.MonotonicDir = -1
	status, usable, reason = judgeStock(specFin, &badSign, crit, "", false)
	if usable || status != fuyaoShadowStatusWatch || !strings.Contains(reason, "sign_mismatch_prior") {
		t.Fatalf("sign mismatch 应 watch: %s %v %s", status, usable, reason)
	}
	// 降级 → 封顶 watch；阻塞缺陷/缺源 → abstain；天数不足 → insufficient_data。
	status, usable, reason = judgeStock(specFin, good, crit, "", true)
	if usable || status != fuyaoShadowStatusWatch || !strings.Contains(reason, "returns_basis_degraded") {
		t.Fatalf("degraded 应 watch: %s %v %s", status, usable, reason)
	}
	blocked := specFin
	blocked.BlockingDefects = []string{"defect"}
	status, usable, reason = judgeStock(blocked, good, crit, "", false)
	if usable || status != fuyaoShadowStatusAbstain || !strings.Contains(reason, "blocked_input_defect") {
		t.Fatalf("blocked 应 abstain: %s %v %s", status, usable, reason)
	}
	status, usable, reason = judgeStock(specFin, good, crit, "ths_fin_income", false)
	if usable || status != fuyaoShadowStatusAbstain || reason != "missing_source_table:ths_fin_income" {
		t.Fatalf("缺源应 abstain: %s %v %s", status, usable, reason)
	}
	fewDays := *good
	fewDays.DaysWithIC = 2
	status, usable, _ = judgeStock(specFin, &fewDays, crit, "", false)
	if usable || status != fuyaoShadowStatusInsuffic {
		t.Fatalf("天数不足应 insufficient_data: %s", status)
	}

	// 市场级判定分支。
	specSeries := fuyaoShadowSpec{FactorID: "emo_seal_rate", Level: fuyaoShadowLevelMarket,
		Kind: fuyaoShadowKindSeries, ExpectedSign: 1}
	mgood := &fuyaoShadowMarketMetrics{
		Days: 6, SeriesPairs: 6, Spearman: mkPtr(0.8), TStat: mkPtr(2.5),
		AboveMedianMeanRet: mkPtr(0.02), BelowMedianMeanRet: mkPtr(-0.01),
		MedianSplitSpread: mkPtr(0.03),
	}
	status, usable, reason = judgeMarket(specSeries, mgood, crit, "", false)
	if status != fuyaoShadowStatusUsable || !usable || reason != "ok" {
		t.Fatalf("market good 应 usable: %s %v %s", status, usable, reason)
	}
	mgoodBad := *mgood
	mgoodBad.Spearman = mkPtr(-0.8)
	mgoodBad.MedianSplitSpread = mkPtr(-0.03)
	status, usable, reason = judgeMarket(specSeries, &mgoodBad, crit, "", false)
	if usable || status != fuyaoShadowStatusWatch || !strings.Contains(reason, "sign_mismatch_prior") {
		t.Fatalf("market sign mismatch 应 watch: %s %v %s", status, usable, reason)
	}
	mNoCorr := *mgood
	mNoCorr.Spearman = nil
	mNoCorr.TStat = nil
	status, usable, reason = judgeMarket(specSeries, &mNoCorr, crit, "", false)
	if usable || status != fuyaoShadowStatusWatch || !strings.Contains(reason, "no_cross_time_rank_corr") {
		t.Fatalf("market 无相关应 watch: %s %v %s", status, usable, reason)
	}
	mFew := *mgood
	mFew.Days = 2
	status, usable, _ = judgeMarket(specSeries, &mFew, crit, "", false)
	if usable || status != fuyaoShadowStatusInsuffic {
		t.Fatalf("market 天数不足应 insufficient_data: %s", status)
	}

	// 建议分支：series 无 band；缺变差 no_band_variation；abstain/blocked 不出 band。
	pSeries := buildMarketProposal(specSeries, mgood, fuyaoShadowStatusUsable)
	if pSeries.Action != "series_percentile_only" || pSeries.BandEntry != nil || pSeries.Applied ||
		!pSeries.OwnerApprovalRequired || pSeries.SuggestedRuleDirection != 1 {
		t.Fatalf("series 建议异常: %+v", pSeries)
	}
	// 用合成 spec（非真实 emo_seal_rate_now）专门验证 BlockingDefects 机制仍生效。
	blockedSpec := fuyaoShadowSpec{FactorID: "blocked_synthetic", Level: fuyaoShadowLevelMarket,
		Kind: fuyaoShadowKindScalarProxy, BandMap: "fuyao_limit_stats_bands", ExpectedSign: 1,
		BlockingDefects: []string{"synthetic_blocking_defect"}}
	pBlocked := buildMarketProposal(blockedSpec, mgood, fuyaoShadowStatusAbstain)
	if pBlocked.Action != "blocked" || pBlocked.Applied || pBlocked.BandEntry != nil {
		t.Fatalf("blocked 建议异常: %+v", pBlocked)
	}
	constM := &fuyaoShadowMarketMetrics{Days: 5, Q05: mkPtr(1), Q95: mkPtr(1)}
	pNoVar := buildMarketProposal(fuyaoShadowSpec{FactorID: "Y", Level: fuyaoShadowLevelMarket,
		Kind: fuyaoShadowKindScalarProxy, BandMap: "fuyao_news_bands"}, constM, fuyaoShadowStatusUsable)
	if pNoVar.Action != "no_band_variation" || pNoVar.BandEntry != nil {
		t.Fatalf("无变差建议异常: %+v", pNoVar)
	}
	pInsu := buildStockProposal(specFin, good, fuyaoShadowStatusInsuffic)
	if pInsu.Action != "no_band_variation" || pInsu.BandEntry != nil {
		t.Fatalf("insufficient 建议异常: %+v", pInsu)
	}
	pWatch := buildStockProposal(specFin, good, fuyaoShadowStatusWatch)
	if pWatch.Action != "candidate_band" || pWatch.Applied || !pWatch.OwnerApprovalRequired {
		t.Fatalf("watch 仍可给候选 band 但不得 applied: %+v", pWatch)
	}

	// 缺源 reason 规范化。
	if got := fuyaoShadowMissingReason("ths_fin_income"); got != "missing_source_table:ths_fin_income" {
		t.Fatalf("missing reason=%q", got)
	}
	if got := fuyaoShadowMissingReason("ths_fin_income_query_failed"); got != "source_query_failed:ths_fin_income_query_failed" {
		t.Fatalf("query failed reason=%q", got)
	}
	if got := fuyaoShadowMissingReason("fuyao_news_max_age_days=0"); got != "fuyao_news_max_age_days=0" {
		t.Fatalf("disabled reason=%q", got)
	}
}
