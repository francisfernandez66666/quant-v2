// data_versions.go — 派生数据集版本注册表（§ADJ-HITHINK / §ADJ-DYN-BASIS）。
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ErrDataVersionMissing 表示指定 scope 没有有效的数据版本登记。
var ErrDataVersionMissing = errors.New("store: active data version missing")

// DataVersion data_versions 一行。
type DataVersion struct {
	Scope        string
	Version      string
	BuiltAt      string
	SourceSHA256 string
	EventsHash   string
	LastDate     string
	DetailJSON   string
	RowCount     int64
	TailSeq      int64
}

func validVersionToken(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// ActiveDataVersion 读取指定 scope 的当前版本；缺行/字段非法返回 ErrDataVersionMissing。
func (d *DB) ActiveDataVersion(scope string) (DataVersion, error) {
	var v DataVersion
	var sha, detail sql.NullString
	err := d.db.QueryRow(`SELECT scope, version, built_at, source_sha256, row_count, events_hash, tail_seq, last_date, detail_json
		FROM data_versions WHERE scope=?`, scope).Scan(
		&v.Scope, &v.Version, &v.BuiltAt, &sha, &v.RowCount, &v.EventsHash, &v.TailSeq, &v.LastDate, &detail)
	if errors.Is(err, sql.ErrNoRows) {
		return v, fmt.Errorf("%w: scope=%s", ErrDataVersionMissing, scope)
	}
	if err != nil {
		return v, err
	}
	v.SourceSHA256 = sha.String
	v.DetailJSON = detail.String
	if strings.TrimSpace(v.Version) == "" || !validVersionToken(v.Version) || strings.TrimSpace(v.BuiltAt) == "" {
		return v, fmt.Errorf("%w: scope=%s invalid version/built_at", ErrDataVersionMissing, scope)
	}
	return v, nil
}

// UpsertDataVersion 写入/更新 data_versions 行（仅供重建/增量/迁移入口）。
func (d *DB) UpsertDataVersion(v DataVersion) error {
	if strings.TrimSpace(v.Scope) == "" || !validVersionToken(v.Version) {
		return fmt.Errorf("store: invalid data version %q for scope %q", v.Version, v.Scope)
	}
	if strings.TrimSpace(v.BuiltAt) == "" {
		return fmt.Errorf("store: data version built_at required")
	}
	_, err := d.db.Exec(`INSERT INTO data_versions
		(scope, version, built_at, source_sha256, row_count, events_hash, tail_seq, last_date, detail_json)
		VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT(scope) DO UPDATE SET
			version=excluded.version, built_at=excluded.built_at, source_sha256=excluded.source_sha256,
			row_count=excluded.row_count, events_hash=excluded.events_hash, tail_seq=excluded.tail_seq,
			last_date=excluded.last_date, detail_json=excluded.detail_json`,
		v.Scope, v.Version, v.BuiltAt, nullIfEmpty(v.SourceSHA256), v.RowCount, v.EventsHash, v.TailSeq, v.LastDate, nullIfEmpty(v.DetailJSON))
	return err
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// BumpAdjTail 纯尾部追加：tail_seq++、last_date/row_count 更新；不改 version/events_hash。
func (d *DB) BumpAdjTail(scope, lastDate string, rowCount int64) error {
	res, err := d.db.Exec(`UPDATE data_versions SET tail_seq=tail_seq+1, last_date=?, row_count=?
		WHERE scope=?`, lastDate, rowCount, scope)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: scope=%s", ErrDataVersionMissing, scope)
	}
	return nil
}

// DataVersionExists 只读判断 scope 是否已登记。
func (d *DB) DataVersionExists(scope string) (bool, error) {
	var n int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM data_versions WHERE scope=?`, scope).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}
