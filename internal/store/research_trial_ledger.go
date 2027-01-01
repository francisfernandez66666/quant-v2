// research_trial_ledger.go §TQ-MTE-CONTROL（2026-12-30）：预注册试验账本与密封 OOS 回执。
// 所有试验清单/结果/密封回执表均 append-only（数据库触发器拒绝 UPDATE/DELETE），
// 状态表 high_water_bar 单调不减；本文件只提供受控写 API，不暴露任意 SQL 写入口。
// English: append-only trial ledger and sealed OOS receipts for multiple-testing control.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ErrTrialSpecsLocked 试验集合一经锁定不可增添/替换。
var ErrTrialSpecsLocked = errors.New("store: research trial specs already locked")

// ErrTrialResultConflict 同 trial_id 不同 hash 冲突。
var ErrTrialResultConflict = errors.New("store: research trial result conflict")

// ErrSealedSetConsumed 同一 sealed_set_id 已被消费。
var ErrSealedSetConsumed = errors.New("store: sealed set already consumed")

// ErrMTEStateConflict 状态 CAS 冲突（高水位回退或版本不匹配）。
var ErrMTEStateConflict = errors.New("store: research mte state conflict")

// TrialSpec 一条预注册规格。
// English: one pre-registered trial specification.
type TrialSpec struct {
	ResearchContractID string `json:"research_contract_id"`
	SpecHash           string `json:"spec_hash"`
	DatasetHash        string `json:"dataset_hash"`
	CodeSHA            string `json:"code_sha,omitempty"`
	FoldsHash          string `json:"folds_hash,omitempty"`
	AxesJSON           string `json:"axes_json,omitempty"`
	LockedAt           string `json:"locked_at"`
}

// TrialResult 一条试验结果（append-only）。
// English: one append-only trial result.
type TrialResult struct {
	TrialID            string `json:"trial_id"`
	ResearchContractID string `json:"research_contract_id"`
	SpecHash           string `json:"spec_hash"`
	ReturnVectorHash   string `json:"return_vector_hash"`
	Status             string `json:"status"`
	CreatedAt          string `json:"created_at"`
	ArtifactRef        string `json:"artifact_ref,omitempty"`
}

// MTEStateRow multiple-testing 状态。
// English: multiple-testing state row.
type MTEStateRow struct {
	ResearchContractID string   `json:"research_contract_id"`
	NEff               *int     `json:"n_eff,omitempty"`
	HighWaterBar       *float64 `json:"high_water_bar,omitempty"`
	LastTrialID        string   `json:"last_trial_id,omitempty"`
	SealedStatus       string   `json:"sealed_status,omitempty"`
	UpdatedAt          string   `json:"updated_at"`
}

// SealedReceiptRow 密封 OOS 聚合回执（不存分数/收益向量/候选排名）。
// English: aggregate sealed OOS receipt, carrying no score/rank/vector.
type SealedReceiptRow struct {
	SealedSetID        string `json:"sealed_set_id"`
	ResearchContractID string `json:"research_contract_id"`
	SpecManifestHash   string `json:"spec_manifest_hash"`
	DatasetHash        string `json:"dataset_hash"`
	RunnerSHA          string `json:"runner_sha"`
	OOSHash            string `json:"oos_hash,omitempty"`
	SealedPass         bool   `json:"sealed_pass"`
	ReasonCode         string `json:"reason_code"`
	Signature          string `json:"signature"`
	EvaluatedAt        string `json:"evaluated_at"`
}

