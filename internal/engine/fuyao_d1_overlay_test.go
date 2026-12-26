// fuyao_d1_overlay_test.go — §FUYAO-LLM-WIRING 阶段 2 D1 融合行为测试。
//
// 覆盖：关态逐字节等价、正交取严不叠加、src=llm 来源过滤、日级 PIT、PureCode 归一、
// RetryPending 保护与 ModelVersion 留痕。
package engine

import (
	"path/filepath"
	"reflect"
	"testing"

	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/store"
)

func fuyaoTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func fuyaoStrPtr(s string) *string { return &s }

// TestFuyaoD1OverlayOffByteEquivalent 验证默认关态零读库、零改分，d1Scores 逐字节不变。
func TestFuyaoD1OverlayOffByteEquivalent(t *testing.T) {
	db := fuyaoTestDB(t)
	day := "20261226"
	if _, err := db.UpsertThsStockNewsRisk([]store.ThsStockNewsRiskRow{
		{Day: day, TsCode: "600519.SH", AbsScore: 0.9, Src: "llm", ModelVersion: fuyaoStrPtr("m"), FetchedDay: day},
	}); err != nil {
		t.Fatalf("upsert risk: %v", err)
	}
	// 默认 Rules 的 FuyaoD1Config 全零（关态）。
	cm := config.NewManagerWithRules(&config.Rules{})
	e := &Engine{cfgMgr: cm, d1Store: db, userID: "u_test"}
	if cfg := e.fuyaoD1Config(); cfg != nil {
		t.Fatalf("默认关态 fuyaoD1Config 应为 nil，实得 %+v", cfg)
	}
	before := map[string]combat_agent.D1Score{
		"600519": {Code: "600519", Score: -24, Reason: "既有D1理由", Level: "individual"},
	}
	after := map[string]combat_agent.D1Score{
		"600519": {Code: "600519", Score: -24, Reason: "既有D1理由", Level: "individual"},
	}
	if n := e.fuyaoD1Overlay(day, after, &config.FuyaoD1Config{}); n != 0 {
		t.Fatalf("关态 overlay 应返回 0，实得 %d", n)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("关态 d1Scores 被改写: before=%+v after=%+v", before, after)
	}
	// 关态 + nil d1Store 也不 panic。
	if n := e.fuyaoD1Overlay(day, after, nil); n != 0 {
		t.Fatalf("nil cfg overlay 应返回 0，实得 %d", n)
	}
}

