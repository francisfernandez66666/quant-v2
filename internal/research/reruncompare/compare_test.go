// compare_test.go §RERUN-COMPARE（2026-12-26）：重跑前后对比报表纯函数测试。
// English: tests for the read-only rerun comparison model and renderers.
package reruncompare

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

const compareBeforeJSON = `{
  "adj_basis": "hfq-forward-fill-2:dv=old:ev=11111111",
  "data_version": "dv-old",
  "candidates": [
    {"candidate_id": "1", "kind": "factor", "status": "applied", "params": {"a": 1, "b": 2},
     "avg_excess": 0.02, "gen_excess_raw": 0.05, "gen_excess_robust": 0.03, "duration_s": 12.5},
    {"candidate_id": "2", "kind": "pattern", "status": "rejected", "params": {"x": 1},
     "avg_excess": -0.01}
  ]
}`

const compareAfterJSON = `{
  "adj_basis": "hfq-forward-fill-2:dv=new:ev=22222222",
  "data_version": "dv-new",
  "audit_run_id": "audit-new-001",
  "candidates": [
    {"candidate_id": "1", "kind": "factor", "status": "proposed", "params": {"b": 2, "a": 1},
     "avg_excess": 0.03, "gen_excess_raw": 0.04, "gen_excess_robust": 0.02,
     "median_excess": 0.025, "trimmed_mean_excess": 0.024, "top1_share": 0.4, "top3_share": 0.6,
     "bad_adj_stocks": 0, "skipped_events_bad_adj": 0, "unverified_rows": 0, "b4_status": "ok",
     "blocked_picks": 2, "missing_limit_rows": 1, "capacity_available": true, "duration_s": 10},
    {"candidate_id": "2", "kind": "pattern", "status": "proposed", "params": {"x": 1, "y": 2},
     "avg_excess": 0.0},
    {"candidate_id": "3", "kind": "weights", "status": "proposed", "avg_excess": null}
  ]
}`

func mustSnap(t *testing.T, raw string) *Snapshot {
	t.Helper()
	s, err := ParseSnapshotJSON([]byte(raw))
	if err != nil {
		t.Fatalf("ParseSnapshotJSON: %v", err)
	}
	return s
}

func mustCompare(t *testing.T) *Result {
	t.Helper()
	b := mustSnap(t, compareBeforeJSON)
	a := mustSnap(t, compareAfterJSON)
	res, err := Compare(b, a, Options{ComparedAt: "2026-12-26T00:00:00Z"})
	if err != nil {
		t.Fatalf("Compare: %v", err)
	}
	return res
}

// TestCompareAlignsByCandidateAndBasis 新旧快照按 candidate_id 对齐：
// 共同行带新旧字段与 delta，缺失字段保持 nil（绝不填 0），新增候选单列。
func TestCompareAlignsByCandidateAndBasis(t *testing.T) {
	res := mustCompare(t)
	if res.Schema != SchemaVersion {
		t.Fatalf("schema=%q", res.Schema)
	}
	if SchemaVersion != "adj-rerun-compare/v1" {
		t.Fatalf("schema 版本常量漂移: %q", SchemaVersion)
	}
	if res.BeforeAdjBasis != "hfq-forward-fill-2:dv=old:ev=11111111" || res.AfterDataVersion != "dv-new" {
		t.Fatalf("口径头不符: %+v", res)
	}
	if len(res.Rows) != 3 {
		t.Fatalf("rows=%d 期望 3", len(res.Rows))
	}
	byID := map[string]Row{}
	for _, r := range res.Rows {
		byID[r.CandidateID] = r
	}
	r1 := byID["1"]
	if r1.Kind != "factor" || r1.StatusBefore != "applied" || r1.StatusAfter != "proposed" {
		t.Fatalf("row1 身份字段不符: %+v", r1)
	}
	if r1.OldAvgExcess == nil || *r1.OldAvgExcess != 0.02 || r1.NewAvgExcess == nil || *r1.NewAvgExcess != 0.03 {
		t.Fatalf("row1 新旧超额不符: %+v", r1)
	}
	if r1.Delta == nil || *r1.Delta < 0.009999 || *r1.Delta > 0.010001 {
		t.Fatalf("row1 delta=%v 期望 0.01", r1.Delta)
	}
	if r1.NewAuditRunID != "audit-new-001" || r1.NewBadAdjStocks == nil || *r1.NewBadAdjStocks != 0 {
		t.Fatalf("row1 审计/质量字段不符: %+v", r1)
	}
	if r1.NewBlockedPicks == nil || *r1.NewBlockedPicks != 2 || r1.NewMissingLimitRows == nil || *r1.NewMissingLimitRows != 1 {
		t.Fatalf("row1 成交诊断列不符: %+v", r1)
	}
	if r1.NewCapacityAvailable == nil || !*r1.NewCapacityAvailable {
		t.Fatalf("row1 capacity_available 不符: %+v", r1)
	}
	if r1.ParamsChanged || r1.SameBasisUnexpected {
		t.Fatalf("row1 参数键序重排不应判 changed、口径不同不应判 same: %+v", r1)
	}
	r2 := byID["2"]
	if !r2.ParamsChanged {
		t.Fatalf("row2 参数变化应标 params_changed: %+v", r2)
	}
	if r2.NewMedianExcess != nil || r2.NewTop1Share != nil {
		t.Fatalf("row2 缺失诊断字段必须保持 nil: %+v", r2)
	}
	r3 := byID["3"]
	if r3.StatusBefore != "" || r3.OldAvgExcess != nil || r3.Delta != nil {
		t.Fatalf("新增候选旧侧字段应为空/nil: %+v", r3)
	}
	if r3.StatusAfter != "proposed" || r3.NewAvgExcess != nil {
		t.Fatalf("新增候选新侧字段不符: %+v", r3)
	}
	if res.Summary.Added != 1 || res.Summary.Removed != 0 {
		t.Fatalf("added/removed 不符: %+v", res.Summary)
	}
}

