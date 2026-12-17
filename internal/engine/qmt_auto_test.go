// AUTO_TRADING_PLAN M1：autoPlace 自动下单测试。
// auto 模式做多信号直连网关下单（金额按 fixed_amount 折算整手、code 补后缀、白名单/熔断/手动模式跳过）。
// English: M1 autoPlace auto-order tests — in auto mode a long signal is placed straight to the gateway
// (qty from fixed_amount as whole lots, code exchange suffix, strategy whitelist / tripped / manual-skip).
package engine

// §SESSION-WINDOW：本文件测试夹具统一注入固定时钟（见 testclock_test.go），钉到当日北京时 10:15；不固定会在 09:15–09:30 与 14:52 后假红。

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"quant-trading-v2/internal/book"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/trading"
)

// newQMTEngine 构建带 QMT 控制器的引擎（httptest 网关记录 /order 请求）。
func newQMTEngine(t *testing.T, mutate func(*config.QMTConfig)) (*Engine, *store.DB, *httptest.Server, *[]map[string]interface{}) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "qmt.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	// §M12-A（2026-09-22 PM 修复批）：自动买入腿对「资金口径不可得」fail-close——harness 若不
	// 播种账户行，所有 autoPlace 用单都会以"资金不可得"被拦，测不到各自主题（幂等/限次/队列/封板）。
	// 统一在此注入新鲜充足资金；资金三态的专门场景由 m12_cash_gate_test.go 用 UPSERT 覆写自管。
	// English: §M12-A — the harness seeds ample fresh cash so auto-buy tests exercise their own
	// subject; the three-state scenarios overwrite the account row per case.
	if err := db.UpsertRealAccount(store.RealAccount{UserID: "u_1", AvailableCash: 10_000_000,
		UpdatedAt: time.Now().In(cntime.Loc).Format("2006-01-02 15:04:05")}); err != nil {
		t.Fatalf("seed cash: %v", err)
	}

	// 假网关：记录收到的委托体（orders + mu 供用例断言用了几笔额度），/health 保活。
	// mu 必不可少：auto 下单走异步 buyCh，回调与用例断言分属不同 goroutine。
	var mu sync.Mutex
	orders := []map[string]interface{}{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.Write([]byte(`{"ok":true,"ts":"now"}`))
			return
		}
		if r.URL.Path == "/order" {
			var req map[string]interface{}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, `{"ok":false,"err":"bad body"}`, 400)
				return
			}
			mu.Lock()
			orders = append(orders, req)
			mu.Unlock()
			w.Write([]byte(`{"ok":true,"order_id":"GW1"}`))
			return
		}
		w.Write([]byte(`{"ok":false,"err":"not found"}`))
	}))
	t.Cleanup(srv.Close)

	// 基线配置：auto 模式 + 指向假网关，默认两把风控闸（笔数/预算）由 mutate 覆盖。
	cfg := config.DefaultQMTConfig()
	cfg.Enabled = true
	cfg.Mode = "auto"
	cfg.GatewayURL = srv.URL
	cfg.FixedAmount = 10000
	cfg.MissHeartbeatSec = 5
	// §B6：软回踩出厂 1% 会让"行情快照缺 Amount/Volume"的用例走 vwapQuoteFor 的**网络兜底**，
	// 离线测试因此打真外网（首个踩中的用例直接 panic 在 http.Client.Do）。基线钉成关闭，
	// 需要回踩的用例自己显式打开并给足 VWAP 输入。
	// English: pullback on by default would make offline tests hit the network VWAP fallback; the
	// harness pins it off and pullback tests opt in explicitly.
	cfg.EntryPullbackPct = 0
	// §B0：最小成交额闸在 dynamic 下已恢复生效（默认 1 万）。本 harness 的用例大量是"小额成交"
	// 主题（幂等/限次/额度），统一显式关掉；闸本身由 TestB0MinOrderBlocksDynamic 专门钉。
	cfg.MinOrderAmount = -1
	if mutate != nil {
		mutate(&cfg)
	}
	exec := trading.NewQMTClient(srv.URL, "", 2*time.Second, 0)
	ctrl := newPinnedController(exec, db, "u_1", cfg, nil)
	// §FIX-20261028-F15⑩ / §五枚老用例固定时刻：**把控制器时钟钉到当日北京时 10:15**（非窗口时刻）。
	// 缺陷本体：PlaceOrder 的 §CANCEL-STATE 禁挂时段闸吃 c.now()，默认真实 time.Now()；禁挂窗
	// 09:15–09:30 / 14:52–15:00（后者与「到 close_sweep_from 默认 14:52 就撤在途单」同一条收摊腿）
	// 会直接拒绝新委托 ⇒ 14:52 之后跑这批用例，所有「应下单」断言必假红，红的是真在工作的腿、不是判据错。
	// 统一走 liveTestNow（见 discipline_real_test.go）：只钉时分、保留当日日期，day-keyed 幂等键与
	// 结算口径不受影响；固定时刻不是放松断言。
	ctrl.SetNow(liveTestNow)
	// §SESSION-WINDOW：引擎统一时钟也钉到当日北京时 10:15（见 testclock_test.go 的 newPinnedEngine）。
	// 不固定会在 09:15–09:30 与 14:52 后假红：autoPlaceScaled 的禁挂闸吃 e.nowTime()，
	// 与上面 ctrl.SetNow 钉的 c.now() 是两套时钟，缺一不可。
	e := newPinnedEngine()
	e.SetQMT(ctrl, db)
	// §DYN-GLOBAL（2026-10-24 owner 裁决一）把出厂默认抬成 dynamic 之后，本 harness 必须显式
	// 钉住**账号级 legacy 退路**：这里测的是固定金额/笔数/幂等/封板这些旧预算腿，而 dynamic 要求
	// 净值账本就绪（没播种就整笔判"账本/账号/行情未就绪"跳过），会让每个用例的红都长得像缺陷。
	// 需要 dynamic 的用例自己覆写 cfgMgr（dynbudget_v3_test.go 就是这么做的）。
	// English: with the factory default now dynamic, the harness pins the account-level legacy
	// escape hatch so these fixed-amount/idempotency/limit tests keep testing their own subject.
	e.SetCfgMgr(config.NewManagerWithRules(&config.Rules{
		Sizing: config.SizingConfig{Enabled: dynBoolPtr(false), BudgetMode: "legacy"},
	}))
	return e, db, srv, &orders
}

