// store_migrate.go：自 store.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package store

import (
	"fmt"
	"log"
	"strings"

	_ "modernc.org/sqlite" // 纯 Go SQLite 驱动（driver 名 "sqlite"）
)

// migrate 建表（幂等，IF NOT EXISTS）。
// 所有表均为历史研究数据，主键即 Tushare 主键，便于 INSERT OR REPLACE 断点续传。
// （migrate creates the schema idempotently; primary keys match Tushare's for resumable upserts.）
func (d *DB) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS stocks (
			ts_code TEXT PRIMARY KEY, name TEXT, area TEXT, industry TEXT,
			market TEXT, list_date TEXT, delist_date TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS trade_cal (
			cal_date TEXT PRIMARY KEY, is_open INTEGER
		)`,
		`CREATE TABLE IF NOT EXISTS daily (
			ts_code TEXT NOT NULL, trade_date TEXT NOT NULL,
			open REAL, high REAL, low REAL, close REAL, pre_close REAL,
			change REAL, pct_chg REAL, vol REAL, amount REAL,
			source TEXT,
			PRIMARY KEY (ts_code, trade_date)
		)`,
		`CREATE TABLE IF NOT EXISTS adj_factor (
			ts_code TEXT NOT NULL, trade_date TEXT NOT NULL, adj_factor REAL,
			PRIMARY KEY (ts_code, trade_date)
		)`,
		`CREATE TABLE IF NOT EXISTS daily_basic (
			ts_code TEXT NOT NULL, trade_date TEXT NOT NULL,
			turnover_rate REAL, turnover_rate_f REAL, volume_ratio REAL,
			pe REAL, pe_ttm REAL, pb REAL, ps REAL, ps_ttm REAL, pcf_ttm REAL,
			dv_ratio REAL, dv_ttm REAL, total_share REAL, float_share REAL,
			free_share REAL, total_mv REAL, circ_mv REAL, is_st INTEGER,
			PRIMARY KEY (ts_code, trade_date)
		)`,
		`CREATE TABLE IF NOT EXISTS stk_limit (
			ts_code TEXT NOT NULL, trade_date TEXT NOT NULL,
			up_limit REAL, down_limit REAL,
			PRIMARY KEY (ts_code, trade_date)
		)`,
		`CREATE TABLE IF NOT EXISTS index_daily (
			ts_code TEXT NOT NULL, trade_date TEXT NOT NULL,
			open REAL, high REAL, low REAL, close REAL, pre_close REAL,
			change REAL, pct_chg REAL, vol REAL, amount REAL,
			PRIMARY KEY (ts_code, trade_date)
		)`,
		`CREATE TABLE IF NOT EXISTS fina_indicator (
			ts_code TEXT NOT NULL, end_date TEXT NOT NULL, ann_date TEXT,
			eps REAL, roe REAL, roe_waa REAL, roa REAL, roe_dt REAL,
			grossprofit_margin REAL, netprofit_margin REAL, debt_to_assets REAL,
			yoy_or REAL, yoy_net_profit REAL, or_yoy REAL, netprofit_yoy REAL,
			PRIMARY KEY (ts_code, end_date)
		)`,
		`CREATE TABLE IF NOT EXISTS income (
			ts_code TEXT NOT NULL, end_date TEXT NOT NULL,
			n_income_attr_p REAL, revenue REAL, total_revenue REAL,
			PRIMARY KEY (ts_code, end_date)
		)`,
		`CREATE TABLE IF NOT EXISTS cashflow (
			ts_code TEXT NOT NULL, end_date TEXT NOT NULL,
			n_cashflow_act REAL, n_cashflow_inv_act REAL, n_cashflow_fnc_act REAL,
			PRIMARY KEY (ts_code, end_date)
		)`,
		// 研究候选库（B5 自动研究闭环：优化器产出 → 人工审批 → 应用）
		`CREATE TABLE IF NOT EXISTS research_candidates (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at TEXT NOT NULL,
			kind TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'proposed',
			factors TEXT,
			weights TEXT,
			metric REAL,
			ic_mean REAL,
			ir REAL,
			avg_excess REAL,
			horizon INTEGER,
			reason TEXT,
			guard TEXT DEFAULT 'standard',
			params TEXT DEFAULT '',
			fidelity TEXT DEFAULT ''
		)`,
		// §COMBO-SEARCH（2026-12-07）搜索记忆：失败组合 + 失败原因。
		// 为什么要有它：每晚从同一贪心起点重跑、失败组合既不落库也不参与下一轮 ⇒ 同一批死路
		// 反复走（"零产出"的头号成因不是算力）。这张表**只做记忆**，不参与战法启用/禁用。
		// English: search memory — failed combos with reasons so the next nightly run excludes them.
		`CREATE TABLE IF NOT EXISTS research_failures (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at TEXT NOT NULL,
			combo TEXT NOT NULL,
			reason TEXT DEFAULT '',
			oos_ir REAL DEFAULT 0,
			gen_t REAL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_rfail_created ON research_failures(created_at)`,
		// §FACTOR-LIFECYCLE（2026-12-07）因子级健康度：夜间一行/因子，只告警不改战法状态。
		// English: per-factor health rows written nightly; alerting only, never mutates strategies.
		`CREATE TABLE IF NOT EXISTS research_factor_health (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at TEXT NOT NULL,
			factor_id TEXT NOT NULL,
			ir_window REAL DEFAULT 0,
			ir_slope REAL DEFAULT 0,
			kl_drift REAL DEFAULT 0,
			crowding REAL DEFAULT 0,
			zero_signal_days INTEGER DEFAULT 0,
			verdict TEXT DEFAULT 'healthy'
		)`,
		`CREATE INDEX IF NOT EXISTS idx_rfh_day ON research_factor_health(created_at, factor_id)`,
		// 参数扫参结果（§P2-c）：optimize 任务 TOP-N 排名，审批后转规则级参数覆盖。
		// English: parameter-sweep rankings per task; approvals become rule-level overrides.
		`CREATE TABLE IF NOT EXISTS optimization_results (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			task_id INTEGER NOT NULL,
			rank INTEGER NOT NULL,
			strategy TEXT NOT NULL,
			strategy_kind TEXT DEFAULT '',
			params TEXT NOT NULL,
			objective TEXT DEFAULT '',
			win_rate REAL DEFAULT 0,
			profit_factor REAL DEFAULT 0,
			win INTEGER DEFAULT 0,
			loss INTEGER DEFAULT 0,
			avg_win_pct REAL DEFAULT 0,
			avg_loss_pct REAL DEFAULT 0,
			expectancy REAL DEFAULT 0,
			stop_loss REAL DEFAULT 0,
			avg_hold_days REAL DEFAULT 0,
			trigger_count INTEGER DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'pending',
			created_at TEXT NOT NULL DEFAULT (datetime('now','localtime'))
		)`,
		// §D1 各战法独立寻优参数池：四维步进搜索空间（未配置走代码内置默认池）
		`CREATE TABLE IF NOT EXISTS sweep_pool_configs (
			strategy TEXT PRIMARY KEY,
			tp_from REAL, tp_to REAL, tp_step REAL,
			sl_from REAL, sl_to REAL, sl_step REAL,
			hold_from INTEGER, hold_to INTEGER, hold_step INTEGER,
			score_from REAL, score_to REAL, score_step REAL,
			updated_at TEXT NOT NULL DEFAULT (datetime('now','localtime'))
		)`,
		// §回测自动增强 A0：回测引擎增强配置单行 JSON 载体（无记录=不启用=旧行为；
		// 类型与校验归 config 包，store 只存原文，见 backtest_settings.go）。
		// English: single-row JSON settings for the backtest enhancement (absent = disabled).
		`CREATE TABLE IF NOT EXISTS backtest_settings (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			config_json TEXT NOT NULL,
			updated_at TEXT NOT NULL DEFAULT (datetime('now','localtime'))
		)`,
		// 同花顺（新）日K（§HITHINK_DATA_SOURCE_PLAN）：主源回测行情，与旧 daily 物理分离。
		`CREATE TABLE IF NOT EXISTS ths_daily (
			ts_code TEXT NOT NULL,
			trade_date TEXT NOT NULL,
			open REAL DEFAULT 0,
			high REAL DEFAULT 0,
			low REAL DEFAULT 0,
			close REAL DEFAULT 0,
			vol REAL DEFAULT 0,
			amount REAL DEFAULT 0,
			PRIMARY KEY (ts_code, trade_date)
		)`,
		// 板块历史（E5）：按行业聚合的板块日线（离线重建），供形态战法回测与因子环境分组。
		// English: sector daily history (E5) — per-industry aggregated board daily bars, rebuilt offline
		// from daily+stk_limit, used for pattern backtests and factor environment grouping.
		`CREATE TABLE IF NOT EXISTS sector_history (
			trade_date TEXT NOT NULL,
			industry TEXT NOT NULL,
			limitup_cnt INTEGER DEFAULT 0,
			change_pct REAL DEFAULT 0,
			member_count INTEGER DEFAULT 0,
			top_stocks TEXT,
			PRIMARY KEY (trade_date, industry)
		)`,
		// 回测任务中心：job 持久化（单候选 + 夜间全量都记录），quant 重启后可查/可恢复/可续跑。
		// kind='candidate' 单候选回测（candidate_id 对应候选）；kind='nightly' 夜间全量回测（candidate_id=0）。
		// UNIQUE(kind,candidate_id) 保证同一候选的任务只有一条，重跑覆盖。
		// English: backtest task center — jobs are persisted (both per-candidate and nightly runs), so they
		// survive restarts and can be resumed. kind='candidate' maps candidate_id to a candidate; 'nightly'
		// uses candidate_id=0. UNIQUE(kind,candidate_id) keeps one row per candidate; reruns overwrite it.
		`CREATE TABLE IF NOT EXISTS backtest_jobs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			kind TEXT NOT NULL,
			candidate_id INTEGER DEFAULT 0,
			status TEXT NOT NULL,
			progress TEXT DEFAULT '',
			avg_excess REAL,
			error TEXT,
			started_at TEXT NOT NULL,
			finished_at TEXT,
			updated_at TEXT NOT NULL,
			UNIQUE(kind, candidate_id)
		)`,
		// 回测断点缓存：按候选 + 事件唯一键（事件日+行业+**复权口径位**）存完整 EventResult JSON，
		// 中断/重启后续跑只重算未缓存的事件；同一候选重跑覆盖（INSERT OR REPLACE 语义）。
		// adj_basis §ADJ-BASIS（2026-09-23）：数值口径进主键。研究断点键早已带口径位
		// （internal/research.AdjBaselineVersion），本表却漏了——§ADJ(P0-A 复权因子前向填充) 这种
		// "入口不变、数值全变"的修复不会让本表缓存失效，离线重放同一候选会直接把改前的行当成
		// 新结果报出来（"数据是旧的 / 流水线是绿的"同时成立）。空串 '' 是**改前旧证据行**的哨兵值，
		// 不代表任何当前口径，读写侧一律排除（见 backtest_jobs.go）。
		// English: backtest checkpoint cache — full EventResult JSON per (candidate, event-date,
		// industry, adjustment basis); a resumed run only recomputes uncached events. '' in adj_basis
		// is the sentinel for pre-basis evidence rows and is never presented as a current result.
		`CREATE TABLE IF NOT EXISTS backtest_event_results (
			candidate_id INTEGER NOT NULL,
			event_date TEXT NOT NULL,
			industry TEXT NOT NULL,
			adj_basis TEXT NOT NULL DEFAULT '',
			result_json TEXT NOT NULL,
			PRIMARY KEY (candidate_id, event_date, industry, adj_basis)
		)`,
		// 研究任务队列（子系统统一改造一期）：quant(API) 与 researchd 夜间作业都只入队，
		// 唯一消费者是 researchd worker（盘后门控 + 优先级 + kill 抢占）。
		// 详见 docs/RESEARCH_TASK_QUEUE_PLAN.md §4。
		// English: research task queue (unified-subsystem phase 1) — both quant(API) and the researchd
		// nightly chain only enqueue; the single consumer is the researchd worker (after-hours gate +
		// priority + kill-preemption). See docs/RESEARCH_TASK_QUEUE_PLAN.md §4.
		`CREATE TABLE IF NOT EXISTS research_tasks (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			type TEXT NOT NULL,
			ref_id INTEGER DEFAULT 0,
			priority TEXT NOT NULL DEFAULT 'low',
			status TEXT NOT NULL DEFAULT 'queued',
			progress TEXT DEFAULT '',
			result_num REAL DEFAULT 0,
			result_text TEXT DEFAULT '',
			error TEXT DEFAULT '',
			payload TEXT NOT NULL DEFAULT '{}',
			chain_day TEXT DEFAULT '',
			chain_seq INTEGER DEFAULT 0,
			control TEXT DEFAULT '',
			retry_count INTEGER NOT NULL DEFAULT 0,
			requeue_total INTEGER NOT NULL DEFAULT 0,
			fail_fp TEXT NOT NULL DEFAULT '',
			fail_streak INTEGER NOT NULL DEFAULT 0,
			-- §NIGHTCAP（2026-10-14）单夜占用台账 + 顺延闸四列（旧库由下方迁移补齐）：
			-- night_day/night_used_min＝按北京日记账的"本夜已占用分钟数"；
			-- unfinished_streak＝连续没跑完次数（达阈值即顺延）；defer_day＝顺延目标日。
			night_day TEXT NOT NULL DEFAULT '',
			night_used_min INTEGER NOT NULL DEFAULT 0,
			unfinished_streak INTEGER NOT NULL DEFAULT 0,
			defer_day TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			started_at TEXT DEFAULT '',
			finished_at TEXT DEFAULT '',
			updated_at TEXT NOT NULL
		)`,
		// D1 评分历史（§历史D1方案B）：盘中 LLM 打标的 (日期,股票,评分) 落库，
		// 攒够数据后 N 形回放按触发日 JOIN 当日真实 D1 分，替代固定规则分近似。
		// English: D1 score history — intraday LLM scores persisted per (date, code) so N-shape
		// replay can JOIN the real score of the trigger day instead of a fixed rule-score proxy.
		`CREATE TABLE IF NOT EXISTS d1_scores (
			date TEXT NOT NULL,
			code TEXT NOT NULL,
			score REAL NOT NULL DEFAULT 0,
			blocked INTEGER NOT NULL DEFAULT 0,
			reason TEXT DEFAULT '',
			created_at TEXT NOT NULL,
			level TEXT NOT NULL DEFAULT '',
			state TEXT NOT NULL DEFAULT 'scored',
			PRIMARY KEY (date, code)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_d1_date ON d1_scores(date)`,
		// §MARKET_RISK_GATE P8 市场风险档日级留痕：每日一条，记录当日情绪相位/市场状态/合成风险档 + 关键
		// 输入（上涨占比/炸板率/涨停数/连板高度），供分组回测（按风险档切样本看信号胜率/收益差）与复盘。
		// up_ratio/break_rate 等缺失时存 NULL（NaN 弃权），聚合查询按 NULL 跳过，绝不当 0 参与。
		// English: P8 daily risk-tier record — one row/day capturing emotion/market-state/synthesized tier
		// plus key inputs (up-ratio/break-rate/limit-up count/ladder) for tier-grouped backtests and review;
		// missing inputs stored as NULL (NaN abstain), never a fake 0.
		`CREATE TABLE IF NOT EXISTS market_risk_daily (
			trade_date TEXT PRIMARY KEY,
			emotion TEXT DEFAULT '',
			market_state TEXT DEFAULT '',
			risk_tier TEXT DEFAULT '',
			reasons TEXT DEFAULT '',
			up_ratio REAL,
			break_rate REAL,
			max_pos_pct REAL,
			limit_up_count INTEGER DEFAULT 0,
			ladder_height INTEGER DEFAULT 0,
			updated_at TEXT NOT NULL DEFAULT (datetime('now','localtime'))
		)`,
		// §FLOW-FACTOR-DAILY（2026-11-19 owner 裁决）：资金流/相对放量字段的**按日滚动留痕**。
		// 每个交易日一条（主键 trade_date，重复 UPSERT 为最新一轮），存大盘/板块净流入百分比、
		// 相对放量的 r_yest/r_ma5 与三项 delta。缺值存 NULL（NaN 弃权），聚合按 NULL 跳过，绝不当 0。
		// 探针（今晚 QMT）回来后逐日写入，引擎装配 Regime 时按当日读取；跨日不复活、不累计。
		// English: daily rolling record of flow/volume-surge fields — one row/day (PK trade_date,
		// upserted), NULL for abstained values; the probe fills it per day and Regime reads today's row.
		`CREATE TABLE IF NOT EXISTS flow_factor_daily (
			trade_date TEXT PRIMARY KEY,
			market_flow_pct REAL,
			sector_flow_pct REAL,
			r_yest REAL,
			r_ma5 REAL,
			flow_market_delta REAL,
			flow_sector_delta REAL,
			vol_surge_delta REAL,
			source TEXT DEFAULT '',
			updated_at TEXT NOT NULL DEFAULT (datetime('now','localtime'))
		)`,
		// §FLOW-MONEY 板块日级资金流（2026-11-19，云端实现）：板块是逐票维度的信号
		// （个股按所属行业查本表取 delta 注入 Signal.Meta），主键 (trade_date, sector)。
		// sector 存东财行业板块名（与 GetStockIndustry 返回同串）；delta∈[-1,1] 缺值 NULL 弃权。
		`CREATE TABLE IF NOT EXISTS sector_flow_daily (
			trade_date TEXT NOT NULL,
			sector TEXT NOT NULL,
			net_inflow REAL,
			amount REAL,
			delta REAL,
			updated_at TEXT NOT NULL DEFAULT (datetime('now','localtime')),
			PRIMARY KEY (trade_date, sector)
		)`,
		// §REPLAY-INPUTS 2026-11-28（方案 PLAN_FACTOR_REPLAY_INPUTS_PIT_20261128 §3.2）：
		// 本批四张新表的 trade_date **一律紧凑 YYYYMMDD，与 daily/index_daily 同形**。
		// 理由不是习惯而是形状：这四张表都要和 `daily` 做逐日对齐（资金流要验"连续 5 个交易日"、
		// 龙头分位要按交易日排、流通股本要按日取），拼法不统一就等于在每个读点各写一次转换——
		// 本仓已栽过三次（flow_factor_daily 是横线、sector_map.json 的 day 是紧凑，
		// 查错形状的表现是"永远今天没数"且**不报错**）。
		// ⇒ **上游带横线的日期（东财 f51 "2026-11-27"）只在写入边界归一一次**，库里不留两种形态。
		//
		// 个股主力净流入日频档（长期数据，owner 2026-11-28 定位）：
		// **只存原子量**——main_net（元）与上游直接给的 main_pct（f57＝净额/成交额×100），
		// amount 由这两者反推（pct=0/缺 ⇒ NULL）；四个单量档一并留着（将来做拆单/资金结构因子用）。
		// **比率一律不进表**：一旦把比值落库，日后改分母就得重刷历史，且"哪条腿算的"查不回来。
		// 上游是 120 根滚动窗口（实测 2026-11-28），所以这张表只能靠天天追加变成长期资产。
		`CREATE TABLE IF NOT EXISTS stock_moneyflow_daily (
			ts_code TEXT NOT NULL,
			trade_date TEXT NOT NULL,
			main_net REAL,
			main_pct REAL,
			amount REAL,
			small_net REAL,
			medium_net REAL,
			large_net REAL,
			super_large_net REAL,
			source TEXT NOT NULL,
			fetched_at TEXT NOT NULL,
			PRIMARY KEY (ts_code, trade_date)
		) WITHOUT ROWID`,
		// 流通股本**按日**留痕（方案 §3.2）：曾经写成"一票一行 + asof 快照"，那是错的——
		// 用今天的股本去算三个月前的净流入率，遇到解禁/定增就污染，且事后无从复核。
		// 现网 daily_basic 的 float_share/total_share/circ_mv **全表 0 行有值**
		// （日更走 baostock，映射里根本没这些列，2026-11-28 实测），所以本表只能从今天起攒，
		// 首版种子取自 precalc 的腾讯 float_shares 快照；缺行 ⇒ 占流通市值口径整条腿弃权。
		`CREATE TABLE IF NOT EXISTS stock_float_share_daily (
			ts_code TEXT NOT NULL,
			trade_date TEXT NOT NULL,
			float_share REAL NOT NULL,
			source TEXT NOT NULL,
			PRIMARY KEY (ts_code, trade_date)
		) WITHOUT ROWID`,
		// 逐票板块归属**历史化**（方案 §2.2 第 6 条）：以前只有 sector_map.json 当日快照，
		// 于是"龙头分位/板块分位"永远只能在快照当天之后有效——拿单日快照回填 2023 年的归属
		// 就是前视偏差。生产者已每天产一份，本表只是把那份**存下来**，一天一条、跨日不覆盖。
		`CREATE TABLE IF NOT EXISTS sector_map_daily (
			trade_date TEXT NOT NULL,
			ts_code TEXT NOT NULL,
			sector TEXT NOT NULL,
			sector_type TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (trade_date, ts_code)
		) WITHOUT ROWID`,
		// 市场级龙头代理分位（方案 §2.2 第 4 条）。**必须由预计算表算，不在逐股 Assemble 里算**——
		// Assemble 是逐股函数，拿不到全市场截面。sector 列一起存：审计要能回答
		// "这个分位是在哪个板块里算出来的"，只存一个 float 事后无法复核。
		// 主键顺序是 (ts_code, trade_date) 而不是反过来：读侧永远是「某票的区间」（逐股装配），
		// 主键前缀必须落在 ts_code 上，否则每只票退化成全表扫；按日的覆盖率统计另建索引。
		`CREATE TABLE IF NOT EXISTS leader_rank_daily (
			ts_code TEXT NOT NULL,
			trade_date TEXT NOT NULL,
			sector TEXT NOT NULL DEFAULT '',
			pct_chg REAL,
			gain_rank REAL,
			PRIMARY KEY (ts_code, trade_date)
		) WITHOUT ROWID`,
		`CREATE INDEX IF NOT EXISTS idx_sflow_date ON stock_moneyflow_daily(trade_date)`,
		`CREATE INDEX IF NOT EXISTS idx_sectormap_date ON sector_map_daily(trade_date)`,
		// 逐票装配的主查询形状是「某票的一段日期区间」（与 leader_rank/股本/资金流一致），
		// 主键前缀落在 trade_date 上走不到这个形状 ⇒ 单建一条 ts_code 前缀索引。
		// 漏了它不会报错，只会让 4309 只票的装配各扫一遍表（实测形态是"回放凭空多十几分钟"）。
		`CREATE INDEX IF NOT EXISTS idx_sectormap_code ON sector_map_daily(ts_code, trade_date)`,
		`CREATE INDEX IF NOT EXISTS idx_leaderrank_date ON leader_rank_daily(trade_date)`,
		`CREATE INDEX IF NOT EXISTS idx_rtask_state ON research_tasks(status, priority)`,
		`CREATE INDEX IF NOT EXISTS idx_rtask_chain ON research_tasks(chain_day)`,
		// 研究窗口级断点（二期）：discover-factors 各阶段按窗口缓存装配产物（IC 行等），
		// 被抢占/中断后续跑跳过已算窗口；resume_key 含区间+参数哈希，参数变更自动失效。
		// English: window-level checkpoints (phase 2) — per-window artifacts (IC rows) cached per stage
		// so a preempted discovery resumes skipping finished windows; resume_key embeds range+params so
		// parameter changes invalidate automatically.
		`CREATE TABLE IF NOT EXISTS research_ckpts (
			resume_key TEXT NOT NULL,
			stage TEXT NOT NULL,
			win_start TEXT NOT NULL,
			win_end TEXT NOT NULL,
			payload TEXT NOT NULL,
			created_at TEXT NOT NULL,
			PRIMARY KEY (resume_key, stage, win_start, win_end)
		)`,
		// 模拟盘研究落库：盘中模拟盘只在交易时段运行（省内存），盘后把当日成交与每日快照
		// 导出到研究库，供自动研究（夜间 scheduler / research CLI）读取做信号质量与绩效研究。
		// English: paper-to-research export — the paper book only runs during trading hours (memory
		// friendly); after the close its day's fills and daily snapshot are exported into the research DB
		// for auto-research (nightly scheduler / research CLI) to study signal quality and performance.
		`CREATE TABLE IF NOT EXISTS paper_trades (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id TEXT NOT NULL,
			code TEXT NOT NULL,
			name TEXT DEFAULT '',
			strategy TEXT DEFAULT '',
			strategy_type TEXT DEFAULT '',
			side TEXT NOT NULL,
			price REAL NOT NULL,
			signal_price REAL DEFAULT 0,
			latency_sec REAL DEFAULT 0,
			qty INTEGER NOT NULL,
			amount REAL NOT NULL,
			filled_at TEXT NOT NULL,
			reason TEXT DEFAULT '',
			UNIQUE(user_id, code, side, filled_at)
		)`,
		// 模拟盘每日快照：每交易日盘后导出一条（现金/市值/净值/已实现/持仓数），按账号+日期唯一。
		// English: paper daily snapshot — one row per trading day after the close (cash/market value/
		// equity/realized/positions), unique per account + date.
		`CREATE TABLE IF NOT EXISTS paper_daily (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id TEXT NOT NULL,
			date TEXT NOT NULL,
			cash REAL NOT NULL,
			market_value REAL NOT NULL,
			total_value REAL NOT NULL,
			realized REAL NOT NULL,
			positions INTEGER NOT NULL,
			UNIQUE(user_id, date)
		)`,
		// 模拟盘研究报告摘要：夜间 paper-research 步骤把信号质量与绩效报告落库（按日期+账号 UPSERT），
		// 研究侧可直接查询历史报告。
		// English: paper-research report summary — the nightly paper-research step saves its signal-quality
		// & performance report here (UPSERT per date + account) for queryable research history.
		`CREATE TABLE IF NOT EXISTS paper_research_reports (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			date TEXT NOT NULL,
			user_id TEXT NOT NULL,
			summary_json TEXT NOT NULL,
			created_at TEXT NOT NULL,
			UNIQUE(date, user_id)
		)`,
		// 实盘持仓（AUTO_TRADING_PLAN 真实账本主源）：由国内 QMT 网关全量对账/成交回报驱动，
		// 与纸面 report.Report 完全独立（双账本并存）。ts_code 为持仓唯一键，signal_id 关联开仓信号。
		// English: real book positions (AUTO_TRADING_PLAN live ledger source) — driven by the domestic QMT
		// gateway's reconciliation/fill reports, fully independent of the paper report.Report (dual ledgers).
		`CREATE TABLE IF NOT EXISTS real_positions (
			ts_code TEXT NOT NULL,
			name TEXT DEFAULT '',
			qty INTEGER NOT NULL DEFAULT 0,
			cost_price REAL NOT NULL DEFAULT 0,
			amount REAL NOT NULL DEFAULT 0,
			highest_price REAL NOT NULL DEFAULT 0,
			strategy TEXT DEFAULT '',
			signal_id TEXT DEFAULT '',
			updated_at TEXT NOT NULL,
			user_id TEXT DEFAULT '',
			-- §POSITION-LAYER B2（2026-12-02）：资产类别（assetclass.ClassAShare / ClassGoldETF / 未来港股…）。
			-- 默认 a_share：存量行与"走 A 股口径"的全部写入路径都不需要感知这一列；
			-- 主键仍是 (ts_code, user_id)——1:N 下每账号一本持仓，资产类别是**行属性**不是分表维度。
			asset_class TEXT NOT NULL DEFAULT 'a_share',
			PRIMARY KEY (ts_code, user_id)
		)`,
		// 实盘委托单：order_id 为网关返回的单号，signal_id 唯一（幂等，防重复下单）。
		// English: real order tickets — order_id from the gateway, signal_id unique (idempotency key).
		`CREATE TABLE IF NOT EXISTS orders (
			order_id TEXT PRIMARY KEY,
			signal_id TEXT NOT NULL,
			code TEXT NOT NULL,
			side TEXT NOT NULL,
			status TEXT NOT NULL,
			price REAL,
			qty INTEGER NOT NULL,
			created_at TEXT NOT NULL,
			user_id TEXT DEFAULT '',
			-- §C2 下单时点市场 VWAP（0/空=未采集，绝不伪造）
			market_vwap REAL DEFAULT 0,
			vwap_source TEXT DEFAULT '',
			vwap_as_of TEXT DEFAULT '',
			signal_vwap_premium_pct REAL DEFAULT 0,
			timeout_sec INTEGER DEFAULT 0,
			-- §DYN-T（批7/W8-A）日内回转腿标记：0=战略单，1=T 腿。
			-- 目标仓位模型的 CurStrat 必须把 T 腿剔出去（否则一笔日内低吸会吃掉战略空间），
			-- 集中度闸也要按"净额"判 T 买腿，两个用途都依赖这一列，不能靠 signal_id 前缀猜。
			intraday_t INTEGER DEFAULT 0,
			-- §CANCEL-STATE（2026-10-28）撤单请求留痕：请求时刻/来源/原因。状态「撤单中」不是终态，
			-- 只有交易所回报/快照给出终态后才改写；这三列用于回答"什么时候、谁、为什么发的撤单"。
			cancel_requested_at TEXT DEFAULT '',
			cancel_source TEXT DEFAULT '',
			cancel_reason TEXT DEFAULT '',
			-- §ORDER-STATE-PULL（2026-10-30）：当日重发禁令。网关判定该 signal_id 已终态后置 1，
			-- ResetFailedRealOrder 不再放行，避免"重发→409→再重发"的死循环。
			retry_blocked INTEGER DEFAULT 0,
			-- §P1-5（2026-10-30）：券商真实委托号审计列（order_id 主键跨日复用，撞键时真实号落这里）。
			broker_order_id TEXT DEFAULT '',
			-- §SIGNAL-ATTRIBUTION（2026-12-03）：下单时点的信号价与腿身份。
			-- 信号价 ≠ 委托价 ≠ 成交价：它只回答"这笔单是按什么价做的决策"，
			-- 缺数一律 0/空并由 source 标 missing，绝不拿委托价或成交价冒充。
			signal_price REAL DEFAULT 0,
			signal_label TEXT DEFAULT '',
			signal_kind TEXT DEFAULT '',
			signal_price_source TEXT DEFAULT '',
			UNIQUE (user_id, signal_id)
		)`,

		// §DECISION-TODAY（2026-10-28）信号仓「动态仓位计算过程」快照：一天一条信号一行（last-write），
		// 记录因子→目标→额度帽→结果/拒因。为什么单独建表而不给 orders 加列：被拦/未下单也要能看见，
		// 且这些字段是"当次计算的读数"而不是委托事实；混进 orders 会让订单表既长又语义漂移。
		// day 为北京时间交易日（YYYYMMDD）：每日重新定权，跨日不复活、不累计。
		// English: per-day, per-signal snapshot of the dynamic sizing computation (including rejected
		// signals); day-keyed because the allocation is re-derived every trading day, never carried over.
		`CREATE TABLE IF NOT EXISTS signal_decisions (
			user_id TEXT NOT NULL DEFAULT '',
			day TEXT NOT NULL,
			channel TEXT NOT NULL DEFAULT 'live',
			signal_id TEXT NOT NULL DEFAULT '',
			code TEXT NOT NULL,
			strategy_key TEXT NOT NULL DEFAULT '',
			at TEXT NOT NULL,
			stage TEXT NOT NULL DEFAULT '',
			market_scale REAL DEFAULT 0,
			stock_scale REAL DEFAULT 0,
			per_trade_pct REAL DEFAULT 0,
			total REAL DEFAULT 0,
			cash REAL DEFAULT 0,
			target REAL DEFAULT 0,
			cur_strat REAL DEFAULT 0,
			room REAL DEFAULT 0,
			industry_room REAL DEFAULT 0,
			stock_room REAL DEFAULT 0,
			cluster_room REAL DEFAULT 0,
			capped_by TEXT DEFAULT '',
			qty INTEGER DEFAULT 0,
			notional REAL DEFAULT 0,
			missing_key_input INTEGER DEFAULT 0,
			cash_stale INTEGER DEFAULT 0,
			reason TEXT DEFAULT '',
			-- §P1-1（2026-10-30）：在途买单占用明细（空=无在途）。与 reason 分列：
			-- 受限于 target 时 reason 只有"受限于 target"，看不出是谁占的额度。
			pending_note TEXT DEFAULT '',
			PRIMARY KEY (user_id, day, channel, code, strategy_key, signal_id)
		)`,

		// 实盘成交回报：网关成交事件逐条落库（对账/研究用）。
		// English: real fill reports — one row per gateway trade event (reconciliation/research).
		`CREATE TABLE IF NOT EXISTS fills (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			order_id TEXT NOT NULL,
			code TEXT NOT NULL,
			side TEXT NOT NULL,
			price REAL NOT NULL,
			qty INTEGER NOT NULL,
			amount REAL NOT NULL,
			traded_at TEXT NOT NULL,
			signal_id TEXT DEFAULT '',
			user_id TEXT DEFAULT '',
			fee REAL DEFAULT 0,
			stamp_tax REAL DEFAULT 0,
			serial TEXT DEFAULT '',
			-- §M4（2026-09-22 PM 批）券商成交编号：网关一直发 trade_id，旧 Go 信封没有这个 tag
			-- → 字段被静默丢弃，本地 fills 只剩 (order_id,traded_at,price,qty) 复合键这一把身份锚。
			-- English: broker trade number — the gateway always sent it, the old Go envelope had no
			-- tag, so it was silently dropped and fills had no exact identity anchor.
			trade_id TEXT DEFAULT '',
			-- §SIGNAL-ATTRIBUTION（2026-12-03）：信号价/腿身份/来源，口径同 orders 同名四列；
			-- signal_remark 存载体原始委托备注（只做审计与日检对账，**不进任何幂等锚**）。
			signal_price REAL DEFAULT 0,
			signal_label TEXT DEFAULT '',
			signal_kind TEXT DEFAULT '',
			signal_price_source TEXT DEFAULT '',
			signal_remark TEXT DEFAULT '',
			-- §C2 成交时点市场 VWAP 与偏差（0/空=未采集）
			market_vwap REAL DEFAULT 0,
			fill_vwap_premium_pct REAL DEFAULT 0,
			vwap_source TEXT DEFAULT '',
			vwap_as_of TEXT DEFAULT ''
		)`,
		// §W3-b 成交回报幂等唯一键：同一委托+同一回报时间戳+同价同量只入账一次，
		// 根除 outbox 重试遇响应丢失时的双倍记账（首尔侧此前零幂等）。
		//
		// §HUANGTAI-P0（2026-12-07）真缺陷：这段清理**每次启动**都跑，而它按
		// (order_id, traded_at, price, qty) 分组、不看 trade_id ⇒ 券商在同一秒拆出的
		// 多笔同价同量成交（000995 12-03 14:43:28 的 100/100/100/400）会被删成一条，
		// 重放股数永远差一截（现场：重启后 sell 500 的那笔直接消失）。
		// 现在只清理**没有券商成交编号**的旧行；有 trade_id 的行由 idx_fills_trade
		// 唯一索引兜底（同一编号不可能重复），同秒多笔是合法形态。
		`DELETE FROM fills WHERE (trade_id = '' OR trade_id IS NULL) AND rowid NOT IN (
			SELECT MIN(rowid) FROM fills WHERE trade_id = '' OR trade_id IS NULL
			GROUP BY user_id, order_id, traded_at, price, qty)`,
		// 全局复合唯一索引**不再创建**：它与"同秒多笔不同 trade_id"结构性冲突。
		// 空编号行的唯一性由 idx_fills_idem_notid_v2（部分索引）保证，非空由
		// idx_fills_trade 保证；旧索引名在下面的迁移里仍会被 DROP（存量清理）。
		// §WS-A T+1/交割单对账查询加速：按交易日聚合成交/费用
		`CREATE INDEX IF NOT EXISTS idx_fills_traded_at ON fills(traded_at)`,
		// §C1-V2 概念库：概念→成分（反向查询走 idx_concept_members_ts），以及每个概念的同步状态。
		// English: §C1-V2 concept library — concept→members plus per-concept sync state.
		`CREATE TABLE IF NOT EXISTS concept_members (
			concept_code TEXT NOT NULL,
			concept_name TEXT NOT NULL,
			ts_code TEXT NOT NULL,
			source TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (concept_code, ts_code)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_concept_members_ts ON concept_members(ts_code)`,
		// §SECTOR-GRAIN 2026-12-08：东财二级行业成分。与题材概念（concept_members）刻意分家——
		// 题材表皇台酒业被标成"农业种植"，不能用于攻守池/四象限判定；行业成分才是正确口径。
		// 回落链：sector_members → stocks.industry（证监会门类）→ none。
		`CREATE TABLE IF NOT EXISTS sector_members (
			ts_code TEXT NOT NULL,
			sector TEXT NOT NULL,
			level TEXT NOT NULL DEFAULT 'L2',
			source TEXT NOT NULL DEFAULT 'em',
			updated_at TEXT NOT NULL,
			PRIMARY KEY (ts_code, sector)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_sector_members_sector ON sector_members(sector)`,
		// §HOLD-ONLY 2026-12-08：锁仓/防守标记独立成表，绝不写进 real_positions。
		// real_positions 的 UpsertRealPositions / ReconcilePositionsForUser 是每 60 秒对账一次的
		// 孪生 UPSERT，人工标记写进去会被对账覆盖成默认值；独立表天然免疫柜台快照。
		`CREATE TABLE IF NOT EXISTS position_flags (
			ts_code TEXT NOT NULL,
			user_id TEXT NOT NULL DEFAULT '',
			hold_only INTEGER NOT NULL DEFAULT 0,
			defensive INTEGER NOT NULL DEFAULT 0,
			priority INTEGER NOT NULL DEFAULT 0,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (ts_code, user_id)
		)`,
		// §SECTOR-QUADRANT 2026-12-08：四象限观测与评估，供自动研究 tab 的候选优化闭环使用。
		`CREATE TABLE IF NOT EXISTS sector_quadrant_obs (
			day TEXT NOT NULL,
			sector TEXT NOT NULL,
			rps20 REAL, mom5 REAL, mom20 REAL, crowd REAL, crowd_pct REAL, breadth REAL,
			state TEXT, fwd1 REAL, fwd3 REAL, fwd5 REAL, amp_pct REAL,
			params_json TEXT, created_at TEXT,
			PRIMARY KEY (day, sector)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_sq_obs_sector ON sector_quadrant_obs(sector, day)`,
		`CREATE TABLE IF NOT EXISTS sector_quadrant_evals (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			task_id INTEGER, params_json TEXT,
			offense_ret REAL, overheat_ret REAL, latent_ret REAL, retreat_ret REAL,
			offense_t_rate REAL, max_dd REAL, objective REAL, created_at TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS concept_sync_state (
			concept_code TEXT PRIMARY KEY,
			concept_name TEXT NOT NULL,
			last_success TEXT,
			member_count INTEGER DEFAULT 0,
			status TEXT DEFAULT '',
			error TEXT DEFAULT ''
		)`,
		// §WS-B 券商交割单三方对账结果：每日一条对账差异快照（report_only 落账 / sync_fills 纠偏留痕）。
		// auto_halted（§OPS-MATURITY ④）：该日差异是否触发了"自动停单"（0=否/只告警）。旧库由
		// 下面的增量迁移补列，DEFAULT 0 即回填。
		`CREATE TABLE IF NOT EXISTS settlement_diff (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id TEXT DEFAULT '',
			day TEXT NOT NULL,
			diff_json TEXT NOT NULL,
			fee_diff REAL DEFAULT 0,
			cash_diff REAL DEFAULT 0,
			mode TEXT DEFAULT 'report_only',
			auto_halted INTEGER DEFAULT 0,
			created_at TEXT DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_settle_day ON settlement_diff(day)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_settle_user_day ON settlement_diff(user_id, day)`,
		// §WS-C 风控闸口命中计数与每日汇总：供 SLO/审计/UI 卡片（每 user+日+闸 一行，命中自增）。
		`CREATE TABLE IF NOT EXISTS risk_gates (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id TEXT DEFAULT '',
			trade_date TEXT NOT NULL,
			gate TEXT NOT NULL,
			hits INTEGER NOT NULL DEFAULT 0,
			last_reason TEXT DEFAULT '',
			updated_at TEXT DEFAULT '',
			UNIQUE(user_id, trade_date, gate)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_risk_gates_day ON risk_gates(trade_date)`,
		// §WS-G Shadow 执行器落账：staging 影子引擎只记录决策不真下（signal_id 幂等，同键去重）。
		`CREATE TABLE IF NOT EXISTS shadow_orders (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id TEXT DEFAULT '',
			signal_id TEXT NOT NULL,
			code TEXT DEFAULT '',
			name TEXT DEFAULT '',
			strategy TEXT DEFAULT '',
			strategy_id TEXT DEFAULT '',
			side TEXT DEFAULT '',
			price REAL DEFAULT 0,
			qty INTEGER DEFAULT 0,
			amount REAL DEFAULT 0,
			created_at TEXT DEFAULT '',
			UNIQUE(signal_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_shadow_day ON shadow_orders(created_at)`,
		// §CARRIER-SHADOW（2026-11-05）载体影子决策：本地执行器（local_executor.py）在 shadow 档
		// 算出来的判定，由盒子普通进程（report_uplink.py）经 POST /api/qmt/report 上行落这里。
		// 与上面 shadow_orders 的区别（别混成一张表）：shadow_orders 是**我方 staging 引擎**的影子单
		// （§WS-G，进程内产生），这张是**对方载体**上报的影子决策（外部输入、只能观测）。
		// 三条形状：
		//   · 主键 (user_id, day, short_code)＝载体自己的幂等键（同一天同一意图只一行）：
		//     上行腿重启后把同一份未变的账本重发一遍，落库仍是同一行，5 日窗口的分子不会被灌水；
		//   · day 用北京时间交易日 YYYYMMDD 且**进主键**：跨日天然隔离，昨天的行不会因为
		//     "今天同码再来一次"被并进来（与 signal_decisions 同 day-keyed 口径）；
		//   · amount/market_scale/target_scale 可空（NULL=载体没算出来／判断腿没接线），
		//     绝不写 0——0 在对照表里会被读成"定权给的是零仓位"（§F18/missing≠empty 同取向）。
		// English: carrier-side SHADOW decisions reported up by the box-local uplink (distinct from
		// shadow_orders, which is OUR staging engine). PK is the carrier's own idempotency key,
		// day-keyed on the Beijing trading day so yesterday never revives; the three nullable
		// numerics stay NULL when the carrier could not compute them (NULL != 0).
		`CREATE TABLE IF NOT EXISTS carrier_shadow_decisions (
			user_id TEXT NOT NULL,
			day TEXT NOT NULL,
			short_code TEXT NOT NULL,
			ts_code TEXT NOT NULL DEFAULT '',
			kind TEXT NOT NULL DEFAULT '',
			side TEXT NOT NULL DEFAULT '',
			qty INTEGER DEFAULT 0,
			price REAL DEFAULT 0,
			amount REAL,
			market_scale REAL,
			target_scale REAL,
			sizing_note TEXT DEFAULT '',
			decided_at TEXT DEFAULT '',
			seen_at TEXT DEFAULT '',
			PRIMARY KEY (user_id, day, short_code)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_carrier_shadow_day ON carrier_shadow_decisions(user_id, day)`,
		// 常用查询索引（主键外的补充加速）
		`CREATE INDEX IF NOT EXISTS idx_daily_date ON daily(trade_date)`,
		`CREATE INDEX IF NOT EXISTS idx_db_date ON daily_basic(trade_date)`,
		`CREATE INDEX IF NOT EXISTS idx_adj_date ON adj_factor(trade_date)`,
		`CREATE INDEX IF NOT EXISTS idx_stklimit_date ON stk_limit(trade_date)`,
		`CREATE INDEX IF NOT EXISTS idx_fina_code ON fina_indicator(ts_code)`,
		`CREATE INDEX IF NOT EXISTS idx_sector_date ON sector_history(trade_date)`,
		`CREATE INDEX IF NOT EXISTS idx_optres_task ON optimization_results(task_id)`,
		`CREATE INDEX IF NOT EXISTS idx_ths_daily_date ON ths_daily(trade_date)`,
		// 同花顺（新）盘口特色数据（§P1 盘口升级）：涨停/跌停/炸板三池。
		`CREATE TABLE IF NOT EXISTS ths_limit_up_daily (
			trade_date TEXT NOT NULL,
			ts_code TEXT NOT NULL,
			name TEXT DEFAULT '',
			is_st INTEGER DEFAULT 0,
			is_new INTEGER DEFAULT 0,
			price REAL DEFAULT 0,
			pct_chg REAL DEFAULT 0,
			first_seal_time TEXT DEFAULT '',
			continue_cnt INTEGER DEFAULT 0,
			continue_text TEXT DEFAULT '',
			limit_reason TEXT DEFAULT '',
			seal_money REAL DEFAULT 0,
			max_seal_money REAL DEFAULT 0,
			PRIMARY KEY (trade_date, ts_code)
		)`,
		`CREATE TABLE IF NOT EXISTS ths_limit_down_daily (
			trade_date TEXT NOT NULL,
			ts_code TEXT NOT NULL,
			name TEXT DEFAULT '',
			price REAL DEFAULT 0,
			pct_chg REAL DEFAULT 0,
			first_limit_time TEXT DEFAULT '',
			last_limit_time TEXT DEFAULT '',
			turnover_ratio_pct REAL DEFAULT 0,
			open_times INTEGER DEFAULT 0,
			turnover REAL DEFAULT 0,
			PRIMARY KEY (trade_date, ts_code)
		)`,
		`CREATE TABLE IF NOT EXISTS ths_break_pool_daily (
			trade_date TEXT NOT NULL,
			ts_code TEXT NOT NULL,
			name TEXT DEFAULT '',
			price REAL DEFAULT 0,
			pct_chg REAL DEFAULT 0,
			open_times INTEGER DEFAULT 0,
			turnover_ratio_pct REAL DEFAULT 0,
			turnover REAL DEFAULT 0,
			PRIMARY KEY (trade_date, ts_code)
		)`,
		// 连板天梯逐日切片（board_num=连板数；seal_nextday 空=未知）
		`CREATE TABLE IF NOT EXISTS ths_ladder_daily (
			trade_date TEXT NOT NULL,
			board_num INTEGER NOT NULL,
			ts_code TEXT NOT NULL,
			name TEXT DEFAULT '',
			seal_nextday INTEGER,
			sign_level INTEGER DEFAULT 0,
			PRIMARY KEY (trade_date, board_num, ts_code)
		)`,
		// 个股异动原因（当日批查落库，供 D1 辅证与消息推送）
		`CREATE TABLE IF NOT EXISTS ths_anomaly_daily (
			trade_date TEXT NOT NULL,
			ts_code TEXT NOT NULL,
			tag_name TEXT DEFAULT '',
			name TEXT DEFAULT '',
			analysis_content TEXT DEFAULT '',
			keywords TEXT DEFAULT '[]',
			PRIMARY KEY (trade_date, ts_code, tag_name)
		)`,
		// 同花顺（新）估值快照（五项指标，夜间批量入表）
		`CREATE TABLE IF NOT EXISTS ths_valuations_daily (
			trade_date TEXT NOT NULL,
			ts_code TEXT NOT NULL,
			pe_ttm REAL,
			pe_mrq REAL,
			pb_mrq REAL,
			ps_ttm REAL,
			pcf_ttm REAL,
			PRIMARY KEY (trade_date, ts_code)
		)`,
		// 同花顺（新）财务指标五类24项（ability 区分维度，index_id 为具名字段标识）
		`CREATE TABLE IF NOT EXISTS ths_fin_indicators (
			ts_code TEXT NOT NULL,
			report TEXT NOT NULL,
			ability TEXT NOT NULL,
			index_id TEXT NOT NULL,
			value TEXT,
			PRIMARY KEY (ts_code, report, ability, index_id)
		)`,
		// 同花顺（新）累计后复权因子（事件换算生成，锚定衔接旧表基线）。
		`CREATE TABLE IF NOT EXISTS ths_adj_factor (
			ts_code TEXT NOT NULL,
			trade_date TEXT NOT NULL,
			factor REAL NOT NULL,
			PRIMARY KEY (ts_code, trade_date)
		)`,
		// §ENH-A 单票涨停微结构因子面板装配：逐股 (ts_code, trade_date) 索引 seek，
		// 免全表扫（夜间逐窗 5000 股装配；置于三池建表之后，fresh DB 顺序安全）。
		`CREATE INDEX IF NOT EXISTS idx_ths_lu_code ON ths_limit_up_daily(ts_code, trade_date)`,
		`CREATE INDEX IF NOT EXISTS idx_ths_bk_code ON ths_break_pool_daily(ts_code, trade_date)`,
		// §MINUTE-K（2026-09-24）分钟 K 落库：动量回放的 5 分钟 MACD 口径终于可比（此前只有日线，
		// 回放只能拿日线 MACD 顶替实盘的 md.MinuteMACD）。口径三定：不复权（与实盘分钟线同源，
		// 表里**故意没有复权因子列**，防止与日线 hfq 体系互相换算混用）、ts 为北京时间墙钟字符串
		// （字典序即时间序，按日切片就是前缀范围查询）、主键 (ts_code,scale,ts) 幂等 upsert
		// （上游只有"最近 N 根"窗口无分页，回填与日增走同一条写入路径）。建表置于索引语句之前：
		// 下面的 idx_minute_scale_ts 依赖表存在（fresh DB 顺序安全，同 idx_ths_lu_code 的教训）。
		`CREATE TABLE IF NOT EXISTS minute_klines (
			ts_code TEXT NOT NULL,
			scale INTEGER NOT NULL,
			ts TEXT NOT NULL,
			open REAL, high REAL, low REAL, close REAL,
			vol REAL, amount REAL,
			PRIMARY KEY (ts_code, scale, ts)
		)`,
		// 跨票按周期取数（表总览统计、增量续拉找覆盖到哪天）走 (scale, ts)；逐票按日取数走主键前缀。
		`CREATE INDEX IF NOT EXISTS idx_minute_scale_ts ON minute_klines(scale, ts)`,
		// §DAILY-BARS-BOX（2026-12-28）：盒端日线上行落库表。source 进主键使 qmt/hithink
		// 同日分行共存，pregen 消费时 qmt 优先、hithink 仅补缺，绝不互相覆盖。
		`CREATE TABLE IF NOT EXISTS box_daily_bars (
			ts_code TEXT NOT NULL, trade_date TEXT NOT NULL,
			basis TEXT NOT NULL, volume_unit TEXT NOT NULL, source TEXT NOT NULL,
			open REAL, high REAL, low REAL, close REAL, vol REAL, amount REAL,
			box_uid TEXT, updated_at TEXT,
			PRIMARY KEY (ts_code, basis, volume_unit, trade_date, source)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_box_daily_bars_day ON box_daily_bars(trade_date, source)`,
		// §FUYAO-META（2026-12-25，批次 A）：官方 ticker 元数据（ths_tickers）。
		// 三日期字段原样保留（不得单拿 last_trade_date 当退市判据）；fetched_day=写入批次北京日。
		`CREATE TABLE IF NOT EXISTS ths_tickers (
			ts_code TEXT PRIMARY KEY,
			ticker TEXT,
			name TEXT,
			exchange TEXT,
			asset_type TEXT,
			currency TEXT,
			list_date TEXT,
			end_date TEXT,
			last_trade_date TEXT,
			last_delivery_date TEXT,
			fetched_day TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_ths_tickers_type_list ON ths_tickers(asset_type, list_date)`,
		`CREATE INDEX IF NOT EXISTS idx_ths_tickers_last_trade ON ths_tickers(last_trade_date)`,
		// 行业/概念目录与成分（按日落快照：day 为北京交易日 YYYYMMDD，不覆盖历史日）。
		`CREATE TABLE IF NOT EXISTS ths_index_catalog (
			day TEXT NOT NULL,
			thscode TEXT NOT NULL,
			name TEXT,
			tag TEXT NOT NULL,
			fetched_day TEXT,
			PRIMARY KEY (day, thscode, tag)
		)`,
		`CREATE TABLE IF NOT EXISTS ths_index_members (
			day TEXT NOT NULL,
			index_code TEXT NOT NULL,
			index_name TEXT,
			tag TEXT,
			stock_code TEXT NOT NULL,
			stock_name TEXT,
			fetched_day TEXT,
			PRIMARY KEY (day, index_code, stock_code)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_ths_index_members_stock ON ths_index_members(day, stock_code, tag)`,
		// §FUYAO-FIN（2026-12-25，批次 B）：三大报表（PIT，金额原币元，null 保留 NULL）。
		// report_date_ms 原值落 INTEGER；period_end 由 period_end_ms 固定 UTC+8 转 YYYYMMDD。
		`CREATE TABLE IF NOT EXISTS ths_fin_income (
			ts_code TEXT NOT NULL,
			period_end TEXT NOT NULL,
			report_date_ms INTEGER,
			fiscal_year INTEGER,
			fiscal_period TEXT,
			period TEXT,
			currency TEXT,
			operating_income REAL,
			operating_costs REAL,
			operating_expenses REAL,
			sales_fee REAL,
			manage_fee REAL,
			research_and_development_expenses REAL,
			operating_profit REAL,
			interest_expenses REAL,
			profit_total REAL,
			income_tax_expense REAL,
			net_profit REAL,
			parent_holder_net_profit REAL,
			basic_eps REAL,
			fetched_day TEXT,
			PRIMARY KEY (ts_code, period_end)
		)`,
		`CREATE TABLE IF NOT EXISTS ths_fin_balance (
			ts_code TEXT NOT NULL,
			period_end TEXT NOT NULL,
			report_date_ms INTEGER,
			fiscal_year INTEGER,
			fiscal_period TEXT,
			period TEXT,
			currency TEXT,
			assets_total REAL,
			total_current_assets REAL,
			non_current_nets_total REAL,
			cash REAL,
			accounts_receivable REAL,
			total_debt REAL,
			holder_equity_total REAL,
			fetched_day TEXT,
			PRIMARY KEY (ts_code, period_end)
		)`,
		`CREATE TABLE IF NOT EXISTS ths_fin_cashflow (
			ts_code TEXT NOT NULL,
			period_end TEXT NOT NULL,
			report_date_ms INTEGER,
			fiscal_year INTEGER,
			fiscal_period TEXT,
			period TEXT,
			currency TEXT,
			act_cash_flow_net REAL,
			invest_cash_flow_net REAL,
			financing_cash_flow_net REAL,
			pay_fixed_assets_etc_cash REAL,
			pay_dividends_profits_interest_cash REAL,
			cash_equivalents_net_addition REAL,
			fetched_day TEXT,
			PRIMARY KEY (ts_code, period_end)
		)`,
		// 公告/快讯/个股新闻聚合/风险评分（day 为北京交易日 YYYYMMDD）。
		`CREATE TABLE IF NOT EXISTS ths_notice (
			ts_code TEXT,
			seq TEXT PRIMARY KEY,
			date TEXT,
			notice_day TEXT,
			title TEXT,
			note_type TEXT,
			pc_url TEXT,
			fetched_day TEXT,
			detail_json TEXT,
			interpretation_json TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_ths_notice_code_day ON ths_notice(ts_code, notice_day)`,
		`CREATE TABLE IF NOT EXISTS ths_flash (
			id TEXT PRIMARY KEY,
			seq TEXT,
			tag_id TEXT,
			title TEXT,
			summary TEXT,
			encoded_url TEXT,
			tags_json TEXT,
			create_time_ms INTEGER,
			update_time_ms INTEGER,
			fetched_day TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_ths_flash_tag_time ON ths_flash(tag_id, create_time_ms)`,
		`CREATE TABLE IF NOT EXISTS ths_stock_news_detail (
			day TEXT NOT NULL,
			ts_code TEXT NOT NULL,
			timeline_json TEXT,
			anomaly_json TEXT,
			fetched_day TEXT,
			PRIMARY KEY (day, ts_code)
		)`,
		`CREATE TABLE IF NOT EXISTS ths_stock_news_daily (
			day TEXT NOT NULL,
			ts_code TEXT NOT NULL,
			notice_cnt INTEGER,
			flash_cnt INTEGER,
			neg_cnt INTEGER,
			src TEXT,
			PRIMARY KEY (day, ts_code)
		)`,
		`CREATE TABLE IF NOT EXISTS ths_stock_news_risk (
			day TEXT NOT NULL,
			ts_code TEXT NOT NULL,
			abs_score REAL NOT NULL,
			src TEXT NOT NULL,
			model_version TEXT,
			fetched_day TEXT NOT NULL,
			PRIMARY KEY (day, ts_code)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_ths_stock_news_risk_score ON ths_stock_news_risk(day, abs_score)`,
		// §FUYAO-LIMIT-HOT（2026-12-25，批次 C）：涨停统计日表 + 热榜日/趋势表。
		`CREATE TABLE IF NOT EXISTS ths_limit_up_stats_daily (
			trade_date TEXT PRIMARY KEY,
			seal_rate REAL,
			open_stock_count INTEGER,
			limit_up_stock_count INTEGER,
			touched_limit_up_stock_count INTEGER,
			board_one INTEGER,
			board_two INTEGER,
			board_three INTEGER,
			board_four INTEGER,
			board_five_plus INTEGER,
			promo_two REAL,
			promo_three REAL,
			promo_four REAL,
			promo_five_plus REAL,
			exact_boards_json TEXT,
			timestamp_ms INTEGER,
			fetched_day TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS ths_hot_rank_daily (
			day TEXT NOT NULL,
			ts_code TEXT NOT NULL,
			source TEXT NOT NULL,
			rank INTEGER NOT NULL,
			rank_change INTEGER,
			heat TEXT,
			rank_trend TEXT,
			sample_ts INTEGER,
			fetched_day TEXT,
			PRIMARY KEY (day, ts_code, source)
		)`,
		`CREATE TABLE IF NOT EXISTS ths_hot_rank_trend (
			ts_code TEXT NOT NULL,
			day TEXT NOT NULL,
			rank INTEGER NOT NULL,
			fetched_day TEXT,
			PRIMARY KEY (ts_code, day)
		)`,
		// §FUYAO-AUCTION-RESEARCH（2026-12-25，批次 D）：仅研究表（不进 precalc/载体）。
		`CREATE TABLE IF NOT EXISTS ths_auction_research (
			day TEXT NOT NULL,
			ts_code TEXT NOT NULL,
			warn_type TEXT NOT NULL,
			warn_name TEXT,
			warn_timestamp INTEGER NOT NULL,
			bid_price REAL,
			bid_change_ratio REAL,
			bid_amount REAL,
			previous_amount REAL,
			bid_volume REAL,
			previous_volume REAL,
			explain TEXT,
			grade TEXT,
			related_block TEXT,
			fetched_day TEXT,
			PRIMARY KEY (day, ts_code, warn_type, warn_timestamp)
		)`,
		`CREATE TABLE IF NOT EXISTS ths_auction_benchmark (
			day TEXT NOT NULL,
			ts_code TEXT NOT NULL,
			auction_pct REAL,
			tags_json TEXT,
			date_ms INTEGER,
			fetched_day TEXT,
			PRIMARY KEY (day, ts_code)
		)`,
		// §ADJ-HITHINK（2026-12-26）：标准化复权事件、数据版本、因子元数据与审计留档。
		`CREATE TABLE IF NOT EXISTS ths_adj_events (ts_code TEXT NOT NULL, ex_date TEXT NOT NULL, dividend REAL NOT NULL DEFAULT 0, bonus_ratio REAL NOT NULL DEFAULT 0, allot_ratio REAL NOT NULL DEFAULT 0, allot_price REAL NOT NULL DEFAULT 0, raw_rows INTEGER NOT NULL DEFAULT 1, payload_hash TEXT NOT NULL, payload_json TEXT, updated_at TEXT NOT NULL, PRIMARY KEY (ts_code, ex_date))`,
		`CREATE TABLE IF NOT EXISTS data_versions (scope TEXT PRIMARY KEY, version TEXT NOT NULL, built_at TEXT NOT NULL, source_sha256 TEXT, row_count INTEGER NOT NULL, events_hash TEXT NOT NULL DEFAULT '', tail_seq INTEGER NOT NULL DEFAULT 0, last_date TEXT NOT NULL DEFAULT '', detail_json TEXT)`,
		`CREATE TABLE IF NOT EXISTS ths_adj_factor_meta (ts_code TEXT PRIMARY KEY, data_version TEXT NOT NULL, first_date TEXT NOT NULL, last_date TEXT NOT NULL, row_count INTEGER NOT NULL, change_dates INTEGER NOT NULL, event_count INTEGER NOT NULL, events_hash TEXT NOT NULL, method TEXT NOT NULL, built_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS ths_adj_audit_runs (run_id TEXT PRIMARY KEY, started_at TEXT NOT NULL, finished_at TEXT, data_version TEXT, scope TEXT, source TEXT NOT NULL DEFAULT 'formal', from_date TEXT, to_date TEXT, checked_rows INTEGER, cross_checked_rows INTEGER, internal_checked_rows INTEGER, missing_rows INTEGER, bad_rows INTEGER, unverified_rows INTEGER, bad_codes INTEGER, max_dev_pp REAL, p50_dev_pp REAL, p95_dev_pp REAL, shadow_provider TEXT, shadow_checked_rows INTEGER, shadow_ex_date_mismatches INTEGER, shadow_factor_mismatch_rows INTEGER, shadow_max_dev_pp REAL, shadow_status TEXT, verdict TEXT, samples_json TEXT, detail_json TEXT)`,
		`CREATE INDEX IF NOT EXISTS idx_ths_adj_audit_runs_started ON ths_adj_audit_runs(started_at)`,
		// §ADJ-HITHINK 影子 stage 表（结构与正式表一致；Rebuild 开始时 DROP+CREATE，Swap 同事务改名）。
		`CREATE TABLE IF NOT EXISTS ths_daily_stage (ts_code TEXT NOT NULL, trade_date TEXT NOT NULL, open REAL DEFAULT 0, high REAL DEFAULT 0, low REAL DEFAULT 0, close REAL DEFAULT 0, vol REAL DEFAULT 0, amount REAL DEFAULT 0, PRIMARY KEY (ts_code, trade_date))`,
		`CREATE TABLE IF NOT EXISTS ths_adj_events_stage (ts_code TEXT NOT NULL, ex_date TEXT NOT NULL, dividend REAL NOT NULL DEFAULT 0, bonus_ratio REAL NOT NULL DEFAULT 0, allot_ratio REAL NOT NULL DEFAULT 0, allot_price REAL NOT NULL DEFAULT 0, raw_rows INTEGER NOT NULL DEFAULT 1, payload_hash TEXT NOT NULL, payload_json TEXT, updated_at TEXT NOT NULL, PRIMARY KEY (ts_code, ex_date))`,
		`CREATE TABLE IF NOT EXISTS ths_adj_factor_stage (ts_code TEXT NOT NULL, trade_date TEXT NOT NULL, factor REAL NOT NULL, PRIMARY KEY (ts_code, trade_date))`,
		`CREATE TABLE IF NOT EXISTS ths_adj_factor_meta_stage (ts_code TEXT PRIMARY KEY, data_version TEXT NOT NULL, first_date TEXT NOT NULL, last_date TEXT NOT NULL, row_count INTEGER NOT NULL, change_dates INTEGER NOT NULL, event_count INTEGER NOT NULL, events_hash TEXT NOT NULL, method TEXT NOT NULL, built_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS index_member_pit (index_code TEXT NOT NULL, ts_code TEXT NOT NULL, in_date TEXT NOT NULL DEFAULT '', out_date TEXT NOT NULL DEFAULT '', weight REAL, source TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL DEFAULT '', PRIMARY KEY (index_code, ts_code, in_date))`,
		`CREATE TABLE IF NOT EXISTS short_borrow_daily (ts_code TEXT NOT NULL, trade_date TEXT NOT NULL, margin_secs REAL, margin_flag INTEGER, source TEXT NOT NULL DEFAULT '', updated_at TEXT, PRIMARY KEY (ts_code, trade_date))`,
		`CREATE INDEX IF NOT EXISTS idx_short_borrow_daily_date ON short_borrow_daily(trade_date)`,
		`CREATE TABLE IF NOT EXISTS short_fee_rate_daily (ts_code TEXT NOT NULL, trade_date TEXT NOT NULL, fee_rate_annual REAL, source TEXT NOT NULL DEFAULT '', PRIMARY KEY (ts_code, trade_date))`,
		`CREATE INDEX IF NOT EXISTS idx_short_fee_rate_daily_date ON short_fee_rate_daily(trade_date)`,
		`CREATE INDEX IF NOT EXISTS idx_ths_adj_factor_date ON ths_adj_factor(trade_date)`,
		`CREATE TABLE IF NOT EXISTS stock_borrowable (ts_code TEXT PRIMARY KEY, borrowable INTEGER, source TEXT NOT NULL DEFAULT '', updated_at TEXT)`,
		`CREATE TABLE IF NOT EXISTS research_auto_decisions (id INTEGER PRIMARY KEY AUTOINCREMENT, batch_id TEXT NOT NULL, candidate_id INTEGER NOT NULL, adj_basis TEXT NOT NULL, data_version TEXT NOT NULL, audit_run_id TEXT NOT NULL, horizon INTEGER, avg_excess REAL, action TEXT NOT NULL, skip_reason TEXT NOT NULL DEFAULT '', old_status TEXT, new_status TEXT, applied_kind TEXT, created_at TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'ok', error TEXT NOT NULL DEFAULT '', reason TEXT NOT NULL DEFAULT '', metric_kind TEXT NOT NULL DEFAULT 'b4', UNIQUE(batch_id, candidate_id, adj_basis, data_version))`,
		// §TQ-PIT-VERSION 2026-12-30：财务(PIT)四时态版本表，不 ALTER 旧 fina_indicator 主键。
		`CREATE TABLE IF NOT EXISTS fina_pit_versions (
			ts_code TEXT NOT NULL, end_date TEXT NOT NULL, revision_seq INTEGER NOT NULL,
			ann_date TEXT NOT NULL, knowledge_time TEXT NOT NULL, ingest_time TEXT NOT NULL,
			source TEXT NOT NULL DEFAULT '', source_hash TEXT NOT NULL DEFAULT '',
			report_type TEXT NOT NULL DEFAULT '',
			eps REAL, roe REAL, roe_waa REAL, roa REAL, roe_dt REAL,
			grossprofit_margin REAL, netprofit_margin REAL, debt_to_assets REAL,
			yoy_or REAL, yoy_net_profit REAL, or_yoy REAL, netprofit_yoy REAL,
			PRIMARY KEY (ts_code, end_date, revision_seq)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_fina_pit_vis ON fina_pit_versions(ts_code, knowledge_time, ingest_time)`,
		// §TQ-MTE-CONTROL 2026-12-30：预注册试验清单/结果/状态/密封回执（append-only）。
		`CREATE TABLE IF NOT EXISTS research_trial_specs (
			research_contract_id TEXT NOT NULL,
			spec_hash TEXT NOT NULL,
			dataset_hash TEXT NOT NULL,
			code_sha TEXT NOT NULL DEFAULT '',
			folds_hash TEXT NOT NULL DEFAULT '',
			axes_json TEXT NOT NULL DEFAULT '',
			locked_at TEXT NOT NULL,
			PRIMARY KEY (research_contract_id, spec_hash)
		)`,
		`CREATE TABLE IF NOT EXISTS research_trial_results (
			trial_id TEXT PRIMARY KEY,
			research_contract_id TEXT NOT NULL,
			spec_hash TEXT NOT NULL,
			return_vector_hash TEXT NOT NULL,
			status TEXT NOT NULL,
			created_at TEXT NOT NULL,
			artifact_ref TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_trial_results_contract ON research_trial_results(research_contract_id, spec_hash)`,
		`CREATE TABLE IF NOT EXISTS research_mte_state (
			research_contract_id TEXT PRIMARY KEY,
			n_eff INTEGER,
			high_water_bar REAL,
			last_trial_id TEXT NOT NULL DEFAULT '',
			sealed_status TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS research_sealed_receipts (
			sealed_set_id TEXT PRIMARY KEY,
			research_contract_id TEXT NOT NULL,
			spec_manifest_hash TEXT NOT NULL,
			dataset_hash TEXT NOT NULL,
			runner_sha TEXT NOT NULL DEFAULT '',
			oos_hash TEXT NOT NULL DEFAULT '',
			sealed_pass INTEGER NOT NULL,
			reason_code TEXT NOT NULL DEFAULT '',
			signature TEXT NOT NULL DEFAULT '',
			evaluated_at TEXT NOT NULL
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_sealed_receipts_set ON research_sealed_receipts(sealed_set_id)`,
		`CREATE INDEX IF NOT EXISTS idx_sealed_receipts_contract ON research_sealed_receipts(research_contract_id)`,
		`CREATE TRIGGER IF NOT EXISTS trg_trial_specs_no_update BEFORE UPDATE ON research_trial_specs BEGIN SELECT RAISE(ABORT, 'research_trial_specs is append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS trg_trial_specs_no_delete BEFORE DELETE ON research_trial_specs BEGIN SELECT RAISE(ABORT, 'research_trial_specs is append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS trg_trial_results_no_update BEFORE UPDATE ON research_trial_results BEGIN SELECT RAISE(ABORT, 'research_trial_results is append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS trg_trial_results_no_delete BEFORE DELETE ON research_trial_results BEGIN SELECT RAISE(ABORT, 'research_trial_results is append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS trg_sealed_receipts_no_update BEFORE UPDATE ON research_sealed_receipts BEGIN SELECT RAISE(ABORT, 'research_sealed_receipts is append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS trg_sealed_receipts_no_delete BEFORE DELETE ON research_sealed_receipts BEGIN SELECT RAISE(ABORT, 'research_sealed_receipts is append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS trg_mte_state_high_water_monotonic BEFORE UPDATE ON research_mte_state WHEN NEW.high_water_bar IS NOT NULL AND OLD.high_water_bar IS NOT NULL AND NEW.high_water_bar < OLD.high_water_bar BEGIN SELECT RAISE(ABORT, 'research_mte_state high_water_bar must be monotonic'); END`,
		// §TQ-LLM-GOV 2026-12-30：研究公开语料首见不可变账本（只记公开语料 hash/版本）。
		`CREATE TABLE IF NOT EXISTS research_llm_corpus_ledger (
			corpus_id TEXT PRIMARY KEY,
			first_seen_at TEXT NOT NULL,
			source_hash TEXT NOT NULL,
			source_snapshot_hash TEXT NOT NULL,
			model_id TEXT NOT NULL,
			prompt_hash TEXT NOT NULL,
			parser_version TEXT NOT NULL,
			deploy_day TEXT NOT NULL
		)`,
		`CREATE TRIGGER IF NOT EXISTS trg_llm_corpus_no_update BEFORE UPDATE ON research_llm_corpus_ledger BEGIN SELECT RAISE(ABORT, 'research_llm_corpus_ledger is immutable'); END`,
		`CREATE TRIGGER IF NOT EXISTS trg_llm_corpus_no_delete BEFORE DELETE ON research_llm_corpus_ledger BEGIN SELECT RAISE(ABORT, 'research_llm_corpus_ledger is immutable'); END`,
		// §TQ-RISKMODEL 2026-12-30：账号级组合联合风险只读日报（缺样本 SQL NULL，不写 0）。
		`CREATE TABLE IF NOT EXISTS portfolio_risk_daily (
			trade_date TEXT NOT NULL,
			user_id TEXT NOT NULL,
			pred_vol REAL,
			pred_te REAL,
			cvar95 REAL,
			scenario_loss_2024_2 REAL,
			scenario_loss_2026_7 REAL,
			scenario_loss_2024_8_5 REAL,
			nonlinear_size_exposure REAL,
			liquidity_exposure REAL,
			samples INTEGER,
			generated_at TEXT NOT NULL,
			input_hash TEXT NOT NULL,
			PRIMARY KEY (trade_date, user_id)
		)`,
		// §CANONICAL-FILL-REPLAY 2026-12-31：append-only 持仓回放起点 checkpoint。
		`CREATE TABLE IF NOT EXISTS position_replay_checkpoints (
			checkpoint_id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL,
			code TEXT NOT NULL,
			qty INTEGER NOT NULL,
			cost_amount REAL NOT NULL,
			as_of TEXT NOT NULL,
			broker_source TEXT NOT NULL,
			account_ref TEXT NOT NULL,
			trade_watermark TEXT NOT NULL DEFAULT '',
			coverage_start TEXT NOT NULL DEFAULT '',
			coverage_end TEXT NOT NULL DEFAULT '',
			source_hash TEXT NOT NULL DEFAULT '',
			operator TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'active'
		)`,
	}
	for _, s := range stmts {
		if _, err := d.db.Exec(s); err != nil {
			return fmt.Errorf("store migrate: %w\n%s", err, s)
		}
	}
	// 旧库增量迁移：为已存在的表补新列（幂等）。
	// （Incremental migration: add new columns to tables created by older schema versions.）
	for _, mig := range []struct{ table, column, ddl string }{
		// §P2-F（2026-10-06 修复批 波 5）：日线来源列。已建库必须补列（新库由 CREATE 语句带上），
		// 默认 NULL＝"本列落地前的老行"，与 baostock/tushare 主链路**不混同**：主链路写入时
		// 会显式带值（见 cmd/dataload 的 dailySourceOf），所以 NULL 只有一种含义＝世代未知。
		{"daily", "source", "ALTER TABLE daily ADD COLUMN source TEXT"},
		// WQ4 / §493：可复算向量工件引用（append-only 试验账本的新列；旧行空串=未附工件）。
		{"research_trial_results", "artifact_ref", "ALTER TABLE research_trial_results ADD COLUMN artifact_ref TEXT NOT NULL DEFAULT ''"},
		{"daily_basic", "pcf_ttm", "ALTER TABLE daily_basic ADD COLUMN pcf_ttm REAL"},
		{"daily_basic", "is_st", "ALTER TABLE daily_basic ADD COLUMN is_st INTEGER"},
		// 阶段3.4 战法库回测：done 任务的汇总报告文本（胜率/盈亏比等，前端直接展示）
		{"backtest_jobs", "result_text", "ALTER TABLE backtest_jobs ADD COLUMN result_text TEXT DEFAULT ''"},
		// §P2 过程数据：扫参排名行的胜/负/平均盈亏明细（详情展开展示）
		{"optimization_results", "win", "ALTER TABLE optimization_results ADD COLUMN win INTEGER DEFAULT 0"},
		{"optimization_results", "loss", "ALTER TABLE optimization_results ADD COLUMN loss INTEGER DEFAULT 0"},
		{"optimization_results", "avg_win_pct", "ALTER TABLE optimization_results ADD COLUMN avg_win_pct REAL DEFAULT 0"},
		{"optimization_results", "avg_loss_pct", "ALTER TABLE optimization_results ADD COLUMN avg_loss_pct REAL DEFAULT 0"},
		{"optimization_results", "expectancy", "ALTER TABLE optimization_results ADD COLUMN expectancy REAL DEFAULT 0"},
		{"optimization_results", "stop_loss", "ALTER TABLE optimization_results ADD COLUMN stop_loss REAL DEFAULT 0"},
		// §D 热力网格：每战法冠军行携带 止盈×止损 最优期望压缩网格（JSON，前端渲染用）
		{"optimization_results", "grid_json", "ALTER TABLE optimization_results ADD COLUMN grid_json TEXT DEFAULT ''"},
		// §GAP1.10 实盘账本多租户：持仓行归属账号（网关回报 user_id 写入；空串=遗留全局行，所有人可见）
		{"real_positions", "user_id", "ALTER TABLE real_positions ADD COLUMN user_id TEXT DEFAULT ''"},
		// §W2-10 委托/成交流水补租户列：回报写入时打归属账号；存量行空串=遗留全局，读侧兼容
		{"orders", "user_id", "ALTER TABLE orders ADD COLUMN user_id TEXT DEFAULT ''"},
		// §DYN-T（批7/W8-A）存量库补日内回转腿标记列（幂等加列，默认 0=战略单）。
		{"orders", "intraday_t", "ALTER TABLE orders ADD COLUMN intraday_t INTEGER DEFAULT 0"},
		// §DYN-T（批8补齐）持仓行的锚点来源：进集中补列清单而不是只靠写路径的惰性 DDL——
		// 读侧（卖出裁决、T 资格闸门、只读接口）在任何一次 Open 之后都可能立刻被调用，
		// 而"先写一次成交才有列"会让老库上第一次读直接报 no such column。
		{"real_positions", "anchor_source", "ALTER TABLE real_positions ADD COLUMN anchor_source TEXT NOT NULL DEFAULT ''"},
		{"fills", "user_id", "ALTER TABLE fills ADD COLUMN user_id TEXT DEFAULT ''"},
		// §GAP 二.3#5 回测断点缓存规则指纹：改参后旧缓存自动失效
		{"backtest_event_results", "rule_fp", "ALTER TABLE backtest_event_results ADD COLUMN rule_fp TEXT DEFAULT ''"},
		// §GAP4.5 寻优排名风险调整指标：夏普/最大回撤/年化/卡玛
		{"optimization_results", "sharpe", "ALTER TABLE optimization_results ADD COLUMN sharpe REAL DEFAULT 0"},
		{"optimization_results", "max_drawdown_pct", "ALTER TABLE optimization_results ADD COLUMN max_drawdown_pct REAL DEFAULT 0"},
		{"optimization_results", "annual_return_pct", "ALTER TABLE optimization_results ADD COLUMN annual_return_pct REAL DEFAULT 0"},
		{"optimization_results", "calmar", "ALTER TABLE optimization_results ADD COLUMN calmar REAL DEFAULT 0"},
		// §Phase3 ATR 动态止损维：ATR×mult 作为动态止损距离（0 档=禁用、回退固定百分比止损）
		{"sweep_pool_configs", "atr_from", "ALTER TABLE sweep_pool_configs ADD COLUMN atr_from REAL DEFAULT 0"},
		{"sweep_pool_configs", "atr_to", "ALTER TABLE sweep_pool_configs ADD COLUMN atr_to REAL DEFAULT 0"},
		{"sweep_pool_configs", "atr_step", "ALTER TABLE sweep_pool_configs ADD COLUMN atr_step REAL DEFAULT 1"},
		// §Phase3 情绪相位分参回测：扫参排名行记录当日情绪阶段（无情绪数据为空串）
		{"optimization_results", "emotion_phase", "ALTER TABLE optimization_results ADD COLUMN emotion_phase TEXT DEFAULT ''"},
		// §2026-09-05 多轮发现/护栏分级：候选护栏档位 + 参数快照（精确复现审批时的战法）
		{"research_candidates", "guard", "ALTER TABLE research_candidates ADD COLUMN guard TEXT DEFAULT 'standard'"},
		{"research_candidates", "params", "ALTER TABLE research_candidates ADD COLUMN params TEXT DEFAULT ''"},
		// §0926E2E-12A 输入保真水印：候选由日K近似回放产出（尾盘门控结构性不可触发、交易分钟数
		// 本地口径），回放报告是审批依据——保真边界必须进数据结构而非只写在文档里。
		{"research_candidates", "fidelity", "ALTER TABLE research_candidates ADD COLUMN fidelity TEXT DEFAULT ''"},
		// §WS-A/WS-B 实盘账本扩充：
		//  fills 手续费/印花税/交割流水号（券商交割单三方对账 + 盈亏含成本口径）
		{"fills", "fee", "ALTER TABLE fills ADD COLUMN fee REAL DEFAULT 0"},
		{"fills", "stamp_tax", "ALTER TABLE fills ADD COLUMN stamp_tax REAL DEFAULT 0"},
		{"fills", "serial", "ALTER TABLE fills ADD COLUMN serial TEXT DEFAULT ''"},
		//  real_positions.buy_date：买入交易日（T+1 可卖量判定 + 日终对账关联）
		{"real_positions", "buy_date", "ALTER TABLE real_positions ADD COLUMN buy_date TEXT DEFAULT ''"},
		// §POSITION-LAYER B2（2026-12-02）资产类别列：默认 a_share，存量行零迁移（DEFAULT 生效）。
		// 幂等：`hasColumn` 先探列；不写 UPDATE 回填——DEFAULT 就是回填，写一遍只会锁全表。
		{"real_positions", "asset_class", "ALTER TABLE real_positions ADD COLUMN asset_class TEXT NOT NULL DEFAULT 'a_share'"},
		// §M4 券商成交编号列（成交回报最精确的身份锚；旧库回填为空串=未知）
		{"fills", "trade_id", "ALTER TABLE fills ADD COLUMN trade_id TEXT DEFAULT ''"},
		// §C2 VWAP 落库：先只加列，缺失保持 0/空，不伪造。
		{"orders", "market_vwap", "ALTER TABLE orders ADD COLUMN market_vwap REAL DEFAULT 0"},
		{"orders", "vwap_source", "ALTER TABLE orders ADD COLUMN vwap_source TEXT DEFAULT ''"},
		{"orders", "vwap_as_of", "ALTER TABLE orders ADD COLUMN vwap_as_of TEXT DEFAULT ''"},
		{"orders", "signal_vwap_premium_pct", "ALTER TABLE orders ADD COLUMN signal_vwap_premium_pct REAL DEFAULT 0"},
		{"orders", "timeout_sec", "ALTER TABLE orders ADD COLUMN timeout_sec INTEGER DEFAULT 0"},
		// §SIGNAL-ATTRIBUTION（2026-12-03）：信号价与腿身份四列（老库幂等加列，默认 0/空=未知）。
		{"orders", "signal_price", "ALTER TABLE orders ADD COLUMN signal_price REAL DEFAULT 0"},
		{"orders", "signal_label", "ALTER TABLE orders ADD COLUMN signal_label TEXT DEFAULT ''"},
		{"orders", "signal_kind", "ALTER TABLE orders ADD COLUMN signal_kind TEXT DEFAULT ''"},
		{"orders", "signal_price_source", "ALTER TABLE orders ADD COLUMN signal_price_source TEXT DEFAULT ''"},
		{"fills", "signal_price", "ALTER TABLE fills ADD COLUMN signal_price REAL DEFAULT 0"},
		{"fills", "signal_label", "ALTER TABLE fills ADD COLUMN signal_label TEXT DEFAULT ''"},
		{"fills", "signal_kind", "ALTER TABLE fills ADD COLUMN signal_kind TEXT DEFAULT ''"},
		{"fills", "signal_price_source", "ALTER TABLE fills ADD COLUMN signal_price_source TEXT DEFAULT ''"},
		{"fills", "signal_remark", "ALTER TABLE fills ADD COLUMN signal_remark TEXT DEFAULT ''"},
		{"fills", "market_vwap", "ALTER TABLE fills ADD COLUMN market_vwap REAL DEFAULT 0"},
		{"fills", "fill_vwap_premium_pct", "ALTER TABLE fills ADD COLUMN fill_vwap_premium_pct REAL DEFAULT 0"},
		{"fills", "vwap_source", "ALTER TABLE fills ADD COLUMN vwap_source TEXT DEFAULT ''"},
		{"fills", "vwap_as_of", "ALTER TABLE fills ADD COLUMN vwap_as_of TEXT DEFAULT ''"},
		// §D1-LEVEL 2026-11-17（owner：D1 日更只记当天、不回填历史）：新闻级别
		// （个股/板块/宏观）随当日 D1 分落库，供 pregen 烘 news_propagation。
		// 旧行空串＝本列落地前的历史，不回填（D1 是日更新闻，过期即无意义）。
		{"d1_scores", "level", "ALTER TABLE d1_scores ADD COLUMN level TEXT NOT NULL DEFAULT ''"},
		// §NSHAPE-EVENT-QUANT 2026-12-24：D1 四态落库状态列（scored/pending）。
		// 旧行默认 scored，保证旧查询与向后兼容；追加列不破坏既有读取。
		{"d1_scores", "state", "ALTER TABLE d1_scores ADD COLUMN state TEXT NOT NULL DEFAULT 'scored'"},
		// §OPS-MATURITY ④（2026-12-11）：对账差异联动停单标记列。旧库补列，DEFAULT 0＝历史行
		// 都没触发过自动停单（本列落地前的行为确实是只告警）。
		{"settlement_diff", "auto_halted", "ALTER TABLE settlement_diff ADD COLUMN auto_halted INTEGER DEFAULT 0"},
		// §ADJ-HITHINK 2026-12-26：PIT 元数据与财务公告日来源。
		{"stocks", "list_date_source", "ALTER TABLE stocks ADD COLUMN list_date_source TEXT NOT NULL DEFAULT ''"},
		{"stocks", "delist_date_source", "ALTER TABLE stocks ADD COLUMN delist_date_source TEXT NOT NULL DEFAULT ''"},
		{"stocks", "updated_at", "ALTER TABLE stocks ADD COLUMN updated_at TEXT"},
		{"income", "ann_date", "ALTER TABLE income ADD COLUMN ann_date TEXT NOT NULL DEFAULT ''"},
		{"income", "ann_date_source", "ALTER TABLE income ADD COLUMN ann_date_source TEXT NOT NULL DEFAULT ''"},
		{"fina_indicator", "ann_date_source", "ALTER TABLE fina_indicator ADD COLUMN ann_date_source TEXT NOT NULL DEFAULT ''"},
		// §AUTO-ADJUDICATE 2026-12-26：候选 B4 证明列与自动/人工裁决审计列。
		{"research_candidates", "adj_basis", "ALTER TABLE research_candidates ADD COLUMN adj_basis TEXT NOT NULL DEFAULT ''"},
		{"research_candidates", "b4_data_version", "ALTER TABLE research_candidates ADD COLUMN b4_data_version TEXT NOT NULL DEFAULT ''"},
		{"research_candidates", "b4_audit_run_id", "ALTER TABLE research_candidates ADD COLUMN b4_audit_run_id TEXT NOT NULL DEFAULT ''"},
		{"research_candidates", "b4_status", "ALTER TABLE research_candidates ADD COLUMN b4_status TEXT NOT NULL DEFAULT ''"},
		{"research_candidates", "b4_bad_adj_stocks", "ALTER TABLE research_candidates ADD COLUMN b4_bad_adj_stocks INTEGER NOT NULL DEFAULT 0"},
		{"research_candidates", "b4_skipped_events_bad_adj", "ALTER TABLE research_candidates ADD COLUMN b4_skipped_events_bad_adj INTEGER NOT NULL DEFAULT 0"},
		{"research_candidates", "b4_horizon", "ALTER TABLE research_candidates ADD COLUMN b4_horizon INTEGER NOT NULL DEFAULT 0"},
		{"research_candidates", "b4_completed_at", "ALTER TABLE research_candidates ADD COLUMN b4_completed_at TEXT NOT NULL DEFAULT ''"},
		{"research_candidates", "rerun_batch_id", "ALTER TABLE research_candidates ADD COLUMN rerun_batch_id TEXT NOT NULL DEFAULT ''"},
		{"research_candidates", "decision_source", "ALTER TABLE research_candidates ADD COLUMN decision_source TEXT NOT NULL DEFAULT ''"},
		{"research_candidates", "manual_decided_at", "ALTER TABLE research_candidates ADD COLUMN manual_decided_at TEXT NOT NULL DEFAULT ''"},
		{"research_candidates", "auto_decision", "ALTER TABLE research_candidates ADD COLUMN auto_decision TEXT NOT NULL DEFAULT ''"},
		{"research_candidates", "auto_decision_reason", "ALTER TABLE research_candidates ADD COLUMN auto_decision_reason TEXT NOT NULL DEFAULT ''"},
		{"research_candidates", "auto_decided_at", "ALTER TABLE research_candidates ADD COLUMN auto_decided_at TEXT NOT NULL DEFAULT ''"},
		{"research_auto_decisions", "reason", "ALTER TABLE research_auto_decisions ADD COLUMN reason TEXT NOT NULL DEFAULT ''"},
		{"research_auto_decisions", "metric_kind", "ALTER TABLE research_auto_decisions ADD COLUMN metric_kind TEXT NOT NULL DEFAULT 'b4'"},
	} {
		if err := d.ensureColumn(mig.table, mig.column, mig.ddl); err != nil {
			return fmt.Errorf("store migrate add column: %w", err)
		}
	}
	// §FILL-AMEND（2026-09-23）人工勘误表 + 读取侧收敛视图 fills_effective。
	// 位置**必须**在上面的列补齐循环之后：视图定义引用 fills.trade_id，该列对旧库是 ALTER 补的，
	// 建视图早于补列会让 Open 直接失败、服务起不来。
	// English: human fill-amendment table + the fills_effective view every accounting reader
	// resolves side through; must run after the column backfill because the view references
	// fills.trade_id (added by ALTER on legacy DBs).
	if err := d.migrateFillAmendments(); err != nil {
		return err
	}
	// 一次性迁移：backtest_jobs → research_tasks（子系统统一改造，详见
	// docs/RESEARCH_TASK_QUEUE_PLAN.md §9）。仅当队列表为空且旧表有数据时执行，
	// 幂等安全：research_tasks 一旦有行（含新写入）绝不回填。
	// English: one-shot backtest_jobs → research_tasks migration; runs only when the queue table is
	// empty and legacy rows exist, so it can never clobber live queue data.
	if err := d.migrateBacktestJobsToTasks(); err != nil {
		return fmt.Errorf("store migrate backtest_jobs→research_tasks: %w", err)
	}
	// §失败重排队：requeue_seq 单调尾键列（旧库增量迁移，幂等）。
	// English: failure-requeue tail-key column, added to pre-existing DBs idempotently.
	if ok, err := d.hasColumn("research_tasks", "requeue_seq"); err == nil && !ok {
		if err := d.execAddColumn(`ALTER TABLE research_tasks ADD COLUMN requeue_seq INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("store migrate research_tasks.requeue_seq: %w", err)
		}
	}
	// §P1-11 失败重试计数上限列（旧库增量迁移，幂等）。
	// English: P1-11 failure retry counter column, added to pre-existing DBs idempotently.
	if ok, err := d.hasColumn("research_tasks", "retry_count"); err == nil && !ok {
		if err := d.execAddColumn(`ALTER TABLE research_tasks ADD COLUMN retry_count INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("store migrate research_tasks.retry_count: %w", err)
		}
	}
	// §QUEUE-REQUEUE（2026-10-12）累计回队次数列：与失败原因无关的总量闸读数（见 TotalRequeueLimit）。
	// 旧库增量迁移，幂等；默认 0＝历史任务从"本次起重新计数"，不会一上线就被旧账误挂起。
	// English: cause-independent lifetime requeue counter; idempotent ALTER, defaults to 0 so
	// pre-existing rows are never parked on sight right after the migration.
	if ok, err := d.hasColumn("research_tasks", "requeue_total"); err == nil && !ok {
		if err := d.execAddColumn(`ALTER TABLE research_tasks ADD COLUMN requeue_total INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("store migrate research_tasks.requeue_total: %w", err)
		}
	}
	// §NIGHTCAP（2026-10-14）单夜占用台账两列：night_day＝记账所属北京日、
	// night_used_min＝该夜已占用分钟数（见 research_tasks.go 的 AddTaskNightUsed）。
	// 旧库增量迁移，幂等；默认 ''/0＝历史任务本夜从零起算，不会一上线就被预算闸卡住。
	// English: per-night occupancy ledger columns, idempotent ALTER with neutral defaults.
	if ok, err := d.hasColumn("research_tasks", "night_day"); err == nil && !ok {
		if err := d.execAddColumn(`ALTER TABLE research_tasks ADD COLUMN night_day TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("store migrate research_tasks.night_day: %w", err)
		}
	}
	if ok, err := d.hasColumn("research_tasks", "night_used_min"); err == nil && !ok {
		if err := d.execAddColumn(`ALTER TABLE research_tasks ADD COLUMN night_used_min INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("store migrate research_tasks.night_used_min: %w", err)
		}
	}
	// §NIGHTCAP（2026-10-14）顺延闸两列：unfinished_streak＝连续没跑完次数（达
	// DeferralStreakLimit 即顺延）、defer_day＝顺延目标日（晚于今日的行不出队——
	// 这是真正让出队首的那把闸，见 DequeueHighestTask 注释）。旧库增量迁移，幂等。
	// English: yield-gate columns — the consecutive non-completion streak and the deferral
	// target day; idempotent ALTER with neutral defaults.
	if ok, err := d.hasColumn("research_tasks", "unfinished_streak"); err == nil && !ok {
		if err := d.execAddColumn(`ALTER TABLE research_tasks ADD COLUMN unfinished_streak INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("store migrate research_tasks.unfinished_streak: %w", err)
		}
	}
	if ok, err := d.hasColumn("research_tasks", "defer_day"); err == nil && !ok {
		if err := d.execAddColumn(`ALTER TABLE research_tasks ADD COLUMN defer_day TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("store migrate research_tasks.defer_day: %w", err)
		}
	}
	// §M14 同因连败熔断（2026-09-22）：fail_fp=最近一次失败指纹（error 前 200 字），
	// fail_streak=同指纹连败计数（换因即从 1 重计，成功/人工 Requeue 清零）。旧库增量迁移，幂等。
	// English: M14 same-cause breaker columns — last error fingerprint and its consecutive-failure
	// streak; added to pre-existing DBs idempotently.
	if ok, err := d.hasColumn("research_tasks", "fail_fp"); err == nil && !ok {
		if err := d.execAddColumn(`ALTER TABLE research_tasks ADD COLUMN fail_fp TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("store migrate research_tasks.fail_fp: %w", err)
		}
	}
	if ok, err := d.hasColumn("research_tasks", "fail_streak"); err == nil && !ok {
		if err := d.execAddColumn(`ALTER TABLE research_tasks ADD COLUMN fail_streak INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("store migrate research_tasks.fail_streak: %w", err)
		}
	}
	// §P0-1 real_positions 主键迁移为 (ts_code, user_id)：旧库单主键重建。
	// English: P0-1 migrate real_positions primary key to (ts_code, user_id) for multi-tenant isolation.
	if err := d.migrateRealPositionsPK(); err != nil {
		return fmt.Errorf("store migrate real_positions pk: %w", err)
	}
	// §P0-2 orders.signal_id 唯一约束迁移为 (user_id, signal_id)：旧库单唯一索引重建。
	// English: P0-2 migrate orders signal_id uniqueness to (user_id, signal_id).
	if err := d.migrateOrdersSignalUnique(); err != nil {
		return fmt.Errorf("store migrate orders signal unique: %w", err)
	}
	// §ADJ-BASIS（2026-09-23）backtest_event_results 主键加复权口径位：旧库四列重建。
	// 本迁移**刻意不把 Open 变成硬失败**——守卫中止时只置降级标志 + ERROR 日志，交易路径
	// 不受影响（详见 migrateBacktestEventResultsAdjBasis 的注释）。
	// English: rebuild the event-result PK with the adjustment-basis column; an aborted rebuild
	// degrades (loud log + readers/writers fail toward recomputation) rather than failing Open.
	if err := d.migrateBacktestEventResultsAdjBasis(); err != nil {
		log.Printf("[store] ERROR §ADJ-BASIS backtest_event_results 口径位主键重建异常（本库回测缓存按保守路径处理：读恒未命中、写拒绝）: %v", err)
		d.markEventBasisDegraded("重建异常: " + err.Error())
	}
	// §M4（2026-09-22 PM 批）fills 判重键升级：成交编号优先、无编号退回复合键。
	// 旧复合唯一索引 (order_id,traded_at,price,qty) 把"同委托同秒同价同量的两笔真实部成"
	// 也判成重放——第二笔直接被唯一约束拒绝（回报 500 → 网关 outbox 无限重推 → 死信），
	// 券商侧两笔的 trade_id 本来就不同。现拆成两段部分索引：
	//   ① trade_id 非空 → 按 trade_id 唯一（券商成交编号是权威身份锚）；
	//   ② trade_id 为空（旧行/交割单回灌）→ 沿用复合键唯一。
	// 先建新索引再删旧索引：新索引建失败时旧保护仍在，不会留下无幂等保护的窗口。
	// English: §M4 — split the fills replay key: broker trade_id wins when present, the old
	// composite key only guards rows without one. Build before drop, so protection never lapses.
	if ok, err := d.hasColumn("fills", "trade_id"); err != nil {
		return err
	} else if ok {
		for _, s := range []string{
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_fills_trade ON fills(trade_id) WHERE trade_id <> ''`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_fills_idem_notid ON fills(order_id, traded_at, price, qty) WHERE trade_id = '' OR trade_id IS NULL`,
			`DROP INDEX IF EXISTS idx_fills_idem`,
		} {
			if _, err := d.db.Exec(s); err != nil {
				return fmt.Errorf("store migrate fills trade_id index: %w\n%s", err, s)
			}
		}
	}
	// A3-6（2026-12-02）：复合判重键加 user_id——两个券商账号的委托号相同时，
	// 成交不能被对面的账号吞掉。先按"同账号同键只留最早一笔"去重，再建带 uid 的新索引，
	// 成功后才删旧索引；任一步失败都保留旧幂等保护。此迁移不可逆，由收盘窗口单独执行。
	for _, s := range []string{
		`DELETE FROM fills WHERE (trade_id = '' OR trade_id IS NULL) AND id NOT IN (
			SELECT MIN(id) FROM fills WHERE trade_id = '' OR trade_id IS NULL
			GROUP BY user_id, order_id, traded_at, price, qty)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_fills_idem_notid_v2 ON fills(user_id, order_id, traded_at, price, qty) WHERE trade_id = '' OR trade_id IS NULL`,
		`DROP INDEX IF EXISTS idx_fills_idem_notid`,
	} {
		if _, err := d.db.Exec(s); err != nil {
			return fmt.Errorf("store migrate fills user_id index: %w\n%s", err, s)
		}
	}
	return nil
}

// tableColumnNames 返回表的列名（PRAGMA table_info 顺序，即建表/补列顺序）。
//
// 为什么需要显式列名：`INSERT ... SELECT *` 只在两张表列面**逐位相同**时成立，
// 而 real_positions 的列是历史上一条条 ALTER 补出来的、归档表是某一天的列面快照——
// 两者迟早不同步。显式列名让搬运与顺序无关，缺列由 alignTableColumns 提前补上。
func (d *DB) tableColumnNames(table string) ([]string, error) {
	rows, err := d.db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// alignTableColumns 把 src 表有、dst 表没有的列按 src 的定义补到 dst（幂等）。
//
// 用途只有一个：real_positions_global_archive 这类"某天列面快照"的表，在主表后续补列后
// 必须跟上，否则归档搬运会以列数不齐失败（老库装不上新版本）。补列只加不改：
// 已存在的列一律不碰（归档是审计留痕，绝不重写历史值）。
// 类型与默认值取自 src 的 PRAGMA 定义；NOT NULL 只在 src 该列带默认值时随附——
// 无默认值的 NOT NULL 列在有数据的表上 ALTER 会直接失败，归档表允许它可空。
func (d *DB) alignTableColumns(src, dst string) error {
	srcDefs, err := d.tableColumnDefs(src)
	if err != nil {
		return err
	}
	has, err := d.tableColumnNames(dst)
	if err != nil {
		return err
	}
	present := make(map[string]bool, len(has))
	for _, c := range has {
		present[c] = true
	}
	for _, c := range srcDefs {
		if present[c.name] {
			continue
		}
		def := "ALTER TABLE " + dst + " ADD COLUMN " + c.name
		if c.ctype != "" {
			def += " " + c.ctype
		}
		if c.notnull && c.dflt != "" {
			def += " NOT NULL DEFAULT " + c.dflt
		}
		if _, err := d.db.Exec(def); err != nil {
			return fmt.Errorf("store migrate %s add %s: %w", dst, c.name, err)
		}
	}
	return nil
}

// tableColumnDef columnDef 见 tableColumnDefs。
type columnDef struct {
	name    string
	ctype   string
	notnull bool
	dflt    string // PRAGMA 原样默认值表达式（含引号）；空 = 无默认
}

// tableColumnDefs 读表列定义（PRAGMA table_info）。
func (d *DB) tableColumnDefs(table string) ([]columnDef, error) {
	rows, err := d.db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []columnDef
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		def := ""
		if dflt != nil {
			def = fmt.Sprint(dflt)
		}
		out = append(out, columnDef{name: name, ctype: ctype, notnull: notnull != 0, dflt: def})
	}
	return out, rows.Err()
}

// tableExists 判断表是否存在（sqlite_master 读；用于"表可能还没建"的补列分支——
// PRAGMA table_info 对不存在的表返回 0 行而不报错，直接 ALTER 会以 no such table 失败）。
func (d *DB) tableExists(table string) (bool, error) {
	var n int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// TableExists 是 tableExists 的只读导出腿（WQ4 / §493）：
// 供事件回测检查历史行业映射表是否已落位，缺表一律判 degraded/unavailable。
func (d *DB) TableExists(table string) (bool, error) {
	return d.tableExists(table)
}

// isDuplicateColumnErr 判断 SQLite ALTER 是否因列已存在而失败。
// §ADJ-OPS 生产复盘（2026-12-26）：quant 与 quant-research 重启时同时 Open 同一个
// trading.db；两进程都在 hasColumn 看到新列缺失后各自 ALTER，后执行者拿到
// `duplicate column name`，导致 quant 整个研究库接入失败（/readyz db=false）。
func isDuplicateColumnErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "duplicate column")
}

// execAddColumn 执行补列 DDL，并把并发迁移产生的 duplicate column 视为幂等成功。
func (d *DB) execAddColumn(ddl string) error {
	if _, err := d.db.Exec(ddl); err != nil {
		if isDuplicateColumnErr(err) {
			return nil
		}
		return err
	}
	return nil
}

// ensureColumn 幂等补列：先探列，缺失才 ALTER；并发失败按列已补齐收口。
func (d *DB) ensureColumn(table, column, ddl string) error {
	has, err := d.hasColumn(table, column)
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	return d.execAddColumn(ddl)
}

// hasColumn 判断表是否已含某列（用于旧库增量迁移幂等）。
// （hasColumn reports whether a table already has a column, for idempotent migration.）
func (d *DB) hasColumn(table, column string) (bool, error) {
	// 通过 PRAGMA table_info 查询列定义，逐列比对列名。
	rows, err := d.db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

// tableHasPKColumns 返回指定表当前主键包含的列名（按 PRAGMA table_info 的 pk 顺序）。
// 表不存在或无法解析时返回空切片与 nil 错误。
// English: returns the columns that make up the current primary key of the given table.
func (d *DB) tableHasPKColumns(table string) ([]string, error) {
	rows, err := d.db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// colInfo 表列信息：列名 + 是否主键。
	type colInfo struct {
		name string
		pk   int
	}
	// 遍历 PRAGMA table_info 行：记录每列的列名与主键序号（pk>0 表示复合主键成员）。
	var infos []colInfo
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		infos = append(infos, colInfo{name: name, pk: pk})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 取主键序号最大值；无主键时返回 nil。
	maxPK := 0
	for _, info := range infos {
		if info.pk > maxPK {
			maxPK = info.pk
		}
	}
	if maxPK == 0 {
		return nil, nil
	}
	// 按主键序号 1..maxPK 依次找列名，得到复合主键列的有序列表。
	cols := make([]string, 0, maxPK)
	for i := 1; i <= maxPK; i++ {
		for _, info := range infos {
			if info.pk == i {
				cols = append(cols, info.name)
				break
			}
		}
	}
	return cols, nil
}

// indexKeyColumns 返回指定索引中 key=1 的列名（使用 PRAGMA index_xinfo，兼容 modernc.org/sqlite
// 下 index_info 的 name/cid 为空的问题）。
func (d *DB) indexKeyColumns(indexName string) ([]string, error) {
	rows, err := d.db.Query("PRAGMA index_xinfo(" + indexName + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var names []string
	// 逐行读取索引键信息；key=1 的列即索引键成员，取其 name（name 为空时跳过）。
	for rows.Next() {
		dest := make([]any, len(cols))
		for i := range dest {
			dest[i] = new(any)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		// 按列名取值的辅助闭包（兼容 index_xinfo 顺序与缺失列）。
		get := func(key string) any {
			for i, c := range cols {
				if c == key {
					return *(dest[i].(*any))
				}
			}
			return nil
		}
		key, _ := get("key").(int64)
		if key != 1 {
			continue
		}
		if v, ok := get("name").(string); ok && v != "" {
			names = append(names, v)
		}
	}
	return names, rows.Err()
}

// tableHasUniqueIndex 判断表是否存在仅由给定单列组成的唯一索引/约束。
// English: reports whether the table has a unique index/constraint consisting solely of the given single column.
func (d *DB) tableHasUniqueIndex(table, column string) (bool, error) {
	idxRows, err := d.db.Query("PRAGMA index_list(" + table + ")")
	if err != nil {
		return false, err
	}
	defer idxRows.Close()
	// 遍历所有索引：unique=1 且键恰好等于指定单列 → 判定命中。
	for idxRows.Next() {
		cols, err := idxRows.Columns()
		if err != nil {
			return false, err
		}
		dest := make([]any, len(cols))
		for i := range dest {
			dest[i] = new(any)
		}
		if err := idxRows.Scan(dest...); err != nil {
			return false, err
		}
		// 兼容性取值：string 原样，int64 的 1 归一为 "1"。
		get := func(key string) string {
			for i, c := range cols {
				if c == key {
					switch v := (*(dest[i].(*any))).(type) {
					case string:
						return v
					case int64:
						if v == 1 {
							return "1"
						}
						return "0"
					}
				}
			}
			return ""
		}
		if get("unique") != "1" {
			continue
		}
		name := get("name")
		if name == "" {
			continue
		}
		// 取该唯一索引的键列，验证是否单列且为目标列。
		colNames, err := d.indexKeyColumns(name)
		if err != nil {
			return false, err
		}
		if len(colNames) == 1 && colNames[0] == column {
			return true, nil
		}
	}
	return false, idxRows.Err()
}

// migrateRealPositionsPK 把 real_positions 主键从单 ts_code 重建为 (ts_code, user_id)。
// 幂等：已符合目标结构时不操作。
// English: rebuilds real_positions primary key from single ts_code to (ts_code, user_id).
func (d *DB) migrateRealPositionsPK() error {
	cols, err := d.tableHasPKColumns("real_positions")
	if err != nil {
		return err
	}
	if len(cols) == 2 && cols[0] == "ts_code" && cols[1] == "user_id" {
		return nil // 已迁移
	}
	if len(cols) == 1 && cols[0] == "ts_code" {
		log.Printf("[store] migrate real_positions PK: (ts_code) -> (ts_code, user_id)")
		// 重建表：旧数据整体搬运（user_id 缺省补空串），主键升级为 (ts_code, user_id)。
		_, err := d.db.Exec(`
			CREATE TABLE real_positions_new (
				ts_code TEXT NOT NULL,
				name TEXT DEFAULT '',
				qty INTEGER NOT NULL DEFAULT 0,
				cost_price REAL NOT NULL DEFAULT 0,
				amount REAL NOT NULL DEFAULT 0,
				highest_price REAL NOT NULL DEFAULT 0,
				strategy TEXT DEFAULT '',
				signal_id TEXT DEFAULT '',
				updated_at TEXT NOT NULL,
				user_id TEXT DEFAULT '',
				PRIMARY KEY (ts_code, user_id)
			);
			INSERT OR REPLACE INTO real_positions_new
				(ts_code, name, qty, cost_price, amount, highest_price, strategy, signal_id, updated_at, user_id)
			SELECT ts_code, name, qty, cost_price, amount, highest_price, strategy, signal_id, updated_at, COALESCE(user_id, '')
			FROM real_positions;
			DROP TABLE real_positions;
			ALTER TABLE real_positions_new RENAME TO real_positions;
		`)
		return err
	}
	return nil
}

// migrateOrdersSignalUnique 把 orders.signal_id 单唯一索引重建为 (user_id, signal_id)。
// 幂等：已符合目标结构时不操作。
// English: rebuilds orders uniqueness from single signal_id to (user_id, signal_id).
func (d *DB) migrateOrdersSignalUnique() error {
	has, err := d.tableHasUniqueIndex("orders", "signal_id")
	if err != nil {
		return err
	}
	if !has {
		// 已无单 signal_id 唯一索引，再检查是否有 (user_id, signal_id) 即可
		idxRows, err := d.db.Query("PRAGMA index_list(orders)")
		if err != nil {
			return err
		}
		defer idxRows.Close()
		// 遍历 orders 全部索引：确认 (user_id, signal_id) 唯一键已存在则迁移完成。
		for idxRows.Next() {
			idxCols, err := idxRows.Columns()
			if err != nil {
				return err
			}
			dest := make([]any, len(idxCols))
			for i := range dest {
				dest[i] = new(any)
			}
			if err := idxRows.Scan(dest...); err != nil {
				return err
			}
			// 按列名取值（仅处理 string 类型字段）。
			get := func(key string) string {
				for i, c := range idxCols {
					if c == key {
						if v, ok := (*(dest[i].(*any))).(string); ok {
							return v
						}
					}
				}
				return ""
			}
			if get("unique") != "1" {
				continue
			}
			name := get("name")
			if name == "" {
				continue
			}
			cols, err := d.indexKeyColumns(name)
			if err != nil {
				return err
			}
			if len(cols) == 2 && cols[0] == "user_id" && cols[1] == "signal_id" {
				return nil
			}
		}
		return nil
	}
	log.Printf("[store] migrate orders unique: signal_id -> (user_id, signal_id)")
	// 重建 orders 表：旧数据整体搬运，唯一键升级为 (user_id, signal_id)。
	_, err = d.db.Exec(`
		CREATE TABLE orders_new (
			order_id TEXT PRIMARY KEY,
			signal_id TEXT NOT NULL,
			code TEXT NOT NULL,
			side TEXT NOT NULL,
			status TEXT NOT NULL,
			price REAL,
			qty INTEGER NOT NULL,
			created_at TEXT NOT NULL,
			user_id TEXT DEFAULT '',
			-- §C2 重建时保留 VWAP 列，否则 P0-2 迁移会把已补的列丢掉。
			market_vwap REAL DEFAULT 0,
			vwap_source TEXT DEFAULT '',
			vwap_as_of TEXT DEFAULT '',
			signal_vwap_premium_pct REAL DEFAULT 0,
			timeout_sec INTEGER DEFAULT 0,
			-- §DYN-T：重建必须带上 intraday_t，否则 P0-2 迁移会把刚补的 T 腿标记清掉
			-- （同一件事 VWAP 四列已经踩过一次，注释就在上面几行）。
			intraday_t INTEGER DEFAULT 0,
			-- §SIGNAL-ATTRIBUTION（2026-12-03）：重建同样必须带这四列，否则老库跑完唯一键
			-- 迁移就把信号价/腿身份丢了（VWAP 与 intraday_t 各踩过一次，这里是第三次提醒）。
			signal_price REAL DEFAULT 0,
			signal_label TEXT DEFAULT '',
			signal_kind TEXT DEFAULT '',
			signal_price_source TEXT DEFAULT '',
			UNIQUE (user_id, signal_id)
		);
		INSERT OR REPLACE INTO orders_new
			(order_id, signal_id, code, side, status, price, qty, created_at, user_id,
			 market_vwap, vwap_source, vwap_as_of, signal_vwap_premium_pct, timeout_sec, intraday_t,
			 signal_price, signal_label, signal_kind, signal_price_source)
		SELECT order_id, signal_id, code, side, status, price, qty, created_at, COALESCE(user_id, ''),
			COALESCE(market_vwap,0), COALESCE(vwap_source,''), COALESCE(vwap_as_of,''), COALESCE(signal_vwap_premium_pct,0),
			COALESCE(timeout_sec,0), COALESCE(intraday_t,0),
			COALESCE(signal_price,0), COALESCE(signal_label,''), COALESCE(signal_kind,''), COALESCE(signal_price_source,'')
		FROM orders;
		DROP TABLE orders;
		ALTER TABLE orders_new RENAME TO orders;
	`)
	return err
}

// eventResultsPKTarget / eventResultsPKLegacy backtest_event_results 的目标 / 待迁移主键列序。
var (
	eventResultsPKTarget = []string{"candidate_id", "event_date", "industry", "adj_basis"}
	eventResultsPKLegacy = []string{"candidate_id", "event_date", "industry"}
)

// pkColumnsEqual 主键列序逐位比对（顺序即语义，ON CONFLICT 目标按列序匹配）。
func pkColumnsEqual(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if !strings.EqualFold(got[i], want[i]) {
			return false
		}
	}
	return true
}

// markEventBasisDegraded 置降级标志并打 ERROR（幂等：只打第一次，重复调用只留首条日志）。
// 由 migrate() 在 Open 返回前调用，故读取侧无需加锁（发布发生在任何并发使用之前）。
// English: flags the degraded mode once with a loud ERROR log; written before Open returns.
func (d *DB) markEventBasisDegraded(reason string) {
	if d.eventBasisAborted {
		return
	}
	d.eventBasisAborted = true
	d.eventBasisReason = reason
	log.Printf("[store] ERROR §ADJ-BASIS backtest_event_results 复权口径位主键未生效（%s）："+
		"原表保持未迁移形态、不删任何行；本进程回测断点缓存转入保守模式——读恒判未命中、写直接拒绝，"+
		"整轮重算而不是把改前旧行当新结果。请人工核对该表后重启服务。", reason)
}

// EventBasisDegraded 报告本库 backtest_event_results 是否处于「口径位主键未生效」的保守模式。
// English: reports whether event-result caching is in the degraded (basis-PK not in place) mode.
func (d *DB) EventBasisDegraded() bool { return d.eventBasisAborted }

// migrateBacktestEventResultsAdjBasis 把 backtest_event_results 主键从
// (candidate_id, event_date, industry) 重建为 (candidate_id, event_date, industry, adj_basis)。
// 幂等：已符合目标结构时不操作。
//
// 为什么必须重建表而不是加列（§ADJ-BASIS，2026-09-23）：adj_basis 只有**进主键**，才能同时做到
// 「改前旧行原样留着当证据」和「同一三元组在当前口径下另起一行」。实测：只 ALTER 加列 + 建四列
// UNIQUE 索引时，旧三元组上的表级 PRIMARY KEY 仍然拦新口径行，插入报
// `UNIQUE constraint failed: backtest_event_results.candidate_id, event_date, industry (1555)`。
// SQLite 不支持改主键，因此照本仓既有重建迁移（migrateRealPositionsPK /
// migrateOrdersSignalUnique）的形态走：建 *_new → 整表搬运 → drop 旧表 → 改名回来，
// 且额外套一层事务（本迁移会 drop 表，中途失败必须能回到原样）。
//
// 行数守恒守卫（任一条不满足 → ROLLBACK 中止，旧表原封不动，只置降级标志 + ERROR 日志）：
//  1. 预检：按投影键（四列，NULL 先归一空串）去重后的行数必须等于 COUNT(*)——不相等说明搬运
//     会把多行塌成一行（旧库被手工改过 / 键列含 NULL 互相撞键），删证据不可接受；
//  2. 搬运用普通 INSERT（**不是** INSERT OR REPLACE）且新表键列 NOT NULL：任何塌行或 NULL 键
//     都直接撞约束中止；
//  3. 复检：事务内比对新旧两表——总 COUNT(*) 相等，且按**旧三元组**分组的
//     (行数, result_json 字节合计) 摘要双向 EXCEPT 为空。既证「一行不丢」也证「没一行被改」，
//     含 adj_basis 值逐行核对（旧行必须全为空串）。
//
// 旧行一律带空串 adj_basis 过表：空串就是「改前证据行」哨兵，永不参与当前口径的读取（见
// backtest_jobs.go 读写侧与 emotion_matrix.go）。
//
// English: rebuilds the event-result primary key to carry the adjustment-basis column. Adding a
// column plus a 4-column UNIQUE index is provably not enough — the table-level PRIMARY KEY on the
// old triple still rejects a new-basis row for an existing triple (SQLite error 1555). Following
// this repo's other rebuild migrations we create *_new, copy, drop and rename, wrapped in a
// transaction, and carry every pre-basis row over with an empty adj_basis (the sentinel readers
// never surface). Three count-conservation guards abort the whole thing and leave the original
// table untouched; an abort degrades caching (recompute, never reuse) instead of failing Open.
func (d *DB) migrateBacktestEventResultsAdjBasis() error {
	cols, err := d.tableHasPKColumns("backtest_event_results")
	if err != nil {
		return err
	}
	if pkColumnsEqual(cols, eventResultsPKTarget) {
		return nil // 已迁移（新建库建表语句本身就是目标形态）→ 幂等空转
	}
	if !pkColumnsEqual(cols, eventResultsPKLegacy) {
		d.markEventBasisDegraded(fmt.Sprintf("主键形态非预期 (%s)，拒绝重建", strings.Join(cols, ",")))
		return nil
	}
	// 旧库可能已被"只加列"的实验改过（列在，键不在）：有则原样带值搬，无则统一回填 ''。
	hasBasisCol, err := d.hasColumn("backtest_event_results", "adj_basis")
	if err != nil {
		return err
	}
	basisSel := "''"
	if hasBasisCol {
		basisSel = "COALESCE(adj_basis, '')"
	}
	log.Printf("[store] migrate backtest_event_results PK: (candidate_id, event_date, industry) -> " +
		"(candidate_id, event_date, industry, adj_basis)，旧行 adj_basis 回填 ''（改前证据行）")

	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // commit 之后是 no-op：任何守卫失败都回到原样

	// 守卫 1（预检）：投影键去重数 == 总行数，否则搬运必塌行。
	// GROUP BY 把 NULL 归入同一组，与复制语句里 COALESCE(adj_basis,'') 的归一口径一致。
	var total, distinct int
	if err := tx.QueryRow(`SELECT
			(SELECT COUNT(*) FROM backtest_event_results),
			(SELECT COUNT(*) FROM (SELECT 1 FROM backtest_event_results
				GROUP BY candidate_id, event_date, industry, `+basisSel+`))`).Scan(&total, &distinct); err != nil {
		return fmt.Errorf("行数预检失败: %w", err)
	}
	if total != distinct {
		return fmt.Errorf("行数守恒预检不通过：COUNT(*)=%d 但投影键去重后=%d（搬运会把 %d 行塌成一行），中止迁移、旧表不动",
			total, distinct, total-distinct)
	}
	if _, err := tx.Exec(`DROP TABLE IF EXISTS backtest_event_results_new`); err != nil {
		return err
	}
	if _, err := tx.Exec(`CREATE TABLE backtest_event_results_new (
		candidate_id INTEGER NOT NULL,
		event_date TEXT NOT NULL,
		industry TEXT NOT NULL,
		adj_basis TEXT NOT NULL DEFAULT '',
		result_json TEXT NOT NULL,
		rule_fp TEXT DEFAULT '',
		PRIMARY KEY (candidate_id, event_date, industry, adj_basis)
	)`); err != nil {
		return err
	}
	// 守卫 2：普通 INSERT + NOT NULL 键列——塌行/NULL 键在这里撞约束。
	if _, err := tx.Exec(`INSERT INTO backtest_event_results_new
			(candidate_id, event_date, industry, adj_basis, result_json, rule_fp)
		SELECT candidate_id, event_date, industry, ` + basisSel + `, result_json, COALESCE(rule_fp, '')
		FROM backtest_event_results`); err != nil {
		return fmt.Errorf("整表搬运失败（守卫：禁止塌行/NULL 键）: %w", err)
	}
	// 守卫 3（复检）：总行数相等 + 按旧三元组分组的 (行数, json 字节合计) 摘要双向一致。
	var newTotal int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM backtest_event_results_new`).Scan(&newTotal); err != nil {
		return err
	}
	if newTotal != total {
		return fmt.Errorf("行数守恒复检不通过：迁移前 %d 行，搬运后 %d 行，中止迁移、旧表不动", total, newTotal)
	}
	// 逐组摘要：行数 + result_json 字节合计（LENGTH 对 NULL 返回 NULL，故 COALESCE 成 -1 让
	// 「整组内容丢失」与「行数为 0」这两种异常都能显形）。两个方向各一次 EXCEPT，
	// 合并计数必须为 0——既证明一行不丢，也证明没一行被改。
	const groupDigest = `SELECT candidate_id, event_date, industry, COUNT(*), COALESCE(SUM(LENGTH(result_json)),-1) FROM %s GROUP BY candidate_id, event_date, industry`
	var mismatch int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM (
			SELECT * FROM (` + fmt.Sprintf(groupDigest, "backtest_event_results") + `)
			EXCEPT
			SELECT * FROM (` + fmt.Sprintf(groupDigest, "backtest_event_results_new") + `)
			UNION ALL
			SELECT * FROM (` + fmt.Sprintf(groupDigest, "backtest_event_results_new") + `)
			EXCEPT
			SELECT * FROM (` + fmt.Sprintf(groupDigest, "backtest_event_results") + `)
		)`).Scan(&mismatch); err != nil {
		return fmt.Errorf("逐组摘要比对失败: %w", err)
	}
	if mismatch != 0 {
		return fmt.Errorf("行数守恒复检不通过：%d 组 (candidate_id,event_date,industry) 的行数/内容摘要在搬运前后不一致，中止迁移、旧表不动", mismatch)
	}
	// 三道守卫全过：换表（旧行已在新表里，adj_basis=''）。
	if _, err := tx.Exec(`DROP TABLE backtest_event_results`); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE backtest_event_results_new RENAME TO backtest_event_results`); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	log.Printf("[store] migrate backtest_event_results PK 完成：%d 行全部带 adj_basis='' 落新表（旧证据行不参与当前口径读取）", total)
	return nil
}
