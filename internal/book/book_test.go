package book

import (
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/assetclass"
	"quant-trading-v2/internal/cntime"
)

// day 固定夹具日：键里的日历必须由 Book 统一格式化（不允许调用点各自 Format）。
var day = time.Date(2026, 12, 2, 10, 30, 0, 0, time.Local)

// TestKeyForGolden §288 ⑥：三个 ns 的产物串 golden 对照（与今天在跑的键逐字相同）。
// buy/sell 用裸码 + 紧凑日；t0 带市场后缀 + seq —— 形态差异是既有事实，单点化不统一它。
func TestKeyForGolden(t *testing.T) {
	cases := []struct {
		ns    Namespace
		code  string
		label string
		seq   int
		want  string
	}{
		{NsBuy, "600000.SH", "dragon", 0, "buy:600000:dragon:20261202"},
		{NsBuy, "518880.SH", "fac_176", 0, "buy:518880:fac_176:20261202"},
		{NsSell, "300750.SZ", "tp", 0, "sell:300750:tp:20261202"},
		{NsSell, "600000", "tt", 0, "sell:600000:tt:20261202"},
		{NsT0, "600000.SH", "buy", 3, "t0:600000.SH:buy:20261202:3"},
	}
	for _, c := range cases {
		if got := KeyFor(c.ns, c.code, c.label, day, c.seq); got != c.want {
			t.Fatalf("KeyFor(%s,%s,%s,%d)=%q 应为 %q", c.ns, c.code, c.label, c.seq, got, c.want)
		}
	}
}

// TestKeyForFailClosed 未知 ns / 空码 / t0 缺 seq ⇒ 空串（调用点必须据此拒单）。
func TestKeyForFailClosed(t *testing.T) {
	bad := []struct {
		ns   Namespace
		code string
		seq  int
	}{
		{Namespace("reduce"), "600000.SH", 0},
		{NsBuy, "", 0},
		{NsT0, "600000.SH", 0},
		{NsT0, "", 1},
	}
	for _, c := range bad {
		if got := KeyFor(c.ns, c.code, "x", day, c.seq); got != "" {
			t.Fatalf("KeyFor(%s,%q,%d)=%q 应为空串", c.ns, c.code, c.seq, got)
		}
	}
}

// TestRealBookForwards 已接线的腿确实转发到钩子（B2 只要求"转发"，不要求任何计算）。
func TestRealBookForwards(t *testing.T) {
	snapCalled, applyCalled, planCalled, sellCalled := false, false, false, false
	roomCalled, poolCalled, allowCalled := false, false, false
	b := NewRealBook(Hooks{
		SnapshotFn: func() ([]Position, error) {
			snapCalled = true
			return []Position{{Code: "600000.SH", Qty: 100, AssetClass: assetclass.ClassAShare}}, nil
		},
		ApplyFn: func(f Fill) error {
			applyCalled = true
			if f.Code != "600000.SH" || f.Qty != 100 {
				t.Fatalf("成交转发失真: %+v", f)
			}
			return nil
		},
		PlanFn: func(in []Intent) ([]OrderPlan, error) {
			planCalled = true
			if len(in) != 1 || in[0].Source != "gold_etf" {
				t.Fatalf("意图转发失真: %+v", in)
			}
			return []OrderPlan{{Code: "518880.SH", Qty: 100}}, nil
		},
		SellableFn: func(code string, want int) (int, string) {
			sellCalled = true
			return 50, "T+1 减量"
		},
		TargetRoomFn: func() (float64, error) { roomCalled = true; return 12345, nil },
		TPoolRoomFn:  func() (float64, error) { poolCalled = true; return 6789, nil },
		AllowedAssetFn: func() map[string]bool {
			allowCalled = true
			return map[string]bool{assetclass.ClassAShare: true, assetclass.ClassGoldETF: true}
		},
	})
	pos, err := b.Snapshot()
	if err != nil || len(pos) != 1 || !snapCalled {
		t.Fatalf("Snapshot 未转发: err=%v pos=%+v", err, pos)
	}
	if err := b.Apply(Fill{Code: "600000.SH", Qty: 100}); err != nil || !applyCalled {
		t.Fatalf("Apply 未转发: err=%v", err)
	}
	if plans, err := b.PlanOrders([]Intent{{Source: "gold_etf", Code: "518880.SH"}}); err != nil || len(plans) != 1 || !planCalled {
		t.Fatalf("PlanOrders 未转发: err=%v plans=%+v", err, plans)
	}
	if q, reason := b.Sellable("600000.SH", 100); q != 50 || reason != "T+1 减量" || !sellCalled {
		t.Fatalf("Sellable 未转发: %d %q", q, reason)
	}
	if room, err := b.TargetRoom(); room != 12345 || err != nil || !roomCalled {
		t.Fatalf("TargetRoom 未转发: %v %v", room, err)
	}
	if pool, err := b.TPoolRoom(); pool != 6789 || err != nil || !poolCalled {
		t.Fatalf("TPoolRoom 未转发: %v %v", pool, err)
	}
	if allowed := b.AllowedAssets(); !allowed[assetclass.ClassGoldETF] || !allowCalled {
		t.Fatalf("AllowedAssets 未转发: %+v", allowed)
	}
}

