// §ADJ-HITHINK §5.2 读侧 fail-closed 测试：
// HfqBars/RawBars 唯一源 hithink（ths_daily + ths_adj_factor），旧 adj_factor 已归档；
// 缺因子/篡改/版本不符/路由未就绪一律显式报错，绝不返回 partial bars 或回退 raw。
package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestHfqBarsAdjForwardFill：事件因子按乘数在除权日变化，hfq_close=close×factor。
// 合成 40 个连续日：dates[10] 10送10（乘数 2），dates[25] 派息 5（乘数 2）→ 因子 1→2→4。
func TestHfqBarsAdjForwardFill(t *testing.T) {
	db := testDB(t)
	dates := make([]string, 40)
	rows := make([]ThsDailyRow, 0, len(dates))
	base := time.Date(2025, 3, 3, 0, 0, 0, 0, time.UTC)
	for i := range dates {
		dates[i] = base.AddDate(0, 0, i).Format("20060102")
		rows = append(rows, ThsDailyRow{
			TsCode: "600000.SH", TradeDate: dates[i],
			Open: 10, High: 10, Low: 10, Close: 10, Vol: 100, Amount: 1000,
		})
	}
	const ev1, ev2 = 10, 25
	events := []ThsAdjEvent{
		{TsCode: "600000.SH", ExDate: dates[ev1], BonusRatio: 1.0},
		{TsCode: "600000.SH", ExDate: dates[ev2], Dividend: 5.0},
	}
	seedStoreThs(t, db, rows, events, "adj-ff-001")

	bars, err := db.HfqBars("600000.SH", dates[0], dates[len(dates)-1])
	if err != nil {
		t.Fatalf("HfqBars: %v", err)
	}
	if len(bars) != len(dates) {
		t.Fatalf("HfqBars 条数=%d，期望 %d", len(bars), len(dates))
	}
	wantAdj := func(i int) float64 {
		switch {
		case i >= ev2:
			return 4.0
		case i >= ev1:
			return 2.0
		default:
			return 1.0
		}
	}
	for i, b := range bars {
		want := 10.0 * wantAdj(i)
		if b.Date != dates[i] || b.Close != want {
			t.Fatalf("第 %d 日(%s) hfq_close=%.4f，期望 %.4f", i, b.Date, b.Close, want)
		}
	}
	// 相邻 hfq 收益与理论值一致：除权日 close 固定 10，理论含权收益 = 10×m / 10 - 1
	ret1 := bars[ev1].Close/bars[ev1-1].Close - 1
	if ret1 < 0.999999 || ret1 > 1.000001 {
		t.Fatalf("ev1 日 hfqRet=%v 应约 100%%", ret1)
	}
	if bars[ev1-1].Close != 10.0 {
		t.Fatalf("除权前一日不应被未来事件污染: %.2f", bars[ev1-1].Close)
	}
}

// TestHfqBarsAdjNoEventStock 无事件股票复权前后应近似原价（前向填充不造假因子）。
func TestHfqBarsAdjNoEventStock(t *testing.T) {
	db := testDB(t)
	base := time.Date(2025, 6, 2, 0, 0, 0, 0, time.UTC)
	var rows []ThsDailyRow
	for i := 0; i < 5; i++ {
		rows = append(rows, ThsDailyRow{
			TsCode: "000900.SZ", TradeDate: base.AddDate(0, 0, i).Format("20060102"),
			Open: 5, High: 5, Low: 5, Close: 5, Vol: 1, Amount: 5,
		})
	}
	seedStoreThs(t, db, rows, nil, "adj-noevent-001")
	bars, err := db.HfqBars("000900.SZ", "20250601", "20250610")
	if err != nil {
		t.Fatalf("HfqBars: %v", err)
	}
	if len(bars) != 5 {
		t.Fatalf("无事件标的应返回 5 根，实际 %d", len(bars))
	}
	for _, b := range bars {
		if b.Close != 5.0 {
			t.Fatalf("无事件标的 hfq 应等于原始价，实际 %.2f", b.Close)
		}
	}
}

