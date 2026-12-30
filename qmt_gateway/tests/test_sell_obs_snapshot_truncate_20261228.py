# test_sell_obs_snapshot_truncate_20261228.py -- sell_obs snapshot overflow
# truncation + more= protocol locks.
#
# Covers:
#   1. <=64 and <=4096 keeps the legacy byte-identical v1/v2 body;
#   2. overflow truncates risk-first (stop_loss -> reduce -> others -> buys),
#      n<=64, line<=4096, suffix more=<omitted>, n+more=total;
#   3. parse strips optional trailing more=<N>, rejects invalid/middle/dup/
#      zero/negative/mismatch/n=0+more/over-length;
#   4. 200 entries truncate with more>64 accepted;
#   5. single oversized entry or zero fitting entries -> ok=0 overflow;
#   6. restore counters sell_obs_restore_partial_total and logs partial;
#   7. emit accepts truncated lines and fires on change.
import copy
import hashlib
import importlib.util
import io
import os
import sys
import unittest
from contextlib import redirect_stdout

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, GW_DIR)
_SPEC = importlib.util.spec_from_file_location(
    "qmt_strategy_sell_obs_truncate_20261228",
    os.path.join(GW_DIR, "qmt_internal_strategy.py"))
mod = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(mod)


# 构造 sell_obs 快照夹具并恢复参数，确保 v1/v2 与 more= 协议用例互不干扰。
class SellObsTruncateTest(unittest.TestCase):
    def setUp(self):
        self.day = "20261228"
        self.t0 = 1000.0
        self.saved_state = copy.deepcopy(mod._STATE)
        self.saved_params = copy.deepcopy(mod.PARAMS)
        mod._STATE.clear()
        mod._STATE.update({
            "sell_obs": {}, "sell_obs_day": "", "warned": {},
            "sell_obs_restore_day": "", "sell_obs_snap_body": "",
            "sell_obs_snap_at": 0.0, "sell_obs_snap_emitted": False,
            "sell_obs_counters": {}, "sell_obs_restore_fail_seen": set(),
            "buy_seen": {}, "buy_seen_day": "", "buy_intent": {},
        })
        mod.PARAMS.clear()
        mod.PARAMS.update({
            "sell_obs_restore_max_age_sec": 600,
            "sell_confirm_monotonic_enabled": False,
            "buy_confirm_monotonic_enabled": False,
        })

    def tearDown(self):
        mod._STATE.clear()
        mod._STATE.update(self.saved_state)
        mod.PARAMS.clear()
        mod.PARAMS.update(self.saved_params)

    def _entry(self, since=None, why="pending", line=6.9):
        s = self.t0 if since is None else since
        return {"since": s, "rounds": 2, "low": 6.87, "why": why,
                "line": line, "first_hit_at": s}

    def _sym(self, idx, suffix=".SZ"):
        return "%06d%s" % (idx, suffix)

    def _fill(self, items):
        obs = {}
        for sym, kind in items:
            obs[(self.day, sym, kind)] = self._entry()
        mod._STATE["sell_obs"] = obs
        mod._STATE["sell_obs_day"] = self.day

    def _parse_line(self, line):
        doc, why = mod._sell_obs_snapshot_parse(line)
        self.assertEqual(why, "ok", line[:200])
        self.assertIsNotNone(doc)
        return doc

    def _reassemble_output(self, out):
        """把 stdout 中的逻辑行或 SOBF 分片重组回一条 SELL_OBS_SNAP 文本。"""
        lines = []
        for ln in out.splitlines():
            if ln.startswith("[local_strategy] "):
                ln = ln[len("[local_strategy] "):]
            lines.append(ln)
        snap_lines = [ln for ln in lines if ln.startswith("SELL_OBS_SNAP ")]
        frag_lines = [ln for ln in lines if ln.startswith("SOBF ")]
        if snap_lines and not frag_lines:
            self.assertEqual(len(snap_lines), 1, out)
            return snap_lines[0]
        groups = {}
        for ln in frag_lines:
            self.assertLessEqual(len(ln), mod._SELL_OBS_SNAP_CHUNK_MAX_CHARS, ln)
            parts = ln.split(" ", 5)
            self.assertEqual(len(parts), 6, ln)
            self.assertEqual(parts[0], "SOBF")
            day, at, ident, inum, data = parts[1:6]
            i_s, n_s = inum.split("/")
            groups.setdefault((day, at, ident), {})[int(i_s)] = (int(n_s), data)
        self.assertEqual(len(groups), 1, out)
        key, chunks = next(iter(groups.items()))
        n = next(iter(chunks.values()))[0]
        self.assertEqual(sorted(chunks.keys()), list(range(1, n + 1)), out)
        body = "".join(chunks[i][1] for i in range(1, n + 1))
        self.assertEqual(
            hashlib.sha256(body.encode("ascii")).hexdigest()[:8], key[2])
        return body

    # ---- small sets stay byte-identical -------------------------------------
    # 小集合下 v1 与 v2 字节一致，保证老消费方在风险优先裁剪开启时不受影响。
    def test_small_v1_and_v2_byte_identical(self):
        mod._STATE["sell_obs"] = {
            (self.day, "600519.SH", "reduce"): self._entry(),
            (self.day, "002212.SZ", "stop_loss"): self._entry(),
        }
        mod._STATE["sell_obs_day"] = self.day
        line = mod._sell_obs_snapshot_encode(self.day, 1060.0)
        expected = (
            "SELL_OBS_SNAP v=1 day=20261228 at=1060 n=2 "
            "e=reduce|600519.SH|1000.0|2|6.87|6.9|1000.0|pending "
            "e=stop_loss|002212.SZ|1000.0|2|6.87|6.9|1000.0|pending")
        self.assertEqual(line, expected)
        self.assertNotIn("more=", line)
        doc = self._parse_line(line)
        self.assertEqual(doc["more"], 0)
        self.assertEqual(len(doc["entries"]), 2)

        # 同时打开 monotonic 确认窗，验证快照截断不会篡改既有确认锚。
        mod.PARAMS["buy_confirm_monotonic_enabled"] = True
        mod._STATE["buy_seen"] = {"600519.SH": [self.t0, self.t0, self.t0]}
        mod._STATE["buy_intent"] = {"600519.SH": "new"}
        mod._STATE["sell_obs"] = {
            (self.day, "002212.SZ", "stop_loss"): self._entry(),
        }
        line2 = mod._sell_obs_snapshot_encode(self.day, 1000.0)
        expected2 = (
            "SELL_OBS_SNAP v=2 day=20261228 at=1000 n=2 "
            "e=stop_loss|002212.SZ|1000.0|2|6.87|6.9|1000.0|pending "
            "b=600519.SH|1000.0|1000.0|3|new")
        self.assertEqual(line2, expected2)
        doc2 = self._parse_line(line2)
        self.assertEqual(doc2["more"], 0)
        self.assertEqual(len(doc2["buys"]), 1)

    # ---- 70 ordinary entries truncate with more= ----------------------------
    def test_70_entries_truncate_and_restore_counts_partial(self):
        items = [(self._sym(i), "take_profit") for i in range(1, 71)]
        self._fill(items)
        line = mod._sell_obs_snapshot_encode(self.day, 1060.0)
        self.assertTrue(line.startswith("SELL_OBS_SNAP v=1 "))
        self.assertNotIn("ok=0", line)
        self.assertLessEqual(len(line), 4096)
        doc = self._parse_line(line)
        n = len(doc["entries"])
        self.assertLessEqual(n, 64)
        self.assertGreater(n, 0)
        self.assertEqual(doc["more"], 70 - n)
        self.assertGreater(doc["more"], 0)
        self.assertTrue(line.endswith(" more=%d" % doc["more"]))

        # restore merges only entries for held symbols and counts partial.
        positions = {sym: {"qty": 100.0} for sym, _kind in doc["entries"]}
        mod._STATE["sell_obs"] = {}
        mod.PARAMS["sell_obs_snapshot"] = line
        buf = io.StringIO()
        with redirect_stdout(buf):
            mod._sell_obs_restore(self.day, 1060.0, positions)
        out = buf.getvalue()
        self.assertEqual(len(mod._STATE["sell_obs"]), n)
        self.assertEqual(
            mod._STATE["sell_obs_counters"]["sell_obs_restore_partial_total"], 1)
        self.assertIn("sell_obs_restore_partial ok=1 n=%d more=%d" % (
            n, doc["more"]), out)

    def test_risk_legs_priority_kept_first(self):
        items = []
        # Make risk legs sort late alphabetically so legacy ordering would drop them.
        for i in range(100, 170):
            items.append((self._sym(i), "take_profit"))
        for i in range(40, 50):
            items.append((self._sym(i), "reduce"))
        for i in range(30, 40):
            items.append((self._sym(i), "stop_loss"))
        self._fill(items)
        line = mod._sell_obs_snapshot_encode(self.day, 1060.0)
        doc = self._parse_line(line)
        kinds = [kind for (_sym, kind) in doc["entries"].keys()]
        self.assertLessEqual(len(kinds), 64)
        self.assertGreater(doc["more"], 0)
        # stop_loss entries before reduce entries; both before other kinds.
        first_non_sl = next((i for i, k in enumerate(kinds)
                             if k != "stop_loss"), len(kinds))
        first_other = next((i for i, k in enumerate(kinds)
                            if k not in ("stop_loss", "reduce")), len(kinds))
        self.assertTrue(all(k == "stop_loss" for k in kinds[:first_non_sl]))
        self.assertTrue(all(k == "reduce"
                            for k in kinds[first_non_sl:first_other]))

    # 同腿多条记录时取最早锚点，避免截断丢掉最保守的卖单确认时点。
    def test_same_leg_earlier_anchor_wins(self):
        anchors = {}
        for i in range(1, 71):
            sym = self._sym(i)
            anchors[sym] = self.t0 + i * 10.0
            mod._STATE["sell_obs"][(self.day, sym, "stop_loss")] = self._entry(
                since=anchors[sym])
        mod._STATE["sell_obs_day"] = self.day
        line = mod._sell_obs_snapshot_encode(self.day, 1060.0)
        doc = self._parse_line(line)
        picked = sorted(anchors[sym] for (sym, _k) in doc["entries"].keys())
        omitted = sorted(v for sym, v in anchors.items()
                         if sym not in {s for (s, _k) in doc["entries"].keys()})
        self.assertTrue(picked)
        self.assertTrue(omitted)
        self.assertLessEqual(max(picked), min(omitted))

    # ---- 200 entries: more may exceed 64 ------------------------------------
    def test_200_entries_more_can_exceed_64(self):
        items = [(self._sym(i), "take_profit") for i in range(1, 201)]
        self._fill(items)
        line = mod._sell_obs_snapshot_encode(self.day, 1060.0)
        self.assertNotIn("ok=0", line)
        self.assertLessEqual(len(line), mod._SELL_OBS_SNAP_EMIT_MAX_CHARS)
        self.assertLessEqual(len(line), 4096)
        doc = self._parse_line(line)
        n = len(doc["entries"])
        self.assertLessEqual(n, 64)
        self.assertEqual(doc["more"], 200 - n)
        self.assertGreater(doc["more"], 64)

    # ---- boundary: single oversized entry or zero fitting -------------------
    def test_single_oversized_entry_returns_overflow(self):
        sym = "A" * 4200 + ".SZ"
        self._fill([(sym, "stop_loss")])
        line = mod._sell_obs_snapshot_encode(self.day, 1060.0)
        self.assertIn("ok=0 reason=overflow", line)
        self.assertIsNone(mod._sell_obs_snapshot_parse(line)[0])

    # ---- strict parser ------------------------------------------------------
    # 严格拒绝非法 more= 变体（非末尾、非整数、重复），防止解析器静默误剥字段。
    def test_parse_rejects_bad_more_forms(self):
        good = ("SELL_OBS_SNAP v=1 day=%s at=1000 n=1 "
                "e=stop_loss|002212.SZ|1000.0|2|6.87|6.9|-|pending" % self.day)
        self.assertEqual(self._parse_line(good + " more=5")["more"], 5)
        bad_lines = [
            good + " more=abc",
            good + " more=-1",
            good + " more=0",
            good + " more=",
            good.replace("n=1", "n=0") + " more=5",
            "SELL_OBS_SNAP v=1 day=%s at=1000 n=2 "
            "e=stop_loss|002212.SZ|1000.0|2|6.87|6.9|-|pending more=5" % self.day,
            "SELL_OBS_SNAP v=1 day=%s at=1000 n=0 e=stop_loss|x" % self.day,
            "SELL_OBS_SNAP v=1 day=%s at=1000 n=0 more=5" % self.day,
        ]
        # middle more= token
        mid = good.replace("n=1 ", "n=1 more=5 ")
        bad_lines.append(mid)
        # duplicate more= tokens
        bad_lines.append(good + " more=5 more=6")
        # more= with mismatched n after stripping
        bad_lines.append(good.replace("n=1", "n=2") + " more=5")
        for text in bad_lines:
            doc, why = mod._sell_obs_snapshot_parse(text)
            self.assertIsNone(doc, text)
            self.assertEqual(why, "invalid", text)
        # total length >4096 rejected
        long_line = ("SELL_OBS_SNAP v=1 day=%s at=1000 n=1 e=stop_loss|%s|"
                     "1000.0|2|6.87|6.9|-|pending" % (
                         self.day, "A" * 4200))
        self.assertIsNone(mod._sell_obs_snapshot_parse(long_line)[0])

    # ---- emit works on truncated line and fires on change -------------------
    def test_emit_accepts_truncated_line_and_fires_on_change(self):
        """超过单行预算的长快照按 SOBF 短行分片发射，重组后带 more= 且无 ok=0。"""
        items = [(self._sym(i), "take_profit") for i in range(1, 71)]
        self._fill(items)
        buf = io.StringIO()
        with redirect_stdout(buf):
            mod._sell_obs_snapshot_emit(self.day, 1060.0)
        out = buf.getvalue()
        emitted = [ln for ln in out.splitlines() if "SOBF " in ln]
        self.assertGreater(len(emitted), 1, out)
        body = self._reassemble_output(out)
        self.assertEqual(body, mod._sell_obs_snapshot_encode(self.day, 1060.0))
        self.assertIn("more=", body)
        self.assertNotIn("ok=0", body)
        self.assertLessEqual(len(body), mod._SELL_OBS_SNAP_EMIT_MAX_CHARS)
        doc = self._parse_line(body)
        self.assertGreater(doc["more"], 0)
        self.assertEqual(
            mod._STATE["sell_obs_counters"]["sell_obs_emit_total"], 1)
        self.assertGreater(
            mod._STATE["sell_obs_counters"]["sell_obs_emit_frag_total"], 1)
        # unchanged state inside half max-age: no new emit.
        buf2 = io.StringIO()
        with redirect_stdout(buf2):
            mod._sell_obs_snapshot_emit(self.day, 1060.0 + 1.0)
        self.assertEqual(
            mod._STATE["sell_obs_counters"]["sell_obs_emit_total"], 1)
        # structural risk change inside 5s bypass window: coalesced.
        mod._STATE["sell_obs"][(self.day, self._sym(999), "stop_loss")] = \
            self._entry()
        buf3 = io.StringIO()
        with redirect_stdout(buf3):
            mod._sell_obs_snapshot_emit(self.day, 1060.0 + 2.0)
        self.assertEqual(buf3.getvalue(), "")
        self.assertEqual(
            mod._STATE["sell_obs_counters"]["sell_obs_emit_total"], 1)
        self.assertEqual(
            mod._STATE["sell_obs_counters"]["sell_obs_emit_throttled_total"], 1)
        # after 5s the risk change bypasses the 120s merge window.
        buf4 = io.StringIO()
        with redirect_stdout(buf4):
            mod._sell_obs_snapshot_emit(self.day, 1060.0 + 6.0)
        body4 = self._reassemble_output(buf4.getvalue())
        self.assertEqual(
            mod._STATE["sell_obs_counters"]["sell_obs_emit_total"], 2)
        self.assertIn("e=stop_loss|000999.SZ|", body4)

    def test_short_snapshot_still_single_legacy_line(self):
        mod._STATE["sell_obs"] = {
            (self.day, "002212.SZ", "stop_loss"): self._entry()}
        mod._STATE["sell_obs_day"] = self.day
        buf = io.StringIO()
        with redirect_stdout(buf):
            mod._sell_obs_snapshot_emit(self.day, self.t0)
        out = buf.getvalue()
        self.assertIn("[local_strategy] SELL_OBS_SNAP v=1 ", out)
        self.assertNotIn("SOBF ", out)
        self._parse_line(self._reassemble_output(out))

    def test_emit_throttle_buy_progress_120s_and_risk_5s_bypass(self):
        mod.PARAMS["buy_confirm_monotonic_enabled"] = True
        mod._STATE["buy_seen"] = {"600519.SH": [self.t0]}
        mod._STATE["buy_intent"] = {"600519.SH": "new"}
        mod._STATE["sell_obs"] = {
            (self.day, "002212.SZ", "stop_loss"): self._entry()}
        mod._STATE["sell_obs_day"] = self.day
        buf = io.StringIO()
        with redirect_stdout(buf):
            mod._sell_obs_snapshot_emit(self.day, self.t0)
        self.assertIn("SELL_OBS_SNAP v=2 ", buf.getvalue())
        self.assertEqual(
            mod._STATE["sell_obs_counters"]["sell_obs_emit_total"], 1)
        # b= last_at/rounds drift inside 120s is coalesced (risk key unchanged).
        mod._STATE["buy_seen"]["600519.SH"] = [self.t0, self.t0 + 60.0]
        buf2 = io.StringIO()
        with redirect_stdout(buf2):
            mod._sell_obs_snapshot_emit(self.day, self.t0 + 60.0)
        self.assertEqual(buf2.getvalue(), "")
        self.assertEqual(
            mod._STATE["sell_obs_counters"]["sell_obs_emit_total"], 1)
        self.assertEqual(
            mod._STATE["sell_obs_counters"]["sell_obs_emit_throttled_total"], 1)
        self.assertEqual(mod._STATE["sell_obs_snap_at"], self.t0)
        # low/rounds drift on e= also stays inside the 120s merge window.
        entry = mod._STATE["sell_obs"][(self.day, "002212.SZ", "stop_loss")]
        entry["low"] = 6.80
        entry["rounds"] = 5
        buf3 = io.StringIO()
        with redirect_stdout(buf3):
            mod._sell_obs_snapshot_emit(self.day, self.t0 + 61.0)
        self.assertEqual(buf3.getvalue(), "")
        self.assertEqual(
            mod._STATE["sell_obs_counters"]["sell_obs_emit_total"], 1)
        # at 120s the regular snapshot is emitted with the updated progress.
        buf4 = io.StringIO()
        with redirect_stdout(buf4):
            mod._sell_obs_snapshot_emit(self.day, self.t0 + 120.0)
        body4 = self._reassemble_output(buf4.getvalue())
        self.assertEqual(
            mod._STATE["sell_obs_counters"]["sell_obs_emit_total"], 2)
        self.assertIn("b=600519.SH|", body4)
        self.assertIn("|5|6.8|", body4)
        # risk structure change bypasses at >=5s.
        mod._STATE["sell_obs"][(self.day, "000001.SZ", "reduce")] = \
            self._entry(why="pending")
        buf5 = io.StringIO()
        with redirect_stdout(buf5):
            mod._sell_obs_snapshot_emit(self.day, self.t0 + 125.0)
        body5 = self._reassemble_output(buf5.getvalue())
        self.assertEqual(
            mod._STATE["sell_obs_counters"]["sell_obs_emit_total"], 3)
        self.assertIn("e=reduce|000001.SZ|", body5)
        # another risk change 2s later is throttled, then sent at +5s.
        mod._STATE["sell_obs"][(self.day, "000001.SZ", "reduce")]["why"] = "rebound"
        buf6 = io.StringIO()
        with redirect_stdout(buf6):
            mod._sell_obs_snapshot_emit(self.day, self.t0 + 127.0)
        self.assertEqual(buf6.getvalue(), "")
        buf7 = io.StringIO()
        with redirect_stdout(buf7):
            mod._sell_obs_snapshot_emit(self.day, self.t0 + 130.0)
        body7 = self._reassemble_output(buf7.getvalue())
        self.assertEqual(
            mod._STATE["sell_obs_counters"]["sell_obs_emit_total"], 4)
        self.assertIn("|rebound", body7)

    def test_fragmented_long_v2_roundtrips_parse_and_restore(self):
        """v2 长快照分片发射 → 重组解析 → 跨热更恢复 sell_obs 与 buy_seen。"""
        mod.PARAMS["buy_confirm_monotonic_enabled"] = True
        for i in range(1, 41):
            sym = self._sym(i)
            mod._STATE["buy_seen"][sym] = [self.t0, self.t0 + 60.0, self.t0 + 120.0]
            mod._STATE["buy_intent"][sym] = "new"
        mod._STATE["buy_seen_day"] = self.day
        mod._STATE["sell_obs"] = {
            (self.day, "002212.SZ", "stop_loss"): self._entry()}
        mod._STATE["sell_obs_day"] = self.day
        body = mod._sell_obs_snapshot_encode(self.day, self.t0)
        self.assertGreater(len(body), mod._SELL_OBS_SNAP_CHUNK_MAX_CHARS)
        self.assertLessEqual(len(body), mod._SELL_OBS_SNAP_EMIT_MAX_CHARS)
        buf = io.StringIO()
        with redirect_stdout(buf):
            mod._sell_obs_snapshot_emit(self.day, self.t0)
        out = buf.getvalue()
        for ln in out.splitlines():
            payload = ln[len("[local_strategy] "):] if ln.startswith("[local_strategy] ") else ln
            self.assertLessEqual(len(payload), mod._SELL_OBS_SNAP_CHUNK_MAX_CHARS, ln)
        reassembled = self._reassemble_output(out)
        self.assertEqual(reassembled, body)
        doc = self._parse_line(reassembled)
        self.assertGreater(doc["more"], 0)
        self.assertGreater(len(doc["buys"]), 0)
        self.assertEqual(len(doc["entries"]), 1)
        positions = {"002212.SZ": {"qty": 100.0}}
        mod._STATE["sell_obs"] = {}
        mod._STATE["buy_seen"] = {}
        mod.PARAMS["sell_obs_snapshot"] = reassembled
        mod._STATE["sell_obs_restore_day"] = ""
        buf2 = io.StringIO()
        with redirect_stdout(buf2):
            mod._sell_obs_restore(self.day, self.t0 + 10.0, positions)
        self.assertEqual(len(mod._STATE["sell_obs"]), 1)
        self.assertEqual(len(mod._STATE["buy_seen"]), len(doc["buys"]))
        self.assertIn("sell_obs_restore ok=1", buf2.getvalue())


if __name__ == "__main__":
    unittest.main()
