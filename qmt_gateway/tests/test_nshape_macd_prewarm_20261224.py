#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§NSHAPE-EVENT-QUANT P2-① 2026-12-24：N 形分钟 MACD 跨日预热/闭桶/订阅锁。

钉住：
  1. 首选 _minute_bars_fetch_1m（显式 fields + dividend_type=none），仅 None 才
     回退 _minute_bars_payload；两者皆 None 记 insufficient/src=none 不抛错；
  2. 当日闭桶过滤（未完成 5m 桶不进 MACD；午休 12:00 保留 11:30、13:00 不含 13:05）；
  3. 前日整日 48 根完整才能作 seed（47 根整段丢弃，不回退更早一天）；prev_day_seed=0
     保留 P0 单日语义；
  4. 候选票 1m 订阅按日幂等、只订当前候选、开关关零订阅零读取、异常吞掉；
  5. 按状态 TTL：ok 用 cache_ttl（不夹 ≤60），insufficient 用 30s；budget/异常不写缓存；
  6. 拉取跨度 480、新键在台账与烘参中（§NSHAPE-LIVE-D1：d4_macd_enabled live=1）、载体纯 ASCII；
  7. 日志保留既有前缀并在行尾追加 bars_today/bars_prev/prev_day/last/src，去重仍生效。
