// 队列 worker（子系统统一改造一期核心）：出队 → spawn 唯一入口 run-task →
// 进度解析 / 控制标志轮询 / 看门狗 / kill 抢占 / 夜间链入队与收尾。
// 盘后硬门控：NightlyEligible 对一切任务生效（含手动 high），交易时段绝不出队。
// English: queue worker (phase-1 core) — dequeues, spawns the single run-task entry, parses progress,
// polls control flags, watchdogs stalls, kill-preempts, and enqueues/drains the nightly chain. The
// after-hours gate applies to every task including manual high-priority ones.
package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/store"
)

// taskProgressRe 统一进度协议：兼容各子命令既有的"回测/发现/任务/参数优化进度 xx%"输出行。
// 扩充"参数优化进度"以覆盖 §P2 全库寻优（sweep）任务的进度回报，避免其进度长期为空被误判停滞。
// English: progress protocol — matches backtest/discover/task/param-optimize progress lines.
var taskProgressRe = regexp.MustCompile(`(?:任务|回测|发现|参数优化)进度 (\d+)%`)

// avgExcessRe 匹配 B4 回测 CLI 的平均超额（done 后写 result_num）。
var avgExcessRe = regexp.MustCompile(`平均超额=(-?\d+(?:\.\d+)?)`)

// lastAvgExcess 取输出中最后一条「平均超额=」：单候选时等同旧行为；
// §BATCH-BT-PARALLEL 并发批量时取 CLI 末尾汇总行，避免被候选完成顺序左右。
func lastAvgExcess(out string) float64 {
	ms := avgExcessRe.FindAllStringSubmatch(out, -1)
	if len(ms) == 0 || len(ms[len(ms)-1]) != 2 {
		return 0
	}
	v, _ := strconv.ParseFloat(ms[len(ms)-1][1], 64)
	return v
}

// parseDiscoverSummary 从 discover_factors 子进程输出解析最后一行 DISCOVER_SUMMARY:{...}。
// 返回 saved（写入 result_num）与原始 JSON（写入 result_text）；缺行返回 0/""（老行为）。
func parseDiscoverSummary(out string) (float64, string) {
	const prefix = "DISCOVER_SUMMARY:"
	idx := strings.LastIndex(out, prefix)
	if idx < 0 {
		return 0, ""
	}
	line := out[idx+len(prefix):]
	if nl := strings.IndexByte(line, '\n'); nl >= 0 {
		line = line[:nl]
	}
	line = strings.TrimSpace(line)
	var m map[string]any
	if json.Unmarshal([]byte(line), &m) != nil {
		return 0, ""
	}
	saved, _ := m["saved"].(float64)
	return saved, line
}

// btNameZh 内置战法适配器英文名 → 中文显示名（与前端 builtinPatterns/序号映射一致）。
var btNameZh = map[string]string{
	"DoubleBump": "双响炮", "Dragon": "龙头", "DragonReturn": "龙回头", "NShape": "N形",
}

// 回放汇总报告解析：btreplay printReport 每个战法输出一个 ===== 包围的块，
// 头行为「战法历史回测: <名>（N 只股票）」。旧实现抓指标行丢名字，多战法块无法区分。
var (
	btNameRe    = regexp.MustCompile(`(?m)^战法历史回测: (.+?)（`)
	btTriggerRe = regexp.MustCompile(`(?m)^触发信号数: (\d+)`)
	btWinRe     = regexp.MustCompile(`(?m)^胜率: (\d+(?:\.\d+)?)%`)
	btPfRe      = regexp.MustCompile(`(?m)^盈亏比: (\d+(?:\.\d+)?)`)
	btHoldRe    = regexp.MustCompile(`(?m)^平均持仓天数: (\d+(?:\.\d+)?)`)
	btExpectRe  = regexp.MustCompile(`(?m)^期望收益: ([+-]\d+(?:\.\d+)?)%`)
)

