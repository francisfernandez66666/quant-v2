// Package backtest B4 全链路回测引擎（纯离线，库化供 B5 优化器调用）。
//
// 流程：合成"板块涨停潮"事件（SynthesizeEvents）→ 按事件对板块成分股装配因子序列 →
// 多因子复合打分选股（SignalRule + 单股时序分位）→ 从事件次日开盘入场、前瞻 N 日
// 计算个股净收益与相对基准的超额收益（含 B4 成本模型、滑点/佣金/印花税）。
// Run 支持按交易日窗口分块装配（控制峰值内存）与候选级断点续跑（backtest_event_results 缓存，
// 键带规则参数指纹）。ChainReport 可序列化为 JSON 或自包含 HTML 报告。
package backtest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"math"
	"sort"

	"quant-trading-v2/internal/research"
)

// Pick 单只入选股票的前瞻验证结果。
// （Pick is one picked stock's forward-validation result.）
type Pick struct {
	Code       string          `json:"code"`        // 股票代码
	Score      float64         `json:"score"`       // 复合信号得分
	EntryDate  string          `json:"entry_date"`  // 入场日 YYYYMMDD（事件次日）
	EntryPrice float64         `json:"entry_price"` // 入场价（入场日开盘）
	Returns    map[int]float64 `json:"returns"`     // horizon → 收益
	Excess     map[int]float64 `json:"excess"`      // horizon → 超额收益（相对基准）
	// ExecutionStatus 只读成交约束诊断状态（§5.9）；绝不参与选股与主收益计算。
	ExecutionStatus string `json:"execution_status,omitempty"`
}

// EventResult 单事件回测结果。
// （EventResult is the backtest result of one event.）
type EventResult struct {
	Date         string          `json:"date"`           // 事件日
	Industry     string          `json:"industry"`       // 触发行业
	LimitUpCount int             `json:"limit_up_count"` // 当日板块涨停家数
	Constituents int             `json:"constituents"`   // 当日板块成分股数
	Picks        []Pick          `json:"picks"`          // 入选股票及前瞻验证
	MeanExcess   map[int]float64 `json:"mean_excess"`    // horizon → 事件内平均超额
	HitRate      map[int]float64 `json:"hit_rate"`       // horizon → 事件内正超额占比
}

// ChainReport 全链路回测汇总。
// （ChainReport aggregates the full-chain backtest.）
type ChainReport struct {
	Start       string          `json:"start"`        // 事件区间起点
	End         string          `json:"end"`          // 事件区间终点
	Benchmark   string          `json:"benchmark"`    // 基准指数
	Horizons    []int           `json:"horizons"`     // 前瞻天数列表
	Rule        SignalRule      `json:"rule"`         // 所用信号规则
	Events      []EventResult   `json:"events"`       // 各事件明细
	TotalEvents int             `json:"total_events"` // 事件总数
	TotalPicks  int             `json:"total_picks"`  // 入选股票总数
	AvgExcess   map[int]float64 `json:"avg_excess"`   // horizon → 事件级平均超额（主指标，口径不变）
	OverallHit  map[int]float64 `json:"overall_hit"`  // horizon → 股票级命中率
	// §ADJ-DYN-BASIS 动态口径与审计证明字段。
	AdjBaseline    string `json:"adj_baseline,omitempty"`
	AdjBasisTag    string `json:"adj_basis_tag,omitempty"`
	AdjDataVersion string `json:"adj_data_version,omitempty"`
	AdjEventsHash  string `json:"adj_events_hash,omitempty"`
	AdjTailSeq     int64  `json:"adj_tail_seq,omitempty"`
	AdjAuditRunID  string `json:"audit_run_id,omitempty"`
	// §5.4.1 装配质量字段：坏复权股被 fail-closed 隔离后计数；正常应为 0。
	BadAdjStocks        int      `json:"bad_adj_stocks,omitempty"`
	BadAdjCodes         []string `json:"bad_adj_codes,omitempty"`
	SkippedEventsBadAdj int      `json:"skipped_events_bad_adj,omitempty"`
	// Diagnostics 每个 horizon 的稳健诊断（主指标 MeanExcess 仍与 AvgExcess[h] 相同）。
	Diagnostics map[int]HorizonDiagnostics `json:"diagnostics,omitempty"`
	// §5.9/§5.15 只读成交/容量/受约束二次口径诊断（不参与主指标）。
	ExecutionDiagnostics ExecutionDiag      `json:"execution_diagnostics"`
	CapacityDiagnostics  CapacityDiag       `json:"capacity_diagnostics"`
	Constrained          *ConstrainedReport `json:"constrained,omitempty"`
	// §EVAL02 研究运行清单（代码/配置/数据/因子版本与 PIT 元数据；旧报告缺字段=unknown）。
	Manifest *research.ResearchRunManifest `json:"manifest,omitempty"`
	// WQ4 / §493：事件日 PIT 契约读数与是否可作为晋级证据（degraded 时恒 false）。
	PIT        *PITEventReport `json:"pit,omitempty"`
	Promotable bool            `json:"promotable"`
	// CalendarOK/calendar degraded 读数：周历断档或 warmup 不足时 false。
	CalendarDegraded   bool   `json:"calendar_degraded,omitempty"`
	CalendarDegradeWhy string `json:"calendar_degrade_reason,omitempty"`
}

