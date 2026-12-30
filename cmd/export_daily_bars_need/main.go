// cmd/export_daily_bars_need 计算云端日线回填请求清单 daily_bars_need（§DAILY-BARS-BOX）。
//
// 清单由 box_daily_bars 主源（basis='front' AND volume_unit='share' AND source='qmt'）
// 当前覆盖反推：对池/持仓 union 的每个代码与 day 之前最近 N 个交易日，找出 QMT 主源
// 尚未覆盖的 (code, day)。hithink 备份行不使 need 消失（QMT 仍继续回填主源）。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// NeedDoc 是 daily_bars_need 的线上契约。
type NeedDoc struct {
	Day         string     `json:"day"`
	GeneratedAt string     `json:"generated_at"`
	Basis       string     `json:"basis"`
	VolumeUnit  string     `json:"volume_unit"`
	MaxCodes    int        `json:"max_codes"`
	Days        int        `json:"days"`
	Items       []NeedItem `json:"items"`
}

// NeedItem 是单个代码缺失的交易日列表（YYYYMMDD，新到旧）。
type NeedItem struct {
	Code string   `json:"code"`
	Days []string `json:"days"`
}

// orderedUniverse 去重并保持输入顺序，确保 need 清单的标的顺序可复现。
func orderedUniverse(codes []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(codes))
	for _, raw := range codes {
		code := strings.TrimSpace(strings.ToUpper(raw))
		if code == "" {
			continue
		}
		code = data.ExchangeSuffix(code)
		if seen[code] {
			continue
		}
		seen[code] = true
		out = append(out, code)
	}
	return out
}

// parseCodesArg 接受 JSON 数组或逗号/空白分隔的裸码列表；空串直接返回 nil，非法 JSON 不静默吞掉。
func parseCodesArg(arg string) ([]string, error) {
	text := strings.TrimSpace(arg)
	if text == "" {
		return nil, nil
	}
	if strings.HasPrefix(text, "[") {
		var arr []string
		if err := json.Unmarshal([]byte(text), &arr); err != nil {
			return nil, err
		}
		return arr, nil
	}
	if st, err := os.Stat(text); err == nil && !st.IsDir() {
		raw, err := os.ReadFile(text)
		if err != nil {
			return nil, err
		}
		trimmed := strings.TrimSpace(string(raw))
		if strings.HasPrefix(trimmed, "[") {
			var arr []string
			if err := json.Unmarshal([]byte(trimmed), &arr); err != nil {
				return nil, err
			}
			return arr, nil
		}
		var out []string
		for _, line := range strings.Split(trimmed, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			for _, part := range strings.Split(line, ",") {
				if p := strings.TrimSpace(part); p != "" {
					out = append(out, p)
				}
			}
		}
		return out, nil
	}
	var out []string
	for _, part := range strings.FieldsFunc(text, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\n' || r == '\t'
	}) {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out, nil
}

// codesFromShared 从共享层产物读取代码全集；文件缺失或损坏时返回空列表，由调用方降级而非中断烘焙。
func codesFromShared(sharedPath string) []string {
	var raw []string
	if sharedPath == "" {
		return raw
	}
	rawBytes, err := os.ReadFile(sharedPath)
	if err != nil {
		return raw
	}
	var doc struct {
		Params struct {
			Precalc map[string]any `json:"precalc"`
			Symbols []string       `json:"symbols"`
		} `json:"params"`
	}
	if json.Unmarshal(rawBytes, &doc) != nil {
		return raw
	}
	raw = append(raw, doc.Params.Symbols...)
	keys := make([]string, 0, len(doc.Params.Precalc))
	for code := range doc.Params.Precalc {
		keys = append(keys, code)
	}
	sort.Strings(keys)
	raw = append(raw, keys...)
	return raw
}

func holdingCodes(db *store.DB) []string {
	if db == nil {
		return nil
	}
	codes, err := db.RealPositionCodes()
	if err != nil {
		return nil
	}
	return codes
}

// closedDaysFromTradeCal 读取 trade_cal 中 is_open=0 的非开市日（含周末；data.SetClosedDays 兼容）。
// 只读查询；trade_cal 缺失/为空/报错由调用方打告警并保持周末口径兜底（缺表 fail-open）。
func closedDaysFromTradeCal(db *store.DB) ([]string, error) {
	if db == nil {
		return nil, fmt.Errorf("nil db")
	}
	rows, err := db.QueryRows("SELECT cal_date FROM trade_cal WHERE is_open = 0 ORDER BY cal_date")
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		var raw string
		switch v := row["cal_date"].(type) {
		case string:
			raw = v
		case []byte:
			raw = string(v)
		default:
			continue
		}
		raw = strings.TrimSpace(raw)
		if len(raw) != 8 {
			continue
		}
		digits := true
		for _, r := range raw {
			if r < '0' || r > '9' {
				digits = false
				break
			}
		}
		if digits {
			out = append(out, raw)
		}
	}
	return out, nil
}

// prevTradingDays 返回 day 之前（不含 day）最多 n 个交易日（新到旧）。
// 依赖 main 在 BuildNeed 前把 trade_cal 休市日注入 data.SetClosedDays（未注入时按周末口径兜底）。
func prevTradingDays(day string, n int) []string {
	if n <= 0 {
		return nil
	}
	out := make([]string, 0, n)
	cur := data.PrevTradingDay(day)
	for len(out) < n && cur != "" && cur != day {
		t, err := time.ParseInLocation("20060102", cur, cntime.Loc)
		if err != nil {
			break
		}
		if t.Weekday() != time.Saturday && t.Weekday() != time.Sunday {
			out = append(out, cur)
		}
		next := data.PrevTradingDay(cur)
		if next == "" || next == cur {
			break
		}
		cur = next
	}
	return out
}

