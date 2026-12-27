// minute_bars_ingest_test.go — §MINUTE-K-BOX（2026-12-22 P4）Go 摄入腿行为锁。
//
// 覆盖：
//  1. parseMinuteBarsEvent 格式/范围/重复校验（scale=5、行<=64、bars<=48、
//     事件总 bars<=3072、HH:MM 5m 交易时段网格、价格区间约束、非数值/字符串拒绝）；
//  2. 未来日/过旧日 200 discarded；格式非法 400；未分配盒子 key 200 discarded；
//  3. 走真实 handleQMTReport 落 minute_klines（主键幂等），不碰账本/持仓；
//  4. minute_ingest_state.json 原子写 0600，只按钥匙 uid 记观测统计，body user_id 不入盘。
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

// minuteJSONBars 构造 n 根测试用 5m bar 的 JSON 行。
func minuteJSONBars(n int) [][]json.RawMessage {
	out := make([][]json.RawMessage, 0, n)
	for i := 0; i < n && i < 48; i++ {
		morning := i < 24
		var minute int
		if morning {
			minute = 575 + i*5
		} else {
			minute = 785 + (i-24)*5
		}
		hh, mm := minute/60, minute%60
		label, _ := json.Marshal(fmt.Sprintf("%02d:%02d", hh, mm))
		vals := []any{10.0 + float64(i)*0.01, 10.15 + float64(i)*0.01,
			9.85 + float64(i)*0.01, 10.02 + float64(i)*0.01, 100 + i, 1000 + i}
		raw := []json.RawMessage{label}
		for _, v := range vals {
			b, _ := json.Marshal(v)
			raw = append(raw, b)
		}
		out = append(out, raw)
	}
	return out
}

func dayDashForTest(day string) string {
	return day[:4] + "-" + day[4:6] + "-" + day[6:8]
}

func minuteEventForTest(code, day string, bars [][]json.RawMessage) qmtReportEvent {
	return qmtReportEvent{
		Scale: 5,
		Rows:  []minuteBarsRow{{Code: code, Day: day, Bars: bars}},
	}
}

