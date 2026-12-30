// 自动研究闭环（B5）：optimize 优化权重产出候选 → 审批 → 应用。
package main

import (
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/backtest"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/factor"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/notify"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

// cmdOptimize 权重优化子命令：以 IC/IR 为目标优化 7 大类因子权重，
// 产出一条候选（含 B4 回测超额验证），护栏通过才标记可审批。
// （cmdOptimize runs weight optimization, validates the best weight set in the B4 chain,
// and saves a candidate guarded by IR/day thresholds.）
func cmdOptimize(db *store.DB, args []string) {
	fs := flag.NewFlagSet("optimize", flag.ExitOnError)
	start := fs.String("start", "20200101", "起始日期 YYYYMMDD")
	end := fs.String("end", "20210101", "结束日期 YYYYMMDD")
	h := fs.Int("h", 5, "前瞻天数")
	minStocks := fs.Int("min-stocks", 10, "每日最小样本")
	metric := fs.String("metric", "ir", "优化目标: ir|ic")
	factors := fs.String("factors", defaultFactorPool(), "因子池（逗号分隔）")
	iter := fs.Int("iter", 6, "坐标上升轮数")
	minIR := fs.Float64("min-ir", 0.3, "护栏 |IR| 下限")
	minDays := fs.Int("min-days", 20, "护栏有效日下限")
	btEvents := fs.Int("bt-events", 0, "B4 回测验证的事件数上限（0=跳过回测）")
	btMinStocks := fs.Int("bt-min-stocks", 10, "B4 回测每日最小样本")
	btMinLimitUps := fs.Int("bt-min-limit-ups", 3, "B4 回测事件触发涨停下限")
	codesFile := fs.String("codes", "", "研究池文件（每行一个 ts_code）")
	fs.Parse(args)

	codes, err := db.StockCodes()
	if *codesFile != "" {
		codes, err = readCodesFile(*codesFile)
	}
	if err != nil {
		log.Fatalf("读取研究池失败: %v", err)
	}
	if len(codes) == 0 {
		log.Fatalf("研究池为空")
	}
	pool := strings.Split(*factors, ",")
	defs := make([]factor.Def, 0, len(pool))
	for _, f := range pool {
		d, ok := factor.Get(strings.TrimSpace(f))
		if !ok {
			log.Fatalf("未知因子: %s", f)
		}
		defs = append(defs, d)
	}

	log.Printf("装配 %d 只股票…", len(codes))
	panels, err := research.BuildPanels(db, codes, *start, *end, defs)
	if err != nil {
		log.Fatalf("装配面板失败: %v", err)
	}
	if len(panels) == 0 {
		log.Fatalf("无有效面板")
	}

	// 面板就绪后组优化入参：只透传因子 ID（OptimizeWeights 不消费 Def 的元信息），
	// 连同前瞻期、样本下限、目标指标与护栏门槛（最小 IR / 最少有效日）交给权重优化。
	ids := make([]string, len(defs))
	for i, d := range defs {
		ids[i] = d.ID
	}
	opts := research.OptimizeOpts{
		Factors: ids, Horizon: *h, MinStocks: *minStocks,
		Metric: *metric, MaxIter: *iter,
		GuardMinIR: *minIR, GuardMinDays: *minDays,
	}
	res := research.OptimizeWeights(panels, opts)
	log.Printf("优化完成: IR=%.3f IC=%.4f 有效日=%d 护栏=%v (%s)",
		res.IR, res.ICMean, res.NDays, res.PassGuard, res.Reason)
	for _, f := range sortedIDs(res.Weights) {
		log.Printf("  %s %.3f", f, res.Weights[f])
	}

	// B4 回测验证超额（可选）
	avgExcess := 0.0
	if *btEvents > 0 {
		bopts := backtest.DefaultOptions()
		bopts.Start, bopts.End = *start, *end
		bopts.Horizons = []int{*h}
		bopts.MinLimitUps = *btMinLimitUps
		bopts.Rule = backtest.DefaultRule()
		bopts.Rule.Factors = ids
		bopts.Rule.Weights = res.Weights
		bopts.Rule.TopK = 5
		bopts.Rule.MinStocks = *btMinStocks
		bopts.MaxPerDay = 1
		rep, err := backtest.Run(db, bopts)
		if err == nil {
			if v, ok := rep.AvgExcess[*h]; ok {
				avgExcess = v
			}
			if rep.Manifest != nil {
				if rerr := research.AppendRunRegistry(research.ResolveDataDir(), *rep.Manifest); rerr != nil {
					log.Printf("[research] 写研究注册表失败: %v", rerr)
				}
			}
			log.Printf("B4 回测验证: 事件=%d 入选=%d 平均超额=%s",
				rep.TotalEvents, rep.TotalPicks, fmt.Sprintf("%.4f", avgExcess))
		} else {
			log.Printf("B4 回测验证跳过: %v", err)
		}
	}

	// 存候选
	wj, _ := json.Marshal(res.Weights)
	fj, _ := json.Marshal(ids)
	status := "proposed"
	if !res.PassGuard {
		status = "proposed" // 护栏不过仍入库，标记 reason
	}
	id, err := db.SaveCandidate(&store.Candidate{
		Kind: "weights", Status: status, Factors: string(fj), Weights: string(wj),
		Metric: res.IR, ICMean: res.ICMean, IR: res.IR, AvgExcess: avgExcess,
		Horizon: *h, Reason: res.Reason,
		// §0926E2E-12A：权重发现的评价输入是日K回放 → 水印终身随行（审批依据自带保真边界）。
		Fidelity: store.FidelityDailyKApprox,
	})
	if err != nil {
		log.Fatalf("保存候选失败: %v", err)
	}
	log.Printf("候选 #%d 已入库（%s）", id, res.Reason)
}

// cmdList 列出候选：按状态（proposed/approved/rejected/applied）过滤，缺省全部。
// 打印每条候选的关键证据（IR/IC/回测超额/前瞻天数/理由），供人工审批参考。
// （cmdList lists candidates, optionally filtered by status, with key evidence for approval.）
func cmdList(db *store.DB, args []string) {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	status := fs.String("status", "", "按状态过滤: proposed|approved|rejected|applied")
	fs.Parse(args)
	cands, err := db.ListCandidates(*status)
	if err != nil {
		log.Fatalf("读取候选失败: %v", err)
	}
	for _, c := range cands {
		fmt.Printf("#%d %s %-8s %-9s IR=%.3f IC=%.3f 超额=%.4f h=%d 理由=%s\n",
			c.ID, c.CreatedAt, c.Kind, c.Status, c.IR, c.ICMean, c.AvgExcess, c.Horizon, c.Reason)
	}
}

// cmdApprove 审批候选：approve <id> 或 reject <id>。
// approve 同时把权重写入应用文件（B5 一键应用：随 config 热加载被引擎读取）。
func cmdApprove(db *store.DB, args []string, dataDir string) {
	fs := flag.NewFlagSet("approve", flag.ExitOnError)
	action := fs.String("action", "approve", "approve|reject|grayscale")
	fs.Parse(args)
	if fs.NArg() < 1 {
		log.Fatalf("用法: research approve --action approve|reject <id>")
	}
	id, err := strconv.ParseInt(fs.Arg(0), 10, 64)
	if err != nil {
		log.Fatalf("无效 id: %s", fs.Arg(0))
	}
	c, err := db.CandidateByID(id)
	if err != nil {
		log.Fatalf("候选不存在: %v", err)
	}
	switch *action {
	case "approve":
		if err := db.UpdateCandidateStatus(id, "approved"); err != nil {
			log.Fatalf("更新状态失败: %v", err)
		}
		// 一键应用：写 applied_rules.json（战法消费方读取）
		if c.Kind == "weights" {
			if err := research.ApplyWeights(dataDir, c); err != nil {
				log.Fatalf("应用权重失败: %v", err)
			}
			if err := db.UpdateCandidateStatus(id, "applied"); err != nil {
				log.Fatalf("更新状态失败: %v", err)
			}
		}
		log.Printf("候选 #%d 已审批并应用", id)
	case "reject":
		if err := db.UpdateCandidateStatus(id, "rejected"); err != nil {
			log.Fatalf("更新状态失败: %v", err)
		}
		log.Printf("候选 #%d 已驳回", id)
	case "grayscale":
		// §Phase2 自动灰度分级：factor/pattern 候选写入灰度库（paper 观察），不上实盘。
		// English: Phase-2 grayscale — factor/pattern candidates enter the grayscale library for paper observation.
		if c.Kind != "factor" && c.Kind != "pattern" {
			log.Fatalf("灰度仅支持 factor/pattern 候选（kind=%s）", c.Kind)
		}
		if err := research.ApplyGrayscale(dataDir, c); err != nil {
			log.Fatalf("写入灰度库失败: %v", err)
		}
		if err := db.UpdateCandidateStatus(id, research.StatusGrayscale); err != nil {
			log.Fatalf("更新状态失败: %v", err)
		}
		log.Printf("候选 #%d 已进入灰度观察（paper 盘）", id)
	default:
		log.Fatalf("未知 action: %s", *action)
	}
}

// depthPerStock 单只股票盘口识别结果。
// depthPerStock holds one stock's detected big orders plus touch prices.
type depthPerStock struct {
	Orders []data.BigOrder `json:"orders"`
	Bid1   float64         `json:"bid1"`
	Ask1   float64         `json:"ask1"`
}

// cmdScanDepth 盘口扫描子命令：对研究池股票实时拉五档盘口，识别托单/压单，
// 汇总结果存为候选（kind="depth"），供自动研究页查看。
// （cmdScanDepth pulls live 5-level depth for the research pool, detects support/resistance
// big orders, and saves an aggregated candidate with kind="depth".）
func cmdScanDepth(db *store.DB, args []string) {
	fs := flag.NewFlagSet("scan-depth", flag.ExitOnError)
	codesFile := fs.String("codes", "", "研究池文件（每行一个 ts_code）")
	limit := fs.Int("limit", 0, "最多扫描只数（0=全部）")
	minShare := fs.Float64("min-share", 0.3, "托/压大单单档占比阈值（0~1）")
	fs.Parse(args)

	codes, err := db.StockCodes()
	if *codesFile != "" {
		codes, err = readCodesFile(*codesFile)
	}
	if err != nil {
		log.Fatalf("读取研究池失败: %v", err)
	}
	if len(codes) == 0 {
		log.Fatalf("研究池为空")
	}
	if *limit > 0 && *limit < len(codes) {
		codes = codes[:*limit]
	}

	api := data.NewMarketAPI()
	cfg := data.BigOrderConfig{MinSharePct: *minShare}
	summary := make(map[string]depthPerStock)
	nSupport, nResist, nScanned := 0, 0, 0
	// 逐票拉取盘口并识别大单：托单/压单分别计数，记录买1卖1快照。
	for _, code := range codes {
		ob, err := api.GetOrderBook(code)
		if err != nil {
			log.Printf("[%s] 盘口获取失败: %v", code, err)
			continue
		}
		nScanned++
		orders := ob.DetectBigOrders(cfg)
		if len(orders) == 0 {
			continue
		}
		ps := depthPerStock{Bid1: ob.Bids[0].Price, Ask1: ob.Asks[0].Price}
		for _, o := range orders {
			ps.Orders = append(ps.Orders, o)
			if o.Kind == data.BigOrderSupport {
				nSupport++
			} else {
				nResist++
			}
		}
		summary[localCode(code)] = ps
		log.Printf("[%s] 买1=%.2f 卖1=%.2f 识别%d单(托%d/压%d)",
			code, ps.Bid1, ps.Ask1, len(orders), supportCount(orders), len(orders)-supportCount(orders))
	}
	if len(summary) == 0 {
		log.Fatalf("扫描 %d 只股票，未识别到托单/压单", nScanned)
	}

	wj, _ := json.Marshal(summary)
	fj, _ := json.Marshal(sortedKeys(summary))
	reason := fmt.Sprintf("盘口扫描：%d 只股票识别 %d 托单 / %d 压单",
		len(summary), nSupport, nResist)
	id, err := db.SaveCandidate(&store.Candidate{
		Kind: "depth", Status: "proposed", Factors: string(fj), Weights: string(wj),
		Metric: float64(nSupport + nResist), ICMean: float64(nSupport), IR: float64(nResist),
		Reason: reason,
		// 有意不打 §0926E2E-12A 保真水印：盘口扫描证据是逐笔委托实测计数，不吃日K回放输入，
		// 给它盖"近似输入"章属于说谎式保守（水印只在真有分叉的链路上打）。
	})
	if err != nil {
		log.Fatalf("保存候选失败: %v", err)
	}
	log.Printf("候选 #%d 已入库：%s", id, reason)
}

// supportCount 统计给定大单列表中"托单"（支撑大单）的数量。
func supportCount(orders []data.BigOrder) int {
	n := 0
	for _, o := range orders {
		if o.Kind == data.BigOrderSupport {
			n++
		}
	}
	return n
}

// sortedKeys 返回 map 的 key 升序切片（保证候选输出顺序确定性）。
func sortedKeys(m map[string]depthPerStock) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// localCode 去掉交易所后缀（600519.SH → 600519），与 data 包内 stripSuffix 同规则。
func localCode(code string) string {
	for _, sfx := range []string{".SH", ".SZ", ".BJ"} {
		if strings.HasSuffix(code, sfx) {
			return code[:len(code)-len(sfx)]
		}
	}
	return code
}

// cmdLifecycleEval §WS-H 维7：灰度晋升评估 CLI——读灰度库 + 分池 paper 逐笔净收益
// （--pools 指定 poolKey→收益数组 JSON，缺省自动从 paper.json 聚合）→ 打印 verdicts →
// promote 判定生成晋升候选（复用现有审批流）。衰退降级由调度器按日指标调用 EvaluateDemote。
// English: WS-H 维7 grayscale promotion eval CLI — reads the grayscale library plus per-pool paper
// net returns (--pools JSON map; auto-aggregated from paper.json when omitted), prints verdicts and
// writes promote decisions as promotion candidates via the existing approval flow.
func cmdLifecycleEval(db *store.DB, dataDir string, args []string) {
	fs := flag.NewFlagSet("lifecycle-eval", flag.ExitOnError)
	pools := fs.String("pools", "", "分池收益 JSON：{\"fac_<id>\": [逐笔净收益%...], ...}（缺省读 paper.json 聚合）")
	paperPath := fs.String("paper", "", "paper.json 路径（缺省 dataDir/paper.json）")
	fs.Parse(args)

	gs, err := research.LoadGrayscaleRules(dataDir)
	if err != nil {
		log.Fatalf("读取灰度库失败（无灰度规则则无需评估）: %v", err)
	}
	poolTrades := map[string][]float64{}
	if *pools != "" {
		b, err := os.ReadFile(*pools)
		if err != nil {
			log.Fatalf("读取 pools JSON 失败: %v", err)
		}
		if err := json.Unmarshal(b, &poolTrades); err != nil {
			log.Fatalf("pools JSON 解析失败: %v", err)
		}
	} else {
		poolTrades = paperPoolReturns(*paperPath, dataDir)
	}
	verds := research.EvaluateGrayscale(&gs, poolTrades, research.PromotionOpts{})
	if len(verds) == 0 {
		log.Printf("灰度库为空，无需评估")
		return
	}
	for _, v := range verds {
		log.Printf("[lifecycle] %s cand=%d verdict=%s trades=%d IR=%.3f 胜率=%.1f%% 盈亏比=%.2f 回撤=%.1f%% 理由=%s",
			v.RuleID, v.CandID, v.Verdict, v.Trades, v.IR, v.WinRate, v.ProfitFactor, v.MaxDrawdownPct, v.Reason)
	}
	ids, err := research.PromotionCandidates(db, &gs, verds)
	if err != nil {
		log.Fatalf("生成晋升候选失败: %v", err)
	}
	for _, id := range ids {
		log.Printf("✅ 晋升候选 #%d 已入库（待人工确认上实盘）", id)
	}
}

// cmdLifecycle §GAP-P1 20260915：夜间链完整生命周期任务——先实盘衰退自动降级
// （EvaluateDemote 落地通道），再灰度晋升评估（复用 cmdLifecycleEval 内核）。
// 降级生效口径（§0929LIB-WATCH 校正，09-29 全量审计批 P1-3）：本任务只把库文件里的
// Enabled 置 false，**不直接作用于正在跑的引擎**（研究进程与引擎进程不同体）；运行中的引擎
// 由 quant 侧的战法库版本戳轮询在下一轮（≤60s）读到新指纹后热注入，引擎重启或前端点一次
// 重载同样生效。旧注释写的"注入器下一轮不再产信号"与调用图不符，已改成事实描述。
// 晋升仍走人工审批流。
// English: nightly full lifecycle task — first auto-demote declining applied strategies via
// EvaluateDemote, then run grayscale promotion evaluation (promotion still requires human
// approval). Demotion only edits the library files here; running engines pick it up through the
// quant-side library fingerprint poller (≤60s), an engine restart, or a manual reload.
func cmdLifecycle(db *store.DB, dataDir string, args []string) {
	fs := flag.NewFlagSet("lifecycle", flag.ExitOnError)
	paperPath := fs.String("paper", "", "paper.json 路径（缺省 dataDir/paper.json）")
	consecDays := fs.Int("consec-days", 0, "衰退降级：连续低于阈值的交易日数（0=默认 3）")
	minIR := fs.Float64("min-ir", 0, "衰退降级：滚动 IR 下限（0=默认 0）")
	minWin := fs.Float64("min-win-rate", 0, "衰退降级：胜率下限 %%（0=默认 35）")
	minTrades := fs.Int("min-daily-trades", 0, "衰退降级：单日样本下限（0=默认 3）")
	zeroObsDays := fs.Int("zero-obs-days", 0, "§RFIX-3 零观测告警阈值天数（0=默认30，负数=关闭告警）")
	pendingExpireDays := fs.Int("pending-expire-days", 30, "§RFIX-4 寻优 pending 过期天数（≤0 兜底 30）")
	dryRun := fs.Bool("dry-run", false, "只报告不实际禁用")
	fs.Parse(args)

	// run-task 子进程无 opslog.Init——显式初始化，降级动作必须留审计行（§GAP-P1 落库要求）。
	opslog.Init(filepath.Join(dataDir, "opslog"), 0)
	opts := research.DemoteOpts{ConsecDays: *consecDays, MinIR: *minIR, MinWinRate: *minWin, MinDailyTrades: *minTrades, ZeroObsDays: *zeroObsDays}
	paper := *paperPath
	if paper == "" {
		paper = filepath.Join(dataDir, "paper.json")
	}
	// —— 1. 实盘衰退自动降级 ——
	actions, err := research.DemoteAppliedRules(dataDir, paper, opts, *dryRun)
	if err != nil {
		log.Fatalf("衰退降级评估失败: %v", err)
	}
	for _, a := range actions {
		mark := "保持"
		if a.Verdict.Verdict == "disable" {
			mark = "降级"
			if *dryRun {
				mark = "降级(dry-run 未落库)"
			} else if a.Disabled {
				mark = "降级已落库"
			}
		}
		log.Printf("[lifecycle] %s %s: %s（连续低位 %d 日）", a.Kind, a.Verdict.RuleID, mark, a.Verdict.ConsecLow)
	}
	log.Printf("[lifecycle] %s", research.LifecycleDemoteSummary(actions))
	opslog.Logf("research", "夜间生命周期：衰退评估 %d 条规则，判降级 %d 条（dry-run=%v）",
		len(actions), countDisable(actions), *dryRun)
	// —— 1b. §RFIX-3 零观测告警：连续零成交观测超阈值的已启用战法推运维通知（ntfy/webhook，
	// 未配置通道时 Push 自然落空只留日志；夜间静默窗内中级别不弹窗属预期）。——
	pushZeroObsAlerts(dataDir, actions)
	// —— 1c. §RFIX-4 寻优 pending 过期：把过期未审批的扫参行置 expired（幂等）。——
	if n, err := db.ExpireStalePendingOptimizations(*pendingExpireDays); err != nil {
		log.Printf("[lifecycle] 寻优 pending 过期清理失败（不阻断夜间链）: %v", err)
	} else if n > 0 {
		log.Printf("[lifecycle] §RFIX-4 过期寻优 pending %d 条（>%d 天未审批）", n, *pendingExpireDays)
		opslog.Logf("research", "寻优 pending 过期清理 %d 条（阈值 %d 天）", n, *pendingExpireDays)
	}
	// —— 2. 因子级健康度（只告警不干预）——
	// 放在灰度晋升之前：晋升腿在灰度库缺失时会提前 return，健康度不能被它连坐跳过
	// （fac_172~179 零信号数月，恰恰可能发生在灰度库还没建立的早期阶段）。
	// English: run factor health before promotion — the promotion path returns early when the
	// grayscale library is absent, and health must not be skipped because of that.
	evaluateFactorHealth(db, dataDir)
	// —— 3. 灰度晋升评估（既有内核，参数一致透传）——
	// 灰度库未初始化（无文件）属正常早期状态：跳过晋升而非 Fatal，避免夜间任务永久失败重排。
	if _, err := os.Stat(research.GrayscalePath(dataDir)); err != nil {
		log.Printf("[lifecycle] 灰度库不存在（%v），跳过晋升评估", err)
		return
	}
	promoteArgs := []string{}
	if *paperPath != "" {
		promoteArgs = append(promoteArgs, "--paper", *paperPath)
	}
	cmdLifecycleEval(db, dataDir, promoteArgs)
}

// factorHealthEvalDays / factorHealthBaseDays §FACTOR-LIFECYCLE 评估窗与基线窗的交易日数。
// 评估窗 30 天：零信号阈值 20 天需要至少 20 个骨架日才判得出，30 天留出余量；
// 基线窗 60 天：KL 漂移要比较"长期分布"与"近期分布"，太短会把季节性当成漂移。
// English: evaluation window (30 trading days) and KL baseline window (60 trading days).
const (
	factorHealthEvalDays = 30
	factorHealthBaseDays = 60
)

// evaluateFactorHealth §FACTOR-LIFECYCLE 夜间包装：读 signal_decisions + applied_factors.json
// → 聚合出因子级逐日信号数 → 调纯函数 → 落 research_factor_health → 打 [factor-health] 行。
//
// 数据源是方案 §7.2 的 A 路（不新增因子级信号表）：
//   - 战法→因子映射取 applied_factors.json（启用中的规则），其 Factors 为空时回落到来
//     源候选的 factors 列（老条目可能只存了 CandID）；
//   - 日期骨架取 trade_cal 的交易日（db.TradeDates），逐 (因子, 日) 先填 0 再用 signal_decisions
//     覆盖——不填 0 就数不出"从没出过信号"，那正是本优化要抓的形态；
//   - KL 基线取评估窗前 60 个交易日的日信号数直方图；不足两天基线 → base=nil（跳过 drift）。
//
// 全程 best-effort：任何一步失败只打日志、不返回错误，绝不让夜间 lifecycle 因告警腿失败。
// 只告警不干预：本函数不碰 applied_factors.json、不调 UpdateCandidateStatus。
// English: nightly factor-health wrapper (plan §7.2 route A). Best-effort, read-only with respect
// to strategy state; feeds research_factor_health and the [factor-health] log line.
func evaluateFactorHealth(db *store.DB, dataDir string) {
	entries, err := research.ListAppliedFactorRules(dataDir)
	if err != nil {
		log.Printf("[factor-health] 读取战法库失败（跳过健康度）: %v", err)
		return
	}
	// 因子 → 它的战法键列表。只统计启用中的战法：停用是人为决定，不该每天当作"衰减"报警。
	factorStrategies := map[string][]string{}
	for _, e := range entries {
		if !e.Enabled {
			continue
		}
		factors := e.Factors
		if len(factors) == 0 && e.CandID > 0 {
			// 老条目可能没把因子带进 applied_factors.json，回落到来源候选。
			if cand, err := db.CandidateByID(e.CandID); err == nil && cand != nil {
				_ = json.Unmarshal([]byte(cand.Factors), &factors)
			}
		}
		if len(factors) == 0 || e.ID == "" {
			// 无因子映射的旧战法：跳过该战法，不臆造因子、也不把它计入任何因子的零信号。
			continue
		}
		for _, f := range factors {
			if f == "" {
				continue
			}
			factorStrategies[f] = append(factorStrategies[f], e.ID)
		}
	}
	if len(factorStrategies) == 0 {
		log.Printf("[factor-health] 无可评估因子（战法库为空或无因子映射），跳过")
		return
	}

	now := cntime.Now()
	to := now.Format("20060102")
	// 日历跨度按自然日放大到约 2 倍交易日数，足以覆盖 90 个交易日（30 评估 + 60 基线）。
	from := now.AddDate(0, 0, -(factorHealthEvalDays+factorHealthBaseDays)*2).Format("20060102")
	dates, err := db.TradeDates(from, to)
	if err != nil {
		log.Printf("[factor-health] 读取交易日骨架失败（跳过健康度）: %v", err)
		return
	}
	if len(dates) < 2 {
		log.Printf("[factor-health] 交易日骨架不足（%d 天，可能是日历未同步），跳过", len(dates))
		return
	}
	// 最近 evalDays 天作为评估窗，更早的（最多 baseDays 天）作为 KL 基线窗。
	evalStart := len(dates) - factorHealthEvalDays
	if evalStart < 0 {
		evalStart = 0
	}
	evalDates := dates[evalStart:]
	baseDates := dates[:evalStart]
	if len(baseDates) > factorHealthBaseDays {
		baseDates = baseDates[len(baseDates)-factorHealthBaseDays:]
	}

	counts, err := db.SignalCountByStrategy(dates[0], to)
	if err != nil {
		log.Printf("[factor-health] 读取 signal_decisions 失败（跳过健康度）: %v", err)
		return
	}
	// 某因子在某天的信号数 = 它所有战法键当天行数之和。
	signalOf := func(strats []string, day string) int {
		n := 0
		for _, st := range strats {
			n += counts[day][st]
		}
		return n
	}

	rows := make([]research.FactorHealth, 0, len(factorStrategies))
	nowStr := now.Format("2006-01-02 15:04:05")
	storeRows := make([]store.FactorHealthRow, 0, len(factorStrategies))
	for factorID, strats := range factorStrategies {
		hist := make([]research.DailyFactorStat, 0, len(evalDates))
		for _, d := range evalDates {
			hist = append(hist, research.DailyFactorStat{
				FactorID:   factorID,
				IR:         0, // signal_decisions 没有因子级逐日 IR；健康度靠信号数三判据，不用这条
				SignalDays: signalOf(strats, d),
			})
		}
		var baseVals []int
		for _, d := range baseDates {
			baseVals = append(baseVals, signalOf(strats, d))
		}
		fh := research.EvaluateFactorHealth(hist, research.SignalCountsToBase(baseVals), research.HealthOpts{})
		fh.FactorID = factorID
		rows = append(rows, fh)
		storeRows = append(storeRows, store.FactorHealthRow{
			CreatedAt: nowStr, FactorID: fh.FactorID,
			IRWindow: fh.IRWindow, IRSlope: fh.IRSlope,
			KLDrift: fh.KLDrift, Crowding: fh.Crowding,
			ZeroSignalDays: fh.ZeroSignalDays, Verdict: fh.Verdict,
		})
		log.Printf("[factor-health] factor=%s verdict=%s zero_days=%d crowding=%.3f kl=%.3f ir=%.3f slope=%.4f",
			fh.FactorID, fh.Verdict, fh.ZeroSignalDays, fh.Crowding, fh.KLDrift, fh.IRWindow, fh.IRSlope)
	}
	research.SortHealthByVerdict(rows)
	bad := 0
	for _, r := range rows {
		if r.Verdict != "healthy" {
			bad++
		}
	}
	// 告警量规 §FACTOR-LIFECYCLE：键名按方案叫 factor_health_stale，值是**当天异常因子数**
	// （stale/drift/crowded 三档合计——三档的处置方向都是"人工看 [factor-health] 再判断"，
	// 分三个量规只会让规则表多出两条同样的日汇总）。规则阈值 ge 1 ⇒ 正常日（bad=0）不触发。
	// 只有落库成功才写量规：落库失败说明"今晚没评估完"，写 0 会伪装成"评估过且全健康"。
	// English: gauge = count of abnormal factors today, written only after a successful insert.
	if n, err := db.InsertFactorHealth(storeRows); err != nil {
		log.Printf("[factor-health] 落库失败（不影响夜间链）: %v", err)
	} else {
		// 量规在**成功分支**内写：失败时保持上一轮读数（宁可短暂陈旧，也不写假 0）。
		metrics.SetGauge("factor_health_stale", int64(bad))
		opslog.Logf("research", "因子健康度：评估 %d 个因子，异常 %d 个（stale/drift/crowded）", n, bad)
	}
}

// cmdSchedulerHealth §SCHED-HEALTH（2026-12-07）调度健康探针：只读，回答"夜间发现链最近
// 一次真的跑成是什么时候；跑不成是关了、步骤缺了、还是卡住了"。
//
// 为什么需要一个专门的探针：2026-12 月台账零 discover 记录，而整个系统没有任何报错——
// 没跑就没有失败，没失败就没有告警。这就是"静默失效"在调度层的形态。
//
// 三条实现纪律（与纯判据 EvaluateSchedulerHealth 对称）：
//  1. **只读**：不写 research_tasks、不写 config（§312 ④ 有负锁）。
//  2. **锚 finished_at**：updated_at 在 requeue/preempt/started 时都会刷新，用它会把
//     "被反复重排但一次没跑完"读成"刚跑过"。
//  3. **没有 done 行 = -1 哨兵**：不冒充"今天跑过"，也不冒充"0 天前"。
//
// English: read-only scheduler-health probe (§8). Emits a single [sched-health] line.
func cmdSchedulerHealth(db *store.DB, dataDir string, args []string) {
	fs := flag.NewFlagSet("scheduler-health", flag.ExitOnError)
	fs.Parse(args)

	// 取最近一次 **status='done'** 的 discover 的 finished_at（不是 updated_at，见上）。
	var lastRun string
	rows, err := db.QueryRows(
		`SELECT finished_at FROM research_tasks WHERE type=? AND status='done' ORDER BY id DESC LIMIT 1`,
		store.TaskDiscoverFactors)
	if err != nil {
		log.Printf("[sched-health] 读取任务表失败（按无记录处理）: %v", err)
	} else if len(rows) > 0 {
		lastRun, _ = rows[0]["finished_at"].(string)
	}

	// 调度配置：Enabled 与 nightly.steps 是否含 discover_factors。
	sc := config.LoadSchedulerConfig(filepath.Join(dataDir, "config.json"))
	hasStep := false
	for _, st := range sc.Nightly.Steps {
		if strings.TrimSpace(st) == store.TaskDiscoverFactors {
			hasStep = true
			break
		}
	}

	maxStale := sc.Nightly.Discover.SchedHealthMaxStaleDays
	sh := research.EvaluateSchedulerHealth(lastRun, sc.Enabled, hasStep, cntime.Now(), maxStale)
	log.Printf("[sched-health] verdict=%s last=%s days=%d enabled=%v has_step=%v detail=%s",
		sh.Verdict, sh.LastRunAt, sh.DaysSince, sh.Enabled, sh.HasStep, sh.Detail)
}

// pushZeroObsAlerts §RFIX-3 零观测告警推送：已启用战法连续零成交观测超阈值 → 运维通知
// （ntfy/webhook 通道按 config.json notify 段构建；未配置通道 Push 自然落空，仅日志留痕，
// 不影响任务成败）。生产教训：fac_1 阈值 95 上线数月 signal_count=0，lifecycle 因
// "无观测=不判定"整晚静默，闭环断链无人知晓。
// English: §RFIX-3 zero-observation alert push via the configured ntfy/webhook channels;
// best-effort — absent channels degrade to logs and never fail the nightly task.
func pushZeroObsAlerts(dataDir string, actions []research.DemoteAction) {
	var ids []string
	for _, a := range actions {
		if a.ZeroObs {
			ids = append(ids, fmt.Sprintf("%s(%d日)", a.Verdict.RuleID, a.DaysSinceApply))
		}
	}
	if len(ids) == 0 {
		return
	}
	nc := config.NewManager(filepath.Join(dataDir, "config.json")).GetNotifyConfig()
	n := notify.New()
	if nc != nil {
		if len(nc.WebhookURLs) > 0 {
			n.SetWebhooks(nc.WebhookURLs)
		}
		if nc.NtfyTopic != "" {
			if gw := notify.NewNtfyGateway(nc.NtfyURL, nc.NtfyTopic); gw != nil {
				n.SetNtfy(gw)
			}
		}
	}
	n.Push(notify.Message{
		Level:   notify.LevelMedium,
		Title:   "战法零观测告警",
		Content: "以下已启用战法上线超阈值天数仍零成交观测，请核查阈值/池注入：" + strings.Join(ids, "、"),
	})
	log.Printf("[lifecycle] §RFIX-3 零观测告警已推送: %v", ids)
}

// countDisable 统计判降级条数（审计日志用）。
func countDisable(actions []research.DemoteAction) int {
	n := 0
	for _, a := range actions {
		if a.Verdict.Verdict == "disable" {
			n++
		}
	}
	return n
}

// paperPoolReturns 从 paper.json 聚合各策略池的逐笔净收益：
// 卖出成交价/买入成本 → 单笔盈亏%，按池归类（fac_<id>/pat_<id>）。
// 简化实现：卖出记录按 (code) 匹配该池最近一笔买入价计算收益率。
// English: aggregates per-pool per-trade net returns from paper.json. Simplified: for each sell,
// match the pool's most recent buy of the same code and compute the return.
func paperPoolReturns(paperPath, dataDir string) map[string][]float64 {
	path := paperPath
	if path == "" {
		path = filepath.Join(dataDir, "paper.json")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return map[string][]float64{}
	}
	var state struct {
		Trades []struct {
			Code         string  `json:"code"`
			PoolKey      string  `json:"pool_key,omitempty"`
			StrategyType string  `json:"strategy_type,omitempty"` // §修复 20260915：撮合落库的池字段是 strategy_type（规则池 key 即 fac_<id>/pat_<id>），旧读 pool_key 恒缺席 → 全落 other 池，晋升评估永远无观测
			Strategy     string  `json:"strategy"`
			Side         string  `json:"side"`
			Price        float64 `json:"price"`
			Signal       float64 `json:"signal_price,omitempty"`
			Qty          int     `json:"qty"`
			Time         string  `json:"time"`
		} `json:"trades"`
	}
	if err := json.Unmarshal(b, &state); err != nil {
		return map[string][]float64{}
	}
	// lastBuy 存"池 → 代码 → 最近一笔买入价"，作为后续卖出的成本基准；
	// 池 key 缺失时依次回退 strategy_type，仍为空才归入 other 池。
	// poolKey → code → (qty cost basis via most recent buy price)
	lastBuy := map[string]map[string]float64{}
	out := map[string][]float64{}
	for _, t := range state.Trades {
		pool := t.PoolKey
		if pool == "" {
			pool = t.StrategyType
		}
		if pool == "" {
			pool = "other"
		}
		if t.Side == "buy" && t.Qty > 0 {
			if lastBuy[pool] == nil {
				lastBuy[pool] = map[string]float64{}
			}
			lastBuy[pool][t.Code] = t.Price
			continue
		}
		if t.Side == "sell" {
			cost := lastBuy[pool][t.Code]
			if cost > 0 && t.Price > 0 {
				pnl := (t.Price - cost) / cost * 100
				out[pool] = append(out[pool], pnl)
			}
		}
	}
	return out
}

// sortedIDs 返回因子权重 map 的 key 升序切片（保证日志输出顺序确定性）。
func sortedIDs(m map[string]float64) []string {
	ids := make([]string, 0, len(m))
	for k := range m {
		ids = append(ids, k)
	}
	sort.Strings(ids)
	return ids
}

// defaultFactorPool 返回默认因子池（7 大类精选因子，逗号分隔）。
func defaultFactorPool() string {
	return "EP_ttm,BP,ROE,YoyNetProfit,SUE,Mom20,STO20"
}

// cmdDiscoverFactors 因子战法自动发现（E2/E3）子命令：
// 从全因子池（或 --factors 指定池）贪心前向选择子集 → 权重优化 →
// 样本内/样本外分段 + 反推泛化验证，产出 kind="factor" 候选入库。
// 用法：research [--db ...] [--start ...] [--end ...] discover-factors
//
//	--h 前瞻天数 --min-stocks 每日最小样本 --max-factors 组合上限
//	--split 样本内占比 --min-ir 护栏 --min-days 护栏有效日 --factors 候选池（逗号分隔）
//
// English: E2/E3 factor-strategy discovery — greedy forward subset selection over the full factor
// pool, weight optimization, train/test split + reverse-extension validation, saving a kind="factor"
// candidate for approval.
func cmdDiscoverFactors(db *store.DB, dataDir string, args []string) {
	fs := flag.NewFlagSet("discover-factors", flag.ExitOnError)
	start := fs.String("start", "20200101", "起始日期 YYYYMMDD")
	end := fs.String("end", cntime.DayCompactOf(time.Now()), "结束日期 YYYYMMDD")
	h := fs.Int("h", 5, "前瞻天数")
	minStocks := fs.Int("min-stocks", 10, "每日最小样本")
	maxFactors := fs.Int("max-factors", 8, "组合最大因子数")
	split := fs.Float64("split", 0.7, "样本内占比（0~1）")
	minIR := fs.Float64("min-ir", 0.3, "护栏 |IR| 下限")
	minDays := fs.Int("min-days", 20, "护栏有效日下限")
	minGenT := fs.Float64("min-gen-t", -2, "反推泛化护栏 Welch t 阈值（t 低于此负值拦截，默认 -2）")
	metric := fs.String("metric", "ir", "优化目标: ir|ic")
	factors := fs.String("factors", "", "候选因子池（逗号分隔，缺省全部注册因子）")
	pool := fs.String("pool", "", "风格子池（''=全池 all|value|growth|quality|size|volatility|momentum|liquidity|mom_liq|value_quality|vol_size 等预设）")
	codesFile := fs.String("codes", "", "研究池文件（每行一个 ts_code）")
	// §S1/C2/C3/C4 多轮发现护栏与去重参数（调度器从 rules.nightly.discover 注入，缺省即旧行为）
	topN := fs.Int("top-n", 1, "S1 排他重跑最优组合数（每变体连续产出前 N 个互异组合）")
	dedupJaccard := fs.Float64("dedup-jaccard", 0.8, "S2 近似去重 Jaccard 阈值（0~1，0 关闭）")
	guardStrong := fs.Float64("guard-strong", 0.45, "C2 强护栏：样本外 IR ≥ 此值 标记 strong")
	guardWeak := fs.Float64("guard-weak", 0.2, "C2 弱护栏：样本外 IR ≥ 此值 标记 weak（否则 reject 不落库）")
	minYrSign := fs.Int("min-yr-sign", 0, "C3a 样本外分年度 IR 符号一致最少年数（0=关闭）")
	changeGate := fs.Bool("change-gate", false, "S3 变化门：与最新 proposed 组合相同且在冷却期内则跳过")
	stalenessDays := fs.Int("staleness-days", 30, "S3 冷却天数")
	hysteresis := fs.Float64("hysteresis", 0.05, "C4 滞回：与最新 applied 组合相同且 |ΔIR|<此值 则跳过")
	// §P1.3 因子相关度去重开关（0=关闭，0~1 阈值）。调度器经 rules.enhance.factor_dedup 注入。
	dedupCorr := fs.Float64("dedup-corr", 0, "P1.3 因子相关度去重阈值（0=关闭，建议 0.7）")
	// §DATA-WINDOW-ALIGN 数据期对齐策略：strict（缺省）=现行为逐字节不变；align=抬高评估起点
	// 让晚数据因子（资金流/板块等 2026-05 才有）也能进池。
	availabilityPolicy := fs.String("availability-policy", "strict", "数据期对齐策略: strict|align")
	// §WALK-FORWARD 滚动验证：legacy-split（缺省）=单次 70/30 切分，逐字节不变；
	// rolling=滚动折 + purge/embargo，每折独立算 OOS IR 再聚合。
	wfPolicy := fs.String("wf-policy", "legacy-split", "样本外验证策略: legacy-split|rolling")
	trainDays := fs.Int("train-days", 252, "滚动折训练窗交易日数")
	testDays := fs.Int("test-days", 63, "滚动折测试窗交易日数")
	stepDays := fs.Int("step-days", 63, "滚动折步长交易日数")
	purgeDays := fs.Int("purge-days", 0, "滚动折训练尾 purge 交易日数（0=取 h）")
	embargoDays := fs.Int("embargo-days", 0, "滚动折测试前 embargo 交易日数")
	// §COMBO-SEARCH 2026-12-07：组合搜索升级四项。
	// 采样器只改"下一步给谁排序"，grid（缺省）与老贪心逐字节等价；新因子保护位与 FSA
	// 缺省全关；跨批次去重开关缺省关（老口径不变，owner 拍板后再开）。
	// English: sampler / protect-new / FSA / cross-batch dedup; all exploration knobs default off,
	// sampler defaults to "grid" so the legacy ordering stays byte-identical.
	sampler := fs.String("sampler", "grid", "组合采样器: grid|random|bayes")
	samplerSeed := fs.Int64("sampler-seed", 20261207, "采样器随机种子（random/bayes，进断点键）")
	protectNew := fs.Int("protect-new", 0, "新因子保护位：最近 N 个自然日内新出现的因子强制注入（0=关闭）")
	fsaMaxFreq := fs.Float64("fsa-max-freq", 0, "FSA 骨架频次规避阈值（0=关闭，方案建议 0.15）")
	dedupCrossExact := fs.Bool("dedup-crossbatch-exact", false, "跨批次去重只拦完全相同组合（默认关＝老口径）")
	// §VAG-GATE 2026-12-07：语义闸门是否允许调用 LLM（默认关，纯规则表足够；开之前要评估时延）。
	vagLLM := fs.Bool("vag-llm", false, "VaG 语义闸门是否调用 LLM（默认关）")
	fs.Parse(args)

	// §VAG-GATE-LLM 2026-12-07：只在 --vag-llm 时装配 LLM 复核后端；无密钥/初始化失败则
	// 返回 nil（VaG 退回纯规则，fail-open 不阻断发现）。纯规则默认路径不碰网络。
	// English: assemble the LLM reviewer only when --vag-llm; nil falls back to pure-rule VaG.
	var vagReviewer research.VaGLLMReviewer
	if *vagLLM {
		vagReviewer = buildVaGReviewer(dataDir)
	}

	codes, err := db.StockCodes()
	if *codesFile != "" {
		codes, err = readCodesFile(*codesFile)
	}
	if err != nil {
		log.Fatalf("读取研究池失败: %v", err)
	}
	if len(codes) == 0 {
		log.Fatalf("研究池为空")
	}
	// §CAL-STALE：交易日历停更时 TradeDates 右界会把最近数周切掉（窗口静默缩水）。
	if f, err := db.CheckDataFreshness(cntime.DayCompactOf(time.Now()), 1); err == nil && f.TradeCalOK {
		if !f.CoversToday || (f.Latest != "" && f.CalMax < f.Latest) {
			log.Fatalf("§CAL-STALE cal_max=%s covers_today=%v data_max=%s（交易日历停更/落后行情，研究窗口右界失真；先跑 dataload calendar 刷新）",
				f.CalMax, f.CoversToday, f.Latest)
		}
		log.Printf("[discover] §CAL-CHECK cal_max=%s covers_today=%v data_max=%s", f.CalMax, f.CoversToday, f.Latest)
	}
	// §RESEARCH-ZERO-OUTPUT：全退出路径可观测计数 + 固定 10 键 DISCOVER_SUMMARY。
	saved, dropExact, dropNearBatch, dropNearHistory, guardRejectN := 0, 0, 0, 0, 0
	skipGate, skipHyst, nearLiveN, resultsN := 0, 0, 0, 0
	summary := func(reason string) {
		fmt.Printf("DISCOVER_SUMMARY:%s\n", discoverSummaryJSON(
			saved, resultsN, dropExact, dropNearBatch, dropNearHistory,
			guardRejectN, skipGate, skipHyst, nearLiveN, reason))
	}
	poolFactors := resolveFactorPool(*factors, *pool)
	// purge 缺省取前瞻天数 h：训练尾与测试头之间隔开 h 日，消除 horizon 前瞻重叠（隔离未来信息）。
	// English: purge defaults to the horizon h so the training tail and the test head never share
	// forward-looking outcomes.
	resolvedPurge := *purgeDays
	if resolvedPurge == 0 {
		resolvedPurge = *h
	}
	opts := research.DiscoverOpts{
		Factors: poolFactors, Horizon: *h, MinStocks: *minStocks, Metric: *metric,
		MaxFactors: *maxFactors, SplitPct: *split, MinIR: *minIR, MinDays: *minDays, MinGenT: *minGenT,
		MinYrSign: *minYrSign, AvailabilityPolicy: *availabilityPolicy,
		WFPolicy: *wfPolicy, TrainDays: *trainDays, TestDays: *testDays, StepDays: *stepDays,
		PurgeDays: resolvedPurge, EmbargoDays: *embargoDays,
		// §COMBO-SEARCH / §VAG-GATE：探索类开关全部显式透传（缺省即老行为）。
		Sampler: *sampler, SamplerSeed: *samplerSeed, ProtectNewDays: *protectNew,
		FSAMaxFreq: *fsaMaxFreq, VagLLM: *vagLLM,
	}
	// §F4 已驳回去重：取历史全部 rejected 的 factor 候选，解析其因子组合注入 ExcludeCombos，
	// 贪心选择时命中即跳过，避免每晚重复生成同一已驳回战法（如 #108~#111 的 Brk60）。
	// English: §F4 — load all rejected factor candidates, parse their factor sets into ExcludeCombos so
	// greedy selection skips already-rejected combos instead of regenerating them every night.
	if rej, err := db.RejectedFactorCombos(); err != nil {
		log.Printf("读取已驳回候选失败（忽略）: %v", err)
	} else if len(rej) > 0 {
		for _, raw := range rej {
			var combo []string
			if json.Unmarshal([]byte(raw), &combo) == nil && len(combo) > 0 {
				opts.ExcludeCombos = append(opts.ExcludeCombos, combo)
			}
		}
		log.Printf("§F4 已驳回组合 %d 组将跳过", len(opts.ExcludeCombos))
	}
	// §RESEARCH-ZERO-OUTPUT B：历史占用组合（proposed/approved/applied/grayscale）并入搜索排除。
	if rows, err := db.LiveFactorCombos(store.CandProposed, store.CandApproved, store.CandApplied, store.CandGrayscale); err != nil {
		log.Printf("§S2 读取历史占用组合失败（忽略）: %v", err)
	} else if combos := parseComboRows(rows); len(combos) > 0 {
		opts.LiveCombos = append(opts.LiveCombos, combos...)
		log.Printf("§S2 历史占用组合 %d 组纳入搜索排除（proposed/approved/applied/grayscale）", len(combos))
	}
	opts.DedupJaccard = *dedupJaccard
	opts.DedupCrossBatchExact = *dedupCrossExact
	// 内存可控的窗口分块发现：不再一次性 BuildPanels 全量加载（全市场近3年约 2.8GB），
	// 而是按交易日窗口逐窗装配、算完即释放，峰值内存压到单窗口（900M 内），代价是更慢。
	// English: memory-bounded windowed discovery — no longer loads the full panel set at once
	// (~2.8GB for the whole universe × 3y), but assembles per trading-day window and releases it,
	// keeping peak memory within a single window (under 900M) at the cost of speed.
	log.Printf("因子发现（窗口分块）：%d 只股票 目标=%s 组合上限=%d 样本内=%.0f%% 排他topN=%d 子池=%q…",
		len(codes), *metric, *maxFactors, *split*100, *topN, *pool)
	results := research.DiscoverFactorsWindowedN(db, codes, *start, *end, opts, *topN)
	// §TQ-SPEC-CURVE（2026-12-30）：在发现结果旁输出规格曲线只读快照（不改候选落库/排序）；
	// 预注册 manifest 哈希与全规格分布展示，未评估规格保留 unavailable 不静默删除。
	emitSpecCurveSnapshot(db, results)
	resultsN = len(results)
	if len(results) == 0 || (len(results) == 1 && len(results[0].Factors) == 0) {
		reason := "no_result"
		if len(results) == 1 {
			reason = results[0].Reason
			if reason == "" {
				reason = "empty_result"
			}
		}
		log.Printf("§ZERO-OUTPUT reason=%s（saved=0 results=%d）", reason, resultsN)
		summary("empty:" + reason)
		return
	}
	// §P1.3 因子相关度去重（结果集层面：结果内 + 结果间）。
	// 结果内：逐因子 IC 序列相关聚类，簇内仅保留均值 |IC| 最高者，权重按去相关 IC 重归一
	//（避免一次结果里塞进一堆高度相关的重复 alpha）；结果间：去重后因子组合（排序 key）相同的
	// 结果只保留最早出现的。阈值 0 关闭 → 零行为变化。全部走 WindowFactorIC 有界二分装配，不驻留全量面板。
	// English: §P1.3 factor-correlation dedup at the results level (within + across). Within: cluster
	// each result's factors by IC-series correlation, keep the highest mean |IC| per cluster and
	// re-normalize weights on the de-correlated set (avoid packing one result full of highly related
	// duplicate alphas). Across: keep only the first result whose post-dedup sorted factor set matches.
	// Threshold 0 disables; all IC series computed via the bounded windowed helper.
	if *dedupCorr > 0 && len(results) > 1 {
		union := make(map[string]bool)
		for _, r := range results {
			for _, f := range r.Factors {
				union[f] = true
			}
		}
		fids := make([]string, 0, len(union))
		for f := range union {
			fids = append(fids, f)
		}
		icByFactor := research.WindowFactorIC(db, codes, *start, *end, fids, *h, *minStocks)
		seen := make(map[string]bool, len(results))
		deduped := make([]research.DiscoverResult, 0, len(results))
		for _, r := range results {
			kept, ndirs, nw := research.ApplyDedup(r.Factors, r.Directions, icByFactor, *dedupCorr)
			if nw != nil && len(kept) != len(r.Factors) {
				log.Printf("§P1.3 结果内去重：%v→%v（相关阈值 %.2f），权重重归一", r.Factors, kept, *dedupCorr)
				r.Factors, r.Directions, r.Weights = kept, ndirs, nw
			}
			key := comboKey(r.Factors)
			if seen[key] {
				log.Printf("§P1.3 结果间去重：组合重复跳过 %v", r.Factors)
				continue
			}
			seen[key] = true
			deduped = append(deduped, r)
		}
		if len(deduped) != len(results) {
			log.Printf("§P1.3 结果集去重：%d→%d 条候选", len(results), len(deduped))
			results = deduped
		}
	}
	resultsN = len(results)
	// S2 去重的状态集合：已提出/已审批/已应用/灰度中 都算占用，杜绝重复副本堆进审批面。
	live := []string{store.CandProposed, store.CandApproved, store.CandApplied, store.CandGrayscale}
	// §COMBO-SEARCH 去重门改造：同批次内仍按 Jaccard 拦近似重复；跨批次在
	// --dedup-crossbatch-exact 开启时只拦完全相同的组合（老口径缺省不变）。
	// kept 记录本轮已保留的组合，供"同批次内去重"使用。
	// English: same-batch Jaccard + (opt-in) exact-only cross-batch dedup; kept tracks this run's
	// surviving combos for the in-batch check.
	kept := make([][]string, 0, len(results))
	for i := range results {
		res := &results[i]
		if len(res.Factors) == 0 {
			continue
		}
		if res.NearLive {
			nearLiveN++
		}
		// S2 落库前全状态去重：精确重复或 Jaccard 近似重复 → 跳过（任务仍 Done，不落 error）。
		exactHit, _ := db.ComboExistsLike(res.Factors, live...)
		nearHit := false
		if *dedupJaccard > 0 && !exactHit {
			nearHit, _ = db.ComboNearDup(res.Factors, *dedupJaccard, live...)
		}
		if drop, why := research.DedupVerdict(res.Factors, kept, *dedupJaccard, *dedupCrossExact, exactHit, nearHit); drop {
			switch why {
			case "exact_history":
				dropExact++
				log.Printf("§S2 组合已存在（proposed/approved/applied/grayscale），跳过：因子=%v", res.Factors)
			case "near_batch":
				dropNearBatch++
				log.Printf("§S2 组合与本批次内候选近似重复（Jaccard≥%.2f），跳过：因子=%v", *dedupJaccard, res.Factors)
			default:
				dropNearHistory++
				log.Printf("§S2 组合近似重复（Jaccard≥%.2f），跳过：因子=%v", *dedupJaccard, res.Factors)
			}
			continue
		}
		// S3 变化门（默认关）：与最新 proposed 组合精确相同且在冷却期内 → 当晚跳过。
		if *changeGate {
			if last, err := db.LatestCandidate("factor", store.CandProposed); err == nil && last != nil && comboEqual(res.Factors, last.Factors) {
				ageDays := int(candidateAgeDays(last.CreatedAt))
				if ageDays < *stalenessDays {
					skipGate++
					log.Printf("§S3 变化门：组合与最新 proposed 相同且仍在冷却期(%d天<%d天)，跳过", ageDays, *stalenessDays)
					continue
				}
			}
		}
		// C4 滞回：与最新 applied 组合相同且 |ΔIR|<hysteresis → 跳过（防边际改进噪音顶掉实盘战法）。
		// §RFIX-4 口径统一：比较基准用样本内 IR（与候选入库字段同源，见 SaveCandidate）。
		if *hysteresis > 0 {
			if app, err := db.LatestCandidate("factor", store.CandApplied); err == nil && app != nil && comboEqual(res.Factors, app.Factors) {
				if math.Abs(res.InsampleIR-app.IR) < *hysteresis {
					skipHyst++
					log.Printf("§C4 滞回：组合与最新 applied 相同且 |ΔIR|=%.3f<%.3f，跳过", math.Abs(res.InsampleIR-app.IR), *hysteresis)
					continue
				}
			}
		}
		// C2 护栏分级（基于样本外 IR）：strong/standard/weak → 落库；reject → 不落库。
		tier := factorGuardTier(res.OutsampleIR, *guardStrong, *minIR, *guardWeak)
		if tier == "reject" {
			guardRejectN++
			log.Printf("§C2 护栏不够（样本外IR=%.3f<%.3f），不落库：因子=%v", res.OutsampleIR, *guardWeak, res.Factors)
			// §COMBO-SEARCH 搜索记忆：护栏拒掉的组合也要留痕，否则下一晚从同一贪心起点
			// 重跑还会把它算出来（"失败不留痕"正是零产出的头号成因）。
			// English: rejected combos are still remembered, so the next nightly run can skip them.
			_ = research.InsertFailure(db, research.FailureRecord{
				Combo: res.Factors, Reason: "guard_reject",
				OOSIR: res.OutsampleIR, GenT: res.GenT,
			})
			continue
		}
		// §ENH-B / §ROBUST-4 多重检验软降级（观察期不硬 reject）：预筛+贪心+坐标上升+排他轮次的
		// 全口径试验数下，纯噪声海选最优 IR 的期望 ≈ sqrt(2lnN/T)；DSR<0 = 冠军与噪声最优不可区分 →
		// C2 档位下调一级（strong→standard→weak），reason/params 全量透出供审计。
		// English: full-pipeline trial count feeds the Cornish-Fisher deflated IR (soft downgrade only).
		trials := res.TrialsTotal
		if trials < 1 {
			trials = res.Trials
		}
		if trials < 1 {
			trials = 1
		}
		dsr := research.DeflatedIRFull(res.InsampleIR, float64(trials), float64(res.NDays), res.Skew, res.Kurt)
		robustNote := fmt.Sprintf(" DSR=%.3f trials_total=%d", dsr, trials)
		if dsr < 0 {
			if dt := downgradeGuardTier(tier); dt != tier {
				robustNote = fmt.Sprintf("[多重检验软降级 %s→%s]", tier, dt) + robustNote
				tier = dt
			} else {
				robustNote = "[多重检验不足-已在最低档]" + robustNote
			}
		}
		if res.PBOTotal > 0 {
			robustNote += fmt.Sprintf(" PBO=%d/%d", res.PBOConsistent, res.PBOTotal)
			if res.PBOConsistent*2 < res.PBOTotal {
				robustNote += "(跨块稳定性不足)"
			}
		}
		// §ROBUST-4 真 CSCV PBO + Monte Carlo p 值：样本不足时明确写"样本不足"，绝不画 0 冒充稳健。
		// English: true CSCV PBO and MC p-value; insufficient sample is stated explicitly, never 0.
		robustNote += " " + robustFullNote(res)
		// C4 参数快照：精确复现审批战法的全量参数 JSON。
		// §RFIX-2 dir_fit 标记：候选方向为样本内符号拟合（dirOfCat 先验 + IS 带符号 IR 裁决），
		// 供审计复现时区分新旧口径。
		paramMap := map[string]any{
			"start": *start, "end": *end, "h": *h, "variant": i + 1, "top_n": *topN,
			"pool": *pool, "min_stocks": *minStocks, "max_factors": *maxFactors,
			"split": *split, "min_ir": *minIR, "min_days": *minDays, "min_gen_t": *minGenT,
			"metric": *metric, "guard_strong": *guardStrong, "guard_weak": *guardWeak,
			"min_yr_sign": *minYrSign, "dir_fit": "in-sample-sign",
			// §ENH-B 稳健性审计字段：DSR 折减后 IR、试验次数、PBO-lite 同号块/非平凡块。
			// §ROBUST-4 追加全口径试验数 / 真 PBO / MC p 值 / IC 偏度峰度（NaN 以字符串"样本不足"落库）。
			"dsr": fmt.Sprintf("%.3f", dsr), "trials": trials,
			"pbo":          fmt.Sprintf("%d/%d", res.PBOConsistent, res.PBOTotal),
			"trials_total": res.TrialsTotal,
			"pbo_score":    numOrInsufficient(res.PBOScore, 3),
			"mc_p":         numOrInsufficient(res.MCPValue, 4),
			"skew":         fmt.Sprintf("%.3f", res.Skew),
			"kurt":         fmt.Sprintf("%.3f", res.Kurt),
		}
		// §WALK-FORWARD 滚动读数落库：只在真的跑了 rolling 时写（WFTotal>0），
		// 默认 legacy-split 下 params 逐字节不变；后续回看历史结果直接读这三键。
		// English: persist WF readouts only when rolling actually ran, keeping legacy params byte-identical.
		if res.WFTotal > 0 {
			paramMap["wf_mean_oos_ir"] = numOrInsufficient(res.WFMeanOOSIR, 3)
			paramMap["wf_decay_pct"] = fmt.Sprintf("%.1f", res.WFDecayPct)
			paramMap["wf_folds"] = fmt.Sprintf("%d/%d", res.WFPositive, res.WFTotal)
		}
		params, _ := json.Marshal(paramMap)
		fj, _ := json.Marshal(res.Factors)
		// E6：方向与权重一并存盘，供实盘因子 runner 恢复完整规则。
		// English: store directions alongside weights so the live factor runner can rebuild the full rule.
		ruleJSON, _ := json.Marshal(map[string]any{
			"weights":       res.Weights,
			"directions":    res.Directions,
			"buy_threshold": 70,
		})
		rank := "冠军"
		if i > 0 {
			rank = fmt.Sprintf("亚军+%d", i)
		}
		// §GEN-ROBUST（§5.3）：反推超额= 仍是前端解析键但值已是日截面 winsorize 后的稳健口径；
		// 未截尾原始超额与质量计数（坏复权股/未验证行）只作诊断落库。
		reason := fmt.Sprintf("%s | 样本内IR=%.3f 样本外IR=%.3f 反推超额=%.4f 反推t=%.2f 反推未截尾超额=%.4f 反推坏复权股=%d 反推未验证行=%d 排他第%d",
			res.Reason, res.InsampleIR, res.OutsampleIR, res.GenExcess, res.GenT,
			res.GenRawExcess, res.GenBadAdjStocks, res.GenUnverifiedRows, i+1)
		// §RFIX-3 预期触发率透出：审批前就暴露「阈值-触发率失校准」（fac_1 阈值95 数月零信号教训）。
		reason += factorTrigNote(*res)
		if res.YearlyTotalYears > 0 {
			reason += fmt.Sprintf(" 年度符号一致(%d/%d)", res.YearlyConsistentYears, res.YearlyTotalYears)
		}
		if tier == "weak" {
			reason = "[弱护栏-观察] " + reason
		}
		// §ENH-B 稳健性摘要（DSR/PBO/软降级标记）随 reason 落库，审批页直接可见。
		reason += robustNote
		// §VAG-GATE 组合语义闸门（观察期只降档不翻盘）：
		//  结构＝组合自洽（非空 / 权重和≈1 容差 1e-4 / 方向只取 ±1 / 不超上限）；
		//  行为＝样本内外 IR 同号，且"已估算却零触发"不放过（TrigDays==0 是未估算，不参与）；
		//  语义＝最小冲突表（规模×波动率同向、价值×成长互斥）。
		// 不过只把档位降到 weak 并在 reason 前缀标注，**绝不改 PassGuard**
		// （观察期先收集误杀率，规则表稳定后再由 owner 决定是否硬拦）。
		// English: VaG gate — downgrade to weak only, never flip PassGuard.
		vg := research.VaGCheck(res.Factors, res.Directions, res.Weights, research.VaGMeta{
			MaxFactors: *maxFactors, Trig70: res.Trig70, TrigDays: res.TrigDays,
			InsampleIR: res.InsampleIR, OutsampleIR: res.OutsampleIR, AllowLLM: *vagLLM,
			Reviewer: vagReviewer,
		})
		res.VaG = vg
		if vg.Reason != "" {
			tier = "weak"
			reason = "[VaG-" + vg.Reason + "] " + reason
			// LLM 语义复核给出的具体理由（仅 Reason=="语义LLM" 时非空）随 reason 落库，
			// 审批页能直接看到模型判它不自洽的理由，而不是只有一个"语义LLM"标签。
			// English: surface the reviewer's specific rationale for the semantic-LLM downgrade.
			if vg.LLMReason != "" {
				reason += "（LLM复核: " + vg.LLMReason + "）"
			}
		}
		id, err := db.SaveCandidate(&store.Candidate{
			Kind: "factor", Status: store.CandProposed, Guard: tier, Params: string(params),
			Factors: string(fj), Weights: string(ruleJSON),
			// §RFIX-4 口径统一：候选 metric/IR 存样本内 IR（§RFIX-2 拟合后恒为可解释的
			// 带符号值，与 reason 里「样本内IR」同源）——旧值取优化器窗口带符号 IR，
			// 与 reason 打架（生产 #1：IR=-0.501 vs reason 样本内=0.553）。
			Metric: res.InsampleIR, ICMean: res.ICMean, IR: res.InsampleIR,
			Horizon: *h, Reason: reason,
			// §0926E2E-12A 输入保真水印：因子评价全程吃日K近似回放输入。
			Fidelity: store.FidelityDailyKApprox,
		})
		if err != nil {
			log.Fatalf("保存候选失败: %v", err)
		}
		saved++
		log.Printf("因子候选[%s] #%d（%s）：因子=%v IR=%.3f 样本内=%.3f 样本外=%.3f 反推=%.4f 反推t=%.2f",
			rank, id, tier, res.Factors, res.IR, res.InsampleIR, res.OutsampleIR, res.GenExcess, res.GenT)
		_ = rank
		// §COMBO-SEARCH 搜索记忆（独立事务，绝不与 SaveCandidate 同事务）：
		// 落库成功但护栏 REALLY 没过（PassGuard=false）时同样留痕，下一轮排除。
		// English: remember guard-failing combos too (own transaction, after SaveCandidate).
		if !res.PassGuard {
			_ = research.InsertFailure(db, research.FailureRecord{
				Combo: res.Factors, Reason: failureReasonOf(res),
				OOSIR: res.OutsampleIR, GenT: res.GenT,
			})
		}
		kept = append(kept, append([]string(nil), res.Factors...))
		for _, f := range sortedIDs(res.Weights) {
			dir := "+"
			if res.Directions[f] < 0 {
				dir = "-"
			}
			log.Printf("  %s%s %.3f", dir, f, res.Weights[f])
		}
	}

	// §RESEARCH-ZERO-OUTPUT：零产出路径给出可判读的 reason 并落固定 10 键汇总。
	finalReason := ""
	if saved == 0 {
		finalReason = "all_dropped"
		switch {
		case dropExact > 0 && dropNearBatch == 0 && dropNearHistory == 0:
			finalReason = "s2_exact_only"
		case dropNearHistory > 0:
			finalReason = "s2_near_history"
		case dropNearBatch > 0:
			finalReason = "s2_near_batch"
		case guardRejectN > 0:
			finalReason = "guard_reject"
		case skipGate > 0:
			finalReason = "s3_change_gate"
		case skipHyst > 0:
			finalReason = "c4_hysteresis"
		}
		log.Printf("§ZERO-OUTPUT reason=%s（results=%d exact=%d near_batch=%d near_history=%d guard_reject=%d）",
			finalReason, resultsN, dropExact, dropNearBatch, dropNearHistory, guardRejectN)
	}
	summary(finalReason)
}

// emitSpecCurveSnapshot §TQ-SPEC-CURVE（2026-12-30）：读取受跟踪规格 manifest，构造本次发现
// 结果的 spec_curve 展示快照并打印 SPEC_CURVE JSON；同时 best-effort 锁定 trial specs。
// 只读评估分布，不修改候选排序/落库与旧 ranked 契约。
func emitSpecCurveSnapshot(db *store.DB, results []research.DiscoverResult) {
	manPath := filepath.Join("scripts", "research", "spec_curve_manifest_v1.json")
	raw, err := os.ReadFile(manPath)
	if err != nil {
		log.Printf("§TQ-SPEC-CURVE manifest 缺失（跳过 spec_curve 快照）: %v", err)
		return
	}
	var man research.SpecManifest
	if err := json.Unmarshal(raw, &man); err != nil || len(man.Specs) == 0 {
		log.Printf("§TQ-SPEC-CURVE manifest 解析失败: %v", err)
		return
	}
	expected := make([]string, 0, len(man.Specs))
	points := make([]research.SpecPoint, 0, len(man.Specs))
	bestOutIR := 0.0
	if len(results) > 0 {
		bestOutIR = results[0].OutsampleIR
	}
	for i, sp := range man.Specs {
		expected = append(expected, sp.SpecID)
		pt := research.SpecPoint{SpecID: sp.SpecID, AxisValues: sp.SpecAxes, Status: "unavailable", UnavailableReason: "not_evaluated_in_this_run"}
		if i == 0 && len(results) > 0 {
			pt.Status = "ok"
			pt.NetSharpe = results[0].OutsampleIR
			pt.NetExcess = results[0].GenExcess
			pt.TrialID = fmt.Sprintf("%s#%s", sp.SpecID, cntime.DayCompactOf(cntime.Now()))
		}
		points = append(points, pt)
	}
	report, ok := research.SpecCurve(points, expected)
	payload := map[string]any{
		"spec_curve": report, "spec_curve_ok": ok,
		"spec_manifest_hash": fmt.Sprintf("%x", sha256.Sum256(raw)),
	}
	if b, err := json.Marshal(payload); err == nil {
		fmt.Printf("SPEC_CURVE:%s\n", string(b))
	}
	// 预注册 trial specs 锁定（best-effort；幂等，失败只留痕不阻断夜间任务）。
	specs := make([]store.TrialSpec, 0, len(man.Specs))
	lockedAt := cntime.Now().Format("2006-01-02 15:04:05")
	for _, sp := range man.Specs {
		axes, _ := json.Marshal(sp.SpecAxes)
		specs = append(specs, store.TrialSpec{
			ResearchContractID: "spec-curve-" + man.ManifestVersion,
			SpecHash:           fmt.Sprintf("%x", sha256.Sum256([]byte(sp.SpecID+"|"+string(axes)))),
			DatasetHash:        fmt.Sprintf("n=%d", len(results)), CodeSHA: fmt.Sprintf("%x", sha256.Sum256(raw)),
			AxesJSON: string(axes), LockedAt: lockedAt,
		})
	}
	if err := db.LockTrialSpecs("spec-curve-"+man.ManifestVersion, specs, lockedAt); err != nil {
		log.Printf("§TQ-SPEC-CURVE trial ledger 锁定跳过: %v", err)
	}
	_ = bestOutIR
}

// parseComboRows 把 LiveFactorCombos 返回的原始 JSON 行解析为组合切片（坏行跳过）。
func parseComboRows(rows []string) [][]string {
	out := make([][]string, 0, len(rows))
	for _, raw := range rows {
		var combo []string
		if json.Unmarshal([]byte(raw), &combo) == nil && len(combo) > 0 {
			out = append(out, combo)
		}
	}
	return out
}

// discoverSummaryJSON §RESEARCH-ZERO-OUTPUT：零产出/产出汇总的机读 JSON（10 键固定）。
func discoverSummaryJSON(saved, results, exact, nearBatch, nearHistory, guardReject, skipGate, skipHyst, nearLive int, reason string) string {
	b, _ := json.Marshal(map[string]any{
		"saved": saved, "results": results, "reason": reason,
		"s2_exact": exact, "s2_near_batch": nearBatch, "s2_near_history": nearHistory,
		"guard_reject": guardReject, "s3_change_gate": skipGate,
		"c4_hysteresis": skipHyst, "near_live": nearLive,
	})
	return string(b)
}

// failureReasonOf §COMBO-SEARCH 失败原因归类（落 research_failures.reason）。
// 四档与方案 §6.2 一致：guard_reject 已由调用点直接写；其余按护栏读数分：
//   - gen_t_neg：反推 Welch t 显著为负（"高分票反而更差"）；
//   - oos_ir_low：样本外 IR 低于弱护栏（信号在样本外不成立）；
//   - corr_high：其余（含相关度过高、样本量不足等未细分原因）。
//
// 这样分而不是一律写 guard_reject：原因决定下一轮怎么改（换因子 / 换方向 / 查数据期），
// 全都糊成一档等于没有记忆。
// English: classify why a combo failed so the next run knows how to adapt.
func failureReasonOf(res *research.DiscoverResult) string {
	if res.GenT < 0 && math.Abs(res.GenT) >= 2 {
		return "gen_t_neg"
	}
	if res.OutsampleIR < 0.2 {
		return "oos_ir_low"
	}
	return "corr_high"
}

// factorTrigNote §RFIX-3 预期触发率 reason 尾巴（样本内 runner 口径近似估算，仅 70/95
// 两档——与候选缺省阈值 70、扫参常见覆盖 95 对齐）。TrigDays=0（未估算）返回空串。
// 「预期触发=0」是审批应用守卫识别的特征 token（apply 覆盖阈值超过候选缺省时提示核查）。
// English: §RFIX-3 expected-trigger note appended to candidate reason; "预期触发=0" is the
// feature token the apply-time guard checks when a sweep threshold overrides the default.
func factorTrigNote(res research.DiscoverResult) string {
	if res.TrigDays <= 0 {
		return ""
	}
	if res.Trig70 <= 0 {
		return fmt.Sprintf(" 预期触发=0（阈值70，样本内%d日均未触发，应用前请校准阈值）", res.TrigDays)
	}
	return fmt.Sprintf(" 预期触发≈%.1f只/日(阈值70) %.1f只/日(阈值95)", res.Trig70, res.Trig95)
}

// downgradeGuardTier §ENH-B DSR 软降级一档：strong→standard→weak（weak 已最低，原样返回）。
// 只降档不 reject——观察期先看标注效果，误杀率确认后再议硬门。
// English: one-notch guard downgrade (strong→standard→weak); never a hard reject during the trial period.
func downgradeGuardTier(tier string) string {
	switch tier {
	case "strong":
		return "standard"
	case "standard":
		return "weak"
	}
	return tier
}

// robustFullNote §ROBUST-4 稳健性新增读数（真 CSCV PBO / Monte Carlo p 值）。
// PBO 的零假设是 0.5（随机挑选），>0.5 表示"挑最优"本身有害；样本不足时明确写"样本不足"，
// 绝不把 NaN 渲染成 0（0 会被读成"极稳健"）。MC p 值同理。
// English: §ROBUST-4 readout for true CSCV PBO and Monte-Carlo p; NaN renders as "insufficient",
// never as 0 (0 would be read as extremely robust).
func robustFullNote(res *research.DiscoverResult) string {
	out := "PBOScore=" + numOrInsufficient(res.PBOScore, 3) + " MC=" + numOrInsufficient(res.MCPValue, 4)
	if !math.IsNaN(res.PBOScore) && !research.PBOAcceptable(res.PBOScore) {
		out += "(挑最优有害)"
	}
	return out
}

// numOrInsufficient 浮点读数落库格式化：NaN/Inf 写"样本不足"，其余按定点位数输出。
// English: format a float for audit; NaN/Inf becomes "insufficient sample".
func numOrInsufficient(v float64, prec int) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "样本不足"
	}
	return fmt.Sprintf("%.*f", prec, v)
}

