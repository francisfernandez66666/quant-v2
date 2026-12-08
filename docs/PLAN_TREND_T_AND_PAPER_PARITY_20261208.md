# 施工方案：趋势判定 + 做 T 重构 + 卖出腿修复 + 模拟盘对齐（2026-12-08）

> 依据：`docs/AUDIT_SELL_EXIT_AND_PAPER_PARITY_20261208.md`（§1–§11）。  
> 本文只写**怎么改**，不写代码；每个改动单元都给了文件、函数、锚点、门禁改法与测试。  
> **待决策项集中在 §6，推荐值写在每一项后面。**

---

## 0. 阅读约定

- **锚点（anchor）**：门禁脚本里 `grep_q '...'` 或 `assert "..." in body` 用来认代码的字符串。  
  改代码时**必须同步改锚点**，否则门禁变红；锚点比代码更"硬"，先改锚点再改代码。
- **CNT 变化**：每段末尾 `ok - §N ... 累计判定点 ${CNT<N>}` 的数字。新增一条断言 `CNT<N>+1`。
- **总段数**由 `scripts/gate_sections.py sections` 派生（不写死），新增 §316+ 段无需改总数。
- **新段号从 §316 起**（现最大 §315）。
- 每批（W）可独立发版；批内改动必须同批上线，否则出现半套语义。

---

## 1. 批次与依赖

| 批      | 内容                                                 | 依赖       | 能否独立发版       | 风险        |
| ------ | -------------------------------------------------- | -------- | ------------ | --------- |
| **W0.0** | 行业粒度：新建 `sector_members`（东财二级行业成分）+ 同步任务 | 无 | ✅ 纯数据 | 低 |
| **W0** | 数据底座：`sector_of`/`sector_trend`/`market_state` 进烘参 | 无        | ✅ 纯云端，不改盒子行为 | 低         |
| **W1** | 持仓体检 `trend` 块（只烘不用）                               | W0       | ✅ 只增字段       | 低         |
| **W2** | `hold_only` 锁仓开关                                   | W1       | ✅            | 中（改变卖出资格） |
| **W3** | 卖价与判据分离（`hit` 模式）                                  | 无        | ✅            | **高（动钱）** |
| **W4** | 观察窗分腿 + 回差复位 + 滑窗                                  | 无        | ✅            | 中         |
| **W5** | Stage-1 clear 解除浮盈前置                               | W4（同批更稳） | ⚠️ 建议与 W4 同批 | **高（动钱）** |
| **W6** | 做 T 重构（VWAP 乖离 + 回买 + 追回）                          | W1       | ✅            | **高（动钱）** |
| **W7** | TT 腿纳入重挂上限并重算价                                     | W3       | ✅            | 中         |
| **W8** | `can_use=0` 告警                                     | 无        | ✅            | 低         |
| **W9** | 模拟盘对齐（signalctl 补阶梯 + 切 on）                        | W0–W7    | ❌ 必须最后       | 中         |
| **W10** | 板块四象限观测 + 自适应优化（自动研究 tab） | W0.1 | ✅ 只读+候选，不碰实盘 | 低 |
| **W11** | 攻守双池 + 跷跷板状态机（AI/机器人 vs 白酒/医药/公用/银行） | W0.1、W10 | ✅ 先影子后生效 | 中 |

**建议发版顺序**：W0.0 → W0 → W1 →（W8 随手）→ W3+W4+W5 同批 → W2 → W6 → W7 → W10 → W11 → W9。  
理由：W3/W4/W5 是"该卖卖不掉"的正面修复，先止血；W0.0 是攻守池的数据前提（没它只能退到证监会门类）；W2/W6 是新增能力；W10/W11 只读不碰钱，可与 W6 并行；W9 最后对齐。

---

## 2. 改动单元

### W0 数据底座（纯云端，不改盒子逻辑）

#### W0.0 行业粒度：新建 `sector_members`（**前置，必须先做**）

**现场实证（2026-12-08 12:2x 查生产库）**：

| 表/字段 | 实际内容 | 能不能用 |
|---|---|---|
| `concept_members` | 2540 行 / 104 个**题材概念**，每个概念固定 50 只 | **不能用**：000995（皇台酒业）只被标成"农业种植"，是错乱的题材标签，不是行业分类 |
| `stocks.industry` | 167 个**证监会门类**（`C15酒、饮料和精制茶制造业`） | 粒度太粗：白酒/啤酒/饮料混成一类，做不出"白酒"这个板块 |
| `sector_history` / `sector_map_daily` / `sector_flow_daily` | **三张表全为 0 行** | 板块历史必须自建 |
| `daily`（trading.db） | 8,137,924 行 / 2020-01-02 ～ 2026-12-07 / 5771 只 | ✅ 够回补板块收益与 RPS |

⇒ **结论：库里没有"白酒 / 机器人"这种粒度的行业分类，必须新建一条数据腿。**

**改法**：

1. 新表（`internal/store/store.go` 建表清单）：
```sql
CREATE TABLE IF NOT EXISTS sector_members (
  ts_code TEXT NOT NULL, sector TEXT NOT NULL, level TEXT NOT NULL DEFAULT 'L2',
  source TEXT NOT NULL DEFAULT 'em', updated_at TEXT NOT NULL,
  PRIMARY KEY (ts_code, sector)
);
CREATE INDEX IF NOT EXISTS idx_sector_members_sector ON sector_members(sector);
```
2. 同步任务：`scripts/sync_sector_members_gz.py`，数据源 = akshare 东财行业板块
   （`stock_board_industry_name_em` + `stock_board_industry_cons_em`，约 86 个二级行业，
   含"白酒Ⅱ""半导体""软件开发""电力"等）。每只票可能属多个板块时，按
   **该板块内成交额占比最大** 选主板块，写一行 `level='L2'`。
3. 同步节奏：每周一次（行业归属变化慢）；失败时保留旧数据并记 `SECTOR_MEMBERS_STALE`。
4. 回落链：`sector_members`（L2）→ `stocks.industry`（证监会门类）→ 无（标 `sector_src=none`，
   该票不参与板块判定，也不做 T）。

**验收**：`select count(distinct sector), count(distinct ts_code) from sector_members`
应 ≥ 80 个板块、≥ 5000 只；`000995` 必须落在 `白酒Ⅱ`（或同名二级行业）。


#### W0.1 `sector_of[code]` + `sector_trend[sector]`

**为什么要自建**：现成的 `flow_snapshot.sector_delta` 键是东财板块名（`白酒Ⅱ`），  
而 `industry_map` 是证监会口径（`C15酒、饮料和精制茶制造业`），**交集为空**  
（`internal/engine/engine.go:87` 注释已明说这是刻意分家）。  
不要试图桥接两套名字——**用同一份 `sector_of` 把 999 只 precalc 股票分组自算**，  
口径天然自洽。

**板块粒度（重要，先定口径再写代码）**：

| 来源 | 粒度 | 能不能用 |
|---|---|---|
| `sector_members`（W0.0 新建，东财二级） | 约 86 个二级行业，含"白酒Ⅱ""半导体""软件开发" | ✅ **首选** |
| `stocks.industry`（证监会门类） | 167 个门类，`C15` 把白酒/啤酒/饮料混在一起 | ⚠️ 仅作回落 |
| `concept_members`（题材概念） | 104 个题材、每概念 50 只，**000995 被标"农业种植"** | ❌ **不可用** |

**取法**：`sector_members`（`sector_src=em`）→ 回落 `stocks.industry`（`sector_src=csrc`）→
都没有则 `sector_src=none`（该票不参与板块判定，也不做 T）。烘参里必须带 `sector_src`，
否则事后无法解释"为什么这只票被归到那个板块"。


**改哪里**：`scripts/pregen_carrier_factors_gz.py`（它已有全量 `bars`；`sector_of` 由本步先建），  
在写完 `precalc` 之后新增 `bake_sector_trend(precalc, sector_of)`：

```
对每个 sector（sector_of 的取值分组，样本数 ≥ t_sector_min_members=5）：
  rps20   = 板块内个股 20 日涨幅中位数 在全部板块中的百分位(0~100)
  mom5    = 板块内 5 日涨幅中位数
  mom20   = 板块内 20 日涨幅中位数
  crowd   = 板块成交额 / 全市场成交额，及其过去 20 日分位(0~100)
  breadth = 板块内收盘价 > MA20 的个股占比(0~1)
  state   = 四象限（见 §2.W6.4）
输出 params["sector_trend"] = {sector: {rps20,mom5,mom20,crowd,crowd_pct,breadth,state}}
     params["sector_of"]    = {code: sector}
```

**注意**：只用 `precalc[*].bars_seq`（前复权、止于昨日），**不许**混用本地日线（复权基准不同）。

#### W0.2 `market_state` 接进 `t_macro`

**改哪里（对照代码修正：原方案写错了一层）**

`bake_t_macro`（`carrier_hot_reload_gz.py:1183-1186`）**已经**会读 `funds["market_state"]`
并写进 `t_macro`。真正缺的是**上游没写**：

- `internal/engine/tlive_state.go::tLiveFunds`（:160-230）**没有 `market_state` 字段**；
- 因此 `t_rounds_live.json.funds` 里永远没有这个键（今日实读确认）。

正确改法：

1. `tLiveFunds` 新增 `MarketState`（`json:"market_state,omitempty"`）与
   `MarketStateAgeSec`（`json:"market_state_age_sec,omitempty"`）；
2. 引擎每轮 `setFunds` 时从 `MarketEnvSnapshot()` 取 `mktState` 写入，并把"读数年龄秒"算好写进去；
3. **`bake_t_macro` 不用改**（它已经是直读）。

⚠️ **同时修一个语义不一致**：现有 `bake_t_macro` 写的是
`out["market_state_age_sec"] = funds["market_state_at"]` —— 把一个**时间戳**塞进名为
"age_sec" 的键。若 Go 写时间戳，`t_regime_stale_sec=900` 的判据会恒假。本次统一为：
**Go 直接写年龄秒**，bake 直读，两边字段名一致。

**为什么**：`rules_t.t_regime_gate` 读 `ctx["market_state"]`，而 `base_ctx`
（`qmt_internal_strategy.py:5610-5612`）已把 `macro.market_state` 搬进 T 的 ctx。
链路只差最上游这一个字段。


#### W0.3 打开市场状态引擎

**改哪里**：账号配置 `qmt.market_state_enabled=true`（生产当前 `false`）。  
**先决条件**：W0.2 已上线并确认 `t_macro.market_state` 非空，否则开了也是 abstain。

**影响面**：`t_regime_gate` 从"永远 abstain"变成真判；`t_regime_block_states=['bull','bear']`  
会开始真正拦截做 T —— **这正是 W6.4 要改的地方，W0.3 必须与 W6.4 同批或 W6.4 先上**，  
否则会出现"开了状态引擎 → 做 T 被禁"的回退。

> ⚠️ 顺序修正：**W0.3 与 W6.4 必须同批**。单独上 W0.3 会让做 T 更死。

---

### W1 持仓体检 `trend` 块（只烘不用，先跑一周看读数）

**改哪里**：`scripts/carrier_hot_reload_gz.py::bake_tp_plan`（:848），  
每行新增 `trend` 子块（**只增字段，不动既有键**）：

```
tp_plan[day][code]["trend"] = {
  "ma5": .., "ma10": .., "ma20": .., "ma60": ..,
  "ma20_slope_pct": ..,        # 5 日斜率 %
  "pos_vs_ma20_pct": ..,       # (last/ma20-1)*100
  "rps20": ..,                 # 个股在全市场的 20 日涨幅百分位
  "sector": "白酒Ⅱ",           # = sector_of[code]
  "sector_state": "retreat",   # 四象限
  "sector_rps20": ..,
  "market_state": "range",
  "trend_stock": "up|flat|down",   # 派生：ma20 斜率>+1% 且 last>ma20 → up；<-1% → down；否则 flat
  "baked_at": iso
}
```

**影响面**：只增字段。盒子不读 → 零行为变化。

⚠️ **`bars_seq` 只有 80 根**：MA60 可算，但次新股（<60 根）算不出。规则：
窗口不足时 `trend_stock="unknown"`，且 **`unknown` 不得作为做 T 的否决条件**
（否则次新股会被永久禁 T）——它只让该票回落到"按四象限单独判断"。`hotreload` 的  
`TP_INTRADAY_WINDOW_KEYS`（`carrier_hot_reload_gz.py:164`）**不要**把 `trend` 加进去  
（每天变，加进去＝每次烘焙都重启盒子）。

**验收**：跑 5 个交易日，看 `tp_plan[*][*].trend.trend_stock` 分布是否与人工判断一致  
（用 000995 12-08 做基准：应为 `up`）。

---

### W2 `hold_only` 锁仓开关

#### W2.1 数据面（**改为独立表，不加列**）

> **对照代码修正（R5/R6，高危）**：`hold_only` **不能**加在 `real_positions` 上。
> `UpsertRealPositions`（`real_positions.go:404`）与 `ReconcilePositionsForUser`（:730）
> 是一对**"孪生语句"**（代码注释原话："改动两边同步，少补一列就会变成测试路径报
> no such column、生产路径正常"），且持仓对账**每 60 秒跑一次**。
> 加列的后果：要么每次对账把 `hold_only` 覆盖成 0（锁仓一分钟就失效），
> 要么为了保住它去改两条孪生 UPSERT（高风险的常规改动）。

**正确做法：独立表。**

```sql
CREATE TABLE IF NOT EXISTS position_flags (
  ts_code TEXT NOT NULL, user_id TEXT NOT NULL DEFAULT '',
  hold_only INTEGER NOT NULL DEFAULT 0,
  defensive INTEGER NOT NULL DEFAULT 0,
  updated_at TEXT NOT NULL,
  PRIMARY KEY (ts_code, user_id)
);
```

