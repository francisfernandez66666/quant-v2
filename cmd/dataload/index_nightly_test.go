package main

import "testing"

// 中文：四只指数末行日全部到达目标日才算覆盖（缺一/落后/空均 false）。
func TestIndexCoverageReached(t *testing.T) {
	target := "20261218"
	cov := map[string][2]any{}
	for _, c := range indexGapCodes {
		cov[c] = [2]any{c, target}
	}
	if !indexCoverageReached(cov, target) {
		t.Fatal("all reached must be true")
	}
	delete(cov, indexGapCodes[0])
	if indexCoverageReached(cov, target) {
		t.Fatal("missing one must be false")
	}
	cov[indexGapCodes[0]] = [2]any{indexGapCodes[0], "20261217"}
	if indexCoverageReached(cov, target) {
		t.Fatal("earlier last date must be false")
	}
	if indexCoverageReached(map[string][2]any{}, target) || indexCoverageReached(cov, "") {
		t.Fatal("empty map/target must be false")
	}
}
