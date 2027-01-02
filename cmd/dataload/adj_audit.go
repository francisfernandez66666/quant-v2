// adj_audit.go — 复权因子审计 CLI（§ADJ-HITHINK §5.1.7 / §5.8 / §5.12）。
//
// 用法：dataload --db <path> adj-audit [--scope incremental|full] [--from YYYYMMDD]
// [--to YYYYMMDD] [--tol 0.02] [--from-stage] [--record] [--json] [--shadow]
// [--shadow-strict] [--shadow-provider daily_pre_close_calendar|tushare_adj_factor_shadow]
// [--full]。
//
// 行为要点：
//   - --from-stage 走 StageAdjAuditTables（stage 预检），不改变 scope；记录 source='stage'。
//   - --record 才写 ths_adj_audit_runs；缺省只读预检不落库。
//   - 休市日无新数据时（incremental）记录 skipped_non_trading_day=true 并 exit 0。
//   - verdict != ok 或正式数据陈旧（lag>1）时返回非零退出，并打 §ADJ-AUDIT-FAIL 日志。
//   - 绝不在审计路径写生产复权表；影子源通过只读 loader 注入。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// adjAuditOptions 审计 CLI 选项（可脱离命令行单测）。
type adjAuditOptions struct {
	Scope          string
	Full           bool
	From           string
	To             string
	Tol            float64
	FromStage      bool
	Record         bool
	JSON           bool
	Shadow         bool
	ShadowStrict   bool
	ShadowProvider string
	Now            string // yyyyMMdd（测试注入；空=北京今日）
	DataDir        string
	// LegacyIsolation=true 关闭 option-a 显式隔离清单（回滚旧口径：降级行计入 unverified/warn）。
	LegacyIsolation bool
	// Source §514 审计数据集：ths（默认，旧路径逐字不变）| qmt（盒端 K 线主源）。
	Source string
}

// adjAuditOutcome 审计执行结果（CLI 与测试共用）。
type adjAuditOutcome struct {
	Report  store.AdjAuditReport
	RunID   string
	Skipped bool
	Lag     int
}

func adjAuditFlagSet() (*flag.FlagSet, *adjAuditOptions) {
	o := &adjAuditOptions{}
	fs := flag.NewFlagSet("adj-audit", flag.ExitOnError)
	fs.StringVar(&o.Scope, "scope", "incremental", "审计范围 incremental|full")
	fs.BoolVar(&o.Full, "full", false, "--scope full 的别名")
	fs.StringVar(&o.From, "from", "", "起始交易日 yyyyMMdd（空=按 scope 自动）")
	fs.StringVar(&o.To, "to", "", "结束交易日 yyyyMMdd（空=按 scope 自动）")
	fs.Float64Var(&o.Tol, "tol", store.AdjSanityTolerance, "交叉核对容差下限（>0，默认 0.02）")
	fs.BoolVar(&o.FromStage, "from-stage", false, "读取 *_stage 影子表做预检（不改变 scope）")
	fs.BoolVar(&o.Record, "record", false, "把审计结果落库 ths_adj_audit_runs（缺省只读预检）")
	fs.BoolVar(&o.JSON, "json", false, "stdout 输出机器可读 JSON")
	fs.BoolVar(&o.Shadow, "shadow", false, "开启影子对账（§5.12）")
	fs.BoolVar(&o.ShadowStrict, "shadow-strict", false, "影子 mismatch 从 warn 升为 fail（与 --shadow 同用）")
	fs.StringVar(&o.ShadowProvider, "shadow-provider", "daily_pre_close_calendar", "影子提供方")
	fs.StringVar(&o.Now, "now", "", "测试用：注入今日 yyyyMMdd（缺省北京今日）")
	fs.StringVar(&o.DataDir, "data-dir", "", "数据目录（影子源归档根；缺省 QUANT_DATA_DIR）")
	fs.BoolVar(&o.LegacyIsolation, "legacy-isolation", false, "关闭 option-a 显式隔离清单（回滚旧 unverified/warn 口径）")
	fs.StringVar(&o.Source, "source", "ths", "审计数据集：ths（默认）| qmt（盒端 K 线主源）")
	return fs, o
}

// cmdAdjAudit 子命令入口：解析 flags 并执行；失败返回 error（main 以非零退出）。
func cmdAdjAudit(db *store.DB, args []string) error {
	fs, o := adjAuditFlagSet()
	if err := fs.Parse(args); err != nil {
		return err
	}
	if o.DataDir == "" {
		o.DataDir = defaultDataDirPath()
	}
	out, err := runAdjAudit(db, *o, os.Stdout)
	if err != nil {
		return err
	}
	if out.Report.Verdict != "ok" || out.Lag > 1 {
		return fmt.Errorf("adj-audit 未通过: verdict=%s lag=%d", out.Report.Verdict, out.Lag)
	}
	return nil
}

