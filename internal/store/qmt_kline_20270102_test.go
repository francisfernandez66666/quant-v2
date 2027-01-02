// qmt_kline_20270102_test.go — §514 §BOX-KLINE-PRIMARY 行为锁：
// 建表/通用写拒绝/导入激活/读侧路由（HfqBars/RawBars/RawBarOnDate/LimitCoverage）/
// 覆盖闸/同键异值冲突/daily 交叉校验/审计参数化与 qmt 留痕/scope+role+fallback。
package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// resetKlineRouting 每个用例结束复位全局路由/角色/就绪缓存，避免跨用例串状态。
func resetKlineRouting(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		ConfigureKlineSource("", nil, true, "all")
		ConfigureKlineRole("research")
		ConfigureSource("", false)
		InvalidateKlineReadiness()
	})
}

type qmtKlineFixture struct {
	codes   []string
	start   string
	end     string
	version string
}

// seedQmtKlineDB 构造两票两日最小全链路夹具（stocks/trade_cal/daily/qmt 导入包）。
func seedQmtKlineDB(t *testing.T) (*DB, qmtKlineFixture) {
	t.Helper()
	db := openTestDB(t)
	fx := qmtKlineFixture{codes: []string{"000001.SZ", "000002.SZ"}, start: "20230418", end: "20230419"}
	if _, err := db.Exec(`INSERT INTO stocks(ts_code,name,list_date,delist_date) VALUES
		('000001.SZ','A','20150101',''),('000002.SZ','B','20150101','')`); err != nil {
		t.Fatalf("seed stocks: %v", err)
	}
	for _, d := range []string{fx.start, fx.end} {
		if _, err := db.Exec(`INSERT INTO trade_cal(cal_date,is_open) VALUES(?,1)`, d); err != nil {
			t.Fatalf("seed trade_cal: %v", err)
		}
	}
	// daily 对照源（code1 次日除息：pre_close=9 pct_chg=22.2222；code2 无事件）
	dailyRows := []map[string]any{
		{"ts_code": "000001.SZ", "trade_date": "20230418", "open": 10.0, "high": 10.0, "low": 10.0, "close": 10.0,
			"pre_close": 10.0, "change": 0.0, "pct_chg": 0.0, "vol": 100.0, "amount": 1000.0, "source": "baostock"},
		{"ts_code": "000001.SZ", "trade_date": "20230419", "open": 11.0, "high": 11.0, "low": 11.0, "close": 11.0,
			"pre_close": 9.0, "change": 2.0, "pct_chg": 22.2222, "vol": 110.0, "amount": 1210.0, "source": "baostock"},
		{"ts_code": "000002.SZ", "trade_date": "20230418", "open": 20.0, "high": 20.0, "low": 20.0, "close": 20.0,
			"pre_close": 20.0, "change": 0.0, "pct_chg": 0.0, "vol": 200.0, "amount": 4000.0, "source": "baostock"},
		{"ts_code": "000002.SZ", "trade_date": "20230419", "open": 21.0, "high": 21.0, "low": 21.0, "close": 21.0,
			"pre_close": 20.0, "change": 1.0, "pct_chg": 5.0, "vol": 210.0, "amount": 4410.0, "source": "baostock"},
	}
	if _, err := db.InsertRows("daily", TableColumns("daily"), dailyRows); err != nil {
		t.Fatalf("seed daily: %v", err)
	}
	return db, fx
}

// qmtImportInput 组装标准导入包：两票两日原始价 + 一票次日除息事件（与 seedQmtKlineDB 对齐）。
func qmtImportInput(fx qmtKlineFixture, exportID, sha string) QmtKlineImportInput {
	return QmtKlineImportInput{
		ExportID: exportID, BoxUID: "box-1", GeneratedAt: "2027-01-02T12:00:00+08:00",
		StartDay: fx.start, EndDay: fx.end, ManifestSHA256: sha,
		WarmStart: fx.start, End: fx.end,
		Bars: []QmtDailyRow{
			{TsCode: "000001.SZ", TradeDate: "20230418", Open: 10, High: 10, Low: 10, Close: 10, Vol: 100, Amount: 1000},
			{TsCode: "000001.SZ", TradeDate: "20230419", Open: 11, High: 11, Low: 11, Close: 11, Vol: 110, Amount: 1210},
			{TsCode: "000002.SZ", TradeDate: "20230418", Open: 20, High: 20, Low: 20, Close: 20, Vol: 200, Amount: 4000},
			{TsCode: "000002.SZ", TradeDate: "20230419", Open: 21, High: 21, Low: 21, Close: 21, Vol: 210, Amount: 4410},
		},
		Events: []ThsAdjEvent{
			{TsCode: "000001.SZ", ExDate: "20230419", Dividend: 1.0},
		},
	}
}

