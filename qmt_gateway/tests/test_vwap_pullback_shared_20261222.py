# test_vwap_pullback_shared_20261222.py -- §VWAP-PULLBACK-SHARED (2026-12-22).
#
# The buy loop used to rebuild a VWAP calibration curve per symbol inside QMT
# (5m bars + index day bars). That blew the client's subscription quota and
# stalled run_round (ErrorID 210000 / gmdSubscribe timeout). The cloud now
# pre-bakes the curves into carrier_shared.json; the box only reads
# PARAMS["vwap_pullback_curves"] and fails open to the base pct.
#
# This file locks:
#   1) shared curve values match the Go/Python golden fixture;
#   2) the effective resolver never calls get_market_data_ex;
#   3) missing/day-mismatch/malformed curves -> source=fallback_base;
#   4) 600-symbol resolution stays bounded with zero market-data reads;
#   5) _hist_bars is memoized per (day, symbol) and cleared on day change.
# Pure ASCII on purpose: it lives next to the sandbox artifact tests.
import importlib.util
import json
import os
import shutil
import subprocess
import sys
import tempfile
import time
import unittest
from datetime import datetime

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
BUILDER = os.path.join(REPO, "scripts", "build_local_executor.py")
FIXTURE = os.path.join(REPO, "internal", "vwapcalib", "testdata",
                       "parity_20261221.json")

_MID_SESSION = datetime(2026, 12, 21, 10, 0)


def _build(out_dir):
    proc = subprocess.run(
        [sys.executable, BUILDER, "--target", "sandbox", "--out-dir", out_dir],
        capture_output=True, text=True, cwd=REPO)
    path = ""
    for token in proc.stdout.replace("\n", " ").split():
        if token.startswith("artifact="):
            path = token.split("=", 1)[1]
    return proc.returncode, proc.stdout + proc.stderr, path


def _load(path, name):
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


class _BoomCtx(object):
    """Any market-data read is a failure: the shared path must not fetch."""

    def __init__(self):
        self.calls = 0

    def get_market_data_ex(self, *args, **kwargs):
        self.calls += 1
        raise AssertionError("get_market_data_ex must not be called")


class _Entry(object):
    def __init__(self, **fields):
        for key, value in fields.items():
            setattr(self, key, value)


class _GetterCtx(object):
    def __init__(self, entry):
        self.entry = entry
        self.calls = 0

    def get_market_data_ex(self, *args, **kwargs):
        self.calls += 1
        return {"600000.SH": self.entry}


def _curve_from_fixture(fixture):
    exp = fixture["expected_curve"]
    return {
        "cells": dict(exp["cells"]),
        "cell_samples": dict(exp["cell_samples"]),
        "bucket_pooled": {str(k): v for k, v in exp["bucket_pooled"].items()},
        "bucket_samples": {str(k): int(v) for k, v in exp["bucket_samples"].items()},
        "all": exp["all"],
        "all_samples": int(exp["all_samples"]),
        "has_all": bool(exp["has_all"]),
    }


class VWAPPullbackSharedTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = _build(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        cls.mod = _load(path, "sandbox_vwap_pullback_shared")
        cls._base = dict(cls.mod.PARAMS)
        with open(FIXTURE, "r") as handle:
            cls.fixture = json.load(handle)

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.dir, ignore_errors=True)

    def setUp(self):
        mod = self.mod
        mod.PARAMS.clear()
        mod.PARAMS.update(self._base)
        mod.PARAMS["vwap_pullback_dynamic_enabled"] = True
        mod.PARAMS["vwap_pullback_pct"] = 0.6
        mod.PARAMS["vwap_pullback_max_gap_pct"] = 1.0
        mod.PARAMS["t_macro"] = {"market_state": "bull",
                                 "market_state_age_sec": 10}
        mod.PARAMS["flow_snapshot"] = None
        mod._STATE.pop("hist_bars_cache", None)
        mod._STATE.pop("vwap_pullback_curves", None)

    def _shared_doc(self, curves=None, day="20261221"):
        return {
            "day": day,
            "curves": curves if curves is not None else {
                "600000.SH": _curve_from_fixture(self.fixture)},
        }

    def test_shared_curve_matches_golden_fixture(self):
        mod = self.mod
        mod.PARAMS["vwap_pullback_curves"] = self._shared_doc()
        ctx = _BoomCtx()
        trace = mod._vwap_pullback_effective_for("600000.SH", {}, ctx, _MID_SESSION)
        query = self.fixture["queries"][0]
        self.assertEqual(trace["source"], query["expected_source"])
        self.assertAlmostEqual(trace["pct"], query["expected_pct"], delta=1e-9)
        self.assertAlmostEqual(trace["gap"], query["expected_gap"], delta=1e-9)
        self.assertEqual(trace["bucket"], query["expected_bucket"])
        self.assertEqual(trace["samples"], query["expected_samples"])
        self.assertEqual(ctx.calls, 0, "shared curve must not read market data")

    def test_bare_and_suffixed_keys_both_resolve(self):
        mod = self.mod
        mod.PARAMS["vwap_pullback_curves"] = self._shared_doc(
            curves={"600000": _curve_from_fixture(self.fixture)})
        trace = mod._vwap_pullback_effective_for("600000.SH", {}, _BoomCtx(),
                                                 _MID_SESSION)
        self.assertEqual(trace["source"], "cell")
        self.assertAlmostEqual(trace["pct"], 1.525, delta=1e-9)

    # Missing shared curves must fall back to the configured base pct.
    def test_missing_curve_falls_back_to_base(self):
        mod = self.mod
        ctx = _BoomCtx()
        for doc in (None, {}, {"day": "20261221", "curves": {}},
                    {"day": "20261220", "curves": {
                        "600000.SH": _curve_from_fixture(self.fixture)}},
                    {"day": "20261221", "curves": {"600000.SH": {"cells": []}}},
                    {"day": "20261221", "curves": {"600000.SH": {
                        "cells": {"0|bull": "nan"}}}}):
            if doc is None:
                mod.PARAMS.pop("vwap_pullback_curves", None)
            else:
                mod.PARAMS["vwap_pullback_curves"] = doc
            trace = mod._vwap_pullback_effective_for("600000.SH", {}, ctx,
                                                     _MID_SESSION)
            self.assertEqual(trace["source"], "fallback_base", repr(doc))
            self.assertAlmostEqual(trace["pct"], 0.6, delta=1e-9)
            self.assertAlmostEqual(trace["gap"], 1.0, delta=1e-9)
        self.assertEqual(ctx.calls, 0)

    def test_base_off_and_dynamic_off_unchanged(self):
        mod = self.mod
        mod.PARAMS["vwap_pullback_curves"] = self._shared_doc()
        mod.PARAMS["vwap_pullback_pct"] = 0.0
        trace = mod._vwap_pullback_effective_for("600000.SH", {}, _BoomCtx(),
                                                 _MID_SESSION)
        self.assertEqual(trace["source"], "off")
        mod.PARAMS["vwap_pullback_pct"] = 0.6
        mod.PARAMS["vwap_pullback_dynamic_enabled"] = False
        trace = mod._vwap_pullback_effective_for("600000.SH", {}, _BoomCtx(),
                                                 _MID_SESSION)
        self.assertEqual(trace["source"], "disabled")
        self.assertAlmostEqual(trace["pct"], 0.6, delta=1e-9)

    # 600 symbols stay bounded and perform zero QMT reads on the buy path.
    def test_six_hundred_symbols_bounded_with_zero_reads(self):
        mod = self.mod
        curves = {}
        for i in range(600):
            code = "%06d.SH" % (600000 + i)
            curves[code] = _curve_from_fixture(self.fixture)
        mod.PARAMS["vwap_pullback_curves"] = self._shared_doc(curves=curves)
        ctx = _BoomCtx()
        started = time.time()
        for i in range(600):
            code = "%06d.SH" % (600000 + i)
            trace = mod._vwap_pullback_effective_for(code, {}, ctx, _MID_SESSION)
            self.assertEqual(trace["source"], "cell")
        elapsed = time.time() - started
        self.assertEqual(ctx.calls, 0)
        self.assertLess(elapsed, 5.0, "600 shared lookups must stay bounded")

    def test_hist_bars_memoized_per_day(self):
        mod = self.mod
        entry = _Entry(close=[10.0], volume=[1000.0], high=[10.1], low=[9.9],
                       open=[10.0], amount=[10000.0])
        ctx = _GetterCtx(entry)
        first = mod._hist_bars(ctx, "600000")
        second = mod._hist_bars(ctx, "600000")
        self.assertIs(first, second)
        self.assertEqual(ctx.calls, 1, "same-day repeat must hit the cache")
        # Day rollover invalidates the cache (read-only payload contract).
        cache = mod._STATE["hist_bars_cache"]
        cache["day"] = "19990101"
        third = mod._hist_bars(ctx, "600000")
        self.assertIsNotNone(third)
        self.assertEqual(ctx.calls, 2)
        # The download leg clears the cache so fresh bars are visible.
        mod._kick_day_bars(ctx, ["600000"])
        mod._hist_bars(ctx, "600000")
        self.assertEqual(ctx.calls, 3)


