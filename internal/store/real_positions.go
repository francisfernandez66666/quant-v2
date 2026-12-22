// Package store — SQLite 历史数据存储层。
// real_positions.go：实盘账本（AUTO_TRADING_PLAN M1）的真实持仓/委托/成交存取。
// 数据源为国内 QMT 网关回报（全量对账 positions 事件 + 增量 trade/order 事件），
// 与纸面账本（report.Report JSON）完全独立（双账本并存）。
// English: real-book persistence for AUTO_TRADING_PLAN M1 — real positions/orders/fills written from
// the domestic QMT gateway reports (full reconciliation + incremental trade/order events), fully
// independent of the paper book (report.Report JSON). Dual ledgers coexist.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/opslog"
)

// RealPosition 实盘持仓行。
// （RealPosition is one row of the live book.）
// 锚点来源枚举（§DYN-T 批 8 实盘侧补齐）。字面量与 `internal/paper/anchor_backfill.go` 的同名
// 常量必须逐字一致：影子对照表、回填报告、面板与实盘 T 闸门都是跨两本账比对这个值，
// 改一边就等于把合格票判成不合格（或反之），而这类漂移在两本账里看起来都像"数据本来就有差异"。
// 为什么不用一个共享常量包：paper 单向不依赖 store，把枚举挪到 store 让 paper 反向引用会成环，
// 所以两侧各留一份，并由门禁 §127 按字面量逐一对齐（等值锁，不是靠注释约定）。
// English: anchor provenance enum; the literals must stay byte-identical with the paper book's
// copies, and the repo gate asserts that instead of trusting a comment.
const (
	// AnchorSourceFirstLot 层账最早批次可证的首买价（纸面账本口径）。
	AnchorSourceFirstLot = "first_lot"
	// AnchorSourceFirstBuyOrder 买入首成交建行时冻结的锚点（实盘账本口径）。
	AnchorSourceFirstBuyOrder = "first_buy_order"
	// AnchorSourceCostFallback 摊薄成本回落档：判风险线用；2026-11-18 owner 裁决后也允许开 T
	// （见 anchorTicketSources 的说明：物理机上没有首买成交可证的持仓，否则 T 永远开不了）。
	AnchorSourceCostFallback = "cost_fallback"
	// AnchorSourceCounterSnapshot 柜台快照回填的锚点（只在本地锚点缺失时写一次，带溯源）。
	// §PENDING-FIX-1202（owner 2026-12-02 裁决）：证据强度介于 first_buy_order 与 cost_fallback
	// 之间，必须允许开 T——否则朋友账号一旦走柜台对账，该票会结构性进不了 T 腿。
	AnchorSourceCounterSnapshot = "counter_snapshot"
	// AnchorSourceNone 任何一档都取不到价（不判线、不开 T）。
	AnchorSourceNone = "none"
)