// TestRealBookNotWired §288 ⑧ 的前置：未接线的腿必须 fail-closed（返回 ErrNotWired），
// 绝不能用 0 冒充"没有额度"——那会把一次重构变成一次悄悄放开所有帽子。
func TestRealBookNotWired(t *testing.T) {
	b := NewRealBook(Hooks{})
	if _, err := b.Snapshot(); !errors.Is(err, ErrNotWired) {
		t.Fatalf("Snapshot 应 ErrNotWired，实得 %v", err)
	}
	if err := b.Apply(Fill{}); !errors.Is(err, ErrNotWired) {
		t.Fatalf("Apply 应 ErrNotWired，实得 %v", err)
	}
	if _, err := b.PlanOrders(nil); !errors.Is(err, ErrNotWired) {
		t.Fatalf("PlanOrders 应 ErrNotWired，实得 %v", err)
	}
	if q, reason := b.Sellable("600000.SH", 100); q != 0 || reason == "" {
		t.Fatalf("Sellable 未接线时应返回 (0, 原因)，实得 (%d,%q)", q, reason)
	}
	if _, err := b.TargetRoom(); !errors.Is(err, ErrNotWired) {
		t.Fatalf("TargetRoom 应 ErrNotWired，实得 %v", err)
	}
	if _, err := b.TPoolRoom(); !errors.Is(err, ErrNotWired) {
		t.Fatalf("TPoolRoom 应 ErrNotWired，实得 %v", err)
	}
	// 资产准入未接线 ⇒ 出厂集合（只有 A 股）。空集合会让既有 A 股买卖被结构性拒绝。
	allowed := b.AllowedAssets()
	if len(allowed) != 1 || !allowed[assetclass.ClassAShare] {
		t.Fatalf("AllowedAssets 出厂集合应为仅 a_share，实得 %+v", allowed)
	}
	if allowed[assetclass.ClassGoldETF] {
		t.Fatal("黄金不应在出厂准入集合里（§290 ⑫ 双控）")
	}
}

// TestBookInterfaceCompleteness §288 ①：接口方法齐（少一条就编不过，这枚锁防止"改接口忘记实现"）。
func TestBookInterfaceCompleteness(t *testing.T) {
	var _ Book = (*RealBook)(nil)
}

// TestKeyForDayGolden 两种日尺都必须逐字复现**既有键**（B6 的验收口径）。
//
// 仓里同时存在紧凑（引擎买入 / 纸面 t0）与横线（回报回填的卖出）两种日尺；
// 单点化只收"拼接"，不收"归一"——归一了就会改掉已发出委托的键，当日幂等当场断。
func TestKeyForDayGolden(t *testing.T) {
	cases := []struct {
		ns          Namespace
		code, label string
		day         string
		seq         int
		want        string
	}{
		{NsBuy, "600000.SH", "dragon", "20261202", 0, "buy:600000.SH:dragon:20261202"},
		{NsBuy, "600000.SH", "fac_172", "20261202", 0, "buy:600000.SH:fac_172:20261202"},
		{NsSell, "600000.SH", "tp", "2026-12-02", 0, "sell:600000.SH:tp:2026-12-02"},
		{NsSell, "518880.SH", "tt", "20261202", 0, "sell:518880.SH:tt:20261202"},
		{NsT0, "600000.SH", "buy_first", "20261202", 3, "t0:600000.SH:buy_first:20261202:3"},
	}
	for _, c := range cases {
		if got := KeyForDay(c.ns, c.code, c.label, c.day, c.seq); got != c.want {
			t.Fatalf("KeyForDay(%s,%s,%s,%s,%d)=%q want %q",
				c.ns, c.code, c.label, c.day, c.seq, got, c.want)
		}
	}
	// 空日 / 空码 / 非法 seq 一律空串：调用点必须显式判空拒绝下单（空键＝每次都新单）。
	if got := KeyForDay(NsBuy, "600000.SH", "dragon", "", 0); got != "" {
		t.Fatalf("空日应返回空串, got %q", got)
	}
	if got := KeyForDay(NsBuy, "", "dragon", "20261202", 0); got != "" {
		t.Fatalf("空码应返回空串, got %q", got)
	}
	if got := KeyForDay(NsT0, "600000.SH", "buy_first", "20261202", 0); got != "" {
		t.Fatalf("t0 缺 seq 应返回空串, got %q", got)
	}
}

