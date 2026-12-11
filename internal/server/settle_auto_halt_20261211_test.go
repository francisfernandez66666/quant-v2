// settle_auto_halt_20261211_test.go — §OPS-MATURITY ④ 对账差异联动停单的行为锁（2026-12-11）。
//
// 这条腿是"真钱级"的判据，失效形态两头都危险：
//
//	① 该停不停（容忍阈值写反 / 只看行级差异漏掉现金差）⇒ 差异已发生却继续新开仓；
//	② 不该停却停（缺省就把告警当停机用）⇒ 一次普通告警把全账号摁死。
//
// 本文件同时钉住四件事：
//   - subst 的**两个维度**都要成立判定：行级条数超阈 **或** 现金差绝对值超阈；
//   - 只有账号显式开 settle_diff_auto_halt 才真正停单，缺省只告警；
//   - 停单后**必须**把处置结论回写该日对账行的独立列 auto_halted（读面靠它区分"已停单/仅告警"）；
//   - 已处于停单态时不重复停（避免重复 HaltAll 刷审计）。
//
// 另外把"0/负值＝严格"这条 §10.1 例外单独锁一遍：容忍值 0 不是"关掉该维"，而是"任何一分钱/任何一条都算"。
// English: behavior locks for the settle-diff auto-halt leg — both dimensions (row count / cash diff),
// opt-in gating (alert-only by default), the persisted auto_halted处置 column, and no re-halt when
// already halted. Zero/negative tolerances mean STRICT, not "disable this dimension".
package server

import (
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/store"
)

// settleAutoHaltCfg 构造一份带对账容忍参数的 QMT 配置（其余字段取默认）。
func settleAutoHaltCfg(autoHalt bool, cashTol float64, minMismatch int) *config.QMTConfig {
	on := autoHalt
	return &config.QMTConfig{
		Enabled: true,
		RiskGate: config.RiskGateConfig{
			SettleDiffAutoHalt:    &on,
			SettleDiffCashTolYuan: cashTol,
			SettleDiffMinMismatch: minMismatch,
		},
	}
}

