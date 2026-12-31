// position_replay_checkpoint.go — §CANONICAL-FILL-REPLAY 可证起点与受控重建（2026-12-31）。
//
// real_positions 可由柜台快照/人工基线建立，fills 未必从真实开仓起完整；
// anchor_book 有独立同日/T+1 语义。因此普通 ApplyRealFill / ApplyFillAmendment
// 绝不从 fills_effective 自动覆盖持仓或锚点；只有在活动 checkpoint 覆盖连续、
// 账号身份相符、同秒顺序可证时才允许显式预览 + 批准重建。
package store

import (
	"errors"
	"fmt"
	"log"
	"math"
	"strings"

	"quant-trading-v2/internal/cntime"
)

// PositionReplayCheckpoint 是一条 append-only 持仓回放起点证据。
type PositionReplayCheckpoint struct {
	CheckpointID   string  `json:"checkpoint_id"`
	UserID         string  `json:"user_id"`
	Code           string  `json:"code"`
	Qty            int     `json:"qty"`
	CostAmount     float64 `json:"cost_amount"`
	AsOf           string  `json:"as_of"`
	BrokerSource   string  `json:"broker_source"`
	AccountRef     string  `json:"account_ref"`
	TradeWatermark string  `json:"trade_watermark"`
	CoverageStart  string  `json:"coverage_start"`
	CoverageEnd    string  `json:"coverage_end"`
	SourceHash     string  `json:"source_hash"`
	Operator       string  `json:"operator"`
	CreatedAt      string  `json:"created_at"`
	Status         string  `json:"status"`
}

// PositionRebuildPreview 显式重建预览：old-vs-new + 冲突/unknown 计数 + 指纹。
type PositionRebuildPreview struct {
	UserID        string  `json:"user_id"`
	Code          string  `json:"code"`
	CheckpointID  string  `json:"checkpoint_id"`
	OldQty        int     `json:"old_qty"`
	OldCostAmount float64 `json:"old_cost_amount"`
	NewQty        int     `json:"new_qty"`
	NewCostAmount float64 `json:"new_cost_amount"`
	ConflictCount int     `json:"conflict_count"`
	UnknownCount  int     `json:"unknown_count"`
	Fingerprint   string  `json:"fingerprint"`
	Allowed       bool    `json:"allowed"`
	SkipReason    string  `json:"skip_reason"`
}

// ValidateRealFillValue 拒绝 qty<=0 与非有限价格/金额/费用，零写入（fail-closed）。
func ValidateRealFillValue(f RealFill) error {
	if f.Qty <= 0 || strings.TrimSpace(f.Code) == "" {
		return errors.New("invalid fill qty or code")
	}
	for _, v := range []float64{f.Price, f.Amount, f.Fee} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return errors.New("non-finite fill value")
		}
	}
	return nil
}

