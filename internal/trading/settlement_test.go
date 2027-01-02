// settlement_test.go — §WS-B 交割单三方对账的 trading 层测试：
// 用 mock SettlementFetcher 验证三方比对（券商 vs 本地 fills）差异识别、纠偏与告警判定。
// English: §WS-B trading-layer settlement tests — three-way comparison against a mock fetcher,
// diff detection, sync-fills backfill and alert gating.
package trading

// §SESSION-WINDOW：本文件 Controller 构造统一走 newPinnedController（见 testclock_test.go），钉到当日北京时 10:15；不固定会在 09:15–09:30 与 14:52 后假红。

import (
	"fmt"
	"testing"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/store"
)

// mockSettle 可控交割单源（实现 SettlementFetcher）。
// English: controllable settlement source implementing SettlementFetcher.
type mockSettle struct {
	resp *SettlementResponse
	err  error
	// §H1 gotDate 记录 FetchSettlement 实收日期串——网关只认 YYYY-MM-DD，
	// 用于断言调用链没有再把 20060102 无杠格式漏下去。
	gotDate string
}

// 桩：返回预置交割单或错误。
func (m *mockSettle) FetchSettlement(date string) (*SettlementResponse, error) {
	m.gotDate = date
	return m.resp, m.err
}

// settleExecutor mock 交割单源 + Executor 双接口（使 SettleDay 的 execRef 断言命中）。
// English: mock settlement source that is also an Executor, so SettleDay's execRef() type assertion
// resolves to it.
type settleExecutor struct {
	guardStub
	src *mockSettle
}

// 桩执行器：把交割拉取转发给内嵌客户端。
func (s *settleExecutor) FetchSettlement(date string) (*SettlementResponse, error) {
	return s.src.FetchSettlement(date)
}

// configDefault 返回默认 QMT 配置夹具。
func configDefault() config.QMTConfig {
	return config.DefaultQMTConfig()
}

// TestSettleThreeWay §WS-B：券商有本地无 → MissingInLocal；本地有券商无 → ExtraInLocal；
// 量价一致 → 不报差异；费用差统计正确。
func TestSettleThreeWay(t *testing.T) {
	db := testDB(t)
	cfg := configDefault()
	cfg.Enabled = true
	// 本地先有一条成交（券商也有的）
	if err := db.ApplyRealFill(store.RealFill{OrderID: "GW-1", Code: "600000.SH", Side: "买入",
		Price: 10, Qty: 100, Amount: 1000, TradedAt: "2026-09-08 09:35:00",
		SignalID: "SIG1", UserID: "u_st", Fee: 2.5, Serial: "SER-1"}); err != nil {
		t.Fatalf("local fill: %v", err)
	}
	src := &settleExecutor{src: &mockSettle{resp: &SettlementResponse{
		Date: "2026-09-08", Connected: true,
		Trades: []SettlementTrade{
			{OrderID: "GW-1", TsCode: "600000.SH", Side: "买入", Price: 10, Qty: 100, Fee: 2.5, Serial: "SER-1", TradedAt: "09:35:00"},
			{OrderID: "GW-2", TsCode: "000001.SZ", Side: "卖出", Price: 12, Qty: 200, Fee: 3, Serial: "SER-2", TradedAt: "10:00:00"},
		},
	}}}
	ctrl := newPinnedController(src, db, "u_st", cfg, nil)
	diff, _, err := ctrl.SettleDay("2026-09-08", SettleModeReportOnly)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if diff == nil {
		t.Fatalf("diff 不应为 nil")
	}
	if len(diff.MissingInLocal) != 1 {
		t.Fatalf("券商有本地无应 1 条（000001 卖出）, got %d: %v", len(diff.MissingInLocal), diff.MissingInLocal)
	}
	if len(diff.Mismatch) != 0 {
		t.Fatalf("量价一致不应有 Mismatch: %v", diff.Mismatch)
	}
	if len(diff.ExtraInLocal) != 0 {
		t.Fatalf("本地成交都在券商侧不应有 Extra: %v", diff.ExtraInLocal)
	}
	// 券商费用 2.5+3=5.5 vs 本地 2.5 → FeeDiff=3
	if diff.FeeDiff != 3.0 {
		t.Fatalf("费用差应 3.0, got %.2f", diff.FeeDiff)
	}
	// 差异已落库
	diffs, _ := db.ListSettlementDiffs(5)
	if len(diffs) != 1 {
		t.Fatalf("对账差异应落库 1 条, got %d", len(diffs))
	}
}

