// hithink_fuyao_20261225_test.go — 福耀（fuyao）同步链路测试（批次 0/A/B/C/D）。
//
// 口径（docs/PLAN_FUYAO_SANDBOX_OPTIMIZATION_20261225.md §2.3/§3）：
//   - 新 kind 分派与公共 flags（--codes-file/--from-runtime/--api-batch/--period/--limit/
//     --include-hour）存在，顶层不注册 --codes，既有 --batch 不被占用；
//   - news-notice 必须显式代码池（--codes-file 或 --from-runtime），无池明确失败；
//   - fin-statements 每日增量分支（report_date_ms 披露日语义已核实后启用）筛选缺口票；
//   - fuyao-eod 遇 daily_limited 立即中止后续步骤（不自动重试）；
//   - auction-research 只写研究表（ths_auction_research/ths_auction_benchmark），不写其他表。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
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
		"920061":    "920061.BJ",
		"920061.BJ": "920061.BJ",
		"600519.SH": "600519.SH",
		"000001SZ":  "000001.SZ",
	}
	for in, want := range cases {
		if got := fuyaoThsCode(in); got != want {
			t.Fatalf("fuyaoThsCode(%q)=%q want %q", in, got, want)
		}
	}
}

// TestFuyaoIntersectActiveCodes 验证候选池与在市白名单求交（裸码/带后缀双侧归一、剔退市/ETF、保序去重、空白名单回退）。
func TestFuyaoIntersectActiveCodes(t *testing.T) {
	active := []string{"600519.SH", "000001.SZ", "920061.BJ"}
	// 财报增量候选为裸 6 位码，新闻池为带后缀 thscode：两侧都必须正确匹配。
	got := fuyaoIntersectActiveCodes([]string{"600519", "518880", "002002", "000001.SZ", "600519.SH", "920061"}, active)
	want := []string{"600519.SH", "000001.SZ", "920061.BJ"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("求交结果不符: got=%v want=%v", got, want)
	}
	fallback := fuyaoIntersectActiveCodes([]string{"600519", "000001.SZ", "600519.SH"}, nil)
	if strings.Join(fallback, ",") != "600519.SH,000001.SZ" {
		t.Fatalf("空白名单应回退原池并去重: got=%v", fallback)
	}
	if empty := fuyaoIntersectActiveCodes(nil, active); len(empty) != 0 {
		t.Fatalf("空候选池应返回空: got=%v", empty)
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

// TestFuyaoFinIncrementalCandidates 验证 report_date_ms 核实后每日财报增量筛选纯函数。
func TestFuyaoFinIncrementalCandidates(t *testing.T) {
	if !fuyaoFinReportDateVerified {
		t.Fatal("fuyaoFinReportDateVerified 应为 true（披露日已与公告日期交叉核实）")
	}
	if got := fuyaoFinExpectedQuarterEnd("20261226"); got != "20260930" {
		t.Fatalf("20261226 应入库季末=20260930，got=%q", got)
	}
	if got := fuyaoFinExpectedQuarterEnd("20261113"); got != "20260630" {
		t.Fatalf("20261113 应入库季末=20260630，got=%q", got)
	}
	msOct31 := time.Date(2026, 10, 31, 12, 0, 0, 0, cntime.Loc).UnixMilli()
	msRecent := time.Date(2026, 12, 24, 12, 0, 0, 0, cntime.Loc).UnixMilli()
	states := map[string]store.ThsFinIncomeLatestState{
		"600519.SH": {MaxReportDateMs: msOct31, MaxPeriodEnd: "20260930"},
		"000001.SZ": {MaxReportDateMs: msOct31, MaxPeriodEnd: "20260630"},
		"002594.SZ": {MaxReportDateMs: msRecent, MaxPeriodEnd: "20260930"},
	}
	codes := []string{"600519", "000001.SZ", "300750.SZ", "002594.SZ", "600519.SH"}
	got := fuyaoFinIncrementalPick(codes, states, "20261226")
	want := []string{"000001.SZ", "002594.SZ", "300750.SZ"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("增量缺口筛选不符: got=%v want=%v", got, want)
	}
}

// TestFuyaoSyncRetryBackoff 验证同步层退避：daily_limited 不重试、节流冷却睡至恢复、普通错误直接返回、ctx 取消可中断。
func TestFuyaoSyncRetryBackoff(t *testing.T) {
	buf := captureLog(t)
	calls := 0
	err := fuyaoSyncRetry(context.Background(), func() error {
		calls++
		return data.ErrHithinkDailyLimited
	})
	if !errors.Is(err, data.ErrHithinkDailyLimited) || calls != 1 {
		t.Fatalf("daily_limited 不应重试: calls=%d err=%v", calls, err)
	}
	calls = 0
	plainErr := errors.New("plain")
	err = fuyaoSyncRetry(context.Background(), func() error { calls++; return plainErr })
	if !errors.Is(err, plainErr) || calls != 1 {
		t.Fatalf("普通错误不应重试: calls=%d err=%v", calls, err)
	}
	// ErrThrottled Until 已过 → 最小等待 200ms 后重试成功。
	calls = 0
	err = fuyaoSyncRetry(context.Background(), func() error {
		calls++
		if calls == 1 {
			return &data.ErrThrottled{Scope: "hithink", Until: cntime.Now().Add(-time.Second)}
		}
		return nil
	})
	if err != nil || calls != 2 {
		t.Fatalf("节流恢复后应重试成功: calls=%d err=%v", calls, err)
	}
	// 持续 rate_limited 时 ctx 取消应中断 2s 退避计时器。
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	calls = 0
	err = fuyaoSyncRetry(ctx, func() error { calls++; return data.ErrHithinkRateLimited })
	if !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
		t.Fatalf("ctx 取消应中断退避: calls=%d err=%v", calls, err)
	}
	if !strings.Contains(buf.String(), "FUYAO_SYNC_RETRY") {
		t.Fatalf("缺 FUYAO_SYNC_RETRY 日志: %s", buf.String())
	}
}

// TestFuyaoFlashStockCodes 验证快讯 tags 归属与标题前缀/显式代码确定性兜底。
func TestFuyaoFlashStockCodes(t *testing.T) {
	poolByBare := map[string]string{"600519": "600519.SH", "000001": "000001.SZ"}
	nameToCode := map[string]string{"贵州茅台": "600519.SH", "平安银行": "000001.SZ"}
	sp := func(s string) *string { return &s }
	cases := []struct {
		name  string
		title string
		tags  string
		want  string
	}{
		{"tags_code", "收盘简评", `["600519"]`, "600519.SH"},
		{"tags_board_only_title_colon", "贵州茅台：三季报营收增长", `["A股"]`, "600519.SH"},
		{"bracket_prefix", "【平安银行】获北向增持", `["公告"]`, "000001.SZ"},
		{"explicit_code_in_title", "600519.SH 盘中异动拉升", `["异动"]`, "600519.SH"},
		{"unknown_prefix_not_matched", "某未知公司：公告", `["A股"]`, ""},
	}
	for _, tc := range cases {
		item := data.HithinkFlashItem{Title: sp(tc.title)}
		if tc.tags != "" {
			item.Tags = []json.RawMessage{json.RawMessage(tc.tags)}
		}
		got := strings.Join(fuyaoFlashStockCodes(item, poolByBare, nameToCode), ",")
		if got != tc.want {
			t.Fatalf("%s: got=%q want=%q", tc.name, got, tc.want)
		}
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

// TestFuyaoRuleNewsScore 验证确定性规则降级评分：负面词命中判负且分数有界，无命中不判负。
func TestFuyaoRuleNewsScore(t *testing.T) {
	pos := fuyaoRuleNewsScore("关于公司收到立案告知书的公告", "")
	if !pos.Neg || pos.AbsScore <= 0 || pos.AbsScore > 1 || pos.Src != "rule" || pos.ModelVersion != nil {
		t.Fatalf("负面规则分异常: %+v", pos)
	}
	neutral := fuyaoRuleNewsScore("关于召开股东大会的通知", "会议时间地点")
	if neutral.Neg || neutral.AbsScore != 0 || neutral.Src != "rule" {
		t.Fatalf("中性不应判负: %+v", neutral)
	}
	strong := fuyaoRuleNewsScore("公司被立案调查且涉嫌财务造假，可能退市", "")
	if strong.AbsScore < pos.AbsScore || strong.AbsScore > 1 {
		t.Fatalf("多命中应更重且有界: pos=%v strong=%v", pos.AbsScore, strong.AbsScore)
	}
}

// TestFuyaoNewsNoticePipeline 验证 news-notice 全链接线：
// 公告/快讯/个股分时/异动四源 → ths_notice/ths_flash/ths_stock_news_daily/
// ths_stock_news_risk/ths_stock_news_detail，且快讯归属只认 tags、负向分落风险表。
func TestFuyaoNewsNoticePipeline(t *testing.T) {
	fuyaoNoThrottle(t)
	dataDir := t.TempDir()
	t.Setenv("QUANT_DATA_DIR", dataDir)
	t.Setenv("LLM_API_KEY", "")
	t.Setenv("LLM_API_KEYS", "")
	today := fuyaoTodayCompact()
	todayDash := fuyaoCompactToDash(today)
	nowMs := cntime.Now().UnixMilli()
	c, _ := fuyaoStubClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/news/notice/list":
			_, _ = w.Write([]byte(`{"code":0,"data":{"items":[{"seq":"101","title":"关于公司被立案调查的公告","date":"` + todayDash + `","type":"重大事项"}],"total":1,"next_ctime":"0"}}`))
		case "/api/news/notice/detail":
			_, _ = w.Write([]byte(`{"code":0,"data":{"seq":"101","title":"关于公司被立案调查的公告","summary":{"notice_type":"重大事项","items":[{"title":"立案","content":"公司收到证监会立案告知书"}]},"monthly_report_interpretation":null}}`))
		case "/api/news/flash/list":
			if r.URL.Query().Get("tag_id") == "21103" {
				_, _ = w.Write([]byte(`{"code":0,"data":{"items":[{"id":"f1","seq":"9001","tag_id":"21103","title":"股东减持快讯","summary":"控股股东拟减持","tags":[{"id":"600519","name":"贵州茅台"}],"create_time_ms":` + jsonInt(nowMs) + `}]}}`))
			} else {
				_, _ = w.Write([]byte(`{"code":0,"data":{"items":[]}}`))
			}
		case "/api/news/stock/timeline-list":
			_, _ = w.Write([]byte(`{"code":0,"data":{"items":[{"id":"t1","title":"分时新闻","publish_time_ms":` + jsonInt(nowMs) + `}],"has_more":false,"offset":"end"}}`))
		case "/api/news/anomaly/analysis":
			_, _ = w.Write([]byte(`{"code":0,"data":{"items":[{"analysis_id":"a1","analysis_content":"异动解读"}],"was_truncated":false}}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	})
	db := newPoolTestDB(t)
	// 预置 ths_tickers 名称，验证快讯 tags 名称映射。
	if _, err := db.UpsertThsTickers([]store.ThsTickerRow{{
		TsCode: "600519.SH", Ticker: fuyaoStrPtr("600519"), Name: fuyaoStrPtr("贵州茅台"),
	}}); err != nil {
		t.Fatal(err)
	}
	cp := filepath.Join(t.TempDir(), "codes.txt")
	if err := os.WriteFile(cp, []byte("600519.SH\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	buf := captureLog(t)
	if err := cmdHithinkSyncNewsNotice(c, db, fuyaoNewsOpts{since: today, codesFile: cp, withDetail: true}); err != nil {
		t.Fatalf("news-notice 应成功: %v log=%s", err, buf.String())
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
	if n := count("ths_notice"); n != 1 {
		t.Fatalf("ths_notice 应 1 行 got=%d", n)
	}
	if n := count("ths_flash"); n != 1 {
		t.Fatalf("ths_flash 应 1 行 got=%d", n)
	}
	if n := count("ths_stock_news_daily"); n != 1 {
		t.Fatalf("ths_stock_news_daily 应 1 行 got=%d", n)
	}
	rows, err := db.QueryRows(`SELECT notice_cnt, flash_cnt, neg_cnt, src FROM ths_stock_news_daily WHERE day=? AND ts_code=?`, today, "600519.SH")
	if err != nil || len(rows) != 1 {
		t.Fatalf("daily 行查询异常: %v rows=%v", err, rows)
	}
	if fmt.Sprint(rows[0]["notice_cnt"]) != "1" || fmt.Sprint(rows[0]["flash_cnt"]) != "1" ||
		fmt.Sprint(rows[0]["neg_cnt"]) != "2" || fmt.Sprint(rows[0]["src"]) != "notice+flash" {
		t.Fatalf("daily 聚合异常: %v", rows[0])
	}
	riskRows, err := db.QueryRows(`SELECT abs_score, src, model_version, fetched_day FROM ths_stock_news_risk WHERE day=? AND ts_code=?`, today, "600519.SH")
	if err != nil || len(riskRows) != 1 {
		t.Fatalf("risk 行应 1 行: %v rows=%v", err, riskRows)
	}
	if riskRows[0]["src"] != "rule" || riskRows[0]["model_version"] != nil || riskRows[0]["fetched_day"] != today {
		t.Fatalf("risk src/model/fetched 异常: %v", riskRows[0])
	}
	if score, _ := riskRows[0]["abs_score"].(float64); score <= 0 || score > 1 {
		t.Fatalf("risk abs_score 越界: %v", riskRows[0]["abs_score"])
	}
	detailRows, err := db.QueryRows(`SELECT timeline_json, anomaly_json FROM ths_stock_news_detail WHERE day=? AND ts_code=?`, today, "600519.SH")
	if err != nil || len(detailRows) != 1 {
		t.Fatalf("detail 行应 1 行: %v rows=%v", err, detailRows)
	}
	if tl, _ := detailRows[0]["timeline_json"].(string); !strings.Contains(tl, `"t1"`) {
		t.Fatalf("timeline_json 缺内容: %v", detailRows[0]["timeline_json"])
	}
	if an, _ := detailRows[0]["anomaly_json"].(string); !strings.Contains(an, `"a1"`) {
		t.Fatalf("anomaly_json 缺内容: %v", detailRows[0]["anomaly_json"])
	}
}

// TestFuyaoHotRankTrendWiring 验证 --rank-trend 接线：日榜 TopN 抓近 7 日走势写 ths_hot_rank_trend。
func TestFuyaoHotRankTrendWiring(t *testing.T) {
	fuyaoNoThrottle(t)
	today := fuyaoTodayCompact()
	c, _ := fuyaoStubClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/a-share/special-data/hot-stock-list":
			_, _ = w.Write([]byte(`{"code":0,"data":{"timestamp":1793000000000,"item":[{"thscode":"600519.SH","ticker":"600519","name":"贵州茅台","rank":1,"heat":"100","rank_change":1,"rank_trend":"up"}]}}`))
		case "/api/a-share/special-data/skyrocket-list":
			_, _ = w.Write([]byte(`{"code":0,"data":{"timestamp":1793000000000,"item":[]}}`))
		case "/api/a-share/special-data/hot-stock-rank-trend":
			_, _ = w.Write([]byte(`{"code":0,"data":{"timestamp":1793000000000,"item":[{"thscode":"600519.SH","ticker":"600519","date":"` + fuyaoCompactToDash(today) + `","date_ms":1793000000000,"rank":3}]}}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	})
	db := newPoolTestDB(t)
	if err := cmdHithinkSyncHotRank(c, db, fuyaoHotOpts{rankTrend: true}); err != nil {
		t.Fatalf("hot-rank --rank-trend 应成功: %v", err)
	}
	rows, err := db.QueryRows(`SELECT rank FROM ths_hot_rank_trend WHERE ts_code=? AND day=?`, "600519.SH", today)
	if err != nil || len(rows) != 1 || fmt.Sprint(rows[0]["rank"]) != "3" {
		t.Fatalf("ths_hot_rank_trend 未写入: err=%v rows=%v", err, rows)
	}
}

func jsonInt(v int64) string { return fmt.Sprintf("%d", v) }

// TestFuyaoIsTradingDay 验证交易日历判定（紧凑/带横杠日期兼容）。
func TestFuyaoIsTradingDay(t *testing.T) {
	fuyaoNoThrottle(t)
	c, _ := fuyaoStubClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-share/calendar/trading-days" {
			w.WriteHeader(404)
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"item":[{"date":"20261225","date_ms":1792876800000},{"date":"2026-12-24","date_ms":1792790400000}]}}`))
	})
	ok1, err1 := fuyaoIsTradingDay(context.Background(), c, "20261225")
	ok2, err2 := fuyaoIsTradingDay(context.Background(), c, "20261226")
	if err1 != nil || err2 != nil || !ok1 || ok2 {
		t.Fatalf("交易日判定异常: ok1=%v ok2=%v err1=%v err2=%v", ok1, ok2, err1, err2)
	}
}
