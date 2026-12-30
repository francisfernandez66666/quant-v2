// mte_test.go §TQ-MTE-CONTROL（2026-12-30）：有效试验数/单调高水位/密封一次性/DSR 概率。
// English: unit tests for multiple-testing control helpers.
package research

import (
	"math"
	"path/filepath"
	"sync"
	"testing"

	"quant-trading-v2/internal/store"
)

// TestEffectiveTrialsEffectiveRank 独立矩阵 N_eff≈N、全相关矩阵 N_eff≈1、排列不变、
// NaN 列 inner-join 丢弃（不补 0）。
func TestEffectiveTrialsEffectiveRank(t *testing.T) {
	indep := [][]float64{
		{1, 1, 1, 1, -1, -1, -1, -1},
		{1, -1, 1, -1, 1, -1, 1, -1},
		{1, 1, -1, -1, -1, -1, 1, 1},
		{1, -1, -1, 1, -1, 1, 1, -1},
	}
	if n, ok := EffectiveTrials(indep, 4, EvidenceVarianceFloor); !ok || n != 4 {
		t.Fatalf("独立矩阵 N_eff=%d ok=%v 期望 4,true", n, ok)
	}
	// 全相关（四行完全相同）。
	same := [][]float64{
		{1, -1, 1, -1, 1, -1, 1, -1},
		{1, -1, 1, -1, 1, -1, 1, -1},
		{1, -1, 1, -1, 1, -1, 1, -1},
		{1, -1, 1, -1, 1, -1, 1, -1},
	}
	if n, ok := EffectiveTrials(same, 4, EvidenceVarianceFloor); !ok || n != 1 {
		t.Fatalf("全相关矩阵 N_eff=%d ok=%v 期望 1,true", n, ok)
	}
	// 排列不变。
	perm := [][]float64{indep[2], indep[0], indep[3], indep[1]}
	if n, ok := EffectiveTrials(perm, 4, EvidenceVarianceFloor); !ok || n != 4 {
		t.Fatalf("排列后 N_eff=%d ok=%v 期望 4,true", n, ok)
	}
	// 日期 inner-join：第一列注入 NaN 后应与显式去掉该列的矩阵结果一致（不补 0）。
	withNaN := make([][]float64, len(indep))
	trimmed := make([][]float64, len(indep))
	for i := range indep {
		row := append([]float64{}, indep[i]...)
		row[0] = math.NaN()
		withNaN[i] = row
		trimmed[i] = append([]float64{}, indep[i][1:]...)
	}
	n1, ok1 := EffectiveTrials(withNaN, 4, EvidenceVarianceFloor)
	n2, ok2 := EffectiveTrials(trimmed, 4, EvidenceVarianceFloor)
	if !ok1 || !ok2 || n1 != n2 {
		t.Fatalf("NaN inner-join N_eff=%d ok=%v 与显式裁剪 N_eff=%d ok=%v 不一致", n1, ok1, n2, ok2)
	}
	// 重叠样本不足：只剩 1 列。
	short := [][]float64{{1}, {2}, {3}, {4}}
	if _, ok := EffectiveTrials(short, 4, EvidenceVarianceFloor); ok {
		t.Fatal("样本不足应返回 ok=false")
	}
}

// TestEffectiveTrialsVarianceFloorRejectsDilution 低方差 trial 被 floor 拒绝，
// floor 非法/<=0 亦拒绝（不得由观测自行调低）。
func TestEffectiveTrialsVarianceFloorRejectsDilution(t *testing.T) {
	base := []float64{1, -1, 1, -1, 1, -1, 1, -1}
	tiny := make([]float64, len(base))
	for i := range base {
		tiny[i] = base[i] * 1e-6
	}
	rows := [][]float64{base, tiny}
	if _, ok := EffectiveTrials(rows, 2, EvidenceVarianceFloor); ok {
		t.Fatal("低方差 trial 应被 variance floor 拒绝")
	}
	// floor 过低时通过，但 floor<=0 必须拒绝。
	if _, ok := EffectiveTrials(rows, 2, 1e-12); !ok {
		t.Fatal("floor 低于方差时应通过")
	}
	if _, ok := EffectiveTrials(rows, 2, 0); ok {
		t.Fatal("vFloor<=0 应拒绝")
	}
	if _, ok := EffectiveTrials(rows, 2, -0.1); ok {
		t.Fatal("vFloor<0 应拒绝")
	}
}

