package config

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/fileutil"
)

// mergeStructPatch 把 base 序列化成 map 后按 patch 深合并，再反序列化回 out（类型不符即报错）。
// English: deep-merges patch onto base's JSON map, then decodes back into out (type mismatch errors).
func mergeStructPatch(base any, patch map[string]json.RawMessage, out any) error {
	baseMap := map[string]any{}
	raw, err := json.Marshal(base)
	if err != nil {
		return fmt.Errorf("当前配置序列化异常: %w", err)
	}
	if err := json.Unmarshal(raw, &baseMap); err != nil {
		return fmt.Errorf("当前配置解析异常: %w", err)
	}
	patchMap := make(map[string]any, len(patch))
	for k, pr := range patch {
		var v any
		if err := json.Unmarshal(pr, &v); err != nil {
			return fmt.Errorf("字段 %s 不是合法 JSON: %w", k, err)
		}
		patchMap[k] = v
	}
	deepMergeAny(baseMap, patchMap)
	merged, err := json.Marshal(baseMap)
	if err != nil {
		return fmt.Errorf("合并结果序列化失败: %w", err)
	}
	if err := json.Unmarshal(merged, out); err != nil {
		return fmt.Errorf("配置校验失败: %w", err)
	}
	return nil
}

// deepMergeAny 递归合并 src 进 dst：两侧同为对象→逐键递归；否则 src 整体替换
// （数组与标量不做元素级合并——阈值数组这类字段半合更危险）。nil 值按"显式 null"处理，
// 由下游 typed-unmarshal 决定语义（数值字段 null 会被 Go json 忽略=保留旧值，不折叠成 0）。
// English: recursive JSON-map merge; object×object merges key-by-key, anything else replaces.
func deepMergeAny(dst, src map[string]any) {
	for k, sv := range src {
		if sm, ok := sv.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				deepMergeAny(dm, sm)
				continue
			}
		}
		dst[k] = sv
	}
}

// GetD1Config 返回全局 D1 事件匹配规则配置。
// §0925EVE-D1：d1 指针的唯一全局读口径（原导出字段 D1 转私有），RLock 保证与
// Watch/Load 的指针发布无竞态；返回活体指针，整体替换一律走 SetD1Config 族 setter。
// （GetD1Config returns the global D1 event-matching rules config under RLock.）
func (m *Manager) GetD1Config() *D1Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.d1
}

// SetSchedulerConfig 更新全局研究调度器配置（rules.scheduler）并持久化到文件。
// 用于前端"全量回测全局开关"等调度选项的读写。
// §0929CFG-D1：起返回 error（同 §0926E2E-W1B 对 Strategy/D1 两条 setter 的收口口径）——
// 旧写法把 Save 的错误吞掉，调用方与用户都只能看见"已保存"，磁盘上到底落没落无人知晓。
// 调用方作为语句调用（不接返回值）在 Go 里合法，因此既有测试与脚本无需改动即可编译，
// 但**新增**调用方必须像 HTTP 层那样把失败如实透出，别把这条 error 再吞一遍。
// English: updates the global scheduler config and persists it; since §0929CFG-D1 the persistence
// error is surfaced instead of swallowed (the caller must answer 500 on failure).
func (m *Manager) SetSchedulerConfig(cfg *SchedulerConfig) error {
	if cfg == nil {
		return fmt.Errorf("调度配置为空，未保存")
	}
	m.mu.Lock()
	m.rules.Scheduler = *cfg
	m.mu.Unlock()
	return m.Save()
}

// SetD1Config 更新全局 D1 规则并持久化到文件。
// §0925EVE-D1：D1 指针整体替换属于「发布」动作，旧实现无锁赋值与 Watch/Load 的
// 重载通道同族，现持 Lock 写入（与 Load 的发布段同口径）。
// （SetD1Config updates the global D1 rules under m.mu and persists them.）
func (m *Manager) SetD1Config(cfg *D1Config) {
	m.mu.Lock()
	m.d1 = cfg
	m.mu.Unlock()
	m.Save()
}

// RuntimeConfigForWrite 返回 runtime 段的**值拷贝**（写面前先取拷贝，再整体替换回去）。
// 为什么要单独一个取拷贝口而不是让调用方改 Get() 的结果：Get() 交出的是活体 rules 指针，
// 就地改等于绕过锁写配置（§0925EVE-D1 那一族），而这条通道管的是"能不能让券商改写行情价"。
// English: returns a copy of the runtime section so callers never mutate the live rules pointer.
func (m *Manager) RuntimeConfigForWrite() RuntimeConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.rules.Runtime
}

// SetRuntimeConfig 更新全局 runtime 段并持久化（§SUBSCRIPTION-A 的写面通道）。
// 为什么必须走 setter 而不是改 Get() 返回的活体指针：Get 交出的是 m.rules 本体，
// 调用方就地改字段等于绕过锁写活配置（§0925EVE-D1 修的就是这一族），
// 而 runtime 段里现在住着行情开关——写坏了会让主源档在不该开的时候被打开。
// English: replaces the global runtime section under m.mu and persists it; mutating the pointer
// returned by Get() would be an unlocked write into live config.
func (m *Manager) SetRuntimeConfig(rc *RuntimeConfig) error {
	if rc == nil {
		return errors.New("SetRuntimeConfig: nil runtime config")
	}
	m.mu.Lock()
	m.rules.Runtime = *rc
	m.mu.Unlock()
	return m.Save()
}

// MergeD1Config §0929CFG-D1（09-29 全量审计批 P1-1，owner 令照推荐项执行）：
// D1 规则通道的**稀疏 merge**——「没传=保留旧值」，与 §N-4/§CFGSMASH 的战法参数通道同族同口径。
//
// 为什么必须有这一条：旧 handleSetD1Config 把 body 解成强类型 config.D1Config 后交
// SetD1Config 整体指针替换，而解码器没开 DisallowUnknownFields（全仓该调用为 0 处）⇒
// 一份只含未知键的补丁会把已配置的规则与权重全部折叠成零值再落盘。本轮在正规 UAT 栈实测复现：
// 先写一份真配置，再发 {"totally_unknown_key":1} → HTTP 200 ok，读回 {"rules": null}
// （证据日志 /tmp/probe3_0929.log）。这次事故 09-22 傍晚在战法阈值上锤过一次并已修，
// D1 这条通道当时留在了事故之前的语义上。
//
// 语义边界（钉死在这里，别在调用方各解一遍）：
//   - 未知顶层键**不参与** merge，只作为 ignored_keys 回报给调用方（拼错键名不再等于清零）；
//   - 显式传某个键一定更新该键（要关加成请明写 boost_weight:0）；merge 后**不跑** normalizeD1，
//     否则"明写 0"会被出厂默认顶掉，与本文件 §N-4 的口径一致；
//   - rules 是数组：整键替换（不做元素级合并）——规则集是一份清单，合并语义会造出重复规则；
//   - 合并结果回 typed struct 失败＝400 级错误，旧配置原样保留、一个字节都不落盘。
//
// English: sparse merge for the D1 rules channel (§0929CFG-D1). Absent keys keep the stored value;
// unknown keys are reported as ignored instead of zeroing the whole document; no normalizeD1 run
// after merge so an explicit zero stays zero; arrays replace wholesale.
func (m *Manager) MergeD1Config(patch map[string]json.RawMessage) (next D1Config, ignored []string, err error) {
	// 取当前值（RLock 内拷贝，与 Load 的指针发布互斥）
	m.mu.RLock()
	cur := D1Config{}
	if m.d1 != nil {
		cur = *m.d1
	}
	m.mu.RUnlock()

	// ① 当前值 → map 基底（json round-trip，保证与 patch 同域可递归合并）
	raw, err := json.Marshal(cur)
	if err != nil {
		return cur, nil, fmt.Errorf("当前 D1 配置序列化异常: %w", err)
	}
	mergedRaw, ignored, err := mergeRawWithPatch(raw, patch, knownD1TopLevelKeys())
	if err != nil {
		return cur, ignored, err
	}
	if err := json.Unmarshal(mergedRaw, &next); err != nil {
		return cur, ignored, fmt.Errorf("D1 规则校验失败: %w", err)
	}
	// ② 持锁整体替换 + 落盘（SetD1Config 旧实现吞 Save 错误，这里如实透出）
	m.mu.Lock()
	m.d1 = &next
	m.mu.Unlock()
	if err := m.Save(); err != nil {
		return next, ignored, fmt.Errorf("D1 配置持久化失败: %w", err)
	}
	return next, ignored, nil
}

