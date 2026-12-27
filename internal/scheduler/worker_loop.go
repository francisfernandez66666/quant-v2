// worker_loop.go：自 worker.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package scheduler

import (
	"fmt"
	"log"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/store"
)

// openStore 懒加载队列库句柄；首次打开执行启动恢复（崩溃遗留 running→preempted 自动续跑）。
func (s *Scheduler) openStore(cfg config.SchedulerConfig) *store.DB {
	s.mu.Lock()
	db := s.storeDB
	reset := s.storeReset
	s.mu.Unlock()
	if db != nil {
		return db
	}
	p := cfg.DB
	if p == "" {
		p = defaultDB()
	}
	opened, err := store.Open(p)
	if err != nil {
		log.Printf("[scheduler] 打开研究队列失败(%s): %v", p, err)
		return nil
	}
	if !reset {
		if n, err := opened.ResetStaleRunningTasks(); err != nil {
			log.Printf("[scheduler] 启动恢复失败: %v", err)
		} else if n > 0 {
			log.Printf("[scheduler] 启动恢复：%d 个遗留运行任务标记为 preempted（盘后自动续跑）", n)
			opslog.Logf("research", "启动恢复 %d 个遗留任务为 preempted（盘后续跑）", n)
		}
		// §RFIX-4 复活 MarkRunningInterrupted：research_tasks.go:350 注释声称该函数职责已被
		// 任务队列接管，但接管只覆盖 research_tasks 表——backtest_jobs 的 running 僵尸行
		// （生产 id=3 自 08-21 挂死）无人回收。研究进程启动同样把残留 running 回放作业标
		// interrupted（与 quant 侧双写幂等，共用 trading.db）。
		if n, err := opened.MarkRunningInterrupted(); err != nil {
			log.Printf("[scheduler] backtest_jobs 启动恢复失败: %v", err)
		} else if n > 0 {
			log.Printf("[scheduler] backtest_jobs 恢复：%d 个遗留 running 回放作业标记为 interrupted", n)
			opslog.Logf("research", "backtest_jobs 启动恢复 %d 个遗留 running 为 interrupted", n)
		}
		s.mu.Lock()
		s.storeReset = true
		s.mu.Unlock()
	}
	s.mu.Lock()
	s.storeDB = opened
	s.mu.Unlock()
	return opened
}

// closeStore 关闭队列库句柄并清空缓存（幂等）。测试收尾必须先关闭，否则 Windows
// 下 TempDir 清理会因 SQLite 仍持有文件句柄而失败；生产常驻进程不调用。
func (s *Scheduler) closeStore() {
	s.mu.Lock()
	db := s.storeDB
	s.storeDB = nil
	s.mu.Unlock()
	if db != nil {
		_ = db.Close()
	}
}

// drainAllowed 出队许可：盘后窗口内恒可；窗口外仅当存在 preempted 遗留任务
// （续跑排水，见 workerTick 注释）。English: dequeue permission — always inside the evening
// window; outside it only to drain preempted leftovers.
func (s *Scheduler) drainAllowed(db *store.DB, cfg config.SchedulerConfig) bool {
	if NightlyEligible(s.nowTime(), cfg) {
		return true
	}
	leftovers, err := db.ActiveResearchTasks()
	if err != nil {
		return false
	}
	for _, t := range leftovers {
		if t.Status == store.TaskPreempted {
			return true
		}
	}
	return false
}

// PreemptForShutdown 停机前置钩子（researchd 收到 SIGTERM 时最先调用）：把当前运行任务
// 标记抢占态，使其终态落 preempted（断点续跑）而非 error。必须在取消调度 ctx 之前调用；
// 与 Run 循环里的"服务退出"抢占互为双保险（D-state 子进程退出慢时存在竞态）。
// English: shutdown pre-hook — mark sticky preemptReq so the running task lands 'preempted'.
func (s *Scheduler) PreemptForShutdown() {
	s.mu.Lock()
	if s.busy {
		s.preemptReq = true
	}
	s.mu.Unlock()
}

