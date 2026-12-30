// research_auto_switches_test.go §ADJ-OPS / §446：自动审批与自动开关两枚默认开开关的配置语义锁。
// 缺键 = 开（nil 指针走 feedOn）；显式 false = 关；JSON 往返不得把缺键合成 false 或丢显式 false。
package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestResearchAutoSwitchesDefaultOn 缺键/零值 = 开，显式 false = 关，显式 true = 开。
func TestResearchAutoSwitchesDefaultOn(t *testing.T) {
	var zero ResearchConfig
	if !zero.AutoAdjudicateOn() || !zero.AutoSwitchOn() {
		t.Fatalf("零值缺省必须为开：auto_adjudicate=%v auto_switch=%v",
			zero.AutoAdjudicateOn(), zero.AutoSwitchOn())
	}
	var wrapper struct {
		Rules Rules `json:"rules"`
	}
	if err := json.Unmarshal([]byte(`{"rules":{"research":{}}}`), &wrapper); err != nil {
		t.Fatalf("解析缺键配置失败: %v", err)
	}
	if !wrapper.Rules.Research.AutoAdjudicateOn() || !wrapper.Rules.Research.AutoSwitchOn() {
		t.Fatal("JSON 缺键时必须按缺省开生效")
	}
	if wrapper.Rules.Research.AutoAdjudicateEnabled != nil || wrapper.Rules.Research.AutoSwitchEnabled != nil {
		t.Fatal("缺键不应被合成为非 nil 指针")
	}
	if err := json.Unmarshal([]byte(`{"rules":{"research":{"auto_adjudicate_enabled":false,"auto_switch_enabled":false}}}`), &wrapper); err != nil {
		t.Fatalf("解析显式 false 配置失败: %v", err)
	}
	if wrapper.Rules.Research.AutoAdjudicateOn() || wrapper.Rules.Research.AutoSwitchOn() {
		t.Fatal("显式 false 必须关闭对应开关")
	}
	if err := json.Unmarshal([]byte(`{"rules":{"research":{"auto_adjudicate_enabled":true,"auto_switch_enabled":true}}}`), &wrapper); err != nil {
		t.Fatalf("解析显式 true 配置失败: %v", err)
	}
	if !wrapper.Rules.Research.AutoAdjudicateOn() || !wrapper.Rules.Research.AutoSwitchOn() {
		t.Fatal("显式 true 必须开启对应开关")
	}
}

// TestResearchAutoSwitchesLoadSaveRoundTrip 缺键不落盘、显式 false 往返保真（omitempty 只省 nil 指针）。
func TestResearchAutoSwitchesLoadSaveRoundTrip(t *testing.T) {
	dir := t.TempDir()
	// 缺键保存：不应把 nil 指针合成为 false 或写出键。
	absentPath := filepath.Join(dir, "absent.json")
	if err := os.WriteFile(absentPath, []byte(`{"rules":{"research":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ma := NewManager(absentPath)
	if !ma.Get().Research.AutoAdjudicateOn() || !ma.Get().Research.AutoSwitchOn() {
		t.Fatal("Load 缺键配置后默认必须为开")
	}
	if err := ma.Save(); err != nil {
		t.Fatalf("Save 缺键配置失败: %v", err)
	}
	raw, err := os.ReadFile(absentPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "auto_adjudicate_enabled") || strings.Contains(string(raw), "auto_switch_enabled") {
		t.Fatalf("缺键配置 Save 不应合成开关键: %s", raw)
	}
	// 重新加载后仍为缺省开。
	ma2 := NewManager(absentPath)
	if !ma2.Get().Research.AutoAdjudicateOn() || !ma2.Get().Research.AutoSwitchOn() {
		t.Fatal("缺键配置 Save/Load 往返后必须仍为默认开")
	}
	// 显式 false 往返保真：不能被 omitempty 丢掉（非 nil 指针必须保留）。
	offPath := filepath.Join(dir, "off.json")
	if err := os.WriteFile(offPath, []byte(`{"rules":{"research":{"auto_adjudicate_enabled":false,"auto_switch_enabled":false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mo := NewManager(offPath)
	if mo.Get().Research.AutoAdjudicateOn() || mo.Get().Research.AutoSwitchOn() {
		t.Fatal("Load 显式 false 后必须为关")
	}
	if err := mo.Save(); err != nil {
		t.Fatalf("Save 显式 false 失败: %v", err)
	}
	raw, err = os.ReadFile(offPath)
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Rules struct {
			Research map[string]any `json:"research"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("解析落盘 JSON 失败: %v", err)
	}
	if v, ok := saved.Rules.Research["auto_adjudicate_enabled"]; !ok || v != false {
		t.Fatalf("显式 auto_adjudicate_enabled=false 必须落盘保留: %s", raw)
	}
	if v, ok := saved.Rules.Research["auto_switch_enabled"]; !ok || v != false {
		t.Fatalf("显式 auto_switch_enabled=false 必须落盘保留: %s", raw)
	}
	mo2 := NewManager(offPath)
	if mo2.Get().Research.AutoAdjudicateOn() || mo2.Get().Research.AutoSwitchOn() {
		t.Fatal("显式 false Save/Load 往返后仍必须为关")
	}
	// 两开关互相独立：一个显式 false 不影响另一个缺省开。
	mixPath := filepath.Join(dir, "mix.json")
	if err := os.WriteFile(mixPath, []byte(`{"rules":{"research":{"auto_switch_enabled":false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mm := NewManager(mixPath)
	if !mm.Get().Research.AutoAdjudicateOn() {
		t.Fatal("auto_switch_enabled=false 不得关闭缺省的 auto_adjudicate_enabled")
	}
	if mm.Get().Research.AutoSwitchOn() {
		t.Fatal("显式 auto_switch_enabled=false 必须关闭自动开关")
	}
}
