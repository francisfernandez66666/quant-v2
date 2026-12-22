// cmd/export_vwap_curves —— §VWAP-PULLBACK-SHARED（2026-12-22）云端预烘 VWAP 回踩曲线。
//
// 为什么需要它：盒子买入循环里的逐票 5m/指数 get_market_data_ex 会打爆 QMT 订阅配额，
// 把 run_round 卡死（ErrorID 210000 / gmdSubscribe timeout）。修法是把曲线计算搬到云端，
// 用与引擎镜像完全相同的纯逻辑（internal/vwapcalib + engine.LoadVWAPPullbackCurve）
// 从 minute_klines（scale=5）与 index_daily 生成一份共享 JSON，经 carrier_shared.json
// 的共享运行态 vwap_pullback_curves 下发；盒子只读 PARAMS，缺失 fill-open 回基础值。
//
// 输出键名与 Python 载体现有 curve dict 逐字对齐（七键：cells/cell_samples/
// bucket_pooled/bucket_samples/all/all_samples/has_all），另带 day/max_bar_day/stale/
// reason/curve_config_fp/missing 便于观测。单票无数据只进 missing，不让整份导出失败。
// 日期一律走 cntime（北京墙钟）；max_bar_day 用 data.PrevTradingDay 校验新鲜度。
package main

import (
	"crypto/sha256"
	"encoding/hex"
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
	"quant-trading-v2/internal/engine"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/vwapcalib"
)

// ExportCurve 是单票曲线的线上形态（只保留七个消费键）。
type ExportCurve struct {
	Cells         map[string]float64 `json:"cells"`
	CellSamples   map[string]int     `json:"cell_samples"`
	BucketPooled  map[string]float64 `json:"bucket_pooled"`
	BucketSamples map[string]int     `json:"bucket_samples"`
	All           float64            `json:"all"`
	AllSamples    int                `json:"all_samples"`
	HasAll        bool               `json:"has_all"`
}

// ExportDoc 是 export_vwap_curves 的完整输出契约。
type ExportDoc struct {
	Day           string                 `json:"day"`
	MaxBarDay     string                 `json:"max_bar_day"`
	Stale         bool                   `json:"stale"`
	BuiltAt       string                 `json:"built_at"`
	Source        string                 `json:"source"`
	CurveConfigFP string                 `json:"curve_config_fp"`
	Curves        map[string]ExportCurve `json:"curves"`
	Missing       []string               `json:"missing"`
	Reason        string                 `json:"reason,omitempty"`
}

// curveConfigFingerprint 给校准配置算一个稳定短指纹（诊断用，不参与盒子逻辑）。
func curveConfigFingerprint(cfg vwapcalib.Config) string {
	raw, _ := json.Marshal(cfg)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:12]
}

// convertCurve 把 vwapcalib.Curve 转成七键线上形态（int 桶键转字符串，与 Python dict 一致）。
func convertCurve(c vwapcalib.Curve) ExportCurve {
	out := ExportCurve{
		Cells:         map[string]float64{},
		CellSamples:   map[string]int{},
		BucketPooled:  map[string]float64{},
		BucketSamples: map[string]int{},
		All:           c.All,
		AllSamples:    c.AllSamples,
		HasAll:        c.HasAll,
	}
	for k, v := range c.Cells {
		out.Cells[k] = v
	}
	for k, v := range c.CellSamples {
		out.CellSamples[k] = v
	}
	for k, v := range c.BucketPooled {
		out.BucketPooled[fmt.Sprintf("%d", k)] = v
	}
	for k, v := range c.BucketSamples {
		out.BucketSamples[fmt.Sprintf("%d", k)] = v
	}
	return out
}

// curveUsable 判断曲线是否值得下发：有任意命中格/桶或全池可用即可；全空进 missing。
func curveUsable(c vwapcalib.Curve) bool {
	return c.HasAll || len(c.Cells) > 0 || len(c.BucketPooled) > 0
}

// normalizeCodes 去重、排序并补交易所后缀；保留原顺序无意义，稳定排序便于字节比较。
func normalizeCodes(codes []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(codes))
	for _, raw := range codes {
		code := strings.TrimSpace(raw)
		if code == "" {
			continue
		}
		code = data.ExchangeSuffix(strings.ToUpper(code))
		if seen[code] {
			continue
		}
		seen[code] = true
		out = append(out, code)
	}
	sort.Strings(out)
	return out
}

// parseCodesArg 解析 --codes：逗号/空白分隔串、JSON 数组文件或文本文件（每行一个代码）。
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