# Apply fixture params for box/cloud/base curve precedence tests.
def _apply_fixture_cfg(mod, cfg):
    mapping = {
        "fill_prob": "vwap_pullback_fill_prob",
        "calib_days": "vwap_pullback_calib_days",
        "min_samples": "vwap_pullback_min_samples",
        "min_bars_per_day": "vwap_pullback_min_bars_per_day",
        "pct_min": "vwap_pullback_pct_min",
        "pct_max": "vwap_pullback_pct_max",
        "ma_window": "vwap_pullback_regime_ma_window",
        "slope_lookback": "vwap_pullback_regime_slope_lookback",
        "scale_minutes": "vwap_pullback_scale_minutes",
        "forward_sec": "vwap_pullback_forward_sec",
        "bucket_edges": "vwap_pullback_bucket_edges",
        "unit_candidates": "vwap_unit_candidates",
        "sanity_lo": "vwap_sanity_lo",
        "sanity_hi": "vwap_sanity_hi",
    }
    for src, dst in mapping.items():
        mod.PARAMS[dst] = cfg[src]


class _FixtureCtx(object):
    """Fake QMT ContextInfo serving both 5m bars and 1d index history."""

    def __init__(self, fixture):
        rows = []
        for day in sorted(fixture["bars_by_day"].keys()):
            for bar in fixture["bars_by_day"][day]:
                rows.append((day + bar["hhmm"] + "00", bar))
        self.bar_entry = _Entry(
            stime=[r[0] for r in rows],
            close=[r[1]["close"] for r in rows],
            low=[r[1]["low"] for r in rows],
            high=[r[1].get("high", r[1]["close"]) for r in rows],
            open=[r[1].get("open", r[1]["close"]) for r in rows],
            volume=[r[1]["volume"] for r in rows],
            amount=[r[1]["amount"] for r in rows])
        self.index_entry = _Entry(
            stime=[item["day"] for item in fixture["index_bars"]],
            close=[item["close"] for item in fixture["index_bars"]])
        self.bar_calls = 0
        self.index_calls = 0
        self.fail_bars = False
        self.empty_bars = False

    def get_market_data_ex(self, *args, **kwargs):
        period = kwargs.get("period") or (args[2] if len(args) > 2 else "")
        if period == "1d":
            self.index_calls += 1
            return {"000001.SH": self.index_entry}
        self.bar_calls += 1
        if self.fail_bars:
            raise RuntimeError("boom")
        if self.empty_bars:
            return {}
        return {args[1][0]: self.bar_entry}


