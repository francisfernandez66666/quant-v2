// cmd/box_daily_baostock 云端日 K 回填工具（D9，2026-12-30）。
//
// 读 daily_bars_need（缺日清单）→ 调本地 pydata sidecar /kline?adjust=2（前复权）→
// 只接收行尾 source=baostock 的主链行 → 写 box_daily_bars 的 source=baostock 行。
// 不写 live.db / daily / 其它表；qmt 盒上传主源保持不变。
// 时间判定统一用 cntime（北京固定 UTC+8），禁止宿主机本地日期。
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// dailyBarsMaxAgeDays 与 internal/server/daily_bars_ingest.go 的整事件丢弃阈值对齐。
const dailyBarsMaxAgeDays = 400

// needItem 是 daily_bars_need.items 的单票缺日（YYYYMMDD）。
type needItem struct {
	Code string   `json:"code"`
	Days []string `json:"days"`
}

// needDoc 是 daily_bars_need 的输入契约（只取回填所需字段）。
type needDoc struct {
	Day        string     `json:"day"`
	Basis      string     `json:"basis"`
	VolumeUnit string     `json:"volume_unit"`
	Items      []needItem `json:"items"`
}

// parseNeed 严格校验 need 文档：必须是 front/share 且 items 为列表，每项 code 非空、days 为字符串列表。
func parseNeed(raw []byte) (*needDoc, error) {
	var head struct {
		Day        string          `json:"day"`
		Basis      string          `json:"basis"`
		VolumeUnit string          `json:"volume_unit"`
		Items      json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return nil, fmt.Errorf("json: %w", err)
	}
	if strings.TrimSpace(head.Basis) != "front" {
		return nil, fmt.Errorf("basis must be front (got %q)", head.Basis)
	}
	if strings.TrimSpace(head.VolumeUnit) != "share" {
		return nil, fmt.Errorf("volume_unit must be share (got %q)", head.VolumeUnit)
	}
	if len(head.Items) == 0 || strings.TrimSpace(string(head.Items)) == "null" {
		return nil, errors.New("items missing or null")
	}
	var items []needItem
	if err := json.Unmarshal(head.Items, &items); err != nil {
		return nil, fmt.Errorf("items: %w", err)
	}
	for i, it := range items {
		if strings.TrimSpace(it.Code) == "" {
			return nil, fmt.Errorf("items[%d].code empty", i)
		}
		if it.Days == nil {
			return nil, fmt.Errorf("items[%d].days not a string list", i)
		}
	}
	return &needDoc{Day: head.Day, Basis: head.Basis, VolumeUnit: head.VolumeUnit, Items: items}, nil
}

// loadNeed 优先读 shared 文件里的 params.daily_bars_need，缺失时回落 need 文件。
func loadNeed(sharedPath, needPath string) (*needDoc, error) {
	if sharedPath != "" {
		if raw, err := os.ReadFile(sharedPath); err == nil {
			var wrap struct {
				Params struct {
					DailyBarsNeed json.RawMessage `json:"daily_bars_need"`
				} `json:"params"`
			}
			if json.Unmarshal(raw, &wrap) == nil {
				blob := strings.TrimSpace(string(wrap.Params.DailyBarsNeed))
				if blob != "" && blob != "null" && blob != "{}" {
					return parseNeed(wrap.Params.DailyBarsNeed)
				}
			}
		}
	}
	if needPath == "" {
		return nil, errors.New("need file empty")
	}
	raw, err := os.ReadFile(needPath)
	if err != nil {
		return nil, err
	}
	return parseNeed(raw)
}

// compactToISO 把 YYYYMMDD 转成 YYYY-MM-DD（失败返回空串）。
func compactToISO(day string) string {
	t, err := time.ParseInLocation("20060102", day, cntime.Loc)
	if err != nil {
		return ""
	}
	return t.Format("2006-01-02")
}

