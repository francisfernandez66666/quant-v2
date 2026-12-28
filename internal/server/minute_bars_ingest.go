// minute_bars_ingest.go — P4 盒端 1m->5m 分钟 K 上行落库腿（§MINUTE-K-BOX，2026-12-22）。
//
// 边界：
//  1. 归属只由 qmtReportMiddleware 的盒子 key 决定（handleQMTReport 已解析 uid，并先做
//     boxKeyAllocated）；本文件只接收 uid，从不读取 ev.UserID。
//  2. 只写 minute_klines（全局市场表，无账号维度，主键幂等）与观测文件
//     minute_ingest_state.json；不碰账本/持仓/委托/资金/熔断/SSE。
//  3. 格式非法整条 400（盒端死信），业务过旧/未来日 200 discarded（不触发重试风暴）；
//     存储失败 500（盒端 outbox 重试，主键幂等吸收）。
//  4. 每个 switch 出口显式 return，由 handleQMTReport 的 case "minute_bars" 保证。
package server

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/filelock"
	"quant-trading-v2/internal/store"
)

const (
	minuteBarsScale        = 5
	minuteBarsMaxRows      = 64
	minuteBarsMaxRowBars   = 48
	minuteBarsMaxEventBars = 3072
	minuteBarsMaxAgeDays   = 60
	minuteBarsStateName    = "minute_ingest_state.json"
)

// minuteBarsRow is an alias of dailyBarsRow: both event families carry their
// rows under the same JSON key "rows" on qmtReportEvent. dailyBarsRow (see
// daily_bars_ingest.go) carries the union of both shapes; each parser only
// consumes its own fields. Keeping the alias preserves existing tests that
// build []minuteBarsRow literals.
type minuteBarsRow = dailyBarsRow

type minuteIngestBox struct {
	Rows   int      `json:"rows"`
	Codes  int      `json:"codes"`
	Seen   []string `json:"codes_seen,omitempty"`
	LastAt string   `json:"last_at"`
}

type minuteIngestDay struct {
	Source string                      `json:"source"`
	LastAt string                      `json:"last_at"`
	Boxes  map[string]*minuteIngestBox `json:"boxes"`
}

// parseMinuteBarsEvent 校验整条 minute_bars 事件并转换为 minute_klines 行。
// 返回 (bars, formatReason, discardReason)：formatReason 非空 => 400；
// discardReason 非空 => 200 discarded（业务时间范围外）；两者皆空 => 可落库。
func parseMinuteBarsEvent(ev qmtReportEvent, now time.Time) ([]store.MinuteBar, string, string) {
	if ev.Scale != minuteBarsScale {
		return nil, "scale_not_5", ""
	}
	if len(ev.Rows) == 0 || len(ev.Rows) > minuteBarsMaxRows {
		return nil, "rows_count", ""
	}
	today := now.In(cntime.Loc)
	todayDate := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, cntime.Loc)
	var bars []store.MinuteBar
	totalBars := 0
	discardReason := ""
	for _, row := range ev.Rows {
		if !validMinuteBarsCode(row.Code) {
			return nil, "code", ""
		}
		if len(row.Day) != 8 || !allDigits(row.Day) {
			return nil, "day", ""
		}
		dayDate, err := time.ParseInLocation("20060102", row.Day, cntime.Loc)
		if err != nil {
			return nil, "day", ""
		}
		if dayDate.After(todayDate) {
			discardReason = "future_day"
			continue
		}
		if todayDate.Sub(dayDate) > minuteBarsMaxAgeDays*24*time.Hour {
			discardReason = "stale_day"
			continue
		}
		if len(row.Bars) == 0 || len(row.Bars) > minuteBarsMaxRowBars {
			return nil, "bars_count", ""
		}
		totalBars += len(row.Bars)
		if totalBars > minuteBarsMaxEventBars {
			return nil, "event_bars_count", ""
		}
		seen := map[string]bool{}
		for _, raw := range row.Bars {
			bar, why := parseMinuteBarsOne(row.Code, row.Day, raw)
			if why != "" {
				return nil, why, ""
			}
			if seen[bar.Ts] {
				return nil, "duplicate_bar", ""
			}
			seen[bar.Ts] = true
			bars = append(bars, bar)
		}
	}
	if discardReason != "" {
		return nil, "", discardReason
	}
	return bars, "", ""
}

// validMinuteBarsCode 校验股票代码形状（6 位数字 + .SH/.SZ/.BJ）。
func validMinuteBarsCode(code string) bool {
	if len(code) != 9 || code[6] != '.' {
		return false
	}
	for i := 0; i < 6; i++ {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
	}
	switch code[7:] {
	case "SH", "SZ", "BJ":
		return true
	}
	return false
}

