package research

import (
	"errors"
	"testing"

	"quant-trading-v2/internal/store"
)

// TestPITFinancialSeriesNoJumpAfterAsOf 财务因子必须按 ann_date 截断：asOf 之后的新公告不可提前生效，
// 公告日之前使用旧报告、公告日（含）当日切换，缺公告日行不进入 PIT。
func TestPITFinancialSeriesNoJumpAfterAsOf(t *testing.T) {
	db, err := store.Open(t.TempDir() + "/fin_pit.db")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.InsertRows("fina_indicator", store.TableColumns("fina_indicator"), []map[string]any{
		{"ts_code": "600519.SH", "end_date": "20191231", "ann_date": "20200110", "roe": 1.0, "eps": 0.5},
		{"ts_code": "600519.SH", "end_date": "20200331", "ann_date": "20200410", "roe": 2.0, "eps": 1.0},
		{"ts_code": "600519.SH", "end_date": "20200630", "ann_date": "20200810", "roe": 3.0, "eps": 1.5},
		// 缺公告日：绝不能进入 PIT，也不能覆盖同报告期。
		{"ts_code": "600519.SH", "end_date": "20181231", "ann_date": "", "roe": 9.0, "eps": 9.0},
	}); err != nil {
		t.Fatalf("seed fina_indicator: %v", err)
	}
	dates := []string{"20200109", "20200110", "20200409", "20200410", "20200809", "20200810"}
	series, err := PITFinancialSeries(db, "600519.SH", dates)
	if err != nil {
		t.Fatalf("PITFinancialSeries: %v", err)
	}
	wantRoe := []float64{0, 1.0, 1.0, 2.0, 2.0, 3.0}
	for i, d := range dates {
		if got := series[i]["roe"]; got != wantRoe[i] {
			t.Fatalf("date=%s roe 期望 %.2f（严格按 ann_date<=asOf 截断，不跳变/不泄漏），实得 %.2f",
				d, wantRoe[i], got)
		}
	}
	// 显式快照读数与缺失公告日统计（缺 ann_date 行计 1）。
	snap, err := LoadFinancialPIT(db, "600519.SH", "20200809")
	if err != nil {
		t.Fatalf("LoadFinancialPIT: %v", err)
	}
	if snap.LatestFina["roe"] != 2.0 || snap.Fina[len(snap.Fina)-1].EndDate != "20200331" {
		t.Fatalf("asOf=20200809 应使用 20200331 报告（roe=2.0），实得 %+v", snap.LatestFina)
	}
	if snap.FinMissingAnnRows != 1 || snap.MissingAnnRows != 1 {
		t.Fatalf("缺失公告日统计应为 1，实得 snap=%+v", snap)
	}
	if snap.CacheTag != "pit_fin=true" {
		t.Fatalf("财务快照必须携带 pit_fin=true 缓存标签，实得 %q", snap.CacheTag)
	}
	rf := snap.ReportFields()
	if rf["pit_fin"] != true || rf["pit_fin_missing_fina_ann_rows"] != 1 {
		t.Fatalf("ReportFields 缺 PIT 标签/缺失计数: %+v", rf)
	}
}

