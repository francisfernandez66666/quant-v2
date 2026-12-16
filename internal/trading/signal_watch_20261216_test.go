// signal_watch_20261216_test.go — §SIGNAL-WATCH（2026-12-16）控制器行为锁。
//
// 语义尺子（方案 §1）：活性=信号键本轮被算出；消失=超过宽限未刷新且整链不空闲（弱证据→要宽限）；
// 反转=同票出现对立方向活跃读数（强证据→不要宽限）；不知道（键不认/缺行/查库失败/链停摆）→ 一律不撤。
// 不动钱的方向永远优先锁：关态零查询、缺键不撤、卖单不因多头信号撤、m8 无写入方永不撤、禁撤窗口不发请求。
package trading

import (
	"bytes"
	"database/sql"
	"log"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/store"
)

// swDay 与 bjAt(10,30) 固定的北京日一致（2026-10-28，周三，交易日）。
const swDay = "20261028"

func swBuyKey(code, strategy string) string {
	return "buy:" + code + ":" + strategy + ":" + swDay
}

func swSellKey(code, class string) string {
	return "sell:" + code + ":" + class + ":" + swDay
}

// swSeedLive 批量落当日活性行（同一个 at 时刻）。
func swSeedLive(t *testing.T, db *store.DB, uid string, at time.Time, keys ...string) {
	t.Helper()
	rows := make([]store.SignalLive, 0, len(keys))
	for _, k := range keys {
		rows = append(rows, store.SignalLive{Key: k, At: at.Format(time.RFC3339)})
	}
	if err := db.TouchSignalLive(uid, swDay, rows); err != nil {
		t.Fatalf("seed signal_live %v: %v", keys, err)
	}
}

// swSeedOrder 落一笔已报挂单。
func swSeedOrder(t *testing.T, db *store.DB, uid, orderID, signalID, code, side string, createdAt time.Time) {
	t.Helper()
	if _, err := db.UpsertRealOrder(store.RealOrder{
		OrderID: orderID, SignalID: signalID, Code: code, Side: side,
		Status: "已报", Price: 10, Qty: 100,
		CreatedAt: createdAt.Format(time.RFC3339), UserID: uid,
	}); err != nil {
		t.Fatalf("seed order %s: %v", orderID, err)
	}
}

// swOrderRow 读回委托行（必须走全字段读取面，cancel_source/reason 才完整）。
func swOrderRow(t *testing.T, db *store.DB, uid, orderID string) store.RealOrder {
	t.Helper()
	orders, err := db.RealOrdersForUser(uid)
	if err != nil {
		t.Fatalf("读委托失败: %v", err)
	}
	for _, o := range orders {
		if o.OrderID == orderID {
			return o
		}
	}
	t.Fatalf("找不到委托 %s", orderID)
	return store.RealOrder{}
}

// swFixture 组装一个只开着信号活性监测（不跑超时撤单/收盘清单）的控制器，钉在 10:30。
func swFixture(t *testing.T, buyGrace, sellGrace int) (*Controller, *store.DB, *countingExec, time.Time) {
	t.Helper()
	db := testDB(t)
	cfg := config.DefaultQMTConfig()
	cfg.Enabled = true
	cfg.CancelStaleSec = 3600
	cfg.CloseSweepAt = -1
	cfg.SignalGoneCancelSec = buyGrace
	cfg.SellSignalGoneCancelSec = sellGrace
	exec := &countingExec{}
	ctrl := newPinnedController(exec, db, "u_sw", cfg, nil)
	now := bjAt(10, 30)
	ctrl.SetNow(func() time.Time { return now })
	return ctrl, db, exec, now
}

