// scorer_event_quant_test.go — §NSHAPE-EVENT-QUANT（2026-12-24）D1 四态/校准测试。
package n_shape

import (
	"math"
	"testing"

	"quant-trading-v2/internal/config"
)

// TestD1FourStatesAndLegacy 语义开关 0/1 两态：
// 0 保持旧原因（d1_not_full）；1 下五态各有具名 reason，neutral 需 zero_neutral 放行且用 threshold_zero。
func TestD1FourStatesAndLegacy(t *testing.T) {
	s := NewLeftSideScorer(nil)

	// 语义 0（默认）：0 分仍是旧 d1_not_full，不因为四态改造改变 legacy 字节行为。
	ctx := fullCtx()
	ctx.LLMD1Score = 0
	sr := s.Evaluate(fullWA(), fullIB(), ctx)
	if sr.Valid || sr.Reason != "d1_not_full" {
		t.Fatalf("legacy d1=0 应 d1_not_full，实得 valid=%v reason=%q", sr.Valid, sr.Reason)
	}

	// negative：负分 + 明确状态 → d1_negative。
	ctx = fullCtx()
	ctx.Cfg.D1Semantics = 1
	ctx.LLMD1Score = -20
	ctx.D1State = "negative"
	sr = s.Evaluate(fullWA(), fullIB(), ctx)
	if sr.Valid || sr.Reason != "d1_negative" {
		t.Fatalf("negative 应 d1_negative，实得 valid=%v reason=%q", sr.Valid, sr.Reason)
	}

	// pending：即使分数非空也先判 pending（LLM 失败待重试占位，不得当 0/中性）。
	ctx = fullCtx()
	ctx.Cfg.D1Semantics = 1
	ctx.LLMD1Score = 40
	ctx.D1State = "pending"
	sr = s.Evaluate(fullWA(), fullIB(), ctx)
	if sr.Valid || sr.Reason != "d1_pending" {
		t.Fatalf("pending 应 d1_pending，实得 valid=%v reason=%q", sr.Valid, sr.Reason)
	}

	// absent：无当日事件行 → d1_absent（不得伪装中性）。
	ctx = fullCtx()
	ctx.Cfg.D1Semantics = 1
	ctx.LLMD1Score = 0
	ctx.D1State = "absent"
	sr = s.Evaluate(fullWA(), fullIB(), ctx)
	if sr.Valid || sr.Reason != "d1_absent" {
		t.Fatalf("absent 应 d1_absent，实得 valid=%v reason=%q", sr.Valid, sr.Reason)
	}

	// positive：正常打分仍过线。
	ctx = fullCtx()
	ctx.Cfg.D1Semantics = 1
	ctx.LLMD1Score = 40
	ctx.D1State = "positive"
	sr = s.Evaluate(fullWA(), fullIB(), ctx)
	if !sr.Valid {
		t.Fatalf("positive 应通过，实得 reason=%q total=%.1f", sr.Reason, sr.Total)
	}

	// neutral 未开 zero_neutral → d1_neutral_blocked。
	ctx = fullCtx()
	ctx.Cfg.D1Semantics = 1
	ctx.LLMD1Score = 0
	ctx.D1State = "neutral"
	sr = s.Evaluate(fullWA(), fullIB(), ctx)
	if sr.Valid || sr.Reason != "d1_neutral_blocked" {
		t.Fatalf("neutral 未开开关应 d1_neutral_blocked，实得 valid=%v reason=%q", sr.Valid, sr.Reason)
	}

	// neutral + zero_neutral：D1=0，仅 D2+D3+D4=30+20+5=55；阈值回退 60 → 不通过（中性不抬分）。
	ctx = fullCtx()
	ctx.Cfg.D1Semantics = 1
	ctx.Cfg.D1ZeroNeutral = true
	ctx.LLMD1Score = 0
	ctx.D1State = "neutral"
	sr = s.Evaluate(fullWA(), fullIB(), ctx)
	if sr.D1Event != 0 || math.Abs(sr.Total-55) > 1e-9 {
		t.Fatalf("neutral+zero_neutral 应 total=55 d1=0，实得 valid=%v d1=%.1f total=%.1f reason=%q", sr.Valid, sr.D1Event, sr.Total, sr.Reason)
	}
	if sr.Valid {
		t.Fatalf("neutral 55 < 60 应拦下")
	}

	// neutral + zero_neutral + threshold_zero=65 → 55 < 65 不通过（条件阈值生效，且 reason 为 total_below_threshold）。
	ctx = fullCtx()
	ctx.Cfg.D1Semantics = 1
	ctx.Cfg.D1ZeroNeutral = true
	ctx.Cfg.ThresholdZero = 65
	ctx.LLMD1Score = 0
	ctx.D1State = "neutral"
	sr = s.Evaluate(fullWA(), fullIB(), ctx)
	if sr.Valid || sr.Reason != "total_below_threshold" {
		t.Fatalf("threshold_zero=65 应拦住 55 分，实得 valid=%v reason=%q", sr.Valid, sr.Reason)
	}

	// threshold_zero=50 → 55 ≥ 50 通过。
	ctx = fullCtx()
	ctx.Cfg.D1Semantics = 1
	ctx.Cfg.D1ZeroNeutral = true
	ctx.Cfg.ThresholdZero = 50
	ctx.LLMD1Score = 0
	ctx.D1State = "neutral"
	sr = s.Evaluate(fullWA(), fullIB(), ctx)
	if !sr.Valid {
		t.Fatalf("threshold_zero=50 应放行 55 分，实得 reason=%q total=%.1f", sr.Reason, sr.Total)
	}
}

// TestD1CalibrationGolden 校准公式：prob=base+(d1/MaxD1)*slope，d1'=prob*MaxD1。
// 30 → (0.2+0.75*0.4)*40=20；开关关时保持 30。
func TestD1CalibrationGolden(t *testing.T) {
	s := NewLeftSideScorer(nil)
	off := fullCtx()
	off.Cfg = config.NShapeConfig{}
	off.LLMD1Score = 30
	srOff := s.Evaluate(fullWA(), fullIB(), off)
	if math.Abs(srOff.D1Event-30) > 1e-9 {
		t.Fatalf("校准关时 D1 应为 30，实得 %v", srOff.D1Event)
	}
	on := fullCtx()
	on.Cfg = config.NShapeConfig{D1Calibration: true}
	on.LLMD1Score = 30
	srOn := s.Evaluate(fullWA(), fullIB(), on)
	if math.Abs(srOn.D1Event-20) > 1e-9 {
		t.Fatalf("校准开时 D1 应为 20，实得 %v", srOn.D1Event)
	}

	// 语义 1 + 校准：positive 走完校准后仍按 threshold 判定。
	on2 := fullCtx()
	on2.Cfg = config.NShapeConfig{D1Semantics: 1, D1Calibration: true}
	on2.LLMD1Score = 30
	on2.D1State = "positive"
	srOn2 := s.Evaluate(fullWA(), fullIB(), on2)
	if math.Abs(srOn2.D1Event-20) > 1e-9 || !srOn2.Valid {
		t.Fatalf("语义1+校准 D1=20 且总分 80 应通过，实得 d1=%v valid=%v", srOn2.D1Event, srOn2.Valid)
	}
}
