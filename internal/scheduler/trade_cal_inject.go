// trade_cal_inject.go — §513 §RUNTIME-CAL-TRADECAL（2027-01-02）：调度器进程把
// trade_cal 推导的非周末休市日注入运行时日历（data.SetClosedDaysSupplement）。
// 日级缓存（跨日重载）；失败只告警、保留旧集合、不影响 tick。
package scheduler

import (
	"log"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// maybeLoadTradeCal 当日首次 tick 从 trade_cal 注入休市日 supplement。
func (s *Scheduler) maybeLoadTradeCal(cfg config.SchedulerConfig) {
	today := cntime.DayCompactOf(cntime.Now())
	s.mu.Lock()
	day := s.tradeCalDay
	s.mu.Unlock()
	if day == today {
		return
	}
	db := s.openStore(cfg)
	if db == nil {
		return
	}
	closed, coverMax, err := store.ClosedDaysFromTradeCal(db, "20150101", cntime.CalendarEndDayCompact(cntime.Now()))
	if err != nil {
		log.Printf("[scheduler] §513 trade_cal 日历注入失败（保留旧集合）: %v", err)
		return
	}
	data.SetClosedDaysSupplement(closed, coverMax)
	s.mu.Lock()
	s.tradeCalDay = today
	s.mu.Unlock()
	log.Printf("[scheduler] §513 运行时日历已注入 trade_cal 休市日 %d 天（覆盖至 %s）", len(closed), coverMax)
}
