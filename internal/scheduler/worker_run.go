// worker_run.go：自 worker.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package scheduler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/store"
)

// runTask 执行单个队列任务子进程：进度逐行解析回写、控制标志轮询（pause/resume/cancel）、
// 高优先级任务的进度停滞看门狗（15 分钟无进展 kill 置 error；低优先级沿用单步硬超时）、
// 终态落库 + 链收尾（AbortOnError 取消同链后续 / 链排空置 Done）。
// English: runs one queued task — streams and parses output into progress, polls control flags,
// stall-watchdogs only high-priority tasks (lows rely on the per-step hard timeout), lands terminal
// state, then handles chain bookkeeping (AbortOnError sibling cancellation / chain-drained Done).
func (s *Scheduler) runTask(db *store.DB, cfg config.SchedulerConfig, tk store.ResearchTask) {
	defer func() {
		if r := recover(); r != nil {
			// §S2 修复：panic 后任务此前永远停留 running（直到进程重启才被捞回），
			// 期间夜间链 Done 永不置位。现落失败重排队终态并走链收尾。
			log.Printf("[scheduler] 任务 #%d panic: %v\n%s", tk.ID, r, stackTrace())
			errMsg := fmt.Sprintf("worker panic: %v", r)
			if e := db.RequeueFailedTask(tk.ID, errMsg); e != nil {
				log.Printf("[scheduler] 任务 #%d panic 后回队落库失败: %v", tk.ID, e)
			}
			s.noteFailure(tk.ID)
			s.finishTask(db, cfg, &tk, store.TaskError, errMsg)
			s.notifyRequeueBreaker(db, &tk) // §M14 熔断挂起检测（留痕+告警；置于链收尾后，覆盖展示态为 needs_attention）
		}
		s.mu.Lock()
		s.busy = false
		s.taskCancel = nil
		s.curTask = nil
		s.curCmd = nil // §修复 S3：清空当前子进程引用
		s.paused = false
		s.mu.Unlock()
		// 自驱排水：本任务终态落库后立即尝试下一个（不依赖 30s tick）。
		s.tryStartNext(db, cfg)
	}()
	// preemptReq/cancelReq/paused 已在 tryStartNext 预占时清零；此处不重复复位，
	// 避免抹掉"预占到启动之间"到达的抢占请求（竞态窗口）。
	base := func() context.Context {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.baseCtx == nil {
			return context.Background()
		}
		return s.baseCtx
	}()
	log.Printf("[scheduler] 任务 #%d(%s prio=%s ref=%d chain=%s/%d) 启动",
		tk.ID, tk.Type, tk.Priority, tk.RefID, tk.ChainDay, tk.ChainSeq)
	opslog.Logf("research", "任务 #%d(%s) 启动 prio=%s chain=%s/%d", tk.ID, tk.Type, tk.Priority, tk.ChainDay, tk.ChainSeq)

	// §失败重排队：失败不再落 error 终态——回队尾（requeue_seq 尾键沉底），不设重试上限
	// （瞬态失败此设计正确）；§M14 连败熔断兜底确定性失败（参数非法/数据必缺/缺二进制）。
	// §NIGHTCAP（2026-10-14）口径归一：连败计数**不再比对错误指纹**——超时与被抢占两条
	// 文案天然交替时旧实现每轮把 streak 洗回 1（现网 #416 空烧六夜的成因之一），现改成
	// 「连着 ConsecutiveFailLimit 次没跑成」即挂起；error 指纹列只作展示归因。
	// error 列保留最后失败原因。冷却窗防快速失败自旋。
	fail := func(errMsg string) {
		log.Printf("[scheduler] 任务 #%d(%s) 失败→回队尾重试: %s", tk.ID, tk.Type, errMsg)
		opslog.Logf("research", "任务 #%d(%s) 失败回队重试: %s", tk.ID, tk.Type, errMsg)
		_ = db.RequeueFailedTask(tk.ID, errMsg)
		s.noteFailure(tk.ID)
		s.finishTask(db, cfg, &tk, store.TaskError, errMsg)
		s.notifyRequeueBreaker(db, &tk) // §M14 熔断挂起检测（置于链收尾后，见其注释）
	}

	// 重活一律交给子进程：先解析该任务类型对应的可执行文件与参数，解析失败（如缺二进制、
	// 缺配置）直接走 fail 回队尾；再给本次执行套上步骤超时，未配置时兜底 90 分钟。
	bin, args, err := s.taskCommand(cfg, &tk)
	if err != nil {
		fail(err.Error())
		return
	}
	noTimeLimit := noTimeLimitBacktest(tk.Type, s.nowTime(), cfg)
	if noTimeLimit {
		log.Printf("[scheduler] 任务 #%d(%s) 非交易时段回测：按 owner 裁决不设执行时间上限（停滞看门狗保留）", tk.ID, tk.Type)
	}
	timeout := time.Duration(cfg.StepTimeoutMin) * time.Minute
	if timeout <= 0 {
		timeout = 90 * time.Minute
	}
	// §质控全量回放超时加固：library_replay 已从 maxstocks=300 改为全池（maxstocks=0）质控池，
	// 全市场数千标的 × 全库规则回放合法耗时可达数小时——无论 step_timeout_min 配置为何值，
	// TaskBacktestStrategy 类任务一律至少放宽至 6h（过程持续有"回测进度 xx%"输出，不会误判停滞）。
	// English: full-market quality-screened replays legitimately take hours — always give
	// TaskBacktestStrategy at least a 6h budget regardless of the configured per-step timeout;
	// steady "回测进度 xx%" output means this can't mask a stall.
	if tk.Type == store.TaskBacktestStrategy && timeout < 6*time.Hour {
		timeout = 6 * time.Hour
	}
	// §NIGHTCAP（2026-10-14）单夜预算截断：低优先级任务的**本次实际可跑时长**取
	// min(单步超时, 本夜剩余预算)。低优先级链任务再也吃不光整夜——到点子进程被杀，
	// 终态走"让位"而不是"失败"（budgetCapped 标记在下面终态判定里分流）：
	// progress/断点缓存保留，defer_day 写下一夜，两把熔断账都不动。
	// §NO-TIME-LIMIT-BACKTEST：非交易时段的回测类任务整段跳过——owner 裁决回测跑完才有数据基础。
	// English: §NIGHTCAP caps the *effective* per-run duration at the remaining night budget
	// for low-priority tasks; the terminal-state router treats an expiry of that budget as a
	// planned yield, not a failure.
	budgetCapped := false
	if !noTimeLimit && tk.Priority == "low" {
		if capMin := nightCapMinutes(cfg); capMin > 0 {
			today := cntime.DayCompactOf(s.nowTime())
			if left := store.NightBudgetLeftMin(tk.NightUsedMin, tk.NightDay, today, capMin); left >= 0 {
				// §TEST-SPEED：预算分钟→真实时长经可注入单位换算。生产恒 time.Minute（分钟口径不变），
				// 单测注入秒级把让位腿从 ~65s 压到亚秒级；单位只影响这条 timeout，不动夜账分钟记账。
				if budget := time.Duration(left) * s.nightBudgetUnitOf(); budget < timeout {
					timeout = budget
					budgetCapped = true
				}
			}
		}
	}
	// 无时限回测用 WithCancel 而非超时 context：WithTimeout 即便塞进极大 Duration 也仍是
	// 「时间限制」，且会污染终态判定（deadline exceeded 被当成超时）。
	var runCtx context.Context
	var cancel context.CancelFunc
	if noTimeLimit {
		runCtx, cancel = context.WithCancel(base)
	} else {
		runCtx, cancel = context.WithTimeout(base, timeout)
	}
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, args...)
	cmd.Dir = dirOfDB(cfg)
	// §PRECALC（2026-11-11 owner）：前台配置的同花顺 key 注入子进程环境——
	// hithink-sync / dataload 等子命令按既有语义读取该变量；空=不注入。
	if cfg.HithinkKey != "" {
		cmd.Env = append(os.Environ(), "HITHINK_FINANCE_API_KEY="+cfg.HithinkKey)
	}
	// §S1 孤儿防护：独立进程组 + Linux Pdeathsig（父死内核杀子），抢占/超时整组击杀
	configureSysProcAttr(cmd)

	// 输出文件化（架构修复，根除管道死锁）：子进程 stdout/stderr 直写每任务日志文件。
	// 旧"StdoutPipe+扫描协程"链路一旦消费端停摆（journald 抖动/诊断性 QUIT 巨量输出），
	// 64KB 管道灌满 → 子进程冻结在 write → 零进度 → 看门狗误杀（#16 实录）。
	// 写文件永不阻塞；worker 以尾随方式增量解析进度，完整日志同时留存排障。
	// English: file-based output — the child writes to a per-task log file (never blocks), and the
	// worker tails it incrementally for progress parsing; full log kept on disk for debugging.
	logDir := filepath.Join(filepath.Dir(func() string {
		p := cfg.DB
		if p == "" {
			p = defaultDB()
		}
		return p
	}()), "task_logs")
	_ = os.MkdirAll(logDir, 0o755)
	// §P1-12 任务日志轮转：每次建任务前清理 30 天前的日志，避免 task_logs 无限膨胀占满磁盘。
	cleanupTaskLogs(logDir, 30*24*time.Hour)
	logPath := filepath.Join(logDir, fmt.Sprintf("task_%d.log", tk.ID))
	_ = os.Remove(logPath) // §P1-12 先清掉同名旧日志（若重跑同 ID），避免与轮转清理/续跑混淆
	lf, lerr := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if lerr != nil {
		fail("创建任务日志失败: " + lerr.Error())
		return
	}
	defer lf.Close()
	cmd.Stdout = lf
	cmd.Stderr = lf

	if err := cmd.Start(); err != nil {
		// §停机语义修正：调度器停止（ctx 取消）导致的启动失败落 preempted 断点续跑，
		// 而不是 error 终态——否则每次 systemctl restart 都会把排队任务打成永久错误
		// （2026-08-23 实录：restart 后 #35 落 error 需手工回队）。
		if base.Err() != nil || errors.Is(err, context.Canceled) {
			errMsg := "调度器停止，断点续跑"
			log.Printf("[scheduler] 任务 #%d 启动被停机打断 → preempted", tk.ID)
			opslog.Logf("research", "任务 #%d 启动被停机打断 → preempted", tk.ID)
			s.finishTask(db, cfg, &tk, store.TaskPreempted, errMsg)
			return
		}
		fail("启动子进程失败: " + err.Error())
		return
	}
	s.mu.Lock()
	s.taskCancel = cancel
	s.curCmd = cmd // §修复 S3：记录当前子进程，抢占时整组击杀含孙进程
	pendingPreempt := s.preemptReq
	s.mu.Unlock()
	if pendingPreempt {
		// 预占到启动之间到达的抢占请求：子进程已就绪，立即补杀。
		cancel()
	}

	// 输出收集 + 进度解析：尾随任务日志文件（2s 周期，断行缓存跨读拼接）
	var rs struct {
		mu       sync.Mutex
		out      bytes.Buffer
		progress string
		off      int64
		carry    string
	}
	handleLine := func(line string) {
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			return
		}
		rs.mu.Lock()
		rs.out.WriteString(line)
		rs.out.WriteString("\n")
		rs.mu.Unlock()
		log.Printf("[task#%d:%s] %s", tk.ID, tk.Type, line)
		if m := taskProgressRe.FindStringSubmatch(line); len(m) == 2 {
			rs.mu.Lock()
			rs.progress = m[1] + "%"
			rs.mu.Unlock()
			s.mu.Lock()
			s.lastProgress = time.Now().Unix()
			s.mu.Unlock()
			_ = db.UpdateTaskRunState(tk.ID, store.TaskRunning, m[1]+"%", 0, "", "")
		}
	}
	tailFile := func() {
		lr, err := os.Open(logPath)
		if err != nil {
			return
		}
		defer lr.Close()
		rs.mu.Lock()
		off := rs.off
		rs.mu.Unlock()
		st, serr := lr.Stat()
		if serr != nil || st.Size() <= off {
			return
		}
		if _, err := lr.Seek(off, 0); err != nil {
			return
		}
		data := make([]byte, st.Size()-off)
		n, _ := io.ReadFull(lr, data)
		chunk := rs.carry + string(data[:n])
		lines := strings.Split(chunk, "\n")
		rs.mu.Lock()
		rs.carry = lines[len(lines)-1]
		rs.off += int64(n)
		rs.mu.Unlock()
		for _, ln := range lines[:len(lines)-1] {
			handleLine(ln)
		}
	}
	tailStop := make(chan struct{})
	tailDone := make(chan struct{})
	go func() {
		defer close(tailDone)
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-tailStop:
				// 收尾模式：持续读文件至 EOF 稳定（无新增长且偏移不变）才退出。
				tailFile() // 收尾冲刷最后一段（含无换行的尾部）
				for {      // 持续读到 EOF 稳定，确保汇总数据完整
					rs.mu.Lock()
					off := rs.off
					beforeOut := rs.out.Len()
					rs.mu.Unlock()
					st, serr := os.Stat(logPath)
					if serr != nil || st.Size() <= int64(off) {
						return
					}
					tailFile()
					rs.mu.Lock()
					afterOut := rs.out.Len()
					rs.mu.Unlock()
					if afterOut == beforeOut && rs.off == off {
						return
					}
				}
			case <-t.C:
				tailFile()
			}
		}
	}()

	// 控制标志轮询（~2s）：API 只写 control 列，这里消费并转成进程信号。
	quit := make(chan struct{})
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-quit:
				return
			case <-runCtx.Done():
				return
			case <-t.C:
			}
			// §运行时熔断：任务跑着跑着把系统内存吃到危急线（如夜间排水撞上其他占用）
			// ——主动抢占自己落 preempted，断点续跑；绝不拖垮 SSH/caddy/quant。
			// 阈值=总闸一半（默认200MB）：入口闸放行后环境恶化时这里是最后一道防线。
			// §W4-b 运行时熔断阈值从配置派生：入口闸 min_free_mem_mb 可配，
			// 最后防线取其一半（默认 400/2=200 与旧行为一致），不再与入口闸脱钩。
			floorSrc := cfg.MinFreeMemMB // §W4-b：与入口闸同一配置源（外层 tick 持有 cfg）
			if floorSrc <= 0 {
				floorSrc = memGateDefaultMB
			}
			runtimeFloor := floorSrc / 2
			if av := readMemAvailableMB(); av >= 0 && av < runtimeFloor {
				log.Printf("[scheduler] 运行时熔断：MemAvailable=%dMB < %dMB，抢占当前任务 #%d(%s) 留队续跑",
					av, runtimeFloor, tk.ID, tk.Type)
				opslog.Logf("research", "运行时熔断抢占 #%d(%s) MemAvailable=%dMB<%dMB", tk.ID, tk.Type, av, runtimeFloor)
				s.preemptCurrent("系统内存危急(运行时熔断)")
			}
			// 消费任务控制指令：暂停/恢复/取消三种状态机切换。
			c, err := db.ConsumeTaskControl(tk.ID)
			if err != nil || c == "" {
				continue
			}
			switch c {
			case store.ControlPause:
				s.mu.Lock()
				paused := s.paused
				s.mu.Unlock()
				if !paused && cmd.Process != nil {
					pauseProcess(cmd)
					s.mu.Lock()
					s.paused = true
					s.mu.Unlock()
					rs.mu.Lock()
					pg := rs.progress
					rs.mu.Unlock()
					_ = db.UpdateTaskRunState(tk.ID, store.TaskPaused, pg, 0, "", "")
				}
			case store.ControlResume:
				s.mu.Lock()
				paused := s.paused
				if !paused {
					s.mu.Unlock()
					continue
				}
				s.paused = false
				s.lastProgress = time.Now().Unix()
				s.mu.Unlock()
				if cmd.Process != nil {
					resumeProcess(cmd)
				}
				rs.mu.Lock()
				pg := rs.progress
				rs.mu.Unlock()
				_ = db.UpdateTaskRunState(tk.ID, store.TaskRunning, pg, 0, "", "")
			case store.ControlCancel:
				s.mu.Lock()
				s.cancelReq = true
				s.mu.Unlock()
				killProcessGroup(cmd)
			}
		}
	}()

	// 看门狗：所有「已对齐进度协议」的任务启用进度停滞保护，避免单个卡死任务长期霸占
	// 唯一 busy 槽、饿死整条队列（"一直卡排队"根因之一：低优先级夜间/战法库回放任务挂死时，
	// 旧逻辑仅高优先级有看门狗，低优先级只能等单步硬超时(90min~3h)才被回收，期间全队停滞）。
	// 高优先级手动任务更敏感（30min）；低优先级夜间任务放宽至单步硬超时的 2/3
	// （默认 90min 超时→60min；战法库回放 3h→120min）。
	// 仅对已对齐进度协议（回测进度/发现进度/参数优化进度）的类型启用——其余类型
	// （dataload/sector_rebuild/list 等）未输出匹配进度行，仍靠单步硬超时兜底，避免误杀健康长任务。
	// English: stall watchdog now covers progress-emitting tasks of any priority, so a hung task
	// cannot starve the single-slot queue; types without a matching progress protocol keep relying
	// on the per-step hard timeout instead.
	watchTypes := map[string]bool{
		store.TaskBacktestCandidate: true, store.TaskBacktestNightly: true,
		store.TaskBacktestStrategy: true, // library 回放 emit 回测进度；optimize 经 sweep 输出"参数优化进度"
		store.TaskDiscoverFactors:  true, store.TaskDiscoverPatterns: true,
	}
	stallSecs := 30 * 60
	if noTimeLimit {
		// 无时限不等于无护栏：仍留 6h 停滞看门狗，真卡死的任务不能永久霸占唯一槽位。
		// 正常回测每 10% 事件打一行「回测进度」，6h 无输出才是真异常。
		stallSecs = 6 * 60 * 60
	} else if tk.Priority != "high" {
		// low 夜间任务：以单步硬超时的 2/3 为停滞阈值。
		// §质控全量回放：TaskBacktestStrategy 单步已放宽至 6h，停滞阈值随其 2/3
		// （4h）联动，不再硬编码 120min——全市场质控池回放合法耗时可达数小时，
		// 硬编码会误杀仍在产出"回测进度 xx%"的健康长任务。
		// English: low-priority stall threshold rides 2/3 of the (6h, for replays) step timeout,
		// so legitimate multi-hour full-market replays aren't killed while emitting progress.
		if timeout > 0 {
			stallSecs = int(timeout.Seconds() * 2 / 3)
		} else {
			stallSecs = 60 * 60
		}
	}
	if watchTypes[tk.Type] {
		watchStop := make(chan struct{})
		go func() {
			t := time.NewTicker(time.Minute)
			defer t.Stop()
			for {
				select {
				case <-watchStop:
					return
				case <-runCtx.Done():
					return
				case <-t.C:
					s.mu.Lock()
					stalled := !s.paused && !s.cancelReq && !s.preemptReq &&
						time.Now().Unix()-s.lastProgress > int64(stallSecs)
					s.mu.Unlock()
					if stalled {
						log.Printf("[scheduler] 任务 #%d 进度停滞>%dm，看门狗终止（腾出队列槽位）", tk.ID, stallSecs/60)
						killProcessGroup(cmd)
						return
					}
				}
			}
		}()
		defer close(watchStop)
	}

	waitErr := cmd.Wait()
	close(tailStop)
	<-tailDone
	cancel() // 唤醒可能阻塞在 select 的控制轮询 goroutine

	rs.mu.Lock()
	progress := rs.progress
	fullOut := rs.out.String()
	rs.mu.Unlock()
	if progress == "" {
		progress = "100%"
	}

	// 终态判定（优先级：抢占 > 用户取消 > 单步超时 > 运行错误 > 成功）
	// §失败重排队：超时/运行错误不再落 error 终态——统一回队尾重试，error 列记最后一次
	// 失败原因；仅用户取消保持终态。§M14 连败达阈值时 RequeueFailedTask 不再回队，改挂起
	// failed_needs_attention+告警（§NIGHTCAP 起连败不看原因，见 store 侧常量注释）。
	status := store.TaskDone
	errMsg := ""
	var resultNum float64
	resultText := ""
	s.mu.Lock()
	preempted, cancelled := s.preemptReq, s.cancelReq
	s.mu.Unlock()
	switch {
	case preempted:
		status = store.TaskPreempted
		errMsg = "被抢占或会话终止，断点缓存有效（盘后自动回队续跑）"
	case cancelled:
		status = store.TaskCancelled
		errMsg = "用户取消"
	case runCtx.Err() == context.DeadlineExceeded && base.Err() == nil:
		if budgetCapped {
			// §NIGHTCAP 单夜预算到点：设计内让位，不是失败——不进连败账/累计回队账，
			// progress 与断点缓存原样保留，defer_day 顺延下一夜（见下方 TaskYielded 分派）。
			// English: the night budget expired — a planned yield, not a failure.
			status = store.TaskYielded
			errMsg = fmt.Sprintf("单夜占用达上限(%v)，让位至下一夜续跑（进度/断点缓存保留）", timeout)
		} else {
			status = store.TaskFailedRetry
			errMsg = fmt.Sprintf("单步超时(%v)，已回队尾重试", timeout)
		}
	case base.Err() != nil:
		// §停机语义修正：调度器 ctx 取消（SIGTERM/restart）→ preempted，断点续跑
		status = store.TaskPreempted
		errMsg = "调度器停止，断点缓存有效（下次启动自动回队续跑）"
	case waitErr != nil:
		// §RFIX-5 确定性崩溃 fail-fast：子进程输出带 panic/fatal error 特征时，同输入
		// 必然复现，回队重试只会整晚重复烧 CPU（生产实录：backtest_strategy 每晚 5 次
		// ×40 分钟重试全损 + 单夜 ~90MB goroutine 栈日志）——直接落终态 error，
		// error 列截存崩溃首行供排障；网络/数据类失败维持回队语义不变。
		if crash := crashMarkerLine(fullOut); crash != "" {
			status = store.TaskError
			errMsg = "确定性崩溃，未回队: " + crash
		} else {
			status = store.TaskFailedRetry
			// §M14 失败原因带上子进程最后一行输出：exit status 本身分不出「参数非法/数据必缺/
			// 瞬断」，而 error 列正是同因连败熔断的指纹来源——不带原因，异因会被误判同因误伤。
			errMsg = fmt.Sprintf("运行失败(%v)%s，已回队尾重试", waitErr, failReasonOf(fullOut))
		}
	}
	if status == store.TaskDone {
		switch tk.Type {
		case store.TaskBacktestCandidate, store.TaskBacktestNightly:
			// §BATCH-BT-PARALLEL（2026-11-29）：并发批量会打印多条「平均超额=」，
			// 取最后一条（CLI 在所有候选完成后单独打印的汇总行），与 §265「最后一次回填为准」
			// 同口径；旧行为单候选只有一条，取值不变。
			resultNum = lastAvgExcess(fullOut)
			// §RFIX-4 空转步显性化：夜间配对回测无待验候选时秒完（started==finished），
			// 旧行为 result_text 空白、观感同任务丢失——补明确文案（仅文案，无逻辑变化）。
			if tk.Type == store.TaskBacktestNightly && strings.Contains(fullOut, "无可回测的因子候选") {
				resultText = "无待验候选，跳过"
			}
		case store.TaskDiscoverFactors:
			// §RESEARCH-ZERO-OUTPUT E：零产出任务结果也落可读读数（不升级为任务失败）。
			resultNum, resultText = parseDiscoverSummary(fullOut)
		case store.TaskBacktestStrategy:
			if strings.Contains(fullOut, "SWEEP_JSON:") {
				// §P2 扫参任务：SWEEP_JSON 解析后 TOP-N 落 optimization_results，
				// 并把冠军参数与核心结论整理进 result_text（替代原先仅截取前 100 字符的占位日志）。
				resultText = buildOptimizeSummary(fullOut)
				s.saveSweepResults(db, tk.ID, fullOut)
			} else if evRaw, tOOS, okEv := parseReplayEvidence(fullOut); okEv {
				// §NONFACTOR-CORE-METRIC（§445 E10）：候选回放证据包落 research_tasks.result_text，
				// result_num 记核心标量 t_oos（不写 avg_excess / b4_*），供自动裁决按 kind 读取。
				resultText = enrichReplayEvidence(db, tk, evRaw)
				resultNum = tOOS
			} else {
				log.Printf("[scheduler] 任务 #%d 未检测到 SWEEP_JSON（fullOut len=%d, 前100=%q）",
					tk.ID, len(fullOut), fullOut[:min(len(fullOut), 100)])
				resultText = parseBtSummary(fullOut)
			}
		}
	}
	// §NIGHTCAP（2026-10-14）夜账入账：本次运行占用多少分钟，整段记在**起跑那一夜**的
	// 北京日键下（跨零点的运行也整段记起跑夜，隔日自动翻页）。所有终态（成功/失败/抢占/
	// 让位）都要入账——占用就是占用，与结局无关。起跑时刻取认领时落库的 started_at；
	// 解析失败不阻塞终态链路（少记一次账可容忍，卡死终态落库不可容忍）。
	if startAt, perr := time.ParseInLocation("2006-01-02 15:04:05", tk.StartedAt, cntime.Loc); perr == nil {
		used := int(s.nowTime().Sub(startAt).Minutes())
		if used < 0 {
			used = 0
		}
		if err := db.AddTaskNightUsed(tk.ID, cntime.DayCompactOf(startAt), used); err != nil {
			log.Printf("[scheduler] 任务 #%d 夜账入账失败: %v", tk.ID, err)
		}
	}
	// 先落运行终态，再做状态翻转（顺序不可换：Requeue* 的 WHERE 依赖前置状态，
	// 且翻转后不得再被 Update 覆盖回去——否则盘后门控会把 preempted 无限重启）。
	// §NIGHTCAP：yielded 走自己的落库入口（YieldTaskToNight），不走 UpdateTaskRunState。
	if status != store.TaskFailedRetry && status != store.TaskYielded {
		if err := db.UpdateTaskRunState(tk.ID, status, progress, resultNum, resultText, errMsg); err != nil {
			log.Printf("[scheduler] 任务 #%d 终态落库失败: %v", tk.ID, err)
		}
	}
	nextNight := cntime.DayCompactOf(s.nowTime().AddDate(0, 0, 1)) // §NIGHTCAP 顺延目标日=下一夜
	if status == store.TaskYielded {
		// §NIGHTCAP 让位分派：status 回 queued、defer_day=下一夜、error 写让位原因、
		// progress 不动（跟失败回队清 progress 的口径刻意不同——让位是"没跑完"，不是"跑砸了"）。
		if err := db.YieldTaskToNight(tk.ID, nextNight, errMsg); err != nil {
			log.Printf("[scheduler] 任务 #%d 让位落库失败: %v", tk.ID, err)
		}
	} else if status == store.TaskPreempted {
		// §QUEUE-REQUEUE（2026-10-12）：抢占续跑改走 RequeueAfterPreemption，不再走人工复活入口
		// RequeueTask——后者会把同因连败计数清零，worker 每重启一次熔断账就被抹一次，
		// 这正是现网"同一任务 8 小时超时回队 33 次"没被 §M14 拦住的第二条通道。
		// 抢占本身不是失败，但仍计入累计闸（反复让位也跑不完＝需要人看）。
		if err := db.RequeueAfterPreemption(tk.ID); err != nil {
			log.Printf("[scheduler] 任务 #%d 抢占回队落库失败: %v", tk.ID, err)
		}
	}
	if status == store.TaskFailedRetry {
		// §失败重排队：回队尾（updated_at 沉底），error 列留最后失败原因，冷却后重试。
		// 状态落库交给 RequeueFailedTask 一步完成（避免中间态被 peek 到）。
		// §M14：该步内 store 同步做连败计数，达阈值直接挂起不再回队——
		// 回队落库后立即检测挂起态并告警留痕。
		if err := db.RequeueFailedTask(tk.ID, errMsg); err != nil {
			log.Printf("[scheduler] 任务 #%d 失败回队落库失败: %v", tk.ID, err)
			_ = db.UpdateTaskRunState(tk.ID, store.TaskError, "", 0, "", errMsg)
		}
		s.noteFailure(tk.ID)
	} else if status == store.TaskDone || status == store.TaskCancelled {
		s.clearFailure(tk.ID) // 成功/取消清除冷却记录
	}
	// §NIGHTCAP 记一次"这一夜没跑完"：失败/抢占都算（让位路径在 YieldTaskToNight 之后
	// 也记，保持同一个口径）；连续两次没跑完由 store 侧自动顺延一夜。
	if status == store.TaskFailedRetry || status == store.TaskPreempted || status == store.TaskYielded {
		if streak, deferred, err := db.MarkTaskUnfinished(tk.ID, nextNight); err != nil {
			log.Printf("[scheduler] 任务 #%d 未跑完记账失败: %v", tk.ID, err)
		} else if deferred {
			log.Printf("[scheduler] §NIGHTCAP 任务 #%d(%s) 连续 %d 次没跑完，顺延至 %s（本夜让位给后面的链任务）",
				tk.ID, tk.Type, streak, nextNight)
			opslog.Logf("research", "§NIGHTCAP 任务 #%d(%s) 连续 %d 次没跑完，顺延至 %s",
				tk.ID, tk.Type, streak, nextNight)
		}
	}
	log.Printf("[scheduler] 任务 #%d(%s) -> %s%s", tk.ID, tk.Type, status, tailOf(errMsg))
	opslog.Logf("research", "任务 #%d(%s) 终态=%s%s", tk.ID, tk.Type, status, tailOf(errMsg))
	s.finishTask(db, cfg, &tk, status, errMsg)
	if status == store.TaskFailedRetry || status == store.TaskPreempted {
		// §M14 / §QUEUE-REQUEUE 熔断挂起检测：置于链收尾之后——挂起时把展示态覆盖为
		// needs_attention 并高优告警一次。抢占续跑也纳入：累计闸现在同样会在这条路上触闸。
		s.notifyRequeueBreaker(db, &tk)
	}
}

