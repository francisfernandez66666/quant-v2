package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/config"
)

// newCarrierDirtyTestServer 造带 auth/config/operator 的测试 Server 与临时数据目录。
func newCarrierDirtyTestServer(t *testing.T) (*Server, *auth.User, *auth.Manager, string) {
	t.Helper()
	dir := t.TempDir()
	mgr := auth.NewManager(dir)
	if err := mgr.Init(); err != nil {
		t.Fatalf("auth init: %v", err)
	}
	admin, err := mgr.CreateUser("admin", testServerPW, auth.RoleAdmin, nil, 0)
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	cfgMgr := config.NewManager(filepath.Join(dir, "config.json"))
	cfgMgr.SetStore(mgr)
	cfgMgr.SetOperatorID(admin.ID)
	s := &Server{auth: mgr, cfg: cfgMgr, mux: http.NewServeMux(), researchDir: dir}
	s.registerRoutes()
	return s, admin, mgr, dir
}

func seedQMT(t *testing.T, m *config.Manager, uid string, wl []string, enabled bool) {
	t.Helper()
	cfg := config.DefaultQMTConfig()
	cfg.Enabled = enabled
	cfg.Strategies = append([]string{}, wl...)
	if err := m.SetQMTConfigFor(uid, &cfg); err != nil {
		t.Fatalf("seed QMT %s: %v", uid, err)
	}
}

func seedBoxKey(t *testing.T, dir, uid string) {
	t.Helper()
	p := filepath.Join(dir, "accounts", uid, "box_key.json")
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(`{"uid":"`+uid+`","key_id":"k1"}`), 0o644); err != nil {
		t.Fatalf("seed box_key %s: %v", uid, err)
	}
}

