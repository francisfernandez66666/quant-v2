package research

import (
	"errors"
	"fmt"
	"sort"

	"quant-trading-v2/internal/store"
)

// §5.10 / §5.16 研究侧 PIT 入口：股票池统一经 PITUniverse（禁止调用方直调 db.UniverseAt 绕过
// 覆盖率守卫），财务因子统一经 LoadFinancialPIT/PITFinancialSeries（公告日截断 + pit_fin=true
// 缓存键标签），指数池统一经 PITIndexPool（历史区间优先/快照降级显式上报）。

// PITFinCacheTag 财务 PIT 缓存键标签（面板装配/发现键必须拼入，避免命中非 PIT 旧缓存）。
const PITFinCacheTag = "pit_fin=true"

// PITFinCacheKeyTag 返回财务 PIT 缓存键标签（与 PITFinCacheTag 同源）。
func PITFinCacheKeyTag() string { return PITFinCacheTag }

// ErrExternalPoolRejected 生产入口拒绝外部股票池（pit_source=external 不能当完整 PIT 结论）。
var ErrExternalPoolRejected = errors.New("research external pool rejected in production entry")

// PITUniverseOptions PITUniverse 调用选项。
type PITUniverseOptions struct {
	// ExternalCodes 调用方显式指定股票池（非空即视为外部池 pit_source=external）。
	ExternalCodes []string
	// ProductionEntry 为 true（B4/发现/自动研究默认入口）时禁止外部池。
	ProductionEntry bool
	// AllowDegraded 仅只读诊断报表可置 true：覆盖率不足仍返回池但标 Degraded+Reason，
	// 绝不能当作完整回测结论；生产入口必须 false。
	AllowDegraded bool
}

// PITUniverseReport PIT 股票池结果 + 报告读数（B4/发现 manifest 写 pit_universe / reason）。
type PITUniverseReport struct {
	AsOf           string              `json:"as_of"`
	Source         string              `json:"pit_source"` // "pit" | "external"
	Degraded       bool                `json:"degraded"`
	Reason         string              `json:"reason"`
	ListCoverage   float64             `json:"pit_list_coverage"`
	DelistCoverage float64             `json:"pit_delist_coverage"`
	DelistedInPool int                 `json:"delisted_in_pool"`
	PoolSize       int                 `json:"pool_size"`
	MissingList    int                 `json:"missing_list"`
	MissingDelist  int                 `json:"missing_delist"`
	Total          int                 `json:"total"`
	WithList       int                 `json:"with_list"`
	WithDelist     int                 `json:"with_delist"`
	Stats          store.UniverseStats `json:"-"`
	Codes          []string            `json:"-"`
}

// ReportFields 返回可直接并入 manifest/report JSON 的字段集合。
func (r PITUniverseReport) ReportFields() map[string]any {
	fields := map[string]any{
		"pit_source":          r.Source,
		"pit_list_coverage":   r.ListCoverage,
		"pit_delist_coverage": r.DelistCoverage,
		"delisted_in_pool":    r.DelistedInPool,
		"pit_pool_size":       r.PoolSize,
		"pit_missing_list":    r.MissingList,
		"pit_missing_delist":  r.MissingDelist,
		"pit_degraded":        r.Degraded,
		"pit_reason":          r.Reason,
	}
	// 同时给 manifest 层一个嵌套 pit_universe 视图（与平铺字段同值；报告/清单均可直取）。
	fields["pit_universe"] = map[string]any{
		"as_of":            r.AsOf,
		"source":           r.Source,
		"degraded":         r.Degraded,
		"reason":           r.Reason,
		"list_coverage":    r.ListCoverage,
		"delist_coverage":  r.DelistCoverage,
		"delisted_in_pool": r.DelistedInPool,
		"pool_size":        r.PoolSize,
		"missing_list":     r.MissingList,
		"missing_delist":   r.MissingDelist,
		"total":            r.Total,
		"with_list":        r.WithList,
		"with_delist":      r.WithDelist,
	}
	return fields
}

