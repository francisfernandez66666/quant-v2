// main_test.go — cmd/box_daily_baostock（D9，2026-12-30）行为锁。
//
// 覆盖：
//  1. 只收 source=baostock 行，拒降级行并计数；
//  2. 代码/日期归一、volume/amount 原样（股，不 /100）；
//  3. tradestatus 停牌跳过、缺测不误判、坏行跳过；
//  4. 只写北京今天之前且 ≤400 天并命中 need 缺日的行（UTC 跨日边界）；
//  5. --dry-run 不写库且输出 accepted/rows 统计；
//  6. 只写 box_daily_bars(source=baostock)；幂等、与 qmt 共存、不使 need 消失；
//  7. need 非法 fail-closed（非零退出 + INVALID_NEED）；
//  8. 单 code 错误隔离，其余正常写入、汇总 failed 且非零退出；
//  9. --pyurl 显式地址且 /kline?adjust=2。
package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/store"
)

const testCSVHeader = "date,code,open,high,low,close,volume,amount,tradestatus,source"

// rowCSV 构造单行 CSV（source 可指定，tradestatus 可指定原始串）。
func rowCSV(date, code string, o, h, l, c, v, a float64, status, source string) string {
	return fmt.Sprintf("%s,%s,%v,%v,%v,%v,%v,%v,%s,%s",
		date, code, o, h, l, c, v, a, status, source)
}

// needFile 写入 need JSON 文件并返回路径。
func needFile(t *testing.T, doc map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "daily_bars_need.json")
	if err := os.WriteFile(p, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// baseNeed 构造 front/share need 文档。
func baseNeed(items []map[string]any) map[string]any {
	return map[string]any{
		"day": "20261230", "basis": "front", "volume_unit": "share",
		"items": items,
	}
}

// summaryFields 解析收尾行 key=value 计数。
func summaryFields(out string) map[string]int {
	res := map[string]int{}
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "BOX_DAILY_BAOSTOCK ") {
			continue
		}
		for _, tok := range strings.Fields(line)[1:] {
			kv := strings.SplitN(tok, "=", 2)
			if len(kv) != 2 {
				continue
			}
			if n, err := strconv.Atoi(kv[1]); err == nil {
				res[kv[0]] = n
			}
		}
	}
	return res
}

func openStore(t *testing.T, path string) *store.DB {
	t.Helper()
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	return db
}

var (
	todayDate = time.Date(2026, 12, 30, 9, 30, 0, 0, cntime.Loc)
	writeNow  = time.Date(2026, 12, 30, 16, 10, 0, 0, cntime.Loc)
)