// runAdjAudit 执行审计并把摘要写入 out（JSON 或人读）。返回 outcome；错误仅表示执行失败。
// 判定失败（verdict!=ok/陈旧）由调用方按 outcome 决定非零退出，报告本身仍完整返回。
func runAdjAudit(db *store.DB, o adjAuditOptions, out io.Writer) (adjAuditOutcome, error) {
	var oc adjAuditOutcome
	scope := strings.TrimSpace(strings.ToLower(o.Scope))
	if o.Full {
		scope = "full"
	}
	if scope != "incremental" && scope != "full" {
		return oc, fmt.Errorf("adj-audit: invalid --scope %q（只接受 incremental|full）", o.Scope)
	}
	if o.Tol <= 0 {
		o.Tol = store.AdjSanityTolerance
	}
	if o.Now == "" {
		o.Now = cntime.DayCompactOf(cntime.Now())
	}
	from, to := cntime.CompactDay(o.From), cntime.CompactDay(o.To)
	source := strings.ToLower(strings.TrimSpace(o.Source))
	if source == "" {
		source = "ths"
	}
	if source != "ths" && source != "qmt" {
		return oc, fmt.Errorf("adj-audit: invalid --source %q（只接受 ths|qmt）", o.Source)
	}
	// §514：qmt 数据集审计对象表（ths 路径保持 FormalAdjAuditTables/StageAdjAuditTables）。
	if source == "qmt" && o.FromStage {
		return oc, fmt.Errorf("adj-audit: --source qmt 不支持 --from-stage（盒源无 stage 表）")
	}
	if source == "qmt" && o.Shadow {
		return oc, fmt.Errorf("adj-audit: --source qmt 暂不支持 --shadow（影子对照源只读 daily）")
	}
	// 休市日无新数据：incremental 且显式未给 from/to，今日 trade_cal 明确休市 ⇒ 记录跳过。
	if scope == "incremental" && from == "" && to == "" && adjAuditIsClosedDay(db, o.Now) {
		rep := store.AdjAuditReport{
			FromStage: o.FromStage, FromDate: o.Now, ToDate: o.Now,
			SkippedNonTradingDay: true, Verdict: "ok",
		}
		if source == "qmt" {
			rep.Dataset = "qmt"
		}
		if o.Record {
			id, err := db.RecordAuditRun(rep, scope)
			if err != nil {
				return oc, err
			}
			oc.RunID = id
		}
		oc.Report, oc.Skipped = rep, true
		if err := writeAdjAuditOutput(out, o, oc); err != nil {
			return oc, err
		}
		return oc, nil
	}
	if scope == "full" {
		if from == "" {
			if source == "qmt" {
				from = adjAuditMinDateQmt(db)
			} else {
				from = adjAuditMinDate(db, o.FromStage)
			}
		}
		if to == "" {
			to = o.Now
		}
	} else if from == "" {
		if source == "qmt" {
			from = adjAuditNextDay(adjAuditLastFinishedQmt(db, scope))
		} else {
			from = adjAuditNextDay(adjAuditLastFinishedDate(db, scope, o.FromStage))
		}
	}
	// 影子源：显式 tushare 时注入只读 loader（无凭据/无归档 => unavailable，不伪造通过）。
	if o.Shadow && (o.ShadowProvider == "" || o.ShadowProvider == "tushare_adj_factor_shadow") {
		p := data.NewTushareAdjShadow(o.DataDir)
		store.ShadowFactorLoader = func(from, to string, scope []string) (map[string]map[string]float64, error) {
			rows, err := p.Load(from, to, scope)
			if err != nil {
				return nil, err
			}
			out := map[string]map[string]float64{}
			for _, r := range rows {
				if out[r.TsCode] == nil {
					out[r.TsCode] = map[string]float64{}
				}
				out[r.TsCode][r.TradeDate] = r.AdjFactor
			}
			return out, nil
		}
	}
	tables := store.FormalAdjAuditTables
	if o.FromStage {
		tables = store.StageAdjAuditTables
	}
	if source == "qmt" {
		tables = store.QmtAdjAuditTables
	}
	auditOpts := store.AdjAuditOptions{ExplicitIsolation: !o.LegacyIsolation}
	if auditOpts.ExplicitIsolation {
		auditOpts.IsolationPolicy = store.AdjIsolationPolicyOptionA
	}
	rep, err := db.AuditThsAdjTablesWithOptions(tables, nil, from, to, o.Tol, auditOpts)
	if err != nil {
		return oc, err
	}
	if o.Shadow {
		sopts := store.ShadowOptions{
			Provider:  strings.TrimSpace(o.ShadowProvider),
			Strict:    o.ShadowStrict,
			FromStage: o.FromStage,
			DataDir:   o.DataDir,
		}
		if err := db.AuditShadow(&rep, nil, from, to, sopts); err != nil {
			return oc, err
		}
	}
	if o.Record {
		id, err := db.RecordAuditRun(rep, scope)
		if err != nil {
			return oc, err
		}
		oc.RunID = id
		rep.RunID = id
	}
	// 正式审计：数据新鲜度（trade_cal 交易日 lag）；§514 qmt 按 qmt_daily_bars 计。
	if !o.FromStage {
		lagDataset := "ths_daily"
		if source == "qmt" {
			lagDataset = "qmt_daily_bars"
		}
		lag, lerr := db.AdjDatasetLagTradingDays(lagDataset, o.Now, nil)
		if lerr == nil {
			oc.Lag = lag
		}
	} else {
		oc.Lag = 0
	}
	oc.Report = rep
	if err := writeAdjAuditOutput(out, o, oc); err != nil {
		return oc, err
	}
	if rep.Verdict != "ok" || (!o.FromStage && oc.Lag > 1) {
		log.Printf("[§ADJ-AUDIT-FAIL] scope=%s source=%s verdict=%s lag=%d missing=%d bad=%d unverified=%d isolated=%d bad_codes=%d shadow=%s",
			scope, map[bool]string{true: "stage", false: "formal"}[o.FromStage], rep.Verdict, oc.Lag,
			rep.MissingRows, rep.BadRows, rep.UnverifiedRows, rep.IsolatedRows, rep.BadCodes, rep.ShadowStatus)
	}
	return oc, nil
}

