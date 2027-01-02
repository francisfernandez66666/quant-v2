#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""carrier_hot_reload_gz.py -- 战法白名单热更新链的**云端原生版**（方案 A，owner 2026-11-10 17:27）。

为什么存在：Mac launchd 版（carrier_hot_reload.sh）依赖 Mac 开机；Win 盒子版要把
发版权放进券商豁免机器。本脚本把整条链搬到**永远在线的 gz** 上，纯 stdlib、零 ssh：

    读本机 auth.json 白名单/审批因子 → sha 比对（无变化幂等退出）
    → 重建两份快照 → sync_strategy_switches/sync_live_rules --write（漂移自动 ABORT）
    → Q3 利空归因（读本机 signals_today.json，空=保留上一版，绝不静默清空）
    → gen_carrier_risk_list 合并 → 烘载体（9 闸在 build_local_executor 里）
    → 本地发布：产物拷 /opt/quant/friend-pkg/carrier/ + 写 carrier_manifest.json
    → 盒子既有 15:40 carrier_updater 按 sha 拉取。

烘焙子集从仓库 rsync 到 BUILD_DIR（scripts/rsync_carrier_build.sh 维护同源）；
本脚本只相信 BUILD_DIR 里那份参数与源码，绝不动态改代码。

用法（root 运行，systemd timer 每天 08:30 / 15:10 各一次）：
    python3 /opt/quant/carrier_build/scripts/carrier_hot_reload_gz.py [--force]
判读锚点：HOTRELOAD_GZ_NOTHING_TO_DO / HOTRELOAD_GZ_PUBLISHED version= / HOTRELOAD_GZ_ABORT reason=
"""

import argparse
import ast
import base64
import datetime
import fcntl
import hashlib
import json
import math
import os
import re
import shutil
import subprocess
import sys
import time

# §HUANGTAI §3.6：盒子 key 分配判据（与扇出/上行同一个真源）。同目录兄弟模块，
# 补 sys.path 以支持"按文件 import"的用例。
_HERE_DIR = os.path.dirname(os.path.abspath(__file__))
if _HERE_DIR not in sys.path:
    sys.path.insert(0, _HERE_DIR)
from carrier_box_key import box_allocated as box_key_allocated

BUILD_DIR = os.environ.get("CARRIER_BUILD_DIR", "/opt/quant/carrier_build")
MAIN_BUILD_DIR = os.environ.get("CARRIER_MAIN_BUILD_DIR", "/opt/quant/carrier_build")
DATA_DIR = os.environ.get("QUANT_DATA_DIR", "/var/lib/quant-trading-v2")
DEFAULT_ACCOUNT_UID = "u_1785377969825355000"

def _early_account_uid(argv):
    """§POSITION-LAYER A1-1（2026-12-02）：本进程服务的账号。

    优先级：`--account-uid` > 环境变量 `ACCOUNT_UID` > 老变量 `OWNER_UID` > 出厂（admin）。
    为什么要在 import 期解析而不是等 argparse：`SIGNALS_TODAY` / `_SIDE_ACCT_DIR` /
    `T_ROUNDS_LIVE` 等十几个常量都是用这个值拼路径的模块常量，等 `main()` 里解析完，
    它们早就定死成 admin 了（那正是"改了三处漏一处"的形状）。
    老环境变量名 `OWNER_UID` 仍被认（systemd 的 `Environment=OWNER_UID=` 是单账号兼容口），
    但**模块里只有 `ACCOUNT_UID` 一个变量**：两套名字同时存在时"改了三处漏一处"不会报错，
    只会静默读到另一个账号的数（§285 ① 的负锁就是盯这一点）。
    """
    for i, a in enumerate(argv):
        if a == "--account-uid" and i + 1 < len(argv):
            v = argv[i + 1].strip()
            if v:
                return v
        elif a.startswith("--account-uid="):
            v = a.split("=", 1)[1].strip()
            if v:
                return v
    for key in ("ACCOUNT_UID", "OWNER_UID"):
        v = (os.environ.get(key) or "").strip()
        if v:
            return v
    return DEFAULT_ACCOUNT_UID


ACCOUNT_UID = _early_account_uid(sys.argv[1:])

# §TZ-FIXED-UTC8：日期判定与展示时间戳统一固定 UTC+8（中国无夏令时），
# 不依赖宿主本地时区（CI 为 UTC，迁移后宿主可能为任意时区）。
BEIJING_TZ = datetime.timezone(datetime.timedelta(hours=8))


def _bj_now():
    return datetime.datetime.now(BEIJING_TZ)


def _as_beijing(dt):
    """Convert an aware (or naive-UTC) datetime to fixed UTC+8 without host tz."""
    if dt.tzinfo is None:
        dt = dt.replace(tzinfo=datetime.timezone.utc)
    return (dt + (BEIJING_TZ.utcoffset(None) - dt.utcoffset())).replace(
        tzinfo=BEIJING_TZ)


def _shared_day():
    return _bj_now().strftime("%Y%m%d")


def _shared_day_dash():
    return _bj_now().strftime("%Y-%m-%d")


def minute_bars_upload_enabled_for_account(uid):
    """§MINUTE-K-BOX：仅 admin（默认账号）账号开启分钟 K 上传，facai 保持 false。"""
    return str(uid) == DEFAULT_ACCOUNT_UID


# §BOX-DAILY-BARS 2026-12-30：日线上传放开到 admin+facai 双盒，按账号 slot 分片；
# 未知账号仍 false。DAILY_BARS_UPLOAD_UIDS（逗号分隔）可覆盖账号全集。
DAILY_BARS_UPLOAD_FACAI_UID = "u_1788408282454044500"


def daily_bars_upload_uids():
    raw = os.environ.get("DAILY_BARS_UPLOAD_UIDS", "")
    if raw.strip():
        return tuple(u.strip() for u in raw.split(",") if u.strip())
    return (DEFAULT_ACCOUNT_UID, DAILY_BARS_UPLOAD_FACAI_UID)


def daily_bars_upload_enabled_for_account(uid):
    """§DAILY-K-BOX：admin+facai 双盒上传日线（按 slot 分片），其余账号保持 false。"""
    return str(uid) in daily_bars_upload_uids()


def daily_bars_box_slot(uid):
    """Return (slot, count) for the account's shard; (-1, 0) when not uploading."""
    uids = daily_bars_upload_uids()
    key = str(uid)
    if key not in uids:
        return -1, 0
    return uids.index(key), len(uids)
# §SELL-OBS-HOTRELOAD（2026-12-18）：盒端上行的同日快照落在本账号目录；
# 只作为运行态参数注入，不进 payload/sha，也不进入任何静态 base。
SELL_OBS_SNAPSHOT_PATH = os.path.join(
    DATA_DIR, "accounts", ACCOUNT_UID, "sell_obs_snapshot.json")
SELL_OBS_SNAP_PREFIX = "SELL_OBS_SNAP "
CARRIER_DIR = os.environ.get("CARRIER_DIR", "/opt/quant/friend-pkg/carrier")
# 产物按账号命名空间（A1-7）：`CARRIER_DIR/<uid>/`，URL `/leg/carrier/<uid>/`。
# Caddy 的 `handle_path /leg/*` 会剥掉前缀，磁盘路径不带 leg，所以这里不需要改 Caddy。
PUB_DIR = os.path.join(CARRIER_DIR, ACCOUNT_UID)
# §POSITION-LAYER A1-2：状态文件按账号。老扁平文件名只在**迁移期**读一次
# （上线首轮 N 个账号同时读不到自己的状态会集体重烘 = 集体重启一次客户端）。
LEGACY_STATE = os.path.join(DATA_DIR, "carrier_hotreload_gz.sha")
STATE = os.environ.get("HOTRELOAD_STATE",
                       os.path.join(DATA_DIR, "carrier_hotreload_%s.sha" % ACCOUNT_UID))
BASE_URL = os.environ.get("BASE_URL", "https://quant-trading.top")
CONFIG_PATH = os.path.join(DATA_DIR, "config.json")
CARRIER_ACK_HISTORY = os.path.join(DATA_DIR, "carrier_ack_history.jsonl")
# A1-3：锁粒度按账号（允许并行，但同一账号不许两轮同时烘）。
HOTRELOAD_LOCK = os.path.join(DATA_DIR, "carrier_hotreload_%s.lock" % ACCOUNT_UID)
# 全局发布锁：CARRIER_DIR 是共享面，跨账号并发写必须串行（一次 copy + manifest 是原子的）。
PUBLISH_LOCK = os.path.join(DATA_DIR, "carrier_publish.lock")

# §SIDE-POLICY-PATH 2026-11-25（D6-c）：引擎自 §W-03 起按账号落盘
# （registry.go:1028 acctDir = DataDir/accounts/<uid>），而这条链一直读根目录
# ⇒ 侧策略快照永远读不到 ⇒ 每日烘出 {'enabled': True} 的无 day 空态 ⇒ 载体整天
# fail-closed（11-25 现场：928~946 skips/round、slope=na gap=na）。与上面 SIGNALS_TODAY
# 同族缺陷、同一种修法：账号目录优先，根目录兜底（跨版本过渡期根目录可能还有旧文件）。
#
# 注意：这四条**必须是模块常量**（import 期求值）而不是函数调用点现场算——
# qmt_gateway/tests/test_hotreload_side_policy.py 会在运行期改写它们；
# 而 carrier_hot_reload_gz.py 每次运行都是新进程（systemd oneshot / timer），
# 所以 import 期求值就是"每次运行重新判一次"，不会冻结。
_SIDE_ACCT_DIR = os.path.join(DATA_DIR, "accounts", ACCOUNT_UID)


def _side_state_path(name):
    """账号目录优先、根目录兜底（返回绝对路径）。

    2026-11-27 收口：兜底只在**根目录那份真的存在**时生效。旧写法 `acct if exists else root`
    在"两份都没有"时返回根目录——而本函数的返回值有三处是**写入**用途（req/pending/ack），
    新交易日的第一个写点会落进根目录，下一个进程又按账号目录读，于是同一份状态分成两本账。
    """
    acct = os.path.join(_SIDE_ACCT_DIR, name)
    if os.path.exists(acct):
        return acct
    # §POSITION-LAYER A1-9：根目录兜底**只给运营账号**。1:N 下根目录那份是 admin 自己的
    # 状态，朋友账号借它＝读到别人的请求/别人的 latch（M4 的串账形态）。朋友账号读不到自己
    # 的状态时按"没有状态"处理（fail-closed 走默认档），不是按"沿用别人的"处理。
    root = os.path.join(DATA_DIR, name)
    if ACCOUNT_UID == DEFAULT_ACCOUNT_UID and os.path.exists(root):
        return root
    return acct


def _market_side_path(name):
    """§POSITION-LAYER A7-13（2026-12-02）：市场级侧策略的**三态读**，优先级写死。

    1. 根级 `market_side_policy.json`（持租约的引擎写的唯一真源，A7-3）；
    2. 本账号目录 `accounts/<uid>/side_policy_latest.json`（迁移期兜底）；
    3. 老根级 `side_policy_latest.json`（**只给运营账号**，同 `_side_state_path` 的纪律）。

    三态必须写死并加负锁（§291 ⑤）：两份都在时"读哪份"不许随实现漂——根级是市场级真源，
    账号目录那份是"这个账号上一轮的副本"，读反了会让 13:00 的翻转在某台盒子上晚一拍。
    """
    root = os.path.join(DATA_DIR, name)
    if os.path.exists(root):
        return root
    return _side_state_path(name)


SIDE_POLICY_LATEST = _market_side_path("market_side_policy.json")
SIDE_POLICY_REQ = _side_state_path("side_policy_urgent.req")
SIDE_POLICY_PENDING = _side_state_path("side_policy_urgent.pending.json")
SIDE_POLICY_ACK = _side_state_path("side_policy_urgent.ack")
# §SIDE-POLICY-DEFER 2026-11-27：盒子明确跳过盘中投递（intraday_skip_no_priority）时，
# 同一份请求的版本记在这里，重试轮不再重烘（见 side_policy_deferred_ok 头注）。
SIDE_POLICY_DEFERRED = _side_state_path("side_policy_urgent.deferred.json")

AUTH = os.path.join(DATA_DIR, "auth.json")
APPLIED = os.path.join(DATA_DIR, "applied_factors.json")
APPLIED_PATTERNS = os.path.join(DATA_DIR, "applied_patterns.json")
# §UNIVERSE-20261112：引擎自 §W-03 起按账号隔离落盘（accounts/<uid>/signals_today.json，
# registry.go「每账号独立持久化目录」），根目录那份是 2026-08-14 的老全局文件——
# 热更新链一直读旧全局文件，监视池因此永远只有 ~123 只（11-12 盒子实锤 universe=123）。
# 修复：读 OWNER（admin，物理机账号）账号目录的当日文件；缺失时回退根目录旧文件
# （总比空池好，且 extract_* 对旧日代码同样只做「扩池不买入」）。
SIGNALS_TODAY = os.path.join(DATA_DIR, "accounts", ACCOUNT_UID, "signals_today.json")
# §INTRADAY-BUYSIG：上次**发布**时的 buy 信号集合（差分基准；发布腿写回）。
BUY_STATE_PATH = os.path.join(BUILD_DIR, "qmt_gateway", "buy_signals_state.json")
# §HUANGTAI P1（2026-12-07）：持仓票的成本/TP 线/观察窗参数的上次发布快照。
# 只存"会改变卖出决策"的键（不含 peak/prev_close：它们每天/每轮都会变，算进去＝
# 每个整点都 intraday_priority=true，而一次投递＝盒子客户端一次有序重启）。
TP_INTRADAY_STATE = os.path.join(DATA_DIR, "carrier_tp_plan_state_%s.json" % ACCOUNT_UID)
# §HOLD-ONLY 2026-12-08：锁仓/防守是"打了立刻要生效"的开关，必须进日内优先级，
# 否则当天打标要等 15:40 才下发。trend/seesaw 刻意不在表里（每天/每轮都变）。
# §481/§484：manual_lock(_known)、日历持有龄与 episode 版本、动作质量指纹进日内 diff，
# 但 trend 的连续行情读数仍刻意不进（避免每轮重启盒端）。
TP_INTRADAY_ROW_KEYS = ("cost", "tp_pct", "stage", "open_price", "manual",
                        "hold_only", "defensive", "manual_lock", "manual_lock_known",
                        "idle_hold_sessions", "idle_calendar_asof",
                        "idle_calendar_complete", "idle_exit_episode_version",
                        "idle_action_quality")
TP_INTRADAY_ACTION_KEYS = ("pool_action", "seesaw_state", "action_quality", "asof")
TP_INTRADAY_WINDOW_KEYS = ("sell_confirm_rounds", "sell_confirm_sec",
                           "sell_confirm_rebound_pct", "tp_sell_price_mode",
                           "tp_cost_gate_enabled", "tp_fee_buffer_pct")
if not os.path.exists(SIGNALS_TODAY):
    SIGNALS_TODAY = os.path.join(DATA_DIR, "signals_today.json")
# §NEWS-GATE 2026-11-12（R10/R11/R12）：脑侧资讯闸快照——烘焙唯一真源（取代旧
# extract_bearish/bullish 的 signals 筛选）。文件由引擎每轮主循环刷新（day-keyed 原子写）。
NEWS_GATE_TODAY = os.path.join(DATA_DIR, "accounts", ACCOUNT_UID, "news_gate_today.json")
HOTRELOAD_DB = os.environ.get("HOTRELOAD_DB", "/var/lib/quant-trading-v2/trading.db")
# §LIVE-T-20261116：做 T 的锚点与宏观读数只存在于实盘库和引擎账本。
# LIVE_DB 是首买锚点（real_positions.anchor_price/anchor_source，签字回填工具写入）的唯一真源；
# 与 HOTRELOAD_DB（trading.db 研究库）刻意分开——锚点在 trading.db 里恒为空（实测）。
LIVE_DB = os.environ.get("LIVE_DB", "/var/lib/quant-trading-v2/live.db")
T_ROUNDS_LIVE = os.path.join(DATA_DIR, "accounts", ACCOUNT_UID, "t_rounds_live.json")
# T 腿短码锚点可开 T 的来源档位（兜底表；真源是烘参 t_anchor_ok_sources）。
# §T-ANCHOR-COSTFALLBACK（owner 2026-11-18 裁决）：cost_fallback 也放行——物理机上没有
# 首买成交可证的持仓，坚持只认 first_buy_order/first_lot 会让 T 腿永远停在锚点门。
# 优先读 local_executor_params.json（Go anchorTicketSources 经 derive 写入），两份清单
# 因此不会各说各话；读不到时才用这张兜底表。
T_ANCHOR_OK_SOURCES = ("first_buy_order", "first_lot", "cost_fallback", "counter_snapshot")
# §LIVE-T-20261116：T 腿幂等短码表（owner 装填动作，离线确认过：
# 五个码互不为前缀、且不与现有 signal_codes 的 BD/D/DB/DR/FC/GN/HC/LD/LD1/PB/PT/SL/TP 冲突；
# 'X' 前缀战略腿未使用）。空表即 T 腿 fail-closed 不出单——这里装填即解锁。
# 经环境变量可覆盖，改码前必须重跑 rules_t.t_short_code_check 与 g8 唯一闸。
T_SIGNAL_CODES = json.loads(os.environ.get(
    "T_SIGNAL_CODES_JSON",
    '{"t_buy_first":"TB","t_buy_first_pair":"TS","t_sell_first":"XB",'
    '"t_sell_pair":"XS","t_close_out":"TC"}'))

SHORT_STRATEGY_TYPES = ("high_churn", "break_down", "leader_decay", "leader_decay_v2",
                        "good_news_fade")
# 利好池参数（owner 2026-11-10 18:42：利好/d1/n 形打分也烘进载体做机会池；
# 进池只拓宽规则"可看"的票，买入仍要过全部 12 闸，不发明新下单语义）。
BULLISH_MIN_SCORE = float(os.environ.get("BULLISH_MIN_SCORE", "60"))
HOT_POOL_MAX = int(os.environ.get("HOT_POOL_MAX", "30"))
SIGNAL_POOL_MAX = int(os.environ.get("SIGNAL_POOL_MAX", "1000"))  # owner 2026-11-13：监视池上限 1000（裁决 10）

# ---------------------------------------------------------------------------
# §PARAMS-STATIC-BASE（2026-11-19）：静态旋钮与运行态字段分家。
#
# 为什么必须有这一层（现网实锤）：`qmt_gateway/local_executor_params.json` 自 11-12 起
# 不再随 rsync 下发（要用 gz 上那份运行态：监视池/行业桶/预计算/锚点簿），于是**静态旋钮**
# 也跟着冻在 gz 的旧副本上——11-19 烘出来的 `stale_order_sec=900`（仓库真源是 600）让
# 10 分钟超时撤单永远不成立，`close_sweep_from` 也还停在 14:52（11-13 已裁到 14:50）。
# 两处都不是代码缺陷，而是"同一枚数在两地各一份"。
#
# 分法：仓库那份（随 rsync 落成 `local_executor_params.base.json`）是**全部静态旋钮**的
# 唯一真源；下面这组键是**运行态**（由本脚本 / pregen / sync_* 每轮重算写入），永远以
# gz 现值为准。合并方向因此是「先取 base，再把运行态键盖回去」，且任何只存在于运行态
# 文件里的新键都原样保留（宁可多留，不可像 11-12 那次把 600 池冲掉）。
PARAMS_BASE_NAME = "local_executor_params.base.json"
RUNTIME_PARAM_KEYS = frozenset((
    # §ACCT-PER-ACCOUNT（2026-12-14）：柜台资金账号是**每账号**的，不是静态旋钮。
    # 曾把 account 留在共享基座里 ⇒ 朋友账号（002069009150）烘出来的 PARAMS.account
    # 恒为运营账号 2069008957，载体在 ACCOUNT 表里探不到这个号 ⇒ fail-closed 全天不下单。
    # 归入运行态后：每个账号读自己的 carrier_params_runtime.json，运营账号值不变。
    "account",
    "hot_pool", "precalc", "symbols", "t_anchor_book", "t_macro",
    # §A6-8/A6-11d（2026-12-02）：资产规格与账户准入集合、单票额度命名都按账号烘。
    "asset_specs", "live_tradable_codes", "t_carrier_cap_pct",
    # §TP-LADDER-20261124：每只持仓的止盈梯子起点（战法/开仓日/Stage/峰值/止盈点），
    # 每轮由 bake_tp_plan 从 live.db 的成交重建——运行态，永远以本轮算出来的为准。
    "tp_plan",
    # §SELL-OBS-HOTRELOAD（2026-12-18）：同日卖出观察窗快照，账号级运行态状态。
    "sell_obs_snapshot",
    # §MARKET-SCALE-ACCOUNT-CAP（2026-12-23）：单账号账户风险白名单（权益回撤/
    # 止损窗/偏移）；账号级运行态，不得进 shared（否则两账号串号）。
    "account_risk",
    # §MINUTE-K-BOX（2026-12-22）：分钟 K 盒端上传开关，账号级运行态（仅 admin=true；
    # 不得放 SHARED_RUNTIME_KEYS，否则双实例同时上传）。
    "minute_bars_upload_enabled",
    # §DAILY-K-BOX（2026-12-28）：日线盒端上传开关，账号级运行态（admin+facai=true）。
    "daily_bars_upload_enabled",
    # §BOX-DAILY-BARS 2026-12-30：双盒按账号 slot 分片消费共享 daily_bars_need。
    "daily_bars_box_slot", "daily_bars_box_count",
    "concept_map", "industry_map", "live_rules", "risk_list_dynamic",
    # §FLOW-SNAPSHOT：30 分钟重算的资金流快照（大盘/板块 delta + 市场状态/仓位档），
    # 由 bake_flow_snapshot 每轮重算写入，永远是运行态而非静态旋钮。
    "flow_snapshot",
    # §SIDE-POLICY：云端侧策略快照（含 13:00 latch 与进攻态 freshness epoch）。
    "side_policy",
    # §FLOW-SECTOR-JOIN：板块逐票连接键（code -> 东财板块名）。**必须是东财板块名**，
    # 不能用 industry_map（证监会门类，与 sector_delta 的键交集为空）。今日云端还没有
    # 生产者 ⇒ 载体弃权并把命中率打进小时读数；等 owner 裁决取板块成分的那条路后再填。
    "sector_map",
    # §FUYAO-BUCKETS（2026-12-25）：官方行业/概念快照 as-of 日（共享运行态，
    # 仅由 local_executor_buckets.json 顶层注入；不进静态参数/账号运行态）。
    "fuyao_buckets_day",
))

# §FACAI-BOX-SIGNALS（2026-12-18）：共享层 / 账号层运行态键严格分家（交集为空）。
# 共享层来自 carrier_shared.json（每轮烘焙一次，全账号同源）；账号层来自账号 runtime。
SHARED_RUNTIME_KEYS = frozenset((
    "precalc", "sector_map", "sector_state", "sector_state_map",
    "industry_map", "concept_map", "flow_snapshot", "risk_list_dynamic",
    "risk_list_dynamic_day", "side_policy", "t_macro_market",
    # §VWAP-PULLBACK-SHARED（2026-12-22）：云端预烘的 VWAP 回踩曲线（共享运行态）。
    "vwap_pullback_curves",
    # §MINUTE-K-BOX（2026-12-22）：云端按分钟覆盖缺口算出的回填请求清单（共享运行态）。
    "minute_bars_need",
    # §DAILY-K-BOX（2026-12-28）：云端按 QMT 主源日线覆盖缺口算出的回填清单（共享运行态）。
    "daily_bars_need",
    # §FUYAO-BUCKETS（2026-12-25）：共享桶表 as-of 日（缺失/陈旧按未启用处理）。
    "fuyao_buckets_day",
))
ACCOUNT_RUNTIME_KEYS = frozenset(k for k in RUNTIME_PARAM_KEYS
                                 if k not in SHARED_RUNTIME_KEYS)
T_MACRO_MARKET_FIELDS = ("index_change_pct", "index_source", "market_state",
                         "market_state_age_sec", "asof", "asof_age_sec")
SHARED_DOC_NAME = "carrier_shared.json"
SHARED_DIR = os.path.join(DATA_DIR, "carrier_shared")
SHARED_DOC_PATH = os.path.join(SHARED_DIR, SHARED_DOC_NAME)
SHARED_LOCK_PATH = os.path.join(SHARED_DIR, "carrier_hot_reload_shared.lock")
_IN_SHARED_BAKE = False

# §FLOW-SNAPSHOT（owner 2026-11-19/20 裁决 A）：资金流快照的重算节拍与"实质变化"阈值。
# 30 分钟重算一次（发布只在 delta 实质变化时才发生——一次发布＝盒子客户端一次有序重启）；
# 0.05 的量化步长≈净流入/成交额 0.15 个百分点，低于它的抖动不值得重启一次客户端。
# ③ 2026-12-29：共享层 flow 重算节流默认收紧到 600s（不增加盒内重启次数），
# 使 :00/:30 发布时 baked_at 最坏相位年龄 < 45 分钟 TTL；盒内 TTL 2700 保持不变。
FLOW_SNAP_MIN_INTERVAL_SEC = float(os.environ.get("FLOW_SNAP_MIN_INTERVAL_SEC", "600"))
FLOW_SNAP_TOL = float(os.environ.get("FLOW_SNAP_TOL", "0.05"))
FLOW_SNAP_ATTEMPT = os.path.join(SHARED_DIR, "flow_snapshot_attempt.json")
# 顶层（不在 params 内）的运行态键：版本号必须单调，不能被 base 里的旧值盖回去。
RUNTIME_DOC_KEYS = frozenset(("strategy_version",))

# §TP-LADDER-20261124：被**正式退役**的静态旋钮。合并方向本来是「base 里没有的新键原样保留
# （宁可多留，不可像 11-12 那次把 600 池冲掉）」，那条纪律针对的是"运行态新增键"；一个被
# owner 废掉的阈值必须真的从盒子上消失，否则 PARAMS 里躺着一个没人读的数，下一次改它的人
# 会以为它还在生效（`take_profit_ratio=1.05` 全平腿就是 2026-11-24 那三笔误清仓的成因）。
# 只删这里点名的键，绝不扩成"base 缺什么就删什么"。
RETIRED_PARAM_KEYS = frozenset((
    "take_profit_ratio",
    # §SELL-LEG-RETIRE-20261127：破位腿退役，两枚旋钮不许在盒子上留宿。
    "breakdown_ratio", "tp_breakdown_trim_on_profit",
    # §SIDE-RAMP-BULL-20261202：牛市分时两格退役（现在是单格 side_ramp_bull=1.15）。
    # gz 的运行态参数文件里还留着旧值，不 pop 就会让盒子上同时存在两套 bull 档，
    # 下一个人读 PARAMS 时按哪个算全凭运气。
    "side_ramp_bull_am", "side_ramp_bull_pm",
    # §HIGH-CHURN-FIX-20261203：单边背离不再给分，这枚"减半分"旋钮随之退役。
    # gz 的运行态参数文件里还留着 20，不 pop 就会让盒子上躺着一个没人读的阈值。
    "hc_div_half_score",
    # §DRAGON-UPSTOP-FIX：ST 与同板块普通股同板宽，旧 4.9% 兜底旋钮退役。
    # gz 的运行态参数文件里还留着 4.9，不 pop 就会残留在盒子产物的 PARAMS 里。
    "t_limit_pct_st",
))


def merge_static_params(runtime_doc, base_doc, shared_doc=None):
    """Overlay the shipped static base on one runtime params doc -> (merged, patched).

    合成顺序固定 base -> shared -> account（§FACAI-BOX-SIGNALS）：
      * shared_doc（carrier_shared.json）提供共享层字段，账号 runtime 不得覆盖；
      * t_macro 按字段级合并：市场字段以共享层为准，账号资金字段保留账号值；
      * shared_doc 缺省/空时行为逐字节等价旧实现（老部署兼容）。

    Kept pure (no file IO) on purpose: the box-side behaviour is tested in
    qmt_gateway/tests/test_hotreload_static_params.py.
    """
    merged = json.loads(json.dumps(base_doc))
    base_params = merged.get("params") or {}
    runtime_params = (runtime_doc or {}).get("params") or {}
    shared_params = (shared_doc or {}).get("params") or {}
    shared_market_raw = shared_params.get("t_macro_market") or {}
    if not isinstance(shared_market_raw, dict):
        shared_market_raw = {}
    shared_market = {k: v for k, v in shared_market_raw.items()
                     if k in T_MACRO_MARKET_FIELDS}
    if shared_params:
        for key, value in shared_params.items():
            if key == "t_macro_market":
                continue
            if key in SHARED_RUNTIME_KEYS:
                base_params[key] = json.loads(json.dumps(value))
        if "t_macro_market" in shared_params:
            base_params["t_macro_market"] = json.loads(json.dumps(shared_market))
        if shared_market:
            cur_tm = base_params.get("t_macro")
            cur_tm = dict(cur_tm) if isinstance(cur_tm, dict) else {}
            cur_tm.update(shared_market)
            base_params["t_macro"] = cur_tm
    patched = []
    for key in sorted(runtime_params):
        if key in RETIRED_PARAM_KEYS:
            # 退役旋钮：base 里没有、运行态里还留着的，一律不搬过去（见 RETIRED_PARAM_KEYS）。
            continue
        if key in SHARED_RUNTIME_KEYS:
            # 共享层字段以共享层为准，账号 runtime 里的旧值/残留不得覆盖。
            continue
        if key == "t_macro":
            rtm = runtime_params[key]
            if isinstance(rtm, dict):
                cur = base_params.get("t_macro")
                merged_tm = dict(cur) if isinstance(cur, dict) else {}
                for mk, mv in rtm.items():
                    if mk in T_MACRO_MARKET_FIELDS and shared_market:
                        continue
                    merged_tm[mk] = mv
                for mk, mv in shared_market.items():
                    merged_tm[mk] = mv
                base_params["t_macro"] = merged_tm
            else:
                base_params["t_macro"] = rtm
            continue
        if key in RUNTIME_PARAM_KEYS:
            base_params[key] = runtime_params[key]
            continue
        if key not in base_params:
            # A key the base does not know: it can only be runtime state that
            # was added after this base was cut. Keeping it is the fail-safe
            # direction (dropping it is how the 11-12 pool wipe happened).
            base_params[key] = runtime_params[key]
            continue
        if base_params[key] != runtime_params[key]:
            patched.append((key, runtime_params[key], base_params[key]))
    for key in RETIRED_PARAM_KEYS:
        base_params.pop(key, None)
    merged["params"] = base_params
    for key in RUNTIME_DOC_KEYS:
        if isinstance(runtime_doc, dict) and key in runtime_doc:
            merged[key] = runtime_doc[key]
    return merged, patched


def _params_base_path():
    return os.path.join(BUILD_DIR, "qmt_gateway", PARAMS_BASE_NAME)


def static_base_digest():
    """Digest of the shipped base (empty when absent) — folded into the bake sha
    so "only a static knob changed" still triggers a re-bake."""
    try:
        with open(_params_base_path(), "rb") as fh:
            return hashlib.sha256(fh.read()).hexdigest()[:16]
    except OSError:
        return ""


def d1_digest(precalc):
    """Stable digest of the D1 keys in precalc; drives re-bake on intraday D1 updates."""
    rows = []
    for code in sorted((precalc or {}).keys()):
        row = precalc.get(code) or {}
        vals = [row.get(k) for k in ("news_event", "news_event_state",
                                     "news_day", "news_event_day",
                                     "news_negative", "news_propagation")]
        if any(v is not None for v in vals):
            rows.append([code] + [json.dumps(v, ensure_ascii=True, sort_keys=True) for v in vals])
    return hashlib.sha256(json.dumps(rows, ensure_ascii=True,
                                     separators=(",", ":")).encode("ascii")).hexdigest()[:16]


def apply_static_params_base():
    """Merge the shipped static base into the runtime params file (in place).

    Runs before every bake. Absent base = old deployment: keep the runtime copy
    untouched and say so loudly (never a silent half-state).
    """
    base_path = _params_base_path()
    runtime_path = os.path.join(BUILD_DIR, "qmt_gateway", "local_executor_params.json")
    if not os.path.exists(base_path):
        print("HOTRELOAD_PARAMS_BASE_ABSENT file=%s action=keep_runtime_copy" % PARAMS_BASE_NAME)
        return 0
    try:
        with open(runtime_path, encoding="utf-8") as fh:
            runtime_doc = json.load(fh)
        with open(base_path, encoding="utf-8") as fh:
            base_doc = json.load(fh)
    except (OSError, ValueError) as exc:
        die("params_base_unreadable:%s" % repr(exc)[:80])
    shared_path = os.path.join(BUILD_DIR, "qmt_gateway", SHARED_DOC_NAME)
    shared_doc = _read_json(shared_path, None)
    if isinstance(shared_doc, dict):
        _today_s = datetime.datetime.now(
            datetime.timezone(datetime.timedelta(hours=8))).strftime("%Y%m%d")
        if str(shared_doc.get("shared_day") or "") != _today_s:
            print("HOTRELOAD_SHARED_STALE day=%s action=drop_shared" % (
                shared_doc.get("shared_day") or "-"))
            shared_doc = None
    merged, patched = merge_static_params(runtime_doc, base_doc, shared_doc=shared_doc)
    for key, old, new in patched:
        print("HOTRELOAD_PARAMS_STATIC_PATCH key=%s runtime=%s base=%s" % (
            key, json.dumps(old, ensure_ascii=True)[:90], json.dumps(new, ensure_ascii=True)[:90]))
    with open(runtime_path, "w", encoding="utf-8") as fh:
        json.dump(merged, fh, ensure_ascii=True, indent=2)
    # 2026-11-27：把"这次真被摘掉的名字"打出来，退役是否落地不必翻产物猜。
    # 判据只用合并前后的键集之差，不改函数签名，merge_static_params 仍是纯函数。
    _before = set((runtime_doc.get("params") or {}))
    _after = set(merged.get("params") or {})
    print("HOTRELOAD_PARAMS_RETIRED keys=%s"
          % (",".join(sorted(_before - _after)) or "-"))
    print("HOTRELOAD_PARAMS_MERGED static_patched=%d" % len(patched))
    return len(patched)


# ---------------------------------------------------------------------------
# §PARAMS-AUDIT（2026-12-11，方案 PLAN_OPS_MATURITY §2）：
#   「这次烘参到底改了哪几个键、从什么值变成什么值、事后要回到上一版怎么回」——
#   以前这三问没有任何落盘、没有入口。这里补的是一条**纯旁路**：
#   ① 每个**成功**版本把 params 存一份 `<CARRIER_OUT_DIR>/.params/<version>.json`；
#   ② 与上一版快照逐键深比较，落 `<version>.diff.json` 并打一行 `HOTRELOAD_PARAMS_DIFF`；
#   ③ `--rollback-to vX [--apply]` 把那版 params 当作本轮运行态输入重放一次烘焙。
#   行为面零改动：diff 是写文件旁路，回滚缺省只预览（一个字节不写）。
# ---------------------------------------------------------------------------
def _params_key_source(key):
    """把一枚 params 键归到 diff 的来源档（只服务审计读数，不参与任何判定）。

    分档顺序即优先级：`live_rules` 整块来自 `sync_live_rules` 的规则同步；`buckets`
    整块来自市场级共享产物（`GLOBAL_BUCKET_KEYS`，即使两表仍在 RUNTIME_PARAM_KEYS
    里也不算运行态）；`sector_*` 前缀覆盖 `sector_map`/`sector_state*`/
    `sector_factor_*`（板块四象限整族）；其余在 `RUNTIME_PARAM_KEYS` 里的算运行态；
    剩下的默认按静态基座（`base`）。
    """
    if key == "live_rules":
        return "live_rules"
    if key in GLOBAL_BUCKET_KEYS:
        return "buckets"
    if str(key).startswith("sector_"):
        return "sector"
    if key in RUNTIME_PARAM_KEYS:
        return "runtime"
    return "base"


def params_diff(old_params, new_params):
    """逐键深比较两份 `params` 字典 -> 固定结构的 diff（纯函数，无 IO）。

    返回 `{changed, added, removed, changed_total, changed_by_source}`：
      - `changed` = `[{key, old, new}]`：两边都在、值不等；
      - `added`   = `[{key, new}]`：只在新版里；
      - `removed` = `[{key, old}]`：只在旧版里；
      - `changed_total` 恒等于 `len(changed)`（门禁 §330 ② 锁这条一致性）；
      - `changed_by_source` 对 changed/added/removed **三类都计数**（按 `_params_key_source`
        归档），用来一眼看出这次变更主要来自静态基座、运行态、规则同步、板块族还是
        市场级共享桶表（`buckets`）。**新分档必须同步在这里加零初值**，否则共享桶变化
        第一次进 diff 就 KeyError（2026-12-14 云端实跑抓到）。

    值比较直接用 Python `!=` 深比较——params 全是 JSON 标量/列表/字典，等价于逐键深比较。
    """
    old = old_params or {}
    new = new_params or {}
    changed = []
    added = []
    removed = []
    by_source = {"base": 0, "runtime": 0, "live_rules": 0, "sector": 0, "buckets": 0}
    for key in sorted(set(old) | set(new)):
        if key in old and key in new:
            if old[key] == new[key]:
                continue
            changed.append({"key": key, "old": old[key], "new": new[key]})
        elif key in new:
            added.append({"key": key, "new": new[key]})
        else:
            removed.append({"key": key, "old": old[key]})
        by_source[_params_key_source(key)] += 1
    return {
        "changed": changed,
        "added": added,
        "removed": removed,
        "changed_total": len(changed),
        "changed_by_source": by_source,
    }


def _params_snap_dir(out_dir):
    """版本快照/diff 目录（与产物同一 CARRIER_OUT_DIR，按 60 版保留同生命周期）。"""
    return os.path.join(out_dir, ".params")


def _params_snap_path(out_dir, version):
    return os.path.join(_params_snap_dir(out_dir), "%s.json" % version)


def _params_diff_path(out_dir, version):
    return os.path.join(_params_snap_dir(out_dir), "%s.diff.json" % version)


def write_params_snapshot(out_dir, version, params):
    """把一个**成功**版本的 params 原子落盘；返回路径。只在成功出口调用。"""
    snap_dir = _params_snap_dir(out_dir)
    os.makedirs(snap_dir, exist_ok=True)
    path = _params_snap_path(out_dir, version)
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as fh:
        json.dump({"strategy_version": version, "params": params or {}},
                  fh, ensure_ascii=True, indent=2)
    os.replace(tmp, path)
    return path


def write_params_diff(out_dir, from_ver, to_ver, day, old_params, new_params):
    """计算并原子落盘一份 diff（`from_version`/`to_version`/`day` 三个审计锚）；返回 (diff, path)。"""
    snap_dir = _params_snap_dir(out_dir)
    os.makedirs(snap_dir, exist_ok=True)
    diff = params_diff(old_params, new_params)
    diff.update({"from_version": from_ver, "to_version": to_ver, "day": day})
    path = _params_diff_path(out_dir, to_ver)
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as fh:
        json.dump(diff, fh, ensure_ascii=True, indent=2)
    os.replace(tmp, path)
    return diff, path