// mergeRawWithPatch 稀疏合并的共用内核：基准 JSON 文档 + 「顶层键→原始补丁」→ 合并后的 JSON 文档，
// 外加被判定为未知的键清单。战法参数、D1 两族 merge 都走这里，避免同一套"未知键/非法 JSON/
// 递归合并"的规则在两处各自演化（§N-4 之后每一次新增 merge 通道都必须经这个内核）。
// 未知键只登记不合并；已知键的 JSON 非法立即报错（不吞、不带病落盘）；数组整键替换。
// English: the shared sparse-merge kernel (base document + top-level raw patch → merged document
// plus the list of unknown keys); every merge channel must go through it.
func mergeRawWithPatch(baseRaw []byte, patch map[string]json.RawMessage, known map[string]bool) ([]byte, []string, error) {
	baseMap := map[string]any{}
	if err := json.Unmarshal(baseRaw, &baseMap); err != nil {
		return nil, nil, fmt.Errorf("基准配置解析异常: %w", err)
	}
	var ignored []string
	patchMap := make(map[string]any, len(patch))
	for k, v := range patch {
		if known != nil {
			if _, ok := known[k]; !ok {
				ignored = append(ignored, k)
				continue
			}
		}
		var av any
		if err := json.Unmarshal(v, &av); err != nil {
			return nil, sortedStrings(ignored), fmt.Errorf("字段 %s 不是合法 JSON: %w", k, err)
		}
		patchMap[k] = av
	}
	sort.Strings(ignored)
	deepMergeAny(baseMap, patchMap)
	out, err := json.Marshal(baseMap)
	if err != nil {
		return nil, ignored, fmt.Errorf("合并结果序列化失败: %w", err)
	}
	return out, ignored, nil
}

// D1WriteTargetFor 判定"这次 D1 写入应该落哪本账"（§0929CFG-D1 写读同源收口）。
// 运行时读侧 GetD1ConfigFor 的优先级是：**账号级 perUserD1Key 覆盖 → 全局 m.d1**。
// 旧写通道 POST /api/config/d1 无条件写全局，于是只要该账号存在过任何一次账号级 D1 覆盖
// （由 /api/admin/users/{id}/config/d1 那条代配通道创建），设置页保存就成了
// "界面照常显示已保存、引擎照旧吃旧副本"的静默空写——这正是 09-26 网关口令五源里
// 「只洗到全局、账号覆盖层留旧值」的同族形态，区别是那次是钥匙、这次是打分规则。
// 本函数把这个优先级显式化：写侧按读侧的落点走，两侧不可能再分叉。
// 返回 key=="" 表示落全局文件（现有行为），否则返回该账号级 KV 键。
// English: resolves where a D1 write must land so the writer and the engine's reader can never
// diverge again (account override present => write the override, else the global file).
func (m *Manager) D1WriteTargetFor(userID string) (oid string, key string) {
	oid = m.ownerOf(userID)
	if m.store == nil || oid == "" {
		return oid, "" // 无账号级存储：本来就只有全局这一本账
	}
	if _, ok := m.AccountKVRaw(oid, perUserD1Key); ok {
		return oid, perUserD1Key
	}
	return oid, ""
}

// MergeD1ConfigScoped 按 D1WriteTargetFor 判定的落点做稀疏 merge，并回报本次真实落点。
// target 取值为 "global" 或 "account"，供 HTTP 层写审计与前端如实展示（绝不回报一个没写过的地方）。
// §0929CFG-D1：账号级分支的合并基准是**该键的原始 JSON**（含历史遗留的未知字段，原样保留），
// 全局级分支复用 MergeD1Config 的 typed 口径。
// English: sparse-merges D1 into whichever document the runtime actually reads, and reports
// which one that was — so a write can never silently land where nobody reads.
func (m *Manager) MergeD1ConfigScoped(userID string, patch map[string]json.RawMessage) (next D1Config, ignored []string, target string, err error) {
	oid, key := m.D1WriteTargetFor(userID)
	if key == "" {
		merged, ign, merr := m.MergeD1Config(patch)
		if merr != nil {
			return merged, ign, "global", merr
		}
		return merged, ign, "global", nil
	}
	base, _ := m.AccountKVRaw(oid, key)
	mergedRaw, ign, merr := mergeRawWithPatch(base, patch, knownD1TopLevelKeys())
	if merr != nil {
		var cur D1Config
		_ = json.Unmarshal(base, &cur)
		return cur, ign, "account", merr
	}
	var parsed D1Config
	if err := json.Unmarshal(mergedRaw, &parsed); err != nil {
		return D1Config{}, ign, "account", fmt.Errorf("D1 规则校验失败: %w", err)
	}
	m.mu.Lock()
	perr := m.setConfigVerifiedLocked(oid, key, mergedRaw)
	m.mu.Unlock()
	if perr != nil {
		return parsed, ign, "account", fmt.Errorf("账号 %s D1 配置%w", oid, perr)
	}
	return parsed, ign, "account", nil
}

