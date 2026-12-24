// crowding_test.go — §NSHAPE-EVENT-QUANT P2-③ 拥挤度代理纯函数单测：
// 分桶/并发峰值/样本不足 null/空输入/无法归因计数。
package eventstudy

import "testing"

func fptr(v float64) *float64 { return &v }

func TestCrowdingBucketsAndPeak(t *testing.T) {
	orders := []CrowdingOrder{
		// 09:30-10:00：两笔 dragon + 一笔 n_shape + 一笔 momentum（非特权）
		{Day: "2026-12-01", TimeBucket: "09:30-10:00", CreatedAt: "2026-12-01 09:31:00", Strategy: "dragon", Notional: 10000, Filled: true, SlippageBps: fptr(20)},
		{Day: "2026-12-01", TimeBucket: "09:30-10:00", CreatedAt: "2026-12-01 09:33:00", Strategy: "dragon", Notional: 12000, Filled: false, SlippageBps: fptr(40)},
		{Day: "2026-12-01", TimeBucket: "09:30-10:00", CreatedAt: "2026-12-01 09:34:00", Strategy: "n_shape", Notional: 20000, Filled: true, SlippageBps: fptr(60)},
		{Day: "2026-12-01", TimeBucket: "09:30-10:00", CreatedAt: "2026-12-01 09:35:30", Strategy: "momentum", Notional: 5000, Filled: true},
		// 09:35 之后第 5 笔在 5 分钟窗外（09:38 距 09:31=7 分钟），峰值应为 4
		{Day: "2026-12-01", TimeBucket: "09:30-10:00", CreatedAt: "2026-12-01 09:38:00", Strategy: "double_bump", Notional: 8000, Filled: false},
		// 另一个桶
		{Day: "2026-12-01", TimeBucket: "10:00-10:30", CreatedAt: "2026-12-01 10:05:00", Strategy: "n_shape", Notional: 30000, Filled: false},
	}
	block := AnalyzeCrowding(orders, []string{"dragon", "n_shape", "double_bump"}, 1)
	if !block.Proxy || block.Source != "orders+fills_effective" {
		t.Fatalf("crowding 元信息不符: %+v", block)
	}
	if len(block.ByDay) != 2 || len(block.Summary) != 2 {
		t.Fatalf("应有 2 个 (day,bucket) 行与 2 个 summary 桶: by_day=%d summary=%d", len(block.ByDay), len(block.Summary))
	}
	row := block.ByDay[0]
	if row.Day != "2026-12-01" || row.TimeBucket != "09:30-10:00" {
		t.Fatalf("首行应为 09:30-10:00: %+v", row)
	}
	if row.PrivilegedOrders != 4 || row.NShapeOrders != 1 {
		t.Fatalf("特权=4 n_shape=1，实得 %d/%d", row.PrivilegedOrders, row.NShapeOrders)
	}
	if row.NShapeShare == nil || *row.NShapeShare != 0.25 {
		t.Fatalf("n_shape_share 应为 0.25: %v", row.NShapeShare)
	}
	if row.PrivilegedNotional != 50000 || row.NShapeNotional != 20000 {
		t.Fatalf("名义额应 50000/20000: %v/%v", row.PrivilegedNotional, row.NShapeNotional)
	}
	if row.FillRate == nil || *row.FillRate != 0.5 {
		t.Fatalf("特权 fill_rate 应为 0.5: %v", row.FillRate)
	}
	if row.NShapeFillRate == nil || *row.NShapeFillRate != 1.0 {
		t.Fatalf("n_shape_fill_rate 应为 1.0: %v", row.NShapeFillRate)
	}
	if row.SlippageBps == nil || *row.SlippageBps != 40 {
		t.Fatalf("特权滑点中位数应为 40: %v", row.SlippageBps)
	}
	if row.ConcurrentPeakOrders != 4 {
		t.Fatalf("同桶 5 分钟子窗峰值应为 4，实得 %d", row.ConcurrentPeakOrders)
	}
	if !row.SampleOK {
		t.Fatal("min_samples=1 时应有样本")
	}
	// 样本不足 / min_samples 高门槛：fill 概率仍可算（有分母），但 sample_ok=false 且滑点 null。
	strict := AnalyzeCrowding(orders, []string{"dragon", "n_shape", "double_bump"}, 100)
	if strict.ByDay[0].SampleOK || strict.ByDay[0].SlippageBps != nil {
		t.Fatalf("样本不足应 sample_ok=false 且滑点 null: %+v", strict.ByDay[0])
	}
	// 第二桶：只有 1 笔 n_shape 未成交，fill_rate=0（真实 0，不是 null）。
	second := block.ByDay[1]
	if second.FillRate == nil || *second.FillRate != 0 || second.NShapeFillRate == nil || *second.NShapeFillRate != 0 {
		t.Fatalf("第二桶成交率应为真实 0: %+v", second)
	}
	// PeakConcurrentOrders 边界：t 与 t+300 不共窗（半开）。
	if got := PeakConcurrentOrders([]float64{100, 100, 399.9, 400}, 300); got != 3 {
		t.Fatalf("半开窗峰值应为 3，实得 %d", got)
	}
	if got := PeakConcurrentOrders(nil, 300); got != 0 {
		t.Fatalf("空输入峰值应为 0: %d", got)
	}
	// Summary 全局桶：合并两天/全部行。
	if block.Summary[0].TimeBucket != "09:30-10:00" || block.Summary[0].Day != "all" {
		t.Fatalf("summary 首桶不符: %+v", block.Summary[0])
	}
}

