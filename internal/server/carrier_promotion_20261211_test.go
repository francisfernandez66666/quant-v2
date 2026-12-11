// carrier_promotion_20261211_test.go — §OPS-MATURITY ⑤ 灰度准入检查器的行为锁（2026-12-11）。
//
// 这一批交付的是一条**只读建议**：影子腿跑到第几天了、同意率够不够、要不要开始考虑翻 live
// （SOP 见 docs/SOP_STRATEGY_PROMOTION.md）。用例钉的是 plan §6.5 的四件事：
//
//	① 四档判定各自可达且互不冒充：insufficient_days / low_agreement / ready / no_data；
//	② no_report 的静默日**不计入** days_observed（否则一串静默日会把 5 天窗口自己凑满，
//	   与 §CARRIER-SHADOW 头注"三种零分开"同一条纪律）；
//	③ compared==0 ⇒ no_data，绝不因 0/0 折出"100% 同意"（那会让人拿空样本去翻档）；
//	④ promotion 是**加性**字段：JSON 面上每类一条，既有 kinds/days_reported 逐字不变。
//
// 刻意不测"依据 verdict 自动翻档"——那种路径不存在，由门禁 §334 的负锁盯着；
// 翻 live 永远是人工改 local_executor_params.json 的一个字节（SOP 第 0 条边界）。
package server

import (
	"encoding/json"
	"testing"

	"quant-trading-v2/internal/store"
)

// TestCarrierPromotionVerdicts 纯函数四档 + 边界：判定顺序"先 no_data、再天数、最后同意率"。
// 顺序错了会把"没对照上"报成"同意率偏低"，人就去查一条根本没数据的腿。
func TestCarrierPromotionVerdicts(t *testing.T) {
	cases := []struct {
		name  string
		agg   carrierShadowKind
		want  string
		rate  float64
		days  int
		agree int
		comp  int
	}{
		{
			// 一条可对照决策都没有：days 再多也不许判 ready / low_agreement。
			name: "no_data_when_nothing_compared",
			agg:  carrierShadowKind{Kind: "n_shape", DaysWithData: 3},
			want: shadowVerdictNoData, rate: 0, days: 3, agree: 0, comp: 0,
		},
		{
			// 3 天有数（2 有命中 + 1 零命中）：天数不足优先于同意率。
			name: "insufficient_days",
			agg:  carrierShadowKind{Kind: "n_shape", DaysWithData: 2, DaysNoHits: 1, CarrierRows: 3, EngineAgreed: 3},
			want: shadowVerdictInsufficientDays, rate: 1, days: 3, agree: 3, comp: 3,
		},
		{
			// 天数够、同意率 80% < 90%：低同意率。
			name: "low_agreement",
			agg:  carrierShadowKind{Kind: "dragon_return", DaysWithData: 5, CarrierRows: 100, EngineAgreed: 80},
			want: shadowVerdictLowAgreement, rate: 0.8, days: 5, agree: 80, comp: 100,
		},
		{
			// 正好 90%：阈值取到（>= 判 ready），边界不许写成严格大于。
			name: "ready_at_threshold",
			agg:  carrierShadowKind{Kind: "n_shape", DaysWithData: 5, CarrierRows: 100, EngineAgreed: 90},
			want: shadowVerdictReady, rate: 0.9, days: 5, agree: 90, comp: 100,
		},
		{
			// 差一个点（89%）：仍是 low_agreement，证明阈值真的在 0.9 上而不是 0.8。
			name: "just_below_threshold",
			agg:  carrierShadowKind{Kind: "n_shape", DaysWithData: 5, CarrierRows: 100, EngineAgreed: 89},
			want: shadowVerdictLowAgreement, rate: 0.89, days: 5, agree: 89, comp: 100,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := carrierShadowPromotionOf(c.agg)
			if got.Verdict != c.want {
				t.Fatalf("verdict=%q want=%q（agg=%+v）", got.Verdict, c.want, c.agg)
			}
			if got.DaysObserved != c.days || got.Agree != c.agree || got.Compared != c.comp {
				t.Fatalf("计数不对：%+v", got)
			}
			// AgreeRate 用 1e-9 容差比（0.8 / 0.9 是二进制除不尽的值，直接 == 会偶发假红）。
			if d := got.AgreeRate - c.rate; d > 1e-9 || d < -1e-9 {
				t.Fatalf("agree_rate=%v want=%v", got.AgreeRate, c.rate)
			}
			// days_required 与仓库铁律同源（shadowMinDays），不许在这里被写死成别的数。
			if got.DaysRequired != shadowMinDays {
				t.Fatalf("days_required=%d want=%d（必须转调 shadowMinDays）", got.DaysRequired, shadowMinDays)
			}
		})
	}
}