// TestMonotonicHighWaterNeverDecreases 初始 base 固定、5 轮 bar 单调不减、每轮 step cap 生效。
func TestMonotonicHighWaterNeverDecreases(t *testing.T) {
	if EvidenceHighWaterBaseBar < 0 || EvidenceHighWaterBaseBar <= 0 {
		t.Fatalf("base bar 非法: %v", EvidenceHighWaterBaseBar)
	}
	obs := []float64{0.60, 0.50, 0.70, 0.65, 0.95}
	bar := EvidenceHighWaterBaseBar
	prev := bar
	for i, o := range obs {
		next := MonotonicHighWater(bar, o, 0.10)
		if next < bar-1e-12 {
			t.Fatalf("第 %d 轮高水位回退: %.6f < %.6f", i, next, bar)
		}
		if next > bar+0.10+1e-12 {
			t.Fatalf("第 %d 轮超出 step cap: %.6f > %.6f+0.10", i, next, bar)
		}
		bar = next
		_ = prev
	}
	if math.Abs(MonotonicHighWater(math.NaN(), 0.2, 0.1)-EvidenceHighWaterBaseBar) > 1e-12 {
		t.Fatal("NaN prevBar 应回落固定 base")
	}
	if math.Abs(MonotonicHighWater(0.8, math.NaN(), 0.1)-0.8) > 1e-12 {
		t.Fatal("NaN observed 不应改变高水位")
	}
}

// TestSealedOOSBurnedOnceCAS 同合同并发两次占 nonce 仅一个成功；失败后 pending 禁二次取分；
// receipt 签名/hash 不匹配拒绝；记录回执后同 set 再次写入冲突。
func TestSealedOOSBurnedOnceCAS(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	contract := "contract-cas"
	var wg sync.WaitGroup
	results := make([]bool, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ok, cerr := db.ClaimSealedEvaluation(contract, "2026-12-30 10:00:00")
			results[idx] = ok
			errs[idx] = cerr
		}(i)
	}
	wg.Wait()
	success := 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("ClaimSealedEvaluation err: %v", errs[i])
		}
		if results[i] {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("并发占 nonce 成功次数=%d 期望 1", success)
	}
	st, err := db.GetMTEState(contract)
	if err != nil || st == nil || st.SealedStatus != "pending" {
		t.Fatalf("占用后状态应为 pending: %+v err=%v", st, err)
	}
	req := SealedRequest{
		SealedSetID: "set-1", ResearchContractID: contract,
		SpecManifestHash: "manifest-1", DatasetHash: "dataset-1",
	}
	if ok, why := SealedOOSBurnedOnce(nil, req); !ok || why != "" {
		t.Fatalf("首次请求应允许: ok=%v why=%q", ok, why)
	}
	prior := &SealedReceipt{
		SealedSetID: "set-1", ResearchContractID: contract,
		SpecManifestHash: "manifest-1", DatasetHash: "dataset-1",
	}
	if ok, why := SealedOOSBurnedOnce(prior, req); ok || why != "sealed_oos_burned" {
		t.Fatalf("已消费 set 应拒绝: ok=%v why=%q", ok, why)
	}
	badHash := *prior
	badHash.DatasetHash = "dataset-other"
	if ok, why := SealedOOSBurnedOnce(&badHash, req); ok || why != "sealed_receipt_mismatch" {
		t.Fatalf("hash 不匹配应拒绝: ok=%v why=%q", ok, why)
	}
	row := store.SealedReceiptRow{
		SealedSetID: "set-1", ResearchContractID: contract,
		SpecManifestHash: "manifest-1", DatasetHash: "dataset-1",
		SealedPass: true, EvaluatedAt: "2026-12-30 10:05:00",
	}
	if err := db.RecordSealedReceipt(row, "2026-12-30 10:05:00"); err != nil {
		t.Fatalf("RecordSealedReceipt: %v", err)
	}
	if err := db.RecordSealedReceipt(row, "2026-12-30 10:06:00"); err != store.ErrSealedSetConsumed {
		t.Fatalf("重复 sealed_set_id 应冲突: %v", err)
	}
}

// TestDSRProbabilityRecomputedWithNEff DSR 以有效秩重算为 probability，与 DeflatedIRFull IR 尺度不混用。
func TestDSRProbabilityRecomputedWithNEff(t *testing.T) {
	p1 := DSRProbabilityFromNEff(2.5, 1, 80, 0, 3)
	p4 := DSRProbabilityFromNEff(2.5, 4, 80, 0, 3)
	if math.Abs(p1-0.993790334674) > 1e-6 {
		t.Fatalf("N_eff=1 DSR 概率=%.12f", p1)
	}
	if !(p1 > p4) {
		t.Fatalf("N_eff 增大应降低 DSR 概率: p1=%.6f p4=%.6f", p1, p4)
	}
	ir := DeflatedIRFull(2.5, 1, 80, 0, 3)
	if math.Abs(ir-2.5) > 1e-9 {
		t.Fatalf("DeflatedIRFull 仍应为 IR 尺度: %v", ir)
	}
	if ir == p1 {
		t.Fatal("IR 与 probability 不可混用")
	}
	// 有限值/边界。
	if DSRProbabilityFromNEff(math.NaN(), 1, 80, 0, 3) != 0 {
		t.Fatal("NaN Sharpe 概率应为 0")
	}
}