# §PARAMS-AUDIT 保留策略（2026-12-11 生产实测修正方案 §2 的磁盘假设）：
# 方案原写"按 60 版保留、单份 < 1MB，可忽略"——**实测单份快照约 20MB、首版 diff 约 22MB**
# （params 里带全量 precalc / factor_rules / tp_plan，不是薄薄一层旋钮）。60 版 = 2.4GB，
# 在一台 59GB 系统盘、日常还要写 3.3GB 日备的机器上不能"可忽略"。这里按版本序号留最近
# PARAMS_SNAPSHOT_KEEP 版（含 .json 与 .diff.json 成对删），并把占用打成一行读数，
# 让"快照目录涨到多大"在 journal 里看得见——观测腿不参与任何判定，删失败只打一行 FAIL 读数。
PARAMS_SNAPSHOT_KEEP = 12


def _params_version_key(name):
    """从 `v<数字>-<YYYYMMDD>[.diff].json` 里取排序键 (day, n)；认不出即 None（不参与修剪）。

    与读面 `carrier_params_diff.go` 的 `^v(\\d+)-(\\d{8})$` 同一口径：**按版本序号排，不按 mtime**
    （mtime 会被一次 touch 骗过，而版本序号是单调分配的）。
    """
    base = name
    for suffix in (".diff.json", ".json"):
        if base.endswith(suffix):
            base = base[: -len(suffix)]
            break
    else:
        return None
    m = re.match(r"^v(\d+)-(\d{8})$", base)
    if not m:
        return None
    return (m.group(2), int(m.group(1)))


def prune_params_snapshots(out_dir, keep=None):
    """把 `.params/` 修剪到最近 `keep` 版（成对删 .json 与 .diff.json），返回 (deleted, files, bytes)。

    三条边界：
      1. **只碰**形如 `v<n>-<YYYYMMDD>` 的 `.json` / `.diff.json`；目录里别的东西（含 `.tmp` 半截件）
         一律不动——修剪腿误删一个正在写的临时文件，等于把一次成功烘焙变成半态。
      2. 保留集合按 `(day, n)` 取最大的 `keep` 个版本号，**同一版本的两份文件一起留/一起删**，
         绝不出现"快照还在、diff 没了"这种半套（回滚与读面都靠成对存在）。
      3. 删除失败（权限/占用）只让本次读数少删几个，**不抛异常、不影响烘焙**：这是纯运维卫生腿。
    """
    keep = PARAMS_SNAPSHOT_KEEP if keep is None else int(keep)
    snap_dir = _params_snap_dir(out_dir)
    try:
        names = os.listdir(snap_dir)
    except OSError:
        return 0, 0, 0
    by_ver = {}
    for name in names:
        key = _params_version_key(name)
        if key is None:
            continue
        by_ver.setdefault(key, []).append(name)
    if len(by_ver) <= keep:
        return 0, len(by_ver), 0
    keep_keys = set(sorted(by_ver)[-keep:])
    deleted = 0
    freed = 0
    for key, group in by_ver.items():
        if key in keep_keys:
            continue
        for name in group:
            path = os.path.join(snap_dir, name)
            try:
                freed += os.path.getsize(path)
                os.unlink(path)
                deleted += 1
            except OSError as exc:
                print("HOTRELOAD_PARAMS_PRUNE_FAIL file=%s detail=%s" % (name, repr(exc)[:60]))
    return deleted, len(keep_keys), freed


def _restore_params_doc(payload, params_path):
    """把一份完整 doc 原子写回（回滚 apply 失败时用来撤销半态；只用于回滚分支）。

    形参刻意叫 `payload` 而不是那个更常见的名字：§256 ④ 的写盘顺序负锁按"主写盘点"
    的序列化调用出现次数判唯一，这里若沿用同名变量会被数成第二处，锁就红在自己身上。
    """
    tmp = params_path + ".rollback.restore.tmp"
    try:
        with open(tmp, "w", encoding="utf-8") as fh:
            json.dump(payload, fh, ensure_ascii=True, indent=2)
        os.replace(tmp, params_path)
        return True
    except (OSError, ValueError) as exc:
        print("HOTRELOAD_ROLLBACK_RESTORE_FAIL detail=%s" % repr(exc)[:80])
        return False


def _run_derive_check_or_skip():
    """回滚后强制的 `derive_carrier_params.py --check`（dev tree 才跑）。

    gz 的 carrier_build 树里没有仓库脚本、也没有 Go 工具链（`derive_carrier_params.py`
    不在 `rsync_carrier_build.sh` 白名单里，**不要**把它加进去）⇒ 脚本不存在就打一行
    skip 读数继续（fail-open），绝不把"构建树没这脚本"误判成脏数据。
    """
    script = os.path.join("scripts", "derive_carrier_params.py")
    if not os.path.exists(script):
        print("HOTRELOAD_ROLLBACK_CHECK_SKIP reason=script_absent")
        return 0
    return run(["python3", script, "--check"]).returncode


def rollback_to_version(target, apply):
    """§PARAMS-AUDIT：把历史版本 `target` 的 params 当作本轮运行态输入重放一次烘焙。

    返回值契约：`None` = 已 `apply` 且检查通过，调用方应继续走**正常烘焙/发布主流程**
    （版本号由主流程照旧单调 bump，绝不复活旧号）；`int` = 预览成功(0) 或拒绝(2) 的
    退出码，调用方直接返回。

    边界：只接受**已成功落盘过 `.params/<version>.json`** 的版本号（没有快照直接拒绝，
    绝不拿 carrier_build_out 里的产物文件反推 params——那是另一个数据源）；
    缺省（无 `apply`）只预览、零写盘；`apply` 只覆盖**运行态** `local_executor_params.json`
    （**不是** `local_executor_params.base.json`：静态键本就该由仓库真源说了算，
    写回 base 会被下一次烘焙的 `apply_static_params_base` 反盖回去，回滚等于没做）。
    """
    out_dir = os.environ.get("CARRIER_OUT_DIR", "/var/lib/quant-trading-v2/carrier_build_out")
    params_path = "qmt_gateway/local_executor_params.json"
    snap_path = _params_snap_path(out_dir, target)
    try:
        with open(snap_path, "r", encoding="utf-8") as fh:
            snap_doc = json.load(fh)
    except (OSError, ValueError) as exc:
        print("HOTRELOAD_ROLLBACK_REJECT target=%s reason=no_snapshot detail=%s"
              % (target, repr(exc)[:80]))
        return 2
    target_params = snap_doc.get("params") or {}
    if not target_params:
        print("HOTRELOAD_ROLLBACK_REJECT target=%s reason=empty_snapshot" % target)
        return 2
    try:
        with open(params_path, "r", encoding="utf-8") as fh:
            cur_doc = json.load(fh)
    except (OSError, ValueError) as exc:
        die("rollback_params_unreadable:%s" % repr(exc)[:80])
    cur_params = cur_doc.get("params") or {}
    cur_ver = cur_doc.get("strategy_version") or "v00-19700101"
    diff = params_diff(cur_params, target_params)
    print("HOTRELOAD_ROLLBACK_PREVIEW from=%s to=%s changed=%d added=%d removed=%d"
          % (cur_ver, target, len(diff["changed"]), len(diff["added"]), len(diff["removed"])))
    for item in diff["changed"][:40]:
        print("  ROLLBACK_KEY %s = %s -> %s" % (
            item["key"],
            json.dumps(item["old"], ensure_ascii=True)[:80],
            json.dumps(item["new"], ensure_ascii=True)[:80]))
    if not apply:
        print("HOTRELOAD_ROLLBACK_DRYRUN target=%s written=0" % target)
        return 0
    # apply：覆盖**运行态** params（顶层 strategy_version 原地保留，版本号交给主流程 bump）。
    new_doc = json.loads(json.dumps(cur_doc))
    new_doc["params"] = target_params
    tmp = params_path + ".rollback.tmp"
    with open(tmp, "w", encoding="utf-8") as fh:
        json.dump(new_doc, fh, ensure_ascii=True, indent=2)
    os.replace(tmp, params_path)
    # 回滚执行后强制 --check：仓库真源与快照不一致就当场 ABORT（防把运行态覆盖成历史脏值）。
    if _run_derive_check_or_skip() != 0:
        _restore_params_doc(cur_doc, params_path)
        die("rollback_derive_drift target=%s" % target)
    # 回滚本身也写一份 diff（from=当前、to=回滚目标），审计链不断。
    try:
        write_params_diff(out_dir, cur_ver, target, _shared_day(),
                          cur_params, target_params)
        print("HOTRELOAD_ROLLBACK_DIFF from=%s to=%s" % (cur_ver, target))
    except OSError as exc:
        print("HOTRELOAD_ROLLBACK_DIFF_FAIL detail=%s" % type(exc).__name__)
    print("HOTRELOAD_ROLLBACK_APPLIED target=%s action=replay_bake" % target)
    return None


def _opslog_line(tag, msg):
    """best-effort 追加一行 opslog（与 internal/opslog 同文件命名/行格式；失败静默）。"""
    try:
        d = os.path.join(DATA_DIR, "opslog")
        os.makedirs(d, exist_ok=True)
        stamp = _bj_now()
        path = os.path.join(d, "opslog-%s.log" % stamp.strftime("%Y%m%d"))
        with open(path, "a", encoding="utf-8") as fh:
            fh.write("%s [%s] %s\n" % (stamp.strftime("%Y-%m-%d %H:%M:%S"), tag, msg))
    except OSError:
        pass


def _warn_identical_whitelists(wl_eff, wl_sha):
    """§WL-SELFCHECK（2026-12-16）：跨账号白名单同表只告警不中断（用户可能真的配成一样）。"""
    acct_root = os.path.join(DATA_DIR, "accounts")
    try:
        names = sorted(os.listdir(acct_root))
    except OSError:
        return
    mine = sorted(str(x) for x in wl_eff)
    for name in names:
        if name == ACCOUNT_UID:
            continue
        path = os.path.join(acct_root, name, "carrier_params_runtime.json")
        try:
            with open(path, encoding="utf-8") as fh:
                doc = json.load(fh)
        except (OSError, ValueError):
            continue
        other = (doc.get("params") or {}).get("enabled_strategies")
        if not isinstance(other, list) or not other:
            continue
        if sorted(str(x) for x in other) != mine:
            continue
        line = ("WHITELIST_IDENTICAL_ACROSS_ACCOUNTS a=%s b=%s n=%d sha=%s"
                % (ACCOUNT_UID, name, len(mine), wl_sha))
        print(line)
        _opslog_line("quant", line)


def load_sell_obs_snapshot(params, now=None, path=None):
    """校验账号目录里的 sell_obs 快照，返回 (text_or_None, reason, meta)。

    失败一律可降级：缺失/跨日/过期/畸形/ok=0/knob 非法都返回 None，调用方
    显式 pop 运行态键。两处时钟（盒内快照 at 与服务端 received_at）都校验，
    北京日固定 UTC+8，不依赖宿主机本地时区。
    """
    path = path or SELL_OBS_SNAPSHOT_PATH
    if now is None:
        now = datetime.datetime.now(datetime.timezone.utc)
    try:
        with open(path, encoding="utf-8") as fh:
            doc = json.load(fh)
    except (OSError, ValueError):
        return None, "missing", {}
    if not isinstance(doc, dict):
        return None, "invalid", {}
    day = str(doc.get("day") or "")
    snap = doc.get("snapshot")
    if len(day) != 8 or not day.isdigit() or not isinstance(snap, str) or not snap:
        return None, "invalid", {}
    if any(ord(c) > 127 or c in "\r\n" for c in snap) or len(snap) > 8192:
        return None, "invalid", {}
    if not snap.startswith(SELL_OBS_SNAP_PREFIX):
        return None, "invalid", {}
    if " day=" + day + " " not in snap or " ok=0" in snap:
        return None, "invalid", {}
    tokens = snap.split(" ")
    if len(tokens) < 5 or not tokens[3].startswith("at="):
        return None, "invalid", {}
    try:
        snap_at = float(tokens[3][3:])
    except (TypeError, ValueError):
        return None, "invalid", {}
    if not math.isfinite(snap_at):
        return None, "invalid", {}
    snap_day = ""
    if len(tokens) > 2 and tokens[2].startswith("day="):
        snap_day = tokens[2][4:]
    if snap_day != day:
        return None, "invalid", {}
    today = _as_beijing(now).strftime("%Y%m%d")
    if day != today:
        return None, "day", {}
    try:
        received = datetime.datetime.fromisoformat(str(doc.get("received_at") or ""))
    except (TypeError, ValueError):
        return None, "invalid", {}
    if received.tzinfo is None:
        return None, "invalid", {}
    knob = params.get("sell_obs_restore_max_age_sec")
    if isinstance(knob, bool):
        return None, "knob", {}
    try:
        max_age = float(knob)
    except (TypeError, ValueError):
        return None, "knob", {}
    if not math.isfinite(max_age) or max_age <= 0.0:
        return None, "knob", {}
    age = (now - received).total_seconds()
    if age > max_age or age < -60.0:
        return None, "stale", {}
    n = 0
    if tokens[4].startswith("n="):
        try:
            n = int(tokens[4][2:])
        except (TypeError, ValueError):
            return None, "invalid", {}
    return snap, "ok", {"day": day, "age_sec": round(age, 3), "n": n}


# §SELL-OBS-PRE-REFRESH（2026-12-22）：投递前刷新快照但不阻断盘中投递。
# 缺省最多等 20s（可经环境变量覆盖），每 2s 复查一次；拿不到就照常投递并 fail-closed pop。
SELL_OBS_PRE_REFRESH_WAIT_SEC = float(
    os.environ.get("SELL_OBS_PRE_REFRESH_WAIT_SEC", "20"))
SELL_OBS_PRE_REFRESH_POLL_SEC = float(
    os.environ.get("SELL_OBS_PRE_REFRESH_POLL_SEC", "2"))
SELL_OBS_REFRESH_REASONS = frozenset(("missing", "invalid", "day", "knob", "stale"))


def _sell_obs_manifest_path():
    return os.path.join(DATA_DIR, "accounts", ACCOUNT_UID, "carrier_manifest.json")


def _sell_obs_pending_count(now, path=None):
    """只读旧文件同日且 n>0 时的 pending 条数，仅用于日志读数（不参与判定）。"""
    path = path or SELL_OBS_SNAPSHOT_PATH
    try:
        with open(path, encoding="utf-8") as fh:
            doc = json.load(fh)
    except (OSError, ValueError):
        return 0
    if not isinstance(doc, dict):
        return 0
    today = _as_beijing(now).strftime("%Y%m%d")
    if str(doc.get("day") or "") != today:
        return 0
    snap = str(doc.get("snapshot") or "")
    tokens = snap.split(" ")
    if len(tokens) < 5 or not tokens[4].startswith("n="):
        return 0
    try:
        return max(0, int(tokens[4][2:]))
    except (TypeError, ValueError):
        return 0


def _request_sell_obs_force_report(now):
    """在目标账号 manifest 上置一次 force_report 意图（保留其它字段，原子写）。

    只在 manifest 已存在且带 artifact_url 时触发：没发布过的账号没有盒子在轮询，
    写旗标没有意义（也让离线单测不被 20s 等待拖慢）。
    """
    path = _sell_obs_manifest_path()
    manifest = _read_json(path, {}) or {}
    if not isinstance(manifest, dict) or not manifest.get("artifact_url"):
        return False
    stamp = _as_beijing(now).isoformat(timespec="seconds")
    manifest["force_report"] = True
    manifest["force_report_requested_at"] = stamp
    try:
        _atomic_json(path, manifest)
        return True
    except OSError:
        return False


def pre_refresh_sell_obs_snapshot(params, now=None, path=None, wait_sec=None,
                                  poll_sec=None, sleep_fn=None, clock_fn=None,
                                  monotonic_fn=None):
    """§SELL-OBS-PRE-REFRESH：快照缺失/过期/畸形时触发 force_report 并有界等待。

    返回值 `(refreshed, wait_sec, pending)`；只负责触发与等待，最终注入仍由调用点
    的 `load_sell_obs_snapshot(...)` 行完成。超时绝不抛异常、绝不阻断投递。
    """
    if now is None:
        now = datetime.datetime.now(datetime.timezone.utc)
    _text, reason, _meta = load_sell_obs_snapshot(params, now=now, path=path)
    if reason not in SELL_OBS_REFRESH_REASONS:
        return 0, 0.0, 0
    pending = _sell_obs_pending_count(now, path=path)
    if wait_sec is None:
        wait_sec = SELL_OBS_PRE_REFRESH_WAIT_SEC
    if poll_sec is None:
        poll_sec = SELL_OBS_PRE_REFRESH_POLL_SEC
    try:
        wait_sec = float(wait_sec)
        poll_sec = float(poll_sec)
    except (TypeError, ValueError):
        return 0, 0.0, pending
    if not (wait_sec > 0.0) or not _request_sell_obs_force_report(now):
        return 0, 0.0, pending
    if sleep_fn is None:
        sleep_fn = time.sleep
    if clock_fn is None:
        clock_fn = lambda: datetime.datetime.now(datetime.timezone.utc)
    if monotonic_fn is None:
        monotonic_fn = time.monotonic
    if poll_sec <= 0.0:
        poll_sec = 0.2
    start = monotonic_fn()
    deadline = start + wait_sec
    while True:
        now_left = deadline - monotonic_fn()
        if now_left <= 0.0:
            break
        sleep_fn(min(poll_sec, now_left))
        cur_now = clock_fn()
        text, reason, _meta = load_sell_obs_snapshot(params, now=cur_now, path=path)
        waited = max(0.0, monotonic_fn() - start)
        if reason == "ok" and text:
            return 1, round(waited, 3), pending
    return 0, round(max(0.0, monotonic_fn() - start), 3), pending


def die(reason):
    """带 ASCII 锚的硬退出：HOTRELOAD_GZ_ABORT reason=...——任何烘焙前置失败
    （快照漂移/同步失败/闸门红）都必须走这里点名成因，绝不带病继续发布。"""
    print("HOTRELOAD_GZ_ABORT reason=%s" % reason)
    sys.exit(1)


# §BUCKETS-MULTITENANT（2026-12-14）：行业/概念桶是**市场级共享产物**，与
# `local_executor_sector_map.json` 同一范式——生成器全局一次写共享 JSON，扇出白名单
# 带进每棵 staging，烘焙器按生效值注入 PARAMS。账号运行态即使空表也不再是决定因素。
GLOBAL_BUCKET_KEYS = ("industry_map", "concept_map")
BUCKETS_PATH = "qmt_gateway/local_executor_buckets.json"


def read_global_bucket_maps(path):
    """读市场级共享产物；缺文件/坏 JSON/非 dict/空表都返回 ({}, {})，绝不猜。

    §BUCKETS-MULTITENANT：任何异常都按"共享不可用"处理，让上层成对回落到运行态；
    绝不让一份坏文件把烘焙变成不可诊断的 AttributeError。
    """
    try:
        with open(path, encoding="utf-8") as fh:
            doc = json.load(fh)
    except (OSError, ValueError):
        return {}, {}
    if not isinstance(doc, dict):
        return {}, {}
    out = {}
    for key in GLOBAL_BUCKET_KEYS:
        value = doc.get(key)
        out[key] = dict(value) if isinstance(value, dict) and value else {}
    return out["industry_map"], out["concept_map"]


def resolve_bucket_maps(params, shared):
    """共享产物**成对**优先：两表都非空才整体采用；否则整体回落账号运行态。

    绝不混用两侧来源——concept_map 与 industry_map 同源同值（gen 写 dict(out)），
    各取一侧会造出覆盖不一致的两张表。返回 (ind, con, effective)。
    """
    sh_ind = shared.get("industry_map") or {}
    sh_con = shared.get("concept_map") or {}
    if sh_ind and sh_con:
        effective = {"industry_map": dict(sh_ind), "concept_map": dict(sh_con)}
    else:
        effective = {}
        for key in GLOBAL_BUCKET_KEYS:
            value = (params or {}).get(key)
            effective[key] = dict(value) if isinstance(value, dict) else {}
    return (len(effective["industry_map"]), len(effective["concept_map"]), effective)


def assert_bucket_maps_usable(symbols, ind, con):
    """池非空而任一表为空 ⇒ die('buckets_missing:...')。空池是合法状态。

    必须在 sha / NOTHING_TO_DO 之前判定：否则"坏状态无变化"会被当成幂等跳过，
    盒子继续拿空桶拒买且不告警。空池（休市/首日建仓前）不误杀。
    """
    if symbols and (ind == 0 or con == 0):
        die("buckets_missing:industry=%d/concept=%d symbols=%d" % (ind, con, len(symbols)))
        return False
    return True


def restore_params_version(ver, params_path="qmt_gateway/local_executor_params.json"):
    """烘焙失败后只把 strategy_version 恢复到失败前的值（2026-11-27 §BAKE-CHAIN）。

    热更链是「先写版本再烘焙」：崩一处就把版本号永久推进一格，30 秒重试会越跑越远，
    永远不自愈。本函数只改这一个字段——入参路径必须与主流程 bump 用的是同一份文件，
    绝不整份回写 doc（那份 doc2 已把静态旋钮烘好，整份回滚会把烘参一起撤掉）。
    写回走同目录临时文件 + os.replace，避免半截 JSON 被下一轮读到。
    """
    try:
        with open(params_path, "r", encoding="utf-8") as fh:
            doc_v = json.load(fh)
        doc_v["strategy_version"] = ver
        tmp = params_path + ".restore.tmp"
        with open(tmp, "w", encoding="utf-8") as fh:
            json.dump(doc_v, fh, ensure_ascii=True, indent=2)
        os.replace(tmp, params_path)
        print("HOTRELOAD_VERSION_RESTORED version=%s" % ver)
        return True
    except (OSError, ValueError, KeyError) as exc:
        print("HOTRELOAD_VERSION_RESTORE_FAILED detail=%s" % repr(exc)[:80])
        return False


def norm(code):
    """信号代码归一化成 6 位纯数字：剥 .SZ/.SH/.BJ 后缀并大写——signals_today
    与利空/利好池里的代码形态不一（600519.SH/600519），监视池与差分都以此为唯一口径。"""
    c = str(code or "").strip().upper()
    for suf in (".SZ", ".SH", ".BJ"):
        if c.endswith(suf):
            c = c[: -len(suf)]
    return c


def _qmt_strategies_of(doc):
    doc = doc if isinstance(doc, dict) else {}
    q = doc.get("qmt")
    if not isinstance(q, dict):
        r = doc.get("rules")
        if isinstance(r, dict):
            q = r.get("qmt")
    if not isinstance(q, dict):
        return []
    v = q.get("strategies")
    return [str(x) for x in v] if isinstance(v, list) else []


def _auth_qc_for(uid, configs):
    for c in configs:
        if c.get("key") == "quant_config_json_v1" and c.get("user_id") == uid:
            try:
                return json.loads(c["value"]) if isinstance(c.get("value"), str) else c.get("value")
            except ValueError:
                return None
    return None


def _set_qc_strategies(qc, wl):
    """把有效白名单写回账号配置文档（兼容顶层平铺与 rules 包裹两种形态）。"""
    if isinstance(qc.get("qmt"), dict):
        qc["qmt"]["strategies"] = list(wl)
    elif isinstance(qc.get("rules"), dict) and isinstance(qc["rules"].get("qmt"), dict):
        qc["rules"]["qmt"]["strategies"] = list(wl)
    elif isinstance(qc.get("rules"), dict):
        qc["rules"]["qmt"] = {"strategies": list(wl)}
    else:
        qc.setdefault("qmt", {})["strategies"] = list(wl)


def _global_qmt_strategies():
    """config.json 的全局 rules.qmt.strategies（admin 也缺失时的最后一级，与 Go 同口径）。"""
    try:
        with open(os.path.join(DATA_DIR, "config.json"), "r", encoding="utf-8") as fh:
            doc = json.load(fh)
        r = (doc or {}).get("rules") or {}
        q = r.get("qmt") if isinstance(r, dict) else None
        v = q.get("strategies") if isinstance(q, dict) else None
        return [str(x) for x in v] if isinstance(v, list) else []
    except (OSError, ValueError):
        return []


def load_live():
    """auth.json 的 quant_config_json_v1（目标账号）+ 审批因子；只读。

    §7.5.1/§7.5.2（2026-12-16 owner 补充）：账号级配置缺省/空白名单统一对齐 admin 当前生效值
    （本账号配置缺失 → 沿用 admin 账号级快照；白名单空 → 取 admin 有效量化白名单）。
    """
    with open(AUTH, "r", encoding="utf-8") as fh:
        d = json.load(fh)
    configs = d.get("configs", []) or []
    qc = _auth_qc_for(ACCOUNT_UID, configs)
    admin_qc = _auth_qc_for(DEFAULT_ACCOUNT_UID, configs)
    if not isinstance(qc, dict):
        if not isinstance(admin_qc, dict):
            die("owner_config_missing")
        qc = json.loads(json.dumps(admin_qc))
    # 空白名单对齐 admin 有效量化白名单（仅替换 strategies，不动本账号其它账号级字段）。
    if not _qmt_strategies_of(qc):
        astr = _qmt_strategies_of(admin_qc) if isinstance(admin_qc, dict) else []
        if not astr:
            astr = _global_qmt_strategies()
        if astr:
            _set_qc_strategies(qc, astr)
    with open(APPLIED, "r", encoding="utf-8") as fh:
        af = json.load(fh)
    rules = af if isinstance(af, list) else af.get("rules", [])
    # §FUYAO-STAGE3-BANDS：条目级 shadow/rule_arm 白名单校验（旧条目缺省零值直接放行）。
    for r in rules or []:
        if not isinstance(r, dict):
            continue
        sh = r.get("shadow", False)
        arm = r.get("rule_arm", "")
        if not isinstance(sh, bool) or arm not in ("", "live", "shadow", "off"):
            die("applied_rule_arm_invalid:%s" % (r.get("id", "?"),))
    return qc, rules


def load_applied_patterns():
    """读取已审批形态规则库 applied_patterns.json（与 load_live 的因子库同源只读）。"""
    try:
        with open(APPLIED_PATTERNS, "r", encoding="utf-8") as fh:
            ap = json.load(fh)
    except (OSError, ValueError):
        return []
    if isinstance(ap, list):
        return [x for x in ap if isinstance(x, dict)]
    rows = ap.get("rules") if isinstance(ap, dict) else None
    if not isinstance(rows, list):
        rows = ap.get("patterns") if isinstance(ap, dict) else None
    return [x for x in (rows or []) if isinstance(x, dict)]


# ---------------------------------------------------------------------------
# §7.5.4 carrier_effective_hash（server internal/server/carrier_dirty.go 同式）：
# canonical JSON（键排序、无空白、ASCII，ensure_ascii=True）sha256；覆盖有效白名单、
# 过滤后 factor_rules 显示收敛体、账号载体段（scrub 凭据，剔全局 strategy 与 qmt.mode/auto_sell）、
# strategy_amounts/strategy_allocs、派生后的有效 rule_arm。
# ---------------------------------------------------------------------------
CARRIER_HASH_SECTIONS = (
    "qmt", "sizing", "paper", "risk_ctrl", "runtime", "position",
    "enhance", "signal_ctl", "emotion_cycle", "concept", "main_sector", "theme",
)
CARRIER_FORM_KIND_IDS = ("dragon", "double_bump", "dragon_return", "n_shape")
# 2026-12-21 owner 裁决重开 double_bump（仅 dragon_return 维持生产关闭）。
CARRIER_PRODUCTION_DISABLED = ("dragon_return",)
# 必须与 qmt_gateway/local_executor_params.json::params.rule_arm 及 Go carrierBaseRuleArm 一致。
CARRIER_BASE_RULE_ARM = {
    "break_down": "live",
    "double_bump": "live",
    "dragon": "live",
    "dragon_return": "off",
    "factor_composite": "live",
    "good_news_fade": "live",
    "high_churn": "live",
    "leader_decay": "live",
    "leader_decay_v2": "live",
    "n_shape": "live",
    "pattern_template": "shadow",
}


def _norm_rules_doc(doc):
    doc = doc if isinstance(doc, dict) else {}
    if "qmt" not in doc and isinstance(doc.get("rules"), dict):
        return doc["rules"]
    return doc


def _hash_scrub(o):
    if isinstance(o, dict):
        out = {}
        for k, v in o.items():
            lk = str(k).lower()
            if any(t in lk for t in ("token", "password", "secret", "api_key")):
                continue
            out[k] = _hash_scrub(v)
        return out
    if isinstance(o, list):
        return [_hash_scrub(v) for v in o]
    return o


def _canon_norm(v):
    if isinstance(v, dict):
        return {str(k): _canon_norm(x) for k, x in v.items()}
    if isinstance(v, list):
        return [_canon_norm(x) for x in v]
    if isinstance(v, bool) or v is None:
        return v
    if isinstance(v, float):
        if not math.isfinite(v):
            return None
        if v == 0:
            return 0
        if v.is_integer():
            return int(v)
    return v


def canonical_carrier_json(payload):
    return json.dumps(_canon_norm(payload), ensure_ascii=True, sort_keys=True,
                      separators=(",", ":"))


def carrier_effective_hash_from(qc, rules, wl, patterns=None):
    doc = _norm_rules_doc(qc)
    if "qmt" not in doc or not isinstance(doc.get("qmt"), dict):
        doc = dict(doc)
        doc["qmt"] = {}
    disabled = set()
    by_id = {}
    for r in rules or []:
        if not isinstance(r, dict):
            continue
        rid = r.get("id")
        if not rid:
            continue
        if r.get("enabled", True) is False:
            disabled.add(rid)
        by_id.setdefault(rid, r)
    pat_by_id = {}
    for r in patterns or []:
        if not isinstance(r, dict):
            continue
        rid = r.get("id")
        if not rid:
            continue
        if r.get("enabled", True) is False:
            disabled.add(rid)
        pat_by_id.setdefault(rid, r)
    wl_eff = [str(x) for x in (wl or []) if str(x) not in disabled]
    sel = []
    for rid in wl_eff:
        r = by_id.get(rid)
        if not isinstance(r, dict):
            continue
        item = {}
        for k in ("factors", "weights", "directions", "buy_threshold", "entry_style",
                  "shadow", "rule_arm"):
            if k in r:
                item[k] = r[k]
        if "entry_style" not in item:
            item["entry_style"] = "left" if rid == "fac_118" else "unclassified"
        item["id"] = rid
        item["name"] = rid
        sel.append(item)
    pat_sel = []
    for rid in wl_eff:
        r = pat_by_id.get(rid)
        if not isinstance(r, dict):
            continue
        conds = []
        for cond in r.get("conds") or []:
            if not isinstance(cond, dict) or not cond.get("factor"):
                continue
            item_cond = {"factor": cond.get("factor")}
            for k in ("min", "max"):
                if k in cond:
                    item_cond[k] = cond[k]
            conds.append(item_cond)
        pat_item = {"id": rid, "name": rid, "conds": conds}
        # §APPROVED-SWITCH-AUTOBAKE（§446）：pat_sel 与 factor sel 对称透传 shadow/rule_arm。
        for k in ("shadow", "rule_arm"):
            if k in r:
                pat_item[k] = r[k]
        pat_sel.append(pat_item)
    live = {}
    for sec in CARRIER_HASH_SECTIONS:
        if sec not in doc:
            continue
        sv = _hash_scrub(doc[sec])
        if sec == "qmt" and isinstance(sv, dict):
            # 与 Go 侧一致：live_rules.qmt.strategies 统一为解析空值后的有效白名单。
            sv["strategies"] = [str(x) for x in (wl or [])]
            sv.pop("mode", None)
            sv.pop("auto_sell", None)
        live[sec] = sv
    qmt = doc.get("qmt") if isinstance(doc.get("qmt"), dict) else {}
    amounts = qmt.get("strategy_amounts") if isinstance(qmt.get("strategy_amounts"), dict) else {}
    allocs = qmt.get("strategy_allocs") if isinstance(qmt.get("strategy_allocs"), dict) else {}
    arm = dict(CARRIER_BASE_RULE_ARM)
    for sid in CARRIER_FORM_KIND_IDS:
        if sid in CARRIER_PRODUCTION_DISABLED or sid not in wl_eff:
            arm[sid] = "off"
        elif arm.get(sid) not in ("live", "shadow", "off"):
            arm[sid] = "shadow"
    payload = {
        "enabled_strategies": wl_eff,
        "factor_rules": sel,
        "live_rules": live,
        "strategy_amounts": amounts,
        "strategy_allocs": allocs,
        "rule_arm": arm,
    }
    if pat_sel:
        payload["pattern_rules"] = pat_sel
    return hashlib.sha256(canonical_carrier_json(payload).encode("ascii")).hexdigest()


def carrier_effective_hash_now():
    qc, rules = load_live()
    return carrier_effective_hash_from(qc, rules, _qmt_strategies_of(qc),
                                       load_applied_patterns())


def _carrier_pending_direction(expected_hash=""):
    p = os.path.join(DATA_DIR, "accounts", ACCOUNT_UID, "carrier_pending_direction.json")
    try:
        with open(p, "r", encoding="utf-8") as fh:
            doc = json.load(fh) or {}
        want_h = str(doc.get("hash") or "")
        if expected_hash and want_h and want_h != expected_hash:
            return ""
        return str(doc.get("direction") or "")
    except (OSError, ValueError):
        return ""


def _clear_carrier_pending_markers(published_hash=""):
    if published_hash:
        p = os.path.join(DATA_DIR, "accounts", ACCOUNT_UID, "carrier_pending_hash")
        try:
            with open(p, "r", encoding="utf-8") as fh:
                cur = fh.read().strip()
            if cur and cur != published_hash:
                return
        except OSError:
            pass
    for name in ("carrier_pending_hash", "carrier_pending_direction.json"):
        try:
            os.remove(os.path.join(DATA_DIR, "accounts", ACCOUNT_UID, name))
        except OSError:
            pass


def _write_carrier_effective_hash(value):
    if not value:
        return
    acct = os.path.join(DATA_DIR, "accounts", ACCOUNT_UID)
    try:
        os.makedirs(acct, exist_ok=True)
        tmp = os.path.join(acct, "carrier_effective_hash.tmp")
        with open(tmp, "w", encoding="utf-8") as fh:
            fh.write(value)
        os.replace(tmp, os.path.join(acct, "carrier_effective_hash"))
    except OSError as exc:
        print("HOTRELOAD_EFFECTIVE_HASH_FAIL %s" % exc.__class__.__name__)


# §A6-8（2026-12-02）：黄金资产规格与 internal/assetclass 同源的两张清单。
# 实物金 ETF 14 只 T+0；黄金股 ETF 6 只 T+1（券商按股票型处理，不能一刀切）。
PHYSICAL_GOLD_CODES = frozenset((
    "518600", "518660", "518680", "518800", "518850", "518860", "518880", "518890",
    "159812", "159830", "159831", "159834", "159934", "159937",
))
EQUITY_GOLD_CODES = frozenset((
    "517400", "517520", "159321", "159315", "159322", "159562",
))


def gold_live_for_account():
    """D5 双控：账号开关 + 平台白名单都成立才返回 True（缺省 False，fail-closed）。"""
    try:
        qc, _ = load_live()
        rules = (qc or {}).get("rules") or {}
        qmt = rules.get("qmt") or {}
        runtime = rules.get("runtime") or {}
        approved = runtime.get("gold_live_approved_uids") or []
        return bool(qmt.get("gold_live_enabled")) and ACCOUNT_UID in approved
    except Exception:
        return False


def bake_asset_specs():
    """按账号烘资产规格与准入集合；黄金关时 live_tradable_codes 只含 A 股标记。"""
    specs = {
        "a_share": {"lot_size": 100, "t_plus_n": 1},
        "gold_etf": {
            "physical": sorted(PHYSICAL_GOLD_CODES),
            "equity": sorted(EQUITY_GOLD_CODES),
            "t_plus_n": {"physical": 0, "equity": 1},
            "lot_size": 100, "price_tick": 0.001, "limit_pct": 10,
        },
    }
    tradable = ["a_share"]
    if gold_live_for_account():
        tradable.append("gold_etf")
    return specs, tradable


def extract_bullish():
    """signals_today.json 的做多高分信号 → 机会池 {code:{score,source}}（去重取最高分）。"""
    pool = {}
    try:
        with open(SIGNALS_TODAY, "r", encoding="utf-8") as fh:
            data = json.load(fh)
    except (OSError, ValueError):
        data = None
    rows = data if isinstance(data, list) else (data or {}).get("signals") or []
    for s in rows:
        if not isinstance(s, dict):
            continue
        if str(s.get("direction") or "") in ("做空", "利空"):
            continue
        conf = s.get("confidence")
        try:
            score = round(float(conf) * 100.0)
        except (TypeError, ValueError):
            continue
        if score < BULLISH_MIN_SCORE:
            continue
        c = norm(s.get("code"))
        if not (len(c) == 6 and c.isdigit()):
            continue
        src = str(s.get("strategy_type") or s.get("strategyType")
                  or s.get("strategy") or "scan")
        if c not in pool or score > pool[c]["score"]:
            pool[c] = {"score": score, "source": src[:24]}
    return pool


def extract_buy_codes():
    """§INTRADAY-BUYSIG（2026-11-16 owner 拍板）：今日全部 buy 信号代码集合——
    与上次**发布**时的集合做差分，新增非空即置 manifest.intraday_priority=true，
    让盘中班次（≤10 分钟）把含新信号的载体投下去并有序重启客户端；否则普通
    版本推进只能等 15:40 收盘班次（今天 4 个 93~99 分 buy 信号因此全天没下盒）。
    行的字段以 signals_today.json 实测为准：action/kind=="buy"（watch/N形观察
    不是买入意图），direction 在 ("做空","利空") 的行剔除。English: today's buy
    signal codes; a non-empty diff vs the last PUBLISH flips intraday_priority."""
    buys = set()
    try:
        with open(SIGNALS_TODAY, "r", encoding="utf-8") as fh:
            data = json.load(fh)
    except (OSError, ValueError):
        return buys
    rows = data if isinstance(data, list) else (data or {}).get("signals") or []
    for s in rows:
        if not isinstance(s, dict):
            continue
        if str(s.get("direction") or "") in ("做空", "利空"):
            continue
        kind = str(s.get("action") or s.get("kind") or "").lower()
        if kind != "buy":
            continue
        c = norm(s.get("code"))
        if len(c) == 6 and c.isdigit():
            buys.add(c)
    return buys


def extract_signal_codes():
    """signals_today.json 里**全部**信号代码（不限方向）→ 信号监视池来源。
    owner 2026-11-13:36 需求：个股监视（信号监视）池上限扩到 600，随信号自动扩池，
    不再烘死在自选清单里。English: all signal codes feed the carrier scan universe.
    """
    codes = []
    try:
        with open(SIGNALS_TODAY, "r", encoding="utf-8") as fh:
            data = json.load(fh)
    except (OSError, ValueError):
        data = None
    rows = data if isinstance(data, list) else (data or {}).get("signals") or []
    for s in rows:
        if not isinstance(s, dict):
            continue
        c = norm(s.get("code"))
        if len(c) == 6 and c.isdigit():
            codes.append(c)
    return sorted(set(codes))


