// limit_clamp_20261201.go — 板价钳制（owner 2026-12-01 口径：所有限价单必须落在
// 当日涨跌停价之间；取不到当日板价时弃权，绝不拿昨日 stk_limit 行代替）。
//
// 背景：2026-12-01 002771 真视通按 VWAP-0.7% 报出 19.52，低于当日跌停价 19.66，
// 柜台直接废单且预算被占。这里把钳制收口在 PlaceOrder，覆盖全部实盘下单路径。
package trading

import (
	"fmt"
	"math"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
)

// clampToLimitPrice 把限价单价格钳进当日涨跌停区间。
//
// 板价来源（按序）：
//  1. store.LimitRange 当日行（ts_code+trade_date 精确命中）；
//  2. prev_close × 板感知涨跌停幅度（data.LimitUpPct 唯一权威实现）。
//
// 两者都拿不到 ⇒ 返回 ok=false，调用方必须拒绝委托（fail-closed）。
// 只作用于 limit 单；market 单没有限价，交由柜台与既有风控处理。
// ClampToLimitPrice 导出给执行层在生成委托价时复用同一把尺，保证日志、
// §C2 偏离判定与真实下单看到的是同一个钳后价。
func (c *Controller) ClampToLimitPrice(req *OrderRequest) (float64, string, bool) {
	return c.clampToLimitPrice(req)
}

func (c *Controller) clampToLimitPrice(req *OrderRequest) (float64, string, bool) {
	if req.PriceType != "limit" || req.Price <= 0 {
		return req.Price, "", true
	}
	day := cntime.Now().Format("20060102")
	up, down := 0.0, 0.0
	if c.store != nil {
		rows, err := c.store.LimitRange(req.Code, day, day)
		if err == nil && len(rows) > 0 && rows[0].Date == day {
			up, down = rows[0].Up, rows[0].Down
		}
	}
	if up <= 0 || down <= 0 {
		// 当日板价行缺失（或不是今天那行）⇒ 用 prev_close × 板感知幅度兜底；
		// 连参考价都取不到就弃权，调用方必须拒绝委托（fail-closed，绝不按现价硬报）。
		prev := req.PrevClose
		if prev <= 0 {
			prev = req.CurrentPrice
		}
		if prev <= 0 {
			return 0, "limit_price_unavailable", false
		}
		pct := data.LimitUpPct(req.Code, req.Name)
		// §DRAGON-UPSTOP-FIX：ST 与同板块普通股同档（2026-07-06 起主板 ST 10%），不猜 4.9%；
		// 仅板宽异常（pct<=0）时不允许 up=down=prev 静默钳死，直接 fail-closed 交调用方拒单。
		if pct <= 0 {
			return 0, "limit_price_unavailable", false
		}
		up = prev * (1 + pct/100)
		down = prev * (1 - pct/100)
	}
	price := req.Price
	note := ""
	// 钳制方向与原始价一并落 note：§C2 偏离判定、柜台废单复盘都要看到"报出去的是哪个价"。
	if price > up {
		price = up
		note = "limit_price_clamped_up"
	}
	if price < down {
		price = down
		note = "limit_price_clamped_down"
	}
	price = math.Round(price*100) / 100
	if note != "" {
		note = fmt.Sprintf("%s raw=%.2f up=%.2f down=%.2f clamped=%.2f", note, req.Price, up, down, price)
	}
	return price, note, true
}
