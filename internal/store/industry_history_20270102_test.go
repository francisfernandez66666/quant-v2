// industry_history_20270102_test.go — §515 §INDUSTRY-HISTORY-IMPORT 行为锁：
// 导入激活/覆盖闸/重叠倒置空行业拒绝/幂等与备份/未知代码计数/HistoricalIndustryCoverage 接线。
package store

import (
	"errors"
	"testing"
)

// seedIndustryDB 构造两票两开市日最小夹具（stocks/trade_cal/daily），并复位全局源路由。
func seedIndustryDB(t *testing.T) *DB {
	t.Helper()
	ConfigureSource("", false)
	ConfigureKlineSource("", nil, true, "all")
	t.Cleanup(func() {
		ConfigureSource("", false)
		ConfigureKlineSource("", nil, true, "all")
		InvalidateKlineReadiness()
	})
	db := openTestDB(t)
	// 在市股票两只（list_date 非空、未退市），覆盖闸以 trade_cal 开市日 × 在市股票计总格
	if _, err := db.Exec(`INSERT INTO stocks(ts_code,name,list_date,delist_date) VALUES
		('000001.SZ','A','20150101',''),('000002.SZ','B','20150101','')`); err != nil {
		t.Fatalf("seed stocks: %v", err)
	}
	// 两个开市日
	for _, d := range []string{"20230801", "20230802"} {
		if _, err := db.Exec(`INSERT INTO trade_cal(cal_date,is_open) VALUES(?,1)`, d); err != nil {
			t.Fatalf("seed trade_cal: %v", err)
		}
	}
	// 日线覆盖两票两日（覆盖闸的 dv 来源；默认 legacy 源读 daily）
	rows := []map[string]any{
		{"ts_code": "000001.SZ", "trade_date": "20230801", "open": 10.0, "high": 10.0, "low": 10.0, "close": 10.0, "vol": 100.0, "amount": 1000.0},
		{"ts_code": "000001.SZ", "trade_date": "20230802", "open": 10.0, "high": 10.0, "low": 10.0, "close": 10.0, "vol": 100.0, "amount": 1000.0},
		{"ts_code": "000002.SZ", "trade_date": "20230801", "open": 20.0, "high": 20.0, "low": 20.0, "close": 20.0, "vol": 100.0, "amount": 2000.0},
		{"ts_code": "000002.SZ", "trade_date": "20230802", "open": 20.0, "high": 20.0, "low": 20.0, "close": 20.0, "vol": 100.0, "amount": 2000.0},
	}
	if _, err := db.InsertRows("daily", []string{"ts_code", "trade_date", "open", "high", "low", "close", "vol", "amount"}, rows); err != nil {
		t.Fatalf("seed daily: %v", err)
	}
	return db
}

// industryImportInput 构造标准导入输入：两票全窗口映射 + 一只未知代码（只计数不阻断）。
func industryImportInput(version string) IndustryHistoryImportInput {
	return IndustryHistoryImportInput{
		Version: version, Source: "supermind", Classification: "CSRC1",
		WindowStart: "20230801", WindowEnd: "20230802",
		Rows: []IndustryHistoryRow{
			{TsCode: "000001.SZ", Industry: "银行", EffectiveFrom: "20230101", EffectiveTo: ""},
			{TsCode: "000002.SZ", Industry: "房地产", EffectiveFrom: "20230101", EffectiveTo: "20231231"},
			// 未知代码允许（不阻断覆盖闸，只计数）。
			{TsCode: "999999.SZ", Industry: "未知行业", EffectiveFrom: "20230101", EffectiveTo: ""},
		},
	}
}

