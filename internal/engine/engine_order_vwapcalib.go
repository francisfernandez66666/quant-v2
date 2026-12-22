// engine_order_vwapcalib.go — §VWAP-PULLBACK-DYNAMIC（2026-12-21）云端 Go 镜像取数/缓存/regime。
//
// 盒子在买入腿按同一套纯逻辑（internal/vwapcalib，与载体 Python 共用黄金表）把
// vwap_pullback_pct 校准成「时段桶 × 历史市场状态」的分位值；云端这里用同一份
// 历史分钟数据（minute_klines）与指数日线（index_daily）镜像出相同的生效值，
// 供 §B6 日志/测试观测。任何数据缺失/查询失败都回退到基础 pct 与 gap_base，
// 绝不伪造，也绝不阻断下单（fail-open）。
//
// 日期/墙钟语义一律走 cntime（北京时间）；SQL 在锁外执行，缓存只存纯数据。
package engine

import (
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/vwapcalib"
)

// vwapPullbackNow 是 §B6 解析时刻的测试缝（生产默认 time.Now，日期/时分仍经 cntime 转换）。
var vwapPullbackNow = time.Now

// vwapPullbackDynamicEnabled 是动态校准总开关的测试缝：生产直接读真源访问器。
var vwapPullbackDynamicEnabled = config.CarrierVwapPullbackDynamicEnabled

// vwapCalibCacheEntry 是某日某票的校准曲线缓存（含负缓存，reason 非空表示未产出曲线）。
type vwapCalibCacheEntry struct {
	curve  vwapcalib.Curve
	reason string
}

// vwapCalibCacheGet 读取当日某票曲线缓存；跨日/未命中返回 false。
func (e *Engine) vwapCalibCacheGet(day, code string) (vwapcalib.Curve, bool) {
	e.vwapCalibMu.Lock()
	defer e.vwapCalibMu.Unlock()
	if e.vwapCalibDay != day || e.vwapCalibCache == nil {
		return vwapcalib.EmptyCurve(), false
	}
	ent, ok := e.vwapCalibCache[day+"|"+code]
	if !ok {
		return vwapcalib.EmptyCurve(), false
	}
	return ent.curve, true
}

// vwapCalibCachePut 写入当日某票曲线缓存；跨日整体清空旧 key（按天整体失效）。
func (e *Engine) vwapCalibCachePut(day, code string, curve vwapcalib.Curve, reason string) {
	e.vwapCalibMu.Lock()
	defer e.vwapCalibMu.Unlock()
	if e.vwapCalibDay != day || e.vwapCalibCache == nil {
		e.vwapCalibDay = day
		e.vwapCalibCache = make(map[string]vwapCalibCacheEntry)
	}
	e.vwapCalibCache[day+"|"+code] = vwapCalibCacheEntry{curve: curve, reason: reason}
}

// vwapPullbackConfig 从静态真源装配纯逻辑包配置（阈值唯一真源在 carrier_knobs.go）。
func vwapPullbackConfig() vwapcalib.Config {
	rawUnits := config.CarrierVwapUnitCandidates()
	units := make([]float64, 0, len(rawUnits))
	for _, v := range rawUnits {
		units = append(units, float64(v))
	}
	return vwapcalib.Config{
		FillProb:       config.CarrierVwapPullbackFillProb(),
		CalibDays:      config.CarrierVwapPullbackCalibDays(),
		MinSamples:     config.CarrierVwapPullbackMinSamples(),
		MinBarsPerDay:  config.CarrierVwapPullbackMinBarsPerDay(),
		PctMin:         config.CarrierVwapPullbackPctMin(),
		PctMax:         config.CarrierVwapPullbackPctMax(),
		MaWindow:       config.CarrierVwapPullbackRegimeMaWindow(),
		SlopeLookback:  config.CarrierVwapPullbackRegimeSlopeLookback(),
		ScaleMinutes:   config.CarrierVwapPullbackScaleMinutes(),
		ForwardSec:     config.CarrierVwapPullbackForwardSec(),
		BucketEdges:    vwapcalib.SplitSessionWindows(config.CarrierSessionWindows()),
		UnitCandidates: units,
		SanityLo:       config.CarrierVwapSanityLo(),
		SanityHi:       config.CarrierVwapSanityHi(),
	}
}

// VWAPPullbackConfig 导出静态真源装配的校准配置，供 export_vwap_curves 复用同一份阈值。
// English: exported view of the single-source calibration config for the export CLI.
func VWAPPullbackConfig() vwapcalib.Config { return vwapPullbackConfig() }

// vwapPullbackTodayRegime 返回当日的归一化 regime：仅 tRegimeNow 新鲜（0<=age<=TRegimeStaleSeconds）
// 才采用，否则回落 range；不读 Regime.AsOf（那是缓存装配时刻，不是读数年龄）。
func (e *Engine) vwapPullbackTodayRegime(now time.Time) string {
	state, at, _, _ := e.tRegimeNow()
	if at.IsZero() {
		return "range"
	}
	age := now.Sub(at).Seconds()
	if age < 0 || age > TRegimeStaleSeconds() {
		return "range"
	}
	switch state {
	case "bull", "bear":
		return state
	default:
		return "range"
	}
}

// loadVWAPPullbackCurve 从分钟库与指数日线构建当日某票的校准曲线（不含当日）。
func (e *Engine) loadVWAPPullbackCurve(st *store.DB, code, today string, cfg vwapcalib.Config) (vwapcalib.Curve, string) {
	return LoadVWAPPullbackCurve(st, code, today, cfg)
}

