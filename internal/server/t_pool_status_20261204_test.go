// t_pool_status_20261204_test.go — §PATTERN-TPOOL §1.2⑥ 读面的**接线腿**。
//
// 为什么要有这一条：方案要求 `/api/status` 下发 `t_pool_identity_enabled`，但"结构体里加一行"
// 与"响应体里真有这个键"是两件事——旧批出现过字段在、下发漏、屏上恒缺的形态。
// 这里直接打一次 handleFixStatus，断言键存在且缺省为 false（cfg 未装配 ⇒ 钱路径保守的缺省档），
// 既不依赖账号配置，也不把"没接"读成"关着"。
package server

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"quant-trading-v2/internal/display"
)

func TestStatusCarriesTPoolIdentitySwitch(t *testing.T) {
	s := &Server{startTime: time.Now(), agg: &display.Aggregator{}}
	rr := httptest.NewRecorder()
	s.handleFixStatus(rr, httptest.NewRequest("GET", "/api/status", nil))
	var out map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应非合法 JSON: %v", err)
	}
	raw, ok := out["t_pool_identity_enabled"]
	if !ok {
		t.Fatal("响应缺 t_pool_identity_enabled（方案 §1.2⑥ 要求 /api/status 打出生效值；缺键＝屏上无法区分「形态战法没生效」与「这轮没有形态信号」）")
	}
	if v, isBool := raw.(bool); !isBool || v {
		t.Fatalf("未装配配置时必须是布尔 false（缺键=关的钱路径缺省档），实得 %#v", raw)
	}
}
