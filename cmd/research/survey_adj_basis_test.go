// survey_adj_basis_test.go §ADJ-DYN-BASIS（2026-12-26）：strategy-survey 入口必须
// 从 DB 的 data_versions 刷新动态复权口径，产物里的 adj_basis_current 带 :dv=/:ev= 动态 tag。
// English: strategy-survey must refresh the dynamic adjustment basis from data_versions and
// emit the dynamic tag (:dv=/:ev=) in its artifact.
package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/research"
)

// TestSurveyAdjBasisCurrentDynamicTag 运行一次排摸：art.AdjBasisCurrent 等于当前解析口径
// 并携带本库 data_version 片段；缺 data_versions 的库 fail-closed（current 为空 + 错误原因）。
func TestSurveyAdjBasisCurrentDynamicTag(t *testing.T) {
	research.ResetAdjBasis()
	t.Cleanup(research.ResetAdjBasis)
	db, dbPath, codes, lastDate := buildSurveyFixtureDB(t)
	dataDir := buildSurveyLibrary(t)
	poolFile := filepath.Join(t.TempDir(), "codes.txt")
	pool := ""
	for _, c := range codes {
		pool += c + "\n"
	}
	if err := os.WriteFile(poolFile, []byte(pool), 0o644); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(t.TempDir(), "out")
	cmdStrategySurvey(db, dbPath, []string{
		"-start", "20240101", "-end", lastDate,
		"-h", "5", "-quantiles", "2", "-min-stocks", "2",
		"-codes", poolFile, "-applied", dataDir, "-out", outDir,
		"-min-spread", "0.5",
	})
	raw, err := os.ReadFile(filepath.Join(outDir, "strategy_survey.json"))
	if err != nil {
		t.Fatalf("读排摸产物失败: %v", err)
	}
	var art surveyArtifact
	if err := json.Unmarshal(raw, &art); err != nil {
		t.Fatalf("产物非合法 JSON: %v", err)
	}
	cur, ok := research.CurrentAdjBasis()
	if !ok {
		t.Fatal("排摸完成后当前口径应已解析")
	}
	if art.AdjBasisCurrent != cur.Tag || art.AdjBasisTag != cur.Tag {
		t.Fatalf("产物动态 tag 不符: current=%q tag=%q 期望=%q", art.AdjBasisCurrent, art.AdjBasisTag, cur.Tag)
	}
	if art.AdjBasisDataVersion != "dv-survey-001" {
		t.Fatalf("产物 data_version=%q 期望 dv-survey-001", art.AdjBasisDataVersion)
	}
	if !strings.Contains(art.AdjBasisCurrent, ":dv=dv-survey-001:ev=") {
		t.Fatalf("动态 tag 形态不符: %q", art.AdjBasisCurrent)
	}
	if art.BasisResolutionError != "" {
		t.Fatalf("正常库不应有口径解析错误: %q", art.BasisResolutionError)
	}
}
