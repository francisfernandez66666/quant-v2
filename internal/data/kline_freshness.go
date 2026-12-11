// Package data — §KLINE-ASOF 日K落日校验（2026-12-12）。
//
// 背景：盘后复盘与股票咨询都直接取新浪日K「最后一根」当最新交易日，而新浪在 A 股收盘后
// 较晚才落当日线（实测 2026-12-11 15:25 生成的复盘拿到的仍是 12-10 那根）。结果是 T-1 数据
// 被冒充成 T 日收盘。本文件提供一组**纯函数**作为落日判据的唯一真源，供两个消费点共用：
//   - PrevTradingDay：求上一交易日（注意 AddTradingDays 只实现正向，不能传负数）；
//   - ExpectedKLineDay：按时段算「此刻应看到的最新日K交易日」；
//   - KLineLastDate / KLineIsAsOf / KLineCutNote：读最后一根日期、判一致性、给正文标注。
//
// 口径铁律（两套格式不可混）：
//   - 内部函数入参/返回值一律 YYYYMMDD（如 20261210），与 TradingDayDate 同格式；
//   - 面向人展示时用 FormatKLineDay 转成 YYYY-MM-DD（如 2026-12-10）。
//
// English: §KLINE-ASOF — canonical pure helpers for "is the newest daily K-bar the day we expect?"
// Sina's daily bar for the current session lands late after close, so consumers reading kl[last]
// at 15:25 were reporting T-1 prices as today's close. All session/date semantics live here.
package data

import (
	"time"

	"quant-trading-v2/internal/cntime"
)

// PrevTradingDay 返回 day（YYYYMMDD）的前一个交易日，跳过周末与交易日历里已加载的休市日。
//
// 为什么不复用 AddTradingDays(td, -1)：AddTradingDays 的循环是 `for added < n`，
// n 为负数时循环体一次也不执行、原样返回 td。用它求上一交易日会恒等于当天，
// 盘中期望日因此永远是今天，正常 T-1 会被误判成异常。本函数单独往前循环，语义独立。
//
// English: previous trading day of day (YYYYMMDD); AddTradingDays is forward-only,
// so a negative offset silently returns the input unchanged — hence this separate helper.
func PrevTradingDay(day string) string {
	t, err := time.ParseInLocation("20060102", day, cntime.Loc)
	if err != nil {
		return day // 形状不认识：原样回退，不猜（与 cntime.CompactDay 的弃权语义一致）
	}
	for {
		t = t.AddDate(0, 0, -1)
		if t.Weekday() == time.Saturday || t.Weekday() == time.Sunday {
			continue
		}
		if isClosedDay(t.Format("20060102")) {
			continue
		}
		return t.Format("20060102")
	}
}

// ExpectedKLineDay 返回「此刻应当看到的最新日K交易日」（YYYYMMDD）。
//
// 盘中（IsTradeTime 为真）当日尚未收盘、日K最新一根本来就是上一交易日，这是**正常**态，
// 期望日取 PrevTradingDay(TradingDayDate(now))；盘后/非交易时段当日线应已落库（或正在等它落），
// 期望日取 TradingDayDate(now)（周末/节假日自动回退到最近交易日）。
//
// English: the trading day whose daily bar should be newest right now. Intraday expects the
// previous trading day (current bar is still forming); after close expects the current day.
func ExpectedKLineDay(now time.Time) string {
	now = cntime.In(now)
	day := TradingDayDate(now)
	if IsTradeTime(now) {
		return PrevTradingDay(day)
	}
	return day
}

// KLineLastDate 返回日K序列里**日期最大**那根的交易日（YYYYMMDD）；空序列返回空串。
//
// 不直接取 kl[len(kl)-1]：新浪 parseSinaKLine 已按日期升序排序，但单测桩/未来换源可能乱序，
// 取最大日期才不会被倒序输入骗过去。
//
// English: newest bar's trading day (YYYYMMDD), by max date rather than last index.
func KLineLastDate(kl []KLine) string {
	best := ""
	for _, k := range kl {
		d := cntime.In(k.Date).Format("20060102")
		if d > best {
			best = d
		}
	}
	return best
}

// KLineIsAsOf 判断日K序列最新一根是否就是指定交易日（day 为 YYYYMMDD）。
// 空序列恒为 false（没有数据不能冒充任意一天）。
//
// English: whether the newest bar is exactly day (YYYYMMDD); false for empty input.
func KLineIsAsOf(kl []KLine, day string) bool {
	if day == "" {
		return false
	}
	return KLineLastDate(kl) == day
}

// KLineCutNote 返回「非当日线」的**原因短语**，不含任何日期数字（日期由调用方拼，
// 避免同一句里出现两遍）。三种取值：
//   - 一致（asOf == expected）→ 空串（不啰嗦）；
//   - 不一致 → "非当日线，数据源未落库"；
//   - 空序列 → "日K数据不可用"。
//
// English: reason-only note (no digits) for a stale/unavailable daily bar; caller prepends the date.
func KLineCutNote(kl []KLine, expected string) string {
	if len(kl) == 0 {
		return "日K数据不可用"
	}
	if KLineIsAsOf(kl, expected) {
		return ""
	}
	return "非当日线，数据源未落库"
}

// FormatKLineDay 把 YYYYMMDD 转成展示态 YYYY-MM-DD（北京时区口径）；空串/非法形状返回空串，
// 绝不编造日期。与 cntime.DayCompactOf 互为逆操作的一侧（那个是 time→compact，这是 compact→展示）。
//
// English: renders YYYYMMDD as YYYY-MM-DD for human-facing text; empty/invalid stays empty.
func FormatKLineDay(yyyymmdd string) string {
	if len(yyyymmdd) != 8 {
		return ""
	}
	for i := 0; i < 8; i++ {
		if yyyymmdd[i] < '0' || yyyymmdd[i] > '9' {
			return ""
		}
	}
	t, err := time.ParseInLocation("20060102", yyyymmdd, cntime.Loc)
	if err != nil {
		return ""
	}
	return t.Format("2006-01-02")
}
