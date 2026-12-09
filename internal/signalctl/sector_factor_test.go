// sector_factor_test.go — §SECTOR-FACTOR 板块四象限强度因子的纯函数与注入锁（2026-12-08）。
//
// 这组用例守住三件事，它们都不会报错、只会静默错：
//  1. 开关关 / 缺数 ⇒ **弃权（0）**，不是中性（1.0）——两者混了之后"有几个因子在参与"就不可读；
//  2. latent 的真中性（delta=0 → 因子 1.0）与"没有读数"（无键 → 0）必须分得开；
//  3. P2 observe 只取读数、绝不进组（enabled=false 时 StockScale 逐位不变），
//     否则"灰度观察"第一天就偷偷改了单笔金额。
//
// English: §SECTOR-FACTOR factor locks — abstention vs true-neutral, the discrete-state-only
// mapping, and the observe-only path that must never move StockScale.
package signalctl

import (
	"math"
	"testing"

	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
)

// sectorOnRegime 基准 regime + 板块因子真开（enabled=true、amp 走出厂 0.30）。
// English: baseline regime with the sector factor genuinely enabled (factory amp 0.30).
func sectorOnRegime() Regime {
	r := baseRegime()
	r.SizeCfg.SectorFactorEnabled = boolPtr(true)
	return r
}

// sectorObserveRegime 基准 regime + 板因子关、observe 开（P2 形态）。
// English: baseline regime with the factor off but observe-only on (the P2 shape).
func sectorObserveRegime() Regime {
	r := baseRegime()
	r.SizeCfg.SectorFactorEnabled = boolPtr(false)
	r.SizeCfg.SectorFactorObserve = boolPtr(true)
	return r
}

// sectorOffRegime 基准 regime + 板因子**显式关**、observe 也关（"两开关全关"的唯一表达）。
// 出厂是开（nil=开），所以"全关"不能靠"键不写"——那反而是开。baseRegime 的稀疏配置
// 在出厂翻成开之后已经代表"开"，任何"关"的断言都必须显式写 false，否则测的是反的那一档。
// English: the only way to express "both switches off" once nil means on.
func sectorOffRegime() Regime {
	r := baseRegime()
	r.SizeCfg.SectorFactorEnabled = boolPtr(false)
	r.SizeCfg.SectorFactorObserve = boolPtr(false)
	return r
}

// sectorSig 给基准信号装上板块四象限 delta。
// English: baseline signal carrying the sector-quadrant delta.
func sectorSig(d float64) combat_agent.Signal {
	s := baseSig()
	s.Meta = map[string]float64{MetaSectorQuadrantDelta: d}
	return s
}

// TestSectorFactorAbstainsWhenDisabled #1：显式 false ⇒ 0（即使 Meta 有读数）。
// 出厂是开（nil=开，owner 2026-12-09），所以"关"只能用显式 false 表达——这条同时
// 证明账号级退路仍然有效，不会因为出厂翻成开就再也关不掉。
func TestSectorFactorAbstainsWhenDisabled(t *testing.T) {
	off := false
	cfg := config.SizingConfig{SectorFactorEnabled: &off}
	if got := sectorFactor(sectorSig(1.0), cfg); got != 0 {
		t.Fatalf("显式 false 应弃权 0，got %v", got)
	}
	// nil 是出厂开（反证：开关没被写成"永远关"）。
	if got := sectorFactor(sectorSig(1.0), config.SizingConfig{}); got == 0 {
		t.Fatal("nil 应为出厂开（1.30），不得弃权")
	}
}

// TestSectorFactorAbstainsWhenMetaMissing #2：Meta 无键 ⇒ 0（不把"不知道"写成中性）。
func TestSectorFactorAbstainsWhenMetaMissing(t *testing.T) {
	r := sectorOnRegime()
	if got := sectorFactor(baseSig(), r.SizeCfg); got != 0 {
		t.Fatalf("无 Meta 应弃权 0，got %v", got)
	}
	// NaN 同义弃权。
	if got := sectorFactor(sectorSig(math.NaN()), r.SizeCfg); got != 0 {
		t.Fatalf("NaN 应弃权 0，got %v", got)
	}
}

