// baostock 数据源装载实现（B0 主数据源）。
// 装载策略与 Tushare 不同：Tushare 行情按交易日拉全市场，baostock 按单票拉全历史
// （每票一次 kline 即含原始日线+估值+换手+ST+停牌；复权因子另一次调用）。财务按
// (票, 年, 季) 逐季拉取（baostock 接口粒度），故单独 `finance` 子命令按研究池后台执行。
package main

import (
	"fmt"
	"log"
	"math"
	"os"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// bsIndexCodes 基准/风格指数 + 上证综指（baostock 代码，与 Tushare 格式不同：sh.000300 等）。
// 与 `indexCodes` 必须同集合：判据侧要求四只都到目标日，装载侧少一只就是永远 PARTIAL。
var bsIndexCodes = []struct{ code, name string }{
	{"sh.000001", "000001.SH"}, // 上证综指（IndexChange 大盘腿）
	{"sh.000300", "000300.SH"}, // 沪深300
	{"sh.000905", "000905.SH"}, // 中证500
	{"sh.000852", "000852.SH"}, // 中证1000
}

// bsFull 全量装载：元数据 → 指数 → 行情类（逐票）→ 财务（可选，见 finance 子命令）。
// （bsFull loads metadata, index bars, then per-stock bar-like tables. Financials are
// loaded separately via the `finance` subcommand.）
func bsFull(db *store.DB, c *data.BaostockClient, start, end string) error {
	if err := bsLoadMeta(db, c); err != nil {
		return fmt.Errorf("元数据: %v", err)
	}
	if err := bsLoadIndex(db, c, start, end); err != nil {
		return fmt.Errorf("指数: %v", err)
	}
	return bsRunDaily(db, c, start, end, nil, false)
}

// bsMetaDates §B4-META（2026-09-26）：上市/退市元数据回填——baostock query_stock_basic 全表
// 一次调用（含退市样本），写 stocks.list_date/delist_date。这是 §WS-D D-2 时点股票池
// （store.UniverseAt / btreplay PointInTime）的数据前提：旧 bsLoadMeta 把两列写死空串，
// 防线有代码没粮草。语义：默认只更新已在库的票；--with-delisted 时把退市票补成骨架行
// （日线由后续 daily 断点续拉补齐），供回放池真正含退市样本。
// English: §B4-META — one-call full listing/delisting metadata backfill (the fuel for the
// point-in-time universe); with --with-delisted delisted names get skeleton rows too.
func bsMetaDates(db *store.DB, c *data.BaostockClient, withDelisted bool) error {
	rows, err := c.AllStockBasic()
	if err != nil {
		return fmt.Errorf("stock_basic 全表: %w", err)
	}
	existing := make(map[string]bool, len(rows))
	if codes, err := db.StockCodes(); err == nil {
		for _, ts := range codes {
			existing[ts] = true
		}
	}
	listings := make([]store.StockListing, 0, len(rows))
	total, added := 0, 0
	for _, r := range rows {
		// type=1 才是股票（全表里混着指数/基金，其余字段形态不同，直接跳过）。
		if s := r.S("type"); s != "" && s != "1" {
			continue
		}
		ts := data.BsCodeToTS(r.S("code"))
		if ts == "" || ts == r.S("code") {
			continue
		}
		l := store.StockListing{
			TsCode:     ts,
			Name:       r.S("code_name"),
			ListDate:   normDate(r.S("ipodate")),
			DelistDate: normDate(r.S("outdate")),
		}
		if !existing[ts] {
			// 不在库 = 新样本（多为退市票）。未开 --with-delisted 时不加骨架行，
			// 只回填已在库票的日期——保证默认路径不改变行情装载范围。
			if !withDelisted || r.S("status") != "0" {
				continue
			}
			added++
		}
		listings = append(listings, l)
		total++
	}
	if _, err := db.UpsertStockListings(listings); err != nil {
		return err
	}
	log.Printf("[dataload] §B4-META 上市/退市元数据回填 %d 行（其中新补退市骨架 %d 行，含退市=%v）", total, added, withDelisted)
	return nil
}

// bsLoadMeta 装载股票列表 + 交易日历。
// （bsLoadMeta loads the stock universe and trading calendar.）
func bsLoadMeta(db *store.DB, c *data.BaostockClient) error {
	rows, err := c.AllStock()
	if err != nil {
		return err
	}
	stocks := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		ts := data.BsCodeToTS(r.S("code"))
		if ts == "" || ts == r.S("code") {
			continue
		}
		stocks = append(stocks, map[string]any{
			"ts_code": ts, "name": r.S("code_name"),
			"area": "", "industry": "", "market": "",
			"list_date": "", "delist_date": "",
		})
	}
	if n, err := db.InsertRows("stocks", store.TableColumns("stocks"), stocks); err != nil {
		return err
	} else {
		log.Printf("[dataload] stocks 写入 %d 行", n)
	}

	// §B4-META：股票列表落库后紧接回填上市/退市元数据（时点股票池 §WS-D D-2 的数据前提）；
	// 本腿失败只告警不中断行情装载——但降级读数由回放侧 §B4-PIT 覆盖率闸显式抬出，不会静默。
	// English: §B4-META — metadata backfill rides along with meta load; a failure here is
	// surfaced later by the replay-side coverage guard, never silently.
	if err := bsMetaDates(db, c, false); err != nil {
		log.Printf("[dataload] §B4-META 元数据回填失败（时点池将按降级口径运行）: %v", err)
	}

	// 交易日历自 2015 年起全量落库（§RESEARCH-ZERO-OUTPUT：抽成 bsLoadCalendar 共用）。
	return bsLoadCalendar(db, c)
}

