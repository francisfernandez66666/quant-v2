// paper_state_fresh_20261206_test.go — §PAPER-STATE-FRESH 行为腿（2026-12-06 UAT 全量 e2e 锤出）。
//
// 现场形态：§FIX-8 用例里管理员先在设置弹窗把模拟盘 enabled 关掉再打开，随后打开模拟盘页，
// 页面仍显示「未启用（rules.paper.enabled）」并把持仓表清空——而 /api/paper/positions 明明有仓。
// 根因不是前端：/api/paper/state 有 10s 每账号 TTL 缓存，写口（POST /api/paper/config）落库后
// 没有失效缓存，于是"刚保存的开关"被旧帧盖回去。本文件钉住写后读一致：
//   - 保存 enabled 后立刻读 state 必须反映新值（正锁，修复前必红）；
//   - 池配置（max_positions）保存后立刻读 state 也必须反映新值；
//   - 配置写口会经 Registry.SetPaperConfig 扩散到所有账号 ⇒ 失效必须是整表。
//     注意：行为腿只读本账号，把写口换成 per-uid 它不会红——"写口必须调整表"由 §306 ⑮ 的
//     **函数体结构锁**判（`handleSetPaperConfig` 里必须出现 `invalidatePaperStateCacheAll()`）。
//
// English: §PAPER-STATE-FRESH — /api/paper/state must never serve a pre-write frame after a paper
// write; the config write spreads to every account engine, so the invalidation must clear all uids.
package server

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/paper"
)

// TestPaperStateFreshAfterConfigWrite §PAPER-STATE-FRESH 正锁：写后读一致。
func TestPaperStateFreshAfterConfigWrite(t *testing.T) {
	s, admin := newAdminTestServer(t)
	// 注入全局模板引擎（paperEngineFor 在 registry 为空时回落到它），初始 enabled=true。
	pe := paper.New(paper.Config{Enabled: true, FixedAmount: 10000, InitialCapital: 100000},
		filepath.Join(t.TempDir(), "paper.json"))
	s.paper = pe
	// 缓存是包级全局变量，跨用例串味会让"修复前必红"变成偶发红；本用例前后各清一次。
	invalidatePaperStateCacheAll()
	t.Cleanup(invalidatePaperStateCacheAll)

	readState := func() (bool, int) {
		t.Helper()
		rr := adminDo(s, adminReq(s, admin, http.MethodGet, "/api/paper/state", ""))
		if rr.Code != 200 {
			t.Fatalf("GET /api/paper/state 应 200, got %d body=%s", rr.Code, rr.Body.String())
		}
		var body struct {
			Enabled      bool `json:"enabled"`
			MaxPositions int  `json:"max_positions"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
			t.Fatalf("解 state 失败: %v body=%s", err, rr.Body.String())
		}
		return body.Enabled, body.MaxPositions
	}
	post := func(path, body string) {
		t.Helper()
		rr := adminDo(s, adminReq(s, admin, http.MethodPost, path, body))
		if rr.Code != 200 {
			t.Fatalf("POST %s 应 200, got %d body=%s", path, rr.Code, rr.Body.String())
		}
	}

	// 1) 首读填充缓存（enabled=true）——这是现场"写前那一帧"。
	if en, _ := readState(); !en {
		t.Fatalf("前置：注入引擎 enabled=true，首读应为 true")
	}
	// 2) 关掉总开关后**立刻**读：修复前这里拿到缓存的 true（页面显示"未启用"却读不到写入）。
	post("/api/paper/config", `{"enabled":false}`)
	if en, _ := readState(); en {
		t.Fatalf("§PAPER-STATE-FRESH：保存 enabled=false 后立刻读 state 仍为 true（缓存未失效）")
	}
	// 3) 再打开，立刻读必须回到 true（方向对称，防止"只会变 false"的假修复）。
	post("/api/paper/config", `{"enabled":true}`)
	if en, _ := readState(); !en {
		t.Fatalf("§PAPER-STATE-FRESH：保存 enabled=true 后立刻读 state 仍为 false")
	}
	// 4) 池配置写口同样要失效（max_positions 在 state 载荷里直接回显）。
	post("/api/paper/pool/config", `{"max_positions":3}`)
	if _, mp := readState(); mp != 3 {
		t.Fatalf("§PAPER-STATE-FRESH：保存 max_positions=3 后立刻读 state 得到 %d（缓存未失效）", mp)
	}
}

// TestPaperStateCacheInvalidateAll 钉整表语义：All 必须清空所有 uid 的缓存（配置写口扩散到全部引擎）。
// 注：本用例只验证函数本身；"配置写口真的调它"由 §306 ⑮ 的函数体结构锁判——行为腿读的是本账号，
// 写口换成 per-uid 失效时它照样绿，所以结构锁是那条判据的唯一牙齿。
func TestPaperStateCacheInvalidateAll(t *testing.T) {
	paperStateCache.Lock()
	paperStateCache.m = map[string]paperStateCacheEntry{
		"u_a": {payload: map[string]interface{}{"enabled": false}},
		"u_b": {payload: map[string]interface{}{"enabled": false}},
	}
	paperStateCache.Unlock()
	t.Cleanup(invalidatePaperStateCacheAll)

	invalidatePaperStateCacheAll()

	paperStateCache.Lock()
	n := len(paperStateCache.m)
	paperStateCache.Unlock()
	if n != 0 {
		t.Fatalf("整表失效后仍有 %d 条缓存（跨账号写口只失效本人＝其他账号读旧帧）", n)
	}
}
