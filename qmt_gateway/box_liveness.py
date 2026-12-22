# -*- coding: utf-8 -*-
"""qmt_gateway.box_liveness -- box-local liveness probes shared by uplink and gateway.

FACAI-BOX-SIGNALS (2026-12-18): client_process_state() and strategy_log_snapshot()
were extracted from report_uplink.py so gateway /health can report
strategy_connected without duplicating the tasklist/log-location rules.
Pure ASCII; standard library only.
"""
import os
import subprocess
import sys

DEFAULT_CLIENT_PROCESS = "XtItClient.exe"
STRATEGY_LOG_PREFIX = "XtClient_FormulaOutput_"


def _norm_win_path(path):
    """Normalize a Windows executable path for case-insensitive comparison."""
    text = str(path or "").strip().strip('"').replace("/", "\\")
    if text.startswith("\\\\?\\"):
        text = text[4:]
    return text.rstrip("\\").lower()


def process_running_by_path(exe_path, runner=None):
    """Path-scoped process probe: running/stopped/unknown.

    Matches Win32_Process ExecutablePath against the full path, case-insensitive.
    Missing ExecutablePath for a same-named process is ambiguous => unknown
    (never folded into running or stopped). Uses a targeted image-name filter.
    """
    # 中文：非 Windows 环境不探测，直接返回 unknown。
    if sys.platform != "win32":
        return "unknown"
    want = _norm_win_path(exe_path)
    if not want:
        return "unknown"
    base = want.replace("\\", "/").rsplit("/", 1)[-1]
    if not base:
        return "unknown"
    want_q = want.replace("'", "''")
    base_q = base.replace("'", "''")
    script = (
        "$ErrorActionPreference='Stop';"
        "$want='__WANT__';"
        "$base='__BASE__';"
        '$procs=Get-CimInstance Win32_Process -Filter "Name=\'__BASE__\'";'
        "$found=0;$exact=0;$missing=0;"
        "foreach($p in @($procs)){"
        "$found++;"
        "$ep=[string]$p.ExecutablePath;"
        "if(-not $ep){$missing++;continue;}"
        "try{$full=[System.IO.Path]::GetFullPath($ep)}catch{$full=$ep};"
        "$n=($full -replace '/','\\').TrimEnd('\\').ToLowerInvariant();"
        "if($n -eq $want){$exact++}"
        "};"
        "Write-Output ('FOUND=' + $found + ' EXACT=' + $exact + ' MISSING=' + $missing)"
    )
    script = script.replace("__WANT__", want_q).replace("__BASE__", base_q)
    run = runner or subprocess.run
    try:
        proc = run(["powershell", "-NoProfile", "-NonInteractive", "-Command", script],
                   capture_output=True, timeout=20)
    except Exception:  # noqa: BLE001 - a probe must never take the heartbeat down
        return "unknown"
    # 中文：解析 PowerShell 输出的 FOUND/EXACT/MISSING 计数判定进程三态。
    text = (proc.stdout or b"").decode("utf-8", "replace") + \
        (proc.stderr or b"").decode("utf-8", "replace")
    vals = {}
    for tok in text.split():
        if "=" in tok:
            k, v = tok.split("=", 1)
            if k in ("FOUND", "EXACT", "MISSING"):
                try:
                    vals[k] = int(v)
                except ValueError:
                    return "unknown"
    if "FOUND" not in vals or "EXACT" not in vals:
        return "unknown"
    if vals["EXACT"] > 0:
        return "running"
    if vals.get("MISSING", 0) > 0:
        return "unknown"
    return "stopped"


def client_process_state_by_path(exe_path, runner=None):
    """中文：按实例 exe 全路径探测 XtItClient 三态（双 QMT 隔离用）。"""
    return process_running_by_path(exe_path, runner=runner)


def client_process_state(name=DEFAULT_CLIENT_PROCESS, runner=None):
    """Tri-state XtItClient process probe; exe_path non-empty matches full path."""
    if sys.platform != "win32":
        return "unknown"
    run = runner or subprocess.run
    try:
        proc = run(["tasklist", "/FI", "IMAGENAME eq " + name, "/NH"],
                   capture_output=True, timeout=20)
    except Exception:  # noqa: BLE001 - a probe must never take the heartbeat down
        return "unknown"
    text = (proc.stdout or b"").decode("utf-8", "replace") + \
        (proc.stderr or b"").decode("utf-8", "replace")
    return "running" if name.lower() in text.lower() else "stopped"


def strategy_log_snapshot(strategy_file):
    """中文：取最近一份策略日志的 (路径, mtime)；读不到返回 None。"""
    if not strategy_file:
        return None
    root = os.path.dirname(os.path.dirname(os.path.abspath(strategy_file)))
    log_dir = os.path.join(root, "userdata", "log")
    try:
        names = os.listdir(log_dir)
    except OSError:
        return None
    best = None
    for name in names:
        if not (name.startswith(STRATEGY_LOG_PREFIX) and name.endswith(".log")):
            continue
        path = os.path.join(log_dir, name)
        try:
            mtime = os.path.getmtime(path)
        except OSError:
            continue
        if best is None or mtime > best[1]:
            best = (path, mtime)
    return best