def assemble_scan_pool(prev_symbols, signal_pool, bullish, score_rank, pool_max):
    """监视池三级优先级截断（2026-11-13 owner 裁决「当日信号 > 评分 > 自选」）。

    旧实现 `sorted(pool)[:MAX]` 是**字典序截断**——池只增不减，一旦超上限，000/001/002
    开头的老代码被永久钉住，新信号 / 600xxx / 688xxx 永远进不来（#7 裁决 10 ④ 必带修复；
    把 600 扩到 1000 只会把缺陷推迟、放大）。
    三级语义（纯函数，无 IO，可单测）：
      tier1 当日信号——有票必进（同层按码序稳定，保证幂等）；
      tier2 评分——利好池分数 ∪ scores_fast 评分榜，分数高者在前（并列按码序）；
      tier3 上一轮自选——超上限的老代码自然滚动淘汰（不再字典序钉死）。
    输入均为 6 位码（norm 后形态）；bullish 值形如 {"score": 88.5, ...}。
    English: priority-based scan-pool truncation — signals beat scores beat stale watchlist;
    lexicographic pinning of old low-prefix codes is retired.
    """
    prev = set(prev_symbols or [])
    tier2 = dict(score_rank or {})
    for c, info in (bullish or {}).items():
        s = 0.0
        if isinstance(info, dict):
            try:
                s = float(info.get("score") or 0.0)
            except (TypeError, ValueError):
                s = 0.0
        tier2[c] = max(tier2[c], s) if c in tier2 else s
    sig = set(signal_pool or [])
    ordered = []
    ordered.extend(sorted(sig))
    ordered.extend(c for c, _s in sorted(tier2.items(), key=lambda kv: (-kv[1], kv[0]))
                   if c not in sig)
    ordered.extend(sorted(prev - sig - set(tier2)))
    return ordered[: max(0, int(pool_max))]


def extract_score_rank():
    """当日评分榜代码→分数映射（accounts/<OWNER>/scores_fast.json 的 scores keys）。

    owner 2026-11-12：监视池要 600 只——当日信号只有 ~100 只，池子凑不满。
    scores_fast 是引擎当日实算的全市场活跃池（~593 只、trading_day 必须当日才采信），
    并入后监视池直达 SIGNAL_POOL_MAX。扩池只加「看得见」：每一票仍过 QMT 载体
    12 闸（确认窗/VWAP/集中度/1万闸/熔断…），评分榜高分本身不构成任何买入理由。
    2026-11-13（#7 裁决 10 ④）：返回**代码→分数**映射而非纯代码清单——
    三级优先级截断需要在 tier2 内按分数排序，纯清单做不到（字典序截断缺陷的根因之一）。
    English: today's scored universe as {code: score}; the priority truncation ranks
    tier-2 entries by score, which a bare code list cannot express.
    """
    try:
        path = os.path.join(DATA_DIR, "accounts", ACCOUNT_UID, "scores_fast.json")
        with open(path, "r", encoding="utf-8") as fh:
            doc = json.load(fh)
    except (OSError, ValueError):
        return {}
    today = _shared_day()
    if str(doc.get("trading_day") or "") != today:
        return {}  # 非当日评分榜绝不留宿（与 load_precalc 同一纪律）
    out = {}
    for c, s in (doc.get("scores") or {}).items():
        if isinstance(c, str) and len(c) == 6 and c.isdigit():
            try:
                out[c] = float(s)
            except (TypeError, ValueError):
                out[c] = 0.0
    return out


def load_precalc():
    """读当日预计算因子文件（§PRECALC）。返回 (meta, precalc_dict)：非当日/缺失 ⇒ (空meta, None)。
    过期因子绝不留宿：宁可盒内弃权，也不拿昨天的量比当今天的。"""
    try:
        with open("qmt_gateway/local_executor_precalc.json", "r", encoding="utf-8") as fh:
            doc = json.load(fh)
    except (OSError, ValueError):
        return {"day": "", "count": 0}, None
    today = datetime.datetime.now(
        datetime.timezone(datetime.timedelta(hours=8))).strftime("%Y%m%d")
    if doc.get("day") != today:
        print("HOTRELOAD_PRECALC_STALE day=%s want=%s" % (doc.get("day") or "-", today))
        return {"day": str(doc.get("day") or ""), "count": 0}, None
    precalc = doc.get("precalc") or {}
    return {"day": doc.get("day"), "count": len(precalc)}, precalc


def load_sector_map():
    """§FLOW-SECTOR-JOIN：读当日板块逐票连接键（code -> 东财板块名）。

    返回 (meta, mapping)：跨日/缺失/空表 ⇒ (meta, None)。
    与 precalc 同一纪律——跨日不留宿；这份表只影响"逐票板块 delta 能不能连上"，
    所以缺当日就弃权（blend renormalize 到 大盘+量能），绝不用昨天的成分表冒充今天。
    """
    try:
        with open("qmt_gateway/local_executor_sector_map.json", "r", encoding="utf-8") as fh:
            doc = json.load(fh)
    except (OSError, ValueError):
        return {"day": "", "count": 0}, None
    today = datetime.datetime.now(
        datetime.timezone(datetime.timedelta(hours=8))).strftime("%Y%m%d")
    if str(doc.get("day") or "") != today:
        return {"day": str(doc.get("day") or ""), "count": 0}, None
    raw = doc.get("sector_map") or {}
    if not isinstance(raw, dict) or not raw:
        return {"day": doc.get("day"), "count": 0}, None
    mapping = {}
    for code, name in raw.items():
        code = str(code or "").strip()
        name = str(name or "").strip()
        if len(code) == 6 and code.isdigit() and name:
            mapping[code] = name
    return {"day": doc.get("day"), "count": len(mapping)}, (mapping or None)


def extract_bearish():
    """signals_today.json 的做空/利空归因 → 当日利空候选（空=保留上一版）。

    §NEWS-GATE 2026-11-12（R12）：本函数降级为**回退源**——news_gate_today.json 当日新鲜时
    烘焙一律走资讯闸快照（负分个股+板块负分，比信号筛选更细、归因更快）；快照缺失/过期
    （引擎未跑/刚迁移）才回退本函数，绝不静默空清单。
    """
    codes = []
    try:
        with open(SIGNALS_TODAY, "r", encoding="utf-8") as fh:
            data = json.load(fh)
    except (OSError, ValueError):
        data = None
    rows = data if isinstance(data, list) else (data or {}).get("signals") or []
    for s in rows:
        if not isinstance(s, dict):
            continue
        if (str(s.get("direction") or "") in ("做空",)
                or str(s.get("alert_type") or s.get("alertType") or "") in ("做空", "利空")
                or str(s.get("strategy_type") or s.get("strategyType") or "") in SHORT_STRATEGY_TYPES):
            c = norm(s.get("code"))
            if len(c) == 6 and c.isdigit():
                codes.append(c)
    return sorted(set(codes))


def extract_held_codes():
    """OWNER 当日持仓代码（trading.db real_positions 只读，qty>0）→ force_sell_boost 判定用。

    ★ 列名是 `ts_code`（形如 `600580.SH`，由 `norm()` 剥后缀），`real_positions` 表里
      **没有 `code` 列**。2026-12-04 之前这里写的是 `SELECT DISTINCT code`：SQLite 每次抛
      `no such column: code`，被下面的 fail-open 分支吞成一行 `HOTRELOAD_HELD_FALLBACK`，
      而 fan-out 只回传子进程**最后 8 行** ⇒ 那行永远进不了 journal ⇒ `force_sell` 整天恒空、
      读面上与"今天没有负分持仓"完全同形。现在三件事一起改：
      ① 查 `ts_code`；② 归属口径对齐 Go `store.RealPositionsForUser`（`user_id=''` 的遗留
      全局行也算本账号）；③ 成功时打一行 `HOTRELOAD_HELD n=… codes=…` 作为"这条腿在动"的
      正读数（`carrier_bake_fanout_gz.py` 的 CRIT 前缀**无条件转发**到 journal，不进 tail 截断）。

    表/列缺失或库不可读 → 空表（fail-open：退化为"负分全量加大卖出观察"，不下猛药）。
    """
    try:
        import sqlite3
        conn = sqlite3.connect("file:%s?mode=ro" % HOTRELOAD_DB, uri=True, timeout=5)
        try:
            cur = conn.execute(
                "SELECT ts_code FROM real_positions "
                "WHERE (user_id = '' OR user_id = ?) AND COALESCE(qty,0) > 0", (ACCOUNT_UID,))
            out = set()
            for row in cur:
                c = norm(row[0])
                if len(c) == 6 and c.isdigit():
                    out.add(c)
            # 正读数：有持仓却 n=0 与"根本没持仓"必须能分家（前者是列名/归属又漂了）。
            print("HOTRELOAD_HELD n=%d codes=%s"
                  % (len(out), ",".join(sorted(out))[:120]))
            return out
        finally:
            conn.close()
    except Exception as exc:  # noqa: BLE001 — 库缺表/锁繁忙都不阻断烘焙
        print("HOTRELOAD_HELD_FALLBACK %s" % repr(exc)[:80])
        return set()


def _t_anchor_ok_sources():
    """可开 T 的锚点来源清单：优先读烘参，读不到才退回模块常量。

    真源是 Go 的 anchorTicketSources（经 derive_carrier_params.py 写进
    local_executor_params.json）。载体在盒子上判的是同一份烘参，所以这里必须跟它一致——
    两份手抄清单一旦漂移，锚点簿会按一份过滤、rules_t 又按另一份判，T 腿会静默不出。
    """
    try:
        with open(os.path.join(BUILD_DIR, "qmt_gateway", "local_executor_params.json"),
                  encoding="utf-8") as fh:
            vals = (json.load(fh).get("params") or {}).get("t_anchor_ok_sources") or []
        vals = [str(v) for v in vals if str(v)]
        if vals:
            return tuple(vals)
    except (OSError, ValueError):
        pass
    return T_ANCHOR_OK_SOURCES


def bake_t_anchor_book():
    """§LIVE-T-20261116：把「可开 T 的持仓首买锚点」从 live.db 烘进载体参数。

    QMT 沙箱零外部输入、从柜台持仓对象读不到 anchor_price/anchor_source（柜台
    get_trade_detail_data 根本没有这两列），所以做 T 的 step0 锚点门只能靠外脑
    把锚点烘进 params.t_anchor_book，沙箱在 _run_t 里注入 ctx.positions_live。

    只读 live.db（mode=ro），只取 qty>0 且 anchor_source ∈ 白名单且 anchor_price>0 的行。
    库不可读/表缺失 → 空表并打锚（fail-closed：沙箱 step0 会因此拒绝开 T，不会瞎下）。
    """
    out = {}
    ok_sources = _t_anchor_ok_sources()
    try:
        import sqlite3
        conn = sqlite3.connect("file:%s?mode=ro" % LIVE_DB, uri=True, timeout=5)
        try:
            ph = ",".join("?" for _ in ok_sources)
            cur = conn.execute(
                "SELECT ts_code, anchor_price, anchor_source FROM real_positions "
                "WHERE user_id=? AND COALESCE(qty,0)>0 AND anchor_price>0 "
                "AND anchor_source IN (%s)" % ph, (ACCOUNT_UID,) + ok_sources)
            for code, price, source in cur:
                code = norm(code)
                if len(code) != 6 or not code.isdigit():
                    continue
                out[code] = {"anchor_price": round(float(price), 6),
                             "anchor_source": str(source)}
        finally:
            conn.close()
    except Exception as exc:  # noqa: BLE001 — 库缺表/锁繁忙 → 空表，沙箱 fail-closed
        print("HOTRELOAD_T_ANCHOR_FALLBACK %s" % repr(exc)[:80])
        return {}
    print("HOTRELOAD_T_ANCHOR n=%d" % len(out))
    return out


# §TP-LADDER-20261124：战法名 → 载体止盈点键（真源 internal/config/carrier_knobs.go）。
# 没有列在这里的战法（factor_composite / high_churn / leader_decay / good_news_fade /
# break_down / pattern_template）**本来就没有止盈点**——owner 裁决 1 要求它们也有出口，
# 走的是"峰值回撤"那一档，不是硬凑一个数字进来。
TP_PCT_KNOB_BY_STRATEGY = {
    "dragon": "tp_dragon_take_profit_pct",
    "double_bump": "tp_double_bump_take_profit_pct",
    "dragon_return": "tp_dragon_return_take_profit_pct",
}

# D2 2026-11-25：一笔买入只有在「它自己占买入后净头寸的 >= 这个百分比」时，才把
# 阶梯重置为这笔买入。用途是把六周前 100 股零头造成的假 open_date 打断（现场：
# 000521 open_date 2026-10-12、峰值取到 5.21，而当天真实的段是 11-24 起 4.33）；
# 正常的加仓（500 加到 1500 = 33%）不重置，所以阶梯不会被每次加仓清零。
# 与 pregen_sector_map_gz.py 的 MIN_BOARD_OK_PCT 同族：这是烘焙器的结构常量，
# 不是规则层阈值，不进 carrier_knobs.go。
TP_REBASE_SHARE_PCT = 50.0


def _ts_code_of(code):
    """6 位代码 → `daily.ts_code` 的写法（000001.SZ / 600519.SH / 830799.BJ）。"""
    c = norm(code)
    if len(c) != 6 or not c.isdigit():
        return ""
    if c[:2] == "92" or c[0] in ("4", "8"):
        return c + ".BJ"
    if c[0] in ("6", "9", "5"):
        return c + ".SH"
    return c + ".SZ"


def _tp_explicit_pct(qc, strategy):
    """账号里**显式写过**的止盈点（百分点），没写过返回 None。

    判据是**键在不在**而不是值多少：纸面出厂表里 dragon=10 / double_bump=15，而载体
    dragon 用的是 30（owner 裁决 9，与纸面刻意不同）——把出厂值读回来等于悄悄废掉那条裁决。
    dragon_return 在配置里存的是**小数**（0.25），载体说的是百分点，这里只做一次单位换算。
    """
    strat = ((qc.get("rules") or {}).get("strategy") or {})
    value = None
    if strategy == "double_bump":
        value = (strat.get("double_bump") or {}).get("double_bump_take_profit_pct")
    elif strategy == "dragon_return":
        value = (strat.get("dragon_return") or {}).get("take_profit_pct")
        try:
            if value is not None and float(value) <= 1.0:
                value = float(value) * 100.0
        except (TypeError, ValueError):
            value = None
    else:
        value = (strat.get(strategy) or {}).get("take_profit_pct")
    try:
        value = float(value)
    except (TypeError, ValueError):
        return None
    return value if value > 0 else None


def _float_or_none(value):
    """Best-effort float -> None when unusable (never fabricates a 0).

    §HUANGTAI-TP-AUDIT-20261207: `cost` / `prev_close` / `limit_pct` all feed a
    price gate. A fabricated 0 would silently disable (or invert) that gate, so
    every conversion here is fail-closed instead of defaulting.
    """
    try:
        out = float(value)
    except (TypeError, ValueError):
        return None
    if out != out or out in (float("inf"), float("-inf")):
        return None
    return out


def _baked_limit_pct(params, code, name):
    """Board band percent from the code prefix, or None when params lack it.

    §HUANGTAI-TP-AUDIT-20261207 (owner ruling #1): the box must never grow a
    second prefix table, so the cloud resolves the percent here and bakes ONE
    number into `tp_plan[code].limit_pct`. §DRAGON-UPSTOP-FIX 2026-12-17:
    since 2026-07-06 the Shanghai/Shenzhen main-board ST/*ST band is 10% (same
    as ordinary main board), ChiNext/STAR ST 20%, BSE ST 30%; ST therefore has
    no separate band or name check. The code prefix decides: bse ->
    t_limit_pct_bse, wide -> t_limit_pct_wide, default t_limit_pct_main.
    The old separate ST percent key was removed from params; this function
    never reads it and never inspects the name.
    """
    head = str(code or "")
    for prefix in (params.get("t_bse_board_prefixes") or []):
        if head.startswith(str(prefix)):
            return _float_or_none(params.get("t_limit_pct_bse"))
    for prefix in (params.get("t_wide_board_prefixes") or []):
        if head.startswith(str(prefix)):
            return _float_or_none(params.get("t_limit_pct_wide"))
    return _float_or_none(params.get("t_limit_pct_main"))


def _trend_fields_of_bars(bars_seq):
    """W1 持仓体检 trend 块的逐字段读数（只到昨收，不含当日实时价）。

    返回 dict：ma5/ma10/ma20/ma60/ma20_slope_pct/pos_vs_ma20_pct/rps20，
    缺窗口的字段为 None（绝不画 0：0 是"横盘"，None 才是"没读数"）。
    rps20 是本票 20 日涨幅在 precalc 全样本中的百分位，由调用方注入 rank 接口；
    这里只算个股自身的均线/斜率/位置。窗口不足一律 None，不猜。
    """
    out = {"ma5": None, "ma10": None, "ma20": None, "ma60": None,
           "ma20_slope_pct": None, "pos_vs_ma20_pct": None, "rps20": None}
    try:
        rows = (bars_seq or {}).get("rows") or []
        scale = float((bars_seq or {}).get("scale") or 1000.0)
        closes = [float(row[2]) / scale for row in rows if len(row) >= 3]
    except (TypeError, ValueError):
        return out
    if len(closes) < 5:
        return out
    out["ma5"] = round(sum(closes[-5:]) / 5.0, 4)
    if len(closes) >= 10:
        out["ma10"] = round(sum(closes[-10:]) / 10.0, 4)
    if len(closes) >= 20:
        ma20 = sum(closes[-20:]) / 20.0
        out["ma20"] = round(ma20, 4)
        last = closes[-1]
        if ma20 > 0:
            out["pos_vs_ma20_pct"] = round((last / ma20 - 1.0) * 100.0, 4)
        if len(closes) >= 25:
            prev20 = sum(closes[-25:-5]) / 20.0
            if prev20 > 0:
                out["ma20_slope_pct"] = round((ma20 / prev20 - 1.0) * 100.0, 4)
    if len(closes) >= 60:
        out["ma60"] = round(sum(closes[-60:]) / 60.0, 4)
    return out


def _trend_of_bars(bars_seq):
    """从 precalc 的 80 根前复权日线算个股趋势分（只到昨收，不含当日实时价）。

    缺口一律 "unknown" —— 次新股 bars 不足时不猜，且 unknown 不得被当作否决条件。
    """
    try:
        rows = (bars_seq or {}).get("rows") or []
        scale = float((bars_seq or {}).get("scale") or 1000.0)
        closes = [float(row[2]) / scale for row in rows if len(row) >= 3]
    except (TypeError, ValueError):
        return None
    if len(closes) < 20:
        return None
    ma20 = sum(closes[-20:]) / 20.0
    last = closes[-1]
    if len(closes) < 25:
        return "flat" if last >= ma20 else "down"
    prev20 = sum(closes[-25:-5]) / 20.0
    slope = (ma20 / prev20 - 1.0) * 100.0 if prev20 > 0 else 0.0
    if slope > 1.0 and last >= ma20:
        return "up"
    if slope < -1.0 or last < ma20 * 0.97:
        return "down"
    return "flat"


def _load_sector_map():
    """code → 东财二级行业名；缺表时返回空 dict（回落由调用方处理）。"""
    out = {}
    try:
        import sqlite3
        conn = sqlite3.connect("file:%s?mode=ro" % LIVE_DB, uri=True, timeout=5)
        try:
            # L2（东财二级）优先；同步源不可用时回落的是证监会门类（level='csrc'），
            # 那也比"没有板块"强——但绝不能用 concept_members 的题材标签顶替。
            for code, sector in conn.execute(
                    "SELECT ts_code, sector FROM sector_members "
                    "ORDER BY CASE level WHEN 'L2' THEN 0 ELSE 1 END"):
                out.setdefault(str(code), str(sector))
        finally:
            conn.close()
    except Exception:
        pass
    return out


def _load_sector_src_map():
    """code -> 板块归属来源（W0.1 的 sector_src 可解释性标记）。

    sector_members 的 source 列是 'em'（东财二级）或 'csrc'（证监会门类回落）；
    没有归属则不给键（调用方标 'none'）。这解决"事后无法解释为什么这只票
    被归到那个板块"：回落层级与来源必须随读数一起烘出，事后可据可查。
    读失败返回空 dict，绝不猜一个来源。
    """
    out = {}
    try:
        import sqlite3
        conn = sqlite3.connect("file:%s?mode=ro" % LIVE_DB, uri=True, timeout=5)
        try:
            for code, level, source in conn.execute(
                    "SELECT ts_code, level, source FROM sector_members "
                    "ORDER BY CASE level WHEN 'L2' THEN 0 ELSE 1 END"):
                out.setdefault(str(code), str(source or level or "unknown"))
        finally:
            conn.close()
    except Exception:
        pass
    return out


def _load_sector_trend_from_db(before_day):
    """板块四象限读数（截至**昨收**），来自 sector_quadrant_obs 里严格早于 before_day 的最近一日。

    为什么必须带日期上界（§W10 现场缺陷 2026-12-08）：这张表**本函数的上游**每 5 分钟
    烘焙一次就会重写当日行，而这里的旧形状只带 state/rps20/breadth 三列。不加日期上界时，
    同一天第二次烘焙读到的是**今天自己刚写的行**，于是"数据源里已有该板块" ⇒ 新算的
    mom5/mom20/crowd/crowd_pct 被丢掉，落表又把那四列写成 NULL（生产 20261208 实测：
    34 行里只有 rps20/breadth/state 有值）。"截至昨收"必须真的取昨日。
    English: reads the latest observation day strictly BEFORE `before_day`. Today's own rows
    must never feed back into the merge: they only carry state/rps20/breadth, so re-reading
    them would drop (and then persist as NULL) the freshly computed momentum/crowding columns.
    """
    out = {}
    day = ""
    try:
        import sqlite3
        conn = sqlite3.connect("file:%s?mode=ro" % LIVE_DB, uri=True, timeout=5)
        try:
            # §SECTOR-FACTOR：把这份库补读数"是哪一天"一并带出（供缺省新鲜度闸与排障读数）。
            # 查的仍是同一把 WHERE day < ?，只取上界，取不到就是空串。
            row = conn.execute(
                "SELECT MAX(day) FROM sector_quadrant_obs WHERE day < ?",
                (str(before_day),)).fetchone()
            day = str((row[0] if row else "") or "")
            for sector, state, rps20, breadth in conn.execute(
                    "SELECT sector, state, rps20, breadth FROM sector_quadrant_obs "
                    "WHERE day=(SELECT MAX(day) FROM sector_quadrant_obs WHERE day < ?)",
                    (str(before_day),)):
                out[str(sector)] = {"state": str(state or ""),
                                    "rps20": rps20, "breadth": breadth}
        finally:
            conn.close()
    except Exception:
        pass
    return day, out


def _merge_sector_trend(fresh, carried):
    """本轮算出来的读数优先；上日读数只补本轮算不出的板块（不覆盖、不回写）。

    样本不足（min_members）时 `_sector_trend_of` 会整块跳过该板块。这里保留上一交易日的
    象限只用于载体逐票动作矩阵的稳定性，**它不是当天的读数**，所以只进载体，不落观测表。
    English: fresh readings always win; the previous close only fills sectors this round could
    not compute (too few members) and is passed to the carrier only — never persisted as today.
    """
    merged = dict(fresh or {})
    for name, item in (carried or {}).items():
        if name not in merged:
            merged[name] = item
    return merged


# §SECTOR-FACTOR：库补的象限最多允许比今天旧几天。夜间链 steps 目前不含 sector_quadrant
# （owner 2026-12-08 已裁加入，但上线前观测会停住），没有这道年龄闸时盒子会拿几周前的
# 象限天天打分而读面上完全正常（静默失效）。5 天覆盖周末 + 一个短假期。
# English: max age (natural days) for the DB-carried quadrant table; older than this is dropped
# so a stalled observation chain cannot feed stale quadrants into live sizing unnoticed.
SECTOR_STATE_MAX_AGE_DAYS = 5


def _sector_state_age_days(day, today):
    """`day` 比 `today` 早几个自然日；任一侧空串/不可解析 ⇒ None。

    None 在上层被当成"过陈旧、丢弃库补那份"（方向与"看不见就弃权"一致），
    绝不因为算不出年龄就当它新鲜。
    English: natural-day age of `day` vs `today`; unparsable input returns None and the caller
    treats that as stale — never as fresh.
    """
    try:
        d0 = datetime.datetime.strptime(str(day or ""), "%Y%m%d")
        d1 = datetime.datetime.strptime(str(today or ""), "%Y%m%d")
    except (TypeError, ValueError):
        return None
    return (d1 - d0).days


SEESAW_STATE = os.path.join(DATA_DIR, "seesaw_state_%s.json" % ACCOUNT_UID)


def _code_stats(precalc_all):
    """每只票的 5/20 日收益、当日成交额、是否在 MA20 上方（一次遍历，两个调用方共用）。"""
    out = {}
    for code, row in (precalc_all or {}).items():
        seq = (row or {}).get("bars_seq") or {}
        rows = seq.get("rows") or []
        scale = float(seq.get("scale") or 1000.0)
        if len(rows) < 21:
            continue
        try:
            closes = [float(item[2]) / scale for item in rows[-21:]]
            amount = float(rows[-1][4]) if len(rows[-1]) > 4 else 0.0
        except (TypeError, ValueError, IndexError):
            continue
        if closes[-21] <= 0 or closes[-6] <= 0:
            continue
        out[str(code)] = {
            "ret5": closes[-1] / closes[-6] - 1.0,
            "ret20": closes[-1] / closes[-21] - 1.0,
            "amount": amount,
            "above": closes[-1] > sum(closes[-20:]) / 20.0,
        }
    return out


def _median(values):
    ordered = sorted(values)
    n = len(ordered)
    if not n:
        return None
    mid = n // 2
    return ordered[mid] if n % 2 else (ordered[mid - 1] + ordered[mid]) / 2.0


def _pool_returns(stats, sector_map, pool_sectors):
    """一个攻守池的 5/20 日收益中位数（%）；池内不足 3 只返回 None（不猜）。"""
    rets5, rets20 = [], []
    for code, item in stats.items():
        if sector_map.get(code) in pool_sectors:
            rets5.append(item["ret5"])
            rets20.append(item["ret20"])
    if len(rets20) < 3:
        return None, None
    return _median(rets5) * 100.0, _median(rets20) * 100.0


def _seesaw_state(off20, def20, off5, def5, prev, band, slope_band):
    """攻守跷跷板状态机（带滞回，防阈值附近每轮翻面）。

    进入某状态要跨过 band，退出要回到 band×0.6——否则同一个阈值上的抖动会让
    "卖出资格"每 5 分钟翻一次，做 T 被反复掐断。

    五状态：offense_leading / turning_to_defense / balanced / turning_to_offense /
    defense_leading。两个 turning_* 是最有价值的预警态（转向往往先发生在斜率上）。
    """
    if off20 is None or def20 is None:
        return "balanced"
    diff = off20 - def20
    slope = (off5 or 0.0) - (def5 or 0.0)
    exit_band = band * 0.6
    if prev == "turning_to_defense" and (diff >= 0 or slope >= 0):
        # §484 owner 精确退出条件：转向防守一旦 slope/diff 转正即退出回 balanced，
        # 不在同一轮二次走 slope 分类直接变成 turning_to_offense。
        return "balanced"
    if prev == "offense_leading":
        state = "offense_leading" if diff > exit_band else "balanced"
    elif prev == "defense_leading":
        state = "defense_leading" if diff < -exit_band else "balanced"
    elif diff >= band:
        state = "offense_leading"
    elif diff <= -band:
        state = "defense_leading"
    else:
        state = "balanced"
    if state == "balanced":
        if slope <= -slope_band:
            state = "turning_to_defense"
        elif slope >= slope_band:
            state = "turning_to_offense"
    return state


def _seesaw_actions(state):
    """二维动作矩阵（相对状态 × 池归属）→ 每只票的动作。

    hold_only  = 只保筹码（禁净卖出，做 T 保留）
    hold_and_t = 跳过 Stage-0 半仓止盈，只做 T
    reduce_only= 只留保护腿（止盈/做 T 都不新开，跌破成本仍有清仓腿）
    normal     = 常规阶梯
    """
    return {
        "offense_leading": ("normal", "hold_and_t"),
        "turning_to_defense": ("reduce_only", "hold_only"),
        "balanced": ("normal", "normal"),
        "turning_to_offense": ("normal", "normal"),
        "defense_leading": ("reduce_only", "hold_only"),
    }[state]


def _load_seesaw_prev():
    try:
        with open(SEESAW_STATE, encoding="utf-8") as fh:
            return str((json.load(fh) or {}).get("state") or "")
    except (OSError, ValueError):
        return ""


def _bars_asof(precalc_all):
    """§484：每票 bars_seq 末根日期 + 全池最老/中位数 as-of + 来源指纹。"""
    per = {}
    srcs = set()
    for code, row in (precalc_all or {}).items():
        seq = (row or {}).get("bars_seq") or {}
        rows = seq.get("rows") or []
        if not rows:
            continue
        last = rows[-1]
        if len(last) < 6:
            continue
        try:
            day = int(str(last[5])[:8])
        except (TypeError, ValueError):
            continue
        per[str(code)] = day
        srcs.add(str(seq.get("source") or seq.get("basis") or "precalc"))
    vals = sorted(per.values())
    if not vals:
        return {"per_code": {}, "asof_min": None, "asof_median": None,
                "source_digest": "", "n": 0}
    return {"per_code": per, "asof_min": vals[0], "asof_median": _median(vals),
            "source_digest": hashlib.sha256(",".join(sorted(srcs)).encode()).hexdigest()[:12],
            "n": len(vals)}


def _defensive_hold_ok(def5, sector_state, breadth, breadth_line, min_ret5):
    """§484：自动防守标签必须建立在正数防守收益 + 板块非退潮 + 宽度达标之上。"""
    try:
        d5 = float(def5)
        bl = float(breadth_line)
    except (TypeError, ValueError):
        return False
    if not math.isfinite(d5) or not math.isfinite(bl) or d5 <= float(min_ret5 or 0.0):
        return False
    if str(sector_state or "unknown") == "retreat":
        return False
    try:
        br = float(breadth)
    except (TypeError, ValueError):
        return False
    return math.isfinite(br) and br >= bl


def _calendar_coverage(conn, start_day, today, table="trade_cal"):
    """§484/§481：校验自然日区间逐日有 calendar row，且 today 行存在。

    只取 MAX(cal_date) 不足以证明中间无洞；任一行缺失/重复/格式错误即
    complete=False，调用方据此弃权，绝不按 weekday 猜假期。
    """
    def _d(s):
        try:
            return datetime.datetime.strptime(str(s)[:10].replace("-", ""), "%Y%m%d").date()
        except (TypeError, ValueError):
            return None

    d0, d1 = _d(start_day), _d(today)
    if d0 is None or d1 is None or d0 > d1:
        return {"complete": False, "asof": None, "source": table,
                "version": None, "coverage_start": str(start_day),
                "coverage_end": str(today), "sessions": 0}
    rows = conn.execute(
        "SELECT cal_date, is_open FROM %s WHERE cal_date>=? AND cal_date<=?" % table,
        (d0.strftime("%Y%m%d"), d1.strftime("%Y%m%d"))).fetchall()
    seen = {}
    for cal, is_open in rows:
        dd = _d(cal)
        if dd is None or dd in seen:
            return {"complete": False, "asof": None, "source": table,
                    "version": None, "coverage_start": d0.strftime("%Y%m%d"),
                    "coverage_end": d1.strftime("%Y%m%d"), "sessions": 0}
        seen[dd] = int(is_open or 0)
    cur = d0
    while cur <= d1:
        if cur not in seen:
            return {"complete": False, "asof": None, "source": table,
                    "version": None, "coverage_start": d0.strftime("%Y%m%d"),
                    "coverage_end": d1.strftime("%Y%m%d"), "sessions": 0}
        cur += datetime.timedelta(days=1)
    if d1 not in seen or seen[d1] == 0:
        return {"complete": False, "asof": None, "source": table,
                "version": None, "coverage_start": d0.strftime("%Y%m%d"),
                "coverage_end": d1.strftime("%Y%m%d"), "sessions": 0}
    return {"complete": True, "asof": d1.strftime("%Y%m%d"), "source": table,
            "version": hashlib.sha256(
                (",".join("%s:%d" % (k.strftime("%Y%m%d"), v)
                          for k, v in sorted(seen.items()))).encode()).hexdigest()[:12],
            "coverage_start": d0.strftime("%Y%m%d"),
            "coverage_end": d1.strftime("%Y%m%d"),
            "sessions": sum(1 for v in seen.values() if v > 0)}


_SEESAW_LAST_EXTRA = {}


def _save_seesaw_prev(state, extra=None):
    try:
        hist = []
        try:
            with open(SEESAW_STATE, encoding="utf-8") as fh:
                hist = list((json.load(fh) or {}).get("history") or [])
        except (OSError, ValueError):
            hist = []
        meta = extra if extra is not None else _SEESAW_LAST_EXTRA
        item = {"at": _bj_now().isoformat(), "state": state,
                "diff": (meta or {}).get("diff"), "slope": (meta or {}).get("slope"),
                "bars_asof": (meta or {}).get("bars_asof")}
        hist.append(item)
        doc = {"state": state, "at": item["at"], "history": hist[-20:]}
        with open(SEESAW_STATE, "w", encoding="utf-8") as fh:
            json.dump(doc, fh)
    except OSError as exc:  # noqa: BLE001 — 状态写不下去只影响滞回，不影响本轮判定
        print("HOTRELOAD_SEESAW_STATE_MISS %s" % repr(exc)[:80])


def _write_sector_obs(day, sector_trend, params):
    """把当日四象限读数落进 live.db.sector_quadrant_obs（W10 的观测底座）。

    为什么在烘焙里顺手写：读数和落表用的是**同一份**计算结果，分成两个进程就必然
    出现"表里的 state 和载体里的 state 不是同一次算的"这种无法解释的偏差。
    写失败只打印，不阻断烘焙——观测是旁路，不能因为它让卖出腿拿不到参数。

    params_json **记录本次生效的三个分类阈值**（不是每行的 rps/crowd 值——那两列
    本来就是行级读数，写进 params 既重复又让"这一版是按哪套阈值分的象限"无从追溯）。
    研究侧优化要调的正是这三个数；归属不清的 params 会让历史评估无法对账。

    重复烘焙必须是**幂等更新自己那几列**（§W10 现场缺陷 2026-12-08）：旧写法
    INSERT OR REPLACE 会整行替换，把研究链回填的 fwd1/fwd3/fwd5/amp_pct 一起抹成 NULL。
    现在 ON CONFLICT(day,sector) 只更新本节拍得出的九列，衍生列原样保留。
    English: params_json records the effective classification thresholds, not per-row readings,
    so the research loop can attribute each historical evaluation to the cut-offs that produced
    it. Re-bakes upsert only the columns computed here, preserving the forward/amplitude cells
    filled later by the research backfill (the old INSERT OR REPLACE erased them).
    """
    if not sector_trend:
        return 0
    try:
        import sqlite3
        conn = sqlite3.connect(LIVE_DB, timeout=3)
    except Exception as exc:  # noqa: BLE001
        print("HOTRELOAD_SECTOR_OBS_MISS %s" % repr(exc)[:80])
        return 0
    thresholds = {
        "rps_strong": float((params or {}).get("sector_rps_strong") or 70.0),
        "crowd_hot": float((params or {}).get("sector_crowd_hot") or 80.0),
        "breadth_line": float((params or {}).get("sector_breadth_line") or 0.5),
        "min_members": int((params or {}).get("sector_min_members") or 5),
    }
    th_json = json.dumps(thresholds, sort_keys=True)
    written = 0
    try:
        for sector, item in sector_trend.items():
            try:
                conn.execute(
                    "INSERT INTO sector_quadrant_obs"
                    "(day, sector, rps20, mom5, mom20, crowd, crowd_pct, breadth, state,"
                    " params_json, created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)"
                    " ON CONFLICT(day, sector) DO UPDATE SET"
                    " rps20=excluded.rps20, mom5=excluded.mom5, mom20=excluded.mom20,"
                    " crowd=excluded.crowd, crowd_pct=excluded.crowd_pct,"
                    " breadth=excluded.breadth, state=excluded.state,"
                    " params_json=excluded.params_json, created_at=excluded.created_at",
                    (day, sector, item.get("rps20"), item.get("mom5"), item.get("mom20"),
                     item.get("crowd"), item.get("crowd_pct"), item.get("breadth"),
                     item.get("state"), th_json,
                     _bj_now().isoformat(timespec="seconds")))
                written += 1
            except Exception:  # noqa: BLE001 — 单行失败不影响其它板块
                continue
        conn.commit()
    finally:
        conn.close()
    print("HOTRELOAD_SECTOR_OBS day=%s rows=%d thresholds=%s" % (day, written, th_json))
    return written


def _load_pool_config():
    """Read the account-level offensive/defensive sector lists (qmt.pools).

    No industry name may live in this file: the owner changes themes by editing
    the account config, not by shipping a release. Missing config => empty sets,
    which degrades to pool="neutral" (never to a hardcoded guess).
    """
    candidates = [os.path.join(DATA_DIR, "accounts", ACCOUNT_UID, "config.json"),
                  CONFIG_PATH]
    for path in candidates:
        try:
            with open(path, encoding="utf-8") as fh:
                doc = json.load(fh) or {}
        except (OSError, ValueError):
            continue
        qmt = doc.get("qmt") or {}
        pools = qmt.get("pools") or {}
        off = {str(item) for item in (pools.get("offensive") or [])}
        dfn = {str(item) for item in (pools.get("defensive") or [])}
        if off or dfn:
            return off, dfn
    return set(), set()


def _sector_trend_of(precalc_all, sector_map, params):
    """Four-quadrant sector reading computed from the baked daily series.

    rps20  = cross-sectional percentile of the sector's median 20-day return (0-100)
    crowd  = sector turnover share today (raw, 0-1): sector amount / market amount
    crowd_pct = cross-sectional rank of `crowd` against the other sectors (0-100).
             A rank, not a 20-day percentile: per-sector amount history is not
             baked, and a rank keeps the axis comparable across days. The carrier
             judges heat on this rank; the observation table keeps both columns.
    breadth= share of members trading above their own MA20
    state  = offense / overheat / latent / retreat (thresholds from PARAMS)
    """
    strong = float(params.get("sector_rps_strong") or 70.0)
    hot = float(params.get("sector_crowd_hot") or 80.0)
    line = float(params.get("sector_breadth_line") or 0.5)
    min_members = int(params.get("sector_min_members") or 5)
    per_code = {}
    total_amount = 0.0
    for code, row in (precalc_all or {}).items():
        seq = (row or {}).get("bars_seq") or {}
        rows = seq.get("rows") or []
        scale = float(seq.get("scale") or 1000.0)
        if len(rows) < 21:
            continue
        try:
            closes = [float(item[2]) / scale for item in rows[-21:]]
            amount = float(rows[-1][4]) if len(rows[-1]) > 4 else 0.0
        except (TypeError, ValueError, IndexError):
            continue
        if closes[-21] <= 0 or closes[-6] <= 0:
            continue
        ma20 = sum(closes[-20:]) / 20.0
        per_code[str(code)] = {
            "ret5": closes[-1] / closes[-6] - 1.0,
            "ret20": closes[-1] / closes[-21] - 1.0,
            "amount": amount,
            "above": closes[-1] > ma20,
        }
        total_amount += max(amount, 0.0)
    groups = {}
    for code, item in per_code.items():
        sector = sector_map.get(code)
        if not sector:
            continue
        groups.setdefault(sector, []).append(item)

    def _median(values):
        ordered = sorted(values)
        n = len(ordered)
        if not n:
            return None
        mid = n // 2
        return ordered[mid] if n % 2 else (ordered[mid - 1] + ordered[mid]) / 2.0

    raw = {}
    for sector, items in groups.items():
        if len(items) < min_members:
            continue
        mom5 = _median([item["ret5"] for item in items])
        mom20 = _median([item["ret20"] for item in items])
        crowd = (sum(item["amount"] for item in items) / total_amount) if total_amount > 0 else 0.0
        breadth = sum(1 for item in items if item["above"]) / float(len(items))
        raw[sector] = {"mom5": mom5, "mom20": mom20, "crowd": crowd, "breadth": breadth}

    if not raw:
        return {}
    ordered_rps = sorted(raw.items(), key=lambda kv: kv[1]["mom20"])
    ordered_crowd = sorted(raw.items(), key=lambda kv: kv[1]["crowd"])
    n = len(raw)
    out = {}
    for rank, (sector, item) in enumerate(ordered_rps):
        rps = (rank / float(n - 1) * 100.0) if n > 1 else 50.0
        crowd_rank = [i for i, (name, _v) in enumerate(ordered_crowd) if name == sector]
        crowd_pct = (crowd_rank[0] / float(n - 1) * 100.0) if n > 1 and crowd_rank else 50.0
        if rps >= strong and crowd_pct < hot:
            state = "offense"
        elif rps >= strong:
            state = "overheat"
        elif crowd_pct < hot and item["breadth"] >= line:
            state = "latent"
        else:
            state = "retreat"
        out[sector] = {"state": state, "rps20": round(rps, 2),
                       # crowd 是原始成交额占比（0~1），crowd_pct 是它的横截面分位；
                       # 观测表两列都要（§2 的口径），载体判据只用 crowd_pct。
                       "crowd": round(item["crowd"], 6),
                       "crowd_pct": round(crowd_pct, 2),
                       "breadth": round(item["breadth"], 4),
                       "mom5": round(item["mom5"], 6), "mom20": round(item["mom20"], 6)}
    return out


