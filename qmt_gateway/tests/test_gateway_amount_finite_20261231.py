# test_gateway_amount_finite_20261231.py -- §P2-GW-CAP 网关金额有限性/名义额重算。
import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import gateway  # noqa: E402


class _StubStore(object):
    def list_positions(self):
        return []


def _gw(cap=10000.0):
    g = object.__new__(gateway.Gateway)
    g.cfg = {"max_order_amount": cap, "max_positions": 0,
             "allowed_strategies": [], "strict_fields": False}
    g.store = _StubStore()
    return g


class GatewayAmountFiniteTest(unittest.TestCase):
    def _req(self, **kw):
        req = {"code": "600519.SH", "qty": 100, "price": 10.0,
               "signal_id": "buy:600519.SH:dragon:20261231",
               "side": "买入", "amount": 1000.0}
        req.update(kw)
        return req

    def test_nan_inf_rejected(self):
        g = _gw()
        for field, val in (("price", float("nan")), ("price", float("inf")),
                           ("amount", float("nan")), ("amount", float("inf"))):
            out = {}
            res = g._validate_order_request(self._req(**{field: val}), out)
            self.assertIsNotNone(res, (field, val))
            self.assertEqual(res[0], 400, (field, val))

    def test_notional_recomputed_blocks_underdeclared_amount(self):
        # 声报 amount=1000，但 qty=1500 × price=10 = 15000 > 10000 帽 → 必须拒。
        g = _gw()
        res = g._validate_order_request(self._req(qty=1500, amount=1000.0), {})
        self.assertIsNotNone(res)
        self.assertEqual(res[0], 400)
        self.assertIn("gateway cap", res[1]["err"])

    def test_normal_below_cap_passes(self):
        g = _gw()
        self.assertIsNone(g._validate_order_request(self._req(qty=900, amount=9000.0), {}))


if __name__ == "__main__":
    unittest.main()
