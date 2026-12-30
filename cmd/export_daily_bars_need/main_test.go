package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

func seedBoxDaily(t *testing.T, db *store.DB, code, day, source, basis, unit string) {
	t.Helper()
	row := store.BoxDailyBar{
		TsCode: code, TradeDate: day, Basis: basis, VolumeUnit: unit, Source: source,
		Open: 10, High: 11, Low: 9.5, Close: 10.5, Vol: 1000, Amount: 10000,
	}
	if err := db.UpsertBoxDailyBars("u_box", []store.BoxDailyBar{row}, time.Now()); err != nil {
		t.Fatalf("seed box daily: %v", err)
	}
}

// TestBuildNeedOnlyQmtMainSourceCounts hithink/baostock/异口径行不使 need 消失。
func TestBuildNeedOnlyQmtMainSourceCounts(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, cntime.Loc)
	// day=20261222 之前 3 个交易日：20261221 / 20261218 / 20261217。
	seedBoxDaily(t, db, "600000.SH", "20261221", "qmt", "front", "share")
	seedBoxDaily(t, db, "600000.SH", "20261218", "hithink", "front", "share")
	seedBoxDaily(t, db, "600000.SH", "20261218", "baostock", "front", "share")
	seedBoxDaily(t, db, "600000.SH", "20261217", "qmt", "front", "share")
	// 异口径 qmt 行不得算主源覆盖。
	seedBoxDaily(t, db, "600000.SH", "20261218", "qmt", "back", "share")
	seedBoxDaily(t, db, "600000.SH", "20261218", "qmt", "front", "lot")

	doc := BuildNeed(db, []string{"600000"}, "20261222", 3, 200, now)
	if doc.Day != "20261222" || doc.Basis != "front" || doc.VolumeUnit != "share" ||
		doc.MaxCodes != 200 || doc.Days != 3 || len(doc.Items) != 1 {
		t.Fatalf("unexpected doc head: %+v", doc)
	}
	if doc.GeneratedAt != "2026-12-22T02:00:00Z" {
		t.Fatalf("generated_at 应为 UTC RFC3339: %s", doc.GeneratedAt)
	}
	item := doc.Items[0]
	if item.Code != "600000.SH" {
		t.Fatalf("code 应补后缀归一: %+v", item)
	}
	// 20261218 只有 hithink/baostock + 异口径行 ⇒ 仍缺主源；另两天 qmt 已覆盖。
	if len(item.Days) != 1 || item.Days[0] != "20261218" {
		t.Fatalf("need days 不符（仅缺 hithink/baostock 日）: %v", item.Days)
	}
}