def bake_sector_trend(qc=None):
    """§SECTOR-FACTOR：返回 (day, trend)，trend 是 sector -> {state, ...} 的
    **截至昨收**静态快照，供烘焙与持仓共用一次计算。

    `qc` 只为与 `bake_tp_plan(qc)` 同形（本函数只依赖 precalc / 板块表 / 烘参数文件，
    **不读账号配置**；谁将来想让象限吃账号配置，先想清楚"一台盒子只有一个账号"这个前提）。

    day 是这份表的新鲜度来源（紧凑 YYYYMMDD）：现算成功时取当日 precalc 的 day，
    现算缺板块、靠库补时取 `_load_sector_trend_from_db(today)` 回来的那天。
    它只用来填 `params.sector_state_day`（排障）与打读数行，**不进 sha**（见 bake_sector_trend 的调用点）。

    口径（顺序不许换）：
      1) `_sector_trend_of(precalc, sector_map, params)` 用当日 precalc 现算——precalc 是盘前
         按昨收烘的，所以它天然就是"截至昨收"；
      2) 库里 `sector_quadrant_obs` 的最近一天**只补现算缺的板块**（例如样本不足被
         `sector_min_members` 挡掉的），且 `MAX(day)` 必须落在 `SECTOR_STATE_MAX_AGE_DAYS`
         个自然日内，否则**丢弃库补那一份**（现算仍是主源）并打 `HOTRELOAD_SECTOR_STATE_STALE`。
         不收这条闸的后果：夜间链 steps 目前**不含** `sector_quadrant`（AGENTS §W10），
         观测会停在某一天，盒子会拿几周前的象限天天打分，且读面上看不出来。

    三个 load 各自兜底：任何一份读不到都只让"现算"这一路变空，绝不让烘焙抛（现有单测用
    极简夹具直接调 bake_tp_plan，本条是它们还能跑的前提）。
    English: returns the as-of-last-close quadrant table plus its day; every load degrades to
    empty rather than raising, matching bake_tp_plan's fail-open-to-abstain posture.
    """
    today = _shared_day()
    try:
        _precalc_meta, precalc_all = load_precalc()
    except Exception:  # noqa: BLE001
        _precalc_meta, precalc_all = {}, None
    precalc_all = precalc_all or {}
    try:
        sector_map = _load_sector_map() or {}
    except Exception:  # noqa: BLE001
        sector_map = {}
    tp_params = {}
    try:
        with open(os.path.join(BUILD_DIR, "qmt_gateway", "local_executor_params.json"),
                  encoding="utf-8") as fh:
            tp_params = json.load(fh).get("params") or {}
    except (OSError, ValueError):
        tp_params = {}

    # ① 现算（主源）：precalc 是盘前按昨收烘的，所以它天然"截至昨收"。
    fresh_trend = _sector_trend_of(precalc_all, sector_map, tp_params) or {}
    # ② 库补（只补现算缺的板块，且必须够新；不够新就整份丢弃，现算仍是主源）。
    db_day, carried = _load_sector_trend_from_db(today)
    stale = 0
    _age = _sector_state_age_days(db_day, today)
    if carried and (_age is None or _age > SECTOR_STATE_MAX_AGE_DAYS):
        carried, stale = {}, 1
        print("HOTRELOAD_SECTOR_STATE_STALE day=%s max_age_days=%d"
              % (db_day or "-", SECTOR_STATE_MAX_AGE_DAYS))
    sector_trend = _merge_sector_trend(fresh_trend, carried)
    # ③ 观测只落**本轮真算的**（库补那份不落表）。变量名 fresh_trend 是 §319 ② 的正锚。
    _write_sector_obs(today, fresh_trend, tp_params)

    from_db = sum(1 for name in carried if name not in fresh_trend)
    day = today if fresh_trend else (db_day or "")
    print("HOTRELOAD_SECTOR_STATE n=%d computed=%d from_db=%d day=%s stale=%d"
          % (len(sector_trend), len(fresh_trend), from_db, day or "-", stale))
    return day, sector_trend


def bake_tp_plan(qc=None, sector_trend=None):
    """§TP-LADDER-20261124：把「每只持仓的止盈梯子起点」从云端真源烘进载体。

    载体没有磁盘（券商禁令）、每次投递都重载策略，柜台 POSITION 行又不带入场战法与
    峰值 ⇒ 三件事只能云端算好：**入场战法**（决定止盈点）、**开仓日**（决定峰值窗口）、
    **Stage**（卖过一半没有）。真源只有一处：live.db 的 fills——按时间正序模拟净头寸，
    头寸从 0 变正的那一刻就是开仓日与战法（signal_id = buy:<码>:<战法>:<日>）；
    成交里出现 sell:<码>:tp:<日> 即 Stage 1（§TP-LADDER 的 qmt.go 卖出补链写的）。

    ⚠️ 不用 real_positions.signal_id/strategy/buy_date 判这两件事：对账快照建的行三列全空，
    成交 UPDATE 分支也不写（实读 000680/000521/000415 全空，而成交明明是 buy:...:fac_160）。
    它们只用来做两件事：确认"现在还持有"、以及给峰值补一个最高价读数。

    峰值 = max(real_positions.highest_price, 开仓日至今的 daily.high)。
    全量或弃权：库读不到 → 空表 ⇒ 载体整条阶梯弃权（fail-closed，绝不按 0 当真）。
    """
    today = _shared_day()
    today_dash = _shared_day_dash()
    # §SECTOR-FACTOR：没传象限表就自己算一份（保持旧调用/旧测试可直接跑）。
    # 传了实参就**绝不重算**——主流程要求"持仓看到的象限"与烘进 params 的是同一份。
    # English: compute the quadrant table only when the caller did not pass one.
    if sector_trend is None:
        _unused_day, sector_trend = bake_sector_trend(qc)
    tp_params = {}
    try:
        with open(os.path.join(BUILD_DIR, "qmt_gateway", "local_executor_params.json"),
                  encoding="utf-8") as fh:
            tp_params = json.load(fh).get("params") or {}
    except (OSError, ValueError):
        tp_params = {}
    if qc is None:
        try:
            qc, _rules = load_live()
        except Exception as exc:  # noqa: BLE001 — 读不到配置只影响"显式值优先"
            print("HOTRELOAD_TP_PLAN_CONFIG_MISS %s" % repr(exc)[:80])
            qc = {}

    # §HUANGTAI §3.6（owner 裁决 #7）：没有分配过盒子 key 的账号不烘计划。
    # 与扇出/上行同一判据（accounts/<uid>/box_key.json）；兼容期缺文件即未分配。
    if not box_key_allocated(ACCOUNT_UID, DATA_DIR):
        print("HOTRELOAD_TP_PLAN_SKIP reason=no_box_key uid=%s" % ACCOUNT_UID)
        return {}

    # §HUANGTAI-TP-AUDIT-20261207 (owner ruling #4): a non-live account keeps its
    # cost in the MANUAL book. The cloud must not replay fills for it, must not
    # write `tp_plan.cost`, and must not bake `prev_close`/`limit_pct` (there is
    # no box leg to consume them). An explicitly `enabled=false` account bakes
    # NOTHING, so a stale plan from an earlier live period cannot leak through.
    if isinstance(qc, dict) and qc.get("qmt") is not None:
        if not bool((qc.get("qmt") or {}).get("enabled")):
            print("HOTRELOAD_TP_PLAN_SKIP reason=not_live uid=%s" % ACCOUNT_UID)
            return {}

    # ---- 1) 按成交重建「现在这一轮建仓」：开仓日、战法、Stage ----
    legs = {}
    try:
        import sqlite3
        conn = sqlite3.connect("file:%s?mode=ro" % LIVE_DB, uri=True, timeout=5)
        try:
            # §HUANGTAI-TP-AUDIT-20261207 (owner ruling #2): `fee` joins the replay
            # so the baked `cost` is the SAME arithmetic as
            # `store.replayCostBasisDetailed` (buy amount = price*qty + fee).
            cur = conn.execute(
                "SELECT code, side, qty, traded_at, signal_id, price, "
                "COALESCE(fee, 0) FROM fills "
                "WHERE user_id=? ORDER BY traded_at, id", (ACCOUNT_UID,))
            for code, side, qty, traded_at, signal_id, price, fee in cur:
                c = norm(code)
                if len(c) != 6 or not c.isdigit():
                    continue
                st = legs.setdefault(c, {"net": 0, "amount": 0.0, "open": None,
                                         "strategy": "", "stage": 0,
                                         "open_price": None})
                try:
                    q = int(qty or 0)
                except (TypeError, ValueError):
                    q = 0
                if q <= 0:
                    continue
                px = _float_or_none(price)
                fe = _float_or_none(fee) or 0.0
                if str(side) == "买入":
                    net_after = st["net"] + q
                    # 加权成本：与 WeightedCost 同口径（含费、只加买入）。
                    if px is not None and px > 0:
                        st["amount"] = st["amount"] + px * q + fe
                    # D2 2026-11-25：段重置两条判据——
                    #   ① 净头寸从 0 起来（清仓后重建，原行为）；
                    #   ② 这笔买入本身就是当前头寸的主体（零头被打断）。
                    # `stage == 0` 是硬约束：Stage 1 之后的大额加仓**不许**把阶梯
                    # 打回 Stage 0，否则同一只票当天会被再卖一次半仓。
                    if st["stage"] == 0 and (st["net"] <= 0 or
                                             q * 100.0 >= net_after * TP_REBASE_SHARE_PCT):
                        st["open"] = str(traded_at or "")[:10] or None
                        st["strategy"] = _strategy_of_signal(signal_id)
                        st["stage"] = 0
                        # 分母只在该段第一笔（或主体那笔）上写；同段后续加仓不覆盖。
                        try:
                            st["open_price"] = float(price) if price else None
                        except (TypeError, ValueError):
                            st["open_price"] = None
                    st["net"] = net_after
                else:
                    st["net"] -= q
                    if st["net"] <= 0:
                        # 清仓：下一笔买入才算新一轮建仓，阶梯从 Stage 0 重来。
                        st["net"] = 0
                        st["amount"] = 0.0
                        st["open"] = None
                        st["strategy"] = ""
                        st["stage"] = 0
                        st["open_price"] = None
                    else:
                        # 卖出：移动加权平均——单价不变，按比例扣减成本额。
                        st["amount"] = st["amount"] * (float(st["net"]) / (st["net"] + q))
                        if _leg_of_signal(signal_id) == "tp":
                            st["stage"] = 1
        finally:
            conn.close()
    except Exception as exc:  # noqa: BLE001 — 库缺表/锁繁忙 → 空表，载体 fail-closed
        print("HOTRELOAD_TP_PLAN_FALLBACK %s" % repr(exc)[:80])
        return {}

    # ---- 2) 现在真的还持有什么（real_positions）+ 峰值读数 ----
    held = {}
    flags = {}
    flags_known = False
    try:
        import sqlite3
        conn = sqlite3.connect("file:%s?mode=ro" % LIVE_DB, uri=True, timeout=5)
        try:
            cur = conn.execute(
                "SELECT ts_code, COALESCE(qty,0), COALESCE(highest_price,0) FROM real_positions "
                "WHERE user_id=? AND COALESCE(qty,0)>0", (ACCOUNT_UID,))
            for code, qty, highest in cur:
                held[norm(code)] = float(highest or 0)
            # §HOLD-ONLY：人工标记独立表，柜台对账永不覆盖。
            # §484/§481：任何读取异常/畸形行都令 manual_lock_known=False（绝不默认未锁）。
            try:
                for code, ho, df, pr in conn.execute(
                        "SELECT ts_code, hold_only, defensive, priority "
                        "FROM position_flags WHERE user_id=?", (ACCOUNT_UID,)):
                    flags[norm(code)] = {"hold_only": bool(ho), "defensive": bool(df),
                                         "priority": int(pr or 0)}
                flags_known = True
            except (sqlite3.OperationalError, sqlite3.DatabaseError, TypeError, ValueError):
                flags_known = False
                print("HOTRELOAD_FLAGS_UNKNOWN reason=unreadable")
        finally:
            conn.close()
    except Exception as exc:  # noqa: BLE001
        print("HOTRELOAD_TP_PLAN_HELD_FALLBACK %s" % repr(exc)[:80])
        return {}

    # §SELL-EXIT-20261208：趋势/板块/攻守池读数（云端预计算，截至昨收，盘中稳定）。
    sector_map = _load_sector_map()
    sector_src_map = _load_sector_src_map()
    # §SELL-EXIT-20261208 C1: precalc is NOT in local_executor_params.json (that file
    # carries knobs only). It lives in local_executor_precalc.json, under the same
    # "today only, never overnight" rule as load_precalc(). Reading the knob file made
    # trend_stock "unknown" for every symbol, so the whole trend layer silently no-op.
    try:
        _precalc_meta, precalc_all = load_precalc()
    except Exception:  # noqa: BLE001 -- a broken pregen must not block the ladder
        precalc_all = {}
    precalc_all = precalc_all or {}
    pool_off, pool_def = _load_pool_config()
    # §SEESAW：攻守跷跷板。默认开（owner 2026-12-08「要开实盘，不要影子」），
    # seesaw_enabled=false 才回到"只按四象限逐票判"的旧口径。
    stats = _code_stats(precalc_all)
    _bars_meta = _bars_asof(precalc_all)
    _max_lag = int(tp_params.get("seesaw_bars_max_lag_days")
                   if tp_params.get("seesaw_bars_max_lag_days") is not None else 1)
    _min_ret5 = float(tp_params.get("seesaw_defensive_min_ret5_pct") or 0.0)
    _cal = {"complete": False, "asof": None, "source": "trade_cal",
            "version": None, "coverage_start": "", "coverage_end": today,
            "sessions": 0}
    _bar_lag = None
    try:
        import sqlite3
        conn = sqlite3.connect("file:%s?mode=ro" % HOTRELOAD_DB, uri=True, timeout=5)
        try:
            _start = "%08d" % _bars_meta["asof_min"] if _bars_meta["asof_min"] else today
            _cal = _calendar_coverage(conn, _start, today)
            if _cal["complete"]:
                rows = conn.execute(
                    "SELECT cal_date, is_open FROM trade_cal WHERE cal_date>? AND cal_date<=?",
                    (str(_bars_meta["asof_min"]), today)).fetchall()
                _bar_lag = sum(1 for _d, _o in rows if int(_o or 0) > 0)
        finally:
            conn.close()
    except Exception as exc:  # noqa: BLE001 - calendar unreadable => unknown, never guess
        print("HOTRELOAD_SEESAW_CALENDAR_MISS %s" % repr(exc)[:80])
    _seesaw_fresh = bool(_cal["complete"] and _bar_lag is not None
                         and _bars_meta["asof_min"] is not None
                         and _bar_lag <= _max_lag)
    # §484：只用新鲜 bars 算攻守池；覆盖/样本量不足一律 unknown。
    _pool_configured = len(set(pool_off) | set(pool_def))
    _eligible_n = sum(1 for c in stats if c in set(pool_off) | set(pool_def))
    _coverage_pct = (round(_eligible_n / float(_pool_configured) * 100.0, 2)
                     if _pool_configured else None)
    if _seesaw_fresh and _eligible_n >= max(3, int(tp_params.get("sector_min_members") or 5)) \
            and _pool_configured > 0 and _coverage_pct is not None and _coverage_pct >= 100.0:
        _off5, _off20 = _pool_returns(stats, sector_map, pool_off)
        _def5, _def20 = _pool_returns(stats, sector_map, pool_def)
    else:
        _off5 = _off20 = _def5 = _def20 = None
    _band = float(tp_params.get("seesaw_band_pct") or 2.0)
    _slope_band = float(tp_params.get("seesaw_slope_band_pct") or 1.0)
    _prev_state = _load_seesaw_prev()
    if _seesaw_fresh and _off20 is not None and _def20 is not None:
        seesaw_state = _seesaw_state(_off20, _def20, _off5, _def5, _prev_state, _band, _slope_band)
    else:
        seesaw_state = "balanced"
        print("HOTRELOAD_SEESAW_STALE bars_asof=%s lag=%s cal_complete=%s"
              % (_bars_meta["asof_min"], _bar_lag, _cal["complete"]))
    seesaw_on = tp_params.get("seesaw_enabled") is not False
    if seesaw_on:
        _SEESAW_LAST_EXTRA = {
            "diff": (None if _off20 is None or _def20 is None else _off20 - _def20),
            "slope": (None if _off5 is None or _def5 is None else _off5 - _def5),
            "bars_asof": _bars_meta["asof_min"]}
        # 单参调用兼容既有夹具桩（§450）；history 额外字段由 _SEESAW_LAST_EXTRA 透传。
        _save_seesaw_prev(seesaw_state)
    _off_action, _def_action = _seesaw_actions(seesaw_state)
    _seesaw_quality = {"bars_asof": _bars_meta["asof_min"], "bar_lag": _bar_lag,
                       "calendar": _cal, "eligible_n": _eligible_n,
                       "configured_n": _pool_configured, "coverage_pct": _coverage_pct,
                       "asof_min": _bars_meta["asof_min"], "asof_max": _bars_meta["asof_median"],
                       "source_digest": _bars_meta["source_digest"],
                       "defensive_min_ret5_pct": _min_ret5, "fresh": _seesaw_fresh}
    _opslog_line("quant", "HOTRELOAD_SEESAW state=%s off20=%s def20=%s off5=%s def5=%s "
                 "bars_asof=%s prev=%s action_off=%s action_def=%s" % (
                     seesaw_state,
                     "na" if _off20 is None else round(_off20, 2),
                     "na" if _def20 is None else round(_def20, 2),
                     "na" if _off5 is None else round(_off5, 2),
                     "na" if _def5 is None else round(_def5, 2),
                     _bars_meta["asof_min"], _prev_state or "-",
                     _off_action, _def_action))
    print("HOTRELOAD_SEESAW state=%s off20=%s def20=%s off5=%s def5=%s prev=%s" % (
        seesaw_state,
        "na" if _off20 is None else round(_off20, 2),
        "na" if _def20 is None else round(_def20, 2),
        "na" if _off5 is None else round(_off5, 2),
        "na" if _def5 is None else round(_def5, 2),
        _prev_state or "-"))
    # §SECTOR-FACTOR：四象限已由调用方在 sha 之前算好并**传进来**（主流程算一次用两处：
    # 持仓 tp_plan 与 params.sector_state 必须是同一份）。这里若再算一遍就会覆盖传进来的表，
    # 还会把观测表写两次 —— 那正是本方案明确要避免的形状。
    # English: the quadrant table arrives via the `sector_trend` argument; never recompute here.

    out = {}
    manual = 0
    unknown = 0
    for code, highest in held.items():
        st = legs.get(code) or {}
        open_day = st.get("open")
        strategy = st.get("strategy") or ""
        if not open_day or st.get("net", 0) <= 0:
            # 没有可归属的买入成交：手动仓 / 成交史被截断。owner 裁决 8 说手动仓不参与
            # 止盈，方向是"不动它"，所以照实标 manual，载体据此两条腿都不过问。
            manual += 1
            out[code] = {"strategy": strategy, "open_date": open_day or "",
                         "stage": 0, "peak": round(highest, 4) if highest > 0 else None,
                         "tp_pct": None, "manual": True, "open_price": None,
                         "cost": None, "prev_close": None, "limit_pct": None,
                         "hold_only": bool((flags.get(code) or {}).get("hold_only")),
                         "defensive": bool((flags.get(code) or {}).get("defensive")),
                         "pool_priority": int((flags.get(code) or {}).get("priority") or 0),
                         "manual_lock": bool((flags.get(code) or {}).get("hold_only")),
                         "manual_lock_known": bool(flags_known)}
            continue
        # §14.1（2026-12-10 取消固定止盈）：tp_pct **恒为 None**——两条来源（账号显式
        # `_tp_explicit_pct` 与战法出厂 `TP_PCT_KNOB_BY_STRATEGY`）都断开。载体据此只走
        # 「峰值回撤」阶梯，不再有"到某个盈利点就卖一半"的固定止盈。下面两个定义保留供
        # 审计/回滚参考，但烘焙不再读取它们（方案 A：键保留、盒子不读）。
        # The fixed take-profit point is retired box-side: tp_pct is always None so the
        # carrier ladder triggers on peak-retrace only. The two helpers stay for audit but
        # are no longer consumed by the bake.
        tp_pct = None
        peak = highest if highest > 0 else None
        prev_close = None
        limit_pct = None
        try:
            import sqlite3
            conn = sqlite3.connect("file:%s?mode=ro" % HOTRELOAD_DB, uri=True, timeout=5)
            try:
                ts_code = _ts_code_of(code)
                row = conn.execute(
                    "SELECT MAX(high) FROM daily WHERE ts_code=? AND trade_date>=? AND trade_date<=?",
                    (ts_code, open_day.replace("-", ""), today_dash.replace("-", ""))
                ).fetchone()
                if row and row[0] is not None and float(row[0]) > 0:
                    daily_high = float(row[0])
                    peak = daily_high if peak is None else max(peak, daily_high)
                # §HUANGTAI-TP-AUDIT-20261207 (owner ruling #1 level 2): the box
                # clamps a sell limit against `prev_close * limit_pct`. Both are
                # baked here so the box never needs a second prefix table. Only
                # the most recent close BEFORE today counts (a today row would
                # already include the move we are trying to bound).
                if ts_code:
                    pr = conn.execute(
                        "SELECT close FROM daily WHERE ts_code=? AND trade_date<? "
                        "ORDER BY trade_date DESC LIMIT 1", (ts_code, today)).fetchone()
                    if pr and pr[0] is not None:
                        prev_close = _float_or_none(pr[0])
                    nm = conn.execute(
                        "SELECT name FROM stocks WHERE ts_code=?", (ts_code,)).fetchone()
                    limit_pct = _baked_limit_pct(tp_params, code,
                                                 (nm[0] if nm else ""))
            finally:
                conn.close()
        except Exception as exc:  # noqa: BLE001 — 峰值缺一条腿只影响阶梯宽容度
            print("HOTRELOAD_TP_PLAN_DAILY_MISS code=%s %s" % (code, repr(exc)[:60]))
        cost = None
        if st.get("net", 0) > 0 and st.get("amount", 0.0) > 0:
            cost = st["amount"] / float(st["net"])
        out[code] = {"strategy": strategy, "open_date": open_day,
                     "stage": int(st.get("stage") or 0),
                     "peak": round(peak, 4) if peak else None,
                     "tp_pct": tp_pct, "manual": False,
                     # D2：段起点价（止盈 pnl 的分母）。缺则载体回落 position_cost。
                     "open_price": (round(float(st.get("open_price")), 4)
                                    if st.get("open_price") else None),
                     # §HUANGTAI-TP-AUDIT-20261207：成本以 fills 实时重放为准
                     # （裁决 #2），回放值存在时载体不得再用首帧冻结值。
                     "cost": round(cost, 6) if cost else None,
                     # 限价三级降级的第 2/3 档原料（裁决 #1）。
                     "prev_close": round(prev_close, 4) if prev_close else None,
                     "limit_pct": limit_pct,
                     "hold_only": bool((flags.get(code) or {}).get("hold_only")),
                     "defensive": bool((flags.get(code) or {}).get("defensive")),
                     "pool_priority": int((flags.get(code) or {}).get("priority") or 0),
                     "manual_lock": bool((flags.get(code) or {}).get("hold_only")),
                     "manual_lock_known": bool(flags_known)}
    # §481/§484：每持仓的权威交易日历持有龄 + 跨日 idle_exit_episode 重建。
    # 字段随 tp_plan 烘入，盒端不读 trade_cal、不按 weekday 猜交易日。
    try:
        import sqlite3
        conn = sqlite3.connect("file:%s?mode=ro" % HOTRELOAD_DB, uri=True, timeout=5)
        try:
            for code, row in out.items():
                if not isinstance(row, dict):
                    continue
                open_day = str(row.get("open_date") or "").replace("-", "")
                if len(open_day) == 8 and open_day < today:
                    cal = _calendar_coverage(conn, open_day, today)
                    row["idle_calendar_asof"] = cal["asof"]
                    row["idle_calendar_source"] = cal["source"]
                    row["idle_calendar_version"] = cal["version"]
                    row["idle_calendar_coverage_start"] = cal["coverage_start"]
                    row["idle_calendar_coverage_end"] = cal["coverage_end"]
                    row["idle_calendar_complete"] = bool(cal["complete"])
                    row["idle_hold_sessions"] = (cal["sessions"] - 1) if cal["complete"] else None
                else:
                    row["idle_calendar_asof"] = None
                    row["idle_calendar_source"] = "trade_cal"
                    row["idle_calendar_version"] = None
                    row["idle_calendar_coverage_start"] = open_day or ""
                    row["idle_calendar_coverage_end"] = today
                    row["idle_calendar_complete"] = False
                    row["idle_hold_sessions"] = None
        finally:
            conn.close()
    except Exception as exc:  # noqa: BLE001 - calendar unreadable => abstain in box
        print("HOTRELOAD_IDLE_CALENDAR_MISS %s" % repr(exc)[:80])
        for row in out.values():
            if isinstance(row, dict):
                row["idle_calendar_complete"] = False
                row["idle_hold_sessions"] = None
    try:
        import sqlite3
        conn = sqlite3.connect("file:%s?mode=ro" % LIVE_DB, uri=True, timeout=5)
        try:
            ix_rows = conn.execute(
                "SELECT order_id, ts_code, remark, order_qty, filled_qty, status, order_time "
                "FROM orders WHERE user_id=? AND remark LIKE '%IX%'", (ACCOUNT_UID,)).fetchall()
        finally:
            conn.close()
    except Exception:  # noqa: BLE001 - no orders table => episode unknown
        ix_rows = []
    for code, row in out.items():
        if not isinstance(row, dict):
            continue
        code_ix = [r for r in ix_rows if norm(r[1] or "") == code]
        ep_id = "%s:%s:%s" % (ACCOUNT_UID, code, row.get("open_date") or "-")
        # Terminal vocabulary: live.db stores either the English words or the
        # Chinese counter states; an unknown state must never count as terminal.
        term_words = ("filled", "cancelled", "canceled", "rejected", "done",
                      "已撤", "部撤", "废单", "已废", "已成")
        known = bool(row.get("idle_calendar_complete"))
        ep = {"episode_id": ep_id, "known": known,
              "stage": 0, "target": None, "stage1_target_qty": None,
              "stage1_filled_qty": 0.0, "stage1_inflight_qty": 0.0,
              "stage1_attempt": 0, "stage2_filled_qty": 0.0,
              "stage2_attempt": 0, "last_order_status": "",
              "started_at": None, "asof": today}
        stage1_active = 0.0
        stage2_seen = False
        for _oid, _sym, _remark, _oq, _fq, _st, _at in code_ix:
            m = re.search(r"(IX)(\d)(\d{2})(\d{6})", str(_remark or ""))
            if not m:
                known = False
                continue
            stg, att = int(m.group(2)), int(m.group(3))
            oq = float(_oq or 0.0)
            fq = float(_fq or 0.0)
            status_txt = str(_st or "")
            status_l = status_txt.lower()
            terminal = (fq >= oq and oq > 0.0) or any(w in status_l for w in term_words)
            if stg == 1:
                ep["stage1_attempt"] = max(ep["stage1_attempt"], att)
                if ep["stage1_target_qty"] is None and oq > 0.0:
                    ep["stage1_target_qty"] = oq
                ep["stage1_filled_qty"] = float(ep["stage1_filled_qty"] or 0.0) + fq
                if not terminal:
                    stage1_active += max(0.0, oq - fq)
                    known = False
            elif stg == 2:
                stage2_seen = True
                ep["stage2_attempt"] = max(ep["stage2_attempt"], att)
                ep["stage2_filled_qty"] = float(ep["stage2_filled_qty"] or 0.0) + fq
                if not terminal:
                    known = False
            ep["last_order_status"] = status_txt
            ep["started_at"] = _at
        ep["stage1_inflight_qty"] = stage1_active
        if (stage2_seen
                or (ep["stage1_target_qty"] is not None
                    and ep["stage1_filled_qty"] >= ep["stage1_target_qty"]
                    and stage1_active <= 0.0)):
            ep["stage"] = 2
        elif (ep["stage1_target_qty"] is not None or ep["stage1_attempt"] > 0
              or ep["stage1_filled_qty"] > 0.0):
            ep["stage"] = 1
        ep["known"] = known
        row["idle_exit_episode"] = ep
        row["idle_exit_episode_version"] = hashlib.sha256(
            json.dumps({"id": ep_id, "stage": ep["stage"],
                        "attempt": ep["stage1_attempt"], "known": known,
                        "asof": today}, sort_keys=True).encode()).hexdigest()[:12]

    # W1 持仓体检：个股 20 日涨幅在 precalc 全样本中的百分位（rps20）。
    # 只在持仓票上输出，但分母用全市场样本——否则"持仓内部排名"没有意义。
    _ret20_all = []
    for _code_all, _row_all in precalc_all.items():
        _seq = (_row_all or {}).get("bars_seq") or {}
        _rows = _seq.get("rows") or []
        if len(_rows) < 21:
            continue
        try:
            _scale = float(_seq.get("scale") or 1000.0)
            _c0 = float(_rows[-21][2]) / _scale
            _c1 = float(_rows[-1][2]) / _scale
        except (TypeError, ValueError, IndexError):
            continue
        if _c0 > 0:
            _ret20_all.append(_c1 / _c0 - 1.0)
    _ret20_all.sort()

    # market_state 从上一份烘参的 flow_snapshot 读一次（与 bake_t_macro :1726 同源，
    # 避免逐票调用 bake_t_macro 的开销/副作用）。缺则 None —— 不猜。
    _market_state = None
    try:
        _bp = os.path.join(BUILD_DIR, "qmt_gateway", "local_executor_params.json")
        with open(_bp, "r", encoding="utf-8") as fh:
            _market_state = (((json.load(fh) or {}).get("params") or {}).get(
                "flow_snapshot") or {}).get("market_state")
    except (OSError, ValueError):
        _market_state = None

    def _rps20_of(bars_seq):
        if not _ret20_all:
            return None
        _rows = (bars_seq or {}).get("rows") or []
        if len(_rows) < 21:
            return None
        try:
            _scale = float((bars_seq or {}).get("scale") or 1000.0)
            _c0 = float(_rows[-21][2]) / _scale
            _c1 = float(_rows[-1][2]) / _scale
        except (TypeError, ValueError, IndexError):
            return None
        if _c0 <= 0:
            return None
        import bisect
        _rank = bisect.bisect_left(_ret20_all, _c1 / _c0 - 1.0)
        return round(_rank / float(len(_ret20_all)) * 100.0, 2)

    # 统一后处理：给每只票挂 trend 子块（两条早退分支已经写好的票也覆盖到）。
    for code, row in out.items():
        bars = (precalc_all.get(code) or {}).get("bars_seq")
        trend_stock = _trend_of_bars(bars) or "unknown"
        sector = sector_map.get(code) or ""
        st = sector_trend.get(sector) or {}
        sector_state = st.get("state") or "unknown"
        flags_now = flags.get(code) or {}
        priority = int(flags_now.get("priority") or 0)
        if priority == 1:
            pool = "offensive"
        elif priority == 2:
            pool = "defensive"
        elif bool(flags_now.get("defensive")):
            pool = "defensive"
        elif sector and sector in pool_off:
            pool = "offensive"
        elif sector and sector in pool_def:
            pool = "defensive"
        else:
            pool = "neutral"
        # 二维动作矩阵：人工锁仓优先，其次跷跷板（相对态），最后逐票趋势兜底。
        if row.get("hold_only"):
            action = "hold_only"
        elif seesaw_on and pool in ("offensive", "defensive"):
            _srows = (sector_trend or {}).get(sector) or {}
            _breadth = _srows.get("breadth")
            _sector_asof = _srows.get("asof") or _srows.get("day")
            _sector_ok = (_seesaw_fresh and _sector_asof is not None
                          and str(_sector_asof)[:8].replace("-", "") >= str(_bars_meta["asof_min"]))
            if pool == "defensive":
                # §484 防守事实闸：自动 hold_only 只在有效防守事实时成立，
                # 退潮/宽度不足/旧读数一律降级 reduce_only（仅云端展示标签）。
                if _def_action == "hold_only" and _sector_ok and _defensive_hold_ok(
                        _def5, sector_state, _breadth,
                        tp_params.get("sector_breadth_line"), _min_ret5):
                    action = "hold_only"
                else:
                    action = "reduce_only"
            else:
                action = _off_action
        elif sector_state == "retreat" or trend_stock == "down":
            action = "reduce_only"
        elif pool == "defensive":
            action = "hold_and_t"
        else:
            action = "normal"
        # W1 持仓体检逐字段：ma5/ma10/ma20/ma60/ma20_slope_pct/pos_vs_ma20_pct/
        # rps20/sector_rps20/market_state/baked_at。缺窗口的字段为 None（不画 0）。
        _detail = _trend_fields_of_bars(bars)
        _detail["rps20"] = _rps20_of(bars)
        # sector_rps20 来自板块四象限读数（同一份烘焙计算结果，不是第二套）。
        _detail["sector_rps20"] = st.get("rps20")
        _detail["market_state"] = _market_state
        row["trend"] = {"trend_stock": trend_stock, "sector": sector,
                        "sector_state": sector_state, "pool": pool,
                        "pool_action": action, "seesaw_state": seesaw_state,
                        "ma5": _detail["ma5"], "ma10": _detail["ma10"],
                        "ma20": _detail["ma20"], "ma60": _detail["ma60"],
                        "ma20_slope_pct": _detail["ma20_slope_pct"],
                        "pos_vs_ma20_pct": _detail["pos_vs_ma20_pct"],
                        "rps20": _detail["rps20"],
                        "sector_rps20": _detail["sector_rps20"],
                        "market_state": _detail["market_state"],
                        # W0.1: 归属来源（em/csrc/none），解释"为什么归到这个板块"。
                        "sector_src": sector_src_map.get(code) if sector else "none",
                        "action_quality": hashlib.sha256(json.dumps(
                            {"pool_action": action, "seesaw_state": seesaw_state,
                             "asof": _bars_meta["asof_min"],
                             "quality": _seesaw_quality},
                            ensure_ascii=True, sort_keys=True).encode()).hexdigest()[:12],
                        "baked_at": _bj_now().isoformat()}
        row["idle_action_quality"] = row["trend"]["action_quality"]

    print("HOTRELOAD_TP_PLAN n=%d manual=%d unknown_tp=%d day=%s" % (
        len(out), manual, unknown, today))
    return {today: out} if out else {}


def tp_intraday_snapshot(tp_plan, tp_params):
    """§HUANGTAI P1：持仓票的成本/TP 线/观察窗参数快照（intraday_priority 白名单）。

    `cost` 随 fills 重放变（补录/新成交）；`tp_pct/stage/open_price/manual` 是阶梯静态口径；
    窗口参数来自烘参。`peak`/`prev_close`/`limit_pct` **刻意排除**：它们每天/每轮都变，
    算进 diff 会让每次积分烘焙都成为"盘中优先投递"，而一次投递＝客户端一次有序重启。
    """
    today = _shared_day()
    rows = ((tp_plan or {}).get(today) or {}) if isinstance(tp_plan, dict) else {}
    snap = {}
    for code, row in rows.items():
        if isinstance(row, dict):
            snap[str(code)] = {k: row.get(k) for k in TP_INTRADAY_ROW_KEYS}
    window = {k: (tp_params or {}).get(k) for k in TP_INTRADAY_WINDOW_KEYS}
    action = {str(code): {k: (row.get("trend") or {}).get(k)
                          for k in TP_INTRADAY_ACTION_KEYS}
              for code, row in rows.items() if isinstance(row, dict)}
    return {"rows": snap, "window": window, "action": action}


def tp_intraday_changed(tp_plan, tp_params, prev):
    """上一份发布快照与本次是否不同；没有快照（首次）不据此置 intraday。"""
    cur = tp_intraday_snapshot(tp_plan, tp_params)
    if not isinstance(prev, dict) or not prev:
        return False, cur
    return (prev.get("rows") != cur["rows"]
            or prev.get("window") != cur["window"]
            or prev.get("action") != cur["action"]), cur


def tp_plan_digest(tp_plan):
    """Comparable fingerprint of the baked ladder plan (peak deliberately excluded).

    The static tuple per name goes into the digest: strategy (which picks the
    take-profit point), open_date (which bounds the peak window), stage (half
    already sold) and open_price (D2 2026-11-25: the denominator of the
    take-profit P&L, which only moves when the accumulation segment is
    rebuilt). Peak moves every single day, so folding it in would re-bake and
    therefore **restart the box client** on every timer tick; the peak still
    travels in the payload, it just does not decide "changed".

    Empty/absent plan -> "" so "never baked" and "baked empty" stay
    distinguishable from "baked and unchanged" in the log.
    """
    if not isinstance(tp_plan, dict) or not tp_plan:
        return ""
    body = {}
    for day, per in tp_plan.items():
        if not isinstance(per, dict):
            continue
        body[str(day)] = {
            str(code): {k: (row or {}).get(k)
                        for k in ("strategy", "open_date", "stage", "manual", "tp_pct",
                                  "open_price", "manual_lock_known", "idle_hold_sessions",
                                  "idle_calendar_complete", "idle_exit_episode_version",
                                  "idle_action_quality")}
            for code, row in per.items()
        }
    if not body:
        return ""
    return hashlib.sha256(json.dumps(body, ensure_ascii=True, sort_keys=True)
                          .encode()).hexdigest()[:16]


