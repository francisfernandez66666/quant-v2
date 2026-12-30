# test_sell_obs_hot_reload_20261218.py — §SELL-OBS-HOTRELOAD 策略/协议层行为腿。
#
# 只验证载体自身的快照编解码、同日恢复与 fail-closed；不碰云端、不写生产。
#  helper 位于策略模板中，不需要构建产物（R3/R4 的 hit 报价测试才需要产物）。
import importlib.util
import io
import os
import sys
import unittest
from contextlib import redirect_stdout

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, GW_DIR)
_SPEC = importlib.util.spec_from_file_location(
    "qmt_strategy_sell_obs_hotreload", os.path.join(GW_DIR, "qmt_internal_strategy.py"))
mod = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(mod)


# 快照 v1/v2 编解码与同日恢复行为腿。
class SellObsSnapshotTest(unittest.TestCase):
    def setUp(self):
        self.day = "20261218"
        self.t0 = 1766023800.0
        self.saved = dict(mod._STATE)
        mod._STATE.clear()
        mod._STATE.update({"sell_obs": {}, "sell_obs_day": "", "warned": {},
                           "sell_obs_restore_day": "", "sell_obs_snap_body": "",
                           "sell_obs_snap_at": 0.0})
        self.params = dict(mod.PARAMS)
        mod.PARAMS.clear()
        mod.PARAMS.update({"sell_obs_restore_max_age_sec": 600,
                           "sell_confirm_reset_buffer_pct": 0.5,
                           "sell_confirm_monotonic_enabled": False,
                           "buy_confirm_monotonic_enabled": False})

    def tearDown(self):
        mod._STATE.clear()
        mod._STATE.update(self.saved)
        mod.PARAMS.clear()
        mod.PARAMS.update(self.params)

    def _entry(self, why="pending", line=6.9378):
        return {"since": self.t0, "rounds": 2, "low": 6.87, "why": why,
                "line": line, "first_hit_at": self.t0}

    def test_roundtrip_ascii_sorted_and_ported_line_none(self):
        # 中文：sell_obs 快照协议/恢复/发射行为断言。
        mod._STATE["sell_obs_day"] = self.day
        mod._STATE["sell_obs"] = {
            (self.day, "002212.SZ", "stop_loss"): self._entry(),
            (self.day, "600519.SH", "reduce"): self._entry("rebound", None),
        }
        line = mod._sell_obs_snapshot_encode(self.day, self.t0 + 60)
        self.assertTrue(all(ord(c) < 128 for c in line))
        self.assertIn("e=reduce|600519.SH|", line)
        self.assertLess(line.index("e=reduce|"), line.index("e=stop_loss|"))
        doc, why = mod._sell_obs_snapshot_parse(line)
        self.assertEqual(why, "ok")
        self.assertEqual(doc["day"], self.day)
        self.assertEqual(len(doc["entries"]), 2)
        self.assertIsNone(doc["entries"][("600519.SH", "reduce")]["line"])
        self.assertEqual(doc["entries"][("002212.SZ", "stop_loss")]["why"], "pending")

    def test_empty_state_and_malformed_rejected(self):
        self.assertEqual(mod._sell_obs_snapshot_encode(self.day, self.t0),
                         "SELL_OBS_SNAP v=1 day=%s at=%d n=0" % (self.day, self.t0))
        mod._STATE["sell_obs_day"] = self.day
        mod._STATE["sell_obs"] = {(self.day, "002212.SZ", "stop_loss"):
                                  self._entry("unknown_reason")}
        self.assertIn("ok=0 reason=invalid", mod._sell_obs_snapshot_encode(self.day, self.t0))
        bad = "SELL_OBS_SNAP v=1 day=%s at=%s n=1 e=stop_loss|002212.SZ|x" % (
            self.day, int(self.t0))
        self.assertIsNone(mod._sell_obs_snapshot_parse(bad)[0])
        self.assertIsNone(mod._sell_obs_snapshot_parse("[local_strategy] " + bad)[0])
        ok0 = "SELL_OBS_SNAP v=1 day=%s at=%s ok=0 reason=overflow" % (self.day, int(self.t0))
        self.assertIsNone(mod._sell_obs_snapshot_parse(ok0)[0])

    def _snapshot_with_entries(self, entries, at):
        saved_obs = mod._STATE.get("sell_obs")
        saved_day = mod._STATE.get("sell_obs_day")
        mod._STATE["sell_obs"] = entries
        mod._STATE["sell_obs_day"] = self.day
        try:
            return mod._sell_obs_snapshot_encode(self.day, at)
        finally:
            mod._STATE["sell_obs"] = saved_obs
            mod._STATE["sell_obs_day"] = saved_day

    def _positions(self):
        return {"002212.SZ": {"qty": 100.0}, "600519.SH": {"qty": 200.0},
                "000001.SZ": {"qty": 300.0}, "600000.SH": {"qty": 0.0}}

    def test_restore_merges_snapshot_and_keeps_current_only(self):
        # 当前状态：同键条目锚点更晚/低点更高/轮数更少/线现价非空，
        # 另一只票只存在于当前状态（不得被整表覆盖丢掉）。
        mod._STATE["sell_obs"] = {
            (self.day, "002212.SZ", "stop_loss"): {
                "since": self.t0 + 100.0, "rounds": 1, "low": 6.90,
                "line": 7.10, "first_hit_at": self.t0 + 100.0,
                "why": "rebound"},
            (self.day, "600519.SH", "reduce"): {
                "since": self.t0, "rounds": 3, "low": 10.0,
                "line": 100.0, "first_hit_at": self.t0, "why": "pending"},
        }
        mod._STATE["sell_obs_day"] = self.day
        snap_entries = {
            (self.day, "002212.SZ", "stop_loss"): {
                "since": self.t0 - 50.0, "rounds": 4, "low": 6.80,
                "line": None, "first_hit_at": self.t0 - 50.0,
                "why": "pending"},
            (self.day, "000001.SZ", "take_profit"): {
                "since": self.t0 - 10.0, "rounds": 2, "low": 11.0,
                "line": 12.0, "first_hit_at": self.t0 - 10.0,
                "why": "pending"},
            # 不在持仓里（qty=0）的快照条目必须被丢弃。
            (self.day, "600000.SH", "reduce"): {
                "since": self.t0 - 5.0, "rounds": 1, "low": 8.0,
                "line": 8.5, "first_hit_at": self.t0 - 5.0,
                "why": "pending"},
        }
        text = self._snapshot_with_entries(snap_entries, self.t0 - 20.0)
        mod.PARAMS["sell_obs_snapshot"] = text
        buf = io.StringIO()
        with redirect_stdout(buf):
            mod._sell_obs_restore(self.day, self.t0 + 30.0, self._positions())
        out = buf.getvalue()
        self.assertEqual(mod._STATE["sell_obs_restore_day"], self.day)
        self.assertEqual(mod._STATE["sell_obs_day"], self.day)
        merged = mod._STATE["sell_obs"]
        self.assertEqual(set(merged.keys()), {
            (self.day, "002212.SZ", "stop_loss"),
            (self.day, "000001.SZ", "take_profit"),
            (self.day, "600519.SH", "reduce"),
        })
        row = merged[(self.day, "002212.SZ", "stop_loss")]
        self.assertEqual(row["since"], self.t0 - 50.0)
        self.assertEqual(row["first_hit_at"], self.t0 - 50.0)
        self.assertEqual(row["low"], 6.80)
        self.assertEqual(row["rounds"], 4)
        self.assertEqual(row["line"], 7.10)
        self.assertEqual(row["why"], "rebound")
        self.assertEqual(merged[(self.day, "000001.SZ", "take_profit")]["line"], 12.0)
        self.assertEqual(merged[(self.day, "600519.SH", "reduce")]["rounds"], 3)
        self.assertIn("sell_obs_restore ok=1 n=3 day=%s merged=1" % self.day, out)
        self.assertEqual(
            mod._STATE["sell_obs_counters"]["sell_obs_restore_ok_total"], 1)

    # 恢复失败不消耗当日额度，且每个原因只记一次日志。
    def test_restore_failures_do_not_consume_day_and_log_once_per_reason(self):
        positions = self._positions()
        valid = self._snapshot_with_entries(
            {(self.day, "002212.SZ", "stop_loss"): self._entry()}, self.t0)
        cases = [
            ("missing", None, self.t0, 600),
            ("invalid", "SELL_OBS_SNAP v=1 day=%s at=%d n=1 bad" % (
                self.day, int(self.t0)), self.t0, 600),
            ("knob", valid, self.t0, 0),
            ("day", valid.replace("day=" + self.day, "day=20261217"),
             self.t0, 600),
            ("stale", valid, self.t0 + 601.0, 600),
        ]
        for reason, text, now, knob in cases:
            mod._STATE["sell_obs"] = {}
            mod._STATE["sell_obs_day"] = ""
            mod._STATE["sell_obs_restore_day"] = ""
            mod._STATE.pop("sell_obs_restore_fail_seen", None)
            mod._STATE.pop("sell_obs_counters", None)
            if text is None:
                mod.PARAMS.pop("sell_obs_snapshot", None)
            else:
                mod.PARAMS["sell_obs_snapshot"] = text
            mod.PARAMS["sell_obs_restore_max_age_sec"] = knob
            buf = io.StringIO()
            with redirect_stdout(buf):
                mod._sell_obs_restore(self.day, now, positions)
            self.assertEqual(mod._STATE["sell_obs_restore_day"], "",
                             "失败不得消耗当日尝试: " + reason)
            self.assertEqual(mod._STATE["sell_obs"], {})
            ck = "sell_obs_restore_fail_" + reason
            self.assertEqual(mod._STATE["sell_obs_counters"].get(ck), 1)
            self.assertEqual(buf.getvalue().count("sell_obs_restore ok=0"), 1)
            self.assertIn("reason=" + reason, buf.getvalue())
            # 同 (day, reason) 再失败只计数不再刷屏。
            buf2 = io.StringIO()
            with redirect_stdout(buf2):
                mod._sell_obs_restore(self.day, now, positions)
            self.assertEqual(mod._STATE["sell_obs_counters"].get(ck), 2)
            self.assertEqual(buf2.getvalue(), "")
        # 之后新鲜快照仍能恢复成功（之前的失败没有把当日机会耗掉）。
        mod._STATE["sell_obs"] = {}
        mod._STATE["sell_obs_day"] = ""
        mod._STATE["sell_obs_restore_day"] = ""
        mod._STATE.pop("sell_obs_restore_fail_seen", None)
        mod._STATE.pop("sell_obs_counters", None)
        mod.PARAMS["sell_obs_snapshot"] = valid
        mod.PARAMS["sell_obs_restore_max_age_sec"] = 600
        buf = io.StringIO()
        with redirect_stdout(buf):
            mod._sell_obs_restore(self.day, self.t0 + 30.0, positions)
        self.assertEqual(mod._STATE["sell_obs_restore_day"], self.day)
        self.assertIn((self.day, "002212.SZ", "stop_loss"), mod._STATE["sell_obs"])
        self.assertIn("sell_obs_restore ok=1 n=1 day=%s merged=0" % self.day,
                      buf.getvalue())
        self.assertEqual(
            mod._STATE["sell_obs_counters"]["sell_obs_restore_ok_total"], 1)

    def test_first_round_empty_state_emits_n0(self):
        # 首轮本就会发（含 n=0），不需要额外的 emitted 标志。
        buf = io.StringIO()
        with redirect_stdout(buf):
            mod._sell_obs_snapshot_emit(self.day, self.t0)
        line = buf.getvalue()
        self.assertIn("SELL_OBS_SNAP v=1 day=%s" % self.day, line)
        self.assertIn(" n=0", line)
        self.assertEqual(
            mod._STATE["sell_obs_counters"].get("sell_obs_emit_total"), 1)

    def test_same_day_fresh_restore_and_once_only(self):
        # 中文：sell_obs 快照协议/恢复/发射行为断言。
        mod._STATE["sell_obs_day"] = self.day
        mod._STATE["sell_obs"] = {(self.day, "002212.SZ", "stop_loss"): self._entry()}
        text = mod._sell_obs_snapshot_encode(self.day, self.t0)
        mod.PARAMS["sell_obs_snapshot"] = text
        mod._STATE["sell_obs"] = {}
        mod._STATE["sell_obs_day"] = ""
        positions = {"002212.SZ": {"qty": 2600.0}, "600519.SH": {"qty": 0.0}}
        mod._sell_obs_restore(self.day, self.t0 + 30, positions)
        self.assertEqual(len(mod._STATE["sell_obs"]), 1)
        self.assertEqual(mod._STATE["sell_obs_day"], self.day)
        entry = mod._STATE["sell_obs"][(self.day, "002212.SZ", "stop_loss")]
        self.assertEqual(entry["first_hit_at"], self.t0)
        mod._STATE["sell_obs"] = {}
        mod._sell_obs_restore(self.day, self.t0 + 40, positions)
        self.assertEqual(mod._STATE["sell_obs"], {})

    def test_cross_day_stale_future_knob_and_missing_fail_closed(self):
        # 中文：sell_obs 快照协议/恢复/发射行为断言。
        mod._STATE["sell_obs_day"] = self.day
        mod._STATE["sell_obs"] = {(self.day, "002212.SZ", "stop_loss"): self._entry()}
        text = mod._sell_obs_snapshot_encode(self.day, self.t0)
        mod.PARAMS["sell_obs_snapshot"] = text
        positions = {"002212.SZ": {"qty": 2600.0}}
        for _day, _now, _knob in [
            ("20261219", self.t0 + 30, 600),
            (self.day, self.t0 + 601, 600),
            (self.day, self.t0 - 1, 600),
            (self.day, self.t0 + 30, 0),
            (self.day, self.t0 + 30, None),
        ]:
            mod._STATE.clear()
            mod._STATE.update({"sell_obs": {}, "sell_obs_day": "",
                               "sell_obs_restore_day": ""})
            mod.PARAMS["sell_obs_restore_max_age_sec"] = _knob
            mod._sell_obs_restore(_day, _now, positions)
            self.assertEqual(mod._STATE["sell_obs"], {})
        mod._STATE.clear()
        mod._STATE.update({"sell_obs": {}, "sell_obs_day": "", "sell_obs_restore_day": ""})
        mod.PARAMS.pop("sell_obs_snapshot", None)
        mod._sell_obs_restore(self.day, self.t0 + 30, positions)
        self.assertEqual(mod._STATE["sell_obs"], {})

    def test_restore_merges_existing_and_keeps_earlier_clock(self):
        # 中文：热更恢复与现有 sell_obs 合并，保留更早的首次命中时钟与峰值低点。
        mod._STATE["sell_obs_day"] = self.day
        mod._STATE["sell_obs"] = {(self.day, "002212.SZ", "stop_loss"): self._entry()}
        text = mod._sell_obs_snapshot_encode(self.day, self.t0)
        mod.PARAMS["sell_obs_snapshot"] = text
        mod._STATE["sell_obs"] = {
            (self.day, "002212.SZ", "stop_loss"): {
                "since": self.t0 + 100.0, "rounds": 5, "low": 6.80,
                "why": "rebound", "line": 6.95, "first_hit_at": self.t0 + 100.0}}
        mod._STATE["sell_obs_restore_day"] = ""
        positions = {"002212.SZ": {"qty": 2600.0}}
        mod._sell_obs_restore(self.day, self.t0 + 30, positions)
        entry = mod._STATE["sell_obs"][(self.day, "002212.SZ", "stop_loss")]
        self.assertEqual(entry["first_hit_at"], self.t0)
        self.assertEqual(entry["since"], self.t0)
        self.assertEqual(entry["low"], 6.80)
        self.assertEqual(entry["rounds"], 5)
        self.assertEqual(entry["line"], 6.95)
        self.assertEqual(entry["why"], "rebound")

    def test_restored_take_profit_clear_fires_without_reconfirm(self):
        # 中文：恢复的止盈清仓观察窗延续原时钟，满 15 分钟后直接触发不再重新确认。
        mod.PARAMS.update({
            "sell_confirm_window_min": 15,
            "sell_confirm_window_min_take_profit_clear": 15,
            "sell_confirm_window_cap_min": 30,
            "sell_confirm_rebound_pct": 0.7,
            "sell_confirm_close_reserve_min": 5,
            "session_windows": [["09:30", "11:30"], ["13:00", "14:52"]],
        })
        mod._STATE["sell_obs_day"] = self.day
        mod._STATE["sell_obs"] = {
            (self.day, "002212.SZ", "take_profit_clear"): self._entry()}
        text = mod._sell_obs_snapshot_encode(self.day, self.t0)
        mod.PARAMS["sell_obs_snapshot"] = text
        mod._STATE["sell_obs"] = {}
        mod._STATE["sell_obs_restore_day"] = ""
        positions = {"002212.SZ": {"qty": 2600.0}}
        mod._sell_obs_restore(self.day, self.t0 + 30, positions)
        self.assertFalse(mod._confirm_sell(
            self.day, "002212.SZ", "take_profit_clear", self.t0 + 14 * 60, 6.87))
        self.assertTrue(mod._confirm_sell(
            self.day, "002212.SZ", "take_profit_clear", self.t0 + 15 * 60, 6.87))

    def test_emit_first_round_even_when_body_unchanged(self):
        mod._STATE["sell_obs_day"] = self.day
        mod._STATE["sell_obs"] = {}
        mod._STATE["sell_obs_snap_body"] = mod._sell_obs_snapshot_encode(self.day, 0)
        mod._STATE["sell_obs_snap_emitted"] = False
        buf = io.StringIO()
        with redirect_stdout(buf):
            mod._sell_obs_snapshot_emit(self.day, self.t0)
        self.assertIn("SELL_OBS_SNAP", buf.getvalue())
        self.assertTrue(mod._STATE["sell_obs_snap_emitted"])

    def test_positions_none_does_not_consume_attempt(self):
        mod.PARAMS["sell_obs_snapshot"] = mod._sell_obs_snapshot_encode(
            self.day, self.t0)
        mod._sell_obs_restore(self.day, self.t0 + 30, None)
        self.assertEqual(mod._STATE.get("sell_obs_restore_day"), "")
        mod._sell_obs_restore(self.day, self.t0 + 30, {"002212.SZ": {"qty": 2600.0}})
        self.assertEqual(mod._STATE.get("sell_obs_restore_day"), self.day)

    def test_fragmented_emit_reassembles_to_parseable_logical_line(self):
        """长行按 SOBF 短行分片发射，重组后仍是可解析恢复的逻辑行。"""
        mod._STATE["sell_obs_day"] = self.day
        mod._STATE["sell_obs"] = {
            (self.day, "002212.SZ", "stop_loss"): self._entry()}
        for i in range(1, 31):
            mod._STATE["sell_obs"][(self.day, "%06d.SZ" % i, "take_profit")] = \
                self._entry()
        buf = io.StringIO()
        with redirect_stdout(buf):
            mod._sell_obs_snapshot_emit(self.day, self.t0)
        lines = [ln[len("[local_strategy] "):]
                 for ln in buf.getvalue().splitlines()]
        self.assertTrue(lines)
        self.assertTrue(all(ln.startswith("SOBF ") for ln in lines))
        for ln in lines:
            self.assertLessEqual(len(ln), mod._SELL_OBS_SNAP_CHUNK_MAX_CHARS)
        parts = {}
        ident = at = day = ""
        total = 0
        for ln in lines:
            cols = ln.split(" ", 5)
            self.assertEqual(len(cols), 6)
            day, at, ident, inum, data = cols[1], cols[2], cols[3], cols[4], cols[5]
            i_s, n_s = inum.split("/")
            total = int(n_s)
            parts[int(i_s)] = data
        body = "".join(parts[i] for i in range(1, total + 1))
        self.assertEqual(body, mod._sell_obs_snapshot_encode(self.day, self.t0))
        doc, why = mod._sell_obs_snapshot_parse(body)
        self.assertEqual(why, "ok")
        self.assertGreater(len(doc["entries"]), 0)
        self.assertGreater(doc["more"], 0)

    def test_emit_on_change_and_periodic_refresh(self):
        # 中文：sell_obs 快照协议/恢复/发射行为断言。
        mod._STATE["sell_obs_day"] = self.day
        mod._STATE["sell_obs"] = {(self.day, "002212.SZ", "stop_loss"): self._entry()}
        buf = io.StringIO()
        with redirect_stdout(buf):
            mod._sell_obs_snapshot_emit(self.day, self.t0)
        first = buf.getvalue()
        self.assertIn("SELL_OBS_SNAP", first)
        buf = io.StringIO()
        with redirect_stdout(buf):
            mod._sell_obs_snapshot_emit(self.day, self.t0 + 10)
        self.assertEqual(buf.getvalue(), "")
        buf = io.StringIO()
        with redirect_stdout(buf):
            mod._sell_obs_snapshot_emit(self.day, self.t0 + 300)
        self.assertIn("SELL_OBS_SNAP", buf.getvalue())
        mod._STATE["sell_obs"] = {}
        buf = io.StringIO()
        with redirect_stdout(buf):
            mod._sell_obs_snapshot_emit(self.day, self.t0 + 310)
        self.assertIn(" n=0", buf.getvalue())


if __name__ == "__main__":
    unittest.main()
