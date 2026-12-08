package research

import (
	"os"
	"testing"

	"quant-trading-v2/internal/store"
)

// mkObs 造一行观测（fwd5/fwd1/amp 全有值，便于目标函数非退化）。
func mkObs(day, sector string, rps, crowdPct, breadth, fwd5, fwd1, amp float64) store.SectorQuadrantObs {
	return store.SectorQuadrantObs{
		Day:       day,
		Sector:    sector,
		RPS20:     rps,
		CrowdPct:  crowdPct,
		Breadth:   breadth,
		State:     "",
		Fwd5:      fwd5,
		HasFwd5:   true,
		Fwd1:      fwd1,
		HasFwd1:   true,
		AmpPct:    amp,
		HasAmpPct: true,
	}
}

// TestSectorQuadrantClassify 四象限分类与 Python 侧同形（rps/crowd/breadth 三段）。
func TestSectorQuadrantClassify(t *testing.T) {
	p := DefaultSectorQuadrantParams() // rps=70 crowd=80 breadth=0.5
	cases := []struct {
		name           string
		rps, crowd, br float64
		want           string
	}{
		{"强势不高拥挤=进攻", 80, 50, 0.3, QuadOffense},
		{"强势且拥挤=过热", 80, 90, 0.3, QuadOverheat},
		{"冷门但有宽度=潜伏", 50, 50, 0.7, QuadLatent},
		{"冷门且窄=退潮", 50, 50, 0.2, QuadRetreat},
	}
	for _, c := range cases {
		got := classSectorQuadrant(store.SectorQuadrantObs{RPS20: c.rps, CrowdPct: c.crowd, Breadth: c.br}, p)
		if got != c.want {
			t.Fatalf("%s: got %s want %s", c.name, got, c.want)
		}
	}
}

// TestSectorQuadrantShadowAttribution 影子阈值能对同一批原始读数判出不同象限（W10.6 归因）。
//
// 归因的语义：obs 表只存原始横截面读数，分类全部由阈值决定 ⇒ 读面拿影子参数重算一遍
// 就能得到"若用新阈值会怎么判"，不需要在表里新增一列（方案要求"只增不改"）。
// 这里同时锁住导出入口与内部实现逐字同形（导出只是包了 fill + 内部函数）。
func TestSectorQuadrantShadowAttribution(t *testing.T) {
	row := store.SectorQuadrantObs{RPS20: 72, CrowdPct: 70, Breadth: 0.60}
	eff := DefaultSectorQuadrantParams() // rps=70 crowd=80 breadth=0.5 ⇒ 进攻
	shadow := SectorQuadrantParams{RpsStrong: 75, CrowdHot: 76, BreadthLine: 0.55, MinMembers: 5, Lambda: 0.5, Mu: 0.2,
		Weights: map[string]float64{QuadOffense: 1, QuadOverheat: 0.5, QuadLatent: 0.3, QuadRetreat: -1}}

	gotEff := ClassifySectorQuadrant(row, eff)
	gotShadow := ClassifySectorQuadrant(row, shadow)
	if gotEff != QuadOffense {
		t.Fatalf("生效阈值分类=%s want %s", gotEff, QuadOffense)
	}
	if gotShadow != QuadLatent {
		t.Fatalf("影子阈值分类=%s want %s（rps 收紧后不再算强势、宽度仍过线 ⇒ 潜伏）", gotShadow, QuadLatent)
	}
	// 导出入口必须与内部实现逐字同形：任一参数集下两者不许分叉。
	for _, p := range []SectorQuadrantParams{eff, shadow} {
		if ClassifySectorQuadrant(row, p) != classSectorQuadrant(row, p) {
			t.Fatalf("导出分类与内部实现分叉: %+v", p)
		}
	}
	// 默认参数不许被 fill 之外的路径改写（影子归因依赖"生效值恒定"）。
	if again := DefaultSectorQuadrantParams(); again.RpsStrong != eff.RpsStrong || again.CrowdHot != eff.CrowdHot || again.BreadthLine != eff.BreadthLine {
		t.Fatalf("DefaultSectorQuadrantParams 不幂等: %+v", again)
	}
}

