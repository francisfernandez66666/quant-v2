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
func specCurveIdentities(codes []string, start, end, metric string) (string, string) {
	sorted := append([]string(nil), codes...)
	sort.Strings(sorted)
	dsInput := strings.Join(sorted, ",") + "|" + start + "|" + end + "|" + metric
	dsHash := fmt.Sprintf("%x", sha256.Sum256([]byte(dsInput)))
	h := sha256.New()
	if raw, err := os.ReadFile(specCurveRepoPath(filepath.Join("scripts", "research", "spec_curve_manifest_v1.json"))); err == nil {
		h.Write(raw)
	}
	if src, err := os.ReadFile(specCurveRepoPath(filepath.Join("cmd", "research", "auto.go"))); err == nil {
		h.Write(src)
	}
	return dsHash, fmt.Sprintf("%x", h.Sum(nil))
}

// lockSpecCurveTrialSpecs 在执行发现**之前**锁定全量试验规格并返回契约 ID（WQ4 / §493）。
func lockSpecCurveTrialSpecs(db *store.DB, codes []string, start, end, metric string) string {
	// 先读规格清单；清单不可读则不得假装已经预注册。
	man, raw, err := specCurveManifest()
	if err != nil {
		// 规格清单不可读时禁止进入发现，返回空契约让调用方诚实跳过预注册。
		log.Printf("§TQ-SPEC-CURVE manifest 缺失（跳过预注册）: %v", err)
		return ""
	}
	contract := "spec-curve-" + man.ManifestVersion
	dsHash, codeSHA := specCurveIdentities(codes, start, end, metric)
	specs := make([]store.TrialSpec, 0, len(man.Specs))
	lockedAt := cntime.Now().Format("2006-01-02 15:04:05")
	// 按 manifest 全量装配预注册规格：dataset/code 身份均已固定，发现前一次性锁定。
	for _, sp := range man.Specs {
		axes, _ := json.Marshal(sp.SpecAxes)
		specs = append(specs, store.TrialSpec{
			ResearchContractID: contract,
			SpecHash:           fmt.Sprintf("%x", sha256.Sum256([]byte(sp.SpecID+"|"+string(axes)))),
			DatasetHash:        dsHash, CodeSHA: codeSHA,
			AxesJSON: string(axes), LockedAt: lockedAt,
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

// appendSpecCurveTrialResults 为本次发现的每条结果写可复算的 return-vector 指纹（WQ4 / §493）。
func appendSpecCurveTrialResults(db *store.DB, contract string, results []research.DiscoverResult, specs []research.SpecPoint, day string) {
	if contract == "" || len(results) == 0 || len(specs) == 0 {
		return
	}
	created := cntime.Now().Format("2006-01-02 15:04:05")
	for i, r := range results {
		specID := specs[0].SpecID
		if i < len(specs) {
			specID = specs[i].SpecID
		}
		trialID := fmt.Sprintf("%s#%s", specID, day)
		axes, _ := json.Marshal(specs[i].AxisValues)
		vector, _ := json.Marshal([]float64{r.OutsampleIR, r.GenExcess, float64(len(r.Factors))})
		status := "ok"
		if len(r.Factors) == 0 {
			status = "failed"
		}
		if err := db.AppendTrialResult(store.TrialResult{
			TrialID: trialID, ResearchContractID: contract,
			SpecHash:         fmt.Sprintf("%x", sha256.Sum256([]byte(specID+"|"+string(axes)))),
			ReturnVectorHash: fmt.Sprintf("%x", sha256.Sum256(vector)),
			Status:           status, CreatedAt: created,
		}); err != nil {
			log.Printf("§TQ-SPEC-CURVE trial result 入账跳过 %s: %v", trialID, err)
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
