// signal_live_20261216_test.go — §SIGNAL-WATCH（2026-12-16）引擎写入方行为锁。
//
// 活性表只做观测：心跳 @chain 在本轮零信号时也写（把"全链没有信号"与"打分链停了"分开）、
// 买键复用委托幂等键构造器、反向读数过滤"提示"级、逐成员落库、卖侧类别与委托键逐字一致。
package engine

import (
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/trading"
)

// slFixture 建一个只测活性写入的引擎：可分别设置买卖两侧宽限，库落临时目录。
func slFixture(t *testing.T, buyGrace, sellGrace int) (*Engine, *store.DB, *trading.Controller) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "live.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	cfg := config.DefaultQMTConfig()
	cfg.SignalGoneCancelSec = buyGrace
	cfg.SellSignalGoneCancelSec = sellGrace
	ctrl := trading.NewController(nil, db, "u1", cfg, nil)
	e := &Engine{}
	e.realStore = db
	e.qmtCtrl = ctrl
	e.userID = "u1"
	return e, db, ctrl
}

func slRowMap(rows []store.SignalLive) map[string]string {
	m := make(map[string]string, len(rows))
	for _, r := range rows {
		m[r.Key] = r.At
	}
	return m
}

// TestPublishSignalLiveWritesHeartbeatEvenWithNoSignals 本轮零信号仍有 @chain 心跳。
func TestPublishSignalLiveWritesHeartbeatEvenWithNoSignals(t *testing.T) {
	e, db, _ := slFixture(t, 60, 0)
	at := time.Date(2026, 12, 16, 10, 0, 0, 0, cntime.Loc)
	day := data.TradingDayDate(at)
	e.publishSignalLive(liveSignalFeed{At: at})

	rows, err := db.SignalLiveForDay("u1", day)
	if err != nil {
		t.Fatalf("SignalLiveForDay: %v", err)
	}
	if len(rows) != 1 || rows[0].Key != trading.SignalLiveChainKey {
		t.Fatalf("零信号时也必须写心跳 @chain, got %+v", rows)
	}
	if rows[0].At != at.Format(time.RFC3339) {
		t.Fatalf("心跳 at 必须用本轮统一时刻 %s, got %q", at.Format(time.RFC3339), rows[0].At)
	}
}

