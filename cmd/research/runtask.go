// run-task 子命令（子系统统一改造一期）：research_tasks 队列的唯一执行入口。
// worker 只负责出队/杀进程/解析进度；本命令读取任务行 payload，按 type 分发到既有实现：
//
//	discover_factors / discover_patterns / sector_rebuild / paper_research /
//	backtest_candidate / backtest_nightly / list → 进程内直接调用对应子命令；
//	backtest_strategy（战法库规则回放）→ 一期暂 exec bt_strategy 二进制（二期并入后改为进程内）。
//
// 进度协议：子命令按既有格式打印"回测进度 xx%"等行，由 worker 逐行解析回写队列。
// English: run-task dispatcher (unified-subsystem phase 1) — the single execution entry for the
// research_tasks queue. The worker only dequeues/kills/parses progress; this command reads the task
// row's payload and dispatches by type to the existing implementations (in-process), except library
// rule replay which shells out to bt_strategy until phase 2 merges it in.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"path/filepath"
	"strconv"
	"time"

	"quant-trading-v2/internal/btreplay"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

// cmdRunTask 执行一条队列任务。
func cmdRunTask(db *store.DB, dbPath string, args []string) {
	fs := flag.NewFlagSet("run-task", flag.ExitOnError)
	taskID := fs.Int64("task-id", 0, "research_tasks.id")
	fs.Parse(args)
	if *taskID <= 0 {
		log.Fatalf("用法: research [--db …] run-task --task-id <id>")
	}
	tk, err := db.GetResearchTask(*taskID)
	if err != nil {
		log.Fatalf("读取任务失败: %v", err)
	}
	if tk == nil {
		log.Fatalf("任务不存在: #%d", *taskID)
	}
	var p map[string]any
	if err := json.Unmarshal([]byte(tk.Payload), &p); err != nil {
		p = map[string]any{}
	}

	// 按任务类型分发到对应子命令，payload 中的参数统一转换为 CLI 参数串。
	switch tk.Type {
	case store.TaskDiscoverFactors:
		cmdDiscoverFactors(db, dataDirOf(dbPath), payloadArgs(p,
			"start", "end", "h", "min-stocks", "max-factors", "split",
			"min-ir", "min-days", "min-gen-t", "metric", "factors", "codes",
			"pool", "top-n", "dedup-jaccard", "guard-strong", "guard-weak",
			"min-yr-sign", "change-gate", "staleness-days", "hysteresis",
			"availability-policy",
			// §WALK-FORWARD / §COMBO-SEARCH 2026-12-07：滚动折与采样器参数经调度器透传。
			// English: walk-forward & sampler knobs forwarded from the scheduler payload.
			"wf-policy", "train-days", "test-days", "step-days", "purge-days", "embargo-days",
			// §COMBO-SEARCH / §VAG-GATE 2026-12-07：采样器 / 保护位 / FSA / 跨批次去重 / VaG-LLM。
			// 全部缺省关或 grid，payload 不带这些键时行为与施工前逐字节一致。
			// English: sampler / protect-new / FSA / cross-batch dedup / VaG-LLM, all default-off.
			"sampler", "sampler-seed", "protect-new", "fsa-max-freq", "dedup-crossbatch-exact", "vag-llm"))
	case store.TaskDiscoverPatterns:
		cmdDiscoverPatterns(db, payloadArgs(p,
			"start", "end", "h", "min-trigger", "min-excess", "split", "codes"))
	case store.TaskSectorRebuild:
		cmdSectorRebuild(db, payloadStr(p, "start", "20200101"), payloadStr(p, "end", today()))
	case store.TaskPaperResearch:
		cmdPaperResearch(db, nil)
	case store.TaskLifecycle:
		// §GAP-P1 20260915：夜间生命周期任务（衰退自动降级 + 灰度晋升评估）。
		// §RFIX-3/4 新增 zero-obs-days（零观测告警阈值）与 pending-expire-days（寻优过期天数）透传。
		cmdLifecycle(db, dataDirOf(dbPath), payloadArgs(p,
			"paper", "dry-run", "consec-days", "min-ir", "min-win-rate", "min-daily-trades",
			"zero-obs-days", "pending-expire-days"))
	case store.TaskList:
		cmdList(db, nil)
	case store.TaskEvoL1:
		// §SIZING-EVO 周度 L1 快筛（与自动研究共用调度闸门/轮流）。
		cmdSizingEvo(db, dbPath, []string{"--weekly"})
	case store.TaskEvoL2:
		// §SIZING-EVO 夜间 L2（灰度晋升/回拒 + 生效配置衰退降级）。
		cmdSizingEvo(db, dbPath, []string{"--nightly"})
	case store.TaskEvoR4:
		// §R4 分布标定：读影子库真实横截面净流入率样本。
		cmdSizingEvo(db, dbPath, []string{"--r4"})
	case store.TaskEvoR08:
		// §R-08 因子值取证：扫描影子库确认 annotations 已落因子值。
		cmdSizingEvo(db, dbPath, []string{"--r08"})
	case store.TaskBacktestCandidate:
		btArgs := payloadArgs(p, "start", "end", "h", "min-stocks", "min-limit-ups", "top-k", "max-per-day")
		id := payloadInt(p, "id", 0)
		if id == 0 {
			id = tk.RefID // ref_id 为权威候选 ID（ref_id is the authoritative candidate ID）
		}
		if id > 0 {
			btArgs = append([]string{"--id", strconv.FormatInt(id, 10)}, btArgs...)
		}
		cmdBacktestCandidate(db, btArgs)
	case store.TaskBacktestNightly:
		// A2 配对回测：since（回填当日多候选）+ C3b min-bt-events + A3 max-per-day 等事件/选股参数。
		// §BATCH-BT-PARALLEL：并发度只从 payload 透传，CLI 侧还会按 since/条数再判一次安全边界。
		cmdBacktestCandidate(db, payloadArgs(p,
			"start", "end", "h", "max-per-day", "since", "min-bt-events",
			"min-limit-ups", "top-k", "min-stocks", "backtest-concurrency"))
	case store.TaskBacktestStrategy:
		// 二期：进程内调用 btreplay（bt_strategy 已并入 research 二进制）。
		// English: phase-2 — in-process replay via internal/btreplay.
		o := &btreplay.Options{
			DBPath:  dbPath,
			DataDir: payloadStr(p, "datadir", dataDirOf(dbPath)),
			// 默认起点对齐夜间研究窗口 20230801（§8.6-A）：裸默认 20200101 在 8 年区间上
			// 合成/装配分钟级零反馈，且与候选回测(服务端显式 20230801)不一致——同类操作
			// 不同时间窗会产出不可比的"胜率"，极易误导（2026-08-23 参数审计）。
			Start:       payloadStr(p, "start", "20230801"),
			End:         payloadStr(p, "end", today()),
			Strategy:    payloadStr(p, "kind", "factor"),
			MaxStocks:   payloadIntDef(p, "maxstocks", 300),
			D1Score:     float64(payloadInt(p, "d1", 20)),
			Industry:    payloadStr(p, "industry", "") == "true",
			CandidateID: payloadInt(p, "candidate_id", 0), // 形态候选直读回放（§8.6-B）
			// §节流：payload throttle_ms >0 时逐股 sleep 摊平全量回放瞬时 CPU/内存挤压
			// （夜间 library_replay 由 scheduler 配置 rules.scheduler.replay_throttle_ms 下发）。
			// English: per-stock throttle (ms) to flatten instantaneous load during full replays.
			ThrottleMs: payloadIntDef(p, "throttle_ms", 0),
			// §BATCH-BT-PARALLEL：适配器级并发上限（owner 2026-11-29 裁决「research 都并发」）；
			// replayWorkers 再按适配器数/上限硬钳 1..3。
			Concurrency: int(payloadInt(p, "backtest-concurrency", 1)),
			// §LIB-GATE：缺省 false＝声明要跑库规则却一条都没加载到时**当场判红**（夜间 library_replay
			// 与 optimize 都在此路径）。payload allow_empty_library=true 是唯一的正规出口，
			// 由入队方（调度配置或人工单子）显式写；没有显式表态就静默跑完一整轮，
			// 是 2026-09-25 把"本机无线上库副本时动量 144,420 单"当成"线上跑完一轮"（真值 67,925）的成因。
			// English: default false makes a zero-rule library load fatal; the opt-out has to be an
			// explicit payload key.
			AllowEmptyLibrary: payloadBool(p, "allow_empty_library"),
		}
		// §回测自动增强 A0：payload.backtest → Options.Backtest（入队端只在 enabled 时注入；
		// 缺字段/解析失败 = nil = 增强前旧行为，向后兼容）。
		o.Backtest = payloadBacktest(p)
		// §质控：payload quality=true（夜间 library_replay 全量回放默认开启）时以质控池
		// （剔 ST/退市/多年亏损/地量股）替代全量 StockCodes()，再叠加 maxstocks 截断。
		// English: payload quality=true builds the universe from the quality screen instead of all
		// StockCodes() (used by the nightly full-market library replay).
		if payloadBool(p, "quality") {
			sc := store.DefaultQualityScreen()
			sc.End = o.End
			o.Screen = &sc
		}
		// §B4-PIT（owner 裁决 2026-09-26「幸存者偏差开关：开，默认打开」）：payload 不写
		// point_in_time 键 = nil = 时点池默认生效；仅显式 false 才退回"今天在市"旧口径——
		// 逃生门存在但必须由入队方写出来，不靠缺省漂移（缺省即裁决）。
		// English: §B4-PIT — unset payload key keeps the owner-ruled default (PIT on); only an
		// explicit point_in_time=false opts out.
		if v, ok := p["point_in_time"].(bool); ok {
			o.PointInTime = &v
		}
		// §P2 参数优化任务：payload kind=optimize → 全库扫参模式（网格系统自动推导）。
		// English: kind=optimize → cross-library parameter sweep (auto-derived grid).
		if o.Strategy == "optimize" {
			o.Strategy = "all"
			o.Sweep = &btreplay.SweepConfig{
				Objective: payloadStr(p, "objective", ""),
				TopN:      int(payloadInt(p, "top_n", 0)),
				// §WS-H C2 多重检验校正开关（payload mcc=true 时输出 Bonferroni 校正后 p 简报）
				MCC: payloadBool(p, "mcc"),
			}
		}
		if err := o.Run(); err != nil {
			log.Fatalf("战法库回放失败: %v", err)
		}
	case store.TaskSectorQuadrantOpt:
		// §W10 板块四象限（2026-12-08）：观测/评估表在 live.db，候选表在 trading.db（researchDB）。
		// 这里按"与 quant 同一个姿势"打开 live.db（store.Open 跑的是幂等迁移），跑完即关。
		// 观测行由烘参进程写，本任务只回填前瞻收益并做评估/搜索，不碰实盘常量。
		// English: opens live.db (observation/evaluation) alongside the research DB (candidates), runs
		// backfill + evaluation + threshold search; live trading constants are untouched.
		livePath := filepath.Join(dataDirOf(dbPath), "live.db")
		live, err := store.Open(livePath)
		if err != nil {
			log.Fatalf("四象限任务打开 live.db 失败: %v", err)
		}
		defer live.Close()
		rep, err := research.RunSectorQuadrant(research.SectorQuadrantRunOptions{
			LiveDB: live,
			// 全市场日线在 trading.db（=dbPath 打开的 research 库），live.db 只有持仓/估值票。
			// 回填前瞻收益必须读 db，否则 fwd1/3/5 结构性全 NULL（写回仍落 live.db）。
			// English: full-market daily bars live in trading.db (the research DB); read them from there.
			MarketDB:   db,
			ResearchDB: db,
			TaskID:     *taskID,
			Until:      payloadStr(p, "until", today()),
			MaxEvals:   payloadIntDef(p, "max_evals", 200),
			// 回填是"还旧账"：每晚追 60 个历史观测日足够，旧的会先被追平。
			BackfillDays: payloadIntDef(p, "backfill_days", 60),
			WindowDays:   payloadIntDef(p, "window_days", 0),
			// 缺省写候选；payload no_candidate=true 只评估不出候选（人工先看评估表的用法）。
			WriteCandidate: !payloadBool(p, "no_candidate"),
		})
		if err != nil {
			log.Fatalf("四象限任务失败: %v", err)
		}
		fmt.Printf("SECTOR_QUADRANT_RESULT obs=%d days=%d evals=%d eval_id=%d candidate=%d baseline_obj=%.4f best_obj=%.4f\n",
			rep.ObsRows, rep.Days, rep.Evals, rep.EvalID, rep.CandidateID,
			rep.Baseline.Objective, rep.Best.Objective)
	default:
		log.Fatalf("未知任务类型: %s", tk.Type)
	}
}

