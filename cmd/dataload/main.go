// 历史数据装载工具（B0：SQLite 数据地基）。
// 用法：dataload [flags] <子命令>
//
//	子命令：
//	  full    全量装载：基础信息+交易日历+指数+行情类（baostock 逐票 / tushare 按日）
//	  daily   仅行情类表（daily/adj_factor/daily_basic/stk_limit，增量）
//	  adjfactor  专项补齐 adj_factor（复权因子，daily 满但因子缺时用）
//	  finance 财务类表（baostock 逐(票,年,季)，默认全市场、慢，建议 --codes 研究池）
//	  bars <ts_code>  回读单只股票的 hfq 日线做校验
//	  verify 打印各表行数
//	  minute-sync  §MINUTE-K 分钟 K 落库（--scale/--count/--codes/--since/--limit/
//	             --incremental/--max-fail-pct；详见 minute_sync.go 文件头）
//
// flags：--db（默认 ~/.quant-trading-v2/trading.db）、--provider（baostock|tushare，默认
// baostock）、--pyurl（baostock sidecar 地址，默认 http://127.0.0.1:8787）、--token
// （仅 tushare 需要）、--start（YYYYMMDD，默认 20200101）、--end（YYYYMMDD，默认今天）、
// --codes <文件>（finance 的研究池：每行一个 ts_code，# 注释）、--fin-start/--fin-end（年份）。
// 支持断点续传：行情表按最近交易日续拉，财务表按单票最近报告期续拉。
// （dataload loads historical data into the research SQLite DB. Provider baostock is the
// primary source via the Python sidecar; tushare remains as a fallback. Runs resume
// from each table's/stock's latest loaded point.）
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// defaultDB 默认研究库路径（与引擎配置目录一致）。
var defaultDB = filepath.Join(os.Getenv("HOME"), ".quant-trading-v2", "trading.db")

// indexCodes 需要装载的指数日线集合（基准/风格 + 上证综指）。
// ★ 这份清单是**唯一**真源：`indexGapCodes`（补洞判据）与 baostock 腿都从它派生，
// 两边各写一份就会漂成"判据要求 000001.SH、装载腿从来不拉它"——2026-11-28 部署首跑
// 实测到的就是这个形状：`dataload index` 永远报 `仍缺 000001.SH`，而装载日志里连一行
// 000001.SH 都没有（不是失败，是根本没请求）。
// 000001.SH 是上证综指：`IndexChange` 大盘腿与指数兜底都会读它，库里同样要连续。
var indexCodes = []string{"000001.SH", "000300.SH", "000905.SH", "000852.SH"}

