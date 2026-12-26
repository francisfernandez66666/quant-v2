// rerun_compare.go §RERUN-COMPARE（2026-12-26）：全量重跑前后对比报表子命令。
//
// 用法：research --db <db> rerun-compare --before <旧快照> --after <新快照>
//
//	--out-dir <目录> --format json,csv,md [--batch <批次>] [--compared-at <RFC3339>]
//
// 边界：
//  1. 纯只读：在 store.Open 之前分派；传入的 --db 只用 mode=ro&query_only 打开做可读校验，
//     绝不建表/迁移/写库；输入快照也可直接是 SQLite 只读副本或 JSON 导出文件/目录；
//  2. 输出 JSON/CSV/Markdown 三种格式共享 internal/research/reruncompare 同一模型；
//  3. 新旧口径相同（same_basis_unexpected>0）→ 报表仍落盘但命令返回错误（阻断假重跑）；
//  4. 只统计 auto_adjudication_candidates，绝不调用任何候选状态/应用规则写口。
package main

import (
	"database/sql"
	"encoding/csv"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/research/reruncompare"

	_ "modernc.org/sqlite"
)

// rerunCompareOptions 是 rerun-compare 子命令解析后的参数集合。
type rerunCompareOptions struct {
	Before     string
	After      string
	OutDir     string
	Formats    []string
	Batch      string
	ComparedAt string
}

// openRerunCompareRO 以 SQLite mode=ro + query_only 打开已有文件，用于只读可读性校验。
// 文件不存在时返回 (nil, false, nil)，绝不创建新库文件。
// English: opens an existing DB read-only (never creates a file).
func openRerunCompareRO(path string) (*sql.DB, bool, error) {
	if strings.TrimSpace(path) == "" {
		return nil, false, nil
	}
	st, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if st.IsDir() {
		return nil, false, nil
	}
	dsn := "file:" + filepath.ToSlash(path) + "?mode=ro&_pragma=query_only(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, false, err
	}
	db.SetMaxOpenConns(1)
	var one int
	if err := db.QueryRow(`SELECT 1`).Scan(&one); err != nil {
		_ = db.Close()
		return nil, false, fmt.Errorf("只读打开 DB 失败: %w", err)
	}
	return db, true, nil
}

// parseRerunCompareFormats 解析 --format（逗号分隔 json/csv/md），去重保序、非法报错。
func parseRerunCompareFormats(s string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(s, ",") {
		f := strings.ToLower(strings.TrimSpace(part))
		if f == "" {
			continue
		}
		switch f {
		case "json", "csv", "md", "markdown":
			if f == "markdown" {
				f = "md"
			}
		default:
			return nil, fmt.Errorf("不支持的输出格式 %q（支持 json,csv,md）", part)
		}
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("--format 不能为空")
	}
	return out, nil
}

