// cost_basis_20261204_test.go — §COST-BASIS（2026-12-04）成本基准的行为锁。
//
// 三件事（对应方案 §5.5 的第 1/2/3/10 条）：
//   - 加权纯函数：两笔买入 → 含费/不含费两个期望值逐值相等；
//   - 卖出不改单价（移动加权平均法），amount 跟着数量线性缩；
//   - fills 重放与库内成本自洽：写入后重放值必须等于库内值（"屏上 = 重放"这条自洽锁的单元形态）。
package store

import (
	"math"
	"testing"
	"time"
)

func TestWeightedCostTable(t *testing.T) {
	cases := []struct {
		name       string
		prevAmount float64
		prevQty    int
		price      float64
		fee        float64
		qty        int
		want       float64
		ok         bool
	}{
		{"两笔买入-不含费", 1500 * 15.97, 1500, 16.98, 0, 2500, 16.60125, true},
		{"两笔买入-含费37元", 1500 * 15.97, 1500, 16.98, 37, 2500, 16.6105, true},
		{"首仓", 0, 0, 10, 0, 1000, 10, true},
		{"数量为0", 1000, 100, 10, 0, 0, 0, false},
		{"价格为0", 1000, 100, 0, 0, 100, 0, false},
	}
	for _, c := range cases {
		got, ok := WeightedCost(c.prevAmount, c.prevQty, c.price, c.fee, c.qty)
		if ok != c.ok {
			t.Fatalf("%s: ok=%v want %v", c.name, ok, c.ok)
		}
		if ok && math.Abs(got-c.want) > 1e-9 {
			t.Fatalf("%s: got %.6f want %.6f", c.name, got, c.want)
		}
	}
}

func TestRecomputeCostBasisReplay(t *testing.T) {
	db := testDB(t)
	uid := "u_cost"
	day := time.Now().Format("2006-01-02") + " 09:30:00"

	// 买入 1500@15.97（佣金 5）→ 卖出 500 → 再买 2500@16.98（佣金 5）。
	fills := []RealFill{
		{OrderID: "o1", Code: "000995.SZ", Side: "买入", Price: 15.97, Qty: 1500, Fee: 5, TradedAt: day, UserID: uid},
		{OrderID: "o2", Code: "000995.SZ", Side: "卖出", Price: 17.00, Qty: 500, Fee: 5, TradedAt: day, UserID: uid},
		{OrderID: "o3", Code: "000995.SZ", Side: "买入", Price: 16.98, Qty: 2500, Fee: 5, TradedAt: day, UserID: uid},
	}
	for _, f := range fills {
		if err := db.ApplyRealFill(f); err != nil {
			t.Fatalf("apply fill %s: %v", f.OrderID, err)
		}
	}
	p, err := db.RealPositionByCodeForUser(uid, "000995.SZ")
	if err != nil {
		t.Fatalf("read position: %v", err)
	}
	if p.Qty != 3500 {
		t.Fatalf("持仓应为 1500-500+2500=3500，got %d", p.Qty)
	}
	replay, replayQty, ok, err := db.RecomputeCostBasis(uid, "000995.SZ")
	if err != nil || !ok {
		t.Fatalf("重放失败: ok=%v err=%v", ok, err)
	}
	if replayQty != p.Qty {
		t.Fatalf("重放股数应与账上一致: %d vs %d", replayQty, p.Qty)
	}
	// 自洽锁：库内成本必须等于重放值（成交回报路径已把重放写回）。
	if math.Abs(replay-p.CostPrice) > 1e-9 {
		t.Fatalf("库内成本 %.6f 与重放 %.6f 不一致（§COST-BASIS 自洽锁）", p.CostPrice, replay)
	}
	// 卖出不改单价：卖 500 后剩 1000 股，成本额按 1000/1500 缩；
	// 再买 2500@16.98 后按 (剩余成本额 + 新额 + 费) / 3500 摊。
	want := ((1500*15.97+5)*(1000.0/1500.0) + 2500*16.98 + 5) / 3500
	if math.Abs(p.CostPrice-want) > 1e-6 {
		t.Fatalf("加权成本应为 %.6f，got %.6f", want, p.CostPrice)
	}
	if math.Abs(p.Amount-p.CostPrice*float64(p.Qty)) > 1e-6 {
		t.Fatalf("amount 必须 = 成本 × 数量（基数错配会让下一笔加仓从错基数起算），got %.2f", p.Amount)
	}
}

