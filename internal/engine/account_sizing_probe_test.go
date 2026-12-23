// account_sizing_probe_test.go — §DYN-SIZE P6 账户级熔断接线回归。
//
// 五条锁：
//
//	① 无实盘账本 + 无显式注入 → 探针为 nil（AccountState 恒零 → 各上限因子弃权，零行为变更）；
//	② 显式注入 `SetAccountSizingProbe` 永远是最高优先级（与 `SetQMT` 的先后顺序无关）；
//	③ 有实盘账本 → 自动回落到内置探针，读齐三个读数；
//	④ 权益日快照日级去重（同一天只写一次，且写成功才置位）；
//	⑤ `rules.position.max_total_position_pct` 这个既有死字段被接通（显式 sizing 优先）。
//
// English: P6 account-breaker wiring regression — no ledger means the probe is nil (every
// account-level factor abstains, zero behaviour change); an explicit injection always wins;
// a live book auto-falls back to the built-in probe; the equity snapshot is deduped per day;
// the previously-dead position field is bridged (an explicit sizing value wins).
package engine

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/store"
)

// newProbeTestDB 建临时实盘账本。
func newProbeTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "probe.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// TestResolveAccountProbeAbstainsWithoutLedger 无账本、无注入 → nil（整组弃权）。
func TestResolveAccountProbeAbstainsWithoutLedger(t *testing.T) {
	e := &Engine{}
	if e.resolveAccountProbe() != nil {
		t.Fatal("无实盘账本且无显式注入时应返回 nil（各上限因子弃权）")
	}
}

// TestResolveAccountProbeExplicitOverrideWins 显式注入不被内置实现顶掉（两种调用顺序都锁）。
func TestResolveAccountProbeExplicitOverrideWins(t *testing.T) {
	db := newProbeTestDB(t)
	sentinel := func(string) (int, float64, float64, bool) { return 7, 0.2, 0.5, true }

	// 顺序 A：先注入，再 SetQMT
	eA := &Engine{userID: "u"}
	eA.SetAccountSizingProbe(sentinel)
	eA.SetQMT(nil, db)
	if p := eA.resolveAccountProbe(); p == nil {
		t.Fatal("顺序 A：显式注入应仍可用")
	} else if sl, _, _, _ := p("u"); sl != 7 {
		t.Fatalf("顺序 A：显式注入应胜出, got sl=%d", sl)
	}

	// 顺序 B：先 SetQMT（内置探针就位），再注入
	eB := &Engine{userID: "u"}
	eB.SetQMT(nil, db)
	eB.SetAccountSizingProbe(sentinel)
	if p := eB.resolveAccountProbe(); p == nil {
		t.Fatal("顺序 B：显式注入应仍可用")
	} else if sl, _, _, _ := p("u"); sl != 7 {
		t.Fatalf("顺序 B：显式注入应胜出, got sl=%d", sl)
	}
}

// TestResolveAccountProbeFallsBackToBuiltin 有实盘账本 → 自动回落到内置探针。
func TestResolveAccountProbeFallsBackToBuiltin(t *testing.T) {
	db := newProbeTestDB(t)
	e := &Engine{userID: "u"}
	e.SetQMT(nil, db)
	if e.resolveAccountProbe() == nil {
		t.Fatal("有实盘账本时应回落到内置探针（P6 接通）")
	}
}

