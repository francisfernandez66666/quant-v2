package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"quant-trading-v2/internal/store"
)

type repairFixture struct {
	path     string
	backup   string
	fillIDs  map[string]int64
	rawTrade int
}

// 构造只读 SQLite 夹具：预置 fills/trade_results/trade_result_legs，避免测试触碰生产库。
func seedRepairFixture(t *testing.T) repairFixture {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "live.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	add := func(order, trade, code, side, at, signalID, remark string, price float64, qty int) int64 {
		t.Helper()
		if err := db.ApplyRealFill(store.RealFill{
			OrderID: order, TradeID: trade, Code: code, Side: side, Price: price, Qty: qty,
			Amount: price * float64(qty), TradedAt: at, SignalID: signalID,
			SignalRemark: remark, UserID: "u1",
		}); err != nil {
			t.Fatalf("seed fill %s: %v", order, err)
		}
		rows, err := db.QueryRows(`SELECT id FROM fills WHERE order_id=?`, order)
		if err != nil || len(rows) != 1 {
			t.Fatalf("fill id lookup %s: %v", order, err)
		}
		return asInt(rows[0]["id"])
	}
	ids := map[string]int64{}
	ids["tb"] = add("O-TB", "T-TB", "000506.SZ", "买入", "2026-12-26 09:31:05",
		"buy:000506.SZ:做T买入腿:2026-12-26", "v2504-20261226-TB000506", 5, 1000)
	ids["rd"] = add("O-RD", "T-RD", "000700.SZ", "卖出", "2026-12-28 10:00:00",
		"", "linstrument-RD000700", 8, 200)
	ids["sl"] = add("O-SL", "T-SL", "600519.SH", "卖出", "2026-12-28 10:01:00",
		"", "v168-20261228-SL600519", 10, 100)
	ids["xb"] = add("O-XB", "T-XB", "000506.SZ", "卖出", "2026-12-26 10:00:00",
		"", "v2504-20261226-XB000506", 5.2, 500)
	ids["unk"] = add("O-UNK", "T-UNK", "000001.SZ", "卖出", "2026-12-28 10:02:00",
		"", "manual-app-sell", 9, 100)
	// 把 TB 行改成历史脏态：kind=manual，label/source 空。
	if _, err := db.UpdateFillAttribBatch([]store.FillAttribUpdate{{
		FillID: ids["tb"], UserID: "u1", Code: "000506.SZ",
		SignalID: "buy:000506.SZ:做T买入腿:2026-12-26", SignalKind: "manual",
	}}); err != nil {
		t.Fatalf("dirty TB row: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 直接写一条历史 trade_results 脏策略，验证 rebuild 会改回 manual。
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	if _, err := raw.Exec(`UPDATE trade_results SET strategy='做T买入腿' WHERE user_id='u1' AND code='000506.SZ'`); err != nil {
		t.Fatalf("dirty trade_results: %v", err)
	}
	_ = raw.Close()
	return repairFixture{path: dbPath, backup: filepath.Join(dir, "backup"), fillIDs: ids}
}

func asInt(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	}
	return 0
}

func fillState(t *testing.T, dbPath string, fillID int64) (sig, kind, label, source string) {
	t.Helper()
	db, err := store.OpenReadOnlyDSN("file:" + filepath.ToSlash(dbPath) + "?mode=ro&_pragma=query_only(1)")
	if err != nil {
		t.Fatalf("open ro: %v", err)
	}
	defer db.Close()
	rows, err := db.QueryRows(`SELECT COALESCE(signal_id,'') AS s, COALESCE(signal_kind,'') AS k,
		COALESCE(signal_label,'') AS l, COALESCE(signal_price_source,'') AS p FROM fills WHERE id=?`, fillID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("fill state: %v", err)
	}
	return str(rows[0]["s"]), str(rows[0]["k"]), str(rows[0]["l"]), str(rows[0]["p"])
}

func str(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	}
	return ""
}

func TestFixAttribDryRunReadOnlyAndCounts(t *testing.T) {
	fx := seedRepairFixture(t)
	// 0444 文件权限下只有 mode=ro 能打开；store.Open 写迁移会失败。
	if err := os.Chmod(fx.path, 0o444); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	defer os.Chmod(fx.path, 0o644)
	var out, errb bytes.Buffer
	code := run([]string{"-db", fx.path, "-user", "u1", "-fix-attrib"}, &out, &errb)
	if code != 0 {
		t.Fatalf("dry-run exit=%d out=%s err=%s", code, out.String(), errb.String())
	}
	s := out.String()
	if !strings.Contains(s, "to_update=4") || !strings.Contains(s, "unattributable_sell=1") {
		t.Fatalf("dry-run counts missing: %s", s)
	}
	if !strings.Contains(s, "t_buy=1 sell_leg=2 t_sell=1") {
		t.Fatalf("dry-run class counts missing: %s", s)
	}
	// 不写库：TB 仍保持旧 signal_id。
	sig, kind, _, _ := fillState(t, fx.path, fx.fillIDs["tb"])
	if sig != "buy:000506.SZ:做T买入腿:2026-12-26" || kind != "manual" {
		t.Fatalf("dry-run must not write: sig=%q kind=%q", sig, kind)
	}
}

func TestFixAttribAllUsersApplyRefused(t *testing.T) {
	fx := seedRepairFixture(t)
	var out, errb bytes.Buffer
	code := run([]string{"-db", fx.path, "-all-users", "-fix-attrib", "-apply"}, &out, &errb)
	if code != 2 {
		t.Fatalf("-all-users -apply must exit 2, got %d out=%s", code, out.String())
	}
	if !strings.Contains(out.String(), "ABORT") {
		t.Fatalf("expected ABORT JSON: %s", out.String())
	}
}

