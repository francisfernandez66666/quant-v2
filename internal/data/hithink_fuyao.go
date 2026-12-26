// hithink_fuyao.go — 同花顺（fuyao.aicubes.cn）官方数据扩展客户端。
//
// 纳入范围（docs/PLAN_FUYAO_SANDBOX_OPTIMIZATION_20261225.md）：
//   - 批次 A：ticker 元数据 / 行业概念目录 / 成分 / 个股反查；
//   - 批次 B/C/D 的方法在本文件后续分段追加（未开放端内接口一律不得出现在此文件）。
//
// 复用 HithinkClient 的 X-api-key / 5QPS 令牌桶 / 统一信封与 429 精确分类（hithink.go::get）。
// 每个方法只做只读 GET；分页循环按 len(item) < limit 或上游游标终止，绝不自增重试循环。
package data

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"quant-trading-v2/internal/cntime"
)

// ── 时间换算（固定 UTC+8，禁止宿主机本地时区）──

// FuyaoDayFromMs 毫秒时间戳 → 北京日 YYYYMMDD；越界/<=0 返回空串。
func FuyaoDayFromMs(ms int64) string { return PoolDayCompact(ms) }

// FuyaoDayDashFromMs 毫秒时间戳 → 北京日 YYYY-MM-DD；越界/<=0 返回空串。
func FuyaoDayDashFromMs(ms int64) string {
	d := PoolDayCompact(ms)
	if d == "" || len(d) != 8 {
		return ""
	}
	return d[:4] + "-" + d[4:6] + "-" + d[6:8]
}

// ── 批次 A：ticker 元数据 ──

// HithinkTicker GET /api/meta/tickers/list 条目。
// 三日期字段（end_date/last_trade_date/last_delivery_date）原样保留，不得单独拿
// last_trade_date 当退市判据；list_date 为上市自然日 YYYY-MM-DD（固定北京口径即可）。
type HithinkTicker struct {
	ThsCode          string  `json:"thscode"`
	Ticker           string  `json:"ticker"`
	Name             *string `json:"name"`
	Exchange         *string `json:"exchange"`
	AssetType        *string `json:"asset_type"`
	Currency         *string `json:"currency"`
	ListDate         *string `json:"list_date"`
	EndDate          *string `json:"end_date"`
	LastTradeDate    *string `json:"last_trade_date"`
	LastDeliveryDate *string `json:"last_delivery_date"`
}

// TickersList 全量翻页拉取 ticker 元数据（无 total：len(item) < limit 终止）。
// assetType 支持单值或逗号分隔多值；空串=全部。
func (c *HithinkClient) TickersList(ctx context.Context, assetType string) ([]HithinkTicker, error) {
	const pageLimit = 1000
	const maxPages = 1000 // 防御：上游异常重复整页时不会无限循环
	// 逐页累加（最坏 maxPages 页）：每页带 limit/offset，返回不足一页即视为最后一页。
	out := make([]HithinkTicker, 0, pageLimit)
	for page := 0; page < maxPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p := url.Values{}
		if strings.TrimSpace(assetType) != "" {
			p.Set("asset_type", strings.TrimSpace(assetType))
		}
		p.Set("limit", fmt.Sprintf("%d", pageLimit))
		p.Set("offset", fmt.Sprintf("%d", page*pageLimit))
		var resp struct {
			Timestamp int64           `json:"timestamp"`
			Item      []HithinkTicker `json:"item"`
		}
		if err := c.get("/api/meta/tickers/list", p, &resp); err != nil {
			return nil, err
		}
		out = append(out, resp.Item...)
		if len(resp.Item) < pageLimit {
			return out, nil
		}
	}
	return out, nil
}

// ── 批次 A：行业/概念目录、成分与个股反查 ──

// HithinkIndexItem 指数目录条目（响应无 tag 字段，由调用方按请求参数落库）。
type HithinkIndexItem struct {
	ThsCode string `json:"thscode"`
	Name    string `json:"name"`
}

