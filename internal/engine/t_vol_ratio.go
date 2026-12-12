package engine

import (
	"log"
	"sync"
	"time"

	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/data"
)

// ── §W-09 个股量能门读数：折算量比 ─────────────────────────────────────────────
//
// 为什么必须复用 combat_agent.IntradayVolumeRatio 而不是就地写 `q.Volume / avg20`：
// 同一指标在本仓已有三处消费（momentum.go / sell_side.go / nwave.go），三处都依赖
// "按已流逝交易分钟折算"这个修正。自己写一份不折算的，结果是**上午的放量永远测不出来**
// （09:35 的累计量只有全日的零头，同一放量强度测出的量比约为 14:55 的 1/5）⇒ 门形同不设，
// 而且同一分钟两个读数互相矛盾，排障时无法判断哪个是真的。

const (
	// tVolRatioTTLOk 成功缓存 30 分钟：20 日均量盘中不变，5s 循环绝不逐轮打上游。
	tVolRatioTTLOk = 30 * time.Minute
	// tVolRatioTTLErr 失败缓存 60 秒。两个 TTL 必须不同，且**都要缓存**：
	// 失败也缓存 30 分钟 ⇒ 一次瞬时抖动让该票半天做不了 T；
	// 失败完全不缓存 ⇒ 源挂了就是 20 只票 × 每 5 秒一次 ≈ 每秒 4 次打上游。
	tVolRatioTTLErr = 60 * time.Second
	// tVolRatioAvgDays 均量取前 20 个交易日。
	tVolRatioAvgDays = 20
	// tVolRatioNeed 日 K 最少根数 = 均量窗口 + 1（最后一根可能是今日未完成 K，要剔掉）。
	tVolRatioNeed = tVolRatioAvgDays + 1
	// tVolMaxStaleDays 最新一根允许落后"上一交易日"的最大交易日数（§4.4：>5 判 stale）。
	// 用交易日而非自然日：长假 8 天只算 1~2 个交易日，按自然日会把正常休市误判成断更。
	tVolMaxStaleDays = 5
)

// tVolStale 判据：库里最新一根是否比"上一交易日"落后超过 5 个交易日（§4.4）。
//
// gap 用 TradingDaysUntil(latestDay, beforeDay) 算：从最新一根**之后**数到 beforeDay（含）的
// 交易日数。最新一根＝上一交易日时 gap=1（正常）；再往前 5 个交易日 gap=6（边界，仍放行）；
// gap>6 即"早于上一交易日 >5 个交易日" ⇒ 判 stale。用交易日而非自然日：长假 8 天只算 1~2
// 个交易日，按自然日会把正常休市误判成断更。
//
// 为什么单独成纯函数：stale 是**数据新鲜度**判据，与"有没有 20 根"正交；塞进取数分支会让
// 注入点测试必须同时造两份夹具才能覆盖。gap=-1 表示日期无法解析/倒挂，调用方按"不可信"处理
// （fail-closed，不拿坏日期冒充新鲜）。
func tVolStale(latestDay, beforeDay string) (bool, int) {
	if latestDay == "" || beforeDay == "" {
		return true, -1
	}
	gap := data.TradingDaysUntil(latestDay, beforeDay)
	if gap < 0 {
		return true, -1
	}
	return gap > tVolMaxStaleDays+1, gap
}

// tVolEntry 单票量比缓存条目。day 用于跨日丢弃——昨天的量比不能用来关今天的 T。
type tVolEntry struct {
	v   float64
	at  time.Time
	day string
	ok  bool
}

// tVolCache 量比缓存（按代码，成功/失败两个 TTL）。
type tVolCache struct {
	mu sync.Mutex
	m  map[string]tVolEntry
}

// newTVolCache 建量比缓存（map 非 nil）。
func newTVolCache() *tVolCache { return &tVolCache{m: map[string]tVolEntry{}} }

// get 命中返回 (值, 成功与否, true)；未命中返回 (0,false,false)。
// okTTL 由调用方按档位给出（成功腿可被加速）；失败腿恒用 tVolRatioTTLErr——负缓存不许被加速。
func (c *tVolCache) get(code, day string, now time.Time, okTTL time.Duration) (float64, bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, has := c.m[code]
	if !has || e.day != day {
		return 0, false, false
	}
	ttl := tVolRatioTTLErr
	if e.ok {
		ttl = okTTL
	}
	if now.Sub(e.at) >= ttl {
		return 0, false, false
	}
	return e.v, e.ok, true
}

// put 写一条缓存（成功/失败都写，ok 标记区分）。
//
// 失败也写是刻意的：量比读不到时上游多半在抖，不缓存会让同一票在 5s 循环里被反复重试，
// 把一次抖动放大成持续压力。失败项走 `tVolRatioTTLErr` 这个**固定**负缓存期，不参与加速
// （否则"惩罚"会被自己的 TTL 缩短，越失败越快重试）。
func (c *tVolCache) put(code, day string, now time.Time, v float64, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[code] = tVolEntry{v: v, at: now, day: day, ok: ok}
}