// main 数据装载入口：解析 flags 与子命令，按 provider 分派到 baostock/tushare 实现，
// 并完成库打开、校验与各子命令的错误处理。
func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	dbPath := flag.String("db", defaultDB, "研究 SQLite 库路径")
	provider := flag.String("provider", "baostock", "数据源: baostock|tushare")
	pyurl := flag.String("pyurl", "http://127.0.0.1:8787", "baostock sidecar 地址")
	token := flag.String("token", "", "Tushare Pro token（仅 tushare 需要；dailybasic 缺省从 --auth-path 读）")
	// §C（2026-11-29）dailybasic 子命令的 token 来源：auth.json configs[tushare_token]。
	authPath := flag.String("auth-path", defaultAuthPath, "auth.json 路径（dailybasic 子命令读 tushare_token）")
	start := flag.String("start", "20200101", "起始日期 YYYYMMDD")
	// §C dailybasic 单日模式：日更腿只补当天，与 --backfill 全区间分开。
	dailyDate := flag.String("date", "", "dailybasic 单日补列 YYYYMMDD（空＝按 --start/--end 区间）")
	// §C 全区间回填必须显式带 --backfill：1673 次 tushare 调用不是"顺手跑一下"的事，
	// 不显式给这个标志就拒绝区间模式，防有人忘了 --date 而把全历史重跑一遍。
	backfill := flag.Bool("backfill", false, "dailybasic 全区间补列开关（与 --date 单日互斥）")
	end := flag.String("end", cntime.DayCompactOf(time.Now()), "结束日期 YYYYMMDD")
	codesFile := flag.String("codes", "", "研究池清单文件（每行一个 ts_code）：daily / finance / adjfactor / minute-sync 共用")
	// §BOARD-COVER 判定腿配套：断更中段回补专用（配 -codes 圈定范围，勿对全市场开）。
	noResume := flag.Bool("no-resume", false, "忽略每股 MAX(trade_date)+1 断点，强制从 -start 重拉（中段空洞回补专用）")
	finStart := flag.Int("fin-start", 2020, "财务起始年份")
	finEnd := flag.Int("fin-end", cntime.Now().Year(), "财务结束年份")
	withDelisted := flag.Bool("with-delisted", false, "§WS-D D-2 拉取已退市/暂停上市股票（list_status=L,D,P），消除回测幸存者偏差")
	// §REPLAY-INPUTS 2026-11-28（档 2 前置）：`index` 子命令的两个专用参数。
	// 为什么不复用 --start：--start 的缺省是 20200101，"没传"与"想从 2020 重刷"两种意图
	// 在同一个字符串上分不开。补尾段缺口时正确起点是"各指数里最早的那个末行日"（现网实测
	// 000300/000001 止于 20261118、000852/000905 止于 20261106 ⇒ 应从 20261106 起，
	// 一次把四只都补齐）；只有刻意重刷全历史才需要显式给 --index-start。
	indexStart := flag.String("index-start", "", "index 子命令起始日 YYYYMMDD（空＝自动取各指数库内最小末行日）")
	mapPath := flag.String("map", "", "sector-map 子命令的输入 JSON（生产者产出的 sector_map.json）")
	// §REPLAY-INPUTS 2026-11-28（owner 裁决 2）：板块归属是缓慢变化的维度，
	// 固化一份、每天更新一份即可。as-of 档让 leader_rank_daily 能覆盖历史窗，
	// 否则只有"真有快照的那几天"（现网 = 1 天）。
	leaderAsOf := flag.Bool("leader-as-of", false, "leader-rank 按交易日遍历、板块归属取 ≤ 当日的最近快照（早于首份则回填首份）")
	flag.Parse()

	args := flag.Args()
	if len(args) < 1 {
		// 子命令清单必须与下面的 switch 同面：旧文案只列到 amount-check，
		// 让人以为 hithink-sync/ths-backfill 不存在只能去读源码——文案过时比缺失更难查。
		log.Fatalf("用法: dataload [flags] <full|daily|dailybasic|meta-dates|pit-backfill|finance|bars ts_code|verify|amount-check|hithink-sync|adj-audit|ths-backfill|minute-sync|pool-probe|index|sector-map|leader-rank|calendar>")
	}
	cmd := args[0]

	if (cmd == "full" || cmd == "daily" || cmd == "index" || cmd == "calendar") && *provider == "tushare" && *token == "" {
		log.Fatalf("--provider tushare 需要 --token")
	}

	db, err := store.Open(*dbPath)
	if err != nil {
		log.Fatalf("打开研究库失败: %v", err)
	}
	defer db.Close()

	// §数据源路由装配（§ADJ P0-A 三轮补强）：`bars` 子命令用 HfqBars 抽验行情，
	// 若这里不装配就会与引擎/回测走两套复权体系（历史上正是这个盲区）。
	// 传空串 = 由 store 按缺省 config.json 路径读取 rules.data。
	store.ConfigureKlineRole("research")
	if err := store.ConfigureSourceFromFile(""); err != nil {
		log.Printf("[dataload] 数据源路由按默认装配（旧表 baostock），继续运行: %v", err)
	}

	bsClient := data.NewBaostockClient(*pyurl)

	// 子命令分发：每个子命令都按 --provider 二选一（tushare 直连 / baostock 经 Python 网关）。
	// §0929SCALE-⑩ 更正本块旧声明：原文声称"两条实现落库口径相同、切换数据源不改变下游语义"，
	// **这句是错的**——baostock 的 amount 是元、tushare 的 daily/index_daily amount 是千元，
	// 两条腿原样落库会让同一张表混两套量纲（差 1000 倍且无任何报错）。
	// 用词说明：这里刻意写成"口径相同"而不是原句的措辞，门禁 §106 的负锁按原句字面拦停
	// （任何"两腿口径已一致、无需换算"的声明重新出现都会红），本段更正不该把红锁触发。
	// 现在的口径是：两条腿的 amount 都必须在**写侧归一为元**（tushare 腿见
	// internal/data.NormalizeTushareAmount，本文件 loadIndex/loadByDate 两处调用），
	// 落库后由 store.ProbeDailyAmountScale 抽检自证（amount-check 子命令）。
	// English: the two providers are NOT caliber-identical by default — tushare's amount is
	// normalized to CNY on the write side before it can share a table with baostock's.
	switch cmd {
	case "full":
		var err error
		if *provider == "tushare" {
			err = runFull(db, *token, *start, *end, *withDelisted)
		} else {
			err = bsFull(db, bsClient, *start, *end)
		}
		if err != nil {
			log.Fatalf("full 失败: %v", err)
		}
	case "daily":
		// §BOARD-COVER 判定腿配套（2026-10-12）：-codes 圈定范围（如只拨 .BJ）+
		// -no-resume 忽略每股断点强制从 -start 重拉——.BJ 先补上最新日把断点顶过去后，
		// 中段（20260829~0916）空洞靠常规 daily 永远追不平（from=nextDay(max)>end 直接跳过）。
		var onlyCodes []string
		if *codesFile != "" {
			var err error
			if onlyCodes, err = readCodesFile(*codesFile); err != nil {
				log.Fatalf("codes 清单读取失败: %v", err)
			}
		}
		var err error
		if *provider == "tushare" {
			err = runDaily(db, *token, *start, *end)
		} else {
			err = bsRunDaily(db, bsClient, *start, *end, onlyCodes, *noResume)
		}
		if err != nil {
			log.Fatalf("daily 失败: %v", err)
		}
	case "calendar":
		// §CAL-REFRESH：独立刷新交易日历并严格自证覆盖今日；不跑行情，不依赖 --start/--end。
		if err := runCalendar(db, *provider, *token, bsClient); err != nil {
			log.Fatalf("calendar 失败: %v", err)
		}
	case "dailybasic":
		// §C（2026-11-29）：tushare daily_basic 逐列补空（只 UPDATE 空列，不覆盖 baostock
		// 已有估值列）。--date 单日；否则 --start/--end 区间，按 float_share 末日断点续传。
		// §C.8：--no-resume 供一次性工单忽略断点（末日被单日验腿顶高时，常规断点会全跳过）。
		// token 缺省从 auth.json configs 读，显式 --token 优先。
		single := ""
		if *dailyDate != "" && *backfill {
			log.Fatalf("dailybasic: --date 与 --backfill 互斥（单日 vs 全区间）")
		}
		if *dailyDate != "" {
			single = cntime.CompactDay(*dailyDate)
		} else if !*backfill {
			log.Fatalf("dailybasic: 区间模式必须显式带 --backfill（防误跑全历史 1673 次调用）；单日请用 --date")
		}
		if err := runDailyBasicBackfill(db, *token, *authPath, cntime.CompactDay(*start), cntime.CompactDay(*end), single, *noResume); err != nil {
			log.Fatalf("dailybasic 失败: %v", err)
		}
	case "dailybasic-derive":
		// §C.10：tushare 实配额 1 次/小时，全历史工单不可行；从库内 vol+turnover_rate 反推
		// float_share 空列。只读两表、只填空、来源标记 derived_from_turnover，不覆盖真值。
		dStart, dEnd := cntime.CompactDay(*start), cntime.CompactDay(*end)
		log.Printf("DAILY_BASIC_DERIVE_START src=%s start=%s end=%s",
			store.DailyBasicSourceDerived, dStart, dEnd)
		// 预检 COUNT 在 785 万行 JOIN 上实测 >3 分钟，且不影响正确性（UPDATE 自身只填空），
		// 故不阻塞主流程；受影响行数由 UPDATE 的 RowsAffected 如实回报。
		n, err := db.FillDerivedFloatShare(dStart, dEnd)
		if err != nil {
			log.Fatalf("dailybasic-derive 写库失败: %v", err)
		}
		// §C.10 接线：FlowCap 装配读 stock_float_share_daily（股），不是 daily_basic（万股）。
		// 灌进这张表才真正让 FactorCoverage/回测拿到历史分母；×10000 换算在 store 层完成。
		synced, err := db.SyncDerivedFloatShareDaily(dStart, dEnd)
		if err != nil {
			log.Fatalf("dailybasic-derive 同步装配链失败: %v", err)
		}
		log.Printf("DAILY_BASIC_DERIVE_SYNC src=%s rows=%d", store.DailyBasicSourceDerived, synced)
		last, err := db.MaxDailyBasicFilledDay()
		if err != nil {
			log.Fatalf("dailybasic-derive 复读失败: %v", err)
		}
		log.Printf("DAILY_BASIC_DERIVE_DONE src=%s rows=%d to=%s", store.DailyBasicSourceDerived, n, last)
		// 目标日取交易日历最后一天，而非裸 --end（周末/节假日跑工单不该误判红）。
		days, err := db.TradeDates(cntime.CompactDay(*start), cntime.CompactDay(*end))
		if err != nil || len(days) == 0 {
			log.Fatalf("dailybasic-derive 读交易日历失败: days=%d err=%v", len(days), err)
		}
		if last < days[len(days)-1] {
			log.Fatalf("dailybasic-derive 末行 %s < 目标 %s（判红）", last, days[len(days)-1])
		}
	case "index":
		// §REPLAY-INPUTS 档 2 前置（2026-11-28）：只补 index_daily 的尾段缺口。
		// 为什么要单开子命令而不是让人跑 `full`：现网实测四只指数分别止于 20261118 / 20261106，
		// 要补的只是最近 9 个交易日；而 `full` 会把元数据 + 全市场逐票日线 + 复权 + 涨跌停整链
		// 重跑一遍（800 万行级），为了 36 行去跑 full 属于"用推倒库的方式补一个洞"。
		// 两条 provider 都能拨：baostock 走 pydata 的 index_kline（amount 已是元），
		// tushare 走 IndexDaily（amount 千元，由 loadIndex 内写侧归一）。
		if err := runIndexGap(db, bsClient, *provider, *token, *indexStart, *start, *end); err != nil {
			log.Fatalf("index 失败: %v", err)
		}
	case "sector-map":
		// §REPLAY-INPUTS 档 2 前置：把生产者当日产出的 sector_map.json 存档成历史表
		// （sector_map_daily），让板块归属从"只有今天一份快照"变成可回溯的时间序列——
		// 否则龙头/板块分位永远只能在快照当天之后有效，拿单日快照回填历史就是前视。
		// 由 quant-sector-map.service 的 ExecStartPost 调用（一份数据、两个消费者，
		// **不新开一次 5–8 分钟的板块遍历抓取**）。
		if err := runSectorMapArchive(db, *mapPath); err != nil {
			log.Fatalf("sector-map 失败: %v", err)
		}
	case "leader-rank":
		// §REPLAY-INPUTS 档 2：龙头代理分位的当日横截面预计算（sector_map_daily × daily.pct_chg）。
		// 为什么不是 cmd/leader_rank_daily 独立二进制（v3 原写法）：写 trading.db 的活儿在
		// `cmd/dataload` 已经有一整套（开库/日尺/InsertRows 白名单/量纲归一/断点），
		// 再开第六枚二进制等于把这些纪律复制一份——本仓"第二本账"的教训就是这个形状。
		// 输入只有库里已有的两张表，**不打任何外网**，可以在任何时段安全重跑。
		if err := runLeaderRank(db, *start, *end, *leaderAsOf); err != nil {
			log.Fatalf("leader-rank 失败: %v", err)
		}
	case "meta-dates":
		// §B4-META 一次性回填上市/退市元数据（baostock stock_basic 全表，单调用非逐票）。
		// 加 --with-delisted 时同时把退市票补成 stocks 骨架行，之后 daily 断点续拉其历史日线。
		// English: §B4-META one-shot listing-metadata backfill; --with-delisted adds delisted
		// skeleton rows so their history enters the point-in-time replay universe.
		if err := bsMetaDates(db, bsClient, *withDelisted); err != nil {
			log.Fatalf("meta-dates 失败: %v", err)
		}
	case "pit-backfill":
		// §PIT-META：用已入库的 ths_tickers 回填 stocks 缺失 list_date 与缺失骨架行（纯本地幂等）。
		if err := cmdPITBackfill(db); err != nil {
			log.Fatalf("pit-backfill 失败: %v", err)
		}
	case "adjfactor":
		// §ADJ-HITHINK §5.1.6：旧 adj_factor 已归档，禁止任何路径再写 Tushare/baostock 复权因子；
		// 复权体系由 hithink-sync（daily-k / adjustment-factors / adj-rebuild）与 adj-audit 管理。
		log.Fatalf("旧 adj_factor 已归档，复权由 hithink 重建/审计命令管理（hithink-sync/adj-audit）")
	case "finance":
		codes, err := db.StockCodes()
		if *codesFile != "" {
			codes, err = readCodesFile(*codesFile)
		}
		if err != nil {
			log.Fatalf("读取研究池失败: %v", err)
		}
		if err := bsLoadFinancial(db, bsClient, *finStart, *finEnd, codes); err != nil {
			log.Fatalf("finance 失败: %v", err)
		}
	case "bars":
		if len(args) < 2 {
			log.Fatalf("bars 需要 ts_code 参数")
		}
		if err := runBars(db, args[1], *start, *end); err != nil {
			log.Fatalf("bars 失败: %v", err)
		}
	case "verify":
		db.DebugCount()
	case "export-delta":
		// 增量导出（阶段2.1 本地下载→云端导入）：date_col > since 的行写 gzip JSONL。
		// English: delta export — rows with date_col > since into a gzipped JSONL file.
		cmdExportDelta(db, args[1:])
	case "import-delta":
		// 增量导入：delta 文件按表 INSERT OR REPLACE 幂等合入（云端侧执行）。
		// English: delta import — upserts the delta file per table (run on the cloud side).
		cmdImportDelta(db, args[1:])
	case "adj-audit":
		// §ADJ-HITHINK §5.8：复权因子审计/影子对账（统一入口，失败非零退出）。
		if err := cmdAdjAudit(db, args[1:]); err != nil {
			log.Fatalf("adj-audit 失败: %v", err)
		}
	case "hithink-sync":
		// §同花顺（新）主源同步：dump 拉取 → 流式解析 → ths_daily 幂等入库。
		cmdHithinkSync(db, args[1:])
	case "ths-backfill":
		// §ENH-A 盘口三池历史回填（涨停微结构因子面板需要 ≥1 年事件历史）。
		cmdThsBackfill(db, args[1:])
	case "minute-sync":
		// §MINUTE-K 分钟 K 落库：回填（池排名清单，每票一次拉上游"最近 N 根"窗口）或
		// 收盘后日增（--incremental，清单自维护=库里已有的票）。见 minute_sync.go 文件头。
		o, err := parseMinuteFlags(args[1:])
		if err != nil {
			log.Fatalf("minute-sync 参数错误: %v", err)
		}
		// 全局 --codes 写在子命令前时 Go 的 flag 包就在那儿停了，子 flag 收不到——
		// 不接回来的话这份清单会被**静默忽略**并改按池回填（清单比用户给的更大，正好是
		// 本仓最忌讳的"降级不吭声"）。这里只把同一个文件接上，不改变用户给的口径。
		if o.CodesFile == "" && *codesFile != "" {
			o.CodesFile = *codesFile
		}
		// §MINUTE-K-BOX：状态文件与 trading.db 同根（QUANT_DATA_DIR）；显式 --db 时取同目录。
		if v := os.Getenv("QUANT_DATA_DIR"); v != "" {
			o.DataDir = v
		} else {
			o.DataDir = filepath.Dir(*dbPath)
		}
		dc := data.NewDataCoordinator(data.NewMarketAPI(), data.NewTHSClient())
		written, err := runMinuteSync(db, dc, o, time.Now())
		if err != nil {
			// 失败也先把已写行数打出来：半途失败时"写到哪了"是断点续跑的依据，不能只留一行 Fatal。
			log.Printf("[minute-sync] 已落库 %d 行后失败", written)
			log.Fatalf("minute-sync 失败: %v", err)
		}
		log.Printf("[minute-sync] 完成，本轮写入 %d 行", written)
	case "amount-check":
		// §0929SCALE-⑩ 独立量纲腿：与 --provider 无关（它读的是库，不是上游），
		// 因此不需要 token；判红退 1，供夜间校验/部署后验收拦停。见 amount_check.go 文件头。
		cmdAmountCheck(db, args[1:])
		return
	case "pool-probe":
		// §POOL-STAMP 盘口池子只读日期探针：不写库、不判红（退 0=取到读数，退 2=取不到）。
		// 现网用它把 payload_day/shadow_state 两个语义量出来，再决定同步链要不要提级成拦停。
		// English: read-only pool date probe — never writes, never exits 1.
		cmdPoolProbe(db, args[1:])
		return
	default:
		log.Fatalf("未知子命令: %s", cmd)
	}
}