// TestSectorQuadrantEvaluate 评估能按象限统计、目标函数与手算一致。
func TestSectorQuadrantEvaluate(t *testing.T) {
	p := DefaultSectorQuadrantParams()
	var obs []store.SectorQuadrantObs
	// offense: 三行，fwd5 均为 +0.05（+5%）。overheat/latent/retreat 各三行。
	for i := 0; i < 3; i++ {
		obs = append(obs, mkObs("20260101", "OFF", 85, 40, 0.2, 0.05, 0.01, 0.03))
		obs = append(obs, mkObs("20260101", "HOT", 85, 90, 0.2, 0.02, 0.00, 0.01))
		obs = append(obs, mkObs("20260101", "LAT", 40, 40, 0.8, 0.01, 0.00, 0.01))
		obs = append(obs, mkObs("20260101", "RET", 40, 40, 0.2, -0.02, -0.01, 0.01))
	}
	ev := EvaluateSectorQuadrants(obs, p)
	if ev.Quadrants[QuadOffense].Rows != 3 {
		t.Fatalf("offense rows=%d want 3", ev.Quadrants[QuadOffense].Rows)
	}
	// offense fwd5 均值 = 5.0 百分点。
	if got := ev.Quadrants[QuadOffense].RetMean; got < 4.99 || got > 5.01 {
		t.Fatalf("offense ret=%v want ~5.0", got)
	}
	if got := ev.Quadrants[QuadRetreat].RetMean; got > -1.99 || got < -2.01 {
		t.Fatalf("retreat ret=%v want ~-2.0", got)
	}
	// 目标函数手算：1.0*5 + 0.5*2 + 0.3*1 + (-1.0)*(-2) - 0.5*maxDD + 0.2*tRate。
	// 这里只断言它有限且>0（maxDD/tRate 由路径推出，不手搓魔数）。
	if ev.Objective == 0 || ev.Objective != ev.Objective {
		t.Fatalf("objective=%v 不应为 0/NaN", ev.Objective)
	}
	// offense 做 T 可行率：振幅 3% ≥ 2% ⇒ 全部可行。
	if ev.TRate != 1.0 {
		t.Fatalf("offense t_rate=%v want 1.0", ev.TRate)
	}
}

// TestSectorQuadrantOptimize 搜索恒不劣于基线，且尊重 maxEvals 上限。
func TestSectorQuadrantOptimize(t *testing.T) {
	var obs []store.SectorQuadrantObs
	// 构造一组数据：只有当 breadth 线更低时 latent 才有正收益，其余象限按常态。
	for i := 0; i < 5; i++ {
		obs = append(obs, mkObs("2026010"+string(rune('1'+i)), "OFF", 85, 40, 0.2, 0.04, 0.01, 0.03))
		obs = append(obs, mkObs("2026010"+string(rune('1'+i)), "HOT", 85, 90, 0.2, 0.02, 0.00, 0.01))
		obs = append(obs, mkObs("2026010"+string(rune('1'+i)), "LAT", 40, 40, 0.45, 0.03, 0.00, 0.02))
		obs = append(obs, mkObs("2026010"+string(rune('1'+i)), "RET", 40, 40, 0.2, -0.01, -0.01, 0.01))
	}
	res := OptimizeSectorQuadrant(obs, DefaultSectorQuadrantParams(), 200)
	if res.Best.Objective < res.Baseline.Objective {
		t.Fatalf("best obj %v < baseline %v（搜索只会更好或持平）", res.Best.Objective, res.Baseline.Objective)
	}
	if res.Evals <= 0 || res.Evals > 200 {
		t.Fatalf("evals=%d 超范围", res.Evals)
	}
	// 上限生效：maxEvals=1 时只评估一次。
	one := OptimizeSectorQuadrant(obs, DefaultSectorQuadrantParams(), 1)
	if one.Evals != 1 {
		t.Fatalf("maxEvals=1 时 evals=%d want 1", one.Evals)
	}
}

// TestSectorQuadrantShadowIdempotent 审批写影子参数：首次落盘、二次同候选不再重写。
func TestSectorQuadrantShadowIdempotent(t *testing.T) {
	dir := t.TempDir()
	c := &store.Candidate{ID: 42, Kind: SectorQuadrantKind,
		Params: `{"rps_strong":75,"crowd_hot":85,"breadth_line":0.55,"min_members":5}`}
	if err := ApplySectorQuadrantShadow(dir, c); err != nil {
		t.Fatalf("首次写影子失败: %v", err)
	}
	doc, err := LoadSectorQuadrantShadow(dir)
	if err != nil || doc == nil {
		t.Fatalf("读影子失败: %v", err)
	}
	if doc.CandidateID != 42 || doc.Shadow.RpsStrong != 75 {
		t.Fatalf("影子内容不符: %+v", doc)
	}
	// 记下 mtime/内容，再写一次应保持幂等（不重写）。
	path := SectorQuadrantShadowPath(dir)
	before, _ := os.ReadFile(path)
	if err := ApplySectorQuadrantShadow(dir, c); err != nil {
		t.Fatalf("二次写影子失败: %v", err)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatalf("同候选二次写应幂等，内容被改写")
	}
	// 非象限候选应被拒。
	if err := ApplySectorQuadrantShadow(dir, &store.Candidate{ID: 1, Kind: "factor"}); err == nil {
		t.Fatalf("非 sector_quadrant 候选应报错")
	}
}
