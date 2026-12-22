// cmd/export_minute_bars_need 计算云端回填请求清单 minute_bars_need（§MINUTE-K-BOX P4）。
//
// 为什么需要它：盒端只按这份清单回填最近 30 个交易日的 5 分钟 K（admin 实例唯一上传端），
// 清单由云端 minute_klines 当前覆盖反推——对池/持仓 union 的每个代码与最近 30 个交易日，
// 找出缺失或不足 48 根的 (code, day)，受 max_codes 上限约束。
//
// 数据源：--db 指全局市场表所在库（生产为 trading.db，minute_klines/daily 都在这里），
// --holdings-db 如需与账本库分离（生产 live.db 的 real_positions 是最新持仓）可单独指定；
// 两者 union 后去重排序。输出 day/generated_at/max_codes/items 四键，键名与
// carrier_hot_reload_gz.py::bake_minute_bars_need 及策略 _minute_bars_pump 消费面一致。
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

// NeedDoc 是 minute_bars_need 的线上契约。
type NeedDoc struct {
	Day         string     `json:"day"`
	GeneratedAt string     `json:"generated_at"`
	MaxCodes    int        `json:"max_codes"`
	Items       []NeedItem `json:"items"`
}

// NeedItem 是单个代码缺失的交易日列表（YYYYMMDD，新到旧）。
type NeedItem struct {
	Code string   `json:"code"`
	Days []string `json:"days"`
}

// orderedUniverse 去重、补后缀并保留首次出现顺序（优先级：先给池/持仓，后给全量）。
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

// normalizeCodes 去重、补交易所后缀并稳定排序（与 export_vwap_curves 同口径）。
func normalizeCodes(codes []string) []string {
	out := orderedUniverse(codes)
	sort.Strings(out)
	return out
}

// parseCodesArg 解析 --codes：逗号/空白分隔、JSON 数组或文本文件（每行一个）。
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
			if err := json.Unmarshal(raw, &arr); err != nil {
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

// codesFromShared 读共享产物 precalc 键与可选 symbols 列表。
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

// holdingCodes 读 real_positions（qty>0）的代码；表缺失/只读错误一律忽略。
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

// lastTradingDays 返回以 day 结尾、最多 n 个交易日（新到旧，跳过周末；休市日历
// 由 data.PrevTradingDay 的 closed-day 表处理，能加载多少算多少，绝不臆造交易日）。
func lastTradingDays(day string, n int) []string {
	if n <= 0 {
		return nil
	}
	out := make([]string, 0, n)
	cur := day
	for len(out) < n && cur != "" {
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

// BuildNeed 计算 minute_bars_need（纯逻辑便于单测）。
func BuildNeed(db *store.DB, codes []string, day string, days, maxCodes int, now time.Time) NeedDoc {
	if maxCodes <= 0 {
		maxCodes = 200
	}
	if days <= 0 {
		days = 30
	}
	doc := NeedDoc{
		Day:         day,
		GeneratedAt: now.UTC().Format(time.RFC3339),
		MaxCodes:    maxCodes,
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
	daysDesc := lastTradingDays(day, days)
	missingByCode := map[string][]string{}
	missingInput := normalizeCodes(universe)
	for _, d := range daysDesc {
		missing, err := db.MinuteMissingCodeDays(missingInput, 5, d, 48)
		if err != nil {
			continue
		}
		for _, code := range missing {
			missingByCode[code] = append(missingByCode[code], d)
		}
	}
	items := make([]NeedItem, 0, len(missingByCode))
	for code, ds := range missingByCode {
		if len(ds) == 0 {
			continue
		}
		sort.Sort(sort.Reverse(sort.StringSlice(ds)))
		items = append(items, NeedItem{Code: code, Days: ds})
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

// writeJSON 原子写输出文件（tmp+rename，0600）；空路径写 stdout。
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

// main 解析 --db/--holdings-db/--day/--pool/--codes 并导出 minute_bars_need JSON。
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
	flag.StringVar(&dbPath, "db", os.Getenv("HOTRELOAD_DB"), "minute_klines sqlite db path (trading.db)")
	flag.StringVar(&holdingsPath, "holdings-db", os.Getenv("LIVE_DB"), "ledger sqlite db path for real_positions union (live.db)")
	flag.StringVar(&day, "day", "", "trading day YYYYMMDD (default: Beijing today)")
	flag.StringVar(&codesArg, "codes", "", "codes: comma list, JSON array or file path")
	flag.StringVar(&pool, "pool", "", "shared -> read carrier_shared.json precalc + holdings union")
	flag.StringVar(&sharedPath, "shared", "", "carrier_shared.json path for --pool shared")
	flag.StringVar(&outPath, "out", "", "output JSON path (default stdout)")
	flag.IntVar(&days, "days", 30, "recent trading days to request")
	flag.IntVar(&maxCodes, "max-codes", 200, "maximum codes in output")
	flag.Parse()
	// 主库为 minute_klines 所在的研究库；缺失时回落生产默认路径。
	if dbPath == "" {
		dbPath = "/var/lib/quant-trading-v2/trading.db"
	}
	if day == "" {
		day = cntime.DayCompactOf(cntime.Now())
	}
	if len(day) != 8 {
		fmt.Fprintln(os.Stderr, "export_minute_bars_need: --day must be YYYYMMDD")
		os.Exit(2)
	}
	codes, err := parseCodesArg(codesArg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "export_minute_bars_need: codes parse: %v\n", err)
		os.Exit(2)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "export_minute_bars_need: open db: %v\n", err)
		os.Exit(1)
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
		// 优先级：显式 codes / 持仓（实盘池）在前，再 shared symbols + precalc 全量。
		codes = append(codes, holdingCodes(holdingsDB)...)
		codes = append(codes, holdingCodes(db)...)
		codes = append(codes, codesFromShared(sharedPath)...)
	} else {
		codes = append(codes, holdingCodes(holdingsDB)...)
		codes = append(codes, holdingCodes(db)...)
	}
	doc := BuildNeed(db, codes, day, days, maxCodes, cntime.NowUTC())
	if err := writeJSON(outPath, doc); err != nil {
		fmt.Fprintf(os.Stderr, "export_minute_bars_need: write: %v\n", err)
		os.Exit(1)
	}
}
