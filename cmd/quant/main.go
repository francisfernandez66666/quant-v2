// 文件概述（cmd/quant/main.go）
// ─────────────────────────────────────────────────────────────────────────────
// 本文件是 quant-trading-v2 量化交易系统的【进程入口】，负责整个引擎进程的
// 组装、启动与生命周期管理：
//
//  1. 进程级环境准备：强制 Asia/Shanghai 时区（交易时段判断依赖 time.Local）、
//     初始化数据目录与每日运维日志（opslog）。
//  2. 组件装配（按依赖顺序）：认证管理 → 行情 API（东财/同花顺/hithink 降级链）→
//     事件匹配器 → 配置管理器（含热重载）→ LLM 客户端（未配 Key 自动降级）→
//     新闻代理 → 策略引擎 → 板块扫描 → 报告/自选/持仓追踪 → HTTP 服务 →
//     模拟盘 → 研究库/实盘账本（trading.db / live.db）→ 推送器（桌面/网关/ntfy）→
//     5s 实时行情采集 → 多账号引擎注册表 → 实时触发引擎。
//  3. 双层调度循环：
//     - 近实时打分循环（默认 5s 节拍）：驱动所有账号引擎打分，休市时降频并执行
//     交易日滚动清空、盘后复盘、监控池同步；
//     - 主循环（main for-loop）：按市场时段（盘前/午前/盘中）异步驱动顶层编排
//     引擎，盘前"跑完即排下一轮"，盘中用自适应等待（新新闻到达或超时兜底）。
//  4. 信号处理与优雅停机：捕获 SIGTERM/SIGINT，先关 HTTP、停触发引擎，再取消根 ctx
//     让主循环退出、main 自然 return，defer 链（采集器/行情馈线/新闻代理 Stop 与句柄
//     关闭）统一收尾落盘（§0927AUDIT-D4：不再走 os.Exit 跳过 defer）。
//  5. 辅助函数：部署自检（verifyDeployment）、时段追回起点计算（sinceForSession）、
//     数据目录解析（getDataDir）、端口绑定（pickListener）、密钥脱敏（redact）等。
//
// 所有后台常驻 goroutine（行情采集/触发引擎/打分循环）均通过 defer 或 ctx cancel
// 与进程退出路径对齐；HTTP 监听采用 fail-fast 策略（端口被占即退出，防双实例写库）。
//
// Package main 量化交易系统入口：初始化所有模块（认证、行情、策略、板块、新闻、风控），
// 按市场时段循环驱动顶层编排引擎。
package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // §TZ1 内嵌 IANA 时区库：Windows/精简容器保证 Asia/Shanghai 可加载

	"quant-trading-v2/internal/assetclass"
	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/display"
	"quant-trading-v2/internal/engine"
	"quant-trading-v2/internal/goldsignal"
	"quant-trading-v2/internal/llm"
	"quant-trading-v2/internal/llmcfg"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/newsagent"
	"quant-trading-v2/internal/notify"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/paper"
	"quant-trading-v2/internal/report"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/risk"
	"quant-trading-v2/internal/sector_agent"
	"quant-trading-v2/internal/server"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/strategy_engine"
	"quant-trading-v2/internal/trading"
	"quant-trading-v2/internal/trigger"
)

// buildCommit 构建期注入的 git 提交指纹（-ldflags "-X main.buildCommit=$(git rev-parse --short HEAD)"）。
// 未注入时显示 "unknown"——用于 §R6 P1-1 部署漂移自检：日志/告警可据此判断线上二进制与代码头是否一致
// （2026-09-01 实录：广州旧二进制缺 d09c07a 执行器重建修复，开关打开引擎仍用 Noop executor）。
// 相较仅靠文件时间戳/大小，短 SHA 可与本地 git 直接比对，瞬间定位漂移。
// English: git short-SHA stamped at build time via -ldflags; "unknown" when not injected. Used by the
// §R6 P1-1 deployment-drift self-check to detect a binary running behind its source commit.
var buildCommit = "unknown"

// main 进程外壳：唯一的职责是「等 run() 走完 defer 链收尾，再按退出码结束进程」。
// §W7-FATAL（2026-10-06 修复批 波 7）：原来进程体直接写在 main 里，启动期两处 log.Fatalf
// （HTTP 监听失败、staging 守卫）加上 auth init 一处，都是在 main 的 defer 链**之外**终结进程——
// 那时 fetcher.Stop / qmtFeed.Stop / nAgent.Stop / 状态文件句柄 Close / trigCancel 一个都不执行。
// §0927AUDIT-D4 已经把**停机路径**的 os.Exit(0) 换成「主循环退出 → return → defer 链」，
// 启动路径留着同样的洞，是因为当时没有地方能「return 出一个退出码」：把进程体搬进 run() int，
// 退出码交给 main 的 os.Exit，defer 收尾与退出码就不再互斥。这不是把 fail-fast 改成软失败——
// staging 检测到 qmt.enabled=true 依然拒绝启动、依然非零退出，只是走同一条收尾链。
// English: main is now a thin shell — run() holds the process body so every startup abort still
// unwinds the defer chain (fetcher/feed/agent Stop, state-file close) before os.Exit carries the code.
func main() {
	if code := run(); code != 0 {
		os.Exit(code)
	}
}

