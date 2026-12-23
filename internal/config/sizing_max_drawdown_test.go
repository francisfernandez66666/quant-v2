package config

import (
	"encoding/json"
	"testing"
)

// TestMaxDrawdownPctTriState 三态：缺键 nil→0.10；显式 0→0；负值原样；WithDefaults 仅补 nil；JSON 往返保留 0。
func TestMaxDrawdownPctTriState(t *testing.T) {
	var zero SizingConfig
	if got := zero.MaxDrawdownPctOf(); got != 0.10 {
		t.Fatalf("nil 缺键应返回 0.10，got %v", got)
	}
	if got := DefaultSizingConfig().MaxDrawdownPctOf(); got != 0.10 {
		t.Fatalf("出厂默认应为 0.10，got %v", got)
	}
	z := 0.0
	withZero := SizingConfig{MaxDrawdownPct: &z}
	if got := withZero.MaxDrawdownPctOf(); got != 0 {
		t.Fatalf("显式 0 应返回 0，got %v", got)
	}
	if got := withZero.WithDefaults().MaxDrawdownPctOf(); got != 0 {
		t.Fatalf("WithDefaults 不得覆盖显式 0，got %v", got)
	}
	neg := -1.5
	withNeg := SizingConfig{MaxDrawdownPct: &neg}
	if got := withNeg.MaxDrawdownPctOf(); got != -1.5 {
		t.Fatalf("负值应原样返回，got %v", got)
	}
	if got := withNeg.WithDefaults().MaxDrawdownPctOf(); got != -1.5 {
		t.Fatalf("WithDefaults 不得覆盖显式负值，got %v", got)
	}
	if got := (SizingConfig{}).WithDefaults().MaxDrawdownPctOf(); got != 0.10 {
		t.Fatalf("缺键 WithDefaults 应补默认 0.10，got %v", got)
	}
	// JSON 往返保留显式 0（omitempty 对非 nil 指针不省略）。
	raw, err := json.Marshal(withZero)
	if err != nil {
		t.Fatal(err)
	}
	var back SizingConfig
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.MaxDrawdownPct == nil || *back.MaxDrawdownPct != 0 {
		t.Fatalf("JSON 往返应保留显式 0，got %v", back.MaxDrawdownPct)
	}
	var rawMap map[string]any
	_ = json.Unmarshal(raw, &rawMap)
	if _, ok := rawMap["max_drawdown_pct"]; !ok {
		t.Fatalf("显式 0 序列化不得省略 max_drawdown_pct: %s", string(raw))
	}
	// 缺键 JSON 反序列化后 nil → 默认 0.10。
	var missing SizingConfig
	_ = json.Unmarshal([]byte(`{"mode":"product"}`), &missing)
	if missing.MaxDrawdownPct != nil || missing.MaxDrawdownPctOf() != 0.10 {
		t.Fatalf("缺键应保持 nil 并默认 0.10，got %v/%v", missing.MaxDrawdownPct, missing.MaxDrawdownPctOf())
	}
}