// TestKeyForTimeMatchesDayForm 时间版（裸码归一）与原文版（逐字保留）各管一种既有形态。
func TestKeyForTimeMatchesDayForm(t *testing.T) {
	at := time.Date(2026, 12, 2, 10, 30, 0, 0, cntime.Loc)
	if got, want := KeyFor(NsBuy, "600000.SH", "dragon", at, 0),
		"buy:600000:dragon:20261202"; got != want {
		t.Fatalf("KeyFor=%q want %q（引擎买入键是裸码+紧凑日）", got, want)
	}
	if got, want := KeyForDay(NsBuy, "600000", "dragon", "20261202", 0),
		"buy:600000:dragon:20261202"; got != want {
		t.Fatalf("KeyForDay(裸码)=%q want %q", got, want)
	}
	// 回报回填传完整 TS 码，原文版必须逐字保留（两支 server 用例盯这条）。
	if got, want := KeyForDay(NsBuy, "600519.SH", "factor_composite", "2026-11-13", 0),
		"buy:600519.SH:factor_composite:2026-11-13"; got != want {
		t.Fatalf("KeyForDay(全码)=%q want %q", got, want)
	}
}

// TestAllowedAssetsOf 账户级资产准入集合（B9）。
// A 股恒真；黄金只有"账号开关 ∧ 平台白名单"都成立才进集合；未登记的类别一律不进（fail-closed）。
func TestAllowedAssetsOf(t *testing.T) {
	a := AllowedAssetsOf(false)
	if !a[assetclass.ClassAShare] {
		t.Fatal("A 股必须恒在集合里")
	}
	if a[assetclass.ClassGoldETF] {
		t.Fatal("默认不许黄金实盘（§274 的三道闸对所有人仍生效）")
	}
	g := AllowedAssetsOf(true)
	if !g[assetclass.ClassGoldETF] {
		t.Fatal("账号+平台都批准后黄金必须进集合")
	}
}

// TestArbitrateIntents 多 source 统一限额（B7）：
//   - 两路信号同时要钱时，总额不超 room；
//   - 削减要写进 Reason（读面能回答"为什么只买了这点"）；
//   - 不足一手不生成零股委托；
//   - 卖出不占 room（退出不该被额度挡）。
func TestArbitrateIntents(t *testing.T) {
	px := func(code string) float64 { return 10 }
	intents := []Intent{
		{Source: "a_share", Code: "600000.SH", Side: "买入", Amount: 30000, Strategy: "dragon"},
		{Source: "gold_etf", Code: "518880.SH", Side: "买入", Amount: 30000, Strategy: "gold"},
		{Source: "a_share", Code: "600001.SH", Side: "卖出", Qty: 500},
	}
	plans := ArbitrateIntents(intents, 40000, px, nil)
	var buys, sells int
	total := 0.0
	for _, p := range plans {
		if p.Side == "买入" {
			buys++
			total += float64(p.Qty) * p.Price
			if p.Code == "518880.SH" && p.Reason != "room_clipped" {
				t.Fatalf("第二路必须被削减并写明原因：%+v", p)
			}
		} else {
			sells++
		}
	}
	if buys != 2 || sells != 1 {
		t.Fatalf("plans=%+v want 2 buys + 1 sell", plans)
	}
	if total > 40000+1e-6 {
		t.Fatalf("总额 %.2f 超过 room 40000（多 source 仲裁失效）", total)
	}

	// 不足一手：room 只够 50 股 ⇒ 该笔不出现（零股委托必被柜台打回）。
	if got := ArbitrateIntents([]Intent{{Source: "x", Code: "600000.SH", Side: "买入", Amount: 500}}, 500, px, nil); len(got) != 0 {
		t.Fatalf("不足一手不该生成委托：%+v", got)
	}
	// 缺价：返回一条 Qty=0 + 原因（不静默当成"没有信号"）。
	got := ArbitrateIntents([]Intent{{Source: "x", Code: "600000.SH", Side: "买入", Amount: 10000}}, 10000,
		func(string) float64 { return 0 }, nil)
	if len(got) != 1 || got[0].Reason != "no_price_or_amount" {
		t.Fatalf("缺价必须留下可判读的计划：%+v", got)
	}
}

