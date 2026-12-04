// manual_anchor_20261204_test.go — §MANUAL-ANCHOR-HIGH（2026-12-04）手动账锚点与最高价。
//
// 锁四件事（方案 §4.4 的 9/10/11 条）：
//   - new 冻结锚点（= 成交价）与最高价，来源恒 manual_entry；
//   - add **只动成本价**：锚点与最高价都不改写（owner 2026-12-04 定稿——
//     最高价是云端每轮实时记录的取值，不拿人敲的账面成交价冒充）；
//   - 全量清单重提不把锚点洗成 0（冻结语义）；
//   - set_anchor 只改锚点，不动数量/成本/最高价；不足一手也不影响（它不带数量）；
//   - edit_fields 直接编辑三格事实存量（锚点/最高价/成本），给了才改，互不牵连，
//     最高价允许下调（纠错），qty/资金一律不碰。
package store

import (
	"testing"
)

func TestManualAnchorNewAddFreeze(t *testing.T) {
	db := manualTestDB(t)
	uid := "u_anchor"
	day := "2026-12-04"
	seedCash(t, db, uid, day)

	if _, err := db.AdjustManualBook(uid, ManualAdjustReq{
		Op: ManualOpNew, TsCode: "000995.SZ", Qty: 1500, Price: 15.97, AsOf: day + " 09:31:00",
	}, day); err != nil {
		t.Fatalf("new: %v", err)
	}
	p, err := db.ManualPositionsForUser(uid)
	if err != nil || len(p) != 1 {
		t.Fatalf("read rows: %v %d", err, len(p))
	}
	if p[0].AnchorPrice != 15.97 || p[0].AnchorSource != ManualAnchorSource {
		t.Fatalf("new 应冻结锚点 15.97/manual_entry，got %.3f/%q", p[0].AnchorPrice, p[0].AnchorSource)
	}
	if p[0].HighestPrice != 15.97 {
		t.Fatalf("new 的最高价应为成交价，got %.3f", p[0].HighestPrice)
	}

	// add 2500@16.98：锚点与最高价都不变（owner 2026-12-04：加减仓只影响成本价），成本加权。
	if _, err := db.AdjustManualBook(uid, ManualAdjustReq{
		Op: ManualOpAdd, TsCode: "000995.SZ", Qty: 2500, Price: 16.98, AsOf: day + " 10:00:00",
	}, day); err != nil {
		t.Fatalf("add: %v", err)
	}
	p, _ = db.ManualPositionsForUser(uid)
	if p[0].AnchorPrice != 15.97 {
		t.Fatalf("加仓绝不改写锚点，got %.3f", p[0].AnchorPrice)
	}
	if p[0].HighestPrice != 15.97 {
		t.Fatalf("加仓不许改写最高价（应仍是 new 时的 15.97），got %.3f", p[0].HighestPrice)
	}
	if want := 16.60125; p[0].CostPrice-want > 1e-6 || want-p[0].CostPrice > 1e-6 {
		t.Fatalf("加权成本应为 %.5f，got %.5f", want, p[0].CostPrice)
	}
}

func TestManualAnchorFullListDoesNotWipe(t *testing.T) {
	db := manualTestDB(t)
	uid := "u_anchor2"
	day := "2026-12-04"

	// 第一次全量提交带锚点；第二次不带（页面全量保存的常态）⇒ 锚点必须保持。
	if _, _, err := db.PutManualPositions(uid, []ManualPosition{
		{TsCode: "600000.SH", Qty: 1000, CostPrice: 10, AnchorPrice: 9.5, HighestPrice: 11},
	}, day+" 09:00:00"); err != nil {
		t.Fatalf("put#1: %v", err)
	}
	if _, _, err := db.PutManualPositions(uid, []ManualPosition{
		{TsCode: "600000.SH", Qty: 1200, CostPrice: 10.1},
	}, day+" 09:05:00"); err != nil {
		t.Fatalf("put#2: %v", err)
	}
	p, _ := db.ManualPositionsForUser(uid)
	if p[0].AnchorPrice != 9.5 {
		t.Fatalf("全量重提不得把锚点洗成 0，got %.3f", p[0].AnchorPrice)
	}
	if p[0].AnchorSource != ManualAnchorSource {
		t.Fatalf("锚点还在时来源也不许被洗掉，got %q", p[0].AnchorSource)
	}
	if p[0].HighestPrice != 11 {
		t.Fatalf("全量重提不带最高价时应保持旧值（只增不减），got %.3f", p[0].HighestPrice)
	}
}

