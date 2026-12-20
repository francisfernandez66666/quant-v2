// external_brain_test.go — §EXT-BRAIN-1104 外脑模式判定的单元锁（2026-11-04）。
//
// 判据本体在 external_brain.go（四档：0 不适用/1 正常/2 读不到柜台/3 通道断/4 显式影子态），
// 这里锁的是三条纪律 + 一档优先级：
//  1. **优先级**：显式影子态赢过一切自动判定（owner 的确定性意图不许被自动判定推翻）；
//  2. **未知不装知道**：没探过 / 网关不发这个键 / 时间串解析不了，三种"未知"都不许
//     被读成断链或过期（§M2 与 §0925EVE-W3-E 的同族口径，正反两个方向都不许装）；
//  3. **判定只读**：连判 N 次不推进任何基线、不改任何缓存（§FIX-20261028-F02 的
//     "判据函数必须只读"纪律）；唯一写入点是 HealthCheck 里的 captureQueuedConnected。
//  4. 档位数字是对外契约（前端按数字分形），所以数值本身也上锁——改号必须同批改前端。
//
// English: unit locks for the four-tier external-brain judgement — priority of the explicit
// shadow state, "unknown stays unknown" in both directions, read-only judgement, and the
// numeric tier contract.
package trading

// §SESSION-WINDOW：本文件 Controller 构造统一走 newPinnedController（见 testclock_test.go），钉到当日北京时 10:15；不固定会在 09:15–09:30 与 14:52 后假红。

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/store"
)

// errFakeDown 探测失败的哨兵错误（用例只关心"这次探测没成功"，不关心错误细节）。
var errFakeDown = errors.New("fake gateway down")

// ebExec 可控执行器：Health 结果与桥心跳读数都由用例给，其余方法只记账不真做。
type ebExec struct {
	healthOK   bool
	healthErr  error
	queued     *bool // nil = 这版网关不发这个键（读数未知）
	placeCalls int
}

func (e *ebExec) PlaceBuy(req OrderRequest) (*OrderResult, error) {
	e.placeCalls++
	return &OrderResult{OK: true, OrderID: "EB1"}, nil
}
func (e *ebExec) PlaceSell(req OrderRequest) (*OrderResult, error) {
	e.placeCalls++
	return &OrderResult{OK: true, OrderID: "EB1"}, nil
}
func (e *ebExec) Cancel(string) error           { return nil }
func (e *ebExec) State() (*GatewayState, error) { return &GatewayState{}, nil }
func (e *ebExec) Health() (bool, error)         { return e.healthOK, e.healthErr }

// QueuedConnected 实现 queuedConnReader（可选能力）；未知就老实返回未知。
func (e *ebExec) QueuedConnected() (value bool, known bool) {
	if e.queued == nil {
		return false, false
	}
	return *e.queued, true
}

// ebDB 开一个临时账本库。
func ebDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "eb.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// ebCtrl 造一个"配了网关、开了实盘"的控制器，执行器与账本由用例给。
func ebCtrl(t *testing.T, exec Executor, db *store.DB, uid string) *Controller {
	t.Helper()
	return newPinnedController(exec, db, uid, config.QMTConfig{
		Enabled: true, Mode: "auto", GatewayURL: "http://127.0.0.1:8789", MissHeartbeatSec: 5,
	}, nil)
}

// ebSeedCash 播种资金行（updatedAt 由用例给，用于档 2/1 的分界）。
func ebSeedCash(t *testing.T, db *store.DB, uid, updatedAt string) {
	t.Helper()
	if err := db.UpsertRealAccount(store.RealAccount{
		UserID: uid, AvailableCash: 100000, TotalAsset: 100000, UpdatedAt: updatedAt,
	}); err != nil {
		t.Fatalf("seed cash: %v", err)
	}
}

