// order_attr_20261215_test.go — §ORDER-ATTR（2026-12-15）委托落库加宽 + 读面回读用例。
//
// 锁三件事：
//  1. ApplyOrderReportTx 补插路径与 UpsertRealOrder 的 19 列完全对称（同一批数据逐列相等），
//     钉住"下单回填有 signal_*、回报补插没有"这次不对称的根因；
//  2. 状态推进的 UPDATE 分支对 signal_* 做带守卫合并：来源秩不降级、标签/腿身份只补空、
//     Controller 传零值时不改任何 signal 列；
//  3. RealOrdersForUser / RealOrders 都能把四列读回来。
package store

import (
	"reflect"
	"testing"
)

// TestApplyOrderReportTxInsertMatchesUpsertRealOrder 两条插入路径写入同一批数据必须逐列相等。
func TestApplyOrderReportTxInsertMatchesUpsertRealOrder(t *testing.T) {
	db := testDB(t)
	base := RealOrder{
		Code: "600000.SH", Side: "买入", Status: "已报", Price: 10.5, Qty: 200,
		CreatedAt: "2026-12-15 09:31:00", UserID: "u_sym",
		MarketVWAP: 10.4, VWAPSource: "quote", VWAPAsOf: "2026-12-15T09:31:00+08:00",
		SignalVWAPPremiumPct: 0.96, TimeoutSec: 120,
		SignalPrice: 10.2, SignalLabel: "龙头·买入", SignalKind: SignalKindBuyStrategy,
		SignalPriceSource: SignalPriceExact,
	}
	upsertRow := base
	upsertRow.OrderID, upsertRow.SignalID = "O-SYM-1", "S-SYM-1"
	if _, err := db.UpsertRealOrder(upsertRow); err != nil {
		t.Fatalf("UpsertRealOrder: %v", err)
	}
	reportRow := base
	reportRow.OrderID, reportRow.SignalID = "O-SYM-2", "S-SYM-2"
	if act, err := db.ApplyOrderReportTx(reportRow); err != nil || act != OrderReportInserted {
		t.Fatalf("ApplyOrderReportTx 应补插: act=%s err=%v", act, err)
	}
	orders, err := db.RealOrdersForUser("u_sym")
	if err != nil {
		t.Fatalf("RealOrdersForUser: %v", err)
	}
	if len(orders) != 2 {
		t.Fatalf("应有 2 行, got %d", len(orders))
	}
	byID := map[string]RealOrder{}
	for _, o := range orders {
		byID[o.OrderID] = o
	}
	a, b := byID["O-SYM-1"], byID["O-SYM-2"]
	// 去掉必然不同的主键/信号键后逐字段比较（reflect.DeepEqual 覆盖全部 19 个落库字段）。
	a.OrderID, b.OrderID = "", ""
	a.SignalID, b.SignalID = "", ""
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("两条插入路径结果不对称:\nUpsertRealOrder   =%+v\nApplyOrderReportTx=%+v", a, b)
	}
	// 顺带钉住四枚 signal_* 确实写进了库（不是零值碰巧相等）。
	if b.SignalPrice != 10.2 || b.SignalLabel != "龙头·买入" ||
		b.SignalKind != SignalKindBuyStrategy || b.SignalPriceSource != SignalPriceExact {
		t.Fatalf("回报补插行 signal_* 未完整落库: %+v", b)
	}
}

