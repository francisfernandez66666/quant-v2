# -*- coding: utf-8 -*-
"""Golden-pit buyback window: side policy stops controlling buys after full_at.

Owner ruling 2026-12-01: bear and range only govern buys before 14:00;
afterwards all three modes release new/add and sizing multipliers go neutral.
Non-side hard gates (same_symbol_day / tp_rebuy_block) must survive.
"""

import unittest

from qmt_gateway import rules_sizing as rs


DAY = "20261201"


def _params(mode="bear", level=2, allow_new=False, allow_add=False,
            tm=0.85, right=0.8, hhmm="14:30"):
    """夹具：在 SIZING_DEFAULTS 上覆盖侧策略开关与目标乘子（缺省=熊市 L2、14:30 已放行）。"""
    p = dict(rs.SIZING_DEFAULTS)
    p.update({
        "side_policy_enabled": True,
        "side_ramp_enabled": True,
        "side_ramp_full_at": "14:00",
        "side_policy": {
            "day": DAY, "enabled": True, "mode": mode, "level": level,
            "allow_new": allow_new, "allow_add": allow_add,
            "target_multiplier": tm, "left_weight": 1.0, "right_weight": right,
            "reason": "bear_no_new",
            "asof_ts": 1796100000, "latch_until_ts": 0,
        },
    })
    return p


def _ctx(hhmm):
    return {"day": DAY, "hhmm": hhmm, "now_ts": 1796101800, "total_asset": 100000.0,
            "available_cash": 60000.0, "last_price": 10.0}


_SIG = {"entry_style": "right", "score": 0.9, "threshold": 0.8, "short": "FC000001"}


class TestSideFullRelease(unittest.TestCase):
    def test_clock_only_reads_full_at(self):
        p = _params()
        self.assertFalse(rs.side_buy_full_release(p, "13:59"))
        self.assertTrue(rs.side_buy_full_release(p, "14:00"))
        self.assertTrue(rs.side_buy_full_release(p, "14:30"))
        self.assertFalse(rs.side_buy_full_release(p, None))
        # unrelated bad ramp cell must not block the hard release
        p["side_ramp_bear_pm"] = -1
        self.assertTrue(rs.side_buy_full_release(p, "14:30"))

    def test_admission_is_mode_independent(self):
        for mode, level, tm in (("bear", 2, 0.85), ("range", 0, 1.0), ("bull", 3, 1.15)):
            p = _params(mode=mode, level=level, tm=tm)
            ok, why = rs.side_buy_allowed(p, _ctx("13:59"), _SIG, "new", 0, False, False, False)
            if mode == "bear":
                self.assertFalse(ok)
                self.assertEqual(why, "side_policy_no_new")
            ok, why = rs.side_buy_allowed(p, _ctx("14:30"), _SIG, "new", 0, False, False, False)
            self.assertTrue(ok, (mode, why))
            self.assertEqual(why, "")

    def test_non_side_gates_survive(self):
        p = _params()
        self.assertEqual(
            rs.side_buy_allowed(p, _ctx("14:30"), _SIG, "new", 0, False, True, True),
            (False, "same_symbol_day"))
        self.assertEqual(
            rs.side_buy_allowed(p, _ctx("14:30"), _SIG, "new", 0, True, False, False),
            (False, "tp_rebuy_block"))
        self.assertTrue(rs.side_buy_allowed(p, _ctx("14:30"), _SIG, "t_leg", 100, True, True, False)[0])

    def test_multipliers_after_full_at_only_lift(self):
        """2026-12-02 owner: after full_at the release only LIFTS, never cuts.

        bear/range TM <= 1 goes back to 1.0 (the 12-01 meaning of "no buy
        controls"), while bull's 1.15 is KEPT -- bull may pierce the 14:00 TM
        neutralisation. Style weight stays neutral for every mode.
        """
        for mode, level, tm, want in (("bear", 2, 0.85, 1.0), ("range", 0, 1.0, 1.0),
                                      ("bull", 3, 1.15, 1.15)):
            p = _params(mode=mode, level=level, tm=tm)
            self.assertEqual(rs.side_target_multiplier(p, _ctx("14:30"), "new"), want, mode)
            self.assertEqual(rs.side_style_weight(p, _ctx("14:30"), "right"), 1.0)
            self.assertEqual(rs.side_target_multiplier(p, _ctx("13:59"), "new"), tm)


if __name__ == "__main__":
    unittest.main()