// TestExternalBrainShadowBeatsAutoJudgement 档 4 赢过一切：桥已知断 + 资金已知过期，
// 只要 qmt.enabled=false 就判 4（显式意图不许被自动判定推翻）。
func TestExternalBrainShadowBeatsAutoJudgement(t *testing.T) {
	db := ebDB(t)
	uid := "u_eb4"
	ebSeedCash(t, db, uid, cntime.Now().Add(-3*time.Hour).Format("2006-01-02 15:04:05"))
	exec := &ebExec{healthOK: true, queued: boolPtr(false)}
	c := ebCtrl(t, exec, db, uid)
	c.mu.Lock()
	c.cfg.Enabled = false // 显式影子态
	c.mu.Unlock()
	if code, reason := c.ExternalBrain(); code != ExternalBrainShadow {
		t.Fatalf("显式影子态必须赢，实得 %d（%s）", code, reason)
	}
	if blocked, code, _ := c.ExternalBrainBlocksAutoBuy(); !blocked || code != ExternalBrainShadow {
		t.Fatalf("影子态必须挡开新仓，实得 blocked=%v code=%d", blocked, code)
	}
}

// TestExternalBrainNoGatewayIsNotApplicable 没配网关的账号判 0，且**绝不挡买入**
// （纯纸面/研究账号不能被这套判定顺手掐掉）。
func TestExternalBrainNoGatewayIsNotApplicable(t *testing.T) {
	c := newPinnedController(&ebExec{healthOK: false, healthErr: errFakeDown}, nil, "u_eb0",
		config.QMTConfig{Enabled: true, Mode: "auto"}, nil)
	if code, reason := c.ExternalBrain(); code != ExternalBrainNA {
		t.Fatalf("未配网关应判 0（不适用），实得 %d（%s）", code, reason)
	}
	if blocked, code, _ := c.ExternalBrainBlocksAutoBuy(); blocked {
		t.Fatalf("档 0 不得挡买入，实得 blocked=%v code=%d", blocked, code)
	}
}

// TestExternalBrainProbeFailureIsThree 探测失败（探过且不健康）⇒ 档 3。
// 另一半：没探过时（lastHealthAt 零值）不许判 3——否则"进程刚起还没探测"会被读成断链。
func TestExternalBrainProbeFailureIsThree(t *testing.T) {
	db := ebDB(t)
	uid := "u_eb3"
	ebSeedCash(t, db, uid, cntime.Now().Format("2006-01-02 15:04:05"))
	exec := &ebExec{healthOK: false, healthErr: errFakeDown}
	c := ebCtrl(t, exec, db, uid)
	c.HealthCheck()
	if code, reason := c.ExternalBrain(); code != ExternalBrainChannelDown {
		t.Fatalf("探测失败应判 3，实得 %d（%s）", code, reason)
	}
	// 对照：同配置但一次都没探过 ⇒ 判 1（未知不装断）。
	c2 := ebCtrl(t, &ebExec{healthOK: true}, db, uid)
	if code, reason := c2.ExternalBrain(); code != ExternalBrainNormal {
		t.Fatalf("还没探过时不许判断，实得 %d（%s）", code, reason)
	}
}

// TestExternalBrainBridgeHeartbeatDownIsThree 桥心跳已知为假 ⇒ 档 3；为真 ⇒ 档 1；
// 缺键（未知）⇒ 档 1。三个方向一起锁，防"未知"在任一侧伪装成已知。
func TestExternalBrainBridgeHeartbeatDownIsThree(t *testing.T) {
	db := ebDB(t)
	uid := "u_ebhb"
	ebSeedCash(t, db, uid, cntime.Now().Format("2006-01-02 15:04:05"))
	for _, tc := range []struct {
		name   string
		queued *bool
		want   int64
	}{
		{"桥心跳为真", boolPtr(true), ExternalBrainNormal},
		{"桥心跳为假", boolPtr(false), ExternalBrainChannelDown},
		{"网关不发这个键（未知）", nil, ExternalBrainNormal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := ebCtrl(t, &ebExec{healthOK: true, queued: tc.queued}, db, uid)
			c.HealthCheck()
			if code, reason := c.ExternalBrain(); code != tc.want {
				t.Fatalf("want %d got %d（%s）", tc.want, code, reason)
			}
		})
	}
}

