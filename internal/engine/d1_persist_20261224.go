// d1_persist_20261224.go — §NSHAPE-EVENT-QUANT D1 落库装配（行映射 + 北京日期写入）。
//
// 从 engine_core.go 抽出以便测试直接覆盖：RetryPending 写 state=pending（score=0 只是
// 占位）、真实评分写 scored，日期一律走 cntime（UTC 主机不得错 8 小时/错日）。
// English: D1 persistence mapping/date helper extracted for direct engine tests.
package engine

import (
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/store"
)

// d1RowsForPersist 把本轮 D1 评分映射成落库行；RetryPending 不再丢弃，写 pending 留痕。
func d1RowsForPersist(d1Scores map[string]combat_agent.D1Score) []store.D1ScoreRow {
	rows := make([]store.D1ScoreRow, 0, len(d1Scores))
	for code, d := range d1Scores {
		state := "scored"
		if d.RetryPending {
			state = "pending"
		}
		rows = append(rows, store.D1ScoreRow{
			Code: code, Score: d.Score, Blocked: d.Score < 0, Reason: d.Reason, Level: d.Level, State: state,
		})
	}
	return rows
}

// persistD1Scores 将本轮 D1 评分按北京日期幂等落库；nil 库或空集合静默跳过。
// 失败仅返回错误由调用方记日志，绝不影响打分主流程。
func persistD1Scores(d1Store *store.DB, d1Scores map[string]combat_agent.D1Score) error {
	if d1Store == nil || len(d1Scores) == 0 {
		return nil
	}
	return d1Store.UpsertD1Scores(cntime.Now().Format("2006-01-02"), d1RowsForPersist(d1Scores))
}
