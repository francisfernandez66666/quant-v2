// daily_bars_ingest.go — 盒端日线上行落库腿（§DAILY-BARS-BOX，2026-12-28）。
//
// 边界：
//  1. 归属只由 qmtReportMiddleware 的盒子 key 决定（handleQMTReport 已解析 uid）；
//     本文件只接收 uid，从不读取 ev.UserID。
//  2. 只写 box_daily_bars（全局市场表，主键含 source）与观测文件
//     daily_ingest_state.json；不碰账本/持仓/委托/资金/熔断/SSE。
//  3. 格式非法整条 400（盒端死信），业务过旧/未来日 200 discarded（不触发重试风暴）；
//     存储失败 500（盒端 outbox 重试，主键幂等吸收）。
//  4. 每个 switch 出口显式 return，由 handleQMTReport 的 case "daily_bars" 保证。
package server

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/filelock"
	"quant-trading-v2/internal/store"
)

const (
	dailyBarsMaxRows    = 256
	dailyBarsMaxAgeDays = 400
	dailyBarsStateName  = "daily_ingest_state.json"
	dailyBarsSourceQMT  = "qmt"
	// dailyBarsSourceBaostock 是云端 baostock 回填来源（D9）。
	dailyBarsSourceBaostock = "baostock"
	// dailyBarsSourceHit 是历史 hithink 备份来源；D9 起不再接受（仅保留常量供历史行对照）。
	dailyBarsSourceHit = "hithink"
)

// dailyBarsRow 是 daily_bars 事件 rows 数组的一行，字段面与
// contract/report_fields.json 的 daily_bars_row_fields 对齐。
// Bars 字段保留给同一信封上的 minute_bars rows（两者共用 json key "rows"，
// 由 minuteBarsRow 别名复用本结构）。
type dailyBarsRow struct {
	Code       string              `json:"code"`
	Day        string              `json:"day"`
	Basis      string              `json:"basis,omitempty"`
	VolumeUnit string              `json:"volume_unit,omitempty"`
	Open       float64             `json:"open,omitempty"`
	High       float64             `json:"high,omitempty"`
	Low        float64             `json:"low,omitempty"`
	Close      float64             `json:"close,omitempty"`
	Volume     float64             `json:"volume,omitempty"`
	Amount     float64             `json:"amount,omitempty"`
	Bars       [][]json.RawMessage `json:"bars,omitempty"`
}

type dailyIngestBox struct {
	Rows   int      `json:"rows"`
	Codes  int      `json:"codes"`
	Seen   []string `json:"codes_seen,omitempty"`
	LastAt string   `json:"last_at"`
}

type dailyIngestDay struct {
	Source string                     `json:"source"`
	LastAt string                     `json:"last_at"`
	Boxes  map[string]*dailyIngestBox `json:"boxes"`
}

// validDailyBarsSource 只认可 qmt（盒上传主源）与 baostock（云端回填）；hithink 历史事件 400 拒收。
func validDailyBarsSource(src string) bool {
	return src == dailyBarsSourceQMT || src == dailyBarsSourceBaostock
}

// validDailyBarsCode 校验股票代码形状（6 位数字 + .SH/.SZ/.BJ）。
func validDailyBarsCode(code string) bool {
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

// validDailyBarsDay 校验紧凑 8 位交易日（含真实日历）。
func validDailyBarsDay(day string) bool {
	if len(day) != 8 {
		return false
	}
	for i := 0; i < 8; i++ {
		if day[i] < '0' || day[i] > '9' {
			return false
		}
	}
	_, err := time.ParseInLocation("20060102", day, cntime.Loc)
	return err == nil
}

// parseDailyBarsOne 校验并归一单行日线；返回拒绝原因（空串＝通过）。
func parseDailyBarsOne(row dailyBarsRow, source string) (store.BoxDailyBar, string) {
	if !validDailyBarsCode(row.Code) {
		return store.BoxDailyBar{}, "code"
	}
	if !validDailyBarsDay(row.Day) {
		return store.BoxDailyBar{}, "day"
	}
	if row.Basis != "front" {
		return store.BoxDailyBar{}, "row_basis"
	}
	if row.VolumeUnit != "share" {
		return store.BoxDailyBar{}, "row_volume_unit"
	}
	vals := []float64{row.Open, row.High, row.Low, row.Close, row.Volume, row.Amount}
	for _, v := range vals {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return store.BoxDailyBar{}, "number"
		}
	}
	if row.Open <= 0 || row.High <= 0 || row.Low <= 0 || row.Close <= 0 {
		return store.BoxDailyBar{}, "price"
	}
	if row.Low > math.Min(row.Open, row.Close)+1e-9 || row.High < math.Max(row.Open, row.Close)-1e-9 || row.High < row.Low-1e-9 {
		return store.BoxDailyBar{}, "range"
	}
	if row.Volume < 0 || row.Amount < 0 {
		return store.BoxDailyBar{}, "negative"
	}
	return store.BoxDailyBar{
		TsCode:     row.Code,
		TradeDate:  row.Day,
		Basis:      row.Basis,
		VolumeUnit: row.VolumeUnit,
		Source:     source,
		Open:       row.Open,
		High:       row.High,
		Low:        row.Low,
		Close:      row.Close,
		Vol:        row.Volume,
		Amount:     row.Amount,
	}, ""
}

