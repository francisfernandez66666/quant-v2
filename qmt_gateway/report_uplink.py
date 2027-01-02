# -*- coding: utf-8 -*-
"""qmt_gateway.report_uplink — 盒子本地普通 Python 进程的上行客户端（§EXT-BRAIN：回报由本地进程自己 POST）。
为什么存在（docs/PLAN_EXTERNAL_BRAIN_IMPL_20261103.md §2.3、IMPL_QMT_INTERNAL_LOOP_20261103 §4.1/§5.1）：
  券商 2026-11-05 起关闭 QMT 内置策略的一切文件读写与网络连接，文件桥
  （bridge_cmd.json / bridge_report.jsonl）整条退役；柜台读数改由客户端**导出文件**提供
  （broker_reads.py 的只读解析腿），而"导出解析完 → 决策机知道"这最后一跳必须有人把它
  推出去。本模块就是那一跳：一个**普通进程**（不是 QMT 沙箱策略），只走标准库
  urllib，把 positions/account/order/heartbeat 四类事件 POST 到既有的公网 HTTPS
  `POST /api/qmt/report`，归属仍按"这把钥匙属于谁"判定（§安全 T1：回报体 user_id 只是声明，
  首尔侧以 token 解析出的账号为准）。
与 handler.py 的分工（边界，别混）：
  * handler.py 是 QMT xtquant 回调时代的产物（11-05 后随网关交易链一起退役），本模块不依赖它、
    也不改它——两条链共用**同一份信封契约** qmt_gateway/contract/report_fields.json。
  * 本模块只上行读数与版本，**不下单、不撤单、不碰任何账本**（纯观测腿，§OBS-GUARD 同取向）。
四条硬规则（每条都有用例，tests/test_report_uplink.py）：
  1. **钥匙只在内存里**：从 config.xt.json 读（legacy `token` 或 `account_tokens[]`，
     `report_token` 优先），绝不打印、绝不进异常消息、绝不落进任何快照/状态文件。
     （§TOKEN-PERAACCT / B-N2：明文出机器是唯一不能犯的错。）
  2. **missing ≠ empty**：导出文件不存在 ⇒ 该类**一个事件都不发**并把原因记进本地状态；
     文件在而零行才允许发空快照（Go 侧还有市值/本地持仓两道守卫）。把"没取到"发成"空仓"
     会把账户在对账账本里抹平——§MANUAL-SYNC 三条安全边界的抄法（broker_reads 边界 2 同源）。
  3. **只有 2xx 才推进基线**（§FIX-20261028-F02）：发送失败绝不写"已报"哈希账；
     瞬态失败进有界重试队列（超限丢最旧并计数），永久 4xx 进死信账（毒丸不许卡队首，§P1-8）。
  4. **幂等/去重**：同内容哈希只发一次；order 事件继续携带 order_id/signal_id、
     持仓行携带 ts_code——下游唯一键（trade_id/signal_id/order_id）语义一字不动。
心跳（heartbeat）带什么：
  * `strategy_version`：从**已安装的内置策略文件**（config 键 uplink_strategy_file）里按正则
    读出的 STRATEGY_VERSION 常量——不 import、不 exec（那是别人机器上的构建产物，读它
    不等于运行它）；
  * `reason`：结构化 ASCII 键值串，带执行器自身版本 + 文件指纹（SHA256 前 12 位）与
    本模块自身的版本/指纹。Go 侧 leg_status 据此回答"我装的构建是不是正在跑的那份"。
    为什么挤在 reason 里：信封契约只允许**一枚**新字段（strategy_version），
    reason 在 heartbeat 分支 Go 不消费、不会误进任何账。
English: box-local ordinary-Python uplink client. Reads counter readings through broker_reads
(read-only export parsers), posts positions/account/order/heartbeat events to the existing
public-HTTPS POST /api/qmt/report with the box's own key from config.xt.json, never prints the
key, never sends anything for a missing export file (missing != empty), only advances the dedupe
baseline on a 2xx, and stamps the installed built-in strategy version plus the executor's own
version+fingerprint on the heartbeat so the decision brain can answer "is the build I installed
the build that is running?".
"""
import ast
import hashlib
import json
import logging
import math
import os
import re
import sqlite3
import subprocess
import sys
import time
from collections import deque
from datetime import datetime, timedelta, timezone
import broker_reads; import protective_diag_uplink as _pdu; LOG = logging.getLogger("qmt_gateway.report_uplink")
# 本模块自身版本（进心跳 reason，与执行器版本分开——排查时要知道断的是哪一段）。 §ORDER-STAMP（2026-12-16）：日期/委托量修复批升级到 v02；push 后 leg_status 的 uplink_version 必须变化，这是"改过的上行腿真的到达盒子"的唯一到达证明。
UPLINK_VERSION = "uplink-v03-20261223"
# 北京时间轴（回报时间串一律 +08:00，与 handler._now_cn / Go cntime 同源，不自造第三种）。
_BJ = timezone(timedelta(hours=8))
# 与 handler.py 的 §P1-8 同一口径：这些 4xx 是瞬态（钥匙轮换/限流/超时），可以重试； 其余 4xx 是永久拒绝，重发一万次也是 400——毒丸必须进死信账，不许卡住后续读数。
RETRYABLE_4XX = frozenset({401, 403, 408, 425, 429})
# 重试队列深度上限（有界，防"决策机整 weekend 不可达"把内存吃穿）。
DEFAULT_QUEUE_MAX = 500
# 已发内容哈希账的保留条数（滚动裁剪；只影响"本机别重复发"，服务端唯一键仍是最终裁判）。
DEFAULT_SENT_KEEP = 2000
# 跳过原因清单的保留条数（missing≠empty 的"记因为什么没发"就落在这里）。
DEFAULT_SKIP_KEEP = 50
# §UPLINK-SINGLE-WALK（2026-11-23）：导出候选按文件名日期剪枝的天数。 2 = 今天 + 昨天：跨零点前后的那一轮仍能读到昨天的收盘导出，而三天前的每分钟导出 （D:\qmt 实测 15.5 万个文件）连 stat 都不做。缺省写在模块常量里，配置可覆盖。
DEFAULT_EXPORT_MAX_AGE_DAYS = 2
# §UPLINK-LATEST-ONLY（2026-12-24）：每个导出目录、每类读数只保留最新 N 份候选； 3 份覆盖 HGT/SGT 空壳与 Stock 真账户，且给写锁瞬时失败留同目录回退。
DEFAULT_EXPORT_CANDIDATES_PER_KIND = 3
# §UPLINK-NOISE（2026-11-23）：diagnostic 必须进"同内容只发一次"这条判据。 运行时**所有事件类型都走去重**（见 run_once 的 seen 分支）——按类型分叉会让新类型默认 逃过去重，那正是这枚噪音的成因；diagnostic 的内容按 (kind, reason) 集合收敛（_event_hash）， 所以状态不变就只发一次。 force（云端手动刷新）只放宽这三类；diagnostic 永远走去重，不被 force 重放。
FORCE_REPOST_TYPES = ("positions", "account", "order")
# §UPLINK-CADENCE（2026-11-23）：单轮互斥锁。计划任务用 IgnoreNew 静默拒绝重叠轮次 （0x800710E0，日志里完全无痕），锁文件把"这一轮没跑"变成看得见的一行。
UPLINK_LOCK_NAME = ".uplink.lock"
# §CARRIER-SHADOW 单事件行数：必须**严格小于** Go 侧 carrierShadowMaxRows(500)—— 那一侧超上限是整条 400（毒丸进死信），宁可在这里多切一刀，也不要让一天的判定全丢。
DEFAULT_SHADOW_BATCH_ROWS = 200
# §HUANGTAI P3/P4（2026-12-07）：影子账恢复模式与 10s 观测事件。 reconstruct = 从 broker 导出 + 已烘 tp_plan/PARAMS 重建判定证据（不写载体文件、不发空批次）； legacy_sqlite = 旧路径，只读执行器账本的 shadow_decisions 表（保留兜底，不清算历史证据）。 默认 reconstruct：现网事故日 journal_missing 5190 次、云端 0 行，旧路径已经证明会失明。
SHADOW_MODE_RECONSTRUCT = "reconstruct"; SHADOW_MODE_LEGACY = "legacy_sqlite"
# T10/T8 共用类型白名单；T8 仍发全量（含 fills，fills 仍走 T8 的唯一口径不变）。
HOT_TYPES = ("holdings_watch", "carrier_shadow", "sell_obs_snapshot", "minute_bars", "daily_bars")
# SELL-OBS-HOTRELOAD（2026-12-18）：只扫日志尾部有界窗口，cursor 单独落盘， 绝不放进 uplink_state.json（既有状态契约测试逐键钉死）。
SELL_OBS_SNAPSHOT_TYPE = "sell_obs_snapshot"; SELL_OBS_SNAP_MARK = "SELL_OBS_SNAP "
SELL_OBS_TAIL_WINDOW = 256 * 1024; SELL_OBS_CURSOR_NAME = "sell_obs_log_state.json"
# SELL-OBS-SNAPFIX 2026-12-30: long snapshots arrive as contiguous SOBF fragment lines (<=112 chars each);
# reassemble complete groups back into one logical SELL_OBS_SNAP line (legacy single lines still accepted).
SELL_OBS_FRAG_MARK = "SOBF "
SELL_OBS_FRAG_MAX_DATA = 72
SELL_OBS_FRAG_CORRUPT_MAX_DATA = 104
SELL_OBS_FRAG_MAX_CHUNKS = 64
SELL_OBS_SNAP_MAX_CHARS = 4096
_SOBF_INSERTED_TOKEN_RE = re.compile(r"\d{13}\|")


def _sell_obs_marker_day_at(line):
    """校验 SELL_OBS_SNAP 逻辑行结构并提取 (day, at)（字段数须等于 n，拒绝 ok=0）。"""
    if not (line.startswith("SELL_OBS_SNAP v=1 ") or line.startswith("SELL_OBS_SNAP v=2 ")):
        return None
    tokens = line.split(" ")
    if len(tokens) < 5:
        return None
    if not (tokens[2].startswith("day=") and len(tokens[2]) == 12
            and tokens[2][4:].isdigit()):
        return None
    day = tokens[2][4:]
    if not tokens[3].startswith("at=") or not tokens[3][3:].isdigit():
        return None
    at = tokens[3][3:]
    if not tokens[4].startswith("n=") or not tokens[4][2:].isdigit():
        return None
    n = int(tokens[4][2:])
    fields = tokens[5:]
    if fields and fields[-1].startswith("more="):
        more_raw = fields[-1][5:]
        if not more_raw or not more_raw.isdigit() or int(more_raw) <= 0:
            return None
        fields = fields[:-1]
    if len(fields) != n:
        return None
    if "ok=0" in tokens or (n > 0 and any(t.startswith("ok=") for t in fields)):
        return None
    return day, at


def _repair_sobf_body(parts, ident):
    """Best-effort repair of QMT-injected 13-digit + '|' tokens in SOBF chunks.
    QMT's logger occasionally inserts an epoch-ms token into one fragment
    (observed as +14 chars in chunk 2). Only return a repaired body when
    every chunk satisfies the fragment size contract and sha256[:8] matches
    the emitted ident; any other corruption drops the group fail-closed. 中文：仅在所有分片满足长度契约且 sha256[:8] 与 ident 匹配时返回修复体。
    """
    if not isinstance(parts, list) or len(parts) < 2:
        return None
    n = len(parts)
    choices, changed = [], []
    for idx, data in enumerate(parts):
        if not isinstance(data, str):
            return None
        if len(data) <= SELL_OBS_FRAG_MAX_DATA:
            if idx < n - 1 and len(data) != SELL_OBS_FRAG_MAX_DATA:
                return None
            continue
        options = []
        for match in _SOBF_INSERTED_TOKEN_RE.finditer(data):
            cand = data[:match.start()] + data[match.end():]
            if idx < n - 1:
                if len(cand) != SELL_OBS_FRAG_MAX_DATA:
                    continue
            elif len(cand) > SELL_OBS_FRAG_MAX_DATA:
                continue
            if all(0x20 <= ord(ch) <= 0x7e for ch in cand):
                options.append(cand)
        if not options:
            return None
        choices.append((idx, options[:8]))
        changed.append(idx)
    if not changed:
        return None
    attempts = [0]
    def _walk(pos, current):
        if attempts[0] >= 64:
            return None
        if pos == len(choices):
            attempts[0] += 1
            body = "".join(current)
            if len(body) > SELL_OBS_SNAP_MAX_CHARS:
                return None
            if hashlib.sha256(body.encode("ascii")).hexdigest()[:8] != ident:
                return None
            return body
        idx, options = choices[pos]
        saved = current[idx]
        for opt in options:
            current[idx] = opt
            found = _walk(pos + 1, current)
            if found is not None:
                return found
            current[idx] = saved
        return None
    return _walk(0, list(parts))
# RULE-SHADOW-HITS-CLOUD (2026-12-27): observation-only hourly shadow hit summary. Independent cursor file; never added to HOT_TYPES/FORCE_REPOST_TYPES.
RULE_SHADOW_HITS_TYPE = "rule_shadow_hits"; RULE_SHADOW_HITS_MARK = "RULE_SHADOW_HITS "
RULE_SHADOW_HITS_TAIL_WINDOW = 256 * 1024
RULE_SHADOW_HITS_CURSOR_NAME = "rule_shadow_hits_log_state.json"; RULE_SHADOW_HITS_MAX_CHARS = 2048
# PROTECTIVE-WATERLINE 2026-12-29: cursor-only diagnostics, no outbox.
PROTECTIVE_DIAG_TYPE = "protective_diag"
PROTECTIVE_DIAG_MARKERS = ("PROTECTIVE_COST v=1 ", "PROTECTIVE_WATERLINE v=1 ", "PROTECTIVE_FRESH_CHECK v=1 ")
PROTECTIVE_DIAG_TAIL_WINDOW = 256 * 1024
PROTECTIVE_DIAG_CURSOR_NAME = "protective_diag_log_state.json"
PROTECTIVE_DIAG_MAX_ROWS = 32; PROTECTIVE_DIAG_MAX_BYTES = 8192
# SIGNAL-HEAT (2026-12-31): cursor-only read-model lines (never touches ledger/outbox).
SIGNAL_HEAT_TYPE = "signal_heat"; SIGNAL_HEAT_MARK = "SIGNAL_HEAT v=1 "
SIGNAL_HEAT_TAIL_WINDOW = 256 * 1024
SIGNAL_HEAT_CURSOR_NAME = "signal_heat_log_state.json"
SIGNAL_HEAT_MAX_ROWS = 32; SIGNAL_HEAT_MAX_BYTES = 8192; SIGNAL_HEAT_MAX_CHARS = 512
# MINUTE-K-BOX (2026-12-22): admin-box 1m->5m upload events. Independent cursor and outbox files; never mixed into uplink_state.json / sell_obs cursor.
MINUTE_BARS_TYPE = "minute_bars"; MINUTE_BARS_MARK = "MINUTE_BARS "
MINUTE_BARS_TAIL_WINDOW = 256 * 1024; MINUTE_BARS_CURSOR_NAME = "minute_bars_log_state.json"
MINUTE_BARS_OUTBOX_NAME = "minute_bars_outbox.json"; MINUTE_BARS_MAX_EVENT_BYTES = 48 * 1024
MINUTE_BARS_MAX_EVENTS_PER_RUN = 8; MINUTE_BARS_MAX_ROWS_PER_EVENT = 64
MINUTE_BARS_MAX_BARS_PER_EVENT = 3072; MINUTE_BARS_OUTBOX_MAX = 64
# DAILY-BARS-BOX (2026-12-28): admin-box daily K upload events. Independent cursor/outbox; never mixed into uplink_state.json or minute_bars state.
DAILY_BARS_TYPE = "daily_bars"; DAILY_BARS_MARK = "DAILY_BARS "
DAILY_BARS_TAIL_WINDOW = 256 * 1024; DAILY_BARS_CURSOR_NAME = "daily_bars_log_state.json"
DAILY_BARS_OUTBOX_NAME = "daily_bars_outbox.json"; DAILY_BARS_MAX_EVENT_BYTES = 48 * 1024
DAILY_BARS_MAX_EVENTS_PER_RUN = 8; DAILY_BARS_MAX_ROWS_PER_EVENT = 256
DAILY_BARS_OUTBOX_MAX = 64; DAILY_BARS_MAX_DAYS_PER_LINE = 16
# DAILY-BARS-REPAIR 2026-12-30: QMT's logger occasionally duplicates a 14-byte
# fragment inside a DAILY_BARS line (observed in header tokens and data rows).
DAILY_BARS_DUP_REPAIR_LEN = 14
# 观测价的来源词（缺价不许编造：没有 fill/quote 就不发这条）。
WATCH_PRICE_FILL = "fill"; WATCH_PRICE_CLOUD = "cloud_quote"; WATCH_PRICE_MISSING = "missing"
# STRATEGY_VERSION 常量的读取姿势：按行正则，不 import 目标文件（构建产物可能在别人机器上， 读它不等于运行它；而且 import 会执行顶层代码，那是沙箱外都不该有的动作）。
_VERSION_PAT = re.compile(r'^STRATEGY_VERSION\s*=\s*"([^"]+)"', re.MULTILINE)
# 裸 6 位码 → 交易所后缀（首位数字判市场；与 Go 个股侧同一族规则，指数不在本模块射程内）。
_CODE_PAT = re.compile(r"^(\d{6})$")
_SUFFIX_PAT = re.compile(r"^(\d{6})\.(SH|SZ|BJ)$", re.IGNORECASE)
_PREFIX_PAT = re.compile(r"^(SH|SZ|BJ)\.?(\d{6})$", re.IGNORECASE)
def _iso_beijing(ts):
    """epoch 秒 → RFC3339 北京时刻串（Go 侧 qmtReportFreshness 按 RFC3339 解析 data_ts）。"""
    return datetime.fromtimestamp(ts, _BJ).isoformat()
def normalize_code(raw):
    """导出里的证券代码归一成 6 位数字+.SH/.SZ/.BJ（Go 校验 real_positions 的 ts_code 形态）。
    三种现实形态都认：`600519.SH`、`600519`、`SH600519`。另外必须兜一种**测试抓出来的形状**：
    broker_reads._coerce 会把纯数字单元格转 int，`000001` 被压成 `1`——补齐 6 位是唯一的
    无损还原方式（深市 0 开头代码占近半壁江山，不兜这一下会被整类丢行）。; 认不出的形态返回空串——调用方**丢行并计数**，绝不猜交易所（猜错一个后缀，沪市的票会被
    整行拒收还是落到深市账上，两种都是错账；000001 这种沪指数/深个股同码的老坑; AGENTS §BUG-INDEX 记过）。
    """
    # 数字单元格被 _coerce 收成 int（前导零丢失）：先按 6 位零填充还原，再走文本形态判定。
    if isinstance(raw, int) or (isinstance(raw, str) and raw.isdigit()):
        raw = "%06d" % int(str(raw))
    s = str(raw or "").strip().upper()
    if not s:
        return ""
    m = _SUFFIX_PAT.match(s)
    if m:
        return "%s.%s" % (m.group(1), m.group(2))
    m = _PREFIX_PAT.match(s)
    if m:
        return "%s.%s" % (m.group(2), m.group(1))
    m = _CODE_PAT.match(s)
    if m:
        first = m.group(1)[0]
        if first in ("6", "9", "5"):
            return "%s.SH" % m.group(1)
        if first in ("0", "1", "2", "3"):
            return "%s.SZ" % m.group(1)
        if first in ("4", "8"):
            return "%s.BJ" % m.group(1)
    return ""