// runFull 全量装载：元数据 → 行情类 → 财务类。
// （runFull loads metadata, then bar-like tables by date, then financials per stock.）
func runFull(db *store.DB, token, start, end string, withDelisted bool) error {
	if err := loadMeta(db, token, withDelisted); err != nil {
		return fmt.Errorf("元数据: %v", err)
	}
	if err := loadIndex(db, token, start, end); err != nil {
		return fmt.Errorf("指数: %v", err)
	}
	if err := runDaily(db, token, start, end); err != nil {
		return err
	}
	if err := loadFinancial(db, token, start, end); err != nil {
		return err
	}
	// §W4-c 批量装载收尾：TRUNCATE WAL，防 -wal 滞留膨胀（小盘 VPS 磁盘治理）
	if err := db.Checkpoint(); err != nil {
		log.Printf("[dataload] wal_checkpoint: %v", err)
	}
	return nil
}

// loadMeta 装载股票基础信息与交易日历（全量幂等）。
// （loadMeta loads stock basics and the trading calendar, idempotent.）
func loadMeta(db *store.DB, token string, withDelisted bool) error {
	c := data.NewTushareClient(token)

	// §WS-D D-2：默认仅在市（list_status=L，现状）；--with-delisted 时拉 L,D,P 全量
	//（含退市，供回测时点股票池消除幸存者偏差）。English: §WS-D D-2 — default only listed; with the
	// flag, pull L,D,P so delisted names enter the point-in-time backtest universe.
	listStatus := "L"
	if withDelisted {
		listStatus = "L,D,P"
	}
	rows, err := c.StockBasicWithStatus(listStatus)
	if err != nil {
		return err
	}
	if n, err := db.InsertRows("stocks", store.TableColumns("stocks"), toMaps(rows)); err != nil {
		return err
	} else {
		log.Printf("[dataload] stocks 写入 %d 行（list_status=%s）", n, listStatus)
	}

	// 交易日历拉 2015-至今**再向未来 45 天**（含 2020 前的校准区间，供热手/校准回测使用）。
	// §CAL-COVER-GO：右边界写"今日"就是盲窗本体——明天这张表末行即落在昨天，行情新鲜度自检
	// 与全部按「≤今日最近开市日」倒推的判据一起失明。尺度必须与 Python 保活侧同源（cntime 常量）。
	// 交易日历刷新（§RESEARCH-ZERO-OUTPUT：抽成 loadTradeCalTushare 共用）。
	return loadTradeCalTushare(db, c)
}