// MergeD1ConfigForAccount §0929CFG-D1：管理员**指名某账号**代配 D1 时的稀疏合并通道。
// 落点仍经 ownerOf 归并到运营数据归属账号（与读侧 GetD1ConfigFor 完全同口径）——这不是简化，
// 而是本系统的既有设计：量化/LLM/D1 这类运营配置**系统级共享**，"代配某个成员"实际写的是
// 归属账号那份。若这里按传入 id 原样写键，就会造出一把"没有任何读腿会去读"的死配置，
// 而界面照样回 200（正是 §0929CFG-D1 要消灭的写读分叉形态）。
// 该归属账号尚无 D1 覆盖时，以"它当前生效的那份"为基准建立覆盖：这既保留了旧实现"写账号键"
// 的落点，又消灭了同一个抹平形态（旧实现同样是 typed 解码后整份替换，一个未知键就把规则清零）。
// created 回报本次是否新建了覆盖，供审计与前端如实说明"从此全局改动影响不到这份配置"。
// English: sparse merge for the account slot named by an admin proxy edit; the destination still
// resolves through ownerOf because operational config is system-shared — writing the raw caller id
// would create a document no reader ever consults.
func (m *Manager) MergeD1ConfigForAccount(accountID string, patch map[string]json.RawMessage) (next D1Config, ignored []string, created bool, err error) {
	oid := m.ownerOf(accountID)
	if m.store == nil || oid == "" {
		return D1Config{}, nil, false, fmt.Errorf("账号级配置存储不可用，无法代配 D1")
	}
	base, existed := m.AccountKVRaw(oid, perUserD1Key)
	if !existed {
		// 无覆盖：基准取该账号当前生效值（走读侧同一口径），保证"只改传进来的键"成立。
		base, err = m.effectiveAccountValue(oid, perUserD1Key)
		if err != nil {
			return D1Config{}, nil, false, err
		}
	}
	mergedRaw, ign, merr := mergeRawWithPatch(base, patch, knownD1TopLevelKeys())
	if merr != nil {
		var cur D1Config
		_ = json.Unmarshal(base, &cur)
		return cur, ign, false, merr
	}
	if err := json.Unmarshal(mergedRaw, &next); err != nil {
		return D1Config{}, ign, false, fmt.Errorf("D1 规则校验失败: %w", err)
	}
	m.mu.Lock()
	perr := m.setConfigVerifiedLocked(oid, perUserD1Key, mergedRaw)
	m.mu.Unlock()
	if perr != nil {
		return next, ign, false, fmt.Errorf("账号 %s D1 配置%w", oid, perr)
	}
	return next, ign, !existed, nil
}

// GetD1EffectiveSource 回报当前生效的 D1 来自哪本账（"global"/"account"），供 GET 侧如实回显。
// §0929CFG-D1：设置页拿到这个字段才能区分"我改的这份就是引擎吃的那份"和"引擎吃的是账号副本"，
// 也给了运维一条不用翻 auth.json 就能自证接线的读腿。
// English: which ledger the runtime D1 currently resolves from, surfaced on the GET side.
func (m *Manager) GetD1EffectiveSource(userID string) string {
	_, key := m.D1WriteTargetFor(userID)
	if key != "" {
		return "account"
	}
	return "global"
}

// knownD1TopLevelKeys 返回 D1Config 的顶层 JSON 键集合（稀疏 merge 的白名单）。
// 与结构体 tag 手工对齐是刻意的：宁可这里漏一个键（merge 会把它报成 ignored、调用方当场发现），
// 也不要靠反射把 omitempty 的缺省语义卷进白名单判定。改 D1Config 字段必须同步改这张表
// ——本批门禁有一条两侧键集合等值锁兜住漂移。
// English: the whitelist of top-level D1 keys, kept in sync with the struct tags by a gate lock.
func knownD1TopLevelKeys() map[string]bool {
	return map[string]bool{
		"rules":           true,
		"boost_weight":    true,
		"boost_threshold": true,
	}
}

// sortedStrings 返回升序副本（错误路径上也要给调用方稳定顺序，便于逐字节断言）。
// English: ascending copy — stable ordering matters on the error path too.
func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// HasD1Override 报告该账号是否存在**账号级 D1 覆盖**（即"全局改动已经影响不到这个账号"）。
// §0929CFG-D1：这个布尔值必须能在 HTTP 侧读到——代配通道一旦建立覆盖，设置页后续所有全局改动
// 对该账号都不再生效，而这在旧形态下只体现在 auth.json 里多了一个键，界面上完全看不出来。
// English: whether the account has its own D1 override (i.e. global edits no longer reach it).
func (m *Manager) HasD1Override(userID string) bool {
	oid := m.ownerOf(userID)
	if m.store == nil || oid == "" {
		return false
	}
	_, ok := m.AccountKVRaw(oid, perUserD1Key)
	return ok
}

// HasAccountOverrideFor 报告该账号在 KV 里是否**已有**某个配置键的独立覆盖
// （§0929CFG-HIST：回滚端点要据此如实回报"本次是否新建了覆盖"——新建覆盖意味着此后
// 全局改动不再自动影响这个账号，这个副作用必须可见，不能等人事后翻 auth.json 才发现）。
// English: whether an account already has its own override for a KV key (rollback reports the
// side effect of creating one).
func (m *Manager) HasAccountOverrideFor(userID, key string) bool {
	if m.store == nil || userID == "" || key == "" {
		return false
	}
	_, ok := m.AccountKVRaw(userID, key)
	return ok
}

// GetLLMConfig 返回全局 LLM 客户端配置。
// §0925EVE-D1：rules 指针经加锁访问器 Get() 取得后再取字段地址，语义不变（活体字段指针）。
// （GetLLMConfig returns the global LLM client config.）
func (m *Manager) GetLLMConfig() *LLMConfig {
	return &m.Get().LLM
}

// GetNotifyConfig 返回通知推送配置。
// §0925EVE-D1：同 GetLLMConfig，指针读取收进 Get()。
// （GetNotifyConfig returns the notification config.）
func (m *Manager) GetNotifyConfig() *NotifyConfig {
	return &m.Get().Notify
}

// SetNotifyConfig 更新通知配置并持久化到文件。
// §0925EVE-D1：全局活体字段的无锁裸写补持 m.mu（与 §CFGSMASH setter 锁口径对齐，
// 也与 Save 的 RLock marshal 形成互斥）。
// （SetNotifyConfig updates the notification config and persists it.）
func (m *Manager) SetNotifyConfig(cfg *NotifyConfig) {
	m.mu.Lock()
	m.rules.Notify = *cfg
	m.mu.Unlock()
	m.Save()
}

// SetLLMConfig 更新全局 LLM 配置并持久化到文件。
// §0925EVE-D1：同 SetNotifyConfig，无锁裸写补锁。
// （SetLLMConfig updates the global LLM config and persists it.）
func (m *Manager) SetLLMConfig(cfg *LLMConfig) {
	m.mu.Lock()
	m.rules.LLM = *cfg
	m.mu.Unlock()
	m.Save()
}

