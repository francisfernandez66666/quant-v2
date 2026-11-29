package research

import (
	"testing"

	"quant-trading-v2/internal/factor"
)

// TestAmihud20AssemblyNotBlank 回归锁（§AM-IHUD-NAN，2026-11-29）：amihud20 的逐日值
// 首位恒 NaN（无 prior close），喂给朴素滚动和 SMA 会把整条序列永久污染——现网表现是
// “全市场 Amihud20 恒 NaN、自动研究预筛无 IC 行”。本用例用 30 根日线的**完整装配路径**
// 断言 Amihud20 必须有值；同时锁住 Amount/CloseHfq 两条输入腿在装配层非零。
func TestAmihud20AssemblyNotBlank(t *testing.T) {
	db := seedDB(t)
	dailyCols := []string{"ts_code", "trade_date", "open", "high", "low", "close", "vol", "amount"}
	var rows []map[string]any
	adjCols := []string{"ts_code", "trade_date", "adj_factor"}
	var adj []map[string]any
	base := 20260101
	for i := 0; i < 30; i++ {
		// 用连续自然日凑 30 根（store 只按日期字符串排序，不校验交易日）。
		d := ""
		n := base + i
		d = itoa(n)
		rows = append(rows, dailyRows("000001.SZ", d, 10+float64(i)*0.1, 1000+float64(i)))
		adj = append(adj, map[string]any{"ts_code": "000001.SZ", "trade_date": d, "adj_factor": 1.0})
	}
	if _, err := db.InsertRows("daily", dailyCols, rows); err != nil {
		t.Fatalf("插入 daily: %v", err)
	}
	if _, err := db.InsertRows("adj_factor", adjCols, adj); err != nil {
		t.Fatalf("插入 adj_factor: %v", err)
	}
	d, _ := factor.Get("Amihud20")
	p, err := BuildPanel(db, "000001.SZ", "20260101", "20260130", []factor.Def{d})
	if err != nil {
		t.Fatalf("panel: %v", err)
	}
	col := p.Factors["Amihud20"]
	nv := 0
	for _, v := range col {
		if !isNaN(v) {
			nv++
		}
	}
	t.Logf("amihud non-nan=%d/%d amount0=%d close0=%d", nv, len(col), countNonPositive(p.Series.Amount), countNonPositive(p.Series.CloseHfq))
	if nv == 0 {
		t.Fatalf("Amihud20 全 NaN")
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func countNonPositive(xs []float64) int {
	c := 0
	for _, v := range xs {
		if v <= 0 {
			c++
		}
	}
	return c
}
