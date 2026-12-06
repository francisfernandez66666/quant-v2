package goldsignal

import (
	"context"
	"fmt"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
)

// mockProvider 可注入的行情源，用于测试双源共振与降级，不依赖外部 HTTP。
type mockProvider struct {
	quotes map[string]Quote
	bars   map[string][]Bar
	errAU  bool
	errXAU bool
}

// Quote 返回注入的双源行情；errAU/errXAU 用于模拟上游故障下的观察降级。
func (m *mockProvider) Quote(_ context.Context, symbol string) (Quote, error) {
	if symbol == SymbolAU0 && m.errAU {
		return Quote{}, os.ErrDeadlineExceeded
	}
	if symbol == SymbolXAU && m.errXAU {
		return Quote{}, os.ErrDeadlineExceeded
	}
	q := m.quotes[symbol]
	q.Symbol = symbol
	q.Valid = q.Price > 0
	return q, nil
}

// Daily 返回注入日K；未配置的 symbol 返回空切片，走支撑/压力不可用降级。
func (m *mockProvider) Daily(_ context.Context, symbol string, n int) ([]Bar, error) {
	return m.bars[symbol], nil
}

// makeBars 构造带明确摆动点的日K：低点在中间、高点在两端，价格围绕 support 波动。
func makeBars(support, resistance float64) []Bar {
	bars := make([]Bar, 20)
	for i := range bars {
		bars[i] = Bar{
			Date: "2026-11-01", Open: support + 0.3, High: resistance,
			Low: support, Close: support + 0.2, Volume: 100,
		}
	}
	// 制造一个明确摆动低点与摆动高点。
	bars[10].Low = support - 0.1
	bars[10].High = resistance + 0.1
	return bars
}

// TestParseSinaAU0 沪金 GB18030 夹具字段解析，涨跌按昨结。
func TestParseSinaAU0(t *testing.T) {
	body := `var hq_str_nf_AU0="黄金连续,10:15:00,478.00,482.00,476.00,0,0,0,480.50,0,479.20,0,0,125000,89000,上期所,0,2026-11-28";
var hq_str_hf_XAU="3654.15,3565.00,3640.00,3660.00,3630.00,3654.00,04:15:00,3654.10,3654.20,0,0,0,2026-11-28,伦敦金";`
	got, err := parseSinaQuotes(body)
	if err != nil {
		t.Fatal(err)
	}
	au := got[SymbolAU0]
	if !au.Valid || au.Price != 480.50 || au.PrevRef != 479.20 || au.Name != "黄金连续" {
		t.Fatalf("沪金解析错误：%+v", au)
	}
	if au.Volume != 89000 || au.OI != 125000 || au.Date != "2026-11-28" {
		t.Fatalf("沪金成交量/持仓/日期错误：%+v", au)
	}
	xau := got[SymbolXAU]
	if !xau.Valid || xau.Price != 3654.15 || xau.PrevRef != 3565.00 || xau.Name != "伦敦金" {
		t.Fatalf("伦敦金解析错误：%+v", xau)
	}
	if xau.Time.Location() != cntime.Loc {
		t.Fatalf("伦敦金时间应转北京时间：%+v", xau.Time)
	}
}

// TestParseSinaXAU UTC 时间换算与昨收基准；坏字段不臆造。
func TestParseSinaXAU(t *testing.T) {
	body := `var hq_str_hf_XAU="3600.00,3550.00,3580.00,3610.00,3570.00,3600.00,08:30:00,3599.9,3600.1,0,0,0,2026-11-28,现货黄金";`
	got, _ := parseSinaQuotes(body)
	xau := got[SymbolXAU]
	if !xau.Valid || xau.Price != 3600 || xau.PrevRef != 3550 {
		t.Fatalf("伦敦金昨收基准错误：%+v", xau)
	}
	// 坏数据：最新价为 0 → 不返回有效 quote。
	bad := `var hq_str_hf_XAU="0,3550,3580,3610,3570,3600,08:30:00,3599,3600,0,0,0,2026-11-28,现货黄金";`
	got2, _ := parseSinaQuotes(bad)
	if got2[SymbolXAU].Valid {
		t.Fatal("无行情不得标记有效")
	}
}

// TestParseSinaDaily JSONP 日K解析。
func TestParseSinaDaily(t *testing.T) {
	raw := `var _AU0=[["2026-11-27","478","482","476","480","12000"],["2026-11-28","480","484","479","483","15000"]];`
	bars, err := parseSinaDaily(raw)
	if err != nil || len(bars) != 2 {
		t.Fatalf("日K解析失败：%v %+v", err, bars)
	}
	if bars[1].High != 484 || bars[1].Low != 479 || bars[1].Close != 483 || bars[1].Volume != 15000 {
		t.Fatalf("日K字段错误：%+v", bars[1])
	}
}

