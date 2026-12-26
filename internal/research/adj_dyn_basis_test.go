// adj_dyn_basis_test.go §ADJ-DYN-BASIS（2026-12-26）：动态复权口径 tag、解析 fail-closed、
// 动态 stale 判定与 Apply 前置口径校验的回归测试。
// English: dynamic adjustment-basis tag, fail-closed resolution, dynamic staleness and
// apply-time basis guards.
package research

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/store"
)

// TestAdjBasisTagStableAndChangesWithDataVersion tag 由静态基线 + data_version + events_hash
// 前 8 位拼成；同输入稳定，任一项变化必换 tag，非法输入 fail-closed。
func TestAdjBasisTagStableAndChangesWithDataVersion(t *testing.T) {
	b1, err := NewAdjBasis(AdjBaselineVersion, "dv-20261226-1", "ABCDEF0123456789")
	if err != nil {
		t.Fatalf("NewAdjBasis: %v", err)
	}
	want := AdjBaselineVersion + ":dv=dv-20261226-1:ev=abcdef01"
	if b1.Tag != want {
		t.Fatalf("Tag=%q 期望 %q", b1.Tag, want)
	}
	if b1.Marker != AdjMarkerPrefix+b1.Tag {
		t.Fatalf("Marker=%q", b1.Marker)
	}
	if b1.Legacy() {
		t.Fatal("新基线不应判 Legacy")
	}
	b1again, err := NewAdjBasis(AdjBaselineVersion, "dv-20261226-1", "abcdef0123456789")
	if err != nil {
		t.Fatalf("NewAdjBasis again: %v", err)
	}
	if b1again.Tag != b1.Tag {
		t.Fatalf("同输入 tag 不稳定: %q vs %q", b1again.Tag, b1.Tag)
	}
	b2, err := NewAdjBasis(AdjBaselineVersion, "dv-20261226-2", "abcdef0123456789")
	if err != nil {
		t.Fatalf("NewAdjBasis dv2: %v", err)
	}
	if b2.Tag == b1.Tag {
		t.Fatal("data_version 变化必须换 tag")
	}
	b3, err := NewAdjBasis(AdjBaselineVersion, "dv-20261226-1", "abcdef0299999999")
	if err != nil {
		t.Fatalf("NewAdjBasis ev2: %v", err)
	}
	if b3.Tag == b1.Tag {
		t.Fatal("events_hash 前 8 位变化必须换 tag")
	}
	// 非法输入一律 ErrAdjBasisUnavailable。
	for _, tc := range [][3]string{
		{"", "dv-1", "abcdef01"},
		{AdjBaselineVersion, "", "abcdef01"},
		{AdjBaselineVersion, "dv 1", "abcdef01"},
		{AdjBaselineVersion, "dv-1", ""},
		{AdjBaselineVersion, "dv-1", "short"},
		{AdjBaselineVersion, "dv-1", "bad hash!"},
	} {
		if _, err := NewAdjBasis(tc[0], tc[1], tc[2]); !errors.Is(err, ErrAdjBasisUnavailable) {
			t.Fatalf("NewAdjBasis(%q,%q,%q) 应报 ErrAdjBasisUnavailable, got %v", tc[0], tc[1], tc[2], err)
		}
	}
}

