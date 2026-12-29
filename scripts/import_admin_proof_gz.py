#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""import_admin_proof_gz.py -- §BT-TIEBREAK-DETERMINISM B5/B6 云端单写者证明包导入器。

全部校验复用 scripts/adj_rebill_common.py 的 proof_ok 判据；
写入使用 BEGIN IMMEDIATE 单写者事务，提交后再跑一次 proof_ok 复核。
"""
import argparse
import json
import logging
import os
import sqlite3
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
if HERE not in sys.path:
    sys.path.insert(0, HERE)
import adj_rebill_common as common  # noqa: E402

LOG = logging.getLogger("import_admin_proof")


def _log(msg):
    LOG.warning("%s", msg)
    print(msg, flush=True)


def _active_lease_for(leases_doc, cid):
    for lz in (leases_doc or {}).get("leases", []):
        ids = [int(x) for x in (lz.get("admin_ids") or [])]
        if cid in ids:
            return lz
    return None


def validate_proof(doc, ctx, leases_doc, db_path=None, now=None):
    """Return (ok, reason). Rejects tampered, mismatched or late proofs."""
    cid = doc.get("candidate_id")
    try:
        cid = int(cid)
    except Exception:
        return False, "candidate_id_invalid"
    lz = _active_lease_for(leases_doc, cid)
    if lz is None:
        return False, "LATE_PROOF_IGNORED:not_in_active_lease"
    if lz.get("status") not in ("active", "claimed"):
        return False, "LATE_PROOF_IGNORED:lease_not_active"
    if db_path and common.proof_ok(db_path, cid, ctx["dv"], ctx["tag"],
                                   ctx["audit_run_id"], ctx["batch_id"]) == "":
        return False, "LATE_PROOF_IGNORED:already_proof_ok"
    if doc.get("batch_id") != ctx.get("batch_id"):
        return False, "batch_id_mismatch"
    if doc.get("dv") != ctx.get("dv"):
        return False, "dv_mismatch"
    if doc.get("tag") != ctx.get("tag"):
        return False, "tag_mismatch"
    if doc.get("audit_run_id") != ctx.get("audit_run_id"):
        return False, "b4_audit_run_id_mismatch"
    if doc.get("rule_fp") != ctx.get("rule_fp"):
        return False, "rule_fp_mismatch"
    manifest = doc.get("manifest") or {}
    if not ctx.get("build_commit") or manifest.get("commit") != ctx.get("build_commit"):
        return False, "manifest.commit_mismatch"
    cp = doc.get("candidate_proof") or {}
    if cp.get("b4_audit_run_id") not in (None, "", ctx.get("audit_run_id")):
        return False, "candidate_proof_b4_audit_run_id_mismatch"
    audit_ok = bool(ctx.get("audit_run_id"))
    why = common.candidate_proof_ok(cp, ctx["dv"], ctx["tag"], ctx["batch_id"], audit_ok=audit_ok)
    if why:
        return False, "candidate_proof:" + why
    events = doc.get("event_results")
    if not isinstance(events, list) or not events:
        return False, "event_results_missing"
    want_n = common.reason_event_count(cp.get("reason") or "")
    if want_n < 0 or len(events) != want_n:
        return False, "event_results_count_mismatch"
    for ev in events:
        if not isinstance(ev, dict):
            return False, "event_result_invalid"
        if ev.get("adj_basis") != ctx["tag"]:
            return False, "event_adj_basis_mismatch"
        if ev.get("rule_fp") != ctx["rule_fp"]:
            return False, "event_rule_fp_mismatch"
        if not ev.get("event_date") or ev.get("industry") is None or ev.get("result_json") is None:
            return False, "event_result_incomplete"
    return True, ""


def import_proof(db_path, doc, ctx, leases_doc, now=None):
    """Validate then atomically import one proof; returns (ok, reason)."""
    cid = doc.get("candidate_id")
    if db_path and isinstance(cid, int):
        if common.proof_ok(db_path, cid, ctx["dv"], ctx["tag"],
                           ctx["audit_run_id"], ctx["batch_id"]) == "":
            _log("LATE_PROOF_IGNORED candidate_id=%s reason=already_proof_ok" % cid)
            return False, "LATE_PROOF_IGNORED:already_proof_ok"
    ok, why = validate_proof(doc, ctx, leases_doc, db_path=db_path, now=now)
    if not ok:
        if why.startswith("LATE_PROOF_IGNORED"):
            _log("LATE_PROOF_IGNORED candidate_id=%s reason=%s" % (cid, why))
        else:
            _log("PROOF_REJECTED candidate_id=%s reason=%s" % (cid, why))
        return False, why
    cid = int(doc["candidate_id"])
    cp = doc["candidate_proof"]
    conn = sqlite3.connect(db_path, timeout=30, isolation_level=None)
    conn.row_factory = sqlite3.Row
    try:
        conn.execute("BEGIN IMMEDIATE")
        old = conn.execute("select * from research_candidates where id=?", (cid,)).fetchone()
        if not old:
            conn.execute("ROLLBACK")
            return False, "candidate_missing"
        old_row = dict(old)
        conn.execute(
            "update research_candidates set avg_excess=?, reason=?, adj_basis=?, "
            "b4_data_version=?, b4_audit_run_id=?, b4_status=?, b4_bad_adj_stocks=?, "
            "b4_skipped_events_bad_adj=?, b4_horizon=?, b4_completed_at=?, rerun_batch_id=? "
            "where id=?",
            (float(cp.get("avg_excess") or 0.0), cp.get("reason") or "",
             cp.get("adj_basis") or "", cp.get("b4_data_version") or "",
             cp.get("b4_audit_run_id") or ctx.get("audit_run_id") or "",
             cp.get("b4_status") or "", int(cp.get("b4_bad_adj_stocks") or 0),
             int(cp.get("b4_skipped_events_bad_adj") or 0), int(cp.get("b4_horizon") or 0),
             cp.get("b4_completed_at") or time.strftime("%Y-%m-%d %H:%M:%S"),
             cp.get("rerun_batch_id") or ctx["batch_id"], cid))
        for ev in doc["event_results"]:
            conn.execute(
                "insert into backtest_event_results "
                "(candidate_id, event_date, industry, adj_basis, rule_fp, result_json) "
                "values (?,?,?,?,?,?) "
                "on conflict(candidate_id, event_date, industry, adj_basis) do update set "
                "rule_fp=excluded.rule_fp, result_json=excluded.result_json",
                (cid, ev["event_date"], ev["industry"], ev["adj_basis"],
                 ev["rule_fp"], ev["result_json"]))
        conn.execute("COMMIT")
    except Exception as exc:
        try:
            conn.execute("ROLLBACK")
        except Exception:
            pass
        conn.close()
        _log("PROOF_IMPORT_ROLLBACK candidate_id=%s err=%s" % (cid, exc))
        return False, "rollback:" + str(exc)
    conn.close()
    why = common.proof_ok(db_path, cid, ctx["dv"], ctx["tag"],
                          ctx["audit_run_id"], ctx["batch_id"])
    if why:
        # Post-commit verification failed: compensate atomically and rollback cleanly.
        conn = sqlite3.connect(db_path, timeout=30, isolation_level=None)
        try:
            conn.execute("BEGIN IMMEDIATE")
            conn.execute(
                "update research_candidates set avg_excess=?, reason=?, adj_basis=?, "
                "b4_data_version=?, b4_audit_run_id=?, b4_status=?, b4_bad_adj_stocks=?, "
                "b4_skipped_events_bad_adj=?, b4_horizon=?, b4_completed_at=?, rerun_batch_id=? "
                "where id=?",
                (old_row.get("avg_excess"), old_row.get("reason"), old_row.get("adj_basis"),
                 old_row.get("b4_data_version"), old_row.get("b4_audit_run_id"),
                 old_row.get("b4_status"), old_row.get("b4_bad_adj_stocks"),
                 old_row.get("b4_skipped_events_bad_adj"), old_row.get("b4_horizon"),
                 old_row.get("b4_completed_at"), old_row.get("rerun_batch_id"), cid))
            for ev in doc["event_results"]:
                conn.execute(
                    "delete from backtest_event_results where candidate_id=? and event_date=? "
                    "and industry=? and adj_basis=?",
                    (cid, ev["event_date"], ev["industry"], ev["adj_basis"]))
            conn.execute("COMMIT")
        except Exception:
            try:
                conn.execute("ROLLBACK")
            except Exception:
                pass
        conn.close()
        _log("PROOF_POSTCHECK_ROLLBACK candidate_id=%s why=%s" % (cid, why))
        return False, "postcheck:" + why
    return True, ""


def main(argv=None):
    ap = argparse.ArgumentParser()
    ap.add_argument("proof")
    ap.add_argument("--db", default=os.path.join(
        os.environ.get("QUANT_DATA_DIR", "/var/lib/quant-trading-v2"), "trading.db"))
    ap.add_argument("--leases", default="")
    ap.add_argument("--batch", default=os.environ.get("QUANT_RERUN_BATCH_ID", common.BATCH_DEFAULT))
    ap.add_argument("--dv", required=True)
    ap.add_argument("--tag", required=True)
    ap.add_argument("--audit-run-id", required=True)
    ap.add_argument("--rule-fp", required=True)
    ap.add_argument("--build-commit", required=True)
    args = ap.parse_args(argv)
    with open(args.proof) as f:
        doc = json.load(f)
    with open(args.leases) as f:
        leases = json.load(f)
    ctx = {"dv": args.dv, "tag": args.tag, "audit_run_id": args.audit_run_id,
           "batch_id": args.batch, "rule_fp": args.rule_fp, "build_commit": args.build_commit}
    ok, why = import_proof(args.db, doc, ctx, leases)
    print("IMPORT_RESULT ok=%s reason=%s" % (1 if ok else 0, why))
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