// TestRecomputeCostBasisReplayHuangtai14 §HUANGTAI-P0（2026-12-07）A0-1：
// 000995 的**十四行取证夹具**（含漏回报的 fill 367 / 404 两笔），断言补齐后
// 重放股数 = 4000；成本**按夹具金额算**（不写死 16.6934375 单值），并与屏上值自洽。
//
// 为什么单独一条：原 TestRecomputeCostBasisReplay 是"三笔成交"的最小算例，加进去会把
// 算例语义搅浑；这里保留同一条测试链，用 t.Run 挂上事故取证那一组，读数按夹具推导。
func TestRecomputeCostBasisReplayHuangtai14(t *testing.T) {
	db := testDB(t)
	uid := "u_huangtai14"
	code := "000995.SZ"

	// 14 行 = 10 笔买入 + 4 笔卖出（券商导出是逐笔成交，不是按日汇总）：
	//   买 1500@15.97（含 fill 367 的 100 股）+ 买 2500@16.98（含 fill 404 的 500 股）
	//   + 卖 1000@16.53（两笔各 500）+ 买 1000@16.97。
	// 按 WeightedCost 重放：买入合计 83375，卖出 1000 股后剩 3000 股 / 49803.75，
	// 再买 16970 ⇒ 66773.75 / 4000（本用例的期望值由夹具金额推导，不硬编码）。
	type row struct {
		side  string
		price float64
		qty   int
		at    string
		tid   string
	}
	rows := []row{
		{"买入", 15.97, 600, "2026-12-03 10:01:02", "106000054160001"},
		{"买入", 15.97, 800, "2026-12-03 10:15:11", "106000054160002"},
		{"买入", 15.97, 100, "2026-12-03 14:43:28", "106000054162605"}, // fill 367（曾漏回报）
		{"买入", 16.98, 625, "2026-12-04 10:34:34", "106000026530001"},
		{"买入", 16.98, 625, "2026-12-04 10:41:02", "106000026530002"},
		{"买入", 16.98, 750, "2026-12-04 10:52:47", "106000026530003"},
		{"买入", 16.98, 500, "2026-12-04 11:03:19", "106000026531001"}, // fill 404（曾漏回报）
		{"卖出", 16.53, 250, "2026-12-07 09:35:35", "106000054170001"},
		{"卖出", 16.53, 250, "2026-12-07 09:35:36", "106000054170002"},
		{"卖出", 16.53, 250, "2026-12-07 09:36:10", "106000054170003"},
		{"卖出", 16.53, 250, "2026-12-07 09:36:11", "106000054170004"},
		{"买入", 16.97, 333, "2026-12-07 10:30:00", "106000054180001"},
		{"买入", 16.97, 333, "2026-12-07 10:31:20", "106000054180002"},
		{"买入", 16.97, 334, "2026-12-07 10:32:40", "106000054180003"},
	}
	if len(rows) != 14 {
		t.Fatalf("取证夹具必须是 14 行，got %d", len(rows))
	}
	// 期望值按夹具金额推导（费用为 0 口径；含费只会更高）。
	var buyAmount, sellAmount float64
	var buyQty, sellQty int
	for i, r := range rows {
		if err := db.ApplyRealFill(RealFill{OrderID: "h" + r.tid, Code: code, Side: r.side,
			Price: r.price, Qty: r.qty, TradedAt: r.at, UserID: uid, TradeID: r.tid}); err != nil {
			t.Fatalf("apply row %d: %v", i, err)
		}
		if r.side == "买入" {
			buyAmount += r.price * float64(r.qty)
			buyQty += r.qty
		} else {
			sellAmount += r.price * float64(r.qty)
			sellQty += r.qty
		}
	}
	wantQty := buyQty - sellQty
	if wantQty != 4000 {
		t.Fatalf("夹具净股数应为 4000，got %d", wantQty)
	}
	// 卖出发生在第二批买入之后、第三批买入之前 ⇒ 先按比例扣减，再叠加新买入。
	amountBeforeSell := 1500*15.97 + 2500*16.98
	per := amountBeforeSell / 4000.0
	wantAmount := per*float64(3000) + 1000*16.97
	want := wantAmount / float64(wantQty)
	if math.Abs(sellAmount-16530) > 1e-6 {
		t.Fatalf("卖出金额应为 16530（1000@16.53），got %.2f", sellAmount)
	}
	if math.Abs(buyAmount-83375) > 1e-6 {
		t.Fatalf("买入金额应为 83375，got %.2f", buyAmount)
	}

	replay, replayQty, ok, err := db.RecomputeCostBasis(uid, code)
	if err != nil || !ok {
		t.Fatalf("重放失败: ok=%v err=%v", ok, err)
	}
	if replayQty != 4000 {
		t.Fatalf("补齐后重放股数应为 4000，got %d", replayQty)
	}
	if math.Abs(replay-want) > 1e-9 {
		t.Fatalf("重放成本应为 %.7f（按夹具推导），got %.7f", want, replay)
	}
	// A0-2 行为腿：16.53 的卖出相对重放成本是亏损（止盈腿不该在这条成本上触发）。
	if (16.53-replay)/replay >= 0 {
		t.Fatalf("16.53 相对重放成本 %.7f 应为负收益（事故定性）", replay)
	}
	p, err := db.RealPositionByCodeForUser(uid, code)
	if err != nil {
		t.Fatalf("read position: %v", err)
	}
	if p.Qty != 4000 {
		t.Fatalf("账上股数应为 4000，got %d", p.Qty)
	}
	// 屏上成本 == 重放值（不固定具体数字，锁的是自洽关系）。
	if math.Abs(p.CostPrice-replay) > 1e-9 {
		t.Fatalf("屏上成本 %.7f 必须等于重放值 %.7f", p.CostPrice, replay)
	}
	// A0-2 负锁：错成本 16.480769 不许再被当成止盈分母（它比重放值低 0.21 元）。
	if math.Abs(p.CostPrice-16.480769) < 1e-6 {
		t.Fatalf("屏上成本仍停在事故时的错值 16.480769（补录/重放没生效）")
	}
}

