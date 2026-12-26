// alerter.go 阈值告警（§WS-L 维5）：对量规/计数器做规则评估，支持
// 「持续 for 时长才触发」（防毛刺）、去重（触发后不重复推送）、恢复通知。
// 复用 opslog 留痕；评估器为纯函数可单测，scoreCycle 周期性调用。
// §高-3（2026-09-22 傍晚批）：评估出的事件不再只落日志——出站路由/限频/日汇总见
// alert_routing.go（同包），本文件保持"纯评估器"职责。
//
// English: threshold alerting (WS-L 维5). Rules over gauges/counters with a "sustained for"
// state machine (noise-free), dedup (fire once), and recovery notifications. Pure evaluator for
// tests; the engine score cycle invokes it periodically. Egress/routing lives in alert_routing.go.
package metrics

import (
	"fmt"
	"time"

	"quant-trading-v2/internal/opslog"
)

// AlertRule 一条阈值告警规则。
// English: one threshold alert rule.
type AlertRule struct {
	Name      string  `json:"name"`      // 规则名（唯一，状态键）
	Metric    string  `json:"metric"`    // 指标名（gauge 名）
	Op        string  `json:"op"`        // gt | ge | lt | le
	Threshold float64 `json:"threshold"` // 阈值
	For       string  `json:"for"`       // 持续触发时长（如 "60s"），空=立即
	Level     string  `json:"level"`     // p1 | p2（推送等级）
	Message   string  `json:"message"`   // 告警文案
}

