// Package eventstudy 五战法研究底座（2026-12-16 §3.4）：事件表、前瞻超额、分层收益与
// walk-forward 折分。全部为纯函数（输入由调用方从 signal_live/fills_effective/daybars 装配），
// 不写生产库；离线报告脚本 scripts/eventstudy_report.py 只消费导出的 JSON。
package eventstudy

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	"quant-trading-v2/internal/data"
)

// Event 一条事件记录（信号日 + 分数 + 板块，用于前瞻收益标签）。
type Event struct {
	Strategy string    `json:"strategy"`
	Code     string    `json:"code"`
	Sector   string    `json:"sector"`
	Day      time.Time `json:"day"`
	Score    float64   `json:"score"`
	Rank     float64   `json:"rank,omitempty"`
	// §NSHAPE-EVENT-QUANT 2026-12-24：可选属性字段（omitempty 保持旧 JSON 反序列化兼容）。
	// State = D1 四态（positive/neutral/negative/pending/absent）；Bucket = 时间桶编号；
	// D2/D3/D4 = 分项得分（用于按状态/分项归因）。
	State  string  `json:"state,omitempty"`
	Bucket int     `json:"bucket,omitempty"`
	D2     float64 `json:"d2,omitempty"`
	D3     float64 `json:"d3,omitempty"`
	D4     float64 `json:"d4,omitempty"`
}

// Bar 日 K 的最小字段集（可由 daybars 装配）。
type Bar struct {
	Day    time.Time `json:"day"`
	Close  float64   `json:"close"`
	Open   float64   `json:"open"`
	High   float64   `json:"high"`
	Low    float64   `json:"low"`
	Amount float64   `json:"amount"`
}

// Label 事件的前瞻标签。
type Label struct {
	Event      Event   `json:"event"`
	Fwd1       float64 `json:"fwd1"`
	Fwd3       float64 `json:"fwd3"`
	Fwd5       float64 `json:"fwd5"`
	Fwd10      float64 `json:"fwd10"`
	Fwd5Excess float64 `json:"fwd5_excess"`
	MFE        float64 `json:"mfe"`
	MAE        float64 `json:"mae"`
}

// BuildEvents 过滤并返回指定战法/日期窗口的事件（按日、分数排序）。
func BuildEvents(all []Event, strategy string, from, to time.Time) []Event {
	out := make([]Event, 0, len(all))
	for _, e := range all {
		if strategy != "" && e.Strategy != strategy {
			continue
		}
		if !from.IsZero() && e.Day.Before(from) {
			continue
		}
		if !to.IsZero() && e.Day.After(to) {
			continue
		}
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Day.Equal(out[j].Day) {
			return out[i].Score > out[j].Score
		}
		return out[i].Day.Before(out[j].Day)
	})
	return out
}

// ForwardReturn 以事件日收盘为基准，horizon 个交易日后的收盘收益（比例）；
// 不足 horizon 根返回 (0,false)。
func ForwardReturn(bars []Bar, eventDay time.Time, horizon int) (float64, bool) {
	idx := -1
	for i, b := range bars {
		if !b.Day.Before(eventDay) {
			idx = i
			break
		}
	}
	if idx < 0 || idx+horizon >= len(bars) {
		return 0, false
	}
	base := bars[idx].Close
	if base <= 0 {
		return 0, false
	}
	return (bars[idx+horizon].Close - base) / base, true
}

// ForwardExcess 计算事件的前瞻超额（fwd1/3/5/10 与相对板块等权 5 日超额、MFE/MAE）。
func ForwardExcess(ev Event, stockBars []Bar, sectorBars []Bar) Label {
	lb := Label{Event: ev}
	for _, h := range []int{1, 3, 5, 10} {
		if r, ok := ForwardReturn(stockBars, ev.Day, h); ok {
			switch h {
			case 1:
				lb.Fwd1 = r
			case 3:
				lb.Fwd3 = r
			case 5:
				lb.Fwd5 = r
			case 10:
				lb.Fwd10 = r
			}
		}
	}
	if r, ok := ForwardReturn(sectorBars, ev.Day, 5); ok {
		lb.Fwd5Excess = lb.Fwd5 - r
	}
	// MFE/MAE：事件日起 5 个交易日内的最大有利/不利偏移
	idx := -1
	for i, b := range stockBars {
		if !b.Day.Before(ev.Day) {
			idx = i
			break
		}
	}
	if idx >= 0 {
		base := stockBars[idx].Close
		if base > 0 {
			end := idx + 5
			if end >= len(stockBars) {
				end = len(stockBars) - 1
			}
			mfe, mae := 0.0, 0.0
			for i := idx; i <= end; i++ {
				if h := (stockBars[i].High - base) / base; h > mfe {
					mfe = h
				}
				if l := (stockBars[i].Low - base) / base; l < mae {
					mae = l
				}
			}
			lb.MFE = mfe
			lb.MAE = mae
		}
	}
	return lb
}

// DecileBin 分层结果一行。
type DecileBin struct {
	Bin      int     `json:"bin"`
	N        int     `json:"n"`
	MeanFwd5 float64 `json:"mean_fwd5"`
	HitRate  float64 `json:"hit_rate"`
	Payoff   float64 `json:"payoff_ratio"`
}