def _strategy_of_signal(signal_id):
    """`buy:<码>:<战法>:<日>` → 战法名（认不出返回空串，绝不猜）。"""
    text = str(signal_id or "")
    parts = text.split(":")
    if len(parts) >= 3 and parts[0] == "buy":
        return parts[2].strip()
    return ""


def _leg_of_signal(signal_id):
    """`sell:<码>:<tp|tt>:<日>` → tp / tt（其他形态返回空串）。"""
    text = str(signal_id or "")
    parts = text.split(":")
    if len(parts) >= 3 and parts[0] == "sell" and parts[2] in ("tp", "tt"):
        return parts[2]
    return ""


def bake_t_macro():
    """§LIVE-T-20261116：把 T 方向门必需的宏观读数烘进载体参数。

    market_scale 来自引擎 T 账本 funds（每轮刷新，已带 timestamp）；
    market_state/index_change_pct 若账本没有则留空——沙箱 t_gate_open 对
    market_state 缺失是 abstain（放行）、对 market_scale/index 缺失是 fail-closed，
    所以两者都缺时 T 会自己停开，符合「缺证据不瞎做」纪律。

    带 asof 供沙箱判新鲜度（t_regime_stale_sec）；取不到 → {} → 沙箱停开 T。
    """
    out = {}
    try:
        doc = json.load(open(T_ROUNDS_LIVE, encoding="utf-8"))
        funds = doc.get("funds") or {}
        ms = funds.get("market_scale")
        if ms is not None and float(ms) > 0:
            out["market_scale"] = round(float(ms), 6)
        # MARKET-SCALE-ACCOUNT-CAP 2026-12-23: pure market factor + account scale
        # come from THIS account's own funds only. Missing market_factor leaves
        # the key absent (box logs a fallback trace); account_scale is diagnostic.
        mf = funds.get("market_factor")
        if mf is not None and float(mf) > 0:
            out["market_factor"] = round(float(mf), 6)
        else:
            print("HOTRELOAD_T_MACRO_NO_MARKET_FACTOR")
        acc = funds.get("account_scale")
        if acc is not None and float(acc) > 0:
            out["account_scale"] = round(float(acc), 6)
        # T-EQUITY-FALLBACK 2026-11-17: the box counter's ACCOUNT table does not
        # fill m_dBalance on this broker, so _account_total_asset() returns None
        # and t_cap_base has no denominator -> T stays dead all day. Bake the
        # engine's own total_asset (already refreshed every round in funds) as a
        # fallback. The carrier uses it ONLY when the counter gives no reading,
        # and only while this asof is fresh (asof_age_sec below); stale -> no T.
        ta = funds.get("total_asset")
        if ta is not None and float(ta) > 0:
            out["total_asset"] = round(float(ta), 2)
        out["index_source"] = funds.get("index_source") or ""
        out["asof"] = funds.get("t_at") or funds.get("at") or ""
        # 沙箱不能用 datetime.fromisoformat（g2 闸禁），这里在云端算好"读数年龄秒"，
        # 载体只比数字。取不到/格式错 → 不写该键 → 沙箱按新鲜度未知 fail-closed。
        try:
            _asof_dt = datetime.datetime.fromisoformat(str(out["asof"]))
            out["asof_age_sec"] = max(0.0, (datetime.datetime.now(_asof_dt.tzinfo) - _asof_dt).total_seconds())
        except (ValueError, TypeError):
            pass
        # index_change_pct 由 §LIVE-T-20261116 写入 T 账本 funds（Go 外脑同帧烘出）。
        # 0 是合法的平盘读数，不是缺失——缺失用 index_source 空来判断。
        if funds.get("index_change_pct") is not None:
            out["index_change_pct"] = float(funds["index_change_pct"])
        # §A6-11c（2026-12-02）：账户级 T 池读数随本账号产物下发。src=off 时只出数不切口径；
        # 盒侧只有 identity_enabled 为真且 remain 有效才按池限流，缺键即 fail-closed。
        src = funds.get("t_pool_src")
        if src is not None:
            out["t_pool_src"] = str(src)
            out["t_pool_identity_enabled"] = bool(str(src) != "off")
            out["t_pool_formula"] = "total_minus_max_dynamic_strategic"
        for _pk in ("t_pool_room", "t_pool_gold_strategic", "t_pool_remain", "t_pool_quota_scale"):
            if funds.get(_pk) is not None:
                out[_pk] = float(funds[_pk])
        # market_state 账本暂无；缺失时沙箱 market_state gate 走 abstain（放行），
        # 这是设计语义：不把"没读到位"伪装成"读到牛市/熊市"。
        if funds.get("market_state") is not None:
            out["market_state"] = funds["market_state"]
            # 兼容旧键：若上游写的是"年龄秒"直接读；若写 market_state_at，
            # 只在它明显是个小数字（< t_regime_stale_sec）时当年龄用，避免时间戳恒假。
            age = funds.get("market_state_age_sec")
            if age is None:
                age = funds.get("market_state_at")
            try:
                if age is not None and 0.0 <= float(age) <= 3600.0:
                    out["market_state_age_sec"] = float(age)
            except (TypeError, ValueError):
                pass
        if not out.get("market_state"):
            # 回落：共享层上一份 flow_snapshot（carrier_shared.json，不读账号 staging 运行态）。
            # 回落值必须带 3600s 上限：超限不写 age 并留痕（避免把过期状态读成新鲜）。
            try:
                shared_doc = _read_json(SHARED_DOC_PATH, {}) or {}
                snap = {}
                if str(shared_doc.get("shared_day") or "") == _shared_day():
                    snap = ((shared_doc.get("params") or {}).get("flow_snapshot") or {})
                if isinstance(snap, dict) and str(snap.get("day") or _shared_day()) == _shared_day():
                    state = snap.get("market_state")
                    if state:
                        out["market_state"] = state
                        baked_at = float(snap.get("baked_at") or 0.0)
                        if baked_at > 0:
                            age = max(0.0, time.time() - baked_at)
                            if age <= 3600.0:
                                out["market_state_age_sec"] = age
                            else:
                                print("HOTRELOAD_T_MACRO_FALLBACK_STALE age=%.0f>3600" % age)
            except (OSError, ValueError, TypeError):
                pass
    except Exception as exc:  # noqa: BLE001 — 账本缺失 → 空表，沙箱停开 T
        print("HOTRELOAD_T_MACRO_FALLBACK %s" % repr(exc)[:80])
        return {}
    print("HOTRELOAD_T_MACRO keys=%s asof=%s" % (sorted(out.keys()), out.get("asof")))
    return out


ACCOUNT_RISK_FIELDS = frozenset((
    "schema_version", "user_id", "day", "generated_at", "asof",
    "asof_age_sec", "equity", "equity_drawdown", "window_stop_losses",
    "stop_loss_offset_pct", "base_stop_loss_pct", "ok", "reason",
))
ACCOUNT_RISK_NUMERIC_FIELDS = (
    "schema_version", "asof_age_sec", "equity", "equity_drawdown",
    "window_stop_losses", "stop_loss_offset_pct", "base_stop_loss_pct",
)
ACCOUNT_RISK_MAX_BYTES = 4096
ACCOUNT_RISK_STALE_DEFAULT_SEC = 900.0


def _account_risk_stale_sec():
    """Reuse the existing t_regime_stale_sec knob (never invent a second window)."""
    for rel in ("qmt_gateway/local_executor_params.json",
                "qmt_gateway/local_executor_params.base.json"):
        doc = _read_json(os.path.join(BUILD_DIR, rel), {}) or {}
        params = doc.get("params") if isinstance(doc.get("params"), dict) else doc
        if isinstance(params, dict) and params.get("t_regime_stale_sec") is not None:
            try:
                return float(params.get("t_regime_stale_sec"))
            except (TypeError, ValueError):
                break
    return ACCOUNT_RISK_STALE_DEFAULT_SEC


def bake_account_risk(day=None):
    """Export + validate one account's small whitelisted account_risk document.

    Runs the Go exporter for ACCOUNT_UID only, into a private temp file; any
    failure or stale/cross-day/malformed output logs HOTRELOAD_ACCOUNT_RISK_* and
    returns {} (the caller then omits/clears the key, so the box abstains while
    keeping market_scale_ceiling). Never reads another account or yesterday.
    """
    day_compact = str(day or "").replace("-", "") or _shared_day()
    today = _shared_day()
    if day_compact != today:
        print("HOTRELOAD_ACCOUNT_RISK_STALE reason=day_not_today day=%s want=%s"
              % (day_compact, today))
        return {}
    day_iso = "%s-%s-%s" % (day_compact[:4], day_compact[4:6], day_compact[6:8])
    bin_path = os.environ.get("EXPORT_ACCOUNT_RISK_BIN", "/opt/quant/export_account_risk")
    if not os.path.exists(bin_path):
        print("HOTRELOAD_ACCOUNT_RISK_STALE reason=binary_absent path=%s" % bin_path)
        return {}
    out_dir = os.path.join(BUILD_DIR, "qmt_gateway")
    try:
        os.makedirs(out_dir, exist_ok=True)
    except OSError:
        pass
    tmp_path = os.path.join(out_dir, "account_risk_%s.tmp.json" % ACCOUNT_UID)
    timeout = float(os.environ.get("ACCOUNT_RISK_EXPORT_TIMEOUT_SEC", "30"))
    try:
        try:
            proc = subprocess.run(
                [bin_path, "--db", LIVE_DB, "--uid", ACCOUNT_UID,
                 "--day", day_iso, "--out", tmp_path],
                cwd=BUILD_DIR, capture_output=True, text=True, timeout=timeout)
        except Exception as exc:  # noqa: BLE001
            print("HOTRELOAD_ACCOUNT_RISK_REJECT reason=exec_%s" % type(exc).__name__)
            return {}
        if proc.returncode != 0:
            print("HOTRELOAD_ACCOUNT_RISK_REJECT reason=rc_%s" % proc.returncode)
            return {}
        try:
            with open(tmp_path, "rb") as fh:
                raw = fh.read()
        except OSError:
            print("HOTRELOAD_ACCOUNT_RISK_REJECT reason=out_missing")
            return {}
        if len(raw) > ACCOUNT_RISK_MAX_BYTES:
            print("HOTRELOAD_ACCOUNT_RISK_REJECT reason=too_large bytes=%d" % len(raw))
            return {}
        try:
            doc = json.loads(raw.decode("utf-8"))
        except (ValueError, UnicodeDecodeError):
            print("HOTRELOAD_ACCOUNT_RISK_REJECT reason=bad_json")
            return {}
        if not isinstance(doc, dict):
            print("HOTRELOAD_ACCOUNT_RISK_REJECT reason=not_object")
            return {}
        unknown = sorted(k for k in doc if k not in ACCOUNT_RISK_FIELDS)
        if unknown:
            print("HOTRELOAD_ACCOUNT_RISK_REJECT reason=bad_fields")
            return {}
        for req in ("user_id", "day", "ok", "asof_age_sec"):
            if req not in doc:
                print("HOTRELOAD_ACCOUNT_RISK_REJECT reason=missing_%s" % req)
                return {}
        if str(doc.get("user_id") or "") != ACCOUNT_UID:
            print("HOTRELOAD_ACCOUNT_RISK_REJECT reason=uid_mismatch")
            return {}
        doc_day = str(doc.get("day") or "")
        if doc_day.replace("-", "") != today or doc_day != day_iso:
            print("HOTRELOAD_ACCOUNT_RISK_STALE reason=day_mismatch got=%s want=%s"
                  % (doc_day or "-", day_iso))
            return {}
        if doc.get("ok") is not True:
            print("HOTRELOAD_ACCOUNT_RISK_REJECT reason=ok_false")
            return {}
        for field in ACCOUNT_RISK_NUMERIC_FIELDS:
            if field not in doc:
                continue
            val = doc.get(field)
            if isinstance(val, bool):
                print("HOTRELOAD_ACCOUNT_RISK_REJECT reason=bad_numeric")
                return {}
            try:
                num = float(val)
            except (TypeError, ValueError):
                print("HOTRELOAD_ACCOUNT_RISK_REJECT reason=bad_numeric")
                return {}
            if not math.isfinite(num):
                print("HOTRELOAD_ACCOUNT_RISK_REJECT reason=non_finite")
                return {}
        try:
            age = float(doc.get("asof_age_sec"))
        except (TypeError, ValueError):
            print("HOTRELOAD_ACCOUNT_RISK_REJECT reason=bad_age")
            return {}
        if age < 0.0 or not math.isfinite(age):
            print("HOTRELOAD_ACCOUNT_RISK_REJECT reason=bad_age")
            return {}
        stale = _account_risk_stale_sec()
        if stale > 0 and age > stale:
            print("HOTRELOAD_ACCOUNT_RISK_STALE reason=age_sec age=%.1f limit=%.1f"
                  % (age, stale))
            return {}
        print("HOTRELOAD_ACCOUNT_RISK_BAKED uid=%s day=%s age=%.1f"
              % (ACCOUNT_UID, day_iso, age))
        return doc
    finally:
        try:
            os.remove(tmp_path)
        except OSError:
            pass


def _flow_snap_read_json(path, default):
    """Read one small JSON state file; a missing/corrupt file yields the default."""
    try:
        with open(path, "r", encoding="utf-8") as fh:
            return json.load(fh)
    except (OSError, ValueError):
        return default


def _flow_snap_quantize(value, step):
    """Round a delta to a comparison grid so sub-threshold noise cannot churn.

    Two jobs: (a) `changed` must mean "materially different", otherwise a sector
    delta wobbling by 0.001 every 30 minutes would republish and restart the
    box's QMT client for nothing; (b) the sha payload digest uses the SAME grid,
    so "changed" and "sha changed" can never disagree (a digest that disagrees
    with the change test is how a real update gets filed as NOTHING_TO_DO).
    """
    try:
        number = float(value)
    except (TypeError, ValueError):
        return None
    if number != number:  # NaN
        return None
    return round(number / step) * step if step > 0 else number


def flow_snapshot_digest(snapshot):
    """Comparable fingerprint of a flow snapshot (baked_at deliberately excluded).

    Returns "" when there is no usable snapshot, so "never baked" and "baked
    empty" stay distinguishable from "baked and unchanged" in the log.
    """
    if not isinstance(snapshot, dict) or not snapshot.get("day"):
        return ""
    step = FLOW_SNAP_TOL
    market = _flow_snap_quantize(snapshot.get("market_delta"), step)
    sectors = snapshot.get("sector_delta") or {}
    quantized = {}
    if isinstance(sectors, dict):
        for name, value in sectors.items():
            q = _flow_snap_quantize(value, step)
            if q is not None:
                quantized[str(name)] = q
    body = {
        "day": str(snapshot.get("day") or ""),
        "market": market,
        "sector": quantized,
        "state": snapshot.get("market_state"),
        "max_pos_pct": _flow_snap_quantize(snapshot.get("max_pos_pct"), 0.01),
    }
    return hashlib.sha256(json.dumps(body, ensure_ascii=True, sort_keys=True)
                          .encode()).hexdigest()[:16]


def shared_runtime_digest(name, doc):
    """Stable digest of a shared runtime artifact for the account sha payload.

    Excludes volatile timestamps (built_at / generated_at) so cache refreshes
    with identical content do not churn a new carrier version every cycle.
    """
    doc = doc if isinstance(doc, dict) else {}
    if name == "vwap_pullback_curves":
        curves = doc.get("curves") if isinstance(doc.get("curves"), dict) else {}
        missing = doc.get("missing") if isinstance(doc.get("missing"), list) else []
        stable = {
            "day": str(doc.get("day") or ""),
            "max_bar_day": str(doc.get("max_bar_day") or ""),
            "stale": bool(doc.get("stale")),
            "curve_config_fp": str(doc.get("curve_config_fp") or ""),
            "curves": curves,
            "missing": missing,
        }
    elif name == "minute_bars_need":
        items = doc.get("items") if isinstance(doc.get("items"), list) else []
        stable = {
            "day": str(doc.get("day") or ""),
            "max_codes": int(doc.get("max_codes") or 0),
            "items": items,
        }
    elif name == "daily_bars_need":
        items = doc.get("items") if isinstance(doc.get("items"), list) else []
        stable = {
            "day": str(doc.get("day") or ""),
            "basis": str(doc.get("basis") or ""),
            "volume_unit": str(doc.get("volume_unit") or ""),
            "days": int(doc.get("days") or 0),
            "max_codes": int(doc.get("max_codes") or 0),
            "items": items,
        }
    else:
        stable = doc
    return hashlib.sha256(json.dumps(stable, ensure_ascii=True, sort_keys=True)
                          .encode()).hexdigest()[:16]


def _read_flow_inputs(day_compact):
    """Read today's money-flow readings from the research DB (read-only).

    Deliberately re-uses what the Go engine already normalised rather than
    re-implementing the EastMoney parse here:

      * flow_factor_daily.market_flow_pct / flow_market_delta -- the engine's
        60s market leg (index fflow through the box relay, FlowPctToDelta).
      * sector_flow_daily.sector / delta -- the engine's per-board leg.
      * market_risk_daily.market_state / max_pos_pct -- the state machine's
        regime and its recommended max-position tier (the posRel denominator).

    Two date spellings, on purpose: the flow tables are written with a dashed
    `2006-01-02` key (cntime.DayOf) while market_risk_daily uses the compact
    `20060102` one (data.TradingDayDate). Querying with the wrong shape returns
    zero rows and would look exactly like "no flow today".
    """
    dashed = "%s-%s-%s" % (day_compact[0:4], day_compact[4:6], day_compact[6:8])
    out = {"market_pct": None, "market_delta": None, "sectors": {},
           "market_state": None, "max_pos_pct": None}
    import sqlite3
    conn = sqlite3.connect("file:%s?mode=ro" % HOTRELOAD_DB, uri=True, timeout=5)
    try:
        row = conn.execute(
            "SELECT market_flow_pct, flow_market_delta FROM flow_factor_daily "
            "WHERE trade_date=?", (dashed,)).fetchone()
        if row:
            if row[0] is not None:
                out["market_pct"] = float(row[0])
            if row[1] is not None:
                out["market_delta"] = float(row[1])
        for sector, delta in conn.execute(
                "SELECT sector, delta FROM sector_flow_daily "
                "WHERE trade_date=? AND delta IS NOT NULL", (dashed,)):
            if sector:
                out["sectors"][str(sector)] = float(delta)
        row = conn.execute(
            "SELECT market_state, max_pos_pct FROM market_risk_daily WHERE trade_date=?",
            (day_compact,)).fetchone()
        if row:
            out["market_state"] = str(row[0]) if row[0] else None
            if row[1] is not None and float(row[1]) > 0:
                out["max_pos_pct"] = float(row[1])
    finally:
        conn.close()
    return out


def bake_flow_snapshot(current=None):
    """§FLOW-SNAPSHOT: bake the 30-minute money-flow snapshot into the carrier.

    Owner ruling 2026-11-19/20 (option A): the decision host recomputes the
    market + per-sector flow readings every 30 minutes and publishes a carrier
    ONLY when the deltas materially changed (a publish means an ordered restart
    of the box's QMT client, so churn is the cost we are avoiding). Between
    publishes the box keeps the previous snapshot, and the carrier abstains once
    that snapshot is older than its TTL (45 min) or belongs to another day --
    abstaining is the honest answer to "the flow reading is two hours old".

    Returns (snapshot, changed). `snapshot` is what should be written into
    params.flow_snapshot (the previous one is returned untouched when nothing
    moved). `changed` drives manifest.intraday_priority.
    """
    now = time.time()
    day_compact = datetime.datetime.now(datetime.timezone(datetime.timedelta(hours=8))).strftime("%Y%m%d")
    if current is None:
        # §FACAI-BOX-SIGNALS：共享层「上一份」一律读 carrier_shared.json；
        # 绝不读账号 staging params，也不读主仓冻结 runtime。
        shared_doc = _read_json(SHARED_DOC_PATH, {}) or {}
        if isinstance(shared_doc, dict) and \
                str(shared_doc.get("shared_day") or "") == day_compact:
            shared_flow = ((shared_doc.get("params") or {}).get("flow_snapshot"))
            if isinstance(shared_flow, dict):
                current = shared_flow
    state = _flow_snap_read_json(FLOW_SNAP_ATTEMPT, {})
    last_attempt = float(state.get("at") or 0.0)
    due = (not isinstance(current, dict)
           or str(current.get("day") or "") != day_compact
           or now - last_attempt >= FLOW_SNAP_MIN_INTERVAL_SEC)
    if not due:
        # Throttle: one recompute per half hour. The sha payload carries the
        # digest, so an unchanged snapshot naturally yields NOTHING_TO_DO.
        return current, False
    try:
        readings = _read_flow_inputs(day_compact)
    except Exception as exc:  # noqa: BLE001 -- an unreadable DB must not kill the bake
        print("HOTRELOAD_FLOW_SNAPSHOT abstain reason=db_unreadable detail=%s"
              % repr(exc)[:80])
        readings = None
    try:
        with open(FLOW_SNAP_ATTEMPT, "w", encoding="utf-8") as fh:
            json.dump({"at": now, "day": day_compact}, fh)
    except OSError as exc:
        print("HOTRELOAD_FLOW_SNAPSHOT_STATE_FAIL %s" % type(exc).__name__)
    if not readings or (readings["market_delta"] is None and not readings["sectors"]):
        # Nothing readable yet (pre-open, engine not running, relay down). Keep
        # whatever is baked: a cross-day snapshot is already inert because the
        # carrier checks the day, and a same-day one still has its own TTL.
        print("HOTRELOAD_FLOW_SNAPSHOT abstain reason=no_readings day=%s" % day_compact)
        return current, False
    snapshot = {
        "day": day_compact,
        "baked_at": round(now, 3),
        "market_delta": readings["market_delta"],
        "market_flow_pct": readings["market_pct"],
        "sector_delta": readings["sectors"],
        "market_state": readings["market_state"],
        "max_pos_pct": readings["max_pos_pct"],
        "source": "cloud_flow_bake",
    }
    changed = flow_snapshot_digest(snapshot) != flow_snapshot_digest(current)
    print("HOTRELOAD_FLOW_SNAPSHOT day=%s market_delta=%s sectors=%d state=%s max_pos=%s "
          "changed=%d refresh=1 digest=%s" % (
              day_compact,
              "na" if snapshot["market_delta"] is None else "%.4f" % snapshot["market_delta"],
              len(snapshot["sector_delta"]), snapshot["market_state"] or "-",
              "na" if snapshot["max_pos_pct"] is None else "%.3f" % snapshot["max_pos_pct"],
              1 if changed else 0, flow_snapshot_digest(snapshot)))
    # §FACAI-BOX-SIGNALS B（2026-12-18，owner 16:55 定）：读数未变也每 30 分钟刷新
    # baked_at 并发布一次（盒内 TTL 2700s 不变）；payload 轮转字段保证 sha 必变。
    return snapshot, True


def load_shared_doc():
    """§FACAI-BOX-SIGNALS S3：账号消费侧只读当日共享产物；缺失/跨日/畸形直接 die。"""
    day = _shared_day()
    path = os.path.join(BUILD_DIR, "qmt_gateway", SHARED_DOC_NAME)
    doc = _read_json(path, None)
    if not isinstance(doc, dict):
        die("shared_doc_missing:path=%s" % path)
    if str(doc.get("shared_day") or "") != day:
        print("HOTRELOAD_SHARED_STALE day=%s want=%s" % (
            doc.get("shared_day") or "-", day))
        die("shared_doc_stale:day=%s" % (doc.get("shared_day") or "-"))
    params = doc.get("params")
    if not isinstance(params, dict):
        die("shared_doc_malformed")
    for key in ("precalc", "sector_map", "sector_state", "sector_state_map",
                "flow_snapshot", "side_policy", "risk_list_dynamic",
                "risk_list_dynamic_day", "t_macro_market"):
        if key not in params:
            die("shared_doc_field_missing:%s" % key)
    return doc


def _fuyao_risk_codes(day, params):
    """FUYAO-SANDBOX 2026-12-25: codes whose ths_stock_news_risk.abs_score reaches
    the configured threshold for `day`; empty when switch/table/threshold absent."""
    params = params if isinstance(params, dict) else {}
    if not params.get("fuyao_news_risk_enabled"):
        return []
    try:
        threshold = float(params.get("fuyao_news_risk_min_abs_score") or 0.0)
    except (TypeError, ValueError):
        threshold = 0.0
    if threshold <= 0.0:
        return []
    src = "llm"  # FUYAO-LLM-WIRING: only high-confidence LLM rows join the risk list (no new static key)
    import sqlite3
    try:
        conn = sqlite3.connect("file:%s?mode=ro" % HOTRELOAD_DB, uri=True, timeout=5)
        try:
            rows = conn.execute(
                "SELECT ts_code, abs_score, src FROM ths_stock_news_risk WHERE day=? AND src=?",
                (day, src)).fetchall()
        finally:
            conn.close()
    except Exception as exc:  # noqa: BLE001 - missing table must not abort the bake
        print("FUYAO_RISK_SKIP reason=%s" % type(exc).__name__)
        return []
    print("FUYAO_RISK_SRC_FILTER day=%s src=%s threshold=%.2f rows=%d" % (
        day, src, threshold, len(rows)))
    codes = set()
    for ts_code, score, _row_src in rows:
        cc = norm(ts_code)
        if len(cc) != 6 or not cc.isdigit():
            continue
        try:
            val = float(score)
        except (TypeError, ValueError):
            continue
        if val >= threshold:
            codes.add(cc)
    return sorted(codes)


def _shared_risk_list(day, prev_doc, static_params=None):
    """All qualified accounts' news_gate negative union -> daily risk list."""
    import carrier_box_key
    prev_params = (prev_doc or {}).get("params") or {}
    prev_list = prev_params.get("risk_list_dynamic") or []
    prev_day = prev_params.get("risk_list_dynamic_day") or (prev_doc or {}).get("shared_day") or ""
    incoming = None
    n = 0
    try:
        with open(os.path.join(DATA_DIR, "auth.json"), encoding="utf-8") as fh:
            auth = json.load(fh)
        for entry in (auth.get("configs") or []):
            if not isinstance(entry, dict) or entry.get("key") != "quant_config_json_v1":
                continue
            uid = str(entry.get("user_id") or "").strip()
            if not uid or not carrier_box_key.box_allocated(uid, DATA_DIR):
                continue
            try:
                v = entry.get("value")
                cfg = json.loads(v) if isinstance(v, str) else (v or {})
                if not ((cfg.get("qmt") or {}).get("enabled")):
                    continue
            except ValueError:
                continue
            ng_path = os.path.join(DATA_DIR, "accounts", uid, "news_gate_today.json")
            try:
                with open(ng_path, encoding="utf-8") as fh:
                    snap = json.load(fh)
            except (OSError, ValueError):
                continue
            gday = str(snap.get("day") or "").replace("-", "")
            if gday != day:
                continue
            codes = set()
            for field in ("negative_codes", "sector_negative_codes"):
                raw = snap.get(field) or {}
                keys = raw.keys() if isinstance(raw, dict) else raw
                for c in keys:
                    cc = norm(str(c))
                    if len(cc) == 6 and cc.isdigit():
                        codes.add(cc)
            incoming = (incoming or set()) | codes
            n += 1
    except (OSError, ValueError):
        incoming = None
    day_iso = "%s-%s-%s" % (day[:4], day[4:6], day[6:8])
    same_day = str(prev_day) == day_iso or str(prev_day) == day
    base = list(prev_list) if same_day else []
    if incoming is None:
        merged = sorted(set(base)) if same_day else []
    else:
        merged = sorted(set(base) | incoming)
    # FUYAO-SANDBOX 2026-12-25 (batch B): optional daily risk codes from the
    # cloud-written ths_stock_news_risk table. Off / zero threshold / missing
    # table leaves the list byte-for-byte identical to the old D1 union.
    if static_params is None:
        static_params = {}
        try:
            with open(os.path.join(BUILD_DIR, "qmt_gateway",
                                   "local_executor_params.json"), encoding="utf-8") as fh:
                static_params = json.load(fh).get("params") or {}
        except (OSError, ValueError):
            static_params = {}
    risk_cfg = {}
    if isinstance(static_params, dict):
        risk_cfg.update({k: v for k, v in static_params.items() if v is not None})
    if isinstance(prev_params, dict):
        risk_cfg.update({k: v for k, v in prev_params.items() if v is not None})
    fuyao_codes = _fuyao_risk_codes(day, risk_cfg)
    if fuyao_codes:
        merged = sorted(set(merged) | set(fuyao_codes))
        print("FUYAO_RISK_ADDED n=%d day=%s" % (len(fuyao_codes), day_iso))
    print("HOTRELOAD_SHARED_RISKLIST accounts=%d incoming=%s total=%d day=%s" % (
        n, "none" if incoming is None else len(incoming), len(merged), day_iso))
    return merged, day_iso, True


def _shared_t_macro_market(day, flow_snapshot=None):
    """Six market-only fields from DEFAULT account's funds snapshot.

    MARKET-SCALE-ACCOUNT-CAP 2026-12-23: shared layer carries only pure market
    facts (T_MACRO_MARKET_FIELDS); it never emits market_scale / market_factor /
    account_scale or any account risk reading. asof comes from funds.t_at or
    funds.at; when market_state is missing, fall back to the shared flow_snapshot
    but only carry an age <= 3600s (stale -> omit age and trace; never fabricate
    freshness).
    """
    default_uid = DEFAULT_ACCOUNT_UID
    path = os.path.join(DATA_DIR, "accounts", default_uid, "t_rounds_live.json")
    out = {}
    try:
        with open(path, encoding="utf-8") as fh:
            doc = json.load(fh)
    except (OSError, ValueError):
        doc = None
    funds = (doc or {}).get("funds") or {}
    if isinstance(doc, dict) and isinstance(funds, dict) and funds:
        dkey = str(doc.get("day") or funds.get("day") or "").replace("-", "")
        if not dkey or dkey == day:
            for k in ("index_change_pct", "index_source",
                      "market_state", "market_state_age_sec"):
                v = funds.get(k)
                if v is not None and not (isinstance(v, str) and not v):
                    out[k] = v
            asof_raw = funds.get("t_at") or funds.get("at") or ""
            if asof_raw:
                out["asof"] = str(asof_raw)
                try:
                    asof = datetime.datetime.fromisoformat(str(asof_raw))
                    if asof.tzinfo is None:
                        asof = asof.replace(tzinfo=datetime.timezone.utc)
                    now = datetime.datetime.now(datetime.timezone.utc)
                    out["asof_age_sec"] = max(0.0, (now - asof).total_seconds())
                except (TypeError, ValueError):
                    pass
    if not out.get("market_state") and isinstance(flow_snapshot, dict):
        state = flow_snapshot.get("market_state")
        if state and str(flow_snapshot.get("day") or day) == day:
            out["market_state"] = state
            try:
                baked_at = float(flow_snapshot.get("baked_at") or 0.0)
            except (TypeError, ValueError):
                baked_at = 0.0
            if baked_at > 0:
                age = max(0.0, time.time() - baked_at)
                if age <= 3600.0:
                    out["market_state_age_sec"] = age
                else:
                    print("HOTRELOAD_SHARED_TMACRO_FALLBACK_STALE age=%.0f>3600" % age)
    return out


def bake_vwap_pullback_curves(day):
    """§VWAP-PULLBACK-SHARED：调用 Go 导出命令生成共享 VWAP 曲线，失败/过期返回 {}。

    返回契约：day 与 _shared_day() 相同且 curves 非空时返回完整导出文档；否则打
    HOTRELOAD_SHARED_VWAP_CURVES_STALE 并返回 {}（不 die 整轮 fanout，盒子 fail-open 到基础值）。
    """
    bin_path = os.environ.get("EXPORT_VWAP_CURVES_BIN", "/opt/quant/export_vwap_curves")
    if not os.path.exists(bin_path):
        print("HOTRELOAD_SHARED_VWAP_CURVES_STALE reason=binary_absent path=%s" % bin_path)
        return {}
    out_path = os.path.join(BUILD_DIR, "qmt_gateway", "vwap_pullback_curves.json")
    tmp_path = out_path + ".tmp"
    timeout = float(os.environ.get("VWAP_CURVE_EXPORT_TIMEOUT_SEC", "60"))
    try:
        # minute_klines/index_daily 在研究库 HOTRELOAD_DB（trading.db）；
        # real_positions 在生产已隔离到 LIVE_DB（live.db），分别传，不能只读 live.db。
        proc = subprocess.run(
            [bin_path, "--db", HOTRELOAD_DB, "--holdings-db", LIVE_DB,
             "--day", day, "--pool", "shared",
             "--shared", SHARED_DOC_PATH, "--out", tmp_path],
            cwd=BUILD_DIR, capture_output=True, text=True, timeout=timeout)
    except Exception as exc:  # noqa: BLE001
        print("HOTRELOAD_SHARED_VWAP_CURVES_STALE reason=exec_error detail=%s"
              % type(exc).__name__)
        return {}
    if proc.returncode != 0:
        print("HOTRELOAD_SHARED_VWAP_CURVES_STALE reason=rc_%s" % proc.returncode)
        return {}
    doc = _read_json(tmp_path, None)
    try:
        os.remove(tmp_path)
    except OSError:
        pass
    if not isinstance(doc, dict):
        print("HOTRELOAD_SHARED_VWAP_CURVES_STALE reason=invalid_json")
        return {}
    if str(doc.get("day") or "") != str(day):
        print("HOTRELOAD_SHARED_VWAP_CURVES_STALE reason=day_mismatch got=%s want=%s"
              % (doc.get("day") or "-", day))
        return {}
    curves = doc.get("curves")
    if not isinstance(curves, dict) or not curves:
        print("HOTRELOAD_SHARED_VWAP_CURVES_STALE reason=%s max_bar_day=%s stale=%s"
              % (doc.get("reason") or "no_curves", doc.get("max_bar_day") or "-",
                 int(bool(doc.get("stale")))))
        return {}
    return doc


MINUTE_BARS_NEED_CACHE_SEC = 600.0


def bake_minute_bars_need(day, codes=None, now=None):
    """§MINUTE-K-BOX：生成共享 minute_bars_need 回填清单，失败返回 {} 不阻断 fanout。

    缓存 `BUILD_DIR/minute_bars_need.json` 最多复用 10 分钟（同一 day 且 generated_at
    新鲜）；过期/缺失时调用 Go 命令导出（--db HOTRELOAD_DB 的 minute_klines 与
    --holdings-db LIVE_DB 的 real_positions union）。启用账号仍由科段开关
    minute_bars_upload_enabled 决定（仅 admin true）。
    """
    cache_path = os.path.join(BUILD_DIR, "minute_bars_need.json")
    now = now or datetime.datetime.now(datetime.timezone.utc)
    if now.tzinfo is None:
        now = now.replace(tzinfo=datetime.timezone.utc)
    cached = _read_json(cache_path, None)
    if isinstance(cached, dict) and str(cached.get("day") or "") == str(day) \
            and isinstance(cached.get("items"), list):
        try:
            gen = datetime.datetime.fromisoformat(
                str(cached.get("generated_at") or ""))
            if gen.tzinfo is None:
                gen = gen.replace(tzinfo=datetime.timezone.utc)
            age = (now - gen).total_seconds()
            if 0.0 <= age <= MINUTE_BARS_NEED_CACHE_SEC:
                return cached
        except (TypeError, ValueError):
            pass
    bin_path = os.environ.get(
        "EXPORT_MINUTE_BARS_NEED_BIN", "/opt/quant/export_minute_bars_need")
    if not os.path.exists(bin_path):
        print("HOTRELOAD_SHARED_MINUTE_BARS_NEED_STALE reason=binary_absent path=%s"
              % bin_path)
        return {}
    out_path = cache_path + ".tmp"
    timeout = float(os.environ.get("MINUTE_BARS_NEED_EXPORT_TIMEOUT_SEC", "60"))
    argv = [bin_path, "--db", HOTRELOAD_DB, "--holdings-db", LIVE_DB,
            "--day", day, "--pool", "shared",
            "--shared", SHARED_DOC_PATH, "--out", out_path]
    if codes:
        joined = ",".join(str(c) for c in codes if str(c).strip())
        if joined:
            argv += ["--codes", joined]
    try:
        proc = subprocess.run(argv, cwd=BUILD_DIR, capture_output=True,
                              text=True, timeout=timeout)
    except Exception as exc:  # noqa: BLE001
        print("HOTRELOAD_SHARED_MINUTE_BARS_NEED_STALE reason=exec_error detail=%s"
              % type(exc).__name__)
        return {}
    if proc.returncode != 0:
        print("HOTRELOAD_SHARED_MINUTE_BARS_NEED_STALE reason=rc_%s"
              % proc.returncode)
        return {}
    doc = _read_json(out_path, None)
    try:
        os.remove(out_path)
    except OSError:
        pass
    if not isinstance(doc, dict):
        print("HOTRELOAD_SHARED_MINUTE_BARS_NEED_STALE reason=invalid_json")
        return {}
    if str(doc.get("day") or "") != str(day):
        print("HOTRELOAD_SHARED_MINUTE_BARS_NEED_STALE reason=day_mismatch got=%s want=%s"
              % (doc.get("day") or "-", day))
        return {}
    if not isinstance(doc.get("items"), list):
        print("HOTRELOAD_SHARED_MINUTE_BARS_NEED_STALE reason=items_missing")
        return {}
    try:
        os.makedirs(os.path.dirname(cache_path), exist_ok=True)
        _atomic_json(cache_path, doc)
    except OSError:
        pass
    return doc


DAILY_BARS_NEED_CACHE_SEC = 600.0
PREGEN_SHARED_MIN_COVERAGE = int(
    os.environ.get("PREGEN_SHARED_MIN_COVERAGE", "50"))