// bsLoadCalendar 刷新 trade_cal（baostock：2015-01-01 ～ today+45 天，与 cntime.CalendarEndDay 同源）。
func bsLoadCalendar(db *store.DB, c *data.BaostockClient) error {
	cal, err := c.TradeDays("2015-01-01", cntime.CalendarEndDay(time.Now()))
	if err != nil {
		return err
	}
	calRows := make([]map[string]any, 0, len(cal))
	for _, r := range cal {
		calRows = append(calRows, map[string]any{
			"cal_date": normDate(r.S("calendar_date")),
			"is_open":  int(r.F("is_open")),
		})
	}
	if n, err := db.InsertRows("trade_cal", store.TableColumns("trade_cal"), calRows); err != nil {
		return err
	} else {
		log.Printf("[dataload] trade_cal 写入 %d 行", n)
	}
	return nil
}

// bsLoadIndex 装载指数日线。
// （bsLoadIndex loads index daily bars.）
func bsLoadIndex(db *store.DB, c *data.BaostockClient, start, end string) error {
	start = toISO(start)
	end = toISO(end)
	for _, idx := range bsIndexCodes {
		rows, err := c.IndexKline(idx.code, start, end)
		if err != nil {
			log.Printf("[dataload] index %s 失败（跳过）: %v", idx.name, err)
			continue
		}
		recs := make([]map[string]any, 0, len(rows))
		for _, r := range rows {
			recs = append(recs, map[string]any{
				"ts_code": idx.name, "trade_date": normDate(r.S("date")),
				"open": r.F("open"), "high": r.F("high"), "low": r.F("low"), "close": r.F("close"),
				"pre_close": r.F("preclose"), "change": r.F("pctchg"),
				"pct_chg": r.F("pctchg"), "vol": r.F("volume") / 100, "amount": r.F("amount"),
			})
		}
		if n, err := db.InsertRows("index_daily", store.TableColumns("index_daily"), recs); err != nil {
			return err
		} else {
			log.Printf("[dataload] index_daily %s 写入 %d 行", idx.name, n)
		}
	}
	return nil
}