def read_version_constant(path):
    """从目标 py 文件按行正则读 STRATEGY_VERSION（只读，读不到返回空串并留原因，绝不 exec）。"""
    try:
        with open(path, "rb") as fh:  # 只读打开（§F18：构建产物是证据，不许写）
            raw = fh.read()
    except OSError:
        return ""
    for enc in ("utf-8-sig", "utf-8", "gbk"):  # 编码三兜底，同 broker_reads 姿势
        try:
            text = raw.decode(enc)
            break
        except Exception:  # noqa: BLE001 — 解码失败换下一种，全败按"读不到"处理
            text = None
    if not text:
        return ""
    m = _VERSION_PAT.search(text)
    return m.group(1) if m else ""
def file_fingerprint(path):
    """文件内容 SHA256 前 12 位——"装进去的构建"与"正在跑的构建"比对用的最小指纹。"""
    try:
        h = hashlib.sha256()
        with open(path, "rb") as fh:  # 只读
            for chunk in iter(lambda: fh.read(65536), b""):
                h.update(chunk)
        return h.hexdigest()[:12]
    except OSError:
        return ""
def _sha12_text(text):
    """文本 SHA256 前 12 位——心跳身份摘要（allow_sha/arm_live_sha）与云端漂移检查共用。
    §WL-SELFCHECK（2026-12-16）：拼法固定为 sorted() + "|" 连接 + sha256 前 12，
    云端 leg_status 侧必须用同一条拼法，否则每次心跳都会误报"白名单漂移"。
    """
    return hashlib.sha256(text.encode("ascii")).hexdigest()[:12]
def _day_beijing(ts):
    """epoch 秒 → YYYYMMDD（北京时间交易日紧凑形态，与执行器 day_key、Go cntime 同形）。
    影子账本按 day 查，day 形态必须是 Go 侧 carrierShadowDayPat 认的那种 8 位数字：
    拿 `2026-11-05` 去查会一行都查不到，而"查不到"在这条腿上的语义是"这台机器今天没报"，; 不是"我格式写错了"——所以形态只能在这一处定义，别处一律复用本函数。
    """
    return datetime.fromtimestamp(ts, _BJ).strftime("%Y%m%d")
def _sqlite_readonly(path):
    """以**只读**方式打开执行器账本（uri mode=ro）。
    为什么不是普通 connect：普通连接会以写模式打开库文件，SQLite 在打开时就可能创建
    `-wal`/`-shm`；这条腿对执行器那本账只有读的权力——它一旦能写，影子行的幂等真源
    就从执行器转移到了上行腿，同一件事就有了两本账（§MANUAL-SYNC 的对账纪律靠"只有一个写者"）。
    路径里带 `?`/`#` 会被 URI 解析吃掉，所以先转成绝对路径再做百分号转义。
    """
    abs_path = os.path.abspath(path)
    escaped = abs_path.replace("%", "%25").replace("?", "%3F").replace("#", "%23")
    return sqlite3.connect("file:%s?mode=ro" % escaped, uri=True)
_SHADOW_NOTE_KEYS = ("hard_block", "t_allowed", "missing_key_dims", "emotion_phase",
                    "t_leg")  # t_leg: T 判断腿的一串读数（open/dir/block_reason），见 local_executor
def shadow_judgement_note(blob):
    """把执行器账本里的 judgement 压缩串翻成上行侧的三枚 typed 字段。
    执行器存的是 `{"market_scale":…, "target":…, "hard_block":…, …}`（ASCII JSON，
    见 local_executor.sizing_judgement 的键清单），而 Go 的行是 typed 列
    market_scale / target_scale / sizing_note。这里只做**改名 + 拼串**，不产生新数：
      * 拿不到的键**整键缺席**，绝不写 0——Go 侧把 NULL 读成"这一版载体没接判断腿"，
        把 0 读成"定权说了零仓位"，两者是完全不同的结论（missing≠empty 在行内的落形）；
      * 说明类键（hard_block 等）拼成一枚 ASCII 键值串进 sizing_note，账本以后加键
        不需要改 Go 的表结构；
      * blob 坏了 / 不是 JSON ⇒ 返回空 dict：那是"这条判定没带判断腿读数"，
        仍然要把判定行本身报上去（判定与解释是两件事，解释坏不了判定）。
    """
    if not blob:
        return {}
    try:
        raw = json.loads(str(blob))
    except Exception:  # noqa: BLE001 — 判断串坏掉只损失解释，不损失判定
        return {}
    if not isinstance(raw, dict):
        return {}
    out = {}; scale = raw.get("market_scale")
    if isinstance(scale, (int, float)) and not isinstance(scale, bool):
        out["market_scale"] = float(scale)
    target = raw.get("target")
    if isinstance(target, (int, float)) and not isinstance(target, bool):
        out["target_scale"] = float(target)
    parts = []
    for key in _SHADOW_NOTE_KEYS:
        if key not in raw or raw.get(key) is None:
            continue
        parts.append("%s=%s" % (key, raw.get(key)))
    if parts:
        note = " ".join(parts)
        if raw.get("judgement_error"):
            # 判断腿自己抛了：把这行原样带上，运维看到的是"腿坏了"而不是"腿没说"。
            note = "%s judgement_error=%s" % (note, raw.get("judgement_error"))
        out["sizing_note"] = note[:200]  # Go 侧列宽 200 字节（carrierShadowMaxNote）
    elif raw.get("judgement_error"):
        out["sizing_note"] = ("judgement_error=%s" % raw.get("judgement_error"))[:200]
    return out
def _shadow_remark_parts(remark, codes):
    """从柜台委托备注里取 (短码, 限价来源, 下单理由)；取不到就返回空串，不猜。
    build_remark 的短码必须在末段，`l<src>`/`r<reason>` 在中段；coded 白名单来自
    烘参 signal_codes（载体与 Go 共用的那张表），上行侧不抄第二份前缀表。
    """
    text = str(remark or "").strip()
    if not text:
        return "", "", ""
    segs = text.split("-"); tail = segs[-1]
    known = sorted((str(c) for c in (codes or {}).keys()), key=len, reverse=True)
    # 末段是「短码+裸码」（TP000995）；按最长前缀匹配，LD1 必须压过 LD。 返回整枚 tail（短码+裸码），与载体账本/Go 侧幂等键的 short_code 同形。
    short = tail if any(tail.startswith(c) and tail[len(c):].isdigit() for c in known) else ""
    src, reason = "", ""
    for seg in segs[:-1]:
        if seg.startswith("l") and len(seg) > 1 and not src:
            src = seg[1:]
        elif seg.startswith("r") and len(seg) > 1 and not reason:
            reason = seg[1:]
    return short, src, reason
def _row_ts_epoch(value, now):
    """导出时间 → epoch 秒；解析不出来退回当前分钟，绝不伪造交易所时间。"""
    s = str(value or "").strip()
    if s:
        for fmt in ("%Y-%m-%d %H:%M:%S", "%Y/%m/%d %H:%M:%S", "%Y%m%d %H:%M:%S"):
            try:
                return datetime.strptime(s[:19], fmt).replace(tzinfo=_BJ).timestamp()
            except ValueError:
                continue
        try:
            return float(s)
        except ValueError:
            pass
    return float(now)
def load_xt_config(config_path):
    """读 config.xt.json（utf-8 优先、gbk 兜底），返回 dict；文件缺失/坏 JSON 抛 ValueError。
    只取字段、绝不打日志——这个文件里同时住着钥匙，任何"把读到的配置打印出来"的姿势; 都等于把凭证写进日志（§TOKEN-PERAACCT 的教训形状）。
    """
    try:
        with open(config_path, "rb") as fh:
            raw = fh.read()
    except OSError as exc:
        raise ValueError("config_unreadable:%s" % exc.__class__.__name__)
    for enc in ("utf-8-sig", "utf-8", "gbk"):
        try:
            return json.loads(raw.decode(enc))
        except Exception:  # noqa: BLE001 — 换下一种编码；全败统一收敛成一个不带原文的错
            continue
    raise ValueError("config_not_json")
def resolve_token(cfg):
    """挑出这台盒子自己的那把钥匙：report_token 显式值 > legacy token > account_tokens 唯一项。
    形态对齐 gateway.py：account_tokens[{user_id,token}] 在册时**必须恰好一条**（B-N1 一台腿
    一个资金账号；多于一条时本机无法安全猜哪把属于自己，直接拒绝启动而不是任选——
    拿错别人的钥匙上报，成交会落进别人账本）。返回空串＝没有钥匙，调用方 fail-closed。
    """
    rt = str(cfg.get("report_token") or "").strip()
    if rt:
        return rt
    legacy = str(cfg.get("token") or "").strip()
    if legacy:
        return legacy
    entries = [e for e in (cfg.get("account_tokens") or []) if isinstance(e, dict)]
    owner = str(cfg.get("owner_user_id") or cfg.get("user_id") or "").strip()
    if owner:
        mine = [e for e in entries if str(e.get("user_id") or "").strip() == owner]
        if len(mine) == 1:
            return str(mine[0].get("token") or "").strip()
    if len(entries) == 1:
        return str(entries[0].get("token") or "").strip()
    return ""
def _canonical_hash(event):
    """事件内容哈希：排序键 + ensure_ascii，与"谁在什么时候发"无关——
    at/data_ts 会随导出文件 mtime 变化，所以同一份未变的导出重复解析必然同哈希（去重的判据），
    而重导出的文件 mtime 变了就是新读数（该重发）。"""
    blob = json.dumps(event, sort_keys=True, ensure_ascii=True, default=str)
    return hashlib.sha256(blob.encode("utf-8")).hexdigest()
def _event_hash(event):
    """去重判据；diagnostic 只看 (kind, reason) 集合，不看 count。
    §UPLINK-NOISE（2026-11-23）：diagnostic 的 skip 条目带 count（累计次数），而 count
    每轮都会变。若按全量内容哈希，同一状态会每轮都是"新事件"——那正是这条腿要消灭的; 刷屏形状。所以这里把诊断的哈希收敛到"类别集合"：新增/消失一个 (kind, reason) 才重发。
    """
    if event.get("type") == "diagnostic":
        skips = event.get("skips") or []
        pairs = sorted([str(s.get("kind") or ""), str(s.get("reason") or "")] for s in skips)
        blob = json.dumps({"type": "diagnostic", "user_id": event.get("user_id"),
                           "skips": pairs}, sort_keys=True, ensure_ascii=True)
        return hashlib.sha256(blob.encode("utf-8")).hexdigest()
    if event.get("type") == "trade":
        # §HUANGTAI P4 A4-3：Deal CSV 每 10s 刷新会改 at/data_ts（mtime）， 但同一笔成交是同一件事。哈希必须排除这两个键，否则 T10 一开就每 10s 重发。
        stable = {k: v for k, v in event.items() if k not in ("at", "data_ts")}
        return _canonical_hash(stable)
    if event.get("type") == "order":
        # §ORDER-ATTR（2026-12-15）：委托导出每轮刷新会改 at（文件 mtime），但在途委托 状态没变就是同一件事；旧实现按全量哈希 ⇒ 每一轮约 10s 重发一次，云端幂等键 吃掉重复但白占了带宽。只剥 at，**保留 created_at**（不同委托的时间锚）， status/price/qty 仍在哈希里 ⇒ 已报→已成→已撤 照常逐帧上报。
        stable = {k: v for k, v in event.items() if k != "at"}
        return _canonical_hash(stable)
    return _canonical_hash(event)
# §BOX-HEARTBEAT（2026-11-23 owner：「我怎么知道我开没开 qmt、有没有连云端」）： 心跳除了版本，再带两枚**只读**读数——XtItClient 进程三态 + 最近一份策略日志的 mtime。 它们回答的是"盒子这台机器上交易终端还在不在、策略多久没说话了"；云端落一份 accounts/<uid>/box_heartbeat.json，前端只渲染，不参与任何判定。
import box_liveness
from box_liveness import (DEFAULT_CLIENT_PROCESS, STRATEGY_LOG_PREFIX,  # noqa: F401
                          client_process_state, client_process_state_by_path,
                          pid_alive as _pid_alive, strategy_log_snapshot)
_MINUTE_CODE_RE = re.compile(r"^(\d{6})\.(SH|SZ|BJ)$"); _MINUTE_DAY_RE = re.compile(r"^\d{8}$")
_MINUTE_HHMM_RE = re.compile(r"^([01]\d|2[0-3]):([0-5]\d)$")
def _minute_bars_valid_hhmm(text):
    m = _MINUTE_HHMM_RE.match(str(text or ""))
    if not m:
        return False
    minute = int(m.group(1)) * 60 + int(m.group(2))
    if minute % 5 != 0:
        return False
    return (575 <= minute <= 690) or (785 <= minute <= 900)
def _parse_minute_bars_line(line):
    """Parse one ASCII MINUTE_BARS log line -> dict or None (pure)."""
    # 中文：仅解析 MINUTE_BARS v=1 scale=5 行，字段重复/畸形一律丢弃。
    text = str(line or "").strip(); marker = text.find(MINUTE_BARS_MARK)
    if marker < 0:
        return None
    text = text[marker:]; tokens = text.split(" "); kv = {}
    for tok in tokens[1:]:
        if "=" not in tok:
            return None
        key, val = tok.split("=", 1)
        if key in kv:
            return None
        kv[key] = val
    if kv.get("v") != "1" or kv.get("scale") != "5":
        return None
    code = str(kv.get("code") or "").upper(); day = str(kv.get("day") or "")
    if not _MINUTE_CODE_RE.match(code) or not _MINUTE_DAY_RE.match(day):
        return None
    seq_raw = str(kv.get("seq") or "")
    if "/" not in seq_raw:
        return None
    left, right = seq_raw.split("/", 1)
    if not left.isdigit() or not right.isdigit():
        return None
    seq = int(left); total = int(right)
    if seq < 1 or total < 1 or seq > total or total > 256:
        return None
    data = str(kv.get("data") or "")
    if not data:
        return None
    bars = []
    for chunk in data.split(";"):
        parts = chunk.split(",")
        if len(parts) != 7:
            return None
        hhmm = parts[0]
        if not _minute_bars_valid_hhmm(hhmm):
            return None
        try:
            vals = [float(parts[i]) for i in range(1, 7)]
        except (TypeError, ValueError):
            return None
        if any(v != v or v in (float("inf"), float("-inf")) for v in vals):
            return None
        op, hi, lo, cl, vol, amt = vals
        if op <= 0.0 or hi <= 0.0 or lo <= 0.0 or cl <= 0.0:
            return None
        if lo > min(op, cl) + 1e-9 or hi < max(op, cl) - 1e-9:
            return None
        if vol < 0.0 or amt < 0.0:
            return None
        bars.append([hhmm, op, hi, lo, cl, vol, amt])
    if not bars or len(bars) > 24:
        return None
    return {"code": code, "day": day, "seq": seq, "total": total, "bars": bars}
def _minute_bars_event_for_rows(user_id, strategy_version, rows):
    return {
        "type": MINUTE_BARS_TYPE,
        "user_id": user_id,
        "scale": 5,
        "strategy_version": strategy_version or "",
        "rows": rows,
    }
_DAILY_BATCH_RE = re.compile(r"^(\d{8})-([1-9]\d*)$")
def _daily_bars_valid_day(day):
    """紧凑 8 位日期校验（纯算术，无宿主时区依赖）。"""
    text = str(day or "")
    if len(text) != 8 or not text.isdigit(): return False
    y, mo, d = int(text[:4]), int(text[4:6]), int(text[6:8])
    leap = (y % 4 == 0 and y % 100 != 0) or (y % 400 == 0)
    lim = [31, 29 if leap else 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31]
    return 1990 <= y <= 2100 and 1 <= mo <= 12 and 1 <= d <= lim[mo - 1]
def _daily_num(raw):
    """有限数值归一；bool/非数/NaN/Inf 一律 None。"""
    if isinstance(raw, bool): return None
    try:
        val = float(raw)
    except (TypeError, ValueError):
        return None
    return val if val == val and val not in (float("inf"), float("-inf")) else None
def _daily_ok_ohlc(vals):
    """OHLC 正价与区间关系、量额非负校验。"""
    op, hi, lo, cl, vol, amt = vals
    if op <= 0.0 or hi <= 0.0 or lo <= 0.0 or cl <= 0.0 or vol < 0.0 or amt < 0.0: return False
    return lo <= min(op, cl) + 1e-9 and hi >= max(op, cl) - 1e-9 and hi >= lo - 1e-9
def _parse_daily_bars_line_strict(line):
    """Strictly parse one ASCII DAILY_BARS v=1 log line -> dict or None (pure). 中文：严格解析单行日志。"""
    text = str(line or "").strip(); pos = text.find(DAILY_BARS_MARK)
    if pos < 0: return None
    tokens = text[pos:].split(" ")
    if not tokens or tokens[0] != "DAILY_BARS": return None
    kv = {}
    for tok in tokens[1:]:
        if "=" not in tok: return None
        key, val = tok.split("=", 1)
        if key in kv: return None
        kv[key] = val
    if kv.get("v") != "1" or kv.get("src") != "qmt" or kv.get("basis") != "front" or kv.get("vol_unit") != "share": return None
    code = str(kv.get("code") or "").upper(); batch = str(kv.get("batch") or "")
    m = _DAILY_BATCH_RE.match(batch); seq_raw = str(kv.get("seq") or "")
    if not _MINUTE_CODE_RE.match(code) or not m or not _daily_bars_valid_day(m.group(1)) or "/" not in seq_raw: return None
    left, right = seq_raw.split("/", 1)
    if not left.isdigit() or not right.isdigit(): return None
    seq, total = int(left), int(right)
    if seq < 1 or total < 1 or seq > total or total > 256: return None
    data = str(kv.get("data") or ""); chunks = data.split(";") if data else []
    if not chunks or len(chunks) > DAILY_BARS_MAX_DAYS_PER_LINE: return None
    rows, seen = [], set()
    for chunk in chunks:
        parts = chunk.split(",")
        if len(parts) != 7: return None
        day = parts[0]
        if not _daily_bars_valid_day(day) or day in seen: return None
        seen.add(day); vals = [_daily_num(parts[i]) for i in range(1, 7)]
        if any(v is None for v in vals) or not _daily_ok_ohlc(vals): return None
        op, hi, lo, cl, vol, amt = vals
        rows.append({"day": day, "open": op, "high": hi, "low": lo, "close": cl, "volume": vol, "amount": amt})
    if not rows: return None
    return {"code": code, "batch": batch, "seq": seq, "total": total, "rows": rows}
def _parse_daily_bars_line(line):
    """Parse one ASCII DAILY_BARS v=1 log line -> dict or None (pure)."""
    # 纯解析函数：先严格解析；QMT 日志偶发把 14 字节片段重复写入，仅当删除
    # 一处相邻重复片段后能通过完整严格校验时才接受，其余坏行一律返回 None。
    text = str(line or "").strip()
    parsed = _parse_daily_bars_line_strict(text)
    if parsed is not None: return parsed
    pos = text.find(DAILY_BARS_MARK)
    if pos < 0: return None
    n = DAILY_BARS_DUP_REPAIR_LEN
    for end in range(pos + n, len(text) - n + 1):
        if text[end - n:end] != text[end:end + n]: continue
        repaired = text[:end] + text[end + n:]
        parsed = _parse_daily_bars_line_strict(repaired)
        if parsed is not None: return parsed
    return None
def _daily_bars_hithink_backup_enabled():
    """D9 (2026-12-30): hithink daily-backup upload is off unless env opts in.

    默认关：云端日 K 回填改为 qmt（盒上传）+ baostock（云端回填），盒端不再
    默认把 hithink 行塞进 daily_bars 事件。env DAILY_BARS_HITHINK_BACKUP=1/
    true/yes/on 可显式回滚开启（且 box_daily_backup 侧也需 BOX_HITHINK_BACKUP=1）。
    """
    raw = os.environ.get("DAILY_BARS_HITHINK_BACKUP")
    if raw is None:
        return False
    return str(raw).strip().lower() in ("1", "true", "yes", "on")