// TestResolveAdjBasisMissingVersionFailsClosed 无 data_versions / 缺 events_hash 时解析失败，
// 刷新后当前口径清空（fail-closed）；合法行写入后可解析到稳定 tag。
func TestResolveAdjBasisMissingVersionFailsClosed(t *testing.T) {
	ResetAdjBasis()
	t.Cleanup(ResetAdjBasis)
	db, err := store.Open(filepath.Join(t.TempDir(), "basis.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	if _, err := ResolveAdjBasis(db); !errors.Is(err, ErrAdjBasisUnavailable) {
		t.Fatalf("空库应报 ErrAdjBasisUnavailable, got %v", err)
	}
	if err := RefreshAdjBasis(db); !errors.Is(err, ErrAdjBasisUnavailable) {
		t.Fatalf("Refresh 空库应失败, got %v", err)
	}
	if _, ok := CurrentAdjBasis(); ok {
		t.Fatal("Refresh 失败后当前口径必须为空")
	}
	// events_hash 缺失亦 fail-closed。
	if err := db.UpsertDataVersion(store.DataVersion{
		Scope: "ths_adj_factor", Version: "dv-r0", BuiltAt: "2026-12-26 00:00:00",
	}); err != nil {
		t.Fatalf("upsert dv-r0: %v", err)
	}
	if _, err := ResolveAdjBasis(db); !errors.Is(err, ErrAdjBasisUnavailable) {
		t.Fatalf("缺 events_hash 应报 ErrAdjBasisUnavailable, got %v", err)
	}
	// 合法版本。
	if err := db.UpsertDataVersion(store.DataVersion{
		Scope: "ths_adj_factor", Version: "dv-r1", BuiltAt: "2026-12-26 00:00:00",
		EventsHash: "abcdef0123456789",
	}); err != nil {
		t.Fatalf("upsert dv-r1: %v", err)
	}
	if err := RefreshAdjBasis(db); err != nil {
		t.Fatalf("RefreshAdjBasis: %v", err)
	}
	cur, ok := CurrentAdjBasis()
	if !ok || cur.DataVersion != "dv-r1" || !strings.Contains(cur.Tag, ":dv=dv-r1:ev=abcdef01") {
		t.Fatalf("当前口径不符: %+v ok=%v", cur, ok)
	}
}

// TestIsAdjBasisStaleDynamicTag 动态 stale：未配置一律 stale；同 tag 新鲜；
// 旧 dv / 旧 ev / 纯基线 / 空戳一律 stale。
func TestIsAdjBasisStaleDynamicTag(t *testing.T) {
	ResetAdjBasis()
	t.Cleanup(ResetAdjBasis)
	if !IsAdjBasisStaleTag("") || !IsAdjBasisStaleTag(AdjBaselineVersion) {
		t.Fatal("未配置当前口径时任何戳都必须判 stale")
	}
	b, err := NewAdjBasis(AdjBaselineVersion, "dv-cur", "0123456789abcdef")
	if err != nil {
		t.Fatalf("NewAdjBasis: %v", err)
	}
	ConfigureAdjBasis(b)
	if IsAdjBasisStaleTag(b.Tag) {
		t.Fatal("当前 tag 应判新鲜")
	}
	if !IsAdjBasisStaleTag("") {
		t.Fatal("空戳应判 stale")
	}
	if !IsAdjBasisStaleTag(AdjBaselineVersion) {
		t.Fatal("纯基线无 dv/ev 应判 stale")
	}
	if !IsAdjBasisStaleTag(AdjBaselineVersion + ":dv=dv-old:ev=01234567") {
		t.Fatal("旧 data_version 应判 stale")
	}
	if !IsAdjBasisStaleTag(AdjBaselineVersion + ":dv=dv-cur:ev=ffffffff") {
		t.Fatal("旧 events_hash 应判 stale")
	}
	if !IsAdjBasisStale(AdjBaselineVersion + ":dv=dv-old:ev=01234567") {
		t.Fatal("IsAdjBasisStale 别名应与 IsAdjBasisStaleTag 同源")
	}
}

// TestApplyRulesRequireCurrentAdjBasis 无当前口径时 ApplyFactorRule/ApplyPatternRule 必须
// fail-closed 且不落文件；配置后盖章当前 tag；动态口径切换后旧条目立即 stale。
func TestApplyRulesRequireCurrentAdjBasis(t *testing.T) {
	resetStaleAdjPolicy(t)
	ResetAdjBasis()
	t.Cleanup(ResetAdjBasis)
	dir := t.TempDir()
	fc := &store.Candidate{ID: 71, Kind: "factor", Factors: `["Mom20"]`,
		Weights: `{"weights":{"Mom20":1},"directions":{"Mom20":1},"buy_threshold":70}`, Horizon: 5, IR: 0.4}
	pc := &store.Candidate{ID: 72, Kind: "pattern",
		Factors: `[{"factor":"Drawdown20","min":0.1,"max":0.3}]`, Weights: "{}", Metric: 0.02}

	if err := ApplyFactorRule(dir, fc); !errors.Is(err, ErrAdjBasisUnavailable) {
		t.Fatalf("无口径 ApplyFactorRule 应报 ErrAdjBasisUnavailable, got %v", err)
	}
	if err := ApplyPatternRule(dir, pc); !errors.Is(err, ErrAdjBasisUnavailable) {
		t.Fatalf("无口径 ApplyPatternRule 应报 ErrAdjBasisUnavailable, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "applied_factors.json")); !os.IsNotExist(err) {
		t.Fatalf("失败调用不应落盘 applied_factors.json: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "applied_patterns.json")); !os.IsNotExist(err) {
		t.Fatalf("失败调用不应落盘 applied_patterns.json: %v", err)
	}

	b1, err := NewAdjBasis(AdjBaselineVersion, "dv-b1", "1111111111111111")
	if err != nil {
		t.Fatalf("b1: %v", err)
	}
	ConfigureAdjBasis(b1)
	if err := ApplyFactorRule(dir, fc); err != nil {
		t.Fatalf("ApplyFactorRule: %v", err)
	}
	if err := ApplyPatternRule(dir, pc); err != nil {
		t.Fatalf("ApplyPatternRule: %v", err)
	}
	entries, err := ListAppliedFactorRules(dir)
	if err != nil || len(entries) != 1 || entries[0].AdjBasis != b1.Tag || entries[0].StaleAdjBasis {
		t.Fatalf("因子条目口径/新鲜度不符: %+v err=%v", entries, err)
	}
	pentries, err := ListAppliedPatternRules(dir)
	if err != nil || len(pentries) != 1 || pentries[0].AdjBasis != b1.Tag || pentries[0].StaleAdjBasis {
		t.Fatalf("形态条目口径/新鲜度不符: %+v err=%v", pentries, err)
	}
	// 数据版本变化 → 旧戳立即 stale。
	b2, err := NewAdjBasis(AdjBaselineVersion, "dv-b2", "2222222222222222")
	if err != nil {
		t.Fatalf("b2: %v", err)
	}
	ConfigureAdjBasis(b2)
	entries2, err := ListAppliedFactorRules(dir)
	if err != nil || len(entries2) != 1 || !entries2[0].StaleAdjBasis {
		t.Fatalf("切换口径后旧因子条目应 stale: %+v err=%v", entries2, err)
	}
	pentries2, err := ListAppliedPatternRules(dir)
	if err != nil || len(pentries2) != 1 || !pentries2[0].StaleAdjBasis {
		t.Fatalf("切换口径后旧形态条目应 stale: %+v err=%v", pentries2, err)
	}
}
