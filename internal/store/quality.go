// Package store — 股票池质控筛选（全市场回测前置过滤）。
// 剔除 ST/风险警示、退市整理期、多年连续亏损、长期地量股，并保证近期有足够行情，
// 让全量回测建立在可用交易标的池上而非简单的 maxstocks=300 字母序截断。
// English: quality screening for the full-market backtest universe.
package store

import (
	"fmt"
	"log"
	"quant-trading-v2/internal/cntime"
	"strings"
)

// StockScreen 股票池质控筛选条件。
// zero-value ExcludeST/ExcludeDelist 为 false 时不剔除；其余 0 值自然禁用。
type StockScreen struct {
	// ExcludeST 剔除名称含 ST/退 的股票（含 *ST/风险警示/退市整理）。默认建议 true。
	ExcludeST bool
	// ExcludeDelist 剔除已退市/濒临退市（stocks.delist_date 非空）。默认建议 true。
	ExcludeDelist bool
	// MaxLossYears 连续年度净利亏损≥N 年剔除（按 income 年度报告 end_date LIKE %1231、
	// n_income_attr_p<0 计年数）。0=不查。默认建议 2。
	MaxLossYears int
	// MinRecentBars 近 WindowDays 个交易日内最少日线根数（0=不设，默认建议 20）。
	MinRecentBars int
	// WindowDays 流动性统计窗口（交易日，默认 60；<1 视为 60）。
	WindowDays int
	// MinAvgAmount 近 WindowDays 交易日日均成交额下限（元，0=不设，默认建议 3000万=3e7）。
	MinAvgAmount float64
	// End 筛选窗口结束日 YYYYMMDD（空=最近交易日/今天）。
	End string
}

// DefaultQualityScreen 全市场回测默认质控口径：剔 ST/退市、连续两年以上亏损、地量股，
// 并要求近 60 个交易日至少有 20 根日线（滤掉长期停牌/新上市无行情标的）。
// English: default quality screen — drop ST/delisted, multi-year loss, illiquid names.
func DefaultQualityScreen() StockScreen {
	return StockScreen{
		ExcludeST:     true,
		ExcludeDelist: true,
		MaxLossYears:  2,
		MinRecentBars: 20,
		WindowDays:    60,
		MinAvgAmount:  3e7, // 3000 万元
	}
}

