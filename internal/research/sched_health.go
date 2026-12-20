// sched_health.go — §SCHED-HEALTH（2026-12-07，方案 §8）调度健康探针的纯判据。
//
// 背景：2026-12 月台账零 discover 记录，而系统"看起来一切正常"。这类失效最贵的地方在于
// **它没有任何报错**——没有任务跑，就没有失败，也就没有告警。本文件只回答一个问题：
// 夜间发现链"最近一次真的跑成"是什么时候；跑不成是**关了**、**步骤缺了**、还是**卡住了**。
//
// 三条设计纪律：
//  1. **只做判据，不做动作**：探针绝不改配置、不改任务状态（§312 ④ 有负锁）。
//  2. **时间锚取 finished_at 而不是 updated_at**：updated_at 在 requeue/preempt/started 任何
//     状态变更时都会刷新，用它会把"被反复重排但一次没跑完"读成"刚刚跑过"——那正是要暴露的形态。
//  3. **没有记录 = stale（哨兵 -1），不是 ok**："从没跑成过"和"刚跑过"是两个极端，不能共用读数。
//
// English: pure judge for the nightly discovery scheduler health (§8). Read-only by construction;
// anchors on finished_at (not updated_at) so a perpetually requeued task cannot masquerade as fresh.
package research

import (
	"time"

	"quant-trading-v2/internal/cntime"
)

// SchedHealth 调度健康读数（三态 + detail，直接给运维与门禁读）。
// English: scheduler health readout.
type SchedHealth struct {
	LastRunAt string // 最近一次 status='done' 的 discover 的 finished_at（"2006-01-02 15:04:05"）
	DaysSince int    // 距今天数；无记录/无法解析时 -1（哨兵，不是 0）
	Enabled   bool   // 调度总开关（config rules.scheduler.enabled）
	HasStep   bool   // nightly.steps 里是否有 discover_factors
	Verdict   string // ok | stale | disabled | missing-step
	Detail    string // 人读说明（"no task" / "step missing" 等）
}

// schedTSLayout 与 research_tasks.finished_at 的落库格式一致（cntime 的秒级形态）。
const schedTSLayout = "2006-01-02 15:04:05"

// EvaluateSchedulerHealth 纯函数：优先级 **disabled > missing-step > stale > ok**。
//
// 为什么 disabled 在最高位：调度关了是"更根本的原因"——步骤在不在、多久没跑都无所谓，
// 报 missing-step 会把人引去改 steps，而真问题是总开关。同理 missing-step 高于 stale：
// 步骤缺了就是每天都不会跑，报"已经 10 天没跑"会让人去查任务队列。
//
// maxStaleDays <= 0 时按默认 2 天处理（0 表示"未配置"，不是"必须今天跑过"）。
// DaysSince 按**自然日**算：周末会累积到 2，属预期；按交易日算需要引入交易日历，首版不做。
//
// English: pure judge with fixed priority disabled > missing-step > stale > ok; natural days.
func EvaluateSchedulerHealth(lastRun string, enabled, hasStep bool, now time.Time, maxStaleDays int) SchedHealth {
	if maxStaleDays <= 0 {
		maxStaleDays = 2
	}
	out := SchedHealth{LastRunAt: lastRun, DaysSince: -1, Enabled: enabled, HasStep: hasStep}

	// 有记录且能解析才算出天数；解析失败保持 -1（"读数不可用"不是"今天刚跑过"）。
	if lastRun != "" {
		if t, err := time.ParseInLocation(schedTSLayout, lastRun, cntime.Loc); err == nil {
			out.DaysSince = int(now.Sub(t).Hours() / 24)
			if out.DaysSince < 0 {
				// 未来时间戳（钟差/手改）按 0 处理：不因为一条脏记录就报 stale。
				out.DaysSince = 0
			}
		} else {
			out.Detail = "last_run_unparsable"
		}
	} else {
		out.Detail = "no task"
	}

	switch {
	case !enabled:
		out.Verdict = "disabled"
		out.Detail = "scheduler disabled"
	case !hasStep:
		out.Verdict = "missing-step"
		out.Detail = "nightly steps missing discover_factors"
	case out.DaysSince < 0:
		// 从没跑成过 / 时间戳读不出：一律 stale（不能因为"没有读数"就判 ok）。
		out.Verdict = "stale"
		if out.Detail == "" {
			out.Detail = "no completed run recorded"
		}
	case out.DaysSince >= maxStaleDays:
		// 阈值语义是"容忍天数"：达到上限即报，不在第 maxStaleDays+1 天才报。
		// 方案 §8.4 的 NaturalDays 用例明文要求"2 自然日前（阈值 2）即 stale"。
		out.Verdict = "stale"
		out.Detail = "last done run too old"
	default:
		out.Verdict = "ok"
	}
	return out
}
