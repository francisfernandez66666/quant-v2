// asset_class_20261202_test.go — §POSITION-LAYER B2（2026-12-02）持仓资产类别列。
//
// 三步都要成立（§288 ⑨）：
//  1. 新库建表就带 `asset_class`，默认 `a_share`（存量行零迁移）；
//  2. 老库（本列落地前建的 real_positions）Open 时幂等补列，主键仍是 (ts_code, user_id)；
//  3. 归档表是列面快照，比主表旧一列时先补列再搬运——否则 `INSERT ... SELECT *, ?` 列数不齐、
//     老库会在 Open 阶段直接装不起来（那不是"少一列"，是服务起不来）。
//
// English: B2 — asset_class column exists with a_share default on fresh DBs, is added
// idempotently on legacy DBs (PK unchanged), and a stale archive table gets the column
// backfilled before the archive-and-remove copy runs.
package store

import "testing"

// TestAssetClassColumnDefault 新库建表即带列，插入的存量形态行读到 a_share。
func TestAssetClassColumnDefault(t *testing.T) {
	db := testDB(t)
	if _, err := db.db.Exec(`INSERT INTO real_positions
		(ts_code, name, qty, cost_price, amount, highest_price, strategy, signal_id, updated_at, user_id)
		VALUES ('600000.SH','浦发',100,12,1200,13,'recon','','2026-12-02 10:00:00','u1')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	var cls string
	if err := db.db.QueryRow(`SELECT asset_class FROM real_positions WHERE ts_code='600000.SH' AND user_id='u1'`).Scan(&cls); err != nil {
		t.Fatalf("read asset_class: %v", err)
	}
	if cls != "a_share" {
		t.Fatalf("默认资产类别应为 a_share，实得 %q", cls)
	}
}

// TestAssetClassPKUnchanged B2 明确要求主键不变（1:N 下每账号一本，资产类别只是行属性）。
func TestAssetClassPKUnchanged(t *testing.T) {
	db := testDB(t)
	cols, err := db.tableHasPKColumns("real_positions")
	if err != nil {
		t.Fatalf("pk: %v", err)
	}
	if len(cols) != 2 || cols[0] != "ts_code" || cols[1] != "user_id" {
		t.Fatalf("real_positions 主键被改动: %v", cols)
	}
}

// TestAssetClassMigrationIdempotent 老库补列幂等：同一列重复迁移不报错、值不被改写。
func TestAssetClassMigrationIdempotent(t *testing.T) {
	db := testDB(t)
	// 模拟"本列落地前的库"：删列不可行（SQLite 旧版本限制），改为直接再跑一次迁移原语。
	has, err := db.hasColumn("real_positions", "asset_class")
	if err != nil || !has {
		t.Fatalf("列应已存在: has=%v err=%v", has, err)
	}
	if _, err := db.db.Exec(`ALTER TABLE real_positions ADD COLUMN asset_class TEXT NOT NULL DEFAULT 'a_share'`); err == nil {
		t.Fatal("重复 ALTER 应该报错（迁移靠 hasColumn 拦住，不靠 IF NOT EXISTS）")
	}
	// 迁移入口必须能重复执行且不产生第二个列/不改值。
	if err := db.migrate(); err != nil {
		t.Fatalf("第二次 migrate 失败: %v", err)
	}
	var n int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('real_positions') WHERE name='asset_class'`).Scan(&n); err != nil {
		t.Fatalf("count column: %v", err)
	}
	if n != 1 {
		t.Fatalf("asset_class 列应恰好一个，实得 %d", n)
	}
}

// TestArchiveStaleArchiveTableGetsColumn 归档表比主表旧一列时先补列再搬运。
// 复现路径：老库曾经归档过一次（归档表是当时的列面快照，没有 asset_class），
// 之后主表长出新列，再归档一次——不补列就是 INSERT 列数不齐、Open 失败。
func TestArchiveStaleArchiveTableGetsColumn(t *testing.T) {
	db := testDB(t)
	// 造一份"老形态"归档表：列面 = 主表去掉 asset_class，再加 archived_at。
	if _, err := db.db.Exec(`CREATE TABLE real_positions_global_archive AS
		SELECT ts_code, name, qty, cost_price, amount, highest_price, strategy, signal_id, updated_at, user_id,
		       '' AS archived_at FROM real_positions WHERE 0`); err != nil {
		t.Fatalf("create stale archive: %v", err)
	}
	if _, err := db.db.Exec(`INSERT INTO real_positions
		(ts_code, name, qty, cost_price, amount, highest_price, strategy, signal_id, updated_at, user_id)
		VALUES ('000520.SZ','长运',100,5,500,6,'recon','','2026-12-02 08:52:00','')`); err != nil {
		t.Fatalf("seed global row: %v", err)
	}
	n, err := db.ArchiveLegacyGlobalPositions()
	if err != nil {
		t.Fatalf("归档应成功（先补列再搬运）: %v", err)
	}
	if n != 1 {
		t.Fatalf("应留档 1 行, got %d", n)
	}
	var cls string
	if err := db.db.QueryRow(`SELECT asset_class FROM real_positions_global_archive WHERE ts_code='000520.SZ'`).Scan(&cls); err != nil {
		t.Fatalf("read archived asset_class: %v", err)
	}
	if cls != "a_share" {
		t.Fatalf("归档行资产类别应为 a_share，实得 %q", cls)
	}
}