// TestSellKeepsPerShareCost 卖出不改单价（移动加权平均法）——§5.5 第 2 条。
func TestSellKeepsPerShareCost(t *testing.T) {
	db := testDB(t)
	uid := "u_sell_cost"
	day := time.Now().Format("2006-01-02") + " 10:00:00"
	if err := db.ApplyRealFill(RealFill{OrderID: "b1", Code: "600000.SH", Side: "买入",
		Price: 10, Qty: 1000, Fee: 0, TradedAt: day, UserID: uid}); err != nil {
		t.Fatalf("buy: %v", err)
	}
	if err := db.ApplyRealFill(RealFill{OrderID: "s1", Code: "600000.SH", Side: "卖出",
		Price: 12, Qty: 400, Fee: 0, TradedAt: day, UserID: uid}); err != nil {
		t.Fatalf("sell: %v", err)
	}
	p, err := db.RealPositionByCodeForUser(uid, "600000.SH")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if math.Abs(p.CostPrice-10) > 1e-9 {
		t.Fatalf("卖出不得改变每股成本，got %.6f", p.CostPrice)
	}
	if math.Abs(p.Amount-6000) > 1e-6 {
		t.Fatalf("amount 应随数量缩到 6000，got %.2f", p.Amount)
	}
}

// TestScreenCostEqualsReplay §304③（方案自称"最重要一条"）：**屏上下发的成本必须等于
// RecomputeCostBasis 的重放值**（误差 < 0.005），与算例谁对谁错无关——它锁的是"屏上 = 重放"。
// 原门禁只判源码含三个字符串（字面锁），本条是数值级行为腿：
//
//	① 正常成交后读面成本 == 重放值；
//	② 故意把库内 cost_price 写坏（模拟被别的写口改过）⇒ CostDrifts 必须报出该票（漂移可见）；
//	③ 写坏的票重放值仍是真值（巡检拿它当参照）。
func TestScreenCostEqualsReplay(t *testing.T) {
	db := testDB(t)
	uid := "u_screen_replay"
	day := time.Now().Format("2006-01-02") + " 09:30:00"
	// 与 000995 同一组取证 fills（顺序与数量见 TestRecomputeCostBasisReplay）。
	for _, f := range []RealFill{
		{OrderID: "sr1", Code: "000995.SZ", Side: "买入", Price: 15.97, Qty: 1500, Fee: 5, TradedAt: day, UserID: uid},
		{OrderID: "sr2", Code: "000995.SZ", Side: "卖出", Price: 17.00, Qty: 500, Fee: 5, TradedAt: day, UserID: uid},
		{OrderID: "sr3", Code: "000995.SZ", Side: "买入", Price: 16.98, Qty: 2500, Fee: 5, TradedAt: day, UserID: uid},
	} {
		if err := db.ApplyRealFill(f); err != nil {
			t.Fatalf("apply %s: %v", f.OrderID, err)
		}
	}
	// ① 读面（/api/positions/real 取的就是这个字段）成本 == 重放值。
	p, err := db.RealPositionByCodeForUser(uid, "000995.SZ")
	if err != nil {
		t.Fatalf("read position: %v", err)
	}
	replay, _, ok, err := db.RecomputeCostBasis(uid, "000995.SZ")
	if err != nil || !ok {
		t.Fatalf("replay: ok=%v err=%v", ok, err)
	}
	if math.Abs(p.CostPrice-replay) >= 0.005 {
		t.Fatalf("屏上成本 %.6f 与重放 %.6f 差 >=0.005（§304③ 自洽锁）", p.CostPrice, replay)
	}
	// ② 把库内成本写坏（模拟另一个写口按旧基数重算过）⇒ 巡检必须报出。
	if _, err := db.db.Exec(`UPDATE real_positions SET cost_price=16.0 WHERE ts_code=? AND (user_id='' OR user_id=?)`,
		"000995.SZ", uid); err != nil {
		t.Fatalf("corrupt cost: %v", err)
	}
	rows, err := db.CostDrifts(uid, 5)
	if err != nil {
		t.Fatalf("cost drifts: %v", err)
	}
	found := false
	for _, r := range rows {
		if r.Code == "000995.SZ" {
			found = true
			if math.Abs(r.Replayed-replay) >= 0.005 {
				t.Fatalf("巡检重放值 %.6f 应等于真值 %.6f", r.Replayed, replay)
			}
		}
	}
	if !found {
		t.Fatal("库内成本被写坏后 CostDrifts 必须报出该票（漂移不许静默）")
	}
}

