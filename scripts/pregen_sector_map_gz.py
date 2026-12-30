#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§FLOW-SECTOR-JOIN 板块逐票连接键生产者（owner 2026-11-20 裁决 A：扩白名单 + 生产者）。

为什么需要这份文件：板块资金流腿（`_sector_delta_for`）的连接键是 **code -> 东财板块名**，
而云端此前**没有任何生产者**，所以这条腿天天弃权。`industry_map` 不能顶班：它是证监会门类
（79 个值，形如 "C39计算机、通信和其他电子设备制造业"），与 `sector_flow_daily.sector`
（东财板块名）交集为空——拿它当连接键会"看起来接上了、命中率恒 0"。

取数路径（盒子代取，广州对东财在 TLS 层被 RST）：
  1) `m:90+t:2` 行业板块列表（f12=BK 码，f14=板块名）；
  2) `m:90+t:3` 概念板块列表；
  3) 逐板块 `b:BKxxxx` 取成分股（f12=6 位代码，f14=名称）。
连接规则（确定性，两处各排一遍必漂）：
  **行业优先于概念**；同档按 BK 码升序；一只票只认第一个命中的板块。
  概念切片细、重叠多（同一只票挂十几个概念），拿它当主键会让 delta 落在最不稳定的切片上。

三条硬边界（改动前必读）：
  1. **全量或弃权**：任一板块分页没凑齐 `data.total` ⇒ 该板块整体丢弃并计入 failed。
     半张成分表会把一个板块的 delta 贴到错的一半票上，比弃权贵得多。
  2. **覆盖率闸**：成功板块 < 60% 或映射股票 < 3000 只 ⇒ **不覆盖旧文件**、退出码 1，
     由热更链下一轮重试（宁可今天弃权，也不写一份看起来正常的残表）。
  3. **只读**：不碰 orders/fills/持仓，不写 params——它是烘参的输入，不是烘参本身。
  4. **两档独立降级**（2026-12-09 补）：行业/概念板块列表各自重试后仍失败时，只让那一档
     为空并打 `*_unavailable=<归因>`，**不 die**（概念列表上游常年间歇 502，行业优先已
     覆盖大多数票）。两档同时失败才 `board_list_failed`，两档同时为空才 `board_list_empty`。
     逐板块成分取数另有 `MEMBER_ATTEMPTS`/`MEMBER_SLEEP` 有界重试。

输出（BUILD_DIR 内）：`qmt_gateway/local_executor_sector_map.json`，day-keyed（跨日不留宿，
与 precalc 同一纪律）；热更链读它并烘进 `params.sector_map`。

