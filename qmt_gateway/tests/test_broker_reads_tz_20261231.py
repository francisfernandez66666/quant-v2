# test_broker_reads_tz_20261231.py -- §P2-BOX-TZ 纯日历日期剪枝（不依赖宿主机时区）。
import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import broker_reads  # noqa: E402


class RecentCutoffTZTest(unittest.TestCase):
    def test_pure_calendar_shift(self):
        self.assertEqual(broker_reads._recent_cutoff("20261231", 1), "20261231")
        self.assertEqual(broker_reads._recent_cutoff("20261231", 2), "20261230")
        self.assertEqual(broker_reads._recent_cutoff("20260301", 2), "20260228")
        self.assertEqual(broker_reads._recent_cutoff("20240101", 3), "20231230")
        self.assertEqual(broker_reads._recent_cutoff("20261231", 0), "20261231")
        self.assertEqual(broker_reads._recent_cutoff("bad", 2), "bad")

    def test_no_host_tz_in_cutoff(self):
        src = open(broker_reads.__file__, encoding="utf-8").read()
        body = src[src.index("def _recent_cutoff("):src.index("def _real_under(", src.index("def _recent_cutoff("))]
        self.assertNotIn("time.mktime", body)
        self.assertNotIn("time.localtime", body)
        self.assertIn("datetime.timedelta", body)


if __name__ == "__main__":
    unittest.main()