func TestManualSetAnchorOnlyTouchesAnchor(t *testing.T) {
	db := manualTestDB(t)
	uid := "u_anchor3"
	day := "2026-12-04"
	seedCash(t, db, uid, day)
	if _, err := db.AdjustManualBook(uid, ManualAdjustReq{
		Op: ManualOpNew, TsCode: "000001.SZ", Qty: 500, Price: 11, AsOf: day + " 09:31:00",
	}, day); err != nil {
		t.Fatalf("new: %v", err)
	}
	res, err := db.AdjustManualBook(uid, ManualAdjustReq{
		Op: ManualOpSetAnchor, TsCode: "000001.SZ", Price: 10.5, AsOf: day + " 10:00:00",
	}, day)
	if err != nil {
		t.Fatalf("set_anchor（不带 qty 必须合法）: %v", err)
	}
	if res.AnchorPrice != 10.5 {
		t.Fatalf("回显锚点应为 10.5，got %.3f", res.AnchorPrice)
	}
	p, _ := db.ManualPositionsForUser(uid)
	if p[0].AnchorPrice != 10.5 || p[0].Qty != 500 || p[0].CostPrice != 11 {
		t.Fatalf("set_anchor 只许改锚点：got anchor=%.3f qty=%d cost=%.3f", p[0].AnchorPrice, p[0].Qty, p[0].CostPrice)
	}
}

func TestRaiseManualPositionHighMonotonic(t *testing.T) {
	db := manualTestDB(t)
	uid := "u_high"
	day := "2026-12-04"
	if _, _, err := db.PutManualPositions(uid, []ManualPosition{
		{TsCode: "600519.SH", Qty: 100, CostPrice: 1500},
	}, day+" 09:00:00"); err != nil {
		t.Fatalf("put: %v", err)
	}
	if ok, err := db.RaiseManualPositionHigh(uid, "600519.SH", 1600); err != nil || !ok {
		t.Fatalf("抬高应写一行: ok=%v err=%v", ok, err)
	}
	if ok, _ := db.RaiseManualPositionHigh(uid, "600519.SH", 1550); ok {
		t.Fatalf("更低价绝不许写（只增不减）")
	}
	p, _ := db.ManualPositionsForUser(uid)
	if p[0].HighestPrice != 1600 {
		t.Fatalf("最高价应保持 1600，got %.2f", p[0].HighestPrice)
	}
	// 0 价是"没有读数"，不许写 0（0 会让回撤/移动止盈失明）。
	if ok, _ := db.RaiseManualPositionHigh(uid, "600519.SH", 0); ok {
		t.Fatalf("0 价不许写")
	}
}

