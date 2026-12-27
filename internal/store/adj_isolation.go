// adj_isolation.go — 复权审计显式隔离清单与规则记录器（option-a-explicit-isolation-v1）。
//
// 从 adj_sanity.go 拆出独立声明，保持巨型文件冻结增长门禁（§381 / §B01-CODE-SIZE）通过；
// 仅承载隔离常量、白名单、规则记录器与选项类型，审计主逻辑仍在 adj_sanity.go。
package store

import "strings"

// 显式隔离清单（option-a-explicit-isolation-v1）：旧 daily 表中不可信的行不参与
// 跨源/影子核对，也不得被当作已验证行；逐类记录规则、行数、分布与样本并随审计落库。
const (
	AdjIsolationPolicyOptionA             = "option-a-explicit-isolation-v1"
	AdjIsolationRuleDegradedSource        = "degraded_source"
	AdjIsolationRulePctChgZeroCloseDiff   = "pct_chg_zero_close_diff"
	AdjIsolationRuleFakeFlatPreClose      = "fake_flat_pre_close"
	AdjIsolationRuleInvalidPrice          = "invalid_price"
	AdjIsolationRuleBseUnadjustedPreClose = "bse_unadjusted_pre_close"
	AdjIsolationRuleStaleDailyClose       = "stale_daily_close"
	AdjIsolationRulePlanBasisPreCloseDiff = "plan_basis_pre_close_diff"
	adjIsolationSampleLimit               = 50
)

// adjPlanBasisIsolationAllowlist 经 owner 确认的“方案比例 vs 交易所除权参考价
// （总股本含非参与股份/重整转增）”口径差异逐只清单；仅在显式隔离模式命中。
// 命中行不参与主审计跨源分母，也不得计为已验证。
var adjPlanBasisIsolationAllowlist = map[string]string{
	"000972.SZ|20261214": "restructuring conversion: plan bonus=0.1015 vs exchange ref 3.41/3.58",
	"300234.SZ|20200421": "non-participating shares: plan 10转8.125392派0.629717 vs exchange ref 7.60",
	"300938.SZ|20240527": "non-participating shares: plan 10转4.5派3.3 vs exchange ref 23.39",
	"600734.SH|20220215": "restructuring conversion: plan bonus=2.5 vs exchange ref 1.23",
	"688597.SH|20250623": "non-participating shares: plan 10转4派1.53 vs exchange ref 7.75",
}

// adjPlanBasisNote 返回该代码与日期在方案口径差异清单中的说明，未命中返回空串。
func adjPlanBasisNote(code, date string) string {
	return adjPlanBasisIsolationAllowlist[code+"|"+date]
}

// AdjIsolationRule 单类隔离规则的可复核记录（规则/行数/分布/样本）。
type AdjIsolationRule struct {
	Rule      string         `json:"rule"`
	Count     int            `json:"count"`
	Breakdown map[string]int `json:"breakdown,omitempty"`
	Samples   []ThsAdjIssue  `json:"samples,omitempty"`
}

// adjIsolationCollector 按规则名聚合隔离命中，order 保留首次出现顺序以便稳定落库。
type adjIsolationCollector struct {
	rules map[string]*AdjIsolationRule
	order []string
}

// newAdjIsolationCollector 构造空的隔离记录器。
func newAdjIsolationCollector() *adjIsolationCollector {
	return &adjIsolationCollector{rules: map[string]*AdjIsolationRule{}}
}

// add 记录一条隔离规则命中（规则名/代码/日期/细节/分桶键），样本达到上限后仅累计计数。
func (c *adjIsolationCollector) add(rule, code, date, detail, breakdownKey string) {
	if c == nil {
		return
	}
	r := c.rules[rule]
	if r == nil {
		r = &AdjIsolationRule{Rule: rule}
		c.rules[rule] = r
		c.order = append(c.order, rule)
	}
	r.Count++
	if breakdownKey != "" {
		if r.Breakdown == nil {
			r.Breakdown = map[string]int{}
		}
		r.Breakdown[breakdownKey]++
	}
	if len(r.Samples) < adjIsolationSampleLimit {
		r.Samples = append(r.Samples, ThsAdjIssue{TsCode: code, Date: date, Reason: rule, Detail: detail})
	}
}

// total 返回所有隔离规则累计命中行数。
func (c *adjIsolationCollector) total() int {
	if c == nil {
		return 0
	}
	n := 0
	for _, r := range c.rules {
		n += r.Count
	}
	return n
}

// list 按首次出现顺序返回各类隔离规则的可复核记录。
func (c *adjIsolationCollector) list() []AdjIsolationRule {
	if c == nil || len(c.order) == 0 {
		return nil
	}
	out := make([]AdjIsolationRule, 0, len(c.order))
	for _, name := range c.order {
		if r := c.rules[name]; r != nil {
			out = append(out, *r)
		}
	}
	return out
}

// adjUntrustedDailySource 判定来源标记是否属于降级/缺失/陈旧等不可信 daily 数据。
func adjUntrustedDailySource(source string) bool {
	ls := strings.ToLower(strings.TrimSpace(source))
	return strings.Contains(ls, "degraded") || strings.Contains(ls, "missing") || strings.Contains(ls, "stale")
}

// adjMonthKey 取 YYYYMM 月份分桶键，日期过短时原样返回。
func adjMonthKey(date string) string {
	if len(date) >= 6 {
		return date[:6]
	}
	return date
}

// AdjAuditOptions 审计选项：ExplicitIsolation=true 时启用 option-a 显式隔离清单
// （降级来源/pct_chg 不可信/假平盘归入隔离，不计 UnverifiedRows/BadRows 且不计已验证）。
type AdjAuditOptions struct {
	ExplicitIsolation bool
	IsolationPolicy   string
}
