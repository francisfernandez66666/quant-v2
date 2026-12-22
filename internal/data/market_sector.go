// market_sector.go：自 market.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package data

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ── 东方财富板块列表 ──

// sectorListFields 东方财富板块列表字段（精简版，兼容性好）。
// sectorListFields is the compact EastMoney sector list field set.
const sectorListFields = "f12,f14,f3,f20,f62,f6,f104,f105,f184"

// GetSectorList 获取东方财富行业板块行情列表。
// 返回全量板块（约 86 个行业 + 概念更多），包含涨跌幅、成交额、涨停家数、主力净流入等。
// §R3-8 P1-L 分页截断修复：此前 pz=50 单页当全量用——东财行业板块约 86 个，
// 板块扫描/热点评分/情绪面建立在残缺列表上且无任何告警。现 pz=500 一次取全，
// 并在 total > 返回数时打警告日志（防御上游再变）。
//
// §修复 EM-SECTOR-PAGE(20260920)：主站不可达时**改走镜像显式分页**取全（见 getSectorListFromMirror）。
// 此前主站一挂，东财板块列表就整表失败 → `GetSectors` 的"同花顺买结构 + 东财填行情"
// 合并策略退化成只有同花顺（板块 net_inflow/涨停家数长期没有东财侧来源）。
// 注意这里**没有**放宽 `emFailoverPaths` 的 `pz ≤ 100` 门槛：那次转移会把 496 个板块
// 静默截断成 100 个（正是门槛要防的形态）；分页是**把"取全"这件事显式做掉**，
// 而不是让单页请求去顶替全量。
// English: R3-8 P1-L — pz=500 in one call, warn when total exceeds what came back.
// EM-SECTOR-PAGE(20260920): when the primary host is down, fall back to EXPLICIT pagination on
// the mirror rather than relaxing the pz<=100 failover guard (which would silently truncate 496
// boards to 100). Pagination makes "fetch them all" explicit instead of letting one page stand in
// for the whole list.
func (m *MarketAPI) GetSectorList() ([]SectorInfo, error) {
	// ① 主站单次取全（pz=500）：与改造前完全一致，主站可用时行为零变化。
	sectors, err := m.getSectorListPrimary()
	if err == nil && len(sectors) > 0 {
		return sectors, nil
	}
	// ② 主站不可达/空 → 镜像分页取全（镜像对 clist 的 pz 硬封顶 100，故必须翻页）。
	mirror, merr := m.getSectorListFromMirror()
	if merr != nil {
		// 双路皆败：两段错误都带上，避免上层误标失败源。
		return nil, fmt.Errorf("eastmoney sector list: 主站: %v; 镜像分页: %v", err, merr)
	}
	log.Printf("[market] 东财板块列表: 主站不可用，经镜像分页取回 %d 个板块", len(mirror))
	return mirror, nil
}

// getSectorListPrimary 主站单页取全板块列表（pz=500）。
// English: primary-host single-call sector list (pz=500).
func (m *MarketAPI) getSectorListPrimary() ([]SectorInfo, error) {
	// 组装主站单页请求（pz=500 一次取全），限流后走统一带头 GET。
	url := fmt.Sprintf("https://%s/api/qt/clist/get?pn=1&pz=%d&fs=m:90+t:2&fields=%s",
		emPrimaryPush2Host, emSectorListPrimaryPageSize, sectorListFields)
	// 限流后发请求；非 2xx/空列表/解析失败都带上下文返回，供上层切镜像分页。
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(url, emReferer)
	if err != nil {
		return nil, fmt.Errorf("http: %v", err)
	}
	log.Printf("eastmoney sector list status: %d", resp.StatusCode)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read: %v", err)
	}
	sectors, err := parseSectorList(body)
	if err != nil {
		return nil, fmt.Errorf("parse: %v", err)
	}
	if len(sectors) == 0 {
		return nil, fmt.Errorf("空列表")
	}
	if total := parseSectorListTotal(body); total > len(sectors) {
		log.Printf("[market] 警告: 东财板块 total=%d 但仅取回 %d（分页参数需跟进）", total, len(sectors))
	}
	return sectors, nil
}

