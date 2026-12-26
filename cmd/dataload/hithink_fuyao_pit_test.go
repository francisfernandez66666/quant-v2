package main

import (
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/store"
)

// TestIndexMembersHistoryPreserved §5.16：指数成分按日落快照必须保留历史日，
// 同日重复同步幂等替换当日、不删除旧日；供应商无历史区间时不伪造 index_member_pit，
// 仅当显式提供区间时才写规范化表。
func TestIndexMembersHistoryPreserved(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "idx_hist.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	strp := func(s string) *string { return &s }
	tag := strp("industry")
	day1 := []store.ThsIndexMemberRow{
		{Day: "20261225", IndexCode: "000300.SH", Tag: tag, StockCode: "600001.SH"},
		{Day: "20261225", IndexCode: "000300.SH", Tag: tag, StockCode: "600002.SH"},
	}
	day2 := []store.ThsIndexMemberRow{
		{Day: "20261226", IndexCode: "000300.SH", Tag: tag, StockCode: "600001.SH"},
		{Day: "20261226", IndexCode: "000300.SH", Tag: tag, StockCode: "600003.SH"},
	}
	if _, _, err := persistIndexMemberSnapshot(db, day1, nil); err != nil {
		t.Fatalf("persist day1: %v", err)
	}
	if _, _, err := persistIndexMemberSnapshot(db, day2, nil); err != nil {
		t.Fatalf("persist day2: %v", err)
	}
	// 同日重复同步（幂等）：不得把 day1 冲掉，也不得在 day2 产生重复行（PK day,index_code,stock_code）。
	if _, _, err := persistIndexMemberSnapshot(db, day2, nil); err != nil {
		t.Fatalf("persist day2 again: %v", err)
	}
	got1, err := db.ThsIndexMembersOnDay("20261225", "industry")
	if err != nil {
		t.Fatalf("ThsIndexMembersOnDay day1: %v", err)
	}
	if len(got1) != 2 {
		t.Fatalf("旧日快照 20261225 应保留 2 只，实得 %d", len(got1))
	}
	got2, err := db.ThsIndexMembersOnDay("20261226", "industry")
	if err != nil {
		t.Fatalf("ThsIndexMembersOnDay day2: %v", err)
	}
	if len(got2) != 2 || got2[0].StockCode != "600001.SH" || got2[1].StockCode != "600003.SH" {
		t.Fatalf("当日快照应为 600001/600003 各一行，实得 %+v", got2)
	}
	// 无显式历史区间时不得伪造 index_member_pit：两个 asOf 都只能走快照降级路径。
	for _, d := range []string{"20261225", "20261226"} {
		ms, st, err := db.IndexMembersPITWithStatus("000300.SH", d)
		if err != nil {
			t.Fatalf("snapshot %s: %v", d, err)
		}
		if len(ms) != 2 || st.Source != "ths_index_members_snapshot" || st.HistoryAvailable || !st.Degraded {
			t.Fatalf("%s 应走快照降级且 history_available=false: ms=%d st=%+v", d, len(ms), st)
		}
	}
	// 有显式历史区间时写 index_member_pit（规范化历史表可用）。
	ranges := []store.IndexMember{
		{IndexCode: "000905.SH", TsCode: "600010.SH", InDate: "20200101", OutDate: "", Weight: 1.0, Source: "provider"},
		{IndexCode: "000905.SH", TsCode: "600020.SH", InDate: "20200101", OutDate: "20210101", Weight: 0.8, Source: "provider"},
	}
	nSnap, nRange, err := persistIndexMemberSnapshot(db, day2, ranges)
	if err != nil {
		t.Fatalf("persist ranges: %v", err)
	}
	if nSnap == 0 || nRange != 2 {
		t.Fatalf("写入计数不符: snap=%d range=%d", nSnap, nRange)
	}
	ms, st, err := db.IndexMembersPITWithStatus("000905.SH", "20210601")
	if err != nil {
		t.Fatalf("range query: %v", err)
	}
	if len(ms) != 1 || ms[0].TsCode != "600010.SH" || st.Source != "index_member_pit" || !st.HistoryAvailable {
		t.Fatalf("显式区间应优先且历史可用: ms=%+v st=%+v", ms, st)
	}
}
