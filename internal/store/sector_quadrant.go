// §W10 板块四象限观测/评估的存储层（2026-12-08）。
//
// 观测行由烘参脚本写（live.db.sector_quadrant_obs，与载体同一次计算）。本文件只补三件
// 观测行自己算不出来的事：
//
//	① 前瞻 1/3/5 日板块收益与当日振幅回填 —— 要用 trading.db.daily（日线）与
//	   live.db.sector_members（行业成分），烘参进程里两个库都在跑，把回填塞进它会让
//	   "估值烘参"多背一份历史窗口查询；放在收盘后的研究链里跑更合适。
//	② 评估结果落 sector_quadrant_evals（优化任务每跑一次写一行，可回溯）。
//	③ 读面查询（当前象限 / 历史评估）。
//
// 阈值不在这里：判据的唯一真源仍是 internal/config/carrier_knobs.go，本层只做
// "按给定阈值统计"与"回填原始读数"，一行判据都不复制（否则两个地方会漂）。
// English: storage layer for the sector-quadrant observation/evaluation tables. The observation
// rows are written by the hot-reload baker (same computation the carrier sees); this file only
// backfills forward returns/amplitude from daily bars + sector membership, persists evaluation
// rows, and serves the read side. Thresholds stay in internal/config/carrier_knobs.go — no rules
// are duplicated here.
package store

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

// SectorQuadrantObs 一行四象限观测（sector_quadrant_obs）。
// English: one sector-quadrant observation row.
type SectorQuadrantObs struct {
	Day      string
	Sector   string
	RPS20    float64
	Mom5     float64
	Mom20    float64
	Crowd    float64
	CrowdPct float64
	Breadth  float64
	State    string
	Fwd1     float64
	Fwd3     float64
	Fwd5     float64
	AmpPct   float64
	// Has* 标记"这一格真的有读数"：读面的 float64 零值与"读数就是 0"分不开，
	// 不加标记就只能把 NULL 画成 0（页面上的 0.00 会被读成"板块横盘"，是假读数）。
	// English: Has* flags distinguish a real 0 reading from a NULL cell.
	HasRPS20    bool
	HasMom5     bool
	HasMom20    bool
	HasCrowd    bool
	HasCrowdPct bool
	HasBreadth  bool
	HasFwd1     bool
	HasFwd3     bool
	HasFwd5     bool
	HasAmpPct   bool
	ParamsRaw   string
}

// SectorQuadrantEvalRow 一行象限评估（sector_quadrant_evals）。
// English: one persisted quadrant evaluation.
type SectorQuadrantEvalRow struct {
	ID           int64
	TaskID       int64
	ParamsJSON   string
	OffenseRet   float64
	OverheatRet  float64
	LatentRet    float64
	RetreatRet   float64
	OffenseTRate float64
	MaxDD        float64
	Objective    float64
	CreatedAt    string
}

// SectorQuadrantBackfillStats 回填读数（日志与任务 result_text 用）。
// English: backfill counters surfaced in logs and the task result text.
type SectorQuadrantBackfillStats struct {
	ScannedDays int // 扫到的待回填日
	FilledDays  int // 至少写了一格（fwd/amp）的日子
	Rows        int // 实际更新的观测行数
	NoCalendar  int // daily 里查不到该日（日线还没装）而跳过的日子
}

// code6 把 000995.SZ / 000995 统一成 6 位纯代码（sector_members 存 6 位，daily 存带后缀）。
// English: normalizes ts_code to the bare 6-digit form used by sector_members.
func code6(tsCode string) string {
	head := tsCode
	if i := strings.IndexByte(head, '.'); i >= 0 {
		head = head[:i]
	}
	if len(head) == 6 && isDigits(head) {
		return head
	}
	return ""
}

func isDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

