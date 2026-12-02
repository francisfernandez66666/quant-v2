// runtime_share_20261202_test.go — §POSITION-LAYER A5-4/A6-10 写面行为锁。
//
// 三枚引擎共享开关与黄金实盘白名单是**全平台**决定：朋友可以持有 config_admin
// （改自己的战法/参数），但不该能把自己的账号从"共享引擎"里摘出来、更不该能批准谁买黄金。
// 所以这条写面在稀疏 merge **之前**加一道平台闸——过了 config_admin 也要再判一次。
//
// 四条断言：
//
//	① 非平台运营者（role=user + config_admin）改 share_engine_live ⇒ 403，且值**没变**；
//	② 平台运营者改同一键 ⇒ 200，GET 能读回生效值；
//	③ 套数越界（99）⇒ 400 且不落盘（不夹位保存）；
//	④ 黄金白名单写不在册的 uid ⇒ 400（写错 uid＝那道白名单静默失效）。
package server

import (
	"net/http"
	"testing"

	"quant-trading-v2/internal/auth"
)

func TestRuntimeShareSwitchPlatformOnly(t *testing.T) {
	s, _, _ := newRuntimeTestServer(t)
	member := createCarrierUser(t, s, "share-member", []string{auth.PermConfigAdmin})

	code, _ := runtimePost(t, s, member, `{"share_engine_live": false}`)
	if code != http.StatusForbidden {
		t.Fatalf("非平台运营者改共享开关应 403，实得 %d", code)
	}
	// 值没变（稀疏 merge 之前就被挡下，一个字节都不该写）。
	if !s.cfg.Get().Runtime.ShareEngineLiveOn() {
		t.Fatal("403 之后 share_engine_live 仍必须保持出厂（true）")
	}
}

func TestRuntimeShareSwitchPlatformAdminCanWrite(t *testing.T) {
	s, admin, _ := newRuntimeTestServer(t)
	code, body := runtimePost(t, s, admin, `{"share_engine_live": false, "share_engine_live_max": 2}`)
	if code != http.StatusOK {
		t.Fatalf("平台运营者写共享开关应 200，实得 %d body=%v", code, body)
	}
	got := runtimeGet(t, s, admin)
	if got["share_engine_live"] != false {
		t.Fatalf("共享开关未生效：%v", got["share_engine_live"])
	}
	if got["share_engine_live_max"] != float64(2) {
		t.Fatalf("套数未生效：%v", got["share_engine_live_max"])
	}
}

func TestRuntimeShareMaxOutOfRangeRejected(t *testing.T) {
	s, admin, _ := newRuntimeTestServer(t)
	code, _ := runtimePost(t, s, admin, `{"share_engine_live_max": 99}`)
	if code != http.StatusBadRequest {
		t.Fatalf("越界套数应 400（不夹位保存），实得 %d", code)
	}
	if !s.cfg.Get().Runtime.ShareEngineLiveOn() {
		t.Fatal("400 之后不该留下任何改动")
	}
}

func TestRuntimeGoldWhitelistRequiresRegisteredUID(t *testing.T) {
	s, admin, _ := newRuntimeTestServer(t)
	code, _ := runtimePost(t, s, admin, `{"gold_live_approved_uids": ["u_does_not_exist"]}`)
	if code != http.StatusBadRequest {
		t.Fatalf("不在册的 uid 应 400，实得 %d", code)
	}
	if len(s.cfg.Get().Runtime.GoldLiveApprovedUIDs) != 0 {
		t.Fatal("400 之后白名单必须仍为空（fail-closed）")
	}
}
