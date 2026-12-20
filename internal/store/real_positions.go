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
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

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

// archiveLegacyGlobalRealPositions Open 挂载点：失败即拒开库（迁移失败不能带病运行）。
func (d *DB) archiveLegacyGlobalRealPositions() error {
	_, err := d.ArchiveLegacyGlobalPositions()
	return err
}

// 不传 strict 的既有调用方保持原兼容语义（含单测），行为一字不变。
func (d *DB) ReconcilePositionsForUser(userID string, pos []RealPosition, strict ...bool) (int, error) {
	isStrict := len(strict) > 0 && strict[0]
	// §L2 2026-11-13: account-level authorization. A counter report must be
	// scoped to a real account; an empty owner would land in the legacy global
	// bucket and could wipe another account's rows (11-12 incident).
	if isStrict && userID == "" {
		return 0, fmt.Errorf("scopedWrite: empty owner on strict counter reconcile refused")
	}
	// §F2（2026-09-22 修复批）：字段级校验前置——任一行 ts_code 非法即整批拒收不落库，
	// 上层据 ErrInvalidPositionReport 回 400（网关 outbox 按 4xx 永久拒绝进死信，不无限重推）。
	if err := validateRealPositions(pos); err != nil {
		log.Printf("[store] §F2 持仓对账整批拒收(用户=%s): %v", userID, err)
		opslog.Logf("quant", "持仓对账整批拒收(§F2 字段校验) 用户=%s：%v", userID, err)
		return 0, err
	}
	// §A1：can_use_qty 惰性补列（幂等）——生产主路径（Controller.Reconcile / handleQMTReport
	// 的 positions 事件）都经此函数，列在此确保后读取侧无需再兜。
	if err := d.ensureCanUseQtyColumn(); err != nil {
		return 0, err
	}
	// §ANCHOR-FIRST：anchor_price 惰性补列（生产主路径同一时刻确保）。
	if err := d.ensureAnchorPriceColumn(); err != nil {
		return 0, err
	}
	// §DYN-T：anchor_source 同一时刻确保（快照建行也要带得上这列，否则 INSERT 报 no such column）。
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
		if userID != "" {
			p.UserID = userID
		}
		// 2026-11-13 owner ruling: a counter snapshot MAY back-fill a missing
		// first-buy anchor, but only with a provable provenance. The uplink
		// sends anchor_price (never anchor_source), so stamp it here rather
		// than letting an unlabelled anchor into the risk line.
		if p.AnchorPrice > 0 && p.AnchorSource == "" {
			p.AnchorSource = "counter_snapshot"
		}
		// §P0-1 多租户主键：同一股票先声明遗留全局行，避免复合主键冲突产生重复行。
		// English: claim any legacy global row for this account before upserting.
		// §OWNER-SCOPE：严格模式（柜台回报）不 claim —— 全局行可能属于别的账号，
		// 抢占等于把别人的持仓改写成 owner 名下；宁可留孤儿行，也不串号。
		if userID != "" && !isStrict {
			if _, err := tx.Exec(`UPDATE real_positions SET user_id=? WHERE ts_code=? AND user_id=''`, userID, p.TsCode); err != nil {
				return 0, fmt.Errorf("claim legacy position %s: %w", p.TsCode, err)
			}
		}
		// §N-6（2026-09-22 傍晚批复验，owner 裁决 11=本地含费优先）成本基准守卫留痕：
		// 先读本地既有成本，判断本轮快照是否会被丢弃——守卫本身若也"静默"，就还是本批要根治的
		// 那类静默失效（券商 open_price 缺失时按 0 落库、含费成本被洗掉，下游三条判定线输入消失
		// 却零日志）。故命中丢弃时打一条 debug 日志 + 递增计数（CostGuardDrops 可读）。
		var localCost float64
		if err := tx.QueryRow(`SELECT cost_price FROM real_positions WHERE ts_code=? AND user_id=?`,
			p.TsCode, p.UserID).Scan(&localCost); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("read local cost %s: %w", p.TsCode, err)
		}
		if costBasisDropped(localCost, p.CostPrice) {
			d.costGuardDrops.Add(1)
			opslog.OncePer("reconcile-cost-basis:"+p.UserID+"|"+p.TsCode, 10*time.Minute, func() {
				log.Printf("[store] §N-6 对账成本守卫生效(本地含费优先，裁决11) %s 用户=%s：券商快照 cost_price=%.4f 已丢弃，保留本地 %.4f（amount 同步按本地成本×快照数量推导）",
					p.TsCode, p.UserID, p.CostPrice, localCost)
			})
		}
		_, err := tx.Exec(`INSERT INTO real_positions
			-- §DYN-T：anchor_source 出现在 INSERT 列（建行时知道就带上），
			-- 但**整条缺席下面的 SET 列表**——与 anchor_price 同一条「快照永不覆盖锚点」纪律：
			-- 对账通道不认识来源，让它写就等于给成本档持仓伪造一个可证来源。
			-- English: provenance is stamped when a row is created and never rewritten by a snapshot.
			(ts_code, name, qty, cost_price, amount, highest_price, strategy, signal_id, updated_at, user_id, can_use_qty, anchor_price, anchor_source)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(ts_code, user_id) DO UPDATE SET
				-- §M4（2026-09-22 PM 批）与 UpsertRealPositions 同口径：空名快照不抹空已有名称。
				name=COALESCE(NULLIF(excluded.name,''), real_positions.name),
				-- qty 有意保持裸写：份额数量只有券商柜台知道（本地卖出成交虽会同步扣减，但
				-- 断连期间的成交只有快照能纠正），加"只增"守卫会把已卖出的量永久留在账上→超卖。
				qty=excluded.qty,
				-- §N-6 裁决 11=本地含费优先：cost_price/amount 是**含费**成本基准（成交回报路径
				-- ApplyRealFill 按 (旧含费账+成交额+佣金)/新量 落同一列），券商快照给的是**不含费**
				-- open_price（缺失时更是直接 or 0，与 0 同归 0）→ 旧实现裸写 excluded.* 等于每 5 分钟
				-- 对账把含费成本洗成不含费、甚至归零，且已落库、重启救不回。现只在本地为 0/缺失时
				-- 用快照兜底，已有非零含费值一律保留（与下方 highest_price 的 CASE 同款保护）。
				-- ⚠ 副作用（裁决已知并接受）：券商侧对"非零但错"的成本不再有纠正通道，人工纠偏须走
				-- 成交回报或直接改库。
				-- English: §N-6 ruling 11 — the fee-inclusive local cost basis wins; the snapshot only
				-- back-fills when the local value is 0/missing.
				cost_price=CASE WHEN real_positions.cost_price > 0
					THEN real_positions.cost_price ELSE excluded.cost_price END,
				-- amount 与 cost_price **同源推导**（=上面选定的每股成本 × 本行最终数量），
				-- 绝不允许"新快照量 × 旧成本"与"旧 amount"两套口径并存 → qty×cost≠amount 的错配
				-- 会让 ApplyRealFill 的加仓加权（以 p.Amount 为含费累计账）从错误基数起算。
				amount=(CASE WHEN real_positions.cost_price > 0
					THEN real_positions.cost_price ELSE excluded.cost_price END) * excluded.qty,
				-- §M5（2026-09-22 修复批）：strategy/signal_id 是本地战法归因链（复盘/审计/补卖
				-- 定位都靠它），券商对账快照恒不带这两字段——旧实现 excluded.* 直插等于每次对账
				-- 把归因洗成空串。仅当来源非空才覆盖（COALESCE(NULLIF(新,''),旧)），
				-- 与同语句 highest_price 的 CASE 保护同口径。
				strategy=COALESCE(NULLIF(excluded.strategy,''), real_positions.strategy),
				signal_id=COALESCE(NULLIF(excluded.signal_id,''), real_positions.signal_id),
				updated_at=excluded.updated_at, user_id=excluded.user_id,
				-- §A1（20260925EVE-W2 批）柜台 T+1 可卖量落库（生产对账主路径）：
				-- 携带即覆盖——can_use_qty 只有柜台知道，本地无权改写（成交回报路径刻意不动该列，
				-- 理由见 RealPosition.CanUseQty 注释：不模拟柜台口径正是本缺陷的成因）；
				-- 未携带（excluded 为 NULL，如旧桥通道 qmt_bridge.py 的 7 键行）保留最近一次
				-- 已知值而非清成未知——COALESCE(新,旧)。改前行为：该列不存在，柜台值整体丢失。
				can_use_qty=COALESCE(excluded.can_use_qty, real_positions.can_use_qty),
				-- §M5 只增锚 → §N-7 起本地锚点会由 RaiseRealPositionHigh 持续抬高：这里
				-- max(本地, 快照) 的只增语义保证快照 open_price（券商口径=开仓价）绝不会把
				-- 已回写的期间最高价拉回，两条写路径（对账 upsert / 锚点 UPDATE）因此互不覆盖。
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
			return 0, fmt.Errorf("reconcile real position %s: %w", p.TsCode, err)
		}
		// §COST-BASIS（2026-12-04）：对账只把 qty 当柜台真值，**成本一律以 fills 重放为准**。
		// 这条修的是"漏成交静默重算"：桥断/漏回报时旧实现只看到 qty 变大，却按旧成本 × 新数量
		// 重写 amount —— 新买入的价格根本没进成本，盈亏与三条止损线全按它算，一个错都不报。
		// 重放不出来（该票没有成交链，例如对账建行/历史被清）⇒ 保留快照成本（不含费）并由漂移巡检报出。
		if CostReplayEnabled(p.UserID) {
			cost, heldQty, ok, rerr := recomputeCostBasis(tx, p.UserID, p.TsCode)
			if rerr != nil {
				return 0, fmt.Errorf("reconcile replay cost %s: %w", p.TsCode, rerr)
			}
			if ok && heldQty > 0 {
				if curQty, curCost, qerr := positionCostTx(tx, p.TsCode, p.UserID); qerr == nil {
					switch {
					// §COST-BASIS fills-replay self-consistent write: cost only from fills,
					// guarded by curQty == heldQty (never a fee-exclusive snapshot overwrite).
					case curQty == heldQty && math.Abs(curCost-cost) >= 1e-9:
						if _, uerr := tx.Exec(`UPDATE real_positions SET cost_price=?, amount=?
					WHERE ts_code=? AND (user_id='' OR user_id=?)`,
							cost, cost*float64(heldQty), p.TsCode, p.UserID); uerr != nil {
							return 0, fmt.Errorf("reconcile write cost %s: %w", p.TsCode, uerr)
						}
					case curQty != heldQty:
						// 柜台股数与成交链股数不等 ⇒ 有成交没进账（漏回报）。**不许**按重放值
						// 重算 amount（那会把缺证据伪装成"算出来了"），保留现值并留读数。
						log.Printf("[store] §COST-BASIS 对账股数与成交链不一致（%s 用户=%s 柜台=%d 重放=%d），成本保持现值",
							p.TsCode, p.UserID, curQty, heldQty)
						costBasisUnexplained(p.TsCode, p.UserID, "reconcile_qty_mismatch")
					}
				}
			} else if !ok {
				// §304⑥：重放不出（缺首笔/历史被清）也是"解释不了"的一种形态，同样不许静默。
				// §5.3⑤ 读数：成本此时只有两个来源——新行取券商快照（不含费），存量行保持原值。
				// 用"当前成本 == 快照成本且数量相同"区分，日志里点名 cost_src，
				// 免得把"按快照建行"读成"重放算出来的"（两者费用口径不同）。
				src := "kept"
				if curQty, curCost, qerr := positionCostTx(tx, p.TsCode, p.UserID); qerr == nil &&
					curQty == p.Qty && math.Abs(curCost-p.CostPrice) < 1e-9 {
					src = "snapshot"
				}
				log.Printf("[store] §COST-BASIS 该票无成交链（%s 用户=%s），成本保持原值 cost_src=%s（snapshot 为不含费口径）",
					p.TsCode, p.UserID, src)
				costBasisUnexplained(p.TsCode, p.UserID, "reconcile_replay_unexplained")
			}
		}
	}
	// 清除本账号范围内已不在网关快照中的行。
	if len(pos) == 0 {
		if _, err := tx.Exec(`DELETE FROM real_positions WHERE user_id = ?`, userID); err != nil {
			return 0, err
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
		// §修复 P2#17：非空快照分支必须连同清理不在快照中的遗留全局行（user_id=''）。
		// 旧实现只删 `user_id=?` 的作用域行，遗留全局行既未被本账号声明（claim 只对快照内的
		// ts_code 执行），又不在快照中 → 成为永驻残留：对全账号可见、Reconcile 计数虚高、
		// 前向对账后还会把这些无主行误当成真实持仓展示。真正的多租户 scoped 行不会被误删；
		// 可靠的遗留行走 claim 路径已在本事务前转成 scoped，这里删掉的只能是"无任何账号认领"
		// 的过期行。English: P2#17 — the non-empty branch must also purge legacy global rows (user_id='')
		// absent from the snapshot. The old code deleted only this account's scoped rows, so a legacy row
		// that was neither claimed by this snapshot (claim runs only for codes present in pos) nor present
		// in it lingered forever: visible to every account, inflating the reconciliation count, and
		// re-surfacing as phantom positions after a full reconcile. Real multi-tenant scoped rows are
		// untouched; a genuine legacy row gets converted to scoped earlier in this transaction via the
		// claim UPDATE, so what this deletes is only ownerless stale rows.
		// §OWNER-SCOPE-20261112：柜台回报走严格模式，删除范围只含本账号自己的行；
		// 默认模式保留 P2#17 的 `OR user_id=''` 遗留全局行清理，供非柜台调用方使用。
		delSQL := `DELETE FROM real_positions WHERE (user_id = ? OR user_id = '') AND ts_code NOT IN (` + placeholders + `)`
		delArgs := append([]any{userID}, codes...)
		if isStrict {
			delSQL = `DELETE FROM real_positions WHERE user_id = ? AND ts_code NOT IN (` + placeholders + `)`
		}
		if _, err := tx.Exec(delSQL, delArgs...); err != nil {
			return 0, err
		}
	}
	var n int
	countSQL := `SELECT COUNT(*) FROM real_positions WHERE user_id = '' OR user_id = ?`
	if isStrict {
		countSQL = `SELECT COUNT(*) FROM real_positions WHERE user_id = ?`
	}
	if err := tx.QueryRow(countSQL, userID).Scan(&n); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// RealPositions 返回全部实盘持仓（含成本/最高价），供决策层读取。
// §A1（20260925EVE-W2）：补读 can_use_qty（NULL→CanUseQty=nil=未知），四个持仓读取口同步。
// §ANCHOR-FIRST（2026-10-24 裁决二）：同步补读 anchor_price（NULL→0=锚点未知），四口一致。
// （RealPositions returns every live position for the decision layer.）
func (d *DB) RealPositions() ([]RealPosition, error) {
	if err := d.ensureCanUseQtyColumn(); err != nil {
		return nil, err
	}
	if err := d.ensureAnchorPriceColumn(); err != nil {
		return nil, err
	}
	rows, err := d.db.Query(`SELECT ts_code, name, qty, cost_price, amount, highest_price,
		strategy, signal_id, updated_at, COALESCE(user_id,''), can_use_qty, COALESCE(anchor_price,0), COALESCE(anchor_source,'') FROM real_positions ORDER BY ts_code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RealPosition
	for rows.Next() {
		var p RealPosition
		if err := rows.Scan(&p.TsCode, &p.Name, &p.Qty, &p.CostPrice, &p.Amount,
			&p.HighestPrice, &p.Strategy, &p.SignalID, &p.UpdatedAt, &p.UserID, &p.CanUseQty, &p.AnchorPrice, &p.AnchorSource); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// RealPositionsForUser §GAP1.10 按账号过滤实盘持仓：返回 user_id 匹配或遗留全局行（user_id=<空串>）。
// §A1（20260925EVE-W2）：补读 can_use_qty（NULL=nil=未知）。
// §ANCHOR-FIRST（2026-10-24 裁决二）：补读 anchor_price（NULL=0=未知）——本口是卖出裁决
// live 持仓的来源，锚点只有从这里读出来才可能进入影子对照。
// English: §GAP1.10 — positions owned by the account plus legacy global (empty user_id) rows.
func (d *DB) RealPositionsForUser(userID string) ([]RealPosition, error) {
	if err := d.ensureCanUseQtyColumn(); err != nil {
		return nil, err
	}
	if err := d.ensureAnchorPriceColumn(); err != nil {
		return nil, err
	}
	if err := d.ensureAssetClassColumn(); err != nil {
		return nil, err
	}
	rows, err := d.db.Query(`SELECT ts_code, name, qty, cost_price, amount, highest_price,
		strategy, signal_id, updated_at, COALESCE(user_id,''), COALESCE(buy_date,''), can_use_qty, COALESCE(anchor_price,0), COALESCE(anchor_source,''),
		COALESCE(NULLIF(asset_class,''), 'a_share') FROM real_positions
		WHERE user_id = '' OR user_id = ? ORDER BY ts_code`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RealPosition
	for rows.Next() {
		var p RealPosition
		if err := rows.Scan(&p.TsCode, &p.Name, &p.Qty, &p.CostPrice, &p.Amount,
			&p.HighestPrice, &p.Strategy, &p.SignalID, &p.UpdatedAt, &p.UserID, &p.BuyDate,
			&p.CanUseQty, &p.AnchorPrice, &p.AnchorSource, &p.AssetClass); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// RealPositionByCode 返回单只实盘持仓（不存在返回 sql.ErrNoRows）。
// ⚠️ 多账号部署下应使用 RealPositionByCodeForUser；本函数保留以兼容遗留单租户调用。
// §A1（20260925EVE-W2）：补读 can_use_qty（NULL=nil=未知）。
// （RealPositionByCode returns one live position, sql.ErrNoRows when absent.）
func (d *DB) RealPositionByCode(code string) (RealPosition, error) {
	var p RealPosition
	if err := d.ensureCanUseQtyColumn(); err != nil {
		return p, err
	}
	if err := d.ensureAnchorPriceColumn(); err != nil {
		return p, err
	}
	err := d.db.QueryRow(`SELECT ts_code, name, qty, cost_price, amount, highest_price,
		strategy, signal_id, updated_at, COALESCE(user_id,''), can_use_qty, COALESCE(anchor_price,0), COALESCE(anchor_source,'') FROM real_positions WHERE ts_code=?`, code).
		Scan(&p.TsCode, &p.Name, &p.Qty, &p.CostPrice, &p.Amount,
			&p.HighestPrice, &p.Strategy, &p.SignalID, &p.UpdatedAt, &p.UserID, &p.CanUseQty, &p.AnchorPrice, &p.AnchorSource)
	return p, err
}

// RealPositionByCodeForUser §P0-3 按账号返回单只实盘持仓；遗留全局行（user_id=<空串>）对查询账号可见。
// §A1（20260925EVE-W2）：补读 can_use_qty——本函数是风控闸 checkT1Sellable 的持仓取数口，
// 柜台 T+1 可卖量自本批起进入卖出判定（改前：CanUseQty 恒 nil，判定全靠本地推算）。
// English: user-scoped single position lookup; legacy global rows are visible to any caller.
func (d *DB) RealPositionByCodeForUser(userID, code string) (RealPosition, error) {
	var p RealPosition
	if err := d.ensureCanUseQtyColumn(); err != nil {
		return p, err
	}
	if err := d.ensureAnchorPriceColumn(); err != nil {
		return p, err
	}
	if err := d.ensureAssetClassColumn(); err != nil {
		return p, err
	}
	err := d.db.QueryRow(`SELECT ts_code, name, qty, cost_price, amount, highest_price,
		strategy, signal_id, updated_at, COALESCE(user_id,''), can_use_qty, COALESCE(anchor_price,0), COALESCE(anchor_source,''),
		COALESCE(NULLIF(asset_class,''), 'a_share') FROM real_positions
		WHERE ts_code=? AND (user_id = '' OR user_id = ?)`, code, userID).
		Scan(&p.TsCode, &p.Name, &p.Qty, &p.CostPrice, &p.Amount,
			&p.HighestPrice, &p.Strategy, &p.SignalID, &p.UpdatedAt, &p.UserID, &p.CanUseQty, &p.AnchorPrice, &p.AnchorSource, &p.AssetClass)
	return p, err
}

// ApplyRealFill 成交回报应用到持仓：
//   - 买入：首次建仓（成本=成交价）或加仓（合并加权平均成本），并更新最高价；
//   - 卖出：减仓 qty；全部卖出后 qty<=0（下次全量对账/查询时清除）。
//
// 成交回报同时写 fills 表。English: applies a gateway fill to the book: buys open/add with weighted
// average cost, sells reduce qty (cleared when qty<=0); the fill row is also persisted.
func (d *DB) ApplyRealFill(f RealFill) error {
	// §ANCHOR-FIRST：本函数是 anchor_price 的**唯一**生产写入点（只在买入首成交建行时落值），
	// 因此惰性补列必须在这里确保——否则老库上的建行 INSERT 会直接报「no such column」。
	if err := d.ensureAnchorPriceColumn(); err != nil {
		return err
	}
	if err := d.ensureAnchorSourceColumn(); err != nil {
		return err
	}
	// §ANCHOR-T1（owner 2026-11-19）：首买锚点簿惰性建表。清仓会删掉 real_positions 的那一行，
	// 锚点必须留在本簿里才能"当天再买回来不漂移"——详见 anchor_book.go 的文件头。
	if err := d.ensureAnchorBook(); err != nil {
		return err
	}
	// §TRADE-LEDGER（2026-11-13）：台账表惰性建表——与 fills 同事务写，失败整体回滚
	// （绝无「有台账无成交」半态，T12）。
	if err := d.ensureTradeResults(); err != nil {
		return err
	}
	// §HUANGTAI P6（2026-12-07）：卖出腿表也必须在这里惰性建好——卖出成交会在
	// matchSellTradeResultsTx 里写腿，而 ApplyRealFill 是唯一的事务入口；漏了这行
	// 老库第一次卖出就会 `no such table: trade_result_legs`（单测已复现）。
	if err := d.ensureTradeResultLegs(); err != nil {
		return err
	}
	// §TRADE-LEDGER 卖出盈亏上下文：在持仓更新**前**捕获加权成本基准与钳制量，
	// 与 handleQMTTrades 重放同式（超卖钳到重放量、超出卖出的无基准余量不摊分）。
	var sellCost float64
	var sellClamped int
	var sellApplicable bool
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// §P0-1 多租户：成交前先声明遗留全局行，防止后续 INSERT 产生重复。
	if f.UserID != "" {
		if _, err := tx.Exec(`UPDATE real_positions SET user_id=? WHERE ts_code=? AND user_id=''`, f.UserID, f.Code); err != nil {
			return fmt.Errorf("claim legacy position before fill %s: %w", f.Code, err)
		}
	}

	var p RealPosition
	err = tx.QueryRow(`SELECT ts_code, name, qty, cost_price, amount, highest_price,
		strategy, signal_id, user_id, COALESCE(anchor_price,0), COALESCE(anchor_source,'')
		FROM real_positions WHERE ts_code=? AND (user_id='' OR user_id=?)`, f.Code, f.UserID).
		Scan(&p.TsCode, &p.Name, &p.Qty, &p.CostPrice, &p.Amount, &p.HighestPrice, &p.Strategy, &p.SignalID,
			&p.UserID, &p.AnchorPrice, &p.AnchorSource)
	switch {
	case err == sql.ErrNoRows:
		// 首次成交：建仓（卖出空仓视为 no-op，仅记录 fills，不建行）。
		// §LEDGER-SELF-BASIS（2026-12-01）：但"空仓"可能只是快照先于成交到达——
		// report_uplink 固定 positions→…→fills，清仓快照先落、real_positions 行已删，
		// 随后这笔卖出回报就没有成本基准，台账永久停在 open/matched_qty=0。
		// 台账的 open/partial 买入行本身就是可证基准：回推含费加权成本后复用既有
		// sellCost/sellClamped/sellApplicable 三个席位，FIFO 摊分路径一个字不改。
		// 没有台账行仍是真孤儿卖单，保持 sellApplicable=false（只记钱不摊盈亏）。
		if f.Side != "买入" {
			if basis, openRemaining, ok := tradeLedgerBasisTx(tx, f.UserID, f.Code); ok && openRemaining > 0 {
				sellApplicable = true
				sellCost = basis
				sellClamped = f.Qty
				if sellClamped > openRemaining {
					sellClamped = openRemaining // 与 min(f.Qty, p.Qty) 同一语义
				}
			}
		}
		// §实盘账户隔离：INSERT 必须写入 user_id，将该持仓归属到来源成交的账号，
		// 否则该持仓会落入 user_id='' 的遗留全局行，对所有账号可见，造成跨账号持仓泄漏。
		err = nil
		if f.Side == "买入" {
			// §修复 R8（2026-08-29）：建仓时回填成交携带的 name（此前硬编码空串，
			// 导致实盘持仓页个股名称为空）。
			// §WS-A T+1：建仓记录买入交易日 buy_date（北京时，T+1 可卖量判定用）。
			buyDate := buyDateOf(f.TradedAt)
			// §F1（2026-09-22 修复批）：佣金摊入持仓成本（每股 =(成交额+fee)/量），
			// 与 paper 口径 `p.Cost += cost + fee`（paper.go:1480）对齐——旧实现成本只含
			// 成交均价，费用腿被凭空抹掉，实盘账面系统性偏乐观、settlement_diff.fee_diff
			// 永不收敛。印花税为卖出环节税费，不摊买入成本。
			buyCostPerShare := f.Price
			amountWithFee := f.Price * float64(f.Qty)
			if f.Qty > 0 {
				amountWithFee = f.Price*float64(f.Qty) + f.Fee
				// §COST-BASIS §5.5⑧：加权算术只许住在 WeightedCost 一处。这里是"建行"的
				// 增量路径（重放关/重放失败时才走到），仍然调同一个纯函数，逐值等价。
				if c, ok := WeightedCost(0, 0, f.Price, f.Fee, f.Qty); ok {
					buyCostPerShare = c
				}
			}
			// §ANCHOR-T1（owner 2026-11-19）：清仓当天再买回来，锚点沿用当天第一次建仓的那个价。
			// 行没了不等于锚点没了——锚点簿按 (代码, 账号, 交易日) 记住它，只有跨到下一个交易日
			// 才允许重新冻结（否则止盈/止损的分母会跟着第二次买入漂移）。
			anchorPrice, anchorSource, aerr := resolveOpenAnchorTx(tx, f.Code, f.UserID,
				buyCostPerShare, AnchorSourceFirstBuyOrder, f.TradedAt)
			if aerr != nil {
				return fmt.Errorf("resolve anchor %s: %w", f.Code, aerr)
			}
			// §A1（20260925EVE-W2）：成交回报路径**刻意不写 can_use_qty**——柜台可卖量的唯一权威
			// 源是对账快照（下一轮 reconcile 落值），本地无权模拟柜台 T+1/冻结口径（"全靠本地
			// 成交推算"正是本缺陷成因）。此处建行缺列= NULL=未知，闸自动退回本地推算，不误拦。
			// §ANCHOR-FIRST（裁决二）建仓即冻结的锚点＝这笔首成交的**含费**每股成本
			// （与 cost_price 同源同值；此后 cost_price 会被加仓摊薄，锚点不会）。
			// anchor_source 与 anchor_price 同批落值：这笔首成交就是"来源可证"的那一档，
			// 不写来源等于让实盘 T 腿闸门看不到证据而一律拒绝（保守方向正确，但会把合格票也挡掉）。
			_, err = tx.Exec(`INSERT INTO real_positions
				(ts_code, name, qty, cost_price, amount, highest_price, strategy, signal_id, updated_at, user_id, buy_date, anchor_price, anchor_source)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				f.Code, f.Name, f.Qty, buyCostPerShare, amountWithFee, f.Price, "", f.SignalID,
				cntime.Now().Format("2006-01-02 15:04:05"), f.UserID, buyDate, anchorPrice,
				anchorSource)
		}
	case err == nil:
		now := cntime.Now().Format("2006-01-02 15:04:05")
		// 统一归属到本次成交账号（遗留空行被声明后 p.UserID 已等于 f.UserID）。
		ownerID := f.UserID
		if ownerID == "" {
			ownerID = p.UserID
		}
		if f.Side == "买入" {
			newQty := p.Qty + f.Qty
			var newCost float64
			if newQty > 0 {
				// §F1：加仓加权平均同样把佣金摊入本笔成本（p.Amount 本身已是含费累计账，
				// 首仓/历史加仓都按含费口径滚动），与 paper `p.Cost += cost + fee` 同式。
				// §COST-BASIS §5.5⑧：算式只许住在 WeightedCost 一处——这是**回滚/重放失败**时的
				// 增量路径，仍然调同一个纯函数（逐值等价），不再就地写第二份。
				if c, ok := WeightedCost(p.Amount, p.Qty, f.Price, f.Fee, f.Qty); ok {
					newCost = c
				} else {
					newCost = p.CostPrice // 价格/数量非法：保留原成本，绝不编数
				}
			}
			hi := p.HighestPrice
			if f.Price > hi {
				hi = f.Price
			}
			// §实盘账户隔离：加仓时一并回写 user_id，确保归属字段不被旧行残值覆盖。
			// §修复 R8：加仓时若原持仓 name 为空，用本次成交的 name 回填。
			// §ANCHOR-T1：本笔加仓的含费每股成本（只在"行上还没有锚点"时才会被用到——已有锚点
			// 一律不改写，裁决二）。
			addCostPerShare := f.Price
			if c, ok := WeightedCost(0, 0, f.Price, f.Fee, f.Qty); ok {
				addCostPerShare = c
			}
			_, err = tx.Exec(`UPDATE real_positions SET qty=?, cost_price=?, amount=?,
				highest_price=?, updated_at=?, user_id=?, name=CASE WHEN name='' OR name IS NULL THEN ? ELSE name END
				WHERE ts_code=? AND (user_id='' OR user_id=?)`,
				newQty, newCost, newCost*float64(newQty), hi, now, ownerID, f.Name, f.Code, f.UserID)
			if err == nil {
				// §ANCHOR-T1：买入同时把锚点簿对齐到"这一行现在用的锚点"。
				// 两种情形都要落：
				//   ① 行上还没有锚点（对账快照建的行）→ 先看簿里当天有没有，再按本笔成交冻结；
				//   ② 行上已有锚点（加仓）→ 原样登记进簿，供当天清仓后再买回来时沿用。
				// 加仓**绝不改写**已有锚点（裁决二），这里只是把它抄进簿里。
				// 判"有没有锚点"只看价不看来源：`anchor_price>0 且 anchor_source=''` 是历史
				// 存量行的合法形态（来源不可证但风险线是真的），拿本笔成本去覆盖它正是 owner
				// 报的那个"锚点漂移"。来源留空由读面判"不可证"，价一律不动。
				anchorPrice, anchorSource := p.AnchorPrice, p.AnchorSource
				if anchorPrice <= 0 {
					anchorPrice, anchorSource, err = resolveOpenAnchorTx(tx, f.Code, ownerID,
						addCostPerShare, AnchorSourceFirstBuyOrder, f.TradedAt)
					if err == nil && anchorPrice > 0 {
						if _, err = tx.Exec(`UPDATE real_positions SET anchor_price=?, anchor_source=?
							WHERE ts_code=? AND (user_id='' OR user_id=?)`,
							anchorPrice, anchorSource, f.Code, f.UserID); err != nil {
							return fmt.Errorf("backfill anchor %s: %w", f.Code, err)
						}
					}
				} else if err = freezeAnchorTx(tx, AnchorBookEntry{
					TsCode:       f.Code,
					UserID:       ownerID,
					AnchorPrice:  anchorPrice,
					AnchorSource: anchorSource,
					AnchorDay:    anchorDayOf(f.TradedAt),
				}); err != nil {
					return err
				}
			}
		} else {
			newQty := p.Qty - f.Qty
			if newQty < 0 {
				newQty = 0
			}
			// §TRADE-LEDGER：卖出盈亏基准捕获——钳制量与减仓前加权成本（与重放同式）。
			if c := p.Qty; f.Qty < c {
				sellClamped = f.Qty
			} else {
				sellClamped = p.Qty
			}
			if sellClamped > 0 {
				sellCost = p.CostPrice
				sellApplicable = true
			}
			// §实盘账户隔离：减仓时同样回写 user_id（减仓不改变归属，但保持写路径一致，
			// 防止历史上 user_id 为空的持仓在减仓后仍以全局行形态存在）。
			_, err = tx.Exec(`UPDATE real_positions SET qty=?, amount=?, updated_at=?, user_id=? WHERE ts_code=? AND (user_id='' OR user_id=?)`,
				newQty, float64(newQty)*p.CostPrice, now, ownerID, f.Code, f.UserID)
			// §ANCHOR-T1（owner 2026-11-19「清仓了也要 T+1 才清除」）：清仓这一笔要把锚点
			// **按今天重登记一次**，价与来源原样不动。日键写成交日而不是"冻结日"是这条规则的
			// 全部内容：持仓跨了几天以后再清仓，当天回买沿用的仍是这个仓的首买价（不漂移），
			// 只有到下一个交易日才允许重新冻结。纸面侧 `rememberAnchorLocked` 一直是这个语义
			// （Day 取 now），两本账必须同口径，否则对照表读起来像两个系统。
			if newQty <= 0 && p.AnchorPrice > 0 {
				if err = freezeAnchorTx(tx, AnchorBookEntry{
					TsCode:       f.Code,
					UserID:       ownerID,
					AnchorPrice:  p.AnchorPrice,
					AnchorSource: p.AnchorSource,
					AnchorDay:    anchorDayOf(f.TradedAt),
				}); err != nil {
					return fmt.Errorf("keep anchor on clear %s: %w", f.Code, err)
				}
			}
		}
	}
	if err != nil {
		return fmt.Errorf("apply fill %s %s: %w", f.Code, f.Side, err)
	}
	// §WS-A A3 作用域化清仓：只删"本次成交归属账号（∪遗留全局行）"下的 qty<=0 行，
	// 绝不 `DELETE FROM real_positions WHERE qty<=0` 扫全表（多账号下会误删他人刚清仓的零仓行）。
	if f.UserID == "" {
		if _, err := tx.Exec(`DELETE FROM real_positions WHERE qty <= 0 AND user_id=''`); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(`DELETE FROM real_positions WHERE qty <= 0 AND (user_id='' OR user_id=?)`, f.UserID); err != nil {
			return err
		}
	}
	// §WS-A A2 结构化幂等：先按复合唯一键 (order_id,traded_at,price,qty) 显式判重——
	// 网关 outbox 对同笔回报重试时，命中即视为已入账，整体事务回滚并返回幂等成功，
	// 持仓数量不再被二次累加（此前依赖 SQLite 错误文案匹配，驱动措辞变化即静默失效）。
	// §M4（2026-09-22 PM 批）判重锚优先券商成交编号：复合键把"同委托+同秒+同价+同量"的两笔
	// 真实部成也判成重放——第二笔被静默丢弃（少记成交 → 持仓虚高、卖出侧会拿不存在的量下单）。
	// trade_id 券商保证唯一，非空时以它为准；缺省时退回复合键，行为与旧版兼容。
	// English: §M4 — prefer the broker's unique trade number for replay detection; the composite
	// key could silently discard a second genuine partial fill in the same second. Fall back to
	// the composite key when the gateway reports no trade_id.
	var dup int
	if f.TradeID != "" {
		if err := tx.QueryRow(`SELECT COUNT(*) FROM fills WHERE trade_id=?`, f.TradeID).Scan(&dup); err != nil {
			return err
		}
	} else {
		if err := tx.QueryRow(`SELECT COUNT(*) FROM fills WHERE order_id=? AND traded_at=? AND price=? AND qty=?`,
			f.OrderID, f.TradedAt, f.Price, f.Qty).Scan(&dup); err != nil {
			return err
		}
	}
	if dup > 0 {
		log.Printf("[store] fills 幂等命中(重复回报): order=%s trade_id=%s traded_at=%s qty=%d",
			f.OrderID, f.TradeID, f.TradedAt, f.Qty)
		return tx.Rollback()
	}
	// §C2 成交侧 VWAP：网关成交回报只带成交价，市场 VWAP 从下单时落库的 orders 行继承；
	// 找不到/为 0 就保持未采集，绝不用成交价冒充 VWAP。偏差只在 VWAP>0 时计算。
	// English: §C2 — inherit the market VWAP captured at order time; absent stays unset (never
	// substitute the fill price). Premium is computed only when VWAP > 0.
	if f.MarketVWAP <= 0 {
		var mv float64
		var src, asOf string
		q := `SELECT COALESCE(market_vwap,0), COALESCE(vwap_source,''), COALESCE(vwap_as_of,'')
			FROM orders WHERE order_id=?`
		args := []any{f.OrderID}
		if f.UserID != "" {
			q += ` AND (user_id='' OR user_id=?)`
			args = append(args, f.UserID)
		}
		q += ` LIMIT 1`
		if err := tx.QueryRow(q, args...).Scan(&mv, &src, &asOf); err == nil && mv > 0 {
			f.MarketVWAP, f.VWAPSource, f.VWAPAsOf = mv, src, asOf
		}
	}
	if f.MarketVWAP > 0 {
		f.FillVWAPPremiumPct = (f.Price - f.MarketVWAP) / f.MarketVWAP * 100
	}
	// §SIGNAL-ATTRIBUTION（2026-12-03）：信号价/腿身份优先从**本笔委托行**继承——
	// 载体自闭环成交没有 orders 行，调用方会在进入本函数前用 signal_records / TRoundLive
	// 推导好再传进来；两边都没有就保持 0/空，source 落 missing（绝不拿成交价冒充）。
	if f.SignalPrice <= 0 || f.SignalKind == "" {
		var sp float64
		var label, kind, source string
		q := `SELECT COALESCE(signal_price,0), COALESCE(signal_label,''),
		             COALESCE(signal_kind,''), COALESCE(signal_price_source,'')
		        FROM orders WHERE order_id=?`
		args := []any{f.OrderID}
		if f.UserID != "" {
			q += ` AND (user_id='' OR user_id=?)`
			args = append(args, f.UserID)
		}
		q += ` LIMIT 1`
		if err := tx.QueryRow(q, args...).Scan(&sp, &label, &kind, &source); err == nil {
			if f.SignalPrice <= 0 && sp > 0 {
				f.SignalPrice = sp
			}
			if f.SignalLabel == "" {
				f.SignalLabel = label
			}
			if f.SignalKind == "" {
				f.SignalKind = kind
			}
			if f.SignalPriceSource == "" {
				f.SignalPriceSource = source
			}
		}
	}
	if f.SignalKind == "" {
		// 兜底归因：只从 signal_id 判腿类型（不猜战法名）。仍认不出就 manual。
		f.SignalKind = SignalKindOf(f.SignalID)
	}
	if f.SignalPriceSource == "" {
		f.SignalPriceSource = SignalPriceMissing
	}
	res, err := tx.Exec(`INSERT INTO fills (order_id, code, side, price, qty, amount, traded_at, signal_id, user_id, fee, stamp_tax, serial, trade_id,
		 market_vwap, fill_vwap_premium_pct, vwap_source, vwap_as_of,
		 signal_price, signal_label, signal_kind, signal_price_source, signal_remark)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		f.OrderID, f.Code, f.Side, f.Price, f.Qty, f.Amount, f.TradedAt, f.SignalID, f.UserID, f.Fee, f.StampTax, f.Serial, f.TradeID,
		f.MarketVWAP, f.FillVWAPPremiumPct, f.VWAPSource, f.VWAPAsOf,
		f.SignalPrice, f.SignalLabel, f.SignalKind, f.SignalPriceSource, f.SignalRemark)
	if err != nil {
		return err
	}
	// §COST-BASIS（2026-12-04）：成交落库后立刻按 fills 重放成本，并在**同一事务**里写回。
	//
	// 为什么不再依赖上面的增量 newCost：增量算法的基数是 p.Amount，而 p.Amount 可能被对账
	// 按"旧成本 × 新数量"重算过（漏成交形态）——基数一旦漂，之后每一笔加仓都跟着漂，
	// 且屏上只会显示一个"看起来正常"的成本。重放是自愈的：只要成交链完整，
	// 成本就永远等于 (Σ买入含费 − 卖出按均价扣减) / 现有股数。
	// 重放不出来（缺首笔/历史不完整）⇒ 保留增量值，绝不编数（漂移由 /api/status.cost_drift 报）。
	if CostReplayEnabled(f.UserID) {
		cost, heldQty, ok, rerr := recomputeCostBasis(tx, f.UserID, f.Code)
		if rerr != nil {
			return fmt.Errorf("replay cost basis %s: %w", f.Code, rerr)
		}
		if ok && heldQty > 0 {
			if curQty, curCost, qerr := positionCostTx(tx, f.Code, f.UserID); qerr == nil {
				// 只有"重放股数 == 账上股数"时才覆盖：两者不等说明成交链缺了某笔
				// （桥断/漏回报/历史被清），此时用重放值去写 amount 会让 qty×cost≠amount，
				// 还会把"缺证据"伪装成"算出来了"。不等就保留现值，由 /api/status.cost_drift 报出来。
				switch {
				// §COST-BASIS fills-replay self-consistent write: cost only from fills,
				// guarded by curQty == heldQty (never a fee-exclusive snapshot overwrite).
				case curQty == heldQty && math.Abs(curCost-cost) >= 1e-9:
					if _, uerr := tx.Exec(`UPDATE real_positions SET cost_price=?, amount=?
						WHERE ts_code=? AND (user_id='' OR user_id=?)`,
						cost, cost*float64(heldQty), f.Code, f.UserID); uerr != nil {
						return fmt.Errorf("write replayed cost %s: %w", f.Code, uerr)
					}
				case curQty != heldQty:
					log.Printf("[store] §COST-BASIS 成交链与账上股数不一致（%s 用户=%s 账上=%d 重放=%d），成本保持现值，交给漂移巡检",
						f.Code, f.UserID, curQty, heldQty)
					costBasisUnexplained(f.Code, f.UserID, "fill_qty_mismatch")
				}
			}
		} else if !ok {
			// §304⑥：成交已落库却重放不出成本链，同样打标签留读数，绝不静默。
			costBasisUnexplained(f.Code, f.UserID, "fill_replay_unexplained")
		}
	}
	// §TRADE-LEDGER：成交行落库成功后，同事务写台账——买入插行；卖出 FIFO 匹配摊分。
	// 台账失败与 fills 同回滚（同一事务），绝无半态。
	if fillID, idErr := res.LastInsertId(); idErr == nil {
		nowTs := cntime.Now().Format("2006-01-02 15:04:05")
		if f.Side == "买入" {
			if err := writeTradeResultBuyTx(tx, f, fillID, nowTs); err != nil {
				return err
			}
		} else if sellApplicable {
			// §HUANGTAI P6：把本笔卖出的 fills.id 一并传入，让卖出腿能按 (卖出成交, 买入行)
			// 唯一定位——重启/重放不会重复记账，也不会把两条腿混成一条。
			if err := matchSellTradeResultsTx(tx, f, fillID, sellCost, sellClamped, nowTs); err != nil {
				return err
			}
		}
	} else {
		log.Printf("[store] 台账跳过（fills LastInsertId 不可得）order=%s: %v", f.OrderID, idErr)
	}
	return tx.Commit()
}

// positionCostTx 读事务内某票当前的数量与成本（多账号下优先本账号行，其次遗留全局行）。
// 只给 §COST-BASIS 的"股数一致才覆盖"守卫用：拿不到就跳过覆盖（宁可不写，不许写错）。
func positionCostTx(tx *sql.Tx, tsCode, userID string) (int, float64, error) {
	var qty int
	var cost float64
	err := tx.QueryRow(`SELECT COALESCE(qty,0), COALESCE(cost_price,0) FROM real_positions
		WHERE ts_code=? AND (user_id=? OR user_id='')
		ORDER BY CASE WHEN user_id=? THEN 0 ELSE 1 END LIMIT 1`, tsCode, userID, userID).Scan(&qty, &cost)
	return qty, cost, err
}

// buyDateOf 从成交时间串提取买入交易日（北京时 yyyy-MM-dd）；解析失败回退到 TradedAt 前 10 字符
// （TradedAt 通常为 RFC3339 或 "yyyy-MM-dd HH:mm:ss"，前缀即日期）。空串返回 ""。
// English: extracts the buy trading-day from a fill's traded-at string (Beijing date); falls back to
// the first 10 chars (RFC3339 / SQL datetime prefix). Empty when the input is empty.
func buyDateOf(tradedAt string) string {
	if tradedAt == "" {
		return ""
	}
	if len(tradedAt) >= 10 {
		return tradedAt[:10]
	}
	return tradedAt
}

// TodayBoughtQty §WS-A T+1 可卖量辅助：统计某账号某代码在指定北京交易日的累计买入量
// （含部成，不含撤单——fills 只记真实成交）。供卖出侧做 T+1 前置校验：
// 可卖量 = 持仓量 − 当日买入量（当日买入的份额 T+1 才能卖）。
// §FILL-AMEND（2026-09-23）：改读 fills_effective——这笔闸口径的语义就是"当日买入了多少股"，
// 与三本纪律账同源。真实事故形态：09-22 一笔被误记成买入的 900 股卖出，把这 900 股按 T+1
// 锁死成"当日买入不可卖"，而它本来就是卖出。人工勘误生效后锁必须自动解除。
// English: WS-A T+1 sell-availability helper — sums a code's today-bought qty per user/day,
// so sellable = held − todayBought (same-day buys are T+1 locked). Read through the amendment
// view so a human re-booked sell stops locking shares it never bought.
func (d *DB) TodayBoughtQty(userID, tsCode, day string) int {
	var n int
	if err := d.db.QueryRow(`SELECT COALESCE(SUM(qty),0) FROM fills_effective
		WHERE user_id=? AND code=? AND side='买入' AND substr(traded_at,1,10)=?`,
		userID, tsCode, day).Scan(&n); err != nil {
		return 0
	}
	return n
}

// BuyableQtyForUserSell §WS-A T+1：返回某账号某代码"可立即卖出"的数量（持仓 − 当日买入）。
// 遗留全局行（user_id=<空串>）对该账号可见。English: WS-A T+1 sellable qty = held − todayBought.
func (d *DB) BuyableQtyForUserSell(userID, tsCode, day string) int {
	p, err := d.RealPositionByCodeForUser(userID, tsCode)
	if err != nil {
		return 0
	}
	bought := d.TodayBoughtQty(userID, tsCode, day)
	q := p.Qty - bought
	if q < 0 {
		q = 0
	}
	return q
}

// LocalBuyFrozen §WS-M 本地在途冻结金额：某账号当日"已报/部成"买单中仍未成交部分的金额。
//   - 已报：全额计入（amount = price×qty）；
//   - 部成：按 amount − 已成交额（SumFilledQty 按 signal_id 前缀聚合）计入；
//   - 发送失败/已撤/已成/废单：不计。
//
// 用途：券商口径不可信（过期/缺失）时，用本地账本显式计冻结，防并发信号超买。
// §C1（2026-09-22 修复批）：day 参数（北京日 2006-01-02）此前声明而未使用——历史停在
// 已报/部成 的买单会跨日永久占用当日冻结额，静默锁死买入预算（调用方 gate.go 一直按
// 「撤单即消失」的当日语义使用）。现按 substr(created_at,1,10)=day 过滤（RFC3339 与
// "2006-01-02 15:04:05" 两种存量格式前 10 位均为北京日，一并覆盖）；created_at 为空的
// 行不计入冻结（与旧口径差异仅限异常行）。查询错误改为上抛而非吞成 0——旧 fail-open
// 会让 DB 故障期间的冻结直接归零放水。
// English: §C1 — the day argument is now enforced (Beijing-date prefix match on created_at) so
// cross-day stale 已报/部成 buys no longer freeze the daily budget forever; query errors surface
// to the caller (fail-closed) instead of silently returning 0.
func (d *DB) LocalBuyFrozen(userID, day string) (float64, error) {
	return d.localBuyFrozen(userID, day, "")
}

// LocalBuyFrozenByStrategy §STRATEGY-FIX（2026-10-06 波 1）某账号当日**指定战法**的在途冻结金额：
// 与 LocalBuyFrozen 同一本账、同一状态口径（已报＝全额、部成＝未成交余量、其余不计、
// 按 created_at 前 10 位限当日），只是额外用 signalIDHasStrategySQL 把委托行限定到某个战法键。
//
// 为什么要它：§STRATEGY_ALLOC 子闸 2b 原先只比「该战法今日已成交」，注释写着「LocalBuyFrozen
// 无 strategy 维度，总冻结已由全局闸 2 保护，此处作为叠加守卫足够保守」——那句话是幻觉注释
// （全局闸只保总量，同战法连发时子闸对本战法在途的 0 元穿透毫无感知，可以一路把单个战法
// 的预算穿透到全局闸才停）。现在子闸按 `已成交 + 本战法在途冻结` 判定，穿透闭合。
//
// 不做卖出回款对冲（与全局闸 2 有意不同）：实盘自动卖出的幂等键是
// `sell:<码>:<类别>:<日>`（类别＝止损/止盈/减仓，见 engine.realSellSignalID），**不带战法键**，
// 因此「这个战法今天回血多少」在账本上根本问不出来；硬凑一个近似口径只会把
// 「保守」换成「假精确」。方向上本子闸比全局闸更紧（毛花而非净额），是刻意的。
// English: per-strategy in-flight freeze — same ledger and status semantics as LocalBuyFrozen,
// narrowed to one strategy key via the shared colon-segment predicate. Sell proceeds are
// deliberately NOT netted here (unlike the global budget gate) because sell idempotency keys carry
// a reason class rather than a strategy key, so per-strategy replenishment is unanswerable from the
// ledger; the sub-gate stays intentionally tighter (gross, not net) instead of falsely precise.
func (d *DB) LocalBuyFrozenByStrategy(userID, day, strategyKey string) (float64, error) {
	return d.localBuyFrozen(userID, day, strategyKey)
}

// PendingBuy 在途买单的剩余未成交量（用于集中度额度计算）。
// English: a pending buy's remaining unfilled quantity (for concentration headroom).
type PendingBuy struct {
	Code   string  `json:"code"`
	Price  float64 `json:"price"`
	Remain int     `json:"remain"`
	// CancelRequestedAt §ORDER-STATE-PULL/P1-1（2026-10-30）：撤单请求留痕时刻（空=未发过撤单）。
	// 为什么在途单要带它：卡单事故里操作人只看到「受限项=target」，看不出是谁占着额度；
	// 带上"撤单中 X 分钟未确认"才能在卡片/决策快照里点名到具体代码与时长。
	// English: when the cancel was requested — makes a stuck 「撤单中」 visible by code and age.
	CancelRequestedAt string `json:"cancel_requested_at,omitempty"`
	// CreatedAt §P1-1 委托创建时刻（在途时长兜底：没发过撤单的单只能按它算）。
	CreatedAt string `json:"created_at,omitempty"`
	// IntradayT §DYN-T（批2/批7）：这笔在途买单是日内回转腿。
	// 目标仓位模型的 `CurStrat` **必须**把它剔出去（T 腿不占战略剩余空间），
	// 而行业/单票额度**必须继续计入**（漏算会让 T 腿成为更便宜的资金来源，正是 §8.4.6 明令禁止的旁路）。
	// English: pending buy that belongs to an intraday round-trip; excluded from strategic CurStrat
	// but still counted by the concentration rooms so a T leg can never act as cheaper capital.
	IntradayT bool `json:"intraday_t,omitempty"`
	// §SIGNAL-ATTRIBUTION（2026-12-03）：下单时点的信号价与腿身份（口径同 RealFill 同名四列）。
	SignalPrice       float64 `json:"signal_price,omitempty"`
	SignalLabel       string  `json:"signal_label,omitempty"`
	SignalKind        string  `json:"signal_kind,omitempty"`
	SignalPriceSource string  `json:"signal_price_source,omitempty"`
}

// PendingBuys 返回某账号当日在途买单（已报/部成）的剩余量：已报按全额、部成按未成交余量。
// 集中度额度必须把这些在途单计入当前市值，否则连续信号会穿透 35% 上限。
// English: returns today's pending buy orders with remaining qty (已报 full, 部成 unfilled
// remainder) so consecutive signals cannot pierce the concentration cap.
func (d *DB) PendingBuys(userID, day string) ([]PendingBuy, error) {
	// 调用方通常传 data.TradingDayDate（YYYYMMDD），而 orders.created_at 是 YYYY-MM-DD HH:MM:SS；
	// 不归一化会让 substr(created_at,1,10)=? 永远不命中（在途委托等于从未计入）。
	// English: normalize YYYYMMDD to the dashed form used by orders.created_at, otherwise the
	// substring predicate never matches and pending buys are silently ignored.
	day = strings.TrimSpace(day)
	if len(day) == 8 {
		day = day[:4] + "-" + day[4:6] + "-" + day[6:]
	}
	// §ORDER-QTY（2026-12-16）：成交关联走 fillQtyByOrderSQL（order_id 或 signal_id 双键 +
	// 成交归属过滤），ext: 载体单的 signal_id 与成交腿永远不相等，旧 SumFilledQty 口径 filled 恒 0。
	rows, err := d.db.Query(`SELECT o.code, o.signal_id, o.price, o.qty, COALESCE(o.intraday_t,0), COALESCE(o.cancel_requested_at,''), COALESCE(o.created_at,''), `+
		fillQtyByOrderSQL("o")+` FROM orders o
		WHERE o.user_id=? AND o.side='买入'
		  AND o.status IN ('已报','部成','撤单中','已报待撤','部成待撤')
		AND substr(o.created_at,1,10)=?`, userID, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingBuy
	for rows.Next() {
		var code, sid, cancelAt, createdAt string
		var price float64
		var qty, it, filled int
		if err := rows.Scan(&code, &sid, &price, &qty, &it, &cancelAt, &createdAt, &filled); err != nil {
			continue
		}
		remain := qty - filled
		if remain <= 0 || price <= 0 {
			continue
		}
		out = append(out, PendingBuy{Code: code, Price: price, Remain: remain, IntradayT: it != 0,
			CancelRequestedAt: cancelAt, CreatedAt: createdAt})
	}
	return out, rows.Err()
}

// CountStuckCancelBuys 当日仍停在「撤单中」的买单数量与最久滞留时长（§P1-1 收盘终局核对/观测用）。
// 只读；duration 以撤单请求时刻起算，缺失（回报路径进来的撤单中）按委托创建时刻起算。
func (d *DB) CountStuckCancelBuys(userID, day string) (int, time.Duration, error) {
	var n int
	var oldest string
	err := d.db.QueryRow(`SELECT COUNT(1), COALESCE(MIN(CASE WHEN COALESCE(cancel_requested_at,'')<>''
			THEN cancel_requested_at ELSE created_at END), '')
		FROM orders
		WHERE user_id=? AND side='买入' AND status IN ('撤单中','已报待撤','部成待撤')
		  AND substr(created_at,1,10)=?`, userID, day).Scan(&n, &oldest)
	if err != nil {
		return 0, 0, err
	}
	if n == 0 || oldest == "" {
		return n, 0, nil
	}
	for _, layout := range []string{"2006-01-02 15:04:05", time.RFC3339} {
		if t, perr := time.ParseInLocation(layout, oldest, cntime.Loc); perr == nil {
			if age := time.Since(t); age > 0 {
				return n, age, nil
			}
			return n, 0, nil
		}
	}
	return n, 0, nil
}

// localBuyFrozen 冻结账的唯一实现（strategyKey 为空＝不限战法）。
// 两把公开口径共用一份 SQL 与一段行处理，避免「改了全局那本账、战法那本账忘了改」。
// English: the single implementation behind both public entry points; an empty strategy key means
// "all strategies" (the global ledger).
func (d *DB) localBuyFrozen(userID, day, strategyKey string) (float64, error) {
	// §CANCEL-STATE：撤单中/旧待撤 仍占用资金——撤单未确认前交易所可能成交，
	// 把它从冻结账里剔掉会低估敞口（与「请求≠已撤」同一纪律）。
	// §ORDER-QTY（2026-12-16）：在途买单冻结额 = (委托量 − 该委托关联成交)，关联口径统一
	// 走 fillQtyByOrderSQL（order_id 或 signal_id 任一匹配 + 成交归属过滤）。
	// 注：LocalBuyFrozenByStrategy 只统计 signal_id 带该战法键的委托；ext: 载体单不进战法子闸，
	// 只进全局 LocalBuyFrozen，这是既有结构，本批不扩。
	q := `SELECT o.signal_id, o.status, o.price, o.qty, ` + fillQtyByOrderSQL("o") + ` FROM orders o
		WHERE o.user_id=? AND o.side='买入'
		  AND o.status IN ('已报','部成','撤单中','已报待撤','部成待撤')
		AND substr(o.created_at,1,10)=?`
	args := []interface{}{userID, day}
	if strategyKey != "" {
		q += ` AND ` + signalIDHasStrategySQL("o.signal_id")
		args = append(args, strategyKey)
	}
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	frozen := 0.0
	for rows.Next() {
		var sid, status string
		var price float64
		var qty, filled int
		if err := rows.Scan(&sid, &status, &price, &qty, &filled); err != nil {
			continue
		}
		remain := qty - filled
		if remain < 0 {
			remain = 0
		}
		frozen += price * float64(remain)
	}
	// 游标迭代错误同样上抛（旧实现静默丢弃半截结果当全额有效）。
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return frozen, nil
}

// SweepStaleBuyOrders §C1b（2026-09-22 修复批）跨日陈旧买单无条件降级：
// created_at 早于 beforeDay（北京日，不含）且仍停在 已报/部成 的买单一律置为 废单终态留痕。
// A 股委托当日收盘即失效，跨日挂单永不可能是活单；旧行为下这些行的解冻完全依赖
// SweepOrders 的网关撤单路（!Enabled/Tripped/cancel_stale_sec=-1 时整体跳过），
// 网关崩溃/断连留下的 已报 行会长期以僵尸单形态滞留委托簿。本方法是纯本地账操作，
// 不触网关、不受熔断管辖，作为 C1 日期过滤之外的终态兜底。
// English: §C1b — unconditional local demotion of cross-day 已报/部成 buys to terminal 废单;
// A-share orders die at close, and this path must not depend on gateway reachability.
func (d *DB) SweepStaleBuyOrders(userID, beforeDay string) (int64, error) {
	if beforeDay == "" {
		return 0, nil
	}
	res, err := d.db.Exec(`UPDATE orders SET status='废单'
		WHERE user_id=? AND side='买入'
		  AND status IN ('已报','部成','撤单中','已报待撤','部成待撤')
		AND substr(created_at,1,10) <> '' AND substr(created_at,1,10) < ?`,
		userID, beforeDay)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// realOrderInsertColumns 委托行 INSERT 的列清单单一事实源（§ORDER-ATTR 2026-12-15）。
//
// 为什么抽成常量：UpsertRealOrder（下单回填，19 列）与 ApplyOrderReportTx（回报补插，
// 旧实现只有 15 列、缺 signal_* 四列）长期不对称，导致"盒侧回报补插的委托行查不到
// 信号价/战法归因"。两处引用同一份列清单 + 同一份参数构造，从结构上消掉再次漂移的根因。
// 顺序：基础 9 列 + VWAP/超时 6 列 + signal_* 4 列 = 19 列。
const realOrderInsertColumns = `order_id, signal_id, code, side, status, price, qty, created_at, user_id,
	market_vwap, vwap_source, vwap_as_of, signal_vwap_premium_pct, timeout_sec, intraday_t,
	signal_price, signal_label, signal_kind, signal_price_source`

// realOrderInsertPlaceholders 与 realOrderInsertColumns 一一对应的 19 个占位符。
const realOrderInsertPlaceholders = `?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?`

// realOrderInsertArgs 把 RealOrder 摊成与 realOrderInsertColumns 同序的 19 个参数。
// 两条插入路径共用它，保证列与值永远对齐（改列只改一处）。
func realOrderInsertArgs(o RealOrder) []interface{} {
	return []interface{}{
		o.OrderID, o.SignalID, o.Code, o.Side, o.Status, o.Price, o.Qty, o.CreatedAt, o.UserID,
		o.MarketVWAP, o.VWAPSource, o.VWAPAsOf, o.SignalVWAPPremiumPct, o.TimeoutSec, b2i(o.IntradayT),
		o.SignalPrice, o.SignalLabel, o.SignalKind, o.SignalPriceSource,
	}
}

// UpsertRealOrder 写入/更新委托单；signal_id 冲突时返回已存在（幂等，不重复下单）。
// 返回 (是否已存在, 错误)。English: upserts an order; a signal_id conflict means the order already
// exists (idempotent — never double-sends). Returns (alreadyExisted, err).
func (d *DB) UpsertRealOrder(o RealOrder) (bool, error) {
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
		  AND o.status IN ('已报','部成','撤单中','已报待撤','部成待撤')`,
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
func (d *DB) OrderSignalAttribution(orderID, userID string) (price float64, label, kind, source string) {
	if strings.TrimSpace(orderID) == "" {
		return 0, "", "", ""
	}
	q := `SELECT COALESCE(signal_price,0), COALESCE(signal_label,''),
	             COALESCE(signal_kind,''), COALESCE(signal_price_source,'')
	        FROM orders WHERE order_id=?`
	args := []any{orderID}
	if userID != "" {
		q += ` AND (user_id='' OR user_id=?)`
		args = append(args, userID)
	}
	q += ` LIMIT 1`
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
	if cur == "pending" || cur == "待核对" {
		return true // 占位/待核对是瞬态，任何回报都该推进它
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
		WHERE order_id=? AND (user_id='' OR user_id=?) AND status IN ('已报','部成','已报待撤','部成待撤','撤单中')`,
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
