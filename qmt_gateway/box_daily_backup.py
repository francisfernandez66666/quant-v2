# -*- coding: utf-8 -*-
"""Box-side hithink daily-bars backup / spot-check module (ordinary process).

Pure ASCII module used by qmt_gateway/report_uplink.py (T8 --once lock owner).
It never runs inside the QMT sandbox strategy: standard library urllib is used
only here, behind a single hard-coded upstream URL template. Rows returned by
collect() are normalized to the same shape as QMT daily rows (front basis,
share volume) and are emitted by report_uplink as source="hithink" events.

Discipline:
  * URL whitelist: https://d.10jqka.com.cn/v6/line/hs_%s/01/last.js only.
  * hithink volume is already shares (no unit multiplier).
  * Dates always use fixed UTC+8; host local timezone is never consulted.
  * Rate limit, daily caps, cooldown and deterministic spot-check live in
    box_daily_backup_state.json (independent from uplink_state.json).
  * Any failure only logs BOX_HITHINK_* warning lines and returns no rows;
    it never raises into report_uplink and never blocks QMT uplink.
"""
import hashlib
import json
import logging
import math
import os
import re
import time
import urllib.error
import urllib.request
from datetime import datetime, timedelta, timezone

LOG = logging.getLogger("qmt_gateway.box_daily_backup")

_BJ = timezone(timedelta(hours=8))

HITHINK_URL_TEMPLATE = "https://d.10jqka.com.cn/v6/line/hs_%s/01/last.js"
REQ_TIMEOUT = 8

# 2026-12-30 D9: default off; env BOX_HITHINK_BACKUP=1 re-enables for rollback
BOX_HITHINK_BACKUP = False
BOX_HITHINK_MIN_INTERVAL_SEC = 1.2
BOX_HITHINK_PER_RUN_MAX = 2
BOX_HITHINK_GAP_CODES_DAY_MAX = 40
BOX_HITHINK_REQUESTS_DAY_MAX = 120
BOX_HITHINK_SPOT_PER_DAY = 2
BOX_HITHINK_SPOT_DIFF_PCT = 1.0
BOX_HITHINK_GAP_GRACE_SEC = 600
BOX_HITHINK_COOLDOWN_SEC = 1800
BOX_HITHINK_COOLDOWN_FAILS = 2
BOX_HITHINK_TIMEOUT_STREAK = 3
BOX_HITHINK_SPOT_MAX_LINES = 8
BOX_HITHINK_STATE_NAME = "box_daily_backup_state.json"

_HITHINK_CODE_RE = re.compile(r"^(\d{6})\.(SH|SZ|BJ)$")
_HITHINK_URL_RE = re.compile(
    r"^https://d\.10jqka\.com\.cn/v6/line/hs_(\d{6})/01/last\.js$")


def _beijing_day(ts):
    return datetime.fromtimestamp(float(ts), _BJ).strftime("%Y%m%d")


def _valid_day8(day):
    text = str(day or "")
    if len(text) != 8 or not text.isdigit():
        return False
    year = int(text[0:4])
    month = int(text[4:6])
    day_n = int(text[6:8])
    if year < 1990 or year > 2100 or month < 1 or month > 12 or day_n < 1:
        return False
    leaps = (year % 4 == 0 and year % 100 != 0) or (year % 400 == 0)
    limits = [31, 29 if leaps else 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31]
    return day_n <= limits[month - 1]


# Normalize arbitrary date inputs into YYYYMMDD; reject bool/None/non-finite values.
def _day8(raw):
    if raw is None or isinstance(raw, bool):
        return ""
    if isinstance(raw, (int, float)):
        num = float(raw)
        if not math.isfinite(num) or num <= 0.0:
            return ""
        value = int(num)
        if value < 100000000:
            text = str(value)
            return text if _valid_day8(text) else ""
        if value >= 1000000000000:
            value = value // 1000
        if value >= 1000000000:
            day = _beijing_day(value)
            return day if _valid_day8(day) else ""
        text = str(value)
        return text if _valid_day8(text) else ""
    text = str(raw).strip()
    if not text:
        return ""
    digits = "".join(ch for ch in text if ch.isdigit())
    if len(digits) >= 8:
        day = digits[:8]
        return day if _valid_day8(day) else ""
    return ""


