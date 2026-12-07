// walkforward_test.go — §WALK-FORWARD 2026-12-07：滚动折与每折独立聚合的行为锁。
//
// 这批测试防的是 WFA 最经典的两个错法：
//
//	① 训练段与测试段共享前瞻窗口（purge/embargo 没落地）⇒ 样本外好看是幻觉；
//	② 把 K 折净值首尾相接再算一条 IR（跨折断点被平滑）⇒ 均值被"额外折数"稀释/放大，
//	   看上去是一条平滑曲线，实际每折单独看并不成立。
//
// English: regression locks for rolling walk-forward — purge/embargo isolation, tail handling,
// per-fold aggregation (never concatenating fold rows) and the legacy-split default staying intact.
package research

import (
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
)

// rowsWithIR 造两行 IC，使其 IR（均值/总体标准差）恰好等于 r。
// 取 [r-1, r+1]：均值 = r，标准差 = |2|/2 = 1 ⇒ IR = r（对任意 r 成立）。
// English: two rows whose population IR equals exactly r.
func rowsWithIR(r float64) []ICRow {
	return []ICRow{
		{Date: "20200101", N: 10, IC: r - 1},
		{Date: "20200102", N: 10, IC: r + 1},
	}
}

// TestDatesInRange 闭区间切片、lo>hi 返回 nil、越界自动裁剪。
func TestDatesInRange(t *testing.T) {
	dates := []string{"d0", "d1", "d2", "d3", "d4", "d5"}
	got := datesInRange(dates, "d1", "d3")
	if fmt.Sprint(got) != "[d1 d2 d3]" {
		t.Fatalf("闭区间应含两端，实得 %v", got)
	}
	if datesInRange(dates, "d3", "d1") != nil {
		t.Fatalf("lo>hi 应返回 nil")
	}
	// 越界：起点早于首日、终点晚于末日，按可用范围裁剪。
	got = datesInRange(dates, "a", "z")
	if fmt.Sprint(got) != "[d0 d1 d2 d3 d4 d5]" {
		t.Fatalf("越界应自动裁剪到全段，实得 %v", got)
	}
	// 末日在区间内必须被包含（SearchStrings 只给"第一个 >= hi"，容易漏掉末端）。
	if got = datesInRange(dates, "d5", "d5"); fmt.Sprint(got) != "[d5]" {
		t.Fatalf("单日闭区间应含末日，实得 %v", got)
	}
}

// 生成确定性升序日期，供折生成测试用。
func seqDates(n int) []string {
	out := make([]string, n)
	for i := 0; i < n; i++ {
		out[i] = fmt.Sprintf("D%03d", i)
	}
	return out
}

// TestWalkForwardFoldsNoOverlap 每折训练/测试隔离、相邻折不重叠、测试起点与训练尾至少隔 purge。
func TestWalkForwardFoldsNoOverlap(t *testing.T) {
	dates := seqDates(21)
	folds := WalkForwardFolds(dates, 10, 3, 2, 1, 0)
	if len(folds) == 0 {
		t.Fatalf("应产生至少一折")
	}
	idx := make(map[string]int, len(dates))
	for i, d := range dates {
		idx[d] = i
	}
	for n, f := range folds {
		ts, te := idx[f.TrainStart], idx[f.TrainEnd]
		xs, xe := idx[f.TestStart], idx[f.TestEnd]
		if !(ts <= te && te < xs && xs <= xe) {
			t.Fatalf("第 %d 折边界无序或训练/测试重叠：%+v", n, f)
		}
		// purge=1：训练尾与测试头之间至少空 1 个交易日。
		if xs-te-1 < 1 {
			t.Fatalf("第 %d 折训练尾与测试头间隔不足 purge：%+v", n, f)
		}
		if n > 0 {
			// 步长 2：相邻折的测试段不重叠（步长 ≤ 测试长度时允许相邻相接，但不许倒退）。
			if xs <= idx[folds[n-1].TestStart] {
				t.Fatalf("第 %d 折未向前滚动：%+v", n, f)
			}
		}
	}
}

