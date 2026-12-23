// Package signalctl 信号控制器：战法与交易执行之间的唯一准入/持续性监测决策组件（§SIGNAL_CONTROLLER 20260917）。
//
// 架构定位（docs/SIGNAL_CONTROLLER_PLAN_20260917.md）：
//   - 上游一个入口：流程引擎每轮把战法产出的【全量活跃信号集】喂给 Evaluate；
//   - 下游两条出口：返回每个信号在 live（实盘）/ paper（模拟盘）两通道的显式裁定（pass/hold/block+原因），
//     流程引擎按裁定分别触发交易器与模拟盘——两者仍是独立执行器，本包不含任何下单/撮合逻辑；
//   - 纯逻辑组件：无 IO、无账本引用，配置快照与时间由调用方注入，100% 可单测。
//
// 收编的历史闸门（迁移映射见方案 §四）：
//   - 战法白名单（原 autoPlace 内联比对 + risk.Gate.checkWhitelist 双写 → 本包 AdmitStrategy 单一实现）；
//   - 个股黑名单 + 板块黑名单（原仅实盘下单侧消费 → 两通道信号端统一，黑名单拦截默认影子模式）；
//   - 买入持续性监测（原 engine.realBuyConfirmPass 与 paper.buyConfirm 两份状态机 → 本包唯一实现，
//     键空间 (channel, account, strategyKey, code)，双通道参数独立）。
//
// English: signalctl is the single admission + persistence-monitoring component between strategy
// signal generation and execution. One upstream entry (the flow engine feeds the FULL active signal
// set each round), two downstream exits (explicit per-channel pass/hold/block verdicts for the live
// trader and the paper book, which stay pure executors). Pure logic: no IO, no ledger reference.
package signalctl

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/book"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
)

// Channel 消费通道：实盘 / 模拟盘。一个信号在两通道各有独立裁定与探针状态。
// §POSITION-LAYER B4：通道维度随卖出状态所有权一起落到 book，这里保留别名，
// 外部调用点的 `signalctl.Channel` / `signalctl.ChannelLive` 逐字不改。
// （Channel: the consumer side — live or paper; each has its own verdict & probe state.）
type Channel = book.Channel

const (
	// ChannelLive 实盘通道：裁定结果驱动真实下单执行器。
	ChannelLive = book.ChannelLive
	// ChannelPaper 模拟盘通道：裁定结果仅驱动纸面撮合，不影响实盘。
	ChannelPaper = book.ChannelPaper
)

// Verdict 裁定结果三态：pass=放行交易、hold=持续性监测观察中（探针未满确认窗）、block=准入拒绝。
// （Verdict: pass (trade), hold (persistence window not met) or block (admission denied).）
type Verdict string

const (
	// VerdictPass 放行：交由该通道执行器继续处理。
	VerdictPass Verdict = "pass"
	// VerdictHold 暂缓：持续性探针在确认窗观测中，本轮不执行。
	VerdictHold Verdict = "hold"
	// VerdictBlock 拒绝：准入校验未通过，不进入任何执行流程。
	VerdictBlock Verdict = "block"
)

// Stage 裁定发生层（可观测性：一眼区分"被什么拦了"）。
// （Stage: which layer produced the decision.）
const (
	StageStrategy      = "strategy"         // 战法白名单
	StageCodeBlacklist = "code_blacklist"   // 个股黑名单
	StageSectorBlack   = "sector_blacklist" // 板块黑名单
	StageConfirm       = "confirm"          // 持续性确认窗
	StagePassthrough   = "passthrough"      // 非买入/开仓信号直通（提醒、卖出、watch）
	// StageSizing §DYN-SIZE 动态仓位硬拦（情绪冰点 / 风险档Red / 个股LLM利空且风险档≥Yellow /
	// 连续止损熔断 / 长假前最后一日禁开仓）：命中即把买入降级为 hold，不进金额连乘。
	StageSizing = "sizing"
	// StageTechFilter §C4 KDJ/长均线买入过滤（影子期只标注，正式期降级 hold）。
	StageTechFilter = "tech_filter"
)

