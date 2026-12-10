// sell_test.go — 卖出统一裁决内核（sell.go）分支矩阵测试（§SELLPOINT-UNIFY 2026-09-21）。
//
// 覆盖基准（docs/REFACTOR_UNIFIED_SELL_20260921.md §六/§七 owner 拍板语义）：
//   - 语义①：触止损线 + 利空双源验证 = 当轮即时硬清；单源/未验证利空无硬清资格；
//   - 语义②：延持只认「新鲜做多信号」（利空延持方向写反的旧缺陷回归锁）；
//   - 边界④：深破窗结算无条件全平，无视任何信号；
//   - 边界⑤：首触锁定判定线与固定栅格结算点，不随价格波动滚动；
//   - 边界⑥：做多信号超 SellSignalMaxAgeSec 视为无信号，不得延持；
//   - 旧缺陷b回归锁：延持后状态机持续运转——信号消失必处置，绝不永久失明。
package signalctl

import (
	"testing"
	"time"

	"quant-trading-v2/internal/config"
)

// sellTestLoc 北京时间锚（结算栅格以 09:30 为原点，测试须用可预期时区）。
var sellTestLoc = time.FixedZone("CST", 8*3600)

// st time 测试时刻快捷构造。
func st(h, m int) time.Time {
	return time.Date(2026, 9, 21, h, m, 0, 0, sellTestLoc)
}

// sellIn 构造单轮探针输入：成本固定 10 元，price 为现价。
func sellIn(code string, price float64) SellInput {
	return SellInput{Code: code, EntryPrice: 10, CurPrice: price}
}

// freshBull 活跃且新鲜的做多信号。
func freshBull(now time.Time) SignalFresh {
	return SignalFresh{Active: true, At: now}
}

// judge 用默认纪律参数跑一轮裁决。
// §14.1（2026-12-10）起出厂 TakeProfitPct=0（固定止盈默认关闭），而本文件的用例矩阵
// 建立在「显式 15% 止盈」这套历史上仍然合法的配置之上（内核依旧尊重账号显式值），
// 故夹具显式写回 15；测「关闭态」的用例请用空 Policy 单独写。
//
// §CLOUD-BOX-UNIFY ITEM-8（2026-12-10）：出厂 DeepStopMult 0＝深破腿取消。本文件多条用例
// （TestSellDeepBreach*）测的是「深破升级/全平」这条**合法可选**行为，需显式写回 2 才复现；
// 测「关闭态」的用例见 sell_deep_breach_off_20261210_test.go。
func judge(c *Controller, code string, in SellInput, now time.Time) *SellDisposal {
	return c.JudgeSell(ChannelLive, "u1", in, Policy{
		Discipline: config.DisciplineConfig{TakeProfitPct: 15, DeepStopMult: 2},
	}, now)
}

// sellStateOf 夹具直读 book 账本：只换访问方式（map 下标 → 账本读口），断言不变。
func sellStateOf(c *Controller, key sellKey) (*sellState, bool) {
	st := c.sellStatesFor().State(key)
	return st, st != nil
}

// sellStatesLen 夹具读账本条数（改的只是访问方式）。
func sellStatesLen(c *Controller) int {
	return c.sellStatesFor().Len()
}

// stateOf 取内部状态（同包测试特权）。
func stateOf(t *testing.T, c *Controller, code string) *sellState {
	t.Helper()
	s, ok := sellStateOf(c, sellKey{Ch: ChannelLive, Account: "u1", Code: code})
	if !ok {
		t.Fatalf("代码 %s 无裁决状态", code)
	}
	return s
}