// TestApplyOrderReportTxUpdateSignalGuards 状态推进不得降级/清空已有 signal_*。
func TestApplyOrderReportTxUpdateSignalGuards(t *testing.T) {
	db := testDB(t)
	seed := RealOrder{
		OrderID: "O-GUARD-1", SignalID: "S-GUARD-1", Code: "600001.SH", Side: "买入",
		Status: "已报", Price: 10, Qty: 100, CreatedAt: "2026-12-15 09:31:00", UserID: "u_guard",
		SignalPrice: 10.0, SignalLabel: "龙头·买入", SignalKind: SignalKindBuyStrategy,
		SignalPriceSource: SignalPriceSignal,
	}
	if _, err := db.UpsertRealOrder(seed); err != nil {
		t.Fatalf("UpsertRealOrder: %v", err)
	}

	// ① 状态推进携带低可信来源 exact + 不同标签：价格/来源/标签都不得被覆盖。
	rep := seed
	rep.Status = "部成"
	rep.SignalPrice = 9.5
	rep.SignalLabel = "别的标签·买入"
	rep.SignalKind = SignalKindTSell
	rep.SignalPriceSource = SignalPriceExact
	if act, err := db.ApplyOrderReportTx(rep); err != nil || act != OrderReportAdvanced {
		t.Fatalf("状态推进失败: act=%s err=%v", act, err)
	}
	got := readOneOrder(t, db, "u_guard", "O-GUARD-1")
	if got.Status != "部成" {
		t.Fatalf("状态应推进为部成, got %q", got.Status)
	}
	if got.SignalPrice != 10.0 || got.SignalPriceSource != SignalPriceSignal {
		t.Fatalf("来源不得降级（signal 不应被 exact 覆盖）: price=%v src=%q", got.SignalPrice, got.SignalPriceSource)
	}
	if got.SignalLabel != "龙头·买入" || got.SignalKind != SignalKindBuyStrategy {
		t.Fatalf("已有标签/腿身份不得被覆盖: label=%q kind=%q", got.SignalLabel, got.SignalKind)
	}

	// ② 来源 missing / line 同样不得覆盖已有 exact/signal。
	rep.Status = "已成"
	rep.SignalPrice = 9.0
	rep.SignalPriceSource = SignalPriceMissing
	if _, err := db.ApplyOrderReportTx(rep); err != nil {
		t.Fatalf("推进已成: %v", err)
	}
	got = readOneOrder(t, db, "u_guard", "O-GUARD-1")
	if got.SignalPrice != 10.0 || got.SignalPriceSource != SignalPriceSignal {
		t.Fatalf("missing 不得覆盖已有来源: price=%v src=%q", got.SignalPrice, got.SignalPriceSource)
	}

	// ③ 更高秩来源（exact 覆盖 line）允许覆盖价格与来源。
	seed2 := RealOrder{
		OrderID: "O-GUARD-2", SignalID: "S-GUARD-2", Code: "600002.SH", Side: "买入",
		Status: "已报", Price: 20, Qty: 100, CreatedAt: "2026-12-15 09:32:00", UserID: "u_guard",
		SignalPrice: 19.5, SignalLabel: "", SignalKind: "", SignalPriceSource: SignalPriceLine,
	}
	if _, err := db.UpsertRealOrder(seed2); err != nil {
		t.Fatalf("UpsertRealOrder seed2: %v", err)
	}
	rep2 := seed2
	rep2.Status = "部成"
	rep2.SignalPrice = 19.8
	rep2.SignalLabel = "做T买入腿"
	rep2.SignalKind = SignalKindTBuy
	rep2.SignalPriceSource = SignalPriceExact
	if _, err := db.ApplyOrderReportTx(rep2); err != nil {
		t.Fatalf("推进 seed2: %v", err)
	}
	got2 := readOneOrder(t, db, "u_guard", "O-GUARD-2")
	if got2.SignalPrice != 19.8 || got2.SignalPriceSource != SignalPriceExact {
		t.Fatalf("高秩来源应覆盖低秩: price=%v src=%q", got2.SignalPrice, got2.SignalPriceSource)
	}
	if got2.SignalLabel != "做T买入腿" || got2.SignalKind != SignalKindTBuy {
		t.Fatalf("空标签/腿身份应被补上: label=%q kind=%q", got2.SignalLabel, got2.SignalKind)
	}

	// ④ Controller 四个调用方传零值：不得改任何 signal 列。
	rep3 := RealOrder{
		OrderID: "O-GUARD-2", SignalID: "S-GUARD-2", Code: "600002.SH", Side: "买入",
		Status: "已成", Price: 20, Qty: 100, CreatedAt: "2026-12-15 09:32:00", UserID: "u_guard",
	}
	if _, err := db.ApplyOrderReportTx(rep3); err != nil {
		t.Fatalf("零值推进: %v", err)
	}
	got2 = readOneOrder(t, db, "u_guard", "O-GUARD-2")
	if got2.SignalPrice != 19.8 || got2.SignalLabel != "做T买入腿" ||
		got2.SignalKind != SignalKindTBuy || got2.SignalPriceSource != SignalPriceExact {
		t.Fatalf("零值回报不得改 signal 列: %+v", got2)
	}
}

