// trade_calendar.go — 运行时交易日历缓存（§GAP3.1）：
// 启动后经同花顺交易日历接口拉取近一年交易日序列，推导"非周末休市日"集合
// （法定节假日/临时休市），供 IsTradingDay/TradingDayDate/AddTradingDays/
// DurationToNextActiveSession 消费。加载失败时系统按周末口径兜底运行（不阻断启动）。
// English: runtime trading-calendar cache — derives non-weekend closed days (statutory
// holidays / ad-hoc closures) from the THS trading-day series; all trade-time predicates
// consume it, falling back to weekend-only semantics until loaded.
package data

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/cntime"
)

var (
	calMu      sync.RWMutex
	closedDays = map[string]bool{} // "20060102" → 非周末休市日
	calLoaded  bool                // 是否至少成功加载过一次
	calWindow  string              // §CAL-GATE 当前集合的覆盖窗口 "min~max"（仅 API 成功刷新时有值）
	// §513 §RUNTIME-CAL-TRADECAL：trade_cal 注入的休市日 supplement 与其覆盖末日。
	// suppMax 参与有效覆盖判定（effMax = max(calWindow.max, suppMax)），否则 2027 休市日
	// 注入后健康读数仍会误报覆盖窗口未及今日（THS 窗口只到 20261231）。
	suppClosed = map[string]bool{}
	suppMax    string
	calSource  string // 诊断读数（"ths"/"trade_cal+ths"/"cache"），不新增 gauge
)

// SetClosedDays 注入非周末休市日集合（幂等覆盖）。
// §513：改为「替换 THS 集合 ∪ 保留 supplement」——trade_cal 注入的 2027 休市日绝不
// 被 THS 刷新冲掉（THS 窗口只到 20261231，一覆盖 2027 假日全丢）。
// English: installs the closed-day set (union with the trade_cal supplement; window reset).
func SetClosedDays(dates []string) {
	calMu.Lock()
	defer calMu.Unlock()
	closedDays = make(map[string]bool, len(dates)+len(suppClosed))
	for _, d := range dates {
		if len(d) == 8 {
			closedDays[d] = true
		}
	}
	for d := range suppClosed {
		closedDays[d] = true
	}
	calLoaded = true
	calWindow = "" // 覆盖即旧窗口作废：非 API 来源（缓存/测试注入）没有窗口读数可承诺
}

// SetClosedDaysSupplement §513：注入 trade_cal 推导的非周末休市日与覆盖末日（幂等覆盖）。
// 与 THS 集合并集生效；coverMax 参与健康读数的前向覆盖判定。
// English: unions the trade_cal-derived closed days with the THS set and records coverage end.
func SetClosedDaysSupplement(dates []string, coverMax string) {
	calMu.Lock()
	defer calMu.Unlock()
	suppClosed = make(map[string]bool, len(dates))
	for _, d := range dates {
		if len(d) == 8 {
			suppClosed[d] = true
			closedDays[d] = true
		}
	}
	suppMax = strings.TrimSpace(coverMax)
	calLoaded = true
	if calSource == "" {
		calSource = "trade_cal+ths"
	} else {
		calSource = "trade_cal+ths"
	}
}

// TradingCalendarSource §513 只读诊断读数（不新增 gauge）。
func TradingCalendarSource() string {
	calMu.RLock()
	defer calMu.RUnlock()
	if calSource == "" {
		return "ths"
	}
	return calSource
}

// calEffectiveMax §513 有效覆盖末日 = max(calWindow.max, suppMax)；空串=未知。
func calEffectiveMax() string {
	maxD := calWindow
	if i := strings.LastIndexByte(calWindow, '~'); i >= 0 && i+1 < len(calWindow) {
		maxD = calWindow[i+1:]
	}
	if suppMax > maxD {
		maxD = suppMax
	}
	return maxD
}

// setCalendarWindow 记录本次 API 刷新实际覆盖的交易日窗口（仅 RefreshTradingCalendar 调用）。
func setCalendarWindow(minD, maxD string) {
	calMu.Lock()
	defer calMu.Unlock()
	calWindow = minD + "~" + maxD
}

