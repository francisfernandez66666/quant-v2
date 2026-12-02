// gold_live_switch_20261202_test.go — §POSITION-LAYER A6 资产门行为锁。
//
// owner 2026-12-02 D3：黄金实盘**每个账号自己选**，默认关。放行必须三条同时成立：
//
//	① 资产默认可实盘（`AssetSpec.TradableLive`；A 股 true、黄金类 false）；
//	② 该账号 `qmt.gold_live_enabled`（缺省 false）；
//	③ 该 uid 在平台白名单 `rules.runtime.gold_live_approved_uids`（缺省空表）。
//
// 五条断言：个股恒真（今天的行为不变）／三重都开会放行／缺任一为假都拦／
// 白名单里没有的账号拦（包括"自己开了开关但平台没批"这条最容易被漏的形态）。
package engine

import (
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/config"
)

func goldEngine(t *testing.T, uid string, enabled bool, approved []string) *Engine {
	t.Helper()
	mgr := config.NewManager(filepath.Join(t.TempDir(), "config.json"))
	mgr.SetStore(&memKV{})
	cfg := *mgr.GetQMTConfigFor(uid)
	cfg.Enabled = true
	cfg.GoldLiveEnabled = enabled
	if err := mgr.SetQMTConfigFor(uid, &cfg); err != nil {
		t.Fatalf("落账号黄金开关失败: %v", err)
	}
	rt := mgr.RuntimeConfigForWrite()
	rt.GoldLiveApprovedUIDs = approved
	if err := mgr.SetRuntimeConfig(&rt); err != nil {
		t.Fatalf("落平台白名单失败: %v", err)
	}
	return &Engine{cfgMgr: mgr, userID: uid}
}

func TestTradableLiveForAccountSwitch(t *testing.T) {
	// ① 个股：永远可实盘（黄金开关怎么设都不影响）。
	for _, enabled := range []bool{false, true} {
		e := goldEngine(t, "u_g1", enabled, nil)
		if !e.tradableLiveFor("u_g1", "600000", "浦发银行") {
			t.Fatalf("A 股必须恒可实盘（enabled=%v）", enabled)
		}
	}
	// ② 三重都开：放行。
	e := goldEngine(t, "u_g2", true, []string{"u_g2"})
	if !e.tradableLiveFor("u_g2", "518880", "华安黄金ETF") {
		t.Fatal("账号开关 + 平台白名单都成立时必须放行黄金实盘")
	}
	// ③ 账号没开：拦。
	if goldEngine(t, "u_g3", false, []string{"u_g3"}).tradableLiveFor("u_g3", "518880", "") {
		t.Fatal("账号没开黄金实盘必须拦（缺键=false 的方向是拒）")
	}
	// ④ 平台没批（自己开了也不行）：拦。
	if goldEngine(t, "u_g4", true, nil).tradableLiveFor("u_g4", "518880", "") {
		t.Fatal("平台白名单为空时谁都不批——账号自己开也不许绕过")
	}
	// ⑤ 白名单里有别人但没我：拦。
	if goldEngine(t, "u_g5", true, []string{"u_other"}).tradableLiveFor("u_g5", "518880", "") {
		t.Fatal("白名单必须逐字匹配本 uid")
	}
	// 负锁：黄金股 ETF 与实物金同属黄金类，准入判据同一个门（T+1 的差别在风控闸，不在准入）。
	if !e.tradableLiveFor("u_g2", "517400", "黄金股ETF") {
		t.Fatal("黄金股 ETF 也走同一道资产门（准入），T+N 的差别由 risk 层处理")
	}
}