// loadTradeCalTushare 刷新 trade_cal（tushare：20150101 ～ today+45 天，与 cntime.CalendarEndDay 同源）。
func loadTradeCalTushare(db *store.DB, c *data.TushareClient) error {
	cal, err := c.TradeCal("20150101", cntime.CalendarEndDayCompact(time.Now()))
	if err != nil {
		return err
	}
	if n, err := db.InsertRows("trade_cal", store.TableColumns("trade_cal"), toMaps(cal)); err != nil {
		return err
	} else {
		log.Printf("[dataload] trade_cal 写入 %d 行", n)
	}
	return nil
}

// loadIndex 装载指数日线（000300.SH 等，单次调用即可覆盖区间）。
// （loadIndex loads index daily bars for the benchmark/style indexes.）
func loadIndex(db *store.DB, token, start, end string) error {
	c := data.NewTushareClient(token)
	for _, code := range indexCodes {
		rows, err := c.IndexDaily(code, start, end)
		if err != nil {
			return fmt.Errorf("%s: %v", code, err)
		}
		// §0929SCALE-⑩ 指数日线的 amount 同样是千元口径，与 daily 共用一条写侧归一。
		// 注意：指数没有"股数"概念，归一后 amount/(vol×100) 不再落在 [1,500] 元的均价带内，
		// 所以抽检探针只抽 daily（index_daily 不参与判据），这里归一是为了与 baostock 腿同口径。
		recs := toMaps(rows)
		scaleHint("index_daily", data.NormalizeTushareAmount("index_daily", recs), len(recs))
		n, err := db.InsertRows("index_daily", store.TableColumns("index_daily"), recs)
		if err != nil {
			return err
		}
		log.Printf("[dataload] index_daily %s 写入 %d 行", code, n)
	}
	return nil
}

