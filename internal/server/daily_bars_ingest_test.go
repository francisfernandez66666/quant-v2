// daily_bars_ingest_test.go — §DAILY-BARS-BOX（2026-12-28）Go 摄入腿行为锁。
//
// 覆盖：
//  1. parseDailyBarsEvent 格式校验（basis/volume_unit/source/rows_count/row_basis/
//     row_volume_unit/code/day/number/price/range/negative/duplicate_row）与业务丢弃
//     （future_day/stale_day，整条丢弃不部分落库）；
//  2. 走真实 handleQMTReport 落 box_daily_bars（主键幂等、qmt/hithink 分行共存）；
//  3. 未分配盒子 key 200 discarded no_box_key + CARRIER_REPORT_NO_KEY；格式非法 400；
//     业务过旧/未来日 200 discarded；body user_id 一概不信；
//  4. daily_ingest_state.json 原子写 0600、按 source 分桶且只按钥匙 uid 记观测；
//     损坏状态文件自动复位；不写 live.db（实盘账本库）。
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/store"
)

func dailyBarRowForTest(code, day string, close float64) dailyBarsRow {
	return dailyBarsRow{
		Code: code, Day: day, Basis: "front", VolumeUnit: "share",
		Open: 10, High: 11, Low: 9.5, Close: close,
		Volume: 1000, Amount: 10000,
	}
}

func dailyEventForTest(code, day string) qmtReportEvent {
	return qmtReportEvent{
		Basis: "front", VolumeUnit: "share", Source: "qmt",
		Rows: []dailyBarsRow{dailyBarRowForTest(code, day, 10.5)},
	}
}

