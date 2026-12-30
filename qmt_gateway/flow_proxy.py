#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""qmt_gateway.flow_proxy — §FLOW-MONEY 资金流取数中继（2026-11-19，owner 裁决"资金路选 A"）。

为什么要有这一层（现场实测，不是推断）：
  - 决策机（广州 Ubuntu）对东财全族不可达：push2 / push2his / push2delay 的 /api/qt/*
    一律在 TLS 握手后被 RST（curl 报 Empty reply from server）。同日熔断日志按路径去重
    3495 次，日K 734 / fflow 521 / clist 476+383 / 指数点位 412+373 —— 四条腿全断，
    系统是靠腾讯/新浪兜底在跑。
  - 盒子（Win 物理机）实测可达：EM_HIS=200 / EM_CLIST=200（经 WireGuard 隧道验过）。
  ⇒ 由盒子代取，广州经既有 WG HTTP 通道（10.77.0.2:8789，Bearer 同一把钥匙）来拿。

三条硬边界（改动前必读）：
  1. **只做白名单中继，不是通用代理**：上游 host 与 path 在本模块写死，外部只能传
     secid / klt / lmt / fs / fields / pn / pz 这类受限参数，逐项校验后才拼 URL。
     绝不接受任意 URL —— 否则盒子就成了任何人都能打的出网跳板。
  2. **原样回传上游 body**（包在 upstream_body 字符串里）：广州侧继续用既有解析器
     （parseMoneyFlowHistory / parseSectorList），两边不会各长一份形状而漂开。
  3. **必须缓存**：广州被东财挡住的那一天，请求量是"每轮给几百只票各取一次"的量级；
     这一层若不再兜一层 TTL 缓存，等于把风暴原样搬到盒子上，把盒子也一起打封。
     缓存键含全部受限参数，负结果同样缓存（上游抖动时不让每个调用都去撞一次）。

English: allow-listed, TTL-cached relay of EastMoney fund-flow/clist endpoints, so the
decision host (which EastMoney RSTs) can read flow data through the box (which can reach it).
"""
import datetime
import email.utils
import http.client
import json
import logging
import os
import re
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

log = logging.getLogger("qmt_gateway.flow_proxy")

# 上游写死：外部参数不得影响 host/path（边界 1）。
#
# 两条 fflow 上游，分工是**实测出来的**（2026-11-19 盒子直连）：
#   - push2 的 `fflow/kline/get`（分时）：klt=1&lmt=0 回当日 240 根分钟累计，末根=当日累计。
#     指数与板块**都可用**（90.BK0420 实测 240 根）。这条是"今日腿"的主路。
#   - push2his 的 `fflow/daykline/get`（日K）：klt=101 回逐日历史，但**从盒子打它是间歇性
#     断连**（同一分钟里连续两次 ERR，而指数腿此前刚成功过）；且它不接受 90.BK 板块 secid
#     （直接 connection closed）。所以它只作历史腿，并作今日腿的兜底。
_EM_FFLOW_INTRADAY = "https://push2.eastmoney.com/api/qt/stock/fflow/kline/get"
_EM_FFLOW_DAILY = "https://push2his.eastmoney.com/api/qt/stock/fflow/daykline/get"
_EM_CLIST = "https://push2.eastmoney.com/api/qt/clist/get"

# §CLIST-FALLBACK（2026-12-30）：push2 `clist/get` 连接级断连时的替代上游。
# 现场：盒子到 push2 的 clist 持续 RemoteDisconnected，但 datacenter-web 的板块成分表与
# push2 的 `ulist.np/get` 均 200（同一台盒实测）。这里只在上游连接级失败时落回：
#   - 板块列表：datacenter `RPT_BOARD_CONSTITUENT` 取板块主数据（按类型 2/3）+ ulist 取行情；
#   - 板块成分：同一张表取成员代码，ulist 批量取名称/行情，按 pn/pz 切片合成既有 clist 形状。
# 不改变主路参数面与白名单，也不把失败改成成功：替代上游失败仍如实回 ok=false/502。
_EM_DATACENTER = "https://datacenter-web.eastmoney.com/api/data/v1/get"
_EM_ULIST_NP = "https://push2.eastmoney.com/api/qt/ulist.np/get"
_CLIST_FALLBACK_TIERS = {"m:90+t:2": "2", "m:90+t:3": "3"}
_CLIST_FALLBACK_DC_PAGE = 5000
_CLIST_FALLBACK_DC_MAX_PAGES = 20
_CLIST_FALLBACK_BATCH = 100
_CLIST_FALLBACK_QUOTE_TTL = 30.0
_CLIST_FALLBACK_META_TTL = 1800.0
_CLIST_PRIMARY_COOLDOWN_SEC = 60.0
_BK_CODE_RE = re.compile(r"^BK\d{2,6}$")

# 盒子上是 Windows 客户端，UA/Referer 与生产东财腿保持一致（缺了会被回 403/空体）。
_UA = ("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
       "(KHTML, like Gecko) Chrome/120 Safari/537.36")
_REFERER = "https://quote.eastmoney.com/"

# 资金流字段：f51 日期 + f52 主力 / f53 小单 / f54 中单 / f55 大单 / f56 超大单（元）。
# fields2 的第 7 列（f57 主力净占比）是给**历史回填**用的：上游不直接给当日成交额，
# 但 f57 = 主力净额/成交额×100，回填脚本用它反推 amount 与 delta（一个商，不是第二套公式）。
# 广州侧的解析器只按位置取前 6 列（parseMoneyFlowHistory 的 emFFlowRowFields），
# 多出来的这一列对它无影响——这一点在加列前已核对过。
_FFLOW_FIELDS = "f51,f52,f53,f54,f55,f56,f57"

# 板块列表只放行两个市场与一组字段；多一个都不认（宁可 400，也不让参数面长出去）。
_CLIST_FS = ("m:90+t:2", "m:90+t:3")  # 行业板块 / 概念板块
# §FLOW-SECTOR-JOIN（owner 2026-11-20 裁决 A）：板块**成分股**查询 `fs=b:BKxxxx`。
# 这是"扩白名单"的唯一新增面：只为 §FLOW-SECTOR-JOIN 的日级生产者提供成分表，
# 不放行任何个股市场（`m:0+t:6` 之类仍然 400）。BK 码逐段校验，理由同 valid_secid。
_CLIST_MEMBER_FS_RE = re.compile(r"^b:BK\d{2,6}$")
_CLIST_FIELDS = ("f12", "f14", "f3", "f6", "f20", "f62", "f104", "f105", "f184")

# 缓存 TTL：当日分时与板块列表 30s（与引擎 60s TTL 对齐，留一半余量）；
# 逐日历史 5min（盘后补数，一天只变一次）。
_TTL_FFLOW_INTRADAY = 30.0
_TTL_FFLOW_HISTORY = 300.0
_TTL_CLIST = 30.0

_cache = {}
_cache_lock = threading.Lock()
_CACHE_MAX = 256

# 替代上游的局部缓存（与主路 `_cache` 分开：fetch_*_now 的「不碰 _cache」契约不变）。
_fb_cache = {}
_fb_lock = threading.Lock()
_fb_cache_max = 512
_stock_name_cache = {}
_clist_primary_down_until = 0.0


def _env_num(name, default, low, high):
    """读一个数值环境变量（非法/越界一律回落出厂档，绝不抛——网关起不来比慢更糟）。"""
    raw = os.environ.get(name)
    if raw is None or str(raw).strip() == "":
        return default
    try:
        val = float(raw)
    except (TypeError, ValueError):
        return default
    if val < low or val > high:
        return default
    return val


def _env_sleeps(name, default_ms):
    """读"逗号分隔的毫秒间隔"，返回秒元组；任一项非法即整串回落出厂档。

    `default_ms` 本身也是**毫秒**（与变量同名同单位，避免出现"默认是秒、环境变量是毫秒"
    这种一格错档；首版就是这样把 1500 秒当成默认间隔，测试当场咬出来）。
    """
    raw = os.environ.get(name)
    if raw is None or str(raw).strip() == "":
        parts = list(default_ms)
    else:
        parts = str(raw).split(",")
    out = []
    for part in parts:
        part = str(part).strip()
        if part == "":
            continue
        try:
            ms = float(part)
        except (TypeError, ValueError):
            return tuple(float(v) / 1000.0 for v in default_ms)
        if ms < 0 or ms > 60000:
            return tuple(float(v) / 1000.0 for v in default_ms)
        out.append(ms / 1000.0)
    return tuple(out) or tuple(float(v) / 1000.0 for v in default_ms)


# §FLOW-MONEY-RETRY（2026-12-09）：连接级瞬断的**有界重试**。
#
# 现场定性（不是推测）：盒子到东财是**间歇性断连**，不是"HTTPS 被关"——
# 同一端点同日连续 5 次里 0~4 次成功，失败形态一律是 `RemoteDisconnected:
# Remote end closed connection without response`（连 HTTP 状态码都没有，属连接级瞬断）。
# 没有重试时这类抖动直穿到 `/flow/money` 的 502，下游（资金流腿 / 板块映射生产者）
# 当天就弃权，而读面上只写"upstream unavailable"，看不出是上游抖动还是参数错。
#
# 三条纪律（改动前必读）：
#  1. **只重试连接级失败**：HTTP 4xx/5xx 是上游明确答复（参数错/被封），重试无意义；
#     `FlowProxyError` 是调用方参数非法，更不能重试。
#  2. **必须留间隔**：实测"立即重试"对 `clist m:90+t:2` 是 0/4（同一时间窗内照样被断），
#     间隔 2s 后 4/4 成功；所以用递增退避，不用紧循环。
#  3. **总预算有界**：Go 侧客户端是 12s 超时（`data.NewFlowProxy`），这里把"继续重试"
#     的累计墙钟压在 5s 内——首次尝试就卡满 8s 时不再叠加下一次，避免网关自己拖过客户端超时。
RETRY_ATTEMPTS = int(_env_num("FLOW_PROXY_RETRY_ATTEMPTS", 3, 1, 6))
RETRY_SLEEPS = _env_sleeps("FLOW_PROXY_RETRY_SLEEP_MS", (1500, 3000))
RETRY_BUDGET_SEC = _env_num("FLOW_PROXY_RETRY_BUDGET_SEC", 5.0, 0.0, 60.0)


# §ADAPTIVE-THROTTLE（2026-12-12，方案 §5.4 下一批落地）：上游限流头透传。
# 边界（改动前必读）：
#  1. 这一层**只透传、不记状态**——不引入 AIMD（rate/okStreak/until 无处安放，塞进
#     carrier_state.json 就是第二本账，且盒子时钟不可信）。状态机仍只在云端 Go 进程。
#  2. **不重试**：429/503 是上游明确答复（"打太快"/"稍后再来"），重试只会放大压力；
#     连接级瞬断才走上面的 RETRY_* 有界重试。
#  3. 透传 = 把 Retry-After（秒数或 HTTP-date）折成非负毫秒，随 payload 回给云端调用方
#     （`retry_after_ms` 字段），并打一行独立日志 `FLOW_PROXY_UPSTREAM_429`，
#     **绝不拼进既有 FLOW_PROXY_FAIL**（后者是连接级失败，处置方向不同）。
#  4. 日志锚点纯 ASCII（GBK 传回乱码会让判据永久假绿），且 Retry-After 永远非负
#     （负数在 time.After 语义里等于立即重拨，比没有这个头更糟）。
def parse_retry_after_ms(value):
    """把 Retry-After 头折成非负毫秒；缺失/非法/过去时间一律 0。

    RFC 7231 两种形态都认：delta-seconds（"30"）与 HTTP-date
    （"Wed, 21 Oct 2015 07:28:00 GMT"）。与 Go 侧 internal/httpx.ParseRetryAfter
    同口径，两边不各写一份判据。
    """
    if value is None or str(value).strip() == "":
        return 0
    text = str(value).strip()
    try:
        # 形态一：delta-seconds（"30"）；非正数＝上游已经过期，按"无该头"处理（返回 0）。
        secs = float(text)  # delta-seconds
        if secs <= 0:
            return 0
        return int(secs * 1000)
    except (TypeError, ValueError):
        pass
    # 形态二：HTTP-date；解析失败/无时区/已过去一律 0，绝不返回负数（负数＝立即重拨）。
    try:
        when = email.utils.parsedate_to_datetime(text)
    except (TypeError, ValueError, IndexError):
        return 0
    if when is None:
        return 0
    if when.tzinfo is None:
        when = when.replace(tzinfo=datetime.timezone.utc)
    delta = (when - datetime.datetime.now(datetime.timezone.utc)).total_seconds()
    if delta <= 0:
        return 0
    return int(delta * 1000)


class FlowProxyError(Exception):
    """参数非法（网关转 400）——与"上游不可用"（502）分开，处置方向不同。"""


def valid_secid(value):
    """secid 白名单校验：指数/个股 `1.000001`、`0.399001`，板块 `90.BK0420`。

    为什么逐段校验而不是正则通配：secid 会直接拼进上游 URL，任何能带 `&`/`/`/`?`
    的串都等于把路径控制权交出去（边界 1）。
    """
    if not isinstance(value, str) or value.count(".") != 1:
        return False
    market, code = value.split(".", 1)
    if market in ("0", "1"):
        return len(code) == 6 and code.isdigit()
    if market == "90":
        return code.startswith("BK") and code[2:].isdigit() and 2 <= len(code[2:]) <= 6
    return False


def build_fflow_intraday_url(secid):
    """当日分时（push2 fflow/kline）：klt=1&lmt=0 → 240 根分钟累计，末根=当日累计。"""
    if not valid_secid(secid):
        raise FlowProxyError("bad secid: %r" % (secid,))
    return ("%s?secid=%s&klt=1&lmt=0&fields1=f1,f2,f3,f4,f5,f6&fields2=%s"
            % (_EM_FFLOW_INTRADAY, secid, _FFLOW_FIELDS))


def build_fflow_daily_url(secid, klt, lmt):
    """逐日历史（push2his fflow/daykline）：klt=101 → 每根=当日净额。"""
    if not valid_secid(secid):
        raise FlowProxyError("bad secid: %r" % (secid,))
    if klt not in (1, 101):
        raise FlowProxyError("bad klt: %r" % (klt,))
    if not isinstance(lmt, int) or lmt < 0 or lmt > 2000:
        raise FlowProxyError("bad lmt: %r" % (lmt,))
    return ("%s?secid=%s&fields1=f1,f2,f3,f4,f5,f6&fields2=%s&klt=%d&lmt=%d"
            % (_EM_FFLOW_DAILY, secid, _FFLOW_FIELDS, klt, lmt))


def build_fflow_url(secid, klt, lmt):
    """拼 fflow 上游 URL（参数全校验；任一非法即 FlowProxyError）。

    按 klt 分流：1 = 当日分时（今日腿主路，指数/板块都可用）；101 = 逐日历史（历史腿）。
    """
    if klt not in (1, 101):
        raise FlowProxyError("bad klt: %r" % (klt,))
    if klt == 1:
        return build_fflow_intraday_url(secid)
    return build_fflow_daily_url(secid, klt, lmt)


def valid_clist_fs(fs):
    """clist 的 fs 白名单：两档板块列表 + 一条板块成分（`b:BKxxxx`）。"""
    if fs in _CLIST_FS:
        return True
    return bool(_CLIST_MEMBER_FS_RE.match(fs or ""))


def build_clist_url(fs, fields, pn, pz):
    """拼 clist 上游 URL（fs 必须命中白名单，fields 必须是允许字段的子集）。

    为什么**不带** `np=1`：实测（2026-11-19，盒子直连）带 np=1 时上游把 data.diff 回成
    **数组**，不带时回成**索引 map**——而 Go 侧 parseSectorList 只认 map 形态（生产两条
    板块腿都不带 np=1）。参数面照抄生产腿，广州侧才不会拿到一份自己解析不了的 body。
    另：上游对 pz 有 100 的硬顶（pz=500 仍只回 100 条），所以分页必须按 100 逐页翻。
    """
    if not valid_clist_fs(fs):
        raise FlowProxyError("bad fs: %r" % (fs,))
    wanted = [f.strip() for f in (fields or "").split(",") if f.strip()]
    if not wanted:
        raise FlowProxyError("empty fields")
    for name in wanted:
        if name not in _CLIST_FIELDS:
            raise FlowProxyError("field not allowed: %r" % (name,))
    if not isinstance(pn, int) or pn < 1 or pn > 20:
        raise FlowProxyError("bad pn: %r" % (pn,))
    if not isinstance(pz, int) or pz < 1 or pz > 500:
        raise FlowProxyError("bad pz: %r" % (pz,))
    # 参数面**逐字照抄生产腿**（getSectorListPrimary / getSectorListFromMirror）：
    # 只有 pn/pz/fs/fields 四个。绝不加 fltt=2 / invt=2 / po / fid——
    # fltt=2 会让上游把 f3（涨跌幅）从"整数基点"换成"已是百分数"，而 Go 侧
    # parseSectorList 固定 ÷100，于是涨跌幅会整体小 100 倍；f184 同理错档。
    # 这条是 2026-11-19 实测踩出来的：加了 fltt=2 后 f184=1.42 而 f62/f6=1.42%，
    # 与生产腿"万分比"口径对不上。
    return ("%s?pn=%d&pz=%d&fs=%s&fields=%s"
            % (_EM_CLIST, pn, pz, fs, ",".join(wanted)))


def fetch_upstream(url, timeout=8.0, ra_sink=None):
    """取上游原始 body。返回 (status, text)；HTTP 非 200 由调用方判失败，不在这里抛。

    §FLOW-MONEY-RETRY：连接级瞬断（`RemoteDisconnected` / 连接重置 / 超时）按
    `RETRY_ATTEMPTS` / `RETRY_SLEEPS` / `RETRY_BUDGET_SEC` 做有界重试；
    **HTTP 状态码结果不重试**（那是上游明确答复），重试耗尽后原样抛最后一次异常，
    由网关映射成 502（形状与改造前一致，只是多给了上游几次机会）。

    §ADAPTIVE-THROTTLE：`ra_sink` 是可选的 dict（调用方传入）；遇 429/503 时写入
    `retry_after_ms`（非负）。用 sink 而不是改返回值，是为了不破坏现有 (status, text)
    二元组契约（关卡与用例都按这个形状 mock）；它只是本次调用的出参，不是跨调用状态。
    """
    req = urllib.request.Request(url, headers={
        "User-Agent": _UA,
        "Referer": _REFERER,
        "Accept": "application/json, text/plain, */*",
    })
    attempts = max(1, int(RETRY_ATTEMPTS))
    started = time.time()
    last_exc = None
    for i in range(attempts):
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                if i > 0:
                    log.warning("[flow_proxy] 上游重试成功 attempt=%d/%d url=%s",
                                i + 1, attempts, url)
                return resp.status, resp.read().decode("utf-8", "replace")
        except urllib.error.HTTPError as exc:  # 4xx/5xx 也带上 body，便于判"被封"还是"参数错"
            try:
                body = exc.read().decode("utf-8", "replace")
            except Exception:  # noqa: BLE001 — 读 body 失败不该盖掉原始状态码
                body = ""
            # §ADAPTIVE-THROTTLE：429/503 是限流信号——透传 Retry-After + 独立日志行。
            # 不重试（这里 return，不进下面的连接级重试循环）、不记状态、只透传。
            if exc.code in (429, 503):
                ra_ms = parse_retry_after_ms(exc.headers.get("Retry-After") if exc.headers else None)
                log.warning("FLOW_PROXY_UPSTREAM_429 status=%d retry_after_ms=%d", exc.code, ra_ms)
                if ra_sink is not None:
                    ra_sink["retry_after_ms"] = ra_ms
            return exc.code, body
        except (urllib.error.URLError, http.client.HTTPException,
                ConnectionError, OSError) as exc:
            last_exc = exc
            if i >= attempts - 1:
                break
            delay = RETRY_SLEEPS[min(i, len(RETRY_SLEEPS) - 1)] if RETRY_SLEEPS else 0.0
            # 预算判据用"已耗时 + 本次等待"：连首次尝试就卡满 timeout 的情况也不再叠加，
            # 保证网关整体耗时不会把 12s 的 Go 客户端拖超时。
            if time.time() - started + delay >= RETRY_BUDGET_SEC:
                break
            log.warning("[flow_proxy] 上游连接级失败，%.1fs 后重试 attempt=%d/%d err=%s url=%s",
                        delay, i + 1, attempts, exc.__class__.__name__, url)
            time.sleep(delay)
    log.warning("[flow_proxy] 上游连接级失败且重试耗尽 err=%s url=%s",
                last_exc.__class__.__name__ if last_exc is not None else "unknown", url)
    if last_exc is None:
        raise RuntimeError("fetch_upstream failed without exception")
    raise last_exc