// TestOnlyBaostockSourceAccepted 混合响应只收 baostock 行，降级行计数不写库。
func TestOnlyBaostockSourceAccepted(t *testing.T) {
	body := strings.Join([]string{
		testCSVHeader,
		rowCSV("2026-12-29", "sh.600000", 10, 10.5, 9.5, 10.2, 12345, 125000.5, "1", "baostock"),
		rowCSV("2026-12-28", "sh.600000", 9.8, 10.1, 9.7, 10.0, 1111, 11111, "1", "sina_degraded"),
		rowCSV("2026-12-27", "sh.600000", 9.8, 10.1, 9.7, 10.0, 2222, 22222, "1", "eastmoney_degraded"),
		rowCSV("2026-12-26", "sh.600000", 9.8, 10.1, 9.7, 10.0, 3333, 33333, "1", ""),
	}, "\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(body))
	}))
	defer srv.Close()

	nf := needFile(t, baseNeed([]map[string]any{
		{"code": "600000.SH", "days": []string{"20261229", "20261228", "20261227", "20261226"}},
	}))
	dbPath := filepath.Join(t.TempDir(), "trading.db")
	var out bytes.Buffer
	rc := runCLI([]string{"--pyurl", srv.URL, "--need-file", nf, "--db", dbPath,
		"--today", "20261230", "--now", "2026-12-30T08:10:00Z"}, &out)
	if rc != 0 {
		t.Fatalf("rc=%d out=%s", rc, out.String())
	}
	got := summaryFields(out.String())
	if got["accepted"] != 1 || got["rows"] != 1 || got["degraded"] != 3 {
		t.Fatalf("统计不符: %v out=%s", got, out.String())
	}
	db := openStore(t, dbPath)
	defer db.Close()
	rows, err := db.BoxDailyBarsByCode("600000.SH", "front", "share", "", 0)
	if err != nil || len(rows) != 1 || rows[0].Source != "baostock" ||
		rows[0].TradeDate != "20261229" || rows[0].Vol != 12345 || rows[0].Amount != 125000.5 {
		t.Fatalf("入库行不符: %+v err=%v", rows, err)
	}

	// 全降级响应：0 行写入。
	allDeg := strings.Join([]string{
		testCSVHeader,
		rowCSV("2026-12-29", "sh.600000", 10, 10.5, 9.5, 10.2, 12345, 125000.5, "1", "sina_degraded"),
	}, "\n")
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(allDeg))
	}))
	defer srv2.Close()
	dbPath2 := filepath.Join(t.TempDir(), "trading.db")
	out.Reset()
	rc = runCLI([]string{"--pyurl", srv2.URL, "--need-file", nf, "--db", dbPath2,
		"--today", "20261230", "--now", "2026-12-30T08:10:00Z"}, &out)
	if rc != 0 {
		t.Fatalf("全降级 rc=%d out=%s", rc, out.String())
	}
	got2 := summaryFields(out.String())
	if got2["accepted"] != 0 || got2["rows"] != 0 || got2["degraded"] != 1 {
		t.Fatalf("全降级统计不符: %v", got2)
	}
	db2 := openStore(t, dbPath2)
	defer db2.Close()
	rows2, _ := db2.BoxDailyBarsByCode("600000.SH", "front", "share", "", 0)
	if len(rows2) != 0 {
		t.Fatalf("全降级不应写库: %+v", rows2)
	}
}

// TestNormalizeCodeAndDateAndVolume 代码/日期归一、量额原样、轴与来源字段固定。
func TestNormalizeCodeAndDateAndVolume(t *testing.T) {
	bodyByCode := map[string]string{
		"sh.600000": testCSVHeader + "\n" + rowCSV("2026-12-29", "sh.600000", 10, 10.5, 9.5, 10.2, 12345, 125000.5, "1", "baostock"),
		"sz.000001": testCSVHeader + "\n" + rowCSV("2026-12-29", "sz.000001", 20, 20.5, 19.5, 20.2, 54321, 999999, "1", "baostock"),
		"bj.920002": testCSVHeader + "\n" + rowCSV("2026-12-29", "bj.920002", 30, 30.5, 29.5, 30.2, 777, 8888, "1", "baostock"),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := r.URL.Query().Get("code")
		body, ok := bodyByCode[code]
		if !ok {
			w.Write([]byte("error: unexpected code " + code))
			return
		}
		w.Write([]byte(body))
	}))
	defer srv.Close()
	nf := needFile(t, baseNeed([]map[string]any{
		{"code": "600000.SH", "days": []string{"20261229"}},
		{"code": "000001.SZ", "days": []string{"20261229"}},
		{"code": "920002.BJ", "days": []string{"20261229"}},
	}))
	dbPath := filepath.Join(t.TempDir(), "trading.db")
	var out bytes.Buffer
	rc := runCLI([]string{"--pyurl", srv.URL, "--need-file", nf, "--db", dbPath,
		"--today", "20261230", "--now", "2026-12-30T08:10:00Z"}, &out)
	if rc != 0 {
		t.Fatalf("rc=%d out=%s", rc, out.String())
	}
	db := openStore(t, dbPath)
	defer db.Close()
	check := func(code string, wantVol, wantAmt, wantClose float64) {
		rows, err := db.BoxDailyBarsByCode(code, "front", "share", "", 0)
		if err != nil || len(rows) != 1 {
			t.Fatalf("%s rows=%+v err=%v", code, rows, err)
		}
		r := rows[0]
		if r.TradeDate != "20261229" || r.Source != "baostock" ||
			r.Basis != "front" || r.VolumeUnit != "share" ||
			r.Vol != wantVol || r.Amount != wantAmt || r.Close != wantClose {
			t.Fatalf("%s 归一不符: %+v", code, r)
		}
	}
	check("600000.SH", 12345, 125000.5, 10.2)
	check("000001.SZ", 54321, 999999, 20.2)
	check("920002.BJ", 777, 8888, 30.2)
}

