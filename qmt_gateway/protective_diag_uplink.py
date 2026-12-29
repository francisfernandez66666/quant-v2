# -*- coding: utf-8 -*-
"""PROTECTIVE-WATERLINE 2026-12-29：保护诊断日志的 cursor-only 扫描辅助。

从策略日志增量读取 PROTECTIVE_COST/PROTECTIVE_WATERLINE/PROTECTIVE_FRESH_CHECK
固定 ASCII 行，聚合成单条 protective_diag 事件；独立游标文件，无 outbox。
"""

import json
import math
import os
import re

PROTECTIVE_DIAG_TYPE = "protective_diag"
PROTECTIVE_DIAG_MARKERS = ("PROTECTIVE_COST v=1 ", "PROTECTIVE_WATERLINE v=1 ",
                           "PROTECTIVE_FRESH_CHECK v=1 ")
PROTECTIVE_DIAG_TAIL_WINDOW = 256 * 1024
PROTECTIVE_DIAG_CURSOR_NAME = "protective_diag_log_state.json"
PROTECTIVE_DIAG_MAX_ROWS = 32
PROTECTIVE_DIAG_MAX_BYTES = 8192
_SAFE_RE = re.compile(r"^[A-Za-z0-9_.:+%-]+$")
_DAY_RE = re.compile(r"^\d{8}$")
_AT_RE = re.compile(r"^\d{2}:\d{2}:\d{2}$")
_FIELD_KEYS = ("sym", "leg", "src", "reason", "result", "act", "raw", "qty", "cost", "line", "last", "fresh", "snap")
_REQUIRED = {"cost": ("day", "at", "sym", "src", "raw", "cost", "qty"),
             "waterline": ("day", "at", "sym", "act", "reason", "cost", "line", "last"),
             "fresh": ("day", "at", "sym", "leg", "snap", "fresh", "cost", "line", "result", "reason")}


def load_cursor(path):
    """读取独立游标文件；缺失/损坏时返回空态，不向调用方抛异常。"""
    cur = {"log_path": "", "log_mtime_ns": 0, "offset": 0, "updated_at": 0.0}
    try:
        with open(path, "rb") as fh:
            doc = json.loads(fh.read().decode("utf-8", "replace"))
        if isinstance(doc, dict):
            cur["log_path"] = str(doc.get("log_path") or "")
            cur["log_mtime_ns"] = int(doc.get("log_mtime_ns") or 0)
            cur["offset"] = int(doc.get("offset") or 0)
            cur["updated_at"] = float(doc.get("updated_at") or 0.0)
    except (OSError, ValueError, TypeError):
        pass
    return cur


def save_cursor(path, cursor):
    """0600 权限原子写游标文件，只含路径/mtime/偏移/更新时间。"""
    tmp = path + ".tmp"
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as fh:
        json.dump(cursor, fh, ensure_ascii=True, indent=1, sort_keys=True)
    try:
        os.chmod(tmp, 0o600)
    except OSError:
        pass
    os.replace(tmp, path)


def _num_tok(v):
    """解析数值字段；'-' 保持为缺失占位，非法/非有限值返回 None。"""
    if v == "-":
        return "-"
    try:
        f = float(v)
    except (TypeError, ValueError):
        return None
    return f if math.isfinite(f) else None


