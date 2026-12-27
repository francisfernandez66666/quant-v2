// ths_adj_math.go — 同花顺复权事件合并与日度累计因子纯函数（§ADJ-HITHINK）。
// 唯一公式实现：dataload 重建、读侧核对、审计都调用这里的函数，禁止第二份乘数公式。
package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// ThsAdjEvent 标准化后的单条复权事件（同一 ts_code+ex_date 已合并）。
type ThsAdjEvent struct {
	TsCode     string  `json:"ts_code"`
	ExDate     string  `json:"ex_date"`
	Dividend   float64 `json:"dividend"`
	BonusRatio float64 `json:"bonus_ratio"`
	AllotRatio float64 `json:"allot_ratio"`
	AllotPrice float64 `json:"allot_price"`
}

// ThsAdjPoint 日度累计因子点（锚定首日=1）。
type ThsAdjPoint struct {
	Date   string
	Factor float64
}

// ThsAdjChange 发生乘数变化的交易日。
type ThsAdjChange struct {
	Date       string
	ExDate     string
	Mult       float64
	EventCount int
}

// ThsAdjBuildError 因子构建严格错误（缺前收/参考价非正/乘数小于 1 等）。
type ThsAdjBuildError struct {
	Code   string
	ExDate string
	Reason string
}

// Error 返回构建错误的可读描述（代码/除权日/原因）。
// English: Error formats the build error with code/ex-date/reason.
func (e *ThsAdjBuildError) Error() string {
	return fmt.Sprintf("ths adj build %s %s: %s", e.Code, e.ExDate, e.Reason)
}

func validAdjEventDate(s string) bool {
	if len(s) != 8 {
		return false
	}
	for i := 0; i < 8; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	_, err := strconv.Atoi(s)
	return err == nil
}

func finiteNonNeg(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 }
func finiteAny(v float64) bool    { return !math.IsNaN(v) && !math.IsInf(v, 0) }
func finitePos(v float64) bool    { return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 }

// GroupThsAdjEvents 合并同一 (ts_code, ex_date) 的事件并校验字段有限、日期合法；
// 除 bonus_ratio 外必须非负。bonus_ratio 允许为负：同花顺 dump 用负 per_share_bonus
// 表示历史缩股（如 000887.SZ 2007、600381.SH 2014），属合法公司行为；但因子公式尚不
// 支持覆盖期内缩股（负送转由 AdjEventMultiplier 拒绝），覆盖首日之前的事件只入事件表
// 与 events_hash，不参与逐日因子展开。
func GroupThsAdjEvents(events []ThsAdjEvent) ([]ThsAdjEvent, error) {
	type agg struct {
		ev       ThsAdjEvent
		allotNum float64
		allotDen float64
	}
	m := map[string]*agg{}
	for _, ev := range events {
		ev.TsCode = strings.TrimSpace(ev.TsCode)
		ev.ExDate = strings.TrimSpace(ev.ExDate)
		if ev.TsCode == "" || !validAdjEventDate(ev.ExDate) {
			return nil, &ThsAdjBuildError{Code: ev.TsCode, ExDate: ev.ExDate, Reason: "bad_event_date"}
		}
		if !finiteNonNeg(ev.Dividend) || !finiteAny(ev.BonusRatio) || !finiteNonNeg(ev.AllotRatio) || !finiteNonNeg(ev.AllotPrice) {
			return nil, &ThsAdjBuildError{Code: ev.TsCode, ExDate: ev.ExDate, Reason: "bad_event_value"}
		}
		k := ev.TsCode + "\x00" + ev.ExDate
		a := m[k]
		if a == nil {
			a = &agg{ev: ThsAdjEvent{TsCode: ev.TsCode, ExDate: ev.ExDate}}
			m[k] = a
		}
		a.ev.Dividend += ev.Dividend
		a.ev.BonusRatio += ev.BonusRatio
		a.ev.AllotRatio += ev.AllotRatio
		a.allotNum += ev.AllotPrice * ev.AllotRatio
		a.allotDen += ev.AllotRatio
	}
	out := make([]ThsAdjEvent, 0, len(m))
	for _, a := range m {
		if a.allotDen > 0 {
			a.ev.AllotPrice = a.allotNum / a.allotDen
		}
		out = append(out, a.ev)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TsCode != out[j].TsCode {
			return out[i].TsCode < out[j].TsCode
		}
		return out[i].ExDate < out[j].ExDate
	})
	return out, nil
}

