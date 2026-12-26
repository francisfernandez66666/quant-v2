// hithink_dump.go 全市场数据导出（Market Dumps）：下载链接获取 + Parquet 流式解析。
//
// 三种 dump：daily-k(10年全量) / daily-k-10d(最近10交易日增量) / adjustment-factors(复权事件全量)。
// 下载走 /api/dump/market-dumps/<kind>/download-url 取 S3 预签名链接（5 分钟有效，即取即用）。
// 解析用 parquet-go 流式 Read——10 年全量约数百万行，禁止一次性载入内存。
package data

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/parquet-go/parquet-go"
)

// hithinkDumpDownloadTimeout dump 下载整体超时（2026-09-16 固化）：10 年全量 dump 数百 MB，
// 必须给足 30 分钟；曾被 30s 共用客户端超时掐死导致 ths_daily 空洞长期补不上。
// 回归测试 TestHithinkDumpDownloadTimeoutFloor 锁定下限，防止后续改动再收紧。
const hithinkDumpDownloadTimeout = 30 * time.Minute

// HithinkDumpKind dump 种类（对应官方 dump_id）。
type HithinkDumpKind string

// Hithink dump 种类取值。
const (
	HithinkDumpDailyK10y  HithinkDumpKind = "daily-k"            // 10 年全量日K（未复权）
	HithinkDumpDailyK10d  HithinkDumpKind = "daily-k-10d"        // 最近 10 交易日增量
	HithinkDumpAdjFactors HithinkDumpKind = "adjustment-factors" // 复权因子事件全量
)

// GetDumpDownloadURL 获取某 dump 的 S3 预签名下载链接（短时有效，取后立即用）。
// 文档：GET /api/dump/market-dumps/<kind>/download-url
func (c *HithinkClient) GetDumpDownloadURL(kind HithinkDumpKind) (string, error) {
	var out struct {
		PresignedURL string `json:"presigned_url"`
	}
	p := url.Values{}
	if err := c.get(fmt.Sprintf("/api/dump/market-dumps/%s/download-url", url.PathEscape(string(kind))), p, &out); err != nil {
		return "", err
	}
	if out.PresignedURL == "" {
		return "", fmt.Errorf("hithink: %s dump 返回空链接", kind)
	}
	return out.PresignedURL, nil
}

