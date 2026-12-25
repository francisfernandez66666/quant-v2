// server_handlers_config.go：自 server.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"quant-trading-v2/internal/cntime"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/llm"
	"quant-trading-v2/internal/newsagent"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/signalarchive"
)

// handleConceptStatus §C1-V2 处理 GET /api/config/concept/status：概念库覆盖率与逐概念同步状态。
// 读不到账本/查询失败如实回错误，不返回“覆盖率 0 但看起来正常”的假读数。
// English: §C1-V2 concept-library status — coverage and per-concept sync state; missing ledger or
// query errors are surfaced honestly.
func (s *Server) handleConceptStatus(w http.ResponseWriter, r *http.Request) {
	db := s.realDB()
	if db == nil {
		writeError(w, 503, "实盘账本不可用，概念库状态不可读")
		return
	}
	synced, total, coverage, last, err := db.ConceptCoverage()
	if err != nil {
		writeError(w, 500, "概念库覆盖率查询失败: "+err.Error())
		return
	}
	states, err := db.ListConceptSyncState()
	if err != nil {
		writeError(w, 500, "概念库状态查询失败: "+err.Error())
		return
	}
	failed := []string{}
	for _, st := range states {
		if st.Status != "ok" {
			failed = append(failed, st.ConceptCode)
		}
	}
	writeJSON(w, 200, map[string]interface{}{
		"synced_concepts": synced,
		"total_concepts":  total,
		"coverage_pct":    coverage,
		"last_success":    last,
		"failed_concepts": failed,
		"concepts":        states,
	})
}

// handleGetRegimeConfig 处理 GET /api/config/regime：市场状态机 + 账号级仓位配置。
// `account_id` 缺省=当前账号；admin 可查任意账号，普通账号只能查自己。
// enhance/macro_gate 仍是系统级全局值，所有账号只读。
// English: returns the signal-layer switches for the target account — sizing is account-scoped,
// enhance/macro_gate remain global read-only values.
func (s *Server) handleGetRegimeConfig(w http.ResponseWriter, r *http.Request) {
	target, ok := s.regimeTargetAccount(w, r)
	if !ok {
		return
	}
	_, dedicated := s.cfg.GetSizingConfigFor(target)
	writeJSON(w, 200, s.regimeConfigPayload(target, dedicated))
}

// handleSetRegimeConfig 处理 POST /api/config/regime：稀疏 merge（body 可只带 enhance/sizing/
// macro_gate，未出现的键一律保留）。sizing 写目标账号专用键；enhance/macro_gate 只允许 admin
// 写全局。写前经统一配置快照入口留痕，actor 与 target 分开记录。
// English: sparse-merge writer — sizing goes to the target account's dedicated key; the global
// enhance/macro_gate sections are admin-only. Snapshot + audit keep actor and target distinct.
func (s *Server) handleSetRegimeConfig(w http.ResponseWriter, r *http.Request) {
	u := userFromContext(r)
	if u == nil {
		writeError(w, 401, "unauthorized")
		return
	}
	target, ok := s.regimeTargetAccount(w, r)
	if !ok {
		return
	}
	var body struct {
		Enhance   map[string]json.RawMessage `json:"enhance"`
		Sizing    map[string]json.RawMessage `json:"sizing"`
		MacroGate map[string]json.RawMessage `json:"macro_gate"`
		Concept   map[string]json.RawMessage `json:"concept"`
	}
	if _, ok := decodeStrictB(w, r, &body); !ok {
		return
	}
	// 系统级段只有 admin 可写：普通账号即使把这两段塞进 body 也明确 403，不静默忽略后回 200。
	if !u.IsAdmin() && (len(body.Enhance) > 0 || len(body.MacroGate) > 0 || len(body.Concept) > 0) {
		writeError(w, 403, "无权限：enhance/macro_gate/concept 为系统级配置，仅管理员可修改")
		return
	}
	trace := s.snapshotConfigWrite(u.ID, target, "regime")
	// §A0：sizing 落账号专用键，单独取一份写前快照（全局那份覆盖不到账号账）。
	var sizingTrace *configWriteTrace
	if len(body.Sizing) > 0 {
		t := s.snapshotConfigWrite(u.ID, target, "regime_sizing")
		sizingTrace = &t
	}
	if len(body.Sizing) > 0 {
		if _, err := s.cfg.MergeSizingConfigFor(target, body.Sizing); err != nil {
			// 持久化/复读失败是 500；补丁本身非法（类型不符等）是 400。
			if strings.Contains(err.Error(), "持久化") || strings.Contains(err.Error(), "复读") || strings.Contains(err.Error(), "存储不可用") {
				writeError(w, 500, err.Error())
			} else {
				writeError(w, 400, err.Error())
			}
			return
		}
		if sizingTrace != nil {
			sizingTrace.audit(s)
		}
		// §DYN-SIZE-v3：sizing 变更即时同步到共享模拟盘引擎（否则要等下一次 paper 配置保存）。
		s.syncPaperSizing(target)
	}
	if len(body.Enhance) > 0 {
		if _, err := s.cfg.MergeEnhanceConfig(body.Enhance); err != nil {
			writeError(w, 400, err.Error())
			return
		}
	}
	// 风险档门槛/硬拦属于 rules.strategy.macro_gate：借战法配置的稀疏 merge 写入（不带版本基线，
	// 写端已在快照留痕；页面上的乐观锁只覆盖战法参数页那条通道）。
	if len(body.MacroGate) > 0 {
		raw, err := json.Marshal(body.MacroGate)
		if err != nil {
			writeError(w, 400, err.Error())
			return
		}
		if _, err := s.cfg.MergeStrategyConfig(map[string]json.RawMessage{"macro_gate": raw}, ""); err != nil {
			writeError(w, 400, err.Error())
			return
		}
	}
	if len(body.Concept) > 0 {
		if _, err := s.cfg.MergeConceptConfig(body.Concept); err != nil {
			writeError(w, 400, err.Error())
			return
		}
	}
	sizingLedger := "none"
	if sizingTrace != nil {
		sizingLedger = sizingTrace.ledger
	}
	opslog.Audit("config_regime_merge", u.ID, target,
		fmt.Sprintf("actor=%s target=%s enhance_keys=%d sizing_keys=%d macro_gate_keys=%d concept_keys=%d sizing_ledger=%s %s",
			u.ID, target, len(body.Enhance), len(body.Sizing), len(body.MacroGate), len(body.Concept), sizingLedger, trace.detail()))
	trace.audit(s)
	_, dedicated := s.cfg.GetSizingConfigFor(target)
	out := s.regimeConfigPayload(target, dedicated)
	out["status"] = "ok"
	writeJSON(w, 200, out)
}

