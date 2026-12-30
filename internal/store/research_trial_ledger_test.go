// research_trial_ledger_test.go §TQ-MTE-CONTROL（2026-12-30）：试验账本 append-only 与状态 CAS 单调。
// English: append-only ledger triggers/API and monotonic state CAS tests.
package store

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// TestTrialLedgerAppendOnly 重复同 trial/hash 幂等；相同 trial_id 不同 hash 冲突；
// 数据库触发器/存储 API 拒绝 UPDATE/DELETE；state 更新 CAS 单调。
func TestTrialLedgerAppendOnly(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	contract := "contract-1"
	spec := TrialSpec{
		ResearchContractID: contract, SpecHash: "spec-a", DatasetHash: "ds-1",
		CodeSHA: "code-1", FoldsHash: "folds-1", AxesJSON: `{"horizon":"5"}`,
		LockedAt: "2026-12-30 10:00:00",
	}
	if err := db.LockTrialSpecs(contract, []TrialSpec{spec}, spec.LockedAt); err != nil {
		t.Fatalf("LockTrialSpecs: %v", err)
	}
	if err := db.LockTrialSpecs(contract, []TrialSpec{spec}, spec.LockedAt); err != nil {
		t.Fatalf("幂等锁定应成功: %v", err)
	}
	extra := spec
	extra.SpecHash = "spec-b"
	if err := db.LockTrialSpecs(contract, []TrialSpec{spec, extra}, spec.LockedAt); !errors.Is(err, ErrTrialSpecsLocked) {
		t.Fatalf("锁定后新增 spec 应拒绝: %v", err)
	}
	changed := spec
	changed.DatasetHash = "ds-2"
	if err := db.LockTrialSpecs(contract, []TrialSpec{changed}, spec.LockedAt); !errors.Is(err, ErrTrialSpecsLocked) {
		t.Fatalf("锁定后改 hash 应拒绝: %v", err)
	}
	if n, err := db.CountTrialSpecs(contract); err != nil || n != 1 {
		t.Fatalf("CountTrialSpecs=%d err=%v", n, err)
	}

	res := TrialResult{
		TrialID: "trial-1", ResearchContractID: contract, SpecHash: "spec-a",
		ReturnVectorHash: "ret-hash-1", Status: "ok", CreatedAt: "2026-12-30 10:01:00",
	}
	if err := db.AppendTrialResult(res); err != nil {
		t.Fatalf("AppendTrialResult: %v", err)
	}
	if err := db.AppendTrialResult(res); err != nil {
		t.Fatalf("同 trial/hash 幂等应成功: %v", err)
	}
	conflict := res
	conflict.ReturnVectorHash = "ret-hash-2"
	if err := db.AppendTrialResult(conflict); !errors.Is(err, ErrTrialResultConflict) {
		t.Fatalf("同 trial_id 不同 hash 应冲突: %v", err)
	}

	// 触发器拒绝 UPDATE/DELETE。
	for _, q := range []string{
		`UPDATE research_trial_specs SET dataset_hash='x' WHERE research_contract_id='contract-1'`,
		`DELETE FROM research_trial_specs WHERE research_contract_id='contract-1'`,
		`UPDATE research_trial_results SET status='bad' WHERE trial_id='trial-1'`,
		`DELETE FROM research_trial_results WHERE trial_id='trial-1'`,
	} {
		if _, err := db.db.Exec(q); err == nil || !strings.Contains(strings.ToLower(err.Error()), "append-only") {
			t.Fatalf("append-only 触发器未拒绝 %q: %v", q, err)
		}
	}

	// CAS 状态单调高水位。
	hw1, hw2, hwBad := 0.5, 0.8, 0.4
	neff := 2
	if err := db.CASUpdateMTEState(contract, &neff, &hw1, "trial-1", "", "2026-12-30 10:02:00"); err != nil {
		t.Fatalf("CAS initial: %v", err)
	}
	if err := db.CASUpdateMTEState(contract, nil, &hw2, "trial-1", "", "2026-12-30 10:03:00"); err != nil {
		t.Fatalf("CAS raise: %v", err)
	}
	if err := db.CASUpdateMTEState(contract, nil, &hwBad, "trial-1", "", "2026-12-30 10:04:00"); !errors.Is(err, ErrMTEStateConflict) {
		t.Fatalf("高水位回退应冲突: %v", err)
	}
	if _, err := db.db.Exec(`UPDATE research_mte_state SET high_water_bar=0.1 WHERE research_contract_id=?`, contract); err == nil {
		t.Fatal("数据库触发器应拒绝高水位回退")
	}
	st, err := db.GetMTEState(contract)
	if err != nil || st == nil || st.HighWaterBar == nil || *st.HighWaterBar != 0.8 || st.NEff == nil || *st.NEff != 2 {
		t.Fatalf("状态读数不符: %+v err=%v", st, err)
	}

	// 回执 append-only 与唯一 set。
	receipt := SealedReceiptRow{
		SealedSetID: "set-1", ResearchContractID: contract, SpecManifestHash: "manifest-1",
		DatasetHash: "ds-1", RunnerSHA: "runner", OOSHash: "oos", SealedPass: true,
		ReasonCode: "ok", Signature: "sig", EvaluatedAt: "2026-12-30 10:05:00",
	}
	if err := db.RecordSealedReceipt(receipt, "2026-12-30 10:05:00"); err != nil {
		t.Fatalf("RecordSealedReceipt: %v", err)
	}
	if err := db.RecordSealedReceipt(receipt, "2026-12-30 10:06:00"); !errors.Is(err, ErrSealedSetConsumed) {
		t.Fatalf("同 set 重放应拒绝: %v", err)
	}
	for _, q := range []string{
		`UPDATE research_sealed_receipts SET sealed_pass=0 WHERE sealed_set_id='set-1'`,
		`DELETE FROM research_sealed_receipts WHERE sealed_set_id='set-1'`,
	} {
		if _, err := db.db.Exec(q); err == nil || !strings.Contains(strings.ToLower(err.Error()), "append-only") {
			t.Fatalf("回执触发器未拒绝 %q: %v", q, err)
		}
	}
	got, err := db.GetSealedReceiptByContract(contract)
	if err != nil || got == nil || !got.SealedPass || got.SealedSetID != "set-1" {
		t.Fatalf("GetSealedReceiptByContract: %+v err=%v", got, err)
	}
}
