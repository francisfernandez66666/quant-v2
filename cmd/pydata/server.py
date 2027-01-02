#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""baostock 主数据源 + akshare 降级 的本地 HTTP sidecar（B0 研究链路数据服务）。

用途：给 Go 侧 cmd/dataload 提供 A 股历史数据（日线/复权因子/估值/ST/财务季频/交易日历/指数）。
baostock 免费免注册，日线一条查询即含 open/high/low/close/volume/amount/turn(换手)/
tradestatus(停牌)/peTTM/pbMRQ/psTTM/pcfNcfTTM/isST；前后复权由 adjust_factor 接口给出。
baostock 单账号同一时间只能开一个连接且不支持多线程 → 全部请求用 _bs_lock 串行化。
akshare 作降级：仅覆盖 交易日历/股票列表/日线(新浪源, 避开东财)；财务降级暂不做（注明限制）。

运行：python3 cmd/pydata/server.py [--host 127.0.0.1] [--port 8787]
依赖：pip install baostock akshare pandas   （见 cmd/pydata/requirements.txt）
"""
import argparse
import concurrent.futures
import csv
import datetime
import io
import json
import logging
import os
import socket
import sys
import threading
import time
import traceback

# baostock 单查询可能永久挂起（个别代码无响应，且是长连接，socket.setdefaulttimeout 只对
# 新建 socket 生效，拦不住已建立连接上的阻塞读）。查询外层再做线程级超时：
# 超时即视为查询失败并 relogin 踢掉卡死连接，保证 sidecar 永不被单个股票冻结。
# （English: a single baostock query may hang forever on a long-lived connection; the default
# socket timeout only affects new sockets. A per-query thread timeout plus relogin on expiry
# keeps the sidecar from ever being frozen by one stock.）
_QUERY_TIMEOUT = 30
socket.setdefaulttimeout(_QUERY_TIMEOUT)
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse, parse_qs

import baostock as bs

logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
log = logging.getLogger("pydata")

# baostock 单连接限制 → 全局串行锁（English: baostock allows one connection per account,
# so all requests are serialized behind a single lock.)
_bs_lock = threading.Lock()


def _bs_call(fn, *args, **kwargs):
    """在独立守护线程里执行一次 baostock 调用，返回 future。

    每次查询新建线程（不复用），超时后可丢弃而不阻塞后续查询；线程为 daemon，
    卡死的线程随进程退出，不影响 sidecar 继续服务。
    """
    fut = concurrent.futures.Future()

    def _run():
        """在线程里执行目标查询函数：成功把结果写入 future，异常写入异常对象。"""
        try:
            fut.set_result(fn(*args, **kwargs))
        except BaseException as e:  # noqa: BLE001
            fut.set_exception(e)

    threading.Thread(target=_run, daemon=True).start()
    return fut

# 股票日线查询字段（含估值/换手/停牌/ST），adjustflag=3 不复权时可用。
# 注意：baostock 无 change 字段，涨跌幅由 Go 侧用 close-preclose 计算。
_STOCK_FIELDS = ("date,code,open,high,low,close,preclose,volume,amount,adjustflag,"
                 "turn,tradestatus,pctChg,peTTM,pbMRQ,psTTM,pcfNcfTTM,isST")
# 指数日线查询字段（无估值/ST）
_INDEX_FIELDS = ("date,code,open,high,low,close,preclose,volume,amount,adjustflag,turn,tradestatus,pctChg")

# §P2-F（2026-10-06 修复批 波 5）显式缺测标记与来源标记。
#
# 缺陷原文：新浪/东财降级腿把"这一列上游根本没有"写成空串（pctChg/peTTM/isST…）或
# **硬编码 tradestatus="1"**（=今天正常交易）。空串到 Go 侧 `TushareRow.F()` 会被静默
# 折成 0，而 0 在行情语义里是一个真实读数（涨跌幅 0＝平盘、tradestatus 0＝停牌），
# 于是"断源日"被写成"平盘日"，广度统计（上涨家数占比、板块平均涨跌幅）随之失真，
# 且事后从库里完全看不出这一行是兜底来的。
#
# 修法约定（两侧必须同源，改一侧就是自欺）：
#   - 缺测列一律输出 `_NA`（不是空串），Go 侧 `FOk()/SOk()` 认这个标记并返回"无读数"，
#     落库写 NULL；`F()` 也认（返回 0），但落库路径必须用 FOk，不允许沿用 F() 伪造 0。
#   - 每行末尾多一列 `source`：baostock / sina_degraded / eastmoney_degraded。
#     主链路（baostock）与降级链路都带这一列，读取端才可以用同一把尺子筛。
# English: §P2-F explicit not-measured marker and per-row source tag.
_NA = "NA"
_SOURCE_COL = "source"
_SRC_BAOSTOCK = "baostock"
_SRC_SINA = "sina_degraded"
_SRC_EASTMONEY = "eastmoney_degraded"


def _fields_with_source():
    """股票日线的输出列（_STOCK_FIELDS + 末尾 source 列）。§P2-F。"""
    return _STOCK_FIELDS.split(",") + [_SOURCE_COL]



def _bs_query(fn, *args, **kwargs):
    """在串行锁内执行一次 baostock 查询，返回 (rows, fields)。

    健壮性：baostock 免费账号单连接长时间高频请求后，连接会失效（错误码 10002007
    网络接收错误 / 10002009 等）。遇到此类网络错误时自动重新 login 并重试一次，
    使 sidecar 在高频装载（dataload）期间能自愈，避免整批中断。
    另：每次查询以 _QUERY_TIMEOUT 为上限，超时抛错（上层重试/跳过），不冻结 sidecar。
    """
    with _bs_lock:
        try:
            rs = _bs_call(fn, *args, **kwargs).result(timeout=_QUERY_TIMEOUT)
        except concurrent.futures.TimeoutError:
            # §W3-a 锁外重连：relogin 内含 sleep(1)，持锁执行会让所有等待方多卡 1s+；
            # 放到锁外异步执行（连接对象替换是原子赋值），本请求照常抛超时。
            import threading
            threading.Thread(target=_bs_relogin, daemon=True).start()
            raise RuntimeError("baostock query timeout (%ds)" % _QUERY_TIMEOUT)
        if rs.error_code != "0":
            # 网络/连接类错误：重新 login 后重试一次
            if rs.error_code in ("10002007", "10002009", "10001001", "10002013"):
                _bs_relogin()
                try:
                    rs = _bs_call(fn, *args, **kwargs).result(timeout=_QUERY_TIMEOUT)
                except concurrent.futures.TimeoutError:
                    _bs_relogin()
                    raise RuntimeError("baostock query timeout (%ds)" % _QUERY_TIMEOUT)
            if rs.error_code != "0":
                raise RuntimeError("baostock error %s: %s" % (rs.error_code, rs.error_msg))
        rows = []
        while rs.error_code == "0" and rs.next():
            rows.append(rs.get_row_data())
        return rows, list(rs.fields)


# 网络错误后自动重连的连续重连计数（防止连接彻底坏死时无限重试刷屏）
_bs_relogin_count = 0
_bs_relogin_lock = threading.Lock()


def _bs_login():
    """登录 baostock：优先用环境变量 BAOSTOCK_USER/BAOSTOCK_PASS 指定账号密码，
    未配置时保持匿名登录（兼容原匿名使用方式）。换账号/被限流时通过注入新凭据即换身份。
    （English: log in to baostock — use BAOSTOCK_USER/BAOSTOCK_PASS env credentials when set,
    otherwise fall back to anonymous login. Rotating the account is a matter of updating the env.）"""
    user = os.environ.get("BAOSTOCK_USER", "")
    pwd = os.environ.get("BAOSTOCK_PASS", "")
    if user and pwd:
        return bs.login(user_id=user, password=pwd)
    return bs.login()


def _bs_relogin():
    """重新登录 baostock（带节流：两次重连之间至少间隔 1s）。"""
    global _bs_relogin_count
    with _bs_relogin_lock:
        try:
            bs.logout()
        except Exception:
            pass
        time.sleep(1)
        lg = _bs_login()
        _bs_relogin_count += 1
        if lg.error_code == "0":
            log.warning("baostock 连接失效，已自动重连（第 %d 次）", _bs_relogin_count)
        else:
            log.warning("baostock 自动重连失败: %s %s", lg.error_code, lg.error_msg)


def _to_csv(cols, rows):
    """rows(list[list]) 按 cols 序列化为 CSV 文本。"""
    buf = io.StringIO()
    w = csv.writer(buf)
    w.writerow(cols)
    for r in rows:
        w.writerow(r)
    return buf.getvalue()


def _try_ak(fn, *args):
    """akshare 降级封装：失败抛异常由上层统一返回 error: 前缀。"""
    try:
        import akshare as ak
        return fn(ak, *args)
    except Exception as e:
        raise RuntimeError("akshare fallback failed: %s" % e)


def _num(v):
    """兼容数值/字符串/NaN 的安全取数（空值返回 0.0）。"""
    if v is None:
        return 0.0
    try:
        f = float(v)
        return f if f == f else 0.0  # NaN 过滤
    except (TypeError, ValueError):
        return 0.0


def _bs_sym(code):
    """baostock 代码（sh.600000 / bj.920002）→ 裸 6 位代码（akshare symbol）。"""
    return code.split(".")[-1] if "." in code else code


def _sina_sym(code):
    """baostock 代码（sh.600000 / sz.000001 / bj.920002）→ 新浪 akshare symbol（sh600000）。
    新版 akshare 的 stock_zh_a_daily 必须带交易所前缀，否则报 KeyError。"""
    prefix = code.split(".")[0].lower() if "." in code else ""
    num = code.split(".")[-1] if "." in code else code
    if prefix in ("sh", "sz", "bj"):
        return prefix + num
    # 无前缀容错：按首位猜交易所
    if num[:1] in ("6",):
        return "sh" + num
    if num[:1] in ("0", "3"):
        return "sz" + num
    return "bj" + num


def _is_bj(code):
    """判断北交所代码：baostock 前缀 bj.，或裸代码 4/8/92 开头（920 为新代码段）。"""
    c = code.lower()
    if c.startswith("bj."):
        return True
    num = c.split(".")[-1]
    return num[:1] in ("4", "8") or num[:3] == "920"


def _ak_sina_daily(code, start, end):
    """新浪 stock_zh_a_daily 拉日线（沪深与北交所均支持），按 _STOCK_FIELDS 列序对齐返回 rows。
    新浪 volume 单位=股、turnover=小数比率（×100 转 baostock 百分比口径）；
    无涨跌幅列，preclose 用前一日 close 填充（首行缺省为当日 close）。

    §P2-F 口径修正：新浪**没有** tradestatus/peTTM/pbMRQ/psTTM/pcfNcfTTM/isST 这几列，
    旧实现把 tradestatus 硬编码成 "1"（=当日正常交易）、其余留空串，Go 侧再把空串折成 0
    ⇒ 降级日在库里长得像"停牌列已知、涨跌幅恰好为 0 的平盘日"。现在这些列统一输出 _NA
    缺测标记，行尾带 source=sina_degraded；Go 侧用 FOk() 区分"没读数"与"读数就是 0"，
    落库写 NULL 并保留来源，统计侧据此把降级行排除在外。
    （English: Sina daily bars via akshare (SH/SZ/BJ all supported), aligned to _STOCK_FIELDS.
    Sina volume is in shares; turnover is a decimal ratio (×100 → baostock percent); there is no
    pct_chg column, so preclose falls back to the prior close (first row = its own close).
    §P2-F: columns Sina does not provide are emitted as the explicit _NA marker (never "1"/""),
    and every row carries source=sina_degraded.）"""
    sym = _sina_sym(code)
    df = _try_ak(lambda ak: ak.stock_zh_a_daily(symbol=sym, start_date=start, end_date=end, adjust=""))
    if df is None or df.empty:
        raise RuntimeError("akshare sina daily empty for %s" % sym)
    df = df.sort_values("date")
    rows = []
    prev_close = None
    for _, r in df.iterrows():
        close = _num(r.get("close"))
        preclose = prev_close if prev_close else close
        rows.append([
            str(r["date"]).replace("-", ""), code,
            _num(r.get("open")), _num(r.get("high")), _num(r.get("low")), close, preclose,
            _num(r.get("volume")), _num(r.get("amount")), "3",
            _num(r.get("turnover")) * 100,
            # tradestatus/pctChg/估值/ST：新浪侧无此列 ⇒ 显式缺测，不伪造"1"（正常交易）或 0（平盘）
            _NA, _NA, _NA, _NA, _NA, _NA, _NA,
            _SRC_SINA,
        ])
        prev_close = close
    return rows


def _ak_em_daily(code, start, end):
    """东财 stock_zh_a_hist 拉日线（支持北交所），按 _STOCK_FIELDS 列序对齐返回 rows。
    东财成交量单位=手（×100 转股）；估值/ST 字段缺失留空；preclose 由 close/涨跌幅 反推。

    §P2-F 口径修正同 _ak_sina_daily：涨跌幅是东财真实读数（保留），tradestatus 与估值/ST
    是"这一列上游没有"⇒ 输出 _NA 并带 source=eastmoney_degraded。注意 preclose 是**反推值**
    （close/(1+pct/100)），不是上游读数，这一点在行内无法自证，靠来源列标注整行为降级行。
    （English: pulls daily bars from Eastmoney via akshare (Beijing exchange supported), aligned to
    _STOCK_FIELDS columns. Volume in lots (×100 → shares); §P2-F marks the columns Eastmoney does
    not provide as _NA (never a fake "1"/0) and tags source=eastmoney_degraded; preclose is
    back-computed from close and pct_chg, hence the whole row is marked degraded.）"""
    symbol = _bs_sym(code)
    df = _try_ak(lambda ak: ak.stock_zh_a_hist(
        symbol=symbol, period="daily",
        start_date=start.replace("-", ""), end_date=end.replace("-", ""), adjust=""))
    if df is None or df.empty:
        raise RuntimeError("akshare eastmoney daily empty for %s" % symbol)
    df = df.sort_values("日期")
    rows = []
    for _, r in df.iterrows():
        close = _num(r.get("收盘"))
        pct = _num(r.get("涨跌幅"))
        preclose = close if pct == 0 else close / (1 + pct / 100.0)
        rows.append([
            str(r["日期"]).replace("-", ""), code,
            _num(r.get("开盘")), _num(r.get("最高")), _num(r.get("最低")), close, preclose,
            _num(r.get("成交量")) * 100, _num(r.get("成交额")), "3",
            _num(r.get("换手率")),
            _NA,           # tradestatus：东财 hist 不给停牌态（降级行不当停牌处理，见 Go 侧判据）
            pct,           # 涨跌幅是真实读数，保留
            _NA, _NA, _NA, _NA, _NA,
            _SRC_EASTMONEY,
        ])
    return rows


def _ak_sina_dates(code, start, end):
    """新浪日线的交易日序列（复权因子降级时用；每交易日 factor=1）。"""
    sym = _sina_sym(code)
    df = _try_ak(lambda ak: ak.stock_zh_a_daily(symbol=sym, start_date=start, end_date=end, adjust=""))
    if df is None or df.empty:
        raise RuntimeError("akshare sina dates empty for %s" % sym)
    return [str(d).replace("-", "") for d in df["date"].tolist()]


# ---------------- 路由实现 ----------------

def r_health(params):
    """健康检查：返回固定 "ok"，供 Go 侧探测 sidecar 是否存活。"""
    return "ok"


def r_trade_days(params):
    """交易日历查询：baostock query_trade_dates → CSV（calendar_date,is_open）。

    失败降级到新浪交易日历（ak.tool_trade_date_hist_sina，is_open 恒 1）。
    English: trade-calendar query via baostock with a Sina fallback on failure.
    """
    start, end = params.get("start", "2020-01-01"), params.get("end", "2026-12-31")
    global _LAST_CAL_HEADERS
    _LAST_CAL_HEADERS = {}
    try:
        rows, fields = _bs_query(bs.query_trade_dates, start_date=start, end_date=end)
        return _to_csv(["calendar_date", "is_open"], rows)
    except Exception:
        # 降级：新浪交易日历（只含交易日，is_open 恒 1）
        # §512：降级留痕——日志 + 响应头标 degraded=1/calendar_source=sina_open_only；
        # 不在 Python 侧补 is_open=0（休市日推导单点在 Go 的 store.SyncTradeCalClosedDays）。
        log.warning("trade_days degraded=1 calendar_source=sina_open_only")
        _LAST_CAL_HEADERS = {"X-Calendar-Degraded": "1",
                             "X-Calendar-Source": "sina_open_only"}
        df = _try_ak(lambda ak: ak.tool_trade_date_hist_sina())
        rows = [[str(r).replace("-", ""), "1"] for r in df["trade_date"].tolist()]
        return _to_csv(["calendar_date", "is_open"], rows)


def r_all_stock(params):
    """全市场股票列表查询：baostock query_all_stock → CSV（code/name/tradeStatus）。

    失败降级到 akshare stock_info_a_code_name。English: full stock-list query with
    akshare fallback; returns code/name/tradeStatus rows.
    """
    try:
        day = params.get("day") or _recent_weekday()
        rows, fields = _bs_query(bs.query_all_stock, day=day)
        if not rows:
            raise RuntimeError("query_all_stock empty on %s" % day)
        return _to_csv(fields, rows)
    except Exception:
        df = _try_ak(lambda ak: ak.stock_info_a_code_name())
        rows = [[str(r["code"]), str(r["name"]), "1"] for _, r in df.iterrows()]
        return _to_csv(["code", "code_name", "tradeStatus"], rows)


def _recent_weekday():
    """返回最近的工作日（baostock 按交易日返回股票列表，周末/节假日为空）。"""
    d = datetime.date.today()
    for _ in range(15):
        if d.weekday() < 5:
            return d.strftime("%Y-%m-%d")
        d -= datetime.timedelta(days=1)
    return d.strftime("%Y-%m-%d")


def r_stock_basic(params):
    """查询个股基础信息（代码/名称/上市状态等），与 Tushare stock_basic 对齐。
    baostock 不可用（黑名单/北交所）时降级到东财个股信息。"""
    code = params.get("code", "")
    try:
        rows, fields = _bs_query(bs.query_stock_basic, code=code, code_name="")
        if not rows:
            raise RuntimeError("query_stock_basic empty for %s" % code)
        return _to_csv(fields, rows)
    except Exception:
        # 降级：新浪 A 股全表匹配该代码（含北交所）→ code, code_name, tradestatus=1
        symbol = _bs_sym(code)
        df = _try_ak(lambda ak: ak.stock_info_a_code_name())
        nm = ""
        for _, r in df.iterrows():
            if str(r.get("code", "")).strip() == symbol:
                nm = str(r.get("name", ""))
                break
        return _to_csv(["code", "code_name", "tradestatus"], [[symbol, nm, "1"]])


def _kline_impl(params, index=False):
    """日K线核心查询（baostock query_history_k_data_plus）。

    :param params: 请求参数（code/start/end/adjust）。
    :param index: 是否指数（指数走 _INDEX_FIELDS 无估值/ST 字段）。
    §P2-F：股票日线统一在行尾多带一列 source=baostock，与两条降级腿（sina_degraded /
    eastmoney_degraded）同一把尺子——只有"主链路也标"，读取端才可能用一句
    `source LIKE '%degraded%'` 精确圈出降级行，而不是靠猜哪些行缺列。
    指数无降级链路（_INDEX_FIELDS 列集不含估值/ST），保持原列序不动。
    English: core daily-K-line query via baostock; index=True uses the index field set.
    """
    code = params.get("code", "")
    start, end = params.get("start", ""), params.get("end", "")
    adj = params.get("adjust", "3")  # 1后复权 2前复权 3不复权
    # D9（2026-12-30）：只允许合法复权档位，非法值在查询前拒绝，绝不冒充 baostock 主链。
    if str(adj) not in ("1", "2", "3"):
        raise ValueError("invalid adjust: %s" % adj)
    fields = _INDEX_FIELDS if index else _STOCK_FIELDS
    rows, _ = _bs_query(bs.query_history_k_data_plus, code, fields,
                        start_date=start, end_date=end, frequency="d", adjustflag=adj)
    if index:
        return _to_csv(fields.split(","), rows)
    tagged = [list(r) + [_SRC_BAOSTOCK] for r in rows]
    return _to_csv(_fields_with_source(), tagged)


def r_kline(params):
    """股票日K线查询（baostock 主链路 + 新浪→东财降级链）。

    akshare 降级需交易所前缀（sh/sz/bj），由 _sina_sym 转换。
    English: stock daily-K query — baostock first, Sina then Eastmoney as fallbacks.
    """
    code, start, end = params.get("code", ""), params.get("start", ""), params.get("end", "")
    # D9（2026-12-30）：非法 adjust 必须在降级 try 之前拒绝，绝不静默降级冒充主链。
    adj = str(params.get("adjust", "3"))
    if adj not in ("1", "2", "3"):
        raise ValueError("invalid adjust: %s" % adj)
    try:
        return _kline_impl(params, index=False)
    except Exception:
        # 降级链路：新浪优先（沪深/北交所均支持），失败再东财最后兜底。
        # 新版 akshare 的 stock_zh_a_daily 需交易所前缀（sh/sz/bj），由 _sina_sym 转换。
        # （English: fallback chain — Sina first (SH/SZ/BJ all covered), then Eastmoney as the last
        # resort. The new akshare stock_zh_a_daily needs an exchange prefix (sh/sz/bj).）
        rows = None
        try:
            rows = _ak_sina_daily(code, start, end)
        except Exception:
            rows = None
        if rows is None:
            rows = _ak_em_daily(code, start, end)
        return _to_csv(_fields_with_source(), rows)


def r_index_kline(params):
    """指数日线（无估值/ST 字段），由 _kline_impl 以指数模式执行。"""
    return _kline_impl(params, index=True)


def r_adjust_factor(params):
    """复权因子（前后复权系数），Go 侧用它计算前/后复权价格。
    baostock 不可用（黑名单/北交所）时降级：东财交易日序列 + factor=1（北交所历史短、分红少，
    前复权≈不复权，作为可用的兜底）。"""
    code, start, end = params.get("code", ""), params.get("start", ""), params.get("end", "")
    try:
        rows, fields = _bs_query(bs.query_adjust_factor, code=code, start_date=start, end_date=end)
        return _to_csv(fields, rows)
    except Exception:
        # §W3-a 投毒修复：旧降级写 factor=1——分红股的 HfqBars 直接乘 1，后复权价静默错误，
        # 污染因子装配与回测。改为返回空 CSV：dataload 对空结果按"本票跳过"处理，
        # 后续轮次 baostock 恢复后自动补真因子。
        return _to_csv(["dividOperateDate", "backAdjustFactor"], [])


def _fina(params, fn, name):
    """财务数据统一查询（baostock），参数校验 + 异常兜底说明。

    财务类接口不做 akshare 降级（其为爬虫、易变），查询失败直接抛错，由上层处理。
    :param params: 请求参数（code/year/quarter）。
    :param fn: baostock 财务查询函数（profit/growth/balance/cashflow）。
    :param name: 接口中文名（用于报错提示）。
    English: unified financial-statement query via baostock with param validation; no
    akshare fallback (unstable), failures raise with a descriptive error.
    """
    code, year, quarter = params.get("code", ""), params.get("year", ""), params.get("quarter", "")
    if not (code and year and quarter):
        raise ValueError("finance 接口需要 code/year/quarter")
    try:
        rows, fields = _bs_query(fn, code=code, year=int(year), quarter=int(quarter))
        return _to_csv(fields, rows)
    except Exception as e:
        # 财务暂不做 akshare 降级（akshare 财务接口为爬虫、易变），直接抛错
        raise RuntimeError("%s 无降级: %s" % (name, e))


def r_profit(params):
    """盈利能力财务数据（baostock query_profit_data）。"""
    return _fina(params, bs.query_profit_data, "profit")


def r_growth(params):
    """成长能力财务数据（baostock query_growth_data）。"""
    return _fina(params, bs.query_growth_data, "growth")


def r_balance(params):
    """偿债能力/资产负债表数据（baostock query_balance_data）。"""
    return _fina(params, bs.query_balance_data, "balance")


def r_cashflow(params):
    """现金流量数据（baostock query_cash_flow_data）。"""
    return _fina(params, bs.query_cash_flow_data, "cashflow")


def r_dividend(params):
    """分红送配数据：year 必填，year_type 默认按报告期（report）查询。"""
    code, year = params.get("code", ""), params.get("year", "")
    year_type = params.get("year_type", "report")  # baostock 参数名为 yearType
    rows, fields = _bs_query(bs.query_dividend_data, code=code, year=year, yearType=year_type)
    return _to_csv(fields, rows)


# §512 最近一次 trade_days 响应的附加头（降级标记；非降级为空 dict）。
_LAST_CAL_HEADERS = {}

_ROUTES = {
    "health": r_health,
    "trade_days": r_trade_days,
    "all_stock": r_all_stock,
    "stock_basic": r_stock_basic,
    "kline": r_kline,
    "index_kline": r_index_kline,
    "adjust_factor": r_adjust_factor,
    "profit": r_profit,
    "growth": r_growth,
    "balance": r_balance,
    "cashflow": r_cashflow,
    "dividend": r_dividend,
}


class _Handler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):  # 精简 access log
        """精简访问日志：把基类默认 stderr 输出改为 info 级别记录。"""
        log.info("req " + fmt % args)

    def do_GET(self):
        """处理 GET 请求：按路径路由到对应业务函数，业务错误以 error: 前缀返回 200。
        未识别的路由返回 404。"""
        u = urlparse(self.path)
        name = u.path.strip("/") or "health"
        params = {k: v[0] for k, v in parse_qs(u.query).items()}
        try:
            fn = _ROUTES.get(name)
            if fn is None:
                self._send(404, "error: unknown method %s" % name)
                return
            body = fn(params)
            extra = dict(_LAST_CAL_HEADERS) if name == "trade_days" else None
            self._send(200, body, "text/csv; charset=utf-8", extra_headers=extra)
        except Exception as e:
            log.warning("method=%s error: %s", name, e)
            self._send(200, "error: %s" % e)  # 与 Tushare 风格一致：业务错误以 error: 前缀返回

    def _send(self, code, body, ctype="text/plain; charset=utf-8", extra_headers=None):
        """写入 HTTP 响应：设置状态码/Content-Type/Content-Length 后输出 body。"""
        data = body.encode("utf-8") if isinstance(body, str) else body
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(data)))
        for k, v in (extra_headers or {}).items():
            self.send_header(k, v)
        self.end_headers()
        self.wfile.write(data)


def main():
    """pydata sidecar 命令行入口：解析参数 → 登录 baostock → 启动 ThreadingHTTPServer。

    启动即登录（可用 BAOSTOCK_USER/BAOSTOCK_PASS 换账号），失败仅告警（请求时再报错）；
    Ctrl+C 优雅退出并 logout。English: CLI entry — parse args, log in to baostock, and
    start the threaded HTTP sidecar; graceful exit on interrupt.
    """
    ap = argparse.ArgumentParser()
    ap.add_argument("--host", default="127.0.0.1")
    ap.add_argument("--port", type=int, default=8787)
    args = ap.parse_args()

    # 启动即登录（可用 BAOSTOCK_USER/BAOSTOCK_PASS 换账号），失败仅告警：请求时仍会再次报错
    # （English: log in at startup — credentials via env, else anonymous; failure only warns,
    # requests will surface errors again.）
    lg = _bs_login()
    if lg.error_code == "0":
        log.info("baostock login ok")
    else:
        log.warning("baostock login failed: %s %s", lg.error_code, lg.error_msg)

    srv = ThreadingHTTPServer((args.host, args.port), _Handler)
    log.info("pydata sidecar listening on %s:%d", args.host, args.port)
    try:
        srv.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        bs.logout()
        log.info("pydata sidecar exited")


if __name__ == "__main__":
    main()
