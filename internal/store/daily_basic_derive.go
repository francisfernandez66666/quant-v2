// daily_basic_derive.go — §C.10（2026-11-30）从库内成交量+换手率反推流通股本。
//
// 背景：tushare 该 token 的 daily_basic 实配额是 1 次/小时（code=40203 原文），
// 全历史 1673 交易日需 ~70 天，工单不可行。但 daily_basic.turnover_rate 与 daily.vol
// 两列在库内 1673 日全有值，而换手率定义就是 vol(手)×100/float_share(万股)：
//
//	float_share(万股) = vol(手) / turnover_rate(%)
//
// 用 11-27 与 2020-01-02 两批 tushare 真值自证：比值 0.99998–1.00006（误差 <0.02%）。
//
// 纪律：反推值是近似，只填空列（COALESCE 语义由 WHERE float_share IS NULL 保证），
// 绝不覆盖 tushare 已写入的真值；来源标记 derived_from_turnover 与真值分家。
// 读侧保留原 daily_basic_src 报告头（上游 baostock/tushare 口径不变），反推只做股本列。
//
// English: derive float_share from on-hand volume and turnover rate, filling NULLs only.
package store

import (
	"fmt"
)

// DailyBasicSourceDerived 反推来源标记——与 tushare 真值分家，不得冒充上游真值。
const DailyBasicSourceDerived = "derived_from_turnover"

// DeriveFloatShareRow 一条可反推行（主键 + 反推值）。
type DeriveFloatShareRow struct {
	Code string
	Day  string
	Cap  float64 // 万股
}

// DerivedFloatShareRows 从库内两表挑出"float_share 空且可反推"的行。
// 过滤条件：turnover_rate>0、vol>0（停牌/异常日不反推，避免造出假股本）。
// 一条 SQL 在库内完成，绝不把 785 万行拉进 Go 内存。
func (d *DB) DerivedFloatShareRows(start, end string) ([]DeriveFloatShareRow, error) {
	q := `SELECT b.ts_code, b.trade_date, d.vol / b.turnover_rate
		FROM daily_basic b JOIN daily d
		  ON d.ts_code = b.ts_code AND d.trade_date = b.trade_date
		WHERE (b.float_share IS NULL OR b.float_share = 0)
		  AND b.turnover_rate > 0 AND d.vol > 0
		  AND b.trade_date >= ? AND b.trade_date <= ?
		ORDER BY b.trade_date, b.ts_code`
	if start == "" {
		start = "00000000"
	}
	if end == "" {
		end = "99999999"
	}
	rows, err := d.db.Query(q, start, end)
	if err != nil {
		return nil, fmt.Errorf("反推股本读库失败: %w", err)
	}
	defer rows.Close()
	out := []DeriveFloatShareRow{}
	for rows.Next() {
		var r DeriveFloatShareRow
		if err := rows.Scan(&r.Code, &r.Day, &r.Cap); err != nil {
			return nil, fmt.Errorf("反推股本扫描失败: %w", err)
		}
		if r.Cap <= 0 {
			continue
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// FillDerivedFloatShare 批量把反推值写进 float_share 空列。
// 只 UPDATE 空列（WHERE float_share IS NULL OR float_share = 0）——已由 tushare 写实的值
// 一律保留；单笔事务 + 逐行预编译语句，避免 785 万行逐条提交。
func (d *DB) FillDerivedFloatShare(rows []DeriveFloatShareRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`UPDATE daily_basic SET float_share = ?
		WHERE ts_code = ? AND trade_date = ? AND (float_share IS NULL OR float_share = 0)`)
	if err != nil {
		return 0, fmt.Errorf("反推股本写口准备失败: %w", err)
	}
	defer stmt.Close()
	n := int64(0)
	for _, r := range rows {
		res, err := stmt.Exec(r.Cap, r.Code, r.Day)
		if err != nil {
			return 0, fmt.Errorf("反推股本写入 %s/%s 失败: %w", r.Day, r.Code, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		n += affected
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}
