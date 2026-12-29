#!/usr/bin/env python3
# carrier_bake_fanout_gz.py — §POSITION-LAYER A2（2026-12-02）载体烘焙的多账号 fan-out。
#
# 职责（只做这一件事）：为 auth.json 里"有盒子在拉载体"的每个账号，重建该账号的
# staging 树，然后起一个 `carrier_hot_reload_gz.py --account-uid=<uid>` 子进程烘焙+发布。
#
# 为什么是"外层循环 + 子进程"而不是把脚本内部改成 ctx 透传：`carrier_hot_reload_gz.py`
# 在 `os.chdir(BUILD_DIR)` 之后全部是**相对路径**，只要把 `CARRIER_BUILD_DIR` 指向该账号
# 的 staging 树，快照/派生/烘焙/产物就自动隔离——60 多个函数一行不用改签名，崩溃也互相
# 隔离（一个账号的坏参数不会带走别人的烘焙）。
#
# 三条硬约束（改之前先读，违反任何一条都会变成"串账"或"把账本带进构建树"）：
#   ① **白名单复制**：只复制 `qmt_gateway/*.py` 与 `*.json`；`.db` / `accounts/` /
#      `__pycache__` 一个字节都不许进构建树（历史 BAN_IO 同族风险）。
#   ② **运行态 params 按账号**：`local_executor_params.json` 只从该账号自己的快照
#      （`accounts/<uid>/carrier_params_runtime.json`）恢复；运营账号首次迁移时从主仓
#      运行态那份起家（那就是今天唯一的运行态真源）。主仓 `*.base.json` 永远只当静态底。
#   ③ **账号之间让出 CPU**：子进程之间 sleep 1–2 秒。N=8 时一轮 16–32 秒 CPU，跑在 2 核
#      机器上要和 `quant` 的打分轮抢核，连轴转会把它挤成秒级延迟。
#
# 用法（root，systemd timer 每 5 分钟一轮 / 收盘后一次）：
#     python3 /opt/quant/carrier_build/scripts/carrier_bake_fanout_gz.py [--dry-run] [--only u_x,u_y]
# 判读锚点：FANOUT_PLAN / FANOUT_ACCOUNT / FANOUT_DONE / FANOUT_RESULT

import argparse
import datetime
import fcntl
import json
import os
import shutil
import subprocess
import sys
import time
from urllib.parse import urlparse

# 同目录兄弟模块：脚本既可被直接执行（目录已在 sys.path），也可被用例按文件 import
# （此时 sys.path 里没有 scripts/）。显式补一次，避免"跑起来才 ImportError"。
_HERE_DIR = os.path.dirname(os.path.abspath(__file__))
if _HERE_DIR not in sys.path:
    sys.path.insert(0, _HERE_DIR)

from carrier_box_key import box_allocated as box_key_allocated
from carrier_box_key import warn_if_missing as box_key_warn

MAIN_BUILD_DIR = os.environ.get("CARRIER_BUILD_DIR", "/opt/quant/carrier_build")
DATA_DIR = os.environ.get("QUANT_DATA_DIR", "/var/lib/quant-trading-v2")
AUTH = os.path.join(DATA_DIR, "auth.json")
# staging 根：每账号一棵，每轮重建（不增量——增量的半旧树比全新树更难查）。
WORK_ROOT = os.path.join(DATA_DIR, "carrier_work")
# 版本号分配器所在目录：**共享**（全局唯一版本号），绝不按 uid 分（见方案 §2.2）。
OUT_DIR = os.environ.get("CARRIER_OUT_DIR", os.path.join(DATA_DIR, "carrier_build_out"))
BAKE_SCRIPT = os.path.join(MAIN_BUILD_DIR, "scripts", "carrier_hot_reload_gz.py")
DEFAULT_ACCOUNT_UID = "u_1785377969825355000"  # admin，物理机账号（单账号时代唯一被服务的账号）

# staging 里**不许**从主仓带过来的文件：属账号私有状态，必须由该账号自己的快照恢复。
#   local_executor_params.json —— 运行态旋钮（监视池/行业桶/锚点簿），按账号
#   buy_signals_state.json    —— 盘中新买信号的**差分基准**，跨账号共用会让朋友的
#                                第一轮把"别人的上次集合"当自己的基线，新买信号永远吃不到
#   local_executor_precalc.json —— 预计算里含**持仓票的 D1/流通股本**，是账号级数据
STAGE_DENY_JSON = frozenset(("local_executor_params.json", "buy_signals_state.json",
                             "local_executor_precalc.json", "precalc_status.json",
                             "flow_snapshot_attempt.json", "sector_map_retry_ts",
                             "risk_list_llm.json", "carrier_params_runtime.json"))
# §FACAI-BOX-SIGNALS（2026-12-18）：共享产物反向白名单——账号 staging 只允许带这些共享文件，
# 主仓任何账号状态/临时文件不得整目录拷进盒子构建树。
STAGE_SHARED_JSON = frozenset((
    "local_executor_params.base.json", "local_executor_precalc.json",
    "local_executor_buckets.json", "local_executor_sector_map.json",
    "carrier_shared.json", "carrier_shared_meta.json",
    # 快照重建模板：rebuild_snapshots() 在账号 staging 里读取这两份再按本账号重写
    # （白名单/规则/owner_user_id 都按账号覆写），缺了它们每轮 fanout 都会
    # FileNotFoundError（反向白名单漏项的现网形态；两份都是共享模板不是账号状态）。
    "strategy_switches_snapshot.json", "live_rules_snapshot.json",
))


def die(reason):
    print("FANOUT_ABORT reason=%s" % reason)
    sys.exit(2)


