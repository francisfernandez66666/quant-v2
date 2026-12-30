// box_daily_bars_test.go — §DAILY-BARS-BOX（2026-12-28）盒端日线落库表行为锁。
//
// 覆盖：
//  1. 建表/TableColumns 登记含 source 且主键含 source；
//  2. 同源同键同值幂等、异值打 BOX_DAILY_BARS_CONFLICT 后最新写者为准；
//  3. 异源同日分行共存、差值守观测日志 BOX_DAILY_BARS_SOURCE_DIFF 不改对方；
//  4. BoxDailyBarsByCode 按 trade_date DESC、同日 qmt 优先、updated_at DESC；
//  5. BoxDailyCodesDays/BoxDailyExistingDays 仅认 source='qmt' front/share；
//  6. BoxDailyBarCodes/BoxDailyCoverage 来源分桶读数与空切片幂等。
package store

import (
	"bytes"
	"log"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
)

func newBoxDailyDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func boxBar(code, day, source string, close float64) BoxDailyBar {
	return BoxDailyBar{
		TsCode: code, TradeDate: day, Basis: "front", VolumeUnit: "share",
		Source: source, Open: 10, High: 11, Low: 9.5, Close: close,
		Vol: 1000, Amount: 10000,
	}
}

func captureStoreLog(fn func()) string {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	fn()
	return buf.String()
}

// TestBoxDailyTableAndPrimaryKey 建表/索引/TableColumns 登记与主键含 source。
func TestBoxDailyTableAndPrimaryKey(t *testing.T) {
	db := newBoxDailyDB(t)
	cols := TableColumns("box_daily_bars")
	want := []string{"ts_code", "trade_date", "basis", "volume_unit", "source",
		"open", "high", "low", "close", "vol", "amount", "box_uid", "updated_at"}
	if strings.Join(cols, ",") != strings.Join(want, ",") {
		t.Fatalf("TableColumns 不符: got %v want %v", cols, want)
	}
	var schema string
	if err := db.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='box_daily_bars'`).Scan(&schema); err != nil {
		t.Fatalf("读取建表 SQL: %v", err)
	}
	if !strings.Contains(schema, "source TEXT NOT NULL") {
		t.Fatalf("表定义必须含 source TEXT NOT NULL: %s", schema)
	}
	if !strings.Contains(schema, "PRIMARY KEY (ts_code, basis, volume_unit, trade_date, source)") {
		t.Fatalf("主键必须包含 source: %s", schema)
	}
	var idx int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_box_daily_bars_day'`).Scan(&idx); err != nil || idx != 1 {
		t.Fatalf("索引 idx_box_daily_bars_day 未建: idx=%d err=%v", idx, err)
	}
	// 空切片幂等且不报错。
	if err := db.UpsertBoxDailyBars("u_box", nil, time.Now()); err != nil {
		t.Fatalf("空切片应幂等无错: %v", err)
	}
	// 主键/口径缺项拒写。
	bad := boxBar("600000.SH", "20261218", "qmt", 10)
	bad.Source = ""
	if err := db.UpsertBoxDailyBars("u_box", []BoxDailyBar{bad}, time.Now()); err == nil {
		t.Fatalf("缺 source 必须拒写")
	}
	if err := db.UpsertBoxDailyBars("u_box", []BoxDailyBar{{TsCode: "", TradeDate: "20261218", Basis: "front", VolumeUnit: "share", Source: "qmt"}}, time.Now()); err == nil {
		t.Fatalf("缺 ts_code 必须拒写")
	}
}