// newSettleHaltServer 建一套真 cfg + 真 live.db 的 Server（复用 admin 测试基座）。
func newSettleHaltServer(t *testing.T) (*Server, string) {
	t.Helper()
	s, admin := newAdminTestServer(t)
	db, err := store.Open(filepath.Join(t.TempDir(), "live.db"))
	if err != nil {
		t.Fatalf("open live db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	s.liveDB = db
	return s, admin.ID
}

// TestMaybeHaltOnSettleDiffDimensions 行级差异与现金差各自都能触发停单。
func TestMaybeHaltOnSettleDiffDimensions(t *testing.T) {
	s, uid := newSettleHaltServer(t)

	// 行级：容忍 1 条，实际 2 条（缺失 1 + 不符 1）⇒ 停单。现金差控制在阈值内。
	cfg := settleAutoHaltCfg(true, 1000, 1)
	if err := s.cfg.SetQMTConfigFor(uid, cfg); err != nil {
		t.Fatalf("set cfg: %v", err)
	}
	diff := &store.SettlementDiff{
		Day:            "2026-12-11",
		MissingInLocal: []string{"600519.SH"},
		Mismatch:       []string{"000001.SZ"},
		CashDiff:       1,
	}
	if err := s.realDB().SaveSettlementDiff(uid, *diff); err != nil {
		t.Fatalf("save diff: %v", err)
	}
	halted, _ := s.maybeHaltOnSettleDiff(uid, diff)
	if !halted {
		t.Fatalf("行级超阈（2 > 1）应触发停单，实际未停")
	}
	if got := s.cfg.GetQMTConfigFor(uid).Halted; !got {
		t.Fatalf("停单后 cfg.Halted 未持久化")
	}
	// 处置结论必须回写该日对账行（读面 auto_halted 靠这列）。
	if diffs, err := s.realDB().ListSettlementDiffs(5); err != nil || len(diffs) == 0 {
		t.Fatalf("list diffs: %v len=%d", err, len(diffs))
	} else if !diffs[0].AutoHalted {
		t.Fatalf("auto_halted 处置列未回写为 true")
	}
	if g, ok := metrics.GetGauge("settle_auto_halt_count"); !ok || g != 1 {
		t.Fatalf("量规 settle_auto_halt_count 期望 1，实际 %d(ok=%v)", g, ok)
	}

	// 现金差：行级 0 条（容忍 5），但现金差 200 > 100 ⇒ 同样停单。
	s2, uid2 := newSettleHaltServer(t)
	if err := s2.cfg.SetQMTConfigFor(uid2, settleAutoHaltCfg(true, 100, 5)); err != nil {
		t.Fatalf("set cfg2: %v", err)
	}
	diff2 := &store.SettlementDiff{Day: "2026-12-11", CashDiff: 200}
	if err := s2.realDB().SaveSettlementDiff(uid2, *diff2); err != nil {
		t.Fatalf("save diff2: %v", err)
	}
	if halted2, _ := s2.maybeHaltOnSettleDiff(uid2, diff2); !halted2 {
		t.Fatalf("现金差超阈（200 > 100）应触发停单，实际未停")
	}
}

// TestMaybeHaltOnSettleDiffWithinTolerance 两维都在容忍内 ⇒ 不停单，量规保持 0。
func TestMaybeHaltOnSettleDiffWithinTolerance(t *testing.T) {
	s, uid := newSettleHaltServer(t)
	if err := s.cfg.SetQMTConfigFor(uid, settleAutoHaltCfg(true, 100, 2)); err != nil {
		t.Fatalf("set cfg: %v", err)
	}
	// 行级 1 条（容忍 2）、现金差 5（容忍 100）⇒ 两维都未超。
	diff := &store.SettlementDiff{Day: "2026-12-11", MissingInLocal: []string{"600519.SH"}, CashDiff: 5}
	if err := s.realDB().SaveSettlementDiff(uid, *diff); err != nil {
		t.Fatalf("save diff: %v", err)
	}
	halted, cancelled := s.maybeHaltOnSettleDiff(uid, diff)
	if halted || cancelled != 0 {
		t.Fatalf("两维均在容忍内不许停单，实际 halted=%v cancelled=%d", halted, cancelled)
	}
	if got := s.cfg.GetQMTConfigFor(uid).Halted; got {
		t.Fatalf("未超阈却把 cfg.Halted 置了位")
	}
	if g, ok := metrics.GetGauge("settle_auto_halt_count"); ok && g != 0 {
		t.Fatalf("未停单时量规应为 0，实际 %d", g)
	}
}

// TestMaybeHaltOnSettleDiffOptInDefaultFalse 缺省只告警：即使实质差异也不停单。
func TestMaybeHaltOnSettleDiffOptInDefaultFalse(t *testing.T) {
	s, uid := newSettleHaltServer(t)
	// 显式关（指针 false）与缺省 nil 都应只告警。
	for _, mode := range []string{"nil", "false"} {
		cfg := &config.QMTConfig{Enabled: true, RiskGate: config.RiskGateConfig{SettleDiffCashTolYuan: 1}}
		if mode == "false" {
			off := false
			cfg.RiskGate.SettleDiffAutoHalt = &off
		}
		if err := s.cfg.SetQMTConfigFor(uid, cfg); err != nil {
			t.Fatalf("mode=%s set cfg: %v", mode, err)
		}
		diff := &store.SettlementDiff{Day: "2026-12-11", MissingInLocal: []string{"600519.SH", "000001.SZ"}, CashDiff: 999}
		halted, _ := s.maybeHaltOnSettleDiff(uid, diff)
		if halted {
			t.Fatalf("mode=%s 未开自动停单，实质差异也只许告警，实际却停了", mode)
		}
		if got := s.cfg.GetQMTConfigFor(uid).Halted; got {
			t.Fatalf("mode=%s 未开自动停单却置了 Halted", mode)
		}
	}
}

// TestMaybeHaltOnSettleDiffNoReHalt 已处于停单态时不重复停（返回 true 但撤销 0 笔）。
func TestMaybeHaltOnSettleDiffNoReHalt(t *testing.T) {
	s, uid := newSettleHaltServer(t)
	cfg := settleAutoHaltCfg(true, 1, 0)
	cfg.Halted = true // 已停单
	if err := s.cfg.SetQMTConfigFor(uid, cfg); err != nil {
		t.Fatalf("set cfg: %v", err)
	}
	diff := &store.SettlementDiff{Day: "2026-12-11", MissingInLocal: []string{"600519.SH"}}
	halted, cancelled := s.maybeHaltOnSettleDiff(uid, diff)
	if !halted {
		t.Fatalf("已停单态应回显 halted=true")
	}
	if cancelled != 0 {
		t.Fatalf("已停单态不许重复 HaltAll，实际撤销 %d 笔", cancelled)
	}
}

// TestMaybeHaltOnSettleDiffStrictZero 0/负容忍＝严格（任何一条/任何一分钱都算），不是关掉该维。
func TestMaybeHaltOnSettleDiffStrictZero(t *testing.T) {
	s, uid := newSettleHaltServer(t)
	// 全零容忍（等价于 §10.1 的严格默认）。
	if err := s.cfg.SetQMTConfigFor(uid, settleAutoHaltCfg(true, 0, 0)); err != nil {
		t.Fatalf("set cfg: %v", err)
	}
	// 单条行级差异（1 > 0）就要停。
	diff := &store.SettlementDiff{Day: "2026-12-11", ExtraInLocal: []string{"000001.SZ"}}
	if halted, _ := s.maybeHaltOnSettleDiff(uid, diff); !halted {
		t.Fatalf("0 容忍应严格：一条行级差异即停单")
	}

	// 一条差异都没有、现金差为 0 ⇒ 无实质差异，不停（0 不会把"没有差异"也判成差异）。
	s2, uid2 := newSettleHaltServer(t)
	if err := s2.cfg.SetQMTConfigFor(uid2, settleAutoHaltCfg(true, 0, 0)); err != nil {
		t.Fatalf("set cfg2: %v", err)
	}
	empty := &store.SettlementDiff{Day: "2026-12-11", CashDiff: 0}
	if halted, _ := s2.maybeHaltOnSettleDiff(uid2, empty); halted {
		t.Fatalf("零差异不许停单")
	}

	// 负容忍收敛为 0 仍然是严格（accessor 的 <0⇒0），一条差异照样停。
	s3, uid3 := newSettleHaltServer(t)
	if err := s3.cfg.SetQMTConfigFor(uid3, settleAutoHaltCfg(true, -5, -1)); err != nil {
		t.Fatalf("set cfg3: %v", err)
	}
	one := &store.SettlementDiff{Day: "2026-12-11", MissingInLocal: []string{"600519.SH"}}
	if halted, _ := s3.maybeHaltOnSettleDiff(uid3, one); !halted {
		t.Fatalf("负容忍应收敛为 0（严格）：一条差异即停单")
	}
}

// TestMaybeHaltOnSettleDiffNilDiff nil 差异（未验证/网关没连）不许停单，且量规复位。
func TestMaybeHaltOnSettleDiffNilDiff(t *testing.T) {
	s, uid := newSettleHaltServer(t)
	metrics.SetGauge("settle_auto_halt_count", 1) // 预置上次的 1，验证本轮会复位
	if err := s.cfg.SetQMTConfigFor(uid, settleAutoHaltCfg(true, 0, 0)); err != nil {
		t.Fatalf("set cfg: %v", err)
	}
	halted, cancelled := s.maybeHaltOnSettleDiff(uid, nil)
	if halted || cancelled != 0 {
		t.Fatalf("nil diff 不许停单，实际 halted=%v cancelled=%d", halted, cancelled)
	}
	if g, ok := metrics.GetGauge("settle_auto_halt_count"); !ok || g != 0 {
		t.Fatalf("nil diff 应把量规复位为 0，实际 %d(ok=%v)", g, ok)
	}
}
