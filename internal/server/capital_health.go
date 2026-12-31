// capital_health.go — §CAPITAL-TURNOVER-OBS 资金周转/持仓年龄只读看板（2026-12-31）。
//
// 全部读数按 requestUserID 严格隔离；任何缺数返回 null + skip_reason，绝不画 0。
// 持仓年龄唯一真源是 carrierTPPlanEntry.idle_hold_sessions + idle_calendar_* 元数据；
// 20 交易日周转率使用 fills_effective 买入总额 ÷ 同一窗口每日 EOD 持仓市值均值，
// 且要求活动 checkpoint + 规范顺序 + 名义 daily.close，缺一即 unknown。
package server

import (
	"fmt"
	"net/http"
	"strings"

	"quant-trading-v2/internal/cntime"
)

type capitalHealthAgeRow struct {
	Code             string `json:"code"`
	HoldSessions     *int   `json:"hold_sessions"`
	CalendarComplete *bool  `json:"calendar_complete"`
	CalendarAsOf     string `json:"calendar_as_of"`
	CalendarVersion  string `json:"calendar_version"`
	SkipReason       string `json:"skip_reason,omitempty"`
}

type capitalHealthViewDoc struct {
	UserID       string                `json:"user_id"`
	Day          string                `json:"day"`
	HoldingAges  []capitalHealthAgeRow `json:"holding_ages"`
	Turnover20   *float64              `json:"turnover_20_session"`
	TurnoverNote string                `json:"turnover_skip_reason"`
	SignalHeat   *signalHeatRecord     `json:"signal_heat"`
	Available    bool                  `json:"available"`
}

// handleCapitalHealth GET /api/positions/capital-health：只读、账号自隔离。
func (s *Server) handleCapitalHealth(w http.ResponseWriter, r *http.Request) {
	u := userFromContext(r)
	if u == nil {
		writeError(w, 401, "missing identity")
		return
	}
	// 不接受 body/query 的 uid 覆盖（与 handleResearchPortfolioRisk 同口径）。
	for _, key := range []string{"user", "user_id", "uid", "account"} {
		if v := strings.TrimSpace(r.URL.Query().Get(key)); v != "" && v != u.ID {
			writeError(w, 403, "account scope denied")
			return
		}
	}
	day := cntime.DayCompactOf(cntime.Now())
	view := capitalHealthView(s, u.ID, day)
	writeJSON(w, 200, view)
}

// capitalHealthView 纯读数装配：所有缺失读数以 nil + skip_reason 表达。
func capitalHealthView(s *Server, uid, day string) capitalHealthViewDoc {
	doc := capitalHealthViewDoc{UserID: uid, Day: day, HoldingAges: []capitalHealthAgeRow{}}
	if uid == "" || day == "" {
		doc.TurnoverNote = "invalid_scope"
		return doc
	}
	plan := s.carrierTPPlanFor(uid)[day]
	for code, entry := range plan {
		row := capitalHealthAgeRow{
			Code: code, HoldSessions: entry.IdleHoldSessions,
			CalendarComplete: entry.IdleCalendarComplete,
			CalendarAsOf:     entry.IdleCalendarAsOf,
			CalendarVersion:  entry.IdleCalendarVersion,
		}
		if entry.IdleHoldSessions == nil || entry.IdleCalendarComplete == nil ||
			!*entry.IdleCalendarComplete || entry.IdleCalendarAsOf != day {
			row.SkipReason = "calendar_incomplete"
			row.HoldSessions = nil
		}
		doc.HoldingAges = append(doc.HoldingAges, row)
	}
	if len(doc.HoldingAges) == 0 {
		doc.TurnoverNote = "tp_plan_absent"
	}
	doc.Turnover20 = capitalTurnover20(s, uid)
	if doc.Turnover20 == nil && doc.TurnoverNote == "" {
		doc.TurnoverNote = "checkpoint_or_eod_absent"
	}
	heat, err := readSignalHeat(s.cacheDir, uid)
	if err == nil {
		doc.SignalHeat = heat
	}
	doc.Available = true
	return doc
}

// capitalTurnover20 20 交易日买入额 / 平均 EOD 持仓市值。
// 任一 EOD 市值无法从活动 checkpoint + 规范顺序 fills + 名义 daily.close 重建即返回 nil。
func capitalTurnover20(s *Server, uid string) *float64 {
	db := s.realDB()
	if db == nil || uid == "" {
		return nil
	}
	// 取最近 20 个开市日（权威 trade_cal，缺表/缺日即 unknown）。
	calRows, err := db.QueryRows(`SELECT cal_date FROM trade_cal WHERE is_open=1 ORDER BY cal_date DESC LIMIT 20`)
	if err != nil {
		return nil
	}
	var days []string
	for _, row := range calRows {
		d, ok := row["cal_date"].(string)
		if !ok {
			return nil
		}
		days = append(days, strings.ReplaceAll(d, "-", ""))
	}
	if len(days) != 20 {
		return nil
	}
	start := days[len(days)-1]
	buyRows, err := db.QueryRows(`SELECT COALESCE(SUM(CASE WHEN amount>0 THEN amount ELSE price*qty END),0) AS gross
		FROM fills_effective WHERE user_id=? AND (side LIKE '%买%' OR lower(side)='buy')
		AND substr(traded_at,1,10)>=? AND substr(traded_at,1,10)<=?`,
		uid, start, days[0])
	if err != nil || len(buyRows) != 1 {
		return nil
	}
	buyGross := asFloat64(buyRows[0]["gross"])
	if buyGross <= 0 {
		return nil
	}
	// 逐日 EOD 持仓市值：活动 checkpoint + 规范 fills 重放 + 名义 daily.close；
	// 绝不用当前 real_positions 回推历史平均市值。
	codeRows, err := db.QueryRows(`SELECT DISTINCT code FROM fills_effective WHERE user_id=?`, uid)
	if err != nil || len(codeRows) == 0 {
		return nil
	}
	var codes []string
	for _, row := range codeRows {
		code, ok := row["code"].(string)
		if !ok {
			return nil
		}
		codes = append(codes, code)
	}
	var mvSum float64
	for _, d := range days {
		var dayMV float64
		for _, code := range codes {
			qty, ok, err := db.ReplayPositionQtyOnDay(uid, code, d)
			if err != nil || !ok {
				return nil
			}
			if qty <= 0 {
				continue
			}
			pxRows, err := db.QueryRows(`SELECT close FROM daily WHERE ts_code=? AND trade_date=?`, code, d)
			if err != nil || len(pxRows) != 1 {
				return nil
			}
			closePx := asFloat64(pxRows[0]["close"])
			if closePx <= 0 {
				return nil
			}
			dayMV += float64(qty) * closePx
		}
		mvSum += dayMV
	}
	avg := mvSum / float64(len(days))
	if avg <= 0 {
		return nil
	}
	v := buyGross / avg
	return &v
}

// asFloat64 把 SQLite 原生数值安全转成 float64；无法识别一律返回 0（调用方据此判缺数/弃权）。
func asFloat64(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case float32:
		return float64(x)
	case int64:
		return float64(x)
	case int:
		return float64(x)
	case string:
		var f float64
		if _, err := fmt.Sscan(x, &f); err == nil {
			return f
		}
	}
	return 0
}