// Decision 单信号单通道裁定。留痕结构体（Recent 环形缓冲与 HTTP 端点共用形状）。
// （A per-channel decision for one signal; also the audit-record shape.）
type Decision struct {
	Channel  Channel   `json:"channel"`
	Account  string    `json:"account,omitempty"` // §D-1 留痕归属账号（多账号共享/独立引擎统一带出）
	Verdict  Verdict   `json:"verdict"`
	Stage    string    `json:"stage"`
	Code     string    `json:"code"`
	Name     string    `json:"name,omitempty"`
	Strategy string    `json:"strategy"`         // 显示名（与消息中心一致）
	SKey     string    `json:"strategy_key"`     // 规范战法键（StrategyKeyOf）
	Reason   string    `json:"reason,omitempty"` // block/hold 必填
	Shadow   bool      `json:"shadow,omitempty"` // true=影子命中（会拦但未拦，新行为观察期）
	At       time.Time `json:"at"`
	// BuyScale §DYN-SIZE 动态仓位缩放系数（>0 才写入；P0 阶段恒不写=零行为变更）。
	// 执行层金额 = 基准金额 × BuyScale。1.0 不写（omitempty 不省 1.0，故显式只在 !=1 时赋值）。
	// English: §DYN-SIZE applied buy scale (written only when non-trivial); amount = base × BuyScale.
	BuyScale float64 `json:"buy_scale,omitempty"`
	// MarketScale / StockScale §DYN-SIZE v4（方案 §1.4）：定权层的**拆分读数**，由执行层消费。
	// 为什么要在 Decision 上带出来而不是让执行层自己再算一次：定权与执行必须用同一个数，
	// 否则"目标仓位按 A 算、单笔金额按 B 算"会让账本无法解释；而且执行层重算会二次触发行情读数。
	// MissingKeyInput 同理由：数据盲区必须一路传到执行层，让 T 层也能据此关闭（§1.5）。
	// English: the split reading travels on the decision so sizing and execution share one number.
	MarketFactor float64 `json:"market_factor,omitempty"`
	MarketScale  float64 `json:"market_scale,omitempty"`
	// AccountScale 账户回撤读数（仅 drawdownCap，独立展示/诊断，不进入任何动态仓位或 T 计算）。
	AccountScale float64 `json:"account_scale,omitempty"`
	StockScale   float64 `json:"stock_scale,omitempty"`
	// FlowBlend §FLOW-BLEND 后置金额乘子（0.80~1.20，默认 1.0）。与 MS/SS 同组无条件带出，
	// 让执行层与定权层用同一个乘子（否则账本无法解释单笔金额差在哪）。
	FlowBlend float64 `json:"flow_blend,omitempty"`
	// TargetMultiplier/SidePolicyMode/Level/StyleWeight 仅供战略目标与侧策略复盘。
	TargetMultiplier float64 `json:"target_multiplier,omitempty"`
	// TimeRamp D7（2026-11-25）：与 TargetMultiplier 同组带出的分时释放因子，
	// 让执行层与定权层用同一个 ramp（否则目标仓位在两处各算一次，账本无法解释）。
	// English: time-of-day release factor travelling with the side-policy multiplier.
	TimeRamp        float64 `json:"time_ramp,omitempty"`
	SidePolicyMode  string  `json:"side_policy_mode,omitempty"`
	SidePolicyLevel int     `json:"side_policy_level,omitempty"`
	StyleWeight     float64 `json:"style_weight,omitempty"`
	// QuadrantDecision / QuadrantReason §FLOW-QUADRANT 四象限决策结果（在 applySizing 算一次，
	// 供执行层 gate.go 硬闸与减仓通道共用，避免三处各算各的漂移）。空串=Neutral/未触发。
	QuadrantDecision string `json:"quadrant_decision,omitempty"`
	QuadrantReason   string `json:"quadrant_reason,omitempty"`
	MissingKeyInput  bool   `json:"missing_key_input,omitempty"`
	// MissingKeyDims §INDEX-BLIND（2026-11-02）：与上面那枚 bool **同组**带出的维度清单
	// （market_state / emotion_phase / index_change）。bool 只说"封顶了"，dims 才说"去查谁"——
	// 分开传就等于允许其中一处漏掉，而漏掉的表现正是本批要消灭的"看得见结论、看不见原因"。
	MissingKeyDims []string `json:"missing_key_dims,omitempty"`
	// SizingReasons §DYN-SIZE 命中的定权/加权因子（买入侧"情绪相位×0.50"这类；卖出侧
	// 卖出加权的触发条件"风险档=Red"这类），供前端 tooltip 与复盘。
	// English: the sizing / sell-boost factors that fired, for the UI tooltip and post-trade review.
	SizingReasons []string `json:"sizing_reasons,omitempty"`
	// SellBoost §DYN-SIZE 卖出加权档位（L1/L2/L3；空=未命中）。由卖出裁决 JudgeSell 消费并回填。
	// English: the sell-boost tier (L1/L2/L3; empty = not fired), consumed by JudgeSell.
	SellBoost string `json:"sell_boost,omitempty"`
	// §SECTOR-FACTOR P2 只读标量（与 SizingResult 同名同义，applySizing 无条件带出）。
	// English: P2 read-only sector-factor scalars carried out by applySizing.
	SectorState   string  `json:"sector_state,omitempty"`
	SectorFactor  float64 `json:"sector_factor,omitempty"`
	SectorObserve bool    `json:"sector_observe,omitempty"`
	KellyFactor   float64 `json:"kelly_factor,omitempty"`
}

// Policy 单通道准入策略快照（由流程引擎每轮装配下发；控制器不读配置文件、不持 Manager）。
// （Per-channel policy snapshot assembled and pushed by the flow engine each round.）
type Policy struct {
	// Strategies 战法白名单（规范键：dragon/double_bump/n_shape/dragon_return/momentum/fac_1/pat_1；
	// 兼容存量显示名/规则ID条目）。空=默认全集：内置四形态+库规则前缀放行，
	// 动量/未知战法必须显式列名（§20260917 动量误交易根修语义）。
	Strategies []string
	// CodeBlacklist 个股黑名单（纯代码比对，与 risk 执行层 config.CodeInBlacklist 同口径）。
	CodeBlacklist []string
	// SectorBlacklist 板块黑名单（信号 Sector 精确匹配；空=不启用）。
	SectorBlacklist []string
	// ShadowBlacklist 黑名单影子模式：true=命中只留痕不拦截（黑名单补齐到模拟盘属新行为，
	// 方案 §八 灰度要求观察期）；战法白名单不受本标志影响、始终硬拦。
	ShadowBlacklist bool
	// Discipline 持续性参数（探针+确认窗；低置信 BuyConfirmMin 分钟 / 高置信 BuyConfirmHighSec 秒；
	// 两窗均 ≤0 = 关闭持续性监测，买入直通——与旧 paper discipline 缺省语义一致）。
	Discipline config.DisciplineConfig
	// Regime §DYN-SIZE 市场环境快照（引擎每轮装配，见 regime.go）。零值时全部因子弃权 →
	// 合成恒返回 Scale=1.0（基准态反证），故旧装配点不注入 Regime 也不会改变行为。
	// English: §DYN-SIZE market-regime snapshot. A zero value abstains on every factor, so the
	// synthesis returns Scale=1.0 — legacy assembly points that don't inject it keep zero change.
	Regime Regime
	// TechFilter §C4 买入技术过滤配置（KDJ J 上限 / 长均线）；两条都未配=关闭。
	// English: §C4 buy-side technical filter (KDJ J cap / long MA); both unset = disabled.
	TechFilter config.TechFilterConfig
	// AnchorHard §ANCHOR-FIRST-W3 风险线基准：true＝三通道（live/paper/report）的判线统一改用
	// 首买价锚点（锚点未知回落成本），false/零值＝摊薄成本（W2 及以前行为）。
	// 放在 Policy 而不是每个 SellInput 上：装配点有四处（实盘/纸面/复盘/影子），逐处传参必漏；
	// Policy 是每轮唯一快照，一处收口就等于"要么全切、要么全不切"，不会出现半切硬的混口径。
	// English: §ANCHOR-FIRST-W3 — one switch on the per-round policy snapshot so all channels switch
	// together (four assembly points would otherwise drift into a half-switched basis).
	AnchorHard bool
}