// TestAutoPlaceQueueFullFallsBackSync §修复 FIX#8：buyCh 满队时不得静默丢弃——
// 回落同步 PlaceOrder 兜底（旧实现 select default 直接 drop，当日信号永久丢失）。
// English: §FIX#8 regression — when the async buy queue is full, autoPlace falls back to a
// synchronous order instead of silently dropping the signal.
func TestAutoPlaceQueueFullFallsBackSync(t *testing.T) {
	e, _, _, orders := newQMTEngine(t, nil)
	// 直接注入一个无消费者的满缓冲队列（不走 worker，避免 worker 并发消费干扰断言）
	e.mu.Lock()
	if e.buyCh == nil {
		e.buyCh = make(chan buyTask, 64)
	}
	ch := e.buyCh
	e.mu.Unlock()
	for i := 0; i < cap(ch); i++ {
		ch <- buyTask{}
	}
	// 队列已满：autoPlace 应同步兜底下单，而非丢弃
	sig := combat_agent.Signal{ID: "SIG-FULL", Code: "600000", Name: "浦发", Strategy: "龙头", Direction: "做多", Price: 10}
	e.autoPlace(sig, map[string]*data.StockInfo{"600000": {Code: "600000", Price: 10}})
	if len(*orders) != 1 {
		t.Fatalf("满队回落同步应下 1 单, got %d", len(*orders))
	}
	if o := (*orders)[0]; o["code"] != "600000.SH" || o["side"] != "买入" {
		t.Fatalf("同步兜底单内容异常: %+v", o)
	}
}

// TestAutoPlacePlacesOrder 验证 auto 模式做多信号直下网关：金额折算整手、code 补后缀、信号 ID 幂等键。
func TestAutoPlacePlacesOrder(t *testing.T) {
	e, _, _, orders := newQMTEngine(t, nil)
	sig := combat_agent.Signal{ID: "SIG1", Code: "600000", Name: "浦发", Strategy: "龙头", Direction: "做多", Price: 10}
	e.autoPlace(sig, map[string]*data.StockInfo{"600000": {Code: "600000", Price: 10}})
	if len(*orders) != 1 {
		t.Fatalf("expected 1 order, got %d", len(*orders))
	}
	o := (*orders)[0]
	// §GAP2-W1 确定性幂等键：buy:<纯代码>:<规范战法键>:<交易日>——不再使用每轮重生成的 sig.ID，
	// 同股同战法当日重复触发/重启重放全部被 orders 表唯一键拦截。
	// §C6：战法分量与 signalctl 准入探针同源（StrategyKeyOf），内置「龙头」归一为 dragon。
	// §DAY-SOURCE（2026-12-05 七查）：期望值与生产同一派生（引擎走 book.KeyFor），不再另拼
	// TradingDayDate 的尺——交易日相同、周末/休市日会回退到上一交易日（周六 00:5x 就因此假红）。
	wantID := book.KeyFor(book.NsBuy, "600000", "dragon", time.Now(), 0)
	if o["signal_id"] != wantID {
		t.Fatalf("signal_id: got %v want %v", o["signal_id"], wantID)
	}
	if o["code"] != "600000.SH" {
		t.Fatalf("code should get .SH suffix, got %v", o["code"])
	}
	if o["side"] != "买入" {
		t.Fatalf("side: %v", o["side"])
	}
	// §C2 方案 C（2026-10-26）：委托价＝现价 + 1 个最小变动价位 = 10.01，不再是 10.00。
	if p, _ := o["price"].(float64); p != 10.01 {
		t.Fatalf("委托价应为现价+1tick=10.01，got %v", p)
	}
	// 股数仍按**现价**折算（10000÷10=1000 股）：方案 C 加的 1 个 tick 只作用于委托价。
	// 若把估值价也一起换成 10.01，同样 1 万预算会被反算成 900 股——白少一整手。
	if o["qty"].(float64) != 1000 {
		t.Fatalf("fixed_amount=10000 ÷ 现价 10 ⇒ 1000 股，got %v", o["qty"])
	}
}

// TestAutoPlaceSkipsWhenManual 手动模式不下单。
func TestAutoPlaceSkipsWhenManual(t *testing.T) {
	e, _, _, orders := newQMTEngine(t, func(c *config.QMTConfig) { c.Mode = "manual" })
	e.autoPlace(combat_agent.Signal{ID: "S1", Code: "000001", Strategy: "龙头", Direction: "做多", Price: 10}, nil)
	if len(*orders) != 0 {
		t.Fatalf("manual mode should not place, got %d", len(*orders))
	}
}

// TestAutoPlaceIdempotencyKeyStable P2#14 回归：幂等键用稳定 ID（fac_1）而非可变显示名——
// 库规则改名后旧键与新键仍是同一个（防同日重复下单）；两条同名规则不会键碰撞合并。
// English: P2#14 regression — the buy idempotency key uses the stable rule ID (fac_1) instead of the
// mutable display name: renaming a library rule keeps the same key (no intraday duplicate order), and
// two same-named rules never collapse into one key.
func TestAutoPlaceIdempotencyKeyStable(t *testing.T) {
	e, _, _, orders := newQMTEngine(t, nil)
	live := map[string]*data.StockInfo{"600000": {Code: "600000", Price: 10}}
	// fac_1 改名前后显示名不同，但 StrategyID 稳定 → 幂等键应不变
	e.autoPlace(combat_agent.Signal{ID: "S1", Code: "600000", Name: "浦发",
		Strategy: "强势龙头V2", StrategyID: "fac_1", Direction: "做多", Price: 10}, live)
	e.autoPlace(combat_agent.Signal{ID: "S2", Code: "600000", Name: "浦发",
		Strategy: "老名字", StrategyID: "fac_1", Direction: "做多", Price: 10}, live)
	if len(*orders) != 1 {
		t.Fatalf("改名后同 StrategyID 应幂等去重为 1 单, got %d: %+v", len(*orders), *orders)
	}
	// §DAY-SOURCE（2026-12-05 七查）：期望值必须与生产**同一个派生**（引擎走 book.KeyFor 单点），
	// 不许再自己用 TradingDayDate 拼一遍——两把尺在周末/休市日不同（TradingDayDate 回退到上一交易日，
	// KeyFor 用调用时刻的紧凑日），12-04 收盘后 00:5x 就把这两条用例判成假红。
	want := book.KeyFor(book.NsBuy, "600000", "fac_1", time.Now(), 0)
	if o := (*orders)[0]; o["signal_id"] != want {
		t.Fatalf("signal_id: got %v want %v", o["signal_id"], want)
	}
}