// TestSectorFactorMapping #3：四档逐值（latent 是真中性 1.0，不是弃权）。
func TestSectorFactorMapping(t *testing.T) {
	cfg := sectorOnRegime().SizeCfg
	cases := []struct {
		state string
		delta float64
		want  float64
	}{
		{"offense", 1.0, 1.30},
		{"overheat", 0.3, 1.09},
		{"latent", 0.0, 1.0},
		{"retreat", -1.0, 0.70},
	}
	for _, c := range cases {
		d, ok := SectorQuadrantDeltaOf(c.state)
		if !ok || math.Abs(d-c.delta) > 1e-9 {
			t.Fatalf("%s 的 delta 应为 %v，got (%v,%v)", c.state, c.delta, d, ok)
		}
		if got := sectorFactor(sectorSig(d), cfg); math.Abs(got-c.want) > 1e-9 {
			t.Fatalf("%s 因子应为 %v，got %v", c.state, c.want, got)
		}
	}
	// latent 必须与弃权不同：1.0 vs 0。
	if sectorFactor(sectorSig(0), cfg) == 0 {
		t.Fatal("latent 是真中性（1.0），不得与弃权（0）混同")
	}
}

// TestSectorFactorUnknownStateAbstains #4：空 / 未知 state 一律弃权（不认识就不猜）。
func TestSectorFactorUnknownStateAbstains(t *testing.T) {
	for _, s := range []string{"", "bogus", "OFFENSE"} {
		if d, ok := SectorQuadrantDeltaOf(s); ok || d != 0 {
			t.Fatalf("未知 state %q 应 (0,false)，got (%v,%v)", s, d, ok)
		}
	}
	// 没被认识的 state 就不会有 delta 进 Meta ⇒ 因子弃权。
	if got := sectorFactor(baseSig(), sectorOnRegime().SizeCfg); got != 0 {
		t.Fatalf("未知 state 应弃权，got %v", got)
	}
}

// TestSectorFactorAmpClamp #5：0.0 / 0.01 / 3.0 → 0.30 / 0.05 / 0.50（读侧硬夹）。
func TestSectorFactorAmpClamp(t *testing.T) {
	cases := []struct{ in, wantAmp float64 }{
		{0.0, 0.30},  // ≤0 ⇒ 出厂兜底
		{0.01, 0.05}, // 低于下限 ⇒ 夹到 0.05
		{3.0, 0.50},  // 高于上限 ⇒ 夹到 0.50
	}
	for _, c := range cases {
		cfg := config.SizingConfig{SectorFactorAmp: &c.in}
		if got := cfg.SectorFactorAmpOf(); math.Abs(got-c.wantAmp) > 1e-12 {
			t.Fatalf("amp=%v 应读成 %v，got %v", c.in, c.wantAmp, got)
		}
	}
	// offense 下三档的实际因子值。
	for _, c := range []struct{ in, want float64 }{{0.0, 1.30}, {0.01, 1.05}, {3.0, 1.50}} {
		cfg := config.SizingConfig{SectorFactorEnabled: boolPtr(true), SectorFactorAmp: &c.in}
		if got := sectorFactor(sectorSig(1.0), cfg); math.Abs(got-c.want) > 1e-9 {
			t.Fatalf("amp=%v offense 因子应 %v，got %v", c.in, c.want, got)
		}
	}
}

// TestSectorFactorDoesNotTouchMarketScale #6：板块只进个股组，MarketScale 逐位相等。
func TestSectorFactorDoesNotTouchMarketScale(t *testing.T) {
	r := sectorOnRegime()
	base := ComputeSizing(r, baseSig())
	withSector := ComputeSizing(r, sectorSig(1.0))
	if base.MarketScale != withSector.MarketScale {
		t.Fatalf("板块因子不得改 MarketScale：base=%v sector=%v", base.MarketScale, withSector.MarketScale)
	}
	if withSector.StockScale <= base.StockScale {
		t.Fatalf("offense 应抬高 StockScale：base=%v sector=%v", base.StockScale, withSector.StockScale)
	}
}

// TestSectorFactorAllAbstainIsNeutral #7：六项个股因子全弃权 + 板块弃权 ⇒ StockScale==1.0。
func TestSectorFactorAllAbstainIsNeutral(t *testing.T) {
	res := ComputeSizing(sectorOnRegime(), baseSig())
	if res.StockScale != 1.0 {
		t.Fatalf("全弃权应中性 1.0，got %v（reasons=%v）", res.StockScale, res.Reasons)
	}
	if res.SectorFactor != 0 || res.SectorState != "" {
		t.Fatalf("板块弃权时读数为零值，got factor=%v state=%q", res.SectorFactor, res.SectorState)
	}
}