// medianF 中位数（空集返回 0，由调用方用 ok 区分"没有样本"与"中位数是 0"）。
// English: median of the sample; callers use the returned ok flag to tell "no sample" from 0.
func medianF(vals []float64) (float64, bool) {
	if len(vals) == 0 {
		return 0, false
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid], true
	}
	return (cp[mid-1] + cp[mid]) / 2.0, true
}

// SectorMemberCodes 板块 → 成员 6 位代码（去重）。L2（东财二级）优先于 csrc 回落档。
// English: sector → member 6-digit codes, L2 (East-Money level-2) ahead of the CSRC fallback.
func (d *DB) SectorMemberCodes() (map[string][]string, error) {
	rows, err := d.db.Query(`SELECT sector, ts_code FROM sector_members
		ORDER BY CASE level WHEN 'L2' THEN 0 ELSE 1 END, sector, ts_code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	seen := map[string]map[string]bool{}
	for rows.Next() {
		var sector, code string
		if err := rows.Scan(&sector, &code); err != nil {
			return nil, err
		}
		sector = strings.TrimSpace(sector)
		c := code6(code)
		if sector == "" || c == "" {
			continue
		}
		if seen[sector] == nil {
			seen[sector] = map[string]bool{}
		}
		if seen[sector][c] {
			continue
		}
		seen[sector][c] = true
		out[sector] = append(out[sector], c)
	}
	return out, rows.Err()
}

// SectorCodeMap 个股 6 位代码 → 板块名，L2（东财二级）优先于 csrc 回落档。
// ★ 与 SectorMemberCodes 共用同一条 ORDER BY，因为它是**同一份快照的另一个方向**：
//
//	sector_members 在同步源不可用时回落证监会门类（level='L2' 但 source='csrc'，
//	板块名形如 "C15酒、饮料和精制茶制造业"），而 sector_quadrant_obs 的 sector 列与
//	params.sector_state 的键**正是这份名字**（烘参读的是同一条 SELECT）。
//	那天拿东财名的 sector_map（"黄金/饲料/黑色家电"）来查象限表会 100% 未命中，
//	第 7 因子对全体票静默弃权，而读面上只有一片安静的"弃权"（§14.7 缺口 B）。
//
// 象限腿因此必须用这个口做连接键；**资金流板块腿继续用东财 sector_map**（它要 join
// sector_flow_daily.sector，那份是东财名），两件事绝不能合成一份表。
// English: code → sector name from sector_members, L2 ahead of the CSRC fallback — the same
//
//	snapshot SectorMemberCodes walks. The quadrant leg must use this key; the money-flow
//	sector leg must keep the EastMoney map (it joins sector_flow_daily.sector).
func (d *DB) SectorCodeMap() (map[string]string, error) {
	rows, err := d.db.Query(`SELECT sector, ts_code FROM sector_members
		ORDER BY CASE level WHEN 'L2' THEN 0 ELSE 1 END, sector, ts_code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var sector, code string
		if err := rows.Scan(&sector, &code); err != nil {
			return nil, err
		}
		sector = strings.TrimSpace(sector)
		c := code6(code)
		if sector == "" || c == "" {
			continue
		}
		// 先到先得：L2 行排在前面，所以同一只票的 L2 归属赢过 csrc 回落档。
		if _, ok := out[c]; !ok {
			out[c] = sector
		}
	}
	return out, rows.Err()
}

