// discipline_deep_breach_off_20261210_test.go — §CLOUD-BOX-UNIFY ITEM-8 探针侧行为腿（2026-12-10）。
//
// 背景：owner 2026-12-10 裁定只保留 −7% 止损，取消 −14% 深破兜底
// （方案 docs/PLAN_CLOUD_BOX_UNIFY_20261210.md §10.2 ITEM-8，`DeepStopMult` 出厂 2 → 0）。
// `probeDiscipline` 里最容易回潮的两处：
//
//  1. 历史实现有一个 `if dm <= 0 { dm = 2 }` 的兜底——它会把「0=关闭」悄悄改回 −14%，
//     等于 owner 的裁定在运行时被抹掉；本文件钉住「0 就是关闭」；
//  2. 判据必须是 `dm > 0 && pnl <= -sl*dm`——去掉前置后 dm=0 时任何浮亏都算深破，
//     会把 −8% 的票直接判成深破清仓（比兜底更危险）。
//
// 显式 `DeepStopMult>0` 时的行为与改前一致，由 discipline_test.go 的既有矩阵负责。
package trading

import (
	"testing"

	"quant-trading-v2/internal/config"
)

// TestProbeDeepBreachDefaultOff 出厂/零值深破倍数下，−15% 只落止损线，绝不判深破。
func TestProbeDeepBreachDefaultOff(t *testing.T) {
	cfg := config.DefaultDisciplineConfig()
	if cfg.DeepStopMult != 0 {
		t.Fatalf("ITEM-8 出厂深破倍数必须为 0，得 %v", cfg.DeepStopMult)
	}
	// 100 → 85 是 −15%：旧深破线（2×7=14）的外侧。
	st, d := probeDiscipline(nil, "600000", 100, 100, 85, false, false, at(2026, 10, 30), cfg)
	if st.Line != LineStopLoss {
		t.Fatalf("深破腿关闭后 −15%% 必须判止损线，得 %v", st.Line)
	}
	if d == nil || d.Action != ActionConfirm {
		t.Fatalf("止损线首触应进观察窗，得 %+v", d)
	}
	// 窗结算：浮亏优先 ⇒ 清仓（保护腿不因取消深破而消失）。
	if _, d := probeDiscipline(&st, "600000", 100, 85, 84, false, false, at(2026, 10, 45), cfg); d == nil || d.Action != ActionClose {
		t.Fatalf("止损线窗结算必须清仓，得 %+v", d)
	}
}

// TestProbeDeepBreachNegativeMultIsOff 负值深破倍数同样读成关闭（不许回落成 2）。
func TestProbeDeepBreachNegativeMultIsOff(t *testing.T) {
	cfg := testCfg()
	cfg.DeepStopMult = -2
	st, _ := probeDiscipline(nil, "600000", 100, 100, 85, false, false, at(2026, 10, 30), cfg)
	if st.Line == LineDeepBreach {
		t.Fatalf("负数深破倍数必须读成关闭，得 %v", st.Line)
	}
	if st.Line != LineStopLoss {
		t.Fatalf("−15%% 在关闭态应落止损线，得 %v", st.Line)
	}
}