// TestSellReduceWindowSettleTrim §STOP-LADDER 第一级：减仓线（−3%）触线进入观察窗，
// 窗结算无信号 → 半平（trim）；止损清仓线（−6%）则是整仓离场（见 TestSellStopLossWindowSettleClose）。
// 09:30 锚定 15 分钟窗：10:00 首触 → 结算点 10:15。
func TestSellReduceWindowSettleTrim(t *testing.T) {
	c := New()
	in := sellIn("600001", 9.55) // -3.5% 触 −3 减仓线（未到 −6 清仓线）
	if d := judge(c, "600001", in, st(10, 0)); d != nil {
		t.Fatalf("首触不应即卖，得 %+v", d)
	}
	s := stateOf(t, c, "600001")
	if s.Line != SellLineReduce || !s.SettleStart.Equal(st(10, 15)) {
		t.Fatalf("首触锁定异常: %+v", s)
	}
	d := judge(c, "600001", in, st(10, 15))
	if d == nil || d.Action != SellActionTrim {
		t.Fatalf("窗结算无信号应半平，得 %+v", d)
	}
	// 留痕：处置必入裁定环（Stage=sell_discipline, Verdict=pass）。
	rec := c.Recent(5)
	found := false
	for _, r := range rec {
		if r.Stage == StageSell && r.Code == "600001" && r.Verdict == VerdictPass {
			found = true
		}
	}
	if !found {
		t.Fatal("处置未留痕")
	}
}

// TestSellStopLossWindowSettleClose §STOP-LADDER 第二级：清仓线同样走观察窗（过滤插针），
// 窗结算无条件整仓离场。
//
// §SELL-LEG-GUARD D-6（owner 2026-12-01）改口：做多信号现在**参与挪线**（清仓线 −7% → −8%，
// 幅度恒 ≤1 个点），所以"有做多信号仍必须全平"这句旧断言已不成立——信号把线挪开后，价格若回到
// 线内就该解窗（见 `sell_line_shift_20261201_test.go` 的窗解锁用例）。本条只锁"无信号时到点必平"
// 这条地基，以及"线挪开后仍越线就照平"由位移用例覆盖。
func TestSellStopLossWindowSettleClose(t *testing.T) {
	c := New()
	in := sellIn("600001c", 9.25) // −7.5% 触 −7 清仓线
	if d := judge(c, "600001c", in, st(10, 0)); d != nil {
		t.Fatalf("首触不应即卖，得 %+v", d)
	}
	if s := stateOf(t, c, "600001c"); s.Line != SellLineStopLoss || !s.SettleStart.Equal(st(10, 15)) {
		t.Fatalf("清仓线首触锁定异常: %+v", s)
	}
	// 无信号结算轮：无条件全平。
	d := judge(c, "600001c", in, st(10, 15))
	if d == nil || d.Action != SellActionClose || d.Line != SellLineStopLoss {
		t.Fatalf("清仓线窗结算必须无条件全平，得 %+v", d)
	}
}

// TestSellReduceDisabledWhenNotLighterThanStop §STOP-LADDER 两线冲突：减仓线必须**严格轻于**
// 清仓线。撞线（reduce ≥ sl）时该档整个关掉（reduce=0），而不是夹成同一个数——半平与全平落在
// 同一价位上，同一笔输入产出哪个动作就取决于 case 顺序（不可预测、不可复盘）。
// 缺键/0 是另一件事：存量账号的纪律快照没有 reduce_pct，必须兜出厂默认 4（不是"关"）。
func TestSellReduceDisabledWhenNotLighterThanStop(t *testing.T) {
	cases := []struct {
		name       string
		reduce, sl float64
		want       float64
	}{
		{"正常阶梯", 3, 6, 3},
		{"撞线即关档", 6, 6, 0},
		{"更重也关档", 8, 6, 0},
		{"缺键兜默认", 0, 6, 4},
	}
	for _, c := range cases {
		p := sellParamsOf(config.DisciplineConfig{ReducePct: c.reduce, StopLossPct: c.sl})
		if p.reduce != c.want {
			t.Fatalf("%s: reduce=%.2f（want %.2f）——半平/全平不许落在同一价位", c.name, p.reduce, c.want)
		}
	}
	// 关档后的行为：−5% 既不到清仓线也不该有减仓档 ⇒ 不动作；−7% 走清仓线。
	c := New()
	pol := Policy{Discipline: config.DisciplineConfig{ReducePct: 6, StopLossPct: 6}}
	if d := c.JudgeSell(ChannelLive, "u1", sellIn("600051", 9.5), pol, st(10, 0)); d != nil {
		t.Fatalf("撞线关档后 −5%% 不该有任何处置，得 %+v", d)
	}
	if d := c.JudgeSell(ChannelLive, "u1", sellIn("600052", 9.25), pol, st(10, 0)); d != nil {
		t.Fatalf("清仓线首触也不该即卖（仍走观察窗），得 %+v", d)
	}
	if s := stateOf(t, c, "600052"); s.Line != SellLineStopLoss {
		t.Fatalf("−7%% 应锁清仓线（关档不等于关清仓），得 %v", s.Line)
	}
}

