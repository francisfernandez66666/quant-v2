# test_rule_abstain_readout_20261210.py — §CLOUD-BOX-UNIFY ITEM-10 的弃权读数锁。
#
# 为什么这条读数必须单独存在：n_shape 的输入维度盒内拿不全时，执行腿会**弃权**（不编数）。
# 若弃权与"今天没信号"共用同一条 `round_skips` 直方图，1000 只票每轮各一条会把
# 真正花钱的理由（资金/额度/集中度）挤出 top-12 —— 读起来像"今天没什么可买"，
# 实际是"这条腿整天没看到输入"。所以弃权原因走**独立读数行** `rule_abstain total=N ...`，
# 键是 `<kind>:<why>`。
#
# 本文件钉三件事：
#   1) 行为：移植规则返回 None 且写明原因时，原因进 `summary["rule_abstain"]`，**不**进 `skipped`；
#   2) 负锁：规则不写原因（干净弃权）时不得凭空造一条 abstain（否则计数会虚高）；
#   3) 读数行在册：`rule_abstain total=` 必须是独立 `_log` 行，且键格式带 kind 前缀。
#
# English: the abstain readout contract — reasons land in their own bucket (never in the
# money-facing `skipped` histogram), a silent decline creates no entry, and the log line stays.
import os
import unittest

# 只 import 模块、不绑类名（绑了 pytest 会把 ReplayTest 的 12 条基线用例也收进本文件）。
import test_carrier_replay_20261110 as _replay

HERE = os.path.dirname(os.path.abspath(__file__))
CARRIER_SRC = os.path.join(HERE, "..", "qmt_internal_strategy.py")


class RuleAbstainTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        _replay.ReplayTest.setUpClass.__func__(cls)

    def _reset(self, *args, **kwargs):
        return _replay.ReplayTest._reset(self, *args, **kwargs)

    def _round(self):
        self.clock.now = _replay._T1.timestamp()
        return self.mod.run_round(
            _replay._Ctx({self.symbol: self.tick}), _replay._T1)

    def _register(self, kind, why):
        """注册一条只会弃权的移植规则（why=None 表示"干净弃权"，不写原因）。"""
        def _rule(params, ctx):
            if why:
                ctx["_n_shape_skip"] = why
            return None
        self.mod._PORTED_RULES[kind] = (_rule, "rules_nshape")
        self.mod.PARAMS["rule_arm"] = {kind: "live"}

    def test_reason_lands_in_its_own_bucket(self):
        self._reset(_replay._Counter(positions=[], cash=500000.0, total=500000.0))
        self._register("n_shape", "d1_absent")
        s = self._round()
        agg = s.get("rule_abstain") or {}
        self.assertEqual(agg.get("n_shape:d1_absent"), 1,
                         "弃权原因必须按 <kind>:<why> 记账，实得 %r" % (agg,))
        # 关键负锁：不能同时写进 skipped —— 那正是"把钱的理由挤出 top-12"的形态。
        bad = [x for x in (s.get("skipped") or []) if x.get("reason") == "d1_absent"]
        self.assertEqual(bad, [], "弃权原因不许混进 round_skips 直方图：%r" % (bad,))

    def test_silent_decline_creates_no_entry(self):
        self._reset(_replay._Counter(positions=[], cash=500000.0, total=500000.0))
        self._register("n_shape", None)
        s = self._round()
        self.assertEqual(s.get("rule_abstain") or {}, {},
                         "规则没写原因时不得凭空造 abstain（计数会虚高）")

    def test_readout_line_is_standalone_and_prefixed(self):
        src = open(CARRIER_SRC, encoding="utf-8").read()
        self.assertIn('_log("rule_abstain total=%d %s"', src,
                      "缺独立的 rule_abstain 读数行（舍入进 round_skips 就读不出弃权面）")
        self.assertIn('"%s:%s" % (kind, _why)', src,
                      "abstain 键必须带 kind 前缀（否则分不清是谁弃权的）")

    def test_rule_state_readout_from_round(self):
        """§NSHAPE-EVENT-QUANT 2026-12-24: standalone rule_state line per round."""
        self._reset(_replay._Counter(positions=[], cash=500000.0, total=500000.0))

        def _rule(params, ctx):
            ctx["_n_shape_state"] = "negative"
            ctx["_n_shape_macd_state"] = "insufficient"
            return None

        # 规则返回 abstain 时记录负态与 MACD 不足读数，供独立 rule_state 行校验。
        self.mod._PORTED_RULES["n_shape"] = (_rule, "rules_nshape")
        self.mod.PARAMS["rule_arm"] = {"n_shape": "live"}
        logs = []
        orig = self.mod._log
        self.mod._log = lambda msg: logs.append(str(msg))
        try:
            s = self._round()
            self.mod._log_rule_state_readouts(s)
        finally:
            self.mod._log = orig
        rs = (s.get("rule_state") or {}).get("n_shape") or {}
        self.assertEqual(rs.get("total"), 1, rs)
        self.assertEqual(rs.get("negative"), 1, rs)
        self.assertEqual(rs.get("macd_insufficient"), 1, rs)
        line = [l for l in logs if l.startswith("rule_state kind=n_shape ")]
        self.assertEqual(len(line), 1, logs)
        for token in ("total=1", "negative=1", "pending=0",
                      "not_evaluated=0", "macd_insufficient=1"):
            self.assertIn(token, line[0])

    # ns_buy_gates 汇总行：在册键按固定顺序输出、未知键垫后，畸形输入不抛。
    def test_ns_buy_gates_line_order_and_never_raises(self):
        summary = {"ns_buy_gates": {}}
        sig = {"kind": "n_shape", "side": "buy"}
        for reason in ("max_positions", "vwap_missing",
                       "confirm_rounds_2_of_2", "buy_retry_2"):
            self.mod._ns_buy_gate_note(summary, sig, reason)
        logs = []
        orig = self.mod._log
        self.mod._log = lambda msg: logs.append(str(msg))
        try:
            self.mod._log_rule_state_readouts(summary)
            self.mod._log_rule_state_readouts(None)
            self.mod._log_rule_state_readouts({
                "rule_state": {"n_shape": "bad"}, "ns_buy_gates": "bad"})
        finally:
            self.mod._log = orig
        self.assertEqual(len(logs), 1, logs)
        self.assertTrue(logs[0].startswith("ns_buy_gates total=4 "), logs[0])
        order = ["vwap_missing", "confirm_rounds", "max_positions", "buy_retry"]
        positions = [logs[0].index(k + "=") for k in order]
        self.assertEqual(positions, sorted(positions), logs[0])
