// fuyao_news_score_budget_test.go — 福耀新闻评分器 LLM 预算闸测试（§FUYAO-NEWS 复核修正）。
package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/llm"
)

// TestFuyaoNewsScorerLLMBudget 验证单次运行 LLM 次数/时间预算耗尽后降级规则且不继续打上游。
func TestFuyaoNewsScorerLLMBudget(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","created":1,"model":"stub","choices":[{"index":0,"message":{"role":"assistant","content":"{\"neg\":true,\"abs_score\":0.8}"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()
	client := llm.New(llm.Config{APIKey: "test-key", APIURL: srv.URL, Model: "stub-model", Streaming: false})

	// 1) 次数上限=2：前 2 条走 LLM，第 3 条起走规则且上游命中不再增长；key 缓存不重复计费。
	sc := &fuyaoNewsScorer{
		llmClient: client, model: "stub-model", cache: map[string]fuyaoNewsScore{},
		maxLLMCalls: 2, llmBudget: 5 * time.Second, llmDeadline: cntime.Now().Add(5 * time.Second),
	}
	r1 := sc.Score("k1", "公司被立案", "")
	r2 := sc.Score("k2", "收到警示函", "")
	r3 := sc.Score("k3", "公司被立案调查", "")
	if r1.Src != "llm" || r2.Src != "llm" {
		t.Fatalf("前两条应走 LLM: r1=%+v r2=%+v", r1, r2)
	}
	if r3.Src != "rule" || !r3.Neg {
		t.Fatalf("超次数上限应降级规则且仍识别负面词: %+v", r3)
	}
	_ = sc.Score("k1", "公司被立案", "")
	if got := hits.Load(); got != 2 {
		t.Fatalf("缓存命中不应再调 LLM: hits=%d", got)
	}

	// 2) 时间预算已过：即使 maxLLMCalls 未用尽也直接走规则。
	sc2 := &fuyaoNewsScorer{
		llmClient: client, model: "stub-model", cache: map[string]fuyaoNewsScore{},
		maxLLMCalls: 100, llmBudget: time.Second, llmDeadline: cntime.Now().Add(-time.Second),
	}
	r4 := sc2.Score("k4", "公司被立案", "")
	if r4.Src != "rule" || hits.Load() != 2 {
		t.Fatalf("时间预算已过应直接走规则: r4=%+v hits=%d", r4, hits.Load())
	}
	// 3) llmClient=nil 纯规则路径不 panic。
	sc3 := &fuyaoNewsScorer{cache: map[string]fuyaoNewsScore{}, maxLLMCalls: 5}
	r5 := sc3.Score("", "普通经营动态", "")
	if r5.Src != "rule" || r5.Neg {
		t.Fatalf("纯规则中性文本应 Neg=false Src=rule: %+v", r5)
	}
}
