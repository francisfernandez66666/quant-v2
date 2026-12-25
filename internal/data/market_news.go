// market_news.go：自 market.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package data

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	urlpkg "net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
)

// GetSinaNews 抓取新浪财经滚动快讯，pageSize 决定单次条数；走 SinaLimiter 限流，
// 只回原始条目，正文补全交给下游 GetArticle。
// §M3：出口统一记账真实健康数据（成功时间/连续错误数），供 NewsSourceHealth 消费。
// GetSinaNews fetches Sina Finance flash/rolling news capped by pageSize.
func (m *MarketAPI) GetSinaNews(pageSize int) ([]NewsItem, error) {
	items, err := m.fetchSinaNews(pageSize)
	m.recordNewsFetch(NewsSourceSina, err) // §M3 真实探测记账
	return items, err
}

// fetchSinaNews 新浪快讯抓取主体（原 GetSinaNews 实现，未改动逻辑）。
// fetchSinaNews is the original Sina news body (logic unchanged), wrapped by GetSinaNews.
func (m *MarketAPI) fetchSinaNews(pageSize int) ([]NewsItem, error) {
	url := fmt.Sprintf("https://feed.mix.sina.com.cn/api/roll/get?pageid=153&lid=2516&knum=%d", pageSize)
	// §ADAPTIVE-THROTTLE：冷却窗内 fast-fail；间距限流器照旧（两条机制各管一件事）。
	release, err := admitNews(newsScopeSina)
	if err != nil {
		return nil, err
	}
	defer release()
	// §ADAPTIVE-THROTTLE §3.6.4：scope 自己的节拍桶（共享 SinaLimiter 给行情/K线用，绝不动它）。
	PaceScope(newsScopeSina)
	SinaLimiter.Wait()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("sina news request: %v", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 14) AppleWebKit/537.36")
	req.Header.Set("Referer", "https://finance.sina.com.cn")
	resp, err := m.client.Do(req)
	if err != nil {
		observeNewsError(newsScopeSina)
		return nil, fmt.Errorf("sina news http: %v", err)
	}
	defer resp.Body.Close()
	// 旧实现不判状态码：429/503/403 会被当"取到空新闻"静默吞掉（读数只像上游没新闻）。
	if resp.StatusCode != http.StatusOK {
		observeNewsHTTP(newsScopeSina, resp)
		return nil, fmt.Errorf("sina news status=%d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		observeNewsError(newsScopeSina)
		return nil, fmt.Errorf("sina news read: %v", err)
	}
	log.Printf("sina news: got %d bytes", len(body))
	items, err := parseSinaNews(body)
	observeNewsBody(newsScopeSina, items, err)
	return items, err
}

// sinaNewsItemRaw 新浪新闻原始响应条目。
// sinaNewsItemRaw is one raw Sina news response item.
type sinaNewsItemRaw struct {
	Title    string `json:"title"`     // 标题
	Content  string `json:"content"`   // 内容/摘要
	ShowTime string `json:"show_time"` // 展示时间字符串
	Ctime    string `json:"ctime"`     // 发布时间字符串
	Url      string `json:"url"`       // 原文链接
}

// parseSinaNews 解析新浪新闻 JSON 响应。
// 提取标题、内容摘要、发布时间。
// parseSinaNews parses a Sina news JSON response, extracting title, summary and time.
func parseSinaNews(body []byte) ([]NewsItem, error) {
	var raw struct {
		Result struct {
			Data []sinaNewsItemRaw `json:"data"` // 新闻条目数组
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("sina news json: %v", err)
	}
	// 逐条组装新浪财经新闻（空标题跳过）。
	items := make([]NewsItem, 0, len(raw.Result.Data))
	for _, r := range raw.Result.Data {
		if r.Title == "" {
			continue
		}
		items = append(items, NewsItem{
			Title:    r.Title,
			Content:  r.Content,
			URL:      r.Url,
			Datetime: r.ShowTime,
			Source:   "新浪财经",
		})
	}
	return items, nil
}

// ── 东方财富新闻 ──

// GetEastMoneyNews 获取东方财富快讯。
// pageSize 限制返回条数。
// GetEastMoneyNews fetches EastMoney flash news capped by pageSize.
func (m *MarketAPI) GetEastMoneyNews(pageSize int) ([]NewsItem, error) {
	if pageSize <= 0 {
		pageSize = 20
	}
	apiURL := fmt.Sprintf("https://np-anotice-stock.eastmoney.com/api/security/announcement/query?page_size=%d&page_index=1&ann_type=fast", pageSize)
	// §ADAPTIVE-THROTTLE：冷却窗内 fast-fail（不 sleep）。东财族另有熔断器管"停"，
	// 这里只管"打多快"，两条机制各记各的 fail_streak（刻意不合并）。
	release, err := admitNews(newsScopeEM)
	if err != nil {
		return nil, err
	}
	defer release()
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(apiURL, emNewsReferer)
	if err != nil {
		observeNewsEMError(err)
		return nil, fmt.Errorf("eastmoney news http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		observeNewsError(newsScopeEM)
		return nil, fmt.Errorf("eastmoney news read: %v", err)
	}
	items, err := parseEastMoneyNews(body)
	observeNewsBody(newsScopeEM, items, err)
	return items, err
}

// parseEastMoneyNews 解析东方财富快讯 JSON。
// 提取标题、内容、发布时间。
// parseEastMoneyNews parses the EastMoney flash-news JSON.
func parseEastMoneyNews(body []byte) ([]NewsItem, error) {
	var raw struct {
		Data struct {
			List []struct {
				Title    string `json:"title"`     // 标题
				Content  string `json:"content"`   // 正文摘要
				ShowTime string `json:"show_time"` // 发布时间
				Source   string `json:"source"`    // 来源
			} `json:"list"` // 快讯列表
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("eastmoney news json: %v", err)
	}
	items := make([]NewsItem, 0, len(raw.Data.List))
	for _, n := range raw.Data.List {
		if n.Title == "" {
			continue
		}
		items = append(items, NewsItem{
			Title:    n.Title,
			Content:  n.Content,
			Datetime: n.ShowTime,
			Source:   "东方财富",
		})
	}
	return items, nil
}

// ── 同花顺快讯 ──

// GetTonghuashunNews 获取同花顺快讯（主力新闻源）。
// 同花顺快讯推送速度最快，作为新闻获取的首选数据源。
// API 端点：https://news.10jqka.com.cn/tapp/news/push/stock
// 当同花顺不可用时，降级到新浪或东方财富新闻。
// pageSize 限制返回条数。
// §M3：出口统一记账真实健康数据（kuaixun 键）。
// GetTonghuashunNews fetches Tonghuashun flash news (the preferred news source,
// fastest pump); falls back to Sina/EastMoney when unavailable.
func (m *MarketAPI) GetTonghuashunNews(pageSize int) ([]NewsItem, error) {
	items, err := m.fetchTonghuashunNews(pageSize)
	m.recordNewsFetch(NewsSourceTHSFlash, err) // §M3 真实探测记账
	return items, err
}

// fetchTonghuashunNews 同花顺快讯抓取主体（原 GetTonghuashunNews 实现，逻辑未变）。
// fetchTonghuashunNews is the original THS news body (logic unchanged).
func (m *MarketAPI) fetchTonghuashunNews(pageSize int) ([]NewsItem, error) {
	if pageSize <= 0 {
		pageSize = 20
	}
	url := fmt.Sprintf("https://news.10jqka.com.cn/tapp/news/push/stock?page=1&pagesize=%d", pageSize)
	release, err := admitNews(newsScopeTHS)
	if err != nil {
		return nil, err
	}
	defer release()
	// §ADAPTIVE-THROTTLE §3.6.4：news scope 自己的节拍桶（共享 THSLimiter 给行情/板块用）。
	PaceScope(newsScopeTHS)
	THSLimiter.Wait()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("ths news request: %v", err)
	}
	req.Header.Set("User-Agent", thsUserAgent)
	req.Header.Set("Referer", "https://www.10jqka.com.cn/")
	resp, err := m.client.Do(req)
	if err != nil {
		observeNewsError(newsScopeTHS)
		return nil, fmt.Errorf("ths news http: %v", err)
	}
	defer resp.Body.Close()
	// 旧实现不判状态码：503/429 会被当"今天没快讯"静默吞掉（读数只像上游安静）。
	if resp.StatusCode != http.StatusOK {
		observeNewsHTTP(newsScopeTHS, resp)
		return nil, fmt.Errorf("ths news status=%d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		observeNewsError(newsScopeTHS)
		return nil, fmt.Errorf("ths news read: %v", err)
	}
	items, err := parseTonghuashunNews(body)
	observeNewsBody(newsScopeTHS, items, err)
	return items, err
}

// GetTonghuashunNewsPage 获取指定页的同花顺快讯（用于分页历史追回）。
// §M3：与 GetTonghuashunNews 共用 kuaixun 健康键记账。
// GetTonghuashunNewsPage fetches a specific page of THS news for historical backfill.
func (m *MarketAPI) GetTonghuashunNewsPage(page, pageSize int) ([]NewsItem, error) {
	items, err := m.fetchTonghuashunNewsPage(page, pageSize)
	m.recordNewsFetch(NewsSourceTHSFlash, err) // §M3 真实探测记账
	return items, err
}

// fetchTonghuashunNewsPage 同花顺快讯分页抓取主体（原实现，逻辑未变）。
// fetchTonghuashunNewsPage is the original paged THS news body (logic unchanged).
func (m *MarketAPI) fetchTonghuashunNewsPage(page, pageSize int) ([]NewsItem, error) {
	if pageSize <= 0 {
		pageSize = 20
	}
	url := fmt.Sprintf("https://news.10jqka.com.cn/tapp/news/push/stock?page=%d&pagesize=%d", page, pageSize)
	release, err := admitNews(newsScopeTHS)
	if err != nil {
		return nil, err
	}
	defer release()
	// §ADAPTIVE-THROTTLE §3.6.4：news scope 自己的节拍桶（共享 THSLimiter 给行情/板块用）。
	PaceScope(newsScopeTHS)
	THSLimiter.Wait()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("ths news request: %v", err)
	}
	req.Header.Set("User-Agent", thsUserAgent)
	req.Header.Set("Referer", "https://www.10jqka.com.cn/")
	resp, err := m.client.Do(req)
	if err != nil {
		observeNewsError(newsScopeTHS)
		return nil, fmt.Errorf("ths news http: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		observeNewsHTTP(newsScopeTHS, resp)
		return nil, fmt.Errorf("ths news status=%d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		observeNewsError(newsScopeTHS)
		return nil, fmt.Errorf("ths news read: %v", err)
	}
	items, err := parseTonghuashunNews(body)
	observeNewsBody(newsScopeTHS, items, err)
	return items, err
}

// parseTonghuashunNews 解析同花顺快讯 JSON。
// 同花顺 push API 返回结构：
//
//	{"code":"200","data":{"list":[
//	]}}
//
// code 非 "200" 表示接口异常，直接返回错误。
// parseTonghuashunNews parses the THS flash-news JSON; a code other than
// "200" is treated as an API error.
func parseTonghuashunNews(body []byte) ([]NewsItem, error) {
	var raw struct {
		Code string `json:"code"` // 接口状态码（"200" 表示成功）
		Data struct {
			List []struct {
				Title  string `json:"title"`  // 标题
				Digest string `json:"digest"` // 摘要
				Ctime  string `json:"ctime"`  // 发布时间
				Url    string `json:"url"`    // 原文链接
			} `json:"list"` // 快讯列表
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("ths news json: %v", err)
	}
	if raw.Code != "200" {
		return nil, fmt.Errorf("ths news code=%s", raw.Code)
	}
	// 逐条组装同花顺快讯：发布时间为 Unix 秒戳，解析失败则留空时间。
	items := make([]NewsItem, 0, len(raw.Data.List))
	for _, r := range raw.Data.List {
		if r.Title == "" {
			continue
		}
		var ctimeTime time.Time
		if sec, err := strconv.ParseInt(r.Ctime, 10, 64); err == nil {
			ctimeTime = time.Unix(sec, 0)
		} else {
			ctimeTime = time.Time{}
		}
		items = append(items, NewsItem{
			Title:    r.Title,
			Content:  r.Digest,
			URL:      r.Url,
			Datetime: ctimeTime.Format("2006-01-02 15:04:05"),
			Source:   "同花顺",
		})
	}
	return items, nil
}

// ── 新闻原文抓取 ──

// GetArticle 抓取新闻原文正文。
// 支持同花顺（news.10jqka.com.cn）与新浪财经（finance.sina.com.cn）两类文章页：
//   - 同花顺：正文位于 <div class="news-content article-content">，移动 UA + Referer 直接可取。
//   - 新浪：正文位于 <div id="artibody">，需桌面 UA 且跟随 302 跳转（移动 UA 会被重定向到网关页）。
//
// 失败返回空串，调用方应保留原始摘要继续流水线。
// GetArticle scrapes the full article body from THS or Sina article pages;
// returns "" on failure so callers keep the original summary in the pipeline.
func (m *MarketAPI) GetArticle(url string) (string, error) {
	u, err := urlpkg.Parse(url)
	if err != nil {
		return "", fmt.Errorf("article url parse: %v", err)
	}
	host := u.Hostname()
	if host == "" {
		return "", fmt.Errorf("article url host empty")
	}

	var req *http.Request
	if req, err = http.NewRequest("GET", url, nil); err != nil {
		return "", fmt.Errorf("article request: %v", err)
	}

	// 按站点分派请求头：同花顺认移动 UA + 站内 Referer 直出正文，新浪要桌面 UA
	// （移动 UA 会被 302 到网关页）；两家各自取自己的限流令牌。
	// 不认识的域名直接报错返回，避免把限流配额浪费在抓不到正文的站上。
	switch {
	case strings.Contains(host, "10jqka.com.cn"):
		THSLimiter.Wait()
		req.Header.Set("User-Agent", thsUserAgent)
		req.Header.Set("Referer", "https://www.10jqka.com.cn/")
	case strings.Contains(host, "sina.com.cn"):
		SinaLimiter.Wait()
		req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
		req.Header.Set("Referer", "https://finance.sina.com.cn")
	default:
		return "", fmt.Errorf("unsupported article host: %s", host)
	}

	// 执行抓取并逐层降级为"空正文"：非 200（跳转/风控页）与读体失败都只返回错误，
	// 调用方拿到空串时保留原始摘要继续跑，不让一篇文章卡住新闻流水线。
	resp, err := m.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("article http: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("article status=%d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("article read: %v", err)
	}

	// 正文容器标记按站点各取各的：同花顺是 article-content 容器，新浪是 id="artibody"；
	// 抽不到就返回空串，由调用方继续用摘要，不做全文兜底解析。
	var content string
	if strings.Contains(host, "10jqka.com.cn") {
		content = extractArticleDiv(string(body), `class="news-content article-content"`)
	} else {
		content = extractArticleDiv(string(body), `id="artibody"`)
	}
	return content, nil
}

// extractArticleDiv 从文章 HTML 中提取指定起始标记所在的 <div> 块文本。
// 从标记后的下一个 '>' 开始，按 <div/</div> 深度匹配找到闭合，再去除标签与空白。
// extractArticleDiv extracts text of the <div> block containing a marker,
// matching div depth from the first '>' then stripping tags and whitespace.
func extractArticleDiv(html, marker string) string {
	i := strings.Index(html, marker)
	if i < 0 {
		return ""
	}
	gt := strings.Index(html[i:], ">")
	if gt < 0 {
		return ""
	}
	start := i + gt + 1

	// 用 <div> 标签配对深度找到起始 <div> 的闭合位置（提取目标 div 内部 HTML）。
	depth := 1
	pos := start
	for depth > 0 && pos < len(html) {
		o, c := -1, -1
		if idx := strings.Index(html[pos:], "<div"); idx >= 0 {
			o = idx
		}
		if idx := strings.Index(html[pos:], "</div>"); idx >= 0 {
			c = idx
		}
		if o < 0 && c < 0 {
			break
		}
		if c < 0 || (o >= 0 && o < c) {
			depth++
			pos += o + 4
		} else {
			depth--
			pos += c + 6
		}
	}
	if depth > 0 {
		pos = len(html)
	}
	raw := html[start:pos]

	// 清洗 HTML：剥标签、还原常见实体、压缩空白为单空格。
	raw = htmlTagRe.ReplaceAllString(raw, " ")
	raw = strings.ReplaceAll(raw, "&nbsp;", " ")
	raw = strings.ReplaceAll(raw, "&quot;", "\"")
	raw = strings.ReplaceAll(raw, "&amp;", "&")
	raw = strings.ReplaceAll(raw, "&lt;", "<")
	raw = strings.ReplaceAll(raw, "&gt;", ">")
	return strings.TrimSpace(strings.Join(strings.Fields(raw), " "))
}

// ── 新股日历 ──

// GetEastMoneyIPOCalendar 获取东方财富新股日历。
// 调用 datacenter-web 数据中心接口，返回近期新股申购/上市数据。
// GetEastMoneyIPOCalendar fetches the EastMoney IPO calendar via the
// data-center API, returning recent subscription/listing events.
func (m *MarketAPI) GetEastMoneyIPOCalendar() ([]IPOEvent, error) {
	apiURL := "https://datacenter-web.eastmoney.com/api/data/v1/get?reportName=RPTA_APP_IPOAPPLY&columns=ALL&pageNumber=1&pageSize=50&sortTypes=-1&sortColumns=LISTING_DATE"
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(apiURL, emDataReferer)
	if err != nil {
		return nil, fmt.Errorf("eastmoney ipo http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("eastmoney ipo read: %v", err)
	}
	return parseEastMoneyIPO(body)
}

// parseEastMoneyIPO 解析东方财富新股日历 JSON。
// parseEastMoneyIPO parses the EastMoney IPO-calendar JSON into IPOEvent records,
// keeping only listings on or after today and sorting by listing date.
func parseEastMoneyIPO(body []byte) ([]IPOEvent, error) {
	var raw struct {
		Success bool `json:"success"` // 接口调用是否成功
		Result  struct {
			Data []struct {
				SecurityCode string  `json:"SECURITY_CODE"` // 股票代码
				SecurityName string  `json:"SECURITY_NAME"` // 股票名称
				ApplyDate    string  `json:"APPLY_DATE"`    // 申购日期
				IssuePrice   float64 `json:"ISSUE_PRICE"`   // 发行价（元）
				ListingDate  string  `json:"LISTING_DATE"`  // 上市日期
			} `json:"data"` // IPO 记录数组
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("eastmoney ipo json: %v", err)
	}
	if !raw.Success {
		return nil, fmt.Errorf("eastmoney ipo: API returned success=false")
	}
	today := cntime.Now().Format("20060102")
	// 逐条组装 IPO 日历事件：代码去除市场后缀，仅保留 T 日及之后的上市计划。
	items := make([]IPOEvent, 0, len(raw.Result.Data))
	for _, r := range raw.Result.Data {
		code := r.SecurityCode
		if idx := strings.Index(code, "."); idx > 0 {
			code = code[:idx]
		}
		listingDate := shortDate(r.ListingDate)
		// 只保留 T日及之后的上市
		if listingDate < today {
			continue
		}
		items = append(items, IPOEvent{
			Code:        code,
			Name:        r.SecurityName,
			IPODate:     shortDate(r.ApplyDate),
			ListingDate: listingDate,
			IssuePrice:  r.IssuePrice,
			ListStatus:  listingStatus(listingDate),
		})
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].ListingDate > items[j].ListingDate
	})
	return items, nil
}

// listingStatus 根据上市日期返回 list_status。
// listingStatus returns the listing status ("U" unlisted/"L" listed) from a date.
func listingStatus(listingDate string) string {
	if listingDate == "" {
		return "U"
	}
	// §修复 D5（2026-08-29）：上市日期按中国时区解析并比对，避免服务器 UTC 时区下
	// "当日上市"被误判为未上市(U)，导致新股当日被过滤出研究池。
	t, err := time.ParseInLocation("20060102", listingDate, cntime.Loc)
	if err != nil {
		return "U"
	}
	if t.After(cntime.Now()) {
		return "U"
	}
	return "L"
}

// shortDate 将 "2026-07-29 00:00:00" 转为 "20260729"。
// shortDate normalizes "2026-07-29 00:00:00" to "20260729".
func shortDate(s string) string {
	if len(s) < 10 {
		return s
	}
	return strings.ReplaceAll(s[:10], "-", "")
}