// run 系统入口的进程体：初始化数据目录、认证、行情 API、LLM、新闻代理、策略引擎等所有组件，
// 然后进入主循环，每 5 分钟驱动一次顶层编排引擎（engine.Engine）。
// 返回值＝退出码（0＝正常收尾；非 0＝启动期 fail-fast，但 defer 链照常执行）。
func run() int {
	// §启动顺序 0：日志带文件:行号，便于多 goroutine 场景下定位输出来源；打印构建指纹。
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	log.Printf("[deploy] 二进制构建指纹: buildCommit=%s（未注入显示 unknown，用于比对代码头是否一致）", buildCommit)

	// 时区加固：全部交易时段判断基于 time.Local（如 CurrentSession / 主循环 sinceForSession），
	// 服务器若在海外（如首尔 KST=UTC+9）或系统默认 UTC，会导致开盘/收盘/盘前窗口整体偏移。
	// 统一强制 Asia/Shanghai（北京时间，A 股交易时区）；仅当外部显式设置 TZ 环境变量时遵循外部值。
	// systemd 侧同时设置 TZ=Asia/Shanghai 双保险。
	// English: force Asia/Shanghai as process timezone so trading-session windows (which read time.Local)
	// align with A-share trading hours even on overseas hosts (e.g. Seoul KST) or UTC-default Ubuntu.
	// An explicit external TZ env var overrides this default.
	if os.Getenv("TZ") == "" {
		os.Setenv("TZ", "Asia/Shanghai")
		if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
			time.Local = loc
		}
		log.Printf("[main] 进程时区已固定为 Asia/Shanghai (北京时间), 当前 %s", cntime.Now().Format("2006-01-02 15:04:05 -07:00"))
	}

	// 数据目录：存放认证、配置、报告、自选等持久化文件
	dataDir := getDataDir()
	os.MkdirAll(dataDir, 0755)

	// §DAILY_OPSLOG 每日系统运行日志：quant/research 双进程共写的按日核心记录
	// （订单/成交/对账/熔断/任务生命周期……策划性低频事件），详见 internal/opslog 包注释。
	// 独立 opslog 子目录：数据目录根已很拥挤，日志按天集中收纳便于巡检与整体备份。
	opslog.Init(filepath.Join(dataDir, "opslog"), 0)
	opslog.Logf("quant", "引擎进程启动 dataDir=%s tz=%s", dataDir, time.Local.String())

	// 认证管理：初始化用户库。§GAP2-W1 移除"首次启动自动创建 admin/admin123"——
	// 全世界都知道的弱口令在公网等于无门；现在全新部署必须走 POST /setup 原子初始化
	// （SetupInitialAdmin 单临界区完成检查+建号+标记，防并发双 admin），由部署者自设强口令。
	// 存量部署不受影响：已有用户的库 IsInitialized()==true，行为与此前一致。
	authMgr := auth.NewManager(dataDir)
	if err := authMgr.Init(); err != nil {
		// §W7-FATAL：认证库初始化失败同样走 return（此处 defer 还没注册几个，但口径要与全进程一致——
		// 启动期只有一种退出姿势：记日志 + 交出退出码，别再长出第三条 os.Exit/Fatalf 分支）。
		log.Printf("认证库初始化失败, 进程退出: %v", err)
		return 1
	}
	if !authMgr.IsInitialized() {
		log.Printf("全新部署：请打开 http://<host>:8080/setup 创建管理员账号（不再提供默认口令 admin/admin123）")
		// §0927AUDIT-D2（2026-09-28 修复批）：Go 侧 §P1-5 语义是"SETUP_TOKEN 非空才强制"
		// （w2a 反证用例 TestW2aUnsetTokenKeepsOpen 钉死未配置不得拦，不能改 fail-close）。
		// 部署腿已由 §0926E2E-W2A 收编（广州 deploy_guangzhou.sh / Windows
		// register_engine_services.ps1 都保底生成并注入），本批补的是**可见性**：
		// 库未初始化且令牌缺省＝"任何能触达端口的人可抢跑建号"的敞开窗口，
		// 旧实现只打一行温和提示，现升级为醒目告警 + opslog 留痕（巡检可取证）。
		if os.Getenv("SETUP_TOKEN") == "" {
			log.Printf("[main] ⚠⚠ P1 告警：数据库未初始化且 SETUP_TOKEN 未配置——POST /setup 处于无令牌敞开窗口。" +
				"请尽快完成初始化，或在 /etc/quant.env（Windows 密钥文件）配置 SETUP_TOKEN 后重启。§0927AUDIT-D2")
			opslog.Logf("quant", "SETUP 敞开窗口告警：未初始化且 SETUP_TOKEN 缺省（§P1-5 fail-open 语义，部署腿见 §0926E2E-W2A）")
		}
	}

	// 行情客户端：东财行情 API + 同花顺板块出口（板块列表/涨跌幅/主力净流入）
	marketAPI := data.NewMarketAPI()
	// §DATA-RELIABILITY：资金流日线历史落本地快照，东财失败/重启后同日仍可回退。
	marketAPI.SetFlowHistCacheDir(dataDir)
	thsClient := data.NewTHSClient() // 同花顺出口（板块列表/涨跌幅/主力净流入、个股换手率）
	// §QUOTE-CHAIN(20260920)：把同花顺注入行情客户端，使其成为**咨询页行情链首选源**。
	// 换手率只有同花顺（免费）能提供，东财 push2 不可达时旧链会退到新浪从而丢掉该字段。
	marketAPI.SetTHSClient(thsClient)

	// 事件匹配器：加载左侧事件规则（config/events_leftside.yaml），失败时禁用事件匹配
	var matcher *data.EventMatcher
	eventsCfg, err := data.LoadEvents("config/events_leftside.yaml")
	if err == nil {
		matcher = data.NewEventMatcher(eventsCfg)
	}

	// 配置管理器：读取数据目录下的 config.json（策略/风控/情绪/LLM 等）
	cfgMgr := config.NewManager(filepath.Join(dataDir, "config.json"))
	// §启动顺序 1：配置存储挂载。§UI-AUTHORITATIVE 修复：配置存储（账号规则快照）必须在下方 LLM 启动装配【之前】挂好，
	// 否则 StoredLLMConfig 恒为 false，设置页保存的运营配置在重启后无法恢复（被 env 顶掉）。
	// 持久层如实写清楚（§TOKEN-BLIND 复核 2026-09-24 更正：原注释误写成"trading.db KV"）：
	// auth.Manager 的 configs[] 落在 <DataDir>/auth.json，键为 (userID,"quant_config_json_v1")，
	// 值是整棵 Rules 的 JSON 串——不是 trading.db 里的表。同一条口径害过部署探针：token 探针只读
	// config.json 的全局 rules.qmt（三级优先级的最后一级、允许长期为空）就把引擎腿记成缺配。
	// server.New 内部会再次 SetStore（幂等赋值，无副作用）。
	cfgMgr.SetStore(authMgr)
	// 运营数据统一归属管理员：把管理员账号 ID 注入配置管理器，使量化/模拟盘/策略/D1/LLM/
	// 做多空等配置与持仓/告警等数据系统级共享，后端按角色鉴权（子账号只读公开部分）。
	cfgMgr.SetOperatorID(authMgr.AdminID())
	// §HITHINK-KEY-SINGLE（owner 2026-11-20）：同花顺 key 的**唯一配置入口**是
	// 「自动研究 → 设置」子 tab 里那一个（写进 `rules.scheduler.hithink_api_key`，
	// 见 config.SetSchedulerHithinkKey 的双写）。但主进程内的 `data.NewHithinkClient()`
	// 只读环境变量，历史上只有「拉起 hithink-sync 子进程」那条腿注入过 ⇒ 运营在 UI 里配了 key，
	// 行情第一顺位、涨停池/资金流快照、交易日历那几条腿仍然拿不到（日志里表现为
	// 「同花顺(新)未启用 / 环境变量 HITHINK_FINANCE_API_KEY 未设置」）。
	// 这里在**装配之前**把它注入进程环境；已有环境变量（/etc/quant.env）优先——
	// 运维通道不该被配置值覆盖。
	if hk := strings.TrimSpace(cfgMgr.Get().Scheduler.HithinkKey); hk != "" {
		if os.Getenv(data.HithinkAPIKeyEnv) == "" {
			if err := os.Setenv(data.HithinkAPIKeyEnv, hk); err == nil {
				log.Printf("[main] §HITHINK-KEY 已从配置注入 %s（len=%d，来源=自动研究-设置）",
					data.HithinkAPIKeyEnv, len(hk))
			}
		}
	}
	// §DYN-GLOBAL（2026-10-24 owner 裁决一「dynamic 全局，legacy 开关账户级别」）一次性迁移：
	// 出厂默认已抬成下发态，但面板物化过的存量载荷里躺着显式的 enabled=false / budget_mode=legacy，
	// 只改代码默认会让这些账号**静默留在关闭态**。此处按"从未被碰过的旧安全形状"逐字归一，
	// 迁完打 policy_version 标记（重启不重跑，之后账号自己改回 legacy 不再被抬）。
	// 顺序要求：必须早于 §P1-6 热重载与下方所有 sizing 消费者（模拟盘/引擎/控制器）装配，
	// 否则热重载会把未迁的全局文档吃回去、或引擎在迁移前就读到旧值。
	userIDsForSizing := make([]string, 0, 8)
	for _, u := range authMgr.ListUsers() {
		userIDsForSizing = append(userIDsForSizing, u.ID)
	}
	sizingMigration := cfgMgr.MigrateSizingToGlobalDefault(userIDsForSizing)
	// 脏值体检：写错的 budget_mode 会保守按 legacy 处理，但那是笔误不是选择，必须点名。
	cfgMgr.LogSizingBudgetDrift(userIDsForSizing)
	// 汇总行是部署 verify 的对账锚点：迁移内部逐条打日志，这一行给出"这一轮到底扫了几个账号、
	// 全局归一成什么态"，红项一眼能归因到迁移而不是引擎。
	log.Printf("[启动] §DYN-GLOBAL sizing 迁移完成 全局=%s 扫描=%d 迁移=%d 挂起=%d 失败=%d",
		sizingMigration.Global, sizingMigration.Scanned, sizingMigration.Migrated,
		len(sizingMigration.Holds), len(sizingMigration.Failures))
	// §DYN-SIZE v4 迁移（policy_version 1→2，方案 §1.7）：只把**逐字等于旧物化默认**的两个键抬成
	// power_mean / 1.00。这两个键曾被旧 DefaultSizingConfig 物化进账号专用键，只改代码默认值对它们
	// 无效——owner 报的"一笔打满"里就有一条是"配置看着正常，其实是上一代的默认还在压着"。
	//
	// **签字门（六轮 T4-8/B8：dry-run 未签字不写盘）**：默认只算不写，报告逐账号打进日志
	// （mode 与总仓位上限的前后值 + 目标天花板的位移）。落盘只有两条授权路径：
	//   ① 接口 POST /api/config/sizing-v4-apply（body 带 authorize=签字 token）；
	//   ② 部署时显式设 QUANT_SIZING_V4_APPLY=<token> 重启。
	// 刻意不把"忘了摘掉的一个环境变量"当成授权：这条迁移改的是资金参数，误写一次就把 owner
	// 手调过的保守档一起抬走了——那正是本批要防的形态。
	// English: the v4 migration runs read-only at startup; writing requires the owner's signed token,
	// either through the apply endpoint or an env var set to that exact value on purpose.
	v4Report := cfgMgr.MigrateSizingToV4(userIDsForSizing, os.Getenv("QUANT_SIZING_V4_APPLY") == server.SignoffV4Token)
	log.Printf("[启动] §DYN-SIZE-v4 迁移 %s（逐账号前后值见上一行；未签字时 apply=false）", v4Report.String())
	// §P1-6 配置热重载：每分钟轮询 config.json，内容变更自动重载（无需重启）。
	cfgMgr.Watch(context.Background(), 60*time.Second)
	// §0925EVE-D1 跟随改动：本行起 Watch 后台协程可能随时经 Load() 热替换全局 rules/d1
	// 指针，本文件对全局配置的读取已全部收进加锁访问器 cfgMgr.Get()/GetD1Config()
	//（原导出字段 Rules/D1 转私有，字段裸读在 -race 下即报 data race）。

	// §数据源路由装配（§HITHINK_DATA_SOURCE_PLAN + §ADJ P0-A 三轮补强）：
	// primary_source=hithink 时回测取数优先 ths_ 表。路由开关已收为 store 包内私有，
	// 这里是**唯一写入口 ConfigureSource**（禁止各 main 自己 set 包级变量），
	// "hithink" 的大小写匹配语义也只在该函数里实现一次。
	store.ConfigureSource(cfgMgr.Get().Data.PrimarySource, cfgMgr.Get().Data.ThsFactorsReady)
	// §514 盒端 K 线主源路由装配：kline_* 四键同源装配；引擎进程 role=engine
	// （kline_source_scope=research 时引擎不激活盒源，研究进程才激活）。
	store.ConfigureKlineSource(cfgMgr.Get().Data.KlineSource, cfgMgr.Get().Data.KlineFallback,
		cfgMgr.Get().Data.KlineRequireAuditOn(), cfgMgr.Get().Data.KlineSourceScope)
	store.ConfigureKlineRole("engine")

	// §GAP3.1 运行时交易日历：后台拉取法定节假日/临时休市日（失败按周末口径兜底，不阻断启动）。
	data.LoadTradingCalendarAsync()

	// LLM 配置解析统一走 §UI-AUTHORITATIVE 权威链（UI 保存 > env > 全局auth > config.json），
	// 与 cmd/backtest、cmd/news_signal_latency 共用 internal/llmcfg，杜绝各入口口径分叉。
	llmCfg := llmcfg.Resolve(cfgMgr, authMgr)
	// §FIX-20261028-F17：进程级用量账本（跨 Client 热重建与进程重启存活，按北京交易日重置）。
	// 建在这一层而不是 Client 内部：llmRecreate 每次保存配置都会重建 Client，账本必须比它活得久。
	llmUsageLedger := llm.NewUsageLedger(filepath.Join(dataDir, "llm_usage.json"))
	llmCfg.UsageLedger = llmUsageLedger

	// LLM 客户端：未配置 API Key 时降级为纯关键词分析（新闻归因不可用）
	// §启动顺序 2：llmCfg 已按权威链解析完毕，此处仅在有可用 Key 时才创建客户端。
	var llmClient *llm.Client
	if len(llmCfg.APIKeys) > 0 {
		llmClient = llm.New(llmCfg)
	} else {
		log.Println("[LLM] 未配置 API Key，LLM 功能不可用")
	}

	// 启动前 LLM 通道预检：尽早暴露 key 失效/断网问题，避免盘前才被发现
	if llmClient != nil {
		if err := llmClient.Ping(); err != nil {
			log.Printf("[LLM] 启动预检失败(将降级运行): %v", err)
		} else {
			log.Printf("[LLM] 启动预检通过")
		}
	}

	// 股票清洗器：负责股票代码/名称归一化，供新闻归因与板块扫描使用
	cleaner := data.NewStockCleaner(marketAPI)

	// 新闻代理：聚合新闻 + LLM 归因分析，后台常驻运行
	nAgent := newsagent.New(marketAPI, llmClient, cleaner, dataDir)
	nAgent.Start()
	defer nAgent.Stop()

	// 策略引擎：注册四大战法策略（龙头/双响炮/N形/龙回头）
	strategyEngine := strategy_engine.New(marketAPI)
	strategyEngine.SetTHS(thsClient)

	// 板块扫描器 + RPS 强度管理器：板块→个股传播与验证
	scanner := data.NewSectorScanner(marketAPI, matcher)
	scanner.SetSectorSource(thsClient) // 板块成分股：同花顺优先，东财兜底
	strategyEngine.SetScanner(scanner)
	rpsMgr := data.NewRPSManager()
	sAgent := sector_agent.New(scanner, rpsMgr)

	// 报告 / 前端聚合 / 自选股 / 持仓追踪等数据服务
	rpt := report.New(filepath.Join(dataDir, "report.json"))
	agg := display.New()
	wlMgr := data.NewWatchlistManager(dataDir)
	stockTracker := data.NewStockTracker(filepath.Join(dataDir, "tracked_stocks.json"))

	// HTTP 服务：认证/前端/报告/自选股 + SSE 实时推送
	// §启动顺序 3：先把服务端骨架建起来，随后逐步注入依赖（缓存目录/LLM 运行态/采集器/引擎注册表等）。
	srv := server.New(authMgr, agg, cfgMgr, rpt, marketAPI, wlMgr, thsClient)
	srv.SetCacheDir(dataDir) // 看板快照落盘，休市/重启后前端仍有最近一次有效数据
	// §A7（20260918 审计批）：把构建期 git 指纹注入 HTTP 层，随 /api/status 的 build_commit
	// 下发，供前端（尤其 APK 内嵌 assets）比对本地构建版本、过期即横幅告警。
	// English: §A7 — pass the build-time git fingerprint to the server so /api/status reports it.
	srv.SetBuildCommit(buildCommit)
	// 计算"生效模型名"用于展示与运行态注入：LLM 配置未显式指定模型时回退包级默认模型。
	effModel := llmCfg.Model
	if effModel == "" {
		effModel = llm.DefaultModel
	}
	srv.SetRuntimeLLM(llmCfg.APIURL, effModel)
	// 密钥池规模统计：仅在 LLM 客户端存在时才有意义（未配置 Key 时为 0），仅用于启动日志展示。
	poolN := 0
	if llmClient != nil {
		poolN = llmClient.KeyCount()
	}
	log.Printf("[LLM] 运行模型: %s @ %s (生效密钥池 %d 把)", effModel, llmCfg.APIURL, poolN)

	// 模拟盘（纸面交易）：独立于真实持仓的虚拟撮合/净值/信号质量统计。
	// 开启后引擎按实时快照价自动撮合 buy 信号；config.json 的 rules.paper 控制开关与参数。
	// English: paper trading — virtual fills/net-value/signal-quality stats isolated from the real book.
	// When enabled, the engine auto-fills buy signals at the live snapshot price; rules.paper in
	// config.json controls the switch and parameters.
	paperCfg := cfgMgr.Get().Paper
	// §PAPER-CFG-DESYNC（2026-10-26）：模拟盘是运营账号共享账本，模板必须取运营账号的
	// rules.paper，不能取系统级默认 Paper（默认 enabled=false）。否则账号级把模拟盘打开后，
	// /api/paper/config 显示 enabled=true、引擎却按系统默认构造出 enabled=false，菜单被隐藏。
	if rules := cfgMgr.GetRulesFor(authMgr.AdminID()); rules != nil {
		paperCfg = rules.Paper
	}
	// §F-4（20260917 缺陷修复批）装配逻辑收敛到 paper.ConfigFromRules（零值归一口径不变），
	// 与 POST /api/paper/config 热更新共用同一构建器，消灭"只有重启才生效"的独一份内联。
	// §DYN-SIZE-v3：同时把操作员账号的 sizing 口径（legacy/dynamic）注入模拟盘引擎。
	// §F-4（2026-11-01）：再把操作员账号的 risk_gate 交给同一个构建器——单笔金额绝对帽在
	// 纸面与实盘必须是同一个阈值，否则同一笔单一个成交一个被拒（两本账连持仓都对不上）。
	paperSizing, _ := cfgMgr.GetSizingConfigFor(authMgr.AdminID())
	paperGate := config.RiskGateConfig{}
	if q := cfgMgr.GetQMTConfigFor(authMgr.AdminID()); q != nil {
		paperGate = q.RiskGate
	}
	paperEngine := paper.New(paper.ConfigFromRules(paperCfg, paperGate, paperSizing), filepath.Join(dataDir, "paper.json"))
	srv.SetPaper(paperEngine)
	if paperEngine.Enabled() {
		log.Printf("[paper] 模拟盘已启用: 每票%.0f元 上限%d仓 初始%.0f元",
			paperEngine.Cfg().FixedAmount, paperEngine.Cfg().MaxPositions, paperEngine.Cfg().InitialCapital)
	} else {
		log.Printf("[paper] 模拟盘未启用（rules.paper.enabled=false）")
	}

	// B5 研究闭环：研究库与实时库同目录，web 审批端点读写候选、应用权重。
	// 同时把研究库作为实盘财务因子数据源（SetFinaLookup：把最新财务指标注入 StockMarketData，
	// 供实盘因子战法对 ROE/净利同比等财务类因子打分）。
	// 也是实盘账本（AUTO_TRADING_PLAN M1）存储：real_positions/orders/fills 供 QMT 控制器存取。
	// English: the research DB (same dir as live) backs the B5 approval endpoints, serves as the live
	// financial source (SetFinaLookup injects latest financials into StockMarketData so the live factor
	// strategy can score financial factors like ROE/YoyNetProfit), and hosts the real book
	// (AUTO_TRADING_PLAN M1) — real_positions/orders/fills for the QMT controller.
	researchDB, dbErr := store.Open(filepath.Join(dataDir, "trading.db"))
	if researchDB != nil && dbErr == nil {
		// §513 §RUNTIME-CAL-TRADECAL：store.Open 成功后才注入 trade_cal 休市日 supplement
		// （LoadTradingCalendarAsync 在本行之前启动；THS 刷新走 SetClosedDays 并集不冲掉 supplement）。
		injectTradeCalCalendar(researchDB)
		go func(db *store.DB) {
			for range time.Tick(time.Hour) {
				injectTradeCalCalendar(db)
			}
		}(researchDB)
		srv.SetResearch(researchDB, dataDir)
		// §ADJ-DYN-BASIS：启动即从 data_versions(ths_adj_factor) 解析当前完整动态口径；
		// 失败按 fail-closed 清空当前值并打 §ADJ-FAIL（候选/库接口显示口径未解析，不拿静态基线冒充）。
		if rerr := research.RefreshAdjBasis(researchDB); rerr != nil {
			log.Printf("[research] §ADJ-FAIL 动态复权口径解析失败（口径相关接口 fail-closed）: %v", rerr)
			opslog.Logf("quant", "§ADJ-FAIL 动态复权口径解析失败: %v", rerr)
		} else if basis, ok := research.CurrentAdjBasis(); ok {
			log.Printf("[research] 动态复权口径已解析: %s (data_version=%s)", basis.Tag, basis.DataVersion)
		}
		// §2026-10-24 研究进度预热：延迟 5s 算一次并落盘快照，避免部署后第一位打开
		// 自动研究页的用户吃到全表统计冷算；已有新鲜快照时自动跳过。
		srv.WarmResearchProgress(5 * time.Second)
		// §RFIX-4 启动恢复：backtest_jobs 残留 running 僵尸行标 interrupted（上次进程崩溃/
		// 重启遗留）。MarkRunningInterrupted 此前是死代码——research_tasks 的启动接管只覆盖
		// 任务队列表，backtest_jobs 表恢复职责丢失（生产 id=3 自 08-21 挂 running）。
		// 与 researchd 侧双写幂等（同一 trading.db，UPDATE WHERE status='running'）。
		if n, merr := researchDB.MarkRunningInterrupted(); merr != nil {
			log.Printf("[research] backtest_jobs 启动恢复失败(忽略): %v", merr)
		} else if n > 0 {
			log.Printf("[research] backtest_jobs 启动恢复：%d 个遗留 running 回放作业标记为 interrupted", n)
			opslog.Logf("engine", "backtest_jobs 启动恢复 %d 个遗留 running 为 interrupted", n)
		}
		// 实盘财务因子查询：取研究库 fina_indicator 最新报告期（点对时）作为该股财务指标。
		// 带进程内 TTL 缓存，避免 5s 打分循环反复查库；缓存缺失/过期时读库。
		finaCache := newFinaCache(researchDB)
		strategyEngine.SetFinaLookup(finaCache.Lookup)
		// §KLINE-CHAIN-3（2026-09-23 夜间批）日K链第三级兜底：腾讯/东财两条网络复权腿同时不通时，
		// 用夜里同步进研究库的日K顶上来（读库在后、归一与新鲜度守卫在 strategy_engine），
		// 不再让除龙头外的所有战法整轮零分。当日那一根仍由 attachLiveBar 用实时快照拼接。
		// English: third daily-bar leg backed by the research DB, wired next to the financial lookup;
		// normalization onto the live prev close happens inside strategy_engine.
		dayBarsLookup := engine.NewDayBarsLookup(researchDB)
		strategyEngine.SetDayBarsLookup(dayBarsLookup.Lookup)
		log.Printf("[research] 研究库已接入（含实盘财务因子与日K库内兜底腿）: %s", filepath.Join(dataDir, "trading.db"))
	} else if dbErr != nil {
		log.Printf("[research] 研究库接入失败: %v", dbErr)
	}

	// §OPT-3 实盘账本隔离：独立 live.db，与夜间研究库（trading.db）拆分，降低同文件写竞争并便于独立备份。
	// 首次启动从 trading.db 一次性迁移存量实盘数据（real_positions/orders/fills/real_account），幂等。
	realStore := researchDB
	liveDB, liveErr := store.Open(filepath.Join(dataDir, "live.db"))
	if liveDB != nil && liveErr == nil {
		if migrated, merr := store.MigrateRealTablesIfEmpty(liveDB, researchDB); merr != nil {
			log.Printf("[research] live.db 存量迁移失败(忽略, 继续): %v", merr)
		} else if migrated {
			log.Printf("[research] 已从 trading.db 迁移实盘账本到 live.db（存量数据已保留）")
		}
		srv.SetLiveDB(liveDB)
		realStore = liveDB
		log.Printf("[research] 实盘账本已隔离至: %s", filepath.Join(dataDir, "live.db"))
	} else if liveErr != nil {
		log.Printf("[research] live.db 打开失败, 实盘账本回退 trading.db: %v", liveErr)
	}

	// §ANCHOR-FIRST W3 存量锚点回填（实盘账本）：切硬前必须把 W2 之前落盘的存量持仓补上锚点，
	// 否则 `AnchorOrCost` 对它们永远回落成本 ⇒ 同一本账里"存量走成本、新建走锚点"两套分母并存。
	// 回填口径＝含费摊薄成本（切硬零位移），幂等，每次启动跑一遍即可；剩余无锚点的行如实点名。
	// 位置要求：必须在 realStore 定档（live.db 优先、失败回退 trading.db）之后、控制器装配之前。
	// English: W3 legacy anchor backfill for the real book — idempotent, runs on every boot, and must
	// happen after realStore is resolved and before the controller is wired.
	if realStore != nil {
		if filled, remaining, aerr := realStore.BackfillRealPositionAnchors(); aerr != nil {
			log.Printf("[启动] §ANCHOR-FIRST W3 锚点回填失败(忽略, 回落成本判线): %v", aerr)
		} else if filled > 0 || remaining > 0 {
			log.Printf("[启动] §ANCHOR-FIRST W3 锚点回填完成：回填 %d 行（按含费成本，切硬零位移），仍无锚点 %d 行（走回落成本）",
				filled, remaining)
			opslog.Logf("quant", "§ANCHOR-FIRST W3 实盘锚点回填：回填 %d 行，剩余无锚点 %d 行", filled, remaining)
		}
	}

	// 推送器：P1 清仓/止损强提醒走桌面 + Webhook（地址从 config.json notify.webhook_urls 读取，可热改）
	notifier := notify.New()
	// §R3-8 P1-D 补投队列持久化：进程重启后继续补投失败的止损/清仓提醒（此前纯内存即丢）。
	notifier.SetOutboxPersistPath(filepath.Join(dataDir, "notify_outbox.json"))
	notifier.SetWebhooks(cfgMgr.GetNotifyConfig().WebhookURLs)
	// §GAP5.2 静默时段：窗口内仅高级别（交易信号/清仓/止损）放行，低中级别留痕跳过
	if nc := cfgMgr.GetNotifyConfig(); nc.QuietStart != "" && nc.QuietEnd != "" {
		notifier.SetQuietHours(nc.QuietStart, nc.QuietEnd)
		log.Printf("[main] 通知静默时段已启用: %s ~ %s（仅高级别放行）", nc.QuietStart, nc.QuietEnd)
	}
	// 外部推送网关：config.json notify.push 启用时，把关键提醒转发到推送服务，
	// 实现 APK 后台/离线的系统通知触达。provider=jpush 走极光 REST API（AppKey+Secret+Alias），
	// 否则走通用 webhook 网关（URL 指向接收 JSON 的推送地址）。
	if pushCfg := cfgMgr.GetNotifyConfig().Push; pushCfg.Enabled {
		if pushCfg.Provider == "jpush" {
			gw := notify.NewJPushGateway(pushCfg.AppKey, pushCfg.Secret, pushCfg.Alias)
			notifier.SetGateway(gw)
			log.Printf("[main] 外部推送网关已启用: 极光(alias=%s)", gw.Alias)
		} else if pushCfg.URL != "" {
			gw := notify.NewWebhookGateway(pushCfg.URL)
			notifier.SetGateway(gw)
			log.Printf("[main] 外部推送网关已启用: webhook(%s)", pushCfg.URL)
		}
	}
	// §HARDENING ntfy 运维告警通道：与上面的 APK 网关并行、相互独立（服务商/进程/路径不同），
	// 关键提醒双投；Topic 为空=关闭。备份/监控脚本也订阅同一 topic 报丧。
	if nc := cfgMgr.GetNotifyConfig(); nc != nil && nc.NtfyTopic != "" {
		if gw := notify.NewNtfyGateway(nc.NtfyURL, nc.NtfyTopic); gw != nil {
			notifier.SetNtfy(gw)
			log.Printf("[main] ntfy 运维告警通道已启用: %s/<topic>", gw.URL)
		}
	}

	// 5秒实时行情采集器（激活 data.Fetcher：自选+持仓为监控池，供实时触发/快照使用）
	baseStocks := append(wlMgr.All(), rpt.HeldPositionCodes()...)
	// §POOL-REAL（2026-12-15）启动期把**券商真仓**并进监控池：real_positions 是券商回报的唯一落点，
	// 它从不写 report.json，所以上面那条 rpt 腿结构性看不到券商买进来的票 —— 这些票拿不到 5s 行情，
	// 卖出裁决/纪律探针就会在"缺价"路径上静默弃权（生产实测 000995.SZ 一整天零条 sell-judge）。
	// 读失败不阻断启动（池按不含真仓算），但必须打日志：这条腿静默过一次就是一整天的卖出链失效。
	// English: union broker truth into the startup monitor pool; a read failure degrades but never blocks boot.
	if realCodes, err := engine.RealHeldCodesAll(realStore); err != nil {
		log.Printf("[main] §POOL-REAL 启动期券商真仓读取失败（base 按不含真仓算）: %v", err)
	} else if len(realCodes) > 0 {
		baseStocks = append(baseStocks, realCodes...)
		log.Printf("[main] §POOL-REAL 启动期已并入券商真仓 %d 只", len(realCodes))
	}
	dc := data.NewDataCoordinator(marketAPI, thsClient) // 统一行情源：hithink→新浪→同花顺→东财 四级降级链

	// 注入同花顺（新）hithink 最高优先级源（可选）：Key 缺失时 NewHithinkClient 返回错误，
	// 此处静默跳过——降级链自动退化为 新浪→同花顺→东财，不破坏既有功能、不报错。
	// 注入成功后 hithink 成为 GetQuote 第一顺位，东财永远最末兜底。
	if hk, hkErr := data.NewHithinkClient(); hkErr == nil {
		dc.SetHithink(hk)
		log.Printf("[main] 同花顺(新)hithink 数据源已注入为行情第一顺位")
	} else {
		log.Printf("[main] 同花顺(新)hithink 未启用(降级链不受影响): %v", hkErr)
	}
	fetcher := data.NewFetcher(baseStocks, marketAPI, dc)
	// §A7-3（owner 裁决 4「独立白名单与用例先写好、开关打开，再等 QMT 服务器」）：
	// 把券商侧指数点位注入指数降级链的**最前一段**（owner 既有裁决是"行情以券商为准"，
	// 本地 L1 比三条外部腿都新）。通道此刻不通（11-02 实测 /quotes 回 ticks:{}），
	// 注入本身不产生任何价格影响：拿不到就照旧落到东财→新浪→腾讯，外部腿一字不动；
	// QMT 行情服务起来那天不必改代码，读数自己会说话（/api/funds/today 的 index_source 变 QMT-L1）。
	marketAPI.SetIndexBrokerSource(fetcher.HubIndexQuote)
	// §GAP3.2/3.3 快照落盘（同日重启恢复）+ 盘中陈旧度告警
	fetcher.SetDataDir(dataDir)
	fetcher.LoadPersistedSnapshot(dataDir)
	// §A+B 行情刷新间隔可配置（默认 5s）：降低以缩短"行情变化→信号检测"感知延迟。
	if sec := cfgMgr.Get().Runtime.FeedIntervalSec; sec > 0 {
		fetcher.SetRefreshInterval(time.Duration(sec) * time.Second)
	}
	// §WS-G 快照流录制：QUANT_RECORD_STREAM=1 时把每轮 5s 快照追加为 quote_stream.jsonl
	//（staging 录制，供回放 harness 以"与线上同输入"驱动打分循环；失败仅记日志不阻断采集）。
	// English: §WS-G quote-stream recording — QUANT_RECORD_STREAM=1 appends each 5s snapshot as JSONL
	// for the replay harness; failures only log, never block collection.
	if os.Getenv("QUANT_RECORD_STREAM") == "1" {
		sl, err := data.NewStreamLog(filepath.Join(dataDir, "quote_stream.jsonl"))
		if err != nil {
			log.Printf("[main] 快照流录制开启失败（继续采集）: %v", err)
		} else {
			fetcher.SetSnapshotSink(func(snap *data.MarketSnapshot) { _ = sl.Write(snap) })
			defer sl.Close()
			log.Printf("[main] 行情快照流录制已开启: %s", filepath.Join(dataDir, "quote_stream.jsonl"))
		}
	}
	go fetcher.Start()
	defer fetcher.Stop()
	// §ENH-5 批E：QMT Level-1 全推行情 feed（默认关，生产决策机开启）。
	// 命中代码合并覆盖快照 Source=QMT-L1；任何失败静默——5s 新浪链照常兜底，
	// Staleness 自然增长，交易熔断判定（/health ok&&broker_connected）不含行情态。
	// English: §ENH-5 Level-1 quote feed. Since the 2026-11-01 owner ruling it is factory-on
	// (absent config key = on); failures stay silent for *trading* — the 5s external chain keeps
	// running and health trading-gates never look at quote state — but they are no longer invisible:
	// the feed reports state/rounds and the broker_feed_unavailable alert fires in-session.
	// §SUBSCRIPTION-A（2026-11-01）四处修正，都是实测出来的形状：
	//  ① 凭据：旧实现只吃**全局** rules.qmt.token，而 10-30 那批把全局位清空了（全局不留实盘凭证），
	//     加上 QMTClient 在 token 为空时干脆不发 Authorization 头 ⇒ 照旧步骤"开开关"的结果是
	//     每 3s 一次 401、feed 永不连接、新浪照旧兜底、日志 60s 节流——最难发现的静默无效。
	//     现按 owner 裁决取**运营账号在册快照那把钥匙**（不多发一种凭证），全局位只作本地/测试兜底；
	//  ② 缺 gateway_url 或一把钥匙都拿不到时，必须打一条**状态**日志（不是静默 return）；
	//  ③ 策略（主源档/覆盖率阈值/量纲/池上限）在装配点一次性灌给 Fetcher，
	//     绝不在 NewQMTFeed 之后补赋值——漏装配点的表现是"重启后失效"；
	//  ④ **地址与钥匙同源**（同日现网实测）：全局 gateway_url 是本机公网 IP，腾讯云 NAT 下实例
	//     访问自己的公网 IP 直接超时（127.0.0.1 秒回 200），而在册钥匙登记在账号快照的
	//     127.0.0.1 那一行。装配点因此改走 feedEndpoint，取"这把钥匙所属账号"登记的网关地址；
	//     否则出厂开的结果就是永远连不上，而交易链照常（它按账号自己的 gateway_url 走）——
	//     只有行情这条腿静默失效，正是 broker_feed_unavailable 要抓的形态。
	rt := cfgMgr.Get().Runtime
	// §INDEX-BLIND（2026-11-02 owner 裁决「出厂即开」）：大盘指数不再只吃东财一族——
	// 多源兜底腿与"指数独立熔断域"两枚开关在装配期注入，设置页热更走同一个入口（handlers_runtime_config）。
	// 两键都是 feedOn 语义（配置里没有＝开）；显式写 false 才回到今天的形态（只试东财主域+镜像、
	// 且与个股共享 `/api/qt/stock/get` 那一格熔断名额）。成因见 internal/data/market_index.go 文件头。
	marketAPI.SetIndexSourcePolicy(rt.IndexFallbackSourcesOn(), rt.IndexBreakerScopeOn())
	// §ADAPTIVE-THROTTLE（2026-12-12）：上游自适应节流的开关与幅度在装配期注入进程级 registry。
	// 与上面两枚指数键同一个姿势：启动装配 + 设置页热更走同一个 Set* 方法，两处各写一份必然漂。
	// **整条链只调速不停请求**：停请求仍是 emBreakers 的事（它做的是"停 + 切镜像"的二元动作），
	// registry 只调速率/并发/TTL，冷却按 scope（upstream×endpoint）隔离，永不全局。
	// 这条启动日志是"功能如预期上线"的现场答案（与 §SWITCH 同一纪律：缺键＝开要说出来）。
	data.Throttle().SetEnabled(rt.AdaptiveThrottleOn())
	data.Throttle().SetFastFactor(rt.AdaptiveThrottleFastFactorEffective())
	// §ADAPTIVE-THROTTLE §12.5 收口：把四条新闻腿的**真实出厂配额**登记进 registry
	// （CLS 3/5、Sina 30/60、EM 3/5、THS 8/12，取值从 limiter 自身派生）。
	// 不登记时它们的 base_rate 会统一落到 data 包默认 3/5，读数把一条 30/s 的腿报成 3/s；
	// 登记只改读数与 minRate 基准，**不改任何实际速率/并发**（令牌桶的 rate 没有生产写口）。
	data.ConfigureNewsScopes()
	log.Printf("[main] §ADAPTIVE-THROTTLE 上游自适应节流 %s，Fast 档幅度=%.2f（Normal 档 TTL 与今日逐字节相同；"+
		"冷却按 upstream×endpoint 隔离，不碰下单/风控/熔断）",
		yesNo(rt.AdaptiveThrottleOn()), rt.AdaptiveThrottleFastFactorEffective())
	feedURL, feedToken, credFrom := feedEndpoint(cfgMgr)
	if rt.QMTFeedOn() && feedURL != "" {
		intervalSec := rt.QMTFeedIntervalSec
		if intervalSec <= 0 {
			intervalSec = 3
		}
		if feedToken == "" {
			// 一把钥匙都拿不到：显式停用并说明原因。静默启动一个每轮 401 的 feed 是本批要消灭的形态。
			log.Printf("[main] §SUBSCRIPTION-A qmt_feed_enabled=true 但运营账号快照与全局都没有可用钥匙，" +
				"feed 保持停用（行情走现行链兜底；请在设置页确认 QMT 凭证）")
		} else {
			// 策略装配走 data 侧唯一构建器（设置页热更走同一个）：两条路各写一份兜底必然漂开。
			fetcher.SetFeedPolicy(data.FeedPolicyFromRuntime(rt))
			feedClient := trading.NewQMTClient(feedURL, feedToken, 3*time.Second, 0)
			qmtFeed := data.NewQMTFeed(fetcher, feedClient, time.Duration(intervalSec)*time.Second, 30*time.Second, rt.EffectiveFeedVolumeToShares())
			qmtFeed.SetPrimary(rt.QMTFeedPrimaryOn())
			go qmtFeed.Start()
			defer qmtFeed.Stop()
			log.Printf("[main] §ENH-5 QMT Level-1 行情 feed 已启用: %s, 轮询 %ds, 凭据来源=%s, 主源档=%v",
				feedURL, intervalSec, credFrom, rt.QMTFeedPrimaryOn())
		}
	} else if rt.QMTFeedOn() {
		log.Printf("[main] §ENH-5 qmt_feed_enabled=true 但 gateway_url 未配置，feed 保持停用（新浪链兜底）")
	}
	// §FLOW-MONEY 资金路选 A（2026-11-19 owner 裁决）：广州对东财全族在 TLS 层被 RST
	// （push2/push2his/push2delay 的 /api/qt/* 一律 Empty reply from server），盒子实测可达。
	// 资金流因此优先经盒子 /flow/money 中继取数（同一把在册钥匙、同一个 gateway_url），
	// 中继失败自动落回直连腿。地址与钥匙必须与 feed 同源——两处各读一份配置就会漂开。
	var flowProxy *data.FlowProxy
	if feedToken != "" && feedURL != "" {
		if flowProxy = data.NewFlowProxy(feedURL, feedToken); flowProxy != nil {
			log.Printf("[main] §FLOW-MONEY 资金流中继已装配: %s（凭据来源=%s；中继失败落回东财直连）",
				feedURL, credFrom)
		}
	} else {
		log.Printf("[main] §FLOW-MONEY 无可用网关地址/钥匙，资金流走东财直连腿（现网该腿被 RST，预计全天弃权）")
	}
	// §292 A8-7：多节点取数链优先（盒子先取、广州直连兜底）。
	// 装配顺序在 flowProxy 之后：节点链为空时仍用上面那份单台中继，行为与今天一致。
	flowNodes := flowNodesFor(cfgMgr, authMgr, researchDB)
	// §3.5 追加裁决 15：开关关着也要留痕——启动时打一份逐键状态清单，
	// 让"这里有个功能、它没开"在日志里当场可见，而不是靠人记住这批上了哪些键。
	logRuntimeSwitches(cfgMgr)
	srv.SetFetcher(fetcher)   // 报价接口优先读 5s 快照，缺失再降级拉取
	srv.SetCoordinator(dc)    // HTTP 展示层统一走该降级链，保证跨页价格一致
	srv.SetNotifier(notifier) // §C9-清扫：/api/notify-test 升级为逐通道真实探测，需注入全局通知器
	// §高-3（2026-09-23 修复批）指标型告警出口接线。此前 internal/metrics 的评估器只
	// `log.Printf` 一条就返回，9 条指标规则**从不出站**（R7 验收单 D1/维5 却打了 ✅，属
	// 「声称已做」）。路由表与冷却窗在 metrics 包内自持（现 34 条规则全覆盖：必推 21 条 /
	// 日汇总 13 条，2026-10-09 波 7 按脚本实数同步；2026-11-01 §SUBSCRIPTION-A 改判 16 加第 21 条
	// （broker_feed_unavailable，必推 +1）时两侧同批同步；2026-11-02 §INDEX-BLIND owner 裁决 3
	// 加第 22/23 条（market_data_blind 必推 +1、market_data_stale 日汇总 +1——关键读数盲区与
	// "主链在退但点位仍真实"是两种处置，绝不能折成一句）；2026-11-02 §FRIEND-LEG 加第 24 条
	// （friend_leg_unavailable，必推 +1——远端执行腿"还在上报成交但指令送不到"那种形态，
	// 上行告警天生看不见，处置方向随值变（2 查链路 / 3 人去停腿清待发），所以也必须必推）；
	// 2026-11-19 §SELL-UNDELIVERED 加第 25 条（sell_undelivered，必推 +1——卖出意图未送达券商，
	// 止损没执行就是裸敞口开着，且它恰恰与"外脑通道断"同一天发生，不能挂在那条会被静默的
	// order_fail_rate 上）；2026-11-29 §ALERT-26 owner 裁决 2 加第 26 条
	// （stock_flow_stale，必推 +1——个股资金流落后 ≥3 个交易日，FlowToday/Flow5d/flow_resid
	// 已在拿陈旧读数打分，是整条采集链断的形态，必须与卖出未送达同级必推）。
	// 2026-12-02 §292 A8-3 加第 27 条（flow_downgraded，日汇总 +1——资金流腿长期降频到 600s
	// 兜底档：方向是"少一个金额乘子"不是停摆，与 market_data_stale 同族走日汇总不占必推位）。
	// 2026-12-07 §FACTOR-LIFECYCLE 加第 28 条（factor_health_stale，日汇总 +1——因子级零信号/
	// 漂移/拥挤：fac_172~179 那种"库没变、信号没了"的衰减形态，库陈旧度结构上看不见）。
	// 2026-12-07 §HUANGTAI P6 加第 29 条（tp_below_cost_sell，日汇总 +1——止盈腿卖出却亏钱：
	// 皇台酒业 000995 被 Stage-0 止盈腿以 16.53 卖掉 1000 股、真实成本 ≈16.693438、实亏 ≈−0.98%，
	// 报表上只显示"买入行少赚了点"。卖出腿成为一等公民之后，这条规则让同形状自己现形）。
	// 2026-12-08 §SELL-EXIT W8 加第 30 条（sell_blocked_by_frozen_qty，日汇总 +1——可卖量被在途
	// 卖单锁死：止损/做T/尾随清仓全部发不出去，与"没有信号"在账上同形，必须自己现形）。
	// 2026-12-11 §OPS-MATURITY ④ 加第 31 条（settle_auto_halt，必推 +1——对账实质差异已自动停单：
	// 新开仓已被摁住，须当场核差异再解除 halt，与只"有差异"的 settlement_diff（日汇总）分家）。
	// 旧文案写的「6 条 / 4 条」是 §0929HB 之前
	// 的世代），这里只提供出口闭包：p1→LevelHigh 走既有高优通道、其余→LevelMedium。
	// 一律经 Push —— M8 已把 WS/Webhook/推送网关三路内聚在 Push 里，绝不再直调
	// PushGateway，否则就是当日「双发」事故的同族复犯。
	// English: wires the metrics alert egress (previously evaluation-only). p1 maps to
	// LevelHigh; everything goes through Push, never PushGateway (M8 already fans out 3 channels).
	metrics.SetAlertSink(func(d metrics.AlertDelivery) {
		lvl := notify.LevelMedium
		if d.Level == "p1" {
			lvl = notify.LevelHigh
		}
		notifier.Push(notify.Message{Level: lvl, Title: d.Title, Content: d.Body})
	})
	// §W7-E（2026-10-06 修复批 波 7）告警路由器状态跨重启落盘 + 启动回灌。
	// 为什么必须由装配期接这一行：alert_routing.go 的头注释一直写着「进程停机则重启后首个 tick
	// 补发前一日汇总」，而路由器四份状态（聚合日/当日桶/待补发销案/已报未销标记）全在内存里，
	// 于是那句承诺是空的——停机跨过 00:00 就把那一天永久吞掉；更糟的是 announced 丢了之后
	// 重启回来再收到 recover 会被当"没报过"吞掉销案，那条 p1 从此只有开没有销。
	// 路径就在 notify_outbox.json 旁边（同一 dataDir、同一个原子写原语、同一份运维心法），
	// 必须在引擎跑起来之前调用：rehydrate 只灌空 map，晚灌会把两条时间线混成一份不可信读数。
	// English: §W7-E — jourmal the alert router's four state groups under dataDir and rehydrate
	// them before the engines start, so a restart neither swallows yesterday's daily summary nor
	// leaves a fired p1 alert permanently un-resolved.
	metrics.SetAlertRouterStatePath(filepath.Join(dataDir, "alert_router_state.json"))
	// §ADJ-BASIS-2（2026-09-23）复权口径基线失效战法的处置策略注入。
	// §ADJ（HfqBars 前向填充）修好了取数口径，但**改的是数值不是入口**：在此之前审批落盘的
	// 因子战法（如 fac_1「波动突破」），其 weights/buy_threshold 是在已知错误的面板上拟合的
	// ——实测四个分量的 5 日分位差从 3~4pp 塌到 ≈0 甚至反号，即参数已无成立的历史依据。
	// 本键只决定"要不要因此停掉一条正在跑的战法"：缺省 shadow = 只打红标 + p1 告警，照旧实盘。
	// 默认不 fail-close 的理由（owner 决策未定，我们不替 owner 撤钱）见 config.ResearchConfig 注释。
	// 用闭包读快照而非值：config 热重载（cfgMgr.Watch 60s）后下一轮读战法库即生效，无需重启。
	// English: injects the stale-adjustment-basis disposition as a live getter so hot reload reaches
	// the next library read; the default stays "shadow" (mark + alert only) because silently stopping a
	// live strategy would change capital behaviour without the owner's decision.
	research.ConfigureStaleAdjBasisActionFunc(func() string {
		return cfgMgr.Get().Research.StaleAdjBasisOrDefault()
	})
	log.Printf("[main] §ADJ-BASIS-2 基线失效因子战法处置策略=%s（shadow=只标记+告警；disable=剔除不再产生买入信号）",
		research.StaleAdjBasisAction())
	// §RISK-GATES-EXPLICIT（2026-12-11）：启动自证「代码里有几道下单前置闸」。
	// 闸名清单是唯一真源（risk.AllRiskGates()），这一行让"代码几道闸"上屏，与读面/门禁同源，
	// 避免再出现注释写 12 道、代码实际 15 道的漂移。
	// English: startup readout of the live-order gate count, derived from the single source of truth
	// (risk.AllRiskGates) so the on-screen number can never drift from the code again.
	log.Printf("[main] [risk] gates=%d（下单前置闸，来源 risk.AllRiskGates）", len(risk.AllRiskGates()))
	log.Printf("[main] 实时行情采集已启动: 监控 %d 只(自选+持仓), 5s 轮询", len(baseStocks))

	// 板块→个股成分股覆盖数（默认20）：扩大同板块强势股进打分池，避免只覆盖龙头前10漏选
	// English: per-sector constituent coverage (default 20) — widen same-sector leaders into the pool
	sectorTopN := cfgMgr.Get().MainSector.SectorConstituentTopN
	if sectorTopN <= 0 {
		sectorTopN = 20
	}
	// §SCORES-FAST-1000 护栏：TopN 上限 200（防单板块成分全量灌池；方案 §3.1）。
	if sectorTopN > 200 {
		sectorTopN = 200
	}
	// §SCORES-FAST-1000（2026-11-13）：把 sectorTopN 同步接进板块验证代理——
	// 旧缺陷：engine.SetSectorConstituentTopN 只管 propagateSectorToStocks（新闻→个股传播），
	// sectorAgent.Verify（热点池成分来源）用的是它自己的出厂 20，配置调了也不生效。
	// 现在两处同一把尺子：热点池供给 = 8 板块 × topN，scores_fast 由此凑满 1000。
	sAgent.SetConstituentTopN(sectorTopN)
	sAgent.SetConstituentTopN(sectorTopN)

	// 多账号独立引擎注册表：数据源全局共享一份，每个账号登录时懒加载自己的引擎实例。
	// 同一账号任何设备读取同一份后端计算结果（信号/评分/做多做空开关/战法参数均按账号隔离）。
	// English: multi-account engine registry — data sources are shared; each account lazily gets its
	// own engine on login. The same account reads the same backend-computed results on any device
	// (signals/scores/long-short toggles/strategy params are all isolated per account).
	registry := engine.NewRegistry(engine.EngineOptions{
		MarketAPI:          marketAPI,
		NewsAgent:          nAgent,
		StrategyEng:        strategyEngine,
		SectorAgent:        sAgent,
		Scanner:            scanner,
		Matcher:            matcher,
		Rpt:                rpt,
		StockTracker:       stockTracker,
		WlMgr:              wlMgr,
		SSE:                srv.GetSSE(),
		LLMClient:          llmClient,
		THS:                thsClient,
		Fetcher:            fetcher,
		CfgMgr:             cfgMgr,
		Coordinator:        dc,                                     // §MARKET_RISK_GATE P0：风险盘口主源协调器（hithink 优先+东财兜底）
		RiskHithinkPrimary: cfgMgr.Get().Data.RiskHithinkPrimary(), // 应急回退阀：false 时引擎回落东财直连
		DataDir:            dataDir,
		Notifier:           notifier,
		SectorTopN:         sectorTopN,
		Paper:              paperEngine,
		D1MaxRetries:       cfgMgr.Get().LLM.MaxRetryTimes,
		D1MaxTokens:        cfgMgr.Get().LLM.D1MaxTokens,
		RealStore:          realStore,   // 实盘账本（AUTO_TRADING_PLAN M1）：QMT 控制器存取 real_positions（已隔离至 live.db）
		D1Store:            researchDB,  // D1 评分历史（d1_scores）：研究侧数据，留 trading.db
		ShadowExec:         isStaging(), // §WS-G staging 影子执行器：决策落 shadow_orders、永不真下
		FlowProxy:          flowProxy,   // §FLOW-MONEY 资金路选 A：经盒子中继取资金流（失败落回直连）
		FlowNodes:          flowNodes,   // §292 A8-7：多节点链优先（nil 时退回上面的单台中继/直连）
	})
	srv.SetEngineRegistry(registry)
	// §OPS-MATURITY ④（2026-12-11）：把"对账差异→联动停单"的唯一实现挂到调度侧对账腿上。
	// 观察者注册在 trading 包的包级槽位，之后懒加载新建的账号引擎同样命中；
	// 未显式开 settle_diff_auto_halt 时它只做"算一遍 subst 然后返回"，不碰任何状态。
	srv.AttachSettleDiffObserver()
	// §OBSERVABILITY：/api/usage 读取注册表当前 LLM 客户端的当日调用/token 用量（热更新后自动跟随）。
	srv.SetLLMUsageFn(func() map[string]int64 {
		if c := registry.LLMClient(); c != nil {
			return c.UsageStats()
		}
		return map[string]int64{}
	})

	// §R6 P1-1 部署漂移自检：启动阶段汇总高影响配置的"声明态 vs 实际生效态"，与二进制指纹一并
	// 落到 opslog + 启动日志，早期暴露 2026-09-01 三类线上事故（旧二进制缺修复 / LLM key 拼写/
	// 为空 / QMT enabled 但 gateway_url/token 缺失致 executor 固化 Noop）。
	// 仅告警不阻断——配置缺失时既有降级逻辑继续兜底，但运维可从日志一眼看出"开关白开"。
	// English: §R6 P1-1 startup self-check — dumps binary fingerprint + high-impact config summaries
	// (LLM key sanity, QMT effective executor) to opslog once at boot so the three real incidents from
	// 2026-09-01 surface immediately. Warning-only: existing fallbacks still apply.
	if err := verifyDeployment(cfgMgr, authMgr); err != nil {
		// §WS-G staging 守卫：拒绝启动的语义没动，只是改成「记日志 → return 1 → defer 链收尾 → 非零退出码」，
		// 让 supervisor 仍然看到失败退出，同时不再把已注册的 Stop/Close 整段跳过。
		log.Printf("[deploy] 启动被拒绝: %v", err)
		return 1
	}

	// 模拟盘账号策略：仅 admin 账号自动按战法建仓/估值；普通用户模拟盘纯手动 + 静态存储。
	// 同时注入当前启用战法资金池模板（分仓，防单战法垄断）。
	// English: paper account policy — only admin accounts auto-fill/mark from strategies; normal users'
	// paper is manual-only and static. Also injects the enabled-strategy pool template (allocation).
	registry.SetAutoPaperCheck(authMgr.IsAdmin)
	// §P1-4 透传管理员判定，使共享引擎的实盘账本/QMT 控制器默认归属管理员账号。
	registry.SetAdminCheck(authMgr.IsAdmin)
	// §SIGNAL_CONTROLLER P3：池模板按运营账号的模拟盘战法白名单装配（momentum 显式列名才开池）。
	registry.SetPaperPools(server.ActivePaperPoolTypes(dataDir, cfgMgr.GetRulesFor("").Paper.Strategies))
	// §C 规则细分池显示名解析器：fac_1/pat_2 → "因子战法#1" 等（分仓条可读）
	registry.SetPaperLabelResolver(server.LibraryLabelResolver(dataDir))
	// 盘后落库：每个交易日收盘后把模拟盘当日成交 + 每日快照导出研究库，供自动研究消费。
	// English: post-close export — after each trading-day close, the paper day's fills + daily snapshot
	// are exported to the research DB for auto-research.
	registry.SetDayCloseExport(func(userID string, pe *paper.Engine) bool {
		return srv.ExportPaperToResearch(userID, pe)
	})

	// 前端修改 LLM 配置时热重建客户端，避免重启进程。§UI-AUTHORITATIVE 修复：改走
	// Registry.SetLLMClient 统一分发——同时更新注册表模板（覆盖之后懒加载新建的引擎）、
	// 共享新闻归因代理与全部存活引擎；此前只刷当时存活的引擎，空注册表/新建账号会静默
	// 沿用旧客户端（表现为设置页保存后归因仍是旧模型）。
	srv.SetLLMRecreate(func(apiKeys []string, apiURL, model string, timeoutSec int, streaming bool, batchConcurrency int, classifierModel string) {
		// §FIX-7(20260919) 热重建必须带回成本治理与空闲阈值：热更新请求体不含这些字段，
		// 若不回读运营账号已落库配置，重建出的客户端永远 0=不限/默认空闲——这正是此前
		// "预算形同虚设"缺陷在热更新路径上的复现点。
		opCfg := *cfgMgr.GetLLMConfigFor(authMgr.AdminID()) // 取值拷贝（GetLLMConfigFor 别名警告）
		lc := llm.New(llm.Config{
			UsageLedger:       llmUsageLedger, // §FIX-20261028-F17：热重建沿用同一本账
			APIKeys:           apiKeys,
			APIURL:            apiURL,
			Model:             model,
			Timeout:           time.Duration(timeoutSec) * time.Second,
			Streaming:         streaming,
			BatchConcurrency:  batchConcurrency,
			ClassifierModel:   classifierModel,
			StreamIdleTimeout: time.Duration(opCfg.StreamIdleTimeoutSec) * time.Second,
			DailyCallBudget:   opCfg.DailyCallBudget,
			DailyTokenBudget:  opCfg.DailyTokenBudget,
			ConsultDailyCalls: opCfg.ConsultDailyCalls, // §FIX-7 咨询专属预算同样回读，热重建不丢成本治理
		})
		registry.SetLLMClient(lc)
		eff := model
		if eff == "" {
			eff = llm.DefaultModel
		}
		log.Printf("[LLM] 热重建生效: %s @ %s (keys=%d, timeout=%ds, stream=%v)",
			eff, apiURL, len(apiKeys), timeoutSec, streaming)
	})
	// 把进程**实际加载**的这份配置注入为初始快照，作为"上一个可用配置"的回滚起点。
	// 不注入的话，进程刚起来时回滚点为空——而"刚重启、启动预检失败、想退回上一次能用的那份"
	// 恰恰是最需要回滚的时刻。注意它是"当前加载的"，不等于"已验证可用"（verified=false）。
	srv.SeedLLMSnapshot(llmCfg.APIKeys, llmCfg.APIURL, effModel,
		int(llmCfg.Timeout/time.Second), llmCfg.Streaming, llmCfg.BatchConcurrency, llmCfg.ClassifierModel)

	// 实时触发引擎（daban式放量急拉检测，SSE 推送）
	trigCtx, trigCancel := context.WithCancel(context.Background())
	defer trigCancel()
	triggerEngine := trigger.New(fetcher, srv.GetSSE(), trigger.DefaultConfig())
	go triggerEngine.Run(trigCtx)

	// 启动 HTTP 服务：地址可用 QUANT_ADDR 覆盖。
	// 端口占用自动顺延：绑定失败时依次尝试下一个端口（最多 20 个），
	// 避免"bind: address already in use"直接把整个进程打崩（stale 进程占端口时的常见故障）。
	// English: start the HTTP server (address overridable via QUANT_ADDR). When the port is already
	// taken, roll over to the next port (up to 20) so a stale process holding the port cannot crash
	// the whole app with "bind: address already in use".
	addr := ":8080"
	if v := os.Getenv("QUANT_ADDR"); v != "" {
		addr = v
	}
	ln := pickListener(addr, 20)
	if ln == nil {
		// §W4-b 的 fail-fast 语义不变（端口被占就拒绝启动，绝不顺延出第二个实例写同一数据目录），
		// 变的是退出姿势：这里已注册 fetcher.Stop / qmtFeed.Stop / nAgent.Stop / 状态文件句柄 Close，
		// Fatalf 会把它们全部跳过（采集线程带着已关闭的库继续跑、状态文件不落盘）。
		log.Printf("HTTP 监听失败 %s: 端口被占用（§W4-b fail-fast：拒绝顺延端口避免双实例写同一数据目录；请排查残留进程）", addr)
		return 1
	}
	bound := ln.Addr().String()
	log.Printf("[main] HTTP 服务已绑定 %s (来源 %s)", bound, addr)

	// HTTP 服务加固：设置读写超时/头部超时/空闲超时，防慢速攻击与连接悬挂；
	// 不设 WriteTimeout 上限过大（SSE 长连接需长期保持），仅约束头部与空闲期。
	// English: hardened HTTP server with header/read/idle timeouts (slow-loris protection);
	// WriteTimeout is left generous because SSE keeps long-lived connections open.
	hs := &http.Server{
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		if err := hs.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("[main] HTTP 服务异常退出: %v", err)
		}
	}()

	// 优雅停机：收到 SIGTERM/SIGINT（systemd stop / Ctrl-C）时先关闭 HTTP、
	// 停掉所有后台循环，再做最终落盘，避免写一半的 JSON 损坏。
	// English: graceful shutdown on SIGTERM/SIGINT — close HTTP first, stop background
	// loops, then let deferred writers flush, avoiding half-written JSON files.
	stop := make(chan os.Signal, 2)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)

	// §ADJ-RERUN-NOTIFY：SIGUSR1 独立通道，只触发站内信热加载，不进优雅停机。
	// 运维里程碑写 messages.json 后发本信号，替代 stop/start quant.service，
	// 消除启动预检造成的 /livez 空窗；不新增 HTTP 路由，鉴权面零扩张。
	reloadCh := make(chan os.Signal, 1)
	signal.Notify(reloadCh, syscall.SIGUSR1)
	go func() {
		for range reloadCh {
			for _, e := range registry.All() {
				if err := e.ReloadMessages(); err != nil {
					log.Printf("[messages] SIGUSR1 热加载失败: %v", err)
				}
			}
			log.Printf("[messages] SIGUSR1 热加载完成")
		}
	}()

	// §0927AUDIT-D4（2026-09-28 修复批）：根 ctx 升级为可取消，退出裁定权收归它——
	// 旧实现停机 goroutine 末尾 os.Exit(0)（§W3-c 只把 fetcher/nAgent 的 Stop 提到
	// Exit 前，其余 defer（打分循环取消、行情馈线停、状态文件句柄关闭等）仍被跳过）。
	// 现在停机 goroutine 只做「关 HTTP + 取消根 ctx」，主循环 select ctx.Done() 退出、
	// main 自然 return、defer 链按 LIFO 统一收尾——信号路径与正常退出走同一段收尾代码，
	// Stop 调用点也从「goroutine+defer 两处」收敛回 defer 一处（消除双 Stop 隐患）。
	ctx, cancelRoot := context.WithCancel(context.Background())
	defer cancelRoot()

	go func() {
		<-stop
		log.Println("[main] 收到退出信号，正在优雅停机…")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = hs.Shutdown(shutdownCtx)
		trigCancel()
		cancelRoot() // 主循环/自适应等待随根 ctx 退出；落盘收尾由 main 的 defer 链统一执行
		log.Println("[main] 退出信号已广播（根 ctx 取消），主循环与 defer 链收尾中…")
	}()

	log.Println("quant-trading-v2 已启动")

	// §0926E2E-MX3（2026-09-27 四波·矩阵补位#3）LLM 真实池周度例行探测：
	// 北京每周日 10:00 后对当前生效配置跑一次只读 force 探测，成败都落 opslog（llm_probe
	// 分类），池失效另推中级别告警——把此前"只在排障时手工跑 probe_llm.sh"的观察项
	// 收编成引擎自身例行。协程随 ctx 退出；探测路径与 /api/config/llm/probe 完全同源，
	// 绝不改运行时/落库（声明与实现见 internal/server/llm_weekly_probe.go 文件头三铁律）。
	srv.StartWeeklyLLMProbe(ctx)

	// §0929LIB-WATCH（09-29 全量审计批 P1-3）战法库版本戳轮询：夜间研究是**独立进程**
	// （cmd/research），它把失效战法在 applied_factors.json/applied_patterns.json 里置
	// Enabled=false 后，本进程的引擎过去完全不知道——runner 只在建引擎时读盘，注册表内没有
	// 失效入口，重建入口 reloadLibraries 只由前端 HTTP 触发。结果是一条"该停"的战法可以
	// 在整个交易日内继续出信号、继续下单，直到重启或有人手工点一次重载。
	// 现在每分钟比一次两库内容指纹，变了才对**全部引擎**热注入（成功才推进锚，失败保持旧锚
	// 下轮重试并推高别告警）；库没变时不动引擎、不动模拟盘分仓模板，避免高频抖动。
	// 声明与实现的对照口径见 internal/server/library_watch.go 文件头（三条安全边界）。
	srv.StartLibraryWatcher(ctx)
	// §APPROVED-SWITCH-AUTOBAKE（§446）：审批通过待同步队列周期消费（server 单写者；双开关默认关）。
	srv.StartSwitchSyncConsumer(ctx)

	// 近实时 8a/8b 打分循环：5s 节奏，驱动所有已创建的账号引擎（共享引擎去重）。
	// 各账号引擎内部按各自配置打分，持仓+自选持续打分 + 状态翻转信号。
	// English: near-realtime 8a/8b scoring loop at a 5s cadence, driving every created account
	// engine (shared engines deduplicated). Each engine scores by its own config over its pool.
	// scoreLoopCtx 供打分循环退出用；cancel 经 defer 保证进程退出路径可终止该循环。
	scoreLoopCtx, scoreLoopCancel := context.WithCancel(ctx)
	defer scoreLoopCancel()
	// 哨兵 goroutine：等待 scoreLoopCtx 取消信号（消费 Done 后即退出）。
	// 当前除维持 ctx 被取消后有一处退出点外无其他逻辑；cancel 触发时与其配对唤醒。
	go func() {
		<-scoreLoopCtx.Done()
	}()
	go func() {
		// §A+B 近实时节拍可配置（默认 5s）：降低以加快信号翻转检出与下单；非交易时段仍休眠。
		// English: A+B — configurable near-realtime cadence (default 5s); off-hours still hibernated.
		scoringTick := 5 * time.Second
		if sec := cfgMgr.Get().Runtime.ScoringIntervalSec; sec > 0 {
			scoringTick = time.Duration(sec) * time.Second
		}
		// sleepChunk 分块休眠窗口：将长等待切分为 ≤15 分钟的片段，便于响应信号/退出。
		const sleepChunk = 15 * time.Minute
		activeTick := scoringTick
		timer := time.NewTimer(activeTick)
		defer timer.Stop()
		for {
			select {
			case <-scoreLoopCtx.Done():
				for _, e := range registry.All() {
					e.StopBuyDispatcher()
				}
				return
			case <-timer.C:
			}
			if !data.IsActiveSession(time.Now()) {
				for _, e := range registry.All() {
					// §修复 P2#23：休市/跨日也做交易日滚动清空，00:00 后即移除昨日固化信号，
					// 无需等到次日第一个盘中 cycle（近实时循环在盘前休眠，主循环由这里补位）。
					// English: P2#23 — run the trading-day rollover during off-hours too, so yesterday's
					// pinned signals are cleared right after midnight (the scoring loop sleeps pre-open;
					// this loop covers that window).
					e.RolloverDayStores()
					e.TrimAfterHoursIfDue(time.Now())
					// §DAILY_REVIEW 盘后持仓 LLM 综合复盘：收盘后每日一次写入消息中心（引擎内 reviewGuardDay 去重）。
					e.ReviewPositionsIfDue(time.Now())
					// §QUOTE_POOL_SPLIT: 盘后也保持持仓池 base 最新（自选∪实盘∪纸面持仓钉仓），
					// 次日开盘首个 cycle 直接用最新 base 拉行情，无需等到盘中才钉入。
					// English: keep the held-pool base fresh after hours too, so the next open fetches
					// against the latest base right away.
					e.SyncMonitorBase()
				}
				// §N6 盘后导出兜底：近实时打分循环在收盘（15:00）后整段休眠，挂在它上面的
				// checkDayClose 永远等不到 15:00 后的 tick——现网 paper_daily 因此从 2026-10-14
				// 起整段缺失。这里按墙上时钟补一次（每账号每天成功一次，失败保留待下轮重试）。
				// English: §N6 — the scoring loop hibernates right at the close, so the day-close export
				// hooked onto it never ran after 15:00; run it from this wall-clock maintenance branch instead.
				registry.ExportPaperDailyIfDue(time.Now())
				// §D-4（GAP_VERIFY_20260917_PM）行情库覆盖断言（每日盘后一次）：
				// 免费源断供时回测/情绪链会静默吃旧数据——滞后 >1 交易日即 ntfy/webhook 告警 + opslog 留痕。
				checkDataCoverageOnce(researchDB, notifier)
				d := data.DurationToNextActiveSession(time.Now())
				if d > sleepChunk {
					d = sleepChunk
				}
				if d < time.Second {
					d = time.Second
				}
				log.Printf("[main] 打分循环休眠 %s（至下个交易窗口）", d.Round(time.Second))
				timer.Reset(d)
				continue
			}
			for _, e := range registry.All() {
				e.RunScoringLoopOnce(scoreLoopCtx)
			}
			timer.Reset(activeTick)
		}
	}()

	// §GOLD-SIGNAL 黄金信号独立 goroutine（15s 节奏，不改引擎主循环）。
	// 只产出 Event，经 registry 桥接层推送提醒并投递模拟盘；实盘零参与。
	// 交易窗口：沪金日盘 09:00–15:00 / 夜盘 21:00–次日 02:30，或伦敦金 08:00–次日 04:00（北京时间）。
	// 用独立 ctx（随 scoreLoopCtx 取消），停机时自动退出。
	rules0 := cfgMgr.Get()
	// §GOLD-LINKAGE 启动自检：非法配置只记日志并降级（非法扩展码由 SetExtraGoldETF 过滤）。
	if err := config.ValidateGoldConfig(rules0); err != nil {
		log.Printf("[gold] 配置校验失败，非法项将被忽略: %v", err)
	}
	assetclass.RegisterExtraGoldETF(rules0.GoldETF.ExtraCodes)
	goldRunner := goldsignal.NewRunner(&goldsignal.SinaFuturesProvider{}, llmClient, marketAPI, dataDir)
	goldRunner.SetQuoteFn(registry.GoldQuoteFn())
	if rules0.GoldSignal.TakeProfitPct > 0 {
		goldRunner.SetTakeProfitPct(rules0.GoldSignal.TakeProfitPct)
	}
	goldCtx, goldCancel := context.WithCancel(scoreLoopCtx)
	defer goldCancel()
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-goldCtx.Done():
				return
			case <-ticker.C:
				// §GOLD-LINKAGE 每 tick 现读配置（仿 TrimAfterHoursIfDue），保存即生效。
				applyGoldRuntimeConfig(cfgMgr.Get(), goldRunner)
				// 非交易窗口跳过，避免夜间无意义外呼；窗口判断统一走 cntime 北京时间。
				if !inGoldTradingWindow(cntime.Now()) {
					continue
				}
				events := goldRunner.RunOnce(goldCtx)
				if len(events) == 0 {
					continue
				}
				registry.PublishGoldAlerts(events)
				registry.DispatchGoldPaper(events, registry.GoldQuotes())
			}
		}
	}()

	// 主循环：按市场时段驱动所有账号引擎。
	// 盘前（8:30-9:15）"跑完即排下一轮"：等待异步引擎完成后立即触发下一轮，最大化新闻归因轮次，
	// 让昨夜晚间新闻在开盘前尽可能完成 LLM 归因（配合未归因队列失败重试）；
	// 其他时段按 5 分钟节奏推进，asyncBusy 忙锁防并发重入。
