// trade_result_legs.go — §HUANGTAI P5/P6（2026-12-07）持仓账本的「卖出腿」一等公民。
//
// 为什么要单独一张表：改造前 trade_results 的口径是「一行 = 一笔买入成交」，卖出被 FIFO
// 摊到买入行上、只留下一个 sell_qty/realized_pnl 汇总列。于是**一笔亏损卖出看起来像
// 「买入行少赚了点」**——2026-12-07 皇台酒业（000995）09:35:35 被载体 Stage-0 止盈腿以
// 16.53 卖出 1000 股（真实成本 ≈16.693438，实亏 ≈−0.98%），报表上却找不到这条亏损腿，
// 只有事后手工重放才发现。
//
// 本文件补的是「每笔卖出成交产出一条独立的卖出腿」：主键 (user_id, sell_fill_id, buy_fill_id)，
// 每个 FIFO 分摊写一条（一笔卖出摊到多条买入行就写多条），带成交时点的重放成本 basis_at_sell
// 与已实现盈亏 realized_pnl。买入行的聚合列保留为**汇总**，但不再承担唯一证据。
//
// 纪律（与 §COST-BASIS 同一真源）：
//   - realized_pnl = (卖出价 − basis_at_sell) × 分摊量 − 分摊费用；basis_at_sell 是**卖出时点**
//     的重放加权成本（调用方从 cost_basis.go 的同一纯函数取得），不是卖出后的剩余成本；
//   - 不新增第二份加权公式：本文件只做「按已算好的 share 落一条腿」；
//   - 非实盘账号没有 fills ⇒ 结构上不产生卖出腿（裁决 #4：其盈亏以手工账为准，云端不重算）。
//
// English: one first-class "sell leg" row per FIFO allocation, carrying the replay basis at sell
// time and the realized pnl — the missing evidence behind the Huangtai TP incident.
package store

import (
	"database/sql"
	"fmt"
	"strings"
)

// TradeResultLeg 一条卖出腿：某个卖出成交按 FIFO 分摊到某笔买入行的那一段。
//
// 字段口径：
//   - SellFillID / BuyFillID：主键两半（同一笔卖出可摊到多条买入行 ⇒ 多条腿）；
//   - Qty / Price：本腿分摊的卖出量与卖出价；
//   - BasisAtSell：**成交时点**的重放加权成本（止损/减仓/止盈线的分母同源）；
//   - RealizedPnl：本腿已实现盈亏（已扣分摊费用）；
//   - SignalKind / CloseType：卖出腿类型与闭合类型（供读面与告警直接消费，前端不再反算）。
//
// English: a single FIFO allocation of one sell fill against one buy row.
type TradeResultLeg struct {
	UserID      string  `json:"user_id"`
	SellFillID  int64   `json:"sell_fill_id"`
	BuyFillID   int64   `json:"buy_fill_id"`
	TradeID     string  `json:"trade_id"`
	SignalID    string  `json:"signal_id"`
	Code        string  `json:"code"`
	Name        string  `json:"name"`
	Day         string  `json:"day"`
	TradedAt    string  `json:"traded_at"`
	Qty         int     `json:"qty"`
	Price       float64 `json:"price"`
	BasisAtSell float64 `json:"basis_at_sell"`
	Fee         float64 `json:"fee"`
	RealizedPnl float64 `json:"realized_pnl"`
	SignalKind  string  `json:"signal_kind"`
	CloseType   string  `json:"close_type"`
	// Strategy：本腿对应的**买入行**战法（读面 JOIN 得来，不落库——存副本会在重建时漂移）。
	// English: strategy of the matched buy row (joined at read time, never stored here).
	Strategy string `json:"strategy"`
}

// ensureTradeResultLegs 卖出腿表惰性建表（幂等；纯新增表，不动既有行）。
// 与 ensureTradeResults 同风格：在读写入口调用，不塞进 store 初始化链。
func (d *DB) ensureTradeResultLegs() error {
	_, err := d.db.Exec(`CREATE TABLE IF NOT EXISTS trade_result_legs (
		user_id       TEXT NOT NULL,
		sell_fill_id  INTEGER NOT NULL,
		buy_fill_id   INTEGER NOT NULL,
		trade_id      TEXT NOT NULL DEFAULT '',
		signal_id     TEXT NOT NULL DEFAULT '',
		code          TEXT NOT NULL,
		name          TEXT NOT NULL DEFAULT '',
		day           TEXT NOT NULL DEFAULT '',
		traded_at     TEXT NOT NULL DEFAULT '',
		qty           INTEGER NOT NULL DEFAULT 0,
		price         REAL NOT NULL DEFAULT 0,
		basis_at_sell REAL NOT NULL DEFAULT 0,
		fee           REAL NOT NULL DEFAULT 0,
		realized_pnl  REAL NOT NULL DEFAULT 0,
		signal_kind   TEXT NOT NULL DEFAULT '',
		close_type    TEXT NOT NULL DEFAULT '',
		updated_at    TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (user_id, sell_fill_id, buy_fill_id)
	)`)
	if err != nil {
		return fmt.Errorf("create trade_result_legs: %w", err)
	}
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_trade_legs_code
		ON trade_result_legs(user_id, code)`); err != nil {
		return fmt.Errorf("index trade_result_legs: %w", err)
	}
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_trade_legs_day
		ON trade_result_legs(user_id, day)`); err != nil {
		return fmt.Errorf("index trade_result_legs day: %w", err)
	}
	return nil
}