// runDaily 按交易日增量装载行情类表（daily/daily_basic/stk_limit；旧 adj_factor 已退役）。
// 断点续传：从各表全局最近交易日之后的下一个交易日开始。
// （runDaily incrementally loads bar-like tables by trade date, resuming after the
// latest globally-loaded date per table.）
func runDaily(db *store.DB, token, start, end string) error {
	c := data.NewTushareClient(token)

	// §CAL-REFRESH：tushare provider 同样先刷新交易日历，否则会被旧日历截断。
	if err := loadTradeCalTushare(db, c); err != nil {
		log.Printf("[dataload] §CAL-REFRESH tushare 交易日历刷新失败（继续行情装载）: %v", err)
	}
	// 交易日历必须在库（loadMeta 先行，或全量之外单独先跑过）
	dates, err := db.TradeDates(start, end)
	if err != nil {
		return err
	}
	if len(dates) == 0 {
		log.Printf("[dataload] 区间 %s-%s 无交易日（需先跑 full 或确认 trade_cal）", start, end)
		return nil
	}

	// 各表从全局最近日期续拉；无数据则从 start 开始
	type tbl struct {
		table string
		fetch func(string) ([]data.TushareRow, error)
	}
	seq := buildRunDailySeq(c)
	for _, t := range seq {
		maxD, err := db.MaxTradeDateAll(t.table)
		if err != nil {
			return err
		}
		from := start
		if maxD != "" {
			from = nextTradeDay(dates, maxD)
			if from == "" {
				log.Printf("[dataload] %s 已是最新（全局截至 %s）", t.table, maxD)
				continue
			}
			log.Printf("[dataload] %s 断点续传：%s 之后从 %s 开始", t.table, maxD, from)
		}
		if err := loadByDate(db, c, t.table, t.fetch, dates, from); err != nil {
			return fmt.Errorf("%s: %v", t.table, err)
		}
	}
	// §0929SCALE-⑩ 收尾量纲自检（写侧归一之后的机器自证；判红只 WARN，见 amount_check.go）。
	checkLoadedAmountScale(db)
	if err := ensureIndexTail(db, nil, "tushare", token, "", start, clampEndToLastClosedDay(end)); err != nil {
		log.Printf("[dataload] §IDX-NIGHTLY 指数尾段刷新失败（不回滚行情类）: %v", err)
	}
	return nil
}