// Load 从配置文件读取并解析 JSON，更新 Rules 和 D1 配置。
// 文件缺失/不可读时静默保留内存现状（首次启动即用 DefaultRules）；
// 解析失败仅记日志不清空已有配置；未出现的段不覆盖。
// §0925EVE-D1（本缺陷主体）：指针发布段收进**单次 m.mu.Lock 临界区**——rules 与 d1
// 要么一起保持旧值、要么一起换上本次解析出的新值，不存在「半新一旧」被读到的窗口。
// 注意边界：wrapper 语义本身允许文件里只写 rules 段或只写 d1 段——此时只有出现的段被
// 替换，另一个保持旧值，这是**配置语义**使然而非并发破口；「成对一致」保证的是
// 同一次 Load 内两段发布原子完成。读方若在同一次业务里先后各取一次 Get()/GetD1Config()，
// 跨两次调用可能被夹入一次新的 Load（各次调用内部无竞态，跨调用不保证成对）；
// 需要严格成对时用 RulesD1Snapshot 一次取回。
// English: publishes the reloaded rules/d1 pointers inside ONE m.mu.Lock critical
// section, so readers holding m.mu (Get/GetD1Config/Save/RulesD1Snapshot) never observe a
// torn pointer swap. Re-reads of GetD1Config etc. are lock-free field derefs of immutable
// snapshots: Load only swaps pointers, never mutates the previously published structs.
func (m *Manager) Load() {
	data, err := os.ReadFile(m.path)
	if err != nil {
		return // 文件不存在/不可读：保留内存中的当前配置（首次启动即用出厂默认）
	}
	// wrapper 外层包装：JSON 根对象按 {"rules":..., "d1":...} 两段解析，未出现的段保留原值。
	var wrapper struct {
		Rules *Rules    `json:"rules"`
		D1    *D1Config `json:"d1"`
	}
	if err := json.Unmarshal(data, &wrapper); err != nil {
		log.Printf("[config] 解析配置文件失败: %v", err)
		return
	}
	// §0925EVE-D1 发布段：新结构体（json.Unmarshal 私有对象）解析完成后才入锁，锁内只做
	// 指针赋值，不触发任何回调/IO——与 Get/GetD1Config/Save 的 RLock 读侧严格配对。
	m.mu.Lock()
	if wrapper.Rules != nil {
		m.rules = wrapper.Rules
	}
	if wrapper.D1 != nil {
		m.d1 = wrapper.D1
	}
	m.mu.Unlock()
	log.Printf("[config] 已加载配置文件: %s", m.path)
}

// RulesD1Snapshot 一次 RLock 同取 rules 与 d1 两份全局快照指针。
// §0925EVE-D1：供「同一轮判断里必须同时看两份配置」的调用方使用——Load 的发布段是
// 单临界区，本方法也是，因此返回值对必然来自同一版本（或同为更早版本），不会跨版本混搭。
// English: returns both global snapshots under a single RLock — guaranteed pair-consistent.
func (m *Manager) RulesD1Snapshot() (*Rules, *D1Config) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.rules, m.d1
}

// Save 将当前配置序列化为 JSON 并写入文件。
// §N-4/并发补强（2026-09-22 傍晚批）：marshal 阶段收进 m.mu.RLock——序列化会逐字段遍历
// Rules/D1 活体内存，旧实现在锁外 marshal，与「A 持锁写、B 已解锁进 Save」的并发保存构成
// 数据 race（-race「边保存边打分」用例实测触发）。全部既有调用点都是**先解锁再 Save**，
// 此处取 RLock 无重入死锁风险；磁盘 IO 留在锁外，读路径（打分循环）不被写盘拖住。
// English: marshalling now runs under RLock (it walks the live Rules tree); the atomic file
// write stays outside the lock. All existing call sites already release the lock before Save.
// §0926E2E-W1B：返回 error（序列化/原子写失败如实透出；旧写法只 log，全局回退分支的
// HTTP 保存路径同样"降级报成功"）。既有语句式调用点（cmd/测试/内部程序化入口）忽略
// 返回值在 Go 里合法，行为不变；HTTP 端点侧已逐个接错。
func (m *Manager) Save() error {
	wrapper := struct {
		Rules *Rules    `json:"rules"` // 全局规则配置段
		D1    *D1Config `json:"d1"`    // D1 事件匹配规则段
	}{}
	m.mu.RLock()
	wrapper.Rules = m.rules
	wrapper.D1 = m.d1
	data, err := json.MarshalIndent(wrapper, "", "  ")
	m.mu.RUnlock()
	if err != nil {
		log.Printf("[config] 序列化失败: %v", err)
		return fmt.Errorf("配置序列化失败: %w", err)
	}
	// §W3-c 统一原子写（fsync+唯一临时名）：config.json 由 quant 与 researchd 双进程写，
	// 固定 .tmp 名会互相踩踏；截断则全部账号配置回退默认。
	if err := fileutil.AtomicWrite(m.path, data, 0644); err != nil {
		log.Printf("[config] 写入失败: %v", err)
		return fmt.Errorf("配置文件写入失败: %w", err)
	}
	log.Printf("[config] 已保存配置文件: %s", m.path)
	return nil
}

// Watch §P1-6 配置热重载：轮询配置文件（默认 30s），内容变更（sha256 比对）时自动调用 Load()
// 重载全局 rules/d1，无需重启进程。ctx 取消即停止轮询。采用轮询而非 fsnotify 以避免引入额外依赖，
// 且对网络挂载/容器卷等 inotify 不可靠场景更稳健。
// English: P1-6 hot-reload — polls the config file (default 30s); on content change (sha256 compare)
// it reloads global rules/d1 without a restart. Polling avoids extra deps and works on volumes where
// inotify is unreliable. Stop on ctx cancellation.
func (m *Manager) Watch(ctx context.Context, interval time.Duration) {
	if m.path == "" {
		return // 无配置文件路径则无需监听
	}
	if interval <= 0 {
		interval = 30 * time.Second // 默认轮询周期 30s
	}
	last := m.checksum()
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return // 上下文取消即停止监听
			case <-ticker.C:
				cur := m.checksum()
				if cur == "" || cur == last {
					continue // 未变化或读取失败则跳过
				}
				last = cur
				m.Load() // 内容变更 → 热重载
			}
		}
	}()
}

// checksum 返回配置文件的 sha256（用于变更检测）；文件不可读时返回空串。
func (m *Manager) checksum() string {
	data, err := os.ReadFile(m.path)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return string(sum[:])
}