// isClosedDay 查询某 YYYYMMDD 是否为非周末休市日（未加载日历时恒 false=周末口径兜底）。
func isClosedDay(yyyymmdd string) bool {
	calMu.RLock()
	defer calMu.RUnlock()
	return closedDays[yyyymmdd]
}

// CalendarLoaded 日历是否已成功加载（诊断/健康检查用）。
func CalendarLoaded() bool {
	calMu.RLock()
	defer calMu.RUnlock()
	return calLoaded
}

// ClosedDayCount 已加载的休市日数量（诊断用）。
func ClosedDayCount() int {
	calMu.RLock()
	defer calMu.RUnlock()
	return len(closedDays)
}

// TradingCalendarHealth §CAL-GATE：交易日历的健康读数（中文一行，供日志/量规/前端展示）。
// 背景：isClosedDay 在未加载时恒 false＝**fail-open**（法定节假日被当交易日运行），
// 这个方向是刻意的（宁可多跑也不漏跑真交易日），但"到底加载没有"必须能被看见——
// 否则日历拉挂了整个休市日都会被当盘中，且无人知晓（2026-09-25 中秋实录的根因之一）。
// 读数含：加载状态（含磁盘缓存来源）/ 休市日个数 / 覆盖窗口（仅 API 成功刷新时有值）。
// §CAL-COVER-GO（2026-10-12）：窗口有了还必须看得见"覆盖到今日没有"。日历末行停在昨天时
// isClosedDay(今日)=false，今日被当交易日运行——这既是 §CAL-COVER 盲窗在运行时的同一形态
// （那张 trade_cal 与这份内存集合各自的停更都不会自己开口），也是 09-25 中秋那次的同型；
// 所以这里把停更直接写进健康读数，而不是等行情面停更三天后从别的表反推。
// English: a single-line Chinese health reading of the trading calendar — load state, closed-day
// count and the covered window; required because the fail-open fallback is silent by design.
func TradingCalendarHealth() string {
	calMu.RLock()
	defer calMu.RUnlock()
	if !calLoaded {
		return "交易日历未加载（fail-open：法定节假日暂按周末口径当交易日）"
	}
	// §513：有效覆盖末日 = max(calWindow.max, suppMax)。supplement 注入后即使 THS 窗口
	// 停在 20261231，2027 假日覆盖也已生效，健康读数不得再误报停更。
	effMax := calEffectiveMax()
	if effMax == "" {
		return fmt.Sprintf("交易日历已加载（休市日 %d 天，覆盖窗口未知）", len(closedDays))
	}
	stall := ""
	if effMax < cntime.DayCompactOf(cntime.Now()) {
		stall = "，覆盖未到今日（日历停更，今日暂按周末口径当交易日）"
	} else if CalendarForwardCoverageDays() < calForwardCoverageMinDays {
		// §DYN-SIZE P4 补强：覆盖到今日**不等于**够用。节前因子（长假分级 + 长假前最后一日禁开仓）
		// 回答的是"未来那段休市有多长"——窗口若只到今日+3 天，国庆就整个看不见，`ClosedRun` 会
		// 退化成 2（周末），长假因子**静默**变成"只能识别周末"。这与"停更"是两回事：停更时
		// 覆盖根本没到今天，这里覆盖到了但看得不够远。
		// English: covering today is not the same as covering far enough. The pre-holiday factor asks
		// how long the NEXT closed run is; a window ending 3 days out cannot see a National Day break
		// and silently degrades to "weekends only". That is distinct from a stalled calendar.
		stall = fmt.Sprintf("，前向覆盖仅 %d 天（< %d 天，长假因子可能只识别到周末）",
			CalendarForwardCoverageDays(), calForwardCoverageMinDays)
	}
	return fmt.Sprintf("交易日历已加载（休市日 %d 天，覆盖窗口 %s%s）", len(closedDays), effMax, stall)
}