def build_events(uplink, snapshot_fn, day_fn, iso_fn):
    """扫描策略日志增量并构造最多一条 protective_diag 事件。

    即使没有匹配行也设置 _protective_diag_target，供 run_once 推进游标；
    无完整换行/读失败则不设 target（不推进游标）。
    """
    uplink._protective_diag_target = None
    snap = snapshot_fn(uplink.strategy_file)
    if not snap:
        return []
    path, _mtime = snap
    cursor = uplink.protective_diag_cursor
    try:
        with open(path, "rb") as fh:
            st = os.fstat(fh.fileno())
            size = st.st_size
            mtime_ns = st.st_mtime_ns
            start = int(cursor.get("offset") or 0)
            if (cursor.get("log_path") != path
                    or mtime_ns < int(cursor.get("log_mtime_ns") or 0)
                    or size < start):
                start = max(0, size - PROTECTIVE_DIAG_TAIL_WINDOW)
            fh.seek(start)
            raw = fh.read()
    except OSError:
        return []
    cut = raw.rfind(b"\n")
    if cut < 0:
        return []
    target = start + cut + 1
    uplink._protective_diag_target = {"log_path": path, "log_mtime_ns": mtime_ns,
                                      "offset": target, "updated_at": uplink._now_fn()}
    rows = []
    dropped = 0
    latest_day = ""
    counts = {"cost": 0, "waterline": 0, "fresh_check": 0, "veto": 0}
    for bline in raw[:cut + 1].split(b"\n"):
        if not bline:
            continue
        text = bline.decode("latin-1").rstrip("\r")
        marker = None
        mtype = ""
        for cand, name in zip(PROTECTIVE_DIAG_MARKERS, ("cost", "waterline", "fresh")):
            idx = text.find(cand)
            if idx >= 0:
                marker = idx
                mtype = name
                break
        if marker is None:
            continue
        tail = text[marker:]
        bad = len(tail) > 512 or any(ord(ch) < 0x20 or ord(ch) > 0x7e for ch in text)
        toks = {}
        if not bad:
            parts = tail.split(" ")
            if len(parts) < 2 or parts[1] != "v=1": bad = True
            else:
                for part in parts[2:]:
                    if "=" in part:
                        k, v = part.split("=", 1); toks[k] = v
        day = toks.get("day", ""); at = toks.get("at", "")
        if not bad and (not _DAY_RE.match(day) or not _AT_RE.match(at)): bad = True
        if not bad and any(k not in toks for k in _REQUIRED[mtype]): bad = True
        if not bad:
            for k in _FIELD_KEYS:
                v = toks.get(k)
                if v is not None and (not _SAFE_RE.match(v) or len(v) > 64):
                    bad = True
                    break
        if bad:
            dropped += 1
            found = re.search(r"\bday=(\d{8})\b", tail)
            if found:
                latest_day = found.group(1)
            continue
        sym = toks.get("sym", "-")
        if not sym or sym == "-":
            dropped += 1
            continue
        if mtype == "cost":
            cost = _num_tok(toks.get("cost", "-"))
            if cost is None:
                dropped += 1
                continue
            row = {"k": "cost", "sym": sym, "leg": "-", "src": toks.get("src", "-"),
                   "cost": cost, "line": "-", "last": "-", "fresh": "-",
                   "result": "-", "reason": "-", "at": at}
        elif mtype == "waterline":
            cost = _num_tok(toks.get("cost", "-"))
            line = _num_tok(toks.get("line", "-"))
            last = _num_tok(toks.get("last", "-"))
            if cost is None or line is None or last is None:
                dropped += 1
                continue
            row = {"k": "waterline", "sym": sym, "leg": "-", "src": "-",
                   "cost": cost, "line": line, "last": last, "fresh": "-",
                   "result": toks.get("act", "-"), "reason": toks.get("reason", "-"),
                   "at": at}
        else:
            cost = _num_tok(toks.get("cost", "-"))
            line = _num_tok(toks.get("line", "-"))
            last = _num_tok(toks.get("snap", "-"))
            fresh = _num_tok(toks.get("fresh", "-"))
            if cost is None or line is None or last is None or fresh is None:
                dropped += 1
                continue
            row = {"k": "fresh", "sym": sym, "leg": toks.get("leg", "-"), "src": "-",
                   "cost": cost, "line": line, "last": last, "fresh": fresh,
                   "result": toks.get("result", "-"), "reason": toks.get("reason", "-"),
                   "at": at}
        rows.append(row)
        latest_day = day
        if mtype == "cost":
            counts["cost"] += 1
        elif mtype == "waterline":
            counts["waterline"] += 1
        else:
            counts["fresh_check"] += 1
            if row["result"] == "veto":
                counts["veto"] += 1
    if not rows and not dropped:
        return []
    if not latest_day:
        latest_day = day_fn(uplink._now_fn())
    more = max(0, len(rows) - PROTECTIVE_DIAG_MAX_ROWS)
    kept = rows[-PROTECTIVE_DIAG_MAX_ROWS:]
    while True:
        event = {"type": PROTECTIVE_DIAG_TYPE, "user_id": uplink.user_id,
                 "version": 1, "day": latest_day,
                 "at": iso_fn(uplink._now_fn()), "counts": counts,
                 "protective_rows": kept, "more": more, "dropped": dropped}
        if len(json.dumps(event, ensure_ascii=True)) <= PROTECTIVE_DIAG_MAX_BYTES or not kept:
            break
        kept = kept[1:]
        more += 1
    return [event]
