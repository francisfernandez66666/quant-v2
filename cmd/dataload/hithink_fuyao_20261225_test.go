// hithink_fuyao_20261225_test.go — 福耀（fuyao）同步链路测试（批次 0/A/B/C/D）。
//
// 口径（docs/PLAN_FUYAO_SANDBOX_OPTIMIZATION_20261225.md §2.3/§3）：
//   - 新 kind 分派与公共 flags（--codes-file/--from-runtime/--api-batch/--period/--limit/
//     --include-hour）存在，顶层不注册 --codes，既有 --batch 不被占用；
//   - news-notice 必须显式代码池（--codes-file 或 --from-runtime），无池明确失败；
//   - fin-statements 每日增量分支在 report_date_ms 未核实前禁用；
//   - fuyao-eod 遇 daily_limited 立即中止后续步骤（不自动重试）；
//   - auction-research 只写研究表（ths_auction_research/ths_auction_benchmark），不写其他表。
package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"quant-trading-v2/internal/data"
)

// fuyaoNoThrottle 在用例期间关闭自适应节流，避免跨用例共享的冷却窗造成假红。
func fuyaoNoThrottle(t *testing.T) {
	t.Helper()
	prev := data.Throttle().Enabled()
	data.Throttle().SetEnabled(false)
	t.Cleanup(func() { data.Throttle().SetEnabled(prev) })
}

// fuyaoStubClient 起一个桩上游并返回可用的 HithinkClient（测试结束恢复 BaseURL）。
func fuyaoStubClient(t *testing.T, h http.HandlerFunc) (*data.HithinkClient, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	old := data.HithinkBaseURL
	data.HithinkBaseURL = srv.URL
	t.Cleanup(func() { data.HithinkBaseURL = old })
	t.Setenv(data.HithinkAPIKeyEnv, "test-key")
	c, err := data.NewHithinkClient()
	if err != nil {
		t.Fatalf("NewHithinkClient: %v", err)
	}
	return c, srv
}

// TestFuyaoDateAndCodeHelpers 验证日期/代码归一函数。
func TestFuyaoDateAndCodeHelpers(t *testing.T) {
	if got := fuyaoNormDateCompact("2026-12-25"); got != "20261225" {
		t.Fatalf("fuyaoNormDateCompact dash: %q", got)
	}
	if got := fuyaoNormDateCompact(" 20261225 "); got != "20261225" {
		t.Fatalf("fuyaoNormDateCompact compact: %q", got)
	}
	if got := fuyaoNormDateCompact("2026/12/25"); got != "" {
		t.Fatalf("非法日期应返回空串: %q", got)
	}
	if got := fuyaoCompactToDash("20261225"); got != "2026-12-25" {
		t.Fatalf("fuyaoCompactToDash: %q", got)
	}
	if got := fuyaoBareCode("600519.SH"); got != "600519" {
		t.Fatalf("fuyaoBareCode: %q", got)
	}
	cases := map[string]string{
		"600519":    "600519.SH",
		"000001":    "000001.SZ",
		"300750":    "300750.SZ",
		"830799":    "830799.BJ",
		"600519.SH": "600519.SH",
		"000001SZ":  "000001.SZ",
	}
	for in, want := range cases {
		if got := fuyaoThsCode(in); got != want {
			t.Fatalf("fuyaoThsCode(%q)=%q want %q", in, got, want)
		}
	}
}

// TestFuyaoReadCodesFile 验证代码文件解析：忽略空行与 # 注释、截断空白/逗号、去重。
func TestFuyaoReadCodesFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "codes.txt")
	if err := os.WriteFile(p, []byte("# comment\n\n600519.SH\n000001,foo\n600519.SH\n 300750 \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := fuyaoReadCodesFile(p)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"600519.SH", "000001", "300750"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got=%v want=%v", got, want)
	}
	if _, err := fuyaoReadCodesFile(filepath.Join(t.TempDir(), "missing.txt")); err == nil {
		t.Fatal("缺文件应报错")
	}
}

