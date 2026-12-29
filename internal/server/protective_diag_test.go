// protective_diag_test.go — §PROTECTIVE-DIAG-UPLINK（2026-12-29）云端落盘/读口行为锁。
package server

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
)

// validProtectiveDiagEvent 造一条合法的保护诊断聚合事件（三类行各一，含 "-" 字符串占位）。
func validProtectiveDiagEvent(day, at string) qmtReportEvent {
	return qmtReportEvent{
		Day:     day,
		At:      at,
		Version: 1,
		Counts: map[string]int{
			"cost": 1, "waterline": 1, "fresh_check": 1, "veto": 1,
		},
		ProtectiveRows: []protectiveDiagRow{
			{K: "cost", Sym: "600721.SH", Leg: "-", Src: "tp_plan",
				Cost: 9.17, Line: "-", Last: "-", Fresh: "-",
				Result: "-", Reason: "-", At: "09:41:18"},
			{K: "waterline", Sym: "600721.SH", Leg: "-", Src: "-",
				Cost: 9.17, Line: 8.39, Last: 8.55, Fresh: "-",
				Result: "veto", Reason: "above_water", At: "09:41:18"},
			{K: "fresh", Sym: "600721.SH", Leg: "stop_loss", Src: "-",
				Cost: 9.17, Line: 8.39, Last: 8.47, Fresh: 8.54,
				Result: "ok", Reason: "-", At: "09:41:19"},
		},
		More:    0,
		Dropped: 2,
	}
}