// calForwardCoverageMinDays 交易日历前向覆盖的最小自然日数（§DYN-SIZE P4 节前因子的前提）。
//
// 为什么是 15：最长的一档休市（国庆/春节连休）约 8~9 个自然日，节前因子还要在**休市开始前**
// 就识别出来（`PreHolidayN` 1~3）。窗口末端距今日不足 15 天时，一段即将到来的长假可能整个落在
// 窗口之外——那时 `ClosedRun` 只数得到周末，长假分级静默失效。15 天留出"假期本身 + 节前 2~3 个
// 交易日"的余量。
// English: the minimum forward coverage (natural days) the pre-holiday factor needs. The longest
// break runs ~8-9 days and must be visible BEFORE it starts (PreHolidayN 1-3), so 15 days leaves
// room for the break plus the 2-3 trading days leading into it.
const calForwardCoverageMinDays = 15

// CalendarForwardCoverageDays §DYN-SIZE P4：日历覆盖窗口末端距今日的自然日数（负数=覆盖未到今日）。
// 未加载 / 窗口未知 → 返回 -1（调用方按"不可知"处理，不做正面判断）。
// English: natural days from today to the calendar window's end; -1 when unknown/unloaded.
func CalendarForwardCoverageDays() int {
	calMu.RLock()
	defer calMu.RUnlock()
	if !calLoaded {
		return -1
	}
	// §513：有效覆盖末日 = max(calWindow.max, suppMax)（supplement 注入后即生效）。
	maxD := calEffectiveMax()
	if maxD == "" {
		return -1
	}
	t, err := time.ParseInLocation("20060102", maxD, cntime.Loc)
	if err != nil {
		return -1
	}
	now := cntime.In(cntime.Now())
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	return int(t.Sub(today).Hours() / 24)
}

// RefreshTradingCalendar 拉取同花顺交易日历并推导休市日集合。
// 推导口径：API 覆盖窗口 [min,max] 内所有非周末日期，凡不在交易日序列中即休市日
// （不外推覆盖窗口之外的日期，避免误判未来未公布区间）。
// English: fetches the trading-day series and derives closed days within the covered window.
func RefreshTradingCalendar() error {
	hc, err := NewHithinkClient()
	if err != nil {
		return fmt.Errorf("hithink client: %w", err)
	}
	days, err := hc.TradingDays()
	if err != nil {
		return fmt.Errorf("trading days: %w", err)
	}
	if len(days) == 0 {
		return fmt.Errorf("empty calendar response")
	}
	trade := make(map[string]bool, len(days))
	minD, maxD := days[0].Date, days[0].Date
	for _, d := range days {
		if len(d.Date) != 8 {
			continue
		}
		trade[d.Date] = true
		if d.Date < minD {
			minD = d.Date
		}
		if d.Date > maxD {
			maxD = d.Date
		}
	}
	t0, err := time.ParseInLocation("20060102", minD, cntime.Loc)
	if err != nil {
		return fmt.Errorf("parse min date: %w", err)
	}
	t1, err := time.ParseInLocation("20060102", maxD, cntime.Loc)
	if err != nil {
		return fmt.Errorf("parse max date: %w", err)
	}
	var closed []string
	for t := t0; !t.After(t1); t = t.AddDate(0, 0, 1) {
		if t.Weekday() == time.Saturday || t.Weekday() == time.Sunday {
			continue
		}
		key := t.Format("20060102")
		if !trade[key] {
			closed = append(closed, key)
		}
	}
	SetClosedDays(closed)
	setCalendarWindow(minD, maxD) // §CAL-GATE：健康读数里的覆盖窗口随本次成功刷新落定
	// §ENH-0(20260919)：拉取成功后原子落盘——下次冷启动即使 hithink 缺 key/停机，
	// 也能用上次结果，不再退化为"周末口径把法定节假日当交易日"。落盘失败不阻断本次加载。
	if err := SaveTradingCalendarCache(calendarCacheFilePath(), closed); err != nil {
		log.Printf("[calendar] 交易日历缓存落盘失败（本次已生效，但冷启动将退回周末口径）: %v", err)
	}
	log.Printf("[calendar] 交易日历已加载: 窗口 %s~%s，非周末休市日 %d 天", minD, maxD, len(closed))
	return nil
}

