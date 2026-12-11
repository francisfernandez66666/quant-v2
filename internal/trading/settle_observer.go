// settle_observer.go — §OPS-MATURITY ④ 调度侧对账差异的**唯一观察者入口**（2026-12-11）。
//
// 为什么需要这一层（方案 §5.3.2「联动点一处，别铺开」）：
// 对账有两条腿——① 手工/HTTP 的 `POST /api/qmt/settle`（server 里自己拿到 diff 与结论）；
// ② 引擎每轮 `MaybeSettleDay` 到点自动对一次（15:30 之后，`Settle.Enabled` 才跑）。
// 若两条腿各自写一遍"差异→停单"，判据必然漂（一处改了阈值另一处没改，读面就说不清谁停的）。
//
// 停单动作本身（读账号配置 / 落盘 Halted / 撤在途 / 回写 auto_halted / 发告警）住在
// `internal/server`，而调度腿在 `internal/trading`，两者不能互相 import（server → trading 是单向的）。
// 所以这里只放一枚**包级回调**：server 在装配期用 `SetSettleDiffObserver` 注册唯一实现，
// `MaybeSettleDay` 真验证成功后把同一份 diff 交给它。手工那条腿不需要经过这里（它自己带结果回显）。
//
// 三条纪律（违反其一都是钱路径事故）：
//  1. **默认无观察者**：没人注册时本函数是空操作，对账行为与改造前逐字一致（缺省只告警）；
//  2. **回调不许拖垮对账**：观察者是"观测腿"，panic 必须被吞掉——对账本身的结果早已落库，
//     不能因为停单腿炸了就把"今天对过账"这件事一起抹掉（§OBS-GUARD：观测腿没有停机权限）；
//  3. **只传 diff，不传控制器**：观察者要做什么由注册方决定，本包不提供任何"顺手停单"的能力。
//
// English: a single package-level observer so the scheduled settle leg and the manual HTTP leg
// share ONE "diff → kill-switch" implementation (which lives in internal/server). No observer
// registered ⇒ no-op; a panicking observer is swallowed because read-only/observability legs must
// never be able to fail the reconciliation itself.
package trading

import (
	"sync"

	"quant-trading-v2/internal/store"
)

// settleDiffObserver 调度侧对账差异的唯一回调（nil＝未注册，行为与改造前一致）。
// 用读写锁而不是 atomic.Pointer：注册发生在装配期一次，读取发生在对账腿上，锁开销可忽略，
// 而普通函数值放进 atomic.Pointer 需要泛型包装，读起来比锁更绕。
var (
	settleDiffObserverMu sync.RWMutex
	settleDiffObserver   func(userID, day string, diff *store.SettlementDiff)
)

// SetSettleDiffObserver 注册对账差异观察者（装配期调用一次；传 nil 即注销）。
//
// 只接受"读 diff 做事"的回调：本函数不校验回调内容，但注册方必须保证它**不会**在
// `SettleDiffAutoHalt` 未显式开启时停单——缺省只告警这条语义在 server 侧实现，不在本包。
func SetSettleDiffObserver(fn func(userID, day string, diff *store.SettlementDiff)) {
	settleDiffObserverMu.Lock()
	settleDiffObserver = fn
	settleDiffObserverMu.Unlock()
}

// notifySettleDiffObserver 把一份对账差异交给已注册的观察者；没有观察者或 diff 为空即返回。
//
// 刻意吞掉 panic：观察者（停单腿）出错只能让自己那一步失败，绝不允许把"本轮对账已验证成功"
// 这个已经落库的事实一起带走——那会让 lastSettleDay 不推进，同一天被反复重投。
func notifySettleDiffObserver(userID, day string, diff *store.SettlementDiff) {
	if diff == nil {
		return
	}
	settleDiffObserverMu.RLock()
	fn := settleDiffObserver
	settleDiffObserverMu.RUnlock()
	if fn == nil {
		return
	}
	defer func() {
		// 观测腿兜底：recover 后什么都不做（不打日志也不重试），日志由观察者自己打。
		_ = recover()
	}()
	fn(userID, day, diff)
}