// HorizonDiagnostics 单个前瞻期的稳健统计诊断（主指标 MeanExcess 不因诊断改变）。
type HorizonDiagnostics struct {
	N                int     `json:"n"`
	MeanExcess       float64 `json:"mean_excess"`
	MedianExcess     float64 `json:"median_excess"`
	TrimmedExcess    float64 `json:"trimmed_mean_excess"`
	TrimmedSet       bool    `json:"trimmed_set"`
	StdErr           float64 `json:"std_err"`
	PositiveRatio    float64 `json:"positive_ratio"`
	Top1Contribution float64 `json:"top1_share"`
	Top3Contribution float64 `json:"top3_share"`
	MaxEventExcess   float64 `json:"max_event_excess"`
	MaxEventDate     string  `json:"max_event_date,omitempty"`
	MaxEventIndustry string  `json:"max_event_industry,omitempty"`
}

// Summarize 汇总全部事件的平均超额与命中率。
// （Summarize aggregates average excess return and hit rate across events.）
func (r *ChainReport) Summarize() {
	r.AvgExcess = map[int]float64{}
	r.OverallHit = map[int]float64{}
	var diags map[int]HorizonDiagnostics
	for _, h := range r.Horizons {
		var sum float64
		var n int
		var vals []HorizonEventPoint
		for _, e := range r.Events {
			if v, ok := e.MeanExcess[h]; ok {
				sum += v
				n++
				vals = append(vals, HorizonEventPoint{Value: v, Date: e.Date, Industry: e.Industry})
			}
		}
		if n > 0 {
			mean := sum / float64(n)
			r.AvgExcess[h] = mean
			d := SummarizeHorizonDiagnostics(vals, mean)
			if diags == nil {
				diags = map[int]HorizonDiagnostics{}
			}
			diags[h] = d
		}
		var ps, pw int
		for _, e := range r.Events {
			for _, p := range e.Picks {
				if v, ok := p.Excess[h]; ok {
					ps++
					if v > 0 {
						pw++
					}
				}
			}
		}
		if ps > 0 {
			r.OverallHit[h] = float64(pw) / float64(ps)
		}
	}
	if len(diags) > 0 {
		r.Diagnostics = diags
	}
}

// HorizonEventPoint 单事件的 horizon 读数（诊断输入）。
type HorizonEventPoint struct {
	Value    float64
	Date     string
	Industry string
}

// SummarizeHorizonDiagnostics 计算单个 horizon 的稳健诊断；主 MeanExcess 由调用方按事件等权算出后传入。
// trimmed 在 n>=20 时双侧各去 10%（k=max(1, floor(0.1*n))），n<20 时 TrimmedSet=false 且值 0。
func SummarizeHorizonDiagnostics(vals []HorizonEventPoint, mean float64) HorizonDiagnostics {
	d := HorizonDiagnostics{N: len(vals), MeanExcess: mean}
	if len(vals) == 0 {
		return d
	}
	xs := make([]float64, 0, len(vals))
	var pos int
	var maxV float64
	var maxDate, maxInd string
	for i, x := range vals {
		xs = append(xs, x.Value)
		if x.Value > 0 {
			pos++
		}
		if i == 0 || x.Value > maxV {
			maxV = x.Value
			maxDate = x.Date
			maxInd = x.Industry
		}
	}
	d.PositiveRatio = float64(pos) / float64(len(vals))
	d.MaxEventExcess = maxV
	d.MaxEventDate = maxDate
	d.MaxEventIndustry = maxInd
	sorted := append([]float64(nil), xs...)
	sort.Float64s(sorted)
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		d.MedianExcess = sorted[mid]
	} else {
		d.MedianExcess = (sorted[mid-1] + sorted[mid]) / 2
	}
	if len(sorted) >= 20 {
		k := int(math.Floor(0.1 * float64(len(sorted))))
		if k < 1 {
			k = 1
		}
		if 2*k < len(sorted) {
			var ts float64
			for _, v := range sorted[k : len(sorted)-k] {
				ts += v
			}
			d.TrimmedExcess = ts / float64(len(sorted)-2*k)
			d.TrimmedSet = true
		}
	}
	if len(vals) > 1 {
		var ss float64
		for _, v := range xs {
			diff := v - mean
			ss += diff * diff
		}
		std := math.Sqrt(ss / float64(len(vals)-1))
		d.StdErr = std / math.Sqrt(float64(len(vals)))
	}
	total := mean * float64(len(vals))
	if total != 0 {
		desc := append([]float64(nil), xs...)
		sort.Sort(sort.Reverse(sort.Float64Slice(desc)))
		top1 := desc[0]
		top3 := 0.0
		for i := 0; i < len(desc) && i < 3; i++ {
			top3 += desc[i]
		}
		d.Top1Contribution = top1 / total
		d.Top3Contribution = top3 / total
	}
	return d
}

