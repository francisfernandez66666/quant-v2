// exec_window_20270102_test.go — §504 §ORDER-EXEC-WINDOW 行为锁：
// 允许下单窗口截止时刻按禁挂窗口边界计算，并随 OrderRequest.ValidUntil 透传到执行器。
package trading

import (
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
)

func bjTime(h, m, s int) time.Time {
	n := time.Now().In(cntime.Loc)
	return time.Date(n.Year(), n.Month(), n.Day(), h, m, s, 0, cntime.Loc)
}

// TestNewOrderDeadlineBoundaries 边界语义复用 NewOrderBlocked 的同一张窗口表。
func TestNewOrderDeadlineBoundaries(t *testing.T) {
	sw := DefaultSessionWindows()
	cases := []struct {
		now  time.Time
		want time.Time
	}{
		{bjTime(9, 14, 59), bjTime(9, 15, 0)},   // 开盘竞价窗前一秒 → 09:15 截止
		{bjTime(9, 30, 0), bjTime(14, 52, 0)},   // 连续竞价中段 → 尾盘禁挂窗起点
		{bjTime(14, 51, 59), bjTime(14, 52, 0)}, // 尾盘前一秒
		{bjTime(15, 30, 0), bjTime(15, 0, 0)},   // 收盘后 → 已过收盘截止（桥端拒绝）
	}
	for _, c := range cases {
		if got := sw.NewOrderDeadline(c.now); !got.Equal(c.want) {
			t.Errorf("NewOrderDeadline(%s)=%s want %s", c.now.Format("15:04:05"), got.Format("15:04:05"), c.want.Format("15:04:05"))
		}
	}
}

type validUntilSpyExec struct {
	last OrderRequest
}

func (s *validUntilSpyExec) PlaceBuy(req OrderRequest) (*OrderResult, error) {
	s.last = req
	return &OrderResult{OK: true, OrderID: "GW-VU"}, nil
}
func (s *validUntilSpyExec) PlaceSell(req OrderRequest) (*OrderResult, error) {
	s.last = req
	return &OrderResult{OK: true, OrderID: "GW-VU-S"}, nil
}
func (s *validUntilSpyExec) Cancel(string) error { return nil }
func (s *validUntilSpyExec) State() (*GatewayState, error) {
	return &GatewayState{Connected: true}, nil
}
func (s *validUntilSpyExec) Health() (bool, error) { return true, nil }

// TestPlaceOrderCarriesValidUntil 下单请求携带窗口截止时刻（RFC3339 北京时）。
func TestPlaceOrderCarriesValidUntil(t *testing.T) {
	exec := &validUntilSpyExec{}
	cfg := config.DefaultQMTConfig()
	cfg.Enabled = true
	ctrl := newPinnedController(exec, testDB(t), "u_vu", cfg, nil)
	if _, err := ctrl.PlaceOrder(OrderRequest{SignalID: "SIG-VU-1", Code: "600000.SH", Name: "浦发",
		Side: SideBuy, Price: 10, Qty: 100, Amount: 1000, CreatedAt: time.Now().Format(time.RFC3339)}); err != nil {
		t.Fatalf("place: %v", err)
	}
	want := ctrl.OrderValidUntil(fixedSessionNow())
	if exec.last.ValidUntil == "" || exec.last.ValidUntil != want {
		t.Fatalf("ValidUntil 应随请求透传, got %q want %q", exec.last.ValidUntil, want)
	}
	if want != fixedSessionNow().Format("2006-01-02")+"T14:52:00+08:00" {
		t.Fatalf("10:15 的窗口截止应为当日 14:52:00+08:00, got %q", want)
	}
}
