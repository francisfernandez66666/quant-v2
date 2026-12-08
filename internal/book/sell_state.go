// 本文件承载卖出裁决的**状态所有权**（§POSITION-LAYER B4；B5 的引擎侧 T 账本不在本批范围）。
//
// 边界：这里只持有"跨轮的账"（判定线、首触、结算点、利润锚、确认态），
// 判定算法（sellProbe 及其参数装配）仍留在 signalctl，通过下面的接口读写这份账。
// 这样切的是所有权而不是算法：状态从 Controller 的私有字段迁到持仓层，
// 引擎重启/账号切换的清理口、live/paper 的隔离键都收在 Book 一处；
// 而裁决内核 sellProbe 本体一行不改，既有用例的断言逐字不动。
//
// 为什么键与状态都带通道维度：实盘/纸面共用同一套控制器，状态必须天然隔离，
// 否则纸面的观察窗会替实盘挡掉一次处置（或反过来让实盘吃到纸面的锚点）。
package book

import (
	"sync"
	"time"
)

// Channel 消费通道：实盘 / 模拟盘。一个裁决在两通道各有独立状态与出口。
// 通道原本是 signalctl 的私有维度，随状态所有权一起落到持仓层；
// signalctl 用类型别名对外保持 signalctl.Channel 的原名（外部调用点零改动）。
type Channel string

const (
	// ChannelLive 实盘通道：状态驱动真实下单执行器。
	ChannelLive Channel = "live"
	// ChannelPaper 模拟盘通道：状态仅驱动纸面撮合，不影响实盘。
	ChannelPaper Channel = "paper"
)

// SellLine 单持仓当前锁定的判定线类型。
// 枚举值与历史上 signalctl.SellLine 逐字相同（含"追加在末尾"的减仓线）：
// 这些数字只在本进程内存里流转，但任何按数字落盘/对照的旧读数都不许静默改义。
type SellLine int

const (
	// SellLineNone 未命中任何判定线。
	SellLineNone SellLine = iota
	// SellLineStopLoss 止损线（浮亏 ≥ StopLossPct）。
	SellLineStopLoss
	// SellLineTakeProfit 止盈线（盈利 ≥ TakeProfitPct）。
	SellLineTakeProfit
	// SellLineTrail 移动止盈线（有利润后自最高价回撤 ≥ MaxPullbackPct）。
	SellLineTrail
	// SellLineDeepBreach 深破兜底（浮亏 ≥ StopLossPct×DeepStopMult）。
	SellLineDeepBreach
	// SellLineReduce 减仓线（浮亏 ≥ ReducePct，默认 −4）——阶梯的第一级。
	// 追加在末尾而不是插在止损后面：保持既有枚举值不变。
	SellLineReduce
	// SellLineClear 尾随清仓线（峰值已武装 ≥ PeakArmPct 后，自峰值回撤 ≥ ClearRetracePct）。
	// 与移动止盈的区别是**不要求浮盈**：跌破成本后它仍然是唯一还在的保护腿
	// （2026-12-08 000995：跌停 −1.88% 时三条线一条没碰，就是因为缺这一条）。
	// 追加在末尾，既有枚举值不变。
	SellLineClear
)

// String 判定线中文名（留痕/理由文案用）。
func (l SellLine) String() string {
	switch l {
	case SellLineStopLoss:
		return "止损线"
	case SellLineTakeProfit:
		return "止盈线"
	case SellLineTrail:
		return "移动止盈"
	case SellLineDeepBreach:
		return "深破兜底"
	case SellLineReduce:
		return "减仓线"
	case SellLineClear:
		return "尾随清仓"
	default:
		return "未触线"
	}
}

// SellKey 卖出状态键：(通道, 账号, 代码)。
// 与买入探针同构，live/paper 与多账号共享引擎时天然隔离。
// 三个字段导出是必要的：signalctl 属于另一个包，跨包构造键必须带字段名（vet 的硬要求）。
type SellKey struct {
	Ch      Channel
	Account string
	Code    string
}

