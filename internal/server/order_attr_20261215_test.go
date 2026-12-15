// order_attr_20261215_test.go — §ORDER-ATTR（2026-12-15）委托回报战法归因 / 信号价落库用例。
//
// 走真实 handleQMTReport（不做任何字段预处理），锁四件事：
//  1. 委托行的 signal_id 仍是 ext:<日>:<单号> 占位键，绝不被战法键替换；
//  2. 备注反解出战法名（signal_label）与腿类型（signal_kind），与成交腿同一组函数；
//  3. 载体备注回传的信号价（signal_price>0）来源记 exact，缺省/0 记 missing；
//  4. 后续状态回报（无备注/无信号价）推进状态时不得清空已知 signal_*。
package server

import (
	"strings"
	"testing"
)

// TestOrderReportCarrierRemarkAttribution 载体备注 → 委托行 signal_* 四列端到端。
func TestOrderReportCarrierRemarkAttribution(t *testing.T) {
	s, db, _ := newTestResearchServer(t)
	postCarrierReport(t, s, `{"type":"order","order_id":"7701","code":"000034.SZ","side":"买入",`+
		`"status":"已报","price":12.4,"qty":900,"created_at":"2026-12-15 09:35:00",`+
		`"remark":"v24-20261215-D000034","signal_price":12.34,"at":"2026-12-15T09:35:10+08:00"}`)

	orders, err := db.RealOrdersForUser(reportTestUser)
	if err != nil {
		t.Fatalf("RealOrdersForUser: %v", err)
	}
	if len(orders) != 1 {
		t.Fatalf("应落 1 行, got %d", len(orders))
	}
	o := orders[0]
	// ① 占位键带日、不被战法键替换
	if o.SignalID != "ext:20261215:7701" {
		t.Fatalf("委托 signal_id 必须保持 ext:<日>:<单号> 占位键, got %q", o.SignalID)
	}
	// ② 战法归因：dragon → 龙头·买入 / buy_strategy
	if o.SignalKind != "buy_strategy" || o.SignalLabel != "龙头·买入" {
		t.Fatalf("战法归因不对: kind=%q label=%q", o.SignalKind, o.SignalLabel)
	}
	// ③ 信号价 + 来源 exact
	if o.SignalPrice != 12.34 || o.SignalPriceSource != "exact" {
		t.Fatalf("信号价/来源不对: price=%v source=%q", o.SignalPrice, o.SignalPriceSource)
	}

	// ④ 后续状态回报（无 remark / 无 signal_price）推进状态，signal_* 不得被清空
	postCarrierReport(t, s, `{"type":"order","order_id":"7701","code":"000034.SZ","side":"买入",`+
		`"status":"已成","price":12.4,"qty":900,"created_at":"2026-12-15 09:35:00",`+
		`"at":"2026-12-15T09:36:00+08:00"}`)
	orders, err = db.RealOrdersForUser(reportTestUser)
	if err != nil {
		t.Fatalf("RealOrdersForUser: %v", err)
	}
	o = orders[0]
	if o.Status != "已成" {
		t.Fatalf("状态应推进为已成, got %q", o.Status)
	}
	if o.SignalPrice != 12.34 || o.SignalPriceSource != "exact" ||
		o.SignalLabel != "龙头·买入" || o.SignalKind != "buy_strategy" {
		t.Fatalf("状态推进不得清空 signal_*: %+v", o)
	}
}

