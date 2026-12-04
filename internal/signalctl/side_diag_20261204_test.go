// side_diag_20261204_test.go — §SIDE-BEAR-DIAG（2026-12-04）"为什么是熊 / 早释卡在哪"。
//
// 三组（方案 §302 的第 1/2/6/7/8/10 条）：
//   - BearWhy 四档：regime / outflow / slope / cold_start（按 bearMode 的短路顺序）；
//   - EarlyBlock 七档：早释两个析取支各自缺失时点名；
//   - 互斥：block 非空与 path 非空不许同时成立；"根本不需要早释"时两者都空。
package signalctl

import (
	"testing"
	"time"
)

// sideDiagInput 本组断言的基准输入：market_state=bear 且净流入为正，
// 用来钉住 BearWhy 的 regime 优先于 outflow（不许拿 MarketDelta 反推熊因）。
func sideDiagInput() SidePolicyInput {
	return SidePolicyInput{
		Enabled:        true,
		Now:            time.Date(2026, 12, 4, 10, 0, 0, 0, time.Local),
		AsOf:           time.Date(2026, 12, 4, 10, 0, 0, 0, time.Local),
		FlowValid:      true,
		MarketDelta:    0.8,
		MarketState:    "bear",
		SlopeDelta:     0.0,
		VolValid:       true,
		VolSurgeDelta:  1,
		IndexValid:     true,
		IndexChangePct: 0.5,
		GapPct:         0.0,
	}
}

func TestSideBearWhyRegime(t *testing.T) {
	in := sideDiagInput()
	// 量能不到放量档：否则"强流入 + 放量 + 指数"会把状态早释成 range，
	// 那样 BearWhy 留空是**正确**的（已经不判熊了），测不到 regime 这一档。
	in.VolSurgeDelta = 0
	st := DecideSidePolicy(in)
	if st.BearWhy != "regime" {
		t.Fatalf("market_state=bear 且净流入为正 ⇒ BearWhy=regime（不是 outflow），got %q", st.BearWhy)
	}
}

func TestSideBearWhyOutflowAndSlope(t *testing.T) {
	in := sideDiagInput()
	in.MarketState = "bull" // 状态机不是熊，靠 strongOut 落熊
	in.MarketDelta = -0.8
	st := DecideSidePolicy(in)
	if st.Mode != SidePolicyBear || st.BearWhy != "outflow" {
		t.Fatalf("强流出应落熊且 BearWhy=outflow，got mode=%s why=%q", st.Mode, st.BearWhy)
	}

	in2 := sideDiagInput()
	in2.MarketState = "range"
	in2.MarketDelta = 0.1
	in2.SlopeDelta = -0.4 // worsening
	st2 := DecideSidePolicy(in2)
	if st2.Mode != SidePolicyBear || st2.BearWhy != "slope" {
		t.Fatalf("斜率恶化应落熊且 BearWhy=slope，got mode=%s why=%q", st2.Mode, st2.BearWhy)
	}
}

func TestSideColdStartWhyAndNoFlow(t *testing.T) {
	in := sideDiagInput()
	in.FlowValid = false
	st := DecideSidePolicy(in)
	if st.BearWhy != "cold_start" || st.EarlyBlock != "no_flow" {
		t.Fatalf("缺数冷启动应 BearWhy=cold_start / EarlyBlock=no_flow，got %q / %q", st.BearWhy, st.EarlyBlock)
	}
	if st.EarlyPath != "" {
		t.Fatalf("冷启动不是早释成功，EarlyPath 必须为空，got %q", st.EarlyPath)
	}
}

func TestSideEarlyBlockTiers(t *testing.T) {
	// strongIn 未到 ⇒ delta_low（熊市基准输入，无 outflow/slope）。
	in := sideDiagInput()
	in.MarketDelta = 0.1
	if st := DecideSidePolicy(in); st.EarlyBlock != "delta_low" {
		t.Fatalf("净流入不足应 delta_low，got %q", st.EarlyBlock)
	}
	// 量能没到放量档 ⇒ vol_not_surge。
	in2 := sideDiagInput()
	in2.VolSurgeDelta = 0
	if st := DecideSidePolicy(in2); st.EarlyBlock != "vol_not_surge" {
		t.Fatalf("量能不足应 vol_not_surge，got %q", st.EarlyBlock)
	}
	// 指数腿坏 ⇒ index_bad。
	in3 := sideDiagInput()
	in3.IndexValid = false
	if st := DecideSidePolicy(in3); st.EarlyBlock != "index_bad" {
		t.Fatalf("指数读数不可用应 index_bad，got %q", st.EarlyBlock)
	}
}

func TestSideEarlyReleasePathAndNoBlock(t *testing.T) {
	// 第二支全成立：强流入 + 放量 + 指数有效 ⇒ 早释成功，path=strong_in、block 空。
	in := sideDiagInput()
	in.MarketState = "range" // 不靠 regime，纯靠早释翻 range
	in.MarketDelta = 0.8
	st := DecideSidePolicy(in)
	if st.Mode != SidePolicyRange {
		t.Fatalf("早释应落 range，got %s（reason=%s block=%q）", st.Mode, st.Reason, st.EarlyBlock)
	}
	if st.EarlyPath != "strong_in" || st.EarlyBlock != "" {
		t.Fatalf("第二支命中应 path=strong_in/block 空，got path=%q block=%q", st.EarlyPath, st.EarlyBlock)
	}
	// 互斥：block 与 path 不许同时非空。
	if st.EarlyBlock != "" && st.EarlyPath != "" {
		t.Fatalf("early_block 与 early_path 不许同时非空")
	}
}

// TestSideNoEarlyNeeded 本来就不判熊（range，且无 outflow/slope）⇒ 两个字段都空，
// 不许把"根本不需要早释"报成 delta_low（那会让读面出现 mode=range + early_block=delta_low 的自相矛盾）。
func TestSideNoEarlyNeeded(t *testing.T) {
	in := sideDiagInput()
	in.MarketState = "range"
	in.MarketDelta = 0.1
	in.VolSurgeDelta = 0
	st := DecideSidePolicy(in)
	if st.Mode != SidePolicyRange {
		t.Fatalf("应为 range，got %s", st.Mode)
	}
	if st.EarlyBlock != "" || st.EarlyPath != "" {
		t.Fatalf("不需要早释时两字段都必须为空，got block=%q path=%q", st.EarlyBlock, st.EarlyPath)
	}
}
