// fuyao_news_score.go — §FUYAO-NEWS（2026-12-26）公告/快讯负向事件评分。
//
// 口径（docs/PLAN_FUYAO_SANDBOX_OPTIMIZATION_20261225.md §3.4）：
//   - 云端结构化评分：优先走运营配置的 LLM（internal/llmcfg 唯一权威链），
//     输出 src="llm"、model_version=实际模型名；
//   - LLM 未配置/调用失败/输出不可解析时降级为确定性规则分（src="rule"、
//     model_version=NULL），绝不把失败当成功、绝不补 0 冒充；
//   - 缺分/空文本不写行；结果只落 ths_stock_news_risk（研究/风险名单输入），
//     不把原文写进 PARAMS，沙箱只读数值。
package main

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/llm"
	"quant-trading-v2/internal/llmcfg"
)

// fuyaoNegKeywords 确定性规则降级用的负面事件关键词（固定词表，命中数决定强度）。
var fuyaoNegKeywords = []string{
	"立案", "行政处罚", "监管措施", "警示函", "监管函", "问询函", "关注函",
	"通报批评", "公开谴责", "违规", "违法", "被罚", "罚款", "处罚",
	"退市风险", "暂停上市", "终止上市", "退市", "ST", "*ST",
	"预亏", "亏损", "预减", "下修", "业绩大幅下滑", "业绩预减",
	"商誉减值", "资产减值", "计提减值", "减值准备",
	"冻结", "质押", "平仓", "爆仓", "诉讼", "仲裁", "失信", "被执行",
	"留置", "逮捕", "拘留", "调查", "风险提示", "减持", "解禁",
	"终止重组", "中止审查", "取消审核", "被否", "停产", "事故",
	"火灾", "爆炸", "召回", "败诉", "违约", "逾期", "资金占用",
	"违规担保", "会计差错", "造假", "内幕", "操纵", "短线交易",
}

// fuyaoNewsScore 单条公告/快讯的结构化评分结果。
type fuyaoNewsScore struct {
	Neg          bool
	AbsScore     float64
	Src          string
	ModelVersion *string
}

// fuyaoRuleNewsScore 确定性规则评分：命中负面词表才判负，得分 [0.4,1.0]（每命中一条 +0.15）。
// 无命中返回 Neg=false、AbsScore=0、Src=rule（用于 neg_cnt 计数为 0，不写风险行）。
func fuyaoRuleNewsScore(title, body string) fuyaoNewsScore {
	text := strings.TrimSpace(title) + " " + strings.TrimSpace(body)
	hits := 0
	for _, kw := range fuyaoNegKeywords {
		if kw != "" && strings.Contains(text, kw) {
			hits++
		}
	}
	if hits == 0 {
		return fuyaoNewsScore{Src: "rule"}
	}
	score := 0.4 + 0.15*float64(hits)
	if score > 1.0 {
		score = 1.0
	}
	return fuyaoNewsScore{Neg: true, AbsScore: score, Src: "rule"}
}

const fuyaoNewsScoreSystem = "你是A股公告/快讯风险分类器。只输出一行JSON：{\"neg\":true|false,\"abs_score\":0到1的小数}。" +
	"仅对明确负面事件（立案、处罚、违规、减持、预亏、亏损、退市风险、诉讼、冻结、下修等）判 neg=true 并给高分（0.7-1.0）；" +
	"中性、无实质影响或正面事件一律 neg=false, abs_score=0；不确定时按非负面给 0。"

// fuyaoNewsScorer 评分器：LLM 可用时走 LLM，否则/失败降级规则；同一次运行内按 key 去重缓存。
// fuyaoNewsLLMMaxCallsPerRun / fuyaoNewsLLMBudget 限制单次 news-notice 同步的 LLM 调用上限与墙钟预算：
// 运营模型常为推理模型（单次超时保底 120s），若对数千条公告/快讯逐条无上限串行调 LLM，
// 会在落 ths_stock_news_daily 前打穿 systemd TimeoutStartSec（盘前 900s/盘后 1800s）。
// 超出预算后确定性降级为规则分（src=rule），绝不阻断落库，也不吞掉已完成的 LLM 分。
const (
	// §FUYAO-LLM-WIRING 阶段 0：提高 LLM 覆盖率（20→60 次 / 60s→180s），仍在
	// premarket 720s / eod 1500s 组合软预算内留出余量。
	fuyaoNewsLLMMaxCallsPerRun = 60
	fuyaoNewsLLMBudget         = 180 * time.Second
)

type fuyaoNewsScorer struct {
	llmClient     *llm.Client
	model         string
	cache         map[string]fuyaoNewsScore
	maxLLMCalls   int
	llmBudget     time.Duration
	llmDeadline   time.Time
	llmCalls      int
	llmStopLogged bool
	srcLLM        int
	srcRule       int
}

