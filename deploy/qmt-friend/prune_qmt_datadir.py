#!/usr/bin/env python3
# prune_qmt_datadir.py - daily rolling retention prune for QMT local DAT caches.
#
# Why: QMT datadir keeps years of 5m/1d history and extra files. Both the admin
# and facai QMT sandboxes read local datadir only, so each datadir is pruned
# independently with the same record-count retention (oldest records at the
# front of each .DAT file are dropped; the 8-byte header + last N records stay).
#
# DAT format (verified on both boxes):
#   8-byte header + N * 64-byte records, records ordered ascending by time.
#   Record offset 0 is a uint32 epoch timestamp; file size determines count.
#
# Retention (record counts, per file, evaluated every daily run):
#   SH/SZ/BJ 86400 (1d) : 120 records (~120 trading days; strategy needs ~80)
#   SH/SZ    300   (5m) : 1440 records (~30 trading days; strategy needs ~22)
#   SH/SZ    60    (1m) : 7680 records (~32 trading days; strategy needs ~30)
#   Finance / SH\0 / SZ\0 : removed (not read by the active box strategy)
#
# The script also keeps the admin QMT auto-supplement solution start dates just
# inside the retained window, so QMT does not immediately re-download dropped
# history.  Run with --apply in the nightly maintenance window (QMT stopped);
# without --apply it only reports what would be trimmed/deleted.
#
# Anchors (ASCII):
#   DATA_PRUNE_RESULT=DRYRUN ...
#   DATA_PRUNE_RESULT=OK ...
#   DATA_PRUNE_RESULT=ABORT reason=...
from __future__ import annotations

import argparse
import json
import os
import shutil
import subprocess
import sys
import time
from datetime import datetime, timedelta, timezone

CN = timezone(timedelta(hours=8))
HEADER = 8
REC = 64

# U+4E1C U+839E U+8BC1 U+5238 Q M T U+5B9E U+76D8 U+4EA4 U+6613 U+7AEF
QMT_DIR = "".join(
    chr(c) for c in (
        0x4E1C, 0x839E, 0x8BC1, 0x5238, 0x51, 0x4D, 0x54,
        0x5B9E, 0x76D8, 0x4EA4, 0x6613, 0x7AEF,
    )
)
ADMIN_ROOT = os.path.join("D:\\", QMT_DIR, "datadir")
FACAI_ROOT = "D:\\facai-datadir"
ADMIN_SOLUTION = os.path.join("D:\\", QMT_DIR, "config", "advancedSupplementSolution.txt")
ADMIN_TIMEDL = os.path.join("D:\\", QMT_DIR, "config", "advancedSupplementSolutionTimeDownload.txt")

TRIMS = (
    (("SH", "86400"), 120),
    (("SZ", "86400"), 120),
    (("BJ", "86400"), 120),
    (("SH", "300"), 1440),
    (("SZ", "300"), 1440),
    (("SH", "60"), 7680),
    (("SZ", "60"), 7680),
)
PURGES = (
    ("Finance",),
    ("SH", "0"),
    ("SZ", "0"),
)


def now_bj() -> datetime:
    return datetime.now(CN)


def fmt_ts(epoch: int) -> str:
    try:
        return datetime.fromtimestamp(epoch, CN).strftime("%Y-%m-%d %H:%M:%S")
    except Exception:
        return "?"


class Logger:
    def __init__(self, path: str | None, apply: bool) -> None:
        self.path = path
        self.apply = apply
        self.fh = None
        if path:
            parent = os.path.dirname(path)
            if parent:
                os.makedirs(parent, exist_ok=True)
            self.fh = open(path, "a", encoding="utf-8")

    def __call__(self, msg: str) -> None:
        line = "%s %s" % (now_bj().strftime("%Y-%m-%d %H:%M:%S"), msg)
        print(line, flush=True)
        if self.fh is not None:
            self.fh.write(line + "\n")
            self.fh.flush()

    def close(self) -> None:
        if self.fh is not None:
            self.fh.close()
            self.fh = None


def dir_bytes(path: str) -> tuple[int, int]:
    files = 0
    total = 0
    for dp, _dns, fns in os.walk(path):
        for fn in fns:
            try:
                st = os.stat(os.path.join(dp, fn))
                files += 1
                total += st.st_size
            except OSError:
                pass
    return files, total


