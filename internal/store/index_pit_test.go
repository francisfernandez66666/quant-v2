package store

import (
	"errors"
	"testing"
)

// seedIndexSnapshot 按日写入 ths_index_members 快照（走 UpsertThsIndexMembers，验证逐日保留）。
func seedIndexSnapshot(t *testing.T, db *DB, indexCode, day string, codes []string) {
	t.Helper()
	rows := make([]ThsIndexMemberRow, 0, len(codes))
	for _, c := range codes {
		rows = append(rows, ThsIndexMemberRow{Day: day, IndexCode: indexCode, StockCode: c})
	}
	if _, err := db.UpsertThsIndexMembers(rows); err != nil {
		t.Fatalf("UpsertThsIndexMembers(%s %s): %v", indexCode, day, err)
	}
}

// TestIndexMembersPITSnapshot 锁定日快照回退：只取 <=asOf 最近快照、不用未来快照、并显式标降级。
func TestIndexMembersPITSnapshot(t *testing.T) {
	db := testDB(t)
	seedIndexSnapshot(t, db, "000300.SH", "20200102", []string{"600001.SH", "600002.SH"})
	seedIndexSnapshot(t, db, "000300.SH", "20200103", []string{"600001.SH", "600003.SH"})
	seedIndexSnapshot(t, db, "000300.SH", "20200110", []string{"600009.SH"})

	// asOf=20200105：最近 <=asOf 快照是 20200103，必须排除 20200110 未来快照。
	ms, st, err := db.IndexMembersPITWithStatus("000300.SH", "20200105")
	if err != nil {
		t.Fatalf("IndexMembersPITWithStatus: %v", err)
	}
	if len(ms) != 2 {
		t.Fatalf("应返回 20200103 快照 2 只，实得 %+v", ms)
	}
	got := map[string]bool{}
	for _, m := range ms {
		got[m.TsCode] = true
		if m.Weight != 0 {
			t.Fatalf("快照降级不得伪造权重: %+v", m)
		}
	}
	if !got["600001.SH"] || !got["600003.SH"] || got["600009.SH"] || got["600002.SH"] {
		t.Fatalf("应取 <=asOf 最近快照（600001/600003），实得 %v", got)
	}
	if st.SnapshotDay != "20200103" || st.StaleDays != 2 {
		t.Fatalf("SnapshotDay/StaleDays 不符: %+v", st)
	}
	if !st.Degraded || st.HistoryAvailable || st.Source != "ths_index_members_snapshot" {
		t.Fatalf("快照回退必须标降级且 history_available=false: %+v", st)
	}
	if !containsStr(st.Reason, "快照") && !containsStr(st.Reason, "snapshot") {
		t.Fatalf("降级原因应说明仅快照/历史不可知: %q", st.Reason)
	}

	// 只有一个更晚的快照时，asOf 更早 -> 禁止未来回填，返回 stale/unavailable。
	seedIndexSnapshot(t, db, "000905.SH", "20200110", []string{"600100.SH"})
	if _, _, err := db.IndexMembersPITWithStatus("000905.SH", "20200105"); !errors.Is(err, ErrIndexMembersStale) {
		t.Fatalf("只有未来快照应返回 ErrIndexMembersStale，实得 %v", err)
	}
	// 公开 API 同口径。
	ms2, err := db.IndexMembersPIT("000300.SH", "20200105")
	if err != nil || len(ms2) != 2 {
		t.Fatalf("IndexMembersPIT 不一致: len=%d err=%v", len(ms2), err)
	}
}

func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// TestIndexMembersPITStaleBeyondMaxAge 锁定 maxStaleDays=5 阈值与自定义上限。
func TestIndexMembersPITStaleBeyondMaxAge(t *testing.T) {
	db := testDB(t)
	seedIndexSnapshot(t, db, "000300.SH", "20200102", []string{"600001.SH"})

	// 20200102 -> 20200107 相隔 5 天（<=5 放行）。
	if _, st, err := db.IndexMembersPITWithStatus("000300.SH", "20200107"); err != nil {
		t.Fatalf("5 天应放行（<=maxStaleDays=5），实得 err=%v st=%+v", err, st)
	}
	// 20200102 -> 20200108 相隔 6 天（>5 必须 stale）。
	ms, st, err := db.IndexMembersPITWithStatus("000300.SH", "20200108")
	if !errors.Is(err, ErrIndexMembersStale) {
		t.Fatalf("6 天应返回 ErrIndexMembersStale，实得 err=%v st=%+v", err, st)
	}
	if len(ms) != 0 {
		t.Fatalf("过期快照不得返回成分: %+v", ms)
	}
	if st.StaleDays != 6 || !st.Degraded || st.SnapshotDay != "20200102" {
		t.Fatalf("过期状态读数不符: %+v", st)
	}
	// 自定义 maxStaleDays=10 时可放行 6 天。
	if _, st2, err2 := db.IndexMembersPITWithStatus("000300.SH", "20200108", 10); err2 != nil || st2.StaleDays != 6 {
		t.Fatalf("maxStaleDays=10 应放行 6 天，实得 err=%v st=%+v", err2, st2)
	}
	// 公开 API 带同一默认阈值。
	if _, err := db.IndexMembersPIT("000300.SH", "20200108"); !errors.Is(err, ErrIndexMembersStale) {
		t.Fatalf("IndexMembersPIT 默认阈值应失败，实得 %v", err)
	}
}