// TestBuildNeedCapSortedAndDefaults max_codes 截断/缺日数排序/池优先级/默认值/周末跳过。
func TestBuildNeedCapSortedAndDefaults(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, cntime.Loc)

	// day=20261220 是周日：前 2 个交易日应为 20261218、20261217。
	days := prevTradingDays("20261220", 2)
	if len(days) != 2 || days[0] != "20261218" || days[1] != "20261217" {
		t.Fatalf("prevTradingDays 周末跳过/新到旧失败: %v", days)
	}
	if got := prevTradingDays("20261220", 0); len(got) != 0 {
		t.Fatalf("n<=0 应返回空: %v", got)
	}

	// 000002.SZ/000003.SZ 缺 2 天；000001.SZ 缺 1 天（已有 20261218）。缺得多的排前。
	seedBoxDaily(t, db, "000001.SZ", "20261218", "qmt", "front", "share")
	doc := BuildNeed(db, []string{"000003", "000001", "000002"}, "20261220", 2, 0, now)
	if len(doc.Items) != 3 {
		t.Fatalf("应有 3 项缺口: %+v", doc.Items)
	}
	byCode := map[string][]string{}
	for _, it := range doc.Items {
		byCode[it.Code] = it.Days
	}
	if got := byCode["000002.SZ"]; len(got) != 2 || got[0] != "20261218" || got[1] != "20261217" {
		t.Fatalf("000002.SZ 缺日应新到旧 2 天: %v", got)
	}
	// 缺 2 天的按池序 000003.SZ、000002.SZ 排前；缺 1 天的 000001.SZ 垫后。
	if doc.Items[0].Code != "000003.SZ" || doc.Items[1].Code != "000002.SZ" ||
		doc.Items[2].Code != "000001.SZ" {
		t.Fatalf("排序/优先级错误: %+v", doc.Items)
	}
	// max_codes=2 截断保留前两项（缺日数多者优先）。
	capped := BuildNeed(db, []string{"000003", "000001", "000002"}, "20261220", 2, 2, now)
	if len(capped.Items) != 2 || capped.Items[0].Code != "000003.SZ" ||
		capped.Items[1].Code != "000002.SZ" {
		t.Fatalf("max_codes=2 截断/排序不符: %+v", capped.Items)
	}

	// 默认值：maxCodes<=0 -> 2000；days<=0 -> 80（不实际展开 80 天，仅校验头字段）。
	var wide []string
	for i := 0; i < 10; i++ {
		wide = append(wide, "600000")
	}
	def := BuildNeed(db, wide, "20261222", 0, 0, now)
	if def.MaxCodes != 2000 || def.Days != 80 {
		t.Fatalf("默认 max_codes/days 应为 2000/80: %+v", def)
	}
	if len(def.Items) != 1 {
		t.Fatalf("重复代码应去重成 1 项: %+v", def.Items)
	}
	// db nil 或无代码：返回空 items（非 nil）。
	if empty := BuildNeed(nil, []string{"600000"}, "20261222", 3, 10, now); len(empty.Items) != 0 {
		t.Fatalf("db nil 应空清单: %+v", empty)
	}
	if empty := BuildNeed(db, nil, "20261222", 3, 10, now); len(empty.Items) != 0 {
		t.Fatalf("无代码应空清单: %+v", empty)
	}
}

// TestClosedDaysFromTradeCalAndPrevTradingDays 验证 trade_cal 休市日注入后 prevTradingDays 跳过节假日。
func TestClosedDaysFromTradeCalAndPrevTradingDays(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	t.Cleanup(func() { data.SetClosedDays(nil) })
	rows := []map[string]any{
		{"cal_date": "20260923", "is_open": 1},
		{"cal_date": "20260924", "is_open": 1},
		{"cal_date": "20260925", "is_open": 0},
		{"cal_date": "20260926", "is_open": 0},
		{"cal_date": "20260927", "is_open": 0},
		{"cal_date": "20260928", "is_open": 1},
	}
	if _, err := db.InsertRows("trade_cal", []string{"cal_date", "is_open"}, rows); err != nil {
		t.Fatalf("seed trade_cal: %v", err)
	}
	days, err := closedDaysFromTradeCal(db)
	if err != nil {
		t.Fatalf("closedDaysFromTradeCal: %v", err)
	}
	if len(days) != 3 || days[0] != "20260925" || days[1] != "20260926" || days[2] != "20260927" {
		t.Fatalf("closed days 不符: %v", days)
	}
	data.SetClosedDays(days)
	got := prevTradingDays("20260928", 2)
	if len(got) != 2 || got[0] != "20260924" || got[1] != "20260923" {
		t.Fatalf("prevTradingDays 应跳过中秋休市日: %v", got)
	}
	now := time.Date(2026, 9, 28, 10, 0, 0, 0, cntime.Loc)
	doc := BuildNeed(db, []string{"600000"}, "20260928", 2, 100, now)
	if len(doc.Items) != 1 {
		t.Fatalf("应有 1 项缺口: %+v", doc.Items)
	}
	for _, d := range doc.Items[0].Days {
		if d == "20260925" {
			t.Fatalf("休市日 20260925 不应进入 need: %v", doc.Items[0].Days)
		}
	}
	if got := doc.Items[0].Days; len(got) != 2 || got[0] != "20260924" || got[1] != "20260923" {
		t.Fatalf("need 缺日应为 0924/0923: %v", got)
	}
}