// TestSkipSuspendedAndBadRows 停牌跳过、缺测不误判、坏行跳过。
func TestSkipSuspendedAndBadRows(t *testing.T) {
	body := strings.Join([]string{
		testCSVHeader,
		rowCSV("2026-12-29", "sh.600000", 10, 10.5, 9.5, 10.2, 100, 1000, "0", "baostock"),  // suspended
		rowCSV("2026-12-28", "sh.600000", 10, 10.5, 9.5, 10.2, 100, 1000, "1", "baostock"),  // ok
		rowCSV("2026-12-27", "sh.600000", 10, 10.5, 9.5, 10.2, 100, 1000, "NA", "baostock"), // 缺测不误判
		rowCSV("2026-12-26", "sh.600000", 0, 10.5, 9.5, 10.2, 100, 1000, "1", "baostock"),   // price <= 0
		rowCSV("2026-12-25", "sh.600000", 10, 9.0, 9.5, 10.2, 100, 1000, "1", "baostock"),   // high<low
		rowCSV("2026-12-24", "sh.600000", 10, 10.5, 9.5, 10.2, -1, 1000, "1", "baostock"),   // neg vol
		testCSVHeader, // 表头重复行按坏行处理（非数字日期/OHLC 缺失）
		"2026-12-23,sh.600000,10,10.5,9.5,NA,100,1000,1,baostock",
		"2026-12-22,sh.600000,10,10.5,9.5,10.2,100,1000,1,baostock",
	}, "\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(body))
	}))
	defer srv.Close()
	needDays := []string{
		"20261229", "20261228", "20261227", "20261226",
		"20261225", "20261224", "20261223", "20261222",
	}
	nf := needFile(t, baseNeed([]map[string]any{
		{"code": "600000.SH", "days": needDays},
	}))
	dbPath := filepath.Join(t.TempDir(), "trading.db")
	var out bytes.Buffer
	rc := runCLI([]string{"--pyurl", srv.URL, "--need-file", nf, "--db", dbPath,
		"--today", "20261230", "--now", "2026-12-30T08:10:00Z"}, &out)
	if rc != 0 {
		t.Fatalf("rc=%d out=%s", rc, out.String())
	}
	got := summaryFields(out.String())
	if got["suspended"] != 1 || got["accepted"] != 3 {
		t.Fatalf("统计不符: %v out=%s", got, out.String())
	}
	db := openStore(t, dbPath)
	defer db.Close()
	rows, _ := db.BoxDailyBarsByCode("600000.SH", "front", "share", "", 0)
	dates := map[string]bool{}
	for _, r := range rows {
		dates[r.TradeDate] = true
	}
	for _, want := range []string{"20261228", "20261227", "20261222"} {
		if !dates[want] {
			t.Fatalf("应接受 %s，got %+v", want, rows)
		}
	}
	for _, bad := range []string{"20261229", "20261226", "20261225", "20261224", "20261223"} {
		if dates[bad] {
			t.Fatalf("不应接受 %s，got %+v", bad, rows)
		}
	}
}