// TestSellTakeProfitFreshBullExtendsNoWindow 止盈线 + 新鲜做多信号 → 延持且不开窗（旧口径）。
// At 零值（未注入时刻）按新鲜放行，仅限测试/存量装配。
func TestSellTakeProfitFreshBullExtendsNoWindow(t *testing.T) {
	c := New()
	now := st(10, 0)
	in := sellIn("600002", 11.6) // +16% ≥ 止盈 15
	in.Bull = freshBull(now)
	if d := judge(c, "600002", in, now); d != nil {
		t.Fatalf("止盈+做多信号应延持，得 %+v", d)
	}
	s := stateOf(t, c, "600002")
	if s.Line != SellLineNone {
		t.Fatalf("止盈延持不应开窗，得线 %v", s.Line)
	}
	// 信号消失 → 下一轮才首触开窗。
	in2 := sellIn("600002", 11.6)
	if d := judge(c, "600002", in2, st(10, 5)); d != nil {
		t.Fatalf("首触轮不应处置，得 %+v", d)
	}
	s = stateOf(t, c, "600002")
	if s.Line != SellLineTakeProfit {
		t.Fatalf("信号消失应锁定止盈线，得 %v", s.Line)
	}
	// 零时刻宽松：At 零值按不过期。
	c2 := New()
	in3 := sellIn("600003", 11.6)
	in3.Bull = SignalFresh{Active: true}
	if d := judge(c2, "600003", in3, now); d != nil {
		t.Fatalf("At 零值应按新鲜延持，得 %+v", d)
	}
}

// TestSellBearDualImmediateHardClear 语义①：触止损线 + 双源验证利空 → 当轮全平，不等窗。
func TestSellBearDualImmediateHardClear(t *testing.T) {
	c := New()
	in := sellIn("600004", 9.25)
	in.Bear = BearConfirm{Hit: true, Verified: BearVerifiedDual}
	d := judge(c, "600004", in, st(10, 0))
	if d == nil || d.Action != SellActionClose {
		t.Fatalf("利空双源+触线应即时全平，得 %+v", d)
	}
	if !containsStr(d.Reason, "双源") {
		t.Fatalf("即时硬清理由应注明双源，得 %q", d.Reason)
	}
	// 未触线的利空（−4% 在 −6 线内）无处置资格。
	c2 := New()
	in2 := sellIn("600005", 9.6)
	in2.Bear = BearConfirm{Hit: true, Verified: BearVerifiedDual}
	if d2 := judge(c2, "600005", in2, st(10, 0)); d2 != nil {
		t.Fatalf("未触线利空不得处置，得 %+v", d2)
	}
}

// TestSellBearSingleNoHardClear 验证不足双源（单源/未验证）→ 无即时硬清资格，走正常窗。
// 旧缺陷a回归锁的另一面：延持只认做多——利空命中不得把结算推向延持。
func TestSellBearSingleNoHardClear(t *testing.T) {
	for _, level := range []string{BearVerifiedSingle, BearUnverified, ""} {
		c := New()
		in := sellIn("600006", 9.25)
		in.Bear = BearConfirm{Hit: true, Verified: level}
		if d := judge(c, "600006", in, st(10, 0)); d != nil {
			t.Fatalf("等级 %q 不应即时硬清，得 %+v", level, d)
		}
		// 窗结算：只有利空、没有做多 → 照常处置（清仓线=全平），绝不因利空延持。
		if d := judge(c, "600006", in, st(10, 15)); d == nil || d.Action != SellActionClose {
			t.Fatalf("等级 %q 窗结算应处置，得 %+v", level, d)
		}
	}
}