// IndexCatalog 拉取指数目录（无分页）。tag 显式传 industry 或 cn_concept（服务端缺省 cn_concept）。
func (c *HithinkClient) IndexCatalog(ctx context.Context, tag string) ([]HithinkIndexItem, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := url.Values{}
	if strings.TrimSpace(tag) != "" {
		p.Set("tag", strings.TrimSpace(tag))
	}
	var resp struct {
		Timestamp int64              `json:"timestamp"`
		Item      []HithinkIndexItem `json:"item"`
	}
	if err := c.get("/api/a-share-index/catalog/ths-index-list", p, &resp); err != nil {
		return nil, err
	}
	return resp.Item, nil
}

// HithinkConstituentItem 单指数成分条目。
type HithinkConstituentItem struct {
	ThsCode string `json:"thscode"`
	Ticker  string `json:"ticker"`
	Name    string `json:"name"`
}

// IndexConstituents 拉取单个指数的成分（接口不接受逗号多指数）。
func (c *HithinkClient) IndexConstituents(ctx context.Context, indexCode string) ([]HithinkConstituentItem, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	indexCode = strings.TrimSpace(indexCode)
	if indexCode == "" {
		return nil, fmt.Errorf("hithink: 成分查询 indexCode 不能为空")
	}
	p := url.Values{}
	p.Set("thscode", indexCode)
	var resp struct {
		Timestamp int64                    `json:"timestamp"`
		Item      []HithinkConstituentItem `json:"item"`
	}
	if err := c.get("/api/a-share-index/constituents/ths-stock-list", p, &resp); err != nil {
		return nil, err
	}
	return resp.Item, nil
}

// HithinkIndexRef 个股所属指数引用。
type HithinkIndexRef struct {
	ThsCode string `json:"thscode"`
	Name    string `json:"name"`
	Type    string `json:"type"`
}

// HithinkStockMembership 个股反查响应条目。
type HithinkStockMembership struct {
	ThsCode   string            `json:"thscode"`
	IndexList []HithinkIndexRef `json:"index_list"`
}

// StockIndexMemberships 个股反查所属指数（单批 ≤100 只，type 大小写敏感，空串=全部四类）。
func (c *HithinkClient) StockIndexMemberships(ctx context.Context, codes []string, typ string) ([]HithinkStockMembership, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleaned := make([]string, 0, len(codes))
	for _, s := range codes {
		if s = strings.TrimSpace(s); s != "" {
			cleaned = append(cleaned, s)
		}
	}
	if len(cleaned) == 0 {
		return nil, fmt.Errorf("hithink: 个股反查 thscode 不能为空")
	}
	if len(cleaned) > 100 {
		return nil, fmt.Errorf("hithink: 个股反查单批最多 100 只（当前 %d）", len(cleaned))
	}
	p := url.Values{}
	p.Set("thscode", strings.Join(cleaned, ","))
	if typ != "" {
		p.Set("type", typ)
	}
	var resp struct {
		Timestamp int64                    `json:"timestamp"`
		Item      []HithinkStockMembership `json:"item"`
	}
	if err := c.get("/api/a-share-index/constituents/ths-index-list-by-stock", p, &resp); err != nil {
		return nil, err
	}
	return resp.Item, nil
}

// BeijingDayDashNow 北京时间今日 YYYY-MM-DD（供同步层默认目标日/日志用）。
func BeijingDayDashNow() string {
	return cntime.Now().In(cntime.Loc).Format("2006-01-02")
}

// ── 批次 B：三大报表（单只与批量嵌套分组）──

// hithinkFlexString 保留 JSON 原始 token 的字符串类型：
// 游标 next_ctime 可能是数字、科学计数法或字符串，一律按原样回传，绝不转 float 丢精度。
type hithinkFlexString string

// UnmarshalJSON 实现“字符串/数字原样保留”。
func (f *hithinkFlexString) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var out string
		if err := json.Unmarshal(b, &out); err != nil {
			return err
		}
		*f = hithinkFlexString(out)
		return nil
	}
	if s == "null" {
		*f = ""
		return nil
	}
	*f = hithinkFlexString(s)
	return nil
}

