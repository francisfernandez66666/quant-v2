// real_positions_sync.go：自 real_positions.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/opslog"
)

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