// TestFiltersStaleFutureAndNeedIntersection 只写 d<today 且 ≤400 天且命中 need 缺日的行；UTC 跨日边界稳定。
func TestFiltersStaleFutureAndNeedIntersection(t *testing.T) {
	body := strings.Join([]string{
		testCSVHeader,
		rowCSV("2026-12-31", "sh.600000", 10, 10.5, 9.5, 10.2, 100, 1000, "1", "baostock"), // future
		rowCSV("2026-12-30", "sh.600000", 10, 10.5, 9.5, 10.2, 100, 1000, "1", "baostock"), // today
		rowCSV("2026-12-29", "sh.600000", 10, 10.5, 9.5, 10.2, 100, 1000, "1", "baostock"), // valid need
		rowCSV("2026-12-28", "sh.600000", 10, 10.5, 9.5, 10.2, 100, 1000, "1", "baostock"), // not in need
		rowCSV("2025-01-01", "sh.600000", 10, 10.5, 9.5, 10.2, 100, 1000, "1", "baostock"), // >400 days
	}, "\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(body))
	}))
	defer srv.Close()
	nf := needFile(t, baseNeed([]map[string]any{
		{"code": "600000.SH", "days": []string{"20261231", "20261230", "20261229", "20250101"}},
	}))
	// 北京 2026-12-30 09:30 = UTC 01:30。
	dbPath := filepath.Join(t.TempDir(), "trading.db")
	var out bytes.Buffer
	rc := runCLI([]string{"--pyurl", srv.URL, "--need-file", nf, "--db", dbPath,
		"--now", "2026-12-30T01:30:00Z"}, &out)
	if rc != 0 {
		t.Fatalf("rc=%d out=%s", rc, out.String())
	}
	db := openStore(t, dbPath)
	rows, _ := db.BoxDailyBarsByCode("600000.SH", "front", "share", "", 0)
	db.Close()
	if len(rows) != 1 || rows[0].TradeDate != "20261229" {
		t.Fatalf("只应写 20261229: %+v out=%s", rows, out.String())
	}

	// 跨日边界：UTC 2026-12-29 16:30 = 北京 2026-12-30 00:30 ⇒ today 仍是 20261230。
	dbPath2 := filepath.Join(t.TempDir(), "trading.db")
	out.Reset()
	rc = runCLI([]string{"--pyurl", srv.URL, "--need-file", nf, "--db", dbPath2,
		"--now", "2026-12-29T16:30:00Z"}, &out)
	if rc != 0 {
		t.Fatalf("跨日 rc=%d out=%s", rc, out.String())
	}
	db2 := openStore(t, dbPath2)
	rows2, _ := db2.BoxDailyBarsByCode("600000.SH", "front", "share", "", 0)
	db2.Close()
	if len(rows2) != 1 || rows2[0].TradeDate != "20261229" {
		t.Fatalf("跨日边界应按北京 today=20261230 过滤: %+v", rows2)
	}

	// 北京 2026-12-29 23:59（UTC 15:59）⇒ today 20261229，20261229 属今天必须过滤。
	nf2 := needFile(t, baseNeed([]map[string]any{
		{"code": "600000.SH", "days": []string{"20261229", "20261228"}},
	}))
	dbPath3 := filepath.Join(t.TempDir(), "trading.db")
	out.Reset()
	rc = runCLI([]string{"--pyurl", srv.URL, "--need-file", nf2, "--db", dbPath3,
		"--now", "2026-12-29T15:59:00Z"}, &out)
	if rc != 0 {
		t.Fatalf("utc prev rc=%d out=%s", rc, out.String())
	}
	db3 := openStore(t, dbPath3)
	rows3, _ := db3.BoxDailyBarsByCode("600000.SH", "front", "share", "", 0)
	db3.Close()
	if len(rows3) != 1 || rows3[0].TradeDate != "20261228" {
		t.Fatalf("北京前一日 23:59 应过滤 20261229: %+v", rows3)
	}
}

