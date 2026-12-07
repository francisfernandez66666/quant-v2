// vag.go §VAG-GATE 2026-12-07：候选落库前的三道闸门（结构 / 行为 / 语义）。
//
// 背景：现有准入只有"Jaccard 去重 + 护栏档"，缺三件市面最强调的检查——结构有效性
// （组合本身是否自洽）、行为无害性（样本内外的方向是否一致、是否真能触发信号）、
// 语义一致性（规模+波动率同向这类"风格暴露过重"的组合是否被 Jaccard 漏掉）。
//
// 三条纪律：
//  1. **只降档不翻盘**：VaG 不过只把候选降成 weak 并在 reason 前缀标注，绝不改 PassGuard；
//     观察期先收集误杀率，规则表稳定后再由 owner 决定是否硬拦。
//  2. **语义规则表最小集**：只放两条已确认的冲突（规模×波动率同向、价值×成长互斥），
//     不自行扩张——过严会再次把候选池打空。
//  3. **LLM 默认关**：AllowLLM 缺省 false，调用方也不传外部依赖。
//
// English: pre-insertion VaG gate (structural / behavioral / semantic). It only downgrades the
// candidate tier and prefixes the reason; it never flips PassGuard. Semantic rules stay minimal.
package research

import (
	"log"
	"math"

	"quant-trading-v2/internal/factor"
)

// VaGMeta VaG 判据所需的候选元信息。
//
// InsampleIR/OutsampleIR 必须是**fitSign 之后**的带符号 IR（见 windowed.go 的拟合口径），
// 否则"样本内正 / 样本外负"这种方向翻转会被符号统一掩盖。
// TrigDays 是触发估算的样本天数：0 表示**未估算**（§RFIX-3 口径），不是"零信号"。
// English: candidate metadata for VaG. IRs must already carry fitted signs; TrigDays==0 means
// "trigger rate not estimated", not "zero signals".
type VaGMeta struct {
	MaxFactors  int
	Trig70      float64
	TrigDays    int
	InsampleIR  float64
	OutsampleIR float64
	AllowLLM    bool
	// Reviewer 语义复核后端（§VAG-GATE-LLM 2026-12-07）。只在 AllowLLM 为真且三道规则闸门
	// **全过**时才调用——避免把 LLM 预算浪费在结构/行为/语义规则已否决的组合上。nil 表示
	// 不接外部依赖（纯规则，默认路径逐字节不变）。复核**只降档不翻盘**：不过只把 Semantic
	// 置 false、Reason 标 "语义LLM"，绝不改 PassGuard。出错走 fail-open（视为通过并记录），
	// 绝不因 LLM 抖动把候选池打空。
	// English: optional LLM semantic reviewer, consulted only when AllowLLM is set and all rule
	// gates pass. nil = no external dependency (pure-rule default, byte-identical). Downgrade-only;
	// errors fail open.
	Reviewer VaGLLMReviewer
}

// VaGLLMReviewer 语义复核后端接口（由 internal/research 的 LLMReviewer 实现；测试可注入 fake）。
// Review 返回 (通过, 理由, 错误)；错误时调用方 fail-open（视为通过）。
// English: semantic reviewer backend; returns (pass, reason, err); errors fail open.
type VaGLLMReviewer interface {
	Review(combo []string, dirs map[string]int, weights map[string]float64) (bool, string, error)
}

// VaGVerdict 三道闸门的结论。Reason 为空表示全过。
// LLMReason 是 LLM 语义复核给出的具体理由（仅 Reason=="语义LLM" 时非空）。
// English: VaG verdict; empty Reason means all three gates passed. LLMReason carries the reviewer's
// specific rationale when Reason=="语义LLM".
type VaGVerdict struct {
	Structural bool
	Behavioral bool
	Semantic   bool
	Reason     string
	LLMReason  string
}

// conflictRule 语义冲突规则：A/B 两类因子的冲突形态由 SameDir 区分。
//
//   - SameDir=true  ：**同向**即冲突（两类风格叠加会放大同一种风格暴露，例如小盘 + 高波）；
//   - SameDir=false ：**同时出现**即冲突，与方向无关（两类逻辑上互斥，例如价值 + 成长）。
//
// 两种形态必须是不同的判据分支，否则 SameDir 这个字段就是没有意义的摆设
// （§313 ② 的规则表锁与 §313 ⑦ 的行为腿都靠它分辨）。
//
// English: conflict rule — SameDir=true conflicts on equal direction; SameDir=false conflicts
// whenever both categories appear (mutually exclusive styles).
type conflictRule struct {
	A, B    factor.Category
	SameDir bool
}