// TestTPoolRoomOfFinalFormula owner 18:1x/18:58 最终公式的 golden（带天花板 + 分支 + T 净额）。
func TestTPoolRoomOfFinalFormula(t *testing.T) {
	cases := []struct {
		name string
		in   TPoolInput
		want float64
	}{
		{"bear 稳态", TPoolInput{Total: 100, Ceiling: 1, MS: 0.6, TM: 1, Ramp: 1}, 40},
		{"bull 顶穿分支", TPoolInput{Total: 100, Ceiling: 1, MS: 0.6, TM: 1, Ramp: 1.15}, 31},
		{"顶穿归零", TPoolInput{Total: 100, Ceiling: 1, MS: 0.9, TM: 1, Ramp: 1.15}, 0},
		{"反T缩池", TPoolInput{Total: 100, Ceiling: 1, MS: 0.6, TM: 1, Ramp: 1, SellLeg: 10}, 30},
		{"正T不虚增", TPoolInput{Total: 100, Ceiling: 1, MS: 0.6, TM: 1, Ramp: 1, BuyLeg: 10}, 40},
		{"盲区带天花板", TPoolInput{Total: 100, Ceiling: 0.5, MS: 0.8, TM: 1, Ramp: 1}, 50},
		{"缺键归一", TPoolInput{Total: 100, Ceiling: 0, MS: 0.6, TM: 0, Ramp: 0}, 40},
	}
	for _, c := range cases {
		if got := TPoolRoomOf(c.in); math.Abs(got-c.want) > 1e-9 {
			t.Fatalf("%s: TPoolRoomOf=%v want %v", c.name, got, c.want)
		}
	}
}

// TestTPoolRoomOfGoldenWithStratNetAndLegs 非平凡 golden：
// D=A×min(MS×TM,Ceiling)、S=D×ramp−BuyLeg+SellLeg、pool=A−max(D,S,StratNet)，负值归 0。
func TestTPoolRoomOfGoldenWithStratNetAndLegs(t *testing.T) {
	cases := []struct {
		name string
		in   TPoolInput
		want float64
	}{
		{
			"D 封顶/S 被买腿压/StratNet 主导",
			TPoolInput{Total: 100000, Ceiling: 0.8, MS: 0.6, TM: 1.0, Ramp: 1.0,
				BuyLeg: 0, SellLeg: 0, StratNet: 70000},
			// D=60000, S=60000, max=70000 → pool=30000
			30000,
		},
		{
			"买腿不进 S 时仍压在 D 以下",
			TPoolInput{Total: 100000, Ceiling: 1.0, MS: 0.6, TM: 1.0, Ramp: 1.0,
				BuyLeg: 5000, SellLeg: 0, StratNet: 55000},
			// D=60000, S=55000, max=60000 → pool=40000
			40000,
		},
		{
			"反 T 卖腿回加 S 并在 ramp>1 时顶穿 D",
			TPoolInput{Total: 100000, Ceiling: 1.0, MS: 0.6, TM: 1.0, Ramp: 1.15,
				BuyLeg: 0, SellLeg: 10000, StratNet: 60000},
			// D=60000, S=69000+10000=79000, max=79000 → pool=21000
			21000,
		},
		{
			"TM 乘在 MS 上且天花板参与 min",
			TPoolInput{Total: 200000, Ceiling: 0.5, MS: 0.8, TM: 0.9, Ramp: 1.0},
			// D=200000*min(0.72,0.5)=100000 → pool=100000
			100000,
		},
		{
			"pool 负数归零",
			TPoolInput{Total: 100000, Ceiling: 1.0, MS: 0.9, TM: 1.0, Ramp: 1.0, StratNet: 150000},
			0,
		},
		{
			"S 负值归零（买腿大于 D×ramp）",
			TPoolInput{Total: 100000, Ceiling: 1.0, MS: 0.6, TM: 1.0, Ramp: 1.0,
				BuyLeg: 90000, SellLeg: 0},
			// S=max(0,60000-90000)=0 < D → 仍取 D，pool=40000
			40000,
		},
	}
	for _, c := range cases {
		if got := TPoolRoomOf(c.in); math.Abs(got-c.want) > 1e-9 {
			t.Fatalf("%s: TPoolRoomOf=%v want %v", c.name, got, c.want)
		}
	}
}

