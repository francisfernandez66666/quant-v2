// asset_spec_test.go — §POSITION-LAYER B1（2026-12-02）AssetSpec 单点的 golden 与行为腿。
//
// 三件事必须同时成立（§288 ② ⑤）：
//  1. 20 只内置黄金 ETF 全部是 gold_etf，且**分两个子类**：实物金 14 只 T+0、黄金股 6 只 T+1
//     （整类一刀切成 T+0 会被券商拒单，这是 §290 ⑤ 的负锁）；
//  2. A 股三档（主板 9.9 / 双创 19.9 / 北交所 29.9）与手数、最小价位、T+N 与改前逐位相同；
//     2026-07-06 起沪深主板 ST 涨跌幅 10%（双创 ST 20%、北交 ST 30%），ST 与同板块普通股同档，
//     不按名称返回 0/4.9；
//  3. 单点化之后 `data.LimitUpPct` 与 `assetclass.LimitPct` 不许各写一份（漂移即红），
//     `ordbudget.DefaultLot` 与 `assetclass.AShareLot` 必须同一个数。
//
// English: B1 golden/behavior locks — gold ETFs split by T+N, A-share boards byte-identical
// to the pre-single-source values, and no second copy of lot size or limit percentages.
package assetclass_test

import (
	"testing"

	"quant-trading-v2/internal/assetclass"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/ordbudget"
)

// TestAssetSpecGoldSplit §288 ⑤ 的行为腿：20 只内置黄金 ETF 全部映射到 gold_etf，
// 且实物金 14 只 T+0、黄金股 6 只 T+1（整类一刀切成 T+0 会被券商拒单）。
func TestAssetSpecGoldSplit(t *testing.T) {
	physical := []string{"518600", "518660", "518680", "518800", "518850", "518860", "518880", "518890",
		"159812", "159830", "159831", "159834", "159934", "159937"}
	equity := []string{"517400", "517520", "159321", "159315", "159322", "159562"}
	for _, code := range physical {
		spec := assetclass.SpecOf(code, "")
		if spec.Class != assetclass.ClassGoldETF {
			t.Fatalf("%s 应为 gold_etf，实得 %q", code, spec.Class)
		}
		if spec.TPlusN != 0 {
			t.Fatalf("%s 是实物金 ETF，应 T+0（tPlusN=0），实得 %d", code, spec.TPlusN)
		}
	}
	for _, code := range equity {
		spec := assetclass.SpecOf(code, "")
		if spec.Class != assetclass.ClassGoldETF {
			t.Fatalf("%s 应为 gold_etf，实得 %q", code, spec.Class)
		}
		if spec.TPlusN != 1 {
			t.Fatalf("%s 是黄金股 ETF（股票型），应 T+1，实得 %d", code, spec.TPlusN)
		}
	}
	// 黄金实盘出厂态一律不可交易（账号键 + 平台白名单双控在 §290 落地）。
	if spec := assetclass.SpecOf("518880", ""); spec.TradableLive {
		t.Fatal("黄金 ETF 出厂态不应可实盘交易")
	}
}

// TestAssetSpecAShareGolden §288 ② 的 golden：给定代码 ⇒ 手数/板宽/涨跌停与改前逐一相等。
func TestAssetSpecAShareGolden(t *testing.T) {
	cases := []struct {
		code, name string
		board      string
		limit      float64
	}{
		{"600000.SH", "浦发银行", assetclass.BoardMain, 9.9},
		{"000001.SZ", "平安银行", assetclass.BoardMain, 9.9},
		{"300750.SZ", "宁德时代", assetclass.BoardWide, 19.9},
		{"688981.SH", "中芯国际", assetclass.BoardWide, 19.9},
		{"830799.BJ", "艾融软件", assetclass.BoardBSE, 29.9},
		{"920001.BJ", "北交所新股", assetclass.BoardBSE, 29.9},
		{"430047.BJ", "诺思兰德", assetclass.BoardBSE, 29.9},
		{"600001.SH", "ST某某", assetclass.BoardMain, 9.9},
		{"300001.SZ", "*ST创业", assetclass.BoardWide, 19.9},
	}
	for _, c := range cases {
		spec := assetclass.SpecOf(c.code, c.name)
		if spec.Class != assetclass.ClassAShare {
			t.Fatalf("%s 应为 a_share，实得 %q", c.code, spec.Class)
		}
		if spec.BoardKind != c.board {
			t.Fatalf("%s 板块应为 %q，实得 %q", c.code, c.board, spec.BoardKind)
		}
		if spec.LimitPct != c.limit {
			t.Fatalf("%s 涨停幅度应为 %v，实得 %v", c.code, c.limit, spec.LimitPct)
		}
		if spec.LotSize != 100 || spec.PriceTick != 0.01 || spec.TPlusN != 1 || !spec.TradableLive {
			t.Fatalf("%s A 股规格漂移: %+v", c.code, spec)
		}
	}
}

