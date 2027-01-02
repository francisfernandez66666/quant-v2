// real_positions_orders.go：自 real_positions.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"

	"quant-trading-v2/internal/cntime"
)

// realOrderInsertArgs 把 RealOrder 摊成与 realOrderInsertColumns 同序的 19 个参数。
// 两条插入路径共用它，保证列与值永远对齐（改列只改一处）。
func realOrderInsertArgs(o RealOrder) []interface{} {
	return []interface{}{
		o.OrderID, o.SignalID, o.Code, o.Side, o.Status, o.Price, o.Qty, o.CreatedAt, o.UserID,
		o.MarketVWAP, o.VWAPSource, o.VWAPAsOf, o.SignalVWAPPremiumPct, o.TimeoutSec, b2i(o.IntradayT),
		o.SignalPrice, o.SignalLabel, o.SignalKind, o.SignalPriceSource,
	}
}

// ErrOrderAccountMismatch §495 / P2-MULTIACCOUNT-ORDERID-PK：同一 order_id 已属于另一个账号。
// 券商 order_id 的跨账号唯一范围未经证实；在复合主键迁移获批前，宁可显式拒收也不能让
// INSERT OR IGNORE 静默吞掉或跨账号挪用这笔委托。
var ErrOrderAccountMismatch = errors.New("store: order_id already belongs to another account")

// UpsertRealOrder 写入/更新委托单；signal_id 冲突时返回已存在（幂等，不重复下单）。
// 返回 (是否已存在, 错误)。English: upserts an order; a signal_id conflict means the order already
// exists (idempotent — never double-sends). Returns (alreadyExisted, err).
func (d *DB) UpsertRealOrder(o RealOrder) (bool, error) {
	// §495 / §7 #44：order_id 是 orders 全局主键，但券商命名空间未证。
	// 只要已有同号行且归属另一个非空账号，立即返回 ErrOrderAccountMismatch（调用方 409 拒收进死信），
	// 绝不 INSERT OR IGNORE 静默成功——那会把 A 账号的委托状态当成 B 账号的。
	if o.OrderID != "" && o.UserID != "" {
		var owner string
		err := d.db.QueryRow(`SELECT COALESCE(user_id,'') FROM orders WHERE order_id=?`, o.OrderID).Scan(&owner)
		if err == nil && owner != "" && owner != o.UserID {
			return false, fmt.Errorf("%w: order=%s existing=%s incoming=%s",
				ErrOrderAccountMismatch, o.OrderID, owner, o.UserID)
		}
		if err != nil && err != sql.ErrNoRows {
			return false, err
		}
	}
	// §W2-10 租户列：委托行打归属账号（存量行为空串=遗留全局）
	res, err := d.db.Exec(`INSERT OR IGNORE INTO orders
		(`+realOrderInsertColumns+`)
		VALUES (`+realOrderInsertPlaceholders+`)`, realOrderInsertArgs(o)...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		return true, nil
	}
	return false, nil
}

// UpdateRealOrderStatus §WS-A A4 收权：无用户作用域版本。历史裸 UPDATE 可回退委托真实进度，
// 现已统一委托给带单调秩守卫的实现（UpdateRealOrderStatusMonotonic），杜绝状态倒卷。
// 保留签名兼容遗留调用；全仓只有定义无调用（grep 证实），可安全保持为薄包装。
// English: §WS-A A4 — legacy no-scope status update now routes through the monotonic rank-guarded
// implementation so order progress can never regress. Kept as a thin wrapper for legacy callers.
func (d *DB) UpdateRealOrderStatus(orderID, status string) error {
	_, err := d.UpdateRealOrderStatusMonotonic("", orderID, status)
	return err
}

// fillSignalMatchSQL §SIGID-TRUNC（2026-09-24）成交行与委托行按 signal_id 配对的**单一事实源**
// 谓词构造器（SumFilledQty 与 ResetFailedRealOrder 两处钱查询共用，避免两条 SQL 各写一份而漂移）。
//
// 为什么必须双向：本仓 signal_id 形如 `buy:603468:fac_1:20260922`（25 字符），而柜台的
// userOrderId 槽是短字段，成交回报回来的 remark 只剩前 24 位（现网实录：fills 两行
// `buy:603468:fac_1:2026092`，同票 orders 行是完整的 `...:20260922`，见 docs/FIX_PLAN_20260924.md）。
// 旧口径只有"成交编号以委托编号为前缀"这一个方向（§修复 FIX#1 为卖出 :rN 后缀而设），
// 于是截断行**永不命中** ⇒ 两处资金判断同时失明：
//   - SumFilledQty：部成量看成 0 → 补卖对未成交旧挂单叠加发单（卖出敞口超额）；
//   - ResetFailedRealOrder 的"已撤+零成交可重放"：已部成的撤单被判成零成交 → 同键**再发一次真单**。
//
// 反向（委托编号以成交编号为前缀）只可能是"柜台截断"这一种来源，而截断的代价是**跨日会塌成
// 同一前缀**（`...:20260922` 与 `...:20260923` 截断后相同），所以反向腿必须再钉一条：
// 成交行自己的交易日（traded_at 前 10 位去掉 `-`）要**字面出现在委托编号里**。同日的委托编号
// 天然带那一天（我们的编号格式），跨日的那一条则必然不含 ⇒ 判不出匹配，宁可不配也不张冠李戴。
// 正向腿不加日期约束：它已覆盖 :rN 后缀形态，且历史上前向匹配从未因截断产生歧义。
// English: bidirectional signal-id match. The reverse leg (ledger id truncated by the counter)
// is gated by "the fill's own trading day must appear literally in the order id", because two
// trading days collapse into one 24-char prefix otherwise.
func fillSignalMatchSQL(fillsID, fillsTradedAt, orderExpr string) string {
	return fmt.Sprintf("(%s <> '' AND (%s LIKE %s||'%%' OR (%s LIKE %s||'%%' AND instr(%s, replace(substr(%s,1,10),'-','')) > 0)))",
		fillsID, fillsID, orderExpr, orderExpr, fillsID, orderExpr, fillsTradedAt)
}

// fillQtyByOrderSQL 返回"按委托关联成交"的相关子查询（orderAlias 是委托表别名，如 "o"）。
// §ORDER-QTY（2026-12-16）：三道钱闸（PendingBuys / localBuyFrozen / SumOpenSellQty）共用
// 这一份构造器，不许各写一份。两条命中任一：order_id 精确相等（ext:<日>:<号> / 真实柜台号），
// 或 signal_id 匹配。signal_id 腿**必须复用 fillSignalMatchSQL**（双向前缀 + 成交交易日闸），
// 不许退化成裸等值：柜台把成交回报里的编号截到 24 位时 f.signal_id 是 o.signal_id 的前缀
// （见该函数上方注释）。OR 之前的 o.signal_id 非空守卫是必要的：否则空 o.signal_id 会让
// f.signal_id LIKE '%%' 把全账成交都匹配进来。
// 成交归属限定"本账号或遗留全局行"：f.user_id = o.user_id OR f.user_id 为空串——
// 这是**归属过滤防串账**（委托号跨账号撞号会把别人的成交计进来），空串只保未归属的遗留行，
// 不是把口径放宽成"多算也认"。
func fillQtyByOrderSQL(orderAlias string) string {
	return fmt.Sprintf(`COALESCE((SELECT SUM(f.qty) FROM fills f
		WHERE (f.user_id = %[1]s.user_id OR f.user_id = '')
		  AND (f.order_id = %[1]s.order_id
		       OR (%[1]s.signal_id <> '' AND %[2]s))), 0)`,
		orderAlias,
		fillSignalMatchSQL("f.signal_id", "f.traded_at", orderAlias+".signal_id"))
}

// signalIDHasStrategySQL §STRATEGY-FIX（2026-10-06 波 1）：判断一条 signal_id 里是否含有指定
// **战法键**的单一事实源谓词构造器——fills 侧的「按战法聚合已成交金额」（risk_gates.go
// SumBuyFilledAmountByDayForStrategy）与 orders 侧的「按战法派生在途冻结」
// （LocalBuyFrozenByStrategy）共用同一把谓词，杜绝两本账各写一份匹配口径而漂移。
//
// 为什么不能用旧写法 `LIKE '%:'||key||':%'`（两侧都要冒号）：
//   - 柜台的 userOrderId 槽只有 24 字符，成交回报回来的编号会被截断——
//     `buy:603468:dragon_return:20261005` 共 33 字符，截 24 恰为 `buy:603468:dragon_return`，
//     **尾冒号连同日期一起被吃掉**。于是龙回头这一路即使把子闸取键的键空间修好了
//     （§STRATEGY_ALLOC 的 P1-A），聚合腿仍恒为 0＝预算闸对这一个战法依然失明。
//     截断的既有事实与双向匹配的必要见上方 §SIGID-TRUNC 注释（现网实录同族）。
//   - 只放宽成「前冒号 + 键」也不行：dragon 会撞进 dragon_return 的前缀里（少一个尾边界
//     就等于把「段相等」降级成「前缀包含」，两笔不同的钱会记到同一个战法头上）。
//
// 口径：把整串按冒号切段做**整段相等**判断——给 signal_id 前后各补一个冒号，再在其中找
// `:key:` 这个带两侧边界的子串。被截断的行补上尾冒号后恰好成为完整一段，完整行本来就有
// 尾冒号，两种形态一次覆盖，且战法键之间不可能互撞。
// 为什么用 instr 而不是 LIKE：本仓战法键普遍含下划线（fac_1 / dragon_return / n_shape），
// LIKE 的 `_` 是单字符通配符，会放行 `faxx1` 这类异段；instr 是纯子串比较、无通配语义。
// 跨日不会张冠李戴：本谓词只回答「这一段是不是这个战法」，日期由调用方各自的
// traded_at / created_at 条件独立约束——fills 行读自己的 traded_at（不经被截断的编号），
// 这一点与 fillSignalMatchSQL 反向腿必须额外钉交易日的处境不同（那里编号本身是判据）。
// English: single-source predicate "does this signal_id carry strategy key K", expressed as a
// colon-segment equality via instr (never LIKE, since keys contain '_' which LIKE treats as a
// one-char wildcard). Wrapping the value in colons makes the counter's 24-char truncation land as
// a complete segment, so the truncated and the full form match with one predicate while
// dragon can never collide with dragon_return. The date scoping stays the caller's job.
func signalIDHasStrategySQL(signalIDExpr string) string {
	return fmt.Sprintf("instr(':' || COALESCE(%s, '') || ':', ':' || ? || ':') > 0", signalIDExpr)
}