// TestDryRunNoWrite dry-run 不写库且输出含 accepted/rows。
func TestDryRunNoWrite(t *testing.T) {
	body := testCSVHeader + "\n" + rowCSV("2026-12-29", "sh.600000", 10, 10.5, 9.5, 10.2, 100, 1000, "1", "baostock")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(body))
	}))
	defer srv.Close()
	nf := needFile(t, baseNeed([]map[string]any{
		{"code": "600000.SH", "days": []string{"20261229"}},
	}))
	dbPath := filepath.Join(t.TempDir(), "trading.db")
	db := openStore(t, dbPath)
	db.Close()
	var out bytes.Buffer
	rc := runCLI([]string{"--pyurl", srv.URL, "--need-file", nf, "--db", dbPath,
		"--dry-run", "--today", "20261230", "--now", "2026-12-30T08:10:00Z"}, &out)
	if rc != 0 {
		t.Fatalf("rc=%d out=%s", rc, out.String())
	}
	if !strings.Contains(out.String(), "accepted=1") ||
		!strings.Contains(out.String(), "rows=0") ||
		!strings.Contains(out.String(), "dry_run=1") {
		t.Fatalf("dry-run 输出缺统计: %s", out.String())
	}
	db2 := openStore(t, dbPath)
	defer db2.Close()
	rows, _ := db2.BoxDailyBarsByCode("600000.SH", "front", "share", "", 0)
	if len(rows) != 0 {
		t.Fatalf("dry-run 不应写库: %+v", rows)
	}
}

// TestWritesBoxDailyBarsOnlyAndIdempotent 只写 box_daily_bars；幂等、与 qmt 共存、不使 need 消失。
func TestWritesBoxDailyBarsOnlyAndIdempotent(t *testing.T) {
	body := testCSVHeader + "\n" + rowCSV("2026-12-29", "sh.600000", 10, 10.5, 9.5, 10.2, 12345, 125000.5, "1", "baostock")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(body))
	}))
	defer srv.Close()
	nf := needFile(t, baseNeed([]map[string]any{
		{"code": "600000.SH", "days": []string{"20261229"}},
		{"code": "000001.SZ", "days": []string{"20261229"}},
	}))
	dbPath := filepath.Join(t.TempDir(), "trading.db")
	db := openStore(t, dbPath)
	// 预置同日 qmt 行（另一票）+ 同票 qmt 行，验证分行共存且不被覆盖。
	qmtRow := store.BoxDailyBar{
		TsCode: "600000.SH", TradeDate: "20261229", Basis: "front",
		VolumeUnit: "share", Source: "qmt", Open: 10, High: 10.5,
		Low: 9.5, Close: 10.1, Vol: 1111, Amount: 11111,
	}
	if err := db.UpsertBoxDailyBars("u_box", []store.BoxDailyBar{qmtRow}, todayDate); err != nil {
		t.Fatal(err)
	}
	db.Close()
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	countDaily := func() int {
		var n int
		_ = rawDB.QueryRow(`SELECT COUNT(*) FROM daily`).Scan(&n)
		return n
	}
	beforeDaily := countDaily()

	for i := 0; i < 2; i++ {
		var out bytes.Buffer
		rc := runCLI([]string{"--pyurl", srv.URL, "--need-file", nf, "--db", dbPath,
			"--today", "20261230", "--now", "2026-12-30T08:10:00Z"}, &out)
		if rc != 0 {
			t.Fatalf("run %d rc=%d out=%s", i, rc, out.String())
		}
	}
	db2 := openStore(t, dbPath)
	defer db2.Close()
	rows, err := db2.BoxDailyBarsByCode("600000.SH", "front", "share", "", 0)
	if err != nil || len(rows) != 2 {
		t.Fatalf("qmt+baostock 应共存 2 行: %+v err=%v", rows, err)
	}
	if rows[0].Source != "qmt" || rows[0].Close != 10.1 ||
		rows[1].Source != "baostock" || rows[1].Close != 10.2 {
		t.Fatalf("共存/排序不符: %+v", rows)
	}
	if afterDaily := countDaily(); afterDaily != beforeDaily {
		t.Fatalf("不应写 daily 表: before=%d after=%d", beforeDaily, afterDaily)
	}
	// need 判缺仍只认 qmt：000001.SZ 只有 baostock 不算覆盖，600000.SH 有 qmt 算覆盖。
	ex, err := db2.BoxDailyExistingDays([]string{"600000.SH", "000001.SZ"}, []string{"20261229"})
	if err != nil {
		t.Fatal(err)
	}
	if !ex["600000.SH"]["20261229"] || len(ex["000001.SZ"]) != 0 {
		t.Fatalf("need 判缺口径被 baostock 污染: %+v", ex)
	}
}