mainLoop:
	for {
		// §0927AUDIT-D4（2026-09-28 修复批）：每轮开头先核根 ctx——收到退出信号（cancelRoot）
		// 即跳出主循环，main 自然 return 走 defer 链收尾；退出不再依赖停机 goroutine 里的 os.Exit。
		select {
		case <-ctx.Done():
			break mainLoop
		default:
		}
		now := time.Now()
		// §EARLY-NEWS-ATTRIB：早归因窗口先于 CurrentSession 分派——这段 CurrentSession
		// 返回 SessionClosed，但昨夜积压的新闻必须在这里跑完并落盘，才能赶上 08:45 首烘。
		if isEarlyAttributionWindow(now) {
			since := previousDay1500(now) // 与盘前同源：昨日 15:00（周一 72h）
			log.Printf("[main] 早归因窗口 追回起始=%s", since.Format("01-02 15:04"))
			engines := registry.All()
			if len(engines) == 0 {
				// 尚无账号引擎（懒加载未触发）：5 分钟心跳等账号登录。
				if !sleepOrStop(ctx, 5*time.Minute) {
					break mainLoop
				}
				continue
			}
			// 复用盘前的密集轮次：跑完即排下一轮，2 小时内尽可能多轮 LLM 归因 + D1 打分。
			// 保险闸：早窗口 ctx 带标记，Run 末尾不投实盘单（internal/engine/early_attr.go）。
			earlyCtx := engine.WithEarlyAttr(ctx)
			for _, e := range engines {
				if e.TryAsyncRun(earlyCtx, since) {
					log.Printf("[main] 早归因异步引擎已触发 (账号 %s)", e.UserID())
				} else {
					log.Printf("[main] 早归因异步引擎仍在运行 (账号 %s)", e.UserID())
				}
			}
			// 等所有账号异步跑完再立即排下一轮（与盘前同一忙等节奏，500ms 轮询）。
			for {
				allIdle := true
				for _, e := range engines {
					if !e.AsyncIdle() {
						allIdle = false
						break
					}
				}
				if allIdle {
					break
				}
				select {
				case <-ctx.Done():
					break mainLoop
				case <-time.After(500 * time.Millisecond):
				}
			}
			continue // 立即下一轮，不 sleep
		}
		session := data.CurrentSession(now)
		since, ok := sinceForSession(session, now)
		if ok {
			log.Printf("[main] Session=%s 追回起始=%s", session, since.Format("01-02 15:04"))
			engines := registry.All()
			if len(engines) == 0 {
				// 尚无账号登录/懒加载引擎，跳过本轮（等服务有账号时再驱动）
				// §0927AUDIT-D4：5 分钟心跳改根 ctx 感知——停机时不必等下一轮，直接退出。
				if !sleepOrStop(ctx, 5*time.Minute) {
					break mainLoop
				}
				continue
			}
			if session == data.SessionPreMarket {
				// 盘前：新闻流水线含 LLM，异步触发避免阻塞近实时打分；等待完成后立即排下一轮，
				// 用 AsyncIdle 轮询替代固定 5min 间隔，保证 9:15 前尽可能多轮归因。
				for _, e := range engines {
					if e.TryAsyncRun(ctx, since) {
						log.Printf("[main] 盘前异步引擎已触发 (账号 %s)", e.UserID())
					} else {
						log.Printf("[main] 盘前异步引擎仍在运行 (账号 %s)", e.UserID())
					}
				}
				// 等待所有账号引擎异步完成（asyncBusy 清零）再立即排下一轮
				for {
					allIdle := true
					for _, e := range engines {
						if !e.AsyncIdle() {
							allIdle = false
							break
						}
					}
					if allIdle {
						break
					}
					// §0927AUDIT-D4：盘前轮询同样 ctx 感知——停机时不等引擎空闲
					// （在途 LLM 归因轮可达分钟级），直接交棒主循环出口。
					select {
					case <-ctx.Done():
						break mainLoop
					case <-time.After(500 * time.Millisecond):
					}
				}
				continue // 立即下一轮，不 sleep 5min
			} else {
				// 午前/盘中：异步触发，避免 LLM 重试阻塞主循环/近实时打分；
				// asyncBusy 忙锁防止并发重入（上一轮未完成时本轮跳过）。
				// 触发后用"新新闻到达或超时兜底"的自适应等待替代原固定 5min 心跳：
				// 一旦探测到新新闻（或距上次触发满 maxIdleWait 兜底）且引擎空闲，立即排下一轮，
				// 把"新闻出现→开始扫描"的延迟从分钟级压到探测周期内（默认 30s）。
				// English: trade sessions run asynchronously so LLM retries never block the main loop or
				// near-realtime scoring; the asyncBusy guard skips overlap. After triggering, an adaptive wait
				// replaces the old fixed 5-min heartbeat: as soon as new news is probed (or the maxIdleWait
				// backstop elapses) with engines idle, the next round starts at once, cutting news→scan
				// latency down to the probe period (default 30s).
				for _, e := range engines {
					if e.TryAsyncRun(ctx, since) {
						log.Printf("[main] 盘中异步引擎已触发 (账号 %s)", e.UserID())
					} else {
						log.Printf("[main] 异步引擎仍在运行, 跳过本轮 (账号 %s)", e.UserID())
					}
				}
				adaptiveIntradayWait(ctx, engines)
				continue // 由自适应等待决定何时排下一轮（不再固定 sleep 5min）
			}
		} else {
			log.Printf("[main] Session=%s 非处理时段, 跳过本轮", session)
		}
		// §0927AUDIT-D4：轮间 5 分钟心跳可被退出信号提前叫醒（旧 os.Exit 秒杀，
		// 改正规收尾后若不叫醒，SIGTERM 最坏要多睡 5 分钟才走 defer）。
		if !sleepOrStop(ctx, 5*time.Minute) {
			break mainLoop
		}
	}
	// §0927AUDIT-D4：走到这里＝主循环已退出（唯一正常路径是根 ctx 被停机 goroutine 取消）。
	// main 返回后 defer 链按 LIFO 执行（打分循环取消 → 采集器/行情馈线/新闻代理 Stop、
	// 状态文件句柄关闭），这正是旧实现 os.Exit(0) 一直跳过的那段收尾。
	log.Println("[main] 主循环已退出，进入 defer 链收尾（优雅停机）")
	// §W7-FATAL：正常路径返回 0（main 不再 os.Exit），启动期 fail-fast 的三处返回非 0——
	// 两条路走的是**同一段** defer 收尾，退出码只影响 main 外壳要不要 os.Exit。
	return 0
}

