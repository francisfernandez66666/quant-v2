// market_stock.go：自 market.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package data

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
)

// stockListFields 全量股票列表查询字段（代码+名称+PE+市值）。
// stockListFields lists the fields for the full-stock-list query (code/name/PE/market cap).
const stockListFields = "f12,f14,f9,f20"

// stockRawItem 东方财富全量股票列表的原始 JSON 行。
// stockRawItem is a raw row of the EastMoney full-stock-list JSON.
type stockRawItem struct {
	Code  string  `json:"f12"` // 股票代码
	Name  string  `json:"f14"` // 股票名称
	PE    float64 `json:"f9"`  // 市盈率
	MCap  float64 `json:"f20"` // 总市值
	Price float64 `json:"f2"`  // 现价（§S2：PE 盘内按现价推算的基准价）
}

// GetStockPE 获取单只个股的动态市盈率（PE-TTM）。
// 通过东财 clist 接口按证券ID单查（fields=f9 市盈率 + f2 现价基准），失败返回 0（调用方按无PE处理）。
// 带独立缓存（当日有效，PE 变动低频），避免高频调用撞东财限流。
// GetStockPE returns a stock's PE-TTM via the EastMoney clist endpoint,
// with an independent same-day cache since PE changes infrequently. Returns 0 on failure.
func (m *MarketAPI) GetStockPE(code string) float64 {
	// 兼容入口：不带现价 → 命中缓存直接返回缓存 PE（无推算）；由引擎优先走 GetStockPEAt。
	// English: compatibility entry without a live price — returns the cached PE as-is; the engine
	// prefers GetStockPEAt for intraday price-based derivation.
	return m.GetStockPEAt(code, 0)
}

