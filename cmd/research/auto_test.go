// §2026-09-05 多轮发现 + 护栏分级 + 参数快照 + 去重的命令层自动化测试。
// 覆盖：resolveFactorPool 风格子池、护栏分级、组合判等/近似判等、
// 候选龄期计算、--since 回填候选选择。
// English: automated tests for the multi-round discovery command layer —
// style-pool resolution, guard tiering, combo equality, candidate age, since-backfill selection.
package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/factor"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

// openTestDB 临时研究库（含 research_candidates 建表与 guard/params 迁移）。
// English: opens a temporary research DB (schema + guard/params migration applied).
func openTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "research.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// TestResolveFactorPool 风格子池解析：显式列表优先；""/all=全池；组合名展开且去重。
func TestResolveFactorPool(t *testing.T) {
	if got := resolveFactorPool("EP_ttm,Mom20", ""); len(got) != 2 || got[0] != "EP_ttm" || got[1] != "Mom20" {
		t.Errorf("显式列表应原样返回: %v", got)
	}
	if got := resolveFactorPool("", ""); got != nil {
		t.Errorf("空池应返回 nil（全池兜底），实际 %v", got)
	}
	if got := resolveFactorPool("", "all"); got != nil {
		t.Errorf("all 池应返回 nil（全池兜底），实际 %v", got)
	}
	// mom_liq = 动量 + 流动性 大类并集（去重）
	momliq := resolveFactorPool("", "mom_liq")
	if len(momliq) == 0 {
		t.Fatal("mom_liq 池不应为空")
	}
	seen := map[string]bool{}
	for _, id := range momliq {
		d, ok := factor.Get(id)
		if !ok {
			t.Errorf("池内含未注册因子 %s", id)
		}
		if d.Cat != factor.CatMomentum && d.Cat != factor.CatLiquidity {
			t.Errorf("%s 不属于动量/流动性大类", id)
		}
		if seen[id] {
			t.Errorf("池内因子重复: %s", id)
		}
		seen[id] = true
	}
	// 单一大类名（value）应只含估值类
	val := resolveFactorPool("", "value")
	for _, id := range val {
		if d, ok := factor.Get(id); ok && d.Cat != factor.CatValue {
			t.Errorf("%s 不属于估值大类", id)
		}
	}
}

// TestFactorGuardTier C2 护栏分级边界：strong ≥ guardStrong；standard ≥ minIR；weak ≥ guardWeak；否则 reject。
func TestFactorGuardTier(t *testing.T) {
	cases := []struct {
		outIR, strong, standard, weak float64
		want                          string
	}{
		{0.5, 0.45, 0.3, 0.2, "strong"},
		{0.45, 0.45, 0.3, 0.2, "strong"},
		{0.35, 0.45, 0.3, 0.2, "standard"},
		{0.3, 0.45, 0.3, 0.2, "standard"},
		{0.25, 0.45, 0.3, 0.2, "weak"},
		{0.2, 0.45, 0.3, 0.2, "weak"},
		{0.1, 0.45, 0.3, 0.2, "reject"},
	}
	for _, tc := range cases {
		if got := factorGuardTier(tc.outIR, tc.strong, tc.standard, tc.weak); got != tc.want {
			t.Errorf("factorGuardTier(%.2f)=%s, want %s", tc.outIR, got, tc.want)
		}
	}
}

// TestComboEquality 组合判等：乱序 JSON 数组也应判等；不同组合/坏 JSON 判不等。
func TestComboEquality(t *testing.T) {
	if !comboEqual([]string{"Mom20", "Brk60"}, `["Brk60","Mom20"]`) {
		t.Error("乱序组合应判等")
	}
	if comboEqual([]string{"Mom20", "Brk60"}, `["Brk60","Mom21"]`) {
		t.Error("不同组合不应判等")
	}
	if comboEqual([]string{"Mom20"}, `not-json`) {
		t.Error("坏 JSON 不应判等")
	}
	if comboKey([]string{"b", "a"}) != comboKey([]string{"a", "b"}) {
		t.Error("comboKey 应排序不敏感")
	}
}