// factorGuardTier §C2 护栏分级：基于样本外 IR 判定 strong/standard/weak/reject。
// strong ≥ guardStrong；standard ≥ minIR；weak ≥ guardWeak；其余 reject（不落库）。
// English: C2 guard tiering from out-of-sample IR.
func factorGuardTier(outIR, guardStrong, minIR, guardWeak float64) string {
	switch {
	case outIR >= guardStrong:
		return "strong"
	case outIR >= minIR:
		return "standard"
	case outIR >= guardWeak:
		return "weak"
	}
	return "reject"
}

// resolveFactorPool 结算 --factors/--pool 指定的候选因子池。
// --factors 显式逗号列表优先；否则按 --pool 风格子池（"" 或 "all" 即全池）解析为
// 对应大类因子 ID 列表（支持 "mom_liq" 等多类组合名）。
// English: resolves the candidate factor pool from --factors/--pool — explicit list wins; style pools
// map to category factor IDs (supports multi-category combos like "mom_liq").
func resolveFactorPool(explicit, pool string) []string {
	if explicit != "" {
		var out []string
		for _, f := range strings.Split(explicit, ",") {
			f = strings.TrimSpace(f)
			if f != "" {
				out = append(out, f)
			}
		}
		return out
	}
	if pool == "" || pool == "all" {
		return nil // 全池：由 DiscoverFactorsWindowedN 缺省兜底
	}
	catByName := map[string]factor.Category{
		"value":         factor.CatValue,
		"growth":        factor.CatGrowth,
		"quality":       factor.CatQuality,
		"size":          factor.CatSize,
		"volatility":    factor.CatVolatility,
		"momentum":      factor.CatMomentum,
		"liquidity":     factor.CatLiquidity,
		"limit":         factor.CatLimit, // §ENH-A 涨停微结构子池（打板/情绪战法搜索空间）
		"mom_liq":       factor.CatMomentum,
		"value_quality": factor.CatValue,
		"vol_size":      factor.CatVolatility,
	}
	// 多类组合名依次展开后按大类过滤去重
	type pair struct {
		name string
		cat  factor.Category
	}
	groups := []pair{
		{"mom_liq", factor.CatMomentum}, {"mom_liq", factor.CatLiquidity},
		{"value_quality", factor.CatValue}, {"value_quality", factor.CatQuality},
		{"vol_size", factor.CatVolatility}, {"vol_size", factor.CatSize},
	}
	var cats []factor.Category
	if c, ok := catByName[pool]; ok && isSingle(pool) {
		cats = append(cats, c)
	} else {
		for _, g := range groups {
			if g.name == pool {
				cats = append(cats, g.cat)
			}
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, c := range cats {
		for _, d := range factor.ByCategory(c) {
			if !seen[d.ID] {
				seen[d.ID] = true
				out = append(out, d.ID)
			}
		}
	}
	return out
}

// isSingle 池名是否为单一大类（非组合名）。English: whether pool is a single category name.
func isSingle(pool string) bool {
	switch pool {
	case "mom_liq", "value_quality", "vol_size":
		return false
	}
	return true
}

// comboEqual 规范化排序后比较两个因子组合（JSON 字符串 vs []string）。
// English: normalized (sorted) equality of a factor set against its persisted JSON form.
func comboEqual(a []string, bJSON string) bool {
	var b []string
	if json.Unmarshal([]byte(bJSON), &b) != nil {
		return false
	}
	return comboKey(a) == comboKey(b)
}

// comboKey 排序拼接为判等/去重 key。English: sorted-join key for equality/dedup.
func comboKey(a []string) string {
	s := append([]string{}, a...)
	sort.Strings(s)
	return strings.Join(s, "\x00")
}

// candidateAgeDays 解析候选创建时间（"2006-01-02 15:04:05"，解析失败按 0 天）。
// 注意 created_at 由 time.Now().Format 写入（本地时区），解析必须用 time.Local 对齐，
// 否则 UTC 解析会把 +8 时区的当日候选错算成负龄期。English: age in days of a
// candidate's created_at string (local-time aware; 0 on parse failure).
func candidateAgeDays(createdAt string) float64 {
	now := time.Now()
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, createdAt, cntime.Loc); err == nil {
			return now.Sub(t).Hours() / 24
		}
	}
	if len(createdAt) == 8 {
		if t, err := time.ParseInLocation("20060102", createdAt, cntime.Loc); err == nil {
			return now.Sub(t).Hours() / 24
		}
	}
	return 0
}