func TestCrowdingMissingDataNull(t *testing.T) {
	// 空输入：不崩、不伪造 0，读数保持空切片与 nil。
	block := AnalyzeCrowding(nil, []string{"dragon", "n_shape", "double_bump"}, 200)
	if !block.Proxy || block.PrivilegedKinds == nil || len(block.PrivilegedKinds) != 3 {
		t.Fatalf("空输入基础字段不符: %+v", block)
	}
	if len(block.ByDay) != 0 || len(block.Summary) != 0 || block.UnattributedOrders != 0 {
		t.Fatalf("空输入应无行/无未归因: %+v", block)
	}
	if block.ByDay == nil || block.Summary == nil {
		t.Fatal("空输入应返回非 nil 空切片（JSON []）")
	}
	// 有单但未识别战法：计入 unattributed_orders，不进任何桶。
	mixed := AnalyzeCrowding([]CrowdingOrder{
		{Day: "2026-12-01", TimeBucket: "09:30-10:00", Strategy: "", Notional: 1000},
		{Day: "2026-12-01", TimeBucket: "09:30-10:00", Strategy: "unknown_kind", Notional: 1000},
	}, []string{"dragon", "n_shape", "double_bump"}, 1)
	if mixed.UnattributedOrders != 1 {
		t.Fatalf("未识别战法应计入 unattributed_orders=1，实得 %d", mixed.UnattributedOrders)
	}
	if len(mixed.ByDay) != 1 || mixed.ByDay[0].PrivilegedOrders != 0 {
		t.Fatalf("未识别/非特权不应进特权统计: %+v", mixed.ByDay)
	}
	row := mixed.ByDay[0]
	if row.NShapeShare != nil || row.FillRate != nil || row.NShapeFillRate != nil || row.SlippageBps != nil {
		t.Fatalf("无特权样本时读数应全部为 nil: %+v", row)
	}
}

func TestCrowdingUnattributed(t *testing.T) {
	orders := []CrowdingOrder{
		// ext 占位未识别 → 未归因
		{Day: "2026-12-01", TimeBucket: "09:30-10:00", Strategy: "", Notional: 10000},
		{Day: "2026-12-01", TimeBucket: "09:30-10:00", Strategy: "", Notional: 20000},
		// 可识别特权
		{Day: "2026-12-01", TimeBucket: "09:30-10:00", Strategy: "n_shape", Notional: 10000, Filled: true},
		{Day: "2026-12-01", TimeBucket: "09:30-10:00", Strategy: "dragon", Notional: 10000, Filled: false},
		// 可识别但不在特权集（自定义 --privileged 场景）
		{Day: "2026-12-01", TimeBucket: "09:30-10:00", Strategy: "momentum", Notional: 5000},
	}
	block := AnalyzeCrowding(orders, []string{"dragon", "n_shape"}, 1)
	if block.UnattributedOrders != 2 {
		t.Fatalf("unattributed_orders 应为 2，实得 %d", block.UnattributedOrders)
	}
	row := block.ByDay[0]
	if row.PrivilegedOrders != 2 || row.NShapeOrders != 1 {
		t.Fatalf("特权应只含 dragon+n_shape: %+v", row)
	}
	if len(block.PrivilegedKinds) != 2 || block.PrivilegedKinds[0] != "dragon" {
		t.Fatalf("privileged_kinds 应保持传入顺序并去重: %v", block.PrivilegedKinds)
	}
	// 重复特权项去重。
	dup := AnalyzeCrowding(orders, []string{"dragon", " dragon ", "n_shape", ""}, 1)
	if len(dup.PrivilegedKinds) != 2 {
		t.Fatalf("privileged_kinds 应去重去空: %v", dup.PrivilegedKinds)
	}
}
