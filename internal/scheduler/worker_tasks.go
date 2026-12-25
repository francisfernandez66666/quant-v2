// worker_tasks.go：自 worker.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package scheduler

import (
	"encoding/json"
	"fmt"
	"log"
	"quant-trading-v2/internal/cntime"
	"strconv"
	"time"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/store"
)

// chainPlanItem §M15 夜间链计划中的一个序位（环节）：typ/payload 入库载荷，step 供日志可读。
type chainPlanItem struct {
	typ     string
	step    string
	payload string
}

// enqueueChainStep 入队夜链计划中的一个序位（chain_seq=计划下标）。
// §M15 测试缝：nightlyEnqueueOverride 非 nil 时替代真实入队（单测注入指定序位入库失败）。
func (s *Scheduler) enqueueChainStep(db *store.DB, it chainPlanItem, today string, seq int) error {
	// §回测自动增强 A0：夜间链战法回放/寻优任务注入 backtest 配置（enabled 才注入，
	// 无记录=旧行为）——与 server 端 enqueueBacktestTask 同一管线。
	payload := it.payload
	if it.typ == store.TaskBacktestStrategy {
		payload = s.injectBacktestPayload(db, payload)
	}
	t := &store.ResearchTask{
		Type: it.typ, Priority: "low", Status: store.TaskQueued,
		Payload: payload, ChainDay: today, ChainSeq: seq,
	}
	s.mu.Lock()
	override := s.nightlyEnqueueOverride
	s.mu.Unlock()
	var err error
	if override != nil {
		_, err = override(t)
	} else {
		_, err = db.EnqueueResearchTask(t)
	}
	if err != nil {
		log.Printf("[scheduler] §M15 入队夜间任务 %s(seq=%d) 失败: %v", it.step, seq, err)
	}
	return err
}

// containsStep 报告 steps 中是否包含指定步骤。
func containsStep(steps []string, step string) bool {
	for _, s := range steps {
		if s == step {
			return true
		}
	}
	return false
}

// minuteSyncScale / minuteSyncDailyCount §MINUTE-K 夜间日增环的装载口径：5 分钟周期、
// 每票最近 60 根（当日 48 根 + 集合竞价尾量，留 12 根冗余防上游对齐偏移）。
// 周期必须与回放侧 internal/btreplay 的 minuteMACDScale 一致——两边不一致时分钟表里有数据
// 却永远查不到，动量判断会静默退回日线 MACD。
const (
	minuteSyncScale      = 5
	minuteSyncDailyCount = 60
)

// removeStep 从步骤表里摘掉一个步骤（值语义，不改原切片）。
func removeStep(steps []string, step string) []string {
	out := steps[:0:0]
	for _, s := range steps {
		if s != step {
			out = append(out, s)
		}
	}
	return out
}

// insertAfter 在 steps 中 anchor 之后插入 step；anchor 不存在则追加到末尾。
func insertAfter(steps []string, anchor, step string) []string {
	for i, s := range steps {
		if s == anchor {
			out := make([]string, 0, len(steps)+1)
			out = append(out, steps[:i+1]...)
			out = append(out, step)
			out = append(out, steps[i+1:]...)
			return out
		}
	}
	return append(steps, step)
}

