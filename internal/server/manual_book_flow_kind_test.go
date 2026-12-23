// manual_book_flow_kind_test.go — §MARKET-SCALE-ACCOUNT-CAP（2026-12-23）
// HTTP 面 flow_kind 校验/透传/回显/审计与合法四值覆盖。
package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/opslog"
)

func TestManualPositionsFlowKindHTTP(t *testing.T) {
	logDir := t.TempDir()
	opslog.Init(logDir, 0)
	s, member, db := newManualTestServer(t)
	today := cntime.DayOf(cntime.Now())
	// 先录资金基线
	if rr := manualPost(s, member, `{"available_cash":50000,"asof":"`+cntime.DayOf(cntime.Now())+` 09:30:00"}`); rr.Code != http.StatusOK {
		t.Fatalf("录资金基线应 200，got %d body=%s", rr.Code, rr.Body.String())
	}
	// 合法四值：external/dividend/fee/""，响应与流水读面回显 flow_kind
	for i, kind := range []string{"external", "dividend", "fee", ""} {
		cash := 51000 + i*1000
		body := `{"adjust":[{"op":"set_cash","available_cash":` + fmt.Sprintf("%d", cash) + `,"flow_kind":"` + kind + `"}]}`
		rr := manualPost(s, member, body)
		if rr.Code != http.StatusOK {
			t.Fatalf("kind=%q 应 200，got %d body=%s", kind, rr.Code, rr.Body.String())
		}
		var out map[string]interface{}
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		adj, _ := out["adjust"].(map[string]interface{})
		gotKind, _ := adj["flow_kind"].(string)
		if gotKind != kind {
			t.Fatalf("响应 adjust.flow_kind=%q want %q", gotKind, kind)
		}
		flows, _ := out["flows"].([]interface{})
		if len(flows) == 0 {
			t.Fatalf("响应应回显 flows")
		}
		first, _ := flows[0].(map[string]interface{})
		if fk, _ := first["flow_kind"].(string); fk != kind {
			t.Fatalf("流水回显 flow_kind=%q want %q", fk, kind)
		}
	}
	// 非法值 400
	if rr := manualPost(s, member, `{"adjust":[{"op":"set_cash","available_cash":60000,"flow_kind":"bonus"}]}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("非法 flow_kind 必须 400，got %d body=%s", rr.Code, rr.Body.String())
	}
	// 非 set_cash 带非空 flow_kind 400
	if rr := manualPost(s, member, `{"adjust":[{"op":"new","ts_code":"600000.SH","qty":100,"price":10,"flow_kind":"external"}]}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("非 set_cash 带 flow_kind 必须 400，got %d body=%s", rr.Code, rr.Body.String())
	}
	// 缺键等价 ''：普通持仓动作不受影响
	if rr := manualPost(s, member, `{"adjust":[{"op":"new","ts_code":"600000.SH","qty":100,"price":10}]}`); rr.Code != http.StatusOK {
		t.Fatalf("缺 flow_kind 的 new 应 200，got %d body=%s", rr.Code, rr.Body.String())
	}
	all, err := db.ManualFlowsForUser(member.ID, today)
	if err != nil {
		t.Fatalf("ManualFlowsForUser: %v", err)
	}
	// 4 set_cash + 1 new（被拒两条不落库）
	if len(all) != 5 {
		t.Fatalf("应落 5 条流水，got %d", len(all))
	}
	if all[0].Op != "new" || all[0].FlowKind != "" {
		t.Fatalf("new 流水应为未分类, got %+v", all[0])
	}
	// 审计串含 flow_kind 且空值写 unclassified
	matches, _ := filepath.Glob(filepath.Join(logDir, "audit-*.log"))
	if len(matches) == 0 {
		t.Fatal("应生成 audit 日志")
	}
	raw, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	text := string(raw)
	if !strings.Contains(text, "flow_kind=external") || !strings.Contains(text, "flow_kind=unclassified") {
		t.Fatalf("审计串应含 flow_kind=external 与 unclassified，got:\n%s", text)
	}
	_ = time.Now
}
