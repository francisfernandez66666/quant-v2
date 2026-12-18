package main

import (
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/store"
)

func TestCalendarCoversToday(t *testing.T) {
	today := "20261218"
	if !calendarCovers(today, today) || !calendarCovers("20261219", today) {
		t.Fatal("today/future must count as covered")
	}
	if calendarCovers("20261217", today) || calendarCovers("", today) {
		t.Fatal("stale/empty must not count as covered")
	}
}

// 中文：日历末行停在昨天必须报错，覆盖到今日才通过。
func TestRunCalendarRejectsStale(t *testing.T) {
	db, err := store.Open(t.TempDir() + "/cal.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	today := cntime.DayCompactOf(time.Now())
	yday := time.Now().AddDate(0, 0, -1).Format("20060102")
	rows := []map[string]any{{"cal_date": yday, "is_open": 1}}
	if _, err := db.InsertRows("trade_cal", []string{"cal_date", "is_open"}, rows); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := runCalendarWith(db, "baostock", "", nil, func(*store.DB) error { return nil }); err == nil {
		t.Fatal("stale trade_cal must be rejected")
	}
	rows = []map[string]any{{"cal_date": today, "is_open": 1}}
	if _, err := db.InsertRows("trade_cal", []string{"cal_date", "is_open"}, rows); err != nil {
		t.Fatalf("insert today: %v", err)
	}
	if err := runCalendarWith(db, "baostock", "", nil, func(*store.DB) error { return nil }); err != nil {
		t.Fatalf("today covered must pass, got %v", err)
	}
}
