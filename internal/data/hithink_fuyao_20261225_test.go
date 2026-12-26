// hithink_fuyao_20261225_test.go — Fuyao 方案（docs/PLAN_FUYAO_SANDBOX_OPTIMIZATION_20261225.md）
// 同花顺客户端测试：批次 0 的 HTTP 429 精确分类（rate_limited / daily_limited）、业务错误码、
// 解析失败不吞错，以及批次 A 的 ticker 元数据 / 指数目录 / 成分 / 个股反查分页与字段。
package data

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newFuyaoTestClient 构造指向桩服务的 HithinkClient（不限速，测试结束恢复 BaseURL）。
func newFuyaoTestClient(t *testing.T, h http.Handler) (*HithinkClient, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	old := HithinkBaseURL
	HithinkBaseURL = srv.URL
	t.Setenv(HithinkAPIKeyEnv, "test-key")
	c, err := NewHithinkClient()
	if err != nil {
		srv.Close()
		HithinkBaseURL = old
		t.Fatalf("NewHithinkClient: %v", err)
	}
	c.limiter = newHithinkLimiter(10000)
	t.Cleanup(func() {
		srv.Close()
		HithinkBaseURL = old
	})
	return c, srv
}

// TestHithink429ExactClassification 验证 429 先按 HTTP 状态码分类：
// 标准信封 message 或非标准 body 在 trim 后精确等于 daily_limited → ErrHithinkDailyLimited；
// 其余 429 → ErrHithinkRateLimited；不做中文关键词/子串猜测。
func TestHithink429ExactClassification(t *testing.T) {
	cases := []struct {
		name string
		body string
		want error
	}{
		{"envelope_rate_limited", `{"code":4001,"message":"rate_limited"}`, ErrHithinkRateLimited},
		{"envelope_daily_limited", `{"code":4001,"message":"daily_limited"}`, ErrHithinkDailyLimited},
		{"envelope_daily_limited_padded", `{"code":4001,"message":"  daily_limited  "}`, ErrHithinkDailyLimited},
		{"plain_body_daily_limited", `daily_limited`, ErrHithinkDailyLimited},
		{"plain_body_daily_limited_padded", "  daily_limited\n", ErrHithinkDailyLimited},
		{"json_string_daily_limited", `"daily_limited"`, ErrHithinkDailyLimited},
		{"plain_body_rate_limited", `rate_limited`, ErrHithinkRateLimited},
		{"envelope_no_code_daily_limited", `{"message":"daily_limited"}`, ErrHithinkDailyLimited},
		{"substring_not_daily", `{"code":4001,"message":"daily_limited_v2"}`, ErrHithinkRateLimited},
		{"chinese_keyword_not_daily", `{"code":4001,"message":"日限额已用完"}`, ErrHithinkRateLimited},
		{"unparseable_429_is_rate", `<html>too many</html>`, ErrHithinkRateLimited},
		{"standard_4001_no_daily", `{"code":4001,"message":"freq"}`, ErrHithinkRateLimited},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetThrottleForTest(t)
			var hits int32
			c, _ := newFuyaoTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&hits, 1)
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(tc.body))
			}))
			_, got := c.Snapshot([]string{"600519.SH"})
			if !errors.Is(got, tc.want) {
				t.Fatalf("body=%q want=%v got=%v", tc.body, tc.want, got)
			}
			// get() 不做自动重试循环：一次调用只打上游一次。
			if n := atomic.LoadInt32(&hits); n != 1 {
				t.Fatalf("get() 不得自动重试：hits=%d", n)
			}
		})
	}
}

// TestHithink429QuotaObserved 验证两类 429 都按配额信号喂给节流 registry（不降档、开冷却）。
func TestHithink429QuotaObserved(t *testing.T) {
	for _, body := range []string{`{"code":4001,"message":"rate_limited"}`, `{"code":4001,"message":"daily_limited"}`} {
		resetThrottleForTest(t)
		c, _ := newFuyaoTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(body))
		}))
		_, got := c.Snapshot([]string{"600519.SH"})
		if got == nil {
			t.Fatalf("429 应返回错误 body=%s", body)
		}
		Throttle().mu.Lock()
		u := Throttle().scopes[hithinkScope]
		var until time.Time
		var rl429, tier int
		if u != nil {
			until = u.until
			rl429 = int(u.rl429)
			tier = u.tier
		}
		Throttle().mu.Unlock()
		if u == nil || rl429 != 1 || until.IsZero() {
			t.Fatalf("429 必须按 HTTP 配额读数(429)并开冷却 body=%s: rl429=%d until=%v", body, rl429, until)
		}
		// 429 属配额信号：只降 rate/burst、开冷却，绝不降档。
		if tier != int(TierNormal) {
			t.Fatalf("429 不得 setTierLocked 降档: tier=%d", tier)
		}
	}
}