def hithink_url(code):
    m = _HITHINK_CODE_RE.match(str(code or "").strip().upper())
    if not m:
        return ""
    return HITHINK_URL_TEMPLATE % m.group(1)


def is_allowed_url(url):
    return bool(_HITHINK_URL_RE.match(str(url or "")))


def _cfg_num(name, default):
    raw = os.environ.get(name)
    if raw is None or str(raw).strip() == "":
        return float(default)
    try:
        val = float(raw)
    except (TypeError, ValueError):
        return float(default)
    return val


def _backup_enabled():
    """D9 default off: env override wins; unset falls back to BOX_HITHINK_BACKUP."""
    raw = os.environ.get("BOX_HITHINK_BACKUP")
    if raw is None:
        return bool(BOX_HITHINK_BACKUP)
    return str(raw).strip().lower() not in ("0", "false", "no", "off", "")


def parse_hithink_payload(payload, code, need_days=None, today_day=None):
    """Parse decoded JSONP payload dict -> (rows, err_kind)."""
    # Validate code against the hardcoded A-share pattern before building any upstream URL.
    code_norm = str(code or "").strip().upper()
    if not _HITHINK_CODE_RE.match(code_norm):
        return [], "shape"
    if not isinstance(payload, dict):
        return [], "shape"
    raw = payload.get("data")
    if not isinstance(raw, str):
        return [], "shape"
    if not raw.strip():
        return [], "empty"
    wanted = None
    if need_days is not None:
        wanted = set()
        for item in need_days:
            day = _day8(item)
            if day:
                wanted.add(day)
        if not wanted:
            return [], "empty"
    today = _day8(today_day) if today_day else ""
    rows = []
    seen = set()
    for record in raw.split(";"):
        record = record.strip()
        if not record:
            continue
        parts = record.split(",")
        if len(parts) < 6:
            continue
        day = _day8(parts[0])
        if not day or day in seen:
            continue
        if wanted is not None and day not in wanted:
            continue
        if today and day >= today:
            continue
        try:
            op = float(parts[1])
            hi = float(parts[2])
            lo = float(parts[3])
            cl = float(parts[4])
            vol = float(parts[5])
            amt = float(parts[6]) if len(parts) > 6 and parts[6].strip() else 0.0
        except (TypeError, ValueError):
            continue
        vals = (op, hi, lo, cl, vol, amt)
        if any(v != v or v in (float("inf"), float("-inf")) for v in vals):
            continue
        if op <= 0.0 or hi <= 0.0 or lo <= 0.0 or cl <= 0.0:
            continue
        if lo > min(op, cl) + 1e-9 or hi < max(op, cl) - 1e-9 or hi < lo - 1e-9:
            continue
        if vol < 0.0 or amt < 0.0:
            continue
        seen.add(day)
        rows.append({
            "code": code_norm, "day": day,
            "open": op, "high": hi, "low": lo, "close": cl,
            "volume": vol, "amount": amt,
        })
    rows.sort(key=lambda r: r["day"])
    if not rows:
        return [], "empty"
    return rows, ""


def parse_hithink_text(text, code, need_days=None, today_day=None):
    """Parse GBK-decoded JSONP text -> (rows, err_kind)."""
    if not isinstance(text, str):
        return [], "parse"
    left = text.find("(")
    right = text.rfind(")")
    if left < 0 or right <= left:
        return [], "parse"
    try:
        payload = json.loads(text[left + 1:right])
    except Exception:  # noqa: BLE001
        return [], "parse"
    return parse_hithink_payload(payload, code, need_days, today_day)


# Fresh daily state: zero counters and empty code sets so each trading day starts clean.
def _default_state(day, now=0.0):
    return {
        "day": str(day or ""),
        "requests": 0,
        "attempted_codes": [],
        "filled_codes": {},
        "fail_counts": {},
        "timeout_streak": 0,
        "last_request_at": 0.0,
        "cooldown_until": 0.0,
        "drift": 0,
        "spot": {},
        "spot_done": [],
        "pump_first_ts": 0.0,
        "updated_at": float(now or 0.0),
    }


