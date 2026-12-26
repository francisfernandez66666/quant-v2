package store

import "fmt"

// schemaVersion 定义在 store.go（§141/§368 门禁按该文件字面量锁定）；这里只实现读写与自检。
// ensureSchemaVersion 读 PRAGMA user_version：旧库抬到当前；新库直接拒绝。
func (d *DB) ensureSchemaVersion() error {
	var cur int
	if err := d.db.QueryRow(`PRAGMA user_version`).Scan(&cur); err != nil {
		return fmt.Errorf("store schema version read: %w", err)
	}
	if cur > schemaVersion {
		return fmt.Errorf("store schema version %d 高于本二进制支持的 %d（拒绝旧代码开新库）", cur, schemaVersion)
	}
	if cur == schemaVersion {
		return nil
	}
	if _, err := d.db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
		return fmt.Errorf("store schema version set: %w", err)
	}
	// §W-05 自检：写完必须读回等于当前版本。放在这里而不是 migrate() 末尾——调用顺序是
	// migrate() → ensureOrderCancelColumns() → 本函数，migrate 结束时版本号还没写，放那儿必然误报。
	// 这条挡的是"PRAGMA 静默没生效"（只读库/被包装的驱动），那会让下一轮又当老库重跑迁移。
	var after int
	if err := d.db.QueryRow(`PRAGMA user_version`).Scan(&after); err != nil {
		return fmt.Errorf("store schema version verify: %w", err)
	}
	if after != schemaVersion {
		return fmt.Errorf("store schema version 写入未生效：期望 %d 实得 %d", schemaVersion, after)
	}
	return nil
}

// SchemaVersion 返回库当前 schema 版本（0=未标记/老库）。
func (d *DB) SchemaVersion() int {
	var v int
	if err := d.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return 0
	}
	return v
}
