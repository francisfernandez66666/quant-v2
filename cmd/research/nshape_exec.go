// nshape_exec.go — §NSHAPE-EVENT-QUANT P2-②/P2-③（2026-12-24）执行质量与拥挤度只读研究子命令。
//
// 边界（与方案 §10.2 一致）：
//  1. 只读打开研究库/实盘库（SQLite mode=ro + query_only），不建表、不写库；
//  2. 产物只落 <out>/artifacts/research/n_shape_exec_<date>.json，顶层 applied 恒 false；
//  3. 缺表/缺列/缺样本只写 missing/notes 与 null 字段，不崩溃、不伪造 0；
//  4. 报告中的建议参数不自动生效，生产参数变更必须人工评审。
package main

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/research/eventstudy"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/store"
)

// nshapeExecLogPaths 支持重复出现的 --box-log（同时兼容逗号分隔）。
type nshapeExecLogPaths []string

// String 输出逗号拼接的路径串（flag.Value 接口要求，仅用于展示当前参数值）。
func (p *nshapeExecLogPaths) String() string { return strings.Join(*p, ",") }

// Set 追加一次 --box-log 参数值；实际去空白/拆逗号/去重在 execDedupeLogPaths 完成。
func (p *nshapeExecLogPaths) Set(v string) error {
	*p = append(*p, v)
	return nil
}

// execSources 报告的数据源与读数计数。
type execSources struct {
	ResearchDB     string   `json:"research_db"`
	LiveDB         string   `json:"live_db"`
	BoxLog         []string `json:"box_log"`
	OrdersRead     int      `json:"orders_read"`
	FillsRead      int      `json:"fills_read"`
	DecisionsRead  int      `json:"decisions_read"`
	SignalLiveRead int      `json:"signal_live_read"`
}

// execMissing 缺表/缺数标记与计数（绝不把缺数伪装成 0 样本）。
type execMissing struct {
	OrdersTable             bool `json:"orders_table"`
	FillsTable              bool `json:"fills_table"`
	MinuteKlinesTable       bool `json:"minute_klines_table"`
	SignalLiveTable         bool `json:"signal_live_table,omitempty"`
	SignalDecisionsTable    bool `json:"signal_decisions_table,omitempty"`
	VWAPUncoveredOrders     int  `json:"vwap_uncovered_orders"`
	SignalPriceMissingFills int  `json:"signal_price_missing_fills"`
	BoxLogAbsent            bool `json:"box_log_absent"`
}

// execFillBucket 委托到成交概率的只读分桶读数。
type execFillBucket struct {
	Bucket          string   `json:"bucket"`
	Orders          int      `json:"orders"`
	Filled          int      `json:"filled"`
	FillProbability *float64 `json:"fill_probability"`
	SampleOK        bool     `json:"sample_ok"`
}

// execVWAPPullback 委托价相对当日累计 VWAP 的回踩分桶（gap 由 minute_klines 重算）。
type execVWAPPullback struct {
	OrdersTotal      int              `json:"orders_total"`
	FilledOrders     int              `json:"filled_orders"`
	FillProbability  *float64         `json:"fill_probability"`
	ByGapBucket      []execFillBucket `json:"by_gap_bucket"`
	ByTimeBucket     []execFillBucket `json:"by_time_bucket"`
	ByNotionalBucket []execFillBucket `json:"by_notional_bucket"`
	Source           string           `json:"source"`
	Note             string           `json:"note"`
}

// execChaseGuard 购链追高闸的代理口径读数（仅来自 --box-log）。
type execChaseGuard struct {
	Source         string         `json:"source"`
	RoundsParsed   int            `json:"rounds_parsed"`
	GateSkipsTotal int            `json:"gate_skips_total"`
	MissedN        int            `json:"missed_n"`
	MissedRate     *float64       `json:"missed_rate"`
	VWAPPremiumN   int            `json:"vwap_premium_n"`
	VWAPMissingN   int            `json:"vwap_missing_n"`
	Note           string         `json:"note"`
	BoxState       map[string]int `json:"box_state,omitempty"`
	GateCounts     map[string]int `json:"gate_counts,omitempty"`
}

// execDist 样本量 + 中位数 + P90 的通用读数（空样本为 null）。
type execDist struct {
	N      int      `json:"n"`
	Median *float64 `json:"median"`
	P90    *float64 `json:"p90"`
}

// execSlippageDist 成交滑点分布（缺信号价计入 skipped，不伪造 0bp）。
type execSlippageDist struct {
	N       int      `json:"n"`
	Median  *float64 `json:"median"`
	P90     *float64 `json:"p90"`
	Skipped int      `json:"skipped"`
}

// execCapacityBucket 按委托名义额分桶的容量读数。
type execCapacityBucket struct {
	Bucket          string   `json:"bucket"`
	Orders          int      `json:"orders"`
	Filled          int      `json:"filled"`
	FillProbability *float64 `json:"fill_probability"`
	FillRatioMean   *float64 `json:"fill_ratio_mean"`
	PartialFills    int      `json:"partial_fills"`
	SampleOK        bool     `json:"sample_ok"`
}

// execCapacity 成交容量与撤单原因计数。
type execCapacity struct {
	ByNotionalBucket []execCapacityBucket `json:"by_notional_bucket"`
	TimeoutOrders    int                  `json:"timeout_orders"`
	CancelReasons    map[string]int       `json:"cancel_reasons"`
}

// execConfirmStages 确认阶段计数（仅来自盒端日志 ns_buy_gates）。
type execConfirmStages struct {
	ConfirmRounds     int    `json:"confirm_rounds"`
	ConfirmSpan       int    `json:"confirm_span"`
	ConfirmGapPending int    `json:"confirm_gap_pending"`
	ConfirmRestart    int    `json:"confirm_restart"`
	Source            string `json:"source"`
}

