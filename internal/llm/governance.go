// governance.go §TQ-LLM-GOV（2026-12-30）：研究专用 LLM 泄漏审计纯函数。
//
// 本文件只服务离线 research llm-governance 命令，不接入生产 newsagent.analyzeDeep /
// D1Scorer.BatchScore 信号链；所有函数不读钟、不写库，判定日一律由调用方显式传入。
// English: offline research-only LLM governance helpers (PIT entity masking, deploy-day
// forward ledger guard, fixed DAG ordering). Never wired into production D1/news scoring.
package llm

import (
	"sort"
	"strings"
)

// Entity 公司/主体实体词典条目；KnownFrom/KnownUntil 为决策日可见窗口（YYYY-MM-DD，空=无界）。
// English: entity lexicon entry with PIT visibility window.
type Entity struct {
	StableID   string   `json:"stable_id"`
	Aliases    []string `json:"aliases"`
	KnownFrom  string   `json:"known_from,omitempty"`
	KnownUntil string   `json:"known_until,omitempty"`
}

// MaskCompanyNames 仅使用 asofDay 当天可见的 PIT 实体词典对公司名称做确定性掩码：
// 别名按 rune 长度降序、StableID 稳定排序后替换为固定占位符；映射只在本地评测记录，
// 不进入 prompt/外部日志。未来才出现的实体（KnownFrom>asofDay）不参与掩码。
// English: deterministic PIT-only entity masking; alias order by rune length desc then
// StableID; future entities are ignored.
func MaskCompanyNames(text string, lexicon []Entity, asofDay string) (masked string, hits int) {
	day := strings.TrimSpace(asofDay)
	type rule struct {
		alias string
		id    string
	}
	var rules []rule
	seenAlias := map[string]bool{}
	for _, e := range lexicon {
		id := strings.TrimSpace(e.StableID)
		if id == "" {
			continue
		}
		if from := strings.TrimSpace(e.KnownFrom); from != "" && day != "" && day < from {
			continue
		}
		if until := strings.TrimSpace(e.KnownUntil); until != "" && day != "" && day > until {
			continue
		}
		for _, a := range e.Aliases {
			a = strings.TrimSpace(a)
			if a == "" || seenAlias[a] {
				continue
			}
			seenAlias[a] = true
			rules = append(rules, rule{alias: a, id: id})
		}
	}
	// 稳定排序：别名 rune 长度降序，同长度按别名/StableID 升序，避免长名被短名截断。
	sort.SliceStable(rules, func(i, j int) bool {
		li, lj := len([]rune(rules[i].alias)), len([]rune(rules[j].alias))
		if li != lj {
			return li > lj
		}
		if rules[i].alias != rules[j].alias {
			return rules[i].alias < rules[j].alias
		}
		return rules[i].id < rules[j].id
	})
	masked = text
	for _, r := range rules {
		n := strings.Count(masked, r.alias)
		if n == 0 {
			continue
		}
		hits += n
		masked = strings.ReplaceAll(masked, r.alias, "[ENTITY:"+r.id+"]")
	}
	return masked, hits
}

// ForwardLedgerStartsAtDeploy 研究候选前瞻账本只接收 sampleDay >= modelDeployDay 的样本；
// 更早样本返回 false，由调用方标记 pre_deploy_contaminated 并排除出前瞻绩效。
// English: forward ledger only accepts samples on/after model deployment day.
func ForwardLedgerStartsAtDeploy(sampleDay, modelDeployDay string) bool {
	s := strings.TrimSpace(sampleDay)
	d := strings.TrimSpace(modelDeployDay)
	if s == "" || d == "" {
		return false
	}
	return s >= d
}

// DAGStage 研究 DAG 固定阶段。
type DAGStage string

const (
	StagePreRegister    DAGStage = "pre_register"
	StageEvidenceFreeze DAGStage = "evidence_freeze"
	StageHypothesis     DAGStage = "hypothesis"
	StageCounterfactual DAGStage = "counterfactual"
	StageModelRun       DAGStage = "model_run"
	StageBlindScore     DAGStage = "blind_score"
	StageRedteam        DAGStage = "redteam"
	StageReport         DAGStage = "report"
)

// CanonicalDAGStages 固定阶段全序（唯一真源）。
var CanonicalDAGStages = []DAGStage{
	StagePreRegister, StageEvidenceFreeze, StageHypothesis, StageCounterfactual,
	StageModelRun, StageBlindScore, StageRedteam, StageReport,
}

// ValidateDAGOrder 严格校验 DAG 阶段顺序：必须从 pre_register 起、包含 evidence_freeze、
// 严格递增且不可跳过阶段或回写探索期（任何乱序/缺阶段/重复均拒绝）。
// English: strict DAG ordering validation (no skipped pre-register/freeze, no rollback).
func ValidateDAGOrder(order []DAGStage) bool {
	if len(order) == 0 || len(order) != len(CanonicalDAGStages) {
		return false
	}
	for i, st := range CanonicalDAGStages {
		if order[i] != st {
			return false
		}
	}
	return true
}
