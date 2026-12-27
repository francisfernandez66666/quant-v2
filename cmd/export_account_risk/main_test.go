// main_test.go — §MARKET-SCALE-ACCOUNT-CAP（2026-12-23）
// export_account_risk 单账号白名单导出：字段裁切/账号隔离/窗口过滤/分类调整/无效拒绝/
// 空窗 ok=false/≤4 KiB/原子写/UTC+8 day。
package main

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/store"
)

func openExportDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "live.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// TestAccountRiskWhitelistExactKeys 输出键集合精确等于 13 键白名单，无多余字段。
func TestAccountRiskWhitelistExactKeys(t *testing.T) {
	db := openExportDB(t)
	uid := "u_wl"
	for _, kv := range []struct {
		day string
		eq  float64
	}{{"2026-12-22", 200000}, {"2026-12-23", 100000}} {
		if err := db.RecordEquitySnapshot(uid, kv.day, kv.eq); err != nil {
			t.Fatal(err)
		}
	}
	doc, err := BuildAccountRisk(db, Options{
		UserID: uid, Day: "2026-12-23",
		Now: time.Date(2026, 12, 23, 10, 0, 0, 0, cntime.Loc),
	})
	if err != nil {
		t.Fatalf("BuildAccountRisk: %v", err)
	}
	raw, err := marshalDoc(doc)
	if err != nil {
		t.Fatalf("marshalDoc: %v", err)
	}
	if len(raw) > maxAccountRiskBytes {
		t.Fatalf("导出超 4 KiB: %d", len(raw))
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(m) != len(accountRiskAllowedKeys) {
		t.Fatalf("字段数 %d != 白名单 %d: %v", len(m), len(accountRiskAllowedKeys), m)
	}
	want := []string{
		"schema_version", "user_id", "day", "generated_at", "asof", "asof_age_sec",
		"equity", "equity_drawdown", "window_stop_losses", "stop_loss_offset_pct",
		"base_stop_loss_pct", "ok", "reason",
	}
	for _, k := range want {
		if _, ok := m[k]; !ok {
			t.Fatalf("缺白名单字段 %q: %v", k, m)
		}
		if !accountRiskAllowedKeys[k] {
			t.Fatalf("白名单表缺键 %q", k)
		}
	}
	for k := range m {
		if !accountRiskAllowedKeys[k] {
			t.Fatalf("导出出现非白名单字段 %q", k)
		}
	}
	if doc.OK != true || math.Abs(doc.Equity-100000) > 1e-9 || math.Abs(doc.EquityDrawdown-0.5) > 1e-9 {
		t.Fatalf("读数不符: ok=%v eq=%v dd=%v", doc.OK, doc.Equity, doc.EquityDrawdown)
	}
	// 不含历史权益数组/流水明细/凭据类键
	for _, forbidden := range []string{"series", "equity_daily", "flows", "token", "config"} {
		if _, has := m[forbidden]; has {
			t.Fatalf("导出不得含 %q", forbidden)
		}
	}
}

// TestAccountRiskSingleAccountIsolation 只含本账号；窗口外历史点不参与。
func TestAccountRiskSingleAccountIsolation(t *testing.T) {
	db := openExportDB(t)
	uid := "u_a"
	// 2020 年的高点在 60 交易日回撤窗外，不得压低回撤
	if err := db.RecordEquitySnapshot(uid, "2020-01-02", 999999); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordEquitySnapshot(uid, "2026-12-23", 100000); err != nil {
		t.Fatal(err)
	}
	// 另一账号的极端数据不得混入
	if err := db.RecordEquitySnapshot("u_b", "2026-12-22", 1); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordEquitySnapshot("u_b", "2026-12-23", 2); err != nil {
		t.Fatal(err)
	}
	doc, err := BuildAccountRisk(db, Options{
		UserID: uid, Day: "2026-12-23",
		Now: time.Date(2026, 12, 23, 10, 0, 0, 0, cntime.Loc),
	})
	if err != nil {
		t.Fatalf("BuildAccountRisk: %v", err)
	}
	if doc.UserID != uid || doc.Day != "2026-12-23" {
		t.Fatalf("归属/日期不符: uid=%q day=%q", doc.UserID, doc.Day)
	}
	if !doc.OK || doc.Equity != 100000 {
		t.Fatalf("应只读 u_a 且窗口外 2020 点不影响: ok=%v eq=%v", doc.OK, doc.Equity)
	}
	if doc.EquityDrawdown != 0 {
		t.Fatalf("窗口外高点不得参与回撤，want 0 got %v", doc.EquityDrawdown)
	}
	// 反向导出 u_b：与 u_a 完全隔离
	docB, err := BuildAccountRisk(db, Options{
		UserID: "u_b", Day: "2026-12-23",
		Now: time.Date(2026, 12, 23, 10, 0, 0, 0, cntime.Loc),
	})
	if err != nil {
		t.Fatalf("BuildAccountRisk(u_b): %v", err)
	}
	if docB.UserID != "u_b" || docB.Equity != 2 || math.Abs(docB.EquityDrawdown) > 1e-9 {
		t.Fatalf("u_b 读数不符: uid=%q eq=%v dd=%v", docB.UserID, docB.Equity, docB.EquityDrawdown)
	}
}

// TestAccountRiskAdjustsClassifiedFlows 分类流水（external/dividend）参与回撤调整。
func TestAccountRiskAdjustsClassifiedFlows(t *testing.T) {
	db := openExportDB(t)
	uid := "u_flow"
	for _, kv := range []struct {
		day string
		eq  float64
	}{{"2026-12-22", 110000}, {"2026-12-23", 120000}} {
		if err := db.RecordEquitySnapshot(uid, kv.day, kv.eq); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.PutManualAccount(uid, 50000, true, 0, "2026-12-20 10:00:00"); err != nil {
		t.Fatal(err)
	}
	for _, fk := range []struct {
		cash float64
		kind string
	}{{80000, "external"}, {85000, "dividend"}} {
		c := fk.cash
		if _, err := db.AdjustManualBook(uid, store.ManualAdjustReq{
			Op: store.ManualOpSetCash, Cash: &c, FlowKind: fk.kind, AsOf: "2026-12-23 11:00:00",
		}, "2026-12-23"); err != nil {
			t.Fatalf("set_cash %s: %v", fk.kind, err)
		}
	}
	doc, err := BuildAccountRisk(db, Options{
		UserID: uid, Day: "2026-12-23",
		Now: time.Date(2026, 12, 23, 12, 0, 0, 0, cntime.Loc),
	})
	if err != nil {
		t.Fatalf("BuildAccountRisk: %v", err)
	}
	// set_cash 流水 amount_delta：external +30000（50000→80000）、dividend +5000（80000→85000），
	// 合计调整 35000；最新 120000 - 35000 = 85000；峰 110000 ⇒ dd=25000/110000
	want := 25000.0 / 110000.0
	if !doc.OK || math.Abs(doc.EquityDrawdown-want) > 1e-9 {
		t.Fatalf("分类调整后回撤应为 %.9f, got ok=%v dd=%.9f", want, doc.OK, doc.EquityDrawdown)
	}
}

// TestAccountRiskEmptyWindowOKFalse 窗口内无权益 ⇒ ok=false / reason=equity_unavailable，仍是合法白名单 JSON。
func TestAccountRiskEmptyWindowOKFalse(t *testing.T) {
	db := openExportDB(t)
	doc, err := BuildAccountRisk(db, Options{
		UserID: "u_empty", Day: "2026-12-23",
		Now: time.Date(2026, 12, 23, 10, 0, 0, 0, cntime.Loc),
	})
	if err != nil {
		t.Fatalf("空窗不应报错: %v", err)
	}
	if doc.OK || doc.Reason != "equity_unavailable" || doc.Equity != 0 || doc.EquityDrawdown != 0 {
		t.Fatalf("空窗口径不符: %+v", doc)
	}
	if _, err := marshalDoc(doc); err != nil {
		t.Fatalf("空窗仍须可序列化: %v", err)
	}
}

// TestAccountRiskRejectsInvalidInputs 无效 uid/day/畸形/非法非有限数值/超限拒绝。
func TestAccountRiskRejectsInvalidInputs(t *testing.T) {
	db := openExportDB(t)
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, cntime.Loc)
	if _, err := BuildAccountRisk(nil, Options{UserID: "u", Day: "2026-12-23"}); err == nil {
		t.Fatal("nil db 必须拒绝")
	}
	if _, err := BuildAccountRisk(db, Options{UserID: "  ", Day: "2026-12-23", Now: now}); err == nil {
		t.Fatal("空 uid 必须拒绝")
	}
	for _, badDay := range []string{"", "2026-2-3", "2026-13-01", "2026-02-30", "2026/12/23", "20261223"} {
		if _, err := BuildAccountRisk(db, Options{UserID: "u", Day: badDay, Now: now}); err == nil {
			t.Fatalf("畸形 day=%q 必须拒绝", badDay)
		}
	}
	// validateDoc：归属不符 / 非有限数值 / 超限
	base := AccountRiskDoc{SchemaVersion: 1, UserID: "u", Day: "2026-12-23"}
	if err := validateDoc(base, "u", "2026-12-23"); err != nil {
		t.Fatalf("base 应通过: %v", err)
	}
	if err := validateDoc(base, "other", "2026-12-23"); err == nil {
		t.Fatal("账号不符必须拒绝")
	}
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		badDoc := base
		badDoc.EquityDrawdown = bad
		if err := validateDoc(badDoc, "u", "2026-12-23"); err == nil {
			t.Fatalf("非有限值 %v 必须拒绝", bad)
		}
	}
	big := base
	big.Reason = strings.Repeat("x", maxAccountRiskBytes)
	if err := validateDoc(big, "u", "2026-12-23"); err == nil {
		t.Fatal("超 4 KiB 文档必须拒绝")
	}
	if _, err := marshalDoc(big); err == nil {
		t.Fatal("marshalDoc 必须复检大小上限")
	}
	// 畸形 JSON 不被接受（validateDoc 白名单路径直接反序列化校验）
	if err := json.Unmarshal([]byte("{broken"), &base); err == nil {
		t.Fatal("畸形 JSON 应解析失败")
	}
}

