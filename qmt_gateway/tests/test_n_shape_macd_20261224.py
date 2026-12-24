#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§NSHAPE-EVENT-QUANT P1 2026-12-24：N 形 5 分钟 MACD 按需读取锁。

钉住：
  1. 开关关（默认）零分钟读取，ctx 与旧行为逐字节一致；
  2. 聚合 5m 后取末 48 根闭环，MACD 与 _ns_macd 纯函数同源且窗口不超 48；
  3. 缓存 TTL：日内同票重复调用不再取数，过期后再取；
  4. 每轮预算上限：超限返回 None（不编造 0），并记 state=budget；
  5. 不足 34 根记 insufficient，注入 ctx 后规则读数为 insufficient；
  6. 异常吞掉 + _warn_once 只告警一次，绝不打断轮次。
"""

import os
import sys
from datetime import datetime

import pytest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import test_carrier_replay_20261110 as _replay  # noqa: E402


class _FakeClock(object):
    def __init__(self, now=1000000.0):
        self.now = now

    def time(self):
        return self.now


class _MinuteCtx(object):
    def __init__(self, payload=None, raises=False):
        self.payload = payload
        self.raises = raises
        self.calls = []

    def get_market_data_ex(self, fields, codes, period, start, end, count, dividend_type):
        self.calls.append((fields, list(codes), period, count))
        if self.raises:
            raise RuntimeError("qmt down")
        return self.payload


# 构造 1m 行情夹具（默认全天 09:31-11:30 / 13:01-15:00），供 5m 聚合测试。
def _payload_1m(day="20261224", minutes=None, price_fn=None):
    if minutes is None:
        minutes = list(range(571, 691)) + list(range(781, 901))
    stamps = []
    opens = []
    highs = []
    lows = []
    closes = []
    vols = []
    amts = []
    for i, minute in enumerate(minutes):
        hh, mm = divmod(minute, 60)
        stamps.append("%s%02d%02d00" % (day, hh, mm))
        px = price_fn(i) if price_fn else 10.0 + i * 0.01
        opens.append(px - 0.005)
        highs.append(px + 0.01)
        lows.append(px - 0.01)
        closes.append(px)
        vols.append(1000.0)
        amts.append(px * 100000.0)
    return {"600000.SH": {
        "stime": stamps, "open": opens, "high": highs, "low": lows,
        "close": closes, "volume": vols, "amount": amts}}


@pytest.fixture(scope="module")
def mod():
    out_dir = _replay.tempfile.mkdtemp()
    rc, log, path = _replay.build_sandbox(out_dir)
    assert rc == 0, log[-1200:]
    import importlib.util
    spec = importlib.util.spec_from_file_location("ns_macd_mod", path)
    m = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(m)
    return m


# 每个用例前后恢复 PARAMS/_STATE/时钟与日志替身，避免污染同模块用例。
@pytest.fixture(autouse=True)
def _restore(mod):
    saved_params = dict(mod.PARAMS)
    saved_state = dict(mod._STATE)
    saved_time = mod.time
    saved_log = mod._log
    saved_agg = mod._minute_bars_payload
    saved_fetch = mod._minute_bars_fetch_1m
    mod._STATE["warned"] = {}
    mod._STATE.pop("n_shape_macd_cache", None)
    mod._STATE.pop("n_shape_macd_logged", None)
    mod._STATE.pop("n_shape_macd_log_day", None)
    mod._STATE.pop("subbed_1m_today", None)
    logs = []
    mod._log = lambda msg: logs.append(msg)
    yield logs
    mod.PARAMS.clear()
    mod.PARAMS.update(saved_params)
    mod._STATE.clear()
    mod._STATE.update(saved_state)
    mod.time = saved_time
    mod._log = saved_log
    mod._minute_bars_payload = saved_agg
    mod._minute_bars_fetch_1m = saved_fetch


# P2 闭桶过滤后，10:00 只有 6 根桶，故主夹具统一用收盘后时刻（15:00）。
MOMENT = datetime(2026, 12, 24, 15, 0, 0)
DAY = "20261224"
SYMBOL = "600000.SH"


def _enable(mod, **over):
    mod.PARAMS["n_shape_d4_macd_enabled"] = 1
    mod.PARAMS["n_shape_macd_fast"] = 12
    mod.PARAMS["n_shape_macd_slow"] = 26
    mod.PARAMS["n_shape_macd_signal"] = 9
    mod.PARAMS["n_shape_macd_window_bars"] = 48
    mod.PARAMS["n_shape_macd_min_bars"] = 34
    mod.PARAMS["n_shape_macd_cache_ttl_sec"] = 300
    mod.PARAMS["n_shape_macd_max_codes_per_round"] = 8
    mod.PARAMS["n_shape_macd_fetch_count"] = 300
    mod.PARAMS.update(over)


def test_switch_off_zero_reads(mod):
    ctxinfo = _MinuteCtx(_payload_1m())
    mod.PARAMS["n_shape_d4_macd_enabled"] = 0
    assert mod._n_shape_minute_macd(ctxinfo, SYMBOL, MOMENT) is None
    assert ctxinfo.calls == []
    ctx = {"bars": [{"close": 10}, {"close": 11}], "last_bar_is_today": True,
           "last_price": 11.0, "news_event_score": 20.0, "news_event_state": "positive"}
    before = dict(ctx)
    mod._n_shape_minute_macd_prepare(ctxinfo, SYMBOL, ctx, MOMENT, {"used": 0})
    assert ctx == before
    assert ctxinfo.calls == []


def test_48_bars_macd_matches_pure_function_and_window(mod):
    _enable(mod)
    ctxinfo = _MinuteCtx(_payload_1m())
    got = mod._n_shape_minute_macd(ctxinfo, SYMBOL, MOMENT)
    assert got is not None
    assert len(ctxinfo.calls) == 1
    assert ctxinfo.calls[0][2] == "1m"
    assert ctxinfo.calls[0][3] == 300
    # 独立构造同一 48 根 5m 收盘算 _ns_macd 对照。
    payload = _payload_1m()
    entry = payload["600000.SH"]
    rows = [{"ts": entry["stime"][i], "open": entry["open"][i],
             "high": entry["high"][i], "low": entry["low"][i],
             "close": entry["close"][i], "volume": entry["volume"][i],
             "amount": entry["amount"][i]} for i in range(len(entry["stime"]))]
    bars = mod._minute_bars_aggregate_5m(rows, DAY)
    assert len(bars) == 48
    closes = [bar[4] for bar in bars[-48:]]
    want = mod._ns_macd(closes, 12, 26, 9)
    assert got == want


def test_cache_ttl_and_budget(mod, _restore):
    logs = _restore
    _enable(mod)
    clock = _FakeClock(1000000.0)
    mod.time = clock
    ctxinfo = _MinuteCtx(_payload_1m())
    a = mod._n_shape_minute_macd(ctxinfo, SYMBOL, MOMENT, {"used": 0})
    assert a is not None and len(ctxinfo.calls) == 1
    clock.now += 100.0
    b = mod._n_shape_minute_macd(ctxinfo, SYMBOL, MOMENT, {"used": 0})
    assert b == a and len(ctxinfo.calls) == 1, "TTL 内应命中缓存不再取数"
    clock.now += 300.0
    c = mod._n_shape_minute_macd(ctxinfo, SYMBOL, MOMENT, {"used": 0})
    assert c == a and len(ctxinfo.calls) == 2, "TTL 过期后应重新取数"

    # 预算超限：不取数、返回 None、日志 state=budget。
    mod._STATE.pop("n_shape_macd_cache", None)
    ctx2 = _MinuteCtx(_payload_1m())
    budget = {"used": 8}
    assert mod._n_shape_minute_macd(ctx2, SYMBOL, MOMENT, budget) is None
    assert ctx2.calls == []
    assert budget["used"] == 8
    assert any("state=budget" in line for line in logs)


def test_insufficient_bars_state_and_injection(mod):
    _enable(mod)
    # 只有 20 根 1m → 4 个完整 5m 桶，不足 34。
    ctxinfo = _MinuteCtx(_payload_1m(minutes=list(range(571, 591))))
    ctx = {"bars": [{"close": 10}, {"close": 11}], "last_bar_is_today": True,
           "last_price": 11.0, "news_event_score": 20.0, "news_event_state": "positive"}
    mod._n_shape_minute_macd_prepare(ctxinfo, SYMBOL, ctx, MOMENT, {"used": 0})
    assert "minute_macd_dif" not in ctx
    assert ctx.get("minute_macd_state") == "insufficient"
    assert mod._n_shape_minute_macd_state(SYMBOL, MOMENT) == "insufficient"


def test_injection_feeds_d4_and_macd_state(mod):
    _enable(mod)
    ctxinfo = _MinuteCtx(_payload_1m())
    ctx = {"symbol": SYMBOL, "hhmm": 950, "last_price": 11.0, "volume": 5000.0,
           "day_open": 11.0, "index_change_pct": 0.0,
           "news_event_score": 40.0, "news_event_state": "positive",
           "emotion_phase": "启动", "bars": [
               {"open": 9.9, "high": 10.2, "low": 9.8, "close": 10.0, "volume": 90000.0},
               {"open": 10.0, "high": 10.5, "low": 9.9, "close": 10.2, "volume": 100000.0}],
           "last_bar_is_today": True}
    mod._n_shape_minute_macd_prepare(ctxinfo, SYMBOL, ctx, MOMENT, {"used": 0})
    assert "minute_macd_dif" in ctx and "minute_macd_dea" in ctx
    assert ctx["minute_macd_state"] == "present"
    # 注入后规则消费该读数，ctx 写 _n_shape_macd_state=present。
    params = dict(mod.PARAMS)
    hit = mod.rule_n_shape(params, ctx)
    if hit is not None:
        assert ctx.get("_n_shape_macd_state") == "present"


def test_exception_swallowed_and_warned_once(mod, _restore):
    logs = _restore
    _enable(mod)

    def _boom(ContextInfo, symbol, count):
        raise RuntimeError("aggregate down")

    mod._minute_bars_fetch_1m = _boom
    ctxinfo = _MinuteCtx(_payload_1m())
    assert mod._n_shape_minute_macd(ctxinfo, SYMBOL, MOMENT, {"used": 0}) is None
    assert mod._n_shape_minute_macd(ctxinfo, SYMBOL, MOMENT, {"used": 0}) is None
    warns = [line for line in logs if "n_shape minute macd failed" in line]
    assert len(warns) == 1, logs


def test_n_shape_macd_log_ascii_and_once(mod, _restore):
    logs = _restore
    _enable(mod)
    ctxinfo = _MinuteCtx(_payload_1m())
    mod._n_shape_minute_macd(ctxinfo, SYMBOL, MOMENT, {"used": 0})
    mod._n_shape_minute_macd(ctxinfo, SYMBOL, MOMENT, {"used": 0})
    lines = [line for line in logs if line.startswith("n_shape_macd ")]
    assert len(lines) == 1, lines
    assert "symbol=600000 state=ok" in lines[0]
    assert "bars_today=48 bars_prev=0 prev_day=- last=15:00 src=fetch_1m" in lines[0]
    assert all(ord(ch) < 128 for ch in lines[0])
