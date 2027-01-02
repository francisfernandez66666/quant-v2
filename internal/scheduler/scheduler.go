// Package scheduler 研究任务队列的唯一消费者（独立服务 quant-research 使用）。
//
// 子系统统一改造后的编排模型（详见 docs/RESEARCH_TASK_QUEUE_PLAN.md）：
//   - quant(API) 与夜间作业只把任务写入 trading.db 的 research_tasks 队列；
//     本服务是唯一出队执行者——单飞由架构保证，不再有第二个编排者；
//   - 交易时段硬门控（需求#4）：NightlyEligible 对一切任务生效（含手动 high）——
//     绝不进入 A 股活跃时段；盘后/休市归研究，无写死钟点；
//   - 优先级抢占（决策#1）：high 入队时若 low 在跑 → kill 当前子进程并标 preempted
//     （断点缓存有效，自动回队首续跑）；
//   - 资源治理（需求#5）：所有研究子进程继承本服务的 cgroup 限流
//     （quant-research.service：Nice=10 / CPUQuota=100% 单核 / MemoryHigh=700M /
//     IOSchedulingClass=idle / GOMAXPROCS=4 配合 CPUQuota=100% 单核），数据层统一窗口分块装配，不吃满机器。
//     【2026-08-26 勘误】注释曾写 GOMAXPROCS=1，与 deploy/quant-research.service 的 Environment=GOMAXPROCS=4 不符，已对齐；
//     实际语义=4 个 P 共享单核配额（parquet 解析并行需要），非单核单 P。
//
// research_state.json 仅作展示兼容（最近步骤结果、交易时段下载节流时间戳）；
// 任务断点状态已由队列表接管，跨重启天然恢复。
//
// English: sole consumer of the research task queue (standalone quant-research service).
// After the unified-subsystem refactor, quant(API) and the nightly chain only enqueue into
// research_tasks; this daemon is the single executor — single-flight is architectural. A hard
// session gate applies to every task including manual high-priority ones — never during A-share
// trading hours; trading days start post-close, non-trading days allow research all day. High-priority arrival kills a running low-priority child
// (preempted, auto-requeued). Children inherit this unit's cgroup caps so research never saturates
// the box.
package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/store"
)

// researchStart 夜间研究窗口起点（近 3 年，与既有 run_auto_research_full.sh 一致）。
const researchStart = "20230801"