// SumFilledQty 汇总某账号某 signal_id 前缀的累计成交数量（按 (user_id, signal_id) 过滤）。
// §修复 R6（2026-08-29）：自动卖出为日级幂等键，若首笔卖单仅部成（部分成交），同日同键重试会被
// 唯一键判 duplicate 而剩余仓位不再卖出。此处累计已成交数量，供补卖逻辑计算剩余可卖量。
// §修复 FIX#1（2026-09-04）：卖出单 signal_id 是 base（sell:<码>:<类>:<日>）追加 :r<剩余量> 后缀
// 的完整键——网关回报的 fills 恒带该后缀，按 base 精确匹配恒为 0，导致补卖逻辑把"已成交量"看成 0、
// 对尚未成交的旧挂单叠加发单（卖出敞口超额）。改为按 base 前缀聚合，base 与所有 :rN 桶的成交都计入。
// §SIGID-TRUNC（2026-09-24）：前缀口径升级为双向匹配 + 反向腿交易日闸（见 fillSignalMatchSQL）——
// 柜台把成交回报里的编号截到 24 位时，成交编号是委托编号的**前缀**，旧单向口径恒为 0。
// English: §FIX#1 — sell fills carry the full signal id (base + ":r<remaining>" suffix), so an exact
// match on base always returned 0 and re-sells overlapped pending old orders (oversold exposure).
// §SIGID-TRUNC — counters may truncate the id, so the stored fill id can also be a *prefix* of the
// order id; matching is therefore bidirectional, with the reverse leg gated on the fill's trading day.
func (d *DB) SumFilledQty(userID, signalID string) int {
	if strings.TrimSpace(signalID) == "" {
		// 空编号一律不查：前缀口径下 `LIKE '%%'` 会把该账号**全部**成交都算进来，
		// 那不是"这笔委托已成交量"，而是一笔凭空的巨量。调用方拿到 0 比拿到全账更诚实。
		return 0
	}
	var total int
	// 委托编号 ? 出现三次（正向腿 1 次、反向腿 2 次：匹配 + 日期闸），参数顺序必须与谓词一致。
	if err := d.db.QueryRow(`SELECT COALESCE(SUM(qty),0) FROM fills WHERE user_id=? AND `+
		fillSignalMatchSQL("signal_id", "traded_at", "?"),
		userID, signalID, signalID, signalID).Scan(&total); err != nil {
		// §0925EVE-W3-F（⑱/D3 留痕收口）：查询出错仍回 0——「0 比全账诚实」的声明口径保留
		// （调用方补卖/重放拿到 0 只会少动不会张冠李戴），但此前**零日志**：真 0（该委托确实
		// 没成交）与查询失败（成交量未知）在事后复盘里完全无法区分。补一条带用户/委托编号
		// （编号自带交易日）的 log 行，缺的只是留痕，不改任何返回值语义。
		log.Printf("[store] SumFilledQty 查询失败按 0 返回（0=未知而非必然真 0）user=%s signal=%s err=%v",
			userID, signalID, err)
		return 0
	}
	return total
}

// SumOpenSellQty §P0-2（2026-09-15）+ §N-3（2026-09-22 傍晚批复验）汇总某账号某代码
// 「当日仍在途卖单的**未成交余量**」股数——状态 ∈ {已报,部成,已报待撤,部成待撤}（可能继续成交），
// 不含已成/已撤/部撤/废单终态，也不含「发送失败」占位行（从未到达券商，重试前不该占额度）。
// 用途算式（三项扣减，调用方 scoring_loop.realSoldOrOpenQtyToday 逐项对应）：
//
//	卖出剩余量 = 持仓量 − Σ已成交(SumFilledQty) − Σ在途(SumOpenSellQty，本函数=未成交余量)
//
// 只统计「卖出」方向且当日（created_at 北京时前缀）的委托，买入在途不受影响。
//
// §N-3 口径改写（资金缺陷）：旧实现对 `status='部成'` 的委托按**整笔委托 qty** 计入在途，
// 而调用方 `scoring_loop.realSoldOrOpenQtyToday` 的算式是「Σ已成交 + Σ在途」，其中 Σ已成交
// （SumFilledQty）已经把该单的成交部分数过一次 → **同一笔成交被扣两次**。
// 数值反例（持仓 2000 / 挂单 1000 / 部成 500，成交回报已把账面持仓降到 1500）：
//   - 旧：remaining = 1500 −(500+1000) = 0 → 剩余量恒为 0，当天**永不补卖**（少卖=敞口留过夜）；
//   - 新：remaining = 1500 −(500+500) = 500 → 以 500 补卖；再部成 300 后以 200 补；全成后归 0 不再发单。
//
// 标准来源（**买卖两侧「部成」定义必须同源**）：docs/BUGFIX_BUDGET_FREEZE_LEDGER_20260918.md
// §BUDGET_FREEZE 在买入侧钉死的「部成 = 未成交余量、一笔在途单不得被扣两次」，与本函数净额口径
// 逐字一致（同族实现见 LocalBuyFrozen 的 remain = qty − 已成交）。
// 成交归属按 order_id **或** signal_id 双键匹配：下单回填（UpdateRealOrderBySignalID）失败时本地行
// order_id 仍停留 `pend:` 前缀，只按 order_id 关联会恒得 0 成交 → 退化成整笔占额，正是本条要根除的
// 双扣形态；signal_id 在 orders 上有 UNIQUE(user_id,signal_id)，一单一行不会串到别的委托。
//
// 剩余量下限钳 0：成交理论上不会超过委托量，但网关重放/交割单回灌可造成 filled>qty 的异常行，
// 此时按 0 计——宁可少占额度，也不许出现「负在途量」把剩余量抬高造成超卖。
//
// English: §N-3 — sums today's still-open sell tickets at their **unfilled remainder**
// (qty minus that ticket's fills), the same definition the buy-side §BUDGET_FREEZE ledger pins for 部成.
// The old whole-order qty double-counted the filled part against the caller's Σfilled term, so a
// partially filled sell could never be topped up during the rest of the day.
func (d *DB) SumOpenSellQty(userID, tsCode, day string) int {
	// §ORDER-QTY（2026-12-16）：内联子查询换成统一构造器 fillQtyByOrderSQL——补上缺失的
	// f.user_id 归属过滤与 fillSignalMatchSQL 截断/交易日语义；WHERE 三条件原样保留
	// （遗留全局行可见 + 日键前缀 + 在途状态集合）。
	rows, err := d.db.Query(`SELECT o.qty, `+fillQtyByOrderSQL("o")+`
		FROM orders o
		WHERE (o.user_id = '' OR o.user_id = ?) AND o.code = ? AND o.side = '卖出'
		  AND o.created_at LIKE ?||'%'
		  AND o.status IN ('已报','部成','撤单中','已报待撤','部成待撤','待核对')`,
		userID, tsCode, day)
	if err != nil {
		// 与旧实现同为 fail-open（回 0 = 不占额度），但不再静默：本函数是「卖出剩余量」与
		// 「T+1 可卖量」两道闸的共同输入，查询失败会让两道闸同时失明，必须留下可见痕迹。
		log.Printf("[store] §N-3 在途卖量查询失败(按 0 计，不占额度) user=%s code=%s: %v", userID, tsCode, err)
		return 0
	}
	defer rows.Close()
	total := 0
	for rows.Next() {
		var qty, filled int
		if err := rows.Scan(&qty, &filled); err != nil {
			log.Printf("[store] §N-3 在途卖量行读取失败(跳过该行): %v", err)
			continue
		}
		if remain := qty - filled; remain > 0 {
			total += remain
		}
	}
	if err := rows.Err(); err != nil {
		log.Printf("[store] §N-3 在途卖量游标错误(已累计 %d 股，按不完整值计): %v", total, err)
	}
	return total
}