// TestSignalWatchOffIsByteIdentical 两把开关都关 ⇒ 不发撤单请求，也**一次库都不查**。
// 证明方式：先把 signal_live 表 DROP 掉，若关态误查就会失败并打出 §SIGNAL-WATCH 读库失败日志。
func TestSignalWatchOffIsByteIdentical(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "off.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	cfg := config.DefaultQMTConfig()
	cfg.Enabled = true
	cfg.CancelStaleSec = 3600
	cfg.CloseSweepAt = -1 // 两把信号宽限保持缺省 0
	exec := &countingExec{}
	now := bjAt(10, 30)
	ctrl := newPinnedController(exec, db, "u_off", cfg, nil)
	ctrl.SetNow(func() time.Time { return now })
	swSeedOrder(t, db, "u_off", "GW-OFF", swBuyKey("600000", "n_shape"), "600000.SH", SideBuy, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_off", now.Add(-time.Minute), SignalLiveChainKey, swBuyKey("600000", "n_shape"))

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	if _, err := raw.Exec("DROP TABLE signal_live"); err != nil {
		raw.Close()
		t.Fatalf("drop signal_live: %v", err)
	}
	raw.Close()

	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	res := ctrl.SweepOrders(now)
	log.SetOutput(oldOut)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if exec.cancelCalls != 0 || res.Cancelled != 0 {
		t.Fatalf("开关关着不应撤任何单, calls=%d res=%+v", exec.cancelCalls, res)
	}
	if res.SignalGoneCancelled != 0 || res.SellSignalGoneCancelled != 0 ||
		res.SignalReversedCancelled != 0 || res.SignalGoneUnknown != 0 ||
		res.SellSignalGoneUnknown != 0 || res.SignalGoneIdle {
		t.Fatalf("开关关着所有信号读数必须静默为零: %+v", res)
	}
	if strings.Contains(buf.String(), "§SIGNAL-WATCH") {
		t.Fatalf("关态误查了活性表（表已删会打失败日志）:\n%s", buf.String())
	}
	if got := swOrderRow(t, db, "u_off", "GW-OFF").Status; got != "已报" {
		t.Fatalf("状态应保持已报, got %s", got)
	}
}

func TestSignalWatchBuyGoneCancels(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 120, 0)
	swSeedOrder(t, db, "u_sw", "GW-BG", swBuyKey("600000", "n_shape"), "600000.SH", SideBuy, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_sw", now.Add(-time.Minute), SignalLiveChainKey)
	swSeedLive(t, db, "u_sw", now.Add(-200*time.Second), swBuyKey("600000", "n_shape"))

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if exec.cancelCalls != 1 || res.Cancelled != 1 || res.SignalGoneCancelled != 1 || res.SellSignalGoneCancelled != 0 {
		t.Fatalf("应按买侧信号消失撤 1 笔, calls=%d res=%+v", exec.cancelCalls, res)
	}
	if res.SignalReversedCancelled != 0 || res.SignalGoneIdle {
		t.Fatalf("不应有反转/空闲读数: %+v", res)
	}
	row := swOrderRow(t, db, "u_sw", "GW-BG")
	if row.Status != "撤单中" || row.CancelSource != SweepSourceSignalGone {
		t.Fatalf("状态/来源不符: status=%s source=%q", row.Status, row.CancelSource)
	}
	acts := ctrl.SweepActions()
	if len(acts) != 1 || acts[0].Kind != SweepActionRequested || acts[0].Source != SweepSourceSignalGone {
		t.Fatalf("动作快照应一条 requested/signal_gone, got %+v", acts)
	}
}

func TestSignalWatchBuyFreshKeeps(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 0)
	swSeedOrder(t, db, "u_sw", "GW-BF", swBuyKey("600000", "n_shape"), "600000.SH", SideBuy, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_sw", now.Add(-time.Minute), SignalLiveChainKey)
	swSeedLive(t, db, "u_sw", now.Add(-10*time.Second), swBuyKey("600000", "n_shape"))

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if exec.cancelCalls != 0 || res.Cancelled != 0 || res.SignalGoneUnknown != 0 {
		t.Fatalf("新鲜买键不许撤也不计 Unknown, calls=%d res=%+v", exec.cancelCalls, res)
	}
	if got := swOrderRow(t, db, "u_sw", "GW-BF").Status; got != "已报" {
		t.Fatalf("状态应保持已报, got %s", got)
	}
}

func TestSignalWatchBuyReversedCancels(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 0)
	swSeedOrder(t, db, "u_sw", "GW-BR", swBuyKey("600000", "n_shape"), "600000.SH", SideBuy, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_sw", now.Add(-time.Minute), SignalLiveChainKey)
	swSeedLive(t, db, "u_sw", now.Add(-10*time.Second), swBuyKey("600000", "n_shape"), SignalLiveBearKey("600000"))

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if exec.cancelCalls != 1 || res.Cancelled != 1 || res.SignalReversedCancelled != 1 || res.SignalGoneCancelled != 0 {
		t.Fatalf("应按买侧信号反转撤 1 笔, calls=%d res=%+v", exec.cancelCalls, res)
	}
	row := swOrderRow(t, db, "u_sw", "GW-BR")
	if row.Status != "撤单中" || row.CancelSource != SweepSourceSignalReversed {
		t.Fatalf("状态/来源不符: status=%s source=%q", row.Status, row.CancelSource)
	}
	acts := ctrl.SweepActions()
	if len(acts) != 1 || acts[0].Kind != SweepActionRequested || acts[0].Source != SweepSourceSignalReversed {
		t.Fatalf("动作快照应一条 requested/signal_reversed, got %+v", acts)
	}
}

func TestSignalWatchBearIsPerCode(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 0)
	swSeedOrder(t, db, "u_sw", "GW-BC", swBuyKey("600000", "n_shape"), "600000.SH", SideBuy, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_sw", now.Add(-time.Minute), SignalLiveChainKey)
	swSeedLive(t, db, "u_sw", now.Add(-10*time.Second), swBuyKey("600000", "n_shape"), SignalLiveBearKey("600519"))

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if exec.cancelCalls != 0 || res.Cancelled != 0 || res.SignalReversedCancelled != 0 {
		t.Fatalf("反向读数在别的票不得撤本票, calls=%d res=%+v", exec.cancelCalls, res)
	}
	if got := swOrderRow(t, db, "u_sw", "GW-BC").Status; got != "已报" {
		t.Fatalf("状态应保持已报, got %s", got)
	}
}

func TestSignalWatchReversedBeatsGone(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 0)
	swSeedOrder(t, db, "u_sw", "GW-PRI", swBuyKey("600000", "n_shape"), "600000.SH", SideBuy, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_sw", now.Add(-time.Minute), SignalLiveChainKey)
	swSeedLive(t, db, "u_sw", now.Add(-500*time.Second), swBuyKey("600000", "n_shape"))
	swSeedLive(t, db, "u_sw", now.Add(-10*time.Second), SignalLiveBearKey("600000"))

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if exec.cancelCalls != 1 || res.SignalReversedCancelled != 1 || res.SignalGoneCancelled != 0 {
		t.Fatalf("反转必须赢过消失, calls=%d res=%+v", exec.cancelCalls, res)
	}
	if got := swOrderRow(t, db, "u_sw", "GW-PRI").CancelSource; got != SweepSourceSignalReversed {
		t.Fatalf("来源必须是 signal_reversed, got %q", got)
	}
}

func TestSignalWatchSellGoneCancels(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 0, 60)
	swSeedOrder(t, db, "u_sw", "GW-SG", swSellKey("600000", "止损"), "600000.SH", SideSell, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_sw", now.Add(-10*time.Second), SignalLiveChainKey)
	swSeedLive(t, db, "u_sw", now.Add(-200*time.Second), swSellKey("600000", "止损"))

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if exec.cancelCalls != 1 || res.Cancelled != 1 || res.SignalGoneCancelled != 1 || res.SellSignalGoneCancelled != 1 {
		t.Fatalf("卖侧开关开着应因卖出判据消失撤 1 笔, calls=%d res=%+v", exec.cancelCalls, res)
	}
	row := swOrderRow(t, db, "u_sw", "GW-SG")
	if row.Status != "撤单中" || row.CancelSource != SweepSourceSignalGone {
		t.Fatalf("状态/来源不符: status=%s source=%q", row.Status, row.CancelSource)
	}
	if !strings.Contains(row.CancelReason, "卖出判据") {
		t.Fatalf("卖侧理由文本应点名卖出判据, got %q", row.CancelReason)
	}
}

func TestSignalWatchSellScopeOffLeavesSellOrders(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 0)
	swSeedOrder(t, db, "u_sw", "GW-SOFF", swSellKey("600000", "止损"), "600000.SH", SideSell, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_sw", now.Add(-10*time.Second), SignalLiveChainKey)
	swSeedLive(t, db, "u_sw", now.Add(-500*time.Second), swSellKey("600000", "止损"))

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if exec.cancelCalls != 0 || res.Cancelled != 0 {
		t.Fatalf("卖侧开关关着（买侧开着）不得撤卖单, calls=%d res=%+v", exec.cancelCalls, res)
	}
	if res.SellSignalGoneUnknown != 0 || res.SignalGoneUnknown != 0 {
		t.Fatalf("关着的卖侧不是 Unknown（不在射程）, res=%+v", res)
	}
	if got := swOrderRow(t, db, "u_sw", "GW-SOFF").Status; got != "已报" {
		t.Fatalf("状态应保持已报, got %s", got)
	}
}

func TestSignalWatchBuyScopeOffWithSellOnlyLeavesBuys(t *testing.T) {
	// 只开卖侧时 buyGrace=0：买单必须完全不在射程，绝不能被"0 秒宽限"判成消失。
	ctrl, db, exec, now := swFixture(t, 0, 60)
	swSeedOrder(t, db, "u_sw", "GW-BOFF", swBuyKey("600000", "n_shape"), "600000.SH", SideBuy, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_sw", now.Add(-10*time.Second), SignalLiveChainKey)
	swSeedLive(t, db, "u_sw", now.Add(-500*time.Second), swBuyKey("600000", "n_shape"))

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if exec.cancelCalls != 0 || res.Cancelled != 0 {
		t.Fatalf("买侧开关关着（卖侧开着）不得撤买单, calls=%d res=%+v", exec.cancelCalls, res)
	}
	if res.SignalGoneCancelled != 0 || res.SignalGoneUnknown != 0 || res.SignalReversedCancelled != 0 {
		t.Fatalf("关着的买侧不在射程（不得计 Unknown/撤单）, res=%+v", res)
	}
	if got := swOrderRow(t, db, "u_sw", "GW-BOFF").Status; got != "已报" {
		t.Fatalf("状态应保持已报, got %s", got)
	}
}

func TestSignalWatchNeverCancelsM8(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 60)
	swSeedOrder(t, db, "u_sw", "GW-M8", swSellKey("600000", "m8"), "600000.SH", SideSell, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_sw", now.Add(-10*time.Second), SignalLiveChainKey)
	// m8 没有任何写入方 ⇒ 表里查不到 ⇒ Unknown ⇒ 不撤（这是数据结构的自然结论，不是读取侧特例）。
	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if exec.cancelCalls != 0 || res.Cancelled != 0 {
		t.Fatalf("m8 清仓单永不因信号撤, calls=%d res=%+v", exec.cancelCalls, res)
	}
	if res.SellSignalGoneUnknown != 1 {
		t.Fatalf("m8 无写入方应落 Unknown, got %d", res.SellSignalGoneUnknown)
	}
	if got := swOrderRow(t, db, "u_sw", "GW-M8").Status; got != "已报" {
		t.Fatalf("状态应保持已报, got %s", got)
	}
}

func TestSignalWatchNeverCancelsTAndManual(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 60)
	swSeedOrder(t, db, "u_sw", "GW-TLEG", "t0:600000:buy_first:"+swDay+":1", "600000.SH", SideBuy, now.Add(-5*time.Minute))
	swSeedOrder(t, db, "u_sw", "GW-EXT", "ext:123456", "600001.SH", SideBuy, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_sw", now.Add(-10*time.Second), SignalLiveChainKey)

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if exec.cancelCalls != 0 || res.Cancelled != 0 {
		t.Fatalf("T 腿/手动单不在射程：不撤, calls=%d res=%+v", exec.cancelCalls, res)
	}
	if res.SignalGoneUnknown != 0 || res.SellSignalGoneUnknown != 0 {
		t.Fatalf("T 腿/手动单不是 Unknown（不是它的射程）, res=%+v", res)
	}
	for _, id := range []string{"GW-TLEG", "GW-EXT"} {
		if got := swOrderRow(t, db, "u_sw", id).Status; got != "已报" {
			t.Fatalf("%s 状态应保持已报, got %s", id, got)
		}
	}
}

func TestSignalWatchKeySideMismatchIsUnknown(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 60)
	swSeedOrder(t, db, "u_sw", "GW-MM-BUY", swSellKey("600000", "止损"), "600000.SH", SideBuy, now.Add(-5*time.Minute))
	swSeedOrder(t, db, "u_sw", "GW-MM-SELL", swBuyKey("600001", "n_shape"), "600001.SH", SideSell, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_sw", now.Add(-10*time.Second), SignalLiveChainKey)
	// 键本身很老（若不校验方向会被当成"信号消失"撤掉）；方向必须与键空间一致。
	swSeedLive(t, db, "u_sw", now.Add(-500*time.Second),
		swSellKey("600000", "止损"), swBuyKey("600001", "n_shape"))

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if exec.cancelCalls != 0 || res.Cancelled != 0 {
		t.Fatalf("键空间方向与委托方向不符 ⇒ 不知道 ⇒ 不撤, calls=%d res=%+v", exec.cancelCalls, res)
	}
	if res.SignalGoneUnknown != 1 || res.SellSignalGoneUnknown != 1 {
		t.Fatalf("方向不符应各记一次 Unknown, got buy=%d sell=%d", res.SignalGoneUnknown, res.SellSignalGoneUnknown)
	}
	for _, id := range []string{"GW-MM-BUY", "GW-MM-SELL"} {
		if got := swOrderRow(t, db, "u_sw", id).Status; got != "已报" {
			t.Fatalf("%s 状态应保持已报, got %s", id, got)
		}
	}
}

func TestSignalWatchHeartbeatKeepsChainAlive(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 0)
	swSeedOrder(t, db, "u_sw", "GW-HB", swBuyKey("600000", "n_shape"), "600000.SH", SideBuy, now.Add(-5*time.Minute))
	// 只有心跳、没有任何信号行 ⇒ 链活着（不 Idle），但买键查不到 ⇒ Unknown ⇒ 不撤。
	swSeedLive(t, db, "u_sw", now.Add(-10*time.Second), SignalLiveChainKey)

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if res.SignalGoneIdle {
		t.Fatalf("有心跳就不是 Idle: %+v", res)
	}
	if exec.cancelCalls != 0 || res.Cancelled != 0 || res.SignalGoneUnknown != 1 {
		t.Fatalf("缺键必须 Unknown 且不撤, calls=%d res=%+v", exec.cancelCalls, res)
	}
}

func TestSignalWatchNoHeartbeatIsIdle(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 0)
	swSeedOrder(t, db, "u_sw", "GW-NOHB", swBuyKey("600000", "n_shape"), "600000.SH", SideBuy, now.Add(-5*time.Minute))

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if !res.SignalGoneIdle || exec.cancelCalls != 0 || res.Cancelled != 0 {
		t.Fatalf("今日零行必须 Idle 且不撤, idle=%v calls=%d res=%+v", res.SignalGoneIdle, exec.cancelCalls, res)
	}
	if res.SignalGoneUnknown != 0 {
		t.Fatalf("Idle 时不计逐单 Unknown, got %d", res.SignalGoneUnknown)
	}
}

