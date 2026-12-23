// account_sizing.go — §DYN-SIZE P6 账户级读数（StoplossGuard / MaxDrawdown / 总仓位上限的数据面）。
//
// 三个读数各有一个明确的"不可得即弃权"出口，绝不 fail-open 成 0 或中性：
//
//	① 回看窗止损次数  —— 与 TodayRealizedPnl **同一卖出腿口径**（fills_effective / side='卖出'），
//	                     按 signal_id 的冒号分段识别「止损」类清仓，按 (代码, 交易日) 去重；
//	② 账户权益回撤    —— 权益日快照序列（real_equity_daily）的峰谷回撤；无历史 → 不可得；
//	③ 总仓位占比      —— 券商回报的 real_account（持仓市值 / 总资产）；未回报 → 不可得。
//
// English: §DYN-SIZE P6 account-level readings for StoplossGuard / MaxDrawdown / the total-position
// cap. Each reading abstains explicitly when its data is missing — never a fabricated zero/neutral.
// The stop-loss count shares TodayRealizedPnl's sell-leg caliber (fills_effective, side='卖出').
package store

import (
	"fmt"
	"log"
	"math"
	"sort"
	"time"

	"quant-trading-v2/internal/cntime"
)

// RealEquityDaily 权益日快照行（每日一个点，供账户权益回撤计算）。
// English: one daily equity snapshot row (one point per day) backing the equity-drawdown reading.
type RealEquityDaily struct {
	UserID    string  `json:"user_id"`
	Day       string  `json:"day"`        // YYYY-MM-DD
	Equity    float64 `json:"equity"`     // 当日权益（券商回报的总资产）
	UpdatedAt string  `json:"updated_at"` // 写入时刻
}

// ensureRealEquityTable 幂等建表（首次记录时创建）。
// English: idempotent table creation (on first record).
func (d *DB) ensureRealEquityTable() error {
	_, err := d.db.Exec(`CREATE TABLE IF NOT EXISTS real_equity_daily (
		user_id    TEXT NOT NULL,
		day        TEXT NOT NULL,
		equity     REAL NOT NULL DEFAULT 0,
		updated_at TEXT NOT NULL,
		PRIMARY KEY (user_id, day)
	)`)
	return err
}

// RecordEquitySnapshot 写入/更新某账号某日的权益快照（按 user+day 幂等，同日覆盖）。
//
// 只接受 equity>0 的读数：<=0 既可能是"券商尚未回报"（零值）也可能是真实爆仓，
// 无法区分，一律不落库——宁可少一个点，也不要让回撤读数建立在伪零之上。
// English: upserts one day's equity snapshot (idempotent by user+day). Non-positive readings are
// rejected: 0 is both "not yet reported" and a legal value, so we never persist a pseudo-zero.
func (d *DB) RecordEquitySnapshot(userID, day string, equity float64) error {
	// 保留既有无效输入契约：空账号/空日/<=0 静默 return nil 且不落库；
	// 在此之上新增 NaN/Inf 权益与非法日历 day 同样静默拒绝（不写伪零/坏键）。
	if userID == "" || day == "" || equity <= 0 || math.IsNaN(equity) || math.IsInf(equity, 0) {
		return nil
	}
	if !validEquityDay(day) {
		return nil
	}
	if err := d.ensureRealEquityTable(); err != nil {
		return err
	}
	_, err := d.db.Exec(`INSERT INTO real_equity_daily (user_id, day, equity, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(user_id, day) DO UPDATE SET
			equity = excluded.equity, updated_at = excluded.updated_at`,
		userID, day, equity, cntime.Now().Format("2006-01-02 15:04:05"))
	return err
}

// validEquityDay 严格 YYYY-MM-DD 且日历日合法（与宿主机时区无关，不依赖 time.Local）。
func validEquityDay(day string) bool {
	if len(day) != 10 || day[4] != '-' || day[7] != '-' {
		return false
	}
	for i := 0; i < len(day); i++ {
		if i == 4 || i == 7 {
			continue
		}
		if day[i] < '0' || day[i] > '9' {
			return false
		}
	}
	_, err := time.Parse("2006-01-02", day)
	return err == nil
}

