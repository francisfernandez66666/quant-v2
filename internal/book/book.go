// Package book 持仓层：目标空间、卖出内核、T 腿、幂等键与落库的**唯一持有者**。
//
// §POSITION-LAYER（2026-12-02）把"交易级"与"持仓管理级"分开：
//   - 交易级（选股、打分、择时）仍是各路信号源自己的事（A 股引擎 / 黄金 goldsignal / 未来 ETF、港股）；
//   - 持仓管理级（有多少仓、还能买多少、可卖多少、T 腿额度、幂等键、落库）收进本包。
//
// 本批（B2）的边界是**只转发、不搬逻辑**：
//   - `RealBook` 是一层适配器，把既有 `store` / `risk` / `engine` 的能力按 `Book` 接口暴露；
//   - 没有任何调用点被改动（"全部既有用例不改一行"是 B2 的硬验收）；
//   - 未接线的腿返回 `ErrNotWired`（**fail-closed**：绝不用 0 额度冒充"没有限制"，
//     那会让一次重构变成一次放开所有帽子）。
//
// 为什么先立接口再搬逻辑：B3–B11 每搬一条腿都能只改一处实现、由既有用例逐字段验等价；
// 反过来（先搬逻辑再抽接口）会在"旧链还在跑、新链也在跑"的窗口里产生两本账。
package book

import (
	"errors"
	"fmt"
	"math"
	"time"

	"quant-trading-v2/internal/assetclass"
	"quant-trading-v2/internal/cntime"
)

// ErrNotWired 该腿尚未接线（B3/B5/B6/B11 施工中）。
//
// 为什么是错误而不是零值：`TargetRoom()=0` 会被读成"目标已满、不许买"（安全但**错误**的业务结论），
// `TPoolRoom()=0` 会让 T 腿整天不开；两者都会把"没接线"伪装成一个正常的业务读数。
// 返回错误则调用点必须显式判断，装不上就是装不上。
var ErrNotWired = errors.New("book: 该腿尚未接线（B3/B5/B6/B11 施工中）")

// Namespace 幂等键命名空间。三个值对应 orders/fills.signal_id 的三种前缀形态。
type Namespace string

const (
	// NsBuy 战略买入：`buy:<裸码>:<战法>:<YYYYMMDD>`。
	NsBuy Namespace = "buy"
	// NsSell 战略卖出：`sell:<裸码>:<腿名>:<YYYYMMDD>`。
	NsSell Namespace = "sell"
	// NsT0 日内回转：`t0:<TS码>:<方向>:<YYYYMMDD>:<seq>`。
	NsT0 Namespace = "t0"
)

// Position 持仓层视角的一行持仓（A 股形，未来资产靠 AssetClass 区分）。
//
// 刻意不复用 `store.RealPosition`：持仓层要能表达"黄金 ETF 的 T+0"这类资产差异，
// 而 store 那一行是**落库形态**（列 = 迁移史）。两者之间由适配器转换，方向单一（store → book）。
type Position struct {
	Code         string  // 带市场后缀的 TS 码（600000.SH）
	Name         string  // 名称
	Qty          int     // 持仓数量
	AvgCost      float64 // 持仓成本（盈亏口径）
	HighestPrice float64 // 持仓以来最高价（移动止盈/格局判定）
	CanUseQty    *int    // 柜台 T+1 可卖量（nil=未知，&0=柜台真值 0）
	AssetClass   string  // 资产类别（assetclass.ClassAShare / ClassGoldETF）
	Strategy     string  // 开仓战法
	BuyDate      string  // 建仓交易日（YYYY-MM-DD；空=未知）
	UpdatedAt    string  // 快照更新时间
}

// Fill 一笔成交（进持仓层的唯一入口）。
type Fill struct {
	Code     string    // TS 码
	Side     string    // "买入"/"卖出"
	Qty      int       // 数量
	Price    float64   // 成交价
	At       time.Time // 成交时刻
	SignalID string    // 幂等键
	Strategy string    // 战法
}