// execSignalToOrder 信号刷新到委托创建的粗略延迟（受 signal_live last-write 限制）。
type execSignalToOrder struct {
	N      int      `json:"n"`
	Median *float64 `json:"median"`
	P90    *float64 `json:"p90"`
	Caveat string   `json:"caveat"`
}

// execBuyConfirm 买入确认阶段的延迟/滑点/容量/确认阶段读数。
type execBuyConfirm struct {
	OrderFillLatencyS execDist          `json:"order_fill_latency_s"`
	SlippageBps       execSlippageDist  `json:"slippage_bps"`
	Capacity          execCapacity      `json:"capacity"`
	ConfirmStages     execConfirmStages `json:"confirm_stages"`
	SignalToOrderS    execSignalToOrder `json:"signal_to_order_s"`
}

// nshapeExecReport nshape-exec 报告顶层 schema（applied 恒 false）。
type nshapeExecReport struct {
	Strategy       string                   `json:"strategy"`
	From           string                   `json:"from"`
	To             string                   `json:"to"`
	MinSamples     int                      `json:"min_samples"`
	Applied        bool                     `json:"applied"`
	Sources        execSources              `json:"sources"`
	Missing        execMissing              `json:"missing"`
	VWAPPullback   execVWAPPullback         `json:"vwap_pullback"`
	ChaseGuard     execChaseGuard           `json:"chase_guard"`
	BuyConfirm     execBuyConfirm           `json:"buy_confirm"`
	Crowding       eventstudy.CrowdingBlock `json:"crowding"`
	ExecLabel      map[string]interface{}   `json:"exec_label"`
	ProposedParams map[string]interface{}   `json:"proposed_params"`
	Notes          []string                 `json:"notes"`
}

// execOrder 从 orders 表读出的买单行（含关联成交的派生读数）。
type execOrder struct {
	UserID       string
	OrderID      string
	SignalID     string
	Code         string
	CreatedAt    string
	DayCompact   string
	SignalLabel  string
	SignalKind   string
	CancelReason string
	Status       string
	Price        float64
	Qty          float64
	SignalPrice  float64
	TimeoutSec   float64
	Strategy     string
	FillQty      float64
	Filled       bool
	EarliestFill string
	FillIdx      []int
	GapBps       *float64
}

// execFill 从 fills_effective（或 fills 回落）读出的买单成交行。
type execFill struct {
	ID          int64
	UserID      string
	OrderID     string
	SignalID    string
	Code        string
	Side        string
	TradedAt    string
	TradeID     string
	SignalLabel string
	SignalKind  string
	Price       float64
	Qty         float64
	SignalPrice float64
}

// execMinuteRow minute_klines 日内一根（北京时间墙钟 ts）。
type execMinuteRow struct {
	Ts     string
	Vol    float64
	Amount float64
}

// execGapBucket 研究展示用 VWAP gap 桶定义（非生产静态参数）。
type execGapBucket struct {
	Label string
	Lo    float64
	Hi    float64
}

func execSelNum(cols map[string]bool, name string) string {
	if cols[strings.ToLower(name)] {
		return "COALESCE(" + name + ",0)"
	}
	return "0"
}

func execSelStr(cols map[string]bool, name string) string {
	if cols[strings.ToLower(name)] {
		return "COALESCE(" + name + ",'')"
	}
	return "''"
}

// execPickTable 依次在 primary/fallback 库中查找 tables 里第一个存在的表，
// 返回命中的连接与表名；两库都没有时返回 (nil, "", nil)。只读探测，不写库。
func execPickTable(primary, fallback *sql.DB, tables ...string) (*sql.DB, string, error) {
	for _, db := range []*sql.DB{primary, fallback} {
		for _, tbl := range tables {
			ok, err := calibTableExists(db, tbl)
			if err != nil {
				return nil, "", err
			}
			if ok {
				return db, tbl, nil
			}
		}
	}
	return nil, "", nil
}

func execDashDay(compact string) string {
	if len(compact) == 8 {
		return compact[:4] + "-" + compact[4:6] + "-" + compact[6:]
	}
	return compact
}

func execOrderDay(createdAt string) string {
	if t := calibParseAt(createdAt); !t.IsZero() {
		return cntime.DayCompactOf(t)
	}
	s := strings.TrimSpace(createdAt)
	if len(s) >= 10 {
		return cntime.CompactDay(s[:10])
	}
	return ""
}

func execIsKnownStrategy(key string) bool {
	switch key {
	case "dragon", "n_shape", "double_bump", "dragon_return", "momentum",
		"high_churn", "break_down", "leader_decay", "good_news_fade":
		return true
	}
	return strings.HasPrefix(key, "fac_") || strings.HasPrefix(key, "pat_")
}

// execStrategyFromSignalID 只认云端战法信号 buy:<码>:<战法>:<日>；ext: 占位等一律不识别。
func execStrategyFromSignalID(sigID string) string {
	s := strings.TrimSpace(sigID)
	if s == "" || strings.HasPrefix(s, "ext:") {
		return ""
	}
	parts := strings.Split(s, ":")
	if len(parts) < 4 || parts[0] != "buy" {
		return ""
	}
	key := strings.TrimSpace(parts[2])
	if execIsKnownStrategy(key) {
		return key
	}
	return ""
}

// execStrategyFromLabel 从 signal_label（如 “N形·买入”）反解规范战法键。
func execStrategyFromLabel(label string) string {
	s := strings.TrimSpace(label)
	if s == "" {
		return ""
	}
	if i := strings.Index(s, "·"); i > 0 {
		s = strings.TrimSpace(s[:i])
	}
	key := signalctl.StrategyKeyByDisplay(s)
	if execIsKnownStrategy(key) {
		return key
	}
	if execIsKnownStrategy(s) {
		return s
	}
	return ""
}