// TestFuyaoCodesFromRuntimeUnion 验证 --from-runtime 并集口径：
// symbols ∪ hot_pool.bullish ∪ precalc 键，归一为裸 6 位码、去重排序。
func TestFuyaoCodesFromRuntimeUnion(t *testing.T) {
	root := t.TempDir()
	t.Setenv("QUANT_DATA_DIR", root)
	acct := filepath.Join(root, "accounts", "u_1")
	if err := os.MkdirAll(acct, 0o755); err != nil {
		t.Fatal(err)
	}
	doc := map[string]any{"params": map[string]any{
		"symbols":  []string{"600519.SH", "000001"},
		"hot_pool": map[string]any{"bullish": map[string]any{"300750.SZ": map[string]any{}}},
		"precalc":  map[string]any{"688001.SH": map[string]any{}, "000001.SZ": map[string]any{}},
	}}
	raw, _ := json.Marshal(doc)
	if err := os.WriteFile(filepath.Join(acct, "carrier_params_runtime.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := fuyaoCodesFromRuntime()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"000001", "300750", "600519", "688001"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("union got=%v want=%v", got, want)
	}
}

// TestFuyaoNewsNoticeRequiresPool 验证 news-notice 无池明确失败，不默认全市场。
func TestFuyaoNewsNoticeRequiresPool(t *testing.T) {
	t.Setenv("QUANT_DATA_DIR", t.TempDir())
	if _, err := fuyaoNewsResolveCodes(fuyaoNewsOpts{}); err == nil ||
		!strings.Contains(err.Error(), "无代码池") {
		t.Fatalf("无池应明确报错，got=%v", err)
	}
	if _, err := fuyaoNewsResolveCodes(fuyaoNewsOpts{fromRuntime: true}); err == nil {
		t.Fatal("运行态无账号时也应报错")
	}
	p := filepath.Join(t.TempDir(), "codes.txt")
	if err := os.WriteFile(p, []byte("600519\n000001.SZ\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := fuyaoNewsResolveCodes(fuyaoNewsOpts{codesFile: p})
	if err != nil || strings.Join(got, ",") != "000001.SZ,600519.SH" {
		t.Fatalf("codes-file 归一/排序异常: got=%v err=%v", got, err)
	}
}

// TestFuyaoFinStatementsIncrementalDisabled 验证每日增量分支在 report_date_ms 核实前禁用。
func TestFuyaoFinStatementsIncrementalDisabled(t *testing.T) {
	buf := captureLog(t)
	if err := cmdHithinkSyncFinStatements(nil, nil, fuyaoFinOpts{incremental: true}); err != nil {
		t.Fatalf("增量禁用分支应返回 nil，got=%v", err)
	}
	if !strings.Contains(buf.String(), "FUYAO_FIN_INCREMENT_DISABLED") {
		t.Fatalf("缺 FUYAO_FIN_INCREMENT_DISABLED 日志: %s", buf.String())
	}
}

// TestFuyaoCombinedAbortsOnDailyLimited 验证 fuyao-eod 遇 daily_limited 立即中止后续步骤。
func TestFuyaoCombinedAbortsOnDailyLimited(t *testing.T) {
	fuyaoNoThrottle(t)
	var hits int32
	c, _ := fuyaoStubClient(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"code":4001,"message":"daily_limited"}`))
	})
	db := newPoolTestDB(t)
	buf := captureLog(t)
	err := cmdHithinkSyncFuyaoCombined(c, db, "fuyao-eod", fuyaoCombinedOpts{})
	if err == nil {
		t.Fatal("daily_limited 应返回非零错误")
	}
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Fatalf("daily_limited 后必须立即中止后续步骤，hits=%d", n)
	}
	if !strings.Contains(buf.String(), "FUYAO_SYNC_ABORT") {
		t.Fatalf("缺 FUYAO_SYNC_ABORT 日志: %s", buf.String())
	}
}

// TestFuyaoAuctionResearchWritesOnlyResearchTables 验证 auction-research 只写研究表，
// 不写 precalc/params/risk 等其他表，也不在数据目录产生运行态文件。
func TestFuyaoAuctionResearchWritesOnlyResearchTables(t *testing.T) {
	fuyaoNoThrottle(t)
	dataDir := t.TempDir()
	t.Setenv("QUANT_DATA_DIR", dataDir)
	c, _ := fuyaoStubClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/a-share/special-data/auction-stock-opportunities":
			_, _ = w.Write([]byte(`{"code":0,"data":{"timestamp":1793000000000,"trade_date":"2026-12-25",` +
				`"mode":"auction","pagination":{"page":1,"size":20,"total":1,"has_next":false},` +
				`"item":[{"thscode":"600519.SH","warn_type":"limit_up","warn_name":"涨停",` +
				`"warn_timestamp":1793000000000,"bid_price":10.0,"bid_change_ratio":2.0,` +
				`"bid_amount":1000.0,"previous_amount":500.0,"bid_volume":100.0,"previous_volume":50.0,` +
				`"explain":"explain","grade":"A","related_block":"白酒"}]}}`))
		case "/api/a-share/auction/short-term-benchmark":
			_, _ = w.Write([]byte(`{"code":0,"data":{"timestamp":1793000000000,"date":"2026-12-25",` +
				`"date_ms":1793000000000,"item":[{"thscode":"600519.SH","ticker":"600519",` +
				`"name":"贵州茅台","auction_pct":1.2,"tags":["白酒"]}]}}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	})
	db := newPoolTestDB(t)
	buf := captureLog(t)
	if err := cmdHithinkSyncAuctionResearch(c, db, fuyaoAuctionOpts{dateF: "20261225"}); err != nil {
		t.Fatalf("auction-research 应成功: %v log=%s", err, buf.String())
	}
	count := func(table string) int64 {
		rows, err := db.QueryRows(`SELECT COUNT(*) AS c FROM ` + table)
		if err != nil || len(rows) != 1 {
			t.Fatalf("count %s: %v rows=%v", table, err, rows)
		}
		switch v := rows[0]["c"].(type) {
		case int64:
			return v
		case int:
			return int64(v)
		default:
			t.Fatalf("count %s 类型异常: %T", table, rows[0]["c"])
			return 0
		}
	}
	if n := count("ths_auction_research"); n != 1 {
		t.Fatalf("ths_auction_research 应 1 行，got=%d", n)
	}
	if n := count("ths_auction_benchmark"); n != 1 {
		t.Fatalf("ths_auction_benchmark 应 1 行，got=%d", n)
	}
	for _, table := range []string{
		"ths_tickers", "ths_index_catalog", "ths_index_members",
		"ths_fin_income", "ths_fin_balance", "ths_fin_cashflow",
		"ths_notice", "ths_flash", "ths_stock_news_daily", "ths_stock_news_risk",
		"ths_limit_up_stats_daily", "ths_hot_rank_daily",
	} {
		if n := count(table); n != 0 {
			t.Fatalf("auction-research 不得写 %s，got=%d", table, n)
		}
	}
	var leaked []string
	_ = filepath.Walk(dataDir, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			leaked = append(leaked, path)
		}
		return nil
	})
	if len(leaked) != 0 {
		t.Fatalf("auction-research 不得在数据目录产生运行态文件: %v", leaked)
	}
	if !strings.Contains(buf.String(), "FUYAO_AUCTION_RESEARCH_OK") {
		t.Fatalf("缺 FUYAO_AUCTION_RESEARCH_OK: %s", buf.String())
	}
}