// TestExternalBrainReadStaleIsTwo 通道在、资金帧属于**前一交易日** ⇒ 档 2，
// 且文案指向"柜台读数过期"而不是"通道断"（两者处置方向不同：查导出 vs 查进程）。
// §READ-STALE-20261112：判据由「固定 1 小时窗」改为「北京自然日」——同日 08:54
// 的开盘资金帧到下午仍须判 1，不再在 09:54 被误判成读不到柜台而拦住全天买入。
// 对照：新鲜读数 ⇒ 1；没有账户行（还没开实盘）⇒ 1 而不是 2。
func TestExternalBrainReadStaleIsTwo(t *testing.T) {
	db := ebDB(t)
	nowBJ := cntime.Now()
	yesterday := cntime.DayOf(nowBJ.AddDate(0, 0, -1)) + " 15:00:00"
	sameDayEarly := cntime.DayOf(nowBJ) + " 08:54:21"
	fresh := nowBJ.Format("2006-01-02 15:04:05")
	ebSeedCash(t, db, "u_eb2old", yesterday)
	cOld := ebCtrl(t, &ebExec{healthOK: true}, db, "u_eb2old")
	code, reason := cOld.ExternalBrain()
	if code != ExternalBrainReadStale {
		t.Fatalf("跨日资金帧应判 2，实得 %d（%s）", code, reason)
	}
	if reason == "" || containsCN(reason, "通道") {
		t.Fatalf("档 2 文案必须指向读数过期，不得说成通道断：%s", reason)
	}
	// 同日早盘帧：修复前按 1 小时窗会误判 2，现必须仍是 1。
	ebSeedCash(t, db, "u_eb2early", sameDayEarly)
	cEarly := ebCtrl(t, &ebExec{healthOK: true}, db, "u_eb2early")
	if code, _ := cEarly.ExternalBrain(); code != ExternalBrainNormal {
		t.Fatalf("同日 08:54 开盘资金帧应判 1，实得 %d", code)
	}
	ebSeedCash(t, db, "u_eb2new", fresh)
	cFresh := ebCtrl(t, &ebExec{healthOK: true}, db, "u_eb2new")
	if code, _ := cFresh.ExternalBrain(); code != ExternalBrainNormal {
		t.Fatalf("新鲜读数应判 1，实得 %d", code)
	}
	cNone := ebCtrl(t, &ebExec{healthOK: true}, db, "u_eb2none")
	if code, _ := cNone.ExternalBrain(); code != ExternalBrainNormal {
		t.Fatalf("没有账户行＝还没开实盘，应判 1 而不是 2，实得 %d", code)
	}
}

// TestExternalBrainUnparsableTimeIsNotStale 时间串解析不了 ⇒ 读数未知 ⇒ 判 1。
// 不许拿零值时间去减出"几十年"再报过期（本仓"未知不装新鲜/不装过期"的同族口径）。
func TestExternalBrainUnparsableTimeIsNotStale(t *testing.T) {
	db := ebDB(t)
	uid := "u_ebbad"
	ebSeedCash(t, db, uid, "not-a-timestamp")
	c := ebCtrl(t, &ebExec{healthOK: true}, db, uid)
	if code, reason := c.ExternalBrain(); code != ExternalBrainNormal {
		t.Fatalf("解析失败应判 1（未知），实得 %d（%s）", code, reason)
	}
}

// TestParseSnapshotTimeIgnoresHostTimezone §TZ-SNAPSHOT-20261213：
// 资金行的 UpdatedAt 是**不带时区的北京墙钟串**（`cntime.In(now).Format("2006-01-02 15:04:05")`），
// 解析结果不许随宿主 `time.Local` 变化。
//
// 复现形态（CI = UTC 主机）：墙钟 `2026-12-13 16:58:00`（北京）若按 time.Local=UTC 解析，
// 转回北京已是 12-14 00:58 ⇒ `cntime.DayOf` 与今日（12-13）差一天 ⇒ 档 2「资金帧不属于
// 当前交易日」拦下全部自动买入。该缺陷只在**北京 16:00 之后**的 CI 显形（墙钟 +8h 跨过日界），
// 白天跑一百次也不会红——所以必须显式把宿主机时区钉成 UTC 才能把失败形状复现出来。
//
// 反证：把 `parseSnapshotTime` 里的 `cntime.Loc` 改回 `time.Local` ⇒ 本用例立刻红。
// English: zone-less wall-clock timestamps must parse as Asia/Shanghai regardless of host local tz.
func TestParseSnapshotTimeIgnoresHostTimezone(t *testing.T) {
	origLocal := time.Local
	time.Local = time.UTC // 模拟 UTC 主机（CI / 容器默认）
	t.Cleanup(func() { time.Local = origLocal })

	cases := []struct {
		name    string
		in      string
		wantDay string
	}{
		{"北京墙钟·跨日界 16:58", "2026-12-13 16:58:00", "2026-12-13"},
		{"北京墙钟·开盘 08:54", "2026-12-13 08:54:21", "2026-12-13"},
		{"RFC3339 带 +08:00", "2026-12-13T16:58:00+08:00", "2026-12-13"},
		{"RFC3339 带 Z（UTC 时刻）", "2026-12-13T08:58:00Z", "2026-12-13"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseSnapshotTime(tc.in)
			if !ok {
				t.Fatalf("应能解析 %q", tc.in)
			}
			if day := cntime.DayOf(got); day != tc.wantDay {
				t.Fatalf("%q 解析成北京日 %s（want %s）——墙钟串必须按北京时间，不许吃宿主 time.Local=%v",
					tc.in, day, tc.wantDay, time.Local)
			}
		})
	}
}

