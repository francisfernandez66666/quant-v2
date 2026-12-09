// sector_factor.go — §SECTOR-FACTOR 板块四象限强度因子（纯函数，无 IO）。
//
// 把板块四象限观测（offense/overheat/latent/retreat）收敛成 signalctl `stock` 组的第 7 个
// 因子。它只吃**离散 state**（→ delta），**禁止**把 rps20 这种连续动量分位喂进来——rps20 与
// 战法动量因子（Mom20/Rev5…）同源，连续注入等于同一信号算两遍（方案 §3.5 ①）。
//
// 三个铁律（写成负锁，见方案 §3.3 / §7）：
//  1. 开关关 = 弃权（返回 0），不是 1.0——1.0 会进 vals，让"几个因子在参与"变得不可读。
//  2. 缺数 = 弃权（返回 0），不是 0——绝不把"不知道"写成"板块中性"。
//  3. latent 的 delta=0（ok=true → 返回 1.0）与"缺数"（ok=false → 返回 0）必须分开。
//
// English: §SECTOR-FACTOR pure sector-quadrant strength factor. It consumes only the discrete
// quadrant state (never the continuous rps20), abstains (0) on missing data or when the switch
// is off, and distinguishes a true-neutral latent (returns 1.0) from "no data" (returns 0).
package signalctl

import (
	"math"

	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
)

// MetaSectorQuadrantDelta 板块四象限 delta 在 Signal.Meta 里的键。
// 值域 [-1,1]；缺键 = 弃权（不当 0、不当中性）。
const MetaSectorQuadrantDelta = "sector_quadrant_delta"

// sectorQuadrantTable 四象限唯一映射表：正查（state→delta）与反查（delta→state）共用。
// **只认离散 state，禁止把 rps20 当连续值喂进来**——rps20 是动量分位，与战法动量因子同源，
// 连续注入就是同一信号算两遍（§3.5 ①）。
//
// English: the single sector-quadrant state→delta table, shared by SectorQuadrantDeltaOf and
// its inverse lookup; only the discrete state is consumed, never continuous momentum.
var sectorQuadrantTable = []struct {
	State string
	Delta float64
}{
	{"offense", 1.0},  // 强且未过热：最强加成
	{"overheat", 0.3}, // 强但拥挤：留一点，别追高
	{"latent", 0.0},   // 不热但宽度够：真中性（不是弃权）
	{"retreat", -1.0}, // 退潮：最强惩罚
}

// SectorQuadrantDeltaOf 板块 state → delta。未知/空 state → (0,false) 弃权（不认识就不猜）。
// English: maps a quadrant state to its delta; unknown/empty → (0,false) abstain.
func SectorQuadrantDeltaOf(state string) (float64, bool) {
	for _, r := range sectorQuadrantTable {
		if r.State == state {
			return r.Delta, true
		}
	}
	return 0, false // 未知/空 state → 弃权
}

// SectorStateOfDelta delta → state 反查（读数/落库用；与正查共用同一张表）。
// 容差 1e-9：delta 全来自本表常量，理论上精确相等，但反查可能拿到的是
// `1.0+amp*v` 之外**原样注入的 delta**——留一丝浮点余量，免得 0.3 因表达误差认不出。
// 未知 delta → 空串 + false：读数宁可显示空，也不猜一个象限。
//
// English: inverse lookup of the sector state for a delta value, sharing the same table; a tiny
// tolerance covers float rounding around 0.3; unknown delta → empty name + false.
func SectorStateOfDelta(delta float64) (string, bool) {
	for _, r := range sectorQuadrantTable {
		if math.Abs(r.Delta-delta) <= 1e-9 {
			return r.State, true
		}
	}
	return "", false // 未知 delta → 不猜象限
}

// sectorFactorRaw 板块强度因子的**纯值**：只读 Meta + amp，**不看开关**。
// 拆出来的唯一理由是 P2 observe：observe 时 enabled=false，若纯值也吃开关，
// observe 分支会恒得 0 ⇒ 观察期永远读不到读数（"接了等于没接"）。
// 返回值语义与 sectorFactor 一致：0 = 弃权（缺键/NaN），>0 = 因子值（含 latent 的 1.0）。
//
// English: the raw factor value reading only Meta + amp, ignoring the on/off switch so the
// observe-only path still gets a reading while enabled=false.
func sectorFactorRaw(sig combat_agent.Signal, amp float64) float64 {
	v, ok := metaDelta(sig.Meta, MetaSectorQuadrantDelta)
	if !ok {
		return 0 // 缺键/NaN → 弃权（不奖不罚）
	}
	return clampF(1.0+amp*v, 1.0-amp, 1.0+amp)
}

// sectorFactor 板块强度因子（进组用）。开关关 = 弃权（0），不看 Meta。
// v<=0 = 弃权（sizingGroup 的哨兵语义）。
//
// English: the in-group factor; off switch → abstain (0). v<=0 is sizingGroup's abstain sentinel.
func sectorFactor(sig combat_agent.Signal, cfg config.SizingConfig) float64 {
	if !cfg.SectorFactorOn() {
		return 0
	}
	return sectorFactorRaw(sig, cfg.SectorFactorAmpOf()) // 出厂 0.30，硬夹 [0.05,0.50]
}