// JSONReport 序列化为 JSON（NaN→null）。
// （JSONReport marshals the chain report to JSON.）
func (r *ChainReport) JSONReport() ([]byte, error) {
	return json.MarshalIndent(r, "", "  ")
}

// HTMLReport 渲染自包含 HTML。
// （HTMLReport renders the chain report as a self-contained HTML page.）
func (r *ChainReport) HTMLReport() ([]byte, error) {
	// evRow 事件报告行：日期、行业、涨停数、成分数、5 日超额均值。
	type evRow struct {
		Date, Industry string
		LimitUp, Cons  int
		Mean5          float64
		HasMean        bool
	}
	var evs []evRow
	for _, e := range r.Events {
		m, ok := e.MeanExcess[5]
		evs = append(evs, evRow{e.Date, e.Industry, e.LimitUpCount, e.Constituents, m, ok})
	}
	sort.Slice(evs, func(i, j int) bool {
		if evs[i].Mean5 != evs[j].Mean5 {
			return evs[i].Mean5 > evs[j].Mean5
		}
		if evs[i].Date != evs[j].Date {
			return evs[i].Date < evs[j].Date
		}
		return evs[i].Industry < evs[j].Industry
	})
	var buf bytes.Buffer
	if err := btTpl.Execute(&buf, struct {
		R   *ChainReport
		Evs []evRow
	}{r, evs}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// fv 格式化浮点数为 4 位小数；NaN 显示为占位横线（HTML 表格中避免 "NaN" 字样）。
// （fv formats a float to 4 decimals, replacing NaN with an em dash.）
func fv(v float64) string {
	if math.IsNaN(v) {
		return "—"
	}
	return fmt.Sprintf("%.4f", v)
}

// btTpl 全链路回测报告的自包含 HTML 模板（汇总表 + 事件明细表，5 日超额降序）。
// （btTpl is the self-contained HTML template for the chain-backtest report.）
var btTpl = template.Must(template.New("bt").Funcs(template.FuncMap{"fv": fv}).Parse(`<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="utf-8"><title>全链路回测报告</title>
<style>
body{font-family:system-ui,"PingFang SC",sans-serif;margin:24px;color:#222}
table{border-collapse:collapse;margin:10px 0;font-size:13px}
th,td{border:1px solid #ccc;padding:5px 9px;text-align:right}
th{background:#eef2f7}td.l{text-align:left}
.pos{color:#0a7a2a}.neg{color:#b00020}
h2{font-size:17px;border-bottom:2px solid #334;padding-bottom:4px}
</style></head><body>
<h1>全链路回测报告（板块涨停潮 → 多因子 → 前瞻验证）</h1>
<p>事件区间 {{.R.Start}} ~ {{.R.End}}，基准 {{.R.Benchmark}}，前瞻 {{range .R.Horizons}}{{.}}日 {{end}}</p>
<p>事件数 {{.R.TotalEvents}}，入选股票 {{.R.TotalPicks}}</p>
{{if .R.Manifest}}<p class="ver">版本摘要：run={{.R.Manifest.RunID}} commit={{.R.Manifest.CodeCommit}} config={{.R.Manifest.ConfigHash}} dataset={{.R.Manifest.DatasetHash}} factor={{.R.Manifest.FactorVersion}} as_of={{.R.Manifest.AsOf}}</p>{{end}}
<h2>汇总（超额收益）</h2>
<table><tr><th>前瞻</th>{{range .R.Horizons}}<th>{{.}}日</th>{{end}}</tr>
<tr><td class="l">事件级平均超额</td>{{range .R.Horizons}}<td>{{fv (index $.R.AvgExcess .)}}</td>{{end}}</tr>
<tr><td class="l">股票级命中率</td>{{range .R.Horizons}}<td>{{fv (index $.R.OverallHit .)}}</td>{{end}}</tr>
</table>
<h2>事件明细（按 5 日超额降序）</h2>
<table><tr><th>事件日</th><th>行业</th><th>涨停</th><th>成分</th><th>5日超额</th></tr>
{{range .Evs}}<tr>
<td class="l">{{.Date}}</td><td class="l">{{.Industry}}</td>
<td>{{.LimitUp}}</td><td>{{.Cons}}</td>
<td class="{{if lt .Mean5 0.0}}neg{{else}}pos{{end}}">{{if .HasMean}}{{printf "%.4f" .Mean5}}{{else}}—{{end}}</td>
</tr>{{end}}</table>
</body></html>`))