// probeKey 持续性探针状态键：(通道, 账号, 战法键, 代码)。
// 含账号维度——多账号共享引擎时实盘/模拟盘的确认态天然按账号隔离（方案 §四.1）。
// （Probe state key incl. account so shared engines keep per-account confirmation state.）
type probeKey struct {
	ch       Channel
	account  string
	strategy string
	code     string
}

// Controller 信号控制器。可并发（5s 近实时循环与 5min 主循环可同时调用）。
// （The controller itself; concurrency-safe across the 5s and main-loop feeds.）
type Controller struct {
	mu     sync.Mutex
	probes map[probeKey]time.Time // 买入信号首次出现时刻（连续存在累计，消失即重置）
	// §POSITION-LAYER B4 卖出裁决状态的所有权已移到 book：这里只持读写口，
	// 不再持 map 本体。平仓/换仓的清理仍由 PruneSellStates/ResetSell 转发给账本。
	sellBook book.SellStateStore
	ring     []Decision // 裁定留痕环形缓冲（最新在尾）
	cap      int
	// §D-2（GAP_VERIFY_20260917_PM）留痕落盘目录：非空时 record() 逐条追写
	// verdicts-YYYYMMDD.jsonl（按日自然轮转），重启经 AttachAudit 回灌当日环——
	// 此前纯内存 512 环，quant 任何一次重启即丢"为何没成交"的拦截原因。
	auditDir string
	// §FLOW-MONEY（2026-11-19）逐票板块 delta 注入缝（nil=板块腿弃权，零行为变更）。
	// 由 engine 注入：按信号个股代码查其所属行业板块的当日资金流 delta（引擎 60s TTL 缓存）。
	// 板块是**逐票维度**的信号（各票板块不同），不能走全局 Regime——大盘腿走 Regime 全局值，
	// 板块腿在此按票注入 Signal.Meta[MetaFlowSectorDelta]（withRegimeFlowDeltas 不覆盖已有键）。
	sectorDeltaFn func(code string) (float64, bool)
	// §SECTOR-FACTOR（2026-12-08）逐票板块四象限 state 解析缝（nil=弃权，零行为变更）。
	// 与 sectorDeltaFn 同形但**不同 Meta 键**——混键会让 flow_blend 也吃到它，跨层重复计入。
	// English: per-code sector-quadrant delta hook; a separate Meta key from the flow leg on purpose.
	sectorQuadrantDeltaFn func(code string) (float64, bool)
}

// New 创建控制器（留痕环默认 512 条）。
// 卖出状态账由 book 层建好注入：Controller 只拿接口，账本内存归 Book 所有。
func New() *Controller {
	return &Controller{probes: make(map[probeKey]time.Time), sellBook: book.NewSellStateLedger(), cap: 512}
}

// sellStatesFor 取卖出状态账的读写口。
// 零值 Controller（非 New 构造）惰性补一本账，保持改造前 map 的 nil 安全语义；
// 初始化本身用 Controller 的锁保护，之后读改写都走账本自己的锁。
func (c *Controller) sellStatesFor() book.SellStateStore {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sellBook == nil {
		c.sellBook = book.NewSellStateLedger()
	}
	return c.sellBook
}

// auditFileFor 当日留痕 JSONL 路径（按 d.At 的本地日期分文件，跨日自动切换）。
func auditFileFor(dir string, at time.Time) string {
	return filepath.Join(dir, "verdicts-"+at.Format("20060102")+".jsonl")
}

// AttachAudit 绑定留痕落盘目录并回灌当日历史裁定（进程启动装配一次；
// 目录为空串=纯内存模式，与旧行为一致）。回灌按 (at,channel,account,code,skey,verdict)
// 与现有环去重，超容量保留最新。
// English: §D-2 — binds the JSONL audit dir and replays today's verdicts into the ring so a
// restart no longer wipes "why was this signal blocked" evidence.
func (c *Controller) AttachAudit(dir string) error {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.Open(auditFileFor(dir, time.Now()))
	if err != nil {
		if !os.IsNotExist(err) {
			return err
		}
	} else {
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 256*1024)
		c.mu.Lock()
		seen := make(map[[6]string]bool, len(c.ring))
		keyOf := func(d Decision) [6]string {
			return [6]string{d.At.String(), string(d.Channel), d.Account, d.Code, d.SKey, string(d.Verdict)}
		}
		for _, d := range c.ring {
			seen[keyOf(d)] = true
		}
		for sc.Scan() {
			var d Decision
			if json.Unmarshal(sc.Bytes(), &d) != nil {
				continue // 脏行跳过（进程被杀时的半行不影响后续）
			}
			if seen[keyOf(d)] {
				continue
			}
			c.ring = append(c.ring, d)
		}
		if len(c.ring) > c.cap {
			c.ring = append([]Decision(nil), c.ring[len(c.ring)-c.cap:]...)
		}
		c.mu.Unlock()
	}
	c.mu.Lock()
	c.auditDir = dir
	c.mu.Unlock()
	return nil
}