// failRetryCooldown §失败重排队防自旋冷却窗：刚失败回队的任务在此窗口内不出队。
// English: cooldown window before a requeued failed task may start again (anti busy-spin).
const failRetryCooldown = 5 * time.Minute

// noteFailure 记录任务失败时间（冷却起点）。
func (s *Scheduler) noteFailure(taskID int64) {
	s.mu.Lock()
	if s.failCool == nil {
		s.failCool = make(map[int64]time.Time)
	}
	s.failCool[taskID] = s.nowTime()
	s.mu.Unlock()
}

// clearFailure 成功/取消后清除冷却记录（并防 map 慢性增长）。
func (s *Scheduler) clearFailure(taskID int64) {
	s.mu.Lock()
	delete(s.failCool, taskID)
	s.mu.Unlock()
}

// notifyRequeueBreaker §M14（2026-09-22）连败 + §QUEUE-REQUEUE（2026-10-12）累计回队
// 两条闸的挂起处理：每次回队落库后重读任务行，若 store 侧已把它挂为 failed_needs_attention
// （不再回队），则：
//   - opslog/日志双留痕（error 列本身含「连败熔断」「同因连败熔断」或「累计回队熔断」前缀，
//     挂起可审计，文案按前缀分因——旧实现无论哪条闸触的都写"同因 N 连败"，累计闸触的那次
//     会告一条假原因；§NIGHTCAP 口径归一后新前缀「连败熔断」同样按连败次数报）；
//   - 清除冷却表占位（挂起终态不会再被出队，留着只占内存）；
//   - state 文件记 needs_attention（前端 /api/research/progress 可见）；
//   - 经 SetAlertFunc 注入的推送通道高优告警一次——挂起是瞬时跃迁（queued→挂起只发生
//     在触阈值那一次回队落库），天然去重，不会每轮重复告警。
//
// English: detects either breaker trip (same-cause streak or lifetime requeue cap) after a
// requeue write, leaves an audit trail, and fires the one-shot ops alert with the real trip reason.
func (s *Scheduler) notifyRequeueBreaker(db *store.DB, tk *store.ResearchTask) {
	cur, err := db.GetResearchTask(tk.ID)
	if err != nil || cur == nil || cur.Status != store.TaskNeedsAttention {
		return // 常态：任务已回队尾重试，无需熔断处理
	}
	trip := store.RequeueTripReasonOf(cur.Error)
	// 文案按触闸成因分岔：连败闸报连败次数、累计闸报回队次数——旧实现只认同因，
	// 累计闸触的那次会告出一条假原因（读数与判据同源，告警也不例外）。
	// §NIGHTCAP 口径归一后连败闸不再比对指纹，新前缀「连败熔断」判读为 consecutive_fail，
	// 同样按连败次数报（旧「同因连败」前缀保留判读，兼容发版前挂起的存量行）。
	head, count := "累计回队", cur.RequeueTotal
	switch trip {
	case "consecutive_fail":
		head, count = "连败", cur.FailStreak
	case "same_cause":
		head, count = "同因连败", cur.FailStreak
	}
	log.Printf("[scheduler] §M14/§QUEUE-REQUEUE 任务 #%d(%s) %s %d 次→熔断挂起（成因=%s，failed_needs_attention，不再重排队，待人工 Requeue）",
		tk.ID, tk.Type, head, count, trip)
	opslog.Logf("research", "任务 #%d(%s) 熔断挂起（成因=%s，高优告警已发）: %s",
		tk.ID, tk.Type, trip, cur.Error)
	s.clearFailure(tk.ID)
	s.recordStepState(tk.Type, "needs_attention", cur.Error)
	s.mu.Lock()
	fn := s.alertFn
	s.mu.Unlock()
	if fn != nil {
		fn("研究任务重排队熔断", fmt.Sprintf("任务 #%d(%s) %s %d 次已挂起，不再重排队（库内记录：%s）。请排查后经 RequeueTask 人工复活。",
			tk.ID, tk.Type, head, count, cur.Error))
	}
}

