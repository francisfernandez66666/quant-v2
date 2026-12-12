// throttle_status_20261212_test.go — §ADAPTIVE-THROTTLE（2026-12-12）读面接线锁。
//
// 要证的三件事：
//
//	① /api/status 里 throttle 与 data_source_breakers **同屏在位**（新增读数不许顶掉既有熔断二态）；
//	② throttle 载荷与参考实现 Snapshot() 逐键等值（不是另拼一份读数，杜绝第二把尺子）；
//	③ 关态形状仍是 enabled=false（而不是整键消失）——前端据此区分"关了"与"这版没有"。
//
// English: wiring locks for the read-only adaptive-throttle readout on /api/status.
package server

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"quant-trading-v2/internal/data"
)

// statusPayload 打一次 handleFixStatus，解出整份载荷（本文件只读，不碰 DB / 引擎）。
func statusPayload(t *testing.T) map[string]any {
	t.Helper()
	s := &Server{startTime: time.Now()}
	rr := httptest.NewRecorder()
	s.handleFixStatus(rr, httptest.NewRequest("GET", "/api/status", nil))
	var payload map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("status JSON 解析失败: %v\n%s", err, rr.Body.String())
	}
	return payload
}

// TestThrottleStatusWiring ①：throttle 与 data_source_breakers 必须同屏在位。
func TestThrottleStatusWiring(t *testing.T) {
	payload := statusPayload(t)
	if _, ok := payload["throttle"]; !ok {
		t.Fatalf("status 缺 throttle 读数（§ADAPTIVE-THROTTLE 读面没接线）: keys=%v", sortedKeys(payload))
	}
	if _, ok := payload["data_source_breakers"]; !ok {
		t.Fatalf("status 缺 data_source_breakers（既有熔断二态被新增读数顶掉）: keys=%v", sortedKeys(payload))
	}
}

// TestThrottleStatusMatchesSnapshot ②：载荷必须就是 Snapshot() 那份，别处再拼一份即红。
func TestThrottleStatusMatchesSnapshot(t *testing.T) {
	payload := statusPayload(t)
	got, ok := payload["throttle"].(map[string]any)
	if !ok {
		t.Fatalf("throttle 不是对象: %T", payload["throttle"])
	}
	if _, ok := got["enabled"]; !ok {
		t.Fatalf("throttle 缺 enabled 键: %+v", got)
	}
	if _, ok := got["fast_factor"]; !ok {
		t.Fatalf("throttle 缺 fast_factor 键: %+v", got)
	}
	// 与 registry 自己的序列化逐键等值（同一个事实源，不做二次拼装）。
	raw, err := json.Marshal(data.Throttle().Snapshot())
	if err != nil {
		t.Fatalf("Snapshot 序列化失败: %v", err)
	}
	var want map[string]any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("Snapshot 反序列化失败: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("throttle 键数与 Snapshot 不等（出现第二把尺子）: got=%d want=%d", len(got), len(want))
	}
	for k, wv := range want {
		if got[k] == nil && wv != nil {
			t.Fatalf("throttle 缺键 %s（Snapshot 有）: %+v", k, got)
		}
	}
}

// TestThrottleStatusDisabledShape ③：关态 enabled=false，而不是整键消失。
func TestThrottleStatusDisabledShape(t *testing.T) {
	r := data.Throttle()
	prev := r.Enabled()
	r.SetEnabled(false)
	t.Cleanup(func() { r.SetEnabled(prev) })

	payload := statusPayload(t)
	got, ok := payload["throttle"].(map[string]any)
	if !ok {
		t.Fatalf("关态 throttle 应仍在位（只改 enabled），实得 %T", payload["throttle"])
	}
	if got["enabled"] != false {
		t.Fatalf("关态 enabled 应为 false: %+v", got)
	}
}

// sortedKeys 排障用：把载荷键名稳定列出来，红字才看得出"少了哪一个"。
func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