"""

import importlib.util
import json
import os
import sys
from datetime import datetime

import pytest

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(os.path.dirname(HERE))
GATEWAY_DIR = os.path.join(REPO, "qmt_gateway")
sys.path.insert(0, HERE)
sys.path.insert(0, GATEWAY_DIR)

import test_carrier_replay_20261110 as _replay  # noqa: E402

FULL_MINUTES = list(range(571, 691)) + list(range(781, 901))
DAY = "20261224"
PREV_DAY = "20261223"
PREV2_DAY = "20261222"
SYMBOL = "600000.SH"
MOMENT = datetime(2026, 12, 24, 15, 0, 0)


class _FakeClock(object):
    def __init__(self, now=1000000.0):
        self.now = now

    def time(self):
        return self.now


class _SpyCtx(object):
    """记录完整位置参数与订阅调用（无交易方法）。"""

    def __init__(self, payload=None, raises=False, sub_raises=False):
        self.payload = payload
        self.raises = raises
        self.sub_raises = sub_raises
        self.full_calls = []
        self.quote_calls = []

    def get_market_data_ex(self, fields, codes, period, start, end, count, dividend_type):
        self.full_calls.append(
            (fields, list(codes), period, start, end, count, dividend_type))
        if self.raises:
            raise RuntimeError("qmt down")
        return self.payload

    def subscribe_quote(self, code, period="", **kwargs):
        self.quote_calls.append((code, period))
        if self.sub_raises:
            raise RuntimeError("sub boom")
        return 21


def _payload_parts(parts):
    """Build a QMT payload from [(day, minutes, base_price), ...]."""
    # 逐分钟生成时间戳/OHLC/量额，供聚合与闭桶测试复用。
    stamps = []
    opens = []
    highs = []
    lows = []
    closes = []
    vols = []
    amts = []
    idx = 0
    for day, minutes, base in parts:
        for minute in minutes:
            hh, mm = divmod(minute, 60)
            stamps.append("%s%02d%02d00" % (day, hh, mm))
            px = base + idx * 0.01
            opens.append(px - 0.005)
            highs.append(px + 0.01)
            lows.append(px - 0.01)
            closes.append(px)
            vols.append(1000.0)
            amts.append(px * 100000.0)
            idx += 1
    return {"600000.SH": {
        "stime": stamps, "open": opens, "high": highs, "low": lows,
        "close": closes, "volume": vols, "amount": amts}}


@pytest.fixture(scope="module")
def mod():
    out_dir = _replay.tempfile.mkdtemp()
    rc, log, path = _replay.build_sandbox(out_dir)
    assert rc == 0, log[-1200:]
    spec = importlib.util.spec_from_file_location("ns_macd_prewarm_mod", path)
    m = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(m)
    return m


# 每个用例前重置模块级 PARAMS/_STATE/日志/取数函数，避免跨用例污染。
@pytest.fixture(autouse=True)
def _restore(mod):
    saved_params = dict(mod.PARAMS)
    saved_state = dict(mod._STATE)
    saved_time = mod.time
    saved_log = mod._log
    saved_payload = mod._minute_bars_payload
    saved_fetch = mod._minute_bars_fetch_1m
    mod._STATE["warned"] = {}
    for key in ("n_shape_macd_cache", "n_shape_macd_logged",
                "n_shape_macd_log_day", "subbed_1m_today"):
        mod._STATE.pop(key, None)
    logs = []
    mod._log = lambda msg: logs.append(msg)
    yield logs
    mod.PARAMS.clear()
    mod.PARAMS.update(saved_params)
    mod._STATE.clear()
    mod._STATE.update(saved_state)
    mod.time = saved_time
    mod._log = saved_log
    mod._minute_bars_payload = saved_payload
    mod._minute_bars_fetch_1m = saved_fetch


def _enable(mod, **over):
    mod.PARAMS["n_shape_d4_macd_enabled"] = 1
    mod.PARAMS["n_shape_d1_semantics"] = 0
    mod.PARAMS["n_shape_macd_fast"] = 12
    mod.PARAMS["n_shape_macd_slow"] = 26
    mod.PARAMS["n_shape_macd_signal"] = 9
    mod.PARAMS["n_shape_macd_window_bars"] = 48
    mod.PARAMS["n_shape_macd_min_bars"] = 34
    mod.PARAMS["n_shape_macd_cache_ttl_sec"] = 60
    mod.PARAMS["n_shape_macd_insufficient_ttl_sec"] = 30
    mod.PARAMS["n_shape_macd_max_codes_per_round"] = 8
    mod.PARAMS["n_shape_macd_fetch_count"] = 480
    mod.PARAMS["n_shape_macd_prev_day_seed"] = 1
    mod.PARAMS.update(over)


def _candidate_ctx():
    return {
        "bars": [{"close": 10.0}, {"close": 11.0}],
        "last_bar_is_today": True,
        "last_price": 11.0,
        "news_event_score": 20.0,
        "news_event_state": "positive",
    }


def _item(mod, symbol=SYMBOL, day=DAY):
    cache = mod._STATE.get("n_shape_macd_cache") or {}
    if cache.get("day") != day:
        return None
    return (cache.get("items") or {}).get(symbol)


# ── 1. 首选显式 1m 读取 + 回退 + 全空 ─────────────────────────────────────────
def test_fetch_prefers_explicit_1m_and_falls_back_payload(mod):
    _enable(mod, n_shape_macd_prev_day_seed=0)
    spy = _SpyCtx(_payload_parts([(DAY, FULL_MINUTES, 10.0)]))
    got = mod._n_shape_minute_macd(spy, SYMBOL, MOMENT, {"used": 0})
    assert got is not None
    assert len(spy.full_calls) == 1
    fields, codes, period, _s, _e, count, dividend = spy.full_calls[0]
    assert fields == ["open", "high", "low", "close", "volume", "amount", "stime"]
    assert codes == ["600000.SH"]
    assert period == "1m" and dividend == "none" and count == 480
    assert _item(mod)["src"] == "fetch_1m"

    # fetch_1m 返回 None 才回退 payload（返回码带后缀；dividend_type=front）。
    mod._STATE.pop("n_shape_macd_cache", None)
    mod._minute_bars_fetch_1m = lambda ContextInfo, code, count: None
    spy2 = _SpyCtx(_payload_parts([(DAY, FULL_MINUTES, 10.0)]))
    got2 = mod._n_shape_minute_macd(spy2, SYMBOL, MOMENT, {"used": 0})
    assert got2 is not None
    assert len(spy2.full_calls) == 1
    assert spy2.full_calls[0][0] == []
    assert spy2.full_calls[0][6] == "front"
    assert _item(mod)["src"] == "payload"

    # 两层都 None：insufficient + src=none，不抛错。
    mod._STATE.pop("n_shape_macd_cache", None)
    mod._minute_bars_payload = lambda ContextInfo, symbol, count: None
    spy3 = _SpyCtx(None)
    assert mod._n_shape_minute_macd(spy3, SYMBOL, MOMENT, {"used": 0}) is None
    item = _item(mod)
    assert item is not None
    assert item["state"] == "insufficient" and item["src"] == "none"


# ── 2. 仅当日 09:35..10:00（6 桶）且 seed=0 → 不足（P0 单日语义） ──────────────
def test_morning_today_only_insufficient_until_1350(mod):
    _enable(mod, n_shape_macd_prev_day_seed=0)
    spy = _SpyCtx(_payload_parts([(DAY, list(range(571, 601)), 10.0)]))
    moment = datetime(2026, 12, 24, 10, 0, 0)
    assert mod._n_shape_minute_macd(spy, SYMBOL, moment, {"used": 0}) is None
    item = _item(mod)
    assert item["state"] == "insufficient"
    assert item["bars_today"] == 6 and item["bars_prev"] == 0
    assert item["prev_day"] == ""


# ── 3. 前日 48 根完整 + 当日 1 桶 → 早盘即可出 ok ─────────────────────────────
def test_prev_day_full_seed_enables_morning_macd(mod):
    _enable(mod)
    payload = _payload_parts([
        (PREV_DAY, FULL_MINUTES, 10.0),
        (DAY, list(range(571, 576)), 11.0),
    ])
    spy = _SpyCtx(payload)
    moment = datetime(2026, 12, 24, 10, 0, 0)
    got = mod._n_shape_minute_macd(spy, SYMBOL, moment, {"used": 0})
    assert got is not None
    item = _item(mod)
    assert item["state"] == "ok"
    assert item["bars_today"] == 1 and item["bars_prev"] == 47
    assert item["prev_day"] == PREV_DAY
    assert item["last_label"] == "09:35"

    # 纯函数 meta 同步暴露 prev_used。
    rows = mod._minute_bars_rows_from_payload(payload, SYMBOL)
    closes, meta = mod._n_shape_minute_series(rows, DAY, moment, 48, 1)
    assert len(closes) == 48
    assert meta["prev_used"] is True
    assert meta["bars_today"] == 1 and meta["bars_prev"] == 47
    assert meta["prev_day"] == PREV_DAY and meta["last_label"] == "09:35"

    # 开关关：fetch_1m 与 payload 两条腿都零调用。
    mod._STATE.pop("n_shape_macd_cache", None)
    mod.PARAMS["n_shape_d4_macd_enabled"] = 0
    counts = {"fetch": 0, "payload": 0}
    orig_fetch = mod._minute_bars_fetch_1m
    orig_payload = mod._minute_bars_payload

    def _count_fetch(*args, **kwargs):
        counts["fetch"] += 1
        return orig_fetch(*args, **kwargs)

    def _count_payload(*args, **kwargs):
        counts["payload"] += 1
        return orig_payload(*args, **kwargs)

    mod._minute_bars_fetch_1m = _count_fetch
    mod._minute_bars_payload = _count_payload
    spy2 = _SpyCtx(payload)
    assert mod._n_shape_minute_macd(spy2, SYMBOL, moment, {"used": 0}) is None
    assert mod._n_shape_minute_macd_prepare(
        spy2, SYMBOL, _candidate_ctx(), moment, {"used": 0}) is None
    assert counts == {"fetch": 0, "payload": 0}
    assert spy2.full_calls == [] and spy2.quote_calls == []


# ── 4. 前日仅 47 根 → 整段丢弃，不回退更早的完整一天 ─────────────────────────
def test_prev_day_incomplete_not_used_as_seed(mod):
    _enable(mod)
    payload = _payload_parts([
        (PREV2_DAY, FULL_MINUTES, 9.0),
        (PREV_DAY, FULL_MINUTES[:-1], 10.0),
        (DAY, list(range(571, 576)), 11.0),
    ])
    moment = datetime(2026, 12, 24, 10, 0, 0)
    rows = mod._minute_bars_rows_from_payload(payload, SYMBOL)
    closes, meta = mod._n_shape_minute_series(rows, DAY, moment, 48, 1)
    assert meta["prev_used"] is False
    assert meta["bars_prev"] == 0 and meta["prev_day"] == ""
    assert len(closes) == 1

    spy = _SpyCtx(payload)
    assert mod._n_shape_minute_macd(spy, SYMBOL, moment, {"used": 0}) is None
    item = _item(mod)
    assert item["state"] == "insufficient"
    assert item["bars_prev"] == 0 and item["prev_day"] == ""


# ── 5. 闭桶过滤：未完成桶被时刻丢弃；午休/午后边界 ───────────────────────────
def test_unclosed_bucket_dropped_by_moment(mod):
    # 09:31..10:05：聚合器能出 09:35..10:05 共 7 桶，但 10:02 的 cutoff=10:00。
    rows = mod._minute_bars_rows_from_payload(
        _payload_parts([(DAY, list(range(571, 606)), 10.0)]), SYMBOL)
    closes, meta = mod._n_shape_minute_series(
        rows, DAY, datetime(2026, 12, 24, 10, 2, 0), 48, 0)
    assert len(closes) == 6
    assert meta["bars_today"] == 6 and meta["bars_prev"] == 0
    assert meta["last_label"] == "10:00"

    # 全天 rows：12:00 保留 11:30、13:00 不含 13:05；prev_seed 两态都锁。
    full_rows = mod._minute_bars_rows_from_payload(
        _payload_parts([(PREV_DAY, FULL_MINUTES, 9.0),
                        (DAY, FULL_MINUTES, 10.0)]), SYMBOL)
    _c0, m0 = mod._n_shape_minute_series(
        full_rows, DAY, datetime(2026, 12, 24, 12, 0, 0), 48, 0)
    assert m0["bars_today"] == 24 and m0["bars_prev"] == 0
    assert m0["last_label"] == "11:30" and m0["prev_used"] is False
    _c1, m1 = mod._n_shape_minute_series(
        full_rows, DAY, datetime(2026, 12, 24, 12, 0, 0), 48, 1)
    assert m1["bars_today"] == 24 and m1["bars_prev"] == 24
    assert m1["last_label"] == "11:30" and m1["prev_used"] is True
    _c2, m2 = mod._n_shape_minute_series(
        full_rows, DAY, datetime(2026, 12, 24, 13, 0, 0), 48, 1)
    assert m2["bars_today"] == 24 and m2["last_label"] == "11:30"


# ── 6. 候选 1m 订阅：只订候选、按日幂等、异常吞掉、开关关零订阅 ───────────────
def test_candidate_1m_subscribe_once_per_day_only_candidate(mod):
    _enable(mod)
    moment = datetime(2026, 12, 24, 15, 0, 0)
    payload = _payload_parts([(DAY, FULL_MINUTES, 10.0)])
    spy = _SpyCtx(payload)
    ctx = _candidate_ctx()
    mod._n_shape_minute_macd_prepare(spy, SYMBOL, ctx, moment, {"used": 0})
    assert spy.quote_calls == [("600000.SH", "1m")]
    assert len(spy.full_calls) == 1
    # 第二轮缓存命中，不再订阅也不再取数。
    mod._n_shape_minute_macd_prepare(spy, SYMBOL, _candidate_ctx(), moment, {"used": 0})
    assert spy.quote_calls == [("600000.SH", "1m")]
    assert len(spy.full_calls) == 1
    # 跨日重新订阅（按日账本清空）。
    assert mod._n_shape_subscribe_1m(spy, SYMBOL, "20261225") is True
    assert len(spy.quote_calls) == 2

    # 非候选不订阅、不取数。
    mod._STATE.pop("n_shape_macd_cache", None)
    mod._STATE.pop("subbed_1m_today", None)
    spy_nc = _SpyCtx(payload)
    bad_ctx = dict(_candidate_ctx())
    bad_ctx["news_event_score"] = -5.0
    bad_ctx["news_event_state"] = "negative"
    mod._n_shape_minute_macd_prepare(spy_nc, SYMBOL, bad_ctx, moment, {"used": 0})
    assert spy_nc.quote_calls == [] and spy_nc.full_calls == []

    # 订阅抛异常被吞：返回 False 且不阻断后续取数。
    mod._STATE.pop("subbed_1m_today", None)
    spy_err = _SpyCtx(payload, sub_raises=True)
    assert mod._n_shape_subscribe_1m(spy_err, SYMBOL, DAY) is False
    assert mod._n_shape_minute_macd(
        _SpyCtx(payload, sub_raises=True), SYMBOL, moment, {"used": 0}) is not None

    # 开关关：零订阅零读取。
    mod.PARAMS["n_shape_d4_macd_enabled"] = 0
    mod._STATE.pop("subbed_1m_today", None)
    mod._STATE.pop("n_shape_macd_cache", None)
    spy_off = _SpyCtx(payload)
    mod._n_shape_minute_macd_prepare(spy_off, SYMBOL, _candidate_ctx(), moment, {"used": 0})
    assert spy_off.quote_calls == [] and spy_off.full_calls == []


# ── 7. 按状态 TTL（30s/60s）+ budget/异常不写缓存 ────────────────────────────
def test_insufficient_ttl_30s_and_ok_ttl_60s(mod, _restore):
    logs = _restore
    _enable(mod)
    clock = _FakeClock(1000000.0)
    mod.time = clock

    short_payload = _payload_parts([(DAY, list(range(571, 591)), 10.0)])
    spy = _SpyCtx(short_payload)
    assert mod._n_shape_minute_macd(spy, SYMBOL, MOMENT, {"used": 0}) is None
    assert len(spy.full_calls) == 1
    clock.now += 29.0
    assert mod._n_shape_minute_macd(spy, SYMBOL, MOMENT, {"used": 0}) is None
    assert len(spy.full_calls) == 1, "insufficient TTL 内应命中缓存"
    clock.now += 2.0
    assert mod._n_shape_minute_macd(spy, SYMBOL, MOMENT, {"used": 0}) is None
    assert len(spy.full_calls) == 2, "insufficient 30s 后应重试"

    # ok：60s TTL（不夹 ≤60，用 60 验证 59 命中 / 61 过期）。
    mod._STATE.pop("n_shape_macd_cache", None)
    clock.now = 2000000.0
    full_payload = _payload_parts([(DAY, FULL_MINUTES, 10.0)])
    spy2 = _SpyCtx(full_payload)
    assert mod._n_shape_minute_macd(spy2, SYMBOL, MOMENT, {"used": 0}) is not None
    assert len(spy2.full_calls) == 1
    clock.now += 59.0
    assert mod._n_shape_minute_macd(spy2, SYMBOL, MOMENT, {"used": 0}) is not None
    assert len(spy2.full_calls) == 1
    clock.now += 2.0
    assert mod._n_shape_minute_macd(spy2, SYMBOL, MOMENT, {"used": 0}) is not None
    assert len(spy2.full_calls) == 2

    # budget 超 8：不订阅不取数、日志 state=budget、不写缓存。
    mod._STATE.pop("n_shape_macd_cache", None)
    mod._STATE.pop("subbed_1m_today", None)
    spy3 = _SpyCtx(full_payload)
    budget = {"used": 8}
    assert mod._n_shape_minute_macd(spy3, SYMBOL, MOMENT, budget) is None
    assert budget["used"] == 8
    assert spy3.full_calls == [] and spy3.quote_calls == []
    assert "state=budget" in " ".join(logs)
    assert "bars_today=0 bars_prev=0 prev_day=- last=- src=none" in " ".join(logs)
    assert _item(mod) is None

    # 异常不写缓存，且 _warn_once 只告警一次。
    mod._STATE.pop("n_shape_macd_cache", None)
    mod._STATE["warned"] = {}

    def _boom(ContextInfo, code, count):
        raise RuntimeError("boom")

    mod._minute_bars_fetch_1m = _boom
    assert mod._n_shape_minute_macd(spy3, SYMBOL, MOMENT, {"used": 0}) is None
    assert _item(mod) is None
    warns = [line for line in logs if "n_shape minute macd failed" in line]
    assert len(warns) == 1, logs


# ── 8. 拉取跨度 480 + 新键台账/烘参 + 载体纯 ASCII ─────────────────────────────
def test_fetch_count_480_and_param_keys(mod):
    spec = importlib.util.spec_from_file_location(
        "rules_nshape_p2_ledger", os.path.join(GATEWAY_DIR, "rules_nshape.py"))
    rules_nshape = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(rules_nshape)
    ledger = set(rules_nshape.N_SHAPE_PARAM_KEYS)
    for key in ("n_shape_macd_prev_day_seed", "n_shape_macd_insufficient_ttl_sec"):
        assert key in ledger, key

    with open(os.path.join(GATEWAY_DIR, "local_executor_params.json"),
              "r", encoding="utf-8") as handle:
        params = json.load(handle)["params"]
    assert params["n_shape_d4_macd_enabled"] == 1
    assert params["n_shape_macd_fetch_count"] == 480
    assert params["n_shape_macd_prev_day_seed"] == 1
    assert params["n_shape_macd_insufficient_ttl_sec"] == 30
    assert params["n_shape_macd_cache_ttl_sec"] == 60
    assert params["n_shape_macd_max_codes_per_round"] == 8

    for name in ("qmt_internal_strategy.py", "rules_nshape.py"):
        with open(os.path.join(GATEWAY_DIR, name), "rb") as handle:
            raw = handle.read()
        assert all(byte < 128 for byte in raw), name


# ── 9. 日志字段：既有前缀 + 追加 meta，去重仍生效，rule_state 行格式不变 ──────
def test_log_meta_fields(mod, _restore):
    logs = _restore
    _enable(mod)
    payload = _payload_parts([
        (PREV_DAY, FULL_MINUTES, 10.0),
        (DAY, list(range(571, 576)), 11.0),
    ])
    moment = datetime(2026, 12, 24, 10, 0, 0)
    spy = _SpyCtx(payload)
    mod._n_shape_minute_macd(spy, SYMBOL, moment, {"used": 0})
    mod._STATE.pop("n_shape_macd_cache", None)
    mod._n_shape_minute_macd(spy, SYMBOL, moment, {"used": 0})
    lines = [line for line in logs if line.startswith("n_shape_macd ")]
    assert len(lines) == 1, lines
    assert lines[0].startswith("n_shape_macd symbol=600000 state=ok dif=")
    assert "bars=48 bars_today=1 bars_prev=47 prev_day=20261223 last=09:35 src=fetch_1m" in lines[0]
    assert all(ord(ch) < 128 for ch in lines[0])

    # rule_state kind=n_shape 行格式保持既有十字段。
    mod._log_rule_state_readouts({
        "rule_state": {"n_shape": {
            "total": 3, "positive": 1, "neutral": 1, "negative": 0,
            "pending": 0, "absent": 1, "not_evaluated": 0,
            "macd_present": 1, "macd_absent": 1, "macd_insufficient": 1}}})
    state_lines = [line for line in logs if line.startswith("rule_state kind=n_shape ")]
    assert len(state_lines) == 1, logs
    assert ("rule_state kind=n_shape total=3 positive=1 neutral=1 negative=0 "
            "pending=0 absent=1 not_evaluated=0 macd_present=1 macd_absent=1 "
            "macd_insufficient=1") == state_lines[0]