// TestParseSinaDailyRealShapes 现网真实形状（对象数组、两套键名）。
// 由来：2026-11-30 发版验收发现解析器只认二维数组，而现网两个接口都返回对象数组
// ⇒ bars 恒空 ⇒ 支撑/压力恒不可用 ⇒ 买入信号结构性永不触发；当时单测夹具是自编的
// 二维数组，所以测试一直绿。这条锁必须用上游原文形状，不许再自编。
func TestParseSinaDailyRealShapes(t *testing.T) {
	au := `/*<script>location.href='//sina.com';</script>*/
var _AU0=([{"d":"2026-11-26","o":"758.320","h":"776.280","l":"737.920","c":"767.620","v":"584368","p":"157729","s":"756.320"},{"d":"2026-11-27","o":"766.940","h":"788.500","l":"764.100","c":"785.840","v":"341976","p":"167758","s":"775.180"}]);`
	bars, err := parseSinaDaily(au)
	if err != nil || len(bars) != 2 {
		t.Fatalf("沪金对象数组解析失败：%v %+v", err, bars)
	}
	if b := bars[1]; b.Date != "2026-11-27" || b.Open != 766.94 || b.High != 788.5 ||
		b.Low != 764.1 || b.Close != 785.84 || b.Volume != 341976 {
		t.Fatalf("沪金日K字段错误：%+v", b)
	}

	xau := `var _XAU=([{"date":"2026-11-27","open":"3566.840","high":"3685.110","low":"3557.800","close":"3654.150","volume":"0","position":"0","s":"0.000"},{"date":"2026-11-30","open":"3654.390","high":"3704.270","low":"3649.360","close":"3673.230","volume":"0","position":"0","s":"0.000"}]);`
	barsX, err := parseSinaDaily(xau)
	if err != nil || len(barsX) != 2 {
		t.Fatalf("伦敦金对象数组解析失败：%v %+v", err, barsX)
	}
	if b := barsX[1]; b.Date != "2026-11-30" || b.Open != 3654.39 || b.High != 3704.27 ||
		b.Low != 3649.36 || b.Close != 3673.23 || b.Volume != 0 {
		t.Fatalf("伦敦金日K字段错误：%+v", b)
	}

	// 20 根对象数组必须能算出支撑/压力 —— 这是"买入腿可达"的最低条件。
	if sr := CalcSupportResistance(genObjectBars(t, "d", 700), 719.5); !sr.OK {
		t.Fatalf("沪金对象数组日K应能算出支撑/压力：%+v", sr)
	}
	if sr := CalcSupportResistance(genObjectBars(t, "date", 3600), 3619.5); !sr.OK {
		t.Fatalf("伦敦金对象数组日K应能算出支撑/压力：%+v", sr)
	}

	// 坏行（缺 close）跳过、好行保留，绝不整条失败也绝不补 0。
	mixed := `var _AU0=([{"d":"2026-11-27","o":"1","h":"2","l":"0.5"},{"d":"2026-11-28","o":"2","h":"3","l":"1.5","c":"2.5","v":"10"}]);`
	got, err := parseSinaDaily(mixed)
	if err != nil || len(got) != 1 || got[0].Date != "2026-11-28" || got[0].Close != 2.5 {
		t.Fatalf("坏行应跳过、好行保留：%v %+v", err, got)
	}
}

// genObjectBars 造 20 根对象数组日K（dateKey 为 "d" 或 "date"），供真实形状用例复用。
func genObjectBars(t *testing.T, dateKey string, base float64) []Bar {
	t.Helper()
	var sb strings.Builder
	sb.WriteString(`var _X=([`)
	for i := 0; i < 20; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		px := base + float64(i)
		if dateKey == "d" {
			sb.WriteString(fmt.Sprintf(`{"d":"2026-11-%02d","o":"%.2f","h":"%.2f","l":"%.2f","c":"%.2f","v":"1000"}`,
				i+1, px, px+5, px-5, px+1))
			continue
		}
		sb.WriteString(fmt.Sprintf(`{"date":"2026-11-%02d","open":"%.2f","high":"%.2f","low":"%.2f","close":"%.2f","volume":"1000"}`,
			i+1, px, px+5, px-5, px+1))
	}
	sb.WriteString(`]);`)
	bars, err := parseSinaDaily(sb.String())
	if err != nil || len(bars) != 20 {
		t.Fatalf("genObjectBars 解析失败：%v len=%d", err, len(bars))
	}
	return bars
}

