# test_vwap_pullback_dynamic_20261221.py -- VWAP pullback dynamic calibration locks.
#
# Locks the box-side pure functions against the shared Go/Python golden fixture
# (internal/vwapcalib/testdata/parity_20261221.json), the disabled/missing-data
# fallbacks, the fetch shapes and caches, the per-day regime freshness gate,
# the chase guard sharing the effective pct and the priced trace fields.
# Pure ASCII on purpose: this file lives next to the sandbox artifact tests.
import importlib.util
import inspect
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from datetime import datetime

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
sys.path.insert(0, os.path.join(REPO, "qmt_gateway"))

BUILDER = os.path.join(REPO, "scripts", "build_local_executor.py")
FIXTURE = os.path.join(REPO, "internal", "vwapcalib", "testdata",
                       "parity_20261221.json")
STRATEGY_SRC = os.path.join(REPO, "qmt_gateway", "qmt_internal_strategy.py")
EXECUTOR_SRC = os.path.join(REPO, "qmt_gateway", "local_executor.py")

_MID_SESSION = datetime(2026, 11, 26, 10, 30)

EXPECTED_PULLBACK_KEYS = [
    "vwap_pullback_box_budget_sec",
    "vwap_pullback_box_max_codes_per_round",
    "vwap_pullback_box_retry_sec",
    "vwap_pullback_bucket_edges",
    "vwap_pullback_calib_days",
    "vwap_pullback_dynamic_enabled",
    "vwap_pullback_fill_prob",
    "vwap_pullback_forward_sec",
    "vwap_pullback_max_gap_pct",
    "vwap_pullback_min_bars_per_day",
    "vwap_pullback_min_samples",
    "vwap_pullback_pct",
    "vwap_pullback_pct_max",
    "vwap_pullback_pct_min",
    # NSHAPE-EVENT-QUANT 2026-12-24: account-level VWAP pullback override key (prefix group; 0=global).
    "vwap_pullback_pct_n_shape",
    "vwap_pullback_regime_ma_window",
    "vwap_pullback_regime_slope_lookback",
    "vwap_pullback_scale_minutes",
]

EXPECTED_DERIVED_VALUES = {
    "session_windows": [["09:30", "11:30"], ["13:00", "14:52"]],
    "vwap_pullback_box_max_codes_per_round": 1,
    "vwap_pullback_box_budget_sec": 1.0,
    "vwap_pullback_box_retry_sec": 300.0,
    "vwap_pullback_dynamic_enabled": True,
    "vwap_pullback_fill_prob": 0.65,
    "vwap_pullback_calib_days": 20,
    "vwap_pullback_min_samples": 30,
    "vwap_pullback_min_bars_per_day": 30,
    "vwap_pullback_pct_min": 0.15,
    "vwap_pullback_pct_max": 3.0,
    "vwap_pullback_regime_ma_window": 20,
    "vwap_pullback_regime_slope_lookback": 5,
    "vwap_pullback_scale_minutes": 5,
    "vwap_pullback_forward_sec": 300,
    "vwap_pullback_bucket_edges": [
        ["09:30", "10:30"], ["10:30", "11:30"],
        ["13:00", "13:56"], ["13:56", "14:52"]],
    "vwap_sanity_lo": 0.5,
    "vwap_sanity_hi": 2.0,
    "vwap_unit_candidates": [100, 10000],
}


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


def _load_fixture():
    with open(FIXTURE, "r") as handle:
        return json.load(handle)


class _Entry(object):
    def __init__(self, **fields):
        for key, value in fields.items():
            setattr(self, key, value)


class _DynCtx(object):
    """Fake ContextInfo dispatching 5m bars vs 1d index reads."""

    def __init__(self, bars_handler=None, index_handler=None):
        self.bars_handler = bars_handler
        self.index_handler = index_handler
        self.bar_calls = []
        self.index_calls = []

    def get_market_data_ex(self, *args, **kwargs):
        is_index = kwargs.get("period") == "1d" or (
            len(args) >= 3 and args[2] == "1d")
        if is_index:
            self.index_calls.append((args, kwargs))
            if self.index_handler is None:
                raise KeyError("no index")
            return self.index_handler(args, kwargs)
        self.bar_calls.append((args, kwargs))
        if self.bars_handler is None:
            raise KeyError("no bars")
        return self.bars_handler(args, kwargs)


def _fixture_bar_entry(fixture):
    rows = []
    for day in sorted(fixture["bars_by_day"].keys()):
        for bar in fixture["bars_by_day"][day]:
            rows.append((day + bar["hhmm"] + "00", bar))
    return _Entry(
        stime=[r[0] for r in rows],
        close=[r[1]["close"] for r in rows],
        low=[r[1]["low"] for r in rows],
        volume=[r[1]["volume"] for r in rows],
        amount=[r[1]["amount"] for r in rows])


def _fixture_index_entry(fixture):
    return _Entry(
        stime=[item["day"] for item in fixture["index_bars"]],
        close=[item["close"] for item in fixture["index_bars"]])