// StrategyKeyByDisplay 显示名 / 规范键 → 规范战法键（StrategyKeyOf 的"只有战法名"那条腿）。
// 为什么单独导出：展示侧（持仓建议、前端开关）手里只有一个战法字符串，没有 Signal 结构体，
// 而它必须和准入判定用**同一张表**。以前这张表住在 StrategyKeyOf 的 switch 里，展示侧要么自己
// 再抄一份（两份迟早漂开），要么只能按原始字符串比对（"龙头" 对 "dragon" 永远对不上——
// 这正是 2026-11-05「建议不看战法开关」缺陷的另一半成因）。
// 传入已经是规范键时同样归一（NormalizeStrategyName 认 dragon→龙头→回映射 dragon），
// 因此调用方不必先分辨自己拿的是哪一种写法。无法映射的名字原样返回（与旧 StrategyKeyOf 同语义）。
//
// English: display-name/canonical-key → canonical strategy key. Exported so the presentation side,
// which only holds a strategy string, shares ONE membership table with the admission predicate.
func StrategyKeyByDisplay(name string) string {
	// §ADVICE-PER-ACCOUNT §3.3（2026-12-07）：因子/形态战法的显示名归一。
	// 战法库里显示名是「因子战法#<candidate_id>」「形态战法#<id>」（research/apply.go），
	// 而白名单/开关里存的是 `fac_<n>` / `pat_<n>` 规范键。旧实现对这两个显示名原样返回，
	// 于是规范键、显示名、规则 ID 三键都不命中 ⇒ 日志报「因子战法#170 白名单外」——
	// admin 自己也中招（与白名单内容无关，是归一化缺陷）。
	if key := displayRuleKey(name); key != "" {
		return key
	}
	switch combat_agent.NormalizeStrategyName(name) {
	case "龙头":
		return "dragon"
	case "双响炮":
		return "double_bump"
	case "N形":
		return "n_shape"
	case "龙回头":
		return "dragon_return"
	case "动量":
		return "momentum"
	// §WMQ-2（20260917）：做空四战法归一映射。旧实现对显示名原样返回（passthrough），
	// 与白名单/前端开关的键空间脱节——做空信号若未来接入准入闸将 100% 被视为未知键。
	// 规范键与 internal/strategies/{high_churn,break_down,leader_decay,good_news_fade} 的
	// runner 规范 ID 一致。
	case "高位滞涨":
		return "high_churn"
	case "放量破位":
		return "break_down"
	case "龙头断板":
		return "leader_decay"
	case "利好兑现砸盘":
		return "good_news_fade"
	}
	return name
}

// displayRuleRe 从「因子战法#170」这类显示名里抽出候选号。
var displayRuleRe = regexp.MustCompile(`#(\d+)`)

// displayRuleKey §ADVICE-PER-ACCOUNT §3.3：把「因子战法#N」「形态战法#N」映射到规范键
// fac_N / pat_N；不是这两种前缀（或没有 #N）时返回空串，交给后续既有归一表处理。
// 为什么只认这两个前缀：它们对应 research 落盘的两类库规则（fac_/pat_），
// 而内置四形态/做空四战法走的是中文名（由 NormalizeStrategyName 处理）。
func displayRuleKey(name string) string {
	n := strings.TrimSpace(name)
	idx := strings.Index(n, "#")
	if idx <= 0 {
		return ""
	}
	m := displayRuleRe.FindStringSubmatch(n[idx:])
	if m == nil {
		return ""
	}
	prefix := n[:idx]
	switch {
	case strings.Contains(prefix, "因子"):
		return "fac_" + m[1]
	case strings.Contains(prefix, "形态"):
		return "pat_" + m[1]
	}
	return ""
}

// StrategyKeyOf 解析信号的规范战法键（白名单/探针统一键空间）：
// StrategyType 优先（runner 规范 ID 或库规则 ID），回退 StrategyID、再回退显示名归一。
// English: canonical strategy key — StrategyType first (runner id / library rule id), then
// StrategyID, then display-name normalization.
func StrategyKeyOf(sig combat_agent.Signal) string {
	// 优先取规范战法 ID（runner 规范 ID 或库规则 ID），与白名单/前端开关同键空间。
	if sig.StrategyType != "" {
		return sig.StrategyType
	}
	// 无规范 ID 时回退战法库规则 ID。
	if sig.StrategyID != "" {
		return sig.StrategyID
	}
	// 都没有时按显示名归一映射到内置键；无法映射则原样返回显示名（归一表与展示侧共用一处）。
	return StrategyKeyByDisplay(sig.Strategy)
}

// admit 战法白名单成员判定的**唯一实现**（两把入口 AdmitStrategy / AdmitStrategyName 都走它）。
// key=规范战法键（空=无法归属，直接拒）；aliases=同一条记录上其它可命中的写法
// （Signal 侧传 显示名 + 规则 ID；只有名字串时传那个串本身，让"白名单里写显示名"也能命中）。
// 两个分支的语义与旧 AdmitStrategy 逐字一致（含空串 alias 的边角行为），不是重写而是搬家。
// English: the single membership implementation both entries call; branch semantics unchanged.
func admit(pol Policy, key string, aliases ...string) (bool, string) {
	// 无法识别来源战法：既不进默认全集，也不参与显式命中。
	if key == "" {
		return false, "无法识别信号来源战法"
	}
	// 分支一：白名单为空（前端"全部开启"存量语义）→ 只放行内置四形态与库规则聚合池；
	// 动量与一切未知键必须显式列名，防止动量误交易（§20260917 根修语义）。
	if len(pol.Strategies) == 0 {
		switch key {
		case "dragon", "double_bump", "n_shape", "dragon_return", "factor", "pattern":
			return true, ""
		}
		// 库规则前缀（fac_1/pat_2…）视同已知放行。
		if strings.HasPrefix(key, "fac_") || strings.HasPrefix(key, "pat_") {
			return true, ""
		}
		return false, fmt.Sprintf("战法 %q 未在开关列表（默认全集不含动量/未知来源）", key)
	}
	// 分支二：白名单非空 → 必须"规范键 ∪ 显示名 ∪ 规则 ID"三键任一显式命中。
	for _, s := range pol.Strategies {
		if s == key {
			return true, ""
		}
		for _, alias := range aliases {
			if s == alias {
				return true, ""
			}
		}
	}
	return false, fmt.Sprintf("战法 %q 白名单外", key)
}