// DefaultAlertRules 出厂默认规则（WS-L）。
// English: factory-default alert rules.
func DefaultAlertRules() []AlertRule {
	return []AlertRule{
		{Name: "breaker_open", Metric: "breaker_active", Op: "gt", Threshold: 0, For: "0s", Level: "p1", Message: "实盘网关熔断中"},
		// §DEADGAUGE（2026-09-23 傍晚批收尾）：下面三条规则 09-15 注册时都只有规则没有数据源
		// （全仓无 SetGauge 赋值点 = 永不触发，audit N-1 同族），现各自接上真实来源：
		//   order_fail_rate_milli ← 本包 order_rate.go（§R4-9 累计计数器做 5 分钟窗增量换算）
		//   settlement_diff_count ← trading/settlement.go（三方对账三类差异条数之和）
		//   llm_cooldown_count    ← engine/scoring_loop.go（llm.Client.KeysInCooldown，与 pickKey 同判据）
		{Name: "order_fail_rate", Metric: "order_fail_rate_milli", Op: "gt", Threshold: 50, For: "300s", Level: "p1", Message: "下单失败率 >5%（连续5分钟）"},
		{Name: "quote_stale", Metric: "quote_staleness_sec", Op: "gt", Threshold: 60, For: "60s", Level: "p2", Message: "行情报价陈旧 >60s"},
		// §UPDLINK（2026-09-22 H-4）：网关→引擎上行回报链停摆。网关心跳 60s 一发，连续 5 个周期
		// 无入账即为异常（生产实录：SSE 广播锁被 double-close panic 永久占用，回报挂死 1h45m、
		// 实盘账冻结，而引擎日志看起来完全正常——这条规则就是把那段静默期变成 p1 告警）。
		{Name: "uplink_stale", Metric: "uplink_staleness_sec", Op: "gt", Threshold: 300, For: "120s", Level: "p1", Message: "网关上行回报停摆 >5 分钟（实盘账不再更新，查 SSE/回报端点）"},
		// §UPDLINK 兜底自监控：有界广播放弃推送 = SSE 侧存在持锁阻塞（正常持锁仅微秒级，
		// 一次超预算即异常，不等第二十五次）。
		{Name: "sse_broadcast_skipped", Metric: "sse_broadcast_skipped_total", Op: "gt", Threshold: 0, For: "0s", Level: "p1", Message: "SSE 广播锁超预算丢推送（上行回报入口曾被堵住的同族形态）"},
		{Name: "settlement_diff", Metric: "settlement_diff_count", Op: "gt", Threshold: 0, For: "0s", Level: "p1", Message: "交割单对账出现差异"},
		// §OPS-MATURITY ④（2026-12-11）：对账差异**已按配置联动停单**。与上面那条 settlement_diff
		// 刻意分家——那条是"有差异"（可能还在容忍阈内、只告警），这条是"实质差异 + 已摁住手"，
		// 处置动作完全不同（前者看差异，后者先解除 halt 再查账）。量规 settle_auto_halt_count 由
		// server.maybeHaltOnSettleDiff 置 1、下一次对账评估复位 0（销案），属"此刻正疼"⇒ p1 必推。
		{Name: "settle_auto_halt", Metric: "settle_auto_halt_count", Op: "gt", Threshold: 0, For: "0s", Level: "p1", Message: "对账实质差异已自动停单（需人工核对差异并解除 halt）"},
		// §D4（2026-09-22 PM 修复批）：日终结算失败当日会按 10 分钟节流自动重试，本规则盯"当日
		// 连续失败次数"（settlement.go 失败抬升、成功归零，是真实赋值不是 N-1 那种死规则）。
		// 触发即说明三方对账这道日终安全网今天到目前为止没跑成——差异/漏单不会被发现。
		{Name: "settle_failed", Metric: "settle_fail_streak", Op: "gt", Threshold: 0, For: "0s", Level: "p2", Message: "交割单三方对账失败（当日自动重试中，成功后自动恢复）"},
		// §P2-E（2026-10-06 修复批 波 5）：对账的**第三态**必须有人读。上面那条规则只管"抛错了"，
		// 而 SettleDay 还有两条不抛错、却什么都没比对的出口（网关未连接 / 执行器不支持交割单），
		// 旧实现把这两条也记成成功 ⇒ 全天没比对一次而告警面一条都不响。
		// 量规 settlement_state 由 trading/settlement.go 的 SettleDay 每次调用 defer 写一次
		// （0 未得出/未跑过、1 已对账、2 未连接跳过、3 执行器不支持），规则用 `ge 2` 判"本轮未验证"：
		// 0 与 1 都在阈值之下，所以启动后到当日第一次对账之前这段**不会假红**（这是"必须回落"
		// 类判据的常见自伤形态，见 §0929 心跳那批的教训）；一旦真对完账写回 1，成对 recover 自动销案。
		// For=300s：网关未连接属可自愈的瞬时状态（重连通常在一两分钟内），给一个恢复窗防毛刺，
		// 而结构性不支持（3）会一直挂着——持续破线由评估器 Firing 态 + 路由冷却窗去重，不刷屏。
		{Name: "settlement_not_verified", Metric: "settlement_state", Op: "ge", Threshold: 2, For: "300s", Level: "p2", Message: "交割单三方对账本轮未验证（网关未连接或执行器不支持），当日差异不会被发现，查网关连接/执行器配置"},
		{Name: "llm_cooldown", Metric: "llm_cooldown_count", Op: "gt", Threshold: 2, For: "60s", Level: "p2", Message: "LLM 冷却数超阈值"},
		// §AUDIT-PM 2026-09-15 buyCh 深度预警：容量 64，过半仍在排 = 下单风暴或网关变慢（P2）。
		{Name: "buy_queue_high", Metric: "buy_queue_depth", Op: "gt", Threshold: 32, For: "60s", Level: "p2", Message: "自动买入队列积压 >32（网关变慢或信号风暴）"},
		// §ADJ-BASIS-2（2026-09-23）：已应用因子战法的复权口径基线失效条数 >0 即 p1。
		// 赋值点：internal/research/apply.go markStaleAdjBasis（每次读战法库都刷新，含"没有库"清零）。
		// 语义是"这些战法的 weights/buy_threshold 是在 §ADJ 修正前的复权面板上拟合的，历史依据已失效"，
		// 缺省只告警不停投（处置权在 owner），持续触发由评估器 Firing 态 + 路由冷却窗去重，
		// 每个轮询节拍不会再刷一条。
		{Name: "applied_factor_stale_basis", Metric: "applied_factor_stale_basis_count", Op: "gt", Threshold: 0, For: "0s", Level: "p1", Message: "已应用因子战法复权基线已失效（参数缺历史依据，需重跑寻优+审批）"},
		// §ADJ-BASIS-2P（2026-09-23）：形态战法同一条链的第二侧。刻意**不复用**上面那条指标——
		// 因子库与形态库由不同调用点各自读库，共用一个 gauge 就会"后读者覆盖前读者"，
		// 报出来的条数不是任何一侧的真值（§DEADGAUGE 的反面形态：值在、但失真）。
		// 赋值点：internal/research/apply.go markStaleAdjBasisPatterns（含"没有库"清零）。
		{Name: "applied_pattern_stale_basis", Metric: "applied_pattern_stale_basis_count", Op: "gt", Threshold: 0, For: "0s", Level: "p1", Message: "已应用形态战法复权基线已失效（条件阈值缺历史依据，需重跑寻优+审批）"},
		// §CAL-GATE（2026-09-25 D-25-1）：交易日历未加载即告警——时段判据的缺省方向是 fail-open
		// （日历没加载时法定节假日按周末口径当交易日），这方向是刻意的（宁可多跑不漏跑真交易日），
		// 但"今天其实在 fail-open"必须说出来：D-25-1 的实录就是中秋休市日被整天当盘中出信号。
		// 赋值点：engine/scoring_loop.go refreshStalenessGauges（每 30s、会话门禁之前，休市日也在喂）。
		// For=300s：给启动后首个 API 刷新/磁盘缓存读取留重试余量；触发即 p1——引擎对"休市"失明期间
		// 信号、实盘建议、熔断健康判定全部按盘中口径跑。
		{Name: "trading_calendar_not_loaded", Metric: "trading_calendar_loaded", Op: "lt", Threshold: 1, For: "300s", Level: "p1", Message: "交易日历未加载：法定节假日正被当交易日（fail-open），休市日会照常出信号，查 hithink 日历接口/磁盘缓存"},
		// §0925EVE-A2（2026-09-25）：kill-switch 按下后有委托撤不掉。撤单失败的单仍挂在网关侧，
		// 而操作者界面若只显示成功数就是「降级报成功」——紧急停止语义下这是资损面，p1 不降级。
		// 赋值点：trading/controller.go HaltAll（每轮以失败笔数覆写，全成功写 0 供 resolved 销案）。
		// For=0s：HaltAll 是人工动作触发的瞬时批量结果，失败即事实成立，不存在"毛刺需要持续观察"。
		// 接法与上面 trading_calendar_not_loaded 同款：量规 + 规则 + 路由表条目，不引入新机制。
		{Name: "halt_cancel_failed", Metric: "halt_cancel_fail_count", Op: "gt", Threshold: 0, For: "0s", Level: "p1", Message: "kill-switch 批量撤单存在失败：紧急停止下仍有在途未成交委托挂网，按 /api/qmt/halt 响应 failed 明细逐单人工处置"},
		// §0925EVE-C1（2026-09-25）：实盘腿战法库闸（§95/LIB-GATE 回放侧判红的对偶）。两条规则、两份
		// 文案严格分家——"读库失败"与"库里真没启用规则"是两种处置（查文件可读性 vs 查启用状态），
		// 不许混成一条。赋值点：engine/registry.go gateLiveStrategyLibrary（每次账号引擎装配刷新）。
		// 量规缺省（进程还没装配过引擎）读到 0，恰好落"不触发"侧——不会把"没人登录"误报成"库挂了"。
		// fail-close 语义=当轮不出新建议（runner 置空），不熔断资金：与 §CB 防误熔同一方向。
		// For=0s：装配事件是离散事实（这一次读失败/零条就是发生了），不存在需要持续观察的毛刺。
		{Name: "live_strategy_library_not_loaded", Metric: "live_strategy_library_load_errors", Op: "gt", Threshold: 0, For: "0s", Level: "p1", Message: "实盘战法库读取失败（当轮已 fail-close 不出新建议，未熔断资金）：applied_factors.json/applied_patterns.json 存在但不可读/损坏，查数据目录挂载与文件权限——这是读库故障，不是库里没规则"},
		{Name: "live_strategy_no_enabled_rules", Metric: "live_strategy_no_enabled", Op: "gt", Threshold: 0, For: "0s", Level: "p1", Message: "实盘战法库读取成功但零条启用规则（当轮已 fail-close 不出新建议，未熔断资金）：库里真没有启用的因子/形态战法（缺失/为空/全停用），查战法库启用状态——这不是读库故障"},
		// §0929HB-1/-2/-3（2026-09-29 全量审计批 ⑪-4）：三条「应有值缺失」型业务心跳。
		// 上面全部规则都是"越界才报"型，而本系统最危险的静默失效形态是"该有的数没了"：
		// 引擎每 30s 照常打分、进程应答正常、外部三条探针全绿，决策面却整天空转。
		// 三条都是量规+规则+路由三件套（§DEADGAUGE 纪律：注册规则必须有赋值点，
		// 键名与写端严格同源，heartbeat_lock_test.go 钉这条）；赋值点分别在
		// internal/engine/heartbeat.go、internal/trading/heartbeat.go、
		// internal/server/library_staleness.go（各文件头写明口径与不这样判的理由）。
		//
		// HB-1 盘中零固化信号：量规本身就是"当日盘中零信号的秒数"（非盘中/非实盘写 0），
		// 阈值 1800s=30 分钟。For=60s 只防单轮毛刺，不再叠加计时义务（时长已在写侧算好，
		// 这里再 For 300s 会把告警推迟到 35 分钟，读起来像阈值是 35 分钟）。
		{Name: "signal_zero_in_session", Metric: "signal_zero_session_sec", Op: "gt", Threshold: 1800, For: "60s", Level: "p1", Message: "交易日盘中已 30 分钟零固化信号：战法扫描/行情源/库任一环节静默断都会长这样（引擎日志看着完全正常）。看板核对当日信号批次与战法库读数，先确认扫描有没有在跑"},
		// HB-2 有卖出但已实现盈亏恒为 0：0/1 量规，与日内亏损熔断闸读同一个函数
		// （§0927AUDIT-D1 修的就是"同一量在两个读数点各写一遍公式"）。持续 300s 才报——
		// 卖出刚入账、成本尚未摊平时会短暂为 0，属正常过渡态。
		{Name: "realized_pnl_zero_with_sells", Metric: "realized_pnl_zero_with_sells", Op: "gt", Threshold: 0, For: "300s", Level: "p2", Message: "当日有卖出成交但已实现盈亏恒为 0：日内亏损熔断闸与成交页此刻同时看不到亏损（成本取不到或卖出腿方向/费用没入账），查成本口径与卖出腿费用入账"},
		// HB-3 已应用战法库陈旧：量规是"两份库文件较近一次 mtime 距今的天数"（两份都缺写 0，
		// 那种成因归上面的 no_enabled 那条 p1，文案严格分家）。阈值 14 日历日=夜间寻优/审批链
		// 停摆两周；变更本身由 §0929LIB-WATCH 的热加载+审计行负责，这条只补"长期没有变更"。
		{Name: "library_stale_days", Metric: "library_stale_days", Op: "gt", Threshold: 14, For: "0s", Level: "p2", Message: "已应用战法库 14 天以上未更新：夜间寻优/审批链可能整段停摆，引擎仍在按旧规则出信号（§0929LIB-WATCH 只在库真的变了才动，看不见「一直没变」）；查 quant-research 夜间任务与候选审批队列"},
		// HB-5 券商行情主源不通（§SUBSCRIPTION-A，2026-11-01 owner 改判「默认把券商信息源开关打开，
		// 要保证券商的数据源通畅、功能如预期上线」）：行情四键出厂开之后，最需要防的是
		// "开关是开的、通道是死的"——旧实现只剩一条 60s 节流日志，现网看不出区别（静默无效）。
		// 量规 feed_broker_state 由 engine/scoring_loop.go refreshStalenessGauges 在盘中每 30s 喂：
		// 0 不适用（未启用/未装配/非盘中）、1 活着、2 被 401/403 拒、3 自身读数不可用（J1/J2/J3）、
		// 4 启用了却一轮都没跑。规则用 ge 2 ⇒ 0/1 都在阈值下，启动到首轮之间不假红。
		// For=300s：QMT 客户端重启、行情瞬时断流都在一两分钟内自愈，与 quote_stale 同口径给恢复窗。
		{Name: "broker_feed_unavailable", Metric: "feed_broker_state", Op: "ge", Threshold: 2, For: "300s", Level: "p2", Message: "券商行情主源盘中不可用（值=2 钥匙被撤/无效→补钥匙；值=3 通道或自身读数不可用→查网关进程与 xtdata 推送；值=4 启用了却一轮没跑→feed 轮询没起来，改过 qmt_feed_enabled 需重启 quant）：价格已退回后备外部源，覆盖率/逐票来源读数见 /api/status.quote_feed"},
		// HB-4 休市日仍有当日新固化信号（§0929HB-4，与 HB-1 反向）：量规是"今天不是交易日、
		// 但 GeneratedAt 落在今天的固化信号条数"（交易日恒写 0，见 internal/engine/heartbeat.go
		// closedDayPinnedCount）。现场成因＝09-25 中秋休市当日固化数 470→481：休市判定
		// fail-open（日历未加载/行情源仍在供数）时引擎照旧扫描，而新信号会落进**上一交易日那一桶**
		// （TradingDayDate 回退），界面上完全看不出"休市日在出信号"。
		// 阈值取 gt 0 而不是"多少条才算"：休市日的正确读数只有一个值——0。For=600s 只防
		// 一轮毛刺/重启回填竞态，不改变"任何一条都是异常"的口径。
		{Name: "signal_pinned_on_closed_day", Metric: "signal_closed_day_pinned", Op: "gt", Threshold: 0, For: "600s", Level: "p2", Message: "休市日仍有当日新固化信号：日历判定 fail-open 或行情源仍在供数，引擎在不是交易日的那天照常扫描出信号（新信号会并进上一交易日那一桶，前端看不出来）。查 trading_calendar_loaded 是否为 0、行情源休市闸门；09-25 中秋 470→481 即此形态"},
		// HB-6 关键市场读数盲区（§INDEX-BLIND，2026-11-02 owner 裁决 3「再加一个日汇总档」）。
		// 成因是现网账，不是设想：11-02 大盘指数只有东财一条腿 + 10 分钟 last-known-good，
		// 东财族 14:17 起对本机间歇 TLS 重置 ⇒ 14:36 起 IndexChangePct=NaN，目标封顶半仓、
		// 当天不做 T，全天 545/859 条决策快照在盲区态，而**没有任何一条告警响过**
		// （同期 broker_feed_unavailable 13:05 倒是 fire 了，说明通道是活的，缺的就是这条规则）。
		// 判据用 ge 3：值 2（后备腿接管或吃 LKG，陈旧但真实）在阈值下——那一档该去查"谁在退"，
		// 不是"钱被挡住了"，把它混进必推就会天天响（与 J0/J2 必须分形是同一条纪律）。
		// For=300s：单次取数抖动与熔断 30s 冷却窗都会在一两分钟内自愈，与 quote_stale 同口径给恢复窗。
		{Name: "market_data_blind", Metric: "sizing_blind_state", Op: "ge", Threshold: 3, For: "300s", Level: "p2", Message: "关键市场读数缺失（盲区）：目标仓位已封顶 50%、当日日内 T 整体关闭。dims 看 /api/funds/today.missing_key_dims、点位来源看 index_source——缺大盘指数先查东财族/新浪/腾讯三条腿谁断了，缺市场状态/情绪先查状态机与涨停池；不是闸门坏了，也别去翻风控"},
		// HB-7 指数读数长期靠后备腿/陈旧值（同量规值=2，进日汇总不即时推送，owner 裁决 3）。
		// 为什么单独一条而不是把上面那条的阈值降到 2：2 档的处置方向是"主链在退，还能交易"，
		// 天天弹窗会把人训练成忽略真告警；它该出现在日汇总里（连续几天就说明出厂开的多源腿
		// 其实一直没生效），而不是和"钱被挡住"共用一个通道。For=900s：盘中偶发一次退避不算事。
		{Name: "market_data_stale", Metric: "sizing_blind_state", Op: "ge", Threshold: 2, For: "900s", Level: "p2", Message: "大盘指数读数长期来自后备腿或 last-known-good（值=2）：点位仍真实，但主链在退，查 push2/镜像可达性与熔断明细 /api/status.data_source_breakers"},
		// HB-8 远端执行腿失联（§FRIEND-LEG，2026-11-02）：朋友机器上的 QMT+网关那条执行腿。
		// 为什么要单独一条（而不是靠 uplink_stale / breaker_open）：远端腿最坏的形态是
		// 「它还在往上报成交与持仓（上行数字看着完全新、breaker 也不熔），而下行指令已经送不到」
		// ——上行那两条告警看的都是"有没有回报"，恰好都被这形态喂得好好的。
		// 量规 friend_leg_state 由 engine/scoring_loop.go refreshStalenessGauges 在盘中每 30s 喂，
		// 取**全部账号控制器里的最坏档**（SetGauge 无标签，进程级只有一个数）；
		// 赋值点是 trading.Controller.FriendLegState()，纯读、不发 HTTP。
		// 规则用 ge 2 ⇒ 0（这台机器上没有远端腿，运营单机部署恒此档）与 1（远端腿可达）都在阈值下，
		// 启动到首轮探测之间那几秒的 2 由 For=300s 吃掉，不假红。
		// For=300s：那台机器重启客户端/瞬时断 overlay 都在一两分钟内自愈，与 broker_feed_unavailable
		// 同口径给恢复窗。本条**只是读数**：不许在这里动下单判定、熔断语义或 /health.ok（owner 边界）。
		{Name: "friend_leg_unavailable", Metric: "friend_leg_state", Op: "ge", Threshold: 2, For: "300s", Level: "p2", Message: "远端执行腿（朋友机器上的 QMT+网关）异常（值=2 腿连不上→查那台机器是否开机、QMT/网关进程是否起了、overlay 链路是否通；值=3 钥匙已撤但未触达→该账号当日不再推新单，按 RUNBOOK 手动停腿清待发，钱还在对面手上）：本读数只报不断，下单侧仍由熔断器与 kill-switch 各自说话"},
		// HB-9 卖出意图未送达券商（§SELL-UNDELIVERED，第 25 条，owner 早前裁定「要加」，
		// 2026-11-19 补齐；PLAN_SELL_BLIND §2.1/B3 的口径一字未改）。
		// 为什么必须单独立一条而不是靠 order_fail_rate：后者在外脑通道断时会被折进静默域
		// （scoring_loop 的静默域按"通道整体不可用"给 order_fail_rate/uplink_stale 降噪），
		// 而 2026-11-17 的现场恰恰是"通道断 + 引擎自己发了 6 笔卖出全部 发送失败"，
		// 那次 order_fail_rate 08:35 响过一次就沉了——通道断的那天正是"卖不出去"最该叫人的那天。
		// 判据用 gt 0：卖出失败在正确状态下只有一个读数＝0；For=0s 不给宽限
		// （不是取数抖动，是已经写进库的事实，等两分钟只会让敞口多开两分钟）。
		// 量规 sell_undelivered_today 由 engine/heartbeat.go 每轮打分喂
		// （store.CountSellUndelivered：当日 + 本账号 + side='卖出' + status='发送失败'）。
		// 本条同样**只是读数**：不在这里、也不在心跳里动下单判定或熔断语义。
		{Name: "sell_undelivered", Metric: "sell_undelivered_today", Op: "gt", Threshold: 0, For: "0s", Level: "p1", Message: "今日有卖出意图未送达券商（止损/止盈可能没执行，裸敞口还开着）：先看盒子网关 /health.live_ready 与内置策略的 sell_blind 读数，确认柜台是否收到委托；必要时人工处置。本条不随通道静默——通道断的那天正是它最该响的那天"},
		// ALERT-26（2026-11-29 owner 裁决 2）：个股资金流停更必推。
		// 量规 stock_flow_stale_trading_days 是**交易日龄**（非自然日）；timer Mon..Fri 15:35 +
		// 17:00 兜底，正常最多落后 1 个交易日，落在阈值 2 以下。gt 2 即落后 ≥3 个交易日，
		// 说明整条采集链断了（timer / 盒子中继 / 东财上游），FlowToday/Flow5d/flow_resid
		// 已经在拿陈旧读数打分，必须叫人。For=0s：交易日龄不是取数抖动，连续三交易日没采
		// 已是事实，再等只会让陈旧读数多打分一天。
		// /api/status.flow 六键是唯一真相源（stock_flow_day/codes/total/coverage/known），
		// 本条只把库里的日期事实搬到量规，不在这里判采集链哪一段坏了。
		// English: p1 push when stock moneyflow lags >=3 trading days (timer runs weekdays 15:35).
		{Name: "stock_flow_stale", Metric: "stock_flow_stale_trading_days", Op: "gt", Threshold: 2, For: "0s", Level: "p1", Message: "个股资金流停更（落后 ≥3 个交易日）：FlowToday/Flow5d/flow_resid 三条腿开始拿陈旧读数打分，查 flow_collector 采集点 enabled/control_revision / 盒子采集计划任务 / 云端 flow ingest / 东财侧（/api/status.flow 六键是唯一真相源）"},
		// §292 A8-3/A8-6（2026-12-02，第 27 条）：资金流腿长期降频到兜底档。
		// 为什么单独立一条而不是把 market_data_stale 的阈值挪过来：这两条腿的处置方向完全不同
		// （指数是"点位在退"，资金流是"乘子少一项"），折成一句就会天天混着响。
		// 量规 flow_downgrade_state 由 engine/scoring_loop.go refreshStalenessGauges 在盘中每 30s 喂：
		// 0 满速 / 1 降频一档（180s）/ 2 兜底档（600s）。规则用 ge 2 ⇒ 只有"连续 5 轮整轮失败"
		// 才进日汇总；一档降频是"上游在抖、我们主动让路"，不该打扰人。
		// 走日汇总（RouteDaily）不占必推位：这条腿缺数据的方向是"少一个金额乘子"，不是"停摆"，
		// 与 market_data_stale 同族（持续状态走日汇总，否则主链一退就是每 30 分钟一条）。
		// For=900s：偶发一次退避/重启后的首轮不算事。
		// English: p2 daily when the money-flow legs sit at the 600s floor for 15 minutes.
		{Name: "flow_downgraded", Metric: "flow_downgrade_state", Op: "ge", Threshold: 2, For: "900s", Level: "p2", Message: "资金流取数腿长期处于兜底档（600s 一轮）：连续多轮整轮失败（东财 fflow 被 WAF 掐 / 盒子节点全降级 / 广州直连也不通）。资金流 blend 少一项乘子、四象限可能恒 Neutral——看 /api/status.flow 的 market_fail_streak / market_src / market_nodes_active 与 /api/status.data_source_breakers"},
		// §FACTOR-LIFECYCLE（2026-12-07，第 28 条）：因子级健康度异常（零信号 / 分布漂移 / 拥挤）。
		// 为什么单独立一条而不是复用 library_stale_days：那条盯的是"战法库多久没动过"（研究链产出节拍），
		// 这条盯的是"已启用的因子还在不在产出信号"——fac_172~179 那种形态是**库没变、信号没了**，
		// 用库陈旧度结构上看不见（库一直是 37 条不动正好让它永远不报）。
		// 为什么走日汇总不占必推位：因子衰减是周尺度趋势，不是"钱此刻被挡住"；持续状态每 30 分钟
		// 推一条只会把真告警训练成噪音（与 library_stale_days / market_data_stale 同族纪律）。
		// 量规 factor_health_stale 由 research.evaluateFactorHealth 每晚写一次当天 stale/drift/crowded 因子数；
		// 值=0 时合法性由 setGauge 侧保证（不写 0 就永不触发——这里约定写入即代表当天评估过）。
		// 只告警不干预：这条规则不会改任何战法 Enabled，处置永远是人工看 [factor-health] 日志。
		// English: p2 daily when the nightly factor-health pass flags any stale/drift/crowded factor.
		{Name: "factor_health_stale", Metric: "factor_health_stale", Op: "ge", Threshold: 1, For: "0s", Level: "p2", Message: "因子级健康度异常（零信号/漂移/拥挤）：夜间 [factor-health] 日志逐个点名 factor=… verdict=…，库内 research_factor_health 表按 created_at 可查历史。先确认是因子真失效还是上游输入停更（D1/资金流/板块表哪条空）——这条只报不断，战法状态未改"},
		// §HUANGTAI P6（2026-12-07，第 29 条）：止盈腿卖出却亏钱（TP_BELOW_COST_SELL）。
		// 2026-12-07 皇台酒业（000995）的形状：09:35:35 载体 Stage-0 止盈腿以 16.53 卖出 1000 股，
		// 真实成本 ≈16.693438 ⇒ 实亏 ≈−0.98%，而报表上只看到「买入行少赚了点」——因为卖出被
		// FIFO 摊进买入行，亏损没有自己的行。现在卖出腿是一等公民（trade_result_legs），
		// 这条规则就是让"止盈止出了亏损"下一次自己现形，而不是等人手工重放。
		// 为什么走日汇总：它是"已经发生的一笔账"，不是"此刻钱被挡住"；必推位要留给停摆类。
		// 量规 tp_below_cost_sell_today 由 engine 每轮喂当日止盈腿中 realized_pnl<0 的条数。
		// English: p2 daily when any take-profit leg actually realized a loss (the Huangtai shape).
		{Name: "tp_below_cost_sell", Metric: "tp_below_cost_sell_today", Op: "gt", Threshold: 0, For: "0s", Level: "p2", Message: "今日有止盈腿（take_profit / take_profit_clear）卖出后是亏的：说明止盈线落在了成本价之下（成本口径漂移或限价/滑点吃穿）。看 /api/positions/real 的 today_sell_legs.tp_below_cost_legs 与 /api/qmt/trade-results 的 sell_rows（basis_at_sell 对 price），先核 fills 成本重放是否完整（/api/status.cost_drift），再核载体 tp_plan.cost 是否过期"},
		// §SELL-EXIT W8（2026-12-08，第 30 条）：在途卖单锁死可卖量（can_use==0）——
		// 12-08 实录：手动涨停价挂单把全部可卖量冻结，止损/做 T/尾随清仓全部发不出，
		// 盒侧只有一条不带 code 的 skip。量规由上行 diagnostic 事件聚合（qmt.go）。
		// 走日汇总不占必推位：它是"已经发生的一笔账"，不是"此刻停摆"（与 tp_below_cost_sell 同形）。
		{Name: "sell_blocked_by_frozen_qty", Metric: "sell_frozen_qty_skips_today", Op: "gt", Threshold: 2, For: "0s", Level: "p1", Message: "今日多笔卖出被『可卖量=0』挡下：在途卖单（含人工挂单）锁住了全部可卖量，止损/做T/尾随清仓均已停用。请先处理挂单（撤单或等成交）；若这是有意的锁仓，请改用持仓页的锁仓开关（PATCH /api/positions/{code}/flags），别用挂单当熔断器"},
		// §ADJ-OPS（2026-12-26，第 32-34 条）：复权离线审计与影子对账告警。
		// 三条均由 internal/server/data_quality_metrics.go 在每次 Prometheus 导出前按
		// ths_adj_audit_runs（只认 source='formal'）的真实读数写入对应 0/1 量规；
		// 与 Prometheus 外部规则同源同阈值，全部走必推（RoutePush）。
		{Name: "adj_audit_failed", Metric: "adj_audit_failed_flag", Op: "gt", Threshold: 0, For: "5m", Level: "p1", Message: "复权数据审计失败（verdict=fail）：禁止自动审批，查 quant_adj_audit_verdict 与 ths_adj_audit_runs 最新失败行"},
		{Name: "adj_audit_stale", Metric: "adj_audit_stale_flag", Op: "gt", Threshold: 0, For: "30m", Level: "p1", Message: "复权审计停摆（增量落后 >1 或周度全量落后 >5 个交易日）：查 quant-adj-audit.timer / quant-adj-audit-full.timer 与日志"},
		{Name: "adj_shadow_mismatch", Metric: "adj_shadow_mismatch_flag", Op: "gt", Threshold: 0, For: "30m", Level: "p2", Message: "第二供应商影子对账不一致（shadow_status=mismatch）：阻断自动审批并核 quant_adj_audit_shadow_mismatches 与审计样本"},
	}
}