def bake_daily_bars_need(day, codes=None, now=None):
    """§DAILY-K-BOX：生成共享 daily_bars_need 回填清单（QMT 主源缺日），失败返回 {} 不阻断 fanout。

    缓存 `BUILD_DIR/daily_bars_need.json` 最多复用 10 分钟；过期/缺失时调用 Go 命令导出。
    need 头必须 basis=front/volume_unit=share；admin+facai 双盒上传（按 slot 分片消费）。
    """
    cache_path = os.path.join(BUILD_DIR, "daily_bars_need.json")
    now = now or datetime.datetime.now(datetime.timezone.utc)
    if now.tzinfo is None:
        now = now.replace(tzinfo=datetime.timezone.utc)
    cached = _read_json(cache_path, None)
    if isinstance(cached, dict) and str(cached.get("day") or "") == str(day) \
            and isinstance(cached.get("items"), list) \
            and cached.get("basis") == "front" \
            and cached.get("volume_unit") == "share":
        try:
            gen = datetime.datetime.fromisoformat(
                str(cached.get("generated_at") or ""))
            if gen.tzinfo is None:
                gen = gen.replace(tzinfo=datetime.timezone.utc)
            age = (now - gen).total_seconds()
            if 0.0 <= age <= DAILY_BARS_NEED_CACHE_SEC:
                return cached
        except (TypeError, ValueError):
            pass
    bin_path = os.environ.get(
        "EXPORT_DAILY_BARS_NEED_BIN", "/opt/quant/export_daily_bars_need")
    if not os.path.exists(bin_path):
        print("HOTRELOAD_SHARED_DAILY_BARS_NEED_STALE reason=binary_absent path=%s"
              % bin_path)
        return {}
    out_path = cache_path + ".tmp"
    timeout = float(os.environ.get("DAILY_BARS_NEED_EXPORT_TIMEOUT_SEC", "60"))
    argv = [bin_path, "--db", HOTRELOAD_DB, "--holdings-db", LIVE_DB,
            "--day", day, "--pool", "shared",
            "--shared", SHARED_DOC_PATH, "--out", out_path]
    if codes:
        joined = ",".join(str(c) for c in codes if str(c).strip())
        if joined:
            argv += ["--codes", joined]
    try:
        proc = subprocess.run(argv, cwd=BUILD_DIR, capture_output=True,
                              text=True, timeout=timeout)
    except Exception as exc:  # noqa: BLE001
        print("HOTRELOAD_SHARED_DAILY_BARS_NEED_STALE reason=exec_error detail=%s"
              % type(exc).__name__)
        return {}
    if proc.returncode != 0:
        print("HOTRELOAD_SHARED_DAILY_BARS_NEED_STALE reason=rc_%s"
              % proc.returncode)
        return {}
    doc = _read_json(out_path, None)
    try:
        os.remove(out_path)
    except OSError:
        pass
    if not isinstance(doc, dict):
        print("HOTRELOAD_SHARED_DAILY_BARS_NEED_STALE reason=invalid_json")
        return {}
    if str(doc.get("day") or "") != str(day):
        print("HOTRELOAD_SHARED_DAILY_BARS_NEED_STALE reason=day_mismatch got=%s want=%s"
              % (doc.get("day") or "-", day))
        return {}
    if not isinstance(doc.get("items"), list):
        print("HOTRELOAD_SHARED_DAILY_BARS_NEED_STALE reason=items_missing")
        return {}
    if doc.get("basis") != "front" or doc.get("volume_unit") != "share":
        print("HOTRELOAD_SHARED_DAILY_BARS_NEED_STALE reason=basis_mismatch")
        return {}
    try:
        os.makedirs(os.path.dirname(cache_path), exist_ok=True)
        _atomic_json(cache_path, doc)
    except OSError:
        pass
    return doc


def _precalc_status_path():
    for base in (MAIN_BUILD_DIR, BUILD_DIR):
        path = os.path.join(base, "qmt_gateway", "precalc_status.json")
        if os.path.exists(path):
            return path
    return os.path.join(BUILD_DIR, "qmt_gateway", "precalc_status.json")


def _precalc_status_doc():
    doc = _read_json(_precalc_status_path(), {}) or {}
    return doc if isinstance(doc, dict) else {}


def precalc_quality_stale(day, meta, precalc_map):
    """§DAILY-K-BOX：共享 precalc 质量判定；返回空串=可发布，非空=弃权原因。
    覆盖率阈值与 pregen 的 PREGEN_SHARED_MIN_COVERAGE 同源（默认 50%）。"""
    meta = meta if isinstance(meta, dict) else {}
    day = str(day or "")
    if (not isinstance(precalc_map, dict) or not precalc_map
            or str(meta.get("day") or "") != day):
        return "day_or_empty"
    status = _precalc_status_doc()
    if str(status.get("day") or "") != day:
        return "status_day"
    try:
        bar_ok = int(status.get("bar_ok") or 0)
    except (TypeError, ValueError):
        bar_ok = 0
    try:
        coverage = int(status.get("coverage") or 0)
    except (TypeError, ValueError):
        coverage = 0
    if bar_ok <= 0 or coverage <= 0 or coverage < PREGEN_SHARED_MIN_COVERAGE:
        return "low_coverage"
    reason = str(status.get("reason") or "")
    if reason:
        return "reason_%s" % reason
    all_absent = True
    for item in precalc_map.values():
        if isinstance(item, dict) and (item.get("prev_close") is not None
                                       or item.get("bars_seq") is not None):
            all_absent = False
            break
    if all_absent:
        return "all_absent"
    return ""


def ensure_precalc_ready(day, allow_run=True, timeout=900):
    """§DAILY-K-BOX：共享烘焙前若 precalc 质量不合格，先跑一次共享 pregen 再复检。"""
    try:
        meta, precalc_map = load_precalc()
    except Exception:  # noqa: BLE001
        meta, precalc_map = {}, None
    if not precalc_quality_stale(day, meta, precalc_map):
        return True
    if not allow_run:
        return False
    try:
        timeout = float(os.environ.get(
            "HOTRELOAD_PREGEN_TIMEOUT_SEC", str(timeout)))
    except (TypeError, ValueError):
        pass
    try:
        subprocess.run(["python3", "scripts/pregen_carrier_factors_gz.py",
                        "--all-accounts"],
                       cwd=MAIN_BUILD_DIR, capture_output=True, text=True,
                       timeout=timeout)
    except Exception as exc:  # noqa: BLE001
        print("HOTRELOAD_PRECAL_ENSURE_FAIL reason=exec_%s"
              % type(exc).__name__)
        return False
    try:
        meta2, map2 = load_precalc()
    except Exception:  # noqa: BLE001
        meta2, map2 = {}, None
    reason = precalc_quality_stale(day, meta2, map2)
    if reason:
        print("HOTRELOAD_PRECAL_ENSURE_FAIL day=%s reason=%s threshold=%s"
              % (day, reason, PREGEN_SHARED_MIN_COVERAGE))
        return False
    print("HOTRELOAD_PRECAL_ENSURE_OK day=%s" % day)
    return True


def bake_shared(now=None):
    """§FACAI-BOX-SIGNALS U：每轮 fanout 开头烘一次共享层 -> carrier_shared.json。

    锁 carrier_hot_reload_shared.lock 单飞；顺序固定 flow → risk → t_macro → vwap_curves → minute_bars_need → daily_bars_need → side；
    sector_map 跨日/过期烘空表、flow 跨日保旧只打读数不阻断 fanout（生成器真实异常/空产物仍 die）；precalc/sector_state 质量不合格时弃权空表不 die；其余关键段真实异常/空产物仍 die 整轮 fail-fast，只有全段成功才原子落盘。
    """
    global _IN_SHARED_BAKE
    try:
        import fcntl
    except ImportError:
        fcntl = None
    os.makedirs(SHARED_DIR, exist_ok=True)
    os.makedirs(BUILD_DIR, exist_ok=True)
    lock_fh = open(SHARED_LOCK_PATH, "w", encoding="utf-8")
    if fcntl is not None:
        try:
            fcntl.flock(lock_fh.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError:
            lock_fh.close()
            die("shared_bake_busy")
    try:
        _IN_SHARED_BAKE = True
        day = _shared_day()
        prev_doc = _read_json(SHARED_DOC_PATH, {}) or {}
        prev_params = prev_doc.get("params") or {}
        params = {}

        # 1) 共享 precalc（当日新鲜、覆盖达标才发布；质量不合格弃权空表不阻断 fanout）
        try:
            precalc_meta, precalc_map = load_precalc()
        except Exception as exc:  # noqa: BLE001
            die("shared_precalc_failed:%s" % type(exc).__name__)
        _precalc_stale = precalc_quality_stale(day, precalc_meta, precalc_map)
        if _precalc_stale:
            _pst = _precalc_status_doc()
            print("HOTRELOAD_SHARED_PRECAL_STALE day=%s want=%s ok=%s fail=%s coverage=%s reason=%s"
                  % ((precalc_meta or {}).get("day") or "-", day,
                     _pst.get("bar_ok", _pst.get("ok", "-")),
                     _pst.get("fail", "-"), _pst.get("coverage", "-"),
                     _precalc_stale))
            params["precalc"] = {}
            precalc_meta = {"day": day, "count": 0, "stale": True,
                            "reason": _precalc_stale}
        else:
            params["precalc"] = precalc_map
            precalc_meta = {"day": day, "count": len(precalc_map)}

        # 2) 共享板块映射（当日新鲜才用；过期/缺失一律空表弃权，绝不拿昨日冒充今日）
        # 2026-12-19：上游 clist 中继故障会让这张日表停更（实测 20261211 一天卡住八天）。
        # 它是"逐票板块 delta 的连接键"，缺表时设计语义就是弃权（blend 回落大盘+量能），
        # 不是安全闸——因此过期只打读数并烘空表，不阻断整轮 fanout；真正读失败仍 fail-fast。
        try:
            smap_meta, smap = load_sector_map()
        except Exception as exc:  # noqa: BLE001
            die("shared_sector_map_failed:%s" % type(exc).__name__)
        if (not isinstance(smap, dict) or not smap
                or str((smap_meta or {}).get("day") or "") != day):
            print("HOTRELOAD_SHARED_SECTOR_MAP_STALE day=%s want=%s" % (
                (smap_meta or {}).get("day") or "-", day))
            params["sector_map"] = {}
            smap_meta = {"day": day, "count": 0, "stale": True}
        else:
            params["sector_map"] = smap
            smap_meta = {"day": day, "count": len(smap)}

        # 3) 共享板块象限（无状态或跨日弃权空表不阻断 fanout；编码异常仍 fail-fast）
        try:
            sday, trend = bake_sector_trend()
        except Exception as exc:  # noqa: BLE001
            die("shared_sector_failed:%s" % type(exc).__name__)
        states = {name: str((item or {}).get("state") or "")
                  for name, item in (trend or {}).items()
                  if str((item or {}).get("state") or "")}
        if not states or str(sday or "") != day:
            print("HOTRELOAD_SHARED_SECTOR_STALE day=%s want=%s"
                  % (sday or "-", day))
            params["sector_state"] = {}
            params["sector_state_map"] = params["sector_map"]
            params["sector_state_day"] = sday or ""
        else:
            params["sector_state"] = states
            params["sector_state_map"] = params["sector_map"]
            params["sector_state_day"] = sday

        # 4) 共享桶表（缺新表时沿用共享上一份）
        # §FUYAO-BUCKETS（2026-12-25）：官方行业/概念桶仅在开关开、顶层
        # fuyao_buckets_day 当日/未超龄时采用；陈旧/缺失沿用旧桶并打读数；
        # 关态不写 fuyao_buckets_day（逐字节保持旧行为）。
        buckets_path = os.path.join(BUILD_DIR, "qmt_gateway", "local_executor_buckets.json")
        buckets = _read_json(buckets_path, {}) or {}
        pub = buckets.get("params") if isinstance(buckets.get("params"), dict) else buckets
        static_params = _read_json(os.path.join(
            BUILD_DIR, "qmt_gateway", "local_executor_params.json"), {}) or {}
        if not isinstance(static_params, dict):
            static_params = {}
        static_params = static_params.get("params") or {}
        fuyao_on = bool(static_params.get("fuyao_buckets_enabled")
                        or prev_params.get("fuyao_buckets_enabled"))
        try:
            fuyao_max_age = int(static_params.get("fuyao_buckets_max_age_days")
                                or prev_params.get("fuyao_buckets_max_age_days") or 0)
        except (TypeError, ValueError):
            fuyao_max_age = 0
        fuyao_day = str(buckets.get("fuyao_buckets_day") or "").strip()
        fuyao_stale = False
        if fuyao_on:
            try:
                age_days = (datetime.datetime.strptime(day, "%Y%m%d").date()
                            - datetime.datetime.strptime(fuyao_day, "%Y%m%d").date()).days
            except ValueError:
                age_days = None
            if (not fuyao_day or fuyao_max_age <= 0 or age_days is None
                    or age_days < 0 or age_days > fuyao_max_age):
                fuyao_stale = True
        if fuyao_stale:
            print("HOTRELOAD_SHARED_BUCKETS_STALE day=%s buckets_day=%s max_age_days=%d"
                  % (day, fuyao_day or "-", fuyao_max_age))
            for key in ("industry_map", "concept_map"):
                if isinstance(prev_params.get(key), dict) and prev_params.get(key):
                    params[key] = prev_params[key]
        else:
            for key in ("industry_map", "concept_map"):
                if isinstance(pub.get(key), dict) and pub.get(key):
                    params[key] = pub[key]
                elif isinstance(prev_params.get(key), dict) and prev_params.get(key):
                    params[key] = prev_params[key]
            if fuyao_on and fuyao_day:
                params["fuyao_buckets_day"] = fuyao_day

        # 5) flow 快照（共享层上一份来自 carrier_shared.json）
        # 2026-12-19：休市日/上游中继断流时 flow 读数会停在旧交易日。设计语义本就是
        # "no_readings 保旧 + 盒内 day/TTL 弃权"，不是安全闸——因此保留旧快照并打读数，
        # 不阻断整轮 fanout；生成器自身异常/空产物仍 fail-fast。
        try:
            flow_snapshot, _flow_changed = bake_flow_snapshot(
                current=prev_params.get("flow_snapshot"))
        except Exception as exc:  # noqa: BLE001
            die("shared_flow_failed:%s" % type(exc).__name__)
        if not isinstance(flow_snapshot, dict) or not flow_snapshot:
            die("shared_flow_missing")
        if str(flow_snapshot.get("day") or "") != day:
            print("HOTRELOAD_SHARED_FLOW_STALE day=%s want=%s" % (
                flow_snapshot.get("day") or "-", day))
        params["flow_snapshot"] = flow_snapshot

        # 6) risk_list 当日全账号并集（异常/空读失败 fail-fast）
        try:
            risk_list, risk_day, _rc = _shared_risk_list(day, prev_doc, static_params)
        except Exception as exc:  # noqa: BLE001
            die("shared_risklist_failed:%s" % type(exc).__name__)
        if not isinstance(risk_list, list) or not str(risk_day or ""):
            die("shared_risklist_stale")
        params["risk_list_dynamic"] = risk_list
        params["risk_list_dynamic_day"] = risk_day

        # 7) t_macro 市场字段（权威源 DEFAULT 账号单源；异常/跨日 die）
        try:
            _flow_for_macro = params.get("flow_snapshot") or prev_params.get("flow_snapshot")
            t_macro_market = _shared_t_macro_market(day, _flow_for_macro)
        except Exception as exc:  # noqa: BLE001
            die("shared_tmacro_failed:%s" % type(exc).__name__)
        if t_macro_market is None:
            die("shared_tmacro_missing")
        params["t_macro_market"] = t_macro_market

        # 8) VWAP 回踩曲线预烘（§VWAP-PULLBACK-SHARED / §P0）：失败/过期写 {} 不阻断 fanout。
        try:
            vwap_curves = bake_vwap_pullback_curves(day)
        except Exception as exc:  # noqa: BLE001
            print("HOTRELOAD_SHARED_VWAP_CURVES_STALE reason=exception_%s"
                  % type(exc).__name__)
            vwap_curves = {}
        params["vwap_pullback_curves"] = vwap_curves if isinstance(vwap_curves, dict) else {}

        # 8b) 分钟 K 回填请求清单（§MINUTE-K-BOX）：缺失/过期/失败写 {} 不阻断 fanout。
        _need_codes = []
        try:
            try:
                _acct_root = os.path.join(DATA_DIR, "accounts")
                for _name in sorted(os.listdir(_acct_root)):
                    _doc = _read_json(os.path.join(
                        _acct_root, _name, "carrier_params_runtime.json"), {}) or {}
                    _ap = _doc.get("params") or {}
                    _need_codes.extend(_ap.get("symbols") or [])
                    _hp = _ap.get("hot_pool") or {}
                    if isinstance(_hp, dict):
                        _need_codes.extend((_hp.get("bullish") or {}).keys())
            except OSError:
                pass
            for _k in sorted((params.get("precalc") or {}).keys()):
                _need_codes.append(_k)
            _need_codes += list(params.get("symbols") or [])
            minute_need = bake_minute_bars_need(day, codes=_need_codes)
        except Exception as exc:  # noqa: BLE001
            print("HOTRELOAD_SHARED_MINUTE_BARS_NEED_STALE reason=exception_%s"
                  % type(exc).__name__)
            minute_need = {}
        params["minute_bars_need"] = minute_need if isinstance(minute_need, dict) else {}

        # 8c) 日线 QMT 主源回填清单（§DAILY-K-BOX）：缺失/过期/失败写 {} 不阻断 fanout。
        try:
            daily_need = bake_daily_bars_need(day, codes=_need_codes)
        except Exception as exc:  # noqa: BLE001
            print("HOTRELOAD_SHARED_DAILY_BARS_NEED_STALE reason=exception_%s"
                  % type(exc).__name__)
            daily_need = {}
        params["daily_bars_need"] = daily_need if isinstance(daily_need, dict) else {}

        # 9) side_policy 单飞合并（最新 + 广播 urgent req；异常 die）
        try:
            latest_side = _read_json(SIDE_POLICY_LATEST, {}) or {}
            runtime_enabled = runtime_side_policy_enabled()
            side_req = _read_json(SIDE_POLICY_REQ, {}) or {}
            if side_req and not runtime_enabled:
                side_req = {}
            side_policy = merge_side_policy(
                prev_params.get("side_policy") or {}, latest_side,
                side_req, _bj_now())
            side_policy["enabled"] = runtime_enabled
        except Exception as exc:  # noqa: BLE001
            die("shared_side_failed:%s" % type(exc).__name__)
        if not isinstance(side_policy, dict) or not side_policy:
            die("shared_side_missing")
        params["side_policy"] = side_policy

        shared_hash = hashlib.sha256(json.dumps(
            params, ensure_ascii=True, sort_keys=True).encode("utf-8")).hexdigest()[:16]
        doc = {"shared_day": day, "shared_hash": shared_hash,
               "built_at": _bj_now().isoformat(timespec="seconds"),
               "precalc_meta": precalc_meta,
               "sector_map_meta": smap_meta,
               "params": params}
        os.makedirs(SHARED_DIR, exist_ok=True)
        tmp = SHARED_DOC_PATH + ".tmp"
        with open(tmp, "w", encoding="utf-8") as fh:
            json.dump(doc, fh, ensure_ascii=True, sort_keys=True, indent=1)
        os.replace(tmp, SHARED_DOC_PATH)
        try:
            os.chmod(SHARED_DOC_PATH, 0o600)
        except OSError:
            pass
        qg_copy = os.path.join(BUILD_DIR, "qmt_gateway", SHARED_DOC_NAME)
        os.makedirs(os.path.dirname(qg_copy), exist_ok=True)
        tmp2 = qg_copy + ".tmp"
        with open(tmp2, "w", encoding="utf-8") as fh:
            json.dump(doc, fh, ensure_ascii=True, sort_keys=True, indent=1)
        os.replace(tmp2, qg_copy)
        print("HOTRELOAD_SHARED_OK day=%s hash=%s keys=%d path=%s" % (
            day, shared_hash, len(params), SHARED_DOC_PATH))
        return 0
    finally:
        _IN_SHARED_BAKE = False
        try:
            if fcntl is not None:
                fcntl.flock(lock_fh.fileno(), fcntl.LOCK_UN)
            lock_fh.close()
        except OSError:
            pass

def extract_news_gate():
    """§NEWS-GATE（R10/R11/R12）：读当日资讯闸快照，返回 None=不可用作真源（回退旧规则）。

    返回 dict：
      negative        个股负分代码（D1<0，明确利空）
      sector_negative 板块级强利空映射代码（R4）
      positive        {code:{score(0~100),source:"d1"}} 正分个股（≥16，利好池烘焙源）
      force_sell      负分且当日持仓 → 烘 params.force_sell_boost（载体卖出加速）
      reversal_events 盘中反转事件（R11；触发盒内拉取/重启编排与 SSH 兜底）
    当日性：snap.day ≠ 今天 → None（昨日快照绝不留宿，与 load_precalc 同纪律）。
    """
    try:
        with open(NEWS_GATE_TODAY, "r", encoding="utf-8") as fh:
            snap = json.load(fh)
    except (OSError, ValueError):
        return None
    if not isinstance(snap, dict):
        return None
    today = _shared_day_dash()
    if str(snap.get("day") or "") != today:
        return None
    neg = sorted({norm(c) for c in (snap.get("negative_codes") or {})
                  if isinstance(c, str) and len(norm(c)) == 6 and norm(c).isdigit()})
    sec_neg = sorted({norm(c) for c in (snap.get("sector_negative_codes") or {})
                      if isinstance(c, str) and len(norm(c)) == 6 and norm(c).isdigit()})
    positive = {}
    for c, score in (snap.get("positive_codes") or {}).items():
        cc = norm(c)
        try:
            s = float(score)
        except (TypeError, ValueError):
            continue
        if len(cc) == 6 and cc.isdigit() and s > 0:
            # 归一到 0~100（与旧 extract_bullish 的 conf×100 同尺度，hot_pool/concept_heat 消费端不变）
            positive[cc] = {"score": int(round(s / 40 * 100)), "source": "d1"}
    held = extract_held_codes()
    neg_all = set(neg) | set(sec_neg)
    force_sell = sorted(neg_all & held)
    rev = snap.get("reversal_events") or []
    return {"negative": neg, "sector_negative": sec_neg, "positive": positive,
            "force_sell": force_sell, "reversal_events": rev if isinstance(rev, list) else []}


def ssh_intraday_trigger(ver):
    """§NEWS-GATE（R11）SSH 兜底腿：盘中反转发布后不等盒子的 10 分钟盘中班次，
    直接经 WG 直连盒子触发一次 carrier_run.ps1 -Intraday（owner 裁决：计划任务主通道、
    计划任务失败走 SSH——本函数与盘中班次互为冗余，updater 的 intraday 闸与幂等哈希
    保证重复触发不会重复重启：已同版本时 up_to_date 直接返回）。
    失败仅日志不阻断（下一班计划任务仍会接住）。

    返回 (ok, tail)：tail 是盒子最后一行输出。**必须把 tail 带回去**——盒子在
    `intraday_priority=false` 时会回 `CARRIER_UPDATE_RESULT=OK reason=intraday_skip_no_priority`
    （rc=0 但一个字节都没拉），把它当成"已送达"会让加急请求永远等不到 ACK
    （2026-11-27 现场：30 秒一轮、每轮 2 分钟烘焙、版本号涨到 v2063，盒子整天没收到）。"""
    key = os.environ.get("BOX_SSH_KEY", "/home/ubuntu/.ssh/win_admin")
    user = os.environ.get("BOX_SSH_USER", "57516")
    # §HUANGTAI §3.6（owner 裁决 #7）：SSH 兜底腿的准入是"分配过盒子 key"，
    # 不是"环境变量里碰巧有 host 映射"——后者缺映射时只 skip，下次有映射会自己跑回来。
    if not box_key_allocated(ACCOUNT_UID, DATA_DIR):
        print("HOTRELOAD_SSH_SKIP reason=no_box_key uid=%s" % ACCOUNT_UID)
        return False, "no_box_key"
    # §POSITION-LAYER A1-8（2026-12-03）：按账号查 host map。
    # 先看 BOX_SSH_HOST_<uid>（fanout 用 env 继承，不需要落盘文件），
    # 没有映射才回落运营账号的 BOX_SSH_HOST；仍然为 None 表示"未纳管"，
    # 保持旧行为 skip —— 绝不拿运营盒子的地址去拉别人的版本。
    host = (os.environ.get("BOX_SSH_HOST_%s" % ACCOUNT_UID)
            or os.environ.get("BOX_SSH_HOST", "10.77.0.2"))
    # §FACAI-ISOLATION（2026-12-22）：按账号先查 BOX_CARRIER_RUN_<uid>，再回落旧变量/默认字面。
    ps1 = (os.environ.get("BOX_CARRIER_RUN_%s" % ACCOUNT_UID)
           or os.environ.get("BOX_CARRIER_RUN",
                             "C:\\qmt\\quant-trading-v2\\qmt_gateway\\carrier_run.ps1"))
    # §POSITION-LAYER A1-8（Q5，phase 1）：SSH 兜底腿只服务运营账号——环境变量里只有
    # 一把盒子地址/一把钥匙，用它去拉别人的盒子＝把请求发到错误的机器上（最坏的形态是
    # 让运营盒子去拉一份不属于它的版本）。朋友盒子 phase 1 只走自己的定时器拉取。
    if ACCOUNT_UID != DEFAULT_ACCOUNT_UID and not os.environ.get("BOX_SSH_HOST_%s" % ACCOUNT_UID):
        # 非运营账号只有在**显式配置了自己的 host** 时才走 SSH 兜底；没有映射仍 skip。
        print("HOTRELOAD_SSH_SKIP reason=non_owner_account uid=%s" % ACCOUNT_UID)
        return False, "non_owner_account"
    if not os.path.exists(key):
        print("HOTRELOAD_SSH_SKIP reason=no_key path=%s" % key)
        return False, "no_key"
    ps = ('powershell -NoProfile -ExecutionPolicy Bypass -File "%s" -Intraday' % ps1)
    b64 = base64.b64encode(ps.encode("utf-16-le")).decode()
    cmd = ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=6",
           "-o", "StrictHostKeyChecking=accept-new", "-i", key,
           "%s@%s" % (user, host), "powershell", "-NoProfile", "-EncodedCommand", b64]
    try:
        r = subprocess.run(cmd, capture_output=True, text=True, timeout=180)
        tail = (r.stdout + r.stderr).strip().splitlines()
        last = tail[-1][:160] if tail else ""
        print("HOTRELOAD_SSH_TRIGGER version=%s rc=%d %s" % (ver, r.returncode, last))
        return r.returncode == 0, last
    except Exception as exc:  # noqa: BLE001 — 兜底腿失败不影响已发布产物
        print("HOTRELOAD_SSH_TRIGGER_FAIL version=%s %s" % (ver, repr(exc)[:120]))
        return False, repr(exc)[:120]


def side_policy_deferred_ok():
    """§SIDE-POLICY-DEFER：这份请求是否已经"发布完成但盒子明确跳过"，本轮不必再烘。

    判据三条同时成立才挂起：① req 文件在册且四字段 latch 齐全；② deferred 里记着同一个
    request_id 且 latch 逐字相同；③ 那个版本还没有 ACK。任何一条不成立就照旧走完整流程
    （新请求 / latch 变了 / 盒子真应用了），**绝不把"挂起"当"已送达"**。
    这不是省事：盒子 `intraday_priority=false` 时盘中一律跳过，重烘只会每 30 秒烧 2 分钟
    CPU 并把版本号推高，而盒子一次也收不到。"""
    request = _read_json(SIDE_POLICY_REQ, {}) or {}
    latch = side_request_latch(request)
    req_id = str(request.get("request_id") or "")
    if not latch or not req_id:
        return False
    entry = (_read_json(SIDE_POLICY_DEFERRED, {}) or {}).get(req_id) or {}
    if [str(x) for x in (entry.get("latch") or [])] != list(latch):
        return False
    acked = {str(row.get("version")) for row in _ack_history()
             if row.get("ok") is True and str(row.get("version") or "")}
    if str(entry.get("version") or "") in acked:
        return False
    print("HOTRELOAD_SIDE_POLICY_DEFERRED request_id=%s version=%s reason=%s" % (
        req_id, entry.get("version"), entry.get("reason") or "intraday_skip_no_priority"))
    return True


def _clear_side_policy_req(req_id):
    """撤掉"已经处理完"的那份 req（只撤 request_id 相同的，不能顺手删更新的请求）。

    为什么必须撤：旧 `.path` 是 `PathExists=`（level-triggered），只要文件在，systemd 就会在
    每次 service 退出后立刻再触发一次；不撤的话 10 分钟就能把 `.path` 打成
    unit-start-limit-hit（2026-11-27 现场 13:27:05）。**2026-12-04 §URGENT-EDGE 起 `.path` 改盯
    根级脏表且用 `PathModified=`（边沿触发），但撤 req 的语义保持不变**——留着已处理的 req
    只会让下一轮再走一遍 deferred 判定，没有收益。"""
    current = _read_json(SIDE_POLICY_REQ, {}) or {}
    if str(current.get("request_id") or "") != str(req_id):
        return
    try:
        os.remove(SIDE_POLICY_REQ)
    except OSError:
        pass
    pending = _read_json(SIDE_POLICY_PENDING, {}) or {}
    if req_id in pending:
        pending.pop(req_id, None)
        _atomic_json(SIDE_POLICY_PENDING, pending)


def mark_side_policy_deferred(req_id, version, request, reason):
    """记下"已发布但盒子跳过"的那一版，供下一轮短路。空 req_id 不写（无主记录会赖着）。

    除了落账本，这里还要把**这一份 req 撤掉**：盒子已明确跳过，产物也已经发布，
    请求的使命到此为止（盒子按自己的班次在开盘前 / 15:40 拉取）。"""
    if not req_id:
        return
    latch = [str(x) for x in (side_request_latch(request) or [])]
    _atomic_json(SIDE_POLICY_DEFERRED, {
        req_id: {"version": str(version), "latch": latch,
                 "reason": str(reason or "intraday_skip_no_priority"),
                 "at": _bj_now().isoformat(timespec="seconds")}})
    _clear_side_policy_req(req_id)
    print("HOTRELOAD_SIDE_POLICY_PARK request_id=%s version=%s reason=%s" % (
        req_id, version, reason or "intraday_skip_no_priority"))


def scrub(o):
    """凭据段剔除 + 非 ASCII 拒绝（gate_ascii：产物必须逐字节纯 ASCII）。"""
    if isinstance(o, dict):
        return {k: scrub(v) for k, v in o.items()
                if not any(t in str(k).lower() for t in ("token", "password", "secret", "api_key"))}
    if isinstance(o, list):
        return [scrub(v) for v in o]
    if isinstance(o, str):
        if any(ord(ch) > 127 for ch in o):
            raise ValueError("non_ascii_in_snapshot")
        return o
    return o


def rebuild_snapshots(qc, rules, wl):
    """重建两份快照（与 Mac 版同构；写 BUILD_DIR 里的仓库路径）。"""
    qg = os.path.join(BUILD_DIR, "qmt_gateway")
    now = _bj_now().isoformat(timespec="seconds")
    by = {r["id"]: r for r in rules if isinstance(r, dict) and r.get("id")}
    # §P5-ENABLED 2026-11-27（PLAN_FACTOR_FIX_P0_20261126 §6 / owner D7）：战法库的
    # `enabled` 开关以前只管研究引擎与回测，**没有**同步进实盘白名单派生链——停用的战法
    # 在载体里仍参与最佳规则竞争。这里在**快照重建**处过滤（不动 sync_strategy_switches
    # 的 derive()：那里 ② 要求"规则表里的每条都在白名单"，只滤规则不滤白名单会自相矛盾）。
    # 停用即从实盘白名单剔除：两条腿一起滤，allow 与 factor_rules 才自洽。
    disabled = {rid for rid, rule in by.items()
                if isinstance(rule, dict) and rule.get("enabled", True) is False}
    patterns = load_applied_patterns()
    by_pat = {p["id"]: p for p in patterns if isinstance(p, dict) and p.get("id")}
    for rid, pat in by_pat.items():
        if isinstance(pat, dict) and pat.get("enabled", True) is False:
            disabled.add(rid)
    wl = [rid for rid in wl if rid not in disabled]
    sel = [by[i] for i in wl if i in by]
    pat_sel = [by_pat[i] for i in wl if i in by_pat]
    # SIDE-POLICY compatibility migration: old applied_factors entries have no style.
    # fac_118 is the single real scored-left producer; all others stay unclassified.
    for rule in sel:
        if not rule.get("entry_style"):
            rule["entry_style"] = "left" if rule.get("id") == "fac_118" else "unclassified"

    d2 = json.load(open(os.path.join(qg, "strategy_switches_snapshot.json"), encoding="utf-8"))
    d2["enabled_strategies"] = wl
    d2["factor_rules"] = sel
    d2["pattern_rules"] = pat_sel
    d2["captured_at"] = now
    d2["source"] = "gz auth.json+applied_factors.json+applied_patterns.json (carrier_hot_reload_gz)"
    # §OWNER-SCOPE-20261112：下发载荷显式带归属账号，盒子回传时按同一 uid 对齐，
    # 杜绝「一批白名单/参数被别的账号的物理机领走并回报到别人账上」。
    d2["owner_user_id"] = ACCOUNT_UID
    d2["user_id"] = ACCOUNT_UID
    json.dump(d2, open(os.path.join(qg, "strategy_switches_snapshot.json"), "w", encoding="utf-8"),
              ensure_ascii=True, indent=2)

    snap = {
        "captured_at": now,
        "source": "gz:/var/lib/quant-trading-v2/auth.json (carrier_hot_reload_gz)",
        "owner_user_id": ACCOUNT_UID,   # §OWNER-SCOPE-20261112 交易权限分发的归属账号
        "user_id": ACCOUNT_UID,
        "configs": [{"user_id": ACCOUNT_UID, "key": "quant_config_json_v1",
                     "has_qmt_strategies": True, "rules": scrub(qc)}],
        "applied_factor_ids": [r.get("id") for r in rules],
    }
    json.dump(snap, open(os.path.join(qg, "live_rules_snapshot.json"), "w", encoding="utf-8"),
              ensure_ascii=True, indent=2)
    # §WL-SELFCHECK（2026-12-16）：把 enabled:false 滤后的白名单带出，供调用方复读产物比对。
    return sel, wl


def run(cmd, cwd=None):
    """跑子流程并回显最后一行日志（rc/输出尾行可见——烘焙链每步的失败都要留痕，
    不静默吞）；返回 CompletedProcess，调用方按 returncode 决定 die 还是继续。"""
    r = subprocess.run(cmd, cwd=cwd, capture_output=True, text=True)
    tail = (r.stdout + r.stderr).strip().splitlines()
    print("  RUN %s rc=%d %s" % (" ".join(cmd[-2:]), r.returncode, tail[-1] if tail else ""))
    return r



# §GATEWAY-FILE-SYNC（owner 2026-11-20「flow_proxy.py 盒上文件更新自动化做了」）：
# 网关侧脚本（flow_proxy.py 这类"盒上文件"）**不在载体投递面里**——载体投递只换策略文件，
# 所以每次改网关文件都得手工 `win_remote_exec.sh push` 再重启网关（2026-11-20 就是这么修
# `b:BK*` 白名单的，两次现场都要人记着）。这里把网关文件放进同一个静态发布面：
#   <friend-pkg>/leg/gateway/<name>            （Caddy 直出，与载体产物同一个 root）
#   <friend-pkg>/leg/gateway/manifest.json     （{name: {"sha256": ..., "size": ...}}）
# 盒子侧 carrier_updater 投递成功后按这份清单自检并同步（见 qmt_gateway/carrier_updater.py）。
# 幂等：内容没变就不重写（比较 sha），所以每 5 分钟一轮的热更不会把静态目录写成热的。
GATEWAY_SYNC_FILES = ("flow_proxy.py",)
# ⚠️ Caddy 的 `handle_path /leg/*` 会**剥掉 /leg 前缀**再用 root=/opt/quant/friend-pkg，
# 所以磁盘路径是 `friend-pkg/gateway/...`，而 URL 是 `/leg/gateway/...`。多写一层 leg
# 会让 URL 404（发布成功、取不到——本仓最贵的形状之一，改这里先读 Caddyfile）。
GATEWAY_PUBLISH_DIR = os.path.join("/opt/quant/friend-pkg", "gateway")


def publish_gateway_files():
    """把网关侧脚本同步到静态发布面（幂等）。返回 [(name, sha256)] 供日志与排障。"""
    out = []
    os.makedirs(GATEWAY_PUBLISH_DIR, exist_ok=True)
    index = {}
    for name in GATEWAY_SYNC_FILES:
        src = os.path.join(BUILD_DIR, "qmt_gateway", name)
        if not os.path.isfile(src):
            print("HOTRELOAD_GATEWAY_SYNC skip=%s reason=src_missing" % name)
            continue
        raw = open(src, "rb").read()
        sha = hashlib.sha256(raw).hexdigest()
        dst = os.path.join(GATEWAY_PUBLISH_DIR, name)
        same = False
        if os.path.isfile(dst):
            same = hashlib.sha256(open(dst, "rb").read()).hexdigest() == sha
        if not same:
            tmp = dst + ".tmp"
            with open(tmp, "wb") as fh:
                fh.write(raw)
            os.replace(tmp, dst)
        index[name] = {"sha256": sha, "size": len(raw)}
        out.append((name, sha))
        print("HOTRELOAD_GATEWAY_SYNC name=%s sha=%s changed=%s" % (name, sha[:16], not same))
    try:
        mpath = os.path.join(GATEWAY_PUBLISH_DIR, "manifest.json")
        body = json.dumps({"files": index, "updated_at": int(time.time())},
                          ensure_ascii=True, sort_keys=True)
        old = ""
        if os.path.isfile(mpath):
            old = open(mpath, "r", encoding="utf-8").read()
        if old.strip() != body.strip():
            tmp = mpath + ".tmp"
            with open(tmp, "w", encoding="utf-8") as fh:
                fh.write(body)
            os.replace(tmp, mpath)
    except OSError as exc:
        print("HOTRELOAD_GATEWAY_SYNC manifest_fail=%s" % exc.__class__.__name__)
    return out

def _opslog(tag, message):
    """追加一行 opslog-YYYYMMDD.log（与 Go opslog.Logf 同文件同形；best-effort 不阻断）。"""
    try:
        d = os.path.join(DATA_DIR, "opslog")
        os.makedirs(d, exist_ok=True)
        now = _bj_now()
        line = "%s [%s] %s\n" % (now.strftime("%Y-%m-%d %H:%M:%S"), tag, message)
        path = os.path.join(d, "opslog-%s.log" % now.strftime("%Y%m%d"))
        with open(path, "a", encoding="utf-8") as fh:
            fh.write(line)
    except (OSError, ValueError, TypeError):
        pass


def _read_json(path, default=None):
    try:
        with open(path, encoding="utf-8") as fh:
            return json.load(fh)
    except (OSError, ValueError):
        return default


def _atomic_json(path, value):
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as fh:
        json.dump(value, fh, ensure_ascii=True, sort_keys=True, indent=2)
    os.replace(tmp, path)


def state_sha_read():
    """§POSITION-LAYER A1-2：读本轮账号的发布指纹。

    迁移期规则（只读一次，不迁移写）：显式 `HOTRELOAD_STATE` 环境变量优先；否则本账号
    自己的 `carrier_hotreload_<uid>.sha`；再否则——**只有当本账号就是老单账号链的
    admin（DEFAULT_ACCOUNT_UID）**且上一版脚本留下的扁平 `carrier_hotreload_gz.sha`
    存在时，读它当基线。朋友账号读不到自己的状态是正常的（它们从未被这个脚本服务过），
    绝不能因此借 admin 的指纹——那会让朋友账号在一轮空转里"以为刚发过"。
    """
    for path in (STATE, LEGACY_STATE):
        if not os.path.exists(path):
            continue
        if path == LEGACY_STATE:
            if os.environ.get("HOTRELOAD_STATE"):
                break
            if ACCOUNT_UID != DEFAULT_ACCOUNT_UID:
                break
        try:
            with open(path, "r", encoding="utf-8") as fh:
                return fh.read().strip()
        except OSError:
            return ""
    return ""


def state_sha_write(sha):
    """原子写本轮账号的指纹（崩在中途时下一轮重读旧值，不会读到半截 sha）。"""
    tmp = STATE + ".tmp"
    with open(tmp, "w", encoding="utf-8") as fh:
        fh.write(sha)
    os.replace(tmp, STATE)


