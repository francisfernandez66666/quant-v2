// account_sizing_test.go — §DYN-SIZE P6 账户级读数回归（止损次数 / 权益回撤 / 总仓位占比）。
//
// 三条锁：
//
//	① 止损次数与 TodayRealizedPnl **同源**（fills_effective 卖出腿），按 (代码, 交易日) 去重——
//	   同一笔止损被拆成多次部分成交仍算一次清仓；止盈/减仓/买入/他账号/窗外一律不计；
//	   冒号分段语义（`:止损:`）而不是子串——`止损提示` 这类新类别不得误命中。
//	② 权益回撤取窗口内峰值 vs 最新点；无快照 → 弃权（ok=false），绝不当作"无回撤"；
//	   <=0 的权益读数拒收（"未回报"与"真爆仓"无法区分，不落伪零）。
//	③ 总仓位占比直接取券商回报的 real_account（分子分母同刻同源）。
//
// English: P6 account-reading regression — the stop-loss count shares TodayRealizedPnl's sell-leg
// caliber and dedups per (code, day); the drawdown reads peak vs latest and abstains without
// snapshots; the total-position ratio comes from the broker-reported account row.
package store

import (
	"math"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
)

// slFill 构造一笔带 signal_id 的卖出成交（止损清仓口径）。
func slFill(orderID, code, signalID, tradedAt string) RealFill {
	f := fill(orderID, "", code, "卖出", tradedAt)
	f.SignalID = signalID
	return f
}

// TestStopLossExitCountDedupsPartialFills 同一笔止损的部分成交算一次；代码/日期不同各算一次。
func TestStopLossExitCountDedupsPartialFills(t *testing.T) {
	db := newRiskTestDB(t)
	seed := []RealFill{
		// 600001 当日止损，拆成两笔部分成交 → 1 次
		slFill("S1", "600001.SH", "sell:600001:止损:2026-10-16:r500", "2026-10-16 09:35:00"),
		slFill("S1", "600001.SH", "sell:600001:止损:2026-10-16:r500", "2026-10-16 09:35:04"),
		// 600002 当日止损 → 第 2 次
		slFill("S2", "600002.SH", "sell:600002:止损:2026-10-16", "2026-10-16 10:00:00"),
		// 600001 次日又止损 → 第 3 次（同码不同日不并）
		slFill("S3", "600001.SH", "sell:600001:止损:2026-10-15", "2026-10-15 09:40:00"),
	}
	for i, f := range seed {
		if err := db.ApplyRealFill(f); err != nil {
			t.Fatalf("ApplyRealFill #%d: %v", i, err)
		}
	}
	// 窗 [10-15, 10-16] → 3 次
	n, err := db.StopLossExitCount("u_rg", "2026-10-15", "2026-10-16")
	if err != nil {
		t.Fatalf("StopLossExitCount: %v", err)
	}
	if n != 3 {
		t.Fatalf("止损清仓应为 3 次（同码同日两笔部分成交算 1）got=%d", n)
	}
	// 只收当日 → 2 次
	if n, err = db.StopLossExitCount("u_rg", "2026-10-16", "2026-10-16"); err != nil || n != 2 {
		t.Fatalf("10-16 应为 2 次, got %d err=%v", n, err)
	}
	// 他账号 → 0
	if n, err = db.StopLossExitCount("u_none", "2026-10-15", "2026-10-16"); err != nil || n != 0 {
		t.Fatalf("他账号应为 0, got %d err=%v", n, err)
	}
}