// execPickStrategy 按 signal_id（委托→关联成交）→ signal_label（委托→关联成交）顺序归因。
func execPickStrategy(o execOrder, fills []execFill) string {
	if key := execStrategyFromSignalID(o.SignalID); key != "" {
		return key
	}
	for _, f := range fills {
		if key := execStrategyFromSignalID(f.SignalID); key != "" {
			return key
		}
	}
	if key := execStrategyFromLabel(o.SignalLabel); key != "" {
		return key
	}
	for _, f := range fills {
		if key := execStrategyFromLabel(f.SignalLabel); key != "" {
			return key
		}
	}
	return ""
}

// execDedupeLogPaths 把可重复/逗号分隔的 --box-log 参数去空白、去重并保持首次出现顺序。
func execDedupeLogPaths(raw []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, item := range raw {
		for _, part := range strings.Split(item, ",") {
			p := strings.TrimSpace(part)
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// execBuildGapBuckets 生成 VWAP gap 研究分桶（默认 30bp 时固定五桶）。
func execBuildGapBuckets(minBps float64) []execGapBucket {
	if !(minBps > 0) {
		minBps = 30
	}
	// 默认 30bp：<-100 / -100~-60 / -60~-30 / -30~0 / >=0；
	// 其他步长按 [-100, -2b, -b, 0] 生成（单调性不成立时退回 30bp 语义）。
	b1 := -2 * minBps
	b2 := -minBps
	if !(b1 > -100 && b2 > b1 && b2 < 0) {
		b1, b2 = -60, -30
		// 标记退化桶（若用户传入极端值，仍给出稳定五桶）
	}
	return []execGapBucket{
		{Label: fmt.Sprintf("<%.0fbps", -100.0), Lo: -100, Hi: -100},
		{Label: fmt.Sprintf("%.0f~%.0fbps", -100.0, b1), Lo: -100, Hi: b1},
		{Label: fmt.Sprintf("%.0f~%.0fbps", b1, b2), Lo: b1, Hi: b2},
		{Label: fmt.Sprintf("%.0f~0bps", b2), Lo: b2, Hi: 0},
		{Label: ">=0bps", Lo: 0, Hi: 0},
	}
}

// execGapBucketIndex 把 VWAP gap(bp) 落到五桶中的下标（左闭右开，末桶兜底 >=0）。
func execGapBucketIndex(gap float64, buckets []execGapBucket) int {
	if gap < buckets[0].Hi {
		return 0
	}
	if gap < buckets[1].Hi {
		return 1
	}
	if gap < buckets[2].Hi {
		return 2
	}
	if gap < buckets[3].Hi {
		return 3
	}
	return 4
}

func execNotionalBucket(v float64) int {
	switch {
	case v < 10000:
		return 0
	case v < 30000:
		return 1
	case v < 100000:
		return 2
	default:
		return 3
	}
}

var execNotionalBuckets = []string{"0-10000", "10000-30000", "30000-100000", ">=100000"}

// execVWAPAtOrder 在当日分钟行中累加 ts <= 委托创建时刻 的 amount/vol，得到盘中 VWAP。
// 时间比较统一走北京时间解析（calibParseAt 固定 cntime.Loc），不读宿主时区。
func execVWAPAtOrder(createdAt string, rows []execMinuteRow) (float64, bool) {
	ct := calibParseAt(createdAt)
	if ct.IsZero() {
		return 0, false
	}
	var vol, amt float64
	used := false
	for _, r := range rows {
		bt := calibParseAt(r.Ts)
		if bt.IsZero() || bt.After(ct) {
			continue
		}
		vol += r.Vol
		amt += r.Amount
		used = true
	}
	if !used || vol <= 0 {
		return 0, false
	}
	return amt / vol, true
}

func execParseBoxLogs(paths []string, notes *[]string) (readPaths []string, rounds int, totalSkips int, counts map[string]int, boxState map[string]int, stateRounds int) {
	counts = map[string]int{}
	boxState = map[string]int{
		"total": 0, "positive": 0, "neutral": 0, "negative": 0, "pending": 0,
		"absent": 0, "not_evaluated": 0, "macd_present": 0, "macd_absent": 0, "macd_insufficient": 0,
	}
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			*notes = append(*notes, fmt.Sprintf("box-log 不可读: %s: %v", path, err))
			continue
		}
		readPaths = append(readPaths, path)
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			kind, cnt, tot, ok := eventstudy.ParseBoxGateLog(sc.Text())
			if !ok {
				continue
			}
			if kind == "ns_buy_gates" {
				rounds++
				totalSkips += tot
				for k, v := range cnt {
					counts[k] += v
				}
				continue
			}
			if kind == "rule_state" {
				stateRounds++
				for k := range boxState {
					boxState[k] += cnt[k]
				}
			}
		}
		if err := sc.Err(); err != nil {
			*notes = append(*notes, fmt.Sprintf("box-log 读取中断: %s: %v", path, err))
		}
		f.Close()
	}
	return readPaths, rounds, totalSkips, counts, boxState, stateRounds
}