// LockTrialSpecs 锁定某 contract 的试验集合：首次全量 INSERT；再次调用仅允许与已锁集合
// 完全一致（幂等），任何新增/变更 spec 返回 ErrTrialSpecsLocked。
func (d *DB) LockTrialSpecs(contractID string, specs []TrialSpec, lockedAt string) error {
	contractID = strings.TrimSpace(contractID)
	if contractID == "" {
		return errors.New("store: empty research_contract_id")
	}
	if len(specs) == 0 {
		return errors.New("store: empty trial specs")
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT spec_hash, dataset_hash, COALESCE(code_sha,''), COALESCE(folds_hash,''), COALESCE(axes_json,'') FROM research_trial_specs WHERE research_contract_id=?`, contractID)
	if err != nil {
		return err
	}
	existing := map[string]string{}
	for rows.Next() {
		var h, ds, code, folds, axes string
		if err := rows.Scan(&h, &ds, &code, &folds, &axes); err != nil {
			rows.Close()
			return err
		}
		existing[h] = ds + "|" + code + "|" + folds + "|" + axes
	}
	if err := rows.Close(); err != nil {
		return err
	}
	seen := map[string]bool{}
	if len(existing) > 0 {
		for _, s := range specs {
			h := strings.TrimSpace(s.SpecHash)
			if h == "" {
				return errors.New("store: empty spec_hash")
			}
			if seen[h] {
				return fmt.Errorf("%w: duplicate spec_hash %s", ErrTrialSpecsLocked, h)
			}
			seen[h] = true
			v, ok := existing[h]
			if !ok || v != s.DatasetHash+"|"+s.CodeSHA+"|"+s.FoldsHash+"|"+s.AxesJSON {
				return fmt.Errorf("%w: contract=%s spec=%s", ErrTrialSpecsLocked, contractID, h)
			}
		}
		if len(seen) != len(existing) {
			return fmt.Errorf("%w: contract=%s specs=%d existing=%d", ErrTrialSpecsLocked, contractID, len(seen), len(existing))
		}
		return tx.Commit()
	}
	for _, s := range specs {
		h := strings.TrimSpace(s.SpecHash)
		if h == "" || strings.TrimSpace(s.DatasetHash) == "" {
			return errors.New("store: spec_hash and dataset_hash required")
		}
		if seen[h] {
			return fmt.Errorf("%w: duplicate spec_hash %s", ErrTrialSpecsLocked, h)
		}
		seen[h] = true
		lt := s.LockedAt
		if lt == "" {
			lt = lockedAt
		}
		if _, err := tx.Exec(`INSERT INTO research_trial_specs
			(research_contract_id, spec_hash, dataset_hash, code_sha, folds_hash, axes_json, locked_at)
			VALUES(?,?,?,?,?,?,?)`, contractID, h, s.DatasetHash, s.CodeSHA, s.FoldsHash, s.AxesJSON, lt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AppendTrialResult 追加一条试验结果：同 trial_id 同 return_vector_hash/口径幂等；
// 同 trial_id 内容不同返回 ErrTrialResultConflict。
func (d *DB) AppendTrialResult(r TrialResult) error {
	if strings.TrimSpace(r.TrialID) == "" || strings.TrimSpace(r.ResearchContractID) == "" || strings.TrimSpace(r.SpecHash) == "" || strings.TrimSpace(r.ReturnVectorHash) == "" {
		return errors.New("store: trial result missing required fields")
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var cid, spec, hash, status, ref string
	err = tx.QueryRow(`SELECT research_contract_id, spec_hash, return_vector_hash, status, COALESCE(artifact_ref,'') FROM research_trial_results WHERE trial_id=?`, r.TrialID).Scan(&cid, &spec, &hash, &status, &ref)
	if err == nil {
		if cid == r.ResearchContractID && spec == r.SpecHash && hash == r.ReturnVectorHash && status == r.Status && ref == r.ArtifactRef {
			return tx.Commit()
		}
		return fmt.Errorf("%w: trial_id=%s", ErrTrialResultConflict, r.TrialID)
	}
	if err != sql.ErrNoRows {
		return err
	}
	st := r.Status
	if st == "" {
		st = "ok"
	}
	if _, err := tx.Exec(`INSERT INTO research_trial_results
		(trial_id, research_contract_id, spec_hash, return_vector_hash, status, created_at, artifact_ref)
		VALUES(?,?,?,?,?,?,?)`, r.TrialID, r.ResearchContractID, r.SpecHash, r.ReturnVectorHash, st, r.CreatedAt, r.ArtifactRef); err != nil {
		return err
	}
	return tx.Commit()
}

// ListTrialResults 读取某 contract 的结果。
func (d *DB) ListTrialResults(contractID string) ([]TrialResult, error) {
	rows, err := d.db.Query(`SELECT trial_id, research_contract_id, spec_hash, return_vector_hash, status, created_at, COALESCE(artifact_ref,'') FROM research_trial_results WHERE research_contract_id=? ORDER BY created_at, trial_id`, contractID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TrialResult
	for rows.Next() {
		var r TrialResult
		if err := rows.Scan(&r.TrialID, &r.ResearchContractID, &r.SpecHash, &r.ReturnVectorHash, &r.Status, &r.CreatedAt, &r.ArtifactRef); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CountTrialSpecs 返回某 contract 已锁定的规格数。
func (d *DB) CountTrialSpecs(contractID string) (int, error) {
	var n int
	err := d.db.QueryRow(`SELECT COUNT(*) FROM research_trial_specs WHERE research_contract_id=?`, contractID).Scan(&n)
	return n, err
}

// ListTrialSpecs 返回某 contract 的已锁规格。
func (d *DB) ListTrialSpecs(contractID string) ([]TrialSpec, error) {
	rows, err := d.db.Query(`SELECT research_contract_id, spec_hash, dataset_hash, COALESCE(code_sha,''), COALESCE(folds_hash,''), COALESCE(axes_json,''), locked_at FROM research_trial_specs WHERE research_contract_id=? ORDER BY spec_hash`, contractID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TrialSpec
	for rows.Next() {
		var s TrialSpec
		if err := rows.Scan(&s.ResearchContractID, &s.SpecHash, &s.DatasetHash, &s.CodeSHA, &s.FoldsHash, &s.AxesJSON, &s.LockedAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetMTEState 读取状态（不存在返回 nil,nil）。
func (d *DB) GetMTEState(contractID string) (*MTEStateRow, error) {
	row := d.db.QueryRow(`SELECT research_contract_id, n_eff, high_water_bar, COALESCE(last_trial_id,''), COALESCE(sealed_status,''), updated_at FROM research_mte_state WHERE research_contract_id=?`, contractID)
	var st MTEStateRow
	var nEff sql.NullInt64
	var hw sql.NullFloat64
	if err := row.Scan(&st.ResearchContractID, &nEff, &hw, &st.LastTrialID, &st.SealedStatus, &st.UpdatedAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	if nEff.Valid {
		v := int(nEff.Int64)
		st.NEff = &v
	}
	if hw.Valid {
		v := hw.Float64
		st.HighWaterBar = &v
	}
	return &st, nil
}

// CASUpdateMTEState 写状态：不存在则插入；存在则仅当高水位不回退时更新。
// 返回 ErrMTEStateConflict 表示 CAS/单调冲突。
func (d *DB) CASUpdateMTEState(contractID string, nEff *int, highWater *float64, lastTrialID, sealedStatus, updatedAt string) error {
	if strings.TrimSpace(contractID) == "" {
		return errors.New("store: empty research_contract_id")
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n sql.NullInt64
	var hw sql.NullFloat64
	err = tx.QueryRow(`SELECT n_eff, high_water_bar FROM research_mte_state WHERE research_contract_id=?`, contractID).Scan(&n, &hw)
	if err == sql.ErrNoRows {
		var nArg any
		if nEff != nil {
			nArg = *nEff
		}
		var hArg any
		if highWater != nil {
			hArg = *highWater
		}
		if _, err := tx.Exec(`INSERT INTO research_mte_state(research_contract_id,n_eff,high_water_bar,last_trial_id,sealed_status,updated_at) VALUES(?,?,?,?,?,?)`, contractID, nArg, hArg, lastTrialID, sealedStatus, updatedAt); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err != nil {
		return err
	}
	if hw.Valid && highWater != nil && *highWater < hw.Float64 {
		return fmt.Errorf("%w: high_water_bar %.6f < %.6f", ErrMTEStateConflict, *highWater, hw.Float64)
	}
	// 采用 CAS：把读到的当前值作为 WHERE 条件，防止并发覆盖。
	res, err := tx.Exec(`UPDATE research_mte_state SET n_eff=COALESCE(?,n_eff), high_water_bar=COALESCE(?,high_water_bar), last_trial_id=CASE WHEN ?='' THEN last_trial_id ELSE ? END, sealed_status=CASE WHEN ?='' THEN sealed_status ELSE ? END, updated_at=? WHERE research_contract_id=? AND COALESCE(high_water_bar,-9e300)=COALESCE(?,-9e300)`,
		nIntArg(nEff), floatArg(highWater), lastTrialID, lastTrialID, sealedStatus, sealedStatus, updatedAt, contractID, nullFloatArg(hw))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrMTEStateConflict
	}
	return tx.Commit()
}

func nIntArg(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}
func nullFloatArg(v sql.NullFloat64) any {
	if !v.Valid {
		return nil
	}
	return v.Float64
}

func floatArg(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

// ClaimSealedEvaluation 为某 contract 占用一次密封评估 nonce（CAS：仅初始空状态可占）。
// 成功置 sealed_status='pending'；已 pending/unknown/已出回执均返回 false。
func (d *DB) ClaimSealedEvaluation(contractID, updatedAt string) (bool, error) {
	if strings.TrimSpace(contractID) == "" {
		return false, errors.New("store: empty research_contract_id")
	}
	if _, err := d.db.Exec(`INSERT OR IGNORE INTO research_mte_state(research_contract_id,updated_at) VALUES(?,?)`, contractID, updatedAt); err != nil {
		return false, err
	}
	res, err := d.db.Exec(`UPDATE research_mte_state SET sealed_status='pending', updated_at=? WHERE research_contract_id=? AND sealed_status=''`, updatedAt, contractID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// RecordSealedReceipt 追加密封回执并推进状态（同一 sealed_set_id 只能出现一次）。
func (d *DB) RecordSealedReceipt(r SealedReceiptRow, updatedAt string) error {
	if strings.TrimSpace(r.SealedSetID) == "" || strings.TrimSpace(r.ResearchContractID) == "" || strings.TrimSpace(r.SpecManifestHash) == "" || strings.TrimSpace(r.DatasetHash) == "" {
		return errors.New("store: sealed receipt missing required fields")
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM research_sealed_receipts WHERE sealed_set_id=?`, r.SealedSetID).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return ErrSealedSetConsumed
	}
	pass := 0
	if r.SealedPass {
		pass = 1
	}
	if _, err := tx.Exec(`INSERT INTO research_sealed_receipts
		(sealed_set_id,research_contract_id,spec_manifest_hash,dataset_hash,runner_sha,oos_hash,sealed_pass,reason_code,signature,evaluated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?)`, r.SealedSetID, r.ResearchContractID, r.SpecManifestHash, r.DatasetHash, r.RunnerSHA, r.OOSHash, pass, r.ReasonCode, r.Signature, r.EvaluatedAt); err != nil {
		return err
	}
	status := "sealed_fail"
	if r.SealedPass {
		status = "sealed_pass"
	}
	if _, err := tx.Exec(`INSERT INTO research_mte_state(research_contract_id,sealed_status,updated_at) VALUES(?,?,?) ON CONFLICT(research_contract_id) DO UPDATE SET sealed_status=excluded.sealed_status, updated_at=excluded.updated_at`, r.ResearchContractID, status, updatedAt); err != nil {
		return err
	}
	return tx.Commit()
}

