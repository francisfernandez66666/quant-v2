package engine

// 本文件是 §POOL-REAL（2026-12-15）的行为腿：证明"券商真仓（live.db.real_positions）"
// 确实进了监控池 base、打分池持仓项与卖出评估的持仓腿，且这些并集动作**只读**——
// 绝不把真仓写回手动账本（report.json），也不改 real_positions 的一行一列。
//
// 为什么这些用例必须存在（缺陷形态）：券商回报只写 real_positions，而云端池的"持仓"腿
// 历来只读 report.json。少了真仓那条腿时，券商买进来的票既没有 5s 行情也没有卖出评估，
// 整条卖出链都在"缺价 continue"上静默弃权——生产实测 000995.SZ 一整天 0 条 sell-judge 行。
// 这些用例断言的是"池子里真的有它"，而不是"代码看起来调用了某个函数"。
//
// English: behavioural legs for §POOL-REAL (2026-12-15) — broker truth must reach the monitor-pool
// base, the scoring pool and both sell-evaluation sites, while the union stays read-only (never writes
// broker rows into the manual ledger and never mutates real_positions).

import (
	"bytes"
	"log"
	"strings"
	"testing"

	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/report"
	"quant-trading-v2/internal/store"
)

// poolRealDB 建一个临时 live.db（真库、真 SQL，不用 mock），随用例结束关闭。
// English: opens a throwaway live.db with the real schema; closed via t.Cleanup.
func poolRealDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(t.TempDir() + "/live.db")
	if err != nil {
		t.Fatalf("打开临时 live.db 失败: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// poolRealSeed 写入券商真仓快照（tz 形如 000995.SZ）。
// English: seeds broker positions (ts_code form, e.g. 000995.SZ).
func poolRealSeed(t *testing.T, db *store.DB, pos ...store.RealPosition) {
	t.Helper()
	if _, err := db.UpsertRealPositions(pos); err != nil {
		t.Fatalf("写入 real_positions 失败: %v", err)
	}
}

// TestSyncMonitorBaseIncludesRealPositions 监控池 base 必须并入券商真仓，且入池的是**裸 6 位码**。
// 后者是关键：Fetcher 的 baseStocks/Monitoring 都是逐项**字符串完全相等**比对，
// 若把 `000995.SZ` 原样塞进去，5s 轮询会拿带后缀的码去请求、永远取不到价（缺陷原形）。
// English: the base pool carries bare 6-digit broker codes (exact string match in Fetcher).
func TestSyncMonitorBaseIncludesRealPositions(t *testing.T) {
	db := poolRealDB(t)
	poolRealSeed(t, db,
		store.RealPosition{TsCode: "000995.SZ", Name: "皇台酒业", Qty: 6600, CostPrice: 16.8439, Amount: 111169.74, UserID: "u_a"},
		store.RealPosition{TsCode: "600000.SH", Name: "浦发银行", Qty: 500, CostPrice: 10, Amount: 5000, UserID: "u_a"},
	)
	f := data.NewFetcher(nil, nil, nil)
	e := &Engine{fetcher: f, realStore: db}
	e.SetLiveOwnerID("u_a")

	e.syncMonitorBase()

	for _, code := range []string{"000995", "600000"} {
		if !f.Monitoring(code) {
			t.Fatalf("券商真仓 %s 应已钉入 base（Monitoring=true），实际 base=%v", code, f.WatchCodes())
		}
	}
	// 负锁：带后缀的形态绝不许出现在池子里（那是"取不到价"的同义词）。
	if f.Monitoring("000995.SZ") {
		t.Fatalf("池内不许带交易所后缀，实际 base=%v", f.WatchCodes())
	}
}

// TestSyncMonitorBaseSkipsZeroQtyRealPositions 清仓后的僵尸行（qty=0）不入池：
// 它们没有可卖量，拉进池子只会白白多一份 5s 轮询与打分开销。
// English: zero-qty (already closed) broker rows are filtered out of the pool.
func TestSyncMonitorBaseSkipsZeroQtyRealPositions(t *testing.T) {
	db := poolRealDB(t)
	poolRealSeed(t, db,
		store.RealPosition{TsCode: "000995.SZ", Name: "皇台酒业", Qty: 0, CostPrice: 16.8439, UserID: "u_a"},
		store.RealPosition{TsCode: "600000.SH", Name: "浦发银行", Qty: 500, CostPrice: 10, Amount: 5000, UserID: "u_a"},
	)
	f := data.NewFetcher(nil, nil, nil)
	e := &Engine{fetcher: f, realStore: db}
	e.SetLiveOwnerID("u_a")

	e.syncMonitorBase()

	if f.Monitoring("000995") {
		t.Fatalf("qty=0 的真仓行不应入池，实际 base=%v", f.WatchCodes())
	}
	if !f.Monitoring("600000") {
		t.Fatalf("qty>0 的真仓行必须入池，实际 base=%v", f.WatchCodes())
	}
}

// TestSyncMonitorBaseRealPositionsNilStoreSafe 未装配实盘账本（无物理机的账号 / 单测直构）
// 不是错误：真仓腿静默跳过，其余三条腿照旧构建，不 panic、不刷失败日志。
// English: a nil real store is a normal shape — the broker leg is skipped silently.
func TestSyncMonitorBaseRealPositionsNilStoreSafe(t *testing.T) {
	f := data.NewFetcher(nil, nil, nil)
	e := &Engine{fetcher: f} // realStore 故意留 nil
	e.SetPaperHeldCodesFn(func() []string { return []string{"600096"} })

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	e.syncMonitorBase()
	log.SetOutput(old)

	if !f.Monitoring("600096") {
		t.Fatalf("真仓腿缺席时其余腿仍须构建 base，实际 base=%v", f.WatchCodes())
	}
	if strings.Contains(buf.String(), "§POOL-REAL") {
		t.Fatalf("未装配账本不该打失败日志（会每轮刷屏），实际日志=%q", buf.String())
	}
}

// TestSyncMonitorBaseRealPositionsUIDIsolation 真仓腿按**实盘归属账号**取数：
// 别人的持仓不进本引擎的池子，而遗留全局行（user_id=”）按既有口径照常可见。
// English: the broker leg is scoped to the live owner; another account's rows stay out.
func TestSyncMonitorBaseRealPositionsUIDIsolation(t *testing.T) {
	db := poolRealDB(t)
	poolRealSeed(t, db,
		store.RealPosition{TsCode: "000001.SZ", Name: "平安银行", Qty: 100, UserID: "u_a"},
		store.RealPosition{TsCode: "000002.SZ", Name: "万科A", Qty: 100, UserID: "u_b"},
		store.RealPosition{TsCode: "000003.SZ", Name: "国农科技", Qty: 100, UserID: ""},
	)
	f := data.NewFetcher(nil, nil, nil)
	e := &Engine{fetcher: f, realStore: db}
	e.SetLiveOwnerID("u_a")

	e.syncMonitorBase()

	if !f.Monitoring("000001") {
		t.Fatalf("本账号真仓应入池，实际 base=%v", f.WatchCodes())
	}
	if !f.Monitoring("000003") {
		t.Fatalf("遗留全局行（user_id=''）按既有口径应可见，实际 base=%v", f.WatchCodes())
	}
	if f.Monitoring("000002") {
		t.Fatalf("他人账号真仓不许混入本引擎池子，实际 base=%v", f.WatchCodes())
	}
}

// TestScoreCyclePoolIncludesRealPositions 打分池的构造路径（mergeCodes(持仓腿, 自选)）
// 必须带上券商真仓：这是"真仓票参与买入打分"（owner §9 裁决二）的落点。
// 不驱动整轮 scoreCycle（它被 data.IsActiveSession 时段门禁拦住、且没有注入钩子），
// 直接走同一条池构造表达式，断言池里同时有手动账本、真仓与自选。
// English: the scoring pool construction (held leg ∪ watchlist) carries broker truth.
func TestScoreCyclePoolIncludesRealPositions(t *testing.T) {
	db := poolRealDB(t)
	poolRealSeed(t, db,
		store.RealPosition{TsCode: "000995.SZ", Name: "皇台酒业", Qty: 6600, UserID: "u_a"},
	)
	e := &Engine{realStore: db}
	// 手动账本腿按 e.userID 过滤（既有 §P1-2 口径），真仓腿由 liveOwner 归属；生产上两者同值。
	e.userID = "u_a"
	e.SetLiveOwnerID("u_a")
	e.rpt = report.NewFromLogs([]report.ExecLog{
		{Code: "000001", Status: "持仓中", UserID: "u_a"},
	})

	pool := mergeCodes(e.heldWithRealPositions(), []string{"300750"})

	got := make(map[string]bool, len(pool))
	for _, c := range pool {
		got[c] = true
	}
	for _, want := range []string{"000001", "000995", "300750"} {
		if !got[want] {
			t.Fatalf("打分池应含 %s（手动账本∪真仓∪自选），实际 pool=%v", want, pool)
		}
	}
}

// TestEvaluatePositionsIncludeRealPositions 卖出评估两个调用点共用 heldWithRealPositions：
// 这里同时验证「真仓在、手动账本在」与「按账号过滤生效」两种形态。
// English: the single sell-evaluation held leg includes broker truth and honours account scoping.
func TestEvaluatePositionsIncludeRealPositions(t *testing.T) {
	db := poolRealDB(t)
	poolRealSeed(t, db,
		store.RealPosition{TsCode: "000995.SZ", Name: "皇台酒业", Qty: 6600, UserID: "u_a"},
		store.RealPosition{TsCode: "600519.SH", Name: "贵州茅台", Qty: 100, UserID: "u_b"},
	)
	e := &Engine{realStore: db}
	// 手动账本腿按 e.userID 过滤、真仓腿按 liveOwner 归属——本条要验"按账号过滤"，
	// 两处都得钉到 u_a（生产上二者同值，单测里必须分别设置，否则读的是全账号口径）。
	// English: the manual-book leg filters by e.userID while broker truth is scoped by liveOwner;
	// both are pinned here so the assertion really tests per-account scoping.
	e.userID = "u_a"
	e.SetLiveOwnerID("u_a")
	e.rpt = report.NewFromLogs([]report.ExecLog{
		{Code: "000001", Status: "持仓中", UserID: "u_a"},
		{Code: "000002", Status: "持仓中", UserID: "u_b"},
	})

	got := make(map[string]bool)
	for _, c := range e.heldWithRealPositions() {
		got[c] = true
	}
	if !got["000995"] || !got["000001"] {
		t.Fatalf("卖出评估持仓腿应含本账号真仓与手动账本，实际=%v", got)
	}
	if got["600519"] || got["000002"] {
		t.Fatalf("卖出评估持仓腿不许含他人账号的持仓，实际=%v", got)
	}
}

// TestRealHeldCodesAllUnionSemantics 启动期 baseStocks 用的是全账号并集（uid=""）：
// 它必须把全局行与每个账号的真仓一起带回，且只回裸码。
// English: the all-account union used at startup returns every broker row as bare codes.
func TestRealHeldCodesAllUnionSemantics(t *testing.T) {
	db := poolRealDB(t)
	poolRealSeed(t, db,
		store.RealPosition{TsCode: "600000.SH", Name: "浦发银行", Qty: 500, UserID: "u_a"},
		store.RealPosition{TsCode: "000995.SZ", Name: "皇台酒业", Qty: 6600, UserID: "u_b"},
		store.RealPosition{TsCode: "300750.SZ", Name: "宁德时代", Qty: 100, UserID: ""},
	)

	codes, err := RealHeldCodesAll(db)
	if err != nil {
		t.Fatalf("全账号取真仓失败: %v", err)
	}
	// SQL 是 ORDER BY ts_code，期望顺序即字符串序。
	want := []string{"000995", "300750", "600000"}
	if strings.Join(codes, ",") != strings.Join(want, ",") {
		t.Fatalf("全账号真仓裸码不符：want %v got %v", want, codes)
	}
}

// TestRealHeldCodesErrorIsLogged 读失败必须留下 §POOL-REAL 日志、且不中断本轮：
// 这条腿曾经静默过一次，代价是一整天的卖出链失效，所以"看得见"本身是被测行为。
// English: a read failure is logged with §POOL-REAL and returns nil instead of aborting the round.
func TestRealHeldCodesErrorIsLogged(t *testing.T) {
	db := poolRealDB(t)
	if err := db.Close(); err != nil {
		t.Fatalf("关闭临时库失败: %v", err)
	}
	e := &Engine{realStore: db}
	e.SetLiveOwnerID("u_a")

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	codes := e.realHeldCodesForUser("u_a")
	log.SetOutput(old)

	if codes != nil {
		t.Fatalf("读失败应返回 nil（本轮按不含真仓的池算），实际 %v", codes)
	}
	if !strings.Contains(buf.String(), "§POOL-REAL") || !strings.Contains(buf.String(), "读取失败") {
		t.Fatalf("读失败必须打 §POOL-REAL 失败日志，实际日志=%q", buf.String())
	}
}

// TestRealPositionsNotWrittenIntoReport 并集是**只读**的：真仓票不许被写进手动账本
// （report.json 是"读账本写账本"的那本账，混进券商真仓会让两本账互相污染），
// real_positions 的行数在池构建前后也必须不变。
// English: the union is read-only — broker rows never leak into the manual ledger, and
// real_positions stays untouched by pool construction.
func TestRealPositionsNotWrittenIntoReport(t *testing.T) {
	db := poolRealDB(t)
	poolRealSeed(t, db,
		store.RealPosition{TsCode: "000995.SZ", Name: "皇台酒业", Qty: 6600, UserID: "u_a"},
	)
	f := data.NewFetcher(nil, nil, nil)
	rpt := report.NewFromLogs([]report.ExecLog{
		{Code: "000001", Status: "持仓中", UserID: "u_a"},
	})
	e := &Engine{fetcher: f, realStore: db, rpt: rpt}
	e.SetLiveOwnerID("u_a")

	e.syncMonitorBase()

	if got := rpt.HeldPositionCodesFor("u_a"); len(got) != 1 || got[0] != "000001" {
		t.Fatalf("手动账本不许被真仓污染，实际=%v", got)
	}
	if rpt.HasHolding("000995") {
		t.Fatalf("真仓票不许出现在手动账本里")
	}
	// 只读性：real_positions 行数不变。
	rows, err := db.RealPositions()
	if err != nil {
		t.Fatalf("回读 real_positions 失败: %v", err)
	}
	if len(rows) != 1 || rows[0].TsCode != "000995.SZ" || rows[0].Qty != 6600 {
		t.Fatalf("池构建不得改动 real_positions，实际=%+v", rows)
	}
}
