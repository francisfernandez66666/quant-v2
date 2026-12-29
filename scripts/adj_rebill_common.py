# -*- coding: utf-8 -*-
"""adj_rebill_common.py -- §ADJ-REBILL 公共判据（唯一真源）。

proof_ok 的 9 条判据、B4 证明字段校验与 reason 计数解析都在这里；
云端 driver（adj_rebill_distributed_gz.py）与导入器（import_admin_proof_gz.py）
共同 import 本模块，不得各自手写第二份实现。
"""
import sqlite3

BATCH_DEFAULT = "adj-rebill-20261228-fc249dea"


def reason_counter_nonzero(reason, key):
    idx = (reason or "").find(key)
    if idx < 0:
        return False
    rest = (reason or "")[idx + len(key):]
    i = 0
    while i < len(rest) and rest[i].isdigit():
        i += 1
    if i == 0:
        return False
    return int(rest[:i]) != 0


def reason_event_count(reason):
    """Parse the B4 event count from reason (`B4事件=<n>`); -1 when absent."""
    key = "B4事件="
    s = reason or ""
    idx = s.find(key)
    if idx < 0:
        return -1
    rest = s[idx + len(key):]
    i = 0
    while i < len(rest) and rest[i].isdigit():
        i += 1
    if i == 0:
        return -1
    return int(rest[:i])


def proof_checks(adj_basis, b4_data_version, b4_status, b4_bad_adj_stocks,
                 b4_skipped_events_bad_adj, rerun_batch_id, reason,
                 tag, dv, batch, audit_ok):
    """Return first failing reason or empty string.

    This is the single source for the 9 B4 proof criteria shared by
    research_candidates rows and admin candidate_proof objects.
    """
    checks = [
        (adj_basis == tag, "adj_basis_mismatch"),
        (b4_data_version == dv, "data_version_mismatch"),
        (bool(audit_ok), "audit_run_id_invalid"),
        (b4_status == "ok", "b4_status_not_ok"),
        (int(b4_bad_adj_stocks or 0) == 0, "bad_adj_stocks_nonzero"),
        (int(b4_skipped_events_bad_adj or 0) == 0, "skipped_events_bad_adj_nonzero"),
        (rerun_batch_id == batch, "batch_mismatch"),
        (not reason_counter_nonzero(reason or "", "反推坏复权股="), "reason_bad_adj_nonzero"),
        (not reason_counter_nonzero(reason or "", "反推未验证行="), "reason_unverified_nonzero"),
    ]
    for ok, why in checks:
        if not ok:
            return why
    return ""


def ro_db(db_path):
    d = sqlite3.connect("file:%s?mode=ro" % db_path, uri=True, timeout=30)
    d.row_factory = sqlite3.Row
    return d


def current_basis(db_path):
    d = ro_db(db_path)
    try:
        r = d.execute("select version, events_hash from data_versions where scope='ths_adj_factor'").fetchone()
        if not r:
            raise RuntimeError("data_versions missing ths_adj_factor")
        dv = r["version"]
        tag = "hfq-forward-fill-2:dv=%s:ev=%s" % (dv, r["events_hash"][:8])
        audit = d.execute(
            "select run_id from ths_adj_audit_runs where source='formal' and scope='full' "
            "and verdict='ok' and data_version=? order by finished_at desc, rowid desc limit 1",
            (dv,)).fetchone()
        return dv, tag, (audit["run_id"] if audit else "")
    finally:
        d.close()


def audit_run_valid(d, audit_run_id, dv):
    if not audit_run_id:
        return False
    return d.execute(
        "select 1 from ths_adj_audit_runs where run_id=? and source='formal' and scope='full' "
        "and verdict='ok' and data_version=?",
        (audit_run_id, dv)).fetchone() is not None


def proof_ok(db_path, cid, dv, tag, audit_id, batch=BATCH_DEFAULT):
    """Check candidate B4 proof row in DB; returns '' when fresh else reason."""
    d = ro_db(db_path)
    try:
        r = d.execute("select * from research_candidates where id=?", (cid,)).fetchone()
        if not r:
            return "candidate_missing"
        keys = r.keys()
        cand_audit = (r["b4_audit_run_id"] if "b4_audit_run_id" in keys else "") or ""
        audit_ok = audit_run_valid(d, cand_audit, dv)
        return proof_checks(
            r["adj_basis"] if "adj_basis" in keys else "",
            r["b4_data_version"] if "b4_data_version" in keys else "",
            r["b4_status"] if "b4_status" in keys else "",
            r["b4_bad_adj_stocks"] if "b4_bad_adj_stocks" in keys else 0,
            r["b4_skipped_events_bad_adj"] if "b4_skipped_events_bad_adj" in keys else 0,
            r["rerun_batch_id"] if "rerun_batch_id" in keys else "",
            r["reason"] if "reason" in keys else "",
            tag, dv, batch, audit_ok)
    finally:
        d.close()


def candidate_proof_ok(cp, dv, tag, batch, audit_ok=True):
    return proof_checks(
        (cp or {}).get("adj_basis") or "",
        (cp or {}).get("b4_data_version") or "",
        (cp or {}).get("b4_status") or "",
        (cp or {}).get("b4_bad_adj_stocks") or 0,
        (cp or {}).get("b4_skipped_events_bad_adj") or 0,
        (cp or {}).get("rerun_batch_id") or "",
        (cp or {}).get("reason") or "",
        tag, dv, batch, audit_ok)
