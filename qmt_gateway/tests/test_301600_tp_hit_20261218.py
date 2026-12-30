# test_301600_tp_hit_20261218.py — §301600-TP-HIT（2026-12-18）行为锁。
#
# 覆盖：R1/R2 rule_take_profit 的 hit 报价（bid1-ticks、不吃成本地板）与
# ctx["_tp_line_price"] 判据线；tp_sell_hit_enabled=False 的旧 line 回滚；
# 301600 两条回放（生产默认命中线 82.6845 / 旧 4% 线 81.5904）；
# R3 策略层 TP 重挂 hit 重算与 0/负数不重挂；R4 below-line 观测含 TP/TPR。
import importlib.util
import os
import shutil
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
REPO = os.path.dirname(GATEWAY)
BUILDER = os.path.join(REPO, "scripts", "build_local_executor.py")
DAY = "20261218"


def _build(out_dir):
    proc = subprocess.run([sys.executable, BUILDER, "--target", "sandbox",
                           "--out-dir", out_dir],
                          capture_output=True, text=True, cwd=REPO)
    path = ""
    for token in (proc.stdout + proc.stderr).replace("\n", " ").split():
        if token.startswith("artifact="):
            path = token.split("=", 1)[1]
    return proc.returncode, proc.stdout + proc.stderr, path


def _load(path, name):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def ctx(**overrides):
    base = {
        "symbol": "301600.SZ", "day": DAY, "weekday": 4, "closed_days": [],
        "hhmm": "10:30", "trading_day": True,
        "last_price": 82.68, "prev_close": 84.00, "ref_price": 84.00,
        "volume_ratio": 2.0, "position_qty": 2600,
        "position_cost": 76.85, "tp_plan_cost": 76.85,
        "tp_known": True, "tp_pct": None, "tp_peak": 84.99,
        "tp_stage": 0, "tp_manual": False, "tp_dragon_open_no_reseal": False,
    }
    base.update(overrides)
    return base


class TpHitRuleTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = _build(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        cls.mod = _load(path, "sandbox_301600_tp_hit")
        cls.baked = dict(cls.mod.PARAMS)

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.dir, ignore_errors=True)

    def setUp(self):
        self.mod.PARAMS.clear()
        self.mod.PARAMS.update(self.baked)

    # ---- hit 报价公式 -----------------------------------------------------
    def test_tp_hit_mode_uses_bid_minus_one_tick_and_ignores_cost_floor(self):
        p = dict(self.baked, tp_sell_hit_enabled=True,
                 tp_profit_protect_enabled=True, tp_profit_lock_pp=0,
                 tp_peak_arm_pct=0)
        # 直接构造线价 81.59 的场景：peak 84.99, cost 76.85, last 81.50 -> 旧 4% 线
        c = ctx(last_price=81.50, bid1=81.20, position_cost=76.85,
                tp_plan_cost=76.85, tp_peak=84.99, tp_stage=0)
        hit = self.mod.rule_take_profit(p, c)
        self.assertIsNotNone(hit)
        self.assertEqual(hit["kind"], "take_profit")
        self.assertEqual(hit["price"], round(81.20 - 0.01, 2))
        self.assertLess(hit["price"], c["_tp_line_price"])
        # 成本地板不得把报价抬回成本上方（成本 76.85 远低于 hit 价此处成立）。
        self.assertLess(hit["price"], 81.50)

    def test_tp_hit_mode_falls_back_to_last_price_when_bid_missing(self):
        p = dict(self.baked, tp_sell_hit_enabled=True,
                 tp_profit_protect_enabled=False, tp_profit_lock_pp=0)
        c = ctx(last_price=81.50)
        hit = self.mod.rule_take_profit(p, c)
        self.assertIsNotNone(hit)
        self.assertEqual(hit["price"], round(81.50 - 0.01, 2))
        # 两者都缺：fail-closed，不出单。
        c2 = ctx(last_price=None, bid1=None)
        self.assertIsNone(self.mod.rule_take_profit(p, c2))

    def test_tp_hit_disabled_keeps_line_and_cost_floor(self):
        p = dict(self.baked, tp_sell_hit_enabled=False,
                 tp_profit_protect_enabled=False, tp_profit_lock_pp=0)
        # line = peak*(1-4%) = 81.5904 > cost floor -> 报价为线价
        c = ctx(last_price=81.50, bid1=81.20, tp_peak=84.99)
        hit = self.mod.rule_take_profit(p, c)
        self.assertIsNotNone(hit)
        self.assertAlmostEqual(hit["price"], 81.5904, places=3)
        self.assertAlmostEqual(c["_tp_line_price"], 81.5904, places=3)
        # line < cost floor：回滚态（line 模式）仍把报价抬到成本*(1+fee_buffer%)
        floor = self.mod._tp_order_price(p, {}, 9.50, 10.0)
        self.assertGreaterEqual(floor, 10.0)
        self.assertAlmostEqual(floor, 10.0 * (1.0 + p["tp_fee_buffer_pct"] / 100.0),
                               places=3)

    def test_tp_hit_revoke_mode_still_true_when_flag_absent(self):
        p = dict(self.baked)
        p.pop("tp_sell_hit_enabled", None)
        self.assertEqual(self.mod._protective_mode(p), "hit")
        p["tp_sell_hit_enabled"] = False
        self.assertIsNone(self.mod._protective_mode(p))

    # ---- 301600 回放两条 --------------------------------------------------
    def test_301600_replay_production_default(self):
        p = dict(self.baked, tp_sell_hit_enabled=True,
                 tp_profit_protect_enabled=True)
        self.assertEqual(p.get("legacy_position_codes") or [], [])
        c = ctx(last_price=82.68, bid1=82.60, position_qty=2600,
                position_cost=76.85, tp_plan_cost=76.85, tp_peak=84.99,
                tp_pct=None, tp_stage=0, tp_manual=False, symbol="301600.SZ")
        hit = self.mod.rule_take_profit(p, c)
        self.assertIsNotNone(hit)
        self.assertEqual(hit["kind"], "take_profit")
        self.assertEqual(hit["qty"], 1300)
        self.assertAlmostEqual(c["_tp_line_price"], 82.6845, places=4)
        self.assertEqual(hit["price"], 82.59)
        self.assertNotAlmostEqual(hit["price"], c["_tp_line_price"], places=2)
        # bid1 缺省 -> anchor=last=82.68 -> 82.67
        c2 = ctx(last_price=82.68, position_qty=2600, position_cost=76.85,
                 tp_plan_cost=76.85, tp_peak=84.99, tp_pct=None, tp_stage=0,
                 tp_manual=False, symbol="301600.SZ")
        hit2 = self.mod.rule_take_profit(p, c2)
        self.assertIsNotNone(hit2)
        self.assertEqual(hit2["price"], 82.67)

    def test_301600_replay_legacy_ignored_or_protection_off(self):
        # §LEGACY-POSITION-REMOVED（2026-12-29）：legacy_position_codes 不再豁免，
        # 老仓与新仓统一走 hit 保护（负锁：塞进 params 也不得退回旧 4% 阶梯）。
        p_legacy = dict(self.baked, tp_sell_hit_enabled=True,
                        legacy_position_codes=["301600"])
        hit_legacy = self.mod.rule_take_profit(
            p_legacy, ctx(last_price=82.68, bid1=82.60, position_qty=2600,
                          position_cost=76.85, tp_plan_cost=76.85, tp_peak=84.99,
                          tp_pct=None, tp_stage=0, tp_manual=False, symbol="301600.SZ"))
        self.assertIsNotNone(hit_legacy)
        self.assertEqual(hit_legacy["kind"], "take_profit")
        # 回滚态：保护线显式关闭仍走旧 4% 回吐阶梯（82.68 不触发）。
        p_off = dict(self.baked, tp_sell_hit_enabled=True,
                     tp_profit_protect_enabled=False)
        self.assertIsNone(self.mod.rule_take_profit(
            p_off, ctx(last_price=82.68, position_qty=2600)))
        c = ctx(last_price=81.50, bid1=81.50, position_qty=2600,
                position_cost=76.85, tp_plan_cost=76.85, tp_peak=84.99,
                tp_pct=None, tp_stage=0, tp_manual=False, symbol="301600.SZ")
        hit = self.mod.rule_take_profit(p_off, c)
        self.assertIsNotNone(hit)
        self.assertAlmostEqual(c["_tp_line_price"], 81.5904, places=4)
        self.assertEqual(hit["price"], 81.49)
        self.assertNotEqual(hit["price"], 81.59)