// bsRunDaily 逐票增量装载 daily/adj_factor/daily_basic/stk_limit。
// 断点续传：按 daily 表单票最近交易日续拉（四表同票同批写入，幂等）。
// 健壮性：单只股票失败重试 3 次（baostock 单连接长时间跑易断），重试仍失败则
// 记录日志并跳过该股票继续（不中断整批），保证全市场能跑完；后续可再次断点续传补齐。
// （bsRunDaily incrementally loads bar-like tables per stock, resuming after each stock's
// latest daily trade date; the four tables are upserted together per stock. Robustness: retries a
// failing stock up to 3 times (baostock's single connection tends to drop on long runs); if it still
// fails, logs and skips that stock to keep the full universe moving, and a later run can top it up.）
// bsRunDaily 逐票拉日线（§BOARD-COVER 判定腿配套的中段回补能力）：
// onlyCodes 非空时只拨清单内代码（-codes 圈定范围，避免全市场陪跑）；
// noResume=true 时忽略每股 MAX(trade_date)+1 断点、强制从 -start 重拉——
// 2026-10-12 实录：.BJ 先补上了 20260917 以后的日子，断点被顶到最新，
// 中段（20260829~0916）六周空洞靠常规 daily 永远追不平（from=nextDay(max)>end 直接跳过）。
// English: bsRunDaily — optional codes filter + no-resume force pull; the resume point being
// pushed past the gap made mid-span holes permanently unreachable by the normal daily pass.
func bsRunDaily(db *store.DB, c *data.BaostockClient, start, end string, onlyCodes []string, noResume bool) error {
	// §CAL-REFRESH：夜间链与 quant-dataload-delta 都只走 `dataload daily`，日历必须在这里刷新；
	// 失败不阻断行情装载（行情断点用 MAX(daily)），但必须留痕；发现入口 §CAL-STALE 会兜底判红。
	if err := bsLoadCalendar(db, c); err != nil {
		log.Printf("[dataload] §CAL-REFRESH 交易日历刷新失败（继续行情装载）: %v", err)
	} else if max, err := db.MaxCalDate(); err == nil && max != "" {
		log.Printf("[dataload] §CAL-REFRESH trade_cal max=%s", max)
	}
	codes := onlyCodes
	if codes == nil {
		var err error
		codes, err = db.StockCodes()
		if err != nil {
			return err
		}
	}
	log.Printf("[dataload] 行情类开始：%d 只股票（baostock 逐票，no-resume=%v）", len(codes), noResume)
	tStart := time.Now()
	done, inserted, skipped := 0, 0, 0
	// maxRetry 单票失败最大重试次数（网络错误 10002007 等，重试前短暂等待）。
	const maxRetry = 3
	for _, code := range codes {
		n, err := bsLoadStockTables(db, c, code, start, end, noResume)
		// 失败重试（网络错误 10002007 等；每次重试前短暂等待，让 baostock 连接恢复）
		for attempt := 0; err != nil && attempt < maxRetry; attempt++ {
			log.Printf("[dataload] %s 重试 %d/%d: %v", code, attempt+1, maxRetry, err)
			time.Sleep(time.Duration(attempt+1) * 2 * time.Second)
			n, err = bsLoadStockTables(db, c, code, start, end, noResume)
		}
		if err != nil {
			// 重试耗尽仍失败 → 跳过该股票（记录，不中断整批）
			log.Printf("[dataload] %s 重试 %d 次仍失败，跳过: %v", code, maxRetry, err)
			skipped++
			continue
		}
		inserted += n
		done++
		if done%100 == 0 || done == len(codes) {
			log.Printf("[dataload] 行情类进度 %d/%d，累计 %d 行，跳过 %d，耗时 %v",
				done, len(codes), inserted, skipped, time.Since(tStart).Round(time.Second))
		}
	}
	log.Printf("[dataload] 行情类完成：%d 只，累计 %d 行，跳过 %d，耗时 %v",
		len(codes), inserted, skipped, time.Since(tStart).Round(time.Second))
	// §0929SCALE-⑩ baostock 腿原样落"元"，不做换算；但收尾同样要抽检自证——
	// 判据读的是库，与来源无关，这条腿同样会被历史混源污染。只 WARN 不改判装载结果。
	checkLoadedAmountScale(db)
	// §IDX-NIGHTLY（owner 2026-12-18 裁决：指数纳入日更）：行情类收尾确保 index_daily 尾段覆盖到
	// 最近已收盘交易日；已覆盖时零网络请求，缺尾段才复用 runIndexGap 拉取并写后自证覆盖。
	// 失败只留痕、不回滚已落库行情类（次日重试或人工 `dataload index` 可补）。
	idxEnd := clampEndToLastClosedDay(end)
	if err := ensureIndexTail(db, c, "baostock", "", "", start, idxEnd); err != nil {
		log.Printf("[dataload] §IDX-NIGHTLY 指数尾段刷新失败（不回滚行情类）: %v", err)
	}
	return nil
}

