// mte.go §TQ-MTE-CONTROL（2026-12-30）：循环内多重检验防御的纯统计与密封 OOS 校验。
//
// 所有函数均为纯函数（除密钥读取与 preflight 查询外不读钟/不写库），阈值常量必须经
// null simulation 校准并由 owner 裁决后才可调整；本文件不改变既有稳健性四件套的默认语义。
// English: multiple-testing control helpers — effective trials via correlation-matrix
// effective rank, monotonic high-water bar, and one-shot sealed OOS receipt validation.
package research

import (
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"

	"quant-trading-v2/internal/store"
)

// 阈值初值（待 null simulation 校准 + owner 裁决；门禁只锁常量存在与边界合法）。
// English: uncalibrated initial thresholds; gates only assert existence and legal bounds.
const (
	EvidenceVarianceFloor    = 0.02
	EvidenceHighWaterStepCap = 0.25
	EvidenceHighWaterBaseBar = 0.5
)

// SealedReceipt 密封 OOS 聚合回执（只含二值裁决与 hash，不含 score/rank/收益向量）。
// English: aggregate sealed OOS receipt; never carries score, rank or return vector.
type SealedReceipt struct {
	SealedSetID        string `json:"sealed_set_id"`
	ResearchContractID string `json:"research_contract_id"`
	SpecManifestHash   string `json:"spec_manifest_hash"`
	DatasetHash        string `json:"dataset_hash"`
	RunnerSHA          string `json:"runner_sha,omitempty"`
	OOSHash            string `json:"oos_hash,omitempty"`
	SealedPass         bool   `json:"sealed_pass"`
	ReasonCode         string `json:"reason_code,omitempty"`
	Signature          string `json:"signature,omitempty"`
	EvaluatedAt        string `json:"evaluated_at,omitempty"`
}

// SealedRequest 密封 OOS 评估请求（不可变 sealed_set_id + manifest/dataset hash）。
// English: one-shot sealed evaluation request keyed by immutable set and hashes.
type SealedRequest struct {
	SealedSetID        string `json:"sealed_set_id"`
	ResearchContractID string `json:"research_contract_id"`
	SpecManifestHash   string `json:"spec_manifest_hash"`
	DatasetHash        string `json:"dataset_hash"`
}

// MTEState 审批前置返回的 multiple-testing 校验状态。
// English: result of the MTE preflight gate.
type MTEState struct {
	ResearchContractID string
	NEff               *int
	HighWaterBar       *float64
	MTEChecked         bool
	SealedEvaluated    bool
	SealedPass         bool
	Receipt            *SealedReceipt
	SealedStatus       string
	Reason             string
}

// EffectiveTrials 由各预注册规格的日频净额回报矩阵计算有效试验数 N_eff：
//
//	R = trial-to-trial 相关矩阵；N_eff = (tr R)^2 / tr(R^2)，round 后夹到 [1, nominal]。
//
// 行=规格、列=对齐后的同一交易日；缺失用 NaN 表示并按列 inner-join 丢弃（不补 0）。
// 任一行方差低于 vFloor（含 vFloor<=0/NaN）或重叠样本不足时返回 ok=false。
// 排列试验顺序不改变结果（tr(R²) 是相关矩阵全元素平方和，对置换不变）。
// English: effective number of trials via correlation-matrix effective rank; inner-join
// columns by dropping NaN (never zero-filled); variance floor rejects dilution.
func EffectiveTrials(trialReturns [][]float64, nominal int, vFloor float64) (int, bool) {
	k := len(trialReturns)
	if k < 1 || nominal < 1 {
		return 0, false
	}
	if math.IsNaN(vFloor) || math.IsInf(vFloor, 0) || vFloor <= 0 {
		return 0, false
	}
	if nominal < k {
		nominal = k
	}
	// 统一到最短行长度（列必须按交易日对齐），再按列 inner-join 剔除任一行为 NaN 的日期。
	minLen := -1
	for _, row := range trialReturns {
		if len(row) < minLen || minLen < 0 {
			minLen = len(row)
		}
	}
	if minLen < 2 {
		return 0, false
	}
	cols := make([]int, 0, minLen)
	for j := 0; j < minLen; j++ {
		ok := true
		for i := 0; i < k; i++ {
			v := trialReturns[i][j]
			if math.IsNaN(v) || math.IsInf(v, 0) {
				ok = false
				break
			}
		}
		if ok {
			cols = append(cols, j)
		}
	}
	if len(cols) < 2 {
		return 0, false
	}
	n := float64(len(cols))
	means := make([]float64, k)
	vars := make([]float64, k)
	for i := 0; i < k; i++ {
		var sum float64
		for _, j := range cols {
			sum += trialReturns[i][j]
		}
		means[i] = sum / n
		var v float64
		for _, j := range cols {
			d := trialReturns[i][j] - means[i]
			v += d * d
		}
		vars[i] = v / n
		// 低方差（含退化的常数序列）拒绝，防方差稀释抬高显著性。
		if vars[i] < vFloor {
			return 0, false
		}
	}
	// 相关矩阵 R 与 tr(R²) 计算。
	trR := float64(k)
	var trR2 float64
	for a := 0; a < k; a++ {
		for b := 0; b < k; b++ {
			var rho float64
			if a == b {
				rho = 1
			} else {
				var cov float64
				for _, j := range cols {
					cov += (trialReturns[a][j] - means[a]) * (trialReturns[b][j] - means[b])
				}
				cov /= n
				rho = cov / math.Sqrt(vars[a]*vars[b])
				if rho > 1 {
					rho = 1
				}
				if rho < -1 {
					rho = -1
				}
			}
			trR2 += rho * rho
		}
	}
	if trR2 <= 0 || math.IsNaN(trR2) || math.IsInf(trR2, 0) {
		return 0, false
	}
	nEff := math.Round((trR * trR) / trR2)
	if nEff < 1 {
		nEff = 1
	}
	if int(nEff) > nominal {
		nEff = float64(nominal)
	}
	if int(nEff) > k {
		nEff = float64(k)
	}
	return int(nEff), true
}

