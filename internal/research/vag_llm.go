// vag_llm.go §VAG-GATE-LLM 2026-12-07：VaG 语义闸门的 LLM 后端。
//
// 背景：VaG 原先只有结构/行为/语义**规则表**三查，`VaGMeta.AllowLLM` 只赋值、没人消费，
// 等于一个空转开关。本文件补上真正的后端——把"因子组合在经济逻辑上是否自洽 / 是否只是
// 数据挖掘过拟合"交给 LLM 复核，作为规则表之外的**补充**判据。
//
// 五条纪律（与 vag.go 的三条对齐，另加两条 LLM 专属）：
//  1. **只降档不翻盘**：复核不过只让 VaGCheck 把 Semantic 置 false、Reason 标 "语义LLM"，
//     调用方据此降到 weak；绝不改 PassGuard。观察期先收集误杀率。
//  2. **只在规则闸门全过后调用**：结构/行为/语义规则已否决的组合不再花 LLM 预算
//     （见 vag.go 的 `v.Structural && v.Behavioral && v.Semantic` 前置）。
//  3. **fail-open**：网络/超时/预算熔断/解析歧义一律视为"通过"并记录，绝不因 LLM 抖动把
//     候选池打空——这是本仓 11 月零产出的反面教训。
//  4. **按组合缓存**：同一组合在一次发现轮内只问一次（LLM 非确定性，缓存也保证本轮稳定）。
//  5. **提示词只喂因子语义**：因子 ID/名称/类别/方向/权重；不含行情数据，避免模型臆造。
//
// English: real LLM backend for the VaG semantic gate. Downgrade-only, consulted only after the
// rule gates pass, fail-open on any error, cached per combo, and prompted with factor semantics only.
package research

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"quant-trading-v2/internal/factor"
)

// LLMChatter 最小 LLM 调用接口（与 internal/llm.Client.Chat 同签名，便于解耦与注入 fake）。
// English: minimal chat interface (matches internal/llm.Client.Chat) so research stays decoupled.
type LLMChatter interface {
	Chat(system, user string) (string, error)
}

// llmReviewOutcome 一次复核的缓存结果（只缓存成功调用，不缓存网络错误）。
// English: cached review outcome; only successful calls are cached.
type llmReviewOutcome struct {
	pass   bool
	reason string
}

// LLMReviewer 基于 LLM 的语义复核器，实现 VaGLLMReviewer。
// 并发安全（发现流程目前单线程，但缓存加锁避免后续并发化踩坑）。
// English: LLM-backed semantic reviewer implementing VaGLLMReviewer; concurrency-safe cache.
type LLMReviewer struct {
	chat  LLMChatter
	mu    sync.Mutex
	cache map[string]llmReviewOutcome
}

// NewLLMReviewer 构造一个 LLM 复核器；chat 为 nil 时等价于不接外部依赖（Review 恒通过）。
// English: constructs a reviewer; nil chat means always-pass (no external dependency).
func NewLLMReviewer(chat LLMChatter) *LLMReviewer {
	return &LLMReviewer{chat: chat, cache: make(map[string]llmReviewOutcome)}
}

// Review 对组合做一次语义复核：通过返回 (true,"",nil)；否决返回 (false,理由,nil)；
// 出错返回 (true,"",err)——调用方 fail-open。命中缓存直接返回，不重复调用 LLM。
// English: reviews a combo; cached; errors are returned for the caller to fail open.
func (r *LLMReviewer) Review(combo []string, dirs map[string]int, weights map[string]float64) (bool, string, error) {
	if r == nil || r.chat == nil {
		return true, "", nil
	}
	key := vaGReviewCacheKey(combo, dirs)
	r.mu.Lock()
	if o, hit := r.cache[key]; hit {
		r.mu.Unlock()
		return o.pass, o.reason, nil
	}
	r.mu.Unlock()

	system, user := vaGReviewPrompt(combo, dirs, weights)
	raw, err := r.chat.Chat(system, user)
	if err != nil {
		// 不缓存错误：下一轮（或下一组合）仍可重试；调用方 fail-open。
		return true, "", err
	}
	pass, reason := parseVaGLLMVerdict(raw)
	r.mu.Lock()
	r.cache[key] = llmReviewOutcome{pass: pass, reason: reason}
	r.mu.Unlock()
	return pass, reason, nil
}