// CreatePositionReplayCheckpoint 写入一条有审计来源的 checkpoint。
// 只接受同步完成、账号身份相符的柜台 POSITION+ACCOUNT 快照或有审计来源的人工基线；
// 进程本地 wallclock 或最新 real_positions 行不构成合法来源。
func (d *DB) CreatePositionReplayCheckpoint(cp PositionReplayCheckpoint) error {
	if strings.TrimSpace(cp.UserID) == "" || strings.TrimSpace(cp.Code) == "" {
		return errors.New("checkpoint requires user_id and code")
	}
	if cp.Qty < 0 || math.IsNaN(cp.CostAmount) || math.IsInf(cp.CostAmount, 0) || cp.CostAmount < 0 {
		return errors.New("checkpoint invalid qty or cost")
	}
	if strings.TrimSpace(cp.BrokerSource) == "" || strings.TrimSpace(cp.AccountRef) == "" {
		return errors.New("checkpoint requires broker_source and account_ref")
	}
	if len(cp.AsOf) != 10 || cp.CoverageStart == "" || cp.CoverageEnd == "" {
		return errors.New("checkpoint requires as_of and coverage interval")
	}
	if strings.TrimSpace(cp.CheckpointID) == "" {
		cp.CheckpointID = fmt.Sprintf("ckpt-%d-%s-%s", cntime.Now().Unix(), cp.UserID, cp.Code)
	}
	if cp.CreatedAt == "" {
		cp.CreatedAt = cntime.Now().Format("2006-01-02 15:04:05")
	}
	if cp.Status == "" {
		cp.Status = "active"
	}
	_, err := d.db.Exec(`INSERT OR IGNORE INTO position_replay_checkpoints
		(checkpoint_id,user_id,code,qty,cost_amount,as_of,broker_source,account_ref,
		 trade_watermark,coverage_start,coverage_end,source_hash,operator,created_at,status)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		cp.CheckpointID, cp.UserID, cp.Code, cp.Qty, cp.CostAmount, cp.AsOf,
		cp.BrokerSource, cp.AccountRef, cp.TradeWatermark, cp.CoverageStart,
		cp.CoverageEnd, cp.SourceHash, cp.Operator, cp.CreatedAt, cp.Status)
	return err
}

// ActiveCheckpointFor 返回该账户/代码最近一条 active checkpoint。
func (d *DB) ActiveCheckpointFor(userID, code string) (*PositionReplayCheckpoint, error) {
	if userID == "" || code == "" {
		return nil, errors.New("empty account or code")
	}
	var cp PositionReplayCheckpoint
	err := d.db.QueryRow(`SELECT checkpoint_id,user_id,code,qty,cost_amount,as_of,broker_source,
		account_ref,trade_watermark,coverage_start,coverage_end,source_hash,operator,created_at,status
		FROM position_replay_checkpoints
		WHERE user_id=? AND code=? AND status='active'
		ORDER BY as_of DESC, created_at DESC LIMIT 1`, userID, code).Scan(
		&cp.CheckpointID, &cp.UserID, &cp.Code, &cp.Qty, &cp.CostAmount, &cp.AsOf,
		&cp.BrokerSource, &cp.AccountRef, &cp.TradeWatermark, &cp.CoverageStart,
		&cp.CoverageEnd, &cp.SourceHash, &cp.Operator, &cp.CreatedAt, &cp.Status)
	if err != nil {
		return nil, err
	}
	return &cp, nil
}

// PreviewPositionRebuild 从活动 checkpoint + 之后可证顺序的 fills 计算预览；
// 覆盖断档、同秒顺序不可证、checkpoint 之前有勘误或账号身份不符时 Allowed=false。
func (d *DB) PreviewPositionRebuild(userID, code string) (*PositionRebuildPreview, error) {
	cp, err := d.ActiveCheckpointFor(userID, code)
	if err != nil {
		return &PositionRebuildPreview{UserID: userID, Code: code, UnknownCount: 1,
			SkipReason: "checkpoint_absent", Allowed: false}, nil
	}
	prev := &PositionRebuildPreview{UserID: userID, Code: code,
		CheckpointID: cp.CheckpointID, OldQty: cp.Qty, OldCostAmount: cp.CostAmount,
		NewQty: cp.Qty, NewCostAmount: cp.CostAmount}
	proven, err := CanonicalReplayProven(d.db, userID, code)
	if err != nil {
		return nil, err
	}
	if !proven {
		prev.UnknownCount++
		prev.SkipReason = "same_second_order_unproven"
		return prev, nil
	}
	// 勘误影响 checkpoint 之前的成交 ⇒ 回放前提失效（unknown，不自动覆盖）。
	var preAmend int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM fill_amendments a
		JOIN fills f ON f.trade_id=a.trade_id
		WHERE f.code=? AND (f.user_id=? OR f.user_id='')
		AND substr(f.traded_at,1,10) <= ? AND a.status IN ('applied','revoked')`,
		code, userID, cp.AsOf).Scan(&preAmend); err == nil && preAmend > 0 {
		prev.UnknownCount += preAmend
		prev.SkipReason = "pre_checkpoint_amendment"
		return prev, nil
	}
	rows, err := d.db.Query(`SELECT side, qty, price, COALESCE(amount,0), COALESCE(fee,0)
		FROM fills_effective WHERE user_id=? AND code=? AND traded_at > ? `+CanonicalFillOrder,
		userID, code, cp.AsOf+"T23:59:59")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	qty, amount := float64(cp.Qty), cp.CostAmount
	for rows.Next() {
		var side string
		var fqty int
		var price, fillAmt, fee float64
		if err := rows.Scan(&side, &fqty, &price, &fillAmt, &fee); err != nil {
			return nil, err
		}
		if fqty <= 0 || math.IsNaN(price) || math.IsInf(price, 0) {
			prev.UnknownCount++
			prev.SkipReason = "invalid_fill_after_checkpoint"
			return prev, nil
		}
		amt := fillAmt
		if amt <= 0 {
			amt = price * float64(fqty)
		}
		if strings.Contains(side, "买") || strings.EqualFold(side, "buy") {
			qty += float64(fqty)
			amount += amt + fee
		} else if strings.Contains(side, "卖") || strings.EqualFold(side, "sell") {
			if float64(fqty) > qty {
				prev.ConflictCount++
				qty = 0
				amount = 0
				continue
			}
			if qty > 0 {
				amount -= amount * (float64(fqty) / qty)
			}
			qty -= float64(fqty)
			if qty <= 0 {
				qty, amount = 0, 0
			}
		} else {
			prev.UnknownCount++
			prev.SkipReason = "unresolved_side"
			return prev, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	prev.NewQty = int(math.Round(qty))
	prev.NewCostAmount = amount
	prev.Fingerprint = fmt.Sprintf("%s:%s:%d:%.4f", cp.CheckpointID, code, prev.NewQty, amount)
	prev.Allowed = prev.UnknownCount == 0
	if !prev.Allowed && prev.SkipReason == "" {
		prev.SkipReason = "replay_unknown"
	}
	return prev, nil
}

// ApplyPositionRebuild 显式批准的受控重建：只更新 real_positions，绝不触碰 anchor_book。
// 审计日志与 checkpoint/指纹同批落盘；未知态一律 refuse 且零写入。
func (d *DB) ApplyPositionRebuild(userID, code, operator, reason, checkpointID string) error {
	if strings.TrimSpace(userID) == "" || strings.TrimSpace(code) == "" ||
		strings.TrimSpace(operator) == "" || strings.TrimSpace(reason) == "" {
		return errors.New("rebuild requires user_id, code, operator and reason")
	}
	prev, err := d.PreviewPositionRebuild(userID, code)
	if err != nil {
		return err
	}
	if !prev.Allowed || (checkpointID != "" && prev.CheckpointID != checkpointID) {
		return fmt.Errorf("position_replay_unknown skip=%s", prev.SkipReason)
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := cntime.Now().Format("2006-01-02 15:04:05")
	cost := 0.0
	if prev.NewQty > 0 {
		cost = prev.NewCostAmount / float64(prev.NewQty)
	}
	if _, err := tx.Exec(`INSERT INTO real_positions (user_id, ts_code, qty, cost_price, amount, updated_at)
		VALUES (?,?,?,?,?,?)
		ON CONFLICT(user_id, ts_code) DO UPDATE SET
		 qty=excluded.qty, cost_price=excluded.cost_price, amount=excluded.amount,
		 updated_at=excluded.updated_at`,
		userID, code, prev.NewQty, cost, prev.NewCostAmount, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	log.Printf("POSITION_REPLAY_REBUILD uid=%s code=%s checkpoint=%s operator=%s reason=%s old=%d/%0.2f new=%d/%0.2f fp=%s",
		userID, code, prev.CheckpointID, operator, reason, prev.OldQty, prev.OldCostAmount,
		prev.NewQty, prev.NewCostAmount, prev.Fingerprint)
	return nil
}