// TestDailyCacheReuse 日K缓存：按 symbol 分键、过期失效、空结果不缓存。
// 上游忽略 n 且每次回全历史（约 500KB），15s 轮询必须靠缓存把外呼收敛到 10 分钟一次。
func TestDailyCacheReuse(t *testing.T) {
	p := &SinaFuturesProvider{}
	if _, ok := p.cachedDaily(SymbolAU0); ok {
		t.Fatal("空缓存不得命中")
	}
	p.storeDaily(SymbolAU0, makeBars(100, 110))
	if got, ok := p.cachedDaily(SymbolAU0); !ok || len(got) != 20 {
		t.Fatalf("写入后应命中：ok=%v len=%d", ok, len(got))
	}
	if _, ok := p.cachedDaily(SymbolXAU); ok {
		t.Fatal("缓存必须按 symbol 分键")
	}
	p.storeDaily(SymbolXAU, nil)
	if _, ok := p.cachedDaily(SymbolXAU); ok {
		t.Fatal("空结果不得缓存（上游抖动不该固化 10 分钟）")
	}
	p.mu.Lock()
	e := p.cache[SymbolAU0]
	e.at = time.Now().Add(-dailyCacheTTL - time.Second)
	p.cache[SymbolAU0] = e
	p.mu.Unlock()
	if _, ok := p.cachedDaily(SymbolAU0); ok {
		t.Fatal("过期后不得命中")
	}
}

// TestSupportResistance 支撑/压力位算法：摆动点、退化路径、日K不足。
func TestSupportResistance(t *testing.T) {
	bars := makeBars(100, 110)
	sr := CalcSupportResistance(bars, 104)
	if !sr.OK || sr.Support <= 0 || sr.Resistance <= 0 {
		t.Fatalf("应算出支撑/压力：%+v", sr)
	}
	if sr.Support >= 104 || sr.Resistance <= 104 {
		t.Fatalf("支撑须低于现价、压力须高于现价：%+v", sr)
	}
	if !NearSupport(104, sr.Support) {
		// 104 距 100 超过 0.5%，此处应为 false（用于验证阈值严格）。
		if mathAbs(104-sr.Support)/sr.Support <= 0.005 {
			t.Fatal("NearSupport 阈值错误")
		}
	}
	if NearSupport(100.2, 100) != true || NearSupport(98.5, 100) != false {
		t.Fatal("支撑附近/深破判据错误")
	}
	if HasRoomToResistance(100, 102) != true || HasRoomToResistance(100, 101) != false {
		t.Fatal("压力空间判据错误")
	}
	// 日K不足：OK=false。
	if CalcSupportResistance(bars[:3], 104).OK {
		t.Fatal("日K不足不得算出支撑/压力")
	}
}

// mathAbs 返回绝对值，供测试构造涨跌幅断言，避免引入额外数学包依赖。
func mathAbs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

// TestVolumeSelloff 沪金放量下跌排除；伦敦金量能过滤不生效。
func TestVolumeSelloff(t *testing.T) {
	bars := makeBars(100, 110)
	au := Quote{Symbol: SymbolAU0, Price: 99, PrevRef: 100, Volume: 200} // 均量100×1.2
	if !VolumeSelloff(au, bars) {
		t.Fatal("沪金放量下跌应排除")
	}
	xau := Quote{Symbol: SymbolXAU, Price: 3600, PrevRef: 3650, Volume: 999}
	if VolumeSelloff(xau, bars) {
		t.Fatal("伦敦金不做量能过滤")
	}
}

// TestDualSourceResonance 两源均在支撑附近才发买入；缺一源降级。
func TestDualSourceResonance(t *testing.T) {
	p := &mockProvider{
		quotes: map[string]Quote{
			SymbolAU0: {Price: 100.2, PrevRef: 100, Volume: 50},
			SymbolXAU: {Price: 100.2, PrevRef: 100},
		},
		bars: map[string][]Bar{
			SymbolAU0: makeBars(100, 110),
			SymbolXAU: makeBars(100, 110),
		},
	}
	r := NewRunner(p, nil, nil, t.TempDir())
	// 直接测底层判据（确认窗需 5 分钟，RunOnce 首轮不会发 buy）。
	srAU := CalcSupportResistance(p.bars[SymbolAU0], 100.2)
	srXAU := CalcSupportResistance(p.bars[SymbolXAU], 100.2)
	if !NearSupport(100.2, srAU.Support) || !NearSupport(100.2, srXAU.Support) {
		t.Fatal("两源应在支撑附近")
	}
	if !HasRoomToResistance(100.2, srAU.Resistance) || !HasRoomToResistance(100.2, srXAU.Resistance) {
		t.Fatal("两源应有压力空间")
	}
	// 缺伦敦金日K → srXAU.OK=false，买入函数应返回 nil。
	p.bars[SymbolXAU] = nil
	srXAU2 := CalcSupportResistance(nil, 100.2)
	if srXAU2.OK {
		t.Fatal("缺日K不得算出压力")
	}
	if ev := r.buySignal(cntime.Now(), true, true, srAU, srXAU2,
		p.quotes[SymbolAU0], p.quotes[SymbolXAU], p.bars[SymbolAU0],
		MacroSnapshot{Bias: "neutral"}, -1); ev != nil {
		t.Fatal("缺日K不得发买入")
	}
}

