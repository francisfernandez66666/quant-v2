// gold_live_switch_view_20261203_test.go — §GOLD-ACCOUNT-SWITCH 前端开关的 GET 回显行为锁。
//
// 为什么必须锁：前端开关的两把锁都要从 GET /api/config/qmt 拿——只回显账号开关时，
// 运营者开了开关却看不到"平台白名单没批"这个真正的原因；只回显白名单则前端无法知道
// 账号自己有没有开。任何一枚缺席，屏上就会把"没放行"显示成"没开"。
package server

import (
	"encoding/json"
	"net/http"
	"testing"

	"quant-trading-v2/internal/config"
)

func TestGoldLiveSwitchViewEcho(t *testing.T) {
	s, admin := newAdminTestServer(t)

	getView := func() map[string]interface{} {
		t.Helper()
		rr := adminDo(s, adminReq(s, admin, http.MethodGet, "/api/config/qmt", ""))
		if rr.Code != 200 {
			t.Fatalf("GET /api/config/qmt → %d body=%s", rr.Code, rr.Body.String())
		}
		var out map[string]interface{}
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return out
	}

	// 全局 qmt 未开、白名单空表：两枚都必须回显且为 false（缺席＝前端收到 undefined）。
	v := getView()
	for _, k := range []string{"gold_live_enabled", "gold_live_approved"} {
		if got, ok := v[k]; !ok || got != false {
			t.Fatalf("缺省态 %s 必须回显且为 false（缺席=前端拿到 undefined），got %v ok=%v", k, got, ok)
		}
	}

	// 打开账号开关 + 加入白名单：GET 必须如实回 true。
	if err := s.cfg.SetQMTConfigFor(admin.ID, &config.QMTConfig{Enabled: false, GoldLiveEnabled: true}); err != nil {
		t.Fatalf("set gold switch: %v", err)
	}
	rt := s.cfg.RuntimeConfigForWrite()
	rt.GoldLiveApprovedUIDs = []string{admin.ID}
	if err := s.cfg.SetRuntimeConfig(&rt); err != nil {
		t.Fatalf("save runtime: %v", err)
	}
	v = getView()
	if v["gold_live_enabled"] != true {
		t.Fatalf("开了账号开关后应回显 true，got %v", v["gold_live_enabled"])
	}
	if v["gold_live_approved"] != true {
		t.Fatalf("进了白名单后应回显 true，got %v", v["gold_live_approved"])
	}
}