// TestCompareFlagsSameBasis 新旧同 adj_basis + data_version → same_basis_unexpected 阻断。
func TestCompareFlagsSameBasis(t *testing.T) {
	raw := `{"adj_basis":"b1","data_version":"dv1","candidates":[{"candidate_id":"1","kind":"factor","status":"proposed","avg_excess":0.01}]}`
	res, err := Compare(mustSnap(t, raw), mustSnap(t, raw), Options{ComparedAt: "t"})
	if err != nil {
		t.Fatalf("Compare: %v", err)
	}
	if res.Summary.SameBasisUnexpected != 1 || !res.Rows[0].SameBasisUnexpected {
		t.Fatalf("同口径应标 same_basis_unexpected: %+v", res.Rows[0])
	}
	if !res.HasBlockingIssue() {
		t.Fatal("同口径应触发阻断标记")
	}
	// 双空口径不算“同口径”（两侧都无法判定）。
	empty := `{"candidates":[{"candidate_id":"1","kind":"factor","status":"proposed"}]}`
	res2, err := Compare(mustSnap(t, empty), mustSnap(t, empty), Options{})
	if err != nil {
		t.Fatalf("Compare empty: %v", err)
	}
	if res2.Rows[0].SameBasisUnexpected || res2.HasBlockingIssue() {
		t.Fatalf("双空口径不应判同口径: %+v", res2.Rows[0])
	}
}

// TestCompareParamsChanged 参数规范化后比较：键序/空白变化不算变，语义变化必须标红。
func TestCompareParamsChanged(t *testing.T) {
	b := mustSnap(t, `{"adj_basis":"a","data_version":"d1","candidates":[{"candidate_id":"1","kind":"factor","status":"proposed","params":"{\"a\":1,\"b\":[2,3]}"}]}`)
	a := mustSnap(t, `{"adj_basis":"b","data_version":"d2","candidates":[{"candidate_id":"1","kind":"factor","status":"proposed","params":{"b":[2,3],"a":1}}]}`)
	res, err := Compare(b, a, Options{ComparedAt: "t"})
	if err != nil {
		t.Fatalf("Compare: %v", err)
	}
	if res.Rows[0].ParamsChanged {
		t.Fatalf("规范化后等价参数被误判 changed: %+v", res.Rows[0])
	}
	a2 := mustSnap(t, `{"adj_basis":"b","data_version":"d2","candidates":[{"candidate_id":"1","kind":"factor","status":"proposed","params":{"a":2,"b":[2,3]}}]}`)
	res2, err := Compare(b, a2, Options{ComparedAt: "t"})
	if err != nil {
		t.Fatalf("Compare changed: %v", err)
	}
	if !res2.Rows[0].ParamsChanged || res2.Summary.ParamsChanged != 1 {
		t.Fatalf("参数变化未标记: %+v", res2.Rows[0])
	}
}