// TestTPoolRoomOfBoundaries 边界异常值：Total 非正/NaN/Inf → 0；Ceiling 越界→1.0；
// TM/Ramp 非法→1.0；MS 负/NaN/Inf→0。
func TestTPoolRoomOfBoundaries(t *testing.T) {
	nan := math.NaN()
	inf := math.Inf(1)
	for _, in := range []TPoolInput{
		{Total: 0, MS: 0.6}, {Total: -1, MS: 0.6},
		{Total: nan, MS: 0.6}, {Total: inf, MS: 0.6},
	} {
		if got := TPoolRoomOf(in); got != 0 {
			t.Fatalf("Total 异常应回 0, in=%+v got=%v", in, got)
		}
	}
	// Ceiling <=0 / >1 / NaN → 1.0
	for _, c := range []float64{0, -0.2, 1.5, nan} {
		got := TPoolRoomOf(TPoolInput{Total: 100, Ceiling: c, MS: 0.6, TM: 1, Ramp: 1})
		if math.Abs(got-40) > 1e-9 {
			t.Fatalf("Ceiling=%v 应归一 1.0, got=%v", c, got)
		}
	}
	// TM/Ramp 非正/NaN/Inf → 1.0
	for _, v := range []float64{0, -1, nan, inf} {
		gotTM := TPoolRoomOf(TPoolInput{Total: 100, Ceiling: 1, MS: 0.6, TM: v, Ramp: 1})
		if math.Abs(gotTM-40) > 1e-9 {
			t.Fatalf("TM=%v 应归一 1.0, got=%v", v, gotTM)
		}
		gotRamp := TPoolRoomOf(TPoolInput{Total: 100, Ceiling: 1, MS: 0.5, TM: 1, Ramp: v})
		if math.Abs(gotRamp-50) > 1e-9 {
			t.Fatalf("Ramp=%v 应归一 1.0, got=%v", v, gotRamp)
		}
	}
	// MS 负/NaN/Inf → 0（当作无 T 空间值得 0? 代码把 ms 设 0，则 D=0，S=0，pool=Total）
	// 注意：代码对 ms 的异常回退为 0（不是 1.0），池取 A−max(0,0)=A；锁住这一既有行为。
	for _, v := range []float64{-0.3, nan, inf} {
		got := TPoolRoomOf(TPoolInput{Total: 100, Ceiling: 1, MS: v, TM: 1, Ramp: 1})
		if math.Abs(got-100) > 1e-9 {
			t.Fatalf("MS=%v 应回退 0, got=%v", v, got)
		}
	}
}

// TestTPoolInputPureMarketFactorOnly MS 入参是纯市场因子：结构体不得携带任何账户/回撤字段，
// 因此账户回撤变化在类型层面就不可能进入 T 池。
func TestTPoolInputPureMarketFactorOnly(t *testing.T) {
	ty := reflect.TypeOf(TPoolInput{})
	fields := map[string]bool{}
	for i := 0; i < ty.NumField(); i++ {
		name := ty.Field(i).Name
		fields[name] = true
		lower := strings.ToLower(name)
		if strings.Contains(lower, "drawdown") || strings.Contains(lower, "account") || strings.Contains(lower, "equity") {
			t.Fatalf("TPoolInput 不得含账户/回撤字段: %s", name)
		}
	}
	for _, w := range []string{"Total", "Ceiling", "MS", "TM", "Ramp", "BuyLeg", "SellLeg", "StratNet"} {
		if !fields[w] {
			t.Fatalf("TPoolInput 缺字段 %s", w)
		}
	}
	// MS=纯市场因子 0.6 与"有效 market_scale 0.3"构建出的池不同；
	// 账户回撤对 T 池零影响（同一 MS 下不同回撤读数根本无法传入）。
	pure := TPoolRoomOf(TPoolInput{Total: 100, Ceiling: 1, MS: 0.6, TM: 1, Ramp: 1})
	eff := TPoolRoomOf(TPoolInput{Total: 100, Ceiling: 1, MS: 0.3, TM: 1, Ramp: 1})
	if math.Abs(pure-40) > 1e-9 || math.Abs(eff-70) > 1e-9 {
		t.Fatalf("pure(MF=0.6)=%v eff(MS=0.3)=%v", pure, eff)
	}
}
