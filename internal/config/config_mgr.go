package config

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sync"
	"time"
)

// KVStore 配置持久化抽象：按 userID 读写任意 key-value。
// 由 auth.Manager 实现（其 auth.json 已支持 per-user 配置项），使 config.Manager
// 可为每个账号保存独立的 Rules/D1 快照，实现多账号多配置。
// （KVStore abstracts per-user key-value persistence, implemented by auth.Manager so that
// config.Manager can keep an independent Rules/D1 snapshot per account.）
type KVStore interface {
	// SetConfig 写入某账号指定 key 的配置值。
	SetConfig(userID, key, value string) error
	// GetConfig 读取某账号指定 key 的配置值（不存在时 ok=false）。
	GetConfig(userID, key string) (string, bool)
}

// perUserKey 每账号配置在 KVStore 中的键。
// （perUserKey is the KVStore key holding a per-account config snapshot.）
const perUserKey = "quant_config_json_v1"

// perUserD1Key 每账号 D1 规则在 KVStore 中的键。
// （perUserD1Key is the KVStore key holding a per-account D1 rules snapshot.）
const perUserD1Key = "quant_config_d1_v1"

// perUserLongShortKey 每账号做多/做空开关在 KVStore 中的键。
// （perUserLongShortKey is the KVStore key holding a per-account long/short toggle snapshot.）
const perUserLongShortKey = "quant_config_longshort_v1"

// perUserSizingKey §A0（2026-10-22）账号级仓位配置专用键。
// 只存 SizingConfig 原始值，不写完整 Rules，避免把该账号其余配置一并冻结。
// English: §A0 account-scoped sizing config key — stores SizingConfig only, never a full Rules
// snapshot, so saving sizing cannot freeze the account's other config sections.
const perUserSizingKey = "quant_config_sizing_v1"

// LongShortConfig 每账号做多/做空开关状态。
// （LongShortConfig holds the per-account long/short toggle state.）
type LongShortConfig struct {
	// 做多开关（默认开）
	LongEnabled bool `json:"long_enabled"`
	// 做空开关（默认关）
	ShortEnabled bool `json:"short_enabled"`
}

// Manager 配置管理器，负责 JSON 配置文件的加载、保存和查询。
// 全局默认配置来自文件；每个账号可在 KVStore 中保存独立覆盖（多账号多配置）。
// （Manager is the config manager responsible for loading, saving and querying the JSON config file.
// Global defaults come from the file; each account may store its own override in the KVStore.）
type Manager struct {
	// §0925EVE-D1（2026-09-25 晚批）：Rules/D1 由导出字段转私有（rules/d1），指针的发布
	// （Load 热重载 / SetD1Config 族整体替换）与读取统一收进 m.mu 保护的访问器
	// （Get / GetD1Config / GetRulesFor 等）。旧写法下 Watch 后台协程调 Load() 无锁裸重赋值
	// m.Rules、m.D1 指针、读方（打分循环、HTTP handler、cmd 装配）同样无锁取值，是锤实的
	// data race——§CFGSMASH 那轮修的是 Strategy 族热更通道，Load/Watch 这条没进扫描面。
	// 锁口径沿用 §CFGSMASH 既有约定：m.mu 只保护**指针替换与结构体读写**；跨 goroutine
	// 长期持有活体指针再逐字段读的通道，热字段一律走拷贝式 getter（GetStrategyConfig 等）。
	// English: rules/d1 are now unexported and every pointer publish/read goes through
	// m.mu-protected accessors, closing the Watch(Load) vs readers data race.
	rules *Rules
	// D1 事件匹配规则
	d1    *D1Config
	path  string       // 配置文件路径（全局默认）
	mu    sync.RWMutex // 保护 store/规则指针的读写锁
	store KVStore      // per-user 配置存储（可为 nil，表示不支持账号级隔离）
	// operatorID 运营数据归属账号（管理员）ID。所有运营数据（量化/模拟盘/看板/告警/LLM）
	// 统一归属该账号，后端按角色做访问控制：管理员可读写，子账号仅可读公开部分。
	// 由 main 在启动后注入 auth.AdminID()。为空时回退到调用方传入的 userID（兼容旧路径）。
	operatorID string
}