// TestHfqBarsAdjMissingFactorFailsClosed 缺复权因子时读侧 fail-closed，不得静默用 1.0 冒充。
func TestHfqBarsAdjMissingFactorFailsClosed(t *testing.T) {
	db := testDB(t)
	var rows []ThsDailyRow
	for i := 0; i < 5; i++ {
		rows = append(rows, ThsDailyRow{
			TsCode: "000901.SZ", TradeDate: time.Date(2025, 7, i+1, 0, 0, 0, 0, time.UTC).Format("20060102"),
			Open: 8, High: 8, Low: 8, Close: 8, Vol: 10, Amount: 80,
		})
	}
	seedStoreThs(t, db, rows, nil, "adj-miss-001")
	if _, err := db.db.Exec(`DELETE FROM ths_adj_factor WHERE ts_code=? AND trade_date=?`, "000901.SZ", rows[2].TradeDate); err != nil {
		t.Fatal(err)
	}
	bars, err := db.HfqBars("000901.SZ", rows[0].TradeDate, rows[4].TradeDate)
	if err == nil {
		t.Fatal("缺因子应 fail-closed")
	}
	if !errors.Is(err, ErrAdjMissing) {
		var se *ThsAdjSanityError
		if !errors.As(err, &se) {
			t.Fatalf("错误类型应 ErrAdjMissing 或 *ThsAdjSanityError: %v", err)
		}
	}
	if len(bars) != 0 {
		t.Fatalf("失败时不得返回部分 bars: %d", len(bars))
	}
}

func TestHfqBarsAdjRejectsTamperedSeries(t *testing.T) {
	db := testDB(t)
	var rows []ThsDailyRow
	for i := 0; i < 6; i++ {
		rows = append(rows, ThsDailyRow{
			TsCode: "000902.SZ", TradeDate: time.Date(2025, 8, i+1, 0, 0, 0, 0, time.UTC).Format("20060102"),
			Open: 12, High: 12, Low: 12, Close: 12, Vol: 10, Amount: 120,
		})
	}
	seedStoreThs(t, db, rows, nil, "adj-tamper-001")
	assertSanity := func(label string, wantDate string) {
		t.Helper()
		bars, err := db.HfqBars("000902.SZ", rows[0].TradeDate, rows[5].TradeDate)
		if err == nil {
			t.Fatalf("%s: 应报错", label)
		}
		var se *ThsAdjSanityError
		if !errors.As(err, &se) || len(se.Issues) == 0 {
			t.Fatalf("%s: 应 *ThsAdjSanityError 含 issues: %v", label, err)
		}
		if wantDate != "" && se.Issues[0].Date != wantDate {
			t.Fatalf("%s: 首条 issue 日期=%q 期望 %q (%+v)", label, se.Issues[0].Date, wantDate, se.Issues[0])
		}
		if len(bars) != 0 {
			t.Fatalf("%s: 失败不得返回 bars", label)
		}
	}
	// 非事件日改因子
	if _, err := db.db.Exec(`UPDATE ths_adj_factor SET factor=1.5 WHERE ts_code=? AND trade_date=?`, "000902.SZ", rows[3].TradeDate); err != nil {
		t.Fatal(err)
	}
	assertSanity("tampered non-event", rows[3].TradeDate)
	// 恢复后版本不一致
	if _, err := db.db.Exec(`UPDATE ths_adj_factor SET factor=1.0 WHERE ts_code=? AND trade_date=?`, "000902.SZ", rows[3].TradeDate); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`UPDATE ths_adj_factor_meta SET data_version='other' WHERE ts_code=?`, "000902.SZ"); err != nil {
		t.Fatal(err)
	}
	assertSanity("version mismatch", rows[0].TradeDate)
	if _, err := db.db.Exec(`UPDATE ths_adj_factor_meta SET data_version='adj-tamper-001' WHERE ts_code=?`, "000902.SZ"); err != nil {
		t.Fatal(err)
	}
	// 区间前一日被篡改 → 边界校验失败
	if _, err := db.db.Exec(`UPDATE ths_adj_factor SET factor=2.0 WHERE ts_code=? AND trade_date=?`, "000902.SZ", rows[1].TradeDate); err != nil {
		t.Fatal(err)
	}
	bars, err := db.HfqBars("000902.SZ", rows[2].TradeDate, rows[5].TradeDate)
	if err == nil {
		t.Fatal("边界前一日篡改应报错")
	}
	var se *ThsAdjSanityError
	if !errors.As(err, &se) || len(se.Issues) == 0 {
		t.Fatalf("边界篡改应报 ThsAdjSanityError: %v", err)
	}
	if len(bars) != 0 {
		t.Fatal("边界失败不得返回 bars")
	}
}

