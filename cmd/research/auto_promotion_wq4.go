// auto_promotion_wq4.go — WQ4 / §493 预注册试验账本、事件 PIT 守门与 paper 净收益样本。
// 从 auto.go 拆出同包辅助函数（巨型文件冻结门禁要求 auto.go 不超过 2000 行），不改语义。
package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

// specCurveRepoPath 从仓库根或子目录（go test 的工作目录）定位规格文件。
func specCurveRepoPath(rel string) string {
	for _, base := range []string{".", "..", "../..", "../../.."} {
		cand := filepath.Join(base, rel)
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return filepath.Join(".", rel)
}

// specCurveManifest 读取受跟踪规格 manifest（唯一真源）。
func specCurveManifest() (research.SpecManifest, []byte, error) {
	var man research.SpecManifest
	raw, err := os.ReadFile(specCurveRepoPath(filepath.Join("scripts", "research", "spec_curve_manifest_v1.json")))
	if err != nil {
		return man, nil, err
	}
	if err := json.Unmarshal(raw, &man); err != nil || len(man.Specs) == 0 {
		return man, raw, fmt.Errorf("manifest 解析失败或空规格: %v", err)
	}
	return man, raw, nil
}

// specCurveIdentities 生成稳定的 dataset/code 身份哈希（WQ4 / §493）。
// dataset 身份由实际股票池 + 起止日 + 目标构成；code 身份覆盖 manifest 与执行源码，
// 任何一项变动都会令预注册身份变化，而不是用结果条数冒充数据集指纹。
func specCurveIdentities(codes []string, start, end, metric, foldsHash string) (string, string) {
	sorted := append([]string(nil), codes...)
	sort.Strings(sorted)
	dsInput := strings.Join(sorted, ",") + "|" + start + "|" + end + "|" + metric + "|folds=" + foldsHash
	dsHash := fmt.Sprintf("%x", sha256.Sum256([]byte(dsInput)))
	h := sha256.New()
	// WQ4 / §493：代码身份覆盖 manifest 与发现执行链的核心源码（不是只哈希 manifest 字节）。
	for _, rel := range []string{
		filepath.Join("scripts", "research", "spec_curve_manifest_v1.json"),
		filepath.Join("cmd", "research", "auto.go"),
		filepath.Join("cmd", "research", "auto_promotion_wq4.go"),
		filepath.Join("internal", "research", "windowed.go"),
		filepath.Join("internal", "research", "discover.go"),
	} {
		if raw, err := os.ReadFile(specCurveRepoPath(rel)); err == nil {
			h.Write(raw)
		}
	}
	return dsHash, fmt.Sprintf("%x", h.Sum(nil))
}

// specCurveFoldsHash 折叠/留出/前瞻与 purge/embargo 口径指纹（预注册身份分量）。
func specCurveFoldsHash(opts research.DiscoverOpts) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf(
		"split=%.4f|wf=%s|train=%d|test=%d|step=%d|purge=%d|embargo=%d|horizon=%d",
		opts.SplitPct, opts.WFPolicy, opts.TrainDays, opts.TestDays, opts.StepDays,
		opts.PurgeDays, opts.EmbargoDays, opts.Horizon))))
}

