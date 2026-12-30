// advice_cached_at_20261204_test.go — §ADVICE-COMPLETE E（2026-12-04）REST 回填的按日新鲜度。
//
// 旧判据是"缓存超过 10 分钟就回空表"：引擎停过 10 分钟或已收盘，屏上就是空表，
// 而空表与"系统算过、算出来没有"长得一模一样。现在只按**交易日**判：同日就返回（带 cached_at），
// 跨日才回空表。这条用例锁的是那把尺子本身（含周末回滚到上一交易日）。
package server

import (
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
)

func TestSameTradingDay(t *testing.T) {
	// 2026-12-04 是周五；固定北京墙钟，禁止依赖宿主机本地时区（§TZ-RACE-CI）。
	friday := time.Date(2026, 12, 4, 15, 0, 0, 0, cntime.Loc)
	if !sameTradingDay(friday.Add(-8*time.Hour), friday) {
		t.Fatalf("同一交易日的早盘时刻必须判同日（收盘后仍要能回填当天的建议）")
	}
	saturday := time.Date(2026, 12, 5, 10, 0, 0, 0, cntime.Loc)
	if !sameTradingDay(saturday, friday) {
		t.Fatalf("周末应按交易日回滚到周五 ⇒ 与周五同日")
	}
	thursday := time.Date(2026, 12, 3, 10, 0, 0, 0, cntime.Loc)
	if sameTradingDay(thursday, friday) {
		t.Fatalf("跨交易日必须判不同日（旧缓存不许冒充今天的建议）")
	}
	if sameTradingDay(time.Time{}, friday) {
		t.Fatalf("零时刻不是任何交易日（缓存缺失要走空表分支）")
	}
}