def _cached(key, ttl, producer):
    """按 key 做 TTL 缓存（边界 3）。返回 (payload, "hit"|"miss")。"""
    now = time.time()
    with _cache_lock:
        hit = _cache.get(key)
        if hit is not None and now - hit[0] < ttl:
            return hit[1], "hit"
    payload = producer()
    with _cache_lock:
        _cache[key] = (now, payload)
        if len(_cache) > _CACHE_MAX:
            # 键空间本身有限（secid×klt×lmt 有界），超限只做一次粗粒度修剪防长跑膨胀。
            for stale in list(_cache)[:64]:
                _cache.pop(stale, None)
    return payload, "miss"


def _fetch_fflow(url, ra_sink=None):
    """取一次 fflow 上游，返回 payload dict（含 ok/upstream_status/upstream_body/src）。"""
    status, body = fetch_upstream(url, ra_sink=ra_sink)
    ok = status == 200 and body.strip() not in ("", "null")
    if ok:
        # 200 但 data 为 null 同样是"没数据"，不能当成功回给广州（那边会解析失败后被
        # 当成一次性抖动反复重试）。判定放在这一层，两种读数的处置方向才能一致。
        try:
            ok = bool(json.loads(body).get("data"))
        except (ValueError, TypeError):
            ok = False
    out = {
        "ok": ok,
        "upstream_status": status,
        "upstream_body": body,
        "src": "eastmoney_fflow",
        "upstream_url": url,
    }
    # §ADAPTIVE-THROTTLE：429/503 的 Retry-After 透传给云端调用方（只透传、不记状态）。
    # 只在真的收到限流头时加这个键——正常 200 不加，避免调用方把 0 误读成"被限流 0ms"。
    if ra_sink is not None and "retry_after_ms" in ra_sink:
        out["retry_after_ms"] = ra_sink["retry_after_ms"]
    return out