def _daily_bars_event_for_rows(user_id, strategy_version, rows, source="qmt"):
    """Build one daily_bars event; source is event-level qmt or hithink."""
    # 事件级来源只允许 qmt/hithink：禁止备注伪造来源，行数超上限整条拒收以防毒丸。
    if source not in ("qmt", "hithink") or not isinstance(rows, list) or not rows or len(rows) > DAILY_BARS_MAX_ROWS_PER_EVENT: return None
    out = []
    for row in rows:
        if not isinstance(row, dict): return None
        code = str(row.get("code") or "").upper(); day = str(row.get("day") or "")
        if not _MINUTE_CODE_RE.match(code) or not _daily_bars_valid_day(day): return None
        vals = [_daily_num(row.get(k)) for k in ("open", "high", "low", "close", "volume", "amount")]
        if any(v is None for v in vals) or not _daily_ok_ohlc(vals): return None
        op, hi, lo, cl, vol, amt = vals
        out.append({"code": code, "day": day, "basis": "front", "volume_unit": "share",
                    "open": op, "high": hi, "low": lo, "close": cl, "volume": vol, "amount": amt})
    return {"type": DAILY_BARS_TYPE, "user_id": user_id, "source": source, "basis": "front",
            "volume_unit": "share", "strategy_version": strategy_version or "", "rows": out}