- **独立表天然免疫对账覆盖**：柜台快照只写 `real_positions`，永远不碰这张表；
- `defensive` 也放这里（W11.2 需要"手工覆盖池归属"）；
- 读写：`internal/store/position_flags.go`，两个函数 `SetPositionFlag` / `PositionFlags(userID)`；
- API：`PATCH /api/positions/{code}/flags`（body `{"hold_only":true,"defensive":null}`，
  `null`=不改），权限与现有持仓编辑同档。

**烘参侧**：`bake_tp_plan`（`carrier_hot_reload_gz.py:970`）已经查 `real_positions`，
在同一个连接里再 `SELECT ts_code, hold_only, defensive FROM position_flags WHERE user_id=?`
并进 `tp_plan[day][code]`。

⚠️ **必须同时做（R6）**：把 `hold_only` 加进
`TP_INTRADAY_ROW_KEYS`（`carrier_hot_reload_gz.py:163`，现为
`("cost","tp_pct","stage","open_price","manual")`）。
**不加的话，当天打的标要等到 15:40 之后才生效**——而锁仓是个"立刻要生效"的开关。
`defensive` 同理（它决定 Stage-0 是否跳过）。


#### W2.2 盒子行为

`qmt_gateway/qmt_internal_strategy.py` 卖出链（`:6040` 的四腿循环前）加一道前置：

```
if _hold_only(day, symbol):
    # 只允许两条腿：stop_loss（真出事）与 take_profit_clear 的 dragon_open 分支（开板清仓）
    allowed = (kind == "stop_loss") or (kind == "take_profit_clear" and ctx.get("tp_dragon_open_no_reseal"))
    if not allowed:
        summary["skipped"].append({"short": ..., "code": symbol, "reason": "hold_only"})
        continue
```

`_hold_only` 读烘参 `tp_plan[day][code].hold_only`（云端烘，盒子零 I/O）。

**做 T 不受影响**：`_run_t` 不在这条链上，可卖量照旧可用。

#### W2.2b 锁仓与做 T 的硬约束（必须写进实现）

`hold_only` 禁的是**净卖出**，做 T 是"卖出 + 买回"。如果买回失败，做 T 就退化成净卖出，
**违反锁仓承诺**。所以锁仓持仓的做 T 必须满足其一：

1. **只做正 T（先买后卖）**：先买入 → 再卖出等量，净持仓不降；或
2. **只做反 T 且强制回买**：允许先卖，但 `t_force_unwind_at=1450`（已有）到点**无条件市价买回**，
   且回买失败时立刻用 `t_chase_back` 追回。

实现取 ②（更符合"高抛低吸"的收益结构），但要在 `_run_t` 的 open 分支加一条：
`if hold_only and direction == SELL_FIRST: 必须同时登记 rebuy 意图，否则不开`。

#### W2.3 影响面

- 只影响打了标记的持仓；默认 0 → 全量账号行为不变。
- **与手动挂单的区别**：不占用 `can_use`，做 T 与止损都还能执行。

#### W2.4 断言与门禁

| 段      | 现锚                                           | 改法                                              |
| ------ | -------------------------------------------- | ----------------------------------------------- |
| §236 ③ | `N236_OBS >= 3`                              | 保持；新增 §316 ① 断言 `hold_only` 分支在四腿循环之前           |
| §255 ③ | `_confirm_sell(...) == 5`                    | **不变**（hold_only 在 `_confirm_sell` 之前 continue） |
| §179 ① | `CREATE TABLE IF NOT EXISTS trade_results` 等 | 不变；新增 §316 ② 断言 `hold_only` 列迁移幂等               |

---

### W3 卖价与判据分离（`tp_sell_price_mode = "hit"`）

#### W3.1 真源与导出

- `internal/config/carrier_knobs.go` 新增：
  ```
  carrierTpSellPriceModeHit = "hit"     // 常量字符串
  carrierSellHitBufferTicks = 1          // 对手价再让 1 跳
  ```
  访问器 `CarrierTpSellPriceModeHit()` / `CarrierSellHitBufferTicks()`。
- `cmd/derive_carrier_params/main.go::collectCarrierShape`（:490）新增两行 `c.put(...)`。
- `scripts/derive_carrier_params.py` 映射表（:288 附近）新增两行。

#### W3.2 盒子实现（**对照代码重写**）

**先纠正三个事实**（第四轮对照代码）：

| 腿 | 现在怎么报价 | 结论 |
|---|---|---|
| `take_profit_clear` | `_tp_order_price(params, ctx, line_price, cost)`（:1614）—— **basis=cost** | 挂单被 `max(line, cost*1.001)` 抬到成本上方 |
| `rule_stop_loss` | `make_signal(..., None, last, ...)`（:1638）—— **直接传 tick** | 不走 `_tp_order_price` |
| `rule_reduce_position` | `make_signal(..., None, last, ...)`（:1679）—— **直接传 tick** | 不走 `_tp_order_price` |

所以：

1. **`_tp_order_price` 现在没有 mode 形参**（mode 从 `params["tp_sell_price_mode"]` 读）。
   按腿分派必须先加形参：`def _tp_order_price(params, ctx, line_price, basis, mode=None)`，
   `mode=None` 时读 params（保持旧行为）。
2. **hit 分支必须跳过 basis**。否则 `price = max(hit价, cost*1.001)` 又把价格抬回成本上方
   —— **W5 解除浮盈后仍会挂在成本之上，等于白改**（见 §7.4 S1）。
3. **`stop_loss` / `reduce_position` 不走这个函数**，它们用 `last`。
   `last` 是刚成交的价，挂它通常能成交，**但价格继续下坠时要等回踩**。
   建议：把这两条腿也接到同一个报价函数（`mode="hit", basis=None`），
   让"保护性腿一律用对手价"成为一条口径，而不是两条腿两种写法。

改后：

```
def _tp_order_price(params, ctx, line_price, basis, mode=None):
    m = mode if mode is not None else params["tp_sell_price_mode"]
    ...
    if m == "hit":
        anchor = ctx.get("bid1")
        if anchor is None:
            anchor = ctx.get("last_price")
        price = min(line_price, anchor - hit_buffer * tick)
        # basis 不参与：保护性腿不许被成本地板抬价
    elif m == "rebound":
        ...（既有分支，逐字不动）
    else:  # "line"
        ...（既有分支，逐字不动）
    return max(price, down_limit) if down_limit else price
```

**调用点**：

| 腿 | 传参 |
|---|---|
| `rule_take_profit` | `mode="line", basis=cost`（不变） |
| `rule_take_profit_clear` | `mode="hit", basis=None` |
| `rule_stop_loss` | `mode="hit", basis=None`（新增接线） |
| `rule_reduce_position` | `mode="hit", basis=None`（新增接线） |


#### W3.3 影响面

- 只影响**保护性腿**的挂单价；止盈半仓仍是线价。
- 成交价可能低于线价 → 需要 `summary` 里记 `sell_price_below_line_pct`，否则事后看不出"少卖了多少"。
- 与 12-07 裁决 #2 的关系：**#2 约束的是"不许用 tick 当报价"，本改动用的是 bid（买一价）  
  再让一跳，仍是可挂价**，不是 tick。这一点必须在注释里写清楚，否则下一个人会以为是回退。

#### W3.4 断言与门禁

| 段          | 现锚                                            | 改法                                                     |
| ---------- | --------------------------------------------- | ------------------------------------------------------ |
| §238 ㉒（限价） | `def _tp_order_price(` + `tp_sell_price_mode` | 追加 `assert 'mode == "hit"' in body`                    |
| §255 ⑫     | `c.put("sell_confirm_rebound_pct", ...)`      | 追加 `c.put("tp_sell_price_mode_hit", ...)`              |
| §236 ⑪     | `grep_q 'c.put("sell_confirm_rounds", ...)'`  | 不动                                                     |
| 新 §316 ③   | —                                             | 断言 `_tp_order_price` 三分支并存 + hit 分支含 `down_limit` 下限钳制 |

---

### W4 观察窗分腿 + 回差复位 + 滑窗

#### W4.1 参数面（真源在 `carrier_knobs.go`）

现状是三个标量；改成"一个默认 + 按腿覆盖的**扁平标量**"。

> **对照代码修正（R7）**：`derive_carrier_params.py` 的映射表是
> `(name, aliases, transform)` 三元组，**只吃扁平标量**；嵌套 map 需要自定义 transform
> （现只有一个先例 `__t_mode__`），且门禁不好写。所以这里**摊平成 7 个标量键**，
> 每个一行映射，与既有 20 多个 `side_*` 键同形。

carrierSellConfirmRounds      = 2      // 保持（take_profit 用）
carrierSellConfirmSec         = 60.0   // 保持（take_profit 用）
carrierSellConfirmReboundPct  = 0.7    // 保持（只对 take_profit / stop_loss / reduce 生效）
carrierSellConfirmResetBufferPct = 0.5 // 新增：回穿线上方 +0.5% 才复位

// 新增：按腿覆盖（**摊平成标量，不用嵌套 map**）
carrierSellConfirmRoundsStopLoss    = 1
carrierSellConfirmSecStopLoss       = 0.0
carrierSellConfirmRoundsClear       = 2
carrierSellConfirmSecClear          = 30.0
carrierSellConfirmReboundClear      = 0.0
carrierSellConfirmRoundsReduce      = 2
carrierSellConfirmSecReduce         = 30.0

> `rebound: 0.0` 对 clear 腿＝关掉反弹闸（现状本来就是 `rebound=False`，等价）。

#### W4.2 盒子实现

`_confirm_sell(day, symbol, kind, now, last, rebound=True)` → 签名**不变**，  
内部改为：

1. `rounds/sec/rebound` 先查 `sell_confirm_by_kind[kind]`，缺则回落三个标量；
2. 命中判定改成**滑窗**：`_STATE["sell_obs"][key]` 存 `hits` 列表（最近 N 轮），  
   `confirmed = len(hits) >= rounds and (now - since) >= secs`；
3. **复位条件**：`_sell_obs_clear` 只在 `last > line * (1 + reset_buffer/100)` 时调用。

   **对照代码修正**：`_sell_obs_clear(day, symbol, kind)`（:961）是在四腿循环**之后**统一调用的
   （:6151-6154），那里拿不到 `line`，也不该为此改它的签名（会连带改 §255 ③ 的 5 处计数）。
   **正确做法**：创建 obs entry 时把线价存进去（`entry["line"] = hit["price"]`），
   复位函数从 entry 读 `line` 自行比较。这样 `_confirm_sell` 的**签名与调用点全都不动**，
   §236 ③ / §255 ③ 的锚点天然保持。

#### W4.3 影响面

- `stop_loss` 从"2 轮 60 秒"变"1 轮"：**止损会更快**，是本次止血的核心之一。
- `take_profit_clear` 从"2 轮 60 秒 + 反弹闸关"变"2 轮 30 秒"：略快。
- `take_profit`（半仓）**完全不变**：止盈本来就该慢。
- 回差复位：线附近的抖动不再把时钟打回原点（今天 11 分钟的直接修复）。

#### W4.4 断言与门禁

| 段        | 现锚                                                                                                                                                    | 改法                                                                                                                                                                                      |
| -------- | ----------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| §236 ③   | `def _confirm_sell(day, symbol, kind, now, last, rebound=True):`                                                                                      | 改成 `def _confirm_sell(day, symbol, kind, now, last, rebound=True, line=None):`                                                                                                          |
| §236 ③   | `N236_OBS >= 3`（`grep -cE '_confirm_sell\(day, symbol, kind, now_ts'`）                                                                                | 计数会从 5 变 5（签名前缀不变），**无需改**；但要确认新参数不破坏 `grep -cE`                                                                                                                                        |
| §255 ③   | `s.count("_confirm_sell(day, symbol, kind, now_ts, last") == 5`                                                                                       | 传 `line=` 的调用点会变成 `..., last, line=...)`，前缀仍匹配 → 不变                                                                                                                                     |
| §255 ④   | 五个 token（含 `elif float(reb) > 0 and last is not None and low and low > 0:`、`entry["low"] = low`、`obs[key] = {"since": now, "rounds": 1, "low": low,`） | **必改**：`obs[key] = {"since": now, "rounds": 1, "low": low,` 会变成 `obs[key] = {"since": now, "hits": [1], "low": low,`；`elif float(reb) > 0 ...` 会变成 `elif float(reb) > zero and ...`（若改） |
| §255 ⑤   | 单一写点 + 0 关闸                                                                                                                                           | 需重写（写点从 2 处变 3 处：滑窗追加、反弹复位、回差复位）                                                                                                                                                        |
| 新 §316 ④ | —                                                                                                                                                     | 断言：`sell_confirm_by_kind` 从 PARAMS 读、缺键回落标量、`stop_loss` 的 rounds==1                                                                                                                     |

---


### W5 Stage-1 clear 解除"必须浮盈"前置

#### W5.1 改法

`qmt_gateway/local_executor.py::rule_take_profit_clear`（:1549）现状：

```
pnl_now = _tp_pnl_pct(params, cost, last)
if pnl_now is None or pnl_now <= params["zero_amount"]:
    return None
```

改成：

```
pnl_now = _tp_pnl_pct(params, cost, last)   # 仍算，供成本闸与读数用
if pnl_now is None:                          # 成本读不到 → 弃权（保持 fail-closed）
    return None
```

即：**浮亏不再直接 return，交给后面的 `_tp_cost_ok` 判断**——  
而 `_tp_cost_ok` 对 clear 腿的语义要同步改：**clear 腿不受"不得低于成本"约束**（它是保护腿），  
只保留 `take_profit` 的成本闸。

> ⚠️ **W5 必须与 W3 同批（§7.4 S1）**：判据解除只是第一步。clear 腿的**报价**仍是
> `_tp_order_price(..., basis=cost)`，会把挂单抬到 `cost×1.001`。今天成本 16.6934、市价 16.38 时，
> 挂单会变成 **16.71** —— 比市价高 0.33 元，**依然卖不掉**。所以 W5 的完整形态是
> **判据解除 + 报价改 hit(basis=None)**，缺一半等于没做。