// Scheduler 研究任务队列唯一执行器：30s tick 检查会话门控并驱动队列消费。
type Scheduler struct {
	cfgPath   string // config.json 路径
	dataDir   string // 数据目录（scheduler_status.json 落盘用）
	statePath string // research_state.json 路径（展示兼容状态）
	// nowFn 可注入时钟：测试用 setNow 替换。§flaky 修复——字段自身以 nowMu 保护，
	// 此前后台排水 goroutine（tryStartNext 自驱）与测试改写 s.now 存在数据竞争。
	nowMu sync.RWMutex // 保护 nowFn 与 nightBudgetUnit 的读写锁
	// flowGateNoted §MONEYFLOW-GATE 已打过"等待留痕"的任务键集合（taskID|reason）。
	// tick 每 30s 会重复命中同一原因，不去重就会把真正有用的日志埋掉
	// （与载体侧 _note_skip 按 (kind,reason) 去重带 count 同一取向）。
	flowGateNoted map[string]bool

	nowFn func() time.Time
	// nightBudgetUnit §TEST-SPEED 单夜预算"分钟数"换算真实时长的单位：生产恒 time.Minute，
	// 让位等行为的分钟口径一个字节不改；单测注入秒级把 ~65s 的真实等待压到亚秒级。
	// 与 nowFn 同受 nowMu 保护——runTask 在后台 goroutine 里读、测试主线程写，不能有数据竞争。
	nightBudgetUnit time.Duration

	mu            sync.Mutex          // 保护调度器状态的互斥锁
	baseCtx       context.Context     // 服务级上下文（退出时取消当前子进程）
	storeDB       *store.DB           // 队列表句柄（懒加载，进程内复用）
	storeReset    bool                // 启动恢复是否已执行（running→preempted）
	busy          bool                // 是否有任务子进程在跑（原 jobRunning）
	taskCancel    context.CancelFunc  // 当前任务取消函数（kill 用）
	curCmd        *exec.Cmd           // §修复 S3：当前子进程（整组击杀用，含孙进程）
	curTask       *store.ResearchTask // 当前运行任务
	preemptReq    bool                // 抢占请求（会话开始/禁用/high 到来）
	cancelReq     bool                // 用户取消请求（control=cancel 消费后置位）
	paused        bool                // 当前任务是否 SIGSTOP 暂停
	lastProgress  int64               // unix 秒，最近一次进度行（看门狗用）
	tradingDLBusy bool                // 交易时段 dataload 是否在跑（防重叠）
	// §513 §RUNTIME-CAL-TRADECAL：trade_cal 运行时日历注入的日级缓存键（跨日重载）。
	tradeCalDay string
	lastTrim    time.Time // 盘中内存释放最近一次执行时间（节流用）
	// failCool §失败重排队防自旋：taskID → 最近一次失败时间。失败任务自动回队尾，
	// 空队时会立即再次被取到——冷却期内不出队，避免快速失败的任务烧 CPU。
	failCool map[int64]time.Time // 任务失败冷却表（taskID → 最近失败时间）
	// §M14（2026-09-22）同因连败熔断告警回调（researchd 启动装配经 SetAlertFunc 注入）：
	// 任务被挂起为 failed_needs_attention 时高优告警一次；nil=静默（仅 opslog 留痕）。
	alertFn func(title, content string)
	// §M15 夜链入队测试缝：非 nil 时替代真实 EnqueueResearchTask（单测注入指定序位失败）。
	nightlyEnqueueOverride func(t *store.ResearchTask) (int64, error)
	// §0926E2E-15 tick panic 隔离累计计数（atomic 独立于 mu）：随 scheduler_status.json
	// 对外可见，opslog/服务日志各留现场——"服务活着但夜链不推进"可直接归因到轮次 panic 数。
	tickPanics atomic.Int64
	// §M14 留痕观察测试缝：非 nil 时收到每一次 recordStepState 的 (step, status, errMsg)。
	// 生产恒 nil；单测用它锁定熔断挂起 needs_attention 留痕确实落过状态上报——
	// LastStatus 是「最近一次覆盖式」全局字段，后台排水跑完任何下一个任务就会把它冲掉，
	// 直接快照断言属于时序竞态（同因连败挂起后 dataload 秒完即翻 done）。
	stepStateObserver func(step, status, errMsg string)
	state             stateFile // 展示兼容状态文件
}

// stateFile 展示兼容状态：交易时段下载节流时间戳 + 最近任务结果上报（前端可见）。
// English: display-compat state — intraday download throttle timestamp plus latest task outcome.
type stateFile struct {
	Day          string `json:"day"`                   // 最近入队的夜间链运行日 YYYYMMDD
	Done         bool   `json:"done"`                  // 该日链是否已全部完成
	LastDataload int64  `json:"last_dataload_ts"`      // 交易时段最近一次 dataload UnixNano（节流）
	LastStep     string `json:"last_step,omitempty"`   // 最近完成任务类型
	LastStatus   string `json:"last_status,omitempty"` // 最近状态：done/error/interrupted/paused
	LastError    string `json:"last_error,omitempty"`  // 最近一次错误信息
	LastAt       string `json:"last_at,omitempty"`     // 最近任务时间
	// §M15（2026-09-22）夜链半截留痕：当日链应入队序位总数 / 实际已入队数。
	// 入队中途失败不再早退（缺额由后续 tick 自动补投），issued<total 即半截可见，绝不静默。
	ChainIssued int `json:"chain_issued,omitempty"` // 当日夜链已入队任务数
	ChainTotal  int `json:"chain_total,omitempty"`  // 当日夜链应入队任务数
}

