package store

import (
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
)

// TestExecAddColumnIgnoresDuplicateColumn 锁定并发迁移补列的幂等口径：
// 同一列已被另一进程补上后，重复 ALTER 报 duplicate column 必须当作成功。
func TestExecAddColumnIgnoresDuplicateColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "race_col.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE race_cols (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create race_cols: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	ddl := `ALTER TABLE race_cols ADD COLUMN note TEXT NOT NULL DEFAULT ''`
	if _, err := db.db.Exec(ddl); err != nil {
		t.Fatalf("首次补列: %v", err)
	}
	if err := db.execAddColumn(ddl); err != nil {
		t.Fatalf("重复补列应视为幂等成功: %v", err)
	}
	if isDuplicateColumnErr(errString("no such table: race_cols")) {
		t.Fatalf("无关错误不得被误判为 duplicate column")
	}
}

// errString 最小 error 实现，用于校验错误分类不误伤普通失败。
type errString string

func (e errString) Error() string { return string(e) }

// TestOpenConcurrentMigrationIdempotent 重现 quant 与 quant-research 同时启动打开
// 同一个 trading.db 的迁移竞态：老库缺列时并发 Open 都必须成功且列面完整。
func TestOpenConcurrentMigrationIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy_candidates.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE research_candidates (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		created_at TEXT NOT NULL,
		kind TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'proposed',
		factors TEXT,
		weights TEXT,
		metric REAL,
		ic_mean REAL,
		ir REAL,
		avg_excess REAL,
		horizon INTEGER,
		reason TEXT)`); err != nil {
		t.Fatalf("create legacy research_candidates: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO research_candidates(created_at,kind,status) VALUES('2026-12-26','factor','proposed')`); err != nil {
		t.Fatalf("seed legacy row: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}
	const n = 4
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			db, err := Open(path)
			if err != nil {
				errs <- err
				return
			}
			db.Close()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("并发 Open 迁移失败（duplicate column 必须幂等）: %v", err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatalf("收口 Open: %v", err)
	}
	defer db.Close()
	for _, col := range []string{"b4_skipped_events_bad_adj", "auto_decided_at", "decision_source"} {
		ok, err := db.hasColumn("research_candidates", col)
		if err != nil || !ok {
			t.Fatalf("迁移后列 %s 应存在: ok=%v err=%v", col, ok, err)
		}
	}
}