// SellState 单持仓跨轮卖出状态（原 signalctl.sellState 的继承者）。
// 字段名、类型、含义逐字保留：判定内核是在原指针上原地修改的，
// 任何字段改名/改型都会让"比较旧快照找跃迁"的锁失效。
type SellState struct {
	Line        SellLine
	FirstTouch  time.Time
	SettleStart time.Time // 当前结算点（固定栅格，不随价格滚动重置；解锁时清零）
	WindowMin   int
	Settled     bool
	Confirmed   bool
	// ConfirmedAction 确认时固化的处置动作（close/trim）。重放必须与首结论逐字节一致——
	// 旧实现按当前价重算 trim/close，价格更深会把半平翻成全平，执行层幂等语义被破坏。
	ConfirmedAction string
	// ConfirmedAt 结论确认发生的时刻——重放新鲜度闸的判据（只重放确认当日）。
	ConfirmedAt time.Time
	// HighPrice 持仓期最高价（利润锚）。内核每轮自抬，解锁观察窗时也不清零——
	// 重新越线时移动止盈仍按真实峰值算。
	HighPrice float64
	// Extends 已延持次数。信号位移退役后恒为 0，字段保留只为兼容存量读数与旧断言。
	Extends int
	// ShiftDir 最近一轮生效的信号位移方向（+1 做多 / -1 做空 / 0 无信号）。
	ShiftDir int
	// ShiftCapped 最近一轮位移是否撞到封顶（清仓 1 个点 / 总量 3 个点）。
	ShiftCapped bool
}

// SellStateStore 卖出状态账的读写口（Controller 只持本接口，不再持 map）。
//
// Update 把"读旧值 → 判定内核原地改 → 写回"圈在同一把锁里：
// 判定内核拿到的就是账里的同一个指针，这与改造前"先取指针、原地改、再放回"逐字等价，
// 但锁的边界从 Controller 挪到了持仓层。fn 返回 (状态, 是否写回)：
// 不可裁决轮次（无效价格）应当原样不动，首见不可裁决则不许建僵尸记录。
type SellStateStore interface {
	Update(key SellKey, fn func(*SellState) (*SellState, bool))
	State(key SellKey) *SellState
	Prune(match func(SellKey) bool)
	Reset()
	Len() int
}

// SellStateLedger 内存版卖出状态账（B4 的落点）。
// 同进程状态、重启即清——与改造前 Controller 里的 map 语义一致，不引入持久化。
type SellStateLedger struct {
	mu     sync.Mutex
	states map[SellKey]*SellState
}

// NewSellStateLedger 建一本空的卖出状态账。
func NewSellStateLedger() *SellStateLedger {
	return &SellStateLedger{states: make(map[SellKey]*SellState)}
}

// Update 在锁内对一条状态读改写（详见 SellStateStore 的接口注释）。
func (l *SellStateLedger) Update(key SellKey, fn func(*SellState) (*SellState, bool)) {
	if l == nil || fn == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.states == nil {
		l.states = make(map[SellKey]*SellState)
	}
	old := l.states[key]
	next, write := fn(old)
	if !write {
		return
	}
	if next == nil {
		delete(l.states, key)
		return
	}
	l.states[key] = next
}

// State 只读回一条状态；缺键返回 nil。返回的是账里的指针，调用方不得越过裁决擅自改它。
func (l *SellStateLedger) State(key SellKey) *SellState {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.states[key]
}

// Prune 清理满足条件的键（平仓/换仓只删目标通道与账号，其余账不动）。
func (l *SellStateLedger) Prune(match func(SellKey) bool) {
	if l == nil || match == nil || len(l.states) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for k := range l.states {
		if match(k) {
			delete(l.states, k)
		}
	}
}

// Reset 清空全部状态（引擎重启/账号切换用；nil 安全）。
func (l *SellStateLedger) Reset() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.states = nil
}

// Len 当前账里的状态条数（读数/夹具用）。
func (l *SellStateLedger) Len() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.states)
}