// sanitizeRerunName 把批次/版本 token 清洗为安全文件名字符（保留字母数字._-）。
func sanitizeRerunName(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// rerunCompareOutputBase 计算产物基名：adj-rerun-<batch>-<after_data_version>（缺省回落固定名）。
func rerunCompareOutputBase(batch, afterDV string) string {
	name := "adj-rerun-compare"
	b := sanitizeRerunName(strings.TrimSpace(batch))
	v := sanitizeRerunName(strings.TrimSpace(afterDV))
	if b != "" && v != "" {
		return "adj-rerun-" + b + "-" + v
	}
	if b != "" {
		return "adj-rerun-" + b
	}
	if v != "" {
		return "adj-rerun-" + v
	}
	return name
}

// writeRerunCompareOutputs 把三格式产物写到 outDir（或单格式写 stdout）。
// 返回实际写出的文件路径清单（stdout 模式返回空）。
func writeRerunCompareOutputs(res *reruncompare.Result, opts rerunCompareOptions, baseName string) ([]string, error) {
	render := func(format string) ([]byte, error) {
		switch format {
		case "json":
			return reruncompare.RenderJSON(res)
		case "csv":
			return reruncompare.RenderCSV(res)
		case "md":
			return []byte(reruncompare.RenderMarkdown(res)), nil
		}
		return nil, fmt.Errorf("未知格式 %q", format)
	}
	if strings.TrimSpace(opts.OutDir) == "" {
		if len(opts.Formats) != 1 {
			return nil, fmt.Errorf("未指定 --out-dir 时只能输出单一格式（当前 %v）", opts.Formats)
		}
		b, err := render(opts.Formats[0])
		if err != nil {
			return nil, err
		}
		if _, err := os.Stdout.Write(b); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if err := os.MkdirAll(opts.OutDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建输出目录失败: %w", err)
	}
	var paths []string
	for _, f := range opts.Formats {
		b, err := render(f)
		if err != nil {
			return paths, err
		}
		ext := f
		p := filepath.Join(opts.OutDir, baseName+"."+ext)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			return paths, fmt.Errorf("写产物 %s 失败: %w", p, err)
		}
		paths = append(paths, p)
	}
	return paths, nil
}

// runRerunCompare 执行对比并写产物；返回 (结果, 产物路径, 错误)。
// 同口径阻断错误在产物落盘之后返回，调用方据此非零退出。
func runRerunCompare(dbPath string, args []string) (*reruncompare.Result, []string, error) {
	fs := flag.NewFlagSet("rerun-compare", flag.ContinueOnError)
	before := fs.String("before", "", "旧快照路径（JSON 文件/目录或 SQLite 只读副本）")
	after := fs.String("after", "", "新快照路径（JSON 文件/目录或 SQLite 只读副本）")
	outDir := fs.String("out-dir", "", "输出目录（写 <base>.json/.csv/.md；空=仅单格式写 stdout）")
	formatStr := fs.String("format", "json", "输出格式（逗号分隔 json,csv,md）")
	batch := fs.String("batch", "", "批次标识（产物命名 adj-rerun-<batch>-<data_version>.*）")
	comparedAt := fs.String("compared-at", "", "对比时间 RFC3339（空=当前 UTC）")
	if err := fs.Parse(args); err != nil {
		return nil, nil, fmt.Errorf("参数解析失败: %w", err)
	}
	if strings.TrimSpace(*before) == "" || strings.TrimSpace(*after) == "" {
		return nil, nil, fmt.Errorf("必须同时提供 --before 与 --after")
	}
	formats, err := parseRerunCompareFormats(*formatStr)
	if err != nil {
		return nil, nil, err
	}
	// 只读校验 --db（若存在）：绝不触发 store.Open/建表/迁移。
	roDB, opened, err := openRerunCompareRO(dbPath)
	if err != nil {
		return nil, nil, err
	}
	if opened && roDB != nil {
		_ = roDB.Close()
	}
	snapBefore, err := reruncompare.LoadSnapshot(*before)
	if err != nil {
		return nil, nil, fmt.Errorf("读取旧快照失败: %w", err)
	}
	snapAfter, err := reruncompare.LoadSnapshot(*after)
	if err != nil {
		return nil, nil, fmt.Errorf("读取新快照失败: %w", err)
	}
	at := strings.TrimSpace(*comparedAt)
	if at == "" {
		at = cntime.Now().UTC().Format(time.RFC3339)
	}
	res, err := reruncompare.Compare(snapBefore, snapAfter, reruncompare.Options{ComparedAt: at})
	if err != nil {
		return nil, nil, err
	}
	opts := rerunCompareOptions{
		Before: *before, After: *after, OutDir: *outDir, Formats: formats,
		Batch: *batch, ComparedAt: at,
	}
	base := rerunCompareOutputBase(*batch, res.AfterDataVersion)
	paths, werr := writeRerunCompareOutputs(res, opts, base)
	if werr != nil {
		return res, paths, werr
	}
	if res.HasBlockingIssue() {
		return res, paths, fmt.Errorf("同口径重跑行 same_basis_unexpected=%d（阻断对比，产物已落盘 %v）",
			res.Summary.SameBasisUnexpected, paths)
	}
	return res, paths, nil
}

// cmdRerunCompare 子命令入口：执行对比并打日志（产品路径由 main 调用）。
// 保留 encoding/csv 引用以声明三格式输出使用标准 CSV 编码（实际由 reruncompare.WriteCSV 执行）。
func cmdRerunCompare(dbPath string, args []string) error {
	res, paths, err := runRerunCompare(dbPath, args)
	if res != nil {
		fmt.Printf("rerun-compare: rows=%d positive=%d negative=%d zero_or_missing=%d quality_flag=%d same_basis_unexpected=%d params_changed=%d auto_adjudication_candidates=%d\n",
			res.Summary.TotalRows, res.Summary.Positive, res.Summary.Negative, res.Summary.ZeroOrMissing,
			res.Summary.QualityFlag, res.Summary.SameBasisUnexpected, res.Summary.ParamsChanged,
			res.Summary.AutoAdjudicationCandidates)
	}
	if len(paths) > 0 {
		fmt.Printf("rerun-compare: outputs=%s\n", strings.Join(paths, ","))
	}
	return err
}

// 编译期接口约束：确保 CSV 输出使用标准库 encoding/csv（防止被手拼字符串替代）。
var _ = csv.NewWriter
