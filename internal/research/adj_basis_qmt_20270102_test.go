// adj_basis_qmt_20270102_test.go — §514 盒端主源下 ResolveAdjBasis 与清单口径切换。
package research

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/store"
)

// resetQmtKlineRouting 用例结束复位 K 线源路由/角色/就绪缓存。
func resetQmtKlineRouting(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		store.ConfigureKlineSource("", nil, true, "all")
		store.ConfigureKlineRole("research")
		store.InvalidateKlineReadiness()
	})
}

// TestResolveAdjBasisQmtBoxActive box 激活时取 qmt_adj_factor 版本；未激活回退 ths（缺失 fail-closed）。
func TestResolveAdjBasisQmtBoxActive(t *testing.T) {
	resetQmtKlineRouting(t)
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	evHash := strings.Repeat("a1", 32)
	if err := db.UpsertDataVersion(store.DataVersion{
		Scope: "qmt_adj_factor", Version: "qmt-exp1-12345678", BuiltAt: "2027-01-02 12:00:00",
		EventsHash: evHash, LastDate: "20261231",
	}); err != nil {
		t.Fatalf("seed qmt version: %v", err)
	}
	store.ConfigureKlineSource("box", nil, false, "all")
	store.ConfigureKlineRole("research")
	store.InvalidateKlineReadiness()
	b, err := ResolveAdjBasis(db)
	if err != nil {
		t.Fatalf("ResolveAdjBasis(qmt): %v", err)
	}
	if b.DataVersion != "qmt-exp1-12345678" || !strings.HasPrefix(b.Tag, "hfq-forward-fill-2:dv=qmt-exp1-12345678:ev=") {
		t.Fatalf("口径应取 qmt 版本: %+v", b)
	}
	// 关闭盒源：回退 ths_adj_factor；缺失 → fail-closed。
	// 先写 qmt 版本但不写 ths 版本，验证回退路径确实报 ErrAdjBasisUnavailable
	store.ConfigureKlineSource("", nil, true, "all")
	store.InvalidateKlineReadiness()
	if _, err := ResolveAdjBasis(db); !errors.Is(err, ErrAdjBasisUnavailable) {
		t.Fatalf("无 ths 版本应 ErrAdjBasisUnavailable: %v", err)
	}
	if err := db.UpsertDataVersion(store.DataVersion{
		Scope: "ths_adj_factor", Version: "adj-20261231-00000000", BuiltAt: "2027-01-02 12:00:00",
		EventsHash: strings.Repeat("b2", 32),
	}); err != nil {
		t.Fatalf("seed ths version: %v", err)
	}
	b2, err := ResolveAdjBasis(db)
	if err != nil || b2.DataVersion != "adj-20261231-00000000" {
		t.Fatalf("关闭盒源应回退 ths 版本: %+v err=%v", b2, err)
	}
}

// TestManifestKlineSourceVersion §514 清单按源写 KlineSource/KlineDataVersion 与缺版本告警。
func TestManifestKlineSourceVersion(t *testing.T) {
	basis, err := NewAdjBasis(AdjBaselineVersion, "qmt-exp1-12345678", strings.Repeat("a1", 32))
	if err != nil {
		t.Fatalf("basis: %v", err)
	}
	m, err := BuildResearchRunManifest(ManifestInput{
		RunID: "r1", CodeCommit: "c1", Config: map[string]any{"a": 1}, Dataset: map[string]any{"b": 2},
		FactorSet: map[string]any{"f": 1}, AdjBasis: basis, AdjAuditRunID: "qmt-run-1",
		DataVersions: map[string]string{"qmt_daily": "qmt-exp1-12345678", "ths_daily": "ths-1"},
		KlineSource:  "box",
	})
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	if m.KlineSource != "box" || m.KlineDataVersion != "qmt-exp1-12345678" {
		t.Fatalf("box 源清单应取 qmt_daily 版本: %+v", m)
	}
	for _, w := range m.ManifestWarnings {
		if w == "ths_daily_version_missing" || w == "qmt_daily_version_missing" {
			t.Fatalf("不应有缺版本告警: %v", m.ManifestWarnings)
		}
	}
	// box 缺 qmt_daily 版本 → qmt_daily_version_missing（不再误报 ths）。
	// 清单告警按 kline_source 选键名：box 只认 qmt_daily，缺键必须报 qmt 专属告警
	m2, err := BuildResearchRunManifest(ManifestInput{
		RunID: "r2", CodeCommit: "c1", Config: 1, Dataset: 2, FactorSet: 3,
		AdjBasis: basis, AdjAuditRunID: "x", DataVersions: map[string]string{"ths_daily": "ths-1"},
		KlineSource: "box",
	})
	if err != nil {
		t.Fatalf("manifest2: %v", err)
	}
	found := false
	for _, w := range m2.ManifestWarnings {
		if w == "qmt_daily_version_missing" {
			found = true
		}
		if w == "ths_daily_version_missing" {
			t.Fatalf("box 源不得报 ths_daily_version_missing: %v", m2.ManifestWarnings)
		}
	}
	if !found {
		t.Fatalf("box 源缺版本应告警 qmt_daily_version_missing: %v", m2.ManifestWarnings)
	}
	// ths 源保持旧告警语义。
	// 未指定 kline_source 时按 ths 路径取 ths_daily 版本并报旧告警名
	m3, err := BuildResearchRunManifest(ManifestInput{
		RunID: "r3", CodeCommit: "c1", Config: 1, Dataset: 2, FactorSet: 3,
		AdjBasis: basis, AdjAuditRunID: "x", DataVersions: map[string]string{},
	})
	if err != nil {
		t.Fatalf("manifest3: %v", err)
	}
	okThs := false
	for _, w := range m3.ManifestWarnings {
		if w == "ths_daily_version_missing" {
			okThs = true
		}
	}
	if !okThs {
		t.Fatalf("ths 源缺版本应告警 ths_daily_version_missing: %v", m3.ManifestWarnings)
	}
}