// lockSpecCurveTrialSpecs 在执行发现**之前**锁定全量试验规格并返回契约 ID（WQ4 / §493）。
func lockSpecCurveTrialSpecs(db *store.DB, codes []string, start, end, metric, foldsHash string) string {
	// 先读规格清单；清单不可读则不得假装已经预注册。
	man, raw, err := specCurveManifest()
	if err != nil {
		// 规格清单不可读时禁止进入发现，返回空契约让调用方诚实跳过预注册。
		log.Printf("§TQ-SPEC-CURVE manifest 缺失（跳过预注册）: %v", err)
		return ""
	}
	dsHash, codeSHA := specCurveIdentities(codes, start, end, metric, foldsHash)
	// A contract is immutable: changed dataset/code/fold inputs must create a new
	// contract, not collide with yesterday's locked specs under the same manifest version.
	manifestHash := sha256.Sum256(raw)
	contractInput := strings.Join([]string{
		man.ManifestVersion, dsHash, codeSHA, foldsHash, fmt.Sprintf("%x", manifestHash),
	}, "|")
	contractHash := sha256.Sum256([]byte(contractInput))
	contract := fmt.Sprintf("spec-curve-%s-%x", man.ManifestVersion, contractHash)
	specs := make([]store.TrialSpec, 0, len(man.Specs))
	lockedAt := cntime.Now().Format("2006-01-02 15:04:05")
	// 按 manifest 全量装配预注册规格：dataset/code 身份均已固定，发现前一次性锁定。
	for _, sp := range man.Specs {
		axes, _ := json.Marshal(sp.SpecAxes)
		specs = append(specs, store.TrialSpec{
			ResearchContractID: contract,
			SpecHash:           fmt.Sprintf("%x", sha256.Sum256([]byte(sp.SpecID+"|"+string(axes)))),
			DatasetHash:        dsHash,
			CodeSHA:            codeSHA,
			FoldsHash:          foldsHash,
			AxesJSON:           string(axes),
			LockedAt:           lockedAt,
		})
	}
	// 写入 append-only 试验规格账本；失败只留痕，不静默声称已预注册。
	if err := db.LockTrialSpecs(contract, specs, lockedAt); err != nil {
		log.Printf("§TQ-SPEC-CURVE trial ledger 预注册跳过: %v", err)
		return ""
	}
	_ = raw
	log.Printf("§TQ-SPEC-CURVE 执行前锁定 %d 项试验规格 contract=%s dataset=%s code=%s",
		len(specs), contract, dsHash[:12], codeSHA[:12])
	return contract
}

// appendSpecCurveTrialResults WQ4 / §493：为完整预注册规格集合追加试验结果。
// 发现链默认只执行 baseline（specs[0]）：本函数绝不把第 i 条结果冒充第 i 个规格，
// 而是把所有实际结果归到 baseline 规格（trial_id 带结果指纹区分），其余规格显式写
// unavailable；每条实际结果落可复算工件并写 sha256 指纹与相对引用。
func appendSpecCurveTrialResults(db *store.DB, contract string, results []research.DiscoverResult, specs []research.SpecPoint, day string) {
	if contract == "" || len(specs) == 0 {
		return
	}
	created := cntime.Now().Format("2006-01-02 15:04:05")
	baseline := specs[0]
	baselineAxes, _ := json.Marshal(baseline.AxisValues)
	baselineHash := fmt.Sprintf("%x", sha256.Sum256([]byte(baseline.SpecID + "|" + string(baselineAxes))))
	baseDir := filepath.Join(research.ResolveDataDir(), "research_trials", contract)
	writeArtifact := func(trialID string, payload map[string]any) (string, string) {
		b, err := json.Marshal(payload)
		if err != nil {
			return "", ""
		}
		hash := fmt.Sprintf("%x", sha256.Sum256(b))
		rel := filepath.Join("research_trials", contract, trialID+".json")
		if err := os.MkdirAll(baseDir, 0o755); err != nil {
			return hash, ""
		}
		if err := os.WriteFile(filepath.Join(baseDir, trialID+".json"), b, 0o644); err != nil {
			return hash, ""
		}
		return hash, rel
	}
	for _, r := range results {
		// DiscoverResult 未暴露逐日回报流；工件只登记可复算的汇总指标向量与试验计数，
		// 不伪造日频 return vector（DSR/PBO 的日频输入缺口保留为诚实边界）。
		vector := []float64{r.OutsampleIR, r.GenExcess, r.GenT, r.ICMean, r.IR,
			float64(r.NDays), float64(r.Trials), float64(r.PBOConsistent), float64(r.PBOTotal)}
		status := "ok"
		if len(r.Factors) == 0 {
			status = "failed"
		}
		vBytes, _ := json.Marshal(vector)
		vid := fmt.Sprintf("%x", sha256.Sum256(append(append([]byte{}, vBytes...), []byte(strings.Join(r.Factors, ","))...)))
		contractTag := strings.TrimPrefix(contract, "spec-curve-")
		trialID := fmt.Sprintf("%s#%s#%s#%s", baseline.SpecID, contractTag, day, vid[:12])
		payload := map[string]any{
			"kind": "discovery_metric_vector_v1", "contract": contract,
			"spec_id": baseline.SpecID, "spec_hash": baselineHash, "trial_id": trialID,
			"day": day, "status": status, "vector": vector,
			"factors": r.Factors, "directions": r.Directions, "weights": r.Weights,
			"trials": r.Trials, "pbo_consistent": r.PBOConsistent, "pbo_total": r.PBOTotal,
			"reason": r.Reason,
		}
		vHash, ref := writeArtifact(trialID, payload)
		if err := db.AppendTrialResult(store.TrialResult{
			TrialID:            trialID,
			ResearchContractID: contract,
			SpecHash:           baselineHash,
			ReturnVectorHash:   vHash,
			Status:             status,
			CreatedAt:          created,
			ArtifactRef:        ref,
		}); err != nil {
			log.Printf("§TQ-SPEC-CURVE trial result 入账跳过 %s: %v", trialID, err)
		}
	}
	// 未在本轮执行的规格显式记 unavailable，不静默从账本消失。
	for _, sp := range specs[1:] {
		axes, _ := json.Marshal(sp.AxisValues)
		specHash := fmt.Sprintf("%x", sha256.Sum256([]byte(sp.SpecID + "|" + string(axes))))
		contractTag := strings.TrimPrefix(contract, "spec-curve-")
		trialID := fmt.Sprintf("%s#%s#%s", sp.SpecID, contractTag, day)
		unavailHash := fmt.Sprintf("%x", sha256.Sum256([]byte("unavailable|" + sp.SpecID + "|" + day)))
		if err := db.AppendTrialResult(store.TrialResult{
			TrialID:            trialID,
			ResearchContractID: contract,
			SpecHash:           specHash,
			ReturnVectorHash:   unavailHash,
			Status:             "unavailable",
			CreatedAt:          created,
		}); err != nil {
			log.Printf("§TQ-SPEC-CURVE unavailable 试验结果入账跳过 %s: %v", trialID, err)
		}
	}
}