// TestCandidateAgeDays 候选龄期解析：完整时间戳/纯日期/YYYYMMDD/坏值回退 0。
func TestCandidateAgeDays(t *testing.T) {
	if candidateAgeDays("") != 0 {
		t.Error("空串应回退 0")
	}
	if candidateAgeDays("garbage") != 0 {
		t.Error("坏格式应回退 0")
	}
	if d := candidateAgeDays(time.Now().Format("2006-01-02 15:04:05")); d < 0 || d >= 1 {
		t.Errorf("刚创建的候选龄期应 <1 天，实际 %.2f", d)
	}
	if candidateAgeDays("20200101") <= 0 {
		t.Error("2020 年候选龄期应 > 0 天")
	}
}

// TestFactorCandidatesForBackfill 回填候选选择：
// --since 只取当日以来全部 proposed factor 候选（升序）；--id 单条优先。
func TestFactorCandidatesForBackfill(t *testing.T) {
	db := openTestDB(t)
	oldF, _ := json.Marshal([]string{"EP_ttm"})
	w, _ := json.Marshal(map[string]float64{"EP_ttm": 1})
	oldID, err := db.SaveCandidate(&store.Candidate{
		Kind: "factor", Status: store.CandProposed, Guard: "standard",
		Factors: string(oldF), Weights: string(w), IR: 0.3, Horizon: 5,
	})
	if err != nil {
		t.Fatalf("保存旧候选: %v", err)
	}
	// 新候选把 created_at 明确改成"当天"（SaveCandidate 默认取 now）
	newF, _ := json.Marshal([]string{"Mom20"})
	newID, err := db.SaveCandidate(&store.Candidate{
		Kind: "factor", Status: store.CandProposed, Guard: "strong",
		Factors: string(newF), Weights: string(w), IR: 0.5, Horizon: 5,
		CreatedAt: "2026-09-05 16:00:00",
	})
	if err != nil {
		t.Fatalf("保存新候选: %v", err)
	}

	// --since 今日 → 两条（old 的 CreatedAt 是 SaveCandidate 写入的真实 now，>= 今日字面前缀）
	sinceCands, err := factorCandidatesForBackfill(db, 0, "20260905")
	if err != nil || len(sinceCands) != 2 {
		t.Fatalf("since 应回填 2 条, got %d err=%v", len(sinceCands), err)
	}
	if sinceCands[0].ID != oldID || sinceCands[1].ID != newID {
		t.Errorf("since 结果应按 id 升序（old<new）: %+v", ids(sinceCands))
	}
	// --id 单条优先于 since
	single, err := factorCandidatesForBackfill(db, newID, "20260905")
	if err != nil || len(single) != 1 || single[0].ID != newID {
		t.Errorf("--id 应返回单条新候选, got %+v err=%v", single, err)
	}
	// 缺省 → 最近一条 proposed factor
	latest, err := factorCandidatesForBackfill(db, 0, "")
	if err != nil || len(latest) != 1 || latest[0].ID != newID {
		t.Errorf("缺省应取最近一条, got %+v err=%v", latest, err)
	}
}