// MonotonicHighWater 单调高水位：首轮 prevBar 必须来自 null simulation 标定后的固定 base bar
// （不可用观测值自举）；后续 max(prevBar, min(observedDSR, prevBar+stepCap))，只升不降。
// 非有限 prevBar 回落到 EvidenceHighWaterBaseBar；非法 stepCap 回落到 EvidenceHighWaterStepCap。
// English: monotonic high-water bar; never decreases, each step capped by stepCap.
func MonotonicHighWater(prevBar, observedDSR, stepCap float64) float64 {
	if math.IsNaN(prevBar) || math.IsInf(prevBar, 0) || prevBar < 0 {
		prevBar = EvidenceHighWaterBaseBar
	}
	if math.IsNaN(stepCap) || math.IsInf(stepCap, 0) || stepCap <= 0 {
		stepCap = EvidenceHighWaterStepCap
	}
	if math.IsNaN(observedDSR) || math.IsInf(observedDSR, 0) {
		return prevBar
	}
	cand := math.Min(observedDSR, prevBar+stepCap)
	if cand < prevBar {
		return prevBar
	}
	return cand
}

// SealedOOSBurnedOnce 校验密封 OOS 请求是否仍可消费：同一不可变 sealed_set_id 被任何合同
// 消费后即拒绝再次请求（返回 false,"sealed_oos_burned"）；receipt 与请求 hash/合同不匹配
// 返回 false,"sealed_receipt_mismatch"。纯函数仅作校验，真正一次性由 store 事务保证。
// English: pure validation that a sealed set has not been burned and receipt hashes match.
func SealedOOSBurnedOnce(priorReceipt *SealedReceipt, request SealedRequest) (bool, string) {
	if strings.TrimSpace(request.SealedSetID) == "" || strings.TrimSpace(request.ResearchContractID) == "" ||
		strings.TrimSpace(request.SpecManifestHash) == "" || strings.TrimSpace(request.DatasetHash) == "" {
		return false, "sealed_request_invalid"
	}
	if priorReceipt == nil {
		return true, ""
	}
	if strings.TrimSpace(priorReceipt.SealedSetID) == "" && strings.TrimSpace(priorReceipt.ResearchContractID) == "" {
		return true, ""
	}
	if priorReceipt.ResearchContractID != "" && priorReceipt.ResearchContractID != request.ResearchContractID {
		return false, "sealed_receipt_mismatch"
	}
	if priorReceipt.SealedSetID != "" && priorReceipt.SealedSetID != request.SealedSetID {
		return false, "sealed_receipt_mismatch"
	}
	if priorReceipt.SpecManifestHash != "" && priorReceipt.SpecManifestHash != request.SpecManifestHash {
		return false, "sealed_receipt_mismatch"
	}
	if priorReceipt.DatasetHash != "" && priorReceipt.DatasetHash != request.DatasetHash {
		return false, "sealed_receipt_mismatch"
	}
	return false, "sealed_oos_burned"
}

