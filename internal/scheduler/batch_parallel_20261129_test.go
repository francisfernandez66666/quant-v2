// §BATCH-BT-PARALLEL（2026-11-29）：夜间批量候选回测并发的行为锁。
// 只锁新边界——worker 单槽/抢占/看门狗语义不变，并发度只能从配置经 payload 透传。
package scheduler

import (
	"encoding/json"
	"testing"

	"quant-trading-v2/internal/config"
)

// TestNightlyBacktestPayloadConcurrency 并发键必须从 SchedulerConfig 透传到 run-task payload，
// 否则配置页改了值而 CLI 永远按默认 1 跑（本仓已登记过多起「死键」事故）。
func TestNightlyBacktestPayloadConcurrency(t *testing.T) {
	cfg := config.DefaultSchedulerConfig()
	cfg.BacktestCandidateConcurrency = 2
	var p map[string]any
	if err := json.Unmarshal([]byte(nightlyBacktestPayload(cfg, "20261129")), &p); err != nil {
		t.Fatalf("payload 不是合法 JSON: %v", err)
	}
	if p["backtest-concurrency"] != float64(2) {
		t.Errorf("payload 应带 backtest-concurrency=2, got %v", p["backtest-concurrency"])
	}
	if p["since"] != "20261129" {
		t.Errorf("批量语义 since 丢失: %v", p["since"])
	}
}

// TestLastAvgExcess 结果取值必须是最后一条平均值：并发批量完成后 CLI 会打一条汇总行，
// 若仍取第一条，任务结果会随 goroutine 完成顺序漂移。
func TestLastAvgExcess(t *testing.T) {
	out := "回测候选 #1 平均超额=0.0100\n回测候选 #2 平均超额=-0.0200\n批量 B4 回测完成: 候选=2 并发=2 平均超额=-0.0050"
	if got := lastAvgExcess(out); got != -0.0050 {
		t.Errorf("应取最后一条汇总 -0.0050, got %.4f", got)
	}
	if got := lastAvgExcess("候选 #7 平均超额=0.0300"); got != 0.0300 {
		t.Errorf("单候选旧行为不应变化, got %.4f", got)
	}
	if got := lastAvgExcess("无平均超额"); got != 0 {
		t.Errorf("缺测应为 0, got %.4f", got)
	}
}