// cloneDefaultRules 给每个 Manager 一份**独立**的出厂规则实例。
// §DEFECT-CLONE（2026-10-21 §N6-RISK 测试批锤出）：此前 NewManager 直接把进程级全局
// `DefaultRules` 指针存进实例，而全部 setter 都是 `m.rules.<段> = next` 这种**字段重绑**
// （strategy/llm/qmt/scheduler/notify/enhance/sizing 共 10 处）——配置文件不存在时 Load()
// 会原样保留这个别名指针，于是第一次配置写就把"出厂默认表"本身改掉了：同进程里后建的
// Manager 会把自己的起点认成"别人刚写的值"，测试串跑时前一条用例写 Red 权重 0.25、后一条
// 用例读到的"默认"就变成 0.25（单跑各自绿、串跑必红＝跨实例状态泄漏的指纹）。
// 浅拷贝足够：全仓没有任何就地改写 rules 内层 map/slice 的写法（已核），字段重绑只动
// 实例自己那份结构体。
// English: each Manager now owns a private copy of the factory rules. The old code aliased the
// process-global DefaultRules pointer, so the first write on a fresh install mutated the factory
// defaults themselves and leaked state into every later manager in the same process.
func cloneDefaultRules() *Rules {
	cp := *DefaultRules
	return &cp
}

// NewManager 创建配置管理器，加载指定路径的 JSON 配置文件。
// （NewManager creates a config manager and loads the JSON config from the given path.）
func NewManager(path string) *Manager {
	m := &Manager{
		rules: cloneDefaultRules(),
		d1:    &D1Config{},
		path:  path,
	}
	normalizeD1(m.d1)
	m.Load()
	normalizeD1(m.d1)
	return m
}

// NewManagerWithRules 以调用方给定的全局规则快照构造 Manager（D1 用出厂默认）。
// §0925EVE-D1：rules/d1 转私有后，测试与程序化装配不再直接构造 config.Manager{Rules:...}
// 字面量，统一经本构造函数注入快照，保证读侧只有一个口径（Get/GetD1Config）。
// English: builds a Manager from a caller-supplied global rules snapshot — the sanctioned
// programmatic/test constructor now that the fields are unexported.
func NewManagerWithRules(rules *Rules) *Manager {
	if rules == nil {
		rules = cloneDefaultRules()
	}
	d1 := &D1Config{}
	normalizeD1(d1) // 与 NewManager 同口径：空 D1 补出厂规则集
	return &Manager{rules: rules, d1: d1}
}

// SetStore 注入 per-user 配置存储（auth.Manager）。
// （SetStore injects the per-user config store, i.e. the auth.Manager.）
func (m *Manager) SetStore(s KVStore) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.store = s
}

// SetOperatorID 设置运营数据归属账号（管理员）ID。注入后，量化/模拟盘等运营配置统一
// 归属该账号，后端按角色鉴权：管理员可读写，子账号按权限仅可读公开部分。
// （SetOperatorID sets the operator (admin) account that owns all operational data.）
func (m *Manager) SetOperatorID(id string) {
	m.mu.Lock()
	m.operatorID = id
	m.mu.Unlock()
}

// OperatorID 返回运营数据归属账号 ID（main 在装配期注入；空串表示未注入）。
func (m *Manager) OperatorID() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.operatorID
}

// ownerOf 返回运营数据归属账号：已注入 operatorID 时优先，否则回退到调用方传入的 userID。
// 这是“运营数据系统级共享、后端按角色鉴权”的核心：所有账号看到的量化/模拟盘/看板/告警/LLM
// 都是同一份（归属管理员），前端只负责展示，权限由后端在接口层判定。
// （ownerOf resolves the operational-data owner: injected operatorID first, else the caller's userID.）
func (m *Manager) ownerOf(userID string) string {
	if m.operatorID != "" {
		return m.operatorID
	}
	return userID
}

