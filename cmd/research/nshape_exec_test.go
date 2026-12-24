// nshape_exec_test.go — §NSHAPE-EVENT-QUANT P2-②/P2-③（2026-12-24）只读执行质量/拥挤度研究测试。
package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/research/eventstudy"
)

const execTestDDLOrders = `CREATE TABLE orders (
	order_id TEXT, signal_id TEXT, code TEXT, side TEXT, status TEXT,
	price REAL, qty INTEGER, created_at TEXT, user_id TEXT,
	market_vwap REAL DEFAULT 0, vwap_source TEXT DEFAULT '', vwap_as_of TEXT DEFAULT '',
	signal_vwap_premium_pct REAL DEFAULT 0, timeout_sec INTEGER DEFAULT 0, intraday_t INTEGER DEFAULT 0,
	cancel_requested_at TEXT DEFAULT '', cancel_source TEXT DEFAULT '', cancel_reason TEXT DEFAULT '',
	retry_blocked INTEGER DEFAULT 0, broker_order_id TEXT DEFAULT '',
	signal_price REAL DEFAULT 0, signal_label TEXT DEFAULT '', signal_kind TEXT DEFAULT '',
	signal_price_source TEXT DEFAULT '', UNIQUE(user_id, signal_id)
)`

const execTestDDLFills = `CREATE TABLE %s (
	id INTEGER, order_id TEXT, code TEXT, side TEXT, orig_side TEXT,
	price REAL, qty INTEGER, amount REAL, traded_at TEXT, signal_id TEXT, user_id TEXT,
	fee REAL DEFAULT 0, stamp_tax REAL DEFAULT 0, serial TEXT DEFAULT '', trade_id TEXT DEFAULT '',
	market_vwap REAL DEFAULT 0, fill_vwap_premium_pct REAL DEFAULT 0, vwap_source TEXT DEFAULT '',
	vwap_as_of TEXT DEFAULT '', signal_price REAL DEFAULT 0, signal_label TEXT DEFAULT '',
	signal_kind TEXT DEFAULT '', signal_price_source TEXT DEFAULT '', signal_remark TEXT DEFAULT ''
)`

const execTestDDLMinute = `CREATE TABLE minute_klines (
	ts_code TEXT, scale INTEGER, ts TEXT, open REAL, high REAL, low REAL, close REAL, vol REAL, amount REAL,
	PRIMARY KEY (ts_code, scale, ts)
)`

const execTestDDLSignalLive = `CREATE TABLE signal_live (
	user_id TEXT NOT NULL, day TEXT NOT NULL, key TEXT NOT NULL, at TEXT NOT NULL,
	PRIMARY KEY (user_id, day, key)
)`

const execTestDDLSignalDecisions = `CREATE TABLE signal_decisions (
	user_id TEXT, day TEXT, channel TEXT, signal_id TEXT, code TEXT, strategy_key TEXT,
	at TEXT, stage TEXT, reason TEXT, pending_note TEXT
)`

func execTestOpenDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	return db
}

// execTestNewDB 在临时目录建研究库并执行全套测试 DDL（可选 minute_klines 表）。
func execTestNewDB(t *testing.T, withMinute bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "research.db")
	db := execTestOpenDB(t, path)
	defer db.Close()
	stmts := []string{
		execTestDDLOrders,
		strings.Replace(execTestDDLFills, "%s", "fills_effective", 1),
		strings.Replace(execTestDDLFills, "%s", "fills", 1),
		execTestDDLSignalLive,
		execTestDDLSignalDecisions,
	}
	if withMinute {
		stmts = append(stmts, execTestDDLMinute)
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("ddl failed: %v\n%s", err, s)
		}
	}
	return path
}

func execTestExec(t *testing.T, db *sql.DB, q string, args ...interface{}) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("exec failed: %v\n%s", err, q)
	}
}

func execTestAddOrder(t *testing.T, db *sql.DB, orderID, signalID, code, side, price, qty, createdAt, userID, sigPrice, label, kind string) {
	t.Helper()
	execTestExec(t, db, `INSERT INTO orders (order_id, signal_id, code, side, status, price, qty, created_at, user_id, signal_price, signal_label, signal_kind)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, orderID, signalID, code, side, "已成", price, qty, createdAt, userID, sigPrice, label, kind)
}

func execTestAddFill(t *testing.T, db *sql.DB, table string, id int, orderID, signalID, code, side string, price float64, qty int, tradedAt, userID, tradeID string, sigPrice float64, label, kind string) {
	t.Helper()
	execTestExec(t, db, `INSERT INTO `+table+` (id, order_id, signal_id, code, side, price, qty, amount, traded_at, user_id, trade_id, signal_price, signal_label, signal_kind)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, orderID, signalID, code, side, price, qty, price*float64(qty), tradedAt, userID, tradeID, sigPrice, label, kind)
}

func execTestAddMinute(t *testing.T, db *sql.DB, tsCode string, scale int, ts string, vol, amount float64) {
	t.Helper()
	execTestExec(t, db, `INSERT INTO minute_klines (ts_code, scale, ts, open, high, low, close, vol, amount)
		VALUES (?,?,?,?,?,?,?,?,?)`, tsCode, scale, ts, 10, 10, 10, 10, vol, amount)
}