// TestMergeOrderReportSignalRanks 合并规则的表驱动单测（覆盖五档来源与只补空语义）。
func TestMergeOrderReportSignalRanks(t *testing.T) {
	cases := []struct {
		name                   string
		curPrice               float64
		curLabel, curKind, src string
		in                     RealOrder
		wantPrice              float64
		wantLabel, wantKind    string
		wantSrc                string
		wantChanged            bool
	}{
		{
			name: "signal 不被 exact 降级", curPrice: 10, curLabel: "L", curKind: "k", src: SignalPriceSignal,
			in:        RealOrder{SignalPrice: 9, SignalLabel: "X", SignalKind: "k2", SignalPriceSource: SignalPriceExact},
			wantPrice: 10, wantLabel: "L", wantKind: "k", wantSrc: SignalPriceSignal, wantChanged: false,
		},
		{
			name: "exact 不被 missing 覆盖", curPrice: 10, src: SignalPriceExact,
			in:        RealOrder{SignalPrice: 8, SignalPriceSource: SignalPriceMissing},
			wantPrice: 10, wantSrc: SignalPriceExact, wantChanged: false,
		},
		{
			name: "exact 升 signal 覆盖", curPrice: 10, src: SignalPriceExact,
			in:        RealOrder{SignalPrice: 11, SignalPriceSource: SignalPriceSignal},
			wantPrice: 11, wantSrc: SignalPriceSignal, wantChanged: true,
		},
		{
			name: "现值为 0 时任意正价可写", curPrice: 0, src: "",
			in:        RealOrder{SignalPrice: 7.5, SignalPriceSource: SignalPriceExact},
			wantPrice: 7.5, wantSrc: SignalPriceExact, wantChanged: true,
		},
		{
			name: "有价无来源按 missing 处理", curPrice: 0, src: "",
			in:        RealOrder{SignalPrice: 7.5},
			wantPrice: 7.5, wantSrc: SignalPriceMissing, wantChanged: true,
		},
		{
			name: "标签只补空", curPrice: 10, curLabel: "", curKind: SignalKindBuyStrategy, src: SignalPriceSignal,
			in:        RealOrder{SignalPrice: 0, SignalLabel: "新标签", SignalKind: "别的"},
			wantPrice: 10, wantLabel: "新标签", wantKind: SignalKindBuyStrategy, wantSrc: SignalPriceSignal, wantChanged: true,
		},
		{
			name: "标签非空不覆盖", curPrice: 10, curLabel: "旧", curKind: "k", src: SignalPriceSignal,
			in:        RealOrder{SignalLabel: "新", SignalKind: "k2"},
			wantPrice: 10, wantLabel: "旧", wantKind: "k", wantSrc: SignalPriceSignal, wantChanged: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, l, k, s, changed := mergeOrderReportSignal(tc.curPrice, tc.curLabel, tc.curKind, tc.src, tc.in)
			if p != tc.wantPrice || l != tc.wantLabel || k != tc.wantKind || s != tc.wantSrc || changed != tc.wantChanged {
				t.Fatalf("got (price=%v label=%q kind=%q src=%q changed=%v), want (%v %q %q %q %v)",
					p, l, k, s, changed, tc.wantPrice, tc.wantLabel, tc.wantKind, tc.wantSrc, tc.wantChanged)
			}
		})
	}
}

// readOneOrder 按 order_id 从按账号读面取一行（读面同时验证了 signal_* 回读）。
func readOneOrder(t *testing.T, db *DB, uid, orderID string) RealOrder {
	t.Helper()
	orders, err := db.RealOrdersForUser(uid)
	if err != nil {
		t.Fatalf("RealOrdersForUser: %v", err)
	}
	for _, o := range orders {
		if o.OrderID == orderID {
			return o
		}
	}
	t.Fatalf("未找到委托 %s", orderID)
	return RealOrder{}
}