// TestPublishSignalLiveOffWritesNothing 两把开关都 0 ⇒ 表里 0 行（关态不碰库）。
func TestPublishSignalLiveOffWritesNothing(t *testing.T) {
	e, db, _ := slFixture(t, 0, 0)
	at := time.Date(2026, 12, 16, 10, 0, 0, 0, cntime.Loc)
	day := data.TradingDayDate(at)
	e.publishSignalLive(liveSignalFeed{
		At: at,
		Buys: []combat_agent.Signal{
			{Code: "600000.SH", Strategy: "n_shape", Action: "买入"},
		},
		Bears: []combat_agent.Signal{
			{Code: "600000.SH", Action: "卖出", SellLevel: "清仓"},
		},
	})
	rows, err := db.SignalLiveForDay("u1", day)
	if err != nil {
		t.Fatalf("SignalLiveForDay: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("两把开关都关着不许写任何活性行, got %+v", rows)
	}
}

// TestPublishSignalLiveFiltersHintLevel "提示"级卖点够不上撤销合规买单的强度，不进 bear:。
func TestPublishSignalLiveFiltersHintLevel(t *testing.T) {
	e, db, _ := slFixture(t, 60, 0)
	at := time.Date(2026, 12, 16, 10, 0, 0, 0, cntime.Loc)
	day := data.TradingDayDate(at)
	e.publishSignalLive(liveSignalFeed{
		At: at,
		Bears: []combat_agent.Signal{
			{Code: "600000.SH", Action: "卖出", SellLevel: "提示"},
			{Code: "600001.SH", Action: "卖出", SellLevel: "清仓"},
			{Code: "600002.SH", Action: "观察", SellLevel: "清仓"},
		},
	})
	rows, err := db.SignalLiveForDay("u1", day)
	if err != nil {
		t.Fatalf("SignalLiveForDay: %v", err)
	}
	got := slRowMap(rows)
	if len(got) != 2 {
		t.Fatalf("应只有 @chain + bear:600001 两行, got %+v", got)
	}
	if _, ok := got[trading.SignalLiveChainKey]; !ok {
		t.Fatal("缺心跳行")
	}
	if _, ok := got[trading.SignalLiveBearKey("600001")]; !ok {
		t.Fatalf("清仓级卖点应写 bear 行, got %+v", got)
	}
	if _, ok := got[trading.SignalLiveBearKey("600000")]; ok {
		t.Fatal("提示级卖点绝不许写 bear（够不上撤单证据强度）")
	}
	if _, ok := got[trading.SignalLiveBearKey("600002")]; ok {
		t.Fatal("Action!=卖出不得写 bear")
	}
}

// TestPublishSignalLivePerMember 共享引擎逐成员落库（与 persistDynBuyDecision 同姿势）。
func TestPublishSignalLivePerMember(t *testing.T) {
	e, db, _ := slFixture(t, 60, 0)
	e.SetMembers([]string{"u_a", "u_b"})
	at := time.Date(2026, 12, 16, 10, 0, 0, 0, cntime.Loc)
	day := data.TradingDayDate(at)
	e.publishSignalLive(liveSignalFeed{At: at})
	for _, uid := range []string{"u_a", "u_b"} {
		rows, err := db.SignalLiveForDay(uid, day)
		if err != nil {
			t.Fatalf("SignalLiveForDay(%s): %v", uid, err)
		}
		if len(rows) != 1 || rows[0].Key != trading.SignalLiveChainKey {
			t.Fatalf("成员 %s 应有 1 条心跳, got %+v", uid, rows)
		}
	}
}

// TestPublishSignalLiveSellClassMatchesOrderKey 写出的 sell 键与 realSellSignalID 的类别逐字相同；
// 只有止损/止盈/减仓三个有委托键的类别落行（加仓/持有不算卖侧活性）。
func TestPublishSignalLiveSellClassMatchesOrderKey(t *testing.T) {
	e, db, ctrl := slFixture(t, 0, 60) // 只开卖侧也要写
	e.publishSellSignalLive(ctrl, db, "u1", []trading.PositionAdvice{
		{Code: "600000", Action: "止损"},
		{Code: "600001", Action: "止盈"},
		{Code: "600002", Action: "减仓"},
		{Code: "600003", Action: "加仓"},
		{Code: "600004", Action: "持有"},
	})
	day := data.TradingDayDate(time.Now())
	rows, err := db.SignalLiveForDay("u1", day)
	if err != nil {
		t.Fatalf("SignalLiveForDay: %v", err)
	}
	got := slRowMap(rows)
	want := []string{
		"sell:600000:止损:" + day,
		"sell:600001:止盈:" + day,
		"sell:600002:减仓:" + day,
	}
	if len(got) != len(want) {
		t.Fatalf("应写 3 条卖侧活性行，got %+v", got)
	}
	for i, cls := range []string{"止损", "止盈", "减仓"} {
		if realSellSignalID([]string{"600000", "600001", "600002"}[i], cls) != want[i] {
			t.Fatalf("realSellSignalID 类别串漂移: got %q want %q",
				realSellSignalID([]string{"600000", "600001", "600002"}[i], cls), want[i])
		}
		if _, ok := got[want[i]]; !ok {
			t.Fatalf("缺卖侧活性键 %q, got %+v", want[i], got)
		}
	}
	if _, ok := got["sell:600003:加仓:"+day]; ok {
		t.Fatal("加仓不是卖侧活性类别，不得写 sell 行")
	}
}

// TestPublishSellSignalLiveIsPerAccount 卖侧活性逐账号写：A 的持仓判据不能变成 B 的活信号。
func TestPublishSellSignalLiveIsPerAccount(t *testing.T) {
	e, db, ctrl := slFixture(t, 0, 60)
	e.SetMembers([]string{"u_a", "u_b"})
	day := data.TradingDayDate(time.Now())
	e.publishSellSignalLive(ctrl, db, "u_a", []trading.PositionAdvice{
		{Code: "600000", Action: "止损"},
	})
	rowsA, err := db.SignalLiveForDay("u_a", day)
	if err != nil {
		t.Fatalf("SignalLiveForDay(u_a): %v", err)
	}
	if len(rowsA) != 1 || rowsA[0].Key != realSellSignalID("600000", "止损") {
		t.Fatalf("u_a 应有自己的卖侧活性行, got %+v", rowsA)
	}
	rowsB, err := db.SignalLiveForDay("u_b", day)
	if err != nil {
		t.Fatalf("SignalLiveForDay(u_b): %v", err)
	}
	if len(rowsB) != 0 {
		t.Fatalf("u_b 不得继承 u_a 的卖侧活性, got %+v", rowsB)
	}
}