def allocate_version(out_dir, cur, day):
    """§POSITION-LAYER A1-5：在**共享** out_dir 里领一个全局唯一版本号。

    为什么不能只靠 `while os.path.exists(...)`：那个判据是"检查-然后-写"，
    两个账号的烘焙进程（日常 timer + 13:00 加急，或 fan-out 的第 N 个）同时走到
    这一步会领到同一个号，构建器随后把同一个文件名写两遍——先写完的那个账号
    发布出去的就是别人的字节。这里在**同一把 flock** 里把号领走并落一个 `.reserved`
    占位件（O_EXCL），并发进程只能拿到下一个号。

    返回 (ver, reservation_path)；失败/成功都要调 `release_version` 清占位。
    """
    os.makedirs(out_dir, exist_ok=True)
    n = int(str(cur).split("-")[0][1:])
    lock_path = os.path.join(out_dir, ".version.lock")
    with open(lock_path, "a+") as fh:
        fcntl.flock(fh.fileno(), fcntl.LOCK_EX)
        try:
            while True:
                n += 1
                ver = "v%02d-%s" % (n, day)
                art = os.path.join(out_dir, "qmt_internal_strategy_%s.py" % ver)
                res = art + ".reserved"
                if os.path.exists(art) or os.path.exists(res):
                    continue
                fd = os.open(res, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o644)
                os.close(fd)
                return ver, res
        finally:
            try:
                fcntl.flock(fh.fileno(), fcntl.LOCK_UN)
            except OSError:
                pass


def release_version(reservation):
    """清掉版本占位件（任何出口都要清，否则这个号当天再也领不到）。"""
    if not reservation:
        return
    try:
        os.remove(reservation)
    except OSError:
        pass



def runtime_side_policy_enabled():
    root = _read_json(CONFIG_PATH, {}) or {}
    runtime = ((root.get("rules") or {}).get("runtime") or {})
    return bool(runtime.get("side_policy_enabled"))


def side_policy_digest(snapshot):
    if not isinstance(snapshot, dict) or not snapshot.get("day"):
        return ""
    # §SIDE-PM-GATE 2026-11-26: `pm_release` must be part of the digest, otherwise
    # the 13:00 false->true flip never changes the sha and the box keeps the AM
    # ramp until the next regular round (or forever, on a quiet afternoon).
    body = {k: snapshot.get(k) for k in (
        "day", "enabled", "mode", "level", "allow_new", "allow_add",
        "target_multiplier", "left_weight", "right_weight", "freshness_epoch",
        "pm_release", "reason")}
    latch = snapshot.get("latch") or {}
    body["latch"] = {k: latch.get(k) for k in ("kind", "until", "reason")}
    return hashlib.sha256(json.dumps(body, ensure_ascii=True, sort_keys=True).encode()).hexdigest()[:16]


def _latch_active(snapshot, now):
    if not isinstance(snapshot, dict) or snapshot.get("day") != now.strftime("%Y%m%d"):
        return False
    latch = snapshot.get("latch") or {}
    try:
        return latch.get("kind") == "no_new" and float(snapshot.get("latch_until_ts") or latch.get("until_ts") or 0) > now.timestamp()
    except (TypeError, ValueError):
        return False


def merge_side_policy(current, latest, request, now):
    """Regular state plus sticky 13:00 latch; urgent request always wins until 14:00.

    §SIDE-POLICY-PATH (D6-c 2026-11-25): `latest` missing / stale means "we could
    not read today's state", NOT "the policy is empty". The direction must be
    fail-closed (no `new`, no `add`) and the reason must say so -- otherwise the
    read-out `{'enabled': True}` looks exactly like a real bear snapshot.

    The fallback MUST be a COMPLETE state that passes rules_sizing.side_policy_state
    field by field. A half snapshot (just day/allow_new/allow_add) hits bad_enum /
    bad_value and falls into _side_fail_closed(), whose allow_add is True (L1
    semantics) -- so "cannot read the state" would flip back to "may add", and the
    reason would be replaced by bad_value. Both directions wrong at once.
    """
    if not isinstance(latest, dict) or latest.get("day") != now.strftime("%Y%m%d"):
        base = {
            "enabled": True,
            "day": now.strftime("%Y%m%d"),
            "mode": "bear", "level": 1,
            "allow_new": False, "allow_add": False,
            "target_multiplier": 1.0, "left_weight": 1.0, "right_weight": 1.0,
            "asof_ts": now.timestamp(), "latch_until_ts": 0.0,
            "reason": "side_policy_state_missing",
        }
        print("HOTRELOAD_SIDE_POLICY_MISSING path=%s day=%s" % (SIDE_POLICY_LATEST, base["day"]))
    else:
        base = dict(latest)
    applied_request = False
    if isinstance(request, dict) and request.get("day") == now.strftime("%Y%m%d") and request.get("kind") == "no_new":
        until = request.get("until") or "14:00"
        try:
            hh, mm = [int(x) for x in until.split(":")]
            until_ts = now.replace(hour=hh, minute=mm, second=0, microsecond=0).timestamp()
        except (TypeError, ValueError):
            until_ts = now.replace(hour=14, minute=0, second=0, microsecond=0).timestamp()
        if until_ts > now.timestamp():
            base["latch"] = {"kind": "no_new", "until": until,
                             "reason": request.get("reason") or "pm1300_urgent"}
            base["latch_until_ts"] = until_ts
            base["allow_new"] = False
            base["reason"] = "pm1300_latch"
            applied_request = True
    if not applied_request and _latch_active(current, now):
        base["latch"] = (current or {}).get("latch") or {}
        base["latch_until_ts"] = (current or {}).get("latch_until_ts") or 0
        base["allow_new"] = False
        base["reason"] = "pm1300_latch"
    return base


def _ack_history():
    out = []
    try:
        with open(CARRIER_ACK_HISTORY, encoding="utf-8") as fh:
            for line in fh:
                try:
                    out.append(json.loads(line))
                except ValueError:
                    continue
    except OSError:
        pass
    return out


def reap_side_policy_requests(now=None):
    now = now or _bj_now()
    pending = _read_json(SIDE_POLICY_PENDING, {}) or {}
    request = _read_json(SIDE_POLICY_REQ, {}) or {}
    if not pending or not request:
        return False
    acked = {str(row.get("version")) for row in _ack_history()
             if row.get("ok") is True and str(row.get("version") or "")}
    req_id = str(request.get("request_id") or "")
    version = str(pending.get(req_id) or "")
    if not version or version not in acked:
        return False
    ack = {"request_id": req_id, "version": version, "ok": True,
           "at": now.isoformat(timespec="seconds")}
    _atomic_json(SIDE_POLICY_ACK, ack)
    # Persist the pending removal first. If either write fails, req remains the
    # retry authority and a later round can safely repeat this idempotent reap.
    pending.pop(req_id, None)
    _atomic_json(SIDE_POLICY_PENDING, pending)
    # §SIDE-POLICY-DEFER：ACK 到了 ⇒ 挂起记录必须一起清掉，否则同一个 request_id
    # 的下一份请求会被这条陈旧挂起短路（看起来"已处理"，实际一次都没投）。
    deferred = _read_json(SIDE_POLICY_DEFERRED, {}) or {}
    if req_id in deferred:
        deferred.pop(req_id, None)
        _atomic_json(SIDE_POLICY_DEFERRED, deferred)
    try:
        os.remove(SIDE_POLICY_REQ)
    except OSError:
        pending[req_id] = version
        _atomic_json(SIDE_POLICY_PENDING, pending)
        raise
    print("HOTRELOAD_SIDE_POLICY_REAP request_id=%s version=%s" % (req_id, version))
    return True


def retry_pending_side_policy():
    pending = _read_json(SIDE_POLICY_PENDING, {}) or {}
    request = _read_json(SIDE_POLICY_REQ, {}) or {}
    req_id = str(request.get("request_id") or "")
    version = str(pending.get(req_id) or "")
    if not req_id or not version:
        return False
    ok, tail = ssh_intraday_trigger(version)
    print("HOTRELOAD_SIDE_POLICY_RETRY request_id=%s version=%s rc=%d" % (
        req_id, version, 0 if ok else 1))
    # 盒子明确跳过盘中投递 ⇒ 这不是失败，是"已发布、等收盘那一次"。挂起后本轮即结束，
    # 下一轮由 side_policy_deferred_ok 短路，不再重烘（否则 30 秒一轮、每轮 2 分钟 CPU）。
    if ok and "intraday_skip" in (tail or ""):
        mark_side_policy_deferred(req_id, version, request, tail)
        return True
    return ok


def side_request_latch(request):
    """The exact four fields that must survive into the published payload."""
    if not isinstance(request, dict):
        return None
    values = (request.get("day"), request.get("kind"),
              request.get("until") or "14:00", request.get("reason") or "pm1300_urgent")
    if not all(isinstance(value, str) and value for value in values):
        return None
    return values


def published_side_policy(version):
    """Read PARAMS from the exact published artifact without executing carrier code."""
    if not isinstance(version, str) or not version or os.path.basename(version) != version:
        return None
    path = os.path.join(PUB_DIR, "qmt_internal_strategy_%s.py" % version)
    tree = ast.parse(open(path, encoding="utf-8").read(), filename=path)
    for node in tree.body:
        if not isinstance(node, ast.Assign) or not any(
                isinstance(target, ast.Name) and target.id == "PARAMS" for target in node.targets):
            continue
        params = ast.literal_eval(node.value)
        return params if isinstance(params, dict) else None
    return None


def early_retry_side_policy(request, now):
    """Return None when the published payload lost this latch and must be rebaked."""
    latch = side_request_latch(request)
    req_id = str(request.get("request_id") or "") if isinstance(request, dict) else ""
    if not latch or not req_id:
        print("HOTRELOAD_SIDE_POLICY_REQUEST_INVALID")
        return False
    manifest_path = os.path.join(DATA_DIR, "accounts", ACCOUNT_UID, "carrier_manifest.json")
    manifest = _read_json(manifest_path, {}) or {}
    version = manifest.get("strategy_version")
    if not isinstance(version, str) or not version:
        print("HOTRELOAD_SIDE_POLICY_MANIFEST_UNKNOWN request_id=%s" % req_id)
        return False
    try:
        params = published_side_policy(version)
    except (OSError, ValueError, SyntaxError) as exc:
        print("HOTRELOAD_SIDE_POLICY_PAYLOAD_UNREADABLE version=%s error=%s" % (
            version, exc.__class__.__name__))
        return None
    snapshot = params.get("side_policy") if isinstance(params, dict) else None
    actual = None
    if isinstance(snapshot, dict) and params.get("side_policy_enabled") is True:
        row = snapshot.get("latch") or {}
        candidate = (snapshot.get("day"), row.get("kind"), row.get("until"), row.get("reason"))
        if all(isinstance(value, str) and value for value in candidate):
            actual = candidate
    if actual != latch:
        print("HOTRELOAD_SIDE_POLICY_REBAKE request_id=%s version=%s reason=latch_mismatch" % (
            req_id, version))
        return None
    # §SIDE-POLICY-PENDING 2026-11-26 (plan 19.7 item 1): pending is a ONE-KEY
    # binding, not an accumulator. Only the id currently named in the req file can
    # ever be reaped/retried, so a stale key would linger forever and make the
    # read-out look like a stuck request.
    pending = _read_json(SIDE_POLICY_PENDING, {}) or {}
    if pending != {req_id: version}:
        _atomic_json(SIDE_POLICY_PENDING, {req_id: version})
        print("HOTRELOAD_SIDE_POLICY_REBIND request_id=%s version=%s" % (req_id, version))
    # An applied ACK may have arrived before this rebind; consume it before SSH.
    if reap_side_policy_requests(now):
        return True
    return retry_pending_side_policy()


def _carrier_manifest_path(uid):
    """§509 账号清单路径唯一实现（发布/合并/回执三方同一路径）。"""
    return os.path.join(DATA_DIR, "accounts", uid, "carrier_manifest.json")


def _manifest_write_merged_locked(path, desired):
    """(caller holds PUBLISH_LOCK) 读旧清单 → 仅覆盖 desired 键 → 校验 JSON → 原子写。

    合并语义刻意保留 last_ack / requested_at / force_report / force_report_requested_at /
    ack_state 等回执段：发布是"期望侧"的写入，绝不顺手清掉 pending 的 force_report
    （显式清除只属于消费方）。旧文件缺失/坏 JSON 按空态起步（与 ACK 读侧同宽容）。
    """
    old = {}
    try:
        with open(path, "rb") as fh:
            doc = json.loads(fh.read().decode("utf-8"))
        if isinstance(doc, dict):
            old = doc
    except Exception:  # noqa: BLE001 — 读不出旧值就按空态合并（写侧从不因状态丢失放宽）
        old = {}
    merged = dict(old)
    merged.update({str(k): v for k, v in (desired or {}).items()})
    json.dumps(merged)  # 校验可序列化（写不出去的 desired 在这里响亮失败）
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as fh:
        json.dump(merged, fh, ensure_ascii=True, indent=2)
    os.replace(tmp, path)
    return merged


def publish_manifest_merged(uid, desired):
    """§509 §CARRIER-MANIFEST-CAS：持 PUBLISH_LOCK 的合并发布入口。

    持跨进程 flock → 读旧 manifest → 仅覆盖 desired 键（保留回执段）→ 校验 JSON →
    原子 os.replace。这是手工发布腿（publish_carrier.sh 经 CLI 调它）与 Go 回执腿
    （internal/server/carrier.go lockCarrierPublish）共享的同一把锁，两个写口串行。
    """
    manifest_dir = os.path.join(DATA_DIR, "accounts", uid)
    os.makedirs(manifest_dir, exist_ok=True)
    path = _carrier_manifest_path(uid)
    plock = open(PUBLISH_LOCK, "a+")
    try:
        fcntl.flock(plock.fileno(), fcntl.LOCK_EX)
        merged = _manifest_write_merged_locked(path, desired)
        _opslog("carrier", "carrier_manifest_merged uid=%s keys=%s" % (
            uid, ",".join(sorted((desired or {}).keys()))[:200]))
        return merged
    finally:
        try:
            fcntl.flock(plock.fileno(), fcntl.LOCK_UN)
        except OSError:
            pass
        plock.close()


def publish_carrier(art_path, ver, sha_art, intraday_priority, effective_hash=None):
    """§POSITION-LAYER A1-6/A1-7：产物 + manifest 落到**本账号**的命名空间。

    - 产物：`CARRIER_DIR/<uid>/qmt_internal_strategy_<ver>.py`
      URL：`<BASE_URL>/leg/carrier/<uid>/qmt_internal_strategy_<ver>.py`
      （Caddy `handle_path /leg/*` 剥前缀，磁盘不带 leg，所以不需要改 Caddy）
    - manifest：`accounts/<uid>/carrier_manifest.json`，三键（version/sha/url）都指向本账号
    -     运营账号额外留一份旧扁平副本（迁移期：盒子上已发出去的 manifest 仍指旧 URL，
    删早了会 404 一次）；朋友账号**绝不**写扁平面——那是运营账号的命名空间。

    §509：清单写入经同一 helper（_manifest_write_merged_locked，与 publish_manifest_merged
    / Go 回执腿共享 PUBLISH_LOCK），读旧合并、回执段保留，不再是整份覆盖。

    共享 CARRIER_DIR 的跨账号写必须串行：copy 与 manifest 落盘在同一个全局锁里，
    否则两个账号并发发布时，盒子可能在"文件已换、manifest 未换"的窗口拉到半配套。
    """
    os.makedirs(PUB_DIR, exist_ok=True)
    manifest_dir = os.path.join(DATA_DIR, "accounts", ACCOUNT_UID)
    os.makedirs(manifest_dir, exist_ok=True)
    manifest = {
        "strategy_version": ver,
        "strategy_sha256": sha_art,
        # §OWNER-SCOPE-20261112：manifest 直接落到 accounts/<ACCOUNT_UID>/ 且带 uid，
        # 盒子拉取后校验「这批载体参数属于哪个账号」，只允许该账号的柜台回报回写。
        "owner_user_id": ACCOUNT_UID,
        "user_id": ACCOUNT_UID,
        "artifact_url": "%s/leg/carrier/%s/qmt_internal_strategy_%s.py" % (
            BASE_URL, ACCOUNT_UID, ver),
        "updated_at": _bj_now().isoformat(timespec="seconds"),
        "request_state": "pending",
        "mode": "live",
        # §NEWS-GATE（R11）：盘中反转事件存在 ⇒ 盒子盘中拉取班次（QMTF-Carrier-Update-Intraday）
        # 允许在盘中投递+重启（否则盘中班次只记账不动客户端，重启窗口留给反转/收盘后班次）。
        "intraday_priority": bool(intraday_priority),
    }
    plock = open(PUBLISH_LOCK, "a+")
    try:
        fcntl.flock(plock.fileno(), fcntl.LOCK_EX)
        dest = os.path.join(PUB_DIR, "qmt_internal_strategy_%s.py" % ver)
        shutil.copyfile(art_path, dest)
        if ACCOUNT_UID == DEFAULT_ACCOUNT_UID:
            legacy = os.path.join(CARRIER_DIR, "qmt_internal_strategy_%s.py" % ver)
            if os.path.abspath(legacy) != os.path.abspath(dest):
                shutil.copyfile(art_path, legacy)
        # §509：主发布路径同样走"读旧合并"写法——期望段覆盖、回执段保留（与手工合并口同一 helper）。
        _manifest_write_merged_locked(_carrier_manifest_path(ACCOUNT_UID), manifest)
        _opslog("carrier", "carrier_publish uid=%s version=%s hash=%s" % (
            ACCOUNT_UID, ver, str(sha_art)[:16]))
        # §7.5.4：发布成功后才落 carrier_effective_hash（失败保留旧值以便重试）；
        # 同时清掉本次待处理标记（pending hash / direction）。
        if effective_hash is None:
            try:
                effective_hash = carrier_effective_hash_now()
            except Exception as exc:  # noqa: BLE001 - 无 auth 的离线发布测试不阻断
                print("HOTRELOAD_EFFECTIVE_HASH_SKIP %s" % exc.__class__.__name__)
                effective_hash = ""
        _write_carrier_effective_hash(str(effective_hash or ""))
        _clear_carrier_pending_markers(str(effective_hash or ""))
    finally:
        try:
            fcntl.flock(plock.fileno(), fcntl.LOCK_UN)
        except OSError:
            pass
        plock.close()
    return manifest


def _publish_pending_path():
    """A7 两阶段：烘焙阶段的发布意图落在本账号目录，发布阶段才消费。"""
    return os.path.join(DATA_DIR, "accounts", ACCOUNT_UID, "carrier_publish_pending.json")


def publish_pending():
    """只做发布：把 bake-only 留下的意图写到 manifest / 盒子触发链，幂等消费。"""
    path = _publish_pending_path()
    pending = _read_json(path, {}) or {}
    art = pending.get("art_path") or ""
    if not art or not os.path.exists(art):
        die("publish_pending_missing_artifact")
    ver = str(pending.get("version") or "")
    sha_art = str(pending.get("sha") or "")
    if not ver or not sha_art:
        die("publish_pending_bad_shape")
    publish_carrier(art, ver, sha_art, bool(pending.get("intraday")),
                    effective_hash=pending.get("effective_hash"))
    if pending.get("buys") is not None:
        try:
            json.dump(pending["buys"], open(BUY_STATE_PATH, "w", encoding="utf-8"))
        except OSError as exc:
            print("HOTRELOAD_BUY_STATE_FAIL %s" % type(exc).__name__)
    state_sha_write(str(pending.get("state_sha") or ""))
    req = pending.get("side_request") or {}
    if pending.get("reversal") and bool(req) is False:
        ssh_intraday_trigger(ver)
    if req:
        req_id = str(req.get("request_id") or "")
        if req_id:
            _atomic_json(SIDE_POLICY_PENDING, {req_id: ver})
        ok, tail = ssh_intraday_trigger(ver)
        if not ok:
            print("HOTRELOAD_SIDE_POLICY_SSH_FAIL request_id=%s version=%s" % (req_id, ver))
            return 3
        if "intraday_skip" in (tail or ""):
            mark_side_policy_deferred(req_id, ver, req, tail)
    try:
        os.remove(path)
    except OSError:
        pass
    print("HOTRELOAD_GZ_PUBLISHED_PENDING version=%s sha=%s" % (ver, sha_art))
    return 0


def _pregen_retry_backoff_secs():
    """§DAILY-K-BOX：pregen 自动补推退避序列（秒，封顶 3600，env 可调）。"""
    raw = os.environ.get("HOTRELOAD_" "DATARETRY" "_BACKOFF",
                         "120,300,600,1800,3600")
    seq = []
    for part in str(raw).split(","):
        try:
            val = float(part.strip())
        except (TypeError, ValueError):
            continue
        if val > 0:
            seq.append(min(val, 3600.0))
    return seq or [120.0, 300.0, 600.0, 1800.0, 3600.0]


