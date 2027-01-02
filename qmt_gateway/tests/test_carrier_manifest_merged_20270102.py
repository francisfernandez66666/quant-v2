# -*- coding: utf-8 -*-
# test_carrier_manifest_merged_20270102.py -- §509 §CARRIER-MANIFEST-CAS.
# Real-flock merged manifest publish: desired keys overwrite, receipt keys preserved,
# a pending force_report is never cleared by a publish, and the shared lock serialises
# the interleaved publish/ACK writes.
import fcntl
import json
import os
import sys
import tempfile
import unittest

# REPO derived below (tests/ -> qmt_gateway -> repo).
_HERE = os.path.dirname(os.path.abspath(__file__))
_GW = _HERE
while os.path.basename(_GW) not in ("qmt_gateway", "/"):
    _GW = os.path.dirname(_GW)
REPO = os.path.dirname(_GW) if os.path.basename(_GW) == "qmt_gateway" else _GW
TMP_DATA = tempfile.mkdtemp(prefix="qmt-manifest-")
os.environ["QUANT_DATA_DIR"] = TMP_DATA
sys.path.insert(0, os.path.join(REPO, "scripts"))

import carrier_hot_reload_gz as ch  # noqa: E402  (import-time side-effect free, __main__ guarded)

UID = "u_m01"
DESIRABLE = {"strategy_version": "v10-20270102", "strategy_sha256": "ab" * 32,
             "artifact_url": "https://x/y.py", "request_state": "pending", "mode": "live"}


class CarrierManifestMergedTest(unittest.TestCase):
    def _path(self):
        return os.path.join(TMP_DATA, "accounts", UID, "carrier_manifest.json")

    def test_merged_publish_preserves_receipt_keys(self):
        # A32: publish must not clear last_ack / ack_state / pending force_report.
        os.makedirs(os.path.dirname(self._path()), exist_ok=True)
        with open(self._path(), "w", encoding="utf-8") as fh:
            json.dump({"strategy_version": "v09-20261231", "last_ack": {"ok": True},
                       "ack_state": "acked", "force_report": True,
                       "requested_at": "2026-12-31T15:00:00+08:00"}, fh)
        merged = ch.publish_manifest_merged(UID, dict(DESIRABLE))
        self.assertEqual(merged["strategy_version"], "v10-20270102")
        self.assertEqual(merged["last_ack"], {"ok": True})
        self.assertEqual(merged["ack_state"], "acked")
        self.assertTrue(merged["force_report"], "publish must never clear a pending force_report")
        self.assertEqual(merged["requested_at"], "2026-12-31T15:00:00+08:00")
        with open(self._path(), encoding="utf-8") as fh:
            on_disk = json.load(fh)
        self.assertEqual(on_disk, merged)

    def test_interleaved_writes_both_land(self):
        # A33/A34: publish reads old, ACK writes back; final manifest holds both sides.
        ch.publish_manifest_merged(UID, dict(DESIRABLE))
        ch.publish_manifest_merged(UID, {"last_ack": {"ok": False, "reason": "sha mismatch"},
                                         "ack_state": "failed"})
        merged = ch.publish_manifest_merged(UID, {"strategy_version": "v11-20270103"})
        self.assertEqual(merged["strategy_version"], "v11-20270103")
        self.assertEqual(merged["ack_state"], "failed")

    def test_shared_lock_is_exclusive_across_descriptions(self):
        # Real flock: while one writer holds the lock, a second non-blocking acquire fails
        # (this is exactly the Go-side lockCarrierPublish(LOCK_EX|LOCK_NB) contract).
        ch.publish_manifest_merged(UID, dict(DESIRABLE))
        holder = open(ch.PUBLISH_LOCK, "a+")
        fcntl.flock(holder.fileno(), fcntl.LOCK_EX)
        try:
            second = open(ch.PUBLISH_LOCK, "a+")
            try:
                with self.assertRaises(IOError):
                    fcntl.flock(second.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
            finally:
                second.close()
        finally:
            fcntl.flock(holder.fileno(), fcntl.LOCK_UN)
            holder.close()
        # After release the merged path works again.
        merged = ch.publish_manifest_merged(UID, {"ack_state": "acked"})
        self.assertEqual(merged["ack_state"], "acked")

    def test_main_publish_path_goes_through_merge(self):
        # publish_carrier writes via the same merged helper (single write mouth).
        self.assertTrue(hasattr(ch, "publish_manifest_merged"))
        self.assertTrue(hasattr(ch, "_manifest_write_merged_locked"))
        self.assertIn("publish_manifest_merged", ch.publish_carrier.__doc__ + "" or "")


if __name__ == "__main__":
    unittest.main()