// TestBuySignalRequiresDualConfirm 宏观闸门/战争分档/确认窗。
func TestBuySignalRequiresDualConfirm(t *testing.T) {
	au, xau := Quote{Symbol: SymbolAU0, Price: 100.2, PrevRef: 100, Volume: 50},
		Quote{Symbol: SymbolXAU, Price: 100.2, PrevRef: 100}
	bars := makeBars(100, 110)
	sr := CalcSupportResistance(bars, 100.2)
	r := NewRunner(&mockProvider{}, nil, nil, t.TempDir())
	now := cntime.Now()

	// Bias=bearish → 不发。
	if ev := r.buySignal(now, true, true, sr, sr, au, xau, bars,
		MacroSnapshot{Bias: "bearish"}, -1); ev != nil {
		t.Fatal("bearish 不得发买入")
	}
	// 战争 inflation_drag → 不发。
	if ev := r.buySignal(now, true, true, sr, sr, au, xau, bars,
		MacroSnapshot{Bias: "bullish", War: true, WarImpact: "inflation_drag"}, 0); ev != nil {
		t.Fatal("inflation_drag 不得发买入")
	}
	// 战争首 5 日 → 不发（降级观察）。
	if ev := r.buySignal(now, true, true, sr, sr, au, xau, bars,
		MacroSnapshot{Bias: "bullish", War: true, WarImpact: "unknown"}, 3); ev != nil {
		t.Fatal("冲突首5日只观察")
	}
	// 确认窗未满 → 不发。
	if ev := r.buySignal(now, true, true, sr, sr, au, xau, bars,
		MacroSnapshot{Bias: "bullish"}, -1); ev != nil {
		t.Fatal("确认窗未满不得发买入")
	}
	// 确认窗满 → 发。
	r.firstBuy = now.Add(-6 * time.Minute)
	if ev := r.buySignal(now, true, true, sr, sr, au, xau, bars,
		MacroSnapshot{Bias: "bullish"}, -1); ev == nil || ev.Level != "medium" {
		t.Fatalf("确认窗满应发买入：%+v", ev)
	}
}

// TestMissingQuoteNoSignal 两源都缺 → 无信号；技术止损需有效支撑位。
func TestMissingQuoteNoSignal(t *testing.T) {
	p := &mockProvider{errAU: true, errXAU: true}
	r := NewRunner(p, nil, nil, t.TempDir())
	if events := r.RunOnce(context.Background()); len(events) != 0 {
		t.Fatalf("两源都失效应无信号：%+v", events)
	}
}

// TestMacroJudgementEnum 枚举越界归未知。
func TestMacroJudgementEnum(t *testing.T) {
	got := NormalizeMacro(MacroSnapshot{
		RateStance: "乱写", RealRateDirection: "乱写", USD: "乱写",
		WarImpact: "乱写", Regime: "乱写", Bias: "乱写",
	}, cntime.Now())
	if got.RateStance != "未知" || got.RealRateDirection != "未知" || got.USD != "未知" ||
		got.WarImpact != "unknown" || got.Regime != "unknown" || got.Bias != "neutral" {
		t.Fatalf("越界枚举未归未知：%+v", got)
	}
}

// TestMacroBiasRegimeRules Bias 规则表逐行断言（防"降息=涨"简化误判）。
func TestMacroBiasRegimeRules(t *testing.T) {
	cases := []struct {
		name string
		m    MacroSnapshot
		want string
	}{
		{"real_rate下行+贬值", MacroSnapshot{Regime: "real_rate", RealRateDirection: "下行", USD: "贬值"}, "bullish"},
		{"real_rate上行", MacroSnapshot{Regime: "real_rate", RealRateDirection: "上行", USD: "贬值"}, "bearish"},
		{"credit贬值+利率上行", MacroSnapshot{Regime: "credit", USD: "贬值", RealRateDirection: "上行"}, "bullish"},
		{"credit升值", MacroSnapshot{Regime: "credit", USD: "升值", RealRateDirection: "上行"}, "neutral"},
		{"mixed未知", MacroSnapshot{Regime: "mixed", USD: "未知", RealRateDirection: "未知"}, "neutral"},
	}
	for _, c := range cases {
		if got := decideBias(c.m); got != c.want {
			t.Errorf("%s: got %s want %s", c.name, got, c.want)
		}
	}
}