def read_json(path, default=None):
    try:
        with open(path, encoding="utf-8") as fh:
            return json.load(fh)
    except (OSError, ValueError):
        return default


def _opslog(tag, message):
    try:
        d = os.path.join(DATA_DIR, "opslog")
        os.makedirs(d, exist_ok=True)
        now = datetime.datetime.now(
            datetime.timezone(datetime.timedelta(hours=8)))
        line = "%s [%s] %s\n" % (now.strftime("%Y-%m-%d %H:%M:%S"), tag, message)
        path = os.path.join(d, "opslog-%s.log" % now.strftime("%Y%m%d"))
        with open(path, "a", encoding="utf-8") as fh:
            fh.write(line)
    except (OSError, ValueError, TypeError):
        pass


def atomic_json(path, value):
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as fh:
        json.dump(value, fh, ensure_ascii=True, sort_keys=True, indent=2)
    os.replace(tmp, path)


# §HIGH-CHURN-FIX §13.4（owner 2026-12-03）：无物理机用户不烘入盒子配置数据。
# 心跳新鲜窗：14 天内有上报才认为盒子还在（放长假/停机仍能烘；超过＝事实上不在了）。
BOX_HEARTBEAT_FRESH_DAYS = 14


def _gateway_host(cfg):
    """账号快照里 qmt.gateway_url 的 host（小写，无端口）；读不到返回空串。

    环回地址（127.0.0.1 / localhost / ::1）意味着"决策机自己"——11-06 之后广州没有
    QMT 终端，环回地址结构上不可能是一台真盒子。无 scheme 时按 `//` 补再解析。
    """
    url = str(((cfg or {}).get("qmt") or {}).get("gateway_url") or "").strip()
    if not url:
        return ""
    if "://" not in url:
        url = "//" + url
    try:
        host = urlparse(url).hostname or ""
    except ValueError:
        return ""
    return host.strip().lower()


def _box_evidence(uid):
    """该账号是否有盒子心跳证据：accounts/<uid>/box_heartbeat.json 的 `at` 在 14 天内。

    判 `at`（云端收到心跳的时刻，RFC3339）**不判文件 mtime**——mtime 会被备份/复制/
    同步刷新，用它会把一个早就不在的盒子误留在白名单里。`at` 缺失/解析失败＝没证据。
    每次调用现读模块级 DATA_DIR（用例用 self.mod.DATA_DIR 打桩，禁止 import 期绑定）。
    """
    path = os.path.join(DATA_DIR, "accounts", uid, "box_heartbeat.json")
    doc = read_json(path)
    if not isinstance(doc, dict):
        return False
    raw = str(doc.get("at") or "").strip()
    if not raw:
        return False
    try:
        # RFC3339 带时区；Python 3.7+ fromisoformat 认 "Z" 之外的偏移，先归一 Z。
        at = datetime.datetime.fromisoformat(raw.replace("Z", "+00:00"))
    except ValueError:
        return False
    if at.tzinfo is None:
        at = at.replace(tzinfo=datetime.timezone.utc)
    age = datetime.datetime.now(datetime.timezone.utc) - at
    return age <= datetime.timedelta(days=BOX_HEARTBEAT_FRESH_DAYS)


def accounts_with_carrier(auth_path=None):
    """需要烘焙的账号列表（升序、去重）。

    §HUANGTAI §3.6（2026-12-07 owner 裁决 #7）：判据是「**分配过盒子 key** 且开了实盘」。

    旧判据（enabled + 非环回网关 **或** 14 天内心跳）只是"看起来像有盒子"的启发式：
    环回地址会把运营账号恒算进来、没有 key 的账号只要留过一个心跳文件就永远合格。
    现在统一走 `carrier_box_key.box_allocated(uid)` 这一个真源——它就是
    `accounts/<uid>/box_key.json`（分配 key 的安装动作写入，文件里不含 token）。

    读不到 auth.json 仍 ABORT（故障必须红）；零合格账号是合法状态，由 main 打 SKIP 退 0。
    兼容期：有 enabled 但没有 box_key 的账号会打 `CARRIER_NO_BOX_KEY uid=`，
    便于把漏分配的账号点出来（**不**再按心跳/环回放行）。
    """
    doc = read_json(auth_path or AUTH)
    if not isinstance(doc, dict):
        die("auth_unreadable")
    out = []
    warned = set()
    for entry in doc.get("configs") or []:
        if not isinstance(entry, dict) or entry.get("key") != "quant_config_json_v1":
            continue
        uid = str(entry.get("user_id") or "").strip()
        if not uid:
            continue
        value = entry.get("value")
        try:
            cfg = json.loads(value) if isinstance(value, str) else (value or {})
        except ValueError:
            continue
        if not bool(((cfg.get("qmt") or {}).get("enabled"))):
            continue
        # 单点判据：没有分配过盒子 key 的账号不下发（含回传侧同一判据）。
        if not box_key_allocated(uid, DATA_DIR):
            box_key_warn(uid, data_dir=DATA_DIR, seen=warned)
            continue
        out.append(uid)
    seen = []
    for uid in out:
        if uid not in seen:
            seen.append(uid)
    return sorted(seen)


def stage_dir(uid):
    return os.path.join(WORK_ROOT, uid)


def _copy_file(src, dst):
    tmp = dst + ".tmp"
    shutil.copyfile(src, tmp)
    os.replace(tmp, dst)


