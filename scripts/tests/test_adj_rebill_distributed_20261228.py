# -*- coding: utf-8 -*-
"""test_adj_rebill_distributed_20261228.py -- §459 B3/B5/B6 unit tests."""
import importlib.util
import json
import os
import sqlite3
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPTS = os.path.dirname(HERE)
REPO = os.path.dirname(SCRIPTS)
DRIVER = os.path.join(REPO, "deploy", "gz-ubuntu", "scripts", "adj_rebill_distributed_gz.py")
IMPORTER = os.path.join(SCRIPTS, "import_admin_proof_gz.py")
if SCRIPTS not in sys.path:
    sys.path.insert(0, SCRIPTS)
import adj_rebill_common as common  # noqa: E402


def _load(path, name):
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def _make_db(path):
    d = sqlite3.connect(path)
    d.executescript("""
    CREATE TABLE ths_adj_audit_runs (
      run_id TEXT, source TEXT, scope TEXT, verdict TEXT, data_version TEXT,
      finished_at TEXT);
    CREATE TABLE research_candidates (
      id INTEGER PRIMARY KEY, kind TEXT, status TEXT, avg_excess REAL DEFAULT 0,
      reason TEXT DEFAULT '', adj_basis TEXT DEFAULT '', b4_data_version TEXT DEFAULT '',
      b4_audit_run_id TEXT DEFAULT '', b4_status TEXT DEFAULT '',
      b4_bad_adj_stocks INTEGER DEFAULT 0, b4_skipped_events_bad_adj INTEGER DEFAULT 0,
      b4_horizon INTEGER DEFAULT 0, b4_completed_at TEXT DEFAULT '',
      rerun_batch_id TEXT DEFAULT '');
    CREATE TABLE backtest_event_results (
      candidate_id INTEGER, event_date TEXT, industry TEXT, adj_basis TEXT,
      rule_fp TEXT, result_json TEXT,
      PRIMARY KEY (candidate_id, event_date, industry, adj_basis));
    """)
    d.execute("INSERT INTO ths_adj_audit_runs VALUES (?,?,?,?,?,?)",
              ("audit-1", "formal", "full", "ok", "dv-1", "2026-12-28 21:59:59"))
    d.execute("INSERT INTO research_candidates (id, kind, status) VALUES (105, 'factor', 'applied')")
    d.execute("INSERT INTO research_candidates (id, kind, status) VALUES (106, 'factor', 'rejected')")
    d.commit()
    d.close()


def _valid_doc(cid=105):
    return {
        "candidate_id": cid,
        "batch_id": "batch-x",
        "dv": "dv-1",
        "tag": "hfq-forward-fill-2:dv=dv-1:ev=40a26d4a",
        "audit_run_id": "audit-1",
        "rule_fp": "fp-1",
        "candidate_proof": {
            "avg_excess": 0.01,
            "reason": "B4事件=1 反推坏复权股=0 反推未验证行=0",
            "adj_basis": "hfq-forward-fill-2:dv=dv-1:ev=40a26d4a",
            "b4_data_version": "dv-1",
            "b4_audit_run_id": "audit-1",
            "b4_status": "ok",
            "b4_bad_adj_stocks": 0,
            "b4_skipped_events_bad_adj": 0,
            "b4_horizon": 5,
            "rerun_batch_id": "batch-x",
        },
        "event_results": [{
            "event_date": "20261218", "industry": "I65",
            "adj_basis": "hfq-forward-fill-2:dv=dv-1:ev=40a26d4a",
            "rule_fp": "fp-1", "result_json": "{}",
        }],
        "manifest": {"commit": "abc123"},
    }