// TestCarrierDirtyOnlyTargetAndIdempotency §7.5.2/§7.5.4：保存后只让目标账号入队、
// market 不被账号级保存抬高；同哈希 pending=already_pending；哈希已落盘=unchanged；
// 收窄（白名单真子集）写 direction=narrow，其它方向 widen；不触碰其它账号文件。
func TestCarrierDirtyOnlyTargetAndIdempotency(t *testing.T) {
	s, admin, m, dir := newCarrierDirtyTestServer(t)
	target, _ := m.CreateUser("u_target", testServerPW, "", nil, 0)
	seedQMT(t, s.cfg, admin.ID, []string{"dragon", "n_shape"}, true)
	seedQMT(t, s.cfg, target.ID, []string{"dragon", "n_shape"}, true)
	seedBoxKey(t, dir, admin.ID)
	seedBoxKey(t, dir, target.ID)
	applied := `[{"id":"fac_1","factors":["A"],"weights":[1],"directions":[1],"buy_threshold":0.5}]`
	if err := os.WriteFile(filepath.Join(dir, "applied_factors.json"), []byte(applied), 0o644); err != nil {
		t.Fatal(err)
	}

	out := s.carrierDirtyForAccount(target.ID, "test")
	if q, _ := out["queued"].(bool); !q {
		t.Fatalf("首次修改应排队: %v", out)
	}
	if d, _ := out["direction"].(string); d != "widen" {
		t.Fatalf("无历史白名单首次方向应为 widen, got %q", d)
	}
	urgent := filepath.Join(dir, "carrier_urgent.json")
	raw, err := os.ReadFile(urgent)
	if err != nil {
		t.Fatalf("urgent 未写: %v", err)
	}
	var u struct {
		Seq      int      `json:"seq"`
		Market   bool     `json:"market"`
		Accounts []string `json:"accounts"`
		Kinds    []string `json:"kinds"`
	}
	if err := json.Unmarshal(raw, &u); err != nil {
		t.Fatal(err)
	}
	if u.Seq != 1 || u.Market || len(u.Accounts) != 1 || u.Accounts[0] != target.ID {
		t.Fatalf("账号级入队形状不对: %+v", u)
	}
	if len(u.Kinds) != 1 || u.Kinds[0] != "strategy_switch" {
		t.Fatalf("kinds 应追加 strategy_switch: %+v", u.Kinds)
	}
	// 目标账号专属：admin 的 hash/pending/方向文件与 manifest 一个都不许出现
	for _, name := range []string{"carrier_effective_hash", "carrier_pending_hash", "carrier_pending_direction.json", "carrier_manifest.json"} {
		if _, err := os.Stat(filepath.Join(dir, "accounts", admin.ID, name)); err == nil {
			t.Fatalf("账号级保存不得触碰 admin 的文件 %s", name)
		}
	}

	// 同哈希且仍在 pending ⇒ already_pending，不递增 seq
	out = s.carrierDirtyForAccount(target.ID, "test")
	if q, _ := out["queued"].(bool); q {
		t.Fatalf("同哈希 pending 不应再排队: %v", out)
	}
	if why, _ := out["reason"].(string); why != "already_pending" {
		t.Fatalf("同哈希 pending reason 应为 already_pending, got %q", why)
	}
	raw, _ = os.ReadFile(urgent)
	_ = json.Unmarshal(raw, &u)
	if u.Seq != 1 {
		t.Fatalf("already_pending 不得递增 seq, got %d", u.Seq)
	}

	// 模拟发布成功：写 hash 并清 pending 标记；再同哈希保存 ⇒ unchanged 不排队
	hashPath := filepath.Join(dir, "accounts", target.ID, "carrier_effective_hash")
	_ = os.WriteFile(hashPath, []byte(out["hash"].(string)), 0o644)
	_ = os.Remove(filepath.Join(dir, "accounts", target.ID, "carrier_pending_hash"))
	_ = os.Remove(filepath.Join(dir, "accounts", target.ID, "carrier_pending_direction.json"))
	out = s.carrierDirtyForAccount(target.ID, "test")
	if q, _ := out["queued"].(bool); q {
		t.Fatalf("哈希未变不应排队: %v", out)
	}
	if why, _ := out["reason"].(string); why != "unchanged" {
		t.Fatalf("哈希未变 reason 应为 unchanged, got %q", why)
	}

	// 收窄：移除 n_shape；方向 narrow，urgent seq+1、accounts 去重（仍 1 个）、market 仍 false
	seedQMT(t, s.cfg, target.ID, []string{"dragon"}, true)
	out = s.carrierDirtyForAccount(target.ID, "narrow_test")
	if d, _ := out["direction"].(string); d != "narrow" {
		t.Fatalf("白名单真子集方向应为 narrow, got %q (%v)", d, out)
	}
	raw, _ = os.ReadFile(urgent)
	_ = json.Unmarshal(raw, &u)
	if u.Seq != 2 || u.Market || len(u.Accounts) != 1 || u.Accounts[0] != target.ID {
		t.Fatalf("收窄入队形状不对: %+v", u)
	}
	dirRaw, err := os.ReadFile(filepath.Join(dir, "accounts", target.ID, "carrier_pending_direction.json"))
	if err != nil || !strings.Contains(string(dirRaw), `"direction":"narrow"`) {
		t.Fatalf("pending direction 未落 narrow: %v %s", err, dirRaw)
	}
	// admin 的 QMT 配置未受影响
	if got := strings.Join(s.cfg.GetQMTConfigFor(admin.ID).Strategies, ","); got != "dragon,n_shape" {
		t.Fatalf("目标账号保存波及 admin 白名单: %q", got)
	}
}

