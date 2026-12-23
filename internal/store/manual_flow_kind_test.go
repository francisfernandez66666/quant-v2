// manual_flow_kind_test.go — §MARKET-SCALE-ACCOUNT-CAP（2026-12-23）
// manual_flows.flow_kind 分类列：写入校验/落库/读取、旧表迁移幂等、历史 admin 11-11 一次性 backfill SQL。
package store

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// TestManualFlowKindStoredReadAndValidated 合法四值（含空）落库并回读；非法值与非 set_cash 带非空拒收。
func TestManualFlowKindStoredReadAndValidated(t *testing.T) {
	db := manualTestDB(t)
	uid := "u_kind"
	today := manualToday()
	if err := db.PutManualAccount(uid, 50000, true, 0, manualAsofOn(today)); err != nil {
		t.Fatalf("PutManualAccount: %v", err)
	}
	cash := 51000.0
	for _, kind := range []string{"external", "dividend", "fee", ""} {
		c := cash
		res, err := db.AdjustManualBook(uid, ManualAdjustReq{
			Op: ManualOpSetCash, Cash: &c, FlowKind: kind, AsOf: today + " 10:00:00",
		}, today)
		if err != nil {
			t.Fatalf("set_cash kind=%q: %v", kind, err)
		}
		if res.FlowKind != kind {
			t.Fatalf("结果回显 flow_kind=%q want %q", res.FlowKind, kind)
		}
		cash += 1000
	}
	// 非法值整笔拒收
	bad := 60000.0
	if _, err := db.AdjustManualBook(uid, ManualAdjustReq{
		Op: ManualOpSetCash, Cash: &bad, FlowKind: "bonus", AsOf: today + " 10:01:00",
	}, today); !errors.Is(err, ErrInvalidManualAdjust) {
		t.Fatalf("非法 flow_kind 应返回 ErrInvalidManualAdjust, got %v", err)
	}
	// 非 set_cash 带非空 flow_kind 拒收
	if _, err := db.AdjustManualBook(uid, ManualAdjustReq{
		Op: ManualOpNew, TsCode: "600000.SH", Qty: 100, Price: 10, FlowKind: "external", AsOf: today + " 10:02:00",
	}, today); !errors.Is(err, ErrInvalidManualAdjust) {
		t.Fatalf("非 set_cash 带 flow_kind 应拒收, got %v", err)
	}
	// 普通交易流水写入 flow_kind=''
	if _, err := db.AdjustManualBook(uid, ManualAdjustReq{
		Op: ManualOpNew, TsCode: "600000.SH", Qty: 100, Price: 10, AsOf: today + " 10:03:00",
	}, today); err != nil {
		t.Fatalf("new: %v", err)
	}
	flows, err := db.ManualFlowsForUser(uid, today)
	if err != nil {
		t.Fatalf("ManualFlowsForUser: %v", err)
	}
	if len(flows) != 5 {
		t.Fatalf("应落 4 条 set_cash + 1 条 new，got %d", len(flows))
	}
	wantKinds := []string{"", "", "fee", "dividend", "external"} // 倒序：new → 未分类 → fee → dividend → external
	for i, f := range flows {
		if f.FlowKind != wantKinds[i] {
			t.Fatalf("flow[%d] op=%s flow_kind=%q want %q", i, f.Op, f.FlowKind, wantKinds[i])
		}
	}
}