// newFuyaoNewsScorer 经 llmcfg 权威链装配 LLM；无 key/初始化失败时返回纯规则评分器。
func newFuyaoNewsScorer() *fuyaoNewsScorer {
	s := &fuyaoNewsScorer{
		cache:       map[string]fuyaoNewsScore{},
		maxLLMCalls: fuyaoNewsLLMMaxCallsPerRun,
		llmBudget:   fuyaoNewsLLMBudget,
		llmDeadline: cntime.Now().Add(fuyaoNewsLLMBudget),
	}
	dir := strings.TrimSpace(os.Getenv("QUANT_DATA_DIR"))
	if dir == "" {
		dir = llmcfg.DefaultDataDir()
	}
	cfgMgr := config.NewManager(filepath.Join(dir, "config.json"))
	am := auth.NewManager(dir)
	if err := am.Init(); err != nil {
		log.Printf("FUYAO_NEWS_SCORE_LLM_SKIP reason=auth_init err=%v", err)
		return s
	}
	c := llmcfg.Resolve(cfgMgr, am)
	if len(c.APIKeys) == 0 {
		log.Printf("FUYAO_NEWS_SCORE_LLM_SKIP reason=no_api_key")
		return s
	}
	s.llmClient = llm.New(c)
	model := strings.TrimSpace(c.Model)
	if model == "" {
		model = llm.DefaultModel
	}
	if cm := strings.TrimSpace(c.ClassifierModel); cm != "" {
		model = cm
	}
	s.model = model
	return s
}

// scoreLLM 调 LLM 并解析 JSON；任何异常/越界/不可解析返回 ok=false 由调用方降级规则。
func (s *fuyaoNewsScorer) scoreLLM(title, body string) (fuyaoNewsScore, bool) {
	if s.llmClient == nil {
		return fuyaoNewsScore{}, false
	}
	text := strings.TrimSpace(title) + "\n" + strings.TrimSpace(body)
	if len(text) > 1200 {
		text = text[:1200]
	}
	out, err := s.llmClient.ChatClassifier(fuyaoNewsScoreSystem, text)
	if err != nil {
		return fuyaoNewsScore{}, false
	}
	start := strings.Index(out, "{")
	end := strings.LastIndex(out, "}")
	if start < 0 || end <= start {
		return fuyaoNewsScore{}, false
	}
	var parsed struct {
		Neg      bool     `json:"neg"`
		AbsScore *float64 `json:"abs_score"`
	}
	if err := json.Unmarshal([]byte(out[start:end+1]), &parsed); err != nil || parsed.AbsScore == nil {
		return fuyaoNewsScore{}, false
	}
	score := *parsed.AbsScore
	if score < 0 {
		score = 0
	}
	if score > 1 {
		score = 1
	}
	if parsed.Neg && score == 0 {
		score = 0.5
	}
	model := s.model
	return fuyaoNewsScore{Neg: parsed.Neg || score > 0, AbsScore: score, Src: "llm", ModelVersion: &model}, true
}

// Score 对单条文本评分（key 为空不去重）；LLM 调用受单次运行预算/次数上限约束，超预算或失败自动降级规则。
func (s *fuyaoNewsScorer) Score(key, title, body string) fuyaoNewsScore {
	if key != "" {
		if v, ok := s.cache[key]; ok {
			return v
		}
	}
	if s.llmClient != nil {
		allow := s.maxLLMCalls > 0 && s.llmCalls < s.maxLLMCalls &&
			(s.llmDeadline.IsZero() || cntime.Now().Before(s.llmDeadline))
		if allow {
			s.llmCalls++
			if res, ok := s.scoreLLM(title, body); ok {
				s.srcLLM++
				if key != "" {
					s.cache[key] = res
				}
				return res
			}
		} else if !s.llmStopLogged {
			s.llmStopLogged = true
			log.Printf("FUYAO_NEWS_LLM_BUDGET_STOP llm_calls=%d max_calls=%d budget=%s",
				s.llmCalls, s.maxLLMCalls, s.llmBudget)
		}
	}
	res := fuyaoRuleNewsScore(title, body)
	s.srcRule++
	if key != "" {
		s.cache[key] = res
	}
	return res
}

// logSrcStats 打本次运行的 LLM/规则来源计数（§FUYAO-LLM-WIRING 阶段 0 覆盖率观测）。
func (s *fuyaoNewsScorer) logSrcStats() {
	if s == nil {
		return
	}
	log.Printf("FUYAO_NEWS_SCORE_SRC src=llm n=%d", s.srcLLM)
	log.Printf("FUYAO_NEWS_SCORE_SRC src=rule n=%d", s.srcRule)
}
