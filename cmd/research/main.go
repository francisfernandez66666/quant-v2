// 多因子研究工具（B3/B5）：对一批股票计算 7 大类因子并输出 IC/IR/分层验证报告；
// B5 提供 optimize（权重优化产出候选）/ list（候选列表）/ approve（审批应用）；
// scan-depth 实时扫描研究池盘口，识别托单/压单并产出候选。
// 用法：research [flags] factor|optimize|scan-depth|discover-factors|discover-patterns|sector-rebuild|risk-daily-backfill|list|approve|event-layers|prune-stale-checkpoints|tcalib|nshape-exec
// tcalib 是 §T-COST-CALIB B2 的只读阈值标定子命令（见 tcalib.go 文件头）。
//
//	flags：--db（默认 ~/.quant-trading-v2/trading.db）、--start（YYYYMMDD，默认 20200101）、
//	--end（YYYYMMDD，默认今天）、--h（前瞻天数，默认 5）、--quantiles（默认 5）、
//	--min-stocks（每日最小样本，默认 10）、--codes <文件>（研究池：每行一个 ts_code）、
//	--out（输出目录，默认 ./research_out）。
//
// 输出：report.json（全部因子验证数据）+ report.html（自包含可视化）。
// （research factor runs factor validation over a research pool; optimize/list/approve
// implement the B5 auto-research loop (weights optimization → guarded candidate → approval).）
package main