English: produces the per-stock -> EastMoney board-name join key through the box relay,
industry boards first, concept boards second, all-or-nothing per board, day-keyed output.
"""
import json
import os
import signal
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timedelta, timezone

BUILD_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
DATA_DIR = os.environ.get("QUANT_DATA_DIR", "/var/lib/quant-trading-v2")
AUTH = os.environ.get("PREGEN_AUTH", os.path.join(DATA_DIR, "auth.json"))
OWNER_UID = os.environ.get("OWNER_UID", "u_1785377969825355000")
OUT_PATH = os.path.join(BUILD_DIR, "qmt_gateway", "local_executor_sector_map.json")
# §FLOW-SECTOR-JOIN 云端侧（2026-11-20）：**同一份表**也给决策机引擎用。
# 云端的逐票板块腿历史上走 `GetStockIndustry`（东财直连 f127），而广州对东财在 TLS 层被 RST
# ⇒ 恒取不到名字 ⇒ 那条腿恒弃权且读数上无报错。引擎读这份 `<DataDir>/sector_map.json`
# （见 internal/data/sector_map.go），与载体共用同一个生产者，避免"载体接上了、云端没接"。
ENGINE_OUT = os.path.join(DATA_DIR, "sector_map.json")

# 上游分页大小：盒子中继与东财都对 pz 有 100 硬顶（实测 pz=500 仍只回 100），
# 所以一次 100、按 total 逐页翻；页数硬顶防上游 total 异常时的无界请求。
PAGE = 100
MAX_PAGES = 40
REQ_TIMEOUT = 20
SLEEP_MS = int(os.environ.get("SECTOR_MAP_SLEEP_MS", "40"))

# 覆盖率闸（结构常量，不是策略阈值）：低于它就不覆盖旧文件。可用环境变量在演练时放宽。
MIN_BOARD_OK_PCT = float(os.environ.get("SECTOR_MAP_MIN_OK_PCT", "60"))
MIN_STOCKS = int(os.environ.get("SECTOR_MAP_MIN_STOCKS", "3000"))

INDUSTRY_FS = "m:90+t:2"
CONCEPT_FS = "m:90+t:3"
MEMBER_FIELDS = "f12,f14"

# 板块列表与成分股的**有界**重试参数（2026-12-09 实测：盒子到东财是间歇性断连，
# 失败会成簇约 5s，紧循环重试全部落在同一簇内；间隔 2s 起步才有用）。
BOARD_LIST_ATTEMPTS = int(os.environ.get("SECTOR_MAP_LIST_ATTEMPTS", "5"))
BOARD_LIST_SLEEP = float(os.environ.get("SECTOR_MAP_LIST_SLEEP_SEC", "2.0"))
MEMBER_ATTEMPTS = int(os.environ.get("SECTOR_MAP_MEMBER_ATTEMPTS", "3"))
MEMBER_SLEEP = float(os.environ.get("SECTOR_MAP_MEMBER_SLEEP_SEC", "2.0"))

# §SECTOR-MAP-FAIL-NOTIFY（2026-12-30）：生产者失败必须同时走两条既有运维通道：
#   1) POST Alertmanager /api/v2/alerts（既有 SMTP 配置 → 运维邮箱 + webhook relay 落 alerts.jsonl）；
#   2) 追加站内信到 <DataDir>/messages.json，再给 quant.service MainPID 发 SIGUSR1 热加载。
# 文案/字段与 adj_rerun_notify_watch.py 保持同形（action=ops_notice）。按自然日（固定 UTC+8）
# 分通道去重：service 失败后每 180s 重试不会重复轰炸，但任一通道失败下次重试只补那一通道。
# 通知失败绝不能改变生产者退出码/覆盖原始 ABORT 读数。
CST = timezone(timedelta(hours=8))
NOTIFY_AM_URL = os.environ.get("SECTOR_MAP_NOTIFY_AM_URL", "http://127.0.0.1:9093/api/v2/alerts")
MESSAGES_PATH = os.environ.get("SECTOR_MAP_MESSAGES_PATH", os.path.join(DATA_DIR, "messages.json"))
NOTIFY_STATE = os.environ.get("SECTOR_MAP_NOTIFY_STATE", os.path.join(DATA_DIR, "sector_map_notify_state.json"))
QUANT_SERVICE = "quant.service"
NOTIFY_TIMEOUT = 8
NOTIFY_TITLE = "板块连接键生成失败（quant-sector-map）"
_LAST_ABORT_REASON = ""


def _now_cst():
    return datetime.now(CST)


def die(reason):
    global _LAST_ABORT_REASON
    _LAST_ABORT_REASON = str(reason)
    print("SECTOR_MAP_RESULT=ABORT reason=%s" % reason)
    sys.exit(1)


def _notify_day(day=None):
    return day or _now_cst().strftime("%Y%m%d")


def _notify_body(day, reason):
    return ("交易日 %s 板块连接键（sector_map）生产失败：%s。"
            "失败时不会覆盖旧表，quant-sector-map.service 会按策略自动重试；"
            "请检查 journalctl -u quant-sector-map.service 与盒端中继状态。"
            % (day, reason))


def _notify_state_for_day(day):
    try:
        with open(NOTIFY_STATE, "r", encoding="utf-8") as fh:
            st = json.load(fh)
        if not isinstance(st, dict):
            st = {}
    except Exception:
        st = {}
    cur = st.get("sector_map_fail")
    if not isinstance(cur, dict) or cur.get("day") != day:
        cur = {"day": day, "email": False, "inbox": False, "reason": ""}
    return st, cur


def _notify_state_save(st, cur):
    st["sector_map_fail"] = cur
    tmp = NOTIFY_STATE + ".tmp"
    try:
        parent = os.path.dirname(NOTIFY_STATE)
        if parent:
            os.makedirs(parent, exist_ok=True)
        with open(tmp, "w", encoding="utf-8") as fh:
            json.dump(st, fh, ensure_ascii=False, sort_keys=True)
        os.replace(tmp, NOTIFY_STATE)
    except Exception as exc:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        print("SECTOR_MAP_NOTIFY state_write_fail=%s" % exc.__class__.__name__)


def _notify_alertmanager(day, reason):
    now = datetime.now(timezone.utc)
    title = NOTIFY_TITLE
    body = _notify_body(day, reason)
    payload = [{
        "labels": {
            "alertname": "QuantSectorMapFailed",
            "severity": "critical",
            "instance": "quant-gz",
            "day": day,
        },
        "annotations": {"summary": title, "description": body},
        "startsAt": now.strftime("%Y-%m-%dT%H:%M:%SZ"),
        "endsAt": (now + timedelta(seconds=180)).strftime("%Y-%m-%dT%H:%M:%SZ"),
    }]
    data = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    req = urllib.request.Request(NOTIFY_AM_URL, data=data, method="POST",
                                 headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=NOTIFY_TIMEOUT) as resp:
        if resp.status != 200:
            raise RuntimeError("alertmanager_status_%d" % resp.status)
    print("SECTOR_MAP_NOTIFY event=fail channel=email result=ok day=%s" % day)


def _signal_quant_reload():
    r = subprocess.run(
        ["systemctl", "show", "-p", "MainPID", "--value", QUANT_SERVICE],
        stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, timeout=10)
    pid = int((r.stdout.strip() or "0"))
    if pid <= 1:
        raise RuntimeError("quant_mainpid_unavailable")
    os.kill(pid, signal.SIGUSR1)
    return pid


def _notify_inbox(day, reason):
    doc = {"messages": []}
    st_old = None
    if os.path.exists(MESSAGES_PATH):
        st_old = os.stat(MESSAGES_PATH)
        with open(MESSAGES_PATH, "r", encoding="utf-8") as fh:
            doc = json.load(fh)
        if not isinstance(doc, dict) or not isinstance(doc.get("messages"), list):
            raise ValueError("messages_json_bad_shape")
    msgs = doc.setdefault("messages", [])
    msg_id = "ops@sector-map@%s" % day
    exists = any(isinstance(item, dict) and item.get("id") == msg_id for item in msgs)
    if not exists:
        now = _now_cst()
        msgs.append({
            "id": msg_id,
            "code": "",
            "name": "",
            "level": "告警",
            "action": "ops_notice",
            "strategy": "",
            "time": now.strftime("%H:%M:%S"),
            "title": NOTIFY_TITLE,
            "body": _notify_body(day, reason),
            "direction": "",
            "generated_at": now.isoformat(),
            "scope": "",
        })
        parent = os.path.dirname(MESSAGES_PATH)
        if parent:
            os.makedirs(parent, exist_ok=True)
        tmp = MESSAGES_PATH + ".tmp-sector-map-notify"
        with open(tmp, "w", encoding="utf-8") as fh:
            json.dump(doc, fh, ensure_ascii=False, indent=2)
        if st_old is not None:
            os.chmod(tmp, st_old.st_mode & 0o777)
            if os.geteuid() == 0:
                os.chown(tmp, st_old.st_uid, st_old.st_gid)
        os.replace(tmp, MESSAGES_PATH)
    # 即使消息已落盘也重试热加载信号：首次信号失败时下一次重试只补信号、不重复插消息。
    pid = _signal_quant_reload()
    print("SECTOR_MAP_NOTIFY event=fail channel=inbox result=%s id=%s sigusr1_pid=%d" % (
        "present" if exists else "ok", msg_id, pid))
    return "present" if exists else "added"


def notify_failure(reason, day=None):
    """失败通知（永不抛）：按通道独立去重，Email/站内信任一失败不影响另一条。"""
    try:
        day = _notify_day(day)
        reason = str(reason or "unknown")[:300]
        st, cur = _notify_state_for_day(day)
        if not cur.get("reason"):
            cur["reason"] = reason
            _notify_state_save(st, cur)
        if not cur.get("email"):
            try:
                _notify_alertmanager(day, reason)
                cur["email"] = True
                _notify_state_save(st, cur)
            except Exception as exc:
                print("SECTOR_MAP_NOTIFY event=fail channel=email result=error err=%s" % describe(exc))
        else:
            print("SECTOR_MAP_NOTIFY event=fail channel=email result=already_sent day=%s" % day)
        if not cur.get("inbox"):
            try:
                _notify_inbox(day, reason)
                cur["inbox"] = True
                _notify_state_save(st, cur)
            except Exception as exc:
                print("SECTOR_MAP_NOTIFY event=fail channel=inbox result=error err=%s" % describe(exc))
        else:
            print("SECTOR_MAP_NOTIFY event=fail channel=inbox result=already_sent day=%s" % day)
    except Exception as exc:
        print("SECTOR_MAP_NOTIFY event=fail result=error err=%s" % describe(exc))


def describe(exc):
    """异常 → 可读的一行归因（**必须带 HTTP 状态码**）。

    2026-11-27 08:20 现场：`SECTOR_MAP_RESULT=ABORT reason=board_list_failed:HTTPError`
    ——类名把 `code`（401/404/502/503…）整个吞掉了，而"钥匙被拒""路径不存在""上游 503"
    三种情况的处置完全不同（补钥匙 / 换路径 / 等它自己恢复）。这一行是这条腿唯一的失败读数，
    丢掉状态码等于让下一次排障从零开始。
    """
    code = getattr(exc, "code", None)
    if code:
        return "%s:%s" % (exc.__class__.__name__, code)
    return exc.__class__.__name__


def _is_permanent_failure(exc):
    """HTTP 4xx（除 408/429）是明确答复：重试只会把一次失败放大成五倍延迟。"""
    code = getattr(exc, "code", None)
    if isinstance(exc, urllib.error.HTTPError) and code:
        return code < 500 and code not in (408, 429)
    return False


def with_retry(label, fn, attempts=3, base_sleep=20):
    """对**瞬时**失败重试（中继/WG/上游抖一下很常见，见 2026-11-27 08:20 实录）。

    只重试到 attempts 次；最后一次的异常照原样抛出，由调用方 die。
    永久失败（HTTP 401/403/404 等）立即抛出，不做无意义重试。
    幂等性由调用方保证（board_rows 只读、clist_pages 要么完整要么抛错）。
    """
    last = None
    for i in range(attempts):
        try:
            return fn()
        except (urllib.error.URLError, RuntimeError, ValueError, OSError) as exc:
            last = exc
            if _is_permanent_failure(exc):
                print("SECTOR_MAP_PERMANENT step=%s err=%s" % (label, describe(exc)))
                sys.stdout.flush()
                raise
            if i + 1 < attempts:
                print("SECTOR_MAP_RETRY step=%s attempt=%d/%d err=%s" % (
                    label, i + 1, attempts, describe(exc)))
                sys.stdout.flush()
                time.sleep(base_sleep * (i + 1))
    raise last


def load_endpoints():
    """从在册快照收集候选（gateway_url, token），运营账号优先、其余按文件序。

    钥匙与地址必须同一个来源：地址跟着钥匙的持有者走（Go 侧 feedEndpoint 同一条纪律）。
    环境变量 QUANT_GATEWAY_URL / QUANT_GATEWAY_TOKEN 只在演练时覆盖。
    """
    base = (os.environ.get("QUANT_GATEWAY_URL") or "").strip()
    token = (os.environ.get("QUANT_GATEWAY_TOKEN") or "").strip()
    if base and token:
        return [(base.rstrip("/"), token)]
    try:
        with open(AUTH, "r", encoding="utf-8") as fh:
            doc = json.load(fh)
    except (OSError, ValueError) as exc:
        die("auth_unreadable:%s" % exc.__class__.__name__)
    owner = []
    others = []
    seen = set()
    for c in (doc.get("configs") or []):
        if c.get("key") != "quant_config_json_v1":
            continue
        raw = c.get("value")
        try:
            qc = json.loads(raw) if isinstance(raw, str) else (raw or {})
        except ValueError:
            continue
        qmt = qc.get("qmt") or {}
        b = str(qmt.get("gateway_url") or "").strip().rstrip("/")
        t = str(qmt.get("token") or "").strip()
        if not b or not t:
            continue
        if (b, t) in seen:
            continue
        seen.add((b, t))
        item = (b, t)
        if c.get("user_id") == OWNER_UID:
            owner.append(item)
        else:
            others.append(item)
    out = owner + others
    if not out:
        if not any(c.get("key") == "quant_config_json_v1" and c.get("user_id") == OWNER_UID
                   for c in (doc.get("configs") or [])):
            die("owner_config_missing")
        die("gateway_endpoint_missing")
    return out


def _probe_endpoint(base, token):
    """探一次 relay 可用性：返回 ("ok"|"permanent"|"transient", 归因)。"""
    try:
        relay(base, token, {
            "kind": "clist", "fs": INDUSTRY_FS, "fields": MEMBER_FIELDS,
            "pn": "1", "pz": "1",
        })
        return "ok", ""
    except urllib.error.HTTPError as exc:
        why = describe(exc)
        if _is_permanent_failure(exc):
            return "permanent", why
        return "transient", why
    except (urllib.error.URLError, RuntimeError, ValueError, OSError) as exc:
        return "transient", describe(exc)


def load_endpoint():
    """选出第一台可用中继节点（403/401 的节点跳过，不再拿它做整天无用功）。"""
    env_base = (os.environ.get("QUANT_GATEWAY_URL") or "").strip()
    env_token = (os.environ.get("QUANT_GATEWAY_TOKEN") or "").strip()
    endpoints = load_endpoints()
    if env_base and env_token:
        return endpoints[0]
    transient_first = None
    for base, token in endpoints:
        state, why = _probe_endpoint(base, token)
        if state == "ok":
            return base, token
        print("SECTOR_MAP_ENDPOINT_SKIP endpoint=%s state=%s err=%s" % (base, state, why))
        sys.stdout.flush()
        if state == "transient" and transient_first is None:
            transient_first = (base, token)
    if transient_first:
        return transient_first
    die("no_relay_endpoint")


def relay(base, token, params):
    """取一次 /flow/money 中继响应，返回上游原始 body 的 dict（失败即异常）。"""
    url = base + "/flow/money?" + urllib.parse.urlencode(params)
    req = urllib.request.Request(url, headers={
        "Authorization": "Bearer " + token,
        "Accept": "application/json",
    })
    with urllib.request.urlopen(req, timeout=REQ_TIMEOUT) as resp:
        env = json.loads(resp.read().decode("utf-8", "replace"))
    if not env.get("ok"):
        raise RuntimeError("relay_not_ok status=%s err=%s" % (
            env.get("upstream_status"), env.get("err")))
    body = env.get("upstream_body") or ""
    if not body.strip():
        raise RuntimeError("relay_empty_body")
    out = json.loads(body)
    if not isinstance(out, dict):
        raise RuntimeError("relay_body_not_object")
    return out


def rows_of(payload):
    """解出 clist 的行集合与 total。

    东财 diff 有两种形态（实测 2026-11-19）：不带 np=1 回**索引 map**、带 np=1 回数组。
    盒子中继按生产腿只发四个参数（不带 np），所以这里两种都收，map 形态按索引排序
    保证同一份上游在同一台机上每次都排出同样的顺序（排序不稳定会让映射天天小幅漂）。
    """
    data = (payload or {}).get("data") or {}
    diff = data.get("diff")
    rows = []
    if isinstance(diff, dict):
        def idx(item):
            key = str(item[0])
            return int(key) if key.isdigit() else 0
        rows = [item[1] for item in sorted(diff.items(), key=idx)]
    elif isinstance(diff, list):
        rows = list(diff)
    total = data.get("total")
    try:
        total = int(total)
    except (TypeError, ValueError):
        total = -1
    return [r for r in rows if isinstance(r, dict)], total


def clist_pages(base, token, fs, fields):
    """逐页取全一个 clist 查询。**要么完整要么抛错**（边界 1）。"""
    out = []
    total = -1
    for page in range(1, MAX_PAGES + 1):
        payload = relay(base, token, {
            "kind": "clist", "fs": fs, "fields": fields,
            "pn": str(page), "pz": str(PAGE),
        })
        rows, page_total = rows_of(payload)
        if page == 1:
            total = page_total
        out.extend(rows)
        if not rows:
            break
        if total > 0 and len(out) >= total:
            break
        if len(rows) < PAGE:
            if total > 0 and len(out) < total:
                raise RuntimeError("short_page fs=%s page=%d got=%d/%d" % (
                    fs, page, len(out), total))
            break
        if SLEEP_MS > 0:
            time.sleep(SLEEP_MS / 1000.0)
    if total > 0 and len(out) < total:
        raise RuntimeError("incomplete fs=%s %d/%d" % (fs, len(out), total))
    return out


def board_rows(base, token, fs):
    """板块列表 → [(bk_code, board_name)]，按 BK 码升序（确定性）。"""
    rows = clist_pages(base, token, fs, MEMBER_FIELDS)
    out = []
    for row in rows:
        code = str(row.get("f12") or "").strip()
        name = str(row.get("f14") or "").strip()
        if not code.startswith("BK") or not code[2:].isdigit() or not name:
            continue
        out.append((code, name))
    return sorted(out, key=lambda item: item[0])


def try_board_list(label, base, token, fs):
    """板块列表 → (rows, None) 或 ([], 归因串)。失败**不抛**，由 main 决定降级还是 die。"""
    try:
        return with_retry(label, lambda: board_rows(base, token, fs),
                          attempts=BOARD_LIST_ATTEMPTS,
                          base_sleep=BOARD_LIST_SLEEP), None
    except (urllib.error.URLError, RuntimeError, ValueError, OSError) as exc:
        return [], describe(exc)


def members_of(base, token, bk_code):
    """一个板块的成分股 6 位代码（完整或抛错）。"""
    rows = clist_pages(base, token, "b:" + bk_code, MEMBER_FIELDS)
    codes = []
    for row in rows:
        code = str(row.get("f12") or "").strip()
        if len(code) == 6 and code.isdigit():
            codes.append(code)
    return codes


def members_with_retry(base, token, bk_code):
    """成分股取数包一层**有界**重试（边界 1 不变：完整或抛错）。

    为什么要逐板块重试：板块列表成功后，几百个 `b:BKxxxx` 仍会零星撞上同一种连接级瞬断。
    没有这一层，一次抖动就把该板块整体记 failed——单个没事，但成片失败会让 ok_pct 掉到
    60% 以下，整天弃权（读面上只有 `coverage_too_low`，看不出是"上游抖"还是"参数错"）。
    """
    return with_retry("members:%s" % bk_code,
                      lambda: members_of(base, token, bk_code),
                      attempts=MEMBER_ATTEMPTS, base_sleep=MEMBER_SLEEP)


def build_map(base, token, industry, concept):
    """行业优先、同档按码升序、先到先得；返回 (map, stats)。"""
    mapping = {}
    stats = {"boards_ok": 0, "boards_failed": 0, "failed_codes": []}
    for tier, boards in (("industry", industry), ("concept", concept)):
        for bk_code, name in boards:
            try:
                codes = members_with_retry(base, token, bk_code)
            except (urllib.error.URLError, RuntimeError, ValueError, OSError) as exc:
                stats["boards_failed"] += 1
                if len(stats["failed_codes"]) < 12:
                    stats["failed_codes"].append("%s:%s" % (bk_code, describe(exc)))
                continue
            if not codes:
                stats["boards_failed"] += 1
                continue
            stats["boards_ok"] += 1
            stats["%s_boards" % tier] = stats.get("%s_boards" % tier, 0) + 1
            for code in codes:
                if code not in mapping:
                    mapping[code] = name
            if SLEEP_MS > 0:
                time.sleep(SLEEP_MS / 1000.0)
    return mapping, stats


def main():
    day = _now_cst().strftime("%Y%m%d")
    base, token = load_endpoint()
    industry, industry_err = try_board_list("board_list_industry", base, token, INDUSTRY_FS)
    concept, concept_err = try_board_list("board_list_concept", base, token, CONCEPT_FS)
    # 两档**独立降级**：概念列表上游常年间歇 502（2026-12-09 实测 567 个概念板块的列表
    # 会整段失败），而行业优先本就把大多数票覆盖住了 ⇒ 概念块失败不该让整个生产者 die，
    # 否则连接键当天整天弃权、资金流板块腿与第 7 因子一起静默失效。
    # 但也不能"两档都空还给 OK"——那会写出一份空表覆盖旧文件。
    if industry_err and concept_err:
        die("board_list_failed industry=%s concept=%s" % (industry_err, concept_err))
    if not industry and not concept:
        die("board_list_empty")
    extra = ""
    if industry_err:
        extra += " industry_unavailable=%s" % industry_err
    if concept_err:
        extra += " concept_unavailable=%s" % concept_err
    print("SECTOR_MAP_BOARDS industry=%d concept=%d%s" % (
        len(industry), len(concept), extra))
    sys.stdout.flush()
    mapping, stats = build_map(base, token, industry, concept)
    attempted = stats["boards_ok"] + stats["boards_failed"]
    ok_pct = (100.0 * stats["boards_ok"] / attempted) if attempted else 0.0
    print("SECTOR_MAP_FETCH ok=%d failed=%d ok_pct=%.1f stocks=%d %s" % (
        stats["boards_ok"], stats["boards_failed"], ok_pct, len(mapping),
        " ".join(stats["failed_codes"])))
    sys.stdout.flush()
    # 覆盖率闸（边界 2）：残表不覆盖旧文件，交给热更链下一轮重试。
    if ok_pct < MIN_BOARD_OK_PCT or len(mapping) < MIN_STOCKS:
        die("coverage_too_low ok_pct=%.1f<%s stocks=%d<%d" % (
            ok_pct, MIN_BOARD_OK_PCT, len(mapping), MIN_STOCKS))
    doc = {
        "day": day,
        "generated_at": int(time.time()),
        "count": len(mapping),
        "industry_boards": len(industry),
        "concept_boards": len(concept),
        "industry_unavailable": bool(industry_err),
        "concept_unavailable": bool(concept_err),
        "boards_ok": stats["boards_ok"],
        "boards_failed": stats["boards_failed"],
        "industry_mapped": stats.get("industry_boards", 0),
        "concept_mapped": stats.get("concept_boards", 0),
        "sector_map": mapping,
    }
    os.makedirs(os.path.dirname(OUT_PATH), exist_ok=True)
    tmp = OUT_PATH + ".tmp"
    with open(tmp, "w", encoding="ascii") as fh:
        json.dump(doc, fh, ensure_ascii=True, sort_keys=True)
    os.replace(tmp, OUT_PATH)
    # 云端引擎那份（§FLOW-SECTOR-JOIN）：写失败只警告，绝不因为数据目录权限把载体那份也拖掉
    # （载体那份才是执行腿的输入；引擎那份是让云端逐票板块 delta 也活过来）。
    try:
        os.makedirs(os.path.dirname(ENGINE_OUT), exist_ok=True)
        etmp = ENGINE_OUT + ".tmp"
        with open(etmp, "w", encoding="ascii") as fh:
            json.dump(doc, fh, ensure_ascii=True, sort_keys=True)
        os.replace(etmp, ENGINE_OUT)
    except OSError as exc:
        print("SECTOR_MAP_ENGINE_WRITE_FAIL %s path=%s" % (exc.__class__.__name__, ENGINE_OUT))
    print("SECTOR_MAP_RESULT=OK day=%s count=%d boards_ok=%d boards_failed=%d path=%s" % (
        day, len(mapping), stats["boards_ok"], stats["boards_failed"], OUT_PATH))
    return 0


def run():
    """生产入口：失败时先发运维通知，再原样保留退出码/异常。"""
    global _LAST_ABORT_REASON
    _LAST_ABORT_REASON = ""
    try:
        return main()
    except SystemExit as exc:
        if exc.code not in (0, None):
            notify_failure(_LAST_ABORT_REASON or ("exit_code=%s" % exc.code))
        raise
    except Exception as exc:
        reason = "exception:%s" % describe(exc)
        print("SECTOR_MAP_RESULT=ABORT reason=%s" % reason)
        notify_failure(reason)
        raise


def _cli_notify_failed(args):
    """systemd ExecStopPost 兜底：覆盖超时/被杀/未捕获崩溃（成功退出时静默）。"""
    result = args[0] if len(args) > 0 else ""
    exit_code = args[1] if len(args) > 1 else ""
    exit_status = args[2] if len(args) > 2 else ""
    if result == "success" or (not result and exit_status in ("", "0")):
        return 0
    day = _notify_day()
    _st, cur = _notify_state_for_day(day)
    reason = cur.get("reason") or (
        "service_result=%s exit_code=%s exit_status=%s" % (
            result or "unknown", exit_code or "unknown", exit_status or "unknown"))
    notify_failure(reason, day=day)
    return 0


if __name__ == "__main__":
    if len(sys.argv) > 1 and sys.argv[1] == "--notify-failed":
        sys.exit(_cli_notify_failed(sys.argv[2:]))
    sys.exit(run())
