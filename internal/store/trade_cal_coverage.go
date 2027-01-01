// 交易日历覆盖与交易日回看（WQ4 / §493）。
package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"time"
)

// TradeDatesBefore 返回严格早于 day 的最近 n 个开市日（升序）。
// 样本不足 n 时返回实际可得条数，调用方据此判断 warmup 是否足够。
func (d *DB) TradeDatesBefore(day string, n int) ([]string, error) {
	if n <= 0 {
		return nil, nil
	}
	rows, err := d.db.Query(`SELECT cal_date FROM trade_cal
		WHERE is_open=1 AND cal_date < ? ORDER BY cal_date DESC LIMIT ?`, day, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

// TradeCalCoverage 检查 [from,to] 每个自然日是否都有 trade_cal 行（开市或休市皆算已覆盖），
// 返回缺失行数。任何缺失都意味着区间内可能漏掉开市日（日历断档），调用方应判 degraded。
func (d *DB) TradeCalCoverage(from, to string) (int, error) {
	f, err := time.Parse("20060102", from)
	if err != nil {
		return 0, fmt.Errorf("trade_cal coverage: bad from %q: %w", from, err)
	}
	t, err := time.Parse("20060102", to)
	if err != nil {
		return 0, fmt.Errorf("trade_cal coverage: bad to %q: %w", to, err)
	}
	if t.Before(f) {
		return 0, nil
	}
	days := int(t.Sub(f).Hours()/24) + 1
	var rows int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM trade_cal WHERE cal_date >= ? AND cal_date <= ?`, from, to).Scan(&rows); err != nil {
		return 0, err
	}
	if rows >= days {
		return 0, nil
	}
	return days - rows, nil
}

// TradeCalDigest 交易日历内容摘要（开市表版本分量，缓存键输入）。
func (d *DB) TradeCalDigest(from, to string) (string, error) {
	rows, err := d.db.Query(`SELECT cal_date, COALESCE(is_open,-1) FROM trade_cal
		WHERE cal_date >= ? AND cal_date <= ? ORDER BY cal_date`, from, to)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	h := sha256.New()
	for rows.Next() {
		var day string
		var open int
		if err := rows.Scan(&day, &open); err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s|%d\n", day, open)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