// AdmitStrategy 战法白名单成员判定（纯函数，风控闸 risk.Gate 与控制器共用，杜绝双写漂移）：
//   - 白名单非空 → 必须显式命中（键=规范键 ∪ 显示名 ∪ StrategyID 三键任一相等）；
//   - 白名单为空（前端"全部开启"存量语义）→ 放行内置四形态与库规则（fac_/pat_ 前缀及聚合池
//     factor/pattern），动量与其他未知键拒绝。
//
// English: whitelist membership shared by the controller and the risk gate. A non-empty list must
// contain the key (canonical id / display name / rule id all match). The legacy EMPTY list means
// "all known built-ins on": the four form strategies plus library rules — momentum and unknown
// keys are rejected.
func AdmitStrategy(pol Policy, sig combat_agent.Signal) (bool, string) {
	// 判定本体在 admit()（唯一实现）；本入口只负责把 Signal 的三个键空间摊给它。
	return admit(pol, StrategyKeyOf(sig), sig.Strategy, sig.StrategyID)
}

// AdmitStrategyName 与 AdmitStrategy **同一条规则**的"只有一个战法串"入口——
// 给拿不到 Signal 结构的调用方（持仓建议展示层 §ADVICE-TACTICS、前端开关回显）。
// 入参可以是显示名（"龙头"）或规范键（"dragon"）：先经 StrategyKeyByDisplay 归一，
// 再把原始串作为 alias 一起比对，所以白名单里存哪一种都能命中。
// 为什么必须导出这个而不是让调用方自己比字符串：白名单语义（空=全集、动量严格 opt-in、
// fac_/pat_ 前缀放行）一旦有两份实现就会漂开，而漂开的表现是"屏上建议与真实准入相反"。
//
// English: the one-predicate entry for callers holding only a strategy string (display name or
// canonical key); identical semantics to AdmitStrategy by construction (both call admit).
func AdmitStrategyName(pol Policy, nameOrKey string) (bool, string) {
	// 别名把**两种写法都**交出去：原样串 + 归一后的显示名。
	// 只带原样串会漏掉一半存量形状——持仓里存的是"龙头"而开关里存的是 "dragon"，
	// 或反过来（量化页存的是战法 ID，券商对账建的行存的是名字）。
	// 归一表在 StrategyKeyByDisplay 那一处，本函数不再自己判一次成员关系。
	return admit(pol, StrategyKeyByDisplay(nameOrKey), nameOrKey, combat_agent.NormalizeStrategyName(nameOrKey))
}

// Admit 单信号裁定（推进确认窗状态机——探针推进本就是裁定语义的一部分）。
// §F-8（20260917 缺陷修复批）：旧 admit 尾参 advance 从未被函数体读取（"说谎参数"，
// 注释宣称的只读判定模式从未实现），两调用方恒传 true——参数删除，语义不变。
func (c *Controller) Admit(ch Channel, account string, sig combat_agent.Signal, pol Policy, now time.Time) Decision {
	return c.admit(ch, account, sig, pol, now)
}

// Evaluate 批量裁定（流程引擎每轮唯一入口）：
//  1. 清理本轮活跃集中不存在的买入探针（信号连续性要求，消失即重置）；
//  2. 逐信号产出本通道裁定；买入信号推进确认窗状态机。
//     返回与入参等长的裁定切片（下标对齐）。
//
// English: batch evaluation — prune stale probes against this round's active buy set, then decide
// every signal, advancing the confirm state machine for buys. The returned slice is index-aligned.
func (c *Controller) Evaluate(ch Channel, account string, sigs []combat_agent.Signal, pol Policy, now time.Time) []Decision {
	c.mu.Lock()
	// 记录本轮活跃的买入信号探针键（先建 seen 集合用于清理僵尸探针）。
	seen := make(map[probeKey]bool, len(sigs))
	for _, s := range sigs {
		if isTradeBuy(s) {
			seen[probeKey{ch, account, StrategyKeyOf(s), s.Code}] = true
		}
	}
	// 清理本通道/本账号下，本轮活跃集中不存在的探针（信号消失即重置，
	// 连续性要求：中断后重新出现需重新计时），以及超过最长存活窗的探针（超龄僵尸记录）。
	for k, first := range c.probes {
		if k.ch != ch || k.account != account {
			continue
		}
		if !seen[k] || now.Sub(first) > maxConfirmWindow(pol.Discipline) {
			delete(c.probes, k) // 信号消失或探针超龄（僵尸记录）→ 重置
		}
	}
	c.mu.Unlock()

	// 第二阶段：逐信号裁定（与入参下标对齐返回）；买入信号的确认窗流推进在 admit 内完成。
	out := make([]Decision, 0, len(sigs))
	for _, s := range sigs {
		d := c.admit(ch, account, s, pol, now)
		out = append(out, d)
	}
	return out
}

