// cap_consistency_test.go — §CAP-CONSISTENCY（2026-12-11 ITEM-⑦）行为腿。
//
// 这一层是**只读自检**，它的行为就是"说什么"。用例因此逐条钉住四类输出：
// ① 同概念两层差 >5 个百分点 ⇒ 冲突；差在带内 ⇒ 不冲突（避免把正常微调报成矛盾）；
// ② 载体簇帽比同族更窄层还小 ⇒ 结构性矛盾；
// ③ 一层关一层开 ⇒ 只给"提示"（分层设计允许，不能报成故障）；
// ④ 0 值语义要并排显示（风险闸 0 = 关但预算层仍按 35）——这正是本卡存在的理由。
//
// English: behavior legs for the read-only cap-consistency report: tolerance band, cluster-vs-narrower
// structural conflict, layer on/off mismatch as a hint (not an error), and 0-value semantics.
package config

import (
	"strings"
	"testing"
)

// f 便利构造：取 float64 的指针（nil 与"配了 0"在报告里语义不同，用例必须能分别表达）。
func f(v float64) *float64 { return &v }

// hasConflict 报告里是否出现同时包含全部子串的冲突（避免被措辞小改频繁打红）。
func hasConflict(rep CapReport, subs ...string) bool {
	for _, c := range rep.Conflicts {
		all := true
		for _, s := range subs {
			if !strings.Contains(c, s) {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	return false
}

// TestCapConsistencyDiffBeyondTolerance 账号风险闸 25 vs 载体 35 ⇒ 差 10pp，必须报冲突。
func TestCapConsistencyDiffBeyondTolerance(t *testing.T) {
	rep := BuildCapReport(CapInput{
		SingleStockValuePct: 25, SectorValuePct: 35,
		CarrierSingleStock: f(35), CarrierIndustry: f(35), CarrierCluster: f(35),
	})
	if !hasConflict(rep, "risk_gate.single_stock", "carrier.single_stock", "10") {
		t.Fatalf("25 vs 35 应报单票集中度冲突，实际 conflicts=%v", rep.Conflicts)
	}
	// 行业两层同值 35/35 ⇒ 不报行业冲突。
	if hasConflict(rep, "risk_gate.sector") {
		t.Fatalf("35 vs 35 不应报行业冲突，实际 conflicts=%v", rep.Conflicts)
	}
}

// TestCapConsistencyWithinTolerance 30 vs 34 ⇒ 差 4pp 在带内，不报冲突（唯一差异是提示行不算冲突判据）。
func TestCapConsistencyWithinTolerance(t *testing.T) {
	rep := BuildCapReport(CapInput{
		SingleStockValuePct: 30, SectorValuePct: 30,
		CarrierSingleStock: f(34), CarrierIndustry: f(30), CarrierCluster: f(35),
	})
	if hasConflict(rep, "risk_gate.single_stock") {
		t.Fatalf("30 vs 34（差 4pp）在容忍带内不应报冲突，实际 conflicts=%v", rep.Conflicts)
	}
}

// TestCapConsistencyClusterNarrowerThanNested 簇帽 30 < 单票帽 35 ⇒ 结构性矛盾（簇帽比簇内单层还窄）。
func TestCapConsistencyClusterNarrowerThanNested(t *testing.T) {
	rep := BuildCapReport(CapInput{
		SingleStockValuePct: 35, SectorValuePct: 35,
		CarrierSingleStock: f(35), CarrierIndustry: f(35), CarrierCluster: f(30),
	})
	if !hasConflict(rep, "carrier.cluster_cap", "carrier.single_stock") {
		t.Fatalf("簇帽 30 < 单票帽 35 应报结构性矛盾，实际 conflicts=%v", rep.Conflicts)
	}
}

// TestCapConsistencyLayerOffMismatchIsHintOnly 风险闸关（0）、载体开（35）⇒ 只给提示，且不得写成错误。
func TestCapConsistencyLayerOffMismatchIsHintOnly(t *testing.T) {
	rep := BuildCapReport(CapInput{
		SingleStockValuePct: 0, SectorValuePct: 0,
		CarrierSingleStock: f(35), CarrierIndustry: f(35), CarrierCluster: f(35),
	})
	if !hasConflict(rep, "提示", "risk_gate=false", "carrier=true") {
		t.Fatalf("一层关一层开应给提示行，实际 conflicts=%v", rep.Conflicts)
	}
	// 0 值语义：风险闸那一行 On=false，而 Resolved 仍是 35（预算层仍走 35）——这正是要并排显示的陷阱。
	var sawRow bool
	for _, row := range rep.Rows {
		if row.Layer == "risk_gate" && row.Key == "single_stock_value_pct" {
			sawRow = true
			if row.On {
				t.Fatalf("single_stock_value_pct=0 应显示 On=false，实际 %+v", row)
			}
			if row.Resolved != 35 {
				t.Fatalf("single_stock_value_pct=0 的 Resolved 应为 35（预算层口径），实际 %v", row.Resolved)
			}
		}
	}
	if !sawRow {
		t.Fatalf("报告缺少 risk_gate.single_stock_value_pct 行，实际 rows=%+v", rep.Rows)
	}
	// 风险闸关了就不该再跟载体比大小（差 35pp 也不报"差 X 个百分点"）——关层没有可比的生效值。
	if hasConflict(rep, "差 35") {
		t.Fatalf("一层为关时不应报百分点差，实际 conflicts=%v", rep.Conflicts)
	}
}

// TestCapConsistencyTCapZeroSemantics T 帽的 0 不是"关"：云端 0 ⇒ 出厂 30/20，载体 0 ⇒ 真关。
func TestCapConsistencyTCapZeroSemantics(t *testing.T) {
	rep := BuildCapReport(CapInput{
		IntradayCapPct: 0, IntradaySellCapTotalPct: 0,
		CarrierTCarrierCap: f(0), CarrierTIntradayCap: f(0),
		CarrierTSellCapOffensive: f(0), CarrierTSellCapDefensive: f(0),
	})
	for _, row := range rep.Rows {
		switch row.Key {
		case "intraday_cap_pct":
			if row.Resolved != defaultTIntradayCapPct || !row.On {
				t.Fatalf("云端 intraday_cap_pct=0 应 resolved=%v on=true，实际 %+v", defaultTIntradayCapPct, row)
			}
		case "intraday_sell_cap_total_pct":
			if row.Resolved != defaultTIntradaySellCapTotalPct || !row.On {
				t.Fatalf("云端 intraday_sell_cap_total_pct=0 应 resolved=%v on=true，实际 %+v", defaultTIntradaySellCapTotalPct, row)
			}
		case "t_sell_cap_offensive", "t_sell_cap_defensive":
			// 载体反 T 卖帽配 0 ⇒ 真关（On=false），与云端 0⇒出厂 20 的语义**故意不同**。
			if row.On {
				t.Fatalf("载体 %s=0 应显示 On=false，实际 %+v", row.Key, row)
			}
		case "t_carrier_cap_pct":
			// 载体单票 T 帽 0 且无统一下发值 ⇒ 回落出厂 30（与 rules_t.py 同口径），On 恒 true。
			if row.Resolved != defaultTIntradayCapPct || !row.On {
				t.Fatalf("载体 t_carrier_cap_pct=0 应回落 %v 且 On=true，实际 %+v", defaultTIntradayCapPct, row)
			}
		}
	}
}

// TestCapConsistencyCarrierSellCapFallbackToUnified 反 T 卖帽的分池键非正 ⇒ 回落统一键（与 rules_t.py 的
// _t_pool_pct 同序）；两侧都非正 ⇒ 真关（Resolved=0 / On=false）。这条锁的是"回落链真的接上了"，
// 否则读者会把"分池配 0、统一键仍 20"误读成"反 T 卖帽关了"（实际载体仍在按统一键 20 走）。
// English: reverse-T sell cap falls back to the unified key when the pool key is non-positive, and both
// non-positive means the gate is genuinely off — this is what makes the fallback chain visible in the report.
func TestCapConsistencyCarrierSellCapFallbackToUnified(t *testing.T) {
	// 分池 0（非正）+ 统一键 20 ⇒ 两行都按 20 生效（On=true），且原值仍显示各自配的 0。
	rep := BuildCapReport(CapInput{
		CarrierTSellCapOffensive: f(0), CarrierTSellCapDefensive: f(0),
		CarrierTSellCapTotal: f(20),
	})
	for _, row := range rep.Rows {
		switch row.Key {
		case "t_sell_cap_offensive", "t_sell_cap_defensive":
			if row.Resolved != 20 || !row.On {
				t.Fatalf("%s 分池 0 + 统一键 20 应回落 resolved=20 on=true，实际 %+v", row.Key, row)
			}
			if row.Value != 0 {
				t.Fatalf("%s 原值应仍显示配的 0（回落只在 Resolved），实际 %+v", row.Key, row)
			}
		}
	}

	// 分池 0 且统一键也 0（或缺席）⇒ 该闸真关：Resolved=0 / On=false（不归一成出厂 20）。
	off := BuildCapReport(CapInput{
		CarrierTSellCapOffensive: f(0), CarrierTSellCapDefensive: f(0),
		CarrierTSellCapTotal: f(0),
	})
	for _, row := range off.Rows {
		switch row.Key {
		case "t_sell_cap_offensive", "t_sell_cap_defensive":
			if row.Resolved != 0 || row.On {
				t.Fatalf("%s 分池 0 + 统一键 0 应 resolved=0 on=false（真关），实际 %+v", row.Key, row)
			}
		}
	}
}

// TestCapConsistencyCarrierAbsent 载体烘参缺失（全 nil）⇒ 载体层全 Off，且不得编出"配了 0"以外的读数差。
func TestCapConsistencyCarrierAbsent(t *testing.T) {
	rep := BuildCapReport(CapInput{SingleStockValuePct: 35, SectorValuePct: 35})
	for _, row := range rep.Rows {
		if row.Layer == "carrier_cap" && row.Key != "cluster_cap_pct" && row.On {
			t.Fatalf("载体键缺席时 %s 应显示 On=false，实际 %+v", row.Key, row)
		}
		// 缺席不得报百分点差（没有可比的载体值）。
		if row.Layer == "carrier_cap" && row.Key == "single_stock_cap_pct" && row.Value != 0 {
			t.Fatalf("载体键缺席时 Value 应为 0（未配置），实际 %+v", row)
		}
	}
	if hasConflict(rep, "差") {
		t.Fatalf("载体键全缺席时不应报任何百分点差，实际 conflicts=%v", rep.Conflicts)
	}
	// 簇帽是唯一"缺键=出厂 40"的键：缺席按出厂展示 On=true。
	for _, row := range rep.Rows {
		if row.Key == "cluster_cap_pct" {
			if row.Resolved != defaultClusterCapPct || !row.On {
				t.Fatalf("cluster_cap_pct 缺席应按出厂 %v 且 On=true，实际 %+v", defaultClusterCapPct, row)
			}
		}
	}
}