import (
	"flag"
	"log"
	"os"
	"path/filepath"
	"quant-trading-v2/internal/cntime"

	"quant-trading-v2/internal/factor"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

// defaultDB 默认研究 SQLite 库路径（~/.quant-trading-v2/trading.db）。
// （defaultDB is the default research SQLite DB path.）
var defaultDB = filepath.Join(os.Getenv("HOME"), ".quant-trading-v2", "trading.db")

// buildCommit 构建期注入的 git 指纹（-ldflags "-X main.buildCommit=..."）。
var buildCommit = "unknown"

// main 入口：解析全局 flags（--db/--start/--end 等）后按子命令分发；
// run-task 是任务队列的唯一执行入口（由 researchd worker 拉起）。
func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	if buildCommit != "" && buildCommit != "unknown" {
		_ = os.Setenv("QUANT_BUILD_COMMIT", buildCommit)
	}
	dbPath := flag.String("db", defaultDB, "研究 SQLite 库路径")
	start := flag.String("start", "20200101", "起始日期 YYYYMMDD")
	end := flag.String("end", cntime.Now().Format("20060102"), "结束日期 YYYYMMDD")
	horizon := flag.Int("h", 5, "前瞻收益天数")
	quantiles := flag.Int("quantiles", 5, "分层数")
	minStocks := flag.Int("min-stocks", 10, "每日最小样本数")
	codesFile := flag.String("codes", "", "研究池文件（每行一个 ts_code，# 注释）")
	outDir := flag.String("out", "./research_out", "输出目录")
	flag.Parse()

	args := flag.Args()
	if len(args) < 1 {
		log.Fatalf("用法: research [flags] factor|optimize|scan-depth|discover-factors|discover-patterns|sector-rebuild|paper-research|backtest|backtest-strategy|run-task|list|approve|shadow-seed|approve-shadow|shadow-whitelist|cluster-failures|emotion-phases|risk-daily-backfill|lifecycle-eval|lifecycle|event-layers|prune-stale-checkpoints|tcalib|nshape-calib|nshape-exec|rerun-compare|auto-adjudicate|llm-governance|adj-audit-report|fuyao-shadow|vwap-fill-study|coverage")
	}
	cmd := args[0]
	// §NSHAPE-EVENT-QUANT P1：nshape-calib 必须只读打开（在共享库 Open 之前分派），
	// 否则 store.Open 的建表/迁移会写生产库。English: read-only path dispatched before store.Open.
	if cmd == "nshape-calib" {
		if _, err := runNShapeCalib(args[1:]); err != nil {
			log.Fatalf("nshape-calib 失败: %v", err)
		}
		return
	}

	// §NSHAPE-EVENT-QUANT P2-②/P2-③（2026-12-24）：nshape-exec 为只读研究命令（执行质量/拥挤度），
	// 同样必须在 store.Open 之前分派，绝不触发建表/迁移/写库。
	// English: read-only nshape-exec (exec-quality/crowding) dispatched before store.Open.
	if cmd == "nshape-exec" {
		path, err := runNShapeExec(args[1:])
		if err != nil {
			log.Fatalf("nshape-exec 失败: %v", err)
		}
		log.Printf("[nshape-exec] 产物: %s（applied=false）", path)
		return
	}

	// §ADJ-OPS（2026-12-26）：adj-audit-report 是复权质量只读看板 CLI，
	// 必须在 store.Open 之前分派并以 mode=ro&query_only 打开，绝不触发建表/迁移。
	if cmd == "adj-audit-report" {
		if err := cmdAdjAuditReport(*dbPath, args[1:]); err != nil {
			log.Fatalf("adj-audit-report 失败: %v", err)
		}
		return
	}

	// §RERUN-COMPARE（2026-12-26）：rerun-compare 是纯只读对比报表子命令，
	// 在 store.Open 之前分派；--db 只用 mode=ro 做只读校验，绝不触发建表/迁移。
	if cmd == "rerun-compare" {
		if err := cmdRerunCompare(*dbPath, args[1:]); err != nil {
			log.Fatalf("rerun-compare 失败: %v", err)
		}
		return
	}

	// §FUYAO-SHADOW（2026-12-26）：fuyao-shadow 是 16 个福耀新因子的每日只读观察子命令，
	// 必须在 store.Open 之前分派并以 mode=ro&query_only 打开，绝不写库/写载体参数；产物 applied=false。
	if cmd == "fuyao-shadow" {
		if err := cmdFuyaoShadow(*dbPath, args[1:]); err != nil {
			log.Fatalf("fuyao-shadow 失败: %v", err)
		}
		return
	}

	// §FUYAO-STAGE3（§436）：shadow-whitelist 是维护窗口配置写入口（停 quant 后运行），
	// 在 store.Open 之前分派，绝不触发研究库建表/迁移。
	// §VWAP-FILL-OFFLINE-STUDY（2026-12-31）：只读离线研究命令，
	// 必须在 store.Open 之前分派并以 mode=ro&query_only(1) 打开，applied=false。
	if cmd == "vwap-fill-study" {
		if err := cmdVwapFillStudy(*dbPath, args[1:]); err != nil {
			log.Fatalf("vwap-fill-study 失败: %v", err)
		}
		return
	}

	if cmd == "shadow-whitelist" {
		if err := cmdShadowWhitelist(filepath.Dir(*dbPath), args[1:]); err != nil {
			log.Fatalf("shadow-whitelist 失败: %v", err)
		}
		return
	}

	db, err := store.Open(*dbPath)
	if err != nil {
		log.Fatalf("打开研究库失败: %v", err)
	}
	defer db.Close()

	// §ADJ-DYN-BASIS：Open 后刷新当前完整动态口径（失败只留痕，需要口径的命令会按 fail-closed 拒绝）。
	if rerr := research.RefreshAdjBasis(db); rerr != nil {
		log.Printf("[research] §ADJ-FAIL 动态复权口径解析失败（口径相关子命令将 fail-closed）: %v", rerr)
	}

	// §数据源路由装配（§ADJ P0-A 三轮补强）：因子装配（internal/research.assemble）读
	// HfqBars/RawBars，必须与引擎打分同一套复权体系。空串 = 走缺省 config.json 路径，
	// 装配语义只由 store.ConfigureSource* 一处实现（各 main 不再自己 set 包级变量）。
	if err := store.ConfigureSourceFromFile(""); err != nil {
		log.Printf("[research] 数据源路由按默认装配（旧表 baostock），继续运行: %v", err)
	}
	// §514：研究 CLI 固定 research 角色（scope=research 时激活盒源）。
	store.ConfigureKlineRole("research")

	// 子命令分发：研究流水线各阶段共用同一个研究库连接（上面已 Open/defer Close），
	// 参数在此按命令需要二次解析——多数分支把 args[1:] 交给子命令自解析 flag。
	switch cmd {
	case "factor":
		runFactor(db, *start, *end, *horizon, *quantiles, *minStocks, *codesFile, *outDir)
	case "optimize":
		cmdOptimize(db, args[1:])
	case "scan-depth":
		cmdScanDepth(db, args[1:])
	case "discover-factors":
		cmdDiscoverFactors(db, filepath.Dir(*dbPath), args[1:])
	case "discover-patterns":
		cmdDiscoverPatterns(db, args[1:])
	case "sector-rebuild":
		cmdSectorRebuild(db, *start, *end)
	case "paper-research":
		// 模拟盘研究：读取盘后落库的模拟盘成交/净值，生成信号质量报告并落库（夜间 scheduler 调用）
		// English: paper research — reads the post-close paper fills/snapshots, produces a signal-quality
		// report and persists it (invoked by the nightly scheduler).
		cmdPaperResearch(db, args[1:])
	case "backtest":
		cmdBacktestCandidate(db, args[1:])
	case "backtest-strategy":
		// 战法/规则历史回放（二期并入，原独立二进制 bt_strategy）。
		cmdBacktestStrategy(db, *dbPath, args[1:])
	case "coverage":
		// 因子覆盖诊断（只读）：把“无 IC 行”三档成因当场分家（2026-11-29 Amihud20 现场）。
		cmdFactorCoverage(db, *start, *end, args[1:])
	case "strategy-survey":
		// 复权口径修复后的全战法基线排摸：内置四形态 + 战法库全部条目（含停用）统一回放 +
		// 成分因子健康度 + verdict 结论，产出 strategy_survey.json（见 survey.go 文件头）。
		cmdStrategySurvey(db, *dbPath, args[1:])
	case "run-task":
		// 队列任务分发器（子系统统一改造一期）：worker 以 run-task --task-id N 拉起。
		// English: queue-task dispatcher (phase 1) — the worker spawns `run-task --task-id N`.
		cmdRunTask(db, *dbPath, args[1:])
	case "cluster-failures":
		// §Phase2 失败战法聚类：按失败原因聚类扫参结果并输出统计与明细。
		// English: Phase-2 failed-strategy clustering over sweep optimization results.
		cmdClusterFailures(db, args[1:])
	case "emotion-phases":
		// §Phase3 情绪相位标定：输出区间内每日情绪阶段与相位分布（分参回测依据）。
		// English: Phase-3 sentiment-phase labeling — prints the per-day phase and phase distribution.
		cmdEmotionPhases(db, *start, *end, args[1:])
	case "risk-daily-backfill":
		// §停摆期历史回放：从 ths 池+日线广度重建 market_risk_daily（引擎权威行默认跳过）。
		// English: rebuild market_risk_daily for an outage window from ths pools + daily breadth.
		cmdRiskDailyBackfill(db, *start, *end, args[1:])
	case "list":
		cmdList(db, args[1:])
	case "approve":
		dataDir := filepath.Dir(*dbPath)
		cmdApprove(db, args[1:], dataDir)
	case "shadow-seed":
		// §FUYAO-STAGE3（§436）：为已批 band 因子幂等补齐条目级 shadow 候选（不编造回测证据）。
		if err := cmdShadowSeed(db, args[1:]); err != nil {
			log.Fatalf("shadow-seed 失败: %v", err)
		}
	case "approve-shadow":
		// §FUYAO-STAGE3（§436）：经统一审批服务 DecideCandidate 显式 manual+shadow 落盘，不自动转 live。
		if err := cmdApproveShadow(db, filepath.Dir(*dbPath), args[1:]); err != nil {
			log.Fatalf("approve-shadow 失败: %v", err)
		}
	case "lifecycle-eval":
		// §WS-H 维7 灰度晋升评估（CLI 触发，夜间调度器可配置周期执行）
		dataDir := filepath.Dir(*dbPath)
		cmdLifecycleEval(db, dataDir, args[1:])
	case "lifecycle":
		// §GAP-P1 20260915 完整生命周期：衰退自动降级 + 灰度晋升评估（夜间链 run-task 分发同源）
		dataDir := filepath.Dir(*dbPath)
		cmdLifecycle(db, dataDir, args[1:])
	case "scheduler-health":
		// §SCHED-HEALTH（2026-12-07）调度健康探针：只读，回答"discover 最近一次真的跑成是什么时候"。
		// English: read-only scheduler-health probe (§8).
		dataDir := filepath.Dir(*dbPath)
		cmdSchedulerHealth(db, dataDir, args[1:])
	case "sizing-evo":
		// §SIZING-EVO 动态仓位进化：周度 L1 快筛 / 夜间 L2 灰度+降级。
		// 与 research 生命周期**完全独立**（自己的状态库/影子库，零共享战法库）。
		// English: sizing evolution — weekly L1 screening / nightly L2 + demotion (independent loop).
		cmdSizingEvo(db, *dbPath, args[1:])
	case "event-layers":
		// §ENH-4 事件因子（news_score@stock/@sector）IC/分层/单调性检验，产出 event_factor_report.json。
		// English: event-factor validation (batch D of ENHANCEMENT_PLAN_20260919).
		cmdEventLayers(db, *dbPath, *start, *end, *quantiles, *minStocks, *codesFile, args[1:])
	case "prune-stale-checkpoints":
		// §ADJ-BASIS 清理改前旧口径断点（缺省 dry-run 只报统计，--apply 才删；见子命令文件头运维口径）。
		// English: prune pre-basis research checkpoints (dry-run by default, --apply to delete).
		cmdPruneStaleCheckpoints(db, args[1:])
	case "tcalib":
		// §T-COST-CALIB B2 离线阈值标定：只读分钟线，产出建议阈值（不写配置，签字后才落）。
		// English: B2 offline threshold calibration — read-only, produces suggestions only.
		cmdTCalib(db, args[1:])
	case "nshape-calib":
		// 不可达（已在 Open 前分派）；保留以防未来重构漏掉只读约束。
		if _, err := runNShapeCalib(args[1:]); err != nil {
			log.Fatalf("nshape-calib 失败: %v", err)
		}
	case "nshape-exec":
		// 不可达（已在 Open 前分派）；保留占位防未来重构漏掉只读约束。
		if _, err := runNShapeExec(args[1:]); err != nil {
			log.Fatalf("nshape-exec 失败: %v", err)
		}
	case "rerun-compare":
		// 不可达（已在 Open 前分派）；保留占位防未来重构漏掉只读约束。
		if err := cmdRerunCompare(*dbPath, args[1:]); err != nil {
			log.Fatalf("rerun-compare 失败: %v", err)
		}
	case "adj-audit-report":
		// 不可达（已在 Open 前分派）；保留占位防未来重构漏掉只读约束。
		if err := cmdAdjAuditReport(*dbPath, args[1:]); err != nil {
			log.Fatalf("adj-audit-report 失败: %v", err)
		}
	case "fuyao-shadow":
		// 不可达（已在 Open 前分派）；保留占位防未来重构漏掉只读约束。
		if err := cmdFuyaoShadow(*dbPath, args[1:]); err != nil {
			log.Fatalf("fuyao-shadow 失败: %v", err)
		}
	case "llm-governance":
		// §TQ-LLM-GOV（2026-12-30）：离线研究用 LLM 泄漏治理评估（不接生产新闻/D1 链）。
		if err := cmdResearchLLMGov(db, args[1:]); err != nil {
			log.Fatalf("llm-governance 失败: %v", err)
		}
	case "portfolio-risk":
		// §TQ-RISKMODEL（2026-12-30）：owner 手动账号级组合风险只读日报（不接下单链）。
		if err := cmdPortfolioRisk(db, filepath.Dir(*dbPath), args[1:]); err != nil {
			log.Fatalf("portfolio-risk 失败: %v", err)
		}
	case "auto-adjudicate":
		// §AUTO-ADJUDICATE（2026-12-26）：全量重跑后的自动审批命令；Open 后再 RefreshAdjBasis/审计校验。
		cmdAutoAdjudicate(db, args[1:])
	default:
		log.Fatalf("未知子命令: %s", cmd)
	}
}