func execTestSHA256(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read db: %v", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// execTestRowCounts 以只读连接统计指定表的行数，用于只读不写库断言。
func execTestRowCounts(t *testing.T, path string, tables []string) map[string]int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatalf("open ro: %v", err)
	}
	defer db.Close()
	out := map[string]int{}
	for _, tbl := range tables {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + tbl).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", tbl, err)
		}
		out[tbl] = n
	}
	return out
}

func execTestReadReport(t *testing.T, path string) map[string]interface{} {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read report %s: %v", path, err)
	}
	var m map[string]interface{}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal report: %v\n%s", err, string(b))
	}
	return m
}

func execTestMap(t *testing.T, v interface{}, key string) map[string]interface{} {
	t.Helper()
	m, ok := v.(map[string]interface{})
	if !ok {
		t.Fatalf("expected object for %s, got %T", key, v)
	}
	return m
}

func TestNShapeExecReadOnlyAndSchema(t *testing.T) {
	dbPath := execTestNewDB(t, true)
	db := execTestOpenDB(t, dbPath)
	execTestAddOrder(t, db, "o1", "buy:600000:n_shape:20261201", "600000.SH", "买入", "10.2", "1000", "2026-12-01 09:35:00", "u1", "10.0", "", "buy_strategy")
	execTestAddOrder(t, db, "o2", "ext:20261201:o2", "600000.SH", "买入", "10.0", "1000", "2026-12-01 09:36:00", "u1", "0", "N形·买入", "buy_strategy")
	execTestAddOrder(t, db, "o3", "ext:20261201:o3", "600001.SH", "买入", "9.0", "100", "2026-12-01 09:37:00", "u1", "9.0", "", "")
	execTestAddOrder(t, db, "o4", "buy:600002:n_shape:20261201", "600000.SH", "卖出", "10.3", "100", "2026-12-01 09:38:00", "u1", "10.0", "", "buy_strategy")
	execTestAddFill(t, db, "fills_effective", 1, "o1", "buy:600000:n_shape:20261201", "600000.SH", "买入", 10.2, 800, "2026-12-01 09:35:05", "u1", "t1", 10.0, "", "buy_strategy")
	execTestAddFill(t, db, "fills_effective", 2, "o2", "", "600000.SH", "买入", 10.0, 1000, "2026-12-01 09:36:02", "u1", "t2", 0, "N形·买入", "buy_strategy")
	execTestAddMinute(t, db, "600000.SH", 5, "2026-12-01 09:30:00", 1000, 10000)
	execTestAddMinute(t, db, "600000.SH", 5, "2026-12-01 09:35:00", 1000, 10200)
	execTestExec(t, db, `INSERT INTO signal_live (user_id, day, key, at) VALUES (?,?,?,?)`,
		"u1", "20261201", "buy:600000:n_shape:20261201", "2026-12-01T09:34:55+08:00")
	execTestExec(t, db, `INSERT INTO signal_decisions (user_id, day, channel, signal_id, code, strategy_key, at, stage)
		VALUES (?,?,?,?,?,?,?,?)`, "u1", "20261201", "live", "buy:600000:n_shape:20261201", "600000", "n_shape", "2026-12-01 09:34:55", "placed")
	db.Close()

	tables := []string{"orders", "fills_effective", "minute_klines", "signal_live", "signal_decisions"}
	beforeSum := execTestSHA256(t, dbPath)
	beforeRows := execTestRowCounts(t, dbPath, tables)
	out := t.TempDir()
	path, err := runNShapeExec([]string{"--research-db", dbPath, "--out", out, "--min-samples", "1", "--to", "2026-12-01"})
	if err != nil {
		t.Fatalf("runNShapeExec: %v", err)
	}
	afterSum := execTestSHA256(t, dbPath)
	afterRows := execTestRowCounts(t, dbPath, tables)
	if beforeSum != afterSum {
		t.Fatalf("只读命令改变了 DB 字节: %s -> %s", beforeSum, afterSum)
	}
	for _, tbl := range tables {
		if beforeRows[tbl] != afterRows[tbl] {
			t.Fatalf("只读命令改变了行数 %s: %d -> %d", tbl, beforeRows[tbl], afterRows[tbl])
		}
	}
	if filepath.Base(path) != "n_shape_exec_20261201.json" {
		t.Fatalf("产物文件名不符: %s", path)
	}
	rep := execTestReadReport(t, path)
	if rep["applied"] != false || rep["strategy"] != "n_shape" {
		t.Fatalf("applied/strategy 不符: applied=%v strategy=%v", rep["applied"], rep["strategy"])
	}
	if rep["from"] != "2026-12-01" || rep["to"] != "2026-12-01" {
		t.Fatalf("from/to 应为实际样本边界: %v ~ %v", rep["from"], rep["to"])
	}
	src := execTestMap(t, rep["sources"], "sources")
	if src["research_db"] != dbPath || src["live_db"] != dbPath {
		t.Fatalf("sources 路径不符: %v", src)
	}
	if bl, ok := src["box_log"].([]interface{}); !ok || len(bl) != 0 {
		t.Fatalf("sources.box_log 应为空数组: %v", src["box_log"])
	}
	if int(src["orders_read"].(float64)) != 3 {
		t.Fatalf("orders_read 应为 3 笔买单: %v", src["orders_read"])
	}
	miss := execTestMap(t, rep["missing"], "missing")
	if miss["orders_table"] != false || miss["fills_table"] != false || miss["minute_klines_table"] != false {
		t.Fatalf("缺表标记应全 false: %v", miss)
	}
	if int(miss["signal_price_missing_fills"].(float64)) != 1 {
		t.Fatalf("缺 signal_price 成交应计 1: %v", miss["signal_price_missing_fills"])
	}
	if miss["box_log_absent"] != true {
		t.Fatalf("未传 --box-log 应 box_log_absent=true: %v", miss)
	}
	vp := execTestMap(t, rep["vwap_pullback"], "vwap_pullback")
	if int(vp["orders_total"].(float64)) != 2 || int(vp["filled_orders"].(float64)) != 2 {
		t.Fatalf("n_shape 买委托应为 2 笔且均成交（ext 无标签不命中、N形·买入 可归因）: %v", vp)
	}
	if p, ok := vp["fill_probability"].(float64); !ok || math.Abs(p-1.0) > 1e-9 {
		t.Fatalf("fill_probability 应为 1.0: %v", vp["fill_probability"])
	}
	bc := execTestMap(t, rep["buy_confirm"], "buy_confirm")
	sl := execTestMap(t, bc["slippage_bps"], "slippage_bps")
	if int(sl["n"].(float64)) != 1 || int(sl["skipped"].(float64)) != 1 {
		t.Fatalf("滑点应 n=1 skipped=1（缺信号价不伪造 0bp）: %v", sl)
	}
	lat := execTestMap(t, bc["order_fill_latency_s"], "order_fill_latency_s")
	if int(lat["n"].(float64)) < 1 {
		t.Fatalf("延迟应有样本: %v", lat)
	}
	cg := execTestMap(t, rep["chase_guard"], "chase_guard")
	if cg["source"] != "absent" || cg["missed_rate"] != nil {
		t.Fatalf("未传 --box-log 应 source=absent missed_rate=null: %v", cg)
	}
	crowd := execTestMap(t, rep["crowding"], "crowding")
	if crowd["proxy"] != true || int(crowd["unattributed_orders"].(float64)) != 1 {
		t.Fatalf("crowding proxy/unattributed_orders 不符: %v", crowd)
	}
	if _, ok := rep["proposed_params"].(map[string]interface{}); !ok {
		t.Fatalf("proposed_params 必须是对象: %T", rep["proposed_params"])
	}
	if notes, ok := rep["notes"].([]interface{}); !ok || len(notes) == 0 {
		t.Fatalf("notes 应非空: %v", rep["notes"])
	}
}