// sleepOrStop §0927AUDIT-D4（2026-09-28 修复批）：可被根 ctx 提前叫醒的睡眠。
// 返回 false＝ctx 已取消（调用方应立即退出主循环，交给 defer 链收尾）；
// 返回 true＝睡满 d 自然醒来。旧实现各处裸 time.Sleep 在 os.Exit 时代无所谓
// （进程反正被秒杀），改正规退出后若不叫醒，SIGTERM 最坏要拖满一个心跳周期才走。
// English: ctx-aware sleep for the main loop heartbeat; false means "quit now".
func sleepOrStop(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// adaptiveIntradayWait 盘中自适应等待：以短周期探测各引擎是否空闲 + 是否有新新闻到达，
// 满足"全部空闲 且（有新新闻 或 距上次触发已超最大空闲间隔）"即返回让主循环立即排下一轮。
// 相比原固定 5min 心跳，"新闻到达→触发扫描"的延迟压缩到探测周期内（默认 30s）；
// 无新闻时靠 maxIdleWait 兜底周期刷新（行情/自选持仓打分仍需周期性更新），避免盘中长时间静默。
// （adaptiveIntradayWait waits adaptively during trade sessions: on a short cadence it checks whether all
// engines are idle and whether new news has arrived, and returns once all idle AND either new news arrived
// or the max idle interval elapsed, so the main loop starts the next round at once. vs the old fixed 5-min
// heartbeat, news→scan latency drops to ~the probe period (default 30s); quiet periods are covered by the
// maxIdleWait backstop so quote/watchlist-only refreshes still happen periodically.）
func adaptiveIntradayWait(ctx context.Context, engines []*engine.Engine) {
	// 自适应盘中等待参数：探测周期与兜底间隔。
	const (
		probeInterval = 30 * time.Second // 新新闻探测周期：决定"新闻到达→触发"的最大感知延迟
		maxIdleWait   = 3 * time.Minute  // 无新新闻时的兜底触发间隔
	)
	lastTrigger := time.Now()
	for {
		// §ADAPTIVE-THROTTLE §3.6.3：探测节拍改为每轮向节流表取一次——四条新闻腿里
		// 任一上游在降速/地板档就整体放慢（别去打正在拒绝我们的上游），全部健康时可进
		// Fast 档更快发现新闻。开关关闭或 scope 未登记时恒等于 probeInterval，即今天的行为。
		// 用 NewTimer 而非 NewTicker：间隔每轮都可能变（Ticker 的周期固定）。
		wait := data.NewsProbeInterval(probeInterval, 2*probeInterval, 4*probeInterval)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		// 上一轮异步尚未结束时不排下一轮（asyncBusy 忙锁防并发重入）
		if !allEnginesIdle(engines) {
			continue
		}
		// 有新新闻到达 → 立即触发下一轮扫描
		if anyNewNews(engines) {
			log.Printf("[main] 盘中探测到新新闻, 立即排下一轮")
			return
		}
		// 兜底：距上次触发已超最大空闲间隔，即使无新新闻也刷新一轮
		// （行情/自选持仓打分需要周期性更新，防止盘中长时间静默）
		if time.Since(lastTrigger) >= maxIdleWait {
			log.Printf("[main] 盘中无新新闻已达 %v, 超时兜底排下一轮", maxIdleWait)
			return
		}
	}
}

// allEnginesIdle 报告全部引擎异步是否空闲（上轮异步 run 均已完成）。
func allEnginesIdle(engines []*engine.Engine) bool {
	for _, e := range engines {
		if !e.AsyncIdle() {
			return false
		}
	}
	return true
}

// anyNewNews 探测任一引擎的新闻源是否有新新闻到达（命中即触发下一轮扫描）。
func anyNewNews(engines []*engine.Engine) bool {
	for _, e := range engines {
		if e.HasNewNews() {
			return true
		}
	}
	return false
}

// §EARLY-NEWS-ATTRIB（owner 2026-12-03）：早归因窗口起点 06:30、终点 08:30。
// 目的：把昨夜 15:00 后发布的新闻在 08:45 首次自动烘入前完成归因 + D1 打分 +
// news_gate_today.json 落盘，让利好/D1/N 形机会池赶上当日首次烘焙。
// 这是主循环专属分支，不改 data.CurrentSession/IsActiveSession（那些驱动打分、
// 下单与载体 session_windows，改一个数字就牵动一大片）。
const (
	earlyAttrStartMin = 6*60 + 30 // 06:30
	earlyAttrEndMin   = 8*60 + 30 // 08:30（接 SessionPreMarket 起点）
)

// isEarlyAttributionWindow 判当前是否落在早归因窗口（交易日 06:30–08:30，北京时间）。
// 用分钟制（Hour()*60+Minute()）而非 CurrentSession 的 HHMM 制，两段各自自洽；
// 时区统一走 cntime.In，与本进程强制的 Asia/Shanghai 同源。
func isEarlyAttributionWindow(now time.Time) bool {
	now = cntime.In(now)
	if !data.IsTradingDay(now) {
		return false
	}
	m := now.Hour()*60 + now.Minute()
	return m >= earlyAttrStartMin && m < earlyAttrEndMin
}

// previousDay1500 盘前/早窗口共用的追回起点：昨日 15:00，周一追到周五 15:00（-72h）。
// 抽成单点：盘前改起点时早窗口自动跟随，不会出现两处口径分叉。
func previousDay1500(now time.Time) time.Time {
	since := time.Date(now.Year(), now.Month(), now.Day(), 15, 0, 0, 0, now.Location())
	if now.Weekday() == time.Monday {
		return since.Add(-72 * time.Hour)
	}
	return since.Add(-24 * time.Hour)
}

// sinceForSession 根据市场时段计算新闻追回起始时间：
// - 盘前：追回昨日收盘后的新闻（周一追回周五收盘后）
// - 午前：追回上午收盘后的新闻
// - 盘中：追回最近 30 分钟新闻
// ok=false 表示当前时段不处理（收盘后/夜间）。
func sinceForSession(session data.MarketSession, now time.Time) (time.Time, bool) {
	switch session {
	case data.SessionPreMarket:
		return previousDay1500(now), true // §EARLY-NEWS-ATTRIB：与早窗口同源
	case data.SessionPreAfternoon:
		return time.Date(now.Year(), now.Month(), now.Day(), 11, 30, 0, 0, now.Location()), true
	case data.SessionMorningTrade, data.SessionAfternoonTrade:
		return now.Add(-30 * time.Minute), true
	default:
		return time.Time{}, false
	}
}

// getDataDir 返回数据存储目录：
//   - QUANT_ENV=staging（staging 影子环境）→ 强制 ~/.quant-staging（忽略 QUANT_DATA_DIR，
//     与生产数据/账本/配置完全隔离，防 staging 误读实盘数据或误连实盘网关）。
//   - 否则优先 QUANT_DATA_DIR，默认 ~/.quant-trading-v2。
//
// English: data-dir resolution — the staging env forces ~/.quant-staging (fully isolated from
// production data/books/config); otherwise QUANT_DATA_DIR wins with ~/.quant-trading-v2 as default.
func getDataDir() string {
	if os.Getenv("QUANT_ENV") == "staging" {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, ".quant-staging")
	}
	if v := os.Getenv("QUANT_DATA_DIR"); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".quant-trading-v2")
}

