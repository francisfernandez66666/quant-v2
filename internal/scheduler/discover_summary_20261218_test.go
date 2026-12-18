package scheduler

import "testing"

// 中文：解析最后一行 DISCOVER_SUMMARY，缺行/坏 JSON 返回 0/空串。
func TestParseDiscoverSummary(t *testing.T) {
	out := "some noise\nDISCOVER_SUMMARY:{\"saved\":0,\"results\":1,\"reason\":\"s2_near_history\",\"near_live\":1}\ndone\n"
	saved, text := parseDiscoverSummary(out)
	if saved != 0 || text == "" {
		t.Fatalf("saved=%v text=%q", saved, text)
	}
	if text != `{"saved":0,"results":1,"reason":"s2_near_history","near_live":1}` {
		t.Fatalf("raw text mismatch: %q", text)
	}
	out2 := "DISCOVER_SUMMARY:{\"saved\":2,\"results\":3}"
	n, _ := parseDiscoverSummary(out2)
	if n != 2 {
		t.Fatalf("saved want 2 got %v", n)
	}
	if n, s := parseDiscoverSummary("no line here"); n != 0 || s != "" {
		t.Fatalf("missing line must return 0/empty, got %v %q", n, s)
	}
	if n, s := parseDiscoverSummary("DISCOVER_SUMMARY:{bad json}"); n != 0 || s != "" {
		t.Fatalf("bad json must return 0/empty, got %v %q", n, s)
	}
}