def relay_fflow(secid, klt, lmt):
    """中继 fflow：返回 {ok, upstream_status, upstream_body, src, cache, upstream_url}。

    今日腿（klt=1）主路走 push2 分时，失败落回 push2his 日K末根（两条都给"当日累计"，
    差别只在时间粒度）；两条都失败才算失败——盒子上 push2his 是间歇性断连，单靠它会让
    资金流整天随机缺数。历史腿（klt=101）只有 push2his 一条，失败就如实报失败。
    """
    primary_url = build_fflow_url(secid, klt, lmt)
    ttl = _TTL_FFLOW_INTRADAY if klt == 1 else _TTL_FFLOW_HISTORY

    def produce():
        ra_sink = {}
        payload = _fetch_fflow(primary_url, ra_sink)
        if payload["ok"]:
            return payload
        if klt == 1:
            # 兜底：push2his 日K（末根=当日累计）。板块 secid 在这条上游会被拒，
            # 失败也照样回失败——绝不拿"昨日那根"冒充当日。
            fallback_url = build_fflow_daily_url(secid, 101, 2)
            fb = _fetch_fflow(fallback_url, ra_sink)
            if fb["ok"]:
                fb["src"] = "eastmoney_fflow_daily_fallback"
                log.warning("[flow_proxy] fflow 分时失败、日K兜底成功 secid=%s status=%s",
                            secid, payload["upstream_status"])
                return fb
            log.warning("[flow_proxy] fflow 两条上游均失败 secid=%s klt=%s intraday=%s daily=%s",
                        secid, klt, payload["upstream_status"], fb["upstream_status"])
            payload["err"] = "intraday=%s daily=%s" % (
                payload["upstream_status"], fb["upstream_status"])
        else:
            log.warning("[flow_proxy] fflow 历史上游异常 status=%s secid=%s klt=%s",
                        payload["upstream_status"], secid, klt)
        return payload

    payload, how = _cached("fflow|%s|%d|%d" % (secid, klt, lmt), ttl, produce)
    out = dict(payload)
    out["cache"] = how
    return out