func TestParseDailyBarsEventValidation(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, cntime.Loc)
	day := "20261225"

	// 覆盖 parseDailyBarsEvent 的非法字段与业务过期分支，确保坏事件整条丢弃、不部分落库。
	cases := []struct {
		name string
		mut  func(ev *qmtReportEvent)
		why  string
	}{
		{"basis", func(ev *qmtReportEvent) { ev.Basis = "back" }, "basis"},
		{"volume-unit", func(ev *qmtReportEvent) { ev.VolumeUnit = "lot" }, "volume_unit"},
		{"source", func(ev *qmtReportEvent) { ev.Source = "sina" }, "source"},
		{"source-hithink", func(ev *qmtReportEvent) { ev.Source = "hithink" }, "source"},
		{"empty-rows", func(ev *qmtReportEvent) { ev.Rows = nil }, "rows_count"},
		{"row-basis", func(ev *qmtReportEvent) { ev.Rows[0].Basis = "back" }, "row_basis"},
		{"row-volume-unit", func(ev *qmtReportEvent) { ev.Rows[0].VolumeUnit = "lot" }, "row_volume_unit"},
		{"row-code", func(ev *qmtReportEvent) { ev.Rows[0].Code = "600000" }, "code"},
		{"row-day", func(ev *qmtReportEvent) { ev.Rows[0].Day = "2026-12-25" }, "day"},
		{"row-day-calendar", func(ev *qmtReportEvent) { ev.Rows[0].Day = "20260230" }, "day"},
		{"number-nan", func(ev *qmtReportEvent) { ev.Rows[0].Open = math.NaN() }, "number"},
		{"price", func(ev *qmtReportEvent) { ev.Rows[0].Low = 0 }, "price"},
		{"range-high-below-open", func(ev *qmtReportEvent) { ev.Rows[0].High = 9.6 }, "range"},
		{"range-low-above-close", func(ev *qmtReportEvent) { ev.Rows[0].Low = 10.9 }, "range"},
		{"negative-volume", func(ev *qmtReportEvent) { ev.Rows[0].Volume = -1 }, "negative"},
		{"negative-amount", func(ev *qmtReportEvent) { ev.Rows[0].Amount = -1 }, "negative"},
		{"duplicate-row", func(ev *qmtReportEvent) { ev.Rows = append(ev.Rows, ev.Rows[0]) }, "duplicate_row"},
	}
	for _, tc := range cases {
		ev := dailyEventForTest("600000.SH", day)
		tc.mut(&ev)
		if _, why, disc := parseDailyBarsEvent(ev, now); why != tc.why || disc != "" {
			t.Errorf("%s 应 format=%q，got format=%q discard=%q", tc.name, tc.why, why, disc)
		}
	}

	// >256 行整条 400 rows_count。
	evMany := dailyEventForTest("600000.SH", day)
	evMany.Rows = nil
	for i := 0; i < 257; i++ {
		d := time.Date(2026, 1, 1, 0, 0, 0, 0, cntime.Loc).AddDate(0, 0, i).Format("20060102")
		evMany.Rows = append(evMany.Rows, dailyBarRowForTest("600000.SH", d, 10.5))
	}
	if _, why, _ := parseDailyBarsEvent(evMany, now); why != "rows_count" {
		t.Fatalf("257 行应 400 rows_count，got %q", why)
	}

	// 合法事件：source 写入每行，字段归一。
	okEv := dailyEventForTest("000521.SZ", day)
	okEv.Rows = append(okEv.Rows, dailyBarRowForTest("600000.SH", "20261224", 10.8))
	okEv.Source = "baostock"
	got, why, disc := parseDailyBarsEvent(okEv, now)
	if why != "" || disc != "" || len(got) != 2 {
		t.Fatalf("合法事件应通过: why=%q disc=%q n=%d", why, disc, len(got))
	}
	if got[0].TsCode != "000521.SZ" || got[0].Source != "baostock" ||
		got[0].TradeDate != day || got[0].Basis != "front" || got[0].VolumeUnit != "share" ||
		got[0].Vol != 1000 || got[0].Amount != 10000 || got[0].Close != 10.5 {
		t.Fatalf("归一字段不符: %+v", got[0])
	}

	// 未来日 200 discarded future_day（整条丢弃，不部分落库）。
	future := dailyEventForTest("600000.SH", "20261229")
	if bars, why, disc := parseDailyBarsEvent(future, now); why != "" || disc != "future_day" || len(bars) != 0 {
		t.Fatalf("未来日应 200 discarded future_day: why=%q disc=%q n=%d", why, disc, len(bars))
	}
	// 过旧日 >400 天 200 discarded stale_day。
	stale := dailyEventForTest("600000.SH", "20250101")
	if bars, why, disc := parseDailyBarsEvent(stale, now); why != "" || disc != "stale_day" || len(bars) != 0 {
		t.Fatalf("超龄日应 200 discarded stale_day: why=%q disc=%q n=%d", why, disc, len(bars))
	}
	// 混合合法日 + 未来日：整条丢弃（fail-closed）。
	mixed := dailyEventForTest("600000.SH", day)
	mixed.Rows = append(mixed.Rows, dailyBarRowForTest("000521.SZ", "20261229", 10.5))
	if bars, why, disc := parseDailyBarsEvent(mixed, now); why != "" || disc != "future_day" || len(bars) != 0 {
		t.Fatalf("混未来日应整条丢弃: why=%q disc=%q n=%d", why, disc, len(bars))
	}
}

