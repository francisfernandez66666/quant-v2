#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""adj_rebill_distributed_gz.py -- §BT-TIEBREAK-DETERMINISM B 组分布式回填 driver。

云端为唯一权威写者：pending 由 proof_ok 派生；按 id 切批并分为 cloud / admin 分片；
admin 分片写 leases.json 并等盒子证明包（由 import_admin_proof_gz.py 校验导入）；
心跳超时或批次过期后自动接管回云端 pending，盒子关机不影响最终完成。
"""
import argparse
import json
import os
import sqlite3
import subprocess
import sys
import threading
import time
from datetime import datetime, timedelta, timezone

HERE = os.path.dirname(os.path.abspath(__file__))
REPO_ROOT = os.path.abspath(os.path.join(HERE, "..", "..", ".."))
for _p in (os.path.join(REPO_ROOT, "scripts"), "/opt/quant/scripts", "/var/lib/quant-trading-v2/scripts"):
    if _p not in sys.path and os.path.isdir(_p):
        sys.path.insert(0, _p)
import adj_rebill_common as common  # noqa: E402

DATA_DIR = os.environ.get("QUANT_DATA_DIR", "/var/lib/quant-trading-v2")
DB = os.path.join(DATA_DIR, "trading.db")
REPORT_DIR = os.path.join(DATA_DIR, "reports", "adj-rebill-20261228")
RESEARCH_BIN = os.environ.get("ADJ_RESEARCH_BIN", "/opt/quant/research")
BATCH = os.environ.get("QUANT_RERUN_BATCH_ID", common.BATCH_DEFAULT)
BATCH_SIZE = 20
HEARTBEAT_SEC = 120
TTL = 600
BATCH_DEADLINE = 1800
assert TTL >= 4 * HEARTBEAT_SEC, "lease TTL must be >= 4x heartbeat"
NIGHTLY_ELIGIBLE_REF = "internal/scheduler/scheduler.go:585 NightlyEligible"
CNTIME_NOW_REF = "cntime.Now()"
BEIJING = timezone(timedelta(hours=8))
START = os.environ.get("ADJ_REBILL_START", "20230801")


def log(msg):
    ts = datetime.now(BEIJING).strftime("%Y-%m-%d %H:%M:%S")
    print("[%s] %s" % (ts, msg), flush=True)


def now_ts():
    return time.time()


def now_cst():
    """Fixed UTC+8 wall clock; mirrors Go cntime.Now() without host TZ."""
    return datetime.now(BEIJING)


def today_compact():
    return now_cst().strftime("%Y%m%d")


def is_trading_day(db_path, day8):
    try:
        d = sqlite3.connect("file:%s?mode=ro" % db_path, uri=True, timeout=30)
        try:
            r = d.execute("select is_open from trade_cal where cal_date=? limit 1", (day8,)).fetchone()
            return bool(r and int(r[0] or 0) == 1)
        finally:
            d.close()
    except Exception:
        return False


def nightly_eligible(now, db_path):
    """Python mirror of Go NightlyEligible: block trading-day premarket/trading window."""
    if not is_trading_day(db_path, now.strftime("%Y%m%d")):
        return True
    hm = now.hour * 100 + now.minute
    if 830 <= hm < 915:
        return False
    if 915 <= hm < 1500:
        return False
    return True


def atomic_json(path, obj):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    tmp = path + ".tmp-%d" % os.getpid()
    with open(tmp, "w") as f:
        json.dump(obj, f, ensure_ascii=False, indent=2)
        f.flush()
        os.fsync(f.fileno())
    os.replace(tmp, path)


def load_leases(path):
    try:
        with open(path) as f:
            doc = json.load(f)
        if isinstance(doc, dict) and isinstance(doc.get("leases"), list):
            return doc
    except Exception:
        pass
    return {"batch_id": BATCH, "leases": []}


def make_leases(pending_ids, batch_size=BATCH_SIZE, now=None):
    ts = float(now if now is not None else now_ts())
    leases = []
    for bi in range(0, len(pending_ids), batch_size):
        chunk = list(pending_ids[bi:bi + batch_size])
        cloud_ids = [cid for i, cid in enumerate(chunk) if i % 2 == 0]
        admin_ids = [cid for i, cid in enumerate(chunk) if i % 2 == 1]
        leases.append({
            "batch_index": bi // batch_size,
            "cloud_ids": cloud_ids,
            "admin_ids": admin_ids,
            "claimed_at": ts,
            "heartbeat_at": ts,
            "owner": "admin" if admin_ids else "cloud",
            "status": "active" if admin_ids else "cloud_only",
        })
    return {"batch_id": BATCH, "updated_at": ts, "leases": leases}


def active_admin_ids(leases_doc):
    out = []
    for lz in leases_doc.get("leases", []):
        if lz.get("status") == "active":
            out.extend(int(x) for x in (lz.get("admin_ids") or []))
    return out


def expire_and_takeover(leases_doc, now=None):
    """Return admin ids whose lease heartbeat expired or batch missed deadline."""
    ts = float(now if now is not None else now_ts())
    taken = []
    for lz in leases_doc.get("leases", []):
        if lz.get("status") != "active":
            continue
        hb = float(lz.get("heartbeat_at") or lz.get("claimed_at") or 0)
        claimed = float(lz.get("claimed_at") or 0)
        if ts - hb > TTL or ts - claimed > BATCH_DEADLINE:
            lz["status"] = "expired"
            lz["taken_over_at"] = ts
            ids = [int(x) for x in (lz.get("admin_ids") or [])]
            taken.extend(ids)
            log("TAKEOVER batch=%s admin_ids=%s" % (lz.get("batch_index"), ",".join(map(str, ids))))
    return taken


class LeaseHeartbeat(threading.Thread):
    """Independent thread updating heartbeat_at without waiting for a candidate."""

    def __init__(self, leases_path, interval=HEARTBEAT_SEC, now_fn=now_ts):
        super().__init__(daemon=True)
        self.leases_path = leases_path
        self.interval = interval
        self.now_fn = now_fn
        self.stop_ev = threading.Event()

    def beat_once(self):
        doc = load_leases(self.leases_path)
        ts = float(self.now_fn())
        changed = False
        for lz in doc.get("leases", []):
            if lz.get("status") == "active":
                lz["heartbeat_at"] = ts
                changed = True
        if changed:
            doc["updated_at"] = ts
            atomic_json(self.leases_path, doc)

    def run(self):
        while not self.stop_ev.is_set():
            self.beat_once()
            self.stop_ev.wait(self.interval)

    def stop(self):
        self.stop_ev.set()


def pending_ids(db_path, dv, tag, audit_id, batch=BATCH):
    d = common.ro_db(db_path)
    try:
        rows = d.execute(
            "select id from research_candidates where kind='factor' "
            "and status in ('applied','rejected') order by id asc").fetchall()
    finally:
        d.close()
    out = []
    for r in rows:
        cid = int(r["id"])
        if common.proof_ok(db_path, cid, dv, tag, audit_id, batch) != "":
            out.append(cid)
    return out


def run_backtest(cid, db_path, batch=BATCH):
    env = dict(os.environ)
    env["QUANT_DATA_DIR"] = DATA_DIR
    env["QUANT_RERUN_BATCH_ID"] = batch
    env["GOMEMLIMIT"] = env.get("REBILL_GOMEMLIMIT", "3200MiB")
    env["GOGC"] = env.get("REBILL_GOGC", "150")
    cmd = [RESEARCH_BIN, "--db", db_path, "backtest", "--start", START,
           "--id", str(cid), "--rerun-batch", batch]
    log("CLOUD_BACKTEST cid=%d" % cid)
    p = subprocess.run(cmd, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    return p.returncode


def scan_admin_proofs(admin_dir, db_path, ctx, leases_doc, importer):
    if not os.path.isdir(admin_dir):
        return 0
    imported = 0
    for name in sorted(os.listdir(admin_dir)):
        if not name.endswith(".json"):
            continue
        path = os.path.join(admin_dir, name)
        try:
            with open(path) as f:
                doc = json.load(f)
        except Exception:
            log("PROOF_UNREADABLE path=%s" % path)
            continue
        ok, why = importer.import_proof(db_path, doc, ctx, leases_doc)
        if ok:
            imported += 1
            log("PROOF_IMPORTED cid=%s path=%s" % (doc.get("candidate_id"), name))
        else:
            log("PROOF_REJECTED cid=%s why=%s" % (doc.get("candidate_id"), why))
    return imported


def write_status(status, **extra):
    obj = {"status": status, "batch": BATCH, "updated_at": now_cst().isoformat(),
           "nightly_eligible_ref": NIGHTLY_ELIGIBLE_REF}
    obj.update(extra)
    atomic_json(os.path.join(REPORT_DIR, "STATUS.json"), obj)
    return obj


def main(argv=None):
    global BATCH, REPORT_DIR, BATCH_SIZE
    ap = argparse.ArgumentParser()
    ap.add_argument("--db", default=DB)
    ap.add_argument("--report-dir", default=REPORT_DIR)
    ap.add_argument("--batch", default=BATCH)
    ap.add_argument("--dry-run", action="store_true")
    ap.add_argument("--once", action="store_true")
    ap.add_argument("--batch-size", type=int, default=BATCH_SIZE)
    ap.add_argument("--no-admin-shard", action="store_true")
    args = ap.parse_args(argv)
    BATCH, REPORT_DIR, BATCH_SIZE = args.batch, args.report_dir, args.batch_size
    os.makedirs(REPORT_DIR, exist_ok=True)
    leases_path = os.path.join(REPORT_DIR, "leases.json")
    admin_dir = os.path.join(REPORT_DIR, "admin_batches")
    importer_path = os.path.join(REPO_ROOT, "scripts")
    if importer_path not in sys.path:
        sys.path.insert(0, importer_path)
    import import_admin_proof_gz as importer  # local import to keep test import light

    while True:
        dv, tag, audit_id = common.current_basis(args.db)
        ctx = {"dv": dv, "tag": tag, "audit_run_id": audit_id, "batch_id": BATCH,
               "rule_fp": os.environ.get("ADJ_RULE_FP", ""),
               "build_commit": os.environ.get("QUANT_BUILD_COMMIT", "")}
        leases_doc = load_leases(leases_path)
        taken = expire_and_takeover(leases_doc, now_ts())
        if taken:
            atomic_json(leases_path, leases_doc)
        pending = pending_ids(args.db, dv, tag, audit_id, BATCH)
        if taken:
            pending = sorted(set(pending) | set(taken))
        if args.dry_run:
            log("DRY_RUN pending=%d lease_ref=%s" % (len(pending), NIGHTLY_ELIGIBLE_REF))
            return 0
        if not pending:
            write_status("completed", failed=0, pending=0, dv=dv, tag=tag)
            log("COMPLETED pending=0")
            return 0
        now = now_cst()
        eligible = nightly_eligible(now, args.db)
        if not leases_doc.get("leases"):
            leases_doc = make_leases(pending, BATCH_SIZE)
            atomic_json(leases_path, leases_doc)
        scan_admin_proofs(admin_dir, args.db, ctx, leases_doc, importer)
        pending = pending_ids(args.db, dv, tag, audit_id, BATCH)
        if not pending:
            write_status("completed", failed=0, pending=0, dv=dv, tag=tag)
            return 0
        # cloud shard: always available; when outside nightly window only cloud runs.
        if not eligible:
            log("NOT_NIGHTLY_ELIGIBLE now=%s ref=%s (admin shard not dispatched)" %
                (now.strftime("%Y%m%d %H:%M"), NIGHTLY_ELIGIBLE_REF))
        cloud_ids = []
        for lz in leases_doc.get("leases", []):
            if not eligible and lz.get("admin_ids"):
                pass
            cloud_ids.extend(int(x) for x in (lz.get("cloud_ids") or []))
        cloud_ids = [c for c in cloud_ids if c in pending]
        if not cloud_ids:
            cloud_ids = pending
        failed = 0
        done = 0
        for cid in cloud_ids:
            if common.proof_ok(args.db, cid, dv, tag, audit_id, BATCH) == "":
                done += 1
                continue
            rc = run_backtest(cid, args.db, BATCH)
            if rc != 0:
                failed += 1
            done += 1
            write_status("in_progress", failed=failed, done=done, pending=len(pending),
                         dv=dv, tag=tag, lease_ttl=TTL, heartbeat_sec=HEARTBEAT_SEC)
        scan_admin_proofs(admin_dir, args.db, ctx, leases_doc, importer)
        pending = pending_ids(args.db, dv, tag, audit_id, BATCH)
        expire_and_takeover(leases_doc, now_ts())
        if not pending:
            write_status("completed", failed=0, pending=0, dv=dv, tag=tag)
            return 0
        if args.once:
            write_status("in_progress", failed=failed, pending=len(pending), dv=dv, tag=tag)
            return 0 if failed == 0 else 1
        time.sleep(30)


if __name__ == "__main__":
    sys.exit(main())
