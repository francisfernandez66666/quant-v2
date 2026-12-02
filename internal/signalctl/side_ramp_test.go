// side_ramp_test.go — D7 分时释放阶梯的纯函数锁（2026-11-25）。
//
// 为什么要这一枚：D7 把「今天允许持有多少 MS 派生目标」变成一个随钟点变化的倍率，
// 而倍率是**乘法**——错一档当天就少买/多买三成，读面上却只看到一个正常数字。
// 本文件钉的是 §17.3 的 ①②③④⑤⑥⑩ 六条：
//
//	① mode ∉ {bull,bear}（range/legacy/关闭）⇒ 1.0，逐字回到 D7 之前的行为；
//	② now <  pm_check_at ⇒ AM 档（bull 与 bear 各一档）；
//	③ pm_check_at <= now < full_at，latch 活跃 ⇒ **保持 AM 档**（"暂不释放剩余"）；
//	④ 同区间 latch 不活跃 ⇒ PM 档；
//	⑤ now >= full_at ⇒ 无条件 1.0（不查 latch——owner 原话"14:00 后不管有没有都释放"）；
//	⑥ 来源名（target_ramp_src）四档必须可分，否则资金帧上"为什么是 0.7"读不出来。
//	⑩ 表不合法（<=0 或 >1）⇒ 1.0 且 src=ramp_off（读坏了不砍仓的方向）。
//
// English: pure-function locks for the D7 intraday time-ramp multiplier: mode gate,
// AM/PM bands, latch hold, unconditional release at full_at, source attribution, and
// the fail-safe direction when the parameter table itself is invalid.
package signalctl

import (
	"testing"
	"time"

	"quant-trading-v2/internal/config"
)

// rampAt 造一个北京时间的钟点；日期随便取一个工作日（判据只看 HH:MM）。
func rampAt(hhmm string) time.Time {
	t, err := time.Parse("2006-01-02 15:04", "2026-11-25 "+hhmm)
	if err != nil {
		panic(err)
	}
	return t
}

// rampStateConfirmed 造一个"13:00 已由数据齐全确认"的状态（§SIDE-PM-GATE）。
// 刻意不复用 rampState()：那条是"未确认"，③④⑤ 的 latch 用例必须站在"本可以释放"的
// 前提上，否则摘掉 latch 判据也不会红（空过的锁）。
func rampStateConfirmed(mode SidePolicyMode) SidePolicyState {
	st := rampState(mode)
	st.PMRelease = true
	return st
}

// rampState 造一个"总闸开着、模式指定"的市场状态。
func rampState(mode SidePolicyMode) SidePolicyState {
	return SidePolicyState{
		Enabled:          true,
		Mode:             mode,
		AllowNew:         mode == SidePolicyBull,
		AllowAdd:         true,
		TargetMultiplier: 1.0,
		LeftWeight:       1.0,
		RightWeight:      1.0,
	}
}

// ① 非 bull/bear 一律 1.0：range 是"没方向"，legacy 是"总闸关"，
// 两者都不该因为钟点而改变目标——否则"关掉侧策略"就不再等于旧行为。
func TestSideTimeRampOffForNonDirectionalModes(t *testing.T) {
	for _, mode := range []SidePolicyMode{SidePolicyRange, SidePolicyLegacy, "weird"} {
		for _, hhmm := range []string{"09:45", "13:30", "14:30"} {
			got, src := SideTimeRampWithSource(rampState(mode), rampAt(hhmm))
			if got != 1.0 {
				t.Fatalf("mode=%s at %s ramp=%v want 1.0", mode, hhmm, got)
			}
			if src != "ramp_off" {
				t.Fatalf("mode=%s at %s src=%s want ramp_off", mode, hhmm, src)
			}
		}
		// st.Enabled=false 也必须等价于"没有这一层"。
		off := rampState(mode)
		off.Enabled = false
		if v, _ := SideTimeRampWithSource(off, rampAt("10:00")); v != 1.0 {
			t.Fatalf("st.Enabled=false mode=%s ramp=%v want 1.0", mode, v)
		}
	}
}

// ② AM 档（2026-12-02 改口径）：**bull 不分时段，恒 1.15**；bear 仍走 0.35 的上午档。
// owner 原话「牛熊由净流入+量能定，不是按时段定」⇒ 09:45 的牛市不再是 70%。
func TestSideTimeRampAMBand(t *testing.T) {
	am := rampAt("09:45")
	if v, src := SideTimeRampWithSource(rampState(SidePolicyBull), am); v != config.CarrierSideRampBull() || src != "ramp_bull" {
		t.Fatalf("bull AM got %v/%s want %v/ramp_bull", v, src, config.CarrierSideRampBull())
	}
	if v, src := SideTimeRampWithSource(rampState(SidePolicyBear), am); v != config.CarrierSideRampBearAM() || src != "ramp_bear_am" {
		t.Fatalf("bear AM got %v/%s want %v/ramp_bear_am", v, src, config.CarrierSideRampBearAM())
	}
}