// 以真实鉴权会话向报告入口投递 daily_bars 事件；u_nokey 场景用于验证来源钥匙归属不信任 body.user_id。
func dailyBarsPostReport(t *testing.T, s *Server, uid string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	if s.auth != nil && uid != "u_nokey" {
		path := filepath.Join(s.auth.DataDir(), "accounts", uid, "box_key.json")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		key := []byte(`{"uid":"` + uid + `","key_id":"k-test","allocated_at":"2026-12-07T10:00:00Z"}`)
		if err := os.WriteFile(path, key, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/qmt/report", bytes.NewReader(raw))
	r = r.WithContext(context.WithValue(r.Context(), ctxUserKey{}, &auth.User{ID: uid}))
	rec := httptest.NewRecorder()
	s.handleQMTReport(rec, r)
	return rec
}

func dailyBody(code, day, source string) map[string]any {
	return map[string]any{
		"type": "daily_bars", "user_id": "u_intruder", "source": source,
		"basis": "front", "volume_unit": "share", "strategy_version": "vtest",
		"rows": []map[string]any{{
			"code": code, "day": day, "basis": "front", "volume_unit": "share",
			"open": 10.0, "high": 11.0, "low": 9.5, "close": 10.5,
			"volume": 1000.0, "amount": 10000.0,
		}},
	}
}

// TestDailyBarsReportEndpoint 验证 daily_bars 上报落库、幂等、来源分行与归属校验。
func TestDailyBarsReportEndpoint(t *testing.T) {
	s, liveDB := newCarrierShadowServer(t)
	researchDB, err := store.Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatalf("open research db: %v", err)
	}
	t.Cleanup(func() { researchDB.Close() })
	s.researchDB = researchDB
	now := cntime.Now()
	day := now.In(cntime.Loc).Format("20060102")
	body := dailyBody("000521.SZ", day, "qmt")

	var logBuf bytes.Buffer
	oldLogWriter := log.Writer()
	log.SetOutput(&logBuf)
	rec := dailyBarsPostReport(t, s, "u_box", body)
	log.SetOutput(oldLogWriter)
	if rec.Code != http.StatusOK {
		t.Fatalf("合法 daily_bars 应 200，got %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"written":1`) ||
		!strings.Contains(rec.Body.String(), `"bars":1`) {
		t.Fatalf("响应应带 written/bars: %s", rec.Body.String())
	}
	if !strings.Contains(logBuf.String(), "DAILY_INGEST uid=u_box source=qmt") {
		t.Fatalf("应打按 source 分桶的 DAILY_INGEST 日志: %s", logBuf.String())
	}
	stored, err := researchDB.BoxDailyBarsByCode("000521.SZ", "front", "share", "", 0)
	if err != nil {
		t.Fatalf("读回 box_daily_bars: %v", err)
	}
	if len(stored) != 1 || stored[0].TradeDate != day || stored[0].Source != "qmt" ||
		stored[0].BoxUID != "u_box" || stored[0].Close != 10.5 || stored[0].Vol != 1000 {
		t.Fatalf("落库行不符: %+v", stored)
	}
	// 幂等重放不增行。
	rec2 := dailyBarsPostReport(t, s, "u_box", body)
	if rec2.Code != http.StatusOK {
		t.Fatalf("幂等重放应 200，got %d body=%s", rec2.Code, rec2.Body.String())
	}
	if again, _ := researchDB.BoxDailyBarsByCode("000521.SZ", "front", "share", "", 0); len(again) != 1 {
		t.Fatalf("幂等重放不应增行，got %d", len(again))
	}
	// D9：hithink 事件按非法 source 走 400 死信，不写库。
	hitBody := dailyBody("000521.SZ", day, "hithink")
	recHit := dailyBarsPostReport(t, s, "u_box", hitBody)
	if recHit.Code != http.StatusBadRequest ||
		!strings.Contains(recHit.Body.String(), "daily_bars invalid: source") {
		t.Fatalf("hithink 事件应 400 daily_bars invalid: source，got %d %s",
			recHit.Code, recHit.Body.String())
	}
	if got, _ := researchDB.BoxDailyBarsByCode("000521.SZ", "front", "share", "", 0); len(got) != 1 {
		t.Fatalf("hithink 事件不应写库，got %d", len(got))
	}
	// 异源同日（baostock）：分行共存，不覆盖 qmt，且 qmt 排序在前。
	bsBody := dailyBody("000521.SZ", day, "baostock")
	bsBody["rows"].([]map[string]any)[0]["close"] = 10.9
	recBS := dailyBarsPostReport(t, s, "u_box", bsBody)
	if recBS.Code != http.StatusOK || !strings.Contains(recBS.Body.String(), `"written":1`) {
		t.Fatalf("baostock 事件应 200，got %d %s", recBS.Code, recBS.Body.String())
	}
	both, _ := researchDB.BoxDailyBarsByCode("000521.SZ", "front", "share", "", 0)
	if len(both) != 2 || both[0].Source != "qmt" || both[0].Close != 10.5 ||
		both[1].Source != "baostock" || both[1].Close != 10.9 {
		t.Fatalf("qmt/baostock 应分行共存且 qmt 优先: %+v", both)
	}

	// 状态文件：按 source 分桶、只按钥匙 uid 记账、0600 权限、不含 body user_id。
	statePath := filepath.Join(s.cacheDir, dailyBarsStateName)
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("daily_ingest_state 未写入: %v", err)
	}
	info, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("状态文件权限应 0600，got %v", info.Mode().Perm())
	}
	if strings.Contains(string(raw), "u_intruder") {
		t.Errorf("body 自报 user_id 不应写入状态文件: %s", raw)
	}
	var state map[string]map[string]dailyIngestDay
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("状态文件损坏: %v", err)
	}
	for _, src := range []string{"qmt", "baostock"} {
		entry, ok := state[src][day]
		if !ok {
			t.Fatalf("状态文件应按 source=%s/day 分桶: %+v", src, state)
		}
		if entry.Source != src {
			t.Fatalf("entry.Source 不符: %+v", entry)
		}
		if _, ok := entry.Boxes["u_box"]; !ok {
			t.Fatalf("状态文件应按钥匙 uid 记账: %+v", entry)
		}
	}

	// 未分配盒子 key：200 discarded no_box_key，不落库不写状态、不写 body user_id。
	recNoKey := dailyBarsPostReport(t, s, "u_nokey", dailyBody("000522.SZ", day, "qmt"))
	if recNoKey.Code != http.StatusOK ||
		!strings.Contains(recNoKey.Body.String(), `"discarded":1`) ||
		!strings.Contains(recNoKey.Body.String(), "no_box_key") {
		t.Fatalf("无 key 应 200 discarded no_box_key，got %d %s", recNoKey.Code, recNoKey.Body.String())
	}
	if got, _ := researchDB.BoxDailyBarsByCode("000522.SZ", "front", "share", "", 0); len(got) != 0 {
		t.Fatalf("无 key 不应落库，got %d", len(got))
	}
	if rawNoKey, _ := os.ReadFile(statePath); strings.Contains(string(rawNoKey), "u_nokey") {
		t.Errorf("无 key 不应写状态: %s", rawNoKey)
	}

	// 格式非法：400 且不落库。
	bad := dailyBody("000523.SZ", day, "qmt")
	bad["source"] = "sina"
	recBad := dailyBarsPostReport(t, s, "u_box", bad)
	if recBad.Code != http.StatusBadRequest ||
		!strings.Contains(recBad.Body.String(), "daily_bars invalid: source") {
		t.Fatalf("非法 source 应 400: got %d %s", recBad.Code, recBad.Body.String())
	}
	if got, _ := researchDB.BoxDailyBarsByCode("000523.SZ", "front", "share", "", 0); len(got) != 0 {
		t.Fatalf("格式非法事件不应落库，got %d", len(got))
	}

	// 业务时间范围外（未来日）：200 discarded future_day，不落库。
	tomorrow := now.In(cntime.Loc).AddDate(0, 0, 1).Format("20060102")
	recFuture := dailyBarsPostReport(t, s, "u_box", dailyBody("000524.SZ", tomorrow, "qmt"))
	if recFuture.Code != http.StatusOK || !strings.Contains(recFuture.Body.String(), "future_day") {
		t.Fatalf("未来日应 200 discarded future_day: got %d %s", recFuture.Code, recFuture.Body.String())
	}
	if got, _ := researchDB.BoxDailyBarsByCode("000524.SZ", "front", "share", "", 0); len(got) != 0 {
		t.Fatalf("未来日不应落库，got %d", len(got))
	}

	// 损坏状态文件：下次写入自动复位不阻塞。
	if err := os.WriteFile(statePath, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	recReset := dailyBarsPostReport(t, s, "u_box", dailyBody("600000.SH", "20261224", "qmt"))
	if recReset.Code != http.StatusOK || !strings.Contains(recReset.Body.String(), `"written":1`) {
		t.Fatalf("损坏状态文件不应阻塞写入: got %d %s", recReset.Code, recReset.Body.String())
	}
	rawReset, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(rawReset) {
		t.Fatalf("复位后状态文件应为合法 JSON: %s", rawReset)
	}

	// 不碰 live.db（实盘账本库）。
	if got, _ := liveDB.BoxDailyBarsByCode("000521.SZ", "front", "share", "", 0); len(got) != 0 {
		t.Fatalf("box_daily_bars 不得写入 live.db，got %d", len(got))
	}
}