// AlertState 单条规则在评估器内的状态。
// English: per-rule state inside the evaluator.
type AlertState struct {
	Rule    AlertRule
	Since   time.Time // 连续低于/高于阈值窗口起点
	Firing  bool      // 当前是否处于触发态（已推送）
	FiredAt time.Time
}

// Alerter 进程内告警评估器。
// English: in-process alert evaluator.
type Alerter struct {
	states map[string]*AlertState
	now    func() time.Time
}

// NewAlerter 创建告警评估器。
func NewAlerter() *Alerter {
	return &Alerter{states: map[string]*AlertState{}, now: time.Now}
}

// Evaluate 对全部规则做一轮评估：输入规则表+当前量规值，输出本轮新触发与恢复的事件。
// 语义：指标越界持续满 For 时长才 fire；已 fire 后不再重复；回落恢复时发 recover。
// English: evaluates all rules against current gauge values, returning this round's fire/recover
// events. Fires only after the condition holds for the For duration; fires once; recovers on return.
func (a *Alerter) Evaluate(rules []AlertRule, values map[string]int64) []AlertEvent {
	if a.states == nil {
		a.states = map[string]*AlertState{}
	}
	if a.now == nil {
		a.now = time.Now
	}
	now := a.now()
	var out []AlertEvent
	for _, rule := range rules {
		val := float64(values[rule.Metric])
		below := !matchesOp(rule.Op, val, rule.Threshold)
		st := a.states[rule.Name]
		if st == nil {
			st = &AlertState{Rule: rule}
			a.states[rule.Name] = st
		}
		if below {
			st.Since = now
			if st.Firing {
				st.Firing = false
				opslog.Logf("quant", "告警恢复 [%s/%s] %s 值=%.2f", rule.Level, rule.Name, rule.Message, val)
				out = append(out, AlertEvent{Name: rule.Name, Level: rule.Level, Kind: "recover", Value: val, Message: rule.Message})
			}
			continue
		}
		if st.Since.IsZero() {
			st.Since = now
		}
		dur, _ := time.ParseDuration(rule.For)
		if !st.Firing && now.Sub(st.Since) >= dur {
			st.Firing = true
			st.FiredAt = now
			out = append(out, AlertEvent{Name: rule.Name, Level: rule.Level, Kind: "fire", Value: val, Message: rule.Message})
			opslog.Logf("quant", "告警触发 [%s/%s] %s 值=%.2f", rule.Level, rule.Name, rule.Message, val)
		}
	}
	return out
}