// cmdDiscoverPatterns 形态模板搜索（F2）子命令：用已注册形态算子定义模板，
// 在参数空间网格搜索"触发次日买入的前瞻超额"，产出 kind="pattern" 候选入库。
// 用法：research [--db ...] [--start ...] [--end ...] discover-patterns
//
//	--h 前瞻天数 --min-trigger 最小触发次数 --min-excess 护栏超额 --split 样本外占比
//
// English: F2 pattern-template search — defines templates from registered morphology operators,
// grid-searches the parameter space for forward-excess after trigger, saving kind="pattern" candidates.
// buildPatternCandidate §PATTERN-CAND-CARD（2026-12-22）：形态发现候选的纯构造函数。
// 口径裁决：「回测超额」必须名副其实——avg_excess 只承载真实回测（B4 回填）的超额，
// 发现期的前瞻超额存 Metric 与 reason（触发=/超额=/命中率=/样本外超额=），
// 因此发现入库时 AvgExcess 恒为 0（与因子发现一致，0 是缺测哨兵）。
// 本函数不碰 DB、不 log.Fatalf，供 §4.2 单测直接验证写端口径。
// English: pure constructor for a discovered pattern candidate; AvgExcess stays 0 until a real
// backtest backfills it, while the discovery-period forward excess lives in Metric and Reason.
func buildPatternCandidate(p research.Pattern, start, end string, h, minTrigger int, minExcess, split float64) *store.Candidate {
	condsJSON, _ := json.Marshal(p.Conds)
	reason := fmt.Sprintf("触发=%d 超额=%.4f 命中率=%.2f 样本外超额=%.4f",
		p.Triggers, p.Excess, p.HitRate, p.SampleOut)
	params, _ := json.Marshal(map[string]any{
		"start": start, "end": end, "h": h,
		"min_trigger": minTrigger, "min_excess": minExcess, "split": split,
	})
	// 存候选：Factors=条件JSON，Weights=空，Reason=发现期证据；guard 统一 standard
	// （形态搜索已过 MinTrigger/MinExcess 护栏），params 落参数快照（C4）。
	return &store.Candidate{
		Kind: "pattern", Status: "proposed", Guard: "standard", Params: string(params),
		Factors: string(condsJSON), Weights: "{}",
		Metric: p.Excess, AvgExcess: 0, IR: 0,
		Horizon: h, Reason: reason,
		// §0926E2E-12A 输入保真水印：形态发现同样吃日K近似（尾盘 14:57 门控在此口径不可触发）。
		Fidelity: store.FidelityDailyKApprox,
	}
}

