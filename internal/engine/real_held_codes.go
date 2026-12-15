package engine

// 本文件是 §POOL-REAL（2026-12-15）的唯一取数点：把**券商真仓**（live.db.real_positions）
// 转成"裸 6 位码"清单，供监控池 / 打分池 / 卖出评估三条腿共用。
//
// 为什么需要这个文件（缺陷成因，改前必读）：
// 云端此前的"持仓"腿一律读 report.json（手动账本，Status=="持仓中"），而券商回报只写
// real_positions、从不写 report.json。于是"券商买进来的票"既不进 5s 行情池 ⇒ 取不到价 ⇒
// 卖出裁决/纪律探针全都在"缺价 continue"的路径上静默弃权（生产实测 000995.SZ 一整天
// 0 条 sell-judge 行、0 条 signal_decisions，而 report.json 里根本没有它）。
//
// 三条铁律（门禁 §339 各有一枚锁盯着）：
//  1. 后缀必须剥净，且只认 store.PureCode —— real_positions.TsCode 是 `000995.SZ`，
//     而 Fetcher / mergeCodes / strategy_engine.Evaluate / 快照 key 全是裸 6 位。
//     用 engine.normalizeCode 会破坏 signal_id 幂等键口径（它切第一个点），**禁止**。
//  2. 失败必须把 err 交回调用方 —— 这条腿曾经静默过一次，代价是一整天的卖出链失效。
//     helper 自己不打日志（不知道调用方是谁），调用方逐个打 §POOL-REAL 日志。
//  3. 只过滤 qty>0；不做排序以外的任何加工（排序由 SQL 的 ORDER BY ts_code 保证）。
//
// English: the single code path that turns broker truth (`real_positions`) into bare 6-digit
// codes shared by the monitor pool, the scoring pool and the sell-evaluation legs. The cloud
// pool used to read only the manual ledger (`report.json`), so broker-bought positions never
// got a quote and the whole sell chain silently abstained on "price missing".

import (
	"log"

	"quant-trading-v2/internal/store"
)

// realHeldCodes 取券商真仓的裸码清单（只含 qty>0 的行）。
//
// uid==""  ⇒ 全账号语义（启动期 baseStocks 与"全账号并集"的持仓腿）；
// uid!=""  ⇒ 按账号（RealPositionsForUser，SQL 语义是 user_id=” OR user_id=?，
//
//	即**包含遗留全局行**——与 engine.go 主循环 :5384 的既有口径一致，刻意不改）。
//
// 返回值保持 SQL 的 `ORDER BY ts_code` 顺序、已去空串；**不去重**（同一个裸码理论上只会有
// 一行，调用方都走 mergeCodes/set 去重，这里不做第二份去重逻辑以免掩盖数据异常）。
//
// English: bare-code list of broker positions with qty>0; empty uid means all accounts.
func realHeldCodes(rs *store.DB, uid string) ([]string, error) {
	if rs == nil {
		// 未装配实盘账本（&Engine{} 直构的用例、无物理机的账号）不是错误：返回空集，err=nil。
		return nil, nil
	}
	var (
		ps  []store.RealPosition
		err error
	)
	if uid == "" {
		ps, err = rs.RealPositions()
	} else {
		ps, err = rs.RealPositionsForUser(uid)
	}
	if err != nil {
		// 绝不在这里吞掉：调用方必须能打日志、也必须知道"这一轮池子缺了真仓"。
		return nil, err
	}
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		// 清仓后的僵尸行（qty=0）不入池：它们没有持仓、也没有可卖量，
		// 拉进池子只会白白多一份 5s 轮询与打分开销。
		if p.Qty <= 0 {
			continue
		}
		// 后缀归一只走 store.PureCode（见文件头铁律 1）。
		c := store.PureCode(p.TsCode)
		if c == "" {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

// RealHeldCodesAll 是 realHeldCodes 的全账号导出包装（uid=""）。
//
// 存在的唯一理由：施工点 A2 在 `cmd/quant/main.go`（启动期 baseStocks），
// 那里不能反向依赖未导出函数，也不该把这段逻辑复制第二份。
//
// English: exported wrapper used by cmd/quant at startup (all-account semantics).
func RealHeldCodesAll(rs *store.DB) ([]string, error) {
	return realHeldCodes(rs, "")
}

// heldWithRealPositions 返回本轮"持仓腿"：手动账本（report.json）∪ 券商真仓（real_positions）。
//
// 为什么收成一处（门禁 §339 ⑦ 盯着它）：三个调用点——近实时打分池的持仓项、近实时卖出评估
// （scoring_loop.go）、主循环卖出评估（engine.go）——原本各写一份 mergeCodes 表达式。三份复制
// 迟早会漂移，而任何一处漏并真仓，都会回到本方案要修的那个形态（真仓票无行情 ⇒ 卖出链静默弃权）。
//
// uid=="" 时回退全账号口径（与既有 `e.rpt.HeldPositionCodes()` 语义一致：共享引擎/运营账号）。
//
// English: the single "holdings leg" — manual ledger ∪ broker truth — shared by the scoring pool and
// both sell-evaluation sites; a drift in any copy is exactly the bug this change fixes.
func (e *Engine) heldWithRealPositions() []string {
	e.mu.RLock()
	rpt := e.rpt
	uid := e.userID
	e.mu.RUnlock()
	var manual []string
	if rpt != nil {
		if uid == "" {
			manual = rpt.HeldPositionCodes()
		} else {
			manual = rpt.HeldPositionCodesFor(uid)
		}
	}
	// 失败由 realHeldCodesForUser 自己打 §POOL-REAL 日志并返回 nil：本轮按"只有手动账本"算。
	return mergeCodes(manual, e.realHeldCodesForUser(uid))
}

// realHeldCodesForUser 是引擎侧的统一入口：自己取 realStore、自己打失败日志。
//
// 与 helper 的分工：helper 负责取数与归一（纯函数风格、不打日志），本包装负责
// "引擎没装配库 / 库读不出来"这两种运行态，并**保证失败不会被静默吞掉**——
// 返回 nil 让本轮照常跑（池少几只不等于整轮失败），但日志必须留下痕迹。
//
// 为什么允许返回 nil 而不中断本轮：打分/卖出是整轮串行链路，真仓读失败不该让
// 全市场的自选与纸面持仓一起停摆；而 §POOL-REAL 日志 + 门禁 §339 ⑥ 保证它看得见。
//
// English: engine-side wrapper — resolves realStore, logs failures, never blocks the round.
func (e *Engine) realHeldCodesForUser(uid string) []string {
	e.mu.RLock()
	rs := e.realStore
	e.mu.RUnlock()
	if rs == nil {
		// 未装配实盘账本属正常形态（无物理机账号 / 单测直构），不打日志避免每轮刷屏。
		return nil
	}
	codes, err := realHeldCodes(rs, uid)
	if err != nil {
		log.Printf("[pool] §POOL-REAL 券商真仓读取失败 uid=%q（本轮按不含真仓的池算）: %v", uid, err)
		return nil
	}
	return codes
}