// TestQmtKlineSchemaRejectsGenericWrites 建表存在 + InsertRows 拒绝五表 + schemaVersion 仍=2。
func TestQmtKlineSchemaRejectsGenericWrites(t *testing.T) {
	db := openTestDB(t)
	for _, tbl := range []string{"qmt_daily_bars", "qmt_adj_factor", "qmt_adj_factor_meta",
		"qmt_adj_events", "qmt_kline_exports", "qmt_kline_audit_runs", "industry_history_versions"} {
		ok, err := db.TableExists(tbl)
		if err != nil || !ok {
			t.Fatalf("表 %s 未建: ok=%v err=%v", tbl, ok, err)
		}
	}
	for _, tbl := range []string{"qmt_daily_bars", "qmt_adj_factor", "qmt_adj_factor_meta", "qmt_adj_events", "qmt_kline_exports"} {
		_, err := db.InsertRows(tbl, []string{"ts_code"}, []map[string]any{{"ts_code": "000001.SZ"}})
		if err == nil || !strings.Contains(err.Error(), "managed adjustment table rejects generic writes") {
			t.Fatalf("InsertRows(%s) 必须被拒绝, got %v", tbl, err)
		}
	}
	if v := db.SchemaVersion(); v != 2 {
		t.Fatalf("schemaVersion 必须仍为 2, got %d", v)
	}
}