// closeTypeOf 从卖出腿类型与「本腿匹配后该买入行是否卖完」推导闭合类型。
//
// 优先级：具体腿类（止盈/止盈清仓/止损/减仓）优先——它说明的是「为什么卖」；
// 认不出腿类时才退到「卖完/部分」这种纯数量口径。这样读面既能按原因聚合（P6 告警），
// 又能按闭合进度对账（P5 行状态）。
func closeTypeOf(signalKind string, buyFullyClosed bool) string {
	switch signalKind {
	case SignalKindSellTP:
		return "take_profit"
	case SignalKindSellTPClear:
		return "take_profit_clear"
	case SignalKindSellStop:
		return "stop_loss"
	case SignalKindSellReduce:
		return "trim"
	case SignalKindSellIdleExit:
		return "idle_exit"
	case SignalKindSellHighChurn:
		return "high_churn"
	}
	if buyFullyClosed {
		return "clear"
	}
	return "partial"
}

// writeSellLegTx 在卖出匹配的同事务内落一条卖出腿。
//
// 调用方（matchSellTradeResultsTx）已经算好本腿分摊量 take、分摊盈亏 share 与卖出时点成本
// costPerShare，这里**不再做任何算术判断**，只把事实落库——避免出现第二份加权/盈亏公式。
// feeShare 由调用方按分摊比例给出（费用腿与盈亏腿必须同比例，否则 Σ 腿 ≠ summary）。
func writeSellLegTx(tx *sql.Tx, f RealFill, sellFillID, buyFillID int64, take int,
	costPerShare, share, feeShare float64, signalKind, closeType, now string) error {
	// signalKind 由调用方传入（它已经按 SignalKindOf 解析过一次）；传空才就地兜底解析，
	// 两处都解析同一函数，不会出现第二份枚举。
	kind := strings.TrimSpace(signalKind)
	if kind == "" {
		kind = SignalKindOf(f.SignalID)
	}
	_, err := tx.Exec(`INSERT INTO trade_result_legs
		(user_id, sell_fill_id, buy_fill_id, trade_id, signal_id, code, name, day, traded_at,
		 qty, price, basis_at_sell, fee, realized_pnl, signal_kind, close_type, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id, sell_fill_id, buy_fill_id) DO UPDATE SET
			qty=excluded.qty, price=excluded.price, basis_at_sell=excluded.basis_at_sell,
			fee=excluded.fee, realized_pnl=excluded.realized_pnl,
			signal_kind=excluded.signal_kind, close_type=excluded.close_type,
			updated_at=excluded.updated_at`,
		f.UserID, sellFillID, buyFillID, f.TradeID, f.SignalID, f.Code, f.Name,
		// day 取**卖出成交日**（不是买入日）：卖出腿的读面按"今天卖了多少"聚合，
		// 用买入日会让跨日持有的票永远不出现在当日卖出行里。
		buyDateOf(f.TradedAt), f.TradedAt, take, f.Price, costPerShare, feeShare, share,
		kind, closeType, now)
	if err != nil {
		return fmt.Errorf("insert trade_result_leg sell=%d buy=%d: %w", sellFillID, buyFillID, err)
	}
	return nil
}

// SellLegsForUser 读某账号某交易日的卖出腿（day 为空 = 全部；按成交时间升序）。
//
// 用途：P5 读面把卖出腿扁平化成独立行；P6 的 `today_sell_legs` 汇总与 `TP_BELOW_COST_SELL`
// 告警也读这一份（同一口径，不在两处各写一条 SQL）。
func (d *DB) SellLegsForUser(userID, day string) ([]TradeResultLeg, error) {
	return d.SellLegsFilteredForUser(userID, day, "")
}

