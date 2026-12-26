package research

import (
	"errors"
	"strings"
	"testing"

	"quant-trading-v2/internal/store"
)

func seedPITStocks(t *testing.T, db *store.DB, rows []map[string]any) {
	t.Helper()
	if _, err := db.InsertRows("stocks", store.TableColumns("stocks"), rows); err != nil {
		t.Fatalf("seed stocks: %v", err)
	}
}

// TestPITUniverseContainsDelistedAtAsOf 历史 asOf 必须含当时在市/未来退市样本，当前时点剔除已退市样本。
func TestPITUniverseContainsDelistedAtAsOf(t *testing.T) {
	db, err := store.Open(t.TempDir() + "/pit_u.db")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	seedPITStocks(t, db, []map[string]any{
		{"ts_code": "600001.SH", "name": "历史后退市", "list_date": "20150101", "delist_date": "20220101"},
		{"ts_code": "600002.SH", "name": "一直在市", "list_date": "20150101", "delist_date": ""},
		{"ts_code": "600003.SH", "name": "晚上市", "list_date": "20210101", "delist_date": ""},
	})

	// 历史 asOf 20210601：600001 退市日在未来 → 仍在池；600003 已上市 → 在池。
	rep, err := PITUniverse(db, "20210601", PITUniverseOptions{ProductionEntry: true})
	if err != nil {
		t.Fatalf("历史 asOf 应通过 PITUniverse: %v", err)
	}
	got := map[string]bool{}
	for _, c := range rep.Codes {
		got[c] = true
	}
	if len(rep.Codes) != 3 || !got["600001.SH"] || !got["600002.SH"] || !got["600003.SH"] {
		t.Fatalf("20210601 时点池应含退市前样本 600001 与晚上市 600003，实得 %v", rep.Codes)
	}
	if rep.Source != "pit" || rep.Degraded {
		t.Fatalf("正常 PIT 池不应 degraded，实得 source=%q degraded=%v reason=%q", rep.Source, rep.Degraded, rep.Reason)
	}
	if rep.DelistedInPool != 1 {
		t.Fatalf("历史 asOf 应把 600001 计入 delisted_in_pool=1，实得 %d", rep.DelistedInPool)
	}

	// 当前时点 20230601：600001 已退市（delist_date<=asOf）不在池。
	rep2, err := PITUniverse(db, "20230601", PITUniverseOptions{ProductionEntry: true})
	if err != nil {
		t.Fatalf("当前 asOf 应通过: %v", err)
	}
	got2 := map[string]bool{}
	for _, c := range rep2.Codes {
		got2[c] = true
	}
	if len(rep2.Codes) != 2 || got2["600001.SH"] || !got2["600002.SH"] || !got2["600003.SH"] {
		t.Fatalf("20230601 时点池应剔除已退市 600001，实得 %v", rep2.Codes)
	}
	if rep2.DelistedInPool != 0 {
		t.Fatalf("已退市样本不在池时 delisted_in_pool 应为 0，实得 %d", rep2.DelistedInPool)
	}
}