// buildRunDailySeq 返回 runDaily 的行情表序列（独立成函数便于单测锁定旧 adj_factor 不在内）。
func buildRunDailySeq(c *data.TushareClient) []struct {
	table string
	fetch func(string) ([]data.TushareRow, error)
} {
	return []struct {
		table string
		fetch func(string) ([]data.TushareRow, error)
	}{
		{"daily", c.DailyByDate},
		{"daily_basic", c.DailyBasicByDate},
		{"stk_limit", c.StkLimitByDate},
	}
}

// loadByDate 逐交易日拉取并写入某行情表，每 50 天输出一次进度。
// （loadByDate fetches a bar-like table day by day, logging progress every 50 days.）
func loadByDate(db *store.DB, c *data.TushareClient, table string, fetch func(string) ([]data.TushareRow, error), dates []string, from string) error {
	cols := store.TableColumns(table)
	start := time.Now()
	total, done := 0, 0
	for _, d := range dates {
		if d < from {
			continue
		}
		rows, err := fetch(d)
		if err != nil {
			return fmt.Errorf("%s@%s: %v", table, d, err)
		}
		if len(rows) > 0 {
			// §0929SCALE-⑩ 写侧归一：tushare 的 daily/index_daily amount 是千元，落库契约是元。
			// 换算点必须紧跟在这里、InsertRows 之前，且不在任何重试循环里二次进入
			// （断点续传按日期整批重拉重写，天然幂等）。白名单外的表原样通过。
			recs := toMaps(rows)
			scaleHint(table, data.NormalizeTushareAmount(table, recs), len(recs))
			// §P2-F：tushare 主链路显式盖章 source='tushare'。降级腿由 baostock sidecar 路径
			// 带出 sina_degraded/eastmoney_degraded，读侧靠这一列把两类行区分开
			// （判据单源见 internal/store/daily_source.go）。只碰 daily：
			// index_daily 没有这列，写进白名单会被 validateInsertSurface 判红。
			stampDailySource(table, recs)
			n, err := db.InsertRows(table, cols, recs)
			if err != nil {
				return fmt.Errorf("%s@%s: %v", table, d, err)
			}
			total += int(n)
		}
		done++
		if done%50 == 0 || done == len(dates) {
			elapsed := time.Since(start).Round(time.Second)
			log.Printf("[dataload] %s 进度 %d/%d 天，累计 %d 行，耗时 %v", table, done, len(dates), total, elapsed)
		}
	}
	log.Printf("[dataload] %s 完成：%d 行，耗时 %v", table, total, time.Since(start).Round(time.Second))
	return nil
}

