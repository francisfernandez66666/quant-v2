// signal_gone_20261105_test.go — §SIGNAL-GONE（2026-11-05）历史用例集（§SIGNAL-WATCH 2026-12-16 换真源后改造）。
//
// 数据源已从 signal_decisions 换成 signal_live（引擎每轮写、SweepOrders 读一次）：
// 活性=本轮算出来的信号键，而不是"走到定权链"的决策快照。用例沿用原主题，
// 时刻走 ctrl.SetNow + bjAt（北京时固定日），不读真实钟。
package trading

import (
	"testing"
	"time"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/store"
)

// TestSignalGoneOffIsByteIdentical 开关关着＝今天的行为：老挂单一笔都不因"消失"被撤。
func TestSignalGoneOffIsByteIdentical(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 0, 0)
	swSeedOrder(t, db, "u_sw", "GW-OFF", swBuyKey("600000", "n_shape"), "600000.SH", SideBuy, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_sw", now.Add(-time.Minute), SignalLiveChainKey, swBuyKey("600000", "n_shape"))

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if exec.cancelCalls != 0 || res.Cancelled != 0 {
		t.Fatalf("开关关着不应撤任何单, calls=%d res=%+v", exec.cancelCalls, res)
	}
	if res.SignalGoneCancelled != 0 || res.SignalGoneIdle || res.SignalGoneUnknown != 0 {
		t.Fatalf("开关关着信号读数必须静默为零: %+v", res)
	}
	if got := swOrderRow(t, db, "u_sw", "GW-OFF").Status; got != "已报" {
		t.Fatalf("状态应保持已报, got %s", got)
	}
}

// TestSignalGoneCancelsStaleSignal 信号最后一次算出是 10 分钟前（宽限 300s），
// 且**别的票/心跳此刻还新鲜**（链活着）⇒ 撤单，来源记 signal_gone。
func TestSignalGoneCancelsStaleSignal(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 0)
	swSeedOrder(t, db, "u_sw", "GW-GONE", swBuyKey("600000", "n_shape"), "600000.SH", SideBuy, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_sw", now.Add(-10*time.Minute), swBuyKey("600000", "n_shape"))
	swSeedLive(t, db, "u_sw", now.Add(-time.Minute), SignalLiveChainKey, swBuyKey("600519", "龙头"))

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if exec.cancelCalls != 1 || res.Cancelled != 1 || res.SignalGoneCancelled != 1 {
		t.Fatalf("应因信号消失撤 1 笔, calls=%d res=%+v", exec.cancelCalls, res)
	}
	row := swOrderRow(t, db, "u_sw", "GW-GONE")
	if row.Status != "撤单中" {
		t.Fatalf("请求已发出应置撤单中, got %s", row.Status)
	}
	if row.CancelSource != SweepSourceSignalGone {
		t.Fatalf("撤单来源必须记 signal_gone（与超时撤单区分）, got %q", row.CancelSource)
	}
	acts := ctrl.SweepActions()
	if len(acts) != 1 || acts[0].Kind != SweepActionRequested || acts[0].Source != SweepSourceSignalGone {
		t.Fatalf("动作快照应一条 requested/signal_gone, got %+v", acts)
	}
}

// TestSignalGoneKeepsFreshSignal 信号还在被算出来＝不撤（防把好单撤掉的正锁）。
func TestSignalGoneKeepsFreshSignal(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 0)
	swSeedOrder(t, db, "u_sw", "GW-FRESH", swBuyKey("600000", "n_shape"), "600000.SH", SideBuy, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_sw", now.Add(-time.Minute), SignalLiveChainKey)
	swSeedLive(t, db, "u_sw", now.Add(-60*time.Second), swBuyKey("600000", "n_shape"))

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if exec.cancelCalls != 0 || res.Cancelled != 0 {
		t.Fatalf("信号仍在被算出时不许撤, calls=%d res=%+v", exec.cancelCalls, res)
	}
	if swOrderRow(t, db, "u_sw", "GW-FRESH").Status != "已报" {
		t.Fatal("新鲜信号的挂单必须保持已报")
	}
}