// TestIndexMembersPITRangeTable 锁定规范化区间表优先：in_date<=asOf 且 (out_date 空或 >asOf)，
// 当日剔除（out_date==asOf）不在池，未来纳入（in_date>asOf）不在池，且 history_available=true。
func TestIndexMembersPITRangeTable(t *testing.T) {
	db := testDB(t)
	if _, err := db.UpsertIndexMemberPIT([]IndexMember{
		{IndexCode: "000300.SH", TsCode: "600001.SH", InDate: "20180101", OutDate: "", Weight: 1.2, Source: "provider"},
		{IndexCode: "000300.SH", TsCode: "600002.SH", InDate: "20180101", OutDate: "20200105", Weight: 0.8, Source: "provider"},
		{IndexCode: "000300.SH", TsCode: "600003.SH", InDate: "20200106", OutDate: "", Weight: 0, Source: "provider"},
	}); err != nil {
		t.Fatalf("UpsertIndexMemberPIT: %v", err)
	}
	// 同时放一份近期旧快照，验证区间表优先（不会被快照降级覆盖）。
	seedIndexSnapshot(t, db, "000300.SH", "20200103", []string{"600099.SH"})

	ms, st, err := db.IndexMembersPITWithStatus("000300.SH", "20200105")
	if err != nil {
		t.Fatalf("IndexMembersPITWithStatus range: %v", err)
	}
	if st.Source != "index_member_pit" || st.Degraded || !st.HistoryAvailable {
		t.Fatalf("区间表命中应标 history_available=true 且不降级: %+v", st)
	}
	if len(ms) != 1 || ms[0].TsCode != "600001.SH" {
		t.Fatalf("asOf=20200105 应只含 600001（600002 out_date==asOf 当日已剔除；600003 未来纳入），实得 %+v", ms)
	}
	if ms[0].Weight != 1.2 || ms[0].Source != "provider" {
		t.Fatalf("区间行权重/来源应原样带出: %+v", ms[0])
	}
	// out_date 当日已剔除；前一日仍在内。
	msPrev, _, err := db.IndexMembersPITWithStatus("000300.SH", "20200104")
	if err != nil || len(msPrev) != 2 {
		t.Fatalf("asOf=20200104 应含 600001/600002，实得 len=%d err=%v", len(msPrev), err)
	}
	// 新纳入日当日生效。
	msNew, _, err := db.IndexMembersPITWithStatus("000300.SH", "20200106")
	if err != nil {
		t.Fatalf("asOf=20200106: %v", err)
	}
	got := map[string]bool{}
	for _, m := range msNew {
		got[m.TsCode] = true
	}
	if len(got) != 2 || !got["600001.SH"] || !got["600003.SH"] {
		t.Fatalf("asOf=20200106 应含 600001+600003，实得 %+v", msNew)
	}
	// 同一代码多段区间：取生效中且 in_date 最新的一段（后续复用权重/来源）。
	if _, err := db.UpsertIndexMemberPIT([]IndexMember{
		{IndexCode: "000300.SH", TsCode: "600002.SH", InDate: "20200110", OutDate: "", Weight: 2.5, Source: "readd"},
	}); err != nil {
		t.Fatalf("UpsertIndexMemberPIT readd: %v", err)
	}
	msRe, _, err := db.IndexMembersPITWithStatus("000300.SH", "20200112")
	if err != nil {
		t.Fatalf("asOf=20200112: %v", err)
	}
	for _, m := range msRe {
		if m.TsCode == "600002.SH" && (m.InDate != "20200110" || m.Weight != 2.5 || m.Source != "readd") {
			t.Fatalf("重复纳入应取生效最新区间，实得 %+v", m)
		}
	}
	// 公开 API 返回全量成员。
	if all, err := db.IndexMembersPIT("000300.SH", "20200112"); err != nil || len(all) != 3 {
		t.Fatalf("asOf=20200112 应含 3 只，实得 len=%d err=%v", len(all), err)
	}
}