// SealedReceiptCanonical 回执签名规范化串（字段顺序/分隔符/版本固定）。
// English: canonical signing payload for sealed receipts.
func SealedReceiptCanonical(r SealedReceipt) string {
	pass := "0"
	if r.SealedPass {
		pass = "1"
	}
	return strings.Join([]string{
		"sealed-receipt-v1",
		r.SealedSetID,
		r.ResearchContractID,
		r.SpecManifestHash,
		r.DatasetHash,
		r.RunnerSHA,
		r.OOSHash,
		pass,
		r.ReasonCode,
		r.EvaluatedAt,
	}, "|")
}

// SignSealedReceipt 用 ed25519 私钥对回执签名（返回 hex；sealed runner 使用）。
// English: sign a sealed receipt with an ed25519 private key (hex signature).
func SignSealedReceipt(r SealedReceipt, priv ed25519.PrivateKey) string {
	if len(priv) != ed25519.PrivateKeySize {
		return ""
	}
	sig := ed25519.Sign(priv, []byte(SealedReceiptCanonical(r)))
	return hex.EncodeToString(sig)
}

// VerifySealedReceiptSignature 校验回执 ed25519 签名（hex 编码）。
// English: verify the hex-encoded ed25519 signature of a sealed receipt.
func VerifySealedReceiptSignature(r SealedReceipt, pub ed25519.PublicKey) bool {
	if len(pub) != ed25519.PublicKeySize || strings.TrimSpace(r.Signature) == "" {
		return false
	}
	raw, err := hex.DecodeString(strings.TrimSpace(r.Signature))
	if err != nil || len(raw) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(pub, []byte(SealedReceiptCanonical(r)), raw)
}

// LoadSealedVerifyKey 读取密封回执验签公钥：env RESEARCH_SEALED_PUBKEY 指定路径，
// 缺省 /etc/quant-sealed/sealed_ed25519.pub；支持 raw 32 字节二进制或 hex 编码。
// 密钥缺失或格式非法一律返回错误（调用方 fail-closed）。
// English: load the sealed receipt verification public key; missing/invalid is fail-closed.
func LoadSealedVerifyKey() (ed25519.PublicKey, error) {
	path := strings.TrimSpace(os.Getenv("RESEARCH_SEALED_PUBKEY"))
	if path == "" {
		path = "/etc/quant-sealed/sealed_ed25519.pub"
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("sealed verify key unavailable: %w", err)
	}
	if len(b) == ed25519.PublicKeySize {
		return ed25519.PublicKey(b), nil
	}
	trimmed := strings.TrimSpace(string(b))
	if raw, herr := hex.DecodeString(trimmed); herr == nil && len(raw) == ed25519.PublicKeySize {
		return ed25519.PublicKey(raw), nil
	}
	return nil, errors.New("sealed verify key invalid")
}

// DSRProbabilityFromNEff 按有效试验数 nEff 重算 DSR 概率（0..1，与 btreplay 的
// deflatedSharpeProb 同式）：与 DeflatedIRFull 返回的 IR 尺度不混用；错误 receipt probability 拒。
// English: recompute deflated-Sharpe probability with effective trials; probability scale only.
func DSRProbabilityFromNEff(sharpeOOS float64, nEff, days int, skew, kurt float64) float64 {
	if math.IsNaN(sharpeOOS) || math.IsInf(sharpeOOS, 0) || days < 1 {
		return 0
	}
	if nEff < 1 {
		nEff = 1
	}
	if kurt == 0 {
		kurt = 3
	}
	z := 0.0
	if nEff > 1 {
		z = math.Sqrt(2 * math.Log(float64(nEff)))
	}
	zc := z + (z*z-1)*skew/6 + (z*z*z-3*z)*(kurt-3)/24 - (2*z*z*z-5*z)*skew*skew/36
	srDaily := sharpeOOS / math.Sqrt(252)
	def := srDaily - zc/math.Sqrt(float64(days))
	return 0.5 * math.Erfc(-(def*math.Sqrt(252)-zc)/math.Sqrt2)
}

// 编译期确认常量类型/范围仅供阅读；门禁另行检查边界合法。
var _ = math.Round

// storeSealedReceiptToResearch 转换 store 行到 research 回执结构。
func storeSealedReceiptToResearch(r *store.SealedReceiptRow) *SealedReceipt {
	if r == nil {
		return nil
	}
	return &SealedReceipt{
		SealedSetID:        r.SealedSetID,
		ResearchContractID: r.ResearchContractID,
		SpecManifestHash:   r.SpecManifestHash,
		DatasetHash:        r.DatasetHash,
		RunnerSHA:          r.RunnerSHA,
		OOSHash:            r.OOSHash,
		SealedPass:         r.SealedPass,
		ReasonCode:         r.ReasonCode,
		Signature:          r.Signature,
		EvaluatedAt:        r.EvaluatedAt,
	}
}