// PITUniverse 研究/B4 唯一股票池入口。
//   - 默认：基于 stocks.list_date/delist_date 的 asOf 时点池，经 PITUniverseGuard fail-closed；
//   - 外部池（opts.ExternalCodes 非空）：报告 pit_source=external 并提醒未含退市样本；
//     ProductionEntry=true 时直接拒绝（包装 ErrExternalPoolRejected + ErrPITUniverseIncomplete）；
//   - AllowDegraded 仅诊断：守卫失败不返回错误但标 Degraded+Reason。
func PITUniverse(db *store.DB, asOf string, opts PITUniverseOptions) (PITUniverseReport, error) {
	if db == nil {
		return PITUniverseReport{}, fmt.Errorf("%w: db 为空", store.ErrPITUniverseIncomplete)
	}
	rep := PITUniverseReport{AsOf: asOf}
	if len(opts.ExternalCodes) > 0 {
		rep.Source = "external"
		rep.Degraded = true
		rep.Codes = append([]string(nil), opts.ExternalCodes...)
		rep.PoolSize = len(rep.Codes)
		rep.Reason = fmt.Sprintf("pit_source=external；外部池 %d 只未含退市样本（幸存者偏差风险），不得作为完整 PIT 结论", rep.PoolSize)
		// 外部池也尽量附带当前 stocks 统计（只做读数，不冒充 PIT 建池）。
		if st, err := db.StockMetaPITStats(asOf); err == nil {
			rep.Total = st.Total
			rep.WithList = st.WithList
			rep.WithDelist = st.WithDelist
			rep.MissingList = st.MissingList
			rep.MissingDelist = st.MissingDelist
			rep.ListCoverage = st.ListCoverage()
			rep.DelistCoverage = st.DelistCoverage()
		}
		if opts.ProductionEntry {
			return rep, fmt.Errorf("%w: %w: %s", ErrExternalPoolRejected, store.ErrPITUniverseIncomplete, rep.Reason)
		}
		return rep, nil
	}
	if opts.ProductionEntry && opts.AllowDegraded {
		return rep, fmt.Errorf("pit universe: 生产入口不得启用 allow-degraded（诊断报表专用）")
	}
	guardErr := db.PITUniverseGuard(asOf)
	codes, ustats, uerr := db.UniverseAtWithStats(asOf)
	if uerr != nil {
		return rep, fmt.Errorf("pit universe(%s): %w", asOf, uerr)
	}
	rep.Source = "pit"
	rep.Stats = ustats
	rep.Total = ustats.Total
	rep.WithList = ustats.WithList
	rep.WithDelist = ustats.WithDelist
	rep.MissingList = ustats.MissingList
	rep.MissingDelist = ustats.MissingDelist
	rep.ListCoverage = ustats.ListCoverage
	rep.DelistCoverage = ustats.DelistCoverage
	rep.DelistedInPool = ustats.DelistedInPool
	rep.PoolSize = len(codes)
	rep.Codes = codes
	rep.Reason = fmt.Sprintf("退市样本数=%d（截至 %s 池内 %d 只；list 覆盖率 %.4f，delist 覆盖率 %.4f）",
		ustats.DelistedInPool, asOf, len(codes), ustats.ListCoverage, ustats.DelistCoverage)
	if guardErr != nil {
		rep.Degraded = true
		rep.Reason = rep.Reason + "；" + guardErr.Error()
		if !opts.AllowDegraded {
			return rep, guardErr
		}
	}
	return rep, nil
}

// PITFinSnapshot 单票截至 asOf 的 PIT 财务快照（fina_indicator + ths_fin_income）。
type PITFinSnapshot struct {
	TsCode            string             `json:"ts_code"`
	AsOf              string             `json:"as_of"`
	Fina              []store.FinPoint   `json:"fina"`
	Income            []store.FinPoint   `json:"income"`
	MissingAnnRows    int                `json:"pit_fin_missing_ann_rows"`
	FinMissingAnnRows int                `json:"pit_fin_missing_fina_ann_rows"`
	IncMissingAnnRows int                `json:"pit_fin_missing_income_ann_rows"`
	LatestFina        map[string]float64 `json:"latest_fina,omitempty"`
	LatestIncome      map[string]float64 `json:"latest_income,omitempty"`
	CacheTag          string             `json:"pit_fin_cache_tag"`
}

// PITFinFields 返回报告字段（含 pit_fin=true 标签与缺失公告日行数）。
func (s PITFinSnapshot) ReportFields() map[string]any {
	return map[string]any{
		"pit_fin":                       true,
		"pit_fin_cache_tag":             PITFinCacheTag,
		"pit_fin_missing_ann_rows":      s.MissingAnnRows,
		"pit_fin_missing_fina_ann_rows": s.FinMissingAnnRows,
		"pit_fin_missing_income_rows":   s.IncMissingAnnRows,
	}
}