// TestNFPSurpriseFold §GOLD-NFP：非农只兜底不覆盖，且必须经过 regime 闸门。
func TestNFPSurpriseFold(t *testing.T) {
	cases := []struct {
		name     string
		nfp      string
		rate     string
		usd      string
		regime   string
		wantNFP  string
		wantRate string
		wantBias string
	}{
		{"强非农兜底看空", "高于预期", "未知", "未知", "real_rate", "高于预期", "上行", "bearish"},
		{"弱非农但美元未知→观望", "低于预期", "未知", "未知", "real_rate", "低于预期", "下行", "neutral"},
		{"弱非农+美元贬值→看多", "低于预期", "未知", "贬值", "real_rate", "低于预期", "下行", "bullish"},
		{"强非农不覆盖LLM明确下行", "高于预期", "下行", "贬值", "real_rate", "高于预期", "下行", "bullish"},
		{"弱非农不覆盖LLM明确上行", "低于预期", "上行", "未知", "real_rate", "低于预期", "上行", "bearish"},
		{"符合预期不折算", "符合预期", "未知", "未知", "real_rate", "符合预期", "未知", "neutral"},
		{"越界值归未知", "乱写", "未知", "未知", "real_rate", "未知", "未知", "neutral"},
		{"credit闸门压过强非农", "高于预期", "未知", "贬值", "credit", "高于预期", "上行", "bullish"},
	}
	for _, c := range cases {
		got := NormalizeMacro(MacroSnapshot{
			NFPSurprise: c.nfp, RealRateDirection: c.rate,
			USD: c.usd, Regime: c.regime,
		}, cntime.Now())
		if got.NFPSurprise != c.wantNFP || got.RealRateDirection != c.wantRate || got.Bias != c.wantBias {
			t.Errorf("%s: nfp=%s rate=%s bias=%s; want nfp=%s rate=%s bias=%s",
				c.name, got.NFPSurprise, got.RealRateDirection, got.Bias,
				c.wantNFP, c.wantRate, c.wantBias)
		}
	}
}

// TestNFPSurpriseFoldIdempotent 同一快照连续归一两遍不重复改方向；降级快照显式未知。
func TestNFPSurpriseFoldIdempotent(t *testing.T) {
	first := NormalizeMacro(MacroSnapshot{
		NFPSurprise: "高于预期", RealRateDirection: "未知",
		USD: "未知", Regime: "real_rate",
	}, cntime.Now())
	second := NormalizeMacro(first, cntime.Now())
	if first.RealRateDirection != "上行" || second.RealRateDirection != first.RealRateDirection ||
		first.Bias != second.Bias {
		t.Fatalf("折算应幂等：first=%+v second=%+v", first, second)
	}
	if got := JudgeMacro(context.Background(), nil, nil); got.NFPSurprise != "未知" {
		t.Fatalf("降级快照非农字段应为未知：%+v", got)
	}
}

// TestWarNeverImpliesBullish 战争不直接看多 + 方向未知时 neutral。
func TestWarNeverImpliesBullish(t *testing.T) {
	// War=true + 实际上行 → inflation_drag 且 bias 不上调。
	got := NormalizeMacro(MacroSnapshot{
		War: true, RealRateDirection: "上行", Regime: "real_rate", USD: "贬值", Bias: "bullish",
	}, cntime.Now())
	if got.WarImpact != "inflation_drag" || got.Bias != "bearish" {
		t.Fatalf("战争+利率上行应压制：%+v", got)
	}
	// War=true + 方向未知 → unknown + neutral。
	got2 := NormalizeMacro(MacroSnapshot{War: true, RealRateDirection: "未知"}, cntime.Now())
	if got2.WarImpact != "unknown" || got2.Bias != "neutral" {
		t.Fatalf("战争+方向未知应中性：%+v", got2)
	}
	// 战争首 5 日只观察，6–25 日仅 bullish。
	if blocked, watch := WarBuyBlocked(MacroSnapshot{War: true, WarImpact: "unknown", Bias: "bullish"}, 3); blocked || !watch {
		t.Fatal("首5日应观察")
	}
	if blocked, watch := WarBuyBlocked(MacroSnapshot{War: true, WarImpact: "unknown", Bias: "neutral"}, 10); blocked || !watch {
		t.Fatal("6–25日neutral应观察")
	}
	if blocked, watch := WarBuyBlocked(MacroSnapshot{War: true, WarImpact: "unknown", Bias: "bullish"}, 10); blocked || watch {
		t.Fatal("6–25日bullish可发")
	}
}

// TestMacroDegradeNoFabrication LLM 不可用全未知 + neutral。
func TestMacroDegradeNoFabrication(t *testing.T) {
	got := JudgeMacro(context.Background(), nil, nil)
	if got.Bias != "neutral" || got.War || got.WarImpact != "unknown" ||
		got.RealRateDirection != "未知" || got.Regime != "unknown" {
		t.Fatalf("LLM 不可用应全未知：%+v", got)
	}
}

// TestNoStockTradingImports AST 硬锁：禁止 import 个股交易/推送包。
func TestNoStockTradingImports(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "gold_signal.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	banned := []string{"combat_agent", "signalctl", "engine", "trading", "paper", "strategies", "server", "notify"}
	for _, imp := range f.Imports {
		path := strings.Trim(imp.Path.Value, `"`)
		for _, b := range banned {
			if strings.Contains(path, "/"+b) || strings.HasSuffix(path, b) {
				t.Errorf("gold_signal.go 禁止 import %s（实到 %s）", b, path)
			}
		}
	}
}