// RealPosition 柜台持仓行（实盘账本的最小单元）：ts_code/qty/cost_price 是柜台口径，
// anchor_price 是首买锚点（只升不降，见 AnchorTicket）；写入侧字段级校验与成本基准
// 守卫都在 UpsertRealPositions，读侧不得绕过。
type RealPosition struct {
	TsCode    string  `json:"ts_code"`    // TS代码
	Name      string  `json:"name"`       // 名称
	Qty       int     `json:"qty"`        // 数量
	CostPrice float64 `json:"cost_price"` // 成本价
	Amount    float64 `json:"amount"`     // 成交额
	// CanUseQty §0925EVE-W2-A1（2026-09-26）：柜台回报的 T+1 可卖量（网关 broker.py 每行持仓
	// 一直携带 can_use_qty，Go 侧无此 tag → encoding/json 静默丢弃，全仓非测试代码零命中，
	// 卖出可卖量判定只能靠本地成交推算——本批补上这条断腿）。
	// 为什么用 *int 而不是 int/0 哨兵：0 是柜台**真值**（当日新仓全锁、可卖 0 就是 0），
	// 而旧桥通道（qmt_bridge.py 行不含该键）与存量旧行是「没读到」——两者混成 0 会让
	// T+1 闸把「未知」当「不可卖」误拦合法退出，或反向把真 0 当未知放行超卖。
	// 指针天然三态：nil=未知（落库 NULL），&0=柜台真值 0。改前行为：该字段从不入账。
	// English: §A1 — broker-side T+1 sellable qty; *int keeps "counter says 0" distinct
	// from "channel never reported it" (NULL), which an int/0 sentinel would conflate.
	CanUseQty *int `json:"can_use_qty,omitempty"`
	// OpenPrice §0925EVE-W2-A1 冗余键**登记**（裁决见 qmt_gateway/contract/positions_sample.json
	// _meta.redundant_keys）：柜台 open_price，broker.py 同值塞三路出的第三份（另两份是
	// cost_price/highest_price，均已有真实消费链与守卫）。本批不消费、不参与任何判定，
	// 存在的唯一理由是契约双向锁「发出集 ⊆ Go 反射集」——不接住就是静默丢腿（§M4 家族）。
	// 为什么登记而不是清除：三通道字段集被 tests/test_channel_position_fields.py AST 锁死完全
	// 一致，而 qmt_bridge_strategy.py/qmt_bridge.py 不在本批改动边界内，单边清除必打红对齐锁。
	// English: §A1 — registered-only redundant key (emitted by all broker channels); kept so
	// the two-sided contract lock has no silently-dropped leg; never read by any decision.
	OpenPrice    float64 `json:"open_price"`    // 柜台开仓价（冗余键，仅登记契约，不消费）
	HighestPrice float64 `json:"highest_price"` // 持仓以来最高价（加仓/格局判定用）
	Strategy     string  `json:"strategy"`      // 战法
	SignalID     string  `json:"signal_id"`     // 信号ID
	UpdatedAt    string  `json:"updated_at"`    // 更新时间
	// BuyDate §PROD-T1（2026-09-18）：建仓交易日（YYYY-MM-DD，ApplyRealFill 买入首成交落库）。
	// 实盘建议视图 trading.execLogsFromReal 用它填 ExecLog.EntryAt，让"持仓超期离场"按真实
	// 持仓天数判定；空串=开仓日未知（如券商快照对账建的行），下游超期判定自动跳过。
	// English: §PROD-T1 — opening trade date recorded on the first buy fill; empty = unknown
	// (e.g. rows created by broker-snapshot reconcile), and timeout checks skip when unknown.
	BuyDate string `json:"buy_date,omitempty"`
	// AnchorPrice §ANCHOR-FIRST（2026-10-24 裁决二）首次买入价锚点：建仓那笔成交的**含费**
	// 每股成本，写入后任何后续路径（加仓、减仓、对账快照、人工改成本）都不许改写它。
	// 为什么要第三个价而不是把 cost_price 改成首买价：cost_price 是**盈亏口径**（加仓必须摊，
	// 否则已实现盈亏算错），anchor 是**风险线口径**（止盈/止损/移动止盈的分母）。两者混用正是
	// 裁决二要终结的形态——高位加仓把 cost_price 抬高，止损线跟着抬高、移动止盈的
	// `highest > cost` 资格直接被抹掉。
	// 0=未知（存量行、券商快照建的行）：影子期不参与判定、对照表点名，回填属 W3（Q10 之后）。
	// 唯一写入点＝ApplyRealFill 买入首成交；对账 upsert 用「本地优先」CASE 保护（同 §N-6 姿势），
	// 券商快照永远不许把锚点回拉或补写。
	// English: §ANCHOR-FIRST — fee-inclusive per-share cost of the opening fill, immutable after
	// that write. cost_price stays the P&L basis (add-ons must dilute it); the anchor is the risk-line
	// basis. 0 = unknown (legacy rows / snapshot-created rows), named in the shadow table, backfilled in W3.
	AnchorPrice float64 `json:"anchor_price,omitempty"`
	// AnchorSource §DYN-T（批 8 补齐）锚点来源：与 paper 账本同枚举
	// （first_lot / first_buy_order / cost_fallback / none，空串=未知）。
	// 为什么实盘也必须有这一列：§8.4.5 的口径是"只有来源可证的锚点才允许开日内回转腿"。
	// 只存 anchor_price 而不存来源，回填过的成本档与建仓即冻结的首买价档在库里**长得一模一样**，
	// 于是"用摊薄成本冒充锚点"这条被裁决二终结的路径会从实盘 T 侧绕回来。
	// 写入点只有两处：买入首成交建行（first_buy_order）与存量回填（cost_fallback）；
	// 对账快照只在来源为空时补齐、绝不改写已有非空来源（2026-11-13 裁决：与 anchor_price 同一条"只补不拉"纪律）。
	// English: §DYN-T — where the anchor came from; the live T gate needs it because a cost-derived
	// anchor is fine for risk lines but must never justify an intraday round-trip.
	AnchorSource string `json:"anchor_source,omitempty"`
	// CurPrice §前端实盘持仓现价/盈亏展示用：由 handleRealPositions 装配实时行情快照填充，
	// 网关回报本身不含实时价（仅 cost_price）。English: live price for the real-position table;
	// filled from the quote snapshot by handleRealPositions, not carried in gateway reports.
	CurPrice float64 `json:"cur_price"` // 实时现价（浮动盈亏计算用）
	// UserID §GAP1.10 多租户归属：网关回报 user_id 写入；空串=遗留全局行（对所有人可见，
	// 兼容单老板存量部署）。English: §GAP1.10 owner account; empty = legacy global row.
	UserID string `json:"user_id,omitempty"` // 归属用户
	// AssetClass §POSITION-LAYER B2（2026-12-02）资产类别：assetclass.ClassAShare / ClassGoldETF
	// （表默认 'a_share'，存量行与所有走 A 股口径的写入路径都不需要感知它）。
	// 为什么是**行属性**而不是分表维度：1:N 下每账号已按 user_id 一本，资产差异只影响
	// 手数/T+N/涨跌停判定（B1 的 AssetSpec），不影响归属与主键——分表会让"一个账号持
	// A 股 + 黄金"变成两本账，目标空间与 T 池额度立刻算不出来。
	// 空串读取时按 a_share 解释（老库补列的 DEFAULT 已保证非空，指针对空只为兼容手工 SQL）。
	// English: B2 — per-row asset class; a position-level attribute, never a table dimension,
	// because 1:N tenancy already partitions by account and the P&L/T-pool math must see one book.
	AssetClass string `json:"asset_class,omitempty"`
}

// RealOrder 实盘委托单行（signal_id 为幂等键）。
// （RealOrder is one live order ticket; signal_id is the idempotency key.）
type RealOrder struct {
	OrderID   string  `json:"order_id"`          // 订单ID
	SignalID  string  `json:"signal_id"`         // 信号ID
	Code      string  `json:"code"`              // 代码
	Side      string  `json:"side"`              // 方向
	Status    string  `json:"status"`            // 状态
	Price     float64 `json:"price"`             // 价格
	Qty       int     `json:"qty"`               // 数量
	CreatedAt string  `json:"created_at"`        // 创建时间
	UserID    string  `json:"user_id,omitempty"` // §W2-10 归属账号（空=遗留全局行）
	// §C2 下单时点市场 VWAP（元/股）与来源/时间；0/空=未采集，不伪造。
	// English: §C2 market VWAP at order time plus source/as-of; zero/empty = not captured.
	MarketVWAP           float64 `json:"market_vwap,omitempty"`
	VWAPSource           string  `json:"vwap_source,omitempty"`
	VWAPAsOf             string  `json:"vwap_as_of,omitempty"`
	SignalVWAPPremiumPct float64 `json:"signal_vwap_premium_pct,omitempty"`
	// §C2 软回踩单按单超时秒数（0=沿用全局 cancel_stale_sec）。
	// English: §C2 per-order timeout for pullback entries (0 = global cancel_stale_sec).
	TimeoutSec int `json:"timeout_sec,omitempty"`
	// IntradayT §DYN-T（批7/W8-A）：本委托是日内回转（正反 T）的一腿，不是战略建仓/减仓。
	// 消费方有两处，且都必须把"漏标"当成错账而不是小事：
	// ① 目标仓位的 CurStrat 要把它剔出去（否则一笔日内低吸会吃掉战略剩余空间）；
	// ② 集中度闸按净额判 T 买腿（配套的可卖量复核在 risk 侧，复核不过退回全额口径）。
	// English: marks a live order as one leg of an intraday round-trip, consumed by the target-position
	// model and the concentration gate.
	IntradayT bool `json:"intraday_t,omitempty"`
	// §SIGNAL-ATTRIBUTION（2026-12-03）：下单时点的信号价与腿身份（口径同 RealFill 同名四列）。
	SignalPrice       float64 `json:"signal_price,omitempty"`
	SignalLabel       string  `json:"signal_label,omitempty"`
	SignalKind        string  `json:"signal_kind,omitempty"`
	SignalPriceSource string  `json:"signal_price_source,omitempty"`
	// CancelRequestedAt/CancelSource/CancelReason §CANCEL-STATE（2026-10-28）：撤单请求的留痕。
	// 「撤单中」不是终态：请求发出只证明客户端受理，交易所可能拒绝（收盘集合竞价/已成交），
	// 所以把请求时刻与来源单独记下来，终态仍由回报/快照裁决。
	// English: audit columns for the cancel request itself (request ≠ exchange confirmation).
	CancelRequestedAt string `json:"cancel_requested_at,omitempty"`
	CancelSource      string `json:"cancel_source,omitempty"`
	CancelReason      string `json:"cancel_reason,omitempty"`
	// Reason 本次回报携带的拒因（不落列，只用于状态迁移判定，例如 §CANCEL-REJECT 回退）。
	Reason string `json:"-"`
}

