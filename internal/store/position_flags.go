// position_flags.go —— 持仓人工标记独立账（§HOLD-ONLY / §DEFENSIVE 2026-12-08）。
//
// 为什么独立成表
//
//	早先的设计是把 hold_only 加在 real_positions 上。对照代码否掉了这个方案：
//	UpsertRealPositions（real_positions.go:404）与 ReconcilePositionsForUser（:730）
//	是一对"孪生语句"（源码注释原话：改动两边同步），并且柜台快照每 60 秒对账一次。
//	人工标记写进去，要么被下一次对账覆盖成默认值，要么必须改两条高风险 UPSERT。
//	独立表与柜台快照完全解耦：快照只写 real_positions，永不碰本表。
//
// 三个标记的语义
//
//	hold_only  —— 只保筹码：禁止一切净卖出（止盈/尾随清仓/减仓），只留 stop_loss 与
//	              开板清仓，做 T 照常（靠反 T 的回买腿保证股数不降）。
//	defensive  —— 防守池标记：Stage-0 半仓止盈默认跳过，改走做 T 腿。
//	priority   —— 手工覆盖攻守池归属：1=强制进攻，2=强制防守，0=按行业白名单自动判定。
//
// 全部标记都是"人工事实"，不由成交自动清除；清仓后由 Prune 逻辑按日清理。
//
// English: human-owned position flags, isolated from the 60s counter reconcile path.
package store

import (
	"quant-trading-v2/internal/cntime"
)

// PositionFlag 单只持仓的人工标记。
type PositionFlag struct {
	TsCode    string `json:"ts_code"`
	UserID    string `json:"user_id"`
	HoldOnly  bool   `json:"hold_only"`
	Defensive bool   `json:"defensive"`
	Priority  int    `json:"priority"`
	UpdatedAt string `json:"updated_at"`
}

// SetPositionFlag 写入/更新一个标记。ptr 为 nil 的字段表示"不改"（供 PATCH 半字段更新）。
// 全 nil 时返回 false，不产生任何写操作——避免空 PATCH 刷新时间戳。
func (d *DB) SetPositionFlag(tsCode, userID string, holdOnly, defensive *bool, priority *int) (bool, error) {
	if tsCode == "" {
		return false, nil
	}
	if holdOnly == nil && defensive == nil && priority == nil {
		return false, nil
	}
	now := cntime.Now().Format("2006-01-02 15:04:05")
	_, err := d.db.Exec(`
		INSERT INTO position_flags(ts_code, user_id, hold_only, defensive, priority, updated_at)
		VALUES(?, ?, COALESCE(?, 0), COALESCE(?, 0), COALESCE(?, 0), ?)
		ON CONFLICT(ts_code, user_id) DO UPDATE SET
			hold_only  = COALESCE(excluded.hold_only, position_flags.hold_only),
			defensive  = COALESCE(excluded.defensive, position_flags.defensive),
			priority   = COALESCE(excluded.priority,  position_flags.priority),
			updated_at = excluded.updated_at`,
		tsCode, userID, boolPtrToInt(holdOnly), boolPtrToInt(defensive), posIntPtr(priority), now)
	if err != nil {
		return false, err
	}
	return true, nil
}

// PositionFlags 读取一个账号的全部标记（键为 6 位纯代码，便于与烘参 tp_plan 对齐）。
func (d *DB) PositionFlags(userID string) (map[string]PositionFlag, error) {
	out := map[string]PositionFlag{}
	rows, err := d.db.Query(`
		SELECT ts_code, user_id, hold_only, defensive, priority, updated_at
		FROM position_flags WHERE user_id = ?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var f PositionFlag
		var holdOnly, defensive int
		if err := rows.Scan(&f.TsCode, &f.UserID, &holdOnly, &defensive, &f.Priority, &f.UpdatedAt); err != nil {
			return nil, err
		}
		f.HoldOnly = holdOnly != 0
		f.Defensive = defensive != 0
		out[bareCode(f.TsCode)] = f
	}
	return out, rows.Err()
}

// PrunePositionFlags 清掉已不在持仓表里的标记（按日调用，避免长期残留）。
func (d *DB) PrunePositionFlags(userID string, held map[string]bool) (int, error) {
	flags, err := d.PositionFlags(userID)
	if err != nil {
		return 0, err
	}
	n := 0
	for code := range flags {
		if held[code] {
			continue
		}
		if _, err := d.db.Exec(`DELETE FROM position_flags WHERE ts_code = ? AND user_id = ?`, code, userID); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

func boolPtrToInt(p *bool) interface{} {
	if p == nil {
		return nil
	}
	if *p {
		return 1
	}
	return 0
}

// posIntPtr 把可选 int 转成可写库的 interface{}（nil 保留 SQL NULL，供 COALESCE 走"不改"分支）。
// 注意：不能叫 intPtr —— real_positions_test.go 里已有同包同名测试辅助，重名会让整个
// store 包**测试构建**失败（生产可编译，所以最容易被漏掉）。
func posIntPtr(p *int) interface{} {
	if p == nil {
		return nil
	}
	return *p
}

func bareCode(tsCode string) string {
	for i, ch := range tsCode {
		if ch == '.' {
			return tsCode[:i]
		}
	}
	return tsCode
}
