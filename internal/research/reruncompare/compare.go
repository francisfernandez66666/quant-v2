// Package reruncompare 实现全量重跑前后对比报表（§5.11 / §RERUN-COMPARE）。
//
// 纯只读：只读 JSON 快照或 SQLite 只读连接（mode=ro&query_only），不做任何写库、
// 不调用候选状态/应用规则写口、不迁移/建表。输出 JSON / CSV / Markdown 三种格式
// 共享同一模型与固定列序，schema 固定为 "adj-rerun-compare/v1"。
package reruncompare

import (
	"bytes"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	_ "modernc.org/sqlite"
)

// SchemaVersion 对比报表 JSON schema 版本（固定）。
const SchemaVersion = "adj-rerun-compare/v1"

// ToolVersion 报表生成工具版本（仅信息字段）。
const ToolVersion = "rerun-compare/1"

// Columns CSV/JSON/MD 共享的固定列序（不许随意增删顺序）。
var Columns = []string{
	"candidate_id",
	"kind",
	"status_before",
	"status_after",
	"params_changed",
	"same_basis_unexpected",
	"old_adj_basis",
	"old_data_version",
	"new_adj_basis",
	"new_data_version",
	"new_audit_run_id",
	"old_avg_excess",
	"new_avg_excess",
	"delta",
	"old_gen_excess_raw",
	"old_gen_excess_robust",
	"new_gen_excess_raw",
	"new_gen_excess_robust",
	"new_median_excess",
	"new_trimmed_mean_excess",
	"new_top1_share",
	"new_top3_share",
	"new_bad_adj_stocks",
	"new_skipped_events_bad_adj",
	"new_unverified_rows",
	"new_blocked_picks",
	"new_blocked_limit_up",
	"new_blocked_suspended",
	"new_missing_limit_rows",
	"new_capacity_available",
	"old_duration_s",
	"new_duration_s",
	"compared_at",
	"tool_version",
}

// Candidate 单条候选/报告快照。
// 数值字段用指针区分“缺失(null)”与真实 0（缺失绝不填 0）。
type Candidate struct {
	ID           string
	Kind         string
	Status       string
	Reason       string
	Params       any
	Horizon      *int
	AdjBasis     string
	DataVersion  string
	AuditRunID   string
	B4Status     string
	DecisionSrc  string
	ManualDecide string

	AvgExcess       *float64
	GenExcessRaw    *float64
	GenExcessRobust *float64

	MedianExcess      *float64
	TrimmedMeanExcess *float64
	Top1Share         *float64
	Top3Share         *float64

	BadAdjStocks      *int
	SkippedEventsBad  *int
	UnverifiedRows    *int
	BlockedPicks      *int
	BlockedLimitUp    *int
	BlockedSuspended  *int
	MissingLimitRows  *int
	CapacityAvailable *bool
	DurationS         *float64
}

// Snapshot 一个待比较快照（来自 JSON 文件/目录或 SQLite 只读副本）。
type Snapshot struct {
	AdjBasis    string
	DataVersion string
	AuditRunID  string
	Candidates  []Candidate
	// Candidate 在文件里出现过的原始字段（用于 kind/status 等回退）。
	Order        []string
	rawCandidate Candidate // 单份 ChainReport JSON 解析出的候选回退
}

// Row 对比报表一行（JSON 键与 CSV 列名一致）。
type Row struct {
	CandidateID          string   `json:"candidate_id"`
	Kind                 string   `json:"kind"`
	StatusBefore         string   `json:"status_before"`
	StatusAfter          string   `json:"status_after"`
	ParamsChanged        bool     `json:"params_changed"`
	SameBasisUnexpected  bool     `json:"same_basis_unexpected"`
	OldAdjBasis          string   `json:"old_adj_basis"`
	OldDataVersion       string   `json:"old_data_version"`
	NewAdjBasis          string   `json:"new_adj_basis"`
	NewDataVersion       string   `json:"new_data_version"`
	NewAuditRunID        string   `json:"new_audit_run_id"`
	OldAvgExcess         *float64 `json:"old_avg_excess"`
	NewAvgExcess         *float64 `json:"new_avg_excess"`
	Delta                *float64 `json:"delta"`
	OldGenExcessRaw      *float64 `json:"old_gen_excess_raw"`
	OldGenExcessRobust   *float64 `json:"old_gen_excess_robust"`
	NewGenExcessRaw      *float64 `json:"new_gen_excess_raw"`
	NewGenExcessRobust   *float64 `json:"new_gen_excess_robust"`
	NewMedianExcess      *float64 `json:"new_median_excess"`
	NewTrimmedMeanExcess *float64 `json:"new_trimmed_mean_excess"`
	NewTop1Share         *float64 `json:"new_top1_share"`
	NewTop3Share         *float64 `json:"new_top3_share"`
	NewBadAdjStocks      *int     `json:"new_bad_adj_stocks"`
	NewSkippedEventsBad  *int     `json:"new_skipped_events_bad_adj"`
	NewUnverifiedRows    *int     `json:"new_unverified_rows"`
	NewBlockedPicks      *int     `json:"new_blocked_picks"`
	NewBlockedLimitUp    *int     `json:"new_blocked_limit_up"`
	NewBlockedSuspended  *int     `json:"new_blocked_suspended"`
	NewMissingLimitRows  *int     `json:"new_missing_limit_rows"`
	NewCapacityAvailable *bool    `json:"new_capacity_available"`
	OldDurationS         *float64 `json:"old_duration_s"`
	NewDurationS         *float64 `json:"new_duration_s"`
	ComparedAt           string   `json:"compared_at"`
	ToolVersion          string   `json:"tool_version"`
}