// SellLegsFilteredForUser 带战法过滤的卖出腿读面（strategy 为空 = 不过滤）。
//
// 战法归属**只能从买入行取**：卖出信号自己带的是「为什么卖」（tp/sl/rd），战法是建仓时的属性。
// 所以这里 LEFT JOIN trade_results（按 buy_fill_id），而不是在腿上再存一份 strategy 副本
// ——存副本就会在重建台账时与买入行漂移。买入行已被删（孤儿腿）时 strategy 回落到 manual。
func (d *DB) SellLegsFilteredForUser(userID, day, strategy string) ([]TradeResultLeg, error) {
	if err := d.ensureTradeResultLegs(); err != nil {
		return nil, err
	}
	q := `SELECT l.user_id, l.sell_fill_id, l.buy_fill_id, COALESCE(l.trade_id,''), COALESCE(l.signal_id,''),
		l.code, COALESCE(l.name,''), COALESCE(l.day,''), COALESCE(l.traded_at,''), l.qty, l.price,
		l.basis_at_sell, l.fee, l.realized_pnl, COALESCE(l.signal_kind,''), COALESCE(l.close_type,''),
		COALESCE(NULLIF(t.strategy,''),'manual')
		FROM trade_result_legs l
		LEFT JOIN trade_results t ON t.user_id=l.user_id AND t.fill_id=l.buy_fill_id
		WHERE l.user_id=?`
	args := []any{userID}
	if strings.TrimSpace(day) != "" {
		q += ` AND l.day=?`
		args = append(args, strings.TrimSpace(day))
	}
	if strings.TrimSpace(strategy) != "" {
		q += ` AND COALESCE(NULLIF(t.strategy,''),'manual')=?`
		args = append(args, strings.TrimSpace(strategy))
	}
	q += ` ORDER BY l.traded_at, l.sell_fill_id, l.buy_fill_id`
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]TradeResultLeg, 0, 16)
	for rows.Next() {
		var l TradeResultLeg
		if err := rows.Scan(&l.UserID, &l.SellFillID, &l.BuyFillID, &l.TradeID, &l.SignalID,
			&l.Code, &l.Name, &l.Day, &l.TradedAt, &l.Qty, &l.Price, &l.BasisAtSell, &l.Fee,
			&l.RealizedPnl, &l.SignalKind, &l.CloseType, &l.Strategy); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// SellLegsSummary 某账号某交易日的卖出腿汇总（P6 读面 today_sell_legs）。
//
// 口径：笔数 = 腿数（不是卖出成交笔数——一笔卖出摊到多条买入行时有多条腿，读面如实说
// 「分摊腿数」，避免把一笔卖出报成多笔）；卖出量/额按腿累加（同一笔卖出的腿分摊量之和
// 等于该笔卖出的成交量）；已实现盈亏 = Σ 腿 realized_pnl（与 summary.realized_pnl 对账）。
// 没有任何腿时返回零值 + HasLegs=false，前端据此显示「今日无卖出腿」而不是画 0。
type SellLegsSummary struct {
	HasLegs      bool    `json:"has_legs"`
	Legs         int     `json:"legs"`
	SellQty      int     `json:"sell_qty"`
	SellAmount   float64 `json:"sell_amount"`
	SellAvgPrice float64 `json:"sell_avg_price"`
	RealizedPnl  float64 `json:"realized_pnl"`
	Fees         float64 `json:"fees"`
	// TPBelowCostLegs：其中「止盈腿卖出且亏钱」的腿数——皇台事故的形状，日汇总告警读它。
	TPBelowCostLegs int `json:"tp_below_cost_legs"`
}

// SellLegsSummaryFor 汇总某账号某日的卖出腿。
func (d *DB) SellLegsSummaryFor(userID, day string) (SellLegsSummary, error) {
	legs, err := d.SellLegsForUser(userID, day)
	if err != nil {
		return SellLegsSummary{}, err
	}
	var s SellLegsSummary
	for _, l := range legs {
		s.HasLegs = true
		s.Legs++
		s.SellQty += l.Qty
		s.SellAmount += l.Price * float64(l.Qty)
		s.RealizedPnl += l.RealizedPnl
		s.Fees += l.Fee
		if IsTPLeg(l.SignalKind) && l.RealizedPnl < 0 {
			s.TPBelowCostLegs++
		}
	}
	if s.SellQty > 0 {
		s.SellAvgPrice = s.SellAmount / float64(s.SellQty)
	}
	return s, nil
}

// IsTPLeg 判断一条卖出腿是否属于止盈族（止盈 / 止盈清仓）。
// 单点定义：P6 告警、读面汇总、门禁断言都读它，避免两处各写一份枚举。
func IsTPLeg(kind string) bool {
	return kind == SignalKindSellTP || kind == SignalKindSellTPClear
}

// deleteSellLegsForCodeTx 重建台账前清空该 (账号, 代码) 的卖出腿。
// 与 trade_results 的先删后建同事务：只重建一半会留下「买入行没了、腿还在」的孤儿。
func deleteSellLegsForCodeTx(tx *sql.Tx, userID, code string) error {
	_, err := tx.Exec(`DELETE FROM trade_result_legs WHERE user_id=? AND code=?`, userID, code)
	if err != nil {
		return fmt.Errorf("clear trade_result_legs %s/%s: %w", userID, code, err)
	}
	return nil
}
