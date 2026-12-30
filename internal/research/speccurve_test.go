// speccurve_test.go §TQ-SPEC-CURVE（2026-12-30）：规格曲线分布/平台区/manifest 覆盖/FGX 增量。
package research

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
)

func specFixture(ids []string, sharpe map[string]float64) []SpecPoint {
	rows := make([]SpecPoint, 0, len(ids))
	for _, id := range ids {
		rows = append(rows, SpecPoint{SpecID: id, AxisValues: map[SpecAxis]string{AxisWeighting: "等权"}, NetSharpe: sharpe[id], Status: "ok"})
	}
	return rows
}

// TestSpecCurveMedianNotMax 10 个规格：1 个异常高 Sharpe（10），9 个为负（-0.1）⇒
// PositiveShare=0.1、MedianSharpe<0、PlateauOK=false（不可比较即 not_applicable）。
func TestSpecCurveMedianNotMax(t *testing.T) {
	ids := make([]string, 0, 10)
	sh := map[string]float64{}
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("s%d", i)
		ids = append(ids, id)
		if i == 0 {
			sh[id] = 10.0
		} else {
			sh[id] = -0.1
		}
	}
	rep, ok := SpecCurve(specFixture(ids, sh), ids)
	if !ok {
		t.Fatal("全规格齐全应 ok=true")
	}
	if math.Abs(rep.PositiveShare-0.1) > 1e-12 {
		t.Fatalf("PositiveShare=%v 期望 0.1", rep.PositiveShare)
	}
	if rep.MedianSharpe >= 0 {
		t.Fatalf("MedianSharpe=%v 应 <0（不能被 max=10 误导）", rep.MedianSharpe)
	}
	if rep.BestSharpe != 10.0 {
		t.Fatalf("BestSharpe=%v 期望 10", rep.BestSharpe)
	}
	if rep.PlateauOK || rep.PlateauNote != "not_applicable" {
		t.Fatalf("不可比较平台区应 not_applicable: %+v", rep)
	}
	if rep.EvaluatedCount != 10 || rep.UnavailableCount != 0 || rep.ExpectedCount != 10 {
		t.Fatalf("计数不符: %+v", rep)
	}
}

// TestSpecCurvePlateauThreshold 相邻 ±20% 衰减 29% => PlateauOK=true；31% => false。
func TestSpecCurvePlateauThreshold(t *testing.T) {
	base := map[SpecAxis]string{
		AxisUniverse: "全A", AxisBreakpoint: "全市场", AxisWeighting: "等权",
		AxisIndustryNeutral: "false", AxisLag: "T+1", AxisWinsor: "1%",
	}
	mk := func(neighbor float64) []SpecPoint {
		a := map[SpecAxis]string{}
		for k, v := range base {
			a[k] = v
		}
		a[AxisHorizon] = "5"
		b := map[SpecAxis]string{}
		for k, v := range base {
			b[k] = v
		}
		b[AxisHorizon] = "6" // 相对差 20% 可比较
		return []SpecPoint{
			{SpecID: "p5", AxisValues: a, NetSharpe: 1.0, Status: "ok"},
			{SpecID: "p6", AxisValues: b, NetSharpe: neighbor, Status: "ok"},
		}
	}
	ids := []string{"p5", "p6"}
	rep29, ok := SpecCurve(mk(0.71), ids)
	if !ok || !rep29.PlateauApplicable || !rep29.PlateauOK {
		t.Fatalf("29%% 衰减应在平台区: %+v ok=%v", rep29, ok)
	}
	rep31, ok := SpecCurve(mk(0.69), ids)
	if !ok || !rep31.PlateauApplicable || rep31.PlateauOK {
		t.Fatalf("31%% 衰减应不在平台区: %+v ok=%v", rep31, ok)
	}
}

