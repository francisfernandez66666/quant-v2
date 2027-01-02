// Package store — trade_cal_runtime.go §512 §DATALOAD-CAL-GUARD / §513 §RUNTIME-CAL-TRADECAL
// （2027-01-02）。trade_cal 是交易日历的库表真源；本文件提供两个运行时入口：
//
//   - SyncTradeCalClosedDays：把 [from,to] 内「工作日 ∧ 不在开市日集合 ∧ 无 is_open=0 行」
//     的日期补成 is_open=0（INSERT OR IGNORE，绝不覆盖已有 is_open=1）。前置闸：
//     maxOpen < today+CalendarLookaheadDays 时拒绝推导（不外推未公布区间）。
//   - ClosedDaysFromTradeCal：从 trade_cal 推导「非周末休市日」集合（供
//     data.SetClosedDaysSupplement 注入运行时日历），同时返回覆盖末日（供健康读数）。
//
// 推导单点在本文件（Python 侧不补 is_open=0）；内存缓存按 (db 指针, day) 跨日失效。
// English: §512/§513 — trade_cal is the authoritative calendar table; one sync writer
// (closed-day backfill, INSERT OR IGNORE) and one runtime reader (closed-day derivation
// with a coverage guard), both pure store (never imports internal/data).
package store

import (
	"fmt"
	"log"
	"sync"
	"time"

	"quant-trading-v2/internal/cntime"
)

// tradeCalCache (db 指针, day) → 推导结果缓存（跨日失效；避免每 tick 全表推导）。
var tradeCalCache = struct {
	mu    sync.Mutex
	byKey map[string]tradeCalCached
}{byKey: map[string]tradeCalCached{}}

type tradeCalCached struct {
	day      string
	closed   []string
	coverMax string
}

// tradeCalWeekdayCompact 紧凑日期串是否为工作日（周一至周五）。
func tradeCalWeekdayCompact(yyyymmdd string) bool {
	t, err := time.ParseInLocation("20060102", yyyymmdd, cntime.Loc)
	if err != nil {
		return false
	}
	return t.Weekday() != time.Saturday && t.Weekday() != time.Sunday
}

// SyncTradeCalClosedDays §512 写侧单点：补 [from,to] 内缺失的休市行（is_open=0）。
// 前置闸：开市日最大行 < today+CalendarLookaheadDays ⇒ 拒绝（返回 error，一行不写）。
// 已有 is_open=1 行绝不改写；重复执行幂等（added=0）。
func SyncTradeCalClosedDays(db *DB, from, to string) (int, error) {
	if db == nil {
		return 0, fmt.Errorf("store: nil db for trade_cal sync")
	}
	if ok, err := db.tableExists("trade_cal"); err != nil {
		return 0, err
	} else if !ok {
		return 0, fmt.Errorf("trade_cal 表不存在：先由 pydata 装载开市日再补休市行")
	}
	var maxOpen string
	if err := db.db.QueryRow(`SELECT COALESCE(MAX(cal_date),'') FROM trade_cal WHERE is_open=1`).Scan(&maxOpen); err != nil {
		return 0, err
	}
	lookaheadEnd := cntime.CalendarEndDayCompact(cntime.Now())
	if maxOpen < lookaheadEnd {
		log.Printf("[trade-cal] SyncTradeCalClosedDays 拒绝推导: maxOpen=%s < 今日+%d(%s)（未公布区间不外推）",
			maxOpen, cntime.CalendarLookaheadDays, lookaheadEnd)
		return 0, fmt.Errorf("trade_cal 开市日覆盖不足 maxOpen=%s（需 >= %s），拒绝休市日推导", maxOpen, lookaheadEnd)
	}
	if from > to {
		from, to = to, from
	}
	// 开市日集合 + 已有休市行集合。
	open := map[string]bool{}
	rows, err := db.db.Query(`SELECT cal_date FROM trade_cal WHERE is_open=1 AND cal_date>=? AND cal_date<=?`, from, to)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			rows.Close()
			return 0, err
		}
		open[s] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	existingClosed := map[string]bool{}
	rows2, err := db.db.Query(`SELECT cal_date FROM trade_cal WHERE is_open=0 AND cal_date>=? AND cal_date<=?`, from, to)
	if err != nil {
		return 0, err
	}
	for rows2.Next() {
		var s string
		if err := rows2.Scan(&s); err != nil {
			rows2.Close()
			return 0, err
		}
		existingClosed[s] = true
	}
	rows2.Close()
	if err := rows2.Err(); err != nil {
		return 0, err
	}
	// 推导：[minOpen? 无——就用 [from,to]] 内每个工作日，非开市且无休市行 → 补 is_open=0。
	t0, err := time.ParseInLocation("20060102", from, cntime.Loc)
	if err != nil {
		return 0, fmt.Errorf("bad from %q: %w", from, err)
	}
	t1, err := time.ParseInLocation("20060102", to, cntime.Loc)
	if err != nil {
		return 0, fmt.Errorf("bad to %q: %w", to, err)
	}
	added := 0
	for t := t0; !t.After(t1); t = t.AddDate(0, 0, 1) {
		key := t.Format("20060102")
		if open[key] || existingClosed[key] {
			continue
		}
		// 工作日缺的休市日与周末缺行一并补 is_open=0（§512：2027 从 264 行补到 365 行，
		// 243 开/122 休；运行时 ClosedDaysFromTradeCal 只取其中的非周末休市日）。
		res, ierr := db.db.Exec(`INSERT OR IGNORE INTO trade_cal(cal_date, is_open) VALUES(?, 0)`, key)
		if ierr != nil {
			return added, ierr
		}
		if n, _ := res.RowsAffected(); n > 0 {
			added++
		}
	}
	log.Printf("[trade-cal] SyncTradeCalClosedDays from=%s to=%s maxOpen=%s added=%d", from, to, maxOpen, added)
	return added, nil
}

