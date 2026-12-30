// researchsealed §TQ-MTE-CONTROL（2026-12-30）：隔离密封 OOS runner。
//
// 只接收完整冻结 manifest（预注册全部 trial），一次跑完全部规格后输出**单一聚合**
// sealed_pass/reason_code 回执；绝不按 candidate 查询，也绝不返回分数/排名/收益向量。
// 运行在独立 UID quant-sealed + PrivateNetwork + 只读快照布局下；回执经 ed25519 签名，
// 通过权限受控的 Unix socket 或隔离 outbox 回传，主研究进程只能验签聚合结果。
// English: isolated sealed OOS runner — consumes the full frozen manifest once, emits a
// single signed aggregate receipt (no score/rank/vector) over a unix socket or outbox.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"

	"quant-trading-v2/internal/research"
)

// SealedTrial 一条预注册规格的冻结 OOS 日频回报序列。
type SealedTrial struct {
	SpecID  string    `json:"spec_id"`
	Returns []float64 `json:"returns"`
}

// SealedManifest 冻结输入清单（完整预注册集合，一经冻结不可增删）。
type SealedManifest struct {
	SealedSetID        string        `json:"sealed_set_id"`
	ResearchContractID string        `json:"research_contract_id"`
	SpecManifestHash   string        `json:"spec_manifest_hash"`
	DatasetHash        string        `json:"dataset_hash"`
	RunnerSHA          string        `json:"runner_sha"`
	Trials             []SealedTrial `json:"trials"`
}

// ValidateSealedLayout 校验隔离目录权限：inbox=0730、readonly-snapshot=0750、
// outbox=0750、ledger=0700；不允许 group/other 越权或符号链接。
func ValidateSealedLayout(root string) error {
	want := map[string]os.FileMode{
		"inbox":             0o730,
		"readonly-snapshot": 0o750,
		"outbox":            0o750,
		"ledger":            0o700,
	}
	for name, mode := range want {
		p := filepath.Join(root, name)
		fi, err := os.Lstat(p)
		if err != nil {
			return fmt.Errorf("sealed layout missing %s: %w", name, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return fmt.Errorf("sealed layout %s is not a plain dir", name)
		}
		if fi.Mode().Perm() != mode {
			return fmt.Errorf("sealed layout %s mode=%04o want=%04o", name, fi.Mode().Perm(), mode)
		}
	}
	return nil
}

// EvaluateSealed 一次跑完全部预注册 trial，返回单一聚合回执（不含逐 candidate 信息）。
func EvaluateSealed(m SealedManifest) (research.SealedReceipt, error) {
	if strings.TrimSpace(m.SealedSetID) == "" || strings.TrimSpace(m.ResearchContractID) == "" ||
		strings.TrimSpace(m.SpecManifestHash) == "" || strings.TrimSpace(m.DatasetHash) == "" {
		return research.SealedReceipt{}, errors.New("sealed manifest missing required identity/hash fields")
	}
	if len(m.Trials) == 0 {
		return research.SealedReceipt{}, errors.New("sealed manifest has no pre-registered trials")
	}
	h := sha256.New()
	pass := true
	reason := ""
	for _, tr := range m.Trials {
		if strings.TrimSpace(tr.SpecID) == "" {
			return research.SealedReceipt{}, errors.New("sealed trial missing spec_id")
		}
		h.Write([]byte(tr.SpecID))
		h.Write([]byte{0})
		if len(tr.Returns) < 20 {
			pass = false
			reason = "sealed_insufficient_sample"
		}
		var sum float64
		for _, r := range tr.Returns {
			sum += r
			h.Write([]byte(fmt.Sprintf("%.12g,", r)))
		}
		h.Write([]byte{';'})
		if len(tr.Returns) >= 20 && sum <= 0 && reason == "" {
			pass = false
			reason = "sealed_metric_failed"
		}
	}
	if pass {
		reason = "ok"
	}
	return research.SealedReceipt{
		SealedSetID:        m.SealedSetID,
		ResearchContractID: m.ResearchContractID,
		SpecManifestHash:   m.SpecManifestHash,
		DatasetHash:        m.DatasetHash,
		RunnerSHA:          m.RunnerSHA,
		OOSHash:            hex.EncodeToString(h.Sum(nil)),
		SealedPass:         pass,
		ReasonCode:         reason,
	}, nil
}

// loadSealedPrivateKey 读取 root/sealed 独占的 ed25519 私钥（raw 64 字节或 hex 128 字符）。
func loadSealedPrivateKey(path string) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(b) == ed25519.PrivateKeySize {
		return ed25519.PrivateKey(b), nil
	}
	trimmed := strings.TrimSpace(string(b))
	raw, herr := hex.DecodeString(trimmed)
	if herr != nil || len(raw) != ed25519.PrivateKeySize {
		return nil, errors.New("sealed signing key invalid")
	}
	return ed25519.PrivateKey(raw), nil
}