// TestSellStaleBullNoShift 边界⑥：做多信号超龄（默认 300s）按无信号处理——**不位移**，
// 窗结算照常处置。位移与"信号是否新鲜"共用同一个窗口：超龄的信号既不能延持，也不能挪线。
func TestSellStaleBullNoShift(t *testing.T) {
	c := New()
	in := sellIn("600007", 9.55) // −4.5%：减仓线
	if d := judge(c, "600007", in, st(10, 0)); d != nil {
		t.Fatalf("首触不应处置，得 %+v", d)
	}
	// 10:15 结算：信号产出时刻 10:05（10 分钟前 > 5 分钟上限）→ 陈旧，不位移。
	in.Bull = freshBull(st(10, 5))
	if d := judge(c, "600007", in, st(10, 15)); d == nil || d.Action != SellActionTrim {
		t.Fatalf("超龄做多信号不得位移，结算应半平，得 %+v", d)
	}
	if s := stateOf(t, c, "600007"); s.ShiftDir != 0 {
		t.Fatalf("超龄信号不得位移（ShiftDir 应为 0），得 %d", s.ShiftDir)
	}
	// 对照：信号产出 10:11（4 分钟前 ≤ 5 分钟上限）→ 新鲜 ⇒ 减仓线挪到 −5%，现价 −4.5% 回到线内 ⇒ 解窗。
	c2 := New()
	if d := judge(c2, "600007b", sellIn("600007b", 9.55), st(10, 0)); d != nil {
		t.Fatalf("对照轮首触不应处置，得 %+v", d)
	}
	in2 := sellIn("600007b", 9.55)
	in2.Bull = freshBull(st(10, 11))
	if d := judge(c2, "600007b", in2, st(10, 15)); d != nil {
		t.Fatalf("新鲜信号把线挪开后现价回到线内，不应处置，得 %+v", d)
	}
	if s := stateOf(t, c2, "600007b"); s.ShiftDir != 1 || s.Line != SellLineNone {
		t.Fatalf("新鲜信号应位移并解窗，得 %+v", s)
	}
}

// TestSellShiftThenSettleDisposes 旧缺陷b回归锁（位移版）：信号把线挪开 ⇒ 解窗，状态机持续运转——
// 下一轮信号消失、价格仍越线 ⇒ 重新开窗，到点必须处置，绝不「解窗一次永久失明」。
func TestSellShiftThenSettleDisposes(t *testing.T) {
	c := New()
	in := sellIn("600008", 9.55)      // −4.5%：减仓线
	judge(c, "600008", in, st(10, 0)) // 首触，结算点 10:15
	// 10:15 遇新鲜做多 → 减仓线挪到 −5%，现价回到线内 ⇒ 解窗（不处置）。
	in1 := in
	in1.Bull = freshBull(st(10, 15))
	if d := judge(c, "600008", in1, st(10, 15)); d != nil {
		t.Fatalf("位移后现价回到线内不应处置，得 %+v", d)
	}
	s := stateOf(t, c, "600008")
	if s.Line != SellLineNone || s.Settled || s.Extends != 0 {
		t.Fatalf("解窗后应为未触线、未结算、零延持: %+v", s)
	}
	// 10:30 信号消失、价格仍越线 ⇒ 重新开窗（结算点 10:45）。
	if d := judge(c, "600008", in, st(10, 30)); d != nil {
		t.Fatalf("重新首触不应处置，得 %+v", d)
	}
	if got := stateOf(t, c, "600008").SettleStart; !got.Equal(st(10, 45)) {
		t.Fatalf("重新越线应新开 15 分钟窗（10:45），得 %v", got)
	}
	// 10:45 信号仍无 → 必须处置。
	if d := judge(c, "600008", in, st(10, 45)); d == nil || d.Action != SellActionTrim {
		t.Fatalf("解窗后信号消失必须处置，得 %+v", d)
	}
}