def _main_impl():
    """烘焙发布主流程：快照重建 → 双派生（漂移 ABORT）→ 利空归因/利好池/D1 资讯闸
    烘参 → 版本 bump → 10 闸构建 → 发布产物+manifest → SSH 兜底触发。sha 无变化
    时 NOTHING_TO_DO 幂等空轮；--force 跳过 sha 比对（事故恢复/试点实测用）。"""
    ap = argparse.ArgumentParser()
    ap.add_argument("--force", action="store_true", help="skip sha compare")
    ap.add_argument("--bake-only", action="store_true", help="bake artifact and stage publish intent, do not publish manifest")
    ap.add_argument("--publish-only", action="store_true", help="publish the staged intent from the previous bake-only run")
    ap.add_argument("--urgent-side-policy", action="store_true", help="process 13:00 side-policy request immediately")
    # §URGENT-EDGE 2026-12-04：fan-out 子进程带这个开关。原因不是"省时间"，是**结构性超时**：
    # 下面那两条自动补推（pregen 900s 预算 / sector_map 600s 预算）跑在**本账号的 staging 树**里，
    # 实测 pregen 单跑 277s，而 fan-out 的单账号预算是 300s ⇒ 只要 precalc 当天的行还没到位，
    # 这次加急就**必然**被 FANOUT_ACCOUNT_TIMEOUT 砍掉（12-04 08:32 现场：砍在 300s，
    # 同一时刻 08:35 的 pregen timer 也在跑同一份数据，两边互相拖）。
    # 这两步本来就是**全局一次**的活（`quant-carrier-pregen.timer` 08:35 / `quant-sector-map.timer` 08:20），
    # 而 staging 会把主构建树当天的 precalc / sector_map 一起拷进来 ⇒ 这里跳过不丢数据。
    ap.add_argument("--no-pregen", action="store_true",
                    help="skip the in-bake pregen/sector-map top-ups (fan-out children; owned by their own timers)")
    # §POSITION-LAYER A1-1：本进程服务的账号。值在 import 期已由 `_early_account_uid`
    # 解析过（路径常量都按它拼好了），这里只是为了 argparse 认识这个开关、并在
    # 两处取值不一致时出声——静默取"没传的那一半"会让产物发到别人的命名空间。
    ap.add_argument("--account-uid", dest="account_uid", default=None,
                    help="account this run bakes for (default: env ACCOUNT_UID/ACCOUNT_UID)")
    # §PARAMS-AUDIT 2026-12-11（方案 §2.3.2）：按版本号把历史 params 当本轮输入重放。
    # 缺省只预览、零写盘；--apply 才覆盖**运行态** params 并走正常烘焙+发布。
    ap.add_argument("--rollback-to", dest="rollback_to", default=None,
                    help="replay the params snapshot of this version as this bake's runtime input")
    ap.add_argument("--apply", action="store_true",
                    help="with --rollback-to: actually overwrite runtime params (default: preview only)")
    ap.add_argument("--bake-shared", action="store_true", dest="bake_shared",
                    help="FACAI U: bake the shared layer once (carrier_shared.json) and exit")
    args = ap.parse_args()
    if args.bake_shared:
        if not os.path.isdir(BUILD_DIR):
            die("build_dir_missing:" + BUILD_DIR)
        os.chdir(BUILD_DIR)
        if not args.no_pregen:
            ensure_precalc_ready(_shared_day())
        return bake_shared()
    if args.account_uid and args.account_uid.strip() != ACCOUNT_UID:
        die("account_uid_mismatch:%s!=%s" % (args.account_uid.strip(), ACCOUNT_UID))

    if not os.path.isdir(BUILD_DIR):
        die("build_dir_missing:" + BUILD_DIR)
    os.chdir(BUILD_DIR)
    if args.publish_only:
        return publish_pending()
    # §PARAMS-AUDIT：回滚分支必须排在正常烘焙路径之前（它先改输入、再复用下面的主流程）。
    if args.rollback_to:
        _rc = rollback_to_version(args.rollback_to, bool(args.apply))
        if _rc is not None:
            return _rc

    # §SIDE-POLICY-DEFER 2026-11-27（现场：加急请求整天重烘）：盒子在
    # `intraday_priority=false` 时对盘中投递一律 `intraday_skip_no_priority`（rc=0 但
    # 一个字节都没拉），ACK 永远不来 ⇒ 重试定时器每 30 秒拉一轮、每轮 2 分钟烘焙，
    # 版本号一路涨到 v2063 而盒子一次没收到。已明确跳过且 latch 未变的请求在这里短路，
    # 收盘后（15:40 盒子日常拉取）自然落地；ACK 到达或请求变更即解除。
    #
    # 同一处还挡住第二种空转（13:21 现场）：重试定时器每 30 秒的 `--urgent-side-policy`
    # 在没有请求时也会走完整烘焙（sha 随买点/利好池漂移 ⇒ 每轮都烘、每轮都投，
    # 盒子客户端被反复重启）。加急通道**没有请求就该立即空转退出**，日常轮询归 5 分钟那个 timer。
    if args.urgent_side_policy:
        side_req = _read_json(SIDE_POLICY_REQ, {}) or {}
        if not side_req:
            print("HOTRELOAD_SIDE_POLICY_IDLE reason=no_request")
            return 0
        if side_policy_deferred_ok():
            # 同一份请求被引擎重写（进程重启后 urgentWritten 的内存去重丢失）时，
            # 这里再撤一次 req，否则 PathExists 会让 service 反复触发到启动限流。
            _clear_side_policy_req(str(side_req.get("request_id") or ""))
            return 0

    # §GATEWAY-FILE-SYNC：网关侧脚本进静态发布面（幂等）。放在 sha 比对**之前**——否则
    # "载体没变化"的轮次会 NOTHING_TO_DO 提前退出，网关文件永远同步不出去。
    try:
        publish_gateway_files()
    except Exception as exc:  # noqa: BLE001 - 同步失败不许阻断载体烘焙
        print("HOTRELOAD_GATEWAY_SYNC_FAIL %s" % exc.__class__.__name__)

    if not args.urgent_side_policy and not args.no_pregen:
        # §B 自动补推（2026-11-11 owner 要求）：precalc 缺当日 / 覆盖率<80% ⇒ 自动补跑一次
        # pregen（限频：每小时最多一次，重试时间戳落 precalc_retry_ts），失败不阻断热更
        # （pregen 自带 ntfy 通知与连续失败计数）。
        try:
            # §FACAI-BOX-SIGNALS S3：自动补推走共享入口（主仓构建目录 + --all-accounts），
            # 绝不在账号 staging 里重跑单账号 pregen。
            st_path = os.path.join(MAIN_BUILD_DIR, "qmt_gateway", "precalc_status.json")
            st = {}
            if os.path.exists(st_path):
                with open(st_path, "r", encoding="utf-8") as fh:
                    st = json.load(fh)
            today = _shared_day()
            stale = (st.get("day") != today
                     or int(st.get("coverage") or 0) < 80
                     or bool(str(st.get("reason") or "")))
            retry_ts_path = os.path.join(MAIN_BUILD_DIR, "qmt_gateway", "precalc_retry_ts")
            last_retry = 0.0
            if os.path.exists(retry_ts_path):
                with open(retry_ts_path, "r", encoding="utf-8") as fh:
                    last_retry = float(fh.read().strip() or 0)
            now_ts = time.time()
            _backoff = _pregen_retry_backoff_secs()
            try:
                _fail_n = int(st.get("consec_fail") or 0)
            except (TypeError, ValueError):
                _fail_n = 0
            _wait = _backoff[min(max(_fail_n, 0), len(_backoff) - 1)]
            if stale and now_ts - last_retry >= _wait:
                r = subprocess.run(["python3", "scripts/pregen_carrier_factors_gz.py",
                                    "--all-accounts"],
                                   cwd=MAIN_BUILD_DIR, capture_output=True, text=True, timeout=900)
                os.makedirs(os.path.dirname(retry_ts_path), exist_ok=True)
                with open(retry_ts_path, "w", encoding="utf-8") as fh:
                    fh.write(str(now_ts))
                tail = (r.stdout + r.stderr).strip().splitlines()
                print("HOTRELOAD_DATARETRY rc=%d %s" % (r.returncode, tail[0] if tail else ""))
        except Exception as exc:  # noqa: BLE001 - 补推失败不阻断热更
            print("HOTRELOAD_DATARETRY_FAIL %s" % repr(exc)[:100])

        # §FLOW-SECTOR-JOIN（owner 2026-11-20 裁决 A）：板块逐票连接键当日缺失 ⇒ 补跑一次生产者。
        # 生产者要经盒子中继逐板块取成分（几百次请求、分钟级），所以**限频 30 分钟**且失败不阻断
        # 热更——今天取不到就弃权（blend renormalize 到 大盘+量能），绝不留宿昨天的成分表。
        try:
            _meta, _mapping = load_sector_map()
            if not _mapping:
                _retry_path = os.path.join(MAIN_BUILD_DIR, "qmt_gateway", "sector_map_retry_ts")
                _last = 0.0
                if os.path.exists(_retry_path):
                    try:
                        with open(_retry_path, "r", encoding="utf-8") as fh:
                            _last = float(fh.read().strip() or 0)
                    except (OSError, ValueError):
                        _last = 0.0
                _now = time.time()
                if _now - _last > 1800:
                    r = subprocess.run(["python3", "scripts/pregen_sector_map_gz.py"],
                                       cwd=MAIN_BUILD_DIR, capture_output=True, text=True, timeout=600)
                    os.makedirs(os.path.dirname(_retry_path), exist_ok=True)
                    with open(_retry_path, "w", encoding="utf-8") as fh:
                        fh.write(str(_now))
                    tail = (r.stdout + r.stderr).strip().splitlines()
                    print("HOTRELOAD_SECTOR_MAP rc=%d %s" % (
                        r.returncode, tail[-1] if tail else ""))
        except Exception as exc:  # noqa: BLE001 - 取不到成分表不阻断热更
            print("HOTRELOAD_SECTOR_MAP_FAIL %s" % repr(exc)[:100])

    # §FACAI-BOX-SIGNALS S3：账号子进程只消费共享层产物（缺失/跨日 fail-fast）。
    shared_doc = load_shared_doc()
    shared_day = str(shared_doc.get("shared_day") or "")
    shared_params = shared_doc.get("params") or {}

    qc, rules = load_live()
    wl = _qmt_strategies_of(qc)
    if not wl:
        die("whitelist_empty")
    # §7.5.4：账号级有效输入哈希与 server 侧同式；进 sha 载荷保证哈希变⇒产物必重烘。
    try:
        applied_patterns = load_applied_patterns()
        eff_hash = carrier_effective_hash_from(qc, rules, wl, applied_patterns)
    except Exception as exc:  # noqa: BLE001
        die("effective_hash_failed:%s" % exc.__class__.__name__)
    narrow_pending = _carrier_pending_direction(eff_hash) == "narrow"
    # sha 载荷必须包含当日利空归因（owner 17:35 每半小时一烘的配套）：否则
    # 「归因变了但白名单没变」会被 sha 闸拦成 NOTHING_TO_DO，利空清单永远烘不进载体。
    # §NEWS-GATE 2026-11-12（R12）：真源换为资讯闸快照（负分个股+板块负分+正分 D1 +
    # force_sell + 反转事件）；快照缺失/过期才回退旧 signals 筛选（绝不静默空清单）。
    ng = extract_news_gate()
    if ng is not None:
        bearish = sorted(set(ng["negative"]) | set(ng["sector_negative"]))
        bullish = ng["positive"]
        force_sell = ng["force_sell"]
        reversal_events = ng["reversal_events"]
        print("HOTRELOAD_NEWS_GATE neg=%d sector_neg=%d pos=%d force_sell=%d reversal=%d" % (
            len(ng["negative"]), len(ng["sector_negative"]), len(bullish),
            len(force_sell), len(reversal_events)))
    else:
        bearish = extract_bearish()
        bullish = extract_bullish()
        force_sell = []
        reversal_events = []
        print("HOTRELOAD_NEWS_GATE_FALLBACK signals_filter neg=%d bullish=%d" % (len(bearish), len(bullish)))
    signal_pool = extract_signal_codes()
    # §FACAI-BOX-SIGNALS S3：共享 precalc / 板块连接键摘要一律取共享层（不再重读账号 staging）。
    precalc = shared_params.get("precalc") or {}
    if not isinstance(precalc, dict):
        die("shared_precalc_malformed")
    precalc_meta = shared_doc.get("precalc_meta")
    if not isinstance(precalc_meta, dict):
        precalc_meta = {"day": shared_day, "count": len(precalc)}
    sector_map = shared_params.get("sector_map") or {}
    if not isinstance(sector_map, dict):
        die("shared_sector_map_malformed")
    sector_map_meta = shared_doc.get("sector_map_meta")
    if not isinstance(sector_map_meta, dict):
        sector_map_meta = {"day": shared_day, "count": len(sector_map)}
    # §LIVE-T-20261116：做 T 的首买锚点与宏观读数（外脑烘参，只读，不碰下单）。
    # 在 sha 之前算，确保任一变化都会触发重烘投递——否则盒子上永远拿不到新锚点/新宏观。
    t_anchor_book = bake_t_anchor_book()
    t_macro_local = bake_t_macro()
    t_macro_market = shared_params.get("t_macro_market") or {}
    if not isinstance(t_macro_market, dict):
        die("shared_t_macro_market_malformed")
    # §FACAI-BOX-SIGNALS：t_macro 字段级合并——资金字段取本账号，市场字段以共享层为准。
    t_macro = dict(t_macro_local) if isinstance(t_macro_local, dict) else {}
    for _mk in T_MACRO_MARKET_FIELDS:
        if _mk in t_macro_market:
            t_macro[_mk] = t_macro_market[_mk]
    asset_specs, live_tradable_codes = bake_asset_specs()
    t_bake_digest = hashlib.sha256(json.dumps(
        {"a": t_anchor_book, "m": t_macro, "c": T_SIGNAL_CODES,
         "s": asset_specs, "t": live_tradable_codes}, ensure_ascii=True,
        sort_keys=True).encode()).hexdigest()[:16]
    try:
        with open(os.path.join(BUILD_DIR, "qmt_gateway", "local_executor_params.json"),
                  encoding="utf-8") as _pfh:
            _prev_params_doc = (json.load(_pfh) or {}).get("params") or {}
    except (OSError, ValueError):
        _prev_params_doc = {}
    # §FLOW-SNAPSHOT：账号只消费共享层 flow_snapshot；sha 轮转字段随共享 baked_at 走。
    flow_snapshot = shared_params.get("flow_snapshot")
    if not isinstance(flow_snapshot, dict):
        die("shared_flow_malformed")
    flow_digest = flow_snapshot_digest(flow_snapshot)
    flow_changed = flow_snapshot != (_prev_params_doc.get("flow_snapshot") or {})
    # §SIDE-POLICY：单飞合并归 bake_shared；账号只消费共享产物（不重新 merge/广播）。
    runtime_side_enabled = runtime_side_policy_enabled()
    current_side = _prev_params_doc.get("side_policy") or {}
    _shared_side = shared_params.get("side_policy") or {}
    if not isinstance(_shared_side, dict) or not _shared_side.get("day"):
        die("shared_side_policy_missing")
    side_policy = dict(_shared_side)
    side_policy["enabled"] = runtime_side_enabled
    side_digest = side_policy_digest(side_policy)
    current_side_digest = side_policy_digest(current_side)
    side_changed = side_digest != current_side_digest or bool(current_side.get("enabled")) != runtime_side_enabled
    side_request = _read_json(SIDE_POLICY_REQ, {}) or {}
    if side_request and not runtime_side_enabled:
        try:
            os.remove(SIDE_POLICY_REQ)
        except OSError:
            pass
        side_request = {}
    # §TP-LADDER-20261124：每只持仓的止盈梯子起点。同样在 sha 之前算——新开仓、
    # "已经卖过一半"这两种变化都必须触发重烘，否则载体阶梯停在旧阶段（会把剩下的
    # 一半再卖一次，或永远不卖）。sha 里只放**静态三元组**：峰值每天都在变，把它算进
    # sha 会让每个整点都重烘投递，而一次投递＝客户端一次有序重启。
    # §SECTOR-FACTOR（方案 §5.1 位置 A）：象限表在同一处算一次、用两处——持仓的
    # `tp_plan.trend.sector_state` 与写进 params 的 `sector_state` 必须是**同一份**，
    # 否则会出现"持仓看到 offense、新开仓看到 retreat"。必须在 sha 之前算（位置 B 要用
    # 它的指纹），也必须在这里就把 `sector_states` 建好——放到写参那一步才建会让 B 处 NameError
    # 或（更糟）引用到上一轮遗留的旧变量。
    # §FACAI-BOX-SIGNALS S3：象限整表与连接键只消费共享层（bake_sector_trend 归 bake_shared）。
    # 共享层交出的可能是 {name: state} 也可能旧形态 {name: {"state": state}}，这里统一成前者。
    sector_states = {}
    _raw_states = shared_params.get("sector_state") or {}
    if isinstance(_raw_states, dict):
        for _name, _item in _raw_states.items():
            if isinstance(_item, dict):
                _st = str(_item.get("state") or "")
            else:
                _st = str(_item or "")
            if _st:
                sector_states[str(_name)] = _st
    sector_state_day = str(shared_params.get("sector_state_day") or shared_day)
    sector_state_map = shared_params.get("sector_state_map") or {}
    if not isinstance(sector_state_map, dict):
        die("shared_sector_state_map_malformed")
    sector_trend = {name: {"state": st} for name, st in sector_states.items()}
    _join_hit = sum(1 for _s in sector_state_map.values() if _s in sector_states)
    print("HOTRELOAD_SECTOR_MAP_JOIN mapped=%d boards=%d hit=%d"
          % (len(sector_state_map), len(set(sector_state_map.values())), _join_hit))
    tp_plan = bake_tp_plan(qc, sector_trend)
    tp_digest = tp_plan_digest(tp_plan)
    # §BUCKETS-SHA-20261112：行业/概念桶内容纳入 sha——桶由 pregen 的回填腿维护，
    # 桶变化必须触发重烘投递（否则 params 变了产物不变，盒子上永远拿不到桶）。
    # 注意：本脚本没有 PARAMS_PATH 常量（那是 pregen 的），params 走 BUILD_DIR 相对
    # CWD 的路径（与 331 行 doc2 的读法同一份）。
    try:
        _bp = json.load(open(os.path.join(BUILD_DIR, "qmt_gateway",
                                           "local_executor_params.json"),
                              encoding="utf-8")).get("params") or {}
    except (OSError, ValueError):
        _bp = {}
    # §BUCKETS-MULTITENANT：注入前判据，必须早于 sha / NOTHING_TO_DO。
    # 按"生效值"判定——共享表优先、运行态整体回落；两手都空且池非空就响亮 ABORT。
    _sh_ind, _sh_con = read_global_bucket_maps(BUCKETS_PATH)
    _bp_ind, _bp_con, _bucket_maps = resolve_bucket_maps(_bp, {
        "industry_map": _sh_ind, "concept_map": _sh_con})
    assert_bucket_maps_usable(_bp.get("symbols") or [], _bp_ind, _bp_con)
    # 回执里的 shared 读数必须打**条数**：read_global_bucket_maps 返回的是两张字典，
    # 直接塞进 %d 会在每个账号的每次烘焙上抛 TypeError（方案初稿的坑，实测抓到）。
    print("HOTRELOAD_BUCKETS source=%s industry=%d concept=%d shared=%d/%d" % (
        "shared" if _sh_ind and _sh_con else "runtimeFallback",
        _bp_ind, _bp_con, len(_sh_ind), len(_sh_con)))
    # ---- §5.6 第一步：账号级 sizing 覆盖（早于 sha）----
    # 稀疏语义：账号没写这个键 -> 用**静态 base** 的出厂值。**不能是 `_bp`**——那是上一轮写回
    # 运行态的生效值，拿它当出厂会让账号删键后粘住旧值（开着的永远开着，读面上看不出来）。
    # English: sparse account override falling back to the shipped static base, never the
    # runtime file (which already carries last round's effective value).
    def _base_param(key, fallback):
        try:
            with open(_params_base_path(), encoding="utf-8") as fh:
                return (json.load(fh).get("params") or {}).get(key, fallback)
        except (OSError, ValueError):
            return fallback  # base 缺失=旧部署；按出厂兜底（apply_static_params_base 会打 ABSENT）

    _sizing_acct = ((qc.get("rules") or {}).get("sizing") or {})
    # 出厂兜底＝开（owner 2026-12-09 令开关出厂要开）：base 文件缺这两键时按出厂语义走，
    # 而不是把"旧部署文件里没这个键"读成关——后者会让升级后静默退回弃权。
    _sector_enabled_eff = bool(_sizing_acct["sector_factor_enabled"]) \
        if "sector_factor_enabled" in _sizing_acct else bool(_base_param("sector_factor_enabled", True))
    _sector_amp_eff = float(_sizing_acct["sector_factor_amp"]) \
        if "sector_factor_amp" in _sizing_acct else float(_base_param("sector_factor_amp", 0.30))
    # ---- §VWAP-PULLBACK-REMOTE：入场软回踩 + 让价上限的账号级覆盖（同样早于 sha）----
    # 这两枚是**百分数**（0.6 = 0.6%），与 Go 侧 `entry_pullback_pct` /
    # `entry_pullback_max_gap_pct` 同量纲；载体消费名是 `vwap_pullback_pct` /
    # `vwap_pullback_max_gap_pct`（历史命名，见 local_executor.py），**不做单位换算**。
    # 稀疏语义同上：账号没写 -> 静态 base 出厂值。缺失/非法一律退回 base，绝不猜。
    # 2026-12-15 现网复核：auth.json 的 quant_config_json_v1 值是**顶层** qmt/sizing
    # （Go Config 的 json tag 平铺），而 live_rules_snapshot.json 与旧测试把它包在 rules 下；
    # 两种形态都认，优先 rules.qmt（测试/快照形态），否则回落顶层 qmt（现网真形态）。
    _qmt_acct = ((qc.get("rules") or {}).get("qmt") or qc.get("qmt") or {})

    def _pct_eff(acct, acct_key, base_val):
        try:
            if acct_key in acct:
                return float(acct[acct_key])
            return float(base_val)
        except (TypeError, ValueError):
            try:
                return float(base_val)
            except (TypeError, ValueError):
                return 0.0

    # §VWAP-PULLBACK-REMOTE：max_gap 三态归一必须复刻 Go
    # EffectiveEntryPullbackMaxGapPct()：账号值 0 = 出厂默认 1.0（不是关），
    # 负数 = 显式取消下限护栏（烘焙成载体侧的 0），正数原样。
    def _norm_gap(v):
        v = float(v)
        if v > 0.0:
            return v
        if v < 0.0:
            return 0.0
        return 1.0

    # 账号级键名与 Go JSON 同名（`entry_pullback_*`），基座/产物键名是载体名
    # `vwap_pullback_*`；两者只是名字不同，量纲一致，绝不在这里乘/除 100。
    _vwap_pullback_eff = _pct_eff(_qmt_acct, "entry_pullback_pct",
                                  _base_param("vwap_pullback_pct", 0.6))
    _vwap_pullback_gap_eff = _norm_gap(
        _pct_eff(_qmt_acct, "entry_pullback_max_gap_pct",
                 _base_param("vwap_pullback_max_gap_pct", 1.0)))
    # §FACAI-BOX-SIGNALS C：当日全局利空清单由共享层并集产出；账号只消费。
    risk_list_dynamic = shared_params.get("risk_list_dynamic")
    if not isinstance(risk_list_dynamic, list):
        die("shared_risk_list_malformed")
    risk_list_dynamic_day = str(shared_params.get("risk_list_dynamic_day") or shared_day)
    # §MARKET-SCALE-ACCOUNT-CAP（2026-12-23）：本账号账户风险读数先裁切过滤，
    # 早于 sha/烘焙；失败/过期清掉旧值（缺键弃权），绝不借别的账号或昨日读数。
    account_risk = bake_account_risk(_shared_day())
    if not account_risk:
        try:
            _rp_path = os.path.join(BUILD_DIR, "qmt_gateway",
                                    "local_executor_params.json")
            _rp_doc = _read_json(_rp_path, None)
            if (isinstance(_rp_doc, dict)
                    and isinstance(_rp_doc.get("params"), dict)
                    and "account_risk" in _rp_doc["params"]):
                _rp_doc["params"].pop("account_risk", None)
                _atomic_json(_rp_path, _rp_doc)
        except OSError:
            pass
    account_risk_digest = hashlib.sha256(json.dumps(
        account_risk or {}, ensure_ascii=True, sort_keys=True).encode()).hexdigest()[:16]
    # §BOX-DAILY-BARS 2026-12-30：本账号在双盒日线上传中的分片位（slot/count）。
    _daily_b_box_slot, _daily_b_box_count = daily_bars_box_slot(ACCOUNT_UID)
    payload = json.dumps({"wl": wl, "rules": [r.get("id") for r in rules],
                          "effective_hash": eff_hash,
                          "bearish": bearish, "bullish": bullish,
                          "force_sell": force_sell,
                          "reversal": hashlib.sha256(json.dumps(
                              reversal_events, ensure_ascii=True,
                              sort_keys=True).encode()).hexdigest()[:16],
                          "signal_pool": signal_pool, "precalc": precalc_meta,
                          # §NSHAPE-LIVE-D1（2026-12-26）：D1 内容指纹纳入 sha，
                          # 盘中刷新 news_event* 后强制重烘投递（无变化时摘要稳定）。
                          "d1": d1_digest(precalc),
                          # §FLOW-SECTOR-JOIN：板块连接键的当日指纹纳入 sha——
                          # 成分表申领的板块变了（或首次生成）就必须重烘。
                          "sector_map": sector_map_meta,
                          "buy_codes": sorted(extract_buy_codes()),
                          "t_bake": t_bake_digest,
                          # §TP-LADDER-20261124：阶梯阶段指纹（不含峰值，见上）。
                          "tp_plan": tp_digest,
                          # §MARKET-SCALE-ACCOUNT-CAP：本账号账户风险读数变化必须触发投递。
                          "account_risk": account_risk_digest,
                          # §FLOW-SNAPSHOT：资金流快照（量化后的可比指纹）纳入 sha——
                          # 内容不变时 NOTHING_TO_DO（不重启客户端），变了就必须重烘投递。
                          "flow_snapshot": flow_digest,
                          # §FACAI-BOX-SIGNALS B：每 30 分钟轮转字段，读数相同也出新版本。
                          "flow_baked_at_bucket": int(
                              float((flow_snapshot or {}).get("baked_at") or 0.0)) // 1800,
                          "side_policy": side_digest,
                          "side_policy_enabled": runtime_side_enabled,
                          # §SECTOR-FACTOR：象限整表指纹（状态变了才重烘）+ 开关/幅度生效值
                          # （账号改开关必须重烘，否则 NOTHING_TO_DO 把盒子永远停在旧值）。
                          # 两枚缺任一枚都会在"某一类变化"上被 NOTHING_TO_DO 拦住。
                          "sector_state": hashlib.sha256(json.dumps(
                              sector_states, ensure_ascii=True,
                              sort_keys=True).encode()).hexdigest()[:16],
                          # §GAP-B-20261209：连接键（code -> 板块名）也是载荷的一部分。
                          # 只把 state 算进 sha 不够：成分表把某只票改归到另一个板块
                          # （而那个板块的 state 恰好相同）时，盒子会继续拿着旧的连接键。
                          "sector_state_map": hashlib.sha256(json.dumps(
                              sector_state_map, ensure_ascii=True,
                              sort_keys=True).encode()).hexdigest()[:16],
                          "sector_factor": {"enabled": _sector_enabled_eff,
                                            "amp": _sector_amp_eff},
                          # §VWAP-PULLBACK-SHARED / §MINUTE-K-BOX（2026-12-22 复核）：
                          # 共享运行态曲线与回填清单也是盒子产物的一部分，稳定摘要进 sha，
                          # 否则内容变了会被 NOTHING_TO_DO 拦住、盒子永远停在旧清单。
                          "vwap_pullback_curves": shared_runtime_digest(
                              "vwap_pullback_curves",
                              shared_params.get("vwap_pullback_curves")),
                          "minute_bars_need": shared_runtime_digest(
                              "minute_bars_need",
                              shared_params.get("minute_bars_need")),
                          "daily_bars_need": shared_runtime_digest(
                              "daily_bars_need",
                              shared_params.get("daily_bars_need")),
                          "daily_bars_box": [_daily_b_box_slot, _daily_b_box_count],
                          # §VWAP-PULLBACK-REMOTE：两枚生效值必须进 sha，否则账号改了云端
                          # 配置会被 NOTHING_TO_DO 拦成"没变"，盒子上永远停在旧数。
                          "vwap_pullback": {"pct": _vwap_pullback_eff,
                                            "max_gap_pct": _vwap_pullback_gap_eff},
                          # §PARAMS-STATIC-BASE: a change to a static knob (or to
                          # this base file itself) must re-bake, otherwise the box
                          # keeps running the old number forever.
                          "static_base": static_base_digest(),
                          # §BUCKETS-MULTITENANT：指纹必须取**注入后的生效值**，
                          # 否则共享表换了而账号运行态没变时 NOTHING_TO_DO 会把盒子
                          # 永远停在旧桶表上。
                          "buckets": {"industry": _bp_ind,
                                      "concept": _bp_con,
                                      "digest": hashlib.sha256(json.dumps(
                                          {"i": sorted(_bucket_maps["industry_map"].items())[:4000],
                                           "c": sorted(_bucket_maps["concept_map"].items())[:4000]},
                                          ensure_ascii=True).encode()).hexdigest()[:16]}}, ensure_ascii=True)
    sha = hashlib.sha256(payload.encode()).hexdigest()

    reap_side_policy_requests()
    side_request = _read_json(SIDE_POLICY_REQ, {}) or {}
    if side_request:
        now = _bj_now()
        try:
            hh, mm = [int(x) for x in str(side_request.get("until") or "14:00").split(":")]
            until = now.replace(hour=hh, minute=mm, second=0, microsecond=0)
        except (TypeError, ValueError):
            until = now.replace(hour=14, minute=0, second=0, microsecond=0)
        if (side_request.get("day") != now.strftime("%Y%m%d") or
                until.timestamp() <= now.timestamp()):
            # Expiry is a state transition: failure must be nonzero and leave req intact.
            os.remove(SIDE_POLICY_REQ)
            print("HOTRELOAD_SIDE_POLICY_EXPIRED request_id=%s" % side_request.get("request_id"))
            side_request = {}
    _saved = state_sha_read()
    if not args.force and _saved and _saved == sha:
        if side_request:
            retry = early_retry_side_policy(side_request, _bj_now())
            if retry is not None:
                return 0 if retry else 3
            # Manifest advanced but its artifact does not carry this exact latch.
            # Fall through to the normal bake; never supersede pending on version alone.
        else:
            # 产物已与此有效输入哈希对上：补落 hash 文件/清本次待处理标记（升级或上次落盘失败时可自愈），
            # 不重写 manifest、不重启盒子。
            _write_carrier_effective_hash(eff_hash)
            _clear_carrier_pending_markers(eff_hash)
            print("HOTRELOAD_GZ_NOTHING_TO_DO uid=%s sha=%s" % (ACCOUNT_UID, sha))
            return 0
    print("HOTRELOAD_GZ payload uid=%s sha=%s wl=%d bearish=%d bullish=%d" % (
        ACCOUNT_UID, sha, len(wl), len(bearish), len(bullish)))

    # 0) §PARAMS-STATIC-BASE：先把仓库那份静态真源合进运行态参数文件。
    # 必须在快照/派生/烘焙之前——后面每一步读的都是这份 params。
    apply_static_params_base()

    # 1) 快照重建 + 双派生（漂移各自 ABORT，绝不带病烘参）
    try:
        sel, wl_eff = rebuild_snapshots(qc, rules, wl)
    except ValueError as exc:
        die(str(exc))
    for cmd in (["python3", "scripts/sync_strategy_switches.py", "--write"],
                ["python3", "scripts/sync_live_rules.py", "--write"]):
        r = run(cmd)
        if r.returncode != 0:
            die("sync_failed:" + cmd[1])

    # §WL-SELFCHECK: 产物白名单 = 本账号 auth 白名单 − 战法库里停用的，逐位同序。
    # 12-14 的事故是产物里出现了一份"不属于本账号"的 50 项（与 admin 逐位同序）。
    # 注意别拿裸 wl 比：rebuild_snapshots 已滤掉 enabled:false 的条目，比裸 wl 会天天假红。
    try:
        with open("qmt_gateway/local_executor_params.json", encoding="utf-8") as fh:
            doc = json.load(fh)
    except (OSError, ValueError) as exc:
        # 此刻产物必然已被 rebuild_snapshots 写出；读不到＝链路断了，fail-closed 比静默跳过好。
        die("whitelist_selfcheck_unreadable:%s" % type(exc).__name__)
    got = (doc.get("params") or {}).get("enabled_strategies") or []
    if list(got) != list(wl_eff):
        die("whitelist_selfcheck_mismatch:got=%d_want=%d" % (len(got), len(wl_eff)))
    wl_sha = hashlib.sha256("|".join(str(x) for x in wl_eff).encode("ascii")).hexdigest()[:12]
    print("HOTRELOAD_WL_SELFCHECK n=%d db=%d sha=%s" % (len(got), int("double_bump" in got), wl_sha))
    _warn_identical_whitelists(wl_eff, wl_sha)

    # 2) Q3 利空归因：当日全局并集已在共享层生成（bake_shared），账号不再写
    # risk_list_llm.json / 不再调 gen_carrier_risk_list.py；下方 doc2 消费共享值。

    # 2b) 利好机会池烘参：top-N 高分票进 hot_pool（ASCII 键值，进产物前过 scrub 同规）。
    top = sorted(bullish.items(), key=lambda kv: -kv[1]["score"])[:HOT_POOL_MAX]
    doc2 = json.load(open("qmt_gateway/local_executor_params.json", encoding="utf-8"))
    # §MINUTE-K-BOX（2026-12-22 复核接线）：账号级运行态开关，仅 admin=true/facai=false，
    # 每次烘焙显式落值（不依赖手工改运行态文件；merge_static_params 已按 uid 分面）。
    doc2["params"]["minute_bars_upload_enabled"] = bool(
        minute_bars_upload_enabled_for_account(ACCOUNT_UID))
    doc2["params"]["daily_bars_upload_enabled"] = bool(
        daily_bars_upload_enabled_for_account(ACCOUNT_UID))
    doc2["params"]["daily_bars_box_slot"] = int(_daily_b_box_slot)
    doc2["params"]["daily_bars_box_count"] = int(_daily_b_box_count)
    doc2["params"]["hot_pool"] = {
        "bullish": dict(top),
        "updated_at": _bj_now().isoformat(timespec="seconds"),
    }
    # 2026-11-11 owner 需求：个股监视（信号监视）池扩容——扫描池 = 原自选 ∪ 当日全部信号
    # ∪ 利好池 ∪ scores_fast 评分榜，去重后截断到 SIGNAL_POOL_MAX（2026-11-13 起默认 1000）。
    # 只拓"可看"的票，买入仍过全部 12 闸。QMT 用 get_full_tick 逐票拉取（非订阅），无订阅上限风险。
    #
    # 2026-11-13 owner 裁决（#7 裁决 10 ④ 必带修复）：旧实现 `sorted(pool)[:MAX]` 是
    # **字典序截断**——池只增不减，一旦超上限，000/001/002 开头的老代码被永久钉住，
    # 新信号 / 600xxx / 688xxx 永远进不来。三级优先级截断（「当日信号 > 评分 > 自选」）
    # 的纯函数实现见 assemble_scan_pool（含行为单测），此处只做装配调用。
    doc2["params"]["symbols"] = assemble_scan_pool(
        doc2["params"].get("symbols") or [], signal_pool, bullish,
        extract_score_rank(), SIGNAL_POOL_MAX)
    # §NEWS-GATE（R10）：负分且当日持仓 → params.force_sell_boost（ASCII 键值；每次烘焙
    # **重算覆盖**——该桶语义是"当前持仓的利空票"，清空是正确状态而非数据丢失，与 risk_list
    # 的"空=保旧"并集纪律刻意不同）。ng is None（快照缺失）时不改动该键（保旧）。
    if ng is not None:
        doc2["params"]["force_sell_boost"] = {
            c: {"level": "boost"} for c in force_sell
        }
        doc2["params"]["news_gate"] = {
            "negative": bearish, "updated_at": _bj_now()
            .isoformat(timespec="seconds"),
        }
    # §NEWS-GATE（R5）：资讯因子加权系数（rules_factor 的 NewsEvent 贡献乘子），旋钮经环境变量。
    doc2["params"]["news_weight_boost"] = float(os.environ.get("NEWS_WEIGHT_BOOST", "2.0"))
    # §PRECALC（2026-11-11 owner 拍板）：盘前预计算因子并入 params——载体在缺历史序列的
    # 构建上用 precalc 替代 get_market_data_ex（均线参考/量比基线/近高近低）。S3 起
    # 一律取共享层当日已校验的 precalc，不再从账号 staging 重读。
    if precalc:
        doc2["params"]["precalc"] = precalc
    else:
        doc2["params"].pop("precalc", None)
    # §FLOW-SECTOR-JOIN：板块逐票连接键（code -> 东财板块名）。**不是 industry_map**：
    # 后者是证监会门类，与 sector_delta 的键交集为空（会用成一条恒 0% 的腿）。
    if sector_map:
        doc2["params"]["sector_map"] = sector_map
    else:
        doc2["params"].pop("sector_map", None)
    # §SECTOR-FACTOR（方案 §5.1 改动点 4 / §5.6 第二步）：板块四象限整表（sector -> state）。
    # **只烘 state**（4 个离散值）：rps20/crowd/breadth 是连续动量读数，进了载体就给了
    # "拿它二次打分"的诱因，而那正是本方案要避免的双重计数（§3.5）。
    # 复用位置 A 已建好的 sector_states（sha 用的同一份），不再重建。
    if sector_states:
        doc2["params"]["sector_state"] = sector_states
        doc2["params"]["sector_state_day"] = sector_state_day   # 仅供排障，不进 sha
    else:
        doc2["params"].pop("sector_state", None)      # 宁可弃权，也不留宿昨天的象限
        doc2["params"].pop("sector_state_day", None)
    # §GAP-B-20261209：与 `sector_state` 同源的连接键（code -> 板块名）。没有象限表时
    # 一并丢弃：留着它只会让人以为"连接键在、因子应该能打分"，而 state 侧本来就是空。
    if sector_states and sector_state_map:
        doc2["params"]["sector_state_map"] = sector_state_map
    else:
        doc2["params"].pop("sector_state_map", None)
    # 生效值（账号覆盖全局出厂）在 §5.6 第一步已算好，这里直接写；不要在此再从 _bp 读一遍。
    doc2["params"]["sector_factor_enabled"] = _sector_enabled_eff
    doc2["params"]["sector_factor_amp"] = _sector_amp_eff
    # §VWAP-PULLBACK-REMOTE：与 sha 里那两枚**同一个变量**，保证"算过指纹的值"就是
    # 烘进产物的值。载体名是历史命名 vwap_pullback_*，量与 Go entry_pullback_* 一致。
    doc2["params"]["vwap_pullback_pct"] = _vwap_pullback_eff
    doc2["params"]["vwap_pullback_max_gap_pct"] = _vwap_pullback_gap_eff
    # §LIVE-T-20261116：外脑烘参——做 T 的锚点表 + 宏观读数。沙箱零外部输入，
    # 从柜台读不到 anchor，也没法自算 market_scale，只能靠这里烘进去。
    # 空表/空宏观是安全的：沙箱 t_gate_open 会 fail-closed 停开 T（不会瞎下）。
    doc2["params"]["t_anchor_book"] = t_anchor_book
    doc2["params"]["t_macro"] = t_macro
    # §A6-8/A6-11d：资产规格（含黄金两个子类 T+N）与账号准入集合按账号烘；
    # t_carrier_cap_pct 与云端 t_intraday_cap_pct 各有名字，发布当天值仍是 30 / 50。
    doc2["params"]["asset_specs"] = asset_specs
    doc2["params"]["live_tradable_codes"] = live_tradable_codes
    doc2["params"]["t_carrier_cap_pct"] = float(
        (doc2["params"].get("t_intraday_cap_pct") or 30))
    doc2["params"]["tp_plan"] = tp_plan
    doc2["params"]["t_signal_codes"] = dict(T_SIGNAL_CODES)
    # §MARKET-SCALE-ACCOUNT-CAP：账号级账户风险白名单（缺/过期=不写，盒端弃权）。
    if account_risk:
        doc2["params"]["account_risk"] = account_risk
    else:
        doc2["params"].pop("account_risk", None)
    # §FLOW-SNAPSHOT：写资金流快照（含 baked_at，供载体判 TTL）。没有可用快照时
    # **不写空壳**——跨日的旧键由载体自己按 day 弃权，写一个空 dict 反而会抹掉
    # 昨天那份仍可能被读的证据（跨日弃权已经够了）。
    if isinstance(flow_snapshot, dict) and flow_snapshot.get("day"):
        doc2["params"]["flow_snapshot"] = flow_snapshot
    else:
        doc2["params"].pop("flow_snapshot", None)
    doc2["params"]["side_policy_enabled"] = runtime_side_enabled
    doc2["params"]["side_policy"] = side_policy
    # §FACAI-BOX-SIGNALS C：利空动态清单取共享层当日并集（跨日自动清空）。
    doc2["params"]["risk_list_dynamic"] = list(risk_list_dynamic)
    doc2["params"]["risk_list_dynamic_day"] = risk_list_dynamic_day
    # 市场级共享表注入：与 sector_state_map 同位置同语义，晚于静态合并、早于版本 bump。
    # 注入的是上面 sha 里那一份生效值，保证"算过指纹的字节"就是产物里的字节。
    for _k in GLOBAL_BUCKET_KEYS:
        if _bucket_maps.get(_k):
            doc2["params"][_k] = _bucket_maps[_k]
    # §SELL-OBS-HOTRELOAD / §SELL-OBS-PRE-REFRESH：只在已有真实变更触发的烘焙中顺带
    # 注入同日新鲜快照；缺失/过期先触发 force_report 有界等待，超时照常投递并显式 pop。
    # 快照本身不进 payload/sha，失败/过期/缺失必须显式 pop，防止旧状态复活。
    _snap_refreshed, _snap_wait_sec, _snap_pending = pre_refresh_sell_obs_snapshot(
        doc2["params"])
    _snap_text, _snap_reason, _snap_meta = load_sell_obs_snapshot(doc2["params"])
    if _snap_text:
        doc2["params"]["sell_obs_snapshot"] = _snap_text
        if _snap_refreshed:
            print("HOTRELOAD_SELL_OBS_SNAPSHOT inject=1 day=%s age_sec=%s n=%s refreshed=1 wait_sec=%s" %
                  (_snap_meta.get("day"), _snap_meta.get("age_sec"),
                   _snap_meta.get("n"), _snap_wait_sec))
        else:
            print("HOTRELOAD_SELL_OBS_SNAPSHOT inject=1 day=%s age_sec=%s n=%s" %
                  (_snap_meta.get("day"), _snap_meta.get("age_sec"), _snap_meta.get("n")))
    else:
        doc2["params"].pop("sell_obs_snapshot", None)
        print("HOTRELOAD_SELL_OBS_SNAPSHOT proceed=1 reason=%s pending=%s wait_sec=%s" %
              (_snap_reason, _snap_pending, _snap_wait_sec))
    json.dump(doc2, open("qmt_gateway/local_executor_params.json", "w", encoding="utf-8"),
              ensure_ascii=True, indent=2)

    # §INTRADAY-BUYSIG：本次 buy 集合 vs 上次发布基准的差分 → intraday_priority。
    buys_now = extract_buy_codes()
    try:
        buys_prev = set(json.load(open(BUY_STATE_PATH, encoding="utf-8")))
    except (OSError, ValueError):
        buys_prev = set()
    new_buys = sorted(buys_now - buys_prev)
    print("HOTRELOAD_BUY_DIFF now=%d prev=%d new=%d %s" % (
        len(buys_now), len(buys_prev), len(new_buys), ",".join(new_buys[:12])))

    # §HUANGTAI P1（2026-12-07 §7.3）：持仓票的成本/TP 线/观察窗参数 diff 命中 ⇒
    # intraday_priority=true；manifest `force_intraday=true` 也放行。原有
    # new_buys/reversal/flow/side 四档不变；盒子端 `intraday_skip_no_priority` 闸不放宽。
    try:
        prev_tp_state = _read_json(TP_INTRADAY_STATE, {}) or {}
    except (OSError, ValueError):
        prev_tp_state = {}
    tp_changed, tp_state_now = tp_intraday_changed(
        tp_plan, (doc2.get("params") or {}), prev_tp_state)
    try:
        prev_manifest = _read_json(os.path.join(
            DATA_DIR, "accounts", ACCOUNT_UID, "carrier_manifest.json"), {}) or {}
    except (OSError, ValueError):
        prev_manifest = {}
    force_intraday = bool(isinstance(prev_manifest, dict)
                          and prev_manifest.get("force_intraday"))
    print("HOTRELOAD_TP_DIFF changed=%d force=%d held=%d" % (
        int(tp_changed), int(force_intraday), len((tp_state_now.get("rows") or {}))))

    # 3) 版本号 +1 自动 bump（vNN-YYYYMMDD）。§VER-COLLISION-20261112：out_dir 里
    # 历史产物会按字典序被 sorted()[-1] 错拿（v18>v17 ⇒ 11-12 实锤 pool=600 新产物
    # 被丢、发布的还是旧 v18 文件——AGENTS「11-11 v14/v15/v17 混名事故」的代码位置）。
    # 修复：烘焙前把版本 bump 到「out_dir 里还不存在」的唯一值；发布只取本次版本名。
    params_path = "qmt_gateway/local_executor_params.json"
    # §POSITION-LAYER A1-5（§285 ⑨）：out_dir **共享**（全局唯一版本号），绝不按 uid 分目录。
    # 分目录会让两个账号同一天都产出 v101-20261202.py，发布到共享 CARRIER_DIR 时后写的
    # 覆盖前一个，而前一个账号的 manifest 会指向别人的字节（最隐蔽的串账）。
    out_dir = os.environ.get("CARRIER_OUT_DIR", "/var/lib/quant-trading-v2/carrier_build_out")
    doc = json.load(open(params_path, encoding="utf-8"))
    cur = doc.get("strategy_version") or "v00-19700101"
    # §BAKE-CHAIN 2026-11-27：只存版本串用于失败回滚；不能把整份 doc 留着回写——
    # :1820 的 doc2 已经把静态旋钮烘进这份文件，整份回滚会把烘参一起撤掉。
    orig_ver = cur
    ver, reservation = allocate_version(out_dir, cur,
                                       _shared_day())
    doc["strategy_version"] = ver
    json.dump(doc, open(params_path, "w", encoding="utf-8"), ensure_ascii=True, indent=2)

    # 4) 烘（9 闸）。--out-dir 必须在仓库外（构建器有 out_dir_inside_repository 守卫）。
    r = run(["python3", "scripts/build_local_executor.py", "--target", "sandbox",
             "--out-dir", out_dir])
    if r.returncode != 0:
        # 构建失败：把本轮 bump 的版本号撤回，下一轮重试仍用同一个版本号。
        release_version(reservation)
        restore_params_version(orig_ver, params_path)
        die("bake_failed2 version=%s" % ver)
    arts = [f for f in os.listdir(out_dir) if f.startswith("qmt_internal_strategy_")]
    if not arts:
        # §BAKE-CHAIN 2026-11-27：这条出口也在版本 bump 之后，必须同样撤版本号。
        release_version(reservation)
        restore_params_version(orig_ver, params_path)
        die("artifact_missing")
    # §PUBLISH-EXACT-20261119：必须按**本次版本名**取产物，绝不按字典序兜底。
    # 现场：v99 之后版本涨到 v104，`sorted(arts)[-1]` 因为 '9' > '1' 又拿回 v99，
    # 于是 "PUBLISHED version=v104" 落下的字节其实是旧的 buggy v99（sha 与 v99 逐字节相同），
    # 盒子就算拉到也还是坏的那份——11-12 只修了「版本名不撞车」，取文件这一半没修。
    # English: pick THIS round's version by exact filename; lexical sort silently republishes
    # the older buggy artifact once the counter crosses v99 -> v100.
    art_path = os.path.join(out_dir, "qmt_internal_strategy_%s.py" % ver)
    if not os.path.exists(art_path):
        # 产物名与本次版本对不上：同样要撤版本号，否则下一轮又推进一格。
        release_version(reservation)
        restore_params_version(orig_ver, params_path)
        die("artifact_version_not_baked version=%s" % ver)
    sha_art = hashlib.sha256(open(art_path, "rb").read()).hexdigest()
    # 产物已在盘上 ⇒ 这个号从此由"文件存在"守住，占位件可以撤（不撤也无害，但会留垃圾）。
    release_version(reservation)

    # §PARAMS-AUDIT（2026-12-11）：产物确认成功后才落 params 快照 + 逐键 diff。
    # 基线取「上一成功版本」的快照 `.params/<orig_ver>.json`；缺失（首版/老部署）按空
    # 基线处理并如实打印 baseline=absent——绝不拿 carrier_build_out 的产物反推 params。
    # 三个失败出口都在上面 return 了，走不到这里 ⇒ 失败轮永远不会推进快照基线。
    try:
        with open(_params_snap_path(out_dir, orig_ver), "r", encoding="utf-8") as fh:
            _old_params = (json.load(fh).get("params") or {})
        _baseline_state = "snapshot"
    except (OSError, ValueError):
        _old_params = {}
        _baseline_state = "absent"
    _new_params = doc.get("params") or {}
    _pdiff, _pdiff_path = write_params_diff(
        out_dir, orig_ver, ver, _shared_day(),
        _old_params, _new_params)
    write_params_snapshot(out_dir, ver, _new_params)
    print("HOTRELOAD_PARAMS_DIFF version=%s changed=%d added=%d removed=%d baseline=%s path=%s" % (
        ver, len(_pdiff["changed"]), len(_pdiff["added"]), len(_pdiff["removed"]),
        _baseline_state, _pdiff_path))
    # §PARAMS-AUDIT 保留策略：修剪到最近 PARAMS_SNAPSHOT_KEEP 版并打出占用读数。
    # 放在**快照写成功之后**：本轮这版必然在保留集合里（它是最大的 (day, n)），不会被自己删掉。
    # 失败只影响这行读数，绝不影响烘焙（纯运维卫生腿）。
    _pruned, _kept, _freed = prune_params_snapshots(out_dir)
    print("HOTRELOAD_PARAMS_SNAPSHOT keep=%d versions=%d pruned=%d freed_bytes=%d"
          % (PARAMS_SNAPSHOT_KEEP, _kept, _pruned, _freed))

    # 5) 本地发布：产物 + manifest（与 publish_carrier.sh 的三值同源语义一致）
    if args.bake_only:
        _atomic_json(_publish_pending_path(), {
            "version": ver, "sha": sha_art, "art_path": art_path,
            "state_sha": sha, "buys": sorted(buys_now),
            "effective_hash": eff_hash,
            "intraday": bool(reversal_events) or bool(new_buys)
            or bool(flow_changed) or bool(side_changed)
            or bool(tp_changed) or bool(force_intraday) or narrow_pending,
            "reversal": bool(reversal_events), "side_request": side_request,
        })
        print("HOTRELOAD_GZ_BAKED_ONLY version=%s sha=%s pending=%s" % (
            ver, sha_art, _publish_pending_path()))
        return 0
    publish_carrier(art_path, ver, sha_art,
                    bool(reversal_events) or bool(new_buys)
                    or bool(flow_changed) or bool(side_changed)
                    or bool(tp_changed) or bool(force_intraday) or narrow_pending,
                    effective_hash=eff_hash)
    # 发布成功才推进持仓参数快照（bake-only / 失败轮不推进，下一轮仍能识别 diff）。
    try:
        _atomic_json(TP_INTRADAY_STATE, tp_state_now)
    except OSError as exc:
        print("HOTRELOAD_TP_STATE_FAIL %s" % type(exc).__name__)
    # §INTRADAY-BUYSIG：发布腿才推进 buy 信号基准（NOTHING_TO_DO 轮绝不写，
    # 否则新信号被一次空轮消费、永远到不了盘中班次）。
    try:
        json.dump(sorted(buys_now), open(BUY_STATE_PATH, "w", encoding="utf-8"))
    except OSError as exc:
        print("HOTRELOAD_BUY_STATE_FAIL %s" % type(exc).__name__)

    # §POSITION-LAYER A1-2：按账号原子写发布指纹（崩在中途只会留下 .tmp，
    # 下一轮重读旧值，不会读到半截 sha 而误判 NOTHING_TO_DO）。
    state_sha_write(sha)
    # §NEWS-GATE（R11）：盘中反转发布 → SSH 兜底立即触发盒子盘中拉取。
    if reversal_events:
        ssh_intraday_trigger(ver)
    # §SIDE-POLICY：13:00 加急发布绑定 request_id→version，并立即拉盒子；失败保留 req 重试。
    if side_request:
        req_id = str(side_request.get("request_id") or "")
        if req_id:
            # §SIDE-POLICY-PENDING 2026-11-26 (plan 19.7 item 1): one key only.
            _atomic_json(SIDE_POLICY_PENDING, {req_id: ver})
        ok, tail = ssh_intraday_trigger(ver)
        if not ok:
            print("HOTRELOAD_SIDE_POLICY_SSH_FAIL request_id=%s version=%s" % (req_id, ver))
            return 3
        # §SIDE-POLICY-DEFER：跳过 ≠ 送达。记下这一版，重试轮不再重烘。
        if "intraday_skip" in (tail or ""):
            mark_side_policy_deferred(req_id, ver, side_request, tail)
    # §CLUSTER-BARSTORE R12：发布成功后顺手刷一次 live.db 的持仓票日线（变化才写）。
    sync_live_daily()
    print("HOTRELOAD_GZ_PUBLISHED version=%s sha=%s wl=%d bearish=%d bullish=%d pool=%d new_buys=%d" % (
        ver, sha_art, len(wl), len(bearish), len(top), len(doc2["params"].get("symbols") or []),
        len(new_buys)))
    return 0


def sync_live_daily():
    """把**当前持仓票**最近 60 日的 daily 行从 trading.db 灌进 live.db（§CLUSTER-BARSTORE R12）。

    为什么需要：live.db 从建库起 daily 表就是空的（只迁 real_*），簇帽的 60 日收益序列
    真源在 trading.db。读面已改成 trading.db 优先，这份副本是**兜底**（trading.db 不可读时
    簇帽不至于整条帽失效）。只灌持仓票：灌全池等于把 live.db 撑成第二个 800 万行库。

    触发（owner 裁决）：日切后全量刷一次；持仓集合变化（新开仓/清仓）立即刷这批——
    本函数按 (day, sorted codes) 存状态，调用方每轮调一次，只有变化才真写。
    失败只打印一行，绝不阻塞烘焙。
    """
    import sqlite3
    live = "/var/lib/quant-trading-v2/live.db"
    trading = "/var/lib/quant-trading-v2/trading.db"
    state_path = os.path.join(DATA_DIR, "live_daily_sync.json")
    if not (os.path.exists(live) and os.path.exists(trading)):
        return
    try:
        ro = sqlite3.connect("file:%s?mode=ro" % live, uri=True, timeout=5)
        codes = [r[0] for r in ro.execute(
            "SELECT ts_code FROM real_positions WHERE qty > 0 ORDER BY ts_code")]
        ro.close()
    except Exception as exc:  # noqa: BLE001 - 兜底腿不许把烘焙带走
        print("LIVE_DAILY_SYNC_SKIP reason=read_positions:%s" % type(exc).__name__)
        return
    if not codes:
        return
    today = _shared_day()
    state = _read_json(state_path, {}) or {}
    if state.get("day") == today and state.get("codes") == codes:
        return
    try:
        src = sqlite3.connect("file:%s?mode=ro" % trading, uri=True, timeout=10)
        dst = sqlite3.connect(live, timeout=10)
        total = 0
        for code in codes:
            rows = src.execute(
                "SELECT trade_date, COALESCE(open,0), COALESCE(high,0), COALESCE(low,0),"
                " COALESCE(close,0), COALESCE(vol,0), COALESCE(amount,0)"
                " FROM daily WHERE ts_code=? ORDER BY trade_date DESC LIMIT 60", (code,)).fetchall()
            for r in rows:
                dst.execute(
                    "INSERT OR REPLACE INTO daily(ts_code,trade_date,open,high,low,close,vol,amount)"
                    " VALUES(?,?,?,?,?,?,?,?)", (code,) + tuple(r))
                total += 1
        dst.commit()
        dst.close(); src.close()
        _atomic_json(state_path, {"day": today, "codes": codes})
        print("LIVE_DAILY_SYNC_OK codes=%d rows=%d" % (len(codes), total))
    except Exception as exc:  # noqa: BLE001 - 写失败只告警（读面本来就有 trading.db 兜底）
        print("LIVE_DAILY_SYNC_FAIL codes=%d err=%s" % (len(codes), type(exc).__name__))


def main():
    os.makedirs(DATA_DIR, exist_ok=True)
    # §HUANGTAI §3.6（owner 裁决 #7）：没有分配过盒子 key 的账号不烘焙、不下发。
    # 判据与扇出/上行同一份（accounts/<uid>/box_key.json）；兼容期没有该文件即未分配。
    if not box_key_allocated(ACCOUNT_UID, DATA_DIR):
        print("HOTRELOAD_GZ_NO_BOX_KEY uid=%s" % ACCOUNT_UID)
        return 0
    if os.environ.get("CARRIER_ACCOUNT_LOCK_HELD") == "1":
        return _main_impl()
    lock = open(HOTRELOAD_LOCK, "a+")
    try:
        try:
            fcntl.flock(lock.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            print("HOTRELOAD_GZ_LOCK_BUSY path=%s" % HOTRELOAD_LOCK)
            return 75
        return _main_impl()
    finally:
        try:
            fcntl.flock(lock.fileno(), fcntl.LOCK_UN)
        except OSError:
            pass
        lock.close()


if __name__ == "__main__":
    sys.exit(main())