// filterNeedDays 只保留 d < today 且 today-d <= 400 天的缺日，返回 (validDays, skipped)。
func filterNeedDays(days []string, today time.Time) ([]string, int) {
	todayDay := cntime.DayCompactOf(today)
	todayDate, err := time.ParseInLocation("20060102", todayDay, cntime.Loc)
	if err != nil {
		return nil, len(days)
	}
	seen := map[string]bool{}
	valid := make([]string, 0, len(days))
	skipped := 0
	for _, raw := range days {
		d := cntime.CompactDay(raw)
		if d == "" {
			skipped++
			continue
		}
		dt, perr := time.ParseInLocation("20060102", d, cntime.Loc)
		if perr != nil {
			skipped++
			continue
		}
		diffDays := int(todayDate.Sub(dt).Hours() / 24)
		if diffDays <= 0 || diffDays > dailyBarsMaxAgeDays {
			skipped++
			continue
		}
		if seen[d] {
			skipped++
			continue
		}
		seen[d] = true
		valid = append(valid, d)
	}
	sort.Strings(valid)
	return valid, skipped
}

// validOHLC 校验 OHLC/量额：全为有限数、价格 > 0、量额 >= 0、高低价与开收一致。
func validOHLC(op, hi, lo, cl, vol, amt float64) bool {
	for _, v := range []float64{op, hi, lo, cl, vol, amt} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	if op <= 0 || hi <= 0 || lo <= 0 || cl <= 0 {
		return false
	}
	if vol < 0 || amt < 0 {
		return false
	}
	if hi < lo || hi < op || hi < cl || lo > op || lo > cl {
		return false
	}
	return true
}

// runResult 汇总一轮回填计数，供日志/测试断言。
type runResult struct {
	Codes     int
	Days      int
	Fetched   int
	Accepted  int
	Degraded  int
	Suspended int
	Skipped   int
	Rows      int
	Failed    int
	WriteErr  int
}

// processNeed 执行一轮回填核心逻辑（可测试：client/db 由调用方注入，dryRun 不写库）。
func processNeed(client *data.BaostockClient, db *store.DB, doc *needDoc, today, now time.Time, dryRun bool, out io.Writer) runResult {
	var res runResult
	for _, item := range doc.Items {
		res.Codes++
		validDays, filtered := filterNeedDays(item.Days, today)
		res.Skipped += filtered
		if len(validDays) == 0 {
			continue
		}
		res.Days += len(validDays)
		needSet := map[string]bool{}
		for _, d := range validDays {
			needSet[d] = true
		}
		startISO := compactToISO(validDays[0])
		endISO := compactToISO(validDays[len(validDays)-1])
		bsCode := data.TsCodeToBS(item.Code)
		rows, err := client.StockKlineFront(bsCode, startISO, endISO)
		if err != nil {
			res.Failed++
			fmt.Fprintf(out, "BOX_DAILY_BAOSTOCK_CODE_ERR code=%s err=%v\n", item.Code, err)
			continue
		}
		res.Fetched += len(rows)
		tsCode := data.ExchangeSuffix(strings.TrimSpace(item.Code))
		seenRow := map[string]bool{}
		batch := make([]store.BoxDailyBar, 0, len(rows))
		for _, row := range rows {
			src := strings.ToLower(strings.TrimSpace(row.S("source")))
			if src != "baostock" {
				res.Degraded++
				continue
			}
			// 停牌：只有明确读到 tradestatus=0 才跳过（缺测/NA 不误判）。
			if ts, ok := row.FOk("tradestatus"); ok && int(ts) == 0 {
				res.Suspended++
				continue
			}
			date := cntime.CompactDay(row.S("date"))
			if date == "" || !needSet[date] || seenRow[date] {
				res.Skipped++
				continue
			}
			op, ok1 := row.FOk("open")
			hi, ok2 := row.FOk("high")
			lo, ok3 := row.FOk("low")
			cl, ok4 := row.FOk("close")
			vol, ok5 := row.FOk("volume")
			amt, ok6 := row.FOk("amount")
			if !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6) || !validOHLC(op, hi, lo, cl, vol, amt) {
				res.Skipped++
				continue
			}
			code := data.BsCodeToTS(row.S("code"))
			if code == "" {
				code = tsCode
			}
			seenRow[date] = true
			batch = append(batch, store.BoxDailyBar{
				TsCode: code, TradeDate: date, Basis: "front", VolumeUnit: "share",
				Source: "baostock", Open: op, High: hi, Low: lo, Close: cl,
				Vol: vol, Amount: amt,
			})
		}
		res.Accepted += len(batch)
		if dryRun || len(batch) == 0 {
			continue
		}
		if err := db.UpsertBoxDailyBars("", batch, now); err != nil {
			res.WriteErr++
			fmt.Fprintf(out, "BOX_DAILY_BAOSTOCK_WRITE_ERR code=%s err=%v\n", item.Code, err)
			continue
		}
		res.Rows += len(batch)
	}
	return res
}