// RaiseRealPositionHigh §N-7（2026-09-22 傍晚批复验）把运行期抬高的**持仓期最高价**回写实盘账本，
// 语义与对账 upsert 里 highest_price 的 CASE 只增完全一致（单调不降）。
//   - 为什么需要它：卖出裁决内核（signalctl.sellProbe）的锚点是「播种 + 每轮自抬」，live 侧的播种值
//     就取自本列（engine/sell_shadow.go 探针 HighPrice）。此前该列只有三个写入源（券商快照
//     open_price、成交回报成交价、CASE 只增的比较），**期间最高价从无写入路径** → 进程重启即回落到
//     建仓价，涨过 15% 再回落的仓位移动止盈永不触发（§LIVEANCHOR）。
//   - 为什么不学 paper 新增 json：live 的账本就是 sqlite，再开一份文件会让同一规则有两份真相
//     （§M10 的 json 持久化按设计只覆盖 paper 一本）。
//   - WHERE 上的 `highest_price < ?` 就是只增守卫本体（并发/重放下都不会把高点拉回），返回值表示
//     是否真的写了一行——调用方据此决定留痕，不做无变更写盘。
//
// English: §N-7 — raises real_positions.highest_price with the in-process trailing-stop anchor
// (monotonic; the WHERE clause is the same only-up rule the reconcile CASE applies). The boolean
// reports whether a row actually changed.
func (d *DB) RaiseRealPositionHigh(userID, tsCode string, high float64) (bool, error) {
	if high <= 0 {
		return false, nil // 无有效锚点绝不写 0：0 会让下游 DrawdownPct 与移动止盈整条线失明
	}
	res, err := d.db.Exec(`UPDATE real_positions
		SET highest_price = CASE WHEN highest_price < ? THEN ? ELSE highest_price END, updated_at = ?
		WHERE ts_code = ? AND (user_id = '' OR user_id = ?) AND highest_price < ?`,
		high, high, cntime.Now().Format("2006-01-02 15:04:05"), tsCode, userID, high)
	if err != nil {
		return false, fmt.Errorf("raise real position high %s: %w", tsCode, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("raise real position high rows affected %s: %w", tsCode, err)
	}
	return n > 0, nil
}

// UpdateRealOrderBySignalID 下单回填：把 pend:<signal_id> 占位行的 order_id 替换为网关真实委托号并更新状态。
// §GAP 修复：此前占位行 order_id 恒为空串，与 order_id 主键冲突导致第二笔起的新单被
// INSERT OR IGNORE 误判为重复（静默不下单），且按网关单号 UPDATE 也永不命中。
// §P0-2/P0-3 userID 为空时仅操作遗留全局行；非空时严格限定本账号，防止跨账号误更新。
// §修复 FIX#2（2026-09-04）：加单调状态守卫——重试成功后该行可能已被回报线程推进到
// 已成/部分成交（超时但券商实际受理），旧实现直接覆盖为"已报"会回退真实进度；现仅当
// 新状态秩不低于当前秩时才回填（对齐 §R4-4 单调状态机口径）。
// §修复 U-1（2026-09-14 像素级 UAT 实录）：守卫由"秩更高才回填（<= 跳过）"改为"仅严格更低才跳过（< 跳过）"。
// 旧实现占位行以"已报"落库、首次回填状态同为"已报"，秩相等被 `<=` 误杀 → 网关真实单号永不回填，
// 本地委托行 order_id 恒停留 `pend:` 前缀；后续一切按网关单号的推进/撤单/对账 UPDATE 永不命中，
// 委托生命周期在本端整体失真（成交回报靠 signal_id 记账故持仓/资金未受损）。等秩回填的语义恰恰是
// "只换单号、状态原地"，不存在回退风险，真正要拦的仍是"高秩已被回报推进、低秩回填晚到"。
// English: backfills the pending ticket (keyed by signal_id) with the gateway-assigned order id.
// English: §GAP fix — placeholder rows previously stored an empty order_id, colliding on the primary
// key so every later new order was swallowed as a "duplicate", and the status update by gateway id
// never matched. §FIX#2 — a monotonic guard skips the backfill when the row already advanced
// past 已报 (e.g. a late fill landed), so real progress is never rolled back. §U-1 — the guard was
// off-by-one strict: skipping equal ranks also killed the very first backfill (placeholder row and
// backfill both carry 已报, rank 1 <= rank 1), so the gateway order id NEVER landed on the local row
// and every later by-order-id update missed. Equal rank now backfills (it only swaps the id, the
// status stays); strictly-lower ranks are still refused.
func (d *DB) UpdateRealOrderBySignalID(userID, signalID, orderID, status string) error {
	var cur string
	var err error
	if userID == "" {
		err = d.db.QueryRow(`SELECT status FROM orders WHERE signal_id=? AND user_id=''`, signalID).Scan(&cur)
	} else {
		err = d.db.QueryRow(`SELECT status FROM orders WHERE signal_id=? AND user_id=?`, signalID, userID).Scan(&cur)
	}
	if err == sql.ErrNoRows {
		return nil // 无占位行（例如回填前已被清仓清理）：回填无可定位目标，静默跳过
	}
	if err != nil {
		return err
	}
	// §U-1：仅"严格更低秩"才视为回退并跳过；等秩（占位行与回填同为"已报"）放行——
	// 这正是首次网关单号回填的唯一命中路径，旧 `<=` 把它误杀导致 order_id 永驻 pend:。
	if status != cur && !orderStatusAdvance(cur, status) {
		return nil // 低秩回报晚到（已成/部成后被晚到的"已报"回填）：绝不回退真实进度
	}
	// §ORDER-STATE-PULL（2026-10-30）：状态与委托号**分两步写**。
	// 旧实现是单条 `UPDATE ... SET order_id=?, status=?`，而 order_id 是主键：
	// 跨日委托号复用时整条失败——状态跟着一起丢，行停在 "pend:"+已报，
	// 后续会被当"没发出去"重发（重复真实敞口）。现在先落状态，再尽力升级号。
	if userID == "" {
		_, err = d.db.Exec(`UPDATE orders SET status=? WHERE signal_id=? AND user_id=''`, status, signalID)
	} else {
		_, err = d.db.Exec(`UPDATE orders SET status=? WHERE signal_id=? AND user_id=?`, status, signalID, userID)
	}
	if err != nil {
		return err
	}
	if userID == "" {
		_, err = d.db.Exec(`UPDATE orders SET order_id=? WHERE signal_id=? AND user_id=''`, orderID, signalID)
	} else {
		_, err = d.db.Exec(`UPDATE orders SET order_id=? WHERE signal_id=? AND user_id=?`, orderID, signalID, userID)
	}
	if err != nil {
		// 号撞主键（历史行占用）：状态已落库，这里只告警、不再上抛——
		// 上抛会让调用方以为整条回填失败，而事实是"状态已正确、只是引用没升级"。
		log.Printf("[store] §ORDER-STATE-PULL 回填委托号失败 signal=%s order=%s（状态 %s 已落库）: %v",
			signalID, orderID, status, err)
		// §P1-5：撞键时把真实号写进审计列，撤单/对账仍能对上柜台单号。
		if userID == "" {
			_, _ = d.db.Exec(`UPDATE orders SET broker_order_id=? WHERE signal_id=? AND user_id=''`, orderID, signalID)
		} else {
			_, _ = d.db.Exec(`UPDATE orders SET broker_order_id=? WHERE signal_id=? AND user_id=?`, orderID, signalID, userID)
		}
		return nil
	}
	// 回填成功也记一份到审计列（后续 order_id 若再被复用/改写，历史仍可查）。
	if userID == "" {
		_, _ = d.db.Exec(`UPDATE orders SET broker_order_id=? WHERE signal_id=? AND user_id=''`, orderID, signalID)
	} else {
		_, _ = d.db.Exec(`UPDATE orders SET broker_order_id=? WHERE signal_id=? AND user_id=?`, orderID, signalID, userID)
	}
	return nil
}

// OrderConvergenceStats 当日委托总数与终态数（§P1-4 终态收敛率观测，只读）。
func (d *DB) OrderConvergenceStats(userID, day string) (total, terminal int, err error) {
	err = d.db.QueryRow(`SELECT COUNT(1),
		COALESCE(SUM(CASE WHEN status IN ('已成','已撤','部撤','废单','已废') THEN 1 ELSE 0 END), 0)
		FROM orders WHERE user_id=? AND substr(created_at,1,10)=?`, userID, day).Scan(&total, &terminal)
	return total, terminal, err
}

// MarkRealOrderSendFailed §GAP2-W1 占位行降级：下单请求发送失败（网关超时/5xx/断连）时把占位行
// 从"已报"改为"发送失败"。带 status='已报' 守卫——若回报线程已把该单推进到 部分成交/已成 等状态
// （客户端超时但券商实际受理的场景），绝不回退真实进度，只降级仍停留在"已报"假象的行。
// 效果：①买入纪律统计不再把幽灵单计入当日预算/笔数；②同一 signal_id 重试可经
// ResetFailedRealOrder 放行，止损类自动单不会因首次网络抖动被封死一整天。
// §P0-3 userID 限定本账号作用域。
// English: §GAP2-W1 demotes a placeholder order from 已报 to 发送失败 after a send failure
// (gateway timeout / 5xx / disconnect). Guarded on status='已报' so fills that already arrived via
// report callbacks (broker accepted despite our timeout) are never rolled back. Effects: failed sends
// no longer pollute daily budget/count, and retrying the same signal_id is allowed via
// ResetFailedRealOrder — auto stop-losses can no longer be bricked for the whole day by one network blip.
func (d *DB) MarkRealOrderSendFailed(userID, signalID string) error {
	var res sql.Result
	var err error
	if userID == "" {
		res, err = d.db.Exec(`UPDATE orders SET status='发送失败' WHERE signal_id=? AND status='已报' AND user_id=''`, signalID)
	} else {
		res, err = d.db.Exec(`UPDATE orders SET status='发送失败' WHERE signal_id=? AND status='已报' AND user_id=?`, signalID, userID)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("[store] 委托 %s 发送失败，占位行已降级（可重试）", signalID)
	}
	return nil
}

// ResetFailedRealOrder §GAP2-W1 失败重试放行：把指定 signal_id 的"发送失败"行重置为"已报"。
// 仅当行存在且状态恰为"发送失败"、或「**已撤且零成交**」时生效并返回 true；其余状态
// （已报/部分成交/已成/已撤有成交）原样保留并返回 false——即真正的重复下单仍然被唯一键拦截，
// 只有确认「从未有效占用过额度」的单才允许再发一次。
// §H1-MG（2026-09-22 PM 修复批）：放行集合并入「已撤+无成交 fills」——保护性卖单被撤
// （人工/网关撤单/收盘失效）且一股未卖时，旧口径下同幂等键整天 duplicate，止损卖出当日猝死；
// 与 §M16「发送失败可重放」同语义：撤单零成交=这笔目标根本没达成，同键重放不是重复下单。
// 已撤但**有成交**（部撤入账）仍不可重放——那笔的剩余仓位已无当日在途卖单，由下一轮评分
// 以新幂等键自然接管。秩守卫不打架：重置只发生在下单重试路径（本函数内 WHERE 带状态复核），
// 不走回报推进（回报按 order_id 反查，行已换新 pend 占位号后旧单号的迟到回报自然 miss）。
// English: §H1-MG — the replay-eligible set grows from "send-failed" to also include
// "cancelled with zero fills": a cancelled protective sell that never filled must not kill the
// same-key retry for the rest of the day. Cancelled-with-fills rows stay non-replayable.
// §P0-3 userID 限定本账号作用域。
// §修复 FIX#2（2026-09-04）：重试同时换新占位单号 `pend:<signal_id>:<attempt>`（attempt 自增）。
// 旧实现只改状态、占位单号保持首次 `pend:<sid>`——一旦重试实际到券商（响应丢失）而网关单号
// 回填前崩溃，SweepOrders 见 pend: 前缀行即按"从未到达网关"再降级，同 signal_id 反复真报单。
// 每次重试换唯一占位单号后，真实委托的回填（UpdateRealOrderBySignalID）只会命中本轮单号，
// 历史 pend 行不再被误判为幽灵单。
func (d *DB) ResetFailedRealOrder(userID, signalID string) (bool, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// §H1-MG 放行条件的单一事实源（SELECT/UPDATE 两处共用，防语句漂移）：
	// 发送失败=从未到券商；已撤+零 fills=到过券商但一股未成交——两者都不构成"目标已达成"。
	// §SIGID-TRUNC（2026-09-24）："有没有成交"的编号配对改用与本包 SumFilledQty 同源的
	// fillSignalMatchSQL（双向 + 反向腿交易日闸）。为什么这一处最要命：柜台把成交编号截到
	// 24 位时，旧单向 LIKE 判不出"这笔撤单其实部成过"，于是把**已成交的撤单**当成零成交放行
	// 重放——同键再发一次真单就是凭空多一笔敞口（现网 09-22 603468.SH 那笔 800 股"已撤"委托
	// 就有 200+600 两笔成交挂在截断编号上）。
	// English: the "cancelled with zero fills" replay gate now pairs ids with the same bidirectional
	// matcher as SumFilledQty — a counter-truncated fill id used to read as "never filled", which
	// re-sent a real order that had already partially executed.
	// （谓词由 fillSignalMatchSQL 现算，不再是编译期常量；仍在本函数内一次求值、两条语句共用。）
	eligibleWhere := `signal_id=? AND user_id=? AND COALESCE(retry_blocked,0)=0 AND (status='发送失败'
		OR (status='已撤' AND NOT EXISTS (
			SELECT 1 FROM fills f WHERE f.user_id=orders.user_id AND ` +
		fillSignalMatchSQL("f.signal_id", "f.traded_at", "orders.signal_id") + "))) "
	var cur string
	err = tx.QueryRow(`SELECT order_id FROM orders WHERE `+eligibleWhere, signalID, userID).Scan(&cur)
	if err == sql.ErrNoRows {
		return false, nil // 行不存在或状态不可重放（含"已撤但有成交"）
	}
	if err != nil {
		return false, err
	}
	// 自增 attempt：旧式 pend:<sid> 视为第 1 次；解析失败/非 pend 前缀时从 1 重新计
	// （§H1-MG：被重置的"已撤"行带的是网关真实单号，非 pend 前缀 → 从 attempt 1 起新占位号，
	// 真实旧单号被替换后，该旧单号的迟到回报反查不到行，不会污染重放轮次的账）。
	attempt := 1
	prefix := "pend:" + signalID + ":"
	if strings.HasPrefix(cur, prefix) {
		if n, perr := strconv.Atoi(strings.TrimPrefix(cur, prefix)); perr == nil && n > 0 {
			attempt = n + 1
		}
	}
	newID := fmt.Sprintf("pend:%s:%d", signalID, attempt)
	// 可重放行重置为"已报"并换新占位单号（供重试队列再次投递）。UPDATE 复用同一 WHERE：
	// 事务窗口内若有回报把行推进（如撤单回报带成交落地），条件不再成立则零行受影响→不可重试。
	res, err := tx.Exec(`UPDATE orders SET status='已报', order_id=? WHERE `+eligibleWhere, newID, signalID, userID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	// 无行受影响（已被其他重试处理）→ 视为不可重试。
	if n == 0 {
		return false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// OrderDayByID 返回该委托号在本地已落行的日期前缀（YYYY-MM-DD）。
//
// §REPORT-STAMP（2026-11-19）：柜台委托号按会话递增、**跨日会复用**（现网 11-04 的
// ext:1703…3673 与 11-19 的 1253/1285 同一号段），而 orders 的主键是 order_id。
// 回报腿的插入是 `INSERT OR IGNORE`，于是"今天这笔同号单"被昨天那行吃掉、连一行都不落
// （现网 11-19 的 9 笔真实委托只有 4 笔可见）。调用方据此给新一天的行换一个仍可读的键，
// 失败方向必须是"两行都在"，不是"今天的消失"。
// English: broker order ids repeat across days while `orders.order_id` is the primary key; the
// report leg inserts with OR IGNORE, so a same-id collision silently drops today's row.
func (d *DB) OrderDayByID(orderID string) (string, bool, error) {
	var created string
	err := d.db.QueryRow(`SELECT created_at FROM orders WHERE order_id=?`, orderID).Scan(&created)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if len(created) >= 10 {
		return created[:10], true, nil
	}
	return created, true, nil
}

// OrderSignalAttribution 只读查某笔委托行已落的信号四列（价格/标签/腿/来源）。
//
// §SIGNAL-PRICE-DERIVE（2026-12-03）：server 侧在 `ApplyRealFill` **之前**用它判断
// "委托行到底有没有价"。有价就不许推导——`ApplyRealFill` 的继承链只在
// `SignalPrice<=0 || SignalKind==""` 时才读 orders 行，推导价一旦先落进去，
// 等于用线价盖掉云端下单时点的真实信号价（那是唯一可信的一档）。
// 用户作用域与继承链同口径：`user_id` 为空串或等于本账号（遗留全局行对查询账号可见）。
// 查不到返回全零（调用方据此走推导）。
// English: read the signal columns already persisted on an order row; zero means "no order row"
// and the caller must fall back to derivation.
func (d *DB) OrderSignalAttribution(orderID, userID, code, tradedAt string) (price float64, label, kind, source string) {
	if strings.TrimSpace(orderID) == "" {
		return 0, "", "", ""
	}
	where, args := orderFillLookupWhere(orderID, userID, code, tradedAt)
	q := `SELECT COALESCE(signal_price,0), COALESCE(signal_label,''),
	             COALESCE(signal_kind,''), COALESCE(signal_price_source,'')
	        FROM orders WHERE ` + where
	_ = d.db.QueryRow(q, args...).Scan(&price, &label, &kind, &source)
	return price, label, kind, source
}

// RealOrders 返回全部实盘委托单（倒序）。
// §ORDER-ATTR（2026-12-15）：读取列统一收口到 realOrderSelectColumns（含 signal_* 四列），
// 避免全量读面与按账号读面各缺一半字段。
// （RealOrders returns all live orders, newest first.）
func (d *DB) RealOrders() ([]RealOrder, error) {
	rows, err := d.db.Query(`SELECT ` + realOrderSelectColumns + ` FROM orders ORDER BY created_at DESC, order_id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RealOrder
	for rows.Next() {
		var o RealOrder
		var it int
		if err := rows.Scan(&o.OrderID, &o.SignalID, &o.Code, &o.Side, &o.Status, &o.Price, &o.Qty, &o.CreatedAt, &o.UserID, &o.TimeoutSec,
			&o.MarketVWAP, &o.VWAPSource, &o.VWAPAsOf, &o.SignalVWAPPremiumPct, &it,
			&o.CancelRequestedAt, &o.CancelSource, &o.CancelReason,
			&o.SignalPrice, &o.SignalLabel, &o.SignalKind, &o.SignalPriceSource); err != nil {
			return nil, err
		}
		o.IntradayT = it != 0
		out = append(out, o)
	}
	return out, rows.Err()
}

// RealOrdersForUser §P0-3 按账号返回实盘委托单；遗留全局行（user_id=<空串>）对查询账号可见。
// English: user-scoped live orders; legacy global rows are visible to any caller.
// realOrderSelectColumns RealOrder 的读取列单一清单：RealOrdersForUser 与全字段回读测试共用。
// 新增 RealOrder 字段时只改这里 + Scan，并由 TestRealOrderReadRoundTripAllFields 证明没漏。
const realOrderSelectColumns = `order_id, signal_id, code, side, status, price, qty, created_at,
	COALESCE(user_id,''), COALESCE(timeout_sec,0),
	COALESCE(market_vwap,0), COALESCE(vwap_source,''), COALESCE(vwap_as_of,''),
	COALESCE(signal_vwap_premium_pct,0), COALESCE(intraday_t,0),
	COALESCE(cancel_requested_at,''), COALESCE(cancel_source,''), COALESCE(cancel_reason,''),
	COALESCE(signal_price,0), COALESCE(signal_label,''), COALESCE(signal_kind,''), COALESCE(signal_price_source,'')`

// RealOrdersForUser 返回该账号的实盘委托列表（含 §C2-VWAP-READ 的四列 VWAP 读数），
// 供对账页与成交质量分析；只读不改状态。
func (d *DB) RealOrdersForUser(userID string) ([]RealOrder, error) {
	// §C2-VWAP-READ（2026-10-26）：写入侧一直有 market_vwap/vwap_source/vwap_as_of/
	// signal_vwap_premium_pct 四列，但本查询此前没 SELECT，导致订单 API 永远回空——
	// 用户无法判断"到底是没采到 VWAP，还是采到了没显示"。
	// 读取列收口到 realOrderSelectColumns，并由 TestRealOrderReadRoundTripAllFields 做全字段
	// 回读——以后 RealOrder 新增字段而读侧漏接，用例当场红，不再靠人记忆。
	rows, err := d.db.Query(`SELECT `+realOrderSelectColumns+`
		FROM orders WHERE user_id = '' OR user_id = ?
		ORDER BY created_at DESC, order_id DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RealOrder
	for rows.Next() {
		var o RealOrder
		var it int
		if err := rows.Scan(&o.OrderID, &o.SignalID, &o.Code, &o.Side, &o.Status, &o.Price, &o.Qty, &o.CreatedAt, &o.UserID, &o.TimeoutSec,
			&o.MarketVWAP, &o.VWAPSource, &o.VWAPAsOf, &o.SignalVWAPPremiumPct, &it,
			&o.CancelRequestedAt, &o.CancelSource, &o.CancelReason,
			&o.SignalPrice, &o.SignalLabel, &o.SignalKind, &o.SignalPriceSource); err != nil {
			return nil, err
		}
		// §DYN-T 读侧必须把 0/1 还原成布尔，漏接会让 T 腿被当战略单计入目标仓位（由全字段回读锁兜）。
		o.IntradayT = it != 0
		out = append(out, o)
	}
	return out, rows.Err()
}

// orderStatusRank §R4-4 委托状态单调推进秩：回报乱序/重放时绝不回退真实进度。
// 终态（已成/已撤/部撤/废单/已废）秩最高；未报/待报/发送失败/未知视同初始档。
// English: §R4-4 monotonic rank for order-report statuses so out-of-order/replayed reports
// never roll real progress back; terminal states rank highest.
func orderStatusRank(status string) int {
	switch status {
	case "已成", "已撤", "部撤", "废单", "已废":
		return 6
	case "撤单中":
		return 5
	case "部成待撤":
		return 4
	case "部成":
		return 3
	case "已报待撤":
		return 2
	case "已报":
		return 1
	default: // 未报/待报/发送失败/未知 → 初始档
		return 1
	}
}

// orderStatusAdvance §MANUAL-SYNC（2026-10-28）委托状态是否允许由 cur 推进到 next：
// 秩守卫之外保留两条必须双向放行的真实语义例外，其余仍严格只升不降。
//   - 已报 → 发送失败：券商委托表连续缺失/柜台未确认，是「其实没到券商」的新事实，
//     放行后同日幂等键才能按发送失败重放（否则僵尸行永久占住预算）；
//   - 发送失败 → 已报/部成：迟到的真实回报证明券商确有此单，停在发送失败反而会诱导重发；
//   - 终态（已是成交/撤单/废单）永不被任何回报改写；
//   - 「未知(…)」不冒充已知态、不覆盖任何已有状态。
//
// English: §MANUAL-SYNC — the monotonic guard plus the two legitimate bidirectional
// transitions (accepted→send-failed and back) so a phantom "accepted" row can be corrected
// in both directions while terminal rows stay immutable.
func orderStatusAdvance(cur, next string) bool {
	if cur == "" {
		return true
	}
	if cur == next {
		return false // 等秩重放不是推进（幂等 no-op）
	}
	if cur == "pending" {
		return true // 占位是瞬态，任何回报都该推进它
	}
	if cur == "待核对" {
		// §505 §INFLIGHT-UNKNOWN-STATE：待核对只能凭后续可信 ORDER/DEAL 快照单向收敛到真实状态，
		// 禁止直接降级为可重试的「发送失败」（否则同一 signal_id 可被重发→重复下单）。
		return next != "发送失败" && !strings.HasPrefix(next, "未知")
	}
	if orderStatusRank(cur) == 6 {
		return false
	}
	if orderStatusRank(next) == 6 {
		return true
	}
	// §CANCEL-STATE（2026-10-28）：撤单请求把在途单推进到「撤单中」（含旧别名）。
	// 它仍是非终态：冻结/额度照常占用，直到交易所结果回来。
	if next == "撤单中" {
		switch cur {
		case "已报", "部成", "已报待撤", "部成待撤":
			return true
		}
		return false
	}
	if cur == "已报" && next == "发送失败" {
		return true
	}
	if cur == "发送失败" && (next == "已报" || next == "部成") {
		return true
	}
	if next == "发送失败" || strings.HasPrefix(next, "未知") {
		return false
	}
	return orderStatusRank(next) > orderStatusRank(cur)
}

// ensureOrderRetryBlockColumn §ORDER-STATE-PULL（2026-10-30）：orders 补重发禁令列（幂等）。
// 与撤单留痕同姿势：列在 Open 时补齐，任何写路径都不必自己建列。
func (d *DB) ensureOrderRetryBlockColumn() error {
	has, err := d.hasColumn("orders", "retry_blocked")
	if err != nil {
		return err
	}
	if !has {
		if _, err := d.db.Exec(`ALTER TABLE orders ADD COLUMN retry_blocked INTEGER DEFAULT 0`); err != nil {
			return fmt.Errorf("store migrate orders add retry_blocked: %w", err)
		}
	}
	// §P1-5（2026-10-30）：券商真实委托号的审计列。order_id 是主键且会跨日复用，
	// 回填撞键时保留占位号，真实号落这里——撤单/对账/人工排障仍对得上。
	hasBroker, err := d.hasColumn("orders", "broker_order_id")
	if err != nil {
		return err
	}
	if !hasBroker {
		if _, err := d.db.Exec(`ALTER TABLE orders ADD COLUMN broker_order_id TEXT DEFAULT ''`); err != nil {
			return fmt.Errorf("store migrate orders add broker_order_id: %w", err)
		}
	}
	return nil
}

// IsTerminalOrderStatus 该状态是否为终态（与 orderStatusRank 同一份口径）。
func IsTerminalOrderStatus(status string) bool { return orderStatusRank(status) == 6 }

// RealOrderStatusForUser 读某 signal_id 的本地状态；行不存在返回空串（不是错误）。
func (d *DB) RealOrderStatusForUser(userID, signalID string) (string, error) {
	var st string
	var err error
	if userID == "" {
		err = d.db.QueryRow(`SELECT status FROM orders WHERE signal_id=? AND user_id=''`, signalID).Scan(&st)
	} else {
		err = d.db.QueryRow(`SELECT status FROM orders WHERE signal_id=? AND user_id=?`, signalID, userID).Scan(&st)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return st, err
}

// IsOrderRetryBlocked 该 signal_id 当日是否已被禁止重发（网关判定终态后置位）。
func (d *DB) IsOrderRetryBlocked(userID, signalID string) (bool, error) {
	var n int
	var err error
	if userID == "" {
		err = d.db.QueryRow(`SELECT COALESCE(retry_blocked,0) FROM orders WHERE signal_id=? AND user_id=''`, signalID).Scan(&n)
	} else {
		err = d.db.QueryRow(`SELECT COALESCE(retry_blocked,0) FROM orders WHERE signal_id=? AND user_id=?`, signalID, userID).Scan(&n)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return n != 0, nil
}

// FinalizeTerminalSignal §ORDER-STATE-PULL：网关判定「该 signal_id 已终态」后的本地收口。
//
// 两件事必须在同一事务里做完：
//   - 行落到终态（只在本地还不是终态时写，终态绝不被改写）；
//   - 置 retry_blocked=1 —— Go 的「零成交已撤可重放」规则会把它再放行，
//     不置禁令就等于每分钟重发一次、每次都被网关 409 拒（002415 的 09:39 就是这样）。
//
// English: finalize a signal the gateway reports as terminal and block same-day re-sends.
func (d *DB) FinalizeTerminalSignal(userID, signalID, status, reason string) error {
	if signalID == "" || status == "" {
		return nil
	}
	if err := d.ensureOrderRetryBlockColumn(); err != nil {
		return err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var cur string
	if userID == "" {
		err = tx.QueryRow(`SELECT status FROM orders WHERE signal_id=? AND user_id=''`, signalID).Scan(&cur)
	} else {
		err = tx.QueryRow(`SELECT status FROM orders WHERE signal_id=? AND user_id=?`, signalID, userID).Scan(&cur)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if cur == "" {
		return nil // 本地无此单：不凭空造行（对账腿只收敛已有行）
	}
	if !IsTerminalOrderStatus(cur) {
		if userID == "" {
			_, err = tx.Exec(`UPDATE orders SET status=? WHERE signal_id=? AND user_id=''`, status, signalID)
		} else {
			_, err = tx.Exec(`UPDATE orders SET status=? WHERE signal_id=? AND user_id=?`, status, signalID, userID)
		}
		if err != nil {
			return err
		}
	}
	if userID == "" {
		_, err = tx.Exec(`UPDATE orders SET retry_blocked=1,
			cancel_reason=CASE WHEN COALESCE(cancel_reason,'')='' THEN ? ELSE cancel_reason END
			WHERE signal_id=? AND user_id=''`, reason, signalID)
	} else {
		_, err = tx.Exec(`UPDATE orders SET retry_blocked=1,
			cancel_reason=CASE WHEN COALESCE(cancel_reason,'')='' THEN ? ELSE cancel_reason END
			WHERE signal_id=? AND user_id=?`, reason, signalID, userID)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// ensureOrderCancelColumns §CANCEL-STATE（2026-10-28）：orders 补撤单留痕三列（幂等）。
func (d *DB) ensureOrderCancelColumns() error {
	cols := map[string]string{
		"cancel_requested_at": "TEXT DEFAULT ''",
		"cancel_source":       "TEXT DEFAULT ''",
		"cancel_reason":       "TEXT DEFAULT ''",
	}
	for name, typ := range cols {
		has, err := d.hasColumn("orders", name)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := d.db.Exec(`ALTER TABLE orders ADD COLUMN ` + name + ` ` + typ); err != nil {
			return fmt.Errorf("store migrate orders add %s: %w", name, err)
		}
	}
	return nil
}

// MarkRealOrderCancelRequested §CANCEL-STATE（2026-10-28）：撤单请求已发出 → 状态置「撤单中」。
//
// 铁律：请求被受理 ≠ 交易所已撤。调用方只能在**请求发出成功**后调用本函数；终态（已撤/部撤/已成）
// 一律由回报/快照推进。CAS 更新保证并发下不会把已成/已撤的行改回撤单中。
//
// 返回 true=已在撤单中或本次推进；false=行不存在/已终态（调用方据此提示"无需撤/已终结"）。
func (d *DB) MarkRealOrderCancelRequested(userID, orderID, source, reason string) (bool, error) {
	if orderID == "" {
		return false, nil
	}
	now := cntime.Now().Format("2006-01-02 15:04:05")
	res, err := d.db.Exec(`UPDATE orders SET status='撤单中', cancel_requested_at=?, cancel_source=?, cancel_reason=?
		WHERE order_id=? AND (user_id='' OR user_id=?) AND status IN ('已报','部成','已报待撤','部成待撤','撤单中','待核对')`,
		now, source, reason, orderID, userID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// SetCancelTrace §FIX-20261028-F14（2026-10-29）：**只写撤单留痕三列**，不碰状态、不带状态守卫。
//
// 缺陷本体：MarkRealOrderCancelRequested 的 UPDATE 带 `status IN ('已报','部成',…)` 守卫，
// 撤单请求发出后若**终态回报先到**（快速受理/秒撤的柜台、或 sweep 批量），CAS 落空、只打一行日志，
// 于是 cancel_requested_at/source/reason 三列永远为空 —— 事故复盘问"这单谁在几点撤的"没有据。
// 本地 UAT 实测：8 条真撤单行的三列全空（mock 秒回）。
//
// 本函数专治这个竞态：调用方在**请求发出成功后**调用，只补三列，行已被推成终态也照写。
// 已有值不覆盖：用 `CASE WHEN ...=<空串> OR ... IS NULL`（**不能用 COALESCE**——这三列默认写空串，
// COALESCE 只处理 NULL，写空串时它会认为"有值"从而拒绝写入，等于没修）。
func (d *DB) SetCancelTrace(userID, orderID, source, reason string) (bool, error) {
	if orderID == "" {
		return false, nil
	}
	now := cntime.Now().Format("2006-01-02 15:04:05")
	res, err := d.db.Exec(`UPDATE orders SET
		cancel_requested_at = CASE WHEN cancel_requested_at = '' OR cancel_requested_at IS NULL THEN ? ELSE cancel_requested_at END,
		cancel_source       = CASE WHEN cancel_source = ''       OR cancel_source IS NULL       THEN ? ELSE cancel_source END,
		cancel_reason       = CASE WHEN cancel_reason = ''       OR cancel_reason IS NULL       THEN ? ELSE cancel_reason END
		WHERE order_id=? AND (user_id='' OR user_id=?)`, now, source, reason, orderID, userID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// AdvanceRealOrderStatus §R4-4 带单调守卫的委托状态推进（按 signal_id 定位）：
// 仅当回报状态的秩高于本地当前秩时才更新——修掉"回报 部成/已成/已撤 被 INSERT OR IGNORE
// 静默吞掉、本地永远停留已报"的状态机断链（该断链会让自动撤单误撤已成交单，资损级前置）。
// §P0-3 userID 限定本账号作用域；userID 为空时仅操作遗留全局行。
// 返回 (是否实际更新, 错误)。
// English: §R4-4 guarded status advance keyed by signal_id — updates only when the reported
// status outranks the local one, fixing the silent-swallow hole where 部成/已成/已撤 reports
// never landed (a prerequisite before any auto-cancel can be trusted).
func (d *DB) AdvanceRealOrderStatus(userID, signalID, status string) (bool, error) {
	var cur string
	var err error
	if userID == "" {
		err = d.db.QueryRow(`SELECT status FROM orders WHERE signal_id=? AND user_id=''`, signalID).Scan(&cur)
	} else {
		err = d.db.QueryRow(`SELECT status FROM orders WHERE signal_id=? AND user_id=?`, signalID, userID).Scan(&cur)
	}
	if err == sql.ErrNoRows {
		return false, nil // 本地无此单（如网侧重放的历史单）：交由调用方决定是否补插
	}
	if err != nil {
		return false, err
	}
	if !orderStatusAdvance(cur, status) {
		return false, nil // 乱序/重放/回退：忽略
	}
	var res sql.Result
	if userID == "" {
		res, err = d.db.Exec(`UPDATE orders SET status=? WHERE signal_id=? AND user_id=''`, status, signalID)
	} else {
		res, err = d.db.Exec(`UPDATE orders SET status=? WHERE signal_id=? AND user_id=?`, status, signalID, userID)
	}
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// §A4（20260918 全栈审计批）委托回报（order 事件）处理动作枚举：ApplyOrderReportTx 返回值。
// English: §A4 outcome vocabulary for ApplyOrderReportTx.
const (
	OrderReportAdvanced = "advanced" // 本地已有单且秩推进成功（updated）
	OrderReportInserted = "inserted" // 本地无单，补插完整委托行（inserted）
	OrderReportIgnored  = "ignored"  // 乱序/重放/回退或唯一键冲突，未写任何数据（no-op）
	// OrderReportQtyFilled §ORDER-QTY（2026-12-16）：状态未推进、只补了 qty（委托量只补空）。
	OrderReportQtyFilled = "qty_filled"
)

// mergeOrderReportSignal 合并委托状态回报携带的 signal_* 四列（§ORDER-ATTR 2026-12-15）。
//
// 规则（与方案 §3.3-2 一致）：
//   - 价格/来源不降级：来值 SignalPrice>0 且（现值 signal_price<=0 或来值来源秩严格高于
//     现值来源秩）时才覆盖 signal_price + signal_price_source；同秩/低秩保持现值
//     （例：云端下单行已有 signal 来源，盒侧回报的 exact 不得覆盖它）。
//     来值 SignalPrice<=0 时不动价格/来源（Controller 四个调用方传零值，天然无影响）。
//   - 标签/腿身份只补空：signal_label / signal_kind 仅在现值为空且来值非空时写入，
//     绝不覆盖已有值。
//
// 返回合并后的四字段与是否发生变化；未变化时调用方不执行 UPDATE。
func mergeOrderReportSignal(curPrice float64, curLabel, curKind, curSource string, in RealOrder) (float64, string, string, string, bool) {
	price, label, kind, source := curPrice, curLabel, curKind, curSource
	if in.SignalPrice > 0 {
		inSource := in.SignalPriceSource
		if inSource == "" {
			// 有价无来源时按最保守的 missing 档处理（不伪造更高可信度）。
			inSource = SignalPriceMissing
		}
		if curPrice <= 0 || signalPriceSourceRank(inSource) > signalPriceSourceRank(curSource) {
			price, source = in.SignalPrice, inSource
		}
	}
	if curLabel == "" && in.SignalLabel != "" {
		label = in.SignalLabel
	}
	if curKind == "" && in.SignalKind != "" {
		kind = in.SignalKind
	}
	changed := price != curPrice || label != curLabel || kind != curKind || source != curSource
	return price, label, kind, source, changed
}

// ApplyOrderReportTx §A4（20260918 全栈审计批）委托状态回报的单事务原子落库：
// 把旧 server/qmt.go "case order" 路径的两步独立写——AdvanceRealOrderStatus（按 signal_id
// 单调推进）→ 未命中再 UpsertRealOrder（补插）——合并为一个事务内的 SELECT+UPDATE/INSERT。
// 旧实现的竞态窗口：进程在"推进失败"与"补插"两步之间崩溃或被并发插入打断时，
// 回报可能整体丢失（outbox 重放前本地状态空洞）；合并后要么推进、要么补插、要么
// 明确 no-op，三步判定共享同一事务快照。语义与两步版严格一致：
//   - 本地有行且回报秩 > 当前秩 → UPDATE status，返回 advanced；
//   - 本地有行且秩不升 → 返回 ignored（绝不回退真实进度，§R4-4 单调守卫）；
//   - 本地无行 → INSERT OR IGNORE 完整委托行，插入生效返回 inserted、
//     唯一键 (user_id, signal_id) 冲突返回 ignored。
//
// userID 作用域口径与 AdvanceRealOrderStatus 相同：空=仅遗留全局行，非空=严格本账号。
// English: §A4 — folds the order-report path (guarded advance, then insert-if-absent) into a
// single transaction so a crash or a concurrent insert between the two former statements can no
// longer drop a report. Monotonic rank guard, signal_id scoping and INSERT OR IGNORE idempotency
// are preserved verbatim; returns one of advanced/inserted/ignored.
func (d *DB) ApplyOrderReportTx(o RealOrder) (string, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	// 先按 user_id 作用域读出本地状态与既有 signal_* 四列：空账号只匹配遗留的全局行，
	// 拿到 cur 才能在下面做「只升不降」的秩比较；signal_* 用于 §ORDER-ATTR 的带守卫合并。
	var cur string
	var curQty int
	var curPrice float64
	var curLabel, curKind, curSource string
	if o.UserID == "" {
		err = tx.QueryRow(`SELECT status, COALESCE(qty,0), COALESCE(signal_price,0), COALESCE(signal_label,''),
			COALESCE(signal_kind,''), COALESCE(signal_price_source,'')
			FROM orders WHERE signal_id=? AND user_id=''`, o.SignalID).Scan(
			&cur, &curQty, &curPrice, &curLabel, &curKind, &curSource)
	} else {
		err = tx.QueryRow(`SELECT status, COALESCE(qty,0), COALESCE(signal_price,0), COALESCE(signal_label,''),
			COALESCE(signal_kind,''), COALESCE(signal_price_source,'')
			FROM orders WHERE signal_id=? AND user_id=?`, o.SignalID, o.UserID).Scan(
			&cur, &curQty, &curPrice, &curLabel, &curKind, &curSource)
	}
	switch err {
	case nil:
		// 本地有行：仅允许推进（秩守卫 + 发送失败/已报两条例外，见 orderStatusAdvance）。
		allow := orderStatusAdvance(cur, o.Status)
		if !allow {
			// §CANCEL-STATE 纠错①：已撤/部撤是终态，但若本地已有成交证据（fills），说明
			// 「撤单成功」是误判（今天的 600362 就是这样：15:00 集合竞价成交、15:00:03 撤单被拒）。
			// 允许按成交量把它纠正为 部成/已成——只有成交事实能推翻撤单终态，延迟的「已报」不行。
			if orderStatusRank(cur) == 6 && (o.Status == "部成" || o.Status == "已成") {
				var n int
				qerr := tx.QueryRow(`SELECT COUNT(1) FROM fills WHERE code=? AND (order_id=? OR (signal_id<>'' AND signal_id=?)) AND (user_id=? OR user_id='')`,
					o.Code, o.OrderID, o.SignalID, o.UserID).Scan(&n)
				if qerr != nil {
					return "", qerr
				}
				allow = n > 0
			}
			// §CANCEL-STATE 纠错②：撤单被交易所明确拒绝（网关带 §CANCEL-REJECT 前缀），
			// 撤单中/旧待撤 退回在途态。没有这个显式事件，任何迟到快照都不许把撤单中改回已报。
			if !allow && strings.HasPrefix(o.Reason, "§CANCEL-REJECT") &&
				(cur == "撤单中" || cur == "已报待撤" || cur == "部成待撤") &&
				(o.Status == "已报" || o.Status == "部成") {
				allow = true
			}
		}
		// §ORDER-QTY（2026-12-16）：委托量只补空、绝不下调。
		// 首次回报插入时订单刚受理（旧盒子的成交数量=0）⇒ qty 落 0；旧实现只推进 status，
		// 于是"已报/已撤"委托在三道钱闸上等于不存在。
		// 关键：回填必须排在下面的 `if !allow { return OrderReportIgnored }` 早退**之前**——
		// orderStatusAdvance("已报","已报") == false，旧路径里"已报→已报"的重放根本到不了
		// 推进分支；排后面会让已存在的 0 行（含已撤终态）永远补不回来。
		qtyFilled := false
		if o.Qty > 0 && curQty <= 0 {
			// WHERE 里再带 COALESCE(qty,0)<=0：并发/重放下也只有"仍为空"的行会被写，
			// 绝不覆盖已有值，更绝不下调（§ORDER-QTY 的硬边界）。
			// 归属双分支，与同函数既有 status UPDATE 同形：
			//   o.UserID=="" ⇒ WHERE signal_id=? AND user_id=''   （只动遗留全局行）
			//   否则          ⇒ WHERE signal_id=? AND user_id=?    （只动本账号行）
			var res sql.Result
			if o.UserID == "" {
				res, err = tx.Exec(`UPDATE orders SET qty=? WHERE signal_id=? AND user_id='' AND COALESCE(qty,0)<=0`,
					o.Qty, o.SignalID)
			} else {
				res, err = tx.Exec(`UPDATE orders SET qty=? WHERE signal_id=? AND user_id=? AND COALESCE(qty,0)<=0`,
					o.Qty, o.SignalID, o.UserID)
			}
			if err != nil {
				return "", err
			}
			n, _ := res.RowsAffected()
			qtyFilled = n > 0
		}
		if !allow {
			if qtyFilled {
				// 状态未推进但补了 qty：必须先 Commit，否则 defer Rollback 会把回填吃掉。
				if err := tx.Commit(); err != nil {
					return "", err
				}
				return OrderReportQtyFilled, nil
			}
			return OrderReportIgnored, nil // defer Rollback：无写入
		}
		if o.UserID == "" {
			_, err = tx.Exec(`UPDATE orders SET status=? WHERE signal_id=? AND user_id=''`, o.Status, o.SignalID)
		} else {
			_, err = tx.Exec(`UPDATE orders SET status=? WHERE signal_id=? AND user_id=?`, o.Status, o.SignalID, o.UserID)
		}
		if err != nil {
			return "", err
		}
		// §CANCEL-STATE 留痕：进入撤单中时补请求时刻（回报路径没有请求时刻，用回报到达时刻）；
		// 被拒时把拒因写进 cancel_reason。
		//
		// §FIX-20261028-F14（2026-10-29）：终态（已撤/部撤）同样要补**来源**——否则"回报先于
		// 本地留痕到达"时三列全空，复盘问"谁撤的"没有据。但终态**不补时刻**：此刻并不知道真实
		// 撤单时刻，拿委托创建时刻冒充就是伪造读数（本仓底线）。只写 source/reason。
		if o.Status == "撤单中" {
			if o.UserID == "" {
				_, _ = tx.Exec(`UPDATE orders SET cancel_requested_at=CASE WHEN COALESCE(cancel_requested_at,'')='' THEN ? ELSE cancel_requested_at END, cancel_source=CASE WHEN COALESCE(cancel_source,'')='' THEN 'gateway' ELSE cancel_source END WHERE signal_id=? AND user_id=''`, o.CreatedAt, o.SignalID)
			} else {
				_, _ = tx.Exec(`UPDATE orders SET cancel_requested_at=CASE WHEN COALESCE(cancel_requested_at,'')='' THEN ? ELSE cancel_requested_at END, cancel_source=CASE WHEN COALESCE(cancel_source,'')='' THEN 'gateway' ELSE cancel_source END WHERE signal_id=? AND user_id=?`, o.CreatedAt, o.SignalID, o.UserID)
			}
		}
		// §FIX-20261028-F14：终态回报兜底——只补来源与说明，不补时刻（不伪造撤单时间）。
		if o.Status == "已撤" || o.Status == "部撤" {
			if o.UserID == "" {
				_, _ = tx.Exec(`UPDATE orders SET cancel_source=CASE WHEN COALESCE(cancel_source,'')='' THEN 'gateway' ELSE cancel_source END, cancel_reason=CASE WHEN COALESCE(cancel_reason,'')='' THEN '网关回报终态（回报未携带撤单请求时刻）' ELSE cancel_reason END WHERE signal_id=? AND user_id=''`, o.SignalID)
			} else {
				_, _ = tx.Exec(`UPDATE orders SET cancel_source=CASE WHEN COALESCE(cancel_source,'')='' THEN 'gateway' ELSE cancel_source END, cancel_reason=CASE WHEN COALESCE(cancel_reason,'')='' THEN '网关回报终态（回报未携带撤单请求时刻）' ELSE cancel_reason END WHERE signal_id=? AND user_id=?`, o.SignalID, o.UserID)
			}
		}
		if strings.HasPrefix(o.Reason, "§CANCEL-REJECT") {
			if o.UserID == "" {
				_, _ = tx.Exec(`UPDATE orders SET cancel_reason=? WHERE signal_id=? AND user_id=''`, o.Reason, o.SignalID)
			} else {
				_, _ = tx.Exec(`UPDATE orders SET cancel_reason=? WHERE signal_id=? AND user_id=?`, o.Reason, o.SignalID, o.UserID)
			}
		}
		// §ORDER-ATTR（2026-12-15）：状态回报携带的 signal_* 按守卫规则合并写回——
		// 价格/来源不降级（来源秩严格更高才覆盖），标签/腿身份只补空、绝不覆盖已有值。
		// Controller 四个调用方传的都是零值 ⇒ 天然不改任何 signal 列；状态秩守卫与幂等键不动。
		if nPrice, nLabel, nKind, nSource, changed := mergeOrderReportSignal(curPrice, curLabel, curKind, curSource, o); changed {
			if o.UserID == "" {
				_, err = tx.Exec(`UPDATE orders SET signal_price=?, signal_label=?, signal_kind=?, signal_price_source=?
					WHERE signal_id=? AND user_id=''`, nPrice, nLabel, nKind, nSource, o.SignalID)
			} else {
				_, err = tx.Exec(`UPDATE orders SET signal_price=?, signal_label=?, signal_kind=?, signal_price_source=?
					WHERE signal_id=? AND user_id=?`, nPrice, nLabel, nKind, nSource, o.SignalID, o.UserID)
			}
			if err != nil {
				return "", err
			}
		}
		if err := tx.Commit(); err != nil {
			return "", err
		}
		return OrderReportAdvanced, nil
	case sql.ErrNoRows:
		// 本地无此单（网侧重放/回报先于下单回填到达）：补插完整委托行。
		// §495 / §7 #44：order_id 主键跨账号作用域未证；补插前先查同号行是否属于别的账号，
		// 命中即显式拒收（409 进死信），绝不靠 INSERT OR IGNORE 静默吞掉。
		if o.OrderID != "" && o.UserID != "" {
			var owner string
			qerr := tx.QueryRow(`SELECT COALESCE(user_id,'') FROM orders WHERE order_id=?`, o.OrderID).Scan(&owner)
			if qerr == nil && owner != "" && owner != o.UserID {
				return "", fmt.Errorf("%w: order=%s existing=%s incoming=%s",
					ErrOrderAccountMismatch, o.OrderID, owner, o.UserID)
			}
			if qerr != nil && qerr != sql.ErrNoRows {
				return "", qerr
			}
		}
		// §ORDER-ATTR（2026-12-15）：列清单与 UpsertRealOrder 共用 realOrderInsertColumns（19 列，
		// 含 signal_* 四列），不再出现"下单回填有、回报补插没有"的不对称。
		res, err := tx.Exec(`INSERT OR IGNORE INTO orders
			(`+realOrderInsertColumns+`)
			VALUES (`+realOrderInsertPlaceholders+`)`, realOrderInsertArgs(o)...)
		if err != nil {
			return "", err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", err
		}
		if n > 0 {
			return OrderReportInserted, nil
		}
		return OrderReportIgnored, nil // 同事务内唯一键冲突（并发对手机已插入）：幂等 no-op
	default:
		return "", err
	}
}

// UpdateRealOrderStatusMonotonic §P0-4 撤单路径单调状态机：仅当目标状态秩高于当前秩时才更新。
// 防止"网关撤单响应晚于成交回报"时把 已成/已撤 回退为 已撤，或把部成回退为已报。
// userID 为空时仅操作遗留全局行。
// English: P0-4 monotonic cancel path — only updates when the target status outranks the current one,
// preventing a late cancel response from downgrading a filled/cancelled order.
func (d *DB) UpdateRealOrderStatusMonotonic(userID, orderID, status string) (bool, error) {
	var cur string
	var err error
	if userID == "" {
		err = d.db.QueryRow(`SELECT status FROM orders WHERE order_id=? AND user_id=''`, orderID).Scan(&cur)
	} else {
		err = d.db.QueryRow(`SELECT status FROM orders WHERE order_id=? AND user_id=?`, orderID, userID).Scan(&cur)
	}
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !orderStatusAdvance(cur, status) {
		return false, nil
	}
	var res sql.Result
	if userID == "" {
		res, err = d.db.Exec(`UPDATE orders SET status=? WHERE order_id=? AND user_id=''`, status, orderID)
	} else {
		res, err = d.db.Exec(`UPDATE orders SET status=? WHERE order_id=? AND user_id=?`, status, orderID, userID)
	}
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// RealFills 返回全部实盘成交回报（倒序）。
// §F1（2026-09-22 修复批）：SELECT 补齐 user_id/fee/stamp_tax 三列——此前读出恒为
// 零值，导致 ① /api/qmt/trades 的账号归属过滤形同虚设（f.UserID 恒空按遗留全局放行），
// ② 盈亏重放拿不到费用腿。COALESCE 兜底 ALTER 前的历史 NULL。
// §FILL-AMEND（2026-09-23）：数据源由原始 fills 改为 **fills_effective 视图**——本函数是
// handleQMTTrades 成交簿重放（已实现盈亏/胜负次数/按战法归因的买卖额）的唯一取数口，
// 方向必须与三本纪律闸账（CountBuyFilledOrdersByDay 等）同源，否则同一笔改判会在两处给出
// 互相矛盾的数字。原始柜台证据仍在 fills 表里一字未动（OrigSide 回显）。
// （RealFills returns all live fills, newest first, with side resolved through the amendment view.）
func (d *DB) RealFills() ([]RealFill, error) {
	rows, err := d.db.Query(`SELECT id, order_id, code, side, price, qty, amount, traded_at, signal_id,
		COALESCE(user_id,''), COALESCE(fee,0), COALESCE(stamp_tax,0), COALESCE(trade_id,''),
		COALESCE(orig_side,''), COALESCE(amend_id,0), COALESCE(amend_reason,''), COALESCE(amend_operator,''),
		COALESCE(signal_price,0), COALESCE(signal_label,''), COALESCE(signal_kind,''),
		COALESCE(signal_price_source,''), COALESCE(signal_remark,'')
		FROM fills_effective ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RealFill
	for rows.Next() {
		var f RealFill
		if err := rows.Scan(&f.ID, &f.OrderID, &f.Code, &f.Side, &f.Price, &f.Qty, &f.Amount, &f.TradedAt, &f.SignalID,
			&f.UserID, &f.Fee, &f.StampTax, &f.TradeID,
			&f.OrigSide, &f.AmendID, &f.AmendReason, &f.AmendOperator,
			&f.SignalPrice, &f.SignalLabel, &f.SignalKind, &f.SignalPriceSource, &f.SignalRemark); err != nil {
			return nil, err
		}
		f.AmendKey = FillAmendKey(f.TradeID, f.OrderID, f.Code, f.TradedAt, f.Price, f.Qty)
		out = append(out, f)
	}
	return out, rows.Err()
}

// ClearRealBook 清空实盘账本（对账重建/演示用）。
// （ClearRealBook wipes the live book.）
func (d *DB) ClearRealBook() error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, t := range []string{"real_positions", "orders", "fills"} {
		if _, err := tx.Exec("DELETE FROM " + t); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MigrateRealTablesIfEmpty 仅在 dst 实盘账本为空时，从 src（通常是旧 trading.db）整表拷贝
// real_positions / orders / fills / real_account，避免拆分 live.db 后存量实盘数据丢失。
// 幂等：dst 已有数据则直接跳过，返回 (false, nil)。English: one-time copy of the live book
// from src into dst when dst is empty (idempotent; skips when dst already holds rows).
func MigrateRealTablesIfEmpty(dst, src *DB) (bool, error) {
	if dst == nil || src == nil {
		return false, nil
	}
	var n int
	if err := dst.db.QueryRow(`SELECT COUNT(*) FROM real_positions`).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		return false, nil
	}

	// 搬迁整体在 dst 的一个事务里完成：任何一张表出错都整体回滚，避免出现半本实盘账。
	tx, err := dst.db.Begin()
	if err != nil {
		return false, err
	}
	defer func() {
		if tx != nil {
			tx.Rollback()
		}
	}()

	// 持仓表逐行搬：INSERT OR REPLACE 以主键覆盖，重复迁移不会把数量翻倍。
	// real_positions
	if rows, rerr := src.db.Query(`SELECT ts_code,name,qty,cost_price,amount,highest_price,strategy,signal_id,updated_at,user_id FROM real_positions`); rerr == nil {
		for rows.Next() {
			var p RealPosition
			if err := rows.Scan(&p.TsCode, &p.Name, &p.Qty, &p.CostPrice, &p.Amount, &p.HighestPrice, &p.Strategy, &p.SignalID, &p.UpdatedAt, &p.UserID); err != nil {
				rows.Close()
				return false, err
			}
			if _, err := tx.Exec(`INSERT OR REPLACE INTO real_positions(ts_code,name,qty,cost_price,amount,highest_price,strategy,signal_id,updated_at,user_id) VALUES(?,?,?,?,?,?,?,?,?,?)`,
				p.TsCode, p.Name, p.Qty, p.CostPrice, p.Amount, p.HighestPrice, p.Strategy, p.SignalID, p.UpdatedAt, p.UserID); err != nil {
				rows.Close()
				return false, err
			}
		}
		rows.Close()
	}

	// 委托单同样按 order_id 覆盖式搬迁，迁移中断后重跑不会造出重复委托。
	// orders
	if oRows, oerr := src.db.Query(`SELECT order_id,signal_id,code,side,status,price,qty,created_at,user_id FROM orders`); oerr == nil {
		for oRows.Next() {
			var o RealOrder
			if err := oRows.Scan(&o.OrderID, &o.SignalID, &o.Code, &o.Side, &o.Status, &o.Price, &o.Qty, &o.CreatedAt, &o.UserID); err != nil {
				oRows.Close()
				return false, err
			}
			if _, err := tx.Exec(`INSERT OR REPLACE INTO orders(order_id,signal_id,code,side,status,price,qty,created_at,user_id) VALUES(?,?,?,?,?,?,?,?,?)`,
				o.OrderID, o.SignalID, o.Code, o.Side, o.Status, o.Price, o.Qty, o.CreatedAt, o.UserID); err != nil {
				oRows.Close()
				return false, err
			}
		}
		oRows.Close()
	}

	// 成交簿是只增流水，这里用普通 INSERT 追加（重复迁移的可能已由「dst 非空即跳过」拦住）。
	// fills
	if fRows, ferr := src.db.Query(`SELECT order_id,code,side,price,qty,amount,traded_at,signal_id,user_id FROM fills`); ferr == nil {
		for fRows.Next() {
			var f RealFill
			if err := fRows.Scan(&f.OrderID, &f.Code, &f.Side, &f.Price, &f.Qty, &f.Amount, &f.TradedAt, &f.SignalID, &f.UserID); err != nil {
				fRows.Close()
				return false, err
			}
			if _, err := tx.Exec(`INSERT INTO fills(order_id,code,side,price,qty,amount,traded_at,signal_id,user_id) VALUES(?,?,?,?,?,?,?,?,?)`,
				f.OrderID, f.Code, f.Side, f.Price, f.Qty, f.Amount, f.TradedAt, f.SignalID, f.UserID); err != nil {
				fRows.Close()
				return false, err
			}
		}
		fRows.Close()
	}

	// real_account（惰性建表，一并迁移）
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS real_account (
		user_id TEXT PRIMARY KEY, available_cash REAL NOT NULL DEFAULT 0,
		frozen_cash REAL NOT NULL DEFAULT 0, total_asset REAL NOT NULL DEFAULT 0,
		market_value REAL NOT NULL DEFAULT 0, updated_at TEXT NOT NULL)`); err != nil {
		return false, err
	}
	if aRows, aerr := src.db.Query(`SELECT user_id,available_cash,frozen_cash,total_asset,market_value,updated_at FROM real_account`); aerr == nil {
		for aRows.Next() {
			var a RealAccount
			if err := aRows.Scan(&a.UserID, &a.AvailableCash, &a.FrozenCash, &a.TotalAsset, &a.MarketValue, &a.UpdatedAt); err != nil {
				aRows.Close()
				return false, err
			}
			if _, err := tx.Exec(`INSERT OR REPLACE INTO real_account(user_id,available_cash,frozen_cash,total_asset,market_value,updated_at) VALUES(?,?,?,?,?,?)`,
				a.UserID, a.AvailableCash, a.FrozenCash, a.TotalAsset, a.MarketValue, a.UpdatedAt); err != nil {
				aRows.Close()
				return false, err
			}
		}
		aRows.Close()
	}

	if err := tx.Commit(); err != nil {
		return false, err
	}
	tx = nil
	return true, nil
}