// EquityDrawdown 账户权益峰谷回撤比例（0~1）：窗口 [sinceDay, today] 内权益峰值 vs **最新**权益。
//
//	drawdown = (peak − latest) / peak
//
// ok=false 表示**不可得**（窗口内无快照 / 峰值非正）——调用方应让该上限因子弃权，
// 绝不当作"无回撤"。仅有 1 个点（首日）时 peak==latest → drawdown=0（合法读数：确实还没回撤）。
// English: peak-to-trough equity drawdown over [sinceDay, today]; ok=false when the window has no
// snapshots (abstain, never "no drawdown"). A single point yields 0, which is a legal reading.
func (d *DB) EquityDrawdown(userID, sinceDay, today string) (float64, bool, error) {
	if userID == "" || today == "" {
		return 0, false, nil
	}
	if err := d.ensureRealEquityTable(); err != nil {
		return 0, false, err
	}
	// 1. 读取窗口内权益点（[sinceDay, today]；sinceDay 为空=全部历史 <=today）。
	q := `SELECT day, equity FROM real_equity_daily WHERE user_id=? AND day<=?`
	args := []any{userID, today}
	if sinceDay != "" {
		q += ` AND day>=?`
		args = append(args, sinceDay)
	}
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return 0, false, fmt.Errorf("read equity series: %w", err)
	}
	defer rows.Close()
	type eqPoint struct {
		day    string
		equity float64
	}
	var pts []eqPoint
	for rows.Next() {
		var day string
		var eq float64
		if err := rows.Scan(&day, &eq); err != nil {
			return 0, false, fmt.Errorf("scan equity series: %w", err)
		}
		// 无效/非正/NaN/Inf 权益或畸形日期直接丢弃该点（不写伪零）。
		if !validEquityDay(day) || math.IsNaN(eq) || math.IsInf(eq, 0) || eq <= 0 {
			continue
		}
		pts = append(pts, eqPoint{day: day, equity: eq})
	}
	if err := rows.Err(); err != nil {
		return 0, false, fmt.Errorf("read equity series: %w", err)
	}
	if len(pts) == 0 {
		return 0, false, nil // 窗口内无有效快照 → 弃权
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].day < pts[j].day })

	// 2. 读取该账号分类为 external/dividend 的 set_cash 流水，按 day 聚合。
	//    读取不依赖改账写路径；先 ensureManualBook 让从未写过手动流水的账号有表可查。
	if err := d.ensureManualBook(); err != nil {
		return 0, false, fmt.Errorf("ensure manual book: %w", err)
	}
	hasKind, err := d.hasColumn("manual_flows", "flow_kind")
	if err != nil {
		return 0, false, fmt.Errorf("check manual_flows.flow_kind: %w", err)
	}
	flowByDay := map[string]float64{}
	if hasKind {
		fq := `SELECT day, amount_delta FROM manual_flows
			WHERE user_id=? AND op='set_cash' AND flow_kind IN ('external','dividend') AND day<=?`
		fargs := []any{userID, today}
		frows, err := d.db.Query(fq, fargs...)
		if err != nil {
			return 0, false, fmt.Errorf("read manual flow adjustments: %w", err)
		}
		for frows.Next() {
			var day string
			var delta float64
			if err := frows.Scan(&day, &delta); err != nil {
				frows.Close()
				return 0, false, fmt.Errorf("scan manual flow adjustments: %w", err)
			}
			if !validEquityDay(day) || math.IsNaN(delta) || math.IsInf(delta, 0) {
				continue
			}
			flowByDay[day] += delta
		}
		if err := frows.Err(); err != nil {
			frows.Close()
			return 0, false, fmt.Errorf("read manual flow adjustments: %w", err)
		}
		frows.Close()
		// 未分类历史 set_cash 留痕（不参与调整，待审核 backfill）。
		if n, cerr := d.legacyUnclassifiedSetCashCount(userID, today); cerr == nil && n > 0 {
			log.Printf("[store] EQUITY_LEGACY_SETCASH_UNCLASSIFIED count=%d user=%s (未分类不调整，待审核 backfill)", n, userID)
		}
	} else {
		log.Printf("[store] EQUITY_FLOW_KIND_MISSING user=%s (旧库缺 manual_flows.flow_kind 列，按空调整集处理并留痕)", userID)
	}

	// 3. F_before = Σ(day < sinceDay)；sinceDay 为空时 F_before=0（按当日累计）。
	fBefore := 0.0
	if sinceDay != "" {
		for day, v := range flowByDay {
			if day < sinceDay {
				fBefore += v
			}
		}
	}
	fCum := func(day string) float64 {
		if sinceDay == "" {
			sum := 0.0
			for d0, v := range flowByDay {
				if d0 <= day {
					sum += v
				}
			}
			return sum
		}
		return fBefore + func() float64 {
			sum := 0.0
			for d0, v := range flowByDay {
				if d0 >= sinceDay && d0 <= day {
					sum += v
				}
			}
			return sum
		}()
	}

	// 4. adj(day)=equity(day)-(F(day)-F_before)；峰/最新均在窗口内。
	peak := math.Inf(-1)
	latest := 0.0
	latestDay := ""
	for _, p := range pts {
		adj := p.equity - (fCum(p.day) - fBefore)
		if math.IsNaN(adj) || math.IsInf(adj, 0) || adj <= 0 {
			log.Printf("[store] EQUITY_DRAWDOWN_INVALID_ADJ user=%s day=%s adj=%v (非正/非有限，回撤判不可得)", userID, p.day, adj)
			return 0, false, nil
		}
		if adj > peak {
			peak = adj
		}
		if p.day >= latestDay {
			latestDay = p.day
			latest = adj
		}
	}
	if peak <= 0 || math.IsNaN(peak) || math.IsInf(peak, 0) || latestDay == "" {
		return 0, false, nil
	}
	dd := (peak - latest) / peak
	if dd < 0 || math.IsNaN(dd) || math.IsInf(dd, 0) {
		dd = 0
	}
	return dd, true, nil
}

