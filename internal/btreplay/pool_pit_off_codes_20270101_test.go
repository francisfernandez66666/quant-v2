// pool_pit_off_codes_20270101_test.go -- WQ4 / §493：显式清单 + PointInTime=false
// 的组合必须保留清楚的非 PIT 偏差声明，不能再被显式 Codes 分支静默吞掉。
package btreplay

import (
	"strings"
	"testing"
)

func TestPoolPITExplicitCodesWithPITOffIsDegraded(t *testing.T) {
	db := pitDB(t, true)
	off := false
	o := &Options{DB: db, Start: "20210101", End: "20211231",
		PointInTime: &off, Codes: []string{"600000.SH", "600625.SH"}}
	count, note := runPool(t, o)
	if count != 2 {
		t.Fatalf("显式清单应原样生效，实得 %d", count)
	}
	if !o.pitDegraded {
		t.Fatal("显式清单 + PointInTime=false 必须标记 pitDegraded")
	}
	if !strings.Contains(note, "显式清单") || !strings.Contains(note, "降级") ||
		!strings.Contains(note, "幸存者偏差") {
		t.Fatalf("显式清单 + PIT 关闭必须带偏差声明，实得 %q", note)
	}
}
