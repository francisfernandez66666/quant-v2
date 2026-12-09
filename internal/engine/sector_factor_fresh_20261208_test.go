// sector_factor_fresh_20261208_test.go — §SECTOR-FACTOR 引擎侧三条"不报错但读数错"的锁（2026-12-08）。
//
// 三件事都只在运行期现形，编译与既有用例都发现不了：
//  1. 读错库：`sector_quadrant_obs` 在 live.db（realStore），读成 researchDB/d1Store 时
//     **全体票 100% 弃权**，而读面只显示"没有板块读数"，看不出是读错了库（#12）；
//  2. 观测窗：只认今天会让盘前几分钟弃权、只认上一交易日会让 08:45 之后一整天弃权，
//     两者都是"静默失效"，判据必须同时接受今天与上一交易日（#22）；
//  3. decision reason：P2 观察期必须留下可数的 `｜板块(观察)=…` 段（弃权也要显式记，
//     否则"非弃权率"永远数不出来）；real 期只在真有 state 时出现（#14/#15）。
//
// English: engine-side locks for the sector factor — read the right DB, the today-or-prev-trading-day
// observation window, and the P2 decision-reason segments.
package engine

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite" // 与 store 同驱动：测试直连同一份 live.db 种一行观测

	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/sizing_evo"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/trading"
)