func TestSignalWatchStalledChainIsIdle(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 60, 0)
	swSeedOrder(t, db, "u_sw", "GW-STALL", swBuyKey("600000", "n_shape"), "600000.SH", SideBuy, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_sw", now.Add(-200*time.Second), SignalLiveChainKey, swBuyKey("600000", "n_shape"))

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if !res.SignalGoneIdle || exec.cancelCalls != 0 || res.Cancelled != 0 {
		t.Fatalf("心跳 200s 前超过宽限 60s 必须 Idle 且一条不撤, idle=%v calls=%d res=%+v", res.SignalGoneIdle, exec.cancelCalls, res)
	}
}

func TestSignalWatchIdleUsesMaxGrace(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 30)
	swSeedOrder(t, db, "u_sw", "GW-MAXG", swSellKey("600000", "止损"), "600000.SH", SideSell, now.Add(-5*time.Minute))
	// 心跳 100s 前：比卖宽限 30s 老，但比买宽限 300s 新 ⇒ 不得判 Idle（否则卖侧被买侧长宽限哑掉）。
	swSeedLive(t, db, "u_sw", now.Add(-100*time.Second), SignalLiveChainKey)
	swSeedLive(t, db, "u_sw", now.Add(-200*time.Second), swSellKey("600000", "止损"))

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if res.SignalGoneIdle {
		t.Fatalf("Idle 必须按 max(买宽限,卖宽限) 判：100s 心跳在 300s 内不是停摆: %+v", res)
	}
	if exec.cancelCalls != 1 || res.Cancelled != 1 || res.SellSignalGoneCancelled != 1 {
		t.Fatalf("非 Idle 且卖键超 30s 应撤 1 笔, calls=%d res=%+v", exec.cancelCalls, res)
	}
}