// TestAccountSizingProbeReadsLedger 内置探针一次读齐三个读数（止损次数 / 权益回撤 / 总仓位占比）。
func TestAccountSizingProbeReadsLedger(t *testing.T) {
	db := newProbeTestDB(t)
	uid := "u_probe"
	now := cntime.In(time.Now())
	today := now.Format("2006-01-02")
	yesterday := now.AddDate(0, 0, -1).Format("2006-01-02")

	// 总仓位占比：券商回报 市值 8 万 / 总资产 10 万 = 0.80
	if err := db.UpsertRealAccount(store.RealAccount{
		UserID: uid, AvailableCash: 20000, TotalAsset: 100000, MarketValue: 80000,
	}); err != nil {
		t.Fatalf("UpsertRealAccount: %v", err)
	}
	// 权益序列：昨日 20 万 → 今日 10 万 ⇒ 回撤 0.50
	if err := db.RecordEquitySnapshot(uid, yesterday, 200000); err != nil {
		t.Fatalf("RecordEquitySnapshot: %v", err)
	}
	if err := db.RecordEquitySnapshot(uid, today, 100000); err != nil {
		t.Fatalf("RecordEquitySnapshot: %v", err)
	}
	// 当日一笔止损清仓（signal_id 冒号分段含「止损」）
	f := store.RealFill{
		OrderID: "S1", Code: "600001.SH", Side: "卖出", Price: 10, Qty: 100, Amount: 1000,
		UserID: uid, TradedAt: today + " 10:00:00", SignalID: "sell:600001:止损:" + today,
	}
	if err := db.ApplyRealFill(f); err != nil {
		t.Fatalf("ApplyRealFill: %v", err)
	}

	e := &Engine{userID: uid, realStore: db, cfgMgr: config.NewManagerWithRules(&config.Rules{})}
	sl, dd, tp, ok := e.accountSizingProbe(uid)
	if !ok {
		t.Fatal("有账本应 ok=true")
	}
	if sl != 1 {
		t.Fatalf("回看窗止损次数应为 1, got=%d", sl)
	}
	if dd < 0.4999 || dd > 0.5001 {
		t.Fatalf("权益回撤应为 0.50, got=%.4f", dd)
	}
	if tp < 0.7999 || tp > 0.8001 {
		t.Fatalf("总仓位占比应为 0.80, got=%.4f", tp)
	}

	// 端到端：§MARKET-SCALE-ACCOUNT-CAP 新口径——权益回撤只落独立 AccountScale 读数，
	// 不改变 MarketFactor/MarketScale/Scale（无市场因子时仍为 1.0）。
	rNoDD := signalctl.Regime{SizeCfg: config.DefaultSizingConfig().WithDefaults()}
	rNoDD.Account = signalctl.AccountState{WindowStopLosses: sl, TotalPosPct: tp}
	resNoDD := signalctl.ComputeSizing(rNoDD, buySig())
	r := signalctl.Regime{SizeCfg: config.DefaultSizingConfig().WithDefaults()}
	r.Account = signalctl.AccountState{WindowStopLosses: sl, EquityDrawdown: dd, TotalPosPct: tp}
	res := signalctl.ComputeSizing(r, buySig())
	if math.Abs(res.Scale-resNoDD.Scale) > 1e-12 || math.Abs(res.MarketScale-resNoDD.MarketScale) > 1e-12 || math.Abs(res.MarketFactor-resNoDD.MarketFactor) > 1e-12 {
		t.Fatalf("权益回撤不得改变动态仓位/市场因子: withDD scale=%.4f ms=%.4f mf=%.4f; noDD scale=%.4f ms=%.4f mf=%.4f",
			res.Scale, res.MarketScale, res.MarketFactor, resNoDD.Scale, resNoDD.MarketScale, resNoDD.MarketFactor)
	}
	if math.Abs(res.Scale-1.0) > 1e-9 || math.Abs(res.MarketFactor-1.0) > 1e-9 || math.Abs(res.MarketScale-1.0) > 1e-9 {
		t.Fatalf("无市场因子时 Scale/MarketFactor/MarketScale 应仍为 1.0，got scale=%.4f mf=%.4f ms=%.4f", res.Scale, res.MarketFactor, res.MarketScale)
	}
	if math.Abs(res.AccountScale-0.20) > 1e-6 {
		t.Fatalf("权益回撤 50%% 的独立账户读数应为 0.20, got=%.4f reasons=%v", res.AccountScale, res.Reasons)
	}

	// riskBudgetCap 仍参与有效 MarketScale 上限：止损放宽 6→12 ⇒ 有效 MS=0.5，纯 MarketFactor 不变。
	r2 := signalctl.Regime{SizeCfg: config.DefaultSizingConfig().WithDefaults()}
	r2.BaseStopLossPct = 6
	r2.StopLossOffsetPct = 6
	res2 := signalctl.ComputeSizing(r2, buySig())
	if math.Abs(res2.MarketScale-0.5) > 1e-9 {
		t.Fatalf("riskBudgetCap 应把有效 MarketScale 压到 0.5, got=%.4f", res2.MarketScale)
	}
	if math.Abs(res2.MarketFactor-1.0) > 1e-9 {
		t.Fatalf("纯 MarketFactor 不得含 riskBudgetCap, got=%.4f", res2.MarketFactor)
	}
}