// HithinkFinStatement 三大报表通用行（按接口字段原样；未用列保持 nil）。
type HithinkFinStatement struct {
	Thscode      string  `json:"thscode"`
	Ticker       string  `json:"ticker"`
	Period       *string `json:"period"`
	FiscalYear   *int64  `json:"fiscal_year"`
	FiscalPeriod *string `json:"fiscal_period"`
	ReportDateMs *int64  `json:"report_date_ms"`
	PeriodEndMs  *int64  `json:"period_end_ms"`
	Currency     *string `json:"currency"`
	// 利润表
	OperatingIncome                *float64 `json:"operating_income"`
	OperatingCosts                 *float64 `json:"operating_costs"`
	OperatingExpenses              *float64 `json:"operating_expenses"`
	SalesFee                       *float64 `json:"sales_fee"`
	ManageFee                      *float64 `json:"manage_fee"`
	ResearchAndDevelopmentExpenses *float64 `json:"research_and_development_expenses"`
	OperatingProfit                *float64 `json:"operating_profit"`
	InterestExpenses               *float64 `json:"interest_expenses"`
	ProfitTotal                    *float64 `json:"profit_total"`
	IncomeTaxExpense               *float64 `json:"income_tax_expense"`
	NetProfit                      *float64 `json:"net_profit"`
	ParentHolderNetProfit          *float64 `json:"parent_holder_net_profit"`
	BasicEps                       *float64 `json:"basic_eps"`
	// 资产负债表
	AssetsTotal         *float64 `json:"assets_total"`
	TotalCurrentAssets  *float64 `json:"total_current_assets"`
	NonCurrentNetsTotal *float64 `json:"non_current_nets_total"`
	Cash                *float64 `json:"cash"`
	AccountsReceivable  *float64 `json:"accounts_receivable"`
	TotalDebt           *float64 `json:"total_debt"`
	HolderEquityTotal   *float64 `json:"holder_equity_total"`
	// 现金流量表
	ActCashFlowNet                  *float64 `json:"act_cash_flow_net"`
	InvestCashFlowNet               *float64 `json:"invest_cash_flow_net"`
	FinancingCashFlowNet            *float64 `json:"financing_cash_flow_net"`
	PayFixedAssetsEtcCash           *float64 `json:"pay_fixed_assets_etc_cash"`
	PayDividendsProfitsInterestCash *float64 `json:"pay_dividends_profits_interest_cash"`
	CashEquivalentsNetAddition      *float64 `json:"cash_equivalents_net_addition"`
}

// HithinkFinGroup 批量报表嵌套分组（合法空组保留）。
type HithinkFinGroup struct {
	Thscode   string                `json:"thscode"`
	Timestamp *int64                `json:"timestamp"`
	Item      []HithinkFinStatement `json:"item"`
}

// finStatementsPath 按报表种类与是否批量返回接口路径。
func finStatementsPath(kind string, batch bool) (string, error) {
	var base string
	switch kind {
	case "income":
		base = "income-statements"
	case "balance":
		base = "balance-sheets"
	case "cashflow":
		base = "cash-flow-statements"
	default:
		return "", fmt.Errorf("hithink: 未知报表种类 %q", kind)
	}
	if batch {
		return "/api/a-share/financials/" + base + "-batch", nil
	}
	return "/api/a-share/financials/" + base, nil
}