// getSectorListFromMirror 经镜像**显式分页**取全板块列表。
//
// §修复 EM-SECTOR-PAGE(20260920) 实测依据（2026-09-20，本机直连镜像）：
//
//	pn=1  total=496 returned=100  BK0420 → BK1225
//	pn=2  total=496 returned=100  BK1226 → BK1329
//	pn=3  total=496 returned=100  BK1330 → BK1431
//	pn=4  total=496 returned=100  BK1432 → BK1531
//	pn=5  total=496 returned= 96  BK1532 → BK1627
//	pn=6  rc=102  data:null（越界）
//	→ 累计 496 条，**去重后仍 496，跨页零重复**，每页 total 恒为 496。
//
// 分页契约（本函数的核心不变量）：**要么返回完整全量，要么返回错误**。
// 绝不把部分结果当完整列表返回——"静默截断"正是当初把 pz>100 排除在转移之外要防的形态，
// 分页只是换了个地方取数，不能把该形态重新引入。
// 另设页数硬顶 `emSectorListMaxPages`：上游 total 异常（如返回天文数字）时宁可报错，
// 也不做无界请求。
// English: explicit mirror pagination for the sector list. Contract: either the COMPLETE list or
// an error — never a partial list presented as complete. Pages are capped so an anomalous upstream
// `total` cannot trigger unbounded requests.
func (m *MarketAPI) getSectorListFromMirror() ([]SectorInfo, error) {
	first, total, err := m.fetchSectorListMirrorPage(1, emMirrorMaxPageSize)
	if err != nil {
		return nil, fmt.Errorf("第 1 页: %w", err)
	}
	if len(first) == 0 {
		return nil, fmt.Errorf("第 1 页为空")
	}
	// 首页即全量（板块数 ≤ 100）时无需翻页。
	if total <= len(first) {
		return first, nil
	}
	want := (total + emMirrorMaxPageSize - 1) / emMirrorMaxPageSize
	// 页数超过上限直接拒绝，避免上游 total 异常放大成无界翻页。
	if want > emSectorListMaxPages {
		return nil, fmt.Errorf("total=%d 需 %d 页，超出上限 %d，拒绝分页（防无界请求）",
			total, want, emSectorListMaxPages)
	}
	// 页数合法则按 total 预分配去重集合，逐页翻取且任何页失败都不返回部分结果。
	out := make([]SectorInfo, 0, total)
	seen := make(map[string]bool, total)
	addPage := func(page []SectorInfo) int {
		added := 0
		for _, s := range page {
			if s.Code == "" || seen[s.Code] {
				continue
			}
			seen[s.Code] = true
			out = append(out, s)
			added++
		}
		return added
	}
	addPage(first)
	for pn := 2; pn <= want; pn++ {
		page, _, perr := m.fetchSectorListMirrorPage(pn, emMirrorMaxPageSize)
		if perr != nil {
			return nil, fmt.Errorf("第 %d/%d 页失败: %w（已取 %d/%d，不返回部分结果）",
				pn, want, perr, len(out), total)
		}
		added := addPage(page)
		// 该页一条新数据都没有却仍未凑齐 → 分页错位（或上游改了分页语义）。
		// 继续翻只会把同一批数据重复取一遍，静默返回"看起来 496 条其实有空洞"的列表。
		if added == 0 && len(out) < total {
			return nil, fmt.Errorf("第 %d/%d 页无新增（已取 %d/%d），分页疑似错位，不返回部分结果",
				pn, want, len(out), total)
		}
	}
	if len(out) < total {
		return nil, fmt.Errorf("分页取回 %d/%d，不返回部分结果", len(out), total)
	}
	return out, nil
}

