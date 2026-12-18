package main

import (
	"encoding/json"
	"testing"
)

// 中文：DISCOVER_SUMMARY 固定 10 键 JSON 的形状与计数值断言。
func TestDiscoverSummaryLineFormat(t *testing.T) {
	line := discoverSummaryJSON(1, 3, 2, 1, 0, 1, 1, 1, 2, "")
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("bad json: %v (%s)", err, line)
	}
	wantKeys := []string{"saved", "results", "reason", "s2_exact", "s2_near_batch",
		"s2_near_history", "guard_reject", "s3_change_gate", "c4_hysteresis", "near_live"}
	if len(m) != len(wantKeys) {
		t.Fatalf("want exactly %d keys, got %d: %v", len(wantKeys), len(m), m)
	}
	for _, k := range wantKeys {
		if _, ok := m[k]; !ok {
			t.Fatalf("missing key %s", k)
		}
	}
	if m["saved"].(float64) != 1 || m["results"].(float64) != 3 || m["near_live"].(float64) != 2 {
		t.Fatalf("counters mismatch: %v", m)
	}
	line0 := discoverSummaryJSON(0, 1, 0, 0, 1, 0, 0, 0, 1, "s2_near_history")
	if err := json.Unmarshal([]byte(line0), &m); err != nil || m["reason"] != "s2_near_history" {
		t.Fatalf("reason mismatch: %v %v", err, m)
	}
}