# Load independent backup state; reset automatically when the UTC+8 day rolls over.
def load_state(state_dir, day, now=0.0):
    state = _default_state(day, now)
    if not state_dir:
        return state
    path = os.path.join(state_dir, BOX_HITHINK_STATE_NAME)
    try:
        with open(path, "rb") as fh:
            doc = json.loads(fh.read().decode("utf-8", "replace"))
    except OSError:
        return state
    except (ValueError, TypeError):
        LOG.warning("BOX_HITHINK_SKIP reason=state_unreadable")
        return state
    if not isinstance(doc, dict) or str(doc.get("day") or "") != str(day or ""):
        return state
    state["requests"] = int(doc.get("requests") or 0)
    if isinstance(doc.get("attempted_codes"), list):
        state["attempted_codes"] = [str(c) for c in doc.get("attempted_codes") if c]
    if isinstance(doc.get("filled_codes"), dict):
        filled = {}
        for code, days in doc.get("filled_codes").items():
            if isinstance(days, list):
                filled[str(code)] = sorted(set(str(d) for d in days if _valid_day8(str(d))))
        state["filled_codes"] = filled
    if isinstance(doc.get("fail_counts"), dict):
        state["fail_counts"] = {str(k): int(v or 0)
                                for k, v in doc.get("fail_counts").items()}
    state["timeout_streak"] = int(doc.get("timeout_streak") or 0)
    state["last_request_at"] = float(doc.get("last_request_at") or 0.0)
    state["cooldown_until"] = float(doc.get("cooldown_until") or 0.0)
    state["drift"] = int(doc.get("drift") or 0)
    if isinstance(doc.get("spot"), dict):
        state["spot"] = dict(doc.get("spot"))
    if isinstance(doc.get("spot_done"), list):
        state["spot_done"] = [str(c) for c in doc.get("spot_done") if c]
    state["pump_first_ts"] = float(doc.get("pump_first_ts") or 0.0)
    state["updated_at"] = float(doc.get("updated_at") or 0.0)
    return state


# Atomic write via temp file + rename so a crashed uplink never corrupts backup state.
def save_state(state_dir, state):
    if not state_dir:
        return False
    path = os.path.join(state_dir, BOX_HITHINK_STATE_NAME)
    tmp = path + ".tmp"
    try:
        fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(state, fh, ensure_ascii=True, indent=1, sort_keys=True)
        try:
            os.chmod(tmp, 0o600)
        except OSError:
            pass
        os.replace(tmp, path)
        return True
    except OSError as exc:
        LOG.warning("BOX_HITHINK_SKIP reason=state_write_failed err=%s" % exc.__class__.__name__)
        return False


# Classify upstream exceptions into bounded error kinds for cooldown and logging.
def _classify_exc(exc):
    code = getattr(exc, "code", None)
    if isinstance(code, int):
        if code == 403:
            return "http_403"
        if code == 429:
            return "http_429"
        if 500 <= code < 600:
            return "http_5xx"
        return "http_%d" % code
    text = str(exc).lower()
    name = exc.__class__.__name__.lower()
    if "timeout" in name or "timed out" in text or "timeout" in text:
        return "timeout"
    return "network"


def _do_get(url, timeout, opener=None):
    if not is_allowed_url(url):
        raise ValueError("url_not_allowed")
    if opener is not None:
        return opener(url, timeout)
    req = urllib.request.Request(url, headers={
        "User-Agent": "Mozilla/5.0 (quant-pregen)",
        "Referer": "https://10jqka.com.cn/",
    })
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return resp.read()


def _fetch_rows(code, need_days, today_day, opener, timeout):
    url = hithink_url(code)
    if not url or not is_allowed_url(url):
        return [], "shape"
    try:
        raw = _do_get(url, timeout, opener)
    except Exception as exc:  # noqa: BLE001
        return [], _classify_exc(exc)
    if isinstance(raw, str):
        text = raw
    else:
        try:
            text = bytes(raw).decode("gbk", errors="replace")
        except Exception:  # noqa: BLE001
            return [], "parse"
    return parse_hithink_text(text, code, need_days, today_day)


def _pace(state, now_fn, sleep_fn):
    interval = _cfg_num("BOX_HITHINK_MIN_INTERVAL_SEC", BOX_HITHINK_MIN_INTERVAL_SEC)
    last = float(state.get("last_request_at") or 0.0)
    now = float(now_fn())
    if last > 0.0 and now - last < interval:
        wait = interval - (now - last)
        if wait > 0.0 and sleep_fn is not None:
            try:
                sleep_fn(wait)
            except Exception:  # noqa: BLE001
                pass
    return now_fn()