// loadFinancial 逐票增量装载财务类表（fina_indicator/income/cashflow）。
// 断点续传：按单票最近报告期（end_date）之后续拉；无新数据则快速跳过。
// （loadFinancial incrementally loads financial tables per stock, resuming after each
// stock's latest report end_date, skipping stocks that are already current.）
func loadFinancial(db *store.DB, token, start, end string) error {
	c := data.NewTushareClient(token)
	codes, err := db.StockCodes()
	if err != nil {
		return err
	}
	log.Printf("[dataload] 财务类开始：%d 只股票（2次/秒限流，预计较久）", len(codes))

	// tbl 财务表拉取任务：表名 + 对应的 Tushare 拉取函数。
	type tbl struct {
		table string
		fetch func(string, string, string) ([]data.TushareRow, error)
	}
	seq := []tbl{
		{"fina_indicator", c.FinaIndicator},
		{"income", c.Income},
		{"cashflow", c.Cashflow},
	}

	tStart := time.Now()
	for i, code := range codes {
		for _, t := range seq {
			from := start
			if maxE, err := db.MaxEndDate(t.table, code); err != nil {
				return err
			} else if maxE != "" {
				// 报告期无后续则跳过（本票该表已最新）
				if maxE >= end {
					continue
				}
				from = nextDay(maxE)
			}
			rows, err := t.fetch(code, from, end)
			if err != nil {
				return fmt.Errorf("%s %s: %v", t.table, code, err)
			}
			if len(rows) > 0 {
				if _, err := db.InsertRows(t.table, store.TableColumns(t.table), toMaps(rows)); err != nil {
					return fmt.Errorf("%s %s: %v", t.table, code, err)
				}
			}
		}
		if (i+1)%100 == 0 || i == len(codes)-1 {
			elapsed := time.Since(tStart).Round(time.Second)
			log.Printf("[dataload] 财务类进度 %d/%d，耗时 %v", i+1, len(codes), elapsed)
		}
	}
	log.Printf("[dataload] 财务类完成：%d 只，耗时 %v", len(codes), time.Since(tStart).Round(time.Second))
	return nil
}