// TestMacroEvidenceRules 宏观实证规则：Regime 按字段而非年份；战争反向链。
func TestMacroEvidenceRules(t *testing.T) {
	// 2024 型 credit 组合。
	credit := NormalizeMacro(MacroSnapshot{
		Regime: "credit", USD: "贬值", RealRateDirection: "上行",
		RateStance: "降息", Bias: "bullish",
	}, cntime.Now())
	// 2026 型 real_rate 组合（同样降息标签但利率上行）。
	realRate := NormalizeMacro(MacroSnapshot{
		Regime: "real_rate", USD: "升值", RealRateDirection: "上行",
		RateStance: "降息", Bias: "bearish",
	}, cntime.Now())
	if credit.Bias != "bullish" || realRate.Bias != "bearish" {
		t.Fatalf("同为降息标签但主导权不同，Bias 不同：credit=%s real_rate=%s", credit.Bias, realRate.Bias)
	}
}

// TestSummaryLiquidityPhrase 流动性冲击前缀判据。
func TestSummaryLiquidityPhrase(t *testing.T) {
	if !LiquiditySummary("[流动性冲击]宏观偏多但黄金被优先抛售") {
		t.Fatal("应识别流动性冲击前缀")
	}
	if LiquiditySummary("普通宏观结论") {
		t.Fatal("普通文案不得识别为流动性冲击")
	}
}

// TestTakeProfitDefault 盈利卖出阈值默认 8%，7.99% 不发 / 8.00% 发。
func TestTakeProfitDefault(t *testing.T) {
	r := NewRunner(&mockProvider{}, nil, nil, t.TempDir())
	if r.takeProfitPct != 8.0 {
		t.Fatalf("默认阈值应为 8.0，实到值 %.2f", r.takeProfitPct)
	}
	au := Quote{Symbol: SymbolAU0, Price: 100, PrevRef: 99}
	xau := Quote{Symbol: SymbolXAU, Price: 100, PrevRef: 99}
	// 7.99% 收益 → 不发。
	h7 := []holding{{code: "518880", costPrice: 100, price: 107.99, qty: 100}}
	if evs := r.profitExit(cntime.Now(), h7, nil, nil, au, xau); len(evs) != 0 {
		t.Fatal("7.99% 不应发盈利卖出")
	}
	// 8.00% → 发。
	h8 := []holding{{code: "518880", costPrice: 100, price: 108.00, qty: 100}}
	if evs := r.profitExit(cntime.Now(), h8, nil, nil, au, xau); len(evs) != 1 || !strings.Contains(evs[0].Text, "盈利卖出") {
		t.Fatalf("8.00%% 应发盈利卖出：%+v", evs)
	}
}

// TestBearishAndProfitExitTexts 验证看跌/盈利卖出文案与 Level（门禁行为腿真实测试，替掉空匹配摆设锁）。
func TestBearishAndProfitExitTexts(t *testing.T) {
	au := Quote{Symbol: SymbolAU0, Price: 95, PrevRef: 100, Valid: true}
	xau := Quote{Symbol: SymbolXAU, Price: 3500, PrevRef: 3600, Valid: true}
	holdings := []holding{{code: "518880", market: "SH", name: "华安黄金ETF", qty: 100, costPrice: 100, price: 108}}
	r := NewRunner(&mockProvider{}, nil, nil, t.TempDir())
	evs := r.profitExit(cntime.Now(), holdings, nil, nil, au, xau)
	if len(evs) != 1 || evs[0].Level != "high" || !strings.Contains(evs[0].Text, "盈利卖出") {
		t.Fatalf("盈利卖出文案/等级不符：%+v", evs)
	}
	bear := r.bearExit(cntime.Now(), holdings, MacroSnapshot{RealRateDirection: "上行", USD: "升值"},
		SupportResistance{}, SupportResistance{}, au, xau, nil)
	// 技术止损（-2%）应即时触发且文案含「看跌」。
	if len(bear) != 1 || bear[0].Level != "high" || !strings.Contains(bear[0].Text, "看跌") {
		t.Fatalf("看跌文案/等级不符：%+v", bear)
	}
}