// ②b 牛市四档同值：09:45 / 13:30(确认) / 13:30(有 latch) / 14:30 全部 1.15，
// 且来源名恒为 ramp_bull——牛市这一层已经与钟点解耦（回归锁，防有人把分时表加回来）。
func TestSideTimeRampBullIgnoresClock(t *testing.T) {
	for _, at := range []string{"09:31", "11:30", "13:00", "13:59", "14:00", "14:59"} {
		for _, confirmed := range []bool{false, true} {
			st := rampState(SidePolicyBull)
			if confirmed {
				st = rampStateConfirmed(SidePolicyBull)
			}
			if v, src := SideTimeRampWithSource(st, rampAt(at)); v != config.CarrierSideRampBull() || src != "ramp_bull" {
				t.Fatalf("bull at %s confirmed=%v got %v/%s want %v/ramp_bull", at, confirmed, v, src, config.CarrierSideRampBull())
			}
		}
	}
	// 有坏信号也一样：latch 只约束熊市的释放节奏，不压牛市。
	st := rampStateConfirmed(SidePolicyBull)
	st.Latch = SidePolicyLatch{Kind: "no_new", Until: "14:00"}
	if v, src := SideTimeRampWithSource(st, rampAt("13:30")); v != config.CarrierSideRampBull() || src != "ramp_bull" {
		t.Fatalf("bull with latch got %v/%s", v, src)
	}
}

// ③ 13:00–14:00 + latch 活跃 ⇒ 保持 AM 档。这是 owner「下午有坏信号就先别释放」
// 的唯一落点；写成"latch 只在 13:00 那一刻算数"会让它事实上永不生效。
func TestSideTimeRampPMChecksLatchAndHoldsAM(t *testing.T) {
	st := rampStateConfirmed(SidePolicyBull)
	st.Latch = SidePolicyLatch{Kind: "no_new", Until: "14:00", Reason: "pm_weak"}
	v, src := SideTimeRampWithSource(st, rampAt("13:30"))
	// 2026-12-02：牛市不再受 latch 影响（上面的 TestSideTimeRampBullIgnoresClock 已锁），
	// 这里只留"熊市被 latch 压回上午档"那半条。
	if v != config.CarrierSideRampBull() || src != "ramp_bull" {
		t.Fatalf("bull latch active got %v/%s want %v/ramp_bull", v, src, config.CarrierSideRampBull())
	}
	// 熊市镜像：上午 0.35，下午坏信号 ⇒ 仍然 0.35。
	bear := rampStateConfirmed(SidePolicyBear)
	bear.Latch = SidePolicyLatch{Kind: "no_new", Until: "14:00"}
	if v, src := SideTimeRampWithSource(bear, rampAt("13:30")); v != config.CarrierSideRampBearAM() || src != "ramp_bear_am" {
		t.Fatalf("bear latch active got %v/%s", v, src)
	}
}

// ④ 同区间 latch 不活跃 ⇒ PM 档。
func TestSideTimeRampPMWithoutLatch(t *testing.T) {
	if v, src := SideTimeRampWithSource(rampStateConfirmed(SidePolicyBull), rampAt("13:30")); v != config.CarrierSideRampBull() || src != "ramp_bull" {
		t.Fatalf("bull PM got %v/%s want %v/ramp_bull", v, src, config.CarrierSideRampBull())
	}
	if v, src := SideTimeRampWithSource(rampStateConfirmed(SidePolicyBear), rampAt("13:30")); v != config.CarrierSideRampBearPM() || src != "ramp_bear_pm" {
		t.Fatalf("bear PM got %v/%s want %v/ramp_bear_pm", v, src, config.CarrierSideRampBearPM())
	}
	// 过期 latch（Until 已过）不算活跃：13:30 时 Until=13:15 必须落到 PM 档。
	st := rampStateConfirmed(SidePolicyBull)
	st.Latch = SidePolicyLatch{Kind: "no_new", Until: "13:15"}
	if v, src := SideTimeRampWithSource(st, rampAt("13:30")); v != config.CarrierSideRampBull() || src != "ramp_bull" {
		t.Fatalf("expired latch got %v/%s want ramp_bull", v, src)
	}
	// 非 no_new 的 latch（例如加急发布的其它 kind）不参与这一层。
	other := rampStateConfirmed(SidePolicyBull)
	other.Latch = SidePolicyLatch{Kind: "tighten", Until: "14:00"}
	if v, _ := SideTimeRampWithSource(other, rampAt("13:30")); v != config.CarrierSideRampBull() {
		t.Fatalf("kind!=no_new latch got %v want ramp_bull", v)
	}
}