// TestSellDeepBreachUnconditional 边界④：深破线（跟着位移后的清仓线走，做多 2*8=16）无条件全平，
// 无视做多信号——它是单向棘轮，信号既挪不开也解不了。
func TestSellDeepBreachUnconditional(t *testing.T) {
	// 做多信号在场 + −17%（深破 −16% 的外侧）⇒ 照样锁深破、到点全平。
	c := New()
	in := sellIn("600009", 8.3) // −17%
	in.Bull = freshBull(st(10, 0))
	if d := judge(c, "600009", in, st(10, 0)); d != nil {
		t.Fatalf("首触不应处置，得 %+v", d)
	}
	if s := stateOf(t, c, "600009"); s.Line != SellLineDeepBreach {
		t.Fatalf("−17%% 应锁定深破线（做多位移后 −16%%），得 %v", s.Line)
	}
	in.Bull = freshBull(st(10, 15))
	d := judge(c, "600009", in, st(10, 15))
	if d == nil || d.Action != SellActionClose || d.Line != SellLineDeepBreach {
		t.Fatalf("深破结算必须无条件全平，得 %+v", d)
	}
	// 窗内利空升级双源 → 即时硬清同样生效（结算前当轮即拦）。
	c2 := New()
	judge(c2, "600010", sellIn("600010", 9.55), st(10, 0))
	bearNow := sellIn("600010", 9.0) // −10%：清仓线内 + 双源利空
	bearNow.Bear = BearConfirm{Hit: true, Verified: BearVerifiedDual}
	if d := judge(c2, "600010", bearNow, st(10, 20)); d == nil || d.Action != SellActionClose {
		t.Fatalf("窗内触线+双源利空应即时硬清，得 %+v", d)
	}
}

// TestSellFirstTouchFixedGrid 边界⑤：结算点首触锁定在 09:30 栅格，窗内价格反复不滚动、线不解锁。
func TestSellFirstTouchFixedGrid(t *testing.T) {
	c := New()
	in := sellIn("600011", 9.25)
	judge(c, "600011", in, st(10, 0))
	lock := stateOf(t, c, "600011").SettleStart
	// 10:05 价格回血（−2% 脱离触发区）：线仍锁定止损、结算点不动。
	if d := judge(c, "600011", sellIn("600011", 9.8), st(10, 5)); d != nil {
		t.Fatalf("窗内价格回血不应处置，得 %+v", d)
	}
	s := stateOf(t, c, "600011")
	if !s.SettleStart.Equal(lock) || s.Line != SellLineStopLoss {
		t.Fatalf("结算点/判定线必须锁定: %+v", s)
	}
	// 10:10 再跌回 −7%：也不重开新窗（同一结算点强制结算）。
	judge(c, "600011", sellIn("600011", 9.25), st(10, 10))
	if !stateOf(t, c, "600011").SettleStart.Equal(lock) {
		t.Fatal("窗内重复触线不得滚动重置")
	}
	// 10:15 到点强制结算（价格已回到 −2% 也照判——窗固定不无限延）。
	if d := judge(c, "600011", sellIn("600011", 9.8), st(10, 15)); d == nil {
		t.Fatal("到点必须强制结算")
	}
}

// TestSellTrailLine 移动止盈：有利润后自最高价回撤超阈值 → **30 分钟**长窗（§CLOUD-BOX-UNIFY
// ITEM-1：抗插针窗 45→30，与盒子 `sell_confirm_window_cap_min=30` 同一条上限）；做多信号把
// 回撤容忍挪大（7% → 8%），回撤回到线内即解窗（不是"延持一格"）。
//
// 栅格：09:30 起的 30 分钟格。10:00 首触 ⇒ 结算点 10:30；11:00 重新越线 ⇒ 11:30。
func TestSellTrailLine(t *testing.T) {
	c := New()
	in := sellIn("600012", 11.1)
	in.HighPrice = 12 // 最高回撤 7.5% ≥ 7（2026-12-01 由 6 改档），涨幅 11% 未触止盈线
	judge(c, "600012", in, st(10, 0))
	s := stateOf(t, c, "600012")
	if s.Line != SellLineTrail || s.WindowMin != 30 {
		t.Fatalf("应锁定移动止盈+30分钟窗: %+v", s)
	}
	// 结算点 10:00 落下一格 = 10:30；做多信号把回撤容忍挪到 8% ⇒ 7.5% 回到线内 ⇒ 解窗。
	inB := in
	inB.Bull = freshBull(st(10, 30))
	if d := judge(c, "600012", inB, st(10, 30)); d != nil {
		t.Fatalf("位移后回撤回到线内不应处置，得 %+v", d)
	}
	if s := stateOf(t, c, "600012"); s.Line != SellLineNone || s.WindowMin != 0 {
		t.Fatalf("应解除移动止盈观察窗，得 %+v", s)
	}
	// 信号消失后重新越线 ⇒ 新开 30 分钟窗（11:00 落 11:30 栅格点）。
	judge(c, "600012", in, st(11, 0))
	if got := stateOf(t, c, "600012").SettleStart; !got.Equal(st(11, 30)) {
		t.Fatalf("重新越线应新开 30 分钟窗（11:30），得 %v", got)
	}
	// 11:30 无信号 → 止盈全平。
	if d := judge(c, "600012", in, st(11, 30)); d == nil || d.Action != SellActionClose {
		t.Fatalf("移动止盈结算无信号应全平，得 %+v", d)
	}
}

