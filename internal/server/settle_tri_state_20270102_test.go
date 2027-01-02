// settle_tri_state_20270102_test.go — §501 §SETTLE-TRI-STATE 服务层行为锁：
// 纯费用差仅在显式配置 SettleFeeDiffHaltAbs 时停单；未知方向行始终构成实质差异并触发停单。
package server

import (
	"testing"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/store"
)

// TestMaybeHaltOnSettleDiffFeeOnlyNeedsExplicitThreshold A11：
// row=0/cash=0/fee≠0 时，缺省阈值 0 不停单；显式配置且 |fee|>阈值才停单。
func TestMaybeHaltOnSettleDiffFeeOnlyNeedsExplicitThreshold(t *testing.T) {
	s, uid := newSettleHaltServer(t)
	// 缺省 0：只告警不停单
	if err := s.cfg.SetQMTConfigFor(uid, settleAutoHaltCfg(true, 100, 5)); err != nil {
		t.Fatalf("set cfg: %v", err)
	}
	diff := &store.SettlementDiff{Day: "2027-01-02", FeeDiff: 30, CashChecked: true}
	if halted, _ := s.maybeHaltOnSettleDiff(uid, diff); halted {
		t.Fatalf("缺省 fee 阈值 0 时纯费用差不得停单")
	}
	// 显式阈值 10：30>10 停单
	s2, uid2 := newSettleHaltServer(t)
	cfg := &config.QMTConfig{Enabled: true, RiskGate: config.RiskGateConfig{
		SettleDiffAutoHalt:       boolPtr(true),
		SettleDiffCashTolYuan:    100,
		SettleDiffMinMismatch:    5,
		SettleFeeDiffHaltAbsYuan: 10,
	}}
	if err := s2.cfg.SetQMTConfigFor(uid2, cfg); err != nil {
		t.Fatalf("set cfg2: %v", err)
	}
	if err := s2.realDB().SaveSettlementDiff(uid2, *diff); err != nil {
		t.Fatalf("save diff: %v", err)
	}
	if halted, _ := s2.maybeHaltOnSettleDiff(uid2, diff); !halted {
		t.Fatalf("显式 fee 阈值 10 且 fee=30 应触发停单")
	}
	// 显式阈值 50：30<50 不停单
	s3, uid3 := newSettleHaltServer(t)
	cfg3 := *cfg
	cfg3.RiskGate.SettleFeeDiffHaltAbsYuan = 50
	if err := s3.cfg.SetQMTConfigFor(uid3, &cfg3); err != nil {
		t.Fatalf("set cfg3: %v", err)
	}
	if halted, _ := s3.maybeHaltOnSettleDiff(uid3, diff); halted {
		t.Fatalf("fee=30 未超过显式阈值 50 不得停单")
	}
}

// TestMaybeHaltOnSettleDiffUnknownSide A12：UnknownSideCount>0 始终构成实质差异并自动停单。
func TestMaybeHaltOnSettleDiffUnknownSide(t *testing.T) {
	s, uid := newSettleHaltServer(t)
	if err := s.cfg.SetQMTConfigFor(uid, settleAutoHaltCfg(true, 100, 5)); err != nil {
		t.Fatalf("set cfg: %v", err)
	}
	diff := &store.SettlementDiff{Day: "2027-01-02", UnknownSideCount: 1,
		UnknownSideSamples: []string{"000001.SZ|200|mystery"}}
	if err := s.realDB().SaveSettlementDiff(uid, *diff); err != nil {
		t.Fatalf("save diff: %v", err)
	}
	if halted, _ := s.maybeHaltOnSettleDiff(uid, diff); !halted {
		t.Fatalf("UnknownSideCount>0 应触发自动停单")
	}
}

func boolPtr(v bool) *bool { return &v }
