// factor_health_test.go — §FACTOR-LIFECYCLE（2026-12-07）因子级健康度判据单测。
//
// 覆盖方案 §7.4 的五条纯判据/边界用例：
//   - TestFactorHealthStale        连续零信号 ≥ 阈值 → stale
//   - TestFactorHealthKLDrift      基线均匀 + 当前集中 → drift
//   - TestFactorHealthNoBase       首次运行无基线 → 跳过 drift、不 panic
//   - TestFactorHealthHealthy      正常样本 → healthy
//   - TestFactorHealthDoesNotDisable 判 stale 后战法库里 Enabled 仍为 true（只告警不干预）
//
// English: unit tests for the factor-level health judge (§7.4).
package research

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// healthHist 造一段等间隔日读数序列（IR 同值、逐日信号数取给定值）。
// English: helper building an ascending daily history with the given per-day signal counts.
func healthHist(signals []int) []DailyFactorStat {
	out := make([]DailyFactorStat, 0, len(signals))
	for _, n := range signals {
		out = append(out, DailyFactorStat{FactorID: "FlowToday", IR: 0.5, SignalDays: n})
	}
	return out
}

// TestFactorHealthStale 连续 20 日零信号 → stale（方案 §7.4 第一条）。
func TestFactorHealthStale(t *testing.T) {
	sigs := make([]int, 20)
	fh := EvaluateFactorHealth(healthHist(sigs), nil, HealthOpts{})
	if fh.Verdict != "stale" {
		t.Fatalf("连续 20 日零信号应判 stale，实际 %q（zero_days=%d）", fh.Verdict, fh.ZeroSignalDays)
	}
	if fh.ZeroSignalDays != 20 {
		t.Fatalf("尾部零信号天数应为 20，实际 %d", fh.ZeroSignalDays)
	}
	// 边界：19 天零信号（阈值 20）不该判 stale——差一天就是"还没到"，不能提前报警。
	fh19 := EvaluateFactorHealth(healthHist(make([]int, 19)), nil, HealthOpts{})
	if fh19.Verdict == "stale" {
		t.Fatalf("19 日零信号不应判 stale（阈值 20）")
	}
}

// TestFactorHealthKLDrift 基线分布均匀、当前分布集中在少数桶 → KL 超阈值 → drift。
// 注意：样本必须**非零**（零信号会先被判 stale，drift 是第二优先级）。
func TestFactorHealthKLDrift(t *testing.T) {
	// 基线：0..9 天各 5 个信号（均匀）；当前：前 8 天 0、后 2 天各 100（高度集中）。
	baseVals := make([]int, 60)
	for i := range baseVals {
		baseVals[i] = 5
	}
	base := SignalCountsToBase(baseVals)

	cur := make([]int, 10)
	cur[8], cur[9] = 100, 100
	fh := EvaluateFactorHealth(healthHist(cur), base, HealthOpts{})
	if fh.Verdict != "drift" {
		t.Fatalf("当前分布高度集中应判 drift，实际 %q（kl=%.4f）", fh.Verdict, fh.KLDrift)
	}
	if fh.KLDrift <= defaultKLThreshold {
		t.Fatalf("KL 应超阈值 %.2f，实际 %.4f", defaultKLThreshold, fh.KLDrift)
	}
	// 负锁：分布与基线同形时不该判 drift（否则这条规则会天天响）。
	sameShape := make([]int, 10)
	for i := range sameShape {
		sameShape[i] = 5
	}
	if got := EvaluateFactorHealth(healthHist(sameShape), base, HealthOpts{}); got.Verdict != "healthy" {
		t.Fatalf("与基线同分布应判 healthy，实际 %q（kl=%.4f）", got.Verdict, got.KLDrift)
	}
}

// TestFactorHealthCrowded 信号量足够但高度集中在少数几天 → crowded。
// 同时锁最小样本闸的反面：信号总量低于 minCrowdingSamples 时同样形状**不判** crowded。
func TestFactorHealthCrowded(t *testing.T) {
	// 10 天里前两天各 5 个信号（总 10，占比 0.5/0.5，HHI=0.5）；尾部 8 天零信号未到 stale 阈值。
	sigs := make([]int, 10)
	sigs[0], sigs[1] = 5, 5
	fh := EvaluateFactorHealth(healthHist(sigs), nil, HealthOpts{})
	if fh.Verdict != "crowded" {
		t.Fatalf("信号集中在两天应判 crowded，实际 %q（crowding=%.3f）", fh.Verdict, fh.Crowding)
	}
	// 同样形状但总量 4（低于最小样本闸）→ 弃权，不许判 crowded。
	small := make([]int, 10)
	small[0], small[1] = 2, 2
	if got := EvaluateFactorHealth(healthHist(small), nil, HealthOpts{}); got.Verdict == "crowded" {
		t.Fatalf("样本不足（总量 4）不应判 crowded，实际 crowding=%.3f", got.Crowding)
	}
}