// stepTask 夜间步骤 → (任务类型, payload JSON)。payload 与旧 buildCommand 参数一一对应，
// 由 run-task 分发器展平为子命令 CLI 参数。
func stepTask(step string, cfg config.SchedulerConfig, today string) (string, string, bool) {
	// 将调度步骤映射为 research 任务类型+参数载荷；未知步骤返回 ok=false。
	switch step {
	case "dataload":
		return store.TaskDataload, mustJSON(map[string]any{"pyurl": pyurlOf(cfg)}), true
	case "hithink_sync":
		// §PRECALC/研究库主源（2026-11-11 owner）：ths_daily 日线增量的独立调度步——
		// 此前夜间链根本没有这一步，ths_daily 停在 20261106（迁移遗留）。复用 dataload
		// 二进制：payload 打 hithink_sync 标记，taskCommand 据此换成 hithink-sync 子命令；
		// key 走 cmd.Env 环境注入，未配置时子进程按原语义报未认证、任务判红可见。
		return store.TaskDataload, mustJSON(map[string]any{
			"pyurl": pyurlOf(cfg), "hithink_sync": true}), true
	case "minute_sync":
		// §MINUTE-K 分钟 K 收盘后日增：只补**库里已有**的票（incremental=true，清单自维护），
		// 每票拉最近 count 根。count 缺省 60 足够覆盖当日 48 根 5 分钟 + 集合竞价尾量；
		// 一次性回填（池排名 500 只 × 5025 根）是人工动作，不进夜间链——那活儿一晚上只该
		// 干一次，天天重跑等于把上游"最近 N 根"窗口反复刷。
		// English: nightly incremental minute-bar sync over already-stored codes only; the one-off
		// pool backfill stays a manual step because upstreams expose just a last-N window.
		return store.TaskMinuteSync, mustJSON(map[string]any{
			"scale": minuteSyncScale, "count": minuteSyncDailyCount, "incremental": true,
			"fallback_only": true, "gapfill": true,
		}), true
	case "sector_rebuild":
		return store.TaskSectorRebuild, "{}", true
	case "discover_factors":
		return store.TaskDiscoverFactors, mustJSON(map[string]any{
			"start": researchStart, "end": today,
			"h": 5, "min-stocks": 20, "max-factors": 8,
			"split": 0.7, "min-ir": 0.3, "min-days": 30,
		}), true
	case "discover_patterns":
		d := cfg.Nightly.Discover
		mt := d.MinTrigger
		if mt <= 0 {
			mt = 20
		}
		me := d.MinExcess
		if me <= 0 {
			me = 0.01
		}
		split := d.Split
		if split <= 0 || split >= 1 {
			split = 0.7
		}
		return store.TaskDiscoverPatterns, mustJSON(map[string]any{
			"start": researchStart, "end": today,
			"h": 5, "min-trigger": mt, "min-excess": me, "split": split,
		}), true
	case "backtest":
		p := map[string]any{"start": researchStart, "end": today, "h": 5}
		if ev := cfg.Nightly.BacktestEvents; ev > 0 {
			p["max-per-day"] = ev
		}
		return store.TaskBacktestNightly, mustJSON(p), true
	case "paper_research":
		return store.TaskPaperResearch, "{}", true
	case "lifecycle":
		// §GAP-P1 20260915：策略生命周期评估（实盘衰退自动降级 + 灰度晋升候选生成）。
		// 阈值零值走 research.DemoteOpts.fill 内置默认（连续 3 日 / IR≥0 / 胜率≥35% / 样本≥3）。
		// English: nightly lifecycle task (auto-demote declining applied strategies + emit
		// grayscale promotion candidates); zero thresholds fall back to built-in defaults.
		l := cfg.Nightly.Lifecycle
		p := map[string]any{}
		if l.ConsecDays > 0 {
			p["consec-days"] = l.ConsecDays
		}
		if l.MinIR != 0 {
			p["min-ir"] = l.MinIR
		}
		if l.MinWinRate > 0 {
			p["min-win-rate"] = l.MinWinRate
		}
		if l.MinDailyTrades > 0 {
			p["min-daily-trades"] = l.MinDailyTrades
		}
		if l.DryRun {
			p["dry-run"] = true
		}
		// §RFIX-3/4 透传（>0 才下发；缺省走 research 内置默认 30 天）：
		// zero-obs-days 零观测告警阈值 / pending-expire-days 寻优 pending 过期天数。
		if l.ZeroObsDays != 0 {
			p["zero-obs-days"] = l.ZeroObsDays
		}
		if l.PendingExpireDays > 0 {
			p["pending-expire-days"] = l.PendingExpireDays
		}
		return store.TaskLifecycle, mustJSON(p), true
	case "library_replay":
		// 战法库全量回放（因子+形态启用规则一起）：夜间对现行战法做实盘口径的
		// 胜率/盈亏比回归验证，结果落 backtest_jobs（kind=library）供「回测」tab 查看。
		// §质控：全池（maxstocks=0）+ quality=true——以质控池（剔 ST/退市/多年亏损/地量股）
		// 替代字母序 300 截断，回归验证覆盖真实可用交易标的。
		// §节流：replay_throttle_ms>0 时逐股 sleep 摊平全量回放对 2核4G 服务器的瞬时
		// CPU/内存挤压（盘后十几个小时足够，拉长时长换稳定性）。
		// §LIB-GATE（2026-09-25）：这一腿缺省**不带** allow_empty_library——战法库一条启用规则都没
		// 加载到时（数据目录里 applied_*.json 缺失/被清空/全停用）当晚任务判红，而不是静默跑完一整轮
		// 只回显"内置五形态"的数字。那是研究侧 09-25 动量数字差 2.1× 的同型事故：夜间回归验证如果
		// 吃不到线上战法，它回答的就是"线上没有战法时会怎样"，不是"线上跑完一轮"。
		// 要显式放行请在 scheduler 配置里补 allow_empty_library 并进 payload，不要靠改判据。
		// English: the nightly replay is gated — a zero-rule library fails the job instead of
		// silently producing built-in-only numbers.
		// English: replays every enabled factor+pattern rule on the quality-screened full universe —
		// no more maxstocks=300 alphabetical truncation; optional per-stock throttle to flatten
		// instantaneous load over the long post-close window.
		p := map[string]any{
			"kind": "all", "start": researchStart, "end": today, "maxstocks": 0, "quality": true,
			// §BATCH-BT-PARALLEL：全库回放与候选回测共用同一个并发键（owner 2026-11-29）。
			"backtest-concurrency": cfg.BacktestCandidateConcurrency,
		}
		if cfg.ReplayThrottleMs > 0 {
			p["throttle_ms"] = cfg.ReplayThrottleMs
		}
		return store.TaskBacktestStrategy, mustJSON(p), true
	case "optimize":
		// §策略自优化引擎：全库寻优（贝叶斯搜索+细粒度网格），结果自动排名落库
		p := map[string]any{"kind": "optimize", "start": researchStart, "end": today, "top_n": 20}
		return store.TaskBacktestStrategy, mustJSON(p), true
	case "list":
		return store.TaskList, "{}", true
	case "evo_l2":
		// §SIZING-EVO 夜间 L2（灰度晋升/回拒 + 生效配置衰退降级）。与自动研究共用闸门/轮流：
		// 走同一条队列、单槽串行、共享 nightcap/memgate/drainAllowed，绝不抢 quant 资源。
		return store.TaskEvoL2, "{}", true
	case "evo_r4":
		// §R4 分布标定：读 evo 影子库真实横截面净流入率样本做档位占比标定（只读）。
		return store.TaskEvoR4, "{}", true
	case "evo_r08":
		// §R-08 因子值取证：扫描影子库确认 annotations 已落因子值（只读）。
		return store.TaskEvoR08, "{}", true
	case "sector_quadrant":
		// §W10 板块四象限评估/优化（默认不在出厂 Steps 里，由 owner 决定何时加进夜间链）。
		// English: quadrant optimization; opt-in step, not part of the factory chain.
		return store.TaskSectorQuadrantOpt, mustJSON(map[string]any{"until": today}), true
	case "evo_l1":
		// §SIZING-EVO 周度 L1 快筛（候选→护栏→进灰度）。周度执行：仅周六夜里入队，
		// 其余夜晚 stepTask 返回 ok=false 跳过（避免每晚重跑全量网格搜索）。
		if tw, err := time.Parse("20060102", today); err == nil && tw.Weekday() != time.Saturday {
			return "", "", false
		}
		return store.TaskEvoL1, "{}", true
	}
	return "", "", false
}