// payloadArgs 按给定 key 顺序把 payload 展平为 CLI 参数（--key value；缺失跳过）。
// JSON 数字统一 %f(-1) 格式化避免科学计数/多余小数。
// English: flattens payload into CLI flags in key order (--key value); missing keys are skipped;
// JSON numbers format without exponent or trailing zeros.
func payloadArgs(p map[string]any, keys ...string) []string {
	out := make([]string, 0, len(keys)*2)
	for _, k := range keys {
		v, ok := p[k]
		if !ok || v == nil {
			continue
		}
		switch tv := v.(type) {
		case float64:
			out = append(out, "--"+k, strconv.FormatFloat(tv, 'f', -1, 64))
		case string:
			if tv == "" {
				continue
			}
			out = append(out, "--"+k, tv)
		case bool:
			// §RESEARCH-ZERO-OUTPUT A：Go flag 只认 --key=true|false 单 token；
			// 拆成 "--key false" 会把 false 当首个 positional 并停止后续解析。
			out = append(out, "--"+k+"="+strconv.FormatBool(tv))
		default:
			out = append(out, "--"+k, fmt.Sprint(tv))
		}
	}
	return out
}

// payloadBacktest §回测自动增强 A0：反序列化 payload.backtest → *config.BacktestConfig。
// 缺失/类型错/解析失败/enabled=false 一律返回 nil（=引擎旧行为，前向兼容）；
// 旧 research 二进制遇到 payload 中的未知字段会自动忽略（发布时序无要求）。
// English: decodes payload.backtest into the engine option; any failure or disabled = nil = legacy.
func payloadBacktest(p map[string]any) *config.BacktestConfig {
	v, ok := p["backtest"]
	if !ok || v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var cfg config.BacktestConfig
	if json.Unmarshal(b, &cfg) != nil || !cfg.Enabled {
		return nil
	}
	return &cfg
}

