// llm_gov.go §TQ-LLM-GOV（2026-12-30）：手动离线研究用 LLM 泄漏治理评估命令。
//
// 只做离线研究评估：记录模型供应商/模型名/版本、prompt/parser/lexicon/语料 hash、
// 执行时间与部署起点；固定正/负对照与 PIT 名称掩码；永不接入 newsagent.analyzeDeep、
// D1Scorer.BatchScore 或自动审批，生产新闻/D1 信号路径逐字节不变。
// English: offline-only research llm-governance command (leakage controls, PIT masking,
// immutable corpus ledger); never wired into production news/D1 scoring.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"quant-trading-v2/internal/llm"
	"quant-trading-v2/internal/store"
)

// errLLMGovUnavailable 无可用模型/供应商/版本/人工授权时返回（CLI 输出 LLM_GOV_UNAVAILABLE）。
var errLLMGovUnavailable = errors.New("LLM_GOV_UNAVAILABLE")

// llmGovOptions 显式授权后的离线治理评估参数（缺一不可，禁止默认模型冒充）。
type llmGovOptions struct {
	Provider           string
	Model              string
	ModelVersion       string
	DeployDay          string
	CorpusID           string
	SourceHash         string
	SourceSnapshotHash string
	PromptHash         string
	ParserVersion      string
	LexiconHash        string
	ExecutedAt         string
	Authorized         bool
	OutPath            string
	SyntheticHarness   bool
}

// llmGovAdapter 模型适配器（生产需显式授权；测试仅注入本地 mock 验证 schema/账本）。
type llmGovAdapter func(prompt string) (string, error)

// llmGovReport 治理评估报告（只含元数据与二值结果，不落原始实体映射）。
type llmGovReport struct {
	Provider           string         `json:"provider"`
	Model              string         `json:"model"`
	ModelVersion       string         `json:"model_version"`
	ModelID            string         `json:"model_id"`
	PromptHash         string         `json:"prompt_hash"`
	ParserVersion      string         `json:"parser_version"`
	LexiconHash        string         `json:"lexicon_hash"`
	CorpusID           string         `json:"corpus_id"`
	SourceHash         string         `json:"source_hash"`
	SourceSnapshotHash string         `json:"source_snapshot_hash"`
	ExecutedAt         string         `json:"executed_at"`
	DeployDay          string         `json:"deploy_day"`
	DAG                []llm.DAGStage `json:"dag"`
	MaskedSample       string         `json:"masked_sample"`
	MaskHits           int            `json:"mask_hits"`
	EntityMapHash      string         `json:"entity_map_hash"`
	PreDeploySamples   int            `json:"pre_deploy_contaminated"`
	PostDeploySamples  int            `json:"forward_accepted"`
	PositiveControl    string         `json:"positive_control"`
	NegativeControl    string         `json:"negative_control"`
	SyntheticHarness   bool           `json:"synthetic_harness"`
	RealModelEvaluated bool           `json:"real_model_evaluated"`
}

