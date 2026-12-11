// Package engine — §KLINE-ASOF（2026-12-12）日K落日观测读数（只读）。
//
// 复盘腿与咨询腿在取到日K后各写一次快照，GET /api/status 通过 KLineFreshness() 读。
// 纯观测：失败只让自己那行 available=false，绝不参与下单/风控/熔断（§OBS-GUARD）。
//
// English: read-only as-of snapshot for the daily-K freshness of review/consult legs.
package engine

import (
	"time"

	"quant-trading-v2/internal/data"
)

// klineAsOfEntry 单条观测腿的快照：期望日/实际截止日（YYYYMMDD）、是否滞后、是否拿到数据、更新时间。
type klineAsOfEntry struct {
	Expected  string
	AsOf      string
	Stale     bool
	Available bool
	At        time.Time
}

// noteKLineAsOf 由取数腿在拿到日K后写快照（review/consult 二选一）。
// 空 kl 记 available=false；否则如实记 expected/asOf/stale，不编造、不折成 0。
func (e *Engine) noteKLineAsOf(leg string, kl []data.KLine, expected string) {
	asOf := data.KLineLastDate(kl)
	ent := klineAsOfEntry{
		Expected:  expected,
		AsOf:      asOf,
		Stale:     asOf != "" && !data.KLineIsAsOf(kl, expected),
		Available: asOf != "",
		// 走引擎统一时钟（可注入），与复盘/咨询的 now 同源；测试注入固定时刻时这里也受控。
		At: e.nowTime(),
	}
	e.klineAsOf.mu.Lock()
	switch leg {
	case "review":
		e.klineAsOf.review = ent
	case "consult":
		e.klineAsOf.consult = ent
	}
	e.klineAsOf.mu.Unlock()
}

// KLineFreshness 返回两路观测腿的只读深拷贝快照（map[string]any，供 /api/status 直接嵌入）。
// 无数据的腿仍给出 available=false 的三态行，与"这条腿跑过但读到旧数据"分得开。
func (e *Engine) KLineFreshness() map[string]any {
	e.klineAsOf.mu.RLock()
	review, consult := e.klineAsOf.review, e.klineAsOf.consult
	e.klineAsOf.mu.RUnlock()
	return map[string]any{
		"review":  entryToMap(review),
		"consult": entryToMap(consult),
	}
}

// entryToMap 把快照转成 JSON 友好结构；空腿输出 {available:false, asof:""}，不输出 0。
// expected 是"本该是哪天"，与是否取到数据无关，空腿也保留（前端可显示"期望 X，未取到"）。
func entryToMap(ent klineAsOfEntry) map[string]any {
	if !ent.Available {
		return map[string]any{
			"available": false,
			"asof":      "",
			"expected":  ent.Expected,
			"stale":     false,
		}
	}
	return map[string]any{
		"available": true,
		"asof":      ent.AsOf,
		"expected":  ent.Expected,
		"stale":     ent.Stale,
	}
}