def _fb_cached(key, ttl, producer):
    """替代上游的局部 TTL 缓存；失败不写入（上游抖动可立即重试）。"""
    now = time.time()
    with _fb_lock:
        hit = _fb_cache.get(key)
        if hit is not None and now - hit[0] < ttl:
            return hit[1]
    value = producer()
    with _fb_lock:
        _fb_cache[key] = (now, value)
        if len(_fb_cache) > _fb_cache_max:
            for stale in list(_fb_cache)[:64]:
                _fb_cache.pop(stale, None)
    return value


def _clist_primary_cooling():
    with _fb_lock:
        return time.time() < _clist_primary_down_until


def _mark_clist_primary_down():
    global _clist_primary_down_until
    with _fb_lock:
        _clist_primary_down_until = time.time() + _CLIST_PRIMARY_COOLDOWN_SEC


def _fallback_json(url, ra_sink=None):
    status, body = fetch_upstream(url, ra_sink=ra_sink)
    if status != 200 or body.strip() in ("", "null"):
        raise RuntimeError("fallback_http_%s" % status)
    try:
        doc = json.loads(body)
    except (TypeError, ValueError) as exc:
        raise RuntimeError("fallback_bad_json") from exc
    if not isinstance(doc, dict):
        raise RuntimeError("fallback_bad_json")
    return doc


