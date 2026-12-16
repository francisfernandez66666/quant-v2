// signal_live.go — §SIGNAL-WATCH（2026-12-16）"这条信号本轮还在不在被算"的唯一登记表。
//
// 为什么不能再用 signal_decisions：那张表回答的是"这笔买入按什么定的权"，
// 只在真的走到定权链时才刷新；price<=0 / VWAP 硬过滤 / side-policy / signalctl block
// 四处的早退会让一条仍在被算的信号"停止刷新"，被误读成"信号消失"（误撤方向）。
// 本表只回答一个问题，且只有一个写入方（引擎每轮）与一个读取方（SweepOrders）。
// 只做观测，不参与定权、不参与下单。
//
// 惰性 DDL：不进集中迁移清单、不动 schemaVersion（新增独立表不改变任何既有行的读法）。
// English: the single registry for "was this signal recomputed this round". Observation
// only — never feeds sizing or order placement. Lazy DDL, no schemaVersion bump.
package store

import (
	"fmt"
	"strings"
)

// SignalLive 一条活性登记行（一条活跃信号键当日最后一次被算出的时刻）。
type SignalLive struct {
	UserID string `json:"user_id"`
	Day    string `json:"day"` // YYYYMMDD（北京时间交易日）
	Key    string `json:"key"` // 委托幂等键本身 / @chain 心跳 / bear:<纯码>
	At     string `json:"at"`  // RFC3339
}

// ensureSignalLiveTable 幂等建表（与 signal_decisions 同姿势：不做 CHECK、不加外键）。
func (d *DB) ensureSignalLiveTable() error {
	if _, err := d.db.Exec(`CREATE TABLE IF NOT EXISTS signal_live (
		user_id TEXT NOT NULL,
		day     TEXT NOT NULL,
		key     TEXT NOT NULL,
		at      TEXT NOT NULL,
		PRIMARY KEY (user_id, day, key)
	)`); err != nil {
		return fmt.Errorf("store migrate signal_live create: %w", err)
	}
	return nil
}

// TouchSignalLive 单事务批量 upsert（每轮一次调用、一次提交）。
// 同键覆盖 at（ON CONFLICT DO UPDATE），不会堆出一天几百行。
func (d *DB) TouchSignalLive(uid, day string, rows []SignalLive) error {
	if strings.TrimSpace(uid) == "" || strings.TrimSpace(day) == "" {
		return fmt.Errorf("signal live: user/day 不能为空")
	}
	if len(rows) == 0 {
		return nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ph := strings.TrimSuffix(strings.Repeat("(?,?,?,?),", len(rows)), ",")
	args := make([]any, 0, len(rows)*4)
	for _, r := range rows {
		if strings.TrimSpace(r.Key) == "" {
			return fmt.Errorf("signal live: key 不能为空")
		}
		args = append(args, uid, day, r.Key, r.At)
	}
	if _, err := tx.Exec(`INSERT INTO signal_live (user_id, day, key, at)
		VALUES `+ph+`
		ON CONFLICT(user_id, day, key) DO UPDATE SET at=excluded.at`, args...); err != nil {
		return fmt.Errorf("signal live upsert: %w", err)
	}
	return tx.Commit()
}

// SignalLiveForDay 某账号某交易日的全部活性行（at 倒序）。
func (d *DB) SignalLiveForDay(uid, day string) ([]SignalLive, error) {
	rows, err := d.db.Query(`SELECT user_id, day, key, at
		FROM signal_live WHERE user_id = ? AND day = ? ORDER BY at DESC`, uid, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SignalLive, 0, 32)
	for rows.Next() {
		var x SignalLive
		if err := rows.Scan(&x.UserID, &x.Day, &x.Key, &x.At); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// PruneSignalLive 删除早于 beforeDay（YYYYMMDD）的活性行，返回删除行数。
// 空串直接拒绝——参数缺失时宁可不清扫，绝不误删整表。
func (d *DB) PruneSignalLive(beforeDay string) (int64, error) {
	if strings.TrimSpace(beforeDay) == "" {
		return 0, nil
	}
	res, err := d.db.Exec(`DELETE FROM signal_live WHERE day < ?`, beforeDay)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