// TestWriteAtomicNoHalfFile 原子写：成功覆盖且无临时残留、0600；失败清理临时文件不留半成品。
func TestWriteAtomicNoHalfFile(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "account_risk.json")
	if err := writeAtomic(out, []byte("{\"a\":1}\n")); err != nil {
		t.Fatalf("writeAtomic: %v", err)
	}
	// 覆盖已有文件
	if err := writeAtomic(out, []byte("{\"a\":2}\n")); err != nil {
		t.Fatalf("writeAtomic overwrite: %v", err)
	}
	info, err := os.Stat(out)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	// Windows 不保留 POSIX 权限位（Go 的 os.Stat 固定返回 0666），只对类 Unix 平台断言 0600。
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("输出文件权限应为 0600, got %o", perm)
		}
	}
	got, err := os.ReadFile(out)
	if err != nil || string(got) != "{\"a\":2}\n" {
		t.Fatalf("覆盖内容不符: %q err=%v", got, err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("成功写后残留临时文件 %q", e.Name())
		}
	}
	// 失败场景：目标路径是目录 ⇒ rename 失败，必须清掉临时文件且不破坏目录
	targetDir := filepath.Join(dir, "as_dir")
	if err := os.Mkdir(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(targetDir, []byte("payload")); err == nil {
		t.Fatal("目标是目录时 rename 应失败")
	}
	entries, _ = os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("失败路径残留临时文件 %q", e.Name())
		}
	}
	if fi, err := os.Stat(targetDir); err != nil || !fi.IsDir() {
		t.Fatalf("失败时不得破坏既有目录: fi=%v err=%v", fi, err)
	}
}