// TestNeedValidationFailsClosed 缺字段/非 front/share fail-closed。
func TestNeedValidationFailsClosed(t *testing.T) {
	badDocs := []map[string]any{
		{"day": "20261230", "volume_unit": "share", "items": []map[string]any{{"code": "600000.SH", "days": []string{"20261229"}}}},
		{"day": "20261230", "basis": "front", "items": []map[string]any{{"code": "600000.SH", "days": []string{"20261229"}}}},
		{"day": "20261230", "basis": "front", "volume_unit": "share"},
		{"day": "20261230", "basis": "back", "volume_unit": "share", "items": []map[string]any{{"code": "600000.SH", "days": []string{"20261229"}}}},
		{"day": "20261230", "basis": "front", "volume_unit": "lot", "items": []map[string]any{{"code": "600000.SH", "days": []string{"20261229"}}}},
		{"day": "20261230", "basis": "front", "volume_unit": "share", "items": []map[string]any{{"code": "", "days": []string{"20261229"}}}},
		{"day": "20261230", "basis": "front", "volume_unit": "share", "items": []map[string]any{{"code": "600000.SH"}}},
	}
	for i, doc := range badDocs {
		nf := needFile(t, doc)
		dbPath := filepath.Join(t.TempDir(), "trading.db")
		var out bytes.Buffer
		rc := runCLI([]string{"--need-file", nf, "--db", dbPath,
			"--today", "20261230", "--now", "2026-12-30T08:10:00Z"}, &out)
		if rc == 0 || !strings.Contains(out.String(), "BOX_DAILY_BAOSTOCK_INVALID_NEED") {
			t.Fatalf("case %d 应 fail-closed: rc=%d out=%s", i, rc, out.String())
		}
		if _, err := os.Stat(dbPath); err == nil {
			db := openStore(t, dbPath)
			rows, _ := db.BoxDailyBarsByCode("600000.SH", "front", "share", "", 0)
			db.Close()
			if len(rows) != 0 {
				t.Fatalf("case %d 非法 need 不应写库: %+v", i, rows)
			}
		}
	}
}

