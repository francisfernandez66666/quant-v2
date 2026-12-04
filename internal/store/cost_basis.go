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
//   - 排序用 `traded_at, rowid`：traded_at 只到秒，同一秒的多笔必须用写入顺序兜底
//     （与 §SIGNAL-PRICE 的四档推导同一纪律：先有确定性次序，再谈口径）。
func recomputeCostBasis(q rowQueryer, userID, tsCode string) (cost float64, heldQty int, ok bool, err error) {
	rows, err := q.Query(`SELECT side, price, qty, COALESCE(fee,0) FROM fills
		WHERE code = ? AND (user_id = '' OR user_id = ?) ORDER BY traded_at, rowid`, tsCode, userID)
	if err != nil {
		return 0, 0, false, err
	}
	defer rows.Close()
	qty := 0
	amount := 0.0
	for rows.Next() {
		var side string
		var price, fee float64
		var q int
		if err := rows.Scan(&side, &price, &q, &fee); err != nil {
			return 0, 0, false, err
		}
		if q <= 0 || price <= 0 || math.IsNaN(price) {
			continue
		}
		s := strings.TrimSpace(side)
		if s == "买入" || strings.EqualFold(s, "buy") {
			amount += price*float64(q) + fee
			qty += q
			continue
		}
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
		return 0, 0, false, err
	}
	if qty <= 0 || amount <= 0 {
		return 0, 0, false, nil
	}
	return amount / float64(qty), qty, true, nil
}

// RecomputeCostBasis 对外的重放入口（读面 / 巡检 / 测试用）。
// 成交回报与对账在事务内走未导出的 recomputeCostBasis(tx, ...)，保证"本笔成交"被算进去。
func (d *DB) RecomputeCostBasis(userID, tsCode string) (cost float64, heldQty int, ok bool, err error) {
	return recomputeCostBasis(d.db, userID, tsCode)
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

// costReplayEnabled 进程级开关（缺省开）。为什么不用 DB 字段：它是"整条腿要不要走重放"的
// 行为开关，不是每行数据；进程级原子量让读路径零锁、也让回滚不需要迁移任何列。
var costReplayEnabled = func() *atomicBool {
	v := &atomicBool{}
	v.Store(true)
	return v
}()

// atomicBool 极简原子布尔（避免为一个开关引入 sync/atomic 的具体类型名到多处调用点）。
type atomicBool struct {
	mu sync.RWMutex
	v  bool
}

// Store 写入开关当前值（写锁；与 Load 成对，供每轮配置同步使用）。
func (b *atomicBool) Store(v bool) { b.mu.Lock(); b.v = v; b.mu.Unlock() }

// Load 读取开关当前值（读锁；缺省由调用方在构造处给定）。
func (b *atomicBool) Load() bool { b.mu.RLock(); defer b.mu.RUnlock(); return b.v }

// SetCostReplayEnabled 由引擎每轮按账号配置同步（rules.qmt.cost_basis_replay，缺省开）。
func (d *DB) SetCostReplayEnabled(on bool) { costReplayEnabled.Store(on) }

// CostReplayEnabled 当前是否走"fills 重放"口径。
func CostReplayEnabled() bool { return costReplayEnabled.Load() }
