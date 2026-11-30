// validate_gold.go — 黄金 ETF 配置的独立校验（§GOLD-LINKAGE）。
//
// 本文件只新增校验函数，不改 validate.go 的 Validate 函数体；由黄金初始化块
// （cmd/quant/main.go 新增行）在启动时调用，避免影响多样性主分支既有校验口径。
// English: standalone gold config validation, additive only.
package config

import (
	"fmt"
	"strings"
)

// ValidateGoldConfig 校验黄金止盈阈值与扩展 ETF 代码。
// 阈值 0 表示未配置（沿用默认 8.0），负值与 >50 均拒绝；
// 扩展码须 6 位数字、51/15 ETF 段、市场 SH/SZ。
func ValidateGoldConfig(cfg *Rules) error {
	if cfg == nil {
		return nil
	}
	if pct := cfg.GoldSignal.TakeProfitPct; pct < 0 || pct > 50 {
		return fmt.Errorf("gold_signal.take_profit_pct 须在 [0,50]，实到 %g", pct)
	}
	for raw, mkt := range cfg.GoldETF.ExtraCodes {
		bare := strings.ToUpper(strings.TrimSpace(raw))
		if i := strings.IndexByte(bare, '.'); i >= 0 {
			bare = bare[:i]
		}
		if len(bare) != 6 {
			return fmt.Errorf("gold_etf.extra_codes 代码须 6 位：%q", raw)
		}
		for _, ch := range bare {
			if ch < '0' || ch > '9' {
				return fmt.Errorf("gold_etf.extra_codes 代码须全为 ASCII 数字：%q", raw)
			}
		}
		if !strings.HasPrefix(bare, "51") && !strings.HasPrefix(bare, "15") {
			return fmt.Errorf("gold_etf.extra_codes 须为 ETF 段(51/15)，拒绝个股码 %q", raw)
		}
		if m := strings.ToUpper(strings.TrimSpace(mkt)); m != "SH" && m != "SZ" {
			return fmt.Errorf("gold_etf.extra_codes[%s] 市场须 SH/SZ，实到 %q", bare, mkt)
		}
	}
	return nil
}