// TestAutoPlaceIdempotencyKeyC6Unified §C6（2026-09-22 PM 批清扫）回归：幂等键与准入探针同源。
// 旧派生 StrategyID?:Strategy 与探针的 StrategyKeyOf（StrategyType 优先）分叉——库规则重建
// （fac_1→fac_2 同 StrategyType）时探针按同一战法合并准入、幂等键却各自成键，同日同股
// 理论可两单。现两键统一由 StrategyKeyOf 派生：同 Type 换 ID 仍是同一个幂等键。
// English: §C6 — buy idempotency key and admission probe now share one derivation (StrategyKeyOf);
// same StrategyType with a rebuilt StrategyID must still collapse to a single order per day.
func TestAutoPlaceIdempotencyKeyC6Unified(t *testing.T) {
	e, _, _, orders := newQMTEngine(t, nil)
	live := map[string]*data.StockInfo{"600000": {Code: "600000", Price: 10}}
	// 库规则重建：StrategyType 同为聚合池 "factor"（空白名单默认全集放行），StrategyID 由 fac_1 变 fac_2。
	e.autoPlace(combat_agent.Signal{ID: "S1", Code: "600000", Name: "浦发",
		Strategy: "AI选股V1", StrategyID: "fac_1", StrategyType: "factor", Direction: "做多", Price: 10}, live)
	e.autoPlace(combat_agent.Signal{ID: "S2", Code: "600000", Name: "浦发",
		Strategy: "AI选股V2", StrategyID: "fac_2", StrategyType: "factor", Direction: "做多", Price: 10}, live)
	if len(*orders) != 1 {
		t.Fatalf("同 StrategyType 换 StrategyID 应命中同一幂等键（§C6 同源），got %d 单: %+v", len(*orders), *orders)
	}
	// §DAY-SOURCE：同上，与 book.KeyFor 同源（不是另拼一把 TradingDayDate 的尺）。
	want := book.KeyFor(book.NsBuy, "600000", "factor", time.Now(), 0)
	if o := (*orders)[0]; o["signal_id"] != want {
		t.Fatalf("signal_id: got %v want %v（应为 StrategyKeyOf 规范键）", o["signal_id"], want)
	}
}

// TestDispatchLiveSkipsWhitelist §SIGNAL_CONTROLLER：战法白名单裁定从 autoPlace 迁入信号控制器
// live 通道（dispatchLive 收口）——白名单外战法满窗也不下单并标注拦截原因；列名后放行。
// 动量（momentum）即使在"全部开启"（空白名单）下也不放行，必须显式列名（09-17 事故回归）。
// English: whitelist adjudication now lives in the controller; autoPlace stays pure execution.
func TestDispatchLiveSkipsWhitelist(t *testing.T) {
	// §FIX-20261031 / §五枚老用例固定时刻：now 走 liveTestNow 钉到当日北京时 10:15；不固定则
	// 14:52 之后禁挂窗（收盘收摊腿）会把应放行的单真实拒掉 ⇒ 假红。断言一字未改。
	now := liveTestNow()
	live := map[string]*data.StockInfo{"000001": {Code: "000001", Price: 10}, "000002": {Code: "000002", Price: 10}}
	dragon := combat_agent.Signal{ID: "S1", Code: "000001", Name: "平安", Strategy: "龙头", StrategyType: "dragon", Direction: "做多", Action: "buy", Price: 10}
	nshape := combat_agent.Signal{ID: "S2", Code: "000002", Name: "万科", Strategy: "N形", StrategyType: "n_shape", Direction: "做多", Action: "buy", Price: 10}

	e, _, _, orders := newQMTEngine(t, func(c *config.QMTConfig) { c.Strategies = []string{"n_shape"} })
	// 两轮全量喂入（跨确认窗）：龙头始终拦截，N形第二轮满窗放行。
	e.dispatchLive([]combat_agent.Signal{dragon, nshape}, live, true, now)
	e.dispatchLive([]combat_agent.Signal{dragon, nshape}, live, true, now.Add(6*time.Minute))
	if len(*orders) != 1 || (*orders)[0]["code"] != "000002.SZ" {
		t.Fatalf("白名单 [n_shape] 应仅放行 N形, got %+v", *orders)
	}
	if d := e.liveDecisionOf(dragon); d == nil || d.Verdict != signalctl.VerdictBlock || d.Stage != signalctl.StageStrategy {
		t.Fatalf("龙头应标注白名单拦截, got %+v", d)
	}

	// 空白名单=默认全集（内置四形态+库规则），动量必须显式列名：默认不放行。
	e2, _, _, orders2 := newQMTEngine(t, nil)
	mom := combat_agent.Signal{ID: "S3", Code: "000001", Name: "平安", Strategy: "动量", StrategyType: "momentum", Direction: "做多", Action: "buy", Price: 10}
	e2.dispatchLive([]combat_agent.Signal{mom}, live, true, now)
	e2.dispatchLive([]combat_agent.Signal{mom}, live, true, now.Add(6*time.Minute))
	if len(*orders2) != 0 {
		t.Fatalf("空白名单不得放行动量（09-17 事故回归）, got %+v", *orders2)
	}
	// 动量显式列名后放行。
	e3, _, _, orders3 := newQMTEngine(t, func(c *config.QMTConfig) { c.Strategies = []string{"momentum"} })
	e3.dispatchLive([]combat_agent.Signal{mom}, live, true, now)
	e3.dispatchLive([]combat_agent.Signal{mom}, live, true, now.Add(6*time.Minute))
	if len(*orders3) != 1 {
		t.Fatalf("显式列名后动量应放行, got %+v", *orders3)
	}
}

// TestAutoPlaceSkipsTripped 熔断中跳过。
func TestAutoPlaceSkipsTripped(t *testing.T) {
	e, _, _, orders := newQMTEngine(t, nil)
	// 直接置熔断（网关不可达模拟由 controller 负责；此处验证 autoPlace 熔断前置）
	ctrl := e.QMTController()
	ctrl.SetTripped("test")
	e.autoPlace(combat_agent.Signal{ID: "S1", Code: "000001", Strategy: "龙头", Direction: "做多", Price: 10}, nil)
	if len(*orders) != 0 {
		t.Fatalf("tripped should skip, got %d", len(*orders))
	}
}