// admit 内部裁定：买入信号推进确认窗状态机并留痕，非买入直通。
func (c *Controller) admit(ch Channel, account string, sig combat_agent.Signal, pol Policy, now time.Time) Decision {
	d := Decision{Channel: ch, Account: account, Verdict: VerdictPass, Code: sig.Code, Name: sig.Name,
		Strategy: sig.Strategy, SKey: StrategyKeyOf(sig), At: now}

	// 非"买入/开仓"方向全部直通：卖出、离场、止盈止损提醒、watch 观察不参与准入控制
	// （拦退出=强迫扛单；watch 本就不进撮合）。做空开仓受全局 short_enabled 与融券池独立门控，
	// 不在战法白名单语义内，直通。
	if !isTradeBuy(sig) {
		d.Verdict = VerdictPass
		d.Stage = StagePassthrough
		return d
	}

	// 1. 战法白名单（硬拦，不受影子标志影响——准入漂移是事故类，不是可灰度的新行为）
	if ok, reason := AdmitStrategy(pol, sig); !ok {
		d.Verdict, d.Stage, d.Reason = VerdictBlock, StageStrategy, reason
		c.record(d)
		return d
	}
	// 2. 个股黑名单（影子标志适用）：命中后交 blockOrShadow 决定硬拦或影子留痕。
	if config.CodeInBlacklist(pol.CodeBlacklist, sig.Code) {
		d.Stage = StageCodeBlacklist
		d.Reason = fmt.Sprintf("个股黑名单(%s)", sig.Code)
		return c.blockOrShadow(&d, pol)
	}
	// 3. 板块黑名单（影子标志适用）：Sector 为空的信号无法判定板块，跳过。
	if sig.Sector != "" && inStringList(pol.SectorBlacklist, sig.Sector) {
		d.Stage = StageSectorBlack
		d.Reason = fmt.Sprintf("板块黑名单(%s)", sig.Sector)
		return c.blockOrShadow(&d, pol)
	}
	// 3.5 §C4 技术过滤：命中后影子期只标注、继续走原流程；正式期降级 hold。
	// English: §C4 technical filter — shadow annotates and continues; enforce downgrades to hold.
	if hit, why := techFilterHit(sig, pol.TechFilter); hit {
		d.Stage = StageTechFilter
		d.Reason = why
		if pol.TechFilter.ShadowOn() {
			d.Shadow = true
		} else {
			d.Verdict = VerdictHold
			c.record(d)
			return d
		}
	}
	// 4. 持续性监测（探针+确认窗；双窗≤0=未启用，买入直通）
	disc := pol.Discipline
	// 低置信窗：分钟级；高置信快车道窗：秒级。
	lowWin := time.Duration(disc.BuyConfirmMin) * time.Minute
	highWin := time.Duration(disc.BuyConfirmHighSec) * time.Second
	// 两窗均未配置 → 关闭持续性监测，买入直接放行（与旧 paper discipline 缺省语义一致）。
	if lowWin <= 0 && highWin <= 0 {
		c.applySizing(&d, sig, pol) // §DYN-SIZE（Enabled=false 时零操作）
		return d
	}
	// 探针键含通道+账号+战法键+代码，多账号/双通道确认态互不干扰。
	key := probeKey{ch, account, d.SKey, sig.Code}
	c.mu.Lock()
	first, tracked := c.probes[key]
	// 首次观测：登记首次出现时刻，本轮视为 hold（只观测不执行）。
	if !tracked {
		c.probes[key] = now
	}
	c.mu.Unlock()
	if !tracked {
		d.Verdict, d.Stage = VerdictHold, StageConfirm
		d.Reason = "买入信号待确认(探针观测中)"
		c.record(d)
		return d
	}
	// 默认走低置信（分钟级）窗；高置信信号换秒级快窗。
	win := lowWin
	// 置信度口径归一：Signal.Confidence 为 0~1（显示×100），阈值存百分数（默认 85），
	// 先放大再比，避免 0.9 ≥ 85 恒假导致高置信快车道永失（与旧实盘闸同修）。
	if sig.Confidence*100 >= highConfThreshold(disc) {
		win = highWin
	}
	// 确认窗未满：仍处于观测期，hold 并提示剩余时长。
	if now.Sub(first) < win {
		d.Verdict, d.Stage = VerdictHold, StageConfirm
		d.Reason = fmt.Sprintf("确认窗未满(%.0fs/%.0fs)", now.Sub(first).Seconds(), win.Seconds())
		c.record(d)
		return d
	}
	// 探针已满窗确认：清探针放行（重复下单由执行层幂等键兜底）。
	c.mu.Lock()
	delete(c.probes, key) // 确认通过，清除探针（下单/撮合由执行层幂等键兜底重复）
	c.mu.Unlock()
	c.applySizing(&d, sig, pol) // §DYN-SIZE（Enabled=false 时零操作）
	return d
}

