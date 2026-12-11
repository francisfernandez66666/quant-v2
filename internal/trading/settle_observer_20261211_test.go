// settle_observer_20261211_test.go — §OPS-MATURITY ④ 调度侧对账差异观察者的行为锁（2026-12-11）。
//
// 锁四件事（都是"钱路径的观测腿"性质，写错不会报错、只会静默失效）：
//  1. 注册后 `notifySettleDiffObserver` 必须**真的调到**注册方，且原样带上 uid / day / diff；
//  2. 没注册时是**空操作**（缺省行为＝只告警，与改造前逐字一致）；
//  3. diff 为 nil 时不回调（"没差异"不是"有差异且内容为空"）；
//  4. 观察者 panic **不许**把调用方带走（对账结果已经落库，不能因为停单腿炸了就把
//     "今天对过账"这件事一起抹掉）。
//
// English: behavior locks for the settle-diff observer: registered callback receives the exact
// diff, nil registration is a no-op, nil diff never fires, and a panicking observer is swallowed.
package trading

import (
	"testing"

	"quant-trading-v2/internal/store"
)

// resetSettleObserver 每个用例后把包级槽位清回 nil，避免用例间串味
// （观察者是包级单例，不清会让"未注册"那条用例被上一个用例的注册污染成假绿）。
func resetSettleObserver(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { SetSettleDiffObserver(nil) })
}

// TestSettleObserverReceivesExactDiff 注册后必须原样收到 uid / day / diff 三件。
func TestSettleObserverReceivesExactDiff(t *testing.T) {
	resetSettleObserver(t)
	var gotUID, gotDay string
	var gotDiff *store.SettlementDiff
	calls := 0
	SetSettleDiffObserver(func(uid, day string, diff *store.SettlementDiff) {
		calls++
		gotUID, gotDay, gotDiff = uid, day, diff
	})
	d := &store.SettlementDiff{Day: "2026-12-11", CashDiff: 12.5}
	notifySettleDiffObserver("u_1", "2026-12-11", d)
	if calls != 1 {
		t.Fatalf("观察者应被调用 1 次，实际 %d", calls)
	}
	if gotUID != "u_1" || gotDay != "2026-12-11" || gotDiff != d {
		t.Fatalf("观察者收到的参数不对: uid=%q day=%q diff=%p(want %p)", gotUID, gotDay, gotDiff, d)
	}
}

// TestSettleObserverNoRegistrationIsNoop 未注册时必须是空操作（缺省只告警）。
func TestSettleObserverNoRegistrationIsNoop(t *testing.T) {
	resetSettleObserver(t)
	// 不注册，直接调用：不许 panic、不许有任何副作用。
	notifySettleDiffObserver("u_1", "2026-12-11", &store.SettlementDiff{Day: "2026-12-11"})
}

// TestSettleObserverNilDiffNeverFires nil diff（无差异）不触发回调。
func TestSettleObserverNilDiffNeverFires(t *testing.T) {
	resetSettleObserver(t)
	calls := 0
	SetSettleDiffObserver(func(string, string, *store.SettlementDiff) { calls++ })
	notifySettleDiffObserver("u_1", "2026-12-11", nil)
	if calls != 0 {
		t.Fatalf("nil diff 不该触发观察者，实际 %d 次", calls)
	}
}

// TestSettleObserverPanicSwallowed 观察者 panic 必须被吞掉：对账主流程不能被停单腿带走。
func TestSettleObserverPanicSwallowed(t *testing.T) {
	resetSettleObserver(t)
	SetSettleDiffObserver(func(string, string, *store.SettlementDiff) {
		panic("stop leg blew up")
	})
	// 这里若没被 recover，本用例会直接把测试进程打挂（不是断言失败），正是要锁的形态。
	notifySettleDiffObserver("u_1", "2026-12-11", &store.SettlementDiff{Day: "2026-12-11"})
}

// TestSettleObserverUnregister 传 nil 即注销：注销后不再回调。
func TestSettleObserverUnregister(t *testing.T) {
	resetSettleObserver(t)
	calls := 0
	SetSettleDiffObserver(func(string, string, *store.SettlementDiff) { calls++ })
	SetSettleDiffObserver(nil)
	notifySettleDiffObserver("u_1", "2026-12-11", &store.SettlementDiff{Day: "2026-12-11"})
	if calls != 0 {
		t.Fatalf("注销后不该再回调，实际 %d 次", calls)
	}
}
