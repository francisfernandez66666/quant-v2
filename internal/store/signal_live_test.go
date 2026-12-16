// signal_live_test.go — §SIGNAL-WATCH（2026-12-16）活性登记表读写面。
package store

import "testing"

// TestSignalLiveUpsertIsIdempotent 同一 (user,day,key) 重复写入只留一行且 at 覆盖为最新。
func TestSignalLiveUpsertIsIdempotent(t *testing.T) {
	db := testDB(t)
	first := []SignalLive{{UserID: "u1", Day: "20261216", Key: "buy:600000:n_shape:20261216", At: "2026-12-16T09:30:00+08:00"}}
	if err := db.TouchSignalLive("u1", "20261216", first); err != nil {
		t.Fatalf("touch: %v", err)
	}
	second := []SignalLive{{UserID: "u1", Day: "20261216", Key: "buy:600000:n_shape:20261216", At: "2026-12-16T09:31:00+08:00"}}
	if err := db.TouchSignalLive("u1", "20261216", second); err != nil {
		t.Fatalf("touch 2: %v", err)
	}
	rows, err := db.SignalLiveForDay("u1", "20261216")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("同名键应只有一行, got %d", len(rows))
	}
	if rows[0].At != "2026-12-16T09:31:00+08:00" {
		t.Fatalf("at 应被覆盖为最新, got %q", rows[0].At)
	}
}

// TestSignalLiveBatchIsOneTx 一批多键走单事务；重复键在批内也只落一行。
func TestSignalLiveBatchIsOneTx(t *testing.T) {
	db := testDB(t)
	rows := []SignalLive{
		{UserID: "u1", Day: "20261216", Key: "@chain", At: "2026-12-16T09:30:00+08:00"},
		{UserID: "u1", Day: "20261216", Key: "buy:600000:n_shape:20261216", At: "2026-12-16T09:30:00+08:00"},
		{UserID: "u1", Day: "20261216", Key: "bear:600000", At: "2026-12-16T09:30:00+08:00"},
	}
	if err := db.TouchSignalLive("u1", "20261216", rows); err != nil {
		t.Fatalf("batch: %v", err)
	}
	got, err := db.SignalLiveForDay("u1", "20261216")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("批量应写 3 行, got %d", len(got))
	}
	// 坏行整批拒收：事务内不许出现半批落库。
	bad := []SignalLive{
		{UserID: "u1", Day: "20261216", Key: "buy:600001:n_shape:20261216", At: "2026-12-16T09:31:00+08:00"},
		{UserID: "u1", Day: "20261216", Key: "", At: "2026-12-16T09:31:00+08:00"},
	}
	if err := db.TouchSignalLive("u1", "20261216", bad); err == nil {
		t.Fatal("空键应整批拒绝")
	}
	after, err := db.SignalLiveForDay("u1", "20261216")
	if err != nil {
		t.Fatalf("list after: %v", err)
	}
	if len(after) != 3 {
		t.Fatalf("坏事务不得落任何新行, got %d", len(after))
	}
}

func TestSignalLiveIsPerUser(t *testing.T) {
	db := testDB(t)
	if err := db.TouchSignalLive("u1", "20261216", []SignalLive{
		{Key: "@chain", At: "2026-12-16T09:30:00+08:00"},
	}); err != nil {
		t.Fatalf("touch u1: %v", err)
	}
	if err := db.TouchSignalLive("u2", "20261216", []SignalLive{
		{Key: "@chain", At: "2026-12-16T09:35:00+08:00"},
	}); err != nil {
		t.Fatalf("touch u2: %v", err)
	}
	u1, err := db.SignalLiveForDay("u1", "20261216")
	if err != nil || len(u1) != 1 || u1[0].At != "2026-12-16T09:30:00+08:00" {
		t.Fatalf("u1 行被串账或丢失: %+v err=%v", u1, err)
	}
	u2, err := db.SignalLiveForDay("u2", "20261216")
	if err != nil || len(u2) != 1 || u2[0].At != "2026-12-16T09:35:00+08:00" {
		t.Fatalf("u2 应看到自己的行: %+v err=%v", u2, err)
	}
}

func TestSignalLivePruneByDay(t *testing.T) {
	db := testDB(t)
	for _, day := range []string{"20261001", "20261101", "20261216"} {
		if err := db.TouchSignalLive("u1", day, []SignalLive{
			{Key: "@chain", At: day + "T09:30:00+08:00"},
		}); err != nil {
			t.Fatalf("seed %s: %v", day, err)
		}
	}
	n, err := db.PruneSignalLive("20261101")
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if n != 1 {
		t.Fatalf("应只删 1 条早于保留线的行, got %d", n)
	}
	if got, _ := db.SignalLiveForDay("u1", "20261101"); len(got) != 1 {
		t.Fatal("保留线当天的行不得被删")
	}
	if got, _ := db.SignalLiveForDay("u1", "20261216"); len(got) != 1 {
		t.Fatal("新日行不得被删")
	}
	if got, _ := db.SignalLiveForDay("u1", "20261001"); len(got) != 0 {
		t.Fatal("旧日行应被删")
	}
}