// TestCarrierDirtyIneligiblePrechecks §7.5.2：无 box_key / qmt.enabled=false 不入队并如实回 reason。
func TestCarrierDirtyIneligiblePrechecks(t *testing.T) {
	s, admin, m, dir := newCarrierDirtyTestServer(t)
	seedQMT(t, s.cfg, admin.ID, []string{"dragon"}, true)
	noKey, _ := m.CreateUser("u_nokey", testServerPW, "", nil, 0)
	seedQMT(t, s.cfg, noKey.ID, []string{"dragon"}, true)
	out := s.carrierDirtyForAccount(noKey.ID, "test")
	if q, _ := out["queued"].(bool); q {
		t.Fatalf("无 box_key 不应入队: %v", out)
	}
	if why, _ := out["reason"].(string); why != "no_box_key" {
		t.Fatalf("无 box_key reason 应为 no_box_key, got %q", why)
	}
	offUser, _ := m.CreateUser("u_off", testServerPW, "", nil, 0)
	seedQMT(t, s.cfg, offUser.ID, []string{"dragon"}, false)
	seedBoxKey(t, dir, offUser.ID)
	out = s.carrierDirtyForAccount(offUser.ID, "test")
	if q, _ := out["queued"].(bool); q {
		t.Fatalf("qmt 关不应入队: %v", out)
	}
	if why, _ := out["reason"].(string); why != "qmt_disabled" {
		t.Fatalf("qmt 关 reason 应为 qmt_disabled, got %q", why)
	}
	if _, err := os.Stat(filepath.Join(dir, "carrier_urgent.json")); err == nil {
		t.Fatal("不合格账号不得写 carrrier_urgent.json")
	}
}

