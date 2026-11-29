// daily_basic_derive_test.go — §C.10 反推股本写口回归锁。
// 钉三件"写错就污染主键事实"的事：
//   - 反推公式量纲 vol(手)/turnover_rate(%) = float_share(万股)；
//   - 只填空列，tushare 真值一律保留；
//   - 停牌/异常日（turnover=0 或 vol=0）不反推。
package store

import (
	"math"
	"testing"
)

// openDeriveTestDB 造一个带 daily/daily_basic 两表的最小库。
func openDeriveTestDB(t *testing.T) *DB {
	t.Helper()
	db := openDailyBasicTestDB(t)
	return db
}

func TestDailyBasicDeriveFormulaScale(t *testing.T) {
	// 真实样本（000001.SZ 20261127）：vol=2122407.6 手、turnover_rate=1.0937、
	// tushare 真值 float_share=1940568.4991 万股。反推必须同量纲、误差 <0.02%。
	const vol = 2122407.6
	const turnover = 1.0937
	const truth = 1940568.4991
	derived := vol / turnover
	if math.Abs(derived/truth-1) > 0.0002 {
		t.Fatalf("反推量纲错：derived=%v truth=%v ratio=%v（应约 1，vol 手 / rate 百分数 = 万股）",
			derived, truth, derived/truth)
	}
	// 负锁：乘 10000 是旧稿把"万股/股"换算重复计入的形态，必须咬住。
	if math.Abs(derived/(truth*10000)-1) < 0.2 {
		t.Fatal("反推不得再乘 10000（daily.vol 已是手、float_share 已是万股，直接相除同量纲）")
	}
}

func TestDailyBasicDeriveFillsOnlyEmptyAndSkipsZero(t *testing.T) {
	db := openDeriveTestDB(t)
	// daily 表塞两行：A 有量、B 停牌 vol=0。
	if _, err := db.InsertRows("daily", TableColumns("daily"), []map[string]any{
		{"ts_code": "000001.SZ", "trade_date": "20200102", "vol": 100000.0},
		{"ts_code": "000002.SZ", "trade_date": "20200102", "vol": 0.0},
	}); err != nil {
		t.Fatal(err)
	}
	// daily_basic：A 空列、B 已有 tushare 真值（且 turnover=0 不可反推）。
	if _, err := db.InsertRows("daily_basic", TableColumns("daily_basic"), []map[string]any{
		{"ts_code": "000001.SZ", "trade_date": "20200102", "turnover_rate": 1.0},
		{"ts_code": "000002.SZ", "trade_date": "20200102", "turnover_rate": 0.0, "float_share": 999.0},
	}); err != nil {
		t.Fatal(err)
	}
	pre, err := db.SelectDerivableFloatShareCount("20200101", "20200103")
	if err != nil || pre != 1 {
		t.Fatalf("只应挑出 A 一行，got pre=%d err=%v", pre, err)
	}
	n, err := db.FillDerivedFloatShare("20200101", "20200103")
	if err != nil || n != 1 {
		t.Fatalf("写入应影响 1 行，got n=%d err=%v", n, err)
	}
	var a, b float64
	if err := db.db.QueryRow(`SELECT float_share FROM daily_basic WHERE ts_code='000001.SZ' AND trade_date='20200102'`).Scan(&a); err != nil {
		t.Fatal(err)
	}
	if err := db.db.QueryRow(`SELECT float_share FROM daily_basic WHERE ts_code='000002.SZ' AND trade_date='20200102'`).Scan(&b); err != nil {
		t.Fatal(err)
	}
	if a != 100000.0 || b != 999.0 {
		t.Fatalf("空列应补、真值应留：A=%v B=%v（应 100000 / 999）", a, b)
	}
	// 幂等：再跑一次应 0 行受影响（A 已非空、B 仍真值）。
	n, err = db.FillDerivedFloatShare("20200101", "20200103")
	if err != nil || n != 0 {
		t.Fatalf("重复写入必须幂等 0 行，got n=%d err=%v", n, err)
	}
}

func TestDailyBasicDerivedSourceMark(t *testing.T) {
	if DailyBasicSourceDerived != "derived_from_turnover" {
		t.Fatalf("来源标记漂移：%q", DailyBasicSourceDerived)
	}
	if DailyBasicSourceDerived == DailyBasicSourceTushare {
		t.Fatal("反推来源必须与 tushare 真值分家，不许冒充上游")
	}
}

// TestDailyBasicDeriveSyncsAssemblyChain §C.10 接线锁：FlowCap 装配读
// stock_float_share_daily（股），反推必须先 ×10000 灌进去才真正接上。
func TestDailyBasicDeriveSyncsAssemblyChain(t *testing.T) {
	db := openDeriveTestDB(t)
	if _, err := db.InsertRows("daily", TableColumns("daily"), []map[string]any{
		{"ts_code": "000001.SZ", "trade_date": "20200102", "vol": 100000.0},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertRows("daily_basic", TableColumns("daily_basic"), []map[string]any{
		{"ts_code": "000001.SZ", "trade_date": "20200102", "turnover_rate": 1.0},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.FillDerivedFloatShare("20200101", "20200103"); err != nil {
		t.Fatal(err)
	}
	// 预先塞一行别的票的 seed 真值，同步不得覆盖。
	if _, err := db.UpsertFloatShareDaily([]FloatShareRow{
		{TsCode: "000002.SZ", TradeDate: "20200102", Share: 7770000.0, Source: "precalc_seed_v1"},
	}); err != nil {
		t.Fatal(err)
	}
	n, err := db.SyncDerivedFloatShareDaily("20200101", "20200103")
	if err != nil || n != 1 {
		t.Fatalf("同步应新增 1 行，got n=%d err=%v", n, err)
	}
	var got float64
	var src string
	if err := db.db.QueryRow(`SELECT float_share,source FROM stock_float_share_daily WHERE ts_code='000001.SZ' AND trade_date='20200102'`).Scan(&got, &src); err != nil {
		t.Fatal(err)
	}
	if got != 100000.0*10000 || src != DailyBasicSourceDerived {
		t.Fatalf("换算/来源错：share=%v source=%q（应 1e9 / derived_from_turnover）", got, src)
	}
	if err := db.db.QueryRow(`SELECT float_share FROM stock_float_share_daily WHERE ts_code='000002.SZ' AND trade_date='20200102'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != 7770000.0 {
		t.Fatalf("seed 真值被覆盖：%v（应 7770000）", got)
	}
}