// failReasonOf §M14 取子进程输出最后一行非空文本作为失败原因后缀（形如「：xxx」，
// 按 rune 截 200 字符防超长堆栈洗指纹）。error 列是同因连败熔断的指纹来源，必须能
// 区分「参数非法 / 数据必缺 / 网络瞬断」等可观察原因，而不是只剩 exit status。
func failReasonOf(out string) string {
	lines := strings.Split(out, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		ln := strings.TrimSpace(lines[i])
		if ln == "" {
			continue
		}
		if r := []rune(ln); len(r) > 200 {
			ln = string(r[:200])
		}
		return "：" + ln
	}
	return ""
}

// stackTrace 当前 goroutine 堆栈（panic 日志用）。
func stackTrace() string {
	return string(debug.Stack())
}

// finishTask 任务收尾：展示状态上报 + 链治理（AbortOnError 取消同链剩余；链排空置 Done）。
func (s *Scheduler) finishTask(db *store.DB, cfg config.SchedulerConfig, tk *store.ResearchTask, status, errMsg string) {
	// 展示兼容映射：preempted/cancelled 对外沿用旧语义 "interrupted"。
	disp := status
	switch status {
	case store.TaskPreempted, store.TaskCancelled:
		disp = "interrupted"
	case store.TaskPaused:
		disp = "paused"
	case store.TaskFailedRetry:
		disp = "retrying" // §失败重排队：对外展示重试中（任务仍在队列）
	case store.TaskYielded:
		disp = "yielded" // §NIGHTCAP：对外展示"让位中"（单夜预算用尽/连续没跑完，顺延下一夜）
	}
	s.recordStepState(tk.Type, disp, errMsg)

	if tk.ChainDay == "" {
		return
	}
	// §失败重排队：链步骤失败同样触发 AbortOnError——失败步骤回队尾重试直至成功，
	// 后续步骤取消（避免用残缺数据继续跑；次日链自动重建）。
	if (status == store.TaskError || status == store.TaskFailedRetry) && cfg.Nightly.AbortOnError {
		if n, err := db.CancelChainTasks(tk.ChainDay); err == nil && n > 0 {
			log.Printf("[scheduler] AbortOnError：取消同链 %s 剩余 %d 个任务", tk.ChainDay, n)
		}
	}
	active, err := db.ActiveResearchTasks()
	if err != nil {
		return
	}
	for _, t := range active {
		if t.ChainDay == tk.ChainDay {
			return // 链尚未排空
		}
	}
	// §QUEUE-REQUEUE（2026-10-12）排空 ≠ 跑完：同链里有被熔断闸挂起的步时 done 位必须留在
	// false——挂起态不在 ActiveResearchTasks 的集合里，只看"没有活跃行"就会把"某步根本没跑成"
	// 报成"这一天全跑完了"（前端与心跳都读这个位，属本仓锤过的降级报成功族）。
	// 读挂起数失败时同样不置位：宁可 done=false 让人来查，也不猜成功。
	parked, perr := db.ChainParkedCount(tk.ChainDay)
	if perr != nil {
		log.Printf("[scheduler] 夜间链 %s 挂起步数读取失败，done 位保持不置: %v", tk.ChainDay, perr)
		return
	}
	if parked > 0 {
		log.Printf("[scheduler] 夜间链 %s 队列已排空但**未完成**：%d 步被熔断挂起待人工处理，done 位不置",
			tk.ChainDay, parked)
		opslog.Logf("research", "夜间链 %s 排空但有 %d 步挂起（failed_needs_attention），不计为完成", tk.ChainDay, parked)
		s.saveState()
		return
	}
	s.mu.Lock()
	if s.state.Day == tk.ChainDay {
		s.state.Done = true
	}
	s.mu.Unlock()
	s.saveState()
	log.Printf("[scheduler] 夜间链 %s 已全部完成", tk.ChainDay)
	opslog.Logf("research", "夜间链 %s 全部完成", tk.ChainDay)
}

