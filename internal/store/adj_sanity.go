// adj_sanity.go — 同花顺复权因子审计、影子对账、审计留档与只读质量快照（§ADJ-HITHINK）。
//
// 说明：纯函数 CheckThsAdjSeries 位于 ths_adj_math.go；本文件只做 SQL 集合检查、
// 记录审计结果与只读查询。记录审计只写 ths_adj_audit_runs 与 data_versions.detail_json，
// 绝不写生产复权因子表；影子对账只读，不写任何生产复权表。
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"quant-trading-v2/internal/cntime"
)

// AdjSanityTolerance 交叉核对容差下限（2 个百分点比例差）。
const AdjSanityTolerance = 0.02

// ShadowFactorTol 影子因子相对比值变化容差（0.5%）。
const ShadowFactorTol = 0.005

// 隔离清单常量、白名单、规则记录器与 AdjAuditOptions 已拆至 adj_isolation.go。

// ThsAdjIssue 单条复权/审计问题。
type ThsAdjIssue struct {
	TsCode   string  `json:"ts_code"`
	Date     string  `json:"date"`
	PrevDate string  `json:"prev_date,omitempty"`
	Reason   string  `json:"reason"`
	HfqRet   float64 `json:"hfq_ret,omitempty"`
	RawRet   float64 `json:"raw_ret,omitempty"`
	Dev      float64 `json:"dev,omitempty"`
	Detail   string  `json:"detail,omitempty"`
}

// ThsAdjSanityError 读侧/审计 fail-closed 错误（最多保留前 20 条 issue）。
type ThsAdjSanityError struct {
	TsCode string
	Issues []ThsAdjIssue
}

// Error 把首条 issue 与总数拼成可读错误串（nil 接收者安全）。
func (e *ThsAdjSanityError) Error() string {
	if e == nil {
		return "store: ths adj sanity error"
	}
	msg := "store: ths adj sanity error"
	if e.TsCode != "" {
		msg += " " + e.TsCode
	}
	if len(e.Issues) > 0 {
		i := e.Issues[0]
		msg += fmt.Sprintf(": %s %s %s", i.Reason, i.Date, i.Detail)
	}
	if len(e.Issues) > 1 {
		msg += fmt.Sprintf(" (+%d)", len(e.Issues)-1)
	}
	return msg
}

var (
	ErrAdjMissing            = errors.New("store: ths_adj_factor coverage missing")
	ErrAdjSourceNotReady     = errors.New("store: ths price/adj source not ready (primary_source=hithink & ths_factors_ready required)")
	ErrAdjEventsInconsistent = errors.New("store: ths_adj_factor inconsistent with ths_adj_events")
	ErrAdjAuditMissing       = errors.New("store: formal full audit run missing")
)

const adjIssueLimit = 20

func truncateAdjIssues(in []ThsAdjIssue) []ThsAdjIssue {
	if len(in) <= adjIssueLimit {
		return in
	}
	return in[:adjIssueLimit]
}

// ShadowSample 影子对账样本。
type ShadowSample struct {
	TsCode   string `json:"ts_code"`
	Date     string `json:"date"`
	Kind     string `json:"kind"` // ex_date | factor | calendar
	Expected string `json:"expected"`
	Got      string `json:"got"`
	Detail   string `json:"detail,omitempty"`
}

// ShadowOptions 影子对账选项。
type ShadowOptions struct {
	Provider  string // 空 = daily_pre_close_calendar；tushare_adj_factor_shadow 走只读影子 hook
	Strict    bool
	FromStage bool
	DataDir   string
}

// AdjAuditReport 审计报告（全量/区间/指定代码）。
type AdjAuditReport struct {
	RunID                    string             `json:"run_id,omitempty"`
	DataVersion              string             `json:"data_version"`
	FromStage                bool               `json:"from_stage,omitempty"`
	Scope                    []string           `json:"scope,omitempty"`
	FromDate                 string             `json:"from_date,omitempty"`
	ToDate                   string             `json:"to_date,omitempty"`
	CheckedRows              int                `json:"checked_rows"`
	CrossCheckedRows         int                `json:"cross_checked_rows"`
	InternalVerifiedRows     int                `json:"internal_verified_rows"`
	MissingRows              int                `json:"missing_rows"`
	BadRows                  int                `json:"bad_rows"`
	UnverifiedRows           int                `json:"unverified_rows"`
	BadCodes                 int                `json:"bad_codes"`
	MaxDevPP                 float64            `json:"max_dev_pp"`
	P95DevPP                 float64            `json:"p95_dev_pp"`
	P50DevPP                 float64            `json:"p50_dev_pp"`
	IsolationPolicy          string             `json:"isolation_policy,omitempty"`
	IsolatedRows             int                `json:"isolated_rows,omitempty"`
	IsolationRules           []AdjIsolationRule `json:"isolation_rules,omitempty"`
	OutOfCoverageCodes       int                `json:"out_of_coverage_codes,omitempty"`
	OutOfCoverageSamples     []string           `json:"out_of_coverage_samples,omitempty"`
	ShadowProvider           string             `json:"shadow_provider,omitempty"`
	ShadowStatus             string             `json:"shadow_status,omitempty"`
	ShadowCheckedRows        int                `json:"shadow_checked_rows"`
	ShadowExDateMismatches   int                `json:"shadow_ex_date_mismatches"`
	ShadowFactorMismatchRows int                `json:"shadow_factor_mismatch_rows"`
	ShadowMaxDevPP           float64            `json:"shadow_max_dev_pp"`
	ShadowIsolatedRows       int                `json:"shadow_isolated_rows,omitempty"`
	ShadowIsolationRules     []AdjIsolationRule `json:"shadow_isolation_rules,omitempty"`
	ShadowSamples            []ShadowSample     `json:"shadow_samples,omitempty"`
	Samples                  []ThsAdjIssue      `json:"samples,omitempty"`
	Verdict                  string             `json:"verdict"`
	// SkippedNonTradingDay 休市日无新数据时置 true（仅 incremental 审计记录留痕）。
	SkippedNonTradingDay bool `json:"skipped_non_trading_day,omitempty"`
	// Dataset §514 §BOX-KLINE-PRIMARY：审计数据集（空/ths=旧路径；qmt=盒端主源）。
	Dataset string `json:"dataset,omitempty"`
}

// AdjAuditTables 审计对象表集合。
type AdjAuditTables struct {
	Daily     string
	Factor    string
	Meta      string
	Events    string
	FromStage bool
}

// FormalAdjAuditTables 正式表集合。
var FormalAdjAuditTables = AdjAuditTables{
	Daily: "ths_daily", Factor: "ths_adj_factor", Meta: "ths_adj_factor_meta", Events: "ths_adj_events",
}

// StageAdjAuditTables stage 影子表集合（--from-stage 预检）。
var StageAdjAuditTables = AdjAuditTables{
	Daily: "ths_daily_stage", Factor: "ths_adj_factor_stage", Meta: "ths_adj_factor_meta_stage",
	Events: "ths_adj_events_stage", FromStage: true,
}

// QmtAdjAuditTables §514 盒端主源审计表集合（列面与 ths 正式表对齐，复用同一审计 SQL）。
var QmtAdjAuditTables = AdjAuditTables{
	Daily: "qmt_daily_bars", Factor: "qmt_adj_factor", Meta: "qmt_adj_factor_meta", Events: "qmt_adj_events",
}

func adjTableSafe(t string) bool {
	switch t {
	case "ths_daily", "ths_daily_stage", "ths_adj_factor", "ths_adj_factor_stage",
		"ths_adj_factor_meta", "ths_adj_factor_meta_stage", "ths_adj_events", "ths_adj_events_stage":
		return true
	// §514：盒端主源四表同样走白名单（审计 SQL 由 t 参数化）。
	case "qmt_daily_bars", "qmt_adj_factor", "qmt_adj_factor_meta", "qmt_adj_events":
		return true
	}
	return false
}

func appendInClause(where *[]string, args *[]any, col string, vals []string) {
	if len(vals) == 0 {
		return
	}
	*where = append(*where, fmt.Sprintf("%s IN (%s)", col, placeholders(len(vals))))
	for _, v := range vals {
		*args = append(*args, v)
	}
}

// AuditThsAdjFactor 审计正式表（等价 AuditThsAdjTables(FormalAdjAuditTables,...)）。
func (d *DB) AuditThsAdjFactor(scope []string, from, to string, tol float64) (AdjAuditReport, error) {
	return d.AuditThsAdjTables(FormalAdjAuditTables, scope, from, to, tol)
}

// AuditThsAdjTables 对给定表集合做覆盖/不变量/跨源交叉核对（默认旧口径：隔离关闭）。
// 纯只读；调用方按需 RecordAuditRun。
func (d *DB) AuditThsAdjTables(t AdjAuditTables, scope []string, from, to string, tol float64) (AdjAuditReport, error) {
	return d.AuditThsAdjTablesWithOptions(t, scope, from, to, tol, AdjAuditOptions{})
}