// clampEndToLastClosedDay §W3-a 半根K线防线（数据正确性 P0）：
// 盘中（北京时间 <15:00 的交易日）增量下载时，akshare 新浪降级链会返回"当日未收盘 bar"
// （close=现价、volume=半日量）。该行入库后 MaxTradeDate=今天，当晚正常装载从"明天"续传，
// 当天真实 OHLCV 永不回填——脏数据静默进入因子装配/回测/寻优。故在请求侧把 end 收敛到
// 上一个已收盘日：end==今日 且 当前<15:00(北京) → end 前移一天；再由 nextDay/断点语义保证
// 收盘后的正常装载能补上今天。周末/节假日天然不触发（end<today）。
// English: §W3-a half-bar guard — during intraday incremental loads the akshare fallback returns an
// unfinished today-bar which permanently blocks tonight's real refill via the MaxTradeDate checkpoint.
// Clamp `end` to yesterday when requesting today before Beijing 15:00.
func clampEndToLastClosedDay(end string) string {
	loc := time.FixedZone("CST", 8*3600)
	now := time.Now().In(loc)
	today := now.Format("2006-01-02")
	if end != today {
		return end
	}
	if h := now.Hour()*60 + now.Minute(); h >= 15*60 {
		return end // 收盘后：当日 bar 已完整，允许写入
	}
	yest := now.AddDate(0, 0, -1)
	// §CAL-GATE（D-25-1 统一闸口）：回退"上一个已收盘日"走 data.IsTradingDay。
	// 本 CLI 进程通常没加载日历，此时判据与旧周末写法逐字等价（fail-open 同向）；
	// 一旦日历在进程内被注入（测试/未来接线），长假回退自动跟着正确，不再留第二套口径。
	for !data.IsTradingDay(yest) {
		yest = yest.AddDate(0, 0, -1)
	}
	log.Printf("[dataload] 盘中半根K线防线: end %s → %s（收盘后自动补当日）", end, yest.Format("2006-01-02"))
	return yest.Format("2006-01-02")
}

