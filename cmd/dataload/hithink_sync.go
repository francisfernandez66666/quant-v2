// hithink_sync.go 同花顺（新）主源同步子命令（§HITHINK_DATA_SOURCE_PLAN Phase B0）。
//
// 用法:
//
//	dataload hithink-sync --kind daily-k-10d              # 夜间增量（最近 10 交易日）
//	dataload hithink-sync --kind daily-k --since 20230801 # 存量窗口导入（过滤 10 年全量 dump）
//
// 流程：取 S3 预签名链接（5 分钟有效）→ 落盘 parquet → 流式解析逐行回调 → 批量幂等 upsert ths_daily。
//
// §W7-D（2026-10-09）：日 K 导入收尾多一步 ths_daily 成交额量纲抽检（与 daily 同一把尺子），
// 该表的 amount 口径从此由读数担保而不是注释担保；判红不改判导入结果（详见 cmdHithinkSync 函数头）。
package main

import (
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// defaultHithinkTmpPath 返回 dump parquet 的默认落盘临时路径：必须用 os.TempDir() 跨平台解析，
// 不能写死 "/tmp/..."——那是 Linux（首尔时代）路径，Windows 上不存在，曾导致广州迁移后
// daily-k-10d dump 从未落盘成功（ths_daily 停摆至 0821 的根因，2026-09-16 修复并加回归锁）。
func defaultHithinkTmpPath() string {
	return filepath.Join(os.TempDir(), "hithink_dump.parquet")
}

// cmdHithinkSync 执行一次同花顺（新）日K同步。
//
// §W7-D（2026-10-09 波 7）ths_daily.amount 的口径声明与它的机器保证：
//   - 写侧：parquet 的 `turnover` 列**原样**写入 ths_daily.amount，一条换算都没有。
//     依据是同花顺 API 同名字段的既有口径（internal/data/hithink.go 的
//     `Turnover float64 // 成交额（元）`）；该 dump 列在本仓 schema 注释里曾同时写着
//     "换手率（%）"与"成交额/换手率"（internal/data/hithink_dump.go，本批已改），
//     两处注释互相矛盾时不能挑一个当事实，所以这条口径改由读数担保。
//   - 读数：日 K 导入收尾调 `checkThsAmountScale`（判定体与 daily 完全同一个：
//     均价 = amount/(vol×100) 落在 [1,500] 元带），现网另有一条独立腿
//     `dataload amount-check --table ths_daily`（verify 第 30 探针）。
//     读数判千元/超带/混源 ⇒ P1 日志 + 探针判红，由人决定要不要在写侧加换算；
//   - 为什么不给它配写侧归一：data.AmountScaledTables 是"上游单位已核实为千元"的换算白名单
//     （tushare 日线家族），ths_daily 没有这份核实记录；THS dump 从未在本仓留下抽样实录。
//     把一个猜测的 ×1000 写进库里，比"注释矛盾"更难回滚——历史行没有版本标记可辨。
//     两张集合为什么分开，见 internal/store/amount_scale_probe.go 的 AmountProbedTables 注释。
func cmdHithinkSync(db *store.DB, args []string) {
	fs := flag.NewFlagSet("hithink-sync", flag.ExitOnError)
	kind := fs.String("kind", string(data.HithinkDumpDailyK10d), "种类: daily-k-10d|daily-k|adjustment-factors|pools|anomaly")
	since := fs.String("since", "20230801", "只导入 trade_date >= since 的行（yyyyMMdd）")
	dateF := fs.String("date", "", "pools/anomaly 数据交易日 yyyyMMdd（缺省=今日）")
	// 2026-09-16 修复：原默认 "/tmp/..." 是 Linux（首尔时代）路径，Windows 上不存在
	// → daily-k-10d dump 自广州迁移起从未落盘成功（ths_daily 停摆至 0821 的根因）。
	tmpPath := fs.String("tmp", defaultHithinkTmpPath(), "parquet 落盘临时路径")
	batchSize := fs.Int("batch", 5000, "批量 upsert 行数")
	// §ADJ-HITHINK（§5.1.3/§5.1.4/§5.1.6）：全量回填、stage 重建与原始归档开关。
	full := fs.Bool("full", false, "daily-k：全量绕过 --since 写入 ths_daily_stage；adj-rebuild：全量 stage 重建（不 swap）")
	archiveRaw := fs.Bool("archive-raw", false, "将下载的原始 parquet 归档到 $DATA_DIR/raw/hithink/<kind>/<date>-<sha>.parquet")
	fromStage := fs.Bool("from-stage", false, "adj-rebuild：在 ths_daily_stage 上构建四张 *_stage 表（不 swap）")
	versionFlag := fs.String("version", "", "adj-rebuild/adj-swap：数据版本（缺省 adj-<日期>-<dump sha8>）")
	dataDir := fs.String("data-dir", defaultDataDirPath(), "数据目录（原始归档/manifest/演练记录根）")
	// §POOL-STAMP 两道守卫的提级/逃生开关（默认值与理由见 poolSyncOpts 注释）。
	allowShadow := fs.Bool("allow-shadow", false, "pools：影子日（与上一有数据日逐行签名相同）允许落库——仅在人工核实上游确有其事后使用")
	enforceStamp := fs.Bool("enforce-stamp", false, "pools：回包时间戳与请求日不符即判失败——data.timestamp 语义现网取证后才提级")
	// §FUYAO-SYNC（2026-12-25）：福耀批次 A/B/C/D 新 kind 的公共开关。注意顶层**不得**注册
	// `--codes`——`fin-indicators` 子 flagset 经 fs.Args() 重解析并占用 `--codes <文件>`，顶层若吞掉
	// 会让既有调用失效；新 kind 统一用 `--codes-file`。`--batch` 仍是 upsert 批大小，新批量开关叫
	// `--api-batch`（默认 true，false 走单票降级）。
	codesFile := fs.String("codes-file", "", "新 kind 的代码池文件（每行一个 thscode）；news-notice/auction-research 等使用")
	fromRuntime := fs.Bool("from-runtime", false, "news-notice：从运行态 accounts/*/carrier_params_runtime.json 取代码池（symbols/hot_pool/precalc 并集）")
	apiBatch := fs.Bool("api-batch", true, "fin-statements：优先使用 *-batch 接口（每批<=10只）；false 走单票降级")
	period := fs.String("period", "annual", "fin-statements：报告期口径 annual|quarterly")
	limit := fs.Int("limit", 0, "fin-statements：最多取最近 N 期（默认 20）")
	includeHour := fs.Bool("include-hour", false, "hot-rank：研究开关，额外抓小时榜（默认只抓日榜/飙升/历史）")
	rankTrend := fs.Bool("rank-trend", false, "hot-rank：研究开关，额外抓日榜 Top30 近 7 日排名走势写 ths_hot_rank_trend（默认关）")
	verifyMembers := fs.Bool("verify-members", false, "index-members：用个股反查（每批<=100）校验当日成分，失败/不一致整批丢弃该 tag 成分写入（默认关）")
	withDetail := fs.Bool("with-detail", false, "news-notice：额外抓个股分时/异动写 ths_stock_news_detail（可选研究明细，默认关省配额）")
	if err := fs.Parse(args); err != nil {
		log.Fatalf("参数解析失败: %v", err)
	}
	sinceExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "since" {
			sinceExplicit = true
		}
	})

	client, err := data.NewHithinkClient()
	if err != nil {
		log.Fatalf("同花顺（新）客户端初始化失败: %v（检查 /etc/quant.env 的 HITHINK_FINANCE_API_KEY）", err)
	}

	// §FUYAO-SYNC（2026-12-25）：新 kind 必须在默认 dump 路径之前显式分派（未识别 kind 仍落 dump）。
	switch *kind {
	case "ticker-meta":
		if err := cmdHithinkSyncTickerMeta(client, db, *dateF); err != nil {
			log.Fatalf("[hithink] %v", err)
		}
		return
	case "index-members":
		if err := cmdHithinkSyncIndexMembers(client, db, *dateF, *verifyMembers); err != nil {
			log.Fatalf("[hithink] %v", err)
		}
		return
	case "fin-statements":
		if err := cmdHithinkSyncFinStatements(client, db, fuyaoFinOpts{
			since: *since, codesFile: *codesFile, period: *period, limit: *limit, apiBatch: *apiBatch,
		}); err != nil {
			log.Fatalf("[hithink] %v", err)
		}
		return
	case "news-notice":
		if err := cmdHithinkSyncNewsNotice(client, db, fuyaoNewsOpts{
			since: *since, codesFile: *codesFile, fromRuntime: *fromRuntime, withDetail: *withDetail,
		}); err != nil {
			log.Fatalf("[hithink] %v", err)
		}
		return
	case "limit-stats":
		if err := cmdHithinkSyncLimitStats(client, db, fuyaoLimitOpts{
			dateF: *dateF, since: *since, sinceExplicit: sinceExplicit,
		}); err != nil {
			log.Fatalf("[hithink] %v", err)
		}
		return
	case "hot-rank":
		if err := cmdHithinkSyncHotRank(client, db, fuyaoHotOpts{
			dateF: *dateF, includeHour: *includeHour, rankTrend: *rankTrend,
		}); err != nil {
			log.Fatalf("[hithink] %v", err)
		}
		return
	case "auction-research":
		if err := cmdHithinkSyncAuctionResearch(client, db, fuyaoAuctionOpts{
			dateF: *dateF, codesFile: *codesFile,
		}); err != nil {
			log.Fatalf("[hithink] %v", err)
		}
		return
	case "fuyao-eod", "fuyao-premarket":
		if err := cmdHithinkSyncFuyaoCombined(client, db, *kind, fuyaoCombinedOpts{
			codesFile: *codesFile, fromRuntime: *fromRuntime, withDetail: *withDetail,
		}); err != nil {
			log.Fatalf("[hithink] %v", err)
		}
		return
	}

	// 按 --kind 分发到对应同步子命令（adj_factor / adj-rebuild / adj-swap / pools / anomaly / valuations / fin-indicators）。
	if *kind == "adj-rebuild" {
		if !*fromStage {
			log.Fatalf("[hithink] adj-rebuild 需要 --from-stage（只构建四张 *_stage 表，不 swap）")
		}
		if err := cmdHithinkSyncAdjRebuild(client, db, *tmpPath, *versionFlag, *dataDir, *archiveRaw, *batchSize); err != nil {
			log.Fatalf("[hithink] adj-rebuild 失败: %v", err)
		}
		return
	}
	if *kind == "adj-swap" {
		if err := cmdHithinkSyncAdjSwap(db, *versionFlag, *dataDir); err != nil {
			log.Fatalf("[hithink] adj-swap 失败: %v", err)
		}
		return
	}
	if *kind == string(data.HithinkDumpAdjFactors) {
		if err := cmdHithinkSyncAdjFactors(client, db, *tmpPath, *batchSize, adjSyncOpts{ArchiveRaw: *archiveRaw, DataDir: *dataDir}); err != nil {
			log.Fatalf("[hithink] adjustment-factors 同步失败: %v", err)
		}
		return
	}
	if *kind == "pools" {
		cmdHithinkSyncPools(client, db, *dateF, poolSyncOpts{allowShadow: *allowShadow, stampEnforce: *enforceStamp})
		return
	}
	if *kind == "anomaly" {
		cmdHithinkSyncAnomaly(client, db, *since)
		return
	}
	if *kind == "valuations" {
		// §M-8：降级错误在此转成非零退出（旧版失败批次只打日志，exit 0 骗过调度器）
		if err := cmdHithinkSyncValuations(client, db); err != nil {
			log.Fatalf("[hithink] %v", err)
		}
		return
	}
	if *kind == "fin-indicators" {
		if err := cmdHithinkSyncFinIndicators(client, db, fs.Args()); err != nil {
			log.Fatalf("[hithink] %v", err)
		}
		return
	}

	// §ADJ-HITHINK §5.1.3：daily-k --full 全量回填 ths_daily_stage（显式绕过 --since 默认截断）。
	if *kind == string(data.HithinkDumpDailyK10y) && *full {
		log.Printf("[hithink] 拉取 %s 全量 dump（--full 绕过 since）…", *kind)
		size, err := client.DownloadDumpFile(data.HithinkDumpKind(*kind), *tmpPath)
		if err != nil {
			log.Fatalf("dump 下载失败: %v", err)
		}
		log.Printf("[hithink] dump 已落盘 %s（%.1f MB）", *tmpPath, float64(size)/1048576)
		rep, err := syncDailyKFull(db, dailyKFullOpts{
			DumpPath: *tmpPath, DataDir: *dataDir, ArchiveRaw: *archiveRaw,
			BatchSize: *batchSize, MinDate: "20191201", MaxLagTradingDays: 1,
		})
		if err != nil {
			log.Fatalf("[hithink] daily-k 全量回填失败: %v", err)
		}
		b, _ := json.Marshal(rep)
		log.Printf("[hithink] daily-k 全量回填完成（ths_daily_stage）：%s", string(b))
		return
	}

	log.Printf("[hithink] 拉取 %s dump…", *kind)
	size, err := client.DownloadDumpFile(data.HithinkDumpKind(*kind), *tmpPath)
	if err != nil {
		log.Fatalf("dump 下载失败: %v", err)
	}
	log.Printf("[hithink] dump 已落盘 %s（%.1f MB）", *tmpPath, float64(size)/1048576)
	if *archiveRaw {
		sha, serr := fileSHA256(*tmpPath)
		if serr == nil {
			if p, aerr := archiveRawDump(*dataDir, string(*kind), *tmpPath, sha); aerr != nil {
				log.Fatalf("[hithink] 原始归档失败: %v", aerr)
			} else {
				log.Printf("[hithink] 原始 parquet 已归档 %s", p)
			}
		}
	}

	var batch []store.ThsDailyRow
	total := 0
	imported := 0
	if err := data.StreamDailyKParquet(*tmpPath, *since, func(row data.HithinkDailyKRow) error {
		total++
		batch = append(batch, hithinkRowToStore(row))
		if len(batch) >= *batchSize {
			n, uerr := db.UpsertThsDailyRows(batch)
			if uerr != nil {
				return fmt.Errorf("批量写入失败: %w", uerr)
			}
			imported += int(n)
			batch = batch[:0]
		}
		return nil
	}); err != nil {
		log.Fatalf("parquet 解析/导入失败: %v", err)
	}
	if len(batch) > 0 {
		n, uerr := db.UpsertThsDailyRows(batch)
		if uerr != nil {
			log.Fatalf("尾批写入失败: %v", uerr)
		}
		imported += int(n)
	}
	maxDate, _ := db.ThsDailyMaxDate("")
	count, _ := db.ThsDailyCount(*since)
	log.Printf("[hithink] 同步完成：解析 %d 行，入库影响 %d 行；ths_daily(since=%s) 共 %d 行，最新交易日 %s",
		total, imported, *since, count, maxDate)
	// §W7-D：导入成功后抽一次 ths_daily 的成交额量纲读数（只报不改判，理由见函数头与
	// checkThsAmountScale）。放在这里而不是每个 kind 分支：只有日 K 这条腿写 amount。
	checkThsAmountScale(db)

	// §WIRING-12 2026-11-17：夜间增量（daily-k-10d）跑完后，顺带把**事件类 ths 主源表**
	// 也刷新落库——三池（涨停/跌停/炸板）、复权因子、个股异动。
	if *kind == string(data.HithinkDumpDailyK10d) {
		log.Printf("[hithink] 夜增量后续刷事件表：pools/adjustment-factors/anomaly")
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[hithink] pools 同步异常(不影响 daily 结论): %v", r)
				}
			}()
			cmdHithinkSyncPools(client, db, *dateF, poolSyncOpts{allowShadow: *allowShadow, stampEnforce: *enforceStamp})
		}()
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[hithink] adjustment-factors 同步异常: %v", r)
				}
			}()
			if err := cmdHithinkSyncAdjFactors(client, db, *tmpPath, *batchSize, adjSyncOpts{ArchiveRaw: *archiveRaw, DataDir: *dataDir}); err != nil {
				log.Printf("[hithink] adjustment-factors 同步失败: %v", err)
			}
		}()
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[hithink] anomaly 同步异常: %v", r)
				}
			}()
			cmdHithinkSyncAnomaly(client, db, *since)
		}()
		log.Printf("[hithink] 事件表刷新收尾完成")
	}
}