// New 创建调度器。cfgPath/statePath 为空时由 dataDir 推导。
func New(dataDir, cfgPath, statePath string) *Scheduler {
	if cfgPath == "" {
		cfgPath = filepath.Join(dataDir, "config.json")
	}
	if statePath == "" {
		statePath = filepath.Join(dataDir, "research_state.json")
	}
	return &Scheduler{
		cfgPath:         cfgPath,
		dataDir:         dataDir,
		statePath:       statePath,
		nowFn:           time.Now,
		nightBudgetUnit: time.Minute,
		failCool:        make(map[int64]time.Time),
	}
}

// nowTime 返回当前时间（可注入时钟，读侧经 nowMu 保护）。
// English: nowTime returns the (injectable) current time; reads are guarded by nowMu.
func (s *Scheduler) nowTime() time.Time {
	s.nowMu.RLock()
	defer s.nowMu.RUnlock()
	if s.nowFn == nil {
		return time.Now()
	}
	return s.nowFn()
}

// setNow 注入测试时钟（写侧经 nowMu 保护，消除与后台排水 goroutine 的数据竞争）。
// English: setNow injects a test clock (writes guarded by nowMu, racing no more with the
// self-drain goroutines).
func (s *Scheduler) setNow(f func() time.Time) {
	s.nowMu.Lock()
	defer s.nowMu.Unlock()
	s.nowFn = f
}

// nightBudgetUnitOf 返回"一预算分钟"对应的真实时长（读侧经 nowMu 保护）。
// 生产恒 time.Minute；零值兜底也是 time.Minute，避免零值 Scheduler 误用纳秒把任务秒杀。
func (s *Scheduler) nightBudgetUnitOf() time.Duration {
	s.nowMu.RLock()
	defer s.nowMu.RUnlock()
	if s.nightBudgetUnit <= 0 {
		return time.Minute
	}
	return s.nightBudgetUnit
}

// setNightBudgetUnit 仅测试注入：把预算分钟换成秒级，缩短让位腿的真实等待。
// 生产代码不得调用（生产路径 New() 初始化为 time.Minute，且无任何写入点）。
func (s *Scheduler) setNightBudgetUnit(d time.Duration) {
	s.nowMu.Lock()
	defer s.nowMu.Unlock()
	s.nightBudgetUnit = d
}

// SetAlertFunc §M14 注入告警通道（researchd 启动装配调用一次）：同因连败熔断挂起、
// 夜链半截等运维事件经此直达推送网关（ntfy/APK），传 nil 关闭。
// English: M14 installs the ops alert callback used by the same-cause breaker (nil disables).
func (s *Scheduler) SetAlertFunc(fn func(title, content string)) {
	s.mu.Lock()
	s.alertFn = fn
	s.mu.Unlock()
}

// Run 启动调度循环，直到 ctx 取消。
func (s *Scheduler) Run(ctx context.Context) {
	log.Printf("[scheduler] 研究调度器启动(队列模式): cfg=%s state=%s", s.cfgPath, s.statePath)
	s.mu.Lock()
	s.baseCtx = ctx
	s.mu.Unlock()
	s.loadState()
	// 注：storeDB 不随 Run 退出关闭——任务 runner 协程可能在 ctx 取消后仍需落终态；
	// researchd 为长驻进程，进程退出时由 OS 回收。
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	s.tick() // 启动立即检查一次（跨天/重启场景）
	for {
		select {
		case <-ctx.Done():
			s.preemptCurrent("服务退出")
			log.Printf("[scheduler] 研究调度器停止")
			return
		case <-ticker.C:
			s.tick()
		}
	}
}