// TestCarrierPromotionNoReportDaysExcluded 锁 ②：静默日不进样本。
// 造 3 天真报数 + 7 天一个字节都没报（窗口 10），days_observed 必须是 3——
// 若把 no_report 算进去，这条腿今天就会显示"10/5 天，早该翻档"。
func TestCarrierPromotionNoReportDaysExcluded(t *testing.T) {
	s, db := newCarrierShadowServer(t)
	uid := "u_promo_silent"
	window := carrierShadowTradingDays(carrierShadowNow, 10)
	if len(window) < 5 {
		t.Fatalf("窗口不足 5 天，用例无法区分有数与静默：%v", window)
	}
	// 前 3 天各落一条 n_shape 命中；其余天一个字都不报。
	for i := 0; i < 3; i++ {
		day := window[i]
		mustIngest(t, s, db, uid, day, []store.CarrierShadowDecision{
			carrierShadowRow(day, "600000.SH", "n_shape", func(r *store.CarrierShadowDecision) {
				r.ShortCode = "NS600000"
			}),
		})
	}
	view := s.carrierShadowReadout(uid, 10, carrierShadowNow)
	if !view.Known {
		t.Fatalf("已接账本且造了行，读面不该未知：%+v", view)
	}
	if len(view.Promotion) != 1 {
		t.Fatalf("应恰好一条建议（只有 n_shape 报过），got %+v", view.Promotion)
	}
	p := view.Promotion[0]
	if p.Kind != "n_shape" {
		t.Fatalf("建议的种类错了：%+v", p)
	}
	if p.DaysObserved != 3 {
		t.Fatalf("days_observed=%d want=3（静默日不许凑样本）", p.DaysObserved)
	}
	if p.Verdict != shadowVerdictInsufficientDays {
		t.Fatalf("3 天 < 5 天应判天数不足，got %q", p.Verdict)
	}
	// 两个面必须自洽：kinds 里那 7 个静默日确实被分到 no_report，而不是被悄悄算成有数。
	kind := view.Kinds[0]
	if kind.DaysNoReport != len(window)-3 {
		t.Fatalf("no_report 天数=%d want=%d", kind.DaysNoReport, len(window)-3)
	}
	if kind.DaysWithData != 3 || kind.DaysNoHits != 0 {
		t.Fatalf("有数天数被做脏：with_data=%d no_hits=%d", kind.DaysWithData, kind.DaysNoHits)
	}
}

// TestCarrierPromotionReadyFromRealReadout 端到端：5 天全一致 ⇒ ready，且 JSON 面在册。
// 一致=载体每天一条命中 + 引擎同日同码同方向有委托（与 §CARRIER-SHADOW 的 agrees 同一把尺子）。
func TestCarrierPromotionReadyFromRealReadout(t *testing.T) {
	s, db := newCarrierShadowServer(t)
	uid := "u_promo_ready"
	window := carrierShadowTradingDays(carrierShadowNow, 10)
	if len(window) < 5 {
		t.Fatalf("窗口不足 5 天：%v", window)
	}
	for i := 0; i < shadowMinDays; i++ {
		day := window[i]
		mustIngest(t, s, db, uid, day, []store.CarrierShadowDecision{
			carrierShadowRow(day, "600000.SH", "n_shape", func(r *store.CarrierShadowDecision) {
				r.ShortCode = "NS600000"
			}),
		})
		mustOrder(t, db, uid, day, "600000.SH", "买入", "GW-NS-"+day)
	}
	view := s.carrierShadowReadout(uid, 10, carrierShadowNow)
	if len(view.Promotion) != 1 {
		t.Fatalf("应一条建议，got %+v", view.Promotion)
	}
	p := view.Promotion[0]
	if p.DaysObserved != shadowMinDays || p.Compared != shadowMinDays || p.Agree != shadowMinDays {
		t.Fatalf("5 天全一致时计数应全等于 %d：%+v", shadowMinDays, p)
	}
	if p.Verdict != shadowVerdictReady {
		t.Fatalf("verdict=%q want=ready（%+v）", p.Verdict, p)
	}

	// JSON 面：promotion 与 kinds 同批下发，字段名是契约（前端 promotionRow 按这些键渲染）。
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	arr, ok := m["promotion"].([]any)
	if !ok || len(arr) != 1 {
		t.Fatalf("promotion 必须以数组形态下发：%s", raw)
	}
	row := arr[0].(map[string]any)
	for _, k := range []string{"kind", "days_observed", "days_required", "agree", "compared", "agree_rate", "verdict"} {
		if _, ok := row[k]; !ok {
			t.Fatalf("promotion 缺字段 %q：%s", k, raw)
		}
	}
	if row["verdict"] != shadowVerdictReady {
		t.Fatalf("JSON 面 verdict 不对：%s", raw)
	}
}

// TestCarrierPromotionEmptyWhenUnknown 锁 ③ 的读面半边：unknown 时 promotion 必须是空数组
// （不是 null，也不是一条假建议）——空数组让前端 .map 安全跳过，null 会当场炸。
func TestCarrierPromotionEmptyWhenUnknown(t *testing.T) {
	var bare Server
	raw, err := json.Marshal(bare.carrierShadowReadout("u_none", 10, carrierShadowNow))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	arr, ok := m["promotion"].([]any)
	if !ok {
		t.Fatalf("promotion 必须是数组（不是 null）：%s", raw)
	}
	if len(arr) != 0 {
		t.Fatalf("未知态不许给建议：%s", raw)
	}
}
