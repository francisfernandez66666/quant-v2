// store_readonly.go §ADJ-OPS（2026-12-26）：只读 DSN 打开器（看板 CLI 专用）。
package store

import (
	"database/sql"
	"fmt"
)

// OpenReadOnlyDSN 以调用方给定的只读 DSN（mode=ro&_pragma=query_only(1)）打开既有 SQLite 文件，
// 不建目录、不跑迁移、不写任何表（§ADJ-OPS 只读看板 CLI 专用）。
// English: opens an existing SQLite DB read-only from an explicit DSN without migrations.
func OpenReadOnlyDSN(dsn string) (*DB, error) {
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store open ro: %v", err)
	}
	raw.SetMaxOpenConns(1)
	var one int
	if err := raw.QueryRow(`SELECT 1`).Scan(&one); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("store open ro: %v", err)
	}
	return &DB{db: raw}, nil
}