// userRules 返回指定账号的规则快照；未配置账号级覆盖时回退全局 Rules。
// 快照来自 KVStore 中的 JSON，反序列化为副本，避免污染全局。
// （userRules returns the rules snapshot for a user, falling back to global Rules when
// the account has no override; the snapshot is a deserialized copy.）
// userRules 返回账号级规则快照（账号级覆盖优先，否则返回全局配置的堆副本）。
// 关键不变量：
//  1. 始终返回堆分配的 *Rules，避免调用方通过 &userRules(userID).X 取到悬垂指针（此前反序列化分支返回局部变量地址，属未定义行为）。
//  2. 无账号级覆盖时返回全局 m.Rules 的副本而非其地址，避免 SetXxxConfigFor 改账号级配置时副作用改写全局（§全局指针副作用）。
//
// English: returns the account's rules snapshot (per-user override first, else a heap copy of global).
// Invariants: (1) always heap-allocated so &userRules(userID).X is never dangling; (2) when there is no
// per-user override we return a COPY of global (not its address) so account-scoped setters never mutate the
// global rules as a side effect.
// storedUserRules 读取账号自身已持久化的规则快照（不含回退）；无覆盖或解析失败返回 (nil,false)。
// §2026-09-07 多账号实盘：供 GetQMTConfigFor 等区分「账号自身覆盖」与「回退」，实现逐账号实盘配置。
// English: reads an account's own persisted rules snapshot without fallbacks — lets per-account
// readers (e.g. QMT config) tell "account override exists" apart from "fall back".
func (m *Manager) storedUserRules(userID string) (*Rules, bool) {
	if m.store == nil || userID == "" {
		return nil, false
	}
	m.mu.RLock()
	raw, ok := m.store.GetConfig(userID, perUserKey)
	m.mu.RUnlock()
	if !ok || raw == "" {
		return nil, false
	}
	r := new(Rules)
	if err := json.Unmarshal([]byte(raw), r); err != nil {
		log.Printf("[config] 账号 %s 配置反序列化失败, 回退全局: %v", userID, err)
		return nil, false
	}
	return r, true
}

// userRules 返回指定账号的规则快照（账号级覆盖优先，否则回退系统级键/全局副本）。
func (m *Manager) userRules(userID string) *Rules {
	if m.store == nil || userID == "" {
		return m.Get()
	}
	if r, ok := m.storedUserRules(userID); ok {
		return r
	}
	// §7.5.1 owner 2026-12-16 补充：账号级配置缺省统一对齐 admin（运营账号）当前生效值。
	// 本账号未落过账号级配置时，先取 admin stored 作为模板基线，再退历史系统级/全局。
	if oid := m.ownerOf(userID); oid != "" && oid != userID {
		if r, ok := m.storedUserRules(oid); ok {
			return r
		}
	}
	// §回退系统级覆盖：历史版本曾把账号级配置写到 userID="" 的键下。
	// 若本账号无独立覆盖，则回退到系统级键，避免配置在重启/重载后“丢失”
	// （表现为开关被自动关闭）。这属于兼容回退，不影响正常账号级覆盖优先级。
	// English: fall back to the system-level (empty userID) override so legacy
	// configs written under "" are still honored and survive restarts.
	if r, ok := m.storedUserRules(""); ok {
		return r
	}
	cp := new(Rules)
	m.mu.RLock() // §0925EVE-D1：拷贝全局快照须在 RLock 内，与 Load 的指针发布配对
	*cp = *m.rules
	m.mu.RUnlock()
	return cp
}

// setConfigVerifiedLocked §0926E2E-W1B（2026-09-26 全量审计批，owner 令按推荐执行）：
// 账号级 KV 持久化的**统一自证出口**——SetConfig 写完立刻 GetConfig 复读并逐字节比对，
// 写失败或复读不匹配一律返回 error。背景：旧 saveUserRules/SetD1/SetLongShort 三处都是
// "SetConfig 出错只 log 照回 200"，前端显示"已保存"、磁盘没落——正是 §ROBUST 明令消灭的
// "降级报成功"家族；口径仿 §0926ROT 写后复读自证。
// 锁纪律：调用方必须已持有 m.mu 写锁（SetConfig/GetConfig 都走 store 自身互斥，
// 且经 m.mu 与读路径 RLock 互斥；本函数绝不再取 m.mu，防自死锁）。
// English: single verified-write exit for per-user KV persistence — re-read and
// byte-compare right after SetConfig; any mismatch is an error (killing the
// "swallow failure, still answer 200" family). Caller must already hold m.mu.
func (m *Manager) setConfigVerifiedLocked(userID, key string, data []byte) error {
	if err := m.store.SetConfig(userID, key, string(data)); err != nil {
		return fmt.Errorf("持久化失败: %w", err)
	}
	raw, ok := m.store.GetConfig(userID, key)
	if !ok {
		return fmt.Errorf("写后复读缺失该键（key=%s）", key)
	}
	if raw != string(data) {
		return fmt.Errorf("写后复读与写入不一致（key=%s，写入 %d 字节/复读 %d 字节）", key, len(data), len(raw))
	}
	return nil
}

