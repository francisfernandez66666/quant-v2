package btreplay

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/store"
)

// TestReplayPoolUsesUniverseAtWithStats §5.10：回放默认时点池必须走 UniverseAtWithStats，
// 把覆盖率与退市样本统计写入 poolNote 与 summary.PITUniverse（报告读数）。
func TestReplayPoolUsesUniverseAtWithStats(t *testing.T) {
	db := pitDB(t, true)
	o := &Options{
		DB: db, Start: "20210101", End: "20211231",
		Strategy: "double_bump", DataDir: t.TempDir(),
	}
	sums, _, count, err := o.collect()
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	// Start=2021：600000 在市、600625 2022 才退市（在池）、600999 2024 才上市（不在池）。
	if count != 2 {
		t.Fatalf("时点池应 2 只（含未来退市样本 600625），实得 %d", count)
	}
	for _, k := range []string{"pit_list_coverage=", "pit_delist_coverage=", "delisted_in_pool=1"} {
		if !strings.Contains(o.poolNote, k) {
			t.Fatalf("poolNote 缺 PIT 读数 %q: %s", k, o.poolNote)
		}
	}
	if len(sums) == 0 {
		t.Fatalf("collect 应至少返回一条 summary")
	}
	for i, sm := range sums {
		if sm == nil || sm.PITUniverse == nil {
			t.Fatalf("summary[%d] 必须携带 PITUniverse 统计（pit_list_coverage/delist_coverage/delisted_in_pool）", i)
		}
		u := sm.PITUniverse
		if u.Total != 3 || u.WithList != 3 || u.WithDelist != 1 || u.DelistedInPool != 1 || u.InPool != 2 {
			t.Fatalf("summary[%d] UniverseStats 不符: %+v", i, *u)
		}
		if u.ListCoverage < 0.999 || u.DelistCoverage < 0.999 {
			t.Fatalf("summary[%d] 覆盖率应为 1.0: list=%.4f delist=%.4f", i, u.ListCoverage, u.DelistCoverage)
		}
	}
}

// TestReplayFailsWhenPITCoverageLow §5.10：list_date 部分覆盖且低于 99% 时，回放必须返回
// ErrPITUniverseIncomplete（不得静默把缺日票逐出池后照跑）。与"零覆盖可见降级"旧行为区分。
func TestReplayFailsWhenPITCoverageLow(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "pit_low.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.InsertRows("stocks", store.TableColumns("stocks"), []map[string]any{
		{"ts_code": "600000.SH", "name": "有上市日1", "list_date": "20180101", "delist_date": ""},
		{"ts_code": "600625.SH", "name": "有上市日2", "list_date": "20170101", "delist_date": "20220630"},
		{"ts_code": "600999.SH", "name": "缺上市日", "list_date": "", "delist_date": ""},
	}); err != nil {
		t.Fatalf("seed stocks: %v", err)
	}
	o := &Options{
		DB: db, Start: "20210101", End: "20211231",
		Strategy: "double_bump", DataDir: t.TempDir(),
	}
	_, _, _, err = o.collect()
	if err == nil {
		t.Fatalf("list_date 覆盖 2/3 应 fail-closed，实得无错误 poolNote=%q", o.poolNote)
	}
	if !errors.Is(err, store.ErrPITUniverseIncomplete) {
		t.Fatalf("错误必须包装 store.ErrPITUniverseIncomplete（覆盖率守卫），实得 %v", err)
	}
	if !strings.Contains(err.Error(), "list_date") {
		t.Fatalf("错误应点名 list_date 覆盖不足: %v", err)
	}
}