// TestFuyaoD1OverlayOrthogonalityPITAndPureCode 验证开态只取更严不叠加，
// src=rule/超龄/未来/PureCode 归一/RetryPending/ModelVersion 留痕全部符合口径。
func TestFuyaoD1OverlayOrthogonalityPITAndPureCode(t *testing.T) {
	db := fuyaoTestDB(t)
	day := "20261226"
	rows := []store.ThsStockNewsRiskRow{
		// 更重的 LLM 负分：-ceil(40*0.8)=-32 比既有 -24 更严 → 下压。
		{Day: day, TsCode: "600519.SH", AbsScore: 0.8, Src: "llm", ModelVersion: fuyaoStrPtr("model-x"), FetchedDay: day},
		// 既有更严：-40 <= -ceil(40*0.9)=-36 → 保持 -40（正交不叠加）。
		{Day: day, TsCode: "000001.SZ", AbsScore: 0.9, Src: "llm", ModelVersion: fuyaoStrPtr("model-x"), FetchedDay: day},
		// 前 1 日抓取，在 maxAgeDays=1 内 → 生效；-ceil(40*0.75)=-30。
		{Day: day, TsCode: "300750.SZ", AbsScore: 0.75, Src: "llm", ModelVersion: fuyaoStrPtr("model-y"), FetchedDay: "20261225"},
		// 前 2 日抓取超龄 → 弃权。
		{Day: day, TsCode: "600000.SH", AbsScore: 0.9, Src: "llm", ModelVersion: fuyaoStrPtr("model-x"), FetchedDay: "20261224"},
		// 未来 fetched_day → 弃权（PIT fail-closed）。
		{Day: day, TsCode: "601166.SH", AbsScore: 0.9, Src: "llm", ModelVersion: fuyaoStrPtr("model-x"), FetchedDay: "20261227"},
		// src=rule 不参与 D1 融合（即使分数 1.0）。
		{Day: day, TsCode: "600030.SH", AbsScore: 1.0, Src: "rule", FetchedDay: day},
		// 低于阈值 → SQL 层被过滤。
		{Day: day, TsCode: "000333.SZ", AbsScore: 0.69, Src: "llm", ModelVersion: fuyaoStrPtr("model-x"), FetchedDay: day},
		// ModelVersion 为 nil → reason 使用 unknown 占位，仍可下压。
		{Day: day, TsCode: "600036.SH", AbsScore: 0.7, Src: "llm", FetchedDay: day},
		// 评分字典无此代码 → 跳过。
		{Day: day, TsCode: "601398.SH", AbsScore: 1.0, Src: "llm", ModelVersion: fuyaoStrPtr("model-x"), FetchedDay: day},
	}
	if _, err := db.UpsertThsStockNewsRisk(rows); err != nil {
		t.Fatalf("upsert risk: %v", err)
	}
	scores := map[string]combat_agent.D1Score{
		"600519": {Code: "600519", Score: -24, Reason: "旧理由"},
		"000001": {Code: "000001", Score: -40, Reason: "旧理由"},
		"300750": {Code: "300750", Score: 5, Reason: "旧理由"},
		"600000": {Code: "600000", Score: -10, Reason: "旧理由"},
		"601166": {Code: "601166", Score: -10, Reason: "旧理由"},
		"600030": {Code: "600030", Score: -10, Reason: "旧理由"},
		"000333": {Code: "000333", Score: -10, Reason: "旧理由"},
		"600036": {Code: "600036", Score: -10, Reason: "旧理由"},
		"000002": {Code: "000002", Score: 0, Reason: "pending占位", RetryPending: true},
	}
	origPending := scores["000002"]
	// RetryPending 票即使有风险行也不得改写：补一条同代码风险行测试保护。
	if _, err := db.UpsertThsStockNewsRisk([]store.ThsStockNewsRiskRow{
		{Day: day, TsCode: "000002.SZ", AbsScore: 1.0, Src: "llm", ModelVersion: fuyaoStrPtr("model-x"), FetchedDay: day},
	}); err != nil {
		t.Fatalf("upsert pending risk: %v", err)
	}
	cm := config.NewManagerWithRules(&config.Rules{FuyaoD1Config: config.FuyaoD1Config{
		Enabled: true, MinAbsScore: 0.7, Scale: 40, MaxAgeDays: 1,
	}})
	e := &Engine{cfgMgr: cm, d1Store: db, userID: "u_test"}
	cfg := e.fuyaoD1Config()
	if cfg == nil {
		t.Fatal("开态 fuyaoD1Config 不应为 nil")
	}
	n := e.fuyaoD1Overlay(day, scores, cfg)
	// 生效：600519 / 300750 / 600036 = 3 条。
	if n != 3 {
		t.Fatalf("applied 应为 3，实得 %d scores=%+v", n, scores)
	}
	if got := scores["600519"]; got.Score != -32 || got.Reason != "fuyao:model-x 旧理由" {
		t.Fatalf("600519 应下压到 -32 并带 model 留痕: %+v", got)
	}
	if got := scores["000001"]; got.Score != -40 || got.Reason != "旧理由" {
		t.Fatalf("000001 既有更严应保持不变(防双计): %+v", got)
	}
	if got := scores["300750"]; got.Score != -30 || got.Reason != "fuyao:model-y 旧理由" {
		t.Fatalf("300750 前1日应生效到 -30: %+v", got)
	}
	if got := scores["600000"]; got.Score != -10 {
		t.Fatalf("600000 超龄应弃权: %+v", got)
	}
	if got := scores["601166"]; got.Score != -10 {
		t.Fatalf("601166 未来戳应弃权: %+v", got)
	}
	if got := scores["600030"]; got.Score != -10 {
		t.Fatalf("600030 src=rule 不应并入: %+v", got)
	}
	if got := scores["000333"]; got.Score != -10 {
		t.Fatalf("000333 低于阈值不应并入: %+v", got)
	}
	if got := scores["600036"]; got.Score != -28 || got.Reason != "fuyao:unknown 旧理由" {
		t.Fatalf("600036 nil model_version 应写 unknown 且下压到 -28: %+v", got)
	}
	if got := scores["000002"]; !reflect.DeepEqual(got, origPending) {
		t.Fatalf("pending 票不得改写: got=%+v want=%+v", got, origPending)
	}
}

// TestFuyaoD1OverlayFreshAge 验证日级 PIT 边界（同日/前1日/跨日/超龄/畸形）。
func TestFuyaoD1OverlayFreshAge(t *testing.T) {
	if !fuyaoD1Fresh("20261226", "20261226", 0) {
		t.Fatal("同日且 maxAge=0 应允许")
	}
	if fuyaoD1Fresh("20261225", "20261226", 0) {
		t.Fatal("前1日且 maxAge=0 应拒绝")
	}
	if !fuyaoD1Fresh("20261225", "20261226", 1) {
		t.Fatal("前1日且 maxAge=1 应允许")
	}
	if fuyaoD1Fresh("20261224", "20261226", 1) {
		t.Fatal("前2日且 maxAge=1 应拒绝")
	}
	if fuyaoD1Fresh("20261227", "20261226", 5) {
		t.Fatal("未来戳应拒绝")
	}
	if fuyaoD1Fresh("bad", "20261226", 5) || fuyaoD1Fresh("20261226", "2026-12-26", -1) {
		t.Fatal("畸形日期或负年龄应拒绝")
	}
}