// hithinkRowToStore 日 K dump 行 → ths_daily 行（唯一写侧形态；§W7-D 成交量÷100/成交额原样）。
func hithinkRowToStore(row data.HithinkDailyKRow) store.ThsDailyRow {
	return store.ThsDailyRow{
		TsCode: row.ThsCode, TradeDate: row.Date,
		Open: row.Open, High: row.High, Low: row.Low, Close: row.Close,
		Vol: row.Volume / 100, Amount: row.Turnover,
	}
}

// defaultDataDirPath 返回数据目录（QUANT_DATA_DIR 优先，否则 ~/.quant-trading-v2）。
func defaultDataDirPath() string {
	if v := strings.TrimSpace(os.Getenv("QUANT_DATA_DIR")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".quant-trading-v2"
	}
	return filepath.Join(home, ".quant-trading-v2")
}

// fileSHA256 计算文件 sha256（十六进制小写）。
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// copyFileAtomic 复制文件到目标路径（临时后缀后 rename，保证半文件不出现）。
func copyFileAtomic(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// archiveRawDump 把原始 dump 归档到 $DATA_DIR/raw/hithink/<kind>/<date>-<sha>.parquet（§5.1.6）。
// 返回归档路径；同 sha 文件已存在则直接复用。
func archiveRawDump(dataDir, kind, srcPath, sha string) (string, error) {
	if strings.TrimSpace(sha) == "" {
		var err error
		sha, err = fileSHA256(srcPath)
		if err != nil {
			return "", err
		}
	}
	day := cntime.DayCompactOf(cntime.Now())
	dst := filepath.Join(dataDir, "raw", "hithink", kind, fmt.Sprintf("%s-%s.parquet", day, sha))
	if _, err := os.Stat(dst); err == nil {
		return dst, nil
	}
	if err := copyFileAtomic(srcPath, dst); err != nil {
		return "", err
	}
	return dst, nil
}

// dailyKFullOpts daily-k --full 全量回填参数。
type dailyKFullOpts struct {
	DumpPath          string
	DataDir           string
	ArchiveRaw        bool
	BatchSize         int
	MinDate           string // 最低覆盖要求（<=）；空跳过（测试用）
	MaxLagTradingDays int    // 允许落后 daily 最新交易日的交易日数；<=0 用 1
}

// dailyKFullReport 全量回填报告（日志/manifest 留档）。
type dailyKFullReport struct {
	SHA256           string         `json:"sha256"`
	ArchivedPath     string         `json:"archived_path,omitempty"`
	Total            int            `json:"total"`
	Written          int            `json:"written"`
	Codes            int            `json:"codes"`
	MinDate          string         `json:"min_date"`
	MaxDate          string         `json:"max_date"`
	ByAdjusted       map[string]int `json:"adjusted_distribution"`
	Years            map[string]int `json:"years"`
	SkippedBad       int            `json:"skipped_bad"`
	NonUnadjusted    int            `json:"non_unadjusted"`
	PriceAnomalyRows int            `json:"price_anomaly_rows"`
	QuarantineCodes  []string       `json:"quarantine_codes"`
	OverlapFormal    int64          `json:"overlap_formal"`
	CloseDiffFormal  int64          `json:"close_diff_formal"`
	OverlapDaily     int64          `json:"overlap_daily"`
	CloseDiffDaily   int64          `json:"close_diff_daily"`
	DailyLatest      string         `json:"daily_latest"`
	DurationSeconds  float64        `json:"duration_seconds"`
}

// syncDailyKFull 全量回填 ths_daily_stage（§5.1.3）：只接受不复权行、价格域校验、隔离异常标的、
// 最低覆盖与最新交易日校验、与正式/旧 daily 重叠差异统计；不触碰正式 ths_daily（等原子切换）。
func syncDailyKFull(db *store.DB, opts dailyKFullOpts) (dailyKFullReport, error) {
	start := time.Now()
	rep := dailyKFullReport{ByAdjusted: map[string]int{}, Years: map[string]int{}}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 5000
	}
	if opts.MaxLagTradingDays <= 0 {
		opts.MaxLagTradingDays = 1
	}
	sha, err := fileSHA256(opts.DumpPath)
	if err != nil {
		return rep, err
	}
	rep.SHA256 = sha
	if opts.ArchiveRaw && opts.DataDir != "" {
		ap, aerr := archiveRawDump(opts.DataDir, string(data.HithinkDumpDailyK10y), opts.DumpPath, sha)
		if aerr != nil {
			return rep, aerr
		}
		rep.ArchivedPath = ap
	}
	if err := db.ResetThsDailyStage(); err != nil {
		return rep, err
	}
	quarantine := map[string]bool{}
	var batch []store.ThsDailyRow
	written := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		n, err := db.ReplaceThsDailyStageRows(batch)
		batch = batch[:0]
		written += int(n)
		return err
	}
	// 价格域校验：close/open/high/low>0 且 high>=max(open,close)-ε、low<=min(open,close)+ε。
	priceBad := func(r data.HithinkDailyKRow) bool {
		if r.Open <= 0 || r.High <= 0 || r.Low <= 0 || r.Close <= 0 {
			return true
		}
		const eps = 0.005
		if r.High < math.Max(r.Open, r.Close)-eps || r.Low > math.Min(r.Open, r.Close)+eps {
			return true
		}
		return false
	}
	st, err := data.StreamDailyKParquetWithStats(opts.DumpPath, "", func(row data.HithinkDailyKRow) error {
		if row.Adjusted != data.HithinkAdjModeNone {
			rep.NonUnadjusted++
			quarantine[row.ThsCode] = true
			return nil
		}
		if priceBad(row) {
			rep.PriceAnomalyRows++
			quarantine[row.ThsCode] = true
			return nil
		}
		batch = append(batch, hithinkRowToStore(row))
		if len(batch) >= opts.BatchSize {
			return flush()
		}
		return nil
	})
	if err != nil {
		return rep, err
	}
	if err := flush(); err != nil {
		return rep, err
	}
	rep.Total = st.Total
	rep.Written = written
	rep.Codes = st.Codes
	rep.MinDate, rep.MaxDate = st.MinDate, st.MaxDate
	for k, v := range st.ByAdjusted {
		rep.ByAdjusted[k] = v
	}
	for k, v := range st.Years {
		rep.Years[k] = v
	}
	rep.SkippedBad = st.SkippedBad
	if len(quarantine) > 0 {
		for c := range quarantine {
			rep.QuarantineCodes = append(rep.QuarantineCodes, c)
		}
		sort.Strings(rep.QuarantineCodes)
		// 移除被隔离标的的全部 stage 行，保证不把不完整/混复权标的当完整数据发布。
		if err := db.DeleteThsDailyStageCodes(rep.QuarantineCodes); err != nil {
			return rep, err
		}
	}
	if st.Total > 0 && float64(rep.PriceAnomalyRows)/float64(st.Total) > 0.005 {
		return rep, fmt.Errorf("daily-k 全量回填价格异常率 %.4f%% > 0.5%%（%d/%d）", 100*float64(rep.PriceAnomalyRows)/float64(st.Total), rep.PriceAnomalyRows, st.Total)
	}
	if len(rep.QuarantineCodes) > 0 {
		rep.Written = rep.Written // 实际 stage 行数以 Diff 报告为准
		return rep, fmt.Errorf("daily-k 全量回填存在隔离标的（non_unadjusted=%d price_anomaly=%d）：%s",
			rep.NonUnadjusted, rep.PriceAnomalyRows, strings.Join(rep.QuarantineCodes, ","))
	}
	if opts.MinDate != "" && (rep.MinDate == "" || rep.MinDate > opts.MinDate) {
		return rep, fmt.Errorf("daily-k 覆盖起点 %q 晚于要求 %q", rep.MinDate, opts.MinDate)
	}
	diff, derr := db.ThsDailyStageDiffReport()
	if derr != nil {
		return rep, derr
	}
	rep.OverlapFormal, rep.CloseDiffFormal = diff.OverlapFormal, diff.CloseDiffFormal
	rep.OverlapDaily, rep.CloseDiffDaily = diff.OverlapDaily, diff.CloseDiffDaily
	rep.DailyLatest = diff.DailyLatest
	if diff.DailyLatest != "" && rep.MaxDate < diff.DailyLatest {
		ds, terr := db.TradeDates(rep.MaxDate, diff.DailyLatest)
		if terr != nil {
			return rep, terr
		}
		lag := 0
		for _, d := range ds {
			if d > rep.MaxDate {
				lag++
			}
		}
		if lag > opts.MaxLagTradingDays {
			return rep, fmt.Errorf("daily-k 最新 %s 落后 daily %s 共 %d 个交易日（允许 %d）", rep.MaxDate, diff.DailyLatest, lag, opts.MaxLagTradingDays)
		}
	}
	rep.DurationSeconds = time.Since(start).Seconds()
	return rep, nil
}