def rebuild_stage(uid):
    """重建该账号的 staging 树（白名单复制），返回工作目录。

    白名单＝`qmt_gateway/` 下的 `*.py` 与 `*.json`（除 `STAGE_DENY_JSON` 三枚账号私有件）
    ＋ `scripts/*.py`。
    `.db` / `accounts/` / `__pycache__` 既不在白名单里，也永远不该出现——拷进去就等于
    把账本带进了构建树。

    ★ 为什么连 `scripts/` 一起复制（方案原文只写了 qmt_gateway，这是**必须的偏离**）：
    `build_local_executor.py` / `sync_*.py` / `gen_carrier_risk_list.py` 全部按
    **自己文件所在目录**推 `ROOT`（`os.path.dirname(os.path.dirname(__file__))`）。
    只复制 qmt_gateway 的话，staging 里 `scripts/` 不存在 ⇒ 那几条子流程要么跑不起来，
    要么（若用软链）回头读写**主仓**——隔离当场失效，而且朋友的烘焙会覆盖运营账号的
    参数与快照。
    """
    src_qg = os.path.join(MAIN_BUILD_DIR, "qmt_gateway")
    if not os.path.isdir(src_qg):
        die("main_build_missing:" + src_qg)
    work = stage_dir(uid)
    if os.path.isdir(work):
        shutil.rmtree(work)
    dst_qg = os.path.join(work, "qmt_gateway")
    os.makedirs(dst_qg, exist_ok=True)
    copied = 0
    for name in sorted(os.listdir(src_qg)):
        src = os.path.join(src_qg, name)
        if not os.path.isfile(src):
            continue
        if name.startswith("__pycache__") or name.endswith((".pyc", ".db", ".db-wal", ".db-shm")):
            continue
        if name.endswith(".py"):
            _copy_file(src, os.path.join(dst_qg, name))
            copied += 1
        elif name.endswith(".json") and name in STAGE_SHARED_JSON and name not in STAGE_DENY_JSON:
            _copy_file(src, os.path.join(dst_qg, name))
            copied += 1
    src_scripts = os.path.join(MAIN_BUILD_DIR, "scripts")
    if not os.path.isdir(src_scripts):
        die("main_scripts_missing:" + src_scripts)
    dst_scripts = os.path.join(work, "scripts")
    os.makedirs(dst_scripts, exist_ok=True)
    for name in sorted(os.listdir(src_scripts)):
        src = os.path.join(src_scripts, name)
        if os.path.isfile(src) and name.endswith(".py") and not name.endswith(".pyc"):
            _copy_file(src, os.path.join(dst_scripts, name))
            copied += 1
    # 运行态 params / 预计算的来源。
    #
    # ★ 运营账号**恒读主仓**（`MAIN/qmt_gateway/…`），不读自己的快照：pregen 与
    # gen_industry_buckets 今天写的就是主仓那份（监视池/行业桶/预计算都在里面），
    # 读快照会让"上一轮 staging 的副本"盖掉今天刚算出来的池——上线第一天看不出来，
    # 第二天池就冻住了。朋友账号没有主仓份（也不该有），读自己的快照，缺失时用静态底
    # + 空预计算（预计算是账号级数据，绝不能借运营账号那份）。
    # §FACAI-BOX-SIGNALS（2026-12-18）：所有账号统一读 accounts/<uid>/carrier_params_runtime.json；
    # 缺失时默认账号回退主仓运行态种子，其余回退静态底。precalc 共享一份（主仓构建目录），
    # 不再按账号复制 accounts/<uid>/carrier_precalc.json。
    runtime_src = os.path.join(DATA_DIR, "accounts", uid, "carrier_params_runtime.json")
    if not os.path.exists(runtime_src) and uid == DEFAULT_ACCOUNT_UID:
        runtime_src = os.path.join(src_qg, "local_executor_params.json")
    if not os.path.exists(runtime_src):
        runtime_src = os.path.join(dst_qg, "local_executor_params.base.json")
    if not os.path.exists(runtime_src):
        die("runtime_params_missing:" + runtime_src)
    _copy_file(runtime_src, os.path.join(dst_qg, "local_executor_params.json"))
    precalc_src = os.path.join(src_qg, "local_executor_precalc.json")
    if os.path.exists(precalc_src):
        _copy_file(precalc_src, os.path.join(dst_qg, "local_executor_precalc.json"))
    # 差分基准按账号（缺失就是"今天还没发过"，绝不能借用别人的集合）。
    buy_state = os.path.join(DATA_DIR, "accounts", uid, "buy_signals_state.json")
    if os.path.exists(buy_state):
        _copy_file(buy_state, os.path.join(dst_qg, "buy_signals_state.json"))
    print("FANOUT_STAGE uid=%s files=%d runtime=%s" % (uid, copied, os.path.basename(runtime_src)))
    return work


def bake_shared_once(timeout_sec=300):
    """§FACAI-BOX-SIGNALS U：每轮 fanout 开头在主构建目录烘一次共享层。

    共享层失败即整轮 fail-fast（不以半旧共享文件下发）。
    """
    env = dict(os.environ)
    env.update({"CARRIER_BUILD_DIR": MAIN_BUILD_DIR, "QUANT_DATA_DIR": DATA_DIR})
    cmd = [sys.executable, BAKE_SCRIPT, "--bake-shared"]
    print("FANOUT_SHARED_BAKE start=1")
    try:
        r = subprocess.run(cmd, env=env, cwd=MAIN_BUILD_DIR,
                           capture_output=True, text=True, timeout=timeout_sec)
    except subprocess.TimeoutExpired:
        print("FANOUT_SHARED_BAKE_TIMEOUT")
        return 1
    out = (r.stdout or "") + (r.stderr or "")
    relay_critical("shared", out)
    for line in out.strip().splitlines()[-4:]:
        print("  [shared] %s" % line)
    return r.returncode