// bsLoadStockTables 装载单只股票的行情类四表，返回插入行数。
// （bsLoadStockTables loads one stock's four bar-like tables, returning inserted rows.）
func bsLoadStockTables(db *store.DB, c *data.BaostockClient, code, start, end string, noResume bool) (int, error) {
	from := start
	if !noResume {
		max, err := db.MaxTradeDate("daily", code)
		if err != nil {
			return 0, err
		}
		if max != "" {
			from = nextDay(max)
			if from > end {
				return 0, nil // 已最新，跳过
			}
		}
	}
	end = clampEndToLastClosedDay(end) // §W3-a 半根K线防线
	bsCode := data.TsCodeToBS(code)
	isoFrom, isoEnd := toISO(from), toISO(end)

	kl, err := c.StockKline(bsCode, isoFrom, isoEnd)
	if err != nil {
		return 0, err
	}
	if len(kl) == 0 {
		return 0, nil
	}

	daily, basis, limits := make([]map[string]any, 0, len(kl)), make([]map[string]any, 0, len(kl)), make([]map[string]any, 0, len(kl))
	for _, r := range kl {
		// §P2-F：tradestatus 只在**明确读到 0**时才当停牌跳过。
		// 旧写法 `int(r.F("tradestatus")) == 0` 把"这一列没有读数"（降级腿的空串）与
		// "今天真的停牌"（读数=0）混成同一个判据：降级日整行不落库＝静默丢数据，
		// 而旧版把降级腿硬编码成 "1" 之后又变成"什么都能落"——两头都不对。
		// 现在的口径：缺测＝不因它而跳过（新浪/东财只返回有成交的日子），读到 0＝停牌才跳。
		if ts, ok := r.FOk("tradestatus"); ok && int(ts) == 0 {
			continue // 停牌日跳过（等价 Tushare 缺行语义）
		}
		date := normDate(r.S("date"))
		closeV, preClose := r.F("close"), r.F("preclose")
		// §P2-F 落库口径：涨跌幅/估值/ST 这几列在降级行里是"没测到"，必须写 NULL 而不是 0。
		// 0 在 pct_chg 语义里是"平盘"这一**真实读数**，把缺测落成 0 会让广度统计
		// （上涨家数占比、板块平均涨跌幅）把断源日算成平盘日——这正是 2026-10-05 审计里
		// 「降级链把断源日写成平盘」的落点。读侧的排除判据见 store.DailySourceNotDegraded。
		pct, pctOK := r.FOk("pctchg")
		daily = append(daily, map[string]any{
			"ts_code": code, "trade_date": date,
			"open": r.F("open"), "high": r.F("high"), "low": r.F("low"), "close": closeV,
			"pre_close": preClose,
			// change 与 pct_chg 同进同退：只知价格差而涨跌读数缺失时留半行"半 known"，
			// 读侧会误判"这行有涨跌数据"（change 也能折算出涨跌）。
			"change":  numOrNil(closeV-preClose, pctOK),
			"pct_chg": numOrNil(pct, pctOK),
			"vol":     r.F("volume") / 100, // 股 → 手
			"amount":  r.F("amount"),
			// §P2-F 来源列：baostock / sina_degraded / eastmoney_degraded（sidecar 行尾带出）。
			// 缺失时按主链路处理（老 sidecar 不带这列），但降级语义仍以列值为准。
			"source": dailySourceOf(r),
		})
		basis = append(basis, map[string]any{
			"ts_code": code, "trade_date": date,
			"turnover_rate": r.F("turn"),
			"pe_ttm":        numOrNil(r.FOk("pettm")),
			"pb":            numOrNil(r.FOk("pbmrq")),
			"ps_ttm":        numOrNil(r.FOk("psttm")),
			"pcf_ttm":       numOrNil(r.FOk("pcfncfttm")),
			// is_st 缺测写 NULL（不是 0＝"确定不是 ST"）：下游 ST 相关判据必须能看见"不知道"。
			"is_st": numOrNil(r.FOk("isst")),
		})
		// 涨跌停价：isST 缺测时按非 ST 计算（新浪/东财降级行不给 ST 态）。
		// 取向说明：这里不因为"不知道是不是 ST"就整行不落停板价——缺停板价会让回测护栏
		// 直接失效（无从判涨跌停），而 ±10% 对非 ST 主板是正确值、对 ST 偏松；
		// 偏松方向是"少拦一点"，与 §P2-F 的"不得伪造读数"不冲突（读数本身已是 NULL）。
		up, down := limitUpDown(preClose, int(r.F("isst")), code, date)
		if up > 0 {
			limits = append(limits, map[string]any{"ts_code": code, "trade_date": date, "up_limit": up, "down_limit": down})
		}
	}

	// 复权因子是 baostock K 线里拿不到的独立数据集：按分红实施日对齐 backadjustfactor，
	// 供下游把未复权价还原成可比价格序列。
	//
	// §ADJ(P0-A 20260922) 落库口径声明（下游取数语义以本行为准）：adj_factor 是
	// 【事件稀疏点】表——trade_date 写入的是分红实施日 normDate(dividoperatedate)，
	// 一只票一年通常只有 0~3 行，而不是每个交易日一行。因此下游读取必须按
	// "不晚于该交易日的最近一个事件日" **前向填充**（实现见 internal/store 的
	// HfqBars 相关子查询 与 ths_tables.go 的 LegacyAdjFactorAt，两处语义一致）；
	// 任何"因子日与行情日相等"的等值 JOIN 都会让非除权日因子落空、COALESCE 兜成 1，
	// 使后复价退化为不复权价。
	adj, err := c.AdjFactor(bsCode, isoFrom, isoEnd)
	if err != nil {
		return 0, err
	}
	adjRows := make([]map[string]any, 0, len(adj))
	for _, r := range adj {
		adjRows = append(adjRows, map[string]any{
			"ts_code": code, "trade_date": normDate(r.S("dividoperatedate")),
			"adj_factor": r.F("backadjustfactor"),
		})
	}

	// 分表批量入库：daily / daily_basic / stk_limit / adj_factor，空表跳过。
	total := 0
	for _, t := range []struct {
		table string
		rows  []map[string]any
	}{{"daily", daily}, {"daily_basic", basis}, {"stk_limit", limits}, {"adj_factor", adjRows}} {
		if len(t.rows) == 0 {
			continue
		}
		n, err := db.InsertRows(t.table, store.TableColumns(t.table), t.rows)
		if err != nil {
			return 0, err
		}
		total += int(n)
	}
	return total, nil
}

