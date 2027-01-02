// import_box_kline — §514 §BOX-KLINE-PRIMARY（2027-01-02）盒端 K 线导出包导入 CLI。
//
// 用法：
//
//	import_box_kline --data-dir <dir> --export-dir <dir> [--warm-start 20230418] [--end YYYYMMDD] [--dry-run]
//
// 流程：读 manifest.json → 逐文件校验 sha256/行数/日期范围 → 解析 bars_*.csv.gz + events.csv.gz
// → store.ImportQmtKline（单事务：同键异值冲突拒绝 / 重建因子 / 覆盖闸 / daily 交叉校验 /
// 写 data_versions(qmt_daily,qmt_adj_factor) 并激活）。任一步失败打印 QMT_KLINE_IMPORT_FAIL
// 并以非零退出；成功打印 QMT_KLINE_IMPORT_OK。
package main

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"quant-trading-v2/internal/store"
)

// exportManifest 盒端导出包 manifest.json 契约（方案 §3.2）。
type exportManifest struct {
	ExportID    string          `json:"export_id"`
	BoxUID      string          `json:"box_uid"`
	GeneratedAt string          `json:"generated_at"`
	StartDay    string          `json:"start_day"`
	EndDay      string          `json:"end_day"`
	Codes       int             `json:"codes"`
	Rows        int             `json:"rows"`
	MinDate     string          `json:"min_date"`
	MaxDate     string          `json:"max_date"`
	Files       []exportFileRow `json:"files"`
	Missing     []string        `json:"missing_codes"`
	Source      string          `json:"source"`
}

type exportFileRow struct {
	Name   string `json:"name"`
	Rows   int    `json:"rows"`
	SHA256 string `json:"sha256"`
}

func compactDate(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "-", "")
	return s
}

func validDay(s string) bool {
	if len(s) != 8 {
		return false
	}
	for i := 0; i < 8; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func openCSVGz(path string) (*csv.Reader, func(), error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		f.Close()
		return nil, nil, fmt.Errorf("gzip: %w", err)
	}
	cr := csv.NewReader(gz)
	cr.FieldsPerRecord = -1
	return cr, func() { _ = gz.Close(); _ = f.Close() }, nil
}

func finiteNonNeg(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

func finitePos(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0
}

// parseBarsFile 解析 bars_*.csv.gz（ts_code,trade_date,open,high,low,close,vol,amount）。
func parseBarsFile(path string, minDay, maxDay string) ([]store.QmtDailyRow, error) {
	cr, closeFn, err := openCSVGz(path)
	if err != nil {
		return nil, err
	}
	defer closeFn()
	header, err := cr.Read()
	if err != nil {
		return nil, fmt.Errorf("bars header: %w", err)
	}
	want := []string{"ts_code", "trade_date", "open", "high", "low", "close", "vol", "amount"}
	if len(header) != len(want) {
		return nil, fmt.Errorf("bars header cols=%d want=%d", len(header), len(want))
	}
	for i := range want {
		if strings.TrimSpace(header[i]) != want[i] {
			return nil, fmt.Errorf("bars header[%d]=%q want %q", i, header[i], want[i])
		}
	}
	var out []store.QmtDailyRow
	prevCode, prevDay := "", ""
	for {
		rec, rerr := cr.Read()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return nil, fmt.Errorf("bars row: %w", rerr)
		}
		if len(rec) != 8 {
			return nil, fmt.Errorf("bars row cols=%d", len(rec))
		}
		code := strings.TrimSpace(rec[0])
		day := compactDate(rec[1])
		if code == "" || !validDay(day) {
			return nil, fmt.Errorf("bars bad key %q %q", code, day)
		}
		if minDay != "" && day < minDay {
			return nil, fmt.Errorf("bars date %s below min %s", day, minDay)
		}
		if maxDay != "" && day > maxDay {
			return nil, fmt.Errorf("bars date %s above max %s", day, maxDay)
		}
		if code < prevCode || (code == prevCode && day <= prevDay) {
			return nil, fmt.Errorf("bars not ascending at %s %s", code, day)
		}
		prevCode, prevDay = code, day
		f := func(i int) (float64, error) {
			v, perr := strconv.ParseFloat(strings.TrimSpace(rec[i]), 64)
			if perr != nil || math.IsNaN(v) || math.IsInf(v, 0) {
				return 0, fmt.Errorf("bars bad float col %d %q", i, rec[i])
			}
			return v, nil
		}
		o, err := f(2)
		if err != nil {
			return nil, err
		}
		h, err := f(3)
		if err != nil {
			return nil, err
		}
		l, err := f(4)
		if err != nil {
			return nil, err
		}
		c, err := f(5)
		if err != nil {
			return nil, err
		}
		v, err := f(6)
		if err != nil {
			return nil, err
		}
		amt, err := f(7)
		if err != nil {
			return nil, err
		}
		if !finitePos(o) || !finitePos(h) || !finitePos(l) || !finitePos(c) || h < l || !finiteNonNeg(v) || !finiteNonNeg(amt) {
			return nil, fmt.Errorf("bars invalid ohlcv %s %s", code, day)
		}
		out = append(out, store.QmtDailyRow{TsCode: code, TradeDate: day,
			Open: o, High: h, Low: l, Close: c, Vol: v, Amount: amt})
	}
	return out, nil
}