// TestSectorFactorMixLowersStockScale #8：retreat 下 StockScale<1.0 且不低于 stock 组地板。
func TestSectorFactorMixLowersStockScale(t *testing.T) {
	r := sectorOnRegime()
	res := ComputeSizing(r, sectorSig(-1.0))
	if !(res.StockScale < 1.0) {
		t.Fatalf("retreat 应压低 StockScale，got %v", res.StockScale)
	}
	floor := r.SizeCfg.GroupFloor("stock")
	if res.StockScale < floor-1e-12 {
		t.Fatalf("StockScale %v 不得低于 stock 组地板 %v", res.StockScale, floor)
	}
}

// TestWithDefaultsKeepsSectorFactorSwitchSparse #9（最重要）：WithDefaults 只补幅度、绝不补开关。
// 出厂是开（nil=开），所以"没写键"读出来是 true，但 WithDefaults 不许把开关物化进配置：
// 一旦物化，"继承出厂"与"显式开"就分不开，账号显式写下的 false 也会被盖回去。
func TestWithDefaultsKeepsSectorFactorSwitchSparse(t *testing.T) {
	got := config.SizingConfig{}.WithDefaults()
	if !got.SectorFactorOn() {
		t.Fatal("nil 应读作出厂开（owner 2026-12-09）")
	}
	if got.SectorFactorEnabled != nil {
		t.Fatal("WithDefaults 不得把 SectorFactorEnabled 物化（稀疏语义）")
	}
	if amp := got.SectorFactorAmpOf(); math.Abs(amp-0.30) > 1e-12 {
		t.Fatalf("幅度应补成出厂 0.30，got %v", amp)
	}
	// 显式 false 原样保留（账号级退路）。
	off := false
	c := config.SizingConfig{SectorFactorEnabled: &off}.WithDefaults()
	if c.SectorFactorOn() {
		t.Fatal("显式 false 被 WithDefaults 翻成 true")
	}
	// 显式 true 原样保留（反证：WithDefaults 并非"永远关"）。
	on := true
	c = config.SizingConfig{SectorFactorEnabled: &on}.WithDefaults()
	if !c.SectorFactorOn() {
		t.Fatal("显式 true 被 WithDefaults 抹掉")
	}
}

// TestSectorQuadrantDeltaInjectionDoesNotOverwrite #10：已有键不覆盖、原 sig 不污染、NaN 不注入。
func TestSectorQuadrantDeltaInjectionDoesNotOverwrite(t *testing.T) {
	orig := combat_agent.Signal{}
	got := withMetaDelta(orig, MetaSectorQuadrantDelta, 0.5)
	if got.Meta[MetaSectorQuadrantDelta] != 0.5 {
		t.Fatalf("应写入板块 delta，got %+v", got.Meta)
	}
	if orig.Meta != nil {
		t.Fatal("原 sig.Meta 不得被污染（拷贝语义）")
	}
	// 已有键不覆盖（逐票显式值优先）。
	existing := sectorSig(1.0)
	got = withMetaDelta(existing, MetaSectorQuadrantDelta, -1.0)
	if got.Meta[MetaSectorQuadrantDelta] != 1.0 {
		t.Fatalf("已有键不得覆盖，got %v", got.Meta[MetaSectorQuadrantDelta])
	}
	// 注入走 Controller 时同样不覆盖：缝返回 retreat，但 Meta 已有 offense ⇒ 读数仍是 offense。
	c := New()
	c.SetSectorQuadrantDeltaFn(func(string) (float64, bool) { return -1.0, true })
	d := Decision{}
	c.applySizing(&d, sectorSig(1.0), Policy{Regime: sectorOnRegime()})
	if d.SectorState != "offense" {
		t.Fatalf("已有 offense 不应被缝的 retreat 覆盖，got %q", d.SectorState)
	}
}