// recordStepState 把任务结果写入状态文件（前端 /api/research/progress 可见，排障用）。
// §M14 测试缝：stepStateObserver 非 nil 时同步收到本次留痕（生产为 nil，零开销）。
func (s *Scheduler) recordStepState(step, status, errMsg string) {
	s.mu.Lock()
	s.state.LastStep = step
	s.state.LastStatus = status
	s.state.LastError = errMsg
	s.state.LastAt = cntime.Now().Format("2006-01-02 15:04:05")
	obs := s.stepStateObserver
	s.mu.Unlock()
	if obs != nil {
		obs(step, status, errMsg)
	}
	s.saveState()
}

// tailOf 日志拼接用：错误信息非空时包一层全角括号，空串原样返回。
func tailOf(msg string) string {
	if msg == "" {
		return ""
	}
	return "（" + msg + "）"
}

// crashMarkerLine §RFIX-5 确定性崩溃特征提取：在子进程合并输出中寻找 Go 运行时崩溃
// 首行（`panic: runtime error:` / `fatal error:`），返回「首行 + 首个仓库栈帧」的短摘要
// （≤300 字节）；无特征返回空串（普通非零退出仍按可重试失败回队）。
// 说明：任务日志行带 `[task#id:type]` 前缀，特征匹配按行扫描不受前缀影响。
func crashMarkerLine(out string) string {
	lines := strings.Split(out, "\n")
	for i, ln := range lines {
		idx := strings.Index(ln, "panic: runtime error:")
		if idx < 0 {
			idx = strings.Index(ln, "fatal error:")
		}
		if idx < 0 {
			continue
		}
		head := strings.TrimSpace(ln[idx:])
		// 附带首个仓库栈帧行（下一非空且含 .go: 的行），定位崩溃点免翻日志。
		frame := ""
		for j := i + 1; j < len(lines) && j <= i+6; j++ {
			if s := strings.TrimSpace(lines[j]); strings.Contains(s, ".go:") {
				frame = s
				break
			}
		}
		msg := head // head 自带 "panic: runtime error:"/"fatal error:" 前缀，不再叠加级别标签
		if frame != "" {
			msg += " @ " + frame
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return msg
	}
	return ""
}

// execDataload 交易时段增量下载直连通道（不入研究队列；只下载绝不研究）。
// English: intraday incremental dataload lane — direct execution, never queued with research.
func (s *Scheduler) execDataload(ctx context.Context, cfg config.SchedulerConfig, now time.Time) error {
	tk := &store.ResearchTask{Type: store.TaskDataload}
	bin, args, err := s.taskCommand(cfg, tk)
	if err != nil {
		return err
	}
	timeout := time.Duration(cfg.StepTimeoutMin) * time.Minute
	if timeout <= 0 {
		timeout = 90 * time.Minute
	}
	stepCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(stepCtx, bin, args...)
	cmd.Dir = dirOfDB(cfg)
	logger := &lineLogger{prefix: "[dataload] "}
	cmd.Stdout = logger
	cmd.Stderr = logger
	log.Printf("[dataload] 交易时段增量下载启动")
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动 dataload: %w", err)
	}
	if err := cmd.Wait(); err != nil {
		logger.flush()
		if stepCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
			return fmt.Errorf("dataload 单步超时(%v): %w", timeout, err)
		}
		return err
	}
	logger.flush()
	return nil
}

// pyurlOf 调度配置的 sidecar 地址（缺省 8788——本仓部署口径；8787 是旧缺省）。
// English: sidecar address from scheduler config, defaulting to this deployment's 8788.
func pyurlOf(cfg config.SchedulerConfig) string {
	if cfg.PyURL != "" {
		return cfg.PyURL
	}
	return "http://127.0.0.1:8788"
}