class VWAPPullbackBoxPumpTest(VWAPPullbackSharedTest):
    def setUp(self):
        super(VWAPPullbackBoxPumpTest, self).setUp()
        mod = self.mod
        mod._STATE.pop("vwap_pullback_box", None)
        mod._STATE.pop("vwap_pullback_box_logged", None)
        mod._STATE.pop("hist_bars_cache", None)
        mod.PARAMS.pop("vwap_pullback_curves", None)

    def _fixture_moment(self):
        return datetime(2026, 12, 21, 10, 0)

    # Effective lookup only enqueues; the pump performs market data reads.
    def test_effective_only_enqueues_and_pump_uses_market_data(self):
        mod = self.mod
        _apply_fixture_cfg(mod, self.fixture["cfg"])
        ctx = _FixtureCtx(self.fixture)
        trace = mod._vwap_pullback_effective_for("600000.SH", {}, ctx,
                                                 self._fixture_moment())
        self.assertEqual(trace["source"], "fallback_base")
        self.assertEqual(ctx.bar_calls, 0)
        self.assertEqual(ctx.index_calls, 0)
        state = mod._STATE["vwap_pullback_box"]
        self.assertIn("600000.SH", state["queue"])
        done = mod._vwap_pullback_box_pump(ctx, self._fixture_moment())
        self.assertEqual(done, 1)
        self.assertEqual(ctx.bar_calls, 1)
        self.assertEqual(ctx.index_calls, 1)
        trace = mod._vwap_pullback_effective_for("600000.SH", {}, ctx,
                                                 self._fixture_moment())
        self.assertEqual(trace["curve_src"], "box")
        self.assertEqual(ctx.bar_calls, 1)

    def test_box_curve_matches_fixture_and_overrides_cloud(self):
        mod = self.mod
        _apply_fixture_cfg(mod, self.fixture["cfg"])
        cloud_curve = _curve_from_fixture(self.fixture)
        for key in list(cloud_curve["cells"].keys()):
            cloud_curve["cells"][key] = 0.35
        for key in list(cloud_curve["bucket_pooled"].keys()):
            cloud_curve["bucket_pooled"][key] = 0.35
        cloud_curve["all"] = 0.35
        mod.PARAMS["vwap_pullback_curves"] = self._shared_doc(
            curves={"600000.SH": cloud_curve})
        ctx = _FixtureCtx(self.fixture)
        # Before pump: cloud is the immediate fallback and effective never fetches.
        pre = mod._vwap_pullback_effective_for("600000.SH", {}, ctx,
                                               self._fixture_moment())
        self.assertEqual(pre["curve_src"], "cloud")
        self.assertEqual(ctx.bar_calls, 0)
        mod._vwap_pullback_box_pump(ctx, self._fixture_moment())
        box_curve = mod._STATE["vwap_pullback_box"]["curves"]["600000.SH"]
        exp = self.fixture["expected_curve"]
        for key, value in exp["cells"].items():
            self.assertAlmostEqual(box_curve["cells"][key], value, delta=1e-9)
        self.assertAlmostEqual(box_curve["all"], exp["all"], delta=1e-9)
        self.assertEqual(box_curve["has_all"], exp["has_all"])
        self.assertEqual(box_curve["all_samples"], int(exp["all_samples"]))
        mod.PARAMS["t_macro"] = {"market_state": "bull",
                                 "market_state_age_sec": 10}
        trace = mod._vwap_pullback_effective_for(
            "600000.SH", {}, ctx,
            datetime(2026, 12, 21, 9, 45))
        query = self.fixture["queries"][0]
        self.assertEqual(trace["curve_src"], "box")
        self.assertEqual(trace["source"], query["expected_source"])
        self.assertAlmostEqual(trace["pct"], query["expected_pct"], delta=1e-9)
        self.assertAlmostEqual(trace["gap"], query["expected_gap"], delta=1e-9)
        self.assertEqual(ctx.bar_calls, 1)

    # Box miss falls to cloud curve and then to the base pct.
    def test_box_missing_falls_to_cloud_then_base(self):
        mod = self.mod
        _apply_fixture_cfg(mod, self.fixture["cfg"])
        ctx = _FixtureCtx(self.fixture)
        ctx.fail_bars = True
        mod._vwap_pullback_box_enqueue("600000.SH", self._fixture_moment())
        mod._vwap_pullback_box_pump(ctx, self._fixture_moment())
        self.assertEqual(ctx.bar_calls, 1)
        self.assertIn("600000.SH", mod._STATE["vwap_pullback_box"]["missing"])
        mod.PARAMS["vwap_pullback_curves"] = self._shared_doc()
        trace = mod._vwap_pullback_effective_for("600000.SH", {}, ctx,
                                                 self._fixture_moment())
        self.assertEqual(trace["curve_src"], "cloud")
        self.assertEqual(trace["source"], "cell")
        mod.PARAMS.pop("vwap_pullback_curves", None)
        trace = mod._vwap_pullback_effective_for("600000.SH", {}, ctx,
                                                 self._fixture_moment())
        self.assertEqual(trace["source"], "fallback_base")
        self.assertAlmostEqual(trace["pct"], 0.6, delta=1e-9)
        self.assertEqual(ctx.bar_calls, 1, "cooldown must block refetch")

    def test_empty_curve_does_not_pollute_cache(self):
        mod = self.mod
        _apply_fixture_cfg(mod, self.fixture["cfg"])
        mod.PARAMS["vwap_pullback_min_samples"] = 100000
        ctx = _FixtureCtx(self.fixture)
        mod._vwap_pullback_box_enqueue("600000.SH", self._fixture_moment())
        mod._vwap_pullback_box_pump(ctx, self._fixture_moment())
        state = mod._STATE["vwap_pullback_box"]
        self.assertNotIn("600000.SH", state["curves"])
        self.assertEqual(state["missing"]["600000.SH"]["reason"], "empty_curve")

    # Negative-cache cooldown expires and day rollover resets box state.
    def test_cooldown_and_day_rollover(self):
        mod = self.mod
        _apply_fixture_cfg(mod, self.fixture["cfg"])
        ctx = _FixtureCtx(self.fixture)
        ctx.fail_bars = True
        clock = [1000.0]
        mod._now_ts = lambda: clock[0]
        mod._vwap_pullback_box_enqueue("600000.SH", self._fixture_moment())
        mod._vwap_pullback_box_pump(ctx, self._fixture_moment())
        self.assertEqual(ctx.bar_calls, 1)
        clock[0] += 299.0
        mod._vwap_pullback_box_enqueue("600000.SH", self._fixture_moment())
        mod._vwap_pullback_box_pump(ctx, self._fixture_moment())
        self.assertEqual(ctx.bar_calls, 1)
        clock[0] += 2.0
        ctx.fail_bars = False
        mod._vwap_pullback_box_enqueue("600000.SH", self._fixture_moment())
        mod._vwap_pullback_box_pump(ctx, self._fixture_moment())
        self.assertEqual(ctx.bar_calls, 2)
        self.assertIn("600000.SH", mod._STATE["vwap_pullback_box"]["curves"])
        # Day rollover clears curves/missing/queue.
        day2 = datetime(2026, 12, 22, 10, 0)
        trace = mod._vwap_pullback_effective_for("600000.SH", {}, ctx, day2)
        self.assertEqual(trace["curve_src"], "none")
        self.assertNotIn("600000.SH", mod._STATE["vwap_pullback_box"]["curves"])
        self.assertIn("600000.SH", mod._STATE["vwap_pullback_box"]["queue"])

    def test_max_one_per_round_and_budget_and_exceptions(self):
        mod = self.mod
        _apply_fixture_cfg(mod, self.fixture["cfg"])
        ctx = _FixtureCtx(self.fixture)
        moment = self._fixture_moment()
        mod._vwap_pullback_box_enqueue("600000.SH", moment)
        mod._vwap_pullback_box_enqueue("600001.SH", moment)
        self.assertEqual(mod._vwap_pullback_box_pump(ctx, moment), 1)
        self.assertEqual(set(mod._STATE["vwap_pullback_box"]["curves"].keys()),
                         {"600000.SH"})
        self.assertEqual(mod._vwap_pullback_box_pump(ctx, moment), 1)
        self.assertEqual(len(mod._STATE["vwap_pullback_box"]["curves"]), 2)
        # Per-round budget: clock jumps past budget before the first attempt.
        mod._STATE.pop("vwap_pullback_box", None)
        mod._vwap_pullback_box_enqueue("600002.SH", moment)
        ticks = [1000.0]
        def jump():
            ticks[0] += 10.0
            return ticks[0]
        mod._now_ts = jump
        mod.PARAMS["vwap_pullback_box_budget_sec"] = 0.5
        self.assertEqual(mod._vwap_pullback_box_pump(ctx, moment), 0)
        # Exception inside compute is isolated and marks missing.
        mod._now_ts = lambda: 1000.0
        mod.PARAMS["vwap_pullback_box_budget_sec"] = 1.0
        orig = mod._vwap_pullback_box_compute
        def boom(*args, **kwargs):
            raise RuntimeError("boom")
        mod._vwap_pullback_box_compute = boom
        try:
            self.assertEqual(mod._vwap_pullback_box_pump(ctx, moment), 1)
        finally:
            mod._vwap_pullback_box_compute = orig
        self.assertEqual(
            mod._STATE["vwap_pullback_box"]["missing"]["600002.SH"]["reason"],
            "exception")


if __name__ == "__main__":
    unittest.main()