// TestIndexWeightPITUnavailable 锁定无显式权重时必须显式报 ErrIndexWeightUnavailable，
// 不得用等权/0 冒充；有显式 index_weight 时才返回；区间表 weight>0 也可作为显式权重来源。
func TestIndexWeightPITUnavailable(t *testing.T) {
	db := testDB(t)
	// 1) 无 index_weight 表、区间表有成员但无 weight -> 必须显式 unavailable。
	if _, err := db.UpsertIndexMemberPIT([]IndexMember{
		{IndexCode: "000300.SH", TsCode: "600001.SH", InDate: "20180101", OutDate: ""},
		{IndexCode: "000300.SH", TsCode: "600002.SH", InDate: "20180101", OutDate: ""},
	}); err != nil {
		t.Fatalf("UpsertIndexMemberPIT: %v", err)
	}
	seedIndexSnapshot(t, db, "000300.SH", "20200103", []string{"600001.SH", "600002.SH"})
	if _, err := db.IndexWeightPIT("000300.SH", "20200103"); !errors.Is(err, ErrIndexWeightUnavailable) {
		t.Fatalf("无显式权重必须返回 ErrIndexWeightUnavailable，实得 %v", err)
	}
	// 2) index_weight 表存在但无 <=asOf 行 -> 仍 unavailable（禁止等权 0.5/0.5 冒充）。
	if _, err := db.db.Exec(`CREATE TABLE index_weight (
		index_code TEXT NOT NULL, trade_date TEXT NOT NULL, con_code TEXT NOT NULL, weight REAL,
		PRIMARY KEY (index_code, trade_date, con_code))`); err != nil {
		t.Fatalf("create index_weight: %v", err)
	}
	if _, err := db.db.Exec(`INSERT INTO index_weight(index_code,trade_date,con_code,weight)
		VALUES('000300.SH','20200110','600001.SH',10.0)`); err != nil {
		t.Fatalf("seed index_weight future: %v", err)
	}
	if _, err := db.IndexWeightPIT("000300.SH", "20200103"); !errors.Is(err, ErrIndexWeightUnavailable) {
		t.Fatalf("只有未来权重行时不得泄漏/回填，必须 ErrIndexWeightUnavailable，实得 %v", err)
	}
	// 3) 有 <=asOf 显式权重 -> 原值返回（可多行），且不混入未来日期。
	if _, err := db.db.Exec(`INSERT INTO index_weight(index_code,trade_date,con_code,weight)
		VALUES('000300.SH','20200103','600001.SH',60.0),('000300.SH','20200103','600002.SH',40.0)`); err != nil {
		t.Fatalf("seed index_weight: %v", err)
	}
	w, err := db.IndexWeightPIT("000300.SH", "20200103")
	if err != nil {
		t.Fatalf("IndexWeightPIT: %v", err)
	}
	if len(w) != 2 || w["600001.SH"] != 60.0 || w["600002.SH"] != 40.0 {
		t.Fatalf("显式权重原值返回不符: %+v", w)
	}
	// 4) 区间表显式 weight>0 且无 index_weight 时可用；weight 为空/0 的行不得被当成权重。
	if _, err := db.UpsertIndexMemberPIT([]IndexMember{
		{IndexCode: "000905.SH", TsCode: "600010.SH", InDate: "20180101", OutDate: "", Weight: 1.5},
	}); err != nil {
		t.Fatalf("UpsertIndexMemberPIT weight: %v", err)
	}
	w2, err := db.IndexWeightPIT("000905.SH", "20200103")
	if err != nil || len(w2) != 1 || w2["600010.SH"] != 1.5 {
		t.Fatalf("区间表显式 weight 应可用: w=%+v err=%v", w2, err)
	}
	// 区间表有成员但 weight=0 -> unavailable。
	if _, err := db.UpsertIndexMemberPIT([]IndexMember{
		{IndexCode: "000016.SH", TsCode: "600020.SH", InDate: "20180101", OutDate: "", Weight: 0},
	}); err != nil {
		t.Fatalf("UpsertIndexMemberPIT zero weight: %v", err)
	}
	if _, err := db.IndexWeightPIT("000016.SH", "20200103"); !errors.Is(err, ErrIndexWeightUnavailable) {
		t.Fatalf("weight=0 不得当显式权重，必须 ErrIndexWeightUnavailable，实得 %v", err)
	}
}