// TestSignalGoneIdleWhenPipelineDead 心跳自己停了（30 分钟前，超宽限）⇒ 链停摆，一条都不撤。
func TestSignalGoneIdleWhenPipelineDead(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 0)
	swSeedOrder(t, db, "u_sw", "GW-DEAD", swBuyKey("600000", "n_shape"), "600000.SH", SideBuy, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_sw", now.Add(-30*time.Minute), SignalLiveChainKey, swBuyKey("600000", "n_shape"))

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if !res.SignalGoneIdle {
		t.Fatal("打分链停摆必须报 Idle（否则运维会把'没撤单'读成'没有消失的信号'）")
	}
	if exec.cancelCalls != 0 || res.Cancelled != 0 {
		t.Fatalf("链停摆时一条都不许撤, calls=%d res=%+v", exec.cancelCalls, res)
	}
}

// TestSignalGoneNoDecisionsToday 今日零活性行＝没有读数，不是"信号全消失"。
func TestSignalGoneNoDecisionsToday(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 0)
	swSeedOrder(t, db, "u_sw", "GW-NOROW", swBuyKey("600000", "n_shape"), "600000.SH", SideBuy, now.Add(-5*time.Minute))

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if !res.SignalGoneIdle || exec.cancelCalls != 0 {
		t.Fatalf("今日零活性行必须 Idle 且不撤, idle=%v calls=%d", res.SignalGoneIdle, exec.cancelCalls)
	}
}

// TestSignalGoneUnknownKey 认不出信号键就不许动手：T 腿/手动单不在射程（不记 Unknown），
// 昨日键认不出 → Unknown。
func TestSignalGoneUnknownKey(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 0)
	swSeedLive(t, db, "u_sw", now.Add(-time.Minute), SignalLiveChainKey)
	for _, o := range []struct{ id, sig, code string }{
		{"GW-T", "t0:600000:buy_first:" + swDay + ":1", "600000.SH"},
		{"GW-M", "ext:123456", "600000.SH"},
		{"GW-OLDDAY", "buy:600000:n_shape:20261027", "600000.SH"},
	} {
		swSeedOrder(t, db, "u_sw", o.id, o.sig, o.code, SideBuy, now.Add(-5*time.Minute))
	}

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if exec.cancelCalls != 0 || res.Cancelled != 0 {
		t.Fatalf("认不出的键一律不许撤, calls=%d res=%+v", exec.cancelCalls, res)
	}
	if res.SignalGoneUnknown != 1 {
		t.Fatalf("只有跨日键计 1 次 Unknown（T 腿/手动单不是它的射程）, got %d", res.SignalGoneUnknown)
	}
	for _, id := range []string{"GW-T", "GW-M", "GW-OLDDAY"} {
		if got := swOrderRow(t, db, "u_sw", id).Status; got != "已报" {
			t.Fatalf("%s 必须保持已报, got %s", id, got)
		}
	}
}

// TestSignalGoneNeverCancelsSells 卖出方向永不被这条腿撤（键空间方向与委托方向不符 ⇒ 不知道）。
func TestSignalGoneNeverCancelsSells(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 60)
	swSeedLive(t, db, "u_sw", now.Add(-time.Minute), SignalLiveChainKey)
	swSeedLive(t, db, "u_sw", now.Add(-3*time.Hour), swBuyKey("600000", "n_shape"))
	swSeedOrder(t, db, "u_sw", "GW-SELL", swBuyKey("600000", "n_shape"), "600000.SH", SideSell, now.Add(-5*time.Minute))

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if exec.cancelCalls != 0 || res.Cancelled != 0 || res.SignalGoneUnknown != 0 {
		t.Fatalf("卖单既不撤也不计买侧 Unknown, calls=%d res=%+v", exec.cancelCalls, res)
	}
	if res.SellSignalGoneUnknown != 1 {
		t.Fatalf("卖单挂买键应记卖侧 Unknown, got %d", res.SellSignalGoneUnknown)
	}
}