class AdjRebillDistributedTest(unittest.TestCase):
    def setUp(self):
        self.driver = _load(DRIVER, "adj_rebill_driver_under_test")
        self.importer = _load(IMPORTER, "adj_rebill_importer_under_test")
        self.ctx = {"dv": "dv-1", "tag": "hfq-forward-fill-2:dv=dv-1:ev=40a26d4a",
                    "audit_run_id": "audit-1", "batch_id": "batch-x",
                    "rule_fp": "fp-1", "build_commit": "abc123"}

    def test_lease_takeover(self):
        doc = {"batch_id": "batch-x", "leases": [{
            "batch_index": 0, "admin_ids": [105, 107], "cloud_ids": [101],
            "claimed_at": 100.0, "heartbeat_at": 100.0, "status": "active"}]}
        taken = self.driver.expire_and_takeover(doc, now=100.0 + self.driver.TTL + 1)
        self.assertEqual(taken, [105, 107])
        self.assertEqual(doc["leases"][0]["status"], "expired")
        doc2 = {"batch_id": "batch-x", "leases": [{
            "batch_index": 0, "admin_ids": [105], "cloud_ids": [101],
            "claimed_at": 100.0, "heartbeat_at": 100.0, "status": "active"}]}
        self.assertEqual(self.driver.expire_and_takeover(doc2, now=150.0), [])
        self.assertGreaterEqual(self.driver.TTL, 4 * self.driver.HEARTBEAT_SEC)

    def test_import_rejects_tampered_and_late_proof(self):
        td = tempfile.mkdtemp(prefix="adjrebill_")
        db = os.path.join(td, "trading.db")
        _make_db(db)
        leases = {"batch_id": "batch-x", "leases": [{
            "batch_index": 0, "admin_ids": [105], "cloud_ids": [],
            "claimed_at": 100.0, "heartbeat_at": 100.0, "status": "active"}]}
        doc = _valid_doc(105)
        doc["candidate_proof"]["b4_audit_run_id"] = "tampered"
        doc["audit_run_id"] = "audit-1"
        # Tamper audit id inside candidate_proof -> fail and DB unchanged.
        ok, why = self.importer.import_proof(db, doc, self.ctx, leases)
        self.assertFalse(ok)
        d = sqlite3.connect(db)
        r = d.execute("select b4_status, adj_basis from research_candidates where id=105").fetchone()
        self.assertEqual(r, ("", ""))
        self.assertEqual(d.execute("select count(*) from backtest_event_results").fetchone()[0], 0)
        d.close()
        # Expired lease -> LATE_PROOF_IGNORED.
        leases["leases"][0]["status"] = "expired"
        ok, why = self.importer.import_proof(db, _valid_doc(105), self.ctx, leases)
        self.assertFalse(ok)
        self.assertIn("LATE_PROOF_IGNORED", why)
        # Candidate not in admin_ids -> LATE.
        leases["leases"][0]["status"] = "active"
        doc = _valid_doc(106)
        ok, why = self.importer.import_proof(db, doc, self.ctx, leases)
        self.assertFalse(ok)
        self.assertIn("LATE_PROOF_IGNORED", why)

    def test_import_single_writer_transaction(self):
        td = tempfile.mkdtemp(prefix="adjrebill_")
        db = os.path.join(td, "trading.db")
        _make_db(db)
        leases = {"batch_id": "batch-x", "leases": [{
            "batch_index": 0, "admin_ids": [105], "cloud_ids": [],
            "claimed_at": 100.0, "heartbeat_at": 100.0, "status": "active"}]}
        doc = _valid_doc(105)
        ok, why = self.importer.import_proof(db, doc, self.ctx, leases)
        self.assertTrue(ok, why)
        d = sqlite3.connect(db)
        r = d.execute("select b4_status, b4_data_version, b4_audit_run_id, adj_basis, "
                      "rerun_batch_id from research_candidates where id=105").fetchone()
        self.assertEqual(r, ("ok", "dv-1", "audit-1", self.ctx["tag"], "batch-x"))
        n = d.execute("select count(*) from backtest_event_results where candidate_id=105 "
                      "and adj_basis=?", (self.ctx["tag"],)).fetchone()[0]
        self.assertEqual(n, 1)
        d.close()
        # Second import (already proof_ok) must be rejected as late duplicate.
        ok, why = self.importer.import_proof(db, doc, self.ctx, leases)
        self.assertFalse(ok)
        self.assertIn("LATE_PROOF_IGNORED", why)


if __name__ == "__main__":
    unittest.main()
