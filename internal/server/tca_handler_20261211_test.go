// tca_handler_20261211_test.go §REAL-TCA 结构锁：成交页的 TCA 必须走**实盘当日**口径
// （RealFillSlippage），不许偷偷复用模拟盘的 SlippageCalib（读 paper_trades 会得到全空/串账）。
// English: structural lock — the trades handler TCA must use the real-book daily reader, never the
// paper SlippageCalib.
package server

import (
	"os"
	"strings"
	"testing"
)

// TestHandleQMTTradesUsesRealTCA 锁住三件事：读实盘当日 TCA / 不读模拟盘标定 / 响应带 tca 键。
func TestHandleQMTTradesUsesRealTCA(t *testing.T) {
	rawBytes, err := os.ReadFile("qmt_orders.go")
	if err != nil {
		t.Fatalf("read qmt_orders.go: %v", err)
	}
	raw := string(rawBytes)
	idx := strings.Index(raw, "func (s *Server) handleQMTTrades(")
	if idx < 0 {
		t.Fatal("handleQMTTrades not found in qmt_orders.go")
	}
	body := raw[idx:]
	body = body[:strings.Index(body, "\nfunc ")]

	// 正锁：必须读实盘当日 TCA（RealFillSlippage）。
	if !strings.Contains(body, "RealFillSlippage(") {
		t.Fatal("handleQMTTrades must call db.RealFillSlippage (real daily TCA)")
	}
	// 正锁：响应里必须带 tca 键（漏了前端永远拿不到读数）。
	if !strings.Contains(body, `"tca"`) {
		t.Fatal(`handleQMTTrades response must include a "tca" key`)
	}
	// 负锁：绝不许回落模拟盘标定（那是 paper_trades 口径，实盘读它恒空或串账）。
	if strings.Contains(body, "PaperSlippageCalib") {
		t.Fatal("handleQMTTrades must NOT call PaperSlippageCalib (paper-only calibration)")
	}
}