def _trigger_cooldown(state, now):
    until = float(now) + _cfg_num("BOX_HITHINK_COOLDOWN_SEC", BOX_HITHINK_COOLDOWN_SEC)
    state["cooldown_until"] = max(float(state.get("cooldown_until") or 0.0), until)
    state["fail_counts"] = {}
    state["timeout_streak"] = 0
    LOG.warning("BOX_HITHINK_COOLDOWN until=%d" % int(state["cooldown_until"]))


# Record failures and open a cooldown on 403/429/5xx to stop upstream retry storms.
def _register_failure(state, err_kind, now):
    if err_kind in ("http_403", "http_429", "http_5xx"):
        counts = state.setdefault("fail_counts", {})
        counts[err_kind] = int(counts.get(err_kind) or 0) + 1
        state["timeout_streak"] = 0
        limit = int(_cfg_num("BOX_HITHINK_COOLDOWN_FAILS", BOX_HITHINK_COOLDOWN_FAILS))
        if counts[err_kind] >= max(1, limit):
            _trigger_cooldown(state, now)
    elif err_kind == "timeout":
        state["timeout_streak"] = int(state.get("timeout_streak") or 0) + 1
        limit = int(_cfg_num("BOX_HITHINK_TIMEOUT_STREAK", BOX_HITHINK_TIMEOUT_STREAK))
        if state["timeout_streak"] >= max(1, limit):
            _trigger_cooldown(state, now)
    else:
        state["timeout_streak"] = 0


def _register_success(state):
    state["timeout_streak"] = 0


# Summarize QMT primary rows as day->close map for deterministic spot-check comparison.
def _summarize_qmt(qmt_summary):
    seen = set()
    closes = {}
    fail_codes = set()
    pump_seen = False
    if isinstance(qmt_summary, dict):
        rows = qmt_summary.get("seen_rows")
        if isinstance(rows, (list, tuple, set)):
            iterable = rows
        else:
            iterable = []
        for row in iterable:
            if isinstance(row, dict):
                code = str(row.get("code") or "").strip().upper()
                day = _day8(row.get("day"))
                if not code or not day:
                    continue
                seen.add((code, day))
                cl = row.get("close")
                if cl is not None:
                    try:
                        val = float(cl)
                    except (TypeError, ValueError):
                        val = 0.0
                    if val == val and math.isfinite(val) and val > 0.0:
                        closes.setdefault(code, {})[day] = val
            elif isinstance(row, (list, tuple)) and len(row) == 2:
                code = str(row[0] or "").strip().upper()
                day = _day8(row[1])
                if code and day:
                    seen.add((code, day))
        fails = qmt_summary.get("fail_codes") or []
        if isinstance(fails, (list, tuple, set)):
            for code in fails:
                c = str(code or "").strip().upper()
                if _HITHINK_CODE_RE.match(c):
                    fail_codes.add(c)
        pump_seen = bool(qmt_summary.get("pump_seen"))
    return seen, closes, fail_codes, pump_seen


def _spot_candidates(need_codes, closes, state, day):
    pool = []
    for idx, code in enumerate(need_codes):
        if code in state.get("spot_done", []):
            continue
        qmt_map = closes.get(code) or {}
        if not qmt_map:
            continue
        digest = hashlib.sha256((day + "|" + code).encode("ascii")).hexdigest()
        pool.append((digest, idx, code))
    pool.sort()
    limit = int(_cfg_num("BOX_HITHINK_SPOT_PER_DAY", BOX_HITHINK_SPOT_PER_DAY))
    remaining = max(0, limit - len(state.get("spot_done") or []))
    return [code for _digest, _idx, code in pool[:remaining]]