// TestSpecCurveSpecCountMatchesAxes 轴组合数量与 manifest 条数一致；缺规格返回 ok=false；
// 不可运行规格留在分母并计入 UnavailableCount。
func TestSpecCurveSpecCountMatchesAxes(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "research", "spec_curve_manifest_v1.json"))
	if err != nil {
		t.Fatalf("读取 manifest: %v", err)
	}
	var m SpecManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("解析 manifest: %v", err)
	}
	if len(m.Specs) != 32 {
		t.Fatalf("manifest 规格数=%d 期望 32", len(m.Specs))
	}
	if len(m.Axes) != 7 {
		t.Fatalf("manifest 轴数=%d 期望 7", len(m.Axes))
	}
	seen := map[string]bool{}
	axisSets := map[SpecAxis]map[string]bool{}
	for _, ax := range m.Axes {
		axisSets[ax] = map[string]bool{}
	}
	product := 1
	for _, sp := range m.Specs {
		if seen[sp.SpecID] {
			t.Fatalf("重复 spec_id: %s", sp.SpecID)
		}
		seen[sp.SpecID] = true
		for _, ax := range m.Axes {
			v, ok := sp.SpecAxes[ax]
			if !ok || v == "" {
				t.Fatalf("%s 缺轴 %s", sp.SpecID, ax)
			}
			axisSets[ax][v] = true
		}
	}
	for _, ax := range m.Axes {
		product *= len(axisSets[ax])
	}
	if product != len(m.Specs) {
		t.Fatalf("轴笛卡尔积=%d 与规格数=%d 不一致", product, len(m.Specs))
	}
	ids := make([]string, 0, len(m.Specs))
	for _, sp := range m.Specs {
		ids = append(ids, sp.SpecID)
	}
	// 少一个规格 → ok=false 且 MissingCount=1。
	partial := specFixture(ids[:len(ids)-1], map[string]float64{})
	partial = append(partial, SpecPoint{SpecID: ids[len(ids)-1], Status: "unavailable", UnavailableReason: "missing_data", AxisValues: map[SpecAxis]string{}})
	rep, ok := SpecCurve(partial, ids)
	if !ok {
		t.Fatal("所有 expectedID 均有行（含 unavailable）时应 ok=true")
	}
	if rep.UnavailableCount != 1 || rep.Availability != float64(len(ids)-1)/float64(len(ids)) {
		t.Fatalf("不可运行规格应留分母: %+v", rep)
	}
	repMissing, ok2 := SpecCurve(partial[:len(partial)-2], ids)
	if ok2 || repMissing.MissingCount != 2 {
		t.Fatalf("缺规格应 ok=false 且 MissingCount=2: %+v ok=%v", repMissing, ok2)
	}
}

// TestFGXIncrementalRejectsProxy 候选与已有控制高度共线 ⇒ passed=false；
// 有独立增量 ⇒ passed=true；样本 <30 ⇒ ok=false。
func TestFGXIncrementalRejectsProxy(t *testing.T) {
	rng := rand.New(rand.NewSource(20261230))
	mkPanel := func(proxy bool) []CrossSectionObs {
		panel := make([]CrossSectionObs, 0, 60)
		for i := 0; i < 60; i++ {
			c1 := rng.NormFloat64()
			c2 := rng.NormFloat64()
			cand := c1*0.95 + c2*0.05 + rng.NormFloat64()*0.01
			if proxy {
				cand = 0.7*c1 + 0.3*c2 + rng.NormFloat64()*0.005
			}
			ret := 1.0 * cand
			if proxy {
				ret = 0.7*c1 + 0.3*c2 + rng.NormFloat64()*0.01
			}
			panel = append(panel, CrossSectionObs{
				Date: fmt.Sprintf("2026-01-%02d", i%28+1), Code: fmt.Sprintf("c%d", i),
				Candidate: cand, Controls: map[string]float64{"c1": c1, "c2": c2},
				ForwardReturn: ret,
			})
		}
		return panel
	}
	if _, passed, ok := FGXIncremental(mkPanel(false), "cand", []string{"c1", "c2"}, nil); !ok || !passed {
		t.Fatalf("独立增量候选应 passed=true: passed=%v ok=%v", passed, ok)
	}
	_, passedProxy, _ := FGXIncremental(mkPanel(true), "cand", []string{"c1", "c2"}, nil)
	if passedProxy {
		t.Fatal("控制共线代理候选不得 passed")
	}
	if _, _, ok := FGXIncremental(mkPanel(false)[:20], "cand", []string{"c1", "c2"}, nil); ok {
		t.Fatal("样本 <30 应 ok=false")
	}
	if _, _, ok := FGXIncremental(mkPanel(false), "cand", nil, nil); ok {
		t.Fatal("无 controls 应 ok=false")
	}
}
