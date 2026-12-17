package patternlib

import (
	"math"
	"testing"
	"time"

	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/strategy"
)

func mkBars(n int) []data.KLine {
	bars := make([]data.KLine, n)
	for i := range bars {
		bars[i] = data.KLine{
			Date:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.Local).AddDate(0, 0, i),
			Open:   10 + float64(i)*0.1,
			High:   10.5 + float64(i)*0.1,
			Low:    9.8 + float64(i)*0.1,
			Close:  10.1 + float64(i)*0.1,
			Volume: 1000 + float64(i)*10,
		}
	}
	return bars
}

// TestCompleteBarsExcludesLiveBar 完成 K 过滤：liveIncomplete=true 剔除末根，false 原样。
func TestCompleteBarsExcludesLiveBar(t *testing.T) {
	bars := mkBars(5)
	got := CompleteBars(bars, true)
	if len(got) != 4 {
		t.Fatalf("CompleteBars(live) len=%d want 4", len(got))
	}
	if got[len(got)-1].Close != bars[3].Close {
		t.Fatalf("last closed bar mismatch")
	}
	if same := CompleteBars(bars, false); len(same) != 5 {
		t.Fatalf("CompleteBars(closed) len=%d want 5", len(same))
	}
	last, ok := LastClosed(bars, true)
	if !ok || last.Close != bars[3].Close {
		t.Fatalf("LastClosed mismatch ok=%v close=%v", ok, last.Close)
	}
	if _, ok := LastClosed(nil, true); ok {
		t.Fatal("LastClosed(nil) should be false")
	}
}

func TestOverheatedGain20(t *testing.T) {
	bars := mkBars(22)
	// 构造 20 日涨幅 50%：首根 10，末根 15
	bars[1].Close = 10
	for i := 2; i < len(bars); i++ {
		bars[i].Close = 10 + (5.0/float64(len(bars)-2))*float64(i-1)
	}
	bars[len(bars)-1].Close = 15
	hit, why := Overheated(bars, &data.StockInfo{Code: "600000", Name: "浦发银行"}, GuardConfig{OverheatMaxGainPct: 0.40})
	if !hit || why == "" {
		t.Fatalf("expected overheat hit, got hit=%v why=%q", hit, why)
	}
	if hit, _ := Overheated(bars, &data.StockInfo{Code: "600000", Name: "浦发银行"}, GuardConfig{OverheatMaxGainPct: 0.60}); hit {
		t.Fatal("60% cap should not trigger at 50%")
	}
}

// TestChaseAndLiquidity 追高与流动性闸：超阈值命中，0=off 不触发。
func TestChaseAndLiquidity(t *testing.T) {
	if hit, _ := ChaseTooFar(10, 10.2, GuardConfig{ChaseMaxGapPct: 0.03}); hit {
		t.Fatal("2% gap within 3% should pass")
	}
	hit, why := ChaseTooFar(10, 10.5, GuardConfig{ChaseMaxGapPct: 0.03})
	if !hit || why == "" {
		t.Fatal("5% gap should trigger chase")
	}
	if hit, _ := ChaseTooFar(10, 20, GuardConfig{}); hit {
		t.Fatal("0=off must not trigger")
	}
	if hit, _ := LiquidityTooThin(&data.StockInfo{Amount: 100}, GuardConfig{MinAmount: 1000}); !hit {
		t.Fatal("thin liquidity should trigger")
	}
	if hit, _ := LiquidityTooThin(&data.StockInfo{Amount: 100}, GuardConfig{}); hit {
		t.Fatal("0=off liquidity must not trigger")
	}
}

// TestFailExit 失败退出：回撤止损、时间止损命中，空 EntryAt 跳过时间止损。
func TestFailExit(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.Local)
	bars := []strategy.KLine{{Close: 8.0}}
	res := FailExit(Entry{EntryAt: "2026-12-08", EntryPrice: 10, HighestPrice: 11, Now: now}, bars, GuardConfig{FailExitDrawdownPct: 0.05})
	if res == nil {
		t.Fatal("20% drawdown should trigger fail exit")
	}
	res = FailExit(Entry{EntryAt: "2026-12-08", EntryPrice: 10, HighestPrice: 10, Now: now}, bars, GuardConfig{FailExitDays: 2})
	if res == nil {
		t.Fatal("2 days held should trigger time exit")
	}
	if res := FailExit(Entry{EntryPrice: 10, HighestPrice: 10, Now: now}, bars, GuardConfig{FailExitDays: 2}); res != nil {
		t.Fatal("empty EntryAt must skip time exit")
	}
}

