// positions_trust_20270101_test.go — §497 / P1-EMPTY-POSITIONS-TRUST：
// 持仓快照可信度三态必须贯穿 Controller.Snapshot，unknown 绝不冒充已确认空仓。
package trading

import "testing"

func TestPositionsTrustTriState(t *testing.T) {
	c := &Controller{}
	if got := c.Snapshot().PositionsTrust; got != "unknown" {
		t.Fatalf("未收到持仓回报时应为 unknown，got %q", got)
	}
	c.SetPositionsTrust("untrusted", "unsynced_or_stale")
	snap := c.Snapshot()
	if snap.PositionsTrust != "untrusted" || snap.PositionsTrustReason != "unsynced_or_stale" {
		t.Fatalf("不可信读数未透出: %+v", snap)
	}
	c.SetPositionsTrust("trusted", "")
	snap = c.Snapshot()
	if snap.PositionsTrust != "trusted" || snap.PositionsTrustReason != "" {
		t.Fatalf("可信读数未透出: %+v", snap)
	}
	c.SetPositionsTrust("bogus", "x")
	if got := c.Snapshot().PositionsTrust; got != "unknown" {
		t.Fatalf("非法态应回落 unknown，got %q", got)
	}
}