// numOrNil 把 FOk 的两值返回折成"落库值"：有读数→数值，无读数→nil（写 NULL）。
// §P2-F 的落库侧唯一姿势：降级腿给不出的列不能落成 0（0 在涨跌/ST 语义里都是真实读数）。
// （numOrNil maps FOk's (value, ok) to a nullable insert value: nil becomes SQL NULL.）
func numOrNil(v float64, ok bool) any {
	if !ok {
		return nil
	}
	return v
}

// dailySourceOf 取 sidecar 行尾的来源标记并归一：缺列（老 sidecar）按主链路 baostock 处理，
// 带 degraded 后缀的（sina_degraded / eastmoney_degraded）原样落库，供读侧筛除。
// English: normalize the sidecar's per-row source tag; a missing column means the primary chain.
func dailySourceOf(r data.TushareRow) string {
	s := strings.ToLower(strings.TrimSpace(r.S("source")))
	if s == "" {
		return "baostock"
	}
	return s
}

// stMainBoardBandChangedDay 沪深主板 ST 涨跌幅由 5% 调为 10% 的实施日（2026-07-06）。
// 公告口径：沪深主板风险警示股票涨跌幅自 2026-07-06 起与主板普通股一致（10%）；
// 创业板/科创板 ST 20%、北交所 ST 30% 不变。
const stMainBoardBandChangedDay = "20260706"

// limitUpDown 按板块/ST 规则计算当日涨跌停价（回测护栏用）。
// 主板 ±10%；创业板(300/301)/科创板(688/689) ±20%；北交所(4/8/920) ±30%；
// 2026-07-06 起沪深主板 ST 也与普通股同档 ±10%，仅该日之前的主板 ST 历史行仍按 ±5%。
// 精确到分（四舍五入）；上市初期无涨跌停的近似由 pre_close=0 时返回 0 兜底。
// （limitUpDown computes limit-up/down prices from board/ST rules as a backtest guard rail.）
func limitUpDown(preClose float64, isST int, code, date string) (up, down float64) {
	if preClose <= 0 {
		return 0, 0
	}
	ratio := 0.10
	switch {
	case strings.HasPrefix(code, "300"), strings.HasPrefix(code, "301"),
		strings.HasPrefix(code, "688"), strings.HasPrefix(code, "689"):
		ratio = 0.20
	case strings.HasPrefix(code, "4"), strings.HasPrefix(code, "8"),
		strings.HasPrefix(code, "920"):
		ratio = 0.30
	case isST == 1 && date < stMainBoardBandChangedDay:
		ratio = 0.05
	}
	round := func(v float64) float64 { return math.Round(v*100) / 100 }
	return round(preClose * (1 + ratio)), round(preClose * (1 - ratio))
}