// Intent 一路信号源的意图（B7 的多 source 仲裁输入）。
type Intent struct {
	Source   string  // 信号源标识（"a_share" / "gold_etf" / …），只用于归因与日志
	Code     string  // TS 码
	Side     string  // "买入"/"卖出"
	Qty      int     // 意图数量（0=按金额算）
	Amount   float64 // 意图金额（Qty=0 时用）
	Strategy string  // 战法
}

// OrderPlan 持仓层给出的下单计划（过完 room/额度/整手之后）。
type OrderPlan struct {
	Code     string  // TS 码
	Side     string  // "买入"/"卖出"
	Qty      int     // 整手后的数量
	Price    float64 // 参考价
	SignalID string  // 幂等键（KeyFor 产物）
	Source   string  // 信号源标识
	Strategy string  // 战法（归因/预算分池用；空=不分区）
	Reason   string  // 被削减/拒绝的原因（空=全额）
}

// Book 持仓层接口。§288 ① 的六个方法 + T 池额度（§288 ⑯）+ 资产准入（B9）。
//
// 每条方法的语义边界：
//   - Snapshot：读当前持仓（后端是 real_positions，1:N 下每账号一本）
//   - Apply：吃一笔成交改持仓（唯一写口）
//   - PlanOrders：多路 Intent 进、限额后的 OrderPlan 出（B7）
//   - Sellable：可卖量（T+1 / 在途卖单 / 柜台值，B10 的落点）
//   - TargetRoom：动态目标剩余空间（B3 的三份收敛点）
//   - TPoolRoom：T 仓额度（D6 恒等式，B11）
//   - KeyFor：幂等键单点（B6）
//   - AllowedAssets：该账号允许实盘下注的资产类别（B9）
type Book interface {
	Snapshot() ([]Position, error)
	Apply(f Fill) error
	PlanOrders(intents []Intent) ([]OrderPlan, error)
	Sellable(code string, want int) (clamp int, reason string)
	TargetRoom() (float64, error)
	TPoolRoom() (float64, error)
	KeyFor(ns Namespace, code, label string, day time.Time, seq int) string
	AllowedAssets() map[string]bool
}

// Hooks B2 阶段的转发钩子。每个字段对应一条既有实现；nil = 该腿未接线。
//
// 为什么用钩子而不是直接持有 engine/store 指针：持仓层要能被两路执行器（实盘 / 纸面）
// 与回测复用，直接抓 engine 会把"引擎是唯一的持仓主人"这个旧耦合原样搬进新包。
type Hooks struct {
	SnapshotFn     func() ([]Position, error)
	ApplyFn        func(Fill) error
	PlanFn         func([]Intent) ([]OrderPlan, error)
	SellableFn     func(code string, want int) (int, string)
	TargetRoomFn   func() (float64, error)
	TPoolRoomFn    func() (float64, error)
	AllowedAssetFn func() map[string]bool
}

// RealBook 以 real_positions 为后端的 Book 实现（B2：只转发）。
type RealBook struct {
	hooks Hooks
}

// NewRealBook 构造适配器。钩子可分批接：未接的腿返回 ErrNotWired。
func NewRealBook(h Hooks) *RealBook { return &RealBook{hooks: h} }

// Snapshot 读当前持仓。
func (b *RealBook) Snapshot() ([]Position, error) {
	if b == nil || b.hooks.SnapshotFn == nil {
		return nil, ErrNotWired
	}
	return b.hooks.SnapshotFn()
}

// Apply 吃一笔成交。
func (b *RealBook) Apply(f Fill) error {
	if b == nil || b.hooks.ApplyFn == nil {
		return ErrNotWired
	}
	return b.hooks.ApplyFn(f)
}

// PlanOrders 多 source 仲裁（B7 之前一律 ErrNotWired，绝不返回空计划冒充"没有可下的单"）。
func (b *RealBook) PlanOrders(intents []Intent) ([]OrderPlan, error) {
	if b == nil || b.hooks.PlanFn == nil {
		return nil, ErrNotWired
	}
	return b.hooks.PlanFn(intents)
}