// tick 单次调度检查入口（§0926E2E-15  panic 隔离壳）。
// 旧行为：tick 体内任一腿 panic 直接把 researchd 进程崩掉，唯一自愈是看门狗冷重启——
// 归因面上只剩"服务莫名重启"，panic 现场无日志、无审计行、无计数。
// 现行为：panic → 服务日志打全栈 + opslog 留一行审计 + tickPanics 计数（并随
// scheduler_status.json 快照对外可见）+ 有告警回调则高优报一次；本轮作废，
// 30s 后下一轮照常，调度循环不再被单次 panic 打死。
// English: §0926E2E-15 — tick is wrapped in recover: a panic is logged with stack, counted
// (opslog + status snapshot) and alerted instead of crashing the daemon; the 30s loop survives.
func (s *Scheduler) tick() {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		n := s.tickPanics.Add(1)
		log.Printf("[scheduler] §0926E2E-15 tick panic 已隔离（累计第 %d 次）：%v\n%s", n, r, debug.Stack())
		opslog.Logf("research", "§0926E2E-15 调度 tick panic 隔离 #%d：%v（本轮作废，下轮 30s 照常；全栈见服务日志）", n, r)
		s.mu.Lock()
		fn := s.alertFn
		s.mu.Unlock()
		if fn != nil {
			fn("调度 tick panic 隔离", fmt.Sprintf("第 %d 次 tick panic 已隔离，进程未退出；原因：%v。请查服务日志栈与 opslog。", n, r))
		}
	}()
	s.tickInner()
}

// tickInner 调度检查真实主体（原 tick 函数体，§0926E2E-15 收进隔离壳之下，逻辑零改动）。
// 每次检查结束都写一份可见性快照（scheduler_status.json），让前端/API 能直接回答
// "为何卡排队"，不再依赖翻 researchd 原始日志。English: every tick also writes a
// visibility snapshot so the UI can explain why tasks are queued without server logs.
func (s *Scheduler) tickInner() {
	cfg := config.LoadSchedulerConfig(s.cfgPath)
	// §数据源路由装配（热生效，§HITHINK_DATA_SOURCE_PLAN + §ADJ P0-A 三轮补强）：
	// primary_source=hithink 时回测取数优先 ths_ 表；复权门禁独立开关——两者都通过前
	// 引擎不会混合两套复权体系。写入口统一为 store.ConfigureSource（路由变量已不导出）。
	store.ConfigureSource(cfg.PrimarySource, cfg.ThsFactorsReady)
	// §514：盒端 K 线主源四键每 tick 同步（与 ConfigureSource 同一条装配链，热生效）。
	store.ConfigureKlineSource(cfg.KlineSource, cfg.KlineFallback, cfg.KlineRequireAudit, cfg.KlineSourceScope)
	// §513：每 tick 把 trade_cal 推导的非周末休市日注入运行时日历（日级缓存；失败告警不影响 tick）。
	s.maybeLoadTradeCal(cfg)
	now := s.nowTime()
	if !cfg.Enabled {
		s.preemptCurrent("调度器已禁用")
		s.writeStatus(cfg, now)
		return
	}
	if data.IsTradingWindow(now) {
		// §MUTUAL-BACKOFF-20261112（owner 更正 11-09「全天研究」裁决）：quant 与 research
		// 恢复按交易时段互相退避——盘中 research 一律停摆并抢占在跑任务，把 CPU/IO 让给
		// quant 的新闻归因流水线与近实时打分；盘后/休市 quant 打分循环休眠，research 才出队。
		// all_day_research 不再作为绕过退避的开关（11-12 现网：白天研究抢占资源、
		// research_tasks 积压 63 条 queued、云端前端加载变慢）。
		// English: restore mutual session backoff — during trading windows research stands down
		// (preempt the running child); after-hours quant hibernates and research dequeues.
		// 交易日交易窗口：终止遗留任务（标 preempted 次日自动续跑）+ 内存治理 + 增量下载（只下载不研究）
		s.preemptCurrent("交易时段开始")
		s.trimInSession(cfg, now)
		s.maybeTradingDataload(cfg, now)
		s.writeStatus(cfg, now)
		return
	}
	s.workerTick(cfg, now)
	s.writeStatus(cfg, now)
}

