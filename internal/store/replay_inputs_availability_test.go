// replay_inputs_availability_test.go — §DATA-WINDOW-ALIGN 2026-12-07：EarliestDateCol 兼容锁。
//
// EarliestDateCol 是数据期对齐的探测底腿：表名/列名只来自 research 包内部白名单，
// 但这里仍做裸标识符校验（防上游被改坏时变成注入面）。modernc.org/sqlite 对 MIN() 的返回值
// 可能是 string 或 []byte，nil 表示空表——三种都要折成安全的 string/""，且 SQL 错误**不许 panic**
// （探测失败只意味着"这一维对齐不了"，不该把整条发现链打断）。
//
// English: lock EarliestDateCol — identifier-validated probe that folds []byte/string/nil(SQL error)
// into a safe string and never panics.
package store

import (
	"path/filepath"
	"testing"
)

// TestEarliestDateColHandlesByte 断言 MIN 结果无论驱动返回 string 还是 []byte 都折成正确日期。
func TestEarliestDateColHandlesByte(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "edc.db"))
	if err != nil {
		t.Fatalf("开库失败: %v", err)
	}
	defer db.Close()

	// 空表：应为空串而不是崩。
	if got := db.EarliestDateCol("d1_scores", "date"); got != "" {
		t.Fatalf("空表应返回空串，得 %q", got)
	}
	// 写入两日 D1，取 MIN(date)。
	if err := db.UpsertD1Scores("20260510", []D1ScoreRow{{Code: "600519.SH", Score: 1}}); err != nil {
		t.Fatalf("写 d1 失败: %v", err)
	}
	if err := db.UpsertD1Scores("20260511", []D1ScoreRow{{Code: "000001.SZ", Score: 1}}); err != nil {
		t.Fatalf("写 d1 失败: %v", err)
	}
	if got := db.EarliestDateCol("d1_scores", "date"); got != "20260510" {
		t.Fatalf("最早日期应为 20260510（string/[]byte 两种驱动形态都要折对），得 %q", got)
	}

	// 负锁：非法标识符直接返回空串（不拼进 SQL，不 panic）。
	if got := db.EarliestDateCol("d1_scores; DROP TABLE d1_scores", "date"); got != "" {
		t.Fatalf("非法表名应返回空串，得 %q", got)
	}
	// 负锁：错列名（表中不存在）返回空串且不 panic。
	if got := db.EarliestDateCol("d1_scores", "trade_date"); got != "" {
		t.Fatalf("错列名应返回空串且不 panic，得 %q", got)
	}
}