func cloneMetrics(m map[string]float64) map[string]float64 {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]float64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// LoadFinancialPIT 读取某票截至 asOf 的 PIT 财务快照；缺公告日的行不进 PIT（计入 missing）。
func LoadFinancialPIT(db *store.DB, tsCode, asOf string) (PITFinSnapshot, error) {
	fina, fstats, err := db.FinaHistoryPITWithStats(tsCode, asOf)
	if err != nil {
		return PITFinSnapshot{}, err
	}
	income, istats, err := db.ThsFinIncomePITWithStats(tsCode, asOf)
	if err != nil {
		return PITFinSnapshot{}, err
	}
	snap := PITFinSnapshot{
		TsCode:            tsCode,
		AsOf:              asOf,
		Fina:              fina,
		Income:            income,
		FinMissingAnnRows: fstats.MissingAnnRows,
		IncMissingAnnRows: istats.MissingAnnRows,
		MissingAnnRows:    fstats.MissingAnnRows + istats.MissingAnnRows,
		CacheTag:          PITFinCacheTag,
	}
	if len(fina) > 0 {
		snap.LatestFina = cloneMetrics(fina[len(fina)-1].Metrics)
	}
	if len(income) > 0 {
		snap.LatestIncome = cloneMetrics(income[len(income)-1].Metrics)
	}
	return snap, nil
}

// PITFinancialSeries 按交易日序列返回逐日 PIT 财务指标（仅使用 ann_date<=当日 的最新报告）；
// 新公告出现在 ann_date 之后才生效，asOf 之前绝不跳变/泄漏未来数据。
func PITFinancialSeries(db *store.DB, tsCode string, dates []string) ([]map[string]float64, error) {
	out := make([]map[string]float64, len(dates))
	for i, d := range dates {
		snap, err := LoadFinancialPIT(db, tsCode, d)
		if err != nil {
			return nil, err
		}
		m := cloneMetrics(snap.LatestFina)
		if m == nil {
			m = map[string]float64{}
		}
		for k, v := range snap.LatestIncome {
			if _, exists := m[k]; !exists {
				m[k] = v
			}
		}
		out[i] = m
	}
	return out, nil
}

// PITIndexPoolReport 指数池 PIT 历史/降级状态报告。
type PITIndexPoolReport struct {
	IndexCode        string                   `json:"index_code"`
	AsOf             string                   `json:"as_of"`
	Source           string                   `json:"source"`
	Degraded         bool                     `json:"degraded"`
	HistoryAvailable bool                     `json:"index_members_history_available"`
	StaleDays        int                      `json:"index_members_stale_days"`
	SnapshotDay      string                   `json:"snapshot_day,omitempty"`
	MemberCount      int                      `json:"member_count"`
	Reason           string                   `json:"reason,omitempty"`
	Members          []store.IndexMember      `json:"-"`
	Status           store.IndexMembersStatus `json:"-"`
}

// ReportFields 返回可并入回测/研究报告的 index_pit_status 字段。
func (r PITIndexPoolReport) ReportFields() map[string]any {
	return map[string]any{
		"index_pit_status": map[string]any{
			"index_code":                      r.IndexCode,
			"as_of":                           r.AsOf,
			"source":                          r.Source,
			"degraded":                        r.Degraded,
			"index_members_history_available": r.HistoryAvailable,
			"stale_days":                      r.StaleDays,
			"snapshot_day":                    r.SnapshotDay,
			"member_count":                    r.MemberCount,
			"reason":                          r.Reason,
		},
		"index_members_history_available": r.HistoryAvailable,
		"index_pit_degraded":              r.Degraded,
		"index_pit_source":                r.Source,
	}
}

// PITIndexPool 研究侧指数成分池入口：按 asOf 历史区间/最近快照取成员，仍无权重时由
// store.IndexWeightPIT 显式 unavailable（不在此处伪造等权）。
func PITIndexPool(db *store.DB, indexCode, asOf string) (PITIndexPoolReport, error) {
	members, status, err := db.IndexMembersPITWithStatus(indexCode, asOf)
	rep := PITIndexPoolReport{
		IndexCode:        indexCode,
		AsOf:             asOf,
		Source:           status.Source,
		Degraded:         status.Degraded,
		HistoryAvailable: status.HistoryAvailable,
		StaleDays:        status.StaleDays,
		SnapshotDay:      status.SnapshotDay,
		MemberCount:      len(members),
		Reason:           status.Reason,
		Members:          members,
		Status:           status,
	}
	if err != nil {
		return rep, err
	}
	return rep, nil
}

// PITIndexMemberCodes 返回按历史 PIT 取出的成分代码（升序）；若调用方用于选股请同时读取
// PITIndexPoolReport 的降级/历史可用性，不得把 snapshot 降级池当完整历史。
func PITIndexMemberCodes(rep PITIndexPoolReport) []string {
	codes := make([]string, 0, len(rep.Members))
	for _, m := range rep.Members {
		codes = append(codes, m.TsCode)
	}
	sort.Strings(codes)
	return codes
}