func TestNShapeExecFillProbabilityAndBuckets(t *testing.T) {
	// 纯函数 golden：两桶累计 amount/vol = (1000+1020)/(100+100) = 10.1。
	rows := []execMinuteRow{
		{Ts: "2026-12-01 09:30:00", Vol: 100, Amount: 1000},
		{Ts: "2026-12-01 09:35:00", Vol: 100, Amount: 1020},
	}
	vwap, ok := execVWAPAtOrder("2026-12-01 09:36:00", rows)
	if !ok || math.Abs(vwap-10.1) > 1e-9 {
		t.Fatalf("VWAP golden 应为 10.1，实得 %v ok=%v", vwap, ok)
	}
	gap, ok := eventstudy.VWAPGapBps(10.2, vwap)
	if !ok || math.Abs(gap-((10.2-10.1)/10.1*1e4)) > 1e-9 {
		t.Fatalf("gap golden 不符: %v ok=%v", gap, ok)
	}

	dbPath := execTestNewDB(t, true)
	db := execTestOpenDB(t, dbPath)
	execTestAddOrder(t, db, "o1", "buy:600000:n_shape:20261201", "600000.SH", "买入", "10.2", "1000", "2026-12-01 09:36:00", "u1", "10.0", "", "buy_strategy")
	execTestAddOrder(t, db, "o2", "buy:600001:n_shape:20261201", "600001.SH", "买入", "9.8", "1000", "2026-12-01 09:37:00", "u1", "9.8", "", "buy_strategy")
	execTestAddFill(t, db, "fills_effective", 1, "o1", "buy:600000:n_shape:20261201", "600000.SH", "买入", 10.2, 1000, "2026-12-01 09:36:05", "u1", "t1", 10.0, "", "buy_strategy")
	execTestAddMinute(t, db, "600000.SH", 5, "2026-12-01 09:30:00", 100, 1000)
	execTestAddMinute(t, db, "600000.SH", 5, "2026-12-01 09:35:00", 100, 1020)
	db.Close()

	out := t.TempDir()
	path, err := runNShapeExec([]string{"--research-db", dbPath, "--out", out, "--min-samples", "1", "--to", "2026-12-01"})
	if err != nil {
		t.Fatalf("runNShapeExec: %v", err)
	}
	rep := execTestReadReport(t, path)
	vp := execTestMap(t, rep["vwap_pullback"], "vwap_pullback")
	if int(vp["orders_total"].(float64)) != 2 || int(vp["filled_orders"].(float64)) != 1 {
		t.Fatalf("应为 2 笔委托 1 笔成交: %v", vp)
	}
	if p, ok := vp["fill_probability"].(float64); !ok || math.Abs(p-0.5) > 1e-9 {
		t.Fatalf("fill_probability 应为 0.5: %v", vp["fill_probability"])
	}
	miss := execTestMap(t, rep["missing"], "missing")
	if int(miss["vwap_uncovered_orders"].(float64)) != 1 {
		t.Fatalf("600001 无分钟行应计 uncovered=1: %v", miss["vwap_uncovered_orders"])
	}
	gb := vp["by_gap_bucket"].([]interface{})
	if len(gb) != 5 {
		t.Fatalf("gap 桶应为 5 个: %d", len(gb))
	}
	foundGE0 := false
	for _, item := range gb {
		b := item.(map[string]interface{})
		if b["bucket"] == ">=0bps" {
			foundGE0 = true
			if int(b["orders"].(float64)) != 1 || int(b["filled"].(float64)) != 1 {
				t.Fatalf(">=0bps 桶应为 1/1: %v", b)
			}
			if p, ok := b["fill_probability"].(float64); !ok || math.Abs(p-1.0) > 1e-9 {
				t.Fatalf(">=0bps fill_probability 应为 1.0: %v", b)
			}
		}
	}
	if !foundGE0 {
		t.Fatalf("缺少 >=0bps 桶: %v", gb)
	}

	// 默认 min_samples=200：桶样本不足 ⇒ 桶 fill_probability=null 且不产 proposed_params。
	out2 := t.TempDir()
	path2, err := runNShapeExec([]string{"--research-db", dbPath, "--out", out2, "--to", "2026-12-01"})
	if err != nil {
		t.Fatalf("runNShapeExec default min-samples: %v", err)
	}
	rep2 := execTestReadReport(t, path2)
	vp2 := execTestMap(t, rep2["vwap_pullback"], "vwap_pullback")
	for _, item := range vp2["by_gap_bucket"].([]interface{}) {
		b := item.(map[string]interface{})
		if b["sample_ok"] != false || b["fill_probability"] != nil {
			t.Fatalf("样本不足桶应 sample_ok=false 且 fill_probability=null: %v", b)
		}
	}
	prop2 := execTestMap(t, rep2["proposed_params"], "proposed_params")
	if len(prop2) != 0 {
		t.Fatalf("样本不足 proposed_params 应为空: %v", prop2)
	}

	// 缺 minute_klines 表：降级标记、uncovered 记全量、gap 桶全空且不产建议。
	dbPath2 := execTestNewDB(t, false)
	db2 := execTestOpenDB(t, dbPath2)
	execTestAddOrder(t, db2, "o1", "buy:600000:n_shape:20261201", "600000.SH", "买入", "10.2", "1000", "2026-12-01 09:36:00", "u1", "10.0", "", "buy_strategy")
	execTestAddOrder(t, db2, "o2", "buy:600001:n_shape:20261201", "600001.SH", "买入", "9.8", "1000", "2026-12-01 09:37:00", "u1", "9.8", "", "buy_strategy")
	execTestAddFill(t, db2, "fills_effective", 1, "o1", "buy:600000:n_shape:20261201", "600000.SH", "买入", 10.2, 1000, "2026-12-01 09:36:05", "u1", "t1", 10.0, "", "buy_strategy")
	db2.Close()
	out3 := t.TempDir()
	path3, err := runNShapeExec([]string{"--research-db", dbPath2, "--out", out3, "--to", "2026-12-01"})
	if err != nil {
		t.Fatalf("runNShapeExec missing minute: %v", err)
	}
	rep3 := execTestReadReport(t, path3)
	miss3 := execTestMap(t, rep3["missing"], "missing")
	if miss3["minute_klines_table"] != true {
		t.Fatalf("缺 minute_klines 应标 missing.minute_klines_table=true: %v", miss3)
	}
	if int(miss3["vwap_uncovered_orders"].(float64)) != 2 {
		t.Fatalf("缺 minute_klines 应 uncovered=2: %v", miss3["vwap_uncovered_orders"])
	}
	vp3 := execTestMap(t, rep3["vwap_pullback"], "vwap_pullback")
	for _, item := range vp3["by_gap_bucket"].([]interface{}) {
		b := item.(map[string]interface{})
		if int(b["orders"].(float64)) != 0 || b["fill_probability"] != nil {
			t.Fatalf("缺分钟覆盖 gap 桶应无样本且 null: %v", b)
		}
	}
	prop3 := execTestMap(t, rep3["proposed_params"], "proposed_params")
	if len(prop3) != 0 {
		t.Fatalf("缺分钟覆盖且样本不足应无 proposed_params: %v", prop3)
	}
}