// TestHithinkBusinessErrorsAndParseFailure 验证非 429 业务码分类与 JSON 解析失败不吞错。
func TestHithinkBusinessErrorsAndParseFailure(t *testing.T) {
	cases := []struct {
		name string
		code int
		body string
		want error
	}{
		{"code_4001", 200, `{"code":4001,"message":"rate"}`, ErrHithinkRateLimited},
		{"code_2001", 200, `{"code":2001,"message":"auth"}`, ErrHithinkAuth},
		{"code_2003", 200, `{"code":2003,"message":"perm"}`, ErrHithinkForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetThrottleForTest(t)
			c, _ := newFuyaoTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(tc.body))
			}))
			_, got := c.Snapshot([]string{"600519.SH"})
			if !errors.Is(got, tc.want) {
				t.Fatalf("want=%v got=%v", tc.want, got)
			}
		})
	}

	// 1002/1004 等参数/协议业务错误：返回明确 error（包含 code），绝不吞成空数据。
	for _, code := range []int{1002, 1004} {
		resetThrottleForTest(t)
		c, _ := newFuyaoTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"code":` + strconv.Itoa(code) + `,"message":"bad param"}`))
		}))
		out := &HithinkSnapshot{}
		got := c.get("/api/a-share/prices/snapshot", nil, out)
		if got == nil || !strings.Contains(got.Error(), "code="+strconv.Itoa(code)) {
			t.Fatalf("code=%d 应返回明确业务 error，got=%v", code, got)
		}
	}

	// 非 429 的非法 JSON 必须返回解析失败 error。
	resetThrottleForTest(t)
	c, _ := newFuyaoTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`not-json`))
	}))
	if err := c.get("/api/a-share/prices/snapshot", nil, &HithinkSnapshot{}); err == nil || !strings.Contains(err.Error(), "解析失败") {
		t.Fatalf("非法 JSON 必须返回解析失败 error，got=%v", err)
	}
}

// TestFuyaoDayFromMsBeijing 验证毫秒戳转北京日（固定 UTC+8，与 UTC 宿主机日期不同时换日）。
func TestFuyaoDayFromMsBeijing(t *testing.T) {
	// 2024-12-30T16:00:00Z == 2024-12-31 00:00:00 北京时间（UTC 仍是 12-30）。
	const ms int64 = 1735574400000
	if got := FuyaoDayFromMs(ms); got != "20241231" {
		t.Fatalf("北京日应为 20241231，got=%q", got)
	}
	if got := FuyaoDayDashFromMs(ms); got != "2024-12-31" {
		t.Fatalf("北京日横线应为 2024-12-31，got=%q", got)
	}
	for _, bad := range []int64{0, -1, 1, 4102444800001} {
		if FuyaoDayFromMs(bad) != "" || FuyaoDayDashFromMs(bad) != "" {
			t.Fatalf("越界/非正毫秒应返回空串: %d", bad)
		}
	}
}

// TestTickersListPagination 验证 tickers/list 按 len(item)<limit 终止、offset 递增、null 字段保留。
func TestTickersListPagination(t *testing.T) {
	resetThrottleForTest(t)
	var offsets []string
	c, _ := newFuyaoTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/meta/tickers/list" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if r.URL.Query().Get("asset_type") != "a-share" {
			t.Errorf("asset_type=%q", r.URL.Query().Get("asset_type"))
		}
		limit := r.URL.Query().Get("limit")
		if limit != "1000" {
			t.Errorf("limit=%q", limit)
		}
		off := r.URL.Query().Get("offset")
		offsets = append(offsets, off)
		var b strings.Builder
		b.WriteString(`{"code":0,"data":{"timestamp":1735574400000,"item":[`)
		n := 1000
		if off != "0" {
			n = 1
		}
		for i := 0; i < n; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			if off == "0" && i == 0 {
				b.WriteString(`{"thscode":"600519.SH","ticker":"600519","name":"贵州茅台","exchange":"SH","asset_type":"a-share","currency":"CNY","list_date":"2001-08-27","end_date":null,"last_trade_date":null,"last_delivery_date":null}`)
			} else {
				b.WriteString(`{"thscode":"000001.SZ","ticker":"000001","name":"平安银行","exchange":"SZ","asset_type":"a-share","currency":"CNY","list_date":"1991-04-03"}`)
			}
		}
		b.WriteString(`]}}`)
		_, _ = w.Write([]byte(b.String()))
	}))
	items, err := c.TickersList(context.Background(), "a-share")
	if err != nil {
		t.Fatalf("TickersList: %v", err)
	}
	if len(items) != 1001 {
		t.Fatalf("应翻两页得 1001 条，got=%d", len(items))
	}
	if len(offsets) != 2 || offsets[0] != "0" || offsets[1] != "1000" {
		t.Fatalf("offset 分页异常: %v", offsets)
	}
	if items[0].ThsCode != "600519.SH" || items[0].ListDate == nil || *items[0].ListDate != "2001-08-27" {
		t.Fatalf("首条解析异常: %+v", items[0])
	}
	if items[0].EndDate != nil || items[0].LastTradeDate != nil {
		t.Fatalf("null 字段应保持 nil: %+v", items[0])
	}
}

// TestIndexCatalogAndConstituents 验证目录（无分页、tag 显式）与单指数成分接口。
func TestIndexCatalogAndConstituents(t *testing.T) {
	resetThrottleForTest(t)
	var sawCatalogTag, sawConstituent string
	c, _ := newFuyaoTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/a-share-index/catalog/ths-index-list":
			sawCatalogTag = r.URL.Query().Get("tag")
			_, _ = w.Write([]byte(`{"code":0,"data":{"timestamp":1,"item":[{"thscode":"881101","name":"白酒"}]}}`))
		case "/api/a-share-index/constituents/ths-stock-list":
			sawConstituent = r.URL.Query().Get("thscode")
			_, _ = w.Write([]byte(`{"code":0,"data":{"timestamp":1,"item":[{"thscode":"600519.SH","ticker":"600519","name":"贵州茅台"}]}}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	cat, err := c.IndexCatalog(context.Background(), "industry")
	if err != nil || len(cat) != 1 || cat[0].ThsCode != "881101" || cat[0].Name != "白酒" {
		t.Fatalf("目录解析异常: %+v err=%v", cat, err)
	}
	if sawCatalogTag != "industry" {
		t.Fatalf("catalog tag=%q", sawCatalogTag)
	}
	cons, err := c.IndexConstituents(context.Background(), "881101")
	if err != nil || len(cons) != 1 || cons[0].ThsCode != "600519.SH" || cons[0].Name != "贵州茅台" {
		t.Fatalf("成分解析异常: %+v err=%v", cons, err)
	}
	if sawConstituent != "881101" {
		t.Fatalf("constituent thscode=%q", sawConstituent)
	}
	if _, err := c.IndexConstituents(context.Background(), " "); err == nil {
		t.Fatal("空 indexCode 应报错")
	}
}