// isStaging 是否处于 staging 影子环境（QUANT_ENV=staging）。
// English: reports whether the process runs in the staging shadow environment.
func isStaging() bool {
	return os.Getenv("QUANT_ENV") == "staging"
}

// verifyDeployment §R6 P1-1 部署漂移自检（启动时调用一次，仅告警不阻断）。
// 目标：把 2026-09-01 三类线上事故（①旧二进制缺执行器重建修复、②LLM key 拼写漂移致全链 401、
// ③qmt.enabled=true 但 gateway_url/token 缺失 executor 固化 Noop）在启动阶段一眼暴露，而非盘中才发现。
//
// 检查项：
//  1. 二进制 git 指纹（buildCommit，构建期 -ldflags 注入；unknown=未注入需在部署侧排查）。
//  2. LLM 密钥池健全性：唯一 key 数、可疑长度（<8 截断/拼写漂移常见特征）、含空白字符。
//  3. QMT 实盘配置一致性：enabled=true 时 gateway_url/token 是否齐备（缺任一 → executor 必为 Noop，
//     即"开关白开"的根因信号）；mode/price_type 枚举合理性。
//
// English: §R6 P1-1 deployment-drift self-check at boot (warning-only). Surfaces three real 2026-09-01
// incidents at startup: stale binary missing the executor-rebuild fix; LLM key typo → full-chain 401;
// qmt.enabled=true with missing gateway_url/token pinning the executor to Noop.
func verifyDeployment(cfgMgr *config.Manager, authMgr *auth.Manager) error {
	// —— 0. staging 影子环境 fail-fast ——
	// §WS-G：QUANT_ENV=staging 下 qmt.enabled=true 一律拒绝启动（staging 严禁连接实盘网关；
	// enabled=true 说明部署侧残留生产配置，一旦放行即资损级误连）。staging 的决策流由
	// ShadowExecutor 接管（registry ShadowExec=isStaging()），qmt.enabled 在影子环境无意义。
	// English: §WS-G staging fail-fast — QUANT_ENV=staging with qmt.enabled=true refuses to start:
	// staging must never touch the real gateway (an enabled flag means a production config leaked in).
	if isStaging() {
		if cfgMgr.Get().QMT.Enabled {
			return fmt.Errorf("staging 环境检测到 qmt.enabled=true：staging 严禁连接实盘网关，拒绝启动。" +
				"请将 qmt.enabled 置 false（staging 决策流由 ShadowExecutor 接管，不真下）")
		}
		log.Printf("[deploy] staging 影子环境启动: 数据目录=%s（QMT 一律走 ShadowExecutor，不真下）", getDataDir())
	}
	// —— 0.5 配置 schema 校验（§WS-K 维4：非法段启动即告警，不阻断，符合 only-warning 语义）——
	if verr := config.Validate(cfgMgr.Get()); verr != nil {
		log.Printf("[deploy] ⚠ 配置 schema 校验告警（不阻断启动）: %v", verr)
		opslog.Logf("quant", "部署自检: 配置 schema 校验告警: %v", verr)
	}
	// —— 1. 二进制指纹 ——
	if buildCommit == "" || buildCommit == "unknown" {
		log.Printf("[deploy] ⚠ 二进制未注入 git 指纹（buildCommit=unknown）：部署脚本已带 -ldflags -X main.buildCommit，请勿手动裸 go build 覆盖线上产物")
		opslog.Logf("quant", "部署自检: 二进制未注入 git 指纹(建议构建期 -ldflags 注入 buildCommit)")
	} else {
		log.Printf("[deploy] 二进制 git 指纹正常: %s", buildCommit)
	}

	// —— 2. LLM 密钥池 ——
	// 密钥来源只认环境变量：优先复数型 LLM_API_KEYS（逗号分隔、逐个去空白），
	// 未配置时再退回单数型 LLM_API_KEY。注意此处仅采集展示，不参与实际客户端装配。
	var keys []string
	if raw := os.Getenv("LLM_API_KEYS"); raw != "" {
		// 按【逗号】切分为多把 Key，逐项去掉两侧空白后过滤空项
		for _, k := range strings.Split(raw, ",") {
			if k = strings.TrimSpace(k); k != "" {
				keys = append(keys, k)
			}
		}
	}
	if len(keys) == 0 {
		// 复数形态未配置时的单数兜底：整个 LLM_API_KEY 视为唯一一把 Key
		if k := os.Getenv("LLM_API_KEY"); k != "" {
			keys = []string{k}
		}
	}
	// 顺序去重：seen 集合保证同一 Key 只进 uniq 一次（重复会影响池轮换语义）
	seen := map[string]bool{}
	var uniq []string
	for _, k := range keys {
		if !seen[k] {
			seen[k] = true
			uniq = append(uniq, k)
		}
	}
	log.Printf("[deploy] LLM 密钥池: 配置 %d 把, 去重后 %d 把", len(keys), len(uniq))
	// 可疑 Key 巡检：长度 <8 或含空白字符是"截断/拼写漂移"的常见特征（仅告警，不阻断）
	for i, k := range uniq {
		suspicious := len(k) < 8 || strings.ContainsAny(k, " \t\n")
		if suspicious {
			log.Printf("[deploy] ⚠ LLM 密钥[%d] 长度=%d 或含空白（疑似截断/拼写漂移, 请核对环境变量）: %s",
				i+1, len(k), redact(k))
			opslog.Logf("quant", "部署自检⚠ LLM 密钥[%d]可疑(长度%d), 请核对 LLM_API_KEYS", i+1, len(k))
		}
	}
	if len(keys) != len(uniq) {
		log.Printf("[deploy] ⚠ LLM 密钥存在重复（配置 %d → 去重 %d），不影响运行但不建议", len(keys), len(uniq))
	}

	// —— 3. QMT 实盘配置一致性 ——
	if q := cfgMgr.GetQMTConfigFor(""); q != nil {
		log.Printf("[deploy] QMT 实盘配置: enabled=%t mode=%s price_type=%s gateway_url=%q token=%q",
			q.Enabled, q.Mode, q.PriceType, q.GatewayURL, redact(q.Token))
		if !q.Enabled {
			log.Printf("[deploy] QMT 实盘当前关闭（enabled=false），实盘链路停用，模拟盘不受影响")
		} else {
			missing := []string{}
			if q.GatewayURL == "" {
				missing = append(missing, "gateway_url")
			}
			if q.Token == "" {
				missing = append(missing, "token")
			}
			if len(missing) > 0 {
				log.Printf("[deploy] ⚠ QMT enabled=true 但缺少 %v → executor 将固化为 Noop（不真下）, 这是"+
					"“开关白开”的根因信号，请到量化交易页补全后重启或热更（5s 生效）", missing)
				opslog.Logf("quant", "部署自检⚠ QMT enabled=true 但缺少 %s, executor=Noop 不真下", strings.Join(missing, ","))
			} else {
				log.Printf("[deploy] QMT enabled=true 且 gateway_url/token 齐备 → executor=QMTClient 真实通道（假定已前端热更生效）")
			}
			switch q.Mode {
			case "auto", "manual":
			default:
				log.Printf("[deploy] ⚠ QMT mode=%q 非 auto/manual 枚举（可致开关判定异常）", q.Mode)
			}
			switch q.PriceType {
			case "market", "limit":
			default:
				log.Printf("[deploy] ⚠ QMT price_type=%q 非 market/limit 枚举（可致废单，参考沪市 price_type 实录）", q.PriceType)
			}
		}
	} else {
		log.Printf("[deploy] QMT 配置段缺失（GetQMTConfigFor 返回 nil），实盘链路按关闭处理")
	}

	// §D5 修复：per-user QMT 覆盖清单——多账号实盘下每个用户可独立配 gateway/token，
	// 但启动日志此前只打 `GetQMTConfigFor("")`（读全局 config.json rules.qmt），
	// 用户按启动日志判断连的是哪个 gateway，实际按 per-user 路由到别的地方（UAT 2026-09-13 现场踩过：
	// 启动日志显示 mock:18789，生产 gateway 是别的地址；反之亦然）。
	// 这里遍历所有账号打一行摘要，让"当前谁连哪儿"启动即显式，与 auth.json 内 per-user 快照同源。
	// English: D5 — enumerate per-user QMT overrides at boot; previously the log only showed the
	// global config.json fallback which can drift from the actual per-user gateway in use.
	if authMgr != nil {
		if global := cfgMgr.GetQMTConfigFor(""); global != nil {
			for _, u := range authMgr.ListUsers() {
				perUser := cfgMgr.GetQMTConfigFor(u.ID)
				if perUser == nil {
					continue
				}
				// 只在与全局回退不一致时打（一致时不刷屏）；enabled/token 都参与比对
				if perUser.GatewayURL != global.GatewayURL || perUser.Enabled != global.Enabled || perUser.Token != global.Token || perUser.Mode != global.Mode {
					state := "覆盖"
					if !perUser.Enabled {
						state = "覆盖·关闭"
					}
					log.Printf("[deploy] QMT %s %s(%s): enabled=%t gateway=%q token=%q mode=%s",
						state, u.Username, u.ID, perUser.Enabled, perUser.GatewayURL, redact(perUser.Token), perUser.Mode)
				}
			}
		}
	}
	// —— 收尾 ——
	// 只有 §WS-G staging 守卫会走 error；其余检查项一律「告警不阻断」（only-warning 语义不变）。
	return nil
}