// AuditThsAdjTablesWithOptions 带显式隔离选项的审计入口（CLI 默认启用 option-a 隔离清单）。
func (d *DB) AuditThsAdjTablesWithOptions(t AdjAuditTables, scope []string, from, to string, tol float64, opts AdjAuditOptions) (AdjAuditReport, error) {
	if tol <= 0 {
		tol = AdjSanityTolerance
	}
	if !adjTableSafe(t.Daily) || !adjTableSafe(t.Factor) || !adjTableSafe(t.Meta) || !adjTableSafe(t.Events) {
		return AdjAuditReport{}, fmt.Errorf("audit ths adj: unsafe table name")
	}
	from = normalizePITDate(from)
	to = normalizePITDate(to)
	scope = normalizeScopeCodes(scope)
	rep := AdjAuditReport{FromStage: t.FromStage, FromDate: from, ToDate: to, Scope: scope, Verdict: "ok"}
	// §514：审计数据集按表集合判定（qmt 四表 → dataset=qmt；否则旧路径逐字不变）。
	if t.Daily == "qmt_daily_bars" || t.Factor == "qmt_adj_factor" {
		rep.Dataset = "qmt"
	}
	var iso *adjIsolationCollector
	if opts.ExplicitIsolation {
		iso = newAdjIsolationCollector()
		rep.IsolationPolicy = strings.TrimSpace(opts.IsolationPolicy)
		if rep.IsolationPolicy == "" {
			rep.IsolationPolicy = AdjIsolationPolicyOptionA
		}
	}

	// 1) 版本口径
	if t.FromStage {
		rows, err := d.db.Query(fmt.Sprintf(`SELECT DISTINCT COALESCE(data_version,'') FROM %s`, t.Meta))
		if err != nil {
			return rep, err
		}
		var versions []string
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				rows.Close()
				return rep, err
			}
			v = strings.TrimSpace(v)
			if v != "" {
				versions = append(versions, v)
			}
		}
		rows.Close()
		if len(versions) == 0 {
			rep.BadCodes++
			rep.Samples = append(rep.Samples, ThsAdjIssue{Reason: "data_version_missing", Detail: "stage meta 无 data_version"})
		} else if len(versions) > 1 {
			rep.BadCodes++
			rep.Samples = append(rep.Samples, ThsAdjIssue{Reason: "data_version_mismatch", Detail: "stage meta 存在多个 data_version: " + strings.Join(versions, ",")})
		} else {
			rep.DataVersion = versions[0]
		}
	} else {
		// §514：版本口径按数据集选 scope（qmt→qmt_adj_factor，ths→ths_adj_factor）。
		verScope := "ths_adj_factor"
		if rep.Dataset == "qmt" {
			verScope = "qmt_adj_factor"
		}
		dv, err := d.ActiveDataVersion(verScope)
		if err != nil {
			rep.BadCodes++
			rep.Samples = append(rep.Samples, ThsAdjIssue{Reason: "data_version_missing", Detail: err.Error()})
		} else {
			rep.DataVersion = dv.Version
		}
	}

	// 2) 覆盖集合 SQL：missing / orphan / bad
	var wDaily, wFactor []string
	var aDaily, aFactor []any
	if from != "" {
		wDaily = append(wDaily, "d.trade_date >= ?")
		aDaily = append(aDaily, from)
		wFactor = append(wFactor, "f.trade_date >= ?")
		aFactor = append(aFactor, from)
	}
	if to != "" {
		wDaily = append(wDaily, "d.trade_date <= ?")
		aDaily = append(aDaily, to)
		wFactor = append(wFactor, "f.trade_date <= ?")
		aFactor = append(aFactor, to)
	}
	appendInClause(&wDaily, &aDaily, "d.ts_code", scope)
	appendInClause(&wFactor, &aFactor, "f.ts_code", scope)
	whereDaily := ""
	if len(wDaily) > 0 {
		whereDaily = " AND " + strings.Join(wDaily, " AND ")
	}
	whereFactor := ""
	if len(wFactor) > 0 {
		whereFactor = " AND " + strings.Join(wFactor, " AND ")
	}
	var n int
	if err := d.db.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s d
		LEFT JOIN %s f ON f.ts_code=d.ts_code AND f.trade_date=d.trade_date
		WHERE f.factor IS NULL%s`, t.Daily, t.Factor, whereDaily), aDaily...).Scan(&n); err != nil {
		return rep, err
	}
	rep.MissingRows = n
	if n > 0 {
		rep.Samples = append(rep.Samples, ThsAdjIssue{Reason: "missing_factor", Detail: fmt.Sprintf("%d rows", n)})
	}
	if err := d.db.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s f
		LEFT JOIN %s d ON d.ts_code=f.ts_code AND d.trade_date=f.trade_date
		WHERE d.ts_code IS NULL%s`, t.Factor, t.Daily, whereFactor), aFactor...).Scan(&n); err != nil {
		return rep, err
	}
	rep.BadRows += n
	if n > 0 {
		rep.Samples = append(rep.Samples, ThsAdjIssue{Reason: "orphan_factor", Detail: fmt.Sprintf("%d rows", n)})
	}
	if err := d.db.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s f
		WHERE (f.factor IS NULL OR f.factor <= 0 OR f.factor != f.factor)%s`, t.Factor, whereFactor), aFactor...).Scan(&n); err != nil {
		return rep, err
	}
	rep.BadRows += n
	if err := d.db.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s`, t.Factor)).Scan(&n); err != nil {
		return rep, err
	}
	rep.CheckedRows = n

	// meta 一致性
	if t.FromStage {
		if err := d.db.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM (SELECT ts_code, data_version FROM %s) m
			LEFT JOIN (SELECT DISTINCT ts_code FROM %s) d ON d.ts_code=m.ts_code
			WHERE d.ts_code IS NULL`, t.Meta, t.Daily)).Scan(&n); err != nil {
			return rep, err
		}
		rep.BadCodes += n
		if rep.DataVersion != "" {
			if err := d.db.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE COALESCE(data_version,'') != ?`, t.Meta), rep.DataVersion).Scan(&n); err != nil {
				return rep, err
			}
			rep.BadCodes += n
		}
		if err := d.db.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s`, t.Meta)).Scan(&n); err != nil {
			return rep, err
		}
		var distinctCodes int
		if err := d.db.QueryRow(fmt.Sprintf(`SELECT COUNT(DISTINCT ts_code) FROM %s`, t.Daily)).Scan(&distinctCodes); err != nil {
			return rep, err
		}
		if n != distinctCodes {
			rep.BadCodes += absInt(distinctCodes - n)
		}
	} else if rep.DataVersion != "" {
		if err := d.db.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE COALESCE(data_version,'') != ?`, t.Meta), rep.DataVersion).Scan(&n); err != nil {
			return rep, err
		}
		if n > 0 {
			rep.BadCodes += n
			rep.Samples = append(rep.Samples, ThsAdjIssue{Reason: "data_version_mismatch", Detail: fmt.Sprintf("%d meta rows != %s", n, rep.DataVersion)})
		}
		if err := d.db.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s d
			LEFT JOIN %s m ON m.ts_code=d.ts_code WHERE m.ts_code IS NULL%s`, t.Daily, t.Meta, whereDaily), aDaily...).Scan(&n); err != nil {
			return rep, err
		}
		if n > 0 {
			rep.BadCodes += n
			rep.Samples = append(rep.Samples, ThsAdjIssue{Reason: "missing_meta", Detail: fmt.Sprintf("%d codes", n)})
		}
	}

	// 2.5) 显式隔离模式下登记 daily 中不在本数据集覆盖集合内的代码（不纳入核对分母）。
	if iso != nil {
		if okDaily, derr := d.tableExists("daily"); derr != nil {
			return rep, derr
		} else if okDaily {
			rows, qerr := d.db.Query(fmt.Sprintf(`SELECT DISTINCT d.ts_code FROM daily d
				LEFT JOIN (SELECT DISTINCT ts_code FROM %s) f ON f.ts_code = d.ts_code
				WHERE f.ts_code IS NULL ORDER BY d.ts_code`, t.Meta))
			if qerr != nil {
				return rep, qerr
			}
			var outCodes []string
			for rows.Next() {
				var c string
				if serr := rows.Scan(&c); serr != nil {
					rows.Close()
					return rep, serr
				}
				outCodes = append(outCodes, c)
			}
			if rerr := rows.Err(); rerr != nil {
				rows.Close()
				return rep, rerr
			}
			rows.Close()
			rep.OutOfCoverageCodes = len(outCodes)
			if len(outCodes) > adjIsolationSampleLimit {
				outCodes = outCodes[:adjIsolationSampleLimit]
			}
			rep.OutOfCoverageSamples = outCodes
		}
	}

	// 3) 内部事件不变量 + 跨源核对
	codes, err := d.adjAuditCodes(t, scope, from, to)
	if err != nil {
		return rep, err
	}
	var devs []float64
	badCodesSeen := map[string]bool{}
	for _, code := range codes {
		dates, closes, factors, err := d.loadAdjSeriesForAudit(t, code)
		if err != nil {
			return rep, err
		}
		events, err := d.loadAdjEventsForAudit(t.Events, code)
		if err != nil {
			return rep, err
		}
		issues := CheckThsAdjSeries(code, dates, closes, factors, events)
		if len(issues) > 0 {
			if !badCodesSeen[code] {
				badCodesSeen[code] = true
				rep.BadCodes++
			}
			for _, is := range issues {
				if is.Date != "" && ((from != "" && is.Date < from) || (to != "" && is.Date > to)) {
					continue
				}
				rep.BadRows++
				if len(rep.Samples) < adjIssueLimit {
					rep.Samples = append(rep.Samples, is)
				}
			}
		}
		// 跨源交叉核对（daily 有同日行）
		idxByDate := map[string]int{}
		for i, dt := range dates {
			idxByDate[dt] = i
		}
		rows, err := d.adjDailyCrossRows(code, from, to)
		if err != nil {
			return rep, err
		}
		for _, cr := range rows {
			i, ok := idxByDate[cr.date]
			if !ok || i == 0 {
				continue
			}
			prev := dates[i-1]
			f0, f1 := factors[i-1], factors[i]
			if cr.source != "" && adjUntrustedDailySource(cr.source) {
				if iso != nil {
					iso.add(AdjIsolationRuleDegradedSource, code, cr.date,
						fmt.Sprintf("source=%s close=%.4f pre_close=%.4f pct_chg=%.4f", cr.source, cr.close, cr.preClose, cr.pctChg),
						strings.TrimSpace(cr.source))
				} else {
					rep.UnverifiedRows++
				}
				continue
			}
			if cr.pctChgValid && math.Abs(cr.pctChg) < 1e-12 && cr.preClose > 0 && cr.close > 0 && math.Abs(cr.close-cr.preClose) > 1e-6 {
				if iso != nil {
					iso.add(AdjIsolationRulePctChgZeroCloseDiff, code, cr.date,
						fmt.Sprintf("pct_chg=0 close=%.4f pre_close=%.4f source=%s", cr.close, cr.preClose, cr.source),
						adjMonthKey(cr.date))
				} else {
					rep.UnverifiedRows++
				}
				continue
			}
			// 假平盘 pre_close（option-a）：pct_chg=0 且 close≈pre_close，但与前收不同、
			// 因子未变且无有效除权事件（旧 daily 不可信 pre_close），显式隔离而非误判 bad。
			if iso != nil && cr.pctChgValid && math.Abs(cr.pctChg) < 1e-12 &&
				cr.preClose > 0 && cr.close > 0 && math.Abs(cr.close-cr.preClose) <= 1e-6 &&
				closes[prev] > 0 && math.Abs(cr.preClose-closes[prev]) > 1e-6 &&
				f0 > 0 && f1 > 0 && math.Abs(f1/f0-1) <= 1e-9 &&
				!thsAdjHasEffectiveEvent(events, prev, cr.date) {
				iso.add(AdjIsolationRuleFakeFlatPreClose, code, cr.date,
					fmt.Sprintf("pct_chg=0 close=%.4f pre_close=%.4f prev_close=%.4f factor_ratio=%.6f",
						cr.close, cr.preClose, closes[prev], f1/f0),
					adjMonthKey(cr.date))
				continue
			}
			// 北交所 920xxx.BJ 除权日 daily.pre_close 未按除权参考价调整（等于前收、
			// pct_chg 为原始涨跌），不适用 hfq 总收益跨源核对；显式隔离并留分布/样本。
			if iso != nil && strings.HasSuffix(code, ".BJ") &&
				cr.preClose > 0 && cr.close > 0 && closes[prev] > 0 &&
				math.Abs(cr.preClose-closes[prev]) <= 1e-6 &&
				f0 > 0 && f1 > 0 && math.Abs(f1/f0-1) > 1e-6 &&
				thsAdjHasEffectiveEvent(events, prev, cr.date) {
				iso.add(AdjIsolationRuleBseUnadjustedPreClose, code, cr.date,
					fmt.Sprintf("close=%.4f pre_close=%.4f prev_close=%.4f pct_chg=%.4f factor_ratio=%.6f source=%s",
						cr.close, cr.preClose, closes[prev], cr.pctChg, f1/f0, cr.source),
					adjMonthKey(cr.date))
				continue
			}
			// 旧 daily 陈旧行：无事件/因子未变/pct_chg=0 且 pre_close 等于 stage 前收，
			// 但 daily.close 与 stage 当日收盘偏离 > 0.02；该行不参与跨源核对。
			if iso != nil && cr.pctChgValid && math.Abs(cr.pctChg) < 1e-12 &&
				cr.preClose > 0 && cr.close > 0 && closes[prev] > 0 && closes[dates[i]] > 0 &&
				math.Abs(cr.preClose-closes[prev]) <= 1e-6 &&
				math.Abs(cr.close-closes[dates[i]]) > 0.02 &&
				f0 > 0 && f1 > 0 && math.Abs(f1/f0-1) <= 1e-9 &&
				!thsAdjHasEffectiveEvent(events, prev, cr.date) {
				iso.add(AdjIsolationRuleStaleDailyClose, code, cr.date,
					fmt.Sprintf("close=%.4f stage_close=%.4f pre_close=%.4f prev_close=%.4f pct_chg=%.4f factor_ratio=%.6f source=%s",
						cr.close, closes[dates[i]], cr.preClose, closes[prev], cr.pctChg, f1/f0, cr.source),
					adjMonthKey(cr.date))
				continue
			}
			rawRet := 0.0
			if cr.pctChgValid {
				rawRet = cr.pctChg / 100.0
			} else if cr.preClose > 0 && cr.close > 0 {
				rawRet = cr.close/cr.preClose - 1
			} else {
				if iso != nil {
					iso.add(AdjIsolationRuleInvalidPrice, code, cr.date,
						fmt.Sprintf("pct_chg_missing close=%.4f pre_close=%.4f source=%s", cr.close, cr.preClose, cr.source),
						"")
				} else {
					rep.UnverifiedRows++
				}
				continue
			}
			if !(closes[prev] > 0) || !(closes[dates[i]] > 0) || !(f0 > 0) || !(f1 > 0) {
				continue
			}
			hfqRet := (closes[dates[i]]*f1)/(closes[prev]*f0) - 1
			tolEff := tol
			if cr.preClose > 0 {
				if v := 2 * 0.01 / cr.preClose; v > tolEff {
					tolEff = v
				}
			}
			dev := math.Abs(hfqRet - rawRet)
			if iso != nil && dev > tolEff && cr.preClose > 0 && cr.close > 0 &&
				math.Abs(cr.preClose-closes[prev]) > 1e-6 &&
				thsAdjHasEffectiveEvent(events, prev, cr.date) &&
				math.Abs(f1/f0-1) > 1e-6 {
				if note := adjPlanBasisNote(code, cr.date); note != "" {
					iso.add(AdjIsolationRulePlanBasisPreCloseDiff, code, cr.date,
						fmt.Sprintf("exchange_pre_close=%.4f prev_close=%.4f close=%.4f factor_ratio=%.6f hfq=%.4f%% daily=%.4f%% dev=%.4fpp (%s)",
							cr.preClose, closes[prev], cr.close, f1/f0, hfqRet*100, rawRet*100, dev*100, note),
						"")
					continue
				}
			}
			rep.CrossCheckedRows++
			devs = append(devs, dev*100)
			if dev > tolEff {
				rep.BadRows++
				if len(rep.Samples) < adjIssueLimit {
					rep.Samples = append(rep.Samples, ThsAdjIssue{
						TsCode: code, Date: dates[i], PrevDate: prev, Reason: "cross_source_mismatch",
						HfqRet: hfqRet, RawRet: rawRet, Dev: dev,
						Detail: fmt.Sprintf("hfq=%.4f%% pct_chg=%.4f%% factor_ratio=%.6f", hfqRet*100, rawRet*100, f1/f0),
					})
				}
			}
		}
	}
	if iso != nil {
		rep.IsolatedRows = iso.total()
		rep.IsolationRules = iso.list()
	}
	rep.InternalVerifiedRows = rep.CheckedRows - rep.CrossCheckedRows - rep.UnverifiedRows - rep.IsolatedRows
	if rep.InternalVerifiedRows < 0 {
		rep.InternalVerifiedRows = 0
	}
	if len(rep.Samples) > adjIssueLimit {
		rep.Samples = rep.Samples[:adjIssueLimit]
	}
	if len(devs) > 0 {
		sort.Float64s(devs)
		rep.MaxDevPP = devs[len(devs)-1]
		rep.P50DevPP = percentileFloat(devs, 0.50)
		rep.P95DevPP = percentileFloat(devs, 0.95)
	}
	switch {
	case rep.MissingRows > 0 || rep.BadRows > 0 || rep.BadCodes > 0:
		rep.Verdict = "fail"
	case rep.UnverifiedRows > 0:
		rep.Verdict = "warn"
	default:
		rep.Verdict = "ok"
	}
	return rep, nil
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// percentileFloat 在已排序切片上取线性插值分位数（空切片返回 0）。
func percentileFloat(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if p <= 0 {
		return sorted[0]
	}
	if p >= 1 {
		return sorted[len(sorted)-1]
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// normalizeScopeCodes 去重并忽略空白的 scope 代码列表，保持调用方顺序。
func normalizeScopeCodes(scope []string) []string {
	if len(scope) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(scope))
	for _, c := range scope {
		c = strings.TrimSpace(c)
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// adjAuditCodes 按 scope/日期区间从目标表取去重代码清单（含 union 索引表）。
func (d *DB) adjAuditCodes(t AdjAuditTables, scope []string, from, to string) ([]string, error) {
	where := []string{"1=1"}
	var args []any
	if from != "" {
		where = append(where, "trade_date >= ?")
		args = append(args, from)
	}
	if to != "" {
		where = append(where, "trade_date <= ?")
		args = append(args, to)
	}
	appendInClause(&where, &args, "ts_code", scope)
	rows, err := d.db.Query(fmt.Sprintf(`SELECT DISTINCT ts_code FROM %s WHERE %s ORDER BY ts_code`, t.Factor, strings.Join(where, " AND ")), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 && len(scope) > 0 {
		// 允许只存在于 daily/meta 的 scope（用于测试缺行）
		return scope, nil
	}
	return out, nil
}

// AuditSeriesForCode 读取全历史（dates/closes/factors/events），供审计复用。
func (d *DB) loadAdjSeriesForAudit(t AdjAuditTables, tsCode string) ([]string, map[string]float64, []float64, error) {
	rows, err := d.db.Query(fmt.Sprintf(`SELECT trade_date, COALESCE(close,0) FROM %s WHERE ts_code=? ORDER BY trade_date`, t.Daily), tsCode)
	if err != nil {
		return nil, nil, nil, err
	}
	var dates []string
	closes := map[string]float64{}
	for rows.Next() {
		var dt string
		var c float64
		if err := rows.Scan(&dt, &c); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		dates = append(dates, dt)
		closes[dt] = c
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, nil, err
	}
	rows.Close()
	fmap := map[string]float64{}
	fr, err := d.db.Query(fmt.Sprintf(`SELECT trade_date, COALESCE(factor,0) FROM %s WHERE ts_code=? ORDER BY trade_date`, t.Factor), tsCode)
	if err != nil {
		return nil, nil, nil, err
	}
	for fr.Next() {
		var dt string
		var f float64
		if err := fr.Scan(&dt, &f); err != nil {
			fr.Close()
			return nil, nil, nil, err
		}
		fmap[dt] = f
	}
	if err := fr.Err(); err != nil {
		fr.Close()
		return nil, nil, nil, err
	}
	fr.Close()
	factors := make([]float64, len(dates))
	for i, dt := range dates {
		if f, ok := fmap[dt]; ok {
			factors[i] = f
		} else {
			// 缺失用 NaN 让 CheckThsAdjSeries 报 bad_factor/missing
			factors[i] = math.NaN()
		}
	}
	return dates, closes, factors, nil
}

// loadAdjEventsForAudit 读取单票复权事件（空数值按 0）；表不存在由上游保证。
func (d *DB) loadAdjEventsForAudit(table, tsCode string) ([]ThsAdjEvent, error) {
	rows, err := d.db.Query(fmt.Sprintf(`SELECT ts_code, ex_date, COALESCE(dividend,0), COALESCE(bonus_ratio,0),
		COALESCE(allot_ratio,0), COALESCE(allot_price,0) FROM %s WHERE ts_code=? ORDER BY ex_date`, table), tsCode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ThsAdjEvent
	for rows.Next() {
		var ev ThsAdjEvent
		if err := rows.Scan(&ev.TsCode, &ev.ExDate, &ev.Dividend, &ev.BonusRatio, &ev.AllotRatio, &ev.AllotPrice); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

type adjDailyCrossRow struct {
	date        string
	close       float64
	preClose    float64
	pctChg      float64
	pctChgValid bool
	source      string
}

// adjDailyCrossRows 读取 daily 表区间行（ts_code/日期/收盘/前收/涨跌幅），缺表返回 nil。
func (d *DB) adjDailyCrossRows(tsCode, from, to string) ([]adjDailyCrossRow, error) {
	ok, err := d.tableExists("daily")
	if err != nil || !ok {
		return nil, err
	}
	where := []string{"ts_code=?"}
	args := []any{tsCode}
	if from != "" {
		where = append(where, "trade_date>=?")
		args = append(args, from)
	}
	if to != "" {
		where = append(where, "trade_date<=?")
		args = append(args, to)
	}
	rows, err := d.db.Query(`SELECT trade_date, COALESCE(close,0), COALESCE(pre_close,0), pct_chg,
		COALESCE(source,'') FROM daily WHERE `+strings.Join(where, " AND ")+` ORDER BY trade_date`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []adjDailyCrossRow
	for rows.Next() {
		var r adjDailyCrossRow
		var pct sql.NullFloat64
		if err := rows.Scan(&r.date, &r.close, &r.preClose, &pct, &r.source); err != nil {
			return nil, err
		}
		if pct.Valid {
			r.pctChg = pct.Float64
			r.pctChgValid = true
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ShadowFactorLoader 可选只读影子因子加载 hook（由 CLI 注入 internal/data 的只读 loader）。
// 返回 map[ts_code][trade_date]adj_factor；错误/不可用按 unavailable 处理。
var ShadowFactorLoader func(from, to string, scope []string) (map[string]map[string]float64, error)

var shadowLoaderSeq atomic.Int64

// loadShadowStageDaily 读取 t.Daily 覆盖代码到 to 为止的交易日/收盘价（用于影子前收对齐）。
func (d *DB) loadShadowStageDaily(t AdjAuditTables, tsCode, to string) ([]string, map[string]float64, error) {
	q := fmt.Sprintf(`SELECT trade_date, COALESCE(close,0) FROM %s WHERE ts_code=?`, t.Daily)
	args := []any{tsCode}
	if to != "" {
		q += ` AND trade_date <= ?`
		args = append(args, to)
	}
	q += ` ORDER BY trade_date`
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var dates []string
	closes := map[string]float64{}
	for rows.Next() {
		var dt string
		var c float64
		if err := rows.Scan(&dt, &c); err != nil {
			return nil, nil, err
		}
		dates = append(dates, dt)
		closes[dt] = c
	}
	return dates, closes, rows.Err()
}

// loadShadowFactorMap 读取 t.Factor 单票因子（trade_date→factor），用于影子事件/假平盘判定。
func (d *DB) loadShadowFactorMap(t AdjAuditTables, tsCode, to string) (map[string]float64, error) {
	q := fmt.Sprintf(`SELECT trade_date, COALESCE(factor,0) FROM %s WHERE ts_code=?`, t.Factor)
	args := []any{tsCode}
	if to != "" {
		q += ` AND trade_date <= ?`
		args = append(args, to)
	}
	q += ` ORDER BY trade_date`
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]float64{}
	for rows.Next() {
		var dt string
		var f float64
		if err := rows.Scan(&dt, &f); err != nil {
			return nil, err
		}
		out[dt] = f
	}
	return out, rows.Err()
}

// AuditShadow 在主导出报告后做第二供应商/推导影子对账（只读）。
func (d *DB) AuditShadow(rep *AdjAuditReport, scope []string, from, to string, opts ShadowOptions) error {
	if rep == nil {
		return fmt.Errorf("audit shadow: nil report")
	}
	from = normalizePITDate(from)
	to = normalizePITDate(to)
	if to == "" && from != "" {
		to = from
	}
	if from == "" && rep.FromDate != "" {
		from = rep.FromDate
	}
	if to == "" && rep.ToDate != "" {
		to = rep.ToDate
	}
	scope = normalizeScopeCodes(scope)
	if len(scope) == 0 {
		scope = rep.Scope
	}
	t := FormalAdjAuditTables
	if opts.FromStage {
		t = StageAdjAuditTables
	}
	provider := strings.TrimSpace(opts.Provider)
	if provider == "" {
		provider = "daily_pre_close_calendar"
	}
	rep.ShadowProvider = provider
	rep.ShadowSamples = nil
	rep.ShadowCheckedRows = 0
	rep.ShadowExDateMismatches = 0
	rep.ShadowFactorMismatchRows = 0
	rep.ShadowMaxDevPP = 0
	rep.ShadowIsolatedRows = 0
	rep.ShadowIsolationRules = nil

	// 若显式要求 tushare 影子源，则必须以只读 hook 加载；不可用即显式 unavailable。
	if provider == "tushare_adj_factor_shadow" {
		if ShadowFactorLoader == nil {
			rep.ShadowProvider = "tushare_adj_factor_shadow"
			rep.ShadowStatus = "unavailable"
			rep.ShadowSamples = append(rep.ShadowSamples, ShadowSample{
				Kind: "provider", Expected: "available", Got: "unavailable",
				Detail: "只读影子源未配置或凭据缺失（不伪造通过）",
			})
			return nil
		}
		shadow, err := ShadowFactorLoader(from, to, scope)
		if err != nil || len(shadow) == 0 {
			rep.ShadowProvider = "tushare_adj_factor_shadow"
			rep.ShadowStatus = "unavailable"
			detail := "影子源不可用"
			if err != nil {
				detail = err.Error()
			}
			rep.ShadowSamples = append(rep.ShadowSamples, ShadowSample{Kind: "provider", Expected: "available", Got: "unavailable", Detail: detail})
			return nil
		}
		// 相对比值变化日对账（避免累计基点差异）
		codes, err := d.adjAuditCodes(t, scope, from, to)
		if err != nil {
			return err
		}
		for _, code := range codes {
			dates, _, factors, err := d.loadAdjSeriesForAudit(t, code)
			if err != nil {
				return err
			}
			sf := shadow[code]
			if len(sf) == 0 {
				continue
			}
			for i := 1; i < len(dates); i++ {
				d0, d1 := dates[i-1], dates[i]
				if (from != "" && d1 < from) || (to != "" && d1 > to) {
					continue
				}
				s0, ok0 := sf[d0]
				s1, ok1 := sf[d1]
				f0, f1 := factors[i-1], factors[i]
				if !ok0 || !ok1 || !(s0 > 0) || !(s1 > 0) || !(f0 > 0) || !(f1 > 0) {
					continue
				}
				rep.ShadowCheckedRows++
				ourRatio := f1 / f0
				shadowRatio := s1 / s0
				diff := math.Abs(math.Log(shadowRatio) - math.Log(ourRatio))
				devPP := diff * 100
				if devPP > rep.ShadowMaxDevPP {
					rep.ShadowMaxDevPP = devPP
				}
				if math.Abs(shadowRatio/ourRatio-1) > ShadowFactorTol {
					rep.ShadowFactorMismatchRows++
					if len(rep.ShadowSamples) < adjIssueLimit {
						rep.ShadowSamples = append(rep.ShadowSamples, ShadowSample{
							TsCode: code, Date: d1, Kind: "factor",
							Expected: fmt.Sprintf("%.6f", ourRatio), Got: fmt.Sprintf("%.6f", shadowRatio),
							Detail: "七因子相对比值变化超 ShadowFactorTol",
						})
					}
				}
			}
		}
		if rep.ShadowExDateMismatches > 0 || rep.ShadowFactorMismatchRows > 0 {
			rep.ShadowStatus = "mismatch"
		} else {
			rep.ShadowStatus = "ok"
		}
		applyShadowVerdict(rep, opts.Strict)
		return nil
	}

	// 次选始终可用：daily.pre_close 隐含除权日 + trade_cal 日历覆盖。
	// 1) pre_close vs 前一日 close 的隐含除权日：
	//    - 仅在 t.Factor/t.Daily 覆盖的代码范围内对账（池外旧码不纳入分母）；
	//    - 前一日基准取 t.Daily 的前一交易行（避免 daily 缺行导致前收错位伪除权日）；
	//    - 降级来源、pct_chg=0 但 close≠pre_close、假平盘 pre_close 行显式隔离，
	//      不参与候选也不当作已验证（保留逐类计数/分布/样本）。
	if okDaily, err := d.tableExists("daily"); err != nil {
		return err
	} else if okDaily {
		shadowIso := newAdjIsolationCollector()
		codes, err := d.adjAuditCodes(t, scope, from, to)
		if err != nil {
			return err
		}
		for _, code := range codes {
			sDates, sCloses, err := d.loadShadowStageDaily(t, code, to)
			if err != nil {
				return err
			}
			if len(sDates) < 2 {
				continue
			}
			dRows, err := d.adjDailyCrossRows(code, from, to)
			if err != nil {
				return err
			}
			if len(dRows) == 0 {
				continue
			}
			fmap, err := d.loadShadowFactorMap(t, code, to)
			if err != nil {
				return err
			}
			var events []ThsAdjEvent
			eventsLoaded := false
			loadEvents := func() ([]ThsAdjEvent, error) {
				if !eventsLoaded {
					ev, lerr := d.loadAdjEventsForAudit(t.Events, code)
					if lerr != nil {
						return nil, lerr
					}
					events = ev
					eventsLoaded = true
				}
				return events, nil
			}
			for _, r := range dRows {
				idx := sort.SearchStrings(sDates, r.date)
				if idx >= len(sDates) || sDates[idx] != r.date || idx == 0 {
					continue
				}
				prevDate := sDates[idx-1]
				prevClose := sCloses[prevDate]
				if r.source != "" && adjUntrustedDailySource(r.source) {
					shadowIso.add(AdjIsolationRuleDegradedSource, code, r.date,
						fmt.Sprintf("source=%s close=%.4f pre_close=%.4f pct_chg=%.4f", r.source, r.close, r.preClose, r.pctChg),
						strings.TrimSpace(r.source))
					continue
				}
				if r.pctChgValid && math.Abs(r.pctChg) < 1e-12 && r.preClose > 0 && r.close > 0 && math.Abs(r.close-r.preClose) > 1e-6 {
					shadowIso.add(AdjIsolationRulePctChgZeroCloseDiff, code, r.date,
						fmt.Sprintf("pct_chg=0 close=%.4f pre_close=%.4f source=%s", r.close, r.preClose, r.source),
						adjMonthKey(r.date))
					continue
				}
				if !(r.preClose > 0) || !(prevClose > 0) {
					shadowIso.add(AdjIsolationRuleInvalidPrice, code, r.date,
						fmt.Sprintf("close=%.4f pre_close=%.4f prev_close=%.4f source=%s", r.close, r.preClose, prevClose, r.source),
						"")
					continue
				}
				// 假平盘 pre_close：pct_chg=0、close≈pre_close、pre_close 与 stage 前收不同、
				// 因子未变且 (prevDate, date] 无有效除权事件 → 旧 daily 不可信前收，显式隔离。
				if r.pctChgValid && math.Abs(r.pctChg) < 1e-12 &&
					r.close > 0 && math.Abs(r.close-r.preClose) <= 1e-6 &&
					math.Abs(r.preClose-prevClose) > 1e-6 {
					evs, lerr := loadEvents()
					if lerr != nil {
						return lerr
					}
					f0, f1 := fmap[prevDate], fmap[r.date]
					if f0 > 0 && f1 > 0 && math.Abs(f1/f0-1) <= 1e-9 && !thsAdjHasEffectiveEvent(evs, prevDate, r.date) {
						shadowIso.add(AdjIsolationRuleFakeFlatPreClose, code, r.date,
							fmt.Sprintf("pct_chg=0 close=%.4f pre_close=%.4f prev_close=%.4f factor_ratio=%.6f",
								r.close, r.preClose, prevClose, f1/f0),
							adjMonthKey(r.date))
						continue
					}
				}
				// 北交所除权日 daily.pre_close 未调整（等于 stage 前收）：
				// 不把该 unadjusted pre_close 当隐含除权日，显式登记隔离。
				if strings.HasSuffix(code, ".BJ") && r.preClose > 0 && r.close > 0 && prevClose > 0 &&
					math.Abs(r.preClose-prevClose) <= 1e-6 {
					evs, lerr := loadEvents()
					if lerr != nil {
						return lerr
					}
					f0, f1 := fmap[prevDate], fmap[r.date]
					if f0 > 0 && f1 > 0 && math.Abs(f1/f0-1) > 1e-6 &&
						thsAdjHasEffectiveEvent(evs, prevDate, r.date) {
						shadowIso.add(AdjIsolationRuleBseUnadjustedPreClose, code, r.date,
							fmt.Sprintf("close=%.4f pre_close=%.4f prev_close=%.4f pct_chg=%.4f factor_ratio=%.6f source=%s",
								r.close, r.preClose, prevClose, r.pctChg, f1/f0, r.source),
							adjMonthKey(r.date))
						continue
					}
				}
				ratio := r.preClose / prevClose
				evs, lerr := loadEvents()
				if lerr != nil {
					return lerr
				}
				hasEvent := thsAdjHasEffectiveEvent(evs, prevDate, r.date)
				f0, f1 := fmap[prevDate], fmap[r.date]
				factorChanged := f0 > 0 && f1 > 0 && math.Abs(f1/f0-1) > 1e-6
				// 旧 daily 陈旧行：无事件/因子未变/pct_chg=0 且 pre_close 等于 stage 前收，
				// 但 daily.close 与 stage 当日收盘偏离 > 0.02；显式隔离。
				if r.pctChgValid && math.Abs(r.pctChg) < 1e-12 &&
					r.close > 0 && r.preClose > 0 && math.Abs(r.preClose-prevClose) <= 1e-6 &&
					math.Abs(r.close-r.preClose) <= 1e-6 &&
					f0 > 0 && f1 > 0 && math.Abs(f1/f0-1) <= 1e-9 && !hasEvent &&
					sCloses[r.date] > 0 && math.Abs(r.close-sCloses[r.date]) > 0.02 {
					shadowIso.add(AdjIsolationRuleStaleDailyClose, code, r.date,
						fmt.Sprintf("close=%.4f stage_close=%.4f pre_close=%.4f prev_close=%.4f pct_chg=%.4f factor_ratio=%.6f source=%s",
							r.close, sCloses[r.date], r.preClose, prevClose, r.pctChg, f1/f0, r.source),
						adjMonthKey(r.date))
					continue
				}
				// 方案比例 vs 交易所除权参考价口径差异（显式逐只清单）：
				// 事件/因子真实变动但交易所 pre_close 按总股本折算，不纳入影子核对。
				if note := adjPlanBasisNote(code, r.date); note != "" && hasEvent && factorChanged &&
					math.Abs(ratio-1) > 0.005 {
					shadowIso.add(AdjIsolationRulePlanBasisPreCloseDiff, code, r.date,
						fmt.Sprintf("exchange_pre_close=%.4f prev_close=%.4f close=%.4f factor_ratio=%.6f (%s)",
							r.preClose, prevClose, r.close, f1/f0, note),
						"")
					continue
				}
				if math.Abs(ratio-1) <= 0.005 {
					continue
				}
				rep.ShadowCheckedRows++
				if !hasEvent || !factorChanged {
					rep.ShadowExDateMismatches++
					if len(rep.ShadowSamples) < adjIssueLimit {
						rep.ShadowSamples = append(rep.ShadowSamples, ShadowSample{
							TsCode: code, Date: r.date, Kind: "ex_date",
							Expected: fmt.Sprintf("event+factor_change ratio=%.4f", ratio),
							Got:      fmt.Sprintf("event=%v factor_changed=%v", hasEvent, factorChanged),
							Detail:   "daily.pre_close 隐含除权日但事件/因子未反映",
						})
					}
				}
			}
		}
		rep.ShadowIsolatedRows = shadowIso.total()
		rep.ShadowIsolationRules = shadowIso.list()
	}
	// 2) 交易日历覆盖（ths_daily 对 trade_cal 开市日）
	if okCal, err := d.tableExists("trade_cal"); err != nil {
		return err
	} else if okCal {
		rows, err := d.db.Query(`SELECT cal_date FROM trade_cal WHERE is_open=1 AND cal_date >= ? AND cal_date <= ? ORDER BY cal_date`,
			orDefault(from, "00000000"), orDefault(to, "99991231"))
		if err != nil {
			return err
		}
		var openDays []string
		for rows.Next() {
			var d0 string
			if err := rows.Scan(&d0); err != nil {
				rows.Close()
				return err
			}
			openDays = append(openDays, d0)
		}
		rows.Close()
		if len(openDays) > 0 {
			covered := map[string]bool{}
			cr, err := d.db.Query(fmt.Sprintf(`SELECT DISTINCT trade_date FROM %s WHERE trade_date >= ? AND trade_date <= ?`, t.Daily),
				openDays[0], openDays[len(openDays)-1])
			if err != nil {
				return err
			}
			for cr.Next() {
				var dt string
				if err := cr.Scan(&dt); err == nil {
					covered[dt] = true
				}
			}
			cr.Close()
			for _, day := range openDays {
				rep.ShadowCheckedRows++
				if !covered[day] {
					rep.ShadowExDateMismatches++
					if len(rep.ShadowSamples) < adjIssueLimit {
						rep.ShadowSamples = append(rep.ShadowSamples, ShadowSample{
							Kind: "calendar", Date: day, Expected: "covered", Got: "missing",
							Detail: "trade_cal 开市日但 ths_daily 无覆盖",
						})
					}
				}
			}
		}
	}
	if rep.ShadowExDateMismatches > 0 || rep.ShadowFactorMismatchRows > 0 {
		rep.ShadowStatus = "mismatch"
	} else {
		rep.ShadowStatus = "ok"
	}
	applyShadowVerdict(rep, opts.Strict)
	return nil
}

func applyShadowVerdict(rep *AdjAuditReport, strict bool) {
	if rep == nil {
		return
	}
	if rep.ShadowStatus == "mismatch" {
		if strict {
			rep.Verdict = "fail"
		} else if rep.Verdict == "ok" {
			rep.Verdict = "warn"
		}
	}
}

func orDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

var auditRunSeq atomic.Int64

// RecordAuditRun 落库一条审计记录；正式 full 且 ok 时同事务把 run id 合并进
// data_versions('ths_adj_factor').detail_json.audit_run_id（stage 不写回）。
func (d *DB) RecordAuditRun(rep AdjAuditReport, scopeKind string) (string, error) {
	if scopeKind != "full" && scopeKind != "incremental" {
		return "", fmt.Errorf("record audit run: invalid scope %q", scopeKind)
	}
	// §514：qmt 数据集走 qmt_kline_audit_runs + scope='qmt_adj_factor' 回写（ths 路径逐字不变）。
	if rep.Dataset == "qmt" {
		return d.RecordQmtAuditRun(rep, scopeKind)
	}
	source := "formal"
	if rep.FromStage {
		source = "stage"
	}
	now := cntime.Now().Format("2006-01-02 15:04:05")
	runID := fmt.Sprintf("adj-%s-%d-%d", now, cntime.Now().UnixNano(), auditRunSeq.Add(1))
	samples, _ := json.Marshal(rep.Samples)
	if len(rep.Samples) == 0 {
		samples = []byte("[]")
	}
	detailMap := map[string]any{
		"scope":             scopeKind,
		"source":            source,
		"from_stage":        rep.FromStage,
		"internal_verified": rep.InternalVerifiedRows,
		"shadow_samples":    rep.ShadowSamples,
	}
	if rep.IsolationPolicy != "" || len(rep.IsolationRules) > 0 {
		detailMap["isolation_policy"] = rep.IsolationPolicy
		detailMap["isolated_rows"] = rep.IsolatedRows
		detailMap["isolation_rules"] = rep.IsolationRules
		detailMap["out_of_coverage_codes"] = rep.OutOfCoverageCodes
		detailMap["out_of_coverage_samples"] = rep.OutOfCoverageSamples
	}
	if rep.ShadowIsolatedRows > 0 || len(rep.ShadowIsolationRules) > 0 {
		detailMap["shadow_isolated_rows"] = rep.ShadowIsolatedRows
		detailMap["shadow_isolation_rules"] = rep.ShadowIsolationRules
	}
	if rep.SkippedNonTradingDay {
		detailMap["skipped_non_trading_day"] = true
	}
	detail, _ := json.Marshal(detailMap)
	shadowStatus := rep.ShadowStatus
	var shadowStatusVal any
	if shadowStatus != "" {
		shadowStatusVal = shadowStatus
	}
	var shadowProviderVal any
	if rep.ShadowProvider != "" {
		shadowProviderVal = rep.ShadowProvider
	}
	finished := cntime.Now().Format("2006-01-02 15:04:05")
	var fromVal, toVal any
	if rep.FromDate != "" {
		fromVal = rep.FromDate
	}
	if rep.ToDate != "" {
		toVal = rep.ToDate
	}
	tx, err := d.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO ths_adj_audit_runs
		(run_id, started_at, finished_at, data_version, scope, source, from_date, to_date,
		 checked_rows, cross_checked_rows, internal_checked_rows, missing_rows, bad_rows, unverified_rows, bad_codes,
		 max_dev_pp, p50_dev_pp, p95_dev_pp,
		 shadow_provider, shadow_checked_rows, shadow_ex_date_mismatches, shadow_factor_mismatch_rows,
		 shadow_max_dev_pp, shadow_status, verdict, samples_json, detail_json)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		runID, now, finished, rep.DataVersion, scopeKind, source, fromVal, toVal,
		rep.CheckedRows, rep.CrossCheckedRows, rep.InternalVerifiedRows, rep.MissingRows, rep.BadRows, rep.UnverifiedRows, rep.BadCodes,
		rep.MaxDevPP, rep.P50DevPP, rep.P95DevPP,
		shadowProviderVal, rep.ShadowCheckedRows, rep.ShadowExDateMismatches, rep.ShadowFactorMismatchRows,
		rep.ShadowMaxDevPP, shadowStatusVal, rep.Verdict, string(samples), string(detail))
	if err != nil {
		return "", err
	}
	if source == "formal" && scopeKind == "full" && rep.Verdict == "ok" {
		var existing sql.NullString
		err := tx.QueryRow(`SELECT detail_json FROM data_versions WHERE scope='ths_adj_factor'`).Scan(&existing)
		if err == nil {
			m := map[string]any{}
			if existing.Valid && strings.TrimSpace(existing.String) != "" {
				_ = json.Unmarshal([]byte(existing.String), &m)
			}
			m["audit_run_id"] = runID
			b, _ := json.Marshal(m)
			if _, err := tx.Exec(`UPDATE data_versions SET detail_json=? WHERE scope='ths_adj_factor'`, string(b)); err != nil {
				return "", err
			}
		} else if err != sql.ErrNoRows {
			return "", err
		}
	} else if source == "stage" && scopeKind == "full" && rep.Verdict == "ok" {
		var existing sql.NullString
		err := tx.QueryRow(`SELECT detail_json FROM data_versions WHERE scope='ths_adj_factor'`).Scan(&existing)
		if err == nil {
			m := map[string]any{}
			if existing.Valid && strings.TrimSpace(existing.String) != "" {
				_ = json.Unmarshal([]byte(existing.String), &m)
			}
			m["stage_audit_run_id"] = runID
			b, _ := json.Marshal(m)
			if _, err := tx.Exec(`UPDATE data_versions SET detail_json=? WHERE scope='ths_adj_factor'`, string(b)); err != nil {
				return "", err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return runID, nil
}

// LatestFormalFullAuditRunID 返回指定数据版本最近一条正式 full ok 审计 run id；无则 ErrAdjAuditMissing。
func (d *DB) LatestFormalFullAuditRunID(dataVersion string) (string, error) {
	var id sql.NullString
	err := d.db.QueryRow(`SELECT run_id FROM ths_adj_audit_runs
		WHERE source='formal' AND scope='full' AND verdict='ok' AND data_version=?
		ORDER BY COALESCE(finished_at, started_at) DESC, rowid DESC LIMIT 1`, dataVersion).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) || !id.Valid || strings.TrimSpace(id.String) == "" {
		return "", fmt.Errorf("%w: data_version=%s", ErrAdjAuditMissing, dataVersion)
	}
	if err != nil {
		return "", err
	}
	return id.String, nil
}

// FormalFullOkAuditRunExists 校验候选证明引用的审计行确为正式 full ok 审计（§5.17.1）：
// source='formal' AND scope='full' AND verdict='ok' AND data_version=?。
func (d *DB) FormalFullOkAuditRunExists(runID, dataVersion string) (bool, error) {
	if strings.TrimSpace(runID) == "" {
		return false, nil
	}
	var n int
	err := d.db.QueryRow(`SELECT COUNT(*) FROM ths_adj_audit_runs
		WHERE run_id=? AND source='formal' AND scope='full' AND verdict='ok' AND data_version=?`,
		runID, dataVersion).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// AdjAuditRunView 审计行只读视图（看板/自动审批）。
type AdjAuditRunView struct {
	RunID                  string             `json:"run_id"`
	StartedAt              string             `json:"started_at"`
	FinishedAt             string             `json:"finished_at"`
	DataVersion            string             `json:"data_version"`
	Scope                  string             `json:"scope"`
	Source                 string             `json:"source,omitempty"`
	Verdict                string             `json:"verdict"`
	MissingRows            int                `json:"missing_rows"`
	BadRows                int                `json:"bad_rows"`
	UnverifiedRows         int                `json:"unverified_rows"`
	BadCodes               int                `json:"bad_codes"`
	P50DevPP               float64            `json:"p50_dev_pp"`
	P95DevPP               float64            `json:"p95_dev_pp"`
	MaxDevPP               float64            `json:"max_dev_pp"`
	IsolationPolicy        string             `json:"isolation_policy,omitempty"`
	IsolatedRows           int                `json:"isolated_rows,omitempty"`
	IsolationRules         []AdjIsolationRule `json:"isolation_rules,omitempty"`
	OutOfCoverageCodes     int                `json:"out_of_coverage_codes,omitempty"`
	ShadowCheckedRows      int                `json:"shadow_checked_rows"`
	ShadowExDateMismatches int                `json:"shadow_ex_date_mismatches"`
	ShadowFactorMismatch   int                `json:"shadow_factor_mismatch_rows"`
	ShadowMaxDevPP         float64            `json:"shadow_max_dev_pp"`
	ShadowIsolatedRows     int                `json:"shadow_isolated_rows,omitempty"`
	ShadowIsolationRules   []AdjIsolationRule `json:"shadow_isolation_rules,omitempty"`
	ShadowProvider         string             `json:"shadow_provider,omitempty"`
	ShadowStatus           string             `json:"shadow_status,omitempty"`
}

// scanAdjAuditRun 将审计行扫描为只读视图（可空列用 Null* 承接）。
func scanAdjAuditRun(sc interface{ Scan(...any) error }) (AdjAuditRunView, error) {
	var v AdjAuditRunView
	var fin, dv, scope, source, verdict, provider, shadow, detail sql.NullString
	var missing, bad, unver, badCodes, scRows, sex, sfm sql.NullInt64
	var p50, p95, maxDev, smax sql.NullFloat64
	err := sc.Scan(&v.RunID, &v.StartedAt, &fin, &dv, &scope, &source,
		&missing, &bad, &unver, &badCodes, &p50, &p95, &maxDev,
		&provider, &scRows, &sex, &sfm, &smax, &shadow, &verdict, &detail)
	if err != nil {
		return v, err
	}
	v.FinishedAt = fin.String
	v.DataVersion = dv.String
	v.Scope = scope.String
	v.Source = source.String
	v.Verdict = verdict.String
	v.MissingRows = int(missing.Int64)
	v.BadRows = int(bad.Int64)
	v.UnverifiedRows = int(unver.Int64)
	v.BadCodes = int(badCodes.Int64)
	v.P50DevPP = p50.Float64
	v.P95DevPP = p95.Float64
	v.MaxDevPP = maxDev.Float64
	v.ShadowProvider = provider.String
	v.ShadowCheckedRows = int(scRows.Int64)
	v.ShadowExDateMismatches = int(sex.Int64)
	v.ShadowFactorMismatch = int(sfm.Int64)
	v.ShadowMaxDevPP = smax.Float64
	v.ShadowStatus = shadow.String
	if detail.Valid && strings.TrimSpace(detail.String) != "" {
		var meta struct {
			IsolationPolicy      string             `json:"isolation_policy"`
			IsolatedRows         int                `json:"isolated_rows"`
			IsolationRules       []AdjIsolationRule `json:"isolation_rules"`
			OutOfCoverageCodes   int                `json:"out_of_coverage_codes"`
			ShadowIsolatedRows   int                `json:"shadow_isolated_rows"`
			ShadowIsolationRules []AdjIsolationRule `json:"shadow_isolation_rules"`
		}
		if jerr := json.Unmarshal([]byte(detail.String), &meta); jerr == nil {
			v.IsolationPolicy = meta.IsolationPolicy
			v.IsolatedRows = meta.IsolatedRows
			v.IsolationRules = meta.IsolationRules
			v.OutOfCoverageCodes = meta.OutOfCoverageCodes
			v.ShadowIsolatedRows = meta.ShadowIsolatedRows
			v.ShadowIsolationRules = meta.ShadowIsolationRules
		}
	}
	return v, nil
}

const adjAuditRunViewCols = `run_id, started_at, finished_at, data_version, scope, source,
	missing_rows, bad_rows, unverified_rows, bad_codes, p50_dev_pp, p95_dev_pp, max_dev_pp,
	shadow_provider, shadow_checked_rows, shadow_ex_date_mismatches, shadow_factor_mismatch_rows,
	shadow_max_dev_pp, shadow_status, verdict, detail_json`

// LatestFormalFullAudit 返回当前数据版本最新一条正式 full 审计（不筛 verdict，供资格校验）。
func (d *DB) LatestFormalFullAudit(dataVersion string) (AdjAuditRunView, error) {
	row := d.db.QueryRow(`SELECT `+adjAuditRunViewCols+` FROM ths_adj_audit_runs
		WHERE source='formal' AND scope='full' AND data_version=?
		ORDER BY COALESCE(finished_at, started_at) DESC, rowid DESC LIMIT 1`, dataVersion)
	v, err := scanAdjAuditRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return v, fmt.Errorf("%w: data_version=%s", ErrAdjAuditMissing, dataVersion)
	}
	return v, err
}

// LatestAdjAuditByScope 返回各 scope 最近一条正式审计（stage 预检不覆盖）。
func (d *DB) LatestAdjAuditByScope() (map[string]AdjAuditRunView, error) {
	out := map[string]AdjAuditRunView{}
	for _, scope := range []string{"incremental", "full"} {
		row := d.db.QueryRow(`SELECT `+adjAuditRunViewCols+` FROM ths_adj_audit_runs
			WHERE source='formal' AND scope=? ORDER BY COALESCE(finished_at, started_at) DESC, rowid DESC LIMIT 1`, scope)
		v, err := scanAdjAuditRun(row)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[scope] = v
	}
	return out, nil
}

// LatestAdjShadowByScope 返回各 scope 最近一条带影子对账结果的正式审计
// （只认 source='formal' 且 shadow_status 非空；未带 --shadow 的增量行不覆盖影子读数）。
// English: latest formal row per scope that actually carries a shadow reconciliation result.
func (d *DB) LatestAdjShadowByScope() (map[string]AdjAuditRunView, error) {
	out := map[string]AdjAuditRunView{}
	for _, scope := range []string{"incremental", "full"} {
		row := d.db.QueryRow(`SELECT `+adjAuditRunViewCols+` FROM ths_adj_audit_runs
			WHERE source='formal' AND scope=? AND shadow_status IS NOT NULL AND TRIM(shadow_status) != ''
			ORDER BY COALESCE(finished_at, started_at) DESC, rowid DESC LIMIT 1`, scope)
		v, err := scanAdjAuditRun(row)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[scope] = v
	}
	return out, nil
}

// LatestAdjOkAuditFinished 返回某 scope 最近一条正式且 verdict='ok' 审计的 finished_at（无则空串）。
// English: finished_at of the latest formal ok audit for a scope (empty when none).
func (d *DB) LatestAdjOkAuditFinished(scope string) (string, error) {
	var fin sql.NullString
	err := d.db.QueryRow(`SELECT finished_at FROM ths_adj_audit_runs
		WHERE source='formal' AND scope=? AND verdict='ok'
		ORDER BY COALESCE(finished_at, started_at) DESC, rowid DESC LIMIT 1`, scope).Scan(&fin)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(fin.String), nil
}

// AdjMetaMismatchCount 统计 ths_adj_factor_meta 与因子表/当前数据版本不一致的标的数。
// 只读轻量查询；meta 表不存在时返回 0。English: counts meta rows inconsistent with factors/version.
func (d *DB) AdjMetaMismatchCount() (int, error) {
	if ok, err := d.tableExists("ths_adj_factor_meta"); err != nil || !ok {
		return 0, err
	}
	ver := ""
	if dv, err := d.ActiveDataVersion("ths_adj_factor"); err == nil {
		ver = dv.Version
	}
	var n int
	err := d.db.QueryRow(`SELECT COUNT(*) FROM ths_adj_factor_meta m
		LEFT JOIN (
			SELECT ts_code, COUNT(*) AS c, MAX(trade_date) AS md
			FROM ths_adj_factor GROUP BY ts_code
		) a ON a.ts_code = m.ts_code
		WHERE COALESCE(a.c, 0) != COALESCE(m.row_count, 0)
		   OR COALESCE(a.md, '') != COALESCE(m.last_date, '')
		   OR (? != '' AND COALESCE(m.data_version, '') != ?)`, ver, ver).Scan(&n)
	return n, err
}

// AdjDatasetLagTradingDays 计算数据集最新日期落后 today 的交易日数；cal 为空时读 trade_cal。
func (d *DB) AdjDatasetLagTradingDays(dataset, today string, cal []string) (int, error) {
	today = normalizePITDate(today)
	if today == "" {
		today = cntime.Now().Format("20060102")
	}
	var last string
	switch dataset {
	case "ths_daily":
		err := d.db.QueryRow(`SELECT COALESCE(MAX(trade_date),'') FROM ths_daily`).Scan(&last)
		if err != nil {
			return 0, err
		}
	case "ths_adj_factor":
		err := d.db.QueryRow(`SELECT COALESCE(MAX(trade_date),'') FROM ths_adj_factor`).Scan(&last)
		if err != nil {
			return 0, err
		}
	case "qmt_daily_bars":
		err := d.db.QueryRow(`SELECT COALESCE(MAX(trade_date),'') FROM qmt_daily_bars`).Scan(&last)
		if err != nil {
			return 0, err
		}
	case "qmt_adj_factor":
		err := d.db.QueryRow(`SELECT COALESCE(MAX(trade_date),'') FROM qmt_adj_factor`).Scan(&last)
		if err != nil {
			return 0, err
		}
	case "qmt_audit_incremental", "qmt_audit_full":
		scope := "incremental"
		if dataset == "qmt_audit_full" {
			scope = "full"
		}
		var fin sql.NullString
		err := d.db.QueryRow(`SELECT finished_at FROM qmt_kline_audit_runs
			WHERE source='formal' AND scope=? ORDER BY COALESCE(finished_at, started_at) DESC, rowid DESC LIMIT 1`, scope).Scan(&fin)
		if errors.Is(err, sql.ErrNoRows) {
			return len(cal), nil
		}
		if err != nil {
			return 0, err
		}
		last = normalizePITDate(strings.Fields(fin.String + " ")[0])
		if len(last) > 8 {
			last = last[:8]
		}
	case "adj_audit_incremental", "adj_audit_full":
		scope := "incremental"
		if dataset == "adj_audit_full" {
			scope = "full"
		}
		var fin sql.NullString
		err := d.db.QueryRow(`SELECT finished_at FROM ths_adj_audit_runs
			WHERE source='formal' AND scope=? ORDER BY COALESCE(finished_at, started_at) DESC, rowid DESC LIMIT 1`, scope).Scan(&fin)
		if errors.Is(err, sql.ErrNoRows) {
			return len(cal), nil
		}
		if err != nil {
			return 0, err
		}
		last = normalizePITDate(strings.Fields(fin.String + " ")[0])
		if len(last) == 10 {
			last = normalizePITDate(last)
		}
		if len(last) < 8 {
			return len(cal), nil
		}
		last = last[:8]
	default:
		return 0, fmt.Errorf("unknown adj lag dataset %q", dataset)
	}
	if last == "" {
		return 0, nil
	}
	if len(cal) == 0 {
		rows, err := d.db.Query(`SELECT cal_date FROM trade_cal WHERE is_open=1 AND cal_date > ? AND cal_date <= ? ORDER BY cal_date`, last, today)
		if err != nil {
			// trade_cal 缺失时退化为按日历日估算
			t0, e0 := time.ParseInLocation("20060102", last, cntime.Loc)
			t1, e1 := time.ParseInLocation("20060102", today, cntime.Loc)
			if e0 != nil || e1 != nil || t1.Before(t0) {
				return 0, nil
			}
			return int(t1.Sub(t0).Hours() / 24), nil
		}
		defer rows.Close()
		for rows.Next() {
			var dt string
			if err := rows.Scan(&dt); err != nil {
				return 0, err
			}
			cal = append(cal, dt)
		}
		if err := rows.Err(); err != nil {
			return 0, err
		}
	} else {
		var filtered []string
		for _, dt := range cal {
			dt = normalizePITDate(dt)
			if dt > last && dt <= today {
				filtered = append(filtered, dt)
			}
		}
		return len(filtered), nil
	}
	return len(cal), nil
}

// AdjAuditRunCounts 按 source='formal' 历史行统计 outcome 与 verdict（库派生、单调）。
func (d *DB) AdjAuditRunCounts() map[string]int64 {
	out := map[string]int64{"success": 0, "deviation": 0, "failure": 0, "degraded": 0, "ok": 0, "warn": 0, "fail": 0, "total": 0}
	rows, err := d.db.Query(`SELECT verdict, shadow_status, COALESCE(unverified_rows,0), scope FROM ths_adj_audit_runs WHERE source='formal'`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var verdict, scope sql.NullString
		var shadow sql.NullString
		var unverified int
		if err := rows.Scan(&verdict, &shadow, &unverified, &scope); err != nil {
			continue
		}
		out["total"]++
		v := verdict.String
		switch v {
		case "ok":
			out["ok"]++
		case "warn":
			out["warn"]++
		case "fail":
			out["fail"]++
		}
		switch {
		case v == "fail":
			out["failure"]++
		case v == "warn" || unverified > 0:
			out["deviation"]++
		case shadow.Valid && shadow.String == "unavailable":
			out["degraded"]++
		case v == "ok":
			out["success"]++
		default:
			out["failure"]++
		}
	}
	return out
}

// DrillView 最近一次演练记录（$DATA_DIR/drills/adj-drill-*.json）。
type DrillView struct {
	Date       string `json:"date"`
	Scenario   string `json:"scenario"`
	Result     string `json:"result"`
	Owner      string `json:"owner"`
	RecordPath string `json:"record_path"`
}

// AdjShadowView 影子对账只读视图。
type AdjShadowView struct {
	RunID              string             `json:"run_id"`
	Scope              string             `json:"scope"`
	Provider           string             `json:"provider"`
	Status             string             `json:"status"`
	FinishedAt         string             `json:"finished_at"`
	CheckedRows        int                `json:"checked_rows"`
	ExDateMismatches   int                `json:"ex_date_mismatches"`
	FactorMismatchRows int                `json:"factor_mismatch_rows"`
	MaxDevPP           float64            `json:"max_dev_pp"`
	IsolatedRows       int                `json:"isolated_rows,omitempty"`
	IsolationRules     []AdjIsolationRule `json:"isolation_rules,omitempty"`
}

// PITUniverseView 退市池/覆盖只读视图。
type PITUniverseView struct {
	AsOf           string  `json:"as_of"`
	ListCoverage   float64 `json:"list_coverage"`
	DelistCoverage float64 `json:"delist_coverage"`
	DelistedInPool int     `json:"delisted_in_pool"`
	MissingList    int     `json:"missing_list"`
	MissingDelist  int     `json:"missing_delist"`
	Available      bool    `json:"available"`
	Reason         string  `json:"reason,omitempty"`
}

// AutoDecisionSummary 自动裁决批次摘要。
type AutoDecisionSummary struct {
	BatchID       string `json:"batch_id"`
	LastRunAt     string `json:"last_run_at"`
	Approved      int    `json:"approved"`
	Applied       int    `json:"applied"`
	Rejected      int    `json:"rejected"`
	Skipped       int    `json:"skipped"`
	PendingManual int    `json:"pending_manual"`
}

// LimitsCoverageView stk_limit 覆盖率只读视图。
type LimitsCoverageView struct {
	From        string  `json:"from"`
	To          string  `json:"to"`
	Coverage    float64 `json:"coverage"`
	MissingRows int     `json:"missing_rows"`
	Available   bool    `json:"available"`
	Reason      string  `json:"reason,omitempty"`
}

// AdjQualitySnapshot 质量看板只读快照（schema adj-quality/v1）。
type AdjQualitySnapshot struct {
	SchemaVersion      string               `json:"schema_version"`
	GeneratedAt        string               `json:"generated_at"`
	HistoryVersion     string               `json:"history_version"`
	EventsHash         string               `json:"events_hash"`
	TailSeq            int64                `json:"tail_seq"`
	LastDate           string               `json:"last_date"`
	AuditIncremental   *AdjAuditRunView     `json:"audit_incremental,omitempty"`
	AuditFull          *AdjAuditRunView     `json:"audit_full,omitempty"`
	Shadow             *AdjShadowView       `json:"shadow,omitempty"`
	DataLagTradingDays map[string]int       `json:"data_lag_trading_days"`
	PIT                *PITUniverseView     `json:"pit,omitempty"`
	AutoDecision       *AutoDecisionSummary `json:"auto_decision,omitempty"`
	LimitsCoverage     *LimitsCoverageView  `json:"limits_coverage,omitempty"`
	LastDrill          *DrillView           `json:"last_drill,omitempty"`
	// §514：盒端主源版本读数（omitempty：旧部署/未导入时不出现）。
	QmtHistoryVersion string `json:"qmt_history_version,omitempty"`
	QmtEventsHash     string `json:"qmt_events_hash,omitempty"`
	QmtTailSeq        int64  `json:"qmt_tail_seq,omitempty"`
	QmtLastDate       string `json:"qmt_last_date,omitempty"`
}

// AdjQualitySnapshot 构建只读质量快照（只查最近行/轻量计数，不写库）。
func (d *DB) AdjQualitySnapshot(asOf string) (AdjQualitySnapshot, error) {
	asOf = normalizePITDate(asOf)
	if asOf == "" {
		asOf = cntime.Now().Format("20060102")
	}
	now := cntime.Now()
	snap := AdjQualitySnapshot{
		SchemaVersion:      "adj-quality/v1",
		GeneratedAt:        now.Format("2006-01-02 15:04:05"),
		DataLagTradingDays: map[string]int{},
	}
	if dv, err := d.ActiveDataVersion("ths_adj_factor"); err == nil {
		snap.HistoryVersion = dv.Version
		snap.EventsHash = dv.EventsHash
		snap.TailSeq = dv.TailSeq
		snap.LastDate = dv.LastDate
	}
	byScope, err := d.LatestAdjAuditByScope()
	if err != nil {
		return snap, err
	}
	if v, ok := byScope["incremental"]; ok {
		vv := v
		snap.AuditIncremental = &vv
	}
	if v, ok := byScope["full"]; ok {
		vv := v
		snap.AuditFull = &vv
	}
	// 影子：最近一条 source='formal' 且 shadow_status 非 NULL
	row := d.db.QueryRow(`SELECT ` + adjAuditRunViewCols + ` FROM ths_adj_audit_runs
		WHERE source='formal' AND shadow_status IS NOT NULL AND COALESCE(shadow_status,'') != ''
		ORDER BY COALESCE(finished_at, started_at) DESC, rowid DESC LIMIT 1`)
	if v, err := scanAdjAuditRun(row); err == nil {
		snap.Shadow = &AdjShadowView{
			RunID: v.RunID, Scope: v.Scope, Provider: v.ShadowProvider, Status: v.ShadowStatus,
			FinishedAt: v.FinishedAt, CheckedRows: v.ShadowCheckedRows,
			ExDateMismatches: v.ShadowExDateMismatches, FactorMismatchRows: v.ShadowFactorMismatch,
			MaxDevPP: v.ShadowMaxDevPP, IsolatedRows: v.ShadowIsolatedRows,
			IsolationRules: v.ShadowIsolationRules,
		}
	}
	for _, ds := range []string{"ths_daily", "ths_adj_factor", "adj_audit_incremental", "adj_audit_full"} {
		if lag, err := d.AdjDatasetLagTradingDays(ds, asOf, nil); err == nil {
			snap.DataLagTradingDays[ds] = lag
		}
	}
	// §514：盒端主源版本读数与 lag（仅 qmt_adj_factor 版本存在时输出，避免旧部署出现 0/空读数）。
	if qdv, qerr := d.ActiveDataVersion("qmt_adj_factor"); qerr == nil {
		snap.QmtHistoryVersion = qdv.Version
		snap.QmtEventsHash = qdv.EventsHash
		snap.QmtTailSeq = qdv.TailSeq
		snap.QmtLastDate = qdv.LastDate
		for _, ds := range []string{"qmt_daily_bars", "qmt_adj_factor", "qmt_audit_incremental", "qmt_audit_full"} {
			if lag, err := d.AdjDatasetLagTradingDays(ds, asOf, nil); err == nil {
				snap.DataLagTradingDays[ds] = lag
			}
		}
	}
	if ok, _ := d.tableExists("stocks"); ok {
		if st, err := d.StockMetaPITStats(asOf); err == nil && st.Total > 0 {
			_, us, err2 := d.universeAtWithStatsFrom(asOf, st)
			if err2 == nil {
				snap.PIT = &PITUniverseView{
					AsOf: asOf, ListCoverage: st.ListCoverage(), DelistCoverage: st.DelistCoverage(),
					DelistedInPool: us.DelistedInPool, MissingList: st.MissingList, MissingDelist: st.MissingDelist,
					Available: true,
				}
			}
		}
	}
	if ok, _ := d.tableExists("research_auto_decisions"); ok {
		var batch string
		var last string
		err := d.db.QueryRow(`SELECT batch_id, COALESCE(MAX(created_at),'') FROM research_auto_decisions GROUP BY batch_id ORDER BY MAX(created_at) DESC LIMIT 1`).Scan(&batch, &last)
		if err == nil && batch != "" {
			sum := &AutoDecisionSummary{BatchID: batch, LastRunAt: last}
			rows, err := d.db.Query(`SELECT action, COUNT(*) FROM research_auto_decisions WHERE batch_id=? GROUP BY action`, batch)
			if err == nil {
				for rows.Next() {
					var act string
					var n int
					if err := rows.Scan(&act, &n); err == nil {
						switch act {
						case "approved":
							sum.Approved += n
						case "applied":
							sum.Applied += n
						case "rejected":
							sum.Rejected += n
						case "skipped":
							sum.Skipped += n
						}
					}
				}
				rows.Close()
			}
			if okCand, _ := d.tableExists("research_candidates"); okCand {
				_ = d.db.QueryRow(`SELECT COUNT(*) FROM research_candidates WHERE auto_decision='' AND status='proposed'`).Scan(&sum.PendingManual)
			}
			snap.AutoDecision = sum
		}
	}
	if ok, _ := d.tableExists("stk_limit"); ok {
		if okD, _ := d.tableExists("ths_daily"); okD {
			t0, err0 := time.ParseInLocation("20060102", asOf, cntime.Loc)
			if err0 == nil {
				from := t0.AddDate(0, 0, -90).Format("20060102")
				if st, err := d.LimitCoverage(from, asOf); err == nil {
					snap.LimitsCoverage = &LimitsCoverageView{
						From: st.From, To: st.To, Coverage: st.Ratio,
						MissingRows: st.Total - st.Covered, Available: st.Available, Reason: st.UnavailableReason,
					}
				}
			}
		}
	}
	if drill := d.loadLatestAdjDrill(); drill != nil {
		snap.LastDrill = drill
	}
	return snap, nil
}

// loadLatestAdjDrill 读取 QUANT_DATA_DIR/drills 下最新的演练记录，缺目录/缺文件返回 nil。
func (d *DB) loadLatestAdjDrill() *DrillView {
	dir := strings.TrimSpace(os.Getenv("QUANT_DATA_DIR"))
	if dir == "" {
		return nil
	}
	drills := filepath.Join(dir, "drills")
	entries, err := os.ReadDir(drills)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		n := e.Name()
		if strings.HasPrefix(n, "adj-drill-") && strings.HasSuffix(n, ".json") {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	last := names[len(names)-1]
	b, err := os.ReadFile(filepath.Join(drills, last))
	if err != nil {
		return nil
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil
	}
	get := func(k string) string {
		if v, ok := raw[k]; ok {
			return fmt.Sprint(v)
		}
		return ""
	}
	dv := &DrillView{
		Date: get("date"), Scenario: get("scenario"), Result: get("result"), Owner: get("owner"),
		RecordPath: filepath.Join(drills, last),
	}
	if dv.Date == "" {
		dv.Date = strings.TrimSuffix(strings.TrimPrefix(last, "adj-drill-"), ".json")
	}
	return dv
}

// parseIntLoose 小工具（避免引入额外依赖）。
func parseIntLoose(s string) int {
	v, _ := strconv.Atoi(strings.TrimSpace(s))
	return v
}

// AdjClosedDay 判断某日是否在 trade_cal 明确休市（is_open=0）；无表/无行返回 false。
func (d *DB) AdjClosedDay(day string) bool {
	var open int
	if err := d.db.QueryRow(`SELECT COALESCE(MAX(is_open),-1) FROM trade_cal WHERE cal_date=?`, normalizePITDate(day)).Scan(&open); err != nil {
		return false
	}
	return open == 0
}

// AdjMinTradeDate 返回 ths_daily（或 stage 表）最早交易日；空/错返回空串。
func (d *DB) AdjMinTradeDate(stage bool) string {
	tbl := "ths_daily"
	if stage {
		tbl = "ths_daily_stage"
	}
	var day string
	if err := d.db.QueryRow(`SELECT COALESCE(MIN(trade_date),'') FROM ` + tbl).Scan(&day); err != nil {
		return ""
	}
	return day
}

// AdjLastAuditFinishedDate 返回指定 source/scope 最近一次审计完成日（yyyyMMdd）；无则空。
func (d *DB) AdjLastAuditFinishedDate(scope string, stage bool) string {
	src := "formal"
	if stage {
		src = "stage"
	}
	var fin sql.NullString
	if err := d.db.QueryRow(`SELECT MAX(finished_at) FROM ths_adj_audit_runs WHERE source=? AND scope=?`, src, scope).Scan(&fin); err != nil || !fin.Valid {
		return ""
	}
	return cntime.CompactDay(strings.Fields(fin.String + " ")[0])
}