// SectorQuadrantObsRange 读 [from, to] 区间的观测行（升序）。
// English: reads observation rows in [from,to], ascending.
func (d *DB) SectorQuadrantObsRange(from, to string) ([]SectorQuadrantObs, error) {
	q := `SELECT day, sector, rps20, mom5, mom20, crowd, crowd_pct, breadth, state,
			fwd1, fwd3, fwd5, amp_pct, COALESCE(params_json,'')
		FROM sector_quadrant_obs`
	args := []any{}
	if from != "" && to != "" {
		q += ` WHERE day >= ? AND day <= ?`
		args = append(args, from, to)
	} else if from != "" {
		q += ` WHERE day >= ?`
		args = append(args, from)
	} else if to != "" {
		q += ` WHERE day <= ?`
		args = append(args, to)
	}
	q += ` ORDER BY day, sector`
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SectorQuadrantObs
	for rows.Next() {
		var o SectorQuadrantObs
		var rps, m5, m20, crowd, cpct, breadth, f1, f3, f5, amp sql.NullFloat64
		var state sql.NullString
		if err := rows.Scan(&o.Day, &o.Sector, &rps, &m5, &m20, &crowd, &cpct, &breadth,
			&state, &f1, &f3, &f5, &amp, &o.ParamsRaw); err != nil {
			return nil, err
		}
		o.RPS20, o.HasRPS20 = rps.Float64, rps.Valid
		o.Mom5, o.HasMom5 = m5.Float64, m5.Valid
		o.Mom20, o.HasMom20 = m20.Float64, m20.Valid
		o.Crowd, o.HasCrowd = crowd.Float64, crowd.Valid
		o.CrowdPct, o.HasCrowdPct = cpct.Float64, cpct.Valid
		o.Breadth, o.HasBreadth = breadth.Float64, breadth.Valid
		o.State = state.String
		o.Fwd1, o.HasFwd1 = f1.Float64, f1.Valid
		o.Fwd3, o.HasFwd3 = f3.Float64, f3.Valid
		o.Fwd5, o.HasFwd5 = f5.Float64, f5.Valid
		o.AmpPct, o.HasAmpPct = amp.Float64, amp.Valid
		out = append(out, o)
	}
	return out, rows.Err()
}

// SectorQuadrantObsLatest 最近一个观测日的全部行（读面「当前象限」用）。
// English: all rows of the newest observation day (for the current-quadrant read side).
func (d *DB) SectorQuadrantObsLatest() (string, []SectorQuadrantObs, error) {
	var day sql.NullString
	if err := d.db.QueryRow(`SELECT MAX(day) FROM sector_quadrant_obs`).Scan(&day); err != nil {
		if err == sql.ErrNoRows {
			return "", nil, nil
		}
		return "", nil, err
	}
	if !day.Valid || day.String == "" {
		return "", nil, nil
	}
	rows, err := d.SectorQuadrantObsRange(day.String, day.String)
	return day.String, rows, err
}