// RealFill 实盘成交回报行。
// （RealFill is one live fill report.）
type RealFill struct {
	ID       int64   `json:"id"`        // 自增 ID
	OrderID  string  `json:"order_id"`  // 订单ID
	Code     string  `json:"code"`      // 代码
	Name     string  `json:"name"`      // 名称（成交回报携带，建仓回填）
	Side     string  `json:"side"`      // 方向
	Price    float64 `json:"price"`     // 价格
	Qty      int     `json:"qty"`       // 数量
	Amount   float64 `json:"amount"`    // 成交额
	TradedAt string  `json:"traded_at"` // 成交时间
	SignalID string  `json:"signal_id"` // 信号ID
	// TradeID §M4（2026-09-22 PM 批）券商成交编号：网关回报一直携带，旧 Go 信封没有该 tag
	// → 本地 fills 只剩复合键判重（同委托同秒同价同量的两笔真实部成会被误判为重放丢单）。
	// 空串=券商未给（旧行/交割单回灌路径），判重自动退回复合键。
	// English: §M4 — broker trade number, long emitted by the gateway but silently dropped by the
	// old Go envelope. Empty (legacy rows / settlement backfill) falls back to composite dedup.
	TradeID  string  `json:"trade_id,omitempty"`
	UserID   string  `json:"user_id,omitempty"`   // §W2-10 归属账号
	Fee      float64 `json:"fee,omitempty"`       // §WS-B 手续费（交割单回灌）
	StampTax float64 `json:"stamp_tax,omitempty"` // §WS-B 印花税（交割单回灌）
	Serial   string  `json:"serial,omitempty"`    // §WS-B 券商交割流水号（三方对账关联键）
	// §SIGNAL-ATTRIBUTION（2026-12-03）信号价与腿身份：只回答"这笔单按什么价、哪条腿做的决策"。
	// 与 Price（成交价）、orders.price（委托价）三者刻意分开；取不到时 0/空 + source=missing，
	// 绝不用成交价倒推（那会让"复盘信号质量"变成看成交价，等于自己骗自己）。
	// English: signal price / leg identity, kept distinct from fill price and order price.
	SignalPrice       float64 `json:"signal_price,omitempty"`
	SignalLabel       string  `json:"signal_label,omitempty"`
	SignalKind        string  `json:"signal_kind,omitempty"`
	SignalPriceSource string  `json:"signal_price_source,omitempty"`
	// SignalRemark 载体原始委托备注（只做审计与日检对账，绝不进幂等锚）。
	SignalRemark string `json:"signal_remark,omitempty"`
	// §FILL-AMEND（2026-09-23）勘误收敛点回填的元信息：本结构由 fills_effective 视图读出时，
	// Side = **生效方向**（人工勘误优先），OrigSide = 柜台原始方向，AmendID>0 表示这笔已被勘误。
	// 为什么必须同时带两者：前端逐笔改判入口要展示"原方向 → 现方向"，审计要能对上原行；
	// 只回显生效方向会让人无法判断这笔是否已被人工动过（=最容易二次改错的形态）。
	// 直接从原始 fills 表读的路径（判重/幂等）不填这些字段，零值即"未勘误"。
	// English: Side is the EFFECTIVE direction (amended when a correction is applied); OrigSide
	// keeps the raw broker direction, AmendID>0 marks a corrected row.
	OrigSide string `json:"orig_side,omitempty"` // 柜台原始方向（未勘误时与 Side 相同）
	AmendID  int64  `json:"amend_id,omitempty"`  // 生效勘误行 ID（0=未勘误）
	// §C2 成交时点的市场 VWAP 与成交价偏差（正=买贵/卖便宜）。0=未采集。
	// English: §C2 market VWAP at fill time and the fill-vs-VWAP premium (positive = worse).
	MarketVWAP         float64 `json:"market_vwap,omitempty"`
	FillVWAPPremiumPct float64 `json:"fill_vwap_premium_pct,omitempty"`
	VWAPSource         string  `json:"vwap_source,omitempty"`
	VWAPAsOf           string  `json:"vwap_as_of,omitempty"`
	AmendReason        string  `json:"amend_reason,omitempty"`   // 勘误理由（审计回显）
	AmendOperator      string  `json:"amend_operator,omitempty"` // 勘误提交人
	// AmendKey 本行的勘误匹配键（Go 侧单点计算，见 FillAmendKey）：前端用它把"已提交、
	// 尚未批准"的影子勘误挂到正确的成交行上。
	AmendKey string `json:"amend_key,omitempty"`
}