// ── D1 规则配置 ──

// handleGetD1Config 处理 GET /api/config/d1：返回全局 D1 规则配置（战法一致）。
// §0929CFG-D1：额外回报 effective_source（global|account）——引擎打分读的是
// GetD1ConfigFor(账号)，账号级覆盖存在时它会盖过这里显示的全局值。没有这个字段，
// 运维就无法区分"页面上的值就是运行时吃的值"，只能去翻 auth.json（分类器还会拦）。
// 结构体原有字段一个不动，只在顶层加这一个键，老调用方按未知键忽略即可。
// English: also reports which ledger the runtime actually resolves D1 from (global vs the
// operator account's override), so the write channel's wiring is self-provable.
func (s *Server) handleGetD1Config(w http.ResponseWriter, r *http.Request) {
	view := map[string]interface{}{}
	if b, err := json.Marshal(s.cfg.GetD1Config()); err == nil {
		_ = json.Unmarshal(b, &view)
	}
	view["effective_source"] = s.cfg.GetD1EffectiveSource(requestUserID(r))
	writeJSON(w, 200, view)
}

// handleSetD1Config 处理 POST /api/config/d1：稀疏 merge 保存全局 D1 规则配置。
//
// §0929CFG-D1（09-29 全量审计批 P1-1，owner 令照推荐项执行）对外语义变更：
// 旧实现把 body 解成强类型 config.D1Config 后整体指针替换，而解码器没开
// DisallowUnknownFields ⇒ 一份只含未知键的补丁（拼错的键名、发错前缀的脚本）会把已配置的
// 规则与权重全部折叠成零值落盘，且既无写前快照也无审计。本轮在正规 UAT 栈实测复现过：
// 先写一份真配置，再发 {"totally_unknown_key":1} → HTTP 200 ok，读回 {"rules": null}
// （证据日志 /tmp/probe3_0929.log）。这与 §N-4（2026-09-22 傍晚 §CFGSMASH）战法阈值被整份
// 抹平是同一次事故的两个现场，当时只修了战法那一条通道。
//
// 现在的口径（与战法参数通道同族）：
//   - **没传=保留旧值**的稀疏 merge；未知键不参与合并、只如实回报 ignored_keys（不再静默吞）；
//   - 显式传某个键一定更新该键（要关加成请明写 boost_weight:0）；
//   - 写前先经 s.snapshotConfigWrite（内部即 config.SnapshotBeforeWrite 单入口）落快照——
//     落哪本账由运行时读侧决定（见 effective 字段）；
//   - 写后走 trace.audit（内部即 config.AuditConfigWrite 单入口）记字段级 diff 审计（真实操作者进参）；
//   - 持久化失败如实回 500（同 §0926E2E-W1B，绝不再"降级报成功"）。
//
// §0929CFG-D1 写读同源收口（本轮读码新发现的同族缝）：引擎打分读的是
// GetD1ConfigFor(账号)，其优先级是**账号级 D1 覆盖 → 全局**；而这条通道旧写法无条件写全局。
// 一旦该账号存在任何一次账号级 D1 覆盖（由 /api/admin/users/{id}/config/d1 代配通道创建），
// 设置页的保存就变成"界面照常、引擎照旧吃旧副本"的静默空写。现在写侧跟着读侧的落点走，
// 并在响应里回报 effective_source（global|account）——这条通道自此可被自证接线。
// English: §0929CFG-D1 — sparse merge (absent keys keep stored values, unknown keys are reported
// instead of zeroing everything), a pre-write snapshot into whichever ledger the runtime reads from,
// a field-level audit diff, and honest 500s on persistence failure.
func (s *Server) handleSetD1Config(w http.ResponseWriter, r *http.Request) {
	// 先解成「顶层键→原始 JSON」而不是 typed struct：typed 解码会把缺失键折叠成零值，
	// 正是本缺陷的成因；RawMessage 保留了"键到底出现过没有"这一稀疏 merge 的唯一判据。
	var body map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	uid := userIDFor(r)
	// 写前快照：目标账本由读侧优先级决定；快照失败不阻断保存，但必须留证据（见函数注释）。
	trace := s.snapshotConfigWrite(uid, uid, "d1")
	merged, ignored, mergeTarget, err := s.cfg.MergeD1ConfigScoped(uid, body)
	if err != nil {
		// 未落盘：把失败如实透出，前端与脚本都能立刻知道"这次没改成功"。
		writeError(w, 400, err.Error())
		return
	}
	if mergeTarget != targetSnapshotTarget(trace.ledger) {
		// 快照落点与写入落点必须同一次判定得出；不一致说明读侧优先级在两步之间变了（并发代配）。
		// 不阻断（写已成功），但要留一条 P1 让这条罕见路径不会靠"看起来没事"藏起来。
		log.Printf("[P1][config] D1 快照落点 %s 与写入落点 %s 不一致（账号=%s）", trace.ledger, mergeTarget, uid)
	}
	keys := make([]string, 0, len(body))
	for k := range body {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	// 操作留痕：写了哪些键、哪些键因未知被忽略、落到哪本账、快照名。
	opslog.Audit("config_d1_merge", uid, "d1("+mergeTarget+")",
		fmt.Sprintf("keys=%v ignored=%v snapshot=%s", keys, ignored, trace.name))
	trace.audit(s)
	writeJSON(w, 200, map[string]interface{}{
		"status":           "ok",
		"ignored_keys":     ignored,
		"effective_source": mergeTarget,
		// 合并后的真实生效条数：让调用方一次请求就能自证"规则还在、不是空的那份"
		// （旧形态下唯一能发现被抹平的办法是等下一次开盘按空规则跑）。
		"rules_count": len(merged.Rules),
	})
}

// ── LLM 配置 ──

// setLLMConfigReq LLM 配置请求体：APIKey 可选（不修改时留空），APIURL 与 Model 必填。
type setLLMConfigReq struct {
	APIKey     string   `json:"api_key,omitempty"`  // 单个 API 密钥（可空）
	APIKeys    []string `json:"api_keys,omitempty"` // 多 API 密钥（逗号分隔或数组，轮询分发；为空时回退 APIKey）
	APIURL     string   `json:"api_url"`            // LLM 接口地址
	Model      string   `json:"model"`              // 模型名
	TimeoutSec int      `json:"timeout_sec"`        // 单次请求超时（秒），缺省 0
	Stream     *bool    `json:"stream,omitempty"`   // 流式开关，缺省维持现状/默认开启
	// BatchConcurrency 新闻归因 LLM 批量并发批次，<=0 时维持现状/默认 4。
	// （BatchConcurrency is the news-attribution LLM batch concurrency; <=0 keeps current/default 4.）
	BatchConcurrency int `json:"batch_concurrency,omitempty"`
	// D1MaxTokens D1 评分 LLM 单次调用推理长度上限（§信号速度 S3），<=0 维持现状/默认 2048。
	// （D1MaxTokens is the D1-scoring max_tokens cap (§speed S3); <=0 keeps current/default 2048.）
	D1MaxTokens int `json:"d1_max_tokens,omitempty"`
	// ClassifierModel 可选分类专用模型（Stage0/1 等快速分类/初筛），留空用主模型。
	// （ClassifierModel is an optional dedicated model for cheap classification/screening; empty = main model.）
	ClassifierModel string `json:"classifier_model,omitempty"`
	// Force 强制应用：跳过「探测未通过则拒绝」的保护，无条件切换并落库。
	//
	// 为什么需要这个开关：探测可能因为**与配置无关**的原因失败（供应商正在抖动、本机代理不通、
	// 网关不认我们探测请求体里的某个字段）。这类情况不该永久堵死用户——盘中他必须能改。
	// 默认 false（拒绝并给出确凿原因），只有用户显式勾选才走强制路径，且强制路径会：
	// ① 在响应里如实回告"未经验证"；② 保留回滚点，随时可一键退回上一个可用配置。
	// English: force-apply, bypassing the "probe must pass" guard. Only an explicit opt-in, and it
	// still reports "unverified" and keeps the rollback point intact.
	Force bool `json:"force,omitempty"`
}

// handleGetLLMConfig 处理 GET /api/config/llm：返回当前账号的 API 地址、运行时生效模型与流式开关。
func (s *Server) handleGetLLMConfig(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.GetLLMConfigFor(requestUserID(r))
	// 多 key 从 auth config 读取（逗号分隔）
	var apiKeys []string
	uid := requestUserID(r)
	if v, ok := s.auth.GetConfig(uid, "llm_api_keys"); ok && v != "" {
		for _, k := range splitLLMKeys(v) {
			apiKeys = append(apiKeys, maskSecret(k)) // §GAP2-W2 脱敏回显
		}
	}
	if len(apiKeys) == 0 {
		// 兼容旧单 key 配置
		if v, ok := s.auth.GetConfig(uid, "llm_api_key"); ok && v != "" {
			apiKeys = []string{maskSecret(v)}
		}
	}
	writeJSON(w, 200, map[string]interface{}{
		"api_url":           cfg.APIURL,
		"api_keys":          apiKeys,
		"model":             s.runtimeModel(),
		"stream":            cfg.StreamingEnabled(),
		"timeout_sec":       cfg.TimeoutSec,
		"batch_concurrency": cfg.BatchConcurrency,
		"max_retry_times":   cfg.MaxRetryTimes,
		"classifier_model":  cfg.ClassifierModel,
		"d1_max_tokens":     cfg.D1MaxTokens,
		// runtime 回报**运行时实际生效**的那一份（进程内存里的客户端用的就是它）。
		// 为什么必须单独回报：库里的配置与内存里的客户端可能不一致（历史事故形态），
		// 而"页面上看到的值"此前无法区分是"已保存"还是"代码默认值"（内置默认供应商恰好
		// 也是 SiliconFlow），用户只能靠猜。这里给出确切事实 + 有无回滚点。
		"runtime": s.runtimeLLMView(),
	})
}

// runtimeLLMView 运行时 LLM 状态视图（供 GET /api/config/llm 回报）。
//
// 只暴露"是什么状态"，绝不带密钥本身：key 数、生效地址/模型、是否经验证、有无回滚点。
func (s *Server) runtimeLLMView() map[string]interface{} {
	s.llmMu.Lock()
	applied := s.llmLastApplied
	good := s.llmLastGood
	s.llmMu.Unlock()

	// 组装视图：运行时快照缺省时 available=false（前端据此提示"尚未热生效过"），
	// 有 lastGood 才允许回滚按钮亮起——两个字段都来自锁内拷贝，组装放锁外避免长持锁。
	view := map[string]interface{}{
		"available":    applied != nil,
		"url":          s.runtimeURLOf(),
		"model":        s.runtimeModel(),
		"can_rollback": good != nil,
	}
	if applied != nil {
		view["keys"] = len(applied.Keys)
		view["verified"] = applied.Verified
		view["applied_at"] = applied.At.Format(time.RFC3339)
	}
	if good != nil {
		view["last_good_at"] = good.At.Format(time.RFC3339)
		view["last_good_url"] = good.APIURL
		view["last_good_keys"] = len(good.Keys)
	}
	return view
}

// runtimeURLOf 返回运行时实际使用的 API 地址（无记录时为空串）。
func (s *Server) runtimeURLOf() string {
	s.llmMu.Lock()
	defer s.llmMu.Unlock()
	return s.runtimeURL
}

// llmURLResolver §P2-K（2026-10-07 修复批 波 4）：外呼地址解析的**注入点**，默认就是真实 DNS。
//
// 为什么留这个点（和它顺手补上的东西）：
//  1. validatePublicURL 以前直接 `net.LookupIP`，于是"矩阵里的一条正例"实际钉的是**这台机器能不能解析
//     example.com / api.siliconflow.cn**。10-05 全量审计实录：断网时 `lookup api.siliconflow.cn: no such
//     host` 判红，一分钟后单跑 PASS 17.99s——判红来自环境而不是来自被测代码，这种红会把真缺陷埋掉
//     （本仓的"离线自证"纪律针对的正是它）。
//  2. 更要紧的是：这个点让 SSRF 判据**第一次可测**。以前"拒绝内网/保留地址""解析失败即拒"两条分支
//     在测试里根本走不到（要走到就得真解析出一个内网地址），于是安全阀只有形状、没有行为证据。
//     现在用例注入 127.0.0.1 / 169.254.169.254 / 解析错误三种结果，断的是拒绝文案的**归属**：
//     有人把代码改回直调 net.LookupIP，注入立刻失效、归属随之改变，用例当场判红（判据不会自我安慰）。
//
// 生产路径不做任何替换（与 llmProber 同一姿势：注入点只在测试里被赋值）。
// 并发口径：包内用例不用 t.Parallel、同包内顺序执行，因此这里不加锁——与 llmProber 一致。
// English: seam for host resolution used by validatePublicURL; production keeps net.LookupIP.
// Tests inject deterministic answers so the matrix never depends on this machine's DNS, and the
// SSRF branches (private/link-local/unresolvable) become reachable and attributable.
var llmURLResolver = net.LookupIP

// handleSetLLMConfig 处理 POST /api/config/llm：保存当前账号的 LLM 配置并热重建客户端。
// 依次执行：APIURL+Model 写入当前账号配置（URL 留空=保持原值）→ 密钥槽位一次性解析为真钥
// （脱敏哨兵映射回库中原值）→ 落 auth 配置 → 用**同一份真钥**触发 llmRecreate 重建客户端
// → 记录运行时实际生效的 model（空值兜底为默认模型）。
//
// §P0 2026-09-18：落库与热重建必须共用同一份解析结果——历史上热重建直接吃 req.APIKeys，
// 把 GET 回显的脱敏掩码当成了真钥（详见下方密钥解析处注释）。
// English: persists the account's LLM config and hot-rebuilds the client from the SAME resolved
// key list that was persisted (masked sentinels map back to the stored real keys).
// handleSetLLMConfig 处理 POST /api/config/llm：保存当前账号的 LLM 配置并热生效。
//
// 实现已收口到 llm_apply.go 的 runSetLLMConfig —— 设置页 / 管理端 / 咨询页三个入口共用同一份，
// 完整语义（探测 → 切换 → 落库，"拒绝必须有确凿证据"，回滚点维护）见该文件头部说明。
// 口径分叉正是历次"改了不生效"的根源：同一件事两处各写一遍，迟早有一处漏。
//
// 这里只留两条历史事故的索引（细节见 llm_apply.go 的对应注释）：
//   - 脱敏哨兵必须解析回库中真钥，且**落库与热切换共用同一份解析结果**：否则线上客户端的密钥
//     会变成字面量掩码 → 全线 401，而库里那把好钥还在、页面回读还是老样子（"改了没生效"）。
//   - api_url / model 留空 = 保持原值：咨询页只提交 Key 时，空串曾把已配好的供应商静默清空。
//
// English: the implementation now lives in llm_apply.go and is shared by every write path.
func (s *Server) handleSetLLMConfig(w http.ResponseWriter, r *http.Request) {
	uid := requestUserID(r)
	var req setLLMConfigReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	res, status, msg := s.runSetLLMConfig(uid, req)
	if msg != "" {
		writeError(w, status, msg)
		return
	}
	writeLLMApplyResult(w, status, res, res.Reason)
}

// resolveSubmittedLLMKeys 把设置页提交的密钥槽位解析为**可实际使用**的真钥列表，
// 返回 (真钥列表, 提交中被识别为脱敏哨兵的槽位数)。
//
// 槽位对齐规则（与 GET 的回显顺序一一对应）：第 i 个哨兵 → 库中原值的第 i 把；
// 哨兵但库中无对应槽位（异常提交）→ 跳过，绝不把掩码当真钥；明文槽位原样保留。
// 库中原值优先多 key（llm_api_keys），为空时回退旧版单 key（llm_api_key）——
// 旧账号只存了单 key，哨兵此前会因对不上而静默丢弃。
//
// English: maps each submitted masked sentinel back to the stored real key at the same index
// (multi-key store first, legacy single-key as fallback), passes plaintext through, and drops
// sentinels that have no stored original — a mask must never survive as a key.
func (s *Server) resolveSubmittedLLMKeys(uid string, submitted []string) ([]string, int) {
	if len(submitted) == 0 {
		return nil, 0
	}
	old := []string{}
	if v, ok := s.auth.GetConfig(uid, "llm_api_keys"); ok && v != "" {
		old = splitLLMKeys(v)
	}
	if len(old) == 0 {
		if v, ok := s.auth.GetConfig(uid, "llm_api_key"); ok && v != "" {
			old = []string{v}
		}
	}
	out := make([]string, 0, len(submitted))
	masked := 0
	for i, k := range submitted {
		switch {
		case !isMaskedSecret(k):
			out = append(out, k)
		case i < len(old):
			out = append(out, old[i]) // 哨兵 → 库中原值
			masked++
		default:
			masked++ // 哨兵且无对应原值：跳过（不得把掩码存成/当成真钥）
		}
	}
	return out, masked
}

// handleLLMDebug 处理 GET /api/llm-debug：返回引擎的 LLM 流水线调试信息。
// 未接入引擎或无数据时分别返回 no_engine / no_data 状态。
// §FIX-0921c：内存 debugInfo 为空（重启窗口/懒建）时回落操作员账号当日落盘的最新一轮，
// 保证前端单轮兜底源（LLMDebug/LogModal 的回落链路）始终有 L1/L2 数据可取。
func (s *Server) handleLLMDebug(w http.ResponseWriter, r *http.Request) {
	c := s.ctrlFor(requestUserID(r))
	if c == nil {
		writeJSON(w, 200, map[string]string{"status": "no_engine"})
		return
	}
	di := c.GetDebugInfo()
	if di == nil {
		if disk := s.operatorStageRecordsFromDisk(); len(disk) > 0 {
			di = &disk[len(disk)-1] // 落盘顺序即时间正序，取最后一轮（最新）
		}
	}
	if di == nil {
		writeJSON(w, 200, map[string]string{"status": "no_data"})
		return
	}
	writeJSON(w, 200, di)
}

// consultReq 股票咨询请求体：用户消息。
type consultReq struct {
	Message string `json:"message"` // 用户咨询消息
}

// consultMessageMaxRunes §FIX-6(20260919 批四)：咨询消息长度上限（rune 计）。
// 正常提问几十字，2000 已极宽松；超限=灌 prompt/灌历史/放大外呼的恶意或误操作载荷。
const consultMessageMaxRunes = 2000

// 专业模式相关配置键（per-user，落盘 auth.json，跨重启保留）。
const (
	consultProModeKey = "consult_pro_mode" // "1"/"0"，默认开（§生产 20260916：咨询必须带近期+今日数据，关到"0"才关）
)

// consultProModeEnabled 读取当前用户专业模式开关状态（默认开：显式设 "0" 才关）。
// 2026-09-16 翻转：AI 顾问空口谈逻辑是产品缺陷（用户实录"我手头没数据"式回答），
// 数据上下文必须是默认行为，"不带数据"反而是需要主动选择的降级。
func (s *Server) consultProModeEnabled(userID string) bool {
	v, _ := s.auth.GetConfig(userID, consultProModeKey)
	return v != "0"
}

// handleConsult 处理 POST /api/consult：多轮 LLM 咨询。
// 专业模式（开关打开）时注入该股全部实时行情；普通模式仅追加深度分析风格要求。
// 未接入引擎或 LLM 未配置时返回对应错误提示（§FIX-9d：错误经机读 code 分流）。
func (s *Server) handleConsult(w http.ResponseWriter, r *http.Request) {
	// §UAT-D6 按用户频控（12 次/分钟）兜住刷调用。§FIX-9a(20260919)：旧"盘中 15 分钟注入限流"
	// 已在 §生产 20260916 移除，此处频控是请求路径唯一的频次闸。
	if !s.userRateLimit(r, "consult", 12, time.Minute) {
		rejectRateLimit(w, time.Minute)
		return
	}
	c := s.ctrlFor(requestUserID(r))
	if c == nil {
		writeError(w, 503, "引擎未启动")
		return
	}
	// 解析咨询请求体：空消息直接拒绝。
	var req consultReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	// §FIX-6(20260919 批四)：消息长度闸——纯空白按空处理；上限 2000 字符（rune 计，
	// 中文一字一符）。不限长=数百 KB 文本进付费 prompt 与历史文件，且代码扫描类
	// 载荷会把外呼量放大到行情配额极限（引擎侧另有前 5 只截断兜底）。
	req.Message = strings.TrimSpace(req.Message)
	if req.Message == "" {
		writeError(w, 400, "message required")
		return
	}
	if utf8.RuneCountInString(req.Message) > consultMessageMaxRunes {
		writeError(w, 400, fmt.Sprintf("咨询内容过长（上限 %d 字），请精简后分次提问", consultMessageMaxRunes))
		return
	}
	// 提取用户 ID（未登录时为空串），用于专业模式与私有历史寻址。
	user := userFromContext(r)
	userID := ""
	if user != nil {
		userID = user.ID
	}
	proMode := s.consultProModeEnabled(userID)

	// §生产 20260916：盘中 429 限流拒绝已移除——带数据咨询改为默认能力后，拒绝回答
	// 反而是产品缺陷；外部接口消耗由引擎侧按代码 60s 块缓存兜底（engine.buildStockBlock）。
	// §FIX-9a/9c(20260919)：旧的 consultProModeRateLimited/lastUsed 留档链路已整体删除——
	// 限流不复存在后仍每轮咨询重写 auth.json（含全部口令哈希的认证库）纯属无谓 IO 与风险面。

	// §FIX-4(20260919) 每用户 in-flight=1：一次出呼分钟级，连点发送=并行多条计费 + 共用历史
	// 互相污染。与"刷调用"的 12/min 频控正交——这条兜的是"同时"，那条兜的是"频次"。
	if _, busy := s.consultInflight.LoadOrStore(userID, struct{}{}); busy {
		writeErrCode(w, 429, "consult_inflight", "上一条咨询仍在处理中，请等待回复完成后再发送")
		return
	}
	defer s.consultInflight.Delete(userID)

	// §FIX-4(20260919)：传 r.Context()——用户断开/页面刷新即中止出呼链（退避/流式读/HTTP）。
	reply, err := c.ConsultLLM(r.Context(), userID, req.Message, proMode)
	if err != nil {
		if r.Context().Err() != nil {
			// 客户端已断开，写响应只是徒劳，如实留痕即可。
			log.Printf("[consult] 请求被取消（用户断开）: uid=%s err=%v", userID, err)
			return
		}
		// §FIX-9d(20260919)：出呼错误统一分流（含 §FIX-7 预算 429、§FIX-10 隔离 503）——
		// 状态码按语义归类，外发文案脱敏截断，响应附机读 code 供前端免关键字猜测。
		status, code, msg := consultErrorResponse(err)
		if status == 500 {
			// 500=真未知故障，留全量错误日志；上游/超时类已归类，不再灌 error 日志。
			log.Printf("[consult] 引擎错误: uid=%s err=%v", userID, err)
		}
		writeErrCode(w, status, code, msg)
		return
	}
	// §FIX-9h(20260919)：免责尾注在 HTTP 出口统一追加（不再只靠前端组件）——
	// 脚本/APK 等非浏览器客户端直连时同样覆盖。历史存储保持干净（引擎侧已落盘原文）。
	writeJSON(w, 200, map[string]string{"reply": reply + consultDisclaimer})
}

// consultDisclaimer §FIX-9h：咨询回复出口的固定免责句（与前端 Disclaimer 文案同口径）。
const consultDisclaimer = "\n\n（以上内容由 AI 生成，仅供参考，不构成投资建议。）"

// consultUpstreamStatusRe 兜底匹配旧式裸错误串"LLM API 返回 %d"（llm.UpstreamError 之外的历史形态）。
var consultUpstreamStatusRe = regexp.MustCompile(`LLM API 返回 (\d{3})`)

// consultErrorResponse §FIX-9d(20260919)：把咨询出呼错误分流为「HTTP 状态 + 机读 code +
// 脱敏文案」三元组。此前一律 500 直出 err.Error()——上游供应商响应体（可能含 URL/密钥回显）
// 原样进客户端，且前端只能拿 message 做"配置"关键字猜测。
// 分类优先级：预算熔断(429) > 隔离存储未就绪(503) > LLM 未配置(503) > 模型超时(504) >
// 上游故障(429/5xx→503 可重试，其余 4xx→502) > 未知(500，文案截断 200 字符)。
// English: maps consult pipeline errors to (status, machine-readable code, sanitized message).
func consultErrorResponse(err error) (int, string, string) {
	// §FIX-7：预算熔断是配额语义（次日自动恢复），文案本就面向用户，原样透传。
	if errors.Is(err, llm.ErrBudgetExceeded) {
		return 429, "consult_budget_exceeded", err.Error()
	}
	// §FIX-10：账号隔离存储未就绪=依赖缺失（可重试），拒绝发生在付费调用之前。
	if errors.Is(err, data.ErrStoreUnavailable) {
		return 503, "consult_store_unavailable", err.Error()
	}
	// LLM 未配置：引导配置文案面向管理员，不含任何 key 材料。
	if errors.Is(err, llm.ErrNoAPIKey) || strings.Contains(err.Error(), "未配置 LLM_API_KEY") {
		return 503, "llm_not_configured", "AI 顾问暂不可用：LLM 未配置 API Key，请管理员在咨询页完成配置"
	}
	// §P0 2026-09-20：上游返回的是网页（HTML）而不是模型接口 —— 这是**配置问题**，不是上游故障，
	// 文案必须把用户直接引到"地址填错了"上（旧行为：混进 500 并把 160 字 HTML 摘录当线索，
	// 用户完全看不出是地址问题）。详见 docs/BUGFIX_LLM_CONSOLE_URL_20260920.md。
	if errors.Is(err, llm.ErrUpstreamNotAPI) {
		return 502, "llm_upstream_not_api",
			"AI 顾问暂不可用：LLM 返回的是网页而不是模型接口响应 —— 地址很可能填成了供应商的" +
				"网页控制台/登录页地址。请在设置页把 LLM 地址改为 API 端点" +
				"（形如 https://api.<供应商域名>/v1/chat/completions）后重存"
	}
	// §FIX-3 超时速记：空闲超时/总时长超限都是"模型卡死/回包过慢"，504 语义可重试。
	msg := err.Error()
	if strings.Contains(msg, "空闲超时") || strings.Contains(msg, "总时长超限") {
		return 504, "llm_timeout", "模型响应超时，已中止本轮出呼，请稍后重试或精简提问"
	}
	// 上游 HTTP 故障：优先机读类型，兜底旧式消息串。
	status := 0
	var ue *llm.UpstreamError
	if errors.As(err, &ue) {
		status = ue.Status
	} else if m := consultUpstreamStatusRe.FindStringSubmatch(msg); m != nil {
		status, _ = strconv.Atoi(m[1])
	}
	if status > 0 {
		if status == http.StatusTooManyRequests || status >= 500 {
			return 503, "llm_upstream_unavailable", fmt.Sprintf("上游模型服务暂不可用（HTTP %d），请稍后重试", status)
		}
		return 502, "llm_upstream_error", fmt.Sprintf("上游模型服务拒绝了请求（HTTP %d），请联系管理员核查配置", status)
	}
	// 未知错误：截断脱敏后透传（可能含用户可见的诊断信息），全量已进日志。
	runes := []rune(msg)
	if len(runes) > 200 {
		msg = string(runes[:200]) + "…（详情见服务端日志）"
	}
	return 500, "consult_failed", msg
}

// handleGetConsultProMode 处理 GET /api/consult/pro-mode：返回当前用户专业模式开关状态。
func (s *Server) handleGetConsultProMode(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r)
	userID := ""
	if user != nil {
		userID = user.ID
	}
	writeJSON(w, 200, map[string]bool{"enabled": s.consultProModeEnabled(userID)})
}

