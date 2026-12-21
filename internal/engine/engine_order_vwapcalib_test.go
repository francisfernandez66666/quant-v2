// engine_order_vwapcalib_test.go — §VWAP-PULLBACK-DYNAMIC（2026-12-21）云端 Go 镜像行为锁。
//
// 四个场景：分钟库命中（cell + gap 放大 + 委托价）、关闭态与旧公式逐值相等、
// 缺数据/样本不足回退基础值（含 gap_base<=0 不重开）、当日 regime 新鲜度门。
// 时钟/连续竞价/动态总开关全部经测试缝钉死，日期一律北京口径，不依赖宿主本地时区。
package engine

import (
	"fmt"
	"math"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// vwapCalibFixedNow 测试基准时刻：北京 2026-12-21 10:00（桶 0）。
func vwapCalibFixedNow() time.Time {
	return time.Date(2026, 12, 21, 10, 0, 0, 0, cntime.Loc)
}

// pinVWAPCalibClock 钉死 §B6 的解析时刻与连续竞价门，测试结束自动复原。
func pinVWAPCalibClock(t *testing.T, now time.Time) {
	t.Helper()
	oldNow := vwapPullbackNow
	oldTrade := isContinuousTrade
	vwapPullbackNow = func() time.Time { return now }
	isContinuousTrade = func(time.Time) bool { return true }
	t.Cleanup(func() {
		vwapPullbackNow = oldNow
		isContinuousTrade = oldTrade
	})
}

// vwapCalibDayHHMM 返回一整天 48 根 5 分钟 bar 的 HH:MM（09:35..11:30、13:05..15:00）。
func vwapCalibDayHHMM() []string {
	out := make([]string, 0, 48)
	for i := 0; i < 24; i++ {
		total := 9*60 + 35 + 5*i
		out = append(out, fmt.Sprintf("%02d:%02d", total/60, total%60))
	}
	for i := 0; i < 24; i++ {
		total := 13*60 + 5 + 5*i
		out = append(out, fmt.Sprintf("%02d:%02d", total/60, total%60))
	}
	return out
}

// seedVWAPCalibMinuteDay 写入某日 48 根分钟线（close 固定、low 固定；量额同值口径使 div=1）。
func seedVWAPCalibMinuteDay(t *testing.T, db *store.DB, day string, close, low float64) {
	t.Helper()
	hhmm := vwapCalibDayHHMM()
	bars := make([]store.MinuteBar, 0, len(hhmm))
	for _, hm := range hhmm {
		bars = append(bars, store.MinuteBar{
			TsCode: "600000.SH", Scale: 5, Ts: day + " " + hm + ":00",
			Open: close, High: close, Low: low, Close: close,
			Vol: 1000, Amount: close * 1000,
		})
	}
	if _, err := db.UpsertMinuteBars(bars); err != nil {
		t.Fatalf("seed minute bars %s: %v", day, err)
	}
}

// seedVWAPCalibThreeDays 写 3 个历史完整交易日 + 当日（当日必须被排除）。
func seedVWAPCalibThreeDays(t *testing.T, db *store.DB) {
	t.Helper()
	for _, day := range []string{"2026-12-16", "2026-12-17", "2026-12-18"} {
		seedVWAPCalibMinuteDay(t, db, day, 10.0, 9.7)
	}
	seedVWAPCalibMinuteDay(t, db, "2026-12-21", 10.0, 9.7)
}

// seedVWAPCalibRisingIndex 写 45 个连续自然日的上涨指数（MA20 与斜率同时向上 ⇒ 历史日 bull）。
func seedVWAPCalibRisingIndex(t *testing.T, db *store.DB) {
	t.Helper()
	end := time.Date(2026, 12, 18, 0, 0, 0, 0, cntime.Loc)
	rows := make([]map[string]any, 0, 45)
	for i := 0; i < 45; i++ {
		day := end.AddDate(0, 0, -i).Format("20060102")
		px := 10.0 + 0.1*float64(45-i)
		rows = append(rows, map[string]any{
			"ts_code": "000001.SH", "trade_date": day,
			"open": px, "high": px, "low": px, "close": px,
			"pre_close": px, "change": 0.0, "pct_chg": 0.0, "vol": 0.0, "amount": 0.0,
		})
	}
	if _, err := db.InsertRows("index_daily", store.TableColumns("index_daily"), rows); err != nil {
		t.Fatalf("seed index_daily: %v", err)
	}
}

func setVWAPCalibRegime(e *Engine, state string, at time.Time) {
	e.mu.Lock()
	e.lastTMarketState = state
	e.lastTMarketStateAt = at
	e.mu.Unlock()
}

func approxVWAPCalib(a, b float64) bool { return math.Abs(a-b) <= 1e-9 }

func TestVWAPPullbackDynamicUsesMinuteStore(t *testing.T) {
	now := vwapCalibFixedNow()
	pinVWAPCalibClock(t, now)
	e, db, _, orders := newQMTEngine(t, func(c *config.QMTConfig) {
		c.FixedAmount = 30000
		c.EntryPullbackPct = 0.6
		c.EntryPullbackMaxGapPct = 1.0
		c.MaxSignalVWAPPremiumPct = 0
	})
	e.SetClock(func() time.Time { return now })
	e.QMTController().SetNow(func() time.Time { return now })
	seedVWAPCalibThreeDays(t, db)
	setVWAPCalibRegime(e, "range", now.Add(-10*time.Second))

	cfg := e.QMTController().Config()
	pct, gap, tr := e.vwapPullbackEffective("600000", cfg, now)
	if !approxVWAPCalib(pct, 3.0) || !approxVWAPCalib(gap, 3.0) {
		t.Fatalf("生效值应为 cell=3.0/gap=3.0（全样本回撤 3%%），got pct=%v gap=%v trace=%+v", pct, gap, tr)
	}
	if tr.Source != "cell" || tr.Bucket != 0 || tr.Samples != 33 || tr.Regime != "range" {
		t.Fatalf("trace 应命中 cell/桶0/33样本/range（当日 bar 不得计入），got %+v", tr)
	}
	if !approxVWAPCalib(tr.Base, 0.6) || !tr.DynamicOn {
		t.Fatalf("trace 基础值/开关异常：%+v", tr)
	}

	// 委托价：VWAP=100、现价=101、pct=3%、gap=3% ⇒ max(97, 97.97)=97.97。
	sig := combatSignalForVWAPCalib("VWAPCAL1", 101)
	e.autoPlace(sig, map[string]*data.StockInfo{"600000": {Code: "600000", Price: 101, Amount: 100 * 1e6, Volume: 1e6}})
	if len(*orders) != 1 {
		t.Fatalf("应下 1 单，got %d", len(*orders))
	}
	if p, _ := (*orders)[0]["price"].(float64); !approxVWAPCalib(p, 97.97) {
		t.Fatalf("校准 pct=3%%/gap=3%% 时委托价应为 97.97，got %v", p)
	}
	if to, _ := (*orders)[0]["timeout_sec"].(float64); to != 120 {
		t.Fatalf("回踩单必须带超时 120s，got %v", to)
	}
}

func TestVWAPPullbackDynamicDisabledMatchesLegacy(t *testing.T) {
	now := vwapCalibFixedNow()
	pinVWAPCalibClock(t, now)
	oldEnabled := vwapPullbackDynamicEnabled
	vwapPullbackDynamicEnabled = func() bool { return false }
	t.Cleanup(func() { vwapPullbackDynamicEnabled = oldEnabled })

	e, db, _, orders := newQMTEngine(t, func(c *config.QMTConfig) {
		c.FixedAmount = 30000
		c.EntryPullbackPct = 3
		c.EntryPullbackMaxGapPct = 1.0
		c.MaxSignalVWAPPremiumPct = 0
	})
	e.SetClock(func() time.Time { return now })
	e.QMTController().SetNow(func() time.Time { return now })
	seedVWAPCalibThreeDays(t, db) // 有数据也必须完全不看

	cfg := e.QMTController().Config()
	pct, gap, tr := e.vwapPullbackEffective("600000", cfg, now)
	if !approxVWAPCalib(pct, 3.0) || !approxVWAPCalib(gap, 1.0) {
		t.Fatalf("关闭态应返回基础值 3.0/1.0，got pct=%v gap=%v", pct, gap)
	}
	if tr.Source != "disabled" || tr.DynamicOn || tr.Bucket != -1 {
		t.Fatalf("关闭态 trace 应为 disabled/未进动态，got %+v", tr)
	}

	// 旧公式：target=97、floor=99.99 ⇒ 99.99。
	sig := combatSignalForVWAPCalib("VWAPCAL2", 101)
	e.autoPlace(sig, map[string]*data.StockInfo{"600000": {Code: "600000", Price: 101, Amount: 100 * 1e6, Volume: 1e6}})
	if len(*orders) != 1 {
		t.Fatalf("应下 1 单，got %d", len(*orders))
	}
	if p, _ := (*orders)[0]["price"].(float64); !approxVWAPCalib(p, 99.99) {
		t.Fatalf("关闭态委托价必须与旧公式一致 99.99，got %v", p)
	}

	// base<=0：整段关（source=off），动态也不启用。
	cfg2 := cfg
	cfg2.EntryPullbackPct = 0
	pct2, gap2, tr2 := e.vwapPullbackEffective("600000", cfg2, now)
	if pct2 != 0 || !approxVWAPCalib(gap2, 1.0) || tr2.Source != "off" || tr2.DynamicOn {
		t.Fatalf("base<=0 应为 off/0/gap_base，got pct=%v gap=%v trace=%+v", pct2, gap2, tr2)
	}
}

func TestVWAPPullbackDynamicMissingDataFallback(t *testing.T) {
	now := vwapCalibFixedNow()
	pinVWAPCalibClock(t, now)

	// ① 完全没有库：barStore()==nil ⇒ fallback_base。
	e0 := &Engine{}
	cfg0 := config.DefaultQMTConfig()
	cfg0.EntryPullbackPct = 3
	cfg0.EntryPullbackMaxGapPct = 1.0
	pct, gap, tr := e0.vwapPullbackEffective("600000", cfg0, now)
	if !approxVWAPCalib(pct, 3.0) || !approxVWAPCalib(gap, 1.0) || tr.Source != "fallback_base" {
		t.Fatalf("无库应回退基础值 3.0/1.0，got pct=%v gap=%v trace=%+v", pct, gap, tr)
	}

	// ② 有库但无分钟数据：同旧公式 99.99。
	e, db, _, orders := newQMTEngine(t, func(c *config.QMTConfig) {
		c.FixedAmount = 30000
		c.EntryPullbackPct = 3
		c.EntryPullbackMaxGapPct = 1.0
		c.MaxSignalVWAPPremiumPct = 0
	})
	e.SetClock(func() time.Time { return now })
	e.QMTController().SetNow(func() time.Time { return now })
	setVWAPCalibRegime(e, "range", now.Add(-10*time.Second))
	cfg := e.QMTController().Config()
	pct, gap, tr = e.vwapPullbackEffective("600000", cfg, now)
	if !approxVWAPCalib(pct, 3.0) || !approxVWAPCalib(gap, 1.0) || tr.Source != "fallback_base" {
		t.Fatalf("空分钟表应回退基础值，got pct=%v gap=%v trace=%+v", pct, gap, tr)
	}
	sig := combatSignalForVWAPCalib("VWAPCAL3", 101)
	e.autoPlace(sig, map[string]*data.StockInfo{"600000": {Code: "600000", Price: 101, Amount: 100 * 1e6, Volume: 1e6}})
	if len(*orders) != 1 {
		t.Fatalf("应下 1 单，got %d", len(*orders))
	}
	if p, _ := (*orders)[0]["price"].(float64); !approxVWAPCalib(p, 99.99) {
		t.Fatalf("无数据回退时委托价应为旧公式 99.99，got %v", p)
	}

	// ③ 单日根数不足 min_bars_per_day：整天被剔除 ⇒ fallback_base。
	short := make([]store.MinuteBar, 0, 10)
	for i := 0; i < 10; i++ {
		total := 9*60 + 35 + 5*i
		short = append(short, store.MinuteBar{
			TsCode: "600000.SH", Scale: 5,
			Ts:   fmt.Sprintf("2026-12-18 %02d:%02d:00", total/60, total%60),
			Open: 10, High: 10, Low: 9.7, Close: 10, Vol: 1000, Amount: 10000,
		})
	}
	if _, err := db.UpsertMinuteBars(short); err != nil {
		t.Fatalf("seed short day: %v", err)
	}
	e2, _, _, _ := newQMTEngine(t, func(c *config.QMTConfig) {
		c.EntryPullbackPct = 3
		c.EntryPullbackMaxGapPct = 1.0
	})
	e2.SetClock(func() time.Time { return now })
	e2.QMTController().SetNow(func() time.Time { return now })
	setVWAPCalibRegime(e2, "range", now.Add(-10*time.Second))
	cfg2 := e2.QMTController().Config()
	pct, gap, tr = e2.vwapPullbackEffective("600000", cfg2, now)
	if !approxVWAPCalib(pct, 3.0) || !approxVWAPCalib(gap, 1.0) || tr.Source != "fallback_base" {
		t.Fatalf("样本不足应回退基础值，got pct=%v gap=%v trace=%+v", pct, gap, tr)
	}
}

func TestVWAPPullbackDynamicGapBaseZeroNotReopened(t *testing.T) {
	now := vwapCalibFixedNow()
	pinVWAPCalibClock(t, now)
	e, db, _, orders := newQMTEngine(t, func(c *config.QMTConfig) {
		c.FixedAmount = 30000
		c.EntryPullbackPct = 0.6
		c.EntryPullbackMaxGapPct = -1 // 显式取消下限 ⇒ EffectiveEntryPullbackMaxGapPct()==0
		c.MaxSignalVWAPPremiumPct = 0
	})
	e.SetClock(func() time.Time { return now })
	e.QMTController().SetNow(func() time.Time { return now })
	seedVWAPCalibThreeDays(t, db)
	setVWAPCalibRegime(e, "range", now.Add(-10*time.Second))

	cfg := e.QMTController().Config()
	if gapBase := cfg.EffectiveEntryPullbackMaxGapPct(); gapBase != 0 {
		t.Fatalf("测试前提：gap_base 应为 0，got %v", gapBase)
	}
	pct, gap, tr := e.vwapPullbackEffective("600000", cfg, now)
	if !approxVWAPCalib(pct, 3.0) || gap != 0 || tr.Source != "cell" {
		t.Fatalf("校准命中但 gap_base<=0 时不得重开让价下限，got pct=%v gap=%v trace=%+v", pct, gap, tr)
	}
	sig := combatSignalForVWAPCalib("VWAPCAL4", 101)
	e.autoPlace(sig, map[string]*data.StockInfo{"600000": {Code: "600000", Price: 101, Amount: 100 * 1e6, Volume: 1e6}})
	if len(*orders) != 1 {
		t.Fatalf("应下 1 单，got %d", len(*orders))
	}
	if p, _ := (*orders)[0]["price"].(float64); !approxVWAPCalib(p, 97.0) {
		t.Fatalf("gap_base=0 时委托价应为 target=97.00，got %v", p)
	}
}

func TestVWAPPullbackDynamicRegimeFreshness(t *testing.T) {
	now := vwapCalibFixedNow()
	pinVWAPCalibClock(t, now)
	e, db, _, _ := newQMTEngine(t, func(c *config.QMTConfig) {
		c.EntryPullbackPct = 0.6
		c.EntryPullbackMaxGapPct = 1.0
	})
	e.SetClock(func() time.Time { return now })
	e.QMTController().SetNow(func() time.Time { return now })
	seedVWAPCalibThreeDays(t, db)
	seedVWAPCalibRisingIndex(t, db)
	cfg := e.QMTController().Config()

	// 新鲜 bull：历史日全标 bull ⇒ 命中 cell 0|bull。
	setVWAPCalibRegime(e, "bull", now.Add(-10*time.Second))
	_, _, tr := e.vwapPullbackEffective("600000", cfg, now)
	if tr.Regime != "bull" || tr.Source != "cell" || tr.Samples != 33 {
		t.Fatalf("新鲜 bull 应命中 cell/bull/33，got %+v", tr)
	}

	// 新鲜 bear：没有 bear 格子 ⇒ 回落 bucket（样本仍在）。
	setVWAPCalibRegime(e, "bear", now.Add(-10*time.Second))
	_, _, tr = e.vwapPullbackEffective("600000", cfg, now)
	if tr.Regime != "bear" || tr.Source != "bucket" || tr.Samples != 33 {
		t.Fatalf("新鲜 bear 无格子应回落 bucket，got %+v", tr)
	}

	// 过期 bull / 零时刻 / 未来时刻 / 陌生词：一律 range（不读 Regime.AsOf）。
	cases := []struct {
		name  string
		state string
		at    time.Time
	}{
		{"过期", "bull", now.Add(-time.Duration(TRegimeStaleSeconds()+5) * time.Second)},
		{"零时刻", "bull", time.Time{}},
		{"未来时刻", "bull", now.Add(5 * time.Second)},
		{"陌生词", "moon", now.Add(-10 * time.Second)},
	}
	for _, c := range cases {
		setVWAPCalibRegime(e, c.state, c.at)
		_, _, tr = e.vwapPullbackEffective("600000", cfg, now)
		if tr.Regime != "range" || tr.Source != "bucket" {
			t.Fatalf("%s：regime 应归 range 并回落 bucket，got %+v", c.name, tr)
		}
	}
}

// combatSignalForVWAPCalib 构造买入信号（与既有 §B6 用例同形）。
func combatSignalForVWAPCalib(id string, price float64) combat_agent.Signal {
	return combat_agent.Signal{ID: id, Code: "600000", Name: "浦发",
		Strategy: "龙头", Direction: "做多", Price: price}
}