// parseBtSummary 按 ===== 分隔块解析回放汇总，每个战法一行、冠以名称标签：
// 【双响炮】胜率 47.78% 盈亏比 1.31 触发 270 持仓 1.0天
// English: one labeled line per strategy block, e.g. 【双响炮】win 47.78% PF 1.31 ...
func parseBtSummary(out string) string {
	blocks := strings.Split(out, "==============================================")
	var rows []string
	for _, blk := range blocks {
		var name string
		if m := btNameRe.FindStringSubmatch(blk); len(m) == 2 {
			name = strings.TrimSpace(m[1])
			if zh, ok := btNameZh[name]; ok {
				name = zh
			}
		}
		if name == "" || !strings.Contains(blk, "胜率:") && !strings.Contains(blk, "无触发信号") {
			continue // 分隔线之间的非报告文本（进度行等）
		}
		if strings.Contains(blk, "无触发信号") {
			rows = append(rows, fmt.Sprintf("【%s】无触发信号", name))
			continue
		}
		row := fmt.Sprintf("【%s】", name)
		if m := btWinRe.FindStringSubmatch(blk); len(m) == 2 {
			row += fmt.Sprintf("胜率 %s%% ", m[1])
		}
		if m := btPfRe.FindStringSubmatch(blk); len(m) == 2 {
			row += fmt.Sprintf("盈亏比 %s ", m[1])
		}
		if m := btTriggerRe.FindStringSubmatch(blk); len(m) == 2 {
			row += fmt.Sprintf("触发 %s ", m[1])
		}
		if m := btHoldRe.FindStringSubmatch(blk); len(m) == 2 {
			row += fmt.Sprintf("持仓 %s天", m[1])
		}
		if m := btExpectRe.FindStringSubmatch(blk); len(m) == 2 {
			row += fmt.Sprintf(" 期望 %s%%", m[1])
		}
		rows = append(rows, strings.TrimSpace(row))
	}
	if len(rows) == 0 {
		return "无触发信号"
	}
	return strings.Join(rows, "\n")
}

// numField 从结果 map 抽取数值字段：section 非空时从嵌套对象（如 params）取，否则取顶层。
// English: extracts a numeric field; when section is set, reads from a nested object (e.g. params).
func numField(r map[string]any, section, key string) float64 {
	if section != "" {
		if sec, ok := r[section].(map[string]any); ok {
			if v, ok := sec[key].(float64); ok {
				return v
			}
		}
		return 0
	}
	if v, ok := r[key].(float64); ok {
		return v
	}
	return 0
}

// buildOptimizeSummary 把 optimize 任务的 SWEEP_JSON 输出整理为可读的回测结果文本：
// 战法说明（寻优目标/组合数）+ 各战法冠军参数与指标 + 核心结论。替代原先仅截取前 100 字符的占位日志。
// English: turns the optimize task's SWEEP_JSON into a readable result: objective/combination count,
// per-strategy champion params & metrics, and a core verdict.
func buildOptimizeSummary(out string) string {
	lines := strings.Split(out, "\n")
	var rows []string
	objectives := map[string]bool{}
	total := 0
	bestEv := math.Inf(-1)
	bestLine := ""
	for _, line := range lines {
		m := sweepJSONRe.FindStringSubmatch(line)
		if len(m) != 2 {
			continue
		}
		var payload struct {
			Strategy  string           `json:"strategy"`
			Objective string           `json:"objective"`
			Results   []map[string]any `json:"results"`
		}
		if err := json.Unmarshal([]byte(m[1]), &payload); err != nil {
			continue
		}
		if payload.Objective != "" {
			objectives[payload.Objective] = true
		}
		for _, r := range payload.Results {
			strat, _ := r["strategy"].(string)
			if ns, _ := r["no_signal"].(bool); ns {
				rows = append(rows, fmt.Sprintf("【%s】无触发信号", strat))
				continue
			}
			total++
			tp := numField(r, "params", "take_profit_pct")
			sl := numField(r, "params", "stop_loss_pct")
			hold := numField(r, "params", "hold_days")
			thr := numField(r, "params", "min_score")
			wr := numField(r, "", "win_rate")
			pf := numField(r, "", "profit_factor")
			ev := numField(r, "", "expectancy")
			ln := fmt.Sprintf("【%s】止盈%.0f%% 止损%.0f%% 持仓%.0f天 门槛%.0f → 胜率%.1f%% 盈亏比%.2f 期望%.2f%%",
				strat, tp, sl, hold, thr, wr, pf, ev)
			if ev > bestEv {
				bestEv = ev
				bestLine = ln
			}
			rows = append(rows, ln)
		}
	}
	if len(rows) == 0 {
		return parseBtSummary(out)
	}
	header := fmt.Sprintf("全库参数寻优完成：共 %d 组参数组合", total)
	if len(objectives) > 0 {
		objs := make([]string, 0, len(objectives))
		for o := range objectives {
			objs = append(objs, o)
		}
		header += "（目标：" + strings.Join(objs, "/") + "）"
	}
	concl := "核心结论："
	if bestEv > 0 {
		concl += "存在正期望参数组合，建议取冠军参数小仓位实盘验证；"
	} else {
		concl += "未发现正期望组合，当前样本下该目标暂不宜实盘；"
	}
	concl += "完整排名见「优化结果 / 参数寻优中心」。"
	if bestEv > math.Inf(-1) && bestLine != "" {
		concl += "\n冠军：" + bestLine
	}
	return header + "\n" + strings.Join(rows, "\n") + "\n" + concl
}