// KindSummary 按 kind 分组摘要。
type KindSummary struct {
	Total         int `json:"total"`
	Positive      int `json:"positive"`
	Negative      int `json:"negative"`
	ZeroOrMissing int `json:"zero_or_missing"`
	QualityFlag   int `json:"quality_flag"`
}

// Summary 汇总计数（只统计，不执行裁决）。
type Summary struct {
	TotalRows                  int                    `json:"total_rows"`
	Positive                   int                    `json:"positive"`
	Negative                   int                    `json:"negative"`
	ZeroOrMissing              int                    `json:"zero_or_missing"`
	QualityFlag                int                    `json:"quality_flag"`
	SameBasisUnexpected        int                    `json:"same_basis_unexpected"`
	ParamsChanged              int                    `json:"params_changed"`
	AutoAdjudicationCandidates int                    `json:"auto_adjudication_candidates"`
	ByKind                     map[string]KindSummary `json:"by_kind"`
	ByStatusTransition         map[string]int         `json:"by_status_transition"`
	Added                      int                    `json:"added"`
	Removed                    int                    `json:"removed"`
}

// Result 报表完整模型（JSON 顶层）。
type Result struct {
	Schema                     string  `json:"schema"`
	ToolVersion                string  `json:"tool_version"`
	ComparedAt                 string  `json:"compared_at"`
	BeforeAdjBasis             string  `json:"before_adj_basis,omitempty"`
	BeforeDataVersion          string  `json:"before_data_version,omitempty"`
	AfterAdjBasis              string  `json:"after_adj_basis,omitempty"`
	AfterDataVersion           string  `json:"after_data_version,omitempty"`
	Rows                       []Row   `json:"rows"`
	Summary                    Summary `json:"summary"`
	AutoAdjudicationCandidates int     `json:"auto_adjudication_candidates"`
}

// Options 对比选项（仅时钟注入，便于确定性输出）。
type Options struct {
	ComparedAt string // 为空时填固定空串？CLI 传入当前 UTC 时间
}

// HasBlockingIssue 同口径重跑（same_basis_unexpected）时阻断对比。
func (r *Result) HasBlockingIssue() bool {
	return r != nil && r.Summary.SameBasisUnexpected > 0
}