// BuildNeed 计算 daily_bars_need（纯逻辑便于单测）。
func BuildNeed(db *store.DB, codes []string, day string, days, maxCodes int, now time.Time) NeedDoc {
	if maxCodes <= 0 {
		maxCodes = 2000
	}
	if days <= 0 {
		days = 80
	}
	doc := NeedDoc{
		Day:         day,
		GeneratedAt: now.UTC().Format(time.RFC3339),
		Basis:       "front",
		VolumeUnit:  "share",
		MaxCodes:    maxCodes,
		Days:        days,
		Items:       []NeedItem{},
	}
	universe := orderedUniverse(codes)
	if db == nil || len(universe) == 0 {
		return doc
	}
	rank := make(map[string]int, len(universe))
	for i, code := range universe {
		rank[code] = i
	}
	daysDesc := prevTradingDays(day, days)
	if len(daysDesc) == 0 {
		return doc
	}
	existing, err := db.BoxDailyExistingDays(universe, daysDesc)
	if err != nil {
		existing = map[string]map[string]bool{}
	}
	items := make([]NeedItem, 0, len(universe))
	for _, code := range universe {
		have := existing[code]
		missing := make([]string, 0, len(daysDesc))
		for _, d := range daysDesc {
			if !have[d] {
				missing = append(missing, d)
			}
		}
		if len(missing) == 0 {
			continue
		}
		sort.Sort(sort.Reverse(sort.StringSlice(missing)))
		items = append(items, NeedItem{Code: code, Days: missing})
	}
	sort.Slice(items, func(i, j int) bool {
		if len(items[i].Days) != len(items[j].Days) {
			return len(items[i].Days) > len(items[j].Days)
		}
		ri, rj := rank[items[i].Code], rank[items[j].Code]
		if ri != rj {
			return ri < rj
		}
		return items[i].Code < items[j].Code
	})
	if len(items) > maxCodes {
		items = items[:maxCodes]
	}
	doc.Items = items
	return doc
}

// writeJSON 以原子方式落盘 need 文档（先写临时文件再改名），避免共享层读到半截 JSON。
func writeJSON(path string, doc NeedDoc) error {
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if path == "" {
		_, err = os.Stdout.Write(raw)
		return err
	}
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// main 输出云端缺失的盒端日线清单：只认 qmt/front/share 主源，按缺口天数降序、上限 max-codes 截断。
func main() {
	var dbPath string
	var holdingsPath string
	var day string
	var codesArg string
	var pool string
	var sharedPath string
	var outPath string
	var days int
	var maxCodes int
	flag.StringVar(&dbPath, "db", os.Getenv("HOTRELOAD_DB"), "box_daily_bars sqlite db path (trading.db)")
	flag.StringVar(&holdingsPath, "holdings-db", os.Getenv("LIVE_DB"), "ledger sqlite db path for real_positions union (live.db)")
	flag.StringVar(&day, "day", "", "trading day YYYYMMDD (default: Beijing today)")
	flag.StringVar(&codesArg, "codes", "", "codes: comma list, JSON array or file path")
	flag.StringVar(&pool, "pool", "", "shared -> read carrier_shared.json precalc + holdings union")
	flag.StringVar(&sharedPath, "shared", "", "carrier_shared.json path for --pool shared")
	flag.StringVar(&outPath, "out", "", "output JSON path (default stdout)")
	flag.IntVar(&days, "days", 80, "recent trading days to request")
	flag.IntVar(&maxCodes, "max-codes", 2000, "maximum codes in output")
	flag.Parse()
	if dbPath == "" {
		dbPath = "/var/lib/quant-trading-v2/trading.db"
	}
	if day == "" {
		day = cntime.DayCompactOf(cntime.Now())
	}
	if len(day) != 8 {
		fmt.Fprintln(os.Stderr, "export_daily_bars_need: --day must be YYYYMMDD")
		os.Exit(2)
	}
	codes, err := parseCodesArg(codesArg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "export_daily_bars_need: codes parse: %v\n", err)
		os.Exit(2)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "export_daily_bars_need: open db: %v\n", err)
		os.Exit(1)
	}
	closedDays, cerr := closedDaysFromTradeCal(db)
	if cerr != nil || len(closedDays) == 0 {
		fmt.Fprintf(os.Stderr, "DAILY_BARS_NEED_CAL_MISSING err=%v closed=0 fallback=weekend\n", cerr)
	} else {
		data.SetClosedDays(closedDays)
	}
	var holdingsDB *store.DB
	if holdingsPath != "" && filepath.Clean(holdingsPath) != filepath.Clean(dbPath) {
		if hdb, herr := store.Open(holdingsPath); herr == nil {
			holdingsDB = hdb
		}
	}
	if pool == "shared" {
		if sharedPath == "" {
			base := os.Getenv("QUANT_DATA_DIR")
			if base == "" {
				base = "/var/lib/quant-trading-v2"
			}
			sharedPath = filepath.Join(base, "carrier_shared", "carrier_shared.json")
		}
		codes = append(codes, holdingCodes(holdingsDB)...)
		codes = append(codes, holdingCodes(db)...)
		codes = append(codes, codesFromShared(sharedPath)...)
	} else {
		codes = append(codes, holdingCodes(holdingsDB)...)
		codes = append(codes, holdingCodes(db)...)
	}
	doc := BuildNeed(db, codes, day, days, maxCodes, cntime.NowUTC())
	if err := writeJSON(outPath, doc); err != nil {
		fmt.Fprintf(os.Stderr, "export_daily_bars_need: write: %v\n", err)
		os.Exit(1)
	}
}
