package data

import (
	"strings"
	"testing"
	"time"
)

var lineageT0 = time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)

// §EVAL05：血缘哈希稳定、缺字段拒绝。
func TestDataLineageStable(t *testing.T) {
	a, err := NewLineage("batch-1", "sina", lineageT0, lineageT0, []byte("600000.SH,10.00"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewLineage("batch-1", "sina", lineageT0, lineageT0, []byte("600000.SH,10.00"))
	if err != nil {
		t.Fatal(err)
	}
	if a != b || a.ContentHash == "" || len(a.ContentHash) != 64 {
		t.Fatalf("lineage not stable: %+v vs %+v", a, b)
	}
	if err := a.Validate(); err != nil {
		t.Fatalf("valid lineage rejected: %v", err)
	}
	c, err := NewLineage("batch-1", "sina", lineageT0, lineageT0, []byte("different"))
	if err != nil {
		t.Fatal(err)
	}
	if c.ContentHash == a.ContentHash {
		t.Fatal("payload change must change content_hash")
	}
	bad := a
	bad.BatchID = ""
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "incomplete lineage") {
		t.Fatalf("missing batch_id must fail: %v", err)
	}
}

// §EVAL05：双源偏差 bps 与缺数 unknown（不画 0）。
func TestCrossSourceDeviation(t *testing.T) {
	res := CrossSourceCompare(CrossSourceQuote{Price: 10.10, AgeSec: 5, Available: true},
		CrossSourceQuote{Price: 10.00, AgeSec: 6, Available: true}, 60)
	if res.Missing || res.Unknown || res.Stale {
		t.Fatalf("unexpected flags: %+v", res)
	}
	if res.DeviationBps < 99.99 || res.DeviationBps > 100.01 {
		t.Fatalf("deviation bps=%.2f want ~100", res.DeviationBps)
	}
	miss := CrossSourceCompare(CrossSourceQuote{Price: 10.1, Available: true},
		CrossSourceQuote{Available: false}, 60)
	if !miss.Missing || !miss.Unknown {
		t.Fatalf("missing source must be unknown, got %+v", miss)
	}
	stale := CrossSourceCompare(CrossSourceQuote{Price: 10, AgeSec: 100, Available: true},
		CrossSourceQuote{Price: 10, AgeSec: 1, Available: true}, 60)
	if !stale.Stale {
		t.Fatal("age over max must mark stale")
	}
}

// §EVAL05：异常值分类（板宽/价格/成交量/停牌与休市豁免）。
func TestAnomaly(t *testing.T) {
	cases := []struct {
		name                   string
		price, pct, vol, limit float64
		halted, active         bool
		want                   string
	}{
		{"normal", 10, 1.5, 1000, 10, false, true, ""},
		{"halted_unknown", 0, 0, 0, 10, true, true, "unknown"},
		{"closed_unknown", 10, 0, 0, 10, false, false, "unknown"},
		{"bad_price", 0, 0, 1000, 10, false, true, "bad_price"},
		{"over_10pct", 11, 10.5, 1000, 10, false, true, "pct_beyond_board_limit"},
		{"within_20pct_on_20_board", 12, 20, 1000, 20, false, true, ""},
		{"beyond_30_board", 13.5, 35, 1000, 30, false, true, "pct_beyond_board_limit"},
		{"zero_volume", 10, 0, 0, 10, false, true, "zero_volume"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyAnomaly(tc.price, tc.pct, tc.vol, tc.limit, tc.halted, tc.active); got != tc.want {
				t.Fatalf("ClassifyAnomaly=%q want %q", got, tc.want)
			}
		})
	}
}