// emitSpecCurveSnapshot §TQ-SPEC-CURVE（2026-12-30）：输出规格曲线只读快照（不改候选落库/排序）。
// WQ4：规格预注册已前移到发现之前，这里只展示分布并补齐实际试验结果入账。
func emitSpecCurveSnapshot(db *store.DB, results []research.DiscoverResult, contract string) {
	man, raw, err := specCurveManifest()
	if err != nil {
		log.Printf("§TQ-SPEC-CURVE manifest 缺失（跳过 spec_curve 快照）: %v", err)
		return
	}
	expected := make([]string, 0, len(man.Specs))
	points := make([]research.SpecPoint, 0, len(man.Specs))
	day := cntime.DayCompactOf(cntime.Now())
	for i, sp := range man.Specs {
		expected = append(expected, sp.SpecID)
		pt := research.SpecPoint{SpecID: sp.SpecID, AxisValues: sp.SpecAxes, Status: "unavailable", UnavailableReason: "not_evaluated_in_this_run"}
		if i == 0 && len(results) > 0 {
			pt.Status = "ok"
			pt.NetSharpe = results[0].OutsampleIR
			pt.NetExcess = results[0].GenExcess
			pt.TrialID = fmt.Sprintf("%s#%s", sp.SpecID, day)
		}
		points = append(points, pt)
	}
	report, ok := research.SpecCurve(points, expected)
	payload := map[string]any{
		"spec_curve": report, "spec_curve_ok": ok,
		"spec_manifest_hash": fmt.Sprintf("%x", sha256.Sum256(raw)),
	}
	if b, err := json.Marshal(payload); err == nil {
		fmt.Printf("SPEC_CURVE:%s\n", string(b))
	}
	appendSpecCurveTrialResults(db, contract, results, points, day)
}

// paperPoolReturns 从 paper.json 聚合各策略池的逐笔净收益：
// 卖出成交价/买入成本 → 单笔盈亏%，按池归类（fac_<id>/pat_<id>）。
// 简化实现：卖出记录按 (code) 匹配该池最近一笔买入价计算收益率。
// English: aggregates per-pool per-trade net returns from paper.json. Simplified: for each sell,
// match the pool's most recent buy of the same code and compute the return.
func paperPoolReturns(paperPath, dataDir string) map[string][]float64 {
	return paperPoolReturnsSince(paperPath, dataDir, "")
}

