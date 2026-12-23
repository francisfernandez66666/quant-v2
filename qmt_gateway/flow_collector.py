# -*- coding: utf-8 -*-
"""FLOW collector (S5 / FLOW-INGEST-PUSH): local EastMoney fetch + HTTPS upload.

Hard boundaries:
  1. Token is read only from token_file. Never accept --token, never log the token.
  2. Outside run_windows: zero network, no lock, no state write; beijing wall
     clock is fixed UTC+8 (does not depend on host timezone).
  3. Only call flow_proxy.fetch_fflow_now / fetch_clist_now (no TTL cache).
  4. Candidate stocks come only from cloud control.stock_universe.
  5. The success marker is written only by the cloud ingest transaction.
"""

import argparse
import datetime
import json
import math
import os
import re
import sys
import time
import urllib.error
import urllib.request
from urllib.parse import urlparse

HERE = os.path.dirname(os.path.abspath(__file__))
if HERE not in sys.path:
    sys.path.insert(0, HERE)

import flow_proxy  # noqa: E402

FLOW_CONTROL_PATH = "/api/flow/collector/control"
FLOW_INGEST_PATH = "/api/flow/ingest"
MAX_BODY_BYTES = 49152
STOCK_BATCH_TARGET_BYTES = 45000
DEFAULT_RUN_WINDOWS = ["09:25-11:35", "12:55-15:05", "15:35-16:30"]
DEFAULT_SESSIONS = ["09:30-11:30", "13:00-15:00"]
DEFAULT_CFG = {
    "control_poll_sec": 30,
    "intraday_interval_sec": 60,
    "request_timeout_sec": 15,
    "max_body_bytes": MAX_BODY_BYTES,
    "stock_batch_target_bytes": STOCK_BATCH_TARGET_BYTES,
    "consecutive_fetch_error_abort": 20,
    "run_windows": DEFAULT_RUN_WINDOWS,
    "upload_retry_budget_sec": 30.0,
}
PENDING_MAX = 128
SENT_MAX = 256
SECTOR_FIELDS = "f12,f14,f3,f20,f62,f6,f184,f104,f105"
SECTOR_FS = "m:90+t:2"
SECTOR_PAGE_SIZE = 100
SECTOR_MAX_PAGES = 12
CODE_RE = re.compile(r"^(\d{6})\.(SH|SZ)$")
BK_RE = re.compile(r"^BK\d{2,6}$")
BSE_PREFIXES = ("43", "83", "87", "88", "92")


def bj_now():
    """Beijing wall clock fixed at UTC+8 (never host local timezone)."""
    return datetime.datetime.now(datetime.timezone(datetime.timedelta(hours=8)))


def log(msg):
    print("FLOW_COLLECTOR " + str(msg), flush=True)


def canonical_json(obj):
    """Deterministic compact ASCII JSON bytes (stable across save/restart)."""
    return json.dumps(obj, ensure_ascii=True, separators=(",", ":"), sort_keys=True).encode("utf-8")


def envelope_bytes(env):
    """Serialized envelope bytes using the same compact JSON rule as server."""
    return len(canonical_json(env))


def _to_finite(value):
    if isinstance(value, bool) or value is None:
        raise ValueError("bad_number")
    text = str(value).strip()
    if text == "" or text.lower() == "null" or text == "-":
        raise ValueError("bad_number")
    num = float(text)
    if not math.isfinite(num):
        raise ValueError("bad_number")
    return num


# Parse integer field; bool/None/null/"-" fall back to default.
def _to_int(value, default=0):
    if isinstance(value, bool) or value is None:
        return default
    if isinstance(value, int):
        return value
    if isinstance(value, float):
        if not math.isfinite(value):
            raise ValueError("bad_number")
        return int(value)
    text = str(value).strip()
    if text == "" or text.lower() == "null" or text == "-":
        return default
    num = float(text)
    if not math.isfinite(num):
        raise ValueError("bad_number")
    return int(num)


# Load and validate config: HTTPS cloud_url, body cap, positive timers.
def load_config(path):
    with open(path, "r", encoding="utf-8") as fh:
        cfg = json.load(fh)
    if not isinstance(cfg, dict) or not cfg.get("cloud_url") or not cfg.get("token_file"):
        raise ValueError("config needs cloud_url and token_file")
    cloud_url = str(cfg.get("cloud_url") or "").strip()
    parsed = urlparse(cloud_url)
    if parsed.scheme != "https" or not parsed.hostname or parsed.username or parsed.password:
        raise ValueError("cloud_url must be https without credentials")
    if parsed.query or parsed.fragment:
        raise ValueError("cloud_url must not carry query/fragment")
    if not isinstance(cfg.get("token_file"), str) or not cfg.get("token_file").strip():
        raise ValueError("token_file must be a path")
    out = dict(DEFAULT_CFG)
    out.update(cfg)
    out["cloud_url"] = cloud_url
    if not out.get("state_dir"):
        out["state_dir"] = os.path.dirname(os.path.abspath(path)) or "."
    if int(out.get("max_body_bytes", 0)) != MAX_BODY_BYTES:
        raise ValueError("config max_body_bytes must be 49152")
    target = int(out.get("stock_batch_target_bytes", 0))
    if target <= 0 or target > MAX_BODY_BYTES:
        raise ValueError("config stock_batch_target_bytes out of range")
    for key in ("control_poll_sec", "intraday_interval_sec", "request_timeout_sec"):
        if float(out.get(key) or 0) <= 0:
            raise ValueError("config %s must be positive" % key)
    if int(out.get("consecutive_fetch_error_abort", 0)) < 0:
        raise ValueError("config consecutive_fetch_error_abort must be >= 0")
    windows = out.get("run_windows")
    if not isinstance(windows, list) or not windows:
        out["run_windows"] = list(DEFAULT_RUN_WINDOWS)
    for raw in out["run_windows"]:
        m = re.match(r"^(\d\d):(\d\d)-(\d\d):(\d\d)$", str(raw))
        if not m:
            raise ValueError("config run_windows entry invalid")
        h1, m1, h2, m2 = (int(x) for x in m.groups())
        if h1 > 23 or h2 > 23 or m1 > 59 or m2 > 59:
            raise ValueError("config run_windows entry invalid")
    return out