class ReportUplink:
    """上行客户端：读导出 → 组事件 → 去重 → POST → 只有 2xx 才推进"已报"账。
    生命周期设计成"可长跑也可 cron 单轮"：run_once() 完成一轮完整链路并返回统计 dict，
    flush_retries() 只排空积压队列；状态（已发哈希/死信/跳过原因）落 uplink_state.json，
    进程重启不丢幂等基线——这就是 §FIX-20261028-F02 的"写成功才推进基线"在本腿上的落形。
    """
    def __init__(self, config_path, now_fn=time.time, opener=None):
        """config_path：网关的 config.xt.json（与交易链同一份真源，不自造第二本账）。
        now_fn/opener 仅供测试注入（假时钟 + 假传输）；生产用 wall clock 与 urllib。
        """
        self.config_path = os.path.abspath(config_path); cfg = load_xt_config(self.config_path)
        self.cfg = cfg
        self.base_url = str(cfg.get("report_url") or "").strip()  # 地址来自配置，绝不硬编码 IP
        self.token = resolve_token(cfg)
        self.user_id = str(cfg.get("user_id") or cfg.get("owner_user_id") or "").strip()
        self._now_fn = now_fn
        # opener 签名：(url, token, body_bytes) -> (status:int)；网络失败抛异常。
        self._opener = opener or _urllib_opener
        # 导出根目录白名单（broker_reads 的准入函数只认显式登记的根，缺省为空＝什么都不读）。
        roots = cfg.get("uplink_export_roots") or []
        if isinstance(roots, str):
            roots = [roots]
        self.export_roots = tuple(str(r) for r in roots)
        # 2026-11-10（PLAN 1.3 第 12 项）：D:\qmt 下 HGT/SGT 是港股通空壳账户的导出目录， 与 A 股主账户同名前缀文件并存，按 mtime 抢占时空壳（只有表头）会顶掉真数据。 配置了 uplink_fund_account 后，行里「资金账号」列不匹配的整行丢弃——三个目录 里只认主账户自己的那份。缺省为空＝不过滤（单目录部署不需要）。
        self.fund_account = str(cfg.get("uplink_fund_account") or "").strip()
        # §UPLINK-SINGLE-WALK（2026-11-23）：候选导出按文件名日期剪枝的天数（缺省今天+昨天）。
        self.export_max_age_days = int(cfg.get("uplink_export_max_age_days")
                                       or DEFAULT_EXPORT_MAX_AGE_DAYS)
        # 已安装内置策略文件（心跳版本的读取源）与执行器文件（自身指纹源）。
        self.strategy_file = str(cfg.get("uplink_strategy_file") or "").strip()
        self.executor_file = str(cfg.get("uplink_executor_file") or
                                  os.path.join(os.path.dirname(self.config_path), "local_executor.py")).strip()
        # §BOX-HEARTBEAT：进程名可配（换券商客户端时只改配置）；runner 仅供测试注入。
        self.client_process = str(cfg.get("uplink_client_process")
                                  or DEFAULT_CLIENT_PROCESS).strip()
        # §FACAI-ISOLATION（2026-12-22）：实例客户端可执行全路径；空=旧按镜像名行为。
        self.client_exe = str(cfg.get("carrier_client_exe") or "").strip(); self._proc_runner = None
        state_dir = str(cfg.get("uplink_state_dir") or os.path.dirname(self.config_path))
        self.state_path = os.path.join(state_dir, "uplink_state.json")
        # SELL-OBS-HOTRELOAD: 独立 cursor 文件，只存日志 path/offset/mtime，不含 token。
        self.sell_obs_cursor_path = os.path.join(state_dir, SELL_OBS_CURSOR_NAME)
        self._sell_obs_target = None; self._load_sell_obs_cursor()
        # RULE-SHADOW-HITS-CLOUD: independent cursor; never in uplink_state.json.
        self.rule_shadow_hits_cursor_path = os.path.join(
            state_dir, RULE_SHADOW_HITS_CURSOR_NAME)
        # §RULE-SHADOW-HITS-CLOUD：本轮规则 shadow 命中目标日志路径；完整事件写出后才提交 cursor。
        self._rule_shadow_hits_target = None
        self.rule_shadow_hits_cursor = {"log_path": "", "log_mtime_ns": 0, "offset": 0,
                                        "updated_at": 0.0}
        self._load_rule_shadow_hits_cursor()
        self.protective_diag_cursor_path = os.path.join(state_dir, PROTECTIVE_DIAG_CURSOR_NAME)
        self._protective_diag_target = None
        self.protective_diag_cursor = {"log_path": "", "log_mtime_ns": 0, "offset": 0, "updated_at": 0.0}
        self._load_protective_diag_cursor()
        self.signal_heat_cursor_path = os.path.join(state_dir, SIGNAL_HEAT_CURSOR_NAME)
        self._signal_heat_target = None
        self.signal_heat_cursor = {"log_path": "", "log_mtime_ns": 0, "offset": 0,
                                   "updated_at": 0.0}
        # MINUTE-K-BOX: independent cursor/outbox; never in uplink_state.json.
        self.minute_bars_cursor_path = os.path.join(state_dir, MINUTE_BARS_CURSOR_NAME)
        self.minute_bars_outbox_path = os.path.join(state_dir, MINUTE_BARS_OUTBOX_NAME)
        self.minute_bars_cursor = {"log_path": "", "log_mtime_ns": 0, "offset": 0,
                                   "updated_at": 0.0}
        self._minute_bars_target = None; self._minute_bars_lines = []
        self._minute_bars_candidates = []; self._minute_bars_outbox = []
        self._load_minute_bars_cursor(); self._load_minute_bars_outbox()
        # DAILY-BARS-BOX: independent cursor/outbox; never in uplink_state.json.
        self.daily_bars_cursor_path = os.path.join(state_dir, DAILY_BARS_CURSOR_NAME)
        self.daily_bars_outbox_path = os.path.join(state_dir, DAILY_BARS_OUTBOX_NAME)
        self.daily_bars_cursor = {"log_path": "", "log_mtime_ns": 0, "offset": 0, "updated_at": 0.0}
        self._daily_bars_target, self._daily_bars_lines, self._daily_bars_candidates = None, [], []
        self._daily_bars_outbox, self._daily_bars_outbox_dirty = [], False
        self._daily_bars_seen_rows, self._daily_bars_fail_codes, self._daily_bars_pump_seen = [], set(), False
        self._load_daily_bars_cursor(); self._load_daily_bars_outbox()
        # §CARRIER-SHADOW：执行器那本影子账的位置。三级兜底，全部指向**同一个**执行器写下的库： 1) 配置里显式登记（运维改了 --state-db 就必须在这里同步，改一处不够）； 2) 环境变量 LOCAL_EXECUTOR_DB（执行器自己的缺省来源，同一台机器上不必登记两次）； 3) 与配置同目录的 executor_state.db（装包默认布局：执行器与 config.xt.json 同级）。 三条都拿不到 ⇒ 属性为空串，_read_shadow_rows 记 journal_not_configured 后一个字节都不发： "影子窗口今天没数据"与"这台机器根本没接影子账本"是两种修复，不许混成一条空上报。
        self.shadow_db = str(cfg.get("uplink_shadow_db")
                             or os.environ.get("LOCAL_EXECUTOR_DB")
                             or os.path.join(os.path.dirname(self.config_path),
                                             "executor_state.db")).strip()
        # 单批行数：Go 侧 carrierShadowMaxRows=500 整条拒收，所以上行必须先切好； 200 是给单事件留体积余量（一天几十条判定 × 每行十几个字段）。
        self.shadow_max_rows = max(1, int(cfg.get("uplink_shadow_max_rows")
                                          or DEFAULT_SHADOW_BATCH_ROWS))
        # §HUANGTAI P3：重建模式的开关与烘参真源文件。参数文件缺省与执行器同级 （install_local_executor.ps1 把 local_executor_params.json 放那里）， 与 config.xt.json 分目录的部署必须显式登记 uplink_params_file。
        mode = str(cfg.get("uplink_shadow_mode") or SHADOW_MODE_RECONSTRUCT).strip()
        self.shadow_mode = mode if mode in (SHADOW_MODE_RECONSTRUCT, SHADOW_MODE_LEGACY) \
            else SHADOW_MODE_RECONSTRUCT
        self.params_path = str(cfg.get("uplink_params_file") or
                               os.path.join(os.path.dirname(self.executor_file),
                                            "local_executor_params.json")).strip()
        # 同一轮里 orders/fills/watch 三处都要读烘参；按 (path, mtime) 缓存，避免 10s 任务 反复解析一份 9MB 的已安装策略文件。
        self._params_cache = None
        self.queue_max = int(cfg.get("uplink_queue_max") or DEFAULT_QUEUE_MAX)
        self.sent_keep = int(cfg.get("uplink_sent_keep") or DEFAULT_SENT_KEEP)
        self.skip_keep = int(cfg.get("uplink_skip_keep") or DEFAULT_SKIP_KEEP)
        # 运行态：重试队列（有界 FIFO）+ 各读数类别的半文件参照账本（跨轮保留上一份行数）。
        self._retry = deque(); self._ledgers = {}
        # §UPLINK-SINGLE-WALK：一轮只遍历一次导出树，四类读数共享同一份候选清单。
        self._scan = None; self._load_state()
    # ---------------- 状态文件（绝不写钥匙，测试逐字节钉死） ----------------
    def _load_state(self):
        """从状态文件恢复"已发哈希/死信/跳过原因"；文件坏或不存在按空态起步（读侧 fail-open、
        写侧从不因状态丢失而放宽——最坏是把上一条已发内容重发一次，服务端唯一键兜底）。"""; self.sent_hashes = []; self.dead_hashes = []
        self.skips = []
        # §510 §UPLINK-NONFINITE-QUARANTINE: local quarantine snapshot (never enters dead_hashes).
        self.quarantined = []
        # §UPLINK-NOISE（2026-11-23）：同一 (kind, reason) 只记一条、带 count 累计。 旧形状每条都带 `at` 时间戳 ⇒ diagnostic 事件每轮都是新哈希 ⇒ 每分钟一条噪音。
        self._skip_index = {}
        self.stats = {"sent": 0, "dead": 0, "dropped_queue_overflow": 0, "net_fail": 0}
        try:
            with open(self.state_path, "rb") as fh:
                doc = json.loads(fh.read().decode("utf-8", "replace"))
            self.sent_hashes = [str(h) for h in doc.get("sent_hashes") or []]
            self.dead_hashes = [str(h) for h in doc.get("dead_hashes") or []]
            self.quarantined = [q for q in (doc.get("quarantined") or []) if isinstance(q, dict)]
            # 旧状态文件里的 skip 条目带 `at`：读入时归一成 (kind, reason, count)， 不带时间戳——否则一次重启就把旧噪音原样带回来。
            for item in doc.get("skips") or []:
                if not isinstance(item, dict):
                    continue
                key = (str(item.get("kind") or ""), str(item.get("reason") or ""))
                try:
                    n = int(item.get("count") or 1)
                except (TypeError, ValueError):
                    n = 1
                entry = self._skip_index.get(key)
                if entry is None:
                    entry = {"kind": key[0], "reason": key[1], "count": n}
                    self._skip_index[key] = entry; self.skips.append(entry)
                else:
                    entry["count"] += n
            for k in self.stats:
                self.stats[k] = int(doc.get("stats", {}).get(k) or 0)
        except OSError:
            return  # 首跑没有状态文件：合法空态
        except Exception:  # noqa: BLE001 — 状态文件坏了不炸进程，按空态重头记账即可
            LOG.warning("[uplink] state file unreadable, starting blank (no key material in it anyway)")
    def _save_state(self):
        """原子落盘（tmp+rename），只写哈希与原因串，**结构上就不包含**任何凭证字段。"""
        doc = {
            "sent_hashes": self.sent_hashes[-self.sent_keep:],
            "dead_hashes": self.dead_hashes[-200:],
            "skips": self.skips[-self.skip_keep:],
            "stats": self.stats,
            "quarantined": self.quarantined[-50:],
            "saved_at": _iso_beijing(self._now_fn()),
        }
        # Observation readout: key absent when there is nothing quarantined (never draw 0).
        if self.quarantined:
            doc["quarantined_n"] = len(self.quarantined)
        tmp = self.state_path + ".tmp"
        with open(tmp, "w", encoding="utf-8") as fh:
            json.dump(doc, fh, ensure_ascii=True, indent=1, sort_keys=True)
        os.replace(tmp, self.state_path)
    # ---------------- SELL-OBS-HOTRELOAD: 策略日志增量 cursor（不含任何凭证） ----------------
    def _load_sell_obs_cursor(self):
        """读回日志路径/offset/mtime；文件坏/缺失按空态起步，绝不 die。"""
        self.sell_obs_cursor = {"log_path": "", "log_mtime_ns": 0, "offset": 0,
                                "updated_at": 0.0}
        try:
            with open(self.sell_obs_cursor_path, "rb") as fh:
                doc = json.loads(fh.read().decode("utf-8", "replace"))
            if isinstance(doc, dict):
                self.sell_obs_cursor["log_path"] = str(doc.get("log_path") or "")
                self.sell_obs_cursor["log_mtime_ns"] = int(doc.get("log_mtime_ns") or 0)
                self.sell_obs_cursor["offset"] = int(doc.get("offset") or 0)
                self.sell_obs_cursor["updated_at"] = float(doc.get("updated_at") or 0.0)
        except (OSError, ValueError, TypeError):
            pass
    def _save_sell_obs_cursor(self):
        """原子写 cursor；只在事件 sent/dead/seen 后调用，retry 不推进。"""
        tmp = self.sell_obs_cursor_path + ".tmp"
        fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(self.sell_obs_cursor, fh, ensure_ascii=True, indent=1, sort_keys=True)
        try:
            os.chmod(tmp, 0o600)
        except OSError:
            pass
        os.replace(tmp, self.sell_obs_cursor_path)
    # ---------------- RULE-SHADOW-HITS-CLOUD: independent log cursor (no credentials) ----------------
    def _load_rule_shadow_hits_cursor(self):
        """Load rule_shadow_hits log cursor; missing/corrupt starts empty."""
        self.rule_shadow_hits_cursor = {"log_path": "", "log_mtime_ns": 0, "offset": 0,
                                        "updated_at": 0.0}
        try:
            with open(self.rule_shadow_hits_cursor_path, "rb") as fh:
                doc = json.loads(fh.read().decode("utf-8", "replace"))
            if isinstance(doc, dict):
                self.rule_shadow_hits_cursor["log_path"] = str(doc.get("log_path") or "")
                self.rule_shadow_hits_cursor["log_mtime_ns"] = int(doc.get("log_mtime_ns") or 0)
                self.rule_shadow_hits_cursor["offset"] = int(doc.get("offset") or 0)
                self.rule_shadow_hits_cursor["updated_at"] = float(doc.get("updated_at") or 0.0)
        except (OSError, ValueError, TypeError):
            pass
    def _save_rule_shadow_hits_cursor(self):
        """Atomically save the cursor; call only after sent/dead/seen."""
        tmp = self.rule_shadow_hits_cursor_path + ".tmp"
        fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(self.rule_shadow_hits_cursor, fh, ensure_ascii=True, indent=1, sort_keys=True)
        try:
            os.chmod(tmp, 0o600)
        except OSError:
            pass
        os.replace(tmp, self.rule_shadow_hits_cursor_path)
    def _load_protective_diag_cursor(self):
        """读取独立游标文件；缺失/损坏按空态起步。"""
        self.protective_diag_cursor = _pdu.load_cursor(self.protective_diag_cursor_path)
    def _save_protective_diag_cursor(self):
        """原子写独立游标文件（0600，不含凭据）。"""
        _pdu.save_cursor(self.protective_diag_cursor_path, self.protective_diag_cursor)
    def _load_signal_heat_cursor(self):
        self.signal_heat_cursor = _pdu.load_cursor(self.signal_heat_cursor_path)
    def _save_signal_heat_cursor(self):
        _pdu.save_cursor(self.signal_heat_cursor_path, self.signal_heat_cursor)
    def _build_signal_heat_events(self):
        """增量扫描 SIGNAL_HEAT v=1 只读候选行；cursor-only，不写账本/outbox。"""
        self._signal_heat_target = None
        snap = strategy_log_snapshot(self.strategy_file)
        if not snap:
            return []
        path, _mtime = snap
        cursor = self.signal_heat_cursor
        try:
            with open(path, "rb") as fh:
                st = os.fstat(fh.fileno())
                size, mtime_ns = st.st_size, st.st_mtime_ns
                start = int(cursor.get("offset") or 0)
                if (cursor.get("log_path") != path
                        or mtime_ns < int(cursor.get("log_mtime_ns") or 0)
                        or size < start):
                    start = max(0, size - SIGNAL_HEAT_TAIL_WINDOW)
                fh.seek(start)
                raw = fh.read()
        except OSError:
            return []
        cut = raw.rfind(b"\n")
        if cut < 0:
            return []
        self._signal_heat_target = {"log_path": path, "log_mtime_ns": mtime_ns,
                                    "offset": start + cut + 1, "updated_at": self._now_fn()}
        rows = []
        for bline in raw[:cut + 1].split(b"\n"):
            text = bline.decode("latin-1").rstrip("\r")
            idx = text.find(SIGNAL_HEAT_MARK)
            if idx < 0:
                continue
            body = text[idx:]
            if len(body) > SIGNAL_HEAT_MAX_CHARS:
                continue
            if any(ord(ch) < 0x20 or ord(ch) > 0x7e for ch in body):
                continue
            rows.append(body)
        if not rows:
            return []
        rows = rows[-SIGNAL_HEAT_MAX_ROWS:]
        payload = "\n".join(rows)
        if len(payload.encode("ascii", "replace")) > SIGNAL_HEAT_MAX_BYTES:
            return []
        stamp = _iso_beijing(self._now_fn())
        day = _day_beijing(self._now_fn())
        ev = self._base_event(SIGNAL_HEAT_TYPE)
        ev.update({"day": day, "at": stamp,
                   "strategy_version": read_version_constant(self.strategy_file) if self.strategy_file else "",
                   "snapshot": payload})
        return [ev]
    # ---------------- MINUTE-K-BOX: cursor/outbox (no credentials ever) ----------------
    # 分钟线游标只落独立状态文件，绝不写入 uplink_state.json（既有契约逐键钉死）。
    def _load_minute_bars_cursor(self):
        self.minute_bars_cursor = {"log_path": "", "log_mtime_ns": 0, "offset": 0,
                                   "updated_at": 0.0}
        try:
            with open(self.minute_bars_cursor_path, "rb") as fh:
                doc = json.loads(fh.read().decode("utf-8", "replace"))
            if isinstance(doc, dict):
                self.minute_bars_cursor["log_path"] = str(doc.get("log_path") or "")
                self.minute_bars_cursor["log_mtime_ns"] = int(doc.get("log_mtime_ns") or 0)
                self.minute_bars_cursor["offset"] = int(doc.get("offset") or 0)
                self.minute_bars_cursor["updated_at"] = float(doc.get("updated_at") or 0.0)
        except (OSError, ValueError, TypeError):
            pass
    def _save_minute_bars_cursor(self):
        tmp = self.minute_bars_cursor_path + ".tmp"
        fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(self.minute_bars_cursor, fh, ensure_ascii=True, indent=1, sort_keys=True)
        try:
            os.chmod(tmp, 0o600)
        except OSError:
            pass
        os.replace(tmp, self.minute_bars_cursor_path)
    def _load_minute_bars_outbox(self):
        # 中文：读取持久化 outbox，损坏/缺文件按空队列重启，绝不抛错。
        self._minute_bars_outbox = []
        try:
            with open(self.minute_bars_outbox_path, "rb") as fh:
                doc = json.loads(fh.read().decode("utf-8", "replace"))
        except OSError:
            return
        except ValueError:
            LOG.warning("[uplink] minute_bars outbox unreadable; starting empty")
            return
        entries = doc.get("events") if isinstance(doc, dict) else None
        if not isinstance(entries, list):
            return
        for item in entries:
            if not isinstance(item, dict):
                continue
            ev = item.get("event")
            if not isinstance(ev, dict) or ev.get("type") != MINUTE_BARS_TYPE:
                continue
            self._minute_bars_outbox.append({
                "event": ev,
                "hash": str(item.get("hash") or _event_hash(ev)),
                "lines": item.get("lines") if isinstance(item.get("lines"), list) else [],
            })
    def _save_minute_bars_outbox(self):
        doc = {"events": self._minute_bars_outbox,
               "updated_at": self._now_fn()}
        tmp = self.minute_bars_outbox_path + ".tmp"
        fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(doc, fh, ensure_ascii=True, indent=1, sort_keys=True)
        try:
            os.chmod(tmp, 0o600)
        except OSError:
            pass
        os.replace(tmp, self.minute_bars_outbox_path)
    def _minute_bars_append_outbox(self, event, lines):
        h = _event_hash(event)
        for entry in self._minute_bars_outbox:
            if entry.get("hash") == h:
                return
        self._minute_bars_outbox.append({"event": event, "hash": h,
                                         "lines": list(lines or [])})
        while len(self._minute_bars_outbox) > MINUTE_BARS_OUTBOX_MAX:
            self._minute_bars_outbox.pop(0)
            self.stats["minute_outbox_drop"] = int(self.stats.get("minute_outbox_drop") or 0) + 1
            LOG.warning("[uplink] MINUTE_OUTBOX_DROP overflow limit=%d" % MINUTE_BARS_OUTBOX_MAX)
    # ---------------- DAILY-BARS-BOX: cursor/outbox (no credentials ever) ----------------
    def _load_daily_bars_cursor(self):
        """读取独立日线日志游标；损坏/缺文件回落空游标。"""
        self.daily_bars_cursor = {"log_path": "", "log_mtime_ns": 0, "offset": 0, "updated_at": 0.0}
        try:
            with open(self.daily_bars_cursor_path, "rb") as fh:
                doc = json.loads(fh.read().decode("utf-8", "replace"))
            if isinstance(doc, dict):
                self.daily_bars_cursor = {"log_path": str(doc.get("log_path") or ""),
                    "log_mtime_ns": int(doc.get("log_mtime_ns") or 0),
                    "offset": int(doc.get("offset") or 0), "updated_at": float(doc.get("updated_at") or 0.0)}
        except (OSError, ValueError, TypeError):
            pass
    def _save_daily_bars_json(self, path, doc):
        """0600 原子写 JSON（tmp + chmod + replace）。"""
        tmp = path + ".tmp"; fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(doc, fh, ensure_ascii=True, indent=1, sort_keys=True)
        try:
            os.chmod(tmp, 0o600)
        except OSError:
            pass
        os.replace(tmp, path)
    def _save_daily_bars_cursor(self):
        self._save_daily_bars_json(self.daily_bars_cursor_path, self.daily_bars_cursor)
    def _load_daily_bars_outbox(self):
        """读取独立日线 outbox；坏 JSON 只告警并空启动。"""
        self._daily_bars_outbox, self._daily_bars_outbox_dirty = [], False
        try:
            with open(self.daily_bars_outbox_path, "rb") as fh:
                doc = json.loads(fh.read().decode("utf-8", "replace"))
        except OSError:
            return
        except ValueError:
            LOG.warning("[uplink] daily_bars outbox unreadable; starting empty")
            return
        entries = doc.get("events") if isinstance(doc, dict) else None
        for item in entries if isinstance(entries, list) else []:
            if not isinstance(item, dict): continue
            ev = item.get("event")
            if not isinstance(ev, dict) or ev.get("type") != DAILY_BARS_TYPE: continue
            self._daily_bars_outbox.append({"event": ev, "hash": str(item.get("hash") or _event_hash(ev)),
                "lines": item.get("lines") if isinstance(item.get("lines"), list) else []})
    def _save_daily_bars_outbox(self):
        self._save_daily_bars_json(self.daily_bars_outbox_path,
                                   {"events": self._daily_bars_outbox, "updated_at": self._now_fn()})
    def _daily_bars_append_outbox(self, event, lines):
        """按事件哈希去重入独立 outbox；超上限丢最老并打 DAILY_OUTBOX_DROP。"""
        h = _event_hash(event)
        if any(e.get("hash") == h for e in self._daily_bars_outbox): return False
        self._daily_bars_outbox.append({"event": event, "hash": h, "lines": list(lines or [])})
        self._daily_bars_outbox_dirty = True
        while len(self._daily_bars_outbox) > DAILY_BARS_OUTBOX_MAX:
            self._daily_bars_outbox.pop(0)
            self.stats["daily_outbox_drop"] = int(self.stats.get("daily_outbox_drop") or 0) + 1
            LOG.warning("[uplink] DAILY_OUTBOX_DROP overflow limit=%d" % DAILY_BARS_OUTBOX_MAX)
        return True
    def _build_minute_bars_events(self):
        """Scan strategy log incrementally and build bounded minute_bars batches.
        Cursor advances only over a fully resolved contiguous prefix. Metadata is
        kept in memory for run_once; outbox backs retries across processes.
        中文：增量扫描策略日志尾部，只解析完整行并重组 code/day 分片。
        """
        self._minute_bars_target = None; self._minute_bars_lines = []
        self._minute_bars_candidates = []; snap = strategy_log_snapshot(self.strategy_file)
        if not snap:
            return []
        path, _mtime = snap; cursor = self.minute_bars_cursor
        try:
            with open(path, "rb") as fh:
                size = os.fstat(fh.fileno()).st_size; mtime_ns = os.fstat(fh.fileno()).st_mtime_ns
                start = int(cursor.get("offset") or 0)
                if cursor.get("log_path") != path or mtime_ns < int(cursor.get("log_mtime_ns") or 0) \
                        or size < start:
                    start = max(0, size - MINUTE_BARS_TAIL_WINDOW)
                fh.seek(start); raw = fh.read()
        except OSError:
            return []
        cut = raw.rfind(b"\n")
        if cut < 0:
            return []
        window = raw[:cut + 1]; target_offset = start + cut + 1
        self._minute_bars_target = {"log_path": path, "log_mtime_ns": mtime_ns,
                                    "offset": target_offset,
                                    "updated_at": self._now_fn()}
        lines = window.splitlines(keepends=True); groups = {}; offset = start
        for raw_line in lines:
            line_start = offset; line_end = offset + len(raw_line)
            offset = line_end; text = raw_line.decode("latin-1").rstrip("\r\n")
            if MINUTE_BARS_MARK not in text:
                self._minute_bars_lines.append({"start": line_start, "end": line_end,
                                                "resolved": True, "hash": ""})
                continue
            parsed = _parse_minute_bars_line(text)
            if parsed is None:
                LOG.warning("[uplink] minute_bars malformed log line ignored at=%d" % line_start)
                self._minute_bars_lines.append({"start": line_start, "end": line_end,
                                                "resolved": True, "hash": ""})
                continue
            key = (parsed["code"], parsed["day"]); group = groups.get(key)
            if group is None:
                group = {"code": parsed["code"], "day": parsed["day"],
                         "total": parsed["total"], "chunks": {},
                         "first": line_start, "last": line_end,
                         "line_indexes": []}
                groups[key] = group
            group["chunks"][parsed["seq"]] = parsed["bars"]
            group["first"] = min(group["first"], line_start)
            group["last"] = max(group["last"], line_end)
            group["line_indexes"].append(len(self._minute_bars_lines))
            self._minute_bars_lines.append({"start": line_start, "end": line_end,
                                            "resolved": False, "hash": ""})
        complete_groups = []
        for key in sorted(groups.keys(), key=lambda k: groups[k]["first"]):
            group = groups[key]; needed = set(range(1, group["total"] + 1))
            if set(group["chunks"].keys()) != needed:
                continue  # incomplete sequence blocks prefix cursor, no event yet
            # 中文：分片齐全后按 seq 拼接并校验盘中时段与重复 bar。
            bars = []
            for seq in range(1, group["total"] + 1):
                bars.extend(group["chunks"][seq])
            bars.sort(key=lambda b: b[0])
            if not bars or len(bars) > 48:
                for idx in group["line_indexes"]:
                    self._minute_bars_lines[idx]["resolved"] = True
                LOG.warning("[uplink] minute_bars invalid bar count dropped code=%s day=%s n=%d" % (
                    group["code"], group["day"], len(bars)))
                continue
            seen_hhmm = set(); bad = False
            for bar in bars:
                if not _minute_bars_valid_hhmm(bar[0]) or bar[0] in seen_hhmm:
                    bad = True
                    break
                seen_hhmm.add(bar[0])
            if bad:
                for idx in group["line_indexes"]:
                    self._minute_bars_lines[idx]["resolved"] = True
                LOG.warning("[uplink] minute_bars invalid bars dropped code=%s day=%s" % (
                    group["code"], group["day"]))
                continue
            # Packed chunks of one code-day collapse to one row. Repeated incremental lines share seq=1/1; later lines overwrite so the emitted row carries the latest full snapshot. 中文：把恢复出的 bars 写回分组并进入本轮候选事件。
            group["bars"] = bars; complete_groups.append(group)
        strategy_version = (read_version_constant(self.strategy_file)
                            if self.strategy_file else "")
        out_events = []; batches = []; cur = {"rows": [], "groups": [], "bars": 0}
        def _flush():
            if not cur["rows"]:
                return
            event = _minute_bars_event_for_rows(self.user_id, strategy_version, cur["rows"])
            batches.append({"event": event, "groups": list(cur["groups"]),
                            "rows": list(cur["rows"])})
        for group in complete_groups:
            row = {"code": group["code"], "day": group["day"], "bars": group["bars"]}
            trial_rows = cur["rows"] + [row]; trial_event = _minute_bars_event_for_rows(
                self.user_id, strategy_version, trial_rows)
            trial_size = len(json.dumps(trial_event, ensure_ascii=True,
                                        separators=(",", ":")).encode("utf-8"))
            over = (len(trial_rows) > MINUTE_BARS_MAX_ROWS_PER_EVENT or
                    cur["bars"] + len(group["bars"]) > MINUTE_BARS_MAX_BARS_PER_EVENT or
                    trial_size > MINUTE_BARS_MAX_EVENT_BYTES)
            if over and cur["rows"]:
                _flush(); cur = {"rows": [], "groups": [], "bars": 0}
                trial_rows = [row]; trial_event = _minute_bars_event_for_rows(
                    self.user_id, strategy_version, trial_rows)
                trial_size = len(json.dumps(trial_event, ensure_ascii=True,
                                            separators=(",", ":")).encode("utf-8"))
                if trial_size > MINUTE_BARS_MAX_EVENT_BYTES:
                    for idx in group["line_indexes"]:
                        self._minute_bars_lines[idx]["resolved"] = True
                    LOG.warning("[uplink] minute_bars single row too large dropped code=%s day=%s" % (
                        group["code"], group["day"]))
                    continue
            cur["rows"].append(row); cur["groups"].append(group); cur["bars"] += len(group["bars"])
        _flush(); pending_hashes = set(e.get("hash") for e in self._minute_bars_outbox)
        for batch in batches:
            event = batch["event"]; h = _event_hash(event); line_ranges = []; line_indexes = []
            for group in batch["groups"]:
                for idx in group["line_indexes"]:
                    ln = self._minute_bars_lines[idx]; ln["hash"] = h
                    line_ranges.append([ln["start"], ln["end"]]); line_indexes.append(idx)
            if h in self.sent_hashes or h in self.dead_hashes:
                for idx in line_indexes:
                    self._minute_bars_lines[idx]["resolved"] = True
                continue
            if h in pending_hashes:
                continue  # existing outbox entry will retry; lines resolve when it settles
            self._minute_bars_candidates.append({
                "event": event, "hash": h, "lines": line_ranges})
            out_events.append(event)
        return out_events
    def _build_daily_bars_events(self):
        """Scan strategy log incrementally; build bounded daily_bars events (qmt source)."""
        # 增量扫策略日志尾部构建有界日线事件，游标仅 2xx 推进，失败保留以便下一轮重放。
        self._daily_bars_target, self._daily_bars_lines, self._daily_bars_candidates = None, [], []
        self._daily_bars_seen_rows, self._daily_bars_fail_codes, self._daily_bars_pump_seen = [], set(), False
        snap = strategy_log_snapshot(self.strategy_file)
        if not snap: return []
        path = snap[0]; cursor = self.daily_bars_cursor
        try:
            with open(path, "rb") as fh:
                st = os.fstat(fh.fileno()); size, mtime_ns = st.st_size, st.st_mtime_ns
                start = int(cursor.get("offset") or 0)
                if cursor.get("log_path") != path or mtime_ns < int(cursor.get("log_mtime_ns") or 0) or size < start: start = max(0, size - DAILY_BARS_TAIL_WINDOW)
                fh.seek(start); raw = fh.read()
        except OSError:
            return []
        cut = raw.rfind(b"\n")
        if cut < 0: return []
        self._daily_bars_target = {"log_path": path, "log_mtime_ns": mtime_ns,
                                   "offset": start + cut + 1, "updated_at": self._now_fn()}
        lines, groups, offset = [], {}, start
        def _plain(a, b):
            lines.append({"start": a, "end": b, "resolved": True, "hashes": []})
        for raw_line in raw[:cut + 1].splitlines(keepends=True):
            a, b = offset, offset + len(raw_line); offset = b
            text = raw_line.decode("latin-1").rstrip("\r\n")
            if "DAILY_BARS_FAIL " in text:
                for tok in text.split(" "):
                    c = tok[5:].strip().upper() if tok.startswith("code=") else ""
                    if c and _MINUTE_CODE_RE.match(c): self._daily_bars_fail_codes.add(c)
                _plain(a, b)
                continue
            if "DAILY_BARS_PUMP " in text:
                self._daily_bars_pump_seen = True; _plain(a, b)
                continue
            if DAILY_BARS_MARK not in text:
                _plain(a, b)
                continue
            parsed = _parse_daily_bars_line(text)
            key = (parsed["code"], parsed["batch"]) if parsed else None
            group = groups.get(key) if key else None
            if parsed is None or (group is not None and int(group["total"]) != int(parsed["total"])):
                LOG.warning("[uplink] daily_bars malformed log line ignored at=%d" % a)
                _plain(a, b)
                continue
            if group is None:
                group = groups[key] = {"code": parsed["code"], "batch": parsed["batch"], "total": parsed["total"],
                    "chunks": {}, "first": a, "last": b, "line_indexes": []}
            for row in parsed["rows"]:
                item = dict(row); item["code"] = parsed["code"]
                self._daily_bars_seen_rows.append(item)
            group["chunks"][parsed["seq"]] = parsed["rows"]
            group["first"], group["last"] = min(group["first"], a), max(group["last"], b)
            group["line_indexes"].append(len(lines))
            lines.append({"start": a, "end": b, "resolved": False, "hashes": []})
        complete = []
        # 中文：只有 1..total 全部分片到齐的组才可产事件，按 day 升序并校验。
        for key in sorted(groups, key=lambda k: groups[k]["first"]):
            g = groups[key]
            if set(g["chunks"]) != set(range(1, int(g["total"]) + 1)):
                # QMT 原始策略日志偶发把长行写坏（分片缺失/畸形）；若该组之后已有
                # 后续日志行，说明缺失分片不会再补，必须把已见分片标为已解决，否则
                # 游标永远卡在首个坏组，后续整轮日线都不再上行。仍在文件尾的缺片组
                # 保持未解决，等下一次扫描（兼容分片尚在写入中的窗口）。
                if int(g["last"]) < offset:
                    for idx in g["line_indexes"]:
                        lines[idx]["resolved"] = True
                    LOG.warning(
                        "[uplink] daily_bars incomplete batch dropped code=%s batch=%s got=%d/%d"
                        % (g["code"], g["batch"], len(g["chunks"]), int(g["total"])))
                continue
            rows = [r for seq in range(1, int(g["total"]) + 1) for r in g["chunks"][seq]]
            rows.sort(key=lambda r: str(r.get("day") or "")); good, seen, bad = [], set(), False
            for row in rows:
                day, vol = str(row.get("day") or ""), _daily_num(row.get("volume"))
                if day in seen or not _daily_bars_valid_day(day) or vol is None:
                    bad = True
                    break
                seen.add(day)
                if vol > 0.0:
                    item = dict(row); item["code"] = g["code"]; good.append(item)
            if bad or not good:
                for idx in g["line_indexes"]: lines[idx]["resolved"] = True
                LOG.warning("[uplink] daily_bars invalid rows dropped code=%s batch=%s" % (g["code"], g["batch"]))
                continue
            g["rows"] = good; complete.append(g)
        self._daily_bars_lines = lines
        strategy_version = read_version_constant(self.strategy_file) if self.strategy_file else ""
        batches, cur = [], {"rows": [], "line_indexes": []}
        def _flush():
            if cur["rows"]:
                ev = _daily_bars_event_for_rows(self.user_id, strategy_version, cur["rows"], source="qmt")
                if ev is not None: batches.append({"event": ev, "line_indexes": list(cur["line_indexes"])})
        def _poison(g):
            for idx in g["line_indexes"]: lines[idx]["resolved"] = True
            LOG.warning("[uplink] daily_bars invalid row dropped code=%s batch=%s" % (g["code"], g["batch"]))
        def _size(ev):
            return len(json.dumps(ev, ensure_ascii=True, separators=(",", ":")).encode("utf-8"))
        # 中文：按 256 行 / 48KB 切分事件；单行超限整组毒丸标已解决。
        for g in complete:
            for row in g["rows"]:
                trial = cur["rows"] + [row]
                if len(trial) > DAILY_BARS_MAX_ROWS_PER_EVENT and cur["rows"]:
                    _flush(); cur, trial = {"rows": [], "line_indexes": []}, [row]
                ev = _daily_bars_event_for_rows(self.user_id, strategy_version, trial, source="qmt")
                if ev is None:
                    _poison(g)
                    break
                if _size(ev) > DAILY_BARS_MAX_EVENT_BYTES and cur["rows"]:
                    _flush(); cur = {"rows": [], "line_indexes": []}
                    ev = _daily_bars_event_for_rows(self.user_id, strategy_version, [row], source="qmt")
                    if ev is None:
                        _poison(g)
                        break
                if _size(ev) > DAILY_BARS_MAX_EVENT_BYTES:
                    _poison(g)
                    LOG.warning("[uplink] daily_bars single row too large dropped code=%s day=%s" % (g["code"], row.get("day")))
                    break
                cur["rows"].append(row)
                for idx in g["line_indexes"]:
                    if idx not in cur["line_indexes"]: cur["line_indexes"].append(idx)
        _flush(); pending = set(e.get("hash") for e in self._daily_bars_outbox); out = []
        for batch in batches:
            ev, h = batch["event"], _event_hash(batch["event"]); ranges = []
            for idx in batch["line_indexes"]:
                ln = lines[idx]
                if h not in ln["hashes"]: ln["hashes"].append(h)
                ranges.append([ln["start"], ln["end"]])
            if h in self.sent_hashes or h in self.dead_hashes or h in pending: continue
            self._daily_bars_candidates.append({"event": ev, "hash": h, "lines": ranges})
            out.append(ev)
        return out
    def _build_daily_bars_backup_events(self):
        """Box hithink backup degradation entry (isolated; never blocks QMT)."""
        try:
            params = self._baked_params(note_skip=False) or {}; need = params.get("daily_bars_need")
            if params.get("daily_bars_upload_enabled") is not True or not isinstance(need, dict) \
                    or need.get("basis") != "front" or need.get("volume_unit") != "share" \
                    or not isinstance(need.get("items"), list) or not need.get("items"):
                return []
            try:
                from qmt_gateway import box_daily_backup
            except Exception:  # noqa: BLE001
                # 仅在需要 hithink 备份时延迟导入盒端普通进程模块，异常隔离不阻断主 QMT 上行。
                import box_daily_backup
            summary = {"seen_rows": [dict(r) for r in self._daily_bars_seen_rows],
                       "fail_codes": sorted(self._daily_bars_fail_codes),
                       "pump_seen": bool(self._daily_bars_pump_seen), "day": _day_beijing(self._now_fn())}
            rows = box_daily_backup.collect(need, qmt_summary=summary,
                state_dir=os.path.dirname(self.state_path), now_fn=self._now_fn)
            if not isinstance(rows, list) or not rows: return []
            strategy_version = read_version_constant(self.strategy_file) if self.strategy_file else ""
            events, cur = [], []
            def _flush():
                if not cur: return
                ev = _daily_bars_event_for_rows(self.user_id, strategy_version, list(cur), source="hithink")
                if ev is None: return
                h = _event_hash(ev)
                if h in self.sent_hashes or h in self.dead_hashes or any(e.get("hash") == h for e in self._daily_bars_outbox): return
                self._daily_bars_append_outbox(ev, []); events.append(ev)
            for row in rows:
                if not isinstance(row, dict): continue
                trial = cur + [row]
                ev = _daily_bars_event_for_rows(self.user_id, strategy_version, trial, source="hithink")
                if ev is None: continue
                size = len(json.dumps(ev, ensure_ascii=True, separators=(",", ":")).encode("utf-8"))
                if cur and (len(trial) > DAILY_BARS_MAX_ROWS_PER_EVENT or size > DAILY_BARS_MAX_EVENT_BYTES):
                    _flush(); cur = []
                cur.append(row)
            _flush()
            return events
        except Exception as exc:  # noqa: BLE001 - backup must never block uplink
            LOG.warning("[uplink] daily_bars backup unavailable: %s" % exc.__class__.__name__)
            return []
    def _build_sell_obs_snapshot_events(self):
        """扫最新策略日志尾部，取最后一条完整 SELL_OBS_SNAP/SOBF 组作为上行事件。
        失败/重试语义由 cursor 保证：本方法只记录候选 target_offset，真正推进
        发生在 run_once 里事件有了 sent/dead/seen 定论之后。
        """
        self._sell_obs_target = None; snap = strategy_log_snapshot(self.strategy_file)
        if not snap:
            return []
        path, mtime = snap; cursor = self.sell_obs_cursor
        try:
            with open(path, "rb") as fh:
                size = os.fstat(fh.fileno()).st_size; mtime_ns = os.fstat(fh.fileno()).st_mtime_ns
                start = int(cursor.get("offset") or 0)
                if cursor.get("log_path") != path or mtime_ns < int(cursor.get("log_mtime_ns") or 0) \
                        or size < start:
                    start = max(0, size - SELL_OBS_TAIL_WINDOW)
                fh.seek(start); raw = fh.read()
        except OSError:
            return []
        cut = raw.rfind(b"\n")
        if cut < 0:
            return []
        window = raw[:cut + 1]; target = start + cut + 1
        text = window.decode("latin-1")
        candidate = [None]
        state = {"key": None, "parts": None, "total": 0, "order": -1, "broken": None}

        # 收口当前连续分片组：校验前缀/ASCII/sha256[:8] 与逻辑行结构，完整才记为候选。
        def _close_group():
            key = state["key"]; parts = state["parts"]; total = state["total"]
            order = state["order"]
            state["key"] = None; state["parts"] = None; state["total"] = 0; state["order"] = -1
            if key is None or not parts or total < 2 or len(parts) != total:
                return
            body = "".join(parts)
            day, at, ident = key
            if len(body) > SELL_OBS_SNAP_MAX_CHARS:
                return
            if any(ord(ch) < 0x20 or ord(ch) > 0x7e for ch in body):
                return
            if hashlib.sha256(body.encode("ascii")).hexdigest()[:8] != ident:
                repaired = _repair_sobf_body(parts, ident)
                if repaired is None:
                    return
                body = repaired
            if not body.startswith(SELL_OBS_SNAP_MARK):
                return
            parsed = _sell_obs_marker_day_at(body)
            if parsed is None or parsed[0] != day or parsed[1] != at:
                return
            if candidate[0] is None or order > candidate[0][0]:
                candidate[0] = (order, day, at, body)

        # 逐行扫描：连续 SOBF 分片重组成逻辑行，同时保留旧单行候选（行序最晚者胜）。
        lines = text[:-1].split("\n") if text.endswith("\n") else text.split("\n")
        for order, raw_line in enumerate(lines):
            line = raw_line.rstrip("\r")
            pos_sobf = line.rfind(SELL_OBS_FRAG_MARK)
            if pos_sobf >= 0:
                frag = line[pos_sobf:]
                parts = frag.split(" ", 5)
                valid = len(parts) == 6 and parts[0] == "SOBF"
                day = at = ident = ""; idx = total = 0; data = ""
                if valid:
                    day, at, ident, inum, data = parts[1], parts[2], parts[3], parts[4], parts[5]
                    valid = (len(day) == 8 and day.isdigit() and at.isdigit()
                             and len(ident) == 8
                             and all(c in "0123456789abcdef" for c in ident)
                             and len(data) <= SELL_OBS_FRAG_CORRUPT_MAX_DATA
                             and all(0x20 <= ord(c) <= 0x7e for c in data))
                    if valid:
                        pair = inum.split("/")
                        if len(pair) == 2 and pair[0].isdigit() and pair[1].isdigit():
                            idx = int(pair[0]); total = int(pair[1])
                            valid = 1 <= idx <= total <= SELL_OBS_FRAG_MAX_CHUNKS
                        else:
                            valid = False
                if not valid:
                    _close_group()
                    continue
                key = (day, at, ident)
                if state["broken"] == key:
                    continue
                if (state["key"] == key and state["total"] == total
                        and idx == len(state["parts"]) + 1):
                    state["parts"].append(data)
                    state["order"] = order
                    if idx == total:
                        _close_group()
                    continue
                if state["key"] == key:
                    state["broken"] = key
                    _close_group()
                    continue
                _close_group()
                if idx == 1 and total >= 2:
                    state["key"] = key; state["parts"] = [data]
                    state["total"] = total; state["order"] = order
                continue
            _close_group()
            state["broken"] = None
            pos_snap = line.rfind(SELL_OBS_SNAP_MARK)
            if pos_snap < 0:
                continue
            body = line[pos_snap:]
            if len(body) > SELL_OBS_SNAP_MAX_CHARS:
                continue
            if any(ord(ch) < 0x20 or ord(ch) > 0x7e for ch in body):
                continue
            parsed = _sell_obs_marker_day_at(body)
            if parsed is None:
                continue
            day, at = parsed
            if candidate[0] is None or order > candidate[0][0]:
                candidate[0] = (order, day, at, body)
        _close_group()
        self._sell_obs_target = {"log_path": path, "log_mtime_ns": mtime_ns,
                                 "offset": target, "updated_at": self._now_fn()}
        if candidate[0] is None:
            return []
        _order, day, at, snapshot = candidate[0]
        try:
            stamp = _iso_beijing(int(at))
        except (ValueError, OverflowError, OSError):
            self._sell_obs_target = None
            return []
        return [{
            "type": SELL_OBS_SNAPSHOT_TYPE,
            "user_id": self.user_id,
            "day": day,
            "at": stamp,
            "strategy_version": read_version_constant(self.strategy_file) if self.strategy_file else "",
            "snapshot": snapshot,
        }]
    def _build_rule_shadow_hits_events(self):
        """Scan the tail of the latest strategy log for RULE_SHADOW_HITS.
        Only the last complete marker line becomes one event per run. The
        target offset is recorded here and committed by run_once only after
        sent/dead/seen resolution; retry leaves the cursor untouched.
        """
        # 中文：每轮重置目标日志偏移，仅在事件成功写出后由 run_once 提交 cursor。
        self._rule_shadow_hits_target = None; snap = strategy_log_snapshot(self.strategy_file)
        if not snap:
            return []
        path, mtime = snap; cursor = self.rule_shadow_hits_cursor
        try:
            with open(path, "rb") as fh:
                size = os.fstat(fh.fileno()).st_size; mtime_ns = os.fstat(fh.fileno()).st_mtime_ns
                start = int(cursor.get("offset") or 0)
                if cursor.get("log_path") != path or mtime_ns < int(cursor.get("log_mtime_ns") or 0) \
                        or size < start:
                    start = max(0, size - RULE_SHADOW_HITS_TAIL_WINDOW)
                fh.seek(start); raw = fh.read()
        except OSError:
            return []
        cut = raw.rfind(b"\n")
        if cut < 0:
            return []
        window = raw[:cut + 1]; target = start + cut + 1
        text = window.decode("latin-1"); marker = text.rfind(RULE_SHADOW_HITS_MARK)
        if marker < 0:
            self._rule_shadow_hits_target = {"log_path": path, "log_mtime_ns": mtime_ns,
                                             "offset": target, "updated_at": self._now_fn()}
            return []
        line = text[marker:].split("\n", 1)[0].rstrip("\r")
        invalid = (len(line) > RULE_SHADOW_HITS_MAX_CHARS or
                   any(ord(ch) < 0x20 or ord(ch) > 0x7e for ch in line) or
                   not line.startswith(RULE_SHADOW_HITS_MARK))
        tokens = line.split(" ")
        if not invalid and (len(tokens) < 2 or tokens[0] != "RULE_SHADOW_HITS"
                            or tokens[1] != "v=1"):
            invalid = True
        day = ""; at = ""
        if not invalid:
            for token in tokens[2:]:
                if token.startswith("day=") and len(token) == 12 and token[4:].isdigit():
                    day = token[4:]
                elif token.startswith("at="):
                    value = token[3:]
                    if value.isdigit():
                        at = value
            if not day or not at:
                invalid = True
        if invalid:
            self._rule_shadow_hits_target = {"log_path": path, "log_mtime_ns": mtime_ns,
                                             "offset": target, "updated_at": self._now_fn()}
            return []
        try:
            stamp = _iso_beijing(int(at))
        except (ValueError, OverflowError, OSError):
            return []
        self._rule_shadow_hits_target = {"log_path": path, "log_mtime_ns": mtime_ns,
                                         "offset": target, "updated_at": self._now_fn()}
        return [{
            "type": RULE_SHADOW_HITS_TYPE,
            "user_id": self.user_id,
            "day": day,
            "at": stamp,
            "strategy_version": read_version_constant(self.strategy_file) if self.strategy_file else "",
            "snapshot": line,
        }]
    def _build_protective_diag_events(self):
        """增量扫描策略日志里的 PROTECTIVE_* v=1 固定行。"""
        self._protective_diag_target = None
        return _pdu.build_events(self, strategy_log_snapshot, _day_beijing, _iso_beijing)
    def _note_skip(self, kind, reason):
        """把"这一类为什么一个都没发"记进本地状态——missing≠empty 的可取证半边。
        §UPLINK-NOISE（2026-11-23）：同一 `(kind, reason)` 只记一条、count 累计。旧实现
        每条都带 `at` 时间戳，于是 diagnostic 事件的内容每轮都不同（哈希永不重复），; 只要本轮有任何 skip 就每分钟发一条——今天这类事件是纯噪音。
        """
        key = (kind, reason)
        # 防御性：测试/夹具可能绕过 __init__ 直接构造实例（只设 skips），这里补一个空索引。
        if getattr(self, "_skip_index", None) is None:
            self._skip_index = {}
        entry = self._skip_index.get(key)
        if entry is None:
            entry = {"kind": kind, "reason": reason, "count": 0}; self._skip_index[key] = entry
            self.skips.append(entry)
        entry["count"] += 1
    # ---------------- 事件构造（信封字段名逐字镜像 golden/report_fields.json） ----------------
    def _base_event(self, etype):
        """所有事件共有的两键：type + user_id（与 handler._push 同形；Go 归属只信 token）。"""
        return {"type": etype, "user_id": self.user_id}
    def _latest_export(self, kind):
        """在登记的导出根里按文件名形态找该类**最新**一份；找不到返回 None（不猜、不兜底）。
        2026-11-10（PLAN 1.3 第 12 项）：旧姿势 `[root + "/*"]` 只扫一层——
        QMT 把导出落在 D:\\qmt 的 HGT/SGT/Stock **子目录**里，于是所有类别
        file_not_found、脑侧全天 0 事件。改走递归发现（四道准入闸全部复用
        broker_reads，不另起第二套）。
        """
        if not self.export_roots:
            return None
        if self._scan is None:
            # §UPLINK-SINGLE-WALK（2026-11-23）：一轮只遍历一次。四类读数各调一次 discover_exports_recursive 会让同一棵 15.5 万文件的树被走四遍（本机 494 秒）， 单轮比计划任务的 60 秒周期还长。这里按文件名日期剪枝后再走四道准入闸。
            self._scan = broker_reads.discover_exports_recent(
                self.export_roots, self.export_roots,
                today=_day_beijing(self._now_fn()),
                max_age_days=self.export_max_age_days,
                latest_only=True,
                per_dir_kind_limit=DEFAULT_EXPORT_CANDIDATES_PER_KIND)
        hits = [e for e in self._scan if e.kind == kind]
        if not hits:
            return None
        # 2026-11-11 实锤（SGT 空壳顶掉 Stock 真账户）：HGT/SGT 港股通壳账户的 同名导出**只有表头、每分钟刷新**，mtime 永远最新；资金账号过滤救不了它 （过滤只对有数据行的文件说话）。改为**按内容择优**：从新到旧读，第一份 解析出 ≥1 行数据的即用；全空才退回最新一份（合法空语义不丢）。 English: prefer the newest export that actually parses rows; header-only shells refresh constantly and must not shadow the real account file. 2026-12-14 写锁回退：探测时把"可读（含合法空）"的候选按新旧记下来。 0 成交/0 持仓的全空态下，mtime 最新的往往是 HGT/SGT 空壳；正式读撞 QMT 重写 文件的瞬时 PermissionError 时，不能让整类读数随机失明——`_read_kind` 会用 这里记录的可读候选逐个重试。仍走同一 ledger.refresh（半文件骤降判定不变）。
        if not hasattr(self, "_probe_ok"):
            self._probe_ok = {}
        readable = []
        for exp in hits:
            try:
                probe = broker_reads.ReadLedger(kind, source="probe").refresh(exp.path)
                if probe.state in (broker_reads.STATE_OK, broker_reads.STATE_EMPTY):
                    readable.append(exp)
                    if probe.row_count > 0:
                        self._probe_ok[kind] = readable
                        return exp
            except Exception:  # noqa: BLE001 - 读坏的候选跳过，继续找下一份
                continue
        if readable:
            self._probe_ok[kind] = readable
        return readable[0] if readable else hits[0]
    def _ledger_for(self, kind):
        """每类读数一本跨轮账本：半文件骤降判定需要"上一份可信行数"当参照物。"""
        led = self._ledgers.get(kind)
        if led is None:
            led = broker_reads.ReadLedger(kind, source="uplink"); self._ledgers[kind] = led
        return led
    def build_events(self, types=None):
        """按当前导出与已安装版本构造本轮事件清单（positions/account/order/shadow/heartbeat/watch）。
        §HUANGTAI P4：`types` 非空时只保留指定类型（T10 只发 holdings_watch,carrier_shadow）。
        过滤发生在构造之后、去重之前——T8 与 T10 共用同一份 .uplink.lock 与同一本哈希账，; 两类任务谁先跑都不会互相顶掉；T10 永远不发 fills。
        每一类都独立走"缺→不发并记原因 / 半文件→不发 / 空→可发"三态，任何一类意外都不; 拖累其它类（单类读数坏掉是常态，全轮陪葬才是事故）。
        2026-11-13 §C3：本轮若发生过任何 skip（file_not_found / parse_fail / 资金账号
        不匹配…），追加一条 diagnostic 观测事件——旧实现这些原因只躺在盒子本地状态里，
        云端完全静默，#5 的四候选根因因此迟迟无法定案。diagnostic 只观测不落账（Go 侧
        case diagnostic 只留痕），没有 skip 时整条不发（常态零噪音）。
        2026-11-23 §UPLINK-NOISE：skip 清单按 (kind, reason) 去重且不带 `at`，diagnostic
        进 dedupable 集合 ⇒ 状态不变就只发一次（旧形状每轮一个新时间戳，等于每分钟刷屏）。
        """
        # §UPLINK-SINGLE-WALK：每轮重置一次候选清单，四类读数共享同一份扫描结果。
        self._scan = None; wanted = set(str(t) for t in types) if types else None
        def keep(etype):
            return wanted is None or etype in wanted
        events = []
        if keep("positions"):
            events.extend(self._build_positions_event())
        if keep("account"):
            events.extend(self._build_account_event())
        if keep("order"):
            events.extend(self._build_order_events())
        if keep("trade"):
            events.extend(self._build_fill_events())
        # §HUANGTAI P4：holdings_watch 只在 T10 显式点名时构造——T8 保持原四类+fills 的节拍，避免两枚任务各发一份成交派生观测行（同一件事两个哈希）。
        if wanted is not None and "holdings_watch" in wanted:
            events.extend(self._build_holdings_watch_events())
        if keep("carrier_shadow"):
            if self.shadow_mode == SHADOW_MODE_RECONSTRUCT:
                events.extend(self._build_shadow_reconstructed())
            else:
                events.extend(self._build_shadow_events())
        if keep("heartbeat"):
            hb = self._build_heartbeat()
            if hb is not None:
                events.append(hb)
        # SELL-OBS-HOTRELOAD: T8 不带 --types 时自动包含；T10 显式点名才发。
        if not types or SELL_OBS_SNAPSHOT_TYPE in types:
            events.extend(self._build_sell_obs_snapshot_events())
        # RULE-SHADOW-HITS-CLOUD: T8 includes by default; T10 explicit --types only.
        if not types or RULE_SHADOW_HITS_TYPE in types:
            events.extend(self._build_rule_shadow_hits_events())
        # PROTECTIVE-WATERLINE: T8 includes by default; T10 explicit --types only.
        if not types or PROTECTIVE_DIAG_TYPE in types:
            events.extend(self._build_protective_diag_events())
        if not types or SIGNAL_HEAT_TYPE in types:
            events.extend(self._build_signal_heat_events())
        # MINUTE-K-BOX: T8 includes by default; T10 explicit --types excludes it.
        if keep(MINUTE_BARS_TYPE):
            events.extend(self._build_minute_bars_events())
        # DAILY-BARS-BOX: T8 includes by default; T10 explicit --types excludes it.
        if keep(DAILY_BARS_TYPE):
            events.extend(self._build_daily_bars_events())
            # D9 (2026-12-30): hithink 备份事件默认关；QMT 主事件顺序/去重不变。
            if _daily_bars_hithink_backup_enabled():
                events.extend(self._build_daily_bars_backup_events())
        if wanted is not None:
            events = [e for e in events if e.get("type") in wanted]
        if self.skips and keep("diagnostic"):
            # §UPLINK-NOISE（2026-11-23）：diagnostic 携带**当前全部**去重 skip（kind/reason/count）， 不带 `at`。内容只在"类别集合变化"时才变（哈希对 count 不敏感，见 _event_hash）， 所以状态不变就只发一次，而不是每分钟一条。
            events.append({
                "type": "diagnostic",
                "user_id": self.user_id,
                "skips": [dict(s) for s in self.skips],
            })
        return events
    def _read_kind(self, kind):
        """发现→账本刷新→返回 (rows, ReadResult)；rows=None 即"这类不发"。
        三态处置逐条对齐 broker_reads 的边界 2/3（missing≠empty、半文件保留旧值不上新）：
          * missing / parse_fail / unsupported ⇒ **一个事件都不发**并把原因记进本地状态；
            半文件时上一份可信读数早已按当时内容发过（去重账挡重复），绝不把旧值重贴成新读数。
          * empty（文件在而零行）⇒ rows=[] 返回——这是合法的"空读数"，positions 据此
            可以发空快照（Go 侧还有市值/本地持仓两道守卫兜最后），与 missing 结构性不同。
          * ok ⇒ rows 为本次解析结果。
        """
        exp = self._latest_export(kind)
        if exp is None:
            self._note_skip(kind, "file_not_found")
            return None, None
        led = self._ledger_for(kind)
        result = led.refresh(exp.path)  # refresh 把本次 ReadResult 原样回传（行数参照从账本取）
        # 写锁回退：探测阶段已证实可读的另一份候选，在正式读撞 read_error 时可重试一次。
        fallbacks = getattr(self, "_probe_ok", {}).get(kind) or []
        if result.state == broker_reads.STATE_PARSE_FAIL and "read_error" in str(result.reason):
            for cand in fallbacks:
                if cand.path == exp.path:
                    continue
                retried = led.refresh(cand.path)
                if retried.state in (broker_reads.STATE_OK, broker_reads.STATE_EMPTY):
                    result = retried
                    break
        if result.state in (broker_reads.STATE_MISSING,
                            broker_reads.STATE_PARSE_FAIL,
                            broker_reads.STATE_UNSUPPORTED):
            self._note_skip(kind, "%s:%s" % (result.state, result.reason))
            return None, result
        rows = self._filter_fund_account(kind, result.rows)
        if rows is None:
            return None, result
        return rows, result
    def _filter_fund_account(self, kind, rows):
        """按「资金账号」列过滤出主账户自己的行（2026-11-10，PLAN 1.3 第 12 项）。
        HGT/SGT 是港股通空壳账户的导出，与 A 股主账户同名前缀文件并存：
        只按 mtime 挑"最新一份"会让空壳顶掉主账户数据。未配置
        uplink_fund_account（单目录部署）或行里没有该列时不做任何过滤——
        过滤只在两边都能对得上号时才说话。全部行都不匹配 ⇒ 视同 missing
        （"这份文件不是我们账户的"），一个事件都不发并记原因。
        """
        if not self.fund_account:
            return rows
        if not rows:
            return rows
        if not any(str(r.get("fund_account") or "").strip() for r in rows):
            return rows  # 这类导出没有资金账号列：无从过滤，不猜
        mine = [r for r in rows
                if str(r.get("fund_account") or "").strip() == self.fund_account]
        if not mine:
            self._note_skip(kind, "fund_account_mismatch:expected=%s" % len(rows))
            return None
        return mine
    def _stamp_of(self, result):
        """导出文件 mtime → RFC3339 北京串（进 data_ts/at 让 Go 按新鲜度裁决，不自造时钟）。"""
        if result is not None and result.asof:
            return _iso_beijing(result.asof)
        return _iso_beijing(self._now_fn())
    def _build_positions_event(self):
        rows, result = self._read_kind("positions")
        if rows is None:
            return []  # missing/parse_fail：一个事件都不发，原因已在 state 里
        out = self._base_event("positions")
        out["synced"] = True  # 导出文件是柜台已同步会话的产物；未同步会话导不出对账单
        out["data_ts"] = self._stamp_of(result); mapped = []
        for row in rows:
            code = normalize_code(row.get("symbol"))
            if not code:
                self._note_skip("positions", "bad_code_row:%r" % (row.get("symbol"),))
                continue  # 认不出市场的行整行丢弃——猜后缀会把票落到别的交易所账上
            qty = int(row.get("qty") or 0)
            def _fnum(value):
                try:
                    return float(value)
                except (TypeError, ValueError):
                    return 0.0
            cost = _fnum(row.get("cost_price"))
            r = {"ts_code": code, "name": str(row.get("name") or ""),
                 "qty": qty, "user_id": self.user_id,
                 # 2026-11-13: cost/amount/highest/anchor were missing entirely, so every reconciled row landed with cost_price=0. The Go side only back-fills a zero local cost, so it could never recover.
                 "cost_price": cost,
                 "amount": round(qty * cost, 2),
                 "highest_price": _fnum(row.get("highest_price"))}
            anchor = row.get("anchor_price")
            if anchor not in (None, ""):
                r["anchor_price"] = _fnum(anchor)
            # can_use_qty：导出有"可用数量"才带（*int 语义，缺键=nil=未知，绝不拿 0 冒充"不可卖"）
            if row.get("usable_qty") not in (None, ""):
                try:
                    r["can_use_qty"] = int(row.get("usable_qty"))
                except (TypeError, ValueError):
                    pass
            if row.get("updated_at"):
                r["updated_at"] = str(row.get("updated_at"))
            mapped.append(r)
        out["positions"] = mapped
        return [out]
    def _build_account_event(self):
        rows, result = self._read_kind("asset")
        if rows is None:
            return []
        if not rows:
            # 资产文件在而零行：拿不到任何资产键＝没有可报事实，与 positions 不同（这里没有 "空仓"这种合法空语义——空资产行发过去会被 Go 判 empty asset 回 400 进死信刷屏）。
            self._note_skip("asset", "empty_asset_rows")
            return []
        row = rows[0]; asset = {}
        total = _to_float(row.get("total_assets")); cash = _to_float(row.get("usable_cash"))
        mv = _to_float(row.get("market_value"))
        if total is not None:
            asset["total_asset"] = total
        if cash is not None:
            asset["cash"] = cash
        if mv is not None:
            asset["market_value"] = mv
        # frozen_cash：导出没有这列（多数对账单如此），按恒等式 总资产-可用-市值 推导； 推成负数说明三数不同源/不同刻，宁可不报这个键也不报一个假的冻结额。
        if None not in (total, cash, mv):
            frozen = round(total - cash - mv, 2)
            if frozen >= 0:
                asset["frozen_cash"] = frozen
        if not asset:
            self._note_skip("asset", "no_asset_keys")
            return []
        out = self._base_event("account"); out["synced"] = True
        out["data_ts"] = self._stamp_of(result); out["asset"] = asset
        return [out]
    def _build_order_events(self):
        rows, result = self._read_kind("orders")
        if rows is None:
            return []
        events = []; stamp = self._stamp_of(result)
        # §ORDER-STAMP（2026-12-16）：行内日期优先，文件名日期是第二源；过期导出行**照发真实日期** （不 skip、不改写成今天）——跳过会让盒子离线那天的成交永久丢失，重复投递由云端幂等键吃掉。
        exp_day = broker_reads.export_date_of(result.file_name) if result else ""
        for row in rows:
            biz = _row_business(row)
            if biz:
                # §UPLINK-NOISE（2026-11-23）：申购/配售/中签/红利/转股/回售行不是股票代码， 分类必须排在 normalize_code 之前，否则 754163（圣晖申购）每轮都记一条 bad_code_row 噪音。这类行本来就不会被上报，"少报"的风险为零。
                self._note_skip("orders", "subscription_row:%s" % (row.get("symbol"),))
                continue
            code = normalize_code(row.get("symbol"))
            if not code:
                self._note_skip("orders", "bad_code_row:%r" % (row.get("symbol"),))
                continue
            order_id = str(row.get("order_id") or "").strip()
            if not order_id:
                # Go 对缺 order_id 的委托回报是显式 400 拒收（§F5：主键缺失无法幂等落行）。 与其发一条注定进死信的，不如本地记原因——这也是"缺就别说"的一致取向。
                self._note_skip("orders", "row_without_order_id")
                continue
            out = self._base_event("order"); out["order_id"] = order_id
            out["code"] = code; out["side"] = _side_word(row.get("side"))
            out["status"] = str(row.get("status") or "").strip()
            out["price"] = _to_float(row.get("price")) or 0.0
            # §ORDER-QTY（2026-12-16）：委托量取 order_qty（委托量列），老导出没有该列才回退 qty。 落 0 只记 skip 原因、不丢行（申购行要能看见），云端据此在途单才占额度。
            qty_val = _to_float(row.get("order_qty"))
            if qty_val is None or qty_val <= 0:
                qty_val = _to_float(row.get("qty"))
            out["qty"] = int(qty_val or 0)
            if out["qty"] <= 0:
                self._note_skip("orders", "row_without_order_qty")
            out["signal_id"] = ""  # 柜台导出不含信号归因；Go 走 ext:<order_id> 占位键（§F5）
            out["reason"] = ""
            # §TRADE-LEDGER（2026-11-13）：委托备注随行上行（唯一战法归因源，审计与 在途单归因可查；成交腿同字段，Go 反解同一条 carrierRemarkStrategy 链）。
            out["remark"] = str(row.get("remark") or "").strip()
            # §ORDER-ATTR（2026-12-15）：委托腿与成交腿同口径回显决策价。备注里由载体写入 "p<price*100>" 段；缺段=0.0（Go 侧 omitempty 当"未捕获"，不是"捕获为 0"）。
            out["signal_price"] = _remark_sig_price(out["remark"])
            # §ORDER-STAMP：行内日期 → 文件名日期 → 批次 stamp 三级兜底；缺日期才退回 stamp。
            row_day = (broker_reads.norm_day(row.get("date")) or exp_day
                       or broker_reads.norm_day(row.get("time")))
            out["created_at"] = broker_reads.join_stamp(row_day, row.get("time")) or stamp
            out["at"] = stamp; events.append(out)
        return events
    def _build_fill_events(self):
        """§TRADE-LEDGER（2026-11-13）：成交导出 → type=trade 事件（D-B 缺口的补腿）。
        背景：载体自闭环（QMT 内置策略）的成交此前**根本不上云**——handler.py 网关腿
        跑在 QMT 进程内（11-05 起禁网已死），fills 导出有解析器（broker_reads "fills"）
        却没有 builder。实测 2026-11-13：gz fills 表当日 0 行。台账（交易结果记录）以; 成交腿为地基，本 builder 补上这条腿。
        行字段：成交价/成交数量/成交金额/成交时间/成交编号/委托号/投资备注（备注经; broker_reads 新映射，供 Go 反解战法归因）。柜台导出无费用列 → 不发（Go 按 0
        落，与旧格式兼容）；signal_id 恒空串（导出无信号归因，Go 按 remark 反解）。
        成交行带证券名称（broker_reads 的 name 别名，缺列/空值恒发空串）——只供台账
        展示读取，绝不进幂等锚（锚仍是 trade_id / (order_id,traded_at,price,qty)）。
        幂等锚 = 成交编号（Go ApplyRealFill §M4 trade_id 判重先行，重放不双记）。
        English: build type=trade events from the fills export — the missing uplink leg
        that feeds the per-fill trade ledger; remark rides along for strategy attribution.
        """
        rows, result = self._read_kind("fills")
        if rows is None:
            return []
        # §510: rebuild the quarantine snapshot from the current source rows every run;
        # a fixed row (hash changed) is no longer quarantined and becomes a normal event.
        self.quarantined = []
        events = []; stamp = self._stamp_of(result)
        # §ORDER-STAMP（2026-12-16）：成交腿同样用行内日期列，文件名日期作第二源。
        exp_day = broker_reads.export_date_of(result.file_name) if result else ""
        for row in rows:
            biz = _row_business(row)
            if biz:
                # 红利/转股/回售这类非买卖成交行没有可交易代码，先分类再校验（与 orders 同口径）。
                self._note_skip("fills", "subscription_row:%s" % (row.get("symbol"),))
                continue
            code = normalize_code(row.get("symbol"))
            if not code:
                self._note_skip("fills", "bad_code_row:%r" % (row.get("symbol"),))
                continue
            # §510 §UPLINK-NONFINITE-QUARANTINE: inf/nan price/qty/amount rows go to a
            # local replayable quarantine instead of becoming illegal JSON -> 400 -> dead.
            if any(_nonfinite(row.get(k)) for k in ("price", "qty", "amount")):
                blob = json.dumps(row, sort_keys=True, ensure_ascii=True, default=str)
                self.quarantined.append({"hash": hashlib.sha256(blob.encode("utf-8")).hexdigest(),
                                         "row": blob[:400], "reason": "nonfinite_value"})
                self._note_skip("fills", "nonfinite_value_quarantined")
                continue
            out = self._base_event("trade")
            out["order_id"] = str(row.get("order_id") or "").strip(); out["code"] = code
            # §TRADE-LEDGER-NAME：证券名称随成交上行（导出缺列/空值时恒发空串， 键集与 golden 逐字一致）；只供台账展示，绝不参与任何幂等/判重锚。
            out["name"] = str(row.get("name") or "").strip()
            out["side"] = _side_word(row.get("side"))
            out["price"] = _to_float(row.get("price")) or 0.0
            out["qty"] = int(_to_float(row.get("qty")) or 0)
            out["amount"] = _to_float(row.get("amount")) or 0.0
            # §ORDER-STAMP：成交日期随行上行；昨日成交落昨日（重发由 trade_id 唯一键去重）。
            row_day = (broker_reads.norm_day(row.get("date")) or exp_day
                       or broker_reads.norm_day(row.get("time")))
            out["traded_at"] = broker_reads.join_stamp(row_day, row.get("time")) or stamp
            out["trade_id"] = str(row.get("fill_id") or "").strip()
            out["remark"] = str(row.get("remark") or "").strip()
            # SIGNAL-ATTRIBUTION (2026-12-03): echo the decision price the carrier wrote into the remark as "p<price*100>". Absent segment => key omitted (never 0), so the cloud can tell "not captured" from "captured as zero". Always emit the key (0.0 when the segment is absent): the golden contract pins the emitted key set, and Go treats 0 as "not captured" via omitempty.
            out["signal_price"] = _remark_sig_price(out["remark"])
            out["signal_id"] = ""  # 导出无信号归因；Go 按 remark 反解（§TRADE-LEDGER）
            out["at"] = stamp
            if out["qty"] <= 0 or out["price"] <= 0:
                self._note_skip("fills", "zero_price_or_qty_row")
                continue
            events.append(out)
        return events
    # ---------------- §CARRIER-SHADOW：载体影子判定（5 日对照窗口的分子） ----------------
    def _read_shadow_rows(self):
        """读执行器本地账本里**今天**的 shadow 决策；返回 rows（可能为空）或 None（这类不发）。
        三态与 broker_reads 边界 2 同源，一个都不许折：
          * 账本文件不存在 / 打不开 / 没有 shadow_decisions 表（11-05 之前建的旧账本）
            ⇒ **一个事件都不发**并记原因——"这台机器的载体还不会记账"与"今天没有影子决策"; 是两种完全不同的修复（前者换载体，后者等盘中）；
          * 表在而今天零行 ⇒ 同样**一个都不发**并记 no_rows_today（硬规则 2：今天没有行就
            不许把"空列表"发出去——Go 侧一旦收下空批次，那一天就会被对照表当成"报过的一天"，; 5 日窗口能被一串静默日自己凑满）；
          * 今天有行 ⇒ 原样返回。
        只读连接（mode=ro）：这条腿对执行器账本**只有读**的权力，写一次就把幂等键的; 真源从执行器挪到了上行腿，那是两本账。
        """
        if not self.shadow_db:
            self._note_skip("shadow", "journal_not_configured")
            return None
        if not os.path.exists(self.shadow_db):
            self._note_skip("shadow", "journal_missing")
            return None
        try:
            conn = _sqlite_readonly(self.shadow_db)
        except Exception as exc:  # noqa: BLE001 — 打不开＝这类不发，原因写清、绝不发空
            self._note_skip("shadow", "journal_unreadable:%s" % type(exc).__name__)
            return None
        try:
            day = _day_beijing(self._now_fn()); has = conn.execute(
                "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='shadow_decisions'"
            ).fetchone()
            if not has or int(has[0] or 0) == 0:
                # 旧载体建的账本：它压根没这枚表。报"今天零条"是假话（今天到底有没有跑过 一轮判定，这张表回答不了），必须报"这台机器的载体还不会记影子账"。
                self._note_skip("shadow", "journal_table_absent")
                return None
            rows = conn.execute(
                "SELECT day, short_code, symbol, kind, side, qty, price, amount, judgement,"
                " first_ts, last_ts FROM shadow_decisions WHERE day = ?"
                " ORDER BY first_ts, short_code", (day,)).fetchall()
            if not rows:
                self._note_skip("shadow", "no_rows_today")
                return None
            return rows
        except Exception as exc:  # noqa: BLE001 — 查询失败同样是一个都不发（不发≠空发）
            self._note_skip("shadow", "journal_query_failed:%s" % type(exc).__name__)
            return None
        finally:
            conn.close()
    def _build_shadow_events(self):
        """把今天的影子决策打成 carrier_shadow 事件（可分批），每批的 at 由内容推出。
        为什么 `at` 不能取当前时钟：硬规则 4 的幂等基线是**内容哈希**，at 一进哈希就成了
        墙钟，每轮都产生新哈希——同一份没变的账本会被反复重发（洪泛决策机），
        而那正是"重启后不许重灌"要防的形状。取本批最新的 decided_at：账本不变⇒事件不变⇒
        去重账挡下（与 _canonical_hash 那段注释同一判据）。
        分批（shadow_max_rows）只为单个体积：行数封顶在 Go 侧的 carrierShadowMaxRows，
        超上限它整条 400（毒丸可见、不静默截断），所以上行侧必须先切好。
        """
        rows = self._read_shadow_rows()
        if rows is None:
            return []
        mapped = []
        for r in rows:
            code = normalize_code(r[2])
            if not code:
                # 认不出交易所的行整行丢弃（猜后缀会把票落到别的交易所账上，与 positions 同口径）
                self._note_skip("shadow", "bad_code_row:%r" % (r[2],))
                continue
            row = {"day": str(r[0]), "ts_code": code, "kind": str(r[3] or ""),
                   "side": str(r[4] or ""), "short_code": str(r[1] or ""),
                   "qty": int(r[5] or 0), "price": float(r[6] or 0.0),
                   "decided_at": _iso_beijing(float(r[10] or 0.0))}
            if not row["kind"] or not row["short_code"]:
                # Go 侧逐行拒收的就是这两枚（空种类进不了任何一格、空短码会互相覆盖）， 与其发一条注定被摘掉的，不如本地记原因——与 order 缺 order_id 那条同处置。
                self._note_skip("shadow", "row_without_kind_or_short_code")
                continue
            if r[7] is not None:
                row["amount"] = float(r[7])  # 缺＝载体没给金额（卖出信号常如此），绝不写 0
            note = shadow_judgement_note(r[8])
            for key in ("market_scale", "target_scale"):
                if note.get(key) is not None:
                    row[key] = note[key]
            if note.get("sizing_note"):
                row["sizing_note"] = note["sizing_note"]
            mapped.append(row)
        if not mapped:
            # 有行但全被摘掉：这一类**不发**（发了就是空批次，Go 侧按纪律 400）。 原因已经逐条记在 bad_code_row/row_without_kind 里，这里再补一条汇总， 让 dry-run 那一屏看得见"表里有 N 行但一条都没报"这种最难自查的形态。
            self._note_skip("shadow", "all_rows_rejected")
            return []
        events = []; size = max(1, int(self.shadow_max_rows or 1))
        for start in range(0, len(mapped), size):
            chunk = mapped[start:start + size]; out = self._base_event("carrier_shadow")
            # 批内 decided_at 字典序取最大＝内容派生的"这批最新的判定时刻"，重跑同一份账本必同值。
            out["at"] = max(str(c.get("decided_at") or "") for c in chunk); out["shadow"] = chunk
            events.append(out)
        return events
    # ---------------- §HUANGTAI P3/P4：判定证据重建 + 10s 持仓观测 ----------------
    def _baked_params(self, note_skip=True):
        """读盒上已烘的 PARAMS（tp_plan/signal_codes/观察窗参数）真源。
        只读、缺文件返回空 dict；不 import、不执行。这里读的是**同一份**烘参文件，
        载体行为与重建证据不会各用一套数——这是"判定证据重建"能成立的前提。
        note_skip=False 供心跳身份腿使用：读不到时只报 -1，不污染影子账本的 skip 计数。
        """
        path = self.params_path
        if not path:
            if note_skip:
                self._note_skip("shadow", "params_not_configured")
            return {}
        try:
            stamp = (path, os.path.getmtime(path))
            if self._params_cache and self._params_cache[0] == stamp:
                return self._params_cache[1]
            with open(path, "r", encoding="utf-8") as fh:
                doc = json.load(fh)
            params = doc.get("params") if isinstance(doc, dict) else None
            if not isinstance(params, dict):
                raise ValueError("params_not_object")
            # 现网盒子上的 local_executor_params.json 是 11-08 安装包里的旧静态文件， 真正每一轮在跑的 PARAMS 烘在已安装策略文件里（build_local_executor 注入）。 缺 tp_plan/signal_codes 时从**那份策略文件**用 ast.literal_eval 只读取出， 不 import、不 exec——读别人的构建产物不等于执行它。
            if not params.get("tp_plan") and self.strategy_file:
                try:
                    # 盒上策略是 GBK/UTF-8 混排的构建产物：只读 PARAMS 字面量， 用 errors=replace 过编码噪音（不做 import，读坏了就弃权）。
                    with open(self.strategy_file, "r", encoding="utf-8",
                              errors="replace") as sf:
                        tree = ast.parse(sf.read(), filename=self.strategy_file)
                    for node in tree.body:
                        targets = node.targets if isinstance(node, ast.Assign) else []
                        if any(isinstance(t, ast.Name) and t.id == "PARAMS" for t in targets):
                            baked = ast.literal_eval(node.value)
                            if isinstance(baked, dict):
                                params = dict(baked)
                                break
                except (OSError, ValueError, SyntaxError) as exc:
                    if note_skip:
                        self._note_skip("shadow", "baked_params_unreadable:%s" % type(exc).__name__)
            self._params_cache = (stamp, params)
            return params
        except (OSError, ValueError) as exc:
            if note_skip:
                self._note_skip("shadow", "params_unreadable:%s" % type(exc).__name__)
            return {}
    def _shadow_kind(self, short, params):
        """短码 → 规则种类：读烘参 signal_codes（烘参是 name→code，这里反转一次），不写第二份表。"""
        raw = (params or {}).get("signal_codes") or {}
        inverse = {str(v): str(k) for k, v in raw.items()}; text = str(short or "")
        for code in sorted(inverse, key=len, reverse=True):
            if text.startswith(code) and text[len(code):].isdigit():
                return inverse[code]
        return ""
    def _build_shadow_reconstructed(self):
        """从 broker 导出重建**今天已发生的**载体判定证据（不是内部 _STATE 的原样导出）。
        数据源三件：orders/fills 导出（事实）、委托备注中段（载体写下的 l/r 证据）、
        已烘 tp_plan/PARAMS（判定输入）。只把柜台能证实的事写成一行：
          * 委托/成交流里带合法短码 ⇒ 一行 carrier_shadow，kind 由烘参 signal_codes 反解；
          * 理由段 r<reason>（tp/rebound/requote/below_cost）原样进 sizing_note，绝不反推
            未发生的判定；
          * 成本闸证据用烘参 tp_plan 的 cost 与成交价对账，只标 below_cost，不编行情。
        每行 sizing_note 带 source=reconstructed，前端据此把它与载体原生影子账分开。
        """
        day = _day_beijing(self._now_fn()); params = self._baked_params()
        raw_codes = (params or {}).get("signal_codes") or {}
        codes = {str(v): str(k) for k, v in raw_codes.items()}
        tp_rows = ((params or {}).get("tp_plan") or {}).get(day) or {}
        if not isinstance(tp_rows, dict):
            tp_rows = {}
        rows = []; seen = set()
        for kind_export in ("orders", "fills"):
            # §ORDER-STAMP（2026-12-16）：影子重建与订单/成交腿同一套日期口径—— 行内日期优先、文件名日期兜底；同一 (day, short) 不再把昨日判定记成今天。
            exported, result = self._read_kind(kind_export)
            if exported is None:
                continue  # missing/半文件在本类已记原因，不用空批次冒充"今天没判定"
            exp_day = broker_reads.export_date_of(result.file_name) if result else ""
            for raw in exported:
                # §ORDER-QTY：影子账本的 qty 按导出来源分腿——orders 腿是委托量（order_qty）， fills 腿是成交数量（qty）；旧实现两腿共用 raw.get("qty") 会让成交腿读成委托量。
                if kind_export == "orders":
                    qty_val = _to_float(raw.get("order_qty"))
                    if qty_val is None:
                        qty_val = _to_float(raw.get("qty"))
                else:
                    qty_val = _to_float(raw.get("qty"))
                row_day = (broker_reads.norm_day(raw.get("date")) or exp_day
                           or broker_reads.norm_day(raw.get("time")))
                row_stamp = broker_reads.join_stamp(row_day, raw.get("time"))
                short, limit_src, reason = _shadow_remark_parts(raw.get("remark"), codes)
                if not short:
                    continue
                code = normalize_code(raw.get("symbol"))
                if not code:
                    self._note_skip("shadow", "reconstruct_bad_code")
                    continue
                # 同一 (day, short) 每批只发一行：fills 比 orders 更接近"真下了单"，后来覆盖。
                key = short; plain = code.split(".", 1)[0]
                plan_row = tp_rows.get(plain) or {}; basis = _to_float(plan_row.get("cost"))
                px = _to_float(raw.get("price"))
                note = ["source=reconstructed", "evidence=%s" % kind_export]
                if reason:
                    note.append("reason=%s" % reason)
                if limit_src:
                    note.append("limit_src=%s" % limit_src)
                if basis and px is not None and px > 0:
                    note.append("cost_gate=%s" % ("below_cost" if px <= basis else "above_cost"))
                    note.append("basis=%s" % basis)
                row = {
                    "day": row_day or day,
                    "ts_code": code,
                    "kind": self._shadow_kind(short, params) or "carrier_signal",
                    "side": "sell" if "卖" in str(raw.get("side") or "") or
                            str(raw.get("side") or "").lower() in ("sell", "s") else "buy",
                    "short_code": short,
                    "qty": int(qty_val or 0),
                    "price": float(px or 0.0),
                    # epoch 秒（decided_ts）：Go 侧按 RFC3339 落库，转换只在这一处做。 §ORDER-STAMP：先 join_stamp(行内日期,时刻) 再转 epoch——旧实现把 HH:MM:SS 直接当绝对时刻，同一批行会被记成"今天同一秒"。
                    "decided_at": _iso_beijing(
                        _row_ts_epoch(row_stamp, self._now_fn()) if row_stamp else self._now_fn()
                    ),
                    "sizing_note": " ".join(note)[:200],
                }
                if raw.get("amount") is not None:
                    amt = _to_float(raw.get("amount"))
                    if amt is not None:
                        row["amount"] = amt
                if key in seen:
                    for i, old in enumerate(rows):
                        if old["short_code"] == key:
                            rows[i] = row
                            break
                else:
                    seen.add(key); rows.append(row)
        if not rows:
            self._note_skip("shadow", "reconstruct_no_rows")
            return []
        self._note_skip("shadow", "reconstruct_rows=%d" % len(rows)); events = []
        size = max(1, int(self.shadow_max_rows or 1))
        for start in range(0, len(rows), size):
            chunk = rows[start:start + size]; out = self._base_event("carrier_shadow")
            out["at"] = max(str(c.get("decided_at") or "") for c in chunk); out["shadow"] = chunk
            events.append(out)
        return events
    def _build_holdings_watch_events(self):
        """§HUANGTAI P4：只从**成交证据**派生持仓观测行（不编造逐笔行情）。
        broker 导出没有 tick/high/low，云端行情在普通 Python 上行腿里也拿不到；
        所以这里只发成交派生行（price_source=fill），价格就是成交价，high/low 缺席
        记 0（Go 侧把 0 读成"未取到"，不是"今天最高价是 0"）。没有成交就不发。
        """
        rows, _result = self._read_kind("fills")
        if rows is None:
            return []
        day = _day_beijing(self._now_fn()); params = self._baked_params()
        tp_rows = ((params or {}).get("tp_plan") or {}).get(day) or {}
        if not isinstance(tp_rows, dict):
            tp_rows = {}
        events = []
        for raw in rows:
            code = normalize_code(raw.get("symbol"))
            if not code:
                self._note_skip("holdings_watch", "bad_code_row")
                continue
            px = _to_float(raw.get("price"))
            if px is None or px <= 0:
                self._note_skip("holdings_watch", "missing_price")
                continue
            plain = code.split(".", 1)[0]; plan = tp_rows.get(plain) or {}
            basis = _to_float(plan.get("cost")); peak = _to_float(plan.get("peak"))
            tp_pct = _to_float(plan.get("tp_pct"))
            stop_ratio = _to_float(params.get("stop_loss_ratio"))
            open_px = _to_float(plan.get("open_price")) or basis
            line_tp = round(peak * (1 - tp_pct / 100.0), 4) if peak and tp_pct else 0.0
            line_sl = round(open_px * stop_ratio, 4) if open_px and stop_ratio else 0.0
            decided_ts = _row_ts_epoch(raw.get("time"), self._now_fn())
            ts_text = _iso_beijing(decided_ts); out = self._base_event("holdings_watch")
            out.update({
                "code": code,
                "ts": ts_text,
                "at": ts_text,
                "last": px,
                "vwap": 0.0,          # 导出没有均价列：0=未取到，不编造
                "day_high": 0.0,      # 同上
                "day_low": 0.0,
                "cost": basis or 0.0,
                "line_tp": line_tp,
                "line_sl": line_sl,
                "qty": int(_to_float(raw.get("qty")) or 0),
                "confirm_state": "fill",
                "price_source": WATCH_PRICE_FILL,
            }); events.append(out)
        if not events:
            self._note_skip("holdings_watch", "no_rows")
        return events
    def _build_heartbeat(self):
        """心跳带版本三件套：已装内置策略版本（进信封 strategy_version）+ 执行器/本模块
        自身版本与指纹（进 reason，ASCII 键值串）。策略文件读不到时 strategy_version 缺席
        ——Go 的"空不覆盖已知"纪律保证这不会把已知的旧版本抹掉。
        §BOX-HEARTBEAT（2026-11-23）：另带 `client_proc`（running/stopped/unknown）与
        `strategy_log_at/strategy_log_age_sec`（最近一份 XtClient_FormulaOutput 日志的
        mtime）。这两枚是 owner 要求"不用 RDP 也能知道 QMT 开没开、策略在不在说话"的
        直接读数；日志读不到就整键缺席（missing≠empty：不许拿心跳时间冒充日志时间）。
        """
        ver = read_version_constant(self.strategy_file) if self.strategy_file else ""
        if self.strategy_file and not ver:
            self._note_skip("strategy_version", "file_missing_or_no_constant")
        exec_ver = read_version_constant(self.executor_file)
        exec_fp = file_fingerprint(self.executor_file)
        own_fp = file_fingerprint(os.path.abspath(__file__)); now_ts = self._now_fn()
        out = self._base_event("heartbeat"); out["at"] = _iso_beijing(now_ts)
        if ver:
            out["strategy_version"] = ver
        if self.client_exe:
            out["client_proc"] = client_process_state_by_path(
                self.client_exe, self._proc_runner)
        else:
            out["client_proc"] = client_process_state(self.client_process, self._proc_runner)
        snap = strategy_log_snapshot(self.strategy_file)
        if snap is not None:
            out["strategy_log_at"] = _iso_beijing(snap[1])
            out["strategy_log_age_sec"] = max(0, int(now_ts - snap[1]))
        parts = ["uplink_version=%s" % UPLINK_VERSION, "uplink_fingerprint=%s" % own_fp]
        if exec_ver:
            parts.append("executor_version=%s" % exec_ver)
        if exec_fp:
            parts.append("executor_fingerprint=%s" % exec_fp)
        # §WL-SELFCHECK（2026-12-16 / F-4 / G-1）：盒子身份进心跳 reason（不新增信封字段）。 云端 leg_status 落 allow_n/allow_sha/arm_live_n/arm_live_sha/params_sha，与账号运行态 runtime 的 enabled_strategies 逐字同拼法比对，白名单串味时立刻可证。 读不到一律报 -1（"未知"），绝不报 0——0 在读数上等于"白名单全关"会被当成真实状态告警。
        prm = self._baked_params(note_skip=False) or {}; allow = prm.get("enabled_strategies")
        if not isinstance(allow, list):
            parts.append("allow_n=-1")
        else:
            parts.append("allow_n=%d" % len(allow))
            parts.append("allow_sha=%s" % _sha12_text("|".join(sorted(str(x) for x in allow))))
        arm = prm.get("rule_arm"); arm = arm if isinstance(arm, dict) else None
        if arm is None:
            parts.append("arm_live_n=-1")
        else:
            live = sorted(k for k, v in arm.items() if v == "live")
            parts.append("arm_live_n=%d" % len(live))
            parts.append("arm_live_sha=%s" % _sha12_text("|".join(live)))
        fp = file_fingerprint(self.params_path)
        parts.append("params_sha=%s" % (fp or "-1"))  # 读不到报 -1；空值会被 parseLegStatusReason 丢掉
        out["reason"] = " ".join(parts)
        return out
    # ---------------- 发送（只有 2xx 才推进基线） ----------------
    def _post(self, event):
        """POST 单个事件。返回 'sent' / 'retry' / 'dead'。异常文本一律不带钥匙。"""
        if not self.base_url:
            # 没配 report_url：结构性不能上报（fail-closed，而不是把读数泼到默认路由上）。
            self._note_skip("transport", "report_url_not_configured")
            return "retry"
        url = self.base_url.rstrip("/") + "/api/qmt/report"
        body = json.dumps(event, ensure_ascii=True, default=str).encode("utf-8")
        try:
            status = self._opener(url, self.token, body)
        except Exception:  # noqa: BLE001 — 任何传输异常都不许带崩读数腿；错误文本不含请求头
            self.stats["net_fail"] += 1
            LOG.warning("[uplink] transport error kind=%s", event.get("type"))
            return "retry"
        if 200 <= status < 300:
            return "sent"
        if 400 <= status < 500 and status not in RETRYABLE_4XX:
            return "dead"  # 永久拒绝（毒丸）：记死信，不再重发（§P1-8 同口径）
        return "retry"
    def run_once(self, force=False, types=None):
        """完整一轮：排空内存重试 -> 普通事件 -> outbox 分钟K -> 本轮新分钟K。
        发送成功才推进内容哈希账（§FIX-20261028-F02）。minute_bars 的跨进程
        重试只走独立 outbox 文件，不占内存队列；outbox 优先于本轮新造事件。
        """
        report = {"sent": 0, "retry": 0, "dead": 0, "skipped_dupe": 0, "forced": 0}; pending = []
        while self._retry:
            pending.append(self._retry.popleft())
        built = self.build_events(types=types)
        minute_allowed = (not types or MINUTE_BARS_TYPE in types); minute_meta = {}
        if minute_allowed:
            for cand in self._minute_bars_candidates:
                minute_meta[cand["hash"]] = {"lines": cand["lines"], "outbox": False}
        daily_allowed = (not types or DAILY_BARS_TYPE in types)
        daily_meta = {c["hash"]: {"lines": c["lines"], "outbox": False}
                      for c in self._daily_bars_candidates} if daily_allowed else {}
        normal_built = [e for e in built if e.get("type") not in (MINUTE_BARS_TYPE, DAILY_BARS_TYPE)]
        new_minute = [e for e in built if e.get("type") == MINUTE_BARS_TYPE]
        new_daily = [e for e in built if e.get("type") == DAILY_BARS_TYPE]
        for event in normal_built:
            pending.append(event)
        # append outbox oldest first then new minute events, bounded per run 中文：先重试 outbox 旧事件，再追加本轮新事件，单轮数量有上限。
        minute_slots = MINUTE_BARS_MAX_EVENTS_PER_RUN if minute_allowed else 0
        outbox_entries = list(self._minute_bars_outbox); minute_events = []
        for entry in outbox_entries:
            if len(minute_events) >= minute_slots:
                break
            ev = entry["event"]; h = entry["hash"]
            minute_meta[h] = {"lines": entry.get("lines") or [], "outbox": True}
            minute_events.append((ev, entry))
        for ev in new_minute:
            if len(minute_events) >= minute_slots:
                break
            h = _event_hash(ev); dup = False
            for prev_ev, prev_entry in minute_events:
                if prev_entry is not None:
                    if prev_entry.get("hash") == h:
                        dup = True
                        break
                elif _event_hash(prev_ev) == h:
                    dup = True
                    break
            if dup:
                continue
            minute_meta.setdefault(h, {"lines": [], "outbox": False})
            minute_events.append((ev, None))
        daily_slots = DAILY_BARS_MAX_EVENTS_PER_RUN if daily_allowed else 0
        daily_outbox_entries = list(self._daily_bars_outbox) if daily_allowed else []
        daily_events = []
        for entry in daily_outbox_entries:
            if len(daily_events) < daily_slots:
                daily_meta[entry["hash"]] = {"lines": entry.get("lines") or [], "outbox": True}
                daily_events.append((entry["event"], entry))
        for ev in new_daily:
            if len(daily_events) >= daily_slots: break
            h = _event_hash(ev)
            if any((pe.get("hash") if pe is not None else _event_hash(ev2)) == h for ev2, pe in daily_events): continue
            daily_meta.setdefault(h, {"lines": [], "outbox": False})
            daily_events.append((ev, None))
        sell_obs_target = self._sell_obs_target; self._sell_obs_target = None
        rule_shadow_hits_target = self._rule_shadow_hits_target
        self._rule_shadow_hits_target = None; protective_diag_target = self._protective_diag_target
        self._protective_diag_target = None; signal_heat_target = self._signal_heat_target
        self._signal_heat_target = None; minute_target = self._minute_bars_target
        self._minute_bars_target = None; minute_lines = self._minute_bars_lines
        self._minute_bars_lines = []
        daily_target, daily_lines = self._daily_bars_target, self._daily_bars_lines
        self._daily_bars_target, self._daily_bars_lines = None, []
        daily_outbox_dirty = bool(self._daily_bars_outbox_dirty)
        self._daily_bars_outbox_dirty = False; cursor_dirty = False
        sell_obs_event_seen = False; rule_shadow_hits_event = False
        rule_shadow_hits_seen = False; protective_diag_event = False; protective_diag_seen = False; minute_resolved = set()
        outbox_dirty = False; minute_active = minute_allowed or bool(outbox_entries)
        daily_resolved = set(); daily_active = daily_allowed or bool(daily_outbox_entries)
        # process normal pending events in original order 中文：常规事件按原顺序上报，SELL_OBS 事件成功/重复后推进游标。
        for event in pending:
            h = _event_hash(event); is_sell_obs = event.get("type") == SELL_OBS_SNAPSHOT_TYPE
            if is_sell_obs:
                sell_obs_event_seen = True
            is_rule_shadow_hits = event.get("type") == RULE_SHADOW_HITS_TYPE
            if is_rule_shadow_hits:
                rule_shadow_hits_event = True
            is_protective_diag = event.get("type") == PROTECTIVE_DIAG_TYPE
            if is_protective_diag: protective_diag_event = True
            forceable = event.get("type") in FORCE_REPOST_TYPES
            seen = h in self.sent_hashes or h in self.dead_hashes
            if not (force and forceable) and seen:
                report["skipped_dupe"] += 1
                if is_sell_obs and sell_obs_target:
                    self.sell_obs_cursor = dict(sell_obs_target); cursor_dirty = True
                if is_rule_shadow_hits:
                    rule_shadow_hits_seen = True
                if is_protective_diag: protective_diag_seen = True
                continue
            if force and forceable and seen:
                report["forced"] += 1
            outcome = self._post(event)
            if outcome == "sent":
                self.sent_hashes.append(h); self.sent_hashes = self.sent_hashes[-self.sent_keep:]
                self.stats["sent"] += 1; report["sent"] += 1
                if is_rule_shadow_hits:
                    rule_shadow_hits_seen = True
                if is_protective_diag: protective_diag_seen = True
            elif outcome == "dead":
                self.dead_hashes.append(h); self.stats["dead"] += 1
                report["dead"] += 1
                LOG.warning("[uplink] permanently rejected, dead-lettered kind=%s", event.get("type"))
                if is_rule_shadow_hits:
                    rule_shadow_hits_seen = True
                if is_protective_diag: protective_diag_seen = True
            else:
                self._retry.append(event)
                while len(self._retry) > self.queue_max:
                    self._retry.popleft(); self.stats["dropped_queue_overflow"] += 1
                report["retry"] += 1
            if is_sell_obs and sell_obs_target and \
                    (seen or outcome in ("sent", "dead")):
                self.sell_obs_cursor = dict(sell_obs_target); cursor_dirty = True
        # process minute events (outbox first, already ordered) 中文：分钟 K 事件上报成功/终结后解析日志行并移除 outbox 条目。
        for event, outbox_entry in minute_events:
            h = _event_hash(event); meta = minute_meta.get(h) or {}
            seen = h in self.sent_hashes or h in self.dead_hashes
            if seen:
                report["skipped_dupe"] += 1; minute_resolved.add(h)
                if outbox_entry is not None:
                    try:
                        self._minute_bars_outbox.remove(outbox_entry); outbox_dirty = True
                    except ValueError:
                        pass
                continue
            outcome = self._post(event)
            if outcome == "sent":
                self.sent_hashes.append(h); self.sent_hashes = self.sent_hashes[-self.sent_keep:]
                self.stats["sent"] += 1; report["sent"] += 1
                minute_resolved.add(h)
                if outbox_entry is not None:
                    try:
                        self._minute_bars_outbox.remove(outbox_entry); outbox_dirty = True
                    except ValueError:
                        pass
            elif outcome == "dead":
                self.dead_hashes.append(h); self.stats["dead"] += 1
                report["dead"] += 1
                LOG.warning("[uplink] permanently rejected, dead-lettered kind=%s", event.get("type"))
                minute_resolved.add(h)
                if outbox_entry is not None:
                    try:
                        self._minute_bars_outbox.remove(outbox_entry); outbox_dirty = True
                    except ValueError:
                        pass
            else:
                report["retry"] += 1
                if outbox_entry is None:
                    self._minute_bars_append_outbox(event, meta.get("lines") or [])
                    outbox_dirty = True
        # process daily_bars events (outbox first, already ordered) 中文：日线事件失败入独立 outbox，成功/重复/死信后移除条目并标已解决。
        for event, outbox_entry in daily_events:
            h = _event_hash(event); meta = daily_meta.get(h) or {}
            if h in self.sent_hashes or h in self.dead_hashes:
                report["skipped_dupe"] += 1; daily_resolved.add(h)
            else:
                outcome = self._post(event)
                if outcome == "sent":
                    self.sent_hashes.append(h)
                    self.sent_hashes = self.sent_hashes[-self.sent_keep:]; self.stats["sent"] += 1
                    report["sent"] += 1; daily_resolved.add(h)
                elif outcome == "dead":
                    self.dead_hashes.append(h); self.stats["dead"] += 1
                    report["dead"] += 1
                    LOG.warning("[uplink] permanently rejected, dead-lettered kind=%s", event.get("type"))
                    daily_resolved.add(h)
                else:
                    report["retry"] += 1
                    if outbox_entry is None:
                        self._daily_bars_append_outbox(event, meta.get("lines") or [])
                        daily_outbox_dirty = True
                    continue
            if outbox_entry is not None:
                try:
                    self._daily_bars_outbox.remove(outbox_entry); daily_outbox_dirty = True
                except ValueError:
                    pass
        if sell_obs_target and not sell_obs_event_seen:
            self.sell_obs_cursor = dict(sell_obs_target); cursor_dirty = True
        if cursor_dirty:
            try:
                self._save_sell_obs_cursor()
            except OSError:
                LOG.warning("[uplink] sell_obs cursor write failed; next run will rescan")
        rule_shadow_hits_dirty = False
        if rule_shadow_hits_target and (rule_shadow_hits_seen or not rule_shadow_hits_event):
            self.rule_shadow_hits_cursor = dict(rule_shadow_hits_target)
            rule_shadow_hits_dirty = True
        if rule_shadow_hits_dirty:
            try:
                self._save_rule_shadow_hits_cursor()
            except OSError:
                LOG.warning("[uplink] rule_shadow_hits cursor write failed; next run will rescan")
        if protective_diag_target and (protective_diag_seen or not protective_diag_event):
            self.protective_diag_cursor = dict(protective_diag_target)
            try: self._save_protective_diag_cursor()
            except OSError: LOG.warning("[uplink] protective_diag cursor write failed; next run will rescan")
        if signal_heat_target:
            self.signal_heat_cursor = dict(signal_heat_target)
            try: self._save_signal_heat_cursor()
            except OSError: LOG.warning("[uplink] signal_heat cursor write failed; next run will rescan")
        if minute_target is not None:
            boundary = None
            for ln in minute_lines:
                if ln.get("resolved") or (ln.get("hash") in minute_resolved):
                    boundary = ln["end"]
                else:
                    break
            if boundary is not None:
                new_cursor = {"log_path": minute_target["log_path"],
                              "log_mtime_ns": minute_target["log_mtime_ns"],
                              "offset": boundary,
                              "updated_at": self._now_fn()}
                if new_cursor.get("offset") != self.minute_bars_cursor.get("offset") or \
                        new_cursor.get("log_path") != self.minute_bars_cursor.get("log_path"):
                    self.minute_bars_cursor = new_cursor
                    try:
                        self._save_minute_bars_cursor()
                    except OSError:
                        LOG.warning("[uplink] minute_bars cursor write failed; next run will rescan")
        if minute_active and (outbox_dirty or self._minute_bars_outbox):
            try:
                self._save_minute_bars_outbox()
            except OSError:
                LOG.warning("[uplink] minute_bars outbox write failed")
        elif outbox_dirty and not self._minute_bars_outbox:
            try:
                self._save_minute_bars_outbox()
            except OSError:
                pass
        if daily_target is not None:
            boundary = None
            for ln in daily_lines:
                if ln.get("resolved") or (ln.get("hashes") and all(
                        h in daily_resolved or h in self.sent_hashes or h in self.dead_hashes for h in ln["hashes"])):
                    boundary = ln["end"]
                else: break
            if boundary is not None and (boundary != self.daily_bars_cursor.get("offset") or
                                         daily_target["log_path"] != self.daily_bars_cursor.get("log_path")):
                self.daily_bars_cursor = {"log_path": daily_target["log_path"],
                                          "log_mtime_ns": daily_target["log_mtime_ns"],
                                          "offset": boundary, "updated_at": self._now_fn()}
                try:
                    self._save_daily_bars_cursor()
                except OSError:
                    LOG.warning("[uplink] daily_bars cursor write failed; next run will rescan")
        if daily_active and (daily_outbox_dirty or self._daily_bars_outbox):
            try:
                self._save_daily_bars_outbox()
            except OSError:
                LOG.warning("[uplink] daily_bars outbox write failed")
        elif daily_outbox_dirty and not self._daily_bars_outbox:
            try:
                self._save_daily_bars_outbox()
            except OSError:
                pass
        self._save_state()
        return report