// matchesOp 数值比较。
func matchesOp(op string, v, t float64) bool {
	switch op {
	case "gt":
		return v > t
	case "ge":
		return v >= t
	case "lt":
		return v < t
	case "le":
		return v <= t
	}
	return false
}

// AlertEvent 一次告警事件（触发/恢复）。
// English: one alert event (fire/recover).
type AlertEvent struct {
	Name    string  `json:"name"`
	Level   string  `json:"level"`
	Kind    string  `json:"kind"` // fire | recover
	Value   float64 `json:"value"`
	Message string  `json:"message"`
}

// String 告警事件的单行可读格式（级别/类型/消息/触发值）。
func (e AlertEvent) String() string {
	return fmt.Sprintf("[%s/%s] %s 值=%.2f", e.Level, e.Kind, e.Message, e.Value)
}

// EvaluateNow 用当前注册量规对默认规则做一轮评估（供 scoreCycle 调用）。
// English: evaluates the default rules against the currently registered gauges (for the score cycle).
func EvaluateNow(a *Alerter) []AlertEvent {
	vals := gaugeSnapshot()
	f64 := map[string]int64{}
	for k, v := range vals {
		f64[k] = v
	}
	return a.Evaluate(DefaultAlertRules(), f64)
}

// globalAlerter 进程级共享告警评估器（scoreCycle 周期调用）。
var globalAlerter = NewAlerter()