def collect(need, qmt_summary=None, state_dir=None, now_fn=None, opener=None, sleep_fn=None):
    """Collect hithink backup rows for QMT gaps and run the daily spot check.

    need: shared daily_bars_need dict (basis=front, volume_unit=share).
    qmt_summary: {"seen_rows": [...], "fail_codes": [...], "pump_seen": bool}.
    Returns normalized row dicts for gap fills only (spot rows never emitted).
    """
    # Injectable clock and sleep keep collect() deterministic under TZ=UTC and TZ=America/Los_Angeles.
    if now_fn is None:
        now_fn = time.time
    if sleep_fn is None:
        sleep_fn = time.sleep
    if not _backup_enabled():
        LOG.warning("BOX_HITHINK_SKIP reason=disabled")
        return []
    if not isinstance(need, dict) or need.get("basis") != "front" \
            or need.get("volume_unit") != "share":
        LOG.warning("BOX_HITHINK_SKIP reason=need_invalid")
        return []
    items = need.get("items")
    if not isinstance(items, list):
        LOG.warning("BOX_HITHINK_SKIP reason=need_invalid")
        return []
    now_val = float(now_fn())
    day = _beijing_day(now_val)
    state = load_state(state_dir, day, now_val)
    seen, closes, fail_codes, pump_seen = _summarize_qmt(qmt_summary)
    if pump_seen and float(state.get("pump_first_ts") or 0.0) <= 0.0:
        state["pump_first_ts"] = now_val
    if float(state.get("cooldown_until") or 0.0) > now_val:
        LOG.warning("BOX_HITHINK_COOLDOWN until=%d" % int(float(state["cooldown_until"])))
        state["updated_at"] = now_val
        save_state(state_dir, state)
        return []
    need_codes = []
    need_days = {}
    for item in items:
        if not isinstance(item, dict):
            continue
        code = str(item.get("code") or "").strip().upper()
        if not _HITHINK_CODE_RE.match(code):
            continue
        days_raw = item.get("days")
        if not isinstance(days_raw, list):
            continue
        days = []
        for raw_day in days_raw:
            d = _day8(raw_day)
            if d and d < day and d not in days:
                days.append(d)
        if not days:
            continue
        need_codes.append(code)
        need_days[code] = days
    if not need_codes:
        LOG.warning("BOX_HITHINK_SKIP reason=no_need")
        state["updated_at"] = now_val
        save_state(state_dir, state)
        return []
    per_run = int(_cfg_num("BOX_HITHINK_PER_RUN_MAX", BOX_HITHINK_PER_RUN_MAX))
    day_codes_max = int(_cfg_num("BOX_HITHINK_GAP_CODES_DAY_MAX",
                                 BOX_HITHINK_GAP_CODES_DAY_MAX))
    day_req_max = int(_cfg_num("BOX_HITHINK_REQUESTS_DAY_MAX",
                               BOX_HITHINK_REQUESTS_DAY_MAX))
    grace = _cfg_num("BOX_HITHINK_GAP_GRACE_SEC", BOX_HITHINK_GAP_GRACE_SEC)
    pump_first_ts = float(state.get("pump_first_ts") or 0.0)
    grace_ok = pump_first_ts > 0.0 and (now_val - pump_first_ts) >= grace
    filled = state.setdefault("filled_codes", {})
    candidates = []
    for idx, code in enumerate(need_codes):
        filled_days = set(filled.get(code) or [])
        missing = []
        for d in need_days[code]:
            if d in filled_days:
                continue
            if (code, d) in seen:
                continue
            missing.append(d)
        if not missing:
            continue
        trigger = (code in fail_codes) or (grace_ok and any(d < day for d in missing))
        if not trigger:
            continue
        latest = max(missing)
        candidates.append((-int(latest), idx, code, missing))
    candidates.sort()
    attempted_codes = state.setdefault("attempted_codes", [])
    out_rows = []
    did_request = False
    timeout_sec = _cfg_num("REQ_TIMEOUT", REQ_TIMEOUT)
    done_codes = 0
    for _neg_latest, _idx, code, missing in candidates:
        if done_codes >= max(0, per_run):
            break
        if int(state.get("requests") or 0) >= day_req_max:
            LOG.warning("BOX_HITHINK_SKIP reason=requests_day_max")
            break
        if code not in attempted_codes and len(attempted_codes) >= day_codes_max:
            LOG.warning("BOX_HITHINK_SKIP reason=codes_day_max")
            break
        cur_now = _pace(state, now_fn, sleep_fn)
        state["requests"] = int(state.get("requests") or 0) + 1
        if code not in attempted_codes:
            attempted_codes.append(code)
        state["last_request_at"] = float(now_fn())
        did_request = True
        rows, err = _fetch_rows(code, missing, day, opener, timeout_sec)
        if err == "" and not rows:
            err = "empty"
        if err:
            _register_failure(state, err, cur_now)
            LOG.warning("BOX_HITHINK_FETCH code=%s ok=0 rows=0 err=%s" % (code, err))
        else:
            _register_success(state)
            picked = []
            wanted = set(missing)
            for row in rows:
                if row["day"] in wanted:
                    picked.append(row)
            if picked:
                filled.setdefault(code, [])
                for row in picked:
                    out_rows.append(row)
                    if row["day"] not in filled[code]:
                        filled[code].append(row["day"])
                filled[code] = sorted(set(filled[code]))
                LOG.warning("BOX_HITHINK_FETCH code=%s ok=1 rows=%d err=-" % (
                    code, len(picked)))
            else:
                _register_failure(state, "empty", cur_now)
                LOG.warning("BOX_HITHINK_FETCH code=%s ok=0 rows=0 err=empty" % code)
        done_codes += 1
        if float(state.get("cooldown_until") or 0.0) > float(now_fn()):
            break
    # Daily deterministic spot check (observation only, never emitted).
    try:
        spot_codes = _spot_candidates(need_codes, closes, state, day)
    except Exception:  # noqa: BLE001
        # Spot-check candidate selection is isolated: bad state never blocks primary daily_bars uplink.
        spot_codes = []
    if not spot_codes:
        LOG.warning("BOX_HITHINK_SKIP reason=spot_no_candidate")
    for code in spot_codes:
        if float(state.get("cooldown_until") or 0.0) > float(now_fn()):
            break
        if int(state.get("requests") or 0) >= day_req_max:
            LOG.warning("BOX_HITHINK_SKIP reason=requests_day_max")
            break
        cur_now = _pace(state, now_fn, sleep_fn)
        state["requests"] = int(state.get("requests") or 0) + 1
        if code not in attempted_codes:
            attempted_codes.append(code)
        state["last_request_at"] = float(now_fn())
        did_request = True
        rows, err = _fetch_rows(code, None, day, opener, timeout_sec)
        if err:
            _register_failure(state, err, cur_now)
            LOG.warning("BOX_HITHINK_FETCH code=%s ok=0 rows=0 err=%s" % (code, err))
            state.setdefault("spot_done", []).append(code)
            continue
        _register_success(state)
        qmt_map = closes.get(code) or {}
        threshold = _cfg_num("BOX_HITHINK_SPOT_DIFF_PCT", BOX_HITHINK_SPOT_DIFF_PCT)
        checked = 0
        diff_days = 0
        max_diff = 0.0
        diff_lines = 0
        for row in rows:
            day_key = row["day"]
            if day_key not in qmt_map:
                continue
            qmt_close = qmt_map[day_key]
            hit_close = row["close"]
            if qmt_close <= 0.0:
                continue
            diff_pct = abs(hit_close - qmt_close) * 100.0 / qmt_close
            checked += 1
            if diff_pct > max_diff:
                max_diff = diff_pct
            if diff_pct > threshold:
                diff_days += 1
                if diff_lines < int(_cfg_num("BOX_HITHINK_SPOT_MAX_LINES",
                                             BOX_HITHINK_SPOT_MAX_LINES)):
                    LOG.warning(
                        "BOX_HITHINK_SPOT_CHECK code=%s day=%s qmt=%.4f hithink=%.4f "
                        "diff_pct=%.4f ok=0" % (code, day_key, qmt_close, hit_close, diff_pct))
                    diff_lines += 1
                state["drift"] = 1
        ok = 1 if diff_days == 0 else 0
        state.setdefault("spot", {})[code] = {
            "day": day, "checked": checked, "diff_days": diff_days,
            "max_diff_pct": round(max_diff, 4), "ok": ok,
        }
        state.setdefault("spot_done", []).append(code)
        LOG.warning("BOX_HITHINK_SPOT_RESULT code=%s checked=%d diff=%d max_diff_pct=%.4f ok=%d" % (
            code, checked, diff_days, max_diff, ok))
    if did_request or candidates or spot_codes:
        LOG.warning("BOX_HITHINK_BUDGET day=%s req=%d codes=%d" % (
            day, int(state.get("requests") or 0), len(attempted_codes)))
    state["updated_at"] = float(now_fn())
    save_state(state_dir, state)
    return out_rows
