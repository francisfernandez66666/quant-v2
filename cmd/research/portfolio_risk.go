// portfolio_risk.go §TQ-RISKMODEL（2026-12-30）：owner 手动账号级组合风险只读日报命令。
//
// 用法：research [--db ...] portfolio-risk --day=YYYYMMDD --user=<uid>
// 只读写 <dataDir>/reports/portfolio_risk_YYYYMMDD_<uidHash>.json 与 portfolio_risk_daily；
// 绝不改 orders、绝不调用下单函数。未获授权不得接 scheduler nightly job（先跑 20 个交易日复核）。
// English: manual account-scoped read-only portfolio risk report generator (no order-path writes).
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/factor"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/riskmodel"
	"quant-trading-v2/internal/store"
)

// cmdPortfolioRisk 生成单账号单交易日的组合风险报告并 UPSERT 到 portfolio_risk_daily。
func cmdPortfolioRisk(db *store.DB, dataDir string, args []string) error {
	fs := flag.NewFlagSet("portfolio-risk", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	day := fs.String("day", cntime.Now().Format("20060102"), "交易日 YYYYMMDD")
	user := fs.String("user", "", "目标账号内部 ID（必须是调用者本人）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	uid := strings.TrimSpace(*user)
	if uid == "" {
		return fmt.Errorf("portfolio-risk: 必须显式 --user=<uid>")
	}
	d, err := time.ParseInLocation("20060102", strings.TrimSpace(*day), cntime.Loc)
	if err != nil {
		return fmt.Errorf("portfolio-risk: 非法 --day: %w", err)
	}
	dayCompact := d.Format("20060102")
	start := d.AddDate(0, 0, -400).Format("20060102")
	now := cntime.Now().Format("2006-01-02 15:04:05")

	positions, err := db.RealPositionsForUser(uid)
	if err != nil {
		return fmt.Errorf("portfolio-risk: 读持仓失败: %w", err)
	}
	orders, err := db.RealOrdersForUser(uid)
	if err != nil {
		return fmt.Errorf("portfolio-risk: 读委托失败: %w", err)
	}
	// 在途/撤单中潜在成交订单：剩余 qty × worst permitted price 纳入名义额分母（不改 orders 表）。
	// 撤单中不是终态，按最保守的"可能成交"计入；方向只影响规模，不把挂单冒充持仓。
	pendingNotional := 0.0
	for _, o := range orders {
		switch o.Status {
		case "已成", "已撤", "废单", "部撤", "已废":
			continue
		}
		if o.Qty > 0 && o.Price > 0 {
			pendingNotional += float64(o.Qty) * o.Price
		}
	}

	var idxDates []string
	var idxClose []float64
	if idx, err := research.Assemble(db, "000300.SH", start, dayCompact); err == nil && idx != nil {
		idxDates, idxClose = idx.Dates, idx.CloseHfq
	}
	// 第一遍：算持仓+在途总名义额，作为组合权重分母；缺名义额则用成本估算，仍缺则跳过。
	notionals := make([]float64, len(positions))
	total := pendingNotional
	for i, p := range positions {
		v := p.Amount
		if v <= 0 && p.Qty > 0 {
			v = float64(p.Qty) * p.CostPrice
		}
		if v <= 0 {
			continue
		}
		notionals[i] = v
		total += v
	}
	if total <= 0 {
		return fmt.Errorf("portfolio-risk: %s 无可评估的持仓/在途名义额", dayCompact)
	}
	// PIT 暴露：每票只装配一次 StockSeries；缺数据保持 NaN（不补 0）。
	series := make([]*factor.StockSeries, len(positions))
	sizes := make([]float64, len(positions))
	for i, p := range positions {
		s, err := research.Assemble(db, p.TsCode, start, dayCompact)
		if err != nil || s == nil {
			sizes[i] = math.NaN()
			continue
		}
		series[i] = s
		sizes[i] = riskmodel.ComputeExposure(*s, idxDates, idxClose).Size
	}
	// NonlinearSize 是横截面量：Size³ 对 [1,Size] 回归残差再标准化。
	nonlinear := riskmodel.NonlinearSizeStandardized(sizes)
	holdings := make([]riskmodel.ReportHolding, 0, len(positions))
	for i, p := range positions {
		if notionals[i] <= 0 {
			continue
		}
		h := riskmodel.ReportHolding{Code: p.TsCode, Weight: notionals[i] / total}
		if series[i] != nil {
			e := riskmodel.ComputeExposure(*series[i], idxDates, idxClose)
			e.NonlinearSize = nonlinear[i]
			h.Exposure = e
		}
		holdings = append(holdings, h)
	}
	rep := riskmodel.BuildReport(riskmodel.ReportInput{
		TradeDate: dayCompact, UserID: uid, GeneratedAt: now, Holdings: holdings,
	})
	alias := rep.UserAliasHash
	reportDir := filepath.Join(dataDir, "reports")
	if err := os.MkdirAll(reportDir, 0o755); err != nil {
		return fmt.Errorf("portfolio-risk: 建目录失败: %w", err)
	}
	reportPath := filepath.Join(reportDir, fmt.Sprintf("portfolio_risk_%s_%s.json", dayCompact, alias))
	raw, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(reportPath, append(raw, '\n'), 0o644); err != nil {
		return fmt.Errorf("portfolio-risk: 写报告失败: %w", err)
	}
	if err := db.UpsertPortfolioRiskDaily(store.PortfolioRiskDailyRow{
		TradeDate: dayCompact, UserID: uid, PredVol: rep.PredVol, PredTE: rep.PredTE,
		CVaR95: rep.CVaR95, ScenarioLoss2024_2: rep.ScenarioLoss2024_2,
		ScenarioLoss2026_7: rep.ScenarioLoss2026_7, ScenarioLoss2024_8_5: rep.ScenarioLoss2024_8_5,
		NonlinearSizeExposure: rep.NonlinearSizeExposure, LiquidityExposure: rep.LiquidityExposure,
		Samples: rep.Samples, GeneratedAt: now, InputHash: rep.InputHash,
	}); err != nil {
		return fmt.Errorf("portfolio-risk: 落库失败: %w", err)
	}
	fmt.Printf("PORTFOLIO_RISK_OK day=%s alias=%s available=%v path=%s\n", dayCompact, alias, rep.Available, reportPath)
	return nil
}
