// 持仓处理分析层测试（AUTO_TRADING_PLAN M1）：加仓/格局判定、卖出侧映射、熔断、幂等下单。
package trading

// §SESSION-WINDOW：本文件 Controller 构造统一走 newPinnedController（见 testclock_test.go），钉到当日北京时 10:15；不固定会在 09:15–09:30 与 14:52 后假红。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// testDB 打开临时目录下的测试库并注册清理。
func testDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// TestAdviseAddAndHold 验证加仓/格局判定：
//   - 有信号且回撤可控 → 加仓；
//   - 盈利但无信号（加仓要求信号活跃）→ 只格局。
func TestAdviseAddAndHold(t *testing.T) {
	db := testDB(t)
	// 两个持仓：600000 有信号且回撤小 → 加仓；000001 盈利无信号 → 格局
	if _, err := db.UpsertRealPositions([]store.RealPosition{
		{TsCode: "600000.SH", Name: "浦发", Qty: 100, CostPrice: 10, Amount: 1000, HighestPrice: 11, Strategy: "龙头"},
		{TsCode: "000001.SZ", Name: "平安", Qty: 100, CostPrice: 50, Amount: 5000, HighestPrice: 55, Strategy: "N形"},
	}); err != nil {
		t.Fatal(err)
	}
	positions, err := db.RealPositions()
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultQMTConfig()
	cfg.Advice.AddSignalActive = true
	cfg.Advice.AddReopenDrawdownPct = -5
	cfg.Advice.HoldMinProfitPct = 0

	scores := map[string]combat_agent.StockScores{
		"600000": {Code: "600000", SignalActive: true}, // 有信号
		"000001": {Code: "000001", SignalActive: false},
	}
	in := AdviceInput{
		Agent:     nil, // 卖出侧函数需真实 Agent，加仓/格局路径不依赖（nil 时直接跳过卖出侧）
		MarketAPI: nil,
		Positions: positions,
		Quotes: map[string]*data.StockInfo{
			"600000": {Code: "600000", Price: 10.8}, // 回撤 (10.8-11)/11 = -1.8% 可控
			"000001": {Code: "000001", Price: 52},   // 盈利 4%
		},
		DayKLines:    nil,
		Scores:       scores,
		MD:           nil,
		D1Scores:     nil,
		EmotionPhase: "高潮",
		Cfg:          cfg,
	}
	advices := adviseOnly(in)
	if len(advices) != 2 {
		t.Fatalf("expected 2 advices, got %d: %+v", len(advices), advices)
	}
	got := map[string]string{}
	for _, a := range advices {
		got[a.Code] = a.Action
	}
	if got["600000"] != "加仓" {
		t.Fatalf("600000 应加仓，got %s", got["600000"])
	}
	if got["000001"] != "格局" {
		t.Fatalf("000001 应格局，got %s", got["000001"])
	}
}

// TestAdviseSkipAddWhenDrawdownExceeded 验证回撤超阈值时不再加仓（有信号也不加）。
func TestAdviseSkipAddWhenDrawdownExceeded(t *testing.T) {
	db := testDB(t)
	if _, err := db.UpsertRealPositions([]store.RealPosition{
		{TsCode: "600000.SH", Name: "浦发", Qty: 100, CostPrice: 10, Amount: 1000, HighestPrice: 11, Strategy: "龙头"},
	}); err != nil {
		t.Fatal(err)
	}
	positions, _ := db.RealPositions()
	cfg := config.DefaultQMTConfig()
	cfg.Advice.AddReopenDrawdownPct = -5
	in := AdviceInput{
		Positions: positions,
		Quotes:    map[string]*data.StockInfo{"600000": {Code: "600000", Price: 10.2}}, // 回撤 -7.3% 超 -5
		Scores:    map[string]combat_agent.StockScores{"600000": {Code: "600000", SignalActive: true}},
		Cfg:       cfg,
	}
	advices := adviseOnly(in)
	// 盈利 (10.2-10)/10=2%>0 → 会走格局
	if len(advices) != 1 || advices[0].Action != "格局" {
		t.Fatalf("回撤超阈值应只格局，got %+v", advices)
	}
}

