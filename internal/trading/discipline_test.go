package trading

import (
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
)

// testCfg 返回默认纪律配置夹具。
func testCfg() config.DisciplineConfig {
	c := config.DefaultDisciplineConfig()
	// §14.1（2026-12-10）起出厂 TakeProfitPct=0（固定止盈默认关闭）。本文件的探针矩阵
	// 建立在「显式 15% 止盈」这套仍然合法的配置之上，故夹具显式写回 15；
	// 关闭态的行为由 config/sell 侧的专项用例覆盖。
	c.TakeProfitPct = 15
	// §CLOUD-BOX-UNIFY ITEM-8（2026-12-10）起出厂 DeepStopMult=0（深破−14% 腿取消）。
	// 本文件的深破矩阵测的是这条**合法可选**配置下的行为，故显式写回 2；
	// 出厂关闭态由 discipline_deep_breach_off_20261210_test.go 守。
	c.DeepStopMult = 2
	return c
}

// at 构造 2026-09-07 指定时刻（时区一致的夹具）。
// §0925EVE-W3-F（⑰/D2 收口）：夹具时区从 time.Local 改为 cntime.Loc——probeDiscipline 的
// 窗口计算本身只做相对比较（换时区不改断言），但本包自此不再残留 time.Local 引用，
// 杜绝后续有人复用此夹具做绝对时区敏感判断时重新引入宿主时区依赖。
func at(day, hh, mm int) time.Time {
	return time.Date(2026, 9, 7, hh, mm, 0, 0, cntime.Loc)
}

// TestProbeStopLossWindow §STOP-LADDER 阶梯：减仓线（−4%）首触 → 观察窗；窗结算无信号 → 减半仓 trim。
// 清仓线（−7%）那条见 TestProbeStopLossClearLineClose（做多信号不延持，整仓离场）。
// 2026-12-01 改档（§SELL-LEG-GUARD）：减半点 3→4、清仓点 6→7，夹具价格随之等比下移。
func TestProbeStopLossWindow(t *testing.T) {
	cfg := testCfg()
	entry := 100.0
	// 首次探针：价格 95.5（-4.5%），触及减仓线 → 锁定观察窗。
	st, d := probeDiscipline(nil, "600000", entry, 100, 95.5, false, false, at(2026, 10, 30), cfg)
	if st.Line != LineReduce || d == nil || d.Action != ActionConfirm {
		t.Fatalf("首触减仓线应进入观察窗, got line=%v action=%v", st.Line, d)
	}
	// 窗口期内探针：仍在窗口，无信号 → 持续等待（未到结算点）。
	_, d = probeDiscipline(&st, "600000", entry, 95.5, 95.6, false, false, at(2026, 10, 35), cfg)
	if d != nil && d.Action == ActionClose {
		t.Fatalf("窗口期未到结算点不应离场")
	}
	// 到结算点仍无信号 → 减半仓（减仓线是阶梯第一级，只有这一档是半平）。
	_, d = probeDiscipline(&st, "600000", entry, 95.6, 95.2, false, false, at(2026, 10, 45), cfg)
	if d == nil || d.Action != ActionTrim {
		t.Fatalf("窗结算无信号应减半仓止损离场, got %+v", d)
	}
}

// TestProbeStopLossClearLineClose §STOP-LADDER 第二级：清仓线（−7%）窗结算整仓离场，
// 且做多信号不得延持（owner 2026-11-20：信号强度可压过减仓，不压过清仓）。
func TestProbeStopLossClearLineClose(t *testing.T) {
	cfg := testCfg()
	st, d := probeDiscipline(nil, "600001", 100, 100, 92.5, false, false, at(2026, 10, 30), cfg)
	if st.Line != LineStopLoss || d == nil || d.Action != ActionConfirm {
		t.Fatalf("首触清仓线应进入观察窗, got line=%v action=%v", st.Line, d)
	}
	// 结算轮即使有新鲜做多信号也全平（这一档没有延持）。
	_, d = probeDiscipline(&st, "600001", 100, 92.5, 92, true, false, at(2026, 10, 45), cfg)
	if d == nil || d.Action != ActionClose || d.Line != LineStopLoss {
		t.Fatalf("清仓线窗结算必须无条件全平, got %+v", d)
	}
}

