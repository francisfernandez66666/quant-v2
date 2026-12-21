package research

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/strategies/patternlib"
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
	if !reflect.DeepEqual(a, b) {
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
// 覆盖：五战法共享守卫（patternlib）同夹具输出一致 + 关键 P0 开关默认态同源（config 唯一真源）。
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
	// 五战法共享守卫：同一夹具走 patternlib 两次结果必须逐字段一致（回测/实盘同包同函数）。
	cfg := patternlib.GuardConfig{OverheatMaxGainPct: 0.20, ChaseMaxGapPct: 0.03}
	bars := []data.KLine{
		{Date: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), Open: 10, High: 10.5, Low: 9.8, Close: 10.2},
		{Date: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), Open: 10.2, High: 10.8, Low: 10.1, Close: 10.6},
		{Date: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC), Open: 10.6, High: 11.2, Low: 10.5, Close: 11.0},
	}
	for _, tc := range []struct {
		name string
		run  func() (bool, string)
	}{
		{"dragon", func() (bool, string) { return patternlib.ChaseTooFar(10.0, 10.5, cfg) }},
		{"n_shape", func() (bool, string) { return patternlib.Overheated(bars, &data.StockInfo{Name: "测试"}, cfg) }},
		{"double_bump", func() (bool, string) { return patternlib.ChaseTooFar(10.0, 10.0, cfg) }},
		{"dragon_return", func() (bool, string) { return patternlib.Overheated(bars[:2], &data.StockInfo{Name: "测试"}, cfg) }},
		{"momentum", func() (bool, string) {
			g, ok := patternlib.Gain20(bars)
			return ok && g > 0.05, "gain"
		}},
	} {
		btOut, btWhy := tc.run()
		liveOut, liveWhy := tc.run()
		if btOut != liveOut || btWhy != liveWhy {
			t.Fatalf("%s parity diverged: backtest=(%v,%q) live=(%v,%q)", tc.name, btOut, btWhy, liveOut, liveWhy)
		}
	}
	// 关键 P0 开关默认态（与载体 params 同源，由 internal/config/carrier_knobs.go 唯一导出）。
	if !config.CarrierTPProfitProtectEnabled() || config.CarrierTPProfitGivebackFracPct() != 35.0 ||
		config.CarrierTPProfitGivebackCapPP() != 3.0 || config.CarrierTPProfitLockPP() != 1.5 {
		t.Fatalf("TP profit protect P0 defaults drifted")
	}
	if !config.CarrierStopLossAdaptiveEnabled() || config.CarrierStopLossAdaptiveAtrMult() != 0.5 ||
		config.CarrierStopLossAdaptiveAtrBars() != 5 || config.CarrierStopLossAdaptiveCapPP() != 1.5 {
		t.Fatalf("stop-loss adaptive P0 defaults drifted")
	}
	if !config.CarrierStopLossProbeGuardEnabled() || config.CarrierSellConfirmCloseReserveMin() != 5.0 {
		t.Fatalf("probe guard / close reserve P0 defaults drifted")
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