// TestCompareFormatsParity JSON/CSV/Markdown 三格式来自同一模型：行数、列序、数值一致。
func TestCompareFormatsParity(t *testing.T) {
	res := mustCompare(t)
	jbytes, err := RenderJSON(res)
	if err != nil {
		t.Fatalf("RenderJSON: %v", err)
	}
	var parsed Result
	if err := json.Unmarshal(jbytes, &parsed); err != nil {
		t.Fatalf("JSON 解析失败: %v", err)
	}
	if len(parsed.Rows) != len(res.Rows) {
		t.Fatalf("JSON 行数=%d 模型=%d", len(parsed.Rows), len(res.Rows))
	}
	var buf bytes.Buffer
	if err := WriteCSV(&buf, res); err != nil {
		t.Fatalf("WriteCSV: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != len(res.Rows)+1 {
		t.Fatalf("CSV 行数=%d 期望 %d", len(lines), len(res.Rows)+1)
	}
	if lines[0] != strings.Join(Columns, ",") {
		t.Fatalf("CSV 表头列序不符: %s", lines[0])
	}
	for _, col := range []string{"old_avg_excess", "new_avg_excess", "new_bad_adj_stocks", "same_basis_unexpected", "new_capacity_available"} {
		found := false
		for _, c := range Columns {
			if c == col {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("固定列序缺少列 %s", col)
		}
	}
	// auto_adjudication_candidates 是顶层汇总字段而非逐行 CSV 列。
	var top map[string]any
	if err := json.Unmarshal(jbytes, &top); err != nil {
		t.Fatalf("顶层 JSON 解析失败: %v", err)
	}
	if _, ok := top["auto_adjudication_candidates"]; !ok {
		t.Fatal("顶层 JSON 缺少 auto_adjudication_candidates")
	}
	if _, ok := top["rows"].([]any); !ok {
		t.Fatal("顶层 JSON 缺少 rows 数组")
	}
	// 第一行（candidate 1）关键数值必须与模型一致。
	row1 := lines[1]
	for _, want := range []string{"0.02", "0.03", "0.4", "0.6", "2", "1", "true", "audit-new-001"} {
		if !strings.Contains(row1, want) {
			t.Fatalf("CSV 行1 缺值 %q: %s", want, row1)
		}
	}
	// 缺失字段在 CSV 里是空串而不是 0：row2 的 new_top1_share 列为空。
	row2 := lines[2]
	cols := strings.Split(lines[0], ",")
	vals := strings.Split(row2, ",")
	for i, c := range cols {
		if c == "new_top1_share" && vals[i] != "" {
			t.Fatalf("缺失诊断列应输出空串而非 %q", vals[i])
		}
	}
	md := RenderMarkdown(res)
	if !strings.Contains(md, "| "+strings.Join(Columns, " | ")+" |") {
		t.Fatal("Markdown 表头列序与 CSV 不一致")
	}
	if strings.Count(md, "\n|") < len(res.Rows)+2 {
		t.Fatalf("Markdown 数据行数不足: %s", md)
	}
}

// TestCompareSummaryCounts 汇总计数：正/负/零或缺失、质量旗标、自动审批资格候选数。
func TestCompareSummaryCounts(t *testing.T) {
	res := mustCompare(t)
	s := res.Summary
	if s.TotalRows != 3 || s.Positive != 1 || s.Negative != 0 || s.ZeroOrMissing != 2 {
		t.Fatalf("正负/缺失计数不符: %+v", s)
	}
	if s.QualityFlag != 1 {
		t.Fatalf("quality_flag=%d 期望 1（仅参数变化行；新增候选单列不计质量旗标）", s.QualityFlag)
	}
	if s.SameBasisUnexpected != 0 || s.ParamsChanged != 1 {
		t.Fatalf("same_basis/params_changed 不符: %+v", s)
	}
	if s.AutoAdjudicationCandidates != 1 || res.AutoAdjudicationCandidates != 1 {
		t.Fatalf("自动审批资格计数=%d 期望 1", res.AutoAdjudicationCandidates)
	}
	if s.ByKind["factor"].Total != 1 || s.ByKind["pattern"].Total != 1 || s.ByKind["weights"].Total != 1 {
		t.Fatalf("ByKind 分组不符: %+v", s.ByKind)
	}
	if s.ByStatusTransition["applied->proposed"] != 1 || s.ByStatusTransition["rejected->proposed"] != 1 {
		t.Fatalf("状态迁移矩阵不符: %+v", s.ByStatusTransition)
	}
	// 负值候选计入 negative；manual 锁定的候选不具备自动裁决资格。
	b := mustSnap(t, `{"adj_basis":"a","data_version":"d1","candidates":[{"candidate_id":"9","kind":"factor","status":"proposed","avg_excess":0.01,"manual_decided_at":"2026-12-25 10:00:00"}]}`)
	a := mustSnap(t, `{"adj_basis":"b","data_version":"d2","candidates":[{"candidate_id":"9","kind":"factor","status":"proposed","avg_excess":-0.02,"b4_status":"ok","bad_adj_stocks":0,"skipped_events_bad_adj":0,"unverified_rows":0}]}`)
	res2, err := Compare(b, a, Options{ComparedAt: "t"})
	if err != nil {
		t.Fatalf("Compare manual: %v", err)
	}
	if res2.Summary.Negative != 1 || res2.Summary.AutoAdjudicationCandidates != 0 {
		t.Fatalf("负值/人工锁定计数不符: %+v", res2.Summary)
	}
}

// TestCompareReadOnlyDoesNotCreateDB 只读 SQLite 快照不建表/不写库；缺文件不自动创建。
func TestCompareReadOnlyDoesNotCreateDB(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snap.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE research_candidates (
		id TEXT, kind TEXT, status TEXT, avg_excess REAL, adj_basis TEXT, b4_data_version TEXT,
		b4_audit_run_id TEXT, b4_status TEXT, params TEXT)`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO research_candidates VALUES ('1','factor','proposed',0.02,'b1','dv1','audit1','ok','{"a":1}')`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	stBefore, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	snap, err := LoadSnapshot(path)
	if err != nil {
		t.Fatalf("LoadSnapshot sqlite: %v", err)
	}
	if len(snap.Candidates) != 1 || snap.Candidates[0].ID != "1" || snap.Candidates[0].AvgExcess == nil || *snap.Candidates[0].AvgExcess != 0.02 {
		t.Fatalf("SQLite 快照读取不符: %+v", snap.Candidates)
	}
	afterSnap := &Snapshot{
		AdjBasis: "b2", DataVersion: "dv2", AuditRunID: "audit2",
		Candidates: []Candidate{{ID: "1", Kind: "factor", Status: "proposed", AvgExcess: ptrF(0.03)}},
	}
	res, err := Compare(snap, afterSnap, Options{ComparedAt: "2026-12-26T00:00:00Z"})
	if err != nil {
		t.Fatalf("Compare: %v", err)
	}
	if len(res.Rows) != 1 || res.Rows[0].NewAvgExcess == nil {
		t.Fatalf("SQLite 对比失败: %+v", res.Rows)
	}
	// 文件 mtime 不变（只读打开），且没有创建额外表。
	stAfter, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat after: %v", err)
	}
	if !stAfter.ModTime().Equal(stBefore.ModTime()) {
		t.Fatalf("只读对比改写了 DB mtime: %v → %v", stBefore.ModTime(), stAfter.ModTime())
	}
	time.Sleep(10 * time.Millisecond)
	chk, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro&_pragma=query_only(1)")
	if err != nil {
		t.Fatalf("reopen ro: %v", err)
	}
	defer chk.Close()
	var tables int
	if err := chk.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table'`).Scan(&tables); err != nil {
		t.Fatalf("count tables: %v", err)
	}
	if tables != 1 {
		t.Fatalf("只读对比创建了额外表: tables=%d", tables)
	}
	// 不存在的路径：LoadSnapshot 必须报错且不创建文件。
	missing := filepath.Join(dir, "missing.db")
	if _, err := LoadSnapshot(missing); err == nil {
		t.Fatal("不存在的快照路径应报错")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("缺失快照不应被创建: %v", err)
	}
}

func ptrF(v float64) *float64 { return &v }