// TestWalkForwardFoldsTail 尾部不足一个完整测试窗时不产生半折（半折会让判据样本数忽多忽少）。
func TestWalkForwardFoldsTail(t *testing.T) {
	dates := seqDates(12)
	// train=10/purge=1 ⇒ 首折训练尾 idx=8、测试起点 idx=10、终点 idx=12 ⇒ 越界。
	if folds := WalkForwardFolds(dates, 10, 3, 2, 1, 0); len(folds) != 0 {
		t.Fatalf("尾部不足 testDays 不应产生折，实得 %d 折：%+v", len(folds), folds)
	}
	// 恰好放得下一折：train=8/purge=1 ⇒ 训练尾 idx=6、测试 [8,10] 在界内。
	if folds := WalkForwardFolds(dates, 8, 3, 2, 1, 0); len(folds) != 1 {
		t.Fatalf("恰好一折时应产生 1 折，实得 %d：%+v", len(folds), folds)
	}
}

// TestWFResultDecay 3 折 OOS IR=[0.4,0.5,0.3]、全段 IS IR=1.0 ⇒ 均值 0.4、衰减 60%（百分数）。
func TestWFResultDecay(t *testing.T) {
	folds := []FoldEval{
		{TestRows: rowsWithIR(0.4)},
		{TestRows: rowsWithIR(0.5)},
		{TestRows: rowsWithIR(0.3)},
	}
	r := EvaluateWalkForward(folds, 1.0)
	if math.Abs(r.MeanOOSIR-0.4) > 1e-9 {
		t.Fatalf("均值 OOS IR 应为 0.4，实得 %.6f", r.MeanOOSIR)
	}
	if math.Abs(r.DecayPct-60) > 1e-6 {
		t.Fatalf("衰减应为 60%%（百分数口径），实得 %.6f", r.DecayPct)
	}
	if !r.OverfitSuspect {
		t.Fatalf("衰减 60%% > 50%% 应标过度拟合嫌疑")
	}
	// IS≈0 时无法按 |IS| 归一分母 → 不判（不能拿 0 当分母炸成 Inf）。
	r0 := EvaluateWalkForward(folds, 0)
	if r0.OverfitSuspect {
		t.Fatalf("全段 IS IR=0 时不应判过度拟合（分母不可归一）")
	}
}

// TestWFResultPositiveRatio 三折两正一负 ⇒ 正折 2、总折 3。
func TestWFResultPositiveRatio(t *testing.T) {
	folds := []FoldEval{
		{TestRows: rowsWithIR(0.4)},
		{TestRows: rowsWithIR(0.5)},
		{TestRows: rowsWithIR(-0.3)},
	}
	r := EvaluateWalkForward(folds, 1.0)
	if r.PositiveFolds != 2 || r.TotalFolds != 3 {
		t.Fatalf("正折/总折应为 2/3，实得 %d/%d", r.PositiveFolds, r.TotalFolds)
	}
	if math.Abs(r.MinFoldIR-(-0.3)) > 1e-9 {
		t.Fatalf("最小折 IR 应为 -0.3，实得 %.6f", r.MinFoldIR)
	}
	// 不可算的折（行不足 / IR=NaN）应被丢弃而不是当 0 参与均值。
	folds = append(folds, FoldEval{TestRows: []ICRow{{Date: "x", IC: 1}}})
	if r2 := EvaluateWalkForward(folds, 1.0); r2.TotalFolds != 3 {
		t.Fatalf("不可算的折应被丢弃，总折仍为 3，实得 %d", r2.TotalFolds)
	}
}