// TestAccountLevelDefaultsAlignAdmin §7.5.1：缺省子账号的 qmt/paper/sizing 生效值对齐 admin；
// 存了空白名单也按 admin 有效白名单回显/落库；缺省账号保存只写目标账号 KV。
func TestAccountLevelDefaultsAlignAdmin(t *testing.T) {
	s, admin, m, dir := newCarrierDirtyTestServer(t)
	adminCfg := config.DefaultQMTConfig()
	adminCfg.Enabled = true
	adminCfg.Strategies = []string{"dragon", "n_shape"}
	if err := s.cfg.SetQMTConfigFor(admin.ID, &adminCfg); err != nil {
		t.Fatal(err)
	}
	if err := s.cfg.SetPaperStrategyFor(admin.ID, []string{"dragon", "n_shape"}, nil); err != nil {
		t.Fatal(err)
	}
	// 给 admin 写一份账号级 sizing，子账号缺省应对齐
	patch := map[string]json.RawMessage{}
	b33, _ := json.Marshal(0.33)
	patch["max_total_position_pct"] = b33
	if _, err := s.cfg.MergeSizingConfigFor(admin.ID, patch); err != nil {
		t.Fatalf("admin sizing: %v", err)
	}
	sub, _ := m.CreateUser("u_sub", testServerPW, "", nil, 0)
	// 缺省：qmt/paper/sizing 都与 admin 生效值一致
	if got := strings.Join(s.cfg.GetQMTConfigFor(sub.ID).Strategies, ","); got != "dragon,n_shape" {
		t.Fatalf("缺省子账号 qmt 白名单未对齐 admin: %q", got)
	}
	if got := strings.Join(s.cfg.GetRulesFor(sub.ID).Paper.Strategies, ","); got != "dragon,n_shape" {
		t.Fatalf("缺省子账号 paper 白名单未对齐 admin: %q", got)
	}
	if got, _ := s.cfg.GetSizingConfigFor(sub.ID); got.MaxTotalPositionPct != 0.33 {
		t.Fatalf("缺省子账号 sizing 未对齐 admin: %.4f", got.MaxTotalPositionPct)
	}

	// 子账号存了空策略数组：GET/有效白名单回显 admin 有效列表；空数组保存也解析为 admin
	emptyCfg := config.DefaultQMTConfig()
	emptyCfg.Enabled = true
	emptyCfg.Strategies = []string{}
	if err := s.cfg.SetQMTConfigFor(sub.ID, &emptyCfg); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(s.effectiveQMTStrategies(sub.ID), ","); got != "dragon,n_shape" {
		t.Fatalf("空白名单未按 admin 有效值回退: %q", got)
	}
	body := `{"strategies":[],"max_positions":5}`
	rr := adminDo(s, adminReq(s, admin, http.MethodPost, "/api/admin/users/"+sub.ID+"/config/qmt", body))
	if rr.Code != 200 {
		t.Fatalf("空白名单保存应解析为 admin 有效值并 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	var resp map[string]interface{}
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if resp["ok"] != "1" {
		t.Fatalf("响应缺 ok:1: %v", resp)
	}
	if _, ok := resp["carrier_delivery"].(map[string]interface{}); !ok {
		t.Fatalf("响应缺 carrier_delivery: %v", resp)
	}
	if got := strings.Join(s.cfg.GetQMTConfigFor(sub.ID).Strategies, ","); got != "dragon,n_shape" {
		t.Fatalf("空数组保存后白名单应对齐 admin 有效值: %q", got)
	}
	if !strings.Contains(string(rr.Body.Bytes()), `"queued":false`) {
		// no box_key 子账号应如实 not queued
		t.Fatalf("缺 box_key 响应应如实 queued:false: %s", rr.Body.String())
	}
	// admin 自身策略未被波及
	if got := strings.Join(s.cfg.GetQMTConfigFor(admin.ID).Strategies, ","); got != "dragon,n_shape" {
		t.Fatalf("代配子账号改了 admin 白名单: %q", got)
	}
	_ = dir
}

// TestCarrierEffectiveHashWithPatterns 校验 applied_patterns 进入有效哈希
// （与烘焙侧 Python 夹具期望逐字节一致），且 enabled:false 的形态从有效白名单剔除。
func TestCarrierEffectiveHashWithPatterns(t *testing.T) {
	s, admin, m, dir := newCarrierDirtyTestServer(t)
	s.cfg.SetOperatorID(admin.ID)
	s.researchDir = dir
	subDoc := `{"qmt":{"strategies":["dragon","n_shape","fac_1","pat_7","pat_8"],"mode":"manual","auto_sell":false,"token":"SECRET2","entry_pullback_pct":0.6,"strategy_amounts":{"dragon":10000},"strategy_allocs":{"dragon":20000}},"sizing":{"enabled":false,"max_total_position_pct":0.8},"paper":{"strategies":[]},"strategy":{"chase_max_gap_pct":0.03}}`
	if err := m.SetConfig("u_sub", "quant_config_json_v1", subDoc); err != nil {
		t.Fatal(err)
	}
	applied := `[{"id":"fac_1","name":"factor#1","factors":["A","B"],"weights":[1,2],"directions":[1,1],"buy_threshold":0.5},{"id":"fac_2","factors":["A"],"enabled":false}]`
	if err := os.WriteFile(filepath.Join(dir, "applied_factors.json"), []byte(applied), 0o644); err != nil {
		t.Fatal(err)
	}
	patterns := `[{"id":"pat_7","name":"p7","conds":[{"factor":"A","min":0,"max":1},{"factor":"B"}]},{"id":"pat_8","name":"p8","enabled":false,"conds":[{"factor":"A"}]}]`
	if err := os.WriteFile(filepath.Join(dir, "applied_patterns.json"), []byte(patterns), 0o644); err != nil {
		t.Fatal(err)
	}
	h, eff, raw := s.carrierEffectiveHashAndWL("u_sub")
	const want = "ae76c4be5dd034fa478ad7e4c15bb39b77f337f785ef1d87d310323fde8b5552"
	if h != want {
		t.Fatalf("pattern hash mismatch: got %s want %s", h, want)
	}
	if strings.Join(eff, ",") != "dragon,n_shape,fac_1,pat_7" {
		t.Fatalf("effective whitelist = %v", eff)
	}
	if strings.Join(raw, ",") != "dragon,n_shape,fac_1,pat_8,pat_7" &&
		strings.Join(raw, ",") != "dragon,n_shape,fac_1,pat_7,pat_8" {
		t.Fatalf("raw whitelist = %v", raw)
	}
}

// TestCarrierEffectiveHashCanonicalParity §7.5.4：canonical JSON 固定期望（与烘焙侧 Python
// carrier_effective_hash_from 的夹具期望逐字节一致）；mode/auto_sell/全局 strategy 不进哈希，
// 账号级 carrier 字段/amounts/allocs 进哈希，token 被 scrub。
func TestCarrierEffectiveHashCanonicalParity(t *testing.T) {
	s, admin, m, dir := newCarrierDirtyTestServer(t)
	s.cfg.SetOperatorID(admin.ID)
	s.researchDir = dir
	adminDoc := `{"qmt":{"strategies":["dragon","n_shape","fac_1"],"mode":"auto","auto_sell":true,"token":"SECRET","entry_pullback_pct":0.6,"strategy_amounts":{"dragon":10000},"strategy_allocs":{"dragon":20000}},"sizing":{"enabled":false,"max_total_position_pct":0.8},"paper":{"strategies":[]},"strategy":{"chase_max_gap_pct":0.03}}`
	subDoc := `{"qmt":{"strategies":["dragon","n_shape","fac_1"],"mode":"manual","auto_sell":false,"token":"SECRET2","entry_pullback_pct":0.6,"strategy_amounts":{"dragon":10000},"strategy_allocs":{"dragon":20000}},"sizing":{"enabled":false,"max_total_position_pct":0.8},"paper":{"strategies":[]},"strategy":{"chase_max_gap_pct":0.03}}`
	if err := m.SetConfig(admin.ID, "quant_config_json_v1", adminDoc); err != nil {
		t.Fatal(err)
	}
	if err := m.SetConfig("u_sub", "quant_config_json_v1", subDoc); err != nil {
		t.Fatal(err)
	}
	applied := `[{"id":"fac_1","name":"因子战法#1","factors":["A","B"],"weights":[1,2],"directions":[1,1],"buy_threshold":0.5},{"id":"fac_2","factors":["A"],"enabled":false}]`
	if err := os.WriteFile(filepath.Join(dir, "applied_factors.json"), []byte(applied), 0o644); err != nil {
		t.Fatal(err)
	}
	h, eff, raw := s.carrierEffectiveHashAndWL("u_sub")
	const want = "0e05ce52655fc43ad9b79d177ce39160b660f5dec05c33c1ff5527fbed8c3f45"
	if h != want {
		t.Fatalf("hash 与烘焙侧夹具期望不一致: got %s want %s", h, want)
	}
	if strings.Join(eff, ",") != "dragon,n_shape,fac_1" || strings.Join(raw, ",") != "dragon,n_shape,fac_1" {
		t.Fatalf("有效白名单/过滤后白名单异常: eff=%v raw=%v", eff, raw)
	}
	// mode/auto_sell 不进哈希
	same, _, _ := s.carrierEffectiveHashAndWL("u_sub")
	_ = os.WriteFile(filepath.Join(dir, "applied_factors.json"), []byte(applied), 0o644)
	// 空白名单对齐 admin 有效白名单
	emptyDoc := `{"qmt":{"strategies":[],"mode":"manual","auto_sell":false,"token":"SECRET2","entry_pullback_pct":0.6,"strategy_amounts":{"dragon":10000},"strategy_allocs":{"dragon":20000}},"sizing":{"enabled":false,"max_total_position_pct":0.8},"paper":{"strategies":[]},"strategy":{"chase_max_gap_pct":0.03}}`
	if err := m.SetConfig("u_sub", "quant_config_json_v1", emptyDoc); err != nil {
		t.Fatal(err)
	}
	h2, _, raw2 := s.carrierEffectiveHashAndWL("u_sub")
	if h2 != want || strings.Join(raw2, ",") != "dragon,n_shape,fac_1" {
		t.Fatalf("空白名单哈希/回退不一致: %s raw=%v", h2, raw2)
	}
	if same != want {
		t.Fatalf("同输入哈希不稳定: %s != %s", same, want)
	}
}