// tradingCalendarCache 交易日历磁盘缓存格式（§ENH-0）。
// English: on-disk trading-calendar cache format.
type tradingCalendarCache struct {
	SavedAt    string   `json:"saved_at"`    // 落盘日期 YYYY-MM-DD（北京时间），存在即视为有效缓存
	ClosedDays []string `json:"closed_days"` // 非周末休市日集合 YYYYMMDD（可为空=窗口内无休市日）
}

// calendarCacheFilePath 日历缓存文件路径：QUANT_DATA_DIR 优先，否则 ~/.quant-trading-v2
// （与 llmcfg/scheduler 的数据目录口径一致）；两者都取不到时返回空串=不落盘。
// English: cache path from QUANT_DATA_DIR else ~/.quant-trading-v2; empty means disabled.
func calendarCacheFilePath() string {
	dir := os.Getenv("QUANT_DATA_DIR")
	if dir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			dir = filepath.Join(home, ".quant-trading-v2")
		}
	}
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "trading_calendar.json")
}

// SaveTradingCalendarCache 将休市日集合原子落盘到 filePath（空路径跳过不算错误）。
// English: persists closed days atomically; empty path is a no-op.
func SaveTradingCalendarCache(filePath string, closed []string) error {
	if filePath == "" {
		return nil
	}
	if closed == nil {
		closed = []string{} // 区分"无休市日"与"文件不存在"，落空数组而非 null
	}
	raw, err := json.Marshal(tradingCalendarCache{SavedAt: cntime.DayOf(time.Now()), ClosedDays: closed})
	if err != nil {
		return err
	}
	// 目录可能不存在（首次部署/dataDir 拼错），静默失败会让"日历从不落盘"无迹可查，
	// 所以先建目录再原子写；原子写内部也是 MkdirAll+tmp+rename。
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		return fmt.Errorf("mkdir cache dir: %w", err)
	}
	return atomicWrite(filePath, raw, 0o644)
}

// LoadTradingCalendarCache 读取日历缓存。返回 (nil, "", nil)=文件不存在（冷启动正常态）；
// 解析失败返回 err 供调用方记日志；SavedAt 为空视为无效缓存同样报错。
// English: reads the cache; nil,nil means absent; malformed returns err.
func LoadTradingCalendarCache(filePath string) ([]string, string, error) {
	if filePath == "" {
		return nil, "", nil
	}
	raw, err := os.ReadFile(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, "", nil
		}
		return nil, "", err
	}
	var c tradingCalendarCache
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, "", fmt.Errorf("parse calendar cache: %w", err)
	}
	if c.SavedAt == "" {
		return nil, "", fmt.Errorf("calendar cache missing saved_at marker")
	}
	return c.ClosedDays, c.SavedAt, nil
}

// LoadTradingCalendarAsync 启动后台日历刷新：先读磁盘缓存（§ENH-0），随后立即拉取一次，
// 之后每 24h 重试；失败仅记日志（缓存/周末口径兜底），绝不阻断主流程启动。
// English: async loader — seed from disk cache first, then immediate fetch and daily refresh.
func LoadTradingCalendarAsync() {
	go func() {
		// §ENH-0：冷启动先用上次落盘结果覆盖"周末口径"窗口（首个 API 成功前也在保护期内）。
		if days, savedAt, err := LoadTradingCalendarCache(calendarCacheFilePath()); err != nil {
			log.Printf("[calendar] 交易日历缓存读取失败（按周末口径起步，等待 API 刷新）: %v", err)
		} else if savedAt != "" {
			SetClosedDays(days)
			log.Printf("[calendar] 交易日历已从磁盘缓存加载（保存于 %s，休市日 %d 天）", savedAt, len(days))
		}
		for {
			if err := RefreshTradingCalendar(); err != nil {
				if CalendarLoaded() {
					log.Printf("[calendar] 交易日历刷新失败（沿用上次的内存/缓存口径）: %v", err)
				} else {
					log.Printf("[calendar] 交易日历加载失败（暂按周末口径兜底）: %v", err)
				}
			}
			time.Sleep(24 * time.Hour)
		}
	}()
}
