// cap_consistency.go — §CAP-CONSISTENCY（2026-12-11 ITEM-⑦）：仓位帽一致性**只读**自检。
//
// 为什么需要这一层：仓位上限在仓里独立存在三处（账号风险闸 / 载体占比帽 / T 帽），
// 各存各的数；某天改了一层忘了另一层时，没有任何读数能告诉你"这三层现在不一致"。
// 本文件的唯一职责是**把各层读数并排摆出来并标出明显矛盾**，它绝不自动改值——
// 分层是设计（账号级可收紧、载体级可放宽），自动对齐会抹掉合法组合，方向是错的。
//
// English: §CAP-CONSISTENCY — a read-only position-cap consistency self-check. It only reports
// the readings of each independent cap layer and flags obvious contradictions; it never mutates
// any value (layering is intentional, auto-alignment would erase legal combinations).
package config

import "fmt"

// CapRow 一层仓位帽的读数（只读）。Value 是配置原值，Resolved 是应用 0 值语义后的生效值，
// On 表示这一层在它所管那件事上是否真的成立。
// English: one cap layer's readout — the configured value, the resolved effective value after
// zero-value semantics, and whether the layer is actually active.
type CapRow struct {
	Layer    string  `json:"layer"`    // risk_gate / carrier_cap / t_cap
	Key      string  `json:"key"`      // 配置键名
	Value    float64 `json:"value"`    // 配置原值
	Resolved float64 `json:"resolved"` // 应用 0 值语义后的生效值
	On       bool    `json:"on"`       // 该层是否真的生效
}

// CapReport 一致性自检的输出：逐层读数 + 人读的"哪两处明显不一致"说明。
// English: the self-check output — per-layer rows plus human-readable contradiction notes.
type CapReport struct {
	Rows      []CapRow `json:"rows"`
	Conflicts []string `json:"conflicts"`
}

// CapInput 自检的输入：三层各自的**原值**（载体侧用指针以区分"键缺席"与"配了 0"）。
//
// 云端三个数是账号风险闸与 T 配置里的原值（不是已解析值）：报告自己按与生产同一套
// 0 值语义把它们解析成 Resolved，好让读者看见"风险闸关了但预算层仍按 35%"这类陷阱。
// English: raw values of the three layers (carrier side uses pointers to distinguish
// "key absent" from "configured 0"). The report itself resolves zero-value semantics.
type CapInput struct {
	// 账号风险闸（RiskGateConfig）。
	SingleStockValuePct float64
	SectorValuePct      float64
	// 云端 T 配置（TConfig）。
	IntradayCapPct          float64
	IntradaySellCapTotalPct float64
	// 载体占比帽（params；nil = 键缺席）。
	CarrierSingleStock *float64
	CarrierIndustry    *float64
	CarrierCluster     *float64
	// 载体 T 单票帽。
	CarrierTCarrierCap          *float64
	CarrierTCarrierCapDefensive *float64
	CarrierTIntradayCap         *float64
	// 载体反 T 卖帽（分池键缺/非正 ⇒ 回落统一键，与 rules_t.py 的 _t_pool_pct 同序）。
	CarrierTSellCapOffensive *float64
	CarrierTSellCapDefensive *float64
	CarrierTSellCapTotal     *float64
}

// capTolPP 判定"明显不一致"的容忍带（百分点）。同一概念在两处独立存储，差值在带内视为一致
// ——避免把"25 vs 27"这种正常微调报成矛盾，只报真正读起来会误判的差。
const capTolPP = 5.0

// clampCapResolved 与 engine.clampCapPct 同口径：≤0 ⇒ 35、>100 ⇒ 100、其余原样。
// 这里内联一份 **只为解析展示**，不改预算层：0 只关风险闸，预算层仍按 35 走，正是要并排显示的陷阱。
// English: same rule as engine.clampCapPct (≤0→35, >100→100), used purely for the preview.
func clampCapResolved(v float64) float64 {
	if v != v { // NaN：见 tCapResolved 的同一理由
		return 0
	}
	if v <= 0 {
		return 35
	}
	if v > 100 {
		return 100
	}
	return v
}