// applySizing §DYN-SIZE：买入信号放行前叠加动态仓位合成。
//
//   - Enabled=false（账号级显式关闭；§DYN-GLOBAL 起出厂默认为开）→ **立即返回**，连留痕都不写；
//   - Shadow=true（灰度期）→ 合成照算但不下发，仅标注 Decision.Shadow/SizingReasons 供观察；
//   - 硬拦命中 → 降级为 hold（StageSizing），返回 true 表示调用方应直接返回；
//   - 缩放非 1.0 → 写 BuyScale + SizingReasons（执行层金额 = 基准 × BuyScale）。
//
// English: §DYN-SIZE — applied before a buy is released. Disabled (an explicit account-level off;
// the factory default is on since §DYN-GLOBAL) → immediate no-op; shadow → annotate only;
// hard block → downgrade to hold; otherwise attach the scale and reasons.
func (c *Controller) applySizing(d *Decision, sig combat_agent.Signal, pol Policy) bool {
	cfg := pol.Regime.SizeCfg
	if !cfg.EnabledOn() {
		return false // 总开关关：零行为变更
	}
	// §FLOW-MONEY：逐票板块资金流 delta 注入（nil 缝=弃权；NaN=弃权；Meta 已有键不覆盖）。
	// 大盘/量比两腿由 withRegimeFlowDeltas 从 Regime 桥接，板块腿是逐票维度在此单独注入。
	c.mu.Lock()
	fn := c.sectorDeltaFn
	c.mu.Unlock()
	if fn != nil && sig.Code != "" {
		if v, ok := fn(sig.Code); ok && !math.IsNaN(v) {
			sig = withMetaDelta(sig, MetaFlowSectorDelta, v)
		}
	}
	// §SECTOR-FACTOR：板块四象限 delta 注入。与 flow 腿同一形状（nil=弃权/NaN=弃权/Meta 已有键不覆盖），
	// 但**不同 Meta 键** —— 混键就等于让 flow_blend 也吃到它，跨层重复计入。
	// ★ 开关条件必须写成 `On() || ObserveOn()`：P2 observe 时 enabled=false、observe=true，
	//   若这里只认 On()，Meta 键永远不注入 ⇒ observe 分支恒弃权，观察期跑再久也只有一个"弃权"读数。
	//   两者都关时连"读一次 live.db 的象限表"都不做 ⇒ P1 发版当天行为逐字节零变化。
	//   注意 On() 优先：两键同时为真时按真开算（observe 只是"未开时也想看数"的补充，不是并行通道）。
	// English: inject the sector-quadrant delta; gate on (On() || ObserveOn()) so observe can see it.
	c.mu.Lock()
	qfn := c.sectorQuadrantDeltaFn
	c.mu.Unlock()
	if (cfg.SectorFactorOn() || cfg.SectorFactorObserveOn()) && qfn != nil && sig.Code != "" {
		if v, ok := qfn(sig.Code); ok && !math.IsNaN(v) {
			sig = withMetaDelta(sig, MetaSectorQuadrantDelta, v)
		}
	}
	res := ComputeSizingWithBlend(pol.Regime, sig)
	// §FLOW-QUADRANT：四象限决策**无条件带出**（与 MS/SS 一条纪律），供执行层硬闸/减仓共用。
	// 量比 NaN 时归 Neutral，零行为变更；这里算的结果与 sizingHardBlock 内部同源同判据。
	qd := DecideQuadrant(QuadrantInput{
		MarketState: pol.Regime.MarketState, TotalPosPct: pol.Regime.Account.TotalPosPct,
		TargetPosPct: pol.Regime.MaxPosPct, RYest: pol.Regime.RYest, RMa5: pol.Regime.RMa5,
	})
	d.QuadrantDecision, d.QuadrantReason = qd.Decision, qd.Reason
	if cfg.ShadowOn() {
		// 影子模式：只留痕不改裁定（灰度观察期，先积累"会缩到多少"的分布再决定是否真拨）。
		if res.Downgrade || res.Scale != 1.0 {
			d.Shadow = true
			d.SizingReasons = res.Reasons
			if res.Downgrade {
				d.SizingReasons = append([]string{"[shadow]拟降级"}, res.Reasons...)
			}
		}
		return false
	}
	if res.Downgrade {
		d.Verdict, d.Stage = VerdictHold, StageSizing
		d.Reason = "动态仓位硬拦(" + strings.Join(res.Reasons, "+") + ")"
		c.record(*d)
		return true
	}
	if res.Scale != 1.0 {
		d.BuyScale = res.Scale
		d.SizingReasons = res.Reasons
	}
	// §DYN-SIZE v4：拆分读数**无条件带出**（哪怕 Scale 恰好 1.0）——执行层的目标仓位与单笔基准
	// 各自消费 MS/SS，用不到 BuyScale 的那条路径同样必须拿得到它们。
	d.MarketFactor, d.AccountScale = res.MarketFactor, res.AccountScale
	d.MarketScale, d.StockScale, d.FlowBlend, d.MissingKeyInput = res.MarketScale, res.StockScale, res.FlowBlend, res.MissingKeyInput
	d.TargetMultiplier, d.SidePolicyMode, d.SidePolicyLevel, d.StyleWeight =
		res.TargetMultiplier, res.SidePolicyMode, res.SidePolicyLevel, res.StyleWeight
	// D7：ramp 与 TargetMultiplier 同一条纪律无条件带出，执行层不重算。
	d.TimeRamp = res.TimeRamp
	// §INDEX-BLIND：维度清单同样**无条件带出**（与 MS/SS 一条纪律），并做深拷贝——
	// 决策对象会被多个消费方持有（执行层、快照落库、前端），共享底层数组就是互相写。
	d.MissingKeyDims = append([]string(nil), res.MissingKeyDims...)
	// §SECTOR-FACTOR P2：四个只读标量**无条件带出**（否则 Scale==1.0 的票读数缺席）。
	// English: carry out the P2 read-only scalars unconditionally (same discipline as MS/SS).
	d.SectorState, d.SectorFactor, d.SectorObserve, d.KellyFactor =
		res.SectorState, res.SectorFactor, res.SectorObserve, res.KellyFactor
	return false
}

// blockOrShadow 影子模式：命中留痕但裁定 pass（新行为观察期用，方案 §八）。
func (c *Controller) blockOrShadow(d *Decision, pol Policy) Decision {
	// 影子模式（ShadowBlacklist=true）：裁定仍为 pass，但标注 Shadow 留痕——
	// 黑名单补齐属新行为，观察期内"会拦但未拦"，先积累影子命中数据再灰度转硬拦。
	if pol.ShadowBlacklist {
		d.Shadow = true
		c.record(*d)
		return *d
	}
	// 正常模式：硬拦（block）。
	d.Verdict = VerdictBlock
	c.record(*d)
	return *d
}