// FinStatementsBatch 批量三大报表（≤10 只一批，响应 data.item[]{thscode,timestamp,item[]}）。
func (c *HithinkClient) FinStatementsBatch(ctx context.Context, kind string, thscodes []string, period string, limit int) ([]HithinkFinGroup, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := finStatementsPath(kind, true)
	if err != nil {
		return nil, err
	}
	cleaned := make([]string, 0, len(thscodes))
	for _, s := range thscodes {
		if s = strings.TrimSpace(s); s != "" {
			cleaned = append(cleaned, s)
		}
	}
	if len(cleaned) == 0 {
		return nil, fmt.Errorf("hithink: 报表批量 thscodes 不能为空")
	}
	if len(cleaned) > 10 {
		return nil, fmt.Errorf("hithink: 报表批量单请求最多 10 只（当前 %d）", len(cleaned))
	}
	p := url.Values{}
	p.Set("thscodes", strings.Join(cleaned, ","))
	if period != "" {
		p.Set("period", period)
	}
	if limit > 0 {
		p.Set("limit", fmt.Sprintf("%d", limit))
	}
	var resp struct {
		Timestamp int64             `json:"timestamp"`
		Item      []HithinkFinGroup `json:"item"`
	}
	if err := c.get(path, p, &resp); err != nil {
		return nil, err
	}
	return resp.Item, nil
}

// FinStatementsSingle 单只三大报表（降级路径）。
func (c *HithinkClient) FinStatementsSingle(ctx context.Context, kind, thscode, period string, limit int) ([]HithinkFinStatement, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := finStatementsPath(kind, false)
	if err != nil {
		return nil, err
	}
	thscode = strings.TrimSpace(thscode)
	if thscode == "" {
		return nil, fmt.Errorf("hithink: 报表单只 thscode 不能为空")
	}
	p := url.Values{}
	p.Set("thscode", thscode)
	if period != "" {
		p.Set("period", period)
	}
	if limit > 0 {
		p.Set("limit", fmt.Sprintf("%d", limit))
	}
	var resp struct {
		Thscode   string                `json:"thscode"`
		Timestamp *int64                `json:"timestamp"`
		Item      []HithinkFinStatement `json:"item"`
		Items     []HithinkFinStatement `json:"items"` // 兼容列表直出形态
	}
	if err := c.get(path, p, &resp); err != nil {
		return nil, err
	}
	if len(resp.Item) > 0 {
		return resp.Item, nil
	}
	return resp.Items, nil
}

// ── 批次 B：公告 / 快讯 / 个股分时新闻 / 异动解读 ──

// HithinkNoticeItem 公告列表条目。
type HithinkNoticeItem struct {
	Seq      hithinkFlexString `json:"seq"`
	Guid     *string           `json:"guid"`
	Title    *string           `json:"title"`
	Time     *string           `json:"time"`
	Date     *string           `json:"date"`
	Type     *string           `json:"type"`
	PcURL    *string           `json:"pc_url"`
	NoteType *string           `json:"note_type"`
}

// HithinkNoticeList 公告列表响应（next_ctime 原始字符串游标）。
type HithinkNoticeList struct {
	Items      []HithinkNoticeItem `json:"items"`
	Total      *int                `json:"total"`
	IsClassify *bool               `json:"is_classify"`
	NextCtime  hithinkFlexString   `json:"next_ctime"`
}