// tCapResolved 与 TConfig.TIntradayCapPct 同口径但不写回落队列（只读自检不许产生副作用）：
// >50 ⇒ 50、≤0 ⇒ 出厂 30、0<v<25 ⇒ 25。
// English: same as TConfig.TIntradayCapPct but side-effect free (no fallback-queue write).
func tCapResolved(v float64) float64 {
	// NaN 与任何比较都为假，会漏过下面三道 if 被原样返回，而 encoding/json 对 NaN 直接报错
	// （整个端点 500）。只读自检不该有这种停摆权 ⇒ 非数一律按"未配置"给出厂值。
	// English: NaN-safe — `v != v` is the IEEE-754 NaN test; fall back to the factory default.
	if v != v {
		return defaultTIntradayCapPct
	}
	if v > 50 {
		return 50
	}
	if v <= 0 {
		return defaultTIntradayCapPct
	}
	if v < 25 {
		return 25
	}
	return v
}

// tSellCapResolved 与 TConfig.TIntradaySellCapTotalPctOf 同口径：0 ⇒ 出厂 20，越界 [5,50] ⇒ 20。
// English: same as TIntradaySellCapTotalPctOf (0→20, out-of-range→20).
func tSellCapResolved(v float64) float64 {
	// 与 TConfig.tClamp 逐分支等价：0（键缺席或配了 0）⇒ 出厂；越界 [5,50] ⇒ 出厂；NaN 同越界。
	// 写成 `!(v>=5 && v<=50)` 一次覆盖三档，NaN 天然落进"不满足"里。
	// English: same as TConfig.tClamp (0/out-of-range/NaN → factory 20).
	if !(v >= 5 && v <= 50) {
		return defaultTIntradaySellCapTotalPct
	}
	return v
}

// carrierTCapResolved 载体单票 T 帽的生效值：非正 ⇒ 回落到 t_intraday_cap_pct（>0 时），
// 再夹 [25,50]（与 rules_t.py 的 _T_POOL_CAP_MIN_PCT/MAX 同口径）。
// English: effective carrier T single-stock cap (fallback + clamp [25,50], matching rules_t.py).
func carrierTCapResolved(pool, unified *float64) float64 {
	v := 0.0
	if pool != nil && *pool > 0 {
		v = *pool
	} else if unified != nil && *unified > 0 {
		v = *unified
	}
	if v <= 0 {
		return defaultTIntradayCapPct
	}
	if v < 25 {
		return 25
	}
	if v > 50 {
		return 50
	}
	return v
}