// saveUserRules 将账号规则快照持久化到 KVStore，并做写后复读自证（§0926E2E-W1B 起返回 error：
// 序列化失败/落库失败/复读不匹配都不再吞错，调用方必须把失败如实透出到 HTTP 500）。
// （saveUserRules persists an account's rules snapshot to the KVStore with read-back verification;
// since §0926E2E-W1B it returns error instead of logging-and-forgetting.）
func (m *Manager) saveUserRules(userID string, r *Rules) error {
	if m.store == nil || userID == "" {
		return nil
	}
	data, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("账号 %s 配置序列化失败: %w", userID, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.setConfigVerifiedLocked(userID, perUserKey, data); err != nil {
		return fmt.Errorf("账号 %s 配置%w", userID, err)
	}
	return nil
}

// AccountKVRaw 返回账号级 KV 里某个配置键的**原始字节**与其是否存在
// （§0929CFG-HIST：账号级配置的写前快照/字段级 diff 必须拿原始文档，不能拿反序列化再
// 序列化过的副本——那样"快照"与"当前值"会因字段顺序/缺省省略而产生一堆假差异行）。
// English: raw bytes of one account-level KV config document (for snapshot/diff), so the two
// compared sides are byte-homomorphic rather than re-serialized copies.
func (m *Manager) AccountKVRaw(userID, key string) ([]byte, bool) {
	if m.store == nil || userID == "" || key == "" {
		return nil, false
	}
	m.mu.RLock()
	raw, ok := m.store.GetConfig(userID, key)
	m.mu.RUnlock()
	if !ok || raw == "" {
		return nil, false
	}
	return []byte(raw), true
}

// SetAccountKVRaw 原样写入账号级某个配置键（回滚恢复专用），带写后复读自证。
// 与 saveUserRules / SetD1ConfigFor 的区别只在"不再序列化"：回滚必须把快照字节原样放回，
// 否则回滚本身就成了一次改写。写失败/复读不匹配一律返回 error 透出（同 §0926E2E-W1B 口径）。
// English: writes exact bytes into one account KV slot with read-back verification — used by
// rollback, where re-serializing would itself be a mutation.
func (m *Manager) SetAccountKVRaw(userID, key string, data []byte) error {
	if m.store == nil {
		return fmt.Errorf("账号级配置存储不可用")
	}
	if userID == "" || key == "" {
		return fmt.Errorf("需要账号与配置键")
	}
	// 先验 JSON 合法：回滚载荷来自磁盘，坏文件不该把该键整键写坏
	// （读侧解析失败会静默回退全局，用户看到的是"回滚没生效"而不是"回滚失败"）。
	var probe any
	if err := json.Unmarshal(data, &probe); err != nil {
		return fmt.Errorf("快照内容不是合法 JSON: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.setConfigVerifiedLocked(userID, key, data); err != nil {
		return fmt.Errorf("账号 %s 配置键 %s 回滚%w", userID, key, err)
	}
	return nil
}

// Get 返回当前全局规则配置指针。
// §0925EVE-D1：本方法是 rules 指针的**唯一全局读口径**（原导出字段 Rules 转私有），
// RLock 只保证「取到的指针」与 Watch/Load 的指针发布无竞态；返回的仍是活体指针，
// 跨 goroutine 逐字段读热更新敏感字段请继续走 §CFGSMASH 的拷贝式 getter。
// English: the single accessor for the global rules pointer, read under RLock so it can
// never race with hot-reload publication.
func (m *Manager) Get() *Rules {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.rules
}

// GetRulesFor 返回指定账号的交易规则快照（账号级覆盖优先，否则全局）。
// English: returns the trading-rules snapshot for a user (per-user override first, else global).
func (m *Manager) GetRulesFor(userID string) *Rules {
	if m.store == nil || userID == "" {
		return m.Get() // §0925EVE-D1：统一走加锁访问器，不再裸读字段
	}
	return m.userRules(userID)
}

// GetStrategyConfigFor 返回运营数据归属账号（管理员）的策略参数（运营配置系统级共享）。
// §N-4/§CFGSMASH-concurrency（2026-09-22 傍晚批）：与 GetStrategyConfig 同口径，返回**快照
// 拷贝的指针**而非内部活体——store 未注入时 userRules 直接回别名 m.Rules，旧写法等于把全局
// Rules.Strategy 的活体指针交给打分循环跨 goroutine 持有。拷贝语义钉死在方法上，调用方零改动。
// English: per-owner strategy config, returned as a pointer to a snapshot COPY (never the live
// internal field) so long-held pointers cannot race the config writers.
func (m *Manager) GetStrategyConfigFor(userID string) *StrategyConfig {
	r := m.userRules(m.ownerOf(userID))
	cp := r.Strategy
	return &cp
}

// SetStrategyConfigFor 更新运营数据归属账号（管理员）的策略参数并持久化（系统级共享）。
// §CFGSMASH-concurrency：无 store 的 fallback 分支旧实现裸写 m.Rules.Strategy 不持 m.mu
// （三轮补强锤实的不对称锁遗漏），现补锁 + 统一盖 §中-6 版本戳。HTTP 管理端整份 POST 的
// 全量替换语义暂保留（见 N-4 报告的同族漏网清单），但不再是无锁裸写。
// English: per-owner full-replace writer; the no-store fallback branch now takes m.mu (it was an
// unguarded cross-goroutine write) and stamps the mid-6 version.
// §0926E2E-W1B：返回 error（持久化失败如实透出，HTTP 端点据此回 500）。
func (m *Manager) SetStrategyConfigFor(userID string, cfg *StrategyConfig) error {
	if cfg == nil {
		return fmt.Errorf("策略配置为空，未保存")
	}
	oid := m.ownerOf(userID)
	next := *cfg
	next.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano) // §中-6 任何服务端写入都推进版本
	if m.store == nil || oid == "" {
		m.mu.Lock()
		m.rules.Strategy = next
		m.mu.Unlock()
		return m.Save()
	}
	r := m.userRules(oid)
	r.Strategy = next
	return m.saveUserRules(oid, r)
}

// SetSchedulerHithinkKey §PRECALC（2026-11-11 owner）／§HITHINK-WIRING（2026-11-13 owner 修复）：
// 把同花顺 API key 落进运营归属账号的 per-user 调度配置（前台 admin 可见可改，回显走这里），
// **同时**同步进全局调度配置（config.json 顶层 rules.scheduler.hithink_api_key）并落盘。
// 为什么必须双写：worker 拉起 hithink-sync 子进程注入凭据走的是**全局**字段
// （worker.go:1379 的 cfg.HithinkKey 来自全局 rules.scheduler），旧实现只写 per-user 会令
// ① THS 扒取实际拿不到 key（ths_* 数据回补失效）；② per-user 值未落盘到全局 config.json，
// 进程重启即丢、需重存。运营归属账号（owner）的 key 即平台级 key，双写语义一致。
// researchd 30s tick 重读 config.json 热生效。English: dual-write (per-user + global) so the
// scheduler's hithink-sync injection source is actually populated.
func (m *Manager) SetSchedulerHithinkKey(userID, key string) error {
	oid := m.ownerOf(userID)
	r := m.userRules(oid)
	r.Scheduler.HithinkKey = key
	if err := m.saveUserRules(oid, r); err != nil {
		return err
	}
	// 同步进全局调度配置（hithink_sync 注入凭据的唯一来源），并原子落盘 config.json。
	m.mu.Lock()
	m.rules.Scheduler.HithinkKey = key
	m.mu.Unlock()
	if err := m.Save(); err != nil {
		return err
	}
	// §HITHINK-KEY-SINGLE（owner 2026-11-20）：主进程内的 data.NewHithinkClient() 只读环境变量，
	// 所以「保存即生效」还必须把新 key 写进进程环境——否则要重启 quant 才能让行情第一顺位/
	// 涨停池/资金流快照用上新 key（用户视角就是"配了没用"）。空值表示撤销：一并清掉环境变量，
	// 免得撤销后旧 key 仍被主进程持有。
	// ⚠️ 字符串必须与 data.HithinkAPIKeyEnv 同值（config 不 import data，避免包循环；门禁有锁）。
	if key == "" {
		_ = os.Unsetenv("HITHINK_FINANCE_API_KEY")
	} else {
		_ = os.Setenv("HITHINK_FINANCE_API_KEY", key)
	}
	return nil
}

// GetSchedulerHithinkKey 返回运营归属账号配置的同花顺 key（空串=未配置）。
func (m *Manager) GetSchedulerHithinkKey(userID string) string {
	return m.userRules(m.ownerOf(userID)).Scheduler.HithinkKey
}

// GetLLMConfigFor 返回运营数据归属账号（管理员）的 LLM 配置（运营配置系统级共享）。
//
// §警告 返回的是**内部结构的指针**，不是拷贝：调用方必须**立即取值拷贝**再使用，
// 更不能通过它写字段（那样会绕过持久化，只在内存里生效，进程重启即丢）。
// 需要改配置一律走 SetLLMConfigFor（传值拷贝进去）。
// English: returns a pointer INTO the live config — copy the value out immediately and never
// mutate through it; all writes must go through SetLLMConfigFor.
func (m *Manager) GetLLMConfigFor(userID string) *LLMConfig {
	return &m.userRules(m.ownerOf(userID)).LLM
}

// ConfigOwnerID 返回该账号的运营数据归属账号：所有账号的 LLM / 量化 / 看板配置都写入
// 归属账号名下（见 ownerOf）。管理端在改某个账号的 LLM 配置前必须据此判断"这次写入到底
// 会不会改变全局运行时配置"——归属账号就是运营账号时，它与设置页改的是同一份配置，
// 就必须走同一套「探测 → 热切换 → 落库」，否则会出现"管理端改了不生效"的第二个入口。
// English: resolves which account actually owns the config; used by the admin endpoint to tell
// whether a write touches the global runtime LLM config (and therefore must hot-apply too).
func (m *Manager) ConfigOwnerID(userID string) string {
	return m.ownerOf(userID)
}

// SetLLMConfigFor 更新运营数据归属账号（管理员）的 LLM 配置并持久化（系统级共享）。
// §0926E2E-W1B：返回 error（持久化失败/写后复读不匹配如实透出）。
func (m *Manager) SetLLMConfigFor(userID string, cfg *LLMConfig) error {
	oid := m.ownerOf(userID)
	if m.store == nil || oid == "" {
		m.mu.Lock() // §0925EVE-D1：全局回退分支写活体字段补锁（与 §CFGSMASH setter 同口径）
		m.rules.LLM = *cfg
		m.mu.Unlock()
		return m.Save()
	}
	r := m.userRules(oid)
	r.LLM = *cfg
	return m.saveUserRules(oid, r)
}

// StoredLLMConfig 返回该账号（解析到运营归属账号）是否显式保存过 LLM 配置及其快照。
// 供启动装配区分「UI 真实保存过」与「无保存回退全局」——§UI-AUTHORITATIVE 修复：
// 设置页保存过的配置重启后必须优先于环境变量，不再被 NSSM 里硬编码的旧 LLM_* 顶掉。
// English: reports whether the account (resolved to its operator owner) explicitly saved an
// LLM config, plus the snapshot; used to give UI-saved config precedence over env at startup.
func (m *Manager) StoredLLMConfig(userID string) (*LLMConfig, bool) {
	oid := m.ownerOf(userID)
	if m.store == nil || oid == "" {
		return nil, false
	}
	if r, ok := m.storedUserRules(oid); ok {
		cp := r.LLM // 拷贝返回，避免调用方改写内存快照
		return &cp, true
	}
	return nil, false
}

// GetQMTConfigFor 返回指定账号的 QMT 实盘配置（§2026-09-07 多账号实盘）。
// 解析优先级：① 账号自身覆盖 → ② 运营账号覆盖（存量单账号行为：所有账号共享运营账号配置）
// → ③ 全局 rules.qmt。引擎构建/热同步（registry.go:706、engine.go syncAccountConfig）按此
// 取每账号独立 gateway/token/资金，逐账号独立下单。
// English: returns an account's QMT live-trading config — account override first, then the operator's
// (legacy single-account behavior), then global. Every engine's controller is wired from this so each
// account can trade against its own gateway/capital.
// GoldLiveEnabledFor 账号是否自己打开了黄金实盘（缺省 false＝关）。
// 只回答"这个账号想不想"，**是否真的放行**还要看平台白名单（见 engine/server 的
// tradableLiveFor）：把两件事分开，读面上才能回答"是他没开还是平台没批"。
func (m *Manager) GoldLiveEnabledFor(userID string) bool {
	q := m.GetQMTConfigFor(userID)
	return q != nil && q.GoldLiveEnabled
}

// GoldLiveApprovedFor 该账号是否在平台黄金白名单里（缺省空表＝谁都不批）。
func (m *Manager) GoldLiveApprovedFor(userID string) bool {
	return m.Get().Runtime.GoldLiveApproved(userID)
}

// GetQMTConfigFor 返回指定账号的 QMT 实盘配置（账号未覆盖时回退全局）。
func (m *Manager) GetQMTConfigFor(userID string) *QMTConfig {
	if m.store == nil || userID == "" {
		return &m.Get().QMT // §0925EVE-D1：指针经加锁访问器取得，字段地址跟随该快照不变
	}
	if r, ok := m.storedUserRules(userID); ok {
		return &r.QMT
	}
	if oid := m.ownerOf(userID); oid != "" && oid != userID {
		if r, ok := m.storedUserRules(oid); ok {
			return &r.QMT
		}
	}
	return &m.Get().QMT
}

// StoredQMTConfigFor 返回该账号**自己落过盘**的 QMT 配置（第二返回值 false=它没有自己的文档，
// 现在读到的都是继承来的：运营账号覆盖或全局 rules.qmt）。§TOKEN-PERAACCT（2026-10-30）
// 专用于配置写面判断"这份凭证是不是这个账号自己的"——继承来的实盘钥匙绝不允许被顺手抄进
// 该账号的快照（一次保存就把生产凭证扩散到一个新账号，正是 10-30 现网七个账号共用一把的成因）。
// English: returns the account's own persisted QMT config (bool=false ⇒ it has none and is reading
// an inherited one); used by the config-write surface to refuse cloning inherited credentials.
func (m *Manager) StoredQMTConfigFor(userID string) (QMTConfig, bool) {
	if m.store == nil || userID == "" {
		return m.Get().QMT, false
	}
	r, ok := m.storedUserRules(userID)
	if !ok {
		return QMTConfig{}, false
	}
	return r.QMT, true
}

// SetQMTConfigFor 更新指定账号的 QMT 实盘配置并持久化到该账号的规则快照（5s 热加载生效）。
// §2026-09-07 从「运营账号系统级共享」改为「按账号落库」：管理员经
// /api/admin/users/{id}/config/qmt 逐账号配置；账号所有者经 /api/config/qmt 配自己的。
// 调用方负责校验取值合法性（mode/price_type 枚举、白名单过滤等），这里只做落库。
// English: persists an account's QMT live-trading config to that account's rules snapshot
// (hot-reloaded within 5s). Callers must validate enum/whitelist values — this method only stores.
// §0926E2E-W1B：返回 error（含写后复读自证），applySetQMTConfig 据此回 500——
// 旧行为"写失败只 log 照回 200"会让安全参数（enabled/熔断/预算）磁盘没落而前端显示已保存，
// 重启即回退旧值。
func (m *Manager) SetQMTConfigFor(userID string, cfg *QMTConfig) error {
	if m.store == nil || userID == "" {
		m.mu.Lock() // §0925EVE-D1：无 store 全局回退分支写活体字段补锁
		m.rules.QMT = *cfg
		m.mu.Unlock()
		return m.Save()
	}
	r := m.userRules(userID)
	r.QMT = *cfg
	return m.saveUserRules(userID, r)
}

// SetPaperStrategyFor 更新指定账号的模拟盘战法准入配置（§SIGNAL_CONTROLLER P3：
// rules.paper.strategies 白名单 + rules.paper.blacklist 个股黑名单），仅改这两个字段、
// 其余 paper 配置保持原值，落该账号规则快照（信号控制器 paper 通道 5s 内读到新值）。
// 调用方负责白名单条目合法性校验（knownStrategyIDSet），这里只做落库。
// English: persists an account's paper-side strategy admission (whitelist + code blacklist),
// leaving the rest of rules.paper untouched; the signal controller picks it up on its next feed.
// §0926E2E-W1B：返回 error（持久化失败如实透出）。
func (m *Manager) SetPaperStrategyFor(userID string, strategies, blacklist []string) error {
	if m.store == nil || userID == "" {
		m.mu.Lock() // §0925EVE-D1：全局回退分支写活体字段补锁
		m.rules.Paper.Strategies = strategies
		m.rules.Paper.Blacklist = blacklist
		m.mu.Unlock()
		return m.Save()
	}
	r := m.userRules(userID)
	r.Paper.Strategies = strategies
	r.Paper.Blacklist = blacklist
	return m.saveUserRules(userID, r)
}

// SetPaperConfigFor §F-4（20260917 缺陷修复批）：按回调局部更新指定账号的 rules.paper
// （总开关/自动卖出/单笔资金/初始资金/做空侧参数等），战法白名单与黑名单不经此路径
// （走 SetPaperStrategyFor，语义已独立）。store 缺席时落全局快照（测试/单文件部署）。
// English: §F-4 — mutator-style partial update of an account's rules.paper (master switch,
// auto-sell, sizing, short-side params); strategies/blacklist keep their dedicated setter.
// §0926E2E-W1B：返回 error（持久化失败/写后复读不匹配如实透出）。
func (m *Manager) SetPaperConfigFor(userID string, mutate func(*PaperConfig)) error {
	if mutate == nil {
		return nil
	}
	if m.store == nil || userID == "" {
		m.mu.Lock() // §0925EVE-D1：全局回退分支的 mutate 持锁执行，与 Save 的 RLock marshal 配对
		mutate(&m.rules.Paper)
		m.mu.Unlock()
		return m.Save()
	}
	r := m.userRules(userID)
	mutate(&r.Paper)
	return m.saveUserRules(userID, r)
}

// GetD1ConfigFor 返回运营数据归属账号（管理员）的 D1 事件匹配规则（运营配置系统级共享）。
func (m *Manager) GetD1ConfigFor(userID string) *D1Config {
	oid := m.ownerOf(userID)
	if m.store == nil || oid == "" {
		return m.GetD1Config() // §0925EVE-D1：统一走加锁访问器
	}
	m.mu.RLock()
	raw, ok := m.store.GetConfig(oid, perUserD1Key)
	m.mu.RUnlock()
	if !ok || raw == "" {
		return m.GetD1Config()
	}
	var d D1Config
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		log.Printf("[config] 账号 %s D1 配置反序列化失败, 回退全局: %v", oid, err)
		return m.GetD1Config()
	}
	normalizeD1(&d)
	return &d
}