// AdjEventMultiplier 事件日乘数：P_ref=(P_prev-D+A_num)/(1+B+R), m=P_prev/P_ref。
// 严格版：缺前收/参考价非正/非有限/m<1-1e-9 均返回 error，绝不静默返回 1。
func AdjEventMultiplier(prevClose float64, ev ThsAdjEvent) (float64, error) {
	if !finitePos(prevClose) {
		return 0, &ThsAdjBuildError{Code: ev.TsCode, ExDate: ev.ExDate, Reason: "prev_close_missing"}
	}
	if !finiteNonNeg(ev.Dividend) || !finiteNonNeg(ev.BonusRatio) || !finiteNonNeg(ev.AllotRatio) || !finiteNonNeg(ev.AllotPrice) {
		return 0, &ThsAdjBuildError{Code: ev.TsCode, ExDate: ev.ExDate, Reason: "bad_event_value"}
	}
	d := ev.Dividend
	b := ev.BonusRatio
	r := ev.AllotRatio
	pRef := (prevClose - d + ev.AllotPrice*r) / (1 + b + r)
	if math.IsNaN(pRef) || math.IsInf(pRef, 0) {
		return 0, &ThsAdjBuildError{Code: ev.TsCode, ExDate: ev.ExDate, Reason: "bad_multiplier"}
	}
	if pRef <= 0 {
		return 0, &ThsAdjBuildError{Code: ev.TsCode, ExDate: ev.ExDate, Reason: "nonpositive_ref"}
	}
	m := prevClose / pRef
	if math.IsNaN(m) || math.IsInf(m, 0) {
		return 0, &ThsAdjBuildError{Code: ev.TsCode, ExDate: ev.ExDate, Reason: "bad_multiplier"}
	}
	if m < 1-1e-9 {
		return 0, &ThsAdjBuildError{Code: ev.TsCode, ExDate: ev.ExDate, Reason: "multiplier_below_one"}
	}
	return m, nil
}

// thsAdjEventNoop 判断事件是否为无任何有效成分的全零事件（无分红/无送转/无配股）。
// 这类事件仍保留在事件表与 events_hash 中用于可观测性，但不能产生因子变化日
// （否则 CheckThsAdjSeries 会在无操作日要求因子变化，误报 missing_event_change）。
func thsAdjEventNoop(ev ThsAdjEvent) bool {
	return ev.Dividend == 0 && ev.BonusRatio == 0 && ev.AllotRatio == 0
}

// thsAdjEventEffective 事件是否包含有效公司行为成分（非全零无操作事件）。
func thsAdjEventEffective(ev ThsAdjEvent) bool { return !thsAdjEventNoop(ev) }

// thsAdjHasEffectiveEvent 判断 (prevDate, date] 内是否存在有效公司行为事件（映射到该交易日）。
func thsAdjHasEffectiveEvent(events []ThsAdjEvent, prevDate, date string) bool {
	for _, ev := range events {
		if ev.ExDate > prevDate && ev.ExDate <= date && thsAdjEventEffective(ev) {
			return true
		}
	}
	return false
}

// BuildThsAdjSeries 按日期序列生成累计因子：首日锚定 1.0；仅 ex_date > dates[0] 的事件，
// 映射到首个 >= ex_date 的交易日并乘入前一交易日收盘计算出的乘数。无事件返回全 1.0；
// 全零无操作事件不产生因子变化（事件仍由调用方保留在事件表与 events_hash）。
func BuildThsAdjSeries(dates []string, closes map[string]float64, events []ThsAdjEvent) ([]ThsAdjPoint, []ThsAdjChange, error) {
	if len(dates) == 0 {
		return []ThsAdjPoint{}, []ThsAdjChange{}, nil
	}
	merged, err := GroupThsAdjEvents(events)
	if err != nil {
		return nil, nil, err
	}
	// 按映射交易日聚合（可能多个除权日落在同一交易日之前）。
	type dayEv struct {
		mult  float64
		ex    string
		count int
	}
	byIdx := map[int]*dayEv{}
	first := dates[0]
	for _, ev := range merged {
		if thsAdjEventNoop(ev) {
			continue // 全零无操作事件：保留在事件表/hash，不影响逐日因子
		}
		if ev.ExDate <= first {
			continue // 首日前事件已含在首日收盘价中
		}
		idx := sort.SearchStrings(dates, ev.ExDate)
		if idx >= len(dates) {
			continue // 未来事件：不应用
		}
		if idx == 0 {
			continue
		}
		prevDate := dates[idx-1]
		prevClose, ok := closes[prevDate]
		if !ok || !finitePos(prevClose) {
			return nil, nil, &ThsAdjBuildError{Code: ev.TsCode, ExDate: ev.ExDate, Reason: "prev_close_missing"}
		}
		m, err := AdjEventMultiplier(prevClose, ev)
		if err != nil {
			return nil, nil, err
		}
		de := byIdx[idx]
		if de == nil {
			de = &dayEv{mult: 1, ex: ev.ExDate}
			byIdx[idx] = de
		}
		de.mult *= m
		de.count++
		if ev.ExDate > de.ex {
			de.ex = ev.ExDate
		}
	}
	points := make([]ThsAdjPoint, len(dates))
	changes := make([]ThsAdjChange, 0, len(byIdx))
	cur := 1.0
	for i, dt := range dates {
		if de := byIdx[i]; de != nil {
			cur *= de.mult
			changes = append(changes, ThsAdjChange{Date: dt, ExDate: de.ex, Mult: de.mult, EventCount: de.count})
		}
		points[i] = ThsAdjPoint{Date: dt, Factor: cur}
	}
	return points, changes, nil
}