// sweepJSONRe 匹配子进程输出的机器可读扫参结果行。
var sweepJSONRe = regexp.MustCompile(`(?m)^SWEEP_JSON:(\{.*\})\s*$`)

// saveSweepResults 解析 optimize 任务输出的 SWEEP_JSON（每战法一条），把排名落 optimization_results。
// 失败只记日志不回滚任务状态——排名表是展示/审批增强，主结果在 result_text 已保底。
// English: parses SWEEP_JSON lines (one per strategy) and persists rankings; failures are logged
// without failing the task because the main result is already in result_text.
func (s *Scheduler) saveSweepResults(db *store.DB, taskID int64, out string) {
	lines := strings.Split(out, "\n")
	log.Printf("[scheduler] 任务 #%d saveSweepResults: 共 %d 行", taskID, len(lines))
	matched := 0
	// §寻优修复 2026-08-31：此前逐战法独立调 SaveOptimizationResults——该函数"先清 task 旧行再插"，
	// 每调一次就把上一战法的排名整批抹掉，多战法寻优只剩最后一条（N形）。现先把各战法 results 收拢
	// 到一个切片，循环结束后一次性落库（单次 DELETE + 全量 INSERT），多战法排名全部保留。
	// English: previously SaveOptimizationResults was called per strategy — but it DELETEs the task's old
	// rows first, so each call wiped the previous strategy's rankings (only the last one survived).
	// Now all strategies' results are collected into one slice and saved in a single call.
	var allResults []map[string]any
	objective := ""
	// §回测增强实施发现：grid_json 回写必须在 SaveOptimizationResults（DELETE+INSERT 重建）
	// 之后执行——此前在解析循环内即写，行被重建后 grid_json 归零（多战法版本引入的时序回归）。
	// 现把各战法 extra 收拢到 map，循环结束、排名落库成功后统一回写。
	// English: grid_json updates must run AFTER the delete+insert rebuild; collected per strategy
	// and applied once the rankings are saved.
	gridExtras := map[string]string{} // strategy → grid_json 载荷
	// 遍历输出中所有 SWEEP_JSON 行（每战法一条，聚合后整批落库）
	for _, line := range lines {
		m := sweepJSONRe.FindStringSubmatch(line)
		if len(m) != 2 {
			if strings.Contains(line, "SWEEP_JSON") {
				log.Printf("[scheduler] 任务 #%d SWEEP_JSON 行未匹配 regex: 行前30=%q", taskID, line[:min(len(line), 30)])
			}
			continue
		}
		matched++
		var payload struct {
			Strategy  string           `json:"strategy"`
			Objective string           `json:"objective"`
			Batches   []map[string]any `json:"batches"`
			Grid      []map[string]any `json:"grid"`
			Results   []map[string]any `json:"results"`
			// §回测自动增强 C：顶层新键必须在此声明，否则 json 解析静默丢弃（D 轮前端消费源）
			Pareto        json.RawMessage `json:"pareto"`
			SlippageCalib json.RawMessage `json:"slippage_calib"`
			// §W7 样本门槛审计（btreplay.SweepConfig.MinTriggers 侧输出）
			Sample json.RawMessage `json:"sample"`
			// §W7 兜底分支：全部低样本剔除时，results[0] 带 insufficient_sample=true；
			// 单独透传一个标记供前端展示"样本不足以推荐"横幅。
			Insufficient bool `json:"insufficient_sample"`
		}
		if err := json.Unmarshal([]byte(m[1]), &payload); err != nil {
			log.Printf("[scheduler] 任务 #%d SWEEP_JSON 解析失败: %v", taskID, err)
			continue
		}
		if objective == "" && payload.Objective != "" {
			objective = payload.Objective
		}
		allResults = append(allResults, payload.Results...)
		// §D2 冠军行附带信息（热力网格 + 批次冠军明细）回写 grid_json，前端详情渲染源
		// §回测自动增强 C：pareto / slippage_calib 段捎带进同一 grid_json 容器（零 schema 迁移）；
		// 旧任务无这些键 → omitempty 不落 null，前端按缺键降级为 champion 展示。
		if len(payload.Grid) > 0 || len(payload.Batches) > 0 || len(payload.Pareto) > 0 || len(payload.SlippageCalib) > 0 || len(payload.Sample) > 0 {
			extraMap := map[string]any{"grid": payload.Grid, "batches": payload.Batches}
			if len(payload.Pareto) > 0 {
				extraMap["pareto"] = payload.Pareto
			}
			if len(payload.SlippageCalib) > 0 {
				extraMap["slippage_calib"] = payload.SlippageCalib
			}
			// §W7 样本门槛审计随附；insufficient_sample 兜底标记同容器
			if len(payload.Sample) > 0 {
				extraMap["sample"] = payload.Sample
			}
			if payload.Insufficient {
				extraMap["insufficient_sample"] = true
			}
			if extra, jerr := json.Marshal(extraMap); jerr == nil && len(payload.Results) > 0 {
				strategy, _ := payload.Results[0]["strategy"].(string)
				gridExtras[strategy] = string(extra)
			}
		}
		log.Printf("[scheduler] 任务 #%d 扫参排名收拢：%s %d 条（目标 %s）",
			taskID, payload.Strategy, len(payload.Results), payload.Objective)
	}
	if len(allResults) > 0 {
		if err := db.SaveOptimizationResults(taskID, objective, allResults); err != nil {
			log.Printf("[scheduler] 任务 #%d 扫参排名聚合落库失败: %v", taskID, err)
		} else {
			log.Printf("[scheduler] 任务 #%d 扫参排名聚合落库成功: 全部 %d 条（目标 %s）", taskID, len(allResults), objective)
			// 排名行已就位，回写各战法冠军行的 grid_json（热力网格 + pareto + 校准简报）
			for strategy, extra := range gridExtras {
				if err := db.UpdateOptimizationGrid(taskID, strategy, extra); err != nil {
					log.Printf("[scheduler] 任务 #%d grid_json 回写失败 %s: %v", taskID, strategy, err)
				}
			}
		}
	}
	log.Printf("[scheduler] 任务 #%d saveSweepResults 完成: 匹配 %d 条 SWEEP_JSON", taskID, matched)
}