// TestControllerTripAndIdempotent 验证熔断与 signal_id 幂等。
func TestControllerTripAndIdempotent(t *testing.T) {
	db := testDB(t)
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch r.URL.Path {
		case "/health":
			// §GAP2-W1 契约对齐：Health() 现要求 ok && broker_connected（与真实网关一致）。
			w.Write([]byte(`{"ok":true,"broker_connected":true,"ts":"now"}`))
		case "/order":
			w.Write([]byte(`{"ok":true,"order_id":"GW1"}`))
		case "/state":
			w.Write([]byte(`{"connected":true,"positions":[{"ts_code":"600000.SH","qty":100,"cost_price":10}]}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	cfg := config.DefaultQMTConfig()
	cfg.Enabled = true
	cfg.GatewayURL = srv.URL
	cfg.MissHeartbeatSec = 2

	exec := NewQMTClient(srv.URL, "", 2*time.Second, 0)
	ctrl := newPinnedController(exec, db, "u_1", cfg, nil)
	// §五枚老用例固定时刻：控制器时钟钉到当日北京时 10:15（fixedSessionNow 见 guards_test.go）。
	// 不固定则 PlaceOrder 默认吃真实钟，14:52 之后撞禁挂窗（收盘收摊腿生效），首笔「正常下单」
	// 就被真实拒掉 ⇒ 全例假红。断言一字未改：熔断与 signal_id 幂等照验，不是放松判据。
	ctrl.SetNow(fixedSessionNow)

	// 正常下单
	res, err := ctrl.PlaceOrder(OrderRequest{
		SignalID: "SIG1", Code: "600000.SH", Name: "浦发", Strategy: "龙头",
		Side: SideBuy, PriceType: "market", Price: 10, Qty: 100, Amount: 1000,
		CreatedAt: time.Now().Format(time.RFC3339),
	})
	if err != nil || res == nil || !res.OK {
		t.Fatalf("place order: %+v err=%v", res, err)
	}
	// 幂等：同一 signal_id 不重复下单
	res, err = ctrl.PlaceOrder(OrderRequest{
		SignalID: "SIG1", Code: "600000.SH", Name: "浦发", Strategy: "龙头",
		Side: SideBuy, PriceType: "market", Price: 10, Qty: 100, Amount: 1000,
		CreatedAt: time.Now().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("idempotent order should not error, got %v", err)
	}
	if res.OK || !stringsContains(res.Err, "duplicate") {
		t.Fatalf("expected duplicate rejection, got %+v", res)
	}
	// 熔断：HealthCheck 失败超时后拒绝下单
	ctrl.exec.Store(execHolder{failingExecutor{}})
	ctrl.mu.Lock()
	ctrl.lastHealthAt = time.Time{}
	ctrl.lastFailAt = time.Now().Add(-3 * time.Second)
	ctrl.mu.Unlock()
	ctrl.HealthCheck()
	if !ctrl.Tripped() {
		t.Fatal("expected circuit breaker tripped")
	}
	if _, err := ctrl.PlaceOrder(OrderRequest{SignalID: "SIG2", Code: "600000.SH", Side: SideBuy, Price: 10, Qty: 100, Amount: 1000, CreatedAt: time.Now().Format(time.RFC3339)}); err == nil {
		t.Fatal("expected order rejected while tripped")
	}
	// 恢复：健康恢复解熔
	ctrl.exec.Store(execHolder{exec})
	ctrl.mu.Lock()
	ctrl.lastFailAt = time.Time{}
	ctrl.lastHealthAt = time.Time{}
	ctrl.mu.Unlock()
	ctrl.HealthCheck()
	if ctrl.Tripped() {
		t.Fatal("expected circuit breaker un-tripped after recovery")
	}
}

// TestFromSignalNoLivePriceNoFakeRef P2#25 回归：行情缺失时 fromSignal 不得用成本价顶替现价——
// RefPrice 保持 0（自动卖出守卫据此拦截，避免按成本价挂错单），显示估值仍按成本价（ProfitPct=0）。
// English: P2#25 regression — a missing live quote must not be faked with cost price in fromSignal:
// RefPrice stays 0 (the auto-sell guard skips it, so no order at the wrong cost price) while the display
// estimate still uses cost (ProfitPct=0).
func TestFromSignalNoLivePriceNoFakeRef(t *testing.T) {
	pos := store.RealPosition{TsCode: "600000.SH", Name: "浦发", Qty: 100, CostPrice: 10, Amount: 1000}
	in := AdviceInput{Positions: []store.RealPosition{pos}}
	sig := combat_agent.Signal{
		Code: "600000", AlertType: "止损", Direction: "提醒", Action: "止损",
		Price:  0, // 行情缺失（触发价无效）
		Reason: "行情缺失止损",
	}
	pa := fromSignal(sig, in, time.Now(), "")
	if pa == nil {
		t.Fatal("fromSignal 不应返回 nil")
	}
	if pa.RefPrice != 0 {
		t.Fatalf("行情缺失时 RefPrice 应为 0（不可用做挂单价）, got %.2f", pa.RefPrice)
	}
	if pa.Action != "止损" || pa.Level != "高" {
		t.Fatalf("止损信号应映射为 止损/高, got %s/%s", pa.Action, pa.Level)
	}
	if pa.Amount != 1000 || pa.ProfitPct != 0 {
		t.Fatalf("展示估值应按成本价兜底 (Amount=1000, ProfitPct=0), got Amount=%.0f ProfitPct=%.2f", pa.Amount, pa.ProfitPct)
	}
}

// TestExecLogsFromRealDiscipline §统一纪律：execLogsFromReal 把实盘持仓映射为 ExecLog 视图时，
// 止盈/止损阈值取自统一纪律 DisciplineConfig（**止盈默认 0＝关闭**、止损 −7），使实盘
// CheckPositionAlerts 与模拟盘同口径；空配置（旧配置未设）只兜底止损、**止盈不得被回落成 15**。
// English: §unified-discipline — execLogsFromReal stamps the TP/SL thresholds from DisciplineConfig
// (TP default 0 = disabled, SL −7); zero config falls back for SL only — TP must stay 0 (§14.1).
func TestExecLogsFromRealDiscipline(t *testing.T) {
	positions := []store.RealPosition{
		{TsCode: "600000.SH", Name: "浦发", Qty: 100, CostPrice: 10, Amount: 1000, HighestPrice: 11, Strategy: "龙头"},
		{TsCode: "000001.SZ", Name: "平安", Qty: 0, CostPrice: 50}, // Qty≤0 → 跳过
	}
	disc := config.DefaultDisciplineConfig()
	logs := execLogsFromReal(positions, disc)
	if len(logs) != 1 {
		t.Fatalf("应映射 1 条 ExecLog（Qty≤0 跳过）, got %d", len(logs))
	}
	// §14.1：出厂止盈已关闭（0），止损仍 7。回落 15 会让实盘提醒侧继续触止盈。
	if logs[0].TakeProfitPct != 0 || logs[0].StopLossPct != 7 {
		t.Fatalf("统一纪律应写 止盈关闭(0)/止损7, got %.0f/%.0f", logs[0].TakeProfitPct, logs[0].StopLossPct)
	}
	// 空配置：止盈保持 0（不回落），止损兜底 7。
	zero := execLogsFromReal(positions, config.DisciplineConfig{})
	if zero[0].TakeProfitPct != 0 || zero[0].StopLossPct != 7 {
		t.Fatalf("空纪律应 止盈0/兜底止损7, got %.0f/%.0f", zero[0].TakeProfitPct, zero[0].StopLossPct)
	}
	// 自定义纪律（后台可配）取值生效：显式正数止盈仍可用。
	custom := config.DefaultDisciplineConfig()
	custom.TakeProfitPct, custom.StopLossPct = 20, 8
	cc := execLogsFromReal(positions, custom)
	if cc[0].TakeProfitPct != 20 || cc[0].StopLossPct != 8 {
		t.Fatalf("自定义纪律应写 止盈20/止损8, got %.0f/%.0f", cc[0].TakeProfitPct, cc[0].StopLossPct)
	}
}

// stringsContains 手写子串包含判断（测试断言辅助，避免依赖标准库 strings 之外行为）。
func stringsContains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || indexOf(s, sub) >= 0)
}

// indexOf 手写子串首现下标（-1=未找到），供 stringsContains 使用。
func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// failingExecutor 模拟网关失联。
// （failingExecutor simulates an unreachable gateway.）
type failingExecutor struct{}

// PlaceBuy 模拟网关失联：返回 DeadlineExceeded。
func (failingExecutor) PlaceBuy(req OrderRequest) (*OrderResult, error) {
	return nil, context.DeadlineExceeded
}

// PlaceSell PlaceSell。
// 桩：卖出恒超时，模拟下单失败的建议路径。
func (failingExecutor) PlaceSell(req OrderRequest) (*OrderResult, error) {
	return nil, context.DeadlineExceeded
}

// Cancel 模拟网关失联：返回 DeadlineExceeded。
func (failingExecutor) Cancel(orderID string) error { return context.DeadlineExceeded }

// State 模拟网关失联：返回 DeadlineExceeded。
func (failingExecutor) State() (*GatewayState, error) { return nil, context.DeadlineExceeded }

// Health Health。
// 桩：健康检查失败，触发熔断建议文案。
func (failingExecutor) Health() (bool, error) { return false, context.DeadlineExceeded }

// TestExecLogsFromRealEntryDate §PROD-T1（2026-09-18 生产实录）：buy_date 必须映射为
// ExecLog.EntryAt（超期判定按真实持仓交易日），空 buy_date 保持零值（下游按未知跳过）。
// English: §PROD-T1 — execLogsFromReal must carry buy_date into ExecLog.EntryAt; empty stays zero.
func TestExecLogsFromRealEntryDate(t *testing.T) {
	positions := []store.RealPosition{
		{TsCode: "603468.SH", Name: "津富士达", Qty: 100, CostPrice: 22.61, Amount: 2261, HighestPrice: 22.61, BuyDate: "2026-09-18"},
		{TsCode: "600000.SH", Name: "浦发", Qty: 100, CostPrice: 10, Amount: 1000, HighestPrice: 10}, // 券商快照行无开仓日
	}
	logs := execLogsFromReal(positions, config.DefaultDisciplineConfig())
	if len(logs) != 2 {
		t.Fatalf("应映射 2 条, got %d", len(logs))
	}
	if got := logs[0].EntryAt.Format("2006-01-02"); got != "2026-09-18" {
		t.Fatalf("buy_date 应透传为 EntryAt 2026-09-18, got %s", got)
	}
	if !logs[1].EntryAt.IsZero() {
		t.Fatalf("空 buy_date 必须保持零值（未知），got %v", logs[1].EntryAt)
	}
}

// TestAdviseT1LockedSkipsSellSide §PROD-T1：可卖量≤0（当日买入全锁）的持仓不得进入卖出侧——
// 生产实录形态复刻：两仓同为"远古开仓"（本应触发持仓超期离场），其一注入当日买入
// SellableQty=0 → 只剩另一只收到卖出级建议。
// English: §PROD-T1 — positions with zero sellable qty (T+1 locked) skip all sell-side advice;
// two identically overdue positions, one locked → only the unlocked one receives the exit advice.
func TestAdviseT1LockedSkipsSellSide(t *testing.T) {
	old := time.Now().AddDate(0, -2, 0).Format("2006-01-02")
	positions := []store.RealPosition{
		{TsCode: "600000.SH", Name: "可卖仓", Qty: 100, CostPrice: 10, Amount: 1000, HighestPrice: 10, BuyDate: old},
		{TsCode: "000001.SZ", Name: "锁仓", Qty: 200, CostPrice: 20, Amount: 4000, HighestPrice: 20, BuyDate: old},
	}
	quotes := map[string]*data.StockInfo{
		"600000": {Price: 10.05},
		"000001": {Price: 20.05},
	}
	in := AdviceInput{
		Agent:     combat_agent.New(&config.StrategyConfig{}),
		Positions: positions,
		Quotes:    quotes,
		Cfg:       config.QMTConfig{},
	}
	// 基线：无 SellableQty（未知=不锁）时两只都应触发卖出侧超期建议
	if codes := baseOf(in); len(codes) != 2 {
		t.Fatalf("基线应产出 2 条卖出级建议（超期），got %v", codes)
	}
	// 注入 000001 全锁：其卖出建议必须消失，600000 保留
	in.SellableQty = map[string]int{"600000.SH": 100, "000001.SZ": 0}
	out := adviseOnly(in)
	var sellCodes []string
	for _, a := range out {
		switch a.Action {
		case "止盈", "止损", "减仓":
			sellCodes = append(sellCodes, a.Code)
		}
	}
	for _, c := range sellCodes {
		if c == "000001" {
			t.Fatalf("T+1 全锁持仓不得出卖出建议，got %v", sellCodes)
		}
	}
	found := false
	for _, c := range sellCodes {
		if c == "600000" {
			found = true
		}
	}
	if !found {
		t.Fatalf("未锁持仓应保留超期卖出建议，got %v", sellCodes)
	}
}

// baseOf 基线建议中的卖出级代码（辅助）。
func baseOf(in AdviceInput) []string {
	var codes []string
	for _, a := range adviseOnly(in) {
		switch a.Action {
		case "止盈", "止损", "减仓":
			codes = append(codes, a.Code)
		}
	}
	return codes
}

// adviseOnly 测试辅助：只取建议列表本身。
// Advise 的第二个返回值（AdviceFilter，§ADVICE-TACTICS 的"被战法开关滤掉几条"）在需要它的
// 用例里单独断言；既有用例只关心列表内容，签名变化不让任何一条原断言放松。
// English: test helper taking only the list; the filter stat is asserted where it matters.
func adviseOnly(in AdviceInput) []PositionAdvice {
	list, _ := Advise(in)
	return list
}