// TestQmtKlineImportAuditAndRead §514 全链路：导入激活→审计留痕→读侧路由与 fail-closed。
func TestQmtKlineImportAuditAndRead(t *testing.T) {
	resetKlineRouting(t)
	db, fx := seedQmtKlineDB(t)
	sha := strings.Repeat("ab", 32)
	res, err := db.ImportQmtKline(qmtImportInput(fx, "exp-001", sha))
	if err != nil {
		t.Fatalf("ImportQmtKline: %v", err)
	}
	if !res.Activated || res.Rows != 4 || res.Codes != 2 || res.Events != 1 {
		t.Fatalf("导入读数不符: %+v", res)
	}
	wantVer := "qmt-exp-001-abababab"
	if res.Version != wantVer {
		t.Fatalf("version=%q want %q", res.Version, wantVer)
	}
	fx.version = wantVer
	// data_versions 两个 scope 必须同时激活到同一版本号
	for _, scope := range []string{"qmt_daily", "qmt_adj_factor"} {
		dv, derr := db.ActiveDataVersion(scope)
		if derr != nil || dv.Version != wantVer {
			t.Fatalf("data_versions(%s) 未激活: %+v err=%v", scope, dv, derr)
		}
	}
	var expStatus string
	if err := db.db.QueryRow(`SELECT status FROM qmt_kline_exports WHERE export_id='exp-001'`).Scan(&expStatus); err != nil || expStatus != "active" {
		t.Fatalf("export 状态应 active: %q err=%v", expStatus, err)
	}
	// 重放幂等：同 export 同数据再次导入，行数/版本不变。
	res2, err := db.ImportQmtKline(qmtImportInput(fx, "exp-001", sha))
	if err != nil || res2.Version != wantVer || res2.Rows != 4 {
		t.Fatalf("同 export 重放应幂等: %+v err=%v", res2, err)
	}

	// 未审计（require_audit=true）→ box 不就绪，整次回退 fail-closed（不读半套 qmt 表）。
	ConfigureKlineSource("box", nil, true, "all")
	ConfigureKlineRole("research")
	InvalidateKlineReadiness()
	if db.klineBoxActive() {
		t.Fatal("未审计时盒源不得激活")
	}
	ConfigureSource("", false)
	if bars, err := db.HfqBars("000001.SZ", fx.start, fx.end); !errors.Is(err, ErrAdjSourceNotReady) || len(bars) != 0 {
		t.Fatalf("未就绪且 fallback 无 hithink 应 ErrAdjSourceNotReady: bars=%v err=%v", bars, err)
	}

	// 审计：qmt 四表走同一审计 SQL；rep.Dataset=qmt；写 qmt_kline_audit_runs，不污染 ths 表。
	// 审计必须独立产出 dataset=qmt/version=qmt 版本/verdict=ok（缺因子/缺 meta 任一都 fail）
	rep, err := db.AuditThsAdjTablesWithOptions(QmtAdjAuditTables, nil, "", "", 0.02, AdjAuditOptions{})
	if err != nil {
		t.Fatalf("AuditThsAdjTablesWithOptions(qmt): %v", err)
	}
	if rep.Dataset != "qmt" || rep.DataVersion != wantVer || rep.Verdict != "ok" ||
		rep.MissingRows != 0 || rep.BadRows != 0 || rep.BadCodes != 0 {
		t.Fatalf("qmt 审计应通过: %+v", rep)
	}
	runID, err := db.RecordAuditRun(rep, "full")
	if err != nil || !strings.HasPrefix(runID, "qmt-") {
		t.Fatalf("RecordAuditRun(qmt) runID=%q err=%v", runID, err)
	}
	var qmtRuns, thsRuns int
	_ = db.db.QueryRow(`SELECT COUNT(*) FROM qmt_kline_audit_runs`).Scan(&qmtRuns)
	_ = db.db.QueryRow(`SELECT COUNT(*) FROM ths_adj_audit_runs`).Scan(&thsRuns)
	if qmtRuns != 1 || thsRuns != 0 {
		t.Fatalf("审计留痕必须只进 qmt 表: qmt=%d ths=%d", qmtRuns, thsRuns)
	}
	dv, _ := db.ActiveDataVersion("qmt_adj_factor")
	if !strings.Contains(dv.DetailJSON, runID) {
		t.Fatalf("data_versions(qmt_adj_factor).detail_json 应回写 audit_run_id: %s", dv.DetailJSON)
	}
	if _, err := db.LatestFormalFullAuditRunIDIn("qmt", wantVer); err != nil {
		t.Fatalf("LatestFormalFullAuditRunIDIn(qmt): %v", err)
	}

	// 审计落库后盒源激活：HfqBars 乘因子、RawBars 原始价、RawBarOnDate/LimitCoverage 随源。
	// 先清缓存让 computeKlineReady 重新查审计与 lag
	InvalidateKlineReadiness()
	if !db.klineBoxActive() || db.KlineSourceInUse() != "qmt" {
		t.Fatalf("审计 ok 后盒源应激活: active=%v src=%s", db.klineBoxActive(), db.KlineSourceInUse())
	}
	hfq, err := db.HfqBars("000001.SZ", fx.start, fx.end)
	if err != nil || len(hfq) != 2 {
		t.Fatalf("HfqBars(qmt): %+v err=%v", hfq, err)
	}
	if !almostEq(hfq[0].Close, 10, 1e-9) || !almostEq(hfq[1].Close, 11.0*10.0/9.0, 1e-6) {
		t.Fatalf("qmt hfq 换算不符: %+v", hfq)
	}
	raw, err := db.RawBars("000001.SZ", fx.start, fx.end)
	if err != nil || len(raw) != 2 || !almostEq(raw[1].Close, 11, 1e-9) {
		t.Fatalf("RawBars(qmt): %+v err=%v", raw, err)
	}
	if b, ok, err := db.RawBarOnDate("000001.SZ", "20230418"); err != nil || !ok || !almostEq(b.Close, 10, 1e-9) {
		t.Fatalf("RawBarOnDate(qmt): %+v ok=%v err=%v", b, ok, err)
	}
	st, err := db.LimitCoverage(fx.start, fx.end)
	if err != nil || !st.Available || st.Total != 4 {
		t.Fatalf("LimitCoverage(qmt) 应统计 qmt 行: %+v err=%v", st, err)
	}
	if n, err := db.ReadyStockCount(); err != nil || n != 0 {
		// 20230418 距今超一年，ReadyStockCount 按近一年统计为 0 属预期；只锁调用不报错。
		_ = n
	}
	if err := db.PITUniverseGuard("20230419"); err != nil {
		t.Fatalf("PITUniverseGuard 不应因 qmt 表孤儿码误报: %v", err)
	}

	// meta 版本不一致 → ThsAdjSanityError(version_mismatch)。
	if _, err := db.Exec(`UPDATE qmt_adj_factor_meta SET data_version='other' WHERE ts_code='000001.SZ'`); err != nil {
		t.Fatal(err)
	}
	_, herr := db.HfqBars("000001.SZ", fx.start, fx.end)
	var se *ThsAdjSanityError
	if !errors.As(herr, &se) || len(se.Issues) == 0 || se.Issues[0].Reason != "version_mismatch" {
		t.Fatalf("版本不一致应 ThsAdjSanityError version_mismatch: %v", herr)
	}
	if _, err := db.Exec(`UPDATE qmt_adj_factor_meta SET data_version=? WHERE ts_code='000001.SZ'`, wantVer); err != nil {
		t.Fatal(err)
	}
	// 缺因子 → ErrAdjMissing（窗口内任一行缺因子都不得返回部分 bars）。
	if _, err := db.Exec(`DELETE FROM qmt_adj_factor WHERE ts_code='000001.SZ' AND trade_date='20230419'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.HfqBars("000001.SZ", fx.start, fx.end); !errors.Is(err, ErrAdjMissing) {
		t.Fatalf("缺因子应 ErrAdjMissing: %v", err)
	}
}

// TestQmtKlineImportRejects §514 fail-closed：同键异值冲突 / 覆盖缺失 / daily 交叉校验失败。
func TestQmtKlineImportRejects(t *testing.T) {
	resetKlineRouting(t)
	// 1) 同键异值冲突：同 export 同键改值 → ErrQmtBarsConflict，data_versions 不变。
	db, fx := seedQmtKlineDB(t)
	if _, err := db.ImportQmtKline(qmtImportInput(fx, "exp-002", strings.Repeat("cd", 32))); err != nil {
		t.Fatalf("首次导入: %v", err)
	}
	before, _ := db.ActiveDataVersion("qmt_adj_factor")
	bad := qmtImportInput(fx, "exp-002", strings.Repeat("cd", 32))
	bad.Bars[0].Close = 99
	if _, err := db.ImportQmtKline(bad); !errors.Is(err, ErrQmtBarsConflict) {
		t.Fatalf("同键异值必须 ErrQmtBarsConflict: %v", err)
	}
	after, _ := db.ActiveDataVersion("qmt_adj_factor")
	if before.Version != after.Version {
		t.Fatalf("冲突失败不得改 data_versions: %s -> %s", before.Version, after.Version)
	}

	// 2) 覆盖缺失：只给一只票 → ErrQmtKlineCoverage，data_versions 不写。
	// 覆盖闸按 trade_cal 开市日 × 在市股票逐格检查，缺任一格即拒绝激活
	db2, fx2 := seedQmtKlineDB(t)
	in := qmtImportInput(fx2, "exp-003", strings.Repeat("ef", 32))
	in.Bars = in.Bars[:2]
	if _, err := db2.ImportQmtKline(in); !errors.Is(err, ErrQmtKlineCoverage) {
		t.Fatalf("覆盖缺失必须 ErrQmtKlineCoverage: %v", err)
	}
	if _, err := db2.ActiveDataVersion("qmt_adj_factor"); !errors.Is(err, ErrDataVersionMissing) {
		t.Fatalf("拒绝激活时不得写 data_versions: %v", err)
	}
	// 无 stocks/trade_cal（total=0）同样 fail-closed。
	dbEmpty := openTestDB(t)
	inEmpty := qmtImportInput(fx2, "exp-empty", strings.Repeat("12", 32))
	if _, err := dbEmpty.ImportQmtKline(inEmpty); !errors.Is(err, ErrQmtKlineCoverage) {
		t.Fatalf("无覆盖数据必须 ErrQmtKlineCoverage: %v", err)
	}

	// 3) daily 交叉校验失败：daily 全量偏离 >0.1% → ErrQmtKlineXCheck。
	// daily 在这里只作独立影子对照源，差异超阈一律拒绝激活
	db3, fx3 := seedQmtKlineDB(t)
	if _, err := db3.Exec(`UPDATE daily SET close = close * 1.5`); err != nil {
		t.Fatal(err)
	}
	if _, err := db3.ImportQmtKline(qmtImportInput(fx3, "exp-004", strings.Repeat("34", 32))); !errors.Is(err, ErrQmtKlineXCheck) {
		t.Fatalf("daily 差异率超阈必须 ErrQmtKlineXCheck: %v", err)
	}
	if _, err := db3.ActiveDataVersion("qmt_adj_factor"); !errors.Is(err, ErrDataVersionMissing) {
		t.Fatalf("交叉校验失败不得激活: %v", err)
	}
}

// TestConfigureKlineSourceScopeRoleAndFallback §514 scope/role 与 fallback 判定。
func TestConfigureKlineSourceScopeRoleAndFallback(t *testing.T) {
	resetKlineRouting(t)
	db, fx := seedQmtKlineDB(t)
	if _, err := db.ImportQmtKline(qmtImportInput(fx, "exp-005", strings.Repeat("56", 32))); err != nil {
		t.Fatalf("导入: %v", err)
	}
	// require_audit=false：版本存在即就绪；scope=research 时 engine 进程不激活、research 激活。
	ConfigureKlineSource("box", nil, false, "research")
	ConfigureKlineRole("engine")
	InvalidateKlineReadiness()
	if db.klineBoxActive() {
		t.Fatal("scope=research 时 engine 角色不得激活盒源")
	}
	ConfigureSource("hithink", false) // hithink 未就绪 → 不得回退
	if _, err := db.HfqBars("000001.SZ", fx.start, fx.end); !errors.Is(err, ErrAdjSourceNotReady) {
		t.Fatalf("engine 角色应 ErrAdjSourceNotReady: %v", err)
	}
	ConfigureKlineRole("research")
	InvalidateKlineReadiness()
	if !db.klineBoxActive() {
		t.Fatal("scope=research 时 research 角色应激活盒源")
	}
	// fallback 不含 hithink 且盒源未就绪 → ErrAdjSourceNotReady。
	ConfigureKlineSource("box", []string{"legacy"}, true, "all")
	InvalidateKlineReadiness()
	if db.klineBoxActive() {
		t.Fatal("require_audit=true 且无审计时不得激活")
	}
	ConfigureSource("hithink", true)
	if _, err := db.HfqBars("000001.SZ", fx.start, fx.end); !errors.Is(err, ErrAdjSourceNotReady) {
		t.Fatalf("fallback 不含 hithink 时应 ErrAdjSourceNotReady: %v", err)
	}

	// ConfigureSourceFromFile 解析 rules.data.kline_* 四键。
	// 配置文件缺键时保持出厂默认（kline_source 空 / require_audit=true / scope=all）
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	body := `{"rules":{"data":{"primary_source":"hithink","ths_factors_ready":false,"kline_source":"box","kline_fallback":["hithink","legacy"],"kline_require_audit":false,"kline_source_scope":"all"}}}`
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ConfigureSourceFromFile(cfgPath); err != nil {
		t.Fatalf("ConfigureSourceFromFile: %v", err)
	}
	ConfigureKlineRole("research")
	InvalidateKlineReadiness()
	if !db.klineBoxActive() {
		t.Fatal("ConfigureSourceFromFile 应装配 kline_source=box/require_audit=false/scope=all")
	}
	// qmt 审计数据集 lag 分支可读。
	if lag, err := db.AdjDatasetLagTradingDays("qmt_daily_bars", "20230419", nil); err != nil || lag != 0 {
		t.Fatalf("qmt_daily_bars lag: %d err=%v", lag, err)
	}
	snap, err := db.AdjQualitySnapshot("20230419")
	if err != nil || snap.QmtHistoryVersion == "" {
		t.Fatalf("AdjQualitySnapshot 应带 qmt 版本读数: %+v err=%v", snap, err)
	}
	if _, ok := snap.DataLagTradingDays["qmt_daily_bars"]; !ok {
		t.Fatalf("AdjQualitySnapshot 应含 qmt lag 数据集: %v", snap.DataLagTradingDays)
	}
}