// redact 密钥等敏感串脱敏显示：仅留前 3 位与后 2 位，中间掩码。空串原样返回。
// English: redacts a secret for logging — keeps first 3 + last 2 chars, masks the rest.
func redact(s string) string {
	if len(s) <= 6 {
		return "****"
	}
	return s[:3] + "…" + s[len(s)-2:]
}

// pickListener §W4-b fail-fast 化：仅尝试绑定 baseAddr 本身；端口被占用即返回 nil 由调用方
// 致命退出（systemd 5s 后重启）。旧实现自动顺延端口的副作用是：stale 旧实例占住 8080 时，
// 新实例静默绑到 8081"正常启动"，两套引擎同时写同一 trading.db 且 Caddy 仍指向旧实例——
// split-brain 极难察觉。单实例保证已由 systemd 承担，应用层应快速失败暴露问题。
// English: §W4-b fail-fast binding — a taken port now aborts startup (systemd restarts) instead of
// silently rolling to the next port, which previously allowed two engines writing the same DB while
// Caddy kept hitting the stale one.
func pickListener(baseAddr string, maxTries int) net.Listener {
	_ = maxTries // 兼容旧调用方签名（语义已改为只试一次）
	ln, err := net.Listen("tcp", baseAddr)
	if err != nil {
		log.Printf("[main] 端口绑定失败 %s: %v（可能存在残留进程；拒绝顺延端口以避免双实例写同一数据目录）",
			baseAddr, err)
		return nil
	}
	return ln
}