// discoverVariants §2026-09-05 每晚因子发现变体任务数 = ceil(research_rounds / top_n)。
// 每个变体各产出 top_n 个排他最优组合 → 每晚候选数 = rounds（默认 4 = 2 变体 × 2 排他）。
// English: nightly factor-discovery variant-task count = ceil(rounds/top_n); candidates/night =
// rounds (default 4 = 2 variants × top_n=2 exclusive).
func discoverVariants(cfg config.SchedulerConfig) int {
	rounds := cfg.Nightly.ResearchRounds
	if rounds <= 0 {
		rounds = 4
	}
	topN := cfg.Nightly.Discover.TopN
	if topN <= 0 {
		topN = 1
	}
	v := (rounds + topN - 1) / topN
	if v < 1 {
		v = 1
	}
	return v
}

// discoverVariantPayload §2026-09-05 多轮变体第 v 个 payload：参数差异 = 前瞻 h / 窗口年数 /
// 优化目标 / 风格子池，均从 rules.nightly.discover 读（越界取默认）。start 窗轮换使样本内
// 每夜真前进，从源头避免滑窗贪心每晚选同一组合；变体天然的 discoveryResumeKey 差异保证
// 窗口断点缓存互不串扰。English: produces the v-th variant payload — horizon/start-window/metric/
// style-pool rotation from config; window-rotation genuinely advances the in-sample set each night.
func discoverVariantPayload(cfg config.SchedulerConfig, today string, v int) (string, string, bool) {
	d := cfg.Nightly.Discover
	h := elemInt(d.Horizons, v, 5)
	years := elemInt(d.StartWindows, v, 3)
	metric := elemStr(d.Metrics, v, "ir")
	pool := elemStr(d.FactorPools, v, "")
	topN := d.TopN
	if topN <= 0 {
		topN = 1
	}
	minStocks := d.MinStocks
	if minStocks <= 0 {
		minStocks = 20
	}
	maxFactors := d.MaxFactors
	if maxFactors <= 0 {
		maxFactors = 8
	}
	split := d.Split
	if split <= 0 || split >= 1 {
		split = 0.7
	}
	minIR := d.MinIR
	if minIR <= 0 {
		minIR = 0.3
	}
	minDays := d.MinDays
	if minDays <= 0 {
		minDays = 30
	}
	minGenT := d.MinGenT
	if minGenT >= 0 {
		minGenT = -2
	}
	dedupJaccard := d.DedupJaccard
	if dedupJaccard <= 0 {
		dedupJaccard = 0.8
	}
	guardStrong := d.GuardStrong
	if guardStrong <= 0 {
		guardStrong = 0.45
	}
	guardWeak := d.GuardWeak
	if guardWeak <= 0 {
		guardWeak = 0.2
	}
	stalenessDays := d.StalenessDays
	if stalenessDays <= 0 {
		stalenessDays = 30
	}
	hysteresis := d.Hysteresis
	if hysteresis <= 0 {
		hysteresis = 0.05
	}
	start := startWindowYear(today, years)
	// §DATA-WINDOW-ALIGN / §WALK-FORWARD / §COMBO-SEARCH / §VAG-GATE（2026-12-07）：
	// 新参数**仅在配置显式非零时**才进 payload——payload 逐键透传到 CLI，缺键即 CLI 缺省，
	// 保证"没写这两段配置的账号"每晚生成的 payload 与施工前逐字节一致（断点键也随之不变）。
	// English: new knobs are only added when configured; absent keys keep the legacy payload
	// byte-identical (and therefore the discovery resume keys too).
	extra := map[string]any{}
	if d.AvailabilityPolicy != "" {
		extra["availability-policy"] = d.AvailabilityPolicy
	}
	if d.WFPolicy != "" {
		extra["wf-policy"] = d.WFPolicy
	}
	if d.TrainDays > 0 {
		extra["train-days"] = d.TrainDays
	}
	if d.TestDays > 0 {
		extra["test-days"] = d.TestDays
	}
	if d.StepDays > 0 {
		extra["step-days"] = d.StepDays
	}
	if d.PurgeDays > 0 {
		extra["purge-days"] = d.PurgeDays
	}
	if d.EmbargoDays > 0 {
		extra["embargo-days"] = d.EmbargoDays
	}
	if d.Sampler != "" {
		extra["sampler"] = d.Sampler
	}
	if d.SamplerSeed != 0 {
		extra["sampler-seed"] = d.SamplerSeed
	}
	if d.ProtectNewDays > 0 {
		extra["protect-new"] = d.ProtectNewDays
	}
	if d.FSAMaxFreq > 0 {
		extra["fsa-max-freq"] = d.FSAMaxFreq
	}
	if d.VagLLM {
		extra["vag-llm"] = true
	}
	// §COMBO-SEARCH 跨批次去重只拦完全相同组合（默认关，配置 true 才进 payload）。English: exact-only dedup.
	if d.DedupCrossBatchExact {
		extra["dedup-crossbatch-exact"] = true
	}
	payload := map[string]any{
		"start": start, "end": today,
		"h": h, "metric": metric, "pool": pool, "top-n": topN,
		"min-stocks": minStocks, "max-factors": maxFactors,
		"split": split, "min-ir": minIR, "min-days": minDays, "min-gen-t": minGenT,
		"dedup-jaccard": dedupJaccard,
		"guard-strong":  guardStrong, "guard-weak": guardWeak,
		"min-yr-sign": d.MinYrSign,
		"change-gate": d.ChangeGate, "staleness-days": stalenessDays,
		"hysteresis": hysteresis,
	}
	for k, v := range extra {
		payload[k] = v
	}
	return store.TaskDiscoverFactors, mustJSON(payload), true
}

