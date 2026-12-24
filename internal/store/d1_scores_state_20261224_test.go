// d1_scores_state_20261224_test.go — §NSHAPE-EVENT-QUANT D1 state 列迁移/读写测试。
package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestD1ScoresStateColumnAndOnDate(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	// state 列已由 migrate 建好：写入 scored / pending 两行并覆盖更新。
	if err := db.UpsertD1Scores("2026-12-24", []D1ScoreRow{
		{Code: "600000", Score: 30, Reason: "ok", Level: "个股", State: "scored"},
		{Code: "600001", Score: 0, Reason: "llm_retry", State: "pending"},
		{Code: "600002", Score: 12}, // 空 State 必须按 scored 落库
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	row, ok, err := db.D1ScoreOnDate("600001", "2026-12-24")
	if err != nil || !ok {
		t.Fatalf("读 pending 行失败: ok=%v err=%v", ok, err)
	}
	if row.State != "pending" || row.Score != 0 || row.Reason != "llm_retry" {
		t.Fatalf("pending 行读回不对: %+v", row)
	}
	row2, ok, err := db.D1ScoreOnDate("600002", "2026-12-24")
	if err != nil || !ok || row2.State != "scored" {
		t.Fatalf("空 state 应按 scored 读回: %+v ok=%v err=%v", row2, ok, err)
	}
	// 覆盖更新：同 (date, code) 改 pending→scored。
	if err := db.UpsertD1Scores("2026-12-24", []D1ScoreRow{{Code: "600001", Score: 25, State: "scored"}}); err != nil {
		t.Fatalf("覆盖 upsert: %v", err)
	}
	row3, ok, _ := db.D1ScoreOnDate("600001", "2026-12-24")
	if !ok || row3.State != "scored" || row3.Score != 25 {
		t.Fatalf("覆盖后应为 scored/25: %+v", row3)
	}
	// 当日精确：另一日查询不得命中（绝不回退到历史日期行）。
	if _, ok, err := db.D1ScoreOnDate("600001", "2026-12-25"); err != nil || ok {
		t.Fatalf("非当日查询不应命中: ok=%v err=%v", ok, err)
	}
	// created_at 为北京时间格式（YYYY-MM-DD HH:MM:SS）。
	var createdAt string
	if err := db.db.QueryRow(`SELECT created_at FROM d1_scores WHERE date=? AND code=?`, "2026-12-24", "600001").Scan(&createdAt); err != nil {
		t.Fatal(err)
	}
	if len(createdAt) != 19 {
		t.Fatalf("created_at 格式异常: %q", createdAt)
	}
}

// 旧库升级：仅有旧 7 列的 d1_scores 在 Open 后必须补出 state 列，旧行默认 scored（可读回）。
func TestD1ScoresOldSchemaMigrationDefaultsScored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE d1_scores (
		date TEXT NOT NULL,
		code TEXT NOT NULL,
		score REAL NOT NULL DEFAULT 0,
		blocked INTEGER NOT NULL DEFAULT 0,
		reason TEXT DEFAULT '',
		created_at TEXT NOT NULL,
		level TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (date, code))`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO d1_scores(date,code,score,blocked,reason,created_at,level)
		VALUES ('2026-12-01','600000',18,0,'旧行','2026-12-01 10:00:00','个股')`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	// Open 跑迁移（补 state 列），再开一次验幂等。
	for i := 0; i < 2; i++ {
		db, err := Open(path)
		if err != nil {
			t.Fatalf("Open #%d: %v", i, err)
		}
		row, ok, err := db.D1ScoreOnDate("600000", "2026-12-01")
		if err != nil || !ok {
			t.Fatalf("旧行读回失败: ok=%v err=%v", ok, err)
		}
		if row.State != "scored" || row.Score != 18 || row.Level != "个股" {
			t.Fatalf("旧行升级后应为 scored/18/个股: %+v", row)
		}
		db.Close()
	}
}