// bumpPort 将 host:port 地址中的端口号 +1（如 :8080 -> :8081）；解析失败时原样返回。
// 当前生产路径已不再顺延端口（pickListener 改为 fail-fast），本函数仅保留供单元测试
// （main_test.go）验证端口递增逻辑使用。
// English: increments the port number of a host:port address (e.g. :8080 -> :8081);
// returns the address unchanged when it cannot be parsed. Retained for unit tests only.
func bumpPort(addr string) string {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	p, err := strconv.Atoi(portStr)
	if err != nil {
		return addr
	}
	return net.JoinHostPort(host, strconv.Itoa(p+1))
}

// coverageGuard §D-4 每日一次守卫：同日内重复调用直接返回（盘后循环节拍不等）。
var coverageGuard = struct {
	mu  sync.Mutex
	day string
}{}

// checkDataCoverageOnce 行情库覆盖断言（§D-4）：trade_cal 可用且行情滞后 >1 交易日时
// 投递 high 告警（ws/webhook + 网关 ntfy/JPush 双通道）并写 opslog；无从判定（无日历/未启动
// 采集）与新鲜态只留 debug 日志。错误静默（旁路观测面，绝不影响主循环）。
// §CAL-COVER-GO：判因分两型——行情落后（补 dataload/hithink）与日历停更（修日历回写窗口）。
// 后者必须单独成句且抄进告警，因为它的现象是"行情看起来全部到齐"，按前者归因会去查同步链、
// 而真正停的是那张被两边共用的 trade_cal（2026-10-08/09 现网实录即此型）。
// English: §D-4 — once-per-day quote-DB coverage assertion; lagging >1 trading day fires a
// high-severity ops alert (desktop/webhook + gateway/ntfy) plus an opslog line.
func checkDataCoverageOnce(db *store.DB, n *notify.Notifier) {
	if db == nil {
		return
	}
	now := time.Now()
	if now.Hour() < 16 { // 盘前/盘中不判（当日行情本就没有）
		return
	}
	today := now.Format("20060102") // 本进程 init 已把 time.Local 钉成 Asia/Shanghai（§TZ1），日界与 cntime 同值
	coverageGuard.mu.Lock()
	if coverageGuard.day == today {
		coverageGuard.mu.Unlock()
		return
	}
	coverageGuard.day = today
	coverageGuard.mu.Unlock()
	f, err := db.CheckDataFreshness(today, 1)
	if err != nil {
		log.Printf("[coverage] 覆盖断言查询失败（忽略）: %v", err)
		return
	}
	if f.OK {
		if f.TradeCalOK && f.Latest != "" {
			log.Printf("[coverage] 行情库覆盖正常: %s", f.String())
		}
		return
	}
	// 两型各一句：修法不同、值班动作也不同（补行情 vs 补日历窗口）。
	content := f.String()
	title := "行情数据断供"
	switch f.Reason {
	case store.FreshReasonCalendarStalled:
		content += "——交易日历停更（末行未到今日），行情判据在此形态下恒读「滞后 0」不可信：先检查 trade_cal 回写窗口是否为 today+45（§CAL-COVER-GO），再复核行情"
		title = "交易日历停更（行情新鲜度判据已失明）"
	case store.FreshReasonLag:
		content += "——请检查 dataload/hithink 同步链（断供期间回测与情绪链在用旧数据）"
	}
	opslog.Logf("quant", "行情库覆盖断言失败: %s", content)
	log.Printf("[coverage] ⚠ %s", content)
	if n != nil {
		msg := notify.Message{Level: notify.LevelHigh, Title: title, Content: content}
		// §M8（2026-09-22 修复批）：Push 已内聚 WS/Webhook/手机网关三路（高级别必过网关门槛），
		// 不再额外直调 PushGateway（双发去重设计见 internal/notify/notify.go Push 注释）。
		n.Push(msg)
	}
}

