// market_index.go：自 market.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package data

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/metrics"
)

// ── 指数行情 ──

// GetIndexData 获取上证指数行情和全市场涨跌家数（对外入口，带 §LOW(SPOF) last-known-good 兜底）。
// 东财 push2 是本方法唯一上游（旧注释自认"无第二源，需补第二源"）：主链一旦失败，
// 整链原本无任何兜底、直接回 error。现补上：①成功轮次写 LKG 缓存；②失败轮次若 LKG 在
// indexLKGMaxAge 窗口内，回退上一份真实值并打「陈旧回退」告警（真实但旧 > 整段空白，
// 且告警可见不构成静默降级报成功）；③无 LKG 或超窗仍回 error，下游按缺失降级/弃权。
// §0926E2E-14 口径补充：涨跌家数两列自本批起为真实弃权——概况子请求失败时回 0/0
// （不再伪造 1500/1500 中性值）；err==nil 仅代表指数点位链路成功，不代表涨跌有数。
// English: public entry with a §LOW(SPOF) last-known-good fallback: successes refresh the
// cache; failures within indexLKGMaxAge serve the stale-but-real value with a loud warning;
// without cache (or too old) the error still propagates for downstream abstention.
// §0926E2E-14: breadth columns use TRUE abstention — 0/0 when the sub-request fails
// (the old fabricated 1500/1500 neutral default is removed); a nil error only certifies
// the index-price leg, never that up/down counts are present.
func (m *MarketAPI) GetIndexData() (indexPrice float64, ma20 float64, upCount, downCount int, err error) {
	indexPrice, ma20, upCount, downCount, err = m.getEastMoneyIndexData()
	if err == nil {
		m.indexLKGMu.Lock()
		m.indexLKG = &indexLKGEntry{indexPrice: indexPrice, ma20: ma20, up: upCount, down: downCount, at: time.Now()}
		m.indexLKGMu.Unlock()
		return indexPrice, ma20, upCount, downCount, nil
	}
	m.indexLKGMu.Lock()
	lkg := m.indexLKG
	m.indexLKGMu.Unlock()
	if lkg != nil && time.Since(lkg.at) <= indexLKGMaxAge {
		log.Printf("[market] §LOW(SPOF) 指数行情主链失败，回退 %v 前的 last-known-good（点位 %.2f，涨跌家数 %d/%d）: %v",
			time.Since(lkg.at).Round(time.Second), lkg.indexPrice, lkg.up, lkg.down, err)
		return lkg.indexPrice, lkg.ma20, lkg.up, lkg.down, nil
	}
	return 0, 0, 0, 0, err
}