// cmdSectorRebuild 重建板块历史（E5）：按行业聚合每日涨停家数/平均涨跌幅/领涨股，
// 写入 sector_history 表，供形态战法回测与因子环境分组。
// 用法：research [--db ...] [--start ...] [--end ...] sector-rebuild
// English: rebuilds sector history (E5) — aggregates per-industry limit-up counts, mean change and
// top gainers into sector_history, used by pattern backtests and factor environment grouping.
func cmdSectorRebuild(db *store.DB, start, end string) {
	log.Printf("重建板块历史 %s ~ %s …", start, end)
	n, err := db.RebuildSectorHistory(start, end)
	if err != nil {
		log.Fatalf("重建板块历史失败: %v", err)
	}
	log.Printf("板块历史重建完成：写入 %d 行", n)
	// 打印行业覆盖概览（按最新交易日的涨停家数排序）
	dates, err := db.TradeDates(start, end)
	if err != nil || len(dates) == 0 {
		return
	}
	last := dates[len(dates)-1]
	lus, err := db.SectorLimitUpCounts(last)
	if err != nil {
		return
	}
	inds, err := db.SectorHistory("", last, last)
	if err != nil {
		return
	}
	log.Printf("%s 板块概览：%d 个行业", last, len(inds))
	for _, sd := range inds {
		log.Printf("  %-8s 涨停=%-3d 成员=%-3d 涨幅=%+.2f%% 领涨=%v",
			sd.Industry, sd.LimitupCnt, sd.MemberCount, sd.ChangePct, sd.TopStocks)
	}
	_ = lus
}

