// lifecycle_calendar_20270101_test.go — WQ4 / §493 灰度观察期按交易日历、缺日历不近似。
package research

import (
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
)

func TestEvaluateGrayscaleSessionDaysCalendarAndUnavailable(t *testing.T) {
	entered := cntime.Now().AddDate(0, 0, -40).Format("2006-01-02 15:04:05")
	gs := &grayscaleFile{Factors: []GrayscaleFactorRule{{ID: "fac_1", CandID: 1, EnteredAt: entered, ObservationDays: 20}}}
	good := make([]float64, 20)
	for i := range good {
		if i%2 == 0 {
			good[i] = 4.0
		} else {
			good[i] = 1.0
		}
	}
	// 日历函数报 25 个交易日 → 样本达标可晋级。
	verds := EvaluateGrayscale(gs, map[string][]float64{"fac_1": good}, PromotionOpts{
		SessionDaysFn: func(from, to string) (int, bool) { return 25, true },
	})
	if len(verds) != 1 || verds[0].Verdict != "promote" {
		t.Fatalf("25 交易日 + 达标样本应 promote: %+v", verds)
	}
	// 日历覆盖不足 → 必须 pending/unavailable，不准自然日近似放行。
	verds = EvaluateGrayscale(gs, map[string][]float64{"fac_1": good}, PromotionOpts{
		SessionDaysFn: func(from, to string) (int, bool) { return 0, false },
	})
	if len(verds) != 1 || verds[0].Verdict != "pending" || !strings.Contains(verds[0].Reason, "unavailable") {
		t.Fatalf("日历覆盖不足应 pending/unavailable: %+v", verds)
	}
	// 交易日不足 → 自然日已 40 天也不许晋级。
	verds = EvaluateGrayscale(gs, map[string][]float64{"fac_1": good}, PromotionOpts{
		SessionDaysFn: func(from, to string) (int, bool) { return 10, true },
	})
	if len(verds) != 1 || verds[0].Verdict != "pending" || !strings.Contains(verds[0].Reason, "交易日") {
		t.Fatalf("仅 10 交易日应 pending: %+v", verds)
	}
	_ = time.Now
}