def _urllib_opener(url, token, body):
    """真实传输腿：标准库 urllib + **默认 TLS 校验**（不建 unverified context，一行都不许）。
    返回 HTTP 状态码；非 2xx 不抛（HTTPError 被吃掉取 .code），网络层错误原样上抛由 _post
    收成 retry——异常消息只有 URL/原因，结构上不含 Authorization 头。
    """
    import urllib.error
    import urllib.request; req = urllib.request.Request(url, data=body, method="POST")
    req.add_header("Content-Type", "application/json")
    req.add_header("Authorization", "Bearer " + token)
    try:
        with urllib.request.urlopen(req, timeout=15) as resp:  # 校验由 ssl 默认工厂负责
            return int(resp.status)
    except urllib.error.HTTPError as exc:
        return int(exc.code)
def _remark_sig_price(remark):
    """Recover "p<price*100>" from a carrier remark; 0.0 when absent or malformed."""
    for seg in str(remark or "").split("-"):
        if len(seg) >= 3 and seg[0] == "p" and seg[1:].isdigit():
            return int(seg[1:]) / 100.0
    return 0.0
def _to_float(v):
    """宽松取数：拿不到数或非有限（inf/nan）返回 None（缺就别说），拿到返回有限 float。"""
    try:
        if v is None or v == "":
            return None
        f = float(str(v).replace(",", ""))
        return f if math.isfinite(f) else None
    except (TypeError, ValueError):
        return None
