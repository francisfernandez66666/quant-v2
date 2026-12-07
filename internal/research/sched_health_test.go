// sched_health_test.go — §SCHED-HEALTH（2026-12-07，方案 §8.4）调度健康探针的行为腿。
//
// 七条用例对应方案 §8.4 的七条断言，重点锁三件事：
//  1. **三态判据**：ok / stale / disabled / missing-step 各自的触发条件；
//  2. **优先级**：disabled > missing-step > stale > ok（顺序错了会把"调度关了"报成"10 天没跑"，
//     让人去查任务队列而不是看总开关）；
//  3. **哨兵语义**：无记录/解析失败 → DaysSince=-1 → stale，绝不冒充"今天跑过"。
//
// English: behavior tests for the pure scheduler-health judge (§8.4).
package research

import (
	"testing"
	"time"
)

// schedNow 固定"当前时刻"，避免用例随机器钟点抖动。
// 取周一 12:00（2026-12-07）——恰好让"2 自然日前"落在周六，与方案 NaturalDays 用例的口径一致。
func schedNow() time.Time {
	return time.Date(2026, 12, 7, 12, 0, 0, 0, time.Local)
}

// TestSchedulerHealthOK 今天刚跑成 → ok（天数 0，未触阈值）。
func TestSchedulerHealthOK(t *testing.T) {
	now := schedNow()
	last := now.Format(schedTSLayout)
	h := EvaluateSchedulerHealth(last, true, true, now, 2)
	if h.Verdict != "ok" {
		t.Fatalf("今天跑过应判 ok，实际 %q（detail=%s）", h.Verdict, h.Detail)
	}
	if h.DaysSince != 0 {
		t.Fatalf("DaysSince 应为 0，实际 %d", h.DaysSince)
	}
}

// TestSchedulerHealthStale 10 天前跑过 → stale（远超阈值 2）。
func TestSchedulerHealthStale(t *testing.T) {
	now := schedNow()
	last := now.AddDate(0, 0, -10).Format(schedTSLayout)
	h := EvaluateSchedulerHealth(last, true, true, now, 2)
	if h.Verdict != "stale" {
		t.Fatalf("10 天前应判 stale，实际 %q", h.Verdict)
	}
	if h.DaysSince != 10 {
		t.Fatalf("DaysSince 应为 10，实际 %d", h.DaysSince)
	}
}

// TestSchedulerHealthDisabled 总开关关掉 → disabled，即使 hasStep=false 也一样
// （这同时锁住了"disabled 优先于 missing-step"）。
func TestSchedulerHealthDisabled(t *testing.T) {
	now := schedNow()
	last := now.Format(schedTSLayout)
	h := EvaluateSchedulerHealth(last, false, false, now, 2)
	if h.Verdict != "disabled" {
		t.Fatalf("调度关闭应判 disabled，实际 %q", h.Verdict)
	}
}

// TestSchedulerHealthMissingStep 调度开着但 steps 里没有 discover_factors → missing-step，
// 且优先于 stale（哪怕 lastRun 已经是 10 天前）。
func TestSchedulerHealthMissingStep(t *testing.T) {
	now := schedNow()
	last := now.AddDate(0, 0, -10).Format(schedTSLayout)
	h := EvaluateSchedulerHealth(last, true, false, now, 2)
	if h.Verdict != "missing-step" {
		t.Fatalf("步骤缺失应判 missing-step，实际 %q", h.Verdict)
	}
}

// TestSchedulerHealthEmptyTasks 一条 done 记录都没有 → stale，且 DaysSince 必须是 -1 哨兵
// （0 会被读成"今天跑过"，那正是"从没跑成过"要暴露的反面）。
func TestSchedulerHealthEmptyTasks(t *testing.T) {
	h := EvaluateSchedulerHealth("", true, true, schedNow(), 2)
	if h.Verdict != "stale" {
		t.Fatalf("无任何完成记录应判 stale，实际 %q", h.Verdict)
	}
	if h.DaysSince != -1 {
		t.Fatalf("无记录时 DaysSince 必须是 -1 哨兵，实际 %d", h.DaysSince)
	}
	if h.Detail != "no task" {
		t.Fatalf("无记录的 detail 应为 no task，实际 %q", h.Detail)
	}
}

// TestSchedulerHealthPriority 三件坏事同时成立（关了 + 步骤缺 + 10 天没跑）→ 必须报最根本的 disabled。
// 这条锁的是 switch 的 case 顺序：顺序一改，运维就被引去改 steps。
func TestSchedulerHealthPriority(t *testing.T) {
	now := schedNow()
	last := now.AddDate(0, 0, -10).Format(schedTSLayout)
	h := EvaluateSchedulerHealth(last, false, false, now, 2)
	if h.Verdict != "disabled" {
		t.Fatalf("三态同时成立必须判 disabled（最高优先），实际 %q", h.Verdict)
	}
}

// TestSchedulerHealthNaturalDays 2 个自然日前（跨周六周日）→ DaysSince==2 且判 stale。
// 锁的是**自然日**口径（不是交易日）：周末累积到 2 属预期，首版不引入交易日历。
func TestSchedulerHealthNaturalDays(t *testing.T) {
	now := schedNow() // 2026-12-07 周一
	last := now.AddDate(0, 0, -2).Format(schedTSLayout)
	h := EvaluateSchedulerHealth(last, true, true, now, 2)
	if h.DaysSince != 2 {
		t.Fatalf("跨周末 2 自然日应得 DaysSince=2，实际 %d", h.DaysSince)
	}
	if h.Verdict != "stale" {
		t.Fatalf("达到容忍上限（2 天）即应判 stale，实际 %q", h.Verdict)
	}
}
