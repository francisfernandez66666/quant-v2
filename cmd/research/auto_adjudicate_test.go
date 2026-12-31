// auto_adjudicate_test.go §5.17 自动审批命令端到端测试（dry-run / 幂等 / 前置阻断 / 质量门槛）。
// English: end-to-end tests for the auto-adjudicate command (dry-run, idempotency,
// precondition blocking and quality gates).
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

// autoAdjQueueContains 读取账号待同步开关队列并判断是否含指定规则 ID。
func autoAdjQueueContains(t *testing.T, dataDir, uid, ruleID string) bool {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dataDir, "accounts", uid, "pending_switch_sync.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return false
		}
		t.Fatalf("读取队列失败 uid=%s: %v", uid, err)
	}
	var entries []struct {
		RuleID string `json:"rule_id"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("解析队列失败 uid=%s: %v raw=%s", uid, err, raw)
	}
	for _, e := range entries {
		if e.RuleID == ruleID {
			return true
		}
	}
	return false
}

// TestAutoAdjudicateDefaultOnAndAutoSwitchEnqueue §ADJ-OPS：两开关缺键默认开启——
// 缺键 config.json 正式自动审批直接生效并按默认开的 auto_switch 入队两账号；
// 显式 auto_switch_enabled=false 时审批照常但绝不入队；显式 auto_adjudicate_enabled=false 仍阻断。
func TestAutoAdjudicateDefaultOnAndAutoSwitchEnqueue(t *testing.T) {
	cases := []struct {
		name        string
		config      string
		wantApprove bool
		wantQueue   bool
	}{
		{
			name:        "missing_keys_default_on",
			config:      `{"rules":{"research":{}}}`,
			wantApprove: true,
			wantQueue:   true,
		},
		{
			name:        "explicit_auto_switch_false",
			config:      `{"rules":{"research":{"auto_switch_enabled":false}}}`,
			wantApprove: true,
			wantQueue:   false,
		},
		{
			name:        "explicit_auto_adjudicate_false_blocks",
			config:      `{"rules":{"research":{"auto_adjudicate_enabled":false}}}`,
			wantApprove: false,
			wantQueue:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := seedAutoAdjFixture(t, true, "ok", "ok")
			if err := os.WriteFile(filepath.Join(f.dir, "config.json"), []byte(tc.config), 0o600); err != nil {
				t.Fatalf("重写 config.json: %v", err)
			}
			id := f.seedProofCandidate(t, "factor", 0.02, "batch-default")
			sum, err := runAutoAdjudicate(f.db, autoAdjudicateOptions{BatchID: "batch-default", DataDir: f.dir})
			if !tc.wantApprove {
				if err == nil {
					t.Fatalf("显式关闭自动审批时正式执行必须阻断: %+v", sum)
				}
				if c, _ := f.db.CandidateByID(id); c.Status != store.CandProposed {
					t.Fatalf("被阻断时不得推进候选: %+v", c)
				}
			} else {
				if err != nil {
					t.Fatalf("缺省开时正式执行应成功: %v", err)
				}
				if sum.Applied != 1 {
					t.Fatalf("应自动通过 1 条: %+v", sum)
				}
				if c, _ := f.db.CandidateByID(id); c.Status != store.CandApplied || c.AutoDecision != store.CandAutoApproved {
					t.Fatalf("候选未自动通过: %+v", c)
				}
			}
			ruleID := "fac_" + itoaAutoAdj(id)
			for _, uid := range research.SwitchSyncUIDs {
				got := autoAdjQueueContains(t, f.dir, uid, ruleID)
				if got != tc.wantQueue {
					t.Fatalf("uid=%s 队列含 %s=%v 期望 %v", uid, ruleID, got, tc.wantQueue)
				}
			}
		})
	}
}

// itoaAutoAdj 局部 int64 十进制小助手（避免引入额外依赖）。
func itoaAutoAdj(v int64) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	n := v
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// autoAdjFixture 自动审批测试夹具：临时数据目录 + 已开库 + 当前口径/正式审计。
type autoAdjFixture struct {
	dir        string
	db         *store.DB
	basis      research.AdjBasis
	auditID    string
	version    string
	events     string
	sealedPriv ed25519.PrivateKey
	sealedPub  ed25519.PublicKey
}

// seedAutoAdjFixture 构造当前动态口径与一条 formal full ok+shadow ok 审计；
// enabled 决定写入 rules.research.auto_adjudicate_enabled 的配置值。
func seedAutoAdjFixture(t *testing.T, enabled bool, shadowStatus, verdict string) *autoAdjFixture {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "trading.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		db.Close()
		research.ResetAdjBasis()
	})
	cfg := `{"rules":{"research":{"auto_adjudicate_enabled":false}}}`
	if enabled {
		cfg = `{"rules":{"research":{"auto_adjudicate_enabled":true}}}`
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(cfg), 0o600); err != nil {
		t.Fatalf("写 config.json: %v", err)
	}
	// §TQ-MTE-CONTROL：为自动审批测试夹具生成 ed25519 密封回执密钥对并写入公钥路径。
	pub, priv, kerr := ed25519.GenerateKey(rand.Reader)
	if kerr != nil {
		t.Fatalf("generate sealed key: %v", kerr)
	}
	pubPath := filepath.Join(dir, "sealed_ed25519.pub")
	if werr := os.WriteFile(pubPath, []byte(hex.EncodeToString(pub)), 0o600); werr != nil {
		t.Fatalf("write sealed pubkey: %v", werr)
	}
	t.Setenv("RESEARCH_SEALED_PUBKEY", pubPath)
	f := &autoAdjFixture{dir: dir, db: db, version: "dv-auto-001", events: "0123456789abcdef", sealedPriv: priv, sealedPub: pub}
	if err := db.UpsertDataVersion(store.DataVersion{
		Scope: "ths_adj_factor", Version: f.version, BuiltAt: "2026-12-26 10:00:00",
		EventsHash: f.events, LastDate: "20261226", RowCount: 100,
	}); err != nil {
		t.Fatalf("UpsertDataVersion: %v", err)
	}
	if err := research.RefreshAdjBasis(db); err != nil {
		t.Fatalf("RefreshAdjBasis: %v", err)
	}
	basis, ok := research.CurrentAdjBasis()
	if !ok {
		t.Fatal("CurrentAdjBasis 为空")
	}
	f.basis = basis
	if verdict != "" {
		runID, err := db.RecordAuditRun(store.AdjAuditReport{
			DataVersion: f.version, Verdict: verdict, ShadowStatus: shadowStatus,
			ShadowProvider: "daily_pre_close_calendar",
		}, "full")
		if err != nil {
			t.Fatalf("RecordAuditRun: %v", err)
		}
		f.auditID = runID
	}
	return f
}

// seedProofCandidate 以“当前口径 + 正式审计 + 指定 avg_excess”的合格证明种一条候选。
func (f *autoAdjFixture) seedProofCandidate(t *testing.T, kind string, avg float64, batch string) int64 {
	t.Helper()
	factors, weights := "[]", "{}"
	if kind == "factor" {
		factors = `["RDRatio"]`
		weights = `{"weights":{"RDRatio":1.0},"directions":{"RDRatio":1},"buy_threshold":70}`
	}
	id, err := f.db.SaveCandidate(&store.Candidate{
		Kind: kind, Status: store.CandProposed, Factors: factors, Weights: weights,
		AvgExcess: avg, Horizon: 5,
	})
	if err != nil {
		t.Fatalf("SaveCandidate: %v", err)
	}
	if err := f.db.UpdateCandidateBacktestProof(store.CandidateBacktestProof{
		CandidateID: id, AvgExcess: avg,
		// §P1-AUTO-ADJ-LOW-N：合格夹具须带真实有效样本读数（入选 40 ≥ EvidenceMinTriggers=30）。
		Reason: "B4 回测 | B4事件=100 入选=40 反推坏复权股=0 反推未验证行=0", AdjBasis: f.basis.Tag,
		B4DataVersion: f.version, B4AuditRunID: f.auditID, B4Status: "ok",
		B4Horizon: 5, RerunBatchID: batch, B4CompletedAt: "2026-12-26 12:00:00",
	}); err != nil {
		t.Fatalf("UpdateCandidateBacktestProof: %v", err)
	}
	return id
}

// TestAutoAdjudicateDryRunApplyAndIdempotent 覆盖：开关关闭时 dry-run 只读预览；
// 开启后正式执行按 B4 主指标符号通过/驳回/跳过（0、人工锁定），重放同批次幂等。
func TestAutoAdjudicateDryRunApplyAndIdempotent(t *testing.T) {
	f := seedAutoAdjFixture(t, false, "ok", "ok")
	idPos := f.seedProofCandidate(t, "factor", 0.02, "batch-D")
	idNeg := f.seedProofCandidate(t, "factor", -0.015, "batch-D")
	idZero := f.seedProofCandidate(t, "factor", 0, "batch-D")
	idManual := f.seedProofCandidate(t, "factor", 0.03, "batch-D")
	if err := f.db.UpdateCandidateDecisionAudit(store.CandidateDecisionAudit{
		CandidateID: idManual, DecisionSource: "manual", ManualDecidedAt: "2026-12-26 11:00:00",
	}); err != nil {
		t.Fatalf("lock manual: %v", err)
	}
	// 人工决定后 proof 不应变化；状态可保持 proposed 但人工痕迹即锁定。
	// 1) 开关关闭：正式执行整批中止（不写任何东西）。
	if _, err := runAutoAdjudicate(f.db, autoAdjudicateOptions{BatchID: "batch-D", DataDir: f.dir}); err == nil {
		t.Fatal("auto_adjudicate_enabled=false 时正式执行必须阻断")
	}
	cPos, _ := f.db.CandidateByID(idPos)
	if cPos.Status != store.CandProposed {
		t.Fatalf("开关关闭不应改状态: %+v", cPos)
	}
	// 2) 开关关闭时 dry-run 只读预览：给出拟动作、零写入。
	sum, err := runAutoAdjudicate(f.db, autoAdjudicateOptions{BatchID: "batch-D", DataDir: f.dir, DryRun: true})
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if !sum.DryRun || sum.AdjBasis != f.basis.Tag || sum.DataVersion != f.version || sum.AuditRunID != f.auditID {
		t.Fatalf("dry-run 口径/审计头不符: %+v", sum)
	}
	if sum.Approved != 0 || sum.Applied != 1 || sum.Rejected != 1 || sum.Skipped != 2 || sum.Errors != 0 {
		t.Fatalf("dry-run 拟动作计数不符: approved=%d applied=%d rejected=%d skipped=%d errors=%d",
			sum.Approved, sum.Applied, sum.Rejected, sum.Skipped, sum.Errors)
	}
	if c, _ := f.db.CandidateByID(idPos); c.Status != store.CandProposed || c.AutoDecision != "" {
		t.Fatalf("dry-run 不得写库: %+v", c)
	}
	if rows, _ := f.db.ListAutoDecisions("batch-D"); len(rows) != 0 {
		t.Fatalf("dry-run 不得写留档: %d 行", len(rows))
	}
	// 3) 打开开关正式执行。
	if err := os.WriteFile(filepath.Join(f.dir, "config.json"),
		[]byte(`{"rules":{"research":{"auto_adjudicate_enabled":true}}}`), 0o600); err != nil {
		t.Fatalf("enable config: %v", err)
	}
	sum, err = runAutoAdjudicate(f.db, autoAdjudicateOptions{BatchID: "batch-D", DataDir: f.dir})
	if err != nil {
		t.Fatalf("正式执行: %v", err)
	}
	if sum.DryRun || sum.Approved != 0 || sum.Applied != 1 || sum.Rejected != 1 || sum.Skipped != 2 || sum.Errors != 0 {
		t.Fatalf("正式执行计数不符: %+v", sum)
	}
	cPos, _ = f.db.CandidateByID(idPos)
	if cPos.Status != store.CandApplied || cPos.AutoDecision != store.CandAutoApproved || cPos.AutoDecidedAt == "" || cPos.DecisionSource != "auto" {
		t.Fatalf("正收益候选应自动通过: %+v", cPos)
	}
	cNeg, _ := f.db.CandidateByID(idNeg)
	if cNeg.Status != store.CandRejected || cNeg.AutoDecision != store.CandAutoRejected || cNeg.DecisionSource != "auto" {
		t.Fatalf("负收益候选应自动驳回: %+v", cNeg)
	}
	cZero, _ := f.db.CandidateByID(idZero)
	if cZero.Status != store.CandProposed || cZero.AutoDecision != store.SkipReasonZero || cZero.AutoDecidedAt == "" {
		t.Fatalf("0 收益应跳过保留 proposed: %+v", cZero)
	}
	cManual, _ := f.db.CandidateByID(idManual)
	if cManual.Status != store.CandProposed || cManual.DecisionSource != "manual" || cManual.AutoDecision != "" {
		t.Fatalf("人工锁定不得被自动任务改写: %+v", cManual)
	}
	rows, err := f.db.ListAutoDecisions("batch-D")
	if err != nil {
		t.Fatalf("ListAutoDecisions: %v", err)
	}
	// 合格 3 条（正/负/0）各留档；人工锁定不写留档不覆盖。
	if len(rows) != 3 {
		t.Fatalf("留档行数=%d 期望 3: %+v", len(rows), rows)
	}
	actions := map[int64]store.CandidateAutoDecision{}
	for _, r := range rows {
		actions[r.CandidateID] = r
	}
	if r := actions[idPos]; r.Action != store.AutoActApplied || r.NewStatus != store.CandApplied || r.SkipReason != "" {
		t.Fatalf("正收益留档不符: %+v", r)
	}
	if r := actions[idNeg]; r.Action != store.AutoActRejected || r.NewStatus != store.CandRejected {
		t.Fatalf("负收益留档不符: %+v", r)
	}
	if r := actions[idZero]; r.Action != store.AutoActSkipped || r.SkipReason != store.SkipReasonZero {
		t.Fatalf("零收益留档不符: %+v", r)
	}
	// 4) 同批次重放：成功决策（approved/rejected）幂等跳过；skipped 留档不锁死重裁，
	// 0 收益候选重新判 skipped，人工锁候选仍只读跳过；状态/留档行数不变。
	sum2, err := runAutoAdjudicate(f.db, autoAdjudicateOptions{BatchID: "batch-D", DataDir: f.dir})
	if err != nil {
		t.Fatalf("重放: %v", err)
	}
	if sum2.Idempotent != 2 || sum2.Skipped != 2 || sum2.Approved != 0 || sum2.Applied != 0 || sum2.Rejected != 0 || sum2.Errors != 0 {
		t.Fatalf("重放幂等计数不符: %+v", sum2)
	}
	if cPos2, _ := f.db.CandidateByID(idPos); cPos2.Status != store.CandApplied || cPos2.AutoDecision != store.CandAutoApproved {
		t.Fatalf("重放不应二次推进: %+v", cPos2)
	}
	if rows2, _ := f.db.ListAutoDecisions("batch-D"); len(rows2) != 3 {
		t.Fatalf("重放不应新增留档行: %d", len(rows2))
	}
	// 5) 其它批次不在本次范围（不计入报表）。
	other := f.seedProofCandidate(t, "factor", 0.05, "batch-other")
	sum3, err := runAutoAdjudicate(f.db, autoAdjudicateOptions{BatchID: "batch-D", DataDir: f.dir})
	if err != nil {
		t.Fatalf("带其它批次候选重跑: %v", err)
	}
	if len(sum3.Items) != 4 {
		t.Fatalf("本次批次应只包含 4 条候选（含人工锁定）: got %d", len(sum3.Items))
	}
	if co, _ := f.db.CandidateByID(other); co.Status != store.CandProposed || co.AutoDecision != "" {
		t.Fatalf("其它批次候选不应被裁决: %+v", co)
	}
}

// TestAutoAdjudicatePreconditionsBlock 前置整批阻断：缺审计 / verdict 非 ok /
// shadow mismatch 或 NULL / 口径缺失 / 审计引用伪造，任一失败不得写入候选。
func TestAutoAdjudicatePreconditionsBlock(t *testing.T) {
	// 缺当前数据版本 → RefreshAdjBasis 失败。
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "trading.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close(); research.ResetAdjBasis() })
	if err := os.WriteFile(filepath.Join(dir, "config.json"),
		[]byte(`{"rules":{"research":{"auto_adjudicate_enabled":true}}}`), 0o600); err != nil {
		t.Fatalf("config: %v", err)
	}
	if _, err := runAutoAdjudicate(db, autoAdjudicateOptions{BatchID: "b", DataDir: dir}); err == nil {
		t.Fatal("缺数据版本应阻断")
	}

	// verdict=warn 阻断整批。
	fw := seedAutoAdjFixture(t, true, "ok", "warn")
	fw.seedProofCandidate(t, "factor", 0.02, "b")
	if _, err := runAutoAdjudicate(fw.db, autoAdjudicateOptions{BatchID: "b", DataDir: fw.dir}); err == nil {
		t.Fatal("verdict=warn 应阻断")
	}
	if rows, _ := fw.db.ListAutoDecisions("b"); len(rows) != 0 {
		t.Fatalf("阻断时不得写留档: %d", len(rows))
	}

	// shadow mismatch 阻断整批。
	fm := seedAutoAdjFixture(t, true, "mismatch", "ok")
	fm.seedProofCandidate(t, "factor", 0.02, "b")
	if _, err := runAutoAdjudicate(fm.db, autoAdjudicateOptions{BatchID: "b", DataDir: fm.dir}); err == nil {
		t.Fatal("shadow mismatch 应阻断")
	}

	// shadow 为空（从未做影子对账）阻断整批。
	fe := seedAutoAdjFixture(t, true, "", "ok")
	fe.seedProofCandidate(t, "factor", 0.02, "b")
	if _, err := runAutoAdjudicate(fe.db, autoAdjudicateOptions{BatchID: "b", DataDir: fe.dir}); err == nil {
		t.Fatal("shadow_status 为空应阻断")
	}

	// shadow unavailable 允许（记 SLA 缺口但不阻断）。
	fu := seedAutoAdjFixture(t, true, "unavailable", "ok")
	id := fu.seedProofCandidate(t, "factor", 0.02, "b")
	sum, err := runAutoAdjudicate(fu.db, autoAdjudicateOptions{BatchID: "b", DataDir: fu.dir})
	if err != nil {
		t.Fatalf("shadow unavailable 不应阻断: %v", err)
	}
	if sum.Applied != 1 {
		t.Fatalf("应完成 1 条自动通过: %+v", sum)
	}
	if c, _ := fu.db.CandidateByID(id); c.Status != store.CandApplied {
		t.Fatalf("候选未通过: %+v", c)
	}

	// 缺审计记录（verdict="" 不落审计）阻断整批。
	fn := seedAutoAdjFixture(t, true, "ok", "")
	fn.seedProofCandidate(t, "factor", 0.02, "b")
	if _, err := runAutoAdjudicate(fn.db, autoAdjudicateOptions{BatchID: "b", DataDir: fn.dir}); err == nil {
		t.Fatal("缺当前正式 full 审计应阻断")
	}
}

// TestAutoAdjudicateApplyFailureLeavesStatus Apply 失败时状态不变、记录 error 留档，
// 修复阻碍后同批次同一唯一键可重试成功（失败留档不永久占位）。
func TestAutoAdjudicateApplyFailureLeavesStatus(t *testing.T) {
	f := seedAutoAdjFixture(t, true, "ok", "ok")
	id := f.seedProofCandidate(t, "factor", 0.02, "batch-fail")
	// 造 Apply 失败：applied_factors.json 路径被目录占用，读取战法库返回错误。
	blocked := filepath.Join(f.dir, "applied_factors.json")
	if err := os.Mkdir(blocked, 0o755); err != nil {
		t.Fatalf("mk obstructions: %v", err)
	}
	sum, err := runAutoAdjudicate(f.db, autoAdjudicateOptions{BatchID: "batch-fail", DataDir: f.dir})
	if err != nil {
		t.Fatalf("Apply 失败不应中止整批: %v", err)
	}
	if sum.Errors != 1 || sum.Applied != 0 || sum.Approved != 0 || len(sum.Items) != 1 {
		t.Fatalf("Apply 失败汇总不符: %+v", sum)
	}
	it := sum.Items[0]
	if it.Action != store.AutoActSkipped || it.Reason != "decision_failed" || it.Error == "" {
		t.Fatalf("失败项留痕不符: %+v", it)
	}
	c, err := f.db.CandidateByID(id)
	if err != nil || c.Status != store.CandProposed || c.DecisionSource != "" || c.AutoDecision != "" {
		t.Fatalf("Apply 失败不得推进候选状态: %+v err=%v", c, err)
	}
	row, err := f.db.AutoDecisionRow("batch-fail", id, f.basis.Tag, f.version)
	if err != nil || row == nil || row.Status != "error" || row.Action != store.AutoActSkipped ||
		row.SkipReason != "decision_failed" || row.Error == "" {
		t.Fatalf("失败留档不符: %+v err=%v", row, err)
	}
	// 解除阻碍后重试：不得被上一次 error 行判幂等，应更新同一行为 ok 并推进候选到 applied。
	if err := os.RemoveAll(blocked); err != nil {
		t.Fatalf("remove obstruction: %v", err)
	}
	sum2, err := runAutoAdjudicate(f.db, autoAdjudicateOptions{BatchID: "batch-fail", DataDir: f.dir})
	if err != nil {
		t.Fatalf("重试: %v", err)
	}
	if sum2.Errors != 0 || sum2.Applied != 1 || sum2.Idempotent != 0 {
		t.Fatalf("重试汇总不符: %+v", sum2)
	}
	c2, _ := f.db.CandidateByID(id)
	if c2.Status != store.CandApplied || c2.AutoDecision != store.CandAutoApproved {
		t.Fatalf("重试后候选应为 applied: %+v", c2)
	}
	row2, _ := f.db.AutoDecisionRow("batch-fail", id, f.basis.Tag, f.version)
	if row2 == nil || row2.Status != "ok" || row2.Action != store.AutoActApplied || row2.Error != "" {
		t.Fatalf("重试后留档应更新为 ok: %+v", row2)
	}
	if rows, _ := f.db.ListAutoDecisions("batch-fail"); len(rows) != 1 {
		t.Fatalf("同一唯一键应保持单行: %d", len(rows))
	}
}

// TestAutoAdjudicateQualityGates 候选级资格门槛：旧口径/旧版本/伪造审计引用/
// b4_status 非 ok/质量计数非零/reason 反推坏复权计数非零/缺指标(Inf/NaN 不可入库，改用
// 缺证明字段) 全部 skipped_ineligible 且保持 proposed，不进入符号裁决。
func TestAutoAdjudicateQualityGates(t *testing.T) {
	f := seedAutoAdjFixture(t, true, "ok", "ok")
	mk := func(mut func(*store.CandidateBacktestProof), reason string) int64 {
		id, err := f.db.SaveCandidate(&store.Candidate{
			Kind: "factor", Status: store.CandProposed, AvgExcess: 0.02, Horizon: 5,
			// §P1-AUTO-ADJ-LOW-N：合格样本基线（入选 40 ≥ 30），各用例仍各自测原质量门槛。
			Reason:  "B4事件=100 入选=40 " + reason,
			Factors: `["RDRatio"]`, Weights: `{"weights":{"RDRatio":1.0},"directions":{"RDRatio":1},"buy_threshold":70}`,
		})
		if err != nil {
			t.Fatalf("SaveCandidate: %v", err)
		}
		p := store.CandidateBacktestProof{
			CandidateID: id, AvgExcess: 0.02, Reason: "B4事件=100 入选=40 " + reason, AdjBasis: f.basis.Tag,
			B4DataVersion: f.version, B4AuditRunID: f.auditID, B4Status: "ok",
			B4Horizon: 5, RerunBatchID: "batch-q",
		}
		if mut != nil {
			mut(&p)
		}
		if err := f.db.UpdateCandidateBacktestProof(p); err != nil {
			t.Fatalf("UpdateCandidateBacktestProof: %v", err)
		}
		return id
	}
	oldBasis := mk(func(p *store.CandidateBacktestProof) { p.AdjBasis = "hfq-forward-fill-1" }, "")
	oldDV := mk(func(p *store.CandidateBacktestProof) { p.B4DataVersion = "dv-old" }, "")
	fakeAudit := mk(func(p *store.CandidateBacktestProof) { p.B4AuditRunID = "adj-forged-run" }, "")
	noAudit := mk(func(p *store.CandidateBacktestProof) { p.B4AuditRunID = "" }, "")
	badStatus := mk(func(p *store.CandidateBacktestProof) { p.B4Status = "failed" }, "")
	badStocks := mk(func(p *store.CandidateBacktestProof) { p.B4BadAdjStocks = 1 }, "")
	badSkipped := mk(func(p *store.CandidateBacktestProof) { p.B4SkippedEventsBadAdj = 2 }, "")
	badReason := mk(nil, "B4 回测 | 反推坏复权股=2 反推未验证行=0")
	badReasonUnv := mk(nil, "B4 回测 | 反推坏复权股=0 反推未验证行=1")
	idOK := mk(nil, "B4 回测 | 反推坏复权股=0 反推未验证行=0")
	// reason 中没有反推字段（不适用）应放行。
	idNoTag := mk(nil, "B4 回测 | 其他说明")

	sum, err := runAutoAdjudicate(f.db, autoAdjudicateOptions{BatchID: "batch-q", DataDir: f.dir})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if sum.Applied != 2 || sum.Skipped != 9 || sum.Errors != 0 {
		t.Fatalf("质量门槛计数不符: approved=%d skipped=%d errors=%d", sum.Approved, sum.Skipped, sum.Errors)
	}
	skipByID := map[int64]string{}
	for _, it := range sum.Items {
		if it.Action == store.AutoActSkipped {
			skipByID[it.CandidateID] = it.Reason
		}
	}
	expectReason := map[int64]string{
		oldBasis:     "adj_basis_mismatch",
		oldDV:        "data_version_mismatch",
		fakeAudit:    "audit_run_not_formal_full_ok",
		noAudit:      "missing_audit_run_id",
		badStatus:    "b4_status_not_ok",
		badStocks:    "bad_adj_stocks_nonzero",
		badSkipped:   "skipped_events_bad_adj_nonzero",
		badReason:    "reason_bad_adj_nonzero",
		badReasonUnv: "reason_unverified_nonzero",
	}
	for id, want := range expectReason {
		if skipByID[id] != want {
			t.Fatalf("候选 #%d 跳过原因=%q 期望 %q", id, skipByID[id], want)
		}
		c, _ := f.db.CandidateByID(id)
		if c.Status != store.CandProposed || c.AutoDecision != store.SkipIneligible || c.AutoDecidedAt == "" {
			t.Fatalf("不合格候选 #%d 应保持 proposed 并记 skipped_ineligible: %+v", id, c)
		}
	}
	for _, id := range []int64{idOK, idNoTag} {
		c, _ := f.db.CandidateByID(id)
		if c.Status != store.CandApplied || c.AutoDecision != store.CandAutoApproved {
			t.Fatalf("合格候选 #%d 应自动通过: %+v", id, c)
		}
	}
	// 留档：9 跳过 + 2 通过 = 11 行。
	rows, _ := f.db.ListAutoDecisions("batch-q")
	if len(rows) != 11 {
		t.Fatalf("留档行数=%d 期望 11", len(rows))
	}
	// 检查留档 skip_reason 枚举与详情。
	skipRows := 0
	for _, r := range rows {
		if r.Action == store.AutoActSkipped {
			skipRows++
			if r.SkipReason != store.SkipIneligible {
				t.Fatalf("不合格留档 skip_reason=%q 期望 %q", r.SkipReason, store.SkipIneligible)
			}
		}
	}
	if skipRows != 9 {
		t.Fatalf("跳过留档数=%d 期望 9", skipRows)
	}
}

// seedMTEForCandidate §TQ-MTE-CONTROL：为候选种一份合法预注册账本与签名密封回执。
func (f *autoAdjFixture) seedMTEForCandidate(t *testing.T, id int64) (string, *int, *float64) {
	t.Helper()
	contract := fmt.Sprintf("contract-%d", id)
	specHash := "spec-" + contract
	datasetHash := "dataset-" + contract
	lockedAt := "2026-12-30 10:00:00"
	if err := f.db.LockTrialSpecs(contract, []store.TrialSpec{{
		ResearchContractID: contract, SpecHash: specHash, DatasetHash: datasetHash,
		CodeSHA: "code-sha", FoldsHash: "folds-sha", AxesJSON: "{}", LockedAt: lockedAt,
	}}, lockedAt); err != nil {
		t.Fatalf("LockTrialSpecs: %v", err)
	}
	if err := f.db.AppendTrialResult(store.TrialResult{
		TrialID: "trial-" + contract, ResearchContractID: contract, SpecHash: specHash,
		ReturnVectorHash: "ret-" + contract, Status: "ok", CreatedAt: lockedAt,
	}); err != nil {
		t.Fatalf("AppendTrialResult: %v", err)
	}
	nEff := 1
	hw := 0.97
	if err := f.db.CASUpdateMTEState(contract, &nEff, &hw, "trial-"+contract, "", lockedAt); err != nil {
		t.Fatalf("CASUpdateMTEState: %v", err)
	}
	rr := research.SealedReceipt{
		SealedSetID: "set-" + contract, ResearchContractID: contract,
		SpecManifestHash: "manifest-" + contract, DatasetHash: datasetHash,
		RunnerSHA: "runner-sha", OOSHash: "oos-" + contract,
		SealedPass: true, ReasonCode: "ok", EvaluatedAt: "2026-12-30 11:00:00",
	}
	rr.Signature = research.SignSealedReceipt(rr, f.sealedPriv)
	row := store.SealedReceiptRow{
		SealedSetID: rr.SealedSetID, ResearchContractID: rr.ResearchContractID,
		SpecManifestHash: rr.SpecManifestHash, DatasetHash: rr.DatasetHash,
		RunnerSHA: rr.RunnerSHA, OOSHash: rr.OOSHash, SealedPass: true,
		ReasonCode: rr.ReasonCode, Signature: rr.Signature, EvaluatedAt: rr.EvaluatedAt,
	}
	if err := f.db.RecordSealedReceipt(row, "2026-12-30 11:00:00"); err != nil {
		t.Fatalf("RecordSealedReceipt: %v", err)
	}
	return contract, &nEff, &hw
}

// seedNonFactorCandidate §445：种一条非 factor 候选并挂一份可变的回放证据任务。
func (f *autoAdjFixture) seedNonFactorCandidate(t *testing.T, kind, factors string, mutate func(*research.CandidateEvidence)) int64 {
	t.Helper()
	params := `{}`
	if kind == "pattern" {
		params = `{}`
	}
	id, err := f.db.SaveCandidate(&store.Candidate{
		Kind: kind, Status: store.CandProposed, Factors: factors, Weights: "{}", Params: params, Horizon: 5,
	})
	if err != nil {
		t.Fatalf("SaveCandidate: %v", err)
	}
	contract, nEff, hw := f.seedMTEForCandidate(t, id)
	mteOK := true
	ev := &research.CandidateEvidence{
		CandidateID:         id,
		ResearchContractID:  contract,
		NEff:                nEff,
		HighWaterBar:        hw,
		MTEChecked:          &mteOK,
		SealedEvaluated:     &mteOK,
		AdjBasisCurrent:     f.basis.Tag,
		WindowStart:         "2025-07-01",
		WindowEnd:           "2026-06-30",
		NOOS:                80,
		MinTriggers:         research.EvidenceMinTriggers,
		ExpectancyOOSPct:    0.2,
		TOOS:                3.6,
		DSROOS:              0.993790334674,
		TestedCombos:        5,
		PValueBonf:          0.01,
		SharpeOOS:           2.5,
		MDDOOS:              8,
		CalmarOOS:           1.2,
		Expectancy2xCostPct: 0.12,
		CorrExisting:        0.3,
		WFE:                 0.8,
		OOSStart:            "2026-01-01",
		OOSEnd:              "2026-05-01",
		PBO:                 0.1,
		TrialsPrescreen:     1,
		TrialsGreedy:        1,
		TrialsCoord:         1,
		TrialsRounds:        1,
		VerifyOK:            boolPtrAutoAdj(true),
		ParetoOK:            boolPtrAutoAdj(true),
		WinRate:             55,
		ProfitFactor:        1.5,
	}
	if mutate != nil {
		mutate(ev)
	}
	body, merr := json.Marshal(ev)
	if merr != nil {
		t.Fatalf("marshal evidence: %v", merr)
	}
	tid, terr := f.db.EnqueueResearchTask(&store.ResearchTask{
		Type: store.TaskBacktestStrategy, RefID: id, Status: store.TaskDone,
		ResultNum: ev.TOOS, ResultText: string(body), Payload: `{"candidate_id":1}`,
	})
	if terr != nil {
		t.Fatalf("EnqueueResearchTask: %v", terr)
	}
	_ = tid
	return id
}

// boolPtrAutoAdj 局部布尔指针（避免依赖测试文件外 helper）。
func boolPtrAutoAdj(v bool) *bool { return &v }

// TestAutoAdjudicateNonFactorEligibility §445 E4/E8/E10：非 factor 走证据包资格闸（不借用 B4 run_id），
// 证据陈旧/低样本/holdout 复用/校正缺失/成本转负/高相关均跳过并留细因，合格 pattern 自动通过并落盘。
func TestAutoAdjudicateNonFactorEligibility(t *testing.T) {
	f := seedAutoAdjFixture(t, true, "ok", "ok")
	patternFactors := `[{"factor":"RDRatio","min":1}]`
	good := f.seedNonFactorCandidate(t, "pattern", patternFactors, nil)
	staleID := f.seedNonFactorCandidate(t, "pattern", patternFactors, func(e *research.CandidateEvidence) { e.CandidateID = 999999 })
	oldBasis := f.seedNonFactorCandidate(t, "pattern", patternFactors, func(e *research.CandidateEvidence) { e.AdjBasisCurrent = "hfq-forward-fill-1" })
	lowN := f.seedNonFactorCandidate(t, "pattern", patternFactors, func(e *research.CandidateEvidence) { e.NOOS = 5 })
	holdout := f.seedNonFactorCandidate(t, "pattern", patternFactors, func(e *research.CandidateEvidence) { e.HoldoutUsed = true })
	badP := f.seedNonFactorCandidate(t, "pattern", patternFactors, func(e *research.CandidateEvidence) { e.PValueBonf = 0 })
	badCost := f.seedNonFactorCandidate(t, "pattern", patternFactors, func(e *research.CandidateEvidence) { e.Expectancy2xCostPct = 0 })
	corr := f.seedNonFactorCandidate(t, "pattern", patternFactors, func(e *research.CandidateEvidence) { e.CorrExisting = 0.95; e.IncSharpe = 0 })
	neg := f.seedNonFactorCandidate(t, "pattern", patternFactors, func(e *research.CandidateEvidence) { e.TOOS = -0.5 })

	// 中文：执行一轮自动裁决并汇总结果，用于断言 skipped 细因、拒绝细因与应用动作。
	sum, err := runAutoAdjudicate(f.db, autoAdjudicateOptions{DataDir: f.dir})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	byID := map[int64]autoAdjudicateItem{}
	for _, it := range sum.Items {
		byID[it.CandidateID] = it
	}
	expectSkip := map[int64]string{
		staleID: "evidence_stale", oldBasis: "evidence_stale", lowN: "insufficient_triggers",
		holdout: "holdout_reused", badP: "mcc_not_significant", badCost: "cost_2x_negative",
		corr: "redundant_correlation",
	}
	for id, want := range expectSkip {
		it := byID[id]
		if it.Action != store.AutoActSkipped || it.Reason != want {
			t.Fatalf("候选 #%d 跳过细因=%q action=%q 期望 %q skipped", id, it.Reason, it.Action, want)
		}
	}
	if it := byID[neg]; it.Action != store.AutoActRejected || it.Reason != "core_metric_below_gate" {
		t.Fatalf("负 t_oos pattern 应驳回并留细因: %+v", it)
	}
	if it := byID[good]; it.Action != store.AutoActApplied {
		t.Fatalf("合格 pattern 应应用: %+v", it)
	}
	if c, _ := f.db.CandidateByID(good); c.Status != store.CandApplied || c.AutoDecision != store.CandAutoApproved {
		t.Fatalf("合格 pattern 状态不对: %+v", c)
	}
	if c, _ := f.db.CandidateByID(neg); c.Status != store.CandRejected || c.AutoDecision != store.CandAutoRejected {
		t.Fatalf("负 t_oos pattern 状态不对: %+v", c)
	}
}