// TestFuyaoHotRowsFromList 验证热榜行构造：source 原样、rank_change 缺失不补 0、空 timestamp 留 NULL。
func TestFuyaoHotRowsFromList(t *testing.T) {
	rank := int64(5)
	resp := &data.HithinkHotListResp{Item: []data.HithinkHotRankItem{
		{Thscode: "600519.SH", Rank: &rank},
		{Thscode: "  ", Rank: &rank},
	}}
	rows := fuyaoHotRowsFromList(resp, "20261224", "hot24", "20261225")
	if len(rows) != 1 || rows[0].Day != "20261224" || rows[0].Source != "hot24" ||
		rows[0].Rank != 5 || rows[0].RankChange != nil || rows[0].SampleTs != nil {
		t.Fatalf("热榜行构造异常: %+v", rows)
	}
	resp.Timestamp = 1793000000000
	rows = fuyaoHotRowsFromList(resp, "20261224", "skyrocket_day", "20261225")
	if len(rows) != 1 || rows[0].SampleTs == nil || *rows[0].SampleTs != 1793000000000 {
		t.Fatalf("sample_ts 透传异常: %+v", rows)
	}
	if got := fuyaoHotRowsFromList(nil, "20261224", "hot24", "20261225"); got != nil {
		t.Fatalf("nil 响应应返回 nil: %+v", got)
	}
}