// realTsCodeRe §F2（2026-09-22 修复批）：持仓对账行 ts_code 的合法格式——
// 6位数字 + .SH/.SZ/.BJ 交易所后缀（与 data.ExchangeSuffix 产出口径一致）。
// English: §F2 — the only accepted ts_code shape on reconcile rows: 6 digits + .SH/.SZ/.BJ.
var realTsCodeRe = regexp.MustCompile(`^[0-9]{6}\.(SH|SZ|BJ)$`)

// ErrInvalidPositionReport §F2：对账快照字段级校验失败的哨兵错误——任一行 ts_code 为空或
// 非法格式即整批拒收（不落库），上层（handleQMTReport）据 errors.Is 映射为 HTTP 400。
// 锤实背景（FIX_PLAN §6.2）：一行 ts_code=<空串> 的垃圾行会永久误触发「本地有仓+空快照 409
// 守卫」，真实全平再也无法经对账通道落账；且主键 (ts_code,user_id) 下的空串行本身就是脏数据。
// English: §F2 sentinel — any invalid ts_code rejects the whole snapshot before any write;
// the HTTP layer maps it to 400 via errors.Is.
var ErrInvalidPositionReport = errors.New("positions 快照字段校验失败")

// ensureCanUseQtyColumn §0925EVE-W2-A1：real_positions.can_use_qty 列的幂等补列（可空 INTEGER）。
// NULL=未知（存量旧行 / 通道未携带该键），0=柜台真值 0——列级三态正是 RealPosition.CanUseQty
// 用 *int 的落库承接面，禁止给该列加 DEFAULT 0（会把「没读到」洗成「不可卖」，误拦合法退出）。
// 为什么惰性补列而不进 store.go 的集中迁移清单：本批改动边界钉死在 real_positions*.go
// （并行批次活跃于同仓），沿用同包 real_account.go ensureRealAccountTable 的惰性 DDL 先例，
// 走 hasColumn+ALTER 的既有幂等模式（PRAGMA + 条件 ALTER 均为元数据级操作，成本可忽略）。
// English: §A1 — idempotent lazy ADD COLUMN for can_use_qty (nullable, deliberately no
// DEFAULT 0 so NULL/unknown stays distinguishable from a genuine counter zero).
func (d *DB) ensureCanUseQtyColumn() error {
	has, err := d.hasColumn("real_positions", "can_use_qty")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	if _, err := d.db.Exec(`ALTER TABLE real_positions ADD COLUMN can_use_qty INTEGER`); err != nil {
		return fmt.Errorf("store migrate real_positions add can_use_qty: %w", err)
	}
	return nil
}

// ensureAnchorPriceColumn §ANCHOR-FIRST（2026-10-24 裁决二）：real_positions.anchor_price 的幂等
// 补列（可空 REAL）。存量行保持 NULL=锚点未知，读侧一律 COALESCE(anchor_price,0) 归一成 0，
// 绝不用 0 冒充「首买价就是 0」。补列姿势与 ensureCanUseQtyColumn 同族（惰性 DDL，不改集中迁移清单）。
// English: §ANCHOR-FIRST — idempotent lazy ADD COLUMN for anchor_price (nullable REAL; readers
// COALESCE to 0 = "unknown", never "the first buy was free").
func (d *DB) ensureAnchorPriceColumn() error {
	has, err := d.hasColumn("real_positions", "anchor_price")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	if _, err := d.db.Exec(`ALTER TABLE real_positions ADD COLUMN anchor_price REAL`); err != nil {
		return fmt.Errorf("store migrate real_positions add anchor_price: %w", err)
	}
	return nil
}

// AnchorTicket 这笔实盘持仓有没有"开日内回转腿"的资格（§8.4.5 锚点前置，与 paper 侧
// `Position.AnchorTicket()` 同一判据的实盘形态）。
//
// 为什么有 anchor_price 还不够：`none` 档与来源为空的行**根本没有可证基准**，拿它们开 T
// 等于让卖出裁决在一条虚构的线上工作；`cost_fallback` 的锚点至少是一个真实成交成本，
// 只是可能被加仓或正 T 买腿摊薄过——这个已知代价由 owner 2026-11-18 裁决接受（见下）。
// English: a T ticket needs a non-zero anchor with a known provenance; `none` and empty
// stay closed, while a cost-derived anchor is admitted by the 2026-11-18 owner ruling below.
// anchorTicketSources 有"开日内回转腿"资格的锚点来源档位——AnchorTicket 判据的**唯一清单**。
//
// 为什么提成清单（§DERIVE-CARRIER-1105，2026-11-05）：载体那条移植腿判的是同一件事
// （rules_t 的 t_anchor_ok_sources），而它没有 Go 的方法可调，只能收一张表。
// 以前这张表只存在于 `return` 那一行的两个 `==` 里——载体侧要么抄、要么猜，
// 抄对了也仍然是两本账：这里加一档、那边不知道，判据就从移植侧漂走。
// 清单与那两个常量同源（就是它们本身），所以枚举改动只有一处要动。
// 空串（存量行没写来源）刻意不在清单里：判据是"来源必须是可证那一档"，缺证据＝没资格。
//
// §T-ANCHOR-COSTFALLBACK（owner 2026-11-18 裁决）：把 cost_fallback 也收进清单。
// 原口径（§8.4.5）把它挡在门外，理由是摊薄成本会被历史加仓/正 T 买腿改写，等于让一笔
// 日内低吸移动自己的退出基准。但这条门在物理机上是**永久关死**的：那台柜台的既有持仓都是
// 券商快照建行，没有首买成交可证，启动回填只能写 cost_fallback ⇒ T 腿从上线起一天都没开过。
// owner 因此裁决"以摊薄成本为锚点也允许开 T"，接受"锚点随加仓漂移"这个已知代价；
// `none` 与空串仍然不开腿——那不是"用一个可疑的基准"，而是根本没有任何基准。
// English: the single list of provenances that grant the intraday round-trip ticket; the
// carrier reads the same list instead of re-typing the comparisons. A cost-derived anchor is
// admitted by explicit owner ruling (2026-11-18); unknown provenance stays closed.
var anchorTicketSources = []string{
	AnchorSourceFirstBuyOrder, AnchorSourceFirstLot, AnchorSourceCostFallback, AnchorSourceCounterSnapshot,
}

