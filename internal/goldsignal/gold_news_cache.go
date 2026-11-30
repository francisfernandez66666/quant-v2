// gold_news_cache.go — 黄金信号专属的财联社新闻缓存（§GOLD-LINKAGE）。
//
// 不动 data.GetCLSNews：newsagent 的取数与记账路径保持 diversity 原样，
// 缓存只在黄金侧生效，避免 source_status 计数虚高。口径仿 data/source.go
// RefreshIPOCalendar：TTL 快检 → single-flight → 锁外取数 → 失败负缓存 → 指针换装。
// English: gold-only CLS news cache; no edits to data-layer news paths.
package goldsignal

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"quant-trading-v2/internal/data"
)

const (
	clsNewsTTL    = 5 * time.Second  // 与 market.go quoteTTL 同档
	clsNewsNegTTL = 60 * time.Second // 失败后的负缓存窗口
	clsNewsLimit  = 20               // 与 newsagent 现有调用同量
)

// newsCache 持有最近一份成功取回的新闻快照；零值不可用，须经 newNewsCache 构造。
type newsCache struct {
	fetch      func(context.Context) ([]data.NewsItem, error)
	mu         sync.Mutex
	cache      []data.NewsItem
	at         time.Time
	refreshing atomic.Bool
}

// newNewsCache 以 MarketAPI 为取数源构造缓存；market 为 nil 时 Get 直接返回降级空值。
func newNewsCache(market *data.MarketAPI) *newsCache {
	c := &newsCache{}
	if market != nil {
		c.fetch = func(ctx context.Context) ([]data.NewsItem, error) {
			return market.GetCLSNews(clsNewsLimit)
		}
	}
	return c
}

// Get 返回 TTL 内的缓存快照；缓存失效时 single-flight 取数，
// 失败或空结果保留上一份 last-known-good 并做负缓存，绝不以空数组冒充「无新闻」。
func (c *newsCache) Get(ctx context.Context) ([]data.NewsItem, error) {
	if c == nil || c.fetch == nil {
		return nil, nil
	}
	now := time.Now()
	c.mu.Lock()
	if len(c.cache) > 0 && now.Sub(c.at) < clsNewsTTL {
		out := append([]data.NewsItem(nil), c.cache...)
		c.mu.Unlock()
		return out, nil
	}
	if !c.at.IsZero() && now.Sub(c.at) < clsNewsNegTTL {
		out := append([]data.NewsItem(nil), c.cache...)
		c.mu.Unlock()
		return out, nil
	}
	c.mu.Unlock()

	if !c.refreshing.CompareAndSwap(false, true) {
		// 并发轮次共用上一份快照，不放大上游请求。
		c.mu.Lock()
		out := append([]data.NewsItem(nil), c.cache...)
		c.mu.Unlock()
		return out, nil
	}
	defer c.refreshing.Store(false)

	items, err := c.fetch(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil || len(items) == 0 {
		// 失败/空结果：保留旧缓存，把 at 回拨到「距负缓存过期只剩 60s」。
		c.at = time.Now().Add(clsNewsTTL - clsNewsNegTTL)
		return append([]data.NewsItem(nil), c.cache...), err
	}
	c.cache = items
	c.at = time.Now()
	return append([]data.NewsItem(nil), c.cache...), nil
}