def prune_file(path: str, limit: int, apply: bool) -> tuple[int, int, str | None]:
    """Return (records_dropped, bytes_freed, error_or_None)."""
    try:
        st = os.stat(path)
    except OSError as exc:
        return 0, 0, str(exc)
    size = st.st_size
    if size < HEADER + REC:
        return 0, 0, None
    if (size - HEADER) % REC != 0:
        return 0, 0, "bad_size=%d" % size
    records = (size - HEADER) // REC
    if records <= limit:
        return 0, 0, None
    drop = records - limit
    freed = drop * REC
    if not apply:
        return drop, freed, None
    try:
        with open(path, "rb") as f:
            header = f.read(HEADER)
            if len(header) != HEADER:
                return 0, 0, "short_header"
            f.seek(HEADER + drop * REC)
            tail = f.read(limit * REC)
        if len(tail) != limit * REC:
            return 0, 0, "short_tail=%d" % len(tail)
        tmp = path + ".prune.tmp"
        with open(tmp, "wb") as g:
            g.write(header)
            g.write(tail)
            g.flush()
            os.fsync(g.fileno())
        try:
            os.utime(tmp, ns=(st.st_atime_ns, st.st_mtime_ns))
        except OSError:
            pass
        os.replace(tmp, path)
        return drop, freed, None
    except OSError as exc:
        try:
            if os.path.exists(path + ".prune.tmp"):
                os.remove(path + ".prune.tmp")
        except OSError:
            pass
        return 0, 0, str(exc)


def list_qmt_pids() -> list[int]:
    try:
        out = subprocess.check_output(
            ["tasklist", "/FI", "IMAGENAME eq XtItClient.exe", "/FO", "CSV", "/NH"],
            stderr=subprocess.DEVNULL,
        )
    except Exception:
        return []
    try:
        text = out.decode("mbcs", "replace")
    except Exception:
        text = out.decode("latin-1", "replace")
    pids: list[int] = []
    for line in text.splitlines():
        line = line.strip().strip('"')
        if not line or "XtItClient" not in line:
            continue
        parts = [p.strip('"') for p in line.split('","')]
        if len(parts) >= 2 and parts[1].isdigit():
            pids.append(int(parts[1]))
    return pids


def running_qmt_roles() -> list[str]:
    """Return subset of ['admin','facai'] whose QMT executable is running."""
    try:
        out = subprocess.check_output(
            [
                "powershell", "-NoProfile", "-Command",
                "(Get-Process -Name XtItClient -ErrorAction SilentlyContinue | ForEach-Object { $_.Path })",
            ],
            stderr=subprocess.DEVNULL,
        )
    except Exception:
        return []
    roles: list[str] = []
    try:
        text = out.decode("mbcs", "replace")
    except Exception:
        text = out.decode("latin-1", "replace")
    for line in text.splitlines():
        p = line.strip()
        if not p:
            continue
        up = p.upper()
        if "D:\\" in up and QMT_DIR.upper() in up and "admin" not in roles:
            roles.append("admin")
        elif "C:\\" in up and QMT_DIR.upper() in up and "facai" not in roles:
            roles.append("facai")
    return roles