// ④b §SIDE-PM-GATE：13:00 是数据事件。没有 pm_release ⇒ 保持 AM 档，
// 且来源名必须与 latch 可分（"等数据" vs "有坏信号"，处置方向相反）。
func TestSideTimeRampPMPendingHoldsAM(t *testing.T) {
	if v, src := SideTimeRampWithSource(rampState(SidePolicyBear), rampAt("13:30")); v != config.CarrierSideRampBearAM() || src != "ramp_bear_am_pm_pending" {
		t.Fatalf("bear pending got %v/%s want %v/ramp_bear_am_pm_pending", v, src, config.CarrierSideRampBearAM())
	}
	// 牛市不吃"未确认"这一档：13:00 的数据确认只约束熊市的释放节奏。
	if v, src := SideTimeRampWithSource(rampState(SidePolicyBull), rampAt("13:30")); v != config.CarrierSideRampBull() || src != "ramp_bull" {
		t.Fatalf("bull pending got %v/%s want %v/ramp_bull", v, src, config.CarrierSideRampBull())
	}
	// 确认位不能提前放：10:00 仍是 AM 档。
	if v, src := SideTimeRampWithSource(rampStateConfirmed(SidePolicyBear), rampAt("10:00")); v != config.CarrierSideRampBearAM() || src != "ramp_bear_am" {
		t.Fatalf("before pm_check_at got %v/%s", v, src)
	}
	// 14:00 之后无条件 1.0：未确认也一样（D7 原语义一字不改）。
	if v, src := SideTimeRampWithSource(rampState(SidePolicyBear), rampAt("14:30")); v != 1.0 || src != "ramp_full" {
		t.Fatalf("after full_at got %v/%s want 1.0/ramp_full", v, src)
	}
}

// ⑤ full_at 之后无条件 1.0：latch 还在也不许压着（owner：「14:00 后不管有没有都释放剩余」）。
func TestSideTimeRampFullReleaseIgnoresLatch(t *testing.T) {
	st := rampStateConfirmed(SidePolicyBear)
	st.Latch = SidePolicyLatch{Kind: "no_new", Until: "14:00"}
	for _, hhmm := range []string{"14:00", "14:30", "14:59"} {
		v, src := SideTimeRampWithSource(st, rampAt(hhmm))
		if v != 1.0 || src != "ramp_full" {
			t.Fatalf("at %s got %v/%s want 1.0/ramp_full", hhmm, v, src)
		}
	}
}

// ⑥ 来源名互不相同：同一条资金帧上 bull/bear x am/pm 必须能分开读。
func TestSideTimeRampSourcesAreDistinct(t *testing.T) {
	seen := map[string]bool{}
	cases := []struct {
		mode      SidePolicyMode
		at        string
		confirmed bool
	}{
		{SidePolicyBull, "09:45", false},
		{SidePolicyBull, "13:30", true},
		{SidePolicyBear, "09:45", false},
		{SidePolicyBear, "13:30", true},
		// §SIDE-PM-GATE：未确认的 PM 档必须是一个**独立**来源名。
		{SidePolicyBear, "13:30", false},
		{SidePolicyBull, "14:30", false},
		{SidePolicyRange, "10:00", false},
	}
	for _, c := range cases {
		st := rampState(c.mode)
		if c.confirmed {
			st = rampStateConfirmed(c.mode)
		}
		_, src := SideTimeRampWithSource(st, rampAt(c.at))
		if src == "" {
			t.Fatalf("mode=%s at=%s produced an empty source", c.mode, c.at)
		}
		seen[src] = true
	}
	// 2026-12-02：牛市只剩 ramp_bull 一个名字 ⇒ 7 档变 5 档
	// （ramp_bull / ramp_bear_am / ramp_bear_pm / ramp_bear_am_pm_pending / ramp_off）。
	if len(seen) != 5 {
		t.Fatalf("expected 5 distinct source names, got %d: %v", len(seen), seen)
	}
}

// ⑩ 表不合法 ⇒ 不缩（1.0）。方向是"读坏了照着旧行为做"，不是照着坏表砍仓。
//
// 这里直接锁 `rampTable.valid()`：它是 SideTimeRamp 里那道 `if !t.valid()`
// 的唯一判据，而"整表回落"的语义正是靠它一个布尔位保证的。出厂表本身必须合法
// （否则这条链今天就在走下坡），所以两条一起断。
func TestSideTimeRampTableValidity(t *testing.T) {
	if !rampTableOf().valid() {
		t.Fatalf("shipped ramp table is invalid: %+v", rampTableOf())
	}
	for _, bad := range []rampTable{
		{Bull: 0, BullMax: 1.5, BearAM: 0.35, BearPM: 0.5, PMCheckAt: "13:00", FullAt: "14:00"},
		{Bull: 1.6, BullMax: 1.5, BearAM: 0.35, BearPM: 0.5, PMCheckAt: "13:00", FullAt: "14:00"},
		{Bull: 1.15, BullMax: 0, BearAM: 0.35, BearPM: 0.5, PMCheckAt: "13:00", FullAt: "14:00"},
		{Bull: 1.15, BullMax: 1.5, BearAM: 1.5, BearPM: 0.5, PMCheckAt: "13:00", FullAt: "14:00"},
		{Bull: 1.15, BullMax: 1.5, BearAM: 0.35, BearPM: 0.5, PMCheckAt: "25:00", FullAt: "14:00"},
		{Bull: 1.15, BullMax: 1.5, BearAM: 0.35, BearPM: 0.5, PMCheckAt: "13:00", FullAt: "nope"},
	} {
		if bad.valid() {
			t.Fatalf("invalid table %+v was accepted by valid()", bad)
		}
	}
}