// writeReceipt 落盘（隔离 outbox，0600）或经 Unix socket 单向回传。
func writeReceipt(r research.SealedReceipt, outPath, socket string) error {
	js, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if outPath != "" {
		if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
			return err
		}
		return os.WriteFile(outPath, append(js, '\n'), 0o600)
	}
	if socket != "" {
		conn, derr := net.Dial("unix", socket)
		if derr != nil {
			return derr
		}
		defer conn.Close()
		_, werr := conn.Write(append(js, '\n'))
		return werr
	}
	return errors.New("sealed runner requires --out or --socket")
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	manifestPath := flag.String("manifest", "", "冻结 manifest JSON 路径")
	outPath := flag.String("out", "", "签名回执输出路径（隔离 outbox）")
	socket := flag.String("socket", "", "回执 Unix socket 路径")
	keyPath := flag.String("key", os.Getenv("RESEARCH_SEALED_SIGNING_KEY"), "ed25519 私钥路径")
	checkLayout := flag.String("check-layout", "", "只校验隔离目录布局后退出")
	selftest := flag.Bool("selftest", false, "本地生成临时密钥验证 manifest/签名链路（不读写生产）")
	flag.Parse()

	// 布局自检：仅验证隔离目录权限，不接触任何研究输入或签名私钥。
	if *checkLayout != "" {
		if err := ValidateSealedLayout(*checkLayout); err != nil {
			log.Fatalf("SEALED_LAYOUT_INVALID: %v", err)
		}
		fmt.Println("SEALED_LAYOUT_OK")
		return
	}
	if *selftest {
		if err := runSelftest(); err != nil {
			log.Fatalf("SEALED_SELFTEST_FAIL: %v", err)
		}
		fmt.Println("SEALED_SELFTEST_OK")
		return
	}
	if strings.TrimSpace(*manifestPath) == "" {
		log.Fatal("missing --manifest")
	}
	raw, err := os.ReadFile(*manifestPath)
	if err != nil {
		log.Fatalf("read manifest: %v", err)
	}
	var m SealedManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		log.Fatalf("decode manifest: %v", err)
	}
	receipt, err := EvaluateSealed(m)
	if err != nil {
		log.Fatalf("evaluate sealed: %v", err)
	}
	priv, err := loadSealedPrivateKey(*keyPath)
	if err != nil {
		log.Fatalf("load sealed signing key: %v", err)
	}
	receipt.Signature = research.SignSealedReceipt(receipt, priv)
	receipt.EvaluatedAt = strings.TrimSpace(os.Getenv("QUANT_NOW_RFC3339"))
	if receipt.EvaluatedAt == "" {
		receipt.EvaluatedAt = "1970-01-01T00:00:00Z"
	}
	if err := writeReceipt(receipt, *outPath, *socket); err != nil {
		log.Fatalf("write receipt: %v", err)
	}
}

// runSelftest 仅验证 manifest→聚合回执→签名→验签的本地闭合，不接触生产数据。
func runSelftest() error {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	returns := make([]float64, 24)
	for i := range returns {
		returns[i] = 0.001
	}
	r, err := EvaluateSealed(SealedManifest{
		SealedSetID: "set-self", ResearchContractID: "contract-self",
		SpecManifestHash: "manifest-self", DatasetHash: "dataset-self",
		RunnerSHA: "runner-self",
		Trials:    []SealedTrial{{SpecID: "spec-1", Returns: returns}},
	})
	if err != nil {
		return err
	}
	r.Signature = research.SignSealedReceipt(r, priv)
	if !research.VerifySealedReceiptSignature(r, pub) {
		return errors.New("signature verification failed")
	}
	return nil
}