// Compare 按 candidate_id 对齐 before/after 并计算逐行/汇总结果。
// 纯函数（除时间戳由 Options 注入），不读写任何外部状态。
func Compare(before, after *Snapshot, opts Options) (*Result, error) {
	if before == nil || after == nil {
		return nil, errors.New("reruncompare: before and after snapshots are required")
	}
	bIdx := map[string]Candidate{}
	var order []string
	seen := map[string]bool{}
	for _, c := range before.Candidates {
		id := strings.TrimSpace(c.ID)
		if id == "" {
			return nil, errors.New("reruncompare: before snapshot has candidate without id")
		}
		if !seen[id] {
			order = append(order, id)
			seen[id] = true
		}
		bIdx[id] = c
	}
	aIdx := map[string]Candidate{}
	for _, c := range after.Candidates {
		id := strings.TrimSpace(c.ID)
		if id == "" {
			return nil, errors.New("reruncompare: after snapshot has candidate without id")
		}
		if !seen[id] {
			order = append(order, id)
			seen[id] = true
		}
		aIdx[id] = c
	}

	// 对比时间缺省不伪造当前时间：由调用方显式传入，保持报表可重现。
	comparedAt := opts.ComparedAt
	if comparedAt == "" {
		comparedAt = ""
	}
	res := &Result{
		Schema:            SchemaVersion,
		ToolVersion:       ToolVersion,
		ComparedAt:        comparedAt,
		BeforeAdjBasis:    before.AdjBasis,
		BeforeDataVersion: before.DataVersion,
		AfterAdjBasis:     after.AdjBasis,
		AfterDataVersion:  after.DataVersion,
		Rows:              make([]Row, 0, len(order)),
		Summary: Summary{
			ByKind:             map[string]KindSummary{},
			ByStatusTransition: map[string]int{},
		},
	}
	for _, id := range order {
		bc, okB := bIdx[id]
		ac, okA := aIdx[id]
		row := Row{
			CandidateID: id,
			ComparedAt:  comparedAt,
			ToolVersion: ToolVersion,
		}
		if okA {
			row.Kind = ac.Kind
		} else if okB {
			row.Kind = bc.Kind
		}
		var oldBasis, oldDV, newBasis, newDV string
		if okB {
			row.StatusBefore = bc.Status
			oldBasis = firstNonEmpty(bc.AdjBasis, before.AdjBasis)
			oldDV = firstNonEmpty(bc.DataVersion, before.DataVersion)
			row.OldAdjBasis = oldBasis
			row.OldDataVersion = oldDV
			row.OldAvgExcess = cloneF(bc.AvgExcess)
			row.OldGenExcessRaw = cloneF(bc.GenExcessRaw)
			row.OldGenExcessRobust = cloneF(bc.GenExcessRobust)
			row.OldDurationS = cloneF(bc.DurationS)
		} else {
			res.Summary.Added++
			row.StatusBefore = ""
		}
		if okA {
			row.StatusAfter = ac.Status
			newBasis = firstNonEmpty(ac.AdjBasis, after.AdjBasis)
			newDV = firstNonEmpty(ac.DataVersion, after.DataVersion)
			row.NewAdjBasis = newBasis
			row.NewDataVersion = newDV
			row.NewAuditRunID = firstNonEmpty(ac.AuditRunID, after.AuditRunID)
			row.NewAvgExcess = cloneF(ac.AvgExcess)
			row.NewGenExcessRaw = cloneF(ac.GenExcessRaw)
			row.NewGenExcessRobust = cloneF(ac.GenExcessRobust)
			row.NewMedianExcess = cloneF(ac.MedianExcess)
			row.NewTrimmedMeanExcess = cloneF(ac.TrimmedMeanExcess)
			row.NewTop1Share = cloneF(ac.Top1Share)
			row.NewTop3Share = cloneF(ac.Top3Share)
			row.NewBadAdjStocks = cloneI(ac.BadAdjStocks)
			row.NewSkippedEventsBad = cloneI(ac.SkippedEventsBad)
			row.NewUnverifiedRows = cloneI(ac.UnverifiedRows)
			row.NewBlockedPicks = cloneI(ac.BlockedPicks)
			row.NewBlockedLimitUp = cloneI(ac.BlockedLimitUp)
			row.NewBlockedSuspended = cloneI(ac.BlockedSuspended)
			row.NewMissingLimitRows = cloneI(ac.MissingLimitRows)
			row.NewCapacityAvailable = cloneB(ac.CapacityAvailable)
			row.NewDurationS = cloneF(ac.DurationS)
		} else {
			res.Summary.Removed++
			row.StatusAfter = ""
		}
		if okB && okA {
			if row.OldAvgExcess != nil && row.NewAvgExcess != nil {
				d := *row.NewAvgExcess - *row.OldAvgExcess
				row.Delta = &d
			}
			if !paramsEqual(bc.Params, ac.Params) {
				row.ParamsChanged = true
			}
			if sameBasis(oldBasis, oldDV, newBasis, newDV) {
				row.SameBasisUnexpected = true
			}
		}
		// 汇总
		res.Summary.TotalRows++
		if row.ParamsChanged {
			res.Summary.ParamsChanged++
		}
		if row.SameBasisUnexpected {
			res.Summary.SameBasisUnexpected++
		}
		key := row.StatusBefore + "->" + row.StatusAfter
		res.Summary.ByStatusTransition[key]++
		ks := res.Summary.ByKind[row.Kind]
		ks.Total++
		qualityFlag := row.ParamsChanged || row.SameBasisUnexpected
		if okA {
			if row.NewBadAdjStocks != nil && *row.NewBadAdjStocks > 0 {
				qualityFlag = true
			}
			if row.NewUnverifiedRows != nil && *row.NewUnverifiedRows > 0 {
				qualityFlag = true
			}
			if row.NewSkippedEventsBad != nil && *row.NewSkippedEventsBad > 0 {
				qualityFlag = true
			}
			if ac.B4Status != "" && ac.B4Status != "ok" {
				qualityFlag = true
			}
		} else {
			qualityFlag = true
		}
		if qualityFlag {
			ks.QualityFlag++
			res.Summary.QualityFlag++
		}
		// positive/negative 只按新主指标判定；缺失不计入正负。
		if okA && row.NewAvgExcess != nil {
			switch {
			case *row.NewAvgExcess > 0:
				ks.Positive++
				res.Summary.Positive++
			case *row.NewAvgExcess < 0:
				ks.Negative++
				res.Summary.Negative++
			default:
				ks.ZeroOrMissing++
				res.Summary.ZeroOrMissing++
			}
		} else {
			ks.ZeroOrMissing++
			res.Summary.ZeroOrMissing++
		}
		res.Summary.ByKind[row.Kind] = ks
		if okB && okA && AutoAdjudicationEligible(bc, ac, row) {
			res.Summary.AutoAdjudicationCandidates++
		}
		res.Rows = append(res.Rows, row)
	}
	res.AutoAdjudicationCandidates = res.Summary.AutoAdjudicationCandidates
	return res, nil
}

