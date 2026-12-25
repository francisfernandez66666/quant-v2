// nwave_tz_test.go — §NSHAPE-EVENT-QUANT §TZ-RACE-CI：nwave.go 交易日必须按北京时间。
//
// 旧实现用 time.Now() 取交易日在 UTC 主机上会错日（16:00–24:00 UTC 已跨北京时间次日）。
// 本测试把宿主 time.Local 设为 UTC 后断言状态机 day 仍等于北京时间交易日，并负锁源码不读 time.Now()。
package combat_agent

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/strategy_engine"
)

func TestWaveTrackerUsesBeijingTradingDayUnderUTCHost(t *testing.T) {
	origLocal := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = origLocal })
	t.Setenv("TZ", "UTC")

	nowCN := cntime.Now()
	// K 线按北京日构造：昨日/今日，确保 Eval 不因数据形状提前返回。
	yesterday := data.KLine{Date: nowCN.AddDate(0, 0, -1), High: 11, Low: 9, Close: 10, Open: 9.8, Volume: 10000}
	today := data.KLine{Date: nowCN, High: 11.2, Low: 10.8, Close: 11.2, Open: 10.3, Volume: 10000}
	md := &strategy_engine.StockMarketData{
		Code: "600899", Name: "突破", Price: 11.2,
		Quote:  &data.StockInfo{Price: 11.2, Volume: 180000, Open: 10.3},
		KLines: []data.KLine{yesterday, today},
	}
	tr := NewWaveTracker()
	tr.Eval("600899", md)
	tr.mu.Lock()
	st := tr.states["600899"]
	tr.mu.Unlock()
	if st == nil {
		t.Fatal("Eval 后应有 waveState")
	}
	// 交易日按北京交易日历口径取值（周末/休市日归到上一交易日，不能拿纯日历日比较）。
	want := data.TradingDayDate(cntime.Now())
	if st.day != want {
		t.Fatalf("nwave 交易日应为北京交易日 %s（UTC 宿主 time.Local=UTC），实得 %s", want, st.day)
	}
}

func TestNWaveSourceDoesNotCallTimeNow(t *testing.T) {
	raw, err := os.ReadFile("nwave.go")
	if err != nil {
		t.Fatalf("read nwave.go: %v", err)
	}
	cleaned := make([]string, 0, strings.Count(string(raw), "\n"))
	for _, line := range strings.Split(string(raw), "\n") {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		cleaned = append(cleaned, line)
	}
	if regexp.MustCompile(`(^|[^a-zA-Z_])time\.Now\(`).MatchString(strings.Join(cleaned, "\n")) {
		t.Fatal("nwave.go 不得直接调用 time.Now()，必须走 cntime.Now()")
	}
}
