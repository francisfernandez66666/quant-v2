// cost_basis.go — §COST-BASIS（2026-12-04）成交加权成本基准。
//
// 为什么要有这一份文件：成本价被三条下游同时消费——盈亏百分比、止损/减仓线
// （cost × CarrierStopLossRatio/CarrierReduceRatio）、结算的 fee_diff。改动前它有**三个写口、
// 两种口径**（成交回报含费、券商快照 open_price 不含费、手动账 add 不含费），
// 且"漏成交"时对账会按旧成本静默重算 amount —— 成本漂了而屏上一个错都不报。
//
// 本文件定义唯一口径（owner 2026-12-04）：
//   - 买入：成本额累加 `成交额 + 费用`，股本累加；
//   - 卖出：**移动加权平均法**——单价不动，按比例扣减成本额（`amount -= cost × 卖出量`）；
//   - 成本 = 成本额 / 持仓股数；持仓归零 ⇒ 无成本（ok=false，不编数）。
//
// 真源是 `fills`（成交是证据链，永不裁剪）：任何写口（成交回报 / 对账 / 手动账）都只是
// "触发重算"或"用同一个纯函数算"，不许再写第二份加权公式。
// English: single cost-basis definition — fee-inclusive moving average on buys, price-invariant
// sells; replayed from the fills ledger, never from snapshots or orders.
package store

import (
	"database/sql"
	"math"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/opslog"
)

// costBasisUnexplained 记录一次"成本重放解释不了当前持仓"的告警（§COST-BASIS §5.3③ / §304⑥）。
//
// 为什么需要它：漏成交（桥断/漏回报）或历史被清时，重放股数与账上股数不等、或根本重放不出，
// 写口只能保留现值。若这一步静默，成本就漂了而运维没有任何可 grep 的锚点——屏上只显示一个
// "看起来正常"的数。字面量 COST_BASIS_UNEXPLAINED 是对外排障契约（与 /api/status.cost_drift
// 并列：前者是"这一刻发生了"，后者是"当前哪些票不一致"），两者缺一不可。
// 盘中每轮都会触发，故按 (user,code) 经 opslog.DayOnce 节流到每本地日至多一条，避免刷屏。
func costBasisUnexplained(code, userID, scene string) {
	opslog.DayOnce("cost-basis-unexplained:"+userID+"|"+code, func() {
		opslog.Logf("quant", "COST_BASIS_UNEXPLAINED scene=%s code=%s user=%s：成本保持现值，漂移票见 /api/status.cost_drift",
			scene, code, userID)
	})
}

// costDriftEpsilon 成本漂移判据（元/股）。0.005 是"分"的一半：低于它只可能是浮点尾差，
// 高于它一定意味着两个写口的基数不同（含费/不含费、漏成交、摊薄成本口径），那是要人看的。
const costDriftEpsilon = 0.005

// rowQueryer 让重放既能跑在 *sql.DB（读面/巡检）上，也能跑在 *sql.Tx（成交/对账事务内）上。
// 事务内重放的语义很重要：刚写入的这笔成交必须**算进**本次重放，否则"重放值"永远落后一拍。
type rowQueryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// WeightedCost 买入加权成本（纯函数，无 IO）：
//
//	cost = (旧成本额 + 本笔成交额 + 本笔费用) / (旧股数 + 本笔股数)
//
// prevAmount 是"旧成本额"（= cost_price × qty，即 real_positions.amount），不是单价。
// 旧成本为 0（没填/快照缺 open_price）时按 0 参与——这不是"稀释"，而是"这一行本来就没有成本证据"，
// 由此算出的值会落进 §N-6 的成本守卫（本地非零优先）与漂移巡检，而不是被静默采用。
// English: fee-inclusive weighted average on a buy; pure, no IO.
func WeightedCost(prevAmount float64, prevQty int, price, fee float64, qty int) (float64, bool) {
	if qty <= 0 || price <= 0 || math.IsNaN(price) || math.IsInf(price, 0) {
		return 0, false
	}
	if prevQty < 0 {
		prevQty = 0
	}
	if prevAmount < 0 || math.IsNaN(prevAmount) || math.IsInf(prevAmount, 0) {
		prevAmount = 0
	}
	newQty := prevQty + qty
	if newQty <= 0 {
		return 0, false
	}
	cost := (prevAmount + price*float64(qty) + fee) / float64(newQty)
	if math.IsNaN(cost) || math.IsInf(cost, 0) || cost <= 0 {
		return 0, false
	}
	return cost, true
}

