#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§NSHAPE-EVENT-QUANT P1 2026-12-24：N 形买入闸链/读数/横截面测试。

钉住：
  1. _buy_confirm_record / _buy_confirm_verdict 拆分与旧 _buy_confirmed 逐结果等价；
  2. early observe 下 VWAP 拒绝仍保留已记录的观察戳（下一轮 verdict 可放行）；
  3. vwap_pullback_passed 留 ns_vwap_traces（含 pct_eff 覆盖值）；
  4. rule_state / ns_buy_gates 独立日志行固定顺序、异常不崩；
  5. 横截面 rank：n_shape 买单延后到扫描末，低分被 rank_below_min 拦下，高分放行。
"""

import os
import sys
from datetime import datetime

import pytest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import test_carrier_replay_20261110 as _replay  # noqa: E402

T0 = datetime(2026, 12, 24, 9, 33, 0)


class _Harness(object):
    """借用回放脚手架的复位逻辑（不继承 TestCase，避免被 pytest 收成 12 条基线）。"""

    def __init__(self, mod):
        self.mod = mod
        self._orig_rules = {name: getattr(mod, name)
                            for name in ("rule_pullback_buy", "rule_take_profit",
                                         "rule_stop_loss")}
        self._orig_cap = mod.PARAMS.get("order_amount_cap")

    def _reset(self, counter, symbol="600000.SH", tick=None, maps=True):
        return _replay.ReplayTest._reset(self, counter, symbol=symbol,
                                         tick=tick, maps=maps)


@pytest.fixture(scope="module")
def mod():
    out_dir = _replay.tempfile.mkdtemp()
    rc, log, path = _replay.build_sandbox(out_dir)
    assert rc == 0, log[-1200:]
    import importlib.util
    spec = importlib.util.spec_from_file_location("ns_buy_mod", path)
    m = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(m)
    return m


@pytest.fixture()
def h(mod):
    """复用回放脚手架的最小复位，产出 (mod, clamp)."""
    t = _Harness(mod)
    t._reset(_replay._Counter(positions=[], cash=500000.0, total=500000.0))
    mod._STATE["warned"] = {}
    return t


def _set_confirm_params(mod):
    mod.PARAMS.update({
        "buy_confirm_rounds": 2,
        "buy_confirm_min_gap_sec": 60,
        "buy_confirm_min_span_sec": 120,
        "buy_confirm_reset_sec": 600,
    })


def test_confirm_split_equivalent_to_legacy(mod, h):
    _set_confirm_params(mod)
    # 旧单函数轨迹
    mod._STATE["buy_seen"] = {}
    legacy = [mod._buy_confirmed("600000.SH", ts)
              for ts in (1000.0, 1000.0, 1060.0, 1120.0, 1180.0)]
    # 拆分轨迹：每轮 record 再 verdict（早观察语义）
    mod._STATE["buy_seen"] = {}
    split = []
    for ts in (1000.0, 1000.0, 1060.0, 1120.0, 1180.0):
        rec, why = mod._buy_confirm_record("600000.SH", ts)
        if not rec:
            split.append((False, why))
        else:
            split.append(mod._buy_confirm_verdict("600000.SH", ts))
    assert legacy == split
    assert legacy[0] == (False, "confirm_rounds_1_of_2")
    assert legacy[2] == (False, "confirm_span_60_of_120")
    assert legacy[3] == (True, "")


def test_early_observe_survives_vwap_reject(mod, h):
    _set_confirm_params(mod)
    mod._STATE["buy_seen"] = {"600000.SH": [1000.0, 1060.0]}
    # 早观察记录一轮（gap=60 允许追加），随后 VWAP 缺失拒单——记录不得被回滚。
    rec, why = mod._buy_confirm_record("600000.SH", 1120.0)
    assert rec is True and why == ""
    summary = {"skipped": []}
    res = mod._run_round_buy_gates(
        _replay._Ctx({}), "600000.SH",
        {"last_price": 10.0, "volume": 0.0, "amount": 0.0},
        {"side": "buy", "kind": "n_shape", "short_code": "NS600000",
         "price": 10.0, "qty": 100, "amount": 1000.0, "symbol": "600000.SH"},
        "NS600000", "20261224", 1120.0, summary, {}, [], True, 0.0, None,
        False, 500000.0, 500000.0, 1, "new", T0)
    assert res is None
    assert summary["skipped"][-1]["reason"] == "vwap_missing"
    assert mod._STATE["buy_seen"]["600000.SH"][-1] == 1120.0
    # 下一轮（中段价格恢复）确认窗判定直接通过，而不是重新从 1/2 计数。
    assert mod._buy_confirm_verdict("600000.SH", 1125.0) == (True, "")


def test_confirm_gate_uses_early_verdict(mod, h):
    _set_confirm_params(mod)
    mod._STATE["buy_seen"] = {"600000.SH": [1000.0, 1120.0]}
    summary = {"skipped": []}
    ctx = {"last_price": 10.0, "volume": 1000.0, "amount": 10000.0,
           "_ns_confirm_early": True, "_ns_confirm_early_why": ""}
    signal = {"side": "buy", "kind": "n_shape", "short_code": "NS600000",
              "price": 10.0, "qty": 100, "amount": 1000.0, "symbol": "600000.SH"}
    res = mod._run_round_buy_gates(
        _replay._Ctx({}), "600000.SH", ctx, signal, "NS600000", "20261224",
        1125.0, summary, {}, [], True, 0.0, None, False, 500000.0, 500000.0,
        1, "new", T0)
    assert res is not None, summary
    assert res[0]["short_code"] == "NS600000"
    # 记录阶段未达 span：early why 原样回传，不静默通过。
    mod._STATE["buy_seen"] = {}
    summary2 = {"skipped": []}
    ctx2 = {"last_price": 10.0, "volume": 1000.0, "amount": 10000.0,
            "_ns_confirm_early": True, "_ns_confirm_early_why": "confirm_rounds_1_of_2"}
    res2 = mod._run_round_buy_gates(
        _replay._Ctx({}), "600000.SH", ctx2, signal, "NS600000", "20261224",
        1125.0, summary2, {}, [], True, 0.0, None, False, 500000.0, 500000.0,
        1, "new", T0)
    assert res2 is None
    assert summary2["skipped"][-1]["reason"] == "confirm_rounds_1_of_2"


def test_vwap_pullback_passed_trace_with_n_shape_override(mod, h):
    mod.PARAMS.update({
        "entry_price_mode": "vwap_pullback",
        "vwap_pullback_pct": 0.2,
        "vwap_pullback_pct_n_shape": 0.7,
        "vwap_pullback_max_gap_pct": 0.0,
        "vwap_pullback_dynamic_enabled": False,
        "entry_pullback_chase_guard": True,
    })
    summary = {"skipped": []}
    ctx = {"last_price": 10.3, "volume": 1000.0, "amount": 10500.0}  # vwap=10.5
    # 现价 10.3 低于 VWAP 10.5；n_shape 覆盖回踩 0.7% 仍要求目标价更高，应判 passed。
    signal = {"side": "buy", "kind": "n_shape", "short_code": "NS600000",
              "price": 10.45, "qty": 100, "amount": 1045.0, "symbol": "600000.SH"}
    res = mod._run_round_buy_gates(
        _replay._Ctx({}), "600000.SH", ctx, signal, "NS600000", "20261224",
        1120.0, summary, {}, [], True, 0.0, None, False, 500000.0, 500000.0,
        1, "new", T0)
    assert res is None
    assert summary["skipped"][-1]["reason"] == "vwap_pullback_passed"
    traces = summary.get("ns_vwap_traces")
    assert traces and len(traces) == 1
    tr = traces[0]
    assert tr["short"] == "NS600000"
    assert abs(tr["vwap"] - 10.5) < 1e-9
    assert abs(tr["pct_eff"] - 0.7) < 1e-9
    assert abs(tr["target"] - 10.5 * (1 - 0.7 / 100.0)) < 1e-9


# 固定顺序读数：rule_state kind=n_shape 与 ns_buy_gates 各一行，且异常输入不得抛出。
def test_rule_state_and_ns_buy_gates_readout_order(mod, h):
    logs = []
    mod._log = lambda msg: logs.append(msg)
    summary = {"skipped": [], "rule_abstain": {}}
    mod._rule_state_note(summary, "n_shape", {"_n_shape_state": "positive",
                                              "_n_shape_macd_state": "present"})
    mod._rule_state_note(summary, "n_shape", {"_n_shape_state": "neutral",
                                              "_n_shape_macd_state": "absent"})
    mod._rule_state_note(summary, "n_shape", {"_n_shape_state": "pending",
                                              "_n_shape_macd_state": "insufficient"})
    mod._rule_state_note(summary, "n_shape", {})
    mod._rule_state_note(summary, "other", {"_n_shape_state": "positive"})
    sig = {"kind": "n_shape", "side": "buy"}
    for reason in ("max_positions", "vwap_missing", "confirm_rounds_3_of_2",
                   "buy_retry_1", "vwap_premium_1.2", "custom_unknown"):
        mod._ns_buy_gate_note(summary, sig, reason)
    mod._ns_buy_gate_note(summary, {"kind": "other", "side": "buy"}, "max_positions")
    mod._log_rule_state_readouts(summary)
    assert len(logs) == 2, logs
    line0 = logs[0]
    assert line0.startswith("rule_state kind=n_shape total=4 ")
    for token in ("positive=1", "neutral=1", "pending=1", "absent=0",
                  "negative=0", "not_evaluated=1", "macd_present=1",
                  "macd_absent=2", "macd_insufficient=1"):
        assert token in line0, (token, line0)
    line1 = logs[1]
    assert line1.startswith("ns_buy_gates total=6 ")
    body = line1[len("ns_buy_gates total=6 "):].split()
    keys = [item.split("=")[0] for item in body]
    # 固定顺序在册键优先（vwap_missing 早于 confirm_rounds 早于 max_positions），未知键排序垫后。
    assert keys.index("vwap_missing") < keys.index("confirm_rounds") < keys.index("max_positions")
    assert keys[-1] == "custom_unknown"
    # 固定顺序完整锚：_NS_BUY_GATE_ORDER 里本批新增键在册。
    assert "rank_below_min" in mod._NS_BUY_GATE_ORDER
    # 异常输入不得抛。
    mod._log_rule_state_readouts(None)
    mod._log_rule_state_readouts({"rule_state": {"n_shape": "bad"},
                                  "ns_buy_gates": "bad"})


# 读数回归：ns_vwap_trace / ns_signal_fail 独立行格式、summary 汇总与畸形容器不抛。
def test_vwap_trace_and_signal_fail_readouts(mod, h):
    logs = []
    orig_log = mod._log
    mod._log = lambda msg: logs.append(msg)
    try:
        summary = {
            "skipped": [], "rule_abstain": {},
            "ns_vwap_traces": [{
                "symbol": "600000.SH", "short": "NS600000",
                "vwap": 10.5, "last": 10.3, "target": 10.4265,
                "pct_eff": 0.7, "gap_eff": 1.0,
            }],
            "ns_signal_fail": [{
                "symbol": "600000.SH", "reason": "below_one_lot",
                "price": 250.0, "one_lot_cost": 25000.0,
                "ladder_buy_amount": 20000.0,
            }],
        }
        mod._log_rule_state_readouts(summary)
        assert len(logs) == 2, logs
        assert logs[0].startswith("ns_vwap_trace symbol=600000.SH short=NS600000 ")
        for tok in ("vwap=10.5000", "last=10.3000", "target=10.4265",
                    "pct_eff=0.7000", "gap_eff=1.0000"):
            assert tok in logs[0], (tok, logs[0])
        assert logs[1].startswith("ns_signal_fail symbol=600000.SH reason=below_one_lot ")
        for tok in ("price=250.0000", "one_lot_cost=25000.0000",
                    "ladder_buy_amount=20000.00", "max_order_amount=-"):
            assert tok in logs[1], (tok, logs[1])
        # 汇总：_rule_state_note 把 ctx 的最小一手失败信息收集进 summary["ns_signal_fail"]。
        summary2 = {"skipped": [], "rule_abstain": {}}
        ctx = {
            "_n_shape_state": "positive", "_n_shape_macd_state": "absent",
            "symbol": "600000.SH",
            "_n_shape_signal_fail": "signal_below_one_lot_cap",
            "_n_shape_signal_fail_info": {
                "reason": "signal_below_one_lot_cap", "price": 250.0,
                "one_lot_cost": 25000.0, "ladder_buy_amount": 20000.0,
                "max_order_amount": 20000.0, "symbol": "600000.SH",
            },
        }
        mod._rule_state_note(summary2, "n_shape", ctx)
        fails = summary2["ns_signal_fail"]
        assert len(fails) == 1
        assert fails[0]["reason"] == "signal_below_one_lot_cap"
        assert fails[0]["price"] == 250.0
        assert fails[0]["one_lot_cost"] == 25000.0
        assert fails[0]["ladder_buy_amount"] == 20000.0
        assert fails[0]["max_order_amount"] == 20000.0
        assert summary2["rule_state"]["n_shape"]["total"] == 1
        # 畸形读数容器绝不抛出。
        logs2 = []
        mod._log = lambda msg: logs2.append(msg)
        mod._log_rule_state_readouts({"ns_vwap_traces": "bad", "ns_signal_fail": "bad"})
        mod._log_rule_state_readouts({
            "ns_vwap_traces": [None], "ns_signal_fail": [None, {"symbol": "x"}],
        })
        assert any("ns_signal_fail symbol=x" in line for line in logs2)
    finally:
        mod._log = orig_log


def test_cross_sectional_rank_helpers_and_deferred_gate(mod, h):
    assert mod.pg_cross_sectional_rank([80.0, 50.0]) == [1.0, 0.0]
    assert mod.pg_cross_sectional_rank([10.0]) == [1.0]

    # 两枚 n_shape 买单走真 run_round：rank 开关开 → 扫描末按分数横截面排序，
    # 低分被 rank_below_min 拦下，高分不被 rank 闸拦。
    a, b = "600000.SH", "000001.SZ"
    t = h
    t.counter = _replay._Counter(positions=[], cash=500000.0, total=500000.0)
    mod = t.mod
    mod._SANDBOX_FNS.update({
        "passorder": lambda *args: t.placed.append(args),
        "cancel": lambda *args: None,
        "get_account": lambda *args: "8001",
        "get_trade_detail_data": t.counter})
    mod.PARAMS["symbols"] = [a, b]
    mod.PARAMS["industry_map"] = {a: "BANK", b: "BANK"}
    mod.PARAMS["concept_map"] = {a: "CSI", b: "CSI"}
    mod.PARAMS["rule_arm"] = {"n_shape": "live"}
    mod.PARAMS["_PORTED_RULES_FORCED_OFF"] = False
    mod.PARAMS.update({
        "n_shape_rank_enabled": 1,
        "n_shape_rank_min_pct": 50.0,
        "n_shape_rank_min_candidates": 2,
        "n_shape_confirm_observe_early": 1,
        "entry_price_mode": "",
        "max_signal_vwap_premium_pct": 1000.0,
        "max_signal_vwap_premium_pct_n_shape": 1000.0,
        "n_shape_d4_macd_enabled": 0,
        "max_positions": 0,
    })
    _set_confirm_params(mod)
    now = _replay._T1.timestamp()
    mod._STATE["buy_seen"] = {a: [now - 200.0, now - 70.0],
                              b: [now - 200.0, now - 70.0]}
    mod.rule_pullback_buy = lambda params, ctx: None
    mod._PORTED_RULES.clear()

    def _stub(params, ctx):
        sym = ctx.get("symbol")
        if sym not in (a, b):
            return None
        sc = 80.0 if sym == a else 50.0
        return {"side": "buy", "kind": "n_shape",
                "short_code": "NS" + sym.split(".")[0],
                "price": 10.0, "qty": 100, "amount": 1000.0,
                "symbol": sym, "score": sc, "threshold": 60.0,
                "entry_style": "left"}

    mod._PORTED_RULES["n_shape"] = (_stub, "rules_nshape")
    ticks = {
        a: _replay._tick(price=10.0, volume=100000, amount=1000000.0),
        b: _replay._tick(price=10.0, volume=100000, amount=1000000.0),
    }
    ctxinfo = _replay._Ctx(ticks)
    # 预置早观察已记录戳，避免记录阶段消耗时钟造成的差异。
    summary = mod.run_round(ctxinfo, _replay._T1)
    reasons = [row.get("reason") for row in summary.get("skipped") or []]
    assert "rank_below_min" in reasons, summary
    low_short = "NS000001"
    blocked_low = [row for row in summary["skipped"]
                   if row.get("short") == low_short and row.get("reason") == "rank_below_min"]
    assert blocked_low, summary["skipped"]
    blocked_high = [row for row in summary["skipped"]
                    if row.get("short") == "NS600000" and row.get("reason") == "rank_below_min"]
    assert not blocked_high, summary["skipped"]
    rk = summary.get("ns_buy_gates") or {}
    assert int(rk.get("rank_below_min") or 0) == 1, rk