// TestSignalGoneRespectsNoCancelWindow 禁撤窗口内：判定成立也不发请求，动作快照记下 window。
func TestSignalGoneRespectsNoCancelWindow(t *testing.T) {
	db := testDB(t)
	cfg := config.DefaultQMTConfig()
	cfg.Enabled = true
	cfg.CancelStaleSec = 3600
	cfg.CloseSweepAt = -1
	cfg.SignalGoneCancelSec = 300
	exec := &countingExec{}
	now := bjAt(9, 25) // 集合竞价窗口：交易所不接受撤单
	ctrl := newPinnedController(exec, db, "u_sg4", cfg, nil)
	ctrl.SetNow(func() time.Time { return now })
	swSeedOrder(t, db, "u_sg4", "GW-WIN", swBuyKey("600000", "n_shape"), "600000.SH", SideBuy, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_sg4", now.Add(-30*time.Second), SignalLiveChainKey)
	swSeedLive(t, db, "u_sg4", now.Add(-3*time.Hour), swBuyKey("600000", "n_shape"))

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if exec.cancelCalls != 0 {
		t.Fatalf("禁撤窗口内一个请求都不许发, got %d", exec.cancelCalls)
	}
	if res.WindowSkipped != 1 || res.Cancelled != 0 {
		t.Fatalf("应记 1 笔窗口跳过, res=%+v", res)
	}
	if swOrderRow(t, db, "u_sg4", "GW-WIN").Status != "已报" {
		t.Fatal("窗口内挂单必须保持已报")
	}
	acts := ctrl.SweepActions()
	if len(acts) != 1 || acts[0].Kind != SweepActionWindow {
		t.Fatalf("动作快照应一条 window（要撤但没撤）, got %+v", acts)
	}
}

// TestSignalGoneMissingRowIsUnknown 键形状认得出，但当日活性表里没有这一行 ⇒ Unknown 而非撤单。
// 锁的是"缺失 ≠ 为零"：零值时刻会让"比宽限"恒真，从没被算过的信号全被判消失。
func TestSignalGoneMissingRowIsUnknown(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 0)
	swSeedOrder(t, db, "u_sw", "GW-NOROW2", swBuyKey("600999", "n_shape"), "600999.SH", SideBuy, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_sw", now.Add(-30*time.Second), SignalLiveChainKey) // 链活着，但没有 600999 的键

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if res.SignalGoneIdle {
		t.Fatalf("链是活的，不该报 Idle: %+v", res)
	}
	if exec.cancelCalls != 0 || res.Cancelled != 0 || res.SignalGoneUnknown != 1 {
		t.Fatalf("缺行应记 Unknown 且不撤, calls=%d res=%+v", exec.cancelCalls, res)
	}
	if got := swOrderRow(t, db, "u_sw", "GW-NOROW2").Status; got != "已报" {
		t.Fatalf("状态必须保持已报, got %s", got)
	}
}

// TestSignalGonePaperChannelIgnored signal_decisions 不再是活性真源：
// 即便那张表里有一行"刚刚"的实时决策快照，没有 signal_live 心跳时整条腿仍判 Idle、不撤。
func TestSignalGonePaperChannelIgnored(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 0)
	swSeedOrder(t, db, "u_sw", "GW-PAPER", swBuyKey("600000", "n_shape"), "600000.SH", SideBuy, now.Add(-5*time.Minute))
	if err := db.UpsertSignalDecision(store.SignalDecision{
		UserID: "u_sw", Day: swDay, Channel: "live", Code: "600000", Strategy: "n_shape",
		At: now.Add(-10 * time.Second).Format(time.RFC3339), Stage: "evaluated", Qty: 100,
	}); err != nil {
		t.Fatalf("seed old decision: %v", err)
	}

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if !res.SignalGoneIdle || exec.cancelCalls != 0 {
		t.Fatalf("旧表 signal_decisions 不得充当活性真源（无心跳应 Idle）, idle=%v calls=%d res=%+v",
			res.SignalGoneIdle, exec.cancelCalls, res)
	}
}