// SchedulerStatus 调度可见性快照（落 scheduler_status.json）：前端/API 据此展示"为何卡排队"，
// 不再依赖翻 researchd 原始日志。English: visibility snapshot — lets the UI explain why tasks
// are queued (disabled / trading window / memory gate / busy / empty) without server logs.
type SchedulerStatus struct {
	Ts              int64  `json:"ts"`                  // 快照时间戳（unix 秒）
	Enabled         bool   `json:"enabled"`             // 调度器是否启用
	BeijingNow      string `json:"beijing_now"`         // 北京时间（用于核对交易时段）
	InTradingWindow bool   `json:"in_trading_window"`   // 当前是否处于交易窗口（9:15-15:00）
	NightlyEligible bool   `json:"nightly_eligible"`    // 是否处于可研究时段（盘后/休市）
	MemAvailMB      int    `json:"mem_avail_mb"`        // 系统可用内存（MB，-1=无法读取）
	MemGateOpen     bool   `json:"mem_gate_open"`       // 内存闸门是否放行
	Busy            bool   `json:"busy"`                // 是否有任务在跑（唯一槽位占用）
	BusyTask        string `json:"busy_task,omitempty"` // 当前运行任务（#id(type)）
	Reason          string `json:"reason"`              // 人类可读的"当前为何未出队"原因
	// §0926E2E-15：tick panic 累计隔离次数（0 时整字段省略，不给既有消费方加噪声）。
	TickPanics int64 `json:"tick_panics,omitempty"`
	// §MONEYFLOW-GATE 2026-11-28（档 3b）：夜间链是否在等当日个股资金流采集标记。
	// 三键全部 omitempty——旧前端/旧读数消费方看不到新键时行为不变。
	MoneyflowGateOn     bool   `json:"moneyflow_gate_on,omitempty"`
	MoneyflowMarkerDay  string `json:"moneyflow_marker_day,omitempty"`
	MoneyflowMarkerStat string `json:"moneyflow_marker_status,omitempty"`
}