// TestAccountSizingProbeNilStore 无账本时整组弃权。
func TestAccountSizingProbeNilStore(t *testing.T) {
	e := &Engine{userID: "u"}
	if _, _, _, ok := e.accountSizingProbe("u"); ok {
		t.Fatal("无实盘账本应 ok=false（整组弃权）")
	}
}

// TestRecordDailyEquitySnapshotDedups 权益日快照新契约：无券商回报不落点；同日节流窗内不重写；
// 节流窗外 upsert 覆盖最新权益（不再"同日只写一次"）。
func TestRecordDailyEquitySnapshotDedups(t *testing.T) {
	db := newProbeTestDB(t)
	uid := "u_snap"
	now := time.Date(2026, 12, 23, 10, 15, 0, 0, cntime.Loc)
	today := now.Format("2006-01-02")
	yesterday := now.AddDate(0, 0, -1).Format("2006-01-02")
	// 先铺一个更高的昨日峰值，让"今天是否真写了"可观测
	if err := db.RecordEquitySnapshot(uid, yesterday, 200000); err != nil {
		t.Fatalf("RecordEquitySnapshot: %v", err)
	}
	e := &Engine{userID: uid, realStore: db}
	clock := now
	e.SetClock(func() time.Time { return clock })
	oldThrottle := equitySnapThrottle
	equitySnapThrottle = 30 * time.Second
	t.Cleanup(func() { equitySnapThrottle = oldThrottle })

	// 券商尚未回报 → 不落点（也不置节流位）
	e.recordDailyEquitySnapshot()
	if _, ok, _ := db.EquityDrawdown(uid, today, today); ok {
		t.Fatal("券商未回报时不应落当日权益点")
	}

	// 回报后落点：峰值 20 万 / 最新 10 万 ⇒ 回撤 0.50
	if err := db.UpsertRealAccount(store.RealAccount{UserID: uid, TotalAsset: 100000}); err != nil {
		t.Fatalf("UpsertRealAccount: %v", err)
	}
	e.recordDailyEquitySnapshot()
	dd, ok, err := db.EquityDrawdown(uid, yesterday, today)
	if err != nil || !ok {
		t.Fatalf("落点后应有序列, ok=%v err=%v", ok, err)
	}
	if dd < 0.4999 || dd > 0.5001 {
		t.Fatalf("回撤应为 0.50, got=%.4f", dd)
	}

	// 节流窗内（+10s）再调：不重写（若被覆盖，回撤会变成 0.75）
	if err := db.UpsertRealAccount(store.RealAccount{UserID: uid, TotalAsset: 50000}); err != nil {
		t.Fatalf("UpsertRealAccount: %v", err)
	}
	clock = now.Add(10 * time.Second)
	e.recordDailyEquitySnapshot()
	if dd2, _, _ := db.EquityDrawdown(uid, yesterday, today); dd2 < 0.4999 || dd2 > 0.5001 {
		t.Fatalf("节流窗内不应重写, got=%.4f", dd2)
	}

	// 节流窗外（+31s）：upsert 覆盖新值，回撤变成 (200000-50000)/200000 = 0.75
	clock = now.Add(31 * time.Second)
	e.recordDailyEquitySnapshot()
	if dd3, _, _ := db.EquityDrawdown(uid, yesterday, today); dd3 < 0.7499 || dd3 > 0.7501 {
		t.Fatalf("节流窗外应 upsert 最新权益（回撤 0.75）, got=%.4f", dd3)
	}
}