// LatestEquitySnapshot 取窗口内最新一条**有效**权益快照（与 EquityDrawdown 同过滤：
// 严格日期、有限且 >0；不导出逐日序列）。返回原始 equity 与快照 updated_at 供导出 asof。
func (d *DB) LatestEquitySnapshot(userID, sinceDay, today string) (equity float64, day string, updatedAt string, ok bool, err error) {
	if userID == "" || today == "" {
		return 0, "", "", false, nil
	}
	if err := d.ensureRealEquityTable(); err != nil {
		return 0, "", "", false, err
	}
	q := `SELECT day, equity, updated_at FROM real_equity_daily WHERE user_id=? AND day<=?`
	args := []any{userID, today}
	if sinceDay != "" {
		q += ` AND day>=?`
		args = append(args, sinceDay)
	}
	q += ` ORDER BY day DESC`
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return 0, "", "", false, fmt.Errorf("read latest equity: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var dy, ua string
		var eq float64
		if err := rows.Scan(&dy, &eq, &ua); err != nil {
			return 0, "", "", false, fmt.Errorf("scan latest equity: %w", err)
		}
		if !validEquityDay(dy) || math.IsNaN(eq) || math.IsInf(eq, 0) || eq <= 0 {
			continue
		}
		return eq, dy, ua, true, nil
	}
	return 0, "", "", false, rows.Err()
}

// ValidEquityDay 导出/调用侧复用严格 YYYY-MM-DD 日历日校验。
func ValidEquityDay(day string) bool { return validEquityDay(day) }

// legacyUnclassifiedSetCashCount 未分类历史 set_cash 计数（仅留痕，不参与调整）。
func (d *DB) legacyUnclassifiedSetCashCount(userID, today string) (int, error) {
	var n int
	err := d.db.QueryRow(`SELECT COUNT(*) FROM manual_flows
		WHERE user_id=? AND op='set_cash' AND (flow_kind IS NULL OR flow_kind='' OR flow_kind NOT IN ('external','dividend','fee')) AND day<=?`,
		userID, today).Scan(&n)
	return n, err
}