// writeStatus 把调度可见性快照落盘（scheduler_status.json），供 quant API 读取后前端展示。
// 综合 enabled / 交易窗口 / 内存闸门 / 槽位占用 / 队列是否为空，给出唯一的可执行结论。
// English: writes the visibility snapshot so the UI can state exactly why nothing is dequeuing.
func (s *Scheduler) writeStatus(cfg config.SchedulerConfig, now time.Time) {
	mem := readMemAvailableMB()
	s.mu.Lock()
	busy := s.busy
	busyTask := ""
	if s.curTask != nil {
		busyTask = fmt.Sprintf("#%d(%s)", s.curTask.ID, s.curTask.Type)
	}
	s.mu.Unlock()
	st := SchedulerStatus{
		Ts:              now.Unix(),
		Enabled:         cfg.Enabled,
		BeijingNow:      cntime.In(now).Format("2006-01-02 15:04:05"),
		InTradingWindow: data.IsTradingWindow(now),
		// §MUTUAL-BACKOFF-20261112：快照如实反映退避状态——盘中恒为 false，
		// 前端要能显示「当前为交易时段，研究让路给 quant」。
		NightlyEligible: !data.IsTradingWindow(now),
		MemAvailMB:      mem,
		MemGateOpen:     memGateOpen(cfg),
		Busy:            busy,
		BusyTask:        busyTask,
		TickPanics:      s.tickPanics.Load(), // §0926E2E-15 panic 隔离计数随快照对外可见
	}
	// §MONEYFLOW-GATE：采集闸状态随快照出门（前端与运维都要能看到"研究是被这道闸压着"，
	// 而不是"调度器卡住了"——两者处置完全不同：前者等半小时，后者查进程）。
	st.MoneyflowGateOn = cfg.MoneyflowGateOn()
	if run, ok := readMoneyflowRun(dirOfDB(cfg)); ok {
		st.MoneyflowMarkerDay = run.Day
		st.MoneyflowMarkerStat = runMarkerStatus(run, ok)
	}
	switch {
	case !cfg.Enabled:
		st.Reason = "调度器已禁用(enabled=false)：请检查 config.json 的 rules.scheduler.enabled"
	case data.IsTradingWindow(now):
		st.Reason = "当前为交易时段(9:15-15:00)，研究按 §MUTUAL-BACKOFF 让路给 quant"
	case busy:
		st.Reason = "正在执行任务 " + busyTask + "（唯一槽位占用中）"
	case !st.MemGateOpen:
		thresh := cfg.MinFreeMemMB
		if thresh <= 0 {
			thresh = memGateDefaultMB
		}
		st.Reason = fmt.Sprintf("内存闸门拦截：MemAvailable=%dMB < %dMB，任务留队等待", mem, thresh)
	default:
		// 其余情况：开库看队列是否有可出队任务（区分"队列为空"与"异常未认领"）。
		if db := s.openStore(cfg); db != nil {
			if t, err := db.DequeueHighestTask(); err == nil && t != nil {
				// §MONEYFLOW-GATE：队首是"吃资金流的步骤"且当日标记没到 ⇒ 如实报"在等采集"，
				// 而不是"可出队"（后者会让人以为调度器坏了，实际是这道新闸在起作用）。
				if allow, gateReason := s.flowGateAllows(t, cfg, now); !allow {
					st.Reason = fmt.Sprintf("等个股资金流采集完成（队首 #%d(%s)：%s；过 %s 兜底时限后自动放行）",
						t.ID, t.Type, gateReason, config.MoneyflowGateGraceHHMM)
				} else {
					st.Reason = "可出队（队列有任务待执行）"
				}
			} else {
				st.Reason = "队列为空（无可执行任务）"
			}
		} else {
			st.Reason = "队列状态未知（打开队列表失败）"
		}
	}
	raw, _ := json.MarshalIndent(st, "", "  ")
	if s.dataDir != "" {
		_ = data.AtomicWrite(filepath.Join(s.dataDir, "scheduler_status.json"), raw, 0644)
	}
}

// trimInSession 盘中内存治理：活跃时段对 researchd 自身 GC+FreeOSMemory 归还堆内存。
// （旧 killOrphanResearch pkill 已删——worker 独占子进程后无孤儿概念。）
// English: in-session memory governance — GC+FreeOSMemory on the daemon itself on a throttled cadence;
// the legacy pkill orphan-sweeper is gone since the worker exclusively owns children now.
func (s *Scheduler) trimInSession(cfg config.SchedulerConfig, now time.Time) {
	interval := time.Duration(cfg.TrimIntervalMin) * time.Minute
	if interval <= 0 {
		interval = 15 * time.Minute
	}
	s.mu.Lock()
	due := now.Sub(s.lastTrim) >= interval
	if due {
		s.lastTrim = now
	}
	s.mu.Unlock()
	if due {
		runtime.GC()
		debug.FreeOSMemory()
		log.Printf("[scheduler] 盘中内存释放完成 (trim_interval_min=%d)", cfg.TrimIntervalMin)
	}
}

// maybeTradingDataload 交易时段按间隔跑 dataload daily（仅增量下载，绝不研究/回测）。
// 后台 goroutine 执行，不阻塞 30s 调度 tick；服务退出时随 baseCtx 一并终止。
func (s *Scheduler) maybeTradingDataload(cfg config.SchedulerConfig, now time.Time) {
	if !cfg.DataloadDuringTrade.Enabled {
		return
	}
	s.mu.Lock()
	if s.tradingDLBusy {
		s.mu.Unlock()
		return
	}
	last := s.state.LastDataload
	s.mu.Unlock()
	var lastT time.Time
	if last > 0 {
		lastT = time.Unix(0, last)
	}
	if !TradingDataloadDue(now, lastT, cfg) {
		return
	}
	s.mu.Lock()
	s.state.LastDataload = now.UnixNano()
	s.tradingDLBusy = true
	ctx := s.baseCtx
	if ctx == nil {
		ctx = context.Background() // 防御：直接调用 tick 的测试场景
	}
	s.mu.Unlock()
	s.saveState()
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[scheduler] 交易时段 dataload panic: %v", r)
			}
			s.mu.Lock()
			s.tradingDLBusy = false
			s.mu.Unlock()
		}()
		if err := s.execDataload(ctx, cfg, now); err != nil && ctx.Err() == nil {
			log.Printf("[scheduler] 交易时段 dataload 失败: %v", err)
		}
	}()
}

