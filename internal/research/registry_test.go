package research

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// §EVAL02：注册表追加/过滤/坏行容错/候选 manifest 读写。
func TestRunRegistryAppendQuery(t *testing.T) {
	dir := t.TempDir()
	m1, err := BuildResearchRunManifest(manifestFixture())
	if err != nil {
		t.Fatal(err)
	}
	m2 := m1
	m2.RunID = "run-2"
	m2.ConfigHash = strings.Repeat("a", 64)
	if err := AppendRunRegistry(dir, m1); err != nil {
		t.Fatal(err)
	}
	if err := AppendRunRegistry(dir, m2); err != nil {
		t.Fatal(err)
	}
	// 追加一行坏 JSON，查询必须跳过而不是整体失败。
	f, err := os.OpenFile(filepath.Join(dir, RunRegistryFile), os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("{broken json\n")
	_ = f.Close()
	all, err := QueryRunRegistry(dir, RunRegistryFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("want 2 manifests, got %d: %+v", len(all), all)
	}
	got, err := QueryRunRegistry(dir, RunRegistryFilter{CodeCommit: m1.CodeCommit, DatasetHash: m1.DatasetHash})
	if err != nil || len(got) != 2 {
		t.Fatalf("filter mismatch: n=%d err=%v", len(got), err)
	}
	one, err := QueryRunRegistry(dir, RunRegistryFilter{RunID: "run-2"})
	if err != nil || len(one) != 1 || one[0].ConfigHash != m2.ConfigHash {
		t.Fatalf("run filter mismatch: %+v err=%v", one, err)
	}
	if err := AppendRunRegistry(dir, ResearchRunManifest{}); err == nil {
		t.Fatal("empty run_id must be rejected")
	}
	empty, err := QueryRunRegistry(t.TempDir(), RunRegistryFilter{})
	if err != nil || len(empty) != 0 {
		t.Fatalf("missing registry must return empty: %v %v", empty, err)
	}
}

// TestCandidateManifestRoundTrip 验证候选清单写入后可原样读回，缺失项返回 nil。
func TestCandidateManifestRoundTrip(t *testing.T) {
	dir := t.TempDir()
	m, err := BuildResearchRunManifest(manifestFixture())
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteCandidateManifest(dir, 42, m); err != nil {
		t.Fatal(err)
	}
	got, err := ReadCandidateManifest(dir, 42)
	if err != nil || got == nil || got.RunID != m.RunID || got.DatasetHash != m.DatasetHash {
		t.Fatalf("roundtrip mismatch: %+v err=%v", got, err)
	}
	missing, err := ReadCandidateManifest(dir, 99)
	if err != nil || missing != nil {
		t.Fatalf("missing candidate manifest should be nil,nil: %+v err=%v", missing, err)
	}
}

// §EVAL02 PIT：as_of 与 sources 进入清单且摘要包含关键字段。
func TestManifestPITAndSummary(t *testing.T) {
	in := manifestFixture()
	in.AsOf = "20261219"
	in.Sources = []string{"kline", "sector_map"}
	m, err := BuildResearchRunManifest(in)
	if err != nil {
		t.Fatal(err)
	}
	if m.AsOf != "20261219" || len(m.Sources) != 2 {
		t.Fatalf("PIT metadata missing: %+v", m)
	}
	sum := m.Summary()
	for _, tok := range []string{"run=", "config=", "dataset=", "factor=", "as_of="} {
		if !strings.Contains(sum, tok) {
			t.Fatalf("summary missing %q: %s", tok, sum)
		}
	}
}