// AnchorTicket 判定该持仓是否带有效首买锚点（AnchorPrice>0）：锚点缺失时 T 腿/纪律
// 判定按弃权处理——拿不到真锚点绝不造数。
func (p RealPosition) AnchorTicket() bool {
	if p.AnchorPrice <= 0 {
		return false
	}
	for _, src := range anchorTicketSources {
		if p.AnchorSource == src {
			return true
		}
	}
	return false
}

// ensureAssetClassColumn §POSITION-LAYER B2：real_positions.asset_class 的幂等补列
// （TEXT NOT NULL DEFAULT 'a_share'）。与 ensureAnchorSourceColumn 同族（惰性 DDL），
// 之所以在集中迁移清单里也登记一份：迁移跑在 Open 时，而读路径可能先于它被调用（测试夹具、
// 手工 SQL 造的老库），这里补一层保证"读 asset_class 时列一定在"。
// 默认值 a_share 是**业务口径**不是占位符：本列上线前的每一行都是 A 股持仓。
// English: idempotent lazy column for the per-row asset class, defaulting to a_share because
// every row that predates this column is an A-share position.
func (d *DB) ensureAssetClassColumn() error {
	has, err := d.hasColumn("real_positions", "asset_class")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	if _, err := d.db.Exec(`ALTER TABLE real_positions ADD COLUMN asset_class TEXT NOT NULL DEFAULT 'a_share'`); err != nil {
		return fmt.Errorf("store migrate real_positions add asset_class: %w", err)
	}
	return nil
}