// paperPoolReturnsSince WQ4 / §493：按 paper 成交的加权成本、数量与费用重建逐笔净收益，
// 并按观察期进入日裁剪（sinceDay 非空时只统计该日及之后的卖出）。
// 取代"按最近一次买入价算百分比"的近似，正确处理多次加仓与部分卖出。
func paperPoolReturnsSince(paperPath, dataDir, sinceDay string) map[string][]float64 {
	return paperPoolReturnsWithSince(paperPath, dataDir, sinceDay, nil)
}

// paperPoolReturnsWithSince 支持按池（候选）各自的灰度进入日裁剪：灰度库每条规则
// 的 EnteredAt 不同，统一用一个 sinceDay 会把后进入的规则算进之前的日子。
func paperPoolReturnsWithSince(paperPath, dataDir, defaultSince string,
	sinceByPool map[string]string) map[string][]float64 {
	path := paperPath
	if path == "" {
		path = filepath.Join(dataDir, "paper.json")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return map[string][]float64{}
	}
	var state struct {
		Trades []struct {
			Code         string  `json:"code"`
			PoolKey      string  `json:"pool_key,omitempty"`
			StrategyType string  `json:"strategy_type,omitempty"` // §修复 20260915：撮合落库的池字段是 strategy_type（规则池 key 即 fac_<id>/pat_<id>），旧读 pool_key 恒缺席 → 全落 other 池，晋升评估永远无观测
			Strategy     string  `json:"strategy"`
			Side         string  `json:"side"`
			Price        float64 `json:"price"`
			Signal       float64 `json:"signal_price,omitempty"`
			Qty          int     `json:"qty"`
			Fee          float64 `json:"fee,omitempty"`
			Time         string  `json:"time"`
		} `json:"trades"`
	}
	if err := json.Unmarshal(b, &state); err != nil {
		return map[string][]float64{}
	}
	// 成交按时间戳稳定排序：成交日期/序号必须可追溯，不能依赖文件行序。
	sort.SliceStable(state.Trades, func(i, j int) bool {
		return state.Trades[i].Time < state.Trades[j].Time
	})
	type basis struct {
		qty  int
		cost float64 // 含买入手续费的持仓成本额
	}
	books := map[string]map[string]*basis{}
	out := map[string][]float64{}
	for _, t := range state.Trades {
		pool := t.PoolKey
		if pool == "" {
			pool = t.StrategyType
		}
		if pool == "" {
			pool = "other"
		}
		if books[pool] == nil {
			books[pool] = map[string]*basis{}
		}
		bk := books[pool][t.Code]
		if t.Side == "buy" && t.Qty > 0 && t.Price > 0 {
			if bk == nil {
				bk = &basis{}
				books[pool][t.Code] = bk
			}
			bk.cost += t.Price*float64(t.Qty) + t.Fee
			bk.qty += t.Qty
			continue
		}
		if t.Side == "sell" && t.Qty > 0 && t.Price > 0 {
			sinceDay := defaultSince
			if s := strings.TrimSpace(sinceByPool[pool]); s != "" {
				sinceDay = s
			}
			// 观察期进入日过滤：缺时间戳的交易不可证明属于灰度期，直接跳过。
			if sinceDay != "" {
				stamp := strings.TrimSpace(t.Time)
				if len(stamp) >= 10 {
					stamp = stamp[:10]
				}
				day := cntime.CompactDay(stamp)
				if day == "" || day < sinceDay {
					continue
				}
			}
			if bk == nil || bk.qty <= 0 {
				continue
			}
			sellQty := t.Qty
			if sellQty > bk.qty {
				sellQty = bk.qty
			}
			per := bk.cost / float64(bk.qty)
			allocCost := per * float64(sellQty)
			net := t.Price*float64(sellQty) - t.Fee - allocCost
			if allocCost > 0 {
				out[pool] = append(out[pool], net/allocCost*100)
			}
			bk.qty -= sellQty
			bk.cost -= allocCost
			if bk.qty <= 0 {
				delete(books[pool], t.Code)
			}
		}
	}
	return out
}
