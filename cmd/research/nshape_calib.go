// nshape_calib.go — §NSHAPE-EVENT-QUANT P1（2026-12-24）N 形事件研究/阈值校准只读子命令。
//
// 边界：
//  1. 只读打开研究库/实盘库（SQLite `mode=ro` + `query_only`），绝不建表、不迁移、不写库；
//  2. 产物只落 `<out>/artifacts/research/n_shape_calib_<date>.json`，且 `applied` 恒为 false；
//  3. 缺表（d1_scores / 日K表）直接报清晰错误；可选表（signal_live/minute_klines/fills_effective）
//     缺失时降级为零覆盖并在 notes 注明，不阻止报告落盘。
package main

import (
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/research/eventstudy"
	"quant-trading-v2/internal/strategies/n_shape"
)

// nshapeCalibStateStat 单个 D1 状态的样本与收益读数。
type nshapeCalibStateStat struct {
	N              int     `json:"n"`
	Labeled        int     `json:"labeled"`
	MeanFwd5Excess float64 `json:"mean_fwd5_excess"`
	CostAdjusted   float64 `json:"cost_adjusted_mean"`
	HitRate        float64 `json:"hit_rate"`
	MeanMFE        float64 `json:"mean_mfe"`
	MeanMAE        float64 `json:"mean_mae"`
}

// nshapeCalibComponentStat D2/D3/D4 分项贡献（按状态均值；缺列时以 0 占位并标 Source）。
type nshapeCalibComponentStat struct {
	N       int                `json:"n"`
	Mean    float64            `json:"mean"`
	ByState map[string]float64 `json:"by_state"`
	Source  string             `json:"source"`
}

// nshapeCalibBucketStat 时间桶读数（按 signal_live.at 的北京时间半小时格归桶）。
type nshapeCalibBucketStat struct {
	N              int     `json:"n"`
	Labeled        int     `json:"labeled"`
	MeanFwd5Excess float64 `json:"mean_fwd5_excess"`
	HitRate        float64 `json:"hit_rate"`
	MeanMFE        float64 `json:"mean_mfe"`
	MeanMAE        float64 `json:"mean_mae"`
}

// nshapeCalibReport 校准报告 JSON schema（applied 恒 false）。
type nshapeCalibReport struct {
	Strategy               string                              `json:"strategy"`
	From                   string                              `json:"from"`
	To                     string                              `json:"to"`
	Horizon                int                                 `json:"horizon"`
	MinSamples             int                                 `json:"min_samples"`
	CostBps                float64                             `json:"cost_bps"`
	N                      int                                 `json:"n"`
	MFE                    float64                             `json:"mfe"`
	MAE                    float64                             `json:"mae"`
	D1States               map[string]nshapeCalibStateStat     `json:"d1_states"`
	StateThresholds        map[string]interface{}              `json:"state_thresholds"`
	RankQuantiles          []float64                           `json:"rank_quantiles"`
	RankCutoffs            map[string]float64                  `json:"rank_cutoffs,omitempty"`
	WalkForward            map[string]interface{}              `json:"walk_forward"`
	D4MACDCoverage         map[string]interface{}              `json:"d4_macd_coverage"`
	ComponentContributions map[string]nshapeCalibComponentStat `json:"component_contributions"`
	TimeBuckets            map[string]nshapeCalibBucketStat    `json:"time_buckets"`
	FillsRead              map[string]interface{}              `json:"fills_read,omitempty"`
	ScoreBins              []eventstudy.CalibBin               `json:"score_bins,omitempty"`
	ProposedParams         map[string]interface{}              `json:"proposed_params"`
	ExecLabel              map[string]interface{}              `json:"exec_label"`
	Applied                bool                                `json:"applied"`
	Notes                  []string                            `json:"notes"`
}

// openCalibRO 以只读方式打开 SQLite 文件（不存在或非只读都立即报错）。
func openCalibRO(path string) (*sql.DB, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("数据库路径为空")
	}
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("数据库不可访问 %s: %w", path, err)
	}
	dsn := "file:" + filepath.ToSlash(path) + "?mode=ro&_pragma=query_only(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开只读库 %s 失败: %w", path, err)
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("打开只读库 %s 失败: %w", path, err)
	}
	return db, nil
}