// TestStopLossExitCountIgnoresOtherClasses 止盈/减仓/买入/非止损类卖出一律不计；
// 且「止损提示」不得被子串命中（冒号分段语义）。
func TestStopLossExitCountIgnoresOtherClasses(t *testing.T) {
	db := newRiskTestDB(t)
	seed := []RealFill{
		slFill("A1", "600011.SH", "sell:600011:止盈:2026-10-16", "2026-10-16 09:35:00"),
		slFill("A2", "600012.SH", "sell:600012:减仓:2026-10-16", "2026-10-16 09:36:00"),
		slFill("A3", "600013.SH", "sell:600013:m8:2026-10-16", "2026-10-16 09:37:00"),
		// 冒号分段语义：整段必须等于「止损」，含「止损」的其它段不得命中
		slFill("A4", "600014.SH", "sell:600014:止损提示:2026-10-16", "2026-10-16 09:38:00"),
		// 无 signal_id（券商手工单）：不是我们触发的止损，不计
		slFill("A5", "600015.SH", "", "2026-10-16 09:39:00"),
		// 买入方向即便 signal_id 像止损也不计（口径是卖出腿）
		func() RealFill {
			f := fill("A6", "", "600016.SH", "买入", "2026-10-16 09:40:00")
			f.SignalID = "buy:600016:止损:2026-10-16"
			return f
		}(),
		// 真·止损一条：反证腿（证明上面的 0 不是"查询坏了"）
		slFill("A7", "600017.SH", "sell:600017:止损:2026-10-16", "2026-10-16 09:41:00"),
	}
	for i, f := range seed {
		if err := db.ApplyRealFill(f); err != nil {
			t.Fatalf("ApplyRealFill #%d: %v", i, err)
		}
	}
	n, err := db.StopLossExitCount("u_rg", "2026-10-16", "2026-10-16")
	if err != nil {
		t.Fatalf("StopLossExitCount: %v", err)
	}
	if n != 1 {
		t.Fatalf("只有一条真止损应计入, got=%d", n)
	}
}

// TestStopLossExitCountTruncatedSignalID 柜台把 signal_id 截到 24 位时「止损」段仍在头部，仍可命中。
func TestStopLossExitCountTruncatedSignalID(t *testing.T) {
	db := newRiskTestDB(t)
	// 完整键 sell:600519:止损:2026-10-16 共 25 字符 → 截到 24 = ...2026-10-1
	if err := db.ApplyRealFill(slFill("T1", "600519.SH", "sell:600519:止损:2026-10-1", "2026-10-16 10:00:00")); err != nil {
		t.Fatalf("ApplyRealFill: %v", err)
	}
	n, err := db.StopLossExitCount("u_rg", "2026-10-16", "2026-10-16")
	if err != nil || n != 1 {
		t.Fatalf("截断键应仍命中止损段, got=%d err=%v", n, err)
	}
}

// TestEquityDrawdownPeakToTrough 峰谷回撤：窗口内峰值 vs 最新点；单点=0；空窗=弃权。
func TestEquityDrawdownPeakToTrough(t *testing.T) {
	db := newRiskTestDB(t)
	for day, eq := range map[string]float64{
		"2026-10-13": 100000,
		"2026-10-14": 120000, // 峰值
		"2026-10-15": 108000,
		"2026-10-16": 90000, // 最新
	} {
		if err := db.RecordEquitySnapshot("u_rg", day, eq); err != nil {
			t.Fatalf("RecordEquitySnapshot %s: %v", day, err)
		}
	}
	dd, ok, err := db.EquityDrawdown("u_rg", "2026-10-13", "2026-10-16")
	if err != nil || !ok {
		t.Fatalf("EquityDrawdown ok/err = %v/%v", ok, err)
	}
	// (120000-90000)/120000 = 0.25
	if dd < 0.2499 || dd > 0.2501 {
		t.Fatalf("回撤应为 0.25, got=%.4f", dd)
	}
	// 窗口只含峰值那一天 → 单点 0（合法读数）
	if dd, ok, err = db.EquityDrawdown("u_rg", "2026-10-14", "2026-10-14"); err != nil || !ok || dd != 0 {
		t.Fatalf("单点应 0/true, got %.4f/%v/%v", dd, ok, err)
	}
	// 窗口内无快照 → 弃权
	if dd, ok, err = db.EquityDrawdown("u_rg", "2026-01-01", "2026-01-31"); err != nil || ok || dd != 0 {
		t.Fatalf("空窗应弃权, got %.4f/%v/%v", dd, ok, err)
	}
	// 无快照账号 → 弃权
	if _, ok, err = db.EquityDrawdown("u_none", "2026-01-01", "2026-12-31"); err != nil || ok {
		t.Fatalf("无快照账号应弃权, ok=%v err=%v", ok, err)
	}
}

