// flow_cloud.go — §FLOW-INGEST-PUSH（S5）引擎读侧 cloud-first。
//
// 只在真正注入了研究库（d1Store）时才查云端快照；查询 miss/错误只返回 ok=false，
// 由 fillFlowMoney 回落既有 legacy 链（节点→中继→直连），绝不中断引擎或伪造空读数。
// English: cloud-first read wrappers with silent abstention and legacy fallback.
package engine

import (
	"log"
	"strings"
	"time"

	"quant-trading-v2/internal/data"
)

// cloudFlowSourceAvailable 装配注入判据：不探测表存在，miss 自然回落。
func (e *Engine) cloudFlowSourceAvailable() bool { return e != nil && e.d1Store != nil }

// cloudMarketFlow 读当日完成态大盘快照。日期仍由 fillFlowMoney 既有的当日校验再判一次。
func (e *Engine) cloudMarketFlow(now time.Time, today string) (*data.FlowDay, bool) {
	if !e.cloudFlowSourceAvailable() {
		return nil, false
	}
	m, ok := e.d1Store.GetCompleteFlowMarketSnapshot(storeDay(today), now)
	if !ok {
		return nil, false
	}
	date := strings.TrimSpace(m.FlowDate)
	if len(date) == 8 {
		date = date[:4] + "-" + date[4:6] + "-" + date[6:8]
	}
	if len(date) < 10 {
		return nil, false
	}
	fd := &data.FlowDay{
		Date: date, MainNet: m.MainNet, SmallNet: m.SmallNet, MediumNet: m.MediumNet,
		LargeNet: m.LargeNet, SuperLargeNet: m.SuperLargeNet,
		HasMainPct: m.MainPct != nil,
	}
	if m.MainPct != nil {
		fd.MainPct = *m.MainPct
	}
	log.Printf("[engine] §FLOW-INGEST cloud market hit phase=%s day=%s", m.Phase, m.TradeDate)
	return fd, true
}

// cloudSectorFlow 读当日完成态板块快照；gain_2d/event_desc 留零值，不伪造。
func (e *Engine) cloudSectorFlow(now time.Time, today string) ([]data.SectorInfo, bool) {
	if !e.cloudFlowSourceAvailable() {
		return nil, false
	}
	rows, ok := e.d1Store.GetCompleteFlowSectorSnapshot(storeDay(today), now)
	if !ok || len(rows) == 0 {
		return nil, false
	}
	out := make([]data.SectorInfo, 0, len(rows))
	for _, r := range rows {
		out = append(out, data.SectorInfo{
			Code: r.Code, Name: r.Name, ChangePct: r.ChangePct, LimitupCnt: r.LimitupCnt,
			VolumeRank: r.VolumeRank, Amount: r.Amount, NetInflow: r.NetInflow,
			Turnover: r.Turnover, FlowPctBps: r.FlowPctBps,
		})
	}
	log.Printf("[engine] §FLOW-INGEST cloud sector hit n=%d day=%s", len(out), rows[0].TradeDate)
	return out, true
}

// storeDay 把 YYYY-MM-DD 归一成紧凑 YYYYMMDD（读侧只接受紧凑键）。
func storeDay(day string) string {
	d := strings.TrimSpace(day)
	if len(d) >= 10 && d[4] == '-' && d[7] == '-' {
		return d[:4] + d[5:7] + d[8:10]
	}
	return d
}