def _dc_url(columns, sort_columns, sort_types, filt, page, page_size):
    query = urllib.parse.urlencode({
        "reportName": "RPT_BOARD_CONSTITUENT",
        "columns": columns,
        "filter": filt,
        "pageNumber": str(page),
        "pageSize": str(page_size),
        "sortColumns": sort_columns,
        "sortTypes": sort_types,
    })
    return _EM_DATACENTER + "?" + query


def _ulist_url(fields, secids):
    query = urllib.parse.urlencode({
        "fields": ",".join(fields),
        "secids": ",".join(secids),
    })
    return _EM_ULIST_NP + "?" + query


# 东财 datacenter 板块列表分页取全：校验 success/result/data 形状与 total 一致，缺页即抛。
def _fetch_dc_rows(filt, ra_sink=None):
    rows = []
    page = 1
    pages = 0
    count = -1
    while page <= _CLIST_FALLBACK_DC_MAX_PAGES:
        url = _dc_url("BOARD_CODE_BK,BOARD_NAME", "BOARD_CODE_BK", "1", filt, page,
                      _CLIST_FALLBACK_DC_PAGE)
        doc = _fallback_json(url, ra_sink)
        if doc.get("success") is not True:
            raise RuntimeError("fallback_dc_failed")
        res = doc.get("result")
        if not isinstance(res, dict):
            raise RuntimeError("fallback_dc_bad_result")
        data = res.get("data")
        if not isinstance(data, list):
            raise RuntimeError("fallback_dc_bad_data")
        if page == 1:
            try:
                pages = int(res.get("pages") or 0)
                count = int(res.get("count") if res.get("count") is not None else -1)
            except (TypeError, ValueError):
                raise RuntimeError("fallback_dc_bad_pages")
            if pages < 1 or pages > _CLIST_FALLBACK_DC_MAX_PAGES:
                raise RuntimeError("fallback_dc_bad_pages")
            if pages > 1 and not data:
                raise RuntimeError("fallback_dc_empty_page")
        rows.extend(data)
        if page >= pages:
            break
        if not data:
            raise RuntimeError("fallback_dc_short_page")
        page += 1
    if count >= 0 and len(rows) != count:
        raise RuntimeError("fallback_dc_incomplete")
    return rows