// CheckThsAdjSeries 读侧/审计共用校验：点数一致、因子有限>0、单调不降、
// 变化仅出现在事件映射日且乘数等于重算值。
func CheckThsAdjSeries(tsCode string, dates []string, closes map[string]float64, factors []float64, events []ThsAdjEvent) []ThsAdjIssue {
	var issues []ThsAdjIssue
	if len(factors) != len(dates) {
		return []ThsAdjIssue{{TsCode: tsCode, Reason: "missing_factor", HfqRet: float64(len(factors)), RawRet: float64(len(dates))}}
	}
	for i := range factors {
		if math.IsNaN(factors[i]) || math.IsInf(factors[i], 0) {
			issues = append(issues, ThsAdjIssue{TsCode: tsCode, Date: dates[i], Reason: "bad_factor"})
		} else if factors[i] <= 0 {
			issues = append(issues, ThsAdjIssue{TsCode: tsCode, Date: dates[i], Reason: "nonpositive_factor"})
		}
	}
	pts, changes, err := BuildThsAdjSeries(dates, closes, events)
	if err != nil {
		reason := "multiplier_mismatch"
		if be, ok := err.(*ThsAdjBuildError); ok {
			switch be.Reason {
			case "prev_close_missing":
				reason = "missing_factor"
			case "nonpositive_ref", "multiplier_below_one", "bad_event_value", "bad_multiplier", "bad_event_date":
				reason = "multiplier_mismatch"
			}
		}
		issues = append(issues, ThsAdjIssue{TsCode: tsCode, Date: dates[0], Reason: reason, Dev: 1})
		return issues
	}
	changeSet := map[string]bool{}
	for _, c := range changes {
		changeSet[c.Date] = true
	}
	for i := range factors {
		if math.IsNaN(factors[i]) || math.IsInf(factors[i], 0) || factors[i] <= 0 {
			continue // 已记
		}
		if i > 0 && factors[i] < factors[i-1]-1e-10 {
			issues = append(issues, ThsAdjIssue{TsCode: tsCode, Date: dates[i], PrevDate: dates[i-1], Reason: "factor_decrease"})
		}
		prev := 1.0
		if i > 0 {
			prev = factors[i-1]
		}
		gotRatio := factors[i] / prev
		expRatio := pts[i].Factor
		if i > 0 {
			expRatio = pts[i].Factor / pts[i-1].Factor
		}
		changed := math.Abs(gotRatio-1) > 1e-10
		if changeSet[dates[i]] {
			if !changed {
				issues = append(issues, ThsAdjIssue{TsCode: tsCode, Date: dates[i], Reason: "missing_event_change"})
			} else if math.Abs(gotRatio-expRatio) > 1e-7*math.Max(1, expRatio) {
				issues = append(issues, ThsAdjIssue{TsCode: tsCode, Date: dates[i], Reason: "multiplier_mismatch", Dev: gotRatio - expRatio})
			}
		} else if changed {
			issues = append(issues, ThsAdjIssue{TsCode: tsCode, Date: dates[i], Reason: "unexpected_change", Dev: gotRatio - 1})
		}
		if i == 0 && math.Abs(factors[i]-1) > 1e-9 {
			issues = append(issues, ThsAdjIssue{TsCode: tsCode, Date: dates[i], Reason: "multiplier_mismatch", Dev: factors[i] - 1})
		}
	}
	return issues
}

// thsAdjEventsHash 对合并后事件按 ts_code/ex_date 排序的规范串做 sha256。
func thsAdjEventsHash(events []ThsAdjEvent) (string, error) {
	merged, err := GroupThsAdjEvents(events)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, ev := range merged {
		line := fmt.Sprintf("%s|%s|%.10f|%.10f|%.10f|%.10f\n",
			ev.TsCode, ev.ExDate, ev.Dividend, ev.BonusRatio, ev.AllotRatio, ev.AllotPrice)
		h.Write([]byte(line))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// thsAdjEventPayloadHash 对规范化原始事件行排序后做 sha256（用于更正检测）。
func thsAdjEventPayloadHash(ev ThsAdjEvent) string {
	b, _ := json.Marshal([]any{ev.TsCode, ev.ExDate, ev.Dividend, ev.BonusRatio, ev.AllotRatio, ev.AllotPrice})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
