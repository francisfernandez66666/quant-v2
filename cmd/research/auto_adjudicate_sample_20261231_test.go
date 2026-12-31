// auto_adjudicate_sample_20261231_test.go — §P1-AUTO-ADJ-LOW-N 有效样本门槛锁（2026-12-31）。
package main

import (
	"testing"

	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

func TestAutoAdjudicateFactorSampleGate(t *testing.T) {
	cases := []struct {
		reason string
		want   string
	}{
		{"B4事件=815 入选=45 平均超额=0.001", ""},
		{"B4事件=815 入选=30 平均超额=0.001", ""},
		{"B4事件=815 入选=29 平均超额=0.001", "b4_sample_low"},
		{"B4事件=20 入选=0 平均超额=0.0000", "b4_sample_low"},
		{"无统计字段", "b4_sample_unproven"},
		{"B4事件=10 入选=20 平均超额=0", "b4_sample_unproven"},
	}
	for _, c := range cases {
		got := autoAdjudicateFactorSampleGate(&store.Candidate{Reason: c.reason})
		if got != c.want {
			t.Fatalf("reason=%q got=%q want=%q (min=%d)", c.reason, got, c.want, research.EvidenceMinTriggers)
		}
	}
}
