# test_internal_strategy_sell_window_20261123.py — 盒内卖出观察窗 + 阶梯基座（2026-11-23）。
#
# 现场两起：
#   000672：-3% 减半（09:31:12）→ 剩余 1200 股成本被柜台改写成 12.9658 →
#           58 秒后 -7.53% 命中清仓线（09:31:57）⇒ 一跳清仓。
#   000009：10:13 只因低于 MA5×0.96 一分钱就被已退役的破位腿清掉。
#
# 两处根因分别落成两个机制：
#   §SELL-BASIS-FREEZE：阶梯基座用**我们真正付出的成本**（_basis_of），减仓后冻结成本、
#     只跟数量；跨日重置。柜台重新摊薄剩余股的成本不再抬高清仓线。
#   §SELL-OBS-WINDOW：stop_loss / take_profit_clear / reduce 必须连续命中 ≥N 轮且 ≥S 秒才放单；
#     take_profit 自 2026-12-07（HUANGTAI-TP-AUDIT owner 裁决 #1）起也纳入同一观察窗；
#     龙头开板清仓（exit-now）不受窗约束；清仓线永不被 bull 信号延后；观察窗只推迟时机，不改方向与数量。
#
# English: locks for the in-box sell observation window and the frozen cost basis.
import importlib.util
import os
import sys
import tempfile
import unittest
from datetime import datetime

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, GW_DIR)

_SPEC = importlib.util.spec_from_file_location(
    "qmt_strategy_sell_window", os.path.join(GW_DIR, "qmt_internal_strategy.py"))
mod = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(mod)


class ConfirmSellWindowTest(unittest.TestCase):
    """纯函数：轮数 + 秒数双闸；缺配置＝关（今天行为）；跨日重置。"""

    def setUp(self):
        mod.PARAMS = {"sell_confirm_rounds": 2, "sell_confirm_sec": 60}
        mod._STATE.update({"sell_obs": {}, "sell_obs_day": "", "warned": {}})

    def test_first_hit_is_pending(self):
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1000.0, 9.0))

    def test_rounds_met_but_seconds_not(self):
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1000.0, 9.0))
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1030.0, 9.0))

    def test_both_met_fires(self):
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1000.0, 9.0))
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1030.0, 9.0))
        self.assertTrue(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1061.0, 9.0))

    def test_clear_restarts_the_clock(self):
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1000.0, 9.0))
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1030.0, 9.0))
        mod._sell_obs_clear("20261123", "000672.SZ", "stop_loss")
        # 重新命中：轮数与起点都从 0 开始，不能靠"刚才那两轮"放行。
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1100.0, 9.0))

    def test_day_change_resets_everything(self):
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1000.0, 9.0))
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1030.0, 9.0))
        self.assertFalse(mod._confirm_sell("20261124", "000672.SZ", "stop_loss", 1061.0, 9.0))

    def test_kinds_are_independent(self):
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1000.0, 9.0))
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "take_profit_clear", 1000.0, 9.0))
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1030.0, 9.0))
        self.assertTrue(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1061.0, 9.0))
        # take_profit_clear 自己那本钟只走了 2 轮 / 30 秒 ⇒ 不能跟着 stop_loss 一起放行。
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "take_profit_clear", 1030.0, 9.0))

    def test_missing_config_turns_window_off(self):
        mod.PARAMS = {}
        self.assertTrue(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1000.0, 9.0))
        self.assertTrue(mod._STATE["warned"].get("sell_confirm_cfg"),
                        "缺配置必须留一行告警，不能静默")