// Sellable 可卖量。返回 (clamp, reason)：clamp>0 表示按该量减量放行，reason 非空为说明。
func (b *RealBook) Sellable(code string, want int) (int, string) {
	if b == nil || b.hooks.SellableFn == nil {
		return 0, ErrNotWired.Error()
	}
	return b.hooks.SellableFn(code, want)
}

// TargetRoom 动态目标剩余空间（B3 起三份算式收敛到这一处）。
func (b *RealBook) TargetRoom() (float64, error) {
	if b == nil || b.hooks.TargetRoomFn == nil {
		return 0, ErrNotWired
	}
	return b.hooks.TargetRoomFn()
}

// TPoolRoom T 仓额度（D6：总仓上限金额 − 动态目标金额；B11 落地）。
func (b *RealBook) TPoolRoom() (float64, error) {
	if b == nil || b.hooks.TPoolRoomFn == nil {
		return 0, ErrNotWired
	}
	return b.hooks.TPoolRoomFn()
}

// KeyFor 幂等键（已实现，见包级 KeyFor）。
func (b *RealBook) KeyFor(ns Namespace, code, label string, day time.Time, seq int) string {
	return KeyFor(ns, code, label, day, seq)
}

// AllowedAssets 该账号允许实盘的资产类别。
//
// 出厂态只有 A 股：黄金要账号键 + 平台白名单双控（§290 ⑫），未来 ETF/港股各自有键。
// 未接线时返回**出厂集合**而不是空集合——空集合会让 A 股的既有买卖全部被结构性拒绝，
// 那是行为变更，不是"未接线"。
func (b *RealBook) AllowedAssets() map[string]bool {
	if b != nil && b.hooks.AllowedAssetFn != nil {
		return b.hooks.AllowedAssetFn()
	}
	return map[string]bool{assetclass.ClassAShare: true}
}

// KeyFor 幂等键**单点实现**（B6 的落点，B2 先把形态固化下来）。
//
// 三种形态逐字固定（改动即当日幂等断，orders/fills 会重复下单）：
//   - buy  `buy:<裸码>:<战法>:<YYYYMMDD>`      —— engine.dispatch / server.qmt 回填
//   - sell `sell:<裸码>:<腿名>:<YYYYMMDD>`     —— scoring_loop / engine 止盈腿
//   - t0   `t0:<TS码>:<方向>:<YYYYMMDD>:<seq>` —— intraday_t_live（**带市场后缀**，按前缀捞腿）
//
// 为什么 t0 与 buy/sell 的代码形态不同（裸码 vs 带后缀）：这是**既有事实**，
// t0 的复盘腿按 `t0:` 前缀从 orders/fills 全量捞，需要能直接比对柜台 TS 码；
// buy/sell 的键从第一天起就是裸码，改了会让当日已发出的委托全部认不回来。
// 单点化只固化成形态，不"顺手统一"。
//
// 未知命名空间返回空串：调用点必须显式判空并拒绝下单（空键会让幂等退化成"每次都新单"）。
func KeyFor(ns Namespace, code, label string, day time.Time, seq int) string {
	// 时间版服务引擎买入键：历史上就是裸码 + 紧凑日，归一只发生在这里。
	bare := code
	if ns == NsBuy || ns == NsSell {
		bare = assetclass.NormalizeBareCode(code)
	}
	return KeyForDay(ns, bare, label, cntime.DayCompactOf(day), seq)
}

// KeyForDay 与 KeyFor 同义，但**代码形态与日尺都按调用方给的原文用**（不归一）。
//
// 为什么必须有这一版（2026-12-02 施工时抓到）：仓里同时存在两种形态的键——
//
//	· 引擎买入键用裸码 + 紧凑日（`buy:600000:dragon:20261202`）；
//	· 回报回填的买入/卖出键用**完整 TS 码** + 横线日（`buy:600519.SH:...:2026-11-13`）；
//	· 纸面 t0 键用完整 TS 码 + 紧凑日（`t0:600000.SH:...:20261202:3`）。
//
// 归一代码或重排日尺都会**改变已发出委托的键**，当日幂等立刻断（同一天同一腿被当成两笔）。
// 所以单点化的边界只是"拼接只此一处"：KeyFor（时间版）负责裸码归一，
// KeyForDay（原文版）负责逐字保留调用方已经算好的形态，两者都不替对方做转换。
func KeyForDay(ns Namespace, code, label, day string, seq int) string {
	if day == "" || code == "" {
		return ""
	}
	switch ns {
	case NsBuy, NsSell:
		return fmt.Sprintf("%s:%s:%s:%s", ns, code, label, day)
	case NsT0:
		if seq <= 0 {
			return ""
		}
		return fmt.Sprintf("%s:%s:%s:%s:%d", ns, code, label, day, seq)
	}
	return ""
}