// TestRecordEquitySnapshotRejectsNonPositive <=0 的权益读数不落库（"未回报"与"真爆仓"不可区分）。
func TestRecordEquitySnapshotRejectsNonPositive(t *testing.T) {
	db := newRiskTestDB(t)
	for _, eq := range []float64{0, -1} {
		if err := db.RecordEquitySnapshot("u_rg", "2026-10-16", eq); err != nil {
			t.Fatalf("RecordEquitySnapshot(%v): %v", eq, err)
		}
	}
	if _, ok, err := db.EquityDrawdown("u_rg", "", "2026-10-16"); err != nil || ok {
		t.Fatalf("非正权益不应落库, ok=%v err=%v", ok, err)
	}
	// 同日覆盖：后写覆盖先写（幂等 upsert）
	_ = db.RecordEquitySnapshot("u_rg", "2026-10-16", 50000)
	_ = db.RecordEquitySnapshot("u_rg", "2026-10-16", 80000)
	var n int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM real_equity_daily WHERE user_id='u_rg'`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("同日应只有一行, got=%d", n)
	}
}

// TestAccountSizingReadingsTotalPosPct 总仓位占比取券商回报的 real_account（市值/总资产）。
func TestAccountSizingReadingsTotalPosPct(t *testing.T) {
	db := newRiskTestDB(t)
	if err := db.UpsertRealAccount(RealAccount{
		UserID: "u_rg", AvailableCash: 20000, TotalAsset: 100000, MarketValue: 80000,
	}); err != nil {
		t.Fatalf("UpsertRealAccount: %v", err)
	}
	sl, dd, tp, ok := db.AccountSizingReadings("u_rg", "2026-10-01", "2026-10-16")
	if !ok {
		t.Fatal("账本可用应 ok=true")
	}
	if tp < 0.7999 || tp > 0.8001 {
		t.Fatalf("总仓位占比应为 0.80, got=%.4f", tp)
	}
	if sl != 0 || dd != 0 {
		t.Fatalf("无止损/无权益序列应保持零值, got sl=%d dd=%.4f", sl, dd)
	}
}

// TestAccountSizingReadingsAbstains 无任何读数时仍 ok=true（账本可用），三个读数保持零值——
// 由 signalctl 侧的上限因子逐个弃权；只有 d==nil 才整组弃权。
func TestAccountSizingReadingsAbstains(t *testing.T) {
	db := newRiskTestDB(t)
	sl, dd, tp, ok := db.AccountSizingReadings("u_empty", "2026-10-01", "2026-10-16")
	if !ok || sl != 0 || dd != 0 || tp != 0 {
		t.Fatalf("空账本应零值且 ok=true, got %d/%.4f/%.4f/%v", sl, dd, tp, ok)
	}
	var nilDB *DB
	if _, _, _, ok := nilDB.AccountSizingReadings("u_empty", "", "2026-10-16"); ok {
		t.Fatal("nil DB 应整组弃权")
	}
}

// TestRecordEquitySnapshotRejectsNonFiniteAndBadDay 新契约：NaN/Inf 权益与畸形/非法日历日
// 同样静默 return nil、不落库、不写伪零；updated_at 使用北京时间墙钟。
func TestRecordEquitySnapshotRejectsNonFiniteAndBadDay(t *testing.T) {
	db := newRiskTestDB(t)
	badEquities := []float64{math.NaN(), math.Inf(1), math.Inf(-1)}
	for _, eq := range badEquities {
		if err := db.RecordEquitySnapshot("u_rg", "2026-10-16", eq); err != nil {
			t.Fatalf("RecordEquitySnapshot(%v) 应静默 return nil, got %v", eq, err)
		}
	}
	badDays := []string{"2026-2-3", "2026-13-01", "2026-02-30", "2026/10/16", "20261016", " 2026-10-16"}
	for _, day := range badDays {
		if err := db.RecordEquitySnapshot("u_rg", day, 100000); err != nil {
			t.Fatalf("非法 day=%q 应静默 return nil, got %v", day, err)
		}
	}
	_ = db.ensureRealEquityTable()
	var n int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM real_equity_daily WHERE user_id='u_rg'`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Fatalf("非法权益/日期不得落库, got rows=%d", n)
	}
	// 合法写入：updated_at 必须是北京时间墙钟 "YYYY-MM-DD HH:MM:SS"（不依赖宿主机时区）。
	before := cntime.In(time.Now())
	if err := db.RecordEquitySnapshot("u_rg", "2026-10-16", 123456); err != nil {
		t.Fatalf("RecordEquitySnapshot: %v", err)
	}
	after := cntime.In(time.Now())
	var ua string
	if err := db.db.QueryRow(`SELECT updated_at FROM real_equity_daily WHERE user_id='u_rg' AND day='2026-10-16'`).Scan(&ua); err != nil {
		t.Fatalf("read updated_at: %v", err)
	}
	parsed, err := time.ParseInLocation("2006-01-02 15:04:05", ua, cntime.Loc)
	if err != nil {
		t.Fatalf("updated_at=%q 不是北京墙钟格式: %v", ua, err)
	}
	if parsed.Before(before.Add(-2*time.Second)) || parsed.After(after.Add(2*time.Second)) {
		t.Fatalf("updated_at=%q 与当前北京时间偏差过大 (before=%v after=%v)", ua, before, after)
	}
}

