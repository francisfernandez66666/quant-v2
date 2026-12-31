# test_ported_sell_line_20261231.py -- ported sell confirmation criterion line.
import copy
import datetime
import importlib.util
import io
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from contextlib import redirect_stdout
from pathlib import Path

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
REPO = os.path.dirname(GW_DIR)
sys.path.insert(0, GW_DIR)

_MID_SESSION = datetime.datetime(2026, 11, 27, 10, 30)
_CN = datetime.timezone(datetime.timedelta(hours=8))


def _cst(h, m):
    return datetime.datetime(2026, 11, 27, h, m, tzinfo=_CN).timestamp()


class _FakeContext(object):
    def __init__(self, ticks):
        self._ticks = ticks

    def get_full_tick(self, symbols):
        return dict((s, self._ticks.get(s, {})) for s in symbols)

    def get_market_data_ex(self, *args, **kwargs):
        return {}


# Build a sandbox artifact and load it as a Python module.
def _load_sandbox(out_dir):
    builder = os.path.join(REPO, "scripts", "build_local_executor.py")
    proc = subprocess.run([sys.executable, builder, "--target", "sandbox",
                           "--out-dir", out_dir], capture_output=True, text=True,
                          cwd=REPO)
    path = ""
    for token in proc.stdout.replace("\n", " ").split():
        if token.startswith("artifact="):
            path = token.split("=", 1)[1]
    if proc.returncode != 0 or not path:
        raise AssertionError("sandbox build failed: %s" % (proc.stdout + proc.stderr)[-800:])
    spec = importlib.util.spec_from_file_location("sandbox_ported_sell_line", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class PortedSellLineTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp(prefix="qmtp-ported-line-")
        cls.mod = _load_sandbox(cls.dir)

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.dir, ignore_errors=True)

        # Reset baked params, state, ported rules and _f_derived per case.
    def setUp(self):
        m = self.mod
        self.symbol = "301606.SZ"
        self.day = "20261127"
        self.t0 = _cst(11, 17)
        self.saved_params = copy.deepcopy(m.PARAMS)
        self.saved_state = copy.deepcopy(m._STATE)
        self.saved_ported = dict(m._PORTED_RULES)
        self._orig_f_derived = getattr(m, "_f_derived", None)
        self._had_f_derived = hasattr(m, "_f_derived")
        m.PARAMS["symbols"] = [self.symbol]
        m.PARAMS["hot_pool"] = {}
        m.PARAMS["tp_plan"] = {"20261127": {"301606": {
            "limit_pct": 19.9, "prev_close": 65.66}}}
        m.PARAMS["sell_confirm_window_min"] = 15
        m.PARAMS["sell_confirm_window_cap_min"] = 30
        m.PARAMS["sell_confirm_rebound_pct"] = 0.7
        m.PARAMS["sell_confirm_reset_buffer_pct"] = 0.5
        m.PARAMS["sell_confirm_close_reserve_min"] = 0
        m.PARAMS["sell_confirm_monotonic_enabled"] = True
        m.PARAMS["buy_confirm_monotonic_enabled"] = True
        m.PARAMS["protective_waterline_enabled"] = True
        m.PARAMS["rule_arm"] = dict(m.PARAMS.get("rule_arm") or {})
        for kind in self.saved_ported:
            m.PARAMS["rule_arm"][kind] = "off"
        m._STATE.update({
            "acct": "8001", "acct_ok": True, "acct_type": "", "ops": [],
            "cancel_tried": [], "warned": {}, "last_round": 0.0,
            "sent": set(), "buy_intents": set(), "buy_amounts": {},
            "buy_seen": {}, "buy_intent": {}, "buy_seen_day": "",
            "basis": {}, "basis_day": "", "sell_obs": {}, "sell_obs_day": "",
            "sell_lines": {}, "sell_obs_restore_day": "",
            "sell_obs_snap_body": "", "sell_obs_snap_at": 0.0,
            "sell_obs_snap_emitted": False, "sell_obs_counters": {},
            "sell_obs_restore_fail_seen": set(),
        })
        self.placed = []
        self.price = 63.51
        self.now = self.t0
        m._now_ts = lambda: self.now
        m._trade_session_ok = lambda *a, **k: (True, "")
        m._live_orders = lambda: ([], True)
        m._positions = lambda: {self.symbol: {
            "qty": 300, "cost": 65.4978, "can_use": 300,
            "last_price": self.price, "price": self.price}}
        m._cash = lambda: 100000.0
        m._account_total_asset = lambda: 100000.0
        m._deals = lambda: []
        m._probe_price_channels = lambda *a, **k: None
        m._subscribe_held = lambda *a, **k: None
        m._subscribe_1m_held = lambda *a, **k: None
        m._batch_ticks = lambda *a, **k: None
        m._flow_round_prepare = lambda *a, **k: None
        m._flow_readout = lambda *a, **k: None
        m._pump_legacy_downloads = lambda *a, **k: None
        m._reconcile_session_intents = lambda *a, **k: None
        m.rule_fillable = lambda p, c, side: (True, "")
        m._place = lambda ctx, signal: (self.placed.append(signal) or True, "")
        m.rule_pullback_buy = lambda p, c: None
        m.rule_take_profit = lambda p, c: None
        m.rule_take_profit_clear = lambda p, c: None
        m.rule_reduce_position = lambda p, c: None
        m.rule_stop_loss = lambda p, c: None
        m._PORTED_RULES = dict(self.saved_ported)

    def tearDown(self):
        m = self.mod
        m.PARAMS.clear()
        m.PARAMS.update(self.saved_params)
        m._STATE.clear()
        m._STATE.update(self.saved_state)
        m._PORTED_RULES.clear()
        m._PORTED_RULES.update(self.saved_ported)
        if self._had_f_derived:
            m._f_derived = self._orig_f_derived
        elif hasattr(m, "_f_derived"):
            delattr(m, "_f_derived")

    def _round(self, price=None):
        if price is not None:
            self.price = price
        ctx = _FakeContext({self.symbol: {
            "lastPrice": self.price, "lastClose": 65.66, "volume": 100000,
            "askPrice": [self.price + 0.01],
            "bidPrice": [self.price - 0.01]}})
        return self.mod.run_round(ctx, _MID_SESSION)

    def _port_break_down(self, price=63.51):
        self.mod.PARAMS["rule_arm"]["break_down"] = "live"
        self.mod._PORTED_RULES["break_down"] = (
            lambda p, c, px=price: {
                "side": "sell", "symbol": self.symbol,
                "short_code": "BD301606", "qty": 100,
                "price": px, "amount": round(px * 100.0, 2)},
            "test")

        # Missing or broken _f_derived must fail closed to None.
    def test_no_derived_fails_closed(self):
        spec = importlib.util.spec_from_file_location(
            "qmt_strategy_ported_line_template",
            os.path.join(GW_DIR, "qmt_internal_strategy.py"))
        tmod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(tmod)
        self.assertIsNone(tmod._ported_sell_line("break_down", {}))
        m = self.mod
        def _boom(p, c):
            raise KeyError("x")
        m._f_derived = _boom
        self.assertIsNone(m._ported_sell_line("break_down", {}))
        for bad in (None, [], "bad"):
            m._f_derived = lambda p, c, b=bad: b
            self.assertIsNone(m._ported_sell_line("break_down", {}))

        # Only strictly broken positive finite references become the sell line.
    def test_broken_reference_selection(self):
        m = self.mod
        cases = [
            ({"last_close": 10, "ma20": 11, "low20_excl_today": 9.5}, 11.0),
            ({"last_close": 9, "ma20": 8.5, "low20_excl_today": 9.5}, 9.5),
            ({"last_close": 9, "ma20": 11, "low20_excl_today": 10}, 11.0),
            ({"last_close": 12, "ma20": 11, "low20_excl_today": 10}, None),
            ({"last_close": 11, "ma20": 11, "low20_excl_today": 10}, None),
            ({"last_close": None, "ma20": 11, "low20_excl_today": 10}, None),
            ({"last_close": 0, "ma20": 11, "low20_excl_today": 10}, None),
            ({"last_close": -1, "ma20": 11, "low20_excl_today": 10}, None),
            ({"last_close": float("nan"), "ma20": 11, "low20_excl_today": 10}, None),
            ({"last_close": float("inf"), "ma20": 11, "low20_excl_today": 10}, None),
            ({"last_close": "bad", "ma20": 11, "low20_excl_today": 10}, None),
            ({"last_close": 9, "ma20": float("inf"), "low20_excl_today": 8}, None),
            ({"last_close": 9, "ma20": float("nan"), "low20_excl_today": 8}, None),
            ({"last_close": 9, "ma20": "bad", "low20_excl_today": 9.5}, 9.5),
            ({"last_close": 9, "ma20": None, "low20_excl_today": 9.5}, 9.5),
        ]
        for vals, expected in cases:
            m._f_derived = lambda p, c, v=vals: v
            got = m._ported_sell_line("break_down", {})
            self.assertEqual(got, expected, vals)

    def test_other_kinds_untouched(self):
        m = self.mod
        m._f_derived = lambda p, c: {"last_close": 9, "ma20": 11, "low20_excl_today": 10}
        for kind in ("high_churn", "leader_decay", "leader_decay_v2", "good_news_fade"):
            self.assertIsNone(m._ported_sell_line(kind, {}))

        # Live break_down writes the criterion line before _confirm_sell.
    def test_run_round_writes_sell_line(self):
        m = self.mod
        m._f_derived = lambda p, c: {"last_close": 63.51, "ma20": 65.63,
                                     "low20_excl_today": 64.33}
        self._port_break_down()
        summary = self._round(63.51)
        self.assertEqual(self.placed, [])
        self.assertIn({"short": "BD301606", "reason": "sell_confirm_pending"},
                      summary["skipped"])
        key = (self.day, self.symbol, "break_down")
        self.assertEqual(m._STATE["sell_lines"][key], 65.63)
        entry = m._STATE["sell_obs"][key]
        self.assertEqual(entry["line"], 65.63)
        self.assertEqual(entry["why"], "pending")
        self.assertEqual(entry["rounds"], 1)
        self.assertEqual(float(entry["first_hit_at"]), self.t0)

    def test_missed_round_does_not_clear_window(self):
        m = self.mod
        m._f_derived = lambda p, c: {"last_close": 63.51, "ma20": 65.63,
                                     "low20_excl_today": 64.33}
        self._port_break_down()
        self.now = self.t0  # 11:17 CST
        self._round(63.51)
        key = (self.day, self.symbol, "break_down")
        self.assertEqual(m._STATE["sell_obs"][key]["line"], 65.63)
        self.assertEqual(float(m._STATE["sell_obs"][key]["first_hit_at"]), self.t0)
        # Missed score round: the ported rule does not hit this round.
        m._PORTED_RULES["break_down"] = (lambda p, c: None, "test")
        self.now = self.t0 + 120.0  # 11:19 CST
        self._round(63.60)
        self.assertEqual(self.placed, [])
        entry = m._STATE["sell_obs"].get(key)
        self.assertIsNotNone(entry)
        self.assertEqual(entry["line"], 65.63)
        self.assertEqual(float(entry["since"]), self.t0)
        self.assertEqual(float(entry["first_hit_at"]), self.t0)
        # Next hit 15 minutes after the first hit: confirmed and placed.
        self._port_break_down(63.60)
        self.now = self.t0 + 900.0
        self._round(63.60)
        self.assertEqual(len(self.placed), 1, self.placed)
        self.assertEqual(self.placed[0]["short_code"], "BD301606")
        self.assertEqual(self.placed[0]["side"], "sell")

        # Rebound gate and buffer reset keep the existing SELL_OBS semantics.
    def test_rebound_and_recovery_semantics(self):
        m = self.mod
        sym = self.symbol
        key = (self.day, sym, "break_down")
        m._STATE["sell_obs_day"] = self.day
        m._STATE["sell_obs"] = {key: {
            "since": self.t0, "rounds": 1, "low": 63.00, "why": "pending",
            "line": 65.63, "first_hit_at": self.t0}}
        self.assertFalse(m._confirm_sell(self.day, sym, "break_down",
                                         self.t0 + 60.0, 63.45))
        entry = m._STATE["sell_obs"][key]
        self.assertEqual(entry["why"], "rebound")
        self.assertEqual(float(entry["since"]), self.t0 + 60.0)
        self.assertEqual(float(entry["first_hit_at"]), self.t0)
        m._sell_obs_clear(self.day, sym, "break_down", 65.90)
        self.assertIn(key, m._STATE["sell_obs"])
        m._sell_obs_clear(self.day, sym, "break_down", 66.00)
        self.assertNotIn(key, m._STATE["sell_obs"])

        # SELL_OBS_SNAP v2 roundtrips a numeric criterion line and emits SOBF chunks.
    def test_snapshot_roundtrip_with_numeric_line(self):
        m = self.mod
        sym = self.symbol
        key = (self.day, sym, "break_down")
        m._STATE["sell_obs_day"] = self.day
        m._STATE["sell_obs"] = {key: {
            "since": self.t0, "rounds": 1, "low": 63.08, "why": "pending",
            "line": 65.63, "first_hit_at": self.t0}}
        m._STATE["buy_seen"] = {}
        body = m._sell_obs_snapshot_encode(self.day, self.t0)
        self.assertTrue(body.startswith("SELL_OBS_SNAP v=2 "), body)
        self.assertIn("e=break_down|301606.SZ|", body)
        self.assertIn("|65.63|", body)
        doc, why = m._sell_obs_snapshot_parse(body)
        self.assertEqual(why, "ok")
        self.assertEqual(doc["entries"][(sym, "break_down")]["line"], 65.63)
        m._STATE["sell_obs"] = {}
        m._STATE["sell_obs_day"] = ""
        m._STATE["sell_obs_restore_day"] = ""
        m.PARAMS["sell_obs_snapshot"] = body
        m.PARAMS["sell_obs_restore_max_age_sec"] = 600
        buf = io.StringIO()
        with redirect_stdout(buf):
            m._sell_obs_restore(self.day, self.t0 + 10.0, {sym: {"qty": 300}})
        self.assertIn("sell_obs_restore ok=1", buf.getvalue())
        entry = m._STATE["sell_obs"][key]
        self.assertEqual(entry["line"], 65.63)
        self.assertEqual(float(entry["since"]), self.t0)
        self.assertEqual(float(entry["first_hit_at"]), self.t0)
        buf = io.StringIO()
        with redirect_stdout(buf):
            n = m._sell_obs_snapshot_emit_body(body)
        lines = [ln for ln in buf.getvalue().splitlines() if ln.strip()]
        self.assertGreaterEqual(n, 2)
        self.assertEqual(len(lines), n)
        for ln in lines:
            payload = ln[len("[local_strategy] "):] if ln.startswith("[local_strategy] ") else ln
            self.assertTrue(payload.startswith("SOBF "), payload)
            self.assertLessEqual(len(payload), m._SELL_OBS_SNAP_CHUNK_MAX_CHARS,
                                 (len(payload), payload))

    def test_anchors_unchanged(self):
        src = (Path(REPO) / "qmt_gateway" / "qmt_internal_strategy.py").read_text(
            encoding="utf-8")
        self.assertIn("def _confirm_sell(day, symbol, kind, now, last, rebound=True):", src)
        self.assertEqual(src.count("_confirm_sell(day, symbol, kind, now_ts, last"), 5)
        self.assertEqual(src.count("_confirm_sell("), 6)
        cbody = src.split("def _sell_obs_clear(", 1)[1].split("\ndef ", 1)[0]
        self.assertIn("float(last) > float(line) * (1.0 + buffer_pct / 100.0)", cbody)
        self.assertTrue(all(ord(ch) < 128 for ch in src))
        self.assertEqual(src.count("def _ported_sell_line(kind, ctx):"), 1)


if __name__ == "__main__":
    unittest.main()
