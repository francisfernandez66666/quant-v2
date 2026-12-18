package research

import (
	"testing"
)

func seedLiveOpts() DiscoverOpts {
	return DiscoverOpts{
		Factors:    []string{"Mom20", "STO20", "Brk20", "RSI14", "AtrRatio14"},
		Horizon:    5,
		MinStocks:  3,
		MaxFactors: 4,
		SplitPct:   0.7,
		MinIR:      0.1,
		MinDays:    5,
	}
}

// 中文：历史占用/近似重复逃逸行为断言。
func TestHistoryWouldDropNear(t *testing.T) {
	live := [][]string{{"A", "B", "C", "D", "E"}}
	if !historyWouldDropNear([]string{"A", "B", "C", "D"}, live, 0.8, false) {
		t.Fatal("4/5 = 0.8 must drop near history")
	}
	if historyWouldDropNear([]string{"A", "B", "C", "D"}, live, 0.9, false) {
		t.Fatal("0.8 < 0.9 must not drop")
	}
	if historyWouldDropNear([]string{"A", "B", "C", "D"}, live, 0.8, true) {
		t.Fatal("crossBatchExact=true must never drop near")
	}
	if historyWouldDropNear([]string{"A", "B", "C", "D"}, live, 0, false) {
		t.Fatal("threshold 0 disables")
	}
	if historyWouldDropNear(nil, live, 0.8, false) || historyWouldDropNear([]string{"A"}, nil, 0.8, false) {
		t.Fatal("empty combo/live must be false")
	}
}

// 中文：历史占用/近似重复逃逸行为断言。
func TestLiveComboExcludedFromSearch(t *testing.T) {
	db := seedWindowDB(t)
	codes, _ := db.StockCodes()
	opts := seedLiveOpts()
	base := DiscoverFactorsWindowedN(db, codes, "20230101", datesEnd(db), opts, 1)
	if len(base) == 0 || len(base[0].Factors) == 0 {
		t.Fatalf("baseline must produce a combo: %+v", base)
	}
	R0 := append([]string(nil), base[0].Factors...)
	opts.LiveCombos = [][]string{R0}
	got := DiscoverFactorsWindowedN(db, codes, "20230101", datesEnd(db), opts, 1)
	if len(got) == 0 {
		t.Fatalf("must still return container result")
	}
	if len(got[0].Factors) > 0 && sameSet(got[0].Factors, R0) {
		t.Fatalf("live combo must not be selected again: %v", got[0].Factors)
	}
}

// 中文：历史占用/近似重复逃逸行为断言。
func TestNoLiveCombosByteIdentical(t *testing.T) {
	db := seedWindowDB(t)
	codes, _ := db.StockCodes()
	opts := seedLiveOpts()
	opts.DedupJaccard = 0.8
	a := DiscoverFactorsWindowedN(db, codes, "20230101", datesEnd(db), opts, 1)
	opts2 := opts
	opts2.LiveCombos = nil
	b := DiscoverFactorsWindowedN(db, codes, "20230101", datesEnd(db), opts2, 1)
	if len(a) != len(b) || len(a[0].Factors) != len(b[0].Factors) {
		t.Fatalf("empty LiveCombos changed result: %v vs %v", a, b)
	}
	for i := range a[0].Factors {
		if a[0].Factors[i] != b[0].Factors[i] {
			t.Fatalf("empty LiveCombos changed order: %v vs %v", a[0].Factors, b[0].Factors)
		}
	}
}

func TestNearLiveEscapeCapHonest(t *testing.T) {
	db := seedWindowDB(t)
	codes, _ := db.StockCodes()
	opts := seedLiveOpts()
	base := DiscoverFactorsWindowedN(db, codes, "20230101", datesEnd(db), opts, 1)
	R0 := base[0].Factors
	// live = R0 + 一个不在 R0 的因子 → Jaccard = L/(L+1)；
	// 用 threshold = L/(L+1) 保证"该组合在 legacy 口径下会被近似去重丢弃"。
	extra := "AtrRatio14"
	for _, f := range R0 {
		if f == extra {
			extra = "VS20"
		}
	}
	live := append(append([]string(nil), R0...), extra)
	j := float64(len(R0)) / float64(len(R0)+1)
	opts.LiveCombos = [][]string{live}
	opts.DedupJaccard = j
	// MaxFactors = len(R0)：已触顶无法外扩 → 诚实标 NearLive=true，不越界加因子
	opts.MaxFactors = len(R0)
	res := DiscoverFactorsWindowedN(db, codes, "20230101", datesEnd(db), opts, 1)
	if len(res) == 0 || !res[0].NearLive {
		t.Fatalf("capped result must report NearLive=true: %+v", res)
	}
	if len(res[0].Factors) > len(R0) {
		t.Fatalf("must not exceed MaxFactors: %v", res[0].Factors)
	}
	// exact 口径不拦近似重复 → near_live 恒 false
	opts.DedupCrossBatchExact = true
	res2 := DiscoverFactorsWindowedN(db, codes, "20230101", datesEnd(db), opts, 1)
	if len(res2) > 0 && res2[0].NearLive {
		t.Fatalf("crossBatchExact must report NearLive=false")
	}
}

// 中文：历史占用/近似重复逃逸行为断言。
func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	m := map[string]bool{}
	for _, x := range a {
		m[x] = true
	}
	for _, x := range b {
		if !m[x] {
			return false
		}
	}
	return true
}
