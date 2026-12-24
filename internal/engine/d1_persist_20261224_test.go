// d1_persist_20261224_test.go — §NSHAPE-EVENT-QUANT D1 落库回归锁：
// ① RetryPending 必须写 state=pending（score=0 占位），正常分写 scored 并可覆盖 pending；
// ② 落库日期/created_at 走北京墙钟，TZ=UTC 宿主不得错日。
package engine

import (
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/store"
)

func TestPersistD1ScoresPendingAndScoredUnderUTCHost(t *testing.T) {
	// 模拟 UTC 宿主：time.Local 指 UTC，cntime 仍固定北京时间。
	origLocal := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = origLocal })

	db, err := store.Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatalf("open trading.db: %v", err)
	}
	defer db.Close()

	before := cntime.Now().Format("2006-01-02")
	if err := persistD1Scores(db, map[string]combat_agent.D1Score{
		"600000": {Code: "600000", Score: 31.5, Reason: "盈喜", Level: "个股"},
		"600001": {Code: "600001", Score: 0, Reason: "LLM失败待重试", RetryPending: true},
	}); err != nil {
		t.Fatalf("persistD1Scores: %v", err)
	}
	after := cntime.Now().Format("2006-01-02")
	if before != after {
		t.Fatalf("测试跨北京午夜，无法稳定断言: before=%s after=%s", before, after)
	}
	row, ok, err := db.D1ScoreOnDate("600001", before)
	if err != nil || !ok {
		t.Fatalf("pending 行未落库: ok=%v err=%v", ok, err)
	}
	if row.State != "pending" || row.Score != 0 || row.Reason != "LLM失败待重试" {
		t.Fatalf("pending 行内容不对: %+v", row)
	}
	okRow, ok, err := db.D1ScoreOnDate("600000", before)
	if err != nil || !ok {
		t.Fatalf("scored 行未落库: ok=%v err=%v", ok, err)
	}
	if okRow.State != "scored" || okRow.Score != 31.5 {
		t.Fatalf("scored 行内容不对: %+v", okRow)
	}
	// 下一轮 LLM 成功：pending 被覆盖为 scored。
	if err := persistD1Scores(db, map[string]combat_agent.D1Score{
		"600001": {Code: "600001", Score: 22, Reason: "修复成功", Level: "个股"},
	}); err != nil {
		t.Fatalf("override persist: %v", err)
	}
	row2, ok, err := db.D1ScoreOnDate("600001", before)
	if err != nil || !ok || row2.State != "scored" || row2.Score != 22 {
		t.Fatalf("覆盖后应为 scored/22: %+v ok=%v err=%v", row2, ok, err)
	}
	// 落库日期必须等于北京今天：用 UTC 日期再查必须为空（若两者当天相同则跳过该断言）。
	utcDay := time.Now().In(time.UTC).Format("2006-01-02")
	if utcDay != before {
		if _, found, _ := db.D1ScoreOnDate("600000", utcDay); found {
			t.Fatalf("D1 落库误用 UTC 日期 %s，应为北京日 %s", utcDay, before)
		}
	}
}

func TestD1RowsForPersistMapping(t *testing.T) {
	rows := d1RowsForPersist(map[string]combat_agent.D1Score{
		"600010": {Code: "600010", Score: -5, Reason: "利空", Level: "板块"},
		"600011": {Code: "600011", Score: 0, Reason: "待重试", RetryPending: true},
	})
	byCode := map[string]store.D1ScoreRow{}
	for _, r := range rows {
		byCode[r.Code] = r
	}
	if r := byCode["600010"]; r.State != "scored" || !r.Blocked {
		t.Fatalf("负分应 scored+Blocked: %+v", r)
	}
	if r := byCode["600011"]; r.State != "pending" || r.Blocked {
		t.Fatalf("RetryPending 应 pending 且不 Blocked: %+v", r)
	}
}