# 东财 datacenter 单板块成分分页取全：同样校验 total 与页数硬顶，不完整则整板弃权。
def _fetch_members_rows(bk_code, ra_sink=None):
    rows = []
    page = 1
    pages = 0
    count = -1
    filt = '(BOARD_CODE_BK="%s")' % bk_code
    while page <= _CLIST_FALLBACK_DC_MAX_PAGES:
        url = _dc_url("SECURITY_CODE,SECUCODE", "SECURITY_CODE", "1", filt, page,
                      _CLIST_FALLBACK_DC_PAGE)
        doc = _fallback_json(url, ra_sink)
        if doc.get("success") is not True:
            raise RuntimeError("fallback_dc_failed")
        res = doc.get("result")
        if not isinstance(res, dict):
            raise RuntimeError("fallback_dc_bad_result")
        data = res.get("data")
        if not isinstance(data, list):
            raise RuntimeError("fallback_dc_bad_data")
        if page == 1:
            try:
                pages = int(res.get("pages") or 0)
                count = int(res.get("count") if res.get("count") is not None else -1)
            except (TypeError, ValueError):
                raise RuntimeError("fallback_dc_bad_pages")
            if pages < 1 or pages > _CLIST_FALLBACK_DC_MAX_PAGES:
                raise RuntimeError("fallback_dc_bad_pages")
            if pages > 1 and not data:
                raise RuntimeError("fallback_dc_empty_page")
        rows.extend(data)
        if page >= pages:
            break
        if not data:
            raise RuntimeError("fallback_dc_short_page")
        page += 1
    if count >= 0 and len(rows) != count:
        raise RuntimeError("fallback_dc_incomplete")
    return rows


def _build_board_table(tier, ra_sink=None):
    filt = '(BOARD_TYPE_NEW="%s")' % tier
    rows = _fetch_dc_rows(filt, ra_sink)
    boards = {}
    for row in rows:
        code = str(row.get("BOARD_CODE_BK") or "").strip()
        name = str(row.get("BOARD_NAME") or "").strip()
        if not _BK_CODE_RE.match(code):
            continue
        if name and code not in boards:
            boards[code] = name
    if not boards:
        raise RuntimeError("fallback_dc_empty_boards")
    return {"boards": boards}


def _get_board_table(tier, ra_sink=None):
    return _fb_cached(
        ("board_table", tier), _CLIST_FALLBACK_META_TTL,
        lambda: _build_board_table(tier, ra_sink))


# 把成分行收成 (6位代码, SECUCODE) 去重升序清单：畸形行直接抛，空板视为失败。
def _build_member_pairs(bk_code, ra_sink=None):
    rows = _fetch_members_rows(bk_code, ra_sink)
    seen = set()
    pairs = []
    for row in rows:
        sec = str(row.get("SECURITY_CODE") or "").strip()
        secucode = str(row.get("SECUCODE") or "").strip()
        if len(sec) != 6 or not sec.isdigit() or not secucode:
            raise RuntimeError("fallback_member_bad_row")
        if sec in seen:
            continue
        seen.add(sec)
        pairs.append((sec, secucode))
    pairs.sort(key=lambda item: item[0])
    if not pairs:
        raise RuntimeError("fallback_member_board_empty")
    return pairs


def _get_member_pairs(bk_code, ra_sink=None):
    if not _BK_CODE_RE.match(bk_code or ""):
        raise RuntimeError("fallback_member_bad_code")
    return _fb_cached(
        ("member_pairs", bk_code), _CLIST_FALLBACK_META_TTL,
        lambda: _build_member_pairs(bk_code, ra_sink))


def _fetch_ulist_rows(secids, fields, ra_sink=None):
    doc = _fallback_json(_ulist_url(fields, secids), ra_sink)
    data = doc.get("data")
    if not isinstance(data, dict):
        raise RuntimeError("fallback_ulist_no_data")
    diff = data.get("diff")
    if isinstance(diff, dict):
        def idx(item):
            key = str(item[0])
            return int(key) if key.isdigit() else 0
        diff = [item[1] for item in sorted(diff.items(), key=idx)]
    if not isinstance(diff, list):
        raise RuntimeError("fallback_ulist_bad_diff")
    return [row for row in diff if isinstance(row, dict)]