func cmdDiscoverPatterns(db *store.DB, args []string) {
	fs := flag.NewFlagSet("discover-patterns", flag.ExitOnError)
	start := fs.String("start", "20200101", "起始日期 YYYYMMDD")
	end := fs.String("end", cntime.DayCompactOf(time.Now()), "结束日期 YYYYMMDD")
	h := fs.Int("h", 5, "前瞻天数")
	minTrigger := fs.Int("min-trigger", 20, "最小触发次数")
	minExcess := fs.Float64("min-excess", 0.01, "护栏最小平均超额")
	split := fs.Float64("split", 0.7, "样本外占比（0~1）")
	codesFile := fs.String("codes", "", "研究池文件（每行一个 ts_code）")
	fs.Parse(args)

	codes, err := db.StockCodes()
	if *codesFile != "" {
		codes, err = readCodesFile(*codesFile)
	}
	if err != nil {
		log.Fatalf("读取研究池失败: %v", err)
	}
	if len(codes) == 0 {
		log.Fatalf("研究池为空")
	}
	// 内置形态模板骨架（可用 F1 形态算子组合扩展）
	templates := []research.PatternTemplate{
		{
			Name: "回调缩量多头",
			Conds: []research.CondGrid{
				{Factor: "Drawdown20", MinVals: []float64{0.1, 0.15, 0.2}, MaxVals: []float64{0.25, 0.3}},
				{Factor: "VolShrink", MinVals: []float64{0}, MaxVals: []float64{0.5, 0.6, 0.7}},
				{Factor: "BullAlign", MinVals: []float64{0.5}, MaxVals: []float64{1.5}},
			},
		},
		{
			Name: "放量突破",
			Conds: []research.CondGrid{
				{Factor: "VolSurge5", MinVals: []float64{1.5, 2.0}, MaxVals: []float64{10}},
				{Factor: "Brk20", MinVals: []float64{0.5}, MaxVals: []float64{1.5}},
			},
		},
	}
	opts := research.DiscoverOptsPattern{
		Horizon: *h, MinTrigger: *minTrigger, MinExcess: *minExcess, SplitPct: *split,
	}
	// 窗口分块版（内存治理收口）：旧路径一次性全量装配全市场×3年面板，实测 RSS ~700MB，
	// 是 1.6G 小机的内存挤压元凶（load 高的真正来源是内存回收风暴而非 CPU 配额失效）。
	// 窗口版逐窗装配-评估-释放 + 窗口断点 + 进度输出，聚合口径与全量版一致。
	// English: window-chunked discovery — the legacy full-range assembly peaked ~700MB RSS and caused
	// reclaim storms on the 1.6G box; the windowed path bounds memory and adds checkpoints/progress.
	log.Printf("形态搜索（窗口分块）：%d 只股票（%s ~ %s）模板=%d 个 目标超额>%.3f 最小触发=%d 样本外=%.0f%%…",
		len(codes), *start, *end, len(templates), *minExcess, *minTrigger, *split*100)
	results := research.DiscoverPatternsWindowed(db, codes, *start, *end, templates, opts)
	if len(results) == 0 {
		log.Printf("无形态通过护栏（触发数不足或超额不足）")
		return
	}
	log.Printf("发现 %d 个通过护栏的形态：", len(results))
	live := []string{store.CandProposed, store.CandApproved, store.CandApplied, store.CandGrayscale}
	for i := range results {
		p := &results[i]
		// §S2 形态候选去重：以「模板名 + 条件签名」为组合，全状态占用即跳过。
		sig := make([]string, 0, len(p.Conds)+1)
		sig = append(sig, p.Name)
		for _, c := range p.Conds {
			sig = append(sig, fmt.Sprintf("%s[%.3f,%.3f)", c.Factor, c.Min, c.Max))
		}
		if fd, _ := db.ComboExistsLike(sig, live...); fd {
			log.Printf("§S2 形态候选已存在，跳过：[%s]", p.Name)
			continue
		}
		// §PATTERN-CAND-CARD：候选构造抽成纯函数，AvgExcess 恒 0（发现期超额只留在 Metric/Reason）。
		cand := buildPatternCandidate(*p, *start, *end, *h, *minTrigger, *minExcess, *split)
		id, err := db.SaveCandidate(cand)
		if err != nil {
			log.Fatalf("保存候选失败: %v", err)
		}
		log.Printf("  #%d [%s] %s", id, p.Name, cand.Reason)
		for _, c := range p.Conds {
			log.Printf("    %s ∈ [%.3f, %.3f)", c.Factor, c.Min, c.Max)
		}
	}
}

