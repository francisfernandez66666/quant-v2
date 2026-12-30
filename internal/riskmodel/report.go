// report.go §TQ-RISKMODEL（2026-12-30）：账号级只读组合风险日报装配（不调用任何下单函数）。
//
// 缺样本/缺因子收益/暴露 NaN 一律保持 nil（JSON 缺席），绝不写 0。英文：account-scoped
// read-only portfolio risk report builder; missing data stays nil/absent, never zero.
package riskmodel

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"sort"
	"strings"
)

// UserAliasHash 账户内部稳定别名哈希（绝不对外暴露 raw userID）。
func UserAliasHash(userID string) string {
	sum := sha256.Sum256([]byte("portfolio-risk-alias:v1|" + strings.TrimSpace(userID)))
	return hex.EncodeToString(sum[:8])
}

// ReportHolding 组合持仓（权重 + 6 暴露）。
type ReportHolding struct {
	Code     string   `json:"code"`
	Weight   float64  `json:"weight"`
	Exposure Exposure `json:"exposure"`
}

// ReportInput 报告装配输入（全部由调用层显式传入，纯函数无 IO）。
type ReportInput struct {
	TradeDate           string          `json:"trade_date"`
	UserID              string          `json:"user_id"`
	GeneratedAt         string          `json:"generated_at"`
	Holdings            []ReportHolding `json:"holdings"`
	FactorReturns       [][]float64     `json:"factor_returns,omitempty"`
	StressFactorReturns [][]float64     `json:"stress_factor_returns,omitempty"`
	StressMixWeight     float64         `json:"stress_mix_weight"`
	PortfolioReturns    []float64       `json:"portfolio_returns,omitempty"`
	LiquidationDays     *float64        `json:"liquidation_days,omitempty"`
}

// PortfolioRiskReport 组合风险只读日报（缺数全部 nil + omitempty）。
type PortfolioRiskReport struct {
	TradeDate             string             `json:"trade_date"`
	Scope                 string             `json:"scope"`
	UserAliasHash         string             `json:"user_alias_hash"`
	AsOf                  string             `json:"as_of"`
	GeneratedAt           string             `json:"generated_at"`
	InputHash             string             `json:"input_hash"`
	Available             bool               `json:"available"`
	Samples               *int               `json:"samples,omitempty"`
	Coverage              *float64           `json:"coverage,omitempty"`
	PredVol               *float64           `json:"pred_vol,omitempty"`
	PredTE                *float64           `json:"pred_te,omitempty"`
	CVaR95                *float64           `json:"cvar95,omitempty"`
	ScenarioLoss2024_2    *float64           `json:"scenario_loss_2024_2,omitempty"`
	ScenarioLoss2026_7    *float64           `json:"scenario_loss_2026_7,omitempty"`
	ScenarioLoss2024_8_5  *float64           `json:"scenario_loss_2024_8_5,omitempty"`
	NonlinearSizeExposure *float64           `json:"nonlinear_size_exposure,omitempty"`
	LiquidityExposure     *float64           `json:"liquidity_exposure,omitempty"`
	JointExposure         map[string]float64 `json:"joint_exposure,omitempty"`
	LiquidationDays       *float64           `json:"liquidation_days,omitempty"`
	Notes                 []string           `json:"notes,omitempty"`
}

func floatPtr(v float64) *float64 {
	if !finite(v) {
		return nil
	}
	out := v
	return &out
}

func intPtr(v int) *int {
	out := v
	return &out
}

