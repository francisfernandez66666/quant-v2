// discover_config_20261207_test.go — §2026-12-07 十一键 + dedup_crossbatch_exact 的解析锁。
//
// 只锁"配置面真读了"这一件事：写入 config.json 的规则段能被 LoadSchedulerConfig 读回。
// 缺省零值＝legacy 的语义由各包行为腿覆盖，这里不重复。
//
// English: locks that the 2026-12-07 discover knobs (incl. dedup_crossbatch_exact) parse from
// rules.scheduler.nightly.discover.
package config

import (
	"os"
	"path/filepath"
	"testing"
)

// TestDiscoverConfigParsesAllOnKnobs 写一份含"全开"规则的临时配置，断言逐键读回。
func TestDiscoverConfigParsesAllOnKnobs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	const body = `{
	  "rules": {
	    "scheduler": {
	      "enabled": true,
	      "nightly": {
	        "discover": {
	          "availability_policy": "align",
	          "wf_policy": "rolling",
	          "train_days": 63,
	          "test_days": 15,
	          "step_days": 15,
	          "sampler": "bayes",
	          "sampler_seed": 42,
	          "protect_new_days": 20,
	          "fsa_max_freq": 0.15,
	          "vag_llm": true,
	          "dedup_crossbatch_exact": true,
	          "sched_health_max_stale_days": 2
	        }
	      }
	    }
	  }
	}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("写临时配置失败: %v", err)
	}
	d := LoadSchedulerConfig(path).Nightly.Discover
	if d.AvailabilityPolicy != "align" {
		t.Fatalf("availability_policy 期望 align，得 %q", d.AvailabilityPolicy)
	}
	if d.WFPolicy != "rolling" {
		t.Fatalf("wf_policy 期望 rolling，得 %q", d.WFPolicy)
	}
	if d.TrainDays != 63 || d.TestDays != 15 || d.StepDays != 15 {
		t.Fatalf("train/test/step 期望 63/15/15，得 %d/%d/%d", d.TrainDays, d.TestDays, d.StepDays)
	}
	if d.Sampler != "bayes" || d.SamplerSeed != 42 {
		t.Fatalf("sampler/seed 期望 bayes/42，得 %q/%d", d.Sampler, d.SamplerSeed)
	}
	if d.ProtectNewDays != 20 || d.FSAMaxFreq != 0.15 {
		t.Fatalf("protect_new/fsa 期望 20/0.15，得 %d/%v", d.ProtectNewDays, d.FSAMaxFreq)
	}
	if !d.VagLLM || !d.DedupCrossBatchExact {
		t.Fatalf("vag_llm/dedup_crossbatch_exact 期望 true/true，得 %v/%v", d.VagLLM, d.DedupCrossBatchExact)
	}
	if d.SchedHealthMaxStaleDays != 2 {
		t.Fatalf("sched_health_max_stale_days 期望 2，得 %d", d.SchedHealthMaxStaleDays)
	}
}
