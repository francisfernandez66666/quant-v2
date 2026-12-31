// report_applied_20270101_test.go — WQ5 / §494 回报 attempt 与 applied 分开记录。
package trading

import (
	"testing"
	"time"
)

// TestLastReportAttemptVsApplied 锁：attempt 到达即刷新，applied 仅在真实入账后刷新。
func TestLastReportAttemptVsApplied(t *testing.T) {
	c := &Controller{}
	if !c.Snapshot().LastReportAppliedAt.IsZero() {
		t.Fatal("初始 applied 时间必须为零（缺数不画 0/现在）")
	}
	c.SetLastReport("diagnostic")
	snap := c.Snapshot()
	if snap.LastReportKind != "diagnostic" || snap.LastReportAt.IsZero() {
		t.Fatalf("attempt 应刷新: %+v", snap)
	}
	if !snap.LastReportAppliedAt.IsZero() {
		t.Fatalf("仅 attempt 不得刷新 applied: %+v", snap)
	}
	time.Sleep(time.Millisecond)
	c.SetLastReportApplied("trade")
	snap = c.Snapshot()
	if snap.LastReportAppliedKind != "trade" || snap.LastReportAppliedAt.IsZero() {
		t.Fatalf("applied 应独立刷新: %+v", snap)
	}
	if snap.LastReportAppliedAt.Before(snap.LastReportAt) {
		t.Fatal("applied 时间不得早于 attempt")
	}
}
