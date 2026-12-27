package main

import (
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/store"
)

// seedDay 为指定股票与交易日写入 bars 根 5 分钟 K 线测试夹具（含量额）。
func seedDay(t *testing.T, db *store.DB, code, day string, bars int) {
	t.Helper()
	if bars <= 0 {
		return
	}
	list := make([]store.MinuteBar, 0, bars)
	for i := 0; i < bars; i++ {
		hm := time.Date(2000, 1, 1, 9, 35+i*5, 0, 0, time.UTC)
		list = append(list, store.MinuteBar{
			TsCode: code, Scale: 5, Ts: day + " " + hm.Format("15:04") + ":00",
			Open: 10, High: 10.1, Low: 9.9, Close: 10, Vol: 100, Amount: 1000,
		})
	}
	if _, err := db.UpsertMinuteBars(list); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

// TestBuildNeedMissingCodeDays 校验缺日/根数不足的判定与输出顺序。
func TestBuildNeedMissingCodeDays(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, cntime.Loc)
	// 20261222 缺；20261221 48 根够；20261218 只 10 根 -> 缺。
	seedDay(t, db, "600000.SH", "2026-12-21", 48)
	seedDay(t, db, "600000.SH", "2026-12-18", 10)
	seedDay(t, db, "000521.SZ", "2026-12-21", 48)
	doc := BuildNeed(db, []string{"600000", "000521.SZ"}, "20261222", 3, 200, now)
	if doc.Day != "20261222" || doc.MaxCodes != 200 || len(doc.Items) != 2 {
		t.Fatalf("unexpected doc: %+v", doc)
	}
	byCode := map[string][]string{}
	for _, it := range doc.Items {
		byCode[it.Code] = it.Days
	}
	// 交易日窗口为 20261222/20261221/20261218；600000.SH 仅 12-21 完整，缺 2 天。
	if got := byCode["600000.SH"]; len(got) != 2 || got[0] != "20261222" || got[1] != "20261218" {
		t.Fatalf("600000 days: %v", got)
	}
	if got := byCode["000521.SZ"]; len(got) != 2 || got[0] != "20261222" || got[1] != "20261218" {
		t.Fatalf("000521 days: %v", got)
	}
}

// TestBuildNeedCapAndSorted 校验 max_codes 截断、优先级排序与周末跳过。
func TestBuildNeedCapAndSorted(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, cntime.Loc)
	doc := BuildNeed(db, []string{"000003", "000001", "000002"}, "20261222", 2, 2, now)
	if len(doc.Items) != 2 {
		t.Fatalf("cap not applied: %+v", doc)
	}
	// 所有票缺失天数相同 -> 按传入优先级（池/持仓在前）取前 2。
	if doc.Items[0].Code != "000003.SZ" || doc.Items[1].Code != "000001.SZ" {
		t.Fatalf("priority/cap wrong: %+v", doc.Items)
	}
	// 交易日序列跳过周末且新到旧。
	if days := lastTradingDays("20261220", 2); len(days) != 2 || days[0] != "20261218" {
		t.Fatalf("lastTradingDays weekend: %v", days)
	}
}

// TestNormalizeCodesAndParse 校验代码去重补后缀与 --codes JSON 解析。
func TestNormalizeCodesAndParse(t *testing.T) {
	got := normalizeCodes([]string{"600000", "600000.SH", "000521.sz", "920001"})
	want := []string{"000521.SZ", "600000.SH", "920001.BJ"}
	if len(got) != len(want) {
		t.Fatalf("normalize: %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("normalize[%d]=%s want %s", i, got[i], want[i])
		}
	}
	arr, err := parseCodesArg(`["600000","000001"]`)
	if err != nil || len(arr) != 2 {
		t.Fatalf("parse json: %v %v", arr, err)
	}
}