// TestBoxDailyIdempotentConflictAndSourceSplit 幂等/同源冲突/异源共存与日志读数。
func TestBoxDailyIdempotentConflictAndSourceSplit(t *testing.T) {
	db := newBoxDailyDB(t)
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, cntime.Loc)
	row := boxBar("600000.SH", "20261218", "qmt", 10.5)
	if err := db.UpsertBoxDailyBars("u_box", []BoxDailyBar{row}, at); err != nil {
		t.Fatalf("首写: %v", err)
	}
	// 同键同值重复写：不冲突、行数不变。
	out := captureStoreLog(func() {
		if err := db.UpsertBoxDailyBars("u_box", []BoxDailyBar{row}, at.Add(time.Minute)); err != nil {
			t.Fatalf("幂等重写: %v", err)
		}
	})
	if strings.Contains(out, "BOX_DAILY_BARS_CONFLICT") {
		t.Fatalf("同键同值不应打 CONFLICT: %s", out)
	}
	got, err := db.BoxDailyBarsByCode("600000.SH", "front", "share", "", 0)
	if err != nil || len(got) != 1 {
		t.Fatalf("幂等重写应仍 1 行: n=%d err=%v", len(got), err)
	}
	// 同源同键异值：打 CONFLICT 且以最新写者为准（行数仍 1）。
	row2 := boxBar("600000.SH", "20261218", "qmt", 10.8)
	out = captureStoreLog(func() {
		if err := db.UpsertBoxDailyBars("u_box", []BoxDailyBar{row2}, at.Add(2*time.Minute)); err != nil {
			t.Fatalf("异值写: %v", err)
		}
	})
	if !strings.Contains(out, "BOX_DAILY_BARS_CONFLICT") ||
		!strings.Contains(out, "code=600000.SH day=20261218 source=qmt") {
		t.Fatalf("同源异值必须打 BOX_DAILY_BARS_CONFLICT: %s", out)
	}
	qmtRows, _ := db.BoxDailyBarsByCodeSource("600000.SH", "qmt", "front", "share", "", 0)
	if len(qmtRows) != 1 || qmtRows[0].Close != 10.8 {
		t.Fatalf("同源最新写者应覆盖: %+v", qmtRows)
	}
	// 异源同日（D9 主补缺源 baostock）：不冲突、分行共存、差值守 SOURCE_DIFF 不改 qmt。
	bsRow := boxBar("600000.SH", "20261218", "baostock", 10.95)
	out = captureStoreLog(func() {
		if err := db.UpsertBoxDailyBars("u_bsbox", []BoxDailyBar{bsRow}, at.Add(3*time.Minute)); err != nil {
			t.Fatalf("baostock 异源写: %v", err)
		}
	})
	if strings.Contains(out, "BOX_DAILY_BARS_CONFLICT") {
		t.Fatalf("异源同日不应打 CONFLICT: %s", out)
	}
	if !strings.Contains(out, "BOX_DAILY_BARS_SOURCE_DIFF") ||
		!strings.Contains(out, "source=baostock other=qmt") {
		t.Fatalf("baostock↔qmt 差异应打 SOURCE_DIFF: %s", out)
	}
	// 历史 hithink 行仍与 qmt 对照观测（兼容分支保留）。
	hit := boxBar("600000.SH", "20261218", "hithink", 10.9)
	out = captureStoreLog(func() {
		if err := db.UpsertBoxDailyBars("u_hitbox", []BoxDailyBar{hit}, at.Add(4*time.Minute)); err != nil {
			t.Fatalf("历史 hithink 写: %v", err)
		}
	})
	if !strings.Contains(out, "BOX_DAILY_BARS_SOURCE_DIFF") ||
		!strings.Contains(out, "source=hithink other=qmt") {
		t.Fatalf("历史 hithink 兼容 diff 日志应保留: %s", out)
	}
	all, err := db.BoxDailyBarsByCode("600000.SH", "front", "share", "", 0)
	if err != nil || len(all) != 3 {
		t.Fatalf("三源同日应 3 行: %+v err=%v", all, err)
	}
	// 同日优先级：qmt > baostock > 历史 hithink。
	if all[0].Source != "qmt" || all[1].Source != "baostock" || all[2].Source != "hithink" {
		t.Fatalf("同日排序应为 qmt > baostock > hithink: %+v", all)
	}
	if all[0].Close != 10.8 || all[1].Close != 10.95 || all[2].Close != 10.9 {
		t.Fatalf("异源不得互相覆盖: %+v", all)
	}
	if all[0].BoxUID != "u_box" || all[1].BoxUID != "u_bsbox" || all[2].BoxUID != "u_hitbox" {
		t.Fatalf("box_uid 归属不符: %+v", all)
	}
}