// parseDailyBarsEvent 校验整条 daily_bars 事件并转换为 box_daily_bars 行。
// 返回 (bars, formatReason, discardReason)：formatReason 非空 => 400；
// discardReason 非空 => 200 discarded（业务时间范围外）；两者皆空 => 可落库。
func parseDailyBarsEvent(ev qmtReportEvent, now time.Time) ([]store.BoxDailyBar, string, string) {
	if ev.Basis != "front" {
		return nil, "basis", ""
	}
	if ev.VolumeUnit != "share" {
		return nil, "volume_unit", ""
	}
	if !validDailyBarsSource(ev.Source) {
		return nil, "source", ""
	}
	if len(ev.Rows) == 0 || len(ev.Rows) > dailyBarsMaxRows {
		return nil, "rows_count", ""
	}
	today := now.In(cntime.Loc)
	todayDate := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, cntime.Loc)
	var bars []store.BoxDailyBar
	seen := map[string]bool{}
	discardReason := ""
	for _, row := range ev.Rows {
		if row.Basis != ev.Basis {
			return nil, "row_basis", ""
		}
		if row.VolumeUnit != ev.VolumeUnit {
			return nil, "row_volume_unit", ""
		}
		bar, why := parseDailyBarsOne(row, ev.Source)
		if why != "" {
			return nil, why, ""
		}
		key := bar.TsCode + "|" + bar.TradeDate
		if seen[key] {
			return nil, "duplicate_row", ""
		}
		seen[key] = true
		dayDate, err := time.ParseInLocation("20060102", bar.TradeDate, cntime.Loc)
		if err != nil {
			return nil, "day", ""
		}
		if dayDate.After(todayDate) {
			discardReason = "future_day"
			continue
		}
		if todayDate.Sub(dayDate) > dailyBarsMaxAgeDays*24*time.Hour {
			discardReason = "stale_day"
			continue
		}
		bars = append(bars, bar)
	}
	if discardReason != "" {
		return nil, "", discardReason
	}
	return bars, "", ""
}

// dailyBarsEventSummary 汇总事件代码/交易日/行数（按 source 分桶时复用）。
func dailyBarsEventSummary(ev qmtReportEvent) ([]string, int, map[string]map[string]bool, map[string]int) {
	codes := map[string]bool{}
	days := map[string]bool{}
	perDayCodes := map[string]map[string]bool{}
	perDayRows := map[string]int{}
	for _, row := range ev.Rows {
		codes[row.Code] = true
		days[row.Day] = true
		if perDayCodes[row.Day] == nil {
			perDayCodes[row.Day] = map[string]bool{}
		}
		perDayCodes[row.Day][row.Code] = true
		perDayRows[row.Day]++
	}
	dayList := make([]string, 0, len(days))
	for d := range days {
		dayList = append(dayList, d)
	}
	sort.Strings(dayList)
	return dayList, len(codes), perDayCodes, perDayRows
}

// logDailyIngest 观测日志（按 source 分桶）。
func logDailyIngest(uid string, ev qmtReportEvent, written, discarded int) {
	dayList, codes, _, _ := dailyBarsEventSummary(ev)
	day := strings.Join(dayList, ",")
	if day == "" {
		day = "-"
	}
	src := ev.Source
	if src == "" {
		src = "-"
	}
	log.Printf("[trading] DAILY_INGEST uid=%s source=%s day=%s codes=%d rows=%d written=%d discarded=%d",
		uid, src, day, codes, len(ev.Rows), written, discarded)
}

// updateDailyIngestState 用 flock + 原子写更新观测文件（按 source 分桶）。
func updateDailyIngestState(cacheDir, uid string, ev qmtReportEvent, now time.Time) error {
	if cacheDir == "" {
		return fmt.Errorf("cacheDir empty")
	}
	if err := os.MkdirAll(cacheDir, 0o750); err != nil {
		return err
	}
	path := filepath.Join(cacheDir, dailyBarsStateName)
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

	// 摄入状态按 userID×stock 记录每只票的最新来源与时间戳，读坏了按空状态重建而不中断进程。
	doc := map[string]map[string]*dailyIngestDay{}
	if raw, rerr := os.ReadFile(path); rerr == nil && len(raw) > 0 {
		if jerr := json.Unmarshal(raw, &doc); jerr != nil {
			log.Printf("[server] daily_ingest_state unreadable, reset: %v", jerr)
			doc = map[string]map[string]*dailyIngestDay{}
		}
	} else if rerr != nil && !os.IsNotExist(rerr) {
		log.Printf("[server] daily_ingest_state read error, reset: %v", rerr)
	}
	src := ev.Source
	if src == "" {
		src = "unknown"
	}
	if doc[src] == nil {
		doc[src] = map[string]*dailyIngestDay{}
	}
	nowText := now.In(cntime.Loc).Format(time.RFC3339)
	dayList, _, perDayCodes, perDayRows := dailyBarsEventSummary(ev)
	for _, day := range dayList {
		entry := doc[src][day]
		if entry == nil {
			entry = &dailyIngestDay{Source: src, Boxes: map[string]*dailyIngestBox{}}
			doc[src][day] = entry
		}
		if entry.Boxes == nil {
			entry.Boxes = map[string]*dailyIngestBox{}
		}
		box := entry.Boxes[uid]
		if box == nil {
			box = &dailyIngestBox{}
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
		entry.Source = src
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
