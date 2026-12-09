// sector_code_map_20261209_test.go — §SECTOR-FACTOR 缺口 B：象限腿连接键与 sector_state 同源（2026-12-09）。
//
// 为什么单独一个文件：这三条都是"跑起来才现形、读面完全安静"的形态——
//  1. 连接键继续用东财 `sector_map` 而 `sector_state` 的键是 csrc 门类名时，第 7 因子对
//     **买入侧** 100% 弃权（持仓侧因为 tp_plan 走同一份 `_load_sector_map` 反而正常），
//     所以整层"看起来在工作"，只有买入没被影响——而它存在的意义恰恰是影响买入；
//  2. 连接键缓存若按 day 永久缓存，08:20 的成分同步当天就看不见（要到进程重启才生效）；
//  3. 读库失败若把表清空，一次瞬时抖动会让因子空一整天，且没人能看出是"抖动"还是"没数据"。
//
// English: behaviour locks for the quadrant leg's join key — it must come from
// `sector_members` (same taxonomy as `sector_state`), be TTL-cached (never pinned to a day),
// and survive a transient read failure without wiping the last good table.
package engine

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/trading"
)

// seedSectorMemberDirect 直连 sqlite 种一行成分（store 没有导出的写口——生产上这张表由
// 同步腿写；测试走同一条边界，不给产品代码开测试专用写口）。
// English: seed one sector_members row via a direct sqlite handle.
func seedSectorMemberDirect(t *testing.T, dbPath, code, sector, level, source string) {
	t.Helper()
	raw, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(30000)")
	if err != nil {
		t.Fatalf("直连 %s 失败: %v", dbPath, err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`INSERT INTO sector_members (ts_code, sector, level, source, updated_at)
		VALUES (?, ?, ?, ?, '2026-12-09')`, code, sector, level, source); err != nil {
		t.Fatalf("种成分行失败: %v", err)
	}
}

// TestSectorQuadrantDeltaUsesSectorMembersJoinKey §GAP-B：csrc 回落态下，连接键必须来自
// sector_members（与 sector_state 同源），而不是东财 `sector_map`。
//
// 两腿都在时的一次决定性断言：`sector_members` 说这只票属于 csrc 门类（offense），
// 东财 `sector_map` 说它属于「半导体」（retreat）。象限必须取 offense ⇒ 证明连接键
// 真的换了，而不是"两份表碰巧同名"。
// English: with both maps present and disagreeing, the quadrant leg must follow
// sector_members — the decisive proof that the join key moved (not just "same names").
func TestSectorQuadrantDeltaUsesSectorMembersJoinKey(t *testing.T) {
	dir := t.TempDir()
	livePath := filepath.Join(dir, "live.db")
	realDB, err := store.Open(livePath)
	if err != nil {
		t.Fatalf("open live store: %v", err)
	}
	defer realDB.Close()

	base := data.TradingDayDate(time.Now())
	const csrc = "C15酒、饮料和精制茶制造业"
	seedSectorMemberDirect(t, livePath, "600580.SH", csrc, "csrc", "csrc")
	seedSectorObsDirect(t, livePath, base, csrc, "offense")
	seedSectorObsDirect(t, livePath, base, "半导体", "retreat")
	emPath := writeSectorMapFile(t, base, map[string]string{"600580.SH": "半导体"})

	cfg := config.DefaultQMTConfig()
	cfg.Enabled = true

	// 不带东财表：csrc 连接键单独就该命中（缺口 B 的核心形态）。
	e := newPinnedEngine()
	e.SetQMT(newPinnedController(trading.NoopExecutor{}, realDB, "u_1", cfg, nil), realDB)
	if d, ok := e.sectorQuadrantDeltaFor("600580.SH"); !ok || d != 1.0 {
		t.Fatalf("csrc 连接键应取到 offense 的 delta=1.0，got (%v,%v)", d, ok)
	}
	// 裸 6 位同码也必须命中（连接键会归一后缀）。
	if d, ok := e.sectorQuadrantDeltaFor("600580"); !ok || d != 1.0 {
		t.Fatalf("裸 6 位码应同样命中，got (%v,%v)", d, ok)
	}

	// 两腿同时在场且**互相矛盾**：必须跟 sector_members（offense），不许被东财表拉去 retreat。
	e2 := newPinnedEngine()
	e2.SetQMT(newPinnedController(trading.NoopExecutor{}, realDB, "u_1", cfg, nil), realDB)
	e2.SetSectorMap(data.NewSectorMapCache(emPath))
	if d, ok := e2.sectorQuadrantDeltaFor("600580.SH"); !ok || d != 1.0 {
		t.Fatalf("两表矛盾时必须以 sector_members 为准（offense=1.0），got (%v,%v)", d, ok)
	}
}

// TestQuadSectorCodeMapTTL §GAP-B：连接键 5 分钟 TTL —— 窗口内不重读（新行不可见），
// 过期后重读（新行可见）。按 day 永久缓存是禁止的形态：08:20 的成分同步当天不可见。
// English: 5-minute TTL — no re-read inside the window, re-read after it.
func TestQuadSectorCodeMapTTL(t *testing.T) {
	dir := t.TempDir()
	livePath := filepath.Join(dir, "live.db")
	realDB, err := store.Open(livePath)
	if err != nil {
		t.Fatalf("open live store: %v", err)
	}
	defer realDB.Close()

	seedSectorMemberDirect(t, livePath, "600580.SH", "电网设备", "L2", "em")
	e := &Engine{realStore: realDB}

	first := e.quadSectorCodeMap()
	if first["600580"] != "电网设备" {
		t.Fatalf("首读应拿到 600580→电网设备，got %v", first)
	}
	// 窗口内新种一行：不该被看到（缓存生效）。
	seedSectorMemberDirect(t, livePath, "000995.SZ", "白酒", "L2", "em")
	if m := e.quadSectorCodeMap(); m["000995"] != "" {
		t.Fatalf("TTL 窗口内不该重读（新行不可见），got %q", m["000995"])
	}
	// 把上次读库时刻拨到 6 分钟前：下一次必须重读，新行可见。
	e.flowMoneyMu.Lock()
	e.quadSectorAt = time.Now().Add(-6 * time.Minute)
	e.flowMoneyMu.Unlock()
	if m := e.quadSectorCodeMap(); m["000995"] != "白酒" {
		t.Fatalf("TTL 过期后应重读并看到新行，got %q", m["000995"])
	}
}

// TestQuadSectorCodeMapKeepsLastGoodOnError §GAP-B：读库失败保留上次好值，且失败也限速。
//
// 一次瞬时抖动（库被关/被锁）不该让因子空一整天；同时失败也必须推进重试时刻，
// 否则每笔票都会去打一次库。
// English: a transient read failure keeps the last good table (and still rate-limits retries).
func TestQuadSectorCodeMapKeepsLastGoodOnError(t *testing.T) {
	dir := t.TempDir()
	livePath := filepath.Join(dir, "live.db")
	broken, err := store.Open(livePath)
	if err != nil {
		t.Fatalf("open live store: %v", err)
	}
	// 先取一份"上次好值"，再把库关掉模拟读失败。
	e := &Engine{realStore: broken}
	e.flowMoneyMu.Lock()
	e.quadSectorMap = map[string]string{"600580": "电网设备"}
	e.quadSectorAt = time.Time{} // 远早于 TTL：下一次调用一定会尝试读库
	e.flowMoneyMu.Unlock()
	broken.Close()

	if m := e.quadSectorCodeMap(); m["600580"] != "电网设备" {
		t.Fatalf("读库失败必须保留上次好值，got %v", m)
	}
	// 失败也要推进重试时刻：紧接着再调一次，仍是缓存值且不重打库（这里只需断言表还在）。
	if m := e.quadSectorCodeMap(); m["600580"] != "电网设备" {
		t.Fatalf("连续失败也不许把表清空，got %v", m)
	}
}