// TestManualFlowsMigrationAddsFlowKindIdempotently 旧库 manual_flows 无 flow_kind 列 ⇒ 惰性补列，
// 历史行默认 ”，重复调用幂等。
func TestManualFlowsMigrationAddsFlowKindIdempotently(t *testing.T) {
	db := manualTestDB(t)
	if _, err := db.db.Exec(`DROP TABLE IF EXISTS manual_flows`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`CREATE TABLE manual_flows (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id TEXT NOT NULL,
		day TEXT NOT NULL,
		ts_code TEXT NOT NULL DEFAULT '',
		op TEXT NOT NULL,
		side TEXT NOT NULL DEFAULT '',
		qty INTEGER NOT NULL DEFAULT 0,
		price REAL NOT NULL DEFAULT 0,
		amount_delta REAL NOT NULL DEFAULT 0,
		cash_after REAL NOT NULL DEFAULT 0,
		seeded_from TEXT NOT NULL DEFAULT '',
		asof TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`INSERT INTO manual_flows
		(user_id, day, ts_code, op, side, qty, price, amount_delta, cash_after, seeded_from, asof, created_at)
		VALUES ('u_old','2026-10-01','','set_cash','资金',0,0,100,200,'manual','2026-10-01 10:00:00','2026-10-01 10:00:00')`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		flows, err := db.ManualFlowsForUser("u_old", "")
		if err != nil {
			t.Fatalf("第 %d 次读取: %v", i, err)
		}
		if len(flows) != 1 || flows[0].FlowKind != "" {
			t.Fatalf("旧行应读成 flow_kind=''，got %+v", flows)
		}
	}
	has, err := db.hasColumn("manual_flows", "flow_kind")
	if err != nil || !has {
		t.Fatalf("迁移后应存在 flow_kind 列, has=%v err=%v", has, err)
	}
}

// TestBackfillAdminSetCashFlowKindSQLUnique 历史 admin 11-11 一次性 backfill SQL：
// 唯一匹配条件只改目标行；近似诱饵行不得被改；不改 real_equity_daily。
func TestBackfillAdminSetCashFlowKindSQLUnique(t *testing.T) {
	db := manualTestDB(t)
	if err := db.ensureManualBook(); err != nil {
		t.Fatal(err)
	}
	if err := db.ensureRealEquityTable(); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordEquitySnapshot("u_1785377969825355000", "2026-11-11", 100286.48); err != nil {
		t.Fatal(err)
	}
	ins := `INSERT INTO manual_flows
		(user_id, day, ts_code, op, side, qty, price, amount_delta, cash_after, seeded_from, asof, created_at, flow_kind)
		VALUES (?, '2026-11-11', '', 'set_cash', '资金', 0, 0, ?, ?, ?, '2026-11-11 10:00:00', '2026-11-11 10:00:00', '')`
	// 目标行：按生产 SQLite REAL 实际存储形态写入（-28948.09000000001），
	// 钉住 SQL 用分口径匹配、不被浮点尾差漏掉唯一行。
	if _, err := db.db.Exec(ins, "u_1785377969825355000", -28948.09000000001, 100286.48, "manual"); err != nil {
		t.Fatal(err)
	}
	// 诱饵行：不同金额/不同 seeded_from
	if _, err := db.db.Exec(ins, "u_1785377969825355000", -28948.09, 99999.00, "manual"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(ins, "u_1785377969825355000", -28948.09, 100286.48, "counter"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../../scripts/backfill_manual_flow_kind_20261223.sql")
	if err != nil {
		t.Fatalf("read backfill sql: %v", err)
	}
	sqlText := string(raw)
	if !strings.Contains(sqlText, "SET flow_kind = 'external'") {
		t.Fatalf("backfill SQL 未设置 flow_kind='external'")
	}
	if _, err := db.db.Exec(sqlText); err != nil {
		t.Fatalf("执行 backfill SQL: %v", err)
	}
	rows, err := db.db.Query(`SELECT cash_after, seeded_from, flow_kind FROM manual_flows WHERE day='2026-11-11' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var kinds []string
	for rows.Next() {
		var cash float64
		var seeded, kind string
		if err := rows.Scan(&cash, &seeded, &kind); err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, kind)
	}
	if len(kinds) != 3 || kinds[0] != "external" || kinds[1] != "" || kinds[2] != "" {
		t.Fatalf("只有目标唯一行应被分类为 external，got %v", kinds)
	}
	// real_equity_daily 数值未被改写
	var eq float64
	if err := db.db.QueryRow(`SELECT equity FROM real_equity_daily WHERE user_id='u_1785377969825355000' AND day='2026-11-11'`).Scan(&eq); err != nil {
		t.Fatal(err)
	}
	if eq != 100286.48 {
		t.Fatalf("real_equity_daily 不得被改写, got %v", eq)
	}
}
