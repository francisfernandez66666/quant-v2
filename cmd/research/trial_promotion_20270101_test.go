// trial_promotion_20270101_test.go — WQ4 / §493 预注册试验账本与 paper 净收益样本。
// 锁三项：规格在执行前全量锁定且 dataset/code 身份取真实输入；实际试验写可复算结果；
// paper 分池收益按加权成本/数量/费用/时间戳计算，不用"最近买价"近似。
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

func TestSpecCurvePreRegistrationIdentitiesAndResults(t *testing.T) {
	t.Setenv("QUANT_DATA_DIR", t.TempDir())
	db, err := store.Open(filepath.Join(t.TempDir(), "trial.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	ds1, code1 := specCurveIdentities([]string{"600519.SH", "000513.SZ"}, "20200101", "20210101", "ir", "folds-v1")
	ds2, _ := specCurveIdentities([]string{"600519.SH"}, "20200101", "20210101", "ir", "folds-v1")
	ds3, _ := specCurveIdentities([]string{"600519.SH", "000513.SZ"}, "20200101", "20220101", "ir", "folds-v1")
	if ds1 == ds2 || ds1 == ds3 || ds1 == "" || code1 == "" {
		t.Fatalf("dataset 身份必须随真实输入变化: %s %s %s code=%s", ds1, ds2, ds3, code1)
	}
	contract := lockSpecCurveTrialSpecs(db, []string{"600519.SH", "000513.SZ"}, "20200101", "20210101", "ir", "folds-v1")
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
	if err != nil || len(rows) != len(specs.Specs) {
		t.Fatalf("应为全量规格写入试验记录（含 unavailable）: got=%d want=%d err=%v", len(rows), len(specs.Specs), err)
	}
	var okRows, unavailRows int
	for _, r := range rows {
		if r.Status == "unavailable" {
			unavailRows++
			continue
		}
		okRows++
		if r.ReturnVectorHash == "" || r.TrialID == "" || r.SpecHash == "" || r.ArtifactRef == "" {
			t.Fatalf("试验结果缺身份/向量指纹/工件引用: %+v", r)
		}
		if !strings.Contains(r.TrialID, "spec_001#") {
			t.Fatalf("默认发现链只执行 baseline spec_001，不得把结果冒充其他规格: %s", r.TrialID)
		}
		artifact := filepath.Join(os.Getenv("QUANT_DATA_DIR"), r.ArtifactRef)
		if b, err := os.ReadFile(artifact); err != nil || len(b) == 0 {
			t.Fatalf("可复算工件缺失: %s err=%v", artifact, err)
		}
	}
	if okRows != 1 || unavailRows != len(specs.Specs)-1 {
		t.Fatalf("结果分布不符 ok=%d unavailable=%d", okRows, unavailRows)
	}
	// Same frozen inputs are idempotent; a changed dataset window must get a
	// distinct immutable contract instead of colliding with the old spec lock.
	same := lockSpecCurveTrialSpecs(db, []string{"600519.SH", "000513.SZ"},
		"20200101", "20210101", "ir", "folds-v1")
	if same != contract {
		t.Fatalf("same inputs must reuse the exact locked contract: got=%q want=%q", same, contract)
	}
	changed := lockSpecCurveTrialSpecs(db, []string{"600519.SH", "000513.SZ"},
		"20200101", "20220101", "ir", "folds-v1")
	if changed == "" || changed == contract {
		t.Fatalf("changed dataset must lock a new contract: old=%q new=%q", contract, changed)
	}
	if n, err := db.CountTrialSpecs(changed); err != nil || n != len(specs.Specs) {
		t.Fatalf("new dataset contract must lock full spec set: n=%d want=%d err=%v", n, len(specs.Specs), err)
	}
	emitSpecCurveSnapshot(db, results, changed)
	rows2, err := db.ListTrialResults(changed)
	if err != nil || len(rows2) != len(specs.Specs) {
		t.Fatalf("new contract result IDs must not collide with old dataset: got=%d want=%d err=%v", len(rows2), len(specs.Specs), err)
	}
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

func TestPaperPoolReturnsPerPoolEnteredDay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "paper.json")
	doc := `{"trades":[
		{"code":"600519.SH","strategy_type":"fac_1","side":"buy","price":10,"qty":100,"fee":0,"time":"2026-12-01 10:00:00"},
		{"code":"600519.SH","strategy_type":"fac_1","side":"sell","price":11,"qty":100,"fee":0,"time":"2026-12-05 10:00:00"},
		{"code":"000513.SZ","strategy_type":"fac_2","side":"buy","price":10,"qty":100,"fee":0,"time":"2026-12-01 10:00:00"},
		{"code":"000513.SZ","strategy_type":"fac_2","side":"sell","price":12,"qty":100,"fee":0,"time":"2026-12-20 10:00:00"}
	]}`
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatalf("write paper.json: %v", err)
	}
	// 两个池进入灰度日不同：fac_1 在 20261210（其卖出在进入前，应被裁掉），
	// fac_2 在 20261215（其卖出在进入后，应保留）。
	got := paperPoolReturnsWithSince(path, dir, "", map[string]string{
		"fac_1": "20261210", "fac_2": "20261215"})
	if len(got["fac_1"]) != 0 {
		t.Fatalf("fac_1 卖单早于自身进入日必须裁剪: %+v", got["fac_1"])
	}
	if len(got["fac_2"]) != 1 {
		t.Fatalf("fac_2 卖单晚于自身进入日应保留: %+v", got["fac_2"])
	}
}