// runFactor 执行因子验证主流程：装配研究池面板 → 对全部已注册因子逐个体算
// IC/IR/分层单调性报告 → 输出 report.json + report.html。
// （runFactor validates every registered factor over the research pool and writes reports.）
func runFactor(db *store.DB, start, end string, horizon, quantiles, minStocks int, codesFile, outDir string) {
	codes, err := db.StockCodes()
	if codesFile != "" {
		codes, err = readCodesFile(codesFile)
	}
	if err != nil {
		log.Fatalf("读取研究池失败: %v", err)
	}
	if len(codes) == 0 {
		log.Fatalf("研究池为空（库中无股票或 --codes 文件为空）")
	}

	defs := factor.All()
	log.Printf("装配 %d 只股票（%s ~ %s）…", len(codes), start, end)
	panels, err := research.BuildPanels(db, codes, start, end, defs)
	if err != nil {
		log.Fatalf("装配面板失败: %v", err)
	}
	log.Printf("有效面板 %d 只（无行情股票已跳过）", len(panels))
	if len(panels) == 0 {
		log.Fatalf("无有效面板，检查 --db/--start/--end 或先跑 dataload")
	}

	var reports []*research.FactorReport
	for _, d := range defs {
		r := research.Summarize(panels, d, start, end, horizon, quantiles, minStocks)
		reports = append(reports, r)
		log.Printf("[%s] %s IC=%.4f IR=%.3f 有效日=%d 单调=%v",
			d.Cat.CategoryName(), d.Name, r.ICMean, r.IR, len(r.IC), r.Monotonic)
	}

	if err := os.MkdirAll(outDir, 0o755); err != nil {
		log.Fatalf("创建输出目录失败: %v", err)
	}
	if err := writeReports(outDir, reports); err != nil {
		log.Fatalf("写报告失败: %v", err)
	}
	log.Printf("完成：%s", outDir)
}

// writeReports 输出 report.json + report.html。
func writeReports(dir string, reports []*research.FactorReport) error {
	js, err := research.JSONReport(reports)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "report.json"), js, 0o644); err != nil {
		return err
	}
	html, err := research.HTMLReport(reports)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "report.html"), html, 0o644)
}