// tVolRatioOf 逐票折算量比：前 20 日均量（**剔除今日未完成 K 线**）→ IntradayVolumeRatio。
//
// ok=false 表示"读不到"（K 线链失败 / 根数不足 / 当日无量），调用方按**不过**处理，不当 0 用
// （volumeBlock 的 fail-closed 纪律：判据缺了就不能判"通过"）。
//
// 缓存按 code 落、跨日丢弃。成功与失败分开缓存（两个 TTL），理由见常量处注释。
// English: per-name time-prorated volume ratio with a split-TTL cache; ok=false means "unreadable".
func (e *Engine) tVolRatioOf(code string) (float64, bool) {
	// 走引擎统一时钟（SetClock），测试才能"跨日"而不依赖真实日期；生产默认 time.Now。
	now := e.nowTime()
	day := data.TradingDayDate(now)
	if e.tVolCache != nil {
		okTTL := e.throttleRegistry().TTL("db:tvol", tVolRatioTTLOk, 2*tVolRatioTTLOk, 3*tVolRatioTTLOk)
		if v, ok, hit := e.tVolCache.get(code, day, now, okTTL); hit {
			return v, ok
		}
	}
	v, ok := e.tVolRatioCompute(code, now, day)
	if e.tVolCache != nil {
		e.tVolCache.put(code, day, now, v, ok)
	}
	return v, ok
}

// tVolRatioCompute 真正取数：20 日均量**只读本地库**（2026-12-03 §LOCAL-DAILY-VOL）。
//
// 为什么不再打东财：20 日均量盘中不变，旧实现每票每 30 分钟一次 dc.GetKLine（东财首选），
// 是 12-02 单日 52,451 次限流等待的主力之一；本地 trading.db.daily 已有全量历史，
// 库内读把这条外呼降到零。读不到（库未接/行数不足/均量为 0）一律 false ⇒ 调用方按"不过"处理，
// 绝不回源东财补（那会把限流重新引回来）。
//
// 当日累计量仍取本轮快照（与 T 的其他读数同源，不另取一次网络快照）。
// English: the 20-day average volume now comes from the local daily table only; no EastMoney
// fallback by design (that is exactly the rate-limit path this batch removes).
func (e *Engine) tVolRatioCompute(code string, now time.Time, day string) (float64, bool) {
	e.mu.RLock()
	f := e.fetcher
	dailyFn := e.tDailyVolFn
	st := e.d1Store
	cumVolFn := e.tCumVolFn
	e.mu.RUnlock()

	var vols []float64
	var latestDay string
	if dailyFn != nil {
		// 测试注入点：返回 beforeDay 之前最近 n 个交易日的成交量（手），升序 + 最新一根日期。
		v, dayLatest, err := dailyFn(code, day, tVolRatioAvgDays)
		if err != nil {
			return 0, false
		}
		vols, latestDay = v, dayLatest
	} else {
		if st == nil {
			return 0, false // 研究库未接：判据缺失 ⇒ 不放行（不回源东财）
		}
		// 裸码 → 带后缀 ts_code：daily 表的主键形状是 600519.SH。
		ts := withSuffix(pureTsCode(code))
		v, err := st.RecentDailyVolumes(ts, day, tVolRatioAvgDays)
		if err != nil {
			return 0, false
		}
		vols = v
		latestDay, err = st.LatestDailyDateBefore(ts, day)
		if err != nil {
			return 0, false // 日期读不到 ⇒ 无法判新鲜度，fail-closed
		}
	}
	if len(vols) < tVolRatioAvgDays {
		// 新股/停牌复牌/库内缺行 ⇒ 不拿 10 根冒充"20 日均量"。
		return 0, false
	}
	if stale, gap := tVolStale(latestDay, day); stale {
		// 日更腿断了：20 根都在但都是上周的 —— 这种"看起来有数"最危险，必须落一行读数。
		log.Printf("[engine] §LOCAL-DAILY-VOL stale code=%s latest=%s day=%s gap=%d (fail-closed)",
			code, latestDay, day, gap)
		return 0, false
	}
	vols = vols[len(vols)-tVolRatioAvgDays:]
	var sum float64
	for _, v := range vols {
		sum += v
	}
	avg := sum / float64(len(vols))
	if avg <= 0 {
		return 0, false
	}
	// 当日累计量取本轮快照（与 T 的其他读数同源，不另取一次快照）。
	var cumVol float64
	if cumVolFn != nil {
		cumVol, _ = cumVolFn(code)
	} else if f != nil {
		if q := f.SnapshotQuote(code); q != nil {
			cumVol = q.Volume
		}
	}
	if cumVol <= 0 {
		return 0, false
	}
	return combat_agent.IntradayVolumeRatio(now, cumVol, avg), true
}