// adjSyncOpts adjustment-factors 同步选项。
type adjSyncOpts struct {
	ArchiveRaw bool
	DataDir    string
}

// adjDailyDoc 解析后的标准化事件记录（按 (ts_code, ex_date) 合并）。
func parseAdjDump(path string) ([]store.ThsAdjEventRecord, int, error) {
	type rawEv struct {
		TsCode    string  `json:"ts_code"`
		ExDate    string  `json:"ex_date"`
		Dividend  float64 `json:"dividend"`
		Bonus     float64 `json:"bonus_ratio"`
		Allot     float64 `json:"allot_ratio"`
		AllotPric float64 `json:"allot_price"`
	}
	groups := map[string][]rawEv{}
	bad := 0
	err := data.StreamAdjFactorsParquet(path, func(ev data.HithinkAdjEvent) error {
		// bonus_ratio 允许为负：上游用负 per_share_bonus 表示历史缩股（合法公司行为）；
		// 覆盖期内的缩股仍由 store.AdjEventMultiplier 拒绝（fail-closed）。
		if strings.TrimSpace(ev.ThsCode) == "" || !validEventDate(ev.ExDate) ||
			!finiteNonNeg(ev.Dividend) || !finiteAny(ev.BonusRatio) ||
			!finiteNonNeg(ev.AllotRatio) || !finiteNonNeg(ev.AllotPrice) {
			bad++
			return nil
		}
		k := ev.ThsCode + "\x00" + ev.ExDate
		groups[k] = append(groups[k], rawEv{
			TsCode: ev.ThsCode, ExDate: ev.ExDate, Dividend: ev.Dividend,
			Bonus: ev.BonusRatio, Allot: ev.AllotRatio, AllotPric: ev.AllotPrice,
		})
		return nil
	})
	if err != nil {
		return nil, bad, err
	}
	if bad > 0 {
		return nil, bad, fmt.Errorf("adjustment-factors 含非法事件 %d 条", bad)
	}
	recs := make([]store.ThsAdjEventRecord, 0, len(groups))
	for _, raws := range groups {
		sort.Slice(raws, func(i, j int) bool {
			a, b := raws[i], raws[j]
			if a.ExDate != b.ExDate {
				return a.ExDate < b.ExDate
			}
			if a.Dividend != b.Dividend {
				return a.Dividend < b.Dividend
			}
			if a.Bonus != b.Bonus {
				return a.Bonus < b.Bonus
			}
			if a.Allot != b.Allot {
				return a.Allot < b.Allot
			}
			if a.AllotPric != b.AllotPric {
				return a.AllotPric < b.AllotPric
			}
			return a.TsCode < b.TsCode
		})
		var sumD, sumB, sumR, numA float64
		for _, r := range raws {
			sumD += r.Dividend
			sumB += r.Bonus
			sumR += r.Allot
			numA += r.AllotPric * r.Allot
		}
		price := 0.0
		if sumR > 0 {
			price = numA / sumR
		}
		payload, _ := json.Marshal(raws)
		h := sha256.Sum256(payload)
		first := raws[0]
		recs = append(recs, store.ThsAdjEventRecord{
			ThsAdjEvent: store.ThsAdjEvent{
				TsCode: first.TsCode, ExDate: first.ExDate,
				Dividend: sumD, BonusRatio: sumB, AllotRatio: sumR, AllotPrice: price,
			},
			RawRows:     len(raws),
			PayloadHash: fmt.Sprintf("%x", h),
			PayloadJSON: string(payload),
		})
	}
	sort.Slice(recs, func(i, j int) bool {
		if recs[i].TsCode != recs[j].TsCode {
			return recs[i].TsCode < recs[j].TsCode
		}
		return recs[i].ExDate < recs[j].ExDate
	})
	return recs, 0, nil
}