// ClosedDaysFromTradeCal §513 读侧：从 trade_cal 推导 [from,to] 的「非周末休市日」集合
// 与覆盖末日（maxOpen；供 SetClosedDaysSupplement 的 coverMax 与健康读数）。
// 前置闸：maxOpen < today+CalendarLookaheadDays ⇒ 返回 error（调用方保留旧日历并告警，
// 绝不静默退化为周末口径）。结果按日升序去重，只含工作日休市日。
func ClosedDaysFromTradeCal(db *DB, from, to string) ([]string, string, error) {
	if db == nil {
		return nil, "", fmt.Errorf("store: nil db for trade_cal read")
	}
	today := cntime.DayCompactOf(cntime.Now())
	tradeCalCache.mu.Lock()
	key := fmt.Sprintf("%p", db)
	cached, ok := tradeCalCache.byKey[key]
	if ok && cached.day == today && cached.closed != nil {
		tradeCalCache.mu.Unlock()
		return cached.closed, cached.coverMax, nil
	}
	tradeCalCache.mu.Unlock()
	if ok, err := db.tableExists("trade_cal"); err != nil {
		return nil, "", err
	} else if !ok {
		return nil, "", fmt.Errorf("trade_cal 表不存在")
	}
	var maxOpen string
	if err := db.db.QueryRow(`SELECT COALESCE(MAX(cal_date),'') FROM trade_cal WHERE is_open=1`).Scan(&maxOpen); err != nil {
		return nil, "", err
	}
	lookaheadEnd := cntime.CalendarEndDayCompact(cntime.Now())
	if maxOpen < lookaheadEnd {
		return nil, "", fmt.Errorf("trade_cal 开市日覆盖不足 maxOpen=%s（需 >= %s），拒绝休市日推导", maxOpen, lookaheadEnd)
	}
	if from > to {
		from, to = to, from
	}
	closed, err := deriveClosedDays(db, from, to)
	if err != nil {
		return nil, "", err
	}
	// 覆盖末日取 trade_cal 开市日最大行（数据实际覆盖到哪天，而非最后一个休市日）。
	tradeCalCache.mu.Lock()
	tradeCalCache.byKey[key] = tradeCalCached{day: today, closed: closed, coverMax: maxOpen}
	tradeCalCache.mu.Unlock()
	return closed, maxOpen, nil
}

// deriveClosedDays 真正的表推导（无缓存）：休市 = is_open=0 行 ∪ 工作日∉开市日集合。
func deriveClosedDays(db *DB, from, to string) ([]string, error) {
	open := map[string]bool{}
	rows, err := db.db.Query(`SELECT cal_date FROM trade_cal WHERE is_open=1 AND cal_date>=? AND cal_date<=?`, from, to)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			rows.Close()
			return nil, err
		}
		open[s] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	t0, err := time.ParseInLocation("20060102", from, cntime.Loc)
	if err != nil {
		return nil, fmt.Errorf("bad from %q: %w", from, err)
	}
	t1, err := time.ParseInLocation("20060102", to, cntime.Loc)
	if err != nil {
		return nil, fmt.Errorf("bad to %q: %w", to, err)
	}
	var closed []string
	for t := t0; !t.After(t1); t = t.AddDate(0, 0, 1) {
		key := t.Format("20060102")
		if !tradeCalWeekdayCompact(key) {
			continue // 周末不进非周末休市日集合（IsTradingDay 自带周末判定）
		}
		if !open[key] {
			closed = append(closed, key)
		}
	}
	return closed, nil
}