// TestWFResultPerFoldAggregation 均值必须是"每折 IR 的平均"，不是"所有折行拼成一条再算 IR"。
func TestWFResultPerFoldAggregation(t *testing.T) {
	folds := []FoldEval{
		{TestRows: rowsWithIR(0.4)},
		{TestRows: rowsWithIR(0.5)},
		{TestRows: rowsWithIR(0.3)},
	}
	r := EvaluateWalkForward(folds, 1.0)
	want := (0.4 + 0.5 + 0.3) / 3
	if math.Abs(r.MeanOOSIR-want) > 1e-9 {
		t.Fatalf("均值应为每折 IR 的平均 %.6f，实得 %.6f", want, r.MeanOOSIR)
	}
	if !(r.StdOOSIR > 0) {
		t.Fatalf("应报每折 IR 的标准差（StdOOSIR>0），实得 %.6f", r.StdOOSIR)
	}
	// 负锁：把三折行拼成一条再算 IR 会得到另一个数（跨折断点被平滑），
	// 若两者相等说明实现其实在拼接。
	var all []ICRow
	for _, f := range folds {
		all = append(all, f.TestRows...)
	}
	if concat := IR(all); !isNaN(concat) && math.Abs(concat-r.MeanOOSIR) < 1e-9 {
		t.Fatalf("聚合结果与拼接口径相同（疑似把各折行拼成一条再算 IR）：%.6f", concat)
	}
}

// TestLegacySplitUntouched 默认（legacy-split）不得走滚动分支：OutsampleIR 仍来自单次切分。
// 既有断点键口径位也必须是 legacy-split（老缓存升级后仍命中）。
func TestLegacySplitUntouched(t *testing.T) {
	_, wf, _ := resumeTagsOf(DiscoverOpts{})
	if !strings.HasPrefix(wf, "legacy-split/") {
		t.Fatalf("缺省 WF 口径位应为 legacy-split，实得 %s", wf)
	}
	// 源码锁：滚动分支必须被 `opts.WFPolicy == "rolling"` 显式守卫，
	// 且 OutsampleIR 的既有赋值在它之前（默认路径逐字节不变）。
	src, err := os.ReadFile("windowed.go")
	if err != nil {
		t.Fatalf("读取 windowed.go 失败：%v", err)
	}
	s := string(src)
	guard := strings.Index(s, `if opts.WFPolicy == "rolling" {`)
	if guard < 0 {
		t.Fatalf("windowed.go 缺少 rolling 守卫（默认路径可能被滚动分支污染）")
	}
	if oos := strings.Index(s, "res.OutsampleIR = irOrZero(outRows) * fitSign"); oos < 0 || oos > guard {
		t.Fatalf("单次切分 OutsampleIR 赋值必须早于滚动分支（确保默认口径不变）")
	}
	// §WALK-FORWARD 黄牌（owner 2026-12-07，方案 §11）：滚动不达标只标注、只写读数，
	// 绝不许翻 PassGuard——硬拦会再次把候选池打成零产出。负锁按"滚动块内不许出现
	// res.PassGuard = false"判，正向要求 wfNote 真被算出来。
	end := strings.Index(s[guard:], "if opts.MinYrSign > 0 {")
	if end < 0 {
		t.Fatalf("找不到滚动分支的结束锚（MinYrSign 段），无法判黄牌语义")
	}
	block := s[guard : guard+end]
	if strings.Contains(block, "res.PassGuard = false") {
		t.Fatalf("滚动分支仍在硬拦 PassGuard（方案 §11 要求先黄牌、只标注）")
	}
	if !strings.Contains(block, "wfNote") {
		t.Fatalf("滚动分支没产出黄牌标注（wfNote）")
	}
}

// TestCPCVFoldCount CPCV 组合数 = C(n,k)（二期接口，仅接口正确性）。
func TestCPCVFoldCount(t *testing.T) {
	dates := seqDates(100)
	outer := CPCVFolds(dates, 10, 2)
	if len(outer) != 45 {
		t.Fatalf("C(10,2) 应为 45，实得 %d", len(outer))
	}
	if outer[0][0].TestStart > outer[0][0].TestEnd {
		t.Fatalf("CPCV 折测试段边界倒置：%+v", outer[0][0])
	}
}