// TestRankAndZScore 横截面分位（含并列/单输入）与稳健 z（MAD=0 归零）。
func TestRankAndZScore(t *testing.T) {
	r := CrossSectionalRank([]float64{10, 20, 30})
	if math.Abs(r[0]-0) > 1e-9 || math.Abs(r[1]-0.5) > 1e-9 || math.Abs(r[2]-1) > 1e-9 {
		t.Fatalf("rank=%v", r)
	}
	r = CrossSectionalRank([]float64{5, 5, 5})
	if r[0] != 1 || r[1] != 1 || r[2] != 1 {
		t.Fatalf("ties rank=%v", r)
	}
	if r := CrossSectionalRank([]float64{7}); r[0] != 1.0 {
		t.Fatalf("single rank=%v", r)
	}
	z := ZScore([]float64{1, 2, 3, 4, 100})
	if len(z) != 5 || z[0] >= z[4] {
		t.Fatalf("z=%v", z)
	}
	if zz := ZScore([]float64{2, 2, 2}); zz[0] != 0 {
		t.Fatalf("zero mad z=%v", zz)
	}
}

// TestCrossSectionalRankTieFriendly 上界秩分位 golden：空/单输入/无并列乱序/全并列/
// 最高并列/混合并列/次高并列，与 Python 镜像 test_pg_cross_sectional_rank_tie_friendly 一一对应。
func TestCrossSectionalRankTieFriendly(t *testing.T) {
	cases := []struct {
		name string
		in   []float64
		want []float64
	}{
		{"empty", []float64{}, []float64{}},
		{"single", []float64{7}, []float64{1.0}},
		{"no_tie_unsorted", []float64{30, 10, 20}, []float64{1.0, 0.0, 0.5}},
		{"all_tie", []float64{5, 5, 5}, []float64{1.0, 1.0, 1.0}},
		{"top_tie", []float64{30, 10, 30}, []float64{1.0, 0.0, 1.0}},
		{"mixed_tie", []float64{10, 10, 20, 30}, []float64{1.0 / 3.0, 1.0 / 3.0, 2.0 / 3.0, 1.0}},
		{"second_tie", []float64{10, 20, 20, 30}, []float64{0.0, 2.0 / 3.0, 2.0 / 3.0, 1.0}},
	}
	for _, tc := range cases {
		got := CrossSectionalRank(tc.in)
		if len(got) != len(tc.want) {
			t.Fatalf("%s: len=%d want %d (%v)", tc.name, len(got), len(tc.want), got)
		}
		for i := range tc.want {
			if math.Abs(got[i]-tc.want[i]) > 1e-9 {
				t.Fatalf("%s: got[%d]=%v want %v (all=%v)", tc.name, i, got[i], tc.want[i], got)
			}
		}
	}
}

// TestConsecutiveBoardsSTSameBand §DRAGON-UPSTOP-FIX：ConsecutiveBoards 返回 (int,bool)，
// 2026-07-06 起 ST 与同板块普通股同档（主板 9.9%）；Overheated 按真实连板数判过热门槛。
func TestConsecutiveBoardsSTSameBand(t *testing.T) {
	bars := []data.KLine{{Close: 10}, {Close: 11}, {Close: 12.1}}
	if n, ok := ConsecutiveBoards(bars, "600000", "浦发银行"); !ok || n != 2 {
		t.Fatalf("非 ST 连板应 (2,true), got (%d,%v)", n, ok)
	}
	if n, ok := ConsecutiveBoards(bars, "600000", "*ST测试"); !ok || n != 2 {
		t.Fatalf("主板 ST 连板应与非 ST 同档 (2,true), got (%d,%v)", n, ok)
	}
	si := &data.StockInfo{Code: "600000", Name: "*ST测试"}
	hit, why := Overheated(bars, si, GuardConfig{MaxConsecutiveBoards: 1})
	if !hit || !contains(why, "连板2>1") {
		t.Fatalf("连板数超过上限应拦, got hit=%v why=%q", hit, why)
	}
	if hit, why := Overheated(bars, si, GuardConfig{MaxConsecutiveBoards: 3}); hit {
		t.Fatalf("连板 2 未超上限 3 不应拦, got %q", why)
	}
	if hit, why := Overheated(bars, si, GuardConfig{}); hit {
		t.Fatalf("连板子闸关闭不应拦, got %q", why)
	}
}

// contains 小工具：子串判读。
func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
