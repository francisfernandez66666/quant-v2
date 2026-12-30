// portfolio_risk.go §TQ-RISKMODEL（2026-12-30）：账号级组合风险日报的受控读写。
// 同账号唯一 UPSERT（trade_date,user_id），不同账户独立；所有指标为指针，缺样本 SQL NULL，
// 绝不写 0 冒充 0 波动/0 损失。English: account-scoped upsert/read for portfolio risk daily.
package store

import "database/sql"

// PortfolioRiskDailyRow 与 portfolio_risk_daily 表一一对应（缺数指针 nil）。
type PortfolioRiskDailyRow struct {
	TradeDate             string   `json:"trade_date"`
	UserID                string   `json:"user_id"`
	PredVol               *float64 `json:"pred_vol,omitempty"`
	PredTE                *float64 `json:"pred_te,omitempty"`
	CVaR95                *float64 `json:"cvar95,omitempty"`
	ScenarioLoss2024_2    *float64 `json:"scenario_loss_2024_2,omitempty"`
	ScenarioLoss2026_7    *float64 `json:"scenario_loss_2026_7,omitempty"`
	ScenarioLoss2024_8_5  *float64 `json:"scenario_loss_2024_8_5,omitempty"`
	NonlinearSizeExposure *float64 `json:"nonlinear_size_exposure,omitempty"`
	LiquidityExposure     *float64 `json:"liquidity_exposure,omitempty"`
	Samples               *int     `json:"samples,omitempty"`
	GeneratedAt           string   `json:"generated_at"`
	InputHash             string   `json:"input_hash"`
}

func nullFloat(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullInt(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

// UpsertPortfolioRiskDaily 写同账号当日唯一风险日报（不改 orders）。
func (d *DB) UpsertPortfolioRiskDaily(r PortfolioRiskDailyRow) error {
	const q = `INSERT INTO portfolio_risk_daily (
		trade_date, user_id, pred_vol, pred_te, cvar95,
		scenario_loss_2024_2, scenario_loss_2026_7, scenario_loss_2024_8_5,
		nonlinear_size_exposure, liquidity_exposure, samples, generated_at, input_hash
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(trade_date, user_id) DO UPDATE SET
		pred_vol=excluded.pred_vol, pred_te=excluded.pred_te, cvar95=excluded.cvar95,
		scenario_loss_2024_2=excluded.scenario_loss_2024_2,
		scenario_loss_2026_7=excluded.scenario_loss_2026_7,
		scenario_loss_2024_8_5=excluded.scenario_loss_2024_8_5,
		nonlinear_size_exposure=excluded.nonlinear_size_exposure,
		liquidity_exposure=excluded.liquidity_exposure,
		samples=excluded.samples, generated_at=excluded.generated_at, input_hash=excluded.input_hash`
	_, err := d.db.Exec(q, r.TradeDate, r.UserID,
		nullFloat(r.PredVol), nullFloat(r.PredTE), nullFloat(r.CVaR95),
		nullFloat(r.ScenarioLoss2024_2), nullFloat(r.ScenarioLoss2026_7), nullFloat(r.ScenarioLoss2024_8_5),
		nullFloat(r.NonlinearSizeExposure), nullFloat(r.LiquidityExposure),
		nullInt(r.Samples), r.GeneratedAt, r.InputHash)
	return err
}

// GetPortfolioRiskDaily 读指定账号指定交易日的唯一风险日报（缺行 nil,nil）。
func (d *DB) GetPortfolioRiskDaily(day, userID string) (*PortfolioRiskDailyRow, error) {
	const q = `SELECT trade_date, user_id, pred_vol, pred_te, cvar95,
		scenario_loss_2024_2, scenario_loss_2026_7, scenario_loss_2024_8_5,
		nonlinear_size_exposure, liquidity_exposure, samples, generated_at, input_hash
		FROM portfolio_risk_daily WHERE trade_date=? AND user_id=?`
	var r PortfolioRiskDailyRow
	var pv, pte, cvar, s1, s2, s3, nse, le sql.NullFloat64
	var samples sql.NullInt64
	if err := d.db.QueryRow(q, day, userID).Scan(
		&r.TradeDate, &r.UserID, &pv, &pte, &cvar,
		&s1, &s2, &s3, &nse, &le, &samples, &r.GeneratedAt, &r.InputHash,
	); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	getF := func(v sql.NullFloat64) *float64 {
		if !v.Valid {
			return nil
		}
		x := v.Float64
		return &x
	}
	r.PredVol, r.PredTE, r.CVaR95 = getF(pv), getF(pte), getF(cvar)
	r.ScenarioLoss2024_2, r.ScenarioLoss2026_7, r.ScenarioLoss2024_8_5 = getF(s1), getF(s2), getF(s3)
	r.NonlinearSizeExposure, r.LiquidityExposure = getF(nse), getF(le)
	if samples.Valid {
		n := int(samples.Int64)
		r.Samples = &n
	}
	return &r, nil
}