func TestFixAttribApplyBackupAndRollback(t *testing.T) {
	fx := seedRepairFixture(t)
	var out, errb bytes.Buffer
	code := run([]string{"-db", fx.path, "-user", "u1", "-fix-attrib", "-apply", "-backup-dir", fx.backup}, &out, &errb)
	if code != 0 {
		t.Fatalf("apply exit=%d out=%s err=%s", code, out.String(), errb.String())
	}
	// 备份先写：文件存在、0600、含原值。
	entries, err := os.ReadDir(fx.backup)
	if err != nil || len(entries) != 1 {
		t.Fatalf("backup files: %v err=%v", entries, err)
	}
	backupPath := filepath.Join(fx.backup, entries[0].Name())
	st, err := os.Stat(backupPath)
	if err != nil {
		t.Fatalf("stat backup: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("backup perm=%o, want 600", st.Mode().Perm())
	}
	raw, _ := os.ReadFile(backupPath)
	var bf backupFile
	if err := json.Unmarshal(raw, &bf); err != nil {
		t.Fatalf("backup json: %v", err)
	}
	if len(bf.Rows) != 4 || len(bf.Pairs) == 0 {
		t.Fatalf("backup content: rows=%d pairs=%d", len(bf.Rows), len(bf.Pairs))
	}
	// 修复后四列。
	sig, kind, label, source := fillState(t, fx.path, fx.fillIDs["tb"])
	if !strings.HasPrefix(sig, "t0:000506.SZ:buy_first:20261226:") || kind != "t_buy" || label == "" {
		t.Fatalf("TB after apply: sig=%q kind=%q label=%q", sig, kind, label)
	}
	sig, kind, _, source = fillState(t, fx.path, fx.fillIDs["rd"])
	if sig != "sell:000700.SZ:rd:2026-12-28" || kind != "sell_reduce" || source != "missing" {
		t.Fatalf("RD after apply: sig=%q kind=%q source=%q", sig, kind, source)
	}
	sig, kind, _, source = fillState(t, fx.path, fx.fillIDs["sl"])
	if sig != "sell:600519.SH:sl:2026-12-28" || kind != "sell_stop" || source != "missing" {
		t.Fatalf("SL after apply: sig=%q kind=%q source=%q", sig, kind, source)
	}
	sig, kind, _, _ = fillState(t, fx.path, fx.fillIDs["xb"])
	if !strings.HasPrefix(sig, "t0:000506.SZ:sell_first:20261226:") || kind != "t_sell" {
		t.Fatalf("XB after apply: sig=%q kind=%q", sig, kind)
	}
	sig, kind, _, _ = fillState(t, fx.path, fx.fillIDs["unk"])
	if sig != "" || kind != "manual" {
		t.Fatalf("unattributable sell must stay untouched: sig=%q kind=%q", sig, kind)
	}
	// 台账 strategy 重建后不再出现"做T"。
	db, _ := store.OpenReadOnlyDSN("file:" + filepath.ToSlash(fx.path) + "?mode=ro&_pragma=query_only(1)")
	rows, err := db.QueryRows(`SELECT strategy FROM trade_results WHERE user_id='u1' AND code='000506.SZ'`)
	if err != nil || len(rows) == 0 {
		t.Fatalf("trade_results query: %v", err)
	}
	for _, r := range rows {
		if strings.Contains(str(r["strategy"]), "做T") {
			t.Fatalf("rebuilt strategy still has T leg: %v", r["strategy"])
		}
	}
	db.Close()
	// 幂等：再跑 apply 计数 0。
	out.Reset()
	code = run([]string{"-db", fx.path, "-user", "u1", "-fix-attrib", "-apply", "-backup-dir", fx.backup}, &out, &errb)
	if code != 0 || !strings.Contains(out.String(), "updated_fills=0") {
		t.Fatalf("idempotent apply: exit=%d out=%s", code, out.String())
	}
	// 回滚恢复四列。
	out.Reset()
	code = run([]string{"-db", fx.path, "-rollback", backupPath}, &out, &errb)
	if code != 0 {
		t.Fatalf("rollback exit=%d out=%s err=%s", code, out.String(), errb.String())
	}
	sig, kind, label, source = fillState(t, fx.path, fx.fillIDs["tb"])
	if sig != "buy:000506.SZ:做T买入腿:2026-12-26" || kind != "manual" || label != "" || source != "" {
		t.Fatalf("rollback TB: sig=%q kind=%q label=%q source=%q", sig, kind, label, source)
	}
	if sig, kind, _, _ = fillState(t, fx.path, fx.fillIDs["rd"]); sig != "" || kind != "manual" {
		t.Fatalf("rollback RD: sig=%q kind=%q", sig, kind)
	}
}

func TestFixAttribAllUsersDryRunAllowed(t *testing.T) {
	fx := seedRepairFixture(t)
	var out, errb bytes.Buffer
	code := run([]string{"-db", fx.path, "-all-users", "-fix-attrib"}, &out, &errb)
	if code != 0 {
		t.Fatalf("all-users dry-run exit=%d out=%s err=%s", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "to_update=4") {
		t.Fatalf("all-users dry-run counts: %s", out.String())
	}
}

func TestFixAttribEmptyUserRejected(t *testing.T) {
	var out, errb bytes.Buffer
	code := run([]string{"-db", "/tmp/nonexistent.db", "-user", "", "-fix-attrib"}, &out, &errb)
	if code != 2 {
		t.Fatalf("empty user must exit 2, got %d", code)
	}
}