// writeAdjAuditOutput 输出人读摘要或机器 JSON。
func writeAdjAuditOutput(out io.Writer, o adjAuditOptions, oc adjAuditOutcome) error {
	if out == nil {
		out = io.Discard
	}
	if o.JSON {
		payload := struct {
			store.AdjAuditReport
			RunID   string `json:"run_id,omitempty"`
			Skipped bool   `json:"skipped,omitempty"`
			Lag     int    `json:"data_lag_trading_days"`
		}{AdjAuditReport: oc.Report, RunID: oc.RunID, Skipped: oc.Skipped, Lag: oc.Lag}
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, string(b))
		return err
	}
	r := oc.Report
	if r.Dataset == "" {
		r.Dataset = "ths"
	}
	_, err := fmt.Fprintf(out, "adj-audit scope=%s source=%s version=%s from=%s to=%s verdict=%s checked=%d missing=%d bad=%d unverified=%d isolated=%d out_of_coverage_codes=%d bad_codes=%d max_dev_pp=%.4f p50=%.4f p95=%.4f shadow=%s/%s shadow_isolated=%d lag=%d run_id=%s\n",
		map[bool]string{true: "stage", false: "formal"}[o.FromStage], r.Dataset, r.DataVersion, r.FromDate, r.ToDate, r.Verdict,
		r.CheckedRows, r.MissingRows, r.BadRows, r.UnverifiedRows, r.IsolatedRows, r.OutOfCoverageCodes, r.BadCodes,
		r.MaxDevPP, r.P50DevPP, r.P95DevPP, r.ShadowStatus, r.ShadowProvider, r.ShadowIsolatedRows, oc.Lag, oc.RunID)
	return err
}

// adjAuditIsClosedDay 今日在 trade_cal 明确休市时返回 true（无表/无行 => false）。
func adjAuditIsClosedDay(db *store.DB, day string) bool { return db.AdjClosedDay(day) }

// adjAuditMinDate ths_daily（或 stage）最早交易日；无表/空返回空串。
func adjAuditMinDate(db *store.DB, stage bool) string { return db.AdjMinTradeDate(stage) }

// adjAuditMinDateQmt §514 qmt_daily_bars 最早交易日；无行返回空串。
func adjAuditMinDateQmt(db *store.DB) string {
	rows, err := db.QueryRows(`SELECT COALESCE(MIN(trade_date),'') AS d FROM qmt_daily_bars`)
	if err != nil || len(rows) == 0 {
		return ""
	}
	if v, ok := rows[0]["d"].(string); ok {
		return v
	}
	return ""
}

// adjAuditLastFinishedQmt §514 qmt_kline_audit_runs 最近一次正式审计完成日（yyyyMMdd）。
func adjAuditLastFinishedQmt(db *store.DB, scope string) string {
	rows, err := db.QueryRows(`SELECT COALESCE(MAX(finished_at),'') AS f FROM qmt_kline_audit_runs WHERE source='formal' AND scope=?`, scope)
	if err != nil || len(rows) == 0 {
		return ""
	}
	fin, _ := rows[0]["f"].(string)
	fin = strings.TrimSpace(fin)
	if len(fin) >= 10 {
		return strings.ReplaceAll(fin[:10], "-", "")
	}
	return ""
}

// adjAuditLastFinishedDate 最近一次正式/阶段审计的完成日（yyyyMMdd）；无则空。
func adjAuditLastFinishedDate(db *store.DB, scope string, stage bool) string {
	return db.AdjLastAuditFinishedDate(scope, stage)
}

// adjAuditNextDay yyyyMMdd 的次日（空返回空）。
func adjAuditNextDay(d string) string {
	if len(d) != 8 {
		return ""
	}
	t, err := time.ParseInLocation("20060102", d, cntime.Loc)
	if err != nil {
		return ""
	}
	return t.AddDate(0, 0, 1).Format("20060102")
}
