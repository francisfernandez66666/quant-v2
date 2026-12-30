#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Admin 盒端数据覆盖看门狗；仅观测/重算/邮件告警，不操作 QMT GUI。

运行在广州服务器，读取 admin 盒子已经上报到 trading.db 的日线/分钟线缺口。
数据下载仍由用户在 admin QMT「行情」功能自行发起；本脚本绝不模拟鼠标/键盘，
也不调用券商交易接口。达到共享 pregen 质量闸后，常规 carrier hotreload 会发布新参数。

判读锚点：BOX_DATA_WATCHDOG / BOX_DATA_ACTION / BOX_DATA_NOTIFY
自检：python3 scripts/box_daily_k_watchdog_gz.py --selftest
"""
import argparse
import datetime
import fcntl
import json
import os
import sqlite3
import subprocess
import sys
import tempfile
import time
import urllib.request

CST = datetime.timezone(datetime.timedelta(hours=8))
DATA_DIR = os.environ.get("QUANT_DATA_DIR", "/var/lib/quant-trading-v2")
BUILD_DIR = os.environ.get("CARRIER_BUILD_DIR", "/opt/quant/carrier_build")
DB_PATH = os.environ.get("HOTRELOAD_DB", os.path.join(DATA_DIR, "trading.db"))
LIVE_DB = os.environ.get("LIVE_DB", os.path.join(DATA_DIR, "live.db"))
SHARED_PATH = os.environ.get("BOX_DATA_SHARED_PATH", os.path.join(DATA_DIR, "carrier_shared", "carrier_shared.json"))
STATUS_PATH = os.environ.get("BOX_DATA_STATUS_PATH", os.path.join(BUILD_DIR, "qmt_gateway", "precalc_status.json"))
STATE_PATH = os.environ.get("BOX_DATA_STATE_PATH", os.path.join(DATA_DIR, "box_data_watchdog_state.json"))
ALERT_URL = os.environ.get("BOX_DATA_NOTIFY_AM_URL", "http://127.0.0.1:9093/api/v2/alerts")
PREGEN = os.path.join(BUILD_DIR, "scripts", "pregen_carrier_factors_gz.py")
DAILY_NEED_BIN = os.environ.get("EXPORT_DAILY_BARS_NEED_BIN", "/opt/quant/export_daily_bars_need")
MINUTE_NEED_BIN = os.environ.get("EXPORT_MINUTE_BARS_NEED_BIN", "/opt/quant/export_minute_bars_need")
PREGEN_MIN_INTERVAL = max(60, int(os.environ.get("BOX_DATA_PREGEN_INTERVAL_SEC", "600")))
PREGEN_TIMEOUT = max(60, int(os.environ.get("BOX_DATA_PREGEN_TIMEOUT_SEC", "900")))
NEED_TIMEOUT = max(10, int(os.environ.get("BOX_DATA_NEED_TIMEOUT_SEC", "60")))
MIN_COVERAGE = max(1, min(100, int(os.environ.get("BOX_DATA_MIN_COVERAGE", "50"))))
MILESTONES = tuple(sorted(set(int(x) for x in os.environ.get("BOX_DATA_MILESTONES", "25,50,75").split(",") if x.strip().isdigit() and 0 < int(x) < 100)))
STALL_SEC = max(0, int(os.environ.get("BOX_DATA_STALL_SEC", "1800")))
ALERT_PREFIX = "QuantBoxData"


def now_bj(ts=None):
    return datetime.datetime.fromtimestamp(ts or time.time(), CST)


def today_bj(ts=None):
    return now_bj(ts).strftime("%Y%m%d")


def read_json(path):
    try:
        with open(path, "r", encoding="utf-8") as fh:
            doc = json.load(fh)
        return doc if isinstance(doc, dict) else {}
    except (OSError, ValueError):
        return {}


def write_json(path, doc):
    os.makedirs(os.path.dirname(path) or ".", exist_ok=True)
    tmp = "%s.tmp.%d" % (path, os.getpid())
    with open(tmp, "w", encoding="utf-8") as fh:
        json.dump(doc, fh, ensure_ascii=False, indent=1, sort_keys=True)
    os.replace(tmp, path)


def is_trading_day(day):
    try:
        conn = sqlite3.connect("file:%s?mode=ro" % DB_PATH, uri=True, timeout=4)
        try:
            row = conn.execute("SELECT is_open FROM trade_cal WHERE cal_date=?", (day,)).fetchone()
        finally:
            conn.close()
        return True if row is None else int(row[0]) == 1
    except (sqlite3.Error, OSError, TypeError, ValueError):
        # Calendar gaps fail open: at worst an extra read-only check, never a missed day.
        return True


def need_counts(doc):
    """Count missing (code, day) pairs in an exporter-generated need document."""
    items = doc.get("items") if isinstance(doc, dict) else None
    pairs = set()
    if not isinstance(items, list):
        return 0
    for item in items:
        if not isinstance(item, dict):
            continue
        code = str(item.get("code") or "").strip().upper()
        days = item.get("days")
        if not code or not isinstance(days, list):
            continue
        for raw in days:
            day = str(raw or "").strip()[:8]
            if len(day) == 8 and day.isdigit():
                pairs.add((code, day))
    return len(pairs)


def export_need(binary, day, tag):
    """Refresh a read-only missing-data request list; never contacts QMT or clicks UI."""
    if not os.path.isfile(binary):
        return {}, "binary_absent"
    try:
        with tempfile.TemporaryDirectory(prefix="box_data_need_") as td:
            out = os.path.join(td, tag + ".json")
            argv = [binary, "--db", DB_PATH, "--holdings-db", LIVE_DB,
                    "--day", day, "--pool", "shared", "--shared", SHARED_PATH,
                    "--out", out]
            proc = subprocess.run(argv, cwd=BUILD_DIR, capture_output=True,
                                  text=True, timeout=NEED_TIMEOUT)
            if proc.returncode != 0:
                return {}, "export_rc_%d" % proc.returncode
            doc = read_json(out)
            if not isinstance(doc, dict) or str(doc.get("day") or "") != day:
                return {}, "export_day_mismatch"
            return doc, ""
    except Exception as exc:  # noqa: BLE001 - observation must not block the timer
        return {}, "export_%s" % type(exc).__name__


def metrics(day):
    daily_doc, daily_err = export_need(DAILY_NEED_BIN, day, "daily")
    minute_doc, minute_err = export_need(MINUTE_NEED_BIN, day, "minute")
    # On missing exporter only, fall back to the last shared document if it is same-day.
    if daily_err or minute_err:
        shared = read_json(SHARED_PATH)
        params = shared.get("params") if isinstance(shared.get("params"), dict) else {}
        if daily_err:
            candidate = params.get("daily_bars_need") or {}
            if str(candidate.get("day") or "") == day:
                daily_doc, daily_err = candidate, ""
        if minute_err:
            candidate = params.get("minute_bars_need") or {}
            if str(candidate.get("day") or "") == day:
                minute_doc, minute_err = candidate, ""
    daily_total = need_counts(daily_doc)
    minute_total = need_counts(minute_doc)
    st = read_json(STATUS_PATH)
    status_today = str(st.get("day") or "") == str(day)
    precalc_cov = int(st.get("coverage") or 0) if status_today else 0
    precalc_reason = str(st.get("reason") or "status_missing_or_stale") if not status_today else str(st.get("reason") or "")
    return {
        "day": day,
        "daily_need_pairs": daily_total,
        "daily_need_valid": not daily_err,
        "daily_need_error": daily_err,
        "minute_need_pairs": minute_total,
        "minute_need_valid": not minute_err,
        "minute_need_error": minute_err,
        "precalc_coverage": precalc_cov,
        "precalc_reason": precalc_reason,
        "precalc_bar_ok": int(st.get("bar_ok") or 0) if status_today else 0,
        "precalc_codes": int(st.get("codes") or 0) if status_today else 0,
        # QMT financial files stay on the Windows box; this project has no upload receipt for them.
        "finance_qmt": "not_uploaded_to_cloud",
    }


def pct_done(total, missing):
    if total <= 0:
        return 100
    return max(0, min(100, int((total - min(total, max(0, missing))) * 100 / total)))


def alert_payload(alertname, severity, summary, description, day, ts):
    now = datetime.datetime.fromtimestamp(ts, datetime.timezone.utc)
    return [{
        "labels": {"alertname": alertname, "severity": severity,
                   "instance": "quant-gz", "day": str(day)},
        "annotations": {"summary": summary, "description": description},
        "startsAt": now.strftime("%Y-%m-%dT%H:%M:%SZ"),
        "endsAt": (now + datetime.timedelta(minutes=5)).strftime("%Y-%m-%dT%H:%M:%SZ"),
    }]


def notify(name, severity, summary, description, day, ts):
    payload = alert_payload(name, severity, summary, description, day, ts)
    req = urllib.request.Request(ALERT_URL, data=json.dumps(payload, ensure_ascii=False).encode("utf-8"),
                                 method="POST", headers={"Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=8) as resp:
            return resp.status == 200
    except Exception as exc:  # alert delivery must not block data recovery
        print("BOX_DATA_NOTIFY error=%s" % type(exc).__name__)
        return False


def load_state(day, ts):
    st = read_json(STATE_PATH)
    if st.get("day") != day:
        return {"day": day, "daily_baseline": 0, "minute_baseline": 0,
                "daily_coverage_last": -1, "minute_coverage_last": -1,
                "precalc_coverage_last": -1, "last_progress_at": ts,
                "last_pregen_at": 0, "milestones_sent": [],
                "complete_sent": False, "stalled_sent": False}
    return st


def metric_text(m, st):
    d_base = int(st.get("daily_baseline") or 0)
    m_base = int(st.get("minute_baseline") or 0)
    d_pct = pct_done(d_base, m["daily_need_pairs"]) if m["daily_need_valid"] else -1
    m_pct = pct_done(m_base, m["minute_need_pairs"]) if m["minute_need_valid"] else -1
    d_txt = "unknown" if d_pct < 0 else "%d%%" % d_pct
    m_txt = "unknown" if m_pct < 0 else "%d%%" % m_pct
    d_done = max(0, d_base - m["daily_need_pairs"]) if m["daily_need_valid"] else 0
    m_done = max(0, m_base - m["minute_need_pairs"]) if m["minute_need_valid"] else 0
    return ("日线缺口进度 %s（已补 %d/%d code-day，状态=%s）；"
            "5分钟线缺口进度 %s（已补 %d/%d code-day，状态=%s）；"
            "Pregen 有效标的覆盖 %d%%（%d/%d，reason=%s）；"
            "QMT 财务原始数据未通过本系统上行，当前不可观测。"
            % (d_txt, d_done, d_base, m["daily_need_error"] or "ok",
               m_txt, m_done, m_base, m["minute_need_error"] or "ok",
               m["precalc_coverage"], m["precalc_bar_ok"], m["precalc_codes"],
               m["precalc_reason"] or "ok"))


def run_once(ts=None, dry_run=False, runner=None, sender=None):
    ts = time.time() if ts is None else float(ts)
    day = today_bj(ts)
    if now_bj(ts).hour * 100 + now_bj(ts).minute < 1535:
        print("BOX_DATA_WATCHDOG skip=before_after_close day=%s" % day)
        return {"skip": True}
    if not is_trading_day(day):
        print("BOX_DATA_WATCHDOG skip=not_trading_day day=%s" % day)
        return {"skip": True}
    st = load_state(day, ts)
    m = metrics(day)
    if m["daily_need_valid"]:
        st["daily_baseline"] = max(int(st.get("daily_baseline") or 0), m["daily_need_pairs"])
    if m["minute_need_valid"]:
        st["minute_baseline"] = max(int(st.get("minute_baseline") or 0), m["minute_need_pairs"])
    d_pct = pct_done(st["daily_baseline"], m["daily_need_pairs"]) if m["daily_need_valid"] else -1
    m_pct = pct_done(st["minute_baseline"], m["minute_need_pairs"]) if m["minute_need_valid"] else -1
    progress = (d_pct, m_pct, m["precalc_coverage"])
    prev = (int(st.get("daily_coverage_last", -1)),
            int(st.get("minute_coverage_last", -1)),
            int(st.get("precalc_coverage_last", -1)))
    if progress != prev:
        st["last_progress_at"] = ts
        st["stalled_sent"] = False
    st["daily_coverage_last"], st["minute_coverage_last"], st["precalc_coverage_last"] = progress

    actions = []
    # Recompute from already uploaded box_daily_bars only. Never launch UI automation or
    # trigger a QMT download. Standard carrier hotreload owns parameter publication.
    needs_pregen = (m["precalc_coverage"] < MIN_COVERAGE or bool(m["precalc_reason"]))
    if (not dry_run and needs_pregen and ts - float(st.get("last_pregen_at") or 0) >= PREGEN_MIN_INTERVAL):
        busy = subprocess.run(["systemctl", "is-active", "--quiet", "quant-carrier-hotreload.service"],
                              capture_output=True, timeout=5).returncode == 0
        if not busy:
            st["last_pregen_at"] = ts
            try:
                proc = (runner or subprocess.run)([sys.executable, PREGEN, "--all-accounts"],
                    cwd=BUILD_DIR, capture_output=True, text=True, timeout=PREGEN_TIMEOUT)
                actions.append("pregen_rc=%s" % proc.returncode)
                m = metrics(day)
            except Exception as exc:
                actions.append("pregen_error=%s" % type(exc).__name__)
        else:
            actions.append("pregen_deferred=hotreload_busy")

    # Pregen may update the quality status within this run; refresh the displayed progress.
    if actions and any(x.startswith("pregen_rc=") for x in actions):
        if m["daily_need_valid"]:
            st["daily_baseline"] = max(int(st.get("daily_baseline") or 0), m["daily_need_pairs"])
        if m["minute_need_valid"]:
            st["minute_baseline"] = max(int(st.get("minute_baseline") or 0), m["minute_need_pairs"])
        d_pct = pct_done(st["daily_baseline"], m["daily_need_pairs"]) if m["daily_need_valid"] else -1
        m_pct = pct_done(st["minute_baseline"], m["minute_need_pairs"]) if m["minute_need_valid"] else -1
        progress = (d_pct, m_pct, m["precalc_coverage"])
        if progress != prev:
            st["last_progress_at"] = ts
            st["stalled_sent"] = False
        st["daily_coverage_last"], st["minute_coverage_last"], st["precalc_coverage_last"] = progress

    text = metric_text(m, st)
    send = sender or notify
    sent = []
    if not dry_run:
        for mark in MILESTONES:
            key = "precalc_%d" % mark
            if m["precalc_coverage"] >= mark and key not in st.get("milestones_sent", []):
                alert = "%sProgress%d_%s" % (ALERT_PREFIX, mark, day)
                ok = send(alert, "warning", "admin 盒端数据补齐进度达到 %d%%" % mark,
                          "交易日 %s。%s。动作=%s。" % (day, text, ";".join(actions) or "none"), day, ts)
                if ok:
                    st.setdefault("milestones_sent", []).append(key)
                    sent.append(key)
                print("BOX_DATA_NOTIFY milestone=%d ok=%s" % (mark, ok))
        complete = (m["daily_need_valid"] and m["minute_need_valid"]
                    and m["precalc_coverage"] >= MIN_COVERAGE and not m["precalc_reason"]
                    and m["daily_need_pairs"] == 0 and m["minute_need_pairs"] == 0)
        if complete and not st.get("complete_sent"):
            ok = send("%sComplete_%s" % (ALERT_PREFIX, day), "critical",
                      "admin 盒端日线/分钟线补齐完成",
                      "交易日 %s。%s。QMT 财务原始下载尚无上行观测契约，未计入完成判定。"
                      "载体参数发布由常规 hotreload 完成。" % (day, text), day, ts)
            if ok:
                st["complete_sent"] = True
                sent.append("complete")
            print("BOX_DATA_NOTIFY complete ok=%s" % ok)
        stalled = (not complete and STALL_SEC > 0 and not st.get("stalled_sent")
                   and ts - float(st.get("last_progress_at") or ts) >= STALL_SEC)
        if stalled:
            ok = send("%sStalled_%s" % (ALERT_PREFIX, day), "warning",
                      "admin 盒端数据补齐停滞",
                      "交易日 %s，%d 分钟无进展。%s。请检查 QMT 行情下载及盒端上行。"
                      % (day, int((ts - st["last_progress_at"]) / 60), text), day, ts)
            if ok:
                st["stalled_sent"] = True
                sent.append("stalled")
            print("BOX_DATA_NOTIFY stalled ok=%s" % ok)
        try:
            write_json(STATE_PATH, st)
        except OSError as exc:
            print("BOX_DATA_WATCHDOG state_write_fail=%s" % type(exc).__name__)
    d_label = "unknown" if d_pct < 0 else "%d%%" % d_pct
    m_label = "unknown" if m_pct < 0 else "%d%%" % m_pct
    print("BOX_DATA_WATCHDOG day=%s daily=%s minute5m=%s precalc=%d%% need_daily=%d need_minute=%d "
          "finance_qmt=not_uploaded actions=%s notified=%s dry_run=%s"
          % (day, d_label, m_label, m["precalc_coverage"], m["daily_need_pairs"],
             m["minute_need_pairs"], ";".join(actions) or "none", ",".join(sent) or "-", dry_run))
    return {"day": day, "metrics": m, "progress": progress, "actions": actions, "notified": sent}


def selftest():
    assert pct_done(100, 75) == 25
    assert pct_done(100, 0) == 100
    assert pct_done(0, 0) == 100
    doc = {"items": [{"code": "000001.SZ", "days": ["20261230", "20261229", "bad"]}]}
    count = need_counts(doc)
    assert count == 2
    p = alert_payload("QuantBoxDataProgress25_20261230", "warning", "summary", "body", "20261230", 1798614000)
    assert p[0]["labels"]["day"] == "20261230" and p[0]["annotations"]["summary"] == "summary"
    print("BOX_DATA_WATCHDOG_SELFTEST_OK")
    return 0


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--selftest", action="store_true")
    ap.add_argument("--dry-run", action="store_true")
    args = ap.parse_args()
    if args.selftest:
        return selftest()
    lock_path = STATE_PATH + ".lock"
    os.makedirs(os.path.dirname(lock_path) or ".", exist_ok=True)
    with open(lock_path, "w") as lock:
        try:
            fcntl.flock(lock.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError:
            print("BOX_DATA_WATCHDOG skip=already_running")
            return 0
        try:
            run_once(dry_run=args.dry_run)
            return 0
        except Exception as exc:
            print("BOX_DATA_WATCHDOG error=%s" % type(exc).__name__)
            return 1


if __name__ == "__main__":
    sys.exit(main())