// TestSellConfirmedReplay 已确认处置每轮重放（执行层幂等兜底），动作与首结论一致。
func TestSellConfirmedReplay(t *testing.T) {
	c := New()
	in := sellIn("600013", 9.55)
	judge(c, "600013", in, st(10, 0))
	first := judge(c, "600013", in, st(10, 15)) // trim（减仓线）
	if first == nil {
		t.Fatal("结算未出处置")
	}
	again := judge(c, "600013", sellIn("600013", 9.6), st(10, 20))
	if again == nil || again.Action != SellActionTrim {
		t.Fatalf("确认态重放应保持半平，得 %+v", again)
	}
	// 重放期间更深（−12%，仍在止损带、未到深破 −14）：已确认的减仓仍是 trim，
	// 深破只在未确认前升级线。
	deep := judge(c, "600013", sellIn("600013", 8.8), st(10, 25))
	if deep == nil || deep.Action != SellActionTrim {
		t.Fatalf("已确认处置不得被后续轮次改写，得 %+v", deep)
	}
}

// TestSellDeepBreachUpgradesTakeProfit §C2 反例锁①（2026-09-22 修复批）：止盈锁线期间
// 砸穿深破线必须无条件升级全清——旧实现升级判定只认 StopLoss，止盈线下深破落到
// bullLive 延持，边界④被架空（FIX#12 事故形态）。
// 深破线随位移后的清仓线走（做多 2*8=16），夹具用 −17% 才落在深破外侧。
// English: §C2 lock① — deep breach upgrades ANY locked line (take-profit shown here).
func TestSellDeepBreachUpgradesTakeProfit(t *testing.T) {
	c := New()
	judge(c, "600031", sellIn("600031", 11.6), st(10, 0)) // +16% 无做多 → 首触止盈线，结算点 10:15
	if s := stateOf(t, c, "600031"); s.Line != SellLineTakeProfit {
		t.Fatalf("应锁定止盈线, got %v", s.Line)
	}
	deep := sellIn("600031", 8.3) // −17% ≤ 深破 −16（做多位移后）
	deep.Bull = freshBull(st(10, 15))
	d := judge(c, "600031", deep, st(10, 15))
	if d == nil || d.Action != SellActionClose || d.Line != SellLineDeepBreach {
		t.Fatalf("止盈窗内砸穿深破应升级并无条件全平（有做多也不行），得 %+v", d)
	}
}

// TestSellDeepBreachUpgradesTrail §C2 反例锁②：移动止盈锁线砸穿深破同样升级全清。
// 夹具用 −17%（做多位移后深破 −16%）——8.4 的 −16% 会踩浮点边界，判不出深破。
func TestSellDeepBreachUpgradesTrail(t *testing.T) {
	c := New()
	in := sellIn("600032", 11.1)
	in.HighPrice = 12 // 有利润回撤 7.5% ≥ 7 → 移动止盈观察窗，结算点 10:00 落下一格 = 10:30
	judge(c, "600032", in, st(10, 0))
	if s := stateOf(t, c, "600032"); s.Line != SellLineTrail {
		t.Fatalf("应锁定移动止盈线, got %v", s.Line)
	}
	// §CLOUD-BOX-UNIFY ITEM-1：移动止盈窗 45→30 ⇒ 结算点从 10:15 挪到 10:30。
	// 夹具仍须落在**窗内**（10:30 之前）才叫"砸穿"，否则测到的是结算而不是升级。
	deep := sellIn("600032", 8.3) // −17% ≤ 深破 −16
	deep.Bull = freshBull(st(10, 20))
	if d := judge(c, "600032", deep, st(10, 20)); d != nil {
		t.Fatalf("窗内升级轮未到结算点不应处置，得 %+v", d)
	}
	if s := stateOf(t, c, "600032"); s.Line != SellLineDeepBreach {
		t.Fatalf("窗内砸穿深破应把线型升级为深破, got %v", s.Line)
	}
	d := judge(c, "600032", deep, st(10, 30))
	if d == nil || d.Action != SellActionClose || d.Line != SellLineDeepBreach {
		t.Fatalf("移动止盈窗内砸穿深破应升级并无条件全平，得 %+v", d)
	}
}