def _secid_for_secucode(secucode, code):
    suffix = str(secucode or "").rsplit(".", 1)[-1].upper()
    if suffix == "SH":
        return "1." + code
    if suffix in ("SZ", "BJ"):
        return "0." + code
    return None


# 批量补齐股票名称到进程内缓存（只补缺项，失败后空名兜底仍可继续落表）。
def _ensure_stock_names(pairs, ra_sink=None):
    uniq = {}
    for code, secucode in pairs:
        if code not in uniq:
            uniq[code] = secucode
    with _fb_lock:
        missing = [(code, secucode) for code, secucode in uniq.items()
                   if code not in _stock_name_cache]
    if not missing:
        return
    for start in range(0, len(missing), _CLIST_FALLBACK_BATCH):
        chunk = missing[start:start + _CLIST_FALLBACK_BATCH]
        secids = []
        codes = []
        for code, secucode in chunk:
            secid = _secid_for_secucode(secucode, code)
            if secid:
                secids.append(secid)
                codes.append(code)
        got = {}
        if secids:
            rows = _fetch_ulist_rows(secids, ["f12", "f14"], ra_sink)
            for row in rows:
                code = str(row.get("f12") or "").strip()
                if code:
                    got[code] = str(row.get("f14") or "")
        with _fb_lock:
            for code in codes:
                _stock_name_cache[code] = got.get(code, "")
            for code, _ in chunk:
                if code not in _stock_name_cache:
                    _stock_name_cache[code] = ""


def _get_board_quotes(tier, codes, numeric_fields, ra_sink=None):
    key = ("board_quotes", tier, ",".join(sorted(set(numeric_fields))))

    def produce():
        quotes = {}
        fields = ["f12"] + sorted(set(numeric_fields))
        for start in range(0, len(codes), _CLIST_FALLBACK_BATCH):
            chunk = codes[start:start + _CLIST_FALLBACK_BATCH]
            secids = ["90." + code for code in chunk]
            rows = _fetch_ulist_rows(secids, fields, ra_sink)
            for row in rows:
                code = str(row.get("f12") or "").strip()
                if code:
                    quotes[code] = row
        if any(code not in quotes for code in codes):
            raise RuntimeError("fallback_ulist_missing_board")
        return quotes

    return _fb_cached(key, _CLIST_FALLBACK_QUOTE_TTL, produce)


def _page_doc(rows, total, pn, pz):
    start = (pn - 1) * pz
    page_rows = rows[start:start + pz]
    diff = {str(i): row for i, row in enumerate(page_rows)}
    return {"rc": 0, "data": {"total": total, "diff": diff}}


# 板块列表东财替代上游：先取板块总表再按需补行情列，最后按请求字段切页返回。
def _fallback_board_list(fs, wanted, pn, pz, ra_sink=None):
    tier = _CLIST_FALLBACK_TIERS[fs]
    table = _get_board_table(tier, ra_sink)
    codes = sorted(table["boards"])
    numeric = [f for f in wanted if f not in ("f12", "f14")]
    quotes = {}
    if numeric:
        quotes = _get_board_quotes(tier, codes, numeric, ra_sink)
    rows = []
    for code in codes:
        base = {"f12": code, "f14": table["boards"][code]}
        if numeric:
            quote = quotes[code]
            for name in numeric:
                if name in quote:
                    base[name] = quote[name]
        rows.append({name: base[name] for name in wanted if name in base})
    return _page_doc(rows, len(rows), pn, pz)


def _fallback_member_list(fs, wanted, pn, pz, ra_sink=None):
    bk_code = fs.split(":", 1)[1]
    pairs = _get_member_pairs(bk_code, ra_sink)
    if all(name in ("f12", "f14") for name in wanted):
        _ensure_stock_names(pairs, ra_sink)
        with _fb_lock:
            names = {code: _stock_name_cache.get(code, "") for code, _ in pairs}
        rows = []
        for code, _ in pairs:
            base = {"f12": code, "f14": names.get(code, "")}
            rows.append({name: base[name] for name in wanted if name in base})
        return _page_doc(rows, len(rows), pn, pz)

    key = ("member_rows", bk_code, ",".join(sorted(wanted)))

    # 单板块成分行情缓存生产者：分批 ulist 取数，任一分批缺票即整次缓存失败。
    def produce():
        result = {}
        fields = ["f12"] + sorted(name for name in wanted if name != "f12")
        for start in range(0, len(pairs), _CLIST_FALLBACK_BATCH):
            chunk = pairs[start:start + _CLIST_FALLBACK_BATCH]
            secids = []
            for code, secucode in chunk:
                secid = _secid_for_secucode(secucode, code)
                if secid:
                    secids.append(secid)
            rows = _fetch_ulist_rows(secids, fields, ra_sink)
            by_code = {str(row.get("f12") or "").strip(): row for row in rows}
            for code, _ in chunk:
                row = by_code.get(code)
                if row is None:
                    raise RuntimeError("fallback_ulist_missing_member")
                item = {}
                for name in wanted:
                    if name == "f12":
                        item["f12"] = code
                    elif name in row:
                        item[name] = row[name]
                result[code] = item
        return [result[code] for code, _ in pairs]

    rows = _fb_cached(key, _CLIST_FALLBACK_QUOTE_TTL, produce)
    return _page_doc(rows, len(rows), pn, pz)