def read_token(path):
    with open(path, "r", encoding="utf-8") as fh:
        token = fh.read().strip()
    if not token or "\n" in token or "\r" in token:
        raise ValueError("empty collector token")
    return token


def api_get(cloud_url, path, token, timeout):
    req = urllib.request.Request(cloud_url.rstrip("/") + path, headers={
        "Authorization": "Bearer " + token, "Accept": "application/json"})
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode("utf-8", "replace"))


# POST canonical envelope bytes; return (status, decoded JSON body).
def api_post(cloud_url, path, token, env, timeout):
    raw = canonical_json(env)
    if len(raw) > MAX_BODY_BYTES:
        raise ValueError("batch_bytes_exceeded:%d" % len(raw))
    req = urllib.request.Request(cloud_url.rstrip("/") + path, data=raw, headers={
        "Authorization": "Bearer " + token, "Content-Type": "application/json",
        "Accept": "application/json"}, method="POST")
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            return resp.status, json.loads(resp.read().decode("utf-8", "replace"))
    except urllib.error.HTTPError as exc:
        body = exc.read().decode("utf-8", "replace")
        try:
            return exc.code, json.loads(body)
        except ValueError:
            return exc.code, {"error": "http_error"}


def _windows(cfg_windows):
    return cfg_windows or DEFAULT_RUN_WINDOWS


def _hhmm(now):
    return now.strftime("%H:%M")


def in_window(now, windows):
    hhmm = _hhmm(now)
    for raw in _windows(windows):
        try:
            a, b = str(raw).split("-", 1)
        except ValueError:
            continue
        if a <= hhmm <= b:
            return True
    return False


def window_index(now, windows):
    hhmm = _hhmm(now)
    for idx, raw in enumerate(_windows(windows)):
        try:
            a, b = str(raw).split("-", 1)
        except ValueError:
            continue
        if a <= hhmm <= b:
            return idx
    return -1


def atomic_state(path, state):
    parent = os.path.dirname(path)
    if parent and not os.path.isdir(parent):
        os.makedirs(parent, exist_ok=True)
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as fh:
        json.dump(state, fh, ensure_ascii=True, sort_keys=True)
        fh.flush()
        try:
            os.fsync(fh.fileno())
        except OSError:
            pass
    os.replace(tmp, path)


def load_state(path):
    try:
        with open(path, "r", encoding="utf-8") as fh:
            doc = json.load(fh)
        return doc if isinstance(doc, dict) else {}
    except (OSError, ValueError):
        return {}


def new_ids(prefix):
    raw = os.urandom(12)
    return "%s_%s" % (prefix, raw.hex())


def _payload_body(payload):
    if isinstance(payload, dict) and "upstream_body" in payload:
        return flow_proxy.parse_body(payload)
    if isinstance(payload, dict):
        return payload
    if isinstance(payload, str):
        try:
            return json.loads(payload)
        except ValueError:
            return None
    return None


def _payload_ok(payload):
    if isinstance(payload, dict) and "ok" in payload:
        return bool(payload.get("ok"))
    return True


def classify_fflow_row(payload, today):
    """Return (row_or_None, status) with status in ok/no_data/error.

    f51..f57 = date, main_net, small_net, medium_net, large_net,
    super_large_net, main_pct. Final row is today's cumulative row.
    """
    if not _payload_ok(payload):
        return None, "error"
    body = _payload_body(payload)
    if not isinstance(body, dict):
        return None, "error"
    data = body.get("data")
    if data is None:
        return None, "no_data"
    if not isinstance(data, dict):
        return None, "error"
    rows = data.get("klines")
    if rows is None:
        rows = data.get("KLINES")
    if rows is None:
        return None, "no_data"
    if not isinstance(rows, list):
        return None, "error"
    if not rows:
        return None, "no_data"
    parts = str(rows[-1]).split(",")
    if len(parts) < 6:
        return None, "error"
    date_raw = str(parts[0]).strip().split(" ")[0].replace("-", "")
    today_c = str(today).replace("-", "")
    if date_raw != today_c:
        return None, "no_data"
    try:
        nums = [_to_finite(parts[i]) for i in range(1, 6)]
    except (TypeError, ValueError, OverflowError):
        return None, "error"
    pct = None
    if len(parts) > 6:
        try:
            pct = _to_finite(parts[6])
        except (TypeError, ValueError, OverflowError):
            pct = None
    return {
        "date": today_c,
        "main_net": nums[0],
        "small_net": nums[1],
        "medium_net": nums[2],
        "large_net": nums[3],
        "super_large_net": nums[4],
        "main_pct": pct,
    }, "ok"


def parse_fflow_row(payload, today):
    row, status = classify_fflow_row(payload, today)
    return row if status == "ok" else None


def derive_stock_amount(main_net, main_pct):
    """Derive turnover from main_net/main_pct (same formula as backfill flowRow).

    A missing or zero pct yields None (never fabricate 0); invalid/negative
    results also fall back to None so the server nullable-column contract holds.
    """
    if main_pct is None:
        return None
    try:
        pct = float(main_pct)
        net = float(main_net)
    except (TypeError, ValueError, OverflowError):
        return None
    if not math.isfinite(pct) or not math.isfinite(net) or pct == 0.0:
        return None
    amount = net / (pct / 100.0)
    if not math.isfinite(amount) or amount < 0:
        return None
    return amount


