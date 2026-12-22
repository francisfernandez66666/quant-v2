// market_flow.go：自 market.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package data

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"strconv"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
)

// ── 资金流向 ──

// GetStockMoneyFlow 获取个股资金流向：东财主源 → 同花顺官方 capital-flow 第二源（§ENH-2）。
// 返回 CapitalFlow，包含超大单/大单/中单/小单的买卖金额及主力净流入（单位=元）。
// GetStockMoneyFlow returns an individual stock's capital-flow breakdown via EastMoney first,
// falling back to the official THS capital-flow snapshot (§ENH-2); all amounts in CNY.
func (m *MarketAPI) GetStockMoneyFlow(code string) (*CapitalFlow, error) {
	cf, emErr := m.getEastMoneyMoneyFlow(code)
	if emErr == nil {
		return cf, nil
	}
	// §ENH-2(2026-09-19)：东财单点失败改走同花顺官方 capital-flow 第二源（口径同为
	// "主力=超大+大净额"、单位=元）；第二源也失败时错误合并透传，不编造。
	hcf, thErr := hithinkStockMoneyFlow(code)
	if thErr == nil {
		return hcf, nil
	}
	return nil, fmt.Errorf("eastmoney: %v; ths-hithink: %v", emErr, thErr)
}

// getEastMoneyMoneyFlow 东财 push2 个股资金流向主源（原 GetStockMoneyFlow 主体）。
// §修复 EM-FFLOW(20260920)：URL 必须带 `klt=1&lmt=0`——镜像域名对**缺这两个参数**的同一请求
// 返回 rc:102 + data:null（实测 2026-09-20），这正是资金流在主站不可达时长期整行缺失的原因之一。
// lmt=0 表示取当日全部分时点，解析方取最后一行（15:00 累计值）。
// getEastMoneyMoneyFlow fetches the per-stock capital-flow series from push2. The URL must carry
// klt/lmt: without them the mirror answers rc:102 + data:null (measured 2026-09-20).
func (m *MarketAPI) getEastMoneyMoneyFlow(code string) (*CapitalFlow, error) {
	sid := secID(code)
	url := fmt.Sprintf("https://push2.eastmoney.com/api/qt/stock/fflow/kline/get?secid=%s&fields1=f1,f2,f3,f4,f5,f6&fields2=%s&klt=%d&lmt=%d",
		sid, emFFlowFields2, emFFlowKLType, emFFlowLimitAll)
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(url, emReferer)
	if err != nil {
		// 资金流向主源（东财）失败告警后快速返回，§ENH-2 已补同花顺官方第二源降级。
		log.Printf("[market] 东财个股资金流向获取失败，尝试同花顺第二源: %v", err)
		return nil, fmt.Errorf("eastmoney moneyflow http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("eastmoney moneyflow read: %v", err)
	}
	return parseMoneyFlow(body, code)
}

// ── 东财 fflow（个股资金流）字段约定 ──
// §实测钉死（2026-09-20，300489/600519）：请求 fields2=f51..f56 时，返回行**恰好 6 列**：
//
//	idx0 日期（"2026-09-18 15:00"）
//	idx1 主力净流入（元）
//	idx2 小单净流入（元）
//	idx3 中单净流入（元）
//	idx4 大单净流入（元）
//	idx5 超大单净流入（元）
//
// 自洽校验：idx4+idx5 == idx1（300489 实测 186881392+15680981 = 202562373 ✓）。
// **不再返回** 各档 inflow/outflow 对（旧解析器按 13 列 in/out 排列读，故恒定报 "fields too short"）。
// English: with fields2=f51..f56 the row is exactly 6 columns: date, main-net, small-net, medium-net,
// large-net, super-large-net (CNY). Sanity check: large-net + super-large-net == main-net.
const (
	emFFlowFields2   = "f51,f52,f53,f54,f55,f56" // 日期 + 主力/小/中/大/超大 净额
	emFFlowKLType    = 1                         // klt=1 → 1 分钟（当日分时）
	emFFlowLimitAll  = 0                         // lmt=0 → 取当日全部点
	emFFlowRowFields = 6                         // 实测行宽
)

// parseMoneyFlow 解析东方财富资金流向 JSON。
// 取最后一根（当日 15:00 累计）作为当日资金流；金额单位上游即为元，无需换算。
// 四档净额直取字段，同时按净额填充 In/Out 的**可推导部分**：上游不给流入/流出对，
// 故 In/Out 保持 0，消费方一律读 *Net（见 CapitalFlow 注释）。
// parseMoneyFlow parses the EastMoney capital-flow JSON, taking the last (15:00 cumulative) row.
// Amounts are already in CNY. Only nets are available upstream, so consumers must read *Net.
func parseMoneyFlow(body []byte, code string) (*CapitalFlow, error) {
	var raw struct {
		Data struct {
			KLines []string `json:"klines"` // 资金流 CSV 行数组
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("eastmoney moneyflow json: %v", err)
	}
	if len(raw.Data.KLines) == 0 {
		return nil, fmt.Errorf("eastmoney: no moneyflow data for %s", code)
	}

	// 取最新一行（当日累计收盘值）
	lastLine := raw.Data.KLines[len(raw.Data.KLines)-1]
	parts := strings.Split(lastLine, ",")
	if len(parts) < emFFlowRowFields {
		return nil, fmt.Errorf("eastmoney: moneyflow fields too short (%d, want >=%d)", len(parts), emFFlowRowFields)
	}

	cf := &CapitalFlow{
		Code:          code,
		NetInflow:     toFloat64(parts[1]), // 主力净流入（元）
		SmallNet:      toFloat64(parts[2]), // 小单净流入（元）
		MediumNet:     toFloat64(parts[3]), // 中单净流入（元）
		LargeNet:      toFloat64(parts[4]), // 大单净流入（元）
		SuperLargeNet: toFloat64(parts[5]), // 超大单净流入（元）
		Time:          time.Now(),
	}
	return cf, nil
}

// ── 通用辅助函数 ──

// toFloat64 将 interface{} 安全转为 float64。
// 支持 float64、float32、int、int64、int32、string 类型。
// toFloat64 safely converts interface{} (numeric or numeric-string) to float64.
func toFloat64(v interface{}) float64 {
	switch val := v.(type) {
	case float64:
		return val
	case float32:
		return float64(val)
	case int:
		return float64(val)
	case int64:
		return float64(val)
	case int32:
		return float64(val)
	case string:
		f, _ := strconv.ParseFloat(val, 64)
		return f
	default:
		return 0
	}
}

// getStringField 从 map 中安全读取字符串字段。
// getStringField safely reads a string field from a map ("" when missing/mistyped).
func getStringField(m map[string]interface{}, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// maxSectorChange 求多个 SectorInfo 中 ChangePct 最大的值，用于归一化评分。
// maxSectorChange returns the max ChangePct across sectors for score normalization.
func maxSectorChange(sectors []SectorInfo) float64 {
	m := 0.0
	for _, s := range sectors {
		if s.ChangePct > m {
			m = s.ChangePct
		}
	}
	return m
}

// GetStockIndustry 获取个股所属行业（东财 push2）。
// 返回行业名称（如"白酒""半导体"），查询失败返回空串。
// §修复 EM-F127(20260920)：东财 stock/get 的 f127 才是【行业】（"光学光电子"/"电池"/"半导体"），
// f128 是【地域板块】("浙江板块"/"福建板块")。旧实现取 f128 却按"行业名称"返回，
// 属字段接错（实测 300489 f127=光学光电子 / f128=浙江板块，5 只样本无一例外）。
// 现优先 f127；f127 缺失时回退 f128，以兼容只提供 f128 的数据源与测试夹具。
// GetStockIndustry returns a stock's industry name via EastMoney push2
// (e.g. "白酒"/"半导体"), or "" on failure.
// Fix EM-F127(20260920): on stock/get, f127 is the industry ("光学光电子") while f128 is the
// region board ("浙江板块"). The old implementation returned f128 as if it were the industry —
// a wrong-field bug. Now f127 wins, with f128 kept only as a fallback for sources that omit f127.
func (m *MarketAPI) GetStockIndustry(code string) string {
	// §INDUSTRY-DAY-CACHE：先查当日缓存。命中即纯内存返回，绝不在调用方（尤其 paper
	// 写锁内）触网。day 用 cntime 北京自然日，跨日自动失效＝盘后刷新语义。
	today := cntime.Now().Format("2006-01-02")
	m.industryCacheMu.RLock()
	entry, ok := m.industryCache[code]
	m.industryCacheMu.RUnlock()
	if ok && entry.day == today && entry.name != "" {
		return entry.name
	}
	// miss（或跨日）：回源。多并发同时 miss 同一只票会各自打一次，但预热（WarmIndustryCache）
	// 已在锁外提前填好当日候选池，锁内命中的是缓存，不存在这里；此处只兜预热遗漏的冷票。
	name := m.fetchStockIndustry(code)
	if name != "" {
		m.industryCacheMu.Lock()
		if m.industryCache == nil {
			m.industryCache = make(map[string]industryCacheEntry)
		}
		m.industryCache[code] = industryCacheEntry{name: name, day: today}
		m.industryCacheMu.Unlock()
	}
	return name
}

// WarmIndustryCache 预热一组代码的当日行业名（**锁外调用**）。
//
// 为什么单独提供：GetStockIndustry 的回源带 EastMoneyLimiter≈300ms 等待，若在 paper.e.mu
// 写锁内首次回源，仍会短暂占锁。打分循环在拿快照后、调 paper 撮合前于锁外批量预热候选池，
// 使锁内每一行 industryOf 都命中当日缓存——这是"锁内零 I/O"根治成立的前提。
// 预热只填成功结果；失败的票不写缓存，留给后续轮次自然重试（fail-open 语义不变）。
// English: pre-warm the day-cache for a set of codes OUTSIDE the ledger lock, so the fill path
// never runs while the paper lock is held. Failed lookups stay uncached for later retry.
func (m *MarketAPI) WarmIndustryCache(codes []string) {
	today := cntime.Now().Format("2006-01-02")
	for _, code := range codes {
		if code == "" {
			continue
		}
		m.industryCacheMu.RLock()
		entry, ok := m.industryCache[code]
		m.industryCacheMu.RUnlock()
		if ok && entry.day == today && entry.name != "" {
			continue
		}
		name := m.fetchStockIndustry(code)
		if name == "" {
			continue
		}
		m.industryCacheMu.Lock()
		if m.industryCache == nil {
			m.industryCache = make(map[string]industryCacheEntry)
		}
		m.industryCache[code] = industryCacheEntry{name: name, day: today}
		m.industryCacheMu.Unlock()
	}
}

// fetchStockIndustry 真正打东财 push2 取行业名（不含缓存）。缓存未命中时才调用。
// 返回空串表示查不到（含网络失败 / 字段缺失），调用方据此保持 fail-open。
func (m *MarketAPI) fetchStockIndustry(code string) string {
	sid := secID(code)
	url := fmt.Sprintf("https://push2.eastmoney.com/api/qt/stock/get?secid=%s&fields=f57,f58,f127,f128", sid)
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(url, emReferer)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return ""
	}
	var raw struct {
		Data struct {
			F127 string `json:"f127"` // 行业名称（如 "光学光电子"、"电池"）
			F128 string `json:"f128"` // 所属地域板块（如 "浙江板块"、"福建板块"）
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return ""
	}
	// 优先行业(f127)；缺失才回退地域板块(f128)，避免"答不出行业"退化成"答成地域"。
	if raw.Data.F127 != "" {
		return raw.Data.F127
	}
	return raw.Data.F128
}