// recomputeCostBasis 按 fills 正序重放该票的持仓链，返回每股成本。
//
// 口径逐条：
//   - 只有 买入 / buy 计成本（含费）；卖出（含 卖出 / sell）只按当前单价扣减股数与成本额；
//   - 缺首笔（重放完 qty>0 但 amount<=0）或持仓已归零 ⇒ ok=false，**绝不编一个数**；
//   - 排序用 `traded_at, CAST(trade_id AS INTEGER), id`：traded_at 只到秒，同一秒的多笔必须用
//     **券商成交编号**定序（券商侧真实先后），trade_id 缺失/同号时才用本地自增 id 兜底。
//     2026-12-04 六查修：原实现只按 rowid 排——本地入库顺序在批量/补录回报下未必等于券商成交顺序，
//     同一秒买卖交错时会把"先卖后买"重放成"先买后卖"，成本差一个费用腿且没有任何报错。
//     编号必须按**数值**比：生产 fills 里 trade_id 长度 11/15/16 位并存（多券商/多批次），
//     按 TEXT 比 "999…"(11 位) 会排到 "1050…"(15 位) 后面 ⇒ 定序又错了，且同样静默。
//
// CostBasisDetail §HUANGTAI P0（2026-12-07）：成本重放的**只读诊断**读数。
//
// 为什么需要它：皇台事故的根因是「fills 少了两笔成交」，而 RecomputeCostBasis 只会返回一个
// "重放不出/股数对不上"的 ok=false，运维看不出**缺的是哪两笔**。这个结构把重放过程摊开：
// 参与重放的成交笔数、买卖分家、最终股数/成本额，以及本次重放用到的成交编号清单——
// 后者与券商导出的成交编号逐一比对，就能定位"哪几笔没进库"。
//
// 纪律：**不放宽 ok 条件**。qty<=0 或 amount<=0 时 OK 仍为 false，绝不编一个成本数。
// English: read-only replay diagnostics — never loosens the ok condition, only exposes the trail.
type CostBasisDetail struct {
	Cost     float64 `json:"cost"`      // 重放出的每股成本（OK=false 时无意义）
	HeldQty  int     `json:"held_qty"`  // 重放出的持仓股数
	Amount   float64 `json:"amount"`    // 重放出的成本额（含买入费用）
	OK       bool    `json:"ok"`        // 与 RecomputeCostBasis 的 ok 完全同源
	FillRows int     `json:"fill_rows"` // 参与重放的成交行数（非法行已跳过）
	BuyRows  int     `json:"buy_rows"`  // 其中买入行数
	SellRows int     `json:"sell_rows"` // 其中卖出行数
	// TradeIDs 本次重放用到的成交编号（去重、按重放顺序）。与券商导出的成交编号比对，
	// 缺哪一笔一眼可见——这是"补齐成交"这一步的取证件。
	TradeIDs []string `json:"trade_ids"`
}