// AllowedAssetsOf 账户级资产准入集合（B9 的纯函数形态）。
//
// 口径：A 股恒真（今天的行为不变）；黄金只有"账号开关 ∧ 平台白名单"都成立才进集合。
// 未来 ETF / 港股各自加一条键即可，**不改执行/风控/持仓任一文件**（B9 的验收口径）。
//
// 为什么放在 book 而不是 config：这里是"谁有资格分配目标空间"的判断，属持仓层职责；
// config 只提供原始开关值。两处调用点（引擎自动派发 / 服务手动单）都问这一处。
func AllowedAssetsOf(goldLive bool) map[string]bool {
	out := map[string]bool{assetclass.ClassAShare: true}
	if goldLive {
		out[assetclass.ClassGoldETF] = true
	}
	return out
}

// ArbitrateIntents 多路信号源的**统一限额**（B7 的纯函数形态）。
//
// 语义（顺序即优先级，先到先得）：
//   - 卖出一律放行（退出不该被额度挡；可卖量由 Sellable 单独管）；
//   - 买入按 `room` 顺序扣减：某一笔要得比剩余多 ⇒ 削减到剩余并在 Reason 里写明；
//   - 削减到 0 ⇒ 该笔**不出现**在计划里（零股委托必被柜台打回，与 T1 闸同一条纪律）；
//   - `room` 为负按 0 处理（超出目标时不许靠"负数"把后面的单加成更大的正数）。
//
// 价格来源由调用方给（`priceOf`），本函数不查行情：它必须能被回测与纸面复用。
// 返回的计划里 Qty 已按一手取整；`lotOf` 为 nil 时按 assetclass 的默认手数。
func ArbitrateIntents(intents []Intent, room float64, priceOf func(code string) float64,
	lotOf func(code string) int) []OrderPlan {
	if room < 0 {
		room = 0
	}
	if priceOf == nil {
		priceOf = func(string) float64 { return 0 }
	}
	if lotOf == nil {
		lotOf = assetclass.LotSizeOf
	}
	plans := make([]OrderPlan, 0, len(intents))
	left := room
	for _, in := range intents {
		lot := lotOf(in.Code)
		if lot <= 0 {
			lot = assetclass.AShareLot
		}
		px := priceOf(in.Code)
		if in.Side != "买入" {
			// 卖出：原量原样出去（数量由调用方按可卖量先裁过）。
			if in.Qty > 0 {
				plans = append(plans, OrderPlan{Code: in.Code, Side: in.Side, Qty: in.Qty,
					Price: px, Source: in.Source, Strategy: in.Strategy})
			}
			continue
		}
		want := in.Amount
		if in.Qty > 0 && px > 0 {
			want = float64(in.Qty) * px
		}
		if want <= 0 || px <= 0 {
			// 缺价/缺额：不猜（缺价按 0 算会把买入变成"永远 0 股"的假计划）。
			plans = append(plans, OrderPlan{Code: in.Code, Side: in.Side, Qty: 0,
				Price: px, Source: in.Source, Strategy: in.Strategy, Reason: "no_price_or_amount"})
			continue
		}
		use := want
		reason := ""
		if use > left {
			use = left
			reason = "room_clipped"
		}
		qty := int(use/px) / lot * lot
		if qty <= 0 {
			continue // 不足一手：不生成零股委托
		}
		plans = append(plans, OrderPlan{Code: in.Code, Side: in.Side, Qty: qty,
			Price: px, Source: in.Source, Strategy: in.Strategy, Reason: reason})
		left -= float64(qty) * px
		if left <= 0 {
			left = 0
		}
	}
	return plans
}