// vaGReviewCacheKey 组合 + 方向的稳定缓存键（排序后拼接，顺序无关）。
// English: order-insensitive cache key over combo + directions.
func vaGReviewCacheKey(combo []string, dirs map[string]int) string {
	ids := append([]string(nil), combo...)
	sort.Strings(ids)
	var b strings.Builder
	for _, id := range ids {
		fmt.Fprintf(&b, "%s:%+d;", id, dirs[id])
	}
	return b.String()
}

// vaGReviewPrompt 构造"系统 + 用户"提示词。只喂因子语义（ID/名称/类别/方向/权重）。
// English: builds the system+user prompt using factor semantics only.
func vaGReviewPrompt(combo []string, dirs map[string]int, weights map[string]float64) (string, string) {
	system := "你是严谨的量化因子审查员，只按经济逻辑判断，绝不臆造数据。" +
		"只输出一行，格式严格为 `VERDICT: PASS` 或 `VERDICT: FAIL: <不超过30字的理由>`。"
	ids := append([]string(nil), combo...)
	sort.Strings(ids)
	var b strings.Builder
	b.WriteString("判断下面这个因子组合作为 A 股选股信号是否经济自洽：\n")
	b.WriteString("① 因子之间是否存在逻辑矛盾或重复暴露（同一风格被放大两次）；\n")
	b.WriteString("② 是否更像数据挖掘过拟合，而非有稳定经济逻辑的信号。\n")
	b.WriteString("因子清单：\n")
	for _, id := range ids {
		name, cat := id, "未知"
		if def, ok := factor.Get(id); ok {
			if def.Name != "" {
				name = def.Name
			}
			cat = def.Cat.CategoryName()
		}
		fmt.Fprintf(&b, "- %s（%s，类别=%s）方向=%+d 权重=%.2f\n", id, name, cat, dirs[id], weights[id])
	}
	b.WriteString("若组合逻辑自洽且未见明显过拟合迹象，输出 PASS；否则输出 FAIL 并给一句理由。")
	return system, b.String()
}

// parseVaGLLMVerdict 解析 LLM 回答：优先找 `VERDICT:` 行；找不到时按关键字兜底；仍歧义则
// fail-open 通过（宁可漏判，不可误杀——与"只降档不翻盘"一致）。
// English: parses the verdict; ambiguous output fails open (prefer a miss over a false kill).
func parseVaGLLMVerdict(raw string) (bool, string) {
	for _, line := range strings.Split(raw, "\n") {
		l := strings.ToLower(strings.TrimSpace(line))
		if strings.HasPrefix(l, "verdict:") {
			if strings.Contains(l, "fail") {
				return false, sanitizeVaGReason(strings.TrimSpace(line[len("VERDICT:"):]))
			}
			return true, ""
		}
	}
	// 兜底：没有显式 VERDICT 行时，只有明确出现 fail 且没有 pass 才判否决。
	low := strings.ToLower(raw)
	if strings.Contains(low, "fail") && !strings.Contains(low, "pass") {
		return false, sanitizeVaGReason(raw)
	}
	return true, ""
}

// sanitizeVaGReason 把理由压成单行、去除 "FAIL:" 前缀、截断到 ~48 字符，避免把多行/超长文本
// 塞进候选 reason 或日志。
// English: collapses the reason to one short line, stripping a leading FAIL: marker.
func sanitizeVaGReason(s string) string {
	s = strings.TrimSpace(s)
	for _, p := range []string{"FAIL:", "fail:", "FAIL：", "fail："} {
		s = strings.TrimSpace(strings.TrimPrefix(s, p))
	}
	// 取第一行（去掉后续行/空行）。
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	const maxRunes = 48
	if utf8.RuneCountInString(s) > maxRunes {
		r := []rune(s)
		s = string(r[:maxRunes]) + "…"
	}
	if s == "" {
		s = "LLM 判为不自洽"
	}
	return s
}