// preemptCurrent 抢占/终止当前运行中的子进程（标 preemptReq，等待 runner 落终态）。
// 触发方：交易时段开始 / 调度器禁用 / 服务退出 / high 抢占 low。幂等。
// 竞态安全：即使子进程尚未 Start（taskCancel 未就绪），请求也先粘住，runner 就绪后立即补杀。
// English: kills the running child (sets a sticky preemptReq; the runner lands the terminal state).
// Race-safe: if the child hasn't started yet, the request sticks and the runner honors it on readiness.
func (s *Scheduler) preemptCurrent(reason string) {
	s.mu.Lock()
	if !s.busy || s.preemptReq {
		s.mu.Unlock()
		return
	}
	id, typ := int64(0), ""
	if s.curTask != nil {
		id, typ = s.curTask.ID, s.curTask.Type
	}
	s.preemptReq = true
	cancel := s.taskCancel // 可能为 nil（子进程尚未 Start）
	cur := s.curCmd        // 当前子进程（可能为 nil），用于整组击杀
	s.mu.Unlock()
	log.Printf("[scheduler] 终止当前任务 #%d(%s): %s", id, typ, reason)
	opslog.Logf("research", "抢占任务 #%d(%s): %s", id, typ, reason)
	// §修复 S3（2026-08-29）：整组击杀而非仅 SIGKILL 直接子进程。子进程设了 Setpgid，
	// 孙进程（如 research run-task 派生的计算进程）若只杀直接子进程会成为孤儿继续写库。
	if cur != nil {
		killProcessGroup(cur)
	}
	if cancel != nil {
		cancel() // CommandContext 取消兜底（单杀 + 取消 context）
	}
}

// memGateMB 内存总闸阈值（可经 rules.scheduler.min_free_mem_mb 覆盖，默认 400）：
// 系统 MemAvailable 低于该值时一律不出队——研究任务再重要也不能把整机挤进
// swap 死锁（2026-08-23 实录：discover_factors 峰值 + quant 并发 → SSH/HTTPS 全僵死，
// OOM 重启 → 排水重跑 → 再 OOM 的 crash loop）。English: global memory gate — when system
// MemAvailable drops below the threshold, no task is dequeued (everything stays queued).
// §RESOURCE-CAP-20261112（owner：把研究侧资源限制加回来，不按交易时段判定）：
// 缺省可用内存门槛由 400MB 抬到 800MB —— 2 核 4G 小机上 quant 常驻约 800MB RSS，
// 400MB 门槛太松，research 仍会在 quant 吃紧时挤进同一波内存回收，前端跟着变慢。
// 读不到 /proc/meminfo 时仍按 fail-open 放行（既有纪律）。
const memGateDefaultMB = 800

// readMemAvailableMB 系统可用内存（MB）；读取失败返回 -1（闸门放行，不因读数失败卡死队列）。
// 平台实现见 memgate_unix.go（/proc/meminfo）/ memgate_windows.go（GlobalMemoryStatusEx）。
func readMemAvailableMB() int {
	return platformMemAvailableMB()
}

// memGateOpen 内存总闸判定：MemAvailable ≥ 阈值（或无法读取）时放行。
// English: gate passes when MemAvailable is above the threshold (or unreadable).
func memGateOpen(cfg config.SchedulerConfig) bool {
	thresh := cfg.MinFreeMemMB
	if thresh <= 0 {
		thresh = memGateDefaultMB
	}
	return memGateDecide(readMemAvailableMB(), thresh)
}

// memGateDecide 纯决策：avail<0（无法读数）放行不卡队；其余按阈值比较。
func memGateDecide(availMB, threshMB int) bool {
	if availMB < 0 {
		return true
	}
	return availMB >= threshMB
}

// nightCapMinutes §NIGHTCAP（2026-10-14）单夜占用上限取值：配置 0/未给＝内置默认
// store.NightCapDefaultMin（360，与 config 默认值等值、门禁 §117 锁；240→360 见
// §QRESUME 2026-10-17）；负数＝不限（返回 0 表示禁用该闸，high 手动任务无论如何都不受限）。
// English: resolves the per-task nightly occupancy cap — 0/absent falls back to the built-in
// default, a negative config disables the gate entirely (returns 0).
func nightCapMinutes(cfg config.SchedulerConfig) int {
	if cfg.PerTaskNightMaxMin < 0 {
		return 0
	}
	if cfg.PerTaskNightMaxMin == 0 {
		return store.NightCapDefaultMin
	}
	return cfg.PerTaskNightMaxMin
}