// ptrVal 取指针值（nil ⇒ 0），用于展示原值。
func ptrVal(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

// carrierSellCapResolved 载体反 T 卖帽的生效值：分池键非正/缺席 ⇒ 回落统一键
// （与 rules_t.py 的 `_t_pool_pct(..., "t_sell_cap_offensive", "t_sell_cap_defensive",
// "t_intraday_sell_cap_total_pct")` 同序）。两侧都非正 ⇒ 0，即"该闸真关"——这是载体侧
// 与云端 0⇒出厂 20 的刻意差异，报告里靠 On=false 如实呈现，不做归一。
// English: carrier reverse-T sell cap effective value with the same pool→unified fallback chain
// as rules_t.py; both non-positive ⇒ 0 means the gate is genuinely off (deliberately different
// from the cloud 0→factory-20 semantics).
func carrierSellCapResolved(pool, unified *float64) float64 {
	if pool != nil && *pool > 0 {
		return *pool
	}
	if unified != nil && *unified > 0 {
		return *unified
	}
	return 0
}

// BuildCapReport 组装仓位帽一致性自检报告。纯函数，**不读盘、不改任何配置**，只有入参。
// English: assemble the consistency report. Pure — no disk access, no mutation.
func BuildCapReport(in CapInput) CapReport {
	rows := make([]CapRow, 0, 11)

	// ① 账号风险闸两层（0 = 关；Resolved 按 clampCapPct 展示预算层仍走 35）。
	rows = append(rows,
		CapRow{Layer: "risk_gate", Key: "single_stock_value_pct",
			Value: in.SingleStockValuePct, Resolved: clampCapResolved(in.SingleStockValuePct),
			On: in.SingleStockValuePct > 0},
		CapRow{Layer: "risk_gate", Key: "sector_value_pct",
			Value: in.SectorValuePct, Resolved: clampCapResolved(in.SectorValuePct),
			On: in.SectorValuePct > 0},
	)

	// ② 载体占比帽三层（0 = 真关；簇帽缺席 ⇒ 出厂 40）。
	carrierSingle := ptrVal(in.CarrierSingleStock)
	carrierIndustry := ptrVal(in.CarrierIndustry)
	// cluster 缺键按出厂 40 展示（其余两键缺键就按 0=关，因为它们没有"出厂开启"语义）。
	clusterResolved := defaultClusterCapPct
	clusterOn := true
	if in.CarrierCluster != nil {
		clusterResolved = *in.CarrierCluster
		clusterOn = *in.CarrierCluster > 0
	}
	rows = append(rows,
		CapRow{Layer: "carrier_cap", Key: "single_stock_cap_pct",
			Value: carrierSingle, Resolved: carrierSingle, On: carrierSingle > 0},
		CapRow{Layer: "carrier_cap", Key: "industry_cap_pct",
			Value: carrierIndustry, Resolved: carrierIndustry, On: carrierIndustry > 0},
		CapRow{Layer: "carrier_cap", Key: "cluster_cap_pct",
			Value: ptrVal(in.CarrierCluster), Resolved: clusterResolved, On: clusterOn},
	)

	// ③ T 帽：云端两条（0 语义不是"关"）+ 载体三条（0 = 真关）。
	rowTOn := in.CarrierTCarrierCap != nil || in.CarrierTIntradayCap != nil
	rowTDefOn := in.CarrierTCarrierCapDefensive != nil || in.CarrierTIntradayCap != nil
	rows = append(rows,
		CapRow{Layer: "t_cap", Key: "intraday_cap_pct",
			Value: in.IntradayCapPct, Resolved: tCapResolved(in.IntradayCapPct), On: true},
		CapRow{Layer: "t_cap", Key: "intraday_sell_cap_total_pct",
			Value: in.IntradaySellCapTotalPct, Resolved: tSellCapResolved(in.IntradaySellCapTotalPct), On: true},
		// 载体 T 单票帽：**键缺席（nil）与配了 0 是两件事**。配了 0 ⇒ 载体回落出厂 30（真在跑，
		// On=true）；整份烘参读不到 ⇒ 键缺席，这一层"没有读数"，On=false（否则读者会以为 30 是载体自己配的）。
		CapRow{Layer: "carrier_cap", Key: "t_carrier_cap_pct",
			Value:    ptrVal(in.CarrierTCarrierCap),
			Resolved: carrierTCapResolved(in.CarrierTCarrierCap, in.CarrierTIntradayCap),
			On:       rowTOn},
		// 防守分池同一个概念的另一档：两者都要露出来，否则"进攻 30 / 防守 40"只看得见一半。
		CapRow{Layer: "carrier_cap", Key: "t_carrier_cap_pct_defensive",
			Value:    ptrVal(in.CarrierTCarrierCapDefensive),
			Resolved: carrierTCapResolved(in.CarrierTCarrierCapDefensive, in.CarrierTIntradayCap),
			On:       rowTDefOn},
		// 载体反 T 卖帽：分池键缺/非正回落统一键（与 rules_t.py 同序）；两侧都非正 ⇒ 真关（On=false）。
		CapRow{Layer: "carrier_cap", Key: "t_sell_cap_offensive",
			Value:    ptrVal(in.CarrierTSellCapOffensive),
			Resolved: carrierSellCapResolved(in.CarrierTSellCapOffensive, in.CarrierTSellCapTotal),
			On:       carrierSellCapResolved(in.CarrierTSellCapOffensive, in.CarrierTSellCapTotal) > 0},
		CapRow{Layer: "carrier_cap", Key: "t_sell_cap_defensive",
			Value:    ptrVal(in.CarrierTSellCapDefensive),
			Resolved: carrierSellCapResolved(in.CarrierTSellCapDefensive, in.CarrierTSellCapTotal),
			On:       carrierSellCapResolved(in.CarrierTSellCapDefensive, in.CarrierTSellCapTotal) > 0},
	)

	conflicts := make([]string, 0, 4)

	// 冲突判据 ①：单票集中度——账号风险闸 vs 载体占比帽，两处都开且差 > 容忍带。
	if in.SingleStockValuePct > 0 && carrierSingle > 0 &&
		absf(in.SingleStockValuePct-carrierSingle) > capTolPP {
		conflicts = append(conflicts, fmt.Sprintf(
			"risk_gate.single_stock(%.0f%%) vs carrier.single_stock(%.0f%%) 差 %.0f 个百分点",
			in.SingleStockValuePct, carrierSingle, absf(in.SingleStockValuePct-carrierSingle)))
	}

	// 冲突判据 ②：行业集中度——账号风险闸 vs 载体行业帽，两处都开且差 > 容忍带。
	if in.SectorValuePct > 0 && carrierIndustry > 0 &&
		absf(in.SectorValuePct-carrierIndustry) > capTolPP {
		conflicts = append(conflicts, fmt.Sprintf(
			"risk_gate.sector(%.0f%%) vs carrier.industry(%.0f%%) 差 %.0f 个百分点",
			in.SectorValuePct, carrierIndustry, absf(in.SectorValuePct-carrierIndustry)))
	}

	// 冲突判据 ③：载体簇帽应 ≥ 同族更窄层；比其中任一层还小 ⇒ 结构性矛盾。
	if clusterOn {
		if carrierSingle > 0 && clusterResolved < carrierSingle {
			conflicts = append(conflicts, fmt.Sprintf(
				"carrier.cluster_cap(%.0f%%) 比同族更窄层 carrier.single_stock(%.0f%%) 还小（簇帽比簇内单层还窄）",
				clusterResolved, carrierSingle))
		}
		if carrierIndustry > 0 && clusterResolved < carrierIndustry {
			conflicts = append(conflicts, fmt.Sprintf(
				"carrier.cluster_cap(%.0f%%) 比同族更窄层 carrier.industry(%.0f%%) 还小（簇帽比簇内单层还窄）",
				clusterResolved, carrierIndustry))
		}
	}

	// 冲突判据 ④：一层真关、而同概念另一层仍开 ⇒ **提示**（不是错误，分层设计允许）。
	// 措辞用"提示"，避免把合法的"账号级收紧关掉、载体级保留"读成故障。
	if (in.SingleStockValuePct > 0) != (carrierSingle > 0) {
		conflicts = append(conflicts, fmt.Sprintf(
			"提示：单票集中度 layer 状态不一致（risk_gate=%v / carrier=%v）——分层设计允许，仅供核对",
			in.SingleStockValuePct > 0, carrierSingle > 0))
	}
	if (in.SectorValuePct > 0) != (carrierIndustry > 0) {
		conflicts = append(conflicts, fmt.Sprintf(
			"提示：行业集中度 layer 状态不一致（risk_gate=%v / carrier=%v）——分层设计允许，仅供核对",
			in.SectorValuePct > 0, carrierIndustry > 0))
	}

	return CapReport{Rows: rows, Conflicts: conflicts}
}

// absf 浮点绝对值（避免为了一个正值引入 math 依赖，虽然 math 也可用；这里保持自足）。
func absf(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}