// TestPITUniverseReportStats 校验 report 的覆盖率/退市统计/字段输出以及降级诊断路径。
func TestPITUniverseReportStats(t *testing.T) {
	db, err := store.Open(t.TempDir() + "/pit_stats.db")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	seedPITStocks(t, db, []map[string]any{
		{"ts_code": "600001.SH", "name": "后退市", "list_date": "20150101", "delist_date": "20220630"},
		{"ts_code": "600002.SH", "name": "在市", "list_date": "20160101", "delist_date": ""},
		{"ts_code": "600003.SH", "name": "缺上市日", "list_date": "", "delist_date": ""},
		{"ts_code": "600004.SH", "name": "已退市", "list_date": "20140101", "delist_date": "20200101"},
	})
	// 覆盖率 3/4=0.75 < 0.99：生产入口必须 fail-closed；仅 allow-degraded 诊断报表可见统计。
	if _, err := PITUniverse(db, "20210601", PITUniverseOptions{ProductionEntry: true}); !errors.Is(err, store.ErrPITUniverseIncomplete) {
		t.Fatalf("覆盖不足生产入口必须返回 ErrPITUniverseIncomplete，实得 %v", err)
	}
	rep, err := PITUniverse(db, "20210601", PITUniverseOptions{AllowDegraded: true})
	if err != nil {
		t.Fatalf("allow-degraded 诊断报表应返回池与读数: %v", err)
	}
	if !rep.Degraded || !strings.Contains(rep.Reason, "list_date") {
		t.Fatalf("诊断报表必须标 degraded 并写明原因: %+v", rep)
	}
	if rep.Total != 4 || rep.WithList != 3 || rep.WithDelist != 2 {
		t.Fatalf("基础计数不符: %+v", rep)
	}
	if rep.MissingList != 1 {
		t.Fatalf("MissingList 期望 1，实得 %d", rep.MissingList)
	}
	if rep.ListCoverage < 0.749 || rep.ListCoverage > 0.751 {
		t.Fatalf("ListCoverage 期望 0.75，实得 %.4f", rep.ListCoverage)
	}
	// 20210601 时点：600001（20220630 退市，未来）在池；600004 已于 20200101 退市不在池；
	// 600002 在池；600003 缺 list_date 不在池。
	if rep.PoolSize != 2 || rep.DelistedInPool != 1 {
		t.Fatalf("池/退市样本读数不符: size=%d delisted_in_pool=%d codes=%v", rep.PoolSize, rep.DelistedInPool, rep.Codes)
	}
	if rep.DelistCoverage < 0.999 || rep.DelistCoverage > 1.001 {
		t.Fatalf("DelistCoverage 期望 1（2/2 已知退市样本有日期），实得 %.4f", rep.DelistCoverage)
	}
	fields := rep.ReportFields()
	for _, k := range []string{"pit_source", "pit_list_coverage", "pit_delist_coverage", "delisted_in_pool", "pit_degraded", "pit_reason"} {
		if _, ok := fields[k]; !ok {
			t.Fatalf("ReportFields 缺键 %s: %+v", k, fields)
		}
	}
	if fields["pit_source"] != "pit" || fields["delisted_in_pool"] != 1 {
		t.Fatalf("ReportFields 值不符: %+v", fields)
	}
	if !strings.Contains(rep.Reason, "退市样本数=") {
		t.Fatalf("reason 必须带 退市样本数=，实得 %q", rep.Reason)
	}
}

// TestResearchRejectsExternalPoolInProdEntry 外部池在生产入口被拒；非生产路径显式标 pit_source=external。
func TestResearchRejectsExternalPoolInProdEntry(t *testing.T) {
	db, err := store.Open(t.TempDir() + "/pit_ext.db")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	seedPITStocks(t, db, []map[string]any{
		{"ts_code": "600001.SH", "name": "在市", "list_date": "20150101", "delist_date": ""},
		{"ts_code": "600002.SH", "name": "已退市", "list_date": "20150101", "delist_date": "20200101"},
	})
	ext := []string{"600001.SH", "600002.SH"}
	rep, err := PITUniverse(db, "20210601", PITUniverseOptions{ExternalCodes: ext, ProductionEntry: true})
	if err == nil {
		t.Fatalf("生产入口传外部池必须被拒，实得成功 rep=%+v", rep)
	}
	if !errors.Is(err, ErrExternalPoolRejected) || !errors.Is(err, store.ErrPITUniverseIncomplete) {
		t.Fatalf("必须包装 ErrExternalPoolRejected/ErrPITUniverseIncomplete，实得 %v", err)
	}
	if rep.Source != "external" || !rep.Degraded {
		t.Fatalf("被拒报告仍应标 pit_source=external/degraded: %+v", rep)
	}
	// 非生产单测/显式外部池：返回但必须带 pit_source=external 与提醒，不作为完整 PIT 结论。
	rep2, err := PITUniverse(db, "20210601", PITUniverseOptions{ExternalCodes: ext})
	if err != nil {
		t.Fatalf("非生产外部池应放行并标外部池: %v", err)
	}
	if rep2.Source != "external" || !rep2.Degraded || rep2.PoolSize != 2 {
		t.Fatalf("外部池报告字段不符: %+v", rep2)
	}
	if !strings.Contains(rep2.Reason, "未含退市样本") || !strings.Contains(rep2.Reason, "external") {
		t.Fatalf("外部池 reason 必须提醒风险: %q", rep2.Reason)
	}
	if f := rep2.ReportFields(); f["pit_source"] != "external" || f["pit_degraded"] != true {
		t.Fatalf("外部池 ReportFields 不符: %+v", f)
	}
}