// runNShapeExec 解析参数、只读汇总并落盘报告，返回产物路径。
func runNShapeExec(args []string) (string, error) {
	fs := flag.NewFlagSet("nshape-exec", flag.ContinueOnError)
	researchDB := fs.String("research-db", "", "研究库 trading.db 路径（只读）")
	liveDB := fs.String("live-db", "", "实盘库 live.db 路径（只读；空=复用 research-db）")
	fromStr := fs.String("from", "", "起始交易日 YYYY-MM-DD（空=不限）")
	toStr := fs.String("to", "", "结束交易日 YYYY-MM-DD（空=不限）")
	minSamples := fs.Int("min-samples", 200, "每格最小样本数（不足则建议保持 null）")
	outDir := fs.String("out", ".", "产物根目录（写 artifacts/research/）")
	minBucketBps := fs.Float64("min-bucket-bps", 30, "VWAP gap 研究分桶步长（bp；仅研究展示）")
	privilegedStr := fs.String("privileged", "dragon,n_shape,double_bump", "拥挤度研究的特权战法集合（逗号分隔）")
	var boxLogFlags nshapeExecLogPaths
	fs.Var(&boxLogFlags, "box-log", "盒端策略日志路径（可重复；也支持逗号分隔；仅读取）")
	if err := fs.Parse(args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if strings.TrimSpace(*researchDB) == "" {
		return "", fmt.Errorf("必须提供 --research-db")
	}
	if *minSamples < 0 {
		return "", fmt.Errorf("--min-samples 不能为负")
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
	roDB, err := openCalibRO(*researchDB)
	if err != nil {
		return "", err
	}
	defer roDB.Close()

	live := roDB
	livePath := *researchDB
	if strings.TrimSpace(*liveDB) != "" {
		liveConn, err := openCalibRO(*liveDB)
		if err != nil {
			return "", err
		}
		defer liveConn.Close()
		live = liveConn
		livePath = *liveDB
	}

	notes := []string{}
	missing := execMissing{}
	sources := execSources{
		ResearchDB: *researchDB,
		LiveDB:     livePath,
		BoxLog:     execDedupeLogPaths(boxLogFlags),
	}
	// 盒端日志可选：未提供 / 不可读都不阻塞报告落盘，只记 notes。
	readBoxLogs, roundsParsed, gateSkipsTotal, gateCounts, boxState, stateRounds := execParseBoxLogs(sources.BoxLog, &notes)
	missing.BoxLogAbsent = len(readBoxLogs) == 0
	boxSource := "box_log"
	if missing.BoxLogAbsent {
		boxSource = "absent"
	}

	// ── orders（实盘表优先 live 库，缺表降级）──────────────────────────────
	// 生产布局：live.db 持有 orders/fills/signal_*，trading.db 持有 minute_klines；
	// --live-db 为空时 live==roDB，行为与单库一致。
	var windowOrders []execOrder
	ordersDB, _, err := execPickTable(live, roDB, "orders")
	if err != nil {
		return "", fmt.Errorf("检查 orders 失败: %w", err)
	}
	if ordersDB == nil {
		missing.OrdersTable = true
		notes = append(notes, "缺少表 orders：无法读取 n_shape 委托，相关读数保持 null/0")
	} else {
		cols, err := calibTableColumns(ordersDB, "orders")
		if err != nil {
			return "", fmt.Errorf("读 orders 列失败: %w", err)
		}
		sel := strings.Join([]string{
			execSelStr(cols, "order_id"),
			execSelStr(cols, "signal_id"),
			execSelStr(cols, "code"),
			execSelStr(cols, "side"),
			execSelStr(cols, "created_at"),
			execSelStr(cols, "user_id"),
			execSelStr(cols, "signal_label"),
			execSelStr(cols, "signal_kind"),
			execSelStr(cols, "status"),
			execSelStr(cols, "cancel_reason"),
			execSelNum(cols, "price"),
			execSelNum(cols, "qty"),
			execSelNum(cols, "signal_price"),
			execSelNum(cols, "timeout_sec"),
		}, ",")
		rows, err := ordersDB.Query("SELECT " + sel + " FROM orders WHERE " + execSelStr(cols, "side") + " = '买入' ORDER BY created_at, order_id")
		if err != nil {
			return "", fmt.Errorf("查询 orders 失败: %w", err)
		}
		for rows.Next() {
			var o execOrder
			var side string
			if err := rows.Scan(&o.OrderID, &o.SignalID, &o.Code, &side, &o.CreatedAt, &o.UserID,
				&o.SignalLabel, &o.SignalKind, &o.Status, &o.CancelReason,
				&o.Price, &o.Qty, &o.SignalPrice, &o.TimeoutSec); err != nil {
				rows.Close()
				return "", fmt.Errorf("读取 orders 行失败: %w", err)
			}
			sources.OrdersRead++
			day := execOrderDay(o.CreatedAt)
			if fromC != "" && (day == "" || day < fromC) {
				continue
			}
			if toC != "" && (day == "" || day > toC) {
				continue
			}
			o.DayCompact = day
			windowOrders = append(windowOrders, o)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return "", fmt.Errorf("遍历 orders 失败: %w", err)
		}
		rows.Close()
	}

	// ── fills_effective / fills（实盘表优先 live 库，缺表降级）──────────────
	var allFills []execFill
	fillsDB, fillTable, err := execPickTable(live, roDB, "fills_effective", "fills")
	if err != nil {
		return "", fmt.Errorf("检查 fills_effective/fills 失败: %w", err)
	}
	if fillTable == "fills" {
		notes = append(notes, "缺少 fills_effective 视图：回落 fills 原表（方向未生效勘误）")
	}
	if fillsDB == nil || fillTable == "" {
		missing.FillsTable = true
		notes = append(notes, "缺少表 fills_effective/fills：无法关联成交，fill_probability/slippage 保持 null")
	} else {
		fcols, err := calibTableColumns(fillsDB, fillTable)
		if err != nil {
			return "", fmt.Errorf("读 %s 列失败: %w", fillTable, err)
		}
		fsel := strings.Join([]string{
			execSelNum(fcols, "id"),
			execSelStr(fcols, "user_id"),
			execSelStr(fcols, "order_id"),
			execSelStr(fcols, "signal_id"),
			execSelStr(fcols, "code"),
			execSelStr(fcols, "side"),
			execSelStr(fcols, "traded_at"),
			execSelStr(fcols, "trade_id"),
			execSelStr(fcols, "signal_label"),
			execSelStr(fcols, "signal_kind"),
			execSelNum(fcols, "price"),
			execSelNum(fcols, "qty"),
			execSelNum(fcols, "signal_price"),
		}, ",")
		frows, err := fillsDB.Query("SELECT " + fsel + " FROM " + fillTable + " WHERE " + execSelStr(fcols, "side") + " = '买入' ORDER BY traded_at, id")
		if err != nil {
			return "", fmt.Errorf("查询 %s 失败: %w", fillTable, err)
		}
		for frows.Next() {
			var f execFill
			if err := frows.Scan(&f.ID, &f.UserID, &f.OrderID, &f.SignalID, &f.Code, &f.Side,
				&f.TradedAt, &f.TradeID, &f.SignalLabel, &f.SignalKind,
				&f.Price, &f.Qty, &f.SignalPrice); err != nil {
				frows.Close()
				return "", fmt.Errorf("读取成交行失败: %w", err)
			}
			sources.FillsRead++
			allFills = append(allFills, f)
		}
		if err := frows.Err(); err != nil {
			frows.Close()
			return "", fmt.Errorf("遍历成交失败: %w", err)
		}
		frows.Close()
	}

	// ── 关联成交：按 (user_id, order_id) 或 (user_id, signal_id) 等值连接 ──
	byUserOrder := map[string][]int{}
	byOrder := map[string][]int{}
	byUserSig := map[string][]int{}
	bySig := map[string][]int{}
	for i, f := range allFills {
		if f.OrderID != "" {
			byUserOrder[f.UserID+"|"+f.OrderID] = append(byUserOrder[f.UserID+"|"+f.OrderID], i)
			byOrder[f.OrderID] = append(byOrder[f.OrderID], i)
		}
		if f.SignalID != "" {
			byUserSig[f.UserID+"|"+f.SignalID] = append(byUserSig[f.UserID+"|"+f.SignalID], i)
			bySig[f.SignalID] = append(bySig[f.SignalID], i)
		}
	}
	orderFills := func(o execOrder) []int {
		seen := map[int]bool{}
		out := []int{}
		add := func(idx int) {
			if seen[idx] {
				return
			}
			f := allFills[idx]
			if o.UserID != "" && f.UserID != "" && o.UserID != f.UserID {
				return
			}
			seen[idx] = true
			out = append(out, idx)
		}
		if o.OrderID != "" {
			for _, idx := range byUserOrder[o.UserID+"|"+o.OrderID] {
				add(idx)
			}
			for _, idx := range byOrder[o.OrderID] {
				add(idx)
			}
		}
		if o.SignalID != "" {
			for _, idx := range byUserSig[o.UserID+"|"+o.SignalID] {
				add(idx)
			}
			for _, idx := range bySig[o.SignalID] {
				add(idx)
			}
		}
		return out
	}

	// ── 归因与派生（fills/label 归因链与 server/qmt_orders 同口径）──────
	nShapeBuyLabel := combat_agent.StrategyDisplayName("n_shape") + "·" + store.SignalLegName(store.SignalKindBuyStrategy)
	for i := range windowOrders {
		o := &windowOrders[i]
		idxs := orderFills(*o)
		o.FillIdx = idxs
		linked := make([]execFill, 0, len(idxs))
		for _, idx := range idxs {
			f := allFills[idx]
			linked = append(linked, f)
			if f.Qty > 0 {
				o.FillQty += f.Qty
				o.Filled = true
			}
			if o.EarliestFill == "" || f.TradedAt < o.EarliestFill {
				o.EarliestFill = f.TradedAt
			}
		}
		o.Strategy = execPickStrategy(*o, linked)
		// 标签显式命中（与计算出的 N形·买入 同串）也归 n_shape；ext: 占位仍不因 signal_id 命中。
		if o.Strategy == "" && o.SignalLabel == nShapeBuyLabel {
			o.Strategy = "n_shape"
		}
	}

	nShapeOrders := make([]execOrder, 0, len(windowOrders))
	for _, o := range windowOrders {
		if o.Strategy == "n_shape" {
			nShapeOrders = append(nShapeOrders, o)
		}
	}

	// ── VWAP 重算（minute_klines；研究库优先，缺则回落 live；scale=5 缺则 scale=1）
	minuteDB, _, err := execPickTable(roDB, live, "minute_klines")
	if err != nil {
		return "", fmt.Errorf("检查 minute_klines 失败: %w", err)
	}
	hasMinute := minuteDB != nil
	if !hasMinute {
		missing.MinuteKlinesTable = true
		notes = append(notes, "缺少表 minute_klines：无法重算委托时点 VWAP，vwap_uncovered_orders 记全量")
	}
	minuteCache := map[string][]execMinuteRow{}
	loadMinuteRows := func(code, dayCompact string) ([]execMinuteRow, bool) {
		if !hasMinute || strings.TrimSpace(code) == "" || len(dayCompact) != 8 {
			return nil, false
		}
		ckey := strings.TrimSpace(code) + "|" + dayCompact
		if rows, ok := minuteCache[ckey]; ok {
			return rows, len(rows) > 0
		}
		iso := execDashDay(dayCompact)
		raw := strings.TrimSpace(code)
		exact := raw
		like := raw + ".%"
		if i := strings.Index(raw, "."); i > 0 {
			like = raw[:i] + ".%"
		}
		var out []execMinuteRow
		for _, scale := range []int{5, 1} {
			rows, qerr := minuteDB.Query(`SELECT COALESCE(ts,''), COALESCE(vol,0), COALESCE(amount,0)
				FROM minute_klines
				WHERE (ts_code = ? OR ts_code LIKE ?) AND scale = ? AND ts >= ? AND ts < ?
				ORDER BY ts`, exact, like, scale, iso+" 00:00:00", iso+" 24:00:00")
			if qerr != nil {
				notes = append(notes, fmt.Sprintf("minute_klines 查询失败 code=%s day=%s: %v", code, iso, qerr))
				minuteCache[ckey] = nil
				return nil, false
			}
			for rows.Next() {
				var r execMinuteRow
				if err := rows.Scan(&r.Ts, &r.Vol, &r.Amount); err != nil {
					continue
				}
				out = append(out, r)
			}
			rows.Close()
			if len(out) > 0 {
				break
			}
		}
		minuteCache[ckey] = out
		return out, len(out) > 0
	}
	for i := range nShapeOrders {
		o := &nShapeOrders[i]
		rows, ok := loadMinuteRows(o.Code, o.DayCompact)
		if !ok {
			missing.VWAPUncoveredOrders++
			continue
		}
		vwap, ok := execVWAPAtOrder(o.CreatedAt, rows)
		if !ok || vwap <= 0 {
			missing.VWAPUncoveredOrders++
			continue
		}
		if bps, ok := eventstudy.VWAPGapBps(o.Price, vwap); ok {
			v := bps
			o.GapBps = &v
		}
	}

	// ── vwap_pullback 分桶 ──────────────────────────────────────────────
	gapBuckets := execBuildGapBuckets(*minBucketBps)
	type bucketAcc struct {
		orders  int
		filled  int
		ratios  []float64
		partial int
	}
	gapAcc := make([]bucketAcc, len(gapBuckets))
	timeAcc := map[string]*bucketAcc{}
	notionalAcc := make([]bucketAcc, len(execNotionalBuckets))
	ratiosByNotional := make([][]float64, len(execNotionalBuckets))
	filledN := 0
	for _, o := range nShapeOrders {
		if o.Filled {
			filledN++
		}
		if o.GapBps != nil {
			bi := execGapBucketIndex(*o.GapBps, gapBuckets)
			gapAcc[bi].orders++
			if o.Filled {
				gapAcc[bi].filled++
			}
		}
		tb, ok := eventstudy.BucketsTimeHHMM(o.CreatedAt)
		if !ok {
			tb = "unknown"
		}
		if timeAcc[tb] == nil {
			timeAcc[tb] = &bucketAcc{}
		}
		timeAcc[tb].orders++
		if o.Filled {
			timeAcc[tb].filled++
		}
		notional := o.Price * o.Qty
		nb := execNotionalBucket(notional)
		notionalAcc[nb].orders++
		if o.Filled {
			notionalAcc[nb].filled++
		}
		if o.Qty > 0 {
			r := o.FillQty / o.Qty
			ratiosByNotional[nb] = append(ratiosByNotional[nb], r)
			if o.Filled && o.FillQty > 0 && o.FillQty < o.Qty {
				notionalAcc[nb].partial++
			}
		}
	}

	makeFillBucket := func(label string, acc bucketAcc) execFillBucket {
		sampleOK := eventstudy.SampleGuard(acc.orders, *minSamples)
		var prob *float64
		if sampleOK {
			prob = eventstudy.FillProbability(acc.filled, acc.orders)
		}
		return execFillBucket{Bucket: label, Orders: acc.orders, Filled: acc.filled, FillProbability: prob, SampleOK: sampleOK}
	}

	// 按 gap/时间桶/名义额三个维度聚合委托到成交概率（样本不足保持 null）。
	byGap := make([]execFillBucket, 0, len(gapBuckets))
	for i, b := range gapBuckets {
		byGap = append(byGap, makeFillBucket(b.Label, gapAcc[i]))
	}
	timeKeys := make([]string, 0, len(timeAcc))
	for k := range timeAcc {
		timeKeys = append(timeKeys, k)
	}
	sort.Strings(timeKeys)
	byTime := make([]execFillBucket, 0, len(timeKeys))
	for _, k := range timeKeys {
		byTime = append(byTime, makeFillBucket(k, *timeAcc[k]))
	}
	byNotional := make([]execFillBucket, 0, len(execNotionalBuckets))
	capacityBuckets := make([]execCapacityBucket, 0, len(execNotionalBuckets))
	for i, label := range execNotionalBuckets {
		byNotional = append(byNotional, makeFillBucket(label, notionalAcc[i]))
		sampleOK := eventstudy.SampleGuard(notionalAcc[i].orders, *minSamples)
		var prob *float64
		if sampleOK {
			prob = eventstudy.FillProbability(notionalAcc[i].filled, notionalAcc[i].orders)
		}
		var ratioMean *float64
		if sampleOK && len(ratiosByNotional[i]) > 0 {
			sum := 0.0
			for _, r := range ratiosByNotional[i] {
				sum += r
			}
			v := sum / float64(len(ratiosByNotional[i]))
			ratioMean = &v
		}
		capacityBuckets = append(capacityBuckets, execCapacityBucket{
			Bucket:          label,
			Orders:          notionalAcc[i].orders,
			Filled:          notionalAcc[i].filled,
			FillProbability: prob,
			FillRatioMean:   ratioMean,
			PartialFills:    notionalAcc[i].partial,
			SampleOK:        sampleOK,
		})
	}
	vwapPullback := execVWAPPullback{
		OrdersTotal:      len(nShapeOrders),
		FilledOrders:     filledN,
		FillProbability:  eventstudy.FillProbability(filledN, len(nShapeOrders)),
		ByGapBucket:      byGap,
		ByTimeBucket:     byTime,
		ByNotionalBucket: byNotional,
		Source:           "orders+minute_klines",
		Note:             "fill_probability=null when no sample; buckets with n<min_samples never proposed",
	}
	notes = append(notes, fmt.Sprintf("vwap gap 分桶为研究展示口径（--min-bucket-bps=%.0f），不进生产静态参数", *minBucketBps))

	// ── chase_guard（仅 --box-log）──────────────────────────────────────
	missedN := gateCounts["vwap_pullback_passed"]
	var missedRate *float64
	if gateSkipsTotal > 0 {
		v := float64(missedN) / float64(gateSkipsTotal)
		missedRate = &v
	}
	if missing.BoxLogAbsent {
		notes = append(notes, "未提供可读 --box-log：chase_guard.source=absent，missed_rate=null（不把缺失当 0 样本）")
	}
	var boxStateOut map[string]int
	if stateRounds > 0 {
		boxStateOut = boxState
	}
	chase := execChaseGuard{
		Source:         boxSource,
		RoundsParsed:   roundsParsed,
		GateSkipsTotal: gateSkipsTotal,
		MissedN:        missedN,
		MissedRate:     missedRate,
		VWAPPremiumN:   gateCounts["vwap_premium"],
		VWAPMissingN:   gateCounts["vwap_missing"],
		Note:           "proxy: missed_rate = sum(vwap_pullback_passed) / sum(ns_buy_gates total) over buy-chain skip counters (not candidate count); null without --box-log",
		BoxState:       boxStateOut,
		GateCounts:     gateCounts,
	}

	// ── buy_confirm：延迟 / 滑点 / 容量 / 确认阶段 / signal→order ────────
	var latencies []float64
	var slipVals []float64
	slipSkipped := 0
	signalPriceMissing := 0
	timeoutOrders := 0
	cancelReasons := map[string]int{}
	for _, o := range nShapeOrders {
		if o.Filled {
			if lat, ok := eventstudy.LatencySeconds(o.CreatedAt, o.EarliestFill); ok {
				latencies = append(latencies, lat)
			}
		}
		if o.TimeoutSec > 0 {
			timeoutOrders++
		}
		if r := strings.TrimSpace(o.CancelReason); r != "" {
			cancelReasons[r]++
		}
	}
	seenFill := map[int]bool{}
	for _, o := range windowOrders {
		if o.Strategy != "n_shape" {
			continue
		}
		for _, idx := range o.FillIdx {
			if seenFill[idx] {
				continue
			}
			seenFill[idx] = true
			f := allFills[idx]
			sig := f.SignalPrice
			if sig <= 0 {
				sig = o.SignalPrice
			}
			if sig <= 0 {
				signalPriceMissing++
				slipSkipped++
				continue
			}
			if f.Price <= 0 {
				slipSkipped++
				continue
			}
			bps, ok := eventstudy.SlippageBps(f.Side, f.Price, sig)
			if !ok {
				slipSkipped++
				continue
			}
			slipVals = append(slipVals, bps)
		}
	}
	missing.SignalPriceMissingFills = signalPriceMissing
	confirmStages := execConfirmStages{
		ConfirmRounds:     gateCounts["confirm_rounds"],
		ConfirmSpan:       gateCounts["confirm_span"],
		ConfirmGapPending: gateCounts["confirm_gap_pending"],
		ConfirmRestart:    gateCounts["confirm_restart"],
		Source:            boxSource,
	}

	// signal_live：只取 buy:<码>:n_shape:<日> 键，at 与 created_at 差 ≥0 才记样本。
	signalLiveRead := 0
	var sigToOrderVals []float64
	signalLiveDB, _, err := execPickTable(live, roDB, "signal_live")
	if err != nil {
		return "", fmt.Errorf("检查 signal_live 失败: %w", err)
	}
	if signalLiveDB == nil {
		missing.SignalLiveTable = true
		notes = append(notes, "缺少表 signal_live：signal_to_order_s 无样本（null）")
	} else {
		type liveKey struct {
			userID string
			day    string
			code   string
			at     string
		}
		rows, err := signalLiveDB.Query(`SELECT COALESCE(user_id,''), COALESCE(day,''), COALESCE(key,''), COALESCE(at,'') FROM signal_live`)
		if err != nil {
			return "", fmt.Errorf("查询 signal_live 失败: %w", err)
		}
		var liveRows []liveKey
		for rows.Next() {
			var userID, day, key, at string
			if err := rows.Scan(&userID, &day, &key, &at); err != nil {
				rows.Close()
				return "", fmt.Errorf("读取 signal_live 行失败: %w", err)
			}
			signalLiveRead++
			if execStrategyFromSignalID(key) != "n_shape" {
				continue
			}
			parts := strings.Split(strings.TrimSpace(key), ":")
			code := ""
			if len(parts) >= 4 {
				code = parts[1]
			}
			dc := cntime.CompactDay(day)
			if dc == "" {
				if t := calibParseAt(at); !t.IsZero() {
					dc = cntime.DayCompactOf(t)
				}
			}
			if fromC != "" && (dc == "" || dc < fromC) {
				continue
			}
			if toC != "" && (dc == "" || dc > toC) {
				continue
			}
			liveRows = append(liveRows, liveKey{userID: userID, day: dc, code: code, at: at})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return "", fmt.Errorf("遍历 signal_live 失败: %w", err)
		}
		rows.Close()
		for _, lr := range liveRows {
			at := calibParseAt(lr.at)
			if at.IsZero() {
				continue
			}
			for _, o := range nShapeOrders {
				if calibPureCode(o.Code) != calibPureCode(lr.code) || o.DayCompact != lr.day {
					continue
				}
				if lr.userID != "" && o.UserID != "" && lr.userID != o.UserID {
					continue
				}
				ct := calibParseAt(o.CreatedAt)
				if ct.IsZero() {
					continue
				}
				sec := ct.Sub(at).Seconds()
				if sec >= 0 {
					sigToOrderVals = append(sigToOrderVals, sec)
				}
			}
		}
	}
	sources.SignalLiveRead = signalLiveRead

	// signal_decisions：仅作云端决策侧参考，不当盒端逐轮计数。
	decisionsRead := 0
	decDB, _, err := execPickTable(live, roDB, "signal_decisions")
	if err != nil {
		return "", fmt.Errorf("检查 signal_decisions 失败: %w", err)
	}
	if decDB == nil {
		missing.SignalDecisionsTable = true
		notes = append(notes, "缺少表 signal_decisions：仅跳过云端决策侧参考")
	} else {
		if err := decDB.QueryRow(`SELECT COUNT(*) FROM signal_decisions`).Scan(&decisionsRead); err != nil {
			notes = append(notes, fmt.Sprintf("signal_decisions 计数失败: %v", err))
		} else {
			var nsDec int
			if err := decDB.QueryRow(`SELECT COUNT(*) FROM signal_decisions WHERE COALESCE(strategy_key,'') = 'n_shape'`).Scan(&nsDec); err == nil {
				notes = append(notes, fmt.Sprintf("signal_decisions 仅作云端参考（n_shape 行=%d；last-write，不冒充盒端逐轮计数）", nsDec))
			}
		}
	}
	sources.DecisionsRead = decisionsRead

	buyConfirm := execBuyConfirm{
		OrderFillLatencyS: execDist{N: len(latencies), Median: eventstudy.MedianPtr(latencies), P90: eventstudy.P90Ptr(latencies)},
		SlippageBps:       execSlippageDist{N: len(slipVals), Median: eventstudy.MedianPtr(slipVals), P90: eventstudy.P90Ptr(slipVals), Skipped: slipSkipped},
		Capacity:          execCapacity{ByNotionalBucket: capacityBuckets, TimeoutOrders: timeoutOrders, CancelReasons: cancelReasons},
		ConfirmStages:     confirmStages,
		SignalToOrderS:    execSignalToOrder{N: len(sigToOrderVals), Median: eventstudy.MedianPtr(sigToOrderVals), P90: eventstudy.P90Ptr(sigToOrderVals), Caveat: "signal_live last-write only"},
	}

	// ── crowding 只读代理块（orders + fills_effective 同 30m 桶）─────────
	privileged := []string{}
	for _, part := range strings.Split(*privilegedStr, ",") {
		p := strings.TrimSpace(part)
		if p != "" {
			privileged = append(privileged, p)
		}
	}
	crowdOrders := make([]eventstudy.CrowdingOrder, 0, len(windowOrders))
	for _, o := range windowOrders {
		dayLabel := "unknown"
		if len(o.DayCompact) == 8 {
			dayLabel = execDashDay(o.DayCompact)
		}
		bucket, ok := eventstudy.BucketsTimeHHMM(o.CreatedAt)
		if !ok {
			bucket = "unknown"
		}
		var fillRatio *float64
		if o.Qty > 0 {
			v := o.FillQty / o.Qty
			fillRatio = &v
		}
		var orderSlips []float64
		for _, idx := range o.FillIdx {
			f := allFills[idx]
			sig := f.SignalPrice
			if sig <= 0 {
				sig = o.SignalPrice
			}
			if bps, ok := eventstudy.SlippageBps(f.Side, f.Price, sig); ok {
				orderSlips = append(orderSlips, bps)
			}
		}
		crowdOrders = append(crowdOrders, eventstudy.CrowdingOrder{
			UserID:      o.UserID,
			OrderID:     o.OrderID,
			Day:         dayLabel,
			TimeBucket:  bucket,
			CreatedAt:   o.CreatedAt,
			Strategy:    o.Strategy,
			Notional:    o.Price * o.Qty,
			Filled:      o.Filled,
			FillRatio:   fillRatio,
			SlippageBps: eventstudy.MedianPtr(orderSlips),
		})
	}
	crowdingBlock := eventstudy.AnalyzeCrowding(crowdOrders, privileged, *minSamples)

	// ── proposed_params（仅建议，不自动生效；样本不足保持空缺）───────────
	proposed := map[string]interface{}{}
	var bestIdx = -1
	var bestProb = -1.0
	for i := 0; i < len(gapBuckets)-1; i++ {
		acc := gapAcc[i]
		if !eventstudy.SampleGuard(acc.orders, *minSamples) {
			continue
		}
		p := eventstudy.FillProbability(acc.filled, acc.orders)
		if p == nil {
			continue
		}
		if *p > bestProb {
			bestProb = *p
			bestIdx = i
		}
	}
	if bestIdx >= 0 {
		lo := gapBuckets[bestIdx].Lo
		suggested := -lo / 100.0
		if suggested < 0 {
			suggested = -suggested
		}
		mr := "null"
		if missedRate != nil {
			mr = fmt.Sprintf("%.4f", *missedRate)
		}
		proposed["vwap_pullback_pct"] = map[string]interface{}{
			"suggested": suggested,
			"bucket":    gapBuckets[bestIdx].Label,
			"n":         gapAcc[bestIdx].orders,
			"evidence":  fmt.Sprintf("fill_probability=%.4f; missed_rate=%s; n=%d", bestProb, mr, gapAcc[bestIdx].orders),
		}
	}
	calib := map[string]interface{}{}
	for _, k := range timeKeys {
		acc := timeAcc[k]
		if !eventstudy.SampleGuard(acc.orders, *minSamples) {
			continue
		}
		p := eventstudy.FillProbability(acc.filled, acc.orders)
		if p == nil {
			continue
		}
		calib[k] = map[string]interface{}{"n": acc.orders, "fill_probability": *p, "suggested": "observe_only"}
	}
	if len(calib) > 0 {
		proposed["bucket_calibration"] = calib
	}
	if len(proposed) == 0 {
		notes = append(notes, "样本不足：未生成 proposed_params 建议；生产灰度参数保持默认 0/关闭")
	}

	// ── from/to 实际样本边界与产物落盘 ──────────────────────────────────
	fromLabel, toLabel := "", ""
	if len(nShapeOrders) > 0 {
		days := make([]string, 0, len(nShapeOrders))
		for _, o := range nShapeOrders {
			if len(o.DayCompact) == 8 {
				days = append(days, o.DayCompact)
			}
		}
		if len(days) > 0 {
			sort.Strings(days)
			fromLabel = execDashDay(days[0])
			toLabel = execDashDay(days[len(days)-1])
		}
	}
	dateTag := cntime.DayCompactOf(cntime.Now())
	if toC != "" {
		dateTag = toC
	}
	report := nshapeExecReport{
		Strategy:     "n_shape",
		From:         fromLabel,
		To:           toLabel,
		MinSamples:   *minSamples,
		Applied:      false,
		Sources:      sources,
		Missing:      missing,
		VWAPPullback: vwapPullback,
		ChaseGuard:   chase,
		BuyConfirm:   buyConfirm,
		Crowding:     crowdingBlock,
		ExecLabel: map[string]interface{}{
			"available": false,
			"reason":    "requires_intraday_vwap_windows; old Label untouched",
		},
		ProposedParams: proposed,
		Notes:          notes,
	}

	dir := filepath.Join(*outDir, "artifacts", "research")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("创建产物目录失败: %w", err)
	}
	body, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "n_shape_exec_"+dateTag+".json")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		return "", fmt.Errorf("写产物失败: %w", err)
	}
	return path, nil
}