def _nonfinite(v):
    """True only when a non-empty raw value parses to inf/nan (missing/empty is NOT non-finite)."""
    try:
        if v is None or v == "":
            return False
        return not math.isfinite(float(str(v).replace(",", "")))
    except (TypeError, ValueError):
        return False
def _side_word(v):
    """买卖方向归一：导出文本里"买入/卖出/证券买入/担保品买入…"一律折到 Go 认的两个词；
    认不出返回空串——order 事件里 side 仅展示（Go §2026-09-11 放宽），不猜方向也不造假。"""
    s = str(v or "").strip()
    if not s:
        return ""
    if "买" in s or s.upper() in ("B", "BUY"):
        return "买入"
    if "卖" in s or s.upper() in ("S", "SELL"):
        return "卖出"
    return ""
# §UPLINK-NOISE（2026-11-23）：非股票业务行。broker_reads 的 side 别名表包含「业务名称」， 所以申购/配售这类行本来就带着业务词；旧实现把它们当普通行去 normalize_code，于是 754163（圣晖申购）每轮都记一条 bad_code_row。分类必须排在代码校验之前。
_SUBSCRIPTION_WORDS = ("申购", "配售", "中签", "红利", "转股", "回售")
def _row_business(row):
    """非股票业务行的业务词；普通买卖行返回空串（不猜、不兜底）。"""
    text = str((row or {}).get("side") or "").strip()
    if not text:
        return ""
    for word in _SUBSCRIPTION_WORDS:
        if word in text:
            return word
    return ""
