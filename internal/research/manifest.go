// manifest.go — §EVAL02-20261220 研究运行清单（可复现性最小版本）。
//
// 目标：每次回测/寻优都能回答"用了哪份代码、哪份数据、哪套配置、哪版因子"。
// 本文件只做**规范化哈希与结构落盘**，不写数据库、不改回测/实盘信号路径；
// 清单里只允许出现哈希与标识，绝不出现密钥/token/口令原文。
//
// English: minimal research-run manifest (stable hashes for config/dataset/factors).
// Read-only helper: no DB writes and no change to backtest/live signal paths.
package research

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"quant-trading-v2/internal/cntime"
)

// ResearchRunManifest 研究运行清单（JSON 落盘/报告附带）。
// 字段名是外部契约：前端/脚本按 dataset_hash/config_hash/factor_version 读取。
type ResearchRunManifest struct {
	RunID         string `json:"run_id"`
	CreatedAt     string `json:"created_at"` // UTC RFC3339
	CodeCommit    string `json:"code_commit"`
	ConfigHash    string `json:"config_hash"`
	DatasetHash   string `json:"dataset_hash"`
	FactorVersion string `json:"factor_version"`
	Seed          int64  `json:"seed"`
	CodePath      string `json:"code_path"`
	// §EVAL02 PIT 元数据：数据截止日与来源清单（禁止未来数据泄漏的可审计锚）。
	AsOf      string   `json:"as_of,omitempty"`
	FetchedAt string   `json:"fetched_at,omitempty"`
	Sources   []string `json:"sources,omitempty"`
}

// ManifestInput 清单输入。Config/Dataset/FactorSet 可以是任意可 JSON 序列化对象，
// 只有它们的规范化哈希进入清单；调用方不得把密钥塞进这些对象。
type ManifestInput struct {
	RunID      string
	CreatedAt  time.Time
	CodeCommit string
	Config     any
	Dataset    any
	FactorSet  any
	Seed       int64
	CodePath   string
	AsOf       string
	FetchedAt  string
	Sources    []string
}

// BuildResearchRunManifest 构建确定性清单：同一输入（含 CreatedAt/Seed）必须得到同一哈希。
// FactorVersion 始终带 panelAssemblyTag，回测与实盘共用同一因子装配口径位。
func BuildResearchRunManifest(in ManifestInput) (ResearchRunManifest, error) {
	cfg, err := stableHash(in.Config)
	if err != nil {
		return ResearchRunManifest{}, fmt.Errorf("config hash: %w", err)
	}
	data, err := stableHash(in.Dataset)
	if err != nil {
		return ResearchRunManifest{}, fmt.Errorf("dataset hash: %w", err)
	}
	factor, err := stableHash(in.FactorSet)
	if err != nil {
		return ResearchRunManifest{}, fmt.Errorf("factor hash: %w", err)
	}
	created := in.CreatedAt
	if created.IsZero() {
		created = cntime.Now()
	}
	path := in.CodePath
	if path == "" {
		path = "internal/strategies"
	}
	return ResearchRunManifest{
		RunID:         in.RunID,
		CreatedAt:     created.UTC().Format(time.RFC3339),
		CodeCommit:    in.CodeCommit,
		ConfigHash:    cfg,
		DatasetHash:   data,
		FactorVersion: panelAssemblyTag + ":" + factor,
		Seed:          in.Seed,
		CodePath:      path,
		AsOf:          in.AsOf,
		FetchedAt:     in.FetchedAt,
		Sources:       in.Sources,
	}, nil
}

// ResolveCodeCommit 解析代码指纹：优先构建期注入的包变量，其次环境变量，缺省 unknown。
// 回测/实盘共用同一解析口径，清单里不写任何密钥。
func ResolveCodeCommit(injected string) string {
	if injected != "" && injected != "unknown" {
		return injected
	}
	if v := os.Getenv("QUANT_BUILD_COMMIT"); v != "" {
		return v
	}
	return "unknown"
}

// ResolveDataDir 研究数据目录：QUANT_DATA_DIR 优先，否则 ~/.quant-trading-v2。
func ResolveDataDir() string {
	if v := os.Getenv("QUANT_DATA_DIR"); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".quant-trading-v2"
	}
	return filepath.Join(home, ".quant-trading-v2")
}

// Summary 一行版本摘要（前端/日志/候选 reason 共用，不含任何敏感值）。
func (m ResearchRunManifest) Summary() string {
	short := func(s string) string {
		if len(s) > 12 {
			return s[:12]
		}
		return s
	}
	return fmt.Sprintf("run=%s commit=%s config=%s dataset=%s factor=%s as_of=%s",
		m.RunID, m.CodeCommit, short(m.ConfigHash), short(m.DatasetHash), m.FactorVersion, m.AsOf)
}

// stableHash 对任意 JSON 可序列化值做 sha256；map 键由 encoding/json 排序，结果稳定。
func stableHash(v any) (string, error) {
	if v == nil {
		v = struct{}{}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}