func validEventDate(d string) bool {
	if len(d) != 8 {
		return false
	}
	_, err := time.ParseInLocation("20060102", d, cntime.Loc)
	return err == nil
}

func finiteNonNeg(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

func finiteAny(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// eventsByCodeFromRecords 把事件记录转成 code → []ThsAdjEvent（已合并后，逐 code 升序）。
func eventsByCodeFromRecords(recs []store.ThsAdjEventRecord) map[string][]store.ThsAdjEvent {
	out := map[string][]store.ThsAdjEvent{}
	for _, r := range recs {
		out[r.TsCode] = append(out[r.TsCode], r.ThsAdjEvent)
	}
	for c := range out {
		evs := out[c]
		sort.Slice(evs, func(i, j int) bool { return evs[i].ExDate < evs[j].ExDate })
		out[c] = evs
	}
	return out
}

// writeAdjManifest 把归档/重建清单写入 $DATA_DIR/manifests/adj-<version>.json（§5.1.6）。
func writeAdjManifest(dataDir, version string, rep map[string]any) (string, error) {
	if strings.TrimSpace(dataDir) == "" {
		return "", nil
	}
	dir := filepath.Join(dataDir, "manifests")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	b, _ := json.MarshalIndent(rep, "", "  ")
	path := filepath.Join(dir, "adj-"+version+".json")
	if err := os.WriteFile(path, b, 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// cmdHithinkSyncAdjRebuild 全量 stage 重建（--from-stage；§5.1.4）：
// 解析全量 adjustment-factors（不按 since 截断）→ 合并事件 → 写 stage 事件表 →
// 在 ths_daily_stage 上重建因子/meta stage（不 swap）。
func cmdHithinkSyncAdjRebuild(client *data.HithinkClient, db *store.DB, tmpPath, version, dataDir string, archiveRaw bool, batchSize int) error {
	log.Printf("[hithink] 拉取 adjustment-factors 全量 dump（adj-rebuild）…")
	size, err := client.DownloadDumpFile(data.HithinkDumpAdjFactors, tmpPath)
	if err != nil {
		return fmt.Errorf("dump 下载失败: %w", err)
	}
	sha, err := fileSHA256(tmpPath)
	if err != nil {
		return err
	}
	if version == "" {
		version = fmt.Sprintf("adj-%s-%s", cntime.DayCompactOf(cntime.Now()), sha[:8])
	}
	manifest := map[string]any{
		"kind": "adjustment-factors", "sha256": sha, "size": size,
		"fetched_at": cntime.Now().Format("2006-01-02 15:04:05"),
		"method":     "hithink-adj-events-v1", "version": version,
	}
	if archiveRaw {
		p, aerr := archiveRawDump(dataDir, string(data.HithinkDumpAdjFactors), tmpPath, sha)
		if aerr != nil {
			return aerr
		}
		manifest["archived_path"] = p
	}
	recs, _, perr := parseAdjDump(tmpPath)
	if perr != nil {
		return perr
	}
	if err := db.ResetThsAdjEventsStage(); err != nil {
		return err
	}
	if _, err := db.ReplaceThsAdjEvents("ths_adj_events_stage", recs); err != nil {
		return err
	}
	manifest["code_commit"] = dataloadCodeCommit()
	manifest["build_version"] = dataloadBuildVersion()
	manifest["event_rows"] = len(recs)
	rep, err := db.RebuildThsAdjFactors(store.ThsAdjRebuildOpts{
		DataVersion: version, DumpSHA256: sha, BatchSize: batchSize, FromStage: true,
	})
	if err != nil {
		return err
	}
	manifest["rebuild"] = rep
	if mp, merr := writeAdjManifest(dataDir, version, manifest); merr == nil && mp != "" {
		log.Printf("[hithink] 重建清单已写 %s", mp)
	}
	log.Printf("[hithink] adj-rebuild 完成：version=%s events=%d codes=%d factor_rows=%d change_dates=%d bad=%d missing_prev=%d duration=%.2fs",
		version, len(recs), rep.Codes, rep.FactorRows, rep.ChangeDates, rep.BadEvents, rep.MissingPrevClose, rep.DurationSeconds)
	return nil
}

// cmdHithinkSyncAdjSwap 单事务原子切换四张 stage 表并 upsert data_versions。
func cmdHithinkSyncAdjSwap(db *store.DB, version, dataDir string) error {
	version = strings.TrimSpace(version)
	if version == "" {
		return fmt.Errorf("adj-swap 需要 --version（stage 构建时使用的数据版本）")
	}
	manifestJSON := "{}"
	if dataDir != "" {
		p := filepath.Join(dataDir, "manifests", "adj-"+version+".json")
		if b, err := os.ReadFile(p); err == nil {
			manifestJSON = string(b)
		}
	}
	if err := db.SwapThsAdjStages(version, manifestJSON); err != nil {
		return err
	}
	log.Printf("[hithink] adj-swap 完成：version=%s（ths_daily/ths_adj_events/ths_adj_factor/ths_adj_factor_meta 已原子切换）", version)
	return nil
}

// cmdHithinkSyncAdjFactors 夜间 adjustment-factors 增量同步（§5.1.5）：
// 全量获取事件 → 与库内事件 diff → changed codes 整只重算（新版本）/纯未来新增尾部追加
// （BumpAdjTail，不改 version/events_hash）。整轮失败返回 error（不半更新）。
func cmdHithinkSyncAdjFactors(client *data.HithinkClient, db *store.DB, tmpPath string, batchSize int, opts adjSyncOpts) error {
	log.Printf("[hithink] 拉取 adjustment-factors 全量 dump…")
	size, err := client.DownloadDumpFile(data.HithinkDumpAdjFactors, tmpPath)
	if err != nil {
		return fmt.Errorf("dump 下载失败: %w", err)
	}
	sha, err := fileSHA256(tmpPath)
	if err != nil {
		return err
	}
	if opts.ArchiveRaw {
		if _, aerr := archiveRawDump(opts.DataDir, string(data.HithinkDumpAdjFactors), tmpPath, sha); aerr != nil {
			return aerr
		}
	}
	log.Printf("[hithink] adjustment-factors dump 已落盘 %s（%.1f MB sha=%s）", tmpPath, float64(size)/1048576, sha[:12])
	return syncAdjIncremental(db, tmpPath, sha, batchSize, opts.DataDir)
}

// syncAdjIncremental 事件 diff + 局部重建 + 尾部追加（可脱离网络测试）。
func syncAdjIncremental(db *store.DB, dumpPath, sha string, batchSize int, dataDir string) error {
	recs, bad, err := parseAdjDump(dumpPath)
	if err != nil {
		return err
	}
	if bad > 0 {
		return fmt.Errorf("adjustment-factors 含非法事件 %d 条", bad)
	}
	existing, err := db.ListThsAdjEvents("ths_adj_events")
	if err != nil {
		return err
	}
	// 上游 adjustment-factors 全量 dump 偶发整只代码事件缺失（2026-12-28 实测 24 只活跃股
	// 全部历史事件消失，重建后与 pct_chg 交叉校验失败）。整只代码零事件不是合法的“删除全部
	// 公司行为”，一律保留库内现有事件并告警；单只代码内部的逐事件新增/修改/删除仍按原 diff 走。
	incomingCodes := make(map[string]bool, len(recs))
	for _, r := range recs {
		incomingCodes[r.TsCode] = true
	}
	omitted := map[string]bool{}
	for _, r := range existing {
		if !incomingCodes[r.TsCode] {
			omitted[r.TsCode] = true
			recs = append(recs, r)
		}
	}
	if len(omitted) > 0 {
		codes := make([]string, 0, len(omitted))
		for c := range omitted {
			codes = append(codes, c)
		}
		sort.Strings(codes)
		sort.Slice(recs, func(i, j int) bool {
			if recs[i].TsCode != recs[j].TsCode {
				return recs[i].TsCode < recs[j].TsCode
			}
			return recs[i].ExDate < recs[j].ExDate
		})
		log.Printf("[hithink] adjustment-factors dump 缺 %d 只代码的全部事件，保留库内现有事件（上游疑似漏发）: %s",
			len(codes), strings.Join(codes, ","))
	}
	finalized, err := db.ThsDailyLastDateByCode()
	if err != nil {
		return err
	}
	diff, err := store.DiffThsAdjEvents(existing, recs, finalized)
	if err != nil {
		return err
	}
	missing, err := db.ThsAdjCodesMissingMeta()
	if err != nil {
		return err
	}
	changedSet := map[string]bool{}
	for _, c := range diff.ChangedCodes {
		changedSet[c] = true
	}
	for _, c := range missing {
		changedSet[c] = true
	}
	var changed []string
	for c := range changedSet {
		changed = append(changed, c)
	}
	sort.Strings(changed)
	eventsByCode := eventsByCodeFromRecords(recs)
	// 事件表先更新为最新标准集合（权威 dump）。
	if _, err := db.ReplaceThsAdjEvents("ths_adj_events", recs); err != nil {
		return err
	}
	newVersion := ""
	if len(changed) > 0 {
		gh, herr := store.ThsAdjEventsHash(flattenAdjEvents(recs))
		if herr != nil {
			return herr
		}
		sum := sha256.Sum256([]byte(strings.Join(changed, ",") + "\x00" + gh))
		newVersion = fmt.Sprintf("adj-%s-%s", cntime.DayCompactOf(cntime.Now()), fmt.Sprintf("%x", sum)[:8])
		rep, rerr := db.RebuildThsAdjFactors(store.ThsAdjRebuildOpts{
			DataVersion: newVersion, DumpSHA256: sha, BatchSize: batchSize,
			Codes: changed, FromStage: false,
		})
		if rerr != nil {
			return fmt.Errorf("changed codes 重算失败: %w", rerr)
		}
		log.Printf("[hithink] adjustment-factors 历史重述：changed_codes=%d version=%s rows=%d change_dates=%d",
			len(changed), newVersion, rep.FactorRows, rep.ChangeDates)
	}
	tailRep, terr := db.AppendThsAdjTail(eventsByCode)
	if terr != nil {
		return fmt.Errorf("尾部追加失败: %w", terr)
	}
	log.Printf("[hithink] adjustment-factors 增量完成：events=%d changed=%d tail_codes=%d tail_rows=%d tail_seq=%d new_max=%s",
		len(recs), len(changed), tailRep.Codes, tailRep.Rows, tailRep.TailSeq, tailRep.NewMax)
	if dataDir != "" {
		_, _ = writeAdjManifest(dataDir, "incremental-"+cntime.DayCompactOf(cntime.Now()), map[string]any{
			"kind": "adjustment-factors-incremental", "sha256": sha,
			"events": len(recs), "changed_codes": changed, "diff_reasons": diff.Reasons,
			"tail": tailRep, "new_version": newVersion,
		})
	}
	return nil
}

func flattenAdjEvents(recs []store.ThsAdjEventRecord) []store.ThsAdjEvent {
	out := make([]store.ThsAdjEvent, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.ThsAdjEvent)
	}
	return out
}

// ── 盘口三池 + 连板天梯 + 异动（§P1 盘口升级）──

// poolSyncOpts 盘口同步的两道守卫开关（§POOL-STAMP，2026-10-12）。
//
// 两个默认值不是随手取的，各自对应一条现网取证强度：
//   - allowShadow=false：影子日（回包与上一有数据日逐行签名完全相同）**默认拦停**。
//     依据是 2026-10-12 实测的那 72 行——写进 20261012 的池子与 20261009 逐字节相同，
//     那一天的涨停池从未发生。这一型不需要新前提就能判。
//   - stampEnforce=false：回包时间戳与请求日不符**默认只记读数、不拦停**。
//     原因是池子回包里 data.timestamp 到底是"数据日"还是"请求时刻"尚未在现网取证
//     （internal/data/hithink_flow.go 把另一族端点的 Timestamp 当数据时刻用，只是旁证）。
//     把一个未取证的语义抬成拦停＝造一条永远判红的腿；先出读数，读数归因后再由 --enforce-stamp 提级。
type poolSyncOpts struct {
	allowShadow  bool // true＝影子日照常落库（人工确认为真数据后的逃生口）
	stampEnforce bool // true＝回包日期与请求日不符直接判失败（现网取证后才提级）
}

// defaultPoolSyncOpts 盘后同步链的缺省守卫组合：影子日拦停、时间戳只记读数。
func defaultPoolSyncOpts() poolSyncOpts { return poolSyncOpts{} }

// cmdHithinkSyncPools 盘后三池+连板天梯入库。
// dateFlag 为 yyyyMMdd；缺省=今日（API 缺省当日）。
func cmdHithinkSyncPools(client *data.HithinkClient, db *store.DB, dateFlag string, opts poolSyncOpts) {
	res, err := syncPoolsForDate(client, db, dateFlag, opts)
	if err != nil {
		log.Fatalf("盘口同步失败: %v", err)
	}
	tradeDate := dateFlag
	if tradeDate == "" {
		tradeDate = cntime.DayCompactOf(time.Now())
	}
	// 连板天梯为当日快照接口（无历史参数），仅在同步"今日"时追加。
	if tradeDate == cntime.DayCompactOf(time.Now()) {
		lad, lerr := client.LimitUpLadderEntries()
		if lerr != nil {
			log.Fatalf("连板天梯拉取失败: %v", lerr)
		}
		ladRows := make([]store.ThsLadderRow, 0, len(lad))
		for _, e := range lad {
			ladRows = append(ladRows, store.ThsLadderRow{TradeDate: e.TradeDate,
				BoardNum: e.BoardNum, TsCode: e.ThsCode, Name: e.Name,
				SealNextDay: e.SealNextDay, SignLevel: e.SignLevel})
		}
		n4, err := db.UpsertThsLadder(ladRows)
		if err != nil {
			log.Fatalf("天梯写入失败: %v", err)
		}
		log.Printf("[hithink] 连板天梯 %d 行", n4)
	}
	cnt, _ := db.LimitUpCountOnDate(tradeDate)
	// deleted/written 两个数都要打：只有 written 就分不清"池子缩了"与"根本没动"
	// （§POOL-SNAPSHOT：整日替换的两侧读数，同 PoolReplaceResult 的注释）。
	log.Printf("[hithink] 盘口同步完成(trade_date=%s)：涨停池 deleted=%d written=%d(当日家数 %d)",
		tradeDate, res.Deleted, res.Written, cnt)
}

// poolStampReadout 一次池子拉取的"日期同源"读数（三池各一行，字段名固定供门禁 grep 与现网归因）。
type poolStampReadout struct {
	Pool       string // limit_up|limit_down|break_pool
	Requested  string // 请求的交易日 yyyyMMdd
	PayloadMS  int64  // 上游 data.timestamp（毫秒；0＝未给出）
	PayloadDay string // 时间戳换成的北京日 yyyyMMdd（""＝无从判定）
	Match      string // yes|no|unknown（unknown＝时间戳缺失或越界，不许当成 yes）
	Rows       int    // 本次回包行数
}

// newPoolStampReadout 从池子回包构造读数。Match 的三态是判据本体：
// unknown 与 no 的含义相反——unknown 是"这条证据不存在"，no 是"这条证据说不是同一天"。
// 把 unknown 折进 no 会让上游一改响应形状就集体判红。
func newPoolStampReadout(pool, requested string, p data.HithinkPool) poolStampReadout {
	r := poolStampReadout{Pool: pool, Requested: requested, PayloadMS: p.TimestampMs,
		PayloadDay: data.PoolDayCompact(p.TimestampMs), Rows: len(p.Items)}
	switch {
	case r.PayloadDay == "":
		r.Match = "unknown"
	case r.PayloadDay == requested:
		r.Match = "yes"
	default:
		r.Match = "no"
	}
	return r
}

// String 一行的固定形状：键=值 空格分隔，现网日志与门禁都按这条抓。
func (r poolStampReadout) String() string {
	return fmt.Sprintf("pool=%s requested=%s payload_ms=%d payload_day=%s match=%s rows=%d",
		r.Pool, r.Requested, r.PayloadMS, dayOr(r.PayloadDay), r.Match, r.Rows)
}

// dayOr 空日期在读数里打成 "<none>"，不能让 `payload_day=` 后面空着——
// 空值会被 grep 成"这行没有这个键"，等于把读数藏起来。
func dayOr(s string) string {
	if s == "" {
		return "<none>"
	}
	return s
}

// limitUpRowsFromItems 把涨停池回包折成待落库行集——**构造口径的唯一定义处**：
// 同步链与只读探针 `pool-probe` 都走这里，否则探针验的行集与真要写的行集不同形，影子日判据
// 在探针里"通过"到了现网就不算数（§深验证审计：判据必须跑在交付同一条代码上）。
// English: the single item→row builder shared by the sync chain and the read-only pool probe.
func limitUpRowsFromItems(items []data.HithinkLimitUpItem, tradeDate string) []store.ThsLimitUpRow {
	rows := make([]store.ThsLimitUpRow, 0, len(items))
	for _, it := range items {
		rows = append(rows, store.ThsLimitUpRow{
			TradeDate: tradeDate, TsCode: it.ThsCode, Name: it.Name,
			IsST: it.IsST, IsNew: it.IsNew, Price: it.LastPrice,
			PctChg: it.PriceChangeRatioPct, FirstSealTime: it.LimitUpTime,
			ContinueCnt: it.ContinueDayCnt, ContinueText: it.ContinueDayText,
			LimitReason: deref(it.LimitUpReason), SealMoney: it.SealMoney,
			MaxSealMoney: it.MaxSealMoney,
		})
	}
	return rows
}

// syncPoolsForDate 三池（涨停/跌停/炸板）单日同步核心：拉取 + 日期同源校验 + 整日快照替换。
// 返回涨停池的替换读数（deleted/written），供调用方打总结。
// 错误一律上抛（供 §ENH-A ths-backfill 逐日循环容错续跑；pools 子命令外层转 Fatal）。
//
// §POOL-STAMP／§POOL-SNAPSHOT（2026-10-12）三处口径变化：
//  1. 落库从 INSERT OR REPLACE 的"只增不删"改成整日替换——旧写法让已出池的股票留在同一天，
//     涨停家数/最高连板/炸板率单向漂移，而第二次同步仍是 rc=0；
//  2. 空回包、缺 trade_date、跨多个交易日三种行集在 DELETE **之前**返回错误，库一个字节不动
//     （§降级链会兜死分支：失败不许伪装成"产物为空"）；
//  3. 每池打一行日期同源读数，涨停池另加影子日判据（与库内上一有数据日逐行签名比对）。
//
// English: per-date three-pool sync — stamp readout, phantom-day guard, whole-day snapshot replace.
func syncPoolsForDate(client *data.HithinkClient, db *store.DB, dateFlag string, opts poolSyncOpts) (store.PoolReplaceResult, error) {
	tradeDate := dateFlag
	if tradeDate == "" {
		tradeDate = cntime.DayCompactOf(time.Now())
	}
	var dateMs int64
	if t, err := time.ParseInLocation("20060102", tradeDate, cntime.Loc); err == nil {
		dateMs = t.UnixMilli()
	}

	up, err := client.LimitUpPoolStamped(dateMs)
	if err != nil {
		return store.PoolReplaceResult{}, fmt.Errorf("涨停池拉取失败(%s): %w", tradeDate, err)
	}
	ro := newPoolStampReadout("limit_up", tradeDate, up)
	log.Printf("[hithink] %s", ro.String())
	if ro.Match == "no" && opts.stampEnforce {
		return store.PoolReplaceResult{},
			fmt.Errorf("涨停池日期同源判红(%s)：回包时间戳落在 %s 而非请求日 ⇒ 上游给的不是这一天的数据（--enforce-stamp）",
				tradeDate, ro.PayloadDay)
	}
	luRows := limitUpRowsFromItems(up.Items, tradeDate)
	// 影子日判据只在"有上一日可比"时成立；库内此前无数据时 identical 恒 false＝无从判定，
	// 这条不是通过，但也没有别的证据可用——由下面的 payload_day 读数继续追。
	shadowOf, same, serr := db.LimitUpShadowOf(tradeDate, luRows)
	if serr != nil {
		return store.PoolReplaceResult{}, fmt.Errorf("涨停池影子日判据读取失败(%s): %w", tradeDate, serr)
	}
	if same {
		log.Printf("[hithink] pool=limit_up requested=%s shadow_of=%s shadow=same rows=%d ⇒ 幻影日（这一包与上一有数据日逐行签名完全相同）",
			tradeDate, shadowOf, len(luRows))
		if !opts.allowShadow {
			return store.PoolReplaceResult{},
				fmt.Errorf("涨停池幻影日拦停(%s)：整包与 %s 的已落库行集逐行签名相同，落库等于把没发生过的交易日写成真数据；"+
					"人工核实上游确有其事可加 --allow-shadow 强落（shadow_of=%s）", tradeDate, shadowOf, shadowOf)
		}
		log.Printf("[hithink] pool=limit_up --allow-shadow 生效：影子日照常落库(shadow_of=%s)", shadowOf)
	}
	res, err := db.ReplaceThsLimitUps(luRows)
	if err != nil {
		return res, fmt.Errorf("涨停池写入失败(%s): %w", tradeDate, err)
	}
	log.Printf("[hithink] pool=limit_up replaced trade_date=%s deleted=%d written=%d", res.TradeDate, res.Deleted, res.Written)
	if res.Deleted > res.Written {
		// 收缩读数只记不拦：整日替换的语义就是"这一天的池子以本次回包为准"，
		// 而"少了一半"既可能是上游留存截断（--force 重拉历史日会撞上），也可能是当日真有人出池。
		// 判红需要的是能把这两种成因分开的那一行 deleted/written，不是第二个阈值。
		log.Printf("[hithink][WARN] pool=limit_up 当日池子收缩 trade_date=%s deleted=%d written=%d"+
			" ⇒ 情绪链的家数/最高连板会跟着变小：重拉历史日请核对上游是否仍留全该日，人工同步今日属正常",
			res.TradeDate, res.Deleted, res.Written)
	}

	dn, err := client.LimitDownPoolStamped(dateMs)
	if err != nil {
		return res, fmt.Errorf("跌停池拉取失败(%s): %w", tradeDate, err)
	}
	log.Printf("[hithink] %s", newPoolStampReadout("limit_down", tradeDate, dn).String())
	dnMap := make(map[string]store.ThsPoolSimple, len(dn.Items))
	for _, it := range dn.Items {
		dnMap[it.ThsCode] = store.ThsPoolSimple{Name: it.Name, Price: it.LastPrice,
			PctChg: it.PriceChangeRatioPct, TurnoverRatioPct: it.TurnoverRatioPct}
	}
	// 两侧读数（deleted/written）由 helper 自己打：空回包那一支没有 deleted/written 可报，
	// 把日志留在调用方会让「跳过了」与「替换了」共用一行格式（旧形态，且只能靠 _ = res 消警告）。
	if _, err := replaceOrSkipSimplePool(db, "ths_limit_down_daily", "limit_down", tradeDate, dnMap); err != nil {
		return res, fmt.Errorf("跌停池写入失败(%s): %w", tradeDate, err)
	}

	bk, err := client.LimitBreakPoolStamped(dateMs)
	if err != nil {
		return res, fmt.Errorf("炸板池拉取失败(%s): %w", tradeDate, err)
	}
	log.Printf("[hithink] %s", newPoolStampReadout("break_pool", tradeDate, bk).String())
	bkMap := make(map[string]store.ThsPoolSimple, len(bk.Items))
	for _, it := range bk.Items {
		bkMap[it.ThsCode] = store.ThsPoolSimple{Name: it.Name, Price: it.LastPrice,
			PctChg: it.PriceChangeRatioPct, OpenTimes: it.OpenTimes,
			TurnoverRatioPct: it.TurnoverRatioPct, Turnover: it.Turnover}
	}
	if _, err := replaceOrSkipSimplePool(db, "ths_break_pool_daily", "break_pool", tradeDate, bkMap); err != nil {
		return res, fmt.Errorf("炸板池写入失败(%s): %w", tradeDate, err)
	}
	return res, nil
}

// replaceOrSkipSimplePool 跌停/炸板池的整日替换入口，空回包走"跳过替换 + WARN 读数"而不是报错。
//
// 两侧理由都要写下来：
//   - 不删：空回包既可能是"今天真的一只都没有"，也可能是上游这次没给（配额/降级/半截响应）。
//     拿后者把一整天的跌停或炸板删空，比留下旧数据更坏——§降级链会兜死分支的同族。
//   - 不判失败：跌停家数为 0、炸板家数为 0 在强/弱市里都是**合法形态**（不同于涨停池：
//     A 股不存在零涨停的交易日，涨停池的空回包仍由 ReplaceThsLimitUps 硬拦停）。
//     把合法形态报成失败会让夜间腿与保活天天踩红线，红线一多就被忽略——那才是真的风险。
//
// 留下的可见性：调用前的 pool=… rows=0 读数 + 这里一行 skipped_replace WARN，
// 两者都在日志里，人能看到"这一天我没敢删"。
// English: whole-day replace for limit-down/break pools; an empty payload skips the delete with a
// WARN instead of failing the sync (a zero-count day is legitimate for these two pools).
func replaceOrSkipSimplePool(db *store.DB, table, name, tradeDate string,
	rows map[string]store.ThsPoolSimple) (store.PoolReplaceResult, error) {
	if len(rows) == 0 {
		log.Printf("[hithink][WARN] pool=%s empty_payload=skipped_replace trade_date=%s "+
			"⇒ 未落库也未删除该日旧行：分不清「今日真为零」与「上游这次没给数据」，先保数据。"+
			"连续多日出现这行才需要人工复核（单日出现属正常）", name, tradeDate)
		return store.PoolReplaceResult{TradeDate: tradeDate}, nil
	}
	res, err := db.ReplaceThsSimplePool(table, tradeDate, rows)
	// 整日替换的两条读数只在成功时打印：失败时 deleted/written 是半截事务的中间量，
	// 打上会被当成"这一天只剩这些"（§备份件要回验的同族：失败产物不当验收面）。
	if err == nil {
		log.Printf("[hithink] pool=%s replaced trade_date=%s deleted=%d written=%d",
			name, res.TradeDate, res.Deleted, res.Written)
	}
	return res, err
}

// cmdHithinkSyncAnomaly 当日全市场异动原因入库（D1 归因辅证 + 消息推送数据源）。
func cmdHithinkSyncAnomaly(client *data.HithinkClient, db *store.DB, since string) {
	items, err := client.AnomalyList(nil)
	if err != nil {
		log.Fatalf("异动列表拉取失败: %v", err)
	}
	tradeDate := cntime.DayCompactOf(time.Now())
	// row 异动公告行：代码/名称/标签/正文 + 关键词。
	type row struct {
		code, name, tag, content string
		kw                       []string
	}
	rows := make([]row, 0, len(items))
	for _, it := range items {
		rows = append(rows, row{it.ThsCode, it.StockName, it.TagName, it.AnalysisContent, it.KeywordList})
	}
	n := 0
	batchSize := 500
	for start := 0; start < len(rows); start += batchSize {
		endIdx := min(start+batchSize, len(rows))
		batch := rows[start:endIdx]
		items2 := make([]struct {
			ThsCode         string
			Name            string
			TagName         string
			AnalysisContent string
			KeywordList     []string
		}, 0, len(batch))
		for _, r := range batch {
			items2 = append(items2, struct {
				ThsCode         string
				Name            string
				TagName         string
				AnalysisContent string
				KeywordList     []string
			}{r.code, r.name, r.tag, r.content, r.kw})
		}
		c, uerr := db.UpsertThsAnomalies(tradeDate, items2)
		if uerr != nil {
			log.Fatalf("异动写入失败: %v", uerr)
		}
		n += int(c)
	}
	log.Printf("[hithink] 异动原因同步完成：%d 条（trade_date=%s）", n, tradeDate)
}

// deref 字符串指针解引用（nil → 空串）。
func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// cmdHithinkSyncValuations 全市场估值快照批量入库（§E）。
// 从 ths_daily 取全部标的，100 只/批分页调 API；trade_date=今日。
// §M-8/N-6（2026-09-22 PM 批）：批次失败不再"跳过仍报完成"——计失败数，>0 时返回
// 降级错误由调用方非零退出（旧实现全批挂掉也只打"同步完成 0 只"且 exit 0）。
// English: §M-8/N-6 — batch failures are counted; any failure returns a degraded error so the
// process exits non-zero instead of the old "sync complete" + exit 0.
func cmdHithinkSyncValuations(client *data.HithinkClient, db *store.DB) error {
	codes, cerr := db.ThsAllCodes()
	if cerr != nil {
		log.Fatalf("读标的清单失败: %v", cerr)
	}
	tradeDate := cntime.DayCompactOf(time.Now())
	total := 0
	failed := 0
	batches := 0
	batchSize := 100
	for i := 0; i < len(codes); i += batchSize {
		end := i + batchSize
		if end > len(codes) {
			end = len(codes)
		}
		batches++
		items, err := client.ValuationsSnapshot(codes[i:end])
		if err != nil {
			failed++
			log.Printf("[hithink] 估值批次 %d-%d 失败(跳过): %v", i, end, err)
			continue
		}
		var rows []store.ThsValuationRow
		for _, it := range items {
			rows = append(rows, store.ThsValuationRow{
				TradeDate: tradeDate, TsCode: it.ThsCode,
				PeTtm: it.PeTtm, PeMrq: it.PeMrq, PbMrq: it.PbMrq,
				PsTtm: it.PsTtm, PcfTtm: it.PcfTtm,
			})
		}
		if _, uerr := db.UpsertThsValuations(rows); uerr != nil {
			failed++
			log.Printf("[hithink] 估值写入失败(跳过): %v", uerr)
			continue
		}
		total += len(rows)
	}
	if failed > 0 {
		return fmt.Errorf("估值快照同步降级：%d/%d 批失败，仅 %d 只入库（trade_date=%s，当日估值不完整）",
			failed, batches, total, tradeDate)
	}
	log.Printf("[hithink] 估值快照同步完成：%d 只（trade_date=%s）", total, tradeDate)
	return nil
}

// cmdHithinkSyncFinIndicators 财务指标同步：对 --codes 指定池内标的逐个拉取
// 最近年报+最新季报的指标入库。codesFile 每行一个 ts_code。
// §M-8/N-6（2026-09-22 PM 批）：旧实现拉取失败 `continue` 零留痕、写入失败
// `uerr == nil` 直接丢弃计数分支，末了照打"同步完成 N 条"且 exit 0——断供当晚
// 与满盘成功在退出码/文案上完全同形。现按拉取/写入两类分别计数并全部透出，
// 任一 >0 即降级返回错误（非零退出）。
// English: §M-8/N-6 — fetch and write failures are each counted and surfaced; any failure makes
// this return a degraded error (non-zero exit) instead of the old unconditional "complete" + exit 0.
func cmdHithinkSyncFinIndicators(client *data.HithinkClient, db *store.DB, args []string) error {
	fs := flag.NewFlagSet("fin-indicators", flag.ExitOnError)
	codesFile := fs.String("codes", "", "标的清单文件（每行一个 thscode，如 600519.SH）")
	year := fs.Int("year", cntime.Now().Year(), "报告期年份")
	reports := fs.String("reports", "1,4", "要拉取的报告期序号（逗号分隔：1一季报/2中报/3三季报/4年报）")
	if err := fs.Parse(args); err != nil {
		log.Fatalf("参数解析失败: %v", err)
	}
	if *codesFile == "" {
		log.Fatal("--codes 必填（每行一个 thscode）")
	}
	content, err := os.ReadFile(*codesFile)
	if err != nil {
		log.Fatalf("读取标的文件失败: %v", err)
	}
	var codes []string
	for _, ln := range strings.Split(string(content), "\n") {
		c := strings.TrimSpace(ln)
		if c != "" && !strings.HasPrefix(c, "#") {
			codes = append(codes, c)
		}
	}
	var repNums []string
	for _, r := range strings.Split(*reports, ",") {
		repNums = append(repNums, strings.TrimSpace(r))
	}
	// 逐标的逐报告期拉取财务指标并组装入库；失败不再静默——分类计数后统一透出。
	total := 0
	fetchErrs := 0
	writeErrs := 0
	var firstFetchErr string
	for _, code := range codes {
		for _, rn := range repNums {
			report := fmt.Sprintf("%d-%s", *year, rn)
			fi, err := client.FinancialIndicators(code, report)
			if err != nil {
				fetchErrs++
				if firstFetchErr == "" {
					firstFetchErr = fmt.Sprintf("%s %s: %v", code, report, err)
				}
				continue // 无数据/未披露与真实故障在此无法区分，一律计入失败数
			}
			var rows []store.ThsFinIndicatorRow
			for _, ab := range fi.Abilities {
				for _, ind := range ab.Indicators {
					rows = append(rows, store.ThsFinIndicatorRow{
						TsCode: code, Report: report,
						Ability: ab.Ability, IndexID: ind.IndexID, Value: ind.Value,
					})
				}
			}
			if _, uerr := db.UpsertThsFinIndicators(rows); uerr != nil {
				writeErrs++
				log.Printf("[hithink] 财务指标写入失败 %s %s: %v", code, report, uerr)
				continue
			}
			total += len(rows)
		}
	}
	if fetchErrs+writeErrs > 0 {
		return fmt.Errorf("财务指标同步降级：入库 %d 条（%d 只 × %d 报告期），拉取失败 %d 次（首例：%s）、写入失败 %d 次——财务数据可能不完整",
			total, len(codes), len(repNums), fetchErrs, firstFetchErr, writeErrs)
	}
	log.Printf("[hithink] 财务指标同步完成：%d 条（%d 只 × %d 报告期）", total, len(codes), len(repNums))
	return nil
}

// dataloadCodeCommit 读取编译期 VCS 修订号（无则 unknown），供归档 manifest 留档。
func dataloadCodeCommit() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" && s.Value != "" {
				return s.Value
			}
		}
	}
	return "unknown"
}

// dataloadBuildVersion 读取模块主版本（无则 dev）。
func dataloadBuildVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}