def stop_qmt(log: Logger) -> bool:
    pids = list_qmt_pids()
    if not pids:
        log("DATA_PRUNE_QMT action=stop already_stopped pids=0")
        return True
    log("DATA_PRUNE_QMT action=stop start pids=%s" % ",".join(str(p) for p in pids))
    subprocess.call(
        ["taskkill", "/F", "/IM", "XtItClient.exe", "/T"],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    for _ in range(15):
        time.sleep(1)
        if not list_qmt_pids():
            log("DATA_PRUNE_QMT action=stop done pids=0")
            return True
    left = list_qmt_pids()
    log("DATA_PRUNE_QMT action=stop_failed pids=%s" % ",".join(str(p) for p in left))
    return False


def start_qmt(log: Logger, roles: list[str]) -> None:
    mapping = {"admin": "QMTF-Client-Start", "facai": "QMTFF-Client-Start"}
    for role in ("admin", "facai"):
        if role not in roles:
            continue
        tn = mapping[role]
        try:
            rc = subprocess.call(
                ["schtasks", "/Run", "/TN", tn],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
            log("DATA_PRUNE_QMT action=start role=%s task=%s rc=%d" % (role, tn, rc))
        except Exception as exc:
            log("DATA_PRUNE_QMT action=start role=%s task=%s error=%s" % (role, tn, exc))


def midnight_ms(day) -> int:
    return int(datetime(day.year, day.month, day.day, tzinfo=CN).timestamp() * 1000)


def update_solution(path: str, log: Logger, apply: bool) -> None:
    if not os.path.isfile(path):
        log("DATA_PRUNE_SOLUTION skipped=missing path=%s" % path)
        return
    today = now_bj().date()
    daily_start = midnight_ms(today - timedelta(days=150))
    five_start = midnight_ms(today - timedelta(days=35))
    end_ms = midnight_ms(today + timedelta(days=1))
    with open(path, "rb") as f:
        raw = f.read()
    try:
        text = raw.decode("utf-8-sig")
    except Exception:
        text = raw.decode("gbk", "replace")
    lines = [ln for ln in text.splitlines() if ln.strip()]
    out_lines = []
    changed = 0
    sol_has_both: dict[str, bool] = {}
    for ln in lines:
        try:
            obj = json.loads(ln)
        except Exception as exc:
            log("DATA_PRUNE_SOLUTION parse_error=%s" % exc)
            return
        has_daily = False
        has_five = False
        for d in obj.get("datas", []) or []:
            dt = d.get("datatype")
            period = d.get("period")
            if dt != 0:
                continue
            if period == 86400000:
                new_start = daily_start
                has_daily = True
            elif period == 300000:
                new_start = five_start
                has_five = True
            else:
                continue
            if d.get("starttime") != new_start or d.get("endtime") != end_ms:
                d["starttime"] = new_start
                d["endtime"] = end_ms
                changed += 1
        sol_has_both[str(obj.get("name", ""))] = bool(has_daily and has_five)
        out_lines.append(json.dumps(obj, ensure_ascii=False))
    if not apply:
        log("DATA_PRUNE_SOLUTION would_change=%d path=%s" % (changed, path))
        return
    if changed > 0:
        tmp = path + ".prune.tmp"
        with open(tmp, "w", encoding="utf-8", newline="\n") as f:
            f.write("\n".join(out_lines) + "\n")
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, path)
    log(
        "DATA_PRUNE_SOLUTION changed=%d daily_start=%s five_start=%s end=%s path=%s"
        % (
            changed,
            fmt_ts(daily_start // 1000),
            fmt_ts(five_start // 1000),
            fmt_ts(end_ms // 1000),
            path,
        )
    )
    # Ensure the selected auto-download solution carries both 5m and 1d K-line
    # items.  If the selected one lacks 5m (strategy needs 5m for VWAP curves),
    # fall back to the first solution that has both and log the switch.
    if not os.path.isfile(ADMIN_TIMEDL):
        log("DATA_PRUNE_TIMEDL skipped=missing path=%s" % ADMIN_TIMEDL)
        return
    try:
        with open(ADMIN_TIMEDL, "rb") as f:
            td_raw = f.read()
        td = json.loads(td_raw.decode("utf-8-sig"))
        cur_name = str(td.get("solutionName", ""))
        if not sol_has_both.get(cur_name, False):
            candidates = [n for n, ok in sol_has_both.items() if ok]
            if candidates:
                td["solutionName"] = candidates[0]
                tmp2 = ADMIN_TIMEDL + ".prune.tmp"
                with open(tmp2, "w", encoding="utf-8", newline="\n") as f:
                    f.write(json.dumps(td, ensure_ascii=False) + "\n")
                    f.flush()
                    os.fsync(f.fileno())
                os.replace(tmp2, ADMIN_TIMEDL)
                log(
                    "DATA_PRUNE_TIMEDL switched_from=%s to=%s reason=missing_5m_or_1d"
                    % (cur_name, candidates[0])
                )
            else:
                log("DATA_PRUNE_TIMEDL warning=no_solution_with_5m_and_1d")
        else:
            log("DATA_PRUNE_TIMEDL selected=%s ok=1" % cur_name)
    except Exception as exc:
        log("DATA_PRUNE_TIMEDL error=%s" % exc)


def run(root_name: str, root: str, apply: bool, log: Logger) -> tuple[int, int, int]:
    freed_bytes = 0
    dropped_recs = 0
    errors = 0
    if not os.path.isdir(root):
        log("DATA_PRUNE_ROOT name=%s status=missing root=%s" % (root_name, root))
        return 0, 0, 1
    for parts, limit in TRIMS:
        d = os.path.join(root, *parts)
        rel = "/".join(parts)
        if not os.path.isdir(d):
            log("DATA_PRUNE_DIR name=%s rel=%s status=absent" % (root_name, rel))
            continue
        files = 0
        trimmed = 0
        dir_freed = 0
        dir_drop = 0
        dir_err = 0
        try:
            names = list(os.scandir(d))
        except OSError as exc:
            log("DATA_PRUNE_DIR name=%s rel=%s status=scan_error err=%s" % (root_name, rel, exc))
            errors += 1
            continue
        for ent in names:
            if not ent.name.upper().endswith(".DAT"):
                continue
            if not ent.is_file():
                continue
            files += 1
            drop, freed, err = prune_file(ent.path, limit, apply)
            if err is not None:
                dir_err += 1
                if dir_err <= 5:
                    log("DATA_PRUNE_FILE_ERR name=%s rel=%s file=%s err=%s" % (root_name, rel, ent.name, err))
                continue
            if drop > 0:
                trimmed += 1
                dir_drop += drop
                dir_freed += freed
        freed_bytes += dir_freed
        dropped_recs += dir_drop
        errors += dir_err
        log(
            "DATA_PRUNE_DIR name=%s rel=%s files=%d limit=%d trimmed=%d dropped_recs=%d freed_mb=%.1f errors=%d mode=%s"
            % (
                root_name, rel, files, limit, trimmed, dir_drop,
                dir_freed / (1024.0 * 1024.0), dir_err,
                "apply" if apply else "dryrun",
            )
        )
    for parts in PURGES:
        d = os.path.join(root, *parts)
        rel = "/".join(parts)
        if not os.path.exists(d):
            continue
        files, total = dir_bytes(d)
        if not apply:
            log(
                "DATA_PRUNE_PURGE name=%s rel=%s files=%d mb=%.1f mode=dryrun"
                % (root_name, rel, files, total / (1024.0 * 1024.0))
            )
            freed_bytes += total
            continue
        try:
            if os.path.isdir(d) and not os.path.islink(d):
                shutil.rmtree(d)
            else:
                os.remove(d)
            log(
                "DATA_PRUNE_PURGE name=%s rel=%s files=%d mb=%.1f action=removed"
                % (root_name, rel, files, total / (1024.0 * 1024.0))
            )
            freed_bytes += total
        except Exception as exc:
            errors += 1
            log("DATA_PRUNE_PURGE name=%s rel=%s action=failed err=%s" % (root_name, rel, exc))
    return freed_bytes, dropped_recs, errors


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--apply", action="store_true", help="really trim/purge solution and datadirs")
    ap.add_argument("--log", default=r"C:\qmt\logs\data_prune.log")
    ap.add_argument("--no-start", action="store_true", help="do not restart QMT after apply")
    ap.add_argument("--only", default="", help="comma list: admin,facai")
    args = ap.parse_args()

    log = Logger(args.log, args.apply)
    try:
        log(
            "DATA_PRUNE_START mode=%s admin=%s facai=%s"
            % ("apply" if args.apply else "dryrun", ADMIN_ROOT, FACAI_ROOT)
        )
        only = [s.strip().lower() for s in args.only.split(",") if s.strip()]
        do_admin = (not only) or ("admin" in only)
        do_facai = (not only) or ("facai" in only)
        roots = []
        if do_admin:
            roots.append(("admin", ADMIN_ROOT))
        if do_facai:
            roots.append(("facai", FACAI_ROOT))
        for _name, root in roots:
            if not os.path.isdir(root):
                log("DATA_PRUNE_RESULT=ABORT reason=root_missing root=%s" % root)
                return 2

        had_roles = running_qmt_roles() if args.apply else []
        if args.apply:
            log("DATA_PRUNE_QMT action=running roles=%s" % (",".join(had_roles) or "none"))
            if not stop_qmt(log):
                log("DATA_PRUNE_RESULT=ABORT reason=qmt_still_running")
                return 3

        total_freed = 0
        total_recs = 0
        total_err = 0
        try:
            for name, root in roots:
                freed, recs, err = run(name, root, args.apply, log)
                total_freed += freed
                total_recs += recs
                total_err += err
                log(
                    "DATA_PRUNE_ROOT_DONE name=%s freed_gb=%.2f dropped_recs=%d errors=%d"
                    % (name, freed / (1024.0 ** 3), recs, err)
                )
            if do_admin:
                try:
                    update_solution(ADMIN_SOLUTION, log, args.apply)
                except Exception as exc:
                    total_err += 1
                    log("DATA_PRUNE_SOLUTION action=failed err=%s" % exc)
        finally:
            if args.apply and had_roles and not args.no_start:
                start_qmt(log, had_roles)

        if total_err:
            log(
                "DATA_PRUNE_RESULT=%s mode=%s freed_gb=%.2f dropped_recs=%d errors=%d"
                % ("PARTIAL" if args.apply else "DRYRUN", "apply" if args.apply else "dryrun",
                   total_freed / (1024.0 ** 3), total_recs, total_err)
            )
            return 1
        log(
            "DATA_PRUNE_RESULT=%s mode=%s freed_gb=%.2f dropped_recs=%d errors=0"
            % ("OK" if args.apply else "DRYRUN", "apply" if args.apply else "dryrun",
               total_freed / (1024.0 ** 3), total_recs)
        )
        return 0
    finally:
        log.close()


if __name__ == "__main__":
    sys.exit(main())