class BasisFreezeTest(unittest.TestCase):
    """§SELL-BASIS-FREEZE：减仓冻结成本、只跟数量；加仓采用加权成本；跨日重置。"""

    def setUp(self):
        mod._STATE.update({"basis": {}, "basis_day": ""})

    def test_reduce_freezes_cost(self):
        cost = mod._basis_of("000672.SZ", "20261123", 12.5039, 2300)
        self.assertAlmostEqual(cost, 12.5039)
        # 柜台把剩余 1200 股的成本改写为 12.9658 —— 不许采用。
        cost = mod._basis_of("000672.SZ", "20261123", 12.9658, 1200)
        self.assertAlmostEqual(cost, 12.5039, msg="减仓后成本被柜台抬高了")

    def test_add_adopts_the_counter_blend(self):
        """加仓（数量变大）：柜台给的加权成本就是真实基座，采用它。"""
        mod._basis_of("000001.SZ", "20261123", 10.0, 1000)
        cost = mod._basis_of("000001.SZ", "20261123", 10.5, 2000)
        self.assertAlmostEqual(cost, 10.5)

    def test_same_qty_keeps_basis(self):
        mod._basis_of("000001.SZ", "20261123", 10.0, 1000)
        self.assertAlmostEqual(mod._basis_of("000001.SZ", "20261123", 10.9, 1000), 10.0)

    def test_new_day_resets(self):
        mod._basis_of("000001.SZ", "20261123", 10.0, 1000)
        self.assertAlmostEqual(mod._basis_of("000001.SZ", "20261124", 12.0, 1000), 12.0)

    def test_unreadable_cost_abstains(self):
        self.assertIsNone(mod._basis_of("000001.SZ", "20261123", None, 1000))