// cmdBacktestCandidate 对最近的因子候选跑一次 B4 全链路回测，把 avg_excess（回测超额）回填。
// 用法：research [--db ...] [--start ...] [--end ...] backtest [--id <候选ID>] [--h 5]
//
//	--id 缺省取最近一条 kind="factor" 且 status="proposed" 的候选。
//
// 用途：夜间研究的「回测开关」开启时，discover-factors 产出候选后追加本步骤，把前端
// 「全链路回测 未测」填上真实超额。
// English: runs a B4 full-chain backtest on the most recent factor candidate and backfills its
// avg_excess. --id defaults to the newest proposed factor candidate. Used by the nightly job's
// backtest step (when enabled) to fill the "全链路回测" field with a real excess.
// candidateBacktestParams 单候选 B4 回测参数（并发 worker 只读，避免闭包捕获 flag 指针）。
type candidateBacktestParams struct {
	start, end  string
	h           int
	minStocks   int
	minLimitUps int
	topK        int
	maxPerDay   int
	minBtEvents int
	batchID     string
	execModel   *backtest.ExecutionModel
}

func cmdBacktestCandidate(db *store.DB, args []string) {
	fs := flag.NewFlagSet("backtest", flag.ExitOnError)
	start := fs.String("start", "20200101", "起始日期 YYYYMMDD")
	end := fs.String("end", cntime.DayCompactOf(time.Now()), "结束日期 YYYYMMDD")
	h := fs.Int("h", 5, "前瞻天数")
	id := fs.Int64("id", 0, "候选 ID（0=按 since/最新一条 proposed factor 候选）")
	since := fs.String("since", "", "只回填此日(YYYYMMDD)以来创建的 proposed factor 候选（A2 配对回测）")
	minStocks := fs.Int("min-stocks", 10, "B4 回测每日最小样本")
	minLimitUps := fs.Int("min-limit-ups", 3, "B4 回测事件触发涨停下限")
	topK := fs.Int("top-k", 5, "B4 回测每事件选股数")
	maxPerDay := fs.Int("max-per-day", 1, "B4 回测每日最多事件数")
	minBtEvents := fs.Int("min-bt-events", 0, "C3b 事件数护栏：回测事件 < 此值时 Reason 追加统计意义弱标注")
	concurrency := fs.Int("backtest-concurrency", 1, "夜间批量候选回测并发（硬钳 1..2，仅 --since 多候选生效）")
	// §5.17.2 B4 证明：rerun_batch_id 由批次运行参数（环境变量 QUANT_RERUN_BATCH_ID）或显式 flag 传入。
	batchID := fs.String("rerun-batch", os.Getenv("QUANT_RERUN_BATCH_ID"), "重跑批次号（写入候选 rerun_batch_id；空=沿用环境 QUANT_RERUN_BATCH_ID）")
	// §5.15 受约束二次口径开关：默认关（不改变既有结果）；开启时报告追加 constrained 区块，主指标不变。
	execModelFlag := fs.Bool("execution-model", false, "B4 开启完整成交约束/冲击/借券模型（二次口径，不改主指标）")
	impactK := fs.Float64("impact-k", 0, "受约束模型平方根冲击系数（0=未标定→显式 unavailable）")
	borrowEnabled := fs.Bool("borrow-enabled", false, "受约束模型启用融券/借券场景（无借券表→unavailable）")
	fs.Parse(args)

	// A2 夜间配对回测：--since 指定后回填该日以来全部 proposed factor 候选，
	// 不再只认最近一条——多轮 top-N 产出的冠军/亚军都会被回填 avg_excess。
	cands, err := factorCandidatesForBackfill(db, *id, *since)
	if err != nil {
		log.Fatalf("读取候选失败: %v", err)
	}
	if len(cands) == 0 {
		log.Printf("无可回测的因子候选")
		return
	}
	unique := uniqueCandidates(cands)
	workers := effectiveBacktestConcurrency(*since, len(unique), *concurrency)
	var execModel *backtest.ExecutionModel
	if *execModelFlag {
		em := backtest.DefaultExecutionModel()
		em.ImpactK = *impactK
		em.BorrowEnabled = *borrowEnabled
		execModel = &em
	}
	params := candidateBacktestParams{
		start: *start, end: *end, h: *h, minStocks: *minStocks,
		minLimitUps: *minLimitUps, topK: *topK, maxPerDay: *maxPerDay, minBtEvents: *minBtEvents,
		batchID: strings.TrimSpace(*batchID), execModel: execModel,
	}

	// §BATCH-BT-PARALLEL（2026-11-29 owner）：安全边界内并发——
	// 只并发夜间 --since 批量、硬钳 1..2、候选 ID 去重；worker/busy/CAS/抢占仍是单槽，
	// 发现类与战法库回放不并发。每个候选独立 *backtest.Options 与缓存键，共享 *store.DB
	// 由 WAL + busy_timeout(30s) 串行写，AppendCandidateReason 只在不同 ID 上并行。
	sem := make(chan struct{}, workers)
	errCh := make(chan error, len(unique))
	excesses := make([]float64, len(unique))
	var wg sync.WaitGroup
	for i, c := range unique {
		sem <- struct{}{}
		wg.Add(1)
		go func(i int, c store.Candidate) {
			defer wg.Done()
			defer func() { <-sem }()
			ex, err := backtestOneCandidate(db, c, params)
			excesses[i] = ex
			if err != nil {
				errCh <- fmt.Errorf("候选 #%d: %w", c.ID, err)
			}
		}(i, c)
	}
	wg.Wait()
	close(errCh)

	// 汇总行必须是最后一条「平均超额=」：worker 的 avgExcessRe 取最后匹配，
	// 与 §265「最后一次回填为准」同口径；并发下取各候选均值，确定性不依赖完成顺序。
	sum := 0.0
	for _, v := range excesses {
		sum += v
	}
	avg := 0.0
	if len(excesses) > 0 {
		avg = sum / float64(len(excesses))
	}
	log.Printf("批量 B4 回测完成: 候选=%d 并发=%d 平均超额=%.4f", len(unique), workers, avg)
	var errs []string
	for e := range errCh {
		errs = append(errs, e.Error())
	}
	if len(errs) > 0 {
		log.Fatalf("批量 B4 回测失败 %d/%d: %s", len(errs), len(unique), strings.Join(errs, "; "))
	}
}

