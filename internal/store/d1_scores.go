// D1 评分历史（历史D1方案B·攒数据期）：d1_scores 表写入。
// 数据源：盘中引擎每轮 LLM 批量打标结果（engine D1 步骤），按 (日期,股票) 幂等落库；
// 用途：N 形战法回放按触发日 JOIN 当日真实 D1 分，替代固定规则分近似。
// §NSHAPE-EVENT-QUANT 2026-12-24：新增 state 列区分 scored/pending，新增按当日精确查询。
// English: D1 score history — idempotent persistence of intraday LLM scoring results;
// consumed later by N-shape replay joining the real trigger-day score.
package store

import (
	"database/sql"
	"errors"
	"fmt"

	"quant-trading-v2/internal/cntime"
)

// D1ScoreRow 一条 D1 评分落库行（与 combat_agent.D1Score 字段解耦，避免反向依赖）。
type D1ScoreRow struct {
	Code    string  // 代码
	Score   float64 // 评分
	Blocked bool    // 是否阻断
	Reason  string  // 原因
	Level   string  // 新闻级别（个股/板块/宏观/空）；§D1-LEVEL 供 pregen 烘 news_propagation
	// State 落库状态：scored（真实评分）/pending（LLM 失败待重试占位）；空串按 scored。
	State string
}

// UpsertD1Scores 批量幂等写入某日期的 D1 评分（同 date+code 覆盖，保留最新一轮）。
// created_at 统一取北京墙钟（cntime.Now()），禁止依赖宿主本地时区。
func (d *DB) UpsertD1Scores(date string, rows []D1ScoreRow) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return fmt.Errorf("d1 begin: %w", err)
	}
	now := cntime.Now().Format("2006-01-02 15:04:05")
	stmt, err := tx.Prepare(`INSERT INTO d1_scores (date, code, score, blocked, reason, created_at, level, state)
		VALUES (?,?,?,?,?,?,?,?)
		ON CONFLICT(date, code) DO UPDATE SET
		  score=excluded.score, blocked=excluded.blocked,
		  reason=excluded.reason, created_at=excluded.created_at,
		  level=excluded.level, state=excluded.state`)
	if err != nil {
		tx.Rollback()
		return fmt.Errorf("d1 prepare: %w", err)
	}
	defer stmt.Close()
	for _, r := range rows {
		bl := 0
		if r.Blocked {
			bl = 1
		}
		state := r.State
		if state == "" {
			state = "scored"
		}
		if _, err := stmt.Exec(date, r.Code, r.Score, bl, r.Reason, now, r.Level, state); err != nil {
			tx.Rollback()
			return fmt.Errorf("d1 exec %s: %w", r.Code, err)
		}
	}
	return tx.Commit()
}

// D1ScoresByDate 读某日期全部评分（回放侧按触发日 JOIN 的查询入口，预留）。
func (d *DB) D1ScoresByDate(date string) (map[string]float64, error) {
	rows, err := d.db.Query(`SELECT code, score FROM d1_scores WHERE date=?`, date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]float64{}
	for rows.Next() {
		var code string
		var v float64
		if err := rows.Scan(&code, &v); err != nil {
			return nil, err
		}
		out[code] = v
	}
	return out, rows.Err()
}

// D1ScoreOnDate 按 (date, code) 精确读取某只股票当日的 D1 评分行。
// 返回 (row, found, err)；当日无行时 found=false，绝不回退到历史日期行。
func (d *DB) D1ScoreOnDate(code, date string) (D1ScoreRow, bool, error) {
	row := D1ScoreRow{Code: code}
	var blocked int
	err := d.db.QueryRow(`SELECT score, blocked, reason, level, state FROM d1_scores WHERE date=? AND code=?`, date, code).
		Scan(&row.Score, &blocked, &row.Reason, &row.Level, &row.State)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return row, false, nil
		}
		return row, false, err
	}
	row.Blocked = blocked != 0
	if row.State == "" {
		row.State = "scored"
	}
	return row, true, nil
}