// DecileTable 按分数分位切 10 层，返回各层平均 5 日超额、命中率与盈亏比。
func DecileTable(labels []Label) []DecileBin {
	bins := make([]DecileBin, 10)
	if len(labels) == 0 {
		return bins
	}
	type pair struct {
		score float64
		fwd   float64
	}
	ps := make([]pair, 0, len(labels))
	for _, l := range labels {
		ps = append(ps, pair{l.Event.Score, l.Fwd5Excess})
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].score < ps[j].score })
	sums := make([]float64, 10)
	wins := make([]int, 10)
	gainSum := make([]float64, 10)
	lossSum := make([]float64, 10)
	for i, p := range ps {
		bin := i * 10 / len(ps)
		if bin > 9 {
			bin = 9
		}
		bins[bin].Bin = bin + 1
		bins[bin].N++
		sums[bin] += p.fwd
		if p.fwd > 0 {
			wins[bin]++
			gainSum[bin] += p.fwd
		} else {
			lossSum[bin] += -p.fwd
		}
	}
	for i := range bins {
		if bins[i].N > 0 {
			bins[i].MeanFwd5 = sums[i] / float64(bins[i].N)
			bins[i].HitRate = float64(wins[i]) / float64(bins[i].N)
		}
		avgWin := 0.0
		if wins[i] > 0 {
			avgWin = gainSum[i] / float64(wins[i])
		}
		lossN := bins[i].N - wins[i]
		avgLoss := 0.0
		if lossN > 0 {
			avgLoss = lossSum[i] / float64(lossN)
		}
		if avgLoss > 0 {
			bins[i].Payoff = avgWin / avgLoss
		}
	}
	return bins
}

// Fold 一折 walk-forward 输入/输出（训练区间结束后的 embargo 交易日由调用方剔除）。
type Fold struct {
	TrainFrom time.Time `json:"train_from"`
	TrainTo   time.Time `json:"train_to"`
	ValidFrom time.Time `json:"valid_from"`
	ValidTo   time.Time `json:"valid_to"`
	TestFrom  time.Time `json:"test_from"`
	TestTo    time.Time `json:"test_to"`
}

// WalkForward 按日期把事件切成训练/验证/测试三段，返回每段的 5 日平均超额与样本数。
func WalkForward(events []Event, labels map[string]Label, f Fold, embargoDays int) map[string]interface{} {
	cut := func(from, to time.Time) (int, float64) {
		n := 0
		sum := 0.0
		for _, e := range events {
			if e.Day.Before(from) || !e.Day.Before(to) {
				continue
			}
			if lb, ok := labels[eventKey(e)]; ok {
				n++
				sum += lb.Fwd5Excess
			}
		}
		mean := 0.0
		if n > 0 {
			mean = sum / float64(n)
		}
		return n, mean
	}
	embargo := time.Duration(embargoDays) * 24 * time.Hour
	tn, tm := cut(f.TrainFrom, f.TrainTo.Add(-embargo))
	vn, vm := cut(f.ValidFrom, f.ValidTo.Add(-embargo))
	en, em := cut(f.TestFrom, f.TestTo)
	return map[string]interface{}{
		"train": map[string]interface{}{"n": tn, "mean_fwd5_excess": tm},
		"valid": map[string]interface{}{"n": vn, "mean_fwd5_excess": vm},
		"test":  map[string]interface{}{"n": en, "mean_fwd5_excess": em},
		"sharpe_like": map[string]interface{}{
			"test_mean":   em,
			"test_sample": en,
			"abs_mean":    math.Abs(em),
		},
	}
}

func eventKey(e Event) string {
	return e.Strategy + "|" + e.Code + "|" + e.Day.Format("2006-01-02")
}

// LabelKey 导出事件标签映射键（与 WalkForward 内部 eventKey 同一拼法），供外部装配
// labels map 时无需复制私有拼法。English: exported label-map key matching eventKey.
func LabelKey(e Event) string { return eventKey(e) }

// BuildLabels 对一批事件按代码/板块日K装配前瞻标签（纯函数，不读库不写库；数据由调用方从
// signal_live/fills_effective/daybars 只读装配，调用方再 WriteArtifact 落报告）。
func BuildLabels(events []Event, stockBars map[string][]Bar, sectorBars map[string][]Bar) []Label {
	out := make([]Label, 0, len(events))
	for _, ev := range events {
		sb := stockBars[ev.Code]
		sec := sectorBars[ev.Sector]
		out = append(out, ForwardExcess(ev, sb, sec))
	}
	return out
}

// Report 一份事件研究报告（可直接 JSON 落 artifacts/research/<strategy>_<date>.json）。
type Report struct {
	Strategy    string                 `json:"strategy"`
	Date        string                 `json:"date"`
	CapturedAt  string                 `json:"captured_at,omitempty"`
	N           int                    `json:"n"`
	Labels      []Label                `json:"labels"`
	Deciles     []DecileBin            `json:"deciles"`
	WalkForward map[string]interface{} `json:"walk_forward,omitempty"`
}

// WriteArtifact 把报告落离线研究产物目录（artifacts/research），绝不写生产库。
func WriteArtifact(rootDir, strategy, date string, report Report) (string, error) {
	dir := filepath.Join(rootDir, "artifacts", "research")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	body, err := json.Marshal(report)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, strategy+"_"+date+".json")
	if err := data.AtomicWrite(path, body, 0o644); err != nil {
		return "", err
	}
	return path, nil
}
