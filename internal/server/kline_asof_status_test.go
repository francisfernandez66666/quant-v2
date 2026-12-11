// kline_asof_status_test.go — §KLINE-ASOF（2026-12-12）日K落日观测读面行为锁。
//
// 要证的三件事：
//
//	① 引擎实现 KLineFreshness() ⇒ /api/status 的 kline_asof 带回 expected/asof/stale/available；
//	② 无数据腿给出 available=false、asof=""（不编 0、不编日期）；
//	③ 引擎未实现该接口 / 无 ctrl ⇒ kline_asof 是空 map（缺席），不是假 0。
//	另附只读锁：KLineFreshness() 函数体不得出现任何下单/停单/改配置动作（§OBS-GUARD）。
//
// English: behavior locks for the read-only daily-K as-of readout on /api/status.
package server

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// klineAsOfCtrl 只接管 KLineFreshness()，其余走嵌入的 nil EngineController（本用例不触碰）。
type klineAsOfCtrl struct {
	EngineController
	snapshot map[string]any
	has      bool
}

func (c *klineAsOfCtrl) KLineFreshness() map[string]any {
	if !c.has {
		return map[string]any{}
	}
	return c.snapshot
}

// newKlineAsOfServer 造一个带时间起点的最小 Server（不碰 DB，读面全靠 ctrl 探测）。
func newKlineAsOfServer(t *testing.T, ctrl EngineController) *Server {
	t.Helper()
	s := &Server{startTime: time.Now()}
	if ctrl != nil {
		s.SetEngineController(ctrl)
	}
	return s
}

// statusKlineAsOf 打一次 handleFixStatus，解出 kline_asof 子对象。
func statusKlineAsOf(t *testing.T, s *Server) map[string]any {
	t.Helper()
	rr := httptest.NewRecorder()
	s.handleFixStatus(rr, httptest.NewRequest("GET", "/api/status", nil))
	var payload map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("status JSON 解析失败: %v\n%s", err, rr.Body.String())
	}
	out, _ := payload["kline_asof"].(map[string]any)
	return out
}

// TestKLineAsOfStatus 三态：滞后 / 无数据 / 无 ctrl 缺席。
func TestKLineAsOfStatus(t *testing.T) {
	// ① 滞后态：review 有数但 stale，consult 无数据
	ctrl := &klineAsOfCtrl{has: true, snapshot: map[string]any{
		"review": map[string]any{
			"expected": "20261211", "asof": "20261210", "stale": true, "available": true,
		},
		"consult": map[string]any{
			"expected": "", "asof": "", "stale": false, "available": false,
		},
	}}
	out := statusKlineAsOf(t, newKlineAsOfServer(t, ctrl))
	review, _ := out["review"].(map[string]any)
	if review["stale"] != true || review["asof"] != "20261210" || review["expected"] != "20261211" {
		t.Errorf("滞后态读面不符: %+v", review)
	}
	consult, _ := out["consult"].(map[string]any)
	if consult["available"] != false || consult["asof"] != "" {
		t.Errorf("无数据腿应 available=false/asof 空，不编 0: %+v", consult)
	}
	// ② 无 ctrl ⇒ 空 map（缺席）
	empty := statusKlineAsOf(t, newKlineAsOfServer(t, nil))
	if len(empty) != 0 {
		t.Errorf("无 ctrl 时 kline_asof 应为空 map，got %+v", empty)
	}
	// ③ ctrl 不实现接口 ⇒ 空 map
	plain := statusKlineAsOf(t, newKlineAsOfServer(t, &klineAsOfCtrl{has: false}))
	if len(plain) != 0 {
		t.Errorf("ctrl 未实现 KLineFreshness 时应为空 map，got %+v", plain)
	}
}

// TestKLineFreshnessReadonly §OBS-GUARD：观测函数体不得有写动作（负锁，照 §336① 写法）。
func TestKLineFreshnessReadonly(t *testing.T) {
	src, err := os.ReadFile("../engine/kline_asof_readout.go")
	if err != nil {
		t.Fatalf("读引擎观测文件失败: %v", err)
	}
	s := string(src)
	start := strings.Index(s, "func (e *Engine) KLineFreshness()")
	if start < 0 {
		t.Fatal("找不到 KLineFreshness() 函数")
	}
	body := s[start:]
	if end := strings.Index(body, "\n}\n"); end > 0 {
		body = body[:end]
	}
	for _, bad := range []string{"placeOrder", "HaltAll", "SetQMTConfigFor", "PlaceOrder"} {
		if strings.Contains(body, bad) {
			t.Errorf("只读观测腿里出现写动作 %s（§OBS-GUARD）", bad)
		}
	}
}