// parseEventsFile 解析 events.csv.gz（ts_code,ex_date,dividend,bonus_ratio,allot_ratio,allot_price）。
func parseEventsFile(path string) ([]store.ThsAdjEvent, error) {
	cr, closeFn, err := openCSVGz(path)
	if err != nil {
		return nil, err
	}
	defer closeFn()
	header, err := cr.Read()
	if err != nil {
		return nil, fmt.Errorf("events header: %w", err)
	}
	want := []string{"ts_code", "ex_date", "dividend", "bonus_ratio", "allot_ratio", "allot_price"}
	if len(header) != len(want) {
		return nil, fmt.Errorf("events header cols=%d want=%d", len(header), len(want))
	}
	for i := range want {
		if strings.TrimSpace(header[i]) != want[i] {
			return nil, fmt.Errorf("events header[%d]=%q want %q", i, header[i], want[i])
		}
	}
	var out []store.ThsAdjEvent
	for {
		rec, rerr := cr.Read()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return nil, fmt.Errorf("events row: %w", rerr)
		}
		if len(rec) != 6 {
			return nil, fmt.Errorf("events row cols=%d", len(rec))
		}
		code := strings.TrimSpace(rec[0])
		ex := compactDate(rec[1])
		if code == "" || !validDay(ex) {
			return nil, fmt.Errorf("events bad key %q %q", code, ex)
		}
		nums := make([]float64, 4)
		for i := 0; i < 4; i++ {
			v, perr := strconv.ParseFloat(strings.TrimSpace(rec[2+i]), 64)
			if perr != nil || math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Errorf("events bad float %s %s col %d", code, ex, 2+i)
			}
			nums[i] = v
		}
		out = append(out, store.ThsAdjEvent{TsCode: code, ExDate: ex,
			Dividend: nums[0], BonusRatio: nums[1], AllotRatio: nums[2], AllotPrice: nums[3]})
	}
	return out, nil
}

