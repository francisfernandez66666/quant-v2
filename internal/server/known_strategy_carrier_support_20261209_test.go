package server

import "testing"

// TestKnownStrategyCarrierSupport —— W3（门禁 §326 ⑤）：实盘战法白名单必须
// 如实告诉前端「载体到底实现了没有」。
//
// §CLOUD-BOX-UNIFY ITEM-10（2026-12-10）：n_shape 的载体执行腿已落地
// （qmt_gateway/rules_nshape.py），因此它从「未支持」翻成「已支持」——
// 前端那枚「载体未支持」徽章随之消失。这条断言的方向必须一起翻：继续断言
// false 会把「接线完成」判成红，而断言 true 又会在有人把 n_shape 从载体里摘掉时
// 保持沉默，所以下面同时锁「未支持集合里没有它」。
func TestKnownStrategyCarrierSupport(t *testing.T) {
	s := &Server{researchDir: ""} // 无研究库时仍有 fallback 的 factor 条目
	byID := make(map[string]knownStrategyInfo)
	for _, info := range s.knownStrategyList() {
		byID[info.ID] = info
	}
	// ITEM-10：n_shape 已有载体执行腿 ⇒ 必须 true，且不得留在未支持集合里。
	if got := byID["n_shape"]; !got.CarrierSupported {
		t.Fatal("n_shape 的载体执行腿已落地（rules_nshape.py），CarrierSupported 必须为 true")
	}
	if carrierUnsupportedStrategies["n_shape"] {
		t.Fatal("n_shape 不得再登记在 carrierUnsupportedStrategies（两侧同源会与烘参 unmapped_strategies 打架）")
	}
	// 2026-12-16 §7.5.1：载体没有动量规则（FORM_KIND_IDS 不含 momentum），
	// 按「CarrierSupported==true ⇔ derive 接受该 ID」必须为 false。
	if got := byID["momentum"]; got.CarrierSupported {
		t.Fatal("momentum 载体无规则（derive 会报 unmapped_form），CarrierSupported 必须为 false")
	}
	for _, id := range []string{"dragon", "double_bump", "dragon_return"} {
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
