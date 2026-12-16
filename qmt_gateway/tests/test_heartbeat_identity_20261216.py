# -*- coding: utf-8 -*-
"""test_heartbeat_identity_20261216.py — §WL-SELFCHECK（2026-12-16）心跳身份五键。

钉住方案 §3.F / §6.1（D3）：
  1. 心跳 reason 含 allow_n/allow_sha/arm_live_sha/params_sha 且与烘参一致；
  2. 读不到参数时 allow_n=-1（不是 0），params_sha=-1；
  3. 心跳读参不污染影子账本的 skip 计数（note_skip=False）。
"""
import json
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import report_uplink as up  # noqa: E402

NOW = 1797386760.0


# 构造最小上行实例：写一份 params 与一份 config.xt.json（只含假令牌，绝不带真实凭据）。
def _make_uplink(tmp, params):
    params_path = os.path.join(tmp, "local_executor_params.json")
    if params is not None:
        with open(params_path, "w", encoding="utf-8") as fh:
            json.dump(params, fh, ensure_ascii=False)
    cfg = os.path.join(tmp, "config.xt.json")
    with open(cfg, "w", encoding="utf-8") as fh:
        json.dump({
            "token": "FAKE-TOKEN-0123456789", "user_id": "u_leg01",
            "report_url": "http://127.0.0.1:1",
            "uplink_export_roots": [os.path.join(tmp, "exports")],
            "uplink_state_dir": tmp,
            "uplink_shadow_mode": "legacy_sqlite",
            "uplink_shadow_db": os.path.join(tmp, "missing_shadow.db"),
            "uplink_params_file": params_path,
        }, fh)
    return up.ReportUplink(cfg, now_fn=lambda: NOW), params_path


class TestHeartbeatIdentity(unittest.TestCase):
    def test_reason_carries_identity_matching_baked_params(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        params = {"params": {
            "signal_codes": {"take_profit": "TP"},
            "enabled_strategies": ["limit_up_pool", "take_profit"],
            "rule_arm": {"take_profit": "live", "dragon_return": "shadow",
                         "factor": "off"},
        }}
        u, params_path = _make_uplink(tmp.name, params)
        hb = u._build_heartbeat()
        reason = hb["reason"]
        # 白名单摘要：sorted() + "|" 连接 + sha256 前 12（与云端 leg_status 同拼法）。
        allow_sha = up._sha12_text("limit_up_pool|take_profit")
        arm_sha = up._sha12_text("take_profit")
        self.assertIn("allow_n=2", reason)
        self.assertIn("allow_sha=%s" % allow_sha, reason)
        self.assertIn("arm_live_n=1", reason)
        self.assertIn("arm_live_sha=%s" % arm_sha, reason)
        self.assertIn("params_sha=%s" % up.file_fingerprint(params_path), reason)

    def test_missing_params_reports_minus_one_not_zero(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        u, _path = _make_uplink(tmp.name, None)
        hb = u._build_heartbeat()
        reason = hb["reason"]
        self.assertIn("allow_n=-1", reason)
        self.assertIn("arm_live_n=-1", reason)
        self.assertIn("params_sha=-1", reason)
        self.assertNotIn("allow_n=0", reason)
        self.assertNotIn("arm_live_n=0", reason)
        # 心跳读不到参数只报 -1，不得污染影子账本的 skip 计数。
        self.assertEqual(u.skips, [])


if __name__ == "__main__":
    unittest.main()
