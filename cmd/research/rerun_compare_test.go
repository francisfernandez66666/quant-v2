// rerun_compare_test.go §RERUN-COMPARE（2026-12-26）：rerun-compare CLI 参数、产物命名、
// 错误退出与只读 DB 校验。English: CLI behavior tests for rerun-compare.
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const rerunCLIBeforeJSON = `{
  "adj_basis": "hfq-forward-fill-2:dv=dv-old:ev=11111111",
  "data_version": "dv-old",
  "candidates": [
    {"candidate_id": "1", "kind": "factor", "status": "applied", "params": {"a": 1},
     "avg_excess": 0.02, "gen_excess_raw": 0.05, "duration_s": 12.5}
  ]
}`

const rerunCLIAfterJSON = `{
  "adj_basis": "hfq-forward-fill-2:dv=dv-new:ev=22222222",
  "data_version": "dv-new",
  "audit_run_id": "audit-new-001",
  "candidates": [
    {"candidate_id": "1", "kind": "factor", "status": "proposed", "params": {"a": 2},
     "avg_excess": 0.03, "gen_excess_raw": 0.04, "gen_excess_robust": 0.02,
     "bad_adj_stocks": 0, "skipped_events_bad_adj": 0, "unverified_rows": 0,
     "b4_status": "ok", "duration_s": 10},
    {"candidate_id": "2", "kind": "pattern", "status": "proposed", "params": {"x": 1},
     "avg_excess": -0.01}
  ]
}`