// replayCostBasisDetailed 是重放算法的唯一实现体（recomputeCostBasis 只是它的薄包装）。
//
// 把「算成本」与「摊开过程」放在同一处，是为了让诊断读数与生产口径**不可能**漂成两套：
// 诊断读到的股数/成本额，就是写口此刻会用到的那个数。多查一列 trade_id 只为留痕，
// 不参与任何算术，也不改变排序（排序统一由 CanonicalFillOrder 决定）。
// WQ3/§492：按 fill_amendments.go 的收敛契约一律读 fills_effective，使人工方向勘误
// 一致影响成本重放与漂移读数；原始 fills 仅留作不可变判重/身份锚。
func replayCostBasisDetailed(q rowQueryer, userID, tsCode string) (CostBasisDetail, error) {
	var det CostBasisDetail
	rows, err := q.Query(`SELECT side, price, qty, COALESCE(fee,0), COALESCE(trade_id,'') FROM fills_effective
		WHERE code = ? AND (user_id = '' OR user_id = ?) `+CanonicalFillOrder, tsCode, userID)
	if err != nil {
		return det, err
	}
	defer rows.Close()
	qty := 0
	amount := 0.0
	seenTrade := map[string]bool{}
	for rows.Next() {
		var side, tradeID string
		var price, fee float64
		var q int
		if err := rows.Scan(&side, &price, &q, &fee, &tradeID); err != nil {
			return det, err
		}
		if q <= 0 || price <= 0 || math.IsNaN(price) {
			continue
		}
		det.FillRows++
		if tid := strings.TrimSpace(tradeID); tid != "" && !seenTrade[tid] {
			seenTrade[tid] = true
			det.TradeIDs = append(det.TradeIDs, tid)
		}
		s := strings.TrimSpace(side)
		if s == "买入" || strings.EqualFold(s, "buy") {
			det.BuyRows++
			amount += price*float64(q) + fee
			qty += q
			continue
		}
		det.SellRows++
		// 卖出：移动加权平均——单价不变，按比例扣减成本额。
		if qty <= 0 {
			continue
		}
		if q >= qty {
			qty = 0
			amount = 0
			continue
		}
		per := amount / float64(qty)
		qty -= q
		amount = per * float64(qty)
	}
	if err := rows.Err(); err != nil {
		return det, err
	}
	det.HeldQty = qty
	det.Amount = amount
	if qty <= 0 || amount <= 0 {
		return det, nil
	}
	det.Cost = amount / float64(qty)
	det.OK = true
	return det, nil
}

func recomputeCostBasis(q rowQueryer, userID, tsCode string) (cost float64, heldQty int, ok bool, err error) {
	det, err := replayCostBasisDetailed(q, userID, tsCode)
	if err != nil {
		return 0, 0, false, err
	}
	return det.Cost, det.HeldQty, det.OK, nil
}

// RecomputeCostBasis 对外的重放入口（读面 / 巡检 / 测试用）。
// 成交回报与对账在事务内走未导出的 recomputeCostBasis(tx, ...)，保证"本笔成交"被算进去。
func (d *DB) RecomputeCostBasis(userID, tsCode string) (cost float64, heldQty int, ok bool, err error) {
	return recomputeCostBasis(d.db, userID, tsCode)
}

// RecomputeCostBasisDetailed §HUANGTAI P0：重放诊断读数（只读）。写口口径与
// RecomputeCostBasis 逐字同源（同一个 replayCostBasisDetailed），不产生第二份算法。
func (d *DB) RecomputeCostBasisDetailed(userID, tsCode string) (CostBasisDetail, error) {
	return replayCostBasisDetailed(d.db, userID, tsCode)
}

// ── 漂移巡检（§COST-BASIS 读数）──────────────────────────────────────────────

// CostDriftRow 一条成本漂移读数：库内成本 vs fills 重放值。
type CostDriftRow struct {
	Code     string  `json:"code"`
	DB       float64 `json:"db"`
	Replayed float64 `json:"replayed"`
}

// costDriftCache 漂移巡检的进程内缓存：/api/status 被前端高频轮询，而一次巡检要按票重放 fills
// （每票一条索引查询）。10 分钟一次足够——成本漂移是"天级"问题，不是秒级读数。
type costDriftCacheEntry struct {
	at   time.Time
	rows []CostDriftRow
}

var (
	costDriftMu    sync.Mutex
	costDriftCache = map[string]costDriftCacheEntry{}
)

// costDriftScanMaxCodes 单次巡检最多扫多少只（按 ts_code 升序取前 N）。
// 有上限不是为了省事，是为了让"巡检本身"不可能拖慢任何一个请求：持仓几十只时它只是几十条
// 走索引的查询；真到了几百只，说明该换成分批巡检，而不是让 /api/status 变慢。
const costDriftScanMaxCodes = 60