// AutoAdjudicationEligible 判断 after 候选是否满足自动裁决资格（仅计数，不执行）。
// 必须：新旧口径不同、params 未变、b4_status=ok、质量计数为 0、非人工锁定、
// 有主指标。符号裁决由 §5.17 执行。
func AutoAdjudicationEligible(before, after Candidate, row Row) bool {
	if row.SameBasisUnexpected || row.ParamsChanged {
		return false
	}
	if after.B4Status != "ok" {
		return false
	}
	if after.DecisionSrc == "manual" || after.ManualDecide != "" ||
		before.DecisionSrc == "manual" || before.ManualDecide != "" {
		return false
	}
	if after.BadAdjStocks == nil || *after.BadAdjStocks != 0 {
		return false
	}
	if after.SkippedEventsBad != nil && *after.SkippedEventsBad != 0 {
		return false
	}
	if after.UnverifiedRows != nil && *after.UnverifiedRows != 0 {
		return false
	}
	if after.AvgExcess == nil {
		return false
	}
	if after.Status != "proposed" && after.Status != "pending" {
		return false
	}
	return true
}

// sameBasis 判断新旧是否属于“同口径重跑”（both basis+data_version 相同）。
func sameBasis(oldBasis, oldDV, newBasis, newDV string) bool {
	if oldBasis == "" && oldDV == "" && newBasis == "" && newDV == "" {
		return false
	}
	return oldBasis == newBasis && oldDV == newDV
}

// paramsEqual 规范化 params（递归排序键、数字统一格式）后比较。
func paramsEqual(a, b any) bool {
	ca, oka := canonicalJSON(a)
	cb, okb := canonicalJSON(b)
	if !oka && !okb {
		return true
	}
	return oka && okb && ca == cb
}