// inGoldTradingWindow 判断黄金信号轮询的交易窗口（北京时间，§4.4）。
// 沪金日盘 09:00–15:00、夜盘 21:00–次日 02:30；伦敦金 08:00–次日 04:00。
// 任一源在窗口内即轮询；真正的双源有效性由 goldsignal 内部判定。
func inGoldTradingWindow(t time.Time) bool {
	h := t.Hour()
	m := t.Minute()
	minute := h*60 + m
	// 日盘 09:00–15:00（540–900）。
	if minute >= 9*60 && minute <= 15*60 {
		return true
	}
	// 沪金夜盘 21:00–24:00（1260–1440）。
	if minute >= 21*60 {
		return true
	}
	// 次日 00:00–02:30（0–150）与伦敦金早盘 08:00–09:00（480–540）。
	if minute <= 2*60+30 || (minute >= 8*60 && minute < 9*60) {
		return true
	}
	return false
}

// applyGoldRuntimeConfig 把当前配置里的黄金项刷进运行态（每个 15s tick 调用一次）。
// 抽成独立函数只为一件事：让"改配置后下一 tick 生效"能被单测直接驱动，
// 而不必起整个 main goroutine。语义与原先内联写法逐字一致：
// 止盈阈值非正值忽略（防老配置缺字段归零），扩展码整表替换（删码生效）。
func applyGoldRuntimeConfig(rules *config.Rules, runner *goldsignal.Runner) {
	if rules == nil || runner == nil {
		return
	}
	if pct := rules.GoldSignal.TakeProfitPct; pct > 0 {
		runner.SetTakeProfitPct(pct)
	}
	assetclass.SetExtraGoldETF(rules.GoldETF.ExtraCodes)
}

// injectTradeCalCalendar §513：把 trade_cal 推导的非周末休市日注入运行时日历。
// 失败只告警（保留 THS/缓存集合与周末口径兜底），绝不阻断主流程。
func injectTradeCalCalendar(db *store.DB) {
	closed, coverMax, err := store.ClosedDaysFromTradeCal(db, "20150101", cntime.CalendarEndDayCompact(cntime.Now()))
	if err != nil {
		log.Printf("[quant] §513 trade_cal 日历注入失败（保留旧集合）: %v", err)
		return
	}
	data.SetClosedDaysSupplement(closed, coverMax)
	log.Printf("[quant] §513 运行时日历已注入 trade_cal 休市日 %d 天（覆盖至 %s）", len(closed), coverMax)
}
