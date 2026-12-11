// carrier_params_diff_test.go — §PARAMS-AUDIT（2026-12-11 ITEM-①）烘参 diff 读面行为腿。
//
// 锁三件事（每条都会在实现写错时当场红）：
//  1. 「最新一版」按**版本序号**选，不按字典序、也不按 mtime（v100 必须晚于 v99）；
//  2. 版本缺省 / 指定 / 指定不存在的版本，三种都返回 200 且 `available` 如实；
//  3. diff 文件里的三键（changed/added/removed）与 `changed_total` 原样透传。
//
// English: behavior legs for the read-only baked-params diff endpoint.
package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// writeDiffFor 在临时快照目录里落一份最小 diff，供三个用例复用。
func writeDiffFor(t *testing.T, dir, version string, body map[string]interface{}) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir .params: %v", err)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal diff: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, version+".diff.json"), raw, 0o644); err != nil {
		t.Fatalf("write diff: %v", err)
	}
}

// TestCarrierParamsDiffLatestNumeric §330 ②：v99 与 v100 并存时，最新必须是 v100。
// 这条专门盯"按字符串排序"的错法——字典序里 `v100` < `v99`，会把旧版当最新。
func TestCarrierParamsDiffLatestNumeric(t *testing.T) {
	dir := t.TempDir()
	writeDiffFor(t, dir, "v99-20261210", map[string]interface{}{"changed_total": 1})
	writeDiffFor(t, dir, "v100-20261211", map[string]interface{}{"changed_total": 2})
	if got := carrierParamsDiffLatest(dir); got != "v100-20261211" {
		t.Fatalf("最新版本应为 v100-20261211（按序号），实得 %q", got)
	}
	// 跨日：同日序号更小但日期更新的版本必须赢。
	writeDiffFor(t, dir, "v5-20261212", map[string]interface{}{"changed_total": 3})
	if got := carrierParamsDiffLatest(dir); got != "v5-20261212" {
		t.Fatalf("跨日时较新一天的版本应胜出，实得 %q", got)
	}
	versions := carrierParamsDiffVersions(dir)
	want := []string{"v99-20261210", "v100-20261211", "v5-20261212"}
	if len(versions) != len(want) {
		t.Fatalf("版本清单长度 %d != %d（%v）", len(versions), len(want), versions)
	}
	for i := range want {
		if versions[i] != want[i] {
			t.Fatalf("版本升序第 %d 项 %q != %q", i, versions[i], want[i])
		}
	}
}

// TestCarrierParamsDiffHandlerCases 缺省取最新 / 指定版本 / 指定不存在 / 目录为空，四种都 200。
func TestCarrierParamsDiffHandlerCases(t *testing.T) {
	dir := t.TempDir()
	snap := filepath.Join(dir, ".params")
	writeDiffFor(t, snap, "v7-20261211", map[string]interface{}{
		"from_version":      "v6-20261211",
		"to_version":        "v7-20261211",
		"day":               "20261211",
		"changed":           []map[string]interface{}{{"key": "a", "old": 1, "new": 2}},
		"added":             []map[string]interface{}{{"key": "b", "new": 3}},
		"removed":           []map[string]interface{}{},
		"changed_total":     1,
		"changed_by_source": map[string]int{"base": 1},
	})
	// CARRIER_OUT_DIR 指向临时根，端点会读 <root>/.params
	t.Setenv("CARRIER_OUT_DIR", dir)
	s := &Server{cacheDir: filepath.Join(dir, "unused-datadir")}

	call := func(query string) map[string]interface{} {
		req := httptest.NewRequest(http.MethodGet, "/api/qmt/carrier/params-diff"+query, nil)
		rec := httptest.NewRecorder()
		s.handleCarrierParamsDiff(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("状态码 %d（应恒 200，读不到走 available=false）", rec.Code)
		}
		var out map[string]interface{}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("响应不是 JSON: %v", err)
		}
		return out
	}

	// 缺省 ⇒ 最新一版，available=true，且 changed_total 原样透传。
	def := call("")
	if def["available"] != true || def["version"] != "v7-20261211" {
		t.Fatalf("缺省应取最新且可用，实得 %v", def)
	}
	if def["changed_total"].(float64) != 1 {
		t.Fatalf("changed_total 透传错误: %v", def["changed_total"])
	}
	if got := def["changed"].([]interface{}); len(got) != 1 {
		t.Fatalf("changed 条数 %d != 1", len(got))
	}

	// 指定存在的版本 ⇒ 可用。
	if got := call("?version=v7-20261211"); got["available"] != true {
		t.Fatalf("指定已存在版本应可用，实得 %v", got)
	}
	// 指定不存在的版本 ⇒ 200 + available=false（不是 404）。
	if got := call("?version=v999-20261211"); got["available"] != false {
		t.Fatalf("不存在版本应 available=false，实得 %v", got)
	}

	// 目录为空 ⇒ 200 + available=false，且 version 为空串。
	t.Setenv("CARRIER_OUT_DIR", t.TempDir())
	if got := call(""); got["available"] != false || got["version"] != "" {
		t.Fatalf("空目录应空态，实得 %v", got)
	}
}
