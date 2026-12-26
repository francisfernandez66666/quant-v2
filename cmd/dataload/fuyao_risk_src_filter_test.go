// fuyao_risk_src_filter_test.go — §FUYAO-LLM-WIRING 阶段 0/1 来源过滤与覆盖率观测契约测试。
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFuyaoRiskSrcFilter 钉住热更风险名单只认 src=llm（零新增静态键）以及评分器预算/提示词口径。
func TestFuyaoRiskSrcFilter(t *testing.T) {
	root := filepath.Join("..", "..")
	script, err := os.ReadFile(filepath.Join(root, "scripts", "carrier_hot_reload_gz.py"))
	if err != nil {
		t.Fatalf("read hot reload script: %v", err)
	}
	hot := string(script)
	for _, tok := range []string{
		`src = "llm"`,
		`SELECT ts_code, abs_score, src FROM ths_stock_news_risk WHERE day=? AND src=?`,
		`FUYAO_RISK_SRC_FILTER day=%s src=%s threshold=%.2f rows=%d`,
	} {
		if !strings.Contains(hot, tok) {
			t.Fatalf("carrier_hot_reload_gz.py 缺来源过滤 token: %s", tok)
		}
	}
	src, err := os.ReadFile("fuyao_news_score.go")
	if err != nil {
		t.Fatalf("read fuyao_news_score.go: %v", err)
	}
	s := string(src)
	for _, tok := range []string{
		"fuyaoNewsLLMMaxCallsPerRun = 60",
		"fuyaoNewsLLMBudget         = 180 * time.Second",
		"中性、无实质影响或正面事件一律 neg=false, abs_score=0",
		"FUYAO_NEWS_SCORE_SRC src=llm n=%d",
		"FUYAO_NEWS_SCORE_SRC src=rule n=%d",
	} {
		if !strings.Contains(s, tok) {
			t.Fatalf("fuyao_news_score.go 缺 token: %s", tok)
		}
	}
}