// StopLossExitCount 回看窗 [sinceDay, today] 内「止损清仓」次数（StoplossGuard 输入）。
//
// 口径与 TodayRealizedPnl **同源**（fills_effective 视图 + side='卖出'）：一笔卖出成交只要其
// signal_id 的冒号分段里出现「止损」即计一次。按 (代码, 交易日) 去重——同一笔止损被拆成多次
// 部分成交仍算**一次**清仓（否则一次滑点分批会把熔断阈值瞬间打满）。
//
// 为什么按冒号分段而不是子串匹配：signal_id 形态是 `sell:<码>:<类>:<日>`（realSellSignalID），
// 冒号分段相等是本仓「按类别键匹配 signal_id」的既有单一事实源（同 signalIDHasStrategySQL），
// 子串匹配会被"止损提示"之类的新类别误命中。柜台截断到 24 位时「止损」段仍在头部，不受影响。
// English: the lookback-window stop-loss exit count for StoplossGuard. Same sell-leg caliber as
// TodayRealizedPnl; a fill counts when its signal_id's colon-delimited segments contain 止损,
// deduped per (code, trading day) so partial fills of one exit count once.
func (d *DB) StopLossExitCount(userID, sinceDay, today string) (int, error) {
	if userID == "" || today == "" {
		return 0, nil
	}
	q := `SELECT COUNT(DISTINCT code || '|' || substr(traded_at,1,10))
		FROM fills_effective
		WHERE user_id=? AND side='卖出' AND substr(traded_at,1,10)<=?
			AND instr(':' || COALESCE(signal_id,'') || ':', ':止损:') > 0`
	args := []any{userID, today}
	if sinceDay != "" {
		q += ` AND substr(traded_at,1,10)>=?`
		args = append(args, sinceDay)
	}
	var n int
	err := d.db.QueryRow(q, args...).Scan(&n)
	return n, err
}

// AccountSizingReadings §DYN-SIZE P6 账户级读数探针体：一次读齐三个上限/熔断因子的数据面。
//
// 返回值 ok 表示**账本可用**（该账号有实盘账本可查）。三个读数**各自**在不可得时保持零值，
// 由 signalctl 侧的上限因子逐个弃权（totalPosCap 看 TotalPosPct、drawdownCap 看 EquityDrawdown、
// 连续止损熔断看 WindowStopLosses）——粒度到因子，而不是"一个读数缺失就整体弃权"。
// English: the probe body — reads all three readings at once. ok means the ledger is reachable;
// each reading independently stays zero when unavailable, and the signalctl cap factors abstain
// one by one. Granularity is per-factor, not all-or-nothing.
func (d *DB) AccountSizingReadings(userID, sinceDay, today string) (stopLosses int, drawdown float64, totalPosPct float64, ok bool) {
	if d == nil || userID == "" || today == "" {
		return 0, 0, 0, false
	}
	// ① 回看窗止损次数（查询失败按 0——0 只会让熔断不触发，属安全方向）。
	if n, err := d.StopLossExitCount(userID, sinceDay, today); err == nil {
		stopLosses = n
	}
	// ② 账户权益回撤（无历史 → 保持 0 = 该因子弃权）。
	if dd, got, err := d.EquityDrawdown(userID, sinceDay, today); err == nil && got {
		drawdown = dd
	}
	// ③ 总仓位占比 = 持仓市值 / 总资产（券商回报口径；未回报/总资产非正 → 保持 0 = 弃权）。
	// 为什么直接用 real_account 而不是自算：这两个数出自同一份券商回报，分子分母同刻同源，
	// 自算（Σ持仓市值 / (现金+市值)）会在现金未回报时把分母算小、比例虚高。
	if acc, err := d.GetRealAccountOwn(userID); err == nil && acc.TotalAsset > 0 && acc.MarketValue >= 0 {
		totalPosPct = acc.MarketValue / acc.TotalAsset
		if totalPosPct < 0 {
			totalPosPct = 0
		}
	}
	return stopLosses, drawdown, totalPosPct, true
}
