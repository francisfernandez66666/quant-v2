// coverage.go —— 因子覆盖诊断子命令（只读）。
//
// 背景（2026-11-29 现场发现）：预筛只报“无 IC 行”，而 windowed.go 的 blindStatParts
// 把无 IC 行分了三种成因（全 NaN＝装配没输入 / 常数列＝结构性无横截面 IC / 有变差但无 IC 行），
// 生产预筛行没带分家读数，导致 Amihud20 这种价量因子被误读成“装配没接线”。
// 本命令用与发现链同一条 BuildPanels 路径对指定因子跑 FactorCoverage，
// 把 ValueDays/VaryingDays 两个数打到 stdout，让“没接”与“没变差”当场分家。
// 只读：不写库、不下单、不碰网络。
package main

import (
	"flag"
	"fmt"
	"log"
	"sort"

	"quant-trading-v2/internal/factor"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

// cmdFactorCoverage 覆盖率诊断入口。
// English: read-only factor-coverage diagnostic over a sampled universe.
func cmdFactorCoverage(db *store.DB, start, end string, args []string) {
	fs := flag.NewFlagSet("coverage", flag.ExitOnError)
	sample := fs.Int("sample", 200, "抽样股票数（按代码排序取前 N 只，0=尽量全池）")
	fs.Parse(args)
	factorIDs := fs.Args()
	if len(factorIDs) == 0 {
		factorIDs = []string{"Amihud20"}
	}
	defs := make([]factor.Def, 0, len(factorIDs))
	for _, id := range factorIDs {
		d, ok := factor.Get(id)
		if !ok {
			log.Fatalf("因子 %s 不在注册表（检查拼写）", id)
		}
		defs = append(defs, d)
	}

	codes, err := db.StockCodes()
	if err != nil {
		log.Fatalf("读股票池失败: %v", err)
	}
	if len(codes) == 0 {
		log.Fatalf("库内没有股票池")
	}
	sort.Strings(codes)
	if *sample > 0 && len(codes) > *sample {
		codes = codes[:*sample]
	}
	panels, err := research.BuildPanels(db, codes, start, end, defs)
	if err != nil {
		log.Fatalf("装配面板失败: %v", err)
	}
	for _, id := range factorIDs {
		st := research.FactorCoverage(panels, id)
		fmt.Printf("COVERAGE factor=%s value_days=%d vary_days=%d panels=%d ⇒ %s\n",
			id, st.ValueDays, st.VaryingDays, len(panels), classifyCoverage(st))
	}
}

// classifyCoverage 把三档成因翻成一句话（与 windowed.go blindStatParts 同语义）。
func classifyCoverage(st research.FactorDayStats) string {
	switch {
	case st.ValueDays == 0:
		return "全NaN(装配没输入)——接线缺陷"
	case st.VaryingDays == 0:
		return "有值但横截面无变差——结构性无 IC（预期）"
	default:
		return "有值有变差——无 IC 行成因在样本/前瞻闸，不是装配"
	}
}