// TestSectorFactorObserveDoesNotTouchStockScale #13（P2 核心负锁）：
// enabled=false 下 observe 开/关的 Scale 与 StockScale 逐位相同，observe 只带出读数。
func TestSectorFactorObserveDoesNotTouchStockScale(t *testing.T) {
	sig := sectorSig(1.0)
	off := ComputeSizing(sectorOffRegime(), sig)
	obs := ComputeSizing(sectorObserveRegime(), sig)
	if off.Scale != obs.Scale || off.StockScale != obs.StockScale || off.MarketScale != obs.MarketScale {
		t.Fatalf("observe 不得改金额：off=(%v,%v,%v) obs=(%v,%v,%v)",
			off.Scale, off.StockScale, off.MarketScale, obs.Scale, obs.StockScale, obs.MarketScale)
	}
	if obs.SectorFactor == 0 || obs.SectorState != "offense" || !obs.SectorObserve {
		t.Fatalf("observe 应带出读数，got factor=%v state=%q observe=%v",
			obs.SectorFactor, obs.SectorState, obs.SectorObserve)
	}
	if off.SectorObserve || off.SectorFactor != 0 {
		t.Fatalf("observe 关时不应有读数，got factor=%v observe=%v", off.SectorFactor, off.SectorObserve)
	}
	// 生产形态下开关全关时 Meta 根本不会被注入，所以 state 也是空（这里的 sig 是手工带键，
	// 只用来证明"读量表不跟开关"，不能拿它当"开关关还有读数"的证据）。
	if got := ComputeSizing(sectorOffRegime(), baseSig()); got.SectorState != "" || got.SectorFactor != 0 {
		t.Fatalf("无 Meta + 开关全关应零读数，got %+v", got)
	}
	// 出厂开（nil）下同样的空 Meta 仍必须弃权：没有读数 ≠ 中性，出厂翻开也不能改这条。
	if got := ComputeSizing(baseRegime(), baseSig()); got.SectorState != "" || got.SectorFactor != 0 {
		t.Fatalf("无 Meta + 出厂开（nil）也应零读数，got %+v", got)
	}
}

// TestSectorStateOfDeltaReverse #16：1.0/0.3/0/-1.0 与 0.5/NaN 的反查。
func TestSectorStateOfDeltaReverse(t *testing.T) {
	cases := []struct {
		d    float64
		want string
		ok   bool
	}{
		{1.0, "offense", true},
		{0.3, "overheat", true},
		{0.0, "latent", true},
		{-1.0, "retreat", true},
		{0.5, "", false},
		{math.NaN(), "", false},
	}
	for _, c := range cases {
		got, ok := SectorStateOfDelta(c.d)
		if got != c.want || ok != c.ok {
			t.Fatalf("delta=%v 反查应 (%q,%v)，got (%q,%v)", c.d, c.want, c.ok, got, ok)
		}
	}
}

// TestSectorFactorRawIgnoresSwitch #17：raw 不看开关（observe 能读到数的前提）。
// 注意"关"只能写显式 false：出厂是开（nil=开），拿空配置当"关"会测到反的那一档。
func TestSectorFactorRawIgnoresSwitch(t *testing.T) {
	off := false
	cfg := config.SizingConfig{SectorFactorEnabled: &off} // 显式关、amp 走 0.30
	if got := sectorFactor(sectorSig(1.0), cfg); got != 0 {
		t.Fatalf("sectorFactor 在显式 false 下应 0，got %v", got)
	}
	if got := sectorFactorRaw(sectorSig(1.0), cfg.SectorFactorAmpOf()); math.Abs(got-1.30) > 1e-9 {
		t.Fatalf("sectorFactorRaw 应忽略开关返回 1.30，got %v", got)
	}
	// 出厂开（nil）下 sectorFactor 必须与 raw 同值：否则"开关开了却没接线"。
	if got := sectorFactor(sectorSig(1.0), config.SizingConfig{}); math.Abs(got-1.30) > 1e-9 {
		t.Fatalf("nil（出厂开）下 sectorFactor 应为 1.30，got %v", got)
	}
}

// TestSectorFactorProductModeUntouched #18：product 路径结构性不接板块（不是没生效）。
func TestSectorFactorProductModeUntouched(t *testing.T) {
	pr := productRegime()
	pr.SizeCfg.SectorFactorEnabled = boolPtr(true)
	base := ComputeSizing(pr, baseSig())
	withSector := ComputeSizing(pr, sectorSig(1.0))
	if base.StockScale != withSector.StockScale || base.Scale != withSector.Scale {
		t.Fatalf("product 路径应结构性忽略板块：base=(%v,%v) sector=(%v,%v)",
			base.Scale, base.StockScale, withSector.Scale, withSector.StockScale)
	}
	// 同一 sig 在 power_mean 下必须不相等（证明不是"因子没接"）。
	pm := sectorOnRegime()
	if ComputeSizing(pm, baseSig()).StockScale == ComputeSizing(pm, sectorSig(1.0)).StockScale {
		t.Fatal("power_mean 下 offense 应改变 StockScale")
	}
}