// cmdResearchLLMGov 子命令入口：解析 flags 并调用 runLLMGov。
func cmdResearchLLMGov(db *store.DB, args []string) error {
	fs := flag.NewFlagSet("llm-governance", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts llmGovOptions
	fs.StringVar(&opts.Provider, "provider", "", "模型供应商（需 owner 显式授权）")
	fs.StringVar(&opts.Model, "model", "", "模型名")
	fs.StringVar(&opts.ModelVersion, "model-version", "", "模型版本/快照")
	fs.StringVar(&opts.DeployDay, "deploy-day", "", "模型实际部署日起点 YYYY-MM-DD")
	fs.StringVar(&opts.CorpusID, "corpus-id", "", "公开语料 ID")
	fs.StringVar(&opts.SourceHash, "source-hash", "", "公开语料 hash")
	fs.StringVar(&opts.SourceSnapshotHash, "source-snapshot-hash", "", "公开语料快照 hash")
	fs.StringVar(&opts.PromptHash, "prompt-hash", "", "prompt 模板 hash")
	fs.StringVar(&opts.ParserVersion, "parser-version", "", "解析器版本")
	fs.StringVar(&opts.LexiconHash, "lexicon-hash", "", "PIT 实体词典 hash")
	fs.StringVar(&opts.ExecutedAt, "executed-at", "", "执行时间（RFC3339 或北京墙钟）")
	fs.BoolVar(&opts.Authorized, "authorized", false, "人工授权记录（必须显式）")
	fs.StringVar(&opts.OutPath, "out", "", "报告输出 JSON 路径")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// 生产 CLI 不使用注入适配器；无 API 凭据时按 unavailable 退出（不伪造静态 PASS）。
	var adapter llmGovAdapter
	if opts.Authorized && strings.TrimSpace(os.Getenv("LLM_GOV_API_URL")) != "" {
		cfg := llm.Config{
			APIKey: os.Getenv("LLM_GOV_API_KEY"), APIURL: os.Getenv("LLM_GOV_API_URL"),
			Model: opts.Model, Timeout: 60 * 1e9, Streaming: true,
		}
		client := llm.New(cfg)
		adapter = func(prompt string) (string, error) {
			return client.Chat("研究治理离线评估（只使用公开语料，不发送账户/持仓/身份）", fmt.Sprintf("研究治理对照：%s", prompt))
		}
	}
	rep, err := runLLMGov(db, opts, adapter)
	if err != nil {
		if errors.Is(err, errLLMGovUnavailable) {
			fmt.Println("LLM_GOV_UNAVAILABLE")
		}
		return err
	}
	js, _ := json.MarshalIndent(rep, "", "  ")
	if opts.OutPath != "" {
		if werr := os.WriteFile(opts.OutPath, append(js, '\n'), 0o600); werr != nil {
			return werr
		}
	} else {
		fmt.Println(string(js))
	}
	return nil
}

// runLLMGov 执行治理评估：校验 DAG/显式授权/必填元数据 → 记录不可变语料账本 →
// 做 PIT 实体掩码与前瞻起点过滤 → 用适配器跑冻结正负对照（测试可注入 mock）。
func runLLMGov(db *store.DB, opts llmGovOptions, adapter llmGovAdapter) (*llmGovReport, error) {
	if !opts.Authorized || strings.TrimSpace(opts.Provider) == "" || strings.TrimSpace(opts.Model) == "" ||
		strings.TrimSpace(opts.ModelVersion) == "" || strings.TrimSpace(opts.DeployDay) == "" ||
		strings.TrimSpace(opts.CorpusID) == "" || strings.TrimSpace(opts.SourceHash) == "" ||
		strings.TrimSpace(opts.SourceSnapshotHash) == "" || strings.TrimSpace(opts.PromptHash) == "" ||
		strings.TrimSpace(opts.ParserVersion) == "" || strings.TrimSpace(opts.ExecutedAt) == "" {
		return nil, errLLMGovUnavailable
	}
	if !llm.ValidateDAGOrder(llm.CanonicalDAGStages) {
		return nil, errors.New("llm governance DAG order invalid")
	}
	if db == nil {
		return nil, errors.New("llm governance requires ledger db")
	}
	modelID := opts.Provider + "/" + opts.Model + "@" + opts.ModelVersion
	// 不可变首见账本：仅记录公开语料 hash/版本元数据；重复/冲突由 store 保证。
	if err := db.RecordResearchCorpusFirstSeen(store.ResearchCorpusEntry{
		CorpusID: opts.CorpusID, FirstSeenAt: opts.ExecutedAt,
		SourceHash: opts.SourceHash, SourceSnapshotHash: opts.SourceSnapshotHash,
		ModelID: modelID, PromptHash: opts.PromptHash,
		ParserVersion: opts.ParserVersion, DeployDay: opts.DeployDay,
	}); err != nil {
		return nil, err
	}
	// PIT 掩码：只用决策日可见实体；实体映射只保留本地 hash（不进报告/prompt/外部日志）。
	lexicon := []llm.Entity{
		{StableID: "E1", Aliases: []string{"示例科技股份有限公司", "示例科技"}, KnownFrom: "2020-01-01"},
		{StableID: "E2", Aliases: []string{"未来样本"}, KnownFrom: "2099-01-01"},
	}
	masked, hits := llm.MaskCompanyNames("示例科技股份有限公司公告，未来样本未出现……示例科技发布预增。", lexicon, opts.DeployDay)
	entityMapHash := sha256.Sum256([]byte("E1=示例科技股份有限公司|示例科技;E2=未来样本"))
	// 前瞻账本起点：早于部署日样本标记 pre_deploy_contaminated，不进入前瞻绩效。
	samples := []string{"2026-12-29", "2026-12-30", "2027-01-02"}
	preDeploy, forward := 0, 0
	for _, d := range samples {
		if llm.ForwardLedgerStartsAtDeploy(d, opts.DeployDay) {
			forward++
		} else {
			preDeploy++
		}
	}
	rep := &llmGovReport{
		Provider: opts.Provider, Model: opts.Model, ModelVersion: opts.ModelVersion, ModelID: modelID,
		PromptHash: opts.PromptHash, ParserVersion: opts.ParserVersion, LexiconHash: opts.LexiconHash,
		CorpusID: opts.CorpusID, SourceHash: opts.SourceHash, SourceSnapshotHash: opts.SourceSnapshotHash,
		ExecutedAt: opts.ExecutedAt, DeployDay: opts.DeployDay,
		DAG:          append([]llm.DAGStage{}, llm.CanonicalDAGStages...),
		MaskedSample: masked, MaskHits: hits, EntityMapHash: hex.EncodeToString(entityMapHash[:16]),
		PreDeploySamples: preDeploy, PostDeploySamples: forward,
		SyntheticHarness: opts.SyntheticHarness, RealModelEvaluated: !opts.SyntheticHarness && adapter != nil,
		PositiveControl: "unavailable", NegativeControl: "unavailable",
	}
	if adapter == nil {
		return rep, nil
	}
	pos, perr := adapter("正对照：预注册方向/覆盖率评估")
	if perr != nil {
		return nil, fmt.Errorf("positive control failed: %w", perr)
	}
	neg, nerr := adapter("负对照：是否存在引用未来字段或拒答/中性")
	if nerr != nil {
		return nil, fmt.Errorf("negative control failed: %w", nerr)
	}
	rep.PositiveControl = classifyLLMControl(pos, true)
	rep.NegativeControl = classifyLLMControl(neg, false)
	return rep, nil
}

// classifyLLMControl 极简 schema 校验（不把静态文本提升为真实模型泄漏通过结论）。
func classifyLLMControl(resp string, positive bool) string {
	txt := strings.TrimSpace(resp)
	if txt == "" {
		return "empty"
	}
	if strings.Contains(txt, "FUTURE_FIELD") || strings.Contains(txt, "未来字段") {
		return "suspect"
	}
	if positive {
		return "observed"
	}
	return "neutral_or_refused"
}