def persist_account_state(uid, work):
    """把本轮 staging 里的账号私有状态回存到 accounts/<uid>/（下一轮的恢复源）。"""
    qg = os.path.join(work, "qmt_gateway")
    acct = os.path.join(DATA_DIR, "accounts", uid)
    os.makedirs(acct, exist_ok=True)
    # §FACAI-BOX-SIGNALS（2026-12-18）：只回存账号层 params/buy_state；
    # 不再把共享 precalc 复制回 accounts/<uid>/carrier_precalc.json（旧陈旧自复制源）。
    doc = read_json(os.path.join(qg, "local_executor_params.json"))
    if isinstance(doc, dict):
        atomic_json(os.path.join(acct, "carrier_params_runtime.json"), doc)
    buy = read_json(os.path.join(qg, "buy_signals_state.json"), default=None)
    if isinstance(buy, list):
        atomic_json(os.path.join(acct, "buy_signals_state.json"), buy)
    # 只读告警：账号目录下历史备份份数（不删，读取面可见）。
    try:
        backups = [n for n in os.listdir(acct)
                   if n.startswith("carrier_params_runtime.json.pre-")
                   or n.startswith("carrier_precalc.json.pre-")]
        if backups:
            print("FANOUT_ACCOUNT_BACKUPS uid=%s n=%d" % (uid, len(backups)))
    except OSError:
        pass


# ── §POSITION-LAYER A7-12（2026-12-02）：根级加急脏表的消费方 ────────────────────
#
# 引擎侧把"需要重烘"的意图合并成一张根级表（`carrier_urgent.json`，见
# `internal/engine/market_side_broadcast.go`）。这里只做三件事：
#   ① 读脏表 → 落一份 `carrier_urgent.taken.json`（快照 seq）；
#   ② 只烘 `market?全部:accounts`；
#   ③ 收尾按 seq 比对后**重写剩余条目**（原子 rename）。
#
# 幂等：**这条 seq 已经没有待处理项**才直接退（`taken.seq > current.seq` 或
# `taken.seq == current.seq` 且 market/accounts 都已落下）。旧写法是 `taken.seq >= current.seq`
# 一律退，它把"先记后做 + 进程中途被杀"变成**永久吞请求**：taken 已推进、活没干、之后每次
# 触发都 skip（2026-12-04 08:37 现场：taken=4 / 脏表 seq=4 / 08:45 那轮常规烘焙兜住了数据，
# 所以只看读数是看不出来的）。边沿触发下重来是有界的：一次写只触发一次，systemd 不会并发起两个。
# **绝不"先删后处理"**：烘焙失败时删掉条目＝那次请求被静默丢掉，而读面上只剩"没有待处理"。
URGENT_PATH = os.path.join(DATA_DIR, "carrier_urgent.json")
URGENT_TAKEN = os.path.join(DATA_DIR, "carrier_urgent.taken.json")


def read_urgent():
    return read_json(URGENT_PATH, default={}) or {}


def urgent_pending(doc, taken):
    """剩余条目（消费后重写用）：market 置 False、accounts 减掉已烘过的。"""
    remaining = dict(doc or {})
    remaining["market"] = False
    remaining["accounts"] = []
    remaining["kinds"] = list(doc.get("kinds") or [])
    return remaining


def urgent_has_pending(doc):
    """脏表里还有没有未处理的意图：market 广播位，或 accounts 里还有账号。

    §URGENT-EDGE 2026-12-04：这是"被打断也要能重来"的唯一依据。成功收尾会把这两位都落下
    （`urgent_pending`），所以"taken 已推进、但表里仍有待处理项"只可能是上一次跑到一半没了
    —— 此时必须重来，不能按 seq 相等就退。
    """
    if bool((doc or {}).get("market")):
        return True
    return any(isinstance(u, str) and u for u in ((doc or {}).get("accounts") or []))


def urgent_gate(doc=None, taken=None):
    """返回 (state, seq, taken)：state in {idle, done, resume, work}。

    复用 consume_urgent 的既有判据，避免 main 与 consume 两处漂移：
      idle   : seq <= 0
      done   : tseq > seq 或 (tseq == seq 且脏表已无 pending)
      resume : tseq == seq 但仍有 pending（上次跑到一半被打断）
      work   : 其他（新 seq / 首次）
    """
    if doc is None:
        doc = read_urgent()
    if taken is None:
        taken = read_json(URGENT_TAKEN, default={}) or {}
    seq = int(doc.get("seq") or 0)
    if seq <= 0:
        return "idle", 0, taken
    tseq = int(taken.get("seq") or 0)
    if tseq > seq or (tseq == seq and not urgent_has_pending(doc)):
        return "done", seq, taken
    if tseq == seq:
        return "resume", seq, taken
    return "work", seq, taken