// summaryLine 构造固定格式收尾日志（ASCII）。
func summaryLine(res runResult, dryRun bool) string {
	dry := 0
	if dryRun {
		dry = 1
	}
	return fmt.Sprintf("BOX_DAILY_BAOSTOCK codes=%d days=%d fetched=%d accepted=%d degraded=%d suspended=%d skipped=%d rows=%d dry_run=%d failed=%d",
		res.Codes, res.Days, res.Fetched, res.Accepted, res.Degraded,
		res.Suspended, res.Skipped, res.Rows, dry, res.Failed)
}

// runCLI 解析参数并执行一轮云端日 K baostock 回填，返回退出码（可测试）。
func runCLI(args []string, out io.Writer) int {
	defaultBuildDir := os.Getenv("CARRIER_BUILD_DIR")
	if defaultBuildDir == "" {
		defaultBuildDir = "/opt/quant/carrier_build"
	}
	defaultDB := os.Getenv("HOTRELOAD_DB")
	if defaultDB == "" {
		defaultDB = "/var/lib/quant-trading-v2/trading.db"
	}
	fs := flag.NewFlagSet("box_daily_baostock", flag.ContinueOnError)
	fs.SetOutput(out)
	var pyurl, needFile, sharedFile, dbPath, nowArg, todayArg string
	var dryRun bool
	fs.StringVar(&pyurl, "pyurl", "http://127.0.0.1:8788", "pydata sidecar base URL")
	fs.StringVar(&needFile, "need-file", filepath.Join(defaultBuildDir, "daily_bars_need.json"), "daily_bars_need.json path")
	fs.StringVar(&sharedFile, "shared-file", "", "optional carrier_shared.json path (params.daily_bars_need wins)")
	fs.StringVar(&dbPath, "db", defaultDB, "trading.db path")
	fs.BoolVar(&dryRun, "dry-run", false, "parse and count only; do not write DB")
	fs.StringVar(&nowArg, "now", "", "RFC3339 now override (tests)")
	fs.StringVar(&todayArg, "today", "", "YYYYMMDD Beijing today override (tests)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	// 时间源固定走 cntime（北京墙钟），测试可用 --now 注入而不依赖宿主机时区。
	now := cntime.Now()
	if strings.TrimSpace(nowArg) != "" {
		parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(nowArg))
		if err != nil {
			fmt.Fprintf(out, "BOX_DAILY_BAOSTOCK_BAD_NOW err=%v\n", err)
			return 2
		}
		now = parsed.In(cntime.Loc)
	}
	today := cntime.DayCompactOf(now)
	if strings.TrimSpace(todayArg) != "" {
		if _, err := time.ParseInLocation("20060102", strings.TrimSpace(todayArg), cntime.Loc); err != nil {
			fmt.Fprintf(out, "BOX_DAILY_BAOSTOCK_BAD_TODAY value=%s\n", todayArg)
			return 2
		}
		today = strings.TrimSpace(todayArg)
	}
	todayDate, _ := time.ParseInLocation("20060102", today, cntime.Loc)

	doc, err := loadNeed(sharedFile, needFile)
	if err != nil {
		fmt.Fprintf(out, "BOX_DAILY_BAOSTOCK_INVALID_NEED err=%v\n", err)
		return 2
	}

	// 经本机 pydata sidecar 抓取 baostock 前复权日 K，不直连外部行情。
	client := data.NewBaostockClient(pyurl)
	var db *store.DB
	if !dryRun {
		db, err = store.Open(dbPath)
		if err != nil {
			fmt.Fprintf(out, "BOX_DAILY_BAOSTOCK_OPEN_DB_ERR err=%v\n", err)
			return 1
		}
		defer db.Close()
	}
	res := processNeed(client, db, doc, todayDate, now, dryRun, out)
	fmt.Fprintln(out, summaryLine(res, dryRun))
	if res.WriteErr > 0 || res.Failed > 0 {
		return 1
	}
	return 0
}

// main 解析参数并运行云端日 K baostock 回填。
func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout))
}