// GetSealedReceiptByContract 读取某 contract 最新密封回执（不存在返回 nil,nil）。
func (d *DB) GetSealedReceiptByContract(contractID string) (*SealedReceiptRow, error) {
	row := d.db.QueryRow(`SELECT sealed_set_id, research_contract_id, spec_manifest_hash, dataset_hash, COALESCE(runner_sha,''), COALESCE(oos_hash,''), sealed_pass, COALESCE(reason_code,''), COALESCE(signature,''), evaluated_at FROM research_sealed_receipts WHERE research_contract_id=? ORDER BY evaluated_at DESC LIMIT 1`, contractID)
	var r SealedReceiptRow
	var pass int
	if err := row.Scan(&r.SealedSetID, &r.ResearchContractID, &r.SpecManifestHash, &r.DatasetHash, &r.RunnerSHA, &r.OOSHash, &pass, &r.ReasonCode, &r.Signature, &r.EvaluatedAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	r.SealedPass = pass != 0
	return &r, nil
}

// GetSealedReceiptBySet 按 sealed_set_id 读取回执（不存在返回 nil,nil）。
func (d *DB) GetSealedReceiptBySet(setID string) (*SealedReceiptRow, error) {
	row := d.db.QueryRow(`SELECT sealed_set_id, research_contract_id, spec_manifest_hash, dataset_hash, COALESCE(runner_sha,''), COALESCE(oos_hash,''), sealed_pass, COALESCE(reason_code,''), COALESCE(signature,''), evaluated_at FROM research_sealed_receipts WHERE sealed_set_id=?`, setID)
	var r SealedReceiptRow
	var pass int
	if err := row.Scan(&r.SealedSetID, &r.ResearchContractID, &r.SpecManifestHash, &r.DatasetHash, &r.RunnerSHA, &r.OOSHash, &pass, &r.ReasonCode, &r.Signature, &r.EvaluatedAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	r.SealedPass = pass != 0
	return &r, nil
}

// SetSealedStatus 人工审计流程可重置状态（仍受 high_water 单调触发器约束）。
func (d *DB) SetSealedStatus(contractID, status, updatedAt string) error {
	if _, err := d.db.Exec(`INSERT OR IGNORE INTO research_mte_state(research_contract_id,updated_at) VALUES(?,?)`, contractID, updatedAt); err != nil {
		return err
	}
	_, err := d.db.Exec(`UPDATE research_mte_state SET sealed_status=?, updated_at=? WHERE research_contract_id=?`, status, updatedAt, contractID)
	return err
}
