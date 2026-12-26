#!/usr/bin/env python3
"""Intraday D1 refresh for the carrier precalc artifact (NSHAPE-LIVE-D1).

Reads today's d1_scores (Beijing day) and updates ONLY the news_event* keys of
CARRIER_BUILD_DIR/qmt_gateway/local_executor_precalc.json, reusing
pregen_carrier_factors_gz._bake_d1_state so the four-state contract has one owner.
Read-only DB access; atomic replace; failure leaves the artifact untouched and
never blocks the bake.
"""
import datetime
import json
import os
import sqlite3
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import pregen_carrier_factors_gz as _pregen  # noqa: E402

D1_KEYS = ("news_event", "news_event_state", "news_day",
           "news_event_day", "news_negative", "news_propagation")


def beijing_day():
    """Current Beijing day as compact YYYYMMDD (absolute UTC+8, host TZ independent)."""
    return datetime.datetime.now(
        datetime.timezone(datetime.timedelta(hours=8))).strftime("%Y%m%d")


def refresh(build_dir, db_path, day=None):
    """Refresh D1 keys in the precalc artifact; returns changed key count."""
    day8 = str(day or beijing_day())
    path = os.path.join(build_dir, "qmt_gateway", "local_executor_precalc.json")
    with open(path, "r", encoding="utf-8") as fh:
        doc = json.load(fh)
    if str(doc.get("day") or "") != day8:
        print("D1_REFRESH_STALE day=%s want=%s action=keep" % (doc.get("day") or "-", day8))
        return 0
    precalc = doc.get("precalc") or {}
    # _bake_d1_state internally calls _q(), which reads _pregen.LOCAL_DB; pin it
    # to the same DB this refresh reads so tests with temp DBs cannot drift.
    # Also clear the schema cache because _d1_columns() caches by LOCAL_DB.
    prev_db = _pregen.LOCAL_DB
    _pregen.LOCAL_DB = db_path
    try:
        _pregen._D1_SCHEMA_CACHE.pop(db_path, None)
    except AttributeError:
        pass
    # _q() swallows sqlite3.Error and returns None. Left unguarded, one transient
    # DB failure would stamp ALL codes as absent and publish an empty D1 to every
    # box. Strict wrapper makes any read error abort before writing the artifact.
    orig_q = _pregen._q

    def _strict_q(sql, args):
        rows = orig_q(sql, args)
        if rows is None:
            raise RuntimeError("d1_read_failed")
        return rows

    _pregen._q = _strict_q
    try:
        conn = sqlite3.connect("file:%s?mode=ro" % db_path, uri=True, timeout=5)
        try:
            conn.execute("SELECT 1 FROM d1_scores LIMIT 1").fetchone()
        finally:
            conn.close()
        changed = 0
        counts = {k: 0 for k in ("positive", "neutral", "negative", "pending", "absent")}
        for code6, item in precalc.items():
            if not isinstance(item, dict):
                continue
            old = tuple(item.get(k) for k in D1_KEYS)
            for k in D1_KEYS:
                item.pop(k, None)
            _pregen._bake_d1_state(item, code6, day8)
            new = tuple(item.get(k) for k in D1_KEYS)
            st = str(item.get("news_event_state") or "absent")
            counts[st] = counts.get(st, 0) + 1
            if old != new:
                changed += 1
    finally:
        _pregen._q = orig_q
        _pregen.LOCAL_DB = prev_db
    tmp = path + ".d1.tmp"
    try:
        with open(tmp, "w", encoding="utf-8") as fh:
            json.dump(doc, fh, ensure_ascii=True, separators=(",", ":"))
        os.replace(tmp, path)
    finally:
        if os.path.exists(tmp):
            os.unlink(tmp)
    print("D1_REFRESH day=%s codes=%d changed=%d %s" % (
        day8, len(precalc), changed,
        " ".join("%s=%d" % (k, counts[k]) for k in sorted(counts))))
    return changed


def main():
    """Entrypoint: never fail the hot-reload service (fail-safe, keep old artifact)."""
    build_dir = os.environ.get("CARRIER_BUILD_DIR", "/opt/quant/carrier_build")
    db = os.environ.get("PREGEN_LOCAL_DB",
                        os.path.join(os.environ.get("QUANT_DATA_DIR", "/var/lib/quant-trading-v2"),
                                     "trading.db"))
    try:
        refresh(build_dir, db)
    except Exception as exc:  # noqa: BLE001 - fail-safe: never block the bake
        print("D1_REFRESH_FAIL %s action=keep_runtime" % repr(exc)[:160])
    return 0


if __name__ == "__main__":
    sys.exit(main())