// TestManualEditFieldsDirect：owner 2026-12-04 定稿——历史行的锚点/最高价/成本价
// 是"事实存量"，必须能直接编辑；加减仓不再间接改写前两者。
func TestManualEditFieldsDirect(t *testing.T) {
	db := manualTestDB(t)
	uid := "u_edit_fields"
	day := "2026-12-04"
	seedCash(t, db, uid, day)
	if _, err := db.AdjustManualBook(uid, ManualAdjustReq{
		Op: ManualOpNew, TsCode: "600580.SH", Qty: 1000, Price: 20, AsOf: day + " 09:31:00",
	}, day); err != nil {
		t.Fatalf("new: %v", err)
	}

	// 一次给两格：锚点改 19.5、最高价下调纠错到 21（旧 20 → 允许下调，edit 不是只增腿），
	// 成本不给 ⇒ 必须保持 20；qty 与资金也不许动。
	fA, fH := 19.5, 21.0
	res, err := db.AdjustManualBook(uid, ManualAdjustReq{
		Op: ManualOpEditFields, TsCode: "600580.SH",
		AnchorPrice: &fA, HighestPrice: &fH, AsOf: day + " 10:00:00",
	}, day)
	if err != nil {
		t.Fatalf("edit_fields: %v", err)
	}
	p, _ := db.ManualPositionsForUser(uid)
	if p[0].AnchorPrice != 19.5 || p[0].AnchorSource != ManualAnchorSource {
		t.Fatalf("锚点应改 19.5/manual_entry，got %.3f/%q", p[0].AnchorPrice, p[0].AnchorSource)
	}
	if p[0].HighestPrice != 21 {
		t.Fatalf("最高价应可下调/改对到 21，got %.3f", p[0].HighestPrice)
	}
	if p[0].CostPrice != 20 || p[0].Qty != 1000 {
		t.Fatalf("没给成本/qty 不许动：got cost=%.3f qty=%d", p[0].CostPrice, p[0].Qty)
	}
	if res.CostPrice != 20 || res.Qty != 1000 {
		t.Fatalf("回显未改字段应带回基线：got cost=%.3f qty=%d", res.CostPrice, res.Qty)
	}

	// 只给成本：锚点/最高价保持上一轮直编值。
	fC := 18.8
	if _, err := db.AdjustManualBook(uid, ManualAdjustReq{
		Op: ManualOpEditFields, TsCode: "600580.SH", CostPrice: &fC, AsOf: day + " 10:05:00",
	}, day); err != nil {
		t.Fatalf("edit cost only: %v", err)
	}
	p, _ = db.ManualPositionsForUser(uid)
	if p[0].CostPrice != 18.8 || p[0].AnchorPrice != 19.5 || p[0].HighestPrice != 21 {
		t.Fatalf("只改成本不许牵连另两格：got cost=%.3f anchor=%.3f high=%.3f",
			p[0].CostPrice, p[0].AnchorPrice, p[0].HighestPrice)
	}

	// 锚点/最高价显式 0 ⇒ 清空读数（「—」），来源也清空。
	z := 0.0
	if _, err := db.AdjustManualBook(uid, ManualAdjustReq{
		Op: ManualOpEditFields, TsCode: "600580.SH", AnchorPrice: &z, HighestPrice: &z, AsOf: day + " 10:10:00",
	}, day); err != nil {
		t.Fatalf("edit clear: %v", err)
	}
	p, _ = db.ManualPositionsForUser(uid)
	if p[0].AnchorPrice != 0 || p[0].AnchorSource != "" || p[0].HighestPrice != 0 || p[0].CostPrice != 18.8 {
		t.Fatalf("0 应清空锚点/最高价与来源，不碰成本：got anchor=%.3f src=%q high=%.3f cost=%.3f",
			p[0].AnchorPrice, p[0].AnchorSource, p[0].HighestPrice, p[0].CostPrice)
	}

	// 空操作（一格都没给）必须拒，不许 200 假成功。
	if _, err := db.AdjustManualBook(uid, ManualAdjustReq{
		Op: ManualOpEditFields, TsCode: "600580.SH", AsOf: day + " 10:15:00",
	}, day); err == nil {
		t.Fatal("edit_fields 一格未给必须拒收")
	}
}

// seedCash 改账的持仓类动作要求"资金基线可用"（既无手动行又无柜台值时拒绝），
// 所以每个用例先落一笔手动资金——这不是被测行为，只是把前置状态补齐。
func seedCash(t *testing.T, db *DB, uid, day string) {
	t.Helper()
	if err := db.PutManualAccount(uid, 50000, true, 0, day+" 09:00:00"); err != nil {
		t.Fatalf("seed cash: %v", err)
	}
}