// TestAutoPlacePriceFromLive 现价优先于信号触发价。
// §R0.7 后高价股不强凑一手：105 元×100 股=10500 > 旧默认预算 10000 会被正确跳过——
// §HIGH-CHURN-FIX §13.3 起建仓不低于两手，预算提到 30000（105×200=21000）验证"现价优先"。
func TestAutoPlacePriceFromLive(t *testing.T) {
	e, _, _, orders := newQMTEngine(t, func(c *config.QMTConfig) { c.FixedAmount = 30000 })
	sig := combat_agent.Signal{ID: "S1", Code: "300750", Name: "宁德", Strategy: "龙头", Direction: "做多", Price: 100}
	e.autoPlace(sig, map[string]*data.StockInfo{"300750": {Code: "300750", Price: 105}})
	if len(*orders) != 1 {
		t.Fatalf("expected 1 order, got %d", len(*orders))
	}
	o := (*orders)[0]
	if o["code"] != "300750.SZ" {
		t.Fatalf("code: %v", o["code"])
	}
	// §C2 方案 C：定价基准取**实时快照现价** 105（不是信号触发价 100），委托价＝现价+1tick=105.01。
	if pr, _ := o["price"].(float64); pr != 105.01 {
		t.Fatalf("应按现价 105 加一个最小变动价位挂单，got %v", pr)
	}
	// §HIGH-CHURN-FIX §13.3：预算 30000/105.01≈285 股 → 整手 200（建仓不低于两手）。
	if o["qty"].(float64) != 200 {
		t.Fatalf("qty floor to two lots: %v", o["qty"])
	}
}

// TestAutoPlaceIdempotent 同一 signal_id 重复触发不重复下单（orders 表唯一键）。
func TestAutoPlaceIdempotent(t *testing.T) {
	e, _, _, orders := newQMTEngine(t, nil)
	sig := combat_agent.Signal{ID: "S1", Code: "600000", Name: "浦发", Strategy: "龙头", Direction: "做多", Price: 10}
	e.autoPlace(sig, map[string]*data.StockInfo{"600000": {Price: 10, PrevClose: 10, Close: 10}})
	e.autoPlace(sig, map[string]*data.StockInfo{"600000": {Price: 10, PrevClose: 10, Close: 10}})
	if len(*orders) != 1 {
		t.Fatalf("idempotent: expected 1 gateway call, got %d", len(*orders))
	}
}

// TestAutoPlaceSkipsSealedLimitUp §GAP1.5 回归：涨停封板股 auto 模式拒买（与模拟盘同款分板块守卫）。
// 002412 实录：4 连板封板后龙头识别仍发 buy → 现实中买单无法排队成交。
// English: §GAP1.5 regression — autoPlace must skip sealed limit-up boards (board-aware, same as paper).
func TestAutoPlaceSkipsSealedLimitUp(t *testing.T) {
	t.Run("主板10cm封板拒买", func(t *testing.T) {
		e, _, _, orders := newQMTEngine(t, nil)
		sig := combat_agent.Signal{ID: "S-LU", Code: "000001", Name: "平安", Strategy: "龙头", Direction: "做多", Price: 10}
		// 涨幅 9.95% ≥ 主板阈值 9.9% → 拒买
		e.autoPlace(sig, map[string]*data.StockInfo{"000001": {Code: "000001", Price: 10, ChangePct: 9.95}})
		if len(*orders) != 0 {
			t.Fatalf("主板封板应拒买, got %d orders", len(*orders))
		}
		// 涨幅 9.5%（未封板）→ 放行
		e.autoPlace(sig, map[string]*data.StockInfo{"000001": {Code: "000001", Price: 10, ChangePct: 9.5}})
		if len(*orders) != 1 {
			t.Fatalf("未封板应放行, got %d orders", len(*orders))
		}
	})
	t.Run("创业20cm未封板不误拒", func(t *testing.T) {
		// 预算提到 30000：105 元×两手=21000，既过 §R0.7 高价股预算守卫、也过 §13.3 两手闸
		e, _, _, orders := newQMTEngine(t, func(c *config.QMTConfig) { c.FixedAmount = 30000 })
		sig := combat_agent.Signal{ID: "S-CYB", Code: "300750", Name: "宁德", Strategy: "龙头", Direction: "做多", Price: 100}
		// 创业板 19.5% 涨幅 < 19.9 阈值 → 不误拒
		e.autoPlace(sig, map[string]*data.StockInfo{"300750": {Code: "300750", Price: 105, ChangePct: 19.5}})
		if len(*orders) != 1 {
			t.Fatalf("创业板 19.5%% 未达 19.9%% 不应拒买, got %d orders", len(*orders))
		}
	})
}

// TestAutoPlaceSkipsST §GAP1.6 回归：ST 股 auto 下单被 Controller 守卫拦截（信号层漏网时兜底）。
func TestAutoPlaceSkipsST(t *testing.T) {
	e, _, _, orders := newQMTEngine(t, nil)
	sig := combat_agent.Signal{ID: "S-ST", Code: "600000", Name: "*ST测试", Strategy: "龙头", Direction: "做多", Price: 10}
	e.autoPlace(sig, map[string]*data.StockInfo{"600000": {Code: "600000", Price: 10}})
	if len(*orders) != 0 {
		t.Fatalf("ST 股应被拒绝下单, got %d orders", len(*orders))
	}
}

