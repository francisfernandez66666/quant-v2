# -*- coding: utf-8 -*-
"""§READOUT-WIRING-20261208：生产核验核出的四处"读数漏接线"补齐行为腿。

来源：2026-12-08 生产实读（不依赖记忆/文档）发现方案要求但代码里缺的四处读数：
  1. W3.3  sell_price_below_line_pct —— 保护腿 hit 价低于判据线时留痕（事后看少卖多少）；
  2. D3    sector_unknown        —— unknown 放行做 T，但必须计数+输出（静默失效最贵）；
  3. W1    trend 块逐字段        —— ma5/ma10/ma20/ma60/斜率/位置/rps（缺窗口=None 不画 0）；
  4. W0.1  sector_src            —— 板块归属来源标记（em/csrc），解释"为什么归到这个板块"。

四条都是**纯读数**，不改任何闸门判定、报价或数量。负锁全部针对"写了不输出"与"缺数画 0"。
"""

import importlib.util
import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
REPO = os.path.dirname(GATEWAY)
sys.path.insert(0, GATEWAY)

import qmt_internal_strategy as qs  # noqa: E402

HR_PATH = os.path.join(REPO, "scripts", "carrier_hot_reload_gz.py")
spec = importlib.util.spec_from_file_location("readout_hotreload", HR_PATH)
hr = importlib.util.module_from_spec(spec)
spec.loader.exec_module(hr)


def _bars(closes):
    rows = [[int(round(c * 1000)), int(round(c * 999)), int(round(c * 1000)),
             1000, 100000.0, 20261200 + i] for i, c in enumerate(closes)]
    return {"n": len(rows), "scale": 1000, "rows": rows}


class TrendFieldsTest(unittest.TestCase):
    """W1：逐字段读数，缺窗口为 None 不画 0。"""

    def test_full_window_fields(self):
        closes = [10.0] * 59 + [12.0]
        f = hr._trend_fields_of_bars(_bars(closes))
        self.assertIsNotNone(f["ma5"])
        self.assertIsNotNone(f["ma10"])
        self.assertIsNotNone(f["ma20"])
        self.assertIsNotNone(f["ma60"])
        self.assertIsNotNone(f["ma20_slope_pct"])
        self.assertIsNotNone(f["pos_vs_ma20_pct"])
        self.assertAlmostEqual(f["ma60"], sum(closes) / 60.0, places=3)

    def test_short_window_is_none_not_zero(self):
        f = hr._trend_fields_of_bars(_bars([10.0] * 10))
        self.assertIsNone(f["ma20"])       # 不足 20 根 ⇒ None，不是 0
        self.assertIsNone(f["ma60"])
        self.assertIsNone(f["ma20_slope_pct"])
        self.assertIsNotNone(f["ma10"])

    def test_uptrend_classification(self):
        # 最后 20 根(11.0)相对前 20 根(10.0)斜率 +10%，且现价站上 MA20 ⇒ up
        closes = [10.0] * 40 + [11.0] * 20
        self.assertEqual(hr._trend_of_bars(_bars(closes)), "up")


class ReadoutWiringTest(unittest.TestCase):
    """负锁：读数写入点与日志输出点必须都在（写了不输出等于没做）。"""

    def test_below_line_readout_and_log(self):
        src = open(os.path.join(GATEWAY, "qmt_internal_strategy.py"),
                   encoding="utf-8").read()
        self.assertIn('summary.setdefault("sell_price_below_line_pct", [])', src)
        # §SELL-HIT-REFRESH（2026-12-28）：TP/TT 走 _tp_leg，SL/RD 靠 _prot_leg 补读数，
        # 旧四元组死条件已拆（_tp_leg_of_short 本体不动，仍只认 TP 家族）。
        self.assertIn('_tp_leg in ("take_profit", "take_profit_clear") or _prot_leg', src)
        self.assertIn("_quote_px < _line_px", src)
        self.assertIn("round_sell_below_line", src)

    def test_sector_unknown_count_and_log(self):
        src = open(os.path.join(GATEWAY, "qmt_internal_strategy.py"),
                   encoding="utf-8").read()
        self.assertIn('summary.setdefault("sector_unknown", [])', src)
        self.assertIn('_trend_reading in (None, "", "unknown")', src)
        self.assertIn("round_sector_unknown", src)

    def test_sector_src_map_exists(self):
        src = open(HR_PATH, encoding="utf-8").read()
        self.assertIn("def _load_sector_src_map(", src)
        self.assertIn('"sector_src": sector_src_map.get(code)', src)


if __name__ == "__main__":
    unittest.main()