func TestSignalWatchRespectsNoCancelWindow(t *testing.T) {
	db := testDB(t)
	cfg := config.DefaultQMTConfig()
	cfg.Enabled = true
	cfg.CancelStaleSec = 3600
	cfg.CloseSweepAt = -1
	cfg.SignalGoneCancelSec = 300
	exec := &countingExec{}
	now := bjAt(9, 25) // 集合竞价：交易所不接受撤单
	ctrl := newPinnedController(exec, db, "u_win", cfg, nil)
	ctrl.SetNow(func() time.Time { return now })
	swSeedOrder(t, db, "u_win", "GW-WIN", swBuyKey("600000", "n_shape"), "600000.SH", SideBuy, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_win", now.Add(-30*time.Second), SignalLiveChainKey)
	swSeedLive(t, db, "u_win", now.Add(-3*time.Hour), swBuyKey("600000", "n_shape"))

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
	if got := swOrderRow(t, db, "u_win", "GW-WIN").Status; got != "已报" {
		t.Fatalf("窗口内挂单必须保持已报, got %s", got)
	}
	acts := ctrl.SweepActions()
	if len(acts) != 1 || acts[0].Kind != SweepActionWindow {
		t.Fatalf("动作快照应一条 window（要撤但没撤）, got %+v", acts)
	}
}

func TestSignalWatchKeyParseDayMismatch(t *testing.T) {
	ctrl, db, exec, now := swFixture(t, 300, 0)
	oldKey := "buy:600000:n_shape:20261027" // 键里日期是昨天
	swSeedOrder(t, db, "u_sw", "GW-OLDDAY", oldKey, "600000.SH", SideBuy, now.Add(-5*time.Minute))
	swSeedLive(t, db, "u_sw", now.Add(-10*time.Second), SignalLiveChainKey, oldKey)

	res := ctrl.SweepOrders(now)
	if res == nil {
		t.Fatal("SweepOrders 应执行")
	}
	if exec.cancelCalls != 0 || res.Cancelled != 0 {
		t.Fatalf("跨日键不归这条腿管：不撤, calls=%d res=%+v", exec.cancelCalls, res)
	}
	if res.SignalGoneUnknown != 1 {
		t.Fatalf("日键不符必须 Unknown, got %d", res.SignalGoneUnknown)
	}
}