// TestSettleDayFormatNormalized §H1（2026-09-22 修复批）反例锁：自动调度路传的
// `20060102` 无杠交易日必须在入口归一为 `YYYY-MM-DD`——旧形态下网关校验直接 400
// （自动三方对账从未成功过一次），且本地 ListFillsByDay 按带杠前缀匹配恒空、
// 本地成交全被误报 ExtraInLocal。
// English: §H1 regression — undashed trading day is normalized at the entry for both the
// gateway fetch and the local fills bucketing.
func TestSettleDayFormatNormalized(t *testing.T) {
	db := testDB(t)
	cfg := configDefault()
	cfg.Enabled = true
	if err := db.ApplyRealFill(store.RealFill{OrderID: "GW-H1", Code: "600000.SH", Side: "买入",
		Price: 10, Qty: 100, Amount: 1000, TradedAt: "2026-09-08 09:35:00",
		SignalID: "SIG-H1", UserID: "u_st", Fee: 2.5, Serial: "SER-H1"}); err != nil {
		t.Fatalf("local fill: %v", err)
	}
	src := &settleExecutor{src: &mockSettle{resp: &SettlementResponse{
		Date: "2026-09-08", Connected: true,
		Trades: []SettlementTrade{
			{OrderID: "GW-H1", TsCode: "600000.SH", Side: "买入", Price: 10, Qty: 100, Fee: 2.5, Serial: "SER-H1", TradedAt: "09:35:00"},
		},
	}}}
	ctrl := newPinnedController(src, db, "u_st", cfg, nil)
	// 关键：入参为 data.TradingDayDate 的无杠格式
	diff, _, err := ctrl.SettleDay("20260908", SettleModeReportOnly)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if src.src.gotDate != "2026-09-08" {
		t.Fatalf("网关侧实收日期必须已归一为 YYYY-MM-DD, got %q", src.src.gotDate)
	}
	if len(diff.ExtraInLocal) != 0 || len(diff.MissingInLocal) != 0 {
		t.Fatalf("本地/券商一致应 0 差异（归一失败时本地桶恒空会假报 Extra）: extra=%v missing=%v",
			diff.ExtraInLocal, diff.MissingInLocal)
	}
	if diff.Day != "2026-09-08" {
		t.Fatalf("落库对账日应为归一后口径, got %q", diff.Day)
	}
}

// TestSettleSyncFills §WS-B：sync_fills 模式把券商有本地无的成交补记，二次对账零差异。
func TestSettleSyncFills(t *testing.T) {
	db := testDB(t)
	cfg := configDefault()
	cfg.Enabled = true
	src := &settleExecutor{src: &mockSettle{resp: &SettlementResponse{
		Date: "2026-09-08", Connected: true,
		Trades: []SettlementTrade{
			{OrderID: "GW-9", TsCode: "600519.SH", Side: "买入", Price: 100, Qty: 100, Fee: 5, Serial: "SER-9", TradedAt: "09:31:00"},
		},
	}}}
	ctrl := newPinnedController(src, db, "u_st", cfg, nil)
	diff, _, err := ctrl.SettleDay("2026-09-08", SettleModeSyncFills)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if len(diff.MissingInLocal) != 1 {
		t.Fatalf("初始应 1 条缺失: %v", diff.MissingInLocal)
	}
	// 二次对账：补记后应为 0 差异
	diff2, _, err := ctrl.SettleDay("2026-09-08", SettleModeSyncFills)
	if err != nil {
		t.Fatalf("settle2: %v", err)
	}
	if len(diff2.MissingInLocal) != 0 || len(diff2.ExtraInLocal) != 0 {
		t.Fatalf("补记后二次对账应 0 差异, got %+v", diff2)
	}
	// 持仓已建
	p, err := db.RealPositionByCodeForUser("u_st", "600519.SH")
	if err != nil || p.Qty != 100 {
		t.Fatalf("补记后持仓应 100, got %+v err=%v", p, err)
	}
}

// TestSettleUnsupported §WS-B：执行器不支持交割单（Noop/桩）→ SettleDay 静默跳过（nil,nil）。
func TestSettleUnsupported(t *testing.T) {
	db := testDB(t)
	cfg := configDefault()
	cfg.Enabled = true
	ctrl := newPinnedController(guardServer(), db, "u_st", cfg, nil) // guardStub 未实现 SettlementFetcher
	diff, _, err := ctrl.SettleDay("2026-09-08", SettleModeReportOnly)
	if err != nil || diff != nil {
		t.Fatalf("不支持交割单应 (nil,nil), got diff=%+v err=%v", diff, err)
	}
}