// TestCostReplaySwitchPerAccount §COST-BASIS §5.3③ 的**账号隔离**腿（2026-12-04 六查补）。
//
// 缺陷形状：开关原先是进程级单值，而配置是账号级 ⇒ 多账号引擎每轮用"最后那个账号"的值覆盖全局，
// A 账号按下回滚会被 B 账号的缺省 true 立刻翻回来，日志一条都没有（静默失效）。
func TestCostReplaySwitchPerAccount(t *testing.T) {
	d := &DB{}
	if !CostReplayEnabled("u_unset") {
		t.Fatal("未登记的账号必须按缺省开（缺键=开，与指针位同义）")
	}
	d.SetCostReplayEnabled("u_a", false)
	if CostReplayEnabled("u_a") {
		t.Fatal("u_a 显式关掉后必须读到 false")
	}
	if !CostReplayEnabled("u_b") {
		t.Fatal("u_b 不许被 u_a 的关闭覆盖（进程级单值的老缺陷）")
	}
	d.SetCostReplayEnabled("u_a", true)
	if !CostReplayEnabled("u_a") {
		t.Fatal("改回 true 必须立刻生效（下一笔成交即用）")
	}
}

// TestReplayOrdersSameSecondByTradeID §5.3② 的**同秒定序**腿（2026-12-04 六查补）。
//
// traded_at 只到秒；同一秒的买卖交错必须按券商成交编号（trade_id）重放，而不是本地入库顺序。
// 夹具故意把"卖"先入库（批量回报乱序），券商编号说"买"在先：
//   - 按 rowid 重放：卖 400 被忽略（无持仓）→ 买 1000 ⇒ qty=1000（错）；
//   - 按 trade_id 重放：买 1000@10 → 卖 400 ⇒ qty=600、cost=10（对）。
func TestReplayOrdersSameSecondByTradeID(t *testing.T) {
	db := testDB(t)
	uid := "u_same_sec"
	at := "2026-12-04 10:34:34"
	fills := []RealFill{
		{OrderID: "o_sell", TradeID: "106000000000002", Code: "600580.SH", Side: "卖出", Price: 11, Qty: 400, TradedAt: at, UserID: uid},
		{OrderID: "o_buy", TradeID: "106000000000001", Code: "600580.SH", Side: "买入", Price: 10, Qty: 1000, TradedAt: at, UserID: uid},
	}
	for _, f := range fills {
		if err := db.ApplyRealFill(f); err != nil {
			t.Fatalf("apply fill %s: %v", f.OrderID, err)
		}
	}
	cost, qty, ok, err := db.RecomputeCostBasis(uid, "600580.SH")
	if err != nil || !ok {
		t.Fatalf("重放失败: ok=%v err=%v", ok, err)
	}
	if qty != 600 || math.Abs(cost-10) > 1e-9 {
		t.Fatalf("同秒必须按 trade_id 定序（买在先 ⇒ 1000-400=600 股 @10），实得 qty=%d cost=%.4f", qty, cost)
	}
}