// SetD1ConfigFor 更新运营数据归属账号（管理员）的 D1 规则并持久化（系统级共享）。
// §0926E2E-W1B：返回 error，且落库走 setConfigVerifiedLocked 写后复读自证（旧写法 SetConfig
// 出错只 log 照回 200，属"降级报成功"家族）。
func (m *Manager) SetD1ConfigFor(userID string, cfg *D1Config) error {
	oid := m.ownerOf(userID)
	if m.store == nil || oid == "" {
		m.mu.Lock() // §0925EVE-D1：D1 指针整体替换是发布动作，必须持锁（与 Load 同口径）
		m.d1 = cfg
		m.mu.Unlock()
		return m.Save()
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("账号 %s D1 配置序列化失败: %w", oid, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.setConfigVerifiedLocked(oid, perUserD1Key, data); err != nil {
		return fmt.Errorf("账号 %s D1 配置%w", oid, err)
	}
	return nil
}

// GetLongShortConfigFor 返回运营数据归属账号（管理员）的做多/做空开关（运营配置系统级共享，
// 默认做多开/做空关）。
func (m *Manager) GetLongShortConfigFor(userID string) LongShortConfig {
	def := LongShortConfig{LongEnabled: true, ShortEnabled: false}
	oid := m.ownerOf(userID)
	if m.store == nil || oid == "" {
		return def
	}
	m.mu.RLock()
	raw, ok := m.store.GetConfig(oid, perUserLongShortKey)
	m.mu.RUnlock()
	if !ok || raw == "" {
		return def
	}
	var c LongShortConfig
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		log.Printf("[config] 账号 %s 做多/做空配置反序列化失败, 回退默认: %v", oid, err)
		return def
	}
	return c
}

// SetLongShortConfigFor 更新运营数据归属账号（管理员）的做多/做空开关并持久化（系统级共享）。
// §0926E2E-W1B：返回 error，且落库走 setConfigVerifiedLocked 写后复读自证。
func (m *Manager) SetLongShortConfigFor(userID string, c LongShortConfig) error {
	oid := m.ownerOf(userID)
	if m.store == nil || oid == "" {
		return nil
	}
	data, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("账号 %s 做多/做空配置序列化失败: %w", oid, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.setConfigVerifiedLocked(oid, perUserLongShortKey, data); err != nil {
		return fmt.Errorf("账号 %s 做多/做空配置%w", oid, err)
	}
	return nil
}
