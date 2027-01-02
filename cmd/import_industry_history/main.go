// import_industry_history — §515 §INDUSTRY-HISTORY-IMPORT（2027-01-02）行业历史映射导入 CLI。
//
// 用法：
//
//	import_industry_history --data-dir <dir> --file <rows.csv.gz|rows.jsonl[.gz]> --version <ver>
//	    [--source <src>] [--classification CSRC1] [--window-start 20230801] [--window-end 20261231] [--dry-run]
//
// 输入列：ts_code,industry,effective_from,effective_to,classification（日期 YYYYMMDD，空=至今）。
// 校验全部通过才激活（重叠/倒置/空行业/覆盖缺失 → 拒绝且 data_versions 不变）；绝不改写
// stocks.industry。成功打印 INDUSTRY_HISTORY_IMPORT_OK，失败打印 INDUSTRY_HISTORY_IMPORT_FAIL。
package main

import (
	"bufio"
	"compress/gzip"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"quant-trading-v2/internal/store"
)

// openMaybeGz 按扩展名打开输入文件：.gz 走 gzip 解压，其余按纯文本读取。
func openMaybeGz(path string) (io.ReadCloser, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(strings.ToLower(path), ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			f.Close()
			return nil, err
		}
		return &gzReadCloser{gz: gz, f: f}, nil
	}
	return f, nil
}

// gzReadCloser gzip 读取器与底层文件的组合关闭器（关闭时两者一起释放）。
type gzReadCloser struct {
	gz *gzip.Reader
	f  *os.File
}

// Read 透传 gzip 读取。
func (g *gzReadCloser) Read(p []byte) (int, error) { return g.gz.Read(p) }

// Close 依次关闭 gzip 流与底层文件。
func (g *gzReadCloser) Close() error {
	_ = g.gz.Close()
	return g.f.Close()
}

// parseIndustryCSV 解析 CSV 输入（表头需含 ts_code/industry/effective_from/effective_to，
// classification 可选；行值原样保留由 store 统一校验）。
func parseIndustryCSV(r io.Reader) ([]store.IndustryHistoryRow, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	header, err := cr.Read()
	if err != nil {
		return nil, fmt.Errorf("header: %w", err)
	}
	idx := map[string]int{}
	for i, h := range header {
		idx[strings.TrimSpace(strings.ToLower(h))] = i
	}
	need := []string{"ts_code", "industry", "effective_from", "effective_to"}
	for _, k := range need {
		if _, ok := idx[k]; !ok {
			return nil, fmt.Errorf("missing column %q", k)
		}
	}
	clsIdx, hasCls := idx["classification"]
	var out []store.IndustryHistoryRow
	for {
		rec, rerr := cr.Read()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return nil, rerr
		}
		get := func(i int) string {
			if i < 0 || i >= len(rec) {
				return ""
			}
			return strings.TrimSpace(rec[i])
		}
		row := store.IndustryHistoryRow{
			TsCode: get(idx["ts_code"]), Industry: get(idx["industry"]),
			EffectiveFrom: get(idx["effective_from"]), EffectiveTo: get(idx["effective_to"]),
		}
		if hasCls {
			row.Classification = get(clsIdx)
		}
		out = append(out, row)
	}
	return out, nil
}

