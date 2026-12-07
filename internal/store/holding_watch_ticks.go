// holding_watch_ticks.go — §HUANGTAI P4（2026-12-07）持仓观测证据的落库半边。
//
// 防插针的主战场在载体规则（观察窗 + 线价单），云端/盒子这一层只留证据：
//   - 事件来自盒子普通进程 report_uplink.py 的 holdings_watch，粒度 10s（受行情源约束）；
//   - 没有行情时上行侧只发成交派生行（price_source=fill），0 值一律读成“未取到”，
//     绝不把 0 写成“今天最高价是 0”；
//   - 只落这一张观测表：不参与下单裁决、不动持仓/委托/资金、不推熔断（§OBS-GUARD）。
//
// 建表走 lazy ensure（与 trade_results/carrier_shadow 同风格），在读写入口调用，
// 不塞进 store.go 初始化链——观测腿不能因为一张新表建不出来就拖垮主库启动。
//
// English: append-only-ish observation ticks for holdings, idempotent on (user, code, ts).
package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// HoldingWatchTick 一条持仓观测行（与上行事件字段一一对应）。
type HoldingWatchTick struct {
	Code         string  `json:"code"`
	Ts           string  `json:"ts"`
	Last         float64 `json:"last"`
	Vwap         float64 `json:"vwap"`
	DayHigh      float64 `json:"day_high"`
	DayLow       float64 `json:"day_low"`
	Cost         float64 `json:"cost"`
	LineTP       float64 `json:"line_tp"`
	LineSL       float64 `json:"line_sl"`
	Qty          int     `json:"qty"`
	ConfirmState string  `json:"confirm_state"`
	PriceSource  string  `json:"price_source"`
}

// EnsureHoldingWatchTicks 惰性建表（幂等）。只在读写入口调用。
func (d *DB) EnsureHoldingWatchTicks() error {
	_, err := d.db.Exec(`CREATE TABLE IF NOT EXISTS holding_watch_ticks (
		user_id       TEXT NOT NULL,
		code          TEXT NOT NULL,
		ts            TEXT NOT NULL,
		last          REAL NOT NULL DEFAULT 0,
		vwap          REAL NOT NULL DEFAULT 0,
		day_high      REAL NOT NULL DEFAULT 0,
		day_low       REAL NOT NULL DEFAULT 0,
		cost          REAL NOT NULL DEFAULT 0,
		line_tp       REAL NOT NULL DEFAULT 0,
		line_sl       REAL NOT NULL DEFAULT 0,
		qty           INTEGER NOT NULL DEFAULT 0,
		confirm_state TEXT NOT NULL DEFAULT '',
		price_source  TEXT NOT NULL DEFAULT '',
		seen_at       TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (user_id, code, ts)
	)`)
	if err != nil {
		return fmt.Errorf("create holding_watch_ticks: %w", err)
	}
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_holding_watch_day
		ON holding_watch_ticks(user_id, code, ts)`); err != nil {
		return fmt.Errorf("index holding_watch_ticks: %w", err)
	}
	return nil
}

// InsertHoldingWatchTick 按 (user_id, code, ts) 幂等 upsert；返回本次写入行数（0=重复读数）。
func (d *DB) InsertHoldingWatchTick(userID string, t HoldingWatchTick) (int, error) {
	if err := d.EnsureHoldingWatchTicks(); err != nil {
		return 0, err
	}
	// 先判存在：SQLite 的 ON CONFLICT DO UPDATE 恒报 RowsAffected=1，
	// 拿它当"新写"会把重复上报数成新观测（10s 一轮的洪泛看不出来）。
	var exists int
	if err := d.db.QueryRow(`SELECT 1 FROM holding_watch_ticks
		WHERE user_id=? AND code=? AND ts=?`, userID, t.Code, t.Ts).Scan(&exists); err != nil &&
		!errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("probe holding_watch_ticks: %w", err)
	}
	_, err := d.db.Exec(`INSERT INTO holding_watch_ticks
		(user_id, code, ts, last, vwap, day_high, day_low, cost, line_tp, line_sl,
		 qty, confirm_state, price_source, seen_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,datetime('now'))
		ON CONFLICT(user_id, code, ts) DO UPDATE SET
		 last=excluded.last, vwap=excluded.vwap, day_high=excluded.day_high,
		 day_low=excluded.day_low, cost=excluded.cost, line_tp=excluded.line_tp,
		 line_sl=excluded.line_sl, qty=excluded.qty, confirm_state=excluded.confirm_state,
		 price_source=excluded.price_source, seen_at=excluded.seen_at`,
		userID, t.Code, t.Ts, t.Last, t.Vwap, t.DayHigh, t.DayLow,
		t.Cost, t.LineTP, t.LineSL, t.Qty, t.ConfirmState, t.PriceSource)
	if err != nil {
		return 0, fmt.Errorf("insert holding_watch_ticks: %w", err)
	}
	if exists == 1 {
		return 0, nil
	}
	return 1, nil
}

// HoldingWatchTicksForUser 只读观测面（给探针/用例核对，不参与任何裁决）。
func (d *DB) HoldingWatchTicksForUser(userID, code string, limit int) ([]HoldingWatchTick, error) {
	if err := d.EnsureHoldingWatchTicks(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	rows, err := d.db.Query(`SELECT code, ts, last, vwap, day_high, day_low, cost,
		line_tp, line_sl, qty, confirm_state, price_source FROM holding_watch_ticks
		WHERE user_id=? AND (?='' OR code=?) ORDER BY ts DESC LIMIT ?`, userID, code, code, limit)
	if err != nil {
		return nil, fmt.Errorf("read holding_watch_ticks: %w", err)
	}
	defer rows.Close()
	out := make([]HoldingWatchTick, 0, 16)
	for rows.Next() {
		var t HoldingWatchTick
		if err := rows.Scan(&t.Code, &t.Ts, &t.Last, &t.Vwap, &t.DayHigh, &t.DayLow,
			&t.Cost, &t.LineTP, &t.LineSL, &t.Qty, &t.ConfirmState, &t.PriceSource); err != nil {
			return nil, fmt.Errorf("scan holding_watch_ticks: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
