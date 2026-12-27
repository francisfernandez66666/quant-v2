// 队列 worker（子系统统一改造一期核心）：出队 → spawn 唯一入口 run-task →
// 进度解析 / 控制标志轮询 / 看门狗 / kill 抢占 / 夜间链入队与收尾。
// 盘后硬门控：NightlyEligible 对一切任务生效（含手动 high），交易时段绝不出队。
// English: queue worker (phase-1 core) — dequeues, spawns the single run-task entry, parses progress,
// polls control flags, watchdogs stalls, kill-preempts, and enqueues/drains the nightly chain. The
// after-hours gate applies to every task including manual high-priority ones.
package scheduler

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"regexp"
	"strconv"
	"strings"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/research"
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

// parseReplayEvidence 从子进程输出里提取最后一行 EVIDENCE_JSON:{...}（§NONFACTOR-CORE-METRIC · §445）。
// 返回原始 JSON 文本、核心标量 t_oos 与是否命中；未见该行时 ok=false，调用方保持旧摘要行为。
// English: extracts the last EVIDENCE_JSON line emitted by candidate replay (ok=false when absent).
func parseReplayEvidence(out string) (string, float64, bool) {
	const prefix = "EVIDENCE_JSON:"
	idx := strings.LastIndex(out, prefix)
	if idx < 0 {
		return "", 0, false
	}
	line := out[idx+len(prefix):]
	if nl := strings.IndexByte(line, '\n'); nl >= 0 {
		line = line[:nl]
	}
	line = strings.TrimSpace(line)
	if line == "" || !strings.HasPrefix(line, "{") {
		return "", 0, false
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(line), &payload); err != nil {
		return "", 0, false
	}
	tOOS, _ := payload["t_oos"].(float64)
	if _, ok := payload["t_oos"]; !ok {
		tOOS = 0
	}
	return line, tOOS, true
}

// enrichReplayEvidence 为回放完成回调补齐证据包身份/口径/保真字段并压实为单行 JSON（§445 E10）。
// candidate_id 以任务行归属为准；adj_basis_current 取当前动态口径（解析失败保留原值）；
// fidelity 缺省时回落到候选记录的水印。任何解析失败都不阻断任务落库，返回原 JSON 文本。
// English: enriches candidate_id / adj_basis_current / fidelity on the replay evidence packet.
func enrichReplayEvidence(db *store.DB, tk store.ResearchTask, raw string) string {
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil || payload == nil {
		return raw
	}
	candID, _ := payload["candidate_id"].(float64)
	if int64(candID) <= 0 && tk.RefID > 0 {
		payload["candidate_id"] = tk.RefID
	}
	if tag, _ := payload["adj_basis_current"].(string); strings.TrimSpace(tag) == "" {
		if basis, err := research.ResolveAdjBasis(db); err == nil && strings.TrimSpace(basis.Tag) != "" {
			payload["adj_basis_current"] = basis.Tag
		} else if cur, ok := research.CurrentAdjBasis(); ok && strings.TrimSpace(cur.Tag) != "" {
			payload["adj_basis_current"] = cur.Tag
		}
	}
	if fid, _ := payload["fidelity"].(string); strings.TrimSpace(fid) == "" && db != nil {
		refID := tk.RefID
		if int64(candID) > 0 {
			refID = int64(candID)
		}
		if c, err := db.CandidateByID(refID); err == nil && c != nil && strings.TrimSpace(c.Fidelity) != "" {
			payload["fidelity"] = c.Fidelity
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return raw
	}
	return string(body)
}