// loadState 从磁盘加载幂等状态（损坏/缺失则用零值）。
func (s *Scheduler) loadState() {
	raw, err := os.ReadFile(s.statePath)
	if err != nil {
		return
	}
	if err := json.Unmarshal(raw, &s.state); err != nil {
		log.Printf("[scheduler] 状态解析失败(重置): %v", err)
		s.state = stateFile{}
	}
}

// saveState 持久化状态（展示兼容字段落盘）。
func (s *Scheduler) saveState() {
	s.mu.Lock()
	raw, err := json.MarshalIndent(s.state, "", "  ")
	s.mu.Unlock()
	if err != nil {
		log.Printf("[scheduler] 状态序列化失败: %v", err)
		return
	}
	if err := data.AtomicWrite(s.statePath, raw, 0644); err != nil { // §W3-c 原子写收口
		log.Printf("[scheduler] 状态写入失败: %v", err)
	}
}

// lineLogger 把子进程 stdout/stderr 逐行带前缀转 log。
type lineLogger struct {
	prefix string
	buf    []byte
}

// Write 实现 io.Writer：把子进程输出按行拆分、带前缀转写进服务日志
// （journalctl -u quant-research 可见，排障与 verify_nightly.sh 巡检依赖）。
func (w *lineLogger) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		line := w.buf[:i]
		w.buf = w.buf[i+1:]
		if len(line) > 0 {
			log.Printf("%s%s", w.prefix, line)
		}
	}
	return len(p), nil
}

// flush 兜底打印剩余无换行内容（Run 结束/测试用）。
func (w *lineLogger) flush() {
	if len(w.buf) > 0 {
		log.Printf("%s%s", w.prefix, w.buf)
		w.buf = nil
	}
}

// defaultDB 返回研究库默认路径：QUANT_DATA_DIR 优先，否则 ~/.quant-trading-v2。
func defaultDB() string {
	if d := os.Getenv("QUANT_DATA_DIR"); d != "" {
		return filepath.Join(d, "trading.db")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".quant-trading-v2", "trading.db")
}

// cleanupTaskLogs §P1-12 任务日志轮转：删除 dir 中修改时间早于 maxAge 的 task_*.log 文件，
// 防止调度器长期运行后 task_logs 无限膨胀占满磁盘。dir 不存在时安全跳过。
// English: P1-12 rotates task logs — removes task_*.log files whose mtime is older than maxAge so the
// long-running scheduler never fills the disk. A missing dir is a no-op.
func cleanupTaskLogs(dir string, maxAge time.Duration) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "task_") || !strings.HasSuffix(name, ".log") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				log.Printf("[scheduler] 清理过期任务日志失败 %s: %v", name, err)
			} else {
				log.Printf("[scheduler] 已清理过期任务日志 %s", name)
			}
		}
	}
}

// resolveBin 解析二进制路径：绝对/相对路径直接用，裸名先 PATH 再回退 researchd 同目录。
func (s *Scheduler) resolveBin(name string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("二进制路径为空")
	}
	if strings.ContainsRune(name, os.PathSeparator) {
		if _, err := os.Stat(name); err != nil {
			return "", fmt.Errorf("二进制不存在: %s (%v)", name, err)
		}
		return name, nil
	}
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	if self, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(self), name)
		if _, err := os.Stat(cand); err == nil {
			return cand, nil
		}
	}
	return "", fmt.Errorf("找不到二进制 %s（配置 scheduler.research_bin / dataload_bin）", name)
}

