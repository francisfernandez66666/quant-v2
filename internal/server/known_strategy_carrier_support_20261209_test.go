package server

import "testing"

// TestKnownStrategyCarrierSupport —— W3（门禁 §326 ⑤）：实盘战法白名单必须
// 如实告诉前端「载体到底实现了没有」。n_shape 只活在云端模拟盘、盒上没有
// 规则代码，必须显式 false；内置形态与动态 fac_/pat_ 条目必须有实现。
func TestKnownStrategyCarrierSupport(t *testing.T) {
	s := &Server{researchDir: ""} // 无研究库时仍有 fallback 的 factor 条目
	byID := make(map[string]knownStrategyInfo)
	for _, info := range s.knownStrategyList() {
		byID[info.ID] = info
	}
	if got := byID["n_shape"]; got.CarrierSupported {
		t.Fatal("n_shape 没有载体实现，CarrierSupported 必须为 false")
	}
	for _, id := range []string{"dragon", "double_bump", "dragon_return", "momentum"} {
		info, ok := byID[id]
		if !ok {
			t.Fatalf("内置战法 %s 未出现在白名单", id)
		}
		if !info.CarrierSupported {
			t.Fatalf("内置战法 %s 有载体实现，CarrierSupported 必须为 true", id)
		}
	}
	// 无研究库时的 fallback factor 入口也必须有载体实现，否则前端会给
	// 这条因子策略入口误挂「载体未支持」徽章。
	if got := byID["factor"]; !got.CarrierSupported {
		t.Fatal("fallback factor 入口的 CarrierSupported 必须为 true")
	}
}
