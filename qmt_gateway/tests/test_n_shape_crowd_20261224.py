#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§NSHAPE-EVENT-QUANT P2-③ 2026-12-24：n_shape 拥挤度灰度参数行为锁。

覆盖方案 §10.3.4 的七组断言：

  1. 默认 n_shape_crowd_enabled=0：纯函数与 sizing_cap 原样透传、无新日志；
  2. enabled=1 + max_order_amount：仅 kind=n_shape 的 new/add 压到 min，只缩不放；
  3. daily_cap：仅 n_shape new 累计、北京日切换清零、达到/剩余额度固定 reason、
     拒绝时 _place 不调用、record_placed 只在 if ok: 后记账且异常不阻断；
  4. block_windows：北京时间半开 [start,end)、跨午夜、非法窗口静默忽略不崩；
  5. 特权回归：_PRIVILEGED_KINDS 三键、_ramp_exempt/_pattern_pool_exempt/sizing_cap
     ramp 与 T 池读数不变；
  6. floor_topup 兼容：crowd 压到 floor 以下时清除 floor_topup 前缀、后续按既有
     失败原因拒单不绕过 crowd 帽；sizing_cap 调用形状未变；
  7. 纯 ASCII 校验、参数台账/烘参四键在册且默认 0/0/0/[]、rules_sizing 不含 crowd。