// ensureAnchorSourceColumn §DYN-T：real_positions.anchor_source 的幂等补列（TEXT NOT NULL DEFAULT <空串>）。
// 与 ensureAnchorPriceColumn 同族（惰性 DDL，不进集中迁移清单），存量行落 <空串>＝来源未知。
// <空串> 与 'none' 在门判上同义（都不可开 T 腿），区别只在语义来源：<空串> 是"这列上线前的行"，
// 'none' 是"回填时明确算过、任何一档都取不到价"。
// English: idempotent lazy column for the anchor provenance; legacy rows read as "unknown".
func (d *DB) ensureAnchorSourceColumn() error {
	has, err := d.hasColumn("real_positions", "anchor_source")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	if _, err := d.db.Exec(`ALTER TABLE real_positions ADD COLUMN anchor_source TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("store migrate real_positions add anchor_source: %w", err)
	}
	return nil
}

// costBasisDropped §N-6（2026-09-22 傍晚批复验，裁决 11=本地含费优先）守卫**留痕**判定：
// 本轮对账快照的 cost_price 是否会被保护丢弃。它不参与落库——保护由 upsert 里的 CASE 完成，
// 本函数只负责让保护不再"自身静默"（本批主题是静默失效）。两处口径必须逐项一致：
// 本地 >0 即保留本地，此时快照值只要与本地不同就是被丢弃的那个值。
// English: §N-6 observability predicate — whether the snapshot's fee-less cost is being dropped
// by the local-wins guard (the guard itself lives in SQL; this only makes it visible).
func costBasisDropped(localCost, snapshotCost float64) bool {
	return localCost > 0 && snapshotCost != localCost
}

// CostGuardDrops §N-6 累计计数：对账快照成本被本地含费基准丢弃的次数（进程内，重启归零）。
// 用途：排障时区分"守卫从没触发"与"守卫一直在挡"——现网若持续增长说明券商侧 open_price
// 缺失/口径不符，是数据源问题而非账本问题；测试用它断言守卫确实生效过。
func (d *DB) CostGuardDrops() int64 { return d.costGuardDrops.Load() }

// validateRealPositions §F2：全量对账入口校验。空快照（len==0，合法全平语义）直接放行；
// 任一行 ts_code 空或非法格式 → 返回包装了 ErrInvalidPositionReport 的错误（含行号与原值），
// 调用方必须整批拒收并 opslog 留痕，绝不部分落库。
// English: §F2 entry validation for full reconciliation snapshots; empty = legit flat passes,
// any malformed ts_code rejects the entire batch with row context.
func validateRealPositions(pos []RealPosition) error {
	for i := range pos {
		if !realTsCodeRe.MatchString(pos[i].TsCode) {
			return fmt.Errorf("%w: 第 %d 行 ts_code=%q 为空或非法格式（应为 6位数字+.SH/.SZ/.BJ）",
				ErrInvalidPositionReport, i, pos[i].TsCode)
		}
	}
	return nil
}

// UpsertRealPositions 全量对账写入：以网关推送的持仓集合为准，逐条 upsert 并移除已不在集合内的旧持仓。
// 返回替换后的持仓数量。English: full-reconciliation write — upserts every gateway position and drops
// rows absent from the push; returns the resulting position count.
//
// ⚠ 入口定位（§N-6 复验登记，2026-09-22 傍晚批）：**测试专用入口**。生产链路（Controller.Reconcile
// / MaybeReconcile / handleQMTReport 的 positions 事件）一律走账号隔离版 ReconcilePositionsForUser，
// 全仓 grep 证实本函数只有 *_test.go 调用者（多租户下它的"空快照 DELETE 全表"分支是历史清库炸弹，
// 现按 user_id 作用域收敛，但仍不该被生产复用）。函数按要求保留不删，改动与 ReconcilePositionsForUser
// 同步：列保护口径、§N-6 成本基准守卫两边一致，避免"测试路径测的是一条生产不再走的语句"。
func (d *DB) UpsertRealPositions(pos []RealPosition) (int, error) {
	// §F2（2026-09-22 修复批）：字段级校验前置——任一行 ts_code 非法即整批拒收不落库。
	if err := validateRealPositions(pos); err != nil {
		log.Printf("[store] §F2 持仓对账整批拒收: %v", err)
		opslog.Logf("quant", "持仓对账整批拒收(§F2 字段校验)：%v", err)
		return 0, err
	}
	// §A1：can_use_qty 惰性补列（幂等），旧库首次写入即建列，存量行为 NULL=未知。
	if err := d.ensureCanUseQtyColumn(); err != nil {
		return 0, err
	}
	// §ANCHOR-FIRST：anchor_price 惰性补列（幂等），存量行 NULL=锚点未知。
	if err := d.ensureAnchorPriceColumn(); err != nil {
		return 0, err
	}
	// §DYN-T：anchor_source 同步补列。本入口与 ReconcilePositionsForUser 是同一口径的孪生语句
	// （函数注释已登记"改动两边同步"），少补一列就会变成"测试路径报 no such column、
	// 生产路径正常"这种永远复现不到现网的红。
	if err := d.ensureAnchorSourceColumn(); err != nil {
		return 0, err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, p := range pos {
		if p.UpdatedAt == "" {
			p.UpdatedAt = cntime.Now().Format("2006-01-02 15:04:05")
		}
		// 2026-11-13 owner ruling (mirror of ReconcilePositionsForUser): a counter
		// snapshot MAY back-fill a missing first-buy anchor, but only with a
		// provable provenance. The uplink sends anchor_price (never anchor_source),
		// so stamp it here rather than letting an unlabelled anchor into the risk line.
		if p.AnchorPrice > 0 && p.AnchorSource == "" {
			p.AnchorSource = "counter_snapshot"
		}
		// §P0-1 多租户：带归属账号的对账先声明遗留全局行，避免复合主键冲突产生重复行。
		if p.UserID != "" {
			if _, err := tx.Exec(`UPDATE real_positions SET user_id=? WHERE ts_code=? AND user_id=''`, p.UserID, p.TsCode); err != nil {
				return 0, fmt.Errorf("claim legacy position %s: %w", p.TsCode, err)
			}
		}
		// §N-6 守卫留痕（与 ReconcilePositionsForUser 同款，测试专用入口同步）：
		// 快照成本被本地含费账丢弃时打 debug 日志 + 计数，保护不得自身静默。
		var localCost float64
		if err := tx.QueryRow(`SELECT cost_price FROM real_positions WHERE ts_code=? AND user_id=?`,
			p.TsCode, p.UserID).Scan(&localCost); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("read local cost %s: %w", p.TsCode, err)
		}
		if costBasisDropped(localCost, p.CostPrice) {
			d.costGuardDrops.Add(1)
			log.Printf("[store] §N-6 快照成本被本地含费账丢弃(裁决11，测试专用入口) %s 用户=%s：快照 %.4f → 保留本地 %.4f",
				p.TsCode, p.UserID, p.CostPrice, localCost)
		}
		_, err := tx.Exec(`INSERT INTO real_positions
			-- §DYN-T：anchor_source 出现在 INSERT 列（建行时知道就带上），
			-- 但**整条缺席下面的 SET 列表**——与 anchor_price 同一条「快照永不覆盖锚点」纪律：
			-- 对账通道不认识来源，让它写就等于给成本档持仓伪造一个可证来源。
			-- English: provenance is stamped when a row is created and never rewritten by a snapshot.
			(ts_code, name, qty, cost_price, amount, highest_price, strategy, signal_id, updated_at, user_id, can_use_qty, anchor_price, anchor_source)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(ts_code, user_id) DO UPDATE SET
				-- §M4（2026-09-22 PM 批）空名快照不得抹空已有名称：券商持仓快照常不带 name，
				-- 旧实现 excluded.name('') 直覆盖 → 实盘持仓页只剩代码。与同语句 strategy 的
				-- §M5 保护同口径（COALESCE(NULLIF(新,''),旧)）。
				-- English: §M4 — keep the stored name when the snapshot carries none (same guard as §M5).
				name=COALESCE(NULLIF(excluded.name,''), real_positions.name),
				-- qty 有意裸写（份额数以柜台为准，只增守卫会把已卖出的量永久留在账上→超卖）。
				qty=excluded.qty,
				-- §N-6（裁决 11=本地含费优先）与 ReconcilePositionsForUser 同款 CASE 保护：
				-- 券商快照的不含费 open_price（缺失时=0）绝不覆盖本地已有的非零含费成本。
				cost_price=CASE WHEN real_positions.cost_price > 0
					THEN real_positions.cost_price ELSE excluded.cost_price END,
				-- amount 与 cost_price 同源推导（选定成本 × 快照数量），杜绝 qty×cost≠amount 错配。
				amount=(CASE WHEN real_positions.cost_price > 0
					THEN real_positions.cost_price ELSE excluded.cost_price END) * excluded.qty,
				-- §M5（2026-09-22 修复批）：strategy 仅在快照携带非空值时覆盖——券商快照不带
				-- 战法归因，旧实现 excluded.strategy('') 直插会把本地战法标记洗成空串。
				-- 对照同语句 highest_price 的 CASE 保护，同函数保护口径现已补齐。
				strategy=COALESCE(NULLIF(excluded.strategy,''), real_positions.strategy),
				updated_at=excluded.updated_at,
				user_id=excluded.user_id,
				-- §A1（20260925EVE-W2 批）柜台 T+1 可卖量：新快照携带（非 NULL）一律覆盖（柜台为
				-- 唯一权威源，裸写与 qty 同理——本地推算不得抬高柜台口径）；未携带（旧桥通道/
				-- 遗留行，excluded 为 NULL）保留最近一次已知值而非清空成未知——COALESCE(新,旧)。
				-- 改前行为：该列不存在，柜台值每轮被 encoding/json 静默丢弃。
				can_use_qty=COALESCE(excluded.can_use_qty, real_positions.can_use_qty),
				-- signal_id 有意不出现在 SET 列表：本入口无归因来源时保持旧值（与
				-- ReconcilePositionsForUser 的 COALESCE 非空才覆盖等效，见 §N-6 同族裸写盘点）。
				-- §ANCHOR-FIRST（2026-10-24 裁决二，**已被 2026-11-13 裁决推翻**）：原口径是
				-- anchor_price 整条缺席 SET 列表——锚点为建仓即冻结的风险线基准，券商快照不得回拉或补写。
				-- 2026-11-13 owner 裁决改为"只补不拉"：仅当现有锚点为 NULL 或 <=0 时用柜台值补齐，
				-- 已有非零风险线绝不回拉；anchor_source 由调用方一次性写入，落定后不再改写。
				-- 新建行走 INSERT 列：本地知道就落值，不知道就 NULL=未知（读侧 COALESCE 归 0，不冒充首买价）。
				-- English: §ANCHOR-FIRST (2026-10-24) originally kept anchor_price out of the SET list
				-- entirely; the 2026-11-13 owner ruling supersedes it with "fill only, never pull back".
				highest_price=CASE WHEN excluded.highest_price > real_positions.highest_price
					THEN excluded.highest_price ELSE real_positions.highest_price END,
				-- 2026-11-13 owner ruling（推翻旧的"永不触碰锚点"口径）：柜台快照可以**补**缺失的锚点，
				-- 但绝不回拉已有非零风险线；来源标记由调用方（counter_snapshot）一次性写入，落定后不再改写。
				-- English: a counter snapshot may fill a missing anchor but never pull back an existing
				-- non-zero risk line; provenance is stamped by the caller and never rewritten once set.
				anchor_price=CASE WHEN real_positions.anchor_price IS NULL OR real_positions.anchor_price <= 0
					THEN excluded.anchor_price ELSE real_positions.anchor_price END,
				anchor_source=CASE WHEN real_positions.anchor_source IS NULL OR real_positions.anchor_source = ''
					THEN excluded.anchor_source ELSE real_positions.anchor_source END`,
			p.TsCode, p.Name, p.Qty, p.CostPrice, p.Amount, p.HighestPrice, p.Strategy, p.SignalID, p.UpdatedAt, p.UserID, p.CanUseQty, p.AnchorPrice, p.AnchorSource)
		if err != nil {
			return 0, fmt.Errorf("upsert real position %s: %w", p.TsCode, err)
		}
	}
	// 移除网关推送中已不存在的持仓（全量对账语义）。
	// §修复 R9（2026-08-29）：原 len(pos)==0 分支是 `DELETE FROM real_positions` 全表删除，
	// 多租户下任一账号推送空快照即清掉所有账号持仓（清库炸弹）。现按 user_id 作用域删除：
	// 仅当 pos 含归属账号时才限定到这些账号行；无归属账号(旧单租户/测试)保留原行为。
	userSet := make(map[string]bool)
	for _, p := range pos {
		if p.UserID != "" {
			userSet[p.UserID] = true
		}
	}
	if len(pos) == 0 {
		if len(userSet) == 0 {
			// 旧单租户 / 测试：保留原整表清空语义
			if _, err := tx.Exec(`DELETE FROM real_positions`); err != nil {
				return 0, err
			}
		} else {
			// 多租户空快照：仅清这些账号行，绝不动他人持仓
			args := make([]any, 0, len(userSet))
			ph := ""
			for u := range userSet {
				if ph != "" {
					ph += ","
				}
				ph += "?"
				args = append(args, u)
			}
			if _, err := tx.Exec(`DELETE FROM real_positions WHERE user_id IN (`+ph+`)`, args...); err != nil {
				return 0, err
			}
		}
	} else {
		codes := make([]any, 0, len(pos))
		placeholders := ""
		for i, p := range pos {
			codes = append(codes, p.TsCode)
			if i > 0 {
				placeholders += ","
			}
			placeholders += "?"
		}
		if len(userSet) == 0 {
			// 旧单租户 / 测试：原整表 NOT IN 语义
			if _, err := tx.Exec(`DELETE FROM real_positions WHERE ts_code NOT IN (`+placeholders+`)`, codes...); err != nil {
				return 0, err
			}
		} else {
			// 多租户：仅删这些账号、且不在推送集合内的行
			args := make([]any, 0, len(codes)+len(userSet))
			ph := ""
			for u := range userSet {
				if ph != "" {
					ph += ","
				}
				ph += "?"
				args = append(args, u)
			}
			args = append(args, codes...)
			if _, err := tx.Exec(`DELETE FROM real_positions WHERE user_id IN (`+ph+`) AND ts_code NOT IN (`+placeholders+`)`, args...); err != nil {
				return 0, err
			}
		}
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM real_positions`).Scan(&n); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// BackfillRealPositionAnchors §ANCHOR-FIRST W3 存量锚点回填（幂等，可每次启动都跑）。
//
// 只处理 anchor_price 为空或 ≤0 且 cost_price>0 的行，把**含费摊薄成本**写成锚点。
// 口径与 paper / report 两本账完全一致（见 paper/anchor_backfill.go 的完整论证）：
//   - 不去翻 fills 表凑"真正的首买价"——保留期裁剪过的历史会凑出一个"像首买价、其实是某天均价"的数，
//     而它一旦落库就会被当成事实参与判线，且再也无法与真锚点区分；
//   - 用成本回填的语义是**切硬对这批存量持仓零位移**，这是能如实交代的最强承诺；
//   - cost_price≤0 的行跳过（无价格信息，写 0 等于没写，读侧照样回落）。
//
// 返回 (本次回填行数, 仍无锚点的剩余行数)。剩余行数不为 0 时上层应记一条日志——
// 那些行在切硬后走"回落成本"路径，属于已知且被接受的降级，但必须可见。
// English: idempotent W3 legacy anchor backfill for the real book — same rule as the paper/report books
// (fee-inclusive cost, never a reconstructed first-buy price). Returns (filled, remaining).
func (d *DB) BackfillRealPositionAnchors() (filled, remaining int64, err error) {
	if err := d.ensureAnchorPriceColumn(); err != nil {
		return 0, 0, err
	}
	// 回填同时写来源：成本档有了来源，2026-11-18 owner 裁决后才允许据此开 T 腿（§8.4.5 原口径
	// 只判线；该裁决的代价与边界写在 anchorTicketSources 上方，改这里前先读那段）。
	// 来源与锚点必须同一条 UPDATE 落库——分两条语句就会出现"锚点已写、来源还是空"的半态，
	// 而那个半态在门判上等价于 none，等于把刚回填好的基准又判回未知。
	if err := d.ensureAnchorSourceColumn(); err != nil {
		return 0, 0, err
	}
	res, err := d.db.Exec(`UPDATE real_positions
		SET anchor_price = cost_price, anchor_source = ?
		WHERE (anchor_price IS NULL OR anchor_price <= 0) AND cost_price > 0`, AnchorSourceCostFallback)
	if err != nil {
		return 0, 0, err
	}
	filled, _ = res.RowsAffected()
	if qerr := d.db.QueryRow(`SELECT COUNT(*) FROM real_positions
		WHERE anchor_price IS NULL OR anchor_price <= 0`).Scan(&remaining); qerr != nil {
		// 计数失败不影响回填本身已生效的事实，按"剩余未知=0"返回并让调用方只打回填数。
		return filled, 0, nil
	}
	return filled, remaining, nil
}

// ReconcilePositionsForUser §R3-8 P1-G 用户隔离的全量对账写入（Controller.Reconcile 专用）：
//   - 每行打 UserID 归属后 upsert；
//   - 删除范围限定在 本账号行 ∪ 遗留全局行（user_id=<空串>）——绝不动其他账号的 scoped 行
//     （旧 UpsertRealPositions 空集合分支是 DELETE FROM real_positions 全表，多租户下是清库炸弹）；
//   - pos 为空 = 网关全平，调用方必须已做「通道在线」守卫（网关 /state 断连时也返回空列表，
//     不可信快照禁止清账）。
//
// English: R3-8 P1-G — user-scoped full reconciliation write: stamps ownership on every row,
// deletes only this account's rows plus legacy global rows; never touches other accounts' rows.
// An empty pos means "gateway flat" — the caller must have verified the channel is connected.
// strict 可选（§OWNER-SCOPE-20261112）：仅柜台回报通道传 true —— 严格只操作
// `user_id = ?` 的行，**不抢占、也不删除 `user_id=”` 的遗留全局行**。
// 事故背景：11-12 08:52 admin 的一帧持仓快照（只有 000520.SZ qty=0）经默认口径
// 把全库 `user_id=”` 的行 claim/DELETE 掉，facai 账号的实盘持仓随之清零。
// 柜台数据只属于持有物理机的 owner 账号，绝不允许顺手清理「共享全局桶」。
// ArchiveLegacyGlobalPositions §L2 F2-①（2026-11-13 owner 裁决「要全部做完」）：
// 把 real_positions 里 user_id=” 的遗留全局行**整批留档**后从主表移除。
// 为什么要做：这一桶是历史串号温床——11-12 08:52 admin 一帧快照曾把它 claim/清掉，
// 间接清光 facai 的持仓；任何"对全局桶写一行"的路径都可能复刻同族事故。
// 留档纪律（**不是删库**）：行一字不改搬进 real_positions_global_archive（含
// archived_at 戳），随时可人工回查或回灌；审计可证，绝不静默消失。
// 幂等：无全局行时零写入（连建表都不做）。写入口同步封口——scopedWrite 403 /
// strict reconcile 不 claim 全局桶 / ApplyRealFill 归属必带账号——主表不会再长出
// 新的 user_id=” 行；CHECK 约束需整表重建，live.db 上做风险大于收益，本批不做。
// English: §L2 F2-① — archive-and-remove the legacy global bucket (preserved verbatim
// in real_positions_global_archive, never silently deleted); idempotent, zero writes
// when the bucket is already empty.
func (d *DB) ArchiveLegacyGlobalPositions() (int, error) {
	// 列面补齐后再 SELECT *：老库可能还没长出 anchor/can_use 列，此时搬运会缺列。
	if err := d.ensureCanUseQtyColumn(); err != nil {
		return 0, err
	}
	if err := d.ensureAnchorPriceColumn(); err != nil {
		return 0, err
	}
	if err := d.ensureAnchorSourceColumn(); err != nil {
		return 0, err
	}
	// §POSITION-LAYER B2（2026-12-02）：归档表是 `CREATE TABLE ... AS SELECT *, '' AS archived_at`
	// 建出来的**列面快照**——主表后来长出的列它不会自动跟上（本批的 asset_class，以及历史上
	// buy_date/anchor_price/anchor_source/can_use_qty 都栽过同一坑），而搬运一旦用
	// `SELECT *` 就是列数不齐、INSERT 直接报错（老库在这里会装不上新版本，而不是悄悄少一列）。
	// 处置改成两段都对齐：① 归档表缺列先按主表定义补；② 搬运写**显式列名**（不赌顺序）。
	if ok, err := d.tableExists("real_positions_global_archive"); err != nil {
		return 0, err
	} else if ok {
		if err := d.alignTableColumns("real_positions", "real_positions_global_archive"); err != nil {
			return 0, err
		}
	}
	cols, err := d.tableColumnNames("real_positions")
	if err != nil {
		return 0, err
	}
	var n int
	if err := d.db.QueryRow(`SELECT count(*) FROM real_positions WHERE user_id=''`).Scan(&n); err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, nil
	}
	if _, err := d.db.Exec(`CREATE TABLE IF NOT EXISTS real_positions_global_archive AS
		SELECT *, '' AS archived_at FROM real_positions WHERE 0`); err != nil {
		return 0, fmt.Errorf("create global archive table: %w", err)
	}
	// CREATE 是 no-op 时（表已存在）仍可能缺列：建完再对齐一次，让下面那条显式列 INSERT 恒成立。
	if err := d.alignTableColumns("real_positions", "real_positions_global_archive"); err != nil {
		return 0, err
	}
	colList := strings.Join(cols, ", ")
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stamp := cntime.Now().Format("2006-01-02 15:04:05")
	if _, err := tx.Exec(`INSERT INTO real_positions_global_archive (`+colList+`, archived_at)
		SELECT `+colList+`, ? FROM real_positions WHERE user_id=''`, stamp); err != nil {
		return 0, fmt.Errorf("archive legacy global rows: %w", err)
	}
	res, err := tx.Exec(`DELETE FROM real_positions WHERE user_id=''`)
	if err != nil {
		return 0, fmt.Errorf("remove archived rows from main table: %w", err)
	}
	if rm, _ := res.RowsAffected(); int(rm) != n {
		return 0, fmt.Errorf("archive/remove count mismatch: counted=%d removed=%d", n, rm)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	log.Printf("[store] §L2 F2-① 遗留全局桶归档完成：%d 行已留档至 real_positions_global_archive（archived_at=%s）", n, stamp)
	opslog.Logf("quant", "遗留全局持仓桶归档迁移(§L2 F2-①)：留档 %d 行，主表全局行清零", n)
	return n, nil
}