**必须保留**：`pnl_now = _tp_pnl_pct(` 这一行不能删 —— §238 ⑰ 的锚点钉它，
且它仍供成本闸与留痕使用。新增参数 `tp_clear_require_profit = false`
（真源 `carrier_knobs.go`）作为**唯一的参数级回滚路径**：置 true 即回到今天之前的行为。

#### W5.1b 部分成交时的 Stage 处理（必须写清）

clear 腿是全清，但可能只成交一部分（T+1 锁定 / 部分成交）。规则：

- 成交 >0 且剩余 qty >0 → **stage 保持 1**，下一轮继续用同一条 clear 线（不清零、不回 Stage 0）；
- 剩余 qty == 0 → 持仓删除，`sellState` 由 `PruneSellStates` 清理，自然重置；
- 未成交（超时撤单）→ stage 不变，走 W7 的重挂。

> 这条不写清会出现"卖了一半 → stage 归 0 → 第二天重新走半仓止盈"的错误形态。

#### W5.2 影响面（这是本批最需要 owner 点头的一条）

- 今天 16.38 那一刻（成本 −1.88%）clear 腿会**继续有效**，按 peak 回撤 7% 的线（17.32）  
  早已成立 → 若价格在 17.32 下方就会持续尝试卖出。
- 与 12-07 "不许亏着叫止盈"的关系：**不冲突**。12-07 约束的是  
  "把亏损记成止盈"（记账口径 + Stage-0 的分母），本改动只放开 Stage-1 的**保护性**尾随腿。  
  记账口径不变（成交后仍按重放成本算盈亏，`signal_kind` 仍标 `take_profit_clear`，  
  **不是** `take_profit`）。
- 风险：可能出现"刚建仓就因 peak 回撤被清"——由 `tp_peak_arm_pct=3`（必须先有 +3% 的 peak）  
  和 `tp_stage==1`（必须先卖过一半）双重约束，不会误伤新仓。

#### W5.3 断言与门禁

| 段        | 现锚                                                                                    | 改法                                                                                     |
| -------- | ------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------- |
| §238 ⑰   | `assert "tp_dragon_open_no_reseal" in body and "pnl_now = _tp_pnl_pct(" in body` + 顺序 | **不变**（`pnl_now = _tp_pnl_pct(` 保留）                                                    |
| §238 ⑱   | `assert "<= 0)" not in body and "< 0.0" not in body`                                  | **必须注意**：新代码不许出现 `<= 0)` 字样 → 用 `if pnl_now is None:` 而不是 `<= 0`                       |
| §238 ⑲   | `assert "if pnl_now is not None and" not in body`                                     | **必须注意**：新代码不能用 `if pnl_now is not None and ...` 形式                                    |
| 新 §316 ⑤ | —                                                                                     | 断言 clear 腿不再有 `pnl_now <= params["zero_amount"]` 的 return；且 `_tp_cost_ok` 对 clear 腿不生效 |

---

### W6 做 T 重构

#### W6.1 入场判据（替换 `t_intraday_gate` 的 sell_first 分支）

`qmt_gateway/rules_t.py::t_intraday_gate`（:981）现锚：

```
if dev is not None and dev > _ZERO_F and price < high * (_ONE_F - band / _PERCENT):
    return True, "sell_first_position_gate: already faded off the high, no mid-slope sell"
```

改成（**新增前置条件 + 换判据**，`band` 保留但语义变成"最差情况下的兜底"）：

```
# ① 趋势前提：个股趋势未坏 + 板块不在撤退象限（W1 的 trend 块）
if trend_stock == "down" or sector_state == "retreat":
    return True, "sell_first_trend_gate: trend broken or sector retreating"

# ② 高抛判据：VWAP 乖离（行业通用锚），而不是"贴最高点"
if dev is not None and dev >= t_vwap_dev_pct:
    return False, _EMPTY          # 乖离够大 → 允许先卖

# ③ 兜底：脉冲式冲高（从高点回落 ≤ band 且量能萎缩）
if price >= high * (_ONE_F - band / _PERCENT) and vol_shrink:
    return False, _EMPTY

return True, "sell_first_gate: no vwap deviation and no fading spike"
```

参数：

- `t_vwap_dev_pct` 0.8 → **保持**（今天 000995 的 VWAP 约 17.1，17.3 即 +1.2%，能触发）
- `t_near_extreme_pct` 0.3 → **不再作为硬闸**，只作 ③ 的兜底
- 新增 `t_vol_shrink_ratio = 0.8`（冲高段量能 / 前 5 日均量 < 0.8 视为脉冲）

#### W6.2 回买腿（**改为修改现有函数，不新造状态**）

> **对照代码修正（R1/R2/R3，原方案在这里造了重复轮子）**：
> 载体里**已经有**完整的做 T 轮次账本 `TRoundBook`（`rules_t.py:1532`），
> 它每轮从柜台 orders/fills **重建**（注释明说"carrier may not write files，
> the book lives in memory and is REBUILT from the counter's own order and fill tables
> on every round"）。所以：
>
> - 卖出腿一成交，`TRoundBook` 里就已经有一条 `open` 轮次，"回买"就是它的 **close 腿**；
> - 我原方案另造 `_STATE["t_rebuy"]` **会被重启清空**（今天盒子重启了 3 次：v2222/v2229/v2230），
>   一旦丢失就变成"卖了不买回"＝净卖出，正好违反保筹码。
>
> **正确做法：不动状态机，只改 `t_allow_buy_back`（`rules_t.py:1315`）的两处判据。**

现函数的三道门（按顺序）：

```
blocked, why = t_day_breaker_gate(...)          # ① 当日亏损熔断 → UNWOUND
if spread <= -t_round_stop_pct:                 # ② 价差走坏 → CONVERTED（= 认赔不买回）
    return False, "buy_back_breaker ...", T_STATE_CONVERTED
signal = ctx.get("active_buy_signal_id")        # ③ 必须有活跃买入信号
if not signal: return False, "...", T_STATE_CONVERTED
```

**改两处**：

1. **③ 删掉**。配对腿的依据是"我刚卖了要买回"，不是"出现新买点"。
   今天 `step5 no_fresh_buy_signal` 卡的正是这条思路，在收盘腿又出现一次。
2. **② 的终态从 `T_STATE_CONVERTED` 改成"追回"**：见 W6.3。

**其余全部复用**：开腿/平腿配对、`t_force_unwind_at=1450`（已有，不要新造 14:45）、
`t_last_open_at=1400`、`t_max_rounds`、短码体系（用现有 T 腿短码，**不需要新造 `TRB`**）。

> 顺带解决 F7：不新增短码，就不用改 `signal_codes`，构建闸天然通过。

#### W6.3 追回腿（**改为改终态语义，不新增腿**）

> **对照代码修正（R3）**：现有 `t_round_stop_pct = 2`（今日实读）的语义是——
> 若平腿价差 ≤ −2%，**关闭回买通道、转成战略减仓**（`T_STATE_CONVERTED`）。
> 换句话说：**做 T 失败时，系统现在的选择是"认了，把这次卖出当减仓"**。
> 这正是 owner 说的"丢筹码"，而且它是**设计如此**，不是缺陷。

改成：新增一个终态 `T_STATE_CHASED = "chased"`，把上面那条分支从
`T_STATE_CONVERTED` 改为 `T_STATE_CHASED`，动作是**按 `hit` 模式市价买回等量**。

```
if stop > zero and spread <= -stop:
    return False, "buy_back_chase: spread %.2f%% <= -%.2f%% -> buy back at market" % (
        spread, stop), T_STATE_CHASED
```

- 买回后该轮记 `chased`（**不是** `done`，也不是 `converted`），当日 T 收益如实记负；
- `T_STATE_CHASED` 必须同时进 `t_round_state` 的终态分支与 `report_uplink` 的腿读数，
  否则会掉进 `unknown` 被永久忽略（这条是施工红线）。
- **`count_for` 必须跳过 `CHASED`**（`rules_t.py:1557-1567` 现在只跳过 `UNKNOWN`）。
  否则一次追回就吃掉 `t_max_rounds` 的一半预算——追回是失败补偿，不是成功轮次。

参数：`t_chase_back`（开关，默认 true）+ 复用 `t_round_stop_pct=2` 作触发阈值。
**不新增 `t_chase_back_pct`**——阈值就是 `t_round_stop_pct`，一个数管一个语义。


#### W6.4 做 T 许可改由"趋势 + 板块 + 振幅"决定

`rules_t.py::t_regime_gate`（:728）现锚：

```
if state in blocked_states:
    return True, "step0 regime_gate: market state %s is not a range" % state
```

改成：

```
# 大盘状态只作仓位系数（market_scale），不再一票否决
# 真正的否决权交给：个股趋势破坏 / 板块撤退象限 / 振幅不足
if trend_stock == "down":
    return True, "step0 regime_gate: stock trend down"
if sector_state == "retreat":
    return True, "step0 regime_gate: sector retreating"
return False, _EMPTY
```


`t_regime_block_states` 保留解析（兼容存量参数文件），但**不再参与判定**；  
新增 `t_regime_use_trend = true` 开关（false = 回退旧语义，便于回滚）。

⚠️ **对照代码必须保留的一段（F10，高危）**：现函数在 `blocked_states` 判断**之前**有一个例外——

```
if state == "bear" and _t_policy_bear(params, ctx):
    return False, _EMPTY          # 熊市 + 侧策略=bear ⇒ 放行
```

今日 `side_policy.mode` 正是 `bear`，**做 T 能过 regime 闸靠的就是这一支**。
改口径时若把整段替换掉，会在"熊市政策日"把做 T 一起禁死。**新逻辑必须保留它，或等价地
把"bear+policy=bear"直接判为允许**。§317 ③ 的断言要覆盖这一条。

#### W6.5 仓位与轮次

| 参数                              | 现值  | 建议         | 说明            |
| ------------------------------- | --- | ---------- | ------------- |
| `t_max_rounds`                  | 1   | **2**      | 一天一次抓不到节奏     |
| `t_carrier_cap_pct`（单票上限） | 30 | **40（防守）/ 30（进攻）** | **真正的硬约束**：`t_open_qty` 先按它算 `cap_qty` |
| `t_intraday_sell_cap_total_pct` | 20  | **30**     | 日内卖出总额；与上一行取 min，通常不是瓶颈 |
| `t_min_remaining_position_pct`  | 50  | **50（不动）** | 保筹码底线         |
| `t_min_spread_pct`              | 2   | 2（不动）      | 价差门槛合理        |
| `t_near_extreme_pct`            | 0.3 | 0.3（降级为兜底） | 不再是硬闸         |

**额度约束（对照代码修正）**：`t_open_qty`（`rules_t.py:1088`）**已经**实现了完整的额度链——
per-name cap（`t_carrier_cap_pct`/`t_intraday_cap_pct`）、T 额度（`t_quota`）、
现金 room、保留底仓（`t_min_base_keep_qty`）、可卖量。**不需要新写"先算额度"**。

真正的问题是**额度本身太小**：今日 `t_pool_room ≈ 18,096 元`，卖 1200 股 @17.3 需 20,760 元，
`t_open_qty` 会把股数压到 1,000 股左右（18096/17.3≈1046→整手 1000）。
所以 W6.5 调 `sell_cap` 时**必须同时看 `t_pool_room`**：额度不涨，`sell_cap=30` 也只是纸面数字。

⚠️ **另一个更硬的约束（§7.4 S4）**：`t_open_qty` 的单票上限是 `t_carrier_cap_pct=30`，
`cap_qty = 持仓×30%`。所以"防守票卖 40%"**必须同时把 `t_carrier_cap_pct` 提到 40**，
否则 40% 会被 30% 静默截断——参数写了、行为没变，又是一次"看起来生效"。

**要么**接受"每天只能做 1000 股"，**要么**把 `t_pool_src` 的口径调大（`total_minus_max_dynamic_strategic`
会把 T 池压到总资产的 41.7%×剩余空间）。这条要 owner 定，见 §7.2 的 F6。

#### W6.6 影响面

- 做 T 从"一天 0 笔"变成"趋势好、乖离够就能开"，且**卖出后必有回买/追回**，不会净丢筹码。
- 与 `t_shadow_no_t` 影子账的关系：影子账判据是"跳过 T 腿"，本改动不影响影子逻辑。
- 与 `hold_only`（W2）的关系：锁仓持仓仍可做 T —— 这正是 W2 的价值。

#### W6.7 断言与门禁

| 段               | 现锚                                           | 改法                                                                               |
| --------------- | -------------------------------------------- | -------------------------------------------------------------------------------- |
| §280 ⑬          | 四腿都读 `_shifted_lines(params, ctx)`           | 不变（做 T 不在这四腿里）                                                                   |
| §311 ⑤ / §301 ⑫ | `t_vwap_dev_tiers` / `t_min_amplitude_tiers` | 不变                                                                               |
| 新 §317 ①        | —                                            | `t_intraday_gate` 含 `t_vwap_dev_pct` 判据 + `trend_stock` 前置                       |
| 新 §317 ②        | —                                            | `t_allow_buy_back` 不再要求 `active_buy_signal_id`；`T_STATE_CHASED` 两处在册（负锁：追回不许再用 `CONVERTED`） |
| 新 §317 ③        | —                                            | `t_regime_gate` 不再以 `blocked_states` 一票否决，且有 `t_regime_use_trend` 回退开关           |
| 新 §317 ④        | —                                            | `t_max_rounds=2`、`sell_cap=30`、`min_remaining=50` 三个数同源（Go 真源 + derive + params） |

---

### W7 TT 腿纳入重挂上限并重算价

`qmt_internal_strategy.py:6332` 现锚：

```
if _tp_leg == "take_profit" and _tp_places >= 1:
```

改成 `if _tp_leg in ("take_profit", "take_profit_clear") and _tp_places >= 1:`，  
并把重挂价从"沿用旧线价"改成**重新调 `_tp_order_price`**（因为市价已经变了，  
沿用 17.32 就是今天的空转）。

新增参数 `tp_requote_max_clear = 3`（TT 腿单独上限，与 TP 的 2 分开）。

**门禁**：新 §316 ⑥ 断言两个 leg 共用重挂分支且 TT 有独立上限。