// TestProbeStopLossBearHard 触及止损线且有利空/做空信号 → 硬清（不等待窗）。
func TestProbeStopLossBearHard(t *testing.T) {
	cfg := testCfg()
	_, d := probeDiscipline(nil, "600000", 100, 100, 92.5, false, true, at(2026, 10, 30), cfg)
	if d == nil || d.Action != ActionClose || d.Line != LineStopLoss {
		t.Fatalf("触止损线+利空信号应硬清, got %+v", d)
	}
}

// TestProbeTakeProfitWindow 触及止盈线 → 无信号进入观察窗；窗结算无信号 → 止盈离场。
func TestProbeTakeProfitWindow(t *testing.T) {
	cfg := testCfg()
	st, d := probeDiscipline(nil, "600000", 100, 100, 116, false, false, at(2026, 10, 30), cfg)
	if st.Line != LineTakeProfit || d == nil || d.Action != ActionConfirm {
		t.Fatalf("触止盈线应进入观察窗, got line=%v action=%v", st.Line, d)
	}
	// 窗结算无信号 → 止盈离场。
	_, d = probeDiscipline(&st, "600000", 100, 116, 116, false, false, at(2026, 10, 46), cfg)
	if d == nil || d.Action != ActionClose {
		t.Fatalf("止盈窗结算无信号应止盈离场, got %+v", d)
	}
}

// TestProbeTakeProfitHasBull 触及止盈线但仍有做多信号 → 延持（无离场）。
func TestProbeTakeProfitHasBull(t *testing.T) {
	cfg := testCfg()
	_, d := probeDiscipline(nil, "600000", 100, 100, 116, true, false, at(2026, 10, 30), cfg)
	if d != nil {
		t.Fatalf("止盈线有做多信号应延持, got %+v", d)
	}
}

// TestProbeTrailingStop 突破止盈线后从最高价回撤 ≥7% → 移动止盈，更长观察窗。
func TestProbeTrailingStop(t *testing.T) {
	cfg := testCfg()
	// 已涨到 130（+30%），最高价 130，现价 120（(130-120)/130≈7.7% 回撤）→ 移动止盈。
	st, d := probeDiscipline(nil, "600000", 100, 130, 120, false, false, at(2026, 10, 30), cfg)
	if st.Line != LineTrail || d == nil || d.Action != ActionConfirm {
		t.Fatalf("最高价回撤≥7%%应触发移动止盈, got line=%v action=%v", st.Line, d)
	}
	if st.WindowMin != cfg.TrailConfirmMin {
		t.Fatalf("移动止盈窗应为 %d 分钟, got %d", cfg.TrailConfirmMin, st.WindowMin)
	}
}

// TestProbeDeepBreach 深破（-2×止损线 = −14%）→ 深破判定，同样走观察窗。
func TestProbeDeepBreach(t *testing.T) {
	cfg := testCfg()
	// 价格 85（−15% ≤ 深破 −14 = 2×止损7）→ 深破。
	st, d := probeDiscipline(nil, "600000", 100, 100, 85, false, false, at(2026, 10, 30), cfg)
	if st.Line != LineDeepBreach || d == nil || d.Action != ActionConfirm {
		t.Fatalf("深破应触发深破判定, got line=%v action=%v", st.Line, d)
	}
	// 深破窗结算无信号 → 硬清。
	_, d = probeDiscipline(&st, "600000", 100, 85, 84, false, false, at(2026, 10, 45), cfg)
	if d == nil || d.Action != ActionClose {
		t.Fatalf("深破窗结算无信号应硬清, got %+v", d)
	}
}

// TestProbeFirstTouchLocked 首触锁定：后续价格反弹回到窗口内不重置结算时间（不滚动）。
func TestProbeFirstTouchLocked(t *testing.T) {
	cfg := testCfg()
	st, _ := probeDiscipline(nil, "600000", 100, 100, 92.5, false, false, at(2026, 10, 30), cfg)
	first := st.SettleStart
	// 窗口内价格反弹回 96（-4%，回到止损线上方），但判定线已锁定、结算点不变。
	_, d := probeDiscipline(&st, "600000", 100, 92.5, 94.5, false, false, at(2026, 10, 40), cfg)
	if st.SettleStart != first {
		t.Fatalf("首触后不应滚动重置结算点, %v != %v", st.SettleStart, first)
	}
	// 结算点仍按首触 10:30+15min=10:45 对齐：10:40 未到，不结算。
	if st.Settled {
		t.Fatalf("10:40 未到 10:45 结算点不应结算")
	}
	_ = d
}