// TestAutoPlaceDailyCap §GAP1.4 回归：单日买入笔数按**已成交**计（2026-09-18 口径修正）——
// 报单不占额度（被券商废掉、或挂在委托簿上没成交的报单不再锁死买入权），只有真实成交才占。
//
// English: the daily buy-count cap counts *filled* buys, not submitted orders — a rejected or
// still-working order no longer consumes the day's quota.
func TestAutoPlaceDailyCap(t *testing.T) {
	e, db, _, orders := newQMTEngine(t, func(c *config.QMTConfig) { c.DailyMaxBuys = 2 })
	// 3 个信号全部下单（今日 0 成交）——旧口径只会下 2 单。
	for i, id := range []string{"C1", "C2", "C3"} {
		sig := combat_agent.Signal{ID: id, Code: "60000" + string(rune('0'+i)), Name: "股" + id, Strategy: "龙头", Direction: "做多", Price: 10}
		e.autoPlace(sig, map[string]*data.StockInfo{sig.Code: {Code: sig.Code, Price: 10}})
	}
	if len(*orders) != 3 {
		t.Fatalf("未成交时报单不受笔数上限限制，应下 3 单, got %d", len(*orders))
	}
	// 落 2 笔真实成交 → 当日额度用尽，第 4 个信号不再下单。
	for i, code := range []string{"600010", "600011"} {
		if err := db.ApplyRealFill(store.RealFill{
			OrderID: "GW-" + code, Code: code + ".SH", Side: "买入", Price: 10, Qty: 100, Amount: 1000,
			UserID: "u_1", TradedAt: cntime.Now().Format("2006-01-02 15:04:05"),
		}); err != nil {
			t.Fatalf("落成交 #%d: %v", i+1, err)
		}
	}
	sig := combat_agent.Signal{ID: "C4", Code: "600012", Name: "股C4", Strategy: "龙头", Direction: "做多", Price: 10}
	e.autoPlace(sig, map[string]*data.StockInfo{"600012": {Code: "600012", Price: 10}})
	if len(*orders) != 3 {
		t.Fatalf("已成交 2 笔应拦住第 4 个信号, got %d orders", len(*orders))
	}
}

// TestAutoExecuteRealSells §GAP1.1 回归：止损级建议自动全仓卖出（幂等键按码+类+日）；
// 止盈/减仓/加仓建议不触发自动卖。
func TestAutoExecuteRealSells(t *testing.T) {
	e, db, _, orders := newQMTEngine(t, func(c *config.QMTConfig) { c.AutoSell = true })
	if _, err := db.UpsertRealPositions([]store.RealPosition{
		{TsCode: "600000.SH", Name: "浦发", Qty: 500, CostPrice: 10, Amount: 5000, Strategy: "龙头"},
	}); err != nil {
		t.Fatal(err)
	}
	ctrl := e.QMTController()
	advices := []trading.PositionAdvice{
		{Code: "600000", TsCode: "600000.SH", Action: "止损", Level: "高", RefPrice: 9.0, Reason: "破位止损"},
	}
	e.autoExecuteRealSells(e.UserID(), ctrl, db, advices)
	if len(*orders) != 1 {
		t.Fatalf("止损建议应自动卖出 1 单, got %d", len(*orders))
	}
	o := (*orders)[0]
	if o["side"] != "卖出" || o["qty"].(float64) != 500 {
		t.Fatalf("应全仓卖出 500 股: %+v", o)
	}
	// 同日重发 → signal_id 幂等命中，不再下单
	e.autoExecuteRealSells(e.UserID(), ctrl, db, advices)
	if len(*orders) != 1 {
		t.Fatalf("同日同类卖单应幂等防重, got %d", len(*orders))
	}
	// 非止损类不触发
	tp := []trading.PositionAdvice{{Code: "600000", TsCode: "600000.SH", Action: "止盈", Level: "高", RefPrice: 12}}
	e.autoExecuteRealSells(e.UserID(), ctrl, db, tp)
	if len(*orders) != 1 {
		t.Fatalf("止盛建议不应自动卖出, got %d", len(*orders))
	}
}

// TestAutoSellCrossAccountIsolation §R3-1 P0-B 回归：他账号持仓不得被本账号的
// 止损建议匹配卖出——A 账号引擎对 600519 出止损建议，但该持仓归属 user_b，
// autoExecuteRealSells 必须读不到（RealPositionsForUser 过滤），零下单。
func TestAutoSellCrossAccountIsolation(t *testing.T) {
	e, db, _, orders := newQMTEngine(t, func(c *config.QMTConfig) { c.AutoSell = true })
	if _, err := db.UpsertRealPositions([]store.RealPosition{
		{TsCode: "600519.SH", Name: "茅台", Qty: 100, CostPrice: 1500, Amount: 150000, UserID: "user_b"},
	}); err != nil {
		t.Fatal(err)
	}
	advices := []trading.PositionAdvice{
		{Code: "600519", TsCode: "600519.SH", Action: "止损", Level: "高", RefPrice: 1400, Reason: "破位"},
	}
	e.autoExecuteRealSells(e.UserID(), e.QMTController(), db, advices)
	if len(*orders) != 0 {
		t.Fatalf("他账号持仓不应被本账号止损建议卖出, got %d orders", len(*orders))
	}
}

// TestAutoSellDisabledSkips §GAP1.1：auto_sell=false 时止损建议仅提醒不下单。
func TestAutoSellDisabledSkips(t *testing.T) {
	e, db, _, orders := newQMTEngine(t, func(c *config.QMTConfig) { c.AutoSell = false })
	if _, err := db.UpsertRealPositions([]store.RealPosition{
		{TsCode: "600000.SH", Name: "浦发", Qty: 500, CostPrice: 10},
	}); err != nil {
		t.Fatal(err)
	}
	advices := []trading.PositionAdvice{{Code: "600000", TsCode: "600000.SH", Action: "止损", RefPrice: 9}}
	e.autoExecuteRealSells(e.UserID(), e.QMTController(), db, advices)
	if len(*orders) != 0 {
		t.Fatalf("auto_sell=false 不应下单, got %d", len(*orders))
	}
}

// TestAutoSellNoLiveQuoteSkips P2#25 回归：行情缺失时 fromSignal 保持 RefPrice=0，
// autoExecuteRealSells 的守卫（a.RefPrice<=0 continue）必须拦下，不按成本价挂错单。
// English: P2#25 regression — when no live quote exists the advice carries RefPrice=0 and the auto-sell
// guard must skip it (no order at the wrong cost price).
func TestAutoSellNoLiveQuoteSkips(t *testing.T) {
	e, db, _, orders := newQMTEngine(t, func(c *config.QMTConfig) { c.AutoSell = true })
	if _, err := db.UpsertRealPositions([]store.RealPosition{
		{TsCode: "600000.SH", Name: "浦发", Qty: 500, CostPrice: 10},
	}); err != nil {
		t.Fatal(err)
	}
	// 止损级建议但 RefPrice=0（行情缺失，fromSignal 不再回退成本价）
	advices := []trading.PositionAdvice{
		{Code: "600000", TsCode: "600000.SH", Action: "止损", Level: "高", RefPrice: 0, Reason: "破位"},
	}
	e.autoExecuteRealSells(e.UserID(), e.QMTController(), db, advices)
	if len(*orders) != 0 {
		t.Fatalf("行情缺失(RefPrice=0)不应挂单, got %d", len(*orders))
	}
}

