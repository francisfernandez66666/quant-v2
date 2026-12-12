// flow_nodes_throttle_20261212_test.go — §ADAPTIVE-THROTTLE §3.2：盒子中继按 `box:<uid>` 单独一格。
//
// 这条腿的读数是运维区分"某台盒子掉线"与"东财限流"的唯一入口：两者都会让资金流取不到数，
// 但处理动作完全相反（前者换节点/查 WG，后者降速）。所以必须有行为腿证明它真的进了读数，
// 而不是只在方案文档的 scope 表里出现过。
package data

import (
	"testing"
	"time"
)

// TestFlowNodeChainFeedsBoxThrottleScope 节点成败按 `box:<uid>` 喂进 registry。
func TestFlowNodeChainFeedsBoxThrottleScope(t *testing.T) {
	resetThrottleForTest(t)

	c := &FlowNodeChain{
		nodes: []FlowNode{{UID: "u_test_box", Name: "测试盒", BaseURL: "http://127.0.0.1:1"}},
		down:  make([]time.Time, 1),
		fails: make([]int, 1),
	}

	c.noteLocked(0, true)
	if !Throttle().Registered("box:u_test_box") {
		t.Fatal("盒子成功一次之后 box:u_test_box 仍未登记：/api/status 看不到这台盒子")
	}

	// 连败 3 次：这条链自己会降级 5 分钟，registry 侧只记故障（不接管降级）。
	c.noteLocked(0, false)
	c.noteLocked(0, false)
	c.noteLocked(0, false)
	if c.down[0].IsZero() || !c.down[0].After(time.Now()) {
		t.Fatalf("连败 3 次后节点未降级：down=%v（既有粘滞/降级判据被 registry 干扰了？）", c.down[0])
	}

	snap := Throttle().Snapshot()
	found := false
	for _, sc := range snap.Scopes {
		if sc.Scope != "box:u_test_box" {
			continue
		}
		found = true
		if sc.Succ != 1 {
			t.Fatalf("box 读数 succ=%d，期望 1（成功一次）", sc.Succ)
		}
		if sc.Fail != 3 {
			t.Fatalf("box 读数 fail=%d，期望 3（连败三次）", sc.Fail)
		}
		if sc.Tier == "" || sc.TierN == 0 {
			t.Fatalf("box 读数缺档位：%+v", sc)
		}
	}
	if !found {
		t.Fatal("快照里没有 box:u_test_box 这一格")
	}
}