// TestPerCodeErrorIsolation 单 code 错误隔离：其余 code 正常写入、failed 计数、rc=1。
func TestPerCodeErrorIsolation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("code") {
		case "sh.600000":
			w.Write([]byte("error: upstream 500"))
		case "sz.000001":
			w.Write([]byte(testCSVHeader + "\n" +
				rowCSV("2026-12-29", "sz.000001", 20, 20.5, 19.5, 20.2, 100, 2000, "1", "baostock")))
		default:
			w.Write([]byte("error: unexpected"))
		}
	}))
	defer srv.Close()
	nf := needFile(t, baseNeed([]map[string]any{
		{"code": "600000.SH", "days": []string{"20261229"}},
		{"code": "000001.SZ", "days": []string{"20261229"}},
	}))
	dbPath := filepath.Join(t.TempDir(), "trading.db")
	var out bytes.Buffer
	rc := runCLI([]string{"--pyurl", srv.URL, "--need-file", nf, "--db", dbPath,
		"--today", "20261230", "--now", "2026-12-30T08:10:00Z"}, &out)
	if rc != 1 {
		t.Fatalf("有失败 code 应 rc=1，got %d out=%s", rc, out.String())
	}
	got := summaryFields(out.String())
	if got["failed"] != 1 || got["rows"] != 1 || got["accepted"] != 1 {
		t.Fatalf("统计不符: %v out=%s", got, out.String())
	}
	if !strings.Contains(out.String(), "BOX_DAILY_BAOSTOCK_CODE_ERR code=600000.SH") {
		t.Fatalf("应留错误观测: %s", out.String())
	}
	db := openStore(t, dbPath)
	defer db.Close()
	if rows, _ := db.BoxDailyBarsByCode("000001.SZ", "front", "share", "", 0); len(rows) != 1 {
		t.Fatalf("其余 code 应正常写入: %+v", rows)
	}
	if rows, _ := db.BoxDailyBarsByCode("600000.SH", "front", "share", "", 0); len(rows) != 0 {
		t.Fatalf("失败 code 不应写入: %+v", rows)
	}
}

// TestPyurlExplicit 请求打到 --pyurl 且 /kline 参数 adjust=2。
func TestPyurlExplicit(t *testing.T) {
	var gotPath string
	var gotQ map[string][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQ = r.URL.Query()
		w.Write([]byte(testCSVHeader + "\n" +
			rowCSV("2026-12-29", "sh.600000", 10, 10.5, 9.5, 10.2, 100, 1000, "1", "baostock")))
	}))
	defer srv.Close()
	nf := needFile(t, baseNeed([]map[string]any{
		{"code": "600000.SH", "days": []string{"20261229", "20261228"}},
	}))
	dbPath := filepath.Join(t.TempDir(), "trading.db")
	var out bytes.Buffer
	rc := runCLI([]string{"--pyurl", srv.URL, "--need-file", nf, "--db", dbPath,
		"--today", "20261230", "--now", "2026-12-30T08:10:00Z"}, &out)
	if rc != 0 {
		t.Fatalf("rc=%d out=%s", rc, out.String())
	}
	if gotPath != "/kline" {
		t.Fatalf("应请求 /kline，got %q", gotPath)
	}
	q := gotQ
	if len(q["adjust"]) == 0 || q["adjust"][0] != "2" ||
		q["code"][0] != "sh.600000" ||
		q["start"][0] != "2026-12-28" || q["end"][0] != "2026-12-29" {
		t.Fatalf("query 不符: %v", q)
	}
}

// TestSharedFileNeedPreferred carrier_shared.json 的 params.daily_bars_need 优先。
func TestSharedFileNeedPreferred(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "carrier_shared.json")
	raw, _ := json.Marshal(map[string]any{
		"params": map[string]any{
			"daily_bars_need": baseNeed([]map[string]any{
				{"code": "000001.SZ", "days": []string{"20261229"}},
			}),
		},
	})
	if err := os.WriteFile(shared, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	nf := needFile(t, baseNeed([]map[string]any{
		{"code": "600000.SH", "days": []string{"20261229"}},
	}))
	doc, err := loadNeed(shared, nf)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Items) != 1 || doc.Items[0].Code != "000001.SZ" {
		t.Fatalf("shared 应优先: %+v", doc.Items)
	}
	// shared 缺 daily_bars_need 时回落 need 文件。
	shared2 := filepath.Join(t.TempDir(), "carrier_shared.json")
	if err := os.WriteFile(shared2, []byte(`{"params":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	doc2, err := loadNeed(shared2, nf)
	if err != nil || len(doc2.Items) != 1 || doc2.Items[0].Code != "600000.SH" {
		t.Fatalf("应回落 need 文件: %+v err=%v", doc2, err)
	}
}