// TestSectorFactorObserveInjection #19：observe 注入只看 (On()||ObserveOn())，两开关全关不注入。
func TestSectorFactorObserveInjection(t *testing.T) {
	c := New()
	c.SetSectorQuadrantDeltaFn(func(string) (float64, bool) { return 1.0, true })
	// observe=true && enabled=false：注入成立。
	d := Decision{}
	c.applySizing(&d, baseSig(), Policy{Regime: sectorObserveRegime()})
	if d.SectorState != "offense" || d.SectorFactor == 0 || !d.SectorObserve {
		t.Fatalf("observe 应注入并读到 offense，got state=%q factor=%v obs=%v",
			d.SectorState, d.SectorFactor, d.SectorObserve)
	}
	// 两开关全关：不注入、不读表。
	d2 := Decision{}
	c.applySizing(&d2, baseSig(), Policy{Regime: sectorOffRegime()})
	if d2.SectorState != "" || d2.SectorFactor != 0 || d2.SectorObserve {
		t.Fatalf("两开关全关不应注入，got state=%q factor=%v obs=%v",
			d2.SectorState, d2.SectorFactor, d2.SectorObserve)
	}
	// observe 开但缝返回 NaN：仍按弃权（不把 NaN 当 0 注入）。
	c.SetSectorQuadrantDeltaFn(func(string) (float64, bool) { return math.NaN(), true })
	d3 := Decision{}
	c.applySizing(&d3, baseSig(), Policy{Regime: sectorObserveRegime()})
	if d3.SectorState != "" || d3.SectorFactor != 0 {
		t.Fatalf("NaN 应弃权，got state=%q factor=%v", d3.SectorState, d3.SectorFactor)
	}
}

// TestSectorShadowReadoutInjects #21：影子读数入口 ComputeSizingWithSector 只在真开时改 StockScale。
func TestSectorShadowReadoutInjects(t *testing.T) {
	on := sectorOnRegime()
	base := ComputeSizing(on, baseSig())
	withSector := ComputeSizingWithSector(on, baseSig(), 1.0)
	if !(withSector.StockScale > base.StockScale) {
		t.Fatalf("enabled=true 时影子入口应抬高 StockScale：base=%v sector=%v",
			base.StockScale, withSector.StockScale)
	}
	// d=NaN ⇒ 不注入，与基准逐位相等。
	if got := ComputeSizingWithSector(on, baseSig(), math.NaN()); got.StockScale != base.StockScale || got.Scale != base.Scale {
		t.Fatalf("d=NaN 应弃权（逐位等于基准），got (%v,%v)", got.Scale, got.StockScale)
	}
	// 两开关全关 ⇒ 不注入，逐位相等（显式 false，出厂 nil 是开不是关）。
	offR := sectorOffRegime()
	offBase := ComputeSizing(offR, baseSig())
	if got := ComputeSizingWithSector(offR, baseSig(), 1.0); got.StockScale != offBase.StockScale || got.Scale != offBase.Scale {
		t.Fatalf("两开关全关应逐位相等，got (%v,%v)", got.Scale, got.StockScale)
	}
	// observe=true && enabled=false ⇒ 必须相等（注入腿开、因子腿关）。
	obsR := sectorObserveRegime()
	obsBase := ComputeSizing(obsR, baseSig())
	if got := ComputeSizingWithSector(obsR, baseSig(), 1.0); got.StockScale != obsBase.StockScale || got.Scale != obsBase.Scale {
		t.Fatalf("observe && !enabled 应逐位相等，got (%v,%v)", got.Scale, got.StockScale)
	}
	// ★ d=0（latent）不是"弃权那一档"：StockScale 同为 1.0，但读数与理由必须不同。
	zero := ComputeSizingWithSector(on, baseSig(), 0)
	if zero.SectorState != "latent" {
		t.Fatalf("d=0 应反查成 latent，got %q", zero.SectorState)
	}
	if len(zero.Reasons) != len(base.Reasons) || zero.Reasons[1] == base.Reasons[1] {
		t.Fatalf("latent（真中性）与弃权的组理由不得相同：%v vs %v", zero.Reasons, base.Reasons)
	}
}