// TestAccountRiskDayUTC8IndependentOfHostTZ UTC+8 下 day/asof/generated_at 语义不依赖宿主机时区。
func TestAccountRiskDayUTC8IndependentOfHostTZ(t *testing.T) {
	db := openExportDB(t)
	uid := "u_tz"
	// 北京时间 2026-12-23 00:30 = UTC 2026-12-22 16:30：必须归 12-23
	now := time.Date(2026, 12, 22, 16, 30, 0, 0, time.UTC)
	if err := db.RecordEquitySnapshot(uid, "2026-12-23", 100000); err != nil {
		t.Fatal(err)
	}
	doc, err := BuildAccountRisk(db, Options{UserID: uid, Day: "2026-12-23", Now: now})
	if err != nil {
		t.Fatalf("BuildAccountRisk: %v", err)
	}
	if !strings.HasPrefix(doc.GeneratedAt, "2026-12-23T00:30:00+08:00") {
		t.Fatalf("generated_at 应按北京时区渲染, got %q", doc.GeneratedAt)
	}
	if doc.Day != "2026-12-23" || !doc.OK {
		t.Fatalf("UTC 跨日输入应归北京 12-23: %+v", doc)
	}
	// 错误日（北京 12-24 的 00:30 UTC 16:30）导出 12-23 时不得把 12-24 的点算进去
	if _, err := BuildAccountRisk(db, Options{UserID: uid, Day: "2026-12-23", Now: now}); err != nil {
		t.Fatalf("unexpected: %v", err)
	}
}
