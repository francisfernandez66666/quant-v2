// abstain_status.go — §OPS-MATURITY ⑥ 弃权原因分布的**只读**上屏装配（2026-12-11）。
//
// 回答的问题是"今天全天因为缺哪些关键读数被封顶了半仓、各出现多少次"，
// 而不是"此刻缺什么"（那是资金帧 missing_key_dims 的职责，是瞬时快照）。
//
// 数据源（实测，别按"加一列"想）：signal_decisions 表只有 missing_key_input(bool) +
// reason(TEXT)，**没有 missing_key_dims 列**（加列会抬 schemaVersion，
// store/schema_version_bump_test.go 有 `!=2` 即 Fatal 的断言锁）。所以当日分布只能从
// reason 的尾段标记 `关键读数缺失(缺:a|b)` 里逐行抽取，格式由 paper.MissingDimsSuffix 唯一给出，
// 反向解析走 paper.ParseMissingDims——server 里**不另写一份 `缺:` 文案**。
//
// 三条纪律（与 flow_status.go 同源）：
//   - **缺数不许当 0**：没有库、读失败、当日无行一律 available=false 且 codes 全 0，
//     前端据此显示"今日无弃权读数"，绝不把"没读过"画成"读过并且是 0 次"；
//   - **只发登记在册的码**：reason 里出现清单外的字（历史文案漂移、别层误拼）时静默丢弃，
//     不许让它冒充一条弃权原因占据榜首；
//   - **不新开路由**：并进 GET /api/status 的 `abstain` 键，契约台账与 §115 派生计数不动。
//
// English: read-only per-day distribution of blind-state abstain causes, aggregated from
// signal_decisions.reason via the single shared marker/parser. No route is added.
package server

import (
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/paper"
	"quant-trading-v2/internal/signalctl"
)

// abstainStatusReadout 组装 GET /api/status 的 `abstain` 键。
//
// 形状：{available, day, total, codes:[{code,count,label}]}。
// codes 恒按 signalctl.AbstainCodes() 的固定顺序下发（前端不必自己排序），
// 未出现的码 count=0 也照发——让"这条维度从没缺过"与"维度没登记"在屏上分得开。
func (s *Server) abstainStatusReadout(userID string, now time.Time) map[string]interface{} {
	day := cntime.DayCompactOf(now)
	registered := signalctl.AbstainCodes()
	out := map[string]interface{}{
		"available": false,
		"day":       day,
		"total":     0,
		"codes":     []map[string]interface{}{},
	}
	db := s.realDB()
	if db == nil || userID == "" {
		return out
	}
	decisions, err := db.SignalDecisionsForDay(userID, day)
	if err != nil {
		// 读失败与"今天没有行"在展示上同形（都是无读数），但 available 必须保持 false——
		// 绝不能因为出错就编一份全 0 的分布出来。
		return out
	}
	if len(decisions) == 0 {
		// 当天一行决策都没有：available=false。这是"还没读过"而不是"读过且全是 0 次"，
		// 前端据此显示"今日无弃权读数"，与真实 0 次严格区分。
		return out
	}

	counts := make(map[string]int, len(registered))
	total := 0
	for _, d := range decisions {
		dims := paper.ParseMissingDims(d.Reason)
		if len(dims) == 0 {
			continue
		}
		// 同一行里同一个码只算一次：一行同时写重复码属噪音，按次累加会虚高分布。
		seen := make(map[string]bool, len(dims))
		for _, c := range dims {
			if seen[c] || !signalctl.AbstainCodeRegistered(c) {
				continue
			}
			seen[c] = true
			counts[c]++
			total++
		}
	}

	out["available"] = true
	out["total"] = total
	rows := make([]map[string]interface{}, 0, len(registered))
	for _, r := range registered {
		rows = append(rows, map[string]interface{}{
			"code":  r.Code,
			"label": r.Label, // 人读标签来自 signalctl（唯一真源），读面不二次翻译
			"count": counts[r.Code],
		})
	}
	out["codes"] = rows
	return out
}
