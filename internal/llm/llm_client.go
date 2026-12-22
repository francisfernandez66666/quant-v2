// llm_client.go：自 llm.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"

	"strings"
	"time"
)

// Message 对话消息，包含角色和内容。
// （Message is a chat message with a role and content.）
type Message struct {
	// 角色（system/user/assistant）
	Role string `json:"role"`
	// 消息内容
	Content string `json:"content"`
	// §PROD-LLM2（2026-09-18 生产实录）响应侧思维链字段：部分推理模型/网关（非流式）把正文只写进
	// reasoning_content 而 content 为空。请求体里恒为空串，omitempty 保证不出现在出站 JSON。
	// English: §PROD-LLM2 — response-side chain-of-thought field; some reasoning models/gateways put the
	// answer only in reasoning_content with empty content. omitempty keeps it out of request bodies.
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

// ChatRequest 聊天补全请求体。
// （ChatRequest is the chat-completion request body.）
type ChatRequest struct {
	// 模型名
	Model string `json:"model"`
	// 消息列表
	Messages []Message `json:"messages"`
}

// ChatResponse 聊天补全响应体。
// （ChatResponse is the chat-completion response body.）
type ChatResponse struct {
	// 候选回复
	Choices []struct {
		// 回复消息
		Message Message `json:"message"`
		// §PROD-LLM2 结束原因（stop/length/content_filter…）——空响应诊断证据字段
		// English: §PROD-LLM2 — finish reason, carried in the empty-response diagnostic error.
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	// §GAP5.1 token 用量（成本治理）
	Usage llmUsage `json:"usage"`
}

// llmUsage 单次请求的 token 用量元数据（OpenAI 兼容口径）。
type llmUsage struct {
	// 提示 token 数
	PromptTokens int64 `json:"prompt_tokens"`
	// 补全 token 数
	CompletionTokens int64 `json:"completion_tokens"`
	// 总 token 数
	TotalTokens int64 `json:"total_tokens"`
}

// Chat 向 SiliconFlow API 发送对话请求。先传入 system 提示词（设定角色和输出格式），再传入 user 问题。
// 默认走流式（SSE）响应：推理模型在非流式下需等整段生成（含思维链）完毕才返回，首字延迟极高、
// 易被"等待响应头超时"误杀；流式下首个分片秒级到达，CoT 期间持续有 reasoning_content 心跳，
// 只有真正卡死（相邻分片超过 idleTimeout）才报错。流式解析失败时自动回落到非流式一次性取回。
// 上游 API 失败/超时返回错误，调用方应据此做好重试或兜底。
// （Chat sends a chat request to the SiliconFlow API: a system prompt first (role + output format),
// then the user question. It streams (SSE) by default: reasoning models return the first token quickly
// in streaming, with reasoning_content heartbeats during CoT; only a real stall (adjacent chunks beyond
// idleTimeout) errors out. A failed stream parse falls back to a one-shot non-streaming call. Errors on
// upstream API failure/timeout let callers retry or fall back.）
func (c *Client) Chat(system, user string) (string, error) {
	if len(c.apiKeys) == 0 {
		return "", ErrNoAPIKey // 未配置任何 key，直接报错（§FIX-9d 哨兵化，消息不变）
	}

	req := ChatRequest{
		Model: c.model,
		Messages: []Message{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		},
	}
	return c.do(req) // 走统一请求路径（含流式/非流式/多 key 轮换）
}

// ChatClassifier 用分类专用模型执行对话（未配置分类模型时回落到主模型，与 Chat 一致）。
// 供 Stage0/1 等"快速分类/初筛"批量调用使用：可用轻量快速模型分流，把深度分析（D1 评分、
// Stage2 深度归因、股票咨询）留给主模型，从而在保证质量的前提下显著加快分类吞吐。
// （ChatClassifier runs the chat with the optional classifier model, falling back to the main model when
// unset (identical to Chat). It serves cheap classification/screening batches like Stage0/1, letting a
// lighter/faster model handle the volume while the main model stays on deep work such as D1 scoring,
// Stage2 attribution and stock consultation.）
func (c *Client) ChatClassifier(system, user string) (string, error) {
	model := c.model
	if c.classifierModel != "" {
		model = c.classifierModel // 配置了独立分类模型时优先使用（更快/更便宜）
	}
	req := ChatRequest{
		Model: model,
		Messages: []Message{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		},
	}
	return c.do(req)
}

// ChatD1 用主模型执行 D1 评分的非流式调用，显式指定 max_tokens 限制推理长度（§信号速度 S3）。
// 配置项 rules.llm.d1_max_tokens 由引擎注入；maxTokens<=0 时回退默认 2048。
// D1 输出为结构化 JSON（个股+分数+理由），限制 max_tokens 可在不损失评分质量的前提下显著
// 降低单股耗时（原走 nonStreamChat 硬编码 4096）。
// English: ChatD1 runs the D1-scoring chat non-streamingly with an explicit max_tokens cap (§speed S3),
// fed by the rules.llm.d1_max_tokens config. maxTokens<=0 falls back to the default 2048. Since D1 emits
// structured JSON, capping max_tokens cuts per-stock latency without hurting score quality (previously the
// non-streaming path hardcoded 4096).
func (c *Client) ChatD1(system, user string, maxTokens int) (string, error) {
	if len(c.apiKeys) == 0 {
		return "", ErrNoAPIKey // 未配置任何 key，直接报错（§FIX-9d 哨兵化，消息不变）
	}
	if maxTokens <= 0 {
		maxTokens = defaultD1MaxTokens // 未显式指定时用默认 D1 输出上限
	}
	req := ChatRequest{
		Model: c.model,
		Messages: []Message{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		},
	}
	return c.nonStreamChatMax(req, maxTokens) // 非流式 + 限 token，控延迟
}

// defaultD1MaxTokens D1 评分默认推理长度上限（§信号速度 S3，未配置 rules.llm.d1_max_tokens 时）。
const defaultD1MaxTokens = 2048

// messages 为完整消息序列，首条必须是 system（角色+注入数据），后接历史与当前提问。
// 只透传调用方组装好的消息，不再自动追加 system，避免出现多条/中途 system 导致模型上下文错乱。
// 与 Chat 一致默认走流式响应，解析失败自动回落到非流式。
// （ChatMessages calls the LLM with a multi-turn conversation (used by the stock-consultation page).
// messages is the full sequence, first entry must be system (role + injected data), followed by history
// and the current question. It only passes through caller-assembled messages—no automatic system is
// appended—to avoid multi/mid-list system roles corrupting the model context. Like Chat it streams by
// default and falls back to non-streaming on parse failure.）
func (c *Client) ChatMessages(messages []Message) (string, error) {
	return c.ChatMessagesCtx(context.Background(), messages)
}

// ChatMessagesCtx 带取消语义的多轮对话调用（§FIX-4(20260919)）：调用方 ctx（咨询请求 =
// r.Context()）取消时，整条链路（退避 sleep → 流式读 → 出呼 HTTP）随之中止，不再出现
// "用户早已断开、服务端还在为它出呼计费"的悬空请求。
// English: ctx-aware ChatMessages; cancellation propagates through retry backoff, stream reading
// and the outbound HTTP request.
func (c *Client) ChatMessagesCtx(ctx context.Context, messages []Message) (string, error) {
	if len(c.apiKeys) == 0 {
		return "", ErrNoAPIKey // 未配置任何 key，直接报错（§FIX-9d 哨兵化，消息不变）
	}
	// §FIX-7(20260919)：咨询专属日预算（总预算之外再封顶，超限 ErrBudgetExceeded→429）。
	if err := c.preFlightConsult(); err != nil {
		return "", err
	}
	return c.doCtx(ctx, ChatRequest{Model: c.model, Messages: messages})
}

// isTransientLLMError 判定是否值得重试的上游瞬时错误：HTTP 5xx（含 502/503/504，
// cavoti 聚合网关偶发）与网络类错误（连接重置/超时）。4xx（鉴权/参数/额度）不重试。
func isTransientLLMError(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	for _, code := range []string{"500", "502", "503", "504"} {
		if strings.Contains(s, "HTTP "+code) || strings.Contains(s, "返回 "+code) || strings.Contains(s, " "+code+":") {
			return true
		}
	}
	for _, kw := range []string{"connection reset", "EOF", "timeout", "context deadline", "broken pipe"} {
		if strings.Contains(strings.ToLower(s), kw) {
			return true
		}
	}
	return false
}

// stripThinkTags 剥离思考型模型（minimax-m3 等）混入 content 的 <think>…</think> 推理原文：
// 这些模型不把思维链放 reasoning_content 字段而是直接写进正文，不剥离会漏进咨询回复/
// 干扰 JSON 解析，且白耗 max_tokens。
func stripThinkTags(s string) string {
	if !strings.Contains(s, "<think>") {
		return s
	}
	if a, b := strings.Index(s, "<think>"), strings.LastIndex(s, "</think>"); a >= 0 && b > a {
		return strings.TrimSpace(s[:a] + s[b+len("</think>"):])
	}
	return s
}

// do 发起单次对话请求（无 ctx 变体，转发 doCtx(Background)）。
func (c *Client) do(req ChatRequest) (string, error) {
	return c.doCtx(context.Background(), req)
}

// do 发起单次对话请求：优先流式解析，特定失败场景回落到非流式一次性取回。
// §GAP5.1 入口处执行日预算熔断检查（超限当日拒绝，次日自动恢复）。
// §固化 2026-09-16：对上游 5xx/网络类失败做最多 2 次补射（1s/3s 退避）——cavoti 等聚合网关
// 在大上下文+推理模型下 502 偶发（用户实录 17:11 咨询 502），换任何模型网关都不应让
// 用户直接看到 502。JSON 解析类失败不在此层重试。
// §FIX-4(20260919)：退避 sleep 改为 ctx 感知——请求已被取消（用户断开咨询）时立刻放弃重试，
// 不再白占 1~3s 与上游配额。
// （do sends one chat request with up to 2 extra attempts on transient upstream 5xx/network errors.）
func (c *Client) doCtx(ctx context.Context, req ChatRequest) (string, error) {
	if err := c.preFlight(); err != nil {
		return "", err
	}
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		if attempt > 1 {
			if err := sleepCtx(ctx, time.Duration(1<<(attempt-1))*time.Second); err != nil {
				return "", err
			}
		}
		content, err := c.doOnceCtx(ctx, req)
		if err == nil {
			return content, nil
		}
		lastErr = err
		if !isTransientLLMError(err) {
			return "", err
		}
		log.Printf("LLM 上游瞬时失败(第%d次,至多重试2次): %v", attempt, err)
	}
	return "", lastErr
}

// sleepCtx 可取消退避：ctx 先结束则返回 ctx.Err()。
func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// doOnce 执行一次完整请求（流式优先+特定失败回落非流式），供 do 的重试循环调用（无 ctx 变体）。
func (c *Client) doOnce(req ChatRequest) (string, error) {
	return c.doOnceCtx(context.Background(), req)
}

// doOnceCtx 执行一次完整请求（流式优先+特定失败回落非流式），供 doCtx 的重试循环调用。
func (c *Client) doOnceCtx(ctx context.Context, req ChatRequest) (string, error) {
	if c.streaming {
		content, streamErr := c.streamChatCtx(ctx, req)
		if streamErr == nil {
			return stripThinkTags(content), nil
		}
		// §FIX-0921 流式卡死回落（2026-09-01 实录）：GLM-Z1 流式下上游长时间不吐增量分片
		// （思维链被上游缓冲、无心跳）→ 空闲超时误杀"模型疑似卡死"；同一请求非流式可正常
		// 完成（实测 200）。空闲超时与"无有效内容"两类失败回落非流式重试一次；其余（网络/
		// 5xx/已收到分片后中途死亡）仍直接返回交由上层重试，避免重复放大延迟。
		// §FIX-3：回落判定依赖 streamChatCtx 错误文案中的「空闲超时」子串，改文案勿破坏该契约。
		if ctx.Err() == nil && (strings.Contains(streamErr.Error(), "no response") || strings.Contains(streamErr.Error(), "空闲超时")) {
			if content, err := c.nonStreamChatCtx(ctx, req); err == nil {
				log.Printf("LLM 流式无有效内容(%v), 已回落到非流式成功", streamErr)
				return stripThinkTags(content), nil
			}
		}
		return "", streamErr
	}
	return c.nonStreamChatCtx(ctx, req)
}

// chatCompletionRequest 透传给上游的完整请求体（ChatRequest 上叠加流式/长度控制参数）。
// （chatCompletionRequest is the full request body sent upstream: ChatRequest plus streaming/max-tokens controls.）
type chatCompletionRequest struct {
	ChatRequest
	// 是否流式
	Stream bool `json:"stream"`
	// 最大生成 token
	MaxTokens int `json:"max_tokens,omitempty"`
}

// streamChat 以 SSE 流式读取完整对话响应（无 ctx 变体，转发 streamChatCtx(Background)）。
func (c *Client) streamChat(req ChatRequest) (string, error) {
	return c.streamChatCtx(context.Background(), req)
}

// streamChatCtx 以 SSE 流式读取完整对话响应，返回累加后的最终 content。
// 累加 delta.content；§PROD-LLM2（2026-09-18 生产实录「no response from LLM」）起 content 全空但
// reasoning_content 非空时以思维链正文兜底（部分推理模型/网关只填 reasoning 字段），并打日志留痕；
// 两者皆空时报错携带诊断证据（分片数/finish_reason/usage/原始行摘录），遇 [DONE] 结束。
// §S5 根修：扫描在独立 goroutine 进行，外层 select 持空闲 ticker——
// 此前空闲检查只在读到新行时执行，服务端真卡死时 Scan() 永久阻塞、idleTimeout 永不触发
// （仅剩 http.Client 总超时兜底）；现在无论是否阻塞，空闲阈值到点即关连接返回错误。
// §FIX-3(20260919) 语义修正：§S5 的重构遗留了"分片到达永不重置 ticker"的缺陷——idleTimeout
// 实际是整段硬超时，与注释/配置项本义（相邻分片间隔）相反，慢而正常的长推理流式被误杀。
// 现在读 goroutine 每收到一行向 progress 通道打一个非阻塞心跳，外层循环收到心跳即 Reset 空闲
// ticker；"整段不卡死"改由两个独立兜底负责：streamTotalTimeout 总时长硬上限 + ctx 取消。
// 错误文案保留「空闲超时」子串——doOnce 的流式→非流式回落判定依赖它（llm.go 回落分支）。
func (c *Client) streamChatCtx(ctx context.Context, req ChatRequest) (string, error) {
	body, err := c.postCtx(ctx, req, true, 0)
	if err != nil {
		return "", err
	}
	defer body.Close()

	// streamOut 流式响应通道结果：拼接内容 + usage 统计 + 错误。
	type streamOut struct {
		content string
		usage   *llmUsage
		err     error
	}
	out := make(chan streamOut, 1)
	// progress 分片心跳（§FIX-3）：容量 64 + 非阻塞发送，心跳丢失只影响重置精度，绝不阻塞读 goroutine。
	progress := make(chan struct{}, 64)

	go func() {
		sc := bufio.NewScanner(body)
		sc.Buffer(make([]byte, 1024*1024), 4*1024*1024) // 首分片可能携带完整 usage 元数据，行可能很大
		sc.Split(bufio.ScanLines)

		var sb strings.Builder
		var reasoning strings.Builder
		var lastUsage *llmUsage
		var finishReason string
		var chunkCount int
		var rawSample strings.Builder // §PROD-LLM2 摘录响应开头若干行（含非 data 行，覆盖"200 但返回非 SSE"）
		// 逐行解析 SSE 分片：非 data: 前缀跳过，[DONE] 结束，chunk 携带 usage 则记录。
		for sc.Scan() {
			// §FIX-3：每读到一行（含 SSE 心跳空行以外的任意行）即上报一次"流仍在滴"。
			select {
			case progress <- struct{}{}:
			default:
			}
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			if rawSample.Len() < 320 {
				rawSample.WriteString(line)
				rawSample.WriteString(" | ")
			}
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if data == "[DONE]" {
				break
			}
			var chunk chatCompletionChunk
			if err := json.Unmarshal([]byte(data), &chunk); err != nil {
				continue
			}
			chunkCount++
			if chunk.Usage != nil {
				lastUsage = chunk.Usage
			}
			if len(chunk.Choices) == 0 {
				continue
			}
			sb.WriteString(chunk.Choices[0].Delta.Content)
			reasoning.WriteString(chunk.Choices[0].Delta.ReasoningContent)
			if fr := chunk.Choices[0].FinishReason; fr != "" {
				finishReason = fr
			}
		}
		if serr := sc.Err(); serr != nil {
			out <- streamOut{err: fmt.Errorf("流式读取失败: %w", serr)}
			return
		}
		content := sb.String()
		if strings.TrimSpace(content) == "" {
			if r := strings.TrimSpace(reasoning.String()); r != "" {
				log.Printf("LLM 流式 content 全空，改用 reasoning_content 兜底(len=%d, finish_reason=%s)", len(r), finishReason)
				out <- streamOut{content: r, usage: lastUsage}
				return
			}
			// §P0 2026-09-20：0 分片 + 摘录看着像网页 → 这是"地址不是 API 端点"，不是模型出错。
			// 网关若不声明 Content-Type: text/html，postCtx 那道判断题就漏过去了，这里兜底：
			// 与其报"no response from LLM"，不如直接说清是地址填成了网页控制台/登录页。
			if looksLikeHTMLPage([]byte(rawSample.String())) {
				out <- streamOut{err: notAPIError(c.apiURL, "", truncateRunes(strings.TrimSpace(rawSample.String()), 160))}
				return
			}
			out <- streamOut{err: fmt.Errorf("no response from LLM (流式: data分片=%d, finish_reason=%q, reasoning字数=%d, usage=%s, 响应摘录=%.400s)",
				chunkCount, finishReason, len([]rune(reasoning.String())), usageText(lastUsage), rawSample.String())}
			return
		}
		out <- streamOut{content: content, usage: lastUsage}
	}()

	idle := time.NewTicker(c.idleTimeout)
	defer idle.Stop()
	// total §FIX-3 整段硬上限：空闲会 reset、总时长不 reset，兜住"永远在滴"型慢速卡流。
	total := time.NewTimer(c.streamTotalTimeout)
	defer total.Stop()
	var res streamOut
	// 外层循环四条退路：读完(out) / 空闲(idle，收到分片即重置) / 总限(total) / 取消(ctx)。
	// 后三条均先 body.Close() 解除 goroutine 的 Scan 阻塞——结果发入带缓冲 channel 后自然退出，
	// 不留 goroutine 悬挂。
	// English: any of the last three cases closes the body to unblock Scan; the buffered channels
	// guarantee the reader goroutine exits even after we've returned.
waitLoop:
	for {
		select {
		case res = <-out:
			break waitLoop
		case <-progress:
			idle.Reset(c.idleTimeout)
		case <-idle.C:
			body.Close()
			return "", fmt.Errorf("流式响应空闲超时(%s): 模型疑似卡死", c.idleTimeout)
		case <-total.C:
			body.Close()
			return "", fmt.Errorf("流式响应总时长超限(%s): 分片持续但未在限内读完，已掐断", c.streamTotalTimeout)
		case <-ctx.Done():
			body.Close()
			return "", ctx.Err()
		}
	}
	if res.err != nil {
		return "", res.err
	}
	// §GAP5.1 用量入账：优先 usage 元数据，缺失时按内容长度粗估（≈3 字符/token）
	if res.usage != nil && (res.usage.PromptTokens > 0 || res.usage.CompletionTokens > 0) {
		c.recordUsage(res.usage.PromptTokens, res.usage.CompletionTokens)
	} else {
		c.recordUsage(estimateTokens(reqMessagesText(req)), estimateTokens(res.content))
	}
	return res.content, nil
}

// reqMessagesText 拼接请求消息文本（token 粗估用）。
func reqMessagesText(req ChatRequest) string {
	var sb strings.Builder
	for _, m := range req.Messages {
		sb.WriteString(m.Content)
	}
	return sb.String()
}

// jitterBackoff §S6 给退避时长加 ±20% 抖动：多实例/多批同时失败时避免同步重试风暴。
func jitterBackoff(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	j := base / 5
	if j > 0 {
		base += time.Duration(rand.Int63n(int64(2*j))) - j
	}
	return base
}

// estimateTokens 按长度粗估 token 数（英文 ≈4 字符/token；中文按 1.5 字符/token 折中）。
func estimateTokens(s string) int64 {
	n := len([]rune(s))
	if n == 0 {
		return 0
	}
	return int64(n / 3)
}

// chatCompletionChunk 流式响应单分片（只取需要的字段）。
// （chatCompletionChunk is a single streaming response chunk, keeping only the needed fields.）
type chatCompletionChunk struct {
	// 候选回复
	Choices []struct {
		// 流式增量内容
		Delta struct {
			// 消息内容
			Content string `json:"content"`
			// §PROD-LLM2 思维链增量（content 全空时作为正文兜底，见 streamChat）
			// English: §PROD-LLM2 — chain-of-thought delta, used as fallback text when content is empty.
			ReasoningContent string `json:"reasoning_content"`
		} `json:"delta"`
		// §PROD-LLM2 末分片结束原因，空响应诊断证据
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	// §GAP5.1 末分片常携带用量元数据
	Usage *llmUsage `json:"usage"`
}

// usageText §PROD-LLM2 空响应诊断证据的 usage 摘要（nil 显示 none）。
// English: §PROD-LLM2 — usage summary for the empty-response diagnostic error.
func usageText(u *llmUsage) string {
	if u == nil {
		return "none"
	}
	return fmt.Sprintf("prompt=%d/completion=%d/total=%d", u.PromptTokens, u.CompletionTokens, u.TotalTokens)
}

// nonStreamChat 非流式一次性取回完整响应（回落/关闭流式时使用，无 ctx 变体）。
// （nonStreamChat fetches the full response in one non-streaming call (used on fallback/streaming off).）
func (c *Client) nonStreamChat(req ChatRequest) (string, error) {
	return c.nonStreamChatCtx(context.Background(), req)
}

// nonStreamChatCtx 带 ctx 的非流式一次性取回，max_tokens 用默认值。
func (c *Client) nonStreamChatCtx(ctx context.Context, req ChatRequest) (string, error) {
	return c.nonStreamChatMaxCtx(ctx, req, defaultNonStreamMaxTokens)
}

// defaultNonStreamMaxTokens 非流式调用的默认 max_tokens（防超长输出触发上游 504/截断）。
const defaultNonStreamMaxTokens = 4096

// nonStreamChatMax 非流式一次性取回完整响应，显式指定 max_tokens（§信号速度 S3：
// D1 评分输出为结构化 JSON，无需超长思维链，限制推理长度可显著降低单股评分耗时）。
// nonStreamChatMax fetches the full response in one non-streaming call with an explicit max_tokens cap
// (§speed S3: D1 scoring emits structured JSON needing no long chain-of-thought, so capping length cuts
// per-stock latency).
func (c *Client) nonStreamChatMax(req ChatRequest, maxTokens int) (string, error) {
	return c.nonStreamChatMaxCtx(context.Background(), req, maxTokens)
}

// nonStreamChatMaxCtx 非流式调用的最终实现：带 ctx 与显式 max_tokens，其余三个变体均汇聚于此。
func (c *Client) nonStreamChatMaxCtx(ctx context.Context, req ChatRequest, maxTokens int) (string, error) {
	body, err := c.postCtx(ctx, req, false, maxTokens)
	if err != nil {
		return "", err
	}
	defer body.Close()

	respBody, err := io.ReadAll(body)
	if err != nil {
		return "", err
	}
	var chatResp ChatResponse
	if err := json.Unmarshal(respBody, &chatResp); err != nil {
		// §P0 2026-09-20：解析失败且响应体是网页 → 地址不是 API 端点（而非"响应格式怪"）。
		if looksLikeHTMLPage(respBody) {
			return "", notAPIError(c.apiURL, "", truncateRunes(strings.Join(strings.Fields(string(respBody)), " "), 160))
		}
		return "", fmt.Errorf("非流式响应解析失败: %v（响应摘录: %.400s）", err, strings.TrimSpace(string(respBody)))
	}
	// §PROD-LLM2（2026-09-18 生产实录）：旧实现在此抛裸 "no response from LLM"，零诊断信息。
	// 现在错误携带 finish_reason/usage/原始响应摘录；choices 存在但 content 为空时先看
	// message.reasoning_content（部分推理网关正文只落在该字段），仍空才报错。
	// English: §PROD-LLM2 — the old code threw a bare "no response from LLM"; errors now carry
	// finish_reason/usage/raw excerpt, and empty content falls back to message.reasoning_content.
	if len(chatResp.Choices) == 0 {
		return "", fmt.Errorf("no response from LLM (非流式: choices=0, usage=%s, 响应摘录: %.400s)",
			usageText(&chatResp.Usage), strings.TrimSpace(string(respBody)))
	}
	msg := chatResp.Choices[0].Message
	content := strings.TrimSpace(msg.Content)
	if content == "" {
		if r := strings.TrimSpace(msg.ReasoningContent); r != "" {
			log.Printf("LLM 非流式 content 全空，改用 reasoning_content 兜底(len=%d, finish_reason=%s)", len(r), chatResp.Choices[0].FinishReason)
			content = r
		} else {
			return "", fmt.Errorf("no response from LLM (非流式: choices=%d, finish_reason=%q, content为空, usage=%s, 响应摘录: %.400s)",
				len(chatResp.Choices), chatResp.Choices[0].FinishReason, usageText(&chatResp.Usage), strings.TrimSpace(string(respBody)))
		}
	}
	// §GAP5.1 用量入账（非流式响应自带 usage；缺失按内容粗估）
	if chatResp.Usage.PromptTokens > 0 || chatResp.Usage.CompletionTokens > 0 {
		c.recordUsage(chatResp.Usage.PromptTokens, chatResp.Usage.CompletionTokens)
	} else {
		c.recordUsage(estimateTokens(reqMessagesText(req)), estimateTokens(content))
	}
	// D1/Stage0 走本非流式通道：同样剥思考型模型的 <think> 正文（§生产 20260916）
	return stripThinkTags(content), nil
}

// post 构造并发送 chat/completions 请求（无 ctx 变体，转发 postCtx(Background)）。
func (c *Client) post(req ChatRequest, stream bool, maxTokens int) (io.ReadCloser, error) {
	return c.postCtx(context.Background(), req, stream, maxTokens)
}

// postCtx 构造并发送 chat/completions 请求，返回可读响应体。非 2xx 状态码读响应体构造错误。
// stream=true 时请求带 stream 参数且不设 max_tokens（避免截断思维链/长输出，靠空闲看门狗防卡死）；
// 非流式时设 max_tokens 兜底，防超长输出触发上游 504/截断。
// §FIX-4(20260919) 两处根修：
//  1. 连接泄漏：旧实现在非 2xx 分支 io.ReadAll(resp.Body) 后直接 return，从不 Close——错误响应
//     每一发就漏一条 HTTP 连接（HTTP1.1 强制不复用放大此问题），盘中高频失败会耗尽本地端口。
//     现在读取截断到 4KB（错误体只需给人看的摘录）并显式 Close。
//  2. ctx 断链：旧实现用裸 http.NewRequest，请求无法随调用方（如咨询请求被客户端断开）取消。
//     现在 NewRequestWithContext，ctx 取消即中止出呼、释放连接。
//
// （English: postCtx binds the outbound request to ctx and closes/limits the error-response body —
// the old non-2xx branch leaked the connection on every failed call and ignored cancellation.）
func (c *Client) postCtx(ctx context.Context, req ChatRequest, stream bool, maxTokens int) (io.ReadCloser, error) {
	payload := chatCompletionRequest{
		ChatRequest: req,
		Stream:      stream,
		MaxTokens:   maxTokens,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	httpReq, err := http.NewRequestWithContext(ctx, "POST", c.apiURL, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	key := c.pickKey() // §S6 健康感知选 key
	httpReq.Header.Set("Authorization", "Bearer "+key)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// §FIX-4 错误分支必须 Close：先掐成 4KB 摘录再关，供逐把 key 探测/日志使用。
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		resp.Body.Close()
		// §S6 健康度记忆：按状态给该 key 记冷却（429 优先读 Retry-After）
		c.markKeyStatus(key, resp.StatusCode, parseRetryAfter(resp.Header.Get("Retry-After")))
		return nil, &UpstreamError{Status: resp.StatusCode, Detail: strings.TrimSpace(string(msg))}
	}
	// §P0 2026-09-20：2xx 也可能是"一页网页"。地址填成供应商网页控制台域名时，
	// 控制台会 307 跳到登录页，而 http.Client 默认跟随重定向 → 这里拿到 HTML + 200，
	// 下游 SSE 解析出 0 个 data 分片，最终报"no response from LLM"（用户看不出是地址错）。
	// 在唯一出呼出口就识别掉，错误文案直接指向"地址填成了网页控制台"。
	// 这里只看响应头（Content-Type）——读 body 会与流式解析抢数据，不安全的窥探不做；
	// 响应体形态的兜底判定放在流式/非流式的出口（那时 body 已经在手上）。
	if isHTMLContentType(resp) {
		excerpt := peekBodyExcerpt(resp.Body)
		resp.Body.Close()
		return nil, notAPIError(c.apiURL, redactURL(respURL(resp)), truncateRunes(excerpt, 160))
	}
	return resp.Body, nil
}

// respURL 客户端跟随重定向后真正落到的地址（去 query/fragment）；拿不到返回空串。
func respURL(resp *http.Response) string {
	if resp == nil || resp.Request == nil || resp.Request.URL == nil {
		return ""
	}
	return resp.Request.URL.String()
}

// truncateRunes 按字符（非字节）截断，避免把多字节字符切成乱码。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