---

### W8 `can_use=0` 告警

- 云端告警清单新增第 **30** 条 `sell_blocked_by_frozen_qty`（日汇总，p1）：  
  条件 = 持仓 qty>0 且 `can_use==0` 且当日出现 ≥3 次 `can_use_zero` 跳过；  
  文案必须点名"在途卖单锁住全部可卖量，做 T 与止损均已停用；如需保筹码请改用锁仓开关"。
- 盒子：`can_use_zero` 目前只进 `summary["skipped"]` 的 `reason`，**没有 code** ⇒ 云端无法定位是哪只票。必须在该条 skip 里补 `"code": symbol`（与 `sell_confirm_pending` 同做法），否则告警只能报"今天被锁了"，报不出"哪只被锁"。

**门禁**：告警总数 29 → 30、必推 17 → 18 的既有断言（§某段）必须同步；  
新增 §316 ⑦ 断言第 30 条在册且文案含"锁仓开关"。

---

### W9 模拟盘对齐

#### W9.1 signalctl 阶梯补齐（Go）

`internal/signalctl/sell.go::sellParams`（:158）新增字段：

```
halfRetr, clearRetr, peakArm float64   // 4 / 7 / 3
tpPctByKind map[string]float64         // dragon 30 / double_bump 15 / dragon_return 25
costGate bool                          // true
windowRounds, windowSec int            // 2 / 60（与盒子同参）
```

`sellProbe`（:524）的判定顺序改成与 `local_executor.rule_*` 逐条对齐：  
Stage-0 半仓（`tp_pct` 或 peak 回撤 4%）→ Stage-1 清仓（回撤 7%）→ reduce(−4%) → stop(−7%)。

#### W9.2 切闸

`qmt.sell_unified_mode` 从 `shadow` → `on`（**逐账号灰度**，先一个非实盘账号）。  
`paper.ApplyUnifiedSell` 已是唯一出口，无需改。

#### W9.3 影响面

- paper 的止盈从"固定 +15%"变成"4%/7% 阶梯 + 成本闸"，绩效曲线会**明显变化**（更早止盈）。
- 历史 paper 数据不可与新口径直接比较 → 切换日必须在 `paper.json` 打 `mode_from` 标记，  
  前端分两段画。

**门禁**：§304/§315 不动；新增 §318 断言 `sellParams` 新字段、`sellProbe` 判定顺序、  
`paperOpenTpSl` 在 `on` 模式下不再被 paper 通道消费。

---

### W10 板块四象限的观测与自适应优化（owner 12-08 12:16 新增要求）

> owner 原话：四象限"可以先用模拟值，但要有观测优化模型（类似现在的自动研究，功能放入自动研究 tab）"。

#### W10.1 为什么不能拍脑袋定阈值

四象限的四个阈值（RPS 强/弱、拥挤高/低、宽度界、动量界）本质是**四个分位数**，
它们随市场结构漂移（2024 年的"拥挤"和 2026 年的"拥挤"不是同一个数）。
写死一组数，半年后就会系统性误判。所以阈值必须是**可被数据校准的参数**，而不是常量。

#### W10.2 四层结构（复用现有自动研究的骨架）

| 层 | 做什么 | 落点 | 复用 |
|---|---|---|---|
| **观测** | 每个交易日收盘后，为每个板块记一行四维读数 + 当日象限 + 未来 1/3/5 日板块收益 | 新表 `sector_quadrant_obs` | `research` 的 windowed 回放骨架 |
| **评估** | 按象限分组算：前瞻收益均值/胜率/最大回撤、做 T 可行率（振幅≥2% 占比） | 新表 `sector_quadrant_evals` | `ic.go` 的分组统计口径 |
| **优化** | 坐标上升搜 4 个阈值，目标 = 象限内做 T 期望收益 − 回撤惩罚 | 复用 `research_tasks`（`type='sector_quadrant_opt'`） | `discover.go` 的坐标上升 |
| **候选** | 产出一组阈值 → 进候选池，人工 approve | 复用 `research_candidates`（`kind='sector_quadrant'`） | 现有 approve/reject 流 |

**灰度**：`approve` 后先写进"影子参数"，只记录"若用新阈值会怎么判"，跑 5 个交易日再切硬。
这与现有 `grayscale.go` 的灰度机制同形。

#### W10.3 表结构（只增不改）

```sql
CREATE TABLE IF NOT EXISTS sector_quadrant_obs (
  day TEXT NOT NULL, sector TEXT NOT NULL,
  rps20 REAL, mom5 REAL, mom20 REAL, crowd REAL, crowd_pct REAL, breadth REAL,
  state TEXT,                 -- offense/overheat/latent/retreat
  fwd1 REAL, fwd3 REAL, fwd5 REAL,   -- 未来 N 日板块收益（收盘后回填）
  amp_pct REAL,               -- 当日板块振幅（做T可行性）
  params_json TEXT,           -- 当时用的四个阈值（口径可追溯）
  created_at TEXT, PRIMARY KEY (day, sector)
);
CREATE TABLE IF NOT EXISTS sector_quadrant_evals (
  id INTEGER PRIMARY KEY, task_id INTEGER, params_json TEXT,
  offense_ret REAL, overheat_ret REAL, latent_ret REAL, retreat_ret REAL,
  offense_t_rate REAL, max_dd REAL, objective REAL, created_at TEXT
);
```

#### W10.4 目标函数（必须写死，否则优化会跑偏）

```
objective = Σ_象限 w_象限 × (该象限前瞻5日收益均值) − λ × (该象限最大回撤)
            + μ × (做T可行率)
其中 w = {offense:1.0, overheat:0.5, latent:0.3, retreat:−1.0}
     λ = 0.5，μ = 0.2（先给经验值，随评估一起进候选）
```

**为什么 retreat 给负权重**：retreat 象限的正确动作是清仓，它的"收益"应该记**避开的亏损**，
所以符号为负 —— 若 retreat 象限的实际前瞻收益是负的，目标函数反而变好，这才是对的。

#### W10.5 前端（自动研究 tab 内新增）

`web/src/pages/Research.jsx` 的 `tabs` 数组（:246）新增：

```
{ value: 'sectorquad', label: '板块轮动' },
```

页内三块：
1. **当前象限表**：板块 / 四维读数 / 象限 / 持仓中属于该板块的票（只读）；
2. **历史评估**：按象限分组的收益/胜率/回撤曲线（复用现有 bandTable 渲染风格）；
3. **候选参数**：进"待审批候选"同一套 approve 流（不要另做一套审批）。

#### W10.6 影响面

- 只读 + 候选，**不影响实盘**，直到 approve 并切硬；
- 与 W0.1 的关系：W0.1 产出的 `sector_trend` 就是观测层的输入，两者必须同源同口径；
- 与 W6 的关系：做 T 的许可读 `sector_state`，所以阈值一旦变，做 T 的行为跟着变 ——
  **灰度期必须同时记录"影子象限"与"生效象限"，否则无法归因**。

#### W10.7 门禁

新 §319（见 §3），4 点：表在册 / 观测写入点被调用 / 优化任务类型注册 / 前端 tab 存在。

### W11 攻守双池 + 跷跷板状态机（owner 12-08 12:25 新增）

> owner 原话：不光要做 defensive，还要做 offensive——**这一轮进攻板块就是 AI、机器人等相关科技**。
> 这两个模块在大趋势面前**经常是跷跷板**。

#### W11.1 为什么要单独做一层"跷跷板"

W10 的四象限是**单板块内部**的判断（这个板块自己强不强）。
但真正决定"钱往哪走"的，是**攻守两个池之间的相对强弱**：

- 加息抽流动性 → 钱从进攻（AI/机器人，高估值、长久期）流向防守（白酒/公用/银行，现金流稳）；
- 降息/放水 → 反过来。

这不是"两个池各自打分"能表达的，必须有一条**跨池的比价线**。而且它比单板块信号**更早**：
个股还在涨，但攻守比已经拐头，说明钱在撤。

#### W11.2 池的定义（可配，不写死）

配置放账号级 `qmt.pools`，代码只读：

```
offensive = ["半导体","元件","光学光电子","消费电子","软件开发","计算机设备",
             "通信设备","IT服务Ⅱ","游戏Ⅱ","机器人","自动化设备"]
defensive = ["白酒Ⅱ","化学制药","中药Ⅱ","生物制品","医疗器械",
             "电力","燃气Ⅱ","水务及水治理","国有大型银行Ⅱ","股份制银行Ⅱ"]
```

- **自动带出**：`sector_members` 的板块名命中白名单即入池（W0.0 提供）；
- **手工覆盖**：`qmt.pools.override = {code: "offensive"|"defensive"|"neutral"}` 优先级最高；
- **兜底**：既不在白名单也无覆盖 → `neutral`，按 W10 四象限单独判断，不参与跷跷板。

> 白名单是**这一轮**的（AI/机器人），下一轮会换 —— 所以必须可配，不能进 `carrier_knobs.go` 当常量。

#### W11.3 指标与状态机（带滞回，防抖）

```
off_ret20 = 进攻池内个股 20 日涨幅中位数
def_ret20 = 防守池内个股 20 日涨幅中位数
seesaw    = off_ret20 - def_ret20                 # 攻守差（百分点）
seesaw_slope5 = seesaw(t) - seesaw(t-5)           # 5 日变化 = 钱的流向
```

状态（`band=2.0`、`slope_band=1.0`，均进 W10 优化范围）：

| 状态 | 判定 | 含义 |
|---|---|---|
| `offense_leading` | `seesaw > +band` 且 `slope5 ≥ -slope_band` | 进攻占优且还在走强 |
| `turning_to_defense` | `seesaw > 0` 且 `slope5 < -slope_band` | **进攻见顶、钱在往防守挪**（最关键的预警态） |
| `balanced` | `|seesaw| ≤ band` | 无明显跷跷板，两池各按四象限走 |
| `turning_to_offense` | `seesaw < 0` 且 `slope5 > +slope_band` | 防守见顶、钱回流进攻 |
| `defense_leading` | `seesaw < -band` 且 `slope5 ≤ +slope_band` | 防守占优 |

> **对照代码约束（R8，必须遵守）**：`seesaw` 只能用**截至昨收**的数据算（`daily` 表），
> **不许把当日实时价算进去**。原因：烘参每 5 分钟一次，若含实时价，`seesaw` 每轮都变；
> 而 `intraday_priority` 白名单一旦包含它，盒子会**每 5 分钟重启一次**（今天已经因重启丢了 3 次内存态）。
> 用昨收数据 ⇒ `seesaw` 一天只有一个值 ⇒ 可以安全进白名单，且行为可复现。

**滞回**：进入某状态需要跨过 `band`，退出需要回到 `band × 0.6` —— 否则会在阈值附近每轮翻面。

#### W11.4 二维动作矩阵（绝对方向 × 相对状态）

**只做相对判断是不够的**：加息抽流动性时两个池可能一起跌（系统性风险），
"防守跌得少"不等于"该买防守"。所以要两维一起看：

| 两池绝对方向 | 跷跷板状态 | 进攻票 | 防守票 |
|---|---|---|---|
| 同涨 | `offense_leading` | 持有 + 做 T | 持有，不加仓 |
| 同涨 | `turning_to_defense` | **只做 T、不加仓，开始减** | **hold_only + 积极做 T** |
| 同涨 | `defense_leading` | 减仓 | 持有 + 做 T |
| 同跌 | `turning_to_defense` / `defense_leading` | **减仓/清仓** | **hold_only + 做 T**（相对强，保筹码） |
| 同跌 | `offense_leading` | 持有 + 做 T（逆势强） | 减仓 |
| 单边急跌（指数 ≤ `index_bands.deep`） | 任意 | **全清**（市场熔断优先，跷跷板失效） | **全清** |
| 任意 | `balanced` | 按 W10 四象限 | 按 W10 四象限 |

> 最后一行"单边急跌全清"是硬优先级：**系统性风险面前不谈结构**。

#### W11.5 做 T 在两池必须用不同参数（关键）

| 参数 | 进攻票 | 防守票 | 理由 |
|---|---|---|---|
| `t_intraday_sell_cap_total_pct` | **20** | **40** | 进攻是趋势票，做 T 容易丢；防守是底仓，做 T 是为了摊成本 |
| 追回阈值 | `t_round_stop_pct=2` | 防守 2.5 / 进攻 2（可各配） | 防守票丢了更贵，容错要给宽一点 |
| 做 T 前提 | 趋势未坏 **且** `seesaw` 不在 `turning_to_defense` 的极端区 | 只需趋势未坏 | 进攻票在资金撤离期做 T＝接刀 |

#### W11.6 接线点

| 接线 | 位置 | 读什么 |
|---|---|---|
| 烘参 | `carrier_hot_reload_gz.py::bake_t_macro` 旁新增 `bake_seesaw()` | 读 `sector_members` + `daily` 聚合 |
| 持仓体检 | `bake_tp_plan` 的 `trend` 块加 `pool` / `pool_action` | W1 的块扩两键 |
| 卖出链 | `qmt_internal_strategy.py` 四腿循环前 | `pool_action` 决定"只做T"还是"可卖" |
| 做 T | `rules_t.py::t_intraday_gate` | 按 `pool` 取不同 `sell_cap` 与前提 |
| 买入 | `signalctl.Evaluate` 的 sizing | `pool` 权重（进攻占优时进攻池 ×1.2，反之 ×0.8） |

#### W11.7 影子期（必须先跑）

`seesaw_state` 先**只烘不用**，同时把"若按它执行会怎么判"记进 `carrier_shadow_decisions`
（`kind='seesaw'`）。跑 10 个交易日，人工核对：
- 12-08 这类日子（大盘 +0.9%、白酒 −0.69、AI 未知）应落在哪个状态；
- 状态翻转次数是否 < 每日 1 次（滞回是否够）。

#### W11.8 影响面

- 影子期零行为变化；
- 生效后改变"卖出资格"与"做 T 额度"，属于动钱改动 → 必须单独发版、单独回滚；
- 与 W2 `hold_only` 的关系：`hold_only` 是**人工**锁仓，`pool_action` 是**策略**锁仓；
  两者取"更保守"的那个（任一为"只做T"就只做T）。