// nightlyBacktestPayload §2026-09-05 配对 B4 回测 payload：--since 今日 → 回填当日全部候选
// （多轮多候选逐一回测），max_per_day/min_limit_ups/top_k/min_stocks 从 discover 配置注入。
// English: paired B4 backtest payload — --since today backfills every today-created candidate,
// event/selection params come from the discover config block.
func nightlyBacktestPayload(cfg config.SchedulerConfig, today string) string {
	d := cfg.Nightly.Discover
	p := map[string]any{"start": researchStart, "end": today, "h": 5, "since": today,
		// §BATCH-BT-PARALLEL：把安全钳制后的并发度透传给 run-task → CLI；缺省 1 保持旧行为。
		"backtest-concurrency": cfg.BacktestCandidateConcurrency}
	if ev := cfg.Nightly.BacktestEvents; ev > 0 {
		p["max-per-day"] = ev
	} else if d.MaxPerDay > 0 {
		p["max-per-day"] = d.MaxPerDay
	}
	if d.MinLimitUps > 0 {
		p["min-limit-ups"] = d.MinLimitUps
	}
	if d.TopK > 0 {
		p["top-k"] = d.TopK
	}
	if d.MinStocks > 0 {
		p["min-stocks"] = d.MinStocks
	}
	if d.MinBtEvents > 0 {
		p["min-bt-events"] = d.MinBtEvents
	}
	return mustJSON(p)
}