// proModeReq 专业模式开关请求体。
type proModeReq struct {
	Enabled bool `json:"enabled"` // 是否启用专业模式
}

// handleSetConsultProMode 处理 PUT /api/consult/pro-mode：切换当前用户专业模式开关。
func (s *Server) handleSetConsultProMode(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r)
	userID := ""
	if user != nil {
		userID = user.ID
	}
	var req proModeReq
	if _, ok := decodeStrictB(w, r, &req); !ok {
		return
	}
	v := "0"
	if req.Enabled {
		v = "1"
	}
	if err := s.auth.SetConfig(userID, consultProModeKey, v); err != nil {
		writeError(w, 500, "保存失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]bool{"enabled": req.Enabled})
}

// handleConsultHistory 处理 GET /api/consult/history：返回当日咨询对话历史。
func (s *Server) handleConsultHistory(w http.ResponseWriter, r *http.Request) {
	uid := requestUserID(r)
	c := s.ctrlFor(uid)
	if c == nil {
		writeJSON(w, 200, []data.ConsultMessage{})
		return
	}
	// §GAP2-W2 只返回本人账号目录下的咨询历史
	h := c.GetConsultHistoryFor(uid)
	if h == nil {
		h = []data.ConsultMessage{}
	}
	writeJSON(w, 200, h)
}

// handleClearConsultHistory 处理 DELETE /api/consult/history：清空当日咨询对话。
// §FIX-9g(20260919)：引擎缺失时不再回"ok"假成功——前端 await 后清屏会造成
// "界面已清空、服务端历史仍在、刷新复现"的分裂态，如实 503 让调用方保留原界面。
// §F2-20261114（owner 裁决路 a）：必须带 ?confirm=CLEAR_CONSULT_HISTORY，且只清调用者
// 自己账号的历史（ClearConsultHistoryFor(uid) 本就按账号隔离），confirm 不是免鉴权钥匙
// ——uid 为空（匿名/无 token）一律 401，带 confirm 也不放行。
func (s *Server) handleClearConsultHistory(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("confirm") != "CLEAR_CONSULT_HISTORY" {
		writeError(w, 400, "missing or invalid confirm (expected CLEAR_CONSULT_HISTORY)")
		return
	}
	uid := requestUserID(r)
	if uid == "" {
		writeError(w, http.StatusUnauthorized, "无法确定账号")
		return
	}
	// §F2-20261114：按账户引擎路由（ctrlFor 走 operatorID 共享引擎，会清到别人头上）。
	if c := s.liveCtrlFor(uid); c != nil {
		c.ClearConsultHistoryFor(uid) // §GAP2-W2 只清本人账号的历史
		opslog.Audit("destructive_write", auditActorID(r), "consult/history/clear", "uid="+uid)
		writeJSON(w, 200, map[string]string{"status": "ok"})
		return
	}
	writeErrCode(w, 503, "engine_unavailable", "引擎未启动，历史未清空，请稍后重试")
}

// handleTriggerPositionReview 处理 POST /api/review/positions：§DAILY_REVIEW 手动触发当前账号的盘后
// 持仓 LLM 综合复盘（同步执行）。复盘依赖 LLM 调用，耗时数秒~数十秒；成功返回 {reviewed:N}；
// 依赖未就绪/LLM 失败返回 502。与每日自动复盘同源（消息按 pos-review@uid@code@日 键每日覆盖更新）。
// English: force-runs the §DAILY_REVIEW position review for the calling account (synchronous LLM pass).
// Returns {reviewed:N}; 502 when deps/LLM fail. Same message keys as the daily auto run (per-day upsert).
func (s *Server) handleTriggerPositionReview(w http.ResponseWriter, r *http.Request) {
	// §UAT-D6 同步 LLM 全持仓复盘，单次数十秒，按用户 4 次/5 分钟封顶。
	if !s.userRateLimit(r, "pos-review", 4, 5*time.Minute) {
		rejectRateLimit(w, 5*time.Minute)
		return
	}
	uid := requestUserID(r)
	if s.registry == nil {
		writeError(w, 503, "引擎注册表未就绪")
		return
	}
	n, err := s.registry.TriggerPositionReview(uid)
	if err != nil {
		writeError(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, map[string]interface{}{"reviewed": n})
}

// handleStageRecords 返回当日全量 Stage 流水线轮次记录（用于复盘/策略引擎实时调取）。
// §FIX-0921c（2026-09-01 用户反馈实录「LLM 页白板」）：内存为空（引擎重启后当日轮次尚未
// 产出/懒建窗口/跨实例差异）时回落读**操作员账号目录的当日落盘文件**（引擎每次捕获都会
// persistStageRecords，磁盘上始终有当日最新 20 轮），保证前端即使无价值轮次也能如实展示
// L1/L2；同时打诊断日志（uid/来源/条数）便于远程定位用户侧真实返回。
func (s *Server) handleStageRecords(w http.ResponseWriter, r *http.Request) {
	uid := requestUserID(r)
	c := s.ctrlFor(uid)
	if c == nil {
		log.Printf("[llm-diag] uid=%s stage-records: ctrl=nil → no_engine", uid)
		writeJSON(w, 200, map[string]string{"status": "no_engine"})
		return
	}
	recs := c.GetStageRecords()
	src := "mem"
	if len(recs) == 0 {
		if disk := s.operatorStageRecordsFromDisk(); len(disk) > 0 {
			recs = disk
			src = "disk"
		}
	}
	log.Printf("[llm-diag] uid=%s stage-records: src=%s recs=%d", uid, src, len(recs))
	if recs == nil {
		recs = []newsagent.DebugInfo{}
	}
	// §FIX-0921d 响应瘦身（2026-09-01 实录）：单轮全量 Stage2 事件含长文本理由，20 轮合计
	// ~700KB——弱网下前端取数超时 → 「LLM 页白板」。仅最近 5 轮保留完整 L2 事件明细（页面
	// 默认展示最新轮），更早轮次保留 L1（原始标题/计数，raw_count/selected_count 真实值不动），
	// 体积降至 ~1/3。recs 为时间正序（引擎原始序），最旧的在头部。
	const fullDetailKeep = 5
	if len(recs) > fullDetailKeep {
		for i := 0; i < len(recs)-fullDetailKeep; i++ {
			recs[i].Stage2Events = nil
		}
	}
	// 就地倒序，最新轮次的记录排在最前
	for i, j := 0, len(recs)-1; i < j; i, j = i+1, j-1 {
		recs[i], recs[j] = recs[j], recs[i]
	}
	writeJSON(w, 200, recs)
}

// operatorStageRecordsFromDisk 读操作员账号目录的当日 stage_records.json（内存为空时的兜底源）。
// 仅当日交易日的记录有效（与引擎 loadStageRecords 同口径，跨日自动视为空）。
// English: reads the operator account's on-disk stage_records.json as a fallback when the in-memory
// records are empty; only same-trading-day records are served (same rule as the engine loader).
func (s *Server) operatorStageRecordsFromDisk() []newsagent.DebugInfo {
	dir := s.cacheDir
	if dir == "" {
		return nil
	}
	op := s.operatorID()
	if op == "" {
		return nil
	}
	p := filepath.Join(dir, "accounts", op, "stage_records.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var f struct {
		TradingDay string                `json:"trading_day"`
		Records    []newsagent.DebugInfo `json:"records"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil
	}
	if f.TradingDay != data.TradingDayDate(cntime.Now()) {
		return nil
	}
	return f.Records
}

// operatorSignalLogsFromDisk 读操作员账号的信号批次：当日文件 + 按天归档（内存为空时的兜底源）。
// days 含当日；当日文件不是今天的则忽略（跨日文件不参与），更早日期一律从 signal_records_archive 读。
// English: disk fallback for signal logs — today's file plus per-day archives, up to `days` trading days.
func (s *Server) operatorSignalLogsFromDisk(days int) []combat_agent.SignalLog {
	dir := s.cacheDir
	if dir == "" {
		return nil
	}
	op := s.operatorID()
	if op == "" {
		return nil
	}
	acctDir := filepath.Join(dir, "accounts", op)
	var current []combat_agent.SignalLog
	p := filepath.Join(acctDir, "signal_records.json")
	if raw, err := os.ReadFile(p); err == nil {
		var f struct {
			TradingDay string                   `json:"trading_day"`
			Records    []combat_agent.SignalLog `json:"records"`
		}
		if json.Unmarshal(raw, &f) == nil && f.TradingDay == data.TradingDayDate(cntime.Now()) {
			current = f.Records
		}
	}
	return signalarchive.ReadRange(filepath.Join(acctDir, "signal_records_archive"), current, days, data.TradingDayDate(cntime.Now()))
}

// §PAYLOAD-BOUND（2026-11-01）大响应面治理：`days` 只夹天数，**没有批次数闸**——
// 归档窗口 30 天、每交易日约 100 批，`days=30` 实测一次返回 3183 批
// （未压缩 16.2 MB / gzip 1.9 MB / 4.2 s），而前端缺省 days=5 也有 591 批 / 902 KB。
// 这里补三道闸：批次上限、游标翻页、响应预算。三者独立，缺一不可：
//   - 只限批次不限预算 ⇒ 单批信号多时仍会爆（单批实测可达 42 KB）；
//   - 只限预算不限批次 ⇒ 序列化 3000 批的开销仍然先付掉，白烧 CPU；
//   - 无游标 ⇒ 截断后更早的批次永久不可达，"复盘"这个功能就没了。
//
// English: §PAYLOAD-BOUND — batch cap + cursor paging + response budget for /api/signal-logs.
const (
	// signalLogDefaultBatches 缺省返回的批次数：约等于"今天最近 20 轮"，覆盖前端日志弹窗首屏。
	signalLogDefaultBatches = 20
	// signalLogMaxBatches 单次请求的批次硬上限：防止 ?batches=99999 绕过预算闸把序列化成本打满。
	signalLogMaxBatches = 200
	// maxSignalLogBytes 单次响应的字节预算（512 KB）：超限从**最老**的批次开始丢。
	// 512 KB ≈ 缺省档（20 批）的 1/2，留出单批偏大的余量，又不至于让手机 WebView 卡顿。
	maxSignalLogBytes = 512 * 1024
)

// signalLogQuery 是 /api/signal-logs 的三个查询参数解析结果。
//
//	days       交易日窗口（复用 signalLogDays，1..30，语义一字不改）
//	maxBatches 批次数上限（?batches=，缺省 20，上限 200，非正数/非法一律回落缺省）
//	cursor     毫秒时间戳，**增量**语义：只返回比它**更新**的批次（轮询刷新用）
//	before     毫秒时间戳，**翻页**语义：只返回比它**更老**的批次（「加载更早」用）
//
// 为什么 cursor 与 before 必须两个方向：方案原稿只设计了 `> cursor` 一个方向，那是"给我比某时刻
// 更新的"——用于轮询补新，**不能**用来往更早翻（越翻越空）。而复盘天然要往更早翻。
// 两个参数互斥使用；同时给时以 before 为准（翻页是更强的意图）。
//
// English: `cursor` = incremental (newer than), `before` = paging (older than). One direction cannot
// serve both: the plan's `> cursor` alone makes "load older" return nothing.
type signalLogQuery struct {
	days       int
	maxBatches int
	cursor     int64
	before     int64
}

// signalLogRangeProvider 引擎的可选跨天读能力：实现则按 days 合并归档，未实现退回当日内存。
// 单独做可选断言而不是加进 EngineController：测试里的 fake controller 嵌入 nil 接口，
// 强加方法会把「没被触碰」的路径变成 panic 源。
// English: optional cross-day reader; kept out of EngineController so embedded-nil test fakes
// don't panic on a method they never implement.
type signalLogRangeProvider interface {
	GetSignalLogsRange(days int) []combat_agent.SignalLog
}

// handleSignalLogs 返回最近 days 个交易日的信号批次记录（用于"信号日志"弹窗跨批次/跨天复盘）。
// §FIX-0921c：内存为空时回落操作员账号落盘（同 stage-records 口径），并打诊断日志。
func (s *Server) handleSignalLogs(w http.ResponseWriter, r *http.Request) {
	uid := requestUserID(r)
	c := s.ctrlFor(uid)
	if c == nil {
		log.Printf("[llm-diag] uid=%s signal-logs: ctrl=nil → no_engine", uid)
		writeJSON(w, 200, map[string]string{"status": "no_engine"})
		return
	}
	q := signalLogParams(r)
	days, maxBatches := q.days, q.maxBatches
	recs := c.GetSignalLogs()
	if p, ok := c.(signalLogRangeProvider); ok {
		recs = p.GetSignalLogsRange(days)
	}
	src := "mem"
	if len(recs) == 0 {
		if disk := s.operatorSignalLogsFromDisk(days); len(disk) > 0 {
			recs = disk
			src = "disk"
		}
	}
	if recs == nil {
		recs = []combat_agent.SignalLog{}
	}
	// §PAYLOAD-BOUND 第一道闸：时间过滤。recs 是升序（旧→新），两个方向互斥：
	//   before>0 ⇒ 只留**更老**的（复盘「加载更早」翻页；取本页最老一批的毫秒戳当下一页的 before）
	//   cursor>0 ⇒ 只留**更新**的（轮询增量刷新）
	// 同时给时以 before 为准：翻页是更强的意图，混用只会得到难以解释的交集。
	if q.before > 0 || q.cursor > 0 {
		kept := make([]combat_agent.SignalLog, 0, len(recs))
		for _, rec := range recs {
			ms := rec.ProcessTime.UnixMilli()
			if q.before > 0 {
				if ms < q.before {
					kept = append(kept, rec)
				}
				continue
			}
			if ms > q.cursor {
				kept = append(kept, rec)
			}
		}
		recs = kept
	}
	// §PAYLOAD-BOUND 第二道闸：只留**最新** maxBatches 批。recs 升序 ⇒ 截尾即"最新的 N 批"。
	// 翻页（before>0）时同样取该页里最新的 N 批：一页之内仍以"最新在前"呈现，语义一致。
	// 这一步必须**早于**下面的瘦身与倒序：先砍批次能把后续 Marshal 的量级从 3000 批降到 200 批。
	if len(recs) > maxBatches {
		recs = recs[len(recs)-maxBatches:]
	}
	log.Printf("[llm-diag] uid=%s signal-logs: src=%s days=%d batches=%d cursor=%d before=%d recs=%d",
		uid, src, days, maxBatches, q.cursor, q.before, len(recs))
	// §FIX-0921d 响应瘦身：仅最近 5 批保留完整信号明细，更早批次截断到前 20 条（批次时间/
	// 原始条数保留，复盘仍可辨认）。
	const fullDetailKeep = 5
	if len(recs) > fullDetailKeep {
		for i := 0; i < len(recs)-fullDetailKeep; i++ {
			if len(recs[i].Signals) > 20 {
				recs[i].Signals = recs[i].Signals[:20]
			}
		}
	}
	// 就地倒序，最新批次的记录排在最前
	for i, j := 0, len(recs)-1; i < j; i, j = i+1, j-1 {
		recs[i], recs[j] = recs[j], recs[i]
	}
	// §PAYLOAD-BOUND 第三道闸：字节预算。倒序之后尾部是最老的批次，从尾部丢不会破坏"最新在前"。
	recs, truncated := trimSignalLogsToBudget(recs, maxSignalLogBytes)
	// 两个响应头是**契约**（不是调试信息）：前端据此判断"还有更早的批次"并决定是否显示
	// 「已截断」提示。缺了它们，裁剪就会变成静默丢数据。
	w.Header().Set("X-Signal-Logs-Batches", strconv.Itoa(len(recs)))
	truncFlag := "0"
	if truncated {
		truncFlag = "1"
	}
	w.Header().Set("X-Signal-Logs-Truncated", truncFlag)
	writeJSON(w, 200, recs)
}
