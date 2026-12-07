// dedup_wiring_20261207_test.go — §COMBO-SEARCH 跨批次去重配置面接线锁。
//
// 背景（2026-12-07 收口发现）：`--dedup-crossbatch-exact` 一度只有 CLI 旗标，
// 配置里写了 `dedup_crossbatch_exact=true` 也不生效——调度链根本不把它放进 payload。
// 本用例锁死"配置 → payload"这条透传：开=true 时键必须进去，缺省 false 时键必须缺席
// （缺席＝CLI 缺省＝老口径，逐字节不变）。
//
// English: locks the dedup_crossbatch_exact config→payload wiring — present when true, absent when
// false (absent means legacy default). Also asserts the full "all-on" knob set passes through.
package scheduler

import (
	"encoding/json"
	"testing"

	"quant-trading-v2/internal/config"
)

// discoverPayloadMap 调 discoverVariantPayload 并把 payload 解成 map（便于逐键断言）。
func discoverPayloadMap(t *testing.T, cfg config.SchedulerConfig) map[string]any {
	t.Helper()
	_, js, ok := discoverVariantPayload(cfg, "20261207", 0)
	if !ok {
		t.Fatalf("discoverVariantPayload 返回 ok=false")
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(js), &m); err != nil {
		t.Fatalf("payload 不是合法 JSON: %v (%s)", err, js)
	}
	return m
}

// TestDedupCrossBatchExactWiring 开=true 时键进 payload；缺省 false 时键缺席（老口径）。
func TestDedupCrossBatchExactWiring(t *testing.T) {
	var cfg config.SchedulerConfig
	// 缺省：键必须缺席（否则会改写老口径去重行为）
	m := discoverPayloadMap(t, cfg)
	if _, has := m["dedup-crossbatch-exact"]; has {
		t.Fatalf("缺省（false）时 payload 不应含 dedup-crossbatch-exact，实际=%v", m["dedup-crossbatch-exact"])
	}
	// 显式开：键必须为 true
	cfg.Nightly.Discover.DedupCrossBatchExact = true
	m = discoverPayloadMap(t, cfg)
	if v, has := m["dedup-crossbatch-exact"]; !has || v != true {
		t.Fatalf("开=true 时 payload 必须含 dedup-crossbatch-exact=true，实际 has=%v v=%v", has, v)
	}
}

// TestAllOnKnobsPassThrough 一次性锁住"全开"七项的 payload 透传（防止某一项悄悄没接）。
// 只锁键存在与关键取值，不重复测采样器/滚动折的数值逻辑（那在 research 包）。
// English: the full "all-on" knob set must reach the payload.
func TestAllOnKnobsPassThrough(t *testing.T) {
	var cfg config.SchedulerConfig
	d := &cfg.Nightly.Discover
	d.AvailabilityPolicy = "align"
	d.WFPolicy = "rolling"
	d.TrainDays, d.TestDays, d.StepDays = 63, 15, 15
	d.Sampler = "bayes"
	d.SamplerSeed = 42
	d.ProtectNewDays = 20
	d.FSAMaxFreq = 0.15
	d.VagLLM = true
	d.DedupCrossBatchExact = true
	m := discoverPayloadMap(t, cfg)
	want := map[string]any{
		"availability-policy":    "align",
		"wf-policy":              "rolling",
		"train-days":             float64(63),
		"test-days":              float64(15),
		"step-days":              float64(15),
		"sampler":                "bayes",
		"sampler-seed":           float64(42),
		"protect-new":            float64(20),
		"fsa-max-freq":           0.15,
		"vag-llm":                true,
		"dedup-crossbatch-exact": true,
	}
	for k, v := range want {
		if got, has := m[k]; !has || got != v {
			t.Fatalf("payload 键 %s 期望 %v，实际 has=%v got=%v", k, v, has, got)
		}
	}
}
