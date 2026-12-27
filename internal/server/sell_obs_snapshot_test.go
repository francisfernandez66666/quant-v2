package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
)

func TestSaveSellObsSnapshotValidationAndMonotonicity(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	day := now.In(cntime.Loc).Format("20060102")
	at := now.Add(-30 * time.Second).In(cntime.Loc).Format(time.RFC3339)
	ev := qmtReportEvent{
		Day:             day,
		At:              at,
		Snapshot:        "SELL_OBS_SNAP v=1 day=" + day + " at=1700000000 n=0",
		StrategyVersion: "vtest",
	}
	saved, reason, err := saveSellObsSnapshot(dir, "u_test", ev, now)
	if err != nil || !saved || reason != "" {
		t.Fatalf("合法快照应落盘: saved=%v reason=%s err=%v", saved, reason, err)
	}
	path := filepath.Join(dir, "accounts", "u_test", "sell_obs_snapshot.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("快照文件未写入: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("快照文件权限应为 0600，实际 %v", info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc sellObsSnapshot
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("落盘 JSON 损坏: %v", err)
	}
	if doc.Day != day || doc.At != at || doc.StrategyVersion != "vtest" || doc.Snapshot != ev.Snapshot {
		t.Errorf("落盘字段与事件不一致: %+v", doc)
	}
	if _, err := time.Parse(time.RFC3339, doc.ReceivedAt); err != nil {
		t.Errorf("received_at 不是 RFC3339: %s", doc.ReceivedAt)
	}

	// 同日更旧的 at 不得倒退覆盖。
	old := ev
	old.At = now.Add(-10 * time.Minute).In(cntime.Loc).Format(time.RFC3339)
	saved, reason, err = saveSellObsSnapshot(dir, "u_test", old, now)
	if err != nil || saved || reason != "stale_at" {
		t.Errorf("旧 at 应被跳过: saved=%v reason=%s err=%v", saved, reason, err)
	}

	// 非今日、畸形快照、坏 at 一律丢弃且不落盘。
	stale := ev
	stale.Day = "20200101"
	stale.Snapshot = "SELL_OBS_SNAP v=1 day=20200101 at=1700000000 n=0"
	saved, reason, err = saveSellObsSnapshot(dir, "u_test", stale, now)
	if err != nil || saved || reason != "stale_day" {
		t.Errorf("跨日应丢弃: saved=%v reason=%s err=%v", saved, reason, err)
	}
	bad := ev
	bad.Snapshot = "not a snapshot"
	saved, reason, err = saveSellObsSnapshot(dir, "u_test", bad, now)
	if err != nil || saved || reason != "invalid" {
		t.Errorf("畸形快照应拒收: saved=%v reason=%s err=%v", saved, reason, err)
	}
	bad = ev
	bad.At = "not-rfc3339"
	saved, reason, err = saveSellObsSnapshot(dir, "u_test", bad, now)
	if err != nil || saved || reason != "invalid" {
		t.Errorf("坏 at 应拒收: saved=%v reason=%s err=%v", saved, reason, err)
	}
}

// 中文：跨日后同日快照覆盖写入，旧日文件不阻塞新写入。
func TestSaveSellObsSnapshotOverwritesAfterDayRollover(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	day := now.In(cntime.Loc).Format("20060102")
	oldDay := now.AddDate(0, 0, -1).In(cntime.Loc).Format("20060102")
	path := filepath.Join(dir, "accounts", "u_roll", "sell_obs_snapshot.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	staleDoc := sellObsSnapshot{Day: oldDay, At: now.Format(time.RFC3339),
		ReceivedAt: now.Format(time.RFC3339), Snapshot: "SELL_OBS_SNAP v=1 day=" + oldDay + " at=1 n=0"}
	body, _ := json.Marshal(staleDoc)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	ev := qmtReportEvent{Day: day, At: now.Add(-time.Second).In(cntime.Loc).Format(time.RFC3339),
		Snapshot: "SELL_OBS_SNAP v=1 day=" + day + " at=1700000000 n=0"}
	saved, reason, err := saveSellObsSnapshot(dir, "u_roll", ev, now)
	if err != nil || !saved {
		t.Fatalf("跨日应覆盖: saved=%v reason=%s err=%v", saved, reason, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"day": "`+day+`"`) {
		t.Errorf("跨日覆盖失败: %s", string(raw))
	}
}

// 中文：快照 v2 仍走同一事件/字段面，云端只校验 SELL_OBS_SNAP 前缀与 day/at 位置。
func TestSaveSellObsSnapshotAcceptsV2(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	day := now.In(cntime.Loc).Format("20060102")
	at := now.Add(-20 * time.Second).In(cntime.Loc).Format(time.RFC3339)
	v2 := "SELL_OBS_SNAP v=2 day=" + day + " at=1700000000 n=2 " +
		"e=stop_loss|300489.SZ|1000.0|2|9.0|9.5|1000.0|pending " +
		"b=300489.SZ|1000.0|1060.0|2|new"
	ev := qmtReportEvent{Day: day, At: at, Snapshot: v2, StrategyVersion: "vtest"}
	saved, reason, err := saveSellObsSnapshot(dir, "u_v2", ev, now)
	if err != nil || !saved || reason != "" {
		t.Fatalf("v2 快照应落盘: saved=%v reason=%s err=%v", saved, reason, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "accounts", "u_v2", "sell_obs_snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), v2) {
		t.Errorf("v2 快照内容未原样落盘")
	}
}