"""

import importlib.util
import json
import os
import sys

import pytest

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(os.path.dirname(HERE))
GATEWAY_DIR = os.path.join(REPO, "qmt_gateway")
sys.path.insert(0, HERE)
sys.path.insert(0, GATEWAY_DIR)

import test_carrier_replay_20261110 as _replay  # noqa: E402

DAY = "20261224"
NEXT_DAY = "20261225"
SYM = "600000.SH"


@pytest.fixture(scope="module")
def mod():
    out_dir = _replay.tempfile.mkdtemp()
    rc, log, path = _replay.build_sandbox(out_dir)
    assert rc == 0, log[-1200:]
    spec = importlib.util.spec_from_file_location("n_shape_crowd_mod", path)
    m = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(m)
    # 2026-12-31 三腿全开后，本拥挤度接线夹具按 legacy 口径钉住执行腿，
    # 确保断言只测 crowd 限流本身（执行价/热度/离场各自有专测）。
    for key in ("idle_exit_cfg", "vwap_fill_cfg", "signal_heat_cfg"):
        m.PARAMS[key] = dict((m.PARAMS.get(key) or {}), enabled=False)
    return m


@pytest.fixture(autouse=True)
def _restore(mod, monkeypatch):
    saved_params = dict(mod.PARAMS)
    saved_state = dict(mod._STATE)
    mod._STATE["warned"] = {}
    mod._STATE.pop("n_shape_crowd_day", None)
    mod._STATE.pop("pattern_pool", None)
    mod._log = lambda *a, **k: None
    yield
    mod.PARAMS.clear()
    mod.PARAMS.update(saved_params)
    mod._STATE.clear()
    mod._STATE.update(saved_state)


def _moment(hh, mm, day=DAY):
    from datetime import datetime
    return datetime(int(day[:4]), int(day[4:6]), int(day[6:]), hh, mm, 0)


def _stub_caps(mod, per_trade=20000.0, cash=100000.0, capture=None, pool_room=None):
    """Stub sizing_cap 的外部读数：只看 crowd 接线本身的收窄效果。"""

    def _sizing_view(ctx, positions, pending=None):
        return {
            "cash": float(cash), "equity": float(cash), "total_asset": float(cash),
            "last_price": 10.0, "positions_live": [], "t_buy_leg_value": 0.0,
            "t_sell_leg_value": 0.0, "side_time_ramp": 1.0,
        }

    def _buy_size_caps(params, sized):
        if capture is not None:
            capture.update(sized)
        caps = {"per_trade": float(per_trade), "cash": float(cash)}
        if pool_room is not None:
            sized["pattern_pool_room"] = float(pool_room)
        return caps

    mod._sizing_view = _sizing_view
    mod.buy_size_caps = _buy_size_caps
    mod.side_target_multiplier = lambda p, s, intent: 1.0
    mod._flow_blend_for = lambda *a: 1.0
    mod.side_style_weight = lambda *a: 1.0
    mod.combine_side_weight = lambda p, b, s: b


def _stub_buy_place(mod, place_ok=True, place_calls=None):
    """Stub _run_round_buy_place 的外围依赖（仓位表/篮子/重试/下单）。"""
    calls = place_calls if place_calls is not None else []

    def _place(ctx, signal):
        calls.append(dict(signal))
        return (bool(place_ok), "ok" if place_ok else "rejected")

    mod._bucket_view = lambda *a, **k: {"industry_known": True, "cluster_set": True}
    mod.rule_cash_ok = lambda p, c, a: True
    mod.rule_amount_cap_ok = lambda p, a: True
    mod._probe_cash_due = lambda: False
    mod._buy_retry_gate = lambda day, sym, price, orders=None: ""
    mod._buy_retry_record = lambda *a, **k: None
    mod._open_buys_record = lambda *a, **k: None
    mod._place = _place
    return calls


def _call_buy_place(mod, signal=None, intent="new"):
    sig = signal or {
        "kind": "n_shape", "amount": 20000.0, "price": 10.0,
        "qty": 2000, "entry_style": "left",
    }
    summary = {"skipped": [], "placed": [], "sized": []}
    pending_rows = []
    cash = mod._run_round_buy_place(
        None, SYM, {"last_price": 10.0, "entry_style": "left"}, dict(sig),
        "NS600000", 10.0, DAY, summary, [], {}, pending_rows, 100000.0,
        100000.0, intent, False)
    return summary, cash, pending_rows


def test_default_disabled_passthrough(mod):
    """组1：默认关时纯函数原样透传、sizing_cap 返回原金额/原 note、无 crowd 日志。"""
    assert mod.PARAMS.get("n_shape_crowd_enabled") == 0
    p = dict(mod.PARAMS)
    for intent in ("new", "add", "t_leg", "reduce"):
        got = mod._n_shape_crowd_apply(
            p, 20000.0, intent, "n_shape", DAY, "10:00",
            {"day": DAY, "placed": 999999.0})
        assert got == (20000.0, ""), (intent, got)
    mod._STATE.pop("n_shape_crowd_day", None)
    mod._n_shape_crowd_record_placed(DAY, 10000.0)
    assert "n_shape_crowd_day" not in mod._STATE

    logs = []
    mod._log = lambda text: logs.append(text)
    _stub_caps(mod, per_trade=20000.0, cash=100000.0)
    mod.PARAMS["sizing_enabled"] = True
    mod.PARAMS["min_order_amount"] = 10000.0
    mod.PARAMS["lot_size"] = 100
    mod._STATE["round_moment"] = _moment(10, 0)
    amt, why, note = mod.sizing_cap({}, {}, "new", None, "n_shape")
    assert amt == 20000.0 and why == "" and note == "per_trade=20000", (amt, why, note)
    assert not any("crowd" in t for t in logs), logs


def test_max_order_amount_only_narrows(mod):
    """组2：max_order_amount 只压 n_shape 的 new/add，其他战法与 intent 原样。"""
    p = dict(mod.PARAMS)
    p.update({
        "n_shape_crowd_enabled": 1,
        "n_shape_crowd_max_order_amount": 12000.0,
        "n_shape_crowd_daily_cap": 0.0,
        "n_shape_crowd_block_windows": [],
    })
    assert mod._n_shape_crowd_apply(p, 20000.0, "new", "n_shape", DAY, "10:00", None) == (12000.0, "")
    assert mod._n_shape_crowd_apply(p, 8000.0, "new", "n_shape", DAY, "10:00", None) == (8000.0, "")
    assert mod._n_shape_crowd_apply(p, 20000.0, "add", "n_shape", DAY, "10:00", None) == (12000.0, "")
    for kind in ("dragon", "double_bump", "momentum", "", None):
        assert mod._n_shape_crowd_apply(p, 20000.0, "new", kind, DAY, "10:00", None) == (20000.0, ""), kind
    for intent in ("t_leg", "reduce"):
        assert mod._n_shape_crowd_apply(p, 20000.0, intent, "n_shape", DAY, "10:00", None) == (20000.0, ""), intent
    assert mod._n_shape_crowd_apply(p, None, "new", "n_shape", DAY, "10:00", None) == (None, "")

    # sizing_cap 接线：n_shape new 被压到 12000 且 note 为 crowd_cap（清掉旧 binding note）。
    _stub_caps(mod, per_trade=20000.0, cash=100000.0)
    mod.PARAMS.update(p)
    mod.PARAMS.update({"sizing_enabled": True, "min_order_amount": 10000.0, "lot_size": 100})
    mod._STATE["round_moment"] = _moment(10, 0)
    amt, why, note = mod.sizing_cap({}, {}, "new", None, "n_shape")
    assert amt == 12000.0 and why == "" and note == "crowd_cap=12000", (amt, why, note)
    # 其他战法不受影响
    amt2, why2, note2 = mod.sizing_cap({}, {}, "new", None, "dragon")
    assert amt2 == 20000.0 and why2 == "" and note2 == "per_trade=20000", (amt2, why2, note2)
    # add 只吃单笔帽，返回契约仍是 (amount, "", "")
    amt3, why3, note3 = mod.sizing_cap({}, {}, "add", None, "n_shape")
    assert amt3 == 12000.0 and why3 == "" and note3 == "", (amt3, why3, note3)
    # t_leg 完全豁免 crowd
    amt4, why4, note4 = mod.sizing_cap({}, {}, "t_leg", None, "n_shape")
    assert amt4 == 20000.0 and why4 == "" and note4 == "", (amt4, why4, note4)


def test_daily_cap_accumulates_and_day_rolls(mod, monkeypatch):
    """组3：daily_cap 纯函数只读 state、北京日切换清零、溢出固定 reason。"""
    monkeypatch.setenv("TZ", "UTC")
    p = dict(mod.PARAMS)
    p.update({
        "n_shape_crowd_enabled": 1,
        "n_shape_crowd_max_order_amount": 0.0,
        "n_shape_crowd_daily_cap": 10000.0,
        "n_shape_crowd_block_windows": [],
    })
    state = {"day": DAY, "placed": 4000.0}
    assert mod._n_shape_crowd_apply(p, 8000.0, "new", "n_shape", DAY, "10:00", state) == (6000.0, "")
    assert state == {"day": DAY, "placed": 4000.0}, "state 必须只读"
    assert mod._n_shape_crowd_apply(
        p, 8000.0, "new", "n_shape", DAY, "10:00",
        {"day": DAY, "placed": 10000.0}) == (None, "crowd_daily_cap")
    # 北京日切换：旧日 state 不参与今日累计
    assert mod._n_shape_crowd_apply(
        p, 8000.0, "new", "n_shape", NEXT_DAY, "09:35",
        {"day": DAY, "placed": 10000.0}) == (8000.0, "")
    # add 不吃 daily_cap
    assert mod._n_shape_crowd_apply(
        p, 8000.0, "add", "n_shape", DAY, "10:00",
        {"day": DAY, "placed": 10000.0}) == (8000.0, "")

    # record_placed：同日累加、跨日重置、禁用/空日/非正数忽略、异常吞掉。
    mod.PARAMS.update(p)
    mod._STATE.pop("n_shape_crowd_day", None)
    mod._n_shape_crowd_record_placed(DAY, 3000.0)
    mod._n_shape_crowd_record_placed(DAY, 2000.0)
    assert mod._STATE["n_shape_crowd_day"] == {"day": DAY, "placed": 5000.0}
    mod._n_shape_crowd_record_placed(NEXT_DAY, 1000.0)
    assert mod._STATE["n_shape_crowd_day"] == {"day": NEXT_DAY, "placed": 1000.0}
    mod._n_shape_crowd_record_placed(NEXT_DAY, 0.0)
    mod._n_shape_crowd_record_placed("", 100.0)
    assert mod._STATE["n_shape_crowd_day"] == {"day": NEXT_DAY, "placed": 1000.0}

    class _Boom(dict):
        def get(self, *a, **k):
            raise RuntimeError("boom")

    mod._STATE["n_shape_crowd_day"] = _Boom()
    mod._n_shape_crowd_record_placed(DAY, 100.0)  # 不得抛出

    mod.PARAMS["n_shape_crowd_enabled"] = 0
    mod._STATE.pop("n_shape_crowd_day", None)
    mod._n_shape_crowd_record_placed(DAY, 100.0)
    assert "n_shape_crowd_day" not in mod._STATE


def test_daily_cap_rejects_before_place_and_records_after_ok(mod, monkeypatch):
    """组3（接线）：拒绝时 _place 不调用；成交后只在 ok 分支记账实际金额。"""
    monkeypatch.setenv("TZ", "UTC")
    _stub_caps(mod, per_trade=50000.0, cash=50000.0)
    calls = _stub_buy_place(mod, place_ok=True)
    mod.PARAMS.update({
        "sizing_enabled": True, "min_order_amount": 10000.0, "lot_size": 100,
        "min_open_lots": 0, "n_shape_crowd_enabled": 1,
        "n_shape_crowd_max_order_amount": 0.0, "n_shape_crowd_daily_cap": 5000.0,
        "n_shape_crowd_block_windows": [],
    })
    mod._STATE["round_moment"] = _moment(10, 0)
    mod._STATE.update({
        "buy_amounts": {}, "sent": set(), "buy_intents": set(),
        "n_shape_crowd_day": {"day": DAY, "placed": 5000.0},
    })
    summary, _cash, _pending = _call_buy_place(mod)
    reasons = [x["reason"] for x in summary["skipped"]]
    assert "crowd_daily_cap" in reasons, summary
    assert summary["placed"] == [] and calls == [], "被 crowd 拒单后不得调用 _place"
    assert mod._STATE["n_shape_crowd_day"] == {"day": DAY, "placed": 5000.0}

    # 额度足够：真实 sizing_cap 给 15000，lot 截断后 1500 股 = 15000，成交后记账。
    mod.PARAMS["n_shape_crowd_daily_cap"] = 100000.0
    _stub_caps(mod, per_trade=15000.0, cash=50000.0)
    mod._STATE["buy_amounts"] = {}
    mod._STATE["sent"] = set()
    mod._STATE["buy_intents"] = set()
    mod._STATE["n_shape_crowd_day"] = {"day": DAY, "placed": 0.0}
    calls.clear()
    summary2, _cash2, _pending2 = _call_buy_place(mod)
    assert summary2["placed"], summary2
    assert len(calls) == 1 and calls[0]["qty"] == 1500, calls
    assert mod._STATE["n_shape_crowd_day"] == {"day": DAY, "placed": 15000.0}

    # _place 失败不得记账。
    _stub_buy_place(mod, place_ok=False, place_calls=calls)
    mod._STATE["buy_amounts"] = {}
    mod._STATE["sent"] = set()
    mod._STATE["buy_intents"] = set()
    mod._STATE["n_shape_crowd_day"] = {"day": DAY, "placed": 0.0}
    summary3, _cash3, _pending3 = _call_buy_place(mod)
    assert summary3["placed"] == []
    assert mod._STATE["n_shape_crowd_day"] == {"day": DAY, "placed": 0.0}


def test_block_windows_half_open_beijing_and_invalid(mod, monkeypatch):
    """组4：北京时间半开窗口、跨午夜、TZ=UTC 仍按注入北京时刻、畸形窗口静默忽略。"""
    monkeypatch.setenv("TZ", "UTC")
    p = dict(mod.PARAMS)
    p.update({
        "n_shape_crowd_enabled": 1,
        "n_shape_crowd_max_order_amount": 0.0,
        "n_shape_crowd_daily_cap": 0.0,
        "n_shape_crowd_block_windows": [["09:30", "10:00"]],
    })
    assert mod._n_shape_crowd_apply(p, 20000.0, "new", "n_shape", DAY, "09:59", None) == (None, "crowd_window_block")
    assert mod._n_shape_crowd_apply(p, 20000.0, "new", "n_shape", DAY, "10:00", None) == (20000.0, "")
    assert mod._n_shape_crowd_apply(p, 20000.0, "new", "n_shape", DAY, "08:00", None) == (20000.0, "")
    for intent in ("add", "t_leg", "reduce"):
        assert mod._n_shape_crowd_apply(p, 20000.0, intent, "n_shape", DAY, "09:59", None) == (20000.0, ""), intent

    p["n_shape_crowd_block_windows"] = [["23:00", "01:00"]]
    assert mod._n_shape_crowd_apply(p, 20000.0, "new", "n_shape", DAY, "23:30", None)[0] is None
    assert mod._n_shape_crowd_apply(p, 20000.0, "new", "n_shape", DAY, "00:30", None)[0] is None
    assert mod._n_shape_crowd_apply(p, 20000.0, "new", "n_shape", DAY, "01:00", None) == (20000.0, "")

    logs = []
    mod._log = lambda text: logs.append(text)
    for bad in ([["bad"]], ["bad"], [["09:30"]]):
        p["n_shape_crowd_block_windows"] = bad
        assert mod._n_shape_crowd_apply(p, 20000.0, "new", "n_shape", DAY, "09:40", None) == (20000.0, ""), bad
    assert not logs, "畸形窗口不得新造 warn/日志"

    # sizing_cap 走注入的 round_moment（北京墙钟），TZ=UTC 宿主不改变判定。
    p["n_shape_crowd_block_windows"] = [["09:30", "10:00"]]
    _stub_caps(mod, per_trade=20000.0, cash=100000.0)
    mod.PARAMS.update(p)
    mod.PARAMS.update({"sizing_enabled": True, "min_order_amount": 10000.0})
    mod._STATE["round_moment"] = _moment(9, 59)
    a1, w1, _n1 = mod.sizing_cap({}, {}, "new", None, "n_shape")
    assert a1 is None and w1 == "crowd_window_block", (a1, w1)
    mod._STATE["round_moment"] = _moment(10, 0)
    a2, w2, _n2 = mod.sizing_cap({}, {}, "new", None, "n_shape")
    assert a2 == 20000.0 and w2 == "", (a2, w2)
    # add 不受窗口闸影响
    mod._STATE["round_moment"] = _moment(9, 59)
    a3, w3, _n3 = mod.sizing_cap({}, {}, "add", None, "n_shape")
    assert a3 == 20000.0 and w3 == "", (a3, w3)


def test_privileged_privilege_regression(mod):
    """组5：特权名单与 ramp/T 池行为不变（crowd 开启后也不收回特权）。"""
    src = open(os.path.join(GATEWAY_DIR, "qmt_internal_strategy.py"), encoding="utf-8").read()
    assert tuple(mod._PRIVILEGED_KINDS) == ("dragon", "n_shape", "double_bump")
    assert src.count("_PRIVILEGED_KINDS = (") == 1
    for k in ("dragon", "n_shape", "double_bump"):
        assert mod._pattern_pool_exempt(k) is True
        assert mod._ramp_exempt("new", k) is True
    for k in ("dragon_return", "momentum", "double_bump_buy", ""):
        assert mod._pattern_pool_exempt(k) is False
        assert mod._ramp_exempt("new", k) is False
    assert mod._ramp_exempt("add", "momentum") is True

    # 开启 crowd 单笔帽后，三个特权战法的 ramp/T 池读数必须保持原样。
    mod.PARAMS.update({
        "sizing_enabled": True, "min_order_amount": 10000.0, "lot_size": 100,
        "n_shape_crowd_enabled": 1, "n_shape_crowd_max_order_amount": 8000.0,
        "n_shape_crowd_daily_cap": 0.0, "n_shape_crowd_block_windows": [],
    })
    mod._STATE["round_moment"] = _moment(10, 0)
    for kind, want_exempt in (("dragon", True), ("n_shape", True),
                              ("double_bump", True), ("dragon_return", False),
                              ("momentum", False)):
        captured = {}
        _stub_caps(mod, per_trade=20000.0, cash=100000.0, capture=captured, pool_room=1234.0)
        mod._STATE.pop("pattern_pool", None)
        try:
            mod.sizing_cap({}, {}, "new", None, kind)
        except Exception:
            pass
        assert captured.get("pattern_pool_exempt") is want_exempt, kind
        assert captured.get("side_time_ramp_raw") == 1.0, kind
        assert captured.get("side_time_ramp") == 1.0, kind
        tally = mod._STATE.get("pattern_pool") or {}
        assert int(tally.get("n") or 0) == 1 and float(tally.get("amt") or 0.0) == 1234.0, tally


def test_floor_topup_compat_and_source_shape(mod):
    """组6：crowd 压到 floor 以下清 floor_topup 前缀、后续按 min_order_amount 拒单。"""
    _stub_caps(mod, per_trade=5000.0, cash=50000.0)
    mod.PARAMS.update({
        "sizing_enabled": True, "min_order_amount": 10000.0, "lot_size": 100,
        "min_open_lots": 0, "n_shape_crowd_enabled": 1,
        "n_shape_crowd_max_order_amount": 3000.0,
        "n_shape_crowd_daily_cap": 0.0, "n_shape_crowd_block_windows": [],
    })
    mod._STATE["round_moment"] = _moment(10, 0)
    # 原本 per_trade=5000 < floor=10000，hard cash=50000 允许 floor_topup:50000；
    # crowd max=3000 之后必须改写成 crowd_cap=3000。
    amt, why, note = mod.sizing_cap({}, {}, "new", None, "n_shape")
    assert amt == 3000.0 and why == "", (amt, why)
    assert note == "crowd_cap=3000" and not note.startswith("floor_topup"), note

    calls = _stub_buy_place(mod, place_ok=True)
    mod._STATE.update({
        "buy_amounts": {}, "sent": set(), "buy_intents": set(),
        "n_shape_crowd_day": {"day": DAY, "placed": 0.0},
    })
    summary, _cash, _pending = _call_buy_place(mod)
    reasons = [x["reason"] for x in summary["skipped"]]
    assert "min_order_amount" in reasons, summary
    assert summary["placed"] == [] and calls == [], "crowd 帽不得被 floor_topup 绕过"

    src = open(os.path.join(GATEWAY_DIR, "qmt_internal_strategy.py"), encoding="utf-8").read()
    assert "sizing_cap(ctx, positions, intent" in src
    start = src.index("def sizing_cap(")
    end = src.index("\ndef ", start + 1)
    body = src[start:end]
    assert "_n_shape_crowd_apply(" in body
    assert 'intent not in ("new", "add")' in src
    assert 'str(kind or "") != "n_shape"' in src
    assert 'if intent == "new" and str(signal.get("kind") or "") == "n_shape":' in src
    assert "def rule_window_hit(" not in src


def test_ascii_ledger_and_rules_sizing_untouched():
    """组7：三份载体纯 ASCII、crowd 四键保持 0/0/0/[]、n_shape D4 live=1、rules_sizing 不含 crowd。"""
    for name in ("qmt_internal_strategy.py", "rules_sizing.py", "rules_nshape.py"):
        raw = open(os.path.join(GATEWAY_DIR, name), "rb").read()
        bad = [b for b in raw if b >= 128]
        assert not bad, name + " 必须纯 ASCII"

    doc = json.load(open(os.path.join(GATEWAY_DIR, "local_executor_params.json"), encoding="utf-8"))
    params = doc["params"]
    assert params["n_shape_crowd_enabled"] == 0
    assert params["n_shape_crowd_max_order_amount"] == 0
    assert params["n_shape_crowd_daily_cap"] == 0
    assert params["n_shape_crowd_block_windows"] == []
    assert params["n_shape_d4_macd_enabled"] == 1

    declared = set(mod.N_SHAPE_PARAM_KEYS) if hasattr(mod, "N_SHAPE_PARAM_KEYS") else None
    from qmt_gateway import rules_nshape as rn
    declared = set(rn.N_SHAPE_PARAM_KEYS)
    for key in ("n_shape_crowd_enabled", "n_shape_crowd_max_order_amount",
                "n_shape_crowd_daily_cap", "n_shape_crowd_block_windows"):
        assert key in declared, key
        assert key in params, key

    sz = open(os.path.join(GATEWAY_DIR, "rules_sizing.py"), encoding="utf-8").read()
    assert "n_shape_crowd" not in sz and "_n_shape_crowd" not in sz
    qis = open(os.path.join(GATEWAY_DIR, "qmt_internal_strategy.py"), encoding="utf-8").read()
    assert "def _n_shape_crowd_apply(" in qis
    assert "def _n_shape_crowd_record_placed(" in qis
    for tok in ("crowd_daily_cap", "crowd_window_block", "min(amount,"):
        assert tok in qis, tok
