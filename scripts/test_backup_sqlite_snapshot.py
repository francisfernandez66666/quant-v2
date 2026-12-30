#!/usr/bin/env python3
# test_backup_sqlite_snapshot.py §TQ-BACKUP：快照工具 allowlist/0700/manifest/完整性/恢复锁测试。
import json
import os
import sqlite3
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import backup_sqlite_snapshot as b  # noqa: E402


class BackupSnapshotTests(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp(prefix="qbackup_"))
        self.data = self.tmp / "data"
        self.data.mkdir(mode=0o755)
        self.src = self.data / "trading.db"
        con = sqlite3.connect(self.src)
        con.execute("CREATE TABLE probe (id INTEGER PRIMARY KEY, v TEXT)")
        con.execute("INSERT INTO probe VALUES (1, 'hello')")
        con.commit()
        con.close()

    def test_backup_manifest_integrity_and_permissions(self):
        out = self.tmp / "snaps"
        info = b.backup_snapshot(self.data, "trading.db", out)
        self.assertEqual(info["integrity_check"], "ok")
        self.assertEqual(info["method"], "sqlite3.Connection.backup")
        self.assertEqual(info["db_name"], "trading.db")
        snap = Path(info["snapshot_path"])
        manifest = Path(str(snap.with_suffix("")) + "." + b.MANIFEST_NAME)
        self.assertEqual(info["snapshot_sha256"], b.sha256_file(snap))
        self.assertEqual(info["source_sha256"], b.sha256_file(self.src))
        self.assertTrue(manifest.is_file())
        self.assertEqual(os.stat(out).st_mode & 0o777, 0o700)
        self.assertEqual(os.stat(snap).st_mode & 0o777, 0o600)
        loaded = json.loads(manifest.read_text(encoding="utf-8"))
        self.assertEqual(loaded["snapshot_sha256"], info["snapshot_sha256"])
        con = sqlite3.connect(snap)
        self.assertEqual(con.execute("SELECT v FROM probe WHERE id=1").fetchone()[0], "hello")
        con.close()
        # 恢复需先冻结确认；验真后恢复成功。
        dest = self.tmp / "restored.db"
        with self.assertRaises(ValueError):
            b.restore_snapshot(snap, dest, manifest, False)
        res = b.restore_snapshot(snap, dest, manifest, True)
        self.assertEqual(res["integrity_check"], "ok")
        con = sqlite3.connect(dest)
        self.assertEqual(con.execute("SELECT COUNT(*) FROM probe").fetchone()[0], 1)
        con.close()
        # 篡改快照 ⇒ manifest 校验拒收。
        with snap.open("ab") as f:
            f.write(b"\x00")
        with self.assertRaises(ValueError):
            b.verify_manifest(snap, manifest)

    def test_allowlist_only(self):
        out = self.tmp / "snaps"
        with self.assertRaises(ValueError):
            b.backup_snapshot(self.data, "../etc/passwd", out)
        (self.data / "other.db").write_bytes(b"not a db")
        with self.assertRaises(ValueError):
            b.backup_snapshot(self.data, "other.db", out)
        self.assertFalse(out.exists())


if __name__ == "__main__":
    unittest.main()
