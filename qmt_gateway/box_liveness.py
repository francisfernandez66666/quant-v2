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


def client_process_state(name=DEFAULT_CLIENT_PROCESS, runner=None):
    """中文：XtItClient 进程三态 running/stopped/unknown。"""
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