def parse_sector_rows(payload):
    """Parse clist pages into (rows, total). Bad rows are skipped."""
    body = _payload_body(payload)
    if not isinstance(body, dict):
        return [], 0
    data = body.get("data")
    if not isinstance(data, dict):
        return [], 0
    try:
        total = max(0, _to_int(data.get("total"), 0))
    except (TypeError, ValueError, OverflowError):
        total = 0
    diff = data.get("diff")
    if isinstance(diff, dict):
        items = list(diff.values())
        try:
            if all(str(k).lstrip("-").isdigit() for k in diff.keys()):
                items = [diff[k] for k in sorted(diff.keys(), key=lambda x: int(x))]
        except (TypeError, ValueError):
            pass
    elif isinstance(diff, list):
        items = diff
    else:
        return [], total
    out = []
    seen = set()
    for item in items:
        if not isinstance(item, dict):
            continue
        code = str(item.get("f12") or "").strip()
        name = str(item.get("f14") or "").strip()
        if not BK_RE.match(code) or not name or len(name) > 64 or code in seen:
            continue
        try:
            change = _to_finite(item.get("f3")) / 100.0
            amount = _to_finite(item.get("f20"))
            net_inflow = _to_finite(item.get("f62"))
            turnover = _to_finite(item.get("f6"))
            bps = 0.0 if item.get("f184") in (None, "", "-") else _to_finite(item.get("f184"))
            limitup = _to_int(item.get("f105"), 0)
            volrank = _to_int(item.get("f104"), 0)
        except (TypeError, ValueError, OverflowError):
            continue
        if amount < 0 or turnover < 0 or limitup < 0 or volrank < 0:
            continue
        seen.add(code)
        out.append({
            "code": code, "name": name, "change_pct": change,
            "limitup_cnt": limitup, "volume_rank": volrank,
            "amount": amount, "net_inflow": net_inflow,
            "turnover": turnover, "flow_pct_bps": bps,
        })
    return out, total


def is_bse_code(code):
    text = str(code or "").strip().upper()
    if text.endswith(".BJ"):
        return True
    digits = text.split(".", 1)[0]
    if len(digits) == 6 and digits.isdigit():
        return digits[:2] in BSE_PREFIXES
    return False


def secid_for_code(code):
    text = str(code or "").strip().upper()
    m = CODE_RE.match(text)
    if not m:
        return None
    digits, suffix = m.group(1), m.group(2)
    if is_bse_code(text):
        return None
    return ("1." if suffix == "SH" else "0.") + digits


def _pid_alive(pid):
    if not pid or pid <= 0:
        return False
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    except OSError:
        return False
    except Exception:  # noqa: BLE001
        return False
    return True


