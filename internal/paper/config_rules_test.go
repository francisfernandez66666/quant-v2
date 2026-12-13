// config_rules_test.go — 锁定 MaxDistinctStocks 的配置装配链路（第 1 步验收）。
//
// 本测试只验证一件事：账户配置里的 max_distinct_stocks 能原样流到引擎 Config。
// 它不碰拦截逻辑（那是第 2 步），先保证"值能到位"这条数据链是通的。
package paper

import (
	"testing"

	"quant-trading-v2/internal/config"
)

func TestConfigFromRules_MaxDistinctStocks(t *testing.T) {
	got := ConfigFromRules(config.PaperConfig{MaxDistinctStocks: 5}, config.RiskGateConfig{})
	if got.MaxDistinctStocks != 5 {
		t.Fatalf("装配失败: got %d, want 5", got.MaxDistinctStocks)
	}
	// 老账号配置里没有这个键，反序列化为零值 0，必须保持"不设限"语义（向后兼容）。
	if z := ConfigFromRules(config.PaperConfig{}, config.RiskGateConfig{}); z.MaxDistinctStocks != 0 {
		t.Fatalf("零值应为 0（不设限）, got %d", z.MaxDistinctStocks)
	}
}