// fetchSectorListMirrorPage 取镜像上的一页板块列表，同时返回该页声明的 data.total。
// 复用 getWithHeaders 以继承限流与"主机+路径"维度的熔断记账（镜像自身故障时快速失败）。
// English: fetches one paginated sector page from the mirror, reusing getWithHeaders so rate
// limiting and per-host+path circuit breaking still apply.
func (m *MarketAPI) fetchSectorListMirrorPage(pn, pz int) ([]SectorInfo, int, error) {
	// 镜像单页请求：复用统一带头 GET 继承限流与主机+路径维度的熔断记账。
	url := fmt.Sprintf("https://%s/api/qt/clist/get?pn=%d&pz=%d&fs=m:90+t:2&fields=%s",
		emMirrorPush2Host, pn, pz, sectorListFields)
	// 镜像同样经统一带头 GET 发请求，并同时解析该页声明的 data.total。
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(url, emReferer)
	if err != nil {
		return nil, 0, fmt.Errorf("http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0, fmt.Errorf("read: %v", err)
	}
	sectors, err := parseSectorList(body)
	if err != nil {
		return nil, 0, fmt.Errorf("parse: %v", err)
	}
	return sectors, parseSectorListTotal(body), nil
}

// parseSectorListTotal 读取响应里的 data.total（解析失败返回 0，不阻断调用方）。
// English: reads data.total from the response; 0 on any parse failure.
func parseSectorListTotal(body []byte) int {
	var raw struct {
		Data *struct {
			Total int `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil || raw.Data == nil {
		return 0
	}
	return raw.Data.Total
}

// parseSectorList 解析东方财富板块列表 JSON。
// 东财返回 diff 为 map[string]sectorRawItem，key 为板块索引。
// parseSectorList parses the EastMoney sector-list JSON; diff arrives as a
// map whose keys are board indexes.
func parseSectorList(body []byte) ([]SectorInfo, error) {
	var raw struct {
		Data *struct {
			Total int                      `json:"total"` // 板块总数
			Diff  map[string]sectorRawItem `json:"diff"`  // 板块明细（key 为索引）
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("eastmoney sector json: %v", err)
	}
	if raw.Data == nil || len(raw.Data.Diff) == 0 {
		return nil, nil
	}
	sectors := make([]SectorInfo, 0, len(raw.Data.Diff))
	for _, item := range raw.Data.Diff {
		if item.Code == "" {
			continue
		}
		// 东财 f3 为基点（1=0.01%），统一 ÷100 转百分位
		cp := item.ChangePct / 100
		sectors = append(sectors, SectorInfo{
			Code:       item.Code,
			Name:       item.Name,
			ChangePct:  cp,
			Amount:     item.Amount,
			NetInflow:  item.NetInflow,
			Turnover:   item.Turnover,
			FlowPctBps: item.FlowPctBps,
			LimitupCnt: item.LimitupCnt,
			VolumeRank: item.VolumeRank,
		})
	}
	return sectors, nil
}

// ── 东方财富板块成分股 ──

// getSectorFields 东方财富板块成分股查询字段。
// 与 parseSectorStocks 使用的解析标签一致：f12/f14/f2/f3/f4/f15/f16/f17/f18/f5/f6/f7。
// getSectorFields lists the EastMoney sector-constituent fields,
// matching the tags parsed in parseSectorStocks.
const getSectorFields = "f12,f14,f2,f3,f4,f15,f16,f17,f18,f5,f6,f7"

// GetSectorStocks 获取指定板块的成分股列表。
// sectorCode 为板块代码（如 "BK0477"），topN 限制返回数量。
// GetSectorStocks returns constituents of a sector; sectorCode like "BK0477",
// topN caps the number of returned stocks.
func (m *MarketAPI) GetSectorStocks(sectorCode string, topN int) ([]StockInfo, error) {
	url := fmt.Sprintf("https://push2.eastmoney.com/api/qt/clist/get?pn=1&pz=%d&po=1&np=1&fs=b:%s&fields=%s", topN, sectorCode, getSectorFields)
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(url, emReferer)
	if err != nil {
		return nil, fmt.Errorf("eastmoney sector stocks http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("eastmoney sector stocks read: %v", err)
	}
	return parseSectorStocks(body)
}

// sectorStockRow 东财 clist 的单行原始字段（板块成分股口径）。
// sectorStockRow is one raw row of the EastMoney clist response (sector-constituent flavor).
type sectorStockRow struct {
	F12 string  `json:"f12"` // 代码
	F14 string  `json:"f14"` // 名称
	F2  float64 `json:"f2"`  // 最新价
	F3  float64 `json:"f3"`  // 涨跌幅
	F4  float64 `json:"f4"`  // 涨跌额
	F15 float64 `json:"f15"` // 最高
	F16 float64 `json:"f16"` // 最低
	F17 float64 `json:"f17"` // 开盘
	F18 float64 `json:"f18"` // 昨收
	F5  float64 `json:"f5"`  // 成交量
	F6  float64 `json:"f6"`  // 成交额
	F7  float64 `json:"f7"`  // 换手率
}

// decodeClistRows 解出 clist 响应中的行集合（diff 数组形态 / diff 映射形态 / items 别名）。
// §修复 SECTOR-STOCKS(20260920)：东财 clist 的行集合字段是 data.diff，旧实现却去读
// data.items（该字段在 clist 响应中并不存在），导致 GetSectorStocks **恒返回空表且不报错**——
// 板块成分股/热点池静默为空。实测 2026-09-20：fs=b:BK0739 返回 {"data":{"total":35,"diff":[...]}}。
// diff 有两种形态：带 np/po 参数时为数组，部分调用为 {"0":{…},"1":{…}} 映射；
// 映射形态按 key 的数值序还原（保持 po 排序语义），非数值 key 的项原序追加不丢数据。
// items 仅作兼容别名保留，不作为首选。
// English: clist rows live under data.diff — the old code read data.items, a field clist never
// returns, so GetSectorStocks silently yielded an empty list (sector constituents / hot pool empty).
// diff arrives either as an array or as an index-keyed map; the map form is re-ordered by numeric
// key to preserve the server's po ordering. items is kept only as a compatibility alias.
func decodeClistRows(raw json.RawMessage) []sectorStockRow {
	if len(raw) == 0 {
		return nil
	}
	var arr []sectorStockRow
	if err := json.Unmarshal(raw, &arr); err == nil {
		return arr
	}
	var m map[string]sectorStockRow
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	rows := make([]sectorStockRow, 0, len(m))
	keys := make([]int, 0, len(m))
	for k := range m {
		if n, aerr := strconv.Atoi(k); aerr == nil {
			keys = append(keys, n)
		}
	}
	sort.Ints(keys)
	for _, k := range keys {
		rows = append(rows, m[strconv.Itoa(k)])
	}
	if len(keys) != len(m) {
		// 非数值 key：按 map 原序补齐，宁可顺序不确定也不丢行。
		for k, v := range m {
			if _, aerr := strconv.Atoi(k); aerr != nil {
				rows = append(rows, v)
			}
		}
	}
	return rows
}

// parseSectorStocks 解析东方财富板块成分股 JSON。
// 行集合取 data.diff（数组或索引映射两种形态，见 decodeClistRows），data.items 作兼容别名。
// 价格字段 F2/F15/F16/F17/F18 单位为分，需 ÷100 转换为元。
// 涨跌幅 F3 单位为基点（1 基点 = 0.01%），需 ÷100 转换为百分数。
// parseSectorStocks parses the EastMoney sector-constituent JSON. Rows come from data.diff
// (array or index-keyed map — see decodeClistRows), with data.items accepted as an alias.
// Price fields (F2/F15/F16/F17/F18) are in cents (/100 to Yuan); F3 is a basis-point value.
func parseSectorStocks(body []byte) ([]StockInfo, error) {
	var raw struct {
		Data struct {
			Diff  json.RawMessage `json:"diff"`  // 首选行集合（数组或索引映射）
			Items json.RawMessage `json:"items"` // 兼容别名（历史上游/夹具形态）
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("eastmoney sector stocks json: %v", err)
	}
	rows := decodeClistRows(raw.Data.Diff)
	if len(rows) == 0 {
		rows = decodeClistRows(raw.Data.Items)
	}
	// 逐行组装板块成分股列表（价格字段以「分」为单位需 ÷100，涨跌幅为 ×100 的千分数）。
	stocks := make([]StockInfo, 0, len(rows))
	for _, item := range rows {
		if item.F12 == "" {
			continue
		}
		stocks = append(stocks, StockInfo{
			Code:      item.F12,
			Name:      item.F14,
			Price:     item.F2 / 100,
			ChangePct: item.F3 / 100,
			High:      item.F15 / 100,
			Low:       item.F16 / 100,
			Open:      item.F17 / 100,
			Close:     item.F18 / 100,
			PrevClose: item.F18 / 100, // §P1-5 显式昨收（东财列表 F18）
			Volume:    item.F5,
			Amount:    item.F6,
			Turnover:  item.F7,
		})
	}
	return stocks, nil
}

// ── 新浪 K 线 ──

// GetSinaKLine 获取新浪财经日 K 线数据。
// code 为股票代码，count 为请求的 K 线根数（通常 30-120）。
// 仅支持日线（period="101"）。
// GetSinaKLine fetches Sina daily K-line data (daily only, period "101").
func (m *MarketAPI) GetSinaKLine(code string, count int) ([]KLine, error) {
	// Sina KLine 需要 sh/sz 前缀（如 sh600519），不能用 EastMoney 的 1.600519 格式
	prefix := "sh"
	if !strings.HasPrefix(code, "6") && !strings.HasPrefix(code, "5") {
		prefix = "sz"
	}
	url := fmt.Sprintf("https://money.finance.sina.com.cn/quotes_service/api/json_v2.php/CN_MarketData.getKLineData?symbol=%s%s&scale=240&datalen=%d", prefix, code, count)
	SinaLimiter.Wait()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("sina kline request: %v", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 14) AppleWebKit/537.36")
	req.Header.Set("Referer", "https://finance.sina.com.cn")
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sina kline http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("sina kline read: %v", err)
	}
	return parseSinaKLine(body)
}

// sinaKLineRaw 新浪 K 线数据原始行。
// sinaKLineRaw is one raw Sina K-line row.
type sinaKLineRaw struct {
	Day    string `json:"day"`    // 日期（yyyy-mm-dd）
	Open   string `json:"open"`   // 开盘价
	High   string `json:"high"`   // 最高价
	Low    string `json:"low"`    // 最低价
	Close  string `json:"close"`  // 收盘价
	Volume string `json:"volume"` // 成交量
	Amount string `json:"amount"` // 成交额
}

// GetSinaMinuteKLine 获取新浪财经分钟级 K 线。
// scale 为分钟数（1/5/15/30/60），count 为返回的K线根数。
// 分钟K线的 day 字段为 "YYYY-MM-DD HH:MM:SS" 格式，解析逻辑与日线不同。
// GetSinaMinuteKLine fetches Sina minute-level K-lines; scale is 1/5/15/30/60,
// and minute rows use "YYYY-MM-DD HH:MM:SS" timestamps (parsed differently).
func (m *MarketAPI) GetSinaMinuteKLine(code string, scale, count int) ([]KLine, error) {
	prefix := "sh"
	if !strings.HasPrefix(code, "6") && !strings.HasPrefix(code, "5") {
		prefix = "sz"
	}
	url := fmt.Sprintf("https://money.finance.sina.com.cn/quotes_service/api/json_v2.php/CN_MarketData.getKLineData?symbol=%s%s&scale=%d&ma=no&datalen=%d", prefix, code, scale, count)
	SinaLimiter.Wait()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("sina minute kline request: %v", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 14) AppleWebKit/537.36")
	req.Header.Set("Referer", "https://finance.sina.com.cn")
	// 发送请求并读取响应体，随后解析 JSON K 线数组。
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sina minute kline http: %v", err)
	}
	defer resp.Body.Close()
	// §N-12a：HTTP 层必须验状态码/Content-Type/空体——旧实现把 4xx/5xx 的 JSON 错误页
	// 也当 K 线解析，或对空体报出 "unexpected end of JSON input" 这种对客无意义的内部串。
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sina minute kline status: %d", resp.StatusCode)
	}
	if ct := strings.ToLower(resp.Header.Get("Content-Type")); ct != "" && !strings.Contains(ct, "json") {
		return nil, fmt.Errorf("sina minute kline content-type: %s", ct)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("sina minute kline read: %v", err)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, fmt.Errorf("sina minute kline empty body")
	}
	var raw []sinaKLineRaw
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("sina minute kline json: %v", err)
	}
	// null 与 [] 都是“该标的没有分钟数据”的合法信封，归 no_data，不再冒充源故障
	if len(raw) == 0 {
		return nil, ErrNoMinuteData
	}
	klines := make([]KLine, 0, len(raw))
	for _, r := range raw {
		if r.Day == "" {
			continue
		}
		// 一律按中国时区 cst 解析（显式 Asia/Shanghai），避免依赖运行机 time.Local 漂移。
		t, err := time.ParseInLocation("2006-01-02 15:04:05", r.Day, cst)
		if err != nil {
			continue
		}
		open, _ := strconv.ParseFloat(r.Open, 64)
		high, _ := strconv.ParseFloat(r.High, 64)
		low, _ := strconv.ParseFloat(r.Low, 64)
		close, _ := strconv.ParseFloat(r.Close, 64)
		volume, _ := strconv.ParseFloat(r.Volume, 64)
		amount, _ := strconv.ParseFloat(r.Amount, 64)
		klines = append(klines, KLine{
			Date:   t,
			Open:   open,
			High:   high,
			Low:    low,
			Close:  close,
			Volume: volume,
			Amount: amount,
		})
	}
	// 有行但全部被时间解析拒收：视作该标的无可用分钟数据（不是源故障）
	if len(klines) == 0 {
		return nil, ErrNoMinuteData
	}
	// 分钟数据源时间序不固定，统一按时间升序排序
	sort.Slice(klines, func(i, j int) bool {
		return klines[i].Date.Before(klines[j].Date)
	})
	return klines, nil
}

// parseSinaKLine 解析新浪 K 线 JSON 数组。
// 每行包含 day/open/high/low/close/volume/amount 字段。
// 返回按日期升序排列的 KLine 切片。
// parseSinaKLine parses a Sina K-line JSON array into time-ascending KLine rows.
func parseSinaKLine(body []byte) ([]KLine, error) {
	var raw []sinaKLineRaw
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("sina kline json: %v", err)
	}
	klines := make([]KLine, 0, len(raw))
	for _, r := range raw {
		if r.Day == "" {
			continue
		}
		// 按中国时区 cst 解析日期（与分钟K保持一致口径，避免跨源时间比较错位）。
		t, err := time.ParseInLocation("2006-01-02", r.Day, cst)
		if err != nil {
			continue
		}
		open, _ := strconv.ParseFloat(r.Open, 64)
		high, _ := strconv.ParseFloat(r.High, 64)
		low, _ := strconv.ParseFloat(r.Low, 64)
		close, _ := strconv.ParseFloat(r.Close, 64)
		volume, _ := strconv.ParseFloat(r.Volume, 64)
		amount, _ := strconv.ParseFloat(r.Amount, 64)
		klines = append(klines, KLine{
			Date:   t,
			Open:   open,
			High:   high,
			Low:    low,
			Close:  close,
			Volume: volume,
			Amount: amount,
		})
	}
	// 新浪返回的是升序（旧->新），但历史上曾返回倒序，统一按时间升序排序保证稳健
	sort.SliceStable(klines, func(i, j int) bool {
		return klines[i].Date.Before(klines[j].Date)
	})
	return klines, nil
}

// ── 东方财富 K 线 ──

// GetKLine 获取东方财富 K 线数据。
// code 为股票代码，period 为周期（101=日线，102=周线，103=月线），count 为根数。
// GetKLine fetches EastMoney K-lines; period 101=day,102=week,103=month.
func (m *MarketAPI) GetKLine(code, period string, count int) ([]KLine, error) {
	return m.klineBySecID(secID(code), period, count)
}

// klineBySecID 按给定 secid 拉 K 线（个股/指数共用；§D1 指数 MA20 用指数 secid）。
// 复权口径统一：强制前复权(qfq, klineFQT=1)。全系统 K 线只能走此入口，
// 严禁在此混用后复权(hfq)或不复权，否则与下游均线/涨跌幅计算口径冲突。
// klineBySecID pulls K-lines by secid (shared by stocks/index). Adjustment is pinned to
// forward-adjusted (qfq); mixing hfq/unadjusted here corrupts downstream MA/pct math.
func (m *MarketAPI) klineBySecID(sid, period string, count int) ([]KLine, error) {
	// fqt 参数恒为前复权(qfq)，由 klineFQT 常量统一注入，杜绝跨源复权混算。
	url := fmt.Sprintf("https://push2.eastmoney.com/api/qt/stock/kline/get?secid=%s&klt=%s&lmt=%d&fqt=%s", sid, period, count, klineFQT)
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(url, emReferer)
	if err != nil {
		return nil, fmt.Errorf("eastmoney kline http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("eastmoney kline read: %v", err)
	}
	var raw struct {
		Data struct {
			KLines []string `json:"klines"` // K 线 CSV 行数组
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("eastmoney kline json: %v", err)
	}
	return parseEastMoneyKLine(raw.Data.KLines)
}

// parseEastMoneyKLine 解析东方财富 K 线 CSV 字符串数组。
// 每行格式：date,open,high,low,close,volume,amount[,...]
// parseEastMoneyKLine parses EastMoney K-line CSV rows:
// each line is date,open,high,low,close,volume,amount[, ...].
func parseEastMoneyKLine(rawLines []string) ([]KLine, error) {
	klines := make([]KLine, 0, len(rawLines))
	for _, line := range rawLines {
		parts := strings.Split(line, ",")
		if len(parts) < 7 {
			continue
		}
		// 统一用中国时区 cst 解析（禁止 time.Parse 默认 UTC，否则分钟K错 8 小时）。
		// 日线仅日期 "2006-01-02"；分钟线形如 "2006-01-02 15:04"。
		// Parse in the China zone cst (never time.Parse's UTC, which drifts minute K by 8h).
		// Daily rows are date-only "2006-01-02"; minute rows look like "2006-01-02 15:04".
		t, err := time.ParseInLocation("2006-01-02", parts[0], cst)
		if err != nil {
			// 分钟级别行带时分，回退到日期时间格式（仍按 cst 解析，消灭 8 小时错位）。
			t, err = time.ParseInLocation("2006-01-02 15:04", parts[0], cst)
			if err != nil {
				continue
			}
		}
		klines = append(klines, KLine{
			Date:   t,
			Open:   toFloat64(parts[1]),
			High:   toFloat64(parts[2]),
			Low:    toFloat64(parts[3]),
			Close:  toFloat64(parts[4]),
			Volume: toFloat64(parts[5]) * 100, // §修复 D1（2026-08-29）：东财 push2 kline volume 单位为手，
			// 实时行情 F47 已按 手→股(×100) 对齐（见 stockQuote 解析），此处漏乘导致 K 线量纲偏小、
			// 量比/换手等指标与实时口径不一致。统一乘 100 归为股。
			Amount: toFloat64(parts[6]),
		})
	}
	return klines, nil
}

// ── 新浪财经新闻 ──

// GetSinaNews 获取新浪财经新闻（快讯/滚动）。
// pageSize 限制返回条数。
// ValidateKLine §修复 D8（2026-08-29）：复权/解析异常的 K 线（复权口径错乱、脏数、零/负收盘价）
// 会污染下游均线/涨跌幅/打分。此处做粗粒度断言：丢弃含零/负收盘价或 NaN 的序列，
// 迫使上层降级链回落到第二源，而非把错误数据喂给指标计算。
func ValidateKLine(klines []KLine) bool {
	if len(klines) == 0 {
		return false
	}
	for _, k := range klines {
		if k.Close <= 0 || k.Open <= 0 || k.High <= 0 || k.Low <= 0 {
			return false
		}
		if math.IsNaN(k.Close) || math.IsNaN(k.Volume) {
			return false
		}
	}
	return true
}