// CostDrifts 扫一遍该账号的持仓，返回"库内成本 ≠ fills 重放值"的票（最多 limit 条）。
// 读面只读不写：它绝不修正任何行——修正发生在成交/对账的写路径上，巡检只负责让它可见。
func (d *DB) CostDrifts(userID string, limit int) ([]CostDriftRow, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := d.db.Query(`SELECT ts_code, COALESCE(cost_price,0), qty FROM real_positions
		WHERE (user_id = '' OR user_id = ?) AND qty > 0 ORDER BY ts_code LIMIT ?`,
		userID, costDriftScanMaxCodes)
	if err != nil {
		return nil, err
	}
	type held struct {
		code string
		cost float64
		qty  int
	}
	var list []held
	for rows.Next() {
		var h held
		if err := rows.Scan(&h.code, &h.cost, &h.qty); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]CostDriftRow, 0, limit)
	for _, h := range list {
		replayed, _, ok, rerr := recomputeCostBasis(d.db, userID, h.code)
		if rerr != nil || !ok {
			continue // 重放不出（缺首笔/历史不完整）⇒ 这不是"漂移"，是"没有证据"，不冒充
		}
		if math.Abs(replayed-h.cost) < costDriftEpsilon {
			continue
		}
		out = append(out, CostDriftRow{Code: h.code, DB: h.cost, Replayed: replayed})
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// CachedCostDrifts 带 TTL 的巡检（/api/status 专用）：同一条读数 10 分钟内不重复扫库。
func (d *DB) CachedCostDrifts(userID string, limit int, ttl time.Duration) []CostDriftRow {
	if userID == "" {
		return nil
	}
	key := userID
	costDriftMu.Lock()
	if e, ok := costDriftCache[key]; ok && time.Since(e.at) < ttl {
		rows := e.rows
		costDriftMu.Unlock()
		if len(rows) > limit {
			rows = rows[:limit]
		}
		return rows
	}
	costDriftMu.Unlock()
	rows, err := d.CostDrifts(userID, costDriftScanMaxCodes)
	if err != nil {
		return nil
	}
	costDriftMu.Lock()
	costDriftCache[key] = costDriftCacheEntry{at: time.Now(), rows: rows}
	costDriftMu.Unlock()
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows
}

// ── 重放开关（回滚出口）──────────────────────────────────────────────────────

// costReplaySwitch 按**账号**登记的重放开关（缺省开）。
//
// 2026-12-04 六查修：原实现是进程级单值原子量，而 `rules.qmt.cost_basis_replay` 是账号级配置
// ⇒ 多账号引擎里每个打分轮都会用"最后那个账号"的值覆盖全局，A 账号按下回滚会被 B 账号的缺省
// true 立刻翻回来（静默失效，日志一条都没有）。改成一个只读 map：键是 user_id，
// 未登记的账号按缺省 true（与指针位"缺键=开"同义），写入只在配置同步那一次。
var costReplaySwitch = struct {
	mu sync.RWMutex
	m  map[string]bool
}{m: map[string]bool{}}

// SetCostReplayEnabled 按账号登记开关（引擎每轮按该账号配置同步；缺省不登记=开）。
func (d *DB) SetCostReplayEnabled(userID string, on bool) {
	costReplaySwitch.mu.Lock()
	if costReplaySwitch.m == nil {
		costReplaySwitch.m = map[string]bool{}
	}
	costReplaySwitch.m[userID] = on
	costReplaySwitch.mu.Unlock()
}

// CostReplayEnabled 该账号当前是否走"fills 重放"口径（未登记 ⇒ true，缺键=开）。
// 传空 userID 时按缺省 true（遗留空归属行与历史调用点保持今天的行为）。
func CostReplayEnabled(userID string) bool {
	costReplaySwitch.mu.RLock()
	v, ok := costReplaySwitch.m[userID]
	costReplaySwitch.mu.RUnlock()
	if !ok {
		return true
	}
	return v
}
