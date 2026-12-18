// calendar.go — §CAL-REFRESH（2026-12-18）：独立刷新交易日历并严格自证覆盖今日。
package main

import (
	"fmt"
	"log"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

func calendarCovers(maxCal, today string) bool { return maxCal != "" && maxCal >= today }

// runCalendar 刷新交易日历并严格自证覆盖今日；fetch 为 nil 时按 provider 取默认刷新实现。
func runCalendar(db *store.DB, provider, token string, bs *data.BaostockClient) error {
	return runCalendarWith(db, provider, token, bs, nil)
}

// 中文：刷新交易日历并严格自证覆盖今日（fetch 可注入以便离线单测）。
func runCalendarWith(db *store.DB, provider, token string, bs *data.BaostockClient, fetch func(*store.DB) error) error {
	if fetch == nil {
		if provider == "tushare" {
			c := data.NewTushareClient(token)
			fetch = func(d *store.DB) error { return loadTradeCalTushare(d, c) }
		} else {
			fetch = func(d *store.DB) error { return bsLoadCalendar(d, bs) }
		}
	}
	if err := fetch(db); err != nil {
		return err
	}
	today := cntime.DayCompactOf(time.Now())
	max, err := db.MaxCalDate()
	if err != nil {
		return err
	}
	covers := calendarCovers(max, today)
	log.Printf("[dataload] TRADE_CAL_REFRESH max=%s today=%s covers_today=%v", max, today, covers)
	if !covers {
		return fmt.Errorf("trade_cal 末行 %s 未覆盖今日 %s（上游断供或刷新失败）", max, today)
	}
	return nil
}
