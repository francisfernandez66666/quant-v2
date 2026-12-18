package store

import (
	"sort"
	"testing"
)

// 中文：历史占用组合只含 factor 且排除 rejected，pattern 行不计。
func TestLiveFactorCombosExcludesRejected(t *testing.T) {
	db, err := Open(t.TempDir() + "/c.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	insert := func(kind, status, factors string) {
		if _, err := db.SaveCandidate(&Candidate{
			Kind: kind, Status: status, Factors: factors, Reason: "t",
		}); err != nil {
			t.Fatalf("save %s/%s: %v", kind, status, err)
		}
	}
	insert("factor", CandProposed, `["A","B"]`)
	insert("factor", CandApproved, `["C","D"]`)
	insert("factor", CandApplied, `["E","F"]`)
	insert("factor", CandGrayscale, `["G","H"]`)
	insert("factor", CandRejected, `["X","Y"]`)
	insert("pattern", CandApplied, `["P","Q"]`)
	rows, err := db.LiveFactorCombos()
	if err != nil {
		t.Fatalf("LiveFactorCombos: %v", err)
	}
	got := append([]string(nil), rows...)
	sort.Strings(got)
	want := []string{`["A","B"]`, `["C","D"]`, `["E","F"]`, `["G","H"]`}
	if len(got) != 4 {
		t.Fatalf("want 4 live combos, got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
}