// dirOfDB 返回研究库所在目录作为子进程工作目录（研究输出默认落库旁）。
func dirOfDB(cfg config.SchedulerConfig) string {
	if cfg.DB == "" {
		return ""
	}
	return filepath.Dir(cfg.DB)
}

// NightlyEligible 纯函数：当前时刻是否允许执行任何研究任务（含手动 high）。
// 门控完全由系统会话模型驱动（data.CurrentSession），不含任何写死钟点：
//   - 盘前/上午盘/午前/下午盘 → 禁止（这段时间归 quant：新闻归因流水线 + 近实时打分）
//   - 盘后(15:00 收盘后)/休市(周末·节假日·凌晨) → 允许
//
// §MUTUAL-BACKOFF-20261112（owner 更正）：11-09 曾以「下单链外迁」为由加
// cfg.AllDayResearch 全天放行、关掉 quant↔research 互相退避；11-12 现网实证白天
// 研究抢占 2 核 4G 小机资源（research_tasks 积压 63 条 queued、云端前端加载变慢），
// 故撤销该短路，恢复双向退避：
//
//	盘中 → research 停摆（本函数 false + tick 抢占在跑任务），quant 保持 5s 近实时；
//	盘后/休市 → quant 打分循环休眠，research 出队跑完整夜间链。
//
// 内存闸门（MinFreeMemMB）不在此函数，内存不足仍留队，不会挤爆机器。
//
// 与 quant 自身的时段判断共用同一谓词集合，两边永远一致，不会出现"日历说休市、
// 时钟却拦着"的错位。cfg 参数保留以兼容调用方与测试（门控不再消费钟点配置，
// Nightly.StartHHMM / WeekendStartHHMM 与 AllDayResearch 均已废弃）。
// English: gate driven purely by the session model — blocked during premarket/trading windows
// (quant owns those), allowed after close and on closed days. The 11-09 all-day bypass is
// retired; quant hibernates off-hours so research gets the box.
func NightlyEligible(now time.Time, cfg config.SchedulerConfig) bool {
	// §MUTUAL-BACKOFF-20261112：11-09 加的 `cfg.AllDayResearch → return true` 短路已撤销。
	// owner 更正：要的就是 quant↔research 按交易时段互相退避，不允许配置把它整条关掉。
	// cfg 参数保留以兼容调用方与既有测试（门控不消费钟点/开关配置）。
	// §统一口径（用户约定）：交易日交易窗口（9:15~收盘）禁止，其余全放行。
	// §W4-a 盘前门（GAP-20260826）：补拦 8:30~9:15 盘前段——该时段是 quant 新闻归因
	// LLM 流水线"跑完即排"的冲刺期，恰是资源最紧张时刻；此前文档声称 8:30 自动终止
	// 遗留作业但实现只拦 9:15 起的窗口，形成竞争敞口。现以 CurrentSession 精确覆盖。
	// English: §W4-a premarket gate — also block the 8:30–9:15 premarket session, closing the
	// documented-but-unimplemented window that competed with quant's morning sprint.
	if data.CurrentSession(now) == data.SessionPreMarket {
		return false
	}
	return !data.IsTradingWindow(now)
}

// TradingDataloadDue 纯函数：交易时段是否应触发一轮增量下载（按间隔节流）。
func TradingDataloadDue(now time.Time, last time.Time, cfg config.SchedulerConfig) bool {
	if !cfg.DataloadDuringTrade.Enabled {
		return false
	}
	if !data.IsActiveSession(now) {
		return false
	}
	interval := cfg.DataloadDuringTrade.IntervalMinutes
	if interval <= 0 {
		interval = 30
	}
	if last.IsZero() {
		return true
	}
	return now.Sub(last) >= time.Duration(interval)*time.Minute
}