// TestSettleDisconnected §WS-B：网关未连接时交割单不可信 → 跳过。
func TestSettleDisconnected(t *testing.T) {
	db := testDB(t)
	cfg := configDefault()
	cfg.Enabled = true
	src := &settleExecutor{src: &mockSettle{resp: &SettlementResponse{Date: "2026-09-08", Connected: false}}}
	ctrl := newPinnedController(src, db, "u_st", cfg, nil)
	diff, _, err := ctrl.SettleDay("2026-09-08", SettleModeReportOnly)
	if err != nil || diff != nil {
		t.Fatalf("未连接应 (nil,nil), got diff=%+v err=%v", diff, err)
	}
}

// TestSettleNormalizeSide §WS-B：方向归一化（BUY/b/买 → 买入；未知返回空串，由对账侧显式计数而非静默忽略）。
func TestSettleNormalizeSide(t *testing.T) {
	if normalizeSide("BUY") != "买入" || normalizeSide("卖") != "卖出" {
		t.Fatalf("归一化异常")
	}
	if normalizeSide("unknown") != "" {
		t.Fatalf("未知方向应返回空串（对账侧计数进 UnknownSideCount）")
	}
}

// TestSettleFactKeyNoCollapse §P0-1b 回归（2026-09-15）：同代码同方向同量价的多笔成交
// 不得因关联键塌缩而互相覆盖——旧实现 CorrKey 塌缩为 "f:@@买入"，broker map 只剩最后一笔，
// 对账必出假差异。现在按物理事实键多重集合逐笔配对。
func TestSettleFactKeyNoCollapse(t *testing.T) {
	db := testDB(t)
	cfg := configDefault()
	cfg.Enabled = true
	// 本地两笔同码同向同量价成交（不同委托单）
	for i, oid := range []string{"GW-A1", "GW-A2"} {
		if err := db.ApplyRealFill(store.RealFill{OrderID: oid, Code: "600000.SH", Side: "买入",
			Price: 10, Qty: 100, Amount: 1000, TradedAt: fmt.Sprintf("2026-09-08 09:3%d:00", i+1),
			SignalID: "SIG" + oid, UserID: "u_st"}); err != nil {
			t.Fatalf("local fill %d: %v", i, err)
		}
	}
	src := &settleExecutor{src: &mockSettle{resp: &SettlementResponse{
		Date: "2026-09-08", Connected: true,
		Trades: []SettlementTrade{
			{TsCode: "600000.SH", Side: "买入", Price: 10, Qty: 100}, // 两笔同键，均无 serial/order_id（最恶劣形态）
			{TsCode: "600000.SH", Side: "买入", Price: 10, Qty: 100},
			{TsCode: "000001.SZ", Side: "卖出", Price: 12, Qty: 200}, // 本地没有 → missing 1
		},
	}}}
	ctrl := newPinnedController(src, db, "u_st", cfg, nil)
	diff, _, err := ctrl.SettleDay("2026-09-08", SettleModeReportOnly)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if len(diff.MissingInLocal) != 1 {
		t.Fatalf("两笔同键配对后应只剩 1 条缺失(000001), got %d: %v", len(diff.MissingInLocal), diff.MissingInLocal)
	}
	if len(diff.ExtraInLocal) != 0 || len(diff.Mismatch) != 0 {
		t.Fatalf("本地两笔都应配对成功: extra=%v mismatch=%v", diff.ExtraInLocal, diff.Mismatch)
	}
}

// TestSettleSyncFillsNoDoubleCount §P0-1c 回归（2026-09-15）：补记必须携带券商真实
// 委托号+成交时间，使 (order_id,traded_at,price,qty) 判重键与真实回报路径重叠——
// 补记后同一笔成交再从回报通道到达（网关 outbox 重放）时不得二次累加持仓。
func TestSettleSyncFillsNoDoubleCount(t *testing.T) {
	db := testDB(t)
	cfg := configDefault()
	cfg.Enabled = true
	src := &settleExecutor{src: &mockSettle{resp: &SettlementResponse{
		Date: "2026-09-08", Connected: true,
		Trades: []SettlementTrade{
			{OrderID: "GW-9", TsCode: "600519.SH", Side: "买入", Price: 100, Qty: 100, Fee: 5, Serial: "S-9", TradedAt: "09:31:00"},
		},
	}}}
	ctrl := newPinnedController(src, db, "u_st", cfg, nil)
	if _, _, err := ctrl.SettleDay("2026-09-08", SettleModeSyncFills); err != nil {
		t.Fatalf("settle: %v", err)
	}
	// 模拟网关 outbox 对同一笔成交的重放（同 order_id + 同时间到达回报通道）
	if err := db.ApplyRealFill(store.RealFill{OrderID: "GW-9", Code: "600519.SH", Side: "买入",
		Price: 100, Qty: 100, Amount: 10000, TradedAt: "2026-09-08 09:31:00",
		SignalID: "buy:test", UserID: "u_st"}); err != nil {
		t.Fatalf("replayed report fill should be deduped by (order_id,traded_at,price,qty), got err: %v", err)
	}
	p, err := db.RealPositionByCodeForUser("u_st", "600519.SH")
	if err != nil || p.Qty != 100 {
		t.Fatalf("重放回报后持仓必须仍为 100（不双倍累加）, got %+v err=%v", p, err)
	}
}