// GetStockPEAt 获取单只个股的动态市盈率（PE-TTM），支持盘内按现价推算（§信号速度 S2）。
// 每日首取打东财 clist（fields=f9 市盈率 + f2 现价基准 Price₀），当日命中缓存后：
//   - price>0 且缓存有基准价 → PE = PE₀ × (price / Price₀) 推算（PE 公式恒定：PE=价/EPS，EPS 盘中不变）
//   - 否则 → 直接返回缓存 PE₀（无现价或基准缺失时不再推算）
//
// 现价由调用方（引擎）从 5s 新浪快照传入，不新增请求；失败返回 0（N 形 D3 走斐波那契兜底）。
// English: GetStockPEAt fetches PE-TTM once per day (clist f9 + f2 base price). On a same-day cache hit it
// derives PE = PE₀ × (livePrice/Price₀) when a live price is supplied and a base price was stored — the PE
// formula (price/EPS) is constant intraday — otherwise it returns the cached PE₀ as-is. The live price comes
// from the engine's 5s Sina snapshot (no extra request). Returns 0 on failure (N-shape D3 uses Fibonacci).
func (m *MarketAPI) GetStockPEAt(code string, price float64) float64 {
	code = stripSuffix(code)
	if code == "" {
		return 0
	}
	if pe, basePrice, ok := m.getPECache(code); ok {
		if price > 0 && basePrice > 0 {
			return pe * price / basePrice
		}
		return pe
	}

	url := fmt.Sprintf("https://push2.eastmoney.com/api/qt/clist/get?pn=1&pz=1&po=1&np=1&fltt=2&invt=2&fid=f3&fs=m:0+t:6,m:0+t:80,m:1+t:2,m:1+t:23,m:0+t:81+s:%s&fields=f12,f14,f9,f2", secID(code))
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(url, emReferer)
	if err != nil {
		log.Printf("[stockpe] 获取 %s 失败: %v", code, err)
		return 0
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0
	}
	var raw struct {
		Data *struct {
			Diff []stockRawItem `json:"diff"` // 查询命中的股票行
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil || raw.Data == nil || len(raw.Data.Diff) == 0 {
		return 0
	}
	// 取查询命中的首行，PE 非正视为无效；命中后写缓存，并用缓存价与实时价按比例修正。
	item := raw.Data.Diff[0]
	if item.PE <= 0 {
		return 0
	}
	m.setPECache(code, item.PE, item.Price)
	if price > 0 && item.Price > 0 {
		return item.PE * price / item.Price
	}
	return item.PE
}

// GetStockList 获取全量 A 股列表（代码+名称）。
// 兜底链：新浪财经全市场列表（主源，分页抓取） → 东方财富（按板块合并）。
// 注意：同花顺全市场列表页为 JS 渲染（chameleon 反爬），无服务端可解析端点，
// 故兜底链为 新浪 → 东财 两级（同花顺仅提供个股行情/板块名单）。
// GetStockList returns the full A-share list (code+name) with a fallback chain:
// Sina full-market list (primary) then EastMoney by merged boards.
func (m *MarketAPI) GetStockList() (map[string]string, error) {
	// 主源：新浪财经全市场列表（hs_a 节点，分页抓取，约 5500+ 只）
	if list, err := m.GetSinaStockList(); err == nil && len(list) > 0 {
		log.Printf("[stocklist] 新浪全市场 %d 只", len(list))
		return list, nil
	} else if err != nil {
		log.Printf("[stocklist] 新浪列表失败: %v, 降级东财", err)
	}

	// 兜底：东方财富各板块合并
	fs := "m:0+t:6,m:0+t:80,m:1+t:2,m:1+t:23,m:0+t:81"
	url := fmt.Sprintf("https://push2.eastmoney.com/api/qt/clist/get?pn=1&pz=10000&fs=%s&fields=%s", fs, stockListFields)
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(url, emReferer)
	if err != nil {
		return nil, fmt.Errorf("eastmoney stock list http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("eastmoney stock list read: %v", err)
	}
	var raw struct {
		Data *struct {
			Total int                     `json:"total"` // 股票总数
			Diff  map[string]stockRawItem `json:"diff"`  // 股票明细（key 为索引）
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("eastmoney stock list json: %v", err)
	}
	if raw.Data == nil || len(raw.Data.Diff) == 0 {
		return nil, nil
	}
	// 组装 名称→代码 映射（空代码或空名称跳过）。
	result := make(map[string]string, len(raw.Data.Diff))
	for _, item := range raw.Data.Diff {
		if item.Code == "" || item.Name == "" {
			continue
		}
		result[item.Name] = item.Code
	}
	return result, nil
}

// sinaStockPageSize 新浪全市场列表每页条数（接口固定上限 100）。
// sinaStockPageSize is the Sina full-market list page size (API caps at 100).
const sinaStockPageSize = 100

// sinaStockListMaxPages 新浪全市场列表最大翻页数（约 5500 只 / 100 = 56 页）。
// sinaStockListMaxPages caps the Sina full-market pagination (~55 pages needed).
const sinaStockListMaxPages = 60

// GetSinaStockList 从新浪财经获取全市场 A 股列表（代码+名称），分页抓取合并。
// 数据来源：Market_Center.getHQNodeData，node=hs_a 覆盖沪深北全部 A 股。
// 返回 map[股票名称]代码，供 StockCleaner 建立名称↔代码映射。
// GetSinaStockList fetches the full A-share list from Sina (paginated merge),
// returning map[name]code for StockCleaner's name↔code mapping.
func (m *MarketAPI) GetSinaStockList() (map[string]string, error) {
	result := make(map[string]string)
	for page := 1; page <= sinaStockListMaxPages; page++ {
		items, err := m.fetchSinaStockPage(page)
		if err != nil {
			if len(result) > 0 {
				return result, nil // 已有部分数据，部分失败也返回已抓取的
			}
			return nil, err
		}
		if len(items) == 0 {
			break
		}
		for _, it := range items {
			if it.Code == "" || it.Name == "" {
				continue
			}
			result[it.Name] = it.Code
		}
		if len(items) < sinaStockPageSize {
			break // 已到最后一页
		}
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("sina stock list empty")
	}
	return result, nil
}

// sinaStockItemRaw 新浪全市场列表 JSON 条目（getHQNodeData 返回数组）。
// sinaStockItemRaw is one Sina full-market list item (an array element of getHQNodeData).
type sinaStockItemRaw struct {
	Symbol string `json:"symbol"` // 带交易所前缀代码，如 "sh600519"
	Code   string `json:"code"`   // 纯 6 位代码
	Name   string `json:"name"`   // 股票名称
}

// fetchSinaStockPage 拉取新浪全市场列表第 page 页（每页 100 条）。
// fetchSinaStockPage pulls one page (100 items) of the Sina full-market list.
func (m *MarketAPI) fetchSinaStockPage(page int) ([]sinaStockItemRaw, error) {
	url := fmt.Sprintf("https://vip.stock.finance.sina.com.cn/quotes_service/api/json_v2.php/Market_Center.getHQNodeData?page=%d&num=%d&sort=symbol&asc=1&node=hs_a", page, sinaStockPageSize)
	SinaLimiter.Wait()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("sina stock list request: %v", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
	req.Header.Set("Referer", "https://finance.sina.com.cn")
	// 发送请求并读取响应体，随后解析 JSON 股票列表。
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sina stock list http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("sina stock list read: %v", err)
	}
	var items []sinaStockItemRaw
	if err := json.Unmarshal(body, &items); err != nil {
		return nil, fmt.Errorf("sina stock list json: %v", err)
	}
	return items, nil
}

// init 注册初始化日志。
// init logs the MarketAPI startup message.
func init() {
	log.Println("[data] MarketAPI 初始化 (Sina + EastMoney push2)")
}