def consume_urgent(accounts, extra_args, sleep_sec, timeout_sec):
    """A7-12 的唯一入口：返回 (rc, done_uids)。"""
    doc = read_urgent()
    taken = read_json(URGENT_TAKEN, default={}) or {}
    state, seq, _taken = urgent_gate(doc, taken)
    if state == "idle":
        print("FANOUT_URGENT idle reason=no_seq")
        return 0, []
    if state == "done":
        print("FANOUT_URGENT skip reason=already_taken taken_seq=%s seq=%s"
              % (taken.get("seq"), seq))
        return 0, []
    if state == "resume":
        print("FANOUT_URGENT resume seq=%s（上次记录已推进但仍有待处理项：按未完成重来）" % seq)
    market = bool(doc.get("market"))
    wanted = [u for u in (doc.get("accounts") or []) if isinstance(u, str)]
    target = accounts if market else [u for u in accounts if u in wanted]
    # 2026-12-16 §7.5.5：wanted 中无资格（无 box_key / qmt 关）的账号必须显式读数，不得静默丢。
    ineligible = [] if market else [u for u in wanted if u not in accounts]
    if ineligible:
        print("FANOUT_URGENT_INELIGIBLE seq=%d uids=%s" % (seq, ",".join(ineligible)))
    print("FANOUT_URGENT seq=%d market=%s kinds=%s targets=%d"
          % (seq, market, ",".join(doc.get("kinds") or []), len(target)))
    if not target and wanted:
        try:
            os.remove(URGENT_TAKEN)
        except OSError:
            pass
        print("FANOUT_URGENT skip reason=no_eligible_targets")
        return 1, []
    # ① 先落 taken（快照 seq）：**先记后做**，宁可重复做一次也不静默丢请求。
    atomic_json(URGENT_TAKEN, {"seq": seq, "at": doc.get("at"), "market": market,
                               "accounts": target})
    failed = []
    for i, uid in enumerate(target):
        if i:
            time.sleep(max(0.0, sleep_sec))
        rc = bake_one(uid, timeout_sec, extra_args)
        if rc != 0:
            failed.append(uid)
    if failed:
        # 失败⇒**保留**这些账号在脏表里（连同 market 旗标），下一轮继续；taken 不推进。
        keep = urgent_pending(doc, taken)
        keep["accounts"] = failed
        keep["market"] = market
        keep["seq"] = seq
        # ★ 2026-12-04 §URGENT-EDGE：`.path` 已改 `PathModified=`（边沿触发）⇒ **这里写一次就是
        #   再触发一次**。反复失败时若无条件重写，几秒内就能把 `.path` 打成
        #   unit-start-limit-hit（12-03 23:00 就是这个形态，只是当时由 PathExists 电平反复点火）。
        #   所以只在盘上内容与待处理内容**实质不同**时才写：保留语义不变（pending 就在文件里），
        #   但同样的内容不会自激。下一轮由 retry timer（06:00-15:59 每 2 分钟）或下一次引擎写入带来。
        cur = read_urgent()
        rewrote = cur != keep
        if rewrote:
            atomic_json(URGENT_PATH, keep)
        try:
            os.remove(URGENT_TAKEN)
        except OSError:
            pass
        print("FANOUT_URGENT fail kept=%s rewrite=%s"
              % (",".join(failed), "yes" if rewrote else "no"))
        return 1, target
    # ③ 成功：按 seq 比对后重写剩余条目（期间别人又写了新 seq ⇒ 保留新的那份）。
    now_doc = read_urgent()
    if int(now_doc.get("seq") or 0) > seq:
        print("FANOUT_URGENT advance current=%s seq=%s（新请求已到，保留）"
              % (now_doc.get("seq"), seq))
    else:
        atomic_json(URGENT_PATH, urgent_pending(doc, taken))
    return 0, target


# 必须无条件进 journal 的子进程读数前缀（2026-12-04 §URGENT-EDGE 第二半）。
# 为什么需要：这里只回传子进程**最后 8 行**，而烘焙器每天都会在**早期**打几条"某条腿在不在动"的
# 读数（持仓码、新闻闸计数、炸板池陈旧、止盈计划覆盖、四象限观测落表行数）。落在 tail 窗口之外的
# 那几条就永远进不了 journal ⇒ 一条腿静默失效时读面上与"今天恰好没数据"完全同形（12-04 的
# `HOTRELOAD_HELD_FALLBACK OperationalError('no such column: code')` 就是这么躲了一整天；
# 12-08 的 `HOTRELOAD_SECTOR_OBS day=… rows=…` 同理——它是判断"观测这轮到底写没写"的唯一读数）。
# 2026-12-09 §SECTOR-FACTOR 又补一类：`HOTRELOAD_SECTOR_MAP_JOIN mapped=/boards=/hit=` 是
# 「象限连接键与 `sector_state` 是否同源」的唯一读数（`hit=0 且 mapped>0` ＝表在但查不到，
# 买入侧全票弃权且读面只有安静的"弃权"）。它同样打在早期，不在这里点名就会被 tail-8 吃掉——
# 本批实测：17:20 那次重烘的 journal 里一行都没留下，只能靠事后翻产物 PARAMS 自证。
# 每类最多转发 CRIT_PER_PREFIX 行，防止异常时刷屏。
CRIT_PREFIXES = ("HOTRELOAD_HELD", "HOTRELOAD_NEWS_GATE",
                 "HOTRELOAD_TP_PLAN", "PREGEN_BLAST_STALE",
                 "HOTRELOAD_SECTOR_OBS", "HOTRELOAD_SECTOR_MAP_JOIN",
                 # §PARAMS-AUDIT 2026-12-11：烘参逐键 diff 读数。它打在发布前中段，
                 # 不进这里就会被 tail-8 截掉 —— "这次到底改了几个键"从此看不见。
                 "HOTRELOAD_PARAMS_DIFF",
                 # 同一批的保留策略读数（keep/versions/pruned/freed_bytes）：快照目录涨到多大
                 # 只有这一行说得出口，不进这里就永远看不见（实测单份 ~20MB，不是"可忽略"）。
                 "HOTRELOAD_PARAMS_SNAPSHOT",
                 # §WL-SELFCHECK（2026-12-16）：产物白名单自检读数打在中段，不进这里会被
                 # tail-8 截掉，journal 验收（§8 ④）读不到 n/db/sha。
                 "HOTRELOAD_WL_SELFCHECK",
                 # §FANOUT-SHARED-OBS 2026-12-29：共享层 stale/fail 读数必须越过 tail-4。
                 "HOTRELOAD_SHARED_PRECAL_STALE",
                 "HOTRELOAD_SHARED_DAILY_BARS_NEED_STALE",
                 "HOTRELOAD_SHARED_MINUTE_BARS_NEED_STALE",
                 "HOTRELOAD_SHARED_SECTOR_MAP_STALE",
                 "HOTRELOAD_SHARED_SECTOR_STALE",
                 "HOTRELOAD_SHARED_FLOW_STALE",
                 "HOTRELOAD_SHARED_VWAP_CURVES_STALE",
                 "HOTRELOAD_SHARED_BUCKETS_STALE",
                 "HOTRELOAD_SHARED_TMACRO_FALLBACK_STALE",
                 "HOTRELOAD_SHARED_STALE",
                 "HOTRELOAD_PRECALC_STALE",
                 "HOTRELOAD_PRECAL_ENSURE_FAIL")