// TestSettleUnknownSideExplicit §501：未知方向行显式计数+采样，不进 Missing/Extra/Mismatch，
// 也不计入 BrokerFeeTotal；不再静默跳过。
func TestSettleUnknownSideExplicit(t *testing.T) {
	db := testDB(t)
	cfg := configDefault()
	cfg.Enabled = true
	if err := db.ApplyRealFill(store.RealFill{OrderID: "GW-K1", Code: "600000.SH", Side: "买入",
		Price: 10, Qty: 100, Amount: 1000, TradedAt: "2026-09-08 09:35:00",
		SignalID: "SIG-K1", UserID: "u_st", Fee: 1}); err != nil {
		t.Fatalf("local fill: %v", err)
	}
	src := &settleExecutor{src: &mockSettle{resp: &SettlementResponse{
		Date: "2026-09-08", Connected: true,
		Trades: []SettlementTrade{
			{OrderID: "GW-K1", TsCode: "600000.SH", Side: "买入", Price: 10, Qty: 100, Fee: 1},
			{OrderID: "GW-K2", TsCode: "000001.SZ", Side: "sideways", Price: 12, Qty: 200, Fee: 9.99},
		},
	}}}
	ctrl := newPinnedController(src, db, "u_st", cfg, nil)
	diff, _, err := ctrl.SettleDay("2026-09-08", SettleModeReportOnly)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if diff.UnknownSideCount != 1 || len(diff.UnknownSideSamples) != 1 {
		t.Fatalf("未知方向应计数 1 并采样 1 条, got count=%d samples=%v", diff.UnknownSideCount, diff.UnknownSideSamples)
	}
	if diff.UnknownSideSamples[0] != "000001.SZ|200|sideways" {
		t.Fatalf("样本应为 code|qty|raw_side, got %q", diff.UnknownSideSamples[0])
	}
	if len(diff.MissingInLocal)+len(diff.ExtraInLocal)+len(diff.Mismatch) != 0 {
		t.Fatalf("未知方向行不得进差异集合: missing=%v extra=%v mismatch=%v",
			diff.MissingInLocal, diff.ExtraInLocal, diff.Mismatch)
	}
	if diff.BrokerFeeTotal != 1 {
		t.Fatalf("未知方向行费用不得计入 BrokerFeeTotal, got %.2f", diff.BrokerFeeTotal)
	}
}

// TestSettleSyncFillsSkipsOnUnknownSide §501：存在未知方向行时 sync_fills 不补账（skip_reason 留痕）。
func TestSettleSyncFillsSkipsOnUnknownSide(t *testing.T) {
	db := testDB(t)
	cfg := configDefault()
	cfg.Enabled = true
	src := &settleExecutor{src: &mockSettle{resp: &SettlementResponse{
		Date: "2026-09-08", Connected: true,
		Trades: []SettlementTrade{
			{OrderID: "GW-U1", TsCode: "000001.SZ", Side: "mystery", Price: 12, Qty: 200, Fee: 3},
			{OrderID: "GW-U2", TsCode: "600519.SH", Side: "买入", Price: 100, Qty: 100, Fee: 5},
		},
	}}}
	ctrl := newPinnedController(src, db, "u_st", cfg, nil)
	diff, _, err := ctrl.SettleDay("2026-09-08", SettleModeSyncFills)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if diff.UnknownSideCount != 1 {
		t.Fatalf("应计未知方向 1 条, got %d", diff.UnknownSideCount)
	}
	if len(diff.MissingInLocal) != 1 {
		t.Fatalf("差异仍应报告 1 条缺失, got %v", diff.MissingInLocal)
	}
	if p, _ := db.RealPositionByCodeForUser("u_st", "600519.SH"); p.Qty != 0 {
		t.Fatalf("未知方向存在时不得自动补账, got qty=%d", p.Qty)
	}
}