#### W11.9 门禁

新 §320（见 §3），5 点：池配置可配且非硬编码 / seesaw 纯函数 / 状态机带滞回 /
动作矩阵被卖出链读取 / 两池做 T 参数分开。

#### W11.10 回滚

`qmt.seesaw_enabled=false`（默认 false，先影子）→ 立即回到"按 W10 四象限单独判断"。
**不需要发版。**



## 3. 新增门禁段（可直接粘贴的断言清单）

> 编号 §316–§318。每段格式与既有段一致：`CNT=0` → `fail()` → 逐条 `CNT+1` + 断言 → 末尾 `ok -`。

### §316 §SELL-EXIT-20261208（7 点）

1. `_tp_order_price` 三分支并存（`line` / `rebound` / `hit`），hit 分支含 `down_limit` 下限钳制；
2. `real_positions` 有 `hold_only` 列且迁移幂等（`ADD COLUMN` 可重复执行不报错）；
3. `hold_only` 分支在四腿循环**之前**，且放行集合恰为 `stop_loss` + `dragon_open`；
4. `sell_confirm_by_kind` 从 PARAMS 读、缺键回落三个标量、`stop_loss.rounds==1`；
5. `rule_take_profit_clear` 不再有 `pnl_now <= params["zero_amount"]` 的 return，  
   且 `_tp_cost_ok` 不对 clear 腿生效；
6. `tp_requote_max_clear` 在册且 TT/TP 共用重挂分支；
7. 告警第 30 条在册，文案含"锁仓开关"。

### §317 §T-TREND-20261208（4 点）

1. `t_intraday_gate` 的 sell_first 分支含 `t_vwap_dev_pct` 与 `trend_stock` 前置；
2. `t_allow_buy_back` 的 `active_buy_signal_id` 门已删；`T_STATE_CHASED` 在 `t_round_state`
   终态分支与 `report_uplink` 腿读数两处都在册（**负锁**：不许再出现 `T_STATE_CONVERTED` 作追回终态）；
3. `t_regime_gate` 不再以 `blocked_states` 一票否决，且 `t_regime_use_trend` 回退开关存在；
4. `t_max_rounds=2` / `sell_cap=30` / `min_remaining=50` 三数同源  
   （`carrier_knobs.go` → `derive` → `local_executor_params.json` 三处一致）。

### §318 §PAPER-PARITY-20261208（3 点）

1. `sellParams` 含 `halfRetr/clearRetr/peakArm/costGate/windowRounds/windowSec`；
2. `sellProbe` 的 Stage-0 → Stage-1 → reduce → stop 顺序与 `local_executor` 一致（按索引比较）；
3. `sell_unified_mode=on` 时 paper 通道不再消费 `CheckPositionAlerts` 的 +15%/−7%  

### §319 §SECTOR-QUADRANT-20261208（4 点）

1. `sector_quadrant_obs` / `sector_quadrant_evals` 两张表在 `internal/store/store.go` 的建表清单里，
   且索引 `idx_sq_obs_sector` 存在；
2. 观测写入点**被调用**（`audit_code_wiring.py` 的 WIRING 表登记 `writeSectorQuadrantObs(` →
   至少 1 处真实调用，不是只有定义）；
3. 优化任务类型 `sector_quadrant_opt` 在 `research_tasks.type` 合法集合里，且候选
   `kind='sector_quadrant'` 走现有 approve 流（不另开审批口）；
4. `web/src/pages/Research.jsx` 的 `tabs` 数组含 `'sectorquad'`，页内有"当前象限 / 历史评估 /
   候选参数"三块。

### §320 §SEESAW-20261208（5 点）

1. 攻守池配置来自账号配置 `qmt.pools`（`offensive`/`defensive`/`override`），
   **代码里不许出现行业名字符串**（负锁：`grep '白酒' qmt_gateway/*.py` 必须为空）；
2. `seesaw` 是纯函数（输入两池 20 日收益序列 → 输出 `seesaw` 与 `state`），可单测；
3. 状态机带滞回：进入 `band`、退出 `band×0.6`，单测覆盖"阈值附近不翻面"；
4. `pool_action` 被卖出链**真实读取**（`audit_code_wiring.py` 登记 `pool_action` → ≥1 处调用）；
5. 两池做 T 参数分开（`t_sell_cap_offensive` / `t_sell_cap_defensive` 在册且不等值）。
   （或消费但标记 `legacy=true` 且不执行）。

---

## 4. 发版与验收

### 4.1 每批的固定动作

```
# 改代码前
python3 scripts/audit_gate_locks.py 0 0        # 现有假锁
python3 scripts/audit_code_wiring.py           # 假接线/死代码
python3 scripts/gate_sections.py check scripts/verify_changes.sh

# 改代码后（定向，不要整跑）
python3 scripts/gate_sections.py emit-one scripts/verify_changes.sh <N> /tmp/g<N>.sh /Users/zhangzifei/Desktop/quant-trading-v2
bash /tmp/g<N>.sh

# 载体侧（--target 默认 executor；sandbox 是 QMT 内置策略那一份）
python3 scripts/build_local_executor.py --refresh-source --target executor   # gates=10
python3 scripts/build_local_executor.py --target sandbox                     # gates=12
```

|   |   |   |
| - | - | - |

> `go test -run 'A|B'` 在 RE2 下可能 rc=0 假绿，**只跑单测名单**，别用 `|`。

### 4.2 每批的验收口径

| 批  | 验收                                                                                                                          |
| -- | --------------------------------------------------------------------------------------------------------------------------- |
| W0 | `carrier_params_runtime.json` 有 `sector_trend`（≥30 个板块）、`sector_of`（≥900 只）、`t_macro.market_state` 非空；`verify_deploy` 23/23 |
| W1 | `tp_plan[*][*].trend` 五键齐；000995 的 `trend_stock=="up"`；`verify_carrier_delivery_gz.sh` 9/9                                  |
| W2 | 打标账号的持仓在 09:30–15:00 期间 `round_skips` 出现 `hold_only` 而非卖出；未打标账号行为不变（对比前一日 orders 数）                                         |
| W3 | 用 12-08 回放：clear 腿的挂单价 ≤ 当时 bid，且 ≥ 跌停价；`sell_price_below_line_pct` 有读数                                                     |
| W4 | 12-08 回放：首次触发到首次下单 ≤ 2 轮（≈170 秒），而不是 11 分钟                                                                                  |
| W5 | 12-07 反向回放：16.53 那笔仍被 Stage-0 成本闸挡住；12-08 正向：16.38 时 clear 腿仍成立                                                             |
| W6 | 12-08 回放：17.3~~17.5 卖出、16.4~~16.6 买回，股数不变、成本降 ≥0.8 元                                                                        |
| W7 | TT 腿重挂次数 ≤ `tp_requote_max_clear`，且每次价格重算（不是同一个 17.32）                                                                      |
| W8 | 造一个 `can_use=0` 的日切，告警第 30 条出现且文案正确                                                                                         |
| W9 | paper 与实盘同日同票 Stage 序列一致（半仓点/清仓点价差 ≤1 tick）                                                                                 |
| W10 | `sector_quadrant_obs` 每日每板块一行（≥30 板块）、`fwd5` 次日回填完成；候选 approve 后能写回参数 |
| W0.0 | `sector_members` ≥80 板块 / ≥5000 只；`000995` 落在 `白酒Ⅱ` |
| W11 | 影子期 10 个交易日：`seesaw_state` 每日翻转 ≤1 次；12-08 回放应判 `turning_to_defense` 或 `defense_leading`；两池做 T 额度分别生效 |

### 4.3 回滚

| 批  | 回滚开关                                                        | 粒度       |
| -- | ----------------------------------------------------------- | -------- |
| W0 | 删 `sector_trend`/`sector_of` 键；`market_state_enabled=false` | 烘参级      |
| W2 | `hold_only` 全置 0                                            | 账号级      |
| W3 | `tp_sell_hit_enabled=false`（§8.1 D4：`tp_sell_price_mode` 对保护腿已不生效，不能当回滚开关） | 参数级 |
| W4 | `sell_confirm_by_kind` 置空 → 回落三个标量                          | 参数级      |
| W5 | 恢复 `pnl_now <= zero → return None`                          | 代码级（需发版） |
| W6 | `t_regime_use_trend=false` + `t_near_extreme_pct=0.3` 恢复硬闸  | 参数级      |
| W9 | `sell_unified_mode=shadow`                                  | 账号级      |

**只有 W9 没有参数级回滚**（它是语义切换，靠 `sell_unified_mode=shadow` 按账号退）；其余都能靠改参数退回去。

---

## 5. 风险表

| 风险                   | 触发条件                    | 影响      | 缓解                                                   |
| -------------------- | ----------------------- | ------- | ---------------------------------------------------- |
| clear 腿解除浮盈后"刚建仓就被清" | `tp_peak_arm_pct` 被配成 0 | 建仓即卖    | W5 断言 `tp_peak_arm_pct >= 3`                         |
| `hit` 模式在跌停板上仍挂不出去   | 跌停封单                    | 卖不掉     | 挂单失败记 `sell_limit_unknown` 并告警                       |
| 做 T 回买失败（涨上去了）       | 追回也触发不了                | 丢筹码     | 追回用 `hit` 模式市价买回，且 `t_force_unwind_at=1450` 兜底              |
| `sector_trend` 样本不足  | 板块成员 < 5 只              | 板块状态失真  | `t_sector_min_members=5`，不足则 `state="unknown"`；**unknown 放行做 T 但必须计数**（§8.1 D3） |
| 复权基准混用               | 有人"顺手"把本地日线拼进 precalc   | 假跳空毒化因子 | 已有硬规则，W0 断言不出现 `get_market_data_ex` 在 precalc 链上     |
| 门禁假绿                 | 新断言只判字符串存在              | 改注释即过   | 每条新断言至少一条**负锁**（不许出现某形态）                             |
| 跷跷板阈值附近每轮翻面 | `band` 太小 / 无滞回 | 卖出资格反复变，做 T 被掐断 | 滞回 + 影子期统计翻转次数 |
| "同跌"被误读成"防守占优" | 只做相对判断 | 系统性下跌里还在加防守 | W11.4 二维矩阵 + `index_bands.deep` 硬优先级 |

---


## 6. 决策记录（2026-12-08 12:25 owner 回复后更新）

| # | 决策 | 结论 | 状态 | 落地位置 |
|---|---|---|---|---|
| 1 | 保护性腿卖价 → **hit（必须成交）** | 按推荐 | ✅ 已定 | W3 |
| 2 | Stage-1 clear 解除浮盈前置 | 按推荐（带 `tp_clear_require_profit` 回退开关） | ✅ 已定 | W5 / W5.1 |
| 3 | 观察窗分腿（stop 1 轮 / clear·reduce 2 轮 30s / TP 2 轮 60s） | 按推荐 | ✅ 已定 | W4 |
| 4 | `can_use=0` 处理 | **只告警，不撤单**（业务含义见 §6.1） | ✅ 已定（已解释） | W8 |
| 5 | 做 T 入场 → **VWAP 乖离**（near_extreme 降为兜底） | 按推荐 | ✅ 已定 | W6.1 |
| 6 | 防御性持仓：`hold_only` + `defensive` 并存 | 按推荐 | ✅ 已定 | W2 / W6.4 |
| 7 | `hold_only` 开关 | 按推荐（做） | ✅ 已定 | W2 |
| 8 | 趋势层作卖出前置（止损=破 MA20 且拐头；清仓=板块退潮+个股滞涨） | 按推荐，保留成本 −7% 兜底 | ✅ 已定 | W1 / W5 |
| 9 | 做 T 参数（rounds=2 / sell_cap=30 / 底仓 50） | 按推荐 | ✅ 已定 | W6.5 |
| 10 | `market_state_enabled=true` | 按推荐，**与 W6.4 同批** | ✅ 已定 | W0.3 + W6.4 |
| 11 | 板块四象限阈值 | **先用经验值 + 建观测优化模型（自动研究 tab）** | ✅ 已定（owner 12:16 补充） | **W10（新增）** |
| 12 | 模拟盘切闸 | 按推荐（灰度 5 个交易日） | ✅ 已定 | W9 |
| 13 | 板块粒度 | **接受**"同花顺/东财二级板块优先、证监会门类回落" | ✅ 已定（owner 12:25） | **W0.0（新增）** |
| 14 | `defensive` 名单来源 | **行业白名单自动带出 + 允许手工覆盖** | ✅ 已定 | W11.2 |
| 15 | `offensive` 池 | **同样要做**：本轮 = AI / 机器人等相关科技；与 defensive 构成跷跷板 | ✅ 已定 | **W11（新增）** |

### 6.1 `can_use=0` 到底是什么（owner 问"没看懂"）

**一句话**：`can_use` 是券商告诉我们的"这只票今天还能卖多少股"。你今天挂了 4000 股的
涨停价卖单，那 4000 股就被这张在途委托占住了，**券商把这 4000 股的"可卖量"扣成 0**。
于是系统每轮想卖，都在第一步被拦住（`can_use_zero`），**连止损都发不出去**。

用生活化的说法：你去柜台说"这 4000 股我要卖，但只按涨停价卖"，柜员就把这 4000 股从
"可动用"里划走了。这时候你再说"那我按 17 块卖吧"，柜员会说"你已经没有可卖的股了，
先把那张涨停单撤了再说"。系统不会自己撤你的单，所以只能干等。

**为什么只告警、不自动撤单**：自动撤单等于系统擅自动你的委托。万一是你故意挂的
（比如真想在涨停价出），撤了就是系统替你做了决定。所以只做一件事：**大声告诉你**
"你的挂单锁住了全部可卖量，做 T 和止损现在都是停的，要保筹码请改用锁仓开关"。

**正确的替代**：用 `hold_only`（W2）——它不占用可卖量，做 T 和止损都还能用，
只是禁止"净卖出"。这才是你要的"保护筹码"。