// semanticConflicts 语义冲突的最小规则集（具体条目待 owner 裁决，不自行扩张）：
//   - 规模 + 波动率同向 = 小盘高波风格暴露过重；
//   - 价值 + 成长同时出现 = 逻辑上互斥的风格叠加。
//
// English: minimal semantic conflict table; do not expand without owner sign-off.
var semanticConflicts = []conflictRule{
	{factor.CatSize, factor.CatVolatility, true},
	{factor.CatValue, factor.CatGrowth, false},
}

// VaGCheck 对候选组合做三查。combo 为因子 ID；dirs 为方向（+1/-1）；weights 为归一化权重。
//
// 结构：非空、权重和≈1（容差 1e-4）、方向只取 ±1、因子数不超上限。
// 行为：样本内/外 IR 同号；触发判据只在 TrigDays>0 时生效（Trig70==0 才是真零信号）。
// 语义：语义规则表命中即不通过。
//
// English: run the three gates. Structural tolerance is 1e-4 (1e-6 is too strict for L1 sums);
// the trigger leg is only judged when TrigDays>0.
func VaGCheck(combo []string, dirs map[string]int, weights map[string]float64, meta VaGMeta) VaGVerdict {
	v := VaGVerdict{Structural: true, Behavioral: true, Semantic: true}

	// —— 结构闸门 ——
	// 空组合直接判无效；权重 L1 和必须接近 1（浮点容差 1e-4，配置上限用 MaxFactors>0 兜底）。
	if len(combo) == 0 {
		v.Structural = false
	}
	sum := 0.0
	for _, fid := range combo {
		sum += weights[fid]
		d, ok := dirs[fid]
		if !ok || (d != 1 && d != -1) {
			v.Structural = false
		}
	}
	if math.Abs(sum-1) > 1e-4 {
		v.Structural = false
	}
	if meta.MaxFactors > 0 && len(combo) > meta.MaxFactors {
		v.Structural = false
	}

	// —— 行为闸门 ——
	// 样本内外方向必须同号（两者都非 0；任一侧为 0 视为未定，不据此判死）。
	if meta.InsampleIR != 0 && meta.OutsampleIR != 0 && meta.InsampleIR*meta.OutsampleIR < 0 {
		v.Behavioral = false
	}
	// 触发判据只在"已估算"时生效；TrigDays==0 是未估算，不是零信号。
	if meta.TrigDays > 0 && meta.Trig70 == 0 {
		v.Behavioral = false
	}

	// —— 语义闸门 ——
	// 把每个因子 ID 映射到类别（factor.Get 返回 (Def, bool)），再按规则表检查冲突。
	// 同类多因子只取首个方向即可：同向叠加不改变冲突判定，反向叠加本来就不构成"风格暴露"。
	cats := make(map[factor.Category]int, len(combo))
	for _, fid := range combo {
		def, ok := factor.Get(fid)
		if !ok {
			continue
		}
		if _, seen := cats[def.Cat]; seen {
			continue
		}
		cats[def.Cat] = dirs[fid]
	}
	for _, r := range semanticConflicts {
		da, oka := cats[r.A]
		db, okb := cats[r.B]
		if !oka || !okb {
			continue
		}
		if r.SameDir {
			// 同向叠加：两类都看多或都看空 ⇒ 同一种风格被放大两次。
			if da == db {
				v.Semantic = false
			}
			continue
		}
		// 互斥风格：只要同时出现就是矛盾，与方向无关。
		v.Semantic = false
	}

	// —— LLM 语义复核（§VAG-GATE-LLM，默认关） ——
	// 只有 AllowLLM 且**三道规则闸门全过**时才调用：规则已否决的组合不再花 LLM 预算。
	// 复核不过只把 Semantic 置 false 并标 "语义LLM"（不是规则表那条 "语义"），
	// 具体理由进 LLMReason 供候选 reason 展示。err≠nil 走 fail-open（视为通过并记录）。
	// English: LLM semantic review only when enabled and all rule gates pass; downgrade-only;
	// errors fail open so a flaky provider never empties the candidate pool.
	llmDenied := false
	if meta.AllowLLM && meta.Reviewer != nil && v.Structural && v.Behavioral && v.Semantic {
		ok, why, err := meta.Reviewer.Review(combo, dirs, weights)
		switch {
		case err != nil:
			log.Printf("[VaG-LLM] 语义复核跳过（fail-open 视为通过）: %v", err)
		case !ok:
			llmDenied = true
			v.LLMReason = sanitizeVaGReason(why)
		}
	}

	// Reason 只记录第一道未过的闸门，供调用方拼 `[VaG-结构/行为/语义]` 前缀。
	switch {
	case !v.Structural:
		v.Reason = "结构"
	case !v.Behavioral:
		v.Reason = "行为"
	case !v.Semantic:
		v.Reason = "语义"
	case llmDenied:
		v.Semantic = false
		v.Reason = "语义LLM"
	}
	return v
}
