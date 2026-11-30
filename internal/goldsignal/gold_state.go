// gold_state.go — 黄金信号跨重启状态（§GOLD-LINKAGE）。
//
// 独立 JSON 快照，仿 llm/usage_ledger.go 与 sizing_evo/evo_state.json：
// 单文件、原子写、缺文件/畸形按空态不阻断。不写账号账本、不碰 DB。
// 日界线：state.day 与事件日志一样用北京自然日 cntime.DayCompactOf；
// firstWarDay 是交易日（data.TradingDayDate），只服务于战争分档，不随自然日清零。
// English: restart-safe gold state, additive only.
package goldsignal

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/fileutil"
)

const goldStateVersion = 1

// goldStateShape 落盘形状。
type goldStateShape struct {
	Version   int    `json:"version"`
	Day       string `json:"day"`        // 北京自然日 YYYYMMDD
	FirstWar  string `json:"first_war"`  // 交易日 YYYYMMDD；跨日不清，War=false 才清
	FirstBuy  string `json:"first_buy"`  // RFC3339；同日确认窗不因重启重新计时
	FirstBear string `json:"first_bear"` // RFC3339
}

// statePath 返回状态文件路径。
func (r *Runner) statePath() string { return filepath.Join(r.dataDir, "gold_state.json") }

// loadState 在 NewRunner 中一次性回填；缺文件/畸形按空态。
func (r *Runner) loadState() {
	if r == nil || r.dataDir == "" {
		return
	}
	raw, err := os.ReadFile(r.statePath())
	if err != nil {
		r.stateDay = cntime.DayCompactOf(cntime.Now())
		return
	}
	var st goldStateShape
	if err := json.Unmarshal(raw, &st); err != nil || st.Version != goldStateVersion {
		r.stateDay = cntime.DayCompactOf(cntime.Now())
		return
	}
	r.firstWarDay = st.FirstWar
	r.stateDay = st.Day
	if st.Day != cntime.DayCompactOf(cntime.Now()) {
		// 跨日：分钟级确认窗重置；战争锚点保留。
		return
	}
	if t, err := time.Parse(time.RFC3339, st.FirstBuy); err == nil {
		r.firstBuy = t
	}
	if t, err := time.Parse(time.RFC3339, st.FirstBear); err == nil {
		r.firstBear = t
	}
}

// rollDay 在 RunOnce 开头调用：自然日切换时清确认窗并落盘。
func (r *Runner) rollDay(now time.Time) {
	today := cntime.DayCompactOf(now)
	if r.stateDay == today {
		return
	}
	r.stateDay = today
	r.firstBuy = time.Time{}
	r.firstBear = time.Time{}
	r.saveState()
}

// saveState 原子写状态文件；失败只记日志不阻断信号生产（由调用方忽略返回值）。
func (r *Runner) saveState() {
	if r == nil || r.dataDir == "" {
		return
	}
	st := goldStateShape{
		Version:  goldStateVersion,
		Day:      cntime.DayCompactOf(cntime.Now()),
		FirstWar: r.firstWarDay,
	}
	if !r.firstBuy.IsZero() {
		st.FirstBuy = r.firstBuy.Format(time.RFC3339)
	}
	if !r.firstBear.IsZero() {
		st.FirstBear = r.firstBear.Format(time.RFC3339)
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return
	}
	_ = fileutil.AtomicWrite(r.statePath(), raw, 0644)
}