// SectorQuadrantRecentDays 最近 limit 个观测日的全部行（升序）。读面「每日象限」用：
// 逐日回看只能取真实观测日，不能按自然日推（周末/节假日没有 obs 行）。
// English: all rows of the newest `limit` observation days, ascending — for the per-day matrix.
func (d *DB) SectorQuadrantRecentDays(limit int) ([]SectorQuadrantObs, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := d.db.Query(`SELECT DISTINCT day FROM sector_quadrant_obs
		ORDER BY day DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	var days []string
	for rows.Next() {
		var day string
		if err := rows.Scan(&day); err != nil {
			rows.Close()
			return nil, err
		}
		days = append(days, day)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(days) == 0 {
		return nil, nil
	}
	// days 是降序；取最小日到最大日整段（这段里的每一天都在最近 limit 天内）。
	from, to := days[len(days)-1], days[0]
	return d.SectorQuadrantObsRange(from, to)
}

// BackfillSectorQuadrantForward 按日幂等回填前瞻 1/3/5 日收益与当日振幅。
//
// 口径（写死，别处不再自己算）：
//   - 板块收益 = 该板块成员各自「收盘价相对观测日收盘价」的涨幅**中位数**；
//     成员口径来自 sector_members（L2 优先），与烘参的 sector_map 同源；
//   - 前瞻日只看 daily 里真实存在的交易日（不按自然日推），目标日 > until 就不填；
//   - 振幅 = 成员当日 (high-low)/pre_close 的中位数，pre_close 缺失的成员剔除；
//   - 不足一个成员样本就整格不填（NULL），绝不用 0 冒充"没有涨"。
//
// 幂等：只动 fwd*/amp_pct 四列，已填的格用 COALESCE 保留；重复跑不会改写历史值。
// English: idempotent daily backfill of forward 1/3/5-day sector returns and same-day amplitude.
// Returns are member medians; only real trading days from `daily` count; missing samples stay NULL
// (never 0). Only the four derived columns are touched, and existing values win.
func (d *DB) BackfillSectorQuadrantForward(until string, maxDays int) (SectorQuadrantBackfillStats, error) {
	// 兼容入口：观测与日线同库时行为不变（历史调用点/用例都走这里）。
	// English: compatibility entry — observation and daily bars in the same DB.
	return d.BackfillSectorQuadrantForwardWith(d, until, maxDays)
}

// BackfillSectorQuadrantForwardWith 与 BackfillSectorQuadrantForward 同口径，但把"读日线"
// 单独交给 bars：生产上观测行在 live.db，而全市场日线只装在 trading.db（live.db 只有
// 持仓/估值的几十只票），同库回填会让每一天都判成"无日历"、fwd1/3/5 结构性全 NULL。
// 写回仍落在 receiver（live.db），sector_members 也继续从 receiver 读（它只在 live.db）。
// English: same semantics as BackfillSectorQuadrantForward, but daily bars come from `bars`.
// In production observations live in live.db while full-market daily bars live in trading.db;
// reading both from live.db makes every day look like "no calendar" and forward returns stay NULL.
func (d *DB) BackfillSectorQuadrantForwardWith(bars *DB, until string, maxDays int) (SectorQuadrantBackfillStats, error) {
	var st SectorQuadrantBackfillStats
	if bars == nil {
		bars = d
	}
	if strings.TrimSpace(until) == "" {
		return st, fmt.Errorf("store: 四象限回填缺少 until")
	}
	if maxDays <= 0 {
		maxDays = 60
	}
	// 待回填日：前瞻或振幅任一为空。升序（先还旧账：旧的更容易已经具备全部目标日）。
	rows, err := d.db.Query(`SELECT DISTINCT day FROM sector_quadrant_obs
		WHERE (fwd5 IS NULL OR amp_pct IS NULL) AND day <= ?
		ORDER BY day ASC LIMIT ?`, until, maxDays)
	if err != nil {
		return st, err
	}
	var days []string
	for rows.Next() {
		var day string
		if err := rows.Scan(&day); err != nil {
			rows.Close()
			return st, err
		}
		days = append(days, day)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return st, err
	}
	st.ScannedDays = len(days)
	if len(days) == 0 {
		return st, nil
	}
	members, err := d.SectorMemberCodes()
	if err != nil {
		return st, err
	}
	if len(members) == 0 {
		return st, fmt.Errorf("store: sector_members 为空，四象限前瞻收益无法回填")
	}

	type upd struct {
		day, sector           string
		fwd1, fwd3, fwd5, amp *float64
	}
	var updates []upd
	for _, day := range days {
		// 该日及其后 5 个交易日（来自日线库 daily，紧凑日）。
		cal, err := bars.tradeDaysFrom(day, 6)
		if err != nil {
			return st, err
		}
		if len(cal) == 0 || cal[0] != day {
			st.NoCalendar++
			continue
		}
		// 目标日必须 ≤ until（否则那天还没过完，前瞻收益不成立）。
		var targets []string
		for _, t := range cal {
			if t <= until {
				targets = append(targets, t)
			}
		}
		dayBars, err := bars.dailyBarsOnDays(targets)
		if err != nil {
			return st, err
		}
		// 当日若没有行情 baseline（停牌/缺日线），整日计一次"无日历"并跳过，
		// 绝不拿 0 冒充前向收益。
		// English: no baseline bars for the day -> count it as no-calendar and skip.
		base := dayBars[day] // code6 → close
		if len(base) == 0 {
			st.NoCalendar++
			continue
		}
		// 当日观测行：下面按板块把成员当天的收盘/振幅聚合成中位数。
		// English: read the day's observation rows, then aggregate per sector below.
		dayRows, err := d.SectorQuadrantObsRange(day, day)
		if err != nil {
			return st, err
		}
		filled := false
		for _, o := range dayRows {
			codes := members[o.Sector]
			if len(codes) == 0 {
				continue
			}
			u := upd{day: day, sector: o.Sector}
			// 振幅（观测日当天即可算）。
			if !o.HasAmpPct {
				var amps []float64
				for _, c := range codes {
					b := dayBars[day][c]
					if b.preClose <= 0 || b.high <= 0 || b.low <= 0 {
						continue
					}
					amps = append(amps, (b.high-b.low)/b.preClose)
				}
				if v, ok := medianF(amps); ok && isFinite(v) {
					u.amp = &v
				}
			}
			// 前瞻收益：目标日 D+N 存在才填。
			for _, spec := range []struct {
				n   int
				has bool
				ptr **float64
			}{
				{1, o.HasFwd1, &u.fwd1},
				{3, o.HasFwd3, &u.fwd3},
				{5, o.HasFwd5, &u.fwd5},
			} {
				if spec.has {
					continue
				}
				target := nthTarget(cal, spec.n, until)
				if target == "" {
					continue
				}
				var rets []float64
				for _, c := range codes {
					bc := base[c]
					bt, ok := dayBars[target][c]
					if !ok || bc.close <= 0 || bt.close <= 0 {
						continue
					}
					rets = append(rets, bt.close/bc.close-1.0)
				}
				if v, ok := medianF(rets); ok && isFinite(v) {
					*spec.ptr = &v
				}
			}
			// 三档前瞻与振幅都没算出来 ⇒ 这格整体不写（NULL 保持 NULL，绝不拿 0 冒充）。
			// English: nothing computed -> skip this row entirely; never fake a 0.
			if u.fwd1 == nil && u.fwd3 == nil && u.fwd5 == nil && u.amp == nil {
				continue
			}
			updates = append(updates, u)
			filled = true
		}
		if filled {
			st.FilledDays++
		}
	}
	if len(updates) == 0 {
		return st, nil
	}
	// 批量回填走单事务：COALESCE 只补空格子，已有读数一格都不覆盖。
	// English: single transaction; COALESCE fills only empty cells, never overwrites readings.
	tx, err := d.db.Begin()
	if err != nil {
		return st, err
	}
	stmt, err := tx.Prepare(`UPDATE sector_quadrant_obs
		SET fwd1=COALESCE(?,fwd1), fwd3=COALESCE(?,fwd3), fwd5=COALESCE(?,fwd5),
		    amp_pct=COALESCE(?,amp_pct)
		WHERE day=? AND sector=?`)
	if err != nil {
		tx.Rollback()
		return st, err
	}
	defer stmt.Close()
	for _, u := range updates {
		if _, err := stmt.Exec(nullF(u.fwd1), nullF(u.fwd3), nullF(u.fwd5), nullF(u.amp),
			u.day, u.sector); err != nil {
			tx.Rollback()
			return st, err
		}
	}
	if err := tx.Commit(); err != nil {
		return st, err
	}
	st.Rows = len(updates)
	return st, nil
}

// tradeDaysFrom 从 start 起（含）最多 n 个 daily 里出现过的交易日（升序、紧凑）。
// English: up to n trading days from `start` (inclusive), ascending, compact form.
func (d *DB) tradeDaysFrom(start string, n int) ([]string, error) {
	rows, err := d.db.Query(`SELECT DISTINCT trade_date FROM daily
		WHERE trade_date >= ? ORDER BY trade_date ASC LIMIT ?`, start, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var day string
		if err := rows.Scan(&day); err != nil {
			return nil, err
		}
		out = append(out, day)
	}
	return out, rows.Err()
}

type dailyBar struct {
	close, high, low, preClose float64
}

// dailyBarsOnDays 读若干交易日全部股票的日线（code6 → bar）。整表按日扫比按 5500 只代码
// 拼 IN 更省事：一天约 5500 行，6 天 3 万多行，代价可接受。
// English: loads daily bars for the given trading days keyed by bare 6-digit code.
func (d *DB) dailyBarsOnDays(days []string) (map[string]map[string]dailyBar, error) {
	out := map[string]map[string]dailyBar{}
	if len(days) == 0 {
		return out, nil
	}
	ph := make([]string, len(days))
	args := make([]any, len(days))
	for i, day := range days {
		ph[i] = "?"
		args[i] = day
	}
	rows, err := d.db.Query(`SELECT trade_date, ts_code, close, high, low, pre_close FROM daily
		WHERE trade_date IN (`+strings.Join(ph, ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var day, tsCode string
		var c, h, l, pc sql.NullFloat64
		if err := rows.Scan(&day, &tsCode, &c, &h, &l, &pc); err != nil {
			return nil, err
		}
		code := code6(tsCode)
		if code == "" {
			continue
		}
		m := out[day]
		if m == nil {
			m = map[string]dailyBar{}
			out[day] = m
		}
		m[code] = dailyBar{close: c.Float64, high: h.Float64, low: l.Float64, preClose: pc.Float64}
	}
	return out, rows.Err()
}

// nthTarget 第 n 个前瞻交易日（cal 的第 n 项，且必须 ≤ until）；不可得返回空串。
// English: the n-th forward trading day from the calendar, or "" when not yet available.
func nthTarget(cal []string, n int, until string) string {
	if n < 1 || n >= len(cal) {
		return ""
	}
	t := cal[n]
	if t > until {
		return ""
	}
	return t
}

func nullF(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

func isFinite(v float64) bool { return !(v != v) && v < 1e308 && v > -1e308 }

// SaveSectorQuadrantEval 落一行评估。task_id=0 表示手动/一次性调用（无队列任务）。
// English: persists one evaluation row; task_id 0 means an ad-hoc call with no queue task.
func (d *DB) SaveSectorQuadrantEval(e SectorQuadrantEvalRow) (int64, error) {
	res, err := d.db.Exec(`INSERT INTO sector_quadrant_evals
		(task_id, params_json, offense_ret, overheat_ret, latent_ret, retreat_ret,
		 offense_t_rate, max_dd, objective, created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)`,
		e.TaskID, e.ParamsJSON, e.OffenseRet, e.OverheatRet, e.LatentRet, e.RetreatRet,
		e.OffenseTRate, e.MaxDD, e.Objective, e.CreatedAt)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListSectorQuadrantEvals 最近的评估行（倒序）。
// English: newest evaluation rows first.
func (d *DB) ListSectorQuadrantEvals(limit int) ([]SectorQuadrantEvalRow, error) {
	if limit <= 0 {
		limit = 30
	}
	rows, err := d.db.Query(`SELECT id, COALESCE(task_id,0), COALESCE(params_json,''),
			COALESCE(offense_ret,0), COALESCE(overheat_ret,0), COALESCE(latent_ret,0),
			COALESCE(retreat_ret,0), COALESCE(offense_t_rate,0), COALESCE(max_dd,0),
			COALESCE(objective,0), COALESCE(created_at,'')
		FROM sector_quadrant_evals ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SectorQuadrantEvalRow
	for rows.Next() {
		var e SectorQuadrantEvalRow
		if err := rows.Scan(&e.ID, &e.TaskID, &e.ParamsJSON, &e.OffenseRet, &e.OverheatRet,
			&e.LatentRet, &e.RetreatRet, &e.OffenseTRate, &e.MaxDD, &e.Objective,
			&e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