// elemInt 取数组第 idx 个元素，越界回退默认值。English: index-safe int element lookup.
func elemInt(v []int, idx, def int) int {
	if idx >= 0 && idx < len(v) {
		return v[idx]
	}
	return def
}

// elemStr 取数组第 idx 个元素，越界回退默认值。English: index-safe string element lookup.
func elemStr(v []string, idx int, def string) string {
	if idx >= 0 && idx < len(v) {
		return v[idx]
	}
	return def
}

// startWindowYear 把 YYYYMMDD 前移 years 个自然年（同月同日）。English: shifts a YYYYMMDD back years.
func startWindowYear(today string, years int) string {
	if len(today) != 8 || years <= 0 {
		return today
	}
	y, err := strconv.Atoi(today[:4])
	if err != nil {
		return today
	}
	return fmt.Sprintf("%04d%s", y-years, today[4:])
}

// payloadInt 从任务 payload 里取整型参数（JSON 数字解出来是 float64），缺键/类型不符回默认值。
func payloadInt(p map[string]any, key string, def int) int {
	switch v := p[key].(type) {
	case float64:
		if v <= 0 {
			return def
		}
		return int(v)
	case int:
		if v <= 0 {
			return def
		}
		return v
	}
	return def
}

// mustJSON 序列化为 JSON；失败兜底返回 "{}"（保证 payload 列永远是合法 JSON）。
func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// taskCommand 组装任务的二进制与参数：dataload 与 minute_sync 直连专用二进制（装载不入
// research 分发器）；其余类型统一走 research run-task --task-id（唯一入口，进程名与 verify_nightly.sh 兼容）。
// English: builds the child command — dataload and minute-sync run their own binary; everything else
// funnels through `research run-task --task-id N`, keeping the process name compatible with
// verify_nightly.sh.
func (s *Scheduler) taskCommand(cfg config.SchedulerConfig, tk *store.ResearchTask) (string, []string, error) {
	dbPath := cfg.DB
	if dbPath == "" {
		dbPath = defaultDB()
	}
	if tk.Type == store.TaskDataload {
		bin, err := s.resolveBin(cfg.DataloadBin)
		if err != nil {
			return "", nil, err
		}
		var p map[string]any
		_ = json.Unmarshal([]byte(tk.Payload), &p)
		pyurl := "http://127.0.0.1:8788"
		if v, ok := p["pyurl"].(string); ok && v != "" {
			pyurl = v
		}
		// §PRECALC：hithink_sync 标记 ⇒ 换成同花顺日线增量子命令（ths_daily 主源）。
		if flag, _ := p["hithink_sync"].(bool); flag {
			since := cntime.Now().AddDate(0, 0, -10).Format("20060102")
			return bin, []string{"--db", dbPath, "--pyurl", pyurl, "hithink-sync",
				"--kind", "daily-k-10d", "--since", since, "--tmp", "/tmp/hithink_dump"}, nil
		}
		return bin, []string{"--db", dbPath, "--pyurl", pyurl, "daily"}, nil
	}
	if tk.Type == store.TaskMinuteSync {
		// §MINUTE-K 分钟日增与 dataload 同一专用二进制（取数在 Go 侧 DataCoordinator，
		// 不经 Python 网关，所以不传 --pyurl）。payload 缺键时回落到夜间缺省口径。
		bin, err := s.resolveBin(cfg.DataloadBin)
		if err != nil {
			return "", nil, err
		}
		var p map[string]any
		_ = json.Unmarshal([]byte(tk.Payload), &p)
		args := []string{"--db", dbPath, "minute-sync",
			"--scale", strconv.Itoa(payloadInt(p, "scale", minuteSyncScale)),
			"--count", strconv.Itoa(payloadInt(p, "count", minuteSyncDailyCount)),
		}
		if inc, ok := p["incremental"].(bool); !ok || inc {
			args = append(args, "--incremental")
		}
		if seed, _ := p["seed"].(bool); seed {
			args = append(args, "--seed")
		}
		// §MINUTE-K-BOX：缺键默认 true（CLI 亦默认 true）；显式 false 才下发关闭开关，
		// 保持默认 argv 逐字不变（旧调度器载荷/测试断言兼容）。
		if fo, ok := p["fallback_only"].(bool); ok && !fo {
			args = append(args, "--fallback-only=false")
		}
		if gp, ok := p["gapfill"].(bool); ok && !gp {
			args = append(args, "--gapfill=false")
		}
		if v := payloadInt(p, "max-fail-pct", 0); v > 0 {
			args = append(args, "--max-fail-pct", strconv.Itoa(v))
		}
		return bin, args, nil
	}
	bin, err := s.resolveBin(cfg.ResearchBin)
	if err != nil {
		return "", nil, err
	}
	return bin, []string{"--db", dbPath, "run-task", "--task-id", strconv.FormatInt(tk.ID, 10)}, nil
}