class MinuteWindowTest(unittest.TestCase):
    """CLOUD-BOX-UNIFY ITEM-1：观察窗改「分钟」口径（与云端同尺）。

    要点（方案 §2.5）：
      · 同一个触发必须连续成立 `sell_confirm_window_min` 分钟；
      · 按腿覆盖键点名，且 kind 名必须是**真实 kind**（`take_profit_clear`，
        不是 `clear`）——旧 `_clear` 三键就是这样变成死键的；
      · 反弹复位重启"连续计时"，但**不清** `first_hit_at`；
      · `sell_confirm_window_cap_min` 是反插针上限，代码再夹 ≤30；
      · `stop_loss` 分腿窗口必须 >0（烘成 5），否则保护腿退化成首跳即出。
    """

    def setUp(self):
        mod.PARAMS = {
            "sell_confirm_window_min": 15,
            "sell_confirm_window_cap_min": 30,
            "sell_confirm_window_min_stop_loss": 5,
            # 2026-12-30 D6：两条止盈腿观察窗均为 10 分钟。
            "sell_confirm_window_min_take_profit": 10,
            "sell_confirm_window_min_take_profit_clear": 10,
            "sell_confirm_rebound_pct": 0,
        }
        mod._STATE.update({"sell_obs": {}, "sell_obs_day": "", "warned": {}})

    def _k(self, symbol="000672.SZ", kind="reduce"):
        return ("20261123", symbol, kind)

    def test_pending_until_minutes_elapsed(self):
        # 15 分钟 = 900 秒；899 秒还差一秒。
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "reduce", 1000.0, 9.0))
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "reduce", 1899.0, 9.0))
        self.assertTrue(mod._confirm_sell("20261123", "000672.SZ", "reduce", 1900.0, 9.0))

    def test_stop_loss_leg_uses_its_own_five_minutes(self):
        # stop_loss 烘成 5 分钟：300 秒放行，而不是通用 15 分钟。
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1000.0, 9.0))
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1299.0, 9.0))
        self.assertTrue(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1300.0, 9.0))

    def test_stop_loss_window_must_be_positive(self):
        # 保护腿的窗口必须是正数：0 会让止损首跳即出（方案 §2.5 负锁）。
        self.assertGreater(mod.PARAMS["sell_confirm_window_min_stop_loss"], 0)

    def test_take_profit_clear_default_is_10(self):
        # 2026-12-30 D6 owner 裁决：take_profit_clear 观察窗由 15 缩短到 10 分钟。
        self.assertEqual(
            mod.PARAMS["sell_confirm_window_min_take_profit_clear"], 10)
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ",
                                           "take_profit_clear", 1000.0, 9.0))
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ",
                                           "take_profit_clear", 1599.0, 9.0))
        self.assertTrue(mod._confirm_sell("20261123", "000672.SZ",
                                          "take_profit_clear", 1600.0, 9.0))

    def test_take_profit_default_is_10(self):
        # 2026-12-30 D6：take_profit 走独立静态键 10 分钟（而不是回落通用 15）。
        self.assertEqual(
            mod.PARAMS["sell_confirm_window_min_take_profit"], 10)
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ",
                                           "take_profit", 1000.0, 9.0))
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ",
                                           "take_profit", 1599.0, 9.0))
        self.assertTrue(mod._confirm_sell("20261123", "000672.SZ",
                                          "take_profit", 1600.0, 9.0))

    def test_take_profit_clear_reads_the_real_kind_key(self):
        # kind 名陷阱：真名是 take_profit_clear。若按 `clear` 拼键，
        # 就会落到通用 15 分钟；这里临时设 20 以分辨真实按腿键（20 vs 15）。
        mod.PARAMS["sell_confirm_window_min_take_profit_clear"] = 20
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ",
                                           "take_profit_clear", 1000.0, 9.0))
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ",
                                           "take_profit_clear", 2199.0, 9.0))
        self.assertTrue(mod._confirm_sell("20261123", "000672.SZ",
                                          "take_profit_clear", 2200.0, 9.0))

    def test_rebound_restarts_clock_but_keeps_first_hit_at(self):
        mod.PARAMS["sell_confirm_rebound_pct"] = 1.0
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "reduce", 1000.0, 9.0))
        anchor = mod._STATE["sell_obs"][self._k()]["first_hit_at"]
        self.assertEqual(anchor, 1000.0)
        # 从 9.00 反弹到 9.10（+1.11%）⇒ 连续计时重启，但反插针锚点不许动。
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "reduce", 1200.0, 9.10))
        entry = mod._STATE["sell_obs"][self._k()]
        self.assertEqual(entry["first_hit_at"], 1000.0, "反弹把反插针锚点清零了")
        self.assertEqual(entry["since"], 1200.0)
        self.assertEqual(entry["why"], "rebound")
        # 回落到低点重新武装：从 1200 起再满 15 分钟才放行。
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "reduce", 1400.0, 9.0))
        self.assertTrue(mod._confirm_sell("20261123", "000672.SZ", "reduce", 2100.0, 9.0))

    def test_cap_fires_even_while_bouncing(self):
        # 从首次命中起满 cap（30 分钟）后，抖动再大也必须出 —— 旧的无上限复位
        # 会让一只贴着线的票把保护腿无限拖下去。
        mod.PARAMS["sell_confirm_rebound_pct"] = 1.0
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "reduce", 1000.0, 9.0))
        # 每 60 秒来回蹦一次，每次都触发反弹复位。
        t = 1000.0
        fired = False
        while t < 2900.0:
            t += 60.0
            last = 9.10 if (int(t) // 60) % 2 == 0 else 9.0
            if mod._confirm_sell("20261123", "000672.SZ", "reduce", t, last):
                fired = True
                break
        self.assertTrue(fired, "反插针上限没有生效，贴着线的票永远出不来")
        self.assertLessEqual(t - 1000.0, 30 * 60 + 60)

    def test_cap_is_clamped_to_thirty_minutes(self):
        # 烘进来的坏值（比如 120 分钟）也不许把上限抬高。
        mod.PARAMS["sell_confirm_window_cap_min"] = 120
        mod.PARAMS["sell_confirm_rebound_pct"] = 0
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "reduce", 0.0, 9.0))
        self.assertTrue(mod._confirm_sell("20261123", "000672.SZ", "reduce", 1800.0, 9.0))

    def test_take_profit_clear_ignores_bounce(self):
        # take_profit_clear 传 rebound=False：剩余仓跟峰值机械离场，
        # 反弹不许把它变成"主观持有"。
        mod.PARAMS["sell_confirm_rebound_pct"] = 1.0
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ",
                                           "take_profit_clear", 1000.0, 9.0,
                                           rebound=False))
        # 即便价格反弹 5%，也是满 30 分钟就出。
        self.assertTrue(mod._confirm_sell("20261123", "000672.SZ",
                                          "take_profit_clear", 2800.0, 9.5,
                                          rebound=False))

    def test_legacy_rollback_when_window_key_absent(self):
        # 回退路：没有分钟键时回到"轮数 + 秒数"，行为与旧版逐字一致。
        mod.PARAMS = {"sell_confirm_rounds": 2, "sell_confirm_sec": 60}
        mod._STATE.update({"sell_obs": {}, "sell_obs_day": "", "warned": {}})
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1000.0, 9.0))
        self.assertFalse(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1030.0, 9.0))
        self.assertTrue(mod._confirm_sell("20261123", "000672.SZ", "stop_loss", 1061.0, 9.0))