func TestParseMinuteBarsEventValidation(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, cntime.Loc)
	day := "20261222"
	bars := minuteJSONBars(2)

	badScale := minuteEventForTest("000521.SZ", day, bars)
	badScale.Scale = 1
	if _, why, _ := parseMinuteBarsEvent(badScale, now); why != "scale_not_5" {
		t.Fatalf("scale 非 5 应 400 scale_not_5，got %q", why)
	}
	if _, why, _ := parseMinuteBarsEvent(qmtReportEvent{Scale: 5}, now); why != "rows_count" {
		t.Fatalf("空 rows 应 400 rows_count，got %q", why)
	}
	tooManyRows := minuteEventForTest("000521.SZ", day, bars)
	row := tooManyRows.Rows[0]
	for i := 1; i < 65; i++ {
		tooManyRows.Rows = append(tooManyRows.Rows, row)
	}
	if _, why, _ := parseMinuteBarsEvent(tooManyRows, now); why != "rows_count" {
		t.Fatalf(">64 行应 400 rows_count，got %q", why)
	}
	if _, why, _ := parseMinuteBarsEvent(minuteEventForTest("000521", day, bars), now); why != "code" {
		t.Fatalf("非法代码应 400 code，got %q", why)
	}
	if _, why, _ := parseMinuteBarsEvent(minuteEventForTest("000521.SZ", "2026-12-22", bars), now); why != "day" {
		t.Fatalf("非法日期应 400 day，got %q", why)
	}
	over := minuteJSONBars(48)
	over = append(over, over[0])
	if _, why, _ := parseMinuteBarsEvent(minuteEventForTest("000521.SZ", day, over), now); why != "bars_count" {
		t.Fatalf(">48 根应 400 bars_count，got %q", why)
	}
	one := func(values ...any) [][]json.RawMessage {
		raw := make([]json.RawMessage, 0, len(values))
		for _, v := range values {
			b, _ := json.Marshal(v)
			raw = append(raw, b)
		}
		return [][]json.RawMessage{raw}
	}
	cases := []struct {
		name string
		bars [][]json.RawMessage
		why  string
	}{
		{"off-grid", one("09:36", 10.0, 10.05, 9.95, 10.02, 100, 1000), "bar_time"},
		{"lunch", one("11:35", 10.0, 10.05, 9.95, 10.02, 100, 1000), "bar_time"},
		{"after-close", one("15:05", 10.0, 10.05, 9.95, 10.02, 100, 1000), "bar_time"},
		{"bad-format", one("9:35", 10.0, 10.05, 9.95, 10.02, 100, 1000), "bar_time"},
		{"shape", one("09:35", 10.0, 10.05, 9.95, 10.02, 100), "bar_shape"},
		{"string-number", one("09:35", "10.0", 10.05, 9.95, 10.02, 100, 1000), "bar_number"},
		{"null-number", one("09:35", nil, 10.05, 9.95, 10.02, 100, 1000), "bar_number"},
		{"non-positive-price", one("09:35", 0.0, 10.05, 9.95, 10.02, 100, 1000), "bar_price"},
		{"high-below-open", one("09:35", 10.0, 9.90, 9.95, 10.02, 100, 1000), "bar_range"},
		{"low-above-close", one("09:35", 10.0, 10.05, 10.01, 10.02, 100, 1000), "bar_range"},
		{"negative-volume", one("09:35", 10.0, 10.05, 9.95, 10.02, -1, 1000), "bar_negative"},
		{"negative-amount", one("09:35", 10.0, 10.05, 9.95, 10.02, 100, -1), "bar_negative"},
	}
	for _, tc := range cases {
		if _, why, _ := parseMinuteBarsEvent(minuteEventForTest("000521.SZ", day, tc.bars), now); why != tc.why {
			t.Errorf("%s 应 400 %s，got %q", tc.name, tc.why, why)
		}
	}
	// 重复 bar 拒收。
	dup := minuteJSONBars(2)
	dup[1] = dup[0]
	if _, why, _ := parseMinuteBarsEvent(minuteEventForTest("000521.SZ", day, dup), now); why != "duplicate_bar" {
		t.Fatalf("重复 bar 应 400 duplicate_bar，got %q", why)
	}
	// 合法 48 根通过；多日混合时未来/过旧日 200 discarded。
	okEvent := minuteEventForTest("000521.SZ", day, minuteJSONBars(48))
	if got, why, disc := parseMinuteBarsEvent(okEvent, now); why != "" || disc != "" || len(got) != 48 {
		t.Fatalf("48 根合法应通过：why=%q disc=%q n=%d", why, disc, len(got))
	}
	if got, why, disc := parseMinuteBarsEvent(minuteEventForTest("000521.SZ", day, minuteJSONBars(48)), now); why != "" || disc != "" || got[0].Ts != "2026-12-22 09:35:00" {
		t.Fatalf("首根时间戳应为 %s 09:35:00，got %+v why=%q disc=%q", day, got[0], why, disc)
	}
	if got, why, disc := parseMinuteBarsEvent(minuteEventForTest("000521.SZ", day, minuteJSONBars(48)), now); len(got) != 48 || got[47].Ts != "2026-12-22 15:00:00" {
		t.Fatalf("末根应为 %s 15:00:00，got %+v why=%q disc=%q", day, got[47], why, disc)
	}
	future := minuteEventForTest("000521.SZ", "20261223", bars)
	if _, why, disc := parseMinuteBarsEvent(future, now); why != "" || disc != "future_day" {
		t.Fatalf("未来日应 200 discarded future_day: why=%q disc=%q", why, disc)
	}
	stale := minuteEventForTest("000521.SZ", "20261001", bars)
	if _, why, disc := parseMinuteBarsEvent(stale, now); why != "" || disc != "stale_day" {
		t.Fatalf("超龄日应 200 discarded stale_day: why=%q disc=%q", why, disc)
	}
	// 同一事件里存在合法日行 + 未来日行：整条 200 discarded（fail-closed，不部分落库）。
	mixed := minuteEventForTest("000521.SZ", day, bars)
	mixed.Rows = append(mixed.Rows, minuteBarsRow{Code: "600000.SH", Day: "20261223", Bars: bars})
	if got, why, disc := parseMinuteBarsEvent(mixed, now); why != "" || disc != "future_day" || len(got) != 0 {
		t.Fatalf("混未来日事件应整条丢弃: why=%q disc=%q n=%d", why, disc, len(got))
	}
}

func TestParseMinuteBarsEventTotalBarsCap(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, cntime.Loc)
	row := minuteBarsRow{Code: "000521.SZ", Day: "20261222", Bars: minuteJSONBars(48)}
	ev := qmtReportEvent{Scale: 5}
	for i := 0; i < 64; i++ {
		ev.Rows = append(ev.Rows, row)
	}
	if _, why, _ := parseMinuteBarsEvent(ev, now); why != "" {
		t.Fatalf("64*48 恰在 3072 上限内应通过，got %q", why)
	}
	// 65 行先撞 rows_count（行上限 64 × 每行 48 = 3072，event_bars_count 为对称护栏）。
	ev.Rows = append(ev.Rows, row)
	if _, why, _ := parseMinuteBarsEvent(ev, now); why != "rows_count" {
		t.Fatalf("65 行应 400 rows_count，got %q", why)
	}
}