// DownloadDumpFile 下载 dump 到本地路径（覆盖写），返回文件大小。
func (c *HithinkClient) DownloadDumpFile(kind HithinkDumpKind, destPath string) (int64, error) {
	u, err := c.GetDumpDownloadURL(kind)
	if err != nil {
		return 0, err
	}
	// 2026-09-16 修复：原共用 c.http（30s 总超时）只够 10 日增量 dump；
	// 10 年全量 daily-k dump 数百 MB，30s 必被 context deadline 掐断（ths_daily 空洞补不上的另一半根因）。
	// 超时以 hithinkDumpDownloadTimeout 常量固化，回归测试锁定防止再被收紧。
	dumpHTTP := &http.Client{Timeout: hithinkDumpDownloadTimeout}
	resp, err := dumpHTTP.Get(u)
	if err != nil {
		return 0, fmt.Errorf("hithink: dump 下载失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("hithink: dump 下载 HTTP %d", resp.StatusCode)
	}
	f, err := os.Create(destPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	n, err := io.Copy(f, resp.Body)
	if err != nil {
		return n, err
	}
	return n, f.Sync()
}

// HithinkDailyKRow 日 K dump 行（date_ms 由调用方换算 yyyyMMdd）。
//
// §W7-D（2026-10-09）字段口径统一说明：Turnover 曾被注释成"换手率（%）"，而下游
// cmd/dataload/hithink_sync.go 把它写进 ths_daily.amount（成交额列）——两者只能有一个对。
// 现按同花顺 API 同名字段的既有口径记为**成交额**，并把"是不是元"这件事交给抽检
// （internal/store.AmountProbedTables 里的 ths_daily 那条，均价 = amount/(vol×100) 落 1~500 元带）；
// 换手率在 THS 侧另有字段（本仓 API 客户端里是 TurnoverRatioPct，internal/data/hithink.go）。
// （Turnover is the turnover VALUE, not the turnover rate; the rate lives in TurnoverRatioPct.）
type HithinkDailyKRow struct {
	ThsCode  string  // 同花顺代码（如 "600519.SH"）
	Date     string  // yyyyMMdd（交易日）
	Open     float64 // 开盘价（元）
	High     float64 // 最高价（元）
	Low      float64 // 最低价（元）
	Close    float64 // 收盘价（元）
	Volume   float64 // 成交量（dump 口径＝股；入库 ÷100 换"手"，与 daily 对齐）
	Turnover float64 // 成交额（§W7-D：单位由 ths_daily 量纲抽检读数判定，不再当作已核实事实）
	Adjusted string  // 复权模式（§ADJ-HITHINK §5.1.3：透传 parquet adjusted 列，不回退丢弃）
}

// HithinkAdjModeNone 不复权模式（§ADJ §5.1.3：daily-k 全量回填只接受不复权行）。
const HithinkAdjModeNone = "NONE"

// NormalizeHithinkAdjMode 规范化复权模式枚举（去空格转大写）。
func NormalizeHithinkAdjMode(s string) string {
	return strings.ToUpper(strings.TrimSpace(s))
}

// DailyKDumpStats 日 K dump 解析统计（§ADJ-HITHINK §5.1.3）：
// Adjusted 分布必须逐值计数并锁存到 manifest；异常行计数用于准入/隔离。
type DailyKDumpStats struct {
	Total      int            // 解析到的总行数（含 since 过滤前）
	ByAdjusted map[string]int // 复权模式分布（去空格大写；空值记为 ""）
	SkippedBad int            // 代码为空/收盘价<=0 等非法行
	MinDate    string         // 有效行最早交易日
	MaxDate    string         // 有效行最晚交易日
	Codes      int            // 有效行涉及标的数
	Years      map[string]int // 按年行数（yyyy）
}

// thsDumpDailyKRow parquet 物理行结构（列名与官方 schema 一致）。
type thsDumpDailyKRow struct {
	ThsCode    string  `parquet:"thscode"`     // 同花顺代码
	Currency   string  `parquet:"currency"`    // 币种（如 CNY）
	Interval   string  `parquet:"interval"`    // 周期（如 DAY）
	Adjusted   string  `parquet:"adjusted"`    // 复权方式（如 QFQ/NONE）
	DateMs     int64   `parquet:"date_ms"`     // 日期时间戳（毫秒）
	OpenPrice  float64 `parquet:"open_price"`  // 开盘价
	HighPrice  float64 `parquet:"high_price"`  // 最高价
	LowPrice   float64 `parquet:"low_price"`   // 最低价
	ClosePrice float64 `parquet:"close_price"` // 收盘价
	Volume     float64 `parquet:"volume"`      // 成交量（股）
	// §W7-D：原注释"成交额/换手率"是两个语义挤在一行，正是矛盾注释的形态；
	// 该列按成交额处理（换手率在 THS 侧是另一个字段），单位是否＝元由 ths_daily 抽检读数说。
	Turnover float64 `parquet:"turnover"` // 成交额（单位见 HithinkDailyKRow.Turnover 说明）
}

// StreamDailyKParquet 流式解析日 K parquet，逐行回调（内存占用恒定）。
// since 非空时只回调 trade_date >= since 的行（yyyyMMdd 字典序比较）。
func StreamDailyKParquet(path string, since string, cb func(HithinkDailyKRow) error) error {
	_, err := StreamDailyKParquetWithStats(path, since, cb)
	return err
}

// StreamDailyKParquetWithStats 流式解析日 K parquet 并返回 Adjusted 分布等统计。
// §ADJ-HITHINK §5.1.3：adjusted 列必须透传（回调可见）且逐值计数；since 只截断回调，
// Adjusted 分布统计覆盖整个 dump 文件。
func StreamDailyKParquetWithStats(path string, since string, cb func(HithinkDailyKRow) error) (DailyKDumpStats, error) {
	st := DailyKDumpStats{ByAdjusted: map[string]int{}, Years: map[string]int{}}
	f, err := os.Open(path)
	if err != nil {
		return st, err
	}
	defer f.Close()
	rd := parquet.NewReader(f)
	codeSet := map[string]bool{}
	for {
		var raw thsDumpDailyKRow
		if err := rd.Read(&raw); err != nil {
			if err.Error() == "EOF" || err == io.EOF {
				break
			}
			return st, err
		}
		st.Total++
		mode := NormalizeHithinkAdjMode(raw.Adjusted)
		st.ByAdjusted[mode]++
		if raw.ThsCode == "" || raw.ClosePrice <= 0 {
			st.SkippedBad++
			continue
		}
		date := ParseHithintMs(raw.DateMs)
		if date != "" {
			if st.MinDate == "" || date < st.MinDate {
				st.MinDate = date
			}
			if date > st.MaxDate {
				st.MaxDate = date
			}
			if len(date) >= 4 {
				st.Years[date[:4]]++
			}
		}
		codeSet[raw.ThsCode] = true
		if since != "" && date < since {
			continue
		}
		if err := cb(HithinkDailyKRow{
			ThsCode: raw.ThsCode, Date: date,
			Open: raw.OpenPrice, High: raw.HighPrice,
			Low: raw.LowPrice, Close: raw.ClosePrice,
			Volume: raw.Volume, Turnover: raw.Turnover,
			Adjusted: mode,
		}); err != nil {
			return st, err
		}
	}
	st.Codes = len(codeSet)
	return st, nil
}

var _ = time.Second // 占位保留（限速器在客户端内）

// HithinkAdjEvent 复权因子事件行（全量 dump 解析输出）。
type HithinkAdjEvent struct {
	ThsCode    string  // 同花顺代码（如 "600519.SH"）
	ExDate     string  // yyyyMMdd（除权除息日）
	Dividend   float64 // 每股现金分红（税前）
	BonusRatio float64 // 送股比例（10送N → N/10）
	AllotRatio float64 // 配股比例
	AllotPrice float64 // 配股价
}

// thsDumpAdjRow 复权因子 dump 的 parquet 物理行结构（列名与官方 schema 一致）。
type thsDumpAdjRow struct {
	ThsCode          string  `parquet:"thscode"`            // 同花顺代码
	Ticker           string  `parquet:"ticker"`             // 市场代码
	ExDateMs         int64   `parquet:"ex_date_ms"`         // 除权除息日（毫秒时间戳）
	DividendPerShare float64 `parquet:"dividend_per_share"` // 每股现金分红
	PerShareBonus    float64 `parquet:"per_share_bonus"`    // 每股送转
	AllotmentRatio   float64 `parquet:"allotment_ratio"`    // 配股比例
	AllotmentPrice   float64 `parquet:"allotment_price"`    // 配股价
	Currency         string  `parquet:"currency"`           // 币种（如 CNY）
}

// StreamAdjFactorsParquet 流式解析复权因子事件 parquet，逐事件回调。
func StreamAdjFactorsParquet(path string, cb func(HithinkAdjEvent) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	rd := parquet.NewReader(f)
	for {
		var raw thsDumpAdjRow
		if err := rd.Read(&raw); err != nil {
			if err.Error() == "EOF" || err == io.EOF {
				return nil
			}
			return err
		}
		if raw.ThsCode == "" {
			continue
		}
		if err := cb(HithinkAdjEvent{
			ThsCode: raw.ThsCode, ExDate: ParseHithintMs(raw.ExDateMs),
			Dividend: raw.DividendPerShare, BonusRatio: raw.PerShareBonus,
			AllotRatio: raw.AllotmentRatio, AllotPrice: raw.AllotmentPrice,
		}); err != nil {
			return err
		}
	}
}