// bsLoadFinancial 按(票,年,季)装载财务类（fina_indicator + income）。
// 断点续传：按 fina_indicator 单票最近报告期跳过。全市场逐季约需数十万次调用，故按研究池
// （--codes 文件）执行；cashflow 暂不装载（CFP 因子已由 daily_basic.pcf_ttm 提供）。
// （bsLoadFinancial loads fina_indicator+income per (stock, year, quarter), resuming per stock
// by its latest report end_date. Run with a --codes pool file since full-market is slow.
// cashflow is skipped for now — the CFP factor already uses daily_basic.pcf_ttm.）
func bsLoadFinancial(db *store.DB, c *data.BaostockClient, startYear, endYear int, codes []string) error {
	log.Printf("[dataload] 财务类开始：%d 只股票 × %d-%d 年逐季", len(codes), startYear, endYear)
	tStart := time.Now()
	pulled := 0
	for i, code := range codes {
		maxE, err := db.MaxEndDate("fina_indicator", code)
		if err != nil {
			return err
		}
		for year := startYear; year <= endYear; year++ {
			for q := 1; q <= 4; q++ {
				stat := statDateOf(year, q)
				if maxE != "" && stat <= maxE {
					continue // 该报告期已装载
				}
				bsCode := data.TsCodeToBS(code)
				profit, err := c.FinaProfit(bsCode, year, q)
				if err != nil {
					return fmt.Errorf("%s profit %dq%d: %v", code, year, q, err)
				}
				if len(profit) == 0 {
					continue // 无该期数据
				}
				// 逐期拉取利润表/成长/资产负债后组装入库。
				growth, err := c.FinaGrowth(bsCode, year, q)
				if err != nil {
					return fmt.Errorf("%s growth %dq%d: %v", code, year, q, err)
				}
				balance, err := c.FinaBalance(bsCode, year, q)
				if err != nil {
					return fmt.Errorf("%s balance %dq%d: %v", code, year, q, err)
				}
				if err := bsInsertFinancial(db, code, profit, growth, balance); err != nil {
					return fmt.Errorf("%s insert %dq%d: %v", code, year, q, err)
				}
				pulled++
			}
		}
		if (i+1)%100 == 0 || i == len(codes)-1 {
			log.Printf("[dataload] 财务类进度 %d/%d，已拉 %d 期，耗时 %v", i+1, len(codes), pulled, time.Since(tStart).Round(time.Second))
		}
	}
	log.Printf("[dataload] 财务类完成：%d 只，%d 期，耗时 %v", len(codes), pulled, time.Since(tStart).Round(time.Second))
	return nil
}

// bsInsertFinancial 把某期 profit/growth/balance 写入 fina_indicator + income 两表。
// 注意：baostock 的 MBRevenue/npMargin/gpMargin 只有年报（Q4）有值，中间报告期为空 → 存 NULL。
// （bsInsertFinancial writes one period's profit/growth/balance into fina_indicator+income.
// baostock only fills MBRevenue/npMargin/gpMargin for annual reports; interim periods are NULL.）
func bsInsertFinancial(db *store.DB, code string, profit, growth, balance []data.TushareRow) error {
	p := profit[0]
	ann, stat := normDate(p.S("pubdate")), normDate(p.S("statdate"))

	// 组装财务主表与利润表行：中间期缺字段由 optF 回退 NULL。
	fina := map[string]any{
		"ts_code": code, "end_date": stat, "ann_date": ann,
		"eps":                optF(p, "epsttm"),
		"roe":                optF(p, "roeavg"),
		"grossprofit_margin": optF(p, "gpmargin"),
		"netprofit_margin":   optF(p, "npmargin"),
		"debt_to_assets":     optF(firstRow(balance), "liabilitytoasset"),
		"yoy_or":             nil,
		"yoy_net_profit":     optF(firstRow(growth), "yoyni"),
	}
	income := map[string]any{
		"ts_code": code, "end_date": stat,
		"n_income_attr_p": optF(p, "netprofit"),
		"revenue":         optF(p, "mbrevenue"),
		"total_revenue":   optF(p, "mbrevenue"),
	}
	if _, err := db.InsertRows("fina_indicator", store.TableColumns("fina_indicator"), []map[string]any{fina}); err != nil {
		return err
	}
	_, err := db.InsertRows("income", store.TableColumns("income"), []map[string]any{income})
	return err
}

