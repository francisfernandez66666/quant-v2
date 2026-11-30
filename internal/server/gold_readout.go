// gold_readout.go — §Dashboard 黄金判断条（2026-11-30）
//
// GET /api/gold/readout — 返回最近一轮 goldsignal 的黄金双源判断快照：
// 北京时间、宏观结论（Bias/Summary）、沪金(AU0)与伦敦金(XAU)的现价/涨跌幅/
// 支撑压力位与方向（bullish/bearish/neutral）。纯只读，不触发任何下单或状态写入。
// 数据由 cmd/quant 的 15s goldsignal 轮询在 RunOnce 内装配；交易窗口外不刷新，
// 快照自带 as_of/beijing_time，前端据此诚实展示判断时刻，缺数一律显示「—」。
// English: read-only gold readout for the Dashboard (macro bias + AU0/XAU quotes and
// per-instrument direction), assembled by the goldsignal runner; never places orders.
package server

import (
	"net/http"

	"quant-trading-v2/internal/goldsignal"
)

// handleGoldReadout 处理 GET /api/gold/readout：直接返回 goldsignal 包的原子快照。
func (s *Server) handleGoldReadout(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, goldsignal.LatestReadout())
}