class _FakeCtx(object):
    def __init__(self, ticks):
        self._ticks = ticks

    def get_full_tick(self, symbols):
        return dict((s, dict(self._ticks.get(s, {}))) for s in symbols)

    def get_market_data_ex(self, *args, **kwargs):
        return {}

    def get_instrument_detail(self, code):
        raise RuntimeError("no instrument")


class TpRequoteRunRoundTest(unittest.TestCase):
    """R3/R4 策略层行为腿：加载 sandbox 构建产物（模板源不含内联 helper）。"""

    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = _build(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        cls.mod = _load(path, "sandbox_301600_requote")
        cls.saved = dict(cls.mod.PARAMS)

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.dir, ignore_errors=True)

    def setUp(self):
        # 中文：构造 run_round 行为腿夹具，只验证 TP 重挂与 below-line 观测。
        m = self.mod
        m.PARAMS.clear()
        m.PARAMS.update(self.saved)
        for key in ("sell_confirm_window_min",
                    "sell_confirm_window_min_stop_loss",
                    "sell_confirm_window_min_take_profit",
                    "sell_confirm_window_min_take_profit_clear",
                    "sell_confirm_window_cap_min",
                    "sell_confirm_close_reserve_min"):
            m.PARAMS.pop(key, None)
        m.PARAMS.update({
            "sell_confirm_rounds": 1,
            "sell_confirm_sec": 0,
            "sell_confirm_rebound_pct": 0,
            "session_windows": [["09:30", "11:30"], ["13:00", "14:52"]],
            "non_trading_weekdays": [5, 6],
            "closed_days": [],
            "symbols": [SYM],
            "lot_size": 100,
            "emergency_stop": False,
            "rule_arm": {},
            "_PORTED_RULES_FORCED_OFF": True,
            "t_enabled": False,
            "side_policy_enabled": False,
            "tp_plan": {DAY: {"301600": {"limit_pct": 9.9,
                                          "prev_close": 84.0}}},
            "tp_sell_hit_enabled": True,
            "tp_requote_max": 2,
            "sell_hit_buffer_ticks": 1,
        })
        self.placed = []
        self.now = 1797566400.0  # 2026-12-18 10:00 CST
        # 中文：固定时钟与外部取数/下单桩，避免行为腿触网或落盘。
        m._now_ts = lambda: self.now
        m._live_orders = lambda: ([], True)
        m._positions = lambda: {"301600.SZ": {"qty": 1300, "cost": 76.85,
                                              "can_use": 1300,
                                              "market_value": 106600.0}}
        m._cash = lambda: 100000.0
        m._account_total_asset = lambda: 100000.0
        m._deals = lambda: []
        m._probe_price_channels = lambda *a, **k: None
        m._subscribe_held = lambda *a, **k: None
        m._subscribe_1m_held = lambda *a, **k: None
        m._batch_ticks = lambda *a, **k: None
        m._flow_round_prepare = lambda *a, **k: None
        m._side_round_prepare = lambda *a, **k: None
        m._flow_readout = lambda *a, **k: None
        m._tp_readout = lambda *a, **k: None
        m._port_sell_readout = lambda *a, **k: None
        m._line_shift_readout = lambda *a, **k: None
        m._pump_legacy_downloads = lambda *a, **k: None
        m._reconcile_session_intents = lambda *a, **k: None
        m._open_buys_settle = lambda *a, **k: None
        m.cancel_leg = lambda *a, **k: []
        m._place = lambda ctx, signal: (self.placed.append(dict(signal)) or True, "ok")
        m.rule_pullback_buy = lambda p, c: None
        m.rule_take_profit_clear = lambda p, c: None
        m.rule_reduce_position = lambda p, c: None
        m.rule_stop_loss = lambda p, c: None
        m.rule_no_new_order_window = lambda p, c: (True, "")
        m.rule_ops_frequency_ok = lambda p, c: True
        m.rule_fillable = lambda p, c, side: (True, "")
        m._STATE.clear()
        m._STATE.update({
            "acct": "8001", "acct_ok": True, "acct_type": "", "ops": [],
            "cancel_tried": [], "warned": {}, "last_round": 0.0,
            "sent": set(), "buy_intents": set(), "buy_amounts": {},
            "buy_seen": {}, "basis": {}, "basis_day": "",
            "sell_obs": {}, "sell_obs_day": "",
            "stop_fired": set(), "tp_fired": set(), "tp_stage_mem": {},
            "open_buys": {}, "open_buys_day": "",
            "buy_tries": {}, "buy_tries_day": "",
            "sell_obs_restore_day": "", "sell_obs_snap_body": "",
            "sell_obs_snap_at": 0.0,
            "tp_place": {(DAY, "301600"): 1},
        })

    def tearDown(self):
        self.mod.PARAMS.clear()
        self.mod.PARAMS.update(self.saved)

    def _sig(self, price=82.59, short="TP301600", kind="take_profit"):
        return {"kind": kind, "side": "sell", "symbol": "301600.SZ",
                "qty": 1300, "price": price, "amount": round(1300 * price, 2),
                "short_code": short, "remark_reason": "tp"}

    def _round(self, bid=81.20, last=81.30):
        tick = {"lastPrice": last, "lastClose": 84.0, "open": 83.0,
                "high": 84.0, "low": 81.0, "volume": 100000,
                "amount": 8.0e6, "askPrice": [last + 0.01],
                "bidPrice": [bid]}
        m = self.mod
        def _tp_stub(p, c):
            c["_tp_line_price"] = 82.6845
            return self._sig()
        m.rule_take_profit = _tp_stub
        return m.run_round(_FakeCtx({"301600.SZ": tick}), MOMENT)

    def test_tp_requote_hit_mode_recomputes_price_and_amount(self):
        summary = self._round(bid=81.20, last=81.30)
        self.assertEqual(len(self.placed), 1, summary.get("skipped"))
        sig = self.placed[0]
        self.assertEqual(sig["short_code"], "TPR301600")
        self.assertEqual(sig["price"], 81.19)
        self.assertEqual(sig["amount"], round(1300 * 81.19, 2))
        self.assertEqual(sig["remark_reason"], "requote")
        # R4: TP 也在 below-line 观测里（首单/重挂都记）
        below = summary.get("sell_price_below_line_pct") or []
        self.assertTrue(any(x["short"] in ("TP301600", "TPR301600") for x in below),
                        summary)
        # _tp_leg_of_short 对 TP / TPR 都识别为 take_profit（观测与计数同腿）
        self.assertEqual(self.mod._tp_leg_of_short("TP301600"), "take_profit")
        self.assertEqual(self.mod._tp_leg_of_short("TPR301600"), "take_profit")

    def test_tp_requote_zero_and_negative_max_never_requote(self):
        for val in (0, -2):
            self.placed[:] = []
            self.mod.PARAMS["tp_requote_max"] = val
            summary = self._round()
            self.assertEqual(self.placed, [])
            reasons = [x["reason"] for x in summary["skipped"]]
            self.assertIn("tp_requote_exhausted", reasons)

    # 中文：本用例只锁 tp_sell_hit_enabled=false 的旧价回退；默认开启的 §400 实时刷新会改价，
    # 这里显式关闭刷新开关以隔离两条规则（实时刷新另有 test_sell_price_refresh_20261223 覆盖）。
    def test_tp_requote_hit_disabled_keeps_old_price(self):
        self.mod.PARAMS["tp_sell_hit_enabled"] = False
        self.mod.PARAMS["sell_price_refresh_enabled"] = False
        self._round(bid=81.20, last=81.30)
        self.assertEqual(len(self.placed), 1)
        sig = self.placed[0]
        self.assertEqual(sig["short_code"], "TPR301600")
        self.assertEqual(sig["price"], 82.59)


from datetime import datetime, timedelta, timezone
SYM = "301600.SZ"
MOMENT = datetime(2026, 12, 18, 10, 0, 0,
                  tzinfo=timezone(timedelta(hours=8)))

if __name__ == "__main__":
    unittest.main()