// minuteBarsPostReport 向 /api/qmt/report 提交 minute_bars 事件并返回响应。
func minuteBarsPostReport(t *testing.T, s *Server, uid string, body map[string]any) *httptest.ResponseRecorder {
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

// TestMinuteBarsReportEndpoint 验证 minute_bars 上报落库、幂等与归属校验。
func TestMinuteBarsReportEndpoint(t *testing.T) {
	s, liveDB := newCarrierShadowServer(t)
	// §MINUTE-K-BOX（2026-12-22 复核）：minute_klines 必须落研究库（trading.db），
	// 不得落入 outer realDB() 所用的 live.db；显式分开两库证明路由。
	researchDB, err := store.Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatalf("open research db: %v", err)
	}
	t.Cleanup(func() { researchDB.Close() })
	s.researchDB = researchDB
	db := researchDB
	now := cntime.Now()
	day := now.In(cntime.Loc).Format("20060102")
	var bars [][]any
	labels := []string{"09:35", "09:40"}
	for i, hhmm := range labels {
		bars = append(bars, []any{hhmm, 10.0 + float64(i)*0.01, 10.05, 9.95, 10.02, 100, 1000})
	}
	body := map[string]any{
		"type": "minute_bars", "user_id": "u_intruder", "scale": 5,
		"strategy_version": "vtest",
		"rows": []map[string]any{{
			"code": "000521.SZ", "day": day, "bars": bars,
		}},
	}
	rec := minuteBarsPostReport(t, s, "u_box", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("合法 minute_bars 应 200，got %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"written"`) {
		t.Fatalf("响应应带 written: %s", rec.Body.String())
	}
	stored, err := db.MinuteBarsByDay("000521.SZ", 5, day)
	if err != nil {
		t.Fatalf("读回 minute_klines: %v", err)
	}
	if len(stored) != 2 || stored[0].Ts != dayDashForTest(day)+" 09:35:00" || stored[1].Ts != dayDashForTest(day)+" 09:40:00" {
		t.Fatalf("落库行不符: %+v", stored)
	}
	// 幂等重放不报错且不增行。
	rec2 := minuteBarsPostReport(t, s, "u_box", body)
	if rec2.Code != http.StatusOK {
		t.Fatalf("幂等重放应 200，got %d body=%s", rec2.Code, rec2.Body.String())
	}
	stored2, _ := db.MinuteBarsByDay("000521.SZ", 5, day)
	if len(stored2) != 2 {
		t.Fatalf("幂等重放不应增行，got %d", len(stored2))
	}
	// 状态文件按钥匙 uid 归并，且不含自报 user_id。
	statePath := filepath.Join(s.cacheDir, minuteBarsStateName)
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("minute_ingest_state 未写入: %v", err)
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
	var state map[string]minuteIngestDay
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("状态文件损坏: %v", err)
	}
	if _, ok := state[day].Boxes["u_box"]; !ok {
		t.Errorf("状态文件应按钥匙 uid 记账，got %+v", state)
	}
	// 缺 box key 的账号：200 discarded no_box_key，不落库不写状态。
	recNoKey := minuteBarsPostReport(t, s, "u_nokey", map[string]any{
		"type": "minute_bars", "scale": 5,
		"rows": []map[string]any{{"code": "000522.SZ", "day": day, "bars": bars}},
	})
	if recNoKey.Code != http.StatusOK || !strings.Contains(recNoKey.Body.String(), "no_box_key") {
		t.Fatalf("无 key 应 200 discarded no_box_key，got %d %s", recNoKey.Code, recNoKey.Body.String())
	}
	if got, _ := db.MinuteBarsByDay("000522.SZ", 5, day); len(got) != 0 {
		t.Fatalf("无 key 不应落库，got %d", len(got))
	}
	if got, _ := liveDB.MinuteBarsByDay("000521.SZ", 5, day); len(got) != 0 {
		t.Fatalf("minute_klines 不得写入 live.db（实盘账本库），got %d", len(got))
	}
	if rawNoKey, _ := os.ReadFile(statePath); strings.Contains(string(rawNoKey), "u_nokey") {
		t.Errorf("无 key 不应写状态: %s", rawNoKey)
	}
	// 格式非法 400；含坏行整条 400 不落任何一条（事务性）。
	bad := minuteBarsPostReport(t, s, "u_box", map[string]any{
		"type": "minute_bars", "scale": 1,
		"rows": []map[string]any{{"code": "000523.SZ", "day": day, "bars": bars}},
	})
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("scale 非 5 应 400，got %d %s", bad.Code, bad.Body.String())
	}
	badRow := minuteBarsPostReport(t, s, "u_box", map[string]any{
		"type": "minute_bars", "scale": 5,
		"rows": []map[string]any{
			{"code": "000523.SZ", "day": day, "bars": bars},
			{"code": "000524.SZ", "day": day, "bars": [][]any{{"09:36", 10.0, 10.05, 9.95, 10.02, 100, 1000}}},
		},
	})
	if badRow.Code != http.StatusBadRequest {
		t.Fatalf("含坏行应整条 400，got %d %s", badRow.Code, badRow.Body.String())
	}
	if got, _ := db.MinuteBarsByDay("000523.SZ", 5, day); len(got) != 0 {
		t.Fatalf("格式非法事件不应部分落库，got %d", len(got))
	}
}