func TestHfqBarsAdjSourceNotReady(t *testing.T) {
	db := testDB(t)
	rows := []ThsDailyRow{{TsCode: "000903.SZ", TradeDate: "20250901", Open: 9, High: 9, Low: 9, Close: 9, Vol: 1, Amount: 9}}
	seedStoreThs(t, db, rows, nil, "adj-ready-001")
	ConfigureSource("", false)
	if bars, err := db.HfqBars("000903.SZ", "20250901", "20250901"); !errors.Is(err, ErrAdjSourceNotReady) || len(bars) != 0 {
		t.Fatalf("未装配路由应 ErrAdjSourceNotReady: bars=%v err=%v", bars, err)
	}
	ConfigureSource("hithink", false)
	if _, err := db.HfqBars("000903.SZ", "20250901", "20250901"); !errors.Is(err, ErrAdjSourceNotReady) {
		t.Fatalf("ths_factors_ready=false 应 ErrAdjSourceNotReady: %v", err)
	}
	ConfigureSource("hithink", true)
	if bars, err := db.HfqBars("000903.SZ", "20250901", "20250901"); err != nil || len(bars) != 1 {
		t.Fatalf("就绪后应可读: bars=%v err=%v", bars, err)
	}
}

func TestHfqBarsDoesNotQueryLegacyAdjFactor(t *testing.T) {
	db := testDB(t)
	rows := []ThsDailyRow{{TsCode: "000904.SZ", TradeDate: "20250902", Open: 7, High: 7, Low: 7, Close: 7, Vol: 1, Amount: 7}}
	seedStoreThs(t, db, rows, nil, "adj-legacy-001")
	if _, err := db.db.Exec(`DROP TABLE IF EXISTS adj_factor`); err != nil {
		t.Fatalf("drop legacy adj_factor: %v", err)
	}
	bars, err := db.HfqBars("000904.SZ", "20250902", "20250902")
	if err != nil || len(bars) != 1 || bars[0].Close != 7 {
		t.Fatalf("新库无旧 adj_factor 表应正常工作: bars=%v err=%v", bars, err)
	}
}

// TestConfigureSourceSingleEntry 装配收口锁（§P0-A 三轮补强·范围盲区）：
// 路由只能经唯一入口 ConfigureSource / ConfigureSourceFromFile 装配。
func TestConfigureSourceSingleEntry(t *testing.T) {
	defer ConfigureSource("", false)

	ConfigureSource("HiThink ", false)
	if ths, ready := CurrentSource(); !ths || ready {
		t.Fatalf("primary_source=\"HiThink \" 应装配为 ths_daily=true/门禁=false，实际 %v/%v", ths, ready)
	}
	ConfigureSource("baostock", true)
	if ths, ready := CurrentSource(); ths || !ready {
		t.Fatalf("primary_source=baostock 应为 ths_daily=false（门禁独立），实际 %v/%v", ths, ready)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"rules":{"data":{"primary_source":"hithink","ths_factors_ready":true}}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := ConfigureSourceFromFile(path); err != nil {
		t.Fatalf("ConfigureSourceFromFile: %v", err)
	}
	if ths, ready := CurrentSource(); !ths || !ready {
		t.Fatalf("应从 config.json 装配为 ths_daily=true/门禁=true，实际 %v/%v", ths, ready)
	}
	if err := ConfigureSourceFromFile(filepath.Join(t.TempDir(), "not-exist.json")); err == nil {
		t.Fatal("配置文件缺失时应返回 error 并回落默认")
	}
	if ths, ready := CurrentSource(); ths || ready {
		t.Fatalf("缺省装配应为旧表 + 门禁关，实际 %v/%v", ths, ready)
	}
}