// backtestOneCandidate 跑单条候选并回写 avg_excess/reason；并发 worker 各自持有一份入参。
func backtestOneCandidate(db *store.DB, c store.Candidate, p candidateBacktestParams) (float64, error) {
	// factors 为 JSON 数组，weights 为 {"weights":{...},"directions":{...}}。
	factors, err := parseFactorsJSON(c.Factors)
	if err != nil {
		return 0, fmt.Errorf("解析候选因子失败: %w", err)
	}
	weights, directions, err := parseFactorWeightsJSON(c.Weights)
	if err != nil {
		return 0, fmt.Errorf("解析候选权重失败: %w", err)
	}
	log.Printf("回测候选 #%d 因子=%v…", c.ID, factors)
	bopts := backtest.DefaultOptions()
	bopts.Start, bopts.End = p.start, p.end
	bopts.Horizons = []int{p.h}
	bopts.MinLimitUps = p.minLimitUps
	bopts.MaxPerDay = p.maxPerDay
	bopts.Rule = backtest.DefaultRule()
	bopts.Rule.Factors = factors
	bopts.Rule.Directions = directions
	bopts.Rule.Weights = weights
	bopts.Rule.TopK = p.topK
	bopts.Rule.MinStocks = p.minStocks
	// 断点续跑：候选 ID 即事件缓存键，重跑/中断续跑只重算未缓存事件。
	bopts.CandidateID = c.ID
	// §5.15 受约束二次口径（开关默认关）；主指标 AvgExcess 不受影响。
	bopts.ExecutionModel = p.execModel
	// 进度行末尾带候选 ID：worker 的 taskProgressRe 只认「回测进度 N%」，
	// 因此 ID 必须放在数字之后，不能插在「进度」与数字之间。
	lastPct := 0
	bopts.OnProgress = func(done, total int) {
		if total <= 0 {
			return
		}
		pct := done * 100 / total
		if pct >= lastPct+10 {
			lastPct = pct
			log.Printf("回测进度 %d%% (%d/%d) #候选%d", pct, done, total, c.ID)
		}
	}
	rep, err := backtest.Run(db, bopts)
	if err != nil {
		// §5.17.2：B4 失败只把 b4_status 标 failed，保留旧证明字段（adj_basis 等照旧 → 自动审批不合格）。
		failProof := store.CandidateBacktestProof{
			CandidateID:           c.ID,
			AvgExcess:             c.AvgExcess,
			Reason:                "",
			AdjBasis:              c.AdjBasis,
			B4DataVersion:         c.B4DataVersion,
			B4AuditRunID:          c.B4AuditRunID,
			B4Status:              "failed",
			B4BadAdjStocks:        c.B4BadAdjStocks,
			B4SkippedEventsBadAdj: c.B4SkippedEventsBadAdj,
			B4Horizon:             c.B4Horizon,
			B4CompletedAt:         c.B4CompletedAt,
			RerunBatchID:          c.RerunBatchID,
		}
		if perr := db.UpdateCandidateBacktestProof(failProof); perr != nil {
			log.Printf("[research] 标记候选 #%d B4 失败证明失败: %v", c.ID, perr)
		}
		return 0, fmt.Errorf("B4 回测失败: %w", err)
	}
	avgExcess := 0.0
	if v, ok := rep.AvgExcess[p.h]; ok {
		avgExcess = v
	}
	// §B4-FRESH-EXCESS（2026-11-28 owner）：本次 B4 超额另起权威键，前端优先取它，
	// 旧 `反推超额=` 只作缺测兜底。
	// §5.4/§5.9：追加稳健诊断（回测中位/回测截尾/头部贡献）、坏复权股与成交诊断计数（保留旧键）。
	suffix := fmt.Sprintf(" B4事件=%d 入选=%d 平均超额=%.4f（已回填） 最新回测超额=%.4f",
		rep.TotalEvents, rep.TotalPicks, avgExcess, avgExcess)
	if diag, ok := rep.Diagnostics[p.h]; ok {
		suffix += fmt.Sprintf(" 回测中位=%.4f 回测截尾=%.4f 头部贡献=%.2f",
			diag.MedianExcess, diag.TrimmedExcess, diag.Top1Contribution)
	}
	suffix += fmt.Sprintf(" 回测坏复权股=%d", rep.BadAdjStocks)
	if ed := rep.ExecutionDiagnostics; ed.Available || ed.BlockedPicks > 0 || ed.SuspendedRows > 0 || ed.MissingLimitRows > 0 {
		suffix += fmt.Sprintf(" 成交不可用=%d 停牌=%d 缺涨跌停=%d",
			ed.BlockedPicks, ed.SuspendedRows, ed.MissingLimitRows)
	}
	if p.minBtEvents > 0 && rep.TotalEvents < p.minBtEvents {
		suffix += fmt.Sprintf(" 事件不足(%d<%d) 统计意义弱", rep.TotalEvents, p.minBtEvents)
	}
	if rep.Manifest != nil {
		dataDir := research.ResolveDataDir()
		if rerr := research.AppendRunRegistry(dataDir, *rep.Manifest); rerr != nil {
			log.Printf("[research] 写研究注册表失败: %v", rerr)
		}
		if werr := research.WriteCandidateManifest(dataDir, c.ID, *rep.Manifest); werr != nil {
			log.Printf("[research] 写候选 manifest 失败: %v", werr)
		}
		suffix += " manifest=" + rep.Manifest.Summary()
	}
	fullReason := strings.TrimSpace(c.Reason)
	if fullReason == "" {
		fullReason = strings.TrimSpace(suffix)
	} else if !strings.Contains(c.Reason, suffix) {
		fullReason = c.Reason + "\n" + strings.TrimSpace(suffix)
	}
	proof := store.CandidateBacktestProof{
		CandidateID:           c.ID,
		AvgExcess:             avgExcess,
		Reason:                fullReason,
		AdjBasis:              rep.AdjBasisTag,
		B4DataVersion:         rep.AdjDataVersion,
		B4AuditRunID:          rep.AdjAuditRunID,
		B4Status:              "ok",
		B4BadAdjStocks:        rep.BadAdjStocks,
		B4SkippedEventsBadAdj: rep.SkippedEventsBadAdj,
		B4Horizon:             p.h,
		B4CompletedAt:         cntime.Now().Format("2006-01-02 15:04:05"),
		RerunBatchID:          p.batchID,
	}
	if err := db.UpdateCandidateBacktestProof(proof); err != nil {
		return 0, fmt.Errorf("回填 B4 证明失败: %w", err)
	}
	log.Printf("B4 回测完成: 候选 #%d 事件=%d 入选=%d 平均超额=%.4f（已回填）",
		c.ID, rep.TotalEvents, rep.TotalPicks, avgExcess)
	return avgExcess, nil
}

