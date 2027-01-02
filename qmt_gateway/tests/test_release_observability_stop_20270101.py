# test_release_observability_stop_20270101.py -- WQ5 / §494。
# 中文注释：载体凭证 origin 白名单、跨域重定向拒绝、停服腿回读失败中止。
import os
import sys
import unittest
from unittest.mock import MagicMock, patch

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
REPO = os.path.dirname(GW_DIR)
sys.path.insert(0, GW_DIR)

import carrier_updater as cu  # noqa: E402


class CarrierBearerOriginTest(unittest.TestCase):
    def test_origin_and_whitelist(self):
        self.assertEqual(cu._url_origin("https://quant-trading.top/api/qmt/carrier/manifest?x=1"),
                         "https://quant-trading.top:443")
        self.assertEqual(cu._url_origin("http://127.0.0.1:8081/a"), "http://127.0.0.1:8081")
        self.assertEqual(cu._url_origin("file:///etc/passwd"), "")
        allowed = cu._allowed_bearer_origins("https://quant-trading.top", "https://cdn.example.com:443")
        self.assertIn("https://quant-trading.top:443", allowed)
        self.assertIn("https://cdn.example.com:443", allowed)
        self.assertEqual(len(allowed), 2)

    def test_bearer_attached_only_for_allowed_origin(self):
        allowed = cu._allowed_bearer_origins("https://quant-trading.top")
        seen = []

        class _Resp(object):
            status = 200

            def __enter__(self):
                return self

            def __exit__(self, *a):
                return False

            def read(self):
                return b"{}"

        opener = MagicMock()
        opener.open.side_effect = lambda req, timeout: (seen.append(dict(req.header_items())), _Resp())[1]
        with patch("urllib.request.build_opener", return_value=opener):
            cu._urllib_transport("GET", "https://quant-trading.top/api/qmt/carrier/manifest",
                                 "secret-token", None, allowed)
            cu._urllib_transport("GET", "https://evil.example/artifact.py",
                                 "secret-token", None, allowed)
        self.assertIn("Authorization", seen[0])
        self.assertEqual(seen[0]["Authorization"], "Bearer secret-token")
        self.assertNotIn("Authorization", seen[1])

    def test_cross_origin_redirect_denied(self):
        import urllib.error
        allowed = cu._allowed_bearer_origins("https://quant-trading.top")
        with patch("urllib.request.build_opener") as build:
            opener = build.return_value
            opener.open.side_effect = urllib.error.URLError("carrier_redirect_cross_origin_denied")
            with self.assertRaises(urllib.error.URLError):
                cu._urllib_transport("GET", "https://quant-trading.top/manifest", "tok", None, allowed)

    def test_artifact_download_never_sends_account_bearer(self):
        import tempfile
        u = object.__new__(cu.CarrierUpdater)
        seen = []

        def fake_request(method, url, body=None, with_token=True):
            seen.append((method, url, with_token))
            return 200, b"artifact-bytes"

        u._request = fake_request
        u.temp_dir = tempfile.mkdtemp(prefix="carrier-artifact-")
        u._log = lambda *a: None
        u.now_fn = lambda: 1
        path, why = u._stage_from_url("https://quant-trading.top/artifact.py")
        self.assertEqual(why, "")
        self.assertEqual(seen, [("GET", "https://quant-trading.top/artifact.py", False)])


class StopLegVerificationTest(unittest.TestCase):
    def test_disable_readback_and_identity_checks(self):
        src = open(os.path.join(REPO, "deploy", "qmt-friend", "stop_leg.ps1"), encoding="utf-8").read()
        # 2027-01-02 盒端真机演练实测：schtasks LIST 文本在 zh-CN 机器是「已禁用」，
        # 按英文 "Disabled" 匹配文本会把已成功的禁用误读成 unverified 而 ABORT。
        # 回读必须用 Get-ScheduledTask 的 State 枚举（locale 无关）。
        self.assertIn("(Get-ScheduledTask -TaskName $t -ErrorAction Stop).State", src)
        self.assertIn('$state -ne "Disabled"', src)
        self.assertNotIn("schtasks /Query /TN $t /FO LIST /V", src)
        self.assertNotIn('$query -notmatch "Disabled"', src)
        self.assertIn('Fail-StopLeg "task_disable_unverified:$t"', src)
        self.assertIn('Fail-StopLeg "process_enum_unknown"', src)
        self.assertIn('Fail-StopLeg "listener_identity_unknown"', src)
        self.assertIn('Fail-StopLeg "listener_still_gateway"', src)
        # 回读失败发生在清队列之前：队列/钥匙不动。
        self.assertLess(src.index("Fail-StopLeg \"task_disable_unverified"), src.index("& $PythonExe $ops stop-cmd"))
        self.assertLess(src.index("Fail-StopLeg \"listener_still_gateway\""), src.index("& $PythonExe $ops stop-cmd"))


if __name__ == "__main__":
    unittest.main()
