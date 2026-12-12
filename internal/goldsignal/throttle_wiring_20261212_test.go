// throttle_wiring_20261212_test.go — §ADAPTIVE-THROTTLE 黄金腿接线行为腿（2026-12-12 收尾轮）。
//
// 这条腿的 TTL（`dailyCacheTTL`）此前只被问、从未被喂：`sina:futures` 永远停在 Normal，
// 日K缓存永远是 10 分钟。观测点刻意放在 `Quote`（15s 轮询、无缓存）而不是 `Daily`
// （10 分钟缓存，命中一次根本没打上游）——用缓存命中刷 okStreak 会让 Fast 档凭空出现。
package goldsignal

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"quant-trading-v2/internal/data"
)

// stubTransport 把任意请求变成同一份固定响应（不碰网络）。
type stubTransport struct {
	body string
	err  error
}

// RoundTrip 实现 http.RoundTripper：err 非空时模拟传输层失败。
func (s stubTransport) RoundTrip(*http.Request) (*http.Response, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(s.body)),
		Header:     make(http.Header),
	}, nil
}

// sinaQuoteStubBody 一份能被 parseSinaQuotes 解析的最小响应（沪金 18 字段）。
const sinaQuoteStubBody = `var hq_str_nf_AU0="沪金,2026-12-12,0,0,0,0,0,0,500.00,0,499.00,0,0,0,0,0,0,2026-12-12";`

// TestSinaFuturesQuoteFeedsThrottle 20 次成功报价 ⇒ 该 scope 进 Fast 档。
//
// 断言的是"观测真的进了 registry"（档位变化），而不是 TTL 数值本身——
// TTL 数值由 data 包的 Normal 逐值锚与 Fast 行为腿各自锁着，这里只管接线有没有通。
func TestSinaFuturesQuoteFeedsThrottle(t *testing.T) {
	reg := data.Throttle()
	// 起点：本包内没有别的用例喂过这一格（读一下即可，不假设）。
	if tier := reg.TierOf(sinaFuturesScope); tier != data.TierNormal {
		t.Fatalf("用例起点档位 = %v，期望 Normal（夹具被别人污染了）", tier)
	}

	p := &SinaFuturesProvider{HTTPClient: &http.Client{Transport: stubTransport{body: sinaQuoteStubBody}}}
	for i := 0; i < 20; i++ { // 20 = data 包 throttleFastAfterOKs
		if _, err := p.Quote(context.Background(), SymbolAU0); err != nil {
			t.Fatalf("第 %d 次桩报价失败（用例前提不成立）: %v", i+1, err)
		}
	}
	if tier := reg.TierOf(sinaFuturesScope); tier != data.TierFast {
		t.Fatalf("20 次成功报价后档位 = %v，期望 Fast（观测没接上 registry，日K缓存永远不会缩短）", tier)
	}
}

// TestSinaFuturesQuoteFailureFeedsThrottle 传输层失败必须记故障（不是被静默吞掉）。
//
// 判据取"快照里这一格真的存在且 fail_streak>0"：`Quote` 有 6 个错误出口，
// 用具名返回 + defer 观测是为了不漏任何一个；这条用例只走其中一个（Do 失败），
// 其余出口由同一段 defer 覆盖，所以一条足够。
func TestSinaFuturesQuoteFailureFeedsThrottle(t *testing.T) {
	p := &SinaFuturesProvider{HTTPClient: &http.Client{Transport: stubTransport{err: io.ErrUnexpectedEOF}}}
	if _, err := p.Quote(context.Background(), SymbolAU0); err == nil {
		t.Fatal("桩 transport 返回错误时 Quote 必须失败")
	}
	for _, sc := range data.Throttle().Snapshot().Scopes {
		if sc.Scope != sinaFuturesScope {
			continue
		}
		if sc.FailStreak < 1 || sc.Fail < 1 {
			t.Fatalf("一次传输层失败后 fail_streak=%d fail=%d，期望都 ≥1（观测点漏了这个出口）",
				sc.FailStreak, sc.Fail)
		}
		return
	}
	t.Fatalf("快照里没有 %s 这一格：失败观测完全没进 registry", sinaFuturesScope)
}
