// registry.go — §EVAL02-20261220 研究实验注册表（runs/research_registry.jsonl，不入库）。
//
// 最小实现：每行一条 ResearchRunManifest JSON（追加写 + 按 run_id 索引查询/对比），
// 不引入 MLflow 等重依赖；只写哈希与标识，不写密钥。并发追加用 O_APPEND 单行写入，
// 单行 > PIPE_BUF 时由文件锁串行化（同机 2C/4G 规模足够）。
package research

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"quant-trading-v2/internal/filelock"
)

// RunRegistryFile 注册表文件名（相对 dataDir）。
const RunRegistryFile = "research_registry.jsonl"

// CandidateManifestDir 候选回测 manifest 目录（相对 dataDir，供回测状态接口展示）。
const CandidateManifestDir = "research_manifests"

// AppendRunRegistry 追加一条研究清单到 <dataDir>/research_registry.jsonl。
// 同一 run_id 重复追加时保留历史（JSONL 只追加，不覆盖）；空 run_id 拒绝。
func AppendRunRegistry(dataDir string, m ResearchRunManifest) error {
	if dataDir == "" {
		return fmt.Errorf("research registry dataDir empty")
	}
	if m.RunID == "" {
		return fmt.Errorf("research registry run_id required")
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(dataDir, RunRegistryFile)
	// O_RDWR（而非 O_WRONLY）：Windows 的 LockFileEx 拒绝只写句柄（ERROR_ACCESS_DENIED），
	// O_APPEND 仍保证追加写语义不变。
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := filelock.Lock(f); err != nil {
		return err
	}
	defer func() { _ = filelock.Unlock(f) }()
	_, err = f.Write(append(raw, '\n'))
	return err
}

// RunRegistryFilter 注册表过滤条件（空字段=不限制）。
type RunRegistryFilter struct {
	RunID         string
	CodeCommit    string
	ConfigHash    string
	DatasetHash   string
	FactorVersion string
}

// matches 判断运行清单是否满足给定过滤条件（各字段为空表示不筛选）。
func (m ResearchRunManifest) matches(f RunRegistryFilter) bool {
	if f.RunID != "" && m.RunID != f.RunID {
		return false
	}
	if f.CodeCommit != "" && m.CodeCommit != f.CodeCommit {
		return false
	}
	if f.ConfigHash != "" && m.ConfigHash != f.ConfigHash {
		return false
	}
	if f.DatasetHash != "" && m.DatasetHash != f.DatasetHash {
		return false
	}
	if f.FactorVersion != "" && m.FactorVersion != f.FactorVersion {
		return false
	}
	return true
}

// QueryRunRegistry 读取注册表并按过滤条件返回匹配清单；文件不存在返回空切片（不报错）。
func QueryRunRegistry(dataDir string, filter RunRegistryFilter) ([]ResearchRunManifest, error) {
	path := filepath.Join(dataDir, RunRegistryFile)
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return []ResearchRunManifest{}, nil
		}
		return nil, err
	}
	defer f.Close()
	out := []ResearchRunManifest{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var m ResearchRunManifest
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			// 畸形行跳过（保留其余历史，不让一行坏数据拖垮查询）。
			continue
		}
		if m.matches(filter) {
			out = append(out, m)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// WriteCandidateManifest 将候选最近一次回测的清单写到 <dataDir>/research_manifests/candidate_<id>.json，
// 供 GET /api/research/backtest/{id} 展示版本摘要（旧候选无文件时接口省略字段，不报错）。
func WriteCandidateManifest(dataDir string, candidateID int64, m ResearchRunManifest) error {
	if dataDir == "" || candidateID <= 0 {
		return fmt.Errorf("candidate manifest requires dataDir and candidateID")
	}
	dir := filepath.Join(dataDir, CandidateManifestDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, fmt.Sprintf("candidate_%d.json", candidateID)), raw, 0o644)
}

// ReadCandidateManifest 读取候选最近一次回测清单；不存在返回 nil, nil。
func ReadCandidateManifest(dataDir string, candidateID int64) (*ResearchRunManifest, error) {
	if dataDir == "" || candidateID <= 0 {
		return nil, nil
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, CandidateManifestDir, fmt.Sprintf("candidate_%d.json", candidateID)))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var m ResearchRunManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return &m, nil
}
