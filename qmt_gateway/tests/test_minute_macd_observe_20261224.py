#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§MINUTE-MACD-OBSERVE 2026-12-24：跨战法分钟 MACD 通用观察指标锁。

钉住：
  1. 开关默认全关（0 / []）：零取数、零订阅、零缓存、零新日志、零 summary 键；
  2. 纯函数与 n_shape 既有 _ns_macd 同式（dif/dea 相等、hist == bar），参数非法 fail-closed；
  3. 5m 聚合、闭桶过滤、前日完整 48 根 seed、不足 47 根整日丢弃不回落更早一天；
  4. 独立缓存/TTL/预算/去重日志/四态闭环（ok / insufficient / budget / absent）；
  5. 预算 <=0 表示 0 次放行（刻意区别于 n_shape D4 现状 0=无上限）；
  6. 与 n_shape D4 完全隔离（缓存、预算、ctx 注入位、日志账均分家）；
  7. observation-only：规则模块零引用、consume 第二白名单 fail-closed、宿主纯 ASCII 与键台账一致。
"""

import ast
import copy
import glob
import importlib.util
import json
import math
import os
import re
import sys
import tempfile
from datetime import datetime

import pytest

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
REPO = os.path.dirname(GATEWAY)
sys.path.insert(0, HERE)
sys.path.insert(0, GATEWAY)

import test_carrier_replay_20261110 as _replay  # noqa: E402
import test_rules_nshape_20261210 as _ns_rules  # noqa: E402

DAY = "20261224"
PREV_DAY = "20261223"
OLDER_DAY = "20261222"
SYMBOL = "600000.SH"
MOMENT = datetime(2026, 12, 24, 15, 0, 0)
DEFAULT_NOW = 1000000.0
FULL_MINUTES = list(range(571, 691)) + list(range(781, 901))
SHORT_MINUTES = list(range(571, 581))

DEFAULTS = {
    "minute_macd_observe_enabled": 0,
    "minute_macd_observe_kinds": [],
    "minute_macd_observe_consume_kinds": [],
    "minute_macd_observe_fast": 12,
    "minute_macd_observe_slow": 26,
    "minute_macd_observe_signal": 9,
    "minute_macd_observe_window_bars": 48,
    "minute_macd_observe_min_bars": 34,
    "minute_macd_observe_cache_ttl_sec": 60,
    "minute_macd_observe_insufficient_ttl_sec": 30,
    "minute_macd_observe_fetch_count": 480,
    "minute_macd_observe_prev_day_seed": 1,
    "minute_macd_observe_max_codes_per_round": 8,
}


# 构造指定交易日的 1 分钟行情桩（按 symbol 键控）。
def _payload_1m(day=DAY, minutes=None, price_fn=None, symbol=SYMBOL):
    if minutes is None:
        minutes = FULL_MINUTES
    stamps, opens, highs, lows, closes, vols, amts = [], [], [], [], [], [], []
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
    return {symbol: {"stime": stamps, "open": opens, "high": highs,
                     "low": lows, "close": closes, "volume": vols,
                     "amount": amts}}


def _rows_for_day(day, minutes):
    rows = []
    for i, minute in enumerate(minutes):
        hh, mm = divmod(minute, 60)
        px = 10.0 + i * 0.01
        rows.append({"ts": "%s%02d%02d00" % (day, hh, mm),
                     "open": px - 0.005, "high": px + 0.01,
                     "low": px - 0.01, "close": px,
                     "volume": 1000.0, "amount": px * 100000.0})
    return rows


def _ctx(**over):
    ctx = {"bars": [{"close": 10.0}, {"close": 11.0}], "last_price": 11.0}
    ctx.update(over)
    return ctx


def _summary(**over):
    out = {"placed": [], "skipped": [], "cancelled": [], "reason": "",
           "below_cost": [], "rule_abstain": {}, "rule_state": {}}
    out.update(over)
    return out


class _Clock:
    def __init__(self, now=DEFAULT_NOW):
        self.now = now


class _SubscribeCtx:
    def __init__(self, events=None, raises=False):
        self.events = events if events is not None else []
        self.calls = 0
        self.raises = raises

    def subscribe_quote(self, *args, **kwargs):
        self.calls += 1
        self.events.append("sub")
        if self.raises:
            raise RuntimeError("subscribe down")
        return 101 + self.calls


def _clean_state(mod):
    for key in ("minute_macd_obs_cache", "minute_macd_obs_logged",
                "minute_macd_obs_log_day", "n_shape_macd_cache",
                "n_shape_macd_logged", "n_shape_macd_log_day",
                "subbed_1m_today"):
        mod._STATE.pop(key, None)
    mod._STATE["warned"] = {}


def _set_params(mod, **over):
    mod.PARAMS.update(copy.deepcopy(DEFAULTS))
    mod.PARAMS.update(over)


# 只打开 n_shape D4 分钟 MACD 的旧档参数，用于隔离对照。
def _d4_params(mod, **over):
    d4 = {
        "n_shape_d4_macd_enabled": 1,
        "n_shape_macd_fast": 12,
        "n_shape_macd_slow": 26,
        "n_shape_macd_signal": 9,
        "n_shape_macd_window_bars": 48,
        "n_shape_macd_min_bars": 34,
        "n_shape_macd_cache_ttl_sec": 300,
        "n_shape_macd_insufficient_ttl_sec": 30,
        "n_shape_macd_max_codes_per_round": 8,
        "n_shape_macd_fetch_count": 300,
        "n_shape_macd_prev_day_seed": 1,
    }
    d4.update(over)
    mod.PARAMS.update(d4)


@pytest.fixture(scope="module")
def mod():
    out_dir = tempfile.mkdtemp()
    rc, log, path = _replay.build_sandbox(out_dir)
    assert rc == 0, log[-1200:]
    spec = importlib.util.spec_from_file_location("mmacd_obs_mod", path)
    m = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(m)
    m._TEST_ARTIFACT_PATH = path
    return m


# 每个用例前后备份并还原模块级全局参数/状态/注入钩子。
@pytest.fixture(autouse=True)
def _restore(mod):
    saved_params = dict(mod.PARAMS)
    saved_state = copy.deepcopy(mod._STATE)
    saved = {
        "_log": mod._log,
        "_now_ts": mod._now_ts,
        "_minute_bars_payload": mod._minute_bars_payload,
        "_minute_bars_fetch_1m": mod._minute_bars_fetch_1m,
        "_mmacd_obs_read": mod._mmacd_obs_read,
    }
    mod._STATE["warned"] = {}
    _clean_state(mod)
    logs = []
    mod._log = lambda msg: logs.append(msg)
    yield logs
    mod.PARAMS.clear()
    mod.PARAMS.update(saved_params)
    mod._STATE.clear()
    mod._STATE.update(saved_state)
    for name, value in saved.items():
        setattr(mod, name, value)


def _wire_fetch(mod, clock, fetch=None, payload=None):
    calls = []

    def _fetch(ContextInfo, symbol, count):
        calls.append(("fetch_1m", symbol, count))
        if isinstance(fetch, Exception):
            raise fetch
        if callable(fetch):
            return fetch(ContextInfo, symbol, count)
        return fetch

    def _payload_fn(ContextInfo, symbol, count):
        calls.append(("payload", symbol, count))
        if isinstance(payload, Exception):
            raise payload
        if callable(payload):
            return payload(ContextInfo, symbol, count)
        return payload

    mod._minute_bars_fetch_1m = _fetch
    mod._minute_bars_payload = _payload_fn
    mod._now_ts = lambda: clock.now
    return calls


# 1. 纯函数与 _ns_macd 数值等价（字段名 bar <-> hist），非法输入 fail-closed。
def test_mmacd_obs_calc_parity_with_ns_macd(mod):
    assert hasattr(mod, "_ns_macd")
    sequences = [
        [10.0 + i * 0.05 for i in range(80)],
        [20.0 - i * 0.08 for i in range(80)],
        [10.0 + (0.3 if i % 2 else -0.3) for i in range(80)],
        [10.0] * 60,
        [10.0 + i * 0.02 for i in range(34)],
        [10.0 + i * 0.02 for i in range(100)],
    ]
    params_grid = [(12, 26, 9), (5, 10, 3), (2, 4, 2), (6, 13, 5), (12, 26, 4)]
    checked = 0
    for closes in sequences:
        for fast, slow, signal in params_grid:
            want = mod._ns_macd(closes, fast, slow, signal)
            got = mod._mmacd_obs_calc(closes, fast, slow, signal)
            if want is None:
                assert got is None, (len(closes), fast, slow, signal)
                continue
            assert isinstance(got, dict)
            assert set(got.keys()) == {"dif", "dea", "hist"}
            assert math.isclose(got["dif"], want["dif"], abs_tol=1e-12)
            assert math.isclose(got["dea"], want["dea"], abs_tol=1e-12)
            assert math.isclose(got["hist"], want["bar"], abs_tol=1e-12)
            checked += 1
    assert checked > 0
    closes = [10.0 + i * 0.02 for i in range(60)]
    for fast, slow, signal in ((0, 26, 9), (-1, 26, 9), (12, 0, 9),
                               (12, 26, 0), (13, 13, 9), (14, 13, 9)):
        assert mod._mmacd_obs_calc(closes, fast, slow, signal) is None
    assert mod._mmacd_obs_calc(closes[:33], 12, 26, 9) is None
    for bad in (True, False, "10.0", None, float("nan"), float("inf")):
        seq = list(closes)
        seq[10] = bad
        assert mod._mmacd_obs_calc(seq, 12, 26, 9) is None, bad
    assert mod._mmacd_obs_calc("not-a-list", 12, 26, 9) is None


# 2. 5m 聚合闭桶过滤、前日整日 seed、不足 47 根整日丢弃、委托等价。
def test_mmacd_obs_series_closed_bucket_and_seed(mod):
    full_today = _rows_for_day(DAY, FULL_MINUTES)
    full_prev = _rows_for_day(PREV_DAY, FULL_MINUTES)
    older_full = _rows_for_day(OLDER_DAY, FULL_MINUTES)
    # 47 根完整 5m：丢掉最后 5 分钟。
    prev_47 = _rows_for_day(PREV_DAY, FULL_MINUTES[:-5])
    undated_rows = [{"ts": "%02d%02d00" % divmod(m, 60),
                     "open": 10.0, "high": 10.1, "low": 9.9,
                     "close": 10.0, "volume": 1000.0, "amount": 10000.0}
                    for m in range(571, 576)]

    # 未收盘桶：10:02 -> floor(now,5)=10:00，今日只保留 09:35..10:00 共 6 桶。
    closes, meta = mod._mmacd_obs_series(full_today, DAY,
                                         datetime(2026, 12, 24, 10, 2, 0), 48, 1)
    assert len(closes) == 6
    assert meta["bars_today"] == 6 and meta["bars_prev"] == 0
    assert meta["last_label"] == "10:00"
    assert meta["prev_used"] is False and meta["prev_day"] == ""

    # 前日整日 48 根作 seed（窗口放大到 96 才同时看到两日）。
    rows = full_prev + full_today
    closes, meta = mod._mmacd_obs_series(rows, DAY, MOMENT, 96, 1)
    assert len(closes) == 96
    assert meta["prev_used"] is True and meta["prev_day"] == PREV_DAY
    assert meta["bars_today"] == 48 and meta["bars_prev"] == 48
    assert meta["last_label"] == "15:00"

    # 47 根的前日整天丢弃，且不回落更早一天（前前日是完整 48 根）。
    rows = older_full + prev_47 + full_today
    closes, meta = mod._mmacd_obs_series(rows, DAY, MOMENT, 96, 1)
    assert meta["prev_used"] is False and meta["prev_day"] == ""
    assert meta["bars_prev"] == 0 and meta["bars_today"] == 48
    assert len(closes) == 48

    # prev_seed=0：无视前日完整序列。
    rows = full_prev + full_today
    closes, meta = mod._mmacd_obs_series(rows, DAY, MOMENT, 96, 0)
    assert meta["prev_used"] is False and meta["prev_day"] == ""
    assert meta["bars_prev"] == 0 and len(closes) == 48

    # 无日期行只计当日、不计前日。
    closes, meta = mod._mmacd_obs_series(undated_rows, DAY, MOMENT, 48, 1)
    assert len(closes) == 1
    assert meta["bars_today"] == 1 and meta["bars_prev"] == 0
    assert meta["prev_day"] == "" and meta["last_label"] == "09:35"

    # 无任何 bar：last_label 为 "-"（不是空串），last_bar 为 None。
    closes, meta = mod._mmacd_obs_series([], DAY, MOMENT, 48, 1)
    assert closes == []
    assert meta["last_label"] == "-" and meta["last_bar"] is None
    assert meta["prev_used"] is False and meta["prev_day"] == ""

    # window 截尾：总根数 = bars_today + bars_prev。
    closes, meta = mod._mmacd_obs_series(full_prev + full_today, DAY,
                                         datetime(2026, 12, 24, 10, 2, 0), 20, 1)
    assert len(closes) == 20
    assert meta["bars_today"] + meta["bars_prev"] == len(closes)
    assert meta["bars_today"] == 6 and meta["bars_prev"] == 14

    # 无法解析时间戳的行跳过。
    closes, meta = mod._mmacd_obs_series(full_today[:5] + [{"ts": "garbage"}], DAY,
                                         MOMENT, 48, 1)
    assert len(closes) == 1

    # _n_shape_minute_series 委托等价（含 meta 六键）。
    for args in ((rows, DAY, MOMENT, 48, 1),
                 (full_prev + full_today, DAY, datetime(2026, 12, 24, 10, 2, 0), 20, 1),
                 (undated_rows, DAY, MOMENT, 48, 1),
                 ([], DAY, MOMENT, 48, 1)):
        assert mod._n_shape_minute_series(*args) == mod._mmacd_obs_series(*args)


# 3. kind 白名单矩阵（记录/消费两张独立白名单）。
def test_mmacd_obs_kind_enabled_matrix(mod):
    _set_params(mod, minute_macd_observe_enabled=0,
                minute_macd_observe_kinds=["dragon"],
                minute_macd_observe_consume_kinds=["dragon"])
    assert mod._mmacd_obs_kind_enabled("dragon") is False
    assert mod._mmacd_obs_kind_enabled("dragon", consume=True) is False

    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=[],
                minute_macd_observe_consume_kinds=[])
    assert mod._mmacd_obs_kind_enabled("dragon") is False

    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["dragon", "n_shape", 123, ""],
                minute_macd_observe_consume_kinds=[])
    assert mod._mmacd_obs_kind_enabled("dragon") is True
    assert mod._mmacd_obs_kind_enabled("double_bump") is False
    assert mod._mmacd_obs_kind_enabled(" dragon ") is True
    assert mod._mmacd_obs_kind_enabled("") is False
    assert mod._mmacd_obs_kind_enabled("DRAGON") is False
    assert mod._mmacd_obs_kind_enabled("dragon", consume=True) is False

    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["n_shape"],
                minute_macd_observe_consume_kinds=["dragon"])
    assert mod._mmacd_obs_kind_enabled("dragon") is False
    assert mod._mmacd_obs_kind_enabled("dragon", consume=True) is True
    assert mod._mmacd_obs_kind_enabled("n_shape", consume=True) is False


# 4. 默认关零副作用：取数/订阅/日志/summary/_STATE 全无变化。
def test_mmacd_obs_default_off_no_side_effects(mod, _restore):
    clock = _Clock()
    events = []
    ctxinfo = _SubscribeCtx(events)
    _set_params(mod, minute_macd_observe_enabled=0,
                minute_macd_observe_kinds=["dragon"])
    calls = _wire_fetch(mod, clock, fetch=_payload_1m())
    logs = _restore
    ctx = _ctx()
    before = copy.deepcopy(ctx)
    summary = _summary()
    mod._mmacd_obs_prepare(ctxinfo, "dragon", SYMBOL, ctx, MOMENT, None, summary)
    assert calls == [] and ctxinfo.calls == 0
    assert ctx == before
    assert "mmacd_obs" not in summary
    assert not [line for line in logs if "mmacd_obs" in line]
    for key in ("minute_macd_obs_cache", "minute_macd_obs_logged",
                "minute_macd_obs_log_day", "subbed_1m_today"):
        assert key not in mod._STATE, key
    # 开通用时原有 ctx 键不变化，只新增 _mmacd_obs；关回后不新增任何东西。
    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["dragon"])
    calls = _wire_fetch(mod, clock, fetch=_payload_1m())
    ctx2 = _ctx()
    mod._mmacd_obs_prepare(ctxinfo, "dragon", SYMBOL, ctx2, MOMENT, {"used": 0}, _summary())
    assert len(calls) == 1
    assert ctx2["bars"] == before["bars"] and ctx2["last_price"] == before["last_price"]
    assert set(ctx2.keys()) == set(before.keys()) | {"_mmacd_obs"}
    _set_params(mod, minute_macd_observe_enabled=0,
                minute_macd_observe_kinds=["dragon"])
    ctx3 = _ctx()
    mod._mmacd_obs_prepare(ctxinfo, "dragon", SYMBOL, ctx3, MOMENT, {"used": 0}, _summary())
    assert len(calls) == 1 and "_mmacd_obs" not in ctx3


# 5. ok 缓存命中/TTL/<=0 不复用/坏条目视为未命中并覆盖。
def test_mmacd_obs_ok_cache_ttl_hit(mod, _restore):
    logs = _restore
    clock = _Clock()
    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["dragon"],
                minute_macd_observe_cache_ttl_sec=60,
                minute_macd_observe_max_codes_per_round=8)
    cache_present_at_fetch = []

    def _fetch(ContextInfo, symbol, count):
        cache_present_at_fetch.append("minute_macd_obs_cache" in mod._STATE)
        return _payload_1m()

    calls = _wire_fetch(mod, clock, fetch=_fetch)
    assert "minute_macd_obs_cache" not in mod._STATE
    budget = {"used": 0}
    summary = _summary()
    ctx1 = _ctx()
    mod._mmacd_obs_prepare(_SubscribeCtx(), "dragon", SYMBOL, ctx1, MOMENT, budget, summary)
    assert cache_present_at_fetch == [False], "写入缓存前不得先建 day 容器"
    assert len(calls) == 1 and budget["used"] == 1
    assert ctx1["_mmacd_obs"]["state"] == "ok"
    assert mod._STATE["minute_macd_obs_cache"]["items"][SYMBOL]["state"] == "ok"
    assert math.isfinite(ctx1["_mmacd_obs"]["dif"])
    ok_lines = [line for line in logs if line.startswith("mmacd_obs kind=")]
    assert len(ok_lines) == 1

    # TTL 内：缓存命中，不取数不扣预算不重复日志；result cache_hit/fetched 标志正确。
    clock.now += 10.0
    calls[:] = []
    hit = mod._mmacd_obs_read(_SubscribeCtx(), "dragon", SYMBOL, MOMENT, budget)
    assert hit["state"] == "ok" and hit["cache_hit"] is True and hit["fetched"] is False
    assert hit["dif"] == ctx1["_mmacd_obs"]["dif"]
    assert calls == [] and budget["used"] == 1
    mod._mmacd_obs_prepare(_SubscribeCtx(), "dragon", SYMBOL, _ctx(), MOMENT, budget, summary)
    assert budget["used"] == 1 and len([l for l in logs if l.startswith("mmacd_obs kind=")]) == 1
    assert summary["mmacd_obs"]["cache_hit"] == 1
    assert summary["mmacd_obs"]["fetch"] == 1

    # TTL 过期：重新取数并覆盖缓存。
    clock.now += 61.0
    ctx3 = _ctx()
    mod._mmacd_obs_prepare(_SubscribeCtx(), "dragon", SYMBOL, ctx3, MOMENT, budget, summary)
    assert len(calls) == 1 and budget["used"] == 2
    assert ctx3["_mmacd_obs"]["state"] == "ok"
    assert mod._STATE["minute_macd_obs_cache"]["items"][SYMBOL]["at"] == clock.now
    assert len([l for l in logs if l.startswith("mmacd_obs kind=")]) == 1

    # cache_ttl_sec <= 0：每次重取，不复用缓存。
    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["dragon"],
                minute_macd_observe_cache_ttl_sec=0,
                minute_macd_observe_max_codes_per_round=8)
    calls[:] = []
    budget0 = {"used": 0}
    r1 = mod._mmacd_obs_read(_SubscribeCtx(), "dragon", SYMBOL, MOMENT, budget0)
    r2 = mod._mmacd_obs_read(_SubscribeCtx(), "dragon", SYMBOL, MOMENT, budget0)
    assert r1["state"] == "ok" and r2["state"] == "ok"
    assert r1["cache_hit"] is False and r2["cache_hit"] is False
    assert len(calls) == 2 and budget0["used"] == 2

    # 坏缓存条目（NaN/字符串/bool）视为未命中并覆盖为有效值。
    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["dragon"],
                minute_macd_observe_cache_ttl_sec=60,
                minute_macd_observe_max_codes_per_round=8)
    item = mod._STATE["minute_macd_obs_cache"]["items"][SYMBOL]
    for bad in (float("nan"), "0.5", True, None):
        item = mod._STATE["minute_macd_obs_cache"]["items"][SYMBOL]
        item["macd"]["dea"] = bad
        before = len(calls)
        res = mod._mmacd_obs_read(_SubscribeCtx(), "dragon", SYMBOL, MOMENT, {"used": 0})
        assert res["state"] == "ok" and res["cache_hit"] is False
        assert len(calls) == before + 1
        assert math.isfinite(res["dea"])
        item2 = mod._STATE["minute_macd_obs_cache"]["items"][SYMBOL]
        assert math.isfinite(item2["macd"]["dea"])


# 6. insufficient 短 TTL、不猜数；足够 min_bars 但 calc 返回 None 仍记 insufficient。
def test_mmacd_obs_insufficient_ttl_and_no_guess(mod, _restore):
    logs = _restore
    clock = _Clock()
    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["dragon"],
                minute_macd_observe_insufficient_ttl_sec=30)
    calls = _wire_fetch(mod, clock, fetch=_payload_1m(minutes=SHORT_MINUTES))
    budget = {"used": 0}
    res = mod._mmacd_obs_read(_SubscribeCtx(), "dragon", SYMBOL, MOMENT, budget)
    assert res["state"] == "insufficient"
    assert res["dif"] is None and res["dea"] is None and res["hist"] is None
    assert res["bars"] == 2 and res["cache_hit"] is False and res["fetched"] is True
    assert len(calls) == 1
    item = mod._STATE["minute_macd_obs_cache"]["items"][SYMBOL]
    assert item["state"] == "insufficient" and item["macd"] is None
    line = [l for l in logs if l.startswith("mmacd_obs kind=dragon")][0]
    assert "state=insufficient dif=- dea=- hist=-" in line
    assert "bars=2 " in line

    # 不足态缓存窗内命中，不取数。
    clock.now += 10.0
    hit = mod._mmacd_obs_read(_SubscribeCtx(), "dragon", SYMBOL, MOMENT, budget)
    assert hit["state"] == "insufficient" and hit["cache_hit"] is True
    assert hit["dif"] is None and hit["fetched"] is False
    assert len(calls) == 1
    assert mod._STATE["minute_macd_obs_cache"]["items"][SYMBOL]["macd"] is None

    # 过期后重取，此时给足根数 -> 转 ok。
    clock.now += 31.0
    mod._minute_bars_fetch_1m = lambda CI, s, c: (_payload_1m())
    res = mod._mmacd_obs_read(_SubscribeCtx(), "dragon", SYMBOL, MOMENT, budget)
    assert res["state"] == "ok" and res["cache_hit"] is False
    assert math.isfinite(res["dif"])

    # 序列够 min_bars 但 _mmacd_obs_calc 返回 None（slow-1+signal=58 > 48）仍记 insufficient。
    _clean_state(mod)
    logs.clear()
    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["dragon"],
                minute_macd_observe_fast=12, minute_macd_observe_slow=50,
                minute_macd_observe_signal=9, minute_macd_observe_min_bars=34)
    res = mod._mmacd_obs_read(_SubscribeCtx(), "dragon", SYMBOL, MOMENT, {"used": 0})
    assert res["state"] == "insufficient"
    assert res["dif"] is None and res["dea"] is None and res["hist"] is None
    assert res["bars"] == 48
    item = mod._STATE["minute_macd_obs_cache"]["items"][SYMBOL]
    assert item["state"] == "insufficient" and item["macd"] is None
    assert any("state=insufficient dif=- dea=- hist=-" in l for l in logs)


# 7. 预算上限、非法预算 fail-closed、浮动 used 写回 int、拒绝路径不建容器。
def test_mmacd_obs_budget_cap_and_no_cache_on_budget(mod, _restore):
    logs = _restore
    clock = _Clock()
    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["dragon"],
                minute_macd_observe_max_codes_per_round=2)
    calls = _wire_fetch(mod, clock, fetch=lambda CI, symbol, count: _payload_1m(symbol=symbol))

    # 非法预算 / 非 dict：absent，0 取数 0 订阅，不建缓存容器，不扣预算。
    for bad in (None, "bad", {"used": -1}, {"used": "x"}, {"used": 1.5},
                {"used": True}):
        res = mod._mmacd_obs_read(_SubscribeCtx(), "dragon", SYMBOL, MOMENT, bad)
        assert res["state"] == "absent", bad
        assert res["dif"] is None and res["cache_hit"] is False
        if isinstance(bad, dict):
            expect = ({"used": -1} if bad.get("used") == -1 and not isinstance(bad.get("used"), bool)
                      else {"used": "x"} if isinstance(bad.get("used"), str)
                      else {"used": 1.5} if bad.get("used") == 1.5
                      else {"used": True})
            assert bad == expect, bad
    assert calls == []
    assert "minute_macd_obs_cache" not in mod._STATE

    # 预算上限 2：前 2 只取数，第 3 只 budget 且不写缓存；新预算后可取。
    budget = {"used": 0}
    r1 = mod._mmacd_obs_read(_SubscribeCtx(), "dragon", "600001.SH", MOMENT, budget)
    r2 = mod._mmacd_obs_read(_SubscribeCtx(), "dragon", "600002.SH", MOMENT, budget)
    r3 = mod._mmacd_obs_read(_SubscribeCtx(), "dragon", "600003.SH", MOMENT, budget)
    assert r1["state"] == "ok" and r2["state"] == "ok" and r3["state"] == "budget"
    assert r3["dif"] is None and r3["bars"] == 0 and r3["src"] == "none"
    assert len(calls) == 2
    assert budget["used"] == 2 and type(budget["used"]) is int
    items = mod._STATE["minute_macd_obs_cache"]["items"]
    assert set(items.keys()) == {"600001.SH", "600002.SH"}
    assert "600003.SH" not in items
    assert any("state=budget" in l for l in logs)
    r3b = mod._mmacd_obs_read(_SubscribeCtx(), "dragon", "600003.SH", MOMENT, {"used": 0})
    assert r3b["state"] == "ok" and len(calls) == 3

    # budget["used"] 原为 float 0.0，放行后写回 int 1。
    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["dragon"],
                minute_macd_observe_max_codes_per_round=8)
    bfloat = {"used": 0.0}
    r4 = mod._mmacd_obs_read(_SubscribeCtx(), "dragon", "600004.SH", MOMENT, bfloat)
    assert r4["state"] == "ok"
    assert bfloat["used"] == 1 and type(bfloat["used"]) is int


# 8. max_codes_per_round <= 0 表示 0 次放行（与 n_shape D4 0=无上限刻意不同）。
def test_mmacd_obs_budget_zero_means_zero_fetches(mod):
    clock = _Clock()
    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["dragon"])
    calls = _wire_fetch(mod, clock, fetch=_payload_1m())
    ctxinfo = _SubscribeCtx()
    for limit in (0, -1):
        _set_params(mod, minute_macd_observe_enabled=1,
                    minute_macd_observe_kinds=["dragon"],
                    minute_macd_observe_max_codes_per_round=limit)
        budget = {"used": 0}
        res = mod._mmacd_obs_read(ctxinfo, "dragon", SYMBOL, MOMENT, budget)
        assert res["state"] == "budget"
        assert res["dif"] is None and calls == []
        assert budget["used"] == 0
        assert "minute_macd_obs_cache" not in mod._STATE
        assert ctxinfo.calls == 0

    # 对照：n_shape D4 的 max_codes_per_round=0 现状仍是无上限（limit>0 才检查）。
    _set_params(mod, minute_macd_observe_enabled=0,
                n_shape_d4_macd_enabled=1,
                n_shape_macd_max_codes_per_round=0)
    _d4_params(mod, n_shape_macd_max_codes_per_round=0)
    d4_budget = {"used": 0}
    got = mod._n_shape_minute_macd(_SubscribeCtx(), SYMBOL, MOMENT, d4_budget)
    assert got is not None and d4_budget["used"] == 1
    assert len(calls) >= 1


# 9. 取数回退链 payload/none、异常吞掉且不建缓存容器、预算不回退。
def test_mmacd_obs_fetch_fallback_payload_and_src(mod, _restore):
    logs = _restore
    clock = _Clock()
    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["dragon"],
                minute_macd_observe_max_codes_per_round=8)

    # (a) fetch_1m 抛异常：吞掉、warn 至多 1 次、不建/不写缓存容器、预算已放行不回退。
    _wire_fetch(mod, clock, fetch=RuntimeError("qmt down"), payload=_payload_1m())
    budget = {"used": 0}
    res = mod._mmacd_obs_read(_SubscribeCtx(), "dragon", SYMBOL, MOMENT, budget)
    assert res is None and budget["used"] == 1
    assert "minute_macd_obs_cache" not in mod._STATE
    res2 = mod._mmacd_obs_read(_SubscribeCtx(), "dragon", SYMBOL, MOMENT, budget)
    assert res2 is None and budget["used"] == 2
    warns = [l for l in logs if "minute macd observe failed" in l]
    assert len(warns) == 1
    assert "minute_macd_obs_cache" not in mod._STATE

    # (b) fetch_1m 返回 None，payload 回退成功 -> ok 且 src=payload。
    _clean_state(mod)
    logs.clear()
    calls = _wire_fetch(mod, clock, fetch=None, payload=_payload_1m())
    res = mod._mmacd_obs_read(_SubscribeCtx(), "dragon", SYMBOL, MOMENT, {"used": 0})
    assert res["state"] == "ok" and res["src"] == "payload"
    assert [c[0] for c in calls] == ["fetch_1m", "payload"]
    assert mod._STATE["minute_macd_obs_cache"]["items"][SYMBOL]["src"] == "payload"
    assert any("state=ok" in l and "src=payload" in l for l in logs)

    # (c) 两级皆 None -> insufficient，src=none，不编数据。
    _clean_state(mod)
    logs.clear()
    _wire_fetch(mod, clock, fetch=None, payload=None)
    res = mod._mmacd_obs_read(_SubscribeCtx(), "dragon", SYMBOL, MOMENT, {"used": 0})
    assert res["state"] == "insufficient" and res["src"] == "none"
    assert res["dif"] is None and res["bars"] == 0
    item = mod._STATE["minute_macd_obs_cache"]["items"][SYMBOL]
    assert item["state"] == "insufficient" and item["src"] == "none"
    assert any("state=insufficient dif=- dea=- hist=-" in l and "src=none" in l for l in logs)


# 10. 订阅每票每日幂等且在取数前；参数非法/预算拒绝/候选失败不订阅；per 异常吞掉仍取数。
def test_mmacd_obs_subscribe_once_per_day_before_fetch(mod):
    clock = _Clock()
    events = []
    ctxinfo = _SubscribeCtx(events)

    def _fetch(ContextInfo, symbol, count):
        events.append("fetch")
        return _payload_1m(day=DAY, symbol=symbol)

    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["dragon"],
                minute_macd_observe_cache_ttl_sec=60,
                minute_macd_observe_max_codes_per_round=8)
    mod._minute_bars_fetch_1m = _fetch
    mod._minute_bars_payload = lambda CI, s, c: None
    mod._now_ts = lambda: clock.now

    mod._mmacd_obs_prepare(ctxinfo, "dragon", SYMBOL, _ctx(), MOMENT, {"used": 0}, _summary())
    assert events == ["sub", "fetch"], "必须先订阅 1m 再取数"
    assert ctxinfo.calls == 1
    # 同票第二次命中缓存，不重复订阅/取数。
    mod._mmacd_obs_prepare(ctxinfo, "dragon", SYMBOL, _ctx(), MOMENT, {"used": 0}, _summary())
    assert events == ["sub", "fetch"] and ctxinfo.calls == 1
    # 另一只票首次订阅一次并取数。
    mod._mmacd_obs_prepare(ctxinfo, "dragon", "600001.SH", _ctx(), MOMENT, {"used": 0}, _summary())
    assert events == ["sub", "fetch", "sub", "fetch"] and ctxinfo.calls == 2
    # 跨日重置订阅账，重新订阅。
    next_day = datetime(2026, 12, 25, 15, 0, 0)
    mod._minute_bars_fetch_1m = lambda CI, s, c: (events.append("fetch") or _payload_1m(day="20261225", symbol=s))
    mod._mmacd_obs_prepare(ctxinfo, "dragon", SYMBOL, _ctx(), next_day, {"used": 0}, _summary())
    assert events[-2:] == ["sub", "fetch"] and ctxinfo.calls == 3
    assert mod._STATE["subbed_1m_today"]["day"] == "20261225"

    # 参数非法 / 预算拒绝 / 候选失败均不订阅不取数。
    calls_before = list(events)
    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["dragon"],
                minute_macd_observe_cache_ttl_sec=60,
                minute_macd_observe_max_codes_per_round=8,
                minute_macd_observe_fast=0)
    mod._mmacd_obs_prepare(ctxinfo, "dragon", "600002.SH", _ctx(), MOMENT, {"used": 0}, _summary())
    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["dragon"],
                minute_macd_observe_cache_ttl_sec=60,
                minute_macd_observe_max_codes_per_round=0)
    mod._mmacd_obs_prepare(ctxinfo, "dragon", "600002.SH", _ctx(), MOMENT, {"used": 0}, _summary())
    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["dragon"],
                minute_macd_observe_cache_ttl_sec=60,
                minute_macd_observe_max_codes_per_round=8)
    mod._mmacd_obs_prepare(ctxinfo, "dragon", "600002.SH", {"bars": []}, MOMENT, {"used": 0}, _summary())
    assert events == calls_before and ctxinfo.calls == 3

    # per 抛异常：仅吞掉订阅失败，仍尝试 fetch。
    _clean_state(mod)
    bad_ctx = _SubscribeCtx(raises=True)
    _wire_fetch(mod, clock, fetch=_payload_1m())
    mod._now_ts = lambda: clock.now
    res = mod._mmacd_obs_read(bad_ctx, "dragon", SYMBOL, MOMENT, {"used": 0})
    assert res["state"] == "ok"
    assert bad_ctx.calls >= 1


# 11. 参数非法 fail-closed：不取数/不订阅/不扣预算/不建缓存，记 insufficient。
def test_mmacd_obs_param_invalid_marks_insufficient(mod, _restore):
    logs = _restore
    clock = _Clock()
    events = []
    ctxinfo = _SubscribeCtx(events)
    calls = _wire_fetch(mod, clock, fetch=_payload_1m())
    invalid_overrides = [
        {"minute_macd_observe_fast": 0},
        {"minute_macd_observe_slow": 0},
        {"minute_macd_observe_signal": 0},
        {"minute_macd_observe_fast": 26, "minute_macd_observe_slow": 26},
        {"minute_macd_observe_window_bars": 0},
        {"minute_macd_observe_min_bars": 0},
        {"minute_macd_observe_fetch_count": 0},
    ]
    for over in invalid_overrides:
        _set_params(mod, minute_macd_observe_enabled=1,
                    minute_macd_observe_kinds=["dragon"], **over)
        budget = {"used": 0}
        summary = _summary()
        ctx = _ctx()
        mod._mmacd_obs_prepare(ctxinfo, "dragon", SYMBOL, ctx, MOMENT, budget, summary)
        assert ctx["_mmacd_obs"]["state"] == "insufficient", over
        assert ctx["_mmacd_obs"]["dif"] is None
        assert budget["used"] == 0
        assert summary["mmacd_obs"]["insufficient"] == 1
    assert calls == []
    assert ctxinfo.calls == 0
    assert "minute_macd_obs_cache" not in mod._STATE
    assert len([l for l in logs if l.startswith("mmacd_obs kind=")]) == 1
    assert len([l for l in logs if "invalid params" in l]) == 1


# 12. 日志去重键/跨日重置/字段顺序/汇总行 conditions。
def test_mmacd_obs_log_dedup_day_roll(mod, _restore):
    logs = _restore
    meta_zero = {"bars_today": 0, "bars_prev": 0, "prev_day": "",
                 "last_label": "-", "src": "none"}
    mod._mmacd_obs_log(DAY, "dragon", SYMBOL, "absent", 0, None, meta_zero)
    mod._mmacd_obs_log(DAY, "dragon", SYMBOL, "absent", 0, None, meta_zero)
    assert len(logs) == 1
    assert logs[0] == (
        "mmacd_obs kind=dragon symbol=600000 state=absent dif=- dea=- hist=- "
        "bars=0 bars_today=0 bars_prev=0 prev_day=- last=- src=none")
    mod._mmacd_obs_log(DAY, "n_shape", SYMBOL, "absent", 0, None, meta_zero)
    mod._mmacd_obs_log(DAY, "dragon", SYMBOL, "budget", 0, None, meta_zero)
    assert len(logs) == 3
    mod._mmacd_obs_log(DAY, "dragon", SYMBOL, "ok", 48,
                       {"dif": 0.123456, "dea": -0.5, "hist": 0.75},
                       {"bars_today": 48, "bars_prev": 0, "prev_day": "20261223",
                        "last_label": "15:00", "src": "fetch_1m"})
    assert logs[-1] == (
        "mmacd_obs kind=dragon symbol=600000 state=ok dif=0.1235 dea=-0.5000 "
        "hist=0.7500 bars=48 bars_today=48 bars_prev=0 prev_day=20261223 "
        "last=15:00 src=fetch_1m")
    # 跨日重置后同键再记一行。
    mod._mmacd_obs_log("20261225", "dragon", SYMBOL, "absent", 0, None, meta_zero)
    assert len([l for l in logs if "state=absent" in l]) == 3

    # 汇总行：total<=0/无键不输出；kinds 按字典序；空 kinds 省略段。
    logs.clear()
    mod._log_mmacd_obs_round({})
    mod._log_mmacd_obs_round({"mmacd_obs": {"total": 0, "kinds": {}}})
    assert logs == []
    mod._log_mmacd_obs_round({"mmacd_obs": {
        "total": 3, "ok": 2, "insufficient": 1, "absent": 0, "budget": 0,
        "cache_hit": 1, "fetch": 2, "kinds": {"n_shape": 2, "dragon": 1}, "rows": []}})
    assert logs[-1] == (
        "mmacd_obs_round total=3 ok=2 insufficient=1 absent=0 budget=0 "
        "cache_hit=1 fetch=2 kinds=dragon=1,n_shape=2")
    mod._log_mmacd_obs_round({"mmacd_obs": {
        "total": 1, "ok": 1, "insufficient": 0, "absent": 0, "budget": 0,
        "cache_hit": 0, "fetch": 0, "kinds": {}, "rows": []}})
    assert logs[-1] == (
        "mmacd_obs_round total=1 ok=1 insufficient=0 absent=0 budget=0 "
        "cache_hit=0 fetch=0")


# 13. summary 计数、32 条 rows 截断、外层异常兜底 absent 且只 warn 一次。
def test_mmacd_obs_summary_counts(mod, _restore):
    logs = _restore
    clock = _Clock()
    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["dragon"],
                minute_macd_observe_max_codes_per_round=1,
                minute_macd_observe_cache_ttl_sec=60)
    mod._minute_bars_fetch_1m = lambda CI, symbol, count: (
        _payload_1m(minutes=SHORT_MINUTES, symbol=symbol) if symbol == "600005.SH"
        else _payload_1m(symbol=symbol))
    mod._minute_bars_payload = lambda CI, s, c: None
    mod._now_ts = lambda: clock.now
    ctxinfo = _SubscribeCtx()

    # 预置一只缓存，供本轮命中（cache_hit=1）。
    pre = mod._mmacd_obs_read(ctxinfo, "dragon", "600001.SH", MOMENT, {"used": 0})
    assert pre["state"] == "ok"
    summary = _summary(placed=["x"], skipped=[{"reason": "r"}],
                       rule_abstain={"n_shape:x": 1}, rule_state={"n_shape": {"total": 1}})
    sentinel = copy.deepcopy(summary)
    budget = {"used": 0}
    mod._mmacd_obs_prepare(ctxinfo, "dragon", "600001.SH", _ctx(), MOMENT, budget, summary)
    mod._mmacd_obs_prepare(ctxinfo, "dragon", "600002.SH", _ctx(), MOMENT, budget, summary)
    mod._mmacd_obs_prepare(ctxinfo, "dragon", "600003.SH", _ctx(), MOMENT, budget, summary)
    mod._mmacd_obs_prepare(ctxinfo, "dragon", "600004.SH", {"bars": []}, MOMENT, budget, summary)
    # 预算已用 1/1，放开到 2 后取一只根数不足的票。
    mod.PARAMS["minute_macd_observe_max_codes_per_round"] = 2
    mod._mmacd_obs_prepare(ctxinfo, "dragon", "600005.SH", _ctx(), MOMENT, budget, summary)
    bucket = summary["mmacd_obs"]
    assert bucket["total"] == 5
    assert bucket["ok"] == 2
    assert bucket["insufficient"] == 1
    assert bucket["budget"] == 1
    assert bucket["absent"] == 1
    assert bucket["cache_hit"] == 1
    assert bucket["fetch"] == 2
    assert bucket["kinds"] == {"dragon": 5}
    assert len(bucket["rows"]) == 5
    for key in ("placed", "skipped", "rule_abstain", "rule_state"):
        assert summary[key] == sentinel[key]

    # rows 超过 32 条只计数不追加。
    cap_summary = _summary()
    for _ in range(40):
        mod._mmacd_obs_prepare(ctxinfo, "dragon", SYMBOL, {"bars": []}, MOMENT,
                               {"used": 0}, cap_summary)
    assert cap_summary["mmacd_obs"]["total"] == 40
    assert cap_summary["mmacd_obs"]["absent"] == 40
    assert len(cap_summary["mmacd_obs"]["rows"]) == 32

    # 外层异常（_mmacd_obs_read 抛错）：ctx 写 absent 同形、summary absent+1、warn 一次、无业务行。
    _clean_state(mod)
    logs.clear()
    def _boom(*args, **kwargs):
        raise RuntimeError("boom")
    mod._mmacd_obs_read = _boom
    err_ctx = _ctx()
    err_summary = _summary()
    mod._mmacd_obs_prepare(_SubscribeCtx(), "dragon", SYMBOL, err_ctx, MOMENT,
                           {"used": 0}, err_summary)
    assert err_ctx["_mmacd_obs"]["state"] == "absent"
    assert err_ctx["_mmacd_obs"]["kind"] == "dragon"
    assert err_ctx["_mmacd_obs"]["dif"] is None and err_ctx["_mmacd_obs"]["bars"] == 0
    assert err_summary["mmacd_obs"]["absent"] == 1
    assert len([l for l in logs if "prepare failed" in l]) == 1
    assert not [l for l in logs if l.startswith("mmacd_obs kind=")]

    # summary 结构损坏也走外层兜底：重建最小结构并记 absent=1。
    _restore_read = mod._mmacd_obs_read
    mod._mmacd_obs_read = lambda *a, **k: {
        "state": "ok", "dif": 0.1, "dea": 0.2, "hist": 0.3,
        "bars": 48, "bars_today": 48, "bars_prev": 0, "prev_day": "",
        "last_label": "15:00", "src": "fetch_1m", "cache_hit": False,
        "fetched": True}
    try:
        bad_summary = {"mmacd_obs": {"kinds": "bad"}}
        bad_ctx = _ctx()
        mod._mmacd_obs_prepare(_SubscribeCtx(), "dragon", SYMBOL, bad_ctx, MOMENT,
                               {"used": 0}, bad_summary)
        assert bad_ctx["_mmacd_obs"]["state"] == "absent"
        assert bad_summary["mmacd_obs"]["absent"] == 1
    finally:
        mod._mmacd_obs_read = _restore_read


# 14. 与 n_shape D4 缓存/预算/TTL/ctx 注入位/日志账完全隔离。
def test_mmacd_obs_isolated_from_n_shape_d4_cache_and_budget(mod, _restore):
    logs = _restore
    clock = _Clock()
    calls = _wire_fetch(mod, clock, fetch=_payload_1m())
    ctxinfo = _SubscribeCtx()
    ns_ctx_base = _ctx(last_bar_is_today=True, news_event_score=40.0,
                       news_event_state="positive")

    # 仅开通用（D4 关）。
    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["n_shape"])
    _d4_params(mod, n_shape_d4_macd_enabled=0)
    mod._STATE.pop("n_shape_macd_cache", None)
    gen_ctx = copy.deepcopy(ns_ctx_base)
    mod._mmacd_obs_prepare(ctxinfo, "n_shape", SYMBOL, gen_ctx, MOMENT, {"used": 0}, _summary())
    assert "minute_macd_obs_cache" in mod._STATE
    assert "n_shape_macd_cache" not in mod._STATE
    assert "minute_macd_dif" not in gen_ctx and "minute_macd_state" not in gen_ctx
    assert set(mod._STATE["minute_macd_obs_cache"]["items"][SYMBOL]["macd"].keys()) == {
        "dif", "dea", "hist"}
    assert any(l.startswith("mmacd_obs ") for l in logs)
    assert not any(l.startswith("n_shape_macd ") for l in logs)

    # 仅开 D4（通用关）。
    _clean_state(mod)
    logs.clear()
    calls[:] = []
    _set_params(mod, minute_macd_observe_enabled=0,
                minute_macd_observe_kinds=["n_shape"])
    _d4_params(mod, n_shape_d4_macd_enabled=1)
    d4_ctx = copy.deepcopy(ns_ctx_base)
    mod._n_shape_minute_macd_prepare(ctxinfo, SYMBOL, d4_ctx, MOMENT, {"used": 0})
    assert "n_shape_macd_cache" in mod._STATE
    assert "minute_macd_obs_cache" not in mod._STATE
    assert "minute_macd_dif" in d4_ctx and "_mmacd_obs" not in d4_ctx
    assert mod._mmacd_obs_enabled() is False
    assert any(l.startswith("n_shape_macd ") for l in logs)
    assert not any(l.startswith("mmacd_obs") for l in logs)

    # 两者同开：各自缓存/TTL/预算独立，条目 macd 键名不同。
    _clean_state(mod)
    logs.clear()
    calls[:] = []
    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["n_shape"],
                minute_macd_observe_cache_ttl_sec=60,
                minute_macd_observe_max_codes_per_round=8)
    _d4_params(mod, n_shape_d4_macd_enabled=1, n_shape_macd_cache_ttl_sec=300)
    gen_budget, d4_budget = {"used": 0}, {"used": 0}
    both_ctx = copy.deepcopy(ns_ctx_base)
    mod._mmacd_obs_prepare(ctxinfo, "n_shape", SYMBOL, both_ctx, MOMENT, gen_budget, _summary())
    mod._n_shape_minute_macd_prepare(ctxinfo, SYMBOL, both_ctx, MOMENT, d4_budget)
    assert len(calls) == 2
    assert gen_budget["used"] == 1 and d4_budget["used"] == 1
    gen_item = mod._STATE["minute_macd_obs_cache"]["items"][SYMBOL]
    d4_item = mod._STATE["n_shape_macd_cache"]["items"][SYMBOL]
    assert set(gen_item["macd"].keys()) == {"dif", "dea", "hist"}
    assert set(d4_item["macd"].keys()) == {"dif", "dea", "bar"}
    assert len(mod._STATE["minute_macd_obs_cache"]["items"]) == 1
    assert len(mod._STATE["n_shape_macd_cache"]["items"]) == 1

    # 改通用 TTL=0 只让通用重取，D4 仍命中自己 300s 缓存。
    mod.PARAMS["minute_macd_observe_cache_ttl_sec"] = 0
    calls[:] = []
    r = mod._mmacd_obs_read(ctxinfo, "n_shape", SYMBOL, MOMENT, {"used": 0})
    assert r["state"] == "ok" and len(calls) == 1
    d4_again = mod._n_shape_minute_macd(ctxinfo, SYMBOL, MOMENT, {"used": 0})
    assert d4_again is not None and len(calls) == 1

    # 清空 D4 账不影响通用账（还剩 TTL>0 时命中）。
    mod.PARAMS["minute_macd_observe_cache_ttl_sec"] = 60
    mod._STATE.pop("n_shape_macd_cache", None)
    calls[:] = []
    r2 = mod._mmacd_obs_read(ctxinfo, "n_shape", SYMBOL, MOMENT, {"used": 0})
    assert r2["state"] == "ok" and r2["cache_hit"] is True
    assert calls == []


# 15. 通用观察开/关时 n_shape 既有规则评分/命中/跳过原因完全一致。
def test_n_shape_score_unchanged_when_generic_on(mod):
    def _run(generic_on, d4_on, inject_d4):
        base = json.loads(json.dumps(mod.PARAMS))
        base.update(copy.deepcopy(DEFAULTS))
        base.update({
            "minute_macd_observe_enabled": 1 if generic_on else 0,
            "minute_macd_observe_kinds": ["n_shape"] if generic_on else [],
        })
        if d4_on:
            base.update({
                "n_shape_d4_macd_enabled": 1,
                "n_shape_macd_fast": 12, "n_shape_macd_slow": 26,
                "n_shape_macd_signal": 9, "n_shape_macd_window_bars": 48,
                "n_shape_macd_min_bars": 34, "n_shape_macd_cache_ttl_sec": 300,
                "n_shape_macd_max_codes_per_round": 8, "n_shape_macd_fetch_count": 300,
            })
        ctx = _ns_rules.base_ctx()
        if inject_d4:
            ctx["minute_macd_dif"] = 0.15
            ctx["minute_macd_dea"] = 0.10
            ctx["minute_macd_state"] = "present"
        if generic_on:
            ctx["_mmacd_obs"] = {"kind": "n_shape", "state": "ok",
                                 "dif": 0.9, "dea": 0.1, "hist": 1.6,
                                 "bars": 48, "bars_today": 48, "bars_prev": 0,
                                 "prev_day": "", "last_label": "15:00",
                                 "src": "fetch_1m"}
        hit = mod.rule_n_shape(base, ctx)
        return hit, ctx.get("_n_shape_skip")

    off_hit, off_skip = _run(False, False, False)
    on_hit, on_skip = _run(True, False, False)
    assert off_hit == on_hit and off_skip == on_skip

    d4_off_hit, d4_off_skip = _run(False, True, True)
    d4_gen_hit, d4_gen_skip = _run(True, True, True)
    assert d4_off_hit == d4_gen_hit and d4_off_skip == d4_gen_skip


# 16. 静态锁：规则模块零引用、ctx 注入位只允许 prepare/consume、prepare 不碰 D4 键、handlebar 顺序。
def test_rule_modules_never_reference_mmacd_obs(mod):
    host_path = os.path.join(GATEWAY, "qmt_internal_strategy.py")
    host_src = open(host_path, "r", encoding="utf-8").read()
    for path in glob.glob(os.path.join(GATEWAY, "rules_*.py")):
        text = open(path, "r", encoding="utf-8").read()
        assert "_mmacd_obs" not in text, path
    ns_src = open(os.path.join(GATEWAY, "rules_nshape.py"), "r", encoding="utf-8").read()
    assert "minute_macd_observe" not in ns_src
    assert "mmacd_obs" not in ns_src

    tree = ast.parse(host_src)
    funcs = {node.name: node for node in ast.walk(tree)
             if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef))}
    allowed = {"_mmacd_obs_prepare", "_mmacd_obs_consume"}

    class _Visitor(ast.NodeVisitor):
        def __init__(self):
            self.stack = []
            self.hits = []

        def visit_FunctionDef(self, node):
            self.stack.append(node.name)
            self.generic_visit(node)
            self.stack.pop()

        visit_AsyncFunctionDef = visit_FunctionDef

        def visit_Subscript(self, node):
            if isinstance(node.value, ast.Name) and node.value.id == "ctx":
                sl = node.slice
                if isinstance(sl, ast.Constant) and sl.value == "_mmacd_obs":
                    self.hits.append((self.stack[-1] if self.stack else "", node.lineno))
            self.generic_visit(node)

        def visit_Call(self, node):
            if (isinstance(node.func, ast.Attribute) and node.func.attr == "get"
                    and isinstance(node.func.value, ast.Name)
                    and node.func.value.id == "ctx" and node.args
                    and isinstance(node.args[0], ast.Constant)
                    and node.args[0].value == "_mmacd_obs"):
                self.hits.append((self.stack[-1] if self.stack else "", node.lineno))
            self.generic_visit(node)

    visitor = _Visitor()
    visitor.visit(tree)
    assert visitor.hits, "必须找到 prepare/consume 的 ctx 访问"
    for name, lineno in visitor.hits:
        assert name in allowed, (name, lineno)

    prepare_src = ast.get_source_segment(host_src, funcs["_mmacd_obs_prepare"])
    assert "minute_macd_" not in prepare_src

    # §PROTECTIVE-WATERLINE 2026-12-29：summary 读数收口到 _log_round_summary
    # （full/slice/held 三轮共用），顺序锁仍要求 rule_state 先于 mmacd_obs，
    # 且 handlebar 必须调用这个收口函数（不得绕开）。
    summary_src = ast.get_source_segment(host_src, funcs["_log_round_summary"])
    pos_state = summary_src.find("_log_rule_state_readouts(summary)")
    pos_mmacd = summary_src.find("_log_mmacd_obs_round(summary)")
    assert pos_state != -1 and pos_mmacd != -1 and pos_state < pos_mmacd
    handle_src = ast.get_source_segment(host_src, funcs["handlebar"])
    assert "_log_round_summary(" in handle_src


# 17. consume 第二白名单 fail-closed：不匹配/非 ok/坏数值一律 None，返回副本。
def test_mmacd_obs_consume_fail_closed(mod):
    good = {"kind": "dragon", "state": "ok", "dif": 0.1, "dea": 0.2, "hist": 0.3,
            "bars": 48, "bars_today": 48, "bars_prev": 0, "prev_day": "",
            "last_label": "15:00", "src": "fetch_1m"}

    _set_params(mod, minute_macd_observe_enabled=0,
                minute_macd_observe_kinds=["dragon"],
                minute_macd_observe_consume_kinds=["dragon"])
    assert mod._mmacd_obs_consume("dragon", {"_mmacd_obs": dict(good)}) is None

    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["dragon"],
                minute_macd_observe_consume_kinds=[])
    assert mod._mmacd_obs_consume("dragon", {"_mmacd_obs": dict(good)}) is None

    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=[],
                minute_macd_observe_consume_kinds=["dragon"])
    ctx = {"_mmacd_obs": dict(good)}
    got = mod._mmacd_obs_consume("dragon", ctx)
    assert got == {"dif": 0.1, "dea": 0.2, "hist": 0.3}
    got["dif"] = 999.0
    assert ctx["_mmacd_obs"]["dif"] == 0.1

    # 通用观察的消费端只认白名单 kind，其余一律 fail-closed。
    for bad_kind in ("n_shape", "double_bump"):
        ctx_bad = {"_mmacd_obs": dict(good, kind=bad_kind)}
        assert mod._mmacd_obs_consume("dragon", ctx_bad) is None
    for state in ("insufficient", "absent", "budget"):
        assert mod._mmacd_obs_consume(
            "dragon", {"_mmacd_obs": dict(good, state=state)}) is None
    for key in ("dif", "dea", "hist"):
        for bad in (None, True, False, "0.1", float("nan"), float("inf"), float("-inf")):
            obs = dict(good)
            obs[key] = bad
            assert mod._mmacd_obs_consume("dragon", {"_mmacd_obs": obs}) is None, (key, bad)
        obs = dict(good)
        obs.pop(key)
        assert mod._mmacd_obs_consume("dragon", {"_mmacd_obs": obs}) is None
    assert mod._mmacd_obs_consume("dragon", None) is None
    assert mod._mmacd_obs_consume("dragon", {}) is None


# 18. 宿主纯 ASCII、键台账与烘参 JSON 双向一致、规则模块无新键。
def test_ascii_and_param_ledger(mod):
    host_path = os.path.join(GATEWAY, "qmt_internal_strategy.py")
    raw = open(host_path, "rb").read()
    assert all(byte < 128 for byte in raw)

    # 参数键台账必须与烘参 JSON 的 13 个 minute_macd_observe_* 键双向一致。
    ledger = mod._MMACD_OBS_PARAM_KEYS
    assert isinstance(ledger, tuple) and len(ledger) == 13 and len(set(ledger)) == 13
    params_path = os.path.join(GATEWAY, "local_executor_params.json")
    with open(params_path, "r", encoding="utf-8") as fh:
        params = json.load(fh)["params"]
    json_keys = {k for k in params if k.startswith("minute_macd_observe_")}
    assert json_keys == set(ledger)
    expected = {
        "minute_macd_observe_enabled": 0,
        "minute_macd_observe_kinds": [],
        "minute_macd_observe_consume_kinds": [],
        "minute_macd_observe_fast": 12,
        "minute_macd_observe_slow": 26,
        "minute_macd_observe_signal": 9,
        "minute_macd_observe_window_bars": 48,
        "minute_macd_observe_min_bars": 34,
        "minute_macd_observe_cache_ttl_sec": 60,
        "minute_macd_observe_insufficient_ttl_sec": 30,
        "minute_macd_observe_fetch_count": 480,
        "minute_macd_observe_prev_day_seed": 1,
        "minute_macd_observe_max_codes_per_round": 8,
    }
    for key, want in expected.items():
        assert params[key] == want, key

    pat = re.compile(r"minute_macd_observe_[a-z0-9_]+")
    src_text = raw.decode("ascii")
    assert set(pat.findall(src_text)) <= set(ledger)
    artifact_path = getattr(mod, "_TEST_ARTIFACT_PATH", "")
    assert artifact_path and os.path.exists(artifact_path)
    artifact_text = open(artifact_path, "r", encoding="ascii").read()
    assert set(pat.findall(artifact_text)) <= set(ledger)
    for path in glob.glob(os.path.join(GATEWAY, "rules_*.py")):
        assert "minute_macd_observe" not in open(path, "r", encoding="utf-8").read(), path


# 19. 关态恢复零读取/零订阅/零日志（不是只清缓存）。
def test_disable_restores_no_reads(mod, _restore):
    logs = _restore
    clock = _Clock()
    events = []
    ctxinfo = _SubscribeCtx(events)
    calls = _wire_fetch(mod, clock, fetch=_payload_1m())
    _set_params(mod, minute_macd_observe_enabled=1,
                minute_macd_observe_kinds=["dragon"],
                minute_macd_observe_cache_ttl_sec=60,
                minute_macd_observe_max_codes_per_round=8)
    mod._mmacd_obs_prepare(ctxinfo, "dragon", SYMBOL, _ctx(), MOMENT, {"used": 0}, _summary())
    assert len(calls) == 1 and ctxinfo.calls == 1
    log_count = len(logs)

    _set_params(mod, minute_macd_observe_enabled=0,
                minute_macd_observe_kinds=["dragon"],
                minute_macd_observe_cache_ttl_sec=60,
                minute_macd_observe_max_codes_per_round=8)
    clock.now += 1000.0
    ctx2 = _ctx()
    summary2 = _summary()
    mod._mmacd_obs_prepare(ctxinfo, "dragon", SYMBOL, ctx2, MOMENT, {"used": 0}, summary2)
    mod._mmacd_obs_prepare(ctxinfo, "dragon", "600001.SH", _ctx(), MOMENT, {"used": 0}, summary2)
    assert len(calls) == 1 and ctxinfo.calls == 1
    assert len(logs) == log_count
    assert "_mmacd_obs" not in ctx2 and "mmacd_obs" not in summary2
    assert mod._mmacd_obs_enabled() is False