def _synthetic_bars_by_day(days=("20261216", "20261217", "20261218")):
    out = {}
    hhmm = []
    for i in range(24):
        total = 9 * 60 + 35 + 5 * i
        hhmm.append("%02d:%02d" % (total // 60, total % 60))
    for i in range(24):
        total = 13 * 60 + 5 + 5 * i
        hhmm.append("%02d:%02d" % (total // 60, total % 60))
    for day in days:
        out[day] = [{"hhmm": hm, "low": 9.7, "close": 10.0,
                     "volume": 1000.0, "amount": 10000.0} for hm in hhmm]
    return out


def _bars_entry_from_map(bars_by_day):
    rows = []
    for day in sorted(bars_by_day.keys()):
        for bar in bars_by_day[day]:
            rows.append((day + bar["hhmm"] + "00", bar))
    return _Entry(
        stime=[r[0] for r in rows],
        close=[r[1]["close"] for r in rows],
        low=[r[1]["low"] for r in rows],
        volume=[r[1]["volume"] for r in rows],
        amount=[r[1]["amount"] for r in rows])


def _synthetic_ctx(bars_by_day=None):
    bars_by_day = bars_by_day or _synthetic_bars_by_day()
    entry = _bars_entry_from_map(bars_by_day)

    def bars_handler(args, kwargs):
        code = args[1][0]
        return {code: entry}

    def index_handler(args, kwargs):
        return {}

    return _DynCtx(bars_handler=bars_handler, index_handler=index_handler)


def _old_limit_price(vwap, last_price, up, down, pct, gap):
    if pct <= 0.0:
        return None
    target = vwap * (1.0 - pct / 100.0)
    if gap > 0.0:
        target = max(target, last_price * (1.0 - gap / 100.0))
    price = min(target, last_price, up)
    price = max(price, down)
    return round(price, 2)


def _split_windows(windows):
    out = []
    for win in windows:
        start = int(win[0][0:2]) * 60 + int(win[0][3:5])
        end = int(win[1][0:2]) * 60 + int(win[1][3:5])
        mid = (start + end) // 2
        out.append([win[0], "%02d:%02d" % (mid // 60, mid % 60)])
        out.append(["%02d:%02d" % (mid // 60, mid % 60), win[1]])
    return out


class _Row(object):
    def __init__(self, **fields):
        for key, value in fields.items():
            setattr(self, key, value)


class _Counter(object):
    def __init__(self, positions=(), orders=(), cash=100000.0, total=100000.0):
        self.positions = list(positions)
        self.orders = list(orders)
        self.cash = cash
        self.total = total

    def __call__(self, acct, kind, table):
        if table == "POSITION":
            return list(self.positions)
        if table == "ACCOUNT":
            return [_Row(m_dAvailable=self.cash, m_dBalance=self.total)]
        if table == "ORDER":
            return list(self.orders)
        return []


class _Clock(object):
    def __init__(self):
        self.now = 0.0

    def time(self):
        return self.now


class _RoundCtx(object):
    def __init__(self, ticks, bar_entry):
        self._ticks = ticks
        self._bar_entry = bar_entry

    def get_full_tick(self, symbols):
        return dict((s, self._ticks.get(s, {})) for s in symbols)

    def get_market_data_ex(self, *args, **kwargs):
        period = kwargs.get("period")
        if period is None and len(args) >= 3:
            period = args[2]
        if period == "5m":
            code = args[1][0]
            return {code: self._bar_entry}
        return {}

    def get_instrument_detail(self, symbol):
        px = (self._ticks.get(symbol) or {}).get("lastPrice") or 10.0
        return {"UpStopPrice": round(px * 1.1, 2),
                "DownStopPrice": round(px * 0.9, 2)}


def _tick(price=10.0, vwap=None):
    volume = 200000
    amount = (vwap if vwap else price) * volume
    return {"lastPrice": price, "lastClose": price, "open": price, "high": price,
            "low": price, "askPrice": [price + 0.01], "bidPrice": [price],
            "volume": volume, "amount": amount}


def _pos(symbol, qty=1000, cost=10.0, mv=10000.0):
    return _Row(m_strInstrumentID=symbol, stock_code=symbol, m_nVolume=qty,
                volume=qty, m_dOpenPrice=cost, open_price=cost,
                m_nCanUseVolume=0, can_use_volume=0,
                m_dMarketValue=mv, market_value=mv)


class _Base(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = _build(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        cls.mod = _load(path, "sandbox_vwap_pullback_dynamic")
        cls._base = dict(cls.mod.PARAMS)
        cls._orig_now = staticmethod(cls.mod._now_ts)
        cls._orig_log = staticmethod(cls.mod._log)

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.dir, ignore_errors=True)

        # Reset mutable module state before every test case.
    def setUp(self):
        mod = self.mod
        mod.PARAMS.clear()
        mod.PARAMS.update(self._base)
        mod._now_ts = self._orig_now
        mod._log = self._orig_log
        mod._STATE["vwap_pullback_curves"] = {}
        mod._STATE.pop("vwap_pullback_box", None)
        mod._STATE["vwap_pullback_logged"] = set()
        mod._STATE.pop("flow_snapshot_state", None)
        mod.PARAMS["t_macro"] = {"market_state": "range",
                                 "market_state_age_sec": 10}
        mod.PARAMS["flow_snapshot"] = None

        # Restore the patched clock/logger seams after every test.
    def tearDown(self):
        self.mod._now_ts = self._orig_now
        self.mod._log = self._orig_log


    # Pure-function parity and fallback ladder against the shared golden fixture.
class PureFunctionTest(_Base):
    # Behavior lock for the dynamic pullback calibration path.
    def test_parity_golden_fixture(self):
        mod = self.mod
        fixture = _load_fixture()
        cfg = fixture["cfg"]
        labels = mod._vwap_pullback_regime_labels(
            fixture["index_bars"], cfg["ma_window"], cfg["slope_lookback"],
            fixture["today"])
        self.assertEqual(labels, fixture["expected_regime_labels"])
        curve = mod._vwap_pullback_build_curve(
            fixture["bars_by_day"], fixture["index_bars"], fixture["today"], cfg)
        exp = fixture["expected_curve"]
        self.assertEqual(sorted(curve["cells"].keys()), sorted(exp["cells"].keys()))
        for key, value in exp["cells"].items():
            self.assertAlmostEqual(curve["cells"][key], value, delta=1e-9)
        self.assertEqual(
            {k: int(v) for k, v in exp["cell_samples"].items()},
            curve["cell_samples"])
        pooled = {str(k): v for k, v in curve["bucket_pooled"].items()}
        self.assertEqual(sorted(pooled.keys()), sorted(exp["bucket_pooled"].keys()))
        for key, value in exp["bucket_pooled"].items():
            self.assertAlmostEqual(pooled[key], value, delta=1e-9)
        b_samples = {str(k): v for k, v in curve["bucket_samples"].items()}
        self.assertEqual(
            {k: int(v) for k, v in exp["bucket_samples"].items()}, b_samples)
        self.assertAlmostEqual(curve["all"], exp["all"], delta=1e-9)
        self.assertEqual(curve["all_samples"], int(exp["all_samples"]))
        self.assertEqual(curve["has_all"], exp["has_all"])
        for query in fixture["queries"]:
            eff = mod._vwap_pullback_effective(
                query["base"], query["hhmm"], query["regime"], curve, cfg)
            self.assertAlmostEqual(eff["pct"], query["expected_pct"], delta=1e-9)
            self.assertEqual(eff["source"], query["expected_source"])
            self.assertEqual(eff["bucket"], query["expected_bucket"])
            self.assertEqual(eff["samples"], query["expected_samples"])
            gap = mod._vwap_pullback_effective_gap(
                query["gap_base"], eff["pct"], eff["source"], query["dynamic_on"])
            self.assertAlmostEqual(gap, query["expected_gap"], delta=1e-9)
        empty_cfg = dict(cfg)
        empty_cfg["min_samples"] = fixture["empty_cfg_min_samples"]
        empty_curve = mod._vwap_pullback_build_curve(
            fixture["bars_by_day"], fixture["index_bars"], fixture["today"],
            empty_cfg)
        eq = fixture["expected_empty_curve_query"]
        eff = mod._vwap_pullback_effective(
            eq["base"], eq["hhmm"], eq["regime"], empty_curve, empty_cfg)
        self.assertAlmostEqual(eff["pct"], eq["expected_pct"], delta=1e-9)
        self.assertEqual(eff["source"], eq["expected_source"])
        self.assertEqual(eff["bucket"], eq["expected_bucket"])
        self.assertEqual(eff["samples"], eq["expected_samples"])
        gap = mod._vwap_pullback_effective_gap(
            eq["gap_base"], eff["pct"], eff["source"], True)
        self.assertAlmostEqual(gap, eq["expected_gap"], delta=1e-9)

        # Disabled dynamic mode must match the old fixed-pct formula value for value.
    def test_disabled_is_byte_identical(self):
        mod = self.mod
        cases = [
            (100.0, 101.0, 110.0, 90.0),
            (100.0, 99.0, 110.0, 90.0),
            (100.0, 105.0, 110.0, 90.0),
            (100.0, 120.0, 110.0, 90.0),
            (100.0, 80.0, 110.0, 90.0),
        ]
        combos = [(0.6, 1.0), (0.7, 0.0), (2.0, 0.5), (0.0, 1.0), (0.6, -1.0)]
        for pct, gap in combos:
            mod.PARAMS["vwap_pullback_pct"] = pct
            mod.PARAMS["vwap_pullback_max_gap_pct"] = gap
            for vwap, last, up, down in cases:
                got = mod._pullback_limit_price(vwap, last, up, down)
                want = _old_limit_price(vwap, last, up, down, pct, gap)
                if want is None:
                    self.assertIsNone(got)
                else:
                    self.assertEqual(got, want,
                                     "4-arg legacy path drifted: %s vs %s" % (got, want))
        mod.PARAMS["vwap_pullback_pct"] = 0.6
        mod.PARAMS["vwap_pullback_max_gap_pct"] = 1.0
        mod.PARAMS["vwap_pullback_dynamic_enabled"] = False
        ctx = _synthetic_ctx()
        moment = datetime(2026, 12, 21, 10, 0)
        trace = mod._vwap_pullback_effective_for("600000", {}, ctx, moment)
        self.assertEqual(trace["source"], "disabled")
        self.assertFalse(trace["dynamic_on"])
        self.assertEqual(trace["pct"], 0.6)
        self.assertEqual(trace["gap"], 1.0)
        self.assertEqual(len(ctx.bar_calls), 0, "disabled path must not read data")
        self.assertEqual(
            mod._pullback_limit_price(100.0, 101.0, 110.0, 90.0,
                                      pct=trace["pct"], gap=trace["gap"]),
            mod._pullback_limit_price(100.0, 101.0, 110.0, 90.0))
        mod.PARAMS.pop("vwap_pullback_dynamic_enabled", None)
        trace = mod._vwap_pullback_effective_for("600000", {}, ctx, moment)
        self.assertEqual(trace["source"], "disabled")

        # Missing bars/index/unit data must fail open to the base pullback pct.
    def test_missing_data_falls_back_to_base(self):
        mod = self.mod
        mod.PARAMS["vwap_pullback_dynamic_enabled"] = True
        moment = datetime(2026, 12, 21, 10, 0)
        base = float(mod.PARAMS["vwap_pullback_pct"])
        gap_base = float(mod.PARAMS["vwap_pullback_max_gap_pct"])
        bad_ctxs = [
            object(),
            _DynCtx(),
            _DynCtx(bars_handler=lambda a, k: {}),
            _DynCtx(bars_handler=lambda a, k: {
                "600000": _Entry(stime=[], close=[], low=[], volume=[], amount=[])}),
            _DynCtx(bars_handler=lambda a, k: {
                "600000": _Entry(stime=["20261218093500"], close=[10.0],
                                 low=[], volume=[1000.0], amount=[10000.0])}),
        ]
        for ctx in bad_ctxs:
            mod._STATE["vwap_pullback_curves"] = {}
            trace = mod._vwap_pullback_effective_for("600000", {}, ctx, moment)
            self.assertEqual(trace["source"], "fallback_base", trace)
            self.assertEqual(trace["pct"], base)
            self.assertEqual(trace["gap"], gap_base)
            self.assertEqual(
                mod._pullback_limit_price(100.0, 101.0, 110.0, 90.0,
                                          pct=trace["pct"], gap=trace["gap"]),
                _old_limit_price(100.0, 101.0, 110.0, 90.0, base, gap_base))
        minimal = {
            "vwap_pullback_pct": 0.6,
            "vwap_pullback_max_gap_pct": 1.0,
            "vwap_pullback_dynamic_enabled": True,
            "t_macro": {"market_state": "range", "market_state_age_sec": 1},
        }
        mod.PARAMS.clear()
        mod.PARAMS.update(minimal)
        mod._STATE["vwap_pullback_curves"] = {}
        trace = mod._vwap_pullback_effective_for("600000", {}, object(), moment)
        self.assertEqual(trace["source"], "fallback_base")
        self.assertEqual(trace["pct"], 0.6)
        self.assertEqual(trace["gap"], 1.0)
        mod.PARAMS.clear()
        mod._STATE["vwap_pullback_curves"] = {}
        trace = mod._vwap_pullback_effective_for("600000", {}, object(), moment)
        self.assertEqual(trace["source"], "off")
        self.assertEqual(trace["pct"], 0.0)

        # Sparse samples step down cell -> bucket -> all -> base without invention.
    def test_insufficient_samples_ladder(self):
        mod = self.mod
        fixture = _load_fixture()
        cfg = dict(fixture["cfg"])
        args = (fixture["bars_by_day"], fixture["index_bars"], fixture["today"])
        curve = mod._vwap_pullback_build_curve(*args, cfg)
        eff = mod._vwap_pullback_effective(0.6, "09:45", "bull", curve, cfg)
        self.assertEqual(eff["source"], "cell")
        self.assertEqual(eff["samples"], 4)
        self.assertAlmostEqual(eff["pct"], 1.525, delta=1e-9)
        cfg4 = dict(cfg)
        cfg4["min_samples"] = 4
        curve4 = mod._vwap_pullback_build_curve(*args, cfg4)
        self.assertNotIn("2|bear", curve4["cells"])
        eff = mod._vwap_pullback_effective(0.6, "13:30", "bear", curve4, cfg4)
        self.assertEqual(eff["source"], "bucket")
        self.assertEqual(eff["samples"], 8)
        self.assertAlmostEqual(eff["pct"], 1.09, delta=1e-9)
        cfg10 = dict(cfg)
        cfg10["min_samples"] = 10
        curve10 = mod._vwap_pullback_build_curve(*args, cfg10)
        self.assertEqual(curve10["bucket_pooled"], {})
        self.assertNotIn("0|bull", curve10["cells"])
        eff = mod._vwap_pullback_effective(0.6, "13:30", "bear", curve10, cfg10)
        self.assertEqual(eff["source"], "all")
        self.assertEqual(eff["samples"], 17)
        self.assertAlmostEqual(eff["pct"], 1.12, delta=1e-9)
        cfg18 = dict(cfg)
        cfg18["min_samples"] = 18
        curve18 = mod._vwap_pullback_build_curve(*args, cfg18)
        self.assertFalse(curve18["has_all"])
        eff = mod._vwap_pullback_effective(0.6, "13:30", "bear", curve18, cfg18)
        self.assertEqual(eff["source"], "fallback_base")
        self.assertEqual(eff["pct"], 0.6)
        self.assertEqual(eff["samples"], 0)
        invalid = [
            ("fill_prob", 0.0), ("fill_prob", 1.0), ("fill_prob", "x"),
            ("calib_days", 0), ("calib_days", True), ("min_samples", 0),
            ("min_bars_per_day", 0), ("pct_min", 0.0),
            ("pct_max", 0.1), ("ma_window", 0), ("slope_lookback", 0),
            ("scale_minutes", 0), ("forward_sec", 0),
            ("bucket_edges", []), ("bucket_edges", [["10:00", "09:00"]]),
            ("bucket_edges", [["25:00", "26:00"]]),
            ("bucket_edges", [["09:30"]]), ("unit_candidates", []),
            ("unit_candidates", [0]), ("unit_candidates", [True]),
            ("sanity_lo", 0.0), ("sanity_hi", 0.4),
        ]
        for key, bad_value in invalid:
            mut = dict(cfg)
            mut[key] = bad_value
            self.assertFalse(mod._vwap_pullback_cfg_valid(mut),
                             "invalid cfg accepted: %s=%r" % (key, bad_value))
            empty = mod._vwap_pullback_build_curve(*args, mut)
            self.assertEqual(empty["cells"], {})
            self.assertFalse(empty["has_all"])
        self.assertFalse(mod._vwap_pullback_cfg_valid(None))
        mod.PARAMS["vwap_pullback_fill_prob"] = 0.0
        mod.PARAMS["vwap_pullback_dynamic_enabled"] = True
        mod._STATE["vwap_pullback_curves"] = {}
        trace = mod._vwap_pullback_effective_for(
            "600000", {}, _synthetic_ctx(), datetime(2026, 12, 21, 10, 0))
        self.assertEqual(trace["source"], "fallback_base")
        self.assertEqual(trace["pct"], float(mod.PARAMS["vwap_pullback_pct"]))

        # Half-open session buckets and strict-causal regime labels.
    def test_bucket_boundaries_and_regime(self):
        mod = self.mod
        edges = mod.PARAMS["vwap_pullback_bucket_edges"]
        self.assertEqual(edges, EXPECTED_DERIVED_VALUES["vwap_pullback_bucket_edges"])
        cases = [
            ("09:29", -1), ("09:30", 0), ("10:29", 0), ("10:30", 1),
            ("11:29", 1), ("11:30", -1), ("12:59", -1), ("13:00", 2),
            ("13:55", 2), ("13:56", 3), ("14:51", 3), ("14:52", -1),
            ("24:00", -1), ("09:3", -1), ("ab:cd", -1),
        ]
        for hhmm, want in cases:
            self.assertEqual(mod._vwap_pullback_bucket_of(hhmm, edges), want, hhmm)
        self.assertEqual(
            _split_windows(mod.PARAMS["session_windows"]), edges)
        fixture = _load_fixture()
        cfg = fixture["cfg"]
        index_bars = fixture["index_bars"]
        labels = mod._vwap_pullback_regime_labels(
            index_bars, cfg["ma_window"], cfg["slope_lookback"], fixture["today"])
        self.assertEqual(labels, fixture["expected_regime_labels"])
        no_today = [row for row in index_bars if row["day"] not in ("20261221", "2026-12-21")]
        self.assertEqual(
            mod._vwap_pullback_regime_labels(
                no_today, cfg["ma_window"], cfg["slope_lookback"], fixture["today"]),
            labels)
        future = list(index_bars) + [{"day": "20261222", "close": 999.0}]
        self.assertEqual(
            mod._vwap_pullback_regime_labels(
                future, cfg["ma_window"], cfg["slope_lookback"], fixture["today"]),
            labels)
        mutated_today = []
        for row in index_bars:
            if row["day"] in ("20261221", "2026-12-21"):
                mutated_today.append({"day": row["day"], "close": 0.01})
            else:
                mutated_today.append(row)
        self.assertEqual(
            mod._vwap_pullback_regime_labels(
                mutated_today, cfg["ma_window"], cfg["slope_lookback"],
                fixture["today"]), labels)
        curve = {"cells": {"0|range": 1.2, "0|bull": 1.5},
                 "cell_samples": {"0|range": 4, "0|bull": 4},
                 "bucket_pooled": {}, "bucket_samples": {},
                 "all": 0.0, "all_samples": 0, "has_all": False}
        eff = mod._vwap_pullback_effective(0.6, "09:45", "moon", curve, cfg)
        self.assertEqual(eff["source"], "cell")
        self.assertAlmostEqual(eff["pct"], 1.2, delta=1e-9)
        eff = mod._vwap_pullback_effective(0.6, "09:45", "BULL", curve, cfg)
        self.assertEqual(eff["source"], "cell")
        self.assertAlmostEqual(eff["pct"], 1.2, delta=1e-9)
        eff = mod._vwap_pullback_effective(0.6, "09:45", "bull", curve, cfg)
        self.assertAlmostEqual(eff["pct"], 1.5, delta=1e-9)

        # Amount/volume unit divisor picks the first sanity-band candidate.
    def test_unit_divisor_parity(self):
        mod = self.mod
        cands = [100, 10000]
        bars1 = [{"close": 10.0, "volume": 1000.0, "amount": 10000.0}]
        bars100 = [{"close": 10.0, "volume": 1000.0, "amount": 1000000.0}]
        bars10000 = [{"close": 10.0, "volume": 1000.0, "amount": 100000000.0}]
        self.assertEqual(mod._vwap_pullback_unit_divisor(bars1, cands, 0.5, 2.0), 1.0)
        self.assertEqual(mod._vwap_pullback_unit_divisor(bars100, cands, 0.5, 2.0), 100.0)
        self.assertEqual(
            mod._vwap_pullback_unit_divisor(bars10000, cands, 0.5, 2.0), 10000.0)
        bars_bad = [{"close": 10.0, "volume": 1000.0, "amount": 10.0}]
        self.assertIsNone(mod._vwap_pullback_unit_divisor(bars_bad, cands, 0.5, 2.0))
        self.assertIsNone(mod._vwap_pullback_unit_divisor(bars100, [], 0.5, 2.0))
        self.assertIsNone(mod._vwap_pullback_unit_divisor(
            [{"close": 0.0, "volume": 1000.0, "amount": 10000.0}], cands, 0.5, 2.0))
        self.assertIsNone(mod._vwap_pullback_unit_divisor(
            [{"close": 10.0, "volume": 0.0, "amount": 10000.0}], cands, 0.5, 2.0))
        self.assertIsNone(mod._vwap_pullback_unit_divisor(bars1, cands, 0.0, 2.0))
        self.assertIsNone(mod._vwap_pullback_unit_divisor(bars1, cands, 2.0, 2.0))
        # Missing/zero amount falls back to close*volume before divisor choice.
        zero_amt = [{"close": 10.0, "volume": 1000.0, "amount": 0.0}]
        self.assertEqual(
            mod._vwap_pullback_unit_divisor(zero_amt, cands, 0.5, 2.0), 1.0)
        fixture = _load_fixture()
        cfg = fixture["cfg"]
        base_curve = mod._vwap_pullback_build_curve(
            fixture["bars_by_day"], fixture["index_bars"], fixture["today"], cfg)
        scaled = {}
        for day, bars in fixture["bars_by_day"].items():
            scaled[day] = [dict(bar, amount=bar["amount"] * 100.0) for bar in bars]
        scaled_curve = mod._vwap_pullback_build_curve(
            scaled, fixture["index_bars"], fixture["today"], cfg)
        for key, value in base_curve["cells"].items():
            self.assertAlmostEqual(scaled_curve["cells"][key], value, delta=1e-9)
        self.assertAlmostEqual(scaled_curve["all"], base_curve["all"], delta=1e-9)
        synth = _synthetic_bars_by_day()
        synth_cfg = dict(cfg)
        synth_cfg["min_samples"] = 3
        synth_cfg["min_bars_per_day"] = 3
        synth_base = mod._vwap_pullback_build_curve(
            synth, [], "20261221", synth_cfg)
        self.assertTrue(synth_base["has_all"])
        self.assertAlmostEqual(synth_base["all"], 3.0, delta=1e-9)
        zero_synth = {}
        for day, bars in synth.items():
            zero_synth[day] = [dict(bar, amount=0.0) for bar in bars]
        zero_curve = mod._vwap_pullback_build_curve(
            zero_synth, [], "20261221", synth_cfg)
        self.assertTrue(zero_curve["has_all"], "zero amount lost the day")
        self.assertAlmostEqual(
            zero_curve["all"], synth_base["all"], delta=1e-9)
        for mult in (100.0, 10000.0):
            scaled_synth = {}
            for day, bars in synth.items():
                scaled_synth[day] = [
                    dict(bar, amount=bar["amount"] * mult) for bar in bars]
            got = mod._vwap_pullback_build_curve(
                scaled_synth, [], "20261221", synth_cfg)
            self.assertTrue(got["has_all"], "mult %s lost the day" % mult)
            self.assertAlmostEqual(got["all"], synth_base["all"], delta=1e-9)
            for key, value in synth_base["cells"].items():
                self.assertAlmostEqual(got["cells"][key], value, delta=1e-9)

        # max_gap widens only when calibration hit and gap_base was explicitly > 0.
    def test_dynamic_max_gap_widens_only_on_calibrated_source(self):
        mod = self.mod
        self.assertAlmostEqual(
            mod._vwap_pullback_effective_gap(1.0, 1.5, "cell", True), 1.5)
        self.assertAlmostEqual(
            mod._vwap_pullback_effective_gap(1.0, 1.5, "bucket", True), 1.5)
        self.assertAlmostEqual(
            mod._vwap_pullback_effective_gap(1.0, 1.5, "all", True), 1.5)
        self.assertEqual(mod._vwap_pullback_effective_gap(0.0, 1.5, "cell", True), 0.0)
        self.assertEqual(mod._vwap_pullback_effective_gap(-1.0, 1.5, "cell", True), -1.0)
        self.assertEqual(mod._vwap_pullback_effective_gap(1.0, 0.8, "cell", True), 1.0)
        self.assertEqual(
            mod._vwap_pullback_effective_gap(1.0, 1.5, "fallback_base", True), 1.0)
        self.assertEqual(mod._vwap_pullback_effective_gap(1.0, 1.5, "cell", False), 1.0)
        self.assertEqual(
            mod._vwap_pullback_effective_gap(1.0, 1.5, "outside_session", True), 1.0)
        mod.PARAMS["vwap_pullback_dynamic_enabled"] = True
        mod.PARAMS["vwap_pullback_max_gap_pct"] = 1.0
        ctx = _synthetic_ctx()
        cloud_doc = {"day": "20261221", "curves": {
            "600000.SH": mod._vwap_pullback_build_curve(
                _synthetic_bars_by_day(), [], "20261221",
                mod._vwap_pullback_cfg_from_params())}}
        mod.PARAMS["vwap_pullback_curves"] = cloud_doc
        mod._STATE["vwap_pullback_curves"] = {}
        trace = mod._vwap_pullback_effective_for(
            "600000.SH", {}, ctx, datetime(2026, 12, 21, 10, 0))
        self.assertEqual(trace["source"], "cell")
        self.assertEqual(trace["curve_src"], "cloud")
        self.assertEqual(trace["bucket"], 0)
        self.assertEqual(trace["regime"], "range")
        self.assertEqual(trace["samples"], 33)
        self.assertAlmostEqual(trace["pct"], 3.0, delta=1e-9)
        self.assertAlmostEqual(trace["gap"], 3.0, delta=1e-9)
        mod._STATE["vwap_pullback_curves"] = {}
        mod.PARAMS["vwap_pullback_max_gap_pct"] = 0.0
        trace = mod._vwap_pullback_effective_for(
            "600000.SH", {}, _synthetic_ctx(), datetime(2026, 12, 21, 10, 0))
        self.assertAlmostEqual(trace["pct"], 3.0, delta=1e-9)
        self.assertEqual(trace["gap"], 0.0)
        mod._STATE["vwap_pullback_curves"] = {}
        mod._STATE.pop("vwap_pullback_box", None)
        mod.PARAMS["vwap_pullback_curves"] = cloud_doc
        mod.PARAMS["vwap_pullback_max_gap_pct"] = 1.0
        mod.PARAMS["vwap_pullback_dynamic_enabled"] = False
        trace = mod._vwap_pullback_effective_for(
            "600000.SH", {}, _synthetic_ctx(), datetime(2026, 12, 21, 10, 0))
        self.assertAlmostEqual(trace["pct"], 0.6, delta=1e-9)
        self.assertEqual(trace["gap"], 1.0)

        # Curve cache is day-scoped; missing days are negative-cached too.
    def test_cache_once_per_day_and_negative_cache(self):
        mod = self.mod
        mod.PARAMS["vwap_pullback_dynamic_enabled"] = True
        mod.PARAMS["vwap_pullback_curves"] = {"day": "", "curves": {}}
        ctx = _synthetic_ctx()
        moment = datetime(2026, 12, 21, 10, 0)
        # effective_for only enqueues; the pump is the sole market-data caller.
        first = mod._vwap_pullback_effective_for("600000.SH", {}, ctx, moment)
        self.assertEqual(first["source"], "fallback_base")
        self.assertEqual(len(ctx.bar_calls), 0)
        mod._vwap_pullback_box_pump(ctx, moment)
        self.assertEqual(len(ctx.bar_calls), 1, "pump fetches once")
        self.assertEqual(len(ctx.index_calls), 1)
        second = mod._vwap_pullback_effective_for("600000.SH", {}, ctx, moment)
        self.assertEqual(second["curve_src"], "box")
        self.assertEqual(second["source"], "cell")
        self.assertEqual(len(ctx.bar_calls), 1, "box cache must stick")
        mod._vwap_pullback_effective_for("600000.SH", {}, ctx,
                                         datetime(2026, 12, 21, 13, 30))
        self.assertEqual(len(ctx.bar_calls), 1, "same-day different hhmm stays cached")
        mod._vwap_pullback_effective_for("600001.SH", {}, ctx, moment)
        mod._vwap_pullback_box_pump(ctx, moment)
        self.assertEqual(len(ctx.bar_calls), 2, "different symbol must refetch")
        mod._vwap_pullback_effective_for("600000.SH", {}, ctx,
                                         datetime(2026, 12, 22, 10, 0))
        mod._vwap_pullback_box_pump(ctx, datetime(2026, 12, 22, 10, 0))
        self.assertEqual(len(ctx.bar_calls), 3, "cross-day must refetch")
        mod.PARAMS["vwap_pullback_scale_minutes"] = 15
        mod._STATE.pop("vwap_pullback_box", None)
        mod.PARAMS["vwap_pullback_curves"] = {"day": "", "curves": {}}
        mod._vwap_pullback_effective_for("600000.SH", {}, ctx, moment)
        mod._vwap_pullback_box_pump(ctx, moment)
        self.assertEqual(len(ctx.bar_calls), 4, "different scale must refetch")
        self.assertEqual(ctx.bar_calls[-1][1].get("period"), "15m")
        mod.PARAMS["vwap_pullback_scale_minutes"] = 5
        neg = _DynCtx(bars_handler=lambda a, k: {})
        mod._STATE.pop("vwap_pullback_box", None)
        mod._now_ts = staticmethod(lambda: 1000.0)
        trace = mod._vwap_pullback_effective_for("600000.SH", {}, neg, moment)
        self.assertEqual(trace["source"], "fallback_base")
        mod._vwap_pullback_box_pump(neg, moment)
        self.assertEqual(
            len([c for c in neg.bar_calls if c[1].get("period") == "5m"]), 1)
        self.assertEqual(len(neg.bar_calls), 2, "5m miss tries 1m once")
        trace = mod._vwap_pullback_effective_for("600000.SH", {}, neg, moment)
        self.assertEqual(trace["source"], "fallback_base")
        mod._vwap_pullback_box_pump(neg, moment)
        self.assertEqual(len(neg.bar_calls), 2, "cooldown must skip refetch")
        box = mod._STATE["vwap_pullback_box"]
        self.assertEqual(box["missing"]["600000.SH"]["reason"], "no_bars")

        # Historical fetch uses keyword 5m get_market_data_ex and never downloads.
    def test_fetch_shape_is_positional_5m_no_download(self):
        mod = self.mod
        ctx = _synthetic_ctx()
        mod.PARAMS["vwap_pullback_dynamic_enabled"] = True
        cfg = mod._vwap_pullback_cfg_from_params()
        bars_by_day = mod._vwap_pullback_fetch_bars(
            ctx, "600000", 1056, 5, "20261221")
        self.assertTrue(bars_by_day)
        args, kwargs = ctx.bar_calls[0]
        self.assertEqual(args[0], ["open", "high", "low", "close",
                                   "volume", "amount", "stime"])
        self.assertEqual(args[1], [mod._qmt_code("600000")])
        self.assertEqual(kwargs.get("period"), "5m")
        self.assertEqual(kwargs.get("count"), 1056)
        self.assertEqual(len(args), 2)
        index_bars = mod._vwap_pullback_fetch_index(ctx, 45, "20261221")
        self.assertEqual(index_bars, [])
        iargs, ikwargs = ctx.index_calls[0]
        self.assertEqual(iargs[0], ["close", "volume", "amount"])
        self.assertEqual(iargs[1], ["000001.SH"])
        self.assertEqual(ikwargs.get("period"), "1d")
        self.assertEqual(ikwargs.get("count"), 45)
        bars_src = inspect.getsource(mod._vwap_pullback_fetch_bars)
        index_src = inspect.getsource(mod._vwap_pullback_fetch_index)
        self.assertNotIn("download_history_data", bars_src)
        self.assertNotIn("download_history_data", index_src)
        self.assertTrue(cfg["bucket_edges"])
        curve_wrap = mod._vwap_pullback_curve_for(
            ctx, "600002", datetime(2026, 12, 21, 10, 0), cfg)
        self.assertEqual(curve_wrap["reason"], "")
        cargs, ckwargs = ctx.bar_calls[-1]
        self.assertEqual(ckwargs.get("count"),
                         (int(cfg["calib_days"]) + 2) * 48)

    # 5m unavailable -> local 1m rows aggregated into 5m bars.
    def test_fetch_falls_back_to_local_1m_aggregation(self):
        mod = self.mod
        stamps = []
        for start, end in ((9 * 60 + 31, 11 * 60 + 30),
                           (13 * 60 + 1, 15 * 60)):
            for minute in range(start, end + 1):
                stamps.append("20261218%02d%02d00" % (minute // 60, minute % 60))
        entry_1m = _Entry(
            stime=stamps,
            open=[10.0] * len(stamps),
            high=[10.1] * len(stamps),
            low=[9.9] * len(stamps),
            close=[10.0] * len(stamps),
            volume=[100.0] * len(stamps),
            amount=[1000.0] * len(stamps))
        periods = []

        def handler(args, kwargs):
            period = kwargs.get("period")
            if period is None and len(args) >= 3:
                period = args[2]
            periods.append(period)
            if period == "1m":
                return {args[1][0]: entry_1m}
            return {}

        ctx = _DynCtx(bars_handler=handler)
        bars_by_day = mod._vwap_pullback_fetch_bars(
            ctx, "600000", 48, 5, "20261221")
        self.assertIn("5m", periods)
        self.assertIn("1m", periods)
        self.assertEqual(sorted(bars_by_day.keys()), ["20261218"])
        bars = bars_by_day["20261218"]
        self.assertEqual(len(bars), 48)
        self.assertEqual(bars[0]["hhmm"], "09:35")
        self.assertEqual(bars[-1]["hhmm"], "15:00")
        self.assertEqual(bars[0]["close"], 10.0)
        self.assertEqual(bars[0]["low"], 9.9)
        self.assertEqual(bars[0]["volume"], 500.0)
        self.assertEqual(bars[0]["amount"], 5000.0)

        # Today regime comes from fresh t_macro or flow snapshot, else range.
    def test_today_regime_freshness(self):
        mod = self.mod
        moment = datetime(2026, 12, 21, 10, 0)
        mod.PARAMS["flow_snapshot"] = None
        mod._STATE.pop("flow_snapshot_state", None)
        mod.PARAMS["t_macro"] = {"market_state": "bull", "market_state_age_sec": 10}
        self.assertEqual(mod._vwap_pullback_today_regime(moment), "bull")
        mod.PARAMS["t_macro"] = {"market_state": "bear", "market_state_age_sec": 10}
        self.assertEqual(mod._vwap_pullback_today_regime(moment), "bear")
        mod.PARAMS["t_macro"] = {"market_state": "range", "market_state_age_sec": 10}
        self.assertEqual(mod._vwap_pullback_today_regime(moment), "range")
        mod.PARAMS["t_macro"] = {"market_state": "moon", "market_state_age_sec": 10}
        self.assertEqual(mod._vwap_pullback_today_regime(moment), "range")
        mod.PARAMS["t_macro"] = {
            "market_state": "bull",
            "market_state_age_sec": 10,
            "asof_age_sec": 999999,
        }
        self.assertEqual(mod._vwap_pullback_today_regime(moment), "bull")
        mod.PARAMS["t_macro"] = {
            "market_state": "bull",
            "asof_age_sec": 1,
        }
        self.assertEqual(mod._vwap_pullback_today_regime(moment), "range",
                         "asof_age_sec must never stand in for market_state_age_sec")
        for bad_t_macro in (
            {"market_state": "bull", "market_state_age_sec": 901},
            {"market_state": "bull", "market_state_age_sec": -1},
            {"market_state": "bull", "market_state_age_sec": True},
            {"market_state": "bull"},
            {"market_state": "moon", "market_state_age_sec": 10},
        ):
            mod._STATE.pop("flow_snapshot_state", None)
            mod.PARAMS["t_macro"] = bad_t_macro
            self.assertEqual(mod._vwap_pullback_today_regime(moment), "range",
                             "bad t_macro accepted: %r" % (bad_t_macro,))
        mod.PARAMS["t_macro"] = {"market_state": "bull", "market_state_age_sec": 800}
        self.assertEqual(mod._vwap_pullback_today_regime(moment), "bull")
        mod.PARAMS["t_macro"] = {
            "market_state": "bull", "market_state_age_sec": 901,
            "asof_age_sec": 1,
        }
        fixed_now = 1000000.0
        mod._now_ts = lambda: fixed_now
        mod._STATE.pop("flow_snapshot_state", None)
        mod.PARAMS["flow_snapshot"] = {
            "day": "20261221", "baked_at": fixed_now - 100.0,
            "market_state": "bear", "market_delta": 0.1, "sector_delta": {}}
        self.assertEqual(mod._vwap_pullback_today_regime(moment), "bear")
        mod._STATE.pop("flow_snapshot_state", None)
        mod.PARAMS["flow_snapshot"]["day"] = "20261220"
        self.assertEqual(mod._vwap_pullback_today_regime(moment), "range")
        mod._STATE.pop("flow_snapshot_state", None)
        mod.PARAMS["flow_snapshot"]["day"] = "20261221"
        mod.PARAMS["flow_snapshot"]["baked_at"] = fixed_now - 2701.0
        self.assertEqual(mod._vwap_pullback_today_regime(moment), "range")
        mod._STATE.pop("flow_snapshot_state", None)
        mod.PARAMS["flow_snapshot"]["baked_at"] = fixed_now - 100.0
        mod.PARAMS["flow_snapshot"]["market_state"] = "moon"
        self.assertEqual(mod._vwap_pullback_today_regime(moment), "range")
        mod._STATE.pop("flow_snapshot_state", None)
        mod.PARAMS["flow_snapshot"]["market_state"] = "bear"
        mod.PARAMS["flow_snapshot_ttl_sec"] = 0
        mod._now_ts = lambda: fixed_now
        mod.PARAMS["t_macro"] = {}
        self.assertEqual(mod._vwap_pullback_today_regime(moment), "bear")
        for non_strict in (1, "true", None):
            mod.PARAMS["vwap_pullback_dynamic_enabled"] = non_strict
            mod._STATE["vwap_pullback_curves"] = {}
            trace = mod._vwap_pullback_effective_for(
                "600000", {}, object(), moment)
            self.assertEqual(trace["source"], "disabled",
                             "dynamic flag %r must not enable dynamic" % non_strict)
        mod.PARAMS["vwap_pullback_dynamic_enabled"] = True
        mod._STATE["vwap_pullback_curves"] = {}
        trace = mod._vwap_pullback_effective_for("600000", {}, object(), moment)
        self.assertEqual(trace["source"], "fallback_base")

        # Bar stamp parsing rejects epoch-like shapes and aligns today tail.
    def test_stamp_parse_and_tail_alignment(self):
        mod = self.mod
        parts = mod._vwap_pullback_stamp_parts
        self.assertEqual(parts("20261221"), ("20261221", None))
        self.assertEqual(parts("202612210935"), ("20261221", "0935"))
        self.assertEqual(parts("20261221093500"), ("20261221", "0935"))
        self.assertEqual(parts("2026-12-21 09:35:00"), ("20261221", "0935"))
        self.assertEqual(parts("2026-12-21"), ("20261221", None))
        for bad in ("1700000000", "1700000000000", "19991221", "20261321",
                    "20261200", "202612212460", "20261221093560", "abc", "",
                    "20261221x", "2026/12/21", "20261221093000.0"):
            self.assertIsNone(parts(bad), bad)
        stamps = ["20261216094000", "20261216093500", "20261216094500"]
        entry = _Entry(stime=stamps, close=[11.0, 10.0, 12.0],
                       low=[10.5, 9.5, 11.5], volume=[100.0, 100.0, 100.0],
                       amount=[1100.0, 1000.0, 1200.0])
        ctx = _DynCtx(bars_handler=lambda a, k: {"600000.SH": entry})
        got = mod._vwap_pullback_fetch_bars(ctx, "600000", 10, 5, "20261221")
        self.assertIsNotNone(got)
        self.assertEqual(len(got["20261216"]), 3)
        self.assertEqual(got["20261216"][2]["hhmm"], "09:45")
        tail_entry = _Entry(stime=["20261216093500", "20261216094000",
                                   "20261216094500", "20261216095000",
                                   "20261216095500"],
                            close=[10.0, 11.0, 12.0],
                            low=[9.5, 10.5, 11.5],
                            volume=[100.0, 100.0, 100.0],
                            amount=[1000.0, 1100.0, 1200.0])
        ctx2 = _DynCtx(bars_handler=lambda a, k: {"600000.SH": tail_entry})
        got = mod._vwap_pullback_fetch_bars(ctx2, "600000", 10, 5, "20261221")
        self.assertIsNotNone(got)
        bars = got["20261216"]
        self.assertEqual([b["hhmm"] for b in bars], ["09:45", "09:50", "09:55"])
        self.assertEqual([b["low"] for b in bars], [9.5, 10.5, 11.5])
        day_only = _Entry(stime=["20261216"],
                          close=[10.0], low=[9.0], volume=[100.0], amount=[1000.0])
        ctx3 = _DynCtx(bars_handler=lambda a, k: {"600000.SH": day_only})
        self.assertIsNone(
            mod._vwap_pullback_fetch_bars(ctx3, "600000", 10, 5, "20261221"))
        today_only = _Entry(stime=["20261221093500"],
                            close=[10.0], low=[9.0], volume=[100.0],
                            amount=[1000.0])
        ctx4 = _DynCtx(bars_handler=lambda a, k: {"600000.SH": today_only})
        self.assertIsNone(
            mod._vwap_pullback_fetch_bars(ctx4, "600000", 10, 5, "20261221"))
        index_entry = _Entry(
            stime=["20261217", "2026-12-18", "202612180000", "20261221", "20261221"],
            close=[100.0, 101.0, 102.0, 120.0, 130.0])
        idx_ctx = _DynCtx(index_handler=lambda a, k: {"000001.SH": index_entry})
        got_index = mod._vwap_pullback_fetch_index(idx_ctx, 20, "20261221")
        self.assertEqual(got_index, [("20261217", 100.0), ("20261218", 102.0)])
        bare_ctx = _DynCtx(index_handler=lambda a, k: {"000001": index_entry})
        self.assertEqual(
            mod._vwap_pullback_fetch_index(bare_ctx, 20, "20261221"), got_index)
        state = {"n": 0}

        def positional_handler(args, kwargs):
            state["n"] += 1
            if kwargs.get("period") == "1d":
                raise TypeError("keyword unsupported")
            return {"000001.SH": index_entry}

        pos_ctx = _DynCtx(index_handler=positional_handler)
        self.assertEqual(
            mod._vwap_pullback_fetch_index(pos_ctx, 20, "20261221"), got_index)
        self.assertEqual(state["n"], 2)
        pargs, _ = pos_ctx.index_calls[-1]
        self.assertEqual(pargs[2], "1d")
        self.assertEqual(pargs[5], 20)


# End-to-end box-side buy leg behavior with the dynamic calibration enabled.
class BoxIntegrationTest(_Base):
    @classmethod
    def setUpClass(cls):
        super(BoxIntegrationTest, cls).setUpClass()
        cls._orig_total = staticmethod(cls.mod._account_total_asset)

        # Reset mutable module state before every test case.
    def setUp(self):
        super(BoxIntegrationTest, self).setUp()
        mod = self.mod
        mod.PARAMS.update({
            "sizing_enabled": True,
            "order_amount_cap": 20000.0,
            "min_order_amount": 10000.0,
            "daily_buy_cap": 150000.0,
            "per_trade_position_pct": 0.5,
            "max_total_position_pct": 1.0,
            "missing_key_target_cap": 1.0,
            "min_cash_reserve": 0.0,
            "lot_size": 100.0,
            "side_policy_enabled": False,
            "open_buys_grace_sec": 120.0,
            "buy_confirm_rounds": 2,
            "buy_confirm_min_gap_sec": 60.0,
            "buy_confirm_min_span_sec": 180.0,
            "buy_confirm_reset_sec": 300.0,
            "entry_pullback_chase_guard": True,
            "entry_price_mode": "vwap_pullback",
            "vwap_pullback_pct": 0.6,
            "vwap_pullback_max_gap_pct": 1.0,
            "vwap_pullback_dynamic_enabled": True,
            "t_macro": {"market_state": "range", "market_state_age_sec": 10},
            "flow_snapshot": None,
        })
        mod._STATE.update({
            "open_buys": {}, "open_buys_day": "20261221",
            "sent": set(), "buy_intents": set(), "buy_amounts": {},
            "buy_seen": {}, "buy_tries": {}, "buy_tries_day": "",
            "basis": {}, "basis_day": "", "sell_obs": {}, "sell_obs_day": "",
            "tp_fired": set(), "tp_stage_mem": {},
            "ops": [], "cancel_tried": [], "warned": {}, "last_round": 0.0,
            "acct": "8001", "acct_type": "", "round_moment": _MID_SESSION,
            "cash_probe_done": False, "cash_probe_positions": {},
            "vwap_pullback_curves": {}, "vwap_pullback_logged": set(),
        })
        mod._SANDBOX_FNS.clear()
        self._logs = []

        # Restore the patched clock/logger seams after every test.
    def tearDown(self):
        super(BoxIntegrationTest, self).tearDown()
        self.mod._account_total_asset = self._orig_total
        self.mod._SANDBOX_FNS.clear()

    # Reset _STATE before each round simulation so caches do not leak across cases.
    def _reset_round(self, tick, signal_price=14.01, day="20261221"):
        mod = self.mod
        self.placed = []
        counter = _Counter(positions=[_pos("600001.SH", qty=1000, cost=78.827,
                                          mv=78827.0)])
        mod._SANDBOX_FNS.update({
            "passorder": lambda *a: self.placed.append(a),
            "cancel": lambda *a: None,
            "get_account": lambda *a: "8001",
            "get_trade_detail_data": counter})
        mod._STATE.update({
            "sent": set(), "buy_intents": set(), "buy_amounts": {},
            "buy_seen": {}, "buy_tries": {}, "buy_tries_day": "",
            "open_buys": {}, "open_buys_day": day,
            "basis": {}, "basis_day": "", "sell_obs": {}, "sell_obs_day": "",
            "tp_fired": set(), "tp_stage_mem": {},
            "ops": [], "cancel_tried": [], "warned": {}, "last_round": 0.0,
            "acct": "8001", "acct_type": "",
            "cash_probe_done": False, "cash_probe_positions": {},
            "vwap_pullback_curves": {}, "vwap_pullback_logged": set(),
        })
        mod._STATE.pop("flow_snapshot_state", None)
        mod.PARAMS["symbols"] = ["000009.SZ"]
        mod.PARAMS["industry_map"] = {"000009.SZ": "BANK", "600001.SH": "ENERGY"}
        mod.PARAMS["concept_map"] = {"000009.SZ": "CSI", "600001.SH": "OTHER"}
        mod.PARAMS["emergency_stop"] = False
        # 2026-12-29: bull is shift-only; synthetic buy goes through a ported rule.
        mod.PARAMS["rule_arm"] = {"fac_vwap_dynamic_probe": "live"}
        mod.PARAMS["enabled_strategies"] = list(
            mod.PARAMS.get("enabled_strategies") or []) + ["fac_vwap_dynamic_probe"]
        mod.PARAMS["_PORTED_RULES_FORCED_OFF"] = True
        mod._PORTED_RULES.clear()

        # Local rule stub returning one buy signal for the target symbol.
        def one_signal(params, ctx):
            if ctx.get("symbol") != "000009.SZ":
                return None
            return {"side": "buy", "short_code": "FC000009", "qty": 1400,
                    "price": signal_price, "amount": round(signal_price * 1400, 2),
                    "symbol": "000009.SZ"}
        mod._PORTED_RULES["fac_vwap_dynamic_probe"] = (one_signal, "fac_vwap_dynamic_probe")
        mod._account_total_asset = lambda: 100000.0
        mod._log = lambda text: self._logs.append(text)
        self.clock = _Clock()
        mod.time = self.clock
        self.ctx = _RoundCtx({"000009.SZ": tick},
                             _bars_entry_from_map(_synthetic_bars_by_day()))
        mod._STATE.pop("vwap_pullback_box", None)
        warm = datetime(int(day[0:4]), int(day[4:6]), int(day[6:8]), 10, 0)
        mod._vwap_pullback_box_enqueue("000009.SZ", warm)
        # warm the box self-calibrated curve once (the pump runs at round tail)
        mod._vwap_pullback_box_pump(self.ctx, warm)
        return counter

    def _round(self, when):
        self.clock.now = when.timestamp()
        return self.mod.run_round(self.ctx, when)

        # Chase guard and limit price share the same effective pct.
    def test_chase_guard_uses_effective_pct(self):
        mod = self.mod
        # A) market below the calibrated target: guard must hit.
        tick = _tick(13.60, vwap=14.13)
        self._reset_round(tick, signal_price=14.20)
        out = self._round(datetime(2026, 12, 21, 10, 0, 0))
        reasons = [s["reason"] for s in out["skipped"]]
        self.assertIn("vwap_pullback_passed", reasons,
                      "calibrated target below market must hit the guard: %s" % reasons)
        self.assertEqual(len(self.placed), 0)
        self.assertEqual(out.get("priced") or [], [])
        # B) last sits between old base target (14.045) and calibrated target
        # (13.706): calibrated pct must let it reprice at 13.71, while the old
        # base pct would have skipped it -- proves guard and limit share _pb_pct.
        tick = _tick(13.90, vwap=14.13)
        self._reset_round(tick, signal_price=14.20)
        out = self._round(datetime(2026, 12, 21, 10, 0, 0))
        reasons = [s["reason"] for s in out["skipped"]]
        self.assertNotIn("vwap_pullback_passed", reasons,
                         "guard used the base target instead of the effective pct: %s"
                         % reasons)
        priced = out.get("priced") or []
        self.assertTrue(priced, "effective target must reprice below signal: %s" % out)
        self.assertAlmostEqual(float(priced[0]["price"]), 13.71, places=2)
        self.assertAlmostEqual(float(priced[0]["pct_eff"]), 3.0, places=6)
        mod.PARAMS["vwap_pullback_dynamic_enabled"] = False
        self._reset_round(tick, signal_price=14.20)
        out = self._round(datetime(2026, 12, 21, 10, 0, 0))
        reasons = [s["reason"] for s in out["skipped"]]
        self.assertIn("vwap_pullback_passed", reasons,
                      "disabled dynamic must restore the base target: %s" % reasons)
        self.assertEqual(out.get("priced") or [], [])

        # priced rows carry the seven calibration trace fields.
    def test_priced_trace_fields(self):
        mod = self.mod
        tick = _tick(14.20, vwap=14.13)
        self._reset_round(tick, signal_price=14.30)
        out = self._round(datetime(2026, 12, 21, 10, 0, 0))
        priced = out.get("priced") or []
        self.assertTrue(priced, "pricing leg did not run: %s" % out)
        entry = priced[0]
        self.assertAlmostEqual(float(entry["price"]), 13.77, places=2)
        self.assertEqual(entry["pct_base"], 0.6)
        self.assertAlmostEqual(float(entry["pct_eff"]), 3.0, places=6)
        self.assertAlmostEqual(float(entry["gap_eff"]), 3.0, places=6)
        self.assertEqual(entry["bucket"], 0)
        self.assertEqual(entry["regime"], "range")
        self.assertEqual(entry["source"], "cell")
        self.assertEqual(entry["samples"], 33)
        trace = {"base": 0.6, "pct": 3.0, "gap": 3.0, "bucket": 0,
                 "regime": "range", "source": "cell", "samples": 33}
        mod._vwap_pullback_log_once("20261221", "FC000009", trace)
        mod._vwap_pullback_log_once("20261221", "FC000009", trace)
        lines = [ln for ln in self._logs if "vwap_pullback " in ln]
        self.assertEqual(len(lines), 1, "log_once must throttle per day|short|source")
        for token in ("pct_base=0.60", "pct_eff=3.00", "gap_eff=3.00",
                      "bucket=0", "regime=range", "source=cell", "samples=33"):
            self.assertIn(token, lines[0])
        mod._vwap_pullback_log_once("20261221", "FC000009",
                                    dict(trace, source="fallback_base",
                                         pct=0.6, gap=1.0, samples=0))
        lines = [ln for ln in self._logs if "vwap_pullback " in ln]
        self.assertEqual(len(lines), 2)
        self._logs[:] = []
        self._reset_round(tick, signal_price=13.50)
        out = self._round(datetime(2026, 12, 21, 10, 0, 0))
        self.assertEqual(out.get("priced") or [], [],
                         "patient limit below target must keep its own price")
        lines = [ln for ln in self._logs if "vwap_pullback " in ln]
        self.assertEqual(len(lines), 1,
                         "unrepriced round must still emit one trace line")
        self.assertIn("source=cell", lines[0])
        out = self._round(datetime(2026, 12, 21, 10, 0, 0))
        lines = [ln for ln in self._logs if "vwap_pullback " in ln]
        self.assertEqual(len(lines), 1, "second round must not duplicate the line")

        # Factory defaults are on and the artifact stays pure ASCII.
    def test_defaults_and_ascii(self):
        mod = self.mod
        params = mod.PARAMS
        for key, want in EXPECTED_DERIVED_VALUES.items():
            self.assertEqual(params[key], want, key)
        self.assertEqual(
            sorted(k for k in params if k.startswith("vwap_pullback_")),
            sorted(EXPECTED_PULLBACK_KEYS))
        with open(os.path.join(REPO, "qmt_gateway", "local_executor_params.json"),
                  "r") as handle:
            raw_params = json.load(handle)["params"]
        for key, want in EXPECTED_DERIVED_VALUES.items():
            self.assertEqual(raw_params[key], want, key)
        self.assertEqual(
            sorted(k for k in raw_params if k.startswith("vwap_pullback_")),
            sorted(EXPECTED_PULLBACK_KEYS))
        for path in (STRATEGY_SRC, EXECUTOR_SRC):
            with open(path, "rb") as handle:
                raw = handle.read()
            self.assertTrue(all(b < 128 for b in raw),
                            "non-ASCII byte in %s" % path)
        fetch_src = inspect.getsource(mod._vwap_pullback_fetch_bars)
        self.assertNotIn("download_history_data", fetch_src)


if __name__ == "__main__":
    unittest.main()