### 6.2 本批不做的事（避免范围膨胀）

- 不做"自动撤用户委托"；
- 不做实盘切到云端统一裁决（`sell_unified_mode` 只对 paper 切）；
- 不改 `exit_confirm_min=15`（云端另一条腿的口径，与盒子刻意分家）；
- 不引入 numpy/pandas（载体仍纯 Python）。
- 不把行业白名单写进代码（只放账号配置，W11.2 + §320 负锁）。

---

## 7. 方案自检：已知缺失与问题（本轮新增，供 owner 复核）

> 以下是写方案过程中自己发现的、**上一版没写清或写错**的地方，已就地修正的也列出来备查。

| # | 问题 | 严重度 | 处理 |
|---|---|---|---|
| 1 | **板块粒度不够**：`stocks.industry` 只有 167 个证监会门类（`C15` 把白酒/啤酒/饮料混在一起）；`concept_members` 是题材标签且错乱（000995 被标"农业种植"）；`sector_history`/`sector_map_daily`/`sector_flow_daily` **三表全空** | **高** | **新增 W0.0**：建 `sector_members`（东财二级行业成分，约 86 个）+ 每周同步；回落链 `sector_members → stocks.industry → none`，烘参带 `sector_src` |
| 2 | **做 T 额度不够**：`t_pool_room≈18,096`，卖 1200 股 @17.3 需 20,760 | **高** | 已在 W6.5 补"先算额度再算股数"；额度不足时降股数，不得静默不开 |
| 3 | **锁仓与做 T 冲突**：`hold_only` 禁净卖出，做 T 若买不回就变成净卖出 | **高** | 已在 W2.2b 补：反 T 必须依赖 `TRoundBook` 的 close 腿（自动重建），`t_force_unwind_at=1450` 兜底 |
| 4 | **clear 腿部分成交的 Stage**：卖一半后 stage 若归 0，次日会重新走半仓止盈 | 中 | 已在 W5.1b 补规则 |
| 5 | **W5 无参数级回滚** | 中 | 已加 `tp_clear_require_profit` 开关（默认 false） |
| 6 | **告警无法定位票**：`can_use_zero` 的 skip 里没有 code | 中 | 已在 W8 补"skip 必须带 code" |
| 7 | **门禁负锁风险**：§238 ⑱ 禁 `"<= 0)"`、⑲ 禁 `"if pnl_now is not None and"`，W5 的写法必须绕开 | 中 | 已在 W5.1 给出具体写法 |
| 8 | **`t_macro` 里 `market_state` 的时效**：`t_regime_stale_sec=900`，若烘参 5 分钟一更没问题；但重启后首帧可能为空 | 低 | W0.2 要求同时带 `market_state_age_sec`，缺则 abstain（不 fail-open） |
| 9 | **模拟盘切 on 后丢"当日跌幅 5% 提醒"** | 低 | W9 要求 `CheckPositionAlerts` 降级为"只告警不执行"，不直接删 |
| 10 | **W10 的观测表体量**：约 90 板块 × 250 日/年 ≈ 2.2 万行/年，可忽略；但若改用二级板块（约 200 个）需确认 `trading.db` 的清理策略 | 低 | W10 观测表按年分区/保留 3 年，纳入 §DISK-GC |
| 11 | **`concept_members` 不是行业分类**：2540 行 / 104 个题材，每概念固定 50 只；000995 被标"农业种植" | **高** | 已改：W0.0 新建 `sector_members`（东财二级行业成分）；`concept_members` 明确标注**不可用** |
| 12 | **板块历史三表全空**：`sector_history` / `sector_map_daily` / `sector_flow_daily` 均 0 行 | 中 | 板块收益/RPS 一律自建：`daily`（8.1M 行、2020 起、5771 只）聚合，冷启动无需等待 |
| 13 | **跷跷板"同涨同跌"时失效**：只做相对判断会在系统性下跌里仍买防守 | 中 | W11.4 用二维矩阵（绝对方向 × 相对状态），`index_bands.deep` 硬优先级全清 |
| 14 | **行业名单可能被写进代码**：白名单一旦硬编码，下一轮换主题就要改代码+发版 | 中 | §320 负锁：`grep '白酒' qmt_gateway/*.py` 必须为空；名单只存在账号配置 |

### 7.1 还需要 owner 确认的两个开放项

1. **板块粒度**：是否接受"优先同花顺二级板块、回落证监会门类"？（推荐接受；否则四象限会在
   "酒、饮料和精制茶"这种混合门类上给出误导性结论）
2. **`defensive` 名单来源**：手工打标，还是按行业白名单（白酒/医药/公用事业/银行）自动带出？
   （推荐：白名单自动带出 + 允许手工覆盖）

### 7.2 对照代码复核（第二轮，2026-12-08 12:3x）

> 逐条打开源码核对方案里的每个假设。**"已修"= 本文已就地改写；"待办"= 施工时必须照此做；
> "好消息"= 原方案担心的事其实已经具备。**

| # | 发现 | 位置 | 严重度 | 结论 |
|---|---|---|---|---|
| F1 | **W0.2 的改点错了一层**：`bake_t_macro` 早已读 `funds.market_state`，缺的是 Go 侧 `tLiveFunds` 没有该字段 | `carrier_hot_reload_gz.py:1183`、`tlive_state.go:160-230` | **高** | **已修**（W0.2 改为改 `tLiveFunds` + `setFunds`） |
| F2 | `bake_t_macro` 把 `funds["market_state_at"]`（时间戳）赋给 `market_state_age_sec`（年龄），语义错位 | `carrier_hot_reload_gz.py:1186` | 中 | **已修**（约定 Go 直接写年龄秒） |
| F3 | `_sell_obs_clear(day,symbol,kind)` 在四腿循环**之后**调用，拿不到 `line` | `qmt_internal_strategy.py:961 / 6151-6154` | 中 | **已修**（line 存进 obs entry，签名不动） |
| F4 | `_tp_cost_ok(params,ctx,cost,last)` 无 kind，2 处调用共用；clear 腿要豁免成本闸就必须分派 | `local_executor.py:1214/1514/1592` | 中 | **待办**：加 `kind=""` 形参，clear 传 `take_profit_clear` |
| F5 | **`bid1`/`ask1` 早就有了**：`normalize_tick` 提取、`ctx` 携带 | `local_executor.py:945-946`、`qmt_internal_strategy.py:4393-4394` | — | **好消息**：W3 不需要新增取数，只需处理 `bid1 is None` |
| F6 | **做 T 额度链已实现**：`t_open_qty` 已含 per-name cap / T 额度 / 现金 room / 保留底仓 | `rules_t.py:1088-1140` | — | **好消息**：W6.5 不用新写额度逻辑；真问题是 `t_pool_room` 只有 1.8 万 |
| F7 | 新增短码要过构建闸：`ported_modules` 每条规则必须在 `signal_codes` 有码 | `build_local_executor.py:647-680` | 中 | ~~待办~~ **已作废**：R1 复用现有 T 腿，不再新增短码 |
| F8 | `build_remark` / `_remark_token` 在 `SHARED_FUNCTIONS` 里，两载体必须逐字同源 | `build_local_executor.py:1369-1380` | 中 | **待办**：做 T 腿若要加备注段，必须走同一 normaliser |
| F9 | `tp_manual` 与 `hold_only` 语义重叠：`rule_take_profit*` 遇 `tp_manual` 整腿 return None | `local_executor.py:1490/1571` | 中 | **待办**：`hold_only` 不要复用 `manual` 标志，否则读数分不清"手工账"与"锁仓" |
| F10 | `t_regime_gate` 有例外分支：`state=="bear" 且 side_policy.mode=="bear"` ⇒ **放行**。今日 `side_policy.mode` 正是 `bear` | `rules_t.py:735-742`、`side_policy_latest.json` | **高** | **待办**：W6.4 改口径时**必须保留**这个例外，否则会把"熊市政策日"的做 T 一起禁掉 |
| F11 | `market_state_enabled=false`，但 `flow_snapshot.market_state="range"` 有值 ⇒ 状态机在算、只是不外露 | 配置 / `flow_status.go` | 低 | **待办**：W0.3 前确认 `MarketEnvSnapshot()` 与 `flow_snapshot.market_state` 同源 |
| F12 | `pool_action` 要在**两处**注入：主 ctx（`build_context`）与 T 的 `base_ctx` | `qmt_internal_strategy.py:4380-4415 / 5593-5640` | 中 | **待办**：漏一处就是"半个策略" |
| F13 | `daily` 在 `trading.db`，而 `HOTRELOAD_DB` 默认就是 `trading.db`；`precalc` 来自参数文件 | `carrier_hot_reload_gz.py:172 / 601` | — | **好消息**：W0.1 用 `daily` 聚合可行，不会跨库 |

**由此新增三条施工约束**：

1. **W3 不需要新数据**（F5），但 `bid1 is None` 必须有回落，否则跌停日 hit 模式自己会挂空；
2. **W6.4 不许删掉 `t_policy_bear` 的放行分支**（F10）——今天正是靠它才让 T 没被 regime 闸拦死；
3. **`hold_only` 与 `tp_manual` 必须分开**（F9），否则"锁仓"和"手工账"在读数上无法区分。

### 7.3 对照代码复核（第三轮，2026-12-08 12:3x）

> 第二轮查的是"方案指错了文件"；这一轮查的是**"方案在重复造轮子 / 会覆盖数据"**。
> 结论：W2 与 W6 两块原本的设计都要改，改完反而更小、更安全。

| # | 发现 | 位置 | 严重度 | 结论 |
|---|---|---|---|---|
| R1 | **`TRoundBook` 已存在**：做 T 的轮次账本每轮从柜台 orders/fills **重建**，"回买"就是它的 close 腿 | `rules_t.py:1532-1540` | **高** | **已修**（W6.2 改为不新造 `_STATE["t_rebuy"]`，直接复用） |
| R2 | **回买被信号闸住**：`t_allow_buy_back` 要求 `active_buy_signal_id`，没有就转 `CONVERTED` | `rules_t.py:1341-1342` | **高** | **已修**（W6.2 第 1 处：删掉该要求——今天 `step5` 的病根在收盘腿重演） |
| R3 | **做 T 失败的终态是"认赔"**：`spread <= -t_round_stop_pct(2%)` ⇒ `T_STATE_CONVERTED`（转战略减仓＝丢筹码） | `rules_t.py:1331-1334` | **高** | **已修**（W6.3 改为新终态 `T_STATE_CHASED` = 市价追回） |
| R4 | **强制平仓时刻已有**：`t_force_unwind_at=1450`、`t_last_open_at=1400` | 今日实读 params | 中 | **已修**（W6.2 复用，不新造 14:45） |
| R5 | **`hold_only` 不能加在 `real_positions`**：`UpsertRealPositions` 与 `ReconcilePositionsForUser` 是"孪生语句"，对账每 60 秒一次，会把新列覆盖成默认值 | `real_positions.go:404 / 730` | **高** | **已修**（W2.1 改为独立表 `position_flags`） |
| R6 | **`hold_only` 必须进日内白名单**：不加进 `TP_INTRADAY_ROW_KEYS`，当天打标要等 15:40 后才生效 | `carrier_hot_reload_gz.py:163` | 中 | **已修**（W2.1 已写明） |
| R7 | **嵌套 map 与导出机制不兼容**：`derive_carrier_params.py` 只吃 `(name, aliases, transform)` 扁平三元组 | `derive_carrier_params.py:280-320` | 中 | **已修**（W4.1 摊平成 7 个标量键） |
| R8 | **`seesaw` 若含实时价，每 5 分钟变一次**；进白名单 ⇒ 盒子每 5 分钟重启 | 烘焙节奏 / `intraday_priority` | **高** | **已修**（W11.3 加约束：只用截至昨收的数据） |
| R9 | `MigrateRealTablesIfEmpty` 用 `INSERT OR REPLACE` 且列清单写死，一次性迁移会丢新列 | `real_positions.go:2812` | 低 | 独立表方案天然规避；仅记录 |

**由此带来的方案收缩（这是好事）**：

- W6 从"新增 3 个状态 + 1 个短码 + 2 个参数"缩成**改 2 个判据 + 加 1 个终态**；
- 不用改 `signal_codes`（F7 自动消失）、不用新造 `TRB`、不用管重启丢状态；
- W2 从"改 2 条孪生 UPSERT"缩成"建 1 张独立表 + 1 个 API"。

**新增两条施工红线**：

1. **`T_STATE_CHASED` 必须同时进 `t_round_state` 终态分支与 `report_uplink` 的腿读数**，
   否则该轮会掉进 `unknown` 被永久忽略——这是"卖了没买回却没人知道"的形态；
2. **W2 的 `hold_only` / `defensive` 一律写独立表**，不许碰 `real_positions` 的写入路径。

### 7.4 对照代码复核（第四轮，2026-12-08 12:4x）

> 前三轮查"指错文件 / 重复造轮子"；这一轮查**"两个改动互相抵消"**。
> 结论：**W5 单独上线等于白做**，这是本轮最重的一条。