// TestReplaySameSecondTradeIDComparedNumerically §5.3② 的**编号按数值比**腿（2026-12-04 六查补）。
//
// 生产 fills 里 trade_id 长度 11/15/16 位并存（只读核查：15 位 174 笔、16 位 80 笔、11 位 58 笔、
// 空串 18 笔）。按 TEXT 比时位数不同会排错：'1' < '9' ⇒ "1060…"(15 位) 排在 "9999…"(11 位) 之前，
// 同一秒的先后又反了，成本静默差一个费用腿。
// 夹具：买 1000@10 编号 "99999999999"(11 位，数值 9.99e10)，卖 400@11 编号 "106000000000002"(15 位，1.06e14)。
//   - TEXT 序：卖先 ⇒ 无持仓被忽略，再买 ⇒ qty=1000（错）；
//   - 数值序：买先 ⇒ 1000-400=600 股 @10（对）。
func TestReplaySameSecondTradeIDComparedNumerically(t *testing.T) {
	db := testDB(t)
	uid := "u_mixed_width"
	at := "2026-12-04 10:35:01"
	fills := []RealFill{
		{OrderID: "o_sell2", TradeID: "106000000000002", Code: "600581.SH", Side: "卖出", Price: 11, Qty: 400, TradedAt: at, UserID: uid},
		{OrderID: "o_buy2", TradeID: "99999999999", Code: "600581.SH", Side: "买入", Price: 10, Qty: 1000, TradedAt: at, UserID: uid},
	}
	for _, f := range fills {
		if err := db.ApplyRealFill(f); err != nil {
			t.Fatalf("apply fill %s: %v", f.OrderID, err)
		}
	}
	cost, qty, ok, err := db.RecomputeCostBasis(uid, "600581.SH")
	if err != nil || !ok {
		t.Fatalf("重放失败: ok=%v err=%v", ok, err)
	}
	if qty != 600 || math.Abs(cost-10) > 1e-9 {
		t.Fatalf("编号必须按数值定序（位数不同不许影响先后）：买 1000-卖 400=600 股 @10，实得 qty=%d cost=%.4f", qty, cost)
	}
}