// ScreenedCodes 返回通过质控筛选的股票代码（ORDER BY ts_code，与 StockCodes 同为全量口径）。
// 任一 SQL 查询失败即返回错误；筛选是交集语义：剔除集合用多层 EXISTS/NOT EXISTS 合并。
// English: returns the quality-screened stock universe (sorted); intersection of all active filters.
func (d *DB) ScreenedCodes(s StockScreen) ([]string, error) {
	end := strings.TrimSpace(s.End)
	if end == "" {
		end = cntime.Now().Format("20060102")
	}
	// 统计窗口结束日：有 trade_cal 用最近一个开盘日，否则用 End 本身。
	if d := d.nearBy(end, 0); d != "" {
		end = d
	}
	// 流动性窗口起点：从 trade_cal 往前取 WindowDays 个开盘日（无数据时兜底 End）。
	wd := s.WindowDays
	if wd < 1 {
		wd = 60
	}
	cutoff := d.nearBy(end, wd)
	if cutoff == "" {
		cutoff = end
	}

	// 基础剔除集：ST/风险警示/退市整理名称 + 已退市。
	var conds []string
	if s.ExcludeST {
		conds = append(conds, "(s.name NOT LIKE '%ST%' AND s.name NOT LIKE '%退%' AND s.name IS NOT NULL)")
	}
	if s.ExcludeDelist {
		conds = append(conds, "(COALESCE(s.delist_date,'') = '' OR s.delist_date > ?)")
	}

	// 连续亏损股票集（仅统计有年度利润表数据的标的）。
	lose := map[string]bool{}
	if s.MaxLossYears > 0 {
		// 统计每只股票年报（end_date 以 1231 结尾）净利润为负的年数。
		rows, err := d.db.Query(`SELECT ts_code, COUNT(*) FROM income
			WHERE end_date LIKE '%1231' AND n_income_attr_p < 0
			GROUP BY ts_code HAVING COUNT(*) >= ?`, s.MaxLossYears)
		if err != nil {
			return nil, fmt.Errorf("亏损筛选: %w", err)
		}
		// 逐行标记连亏年数超限的股票到 lose 集合。
		for rows.Next() {
			var code string
			var n int
			if err := rows.Scan(&code, &n); err != nil {
				rows.Close()
				return nil, err
			}
			lose[code] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	// 流动性/近期行情：近 cutoff 起各票根数与日均额。
	liq := map[string]struct {
		Bars int
		Amt  float64
	}{}
	if s.MinRecentBars > 0 || s.MinAvgAmount > 0 {
		// 近 cutoff 后每只股票的根数与平均成交额。
		rows, err := d.db.Query(`SELECT ts_code, COUNT(*), AVG(amount) FROM daily
			WHERE trade_date >= ? GROUP BY ts_code`, cutoff)
		if err != nil {
			return nil, fmt.Errorf("流动性筛选: %w", err)
		}
		// 逐行记录根数与日均成交额到 liq 集合。
		for rows.Next() {
			var code string
			var bars int
			var amt float64
			if err := rows.Scan(&code, &bars, &amt); err != nil {
				rows.Close()
				return nil, err
			}
			liq[code] = struct {
				Bars int
				Amt  float64
			}{bars, amt}
		}
		// 遍历完检查游标错误。
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	// §0929SCALE-⑩ 量纲换算系数：MinAvgAmount 的阈值口径是"元"（默认 3e7＝3000 万），
	// 而下面比较用的是 `AVG(amount)` —— 库里若存在千元口径行（tushare 装载腿的历史形态），
	// 这一条会把整池股票**全部剔掉且不报错**。系数由与落库抽检同一把尺子决定
	// （ProbeDailyAmountScale），只有"整日都是千元"才抬 1000，混源/双重换算不猜系数、只报警。
	// English: §0929SCALE-⑩ — the liquidity threshold is in CNY, so scale the read side by the
	// probe's verdict instead of trusting the loader's comment.
	amountFactor := 1.0
	if s.MinAvgAmount > 0 {
		f, pr, err := d.AmountCaliberFactor(end)
		if err != nil {
			// 抽检自身失败不拦筛选（与 §ADJ-BASIS 同姿势：降级但要留 P1 噪声，不许静默）。
			log.Printf("[store] WARN §0929SCALE 量纲抽检读取失败，流动性阈值按元口径原样判（可能整批剔票）：%v", err)
		} else {
			amountFactor = f
			if pr.Red() {
				log.Printf("[store] WARN §0929SCALE 成交额量纲抽检判红 verdict=%s rows=%d median=%.4f：%s；"+
					"本次质控系数=%.0f（混源与双重换算没有安全的标量系数，须先修数据再筛池）",
					pr.Verdict, pr.Rows, pr.MedianRatio, pr.Reason, amountFactor)
			}
		}
	}

	// 股票池主查询：前面命中的条件按顺序拼成 WHERE，参数与占位符一一对应，
	// 排除退市股时把区间末作为「上市截止日期」传进去。
	sql := `SELECT s.ts_code FROM stocks s`
	if len(conds) > 0 {
		sql += ` WHERE ` + strings.Join(conds, " AND ")
	}
	sql += ` ORDER BY s.ts_code`
	var args []any
	if s.ExcludeDelist {
		args = append(args, end)
	}
	rows, err := d.db.Query(sql, args...)
	if err != nil {
		return nil, fmt.Errorf("质控股票池: %w", err)
	}
	defer rows.Close()

	// 最终过滤并输出：全量股票逐只核对亏损/流动性条件。
	var out []string
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return nil, err
		}
		// 连续亏损年数超标 → 剔除。
		if lose[code] {
			continue
		}
		// 根数/日均额不达标 → 剔除（未在 liq 中视为 0 数据）。
		if s.MinRecentBars > 0 || s.MinAvgAmount > 0 {
			l, ok := liq[code]
			if !ok {
				continue
			}
			if s.MinRecentBars > 0 && l.Bars < s.MinRecentBars {
				continue
			}
			if s.MinAvgAmount > 0 && l.Amt*amountFactor < s.MinAvgAmount {
				continue
			}
		}
		out = append(out, code)
	}
	return out, rows.Err()
}

// nearBy 返回以 ref 为基准第 offset 个历史开盘日（offset=0 返回最近开盘日）；
// trade_cal 无对应行时返回 ""。offset 从 0 开始：0=最新开盘日，1=上一个开盘日，以此类推。
// §CAL-COVER-GO 登记（本批不改判据）：ref 若等于今日而日历末行停在昨天，这里拿到的
// "最近开盘日"就是昨天——调用方无从分辨"昨天确实休市"与"日历没在维护"。同一张失明的表
// 还喂着 TradeDates（store.go）与行情新鲜度自检；后者已加 covers_today 独立腿，这两处
// 属日龄口径、改动会牵动质量评分基线，按另立一批裁（与 owner 已登的引擎侧加固同账）。
// English: returns the offset-th open trading day at-or-before ref (0 = most recent);
// "" when no such calendar row exists.
func (d *DB) nearBy(ref string, offset int) string {
	var cal string
	err := d.db.QueryRow(`SELECT cal_date FROM trade_cal
		WHERE is_open=1 AND cal_date <= ? ORDER BY cal_date DESC LIMIT 1 OFFSET ?`, ref, offset).Scan(&cal)
	if err != nil {
		return ""
	}
	return cal
}
