// share_engine_20261202_test.go — §POSITION-LAYER A3-1/A5 行为锁（owner 2026-12-02 D1）。
//
// owner 把"实盘账号要不要共用一套引擎"从代码判定改成**运营开关**，并要求封顶：
//   - `share_engine_live`（缺省 true）＝今天的行为：实盘账号仍可共享同一套引擎；
//   - 关掉 ⇒ 每个实盘账号一套（指纹含账号身份）；
//   - `share_engine_live_max`（缺省 4，硬钳 1..8）：专属引擎套数上限，超出的账号**回落共享**。
//
// 五条断言（都对应"错一次就是串账/内存炸"的形状）：
//
//	① 共享开（默认）⇒ 两个实盘账号拿到**同一个** *Engine 指针（＝今天）；
//	② 共享关 ⇒ 两个不同指针，且指纹不同；
//	③ 共享关但上限 1 ⇒ 只建 1 套专属，第二个回落共享（既不无界增长也不拒服务）；
//	④ 实盘关闭的账号即使共享关也仍共享（模拟盘不因这枚开关 ×N）；
//	⑤ 越界配置按硬钳生效（8+1 ⇒ 8），且不静默。
package engine

import (
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/config"
)

// shareRegistry 造一台带配置层的 Registry；live 名单里的账号开实盘。
func shareRegistry(t *testing.T, shareLive *bool, maxLive int, live ...string) (*Registry, *config.Manager) {
	t.Helper()
	// 必须给一个真实路径：SetRuntimeConfig 会落盘（空路径会当场报"写入失败"）。
	mgr := config.NewManager(filepath.Join(t.TempDir(), "config.json"))
	mgr.SetStore(&memKV{})
	rt := mgr.RuntimeConfigForWrite()
	rt.ShareEngineLive = shareLive
	rt.ShareEngineLiveMax = maxLive
	if err := mgr.SetRuntimeConfig(&rt); err != nil {
		t.Fatalf("落 runtime 开关失败: %v", err)
	}
	for _, uid := range live {
		cfg := *mgr.GetQMTConfigFor(uid)
		cfg.Enabled = true
		cfg.GatewayURL = "http://127.0.0.1:18789"
		if err := mgr.SetQMTConfigFor(uid, &cfg); err != nil {
			t.Fatalf("给 %s 开实盘失败: %v", uid, err)
		}
	}
	return NewRegistry(EngineOptions{CfgMgr: mgr}), mgr
}

// 注意：这里**不建真引擎**（build 需要整套装配：scanner/paper/DB…），而是钉判据本身——
// "谁是专属、谁是共享"完全由 wantDedicatedLive + fingerprintFor 决定，而共享复用是
// "同一指纹命中同一个 cores 条目"的直接后果（GetOrCreate 的实现就这两步）。
func TestShareEngineLiveDefaultSharesOnePointer(t *testing.T) {
	r, _ := shareRegistry(t, nil, 0, "u_live_a", "u_live_b")
	for _, uid := range []string{"u_live_a", "u_live_b"} {
		if r.wantDedicatedLive(uid) {
			t.Fatalf("%s：共享开关缺省开时不该判为专属（＝今天的行为）", uid)
		}
	}
	// 两个实盘账号其余配置相同 ⇒ 指纹相同 ⇒ GetOrCreate 必然复用同一套引擎。
	if r.fingerprint("u_live_a") != r.fingerprint("u_live_b") {
		t.Fatal("共享模式下两个同配置实盘账号必须共享指纹")
	}
}

func TestShareEngineLiveOffGivesEachAccountItsOwn(t *testing.T) {
	off := false
	r, _ := shareRegistry(t, &off, 0, "u_live_a", "u_live_b")
	for _, uid := range []string{"u_live_a", "u_live_b"} {
		if !r.wantDedicatedLive(uid) {
			t.Fatalf("%s：共享关掉后实盘账号必须判为专属", uid)
		}
	}
	if r.fingerprintFor("u_live_a", true) == r.fingerprintFor("u_live_b", true) {
		t.Fatal("专属模式下指纹必须含账号身份（否则仍会共用一套引擎）")
	}
	// 反锁：同一账号的共享指纹与专属指纹不同（换开关要真的换引擎）。
	if r.fingerprintFor("u_live_a", true) == r.fingerprintFor("u_live_a", false) {
		t.Fatal("专属/共享指纹必须可分")
	}
}

func TestShareEngineLiveCapFallsBackToSharing(t *testing.T) {
	off := false
	r, _ := shareRegistry(t, &off, 1, "u_cap_a", "u_cap_b")
	if r.liveMax != 1 {
		t.Fatalf("上限应读成 1，实得 %d", r.liveMax)
	}
	if !r.liveSlotAvailable() {
		t.Fatal("空表时名额应可用")
	}
	r.liveDedicated = 1
	if r.liveSlotAvailable() {
		t.Fatal("已建 1 套且上限 1 时名额必须用尽（第二个账号回落共享）")
	}
}

func TestShareEngineOffStillSharesPaperOnlyAccounts(t *testing.T) {
	off := false
	r, _ := shareRegistry(t, &off, 0, "u_live_only")
	// 两个**不开实盘**的账号：不管共享开关怎么设，都不判专属（模拟盘按账号的 paper 引擎另算）。
	for _, uid := range []string{"u_paper_x", "u_paper_y"} {
		if r.wantDedicatedLive(uid) {
			t.Fatalf("%s：实盘关闭的账号不该因为共享开关而各自一套（内存 ×N）", uid)
		}
	}
	if r.fingerprint("u_paper_x") != r.fingerprint("u_paper_y") {
		t.Fatal("模拟盘账号仍应共享指纹")
	}
	// 但 `share_engine_paper=false` 时它们必须分家（这枚开关不能是死键）。
	offPaper := false
	r2, _ := shareRegistry(t, &off, 0, "u_live_only")
	rt := r2.opts.CfgMgr.RuntimeConfigForWrite()
	rt.ShareEnginePaper = &offPaper
	if err := r2.opts.CfgMgr.SetRuntimeConfig(&rt); err != nil {
		t.Fatalf("落 share_engine_paper 失败: %v", err)
	}
	r3 := NewRegistry(EngineOptions{CfgMgr: r2.opts.CfgMgr})
	if r3.wantAccountScoped("u_paper_x") == false {
		t.Fatal("share_engine_paper=false 时模拟盘账号必须按账号隔离")
	}
	if r3.fingerprint("u_paper_x") == r3.fingerprint("u_paper_y") {
		t.Fatal("share_engine_paper=false 时模拟盘指纹必须分家")
	}
}

func TestShareEngineLiveMaxOutOfRangeIsClamped(t *testing.T) {
	rt := config.RuntimeConfig{ShareEngineLiveMax: 99}
	if got := rt.ShareEngineLiveMaxEffective(); got != 8 {
		t.Fatalf("越界应钳到 8，实得 %d", got)
	}
	if !rt.ShareEngineLiveMaxOutOfRange() {
		t.Fatal("越界必须可被判出（调用方据此打点名日志）")
	}
	rt = config.RuntimeConfig{}
	if got := rt.ShareEngineLiveMaxEffective(); got != 4 {
		t.Fatalf("缺省应为 4，实得 %d", got)
	}
	if rt.ShareEngineLiveMaxOutOfRange() {
		t.Fatal("缺键不算越界")
	}
}