// buildImportFromDir 校验导出目录并组装导入输入（可单测，不触碰 DB）。
func buildImportFromDir(dir, warmStart, end string) (store.QmtKlineImportInput, error) {
	var in store.QmtKlineImportInput
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return in, fmt.Errorf("read manifest: %w", err)
	}
	var m exportManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return in, fmt.Errorf("parse manifest: %w", err)
	}
	if strings.TrimSpace(m.ExportID) == "" {
		return in, fmt.Errorf("manifest export_id missing")
	}
	if m.Source != "" && m.Source != "qmt" {
		return in, fmt.Errorf("manifest source=%q want qmt", m.Source)
	}
	startDay, endDay := compactDate(m.StartDay), compactDate(m.EndDay)
	if !validDay(startDay) || !validDay(endDay) || startDay > endDay {
		return in, fmt.Errorf("manifest bad window %q..%q", m.StartDay, m.EndDay)
	}
	if m.Rows <= 0 {
		return in, fmt.Errorf("manifest rows=%d invalid", m.Rows)
	}
	manifestSum, _ := sha256File(filepath.Join(dir, "manifest.json"))
	var bars []store.QmtDailyRow
	var events []store.ThsAdjEvent
	sawBars := false
	for _, fr := range m.Files {
		name := strings.TrimSpace(fr.Name)
		if name == "" || strings.ContainsAny(name, `/\`) {
			return in, fmt.Errorf("manifest bad file name %q", fr.Name)
		}
		path := filepath.Join(dir, name)
		sum, serr := sha256File(path)
		if serr != nil {
			return in, fmt.Errorf("manifest file %s: %w", name, serr)
		}
		if !strings.EqualFold(sum, strings.TrimSpace(fr.SHA256)) {
			return in, fmt.Errorf("manifest sha mismatch %s", name)
		}
		switch {
		case strings.HasPrefix(name, "bars_") && strings.HasSuffix(name, ".csv.gz"):
			sawBars = true
			rows, perr := parseBarsFile(path, startDay, endDay)
			if perr != nil {
				return in, perr
			}
			if len(rows) != fr.Rows {
				return in, fmt.Errorf("manifest rows mismatch %s got=%d want=%d", name, len(rows), fr.Rows)
			}
			bars = append(bars, rows...)
		case name == "events.csv.gz":
			rows, perr := parseEventsFile(path)
			if perr != nil {
				return in, perr
			}
			if len(rows) != fr.Rows {
				return in, fmt.Errorf("manifest events rows mismatch got=%d want=%d", len(rows), fr.Rows)
			}
			events = rows
		default:
			return in, fmt.Errorf("manifest unknown file %q", name)
		}
	}
	if !sawBars || len(bars) == 0 {
		return in, fmt.Errorf("manifest missing bars files")
	}
	if len(bars) != m.Rows {
		return in, fmt.Errorf("manifest total rows mismatch got=%d want=%d", len(bars), m.Rows)
	}
	codes := map[string]bool{}
	for _, b := range bars {
		codes[b.TsCode] = true
	}
	if m.Codes > 0 && len(codes) != m.Codes {
		return in, fmt.Errorf("manifest codes mismatch got=%d want=%d", len(codes), m.Codes)
	}
	if m.MinDate != "" && compactDate(m.MinDate) != bars[0].TradeDate {
		return in, fmt.Errorf("manifest min_date mismatch got=%s want=%s", bars[0].TradeDate, compactDate(m.MinDate))
	}
	last := bars[len(bars)-1].TradeDate
	if m.MaxDate != "" && compactDate(m.MaxDate) != last {
		return in, fmt.Errorf("manifest max_date mismatch got=%s want=%s", last, compactDate(m.MaxDate))
	}
	in = store.QmtKlineImportInput{
		ExportID: m.ExportID, BoxUID: m.BoxUID, GeneratedAt: m.GeneratedAt,
		StartDay: startDay, EndDay: endDay, ManifestSHA256: manifestSum,
		Bars: bars, Events: events, WarmStart: compactDate(warmStart), End: compactDate(end),
	}
	return in, nil
}

func defaultDBPath(dataDir string) string {
	return filepath.Join(dataDir, "trading.db")
}

func main() {
	fs := flag.NewFlagSet("import_box_kline", flag.ExitOnError)
	dataDir := fs.String("data-dir", "", "数据目录（缺省 QUANT_DATA_DIR 或 ~/.quant-trading-v2）")
	dbPath := fs.String("db", "", "trading.db 路径（缺省 <data-dir>/trading.db）")
	exportDir := fs.String("export-dir", "", "盒端导出目录（含 manifest.json）")
	warmStart := fs.String("warm-start", "20230418", "覆盖闸起点 YYYYMMDD")
	end := fs.String("end", "", "覆盖闸终点 YYYYMMDD（缺省 manifest end_day）")
	dryRun := fs.Bool("dry-run", false, "只校验与预检，不写库")
	_ = fs.Parse(os.Args[1:])
	fail := func(format string, args ...any) {
		fmt.Printf("QMT_KLINE_IMPORT_FAIL reason=%s\n", fmt.Sprintf(format, args...))
		os.Exit(2)
	}
	if strings.TrimSpace(*exportDir) == "" {
		fail("export_dir_required")
	}
	in, err := buildImportFromDir(*exportDir, *warmStart, *end)
	if err != nil {
		fail("%v", err)
	}
	in.DryRun = *dryRun
	dir := *dataDir
	if dir == "" {
		dir = os.Getenv("QUANT_DATA_DIR")
	}
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".quant-trading-v2")
	}
	// 解析数据目录与库路径（缺省 <data-dir>/trading.db），然后打开研究库
	if strings.TrimSpace(*dbPath) == "" {
		*dbPath = defaultDBPath(dir)
	} // 库路径缺省回落
	db, err := store.Open(*dbPath)
	if err != nil {
		fail("open_db: %v", err)
	}
	defer db.Close()
	res, err := db.ImportQmtKline(in)
	if err != nil {
		fail("%v", err)
	}
	if *dryRun {
		fmt.Printf("QMT_KLINE_IMPORT_DRY_RUN export=%s rows=%d events=%d version=%s\n",
			in.ExportID, res.Rows, res.Events, res.Version)
		return
	}
	fmt.Printf("QMT_KLINE_IMPORT_OK export=%s version=%s rows=%d codes=%d events=%d coverage_total=%d xcheck_total=%d xcheck_bad=%d requires_audit=%v\n",
		in.ExportID, res.Version, res.Rows, res.Codes, res.Events, res.CoverageTotal,
		res.XCheckTotal, res.XCheckBad, res.RequiresAudit)
}