// TestLimitUpPctSingleSource 单点化后行为必须逐位相等：data.LimitUpPct 转调 assetclass.LimitPct。
// 这枚锁盯的是"两边各写一份值"这类回潮（一旦漂移，paper/engine/dragon/btreplay 会分头用不同档）。
func TestLimitUpPctSingleSource(t *testing.T) {
	codes := [][2]string{
		{"600000.SH", "主板"}, {"300750.SZ", "创业板"}, {"688981.SH", "科创板"},
		{"830799.BJ", "北交所"}, {"920001.BJ", "北交所92"}, {"600001.SH", "ST某"},
		{"518880.SH", "黄金ETF"}, {"159937.SZ", "黄金ETF深"},
	}
	for _, c := range codes {
		if got, want := data.LimitUpPct(c[0], c[1]), assetclass.LimitPct(c[0], c[1]); got != want {
			t.Fatalf("%s(%s): data.LimitUpPct=%v 与 assetclass.LimitPct=%v 漂移", c[0], c[1], got, want)
		}
	}
	// derive 链读的三张写法表也必须仍是同一份（载体侧靠它分档）。
	if bands := data.LimitUpPctBands(); bands["wide"] != 19.9 || bands["bse"] != 29.9 ||
		bands["main"] != 9.9 || bands["star"] != 19.9 {
		t.Fatalf("LimitUpPctBands 档位漂移: %+v", bands)
	}
	if _, ok := data.LimitUpPctBands()["st"]; ok {
		t.Fatal("LimitUpPctBands 不得再有 st 档位（ST 与同板块普通股同档）")
	}
	if _, ok := data.LimitUpPctProbeCodes()["st"]; ok {
		t.Fatal("LimitUpPctProbeCodes 不得再有 st 项")
	}
	if st, ok := data.LimitUpBoardTables()["st"].([]string); !ok || len(st) != 1 || st[0] != "ST" {
		t.Fatalf("LimitUpBoardTables 的 st 名称标记表必须保留: %v", data.LimitUpBoardTables()["st"])
	}
	if assetclass.LimitPct("600001.SH", "ST某") != 9.9 || data.LimitUpPct("600001.SH", "ST某") != 9.9 {
		t.Fatal("主板 ST 应与普通主板同档 9.9（2026-07-06 起 ST 涨停 10%）")
	}
	if assetclass.LimitPct("300001.SZ", "*ST创业") != 19.9 || data.LimitUpPct("300001.SZ", "*ST创业") != 19.9 {
		t.Fatal("创业板 ST 应与同板块同档 19.9（20%）")
	}
	if assetclass.LimitPct("830000.BJ", "*ST北交") != 29.9 || data.LimitUpPct("830000.BJ", "*ST北交") != 29.9 {
		t.Fatal("北交所 ST 应与同板块同档 29.9（30%）")
	}
	want := assetclass.WideBoardPrefixes()
	got, _ := data.LimitUpBoardTables()["wide"].([]string)
	if len(got) != len(want) {
		t.Fatalf("宽幅板前缀长度漂移: %v vs %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("宽幅板前缀第 %d 位漂移: %q vs %q", i, got[i], want[i])
		}
	}
}

// TestDefaultLotAlias 手数只有一个家：ordbudget.DefaultLot 与 assetclass.AShareLot 必须相等。
func TestDefaultLotAlias(t *testing.T) {
	if ordbudget.DefaultLot != assetclass.AShareLot {
		t.Fatalf("手数真源漂移: ordbudget.DefaultLot=%d assetclass.AShareLot=%d",
			ordbudget.DefaultLot, assetclass.AShareLot)
	}
	for _, code := range []string{"600000.SH", "300750.SZ", "830799.BJ", "518880.SH"} {
		if assetclass.LotSizeOf(code) != ordbudget.DefaultLot {
			t.Fatalf("%s 手数与 DefaultLot 不一致", code)
		}
	}
}