// injectBacktestPayload §回测自动增强 A0：夜间链 payload 注入回测增强配置（单行 JSON 表，
// enabled 才注入；无记录/解析失败/停用 = 原样返回 = 引擎旧行为）。
// 名义额在此解析为显式数值——btreplay 子进程固定出厂默认配置、读不到用户
// rules.paper.fixed_amount（管线断链结论），只能在持有真实 config.json 的调度端解析。
// English: injects the backtest enhancement config into a nightly-chain payload (only when
// enabled), resolving order_value_yuan from the live config the engine subprocess cannot read.
func (s *Scheduler) injectBacktestPayload(db *store.DB, payload string) string {
	raw, ok, err := db.GetBacktestSettings()
	if !ok || err != nil {
		return payload
	}
	var cfg config.BacktestConfig
	if json.Unmarshal([]byte(raw), &cfg) != nil || !cfg.Enabled {
		return payload
	}
	// 名义额与模拟盘同源：从调度器持有的真实 config.json 解析 paper.fixed_amount
	if cfg.OrderValueYuan <= 0 {
		cfg.OrderValueYuan = config.NewManager(s.cfgPath).Get().Paper.FixedAmount
	}
	var p map[string]any
	if json.Unmarshal([]byte(payload), &p) != nil || p == nil {
		p = map[string]any{}
	}
	p["backtest"] = cfg
	out, jerr := json.Marshal(p)
	if jerr != nil {
		return payload
	}
	return string(out)
}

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
			since := time.Now().AddDate(0, 0, -10).Format("20060102")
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
	s.state.LastAt = time.Now().Format("2006-01-02 15:04:05")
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
