package server

// known_strategy_nshape_20261210_test.go —— §CLOUD-BOX-UNIFY ITEM-10 的云端接线腿。
//
// 三件事必须同时成立，缺一条盒上的 n_shape 成交就会在云端"看不见归属"：
//   ① 短码表登记 NS（否则备注反解不出战法名，台账落 manual）；
//   ② 备注反解能认出 NS（最长前缀匹配，且不能被别的码抢走）；
//   ③ 未支持集合里没有它（否则前端仍挂"载体未支持"徽章，而盒子已经在买）。

import "testing"

func TestNShapeCarrierShortCodeWired(t *testing.T) {
	if got := carrierSignalCodes["NS"]; got != "n_shape" {
		t.Fatalf("短码表 NS=%q，期望 n_shape（烘参 signal_codes 同键）", got)
	}
	// 备注形状：<版本>-<日期>-<规则号?><短码><代码头>
	if got := carrierRemarkShortCode("v16-20261210-NS600519"); got != "NS600519" {
		t.Fatalf("carrierRemarkShortCode = %q，期望 NS600519", got)
	}
	if got := carrierRemarkStrategy("v16-20261210-NS600519"); got != "n_shape" {
		t.Fatalf("carrierRemarkStrategy = %q，期望 n_shape", got)
	}
	// 负锁：别的短码不许被 NS 抢走（NS 两字符，不能压过 N 开头的长码——当前无此类码，
	// 但锁住"最长前缀匹配"的意图，将来加 NX 之类时这里会先红）。
	if got := carrierRemarkStrategy("v16-20261210-D600519"); got != "dragon" {
		t.Fatalf("D 被误判成 %q", got)
	}
}

func TestNShapeNotInUnsupportedSet(t *testing.T) {
	if carrierUnsupportedStrategies["n_shape"] {
		t.Fatal("n_shape 已有载体执行腿，不得登记为未支持")
	}
}