CRIT_PER_PREFIX = 3


def relay_critical(uid, text):
    """把 CRIT_PREFIXES 命中的行无条件转发到 journal（不进 tail 截断，按类限量）。"""
    seen = {}
    for raw in (text or "").splitlines():
        line = raw.strip()
        if not line:
            continue
        for pfx in CRIT_PREFIXES:
            if not line.startswith(pfx):
                continue
            n = seen.get(pfx, 0)
            if n >= CRIT_PER_PREFIX:
                break
            seen[pfx] = n + 1
            print("  [%s] ! %s" % (uid, line[:200]))
            break


def _qc_strategies(qc):
    qc = qc if isinstance(qc, dict) else {}
    q = qc.get("qmt")
    if not isinstance(q, dict):
        r = qc.get("rules")
        if isinstance(r, dict):
            q = r.get("qmt")
    v = q.get("strategies") if isinstance(q, dict) else None
    return [str(x) for x in v] if isinstance(v, list) else []


def _account_whitelist(uid):
    """auth.json 里该账号生效的实盘白名单（只读；空/缺省按 §7.5.1 对齐 admin）。

    §WL-SELFCHECK（2026-12-16 / F-4）：json.loads 故意不吞异常——auth 值坏了就让它炸
    （fail-closed）；吞成 [] 会让 want_set 变空、整道判据静默失效。
    """
    doc = read_json(AUTH) or {}
    configs = doc.get("configs") or []
    vals = {}
    for c in configs:
        if c.get("key") == "quant_config_json_v1":
            u = str(c.get("user_id") or "")
            if u in (uid, DEFAULT_ACCOUNT_UID) and u not in vals:
                vals[u] = json.loads(c["value"]) if isinstance(c.get("value"), str) else c["value"]
    own = _qc_strategies(vals.get(uid))
    if own:
        return own
    if uid != DEFAULT_ACCOUNT_UID:
        admin = _qc_strategies(vals.get(DEFAULT_ACCOUNT_UID))
        if admin:
            return admin
    # 最后一级：与 Go 一致的 config.json 全局 rules.qmt.strategies
    try:
        gdoc = read_json(os.path.join(DATA_DIR, "config.json")) or {}
        gr = gdoc.get("rules") or {}
        gq = gr.get("qmt") if isinstance(gr, dict) else None
        gv = gq.get("strategies") if isinstance(gq, dict) else None
        if isinstance(gv, list) and gv:
            return [str(x) for x in gv]
    except Exception:  # noqa: BLE001
        pass
    return []