// getEastMoneyIndexData 东财单源指数行情主体（原 GetIndexData 实现，逻辑未变）。
// getEastMoneyIndexData is the original EastMoney-only index fetch (logic unchanged).
func (m *MarketAPI) getEastMoneyIndexData() (indexPrice float64, ma20 float64, upCount, downCount int, err error) {
	// §D1 修复：上证指数必须用沪市前缀 "1.000001"——secID("000001") 会生成深市
	// 前缀 "0.000001"，取到的是平安银行而非上证指数（点位/涨跌全错）。
	// English: D1 fix — the SH index must use the explicit "1.000001" secid; secID() maps
	// 000001 to the SZ prefix which returns Ping An Bank instead of the index.
	sid := indexSecID("000001")
	url := fmt.Sprintf("https://push2.eastmoney.com/api/qt/stock/get?secid=%s&fields=f43,f44,f45,f46,f47,f48,f49,f50,f51,f52,f58,f169,f170,f171", sid)
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(url, emReferer)
	if err != nil {
		// 指数行情为东财单点主源，失败需告警并快速返回，交由上层降级（无第二源，需补第二源）。
		log.Printf("[market] 东财指数行情获取失败，快速返回错误（需补第二源）: %v", err)
		return 0, 0, 0, 0, fmt.Errorf("eastmoney index http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("eastmoney index read: %v", err)
	}
	var raw struct {
		Data struct {
			F43 float64 `json:"f43"` // 当前价
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("eastmoney index json: %v", err)
	}
	if raw.Data.F43 == 0 {
		return 0, 0, 0, 0, fmt.Errorf("eastmoney: no index data")
	}
	indexPrice = raw.Data.F43 / 100

	// §D1 修复：MA20 同样必须用指数 secid（此前 GetKLine("000001") 取到平安银行的均线）
	klines, kerr := m.klineBySecID(indexSecID("000001"), "101", 30)
	if kerr == nil && len(klines) >= 20 {
		sum := 0.0
		start := len(klines) - 20
		if start < 0 {
			start = 0
		}
		for i := start; i < len(klines); i++ {
			sum += klines[i].Close
		}
		ma20 = sum / 20.0
	}

	// 获取涨跌家数（使用东方财富市场概况接口）
	// §0926E2E-14：删除 1500/1500 伪造中性默认——旧实现在概况子请求失败/返回非正时把
	// "取不到数"包装成"涨跌各半"的假实测值（历史上正是为此另立了 GetBreadth，
	// 引擎侧 BREADTH-FAKE(20260920) 也绕开了本函数取涨跌）。现语义＝真实弃权：
	// 任何失败/非正一律保持 0/0；err 仍只反映指数主体取数结果，需要"必须有涨跌家数"
	// 的调用方必须走 GetBreadth（其 err 非空即弃权信号）。
	// English: §0926E2E-14 — the fabricated neutral 1500/1500 is removed; breadth is now TRUE
	// abstention (0/0 on any failure or non-positive value), matching GetBreadth's semantics.
	marketURL := "https://push2.eastmoney.com/api/qt/stock/fflow/kline/get?secid=1.000001&fields1=f1,f2,f3,f4,f5,f6&fields2=f51,f52,f53,f54,f55,f56,f57,f58,f59,f60,f61,f62,f63"
	EastMoneyLimiter.Wait()
	mResp, mErr := m.getWithHeaders(marketURL, emReferer)
	if mErr == nil {
		defer mResp.Body.Close()
		if mBody, mReadErr := io.ReadAll(mResp.Body); mReadErr == nil {
			var marketRaw struct {
				Data struct {
					F62 float64 `json:"f62"` // 上涨家数
					F63 float64 `json:"f63"` // 下跌家数
				} `json:"data"`
			}
			if json.Unmarshal(mBody, &marketRaw) == nil {
				if marketRaw.Data.F62 > 0 {
					upCount = int(marketRaw.Data.F62)
				}
				if marketRaw.Data.F63 > 0 {
					downCount = int(marketRaw.Data.F63)
				}
			}
		}
	}

	return indexPrice, ma20, upCount, downCount, nil
}

// GetBreadth 仅取全市场涨/跌家数（东财市场概况 f62/f63），带**真实弃权**语义：
// 任何 HTTP/解析失败或返回非正一律 err!=nil（valid=false），由上层降级到同花顺全市场
// 统计或弃权不参与判定。§0926E2E-14 起 GetIndexData 的涨跌家数也已改为弃权 0/0，
// 与本方法语义统一（旧版它伪造 1500/1500，是当年另立本方法的原因，现已消除）。
// English: GetBreadth fetches only market-wide up/down counts with TRUE abstention — any
// HTTP/parse failure or non-positive value returns err != nil, letting callers fall back to
// THS full-market stats or abstain entirely. Since §0926E2E-14 GetIndexData's breadth columns
// abstain (0/0) too, converging on the same semantics (its old fabricated 1500/1500 default —
// the very reason this method existed — is gone).
func (m *MarketAPI) GetBreadth() (up, down int, err error) {
	marketURL := "https://push2.eastmoney.com/api/qt/stock/fflow/kline/get?secid=1.000001&fields1=f1,f2,f3,f4,f5,f6&fields2=f51,f52,f53,f54,f55,f56,f57,f58,f59,f60,f61,f62,f63"
	EastMoneyLimiter.Wait()
	resp, e := m.getWithHeaders(marketURL, emReferer)
	if e != nil {
		return 0, 0, fmt.Errorf("eastmoney breadth http: %v", e)
	}
	defer resp.Body.Close()
	body, e := io.ReadAll(resp.Body)
	if e != nil {
		return 0, 0, fmt.Errorf("eastmoney breadth read: %v", e)
	}
	var raw struct {
		Data struct {
			F62 float64 `json:"f62"` // 上涨家数
			F63 float64 `json:"f63"` // 下跌家数
		} `json:"data"`
	}
	if e := json.Unmarshal(body, &raw); e != nil {
		return 0, 0, fmt.Errorf("eastmoney breadth json: %v", e)
	}
	if raw.Data.F62 <= 0 || raw.Data.F63 <= 0 {
		return 0, 0, fmt.Errorf("eastmoney breadth: no data (f62=%.0f f63=%.0f)", raw.Data.F62, raw.Data.F63)
	}
	return int(raw.Data.F62), int(raw.Data.F63), nil
}

// GetIndexMASlopes 计算上证指数 MA20/MA60 的归一化斜率（供 §MARKET_RISK_GATE P2 状态机判趋势）。
// 斜率口径：取最近 lookback=5 个交易日的均线变化率 (MA_now-MA_prev)/MA_prev，>0 上行 <0 下行；
// 数据不足（< maLen+lookback 根日线）或接口失败时返回 NaN（弃权），调用方按中性处理，绝不编造。
// English: computes normalized MA20/MA60 slopes of the SH index for the P2 state machine —
// (MA_now - MA_5d_ago)/MA_5d_ago, >0 up / <0 down; NaN (abstain) on insufficient bars or fetch failure,
// never fabricated.
func (m *MarketAPI) GetIndexMASlopes() (ma20Slope, ma60Slope float64) {
	ma20Slope, ma60Slope = math.NaN(), math.NaN()
	// §BUG-INDEX：日线斜率失败时不该"全天弃权"（当天状态机就只剩情绪票）。
	// 这里缓存**当日最后一次成功值**：同一天内失败轮次直接回退它；跨日才允许变回 NaN。
	today := cntime.Now().Format("20060102")
	m.idxMAMu.Lock()
	cachedDay, c20, c60 := m.idxMADay, m.idxMA20, m.idxMA60
	m.idxMAMu.Unlock()
	if cachedDay == today && !math.IsNaN(c20) && !math.IsNaN(c60) {
		// 命中当日缓存：还要看它是不是本轮取的（30 分钟内的成功值足够——日线级读数不会分钟级变化）。
		// 为了不把"每轮都打东财"变成常态，成功值直接复用，失败才需要重取。
		return c20, c60
	}
	klines, err := m.klineBySecID(indexSecID("000001"), "101", 90)
	if err != nil || len(klines) < 65 {
		if cachedDay == today && !math.IsNaN(c20) && !math.IsNaN(c60) {
			return c20, c60
		}
		return
	}
	closes := make([]float64, len(klines))
	for i := range klines {
		closes[i] = klines[i].Close
	}
	ma20Slope = masLowSlope(closes, 20, 5)
	ma60Slope = masLowSlope(closes, 60, 5)
	if !math.IsNaN(ma20Slope) && !math.IsNaN(ma60Slope) {
		m.idxMAMu.Lock()
		m.idxMADay, m.idxMA20, m.idxMA60 = today, ma20Slope, ma60Slope
		m.idxMAMu.Unlock()
	}
	return
}

// IndexTrendBroken §DYN-SIZE：上证指数是否**趋势破位**——供止损两态判别（单日冲击 vs 趋势下跌）。
//
// 判据（任一成立即破位，三条都取自日线，非当日分时）：
//   - 收盘跌破**下行**的 MA20（收盘 < MA20 且 MA20 较 5 日前更低）；
//   - 收盘创 20 日新低（含当日）；
//   - 连续 ≥3 个交易日阴跌（逐日收盘递减）。
//
// 数据不足（<26 根日线）或接口失败 → false（弃权方向：不因数据缺失而把"单日冲击"误判成
// "趋势破位"，那会让止损在数据抖动时反向收紧）。
// English: §DYN-SIZE — whether the SH index trend has broken down (below a falling MA20 / a fresh
// 20-day low / ≥3 consecutive down days). Insufficient data or a fetch failure returns false
// (abstain), so a missing reading never turns a one-day shock into a "trend breakdown".
func (m *MarketAPI) IndexTrendBroken() bool {
	klines, err := m.klineBySecID(indexSecID("000001"), "101", 60)
	if err != nil || len(klines) < 26 {
		return false
	}
	closes := make([]float64, len(klines))
	for i := range klines {
		closes[i] = klines[i].Close
	}
	n := len(closes)
	last := closes[n-1]

	// 1. 收盘跌破下行的 MA20。
	ma20At := func(end int) float64 { // end 为闭区间右端（含），向前取 20 根
		sum := 0.0
		for i := end - 19; i <= end; i++ {
			sum += closes[i]
		}
		return sum / 20
	}
	ma20Now, ma20Prev := ma20At(n-1), ma20At(n-6)
	if ma20Now > 0 && ma20Prev > 0 && last < ma20Now && ma20Now < ma20Prev {
		return true
	}

	// 2. 创 20 日新低（含当日）。
	min20 := closes[n-20]
	for i := n - 20; i < n; i++ {
		if closes[i] < min20 {
			min20 = closes[i]
		}
	}
	if last <= min20 {
		return true
	}

	// 3. 连续 ≥3 日阴跌。
	down := 0
	for i := n - 1; i > 0; i-- {
		if closes[i] < closes[i-1] {
			down++
			continue
		}
		break
	}
	return down >= 3
}

// masLowSlope 对收盘价序列计算 maLen 均线在 lookback 日前的归一化变化率；数据不足返回 NaN。
// English: normalized change-rate of the maLen moving average over `lookback` bars; NaN if insufficient.
func masLowSlope(closes []float64, maLen, lookback int) float64 {
	if len(closes) < maLen+lookback {
		return math.NaN()
	}
	maAt := func(end int) float64 { // end 为闭区间右端（含），向前取 maLen 根
		sum := 0.0
		for i := end - maLen + 1; i <= end; i++ {
			sum += closes[i]
		}
		return sum / float64(maLen)
	}
	now, prev := maAt(len(closes)-1), maAt(len(closes)-1-lookback)
	if prev == 0 {
		return math.NaN()
	}
	return (now - prev) / prev
}

// GetIndexQuote 获取指数实时报价（含涨跌幅）。
// 用于策略评估中的基准对比。
// GetIndexQuote returns a live index quote for baseline comparison in strategies.
func (m *MarketAPI) GetIndexQuote(code string) (*StockInfo, error) {
	// §BUG-INDEX（2026-10-27）：旧实现直接调 GetRealtimeQuote——"000001" 被当成**深市个股**，
	// 返回的是平安银行（实测 price=11.50 name="平安银行"），不是上证指数；而正确的 "sh000001"
	// 在 sina/tencent/eastmoney 三源全是 no data（个股链不认识指数代码）。
	// 后果有两层：① 大盘跌幅因子/趋势破位/止损偏移一直在看一只银行股；
	// ② 那只票一旦取不到，IndexChangePct=NaN ⇒ 被当成"关键输入缺失"⇒ 目标半仓 + 当天 T 全关。
	// 现在改走指数专用通道（东财 secid 1.000001，与 GetIndexData 同源），并带 last-known-good。
	q, err := m.GetIndexLiveQuote(code)
	if err != nil {
		return nil, err
	}
	return &StockInfo{Code: code, Name: "上证指数", Price: q.Price, PrevClose: q.PrevClose, ChangePct: q.ChangePct}, nil
}

// IndexLiveQuote 指数实时读数（点位 / 昨收 / 涨跌幅 / 取数时刻 / 是否陈旧回退）。
// English: live index reading (level/prev close/change% / timestamp / stale-from-LKG flag).
type IndexLiveQuote struct {
	Price     float64
	PrevClose float64
	ChangePct float64
	At        time.Time
	Stale     bool
	// Source 这一份点位是谁给的（eastmoney|sina|tencent）。§INDEX-BLIND 补的现场读数：
	// 处置方向取决于"哪条腿断了"，而 LKG 回退时它回答的是"这份陈旧值当初是谁给的"。
	Source string
}

// idxLiveLKG 指数实时读数的 last-known-good（主链失败的回退窗口见 indexLKGMaxAge）。
type idxLiveLKGEntry struct {
	q  IndexLiveQuote
	at time.Time
}

// GetIndexLiveQuote 指数专用实时读数：**不走个股四级链**，只用东财指数 secid。
//
// 为什么必须独立：指数代码在个股链里要么被解析成同码个股（000001 → 平安银行），要么三源全 no data
// （sh000001）。用个股链接指数是"看起来能跑、数字全错"的最坏形态——没人会在绿日志里发现。
// 涨跌幅由 (price−prevClose)/prevClose 自己算，不依赖上游的百分比字段（口径可自证）。
// 主链失败时回退 10 分钟内的 last-known-good 并标 Stale；连 LKG 都没有才返回错误（上层才判缺失）。
// English: index-only live quote via EastMoney secid; change% is derived from price/prevClose;
// falls back to a 10-minute last-known-good with Stale=true, errors only when there is none.
func (m *MarketAPI) GetIndexLiveQuote(code string) (*IndexLiveQuote, error) {
	if strings.TrimSpace(code) == "" {
		code = "000001"
	}
	// §INDEX-BLIND（2026-11-02）本函数从"东财单点 + 一层 LKG"变成**编排器**：
	// 段序东财 →（开关开时）新浪 → 腾讯，每段产同构的 IndexLiveQuote 并自带 Source。
	// 三条不可让步的形状：
	//  1. 只要有一段给出**成立**的读数（点位与昨收都为正）就立刻刷 LKG 并返回——
	//     11-02 那次是东财一族连败 10 分钟过窗，整机没有任何一条腿可试，直接判盲区封顶半仓；
	//  2. 全段失败才回退 LKG（≤ indexLKGMaxAge），且 Source 保留"这份陈旧值当初是谁给的"，不写成 lkg
	//     （处置方向要看是谁断，不是看有没有兜住）；
	//  3. 连 LKG 都没有才返回错误——上层据此判"关键读数缺失"，这条 fail-closed 取向没被放宽。
	var fails []string
	for _, leg := range m.indexLegs() {
		q, err := leg.Fetch(code)
		if err == nil && q != nil && q.Price > 0 && q.PrevClose > 0 {
			m.idxLiveMu.Lock()
			m.idxLiveLKG = &idxLiveLKGEntry{q: *q, at: q.At}
			prev := m.idxLiveLastSrc
			m.idxLiveLastSrc = q.Source
			m.idxLiveMu.Unlock()
			metrics.RecordDataSourceEvent("index_"+leg.Name, "success")
			metrics.SetDataSourceLastSuccess("index_"+leg.Name, cntime.Now().Unix())
			if len(fails) > 0 {
				metrics.RecordDataSourceEvent("index_chain", "degraded")
			}
			// 只在来源真的换了时出声（每轮都打＝盘中 30s 一条刷屏；从不打＝"现在谁在给点位"没现场答案）。
			if prev != "" && prev != q.Source {
				log.Printf("[market] §BUG-INDEX 指数实时来源切换：%s → %s（点位 %.2f %.2f%%）", prev, q.Source, q.Price, q.ChangePct)
			}
			return q, nil
		}
		if err == nil {
			err = fmt.Errorf("读数不成立（点位 %.2f 昨收 %.2f）", q.Price, q.PrevClose)
		}
		metrics.RecordDataSourceEvent("index_"+leg.Name, "failure")
		fails = append(fails, leg.Name+": "+err.Error())
	}
	m.idxLiveMu.Lock()
	lkg := m.idxLiveLKG
	m.idxLiveMu.Unlock()
	if lkg != nil && time.Since(lkg.at) <= indexLKGMaxAge {
		stale := lkg.q
		stale.Stale = true
		metrics.RecordDataSourceEvent("index_chain", "lkg_hit")
		log.Printf("[market] §BUG-INDEX 指数实时全段失败，回退 %v 前的 last-known-good（%s 给的，点位 %.2f %.2f%%）：%s",
			time.Since(lkg.at).Round(time.Second), stale.Source, stale.Price, stale.ChangePct, strings.Join(fails, " | "))
		return &stale, nil
	}
	metrics.RecordDataSourceEvent("index_chain", "blind")
	// 走到这里就是"三条腿全断且没有可回退的真实旧值"——今天以前这条路径**一行日志都不打**，
	// 于是现网只看得见"回退中"的尾巴，缺了哪一维只能靠时间线反推（本批补的就是这一行）。
	log.Printf("[market] §BUG-INDEX 指数实时全段失败且无可用 last-known-good（窗口 %v 已过）：%s",
		indexLKGMaxAge, strings.Join(fails, " | "))
	return nil, fmt.Errorf("index live: 全部 %d 段不可用（%s）", len(fails), strings.Join(fails, "; "))
}