// NoticeList 公告列表（thscode 必填；ctime 首屏 "0"，按 next_ctime 原样续翻）。
func (c *HithinkClient) NoticeList(ctx context.Context, thscode, ctime string, limit int) (*HithinkNoticeList, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	thscode = strings.TrimSpace(thscode)
	if thscode == "" {
		return nil, fmt.Errorf("hithink: 公告列表 thscode 不能为空")
	}
	p := url.Values{}
	p.Set("thscode", thscode)
	if ctime == "" {
		ctime = "0"
	}
	p.Set("ctime", ctime)
	if limit > 0 {
		p.Set("limit", fmt.Sprintf("%d", limit))
	}
	p.Set("classify", "all")
	var out HithinkNoticeList
	if err := c.get("/api/news/notice/list", p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// HithinkNoticeSummary 公告详情 summary 字段（可为 null）。
type HithinkNoticeSummary struct {
	NoticeType *string `json:"notice_type"`
	Items      []struct {
		Title   *string `json:"title"`
		Content *string `json:"content"`
	} `json:"items"`
}

// HithinkNoticeDetail 公告详情（无顶层 interpretation；解读在 summary/monthly_report_interpretation）。
type HithinkNoticeDetail struct {
	Seq                   hithinkFlexString `json:"seq"`
	Guid                  *string           `json:"guid"`
	Title                 *string           `json:"title"`
	ReportPeriod          *string           `json:"report_period"`
	Summary               json.RawMessage   `json:"summary"`
	MonthlyInterpretation json.RawMessage   `json:"monthly_report_interpretation"`
}

// NoticeDetail 公告详情（seq 必填）。
func (c *HithinkClient) NoticeDetail(ctx context.Context, seq string) (*HithinkNoticeDetail, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	seq = strings.TrimSpace(seq)
	if seq == "" {
		return nil, fmt.Errorf("hithink: 公告详情 seq 不能为空")
	}
	p := url.Values{}
	p.Set("seq", seq)
	var out HithinkNoticeDetail
	if err := c.get("/api/news/notice/detail", p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// HithinkFlashItem 快讯条目。
type HithinkFlashItem struct {
	ID           string            `json:"id"`
	Seq          hithinkFlexString `json:"seq"`
	TagID        hithinkFlexString `json:"tag_id"`
	Title        *string           `json:"title"`
	EncodedURL   *string           `json:"encoded_url"`
	Summary      *string           `json:"summary"`
	Tags         []json.RawMessage `json:"tags"`
	CreateTimeMs *int64            `json:"create_time_ms"`
	UpdateTimeMs *int64            `json:"update_time_ms"`
	PicURL       *string           `json:"pic_url"`
}

// FlashList 快讯列表（tag_id/seq 必填；无 limit，用末条 seq 续翻）。
func (c *HithinkClient) FlashList(ctx context.Context, tagID, seq string) ([]HithinkFlashItem, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tagID = strings.TrimSpace(tagID)
	seq = strings.TrimSpace(seq)
	if tagID == "" || seq == "" {
		return nil, fmt.Errorf("hithink: 快讯 tag_id/seq 均必填")
	}
	p := url.Values{}
	p.Set("tag_id", tagID)
	p.Set("seq", seq)
	var resp struct {
		Items []HithinkFlashItem `json:"items"`
	}
	if err := c.get("/api/news/flash/list", p, &resp); err != nil {
		return nil, err
	}
	return resp.Items, nil
}

// HithinkTimelineItem 个股分时新闻条目。
type HithinkTimelineItem struct {
	ID            string            `json:"id"`
	Type          hithinkFlexString `json:"type"` // 实响应为数字（如 1/2），兼容字符串/null
	Title         *string           `json:"title"`
	Author        *string           `json:"author"`
	Source        *string           `json:"source"`
	Summary       *string           `json:"summary"`
	PublishTimeMs *int64            `json:"publish_time_ms"`
	JumpURL       *string           `json:"jump_url"`
	PicURL        *string           `json:"pic_url"`
}

// HithinkTimelineResp 个股分时新闻响应（offset 原样续传，按 items[].id 去重）。
type HithinkTimelineResp struct {
	Items   []HithinkTimelineItem `json:"items"`
	HasMore bool                  `json:"has_more"`
	Offset  hithinkFlexString     `json:"offset"`
}

// StockNewsTimeline 个股分时新闻。
func (c *HithinkClient) StockNewsTimeline(ctx context.Context, thscode, offset string, size int) (*HithinkTimelineResp, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	thscode = strings.TrimSpace(thscode)
	if thscode == "" {
		return nil, fmt.Errorf("hithink: 分时新闻 thscode 不能为空")
	}
	p := url.Values{}
	p.Set("thscode", thscode)
	if offset == "" {
		offset = "first"
	}
	p.Set("offset", offset)
	if size > 0 {
		p.Set("size", fmt.Sprintf("%d", size))
	}
	var out HithinkTimelineResp
	if err := c.get("/api/news/stock/timeline-list", p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// HithinkAnomalyAnalysisItem 异动解读条目。
type HithinkAnomalyAnalysisItem struct {
	AnalysisID        string   `json:"analysis_id"`
	Domain            *string  `json:"domain"`
	AnalysisContent   *string  `json:"analysis_content"`
	KeyWordList       []string `json:"key_word_list"`
	AnomalyType       *string  `json:"anomaly_type"`
	TagCode           *string  `json:"tag_code"`
	TagName           *string  `json:"tag_name"`
	LinkURL           *string  `json:"link_url"`
	CreateTime        *int64   `json:"create_time"`
	LastAnomalyTime   *int64   `json:"last_anomaly_time"`
	FirstPublishTime  *int64   `json:"first_publish_time"`
	TagCodeUpdateTime *int64   `json:"tag_code_update_time"`
}

// NewsAnomalyAnalysis 异动解读（begin/end 必填 YYYY-MM-DD，thscode 可选；返回 items 与 was_truncated）。
func (c *HithinkClient) NewsAnomalyAnalysis(ctx context.Context, beginDate, endDate, thscode string) ([]HithinkAnomalyAnalysisItem, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(beginDate) == "" || strings.TrimSpace(endDate) == "" {
		return nil, false, fmt.Errorf("hithink: 异动解读 begin_date/end_date 必填")
	}
	p := url.Values{}
	p.Set("begin_date", beginDate)
	p.Set("end_date", endDate)
	if strings.TrimSpace(thscode) != "" {
		p.Set("thscode", strings.TrimSpace(thscode))
	}
	var resp struct {
		Items        []HithinkAnomalyAnalysisItem `json:"items"`
		WasTruncated bool                         `json:"was_truncated"`
	}
	if err := c.get("/api/news/anomaly/analysis", p, &resp); err != nil {
		return nil, false, err
	}
	return resp.Items, resp.WasTruncated, nil
}

// ── 批次 C：涨停统计 / 热榜 ──

// HithinkLimitUpStatsPageBoard 涨停统计板位。
type HithinkLimitUpStatsPageBoard struct {
	BoardLevel    string   `json:"board_level"`
	StockCount    *int64   `json:"stock_count"`
	PromotionRate *float64 `json:"promotion_rate"`
}

// HithinkLimitUpStatsExactBoard 精确连板家数。
type HithinkLimitUpStatsExactBoard struct {
	BoardNum   *int64 `json:"board_num"`
	StockCount *int64 `json:"stock_count"`
}

// HithinkLimitUpStats 涨停市场统计响应。
type HithinkLimitUpStats struct {
	TradeDate                string                          `json:"trade_date"`
	SealRate                 *float64                        `json:"seal_rate"`
	OpenStockCount           *int64                          `json:"open_stock_count"`
	LimitUpStockCount        *int64                          `json:"limit_up_stock_count"`
	TouchedLimitUpStockCount *int64                          `json:"touched_limit_up_stock_count"`
	PageBoards               []HithinkLimitUpStatsPageBoard  `json:"page_boards"`
	ExactBoards              []HithinkLimitUpStatsExactBoard `json:"exact_boards"`
	Timestamp                *int64                          `json:"timestamp"`
}

// LimitUpStatistics 单日涨停市场统计（date 格式 YYYY-MM-DD；trade_date 必须与请求一致）。
func (c *HithinkClient) LimitUpStatistics(ctx context.Context, date string) (*HithinkLimitUpStats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := url.Values{}
	if strings.TrimSpace(date) != "" {
		p.Set("date", strings.TrimSpace(date))
	}
	var out HithinkLimitUpStats
	if err := c.get("/api/a-share/special-data/limit-up-statistics", p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// HithinkHotRankItem 热榜/飙升榜条目。
type HithinkHotRankItem struct {
	Thscode    string  `json:"thscode"`
	Ticker     *string `json:"ticker"`
	Name       *string `json:"name"`
	Rank       *int64  `json:"rank"`
	Heat       *string `json:"heat"`
	RankChange *int64  `json:"rank_change"`
	RankTrend  *string `json:"rank_trend"`
}

// HithinkHotListResp 热榜/飙升榜响应。
type HithinkHotListResp struct {
	Timestamp int64                `json:"timestamp"`
	Item      []HithinkHotRankItem `json:"item"`
}

// HotStockList 热榜（period=day|hour）。
func (c *HithinkClient) HotStockList(ctx context.Context, period string, limit int) (*HithinkHotListResp, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := url.Values{}
	if period != "" {
		p.Set("period", period)
	}
	if limit > 0 {
		p.Set("limit", fmt.Sprintf("%d", limit))
	}
	var out HithinkHotListResp
	if err := c.get("/api/a-share/special-data/hot-stock-list", p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SkyrocketList 飙升榜（period=day|hour）。
func (c *HithinkClient) SkyrocketList(ctx context.Context, period string, limit int) (*HithinkHotListResp, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := url.Values{}
	if period != "" {
		p.Set("period", period)
	}
	if limit > 0 {
		p.Set("limit", fmt.Sprintf("%d", limit))
	}
	var out HithinkHotListResp
	if err := c.get("/api/a-share/special-data/skyrocket-list", p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// HithinkHotHistoryItem 热榜历史条目。
type HithinkHotHistoryItem struct {
	Thscode string  `json:"thscode"`
	Ticker  *string `json:"ticker"`
	Name    *string `json:"name"`
	Rank    *int64  `json:"rank"`
}

// HithinkHotHistoryResp 热榜历史响应。
type HithinkHotHistoryResp struct {
	Date   string                  `json:"date"`
	DateMs *int64                  `json:"date_ms"`
	Item   []HithinkHotHistoryItem `json:"item"`
}

// HotStockListHistory 热榜历史（date 必填 YYYY-MM-DD）。
func (c *HithinkClient) HotStockListHistory(ctx context.Context, date string) (*HithinkHotHistoryResp, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := url.Values{}
	p.Set("date", strings.TrimSpace(date))
	var out HithinkHotHistoryResp
	if err := c.get("/api/a-share/special-data/hot-stock-list-history", p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// HithinkHotTrendItem 排名走势条目。
type HithinkHotTrendItem struct {
	Thscode string  `json:"thscode"`
	Ticker  *string `json:"ticker"`
	Date    string  `json:"date"`
	DateMs  *int64  `json:"date_ms"`
	Rank    *int64  `json:"rank"`
}

// HithinkHotTrendResp 排名走势响应。
type HithinkHotTrendResp struct {
	Timestamp int64                 `json:"timestamp"`
	Item      []HithinkHotTrendItem `json:"item"`
}

// HotStockRankTrend 排名走势（thscode/start_date/end_date 必填）。
func (c *HithinkClient) HotStockRankTrend(ctx context.Context, thscode, startDate, endDate string) (*HithinkHotTrendResp, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := url.Values{}
	p.Set("thscode", strings.TrimSpace(thscode))
	p.Set("start_date", strings.TrimSpace(startDate))
	p.Set("end_date", strings.TrimSpace(endDate))
	var out HithinkHotTrendResp
	if err := c.get("/api/a-share/special-data/hot-stock-rank-trend", p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ── 批次 D：集合竞价研究接口（仅研究表，不进 precalc/载体）──

// HithinkAuctionOpportunityItem 竞价机会条目（成交量单位未定义，严禁据此算量比）。
type HithinkAuctionOpportunityItem struct {
	Thscode        string   `json:"thscode"`
	Ticker         *string  `json:"ticker"`
	Name           *string  `json:"name"`
	WarnType       string   `json:"warn_type"`
	WarnName       *string  `json:"warn_name"`
	WarnTimestamp  *int64   `json:"warn_timestamp"`
	BidPrice       *float64 `json:"bid_price"`
	BidChangeRatio *float64 `json:"bid_change_ratio"`
	BidAmount      *float64 `json:"bid_amount"`
	PreviousAmount *float64 `json:"previous_amount"`
	BidVolume      *float64 `json:"bid_volume"`
	PreviousVolume *float64 `json:"previous_volume"`
	Explain        *string  `json:"explain"`
	Grade          *string  `json:"grade"`
	RelatedBlock   *string  `json:"related_block"`
}

// HithinkAuctionOpportunityPagination 竞价机会分页信息。
type HithinkAuctionOpportunityPagination struct {
	Page    *int  `json:"page"`
	Size    *int  `json:"size"`
	Total   *int  `json:"total"`
	HasNext *bool `json:"has_next"`
}

// HithinkAuctionOpportunitiesResp 竞价机会响应。
type HithinkAuctionOpportunitiesResp struct {
	Timestamp  *int64                               `json:"timestamp"`
	TradeDate  *string                              `json:"trade_date"`
	Mode       *string                              `json:"mode"`
	Item       []HithinkAuctionOpportunityItem      `json:"item"`
	Pagination *HithinkAuctionOpportunityPagination `json:"pagination"`
}

// AuctionOpportunitiesOpts 竞价机会查询参数（全部可选/默认由服务端决定）。
type AuctionOpportunitiesOpts struct {
	Date      string
	WarnTypes string
	Market    string
	ExcludeST bool
	Thscodes  []string
	SortBy    string
	SortOrder string
	Page      int
	Size      int
}

// AuctionStockOpportunities 集合竞价机会（仅研究落库；不参与任何策略/载体）。
func (c *HithinkClient) AuctionStockOpportunities(ctx context.Context, opts AuctionOpportunitiesOpts) (*HithinkAuctionOpportunitiesResp, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := url.Values{}
	if strings.TrimSpace(opts.Date) != "" {
		p.Set("date", strings.TrimSpace(opts.Date))
	}
	if strings.TrimSpace(opts.WarnTypes) != "" {
		p.Set("warn_types", strings.TrimSpace(opts.WarnTypes))
	}
	if strings.TrimSpace(opts.Market) != "" {
		p.Set("market", strings.TrimSpace(opts.Market))
	}
	if opts.ExcludeST {
		p.Set("exclude_st", "true")
	}
	if len(opts.Thscodes) > 0 {
		p.Set("thscodes", strings.Join(opts.Thscodes, ","))
	}
	if strings.TrimSpace(opts.SortBy) != "" {
		p.Set("sort_by", strings.TrimSpace(opts.SortBy))
	}
	if strings.TrimSpace(opts.SortOrder) != "" {
		p.Set("sort_order", strings.TrimSpace(opts.SortOrder))
	}
	if opts.Page > 0 {
		p.Set("page", fmt.Sprintf("%d", opts.Page))
	}
	if opts.Size > 0 {
		p.Set("size", fmt.Sprintf("%d", opts.Size))
	}
	var out HithinkAuctionOpportunitiesResp
	if err := c.get("/api/a-share/special-data/auction-stock-opportunities", p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// HithinkAuctionBenchmarkItem 短线风向标条目（auction_pct 百分数原值）。
type HithinkAuctionBenchmarkItem struct {
	Thscode    string   `json:"thscode"`
	Ticker     *string  `json:"ticker"`
	Name       *string  `json:"name"`
	AuctionPct *float64 `json:"auction_pct"`
	Tags       []string `json:"tags"`
}

// HithinkAuctionBenchmarkResp 短线风向标响应。
type HithinkAuctionBenchmarkResp struct {
	Timestamp *int64                        `json:"timestamp"`
	Date      *string                       `json:"date"`
	DateMs    *int64                        `json:"date_ms"`
	Item      []HithinkAuctionBenchmarkItem `json:"item"`
}

// AuctionShortTermBenchmark 短线风向标（date 可选 YYYY-MM-DD）。
func (c *HithinkClient) AuctionShortTermBenchmark(ctx context.Context, date string) (*HithinkAuctionBenchmarkResp, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := url.Values{}
	if strings.TrimSpace(date) != "" {
		p.Set("date", strings.TrimSpace(date))
	}
	var out HithinkAuctionBenchmarkResp
	if err := c.get("/api/a-share/auction/short-term-benchmark", p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