// TestRecordDailyEquitySnapshotCoversMembersAndFinalWindow 多成员各自落点（不依赖 liveOwner）、
// 收盘窗强制终值且每账号每日只写一次；TZ=UTC 下日期按北京时间。
func TestRecordDailyEquitySnapshotCoversMembersAndFinalWindow(t *testing.T) {
	db := newProbeTestDB(t)
	for _, uid := range []string{"u_a", "u_b"} {
		if err := db.UpsertRealAccount(store.RealAccount{UserID: uid, TotalAsset: 100000}); err != nil {
			t.Fatalf("UpsertRealAccount(%s): %v", uid, err)
		}
	}
	// 收盘窗前（10:15）先写一轮
	clock := time.Date(2026, 12, 23, 10, 15, 0, 0, cntime.Loc)
	e := &Engine{realStore: db}
	e.SetMembers([]string{"u_a", "u_b"})
	e.SetClock(func() time.Time { return clock })
	oldThrottle := equitySnapThrottle
	equitySnapThrottle = 30 * time.Second
	t.Cleanup(func() { equitySnapThrottle = oldThrottle })

	e.recordDailyEquitySnapshot()
	day := "2026-12-23"
	for _, uid := range []string{"u_a", "u_b"} {
		eq, dy, _, ok, err := db.LatestEquitySnapshot(uid, day, day)
		if err != nil || !ok || dy != day || eq != 100000 {
			t.Fatalf("成员 %s 应有首轮快照 eq=100000, got eq=%.0f day=%q ok=%v err=%v", uid, eq, dy, ok, err)
		}
	}

	// 收盘窗（14:56）两颗都改值：强制写终值（不因 30s 节流漏写），每账号一次
	for _, uid := range []string{"u_a", "u_b"} {
		if err := db.UpsertRealAccount(store.RealAccount{UserID: uid, TotalAsset: 52000}); err != nil {
			t.Fatalf("UpsertRealAccount(%s): %v", uid, err)
		}
	}
	clock = time.Date(2026, 12, 23, 14, 56, 0, 0, cntime.Loc)
	e.recordDailyEquitySnapshot()
	for _, uid := range []string{"u_a", "u_b"} {
		eq, _, _, ok, err := db.LatestEquitySnapshot(uid, day, day)
		if err != nil || !ok || eq != 52000 {
			t.Fatalf("成员 %s 收盘窗应强制写终值 52000, got eq=%.0f ok=%v err=%v", uid, eq, ok, err)
		}
	}
	// 窗内再次改值并再调：终值已写，当日不再覆盖（每账号一次）
	for _, uid := range []string{"u_a", "u_b"} {
		if err := db.UpsertRealAccount(store.RealAccount{UserID: uid, TotalAsset: 30000}); err != nil {
			t.Fatalf("UpsertRealAccount(%s): %v", uid, err)
		}
	}
	clock = time.Date(2026, 12, 23, 15, 1, 0, 0, cntime.Loc)
	e.recordDailyEquitySnapshot()
	for _, uid := range []string{"u_a", "u_b"} {
		eq, _, _, _, _ := db.LatestEquitySnapshot(uid, day, day)
		if eq != 52000 {
			t.Fatalf("成员 %s 终值已写后当日不应再覆盖, got eq=%.0f", uid, eq)
		}
	}
}