func canonicalJSON(v any) (string, bool) {
	if v == nil {
		return "", false
	}
	switch t := v.(type) {
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return "", false
		}
		var parsed any
		if err := json.Unmarshal([]byte(s), &parsed); err == nil {
			return canonicalJSON(parsed)
		}
		// 非 JSON 字符串按原样规范
		return s, true
	case json.RawMessage:
		if len(bytes.TrimSpace(t)) == 0 {
			return "", false
		}
		var parsed any
		if err := json.Unmarshal(t, &parsed); err != nil {
			return strings.TrimSpace(string(t)), true
		}
		return canonicalJSON(parsed)
	case []byte:
		return canonicalJSON(string(t))
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var sb strings.Builder
		sb.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				sb.WriteByte(',')
			}
			kb, _ := json.Marshal(k)
			sb.Write(kb)
			sb.WriteByte(':')
			val, ok := canonicalJSON(t[k])
			if !ok {
				sb.WriteString("null")
			} else {
				sb.WriteString(val)
			}
		}
		sb.WriteByte('}')
		return sb.String(), true
	case []any:
		var sb strings.Builder
		sb.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				sb.WriteByte(',')
			}
			val, ok := canonicalJSON(e)
			if !ok {
				sb.WriteString("null")
			} else {
				sb.WriteString(val)
			}
		}
		sb.WriteByte(']')
		return sb.String(), true
	case float64:
		return strconv.FormatFloat(t, 'g', -1, 64), true
	case float32:
		return strconv.FormatFloat(float64(t), 'g', -1, 32), true
	case int:
		return strconv.Itoa(t), true
	case int64:
		return strconv.FormatInt(t, 10), true
	case json.Number:
		f, err := t.Float64()
		if err == nil {
			return strconv.FormatFloat(f, 'g', -1, 64), true
		}
		return t.String(), true
	case bool:
		if t {
			return "true", true
		}
		return "false", true
	default:
		// 结构体或其它类型：marshal 再走一遍规范化
		raw, err := json.Marshal(t)
		if err != nil {
			return fmt.Sprintf("%v", t), true
		}
		var parsed any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return string(raw), true
		}
		return canonicalJSON(parsed)
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func cloneF(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneI(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneB(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// ── JSON 渲染 ──────────────────────────────────────────────────────────────

// RenderJSON 输出缩进 JSON（schema 版本固定 adj-rerun-compare/v1）。
func RenderJSON(res *Result) ([]byte, error) {
	if res == nil {
		return nil, errors.New("reruncompare: nil result")
	}
	if res.Schema == "" {
		res.Schema = SchemaVersion
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(res); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ── CSV 渲染 ───────────────────────────────────────────────────────────────

// csvValue 返回某列的稳定字符串值（CSV 与 Markdown 共用，保证数值一致）。
func csvValue(row Row, col string) string {
	switch col {
	case "candidate_id":
		return row.CandidateID
	case "kind":
		return row.Kind
	case "status_before":
		return row.StatusBefore
	case "status_after":
		return row.StatusAfter
	case "params_changed":
		return strconv.FormatBool(row.ParamsChanged)
	case "same_basis_unexpected":
		return strconv.FormatBool(row.SameBasisUnexpected)
	case "old_adj_basis":
		return row.OldAdjBasis
	case "old_data_version":
		return row.OldDataVersion
	case "new_adj_basis":
		return row.NewAdjBasis
	case "new_data_version":
		return row.NewDataVersion
	case "new_audit_run_id":
		return row.NewAuditRunID
	case "old_avg_excess":
		return fmtF(row.OldAvgExcess)
	case "new_avg_excess":
		return fmtF(row.NewAvgExcess)
	case "delta":
		return fmtF(row.Delta)
	case "old_gen_excess_raw":
		return fmtF(row.OldGenExcessRaw)
	case "old_gen_excess_robust":
		return fmtF(row.OldGenExcessRobust)
	case "new_gen_excess_raw":
		return fmtF(row.NewGenExcessRaw)
	case "new_gen_excess_robust":
		return fmtF(row.NewGenExcessRobust)
	case "new_median_excess":
		return fmtF(row.NewMedianExcess)
	case "new_trimmed_mean_excess":
		return fmtF(row.NewTrimmedMeanExcess)
	case "new_top1_share":
		return fmtF(row.NewTop1Share)
	case "new_top3_share":
		return fmtF(row.NewTop3Share)
	case "new_bad_adj_stocks":
		return fmtI(row.NewBadAdjStocks)
	case "new_skipped_events_bad_adj":
		return fmtI(row.NewSkippedEventsBad)
	case "new_unverified_rows":
		return fmtI(row.NewUnverifiedRows)
	case "new_blocked_picks":
		return fmtI(row.NewBlockedPicks)
	case "new_blocked_limit_up":
		return fmtI(row.NewBlockedLimitUp)
	case "new_blocked_suspended":
		return fmtI(row.NewBlockedSuspended)
	case "new_missing_limit_rows":
		return fmtI(row.NewMissingLimitRows)
	case "new_capacity_available":
		return fmtB(row.NewCapacityAvailable)
	case "old_duration_s":
		return fmtF(row.OldDurationS)
	case "new_duration_s":
		return fmtF(row.NewDurationS)
	case "compared_at":
		return row.ComparedAt
	case "tool_version":
		return row.ToolVersion
	}
	return ""
}

func fmtF(p *float64) string {
	if p == nil {
		return ""
	}
	return strconv.FormatFloat(*p, 'g', -1, 64)
}

func fmtI(p *int) string {
	if p == nil {
		return ""
	}
	return strconv.Itoa(*p)
}

func fmtB(p *bool) string {
	if p == nil {
		return ""
	}
	return strconv.FormatBool(*p)
}

// WriteCSV 用 encoding/csv 固定列序写 CSV。
func WriteCSV(w io.Writer, res *Result) error {
	if res == nil {
		return errors.New("reruncompare: nil result")
	}
	cw := csv.NewWriter(w)
	if err := cw.Write(Columns); err != nil {
		return err
	}
	for _, row := range res.Rows {
		rec := make([]string, len(Columns))
		for i, col := range Columns {
			rec[i] = csvValue(row, col)
		}
		if err := cw.Write(rec); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// RenderCSV 返回 CSV 字节。
func RenderCSV(res *Result) ([]byte, error) {
	var buf bytes.Buffer
	if err := WriteCSV(&buf, res); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// RenderMarkdown 由同一模型渲染 Markdown 表（列序与 CSV 一致）。
func RenderMarkdown(res *Result) string {
	var sb strings.Builder
	sb.WriteString("# Adj Rerun Compare (" + SchemaVersion + ")\n\n")
	if res != nil {
		sb.WriteString(fmt.Sprintf("- compared_at: %s\n- tool_version: %s\n", res.ComparedAt, res.ToolVersion))
		sb.WriteString(fmt.Sprintf("- same_basis_unexpected: %d\n- params_changed: %d\n- auto_adjudication_candidates: %d\n\n",
			res.Summary.SameBasisUnexpected, res.Summary.ParamsChanged, res.AutoAdjudicationCandidates))
	}
	sb.WriteString("| " + strings.Join(Columns, " | ") + " |\n")
	sb.WriteString("|")
	for range Columns {
		sb.WriteString(" --- |")
	}
	sb.WriteString("\n")
	if res != nil {
		for _, row := range res.Rows {
			sb.WriteString("|")
			for _, col := range Columns {
				v := strings.ReplaceAll(csvValue(row, col), "|", "\\|")
				v = strings.ReplaceAll(v, "\n", " ")
				sb.WriteString(" " + v + " |")
			}
			sb.WriteString("\n")
		}
	}
	return sb.String()
}

// ── 快照加载（JSON / 只读 SQLite） ─────────────────────────────────────────

// LoadSnapshot 读取快照路径：SQLite 文件（魔数检测）走只读连接；JSON 文件/目录走 JSON。
func LoadSnapshot(path string) (*Snapshot, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("reruncompare: snapshot path is empty")
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("reruncompare: snapshot %s: %w", path, err)
	}
	if st.IsDir() {
		return loadSnapshotDir(path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	head := make([]byte, 16)
	n, _ := f.Read(head)
	_ = f.Close()
	if n >= 16 && string(head[:16]) == "SQLite format 3\x00" {
		return loadSnapshotSQLite(path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	snap, err := ParseSnapshotJSON(raw)
	if err != nil {
		return nil, fmt.Errorf("reruncompare: parse %s: %w", path, err)
	}
	if len(snap.Candidates) == 0 {
		return nil, fmt.Errorf("reruncompare: snapshot %s has no candidates", path)
	}
	return snap, nil
}

// loadSnapshotDir 读取目录内候选导出 JSON（合并 candidate 数组）。
func loadSnapshotDir(dir string) (*Snapshot, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	merged := &Snapshot{}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		snap, err := ParseSnapshotJSON(raw)
		if err != nil {
			return nil, fmt.Errorf("reruncompare: parse %s: %w", e.Name(), err)
		}
		if merged.AdjBasis == "" {
			merged.AdjBasis = snap.AdjBasis
		}
		if merged.DataVersion == "" {
			merged.DataVersion = snap.DataVersion
		}
		if merged.AuditRunID == "" {
			merged.AuditRunID = snap.AuditRunID
		}
		if len(snap.Candidates) == 0 {
			// 单份 ChainReport JSON：用文件名作候选 ID
			stem := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
			c := snap.singleCandidate(stem)
			if c.ID == "" {
				c.ID = stem
			}
			snap.Candidates = []Candidate{c}
		}
		merged.Candidates = append(merged.Candidates, snap.Candidates...)
	}
	if len(merged.Candidates) == 0 {
		return nil, fmt.Errorf("reruncompare: directory %s has no candidate JSON", dir)
	}
	return merged, nil
}

// singleCandidate 把顶层 ChainReport JSON 转为一条候选。
func (s *Snapshot) singleCandidate(fallbackID string) Candidate {
	if len(s.Candidates) == 1 {
		c := s.Candidates[0]
		if c.ID == "" {
			c.ID = fallbackID
		}
		return c
	}
	return s.rawCandidate
}

// ParseSnapshotJSON 解析候选导出 JSON 或 ChainReport JSON。
// 支持：顶层数组；{candidates:[...]}；{items:[...]}；{rows:[...]}；单对象 ChainReport。
func ParseSnapshotJSON(raw []byte) (*Snapshot, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, errors.New("empty json")
	}
	snap := &Snapshot{}
	var top any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&top); err != nil {
		return nil, err
	}
	switch t := top.(type) {
	case []any:
		for _, e := range t {
			m, ok := e.(map[string]any)
			if !ok {
				continue
			}
			c, err := parseCandidate(m, snap)
			if err != nil {
				return nil, err
			}
			snap.Candidates = append(snap.Candidates, c)
		}
	case map[string]any:
		snap.AdjBasis = strField(t, "adj_basis", "before_adj_basis", "after_adj_basis")
		snap.DataVersion = strField(t, "data_version", "b4_data_version", "adj_data_version")
		snap.AuditRunID = strField(t, "audit_run_id", "b4_audit_run_id", "adj_audit_run_id")
		var arr []any
		for _, k := range []string{"candidates", "items", "rows", "results"} {
			if v, ok := t[k].([]any); ok {
				arr = v
				break
			}
		}
		if arr != nil {
			for _, e := range arr {
				m, ok := e.(map[string]any)
				if !ok {
					continue
				}
				c, err := parseCandidate(m, snap)
				if err != nil {
					return nil, err
				}
				snap.Candidates = append(snap.Candidates, c)
			}
		} else if looksLikeCandidate(t) {
			c, err := parseCandidate(t, snap)
			if err != nil {
				return nil, err
			}
			snap.Candidates = append(snap.Candidates, c)
			snap.rawCandidate = c
		}
	default:
		return nil, errors.New("unsupported json top-level type")
	}
	return snap, nil
}

func looksLikeCandidate(m map[string]any) bool {
	for _, k := range []string{"avg_excess", "candidate_id", "id", "status", "b4_status", "kind"} {
		if _, ok := m[k]; ok {
			return true
		}
	}
	return false
}

// parseCandidate 宽松解析候选 JSON（兼容候选级与快照级新旧字段别名，缺失保持零值）。
func parseCandidate(m map[string]any, snap *Snapshot) (Candidate, error) {
	c := Candidate{
		ID:           strField(m, "candidate_id", "id"),
		Kind:         strField(m, "kind", "candidate_kind", "type"),
		Status:       strField(m, "status", "state"),
		Reason:       strField(m, "reason"),
		AdjBasis:     strField(m, "adj_basis"),
		DataVersion:  strField(m, "b4_data_version", "data_version"),
		AuditRunID:   strField(m, "b4_audit_run_id", "audit_run_id"),
		B4Status:     strField(m, "b4_status"),
		DecisionSrc:  strField(m, "decision_source"),
		ManualDecide: strField(m, "manual_decided_at"),
	}
	if v, ok := m["params"]; ok {
		c.Params = v
	}
	if p := ptrInt(m, "horizon"); p != nil {
		c.Horizon = p
	}
	c.AvgExcess = ptrFloat(m, "avg_excess")
	c.GenExcessRaw = ptrFloat(m, "gen_excess_raw", "raw_avg_excess", "gen_excess")
	c.GenExcessRobust = ptrFloat(m, "gen_excess_robust", "robust_gen_excess")
	c.MedianExcess = ptrFloat(m, "median_excess")
	c.TrimmedMeanExcess = ptrFloat(m, "trimmed_mean_excess", "trimmed_excess")
	c.Top1Share = ptrFloat(m, "top1_share", "top1_contribution")
	c.Top3Share = ptrFloat(m, "top3_share", "top3_contribution")
	c.BadAdjStocks = ptrInt(m, "b4_bad_adj_stocks", "bad_adj_stocks")
	c.SkippedEventsBad = ptrInt(m, "b4_skipped_events_bad_adj", "skipped_events_bad_adj")
	c.UnverifiedRows = ptrInt(m, "b4_unverified_rows", "unverified_rows")
	c.BlockedPicks = ptrInt(m, "blocked_picks", "new_blocked_picks")
	c.BlockedLimitUp = ptrInt(m, "blocked_limit_up", "new_blocked_limit_up")
	c.BlockedSuspended = ptrInt(m, "blocked_suspended", "new_blocked_suspended")
	c.MissingLimitRows = ptrInt(m, "missing_limit_rows", "new_missing_limit_rows")
	c.CapacityAvailable = ptrBool(m, "capacity_available")
	c.DurationS = ptrFloat(m, "duration_s", "b4_duration_s", "duration_seconds")
	// 嵌套 execution_diagnostics / capacity_diagnostics
	if ed, ok := m["execution_diagnostics"].(map[string]any); ok {
		if c.BlockedPicks == nil {
			c.BlockedPicks = ptrInt(ed, "blocked_picks")
		}
		if c.MissingLimitRows == nil {
			c.MissingLimitRows = ptrInt(ed, "missing_limit_rows")
		}
		if bb, ok := ed["blocked_by"].(map[string]any); ok {
			if c.BlockedLimitUp == nil {
				c.BlockedLimitUp = ptrInt(bb, "limit_up_blocked")
			}
			if c.BlockedSuspended == nil {
				c.BlockedSuspended = ptrInt(bb, "suspended")
			}
		}
	}
	if cd, ok := m["capacity_diagnostics"].(map[string]any); ok {
		if c.CapacityAvailable == nil {
			c.CapacityAvailable = ptrBool(cd, "available")
		}
	}
	// 放宽：若候选自身缺口径/版本，取报告里常见键或快照顶层
	if c.AdjBasis == "" {
		c.AdjBasis = snap.AdjBasis
	}
	if c.DataVersion == "" {
		c.DataVersion = snap.DataVersion
	}
	if c.AuditRunID == "" {
		c.AuditRunID = snap.AuditRunID
	}
	return c, nil
}

// strField 按优先级取首个非空字符串字段（用于新旧快照字段名兼容）。
func strField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			switch t := v.(type) {
			case string:
				if strings.TrimSpace(t) != "" {
					return t
				}
			case json.Number:
				return t.String()
			case float64:
				return strconv.FormatFloat(t, 'g', -1, 64)
			}
		}
	}
	return ""
}

// numField 按优先级取首个数值字段（兼容 float/int/字符串数字）；布尔无效。
func numField(m map[string]any, keys ...string) (float64, bool) {
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch t := v.(type) {
		case json.Number:
			f, err := t.Float64()
			if err == nil {
				return f, true
			}
		case float64:
			return t, true
		case float32:
			return float64(t), true
		case int:
			return float64(t), true
		case int64:
			return float64(t), true
		case string:
			s := strings.TrimSpace(t)
			if s == "" || s == "null" || s == "NA" {
				continue
			}
			f, err := strconv.ParseFloat(s, 64)
			if err == nil {
				return f, true
			}
		}
	}
	return 0, false
}

func ptrFloat(m map[string]any, keys ...string) *float64 {
	if f, ok := numField(m, keys...); ok {
		return &f
	}
	return nil
}

func ptrInt(m map[string]any, keys ...string) *int {
	if f, ok := numField(m, keys...); ok {
		i := int(f)
		return &i
	}
	return nil
}

// ptrBool 按优先级取首个布尔字段并返回指针（区分缺失与显式 false）。
func ptrBool(m map[string]any, keys ...string) *bool {
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch t := v.(type) {
		case bool:
			return &t
		case string:
			s := strings.ToLower(strings.TrimSpace(t))
			if s == "true" || s == "1" || s == "yes" {
				b := true
				return &b
			}
			if s == "false" || s == "0" || s == "no" {
				b := false
				return &b
			}
		case float64:
			b := t != 0
			return &b
		case json.Number:
			f, err := t.Float64()
			if err == nil {
				b := f != 0
				return &b
			}
		}
	}
	return nil
}

// loadSnapshotSQLite 只读打开 SQLite 快照（mode=ro + query_only），读取 research_candidates。
// 绝不建库/迁移；路径不存在直接报错（不创建文件）。
func loadSnapshotSQLite(path string) (*Snapshot, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("reruncompare: sqlite snapshot %s: %w", path, err)
	}
	if st.IsDir() {
		return nil, fmt.Errorf("reruncompare: %s is a directory", path)
	}
	dsn := "file:" + filepath.ToSlash(path) + "?mode=ro&_pragma=query_only(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	// 只读探测：表是否存在（只查 sqlite_master，不建表）
	var name string
	err = db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='research_candidates'`).Scan(&name)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("reruncompare: no research_candidates table in %s", path)
		}
		return nil, err
	}
	colsRows, err := db.Query(`PRAGMA table_info(research_candidates)`)
	if err != nil {
		return nil, err
	}
	cols := map[string]bool{}
	for colsRows.Next() {
		var cid int
		var cname, ctype string
		var notnull int
		var dflt any
		var pk int
		if err := colsRows.Scan(&cid, &cname, &ctype, &notnull, &dflt, &pk); err != nil {
			colsRows.Close()
			return nil, err
		}
		cols[strings.ToLower(cname)] = true
	}
	if err := colsRows.Err(); err != nil {
		colsRows.Close()
		return nil, err
	}
	colsRows.Close()

	// wantStr 列出候选表需读取的字符串列；按实际 schema 中存在的列拼 SELECT，缺列不报错。
	wantStr := []string{"id", "candidate_id", "kind", "status", "reason", "adj_basis",
		"b4_data_version", "data_version", "b4_audit_run_id", "audit_run_id", "b4_status",
		"decision_source", "manual_decided_at"}
	var selectCols []string
	for _, c := range wantStr {
		if cols[c] {
			selectCols = append(selectCols, c)
		}
	}
	numCols := []string{"avg_excess", "horizon", "b4_bad_adj_stocks", "bad_adj_stocks",
		"b4_skipped_events_bad_adj", "skipped_events_bad_adj", "unverified_rows", "b4_unverified_rows",
		"duration_s", "b4_duration_s"}
	for _, c := range numCols {
		if cols[c] {
			selectCols = append(selectCols, c)
		}
	}
	if cols["params"] {
		selectCols = append(selectCols, "params")
	}
	if len(selectCols) == 0 {
		return nil, errors.New("reruncompare: research_candidates has no readable columns")
	}
	q := "SELECT " + strings.Join(selectCols, ",") + " FROM research_candidates"
	rows, err := db.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	snap := &Snapshot{}
	for rows.Next() {
		vals := make([]any, len(selectCols))
		ptrs := make([]any, len(selectCols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		m := map[string]any{}
		for i, c := range selectCols {
			v := vals[i]
			switch t := v.(type) {
			case []byte:
				v = string(t)
			}
			if c == "params" {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					var parsed any
					if err := json.Unmarshal([]byte(s), &parsed); err == nil {
						m[c] = parsed
					} else {
						m[c] = s
					}
				}
				continue
			}
			if v != nil {
				m[c] = v
			}
		}
		c, err := parseCandidate(m, snap)
		if err != nil {
			return nil, err
		}
		if c.ID == "" {
			continue
		}
		snap.Candidates = append(snap.Candidates, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 顶层口径版本：优先 data_versions / ths_adj_audit_runs（只读、缺表忽略）
	if name != "" {
		var v string
		if err := db.QueryRow(`SELECT version FROM data_versions WHERE scope='ths_adj_factor'`).Scan(&v); err == nil {
			snap.DataVersion = v
		}
		var basis string
		if err := db.QueryRow(`SELECT adj_basis FROM research_candidates WHERE adj_basis IS NOT NULL AND adj_basis<>'' LIMIT 1`).Scan(&basis); err == nil {
			snap.AdjBasis = basis
		}
	}
	return snap, nil
}

// snapshotRawCandidate 扩展字段：保存顶层单对象候选。
type snapshotExtra struct{ rawCandidate Candidate }
