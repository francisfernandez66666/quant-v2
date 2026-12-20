package research

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func manifestFixture() ManifestInput {
	return ManifestInput{
		RunID:      "run-20261220-001",
		CreatedAt:  time.Date(2026, 12, 20, 1, 2, 3, 0, time.UTC),
		CodeCommit: "deadbeef",
		Config:     map[string]any{"tp_profit_protect_enabled": true, "max_positions": 5},
		Dataset:    map[string]any{"range": "20250101-20261219", "batch": "b1"},
		FactorSet:  map[string]any{"factors": []string{"mom20", "vol20"}},
		Seed:       42,
	}
}

// §EVAL02：同输入同哈希（确定性），改输入必变。
func TestResearchRunManifestStable(t *testing.T) {
	in := manifestFixture()
	a, err := BuildResearchRunManifest(in)
	if err != nil {
		t.Fatal(err)
	}
	b, err := BuildResearchRunManifest(in)
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatalf("manifest not deterministic:\n%+v\n%+v", a, b)
	}
	if a.ConfigHash == "" || a.DatasetHash == "" || !strings.HasPrefix(a.FactorVersion, panelAssemblyTag+":") {
		t.Fatalf("manifest missing hashes/tag: %+v", a)
	}
	in.Config = map[string]any{"tp_profit_protect_enabled": false, "max_positions": 5}
	c, err := BuildResearchRunManifest(in)
	if err != nil {
		t.Fatal(err)
	}
	if c.ConfigHash == a.ConfigHash {
		t.Fatal("config change did not change config_hash")
	}
}

// §EVAL02：回测与实盘同输入必须得到同一数据/配置/因子口径位（同路径约束）。
func TestBacktestLiveSignalParity(t *testing.T) {
	in := manifestFixture()
	bt := in
	bt.CodePath = "backtest"
	live := in
	live.CodePath = "live"
	a, err := BuildResearchRunManifest(bt)
	if err != nil {
		t.Fatal(err)
	}
	b, err := BuildResearchRunManifest(live)
	if err != nil {
		t.Fatal(err)
	}
	if a.ConfigHash != b.ConfigHash || a.DatasetHash != b.DatasetHash || a.FactorVersion != b.FactorVersion {
		t.Fatalf("backtest/live input identity diverged:\n%+v\n%+v", a, b)
	}
	if a.CodePath == b.CodePath {
		t.Fatal("code_path should identify the calling path")
	}
}

// §EVAL02：清单只保留哈希，不泄露输入中的敏感字面量。
func TestManifestHasNoSecret(t *testing.T) {
	in := manifestFixture()
	in.Config = map[string]any{"password": "should-not-appear", "token": "secret-value"}
	m, err := BuildResearchRunManifest(in)
	if err != nil {
		t.Fatal(err)
	}
	blob, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"should-not-appear", "secret-value"} {
		if strings.Contains(string(blob), bad) {
			t.Fatalf("manifest leaked %q: %s", bad, blob)
		}
	}
}