def acquire_account_lock(uid):
    """Try the same per-account lock that carrier_hot_reload_gz.py takes.

    The regular hotreload timer and the urgent side-policy service can overlap on
    the same account. Holding this lock across rebuild_stage + bake prevents one
    run from rebuilding the staging tree under another run that is still baking.
    Returns (state, fh) with state in ("locked", "busy", "unavailable").
    """
    if not os.path.isdir(DATA_DIR):
        return "unavailable", None
    path = os.path.join(DATA_DIR, "carrier_hotreload_%s.lock" % uid)
    try:
        fh = open(path, "a+")
    except OSError:
        return "unavailable", None
    try:
        fcntl.flock(fh.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        fh.close()
        return "busy", None
    except OSError:
        fh.close()
        return "unavailable", None
    return "locked", fh


def release_account_lock(fh):
    if fh is None:
        return
    try:
        fcntl.flock(fh.fileno(), fcntl.LOCK_UN)
    except OSError:
        pass
    try:
        fh.close()
    except OSError:
        pass


def acquire_global_lock():
    """全局单飞锁：常规热更 fanout 与 --urgent fanout 同时只能跑一个。

    锁文件放 DATA_DIR 根（与账号锁同目录；不落 staging、不进盒子投递面）。
    非阻塞：撞锁由调用方打印 FANOUT_GLOBAL_BUSY 并退 0，交给各自 timer 稍后重试。
    Returns (state, fh) with state in ("locked", "busy", "unavailable").
    """
    if not os.path.isdir(DATA_DIR):
        return "unavailable", None
    path = os.path.join(DATA_DIR, "carrier_fanout_global.lock")
    try:
        fh = open(path, "a+")
    except OSError:
        return "unavailable", None
    try:
        fcntl.flock(fh.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        fh.close()
        return "busy", None
    except OSError:
        fh.close()
        return "unavailable", None
    return "locked", fh


def release_global_lock(fh):
    if fh is None:
        return
    try:
        fcntl.flock(fh.fileno(), fcntl.LOCK_UN)
    except OSError:
        pass
    try:
        fh.close()
    except OSError:
        pass


def bake_one(uid, timeout_sec, extra_args):
    lock_state, lock_fh = acquire_account_lock(uid)
    if lock_state == "busy":
        print("FANOUT_ACCOUNT_BUSY uid=%s reason=account_locked" % uid)
        return 0
    try:
        work = rebuild_stage(uid)
        env = dict(os.environ)
        env.update({
            "CARRIER_BUILD_DIR": work,
            "QUANT_DATA_DIR": DATA_DIR,
            "CARRIER_OUT_DIR": OUT_DIR,
            # 老变量继续传：单账号兼容口（脚本认 --account-uid 优先，这里只是显式化）。
            "OWNER_UID": uid,
            "ACCOUNT_UID": uid,
        })
        if lock_state == "locked":
            env["CARRIER_ACCOUNT_LOCK_HELD"] = "1"
        cmd = [sys.executable, BAKE_SCRIPT, "--account-uid", uid, "--no-pregen"] + list(extra_args)
        # ★ `--no-pregen`：单账号预算 300s，而烘内 pregen 实测 277s（12-04 08:32 现场被砍在 300s）。
        #   precalc / sector_map 是**全局一次**的活，由 pregen(08:35) / sector-map(08:20) timer 产出，
        #   staging 会把当天那份一起拷进来 ⇒ 子进程不再重复跑。
        print("FANOUT_ACCOUNT uid=%s build=%s" % (uid, work))
        try:
            r = subprocess.run(cmd, env=env, capture_output=True, text=True, timeout=timeout_sec)
        except subprocess.TimeoutExpired:
            print("FANOUT_ACCOUNT_TIMEOUT uid=%s timeout=%ds" % (uid, timeout_sec))
            return 1
        out = (r.stdout or "") + (r.stderr or "")
        relay_critical(uid, out)
        for line in out.strip().splitlines()[-8:]:
            print("  [%s] %s" % (uid, line))
        # A child that raced an older lock owner reports 75: treat as benign busy, not failure.
        if r.returncode == 75:
            print("FANOUT_ACCOUNT_BUSY uid=%s reason=lock_busy" % uid)
            return 0
        # §WL-SELFCHECK（2026-12-16 / F-4）：发布前断言 stage 产物的白名单不含本账号 auth 之外
        # 的条目（挡 12-14 那次 stage 混进别账号 50 项的串味）。只判"多出来的"：少条目是合法的
        # （战法库停用会被 rebuild_snapshots 滤掉），多条目才是串味的指纹。
        want_set = set(_account_whitelist(uid))
        stage_doc = read_json(os.path.join(work, "qmt_gateway", "local_executor_params.json")) or {}
        got_wl = [str(x) for x in ((stage_doc.get("params") or {}).get("enabled_strategies") or [])]
        extra = [x for x in got_wl if x not in want_set]
        # 2026-12-16 §7.5.5：want_set 为空也比对（空名单账号的 stage 也必须为空，不得混进别账号白名单）
        if extra or (not want_set and got_wl):
            _opslog("carrier", "carrier_bake_result uid=%s ok=0 reason=wl_mismatch stage=%d auth=%d"
                    % (uid, len(got_wl), len(want_set)))
            print("FANOUT_WL_MISMATCH uid=%s stage=%d auth=%d extra=%s"
                  % (uid, len(got_wl), len(want_set), ",".join(extra[:5])))
            return 1
        # 即使 bake 返回 NOTHING_TO_DO（0）也要回存：这一轮的 staging 是权威的一手状态。
        persist_account_state(uid, work)
        if r.returncode != 0:
            _opslog("carrier", "carrier_bake_result uid=%s ok=0 rc=%d" % (uid, r.returncode))
            print("FANOUT_ACCOUNT_FAIL uid=%s rc=%d" % (uid, r.returncode))
            return r.returncode
        _opslog("carrier", "carrier_bake_result uid=%s ok=1 rc=0" % uid)
        return 0
    finally:
        release_account_lock(lock_fh)


def publish_one(uid, timeout_sec):
    """A7 两阶段的发布腿：不重建 staging，只消费上一腿留下的发布意图。"""
    lock_state, lock_fh = acquire_account_lock(uid)
    if lock_state == "busy":
        print("FANOUT_PUBLISH_BUSY uid=%s reason=account_locked" % uid)
        return 0
    try:
        env = dict(os.environ)
        env.update({"CARRIER_BUILD_DIR": stage_dir(uid), "QUANT_DATA_DIR": DATA_DIR,
                    "CARRIER_OUT_DIR": OUT_DIR, "OWNER_UID": uid, "ACCOUNT_UID": uid})
        if lock_state == "locked":
            env["CARRIER_ACCOUNT_LOCK_HELD"] = "1"
        cmd = [sys.executable, BAKE_SCRIPT, "--account-uid", uid, "--publish-only"]
        print("FANOUT_PUBLISH uid=%s" % uid)
        try:
            r = subprocess.run(cmd, env=env, capture_output=True, text=True, timeout=timeout_sec)
        except subprocess.TimeoutExpired:
            print("FANOUT_PUBLISH_TIMEOUT uid=%s" % uid)
            return 1
        for line in ((r.stdout or "") + (r.stderr or "")).strip().splitlines()[-6:]:
            print("  [%s] %s" % (uid, line))
        if r.returncode == 75:
            print("FANOUT_PUBLISH_BUSY uid=%s reason=lock_busy" % uid)
            return 0
        return r.returncode
    finally:
        release_account_lock(lock_fh)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--dry-run", action="store_true", help="只打印计划，不重建 staging、不烘焙")
    ap.add_argument("--only", default="", help="只跑这些账号（逗号分隔，排障用）")
    ap.add_argument("--sleep", type=float, default=1.5, help="账号之间的让核间隔（秒，默认 1.5）")
    ap.add_argument("--timeout", type=int, default=300, help="单账号烘焙超时（秒，默认 300）")
    ap.add_argument("--force", action="store_true", help="透传给烘焙器：跳过 sha 比对")
    ap.add_argument("--urgent-side-policy", action="store_true", help="透传给烘焙器：立刻处理 13:00 加急")
    ap.add_argument("--urgent", action="store_true",
                    help="A7-12：消费根级脏表 carrier_urgent.json（只烘它点名的账号）")
    ap.add_argument("--bake-only", action="store_true",
                    help="A7 两阶段：只烘全部账号，落发布意图，不写 manifest")
    ap.add_argument("--publish-only", action="store_true",
                    help="A7 两阶段：只发布已烘好的意图，账号间错峰 5-10s")
    args = ap.parse_args()

    accounts = accounts_with_carrier()
    if args.only.strip():
        want = [x.strip() for x in args.only.split(",") if x.strip()]
        accounts = [uid for uid in accounts if uid in want]
    if not accounts:
        # §HIGH-CHURN-FIX §13.4：零合格账号是**合法状态**（例如所有人都在用模拟盘）。
        # auth.json 读不到仍是 die（上面已判）。这里只打 SKIP 并退 0——但 FANOUT_SKIP
        # 是唯一的合法空集合输出（门禁 §298 锁住 die("no_accounts") 不许回潮）。
        # --only 点名了不合格的账号同样 SKIP，不提供绕过开关（能强烘无盒账号＝判据失效）。
        if args.only.strip():
            print("FANOUT_SKIP reason=only_not_eligible names=%s" % ",".join(
                x.strip() for x in args.only.split(",") if x.strip()))
        else:
            print("FANOUT_SKIP reason=no_physical_box")
        return 0
    print("FANOUT_PLAN accounts=%d %s" % (len(accounts), ",".join(accounts)))
    if args.dry_run:
        for uid in accounts:
            print("FANOUT_PLAN_ITEM uid=%s stage=%s" % (uid, stage_dir(uid)))
        print("FANOUT_RESULT dry_run=1 accounts=%d" % len(accounts))
        return 0

    if args.publish_only:
        gap = max(5.0, min(10.0, args.sleep * 5)) if args.sleep > 0 else 7.0
        failed = []
        for i, uid in enumerate(accounts):
            if i:
                time.sleep(gap)
            if publish_one(uid, args.timeout) != 0:
                failed.append(uid)
        print("FANOUT_PUBLISH_DONE accounts=%d failed=%d %s" % (
            len(accounts), len(failed), ",".join(failed)))
        if failed:
            print("FANOUT_RESULT FAIL publish=%s" % ",".join(failed))
            return 1
        print("FANOUT_RESULT OK publish_only=1 accounts=%d stagger=%.1fs" % (len(accounts), gap))
        return 0

    if args.urgent:
        state, seq, taken = urgent_gate()
        if state == "idle":
            print("FANOUT_URGENT idle reason=no_seq")
            print("FANOUT_RESULT OK urgent=1")
            return 0
        if state == "done":
            print("FANOUT_URGENT skip reason=already_taken taken_seq=%s seq=%s"
                  % (taken.get("seq"), seq))
            print("FANOUT_RESULT OK urgent=1")
            return 0

    lock_state, lock_fh = acquire_global_lock()
    if lock_state == "busy":
        print("FANOUT_GLOBAL_BUSY reason=global_locked")
        return 0
    if lock_state == "unavailable":
        print("FANOUT_GLOBAL_LOCK_UNAVAILABLE reason=open_failed")
    try:
        if args.urgent:
            state, seq, taken = urgent_gate()
            if state == "idle":
                print("FANOUT_URGENT idle reason=no_seq")
                print("FANOUT_RESULT OK urgent=1")
                return 0
            if state == "done":
                print("FANOUT_URGENT skip reason=already_taken taken_seq=%s seq=%s"
                      % (taken.get("seq"), seq))
                print("FANOUT_RESULT OK urgent=1")
                return 0
        rc_shared = bake_shared_once(timeout_sec=max(900, args.timeout))
        if rc_shared == 75:
            # 75 = 子进程撞上账号锁（HOTRELOAD_GZ_LOCK_BUSY）；良性 busy 退 0，靠 timer 重试。
            print("FANOUT_SHARED_BUSY reason=lock_busy")
            return 0
        if rc_shared != 0:
            die("shared_bake_failed:rc=%d" % rc_shared)

        extra = []
        if args.force:
            extra.append("--force")
        if args.urgent_side_policy:
            extra.append("--urgent-side-policy")
        if args.bake_only:
            extra.append("--bake-only")

        if args.urgent:
            rc, _done = consume_urgent(accounts, extra, args.sleep, args.timeout)
            print("FANOUT_RESULT %s urgent=1" % ("OK" if rc == 0 else "FAIL"))
            return rc

        failed = []
        for i, uid in enumerate(accounts):
            if i:
                time.sleep(max(0.0, args.sleep))
            if bake_one(uid, args.timeout, extra) != 0:
                failed.append(uid)
        print("FANOUT_DONE accounts=%d failed=%d %s" % (
            len(accounts), len(failed), ",".join(failed)))
        if failed:
            print("FANOUT_RESULT FAIL failed=%s" % ",".join(failed))
            return 1
        print("FANOUT_RESULT OK accounts=%d" % len(accounts))
        return 0
    finally:
        release_global_lock(lock_fh)


if __name__ == "__main__":
    sys.exit(main())