// LoadSchedulerConfig 从配置文件读取 rules.scheduler（供独立研究服务 quant-research 使用）。
// 只覆盖 JSON 中显式出现的字段，其余回退 DefaultSchedulerConfig；文件缺失/解析失败整体回退默认。
// 解析策略：先读 rules.data（数据源路由），再按 key 逐个解析 scheduler 段内的子对象。
// English: reads rules.scheduler from the config file (for the standalone quant-research service).
// Only fields explicitly present in JSON are applied; the rest fall back to DefaultSchedulerConfig;
// a missing/unparseable file returns defaults wholesale.
func LoadSchedulerConfig(path string) SchedulerConfig {
	def := DefaultSchedulerConfig()
	data, err := os.ReadFile(path)
	if err != nil {
		log.Printf("[scheduler] 读取配置 %s 失败(用默认): %v", path, err)
		return def
	}
	// wrapper 解析根对象：rules.scheduler 段留作原始 JSON 逐键覆盖，rules.data 段做数据源路由。
	var wrapper struct {
		Rules struct {
			Scheduler json.RawMessage `json:"scheduler"` // scheduler 段原文（延迟解析，保缺省字段不覆盖默认）
			Data      struct {
				PrimarySource   string  `json:"primary_source"`    // 研究取数主源：hithink | baostock
				ThsFactorsReady bool    `json:"ths_factors_ready"` // 复权因子对账门禁
				OptimizeEnabled *bool   `json:"optimize_enabled"`  // 夜间自动寻优开关（nil=未配置，不覆盖默认）
				HithinkQPS      float64 `json:"hithink_qps"`       // 同花顺源限流阈值（本段未消费，仅解析透传）
				// §514 盒端 K 线主源四键（rules.data 段；scheduler 段同名键是死键不解析）。
				KlineSource       string   `json:"kline_source"`
				KlineFallback     []string `json:"kline_fallback"`
				KlineRequireAudit *bool    `json:"kline_require_audit"`
				KlineSourceScope  string   `json:"kline_source_scope"`
			} `json:"data"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(data, &wrapper); err != nil {
		log.Printf("[scheduler] 解析配置 %s 失败(用默认): %v", path, err)
		return def
	}
	// 覆盖 data 段字段（仅显式出现的项生效）。
	if wrapper.Rules.Data.OptimizeEnabled != nil {
		def.OptimizeEnabled = *wrapper.Rules.Data.OptimizeEnabled
	}
	if wrapper.Rules.Data.PrimarySource != "" {
		def.PrimarySource = wrapper.Rules.Data.PrimarySource
	}
	def.ThsFactorsReady = wrapper.Rules.Data.ThsFactorsReady
	// §514：kline_* 四键（显式出现才覆盖默认；缺键保持出厂 kline_source="" / require_audit=true / scope="all"）。
	if strings.TrimSpace(wrapper.Rules.Data.KlineSource) != "" {
		def.KlineSource = strings.TrimSpace(wrapper.Rules.Data.KlineSource)
	}
	if len(wrapper.Rules.Data.KlineFallback) > 0 {
		def.KlineFallback = wrapper.Rules.Data.KlineFallback
	}
	if wrapper.Rules.Data.KlineRequireAudit != nil {
		def.KlineRequireAudit = *wrapper.Rules.Data.KlineRequireAudit
	}
	if strings.TrimSpace(wrapper.Rules.Data.KlineSourceScope) != "" {
		def.KlineSourceScope = strings.TrimSpace(wrapper.Rules.Data.KlineSourceScope)
	}
	// scheduler 段缺失/为 null 时直接返回默认值。
	raw := wrapper.Rules.Scheduler
	if len(raw) == 0 || string(raw) == "null" {
		return def
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		log.Printf("[scheduler] 解析 scheduler 段失败(用默认): %v", err)
		return def
	}
	// 逐项覆盖顶层 scheduler 字段与嵌套 nightly / dataload_during_trading 子段。
	out := def
	if v, ok := cfgBool(m, "enabled"); ok {
		out.Enabled = v
	}
	if v, ok := cfgBool(m, "optimize_enabled"); ok {
		out.OptimizeEnabled = v
	}
	// §MONEYFLOW-GATE（2026-11-28）：显式 false 是文档承诺的回滚出口，
	// 但本函数是逐键覆盖而非 json.Unmarshal——漏解析会让「关闸」永远不生效（缺键=开）。
	if v, ok := cfgBool(m, "moneyflow_gate_enabled"); ok {
		out.MoneyflowGateEnabled = &v
	}
	if v, ok := cfgStr(m, "research_bin"); ok && v != "" {
		out.ResearchBin = v
	}
	if v, ok := cfgStr(m, "dataload_bin"); ok && v != "" {
		out.DataloadBin = v
	}
	if v, ok := cfgStr(m, "db"); ok && v != "" {
		out.DB = v
	}
	if v, ok := cfgStr(m, "pyurl"); ok && v != "" {
		out.PyURL = v
	}
	if v, ok := cfgStr(m, "hithink_api_key"); ok {
		out.HithinkKey = v
	}
	if sub, ok := cfgObject(m, "nightly"); ok {
		if v, ok := cfgInt(sub, "start_hhmm"); ok {
			out.Nightly.StartHHMM = v
		}
		if v, ok := cfgInt(sub, "weekend_start_hhmm"); ok {
			out.Nightly.WeekendStartHHMM = v
		}
		if v, ok := cfgBool(sub, "abort_on_error"); ok {
			out.Nightly.AbortOnError = v
		}
		if v, ok := cfgBool(sub, "backtest_enabled"); ok {
			out.Nightly.BacktestEnabled = v
		}
		// §SIZING-EVO evo 步骤入链开关：JSON 显式值（含 false）必须覆盖默认（默认 true），
		// 否则配置里关不掉、测试夹具也关不掉。English: evo_enabled in the nightly block must
		// override the default (true) when explicitly set — including an explicit false.
		if v, ok := cfgBool(sub, "evo_enabled"); ok {
			out.Nightly.EvoEnabled = v
		}
		if v, ok := cfgInt(sub, "backtest_events"); ok {
			out.Nightly.BacktestEvents = v
		}
		if v, ok := cfgInt(sub, "research_rounds"); ok && v > 0 {
			out.Nightly.ResearchRounds = v
		}
		if v, ok := cfgStrs(sub, "steps"); ok && len(v) > 0 {
			out.Nightly.Steps = v
		}
		// §2026-09-05 多轮发现/护栏参数子块 rules.nightly.discover。
		// English: multi-round discovery + guardrail parameter block rules.nightly.discover.
		if dsub, ok := cfgObject(sub, "discover"); ok {
			applyDiscoverConfig(&out.Nightly.Discover, dsub)
		}
	}
	if sub, ok := cfgObject(m, "dataload_during_trading"); ok {
		if v, ok := cfgBool(sub, "enabled"); ok {
			out.DataloadDuringTrade.Enabled = v
		}
		if v, ok := cfgInt(sub, "interval_minutes"); ok {
			out.DataloadDuringTrade.IntervalMinutes = v
		}
	}
	// 单步超时（分钟）：此前漏解析导致配置值永远不生效、worker 恒走 90min 兜底，
	// discover_factors 全市场窗口在 90min 处被误杀（实录 #45/#66 两次超时）。
	if v, ok := cfgInt(m, "step_timeout_min"); ok {
		out.StepTimeoutMin = v
	}
	if v, ok := cfgInt(m, "trim_interval_min"); ok {
		out.TrimIntervalMin = v
	}
	// 内存总闸阈值（MB）：此前遗漏解析导致配置值永远不生效、恒走默认 400——
	// 服务器实际空闲可用内存仅几百 MB，400 兜底无法按需留足 quant 余量。
	if v, ok := cfgInt(m, "min_free_mem_mb"); ok {
		out.MinFreeMemMB = v
	}
	// §NIGHTCAP（2026-10-14）单条任务单夜占用上限（分钟）：同上，解析遗漏＝配置值永远不
	// 生效——这里必须与字段默认值（240，见 DefaultSchedulerConfig）分开写，等值由门禁 §117 锁。
	// English: per-task nightly occupancy cap (minutes) — parse here so the JSON key actually
	// takes effect; the built-in default lives in DefaultSchedulerConfig.
	if v, ok := cfgInt(m, "per_task_night_max_min"); ok {
		out.PerTaskNightMaxMin = v
	}
	if v, ok := cfgInt(m, "replay_throttle_ms"); ok {
		out.ReplayThrottleMs = v
	}
	// §BATCH-BT-PARALLEL（2026-11-29）：并发键必须逐键解析并硬钳 1..3——
	// 漏解析＝配置页能改、运行时不读的死键；不钳制＝小机上无限 goroutine 挤爆研究配额。
	if v, ok := cfgInt(m, "backtest_candidate_concurrency"); ok {
		if v < 1 {
			v = 1
		}
		if v > 3 {
			v = 3
		}
		out.BacktestCandidateConcurrency = v
	}
	return out
}

// cfgStr 返回字符串字段（非字符串或不存在时 ok=false）。
func cfgStr(m map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := m[key]
	if !ok {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// cfgBool 返回布尔字段（非布尔或不存在时 ok=false）。
func cfgBool(m map[string]json.RawMessage, key string) (bool, bool) {
	raw, ok := m[key]
	if !ok {
		return false, false
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		return false, false
	}
	return v, true
}

// cfgInt 返回整数字段（非整数或不存在时 ok=false）。
func cfgInt(m map[string]json.RawMessage, key string) (int, bool) {
	raw, ok := m[key]
	if !ok {
		return 0, false
	}
	var v int
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, false
	}
	return v, true
}

// cfgStrs 返回字符串数组字段（非数组或不存在时 ok=false）。
func cfgStrs(m map[string]json.RawMessage, key string) ([]string, bool) {
	raw, ok := m[key]
	if !ok {
		return nil, false
	}
	var v []string
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, false
	}
	return v, true
}

// cfgInts 返回整数数组字段（非数组或不存在时 ok=false）。
// English: reads an int-array field; ok=false when missing or not an int array.
func cfgInts(m map[string]json.RawMessage, key string) ([]int, bool) {
	raw, ok := m[key]
	if !ok {
		return nil, false
	}
	var v []int
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, false
	}
	return v, true
}

// cfgFloats 返回浮点数组字段（非数组或不存在时 ok=false）。
// English: reads a float-array field; ok=false when missing or not a float array.
func cfgFloats(m map[string]json.RawMessage, key string) ([]float64, bool) {
	raw, ok := m[key]
	if !ok {
		return nil, false
	}
	var v []float64
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, false
	}
	return v, true
}

// cfgFloat 返回浮点字段（非数值或不存在时 ok=false）。
func cfgFloat(m map[string]json.RawMessage, key string) (float64, bool) {
	raw, ok := m[key]
	if !ok {
		return 0, false
	}
	var v float64
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, false
	}
	return v, true
}

// applyDiscoverConfig 把 rules.nightly.discover 子块各字段覆盖到默认 DiscoverConfig。
// 仅显式出现的 JSON 键生效；负数/空数组跳过（保留默认）。
// English: overlays rules.nightly.discover onto the default DiscoverConfig; only explicitly
// present keys apply, empty/negative values keep factory defaults.
func applyDiscoverConfig(d *DiscoverConfig, m map[string]json.RawMessage) {
	if v, ok := cfgInts(m, "horizons"); ok && len(v) > 0 {
		d.Horizons = v
	}
	if v, ok := cfgInts(m, "start_windows"); ok && len(v) > 0 {
		d.StartWindows = v
	}
	if v, ok := cfgStrs(m, "metrics"); ok && len(v) > 0 {
		d.Metrics = v
	}
	if v, ok := cfgStrs(m, "factor_pools"); ok && len(v) > 0 {
		d.FactorPools = v
	}
	if v, ok := cfgInt(m, "top_n"); ok && v > 0 {
		d.TopN = v
	}
	if v, ok := cfgInt(m, "min_stocks"); ok && v > 0 {
		d.MinStocks = v
	}
	if v, ok := cfgInt(m, "max_factors"); ok && v > 0 {
		d.MaxFactors = v
	}
	if v, ok := cfgFloat(m, "split"); ok && v > 0 && v < 1 {
		d.Split = v
	}
	if v, ok := cfgFloat(m, "min_ir"); ok && v > 0 {
		d.MinIR = v
	}
	if v, ok := cfgInt(m, "min_days"); ok && v > 0 {
		d.MinDays = v
	}
	if v, ok := cfgFloat(m, "min_gen_t"); ok && v < 0 {
		d.MinGenT = v
	}
	if v, ok := cfgInt(m, "min_trigger"); ok && v > 0 {
		d.MinTrigger = v
	}
	if v, ok := cfgFloat(m, "min_excess"); ok {
		d.MinExcess = v
	}
	if v, ok := cfgInt(m, "min_limit_ups"); ok && v > 0 {
		d.MinLimitUps = v
	}
	if v, ok := cfgInt(m, "top_k"); ok && v > 0 {
		d.TopK = v
	}
	if v, ok := cfgInt(m, "max_per_day"); ok && v > 0 {
		d.MaxPerDay = v
	}
	if v, ok := cfgFloat(m, "guard_strong"); ok && v >= 0 {
		d.GuardStrong = v
	}
	if v, ok := cfgFloat(m, "guard_weak"); ok && v >= 0 {
		d.GuardWeak = v
	}
	if v, ok := cfgInt(m, "min_yr_sign"); ok {
		d.MinYrSign = v
	}
	if v, ok := cfgInt(m, "min_bt_events"); ok {
		d.MinBtEvents = v
	}
	if v, ok := cfgFloat(m, "dedup_jaccard"); ok && v > 0 && v <= 1 {
		d.DedupJaccard = v
	}
	if v, ok := cfgBool(m, "change_gate"); ok {
		d.ChangeGate = v
	}
	if v, ok := cfgInt(m, "staleness_days"); ok && v > 0 {
		d.StalenessDays = v
	}
	if v, ok := cfgFloat(m, "hysteresis"); ok && v >= 0 {
		d.Hysteresis = v
	}
	// §2026-12-07 十一键（缺省零值＝今天行为；只接受白名单值，未知值忽略而非猜）。
	// English: eleven 2026-12-07 knobs; unknown enum values are ignored rather than guessed.
	if v, ok := cfgStr(m, "availability_policy"); ok && (v == "strict" || v == "align") {
		d.AvailabilityPolicy = v
	}
	if v, ok := cfgStr(m, "wf_policy"); ok && (v == "legacy-split" || v == "rolling") {
		d.WFPolicy = v
	}
	if v, ok := cfgInt(m, "train_days"); ok && v > 0 {
		d.TrainDays = v
	}
	if v, ok := cfgInt(m, "test_days"); ok && v > 0 {
		d.TestDays = v
	}
	if v, ok := cfgInt(m, "step_days"); ok && v > 0 {
		d.StepDays = v
	}
	if v, ok := cfgInt(m, "purge_days"); ok && v >= 0 {
		d.PurgeDays = v
	}
	if v, ok := cfgInt(m, "embargo_days"); ok && v >= 0 {
		d.EmbargoDays = v
	}
	if v, ok := cfgStr(m, "sampler"); ok && (v == "grid" || v == "random" || v == "bayes") {
		d.Sampler = v
	}
	if v, ok := cfgFloat(m, "sampler_seed"); ok {
		d.SamplerSeed = int64(v)
	}
	if v, ok := cfgInt(m, "protect_new_days"); ok && v >= 0 {
		d.ProtectNewDays = v
	}
	if v, ok := cfgFloat(m, "fsa_max_freq"); ok && v >= 0 && v <= 1 {
		d.FSAMaxFreq = v
	}
	if v, ok := cfgBool(m, "vag_llm"); ok {
		d.VagLLM = v
	}
	// §COMBO-SEARCH 跨批次去重精确口径（配置面，缺省 false＝老口径）。English: exact-only cross-batch dedup.
	if v, ok := cfgBool(m, "dedup_crossbatch_exact"); ok {
		d.DedupCrossBatchExact = v
	}
	if v, ok := cfgInt(m, "sched_health_max_stale_days"); ok && v > 0 {
		d.SchedHealthMaxStaleDays = v
	}
}

// cfgObject 返回子对象字段的 map（不存在或非对象时 ok=false）。
func cfgObject(m map[string]json.RawMessage, key string) (map[string]json.RawMessage, bool) {
	raw, ok := m[key]
	if !ok {
		return nil, false
	}
	var sub map[string]json.RawMessage
	if err := json.Unmarshal(raw, &sub); err != nil {
		return nil, false
	}
	return sub, true
}

// CalendarEvent 宏观日历事件条目。
// （CalendarEvent is an entry of a macro-calendar event.）
type CalendarEvent struct {
	// 事件日期（YYYY-MM-DD）
	Date string `json:"date"`
	// 事件标题
	Title string `json:"title"`
	// 影响程度（high/medium/low）
	Impact string `json:"impact"`
	// 提前提醒天数
	DaysAdvance int `json:"days_advance"`
}

// CalendarConfig 宏观日历配置。
// （CalendarConfig is the macro-calendar configuration.）
type CalendarConfig struct {
	// 是否启用日历告警
	Enabled bool `json:"enabled"`
	// 事件列表
	Events []CalendarEvent `json:"events"`
}

// DefaultRules 默认交易规则实例（未初始化字段为零值）。
// （DefaultRules is the default trading-rules instance; unset fields retain zero values.）
var DefaultRules = &Rules{
	Strategy: defaultStrategyConfig(),
	Position: PositionConfig{
		AutoTrackSignals:  true,
		ATREnabled:        true,
		ATRStopMult:       2.5,
		DailyDropAlertPct: 5,
	},
	Scheduler:  DefaultSchedulerConfig(),
	Paper:      PaperConfig{Enabled: false, FixedAmount: 10000, MaxPositions: 10, InitialCapital: 100000, Discipline: DefaultDisciplineConfig()},
	QMT:        DefaultQMTConfig(),
	Runtime:    RuntimeConfig{TrimAfterHours: true, TrimIntervalMin: 15, ReviewMaxStocks: 24},
	GoldSignal: GoldSignalConfig{TakeProfitPct: 8.0},
}

// DefaultDisciplineConfig 统一止盈止损纪律的出厂默认（可后台配置覆盖）：
// 止损-7 / **固定止盈关闭（0）** / 移动回撤-7 / **深破关闭（0）** / 低置信买入确认5min /
// 高置信观察30s / 止损止盈结算窗15min / 移动止盈洗盘过滤30min / 探针5s / 高置信阈值85 /
// 延持上限2次。
//
// 2026-12-01 owner 裁决（§SELL-LEG-GUARD）：止损清仓点 6→7、止损减半点 3→4、
// 止盈回撤清仓点 6→7（MaxPullbackPct）。单调性必须保持 4 < 7：减半点永远早于清仓点，
// 否则 sellParamsOf 会把该档置 0（半平/全平不许落在同一价位）。
//
// 2026-12-10 owner 裁决（§14.1 取消固定止盈）：TakeProfitPct 15→**0**，语义改成
// 「0/负值＝关闭固定止盈点」，今后止盈唯一触发是**峰值回撤**（MaxPullbackPct / 载体
// tp_trail_*_retr_pct）。三处消费点（sell.go::sellParamsOf、discipline.go::probeDiscipline、
// anchor_shadow.go）都必须把 0 读成「关闭」，**不许**再回落 15——否则写 0 仍是 15，止盈点照旧。
func DefaultDisciplineConfig() DisciplineConfig {
	return DisciplineConfig{
		StopLossPct:       7,
		ReducePct:         4,
		TakeProfitPct:     0, // 0＝关闭固定止盈点；止盈只走峰值回撤（§14.1）
		MaxPullbackPct:    7,
		DeepStopMult:      0, // §CLOUD-BOX-UNIFY ITEM-8：深破腿取消（0＝这条线不存在，不回落 2）
		BuyConfirmMin:     5,
		BuyConfirmHighSec: 30,
		ExitConfirmMin:    15,
		// §CLOUD-BOX-UNIFY ITEM-1（owner 2026-12-10）：移动止盈的抗插针观察窗 45→30 分钟。
		// 云端「最多观察 30 分钟」与盒子的 `sell_confirm_window_cap_min=30` 同为一条上限：
		// 插针后价格回抽不再让移动止盈无限等待。ExitConfirmMin=15 天然 < 30，符合上限。
		TrailConfirmMin:   30,
		ProbeSec:          5,
		HighConfThreshold: 85,
		// §SELLPOINT-UNIFY 边界⑥：延持信号默认一个打分周期（5min）内有效
		SellSignalMaxAgeSec: 300,
		// 延持次数上限（owner 2026-10-12 裁决，000063 事故）：默认最多延持 2 次
		// §SELL-LEG-GUARD D-8：本键已退役（保留解析、不再参与判定），判定改由下面六枚位移键承担。
		MaxExtends: 2,
		// §SELL-LEG-GUARD D-7（owner 2026-12-01 裁决）：信号位移出厂值
		// tp=3 / sl=1 / reduce=1 / pb=1、清仓单独封顶 1 个点、总量上限 3 个点。
		// 做多 ⇒ 18/8/5/8；无信号 ⇒ 15/7/4/7；做空 ⇒ 12/6/3/6。
		SigShiftTPPts:           3,
		SigShiftSLPts:           1,
		SigShiftReducePts:       1,
		SigShiftPBPts:           1,
		SigShiftSLCapPts:        1.0,
		SigShiftMaxPts:          3,
		SigShiftSignalMaxAgeSec: 0, // 0＝复用 SellSignalMaxAgeSec
	}
}

// EffectiveMinBuyPrice 最低买入价闸的生效读数（单点收敛，engine 下单路径只吃这里）：
// >0=闸开（返回值即阈值）；0=关闭（负数显式关闭 或 未配置且默认也被关）。缺省 5 元。
// 为什么 0 兜默认而不是当"未配置"旁路：存量账号规则快照（DB 里的 per-user rules JSON）
// 没有该键，typed-unmarshal 得 0——若 0 语义为"关"，发版即静默放行全部低价杂毛股，
// 正是"有代码无生效"的事故家族。
// English: effective min-buy-price floor (>0 = gate on; 0 = off). Zero falls back to the
// factory default 5 because legacy per-account rule snapshots lack the key — treating 0 as
// "off" would silently disable the gate on deploy.
func (c QMTConfig) EffectiveMinBuyPrice() float64 {
	switch {
	case c.MinBuyPrice > 0:
		return c.MinBuyPrice
	case c.MinBuyPrice < 0:
		return 0 // 显式负数=关闭本闸
	}
	return 5
}

// EffectiveMinOrderAmount 单笔买入最低成交额闸的生效读数（单点收敛）：>0=闸开；0=关闭。
// 缺省 **10000 元**（owner 2026-10-27：「不满 1 万的小单碎单」正是要拒的形状）。
// **本闸对加仓同样生效**（owner 同一裁决：闸不豁免加仓，小额一律由 T 腿承担）。
// 判据口径=股价×**最终**买入股数（现金降档之后核算），与 owner 原话「成交额=股价*手数」一致。
// English: effective per-order minimum notional floor (>0 = gate on; 0 = off; default 5000).
// Notional = price × FINAL lot count (checked after the cash downgrade), matching the owner's
// definition 成交额=股价*手数.
func (c QMTConfig) EffectiveMinOrderAmount() float64 {
	switch {
	case c.MinOrderAmount > 0:
		return c.MinOrderAmount
	case c.MinOrderAmount < 0:
		return 0
	}
	return 10000
}

// EffectiveEntryPullbackMaxGapPct 回踩让价上限的生效读数（%）：>0=最多比现价低这么多；
// 0=出厂默认 1.0；负数=显式取消上限（等同恢复 10-26 的事故形态，只允许显式写）。
// 为什么必须有这个数：回踩目标锚在 VWAP 上，而 VWAP 可能离现价很远；没有上限时委托价
// 会落在"永远不可能成交"的位置——那正是 2026-10-26 14:06–14:10 整批已撤的成因。
// English: effective max pullback distance below the current price (default 1.0%; negative = no cap).
func (c QMTConfig) EffectiveEntryPullbackMaxGapPct() float64 {
	switch {
	case c.EntryPullbackMaxGapPct > 0:
		return c.EntryPullbackMaxGapPct
	case c.EntryPullbackMaxGapPct < 0:
		return 0 // 显式取消上限（0 在调用侧表示"不设下限价"，见 autoPlaceScaled）
	}
	return 1.0
}

// EffectiveEntryTimeoutSec 回踩单超时秒数：>0 用它；0=出厂默认 120；负数=沿用 cancel_stale_sec 旧闭环。
// English: pullback order timeout (default 120s; negative = fall back to cancel_stale_sec).
func (c QMTConfig) EffectiveEntryTimeoutSec() int {
	switch {
	case c.EntryTimeoutSec > 0:
		return c.EntryTimeoutSec
	case c.EntryTimeoutSec < 0:
		return 0
	}
	return 120
}

// DefaultStrategyConfig 打出四战法的**出厂**策略参数（只读）。
//
// 为什么加这一处（2026-11-05）：载体（QMT 内置策略 / 本地执行器）要烘的阈值里有一族是
// 账号级策略配置（dragon 的 F1~F4 权重、double_bump 的放量倍数与三维权重），它们没有
// "包内常量"这个主人——真源就是这里的出厂表。导出工具因此必须能**在没有 Manager、
// 不读任何配置文件**的情况下拿到这张表，否则它只能人手抄一份，而抄的那份没有主人。
// 本函数只转调既有的 defaultStrategyConfig，不定义任何一个数。
// English: read-only accessor for the factory strategy table; the carrier exporter reads
// factory defaults through it instead of copying numbers.
func DefaultStrategyConfig() StrategyConfig { return defaultStrategyConfig() }

// defaultStrategyConfig 四战法出厂默认参数（可在前端 Settings 调整并持久化）。
// Dragon 权重为 e2e 验证过的 F1~F4 组合；DoubleBump 权重用于总分构成（Volume/Position/MA）。
// （defaultStrategyConfig returns the factory-default parameters for the four strategies, tunable
// and persistable from the frontend Settings. Dragon weights are the e2e-verified F1-F4 combo.）
func defaultStrategyConfig() StrategyConfig {
	return StrategyConfig{
		Dragon: DragonConfig{
			F1SealWeight:           0.30,
			F2ResonanceWeight:      0.25,
			F3PremiumWeight:        0.20,
			F4RsWeight:             0.25,
			PullbackMaxPct:         0.05,
			BreakerSellHalfPct:     0.08,
			BreakerSellAllPct:      0.12,
			BuyPullbackSellHalfPct: 0.05,
			BuyPullbackSellAllPct:  0.08,
			BuyDayCloseBelow:       0.03,
			NextOpenIfBelow:        0.05,
			TakeProfitPct:          10,
		},
		DoubleBump: DoubleBumpConfig{
			FirstBreakVolumeMultiple:  1.5,
			SecondBreakVolumeMultiple: 1.5,
			AdjustVolRatioMax:         3,
			AdjustDaysOverflow:        6,
			MinChangePct:              0,
			PositionWeight:            0.3,
			MAWeight:                  0.3,
			VolumeWeight:              0.4,
		},
		NShape: NShapeConfig{
			NPatternScoreThreshold: 60,
			HardStopLoss:           0.08,
			// §NSHAPE-LIVE-D1（2026-12-26）：云端出厂与载体 knobs.go 同值（D1 四态 + 中性态条件阈值）；
			// D1Calibration 与 D1Semantics 正交，保持 false。
			D1Semantics:   1,
			D1ZeroNeutral: true,
			ThresholdZero: 50.0,
		},
		DragonReturn: DragonReturnConfig{
			StopLossPct:       0.05,
			TakeProfitPct:     0.25,
			MaxHoldDays:       8,
			Target1Multiplier: 1.0,
			Target2Multiplier: 1.25,
			TrailingDrawback:  0.08,
		},
		Momentum: MomentumConfig{
			VolumePriceWeight:   40,
			MACDWeight:          30,
			TrendWeight:         30,
			SignalThreshold:     60,
			BuySignalThreshold:  75,   // 动量买入阈值：≥75 发 buy 进模拟盘动量池（§动量入模拟盘）
			MomentumGateEnabled: true, // 动量"提升才提醒"默认开启
			MomentumDeltaTol:    5,
		},
	}
}