// TestBatchBacktestParallelBoundaries §BATCH-BT-PARALLEL（2026-11-29）：并发只在夜间
// --since 批量候选上生效，请求值硬钳 1..2；候选 ID 去重保序，防同 ID 撕裂 reason 回填。
func TestBatchBacktestParallelBoundaries(t *testing.T) {
	cases := []struct {
		name             string
		since            string
		count, requested int
		want             int
	}{
		{"手动单条不并发", "", 1, 2, 1},
		{"批量但只有一条", "20261129", 1, 2, 1},
		{"批量两条并发2", "20261129", 2, 2, 2},
		{"请求超大钳到3", "20261129", 5, 99, 3},
		{"请求4钳到3", "20261129", 5, 4, 3},
		{"请求零回落1", "20261129", 5, 0, 1},
		{"请求负数回落1", "20261129", 5, -3, 1},
	}
	for _, tc := range cases {
		if got := effectiveBacktestConcurrency(tc.since, tc.count, tc.requested); got != tc.want {
			t.Errorf("%s: got %d want %d", tc.name, got, tc.want)
		}
	}
	u := uniqueCandidates([]store.Candidate{{ID: 3}, {ID: 1}, {ID: 3}, {ID: 2}})
	if len(u) != 3 || u[0].ID != 3 || u[1].ID != 1 || u[2].ID != 2 {
		t.Errorf("uniqueCandidates 应保序去重为 3/1/2, got %+v", ids(u))
	}
}

// ids 提取候选 ID 列表（集合比对用）。
func ids(cs []store.Candidate) []int64 {
	out := make([]int64, len(cs))
	for i := range cs {
		out[i] = cs[i].ID
	}
	return out
}

// TestBuildPatternCandidateStoresZeroAvgExcess §PATTERN-CAND-CARD（2026-12-22）：
// 形态发现入库写端口径——发现期前瞻超额只落 Metric 与 reason，avg_excess 恒为 0
// （缺测哨兵），绝不借 avg_excess 冒充回测超额；回读落库后字段不漂移。
func TestBuildPatternCandidateStoresZeroAvgExcess(t *testing.T) {
	p := research.Pattern{
		Name: "回调缩量多头",
		Conds: []research.PatternCond{
			{Factor: "Drawdown20", Min: 0.15, Max: 0.30},
			{Factor: "VolShrink", Min: 0, Max: 0.60},
			{Factor: "BullAlign", Min: 1, Max: 1},
		},
		Horizon: 5, Triggers: 62, Excess: 0.039236, HitRate: 0.50, SampleOut: 0.1693,
	}
	c := buildPatternCandidate(p, "20230801", "20261222", 5, 20, 0.01, 0.7)
	if c.Kind != "pattern" || c.Status != "proposed" || c.Guard != "standard" {
		t.Fatalf("候选基础字段异常: %+v", c)
	}
	if c.Metric != p.Excess {
		t.Fatalf("Metric 应保留发现期超额 %.6f, got %.6f", p.Excess, c.Metric)
	}
	if c.AvgExcess != 0 {
		t.Fatalf("发现入库 AvgExcess 必须为 0（缺测哨兵）, got %.6f", c.AvgExcess)
	}
	if c.IR != 0 || c.Horizon != 5 {
		t.Fatalf("IR/horizon 异常: IR=%v horizon=%d", c.IR, c.Horizon)
	}
	for _, tok := range []string{"触发=62", "超额=0.0392", "命中率=0.50", "样本外超额=0.1693"} {
		if !strings.Contains(c.Reason, tok) {
			t.Fatalf("reason 缺证据 %q: %s", tok, c.Reason)
		}
	}
	if !strings.Contains(c.Params, "20230801") || c.Fidelity != store.FidelityDailyKApprox {
		t.Fatalf("参数快照/输入保真水印异常: params=%s fidelity=%s", c.Params, c.Fidelity)
	}
	db := openTestDB(t)
	id, err := db.SaveCandidate(c)
	if err != nil || id <= 0 {
		t.Fatalf("SaveCandidate: id=%d err=%v", id, err)
	}
	got, err := db.CandidateByID(id)
	if err != nil || got == nil {
		t.Fatalf("回读候选失败: %v", err)
	}
	if got.AvgExcess != 0 || got.Metric != p.Excess {
		t.Fatalf("落库字段漂移: metric=%.6f avg_excess=%.6f", got.Metric, got.AvgExcess)
	}
}