// TestBoxDailyQueryOrderAndCoverage 多日排序/日期上界/覆盖查询按 source 口径。
func TestBoxDailyQueryOrderAndCoverage(t *testing.T) {
	db := newBoxDailyDB(t)
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, cntime.Loc)
	rows := []BoxDailyBar{
		boxBar("600000.SH", "20261217", "qmt", 10.0),
		boxBar("600000.SH", "20261218", "qmt", 10.5),
		boxBar("600000.SH", "20261218", "baostock", 10.55),
		boxBar("600000.SH", "20261218", "hithink", 10.6),
		boxBar("000001.SZ", "20261218", "hithink", 11.0),
		boxBar("000003.SZ", "20261218", "baostock", 12.0),
	}
	if err := db.UpsertBoxDailyBars("u_box", rows, at); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// 另一口径（后复权/手）不得混入 front/share 查询与覆盖判定。
	other := boxBar("600000.SH", "20261218", "qmt", 9.9)
	other.Basis = "back"
	if err := db.UpsertBoxDailyBars("u_box", []BoxDailyBar{other}, at); err != nil {
		t.Fatalf("seed basis=back: %v", err)
	}
	otherUnit := boxBar("000002.SZ", "20261218", "qmt", 9.9)
	otherUnit.VolumeUnit = "lot"
	if err := db.UpsertBoxDailyBars("u_box", []BoxDailyBar{otherUnit}, at); err != nil {
		t.Fatalf("seed unit=lot: %v", err)
	}

	// beforeDay 不含上界；trade_date DESC；同日 qmt 优先。
	got, err := db.BoxDailyBarsByCode("600000.SH", "front", "share", "20261219", 0)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	// 20261218 有 3 源 + 20261217 1 行 = 4 行；basis=back 那行不得混入。
	if len(got) != 4 {
		t.Fatalf("应 4 行 front/share: %+v", got)
	}
	if got[0].TradeDate != "20261218" || got[0].Source != "qmt" ||
		got[1].TradeDate != "20261218" || got[1].Source != "baostock" ||
		got[2].TradeDate != "20261218" || got[2].Source != "hithink" ||
		got[3].TradeDate != "20261217" {
		t.Fatalf("排序应为 trade_date DESC 同日 qmt > baostock > hithink: %+v", got)
	}
	// beforeDay 不含上界：20261218 截止只剩 20261217。
	before, err := db.BoxDailyBarsByCode("600000.SH", "front", "share", "20261218", 0)
	if err != nil || len(before) != 1 || before[0].TradeDate != "20261217" {
		t.Fatalf("beforeDay 上界失效: %+v err=%v", before, err)
	}
	// limit 生效。
	if lim, err := db.BoxDailyBarsByCode("600000.SH", "front", "share", "", 1); err != nil || len(lim) != 1 {
		t.Fatalf("limit=1 应只 1 行: %+v err=%v", lim, err)
	}

	// BoxDailyCodesDays 仅认 source='qmt' front/share；000001.SZ 只有 hithink 不算覆盖。
	cov, err := db.BoxDailyCodesDays("20261218", nil)
	if err != nil {
		t.Fatalf("BoxDailyCodesDays: %v", err)
	}
	if _, ok := cov["600000.SH"]; !ok || cov["600000.SH"] != "20261218" {
		t.Fatalf("qmt 覆盖应包含 600000.SH: %+v", cov)
	}
	if _, ok := cov["000001.SZ"]; ok {
		t.Fatalf("仅有 hithink 行不应判为 qmt 覆盖: %+v", cov)
	}
	if _, ok := cov["000003.SZ"]; ok {
		t.Fatalf("仅有 baostock 行不应判为 qmt 覆盖: %+v", cov)
	}
	if _, ok := cov["000002.SZ"]; ok {
		t.Fatalf("volume_unit=lot 的行不应计入 front/share 覆盖: %+v", cov)
	}
	filtered, err := db.BoxDailyCodesDays("20261218", []string{"600000.SH", "000001.SZ"})
	if err != nil || len(filtered) != 1 {
		t.Fatalf("codes 过滤失效: %+v err=%v", filtered, err)
	}

	// BoxDailyExistingDays 只认 source='qmt' front/share（hithink/baostock 不使 need 消失）。
	ex, err := db.BoxDailyExistingDays([]string{"600000.SH", "000001.SZ", "000003.SZ"},
		[]string{"20261218", "20261217"})
	if err != nil {
		t.Fatalf("BoxDailyExistingDays: %v", err)
	}
	if !ex["600000.SH"]["20261218"] || !ex["600000.SH"]["20261217"] {
		t.Fatalf("600000.SH qmt 两天都应覆盖: %+v", ex)
	}
	if len(ex["000001.SZ"]) != 0 {
		t.Fatalf("000001.SZ 只有 hithink 不应覆盖: %+v", ex)
	}
	if len(ex["000003.SZ"]) != 0 {
		t.Fatalf("000003.SZ 只有 baostock 不应覆盖: %+v", ex)
	}

	// 来源分桶与空参数（新增 baostock 桶，历史 hithink 桶保留）。
	if codes, err := db.BoxDailyBarCodes("baostock"); err != nil || strings.Join(codes, ",") != "000003.SZ,600000.SH" {
		t.Fatalf("baostock codes 不符: %v err=%v", codes, err)
	}
	if codes, err := db.BoxDailyBarCodes("hithink"); err != nil || strings.Join(codes, ",") != "000001.SZ,600000.SH" {
		t.Fatalf("hithink codes 不符: %v err=%v", codes, err)
	}
	if codes, err := db.BoxDailyBarCodes("qmt"); err != nil || strings.Join(codes, ",") != "000002.SZ,600000.SH" {
		t.Fatalf("qmt codes 不符: %v err=%v", codes, err)
	}
	covMap, err := db.BoxDailyCoverage()
	if err != nil {
		t.Fatalf("BoxDailyCoverage: %v", err)
	}
	// qmt 行：600000.SH 两天+back 一天 + 000002.SZ lot 一天 = 4；
	// baostock 2 行 2 码；hithink 2 行 2 码。
	if covMap["qmt_rows"] != 4 || covMap["qmt_codes"] != 2 ||
		covMap["baostock_rows"] != 2 || covMap["baostock_codes"] != 2 ||
		covMap["hithink_rows"] != 2 || covMap["hithink_codes"] != 2 {
		t.Fatalf("覆盖读数不符: %+v", covMap)
	}
	if empty, err := db.BoxDailyExistingDays(nil, []string{"20261218"}); err != nil || len(empty) != 0 {
		t.Fatalf("空 codes 应返回空 map: %+v err=%v", empty, err)
	}
}