// record 写入留痕环（最新在尾，满则丢最旧），并按日追写 JSONL 审计文件（若已绑定）。
// 落盘失败静默降级为纯内存（留痕是旁路观测面，绝不阻断裁定主流程）。
// English: appends to the ring and, when §D-2 audit is attached, to the per-day JSONL file.
// Write failures degrade silently to memory-only — the audit trail must never block admission.
func (c *Controller) record(d Decision) {
	c.mu.Lock()
	// 追加到尾部。
	c.ring = append(c.ring, d)
	// 超容量时重建切片，只保留最新 cap 条（丢弃最旧）。
	if len(c.ring) > c.cap {
		c.ring = append([]Decision(nil), c.ring[len(c.ring)-c.cap:]...)
	}
	// §D-2 落盘（持锁写，串行化多 goroutine 追写，避免 JSONL 行交错撕裂）。
	if c.auditDir != "" {
		if b, err := json.Marshal(d); err == nil {
			if f, ferr := os.OpenFile(auditFileFor(c.auditDir, d.At), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); ferr == nil {
				f.Write(b)
				f.Write([]byte("\n"))
				f.Close()
			}
		}
	}
	c.mu.Unlock()
}

// Recent 返回最近 limit 条裁定留痕（最新在前），供审计端点消费。
// （Recent returns the newest-first audit tail.）
func (c *Controller) Recent(limit int) []Decision {
	c.mu.Lock()
	defer c.mu.Unlock()
	if limit <= 0 || limit > len(c.ring) {
		limit = len(c.ring)
	}
	out := make([]Decision, 0, limit)
	for i := len(c.ring) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, c.ring[i])
	}
	return out
}

// isTradeBuy 是否"买入/开仓"方向信号（仅此类参与准入+持续性裁定）。
// 做多 buy 与 买入 兼容两代 Action 写法。
func isTradeBuy(s combat_agent.Signal) bool {
	if s.Direction == "做空" {
		return false // 卖出平多/做空开仓均不走多头白名单（做空受全局开关独立门控）
	}
	return s.Action == "buy" || s.Action == "买入"
}

// inStringList 精确匹配列表成员（板块名中文精确比对，无后缀语义）。
func inStringList(list []string, v string) bool {
	for _, x := range list {
		if strings.TrimSpace(x) == v {
			return true
		}
	}
	return false
}

// maxConfirmWindow 探针最长存活窗（超龄僵尸清理）：取两窗较大 + 5min 余量。
func maxConfirmWindow(d config.DisciplineConfig) time.Duration {
	low := time.Duration(d.BuyConfirmMin) * time.Minute
	high := time.Duration(d.BuyConfirmHighSec) * time.Second
	if high > low {
		low = high
	}
	return low + 5*time.Minute
}

// highConfThreshold 高置信阈值归一（默认 85 百分数）。
func highConfThreshold(d config.DisciplineConfig) float64 {
	if d.HighConfThreshold <= 0 {
		return 85
	}
	return d.HighConfThreshold
}

// SetSectorDeltaFn §FLOW-MONEY 注入逐票板块 delta 解析器（nil=板块腿弃权）。
// fn(code) 返回该票所属行业板块的当日资金流 delta∈[-1,1] 与是否可得；NaN 视为不可得。
func (c *Controller) SetSectorDeltaFn(fn func(code string) (float64, bool)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sectorDeltaFn = fn
}

// SetSectorQuadrantDeltaFn §SECTOR-FACTOR 注入逐票板块象限 state 解析器（nil = 弃权）。
// fn(code) 返回该票所属板块的四象限离散 delta∈{+1,+0.3,0,−1} 与是否可得；NaN 视为不可得。
// English: inject the per-code sector-quadrant delta resolver (nil = abstain; NaN = abstain).
func (c *Controller) SetSectorQuadrantDeltaFn(fn func(code string) (float64, bool)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sectorQuadrantDeltaFn = fn
}

// ComputeSizingWithSector 与 ComputeSizing 完全相同，只是先把板块四象限 delta 注入 sig.Meta。
// d 为 NaN / 开关全关 → 不注入（因子结构性弃权，绝不把"不知道"写成中性 0）。
// 门条件与 applySizing 的注入腿同一条（On() || ObserveOn()），但**不复制** applySizing 的
// EnabledOn() 早退 —— 影子读数的职责是"因子会缩多少"，不是"今天真下发了多少"
// （两者差异由日志里已有的 enabled=/shadow= 两个读数区分）。
// 放 signalctl 包内（与 withMetaDelta 同文件），**只给 regimeShadowReadout 用**；
// applySizing 继续走 ComputeSizingWithBlend + 自己的注入（它要过 flow 注入，顺序不能挪，见 §4.3）。
// English: identical to ComputeSizing but injects the sector-quadrant delta first; used only by the
// shadow readout so P0 baselines stay byte-identical while the switches are off.
func ComputeSizingWithSector(r Regime, sig combat_agent.Signal, d float64) SizingResult {
	if (r.SizeCfg.SectorFactorOn() || r.SizeCfg.SectorFactorObserveOn()) && !math.IsNaN(d) {
		sig = withMetaDelta(sig, MetaSectorQuadrantDelta, d)
	}
	return ComputeSizing(r, sig)
}

// withMetaDelta 拷贝 sig.Meta 并写入单个 delta 键（不覆盖已有键、不污染原 sig）。
// English: copy-on-write single delta injection into the signal's Meta map.
func withMetaDelta(sig combat_agent.Signal, key string, v float64) combat_agent.Signal {
	m := make(map[string]float64, len(sig.Meta)+1)
	for k, val := range sig.Meta {
		m[k] = val
	}
	if _, ok := m[key]; !ok {
		m[key] = v
	}
	sig.Meta = m
	return sig
}
