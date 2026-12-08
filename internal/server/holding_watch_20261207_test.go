// holding_watch_20261207_test.go — §HUANGTAI P4（2026-12-07）持仓观测证据链行为锁。
//
// 三条断言：① 信封十枚新键真被 Go 接住；② 同一 (user, code, ts) 幂等；
// ③ 没有 box_key 的账号被 200+discarded 丢弃（不 400，避免盒子重试风暴）。
// 观测腿只落 holding_watch_ticks，不动持仓/资金/委托，这里也用账本行数反向证明。
package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"quant-trading-v2/internal/auth"
)

func watchEventBody(t *testing.T) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"type": "holdings_watch", "user_id": reportTestUser,
		"code": "000995.SZ", "ts": "2026-12-07T09:35:00+08:00",
		"last": 16.53, "vwap": 16.60, "day_high": 17.30, "day_low": 16.50,
		"cost": 16.6934375, "line_tp": 16.608, "line_sl": 15.52,
		"qty": 1000, "confirm_state": "fill", "price_source": "fill",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return body
}

func postWatch(t *testing.T, s *Server, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/qmt/report", bytes.NewReader(body))
	rr := httptest.NewRecorder()
	s.handleQMTReport(rr, withReportUser(req))
	return rr
}

func TestHoldingsWatchEnvelopeDecodesAllFields(t *testing.T) {
	var ev qmtReportEvent
	if err := json.Unmarshal(watchEventBody(t), &ev); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if ev.Code != "000995.SZ" || ev.Ts == "" || ev.Last != 16.53 || ev.Vwap != 16.60 ||
		ev.DayHigh != 17.30 || ev.DayLow != 16.50 || ev.Cost != 16.6934375 ||
		ev.LineTP != 16.608 || ev.LineSL != 15.52 || ev.Qty != 1000 ||
		ev.ConfirmState != "fill" || ev.PriceSource != "fill" {
		t.Fatalf("观测信封字段被静默丢弃：%+v", ev)
	}
}

// 同一 box_key 的重复上报必须幂等：第二次同键同内容不得追加第二行观测。
// English: re-posting with the same box key must stay idempotent (no duplicate rows).
func TestHoldingsWatchReportIdempotentWithBoxKey(t *testing.T) {
	s, db, dir := newTestResearchServer(t)
	s.auth = auth.NewManager(dir)
	writeBoxKey(t, dir, reportTestUser, map[string]any{
		"uid": reportTestUser, "key_id": "watch-key", "allocated_at": "2026-12-07T09:00:00Z",
	})
	body := watchEventBody(t)
	first := postWatch(t, s, body)
	if first.Code != http.StatusOK {
		t.Fatalf("first HTTP %d: %s", first.Code, first.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(first.Body.Bytes(), &out); err != nil || out["written"] != float64(1) {
		t.Fatalf("first response: %s", first.Body.String())
	}
	second := postWatch(t, s, body)
	if second.Code != http.StatusOK {
		t.Fatalf("second HTTP %d: %s", second.Code, second.Body.String())
	}
	if err := json.Unmarshal(second.Body.Bytes(), &out); err != nil || out["written"] != float64(0) {
		t.Fatalf("duplicate must be idempotent: %s", second.Body.String())
	}
	rows, err := db.HoldingWatchTicksForUser(reportTestUser, "000995.SZ", 10)
	if err != nil || len(rows) != 1 || rows[0].PriceSource != "fill" || rows[0].LineTP != 16.608 {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}
	// 观测腿不许碰持仓/资金账本。
	if held, err := db.RealPositionsForUser(reportTestUser); err != nil || len(held) != 0 {
		t.Fatalf("observation leg touched positions: n=%d err=%v", len(held), err)
	}
}

func TestHoldingsWatchReportWithoutBoxKeyDiscarded(t *testing.T) {
	s, db, _ := newTestResearchServer(t)
	s.auth = auth.NewManager(t.TempDir()) // 没有 box_key.json：默认未分配
	rr := postWatch(t, s, watchEventBody(t))
	if rr.Code != http.StatusOK {
		t.Fatalf("no-key must be 200+discarded, got %d: %s", rr.Code, rr.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil || out["discarded"] != float64(1) {
		t.Fatalf("no-key response: %s", rr.Body.String())
	}
	rows, err := db.HoldingWatchTicksForUser(reportTestUser, "", 10)
	if err != nil || len(rows) != 0 {
		t.Fatalf("no-key rows must be empty: %+v err=%v", rows, err)
	}
}