def _clist_fallback_body(fs, fields, pn, pz, ra_sink=None):
    wanted = [name.strip() for name in (fields or "").split(",") if name.strip()]
    if fs in _CLIST_FALLBACK_TIERS:
        doc = _fallback_board_list(fs, wanted, pn, pz, ra_sink)
    else:
        doc = _fallback_member_list(fs, wanted, pn, pz, ra_sink)
    return json.dumps(doc, ensure_ascii=False, separators=(",", ":"))


def _clist_payload(fs, fields, pn, pz, url, ra_sink=None):
    primary_err = None
    primary_status = None
    if not _clist_primary_cooling():
        try:
            status, body = fetch_upstream(url, ra_sink=ra_sink)
            ok = status == 200 and body.strip() not in ("", "null")
            if ok or status in (429, 503) or status != 200 and status < 500:
                if not ok:
                    log.warning("[flow_proxy] clist 上游异常 status=%s fs=%s pn=%s",
                                status, fs, pn)
                out = {
                    "ok": ok,
                    "upstream_status": status,
                    "upstream_body": body,
                    "src": "eastmoney_clist",
                    "upstream_url": url,
                }
                # §ADAPTIVE-THROTTLE：同 fflow，429/503 的 Retry-After 只在有限流头时透传，
                # 且限流信号绝不落回替代上游（把限流转成成功会破坏全局限流语义）。
                if ra_sink is not None and "retry_after_ms" in ra_sink:
                    out["retry_after_ms"] = ra_sink["retry_after_ms"]
                return out
            # 5xx（除 503）或 200 空/null：与连接级失败同向，落回替代上游。
            primary_status = status
            _mark_clist_primary_down()
            log.warning("FLOW_PROXY_CLIST_FALLBACK primary_status status=%s fs=%s pn=%s",
                        status, fs, pn)
        except (urllib.error.URLError, http.client.HTTPException,
                ConnectionError, OSError) as exc:
            primary_err = exc
            _mark_clist_primary_down()
            log.warning("FLOW_PROXY_CLIST_FALLBACK primary_failed err=%s fs=%s pn=%s",
                        exc.__class__.__name__, fs, pn)
    try:
        fb_body = _clist_fallback_body(fs, fields, pn, pz, ra_sink)
    except Exception as exc:  # noqa: BLE001 — 替代上游失败也如实回失败，不伪装成功
        log.warning("FLOW_PROXY_CLIST_FALLBACK_FAIL err=%s:%s fs=%s pn=%s",
                    exc.__class__.__name__, exc, fs, pn)
        out = {
            "ok": False,
            "upstream_status": 502,
            "upstream_body": "",
            "src": "eastmoney_clist_fallback_failed",
            "upstream_url": url,
            "err": "fallback: %s:%s" % (exc.__class__.__name__, exc),
        }
        if ra_sink is not None and "retry_after_ms" in ra_sink:
            out["retry_after_ms"] = ra_sink["retry_after_ms"]
        return out
    out = {
        "ok": True,
        "upstream_status": 200,
        "upstream_body": fb_body,
        "src": "eastmoney_clist_fallback",
        "upstream_url": url,
    }
    if primary_err is not None:
        out["primary_err"] = primary_err.__class__.__name__
    if primary_status is not None:
        out["primary_status"] = primary_status
    if ra_sink is not None and "retry_after_ms" in ra_sink:
        out["retry_after_ms"] = ra_sink["retry_after_ms"]
    return out


def relay_clist(fs, fields, pn, pz):
    """中继板块列表 clist：返回形状同 relay_fflow。

    fs 白名单：`m:90+t:2`（行业）/ `m:90+t:3`（概念）两档列表，以及 `b:BKxxxx`
    （板块成分股，§FLOW-SECTOR-JOIN 的日级生产者用）。
    """
    url = build_clist_url(fs, fields, pn, pz)

    def produce():
        ra_sink = {}
        return _clist_payload(fs, fields, pn, pz, url, ra_sink)

    payload, how = _cached("clist|%s|%s|%d|%d" % (fs, ",".join(fields), pn, pz), _TTL_CLIST, produce)
    out = dict(payload)
    out["cache"] = how
    return out


def fetch_fflow_now(secid, klt, lmt):
    """§FLOW-INGEST-PUSH：无缓存取一次 fflow（不碰 _cache，失败不被 TTL 复用）。

    与 relay_fflow 的区别只有外层：这里直接调用 _fetch_fflow（它本身不缓存），
    不经过 _cached，因此首次失败后二次成功立刻可见。
    """
    return _fetch_fflow(build_fflow_url(secid, klt, lmt))


def fetch_clist_now(fs, fields, pn, pz):
    """§FLOW-INGEST-PUSH：无缓存取一次 clist（不碰 _cache，形状与 relay_clist 相同）。"""
    url = build_clist_url(fs, fields, pn, pz)
    return _clist_payload(fs, fields, pn, pz, url)


def parse_body(payload):
    """把 upstream_body 解析成 dict（测试与调用方共用；解析失败返回 None）。"""
    try:
        return json.loads(payload.get("upstream_body") or "")
    except (ValueError, TypeError):
        return None


def clear_cache():
    """清空缓存（测试用；生产无调用点）。"""
    global _clist_primary_down_until
    with _cache_lock:
        _cache.clear()
    with _fb_lock:
        _fb_cache.clear()
        _stock_name_cache.clear()
        _clist_primary_down_until = 0.0