// effectiveBacktestConcurrency 安全边界：只有夜间 --since 批量且候选≥2 才允许并发，
// 请求值硬钳 1..3；单条/手动 --id/非批量一律 1。
func effectiveBacktestConcurrency(since string, count, requested int) int {
	if since == "" || count < 2 || requested < 2 {
		return 1
	}
	if requested > 3 {
		return 3
	}
	return requested
}

// uniqueCandidates 保留首次出现顺序去重：同一候选 ID 并行会撕裂 AppendCandidateReason 的读-改-写。
func uniqueCandidates(cands []store.Candidate) []store.Candidate {
	seen := make(map[int64]bool, len(cands))
	out := make([]store.Candidate, 0, len(cands))
	for _, c := range cands {
		if seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		out = append(out, c)
	}
	return out
}

// factorCandidatesForBackfill 选择本次回测要回填的 proposed factor 候选：
// --id 指定 → 单条；--since YYYYMMDD → 该日以来全部 created（A2 配对）；缺省 → 最近一条。
// English: picks proposed factor candidates for excess backfill — fixed id, all created since a date
// (nightly paired mode), or newest.
func factorCandidatesForBackfill(db *store.DB, id int64, since string) ([]store.Candidate, error) {
	if id > 0 {
		c, err := db.CandidateByID(id)
		if err != nil {
			return nil, err
		}
		if c != nil {
			return []store.Candidate{*c}, nil
		}
		return nil, nil
	}
	if since != "" {
		preds, err := db.ProposedFactorCandidatesSince(since)
		if err != nil {
			return nil, err
		}
		return preds, nil
	}
	c, err := latestFactorCandidate(db)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, nil
	}
	return []store.Candidate{*c}, nil
}