// LoadVWAPPullbackCurve 抽出的包级导出入口（无 receiver 状态）：export_vwap_curves 与引擎镜像
// 共用同一条取数/过滤/指数 regime 逻辑，保证盒子共享曲线与云端 §B6 逐值同源。
// English: package-level shared loader used by both the engine mirror and the export CLI.
func LoadVWAPPullbackCurve(st *store.DB, code, today string, cfg vwapcalib.Config) (vwapcalib.Curve, string) {
	if st == nil {
		return vwapcalib.EmptyCurve(), "no_store"
	}
	suffix := withSuffix(code)
	scale := cfg.ScaleMinutes
	counts, err := st.MinuteDayCounts(suffix, scale)
	if err != nil {
		return vwapcalib.EmptyCurve(), "counts_error"
	}
	type dayCount struct {
		compact string
		count   int
	}
	days := make([]dayCount, 0, len(counts))
	seen := map[string]bool{}
	for _, v := range counts {
		dc := vwapcalib.NormalizeDay(v.Day)
		if dc == "" || dc >= today || v.Count < cfg.MinBarsPerDay || seen[dc] {
			continue
		}
		seen[dc] = true
		days = append(days, dayCount{compact: dc, count: v.Count})
	}
	sort.Slice(days, func(i, j int) bool { return days[i].compact > days[j].compact })
	if len(days) > cfg.CalibDays {
		days = days[:cfg.CalibDays]
	}
	if len(days) == 0 {
		return vwapcalib.EmptyCurve(), "no_bars"
	}
	barsByDay := make(map[string][]vwapcalib.Bar, len(days))
	for _, dc := range days {
		storeDay := dc.compact[0:4] + "-" + dc.compact[4:6] + "-" + dc.compact[6:8]
		rows, qerr := st.MinuteBarsByDay(suffix, scale, storeDay)
		if qerr != nil || len(rows) < cfg.MinBarsPerDay {
			continue
		}
		prefix := storeDay + " "
		bars := make([]vwapcalib.Bar, 0, len(rows))
		for _, row := range rows {
			ts := row.Ts
			if len(ts) < 16 || !strings.HasPrefix(ts, prefix) {
				continue
			}
			bars = append(bars, vwapcalib.Bar{
				HHMM:   ts[11:16],
				Low:    row.Low,
				Close:  row.Close,
				Volume: row.Vol,
				Amount: row.Amount,
			})
		}
		if len(bars) < cfg.MinBarsPerDay {
			continue
		}
		barsByDay[dc.compact] = bars
	}
	if len(barsByDay) == 0 {
		return vwapcalib.EmptyCurve(), "no_bars"
	}
	// 指数日线：北京自然日往前反推冗余天数（自然日覆盖节假日），SQL 用紧凑 YYYYMMDD。
	lookback := cfg.CalibDays + cfg.MaWindow + cfg.SlopeLookback + 10
	indexBars := make([]vwapcalib.IndexBar, 0)
	if dayStart, perr := time.ParseInLocation("20060102", today, cntime.Loc); perr == nil {
		startDay := dayStart.AddDate(0, 0, -lookback).Format("20060102")
		if rows, ierr := st.IndexBars("000001.SH", startDay, today); ierr == nil {
			for _, row := range rows {
				indexBars = append(indexBars, vwapcalib.IndexBar{
					Day:   vwapcalib.NormalizeDay(row.Date),
					Close: row.Close,
				})
			}
		}
	}
	curve := vwapcalib.BuildCurve(barsByDay, indexBars, today, cfg)
	return curve, ""
}

// vwapPullbackEffective 解析某票当前生效的回踩幅度与让价上限（含来源留痕）。
func (e *Engine) vwapPullbackEffective(code string, cfg config.QMTConfig, now time.Time) (float64, float64, vwapcalib.Trace) {
	base := cfg.EntryPullbackPct
	gapBase := cfg.EffectiveEntryPullbackMaxGapPct()
	trace := vwapcalib.Trace{
		Base: base, PctEff: base, GapEff: gapBase,
		Bucket: -1, Regime: "range", Source: "disabled",
	}
	if base <= 0 {
		trace.Source = "off"
		return base, gapBase, trace
	}
	if !vwapPullbackDynamicEnabled() {
		return base, gapBase, trace
	}
	trace.DynamicOn = true
	today := cntime.DayCompactOf(now)
	hhmm := cntime.In(now).Format("15:04")
	calibCfg := vwapPullbackConfig()
	regime := e.vwapPullbackTodayRegime(now)
	curve, ok := e.vwapCalibCacheGet(today, code)
	if !ok {
		st := e.barStore()
		if st == nil {
			curve = vwapcalib.EmptyCurve()
		} else {
			var reason string
			curve, reason = e.loadVWAPPullbackCurve(st, code, today, calibCfg)
			e.vwapCalibCachePut(today, code, curve, reason)
		}
	}
	eff := vwapcalib.EffectivePct(base, hhmm, regime, curve, calibCfg)
	gap := vwapcalib.EffectiveMaxGap(gapBase, eff.Pct, true, eff.Source)
	trace.PctEff = eff.Pct
	trace.GapEff = gap
	trace.Bucket = eff.Bucket
	trace.Regime = regime
	trace.Source = eff.Source
	trace.Samples = eff.Samples
	return eff.Pct, gap, trace
}