# --------------------------------------------------------------------------- 命令行入口（2026-11-04 补） 为什么必须补这一段：本模块写出来之后**没有人驱动它**——没有 CLI、没有任何调用点。 "回报由本地进程自己 POST"是 owner 2026-11-04 的第 1 条裁决，而一条只能被 import 的腿 在今晚的家用机测试里等于没有：没法看它到底发出了几个事件、也没法证明 "导出文件缺失时一个都不发"这条纪律真在生效。 三条边界（与模块内四条硬规则同源，不新造口径）： 1. **钥匙永不出口**：只打 report_url 的 host:port 与 token 的**有无/长度**， 绝不打印 token 本体、绝不打印请求头； 2. `--dry-run` 一个字节都不发、状态文件一个字都不写（只组事件、只数数）； 3. 地址与导出根一律取自 config.xt.json（同一份真源），命令行不许传 IP/token。 用法 python report_uplink.py --config C:\qmt\...\config.xt.json --once --dry-run python report_uplink.py --config ... --once            # 真上一轮（2xx 才推进基线） ---------------------------------------------------------------------------
def _host_of(url):
    """只取 host:port 用于打印——路径与查询串里可能带东西，凭证更是绝对不出。"""
    text = str(url or "")
    if "://" in text:
        text = text.split("://", 1)[1]
    return text.split("/", 1)[0]
