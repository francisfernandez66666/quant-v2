// market_risk_daily_refresh_20261130_test.go — §RISK-DAILY-LIVE（2026-11-30）。
//
// 背景（现网实读）：`market_risk_daily` 20261130 那行停在 情绪=高潮 / 状态=range /
// max_pos_pct=0.35 / updated_at=10:51:33，而状态机 11:29 已经翻 bull（仓位档 60%）。
// 根因是落库闸门写成"进程级每日一次"——同一天第一次写成功后就再也不覆盖。
// 两个下游都读这一行：前端情绪卡（GET /api/market/emotion/history）与
// 烘参 flow_snapshot（posRel 的分母），于是盒子整天拿上午的 range/0.35 算象限。
//
// 这一批钉三条边界：
//  1. 语义状态（情绪/市场状态/风险档/原因/仓位档/连板）变了 ⇒ 立刻覆盖；
//  2. 同一份状态重复来 ⇒ 5 分钟内不重复写（up_ratio/break_rate 每轮都在动，不设下限=每 5s 一行）；
//  3. 过了回写间隔 ⇒ 同状态也刷新一次逐轮读数。
//
// English: locks for the risk-daily write gate — state changes overwrite immediately, an
// identical snapshot is throttled to one flush per riskDailyRefreshEvery, and a stale
// identical snapshot is refreshed so per-round inputs keep moving.
package engine

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/store"
)

// resetRiskDailyGuard 清进程级闸门（它是包级变量，用例之间必须互相隔离）。
func resetRiskDailyGuard() {
	macroDailyGuardMu.Lock()
	macroDailyGuardDay, macroDailyGuardFP, macroDailyGuardAt = "", "", time.Time{}
	macroDailyGuardMu.Unlock()
}

func newRiskDailyEngine(t *testing.T) (*Engine, *store.DB) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "risk_daily.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return &Engine{d1Store: db}, db
}

func readRiskDaily(t *testing.T, db *store.DB, day string) store.MarketRiskDailyRow {
	t.Helper()
	rows, err := db.ListMarketRiskDaily(day, day)
	if err != nil {
		t.Fatalf("list market_risk_daily: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expect exactly one row for %s, got %d", day, len(rows))
	}
	return rows[0]
}

// TestRiskDailyStateChangeOverwrites 状态翻面必须立刻进库（现网 10:51 range → 11:29 bull 的那一步）。
func TestRiskDailyStateChangeOverwrites(t *testing.T) {
	resetRiskDailyGuard()
	t.Cleanup(resetRiskDailyGuard)
	e, db := newRiskDailyEngine(t)
	const day = "20261130"
	up, br := 0.61, 0.14
	e.persistRiskDailyToday(store.MarketRiskDailyRow{
		TradeDate: day, Emotion: "高潮", MarketState: "range", RiskTier: "Yellow",
		MaxPosPct: posPctPtr(0.35), UpRatio: &up, BreakRate: &br, LadderHeight: 5,
	})
	if got := readRiskDaily(t, db, day); got.MarketState != "range" {
		t.Fatalf("first write should land range, got %s", got.MarketState)
	}
	// 同一交易日、同一情绪/风险档，只有状态与仓位档变了 ⇒ 必须覆盖。
	e.persistRiskDailyToday(store.MarketRiskDailyRow{
		TradeDate: day, Emotion: "高潮", MarketState: "bull", RiskTier: "Yellow",
		MaxPosPct: posPctPtr(0.60), UpRatio: &up, BreakRate: &br, LadderHeight: 5,
	})
	got := readRiskDaily(t, db, day)
	if got.MarketState != "bull" || got.MaxPosPct == nil || math.Abs(*got.MaxPosPct-0.60) > 1e-9 {
		t.Fatalf("state flip must overwrite the row, got state=%s maxPos=%v", got.MarketState, got.MaxPosPct)
	}
}

// TestRiskDailyIdenticalSnapshotThrottled 同状态重复上报不许每轮写一行；过窗口后要刷新。
func TestRiskDailyIdenticalSnapshotThrottled(t *testing.T) {
	resetRiskDailyGuard()
	t.Cleanup(resetRiskDailyGuard)
	e, db := newRiskDailyEngine(t)
	const day = "20261130"
	first, second := 0.60, 0.90
	row := func(up float64) store.MarketRiskDailyRow {
		return store.MarketRiskDailyRow{
			TradeDate: day, Emotion: "高潮", MarketState: "bull", RiskTier: "Yellow",
			MaxPosPct: posPctPtr(0.60), UpRatio: &up, LadderHeight: 5,
		}
	}
	e.persistRiskDailyToday(row(first))
	e.persistRiskDailyToday(row(second)) // 同指纹：5 分钟内必须被闸掉
	got := readRiskDaily(t, db, day)
	if got.UpRatio == nil || math.Abs(*got.UpRatio-first) > 1e-9 {
		t.Fatalf("identical snapshot inside the refresh window must be throttled, upRatio=%v (want %v)",
			got.UpRatio, first)
	}
	// 把闸门时间推回窗口之外 ⇒ 同指纹也要回写一次（逐轮读数要跟上）。
	macroDailyGuardMu.Lock()
	macroDailyGuardAt = time.Now().Add(-riskDailyRefreshEvery - time.Minute)
	macroDailyGuardMu.Unlock()
	e.persistRiskDailyToday(row(second))
	got = readRiskDaily(t, db, day)
	if got.UpRatio == nil || math.Abs(*got.UpRatio-second) > 1e-9 {
		t.Fatalf("stale identical snapshot must refresh after riskDailyRefreshEvery, upRatio=%v (want %v)",
			got.UpRatio, second)
	}
}

// TestRiskDailyNewDayWrites 跨日必须写（日键变了，闸门不许把它当成"同一份快照"）。
func TestRiskDailyNewDayWrites(t *testing.T) {
	resetRiskDailyGuard()
	t.Cleanup(resetRiskDailyGuard)
	e, db := newRiskDailyEngine(t)
	up := 0.61
	row := func(day, state string) store.MarketRiskDailyRow {
		return store.MarketRiskDailyRow{
			TradeDate: day, Emotion: "高潮", MarketState: state, RiskTier: "Yellow",
			MaxPosPct: posPctPtr(0.35), UpRatio: &up, LadderHeight: 5,
		}
	}
	e.persistRiskDailyToday(row("20261130", "range"))
	e.persistRiskDailyToday(row("20261201", "range"))
	rows, err := db.ListMarketRiskDaily("20261130", "20261201")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("a new trading day must produce its own row, got %d rows", len(rows))
	}
}
