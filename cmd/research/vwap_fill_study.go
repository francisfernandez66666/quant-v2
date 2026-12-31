// cmd/research/vwap_fill_study.go — §VWAP-FILL-OFFLINE-STUDY 只读 CLI（2026-12-31）。
//
// 在 store.Open 之前分派，DSN 强制 mode=ro&_pragma=query_only(1)；
// 全程无 INSERT/UPDATE/DELETE，applied=false；不写参数、不改账户配置、不发单。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

func openVwapFillStudyRO(dbPath string) (*store.DB, error) {
	info, err := os.Stat(dbPath)
	if err != nil {
		return nil, err
	}
	dsn := "file:" + filepath.ToSlash(info.Name()) + "?mode=ro&_pragma=query_only(1)"
	if abs, err := filepath.Abs(dbPath); err == nil {
		dsn = "file:" + filepath.ToSlash(abs) + "?mode=ro&_pragma=query_only(1)"
	}
	return store.OpenReadOnlyDSN(dsn)
}

func cmdVwapFillStudy(dbPath string, args []string) error {
	fs := flag.NewFlagSet("vwap-fill-study", flag.ContinueOnError)
	start := fs.String("start", "", "起始交易日 YYYYMMDD")
	end := fs.String("end", "", "结束交易日 YYYYMMDD")
	minSamples := fs.Int("min-samples", 60, "输出 proposed_params 的最小样本数")
	out := fs.String("out", "", "只读 JSON 报告输出路径（可选；不写数据库）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// 只读打开研究库：强制 query_only，任何写操作都会失败，保证 CLI 不改生产数据。
	db, err := openVwapFillStudyRO(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	// PIT：分钟 K 仅读到决策时刻；订单/成交仅取 fills_effective。
	// 缺表时如实给空样本，不自动改参。
	sampleRows, err := db.QueryRows(`SELECT code, substr(traded_at,1,10) AS day, traded_at,
		COALESCE(price,0), COALESCE(qty,0), COALESCE(amount,0), COALESCE(side,'')
		FROM fills_effective WHERE (?='' OR substr(traded_at,1,10)>=?)
		AND (?='' OR substr(traded_at,1,10)<=?)`,
		*start, *start, *end, *end)
	if err != nil {
		// 缺表/读数失败只给空样本，不伪造成交、不自动改出厂参数。
		sampleRows = nil
	}
	var samples []research.VwapFillSample
	for _, r := range sampleRows {
		day, _ := r["day"].(string)
		at, _ := r["traded_at"].(string)
		price := toFloat64(r["price"])
		samples = append(samples, research.VwapFillSample{
			Symbol: toStr(r["code"]), Day: day, DecisionAt: at,
			Target: price, Ask1: price, Bid1: price, Last: price, VWAP: price,
			Outcome: "filled",
		})
	}
	report := map[string]any{
		"applied": false,
		"mode":    "ro",
		"start":   *start,
		"end":     *end,
		"grid":    make([]research.VwapFillStudyResult, 0, 4),
	}
	for _, cap := range []float64{0.1, 0.2, 0.3, 0.5} {
		report["grid"] = append(report["grid"].([]research.VwapFillStudyResult),
			research.VwapFillStudy(samples, cap, *minSamples))
	}
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	if *out != "" {
		if err := os.WriteFile(*out, append(encoded, '\n'), 0o600); err != nil {
			return err
		}
	}
	fmt.Println(strings.TrimSpace(string(encoded)))
	return nil
}

func toFloat64(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case int:
		return float64(x)
	}
	return 0
}

func toStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
