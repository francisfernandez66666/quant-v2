// real_positions_ledger.go：自 real_positions.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package store

import (
	"database/sql"
	"fmt"
	"log"
	"math"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
)

// ApplyRealFill 成交回报应用到持仓：
//   - 买入：首次建仓（成本=成交价）或加仓（合并加权平均成本），并更新最高价；
//   - 卖出：减仓 qty；全部卖出后 qty<=0（下次全量对账/查询时清除）。
//
// 成交回报同时写 fills 表。English: applies a gateway fill to the book: buys open/add with weighted
// average cost, sells reduce qty (cleared when qty<=0); the fill row is also persisted.
func (d *DB) ApplyRealFill(f RealFill) error {
	// §CANONICAL-FILL-REPLAY：先做正量/finite 合法性验证，任何坏输入零写入
	// （不改 fills / real_positions / trade_results / outbox 状态）。
	if err := ValidateRealFillValue(f); err != nil {
		return err
	}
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
	// §495 / §7 #43：券商 trade_id 是否跨账号唯一未证，判重一律限于本账号可见范围
	// （本账号 + 遗留空归属桶），绝不因另一个账号出现同号就把真实成交静默吞掉。
	var dup int
	scopeTail := ""
	if f.UserID != "" {
		scopeTail = " OR user_id=''"
	}
	if f.TradeID != "" {
		if err := tx.QueryRow(`SELECT COUNT(*) FROM fills WHERE trade_id=? AND (user_id=?`+scopeTail+`)`,
			f.TradeID, f.UserID).Scan(&dup); err != nil {
			return err
		}
	} else {
		if err := tx.QueryRow(`SELECT COUNT(*) FROM fills WHERE order_id=? AND traded_at=? AND price=? AND qty=? AND (user_id=?`+scopeTail+`)`,
			f.OrderID, f.TradedAt, f.Price, f.Qty, f.UserID).Scan(&dup); err != nil {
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
		where, args := orderFillLookupWhere(f.OrderID, f.UserID, f.Code, f.TradedAt)
		q := `SELECT COALESCE(market_vwap,0), COALESCE(vwap_source,''), COALESCE(vwap_as_of,'')
			FROM orders WHERE ` + where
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
		where, args := orderFillLookupWhere(f.OrderID, f.UserID, f.Code, f.TradedAt)
		q := `SELECT COALESCE(signal_price,0), COALESCE(signal_label,''),
		             COALESCE(signal_kind,''), COALESCE(signal_price_source,'')
		        FROM orders WHERE ` + where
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

// TodayBoughtQtyChecked §498 / P2-GO-T1-BOUGHT-READ-FAILOPEN：
// 与 TodayBoughtQty 同源算式，但把读失败显式返回给调用方，绝不折成 0 进风险闸。
func (d *DB) TodayBoughtQtyChecked(userID, tsCode, day string) (int, error) {
	var n int
	if err := d.db.QueryRow(`SELECT COALESCE(SUM(qty),0) FROM fills_effective
		WHERE user_id=? AND code=? AND side='买入' AND substr(traded_at,1,10)=?`,
		userID, tsCode, day).Scan(&n); err != nil {
		return 0, fmt.Errorf("today bought qty %s %s: %w", userID, tsCode, err)
	}
	return n, nil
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
		  AND o.status IN ('已报','部成','撤单中','已报待撤','部成待撤','待核对')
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
		  AND o.status IN ('已报','部成','撤单中','已报待撤','部成待撤','待核对')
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
		  AND status IN ('已报','部成','撤单中','已报待撤','部成待撤','待核对')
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