// bsLoadAdjFactor 专项补齐 adj_factor 表（复权因子）。
// 落库口径与 bsLoadStockTables 内的因子腿完全一致：trade_date = 分红实施日，事件稀疏点，
// 下游按前向填充取数（见本文件 §ADJ(P0-A 20260922) 口径声明）。
// 背景：daily 表已最新但 adj_factor 可能单独缺失（如 baostock 对 adjust_factor 接口失败时）。
// bsLoadStockTables 的断点只看 daily 表，daily 满了会跳过整只股票，补不了缺失的因子。
// 本函数按 adj_factor 单票断点续拉：一次调用覆盖整段区间，空则全量拉，非空则从最近之后补。
// （bsLoadAdjFactor backfills the adj_factor table on its own. bsLoadStockTables resumes by the
// daily table only, so a full daily table skips the stock and leaves missing factors. This walks
// the adj_factor table's own per-stock resume point; one call fetches the whole span.）
func bsLoadAdjFactor(db *store.DB, c *data.BaostockClient, codes []string, start, end string) error {
	log.Printf("[dataload] adj_factor 补齐开始：%d 只股票（baostock 逐票单次全区间）", len(codes))
	tStart := time.Now()
	done, inserted, skipped := 0, 0, 0
	// maxRetry 单票失败最大重试次数（复权因子拉取重试）。
	const maxRetry = 3
	for _, code := range codes {
		maxD, err := db.MaxTradeDate("adj_factor", code)
		if err != nil {
			return err
		}
		from := start
		if maxD != "" {
			from = nextDay(maxD)
			if from > end {
				skipped++
				continue // 该票因子已是最新
			}
		}
		bsCode := data.TsCodeToBS(code)
		adj, err := c.AdjFactor(bsCode, toISO(from), toISO(end))
		for attempt := 0; err != nil && attempt < maxRetry; attempt++ {
			log.Printf("[dataload] %s adj_factor 重试 %d/%d: %v", code, attempt+1, maxRetry, err)
			time.Sleep(time.Duration(attempt+1) * 2 * time.Second)
			adj, err = c.AdjFactor(bsCode, toISO(from), toISO(end))
		}
		if err != nil {
			log.Printf("[dataload] %s adj_factor 重试 %d 次仍失败，跳过: %v", code, maxRetry, err)
			skipped++
			continue
		}
		// 组装复权因子行并批量入库，计数插入与完成数。
		rows := make([]map[string]any, 0, len(adj))
		for _, r := range adj {
			rows = append(rows, map[string]any{
				"ts_code": code, "trade_date": normDate(r.S("dividoperatedate")),
				"adj_factor": r.F("backadjustfactor"),
			})
		}
		if len(rows) > 0 {
			n, err := db.InsertRows("adj_factor", store.TableColumns("adj_factor"), rows)
			if err != nil {
				return fmt.Errorf("%s adj_factor insert: %v", code, err)
			}
			inserted += int(n)
		}
		done++
		if done%500 == 0 || done == len(codes) {
			log.Printf("[dataload] adj_factor 进度 %d/%d，累计 %d 行，跳过 %d，耗时 %v",
				done, len(codes), inserted, skipped, time.Since(tStart).Round(time.Second))
		}
	}
	log.Printf("[dataload] adj_factor 完成：%d 只，累计 %d 行，跳过 %d，耗时 %v",
		len(codes), inserted, skipped, time.Since(tStart).Round(time.Second))
	return nil
}

// optF 取行字段；空值/缺失返回 nil（写库为 NULL），有值返回 float64。
// （optF returns the float value of a cell, or nil when empty/missing so it is stored as NULL.）
func optF(r data.TushareRow, key string) any {
	if len(r.S(key)) == 0 {
		return nil
	}
	return r.F(key)
}

// firstRow 取 rows[0]（无行返回空行）。
func firstRow(rows []data.TushareRow) data.TushareRow {
	if len(rows) == 0 {
		return nil
	}
	return rows[0]
}

// statDateOf 返回某年某季的报告期末日 YYYYMMDD。
func statDateOf(year, quarter int) string {
	m := []int{3, 6, 9, 12}[quarter-1]
	return fmt.Sprintf("%04d%02d31", year, m)
}

// toISO 把 YYYYMMDD 转 YYYY-MM-DD（baostock 日期格式）。
func toISO(d string) string {
	d = strings.TrimSpace(d)
	if len(d) == 8 && !strings.Contains(d, "-") {
		return d[:4] + "-" + d[4:6] + "-" + d[6:]
	}
	return d
}

// normDate 把 YYYY-MM-DD 或 YYYYMMDD 统一为 YYYYMMDD。
func normDate(d string) string {
	d = strings.TrimSpace(d)
	if len(d) == 10 && d[4] == '-' {
		return d[:4] + d[5:7] + d[8:]
	}
	return d
}

// readCodesFile 读取 --codes 指定的研究池文件（每行一个 ts_code，支持 # 注释）。
func readCodesFile(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, strings.SplitN(line, " ", 2)[0])
	}
	return out, nil
}