// BuildReport 装配只读组合风险日报。因子协方差经 OAS 收缩（EstimateFactorCovariance），
// 资产协方差经 AssetCovariance 组装；压力混合经 StressMix；CVaR95 需 ≥252 个有效日收益。
func BuildReport(in ReportInput) PortfolioRiskReport {
	day := strings.TrimSpace(in.TradeDate)
	out := PortfolioRiskReport{
		TradeDate: day, Scope: "account", UserAliasHash: UserAliasHash(in.UserID),
		AsOf: day, GeneratedAt: in.GeneratedAt,
	}
	// 输入哈希：day|alias|排序后持仓(code:weight:exposure JSON)。
	holdings := make([]ReportHolding, len(in.Holdings))
	copy(holdings, in.Holdings)
	sort.Slice(holdings, func(i, j int) bool { return holdings[i].Code < holdings[j].Code })
	hj, _ := json.Marshal(holdings)
	hsum := sha256.Sum256([]byte(day + "|" + out.UserAliasHash + "|" + in.GeneratedAt + "|" + string(hj)))
	out.InputHash = hex.EncodeToString(hsum[:16])

	if len(holdings) > 0 {
		weights := make([]float64, len(holdings))
		exps := make([]Exposure, len(holdings))
		validExp := 0
		for i, h := range holdings {
			weights[i] = h.Weight
			exps[i] = h.Exposure
			if allFinite(h.Exposure.Values()) {
				validExp++
			}
		}
		out.Coverage = floatPtr(float64(validExp) / float64(len(holdings)))
		// 联合风格暴露（加权，仅全有限时输出）。
		if validExp == len(holdings) {
			joint := make([]float64, NumFactors)
			for i, h := range holdings {
				vals := exps[i].Values()
				for fi := range vals {
					joint[fi] += h.Weight * vals[fi]
				}
			}
			out.NonlinearSizeExposure = floatPtr(joint[1])
			out.LiquidityExposure = floatPtr(joint[2])
			out.JointExposure = map[string]float64{}
			for fi, name := range FactorNames {
				out.JointExposure[name] = joint[fi]
			}
			// 三固定情景损失（负=损失）。
			for _, sc := range StressScenarios {
				if pnl, ok := ScenarioPnL(weights, exps, sc.Name); ok {
					switch sc.Name {
					case "2024.2 微盘":
						out.ScenarioLoss2024_2 = floatPtr(pnl)
					case "2026.7 共振":
						out.ScenarioLoss2026_7 = floatPtr(pnl)
					case "2024.8.5 去杠杆":
						out.ScenarioLoss2024_8_5 = floatPtr(pnl)
					}
				}
			}
			// 因子协方差 → 资产协方差 → 预测波动（年化 ×√252）。
			if cov, ok := EstimateFactorCovariance(in.FactorReturns, MinCovObs); ok {
				B := make([][]float64, len(holdings))
				for i := range holdings {
					B[i] = exps[i].Values()
				}
				resid := make([]float64, len(holdings))
				if sigma, ok := AssetCovariance(B, cov.Matrix, resid, 1e-6); ok {
					variance := 0.0
					for i := range weights {
						for j := range weights {
							variance += weights[i] * sigma[i][j] * weights[j]
						}
					}
					if variance > 0 {
						out.PredVol = floatPtr(math.Sqrt(variance * 252.0))
					}
				}
				if len(in.StressFactorReturns) > 0 {
					if scov, ok := EstimateFactorCovariance(in.StressFactorReturns, MinCovObs); ok {
						if mix, ok := StressMix(cov.Matrix, scov.Matrix, in.StressMixWeight); ok {
							B := make([][]float64, len(holdings))
							for i := range holdings {
								B[i] = exps[i].Values()
							}
							if sigma, ok := AssetCovariance(B, mix, make([]float64, len(holdings)), 1e-6); ok {
								te := 0.0
								for i := range weights {
									for j := range weights {
										te += weights[i] * sigma[i][j] * weights[j]
									}
								}
								if te > 0 {
									out.PredTE = floatPtr(math.Sqrt(te * 252.0))
								}
							}
						}
					}
				}
			}
		}
	}
	// CVaR95 独立于因子模型：仅滚动历史组合日收益经验尾部（≥252 有效观测）。
	validRet := 0
	for _, r := range in.PortfolioReturns {
		if finite(r) {
			validRet++
		}
	}
	if validRet > 0 {
		out.Samples = intPtr(validRet)
	}
	if cvar, ok := CVaR95(in.PortfolioReturns); ok {
		out.CVaR95 = floatPtr(cvar)
	}
	if in.LiquidationDays != nil && finite(*in.LiquidationDays) {
		out.LiquidationDays = floatPtr(*in.LiquidationDays)
	}
	out.Available = out.PredVol != nil || out.CVaR95 != nil || out.ScenarioLoss2024_2 != nil
	if !out.Available {
		out.Notes = append(out.Notes, "样本不足·未评估")
	}
	return out
}

func allFinite(xs []float64) bool {
	for _, x := range xs {
		if !finite(x) {
			return false
		}
	}
	return true
}