// writeRerunCLISnapshot 写一份临时快照 JSON 并返回路径。
func writeRerunCLISnapshot(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

// TestRerunCompareCLIArgsAndOutputs 覆盖 CLI 参数校验、--out-dir 产物命名、三格式一致性、
// 缺文件/坏 JSON/无 --before --after 非零报错、同口径阻断产物仍落盘、只读 DB 不创建文件。
func TestRerunCompareCLIArgsAndOutputs(t *testing.T) {
	dir := t.TempDir()
	before := writeRerunCLISnapshot(t, dir, "before.json", rerunCLIBeforeJSON)
	after := writeRerunCLISnapshot(t, dir, "after.json", rerunCLIAfterJSON)

	// 1) 无 --before/--after 报错。
	if _, _, err := runRerunCompare("", []string{"--format", "json"}); err == nil ||
		!strings.Contains(err.Error(), "必须同时提供 --before 与 --after") {
		t.Fatalf("缺 --before/--after 应报错: %v", err)
	}
	if _, _, err := runRerunCompare("", []string{"--before", before, "--format", "json"}); err == nil ||
		!strings.Contains(err.Error(), "必须同时提供 --before 与 --after") {
		t.Fatalf("缺 --after 应报错: %v", err)
	}

	// 2) 格式解析：逗号拆分、大小写/空白归一、markdown 归一为 md、去重保序、非法/空报错。
	formats, err := parseRerunCompareFormats("json, CSV,md,markdown,")
	if err != nil {
		t.Fatalf("parseRerunCompareFormats: %v", err)
	}
	if strings.Join(formats, ",") != "json,csv,md" {
		t.Fatalf("formats=%v 期望 [json csv md]", formats)
	}
	if _, err := parseRerunCompareFormats("json,xml"); err == nil {
		t.Fatal("非法格式应报错")
	}
	if _, err := parseRerunCompareFormats(" , "); err == nil {
		t.Fatal("空格式应报错")
	}

	// 3) --out-dir 三格式产物命名：adj-rerun-<batch>-<after_data_version>.<ext>，batch 清洗非法字符。
	outDir := filepath.Join(dir, "out")
	res, paths, err := runRerunCompare("", []string{
		"--before", before, "--after", after,
		"--out-dir", outDir, "--format", "json,csv,md",
		"--batch", "b/1", "--compared-at", "2026-12-26T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("runRerunCompare: %v", err)
	}
	if res == nil || res.AfterDataVersion != "dv-new" || res.Summary.TotalRows != 2 {
		t.Fatalf("对比结果头不符: %+v", res)
	}
	wantBase := filepath.Join(outDir, "adj-rerun-b_1-dv-new")
	wantPaths := []string{wantBase + ".json", wantBase + ".csv", wantBase + ".md"}
	if len(paths) != 3 || strings.Join(paths, ",") != strings.Join(wantPaths, ",") {
		t.Fatalf("产物路径=%v 期望 %v", paths, wantPaths)
	}
	for _, p := range wantPaths {
		st, err := os.Stat(p)
		if err != nil || st.Size() == 0 {
			t.Fatalf("产物缺失或为空 %s: err=%v", p, err)
		}
	}
	jsonBody, _ := os.ReadFile(wantPaths[0])
	if !strings.Contains(string(jsonBody), `"schema": "adj-rerun-compare/v1"`) &&
		!strings.Contains(string(jsonBody), `"schema":"adj-rerun-compare/v1"`) {
		t.Fatalf("JSON 产物缺 schema: %.200s", jsonBody)
	}
	csvBody, _ := os.ReadFile(wantPaths[1])
	csvLines := strings.Split(strings.TrimSpace(string(csvBody)), "\n")
	if !strings.HasPrefix(csvLines[0], "candidate_id,") || len(csvLines) != 3 {
		t.Fatalf("CSV 表头/行数不符 (%d 行): %.120s", len(csvLines), csvBody)
	}
	mdBody, _ := os.ReadFile(wantPaths[2])
	if !strings.Contains(string(mdBody), "| candidate_id |") {
		t.Fatalf("Markdown 产物缺表头: %.200s", mdBody)
	}
	// 直接验证命名辅助函数缺省回落。
	if got := rerunCompareOutputBase("", ""); got != "adj-rerun-compare" {
		t.Fatalf("空 batch/dv 基名=%q", got)
	}
	if got := rerunCompareOutputBase("", "dv-x"); got != "adj-rerun-dv-x" {
		t.Fatalf("仅 dv 基名=%q", got)
	}
	if got := rerunCompareOutputBase("batch-x", ""); got != "adj-rerun-batch-x" {
		t.Fatalf("仅 batch 基名=%q", got)
	}

	// 4) 未指定 --out-dir 时多格式必须报错（不得静默丢产物）。
	if _, _, err := runRerunCompare("", []string{
		"--before", before, "--after", after, "--format", "json,csv",
	}); err == nil || !strings.Contains(err.Error(), "未指定 --out-dir") {
		t.Fatalf("无 --out-dir 多格式应报错: %v", err)
	}

	// 5) 缺快照文件 / 坏 JSON 必须非零报错且不落产物。
	missingOut := filepath.Join(dir, "missing-out")
	if _, _, err := runRerunCompare("", []string{
		"--before", filepath.Join(dir, "nope.json"), "--after", after,
		"--out-dir", missingOut, "--format", "json",
	}); err == nil {
		t.Fatal("缺快照文件应报错")
	}
	if _, err := os.Stat(missingOut); !os.IsNotExist(err) {
		t.Fatalf("缺文件失败不应创建输出目录: %v", err)
	}
	badJSON := writeRerunCLISnapshot(t, dir, "bad.json", "{not-json")
	if _, _, err := runRerunCompare("", []string{
		"--before", before, "--after", badJSON,
		"--out-dir", missingOut, "--format", "json",
	}); err == nil {
		t.Fatal("坏 JSON 应报错")
	}
	emptyJSON := writeRerunCLISnapshot(t, dir, "empty.json", `{"adj_basis":"x","data_version":"dv","candidates":[]}`)
	if _, _, err := runRerunCompare("", []string{
		"--before", emptyJSON, "--after", after, "--format", "json",
	}); err == nil {
		t.Fatal("空候选快照应报错")
	}

	// 6) 新旧口径/版本相同：报表仍落盘但命令返回阻断错误。
	sameOut := filepath.Join(dir, "same-out")
	_, samePaths, err := runRerunCompare("", []string{
		"--before", before, "--after", before,
		"--out-dir", sameOut, "--format", "json",
	})
	if err == nil || !strings.Contains(err.Error(), "same_basis_unexpected") {
		t.Fatalf("同口径应阻断报错: %v", err)
	}
	if len(samePaths) != 1 {
		t.Fatalf("同口径阻断前报表应已落盘: %v", samePaths)
	}

	// 7) --db 只读校验：不存在时绝不创建库文件；非 SQLite 文件报错且不改写。
	roDB := filepath.Join(dir, "ro-check.db")
	if _, _, err := runRerunCompare(roDB, []string{
		"--before", before, "--after", after, "--out-dir", filepath.Join(dir, "ro-out"), "--format", "json",
	}); err != nil {
		t.Fatalf("不存在 --db 不应阻断: %v", err)
	}
	if _, err := os.Stat(roDB); !os.IsNotExist(err) {
		t.Fatalf("--db 不存在时不得创建文件: %v", err)
	}
	bogusDB := writeRerunCLISnapshot(t, dir, "bogus.db", "plain text not sqlite")
	if _, _, err := runRerunCompare(bogusDB, []string{
		"--before", before, "--after", after, "--format", "json",
	}); err == nil {
		t.Fatal("非 SQLite --db 应以只读校验报错")
	}
	got, _ := os.ReadFile(bogusDB)
	if string(got) != "plain text not sqlite" {
		t.Fatal("只读校验不得改写原文件")
	}

	// 8) cmdRerunCompare 在无 --before/--after 时返回错误（非零退出路径）。
	if err := cmdRerunCompare("", []string{"--format", "json"}); err == nil {
		t.Fatal("cmdRerunCompare 缺参数应返回错误")
	}
}