// TestFactorHealthNoBase 首次运行没有基线（base=nil）→ 跳过 KL 判据、不 panic、只判 stale/healthy。
func TestFactorHealthNoBase(t *testing.T) {
	sigs := []int{3, 4, 5, 6, 7}
	fh := EvaluateFactorHealth(healthHist(sigs), nil, HealthOpts{})
	if fh.KLDrift != 0 {
		t.Fatalf("无基线时 KLDrift 应为 0（跳过判据），实际 %.4f", fh.KLDrift)
	}
	if fh.Verdict != "healthy" {
		t.Fatalf("正常样本无基线应判 healthy，实际 %q", fh.Verdict)
	}
	// 空历史：没有可判对象，返回中性 healthy（不是 stale——"没数据"与"有数据但没信号"是两件事）。
	if got := EvaluateFactorHealth(nil, nil, HealthOpts{}); got.Verdict != "healthy" {
		t.Fatalf("空历史应返回中性 healthy，实际 %q", got.Verdict)
	}
	// 全零基线同样不算基线：那会退化成"把因子复活读成漂移"（SignalCountsToBase 必须给 nil）。
	if base := SignalCountsToBase(make([]int, 60)); base != nil {
		t.Fatalf("全零基线应返回 nil（跳过 drift），实际 %v", base)
	}
}

// TestFactorHealthHealthy 正常样本 → healthy，且 IR 窗口均值/斜率读数符合输入。
func TestFactorHealthHealthy(t *testing.T) {
	hist := make([]DailyFactorStat, 10)
	for i := range hist {
		hist[i] = DailyFactorStat{FactorID: "Mom20", IR: 0.2, SignalDays: 4}
	}
	fh := EvaluateFactorHealth(hist, nil, HealthOpts{})
	if fh.Verdict != "healthy" {
		t.Fatalf("平稳正常样本应判 healthy，实际 %q", fh.Verdict)
	}
	if fh.FactorID != "Mom20" {
		t.Fatalf("FactorID 应取自首条样本，实际 %q", fh.FactorID)
	}
	if diff := fh.IRWindow - 0.2; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("IRWindow 应为 0.2，实际 %.6f", fh.IRWindow)
	}
	if fh.IRSlope > 1e-9 || fh.IRSlope < -1e-9 {
		t.Fatalf("IR 恒定时斜率应为 0，实际 %.6f", fh.IRSlope)
	}
}

// TestFactorHealthDoesNotDisable 健康度判 stale 后，战法库里的 Enabled 仍然为 true。
// 这条锁的是"只告警不干预"：健康度一旦偷偷改启用状态，就等于用一条读数腿关掉实盘战法。
func TestFactorHealthDoesNotDisable(t *testing.T) {
	dir := t.TempDir()
	entry := AppliedFactorEntry{
		ID: "fac_1", Name: "因子战法#1", Enabled: true, CandID: 1,
		Factors: []string{"FlowToday"},
	}
	raw, err := json.Marshal([]AppliedFactorEntry{entry})
	if err != nil {
		t.Fatalf("marshal applied: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "applied_factors.json"), raw, 0o644); err != nil {
		t.Fatalf("write applied: %v", err)
	}
	// 判 stale。
	if got := EvaluateFactorHealth(healthHist(make([]int, 30)), nil, HealthOpts{}); got.Verdict != "stale" {
		t.Fatalf("前置条件失败：应判 stale，实际 %q", got.Verdict)
	}
	// 复读战法库：Enabled 必须原样为 true（健康度没有写口，这条锁防未来有人加写口）。
	entries, err := ListAppliedFactorRules(dir)
	if err != nil {
		t.Fatalf("ListAppliedFactorRules: %v", err)
	}
	if len(entries) != 1 || !entries[0].Enabled {
		t.Fatalf("健康度不得改战法启用状态，实际 %+v", entries)
	}
}