// TestAutoSellCrossClassMutualExclusion P2#13 回归：止损与 m8 是全平类但幂等键相互独立——
// 旧实现各自只扣本类成交，m8 已全平（当日成交 500）后止损仍按 full qty 复发（对已空仓重复卖出）。
// 修复后剩余量按「今日全部全平类已成交」（止损+m8）扣减，且按码作用域隔离。
func TestAutoSellCrossClassMutualExclusion(t *testing.T) {
	e, db, _, orders := newQMTEngine(t, func(c *config.QMTConfig) { c.AutoSell = true })
	ctrl := e.QMTController()
	// 场景一：m8 当日已全平 500（fills 落账），券商对账延迟仍报 500 → 止损剩余=0，不得再挂单
	if _, err := db.UpsertRealPositions([]store.RealPosition{
		{TsCode: "600000.SH", Name: "浦发", Qty: 500, CostPrice: 10, Amount: 5000, Strategy: "龙头"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.ApplyRealFill(store.RealFill{
		OrderID: "M8FILL1", Code: "600000.SH", Name: "浦发", Side: "卖出", Price: 9,
		Qty: 500, Amount: 4500, TradedAt: "2026-09-04 10:00:00",
		SignalID: realSellSignalID("600000.SH", "m8"), UserID: e.UserID(),
	}); err != nil {
		t.Fatal(err)
	}
	// m8 清仓后券商全量对账重推仍报 500（回报延迟窗口，持仓行被重建）——此时止损建议不得再卖
	if _, err := db.UpsertRealPositions([]store.RealPosition{
		{TsCode: "600000.SH", Name: "浦发", Qty: 500, CostPrice: 10, Amount: 5000, Strategy: "龙头"},
	}); err != nil {
		t.Fatal(err)
	}
	e.autoExecuteRealSells(e.UserID(), ctrl, db, []trading.PositionAdvice{
		{Code: "600000", TsCode: "600000.SH", Action: "止损", Level: "高", RefPrice: 9.0, Reason: "破位止损"},
	})
	if len(*orders) != 0 {
		t.Fatalf("m8 已全平后止损不应重复卖出, got %d orders: %+v", len(*orders), *orders)
	}

	// 场景二：互斥必须按码作用域——m8 只清了 600000，另一码 600519 的止损仍应正常卖出
	if _, err := db.UpsertRealPositions([]store.RealPosition{
		{TsCode: "600519.SH", Name: "茅台", Qty: 200, CostPrice: 1500, Amount: 300000, Strategy: "龙头"},
	}); err != nil {
		t.Fatal(err)
	}
	e.autoExecuteRealSells(e.UserID(), ctrl, db, []trading.PositionAdvice{
		{Code: "600519", TsCode: "600519.SH", Action: "止损", Level: "高", RefPrice: 1400, Reason: "破位"},
	})
	if len(*orders) != 1 || (*orders)[0]["qty"].(float64) != 200 {
		t.Fatalf("跨类互斥应按码隔离, 600519 止损应正常卖 200: %+v", *orders)
	}
}

// TestAutoSellGateModeManualLogs FIX#14：mode=manual 时止损级建议不自动下单，
// 但必须打出 [qmt-gate] 门槛日志（旧实现静默 return，用户以为自动卖出已开）。
// English: FIX#14 regression — with mode=manual, stop-loss advice is not auto-ordered, but a
// [qmt-gate] gate log is emitted (the old silent return made users think auto-sell was on).
func TestAutoSellGateModeManualLogs(t *testing.T) {
	e, db, _, orders := newQMTEngine(t, func(c *config.QMTConfig) { c.Mode = "manual" })
	if _, err := db.UpsertRealPositions([]store.RealPosition{
		{TsCode: "600000.SH", Name: "浦发", Qty: 500, CostPrice: 10},
	}); err != nil {
		t.Fatal(err)
	}
	// 捕获标准日志输出断言门槛告警
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	advices := []trading.PositionAdvice{{Code: "600000", TsCode: "600000.SH", Action: "止损", RefPrice: 9, Reason: "破位"}}
	e.autoExecuteRealSells(e.UserID(), e.QMTController(), db, advices)
	if len(*orders) != 0 {
		t.Fatalf("mode=manual 不应自动下单, got %d", len(*orders))
	}
	if !strings.Contains(buf.String(), "[qmt-gate]") || !strings.Contains(buf.String(), "止损级建议未自动卖出") {
		t.Fatalf("mode=manual 门槛应打 [qmt-gate] 日志, got: %s", buf.String())
	}
}

// TestM8RealDrawdown §GAP1.2 回归：组合市值自峰值回撤超阈值 → 全部持仓自动卖出（m8 类别幂等）；
// 回撤未达阈值不触发；未启用（m8_enabled=false）不触发。
func TestM8RealDrawdown(t *testing.T) {
	e, db, _, orders := newQMTEngine(t, nil)
	// 两只持仓：成本 5 元 ×1000 股 ×2
	if _, err := db.UpsertRealPositions([]store.RealPosition{
		{TsCode: "600000.SH", Name: "A", Qty: 1000, CostPrice: 5},
		{TsCode: "000001.SZ", Name: "B", Qty: 1000, CostPrice: 5},
	}); err != nil {
		t.Fatal(err)
	}
	// 装配 cfgMgr：M8 启用、阈值 -20%
	mgr := config.NewManager("")
	mgr.Get().RiskCtrl.M8Enabled = true
	mgr.Get().RiskCtrl.M8PortfolioDrawdownPct = -20
	e.SetCfgMgr(mgr)

	positions := mustPositions(t, db)
	quotes := map[string]*data.StockInfo{"600000": {Price: 6}, "000001": {Price: 6}} // 组合 12000

	// 未达峰值前：峰值随市值抬升（12000），无回撤 → 不触发
	e.checkM8RealDrawdown(e.QMTController(), db, positions, quotes)
	if len(*orders) != 0 {
		t.Fatalf("峰值抬升期不应触发, got %d orders", len(*orders))
	}
	// 模拟曾涨到 8 元（组合 16000 峰值），现回落到 6 元（12000，回撤 -25% ≤ -20%）→ 触发清仓
	e.mu.Lock()
	e.m8PeakTotal = 16000
	e.mu.Unlock()
	e.checkM8RealDrawdown(e.QMTController(), db, positions, quotes)
	if len(*orders) != 2 {
		t.Fatalf("回撤 -25%% 应全部卖出 2 单, got %d", len(*orders))
	}
	for _, o := range *orders {
		if o["side"] != "卖出" {
			t.Fatalf("M8 应为卖出单: %+v", o)
		}
	}
	// 同日重发 → 幂等防重不再下单
	e.checkM8RealDrawdown(e.QMTController(), db, positions, quotes)
	if len(*orders) != 2 {
		t.Fatalf("M8 同日应幂等防重, got %d", len(*orders))
	}

	// 未启用 M8：新引擎不触发
	e2, db2, _, orders2 := newQMTEngine(t, nil)
	mgr2 := config.NewManager("")
	mgr2.Get().RiskCtrl.M8Enabled = false
	e2.SetCfgMgr(mgr2)
	if _, err := db2.UpsertRealPositions([]store.RealPosition{
		{TsCode: "600000.SH", Name: "A", Qty: 1000, CostPrice: 5},
	}); err != nil {
		t.Fatal(err)
	}
	e2.mu.Lock()
	e2.m8PeakTotal = 16000
	e2.mu.Unlock()
	e2.checkM8RealDrawdown(e2.QMTController(), db2, mustPositions(t, db2),
		map[string]*data.StockInfo{"600000": {Price: 3}})
	if len(*orders2) != 0 {
		t.Fatalf("m8_enabled=false 不应触发, got %d", len(*orders2))
	}
}

// mustPositions 读取实盘持仓并断言非空。
func mustPositions(t *testing.T, db *store.DB) []store.RealPosition {
	t.Helper()
	ps, err := db.RealPositions()
	if err != nil {
		t.Fatal(err)
	}
	return ps
}

// TestM8PeakResetsWhenFlat §GAP2-W1 回归（资损级）：空仓时 M8 峰值基线必须归零。
// 旧实现提前 return 从不重置 m8PeakTotal——峰值 16 万全平后再建仓 1 万，
// 回撤判定 (10000-16000)/16000=-37.5% 直接命中 -20% 阈值，新仓位被立刻连环强平。
func TestM8PeakResetsWhenFlat(t *testing.T) {
	e, db, _, orders := newQMTEngine(t, nil)
	mgr := config.NewManager("")
	mgr.Get().RiskCtrl.M8Enabled = true
	mgr.Get().RiskCtrl.M8PortfolioDrawdownPct = -20
	e.SetCfgMgr(mgr)

	// 空仓调用 → 进程内陈旧峰值归零
	e.mu.Lock()
	e.m8PeakTotal = 16000
	e.mu.Unlock()
	e.checkM8RealDrawdown(e.QMTController(), db, nil, nil)
	e.mu.RLock()
	peak := e.m8PeakTotal
	e.mu.RUnlock()
	if peak != 0 {
		t.Fatalf("空仓应把 M8 峰值基线归零, got %v", peak)
	}

	// 归零后重建仓：市值 10000 直接成为新峰值，不存在对陈旧峰值的"回撤" → 不触发清仓
	if _, err := db.UpsertRealPositions([]store.RealPosition{
		{TsCode: "600000.SH", Name: "A", Qty: 1000, CostPrice: 10},
	}); err != nil {
		t.Fatal(err)
	}
	e.checkM8RealDrawdown(e.QMTController(), db, mustPositions(t, db),
		map[string]*data.StockInfo{"600000": {Code: "600000", Price: 10}})
	if len(*orders) != 0 {
		t.Fatalf("重建仓不应被陈旧峰值误判回撤而强平, got %d orders", len(*orders))
	}
}

// TestVWAPPlanCOrderPrice §C2 方案 C（2026-10-26 实盘第二条 bug 的修复锁）三件事：
//
//	① 委托价＝现价 + 1 个最小变动价位，并按 0.01 取整（不再出现 `VWAP×0.97` 那种长小数）；
//	② 软回踩只在 pct>0 且连续竞价时段生效，并受 `entry_pullback_max_gap_pct` 让价上限夹住；
//	③ VWAP 硬闸改按**委托价**判定：现价已高出 VWAP 阈值时不追高，留痕口径同步是委托价。
//
// English: plan-C locks — order price is current price plus one tick rounded to 0.01, the pullback
// knob only applies when pct > 0 in continuous trading and is capped by the max-gap floor, and
// the VWAP ceiling is judged on the order price.
func TestVWAPPlanCOrderPrice(t *testing.T) {
	t.Run("回踩生效但被让价上限夹住", func(t *testing.T) {
		old := isContinuousTrade
		isContinuousTrade = func(time.Time) bool { return true } // 钉死连续竞价
		defer func() { isContinuousTrade = old }()
		e, _, _, orders := newQMTEngine(t, func(c *config.QMTConfig) {
			c.FixedAmount = 30000
			c.EntryPullbackPct = 3         // 目标 = VWAP 下 3% = 97
			c.EntryPullbackMaxGapPct = 1.0 // 但最多只比现价低 1% = 99.99
			c.MaxSignalVWAPPremiumPct = 0
		})
		sig := combat_agent.Signal{ID: "PC1", Code: "600000", Name: "浦发", Strategy: "龙头", Direction: "做多", Price: 101}
		e.autoPlace(sig, map[string]*data.StockInfo{"600000": {Code: "600000", Price: 101, Amount: 100 * 1e6, Volume: 1e6}})
		if len(*orders) != 1 {
			t.Fatalf("应下 1 单，got %d", len(*orders))
		}
		// 没有让价上限时这里会是 97（10-26 那排「已撤」的形态）；v2 的判据是"最多让到 99.99"。
		if p, _ := (*orders)[0]["price"].(float64); p != 99.99 {
			t.Fatalf("让价上限 1%% 应把委托价夹到 99.99（不是 VWAP 下的 97），got %v", p)
		}
		if to, _ := (*orders)[0]["timeout_sec"].(float64); to != 120 {
			t.Fatalf("回踩单必须带超时（默认 120s），got %v", to)
		}
	})

	t.Run("非连续竞价不回踩且按tick加价", func(t *testing.T) {
		old := isContinuousTrade
		isContinuousTrade = func(time.Time) bool { return false } // 集合竞价/收盘竞价
		defer func() { isContinuousTrade = old }()
		e, _, _, orders := newQMTEngine(t, func(c *config.QMTConfig) {
			c.FixedAmount = 30000
			c.EntryPullbackPct = 1
			c.EntryPullbackMaxGapPct = 1.0
		})
		sig := combat_agent.Signal{ID: "PC1b", Code: "600000", Name: "浦发", Strategy: "龙头", Direction: "做多", Price: 101}
		e.autoPlace(sig, map[string]*data.StockInfo{"600000": {Code: "600000", Price: 101, Amount: 100 * 1e6, Volume: 1e6}})
		if len(*orders) != 1 {
			t.Fatalf("应下 1 单，got %d", len(*orders))
		}
		if p, _ := (*orders)[0]["price"].(float64); p != 101.01 {
			t.Fatalf("非连续竞价应现价+1tick=101.01，got %v", p)
		}
		if to, _ := (*orders)[0]["timeout_sec"].(float64); to != 0 {
			t.Fatalf("非回踩单不应带回踩超时，got %v", to)
		}
	})

	t.Run("现价已低于VWAP时不等待，按tick加价", func(t *testing.T) {
		old := isContinuousTrade
		isContinuousTrade = func(time.Time) bool { return true }
		defer func() { isContinuousTrade = old }()
		e, _, _, orders := newQMTEngine(t, func(c *config.QMTConfig) {
			c.FixedAmount = 30000
			c.EntryPullbackPct = 1
			c.EntryPullbackMaxGapPct = 1.0
		})
		// VWAP=104、现价=101：回踩目标 102.96 反而高于现价+1tick ⇒ 只在下面让，不往上追。
		sig := combat_agent.Signal{ID: "PC1c", Code: "600000", Name: "浦发", Strategy: "龙头", Direction: "做多", Price: 101}
		e.autoPlace(sig, map[string]*data.StockInfo{"600000": {Code: "600000", Price: 101, Amount: 104 * 1e6, Volume: 1e6}})
		if len(*orders) != 1 {
			t.Fatalf("应下 1 单，got %d", len(*orders))
		}
		if p, _ := (*orders)[0]["price"].(float64); p != 101.01 {
			t.Fatalf("现价已在 VWAP 下方时不该挂更高的回踩价，got %v", p)
		}
	})

	t.Run("硬闸按委托价判定不追高", func(t *testing.T) {
		e, _, _, orders := newQMTEngine(t, func(c *config.QMTConfig) {
			c.FixedAmount = 30000
			c.MaxSignalVWAPPremiumPct = 5 // 委托价高于 VWAP 5% 就不买
			// 硬过滤出厂默认仍在影子期（nil=只记录），本例要验执法行为，显式拨成真拦。
			c.MaxSignalVWAPPremiumShadow = dynBoolPtr(false)
		})
		// VWAP=100、现价=106 → 委托 106.01 偏离 6.01% > 5% ⇒ 跳过。
		sig := combat_agent.Signal{ID: "PC2", Code: "600001", Name: "偏离股", Strategy: "龙头", Direction: "做多", Price: 106}
		e.autoPlace(sig, map[string]*data.StockInfo{"600001": {Code: "600001", Price: 106, Amount: 100 * 1e6, Volume: 1e6}})
		if len(*orders) != 0 {
			t.Fatalf("委托价高出 VWAP 阈值必须不追高，got %d 单", len(*orders))
		}
	})

	t.Run("阈值内正常挂单且金额按0.01取整", func(t *testing.T) {
		e, _, _, orders := newQMTEngine(t, func(c *config.QMTConfig) {
			c.FixedAmount = 30000
			c.MaxSignalVWAPPremiumPct = 5
		})
		// VWAP=100、现价=104 → 委托 104.01，偏离 4.01% < 5% ⇒ 放行。
		sig := combat_agent.Signal{ID: "PC3", Code: "600002", Name: "合规股", Strategy: "龙头", Direction: "做多", Price: 104}
		e.autoPlace(sig, map[string]*data.StockInfo{"600002": {Code: "600002", Price: 104, Amount: 100 * 1e6, Volume: 1e6}})
		if len(*orders) != 1 {
			t.Fatalf("阈值内应放行，got %d 单", len(*orders))
		}
		p, _ := (*orders)[0]["price"].(float64)
		if p != 104.01 {
			t.Fatalf("委托价应为 104.01（0.01 取整），got %v", p)
		}
	})
}

// TestAutoPlaceSTUsesBoardBand §DRAGON-UPSTOP-FIX：2026-07-06 起沪深主板 ST 涨跌幅 10%
// （与主板普通股同档 9.9%）：封板判定走真实板宽（不是“板宽不可得”），低位不误报板宽失败；
// ST 买入仍由 Controller 的独立 ST 禁买门兜底（非板宽政策，不变）。
func TestAutoPlaceSTUsesBoardBand(t *testing.T) {
	e, _, _, orders := newQMTEngine(t, nil)
	sig := combat_agent.Signal{ID: "S-ST-BAND", Code: "600001", Name: "*ST测试", Strategy: "龙头", Direction: "做多", Price: 10}
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	// ST 涨 9.95% ≥ 9.9% → 在 autoPlace 封板守卫按真实板宽拒买
	e.autoPlace(sig, map[string]*data.StockInfo{"600001": {Code: "600001", Name: "*ST测试", Price: 10, ChangePct: 9.95}})
	if len(*orders) != 0 {
		t.Fatalf("ST 封板应拒买跳过, got %d orders", len(*orders))
	}
	if !strings.Contains(buf.String(), "涨停封板") || strings.Contains(buf.String(), "板宽不可得") {
		t.Fatalf("ST 封板应按 9.9%% 板宽拒买而非板宽不可得, log=%s", buf.String())
	}
	// ST 低位（-1.5%）不触板宽失败；ST 禁买门仍兜底拒单
	buf.Reset()
	sig.ID = "S-ST-BAND-LOW"
	e.autoPlace(sig, map[string]*data.StockInfo{"600001": {Code: "600001", Name: "*ST测试", Price: 10, ChangePct: -1.5}})
	if len(*orders) != 0 {
		t.Fatalf("ST 股仍应被 ST 禁买门拦截, got %d orders", len(*orders))
	}
	if strings.Contains(buf.String(), "板宽不可得") {
		t.Fatalf("ST 不应再报板宽不可得, log=%s", buf.String())
	}
}
