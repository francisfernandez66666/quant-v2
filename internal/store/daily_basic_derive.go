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
// 纪律：反推值是近似，只填空列（WHERE float_share IS NULL OR = 0 保证），
// 绝不覆盖 tushare 已写入的真值；来源标记 derived_from_turnover 与真值分家。
// 写口用**单条 UPDATE ... FROM 集合更新**——785 万行逐行 prepare/exec 实测 7 分钟未提交，
// 集合更新一次过；读行数走 COUNT，绝不把 785 万行拉进 Go 内存。
//
// English: derive float_share from on-hand volume and turnover rate, filling NULLs only.
package store

import (
	"fmt"
)

// DailyBasicSourceDerived 反推来源标记——与 tushare 真值分家，不得冒充上游真值。
const DailyBasicSourceDerived = "derived_from_turnover"

// deriveFillSQL 唯一写口：一条集合 UPDATE，只填空列，JOIN 条件锁定同票同日。
// WHERE 守卫与 derivableCountSQL 的过滤条件必须逐字同源（否则读数与写入分家）。
const deriveFillSQL = `UPDATE daily_basic AS b
	SET float_share = d.vol / b.turnover_rate
	FROM daily AS d
	WHERE d.ts_code = b.ts_code AND d.trade_date = b.trade_date
	  AND (b.float_share IS NULL OR b.float_share = 0)
	  AND b.turnover_rate > 0 AND d.vol > 0
	  AND b.trade_date >= ? AND b.trade_date <= ?`

// derivableCountSQL 与 deriveFillSQL 同过滤条件的可反推行数（只读预检/报告）。
const derivableCountSQL = `SELECT COUNT(*) FROM daily_basic AS b
	JOIN daily AS d ON d.ts_code = b.ts_code AND d.trade_date = b.trade_date
	WHERE (b.float_share IS NULL OR b.float_share = 0)
	  AND b.turnover_rate > 0 AND d.vol > 0
	  AND b.trade_date >= ? AND b.trade_date <= ?`

// DerivedFloatShareRow 量纲自证用的一行样本（真值 + 反推值）。
type DerivedFloatShareRow struct {
	Code string
	Day  string
	Cap  float64 // 万股
}

// SelectDerivableFloatShareCount 预检可反推行数（不写库）。
func (d *DB) SelectDerivableFloatShareCount(start, end string) (int64, error) {
	if start == "" {
		start = "00000000"
	}
	if end == "" {
		end = "99999999"
	}
	var n int64
	err := d.db.QueryRow(derivableCountSQL, start, end).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("反推股本预检失败: %w", err)
	}
	return n, nil
}

// SelectDerivedFloatShareSamples 取少量样本做量纲自证（真值/反推比值应≈1）。
// 只取 LIMIT 200，绝不扫全表。
func (d *DB) SelectDerivedFloatShareSamples(start, end string, limit int) ([]DerivedFloatShareRow, error) {
	if limit <= 0 {
		limit = 200
	}
	q := `SELECT b.ts_code, b.trade_date, d.vol / b.turnover_rate
		FROM daily_basic b JOIN daily d
		  ON d.ts_code = b.ts_code AND d.trade_date = b.trade_date
		WHERE b.float_share > 0 AND b.turnover_rate > 0 AND d.vol > 0
		  AND b.trade_date >= ? AND b.trade_date <= ?
		ORDER BY b.trade_date DESC, b.ts_code LIMIT ?`
	rows, err := d.db.Query(q, start, end, limit)
	if err != nil {
		return nil, fmt.Errorf("反推样本读取失败: %w", err)
	}
	defer rows.Close()
	out := []DerivedFloatShareRow{}
	for rows.Next() {
		var r DerivedFloatShareRow
		if err := rows.Scan(&r.Code, &r.Day, &r.Cap); err != nil {
			return nil, fmt.Errorf("反推样本扫描失败: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// FillDerivedFloatShare 单条集合 UPDATE 批量填空，返回实际受影响行数。
// 只更新 (float_share IS NULL OR float_share = 0) 的行，真值一律保留（幂等）。
func (d *DB) FillDerivedFloatShare(start, end string) (int64, error) {
	if start == "" {
		start = "00000000"
	}
	if end == "" {
		end = "99999999"
	}
	res, err := d.db.Exec(deriveFillSQL, start, end)
	if err != nil {
		return 0, fmt.Errorf("反推股本集合写入失败: %w", err)
	}
	return res.RowsAffected()
}

// syncFloatShareDailySQL 把反推好的 daily_basic.float_share（万股）×10000 灌进
// stock_float_share_daily（股）——后者是 FlowCap 装配链（market_legs.go:103
// FloatSharesForCodeRange）的唯一分母真源。量纲换算系数 10000 已用 11-27 真值自证
// （sfsd/basic 比值精确 10000.0）。只补缺失行，precalc 种子/tushare 真值原样保留。
const syncFloatShareDailySQL = `INSERT INTO stock_float_share_daily (ts_code, trade_date, float_share, source)
	SELECT b.ts_code, b.trade_date, b.float_share * 10000.0, ?
	FROM daily_basic AS b
	WHERE b.float_share > 0 AND b.trade_date >= ? AND b.trade_date <= ?
	  AND NOT EXISTS (SELECT 1 FROM stock_float_share_daily s
	                  WHERE s.ts_code = b.ts_code AND s.trade_date = b.trade_date)`

// SyncDerivedFloatShareDaily 把反推股本同步到 FlowCap 装配链，返回新增行数。
// source 用独立标记，便于区分 precalc_seed_v1/tushare 真值与反推近似值。
func (d *DB) SyncDerivedFloatShareDaily(start, end string) (int64, error) {
	if start == "" {
		start = "00000000"
	}
	if end == "" {
		end = "99999999"
	}
	res, err := d.db.Exec(syncFloatShareDailySQL, DailyBasicSourceDerived, start, end)
	if err != nil {
		return 0, fmt.Errorf("同步反推股本到装配链失败: %w", err)
	}
	return res.RowsAffected()
}