// seedSectorObsDirect 直连 sqlite 种一行观测（store 包没有导出的 obs 写口——
// 生产上这张表由烘参脚本写，这里刻意走同一条边界，而不是给产品代码开一个测试专用写口）。
// English: seed one observation row via a direct sqlite handle (production writes it from the baking script).
func seedSectorObsDirect(t *testing.T, dbPath, day, sector, state string) {
	t.Helper()
	raw, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(30000)")
	if err != nil {
		t.Fatalf("直连 %s 失败: %v", dbPath, err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`INSERT INTO sector_quadrant_obs (day, sector, state, params_json)
		VALUES (?, ?, ?, '{}')`, day, sector, state); err != nil {
		t.Fatalf("种观测行失败: %v", err)
	}
}

// writeSectorMapFile 写一份当日的 sector_map（连接键：code → 东财板块名）。
// 与 pregen_sector_map_gz.py 同形状；day 是紧凑 YYYYMMDD，跨日整表弃权。
// English: write today's sector_map join-key file (compact day; cross-day = whole table unused).
func writeSectorMapFile(t *testing.T, day string, table map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sector_map.json")
	body, err := json.Marshal(map[string]any{"day": day, "generated_at": time.Now().Unix(), "sector_map": table})
	if err != nil {
		t.Fatalf("序列化 sector_map 失败: %v", err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatalf("写 sector_map 失败: %v", err)
	}
	return path
}

// TestSectorQuadrantDeltaReadsRealStore §9.1 #12：观测在 realStore 才读得到；读成 d1Store 必须弃权。
//
// 防的就是 registry 曾经犯过的错（把 d1Store 当 realStore 传）：那时所有读面"看起来正常"，
// 只是板块因子对全体票恒弃权、StockScale 永远少一项。
func TestSectorQuadrantDeltaReadsRealStore(t *testing.T) {
	dir := t.TempDir()
	realDB, err := store.Open(filepath.Join(dir, "live.db"))
	if err != nil {
		t.Fatalf("open real store: %v", err)
	}
	defer realDB.Close()
	d1DB, err := store.Open(filepath.Join(dir, "trading.db"))
	if err != nil {
		t.Fatalf("open d1 store: %v", err)
	}
	defer d1DB.Close()

	base := data.TradingDayDate(time.Now())
	seedSectorObsDirect(t, filepath.Join(dir, "live.db"), base, "半导体", "offense")
	mapPath := writeSectorMapFile(t, base, map[string]string{"600580.SH": "半导体"})

	cfg := config.DefaultQMTConfig()
	cfg.Enabled = true

	// 正腿：realStore=live.db（观测在这儿）⇒ 必须取到 offense 的 delta=1.0。
	e := newPinnedEngine()
	e.SetQMT(newPinnedController(trading.NoopExecutor{}, realDB, "u_1", cfg, nil), realDB)
	e.SetD1Store(d1DB)
	e.SetSectorMap(data.NewSectorMapCache(mapPath))
	if d, ok := e.sectorQuadrantDeltaFor("600580.SH"); !ok || d != 1.0 {
		t.Fatalf("realStore 有观测应取到 delta=1.0，got (%v,%v)", d, ok)
	}
	// 不带后缀同码也必须命中（连接键会归一后缀）。
	if d, ok := e.sectorQuadrantDeltaFor("600580"); !ok || d != 1.0 {
		t.Fatalf("裸 6 位码应同样命中，got (%v,%v)", d, ok)
	}

	// 反腿（本用例的重点）：把 realStore 指向 d1Store（观测不在那儿）⇒ 必须弃权，绝不给 (0,true)。
	e2 := newPinnedEngine()
	e2.SetQMT(newPinnedController(trading.NoopExecutor{}, d1DB, "u_1", cfg, nil), d1DB)
	e2.SetD1Store(d1DB)
	e2.SetSectorMap(data.NewSectorMapCache(mapPath))
	if d, ok := e2.sectorQuadrantDeltaFor("600580.SH"); ok || d != 0 {
		t.Fatalf("读错库（d1Store 无观测）必须弃权 (0,false)，got (%v,%v)", d, ok)
	}
}

// TestSectorQuadrantObsFreshWindow §9.1 #22：观测窗 = 今天 或 上一交易日，其余一律陈旧。
//
// 两档都必须有：盘前第一轮烘焙之前 MAX(day) 还停在上一交易日；08:45 首轮之后才是今天。
// 只认一档就会在另一半时间里对全体票弃权，而读面上只是"今天没有板块读数"。
func TestSectorQuadrantObsFreshWindow(t *testing.T) {
	base := data.TradingDayDate(time.Now())
	prev := prevTradingDay(base)
	// 负锁：prevTradingDay 不许退化成 AddTradingDays(base,-1)（那个函数对负数原样返回 base，
	// 窗口会悄悄塌成"只认今天"且下面两档断言仍可能全绿）。
	if prev == base {
		t.Fatalf("prevTradingDay(%s) 不应等于 base（窗口会退化成只认今天）", base)
	}
	// base 的再往前一个交易日：必须判陈旧（窗口只有两档，不是"近几天都算新"）。
	older := prevTradingDay(prev)

	cases := []struct {
		day  string
		want bool
	}{
		{base, true},
		{prev, true},
		{older, false},
		{"", false},
	}
	// 再加一档自然日：base-2 天（不按交易日推），必须判陈旧。
	if ts, err := time.ParseInLocation("20060102", base, time.Local); err == nil {
		cases = append(cases, struct {
			day  string
			want bool
		}{ts.AddDate(0, 0, -2).Format("20060102"), false})
	}
	for _, c := range cases {
		if got := quadrantObsFresh(c.day, base); got != c.want {
			t.Fatalf("quadrantObsFresh(%q, %q) 应为 %v，got %v", c.day, base, c.want, got)
		}
	}
}

// sectorReasonOf 用真引擎落一条决策快照并取回 reason（口径与生产同一处拼装）。
// English: persist one decision via the real engine and read its reason back.
func sectorReasonOf(t *testing.T, d *dynBuyReadout, code string) string {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "live.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	d.At = liveTestNow()
	e := &Engine{}
	e.realStore = db
	e.userID = "u_sec"
	sig := combat_agent.Signal{
		ID: "SIG-" + code, Code: code, Name: "板块票", StrategyID: "s1",
		Strategy: "龙头", Action: "buy",
	}
	e.persistDynBuyDecision(sig, d)
	rows, err := db.SignalDecisionsForDay("u_sec", data.TradingDayDate(d.At))
	if err != nil {
		t.Fatalf("读回决策快照: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("应有 1 行决策快照，got %d", len(rows))
	}
	return rows[0].Reason
}

// sectorBaseReadout 一条"能落库"的最小读数（Qty>0 ⇒ stage=evaluated）。
// English: a minimal persistable readout (Qty>0 so the stage is evaluated).
func sectorBaseReadout() *dynBuyReadout {
	return &dynBuyReadout{
		MarketScale: 0.6, StockScale: 1.0, PerTradePct: 0.2,
		Total: 200000, Cash: 100000, Target: 120000, CurStrat: 100000,
		Room: 20000, Qty: 1000, Notional: 10000,
	}
}

// TestSectorFactorObserveReasonSegment §9.1 #14：observe / real / 全关 三段拼装形状。
func TestSectorFactorObserveReasonSegment(t *testing.T) {
	// observe 期：带 state 与因子值 + kelly（kelly 供相关性分析，观察期唯一可得）。
	d := sectorBaseReadout()
	d.SectorObserve, d.SectorState, d.SectorFactor, d.KellyFactor = true, "offense", 1.30, 0.90
	obs := sectorReasonOf(t, d, "600101.SH")
	if !strings.Contains(obs, "｜板块(观察)=offense×1.30|kelly×0.90") {
		t.Fatalf("observe reason 应含「｜板块(观察)=offense×1.30|kelly×0.90」，got %q", obs)
	}
	if strings.Contains(obs, "｜板块=") {
		t.Fatalf("observe 段不得同时出现 real 段：%q", obs)
	}

	// real 期（enabled=true）：只在真有 state 时出现，且不带 observe 标记/kelly。
	d2 := sectorBaseReadout()
	d2.SectorState, d2.SectorFactor, d2.KellyFactor = "offense", 1.30, 0.90
	realReason := sectorReasonOf(t, d2, "600102.SH")
	if !strings.Contains(realReason, "｜板块=offense×1.30") {
		t.Fatalf("real reason 应含「｜板块=offense×1.30」，got %q", realReason)
	}
	if strings.Contains(realReason, "｜板块(观察)") || strings.Contains(realReason, "kelly×") {
		t.Fatalf("real 段不得带 observe 标记或 kelly：%q", realReason)
	}

	// 两开关全关：逐字节不出现「板块」段（P1 行为不变）。
	d3 := sectorBaseReadout()
	off := sectorReasonOf(t, d3, "600103.SH")
	if strings.Contains(off, "｜板块") || strings.Contains(off, "kelly×") {
		t.Fatalf("两开关全关不得出现板块段：%q", off)
	}
}

// TestSectorFactorObserveAbstainMarked §9.1 #15：observe + 弃权 ⇒ 显式「弃权」且因子值为 0 哨兵。
//
// 如果弃权时干脆不写段，观察期的"非弃权率"分母就少了一批——那正是要数的东西。
func TestSectorFactorObserveAbstainMarked(t *testing.T) {
	d := sectorBaseReadout()
	d.SectorObserve, d.SectorState, d.SectorFactor, d.KellyFactor = true, "", 0, 0.55
	reason := sectorReasonOf(t, d, "600104.SH")
	if !strings.Contains(reason, "｜板块(观察)=弃权|kelly×0.55") {
		t.Fatalf("observe 弃权应显式写「弃权」+kelly，got %q", reason)
	}
	if d.SectorFactor != 0 {
		t.Fatalf("弃权哨兵应为 0，got %v", d.SectorFactor)
	}
}

// TestEvoProfileCarriesNoSectorMeta §9.1 #20：进化器画像不得携带板块 Meta。
//
// L1 反事实重算用的是历史样本；给画像补一个「今天才有的」板块键，等于让同一份历史样本
// 在不同日子算出不同 scale——静默改变训练口径，且没有任何报错。
func TestEvoProfileCarriesNoSectorMeta(t *testing.T) {
	sig := combat_agent.Signal{
		Code: "600000.SH", Price: 10, ATR: 0.3, Confidence: 0.7,
		Meta: map[string]float64{signalctl.MetaSectorQuadrantDelta: 1.0},
	}
	if got := evoSignalProfile(sig).ToSignal("600000.SH"); got.Meta != nil {
		t.Fatalf("evoSignalProfile 不得携带 Meta（板块键会污染历史样本口径），got %+v", got.Meta)
	}
	if got := (sizing_evo.SignalProfile{}).ToSignal("600000"); got.Meta != nil {
		t.Fatalf("SignalProfile.ToSignal 基线不应有 Meta，got %+v", got.Meta)
	}
}