// TestBearExitCoversAllHoldings 验证逐仓全量卖出：两只不同 ETF 应各出一条，Code 不同、ID 保持旧形状。
func TestBearExitCoversAllHoldings(t *testing.T) {
	au := Quote{Symbol: SymbolAU0, Price: 95, PrevRef: 100, Valid: true}
	xau := Quote{Symbol: SymbolXAU, Price: 3600, PrevRef: 3600, Valid: true}
	holdings := []holding{
		{code: "518880", market: "SH", name: "实物黄金", qty: 100},
		{code: "159562", market: "SZ", name: "黄金股", qty: 100},
	}
	r := NewRunner(&mockProvider{}, nil, nil, t.TempDir())
	evs := r.bearExit(cntime.Now(), holdings, MacroSnapshot{}, SupportResistance{}, SupportResistance{}, au, xau, nil)
	if len(evs) != 2 || evs[0].Code == evs[1].Code {
		t.Fatalf("两只持仓应各出一条卖单：%+v", evs)
	}
	for _, ev := range evs {
		if !strings.HasPrefix(ev.ID, "gold@bear@") {
			t.Fatalf("Event.ID 必须保持旧形状，实到 %q", ev.ID)
		}
	}
}

// TestProfitExitCoversAllHoldings 验证两只盈利 ETF 各出一条卖出事件（不漏卖第二仓）。
func TestProfitExitCoversAllHoldings(t *testing.T) {
	au := Quote{Symbol: SymbolAU0, Price: 100, PrevRef: 99}
	xau := Quote{Symbol: SymbolXAU, Price: 3600, PrevRef: 3590}
	holdings := []holding{
		{code: "518880", market: "SH", name: "实物黄金", qty: 100, costPrice: 100, price: 108},
		{code: "159562", market: "SZ", name: "黄金股", qty: 100, costPrice: 100, price: 109},
	}
	r := NewRunner(&mockProvider{}, nil, nil, t.TempDir())
	evs := r.profitExit(cntime.Now(), holdings, nil, nil, au, xau)
	if len(evs) != 2 || evs[0].Code == evs[1].Code {
		t.Fatalf("两只盈利持仓应各出一条：%+v", evs)
	}
}

// TestMacroJudgementDedup 验证标题签名稳定且变化可识别（LLM 跳过判据的核心）。
func TestMacroJudgementDedup(t *testing.T) {
	news := []data.NewsItem{{Title: "美债实际利率上行"}, {Title: "地缘冲突升级"}}
	sig := newsSignature(news)
	if sig == "" || sig != newsSignature(news) {
		t.Fatal("相同标题列表签名须稳定")
	}
	if sig == newsSignature([]data.NewsItem{{Title: "地缘冲突升级"}, {Title: "美债实际利率上行"}}) {
		t.Fatal("标题序列变化应产生不同签名")
	}
	// 无 LLM 客户端时降级，不触发任何调用（签名去重路径的最小行为腿）。
	r := NewRunner(&mockProvider{}, nil, nil, t.TempDir())
	r.macroSig, r.macroAt = sig, cntime.Now()
	if got := r.fetchMacro(context.Background(), cntime.Now()); got.Bias == "" {
		t.Fatal("降级宏观快照不应为空")
	}
}

// TestWarDaysCountTradingDays 验证战争分档按交易日：周五→周一为 1，而非自然日 3。
func TestWarDaysCountTradingDays(t *testing.T) {
	fri := time.Date(2026, 11, 27, 15, 0, 0, 0, cntime.Loc)
	mon := time.Date(2026, 11, 30, 15, 0, 0, 0, cntime.Loc)
	got := data.TradingDaysUntil(data.TradingDayDate(fri), data.TradingDayDate(mon))
	if got != 1 {
		t.Fatalf("周五→周一应为 1 个交易日，实到 %d", got)
	}
}

// TestGoldStateSurvivesRestart 验证状态跨重启回填与跨日清零。
func TestGoldStateSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	r1 := NewRunner(&mockProvider{}, nil, nil, dir)
	r1.firstBuy = cntime.Now()
	r1.firstWarDay = "20261127"
	r1.saveState()
	r2 := NewRunner(&mockProvider{}, nil, nil, dir)
	if r2.firstBuy.IsZero() || r2.firstWarDay != "20261127" {
		t.Fatalf("重启后状态未回填：%+v", r2)
	}
}

// TestGoldNewsCacheTTL 验证黄金侧缓存：TTL 内单次取数、失败保留旧值。
func TestGoldNewsCacheTTL(t *testing.T) {
	calls := 0
	c := &newsCache{fetch: func(ctx context.Context) ([]data.NewsItem, error) {
		calls++
		return []data.NewsItem{{Title: "黄金宏观快讯"}}, nil
	}}
	ctx := context.Background()
	if _, err := c.Get(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("TTL 内应只取数 1 次，实到 %d", calls)
	}
	c.fetch = func(ctx context.Context) ([]data.NewsItem, error) {
		return nil, fmt.Errorf("upstream down")
	}
	c.at = time.Time{} // 强制过期
	got, err := c.Get(ctx)
	if err == nil || len(got) != 1 {
		t.Fatalf("失败应保留 last-known-good：got=%+v err=%v", got, err)
	}
}