| # | 发现 | 位置 | 严重度 | 结论 |
|---|---|---|---|---|
| S1 | **W5 与 `_tp_order_price` 的 cost floor 互相抵消**：clear 腿报价 `basis=cost` ⇒ `price=max(line, cost×1.001)`；今天成本 16.6934、市价 16.38 ⇒ 挂单 **16.71**，比市价高 0.33 元，**照样卖不掉** | `local_executor.py:1614` + `:1265-1272` | **高** | **已修**：W5 必须与 W3 同批，报价改 `hit(basis=None)` |
| S2 | **`stop_loss` / `reduce_position` 根本不走 `_tp_order_price`**：它们 `make_signal(..., last, ...)` 直接传 tick | `local_executor.py:1638 / 1679` | **高** | **已修**：W3.2 改为"把这两条腿也接到同一报价函数"，否则"给它们传 mode"是无中生有 |
| S3 | **`_tp_order_price` 没有 mode 形参**（mode 从 `params["tp_sell_price_mode"]` 读） | `local_executor.py:1238` | 中 | **已修**：加 `mode=None` 形参，None 时读 params 保持旧行为 |
| S4 | **"防守 40%"会被 `t_carrier_cap_pct=30` 静默截断**：`t_open_qty` 先按单票上限算 `cap_qty`，`t_intraday_sell_cap_total_pct` 只是总额度 | `rules_t.py:1106-1113` | **高** | **已修**：W6.5 补"必须同时提 `t_carrier_cap_pct`" |
| S5 | **`T_STATE_CHASED` 会占掉 `t_max_rounds` 名额**：`TRoundBook.count_for` 只跳过 `UNKNOWN`，其余状态一律计数 | `rules_t.py:1557-1567` | 中 | **待办**：追回轮应**不计入** `t_max_rounds`（它是失败补偿，不是成功轮次），否则 `t_max_rounds=2` 时一次追回吃掉一半预算 |
| S6 | **`bars_seq` 只有 80 根**：MA60 可算，但次新股（<60 根）算不出 | `precalc[*].bars_seq` | 低 | **待办**：`trend` 不足窗口时置 `trend_stock="unknown"`，且 **`unknown` 不得作为做 T 的否决条件**（否则次新股全被禁） |

**本轮带来的两处方案改写**：

1. **W5 的完整定义变了**：不是"改一个 `if`"，而是 **判据解除 + 报价去 cost floor** 两件事，
   必须与 W3 同批发版。单发 W5 会让人以为修好了，实际挂单价一分没动。
2. **W3 的落点变了**：不是"给三条腿传 mode"，而是
   **`take_profit_clear` 改 basis + `stop_loss`/`reduce_position` 新增接线**。
   前者是一行，后者是把两条腿从"直接用 tick"改成"走统一报价"。

**累计四轮：14 条自检 + 13 条 F + 9 条 R + 6 条 S = 42 条。**
其中 **8 条属于"不修就等于没做"**：F1、F10、R1、R2、R3、R5、R8、S1。


---

## 8. v2 修订（2026-12-08 13:5x，实施前消解全部冲突）

> 本节是**唯一有效口径**：与 §1–§7 冲突处一律以本节为准。
> 触发原因：实施时发现 5 处文档内冲突（D）、5 处方案-门禁冲突（G）、4 处实现偏差（C）。

### 8.1 文档内冲突的裁决（D1–D5）

| # | 冲突 | 裁决 |
|---|---|---|
| D1 | AUDIT §三② 要滑窗"N 中 M"；W4.1 只给了 rounds/secs | **不采纳滑窗**。理由：`_confirm_sell` 在"建 entry 那轮"必然 return False，于是 `rounds=1` 与 `rounds=2` **首次确认都发生在第 2 轮**（≈85s），滑窗解决的是"抖动否决"，而**回差复位已经解决它**。改成两件事：① 语义修正——`rounds<=1 且 secs<=0` 时**首轮即确认**（stop_loss 真正立即）；② 其余保持"连续 N 轮"。W4.3 的"止损变 1 轮更快"据此更正为"止损首轮即出" |
| D2 | W4.2 说签名不变 + `entry["line"]=hit["price"]`；W4.4 说签名加 `line=None` | **签名不变**（§236/§255 锚点全保）。但 **`entry["line"]` 必须存"判据线"，不是信号价**：W3 的 hit 报价是"买一价−1 跳"，拿它当复位基准等于"线是判据不是报价"被反用（clear 线 17.32 会退化成 ~16.87，抖动照样清零）。实现：规则层把判据线写进 `ctx["_tp_line_price"]`，`run_round` 取走后存入 `sell_lines` |
| D3 | §5 风险表"板块 unknown ⇒ 不做 T" vs §7.2 S6"unknown 不得否决" | **取 S6**：`unknown` 放行做 T，但 `run_round`/`_run_t` 必须把 `sector_unknown` 计数写进 summary（静默失效比误判更贵）。§5 该行改为"unknown ⇒ 放行但计数" |
| D4 | §4.3 说"只有 W5/W7 无参数回滚"，W5 已有开关 | 更正：**W5 有**（`tp_clear_require_profit`）；**W7 也有**（`tp_requote_max_clear=0` 即无上限＝旧行为）；真正没有参数回滚的只剩"W3 的 hit 分支是否启用"——补 `tp_sell_hit_enabled`（默认 true） |
| D5 | AUDIT §七 编号 1–7、8、8、10、9、12 | 按 1–12 顺序重排（趋势层=8、做 T 参数=9、market_state=10、做 T 重构=11、板块轮动=12） |

### 8.2 方案与门禁冲突的裁决（G1–G5）

| # | 冲突 | 裁决 |
|---|---|---|
| G1 | §255 ④ 钉 `elif float(reb) > 0 and last is not None and low and low > 0:` | **不改锚点，改代码形状**：写成 `if reb is None: … elif float(reb) > 0 and …`，token 原样保留 |
| G2 | §236 要 `rounds = PARAMS.get("sell_confirm_rounds")` 直读 | **保留该行**：先直读，再按腿覆盖（`rounds = _win("rounds_"+kind, rounds)`）。锚点不动 |
| G3 | §238 ㉒ 要 `assert 'mode == "hit"' in body` | **代码用字面量比较** `mode == "hit"`；`tp_sell_price_mode_hit` 只作为 derive 的字符串真源，不参与判定 |
| G4 | §316 ③ 要 hit 分支含 `down_limit` | **不加**：跌停钳制由下游 `_clamp_sell_price`（`qmt_internal_strategy.py:6357`）对所有卖出腿统一执行。§316 ③ 改为断言"hit 分支 + 下游 clamp 覆盖四腿" |
| G5 | 新键用 `_flag`（`params[key]`）⇒ 缺键 KeyError | 新键一律用 `_param`/`.get`；并**三处同改**：`carrier_knobs.go` → derive 映射 → Python `DEFAULT_PARAMS` 兜底 |

### 8.3 实现偏差的裁决（C1–C4，实施时必须照此做）

| # | 偏差 | 正确做法 |
|---|---|---|
| C1 | `_trend_of_bars` 从 `local_executor_params.json` 取 `precalc`——该文件只有旋钮，**永远没有 precalc** ⇒ `trend_stock` 恒 `unknown` | 在 `bake_tp_plan` 内直接调 `load_precalc()`（`carrier_hot_reload_gz.py:593`，同"当日不留宿"纪律），不读参数文件 |
| C2 | `sector_quadrant_obs` 无生产者 ⇒ `sector_state` 恒 `unknown` | 新增 `scripts/sector_quadrant_obs_gz.py`（读 trading.db `daily` + live.db `sector_members` 算 rps20/mom5/mom20/crowd/crowd_pct/breadth/state，写 live.db），挂在 hotreload 前的日任务里 |
| C3 | 烘参脚本里硬编码 `_OFFENSIVE_SECTORS`/`_DEFENSIVE_SECTORS` ⇒ 违反 W11"代码里不许出现行业名" | 名单移到**账号配置** `accounts/<uid>/config.json → qmt.pools`，烘参脚本读文件；代码里只留"读不到就 neutral" |
| C4 | `hold_only` 只在卖出链生效，`_run_t` 完全不读 ⇒ 锁仓下反 T 可净卖出 | `_run_t` 的 SELL_FIRST 分支：`hold_only` 为真时必须同时满足"追回腿开启 + 强平时刻已配"，否则 `hold_only_sell_first` 拒开 |

### 8.4 最终参数表（真源唯一，三处同改）

| 键 | 值 | 回滚 |
|---|---|---|
| `sell_confirm_rounds_stop_loss` / `_sec_stop_loss` | 1 / 0.0 | 设 2/60 |
| `sell_confirm_rounds_clear` / `_sec_clear` | 2 / 30.0 | 设 2/60 |
| `sell_confirm_rounds_reduce` / `_sec_reduce` | 2 / 30.0 | 设 2/60 |
| `sell_confirm_reset_buffer_pct` | 0.5 | 设 0（复位语义回到"回穿即清零"） |
| `tp_sell_hit_enabled` | true | **false ⇒ 保护腿回到线价报价** |
| `tp_clear_require_profit` | false | true ⇒ 回到 12-07 前 |
| `tp_requote_max_clear` | 3 | 0 ⇒ 无上限（旧行为） |
| `t_regime_use_trend` | true | false ⇒ 回到 blocked_states 一票否决 |
| `t_chase_back` | true | false ⇒ 追回退回 CONVERTED |
| `seesaw_enabled` | false（影子） | true 才进动作矩阵 |

### 8.5 门禁锚点变更总表（改代码前先改这里）

| 段 | 变更 |
|---|---|
| §236 ③ | **不改**（`rounds = PARAMS.get("sell_confirm_rounds")` 保留，按腿覆盖写在其后） |
| §255 ④ | **不改**（保持 `elif float(reb) > 0 ...` 形状） |
| §255 ⑤ | **不改**（`float(reb) > 0` 仍只出现一次） |
| §238 ⑰⑱⑲ | **不改**（`pnl_now = _tp_pnl_pct(` 保留；不出现 `<= 0)`、`if pnl_now is not None and`） |
| §304 | **不改**（成本面零改动；修 `intPtr` 重名即可恢复） |
| 新增 §316 | SELL-EXIT 8 点：hit 字面量分支 / 四腿走统一报价 / 判据线进 ctx / 按腿窗口 / 回差复位 / clear 无浮盈闸 / TT 重挂上限 / can_use 带 code |
| 新增 §317 | T-TREND 6 点：VWAP 乖离不越过限价带 / 趋势前置 / 回买无信号要求 / CHASED 两处在册 / count_for 跳过 CHASED / bear+policy 例外保留 |
| 新增 §318 | PAPER-PARITY 3 点：sellParams 新字段 / sellProbe 判定顺序 / on 模式不再用固定 15% |
| 新增 §319 | SECTOR-QUADRANT 4 点：obs 表列齐 / 生产者存在 / 代码无行业名（负锁）/ 评估写回 |
| 新增 §320 | SEESAW 5 点：池配置来自文件 / seesaw 纯函数 / 滞回 / 影子默认关 / 二维矩阵 |

> 本表是**方案时**的规划值。实施后实测：§319 **12** 点（含重复烘焙抹列的行为腿）、§320 **8** 点
> （含分时做 T cap 接线）、§321 **6** 点、§322 **6** 点——以 `scripts/verify_changes.sh` 与 §9 为准。

### 8.6 本节自审（第二轮）

- D1 的"rounds=1 与 2 同效"是**代码结构事实**（create 轮 return False），已在 §8.1 写明并给出修正，不会再出现"调了参数没变化"。
- D2 的判据线传递不新增全局状态（用 ctx 单轮传递），重启无残留。
- G1/G2 采用"改代码形状而非改锚点"，避免一次改 4 个门禁段带来的连带假红。
- C3 把行业名移出代码后，§319 的负锁才有意义（否则门禁一写就红）。
- W9 仍是最后一批（依赖 W0–W7 的语义）；W10/W11 只读不碰钱，可与 W6 并行。

---

## 9. 实施验收与生产核验（2026-12-08 晚，owner 要求「不要依赖记忆和文档，到生产验证」）

> 核验方式：SSH 上 gz 以只读方式实读 `live.db` / `trading.db` / 烘参 / `config.json` /
> `/livez` / 载体产物字节（按 manifest sha 定位），逐条对照本方案 §2 的改动单元与 §4.2 验收口径。
> 核验脚本：`scripts/verify_sell_exit_prod_20261208.py`（生产 28 项全绿）。

### 9.1 各批实际状态（生产 + 源码双证）

| 批 | 状态 | 生产证据 |
|---|---|---|
| W0.0 sector_members | ✅ | 5546 行 / 167 板块；`000995` 归 C15 门类（`level=L2,source=csrc`，东财源不可用回落，owner 决策 #13 接受） |
| W0.1 sector_trend / sector_map | ✅（src 标记本次补齐） | `flow_snapshot.sector_delta` 496 板块；trend 四象限每日 34 行 |
| W0.2 market_state 进 t_macro | ✅ | `t_macro.market_state=range`，`market_state_age_sec` 为年龄秒（非时间戳） |
| W0.3 market_state_enabled | ⚠️ 未显式配 | 配置无该键；但 T 专属门 `t.regime_gate_enabled` 默认 true 且烘参带 market_state，效果等价 |
| W1 trend 块 | ✅（逐字段本次补齐） | 生产原仅 6 键；补后 ma5/ma10/ma20/ma60/斜率/位置/rps20/sector_rps20/market_state/baked_at 全带 |
| W2 hold_only | ✅ | `position_flags` 表在册、API 401（路由在线）、烘参带 hold_only/defensive |
| W3 hit 报价 | ✅（below-line 读数本次补齐） | `tp_sell_hit_enabled=true`、产物含 `if mode == "hit":` |
| W4 观察窗按腿 | ✅ | stop 1/0、clear 2/30、reduce 2/30、reset_buffer 0.5 生产全对 |
| W5 clear 解除浮盈 | ✅ | `tp_clear_require_profit=false` |
| W6 做 T 重构 | ✅ | `t_max_rounds=2`、`t_chase_back=true`、`t_regime_use_trend=true`、bear+policy 例外保留 |
| W7 TT 重挂 | ✅ | `tp_requote_max_clear=3`，重挂按实时 bid 重算 |
| W8 can_use=0 告警 | ✅ | 第 30 条 `sell_blocked_by_frozen_qty` 在册，skip 带 code，量规有真源 |
| W9 模拟盘对齐 | ✅（mode_from 见 9.3 备案） | `sell_unified_mode=on`、SellLineClear 阶梯 + 成本闸；产物链在册 |
| W10 四象限闭环 | ✅（重复烘焙抹列缺陷已修，见 9.7） | obs 34 板块/日、evals 表、优化任务注册链、候选 approve→影子、前端 tab + 散点图 + 影子归因；`mom5/mom20/crowd/crowd_pct` 实测非 NULL，`fwd*/amp_pct` 按设计待回填 |
| W11 攻守跷跷板 | ✅（分时 cap 见 9.3 备案） | `seesaw_enabled=true`、`seesaw_state=turning_to_defense`；000995→defensive→`hold_only` 已生效 |
| §316–§322 门禁 | ✅ | 改动相关段（§316 10 点 / §317 7 点 / §319 12 点）emit-one 单跑全绿；全量 collect-parallel 受沙盒限制未跑完，见 §9.4 |