// TestIndustryHistoryImportActivates §515 导入激活 + 覆盖闸 + 读侧同判据。
func TestIndustryHistoryImportActivates(t *testing.T) {
	db := seedIndustryDB(t)
	in := industryImportInput("ind-v1")
	res, err := db.ImportIndustryHistory(in)
	if err != nil {
		t.Fatalf("ImportIndustryHistory: %v", err)
	}
	if !res.Activated || res.Rows != 3 || res.Codes != 3 || res.UnknownCodes != 1 {
		t.Fatalf("导入读数不符: %+v", res)
	}
	if res.CoverageTotal != 4 || res.CoverageMissing != 0 {
		t.Fatalf("覆盖闸读数不符: %+v", res)
	}
	if len(res.Digest) != 64 {
		t.Fatalf("digest 应为 sha256 十六进制: %q", res.Digest)
	}
	// 读侧：表存在、覆盖完整、PIT 查询可用。
	// 导入后 HistoricalIndustryCoverage 与读侧共用同一判据（日线表随当前源）
	ok, err := db.TableExists("stock_industry_history")
	if err != nil || !ok {
		t.Fatalf("stock_industry_history 应已建: ok=%v err=%v", ok, err)
	}
	cov, err := db.HistoricalIndustryCoverage("20230801", "20230802")
	if err != nil || cov.Total != 4 || cov.Missing != 0 {
		t.Fatalf("HistoricalIndustryCoverage 应 Missing=0: %+v err=%v", cov, err)
	}
	dv, err := db.ActiveDataVersion("stock_industry_history")
	if err != nil || dv.Version != "ind-v1" || dv.EventsHash != res.Digest {
		t.Fatalf("data_versions(stock_industry_history) 不符: %+v err=%v", dv, err)
	}
	var verRows int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM industry_history_versions WHERE version='ind-v1' AND rows=3 AND status='active'`).Scan(&verRows); err != nil || verRows != 1 {
		t.Fatalf("industry_history_versions 应有激活行: n=%d err=%v", verRows, err)
	}
	// stocks.industry 不得被回填（历史映射只进独立表）。
	var ind string
	if err := db.db.QueryRow(`SELECT COALESCE(industry,'') FROM stocks WHERE ts_code='000001.SZ'`).Scan(&ind); err != nil || ind != "" {
		t.Fatalf("导入不得改写 stocks.industry: %q err=%v", ind, err)
	}

	// 幂等：同输入重复导入 digest/行数不变，旧表进备份表。
	// 备份表名由版本号收敛生成（stock_industry_history_bak_<ver>）
	in2 := industryImportInput("ind-v2")
	res2, err := db.ImportIndustryHistory(in2)
	if err != nil {
		t.Fatalf("二次导入: %v", err)
	}
	if res2.Digest != res.Digest || res2.Rows != res.Rows {
		t.Fatalf("同内容 digest/rows 应不变: %+v vs %+v", res2, res)
	}
	if res2.BackupTable != "stock_industry_history_bak_ind_v2" {
		t.Fatalf("二次导入应备份旧表: %q", res2.BackupTable)
	}
	if ok, _ := db.TableExists(res2.BackupTable); !ok {
		t.Fatalf("备份表 %s 应存在", res2.BackupTable)
	}
	// 不同内容 → digest 必变。
	in3 := industryImportInput("ind-v3")
	in3.Rows[0].Industry = "非银金融"
	res3, err := db.ImportIndustryHistory(in3)
	if err != nil {
		t.Fatalf("三次导入: %v", err)
	}
	if res3.Digest == res.Digest {
		t.Fatal("内容变化 digest 必须变化")
	}
}

// TestIndustryHistoryImportRejects §515 校验失败/覆盖不足一律拒绝且 data_versions 不变。
func TestIndustryHistoryImportRejects(t *testing.T) {
	db := seedIndustryDB(t)
	base := industryImportInput("ind-bad")
	// 1) 重叠区间
	// 闭区间重叠判定：prev.effective_to >= cur.effective_from 即拒绝
	ov := base
	ov.Rows = append([]IndustryHistoryRow{}, base.Rows...)
	ov.Rows = append(ov.Rows, IndustryHistoryRow{TsCode: "000001.SZ", Industry: "证券", EffectiveFrom: "20230630", EffectiveTo: ""})
	if _, err := db.ImportIndustryHistory(ov); !errors.Is(err, ErrIndustryHistoryInvalid) {
		t.Fatalf("重叠区间必须拒绝: %v", err)
	}
	// 2) 倒置日期
	inv := base
	inv.Rows = []IndustryHistoryRow{{TsCode: "000001.SZ", Industry: "银行", EffectiveFrom: "20231231", EffectiveTo: "20230101"}}
	if _, err := db.ImportIndustryHistory(inv); !errors.Is(err, ErrIndustryHistoryInvalid) {
		t.Fatalf("倒置日期必须拒绝: %v", err)
	}
	// 3) 空行业
	empty := base
	empty.Rows = []IndustryHistoryRow{{TsCode: "000001.SZ", Industry: "  ", EffectiveFrom: "20230101", EffectiveTo: ""}}
	if _, err := db.ImportIndustryHistory(empty); !errors.Is(err, ErrIndustryHistoryInvalid) {
		t.Fatalf("空行业必须拒绝: %v", err)
	}
	// 4) 覆盖不足（缺 000002.SZ 映射）
	// 覆盖闸失败必须整体回滚：data_versions 不变且不切出 stock_industry_history 表
	miss := base
	miss.Rows = base.Rows[:1]
	if _, err := db.ImportIndustryHistory(miss); !errors.Is(err, ErrIndustryHistoryCoverage) {
		t.Fatalf("覆盖不足必须拒绝: %v", err)
	}
	if _, err := db.ActiveDataVersion("stock_industry_history"); !errors.Is(err, ErrDataVersionMissing) {
		t.Fatalf("拒绝导入不得写 data_versions: %v", err)
	}
	if ok, _ := db.TableExists("stock_industry_history"); ok {
		t.Fatal("拒绝导入不得切换出 stock_industry_history 表")
	}
	// 5) 无效版本号
	badVer := base
	badVer.Version = "bad version!"
	if _, err := db.ImportIndustryHistory(badVer); !errors.Is(err, ErrIndustryHistoryInvalid) {
		t.Fatalf("非法版本号必须拒绝: %v", err)
	}
}

// TestIndustryHistoryStageOnly §515 留档模式：覆盖不足时仅落库留档、不激活 B4。
func TestIndustryHistoryStageOnly(t *testing.T) {
	db := seedIndustryDB(t)
	miss := industryImportInput("ind-stage-1")
	miss.Rows = miss.Rows[:1] // 只覆盖 000001.SZ，000002.SZ 缺失 → 严格模式必拒
	if _, err := db.ImportIndustryHistory(miss); !errors.Is(err, ErrIndustryHistoryCoverage) {
		t.Fatalf("严格模式仍应拒绝: %v", err)
	}
	miss.StageOnly = true
	res, err := db.ImportIndustryHistory(miss)
	if err != nil {
		t.Fatalf("StageOnly 应允许留档: %v", err)
	}
	if !res.Staged || res.Activated || res.CoverageMissing == 0 {
		t.Fatalf("StageOnly 读数不符: %+v", res)
	}
	var status string
	if err := db.db.QueryRow(`SELECT status FROM industry_history_versions WHERE version='ind-stage-1'`).Scan(&status); err != nil || status != "staged" {
		t.Fatalf("版本状态应 staged: %q err=%v", status, err)
	}
	if _, err := db.ActiveDataVersion("stock_industry_history"); !errors.Is(err, ErrDataVersionMissing) {
		t.Fatalf("staged 不得写 data_versions（B4 必须继续 fail-closed）: %v", err)
	}
	cov, err := db.HistoricalIndustryCoverage("20230801", "20230802")
	if err != nil || cov.Missing == 0 {
		t.Fatalf("HistoricalIndustryCoverage 应报真实缺口: %+v err=%v", cov, err)
	}
	// 补齐覆盖后正式激活
	full := industryImportInput("ind-active-1")
	act, err := db.ImportIndustryHistory(full)
	if err != nil || !act.Activated || act.CoverageMissing != 0 {
		t.Fatalf("覆盖齐全后正式激活应成功: %+v err=%v", act, err)
	}
}