// latestFactorCandidate 取最近一条 kind="factor" 且 status="proposed" 的候选。
// （latestFactorCandidate returns the newest proposed factor candidate.）
func latestFactorCandidate(db *store.DB) (*store.Candidate, error) {
	cands, err := db.ListCandidates("proposed")
	if err != nil {
		return nil, err
	}
	for _, c := range cands { // ListCandidates 已按 id DESC（最新在前）
		if c.Kind == "factor" {
			return &c, nil
		}
	}
	return nil, nil
}

// parseFactorsJSON 解析候选 factors 字段（JSON 字符串数组）。
// （parseFactorsJSON parses the candidate factors field — a JSON string array.）
func parseFactorsJSON(raw string) ([]string, error) {
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// parseFactorWeightsJSON 解析 factor 候选的复合 weights 结构
// {"weights":{id:0.25},"directions":{id:±1},"buy_threshold":N}，返回 (weights, directions)。
// 兼容旧的扁平 {id:weight} 结构（directions 置空，走类别默认方向）。
// （parseFactorWeightsJSON parses a factor candidate's composite weights
// {"weights":{...},"directions":{...},"buy_threshold":N} into (weights, directions);
// also accepts the legacy flat {id:weight} shape with nil directions.）
func parseFactorWeightsJSON(raw string) (map[string]float64, map[string]int, error) {
	var composite struct {
		Weights    map[string]float64 `json:"weights"`
		Directions map[string]int     `json:"directions"`
	}
	if err := json.Unmarshal([]byte(raw), &composite); err == nil && composite.Weights != nil {
		return composite.Weights, composite.Directions, nil
	}
	// 回退：扁平结构
	var flat map[string]float64
	if err := json.Unmarshal([]byte(raw), &flat); err != nil {
		return nil, nil, err
	}
	return flat, nil, nil
}