// codesFromShared 读共享产物里的 precalc 键/可选 symbols 列表，并并入持仓库真实持仓 union。
// 2026-12-22 复核：minute_klines 在 trading.db（--db），real_positions 在生产被拆到 live.db
// （--holdings-db）；两者可能不是同一个文件，必须分别查询再 union，不能用 live.db 当分钟库。
func codesFromShared(sharedPath string, holdingsDBS ...*store.DB) []string {
	var raw []string
	if sharedPath != "" {
		if rawBytes, err := os.ReadFile(sharedPath); err == nil {
			var doc struct {
				Params struct {
					Precalc map[string]any `json:"precalc"`
					Symbols []string       `json:"symbols"`
				} `json:"params"`
			}
			if json.Unmarshal(rawBytes, &doc) == nil {
				for code := range doc.Params.Precalc {
					raw = append(raw, code)
				}
				raw = append(raw, doc.Params.Symbols...)
			}
		}
	}
	// 各账号/全局真实持仓（real_positions 是账本表；不存在/空表忽略）。
	seenDB := map[*store.DB]bool{}
	for _, db := range holdingsDBS {
		if db == nil || seenDB[db] {
			continue
		}
		seenDB[db] = true
		if rows, err := queryHoldingCodes(db); err == nil {
			raw = append(raw, rows...)
		}
	}
	return raw
}

// queryHoldingCodes 通过公开读面拿不到全部账号持仓，这里用 store 内部方法暴露的只读查询。
func queryHoldingCodes(db *store.DB) ([]string, error) {
	return db.RealPositionCodes()
}

// buildExport 核心导出逻辑（无全局状态，便于单测直接调用）。
func buildExport(db *store.DB, day string, codes []string, now time.Time) ExportDoc {
	cfg := engine.VWAPPullbackConfig()
	doc := ExportDoc{
		Day:           day,
		BuiltAt:       now.UTC().Format(time.RFC3339),
		Source:        fmt.Sprintf("minute_klines.scale%d", cfg.ScaleMinutes),
		CurveConfigFP: curveConfigFingerprint(cfg),
		Curves:        map[string]ExportCurve{},
		Missing:       []string{},
	}
	if maxDay, err := db.MinuteGlobalMaxDay(cfg.ScaleMinutes); err == nil && maxDay != "" {
		doc.MaxBarDay = maxDay
	}
	prev := data.PrevTradingDay(day)
	if doc.MaxBarDay == "" || (prev != "" && doc.MaxBarDay < prev) {
		doc.Stale = true
	}
	normalized := normalizeCodes(codes)
	for _, code := range normalized {
		curve, _ := engine.LoadVWAPPullbackCurve(db, code, day, cfg)
		if !curveUsable(curve) {
			doc.Missing = append(doc.Missing, code)
			continue
		}
		doc.Curves[code] = convertCurve(curve)
	}
	if len(doc.Curves) == 0 {
		doc.Reason = "no_curves"
	}
	return doc
}

// writeJSON 原子写或 stdout；ensure_ascii 等价由 encoding/json 默认转义保证。
func writeJSON(path string, doc ExportDoc) error {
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

// main 解析导出参数并调用 buildExport 写出共享 VWAP 曲线产物。
func main() {
	var dbPath string
	var holdingsPath string
	var day string
	var codesArg string
	var pool string
	var sharedPath string
	var outPath string
	flag.StringVar(&dbPath, "db", os.Getenv("HOTRELOAD_DB"), "minute_klines sqlite db path (trading.db)")
	flag.StringVar(&holdingsPath, "holdings-db", os.Getenv("LIVE_DB"), "ledger db for real_positions union (live.db)")
	flag.StringVar(&day, "day", "", "trading day YYYYMMDD (default: Beijing today)")
	flag.StringVar(&codesArg, "codes", "", "codes: comma list, JSON array or file path")
	flag.StringVar(&pool, "pool", "", "shared -> read carrier_shared.json precalc + holdings union")
	flag.StringVar(&sharedPath, "shared", "", "carrier_shared.json path for --pool shared")
	flag.StringVar(&outPath, "out", "", "output JSON path (default stdout)")
	flag.Parse()
	if dbPath == "" {
		dbPath = "/var/lib/quant-trading-v2/trading.db"
	}
	if day == "" {
		day = cntime.DayCompactOf(cntime.Now())
	}
	if len(day) != 8 {
		fmt.Fprintln(os.Stderr, "export_vwap_curves: --day must be YYYYMMDD")
		os.Exit(2)
	}
	codes, err := parseCodesArg(codesArg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "export_vwap_curves: codes parse: %v\n", err)
		os.Exit(2)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "export_vwap_curves: open db: %v\n", err)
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
		codes = append(codes, codesFromShared(sharedPath, db, holdingsDB)...)
	}
	doc := buildExport(db, day, codes, cntime.NowUTC())
	if err := writeJSON(outPath, doc); err != nil {
		fmt.Fprintf(os.Stderr, "export_vwap_curves: write: %v\n", err)
		os.Exit(1)
	}
}