// GlobalAlerter 返回进程级告警评估器。
// English: returns the process-wide alert evaluator.
func GlobalAlerter() *Alerter { return globalAlerter }

// RunAlertEvaluation 用当前量规跑一轮告警评估，并把事件按路由表送出站（供 scoreCycle 节流调用）。
// §高-3（2026-09-22 傍晚批）：这里以前只做 log.Printf——规则触发但事件从不出站（"有评估、无出口"
// 的静默失效）。现在必推类（熔断/降级）走注入的 AlertSink（带冷却限频 + alert/resolved 成对），
// 日汇总类当天聚合、跨日补发。签名保持不变：调用点是 engine 的 30s 无参节流调用。
// 即使本轮没有任何事件也要调 Route()：冷却窗后悬置的销案、以及跨日的日汇总都靠这个节拍放行。
// English: runs one evaluation round and routes the resulting events out (push-class rules go to
// the injected AlertSink with cooldown + paired alert/resolved; the rest are aggregated daily).
// Signature is unchanged — the engine calls it with no arguments every ~30s.
func RunAlertEvaluation() {
	// §DEADGAUGE（2026-09-23）：派生量规先于评估刷新。order_fail_rate_milli 的数据源是本包内的
	// 累计计数器（§R4-9），由评估节拍换算成窗口失败率——不先刷新一轮，快照里永远是上一轮的值。
	refreshOrderFailRateGauge()
	events := globalAlerter.Evaluate(DefaultAlertRules(), gaugeSnapshot())
	for _, d := range globalAlertRouter.Route(events) {
		alertOutput.emit(d)
	}
}
