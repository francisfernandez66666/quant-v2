// qmt_state_protective_diag_test.go — §PROTECTIVE-DIAG-UPLINK（2026-12-29）/api/qmt/state 读口锁。
package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/trading"
)

// getProtectiveState 调真实 handleQMTState 并解出响应 map。
func getProtectiveState(t *testing.T, s *Server, uid string) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handleQMTState(rec, withUserReq(uid))
	if rec.Code != http.StatusOK {
		t.Fatalf("state 应 200，got %d body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("state 响应不是 JSON: %v", err)
	}
	return body
}

// TestQMTStateProtectiveDiagReadout 验证无文件为 null、有文件原样回读、坏文件为 null 不 500、两条路径都注入。
func TestQMTStateProtectiveDiagReadout(t *testing.T) {
	s := newLegStatusServer(t)
	uid := "u_pd_state"

	// 无文件：ctrl==nil 分支既有键齐全，protective_diag 键在位且为 null。
	body := getProtectiveState(t, s, uid)
	for _, k := range []string{"enabled", "mode", "tripped", "gateway_url", "leg_status",
		"carrier", "carrier_shadow", "box_heartbeat", "protective_diag", "carrier_accounts"} {
		if _, ok := body[k]; !ok {
			t.Errorf("未接实盘分支少了既有键 %q（superset 锁不许改既有形状）", k)
		}
	}
	if v, ok := body["protective_diag"]; !ok || v != nil {
		t.Errorf("无文件时 protective_diag 应为 null 键在位，got ok=%v v=%v", ok, v)
	}

	// 有文件：原样回读 day/at/counts/protective_rows，且绝不复用 rows 键。
	now := time.Date(2026, 12, 29, 14, 0, 0, 0, cntime.Loc)
	day := "20261229"
	at := now.Add(-5 * time.Minute).In(cntime.Loc).Format(time.RFC3339)
	ev := validProtectiveDiagEvent(day, at)
	if saved, reason, err := saveProtectiveDiag(s.cacheDir, uid, ev, now); err != nil || !saved || reason != "" {
		t.Fatalf("预置落盘失败: saved=%v reason=%s err=%v", saved, reason, err)
	}
	body = getProtectiveState(t, s, uid)
	diag, ok := body["protective_diag"].(map[string]any)
	if !ok {
		t.Fatalf("有文件时 protective_diag 应为对象: %#v", body["protective_diag"])
	}
	if diag["day"] != day || diag["at"] != at || diag["version"] != float64(1) ||
		diag["more"] != float64(0) || diag["dropped"] != float64(2) {
		t.Errorf("读口字段不符: %+v", diag)
	}
	if _, hasRows := diag["rows"]; hasRows {
		t.Error("读口不得复用 rows 键（应为 protective_rows）")
	}
	rows, ok := diag["protective_rows"].([]any)
	if !ok || len(rows) != 3 {
		t.Fatalf("protective_rows 行数不符: %#v", diag["protective_rows"])
	}
	counts, ok := diag["counts"].(map[string]any)
	if !ok || counts["veto"] != float64(1) || counts["fresh_check"] != float64(1) {
		t.Errorf("counts 不符: %#v", diag["counts"])
	}

	// 坏 JSON：折 nil 不 500，键仍在位。
	badUID := "u_pd_state_corrupt"
	badDir := filepath.Join(s.cacheDir, "accounts", badUID)
	if err := os.MkdirAll(badDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badDir, "protective_diag.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	body = getProtectiveState(t, s, badUID)
	if v, ok := body["protective_diag"]; !ok || v != nil {
		t.Errorf("坏文件时 protective_diag 应为 null 且不 500，got ok=%v v=%v", ok, v)
	}

	// 已接实盘包装路径：qmtStateWithLeg 注入 protective_diag，且 StateSnapshot 既有键逐字段不变。
	snap := trading.StateSnapshot{
		Enabled: true, Mode: "live", Tripped: false, GatewayURL: "http://127.0.0.1:8789",
		LastReportKind: "heartbeat", ExternalBrainReason: "ok",
	}
	rec, err := readProtectiveDiag(s.cacheDir, uid)
	if err != nil {
		t.Fatalf("读回预置记录失败: %v", err)
	}
	wrapped, err := json.Marshal(qmtStateWithLeg{
		StateSnapshot: snap, LegStatus: nil, ProtectiveDiag: rec,
	})
	if err != nil {
		t.Fatal(err)
	}
	var wrapMap map[string]any
	if err := json.Unmarshal(wrapped, &wrapMap); err != nil {
		t.Fatal(err)
	}
	rawSnap, _ := json.Marshal(snap)
	var snapMap map[string]any
	if err := json.Unmarshal(rawSnap, &snapMap); err != nil {
		t.Fatal(err)
	}
	tp := reflect.TypeOf(trading.StateSnapshot{})
	for i := 0; i < tp.NumField(); i++ {
		name := strings.Split(tp.Field(i).Tag.Get("json"), ",")[0]
		if name == "" || name == "-" {
			t.Fatalf("StateSnapshot 字段 %s 缺 json tag", tp.Field(i).Name)
		}
		if _, ok := wrapMap[name]; !ok {
			t.Errorf("既有字段 %q 在 qmtStateWithLeg 中消失", name)
		}
		if jsonEq(snapMap[name]) != jsonEq(wrapMap[name]) {
			t.Errorf("字段 %q 被包装层改写: %v vs %v", name, snapMap[name], wrapMap[name])
		}
	}
	wrapDiag, ok := wrapMap["protective_diag"].(map[string]any)
	if !ok || wrapDiag["day"] != day || wrapDiag["at"] != at {
		t.Fatalf("qmtStateWithLeg 路径 protective_diag 注入失败: %#v", wrapMap["protective_diag"])
	}
}