// TestStockIndexMemberships 验证个股反查 ≤100 只、type 大小写原样传参、index_list 解析。
func TestStockIndexMemberships(t *testing.T) {
	resetThrottleForTest(t)
	var sawCodes, sawType string
	c, _ := newFuyaoTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-share-index/constituents/ths-index-list-by-stock" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		sawCodes = r.URL.Query().Get("thscode")
		sawType = r.URL.Query().Get("type")
		_, _ = w.Write([]byte(`{"code":0,"data":{"timestamp":1,"item":[{"thscode":"600519.SH","index_list":[{"thscode":"881101","name":"白酒","type":"industry"}]}]}}`))
	}))
	got, err := c.StockIndexMemberships(context.Background(), []string{"600519.SH"}, "industry")
	if err != nil || len(got) != 1 || len(got[0].IndexList) != 1 || got[0].IndexList[0].Type != "industry" {
		t.Fatalf("反查解析异常: %+v err=%v", got, err)
	}
	if sawCodes != "600519.SH" || sawType != "industry" {
		t.Fatalf("参数异常 codes=%q type=%q", sawCodes, sawType)
	}
	// type 省略时不传该 query 参数
	if _, err := c.StockIndexMemberships(context.Background(), []string{"600519.SH"}, ""); err != nil {
		t.Fatalf("type 空串应允许: %v", err)
	}
	if sawType != "" {
		t.Fatalf("type 空串不应上送: %q", sawType)
	}
	// 超过 100 只必须本地拒绝（不请求上游）
	over := make([]string, 101)
	for i := range over {
		over[i] = "600519.SH"
	}
	if _, err := c.StockIndexMemberships(context.Background(), over, ""); err == nil {
		t.Fatal(">100 只应报错")
	}
	_ = sawCodes
}

// TestHithinkTimelineNumericType 验证 timeline items[].type 实响应为数字时也能反序列化。
func TestHithinkTimelineNumericType(t *testing.T) {
	var resp HithinkTimelineResp
	err := json.Unmarshal([]byte(`{"items":[{"id":"t1","type":1,"title":"a"},{"id":"t2","type":"2","title":"b"},{"id":"t3","type":null,"title":"c"}],"has_more":false}`), &resp)
	if err != nil {
		t.Fatalf("timeline 数字/字符串/null type 反序列化失败: %v", err)
	}
	if len(resp.Items) != 3 || string(resp.Items[0].Type) != "1" || string(resp.Items[1].Type) != "2" || string(resp.Items[2].Type) != "" {
		t.Fatalf("type 解析异常: %+v", resp.Items)
	}
}