// payloadStr 取字符串参数：缺失或空串回退默认值。
func payloadStr(p map[string]any, key, def string) string {
	if v, ok := p[key].(string); ok && v != "" {
		return v
	}
	return def
}

// payloadBool 取布尔参数：payload 里可能是 bool 或 "true"/"1"/"false" 字符串。
func payloadBool(p map[string]any, key string) bool {
	switch v := p[key].(type) {
	case bool:
		return v
	case string:
		return v == "true" || v == "1"
	case float64:
		return v != 0
	}
	return false
}

// payloadInt 取整数参数：JSON 反序列化后数字统一为 float64，此处转 int64；缺失回退默认值。
func payloadInt(p map[string]any, key string, def int64) int64 {
	if v, ok := p[key].(float64); ok {
		return int64(v)
	}
	return def
}

// payloadIntDef payloadInt 的 int 版本（CLI flag 常为 int）。
func payloadIntDef(p map[string]any, key string, def int) int {
	return int(payloadInt(p, key, int64(def)))
}

// today 当前日期 YYYYMMDD（researchd 已固定 Asia/Shanghai 时区，海外主机不偏移）。
func today() string { return cntime.DayCompactOf(time.Now()) }

// dataDirOf 从库路径推导数据目录（applied_*.json 所在，与 QUANT_DATA_DIR 约定一致）。
func dataDirOf(dbPath string) string {
	dir := "."
	for i := len(dbPath) - 1; i >= 0; i-- {
		if dbPath[i] == '/' {
			dir = dbPath[:i]
			break
		}
	}
	if dir == "" {
		dir = "."
	}
	return dir
}