# ---------------------------------------------------------------------------
# 行为腿：真跑 run_round，看观察窗在"命中但未确认"时不发单、"确认后"发单。
# ---------------------------------------------------------------------------
def build_sandbox(out_dir):
    import subprocess
    builder = os.path.join(os.path.dirname(GW_DIR), "scripts", "build_local_executor.py")
    proc = subprocess.run([sys.executable, builder, "--target", "sandbox",
                           "--out-dir", out_dir], capture_output=True, text=True,
                          cwd=os.path.dirname(GW_DIR))
    path = ""
    for token in proc.stdout.replace("\n", " ").split():
        if token.startswith("artifact="):
            path = token.split("=", 1)[1]
    return proc.returncode, proc.stdout + proc.stderr, path


def load_module(path, name):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class _FakeContext(object):
    def __init__(self, ticks):
        self._ticks = ticks

    def get_full_tick(self, symbols):
        return dict((s, self._ticks.get(s, {})) for s in symbols)

    def get_market_data_ex(self, *args, **kwargs):
        return {}


_MID_SESSION = datetime(2026, 11, 23, 10, 30)


class SellWindowBehaviorTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = build_sandbox(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        cls.mod = load_module(path, "sandbox_sell_window_under_test")

    def setUp(self):
        # 每个用例都从同一份基线起跑：观察窗/基座都是按日键的模块状态，
        # 不复位就会让上一个用例的观察计数漏进下一个（"首见即计"会读到别人的时钟）。
        m = self.mod
        self.symbol = "000001.SZ"
        self.saved_params = dict(m.PARAMS)
        m.PARAMS["symbols"] = [self.symbol]
        m.PARAMS["hot_pool"] = {}
        # DRAGON-UPSTOP-FIX：旧 ST 4.9% 兜底已删除，云烘焙的 tp_plan 必须带板宽
        # （000001.SZ 主板 9.9 → 涨跌停 10.99/9.01），否则 _clamp_sell_price 诚实地拒单。
        m.PARAMS["tp_plan"] = {"20261123": {"000001": {
            "limit_pct": 9.9, "prev_close": 10.0}}}
        m.PARAMS["sell_confirm_rounds"] = 2
        m.PARAMS["sell_confirm_sec"] = 60
        # 2026-12-08：生产默认改成按腿窗口（stop_loss 首轮即出）+ 回差复位。
        # 本文件测的是"连续 N 轮 + 秒数"的通用窗口，用 stop_loss 当载体，
        # 所以把该腿的两个新键钉回旧值；新语义见 test_sell_exit_20261208.py。
        m.PARAMS["sell_confirm_rounds_stop_loss"] = 2
        m.PARAMS["sell_confirm_sec_stop_loss"] = 60
        m.PARAMS["sell_confirm_reset_buffer_pct"] = 0
        # CLOUD-BOX-UNIFY ITEM-1 (2026-12-10): the baked params now carry the
        # MINUTE window (`sell_confirm_window_min`=15 / stop_loss=5), which
        # takes precedence over rounds/secs. This file exists to lock the
        # LEGACY rollback path, so drop the minute keys here; the minute
        # window has its own cases in MinuteWindowTest below.
        for _k in ("sell_confirm_window_min", "sell_confirm_window_cap_min",
                   "sell_confirm_window_min_stop_loss",
                   "sell_confirm_window_min_take_profit",
                   "sell_confirm_window_min_take_profit_clear"):
            m.PARAMS.pop(_k, None)
        m._STATE.update({
            "acct": "8001", "acct_ok": True, "acct_type": "", "ops": [],
            "cancel_tried": [], "warned": {}, "last_round": 0.0,
            "sent": set(), "buy_intents": set(), "buy_amounts": {},
            "buy_seen": {}, "basis": {}, "basis_day": "",
            "sell_obs": {}, "sell_obs_day": "",
        })
        self.placed = []
        self.now = 1000.0
        # 一切副作用与取数都换成假函数：本用例只判观察窗。
        m._now_ts = lambda: self.now
        m._trade_session_ok = lambda *a, **k: (True, "")
        m._live_orders = lambda: ([], True)
        m._positions = lambda: {self.symbol: {"qty": 1000, "cost": 10.0,
                                              "can_use": 1000, "last_price": 9.0}}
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
        m._place = lambda ctx, signal: (self.placed.append(signal) or True, "")
        m.rule_pullback_buy = lambda p, c: None
        m.rule_take_profit = lambda p, c: None
        m.rule_reduce_position = lambda p, c: None
        m.rule_no_new_order_window = lambda p, c: (True, "")
        m.rule_ops_frequency_ok = lambda p, c: True
        m.rule_fillable = lambda p, c, side: (True, "")
        self.stop_hit = {"side": "sell", "symbol": self.symbol,
                         "short_code": "SL000001", "qty": 1000, "price": 9.0,
                         "amount": 9000.0}
        m.rule_stop_loss = lambda p, c: dict(self.stop_hit)

    def tearDown(self):
        self.mod.PARAMS.clear()
        self.mod.PARAMS.update(self.saved_params)

    def _round(self):
        # Counter tick keys (normalize_tick reads lastPrice/lastClose): the sell
        # dispatch now needs prev_close to clamp the limit into the board band,
        # so a fixture with our own field names would silently read None and
        # land on sell_limit_unknown. Quote 9.00 vs prev 10.00 with baked 9.9%
        # -> the band is [9.01, 10.99], so the placed price is clamped up to 9.01.
        ctx = _FakeContext({self.symbol: {"lastPrice": 9.0, "lastClose": 10.0,
                                          "volume": 100000, "ask1": 9.01, "bid1": 9.0,
                                          "bidPrice": [9.0]}})
        return self.mod.run_round(ctx, _MID_SESSION)

    def test_pending_clear_does_not_sell_and_does_not_buy(self):
        first = self._round()
        self.assertEqual(self.placed, [], "第一跳就清仓")
        self.assertTrue([s for s in first["skipped"] if s["reason"] == "sell_confirm_pending"],
                        first)

    def test_confirmed_after_window_sells(self):
        self._round()
        self.now = 1010.0
        self._round()
        self.assertEqual(self.placed, [], "秒数未到就放单了")
        self.now = 1061.0
        summary = self._round()
        self.assertEqual(len(self.placed), 1, summary)
        self.assertEqual(self.placed[0]["short_code"], "SL000001")

    def test_bull_never_overrides_the_clear(self):
        self.mod.rule_pullback_buy = lambda p, c: {"side": "buy", "symbol": self.symbol,
                                                   "short_code": "PB000001", "qty": 100,
                                                   "price": 9.0, "amount": 900.0}
        self._round()
        self.now = 1010.0
        self._round()
        self.now = 1061.0
        summary = self._round()
        self.assertEqual(len(self.placed), 1, "bull 信号把清仓延后了：%s" % summary)
        self.assertEqual(self.placed[0]["side"], "sell")


    def test_take_profit_is_in_the_window(self):
        # HUANGTAI-TP-AUDIT-20261207 (owner ruling #1): Stage-0 take_profit is
        # now subject to the SAME observation window as the clear line -- the
        # accident sold on the tick at 16.53 while the line was 16.608. Only
        # the dragon-open clear (exit-now) stays out of the window.
        self.mod.rule_stop_loss = lambda p, c: None
        self.mod.rule_take_profit = lambda p, c: dict(
            self.stop_hit, short_code="TP000001")
        first = self._round()
        self.assertEqual(self.placed, [], "止盈第一跳就放单（观察窗没生效）：%s" % first)
        self.assertTrue([s for s in first["skipped"] if s["reason"] == "sell_confirm_pending"], first)
        self.now = 1061.0
        summary = self._round()
        self.assertEqual(len(self.placed), 1, "止盈观察窗确认后仍未放单：%s" % summary)
        self.assertEqual(self.placed[0]["short_code"], "TP000001")


if __name__ == "__main__":
    unittest.main()