def acquire_run_lock(state_dir, now_fn=time.time):
    """§UPLINK-CADENCE（2026-11-23）：单轮互斥锁。返回 (acquired, path, info)。
    为什么需要它：计划任务用 `MultipleInstances=IgnoreNew` 拒绝重叠轮次（0x800710E0），
    被拒的那一轮在日志里**完全无痕**——今天"上行腿每 8~25 分钟才走一轮"迟迟无法定案
    就是这个形状。拿锁失败会打 `UPLINK_RESULT=SKIP busy=1`，把静默拒绝变成一行读数。
    锁内容是 `pid|epoch`。判"忙"的条件是**持有者 pid 还活着**；pid 已死（上次进程崩了）
    视为陈旧锁，直接接管——否则一次崩溃会让这条腿永久停摆。
    """
    path = os.path.join(state_dir, UPLINK_LOCK_NAME); now = now_fn()
    info = {"busy": 0, "pid": 0, "age_sec": 0}
    try:
        fd = os.open(path, os.O_CREAT | os.O_EXCL | os.O_WRONLY)
    except FileExistsError:
        fd = None
    except OSError:
        return True, "", info  # 锁目录不可写：不因为拿不到锁就让整条腿停掉
    if fd is None:
        pid, age = 0, 0
        try:
            with open(path, "r", encoding="utf-8") as fh:
                pid_s, _, ts_s = fh.read().strip().partition("|")
            pid = int(pid_s or 0); ts = float(ts_s or 0)
            age = int(max(0.0, now - ts)) if ts else 0
        except (OSError, TypeError, ValueError):
            pid, age = 0, 0
        info.update({"pid": pid, "age_sec": age})
        if pid and _pid_alive(pid):
            info["busy"] = 1
            return False, path, info
        # 陈旧锁（pid 已死 / 内容坏了）：清掉再抢一次；抢不到就让步，绝不并发写。
        try:
            os.remove(path)
        except OSError:
            pass
        try:
            fd = os.open(path, os.O_CREAT | os.O_EXCL | os.O_WRONLY)
        except OSError:
            info["busy"] = 1
            return False, path, info
    try:
        os.write(fd, ("%d|%d" % (os.getpid(), int(now))).encode("ascii"))
    except OSError:
        pass
    finally:
        os.close(fd)
    return True, path, info
def release_run_lock(path):
    """删掉自己持有的锁（失败无害：下一轮的陈旧锁判据会接管）。"""
    if not path:
        return
    try:
        os.remove(path)
    except OSError:
        pass
def main(argv=None):
    import argparse; ap = argparse.ArgumentParser(prog="report_uplink",
                                 description="box-local readout uplink (POST /api/qmt/report)")
    ap.add_argument("--config", required=True, help="path to config.xt.json (the same source the trade leg uses)")
    ap.add_argument("--once", action="store_true", help="run exactly one round and exit")
    ap.add_argument("--dry-run", action="store_true", dest="dry_run",
                    help="build and count events, send nothing, write no state")
    ap.add_argument("--force", action="store_true",
                    help="cloud manual refresh: re-post current positions/account/order this "
                         "round even if unchanged (same POST/attribution path, dedup bypassed only)")
    ap.add_argument("--types", default="",
                    help="comma-separated event types for this round (T10=holdings_watch,carrier_shadow,sell_obs_snapshot; "
                         "empty keeps the legacy full set including fills and minute_bars)")
    args = ap.parse_args(argv)
    wanted_types = [t.strip() for t in str(args.types or "").split(",") if t.strip()] or None
    try:
        uplink = ReportUplink(args.config)
    except Exception as exc:  # noqa: BLE001 -- config unreadable must be loud, and key-free
        print("UPLINK_RESULT=ABORT reason=config_unreadable err=%s" % repr(exc)[:120])
        return 2
    print("UPLINK_CONFIG host=%s token_present=%d user_id_len=%d export_roots=%d "
          "strategy_file=%s state=%s"
          % (_host_of(uplink.base_url), 1 if uplink.token else 0, len(uplink.user_id or ""),
             len(uplink.export_roots), "present" if uplink.strategy_file else "unset",
             os.path.basename(uplink.state_path)))
    if args.dry_run:
        events = uplink.build_events(types=wanted_types); kinds = {}
        for ev in events:
            kinds[str(ev.get("type"))] = kinds.get(str(ev.get("type")), 0) + 1
        print("UPLINK_EVENTS n=%d kinds=%s"
              % (len(events), ",".join("%s:%d" % kv for kv in sorted(kinds.items())) or "none"))
        # 半文件/缺件的"为什么没发"必须同样可见，否则 0 事件分不清"确实没有"和"取不到"。
        for skip in uplink.skips[-5:]:
            print("UPLINK_SKIP kind=%s reason=%s" % (skip.get("kind"), skip.get("reason")))
        print("UPLINK_RESULT=DRYRUN sent=0 dryrun=1")
        return 0
    if not args.once:
        print("UPLINK_RESULT=ABORT reason=no_mode_given_use_once")
        return 2
    if not uplink.base_url or not uplink.token:
        print("UPLINK_RESULT=ABORT reason=upstream_unconfigured host_present=%d token_present=%d"
              % (1 if uplink.base_url else 0, 1 if uplink.token else 0))
        return 2
    # §UPLINK-CADENCE（2026-11-23）：单轮互斥。拿不到锁不是错误——是"上一轮还在跑"， 打一行 SKIP 并 exit 0（计划任务的 IgnoreNew 拒绝是静默的，这里把它变成可见读数）。
    lock_path = ""; acquired, lock_path, lock_info = acquire_run_lock(
        os.path.dirname(uplink.state_path) or ".", uplink._now_fn)
    if not acquired:
        print("UPLINK_RESULT=SKIP busy=1 pid=%d age_sec=%d"
              % (lock_info.get("pid", 0), lock_info.get("age_sec", 0)))
        return 0
    try:
        report = uplink.run_once(force=args.force, types=wanted_types)
    finally:
        release_run_lock(lock_path)
    print("UPLINK_RESULT=OK sent=%d retry=%d dead=%d skipped_dupe=%d forced=%d net_fail=%d drops=%d"
          % (report.get("sent", 0), report.get("retry", 0), report.get("dead", 0),
             report.get("skipped_dupe", 0), report.get("forced", 0),
             uplink.stats.get("net_fail", 0),
             uplink.stats.get("dropped_queue_overflow", 0)))
    return 0
if __name__ == "__main__":
    sys.exit(main())
