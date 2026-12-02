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
	switch ns {
	case NsBuy, NsSell:
		bare := assetclass.NormalizeBareCode(code)
		if bare == "" {
			return ""
		}
		return fmt.Sprintf("%s:%s:%s:%s", ns, bare, label, cntime.DayCompactOf(day))
	case NsT0:
		if code == "" || seq <= 0 {
			return ""
		}
		return fmt.Sprintf("%s:%s:%s:%s:%d", ns, code, label, cntime.DayCompactOf(day), seq)
	}
	return ""
}