// TestNShapeExecChaseGuardBoxLog 校验 --box-log 去重、跳单计数与状态词表解析。
func TestNShapeExecChaseGuardBoxLog(t *testing.T) {
	dbPath := execTestNewDB(t, true)
	logPath := filepath.Join(t.TempDir(), "strategy.log")
	content := strings.Join([]string{
		"2026-12-24 10:00:00 [STRATEGY] ns_buy_gates total=4 vwap_pullback_passed=1 confirm_rounds=2 vwap_premium=1",
		"2026-12-24 10:00:00 [STRATEGY] rule_state kind=n_shape total=3 positive=1 neutral=1 negative=0 pending=0 absent=1 not_evaluated=0 macd_present=1 macd_absent=1 macd_insufficient=1",
	}, "\n") + "\n"
	if err := os.WriteFile(logPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	path, err := runNShapeExec([]string{
		"--research-db", dbPath, "--out", out, "--to", "2026-12-01",
		"--box-log", logPath + "," + logPath,
		"--box-log=" + logPath,
	})
	if err != nil {
		t.Fatalf("runNShapeExec box-log: %v", err)
	}
	rep := execTestReadReport(t, path)
	src := execTestMap(t, rep["sources"], "sources")
	bl, ok := src["box_log"].([]interface{})
	if !ok || len(bl) != 1 {
		t.Fatalf("重复/逗号 --box-log 应去重为 1 项: %v", src["box_log"])
	}
	cg := execTestMap(t, rep["chase_guard"], "chase_guard")
	if cg["source"] != "box_log" {
		t.Fatalf("source 应为 box_log: %v", cg)
	}
	if int(cg["gate_skips_total"].(float64)) != 4 || int(cg["missed_n"].(float64)) != 1 {
		t.Fatalf("gate_skips_total/missed_n 应为 4/1: %v", cg)
	}
	if mr, ok := cg["missed_rate"].(float64); !ok || math.Abs(mr-0.25) > 1e-9 {
		t.Fatalf("missed_rate 应为 0.25: %v", cg["missed_rate"])
	}
	if int(cg["vwap_premium_n"].(float64)) != 1 {
		t.Fatalf("vwap_premium_n 应为 1: %v", cg)
	}
	if int(cg["rounds_parsed"].(float64)) != 1 {
		t.Fatalf("rounds_parsed 应为 1: %v", cg)
	}
	bs := execTestMap(t, cg["box_state"], "box_state")
	if int(bs["total"].(float64)) != 3 || int(bs["absent"].(float64)) != 1 || int(bs["macd_insufficient"].(float64)) != 1 {
		t.Fatalf("box_state 累计不符: %v", bs)
	}
	bc := execTestMap(t, rep["buy_confirm"], "buy_confirm")
	cs := execTestMap(t, bc["confirm_stages"], "confirm_stages")
	if int(cs["confirm_rounds"].(float64)) != 2 || cs["source"] != "box_log" {
		t.Fatalf("confirm_stages 不符: %v", cs)
	}

	// 不传 --box-log：计数为 0、missed_rate=null、source=absent。
	out2 := t.TempDir()
	path2, err := runNShapeExec([]string{"--research-db", dbPath, "--out", out2, "--to", "2026-12-01"})
	if err != nil {
		t.Fatal(err)
	}
	rep2 := execTestReadReport(t, path2)
	cg2 := execTestMap(t, rep2["chase_guard"], "chase_guard")
	if cg2["source"] != "absent" || int(cg2["gate_skips_total"].(float64)) != 0 || cg2["missed_rate"] != nil {
		t.Fatalf("未传 --box-log 应 source=absent / 0 / null: %v", cg2)
	}
	miss2 := execTestMap(t, rep2["missing"], "missing")
	if miss2["box_log_absent"] != true {
		t.Fatalf("未传 --box-log 应 box_log_absent=true: %v", miss2)
	}
}

func TestNShapeExecMissingTablesDegrade(t *testing.T) {
	// 空库（无任何表）：不崩、标记 missing、不伪造 0 样本。
	emptyDB := filepath.Join(t.TempDir(), "empty.db")
	if err := os.WriteFile(emptyDB, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	path, err := runNShapeExec([]string{"--research-db", emptyDB, "--out", out, "--to", "2026-12-01"})
	if err != nil {
		t.Fatalf("缺表应降级不报错: %v", err)
	}
	rep := execTestReadReport(t, path)
	if rep["applied"] != false || rep["from"] != "" || rep["to"] != "" {
		t.Fatalf("无样本 from/to 应为空且 applied=false: %v / %v / %v", rep["applied"], rep["from"], rep["to"])
	}
	miss := execTestMap(t, rep["missing"], "missing")
	if miss["orders_table"] != true || miss["fills_table"] != true || miss["minute_klines_table"] != true {
		t.Fatalf("缺表标记应全 true: %v", miss)
	}
	vp := execTestMap(t, rep["vwap_pullback"], "vwap_pullback")
	if int(vp["orders_total"].(float64)) != 0 || vp["fill_probability"] != nil {
		t.Fatalf("无委托应 total=0 且 fill_probability=null: %v", vp)
	}
	if gb, ok := vp["by_gap_bucket"].([]interface{}); !ok || len(gb) != 5 {
		t.Fatalf("无委托也应给固定 5 个 gap 桶（全 null）: %v", vp["by_gap_bucket"])
	}
	notes, _ := rep["notes"].([]interface{})
	if len(notes) == 0 {
		t.Fatalf("缺表应在 notes 说明: %v", rep["notes"])
	}
	foundNote := false
	for _, n := range notes {
		if strings.Contains(n.(string), "缺少表 orders") {
			foundNote = true
		}
	}
	if !foundNote {
		t.Fatalf("notes 应点名缺 orders: %v", notes)
	}
	crowd := execTestMap(t, rep["crowding"], "crowding")
	if bd, ok := crowd["by_day"].([]interface{}); !ok || len(bd) != 0 {
		t.Fatalf("无委托 crowding.by_day 应为空数组: %v", crowd["by_day"])
	}

	// 非法参数必须报错（不静默落盘）。
	if _, err := runNShapeExec([]string{"--out", out}); err == nil || !strings.Contains(err.Error(), "research-db") {
		t.Fatalf("缺 --research-db 应报错: %v", err)
	}
	if _, err := runNShapeExec([]string{"--research-db", filepath.Join(t.TempDir(), "nope.db")}); err == nil {
		t.Fatal("库不存在应报错")
	}
	if _, err := runNShapeExec([]string{"--research-db", emptyDB, "--from", "2026/12/01"}); err == nil || !strings.Contains(err.Error(), "--from") {
		t.Fatalf("非法 --from 应报错: %v", err)
	}
	if _, err := runNShapeExec([]string{"--research-db", emptyDB, "--to", "202612"}); err == nil || !strings.Contains(err.Error(), "--to") {
		t.Fatalf("非法 --to 应报错: %v", err)
	}
}

func TestNShapeExecTZUTCBeijingBuckets(t *testing.T) {
	t.Setenv("TZ", "UTC")
	if got, ok := eventstudy.BucketsTimeHHMM("2026-12-01T01:35:00Z"); !ok || got != "09:30-10:00" {
		t.Fatalf("TZ=UTC 下 RFC3339 01:35Z 应归北京 09:30-10:00: %q %v", got, ok)
	}
	dbPath := execTestNewDB(t, true)
	db := execTestOpenDB(t, dbPath)
	// created_at 用 UTC RFC3339：北京时间为 2026-12-01 09:35:00，交易日落 20261201。
	execTestAddOrder(t, db, "o1", "buy:600000:n_shape:20261201", "600000.SH", "买入", "10.2", "1000", "2026-12-01T01:35:00Z", "u1", "10.0", "", "buy_strategy")
	execTestAddMinute(t, db, "600000.SH", 5, "2026-12-01 09:30:00", 100, 1000)
	db.Close()
	out := t.TempDir()
	path, err := runNShapeExec([]string{"--research-db", dbPath, "--out", out, "--min-samples", "1", "--to", "2026-12-01"})
	if err != nil {
		t.Fatal(err)
	}
	rep := execTestReadReport(t, path)
	if rep["from"] != "2026-12-01" {
		t.Fatalf("TZ=UTC 下北京交易日应为 2026-12-01: %v", rep["from"])
	}
	vp := execTestMap(t, rep["vwap_pullback"], "vwap_pullback")
	byTime := vp["by_time_bucket"].([]interface{})
	if len(byTime) != 1 {
		t.Fatalf("应恰有 1 个时间桶: %v", byTime)
	}
	b := byTime[0].(map[string]interface{})
	if b["bucket"] != "09:30-10:00" || int(b["orders"].(float64)) != 1 {
		t.Fatalf("TZ=UTC 下应按北京时间归桶 09:30-10:00: %v", b)
	}
	miss := execTestMap(t, rep["missing"], "missing")
	if int(miss["vwap_uncovered_orders"].(float64)) != 0 {
		t.Fatalf("分钟覆盖应按北京时间当日匹配: %v", miss["vwap_uncovered_orders"])
	}
}

func TestNShapeExecSlippageParity(t *testing.T) {
	// 与 internal/store/tca_real.go 同式 golden：买贵为正、卖便宜为正、缺价 false。
	if v, ok := eventstudy.SlippageBps("买入", 10.2, 10.0); !ok || math.Abs(v-200.0) > 1e-9 {
		t.Fatalf("买入滑点应为 +200bp: %v %v", v, ok)
	}
	if v, ok := eventstudy.SlippageBps("卖出", 9.9, 10.0); !ok || math.Abs(v-100.0) > 1e-9 {
		t.Fatalf("卖出滑点应为 +100bp: %v %v", v, ok)
	}
	if _, ok := eventstudy.SlippageBps("买入", 10.2, 0); ok {
		t.Fatal("缺信号价应返回 false")
	}
	if _, ok := eventstudy.SlippageBps("卖出", 0, 10); ok {
		t.Fatal("缺成交价应返回 false")
	}
	if lat, ok := eventstudy.LatencySeconds("2026-12-01 09:35:00", "2026-12-01 09:35:05"); !ok || lat != 5 {
		t.Fatalf("延迟 golden 应为 5s: %v %v", lat, ok)
	}
	if _, ok := eventstudy.LatencySeconds("2026-12-01 09:35:05", "2026-12-01 09:35:00"); ok {
		t.Fatal("负延迟应跳过")
	}
	if eventstudy.MedianPtr(nil) != nil || eventstudy.P90Ptr(nil) != nil {
		t.Fatal("空样本 median/p90 应为 nil")
	}
	if v := eventstudy.MedianPtr([]float64{4, 1, 3, 2}); v == nil || *v != 2.5 {
		t.Fatalf("median golden 应为 2.5: %v", v)
	}
	ten := []float64{10, 9, 8, 7, 6, 5, 4, 3, 2, 1}
	if v := eventstudy.P90Ptr(ten); v == nil || *v != 9 {
		t.Fatalf("p90 golden 应为 9: %v", v)
	}

	// 报告口径：2 笔有信号价 + 1 笔缺信号价 ⇒ n=2, median=50, p90=200, skipped=1。
	dbPath := execTestNewDB(t, false)
	db := execTestOpenDB(t, dbPath)
	execTestAddOrder(t, db, "o1", "buy:600000:n_shape:20261201", "600000.SH", "买入", "10.2", "1000", "2026-12-01 09:35:00", "u1", "10.0", "", "buy_strategy")
	execTestAddOrder(t, db, "o2", "buy:600001:n_shape:20261201", "600001.SH", "买入", "9.9", "1000", "2026-12-01 09:35:00", "u1", "10.0", "", "buy_strategy")
	execTestAddOrder(t, db, "o3", "buy:600002:n_shape:20261201", "600002.SH", "买入", "9.9", "1000", "2026-12-01 09:35:00", "u1", "0", "", "buy_strategy")
	execTestAddFill(t, db, "fills_effective", 1, "o1", "buy:600000:n_shape:20261201", "600000.SH", "买入", 10.2, 1000, "2026-12-01 09:35:05", "u1", "t1", 10.0, "", "buy_strategy")
	execTestAddFill(t, db, "fills_effective", 2, "o2", "buy:600001:n_shape:20261201", "600001.SH", "买入", 9.9, 1000, "2026-12-01 09:35:05", "u1", "t2", 10.0, "", "buy_strategy")
	execTestAddFill(t, db, "fills_effective", 3, "o3", "buy:600002:n_shape:20261201", "600002.SH", "买入", 9.9, 1000, "2026-12-01 09:35:05", "u1", "t3", 0, "", "buy_strategy")
	db.Close()
	out := t.TempDir()
	path, err := runNShapeExec([]string{"--research-db", dbPath, "--out", out, "--to", "2026-12-01"})
	if err != nil {
		t.Fatal(err)
	}
	rep := execTestReadReport(t, path)
	bc := execTestMap(t, rep["buy_confirm"], "buy_confirm")
	sl := execTestMap(t, bc["slippage_bps"], "slippage_bps")
	if int(sl["n"].(float64)) != 2 || int(sl["skipped"].(float64)) != 1 {
		t.Fatalf("滑点 n/skipped 应为 2/1: %v", sl)
	}
	if med, ok := sl["median"].(float64); !ok || math.Abs(med-50.0) > 1e-9 {
		t.Fatalf("滑点中位数应为 50: %v", sl["median"])
	}
	if p90, ok := sl["p90"].(float64); !ok || math.Abs(p90-200.0) > 1e-9 {
		t.Fatalf("滑点 P90 应为 200: %v", sl["p90"])
	}
	lat := execTestMap(t, bc["order_fill_latency_s"], "order_fill_latency_s")
	if int(lat["n"].(float64)) != 3 || lat["median"].(float64) != 5 || lat["p90"].(float64) != 5 {
		t.Fatalf("延迟应为 3 笔 5s: %v", lat)
	}
	miss := execTestMap(t, rep["missing"], "missing")
	if int(miss["signal_price_missing_fills"].(float64)) != 1 {
		t.Fatalf("signal_price_missing_fills 应为 1: %v", miss)
	}
}

func TestNShapeExecSplitDBLiveOrdersResearchMinutes(t *testing.T) {
	// 研究库只放分钟线（生产 trading.db 形态），实盘库放 orders/fills（生产 live.db 形态）。
	resPath := filepath.Join(t.TempDir(), "trading.db")
	resDB := execTestOpenDB(t, resPath)
	execTestExec(t, resDB, execTestDDLMinute)
	execTestAddMinute(t, resDB, "600000.SH", 5, "2026-12-01 09:30:00", 1000, 10000)
	execTestAddMinute(t, resDB, "600000.SH", 5, "2026-12-01 09:35:00", 1000, 10200)
	resDB.Close()

	livePath := execTestNewDB(t, false)
	liveDB := execTestOpenDB(t, livePath)
	execTestAddOrder(t, liveDB, "o1", "buy:600000:n_shape:20261201", "600000.SH", "买入", "10.2", "1000", "2026-12-01T09:35:00+08:00", "u1", "10.0", "", "buy_strategy")
	execTestAddFill(t, liveDB, "fills_effective", 1, "o1", "buy:600000:n_shape:20261201", "600000.SH", "买入", 10.2, 800, "2026-12-01 09:35:05", "u1", "t1", 10.0, "", "buy_strategy")
	execTestExec(t, liveDB, `INSERT INTO signal_decisions (user_id, day, channel, signal_id, code, strategy_key, at, stage)
		VALUES (?,?,?,?,?,?,?,?)`, "u1", "20261201", "live", "buy:600000:n_shape:20261201", "600000", "n_shape", "2026-12-01 09:34:55", "placed")
	liveDB.Close()

	beforeRes := execTestSHA256(t, resPath)
	beforeLive := execTestSHA256(t, livePath)
	out := t.TempDir()
	path, err := runNShapeExec([]string{"--research-db", resPath, "--live-db", livePath, "--out", out, "--min-samples", "1", "--to", "2026-12-01"})
	if err != nil {
		t.Fatalf("runNShapeExec split db: %v", err)
	}
	if beforeRes != execTestSHA256(t, resPath) || beforeLive != execTestSHA256(t, livePath) {
		t.Fatal("分库只读命令不得改动任一 DB 字节")
	}
	rep := execTestReadReport(t, path)
	src := execTestMap(t, rep["sources"], "sources")
	if int(src["orders_read"].(float64)) != 1 || int(src["fills_read"].(float64)) != 1 {
		t.Fatalf("分库应读 live 的 1 单 1 成交: %v", src)
	}
	if src["research_db"] != resPath || src["live_db"] != livePath {
		t.Fatalf("sources 路径不符: %v", src)
	}
	if int(src["decisions_read"].(float64)) != 1 {
		t.Fatalf("signal_decisions 应优先 live 库读到 1 行: %v", src["decisions_read"])
	}
	miss := execTestMap(t, rep["missing"], "missing")
	if miss["orders_table"] != false || miss["fills_table"] != false || miss["minute_klines_table"] != false {
		t.Fatalf("分库缺表标记应全 false: %v", miss)
	}
	if int(miss["vwap_uncovered_orders"].(float64)) != 0 {
		t.Fatalf("minute_klines 来自研究库应覆盖 VWAP: %v", miss)
	}
	if rep["from"] != "2026-12-01" || rep["to"] != "2026-12-01" {
		t.Fatalf("from/to 应为实际样本边界: %v ~ %v", rep["from"], rep["to"])
	}
	crowd := execTestMap(t, rep["crowding"], "crowding")
	byDay := crowd["by_day"].([]interface{})
	if len(byDay) != 1 || int(byDay[0].(map[string]interface{})["n_shape_orders"].(float64)) != 1 {
		t.Fatalf("分库 crowding 应识别 live 的 n_shape 委托: %v", byDay)
	}
}

func TestNShapeExecCrowdingBlock(t *testing.T) {
	dbPath := execTestNewDB(t, false)
	db := execTestOpenDB(t, dbPath)
	execTestAddOrder(t, db, "o1", "buy:600000:dragon:20261201", "600000.SH", "买入", "10.0", "1000", "2026-12-01 09:31:00", "u1", "10.0", "", "buy_strategy")
	execTestAddOrder(t, db, "o2", "buy:600001:n_shape:20261201", "600001.SH", "买入", "20.0", "1000", "2026-12-01 09:32:00", "u1", "20.0", "", "buy_strategy")
	execTestAddOrder(t, db, "o3", "buy:600002:double_bump:20261201", "600002.SH", "买入", "30.0", "1000", "2026-12-01 09:33:00", "u1", "30.0", "", "buy_strategy")
	execTestAddOrder(t, db, "o4", "ext:20261201:o4", "600003.SH", "买入", "5.0", "1000", "2026-12-01 09:34:00", "u1", "5.0", "", "")
	execTestAddOrder(t, db, "o5", "buy:600004:momentum:20261201", "600004.SH", "买入", "8.0", "1000", "2026-12-01 09:35:00", "u1", "8.0", "", "buy_strategy")
	execTestAddFill(t, db, "fills_effective", 1, "o1", "buy:600000:dragon:20261201", "600000.SH", "买入", 10.1, 1000, "2026-12-01 09:31:05", "u1", "t1", 10.0, "", "buy_strategy")
	db.Close()
	beforeSum := execTestSHA256(t, dbPath)
	out := t.TempDir()
	path, err := runNShapeExec([]string{"--research-db", dbPath, "--out", out, "--min-samples", "1", "--to", "2026-12-01"})
	if err != nil {
		t.Fatal(err)
	}
	if beforeSum != execTestSHA256(t, dbPath) {
		t.Fatal("crowding 研究不得写库")
	}
	rep := execTestReadReport(t, path)
	if rep["applied"] != false {
		t.Fatalf("applied 必须 false: %v", rep["applied"])
	}
	crowd := execTestMap(t, rep["crowding"], "crowding")
	if crowd["proxy"] != true {
		t.Fatalf("crowding.proxy 必须 true: %v", crowd)
	}
	if int(crowd["unattributed_orders"].(float64)) != 1 {
		t.Fatalf("ext 占位未归因应计 1: %v", crowd["unattributed_orders"])
	}
	kinds := crowd["privileged_kinds"].([]interface{})
	if len(kinds) != 3 || kinds[0] != "dragon" || kinds[1] != "n_shape" || kinds[2] != "double_bump" {
		t.Fatalf("privileged_kinds 默认应为三枚特权战法: %v", kinds)
	}
	byDay := crowd["by_day"].([]interface{})
	if len(byDay) != 1 {
		t.Fatalf("应恰有 1 个 (day,bucket) 行: %v", byDay)
	}
	row := byDay[0].(map[string]interface{})
	if row["day"] != "2026-12-01" || row["time_bucket"] != "09:30-10:00" {
		t.Fatalf("crowding 行日/桶不符: %v", row)
	}
	if int(row["privileged_orders"].(float64)) != 3 || int(row["n_shape_orders"].(float64)) != 1 {
		t.Fatalf("特权单应 3 笔（dragon/n_shape/double_bump）、n_shape 1 笔: %v", row)
	}
	if share, ok := row["n_shape_share"].(float64); !ok || math.Abs(share-1.0/3.0) > 1e-9 {
		t.Fatalf("n_shape_share 应为 1/3: %v", row["n_shape_share"])
	}
	if row["sample_ok"] != true {
		t.Fatalf("min-samples=1 时 sample_ok 应 true: %v", row)
	}
	summary := crowd["summary"].([]interface{})
	if len(summary) != 1 || summary[0].(map[string]interface{})["day"] != "all" {
		t.Fatalf("summary 应含 day=all 行: %v", summary)
	}

	// 样本不足：sample_ok=false 且滑点保持 null。
	out2 := t.TempDir()
	path2, err := runNShapeExec([]string{"--research-db", dbPath, "--out", out2, "--to", "2026-12-01"})
	if err != nil {
		t.Fatal(err)
	}
	rep2 := execTestReadReport(t, path2)
	crowd2 := execTestMap(t, rep2["crowding"], "crowding")
	row2 := crowd2["by_day"].([]interface{})[0].(map[string]interface{})
	if row2["sample_ok"] != false || row2["slippage_bps"] != nil {
		t.Fatalf("样本不足应 sample_ok=false 且 slippage_bps=null: %v", row2)
	}
}