// TestClosedDaysFromTradeCalMissingTableFallsBack 空日历库不阻断，保持周末口径兜底。
func TestClosedDaysFromTradeCalMissingTableFallsBack(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	t.Cleanup(func() { data.SetClosedDays(nil) })
	days, err := closedDaysFromTradeCal(db)
	if err != nil {
		t.Fatalf("空 trade_cal 应返回空且不报错: %v", err)
	}
	if len(days) != 0 {
		t.Fatalf("空库不应有休市日: %v", days)
	}
	got := prevTradingDays("20261220", 2)
	if len(got) != 2 || got[0] != "20261218" || got[1] != "20261217" {
		t.Fatalf("周末口径兜底不符: %v", got)
	}
}

// TestOrderedUniverseParseCodesAndShared 代码归一/去重、--codes 三形态与 shared 读取。
func TestOrderedUniverseParseCodesAndShared(t *testing.T) {
	got := orderedUniverse([]string{"600000", "600000.SH", "000521.sz", "920001", "", "000521.SZ"})
	want := []string{"600000.SH", "000521.SZ", "920001.BJ"}
	if len(got) != len(want) {
		t.Fatalf("orderedUniverse: %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("orderedUniverse[%d]=%s want %s", i, got[i], want[i])
		}
	}

	// 锁定 parseCodesArg 对 JSON 数组与逗号/换行混合输入均解析为保序裸码数组。
	arr, err := parseCodesArg(`["600000","000001"]`)
	if err != nil || len(arr) != 2 || arr[0] != "600000" {
		t.Fatalf("parseCodesArg json: %v %v", arr, err)
	}
	arr2, err := parseCodesArg("600000,000001.SZ\n920001")
	if err != nil || len(arr2) != 3 {
		t.Fatalf("parseCodesArg text: %v %v", arr2, err)
	}
	dir := t.TempDir()
	fpath := filepath.Join(dir, "codes.txt")
	if err := os.WriteFile(fpath, []byte("600000\n000001,000002.SZ\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	arr3, err := parseCodesArg(fpath)
	if err != nil || len(arr3) != 3 || arr3[2] != "000002.SZ" {
		t.Fatalf("parseCodesArg file: %v %v", arr3, err)
	}
	if _, err := parseCodesArg("[bad"); err == nil {
		t.Fatalf("畸形 JSON 应报错")
	}
	if none, err := parseCodesArg("  "); err != nil || len(none) != 0 {
		t.Fatalf("空参数应空切片: %v %v", none, err)
	}

	shared := filepath.Join(dir, "carrier_shared.json")
	raw, _ := json.Marshal(map[string]any{
		"params": map[string]any{
			"symbols": []string{"600000.SH", "000001.SZ"},
			"precalc": map[string]any{"000002.SZ": map[string]any{"x": 1}, "600519.SH": map[string]any{}},
		},
	})
	if err := os.WriteFile(shared, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	fromShared := codesFromShared(shared)
	if len(fromShared) != 4 {
		t.Fatalf("codesFromShared 应 = symbols + 排序 precalc keys: %v", fromShared)
	}
	if codesFromShared("") != nil && len(codesFromShared("")) != 0 {
		t.Fatalf("空 shared 路径应空")
	}

	// 锁定 writeJSON 自动建目录且产出可被解码的完整 NeedDoc（basis/volume_unit 不丢失）。
	out := filepath.Join(dir, "out", "need.json")
	doc := NeedDoc{Day: "20261222", GeneratedAt: "2026-12-22T02:00:00Z",
		Basis: "front", VolumeUnit: "share", MaxCodes: 10, Days: 3,
		Items: []NeedItem{{Code: "600000.SH", Days: []string{"20261218"}}}}
	if err := writeJSON(out, doc); err != nil {
		t.Fatalf("writeJSON: %v", err)
	}
	var back NeedDoc
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if back.Day != "20261222" || len(back.Items) != 1 || back.Items[0].Code != "600000.SH" {
		t.Fatalf("writeJSON 往返不符: %+v", back)
	}
	info, _ := os.Stat(out)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("need 输出文件权限应 0600，got %v", info.Mode().Perm())
	}
}
