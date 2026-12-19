package engine

// t_regime_funds_20261219_test.go — §T-REGIME（2026-12-19）资金帧写市场状态与年龄锁。
//
// 为什么：T 层激活要求 t_macro 带 market_state/market_state_age_sec；上游读
// t_rounds_live.json.funds。此前 publishSignalFunds/publishTFunds 都没写这两个字段，
// 即使热更链读到了也永远缺键。本文件锁：两侧发布都写；缺状态/零时刻写缺键而不是假 0；
// 负年龄钳 0。

import (
	"testing"
	"time"
)

func TestTRegimeFundsFieldsStates(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	e := &Engine{}
	if st, age := e.tRegimeFundsFields(now); st != "" || age != 0 {
		t.Fatalf("空引擎应为空状态/0，得到 %q %v", st, age)
	}
	e.lastTMarketState = "range"
	if st, age := e.tRegimeFundsFields(now); st != "" || age != 0 {
		t.Fatalf("零时刻应为缺键而不是假新鲜，得到 %q %v", st, age)
	}
	e.lastTMarketStateAt = now.Add(-12 * time.Second)
	st, age := e.tRegimeFundsFields(now)
	if st != "range" || age < 11.9 || age > 12.1 {
		t.Fatalf("应为 range/12s，得到 %q %v", st, age)
	}
	// 时钟回拨/未来时刻钳 0
	e.lastTMarketStateAt = now.Add(30 * time.Second)
	if _, age := e.tRegimeFundsFields(now); age != 0 {
		t.Fatalf("未来时刻应钳 0，得到 %v", age)
	}
}

func TestPublishSignalFundsWritesMarketState(t *testing.T) {
	f := newFundsFix(t)
	f.e.lastTMarketState = "range"
	f.e.lastTMarketStateAt = f.now.Add(-12 * time.Second)
	f.e.publishSignalFunds(f.uid, nil)
	snap := f.e.tLiveFor(f.uid).fundsSnapshot()
	if snap == nil {
		t.Fatal("publishSignalFunds 未写资金帧")
	}
	if snap.MarketState != "range" {
		t.Fatalf("market_state 未写入: %q", snap.MarketState)
	}
	if snap.MarketStateAgeSec < 11.5 || snap.MarketStateAgeSec > 12.5 {
		t.Fatalf("market_state_age_sec 应为 ~12，得到 %v", snap.MarketStateAgeSec)
	}
}

func TestPublishTFundsHeartbeatWritesMarketState(t *testing.T) {
	f := newFundsFix(t)
	f.e.lastTMarketState = "bull"
	f.e.lastTMarketStateAt = f.now.Add(-5 * time.Second)
	f.e.publishTFundsHeartbeat(f.uid)
	snap := f.e.tLiveFor(f.uid).fundsSnapshot()
	if snap == nil {
		t.Fatal("publishTFundsHeartbeat 未写资金帧")
	}
	if snap.MarketState != "bull" {
		t.Fatalf("心跳未写 market_state: %q", snap.MarketState)
	}
	if snap.MarketStateAgeSec <= 0 || snap.MarketStateAgeSec > 60 {
		t.Fatalf("心跳未写合理 market_state_age_sec: %v", snap.MarketStateAgeSec)
	}
}

func TestPublishSignalFundsOmitsMissingMarketState(t *testing.T) {
	f := newFundsFix(t)
	f.e.publishSignalFunds(f.uid, nil)
	snap := f.e.tLiveFor(f.uid).fundsSnapshot()
	if snap == nil {
		t.Fatal("publishSignalFunds 未写资金帧")
	}
	if snap.MarketState != "" || snap.MarketStateAgeSec != 0 {
		t.Fatalf("缺状态时应保留缺键口径，得到 %q %v", snap.MarketState, snap.MarketStateAgeSec)
	}
}