// parseIndustryJSONL 解析 JSONL 输入（每行一个对象，字段与 CSV 列同名）。
func parseIndustryJSONL(r io.Reader) ([]store.IndustryHistoryRow, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var out []store.IndustryHistoryRow
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec struct {
			TsCode         string `json:"ts_code"`
			Industry       string `json:"industry"`
			EffectiveFrom  string `json:"effective_from"`
			EffectiveTo    string `json:"effective_to"`
			Classification string `json:"classification"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return nil, fmt.Errorf("jsonl: %w", err)
		}
		out = append(out, store.IndustryHistoryRow{
			TsCode: rec.TsCode, Industry: rec.Industry,
			EffectiveFrom: rec.EffectiveFrom, EffectiveTo: rec.EffectiveTo,
			Classification: rec.Classification,
		})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// parseIndustryFile 按文件后缀分派 CSV/JSONL 解析器（.csv/.csv.gz/.jsonl/.jsonl.gz）。
func parseIndustryFile(path string) ([]store.IndustryHistoryRow, error) {
	rc, err := openMaybeGz(path)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	lower := strings.ToLower(path)
	switch {
	case strings.Contains(lower, ".jsonl"):
		return parseIndustryJSONL(rc)
	case strings.HasSuffix(lower, ".csv") || strings.Contains(lower, ".csv.gz"):
		return parseIndustryCSV(rc)
	default:
		return nil, fmt.Errorf("unsupported file type %q (want .csv/.csv.gz/.jsonl/.jsonl.gz)", filepath.Base(path))
	}
}

// main 导入 CLI 入口：解析参数 → 解析输入文件 → 打开研究库 → ImportIndustryHistory。
// 失败统一打印 INDUSTRY_HISTORY_IMPORT_FAIL 并以非零退出（fail-closed）。
func main() {
	fs := flag.NewFlagSet("import_industry_history", flag.ExitOnError)
	dataDir := fs.String("data-dir", "", "数据目录（缺省 QUANT_DATA_DIR 或 ~/.quant-trading-v2）")
	dbPath := fs.String("db", "", "trading.db 路径（缺省 <data-dir>/trading.db）")
	file := fs.String("file", "", "输入文件（csv/csv.gz/jsonl/jsonl.gz）")
	version := fs.String("version", "", "版本标识（写 industry_history_versions/data_versions）")
	source := fs.String("source", "", "数据来源标识")
	classification := fs.String("classification", "CSRC1", "行业分类体系（CSRC1/CSRC2/SW1...）")
	windowStart := fs.String("window-start", "20230801", "覆盖闸起点 YYYYMMDD")
	windowEnd := fs.String("window-end", "20261231", "覆盖闸终点 YYYYMMDD")
	dryRun := fs.Bool("dry-run", false, "只校验与预检，不写库")
	stageOnly := fs.Bool("stage-only", false, "仅引入留档(status=staged)，覆盖不足时不激活 B4")
	// 参数解析完成后逐项校验必需项（缺文件/缺版本号直接 fail-closed）。
	_ = fs.Parse(os.Args[1:])
	fail := func(format string, args ...any) {
		fmt.Printf("INDUSTRY_HISTORY_IMPORT_FAIL reason=%s\n", fmt.Sprintf(format, args...))
		os.Exit(2)
	}
	if strings.TrimSpace(*file) == "" {
		fail("file_required")
	}
	if strings.TrimSpace(*version) == "" {
		fail("version_required")
	}
	rows, err := parseIndustryFile(*file)
	if err != nil {
		fail("parse: %v", err)
	}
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
		*dbPath = filepath.Join(dir, "trading.db")
	} // 库路径缺省回落
	db, err := store.Open(*dbPath)
	if err != nil {
		fail("open_db: %v", err)
	}
	defer db.Close()
	res, err := db.ImportIndustryHistory(store.IndustryHistoryImportInput{
		Version: *version, Source: *source, Classification: *classification,
		WindowStart: *windowStart, WindowEnd: *windowEnd, Rows: rows, DryRun: *dryRun,
		StageOnly: *stageOnly,
	})
	if err != nil {
		fail("%v", err)
	}
	// 留档模式不激活 B4，读数显式报 coverage_missing 与 status=staged
	if *stageOnly {
		fmt.Printf("INDUSTRY_HISTORY_IMPORT_STAGED version=%s rows=%d codes=%d digest=%s coverage_total=%d coverage_missing=%d status=staged\n",
			res.Version, res.Rows, res.Codes, res.Digest, res.CoverageTotal, res.CoverageMissing)
		return
	}
	if *dryRun {
		fmt.Printf("INDUSTRY_HISTORY_IMPORT_DRY_RUN version=%s rows=%d codes=%d digest=%s unknown_codes=%d\n",
			res.Version, res.Rows, res.Codes, res.Digest, res.UnknownCodes)
		return
	}
	fmt.Printf("INDUSTRY_HISTORY_IMPORT_OK version=%s rows=%d codes=%d digest=%s coverage_total=%d unknown_codes=%d delisted_samples=%d backup=%s\n",
		res.Version, res.Rows, res.Codes, res.Digest, res.CoverageTotal, res.UnknownCodes, res.DelistedSamples, res.BackupTable)
}