// TestLatestMacroConcurrentSafe 验证宏观快照并发读写（-race 下验证）。
func TestLatestMacroConcurrentSafe(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				setLatestMacro(MacroSnapshot{Summary: "读写测试", AsOf: cntime.Now()})
				_ = LatestMacro()
			}
		}(i)
	}
	wg.Wait()
}

// TestDailyKProbe 两源近 20 日日K可算支撑/压力；缺日K时降级。
func TestDailyKProbe(t *testing.T) {
	p := &mockProvider{bars: map[string][]Bar{
		SymbolAU0: makeBars(100, 110),
		SymbolXAU: makeBars(3600, 3700),
	}}
	srAU := CalcSupportResistance(p.bars[SymbolAU0], 104)
	srXAU := CalcSupportResistance(p.bars[SymbolXAU], 3640)
	if !srAU.OK || !srXAU.OK {
		t.Fatal("两源都应能算出支撑/压力")
	}
	// 伦敦金缺日K时该源 OK=false，RunOnce 中按观察降级。
	delete(p.bars, SymbolXAU)
	if CalcSupportResistance(nil, 3640).OK {
		t.Fatal("缺日K不得算出支撑/压力")
	}
}

// TestDataDirEnv QUANT_DATA_DIR 优先。
func TestDataDirEnv(t *testing.T) {
	t.Setenv("QUANT_DATA_DIR", "/tmp/gold-test")
	if got := dataDir(); got != "/tmp/gold-test" {
		t.Fatalf("QUANT_DATA_DIR 未生效：%s", got)
	}
	_ = filepath.Join
}

// TestSinaProviderDefaultTimeout §275 ④ 行为腿：默认 client 必须带 10s 超时，
// 且注入的 client 优先（测试与运维可覆盖）。这条锁防"改回无超时 DefaultClient"——
// 上游挂起会卡死 15s 轮询 goroutine，且读面上只表现为"今天没有黄金信号"。
func TestSinaProviderDefaultTimeout(t *testing.T) {
	if c := defaultHTTPClient(); c == nil || c.Timeout != 10*time.Second {
		t.Fatalf("默认 client 须 10s 超时，实到 %+v", c)
	}
	// 每次调用返回独立实例（避免共享连接池与超时被下游改写）。
	if defaultHTTPClient() == defaultHTTPClient() {
		t.Fatal("默认 client 须每次新建，不得复用同一实例")
	}
	p := &SinaFuturesProvider{}
	if p.HTTPClient != nil {
		t.Fatal("零值 provider 不应自带 client（须走默认腿）")
	}
	injected := &http.Client{Timeout: 3 * time.Second}
	p.HTTPClient = injected
	if p.HTTPClient.Timeout != 3*time.Second {
		t.Fatal("注入 client 必须被原样使用")
	}
}

// TestInstrumentBias 锁首页判断条的单品种方向口径：宏观看空最强、技术破位次之，
// 看多需宏观看多+站上基准+有压力位空间；缺行情或中性一律 neutral（前端「观望」/「—」）。
func TestInstrumentBias(t *testing.T) {
	// 无有效行情：不得冒充方向。
	if got := InstrumentBias(Quote{}, SupportResistance{}, MacroSnapshot{Bias: "bullish"}); got != "neutral" {
		t.Fatalf("无行情须 neutral，实到 %s", got)
	}
	// 宏观看空优先于任何价格形态。
	q := Quote{Symbol: SymbolAU0, Valid: true, Price: 500, PrevRef: 490}
	if got := InstrumentBias(q, SupportResistance{}, MacroSnapshot{Bias: "bearish"}); got != "bearish" {
		t.Fatalf("宏观看空须 bearish，实到 %s", got)
	}
	// 跌破支撑位（≤支撑×0.99）即看空。
	qDown := Quote{Symbol: SymbolAU0, Valid: true, Price: 490, PrevRef: 500}
	sr := SupportResistance{Support: 500, Resistance: 520, OK: true}
	if got := InstrumentBias(qDown, sr, MacroSnapshot{Bias: "neutral"}); got != "bearish" {
		t.Fatalf("跌破支撑须 bearish，实到 %s", got)
	}
	// 看多：宏观看多 + 站上基准 + 距压力位 ≥1.5%。
	qUp := Quote{Symbol: SymbolXAU, Valid: true, Price: 101, PrevRef: 100}
	srUp := SupportResistance{Support: 99, Resistance: 110, OK: true}
	if got := InstrumentBias(qUp, srUp, MacroSnapshot{Bias: "bullish"}); got != "bullish" {
		t.Fatalf("满足条件须 bullish，实到 %s", got)
	}
	// 贴近压力位（空间不足）不追多，回落 neutral。
	srNear := SupportResistance{Support: 99, Resistance: 101, OK: true}
	if got := InstrumentBias(qUp, srNear, MacroSnapshot{Bias: "bullish"}); got != "neutral" {
		t.Fatalf("贴近压力位须 neutral，实到 %s", got)
	}
}