// TestPITIndexPoolHistoricalAndDegradedReport 指数池选股必须按历史区间优先；仅快照时在报告里
// 显式写 index_members_history_available=false/degraded=true，且权重缺失显式 unavailable。
func TestPITIndexPoolHistoricalAndDegradedReport(t *testing.T) {
	db, err := store.Open(t.TempDir() + "/idx_pit.db")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.UpsertIndexMemberPIT([]store.IndexMember{
		{IndexCode: "000300.SH", TsCode: "600001.SH", InDate: "20180101", OutDate: "", Weight: 1.0, Source: "provider"},
		{IndexCode: "000300.SH", TsCode: "600002.SH", InDate: "20180101", OutDate: "20190601", Weight: 0.9, Source: "provider"},
		{IndexCode: "000300.SH", TsCode: "600003.SH", InDate: "20190701", OutDate: "", Weight: 0.8, Source: "provider"},
	}); err != nil {
		t.Fatalf("UpsertIndexMemberPIT: %v", err)
	}
	// 区间表：asOf=20190301 应含 600001/600002，不含尚未纳入的 600003。
	rep, err := PITIndexPool(db, "000300.SH", "20190301")
	if err != nil {
		t.Fatalf("PITIndexPool historical: %v", err)
	}
	codes := PITIndexMemberCodes(rep)
	if len(codes) != 2 || codes[0] != "600001.SH" || codes[1] != "600002.SH" {
		t.Fatalf("历史区间选股不符（应含 600001/600002，不含未来纳入 600003）: %v", codes)
	}
	if rep.Degraded || !rep.HistoryAvailable || rep.Source != "index_member_pit" {
		t.Fatalf("区间表命中应非降级且 history_available=true: %+v", rep)
	}
	rf := rep.ReportFields()
	if rf["index_members_history_available"] != true || rf["index_pit_degraded"] != false {
		t.Fatalf("历史区间 ReportFields 不符: %+v", rf)
	}
	// asOf=20190702：600002 已剔除、600003 已纳入。
	rep2, err := PITIndexPool(db, "000300.SH", "20190702")
	if err != nil {
		t.Fatalf("PITIndexPool after switch: %v", err)
	}
	codes2 := PITIndexMemberCodes(rep2)
	if len(codes2) != 2 || codes2[0] != "600001.SH" || codes2[1] != "600003.SH" {
		t.Fatalf("换成分后区间选股不符: %v", codes2)
	}

	// 仅日快照：000905.SH 在 20191001 有快照，asOf=20191003 差 2 天 <=5 可查但必须标 degraded。
	if _, err := db.UpsertThsIndexMembers([]store.ThsIndexMemberRow{
		{Day: "20191001", IndexCode: "000905.SH", StockCode: "600010.SH"},
		{Day: "20191001", IndexCode: "000905.SH", StockCode: "600011.SH"},
	}); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	srep, err := PITIndexPool(db, "000905.SH", "20191003")
	if err != nil {
		t.Fatalf("PITIndexPool snapshot: %v", err)
	}
	if !srep.Degraded || srep.HistoryAvailable || srep.Source != "ths_index_members_snapshot" {
		t.Fatalf("仅快照指数必须标 degraded 且 history_available=false: %+v", srep)
	}
	if srep.StaleDays != 2 || srep.MemberCount != 2 {
		t.Fatalf("快照状态读数不符: %+v", srep)
	}
	sfields := srep.ReportFields()
	status, ok := sfields["index_pit_status"].(map[string]any)
	if !ok {
		t.Fatalf("ReportFields 缺 index_pit_status: %+v", sfields)
	}
	if status["index_members_history_available"] != false || sfields["index_members_history_available"] != false {
		t.Fatalf("报告必须显式写 index_members_history_available=false: %+v", sfields)
	}
	if status["degraded"] != true || status["snapshot_day"] != "20191001" {
		t.Fatalf("index_pit_status 降级读数不符: %+v", status)
	}
	// 权重：000905.SH 没有任何显式权重 → 必须 ErrIndexWeightUnavailable，不得等权冒充。
	if _, err := db.IndexWeightPIT("000905.SH", "20191003"); !errors.Is(err, store.ErrIndexWeightUnavailable) {
		t.Fatalf("无显式权重必须返回 ErrIndexWeightUnavailable，实得 %v", err)
	}
	// 过期快照（>5 天）必须 stale。
	if _, err := db.IndexMembersPIT("000905.SH", "20191020"); !errors.Is(err, store.ErrIndexMembersStale) {
		t.Fatalf("快照过期必须返回 ErrIndexMembersStale，实得 %v", err)
	}
}
