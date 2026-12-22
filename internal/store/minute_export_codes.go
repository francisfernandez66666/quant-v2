// minute_export_codes.go — 导出预烘曲线时需要的只读持仓代码并集。
// 单独放小文件避免引号/依赖膨胀；real_positions 表可能尚未创建（新库/空库），调用方忽略错误。
package store

// RealPositionCodes 返回全账号真实持仓（qty>0）的去重代码清单（升序）。
// English: distinct held codes (qty>0) across all accounts for curve export pool union.
func (d *DB) RealPositionCodes() ([]string, error) {
	rows, err := d.db.Query(`SELECT DISTINCT ts_code FROM real_positions WHERE COALESCE(qty,0) > 0 ORDER BY ts_code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return nil, err
		}
		out = append(out, code)
	}
	return out, rows.Err()
}