// noTimeLimitBacktest §NO-TIME-LIMIT-BACKTEST（2026-11-28 owner 裁决）：
// 周末、节假日、交易日盘后/盘前等非交易时段跑回测，**不设执行时间上限**——
// 候选 B4 / 夜间批量回填 / 战法库全量回放都是离线批活，跑到自然结束才有可比数据；
// 用「单步超时」或「单夜占用上限」把它们截断，得到的是半截样本，比慢一点危害大得多。
// 只放开**回测类**任务：发现/优化类仍受原闸约束，避免一条长任务独占唯一消费槽。
// 非交易时段的判定直接复用 NightlyEligible（已含盘前门 + 交易窗口），不另写钟点公式。
// English: during non-trading windows backtest tasks get no execution deadline and no
// nightly budget cap; discovery/other task kinds keep the original guards.
func noTimeLimitBacktest(kind string, now time.Time, cfg config.SchedulerConfig) bool {
	switch kind {
	case store.TaskBacktestCandidate, store.TaskBacktestNightly, store.TaskBacktestStrategy:
	default:
		return false
	}
	return NightlyEligible(now, cfg)
}

// tryStartNext 空闲则出队下一个任务并启动（带盘后门控+内存总闸）。任务完成后的自驱排水入口，
// 不依赖 30s tick，长队列可在夜班窗口内连续消费。
// English: dequeues and starts the next task when idle (after-hours + memory gated). Self-draining.
func (s *Scheduler) tryStartNext(db *store.DB, cfg config.SchedulerConfig) {
	if !s.drainAllowed(db, cfg) {
		return // 盘后硬门控（需求#4）：未到窗口且无遗留续跑时不出队
	}
	if !memGateOpen(cfg) {
		// 内存总闸：系统可用内存不足——一切任务留队等待，绝不与量化主程序/系统抢内存。
		opslog.OncePer("memgate", time.Hour, func() {
			opslog.Logf("research", "内存总闸拦截 MemAvailable=%dMB 阈值=%dMB 任务留队", readMemAvailableMB(), cfg.MinFreeMemMB)
		})
		log.Printf("[scheduler] 内存总闸拦截：MemAvailable=%dMB < %dMB，本轮不出队（任务留队）",
			readMemAvailableMB(), func() int {
				t := cfg.MinFreeMemMB
				if t <= 0 {
					return memGateDefaultMB
				}
				return t
			}())
		return
	}
	next, err := db.DequeueHighestTask()
	if err != nil || next == nil {
		return
	}
	// §失败重排队防自旋：刚失败回队尾的任务在冷却期内不出队（队列非空时其他任务先行，
	// 空队时空转间隔=冷却窗），避免快速失败任务烧 CPU。成功/取消后清除记录。
	s.mu.Lock()
	if failAt, cooling := s.failCool[next.ID]; cooling && s.nowTime().Sub(failAt) < failRetryCooldown {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	// 窗口外排水限制：仅 preempted（被抢占遗留）可续跑；普通 queued（含手动新提交）
	// 必须等到盘后窗口——否则"有遗留"会变成绕过门控的后门。
	// English: outside the window only preempted rows may run; plain queued (incl. fresh manual
	// submissions) must wait — otherwise leftovers become a gate bypass.
	if !NightlyEligible(s.nowTime(), cfg) && next.Status != store.TaskPreempted {
		return
	}
	// §MONEYFLOW-GATE（2026-11-28 档 3b）：吃个股资金流的步骤等当日采集标记，
	// 过兜底时限照排。位置在 NightlyEligible 之后、§NIGHTCAP 预算闸之前——
	// 放在预算闸之后会让"等采集"这段时间把当夜预算误算进占用（先判能不能跑，再记账）。
	if allow, gateReason := s.flowGateAllows(next, cfg, s.nowTime()); !allow {
		s.noteFlowGateWait(next.ID, next.Type, gateReason)
		return
	}
	// §NIGHTCAP（2026-10-14）单夜占用闸（队首侧）：低优先级任务本夜剩余预算不足起跑
	// （MinNightStartMin 分钟）时不再认领——直接写 defer_day 让位，本夜剩余时间交给后面的
	// 链任务。不设这把闸的话，出队查询每 30s 都会把同一条取回来，队首后面的任务一条也
	// 轮不上（现网 #416 连续六夜独占队首的另一半成因）。high（手动紧急）不受限。
	// English: §NIGHTCAP head-side budget gate — when a low-priority task has less than
	// MinNightStartMin minutes of night budget left, defer it instead of claiming; 'high'
	// (manual urgent) tasks are never capped.
	if next.Priority == "low" && !noTimeLimitBacktest(next.Type, s.nowTime(), cfg) {
		if capMin := nightCapMinutes(cfg); capMin > 0 {
			today := cntime.DayCompactOf(s.nowTime())
			if left := store.NightBudgetLeftMin(next.NightUsedMin, next.NightDay, today, capMin); left < store.MinNightStartMin {
				nextDay := cntime.DayCompactOf(s.nowTime().AddDate(0, 0, 1))
				reason := fmt.Sprintf("单夜占用已达上限(%d分钟，余%d分钟不足起跑)，顺延至%s续跑", capMin, left, nextDay)
				if err := db.DeferQueuedTaskToNight(next.ID, nextDay, reason); err != nil {
					log.Printf("[scheduler] 任务 #%d 队首让位落库失败: %v", next.ID, err)
					return
				}
				log.Printf("[scheduler] §NIGHTCAP 任务 #%d(%s) 单夜预算用尽，让位至 %s（progress/断点保留）",
					next.ID, next.Type, nextDay)
				opslog.Logf("research", "§NIGHTCAP 任务 #%d(%s) 单夜占用 %d/%d 分钟，让位至 %s",
					next.ID, next.Type, next.NightUsedMin, capMin, nextDay)
				return
			}
		}
	}
	s.mu.Lock()
	if s.busy {
		s.mu.Unlock()
		return
	}
	s.busy = true
	cp := *next
	s.curTask = &cp
	s.preemptReq, s.cancelReq, s.paused = false, false, false
	s.lastProgress = time.Now().Unix()
	s.mu.Unlock()
	ok, err := db.ClaimResearchTask(next.ID)
	if err != nil || !ok {
		s.mu.Lock()
		s.busy = false
		s.curTask = nil
		s.curCmd = nil // §修复 S3：任务结束后清空当前子进程引用
		s.mu.Unlock()
		if err != nil {
			log.Printf("[scheduler] 认领任务 #%d 失败: %v", next.ID, err)
		}
		return
	}
	// 认领即预写 1% 基线（§8.6-A）：子进程起步装配期（分钟级）进度条不再空窗。
	_ = db.UpdateTaskClaimed(next.ID)
	go s.runTask(db, cfg, cp)
}

// workerTick 盘后队列驱动：门控 → 夜间链入队 → 抢占检查 / 出队执行。
func (s *Scheduler) workerTick(cfg config.SchedulerConfig, now time.Time) {
	db := s.openStore(cfg)
	if db == nil {
		return
	}
	// 盘后硬门控（需求#4）：未到启动时间/盘中不**新起**任务——手动 high 同样排队等待。
	// 例外（续跑语义，对齐旧版"在跑的作业让它跑完"）：存在 preempted 遗留任务时，
	// 非交易时段即允许排水续跑——它们是被会话边界/重启打断的半成品，拖到次日 15:30
	// 只会让断点缓存白白过期。English: hard gate blocks NEW tasks before the evening window,
	// except draining preempted leftovers outside sessions (resume semantics).
	if !NightlyEligible(now, cfg) {
		hasLeftover := false
		if leftovers, err := db.ActiveResearchTasks(); err == nil {
			for _, t := range leftovers {
				if t.Status == store.TaskPreempted {
					hasLeftover = true
					break
				}
			}
		}
		if !hasLeftover {
			return
		}
		log.Printf("[scheduler] 盘后窗口未到，但存在被抢占遗留任务——仅排水续跑，不新起任务")
	} else {
		s.ensureNightlyEnqueue(db, cfg, now)
	}

	// 一次性取出"当前槽位"快照（是否在跑 + 在跑任务的 ID/优先级），供紧随其后的
	// 抢占判定使用；锁内只复制字段不做 IO，避免调度循环被慢任务阻塞。
	s.mu.Lock()
	busy := s.busy
	var curID int64
	curPrio := ""
	if s.curTask != nil {
		curID = s.curTask.ID
		curPrio = s.curTask.Priority
	}
	s.mu.Unlock()

	next, err := db.DequeueHighestTask()
	if err != nil || next == nil {
		return
	}
	if busy {
		// 决策#1 kill 抢占：high 到来且当前是 low → 杀掉当前子进程（preempted 自动回队首）。
		if next.ID != curID && next.Priority == "high" && curPrio == "low" {
			s.preemptCurrent(fmt.Sprintf("高优先级任务 #%d(%s) 抢占", next.ID, next.Type))
		}
		return
	}
	s.tryStartNext(db, cfg)
}

// ensureNightlyEnqueue 幂等入队当日夜间步骤链（low、chain_day=今天、chain_seq=序位）。
// 队列即断点：researchd 重启后已入队未完成的任务天然续跑，不再依赖 research_state.json 步骤下标。
// 跨日残留的旧链任务按 chain_day 升序先于今日执行（保留已完成工作量，优于旧的直接杀掉重来）。
// §2026-09-05 多轮发现：原单个 discover_factors 展开为 variants 个变体任务（各自产出 top_n
// 个排他最优组合），回测开关开启时在其后追加一次 --since 的配对 backtest（回填全部当日候选）。
// §M15（2026-09-22）半截链自愈：旧实现「ChainHasTasks 有任一任务即整链短路 + enqueue 中途
// 失败立即 return（Day 也不推进）」——某环入库失败时当晚链永久半截且不再补。现改为：
//  1. 先把步骤表展开成完整计划（plan），链任务序位 chain_seq=计划下标（序位即身份）；
//  2. 以当日已占用序位集合（含全部终态）为断点，仅补缺口——重启/中途失败后由后续 tick
//     （30s）自动补投缺额，全部就位后走无操作稳态路径；
//  3. 单个序位入队失败只记录并继续投其余环，绝不中断整链；
//  4. state 照常推进 Day 并留痕 chain_issued/chain_total，缺额在状态文件与 opslog 可见。
//
// English: idempotently enqueues today's nightly chain. M15: half-chain self-healing — the plan
// positions (chain_seq) are the checkpoint; a failing enqueue no longer aborts the chain, and
// every later tick backfills only the missing positions, with issued/total recorded in state.
func (s *Scheduler) ensureNightlyEnqueue(db *store.DB, cfg config.SchedulerConfig, now time.Time) {
	today := cntime.DayCompactOf(now) // §TZ1 北京日历定链日
	// §QUEUE-DRAIN-20261112：先清掉跨日遗留的 queued 链再判上限 —— 否则历史积压
	// 会一直顶着上限，当天新链永远排不进来（11-12 现网 63 条、最早 11-02）。
	if n, err := db.CancelStaleQueuedTasks(today); err != nil {
		log.Printf("[scheduler] §QUEUE-DRAIN 历史链清理失败（不阻断入队）: %v", err)
	} else if n > 0 {
		log.Printf("[scheduler] §QUEUE-DRAIN 清理 %d 条跨日遗留排队任务（chain_day<%s）", n, today)
	}
	// §QUEUE-CAP-20261112（owner：把自动研究的队列/次数限制加回来）：
	// 待执行任务达上限就不排当晚新链并留痕，防止任务无限堆积拖慢前端与 researchd
	// 出队扫描（11-12 现网积压 63 条 queued）。上限 0=默认 20；只拦新链，
	// 不动已在队列里的任务，也不拦手动 high 优先级任务。
	capN := cfg.MaxQueuedTasks
	if capN <= 0 {
		capN = 20
	}
	if n, err := db.QueuedTaskCount(); err != nil {
		log.Printf("[scheduler] §QUEUE-CAP 队列深度读取失败（不阻断入队）: %v", err)
	} else if n >= capN {
		log.Printf("[scheduler] §QUEUE-CAP 待执行任务 %d >= 上限 %d，本轮不排新夜间链（chain_day=%s）", n, capN, today)
		return
	}
	steps := cfg.Nightly.Steps
	if len(steps) == 0 {
		steps = config.DefaultSchedulerConfig().Nightly.Steps
	}
	// 回测开关：开启时在 discover_factors 之后追加一次 B4 全链路回测（回填候选 avg_excess）；
	// 并在 discover_patterns 之后追加战法库全量回放（因子+形态启用规则，实盘口径回归验证）——
	// 修复"自动研究没有形态战法回测"的不对称。
	// English: when the toggle is on, append the B4 chain backtest after factor discovery AND a
	// full library replay (factor+pattern rules) after pattern discovery.
	if cfg.Nightly.BacktestEnabled && !containsStep(steps, "backtest") {
		steps = insertAfter(steps, "discover_factors", "backtest")
		log.Printf("[scheduler] 回测开关开启：夜间链追加 backtest 任务")
	}
	if cfg.Nightly.BacktestEnabled && !containsStep(steps, "library_replay") {
		steps = insertAfter(steps, "discover_patterns", "library_replay")
		log.Printf("[scheduler] 回测开关开启：夜间链追加 library_replay 任务（战法库因子+形态回放）")
	}
	// §O1 策略自优化引擎：夜间链追加全库参数寻优（默认开启，推荐制——结果需人工审批应用）
	if cfg.OptimizeEnabled && !containsStep(steps, "optimize") {
		steps = insertAfter(steps, "library_replay", "optimize")
		log.Printf("[scheduler] 策略自优化引擎开启：夜间链追加 optimize 任务（全库参数寻优）")
	}
	// §SIZING-EVO 与自动研究共用闸门 + 自动轮流：evo 步骤挂在研究链尾部，单槽串行即"轮流"，
	// 同样受 nightcap/memgate/drainAllowed 约束（evo_l1 周度由 stepTask 按周六拦截，其余夜晚跳过）。
	// 由 scheduler.nightly.evo_enabled 开关控制（默认关，与 backtest_enabled 同口径），evo 开关
	// （sizing.evo.enabled）未开时即使本项开启，任务仍由 CLI 内部 EvoOn 守卫 no-op，不浪费资源。
	// English: when evo_enabled, append the sizing-evo steps after the research chain so they share the
	// same gate chain and run alternately in the single worker slot.
	if cfg.Nightly.EvoEnabled {
		if !containsStep(steps, "evo_l2") {
			steps = append(steps, "evo_l2")
		}
		if !containsStep(steps, "evo_r4") {
			steps = append(steps, "evo_r4")
		}
		if !containsStep(steps, "evo_r08") {
			steps = append(steps, "evo_r08")
		}
		if !containsStep(steps, "evo_l1") {
			steps = append(steps, "evo_l1")
		}
	}
	// §MINUTE-K 分钟日增环门控：分钟表还没被一次性回填过时，日增必然"清单为空/0 行落库"而
	// 每晚判失败（这是装载器的诚实出口，不该改），而天天失败只会把真告警淹掉。所以这里
	// 如实摘掉该环并打印补救命令——**跳过必须留痕**，不是静默降级。
	// English: gate the nightly minute step on the table having anything to append to; a never
	// backfilled minute table would otherwise fail every night and drown real alerts.
	if containsStep(steps, "minute_sync") {
		has, err := db.MinuteHasBars(minuteSyncScale)
		if err != nil {
			log.Printf("[scheduler] §MINUTE-K 分钟表可读性检查失败，本轮跳过 minute_sync 环: %v", err)
			steps = removeStep(steps, "minute_sync")
		} else if !has {
			steps = removeStep(steps, "minute_sync")
			dbLabel := cfg.DB
			if dbLabel == "" {
				dbLabel = defaultDB()
			}
			log.Printf("[scheduler] §MINUTE-K 分钟表(scale=%d)为空：跳过夜间日增环，需先人工跑一次性回填 dataload --db %s minute-sync（--limit 500）",
				minuteSyncScale, dbLabel)
			opslog.OncePer("minute-sync-not-backfilled", 24*time.Hour, func() {
				opslog.Logf("research", "§MINUTE-K 分钟 K 表为空，夜间日增环已跳过（动量回放仍按日线 MACD 近似）：先跑 dataload minute-sync 回填")
			})
		}
	}
	// §M15 第一步：把步骤表展开为完整计划（不触库，纯计算）——计划下标即 chain_seq。
	// §多轮发现：expand discover_factors → variants 个变体任务；配对 backtest 仅放置一次，
	// 之后的显式/auto-inserted "backtest" 步骤跳过，避免重复回测。
	var plan []chainPlanItem
	variants := discoverVariants(cfg)
	backtestPlaced := false
	for _, step := range steps {
		switch step {
		case "discover_factors":
			for v := 0; v < variants; v++ {
				typ, payload, ok := discoverVariantPayload(cfg, today, v)
				if !ok {
					continue
				}
				plan = append(plan, chainPlanItem{typ: typ, step: fmt.Sprintf("discover_factors 变体#%d", v), payload: payload})
			}
			log.Printf("[scheduler] 多轮发现：discover_factors 展开为 %d 个变体任务（每变体 top_n 排他最优组合）", variants)
			if cfg.Nightly.BacktestEnabled {
				plan = append(plan, chainPlanItem{store.TaskBacktestNightly, "backtest(配对)", nightlyBacktestPayload(cfg, today)})
				backtestPlaced = true
				log.Printf("[scheduler] 夜间链追加配对 backtest（--since %s 回填多候选）", today)
			}
		case "backtest":
			if backtestPlaced {
				backtestPlaced = false
				continue // 已由 discover_factors 展开配对，跳过重复 backtest
			}
			typ, payload, ok := stepTask(step, cfg, today)
			if !ok {
				log.Printf("[scheduler] 未知夜间步骤 %q 跳过", step)
				continue
			}
			plan = append(plan, chainPlanItem{typ, step, payload})
		default:
			typ, payload, ok := stepTask(step, cfg, today)
			if !ok {
				log.Printf("[scheduler] 未知夜间步骤 %q 跳过", step)
				continue
			}
			plan = append(plan, chainPlanItem{typ, step, payload})
		}
	}
	// §M15 第二步：当日已占用序位（全状态：done/error/cancelled/挂起都算已投）——只补缺口。
	existing, err := db.ChainTaskSeqs(today)
	if err != nil {
		log.Printf("[scheduler] 查询当日夜链序位失败(%s): %v", today, err)
		return
	}
	covered, newly, failures := 0, 0, []string{}
	for i, it := range plan {
		if existing[i] > 0 {
			covered++
			continue
		}
		if err := s.enqueueChainStep(db, it, today, i); err != nil {
			failures = append(failures, it.step) // §M15 失败环显式记录，绝不中断其余环入队
			continue
		}
		newly++
	}
	if newly == 0 && len(failures) == 0 {
		return // 稳态路径：当日链全序位已就位（旧版 ChainHasTasks 短路职责由序位补缺取代）
	}
	// §M15 照常推进 Day（旧版入队中途 return 连 Day 都不推进）+ 半截留痕 chain_issued/total。
	s.mu.Lock()
	s.state.Day = today
	s.state.Done = false
	s.state.ChainTotal = len(plan)
	s.state.ChainIssued = covered + newly
	s.mu.Unlock()
	s.saveState()
	if len(failures) > 0 {
		log.Printf("[scheduler] §M15 夜间链 %s 本轮入队半截：%d/%d 已就位，缺额 %v——后续 tick 自动补投",
			today, covered+newly, len(plan), failures)
		// opslog 节流（半小时一条）：缺额持续存在时不刷屏，但每日巡检必留痕。
		opslog.OncePer("nightchain-gap:"+today, 30*time.Minute, func() {
			opslog.Logf("research", "§M15 夜间链 %s 入队半截 %d/%d，缺额 %v（自动补投中，持续失败需查队列库）",
				today, covered+newly, len(plan), failures)
		})
		return
	}
	if covered > 0 {
		log.Printf("[scheduler] §M15 夜间链 %s 缺额补投 %d 个任务完成，全链 %d/%d 就位", today, newly, covered+newly, len(plan))
		opslog.Logf("research", "§M15 夜间链 %s 缺额补投 %d 个，全链 %d/%d 就位", today, newly, covered+newly, len(plan))
		return
	}
	log.Printf("[scheduler] 夜间链 %s 已入队 %d 个 low 任务: %v", today, newly, steps)
	opslog.Logf("research", "夜间链 %s 入队 %d 个任务: %v", today, newly, steps)
}
