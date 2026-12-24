// nshape_test.go — §NSHAPE-EVENT-QUANT P1 纯函数测试：分位/分箱/成本/分组/样本门槛。
package eventstudy

import (
	"math"
	"testing"
	"time"
)

func TestRankPctCrossSection(t *testing.T) {
	d := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	// n=1 → 1.0
	one := RankPct([]Event{{Strategy: "n_shape", Code: "A", Day: d, Score: 10}})
	if len(one) != 1 || one[0].Rank != 1.0 {
		t.Fatalf("n=1 分位应为 1.0，实得 %+v", one)
	}
	// 同日 4 条含并列：上界秩 (count(<=v)-1)/(n-1)
	evs := []Event{
		{Strategy: "n_shape", Code: "A", Day: d, Score: 10},
		{Strategy: "n_shape", Code: "B", Day: d, Score: 20},
		{Strategy: "n_shape", Code: "C", Day: d, Score: 20},
		{Strategy: "n_shape", Code: "D", Day: d, Score: 30},
		// 另一天单独一只 → 1.0（不跨日混算）
		{Strategy: "n_shape", Code: "E", Day: d.AddDate(0, 0, 1), Score: -5},
	}
	got := RankPct(evs)
	want := []float64{0.0, 2.0 / 3.0, 2.0 / 3.0, 1.0, 1.0}
	for i, w := range want {
		if math.Abs(got[i].Rank-w) > 1e-12 {
			t.Fatalf("RankPct[%d]=%v 期望 %v", i, got[i].Rank, w)
		}
	}
	if evs[0].Rank != 0 {
		t.Fatalf("RankPct 不得修改入参切片")
	}
}

func TestGroupByState(t *testing.T) {
	labels := []Label{
		{Event: Event{State: "positive"}},
		{Event: Event{State: "positive"}},
		{Event: Event{State: ""}}, // 空状态归 absent
		{Event: Event{State: "pending"}},
	}
	g := GroupByState(labels)
	if len(g["positive"]) != 2 || len(g["absent"]) != 1 || len(g["pending"]) != 1 {
		t.Fatalf("分组计数不对: %+v", g)
	}
	if len(g["negative"]) != 0 {
		t.Fatalf("缺状态不应凭空出现: %+v", g)
	}
}

func TestBinnedCalibBoundariesAndEmpty(t *testing.T) {
	empty := BinnedCalib(nil, nil, 3)
	if len(empty) != 3 || empty[0].Bin != 1 || empty[2].Bin != 3 || empty[0].N != 0 {
		t.Fatalf("空样本应返回 3 个零值箱: %+v", empty)
	}
	if BinnedCalib([]float64{1}, []float64{1}, 0) != nil {
		t.Fatalf("bins<=0 应返回 nil")
	}
	// 长度不等的输入按较短者截断：只取前 3 对。
	scores := []float64{10, 20, 30, 40, 50}
	rets := []float64{-0.02, 0.03, 0.01}
	bins := BinnedCalib(scores, rets, 3)
	if len(bins) != 3 {
		t.Fatalf("应返回 3 箱，实得 %d", len(bins))
	}
	// 等频 3 箱各 1 条：箱 1=-0.02, 箱 2=0.03, 箱 3=0.01；Lo/Hi 为箱内边界。
	if bins[0].N != 1 || bins[0].N+bins[1].N+bins[2].N != 3 {
		t.Fatalf("分箱条数不对: %+v", bins)
	}
	if bins[1].Lo != 20 || bins[1].Hi != 20 || bins[1].MeanRet != 0.03 || bins[1].HitRate != 1 {
		t.Fatalf("箱 2 读数不对: %+v", bins[1])
	}
	if bins[2].Hi != 30 || bins[2].HitRate != 1 {
		t.Fatalf("箱 3 读数不对: %+v", bins[2])
	}
	if bins[0].HitRate != 0 {
		t.Fatalf("负收益箱命中率应为 0: %+v", bins[0])
	}
	// NaN/Inf 跳过
	nb := BinnedCalib([]float64{math.NaN(), 5, math.Inf(1)}, []float64{0.1, 0.02, 0.03}, 1)
	if nb[0].N != 1 || nb[0].MeanScore != 5 || nb[0].MeanRet != 0.02 {
		t.Fatalf("非有限值应跳过: %+v", nb[0])
	}
}

func TestCostAdjustedMeanSignAndEmpty(t *testing.T) {
	if got := CostAdjustedMean(nil, 100); got != 0 {
		t.Fatalf("空标签应为 0，实得 %v", got)
	}
	labels := []Label{
		{Event: Event{Score: 60}, Fwd5Excess: 0.05},
		{Event: Event{Score: 70}, Fwd5Excess: 0.03},
	}
	// 均值 0.04 - 200bp(0.02) = 0.02
	if got := CostAdjustedMean(labels, 200); math.Abs(got-0.02) > 1e-12 {
		t.Fatalf("扣成本后应为 0.02，实得 %v", got)
	}
	// 负收益扣成本后更负（符号不得反）
	neg := []Label{{Fwd5Excess: -0.01}}
	if got := CostAdjustedMean(neg, 100); math.Abs(got-(-0.02)) > 1e-12 {
		t.Fatalf("负收益扣成本应更负，实得 %v", got)
	}
	// 零成本 = 原均值
	if got := CostAdjustedMean(labels, 0); math.Abs(got-0.04) > 1e-12 {
		t.Fatalf("零成本应为原均值，实得 %v", got)
	}
}

func TestSampleGuard(t *testing.T) {
	cases := []struct {
		n, min int
		want   bool
	}{
		{0, 0, false}, {1, 0, true}, {199, 200, false}, {200, 200, true}, {250, 200, true},
	}
	for _, c := range cases {
		if got := SampleGuard(c.n, c.min); got != c.want {
			t.Fatalf("SampleGuard(%d,%d)=%v 期望 %v", c.n, c.min, got, c.want)
		}
	}
}