# Collector state machine: fixed UTC+8 window, token auth, pending retry queue.
class Collector:
    def __init__(self, cfg, token, args, now, now_fn=None):
        self.cfg = cfg
        self.token = token
        self.args = args
        self.now = now
        self.now_fn = now_fn
        self.cloud = str(cfg["cloud_url"]).rstrip("/")
        self.timeout = float(cfg.get("request_timeout_sec", 15))
        self.state_dir = str(cfg.get("state_dir", "."))
        self.state_path = os.path.join(self.state_dir, "collector_state.json")
        self.state = load_state(self.state_path)
        self.control = None
        self.consecutive_errors = 0
        self.lock_path = os.path.join(self.state_dir, "flow_collector.lock")
        self.lock_fd = None
        self.stop_reason = ""
        self._intraday_cycle = None

    # ---- timing / lock / state -------------------------------------------
    def _now(self):
        # now_fn/now are deterministic test seams; production passes neither so
        # every loop tick reads the live Beijing clock (never a frozen startup time).
        if self.now_fn is not None:
            return self.now_fn()
        if self.now is not None:
            return self.now
        return bj_now()

    # Exclusive pid lock; live pid skips busy, dead pid stale lock replaced once.
    def acquire_lock(self):
        try:
            if self.state_dir and not os.path.isdir(self.state_dir):
                os.makedirs(self.state_dir, exist_ok=True)
        except OSError:
            pass
        payload = ("%d|%d" % (os.getpid(), int(time.time()))).encode("ascii")
        for attempt in (0, 1):
            try:
                fd = os.open(self.lock_path, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
                os.write(fd, payload)
                self.lock_fd = fd
                return True
            except FileExistsError:
                pid = 0
                try:
                    with open(self.lock_path, "r", encoding="ascii") as fh:
                        pid_s = fh.read().strip().partition("|")[0]
                    pid = int(pid_s or 0)
                except (OSError, ValueError):
                    pid = 0
                if pid > 0 and _pid_alive(pid):
                    log("SKIP busy=1")
                    return False
                # Stale lock from a crashed process: remove once and retry.
                try:
                    os.unlink(self.lock_path)
                except OSError:
                    pass
                continue
            except OSError:
                log("SKIP busy=1")
                return False
        log("SKIP busy=1")
        return False

    def release_lock(self):
        if self.lock_fd is not None:
            try:
                os.close(self.lock_fd)
            except OSError:
                pass
            self.lock_fd = None
            try:
                os.unlink(self.lock_path)
            except OSError:
                pass

    def save_state(self):
        if getattr(self.args, "dry_run", False):
            return
        self._bounded_state()
        atomic_state(self.state_path, self.state)

    def _bounded_state(self):
        pending = self.state.get("pending_batches")
        if not isinstance(pending, list):
            pending = []
        self.state["pending_batches"] = pending[:PENDING_MAX]
        sent = self.state.get("sent_batch_ids")
        if not isinstance(sent, list):
            sent = []
        if len(sent) > SENT_MAX:
            sent = sent[-SENT_MAX:]
        self.state["sent_batch_ids"] = sent

    def _pending(self):
        p = self.state.get("pending_batches")
        if not isinstance(p, list):
            p = []
            self.state["pending_batches"] = p
        return p

    def _sent(self):
        s = self.state.get("sent_batch_ids")
        if not isinstance(s, list):
            s = []
            self.state["sent_batch_ids"] = s
        return s

    def _enqueue(self, envs):
        pending = self._pending()
        sent = set(self._sent())
        ids = {b.get("batch_id") for b in pending if isinstance(b, dict)}
        for env in envs:
            bid = env.get("batch_id")
            if bid in sent or bid in ids:
                continue
            pending.append(json.loads(json.dumps(env)))
            ids.add(bid)
        if len(pending) > PENDING_MAX:
            del pending[PENDING_MAX:]
        self.save_state()

    def _mark_sent(self, batch_id):
        self._remove_pending(batch_id)
        sent = self._sent()
        if batch_id not in sent:
            sent.append(batch_id)
        if len(sent) > SENT_MAX:
            del sent[:-SENT_MAX]
        self.save_state()

    def _remove_pending(self, batch_id):
        pending = self._pending()
        self.state["pending_batches"] = [b for b in pending if b.get("batch_id") != batch_id]

    # ---- control ---------------------------------------------------------
    def control_once(self):
        try:
            doc = api_get(self.cloud, FLOW_CONTROL_PATH, self.token, self.timeout)
        except urllib.error.HTTPError as exc:
            self.control = None
            if exc.code == 401:
                self._stop_and_clear("unauthorized")
                log("control_unauthorized stop_fetch=1")
                return "unauthorized"
            log("control_http status=%d" % int(exc.code))
        except Exception as exc:  # noqa: BLE001
            # Transient control error: clear cached doc so no stale gate applies.
            self.control = None
            log("control_error %s" % type(exc).__name__)
        else:
            valid = (isinstance(doc, dict) and
                     isinstance(doc.get("collector_id"), str) and
                     bool(doc.get("collector_id")) and
                     doc.get("max_body_bytes") == MAX_BODY_BYTES and
                     isinstance(doc.get("enabled"), bool) and
                     isinstance(doc.get("is_trading_day"), bool) and
                     isinstance(doc.get("trade_date"), str) and
                     isinstance(doc.get("control_revision"), int) and
                     isinstance(doc.get("stock_universe"), list))
            if not valid:
                self.control = None
                log("control_contract_mismatch")
            else:
                prev_rev = self.state.get("last_control_revision")
                self.state["last_control_ok_at"] = time.time()
                self.state["last_control_revision"] = doc.get("control_revision")
                self.state["enabled_cache"] = bool(doc.get("enabled"))
                self.state["trade_date"] = str(doc.get("trade_date") or "")
                self.control = doc
                if prev_rev != doc.get("control_revision"):
                    log("control revision=%s enabled=%s trading=%s" % (
                        doc.get("control_revision"), bool(doc.get("enabled")),
                        bool(doc.get("is_trading_day"))))
                self.save_state()
                return "ok"
        last = float(self.state.get("last_control_ok_at") or 0)
        if last == 0 or time.time() - last > 300:
            log("control_stale stop_fetch=1")
            self.control = None
        return "retry"

    def _stop_and_clear(self, reason):
        """Clear unsent queue and in-memory cycle on auth/disable stop."""
        self.stop_reason = reason
        dropped = len(self._pending())
        self._intraday_cycle = None
        self.state["pending_batches"] = []
        lr = self.state.get("last_result")
        if isinstance(lr, dict) and lr.get("stage") in ("final_market_ok", "final_ready", "stock_queued"):
            self.state.pop("last_result", None)
        self.save_state()
        return dropped

    # ---- window / state cleanup -----------------------------------------
    def window_key(self):
        day = str((self.control or {}).get("trade_date") or self.state.get("trade_date") or "")
        idx = window_index(self._now(), self.cfg.get("run_windows"))
        return "%s|w%d" % (day, idx)

    def cleanup_window(self):
        key = self.window_key()
        if self.state.get("window_key") != key:
            dropped = len(self._pending())
            self._intraday_cycle = None
            self.state["pending_batches"] = []
            self.state["window_key"] = key
            self.save_state()
            log("window_key=%s pending_cleared=%d" % (key, dropped))

    # ---- parsing / batch builders ---------------------------------------
    def _market_env(self, phase, today, snapshot_id=None, batch_id=None):
        payload = flow_proxy.fetch_fflow_now("1.000001", 1, 0)
        if not _payload_ok(payload):
            raise RuntimeError("fflow_upstream")
        flow = parse_fflow_row(payload, today)
        if flow is None:
            raise RuntimeError("fflow_no_today_row")
        env = {
            "batch_id": batch_id or new_ids("b"),
            "snapshot_id": snapshot_id or new_ids("s"),
            "kind": "market", "phase": phase, "trade_date": today,
            "seq": 0, "is_last": True,
            "payload": {"flow": {
                "date": flow["date"], "main_net": flow["main_net"],
                "main_pct": flow["main_pct"], "small_net": flow["small_net"],
                "medium_net": flow["medium_net"], "large_net": flow["large_net"],
                "super_large_net": flow["super_large_net"],
            }},
        }
        return env

    def build_market(self, phase, today, snapshot_id=None, batch_id=None):
        return [self._market_env(phase, today, snapshot_id, batch_id)]

    # Fetch full sector list pages and check expected total consistency.
    def _fetch_sector_rows(self):
        rows = []
        seen = set()
        total = 0
        page = 1
        while page <= SECTOR_MAX_PAGES:
            payload = flow_proxy.fetch_clist_now(SECTOR_FS, SECTOR_FIELDS, page, SECTOR_PAGE_SIZE)
            if not _payload_ok(payload):
                raise RuntimeError("clist_upstream")
            got, page_total = parse_sector_rows(payload)
            if page_total > 0:
                if total == 0:
                    total = page_total
                elif page_total != total:
                    raise RuntimeError("clist_total_changed")
            if not got:
                if page == 1:
                    raise RuntimeError("clist_empty")
                break
            for row in got:
                if row["code"] not in seen:
                    seen.add(row["code"])
                    rows.append(row)
            if total and len(rows) >= total:
                break
            if total == 0 and len(got) < SECTOR_PAGE_SIZE:
                break
            page += 1
        if not rows:
            raise RuntimeError("clist_empty")
        if total and len(rows) != total:
            raise RuntimeError("clist_incomplete len=%d total=%d" % (len(rows), total))
        expected = total or len(rows)
        return rows, expected

    def _sector_env(self, phase, today, snapshot_id=None, batch_id=None):
        rows, expected = self._fetch_sector_rows()
        env = {
            "batch_id": batch_id or new_ids("b"),
            "snapshot_id": snapshot_id or new_ids("s"),
            "kind": "sector", "phase": phase, "trade_date": today,
            "seq": 0, "is_last": True,
            "payload": {"expected_total": expected, "sectors": rows},
        }
        return env

    def _sector_envs(self, phase, today, snapshot_id=None, batch_ids=None):
        """Build sector envelopes sharded by stock_batch_target_bytes.

        Server contract: batches share snapshot_id/expected_total, have contiguous
        seq from 0 and is_last on the final batch; rows are disjoint across batches.
        """
        rows, expected = self._fetch_sector_rows()
        snap_id = snapshot_id or new_ids("s")
        target = int(self.cfg.get("stock_batch_target_bytes", STOCK_BATCH_TARGET_BYTES))
        if target <= 0 or target > MAX_BODY_BYTES:
            target = STOCK_BATCH_TARGET_BYTES
        ids = list(batch_ids) if isinstance(batch_ids, (list, tuple)) else []

        def make_env(batch_rows, seq, is_last, batch_id):
            return {
                "batch_id": batch_id,
                "snapshot_id": snap_id,
                "kind": "sector", "phase": phase, "trade_date": today,
                "seq": seq, "is_last": bool(is_last),
                "payload": {"expected_total": expected, "sectors": [dict(r) for r in batch_rows]},
            }

        # Split rows into envelopes sized by the configured byte target.
        batches = []
        cur = []
        seq = 0
        for row in rows:
            if cur:
                bid = self._stock_placeholder(seq)
                trial = make_env(cur + [row], seq, False, bid)
                if envelope_bytes(trial) > target:
                    bid = ids[seq] if seq < len(ids) else new_ids("b")
                    batches.append(make_env(cur, seq, False, bid))
                    seq += 1
                    cur = []
            cur.append(row)
        bid = ids[seq] if seq < len(ids) else new_ids("b")
        batches.append(make_env(cur, seq, True, bid))
        return batches

    def build_sector(self, phase, today, snapshot_id=None, batch_id=None):
        return self._sector_envs(phase, today, snapshot_id, [batch_id] if batch_id else None)

    # Build one stock batch envelope with fixed 6-key progress projection.
    def _stock_env(self, today, snapshot_id, seq, rows, is_last, progress, batch_id):
        prog = progress if isinstance(progress, dict) else {}
        clean_prog = {
            "codes_total": int(prog.get("codes_total") or 0),
            "codes_no_data": int(prog.get("codes_no_data") or 0),
            "codes_error": int(prog.get("codes_error") or 0),
            "skipped_bse": int(prog.get("skipped_bse") or 0),
            "elapsed_sec": max(0.0, float(prog.get("elapsed_sec") or 0.0)),
            "aborted_reason": str(prog.get("aborted_reason") or "")[:200],
        }
        return {
            "batch_id": batch_id or new_ids("b"),
            "snapshot_id": snapshot_id,
            "kind": "stock", "phase": "final", "trade_date": today,
            "seq": seq, "is_last": bool(is_last),
            "payload": {"rows": [dict(r) for r in rows]},
            "progress": clean_prog,
        }

    def _stock_placeholder(self, seq):
        return "b_" + ("0" * 24)

    def build_stock_batches(self, today, started, progress, snapshot_id=None, codes=None):
        """Build stock batches <= stock_batch_target_bytes; each batch owns its progress."""
        raw_codes = codes if codes is not None else (self.control or {}).get("stock_universe") or []
        if not isinstance(raw_codes, list):
            raw_codes = []
        clean = []
        seen = set()
        skipped_bse = 0
        for raw in raw_codes:
            code = str(raw or "").strip().upper()
            if not code or code in seen:
                continue
            seen.add(code)
            if is_bse_code(code):
                skipped_bse += 1
                continue
            clean.append(code)
        clean.sort()
        progress["codes_total"] = len(clean)
        progress["codes_no_data"] = 0
        progress["codes_error"] = 0
        progress["skipped_bse"] = skipped_bse
        progress["elapsed_sec"] = 0.0
        progress["aborted_reason"] = ""
        if not clean:
            raise RuntimeError("stock_universe_empty")
        target = int(self.cfg.get("stock_batch_target_bytes", STOCK_BATCH_TARGET_BYTES))
        if target <= 0 or target > MAX_BODY_BYTES:
            target = STOCK_BATCH_TARGET_BYTES
        snap_id = snapshot_id or new_ids("s")
        batches = []
        rows = []
        seq = 0
        consecutive = 0
        abort_limit = int(self.cfg.get("consecutive_fetch_error_abort", 20))

        def touch_elapsed():
            try:
                elapsed = max(0.0, time.time() - float(started or time.time()))
            except (TypeError, ValueError, OverflowError):
                elapsed = 0.0
            if elapsed > float(progress.get("elapsed_sec") or 0):
                progress["elapsed_sec"] = elapsed

        def flush(is_last=False):
            nonlocal rows, seq
            touch_elapsed()
            env = self._stock_env(today, snap_id, seq, rows, is_last, progress, None)
            batches.append(env)
            seq += 1
            rows = []

        # Iterate candidate codes; honor 16:30 deadline and consecutive-error abort.
        for code in clean:
            if self._now().strftime("%H:%M") >= "16:30" and not progress["aborted_reason"]:
                progress["aborted_reason"] = "window_deadline"
                break
            if abort_limit > 0 and consecutive >= abort_limit and not progress["aborted_reason"]:
                progress["aborted_reason"] = "upstream_unavailable"
                break
            secid = secid_for_code(code)
            if secid is None:
                progress["codes_error"] += 1
                consecutive += 1
            else:
                try:
                    payload = flow_proxy.fetch_fflow_now(secid, 101, 0)
                    flow, status = classify_fflow_row(payload, today)
                except Exception:  # noqa: BLE001
                    # Single-code fetch failure counts toward consecutive error abort.
                    flow, status = None, "error"
                if status == "ok":
                    consecutive = 0
                    row = {
                        "ts_code": code, "trade_date": today,
                        "main_net": flow["main_net"], "main_pct": flow["main_pct"],
                        "amount": derive_stock_amount(flow["main_net"], flow["main_pct"]),
                        "small_net": flow["small_net"],
                        "medium_net": flow["medium_net"], "large_net": flow["large_net"],
                        "super_large_net": flow["super_large_net"],
                    }
                    touch_elapsed()
                    trial = self._stock_env(today, snap_id, seq, rows + [row], False,
                                            progress, self._stock_placeholder(seq))
                    if rows and envelope_bytes(trial) > target:
                        flush(False)
                    rows.append(row)
                elif status == "no_data":
                    progress["codes_no_data"] += 1
                    consecutive = 0
                else:
                    progress["codes_error"] += 1
                    consecutive += 1
            if abort_limit > 0 and consecutive >= abort_limit and not progress["aborted_reason"]:
                progress["aborted_reason"] = "upstream_unavailable"
                break
        touch_elapsed()
        if rows or not batches:
            flush(True)
        else:
            batches[-1]["is_last"] = True
            batches[-1]["progress"] = dict(progress)
        if progress["aborted_reason"]:
            log("stock_aborted reason=%s seq_last=%d codes_error=%d" % (
                progress["aborted_reason"], len(batches) - 1, progress["codes_error"]))
        return batches

    # ---- upload / pending ------------------------------------------------
    def _upload_batch(self, env):
        budget = float(self.cfg.get("upload_retry_budget_sec", 30.0))
        start = time.time()
        backoff = 1.0
        attempts = 0
        while True:
            attempts += 1
            try:
                status, body = api_post(self.cloud, FLOW_INGEST_PATH, self.token, env, self.timeout)
            except ValueError as exc:
                log("batch_bytes_reject err=%s" % str(exc)[:80])
                return "rejected"
            except Exception as exc:  # noqa: BLE001
                # Network error retries with bounded exponential backoff inside budget.
                log("batch_network_error %s attempt=%d" % (type(exc).__name__, attempts))
                status, body = 0, {}
            if status == 200 and isinstance(body, dict) and body.get("ok") is True:
                log("batch_ok kind=%s seq=%s duplicate=%s complete=%s" % (
                    env.get("kind"), env.get("seq"), body.get("duplicate"), body.get("complete")))
                return "ok"
            if status == 401:
                log("batch_stop status=401")
                return "unauthorized"
            if status == 403:
                log("batch_stop status=403 error=%s" % ((body or {}).get("error") if isinstance(body, dict) else "http_error"))
                return "disabled"
            if status == 409:
                log("batch_abort conflict=%s" % ((body or {}).get("error") if isinstance(body, dict) else "http_error"))
                return "conflict"
            if status == 0 or status >= 500 or status == 200:
                elapsed = time.time() - start
                if elapsed >= budget or attempts >= 12:
                    log("batch_defer status=%s attempts=%d" % (status, attempts))
                    return "defer"
                delay = min(backoff, 30.0, max(0.0, budget - elapsed))
                if delay > 0:
                    time.sleep(delay)
                backoff = min(backoff * 2.0, 30.0)
                continue
            log("batch_reject status=%d error=%s" % (
                status, (body or {}).get("error") if isinstance(body, dict) else "http_error"))
            return "rejected"

    def upload(self, env):
        """Public single upload helper: True only when accepted (200/duplicate)."""
        res = self._upload_batch(env)
        return res == "ok"

    def _clear_pending(self):
        self.state["pending_batches"] = []
        self.save_state()

    # Flush queued batches in order; defer keeps pending, conflict/reject clears.
    def _flush_pending(self):
        pending = list(self._pending())
        if not pending:
            return "ok"
        sent = set(self._sent())
        for env in pending:
            bid = env.get("batch_id")
            if bid in sent:
                self._remove_pending(bid)
                self.save_state()
                continue
            res = self._upload_batch(env)
            if res == "ok":
                self._mark_sent(bid)
                continue
            if res == "defer":
                self.save_state()
                log("pending_kept n=%d" % len(self._pending()))
                return "defer"
            if res in ("conflict", "rejected"):
                log("round_abort status=%s" % res)
                self._clear_pending()
                self.stop_reason = res
                return res
            if res in ("unauthorized", "disabled"):
                self._stop_and_clear(res)
                return res
            self._clear_pending()
            return res
        return "ok"

    # ---- rounds ----------------------------------------------------------
    def _intraday_cycle_state(self):
        cyc = self._intraday_cycle
        if not isinstance(cyc, dict):
            cyc = {}
        m = cyc.get("market")
        if isinstance(m, (tuple, list)) and len(m) == 2:
            m = {"batch_id": m[0], "snapshot_id": m[1]}
        elif not isinstance(m, dict):
            m = {"batch_id": new_ids("b"), "snapshot_id": new_ids("s")}
        m = {"batch_id": m.get("batch_id") or new_ids("b"),
             "snapshot_id": m.get("snapshot_id") or new_ids("s")}
        s = cyc.get("sector")
        if isinstance(s, (tuple, list)) and len(s) == 2:
            s = {"snapshot_id": s[1]}
        elif not isinstance(s, dict):
            s = {"snapshot_id": new_ids("s")}
        s = {"snapshot_id": s.get("snapshot_id") or new_ids("s")}
        self._intraday_cycle = {"market": m, "sector": s}
        return self._intraday_cycle

    def _intraday_envelopes(self, today):
        cyc = self._intraday_cycle_state()
        m = self._market_env("intraday", today, cyc["market"]["snapshot_id"],
                             cyc["market"]["batch_id"])
        s = self._sector_envs("intraday", today, cyc["sector"]["snapshot_id"])
        return [m] + s

    # Fetch market and sector legs independently; one leg failing must not
    # block uploading the other leg.
    def run_intraday(self, today):
        if self._pending():
            res = self._flush_pending()
            if res == "ok" or res in ("conflict", "rejected"):
                self._intraday_cycle = None
            return res
        cyc = self._intraday_cycle_state()
        envs = []
        sent_kinds = []
        leg_errors = []
        try:
            m = self._market_env("intraday", today, cyc["market"]["snapshot_id"],
                                 cyc["market"]["batch_id"])
            envs.append(m)
            sent_kinds.append("market")
        except Exception as exc:  # noqa: BLE001
            leg_errors.append("market:%s" % type(exc).__name__)
        try:
            sectors = self._sector_envs("intraday", today, cyc["sector"]["snapshot_id"])
            envs.extend(sectors)
            sent_kinds.append("sector")
        except Exception as exc:  # noqa: BLE001
            # Record the sector leg error only; market leg is still uploaded.
            leg_errors.append("sector:%s" % type(exc).__name__)
        if leg_errors:
            self.consecutive_errors += 1
            log("intraday_fetch_error %s n=%d" % (
                ",".join(leg_errors), self.consecutive_errors))
        else:
            self.consecutive_errors = 0
        if not envs:
            return "fetch_error"
        self._enqueue(envs)
        res = self._flush_pending()
        if res == "ok" or res in ("conflict", "rejected"):
            self._intraday_cycle = None
        if res == "ok":
            log("intraday_sent kind=%s" % ",".join(sent_kinds))
        if res in ("conflict", "rejected", "unauthorized", "disabled"):
            return res
        if leg_errors:
            return "fetch_error"
        return res

    # Write final stock result locally; cloud transaction owns success marker.
    def _finalize_stock(self, key, prog, codes_ok):
        total = int(prog.get("codes_total") or 0)
        no_data = int(prog.get("codes_no_data") or 0)
        errors = int(prog.get("codes_error") or 0)
        aborted = str(prog.get("aborted_reason") or "")
        cov = 0.0 if total <= 0 else max(0.0, min(100.0, float(codes_ok) / total * 100.0))
        if int(codes_ok) == 0:
            status = "failed"
        elif errors > 0 or cov < 80.0 or aborted:
            status = "partial"
        else:
            status = "ok"
        result = {
            "stage": "done", "window_key": key, "status": status,
            "codes_total": total, "codes_ok": int(codes_ok),
            "codes_no_data": no_data, "codes_error": errors,
            "coverage_pct": round(cov, 2), "aborted_reason": aborted,
        }
        self.state["last_result"] = result
        self.save_state()
        log("final_done status=%s codes_ok=%d/%d marker_writer=cloud" % (
            status, int(codes_ok), total))
        return result

    # Idempotent final round: flush pending, upload market/sector once, then stock.
    def run_final(self, today):
        key = self.window_key()
        lr = self.state.get("last_result")
        lr_key = lr.get("window_key") if isinstance(lr, dict) else None
        stage = lr.get("stage") if isinstance(lr, dict) else None
        if lr_key == key and stage == "done":
            log("final already_done status=%s" % lr.get("status"))
            return "done"
        if lr_key == key and stage == "stock_queued":
            res = self._flush_pending()
            if res in ("conflict", "rejected"):
                self.state["last_result"] = {"stage": "final_ready", "window_key": key}
                self.save_state()
            if res != "ok":
                return res
            prog = lr.get("progress") or {}
            self._finalize_stock(key, prog, int(lr.get("codes_ok") or 0))
            return "done"
        # Flush deferred final market/sector batches from a prior attempt; remember
        # which half completed so retries never upload a second final snapshot.
        pending = list(self._pending())
        if pending:
            kinds = {str(b.get("kind") or "") for b in pending if isinstance(b, dict)}
            res = self._flush_pending()
            if res != "ok":
                return res
            if lr_key != key:
                lr_key, stage = key, ""
            if "market" in kinds and stage not in ("final_ready", "stock_queued"):
                stage = "final_market_ok"
            if "sector" in kinds:
                stage = "final_ready"
            if stage in ("final_market_ok", "final_ready"):
                self.state["last_result"] = {"stage": stage, "window_key": key}
                self.save_state()
        if not (lr_key == key and stage in ("final_market_ok", "final_ready", "stock_queued")):
            try:
                m = self._market_env("final", today)
            except Exception as exc:  # noqa: BLE001
                log("final_market_error %s" % type(exc).__name__)
                return "fetch_error"
            self._enqueue([m])
            res = self._flush_pending()
            if res != "ok":
                return res
            self.state["last_result"] = {"stage": "final_market_ok", "window_key": key}
            self.save_state()
            lr_key, stage = key, "final_market_ok"
        if not (lr_key == key and stage in ("final_ready", "stock_queued")):
            try:
                s_envs = self._sector_envs("final", today)
            except Exception as exc:  # noqa: BLE001
                # Sector fetch failure ends round without uploading partial final state.
                log("final_sector_error %s" % type(exc).__name__)
                return "fetch_error"
            self._enqueue(s_envs)
            res = self._flush_pending()
            if res != "ok":
                return res
            self.state["last_result"] = {"stage": "final_ready", "window_key": key}
            self.save_state()
        if not (self.control and isinstance(self.control.get("stock_universe"), list) and
                self.control.get("stock_universe")):
            log("stock_universe_empty")
            return "fetch_error"
        progress = {
            "codes_total": 0, "codes_no_data": 0, "codes_error": 0,
            "skipped_bse": 0, "elapsed_sec": 0.0, "aborted_reason": "",
        }
        started = time.time()
        try:
            batches = self.build_stock_batches(today, started, progress)
        except Exception as exc:  # noqa: BLE001
            # Stock batch build failure ends round before queueing any stock batch.
            log("stock_build_error %s" % type(exc).__name__)
            return "fetch_error"
        codes_ok = sum(len(b.get("payload", {}).get("rows") or []) for b in batches)
        self.state["last_result"] = {
            "stage": "stock_queued", "window_key": key,
            "progress": dict(progress), "codes_ok": codes_ok,
        }
        self._enqueue(batches)
        self.save_state()
        res = self._flush_pending()
        if res in ("conflict", "rejected"):
            self.state["last_result"] = {"stage": "final_ready", "window_key": key}
            self.save_state()
            return res
        if res != "ok":
            return res
        self._finalize_stock(key, progress, codes_ok)
        return "done"

    # ---- dry run ---------------------------------------------------------
    def run_dry(self):
        status = self.control_once()
        if status != "ok":
            log("FLOW_COLLECTOR_DRYRUN kind=control rows=0 batch_bytes=0")
            return 0 if status != "unauthorized" else 1
        ctrl = self.control or {}
        today = str(ctrl.get("trade_date") or "")
        if not ctrl.get("is_trading_day"):
            log("FLOW_COLLECTOR_DRYRUN kind=control rows=0 batch_bytes=0 trading=0")
            return 0
        try:
            m = self._market_env("intraday", today)
            log("FLOW_COLLECTOR_DRYRUN kind=market rows=1 batch_bytes=%d" % envelope_bytes(m))
        except Exception as exc:  # noqa: BLE001
            log("FLOW_COLLECTOR_DRYRUN kind=market rows=0 error=%s" % type(exc).__name__)
        try:
            s_envs = self._sector_envs("intraday", today)
            s_rows = sum(len(e["payload"]["sectors"]) for e in s_envs)
            s_max = max(envelope_bytes(e) for e in s_envs)
            log("FLOW_COLLECTOR_DRYRUN kind=sector rows=%d batch_bytes=%d batches=%d" % (
                s_rows, s_max, len(s_envs)))
        except Exception as exc:  # noqa: BLE001
            log("FLOW_COLLECTOR_DRYRUN kind=sector rows=0 error=%s" % type(exc).__name__)
        return 0

    # ---- main loop -------------------------------------------------------
    def _sleep(self, seconds):
        if seconds > 0:
            time.sleep(seconds)

    # Entry point: dry-run is side-effect free, then window/lock gate.
    def run(self):
        if getattr(self.args, "dry_run", False):
            return self.run_dry()
        now = self._now()
        today = now.strftime("%Y%m%d")
        if not in_window(now, self.cfg.get("run_windows")):
            log("window=outside exit")
            return 0
        if self.state.get("non_trading_skip_date") == today:
            log("non_trading_skip_date=%s exit" % today)
            return 0
        if not self.acquire_lock():
            return 0
        try:
            return self._run_locked()
        finally:
            self.release_lock()

    # Long-lived loop polls control and fetches only during trading windows.
    def _run_locked(self):
        poll = float(self.cfg.get("control_poll_sec", 30))
        interval = float(self.cfg.get("intraday_interval_sec", 60))
        next_data = 0.0
        while True:
            now = self._now()
            if not in_window(now, self.cfg.get("run_windows")):
                log("window=outside exit")
                return 0
            if self.state.get("non_trading_skip_date") == now.strftime("%Y%m%d"):
                log("non_trading_skip_date=%s exit" % self.state.get("non_trading_skip_date"))
                return 0
            st = self.control_once()
            if st == "unauthorized":
                return 1
            if st != "ok":
                if getattr(self.args, "once", False):
                    return 1
                self._sleep(poll)
                continue
            ctrl = self.control or {}
            day = str(ctrl.get("trade_date") or "")
            if not ctrl.get("is_trading_day"):
                if day:
                    self.state["non_trading_skip_date"] = day
                    self.save_state()
                log("is_trading_day=false exit")
                return 0
            if self.state.get("non_trading_skip_date"):
                self.state["non_trading_skip_date"] = ""
            if self.state.get("trade_date") != day:
                self.state["trade_date"] = day
                self.save_state()
            self.cleanup_window()
            if not ctrl.get("enabled"):
                lr = self.state.get("last_result")
                stage_live = isinstance(lr, dict) and lr.get("stage") in (
                    "final_market_ok", "final_ready", "stock_queued")
                dropped = 0
                if self._pending() or self._intraday_cycle is not None or stage_live:
                    dropped = self._stop_and_clear("disabled")
                notice = (ctrl.get("control_revision"), self.window_key())
                if dropped or getattr(self, "_disabled_notice", None) != notice:
                    log("control enabled=0 clear_queue=%d" % dropped)
                    self._disabled_notice = notice
                if getattr(self.args, "once", False):
                    return 0
                self._sleep(poll)
                continue
            self._disabled_notice = None
            hhmm = _hhmm(now)
            final_win = "15:35" <= hhmm <= "16:30"
            if final_win:
                res = self.run_final(day)
                if res == "done":
                    return 0
                if res in ("unauthorized", "conflict", "rejected"):
                    return 1
                if res == "disabled":
                    return 0
                if getattr(self.args, "once", False):
                    return 0 if res in ("defer", "ok") else 1
                self._sleep(poll)
                continue
            in_session = (("09:30" <= hhmm < "11:30") or
                          ("13:00" <= hhmm < "15:00"))
            in_buffer = (("11:30" <= hhmm < "11:35") or
                         ("15:00" <= hhmm < "15:05"))
            if in_session:
                now_ts = time.time()
                if self._pending() or now_ts >= next_data:
                    res = self.run_intraday(day)
                    next_data = time.time() + interval
                    if res in ("unauthorized", "conflict", "rejected"):
                        if getattr(self.args, "once", False):
                            return 1
                        if res == "unauthorized":
                            return 1
                    if res == "disabled":
                        if getattr(self.args, "once", False):
                            return 0
                        self._sleep(poll)
                        continue
                    if getattr(self.args, "once", False):
                        return 0
                self._sleep(min(poll, max(0.5, next_data - time.time())))
                continue
            if in_buffer:
                if self._pending():
                    res = self._flush_pending()
                    if res in ("unauthorized", "conflict", "rejected"):
                        return 1
                    if res == "disabled" and getattr(self.args, "once", False):
                        return 0
                if getattr(self.args, "once", False):
                    return 0
                self._sleep(poll)
                continue
            # pre-session / between session and buffer at window edges
            if getattr(self.args, "once", False):
                return 0
            self._sleep(poll)


def _control_host(cloud_url):
    try:
        u = urlparse(str(cloud_url))
        host = u.hostname or ""
        if u.port:
            host = "%s:%d" % (host, u.port)
        return host
    except ValueError:
        return ""


def main(argv=None):
    raw_argv = list(sys.argv[1:] if argv is None else argv)
    ap = argparse.ArgumentParser(description="FLOW collector (token from file only)")
    ap.add_argument("--config", required=True)
    ap.add_argument("--once", action="store_true")
    ap.add_argument("--dry-run", action="store_true")
    ap.add_argument("--verbose", action="store_true")
    # Reject --token before argparse can report a generic unrecognized argument.
    if any(a == "--token" or a.startswith("--token=") for a in raw_argv):
        ap.error("--token is not allowed; configure token_file instead")
    args = ap.parse_args(raw_argv)
    try:
        cfg = load_config(args.config)
    except Exception as exc:  # noqa: BLE001
        log("config_error %s" % type(exc).__name__)
        return 2
    host = _control_host(cfg.get("cloud_url", ""))
    try:
        token = read_token(cfg["token_file"])
    except Exception:  # noqa: BLE001
        log("token_present=0 control_host=%s" % host)
        return 2
    log("token_present=1 control_host=%s" % host)
    collector = Collector(cfg, token, args, None, now_fn=bj_now)
    try:
        return collector.run()
    except Exception as exc:  # noqa: BLE001
        log("fatal %s" % type(exc).__name__)
        return 1


if __name__ == "__main__":
    sys.exit(main())