// TPoolInput T 池恒等式的全部输入（owner 2026-12-02 18:1x/18:58 最终口径）。
// 全部数字必须来自同一轮读数：Total/Ceiling/MS/TM/Ramp 取 `fundsTargetCurRoomWithScales`
// 的入参，BuyLeg/SellLeg 取同一轮 tLiveBook 的 T 腿净额，不许各自再取一次行情。
type TPoolInput struct {
	Total   float64 // A：总资产（现金 + 持仓市值），不再乘天花板
	Ceiling float64 // C：rules.sizing.max_total_position_pct，≤0 或 >1 归一 1.00
	MS      float64 // 市场缩放
	TM      float64 // 侧策略目标乘子（缺省/异常按 1.0）
	Ramp    float64 // D7 分时释放（缺省/异常按 1.0；bull 1.15 可顶穿天花板）
	BuyLeg  float64 // 已成交的正 T 买腿市值（战略仓要减去）
	SellLeg float64 // 已成交的反 T 卖腿市值（战略仓要加回）
	// StratNet §PATTERN-TPOOL（2026-12-04）：本轮**实际战略净额**（持仓 + 在途战略买单 − 正T + 反T，
	// 与 fundsTargetCurRoomWithScales 的 cur 同口径）。零值 0 时与旧公式逐字节相同 ⇒ 现有调用点
	// 不需要改；形态战法门的调用点传真实净额，池才会为"超出动态/战略预留的部分"收窄。
	// English: actual strategic net exposure; zero keeps the legacy formula byte-identical.
	StratNet float64
}

// TPoolRoomOf 账户级 T 仓金额的**唯一产出点**（B11 / A6-11）。
//
//	D = A × min(MS×TM, C)          动态仓，不含 ramp
//	S = D × ramp − 正T + 反T       战略仓，T 腿净额与 fundsTargetCurRoom 的 cur 同口径
//	S ≤ D ⇒ T仓 = A − D
//	S ≥ D ⇒ T仓 = A − S           顶穿部分从池里扣，负数按 0
//
// 这是 owner 三次口述后的最终版：天花板必须参与 min（带天花板的版本），
// ramp 只在 S 里出现（bear 不走第二支，bull 顶穿才收池）；T 仓是**批准总量**，
// 单票 T 额度（持仓市值×ratio，ratio∈[25%,50%]）只是申请量，
// 全局 Σ单票额度 + 黄金战略额度 ≤ T仓，超额 T 腿优先（黄金只能用剩余）。
func TPoolRoomOf(in TPoolInput) float64 {
	a := in.Total
	if a <= 0 || math.IsNaN(a) || math.IsInf(a, 0) {
		return 0
	}
	ceiling := in.Ceiling
	if ceiling <= 0 || ceiling > 1 || math.IsNaN(ceiling) {
		ceiling = 1.0
	}
	tm := in.TM
	if tm <= 0 || math.IsNaN(tm) || math.IsInf(tm, 0) {
		tm = 1.0
	}
	ramp := in.Ramp
	if ramp <= 0 || math.IsNaN(ramp) || math.IsInf(ramp, 0) {
		ramp = 1.0
	}
	ms := in.MS
	if ms < 0 || math.IsNaN(ms) || math.IsInf(ms, 0) {
		ms = 0
	}
	d := a * math.Min(ms*tm, ceiling)
	s := d*ramp - in.BuyLeg + in.SellLeg
	if s < 0 {
		s = 0
	}
	// §PATTERN-TPOOL：pool = A − max(D, S, StratNet)。
	// 为什么第三项对 max(D,S) 计而不是对 S 计：熊市 S = D×ramp − 买腿 + 卖腿 远小于 D，
	// 拿 S 当基座会把 D−S 那段重复扣一次，池被凭空缩小。StratNet ≤ max(D,S) 时与旧值逐值相同。
	pool := a - d
	if s > d {
		pool = a - s
	}
	if in.StratNet > d && in.StratNet > s {
		pool = a - in.StratNet
	}
	if pool < 0 {
		return 0
	}
	return pool
}