// TestOrderReportSignalAttributionCases 备注缺省 / T 腿 / 卖出方向的归因边界。
func TestOrderReportSignalAttributionCases(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantID    string
		wantLabel string
		wantKind  string
		wantPrice float64
		wantSrc   string
	}{
		{
			name: "无备注无信号价：留空不猜，来源 missing",
			body: `{"type":"order","order_id":"8001","code":"600519.SH","side":"买入",` +
				`"status":"已报","price":10,"qty":100,"created_at":"2026-12-15 09:40:00",` +
				`"at":"2026-12-15T09:40:00+08:00"}`,
			wantID: "ext:20261215:8001", wantLabel: "", wantKind: "", wantPrice: 0, wantSrc: "missing",
		},
		{
			name: "T 买入腿短码 TB：t_buy + 做T买入腿",
			body: `{"type":"order","order_id":"8002","code":"600519.SH","side":"买入",` +
				`"status":"已报","price":10,"qty":100,"created_at":"2026-12-15 09:41:00",` +
				`"remark":"v24-20261215-TB600519","signal_price":9.98,"at":"2026-12-15T09:41:00+08:00"}`,
			wantID: "ext:20261215:8002", wantLabel: "做T买入腿", wantKind: "t_buy", wantPrice: 9.98, wantSrc: "exact",
		},
		{
			name: "T 卖出腿短码 TS：t_sell + 做T卖出腿",
			body: `{"type":"order","order_id":"8003","code":"600519.SH","side":"卖出",` +
				`"status":"已报","price":10,"qty":100,"created_at":"2026-12-15 09:42:00",` +
				`"remark":"v24-20261215-TS600519","at":"2026-12-15T09:42:00+08:00"}`,
			wantID: "ext:20261215:8003", wantLabel: "做T卖出腿", wantKind: "t_sell", wantPrice: 0, wantSrc: "missing",
		},
		{
			name: "战法短码卖出方向：不归因（留空）",
			body: `{"type":"order","order_id":"8004","code":"600519.SH","side":"卖出",` +
				`"status":"已报","price":10,"qty":100,"created_at":"2026-12-15 09:43:00",` +
				`"remark":"v24-20261215-D600519","at":"2026-12-15T09:43:00+08:00"}`,
			wantID: "ext:20261215:8004", wantLabel: "", wantKind: "", wantPrice: 0, wantSrc: "missing",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, db, _ := newTestResearchServer(t)
			postCarrierReport(t, s, tc.body)
			orders, err := db.RealOrdersForUser(reportTestUser)
			if err != nil {
				t.Fatalf("RealOrdersForUser: %v", err)
			}
			if len(orders) != 1 {
				t.Fatalf("应落 1 行, got %d", len(orders))
			}
			o := orders[0]
			if o.SignalID != tc.wantID {
				t.Fatalf("signal_id=%q want %q", o.SignalID, tc.wantID)
			}
			if o.SignalLabel != tc.wantLabel || o.SignalKind != tc.wantKind {
				t.Fatalf("label=%q kind=%q want %q/%q", o.SignalLabel, o.SignalKind, tc.wantLabel, tc.wantKind)
			}
			if o.SignalPrice != tc.wantPrice || o.SignalPriceSource != tc.wantSrc {
				t.Fatalf("price=%v src=%q want %v/%q", o.SignalPrice, o.SignalPriceSource, tc.wantPrice, tc.wantSrc)
			}
		})
	}
}

// TestOrderReportSignalAttributionNeverRewritesSignalID 负锁：带业务 signal_id 的回报
// 不得被战法归因改写（委托行的 signal_id 仍原样保留）。
func TestOrderReportSignalAttributionNeverRewritesSignalID(t *testing.T) {
	s, db, _ := newTestResearchServer(t)
	sid := "buy:000034:dragon:20261215"
	postCarrierReport(t, s, `{"type":"order","order_id":"8101","signal_id":"`+sid+`",`+
		`"code":"000034.SZ","side":"买入","status":"已报","price":12.4,"qty":900,`+
		`"created_at":"2026-12-15 09:45:00","remark":"v24-20261215-D000034",`+
		`"at":"2026-12-15T09:45:00+08:00"}`)
	orders, err := db.RealOrdersForUser(reportTestUser)
	if err != nil || len(orders) != 1 {
		t.Fatalf("读委托失败: err=%v n=%d", err, len(orders))
	}
	if orders[0].SignalID != sid {
		t.Fatalf("带业务 signal_id 的委托行被改写: got %q want %q", orders[0].SignalID, sid)
	}
	if !strings.HasPrefix(orders[0].SignalID, "buy:") {
		t.Fatalf("业务 signal_id 前缀不应变化: %q", orders[0].SignalID)
	}
}
