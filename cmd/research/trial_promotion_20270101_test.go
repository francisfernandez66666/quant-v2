// trial_promotion_20270101_test.go — WQ4 / §493 预注册试验账本与 paper 净收益样本。
// 锁三项：规格在执行前全量锁定且 dataset/code 身份取真实输入；实际试验写可复算结果；
// paper 分池收益按加权成本/数量/费用/时间戳计算，不用"最近买价"近似。
package main

import (
	"os"
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

func TestSpecCurvePreRegistrationIdentitiesAndResults(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "trial.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	ds1, code1 := specCurveIdentities([]string{"600519.SH", "000513.SZ"}, "20200101", "20210101", "ir")
	ds2, _ := specCurveIdentities([]string{"600519.SH"}, "20200101", "20210101", "ir")
	ds3, _ := specCurveIdentities([]string{"600519.SH", "000513.SZ"}, "20200101", "20220101", "ir")
	if ds1 == ds2 || ds1 == ds3 || ds1 == "" || code1 == "" {
		t.Fatalf("dataset 身份必须随真实输入变化: %s %s %s code=%s", ds1, ds2, ds3, code1)
	}
	contract := lockSpecCurveTrialSpecs(db, []string{"600519.SH", "000513.SZ"}, "20200101", "20210101", "ir")
	if contract == "" {
		t.Fatal("执行前预注册contract 为空")
	}
	n, err := db.CountTrialSpecs(contract)
	if err != nil || n < 30 {
		t.Fatalf("应锁定 manifest 全量规格: n=%d err=%v", n, err)
	}
	specs, _, err := specCurveManifest()
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	results := []research.DiscoverResult{{OutsampleIR: 1.2, GenExcess: 0.03, Factors: []string{"mom_20"}}}
	emitSpecCurveSnapshot(db, results, contract)
	rows, err := db.ListTrialResults(contract)
	if err != nil || len(rows) != 1 {
		t.Fatalf("应写入 1 条可复算试验结果: rows=%+v err=%v", rows, err)
	}
	if rows[0].ReturnVectorHash == "" || rows[0].TrialID == "" || rows[0].SpecHash == "" {
		t.Fatalf("试验结果缺身份/向量指纹: %+v", rows[0])
	}
	_ = specs
}

func TestPaperPoolReturnsSinceWeightedBasisFeesAndWindow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "paper.json")
	doc := `{"trades":[
		{"code":"600519.SH","strategy_type":"fac_1","side":"buy","price":10,"qty":100,"fee":5,"time":"2026-12-01 10:00:00"},
		{"code":"600519.SH","strategy_type":"fac_1","side":"buy","price":20,"qty":100,"fee":5,"time":"2026-12-02 10:00:00"},
		{"code":"600519.SH","strategy_type":"fac_1","side":"sell","price":20,"qty":50,"fee":2,"time":"2026-12-03 10:00:00"},
		{"code":"600519.SH","strategy_type":"fac_1","side":"sell","price":20,"qty":50,"fee":2,"time":"2026-12-20 10:00:00"}
	]}`
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatalf("write paper.json: %v", err)
	}
	all := paperPoolReturnsSince(path, dir, "")
	// 加权成本 = (10*100+5 + 20*100+5)/200 = 15.05；首笔卖 50 @20 费 2：
	// net = 1000-2-15.05*50 = 245.5；比例 = 245.5/(15.05*50)*100 ≈ 32.624%。
	if len(all["fac_1"]) != 2 || all["fac_1"][0] < 32.6 || all["fac_1"][0] > 32.7 {
		t.Fatalf("加权成本/费用口径不符: %+v", all)
	}
	// 观察期裁剪：只统计 20261210 之后的卖出，且剩余 50 股成本仍保留。
	win := paperPoolReturnsSince(path, dir, "20261210")
	if len(win["fac_1"]) != 1 || win["fac_1"][0] < 32.6 || win["fac_1"][0] > 32.7 {
		t.Fatalf("观察期裁剪后应只剩一笔净收益: %+v", win)
	}
}
