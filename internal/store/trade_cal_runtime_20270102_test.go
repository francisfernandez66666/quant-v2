// trade_cal_runtime_20270102_test.go — §512/§513 trade_cal 休市日推导与运行时读取行为锁。
package store

import (
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
)

// 2027 非周末休市日（owner 2027-01-02 口径 18 天）。
var closed2027 = []string{
	"20270101",
	"20270205", "20270208", "20270209", "20270210", "20270211", "20270212",
	"20270405",
	"20270503", "20270504", "20270505",
	"20270609", "20270915", "20271001", "20271004", "20271005", "20271006", "20271007",
}

func seedTradeCal2027(t *testing.T, db *DB) {
	t.Helper()
	closed := map[string]bool{}
	for _, d := range closed2027 {
		closed[d] = true
	}
	t0 := time.Date(2027, 1, 1, 0, 0, 0, 0, cntime.Loc)
	t1 := time.Date(2027, 12, 31, 0, 0, 0, 0, cntime.Loc)
	var rows []map[string]any
	for d := t0; !d.After(t1); d = d.AddDate(0, 0, 1) {
		key := d.Format("20060102")
		if d.Weekday() == time.Saturday || d.Weekday() == time.Sunday {
			continue // 周末行先不造（模拟 pydata 只回开市日 + 7 个已知休市日）
		}
		open := 1
		if closed[key] {
			// 只保留 7 个已知休市日（模拟现网 2027 仅 7 个休市工作日）
			if key == "20270101" || key == "20270205" || (key >= "20270208" && key <= "20270212") {
				open = 0
			}
		}
		if !closed[key] {
			rows = append(rows, map[string]any{"cal_date": key, "is_open": 1})
		} else if open == 0 {
			rows = append(rows, map[string]any{"cal_date": key, "is_open": 0})
		}
	}
	if _, err := db.InsertRows("trade_cal", []string{"cal_date", "is_open"}, rows); err != nil {
		t.Fatalf("seed trade_cal: %v", err)
	}
}

func countTradeCal(t *testing.T, db *DB) (total, open, closed int) {
	t.Helper()
	row := db.db.QueryRow(`SELECT COUNT(*),
		COALESCE(SUM(CASE WHEN is_open=1 THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN is_open=0 THEN 1 ELSE 0 END),0) FROM trade_cal`)
	if err := row.Scan(&total, &open, &closed); err != nil {
		t.Fatal(err)
	}
	return
}

func TestSyncTradeCalClosedDays2027(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	seedTradeCal2027(t, db)
	total0, open0, closed0 := countTradeCal(t, db)
	if open0 != 243 || total0 != 250 { // 243 open + 7 closed (无周末行)
		t.Fatalf("fixture shape unexpected total=%d open=%d closed=%d", total0, open0, closed0)
	}
	added, serr := SyncTradeCalClosedDays(db, "20270101", "20271231")
	if serr != nil {
		t.Fatalf("sync: %v", serr)
	}
	// 缺 11 个休市工作日 + 104 个周末行 = 115（夹具未预置周末行）。
	if added != 115 {
		t.Fatalf("应补 115 行（11 休市工作日+104 周末），got %d", added)
	}
	total1, open1, closed1 := countTradeCal(t, db)
	if total1 != 365 || open1 != 243 || closed1 != 122 {
		t.Fatalf("补齐后应 365 行（243 开/122 休），got total=%d open=%d closed=%d", total1, open1, closed1)
	}
	// 幂等：重复执行 added=0，is_open=1 一行不改。
	added2, serr := SyncTradeCalClosedDays(db, "20270101", "20271231")
	if serr != nil || added2 != 0 {
		t.Fatalf("重复执行应幂等 added=0, got added=%d err=%v", added2, serr)
	}
}

func TestSyncTradeCalClosedDaysLookaheadGuard(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	// 只有 2026 年开市日：maxOpen 远小于 today+45 → 拒绝推导且不写行。
	rows := []map[string]any{{"cal_date": "20261231", "is_open": 1}}
	if _, err := db.InsertRows("trade_cal", []string{"cal_date", "is_open"}, rows); err != nil {
		t.Fatal(err)
	}
	if _, serr := SyncTradeCalClosedDays(db, "20270101", "20271231"); serr == nil {
		t.Fatal("maxOpen 不足前瞻窗必须返回 error")
	}
	if total, _, _ := countTradeCal(t, db); total != 1 {
		t.Fatalf("拒绝推导时不得写行, got total=%d", total)
	}
	if _, _, cerr := ClosedDaysFromTradeCal(db, "20270101", "20271231"); cerr == nil {
		t.Fatal("ClosedDaysFromTradeCal 同样必须拒绝覆盖不足")
	}
}

// TestClosedDaysFromTradeCal2027 补齐后从 trade_cal 推导 2027 非周末休市日恰 18 天、覆盖末日 20271231。
func TestClosedDaysFromTradeCal2027(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	seedTradeCal2027(t, db)
	if _, serr := SyncTradeCalClosedDays(db, "20270101", "20271231"); serr != nil {
		t.Fatal(serr)
	}
	closed, coverMax, cerr := ClosedDaysFromTradeCal(db, "20270101", "20271231")
	if cerr != nil {
		t.Fatalf("ClosedDaysFromTradeCal: %v", cerr)
	}
	if coverMax != "20271231" {
		t.Fatalf("coverMax 应 20271231, got %s", coverMax)
	}
	if len(closed) != 18 {
		t.Fatalf("2027 非周末休市日应 18 天, got %d: %v", len(closed), closed)
	}
	got := map[string]bool{}
	for _, d := range closed {
		got[d] = true
	}
	for _, d := range closed2027 {
		if !got[d] {
			t.Fatalf("缺休市日 %s", d)
		}
	}
}