// calibTableExists 判断表/视图是否存在（sqlite_master）。
func calibTableExists(db *sql.DB, name string) (bool, error) {
	var got string
	err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type IN ('table','view') AND name=? LIMIT 1`, name).Scan(&got)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return got == name, nil
}

// calibTableColumns 读表的列集合（用于旧库兼容：state 列可能不存在）。
func calibTableColumns(db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[strings.ToLower(name)] = true
	}
	return cols, rows.Err()
}

// calibDayTime 把紧凑/横线日期解析成北京时间零点的 time.Time；非法返回零值。
func calibDayTime(compact string) time.Time {
	if len(compact) != 8 {
		return time.Time{}
	}
	t, err := time.ParseInLocation("20060102", compact, cntime.Loc)
	if err != nil {
		return time.Time{}
	}
	return t
}

// calibPureCode 归一为裸 6 位代码（去掉交易所后缀），用于跨表匹配。
func calibPureCode(code string) string {
	code = strings.TrimSpace(code)
	if i := strings.Index(code, "."); i >= 0 {
		return code[:i]
	}
	return code
}

// calibParseAt 解析 signal_live.at（RFC3339 或北京时间本地字面量）；非法返回零值。
func calibParseAt(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.In(cntime.Loc)
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02T15:04:05", "20060102 15:04:05"} {
		if t, err := time.ParseInLocation(layout, raw, cntime.Loc); err == nil {
			return t
		}
	}
	return time.Time{}
}

// calibTimeBucket 把北京时间映射到 09:30 起的半小时桶：返回 1..11（1=09:30-10:00），0=unknown。
func calibTimeBucket(at time.Time) int {
	if at.IsZero() {
		return 0
	}
	loc := at.In(cntime.Loc)
	mins := loc.Hour()*60 + loc.Minute()
	// A 股连续竞价 09:30-11:30 + 13:00-15:00；午休与盘外归 unknown。
	if mins < 570 || (mins >= 690 && mins < 780) || mins >= 900 {
		return 0
	}
	idx := (mins - 570) / 30
	if idx < 0 {
		idx = 0
	}
	if idx > 10 {
		idx = 10
	}
	return idx + 1
}

// calibBucketKey 桶编号转稳定标签（报告 JSON 的 map 键）。
func calibBucketKey(bucket int) string {
	if bucket <= 0 {
		return "unknown"
	}
	if bucket > 11 {
		bucket = 11
	}
	start := 570 + (bucket-1)*30
	end := start + 30
	return fmt.Sprintf("%02d:%02d-%02d:%02d", start/60, start%60, end/60, end%60)
}

// runNShapeCalib 解析参数并执行只读校准，返回产物路径。
func runNShapeCalib(args []string) (string, error) {
	fs := flag.NewFlagSet("nshape-calib", flag.ContinueOnError)
	researchDB := fs.String("research-db", "", "研究库 trading.db 路径（只读）")
	liveDB := fs.String("live-db", "", "实盘库 live.db 路径（只读；空=复用 research-db）")
	fromStr := fs.String("from", "", "起始交易日 YYYY-MM-DD（空=不限）")
	toStr := fs.String("to", "", "结束交易日 YYYY-MM-DD（空=不限）")
	horizon := fs.Int("horizon", 5, "前瞻收益天数（默认 5）")
	minSamples := fs.Int("min-samples", 200, "每格最小样本数（不足则建议保持 null）")
	costBps := fs.Float64("cost-bps", 15, "往返交易成本（基点）")
	outDir := fs.String("out", ".", "产物根目录（写 artifacts/research/）")
	if err := fs.Parse(args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if strings.TrimSpace(*researchDB) == "" {
		return "", fmt.Errorf("必须提供 --research-db")
	}
	roDB, err := openCalibRO(*researchDB)
	if err != nil {
		return "", err
	}
	defer roDB.Close()

	notes := []string{}
	// 可选实盘库：未给则复用研究库（signal_live 可能在任一库）。
	live := roDB
	if strings.TrimSpace(*liveDB) != "" {
		liveConn, err := openCalibRO(*liveDB)
		if err != nil {
			return "", err
		}
		defer liveConn.Close()
		live = liveConn
	}

	fromC := ""
	if strings.TrimSpace(*fromStr) != "" {
		fromC = cntime.CompactDay(*fromStr)
		if fromC == "" {
			return "", fmt.Errorf("--from 日期非法: %q", *fromStr)
		}
	}
	toC := ""
	if strings.TrimSpace(*toStr) != "" {
		toC = cntime.CompactDay(*toStr)
		if toC == "" {
			return "", fmt.Errorf("--to 日期非法: %q", *toStr)
		}
	}
	inWindow := func(day string) bool {
		if len(day) != 8 {
			return false
		}
		if fromC != "" && day < fromC {
			return false
		}
		if toC != "" && day > toC {
			return false
		}
		return true
	}

	// ── d1_scores（必需）──────────────────────────────────────────────────
	hasD1, err := calibTableExists(roDB, "d1_scores")
	if err != nil {
		return "", fmt.Errorf("检查 d1_scores 失败: %w", err)
	}
	if !hasD1 {
		return "", fmt.Errorf("缺少表 d1_scores（研究库 %s 不是带 D1 评分的库）", *researchDB)
	}
	d1Cols, err := calibTableColumns(roDB, "d1_scores")
	if err != nil {
		return "", fmt.Errorf("读 d1_scores 列失败: %w", err)
	}
	stateExpr := "''"
	if d1Cols["state"] {
		stateExpr = "COALESCE(state,'')"
	} else {
		notes = append(notes, "d1_scores 无 state 列（旧库），按 score 符号推断四态")
	}
	type d1Key struct{ day, code string }
	type d1Val struct {
		score, d2, d3, d4 float64
		state             string
	}
	hasD2, hasD3, hasD4 := d1Cols["d2"], d1Cols["d3"], d1Cols["d4"]
	selCols := []string{"date", "code", "score", stateExpr}
	if hasD2 {
		selCols = append(selCols, "COALESCE(d2,0)")
	}
	if hasD3 {
		selCols = append(selCols, "COALESCE(d3,0)")
	}
	if hasD4 {
		selCols = append(selCols, "COALESCE(d4,0)")
	}
	compSource := "d1_scores d2/d3/d4 columns"
	if !hasD2 || !hasD3 || !hasD4 {
		compSource = "d1_scores missing d2/d3/d4 columns; missing legs zero-filled"
		notes = append(notes, "d1_scores 缺 d2/d3/d4 分项列，component_contributions 缺失分项以 0 占位")
	}
	rows, err := roDB.Query(`SELECT ` + strings.Join(selCols, ", ") + ` FROM d1_scores`)
	if err != nil {
		return "", fmt.Errorf("查询 d1_scores 失败: %w", err)
	}
	d1 := map[d1Key]d1Val{}
	for rows.Next() {
		var date, code, st string
		var score, d2v, d3v, d4v float64
		dst := []interface{}{&date, &code, &score, &st}
		if hasD2 {
			dst = append(dst, &d2v)
		}
		if hasD3 {
			dst = append(dst, &d3v)
		}
		if hasD4 {
			dst = append(dst, &d4v)
		}
		if err := rows.Scan(dst...); err != nil {
			rows.Close()
			return "", fmt.Errorf("读取 d1_scores 行失败: %w", err)
		}
		day := cntime.CompactDay(date)
		if day == "" || !inWindow(day) {
			continue
		}
		d1[d1Key{day, code}] = d1Val{
			score: score, d2: d2v, d3: d3v, d4: d4v,
			state: strings.ToLower(strings.TrimSpace(st)),
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", fmt.Errorf("遍历 d1_scores 失败: %w", err)
	}
	rows.Close()

	// 分类函数：显式 state 白名单优先，其次 score 符号。
	classify := func(score float64, st string) string {
		switch st {
		case "positive", "neutral", "negative", "pending", "absent":
			return st
		case "scored", "":
		default:
			// 旧口径 'scored' 之外未知值按分数推断，不猜 veto。
		}
		if st == "pending" {
			return "pending"
		}
		if score > 0 {
			return "positive"
		}
		if score < 0 {
			return "negative"
		}
		return "neutral"
	}

	// signal_live 可选：读 buy:n_shape 键（及 at 时间戳），补 absent 事件并给事件归时间桶。
	type absentEvent struct {
		dayC, code string
		bucket     int
	}
	sigAt := map[d1Key]time.Time{}
	absentEvents := []absentEvent{}
	if ok, err := calibTableExists(live, "signal_live"); err != nil {
		return "", fmt.Errorf("检查 signal_live 失败: %w", err)
	} else if ok {
		liveCols, err := calibTableColumns(live, "signal_live")
		if err != nil {
			return "", fmt.Errorf("读 signal_live 列失败: %w", err)
		}
		if liveCols["day"] && liveCols["key"] {
			hasAt := liveCols["at"]
			if !hasAt {
				notes = append(notes, "signal_live 缺 at 列，time_buckets 全部归 unknown")
			}
			sel := "day, key"
			if hasAt {
				sel += ", COALESCE(at,'')"
			}
			lrows, err := live.Query(`SELECT ` + sel + ` FROM signal_live WHERE key LIKE 'buy:%:n_shape:%'`)
			if err != nil {
				return "", fmt.Errorf("查询 signal_live 失败: %w", err)
			}
			for lrows.Next() {
				var day, key, atRaw string
				dst := []interface{}{&day, &key}
				if hasAt {
					dst = append(dst, &atRaw)
				}
				if err := lrows.Scan(dst...); err != nil {
					lrows.Close()
					return "", fmt.Errorf("读取 signal_live 行失败: %w", err)
				}
				dayC := cntime.CompactDay(day)
				if dayC == "" || !inWindow(dayC) {
					continue
				}
				parts := strings.Split(key, ":")
				if len(parts) < 4 || parts[0] != "buy" || parts[2] != "n_shape" {
					continue
				}
				code := parts[1]
				bucket := 0
				if hasAt {
					if at := calibParseAt(atRaw); !at.IsZero() {
						bucket = calibTimeBucket(at)
						sigAt[d1Key{dayC, calibPureCode(code)}] = at
					}
				}
				if _, ok := d1[d1Key{dayC, code}]; ok {
					continue
				}
				// 裸码与 ts_code 形态都可能出现：任一命中即视为已有 D1 行。
				found := false
				for dk := range d1 {
					if dk.day == dayC && (dk.code == code || strings.HasPrefix(dk.code, code+".") ||
						calibPureCode(dk.code) == calibPureCode(code)) {
						found = true
						break
					}
				}
				if found {
					continue
				}
				dayT := calibDayTime(dayC)
				if dayT.IsZero() {
					continue
				}
				absentEvents = append(absentEvents, absentEvent{dayC: dayC, code: code, bucket: bucket})
			}
			if err := lrows.Err(); err != nil {
				lrows.Close()
				return "", fmt.Errorf("遍历 signal_live 失败: %w", err)
			}
			lrows.Close()
		} else {
			notes = append(notes, "signal_live 缺 day/key 列，跳过 absent 事件推断")
		}
	} else {
		notes = append(notes, "未发现 signal_live 表，absent 事件计数为 0")
	}
	notes = append(notes, "time_buckets 按 signal_live.at 北京时间半小时格归桶，缺 at 归 unknown")

	// ── 事件装配：d1_scores 每行一条事件；signal_live 有 buy:n_shape 但无 D1 行记 absent ──
	events := make([]eventstudy.Event, 0, len(d1)+len(absentEvents))
	for k, v := range d1 {
		dayT := calibDayTime(k.day)
		if dayT.IsZero() {
			continue
		}
		ev := eventstudy.Event{
			Strategy: "n_shape",
			Code:     k.code,
			Day:      dayT,
			Score:    v.score,
			State:    classify(v.score, v.state),
			D2:       v.d2,
			D3:       v.d3,
			D4:       v.d4,
		}
		if at, ok := sigAt[d1Key{k.day, calibPureCode(k.code)}]; ok && !at.IsZero() {
			ev.Bucket = calibTimeBucket(at)
		}
		events = append(events, ev)
	}
	for _, ae := range absentEvents {
		dayT := calibDayTime(ae.dayC)
		if dayT.IsZero() {
			continue
		}
		events = append(events, eventstudy.Event{
			Strategy: "n_shape",
			Code:     ae.code,
			Day:      dayT,
			Score:    0,
			State:    "absent",
			Bucket:   ae.bucket,
		})
	}

	// 按日、分数排序，保持确定性。
	sort.SliceStable(events, func(i, j int) bool {
		if events[i].Day.Equal(events[j].Day) {
			if events[i].Score == events[j].Score {
				return events[i].Code < events[j].Code
			}
			return events[i].Score > events[j].Score
		}
		return events[i].Day.Before(events[j].Day)
	})

	// ── 日K（必需）：优先 daybars，其次 daily / ths_daily ──────────────────
	barTable := ""
	for _, cand := range []string{"daybars", "daily", "ths_daily"} {
		ok, err := calibTableExists(roDB, cand)
		if err != nil {
			return "", fmt.Errorf("检查 %s 失败: %w", cand, err)
		}
		if ok {
			bcols, err := calibTableColumns(roDB, cand)
			if err != nil {
				return "", fmt.Errorf("读 %s 列失败: %w", cand, err)
			}
			if bcols["ts_code"] && bcols["close"] && (bcols["trade_date"] || bcols["date"]) {
				barTable = cand
				break
			}
		}
	}
	if barTable == "" {
		return "", fmt.Errorf("缺少日K表（需 daybars/daily/ths_daily 且含 ts_code/trade_date/close 列）")
	}
	if barTable != "daybars" {
		notes = append(notes, "日K表使用 "+barTable+"（非 daybars）")
	}
	barCols, _ := calibTableColumns(roDB, barTable)
	dayCol := "trade_date"
	if !barCols["trade_date"] && barCols["date"] {
		dayCol = "date"
	}
	openExpr, highExpr, lowExpr := "0", "0", "0"
	if barCols["open"] {
		openExpr = "COALESCE(open,0)"
	}
	if barCols["high"] {
		highExpr = "COALESCE(high,0)"
	}
	if barCols["low"] {
		lowExpr = "COALESCE(low,0)"
	}
	eventCodes := map[string]bool{}
	for _, e := range events {
		eventCodes[e.Code] = true
	}
	stockBars := map[string][]eventstudy.Bar{}
	brows, err := roDB.Query(`SELECT ts_code, ` + dayCol + `, ` + openExpr + `, ` + highExpr + `, ` + lowExpr + `, COALESCE(close,0) FROM ` + barTable)
	if err != nil {
		return "", fmt.Errorf("查询日K表 %s 失败: %w", barTable, err)
	}
	for brows.Next() {
		var tsCode, d string
		var o, h, l, c float64
		if err := brows.Scan(&tsCode, &d, &o, &h, &l, &c); err != nil {
			brows.Close()
			return "", fmt.Errorf("读取日K行失败: %w", err)
		}
		if !eventCodes[tsCode] {
			continue
		}
		dayC := cntime.CompactDay(d)
		dt := calibDayTime(dayC)
		if dt.IsZero() || c <= 0 {
			continue
		}
		stockBars[tsCode] = append(stockBars[tsCode], eventstudy.Bar{
			Day: dt, Open: o, High: h, Low: l, Close: c,
		})
	}
	if err := brows.Err(); err != nil {
		brows.Close()
		return "", fmt.Errorf("遍历日K表失败: %w", err)
	}
	brows.Close()
	for k := range stockBars {
		sort.SliceStable(stockBars[k], func(i, j int) bool {
			return stockBars[k][i].Day.Before(stockBars[k][j].Day)
		})
	}
	// 裸码与 ts_code 形态对齐：若事件 code 是裸码但 K 线键带后缀，补映射。
	resolveBars := func(code string) []eventstudy.Bar {
		if b, ok := stockBars[code]; ok {
			return b
		}
		for k, b := range stockBars {
			if strings.HasPrefix(k, code+".") {
				return b
			}
		}
		return nil
	}

	// ── 标签与分状态统计 ──────────────────────────────────────────────────
	labels := make([]eventstudy.Label, 0, len(events))
	labelMap := make(map[string]eventstudy.Label, len(events))
	labeledFlag := make([]bool, len(events))
	stateLabels := map[string][]eventstudy.Label{}
	stateCount := map[string]int{}
	for i, ev := range events {
		stateCount[ev.State]++
		lb := eventstudy.ForwardExcess(ev, resolveBars(ev.Code), nil)
		labels = append(labels, lb)
		labelMap[eventstudy.LabelKey(ev)] = lb
		_, okFwd := eventstudy.ForwardReturn(resolveBars(ev.Code), ev.Day, *horizon)
		labeledFlag[i] = okFwd
		if okFwd {
			stateLabels[ev.State] = append(stateLabels[ev.State], lb)
		}
	}
	stateOrder := []string{"positive", "neutral", "negative", "pending", "absent"}
	d1States := map[string]nshapeCalibStateStat{}
	for _, st := range stateOrder {
		ll := stateLabels[st]
		stat := nshapeCalibStateStat{N: stateCount[st], Labeled: len(ll)}
		if len(ll) > 0 {
			sum := 0.0
			wins := 0
			mfeSum, maeSum := 0.0, 0.0
			for _, l := range ll {
				sum += l.Fwd5Excess
				mfeSum += l.MFE
				maeSum += l.MAE
				if l.Fwd5Excess > 0 {
					wins++
				}
			}
			stat.MeanFwd5Excess = sum / float64(len(ll))
			stat.CostAdjusted = eventstudy.CostAdjustedMean(ll, *costBps)
			stat.HitRate = float64(wins) / float64(len(ll))
			stat.MeanMFE = mfeSum / float64(len(ll))
			stat.MeanMAE = maeSum / float64(len(ll))
		}
		d1States[st] = stat
	}
	// 整体 MFE/MAE：已标注事件的均值（与均值收益同一分母）。
	mfeAll, maeAll := 0.0, 0.0
	labeledN := 0
	for i, lb := range labels {
		if !labeledFlag[i] {
			continue
		}
		labeledN++
		mfeAll += lb.MFE
		maeAll += lb.MAE
	}
	mfeMean, maeMean := 0.0, 0.0
	if labeledN > 0 {
		mfeMean = mfeAll / float64(labeledN)
		maeMean = maeAll / float64(labeledN)
	}
	// D1/D2/D3/D4 分项贡献：事件级各分项均值与按 D1 状态均值。
	stateMeanComp := func(get func(eventstudy.Event) float64) (float64, map[string]float64) {
		if len(events) == 0 {
			return 0, map[string]float64{}
		}
		sum := 0.0
		acc := map[string]float64{}
		cnt := map[string]int{}
		for _, ev := range events {
			v := get(ev)
			sum += v
			acc[ev.State] += v
			cnt[ev.State]++
		}
		byState := map[string]float64{}
		for st, s := range acc {
			if cnt[st] > 0 {
				byState[st] = s / float64(cnt[st])
			}
		}
		return sum / float64(len(events)), byState
	}
	compContrib := map[string]nshapeCalibComponentStat{}
	compDefs := []struct {
		key string
		get func(eventstudy.Event) float64
		src string
	}{
		{"d1", func(e eventstudy.Event) float64 { return e.Score }, "d1_scores.score"},
		{"d2", func(e eventstudy.Event) float64 { return e.D2 }, compSource},
		{"d3", func(e eventstudy.Event) float64 { return e.D3 }, compSource},
		{"d4", func(e eventstudy.Event) float64 { return e.D4 }, compSource},
	}
	for _, def := range compDefs {
		mean, byState := stateMeanComp(def.get)
		compContrib[def.key] = nshapeCalibComponentStat{
			N: len(events), Mean: mean, ByState: byState, Source: def.src,
		}
	}
	// 时间桶：按事件北京时间半小时格聚合（缺 at 归 unknown）。
	type bucketAcc struct {
		n, labeled             int
		sumFwd, sumMFE, sumMAE float64
		wins                   int
	}
	bacc := map[string]*bucketAcc{}
	for i, ev := range events {
		key := calibBucketKey(ev.Bucket)
		acc := bacc[key]
		if acc == nil {
			acc = &bucketAcc{}
			bacc[key] = acc
		}
		acc.n++
		if labeledFlag[i] {
			acc.labeled++
			acc.sumFwd += labels[i].Fwd5Excess
			acc.sumMFE += labels[i].MFE
			acc.sumMAE += labels[i].MAE
			if labels[i].Fwd5Excess > 0 {
				acc.wins++
			}
		}
	}
	timeBuckets := map[string]nshapeCalibBucketStat{}
	for key, acc := range bacc {
		stat := nshapeCalibBucketStat{N: acc.n, Labeled: acc.labeled}
		if acc.labeled > 0 {
			stat.MeanFwd5Excess = acc.sumFwd / float64(acc.labeled)
			stat.HitRate = float64(acc.wins) / float64(acc.labeled)
			stat.MeanMFE = acc.sumMFE / float64(acc.labeled)
			stat.MeanMAE = acc.sumMAE / float64(acc.labeled)
		}
		timeBuckets[key] = stat
	}

	// ── 分箱与阈值建议（只在样本达标时给非空建议）──────────────────────────
	allScores := make([]float64, 0, len(labels))
	allRets := make([]float64, 0, len(labels))
	for i, lb := range labels {
		if labeledFlag[i] {
			allScores = append(allScores, events[i].Score)
			allRets = append(allRets, lb.Fwd5Excess)
		}
	}
	bins := eventstudy.BinnedCalib(allScores, allRets, 5)
	pickThreshold := func(scores, rets []float64) interface{} {
		if !eventstudy.SampleGuard(len(scores), *minSamples) {
			return nil
		}
		b := eventstudy.BinnedCalib(scores, rets, 5)
		for _, bin := range b {
			if bin.N >= *minSamples && bin.MeanRet-*costBps/10000.0 > 0 {
				return bin.Lo
			}
		}
		return nil
	}
	neutralScores := make([]float64, 0)
	neutralRets := make([]float64, 0)
	for i, ev := range events {
		if labeledFlag[i] && ev.State == "neutral" {
			neutralScores = append(neutralScores, ev.Score)
			neutralRets = append(neutralRets, labels[i].Fwd5Excess)
		}
	}
	stateThresholds := map[string]interface{}{
		"positive": n_shape.Threshold,
		"neutral":  pickThreshold(neutralScores, neutralRets),
	}

	// 横截面分位（RankPct）+ 分位切点。
	ranked := eventstudy.RankPct(events)
	rankValues := make([]float64, 0, len(ranked))
	for _, ev := range ranked {
		rankValues = append(rankValues, ev.Rank)
	}
	sort.Float64s(rankValues)
	quantiles := []float64{0.5, 0.8, 0.9, 0.95}
	rankCutoffs := map[string]float64{}
	for _, q := range quantiles {
		key := fmt.Sprintf("%.2f", q)
		if len(rankValues) == 0 {
			rankCutoffs[key] = 0
			continue
		}
		idx := int(q * float64(len(rankValues)-1))
		if idx < 0 {
			idx = 0
		}
		if idx >= len(rankValues) {
			idx = len(rankValues) - 1
		}
		rankCutoffs[key] = rankValues[idx]
	}

	// walk-forward 折（按事件日 60/20/20 切三段，embargo 1 个交易日）。
	days := make([]time.Time, 0)
	seenDay := map[string]bool{}
	for _, ev := range events {
		dk := ev.Day.Format("2006-01-02")
		if !seenDay[dk] {
			seenDay[dk] = true
			days = append(days, ev.Day)
		}
	}
	sort.Slice(days, func(i, j int) bool { return days[i].Before(days[j]) })
	fold := eventstudy.Fold{}
	if len(days) >= 3 {
		n := len(days)
		tEnd := n * 6 / 10
		if tEnd < 1 {
			tEnd = 1
		}
		vEnd := tEnd + n*2/10
		if vEnd <= tEnd {
			vEnd = tEnd + 1
		}
		if vEnd >= n {
			vEnd = n - 1
		}
		fold = eventstudy.Fold{
			TrainFrom: days[0],
			TrainTo:   days[tEnd-1].AddDate(0, 0, 1),
			ValidFrom: days[tEnd],
			ValidTo:   days[vEnd-1].AddDate(0, 0, 1),
			TestFrom:  days[vEnd],
			TestTo:    days[n-1].AddDate(0, 0, 1),
		}
	} else {
		notes = append(notes, "事件日不足 3 天，walk-forward 折留空")
	}
	wf := eventstudy.WalkForward(events, labelMap, fold, 1)

	// ── 可选读数：分钟覆盖 / 成交流水 ───────────────────────────────────
	d4cov := map[string]interface{}{"n": 0, "hit": 0, "pct": 0.0}
	hasMinute, err := calibTableExists(roDB, "minute_klines")
	if err != nil {
		return "", fmt.Errorf("检查 minute_klines 失败: %w", err)
	}
	if hasMinute {
		nHit := 0
		nAll := len(events)
		for _, ev := range events {
			dayC := cntime.DayCompactOf(ev.Day)
			iso := dayC[:4] + "-" + dayC[4:6] + "-" + dayC[6:8]
			var cnt int
			_ = roDB.QueryRow(`SELECT COUNT(*) FROM minute_klines WHERE ts_code=? AND scale=5 AND ts>=? AND ts<?`,
				ev.Code, iso+" 00:00:00", iso+" 24:00:00").Scan(&cnt)
			if cnt >= 34 {
				nHit++
			}
		}
		pct := 0.0
		if nAll > 0 {
			pct = float64(nHit) / float64(nAll) * 100
		}
		d4cov = map[string]interface{}{"n": nAll, "hit": nHit, "pct": pct}
	} else {
		notes = append(notes, "未发现 minute_klines 表，d4_macd_coverage 记 0")
	}
	fillsRead := map[string]interface{}{}
	if hasFills, err := calibTableExists(roDB, "fills_effective"); err != nil {
		return "", fmt.Errorf("检查 fills_effective 失败: %w", err)
	} else if hasFills {
		var cnt int
		if err := roDB.QueryRow(`SELECT COUNT(*) FROM fills_effective`).Scan(&cnt); err == nil {
			fillsRead["rows"] = cnt
		}
	} else {
		notes = append(notes, "未发现 fills_effective 视图/表，跳过成交读数")
	}

	// ── §TQ-EXEC-LABEL（2026-12-30）：只读可执行窗口标签段（旧 Label 完全保持一致）。──
	// 日K缺少分钟 VWAP，这里以 (Open+Close)/2 近似入场/退出并明确标 approximate=true；
	// 停牌/跌停/一字板样本按 Executable/Reason 如实计数，不混入精确汇总。
	execLabelSummary := map[string]interface{}{
		"available": true, "approximate": true, "n": 0, "executable": 0,
		"limit_locked": 0, "no_sellable_exit": 0, "mean_exec_excess_pct": nil,
		"mean_overnight_log": nil, "mean_intraday_log": nil,
	}
	execN, execOK, limitLocked, noExit := 0, 0, 0, 0
	execSum, onSum, inSum := 0.0, 0.0, 0.0
	for _, ev := range events {
		bars := resolveBars(ev.Code)
		if len(bars) == 0 {
			continue
		}
		idx := -1
		for i, b := range bars {
			if !b.Day.Before(ev.Day) {
				idx = i
				break
			}
		}
		if idx < 0 || idx+1 >= len(bars) {
			continue
		}
		future := make([]eventstudy.ExecBar, 0, len(bars)-idx-1)
		for _, b := range bars[idx+1:] {
			future = append(future, eventstudy.ExecBar{
				Day: b.Day.Format("2006-01-02"), Open: b.Open, Close: b.Close,
				StockVWAP: 0, BenchVWAP: 1, Buyable: true, Sellable: true,
			})
		}
		el := eventstudy.BuildExecLabel(ev.Code, bars[idx].Close, future, *horizon)
		execN++
		if el.Executable {
			execOK++
			execSum += el.ExecExcessPct
			onSum += el.OvernightLogExcess
			inSum += el.IntradayLogExcess
		} else if el.Reason == "limit_locked_entry" {
			limitLocked++
		} else if el.Reason == "no_sellable_exit" {
			noExit++
		}
	}
	execLabelSummary["n"] = execN
	execLabelSummary["executable"] = execOK
	execLabelSummary["limit_locked"] = limitLocked
	execLabelSummary["no_sellable_exit"] = noExit
	if execOK > 0 {
		execLabelSummary["mean_exec_excess_pct"] = execSum / float64(execOK)
		execLabelSummary["mean_overnight_log"] = onSum / float64(execOK)
		execLabelSummary["mean_intraday_log"] = inSum / float64(execOK)
	}

	proposed := map[string]interface{}{
		"n_shape_threshold_zero":              stateThresholds["neutral"],
		"n_shape_rank_min_pct":                nil,
		"n_shape_d1_semantics":                nil,
		"n_shape_d1_zero_neutral":             nil,
		"n_shape_d4_macd_enabled":             nil,
		"n_shape_min_one_lot":                 nil,
		"n_shape_confirm_observe_early":       nil,
		"vwap_pullback_pct_n_shape":           nil,
		"max_signal_vwap_premium_pct_n_shape": nil,
	}

	// 产物日期标签：缺省取北京墙钟当日（UTC+8），--to 优先。
	dateTag := cntime.DayCompactOf(cntime.Now())
	if toC != "" {
		dateTag = toC
	}
	fromLabel, toLabel := "", ""
	if len(events) > 0 {
		fromLabel = events[0].Day.Format("2006-01-02")
		toLabel = events[len(events)-1].Day.Format("2006-01-02")
	}
	report := nshapeCalibReport{
		Strategy:               "n_shape",
		From:                   fromLabel,
		To:                     toLabel,
		Horizon:                *horizon,
		MinSamples:             *minSamples,
		CostBps:                *costBps,
		N:                      len(events),
		MFE:                    mfeMean,
		MAE:                    maeMean,
		D1States:               d1States,
		StateThresholds:        stateThresholds,
		RankQuantiles:          quantiles,
		RankCutoffs:            rankCutoffs,
		WalkForward:            wf,
		D4MACDCoverage:         d4cov,
		ComponentContributions: compContrib,
		TimeBuckets:            timeBuckets,
		FillsRead:              fillsRead,
		ScoreBins:              bins,
		ProposedParams:         proposed,
		ExecLabel:              execLabelSummary,
		Applied:                false,
		Notes:                  notes,
	}

	dir := filepath.Join(*outDir, "artifacts", "research")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("创建产物目录失败: %w", err)
	}
	body, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "n_shape_calib_"+dateTag+".json")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		return "", fmt.Errorf("写产物失败: %w", err)
	}
	return path, nil
}