// TestSellDeepBreachUpgradeIsOneWay §C2 反例锁③：升级是单向棘轮——窗内砸穿即覆写
// DeepBreach（未到结算点不处置），价格回血到 −10% 不得回退线型，结算照旧无条件全清。
func TestSellDeepBreachUpgradeIsOneWay(t *testing.T) {
	c := New()
	judge(c, "600033", sellIn("600033", 11.6), st(10, 0)) // 止盈窗，结算点 10:15
	if d := judge(c, "600033", sellIn("600033", 8.5), st(10, 5)); d != nil {
		t.Fatalf("窗内升级轮未到结算点不应处置，得 %+v", d)
	}
	if s := stateOf(t, c, "600033"); s.Line != SellLineDeepBreach {
		t.Fatalf("砸穿当轮即应升级深破, got %v", s.Line)
	}
	judge(c, "600033", sellIn("600033", 9.0), st(10, 10)) // 回血 −10%：本轮判定为止损级，线型不回退
	if s := stateOf(t, c, "600033"); s.Line != SellLineDeepBreach {
		t.Fatalf("回血不得把深破线改回任何浅线（单向棘轮）, got %v", s.Line)
	}
	in := sellIn("600033", 9.0)
	in.Bull = freshBull(st(10, 15))
	d := judge(c, "600033", in, st(10, 15))
	if d == nil || d.Action != SellActionClose || d.Line != SellLineDeepBreach {
		t.Fatalf("升级后结算应无条件全平（新鲜做多也不行），得 %+v", d)
	}
}

// TestSellInvalidPriceNoConclusion 停牌/行情缺失（价格非法）→ 不下结论且状态原样保留。
func TestSellInvalidPriceNoConclusion(t *testing.T) {
	c := New()
	in := sellIn("600014", 9.25)
	judge(c, "600014", in, st(10, 0))
	lock := stateOf(t, c, "600014").SettleStart
	if d := judge(c, "600014", sellIn("600014", 0), st(10, 15)); d != nil {
		t.Fatalf("无效价格不得处置，得 %+v", d)
	}
	if !stateOf(t, c, "600014").SettleStart.Equal(lock) {
		t.Fatal("无效价格轮不得改动状态")
	}
	// 新代码首见无效价：不落状态（不建僵尸记录）。
	if d := judge(c, "600015", sellIn("600015", 0), st(10, 0)); d != nil {
		t.Fatal("无效价格不应建态")
	}
	if _, ok := sellStateOf(c, sellKey{Ch: ChannelLive, Account: "u1", Code: "600015"}); ok {
		t.Fatal("无效价格首见不得落状态")
	}
}

// TestSellPruneAndReset 平仓清理与全量重置：只删目标通道/账号，其余不受影响。
func TestSellPruneAndReset(t *testing.T) {
	c := New()
	judge(c, "600021", sellIn("600021", 9.25), st(10, 0))
	c.JudgeSell(ChannelPaper, "u1", sellIn("600021", 9.25), Policy{}, st(10, 0))
	c.JudgeSell(ChannelLive, "u2", sellIn("600022", 9.25), Policy{}, st(10, 0))
	c.PruneSellStates(ChannelLive, "u1", map[string]bool{"600099": true})
	if _, ok := sellStateOf(c, sellKey{Ch: ChannelLive, Account: "u1", Code: "600021"}); ok {
		t.Fatal("live/u1 已不在持仓应被清理")
	}
	if _, ok := sellStateOf(c, sellKey{Ch: ChannelPaper, Account: "u1", Code: "600021"}); !ok {
		t.Fatal("paper 通道状态不得被 live 清理误删")
	}
	if _, ok := sellStateOf(c, sellKey{Ch: ChannelLive, Account: "u2", Code: "600022"}); !ok {
		t.Fatal("其他账号状态不得被误删")
	}
	c.ResetSell()
	if sellStatesLen(c) != 0 {
		t.Fatal("ResetSell 应清空全部状态")
	}
}

