// risk_gates.go — §WS-C 风控闸口状态端点：当日 risk_gates 命中明细 + 配置开关状态，
// 供前端「风控闸口状态」卡片与审计。English: §WS-C risk-gate status endpoint — today's gate hit
// details for the front-end gate card and audits.
package server

import (
	"net/http"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/risk"
	"quant-trading-v2/internal/store"
)

// handleRiskGates §WS-C 风控闸口状态（GET /api/risk/gates?day=YYYY-MM-DD，admin 权限）：
// 返回当日每闸命中计数与最近原因（risk_gates 表），以及各闸当前开关状态（qmt.risk_gate 生效配置）。
// English: §WS-C risk-gate status endpoint — per-gate hit counts/reasons for a day plus the enabled
// switch states read from the effective qmt.risk_gate config.
func (s *Server) handleRiskGates(w http.ResponseWriter, r *http.Request) {
	day := r.URL.Query().Get("day")
	if day == "" {
		day = cntime.In(time.Now()).Format("2006-01-02")
	}
	db := s.realDB()
	if db == nil {
		writeError(w, 503, "real book not available")
		return
	}
	rows, err := db.RiskGateDay(day, 200)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	switches := map[string]bool{}
	// §0926E2E-4B：缺配置健康度信号随开关态一起下发——默认关六闸全关＝该账号一条都没配过，
	// 前端据此在闸口卡亮告警条（保持默认关的裁决不变，只把裸奔状态变得可见）。
	disabled := []string{}
	configUnset := false
	if u := s.operatorID(); u != "" {
		if ctrl := s.qmtCtrlFor(u); ctrl != nil {
			rg := ctrl.Config().RiskGate
			switches["any_enabled"] = rg.AnyEnabled()
			switches["day_loss"] = rg.DayLossLimitPct > 0
			switches["concentration"] = rg.SingleStockValuePct > 0
			switches["stale_quote"] = rg.StaleQuoteMs > 0
			switches["limit_up_block_buy"] = rg.LimitUpBlockBuy
			// §A5-常开：展示"生效值"而非"配置值"——未配置时跌停追卖闸即为开（owner 裁决 2026-09-26）。
			switches["limit_down_block_sell"] = rg.LimitDownBlockSellEnabled()
			// §AUDIT-PM 2026-09-15 单笔金额绝对帽开关（保存即生效，不走开关队列）
			switches["max_order_amount"] = rg.MaxOrderAmount > 0
			// §GATES-COVERAGE（2026-11-01）：行业/概念敞口与六道同族（零值即不评估），
			// 之前既不在 switches 也不在 disabled_gates ⇒ 前端标签组与黄条都看不见它们。
			switches["sector_exposure"] = rg.SectorValuePct > 0
			switches["concept_exposure"] = rg.ConceptValuePct > 0
			disabled = rg.DisabledGates()
			configUnset = rg.GatesConfigUnset()
		}
	}
	// §F-5（20260917）无命中时 RiskGateDay 返回 nil slice，JSON 序列化成 null，
	// 前端 riskGates.gates.length 会抛 TypeError 把量化页整页搞崩——此处固定为空数组。
	if rows == nil {
		rows = []store.RiskGateHit{}
	}
	// §RISK-GATES-EXPLICIT（2026-12-11）：当日命中次数最高的那道闸（"今天主要被什么拦"），
	// 以及**全闸名单**（risk.AllRiskGates() 唯一真源）。top_gate 只在有命中时给出（空日 → 空对象，
	// 前端据此显示"今日无拦截"），绝不拿 0 次命中的闸冒充"最高"。hits 与门名同时给出，方便前端直接渲染。
	// English: the most-hit gate today plus the authoritative full gate list. top_gate is empty on a
	// zero-hit day (never a fake 0-hit pick), and the list comes from the single source of truth.
	topGate := map[string]interface{}{}
	for _, row := range rows {
		cur, ok := topGate["hits"].(int)
		if !ok || row.Hits > cur {
			topGate = map[string]interface{}{"gate": row.Gate, "hits": row.Hits, "reason": row.LastReason}
		}
	}
	writeJSON(w, 200, map[string]interface{}{
		"day": day, "gates": rows, "switches": switches,
		"disabled_gates": disabled, "gates_config_unset": configUnset,
		"top_gate":  topGate,
		"all_gates": risk.AllRiskGates(),
		"time":      cntime.Now().Format("15:04:05"),
	})
}
