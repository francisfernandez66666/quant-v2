// daily_volume.go —— 日线成交量读面（2026-12-03 §LOCAL-DAILY-VOL 批）。
//
// 为什么单开一条读面：个股 20 日均量是"盘中不变"的静态量，旧实现每票打一次东财 K 线
// （东财 3/s 令牌桶，12-02 单日 52,451 次限流等待），而本机 trading.db 的 daily 表
// 已有全量历史。把均量改成库内读，等于把这条外呼从"每票每 30 分钟一次"降到零。
//
// 口径（与载体/回测一致，改之前先读这三条）：
//   - vol 是**成交量（手）**，不复权也不会被复权影响，直接求均值即可；
//   - 查询上界是**不含** beforeDay（当日未收盘的 K 线不能进分母，否则"今天已经放量"
//     会把分母抬高，量比反而测不出放量）；
//   - 按交易日**升序**返回（最老在前），调用方只做均值，不依赖顺序但保持稳定形状。
//
// English: read-only daily volume accessor for the 20-day average — excludes the in-progress
// day, returns ascending (oldest first), volume in lots (no adjustment needed).
package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// RecentDailyVolumes 返回 tsCode 在 beforeDay（YYYYMMDD，**不含**）之前最近 n 个交易日的成交量（手）。
// 行数不足 n 时返回实际行数；库错误原样返回，由调用方按 fail-closed 处理。
func (d *DB) RecentDailyVolumes(tsCode, beforeDay string, n int) ([]float64, error) {
	if n <= 0 {
		return nil, nil
	}
	rows, err := d.db.Query(
		`SELECT COALESCE(vol, 0) FROM daily
		  WHERE ts_code = ? AND trade_date < ?
		  ORDER BY trade_date DESC
		  LIMIT ?`, tsCode, beforeDay, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]float64, 0, n)
	for rows.Next() {
		var v float64
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 查询按日降序取最近 n 根，这里翻成升序，避免调用方对顺序产生两种假设。
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// LatestDailyDateBefore 返回 tsCode 在 beforeDay（不含）之前**最近一根**日线的 trade_date。
//
// 为什么单开一条：stale 判据要的是"最新一根离今天几个交易日"，而 RecentDailyVolumes 只回成交量、
// 不回日期。让调用方从返回值里反推日期做不到（vol 没有日期语义），把日期塞进 vol 切片又会破坏
// "纯成交量升序"的既有契约。两条读面共用同一个上界（< beforeDay），口径天然一致。
// 空表/未知代码返回空串 + nil（"没有历史"不是"库坏了"）；库错误原样返回。
// English: latest bar date strictly before beforeDay, for the stale guard.
func (d *DB) LatestDailyDateBefore(tsCode, beforeDay string) (string, error) {
	var day string
	err := d.db.QueryRow(
		`SELECT trade_date FROM daily
		  WHERE ts_code = ? AND trade_date < ?
		  ORDER BY trade_date DESC LIMIT 1`, tsCode, beforeDay).Scan(&day)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("latest daily date %s: %w", tsCode, err)
	}
	return day, nil
}