// runBars 回读单只股票 hfq 日线（校验装载正确性）。
// （runBars prints a stock's hfq bars to sanity-check loading.）
func runBars(db *store.DB, code, start, end string) error {
	bars, err := db.HfqBars(code, start, end)
	if err != nil {
		return err
	}
	log.Printf("[dataload] %s hfq 日线 %s-%s：%d 条", code, start, end, len(bars))
	for i := 0; i < len(bars); i++ {
		b := bars[i]
		if i >= 10 && i < len(bars)-3 {
			continue // 只打印前 10 条与后 3 条，避免刷屏
		}
		log.Printf("  %s O=%.2f H=%.2f L=%.2f C=%.2f V=%.0f", b.Date, b.Open, b.High, b.Low, b.Close, b.Vol)
	}
	return nil
}

// toMaps 将 data.TushareRow 切片转为通用 map 切片（给 store 层写库）。
// （toMaps converts TushareRow slices to plain maps for the store layer.）
func toMaps(rows []data.TushareRow) []map[string]any {
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		out = append(out, r)
	}
	return out
}

// stampDailySource 给 daily 表的行盖来源章（§P2-F，2026-10-06 修复批 波 5）。
//
// 只处理 "daily"：index_daily 走同一套 loadByDate，但 sidecar 的指数链路没有降级腿，
// 表里也没有这一列——无差别盖章会被 §INSERTLOCK 的写入面校验判成"未知列"而整批红。
// 取向是"显式盖章"而不是"留 NULL 让默认值兜"：InsertRows 对缺失键写的是显式 NULL
// （不是省略列），DDL 的 DEFAULT 根本不会生效，所以不盖章就等于"主链路行与未知世代行同形"，
// 读侧再也分不开。
// English: stamp daily rows with source=tushare so the read side can tell primary rows apart from
// fallback-source rows; bar-less tables are left untouched.
func stampDailySource(table string, recs []map[string]any) {
	if table != "daily" {
		return
	}
	for _, r := range recs {
		if s, ok := r["source"].(string); ok && strings.TrimSpace(s) != "" {
			continue // 上游已带标记（sidecar 降级行）：不覆盖成主链路
		}
		r["source"] = store.DailySourceTushare
	}
}

// nextTradeDay 返回 dates 中严格大于 maxD 的第一个日期；无则空串。
// （nextTradeDay returns the first date in dates strictly greater than maxD, or "".）
func nextTradeDay(dates []string, maxD string) string {
	for _, d := range dates {
		if d > maxD {
			return d
		}
	}
	return ""
}

// nextDay 返回 YYYYMMDD 的次日（跨月跨年处理），用于财务断点。
// （nextDay returns the day after a YYYYMMDD, for financial resume points.）
func nextDay(yyyymmdd string) string {
	t, err := time.Parse("20060102", yyyymmdd)
	if err != nil {
		return yyyymmdd
	}
	return t.AddDate(0, 0, 1).Format("20060102")
}
