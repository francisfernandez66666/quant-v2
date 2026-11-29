// 流动性类因子：换手率、成交额、Amihud 非流动性。
// English: Liquidity factors: turnover, trading amount, and Amihud illiquidity.
package factor

import (
	"math"

	"quant-trading-v2/internal/indicator"
)

// sto20 20 日平均换手率（短期换手率）。
// （sto20 is the 20-day mean turnover rate.）
func sto20(s *StockSeries) []float64 {
	return indicator.SMA(s.Turnover, 20)
}

// stoa 对数 20 日平均成交额。
// （stoa is the log of the 20-day mean amount.）
func stoa(s *StockSeries) []float64 {
	amount := s.Amount
	ma := indicator.SMA(amount, 20)
	out := make([]float64, s.Len())
	for i := range out {
		out[i] = math.NaN()
		if ma[i] > 0 && !math.IsNaN(ma[i]) {
			out[i] = math.Log(ma[i])
		}
	}
	return out
}

// amihud20 20 日平均非流动性 = |当日收益| / 成交额（越高越不流动）。
//
// §AM-IHUD-NAN（2026-11-29 现网诊断）：本函数**不能**把含 NaN 的序列直接喂给
// indicator.SMA——SMA 是朴素滚动和，窗口里进过一个 NaN 就会把整条序列永久污染
// （sum 带着 NaN 一路减不回来），表现为“全市场 Amihud20 恒 NaN、预筛无 IC 行”。
// i=0 没有 prior close 恒 NaN ⇒ 必须从 i=1 起切出无 NaN 段单独做 SMA，再把头补回 NaN。
// 修复后与 STOA 同构（STOA 的 SMA 输入 Amount 无 NaN 所以一直没炸）。
// English: amihud20 must not feed the NaN-prefixed per-bar series into SMA directly —
// the rolling sum never recovers from a NaN. Slice from i=1, SMA that, prepend NaN.
func amihud20(s *StockSeries) []float64 {
	out := make([]float64, s.Len())
	if s.Len() < 2 {
		return out
	}
	vals := make([]float64, s.Len()-1) // 对齐 i=1..len-1
	for i := 1; i < s.Len(); i++ {
		out[i] = math.NaN()
		if s.Amount[i] > 0 && s.CloseHfq[i-1] > 0 {
			r := math.Abs(s.CloseHfq[i]/s.CloseHfq[i-1] - 1)
			out[i] = r / s.Amount[i]
		}
		vals[i-1] = out[i]
	}
	ma := indicator.SMA(vals, 20)
	for i := 1; i < s.Len(); i++ {
		out[i] = ma[i-1]
	}
	return out
}

// init 在包加载阶段注册本文件定义的因子（ID/名称/分类/计算函数）进全局注册表。
// English: registers this file's factor definitions into the global registry at package init.
func init() {
	// 注册流动性类因子定义（换手/成交额/Amihud；init 阶段登记进全局注册表）。
	Register(Def{ID: "STO20", Name: "20日平均换手率", Cat: CatLiquidity, Desc: "换手率（%）20日均值", Compute: sto20})
	Register(Def{ID: "STOA", Name: "对数20日均成交额", Cat: CatLiquidity, Desc: "ln(20日均成交额)", Compute: stoa})
	Register(Def{ID: "Amihud20", Name: "20日Amihud非流动性", Cat: CatLiquidity, Desc: "20日均 |r|/成交额，越高越不流动", Compute: amihud20})
}