// TestSizingContextPublishesMarketFactorAndAccountScale sizingContextFor 同时带出三层读数：
// 账户回撤只进 AccountScale，不改 MarketFactor/MS。
func TestSizingContextPublishesMarketFactorAndAccountScale(t *testing.T) {
	db := newProbeTestDB(t)
	uid := "u_ctx"
	clock := time.Date(2026, 12, 23, 10, 15, 0, 0, cntime.Loc)
	today := clock.Format("2006-01-02")
	yesterday := clock.AddDate(0, 0, -1).Format("2006-01-02")
	if err := db.RecordEquitySnapshot(uid, yesterday, 200000); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordEquitySnapshot(uid, today, 100000); err != nil {
		t.Fatal(err)
	}
	e := &Engine{userID: uid, realStore: db, cfgMgr: config.NewManagerWithRules(&config.Rules{})}
	e.SetClock(func() time.Time { return clock })
	ctxA := e.sizingContextFor(uid)
	if math.Abs(ctxA.AccountScale-0.20) > 1e-6 {
		t.Fatalf("AccountScale 应为 0.20（0.10/0.50）, got=%.4f", ctxA.AccountScale)
	}
	if ctxA.MarketFactor <= 0 || ctxA.MS <= 0 {
		t.Fatalf("MarketFactor/MS 应为有效读数, got mf=%.4f ms=%.4f", ctxA.MarketFactor, ctxA.MS)
	}
	if math.Abs(ctxA.MarketFactor-ctxA.MS) > 1e-12 {
		t.Fatalf("无 riskBudgetCap 时 MarketFactor 应与有效 MS 一致, got mf=%.4f ms=%.4f", ctxA.MarketFactor, ctxA.MS)
	}
	// 改变回撤不应改变 MarketFactor/MS（只改 AccountScale）
	if err := db.RecordEquitySnapshot(uid, today, 150000); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.sizingCtxCache = map[string]sizingCtx{}
	e.mu.Unlock()
	ctxB := e.sizingContextFor(uid)
	if math.Abs(ctxB.MarketFactor-ctxA.MarketFactor) > 1e-12 || math.Abs(ctxB.MS-ctxA.MS) > 1e-12 {
		t.Fatalf("回撤变化不得改 MarketFactor/MS: A(%.4f/%.4f) B(%.4f/%.4f)", ctxA.MarketFactor, ctxA.MS, ctxB.MarketFactor, ctxB.MS)
	}
	if math.Abs(ctxB.AccountScale-0.10/0.25) > 1e-6 {
		t.Fatalf("AccountScale 应随回撤变 0.4, got=%.4f", ctxB.AccountScale)
	}
}

// TestSizingConfigForBridgesLegacyTotalPosPct 既有死字段 rules.position.max_total_position_pct
// 被接通；显式 sizing 值优先；百分数写法（80）归一化为 0.8。
func TestSizingConfigForBridgesLegacyTotalPosPct(t *testing.T) {
	// ① 只有老字段 → 桥接
	cm := config.NewManagerWithRules(&config.Rules{Position: config.PositionConfig{MaxTotalPositionPct: 0.6}})
	e := &Engine{userID: "u", cfgMgr: cm}
	if got := e.sizingConfigFor("u").MaxTotalPositionPct; got != 0.6 {
		t.Fatalf("老字段 0.6 应桥接到定权上限, got=%v", got)
	}

	// ② 百分数写法 80 → 0.8（否则 limit/max(limit,risk) 恒 1.0，接了个寂寞）
	cm2 := config.NewManagerWithRules(&config.Rules{Position: config.PositionConfig{MaxTotalPositionPct: 80}})
	e2 := &Engine{userID: "u", cfgMgr: cm2}
	if got := e2.sizingConfigFor("u").MaxTotalPositionPct; got != 0.8 {
		t.Fatalf("百分数 80 应归一化为 0.8, got=%v", got)
	}

	// ③ 显式 sizing 值优先于老字段
	cm3 := config.NewManagerWithRules(&config.Rules{
		Position: config.PositionConfig{MaxTotalPositionPct: 0.6},
		Sizing:   config.SizingConfig{MaxTotalPositionPct: 0.5},
	})
	e3 := &Engine{userID: "u", cfgMgr: cm3}
	if got := e3.sizingConfigFor("u").MaxTotalPositionPct; got != 0.5 {
		t.Fatalf("显式 sizing 值应优先, got=%v", got)
	}

	// ④ 两者都没写 → 出厂默认 **1.00**（§DYN-SIZE v4：语义已从"逐笔缩放乘子"改为"目标仓位天花板"，
	// owner 裁决大牛市可以满仓，弱市靠因子压低；0.80 作为天花板会把 20% 资金永久锁在账外）。
	cm4 := config.NewManagerWithRules(&config.Rules{})
	e4 := &Engine{userID: "u", cfgMgr: cm4}
	if got := e4.sizingConfigFor("u").MaxTotalPositionPct; got != 1.00 {
		t.Fatalf("都未设置应回落到出厂默认 1.00（目标天花板）, got=%v", got)
	}
}

// buySig 一个"权重类因子全未命中"的最小买入信号（用于反证上限类因子的独立作用）。
func buySig() combat_agent.Signal { return combat_agent.Signal{} }