// TestExternalBrainReadStaleNotTriggeredByHostTimezone §TZ-SNAPSHOT-20261213 的行为腿：
// 在 UTC 宿主机上，**同一北京自然日**的墙钟帧不得被判档 2；同时前一交易日的帧仍必须判档 2
// （修复只纠正"时刻的含义"，不许顺手把真正的过期读数也说成新鲜）。
func TestExternalBrainReadStaleNotTriggeredByHostTimezone(t *testing.T) {
	origLocal := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = origLocal })

	nowBJ := time.Date(2026, 12, 13, 17, 0, 0, 0, cntime.Loc)

	db := ebDB(t)
	uid := "u_ebtz"
	ebSeedCash(t, db, uid, "2026-12-13 16:58:00") // 北京同日、刚过 16:00 的墙钟串
	c := ebCtrl(t, &ebExec{healthOK: true, queued: boolPtr(true)}, db, uid)
	c.HealthCheck()
	if code, reason := c.externalBrainAt(nowBJ); code != ExternalBrainNormal {
		t.Fatalf("UTC 主机下同日北京墙钟帧不得判档 2，实得 %d（%s）", code, reason)
	}

	uidOld := "u_ebtz_old"
	ebSeedCash(t, db, uidOld, "2026-12-12 15:00:00") // 前一交易日
	cOld := ebCtrl(t, &ebExec{healthOK: true, queued: boolPtr(true)}, db, uidOld)
	cOld.HealthCheck()
	if code, reason := cOld.externalBrainAt(nowBJ); code != ExternalBrainReadStale {
		t.Fatalf("跨日帧必须仍判档 2，实得 %d（%s）", code, reason)
	}
}

// TestExternalBrainJudgementIsReadOnly 判定函数连判五次不推进任何状态：
// 桥心跳缓存、探测结果、资金行时间戳三者前后逐值一致。
// 反证：把 captureQueuedConnected 或任何写盘/推进塞进判定体 ⇒ 这里红。
func TestExternalBrainJudgementIsReadOnly(t *testing.T) {
	db := ebDB(t)
	uid := "u_ebro"
	updatedAt := cntime.Now().Add(-90 * time.Minute).Format("2006-01-02 15:04:05")
	ebSeedCash(t, db, uid, updatedAt)
	c := ebCtrl(t, &ebExec{healthOK: true, queued: boolPtr(true)}, db, uid)
	c.HealthCheck()
	c.mu.RLock()
	wantKnown, wantQueued, wantHealthy, wantLastAt := c.lastQueuedKnown, c.lastQueuedConnected, c.lastHealthy, c.lastHealthAt
	c.mu.RUnlock()
	for i := 0; i < 5; i++ {
		c.ExternalBrain()
		c.ExternalBrainBlocksAutoBuy()
	}
	c.mu.RLock()
	gotKnown, gotQueued, gotHealthy, gotLastAt := c.lastQueuedKnown, c.lastQueuedConnected, c.lastHealthy, c.lastHealthAt
	c.mu.RUnlock()
	if gotKnown != wantKnown || gotQueued != wantQueued || gotHealthy != wantHealthy || !gotLastAt.Equal(wantLastAt) {
		t.Fatalf("判定函数写了状态：known %v→%v queued %v→%v healthy %v→%v lastAt %v→%v",
			wantKnown, gotKnown, wantQueued, gotQueued, wantHealthy, gotHealthy, wantLastAt, gotLastAt)
	}
	if acc, err := db.GetRealAccountScoped(uid, false); err != nil || acc.UpdatedAt != updatedAt {
		t.Fatalf("判定函数不得改资金行：%v updated_at=%q", err, acc.UpdatedAt)
	}
}