// parseMinuteBarsOne 解析单根 5m bar，返回规范化 bar 或拒绝原因。
func parseMinuteBarsOne(code, day string, raw []json.RawMessage) (store.MinuteBar, string) {
	if len(raw) != 7 {
		return store.MinuteBar{}, "bar_shape"
	}
	var hhmm string
	if err := json.Unmarshal(raw[0], &hhmm); err != nil {
		return store.MinuteBar{}, "bar_time"
	}
	if !validMinuteBarHHMM(hhmm) {
		return store.MinuteBar{}, "bar_time"
	}
	vals := make([]float64, 6)
	for i := 0; i < 6; i++ {
		v, ok := parseMinuteBarNumber(raw[i+1])
		if !ok || math.IsNaN(v) || math.IsInf(v, 0) {
			return store.MinuteBar{}, "bar_number"
		}
		vals[i] = v
	}
	open, high, low, closeP, vol, amount := vals[0], vals[1], vals[2], vals[3], vals[4], vals[5]
	if open <= 0 || high <= 0 || low <= 0 || closeP <= 0 {
		return store.MinuteBar{}, "bar_price"
	}
	if low > math.Min(open, closeP)+1e-9 || high < math.Max(open, closeP)-1e-9 {
		return store.MinuteBar{}, "bar_range"
	}
	if vol < 0 || amount < 0 {
		return store.MinuteBar{}, "bar_negative"
	}
	return store.MinuteBar{
		TsCode: code, Scale: minuteBarsScale,
		Ts:   day[:4] + "-" + day[4:6] + "-" + day[6:8] + " " + hhmm + ":00",
		Open: open, High: high, Low: low, Close: closeP, Vol: vol, Amount: amount,
	}, ""
}

func parseMinuteBarNumber(raw json.RawMessage) (float64, bool) {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" || text[0] == '"' {
		return 0, false
	}
	var v float64
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, false
	}
	return v, true
}

// validMinuteBarHHMM 校验 HH:MM 是否落在 5 分钟交易时段边界。
func validMinuteBarHHMM(text string) bool {
	if len(text) != 5 || text[2] != ':' {
		return false
	}
	hh, err1 := strconv.Atoi(text[:2])
	mm, err2 := strconv.Atoi(text[3:])
	if err1 != nil || err2 != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return false
	}
	minute := hh*60 + mm
	if minute%5 != 0 {
		return false
	}
	return (minute >= 575 && minute <= 690) || (minute >= 785 && minute <= 900)
}

// minuteBarsEventSummary 汇总事件的代码/交易日/行数并做重复检测。
func minuteBarsEventSummary(ev qmtReportEvent) ([]string, int, int, map[string]map[string]bool, map[string]int) {
	codes := map[string]bool{}
	days := map[string]bool{}
	perDayCodes := map[string]map[string]bool{}
	perDayRows := map[string]int{}
	barsTotal := 0
	for _, row := range ev.Rows {
		codes[row.Code] = true
		days[row.Day] = true
		if perDayCodes[row.Day] == nil {
			perDayCodes[row.Day] = map[string]bool{}
		}
		perDayCodes[row.Day][row.Code] = true
		perDayRows[row.Day]++
		barsTotal += len(row.Bars)
	}
	dayList := make([]string, 0, len(days))
	for d := range days {
		dayList = append(dayList, d)
	}
	sort.Strings(dayList)
	return dayList, len(codes), barsTotal, perDayCodes, perDayRows
}

func logMinuteIngest(uid string, ev qmtReportEvent, written, discarded int) {
	dayList, codes, barsTotal, _, _ := minuteBarsEventSummary(ev)
	day := strings.Join(dayList, ",")
	if day == "" {
		day = "-"
	}
	log.Printf("[trading] MINUTE_INGEST uid=%s day=%s codes=%d bars=%d written=%d discarded=%d",
		uid, day, codes, barsTotal, written, discarded)
}

// updateMinuteIngestState 用 flock + 原子写更新观测文件；纯观测失败只打日志不影响落库。
func updateMinuteIngestState(cacheDir, uid string, ev qmtReportEvent, now time.Time) error {
	if cacheDir == "" {
		return fmt.Errorf("cacheDir empty")
	}
	if err := os.MkdirAll(cacheDir, 0o750); err != nil {
		return err
	}
	path := filepath.Join(cacheDir, minuteBarsStateName)
	lockPath := path + ".lock"
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lockFile.Close()
	if err := filelock.Lock(lockFile); err != nil {
		return err
	}
	defer func() { _ = filelock.Unlock(lockFile) }()

	// 读取既有 minute_ingest_state.json，失败时从空状态继续累计。
	doc := map[string]*minuteIngestDay{}
	if raw, rerr := os.ReadFile(path); rerr == nil && len(raw) > 0 {
		if jerr := json.Unmarshal(raw, &doc); jerr != nil {
			log.Printf("[server] minute_ingest_state unreadable, reset: %v", jerr)
			doc = map[string]*minuteIngestDay{}
		}
	} else if rerr != nil && !os.IsNotExist(rerr) {
		log.Printf("[server] minute_ingest_state read error, reset: %v", rerr)
	}
	nowText := now.In(cntime.Loc).Format(time.RFC3339)
	dayList, _, _, perDayCodes, perDayRows := minuteBarsEventSummary(ev)
	for _, day := range dayList {
		entry := doc[day]
		if entry == nil {
			entry = &minuteIngestDay{Boxes: map[string]*minuteIngestBox{}}
			doc[day] = entry
		}
		if entry.Boxes == nil {
			entry.Boxes = map[string]*minuteIngestBox{}
		}
		box := entry.Boxes[uid]
		if box == nil {
			box = &minuteIngestBox{}
			entry.Boxes[uid] = box
		}
		seen := map[string]bool{}
		for _, c := range box.Seen {
			seen[c] = true
		}
		for c := range perDayCodes[day] {
			seen[c] = true
		}
		list := make([]string, 0, len(seen))
		for c := range seen {
			list = append(list, c)
		}
		sort.Strings(list)
		box.Seen = list
		box.Codes = len(list)
		box.Rows += perDayRows[day]
		box.LastAt = nowText
		entry.Source = "box"
		entry.LastAt = nowText
	}
	body, err := json.MarshalIndent(doc, "", " ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(body, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