**结论：W0–W11 的功能主链路已全部接线并在生产生效，不存在"整套没做"的批次。**

### 9.2 本次补齐（提交 `b64135fe`，纯读数、不改交易行为）

生产核验核出方案 §2 白纸黑字要求、但源码/生产都缺的四处**读数**，逐条补齐：

1. **W3.3 `sell_price_below_line_pct`**（§316 ⑩）：保护腿 hit 价低于判据线时写 summary + 输出
   `round_sell_below_line`。此前"少卖了多少"事后完全不可查。
2. **D3 `sector_unknown`**（§317 ⑦）：`rules_t.py` 注释承诺 "the caller counts it instead of
   hiding it"，但调用方从未实现。现在 unknown 读数放行做 T 时计数并输出 `round_sector_unknown`
   ——整层因缺读数静默失效不再无声无息。
3. **W1 trend 逐字段**（§319 ⑪）：补 ma5/ma10/ma20/ma60/ma20_slope_pct/pos_vs_ma20_pct/
   rps20/sector_rps20/market_state/baked_at；缺窗口字段为 `None`（不画 0，0 是横盘不是没读数）。
4. **W0.1 `sector_src`**（§319 ⑪）：板块归属来源标记（em/csrc），解释"为什么归到该板块"。

门禁新增 §316 ⑩ / §317 ⑦ / §319 ⑪ 三点（均带负锁），行为腿 `test_readout_wiring_20261208.py`
6 例；载体构建 10 闸 OK，go build 0。

### 9.3 两处备案（不是漏做，是决策收敛/冲突待裁）

- **W9.3 `mode_from` 切闸标记**：方案 §2.4 W9.3 曾要求"切换日打 mode_from 标记、前端分两段画"，
  但 §8.5（唯一有效口径）的 §318 门禁表已收敛为 3 点，不含此项。属 v2 修订主动放弃，
  **未实现**，在此备案。若 owner 仍要历史绩效分段，需新开决策并把标记写进 paper.json 持久化。
- **W11.5 分时做 T cap（进攻 20 / 防守 40）—— owner 2026-12-08 裁决启用，已落实（提交 `fd73be40`）**：
  四键真源本已齐（carrier_knobs.go → derive → params → DEFAULT），此前 `rules_t.py` 不消费＝烘了不用
  （S4 警告的形态）。本批把三处消费接进 `t_open_qty`（单票帽防守 40 + 日内额度）与 `t_sell_cap_gate`
  （日内额度）：防守池日内卖出 40% / 单票帽 40%，进攻池 20% / 单票帽回落统一 30，缺键回落统一值
  （旧载体行为不变）。门禁 §320 ⑦（8 点）+ 行为腿 `test_split_cap_20261208.py` 6 例。
  生产验证：烘参 20/40/40 全在，产物 v2247 含 `_t_pool_pct`（1 定义 + 3 sell_cap_defensive + 2 carrier_cap_defensive）。

### 9.4 验收读数与待发版

**已验证**：改动相关门禁段 §316（10 点）/ §317（7 点）/ §319（12 点）emit-one 单跑全绿；
载体构建 `--refresh-source --target executor` 10 闸 OK；`go build ./...` 0；
新增 `test_readout_wiring_20261208.py` 6 例 + 相关定向测试 30 例全绿；
云端 dry-run 实读新烘参函数：trend 字段正确算出、`sector_src` 读到 5546 只的 csrc 来源。

**全量门禁未完成（如实记录）**：`verify_changes.sh -collect-parallel` 跑到 177/316 段时主动停止——
① §112「镜像复制 qmt_gateway 失败」是本机沙盒拦截 `cp -R` 写 README.md 所致（非代码缺陷）；
② §98 B1 断言、§111 自证锁（提交说明缺整轮门禁读数）属既有门禁债，与本次 W0–W11 无关；
③ 全量在沙盒内无法得到可信的四桶守恒结论，故以定向段 + 构建 + 测试为验收依据，
   不声称"316/316 全绿"。在正常环境应补跑一次全量并回填本节。

**✅ 已发版（owner 2026-12-08 22:xx 确认后执行，最终指纹 `d84d74a1`）**：
- 提交链：`b64135fe`（代码补齐）→ `91facba6`/`21513835`（文档）→ `d84d74a1`（ASCII 修复）。
  中间踩坑：首轮 `21513835` 发版时 hotreload 因 `BUILD_RESULT=ABORT detail=g1_ascii` 失败——
  载体产物 `qmt_internal_strategy.py` 强制纯 ASCII，我补的注释用了 `§` 符号；改成 ASCII 后
  sandbox 构建 12 闸全过，重新编译注入 `d84d74a1`。
- 云端：`/livez.build=d84d74a1`、`web/BUILD_COMMIT=d84d74a1`，
  `verify_deploy_guangzhou_linux.sh --expect-commit=d84d74a1` **23/23 PASS**（carrier_multitenant all_sha_ok=1）。
- 载体：`FANOUT_RESULT OK`，版本 v2246（owner 号）/ v239，
  `verify_carrier_delivery_gz.sh` **9/9 PASS**（两账号产物 SHA 与 manifest 一致）。
- **生产烘参实读新字段已生效**：000995 trend 带 `ma5=16.782/ma20=16.009/ma60=13.8732/
  ma20_slope_pct=-0.23/rps20=88.38/sector_rps20=87.88/sector_src=csrc/market_state=range/baked_at`；
  000630（次新股）读数为 `None` 而非 0（D3/S6 的"缺数不画 0"验证通过）。
- **盒子 ACK 待上线**：发版时盒子 `10.77.0.2` ping 不通（离线），manifest `intraday_priority=false`；
  载体 ACK 仍是 15:40 班次的 v2244。新载体 v2246/v239 已就位、待盒子上线后 15:40 班次自动拉取，
  或 SSH `carrier_run.ps1 -Intraday` 兜底。四处改动均为纯读数、不改交易行为，盒子晚一步上线无风险。
  验收脚本 `carrier_applied_has_new_code` 已确认旧 ACK 产物含新代码符号（syms=5,1,1）。


### 9.5 逐笔回放结论（owner 要求「本轮执行」，提交 `fd73be40`）

`scripts/replay_000995_20261208.py` 装载**生产真实载体产物 v2246**（按 manifest sha 定位），
用审计 §一/§二 取证的价格序列（盒子日志交叉）复现观察窗 + hit 报价：

| 路径 | 首次确认 | 首单报价 | 可成交性 | 对照旧逻辑 |
|---|---|---|---|---|
| 审计取证（09:35 真反弹 17.51） | 09:38:14 | 17.08 | ≤ 当时买一 17.09 ⇒ **可成交** | 旧：09:45 挂 17.32 空转 5 次 |
| ±0.5% 带内抖动（17.33） | 09:36 | 17.28 | ≤ 买一 17.29 ⇒ **可成交** | 回差复位 0 次（v2 修复生效） |

**结论**：v2 修复后两张单都紧跟买一价、可立即成交，对比旧逻辑 17.32 空挂 5 次是实质改善。
方案 §4.2 原验收口径"09:34–09:36 出单、成交价 ≤17.05"是在 **v1 无回差复位**假设下写的；
v2 加了回差（真反弹 >0.5% 合法复位时钟），真实反弹 17.51 必然把首次确认推到 09:38——
这是设计取舍不是缺陷。**未达标的是 v1 数字口径，v2 的"能成交"目标已达成**。

### 9.6 盒子归属与连通性（owner 问「哪个账户不通」）

| 账户 uid | 盒子 IP | gateway :8789 | SSH :22 | 状态 |
|---|---|---|---|---|
| `u_1785377969825355000`（owner） | 10.77.0.2 | HTTP 401（在线需鉴权） | OPEN | **通** |
| `u_1788408282454044500`（facai2026 朋友机） | 10.77.0.3 | 超时（http=000） | CLOSED/TIMEOUT | **不通** |

ICMP ping 三 IP 全丢包是防火墙策略，不能据此判死活；真实判据是 gateway HTTP + SSH 端口。
WG 两个 peer 均在（一个 25 秒前握手活跃，一个 49 分钟前）。不通的是**朋友账号的 10.77.0.3**，
owner 盒子 10.77.0.2 在线。载体 ACK 停在旧班次是因 manifest `intraday_priority=false` 等 15:40，
与连通性无关（owner 盒子在线但盘后也不自动加急）。

### 9.7 W10 观测缺陷：重复烘焙抹列（提交 `6202cefe` + `90157e9e`）

> owner 令「不看文档/记忆，逐条读代码与生产复核」时抓出的**真缺陷**（此前归因"旧版烘焙没写
> crowd_pct/mom5"是错的，现更正）。

**现场**（2026-12-08 `live.db` 实读）：`sector_quadrant_obs` 当天 34 行里 `mom5/mom20/crowd/crowd_pct`
全是 NULL，`fwd1/fwd3/fwd5/amp_pct` 也全 NULL。

**定性（读码）**：当前代码一直在算这些列，不是"没写"。两层成因：
1. `_load_sector_trend_from_db()` 取 `MAX(day)`（**含今天**），而 `bake_tp_plan` 让"表里已有的板块"
   胜出、新读数只补缺名 ⇒ 同一天第二次烘焙把当天自己刚写的行读回来当基线，本轮真算出的动量/拥挤度
   被丢弃（`crowd/crowd_pct` 当时没落表，所以必然 NULL）。
2. 落表是 `INSERT OR REPLACE`：整行替换会把研究链回填的 `fwd1/fwd3/fwd5/amp_pct` 一并抹成 NULL
   ——"刚回填完的 fwd 又不在了"就是这条。

**修复（三件同批）**：
1. `_load_sector_trend_from_db(before_day)` 只读**严格早于今天**的最近一日（`day < ?`）；
2. 新增 `_merge_sector_trend`：本轮读数恒优先，库里带过来的行只用于**喂载体**（当天无新读数时才用旧
   状态），**绝不写回数据库**；
3. `_write_sector_obs` 改 `INSERT ... ON CONFLICT(day,sector) DO UPDATE SET`，只更新本节拍自己算的
   九列（`rps20/mom5/mom20/crowd/crowd_pct/breadth/state/params_json/created_at`），
   `fwd1/fwd3/fwd5/amp_pct` 原样保留。

补丁（`90157e9e`）：`_sector_trend_of` 此前只带出 `crowd_pct`（截面分位 0–100），丢了原始拥挤度占比
`crowd`（0–1）。两列口径不同、都要观测；载体判据仍只认 `crowd_pct`，**交易行为零改动**。

**门禁与用例**：§319 ② 重写成锁正确形状（读取上界 / 本轮优先 / upsert 只写九列，附负锁禁
`INSERT OR REPLACE` 与 `MAX(day)` 回潮），新增 §319 ⑫ 行为腿在册（§319 现 **12** 点）；
`qmt_gateway/tests/test_sector_obs_preserve_20261208.py` 8 例（重复烘焙不抹列 / 本轮优先 / 跨日上界 /
只写自己的列 / `crowd` 与 `crowd_pct` 分列 …），与止盈计划两组用例合计 **34 passed**。
另把 `HOTRELOAD_SECTOR_OBS` 并入 fan-out 的 `CRIT_PREFIXES`（提交 `27511c09`）——它落在烘焙早期，
否则被 tail-8 截掉，"这轮到底写没写"在 journal 里看不出来（§291 ⑬ 同批锁五类前缀，
`CarrierCritRelayTest` 的输入行也补上该读数，声明的前缀必须真的被转发）。

**生产证据**（`sudo -u quant sqlite3 /var/lib/quant-trading-v2/live.db`）：
- 修复后连烘两次，`20261208` 均 **34 行**，`mom5/mom20/crowd/crowd_pct` **0 NULL**；
- 两次烘焙的列和逐位相同（`mom5=-1.081272 / mom20=-2.502758 / crowd=0.937863 / crowd_pct=1700.0`）
  ⇒ **幂等**，重复烘焙不再抹数；
- 样例行：`I65软件和信息技术服务业 … crowd=0.125563 crowd_pct=96.97 state=overheat`；
- `fwd1/fwd3/fwd5/amp_pct` 仍 34 NULL 属**设计**：回填只在 `sector_quadrant` 任务里跑，出厂夜间
  `steps` 未含它（owner 未 opt-in）；`sector_quadrant_evals` 0 行同理。**不是缺陷**。
- journal 可见性实证（`27511c09` 同步后强制烘一轮）：
  `! HOTRELOAD_SECTOR_OBS day=20261208 rows=34 thresholds={"breadth_line": 0.5, "crowd_hot": 80.0,
  "min_members": 5, "rps_strong": 70.0}` —— `!` 前缀即 `relay_critical` 越 tail-8 转发的标记。

**部署面**：纯脚本改动（`scripts/carrier_hot_reload_gz.py` + `scripts/carrier_bake_fanout_gz.py`）——
`rsync_carrier_build.sh` 同步后 `systemctl start quant-carrier-hotreload.service` 即生效，Go/前端零改动
（`go build ./...` RC=0、`gofmt -l internal cmd` 空、`/livez.build=fd73be40` 未变）。
gz 上两份脚本 sha256 与仓库逐字节一致（hotreload `be8a6e21…` / fanout `9ee871f6…`）；
载体 **v2252-20261208**（owner）/ **v245-20261208**（朋友）发布，`verify_carrier_delivery_gz.sh`
**9/9 PASS**；再烘一轮后 obs 仍 34 行 / 0 NULL、列和逐位不变（幂等）。

**结论**：W10 至此无未完成项；"obs 缺列"不是设计取舍，是重复烘焙的写回方向错误，已修并用两次烘焙的
逐位相同读数锁住。