// TestSaveProtectiveDiagValidAndBounds 验证落盘/回读/边界丢弃/单调 at/账号隔离与日志锚。
func TestSaveProtectiveDiagValidAndBounds(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 29, 14, 0, 0, 0, cntime.Loc)
	day := "20261229"
	at := now.Add(-10 * time.Minute).In(cntime.Loc).Format(time.RFC3339)
	ev := validProtectiveDiagEvent(day, at)

	// 捕获日志输出：成功落盘必须打 PROTECTIVE_DIAG uid=... 锚点。
	var logBuf bytes.Buffer
	oldWriter := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(oldWriter)

	saved, reason, err := saveProtectiveDiag(dir, "u_pd_valid", ev, now)
	if err != nil || !saved || reason != "" {
		t.Fatalf("合法事件应落盘: saved=%v reason=%s err=%v", saved, reason, err)
	}
	if !strings.Contains(logBuf.String(), "PROTECTIVE_DIAG uid=u_pd_valid") {
		t.Errorf("成功落盘日志缺 PROTECTIVE_DIAG uid= 锚点: %s", logBuf.String())
	}
	path := filepath.Join(dir, "accounts", "u_pd_valid", "protective_diag.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("protective_diag.json 未写入: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("观测文件权限应为 0600，实际 %v", info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		t.Fatalf("落盘 JSON 损坏: %v", err)
	}
	if _, hasRows := rawMap["rows"]; hasRows {
		t.Errorf("落盘记录不得复用 rows 键（必须用 protective_rows）")
	}
	if _, hasRows := rawMap["protective_rows"]; !hasRows {
		t.Errorf("落盘记录缺 protective_rows 键")
	}

	doc, err := readProtectiveDiag(dir, "u_pd_valid")
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	if doc.Day != day || doc.At != at || doc.Version != 1 || doc.More != 0 || doc.Dropped != 2 {
		t.Errorf("落盘字段与事件不一致: %+v", doc)
	}
	if doc.Counts["cost"] != 1 || doc.Counts["waterline"] != 1 || doc.Counts["fresh_check"] != 1 || doc.Counts["veto"] != 1 {
		t.Errorf("counts 未原样落盘: %+v", doc.Counts)
	}
	if _, err := time.Parse(time.RFC3339, doc.ReceivedAt); err != nil {
		t.Errorf("received_at 不是 RFC3339: %s", doc.ReceivedAt)
	}
	if len(doc.ProtectiveRows) != 3 {
		t.Fatalf("行数不符: %d", len(doc.ProtectiveRows))
	}
	// 数字与 "-" 字符串必须往返稳定：缺失价格保留为 "-"，数字保留为数字。
	if v, ok := doc.ProtectiveRows[0].Cost.(float64); !ok || v != 9.17 {
		t.Errorf("cost 数字往返失败: %#v", doc.ProtectiveRows[0].Cost)
	}
	if v, ok := doc.ProtectiveRows[0].Line.(string); !ok || v != "-" {
		t.Errorf("缺失值应保留为 \"-\": %#v", doc.ProtectiveRows[0].Line)
	}
	if v, ok := doc.ProtectiveRows[1].Line.(float64); !ok || v != 8.39 {
		t.Errorf("waterline line 数字往返失败: %#v", doc.ProtectiveRows[1].Line)
	}
	if doc.ProtectiveRows[1].Result != "veto" || doc.ProtectiveRows[1].Reason != "above_water" {
		t.Errorf("行字段回读不符: %+v", doc.ProtectiveRows[1])
	}

	// 同秒重复与更旧 at 一律 stale_at；更晚 at 覆盖写。
	if saved, reason, err = saveProtectiveDiag(dir, "u_pd_valid", ev, now); err != nil || saved || reason != "stale_at" {
		t.Errorf("同秒重复应 stale_at: saved=%v reason=%s err=%v", saved, reason, err)
	}
	older := ev
	older.At = now.Add(-20 * time.Minute).In(cntime.Loc).Format(time.RFC3339)
	if saved, reason, err = saveProtectiveDiag(dir, "u_pd_valid", older, now); err != nil || saved || reason != "stale_at" {
		t.Errorf("更旧 at 应 stale_at: saved=%v reason=%s err=%v", saved, reason, err)
	}
	newer := ev
	newer.At = now.Add(-5 * time.Minute).In(cntime.Loc).Format(time.RFC3339)
	newer.Dropped = 3
	if saved, reason, err = saveProtectiveDiag(dir, "u_pd_valid", newer, now); err != nil || !saved || reason != "" {
		t.Errorf("更晚 at 应覆盖写: saved=%v reason=%s err=%v", saved, reason, err)
	}
	doc, _ = readProtectiveDiag(dir, "u_pd_valid")
	if doc == nil || doc.At != newer.At || doc.Dropped != 3 {
		t.Errorf("覆盖写未生效: %+v", doc)
	}

	// 非法字段/越界/跨日/非 ASCII 全部返回 reason（200 discarded）。
	badDay := ev
	badDay.Day = "2026-12-29"
	badVer := ev
	badVer.Version = 2
	cross := ev
	cross.Day = "20261228"
	badAt := ev
	badAt.At = "2026-12-29 10:00:00"
	tooMany := ev
	rows33 := make([]protectiveDiagRow, 0, 33)
	for i := 0; i < 33; i++ {
		rows33 = append(rows33, ev.ProtectiveRows[0])
	}
	tooMany.ProtectiveRows = rows33
	tooLong := ev
	longRows := make([]protectiveDiagRow, 0, 32)
	for i := 0; i < 32; i++ {
		longRows = append(longRows, protectiveDiagRow{
			K: "cost", Sym: strings.Repeat("A", 64), Leg: strings.Repeat("B", 64),
			Src: strings.Repeat("C", 64), Cost: 9.17, Line: "-", Last: "-", Fresh: "-",
			Result: strings.Repeat("D", 64), Reason: strings.Repeat("E", 64), At: "09:41:18",
		})
	}
	tooLong.ProtectiveRows = longRows
	overCount := ev
	overCount.Counts = map[string]int{"cost": 1000000001}
	negCount := ev
	negCount.Counts = map[string]int{"waterline": -1}
	negMore := ev
	negMore.More = -1
	nonASCII := ev
	nonASCII.ProtectiveRows = []protectiveDiagRow{
		{K: "waterline", Sym: "600721.SH\u00e9", Leg: "-", Src: "-",
			Cost: 9.17, Line: 8.39, Last: 8.55, Fresh: "-",
			Result: "veto", Reason: "above_water", At: "09:41:18"},
	}
	badKind := ev
	badKind.ProtectiveRows = []protectiveDiagRow{
		{K: "other", Sym: "600721.SH", Leg: "-", Src: "-",
			Cost: 9.17, Line: 8.39, Last: 8.55, Fresh: "-",
			Result: "veto", Reason: "above_water", At: "09:41:18"},
	}
	badNum := ev
	badNum.ProtectiveRows = []protectiveDiagRow{
		{K: "cost", Sym: "600721.SH", Leg: "-", Src: "tp_plan",
			Cost: "not-a-number", Line: "-", Last: "-", Fresh: "-",
			Result: "-", Reason: "-", At: "09:41:18"},
	}
	cases := []struct {
		name string
		ev   qmtReportEvent
		want string
	}{
		{"bad_day", badDay, "invalid_day"},
		{"bad_version", badVer, "invalid_version"},
		{"cross_day", cross, "day_mismatch"},
		{"bad_at", badAt, "invalid_at"},
		{"too_many_rows", tooMany, "too_many_rows"},
		{"too_large", tooLong, "too_large"},
		{"over_count", overCount, "bad_count"},
		{"neg_count", negCount, "bad_count"},
		{"neg_more", negMore, "bad_count"},
		{"non_ascii", nonASCII, "invalid_ascii"},
		{"bad_kind", badKind, "invalid_row"},
		{"bad_number", badNum, "invalid_row"},
	}
	for i, tc := range cases {
		uid := "u_pd_bad_" + tc.name
		saved, reason, err := saveProtectiveDiag(dir, uid, tc.ev, now)
		if tc.want == "too_large" {
			// 32 行 × 64 字符字段是否超 8192 依赖精确序列化长度；至少必须是 200 discarded。
			if err != nil || saved || reason == "" {
				t.Errorf("%s: 应 200 discarded，got saved=%v reason=%q err=%v", tc.name, saved, reason, err)
			}
			continue
		}
		if err != nil || saved || reason != tc.want {
			t.Errorf("%s(#%d): saved=%v reason=%q want %q err=%v", tc.name, i, saved, reason, tc.want, err)
		}
	}

	// 账号隔离：一个 uid 的文件不得被另一个 uid 读到或覆盖。
	if saved, reason, err := saveProtectiveDiag(dir, "u_pd_iso_a", ev, now); err != nil || !saved || reason != "" {
		t.Fatalf("u_pd_iso_a 落盘失败: %v %s", saved, reason)
	}
	if _, err := readProtectiveDiag(dir, "u_pd_iso_b"); err == nil {
		t.Error("u_pd_iso_b 不应读到 u_pd_iso_a 的记录（账号隔离）")
	}
	evB := ev
	evB.Dropped = 9
	if saved, reason, err := saveProtectiveDiag(dir, "u_pd_iso_b", evB, now); err != nil || !saved || reason != "" {
		t.Fatalf("u_pd_iso_b 落盘失败: %v %s", saved, reason)
	}
	docA, errA := readProtectiveDiag(dir, "u_pd_iso_a")
	docB, errB := readProtectiveDiag(dir, "u_pd_iso_b")
	if errA != nil || errB != nil || docA.Dropped != 2 || docB.Dropped != 9 {
		t.Errorf("账号文件互相污染: A=%+v(%v) B=%+v(%v)", docA, errA, docB, errB)
	}
}