// TestEquityDrawdownExcludesClassifiedFlows 读取时调整：仅 op=set_cash 且 flow_kind IN
// (external,dividend) 参与；fee/未分类/非 set_cash 残留不参与；窗口外流水经 F_before 抵消；
// 历史 real_equity_daily 不被改写；无数据 ok=false。
func TestEquityDrawdownExcludesClassifiedFlows(t *testing.T) {
	db := newRiskTestDB(t)
	uid := "u_adj"
	seedEquity := map[string]float64{
		"2026-10-10": 100000,
		"2026-10-11": 110000, // 窗口内峰值（窗口 [10-11, 10-12]）
		"2026-10-12": 120000, // 最新
	}
	for day, eq := range seedEquity {
		if err := db.RecordEquitySnapshot(uid, day, eq); err != nil {
			t.Fatalf("RecordEquitySnapshot %s: %v", day, err)
		}
	}
	// 先播种手动资金基线，再用 AdjustManualBook 落分类流水（真实写入路径）。
	if _, _, err := db.PutManualPositions(uid, nil, "2026-10-09 10:00:00"); err != nil {
		t.Fatalf("PutManualPositions: %v", err)
	}
	if err := db.PutManualAccount(uid, 50000, true, 0, "2026-10-09 10:00:00"); err != nil {
		t.Fatalf("PutManualAccount: %v", err)
	}
	setCash := func(day string, cash float64, kind string) {
		t.Helper()
		if _, err := db.AdjustManualBook(uid, ManualAdjustReq{
			Op: ManualOpSetCash, Cash: &cash, FlowKind: kind, AsOf: day + " 15:00:00",
		}, day); err != nil {
			t.Fatalf("set_cash %s kind=%q: %v", day, kind, err)
		}
	}
	// 窗口前外部流入 +10000（F_before，用于验证从窗口内调整中被抵消）
	if _, err := db.AdjustManualBook(uid, ManualAdjustReq{
		Op: ManualOpSetCash, Cash: floatPtr(60000), FlowKind: "external", AsOf: "2026-10-09 15:00:00",
	}, "2026-10-09"); err != nil {
		t.Fatalf("set_cash before window: %v", err)
	}
	_ = setCash
	// 2026-10-12：外部流入 +20000、分红 +5000 → adj(10-12)=120000-25000=95000
	if _, err := db.AdjustManualBook(uid, ManualAdjustReq{
		Op: ManualOpSetCash, Cash: floatPtr(80000), FlowKind: "external", AsOf: "2026-10-12 10:00:00",
	}, "2026-10-12"); err != nil {
		t.Fatalf("set_cash external: %v", err)
	}
	if _, err := db.AdjustManualBook(uid, ManualAdjustReq{
		Op: ManualOpSetCash, Cash: floatPtr(85000), FlowKind: "dividend", AsOf: "2026-10-12 11:00:00",
	}, "2026-10-12"); err != nil {
		t.Fatalf("set_cash dividend: %v", err)
	}
	// fee 与未分类 set_cash：不调整
	if _, err := db.AdjustManualBook(uid, ManualAdjustReq{
		Op: ManualOpSetCash, Cash: floatPtr(84000), FlowKind: "fee", AsOf: "2026-10-12 12:00:00",
	}, "2026-10-12"); err != nil {
		t.Fatalf("set_cash fee: %v", err)
	}
	if _, err := db.AdjustManualBook(uid, ManualAdjustReq{
		Op: ManualOpSetCash, Cash: floatPtr(84000), FlowKind: "", AsOf: "2026-10-12 13:00:00",
	}, "2026-10-12"); err != nil {
		t.Fatalf("set_cash unclassified: %v", err)
	}
	// 非 set_cash 残留 flow_kind（绕过写口直接插旧数据）：读取层必须忽略。
	if _, err := db.db.Exec(`INSERT INTO manual_flows
		(user_id, day, ts_code, op, side, qty, price, amount_delta, cash_after, seeded_from, asof, created_at, flow_kind)
		VALUES (?, '2026-10-12', '600000.SH', 'add', '买入', 100, 10, 50000, 0, 'manual', '2026-10-12 14:00:00', '2026-10-12 14:00:00', 'external')`, uid); err != nil {
		t.Fatalf("insert residual add flow: %v", err)
	}

	dd, ok, err := db.EquityDrawdown(uid, "2026-10-11", "2026-10-12")
	if err != nil || !ok {
		t.Fatalf("EquityDrawdown ok/err = %v/%v", ok, err)
	}
	// peak=110000, latest=95000 → dd=15000/110000
	want := 15000.0 / 110000.0
	if math.Abs(dd-want) > 1e-9 {
		t.Fatalf("调整后回撤应为 %.9f, got %.9f", want, dd)
	}
	// 窗口只含 10-12：F_before 抵消窗口前流入，adj=95000 单点 → dd=0
	if dd2, ok2, err2 := db.EquityDrawdown(uid, "2026-10-12", "2026-10-12"); err2 != nil || !ok2 || dd2 != 0 {
		t.Fatalf("单点窗口应 0/true, got %.4f/%v/%v", dd2, ok2, err2)
	}
	// 另一账号不受影响；无数据 ok=false
	if _, ok3, err3 := db.EquityDrawdown("u_other", "2026-10-11", "2026-10-12"); err3 != nil || ok3 {
		t.Fatalf("他账号应 ok=false, got ok=%v err=%v", ok3, err3)
	}
	// 历史 real_equity_daily 绝不被读取调整改写
	for day, eq := range seedEquity {
		var got float64
		if err := db.db.QueryRow(`SELECT equity FROM real_equity_daily WHERE user_id=? AND day=?`, uid, day).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != eq {
			t.Fatalf("历史权益 %s 被改写: got %v want %v", day, got, eq)
		}
	}
}

// TestEquityDrawdownFlowQueryFailureReturnsError 流水查询失败必须返回 error（不静默按未调整序列算）。
func TestEquityDrawdownFlowQueryFailureReturnsError(t *testing.T) {
	db := newRiskTestDB(t)
	if err := db.RecordEquitySnapshot("u_err", "2026-10-11", 100000); err != nil {
		t.Fatal(err)
	}
	// 造一张有 flow_kind 但缺 amount_delta 的畸形 manual_flows：ensureManualBook 不补该列，
	// 应该选中 manual_flows 时查询失败 → EquityDrawdown 返回 error。
	if _, err := db.db.Exec(`DROP TABLE IF EXISTS manual_flows`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`CREATE TABLE manual_flows (
		id INTEGER, user_id TEXT, day TEXT, ts_code TEXT, op TEXT, flow_kind TEXT
	)`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.EquityDrawdown("u_err", "2026-10-11", "2026-10-11"); err == nil {
		t.Fatal("manual_flows 查询失败必须返回 error，不得回退未调整序列")
	}
}

func floatPtr(v float64) *float64 { return &v }