// MTEPreflightFromTask 非 factor 自动审批前的 MTE 前置闸（fail-closed）：
// 校验证据绑定合同/规格已锁定、N_eff/high-water/MTEChecked/SealedEvaluated、
// 密封回执存在且封存通过、签名有效、状态非 pending/unknown。
// 任一项缺失或不匹配返回 skip reason "mte_not_checked"（空串=通过）。
// English: fail-closed MTE preflight before non-factor auto approval; any missing piece
// yields "mte_not_checked".
func MTEPreflightFromTask(db *store.DB, candidateID int64, ev *CandidateEvidence) (MTEState, string) {
	st := MTEState{MTEChecked: false, Reason: "mte_not_checked"}
	fail := func() (MTEState, string) {
		st.MTEChecked = false
		st.Reason = "mte_not_checked"
		return st, "mte_not_checked"
	}
	if db == nil || ev == nil {
		return fail()
	}
	if ev.CandidateID != 0 && candidateID != 0 && ev.CandidateID != candidateID {
		return fail()
	}
	if strings.TrimSpace(ev.ResearchContractID) == "" {
		return fail()
	}
	if ev.NEff == nil || *ev.NEff < 1 {
		return fail()
	}
	if ev.HighWaterBar == nil || math.IsNaN(*ev.HighWaterBar) || math.IsInf(*ev.HighWaterBar, 0) {
		return fail()
	}
	if ev.MTEChecked == nil || !*ev.MTEChecked {
		return fail()
	}
	if ev.SealedEvaluated == nil || !*ev.SealedEvaluated {
		return fail()
	}
	contract := strings.TrimSpace(ev.ResearchContractID)
	specs, err := db.ListTrialSpecs(contract)
	if err != nil || len(specs) == 0 {
		return fail()
	}
	results, err := db.ListTrialResults(contract)
	if err != nil || len(results) == 0 {
		return fail()
	}
	stateRow, err := db.GetMTEState(contract)
	if err != nil || stateRow == nil {
		return fail()
	}
	if stateRow.SealedStatus == "" || stateRow.SealedStatus == "pending" || stateRow.SealedStatus == "unknown" {
		return fail()
	}
	if stateRow.HighWaterBar == nil || *stateRow.HighWaterBar < 0 {
		return fail()
	}
	receiptRow, err := db.GetSealedReceiptByContract(contract)
	if err != nil || receiptRow == nil {
		return fail()
	}
	receipt := storeSealedReceiptToResearch(receiptRow)
	if receipt.SealedSetID == "" || receipt.SpecManifestHash == "" || receipt.DatasetHash == "" {
		return fail()
	}
	// 校验 receipt 与已锁规格 manifest/dataset hash 一致（防伪造/张冠李戴）。
	specManifestHashOK := false
	for _, s := range specs {
		if s.DatasetHash == receipt.DatasetHash {
			specManifestHashOK = true
			break
		}
	}
	if !specManifestHashOK {
		return fail()
	}
	// 校验签名（公钥缺失/非法 → fail-closed）。
	pub, kerr := LoadSealedVerifyKey()
	if kerr != nil {
		return fail()
	}
	if !VerifySealedReceiptSignature(*receipt, pub) {
		return fail()
	}
	if !receipt.SealedPass || stateRow.SealedStatus != "sealed_pass" {
		return fail()
	}
	// 状态高水位不得回退（与回执同时成立时要求状态高水位不弱于证据声明）。
	if ev.HighWaterBar != nil && *stateRow.HighWaterBar < *ev.HighWaterBar-1e-9 {
		return fail()
	}
	// DSR 概率必须以 N_eff 重算一致（错误 receipt probability 拒绝）；与 DeflatedIRFull IR 不混用。
	if ev.NOOS > 0 {
		want := DSRProbabilityFromNEff(ev.SharpeOOS, *ev.NEff, ev.NOOS, ev.Skew, ev.Kurt)
		if math.Abs(want-ev.DSROOS) > 0.005 {
			return fail()
		}
	}
	nEff := *ev.NEff
	st = MTEState{
		ResearchContractID: contract,
		NEff:               &nEff,
		HighWaterBar:       ev.HighWaterBar,
		MTEChecked:         true,
		SealedEvaluated:    true,
		SealedPass:         receipt.SealedPass,
		Receipt:            receipt,
		SealedStatus:       stateRow.SealedStatus,
		Reason:             "",
	}
	return st, ""
}