// TestSettleCashPresence §501：双 presence 才比较（有效 0 参与差额）；缺失置 CashChecked=false+原因。
func TestSettleCashPresence(t *testing.T) {
	// 本地 0 且券商 0：CashChecked=true 且 CashDiff=0
	db := testDB(t)
	cfg := configDefault()
	cfg.Enabled = true
	if err := db.UpsertRealAccount(store.RealAccount{UserID: "u_st", AvailableCash: 0, UpdatedAt: "2026-09-08 15:00:00"}); err != nil {
		t.Fatalf("upsert account: %v", err)
	}
	src := &settleExecutor{src: &mockSettle{resp: &SettlementResponse{Date: "2026-09-08", Connected: true,
		Cash: map[string]float64{"cash": 0}}}}
	diff, _, err := newPinnedController(src, db, "u_st", cfg, nil).SettleDay("2026-09-08", SettleModeReportOnly)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if !diff.CashChecked || diff.CashDiff != 0 || diff.CashSkipReason != "" {
		t.Fatalf("双 0 presence 应 CashChecked=true 且差 0, got %+v", diff)
	}
	// 本地缺失：CashChecked=false + local_missing
	db2 := testDB(t)
	src2 := &settleExecutor{src: &mockSettle{resp: &SettlementResponse{Date: "2026-09-08", Connected: true,
		Cash: map[string]float64{"cash": 100}}}}
	diff2, _, err := newPinnedController(src2, db2, "u_st", cfg, nil).SettleDay("2026-09-08", SettleModeReportOnly)
	if err != nil {
		t.Fatalf("settle2: %v", err)
	}
	if diff2.CashChecked || diff2.CashSkipReason != "local_missing" {
		t.Fatalf("本地缺失应 CashChecked=false/local_missing, got %+v", diff2)
	}
	// 券商缺失：CashChecked=false + broker_missing
	db3 := testDB(t)
	if err := db3.UpsertRealAccount(store.RealAccount{UserID: "u_st", AvailableCash: 50, UpdatedAt: "2026-09-08 15:00:00"}); err != nil {
		t.Fatalf("upsert account3: %v", err)
	}
	src3 := &settleExecutor{src: &mockSettle{resp: &SettlementResponse{Date: "2026-09-08", Connected: true}}}
	diff3, _, err := newPinnedController(src3, db3, "u_st", cfg, nil).SettleDay("2026-09-08", SettleModeReportOnly)
	if err != nil {
		t.Fatalf("settle3: %v", err)
	}
	if diff3.CashChecked || diff3.CashSkipReason != "broker_missing" {
		t.Fatalf("券商缺失应 CashChecked=false/broker_missing, got %+v", diff3)
	}
}

// TestSettleFeeOnlyAlert §501：row=0/cash=0/fee≠0 时量规>0 且 fireOnAlert 发差异告警。
func TestSettleFeeOnlyAlert(t *testing.T) {
	db := testDB(t)
	cfg := configDefault()
	cfg.Enabled = true
	if err := db.ApplyRealFill(store.RealFill{OrderID: "GW-F1", Code: "600000.SH", Side: "买入",
		Price: 10, Qty: 100, Amount: 1000, TradedAt: "2026-09-08 09:35:00",
		SignalID: "SIG-F1", UserID: "u_st", Fee: 1}); err != nil {
		t.Fatalf("local fill: %v", err)
	}
	src := &settleExecutor{src: &mockSettle{resp: &SettlementResponse{Date: "2026-09-08", Connected: true,
		Trades: []SettlementTrade{{OrderID: "GW-F1", TsCode: "600000.SH", Side: "买入", Price: 10, Qty: 100, Fee: 4}}}}}
	alerts := 0
	ctrl := newPinnedController(src, db, "u_st", cfg, func(level, title, content string) { alerts++ })
	at := settleAtNowBeijing(t)
	ctrl.MaybeSettleDay("2026-09-08", SettleModeReportOnly, at, true)
	if g, ok := metrics.GetGauge("settlement_diff_count"); !ok || g <= 0 {
		t.Fatalf("row=0/fee≠0 时 settlement_diff_count 应>0, got %d(ok=%v)", g, ok)
	}
	if alerts == 0 {
		t.Fatalf("row=0/fee≠0 应触发差异告警（fireOnAlert 零调用）")
	}
}