// TestCaptureQueuedConnectedIsSingleWriterAndNoDowngrade 采集腿两件事：
//  1. 它是唯一写入点（只有 HealthCheck/captureQueuedConnected 会推进，判定函数不会）；
//  2. 已知 → 未知 的降级**不许覆盖**上一份已知读数（宁可少一个判据，不伪造一个）。
func TestCaptureQueuedConnectedIsSingleWriterAndNoDowngrade(t *testing.T) {
	db := ebDB(t)
	uid := "u_ebw"
	ebSeedCash(t, db, uid, cntime.Now().Format("2006-01-02 15:04:05"))
	exec := &ebExec{healthOK: true, queued: boolPtr(true)}
	c := ebCtrl(t, exec, db, uid)
	// 第一次走整条 HealthCheck（证明接线：探测腿里确实调了采集）。
	c.HealthCheck()
	c.mu.RLock()
	firstKnown, firstVal := c.lastQueuedKnown, c.lastQueuedConnected
	c.mu.RUnlock()
	if !firstKnown || !firstVal {
		t.Fatalf("第一次探测应采集到 known=true/true，got known=%v val=%v", firstKnown, firstVal)
	}
	// 后续直接调采集函数：HealthCheck 自带节流（miss_heartbeat_sec 的 1/2），
	// 同一秒内连探会被跳过——那不是本用例要判的东西。
	// 换成不提供该能力的执行器（老网关/降级实现）：保持上一份已知，不降级成未知。
	c.exec.Store(execHolder{&ebExec{healthOK: true}})
	c.captureQueuedConnected()
	c.mu.RLock()
	keptKnown, keptVal := c.lastQueuedKnown, c.lastQueuedConnected
	c.mu.RUnlock()
	if !keptKnown || !keptVal {
		t.Fatalf("未知不得覆盖已知：got known=%v val=%v", keptKnown, keptVal)
	}
	// 已知为假：这才允许推进（断桥形态）。
	c.exec.Store(execHolder{&ebExec{healthOK: true, queued: boolPtr(false)}})
	c.captureQueuedConnected()
	c.mu.RLock()
	nowKnown, nowVal := c.lastQueuedKnown, c.lastQueuedConnected
	c.mu.RUnlock()
	if !nowKnown || nowVal {
		t.Fatalf("桥断应推进成 known=true/false，got known=%v val=%v", nowKnown, nowVal)
	}
	if code, _ := c.ExternalBrain(); code != ExternalBrainChannelDown {
		t.Fatalf("采集到桥断后应判档 3，实得 %d", code)
	}
}

// TestExternalBrainTierNumbersAreExternalContract 档位数字是对外契约（前端 /api/qmt/state 的
// external_brain 按数字分形，不解析文案）。改号必须同批改前端映射，所以这里先把数字钉死。
func TestExternalBrainTierNumbersAreExternalContract(t *testing.T) {
	want := map[string]int64{
		"NA":     0,
		"Normal": 1,
		"Stale":  2,
		"Down":   3,
		"Shadow": 4,
	}
	got := map[string]int64{
		"NA":     ExternalBrainNA,
		"Normal": ExternalBrainNormal,
		"Stale":  ExternalBrainReadStale,
		"Down":   ExternalBrainChannelDown,
		"Shadow": ExternalBrainShadow,
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("档位 %s 数字漂移：want %d got %d（前端映射需同批改）", k, v, got[k])
		}
	}
}

// boolPtr 取 bool 指针（三态读数的构造辅助）。
func boolPtr(v bool) *bool { return &v }

// containsCN 判子串（避免为了一个断言引 strings 之外多余依赖）。
func containsCN(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
