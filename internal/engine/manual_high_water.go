// manual_high_water.go — §MANUAL-ANCHOR-HIGH（2026-12-04）手动账「期间最高价」的云端写入腿。
//
// 背景：手动维护的持仓以前没有 highest_price 这一列，屏上恒显示 ¥0.00，移动止盈与回撤读数
// 都缺一个分母。本腿每轮按现价把该码的最高价抬高（只增不减），写的是 manual_positions，
// **绝不**碰 real_positions（两本账互串一次就再也分不清哪行是柜台证据）。
//
// 三条纪律（改动前先读）：
//  1. **取价不许直接读 exitQuotes**：那是本轮打分池快照，手动账里的票不一定在池里——
//     不在池就永远取不到价，最高价永远不动，而屏上只是看起来「今天没创新高」。
//     统一走 ensureQuotesForCodes（入池 → 5s 快照 → 单查），与个股 dispatch / 黄金桥接同一条链。
//  2. **两套代码形状不许混用**：manual_positions.ts_code 带后缀（600580.SH），而 fetcher 的
//     监控池/快照/单查一律用裸 6 位码。取价传 store.PureCode(...)，写库传原 ts_code；
//     混用的现场表现是"每轮都补不到价、成本/最高价一动不动，日志一个错都不报"。
//  3. **开关在建连取价之前判**：关掉就是一次行情查询都不发（不是"发了但不写"）——
//     后者会在盘中白烧上游配额，且日志上看不出它其实没生效。
package engine

import (
	"log"

	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// raiseManualHighWater 把手动账持仓的期间最高价按现价抬高（只增不减、缺价跳过）。
//
// 调用时机：打分轮里 `acctBook := accountBookFor(...)` 与空仓早退之后，且仅当
// `acctBook.PositionsSource == accountSourceManual` 时调用（柜台账由
// persistLiveSellAnchors → RaiseRealPositionHigh 写，两本账各写各的）。
// English: monotonic high-water raise for the manual book only, priced via the shared quote chain.
func (e *Engine) raiseManualHighWater(uid string, positions []store.RealPosition) {
	if e == nil || len(positions) == 0 {
		return
	}
	e.mu.RLock()
	cm := e.cfgMgr
	f := e.fetcher
	rs := e.realStore
	e.mu.RUnlock()
	if cm == nil || f == nil || rs == nil {
		return
	}
	// 开关最先判：关掉就一次行情查询都不发（见文件头第 3 条）。
	if !cm.Get().Runtime.ManualHighWaterOn() {
		return
	}

	// 裸码 → 原 ts_code：取价用前者、写库用后者（见文件头第 2 条）。
	byBare := make(map[string]string, len(positions))
	codes := make([]string, 0, len(positions))
	for _, p := range positions {
		bare := store.PureCode(p.TsCode)
		if bare == "" || p.Qty <= 0 {
			continue
		}
		if _, dup := byBare[bare]; dup {
			continue
		}
		byBare[bare] = p.TsCode
		codes = append(codes, bare)
	}
	if len(codes) == 0 {
		return
	}

	quotes := make(map[string]*data.StockInfo, len(codes))
	ensureQuotesForCodes(f, codes, quotes)

	for _, bare := range codes {
		q := quotes[bare]
		if q == nil || q.Price <= 0 {
			// 缺价跳过：绝不补 0、绝不写 0（0 会让回撤读数与移动止盈整条线失明）。
			continue
		}
		if _, err := rs.RaiseManualPositionHigh(uid, byBare[bare], q.Price); err != nil {
			// 写失败只记一行：这是展示/留痕腿，不许因为一行写不进去就中断整轮打分。
			log.Printf("[manual-book] §MANUAL-ANCHOR-HIGH 抬高最高价失败 %s(%.2f)：%v", byBare[bare], q.Price, err)
		}
	}
}

// syncCostReplaySwitch §COST-BASIS：把账号级 `cost_basis_replay` 生效值同步到存储层。
//
// 为什么放在打分轮而不是启动时：这条开关是**回滚出口**，按下之后应当"下一笔成交就生效"，
// 而不是"重启 quant 才生效"。走每轮一次（5s）的**按账号**登记，成本可忽略。
func (e *Engine) syncCostReplaySwitch(uid string, rs *store.DB) {
	if e == nil || rs == nil {
		return
	}
	e.mu.RLock()
	cm := e.cfgMgr
	e.mu.RUnlock()
	if cm == nil {
		return
	}
	if q := cm.GetQMTConfigFor(uid); q != nil {
		rs.SetCostReplayEnabled(uid, q.CostBasisReplayOn())
	}
}