// TestSellParamsFromConfig 前端纪律参数热改生效（自定义线/窗/信号新鲜期）。
func TestSellParamsFromConfig(t *testing.T) {
	c := New()
	pol := Policy{Discipline: config.DisciplineConfig{
		StopLossPct: 3, ReducePct: 1.5, TakeProfitPct: 8, MaxPullbackPct: 4, DeepStopMult: 3,
		ExitConfirmMin: 30, TrailConfirmMin: 60, SellSignalMaxAgeSec: 60,
	}}
	// −2.5% 落在自定义减仓线 −1.5%（未到清仓线 −3%）：触线。
	if d := c.JudgeSell(ChannelLive, "u1", sellIn("600031", 9.75), pol, st(10, 0)); d != nil {
		t.Fatalf("首触不应即卖，得 %+v", d)
	}
	// 信号产出已 5 分钟 > 60s 新鲜期 → 不延持，30 分钟窗（10:00→结算点 10:30）到点即判。
	in := sellIn("600031", 9.75)
	in.Bull = freshBull(st(10, 29))
	if d := c.JudgeSell(ChannelLive, "u1", in, pol, st(10, 34)); d == nil || d.Action != SellActionTrim {
		t.Fatalf("超新鲜期信号不得延持（自定义 60s），得 %+v", d)
	}
	// 双源利空即时硬清在自定义清仓线 −3% 下同样生效。
	in2 := sellIn("600032", 9.7) // −3% 触清仓线
	in2.Bear = BearConfirm{Hit: true, Verified: BearVerifiedDual}
	if d := c.JudgeSell(ChannelLive, "u1", in2, pol, st(10, 0)); d == nil || d.Action != SellActionClose {
		t.Fatalf("自定义参数下双源利空应即时硬清，得 %+v", d)
	}
}

// containsStr 轻量子串断言（避免测试引 strings 依赖歧义）。
func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// TestSellTransitionRecords §H2（2026-09-22 修复批）反例锁：跃迁留痕必须逐跳入环——
// 首触进窗(hold) → 窗内重复轮(不留痕防刷屏) → 信号位移解窗(hold) → 重新首触(hold) → 结算(pass)，
// 共 3 条 hold + 1 条 pass。旧实现 sellProbe 原地改指针后拿 prev==st 自比较，中段跃迁恒判
// 「无变化」不入环，观察面对"线被挪开/窗被解除"全盲。
// English: §H2 regression — every state transition (first-touch, shift-release, re-touch) must
// enter the decision ring; duplicate in-window rounds stay silent.
func TestSellTransitionRecords(t *testing.T) {
	c := New()
	judge(c, "600041", sellIn("600041", 9.55), st(10, 0)) // 首触锁减仓线 → hold ①
	judge(c, "600041", sellIn("600041", 9.55), st(10, 5)) // 窗内重复轮 → 不留痕
	shift := sellIn("600041", 9.55)
	shift.Bull = freshBull(st(10, 15))
	judge(c, "600041", shift, st(10, 15))                  // 位移解窗 → hold ②
	judge(c, "600041", sellIn("600041", 9.55), st(10, 30)) // 信号消失重新首触 → hold ③
	judge(c, "600041", sellIn("600041", 9.55), st(10, 45)) // 结算 trim → pass ①
	var holds, passes int
	for _, r := range c.Recent(20) {
		if r.Stage != StageSell || r.Code != "600041" {
			continue
		}
		switch r.Verdict {
		case VerdictHold:
			holds++
		case VerdictPass:
			passes++
		}
	}
	if holds != 3 || passes != 1 {
		t.Fatalf("跃迁留痕应 首触hold+解窗hold+重触hold+结算pass 共4条（中段跃迁丢失即 §H2 复活），got holds=%d passes=%d", holds, passes)
	}
}
