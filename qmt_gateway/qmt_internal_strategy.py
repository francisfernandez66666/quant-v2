#!/usr/bin/env python3 -*- coding: utf-8 -*-
"""qmt_internal_strategy -- the QMT BUILT-IN strategy that trades on the box.
Carrier decision (owner, 2026-11-04): after the broker's 11-05 ban, the only
automated execution path still inside the broker's own exemption is a strategy
whose signals are produced entirely INSIDE QMT and never talk to the outside
world. So the trading brain of a physical box lives here, in the built-in
strategy, while the ordinary local process (qmt_gateway/local_executor.py) is
demoted to delivery, reading-back and reporting -- it does not place orders.
---------------------------------------------------------------------------
WHAT THIS FILE MAY NOT DO (the broker rule, not a style preference)
---------------------------------------------------------------------------
  * no local file read or write -- including logs, sqlite, JSON config;
  * no network at all: no HTTP/TCP/UDP, not even to localhost;
  * therefore: no imports beyond the standard names the sandbox itself allows,
    and every threshold arrives BAKED into the PARAMS block below.
Consequences that are easy to get wrong and are encoded here on purpose:
  1. IDEMPOTENCY HAS ONE SOURCE: the counter's own same-day ORDER table, read
     with get_trade_detail_data, matched by the short code inside the order
     remark. There is no local journal to fall back on -- if that table cannot
     be read, this round places NOTHING (fail closed: rather skip a trade than
     send the same intent twice).
  2. VERSION SELF-PROOF rides in the remark ("<version>-<short code>"). A
     strategy that cannot reach the network cannot phone home, so "is today's
     build actually running?" is answered by tomorrow's exported order list.
     The local delivery process reads that back and stops auto-updating when
     the version it sees is not the one it installed.
  3. TRADING CALENDAR cannot be read from a file either: the closed-day list is
     baked into PARAMS by the builder (the decision side owns the calendar).
  4. RISK CAPS live here, not outside: the decision side can no longer see the
     intraday state, so per-order amount, daily buy total, remaining quota,
     forbidden windows, the shared place+cancel frequency budget, and the
     suspended / sealed-limit "cannot fill" test all run in this file.
---------------------------------------------------------------------------
HOW THIS FILE IS PRODUCED
---------------------------------------------------------------------------
Do not hand-edit the marker blocks. scripts/build_local_executor.py --target
sandbox assembles this file from three sources and refuses to publish it when
any gate fails:
  * BAKED PARAMS   <- qmt_gateway/local_executor_params.json (single source);
  * SHARED CODE    <- the util + rule + status functions of
                      qmt_gateway/local_executor.py, extracted by AST, so the
                      two carriers can never hold two copies of a threshold;
  * STATUS VOCAB   <- handler.XT_STATUS_CODES and store.TERMINAL_STATUSES,
                      generated into the file at build time (the sandbox cannot
                      import them, but it must not hand-copy them either).
"""
# The only imports this carrier may have: a clock, a digest and math. All are pure computation -- no file, no socket, no process. They used to be MISSING,
# which made the published artifact raise NameError on the first handlebar while all six build gates stayed green: g7 (load smoke) now exists precisely
# because of that shape, and these lines are what it guards. RULE-MATH-20261112: `math` was missing AGAIN in a different shape -- the
# ported rule bodies inlined by the builder (rules_factor.py lineage) call math.log/math.sqrt, but the inline delivers bodies, not imports, so every
# factor_composite / pattern_template call raised NameError and the whole ported-rule layer went silent on the box (live 2026-11-12). One import here
# covers every inlined body; the sandbox cannot import modules itself.
from datetime import datetime, timedelta, timezone
import hashlib
import math
import time
# SELL-OBS-HOTRELOAD 2026-12-18: protocol/IO boundaries of the sell_obs snapshot line. They are NOT trading thresholds, so they live here as module
# constants instead of going through the carrier knob chain.
_SELL_OBS_SNAP_PREFIX = "SELL_OBS_SNAP v=1 "
_SELL_OBS_SNAP_V2_PREFIX = "SELL_OBS_SNAP v=2 "
_SELL_OBS_SNAP_MAX_ENTRIES = 64
_SELL_OBS_SNAP_MAX_CHARS = 4096
# SELL-OBS-SNAPFIX 2026-12-30: physical log lines are split into <=112-char SOBF fragments
# (each logical snapshot is still <=1024 chars); emit is throttled to 120s unless the
# risk-window signature changes (5s emergency bypass). Protocol constants, not trading knobs.
_SELL_OBS_SNAP_EMIT_MAX_CHARS = 1024
_SELL_OBS_SNAP_CHUNK_MAX_CHARS = 112
_SELL_OBS_SNAP_MIN_EMIT_INTERVAL_SEC = 120
_SELL_OBS_SNAP_RISK_MIN_INTERVAL_SEC = 5
_SELL_OBS_SNAP_FRAG_PREFIX = "SOBF "
_SELL_OBS_SNAP_FRAG_MAX_DATA = 72
_SELL_OBS_SNAP_SAFE_CHARS = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.-"
_SELL_OBS_SNAP_ASCII = ' !"#$%&\'()*+,-./0123456789:;<=>?@ABCDEFGHIJKLMNOPQRSTUVWXYZ[\\]^_`abcdefghijklmnopqrstuvwxyz{|}~'
# RULE-SHADOW-HITS-CLOUD 2026-12-27: protocol constants for the cloud collection marker. Observation only; no imports/IO in the sandbox.
_RULE_SHADOW_HITS_PREFIX = "RULE_SHADOW_HITS v=1 "
_RULE_SHADOW_HITS_MAX_RULES = 16
_RULE_SHADOW_HITS_MAX_CODES = 6
_RULE_SHADOW_HITS_MAX_CHARS = 2048
_RULE_SHADOW_HITS_SAFE_CHARS = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.:-"
_RULE_SHADOW_HITS_CODE_SAFE_CHARS = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.-"
# LIMIT-DOWN-SEAL-GUARD 2026-12-28: shadow-only observation thresholds (never part of any live sealed/open/unknown decision, never baked params).
_LIMIT_DOWN_SHADOW_SEAL_AMT_YUAN = 3000000.0
_LIMIT_DOWN_SHADOW_FLOAT_PCT = 0.5
_LIMIT_DOWN_SHADOW_AMT_RATIO = 0.10
# ==== BAKED PARAMS BEGIN ====
STRATEGY_VERSION = "v00-00000000"
PARAMS = {}
# ==== BAKED PARAMS END ====
# ==== STATUS VOCAB BEGIN ====
# Generated from the gateway's own tables; the sandbox cannot import them.
XT_STATUS_CODES = {}
TERMINAL_STATUSES = ()
# ==== STATUS VOCAB END ====
# ==== SHARED CODE BEGIN ====
# ==== SHARED CODE END ====
# ==== PORTED RULES BEGIN ====
# The ported rule modules are inlined here by scripts/build_local_executor.py. A built-in strategy is one file with no import statement available, so the
# bodies -- not an import -- are the only correct delivery, and the builder refuses the build when a module named in params is missing on disk (a strategy
# that silently runs with half its rules is worse than one that fails to load).
_PORTED_RULES = {}
_PORTED_INLINE = {}
# Knob ledger (module -> params keys that module declares it reads), baked by the builder from each module's own *_PARAM_KEYS list. The build refuses to publish
# while a declared knob has no value in PARAMS: a rule that cannot read its threshold is not "quiet today", it raises on the first call that reaches it.
_PORTED_KNOBS = {}
# ==== PORTED RULES END ==== ---------------------------------------------------------------------------
# SANDBOX ADAPTER: counter access, the round loop, and the QMT entry points. ---------------------------------------------------------------------------
# In-process memory only. It is a CACHE, never the source of truth: everything in here is rebuilt from the counter on every round, and a restart simply
# loses the cache (the counter is what proves what was already sent).
_STATE = {
    "acct": "",
    "acct_ok": False,
    "acct_type": "",
    "last_round": 0.0,
    "ops": [],          # [epoch, ...] of place/cancel attempts this session
    "cancel_tried": [],  # order ids already cancelled this session (see below)
    "warned": {},
    # 2026-11-10 rebuild (PLAN_CARRIER_RISK_REBUILD section 1.3): the counter ORDER table alone is a SECONDS-late idempotency source, which is how the
    # same intent was re-sent in the open window. Every successful place now registers HERE immediately, and buys are deduped per (day, symbol) too:
    # one buy intent per symbol per day, regardless of short code.
    "sent": set(),       # {(day, symbol, short_code), ...} placed this session
    "buy_intents": set(),  # {(day, symbol), ...} buy intents sent this session
    "buy_amounts": {},   # {(day, symbol): amount} session buy total per symbol
    "buy_seen": {},      # {symbol: [epoch, ...]} Q1 confirm-window rounds
    "buy_seen_day": "",
    "buy_seen_gen": {},  # {symbol: int} scan generation that last observed a buy signal
    "buy_scan_gen": 0,   # monotonic full-scan pass generation (reset is generation-based)
    "buy_intent": {},    # {symbol: "new"|"add"|"both"} shared buy-side intent
    # SELL-BASIS-FREEZE 2026-11-23: {symbol: {"day", "cost", "qty"}}. The counter re-costs the REMAINING shares after every sell (it folds the realized loss
    # into them), so the -4% trim itself moves the -7% clear line. The ladder measures against the cost we actually paid; a reduce freezes it.
    "basis": {},
    "basis_day": "",
    # SELL-OBS-WINDOW 2026-11-23: {(day, symbol, kind): {"since", "rounds"}}. A sell trigger must hold for N rounds and S seconds before firing; the
    # dict resets on day change so no clock survives overnight.
    "sell_obs": {},
    "sell_obs_day": "",
    # SELL-OBS-HOTRELOAD 2026-12-18: ephemeral snapshot bookkeeping. These three keys are process-local only and are never persisted or sent to the cloud.
    "sell_obs_restore_day": "",
    "sell_obs_snap_body": "",
    "sell_obs_snap_at": 0.0,
    "sell_obs_snap_emitted": False,
    "sell_obs_snap_risk": "",
    # BUY-RETRY-GATE 2026-11-23: {(day, symbol): {"n": attempts, "price": last limit}}. A cancelled-unfilled buy may be re-sent, but only at a lower price
    # and only `buy_retry_max_per_day` times (see _buy_retry_gate). Deliberately NOT released by _reconcile_session_intents: the cancel must reopen the
    # intent, it must not reopen the same-price loop. This dict is only the in-process half; the counter's own today rows are merged in on every check
    # (_buy_retry_counter), so a carrier reload cannot reset the count.
    "buy_tries": {},
    "buy_tries_day": "",
    # 2026-11-26 P1: {(day, symbol): {"qty", "price", "short", "at"}}. Written the instant a strategic buy is accepted, released only on counter proof.
    # The ORDER table lags by seconds AND can show a row with no size, so it cannot be the only source; session memory alone cannot survive a reload.
    # The merge takes the MAX of the two per symbol (never the sum -- they describe the same ticket).
    "open_buys": {},
    "open_buys_day": "",
    # SIDE-POLICY: {(day, symbol, rule_id): [(epoch, score)]}; only scored left rules qualify.
    "side_left_seen": {},
    "side_policy_last": {},
    # SIGNAL-WATCH 2026-12-16: this round's liveness. shorts/sides/sell_syms are the round snapshot, sig_last is "last computed" (the gone criterion needs
    # it). Day change resets the whole block.
    "live": {"day": "", "at": 0.0, "shorts": set(), "sides": {},
             "sell_syms": set(), "buy_syms": set(), "priced": 0},
    # T P0 (2026-12-19): same-day terminal states for T rounds, process-local. {round_id: {"terminal": ..., "reason": ..., "day": ...}}; cleared on the
    # day rollover so no terminal state can survive overnight. Never persisted.
    "t_sealed": {},
    "t_sealed_day": "",
    "sig_last": {},       # {(day, short_code): epoch}
    "short_side": {},     # {(day, short_code): "buy"/"sell"} -- direction at send time
    # STOP-LOSS-RISK-ADAPTIVE 2026-12-17: same-day stop/trim placement memory {(day, bare_symbol), ...}. Written only after a successful SL/RD placement;
    # blocks same-day new/add re-entry (t_leg exempt), cleared naturally by day key.
    "stop_fired": set(),
    # DRAGON-UPSTOP-FIX 2026-12-17: per-day instrument board cache. board_meta maps symbol -> {"up": float|None, "down": float|None, "name": str}; a
    # failed read is cached as that empty shape (negative cache) so the API is not retried every round. A new trade day clears the whole cache.
    "board_day": "",
    "board_meta": {},
    # VWAP-PULLBACK-DYNAMIC 2026-12-21: curve cache keyed by day|symbol|scale (negative entries included) and per-day/short/source trace throttle set.
    "vwap_pullback_curves": {},
    "vwap_pullback_logged": set(),
    # VWAP-PULLBACK-SHARED 2026-12-22: per-day read-only _hist_bars cache {"day": YYYYMMDD, "items": {symbol: payload_or_None}}.
    "hist_bars_cache": {},
    # LIMIT-DOWN-SEAL-GUARD 2026-12-28: in-process only seal state keyed (day, bare_symbol) -> {"sealed": bool, "at": epoch, "down": float}.
    "limit_down_seal": {},
    "limit_down_seal_day": "",
    # shadow-only observation counters, reset by UTC+8 day key.
    "limit_down_shadow": {"day": "", "eval": 0, "sealed": 0, "strong": 0,
                          "unsealed": 0},
    # PROTECTIVE-WATERLINE 2026-12-29: frozen episode basis, log throttle and
    # the independent held-protection channel timers/job.
    "protective_basis": {},
    "protective_cost_logged": set(),
    "last_protect_round": 0.0,
    "round_in_flight": False,
    "full_scan_job": None,
    "round_tick_ns": "full",
    "held_protect_log_key": None,
}
def _log(text):
    """Write one line to the terminal's own output window.
    The sandbox has no file and no socket, so the ONLY place a diagnosis can
    go is the client's log pane. Lines are ASCII: a GBK console turns anything
    else into '?' (this exact failure ate two hours on 2026-11-02).
    """
    print("[local_strategy] %s" % (text,))
def _warn_once(key, text):
    if _STATE["warned"].get(key):
        return
    _STATE["warned"][key] = True
    _log("WARN %s" % (text,))
# The four functions the terminal injects for trading, resolved ONCE through bare names. Deliberately no getattr-by-variable and no globals() lookup: the
# build gate (and the person reviewing a file that spends money) must see every
# external name this strategy can call, spelled out. A missing one is recorded
# as None and every caller then declines to act -- "not available" is never reported as "no orders to place".
_SANDBOX_FNS = {}
def _resolve_sandbox_fns():
    if _SANDBOX_FNS:
        return _SANDBOX_FNS
    for key in ("passorder", "cancel", "get_trade_detail_data", "get_account"):
        _SANDBOX_FNS[key] = None
    try:
        _SANDBOX_FNS["passorder"] = passorder  # noqa: F821
    except NameError:
        pass
    try:
        _SANDBOX_FNS["cancel"] = cancel  # noqa: F821
    except NameError:
        pass
    try:
        _SANDBOX_FNS["get_trade_detail_data"] = get_trade_detail_data  # noqa: F821
    except NameError:
        pass
    try:
        _SANDBOX_FNS["get_account"] = get_account  # noqa: F821
    except NameError:
        pass
    return _SANDBOX_FNS
def _fn(key):
    """Return one injected sandbox function, or None when this build lacks it."""
    _resolve_sandbox_fns()
    found = _SANDBOX_FNS.get(key)
    return found if callable(found) else None
# The sandbox has no file and no socket, so the funding account id can only arrive from the client itself (get_account) or be baked into PARAMS by the
# brain-side build (2026-11-09: this QMT build exposes NO get_account, and the retired bridge took its id from a config file the sandbox is forbidden to
# read -- so the baked PARAMS entry is the only reliable path). A candidate is not guessed, it is PROVEN: the pair (account, type) is accepted
# only when the ACCOUNT table returns a real asset row for it -- the bridge's own proof on this box (2026-09-11: rows=1). An empty table proves NOTHING: a
# wrong account id reads empty exactly like a right one, and an empty ORDER table of a wrong account is indistinguishable from "nothing sent today",
# which is the double-order hazard this resolution exists to close. So a candidate that cannot be proven is REJECTED, not defaulted.
_ACCT_TYPES = ("STOCK", "stock", "8", "10")
def _account_candidates():
    """Ordered candidate funding account ids, best guess first."""
    cands = []
    def _add(value):
        value = str(value or "").strip()
        # "__ACCOUNT__" is the unfilled placeholder: it is a literal that would only ever make the counter calls fail, so it is not a candidate.
        if value and not value.startswith("__") and value not in cands:
            cands.append(value)
    # 1) what the client itself reports for this session (absent on this build)
    getter = _fn("get_account")
    if getter:
        for kind in ("stock", "STOCK"):
            try:
                got = getter(kind)
            except Exception:
                continue
            if isinstance(got, (list, tuple)) and got:
                _add(got[0])
            elif isinstance(got, str):
                _add(got)
    # 2) the account baked into PARAMS by the brain-side build
    _add(PARAMS.get("account", ""))
    return cands
def _probe_account(cand, atype):
    """True when this (account, type) pair reads a REAL asset row."""
    gtdd = _fn("get_trade_detail_data")
    if not gtdd:
        return False
    try:
        rows = gtdd(cand, atype, "ACCOUNT")
    except Exception:
        return False
    return bool(rows)
def _account():
    """Resolve the funding account id AND its account type; cache on SUCCESS only.
    A failed resolution is not cached: the ACCOUNT table can be momentarily
    empty while the session is still syncing (the bridge saw exactly that), and
    caching a failure would fail-close the whole day for a 5-second gap. The
    probe is a cheap counter read, so retrying each round is safe.
    """
    if _STATE["acct_ok"]:
        return _STATE["acct"]
    for cand in _account_candidates():
        for atype in _ACCT_TYPES:
            if not _probe_account(cand, atype):
                continue
            _STATE["acct"] = cand
            _STATE["acct_type"] = atype
            _STATE["acct_ok"] = True
            # Only the tail is logged: the full account id is the box's business and does not belong in a log pane.
            _log("account=resolved tail=%s type=%s" % (cand[-4:], atype))
            return cand
    _warn_once("no_acct_proof", "no candidate account reads a real asset row "
               "(candidates=%d); counter tables stay unreadable" %
               len(_account_candidates()))
    return ""
def _counter_rows(table):
    """Read one counter table -> list of raw rows, or None when unreadable.
    None is not "empty". "Empty" is a real answer (nothing on the counter
    today); "None" means we cannot prove anything, and every caller must treat
    the two differently -- the same distinction that keeps the gateway from
    declaring a missing snapshot a cancelled order.
    """
    gtdd = _fn("get_trade_detail_data")
    if not gtdd:
        _warn_once("no_gtdd", "get_trade_detail_data unavailable")
        return None
    acct = _account()
    if not acct:
        # The diagnosis itself (why no candidate was provable) is what _account() already warned once; repeating it here would only
        # duplicate the line every round.
        return None
    kinds = [_STATE["acct_type"]] if _STATE["acct_type"] else ["stock", "STOCK", "8", "10"]
    for kind in kinds:
        try:
            rows = gtdd(acct, kind, table)
        except Exception:
            continue
        if rows is None:
            continue
        _STATE["acct_type"] = kind
        return list(rows)
    return None
def _pick(*values):
    """Return the first value that is actually there (None when none is).
    Why not getattr(row, name) with a loop variable: the build gate g2 demands a
    LITERAL attribute name at every getattr, because this file places orders and
    a reader must be able to see which counter fields it depends on. So callers
    pass explicit getattr(...) results in priority order and this only picks.
    """
    for value in values:
        if value not in (None, ""):
            return value
    return None
def _digits(value):
    """Keep only ASCII digits of a string (no regex, sandbox-allowed)."""
    return "".join(ch for ch in str(value) if ch.isdigit())
def _order_submit_epoch(item):
    """Submit time of one order as epoch SECONDS, or None (unknown => never stale).
    STALE-CANCEL-FIX (owner report 2026-11-17). The counter exposes the submit
    stamp as m_strInsertDate + m_strInsertTime STRINGS (the bridge reads exactly
    this pair -- see qmt_bridge_strategy.embed_orders). The old sandbox code read
    `m_nOrderTime`/`order_time` and float()'d it; this counter never fills that,
    so order_time stayed None -> age stayed None -> the stale test never fired ->
    unfilled buy/sell orders were only ever cleared by the 14:50 close sweep,
    pinning capital all afternoon (the log shows cancelled=[] on EVERY round).
    The sandbox cannot construct a datetime from parts (g2 allows only
    datetime.now), so we build the epoch with pure arithmetic against this
    round's clock: today's Beijing-midnight epoch = now - seconds_of_day(now),
    then add the order's own seconds-of-day. Orders are intraday by the session
    gate, so they share today's date with now -- the result is a correct epoch
    that both cancel_leg and rules_t (now_ts - order_time) consume unchanged. If
    the build hands an epoch-like m_nOrderTime (>1e9) we use it directly.
    Unparseable -> None: unknown age is never guessed "old enough" (fail-safe --
    we may under-cancel but never wrongly cancel a live order).
    """
    n = _pick(getattr(item, "m_nOrderTime", None), getattr(item, "order_time", None))
    try:
        nf = float(n) if n is not None else 0.0
    except (TypeError, ValueError):
        nf = 0.0
    if nf > 1000000000.0:  # already epoch seconds on this counter build
        return nf
    t = _digits(_pick(getattr(item, "m_strInsertTime", None), "") or "")
    if len(t) < 4:
        return None  # no usable submit clock -> unknown age -> never stale
    try:
        hh = int(t[0:2])
        mi = int(t[2:4])
        ss = int(t[4:6]) if len(t) >= 6 else 0
    except (ValueError, TypeError):
        return None
    order_sod = hh * 3600 + mi * 60 + ss  # seconds of day (Beijing wall clock)
    now = _now_ts()
    now_sod = (now + 28800.0) % 86400.0
    midnight = now - now_sod
    return midnight + float(order_sod)
def _int_or(value, default=None):
    """int(value) or default on TypeError/ValueError/None (never raises)."""
    try:
        return int(value)
    except (TypeError, ValueError):
        return default
def _order_side(item, op_buy=23, op_sell=24):
    """One ORDER row's side: "buy" / "sell" / "" when unproven.
    Same enum space the retired bridge proved on this box
    (qmt_bridge_strategy.py:300-390): m_nDirection 48/0=buy 49/1=sell,
    m_nOffsetFlag 48=buy 50=sell, m_nOrderType 23/1101=buy 24/1102=sell.
    Reading the side is what lets pending BUY orders reserve budget without
    charging SELL orders against cash (a sell frees cash, it never spends it).
    An unproven side stays "" and the caller treats it as a buy -- over-
    reserving money is the fail-closed direction.
    """
    votes = set()
    # Build gate g2 forbids getattr(item, <loop variable>): every attribute name
    # must be a literal so a reader can see exactly what this file depends on.
    direction = _int_or(getattr(item, "m_nDirection", None))
    if direction in (0, 48):
        votes.add("buy")
    elif direction in (1, 49, 50):
        votes.add("sell")
    offset = _int_or(getattr(item, "m_nOffsetFlag", None))
    if offset == 48:
        votes.add("buy")
    elif offset == 50:
        votes.add("sell")
    offset_type = _int_or(getattr(item, "offset_type", None))
    if offset_type == 48:
        votes.add("buy")
    elif offset_type == 50:
        votes.add("sell")
    if len(votes) == 1:
        return votes.pop()
    otype = _int_or(getattr(item, "m_nOrderType", None))
    if otype is None:
        otype = _int_or(getattr(item, "order_type", None))
    if otype in (23, 1101) or (otype is not None and otype == op_buy):
        return "buy"
    if otype in (24, 1102) or (otype is not None and otype == op_sell):
        return "sell"
    return ""
def _live_orders():
    """Today's OWN live orders, normalised -> (rows, ok).
    ok=False means the ORDER table could not be read: the caller must then do
    nothing at all. Rows carrying a foreign remark are not returned as our
    strategy orders and are never cancelled by this leg. Readable active
    exposure is retained separately as read-only `external_reserve`; unknown
    side/quantity stays marked unproven so downstream risk gates can abstain.
    2026-11-19 P0: the remark field order was WRONG. The proven shape on this
    counter is m_strRemark (qmt_bridge_strategy.py:714, the bridge that traded
    this account for months); this file asked m_strOrderRemark first and never
    looked at m_strRemark at all. Every ORDER row therefore read remark="",
    short_code_from_remark returned "", and the whole table was dropped as
    "foreign" -- the live log printed `views pos=N ord=0` on all 279 rounds of
    2026-11-19 (101 rounds on 11-18) while five buy orders sat working on the
    counter. Two things died with it: pending buys never reserved any budget
    (target room stayed wide open) and already_sent/stale-cancel had no counter
    evidence at all. `order_raw`/`order_kept` are kept for the next diagnosis:
    raw>0 with kept=0 is a field-name drift, raw=0 is a genuinely empty table.
    """
    raw = _counter_rows("ORDER")
    if raw is None:
        return [], False
    _STATE["order_raw"] = len(raw)
    out = []
    # WQ1/WQ2 (490/491): four-state counter read quality + read-only external
    # pending reserve. A read error (raw is None) already returns ([], False);
    # verified_empty / nonempty_complete / partial are distinguished below.
    read_quality = "verified_empty" if not raw else "nonempty_complete"
    external_reserve = []
    dropped_foreign = 0
    invariant_bad = 0
    codes = XT_STATUS_CODES
    op_buy = _int_or(PARAMS.get("op_type_buy"), 23)
    op_sell = _int_or(PARAMS.get("op_type_sell"), 24)
    for item in raw:
        remark = str(_pick(getattr(item, "m_strRemark", None),
                           getattr(item, "m_strOrderRemark", None),
                           getattr(item, "order_remark", None),
                           getattr(item, "remark", None)) or "")
        short = short_code_from_remark(remark)
        if not short:
            dropped_foreign += 1
            # Foreign / manual order: never ours to cancel, but its readable
            # exposure must not vanish from the account risk view.
            ext_side = _order_side(item, op_buy, op_sell)
            ext_qty = _to_float(_pick(getattr(item, "m_nOrderVolume", None),
                                      getattr(item, "order_volume", None),
                                      getattr(item, "volume", None)), 0.0)
            ext_traded = _to_float(_pick(getattr(item, "m_nVolumeTraded", None),
                                         getattr(item, "traded_volume", None),
                                         getattr(item, "filled_volume", None)), 0.0)
            ext_status, ext_terminal = normalize_order_status(
                _pick(getattr(item, "m_nOrderStatus", None), getattr(item, "order_status", None)),
                codes, TERMINAL_STATUSES)
            if not ext_terminal and (ext_status not in ("cancelled", "rejected", "unknown_terminal")):
                external_reserve.append({
                    "symbol": str(_pick(getattr(item, "m_strInstrumentID", None),
                                        getattr(item, "stock_code", None)) or ""),
                    "side": ext_side,
                    "qty": max(0.0, ext_qty - max(0.0, ext_traded)),
                    "price": _to_float(_pick(getattr(item, "m_dOrderPrice", None),
                                             getattr(item, "m_dPrice", None),
                                             getattr(item, "m_dLimitPrice", None),
                                             getattr(item, "price", None)), 0.0),
                    "unknown": bool(not ext_side or ext_qty <= 0.0),
                    "cancel_allowed": False,
                    "source": "external",
                })
            continue
        status, terminal = normalize_order_status(
            _pick(getattr(item, "m_nOrderStatus", None), getattr(item, "order_status", None)), codes, TERMINAL_STATUSES)
        # 2026-11-19 P0 (live proof, second half): the field families here must match the ONE build that has actually traded this account for months --
        # qmt_bridge_strategy.py:707-715. It reads qty    m_nOrderVolume / order_volume / volume filled m_nVolumeTraded / traded_volume / filled_volume
        #     price  m_dOrderPrice / m_dPrice / price This file asked m_nTradedVolume (not a field on this counter) and
        # m_dLimitPrice. Both came back 0, which is not a harmless readout: a FILLED order then looks exactly like "terminal with zero fill"
        # (cancel_like), so (a) it is dropped from counter_codes and the same short code is re-bought as soon as session memory resets, and (b) its
        # money never counts against the day budget. Observed live: 10:01 FC000034/FC000690 filled 900/1700, then the 10:45 restart re-sent the
        # same two names at 10:46 (100/300) because the filled rows looked cancelled. Fail direction is deliberately "unfilled": an unreadable
        # traded count reserves money it may not need, never spends it twice.
        traded = _to_float(_pick(getattr(item, "m_nVolumeTraded", None),
                                 getattr(item, "traded_volume", None),
                                 getattr(item, "filled_volume", None)), 0.0)
        qty = _to_float(_pick(getattr(item, "m_nOrderVolume", None),
                              getattr(item, "order_volume", None),
                              getattr(item, "volume", None)), 0.0)
        price = _to_float(_pick(getattr(item, "m_dOrderPrice", None),
                                getattr(item, "m_dPrice", None),
                                getattr(item, "m_dLimitPrice", None),
                                getattr(item, "price", None)), 0.0)
        # WQ2: orig_qty = cumulative_traded + leaves_qty. Leaves is derived from
        # a proven orig qty and traded fill; negative or over-total is unknown.
        leaves = None
        qty_proven = False
        if qty > 0.0 and 0.0 <= traded <= qty and not terminal:
            leaves = qty - traded
            qty_proven = True
        elif qty > 0.0 and 0.0 <= traded <= qty and terminal:
            leaves = 0.0
            qty_proven = True
        else:
            invariant_bad += 1
        if (qty <= 0.0 or price <= 0.0 or not _order_side(item, op_buy, op_sell)
                or not qty_proven):
            read_quality = "partial"
        out.append({
            "order_id": str(_pick(getattr(item, "m_strOrderSysID", None), getattr(item, "order_id", None)) or ""),
            "symbol": str(_pick(getattr(item, "m_strInstrumentID", None), getattr(item, "stock_code", None)) or ""),
            "remark": remark,
            "short_code": short,
            "side": _order_side(item, op_buy, op_sell),
            "status": status,
            "terminal": terminal,
            "qty": qty,
            "traded": traded,
            "price": price,
            # 2026-11-26 P0: a freshly accepted order shows up in the ORDER table BEFORE its size fields are populated (live: 000009 at
            # 09:32:44 had a row but reserved nothing). "Read as 0" and "not filled in yet" are the same shape here, and treating it as 0 is
            # the fail-OPEN direction: the next signal then spends the same money. Mark it instead of letting the consumer guess.
            "size_unknown": bool(qty <= 0.0 or price <= 0.0),
            "leaves_qty": leaves,
            "qty_proven": qty_proven,
            "leaves_derived": True,
            "order_time": _order_submit_epoch(item),
            "cancel_like": bool(terminal and traded <= 0.0),
        })
    _STATE["order_kept"] = len(out)
    _STATE["order_read_quality"] = {
        "state": read_quality,
        "raw": len(raw),
        "kept": len(out),
        "dropped_foreign": dropped_foreign,
        "invariant_bad": invariant_bad,
        "external_reserve": external_reserve,
    }
    _log("COUNTER_ORDER_READ v=1 state=%s raw=%d kept=%d foreign=%d bad=%d reserve=%d"
         % (read_quality, len(raw), len(out), dropped_foreign, invariant_bad, len(external_reserve)))
    if raw and out and any(row["size_unknown"] for row in out):
        # 2026-11-26 P0: `kept>0` does NOT mean the sizes are readable. Print the candidate field families once so the next build is a grep.
        first = raw[0]
        _warn_once("order_size_drift",
                   "ORDER row size unreadable: qty=%s/%s/%s price=%s/%s/%s/%s status=%s" % (
                       repr(getattr(first, "m_nOrderVolume", None)),
                       repr(getattr(first, "order_volume", None)),
                       repr(getattr(first, "volume", None)),
                       repr(getattr(first, "m_dOrderPrice", None)),
                       repr(getattr(first, "m_dPrice", None)),
                       repr(getattr(first, "m_dLimitPrice", None)),
                       repr(getattr(first, "price", None)),
                       repr(getattr(first, "m_nOrderStatus", None))))
    if raw and not out:
        # raw rows but not one carries our wire remark: a field-name drift, not an empty table. Print the candidate values once (literal attributes
        # only -- build gate g2 forbids dir()/getattr-with-a-variable) so the next build is a grep instead of another guess.
        first = raw[0]
        _warn_once("order_remark_drift",
                   "ORDER table has %d rows but no remark parsed: m_strRemark=%s "
                   "m_strOrderRemark=%s order_remark=%s remark=%s status=%s" % (
                       len(raw),
                       repr(_pick(getattr(first, "m_strRemark", None))),
                       repr(_pick(getattr(first, "m_strOrderRemark", None))),
                       repr(_pick(getattr(first, "order_remark", None))),
                       repr(_pick(getattr(first, "remark", None))),
                       repr(_pick(getattr(first, "m_nOrderStatus", None),
                                  getattr(first, "order_status", None)))))
    return out, True
def _to_float(value, default):
    try:
        return float(value)
    except (TypeError, ValueError):
        return default
def _t_equity_basis_src(total, macro, stale_sec):
    """F7 2026-11-25: T cap-base equity AND which leg produced it -> (value, src).
    `src` is one of `counter` / `baked` / `none` and is printed on the `t_denom`
    line every round. Reason (plan section 10 F7): 46 of 58 rounds on 2026-11-24
    stopped at `step0 equity_or_holdings_value_unavailable`, and BOTH fallback
    legs existed -- so the missing half was the ATTRIBUTION, not the value.
    Without `src=` a number that came from a stale bake and a number the counter
    really said look the same on the log, and the next fix guesses.
    T-EQUITY-FALLBACK 2026-11-17: this broker's ACCOUNT table does not fill
    m_dBalance intraday, so `total` (from _account_total_asset) is None and
    t_cap_base has no denominator -> T dies all day (no quota denominator).
    Fall back to the outer-brain-baked total_asset in t_macro. Rules:
      * counter reading ALWAYS wins (never override a real number with a bake);
      * the baked value must be positive and carry a non-stale asof_age_sec,
        else return None (fail closed -- never size a T leg off old equity);
      * freshness window is the shared t_regime_stale_sec; a missing age or a
        non-positive window refuses the fallback.
    Pure and independently testable; this is used ONLY for the T ctx, so the
    strategic buy sizing / cash-reserve paths are byte-for-byte untouched.
    """
    if total is not None:
        t = _to_float(total, None)
        if t is not None and t > 0.0:
            return t, "counter"
        return None, "none"
    _macro = macro if isinstance(macro, dict) else {}
    baked = _to_float(_macro.get("total_asset"), None)
    if baked is None or baked <= 0.0:
        _warn_once("t_equity_no_denominator", "no counter equity and no baked total_asset: T stays closed")
        return None, "none"
    window = _to_float(stale_sec, 0.0)
    if window is None or window <= 0.0:
        return None, "none"  # no freshness window -> do not trust a baked number
    age = _to_float(_macro.get("asof_age_sec"), None)
    if age is None:
        _warn_once("t_equity_baked_age", "baked total_asset has no age: fail closed")
        return None, "none"
    if age > window:
        _warn_once("t_equity_baked_stale", "baked total_asset is stale: fail closed")
        return None, "none"
    return baked, "baked"
def _t_equity_basis(total, macro, stale_sec):
    """Value-only face of `_t_equity_basis_src` (the 2026-11-17 callers)."""
    return _t_equity_basis_src(total, macro, stale_sec)[0]
def _positions():
    """{symbol: {qty, cost, can_use, market_value}} or None when unreadable.
    2026-11-10 rebuild: can_use (m_nCanUseVolume, the T+1 sellable qty) and
    market_value (m_dMarketValue) used to be left unread, which blinded both
    the sell chain (no T+1 check) and the concentration buckets (no mark-to-
    market value). Missing optional fields stay None -- callers fail closed
    on None, they never fold it into zero.
    """
    raw = _counter_rows("POSITION")
    if raw is None:
        return None
    out = {}
    for item in raw:
        symbol = str(_pick(getattr(item, "m_strInstrumentID", None), getattr(item, "stock_code", None)) or "")
        if not symbol:
            continue
        # [P1-BOX-POSITION-QTY-MISSING / P1-BOX-CAN-USE-MISSING] Explicit
        # broker zero vs unknown: legacy numeric fields stay for compatibility,
        # while *_known flags let new execution legs fail closed on missing or
        # non-finite core quantity fields.
        raw_qty = _pick(getattr(item, "m_nVolume", None), getattr(item, "volume", None))
        raw_can = _pick(getattr(item, "m_nCanUseVolume", None),
                        getattr(item, "can_use_volume", None))
        qty_val = _to_float(raw_qty, None)
        can_val = _to_float(raw_can, None)
        qty_known = (qty_val is not None and math.isfinite(qty_val) and qty_val >= 0.0)
        can_known = (can_val is not None and math.isfinite(can_val) and can_val >= 0.0)
        out[symbol] = {
            "qty": float(qty_val) if qty_known else 0.0,
            "cost": _to_float(_pick(getattr(item, "m_dOpenPrice", None), getattr(item, "open_price", None)), 0.0),
            "can_use": float(can_val) if can_known else 0.0,
            "market_value": _to_float(_pick(getattr(item, "m_dMarketValue", None),
                                            getattr(item, "market_value", None)), 0.0),
            "qty_known": bool(qty_known),
            "can_use_known": bool(can_known),
        }
    return out
def _deals():
    """Today's fills from the DEAL table, or None when unreadable.
    The day-loss fuse (PARAMS day_loss_limit_pct; 0 = switched OFF) needs
    REALIZED pnl, and realized pnl only exists in fills -- the ORDER table never
    carries it. Field families are probed one by one exactly like the bridge did
    (qmt_bridge_strategy.py embed_trades_rows); direction is resolved by the
    op codes baked in PARAMS, never by one ambiguous enum field.
    """
    raw = _counter_rows("DEAL")
    if raw is None:
        return None
    op_buy = int(PARAMS.get("op_type_buy", 23))
    op_sell = int(PARAMS.get("op_type_sell", 24))
    out = []
    for item in raw:
        symbol = str(_pick(getattr(item, "m_strInstrumentID", None),
                           getattr(item, "stock_code", None),
                           getattr(item, "m_strCode", None)) or "")
        price = _to_float(_pick(getattr(item, "m_dPrice", None), getattr(item, "traded_price", None)), 0.0)
        qty = _to_float(_pick(getattr(item, "m_nVolume", None), getattr(item, "traded_volume", None)), 0.0)
        amount = _to_float(_pick(getattr(item, "m_dTradeAmount", None), getattr(item, "amount", None)), 0.0)
        if amount <= 0.0:
            amount = price * qty
        otype = _to_float(_pick(getattr(item, "m_nOrderType", None), getattr(item, "order_type", None)), 0.0)
        if int(otype) == op_sell:
            side = "sell"
        elif int(otype) == op_buy:
            side = "buy"
        else:
            side = ""
        # 2027-01-02 DAY-LOSS-UNPROVEN: side_known is False when the side enum is
        # unknown or any core numeric field is non-finite (NaN/inf). The day-loss
        # fuse must fail closed on such rows instead of silently skipping them.
        side_known = side in ("buy", "sell") and all(math.isfinite(v) for v in (price, qty, amount))
        if not side_known:
            _warn_once("deal_side_unknown", "DEAL row side/numeric unprovable: otype=%r price=%r qty=%r amount=%r" % (otype, price, qty, amount))
        out.append({"symbol": symbol, "side": side, "price": price, "qty": qty, "amount": amount, "side_known": bool(side_known)})
    return out
def _vwap_of(tick):
    """Session VWAP approximated from the tick's cumulative amount/volume.
    Owner ruling (Q6): this approximation is accepted; volume<=0 or a reading
    that blatantly disagrees with the last price is VWAP MISSING, and a missing
    VWAP skips the buy (the same fail-closed posture as the Go side's
    autoPlaceScaled). Returns (vwap_or_None, reason).
    """
    volume = tick.get("volume")
    amount = tick.get("amount")
    last = tick.get("last_price")
    if not volume or volume <= 0.0 or not amount or amount <= 0.0:
        return None, "vwap_missing"
    vwap = amount / volume
    if not last or last <= 0.0:
        return None, "vwap_missing"
    if vwap < last * float(PARAMS.get("vwap_sanity_lo", 0.5)) or \
            vwap > last * float(PARAMS.get("vwap_sanity_hi", 2.0)):
        # 2026-11-11 owner: consecutive vwap_suspect in round_skips. QMT builds disagree on amount/volume units (volume in lots vs shares, amount in
        # yuan vs wan). Data-driven unit auto-correction: divide by each baked candidate and accept ONLY the value that lands inside the same sanity
        # band (the existing gate arbitrates; nothing is invented). If none lands, keep suspect (fail-closed). Candidates come from PARAMS.
        for mult in PARAMS.get("vwap_unit_candidates") or []:
            try:
                corrected = vwap / float(mult)
            except (TypeError, ZeroDivisionError):
                continue
            if last * float(PARAMS.get("vwap_sanity_lo", 0.5)) <= corrected <= \
                    last * float(PARAMS.get("vwap_sanity_hi", 2.0)):
                return corrected, ""
        return None, "vwap_suspect"
    return vwap, ""
def _risk_reason(symbol):
    """Reject reason when the symbol carries a baked risk tag, else "".
    Q3 final: the static floor (000520 + whatever else the owner bakes) never
    expires, the daily LLM list is baked fresh every morning and is same-day
    valid. A hit is a HARD exclude -- no down-weighting, reason=llm_bearish
    for dynamic rows so the log pane says why.
    """
    head = symbol.split(".")[0]
    for entry in (PARAMS.get("risk_list_static") or []):
        if str(entry).split(".")[0] == head:
            return "static_risk_list"
    for entry in (PARAMS.get("risk_list_dynamic") or []):
        if str(entry).split(".")[0] == head:
            return "llm_bearish"
    return ""
def _buy_confirm_note_intent(symbol, intent):
    """Merge the observed buy intent for `symbol` (new/add/both only)."""
    text = str(intent or "")
    if text not in ("new", "add", "both"):
        return
    book = _STATE.get("buy_intent")
    if not isinstance(book, dict):
        book = {}
        _STATE["buy_intent"] = book
    cur = str(book.get(symbol) or "")
    if not cur or cur == text:
        book[symbol] = text
    else:
        book[symbol] = "both"
def _buy_confirm_record(symbol, now_ts, scan_gen=None):
    """Q1 confirm window, observation half: append one timestamp when allowed.
    Returns (recorded, reason). recorded=False with a reason means the legacy
    window would have refused at this point (missing knobs / restart / gap
    pending) and no timestamp was appended. `_buy_confirm_verdict` then judges
    the observation list, so early observation can record before the gates run
    while the confirmation gate only reads the verdict.
    """
    gap = float(PARAMS.get("buy_confirm_min_gap_sec", 60))
    # 2026-11-26 P2: a ROUND count is not a TIME span. With rounds=2/gap=60 the window closed at 60 s, and 002009 was bought at 14.01 on the second
    # observation of a 40-second-old signal. Require both: N observations AND a real span of at least `span` seconds.
    span = _to_float(PARAMS.get("buy_confirm_min_span_sec"), None)
    reset = _to_float(PARAMS.get("buy_confirm_reset_sec"), None)
    if span is None or reset is None or span <= 0.0 or reset <= 0.0:
        # A missing knob must not silently restore the 60-second window that put 14.01 on the book -- refuse and say so.
        _warn_once("buy_confirm_span", "buy_confirm_min_span_sec/reset_sec missing: buys refused")
        return False, "buy_confirm_span_missing"
    if scan_gen is None:
        scan_gen = _STATE.get("buy_scan_gen")
    try:
        gen = int(scan_gen or 0)
    except (TypeError, ValueError):
        gen = 0
    seen = _STATE["buy_seen"].setdefault(symbol, [])
    # CONFIRM-FIX-20261112: the old code appended EVERY round's timestamp, so with the ~6s round cadence the last two observations were always ~6s
    # apart and gap=60 could never pass -- 67 live intents sat in confirm_gap_pending forever (14:17 box log). Fixed: only record an
    # observation once the gap since the LAST RECORDED one has elapsed; each recorded observation then advances the count.
    # 2026-11-26 P2: the signal dropped off the candidate list -- an old observation is not "persistent observation", so the window restarts
    # instead of counting. This check MUST come before the gap check or a restart reads as "gap pending" and the log lies about why.
    if PARAMS.get("buy_confirm_monotonic_enabled"):
        # monotonic path: new/add share one list; reverse signals never clear it (they are recorded early too).
        # 2026-12-30 SCAN-GEN-RESET: under the sliced full scan a symbol is revisited
        # once per full pass (~6 min > reset=300s). Wall-clock reset therefore
        # cancelled every episode at the first revisit. When a scan generation is
        # known, reset only when an intervening scanned generation did not observe
        # this signal (generation gap > 1); legacy/direct calls keep the time reset.
        gens = _STATE.get("buy_seen_gen")
        if not isinstance(gens, dict):
            gens = {}
            _STATE["buy_seen_gen"] = gens
        if seen:
            if gen > 0:
                raw_last = gens.get(symbol)
                try:
                    last_gen = int(raw_last) if raw_last is not None else None
                except (TypeError, ValueError):
                    last_gen = None
                if last_gen is not None and gen - last_gen > 1:
                    del seen[:]
                    _STATE.setdefault("buy_intent", {}).pop(symbol, None)
                    gens.pop(symbol, None)
                    return False, "confirm_restart"
                if last_gen is None and now_ts - seen[-1] > reset:
                    del seen[:]
                    _STATE.setdefault("buy_intent", {}).pop(symbol, None)
                    return False, "confirm_restart"
            elif now_ts - seen[-1] > reset:
                del seen[:]
                _STATE.setdefault("buy_intent", {}).pop(symbol, None)
                return False, "confirm_restart"
        if seen and now_ts - seen[-1] < gap:
            if gen > 0:
                gens[symbol] = gen
            return False, "confirm_gap_pending"
        seen.append(now_ts)
        if gen > 0:
            gens[symbol] = gen
        # 2026-11-26 P2: the old `del seen[:-rounds]` kept exactly two stamps, so seen[-1]-seen[0] was always one gap and the span could never be reached.
        # Keep everything inside the reset window instead. Under generation-based
        # reset the episode can span several slow passes, so keep its stamps
        # (bounded) instead of pruning the first observation by wall clock.
        if gen > 0:
            seen[:] = seen[-64:]
            return True, ""
        keep_from = now_ts - (reset + span)
        seen[:] = [t for t in seen if t >= keep_from]
        return True, ""
    if seen and now_ts - seen[-1] > reset:
        del seen[:]
        return False, "confirm_restart"
    if seen and now_ts - seen[-1] < gap:
        return False, "confirm_gap_pending"
    seen.append(now_ts)
    # 2026-11-26 P2: the old `del seen[:-rounds]` kept exactly two stamps, so seen[-1]-seen[0] was always one gap and the span could never be reached.
    # Keep everything inside the reset window instead.
    keep_from = now_ts - (reset + span)
    seen[:] = [t for t in seen if t >= keep_from]
    return True, ""
def _buy_confirm_verdict(symbol, now_ts):
    """Q1 confirm window, verdict half: rounds + real span on recorded stamps."""
    rounds = int(PARAMS.get("buy_confirm_rounds", 2))
    span = _to_float(PARAMS.get("buy_confirm_min_span_sec"), None)
    reset = _to_float(PARAMS.get("buy_confirm_reset_sec"), None)
    if span is None or reset is None or span <= 0.0 or reset <= 0.0:
        return False, "buy_confirm_span_missing"
    seen = _STATE["buy_seen"].get(symbol) or []
    if len(seen) < rounds:
        return False, "confirm_rounds_%d_of_%d" % (len(seen), rounds)
    elapsed = seen[-1] - seen[0]
    if elapsed < span:
        # Bucketed to 30 s on purpose: an exact number would mint a new reason
        # string every round, and `round_skips` only prints the top 12 -- the
        # money reasons would be crowded out by this one.
        return False, "confirm_span_%d_of_%d" % (int(elapsed // 30) * 30, int(span))
    return True, ""
def _buy_confirmed(symbol, now_ts):
    """Q1 confirm window: a buy needs N observed rounds spaced >= gap seconds.
    Session memory only -- after a restart the count starts over (better to
    miss an entry than to front-run it). Returns (ok, reason); byte-equivalent
    to the former single function (record then verdict).
    """
    recorded, why = _buy_confirm_record(symbol, now_ts)
    if not recorded:
        return False, why
    return _buy_confirm_verdict(symbol, now_ts)
def _side_left_stable(signal, ctx, now_ts):
    """Require every retained left observation to be strong, stable and fresh."""
    if signal.get("entry_style") != "left":
        return False
    score = _to_float(signal.get("score"), None)
    threshold = _to_float(signal.get("threshold"), None)
    now_ts = _to_float(now_ts, None)
    rule_id = str(signal.get("rule_id") or "")
    day = str(ctx.get("day") or "")
    symbol = str(signal.get("symbol") or ctx.get("symbol") or "")
    if (score is None or threshold is None or now_ts is None or not rule_id or
            not day or not symbol or not math.isfinite(score) or
            not math.isfinite(threshold) or not math.isfinite(now_ts)):
        return False
    # Missing or malformed stability knobs abstain; zero is not a safe default for a gate that can admit an extra buy in a tighten/bear regime.
    try:
        rounds_raw = PARAMS.get("side_left_stable_rounds")
        rounds_float = float(rounds_raw)
        if isinstance(rounds_raw, bool) or not math.isfinite(rounds_float) or not rounds_float.is_integer():
            return False
        rounds = int(rounds_float)
        gap = float(PARAMS.get("side_left_stable_gap_sec"))
        max_drop = float(PARAMS.get("side_left_stable_max_drop"))
        floor = float(PARAMS.get("side_left_score_floor"))
        margin = float(PARAMS.get("side_left_score_margin"))
        freshness = float(PARAMS.get("side_freshness_heartbeat_sec"))
    except (TypeError, ValueError, OverflowError):
        return False
    if (rounds < 1 or not all(math.isfinite(v) and v >= 0.0 for v in
                              (gap, max_drop, floor, margin, freshness))):
        return False
    need = max(floor, threshold + margin)
    key = (day, symbol, rule_id)
    seen = _STATE["side_left_seen"].setdefault(key, [])
    if not isinstance(seen, list):
        return False
    # A rapid repeat is not a new observation and must not bypass a score drop.
    if seen:
        last = seen[-1]
        if not isinstance(last, (tuple, list)) or len(last) != 2:
            return False
        last_ts = _to_float(last[0], None)
        last_score = _to_float(last[1], None)
        if (last_ts is None or last_score is None or not math.isfinite(last_ts) or
                not math.isfinite(last_score) or now_ts < last_ts):
            return False
        # A stale sequence cannot be revived by one new strong score: doing so would pair an hours-old high with the current round and grant L2.
        if now_ts - last_ts > freshness:
            return False
        if now_ts - last_ts < gap:
            if score < need or last_score - score > max_drop:
                return False
        else:
            seen.append((now_ts, score))
            del seen[:-rounds]
    else:
        seen.append((now_ts, score))
        del seen[:-rounds]
    if len(seen) < rounds:
        return False
    for i, item in enumerate(seen):
        if not isinstance(item, (tuple, list)) or len(item) != 2:
            return False
        at = _to_float(item[0], None)
        value = _to_float(item[1], None)
        if at is None or value is None or not math.isfinite(at) or not math.isfinite(value) or value < need:
            return False
        if i > 0:
            prev_at = _to_float(seen[i-1][0], None)
            prev_score = _to_float(seen[i-1][1], None)
            if (prev_at is None or prev_score is None or not math.isfinite(prev_at) or
                    not math.isfinite(prev_score) or at - prev_at < gap or prev_score - value > max_drop):
                return False
    latest_ts = _to_float(seen[-1][0], None)
    return latest_ts is not None and math.isfinite(latest_ts) and now_ts - latest_ts <= freshness
def _go_admitted(kind, rule_id=""):
    """Runtime whitelist check, wired from run_round (GO-ADMIT-WIRING 2026-11-18).
    The 2026-11-10 build shipped this helper with ZERO call sites while its
    docstring already claimed the defect closed -- the audit on 11-18 proved it
    with an AST LOAD-count of []. This is now the REAL single entry: run_round's
    ported-rule loop calls it for every live BUY, and the semantics match
    local_executor.decide_with_modes word for word:
      * rule_id first (factor library signals carry their own fac_* id),
      * kind fallback via the baked strategy_kind_to_go table,
      * factor/pattern prefixed kinds pass through verbatim,
      * an unmappable/unattributable rule is REFUSED -- a rule nobody can
        attribute must never become a live order.
    SELL signals never reach this check (the caller exempts them): the Go
    whitelist gates only the BUY dispatch (scoring_loop.go dispatchLive takes
    buys; exits run the sell-judge/fuse chain), so gating sells here would
    blind every live exit leg.
    """
    go_id = str(rule_id or "")
    if not go_id:
        go_id = (PARAMS.get("strategy_kind_to_go") or {}).get(kind)
    if not go_id:
        if str(kind).startswith(str(PARAMS.get("factor_id_prefix", "fac_"))):
            go_id = kind
        elif str(kind).startswith(str(PARAMS.get("pattern_id_prefix", "pat_"))):
            go_id = kind
    if not go_id:
        return False
    try:
        return bool(rule_strategy_admit(PARAMS, go_id))
    except Exception:  # noqa: BLE001 - an unreadable whitelist refuses, never admits
        return False
def _intent_of(signal, held_qty):
    """Explicit intent tag (owner 11:05 ruling -- never inferred from size).
    position_qty>0 => add, ==0 => new; sell => reduce; a t-prefixed short code
    => t_leg. The min-order-amount gate reads ONLY this tag.
    """
    short = str(signal.get("short_code") or "")
    if short.startswith("t0:") or short.startswith("t:"):
        return "t_leg"
    if signal.get("side") == "sell":
        return "reduce"
    if (held_qty or 0.0) > 0.0:
        return "add"
    return "new"
def _pyramid_add_ok(params, ctx, day, symbol):
    """B1 (2026-12-18): True when this add is an armed pyramid add."""
    if not params.get("add_pyramid_enabled"):
        return False
    arm = float(params.get("add_pyramid_arm_pct") or 0.0)
    max_times = int(params.get("add_pyramid_max_times") or 0)
    size_pct = float(params.get("add_pyramid_size_pct") or 0.0)
    if arm <= 0.0 or max_times <= 0 or size_pct <= 0.0:
        return False
    adds = _STATE.get("pyramid_adds") or {}
    if int(adds.get((day, symbol), 0) or 0) >= max_times:
        return False
    held = _to_float(ctx.get("position_qty"), 0.0)
    cost = _to_float(ctx.get("position_cost"), 0.0)
    last = _to_float(ctx.get("last_price"), 0.0)
    if held <= 0.0 or cost <= 0.0 or last <= 0.0:
        return False
    pnl_pct = (last - cost) / cost * 100.0
    return pnl_pct >= arm
def _prot_fmt(value):
    """Bounded 4-decimal ASCII text for a protective diagnostic number, else '-'."""
    v = _to_float(value, None); return "-" if (v is None or not math.isfinite(v)) else ("%.4f" % float(v))
def _prot_cost_of_ctx(ctx):
    """Frozen protective cost for logging: freeze switch decides the source."""
    if not isinstance(ctx, dict): return None
    if PARAMS.get("protective_cost_freeze_enabled"):
        v = _to_float(ctx.get("protective_cost"), None)
        if v is not None and math.isfinite(v) and v > 0.0: return v
    return ctx.get("position_cost")
def _protective_cost_of(symbol, day, held, tp_plan):
    """Frozen true cost for protective legs; returns (cost, source)."""
    if isinstance(tp_plan, dict):
        replay = _to_float(tp_plan.get("cost"), None)
        if replay is not None and math.isfinite(replay) and replay > 0.0: return replay, "tp_plan"
    held = held if isinstance(held, dict) else {}; qty = _to_float(held.get("qty"), 0.0) or 0.0; cc = _to_float(held.get("cost"), None)
    if cc is not None and (not math.isfinite(cc) or cc <= 0.0): cc = None
    table = _STATE.setdefault("protective_basis", {}); cur = table.get(symbol)
    if qty > 0.0 and isinstance(cur, dict):
        prev_qty = _to_float(cur.get("qty"), 0.0) or 0.0
        if qty > prev_qty and cc is not None: cur["cost"] = cc
        cur["qty"] = qty; cur["day"] = day; cost = _to_float(cur.get("cost"), None)
        if cost is not None and math.isfinite(cost) and cost > 0.0: return cost, "episode"
    if qty > 0.0 and cc is not None: table[symbol] = {"cost": cc, "qty": qty, "day": day}; return cc, "counter"
    return (cc, "counter") if cc is not None else (None, "none")
def _basis_prune(positions):
    """Drop cleared symbols from episode basis caches (freeze switch on only)."""
    if not PARAMS.get("protective_cost_freeze_enabled") or not isinstance(positions, dict): return
    alive = {sym for sym, row in positions.items() if (_to_float((row or {}).get("qty"), 0.0) or 0.0) > 0.0}
    for name in ("basis", "protective_basis"):
        table = _STATE.get(name)
        if isinstance(table, dict):
            for sym in list(table.keys()):
                if sym not in alive: table.pop(sym, None)
def _protective_cost_log(day, symbol, held, cost, src):
    """Emit one PROTECTIVE_COST v=1 line per (day, symbol, src, cost)."""
    if not PARAMS.get("protective_cost_freeze_enabled"): return
    held = held if isinstance(held, dict) else {}; raw_s = _prot_fmt(held.get("cost")); cost_s = _prot_fmt(cost)
    qty = _to_float(held.get("qty"), None); qty_s = "-" if qty is None else "%d" % int(qty)
    key = (str(day), str(symbol), str(src), cost_s, qty_s); logged = _STATE.setdefault("protective_cost_logged", set())
    if key in logged: return
    logged.add(key)
    _log("PROTECTIVE_COST v=1 day=%s at=%s sym=%s src=%s raw=%s cost=%s qty=%s" % (str(day), _epoch_hhmmss_cn(_now_ts()) or "-", str(symbol), str(src), raw_s, cost_s, qty_s))
def _basis_of(symbol, day, cost, qty):
    """Frozen per-day cost basis for the stop/reduce/take-profit ladder.
    The counter re-costs the REMAINING shares after every sell: 2300 @12.5039
    trimmed by 1100 @12.00 came back as 1200 @12.9658, and 58 seconds later the
    -6% clear line fired on a stock only 4.4% below the ORIGINAL cost. The two
    rungs must share one ruler, and that ruler is what we paid.
    Rules (owner 2026-11-23): a LARGER position means new shares were bought, so
    the counter's blended cost IS the real basis of the bigger lot -- adopt it.
    A smaller or equal position is a reduce: freeze the cost, follow only the
    share count. A new day (or the first sighting) reseeds from the counter. The
    whole cache resets when the day changes so it never carries overnight.
    """
    if not PARAMS.get("protective_cost_freeze_enabled"):
        if _STATE.get("basis_day") != day:
            _STATE["basis_day"] = day
            _STATE["basis"] = {}
    elif _STATE.get("basis_day") != day:
        _STATE["basis_day"] = day
    qty = float(qty or 0.0)
    try:
        cost = float(cost) if cost is not None else None
    except (TypeError, ValueError):
        cost = None
    if cost is not None and cost <= 0.0:
        cost = None
    cur = _STATE["basis"].get(symbol)
    if cur is None:
        cur = {"day": day, "cost": cost, "qty": qty}
        _STATE["basis"][symbol] = cur
        return cur["cost"]
    if cost is not None and qty > cur.get("qty", 0.0):
        cur["cost"] = cost
        cur["qty"] = qty
        return cur["cost"]
    cur["qty"] = qty
    return cur["cost"]
def _sell_obs_clear(day, symbol, kind, last=None):
    """Reset one trigger clock: only a move back above the line by reset_buffer
clears it, so oscillation around the line no longer restarts the countdown.
    2026-12-08 evidence: the clear line 17.3166 sat inside the chop band, price
    crossed it repeatedly 09:35-09:43, every cross zeroed the clock and the first
    order slipped from 09:34 to 09:45 (11 minutes). Calling without last keeps the
    old unconditional-clear semantics used by fixtures.
    """
    obs = _STATE.get("sell_obs")
    if not isinstance(obs, dict):
        return
    key = (day, symbol, kind)
    entry = obs.get(key)
    if last is None or not isinstance(entry, dict):
        obs.pop(key, None)
        return
    if (PARAMS.get("sell_confirm_monotonic_enabled")
            and kind in ("stop_loss", "reduce")):
        if not PARAMS.get("protective_waterline_enabled"):
            # monotonic risk episode: missing the trigger or bouncing never clears
            return
        # waterline-on: fall through to buffer-clear check on entry line
    line = entry.get("line")
    buffer_pct = float(PARAMS.get("sell_confirm_reset_buffer_pct") or 0.0)
    if line is None or line <= 0 or buffer_pct <= 0:
        obs.pop(key, None)
        return
    if float(last) > float(line) * (1.0 + buffer_pct / 100.0):
        obs.pop(key, None)
def _sell_obs_snapshot_encode(day, now_ts):
    """Encode today's sell_obs entries as one stable ASCII protocol line.
    No json/re/file IO: the sandbox only allows builtins, datetime, hashlib,
    math and time. Any malformed field turns the whole line into an explicit
    ok=0 marker so a half-valid snapshot can never restore a partial window.
    v2 (when either monotonic switch is on) appends `b=` buy-confirm episodes
    after every sorted `e=` entry; both switches off keeps the v1 line exactly.
    """
    v2 = bool(PARAMS.get("sell_confirm_monotonic_enabled") or PARAMS.get("buy_confirm_monotonic_enabled"))
    snap_prefix = _SELL_OBS_SNAP_V2_PREFIX if v2 else _SELL_OBS_SNAP_PREFIX
    bad_line = snap_prefix + "day=%s at=%s ok=0 reason=invalid" % (day, int(now_ts))
    over_line = snap_prefix + "day=%s at=%s ok=0 reason=overflow" % (day, int(now_ts))
    obs = _STATE.get("sell_obs")
    if not isinstance(obs, dict):
        obs = {}
    snap_day = _STATE.get("sell_obs_day")
    if snap_day and snap_day != day:
        obs = {}
    chunks = []
    echunks = []
    for key in sorted(obs.keys(), key=lambda item: (item[2], item[1])
                      if isinstance(item, tuple) and len(item) == 3 else ("", "")):
        if not (isinstance(key, tuple) and len(key) == 3):
            return bad_line
        kday, symbol, kind = key
        if kday != day:
            continue
        entry = obs.get(key)
        if not isinstance(entry, dict):
            return bad_line
        why = entry.get("why") or "-"
        if why not in ("pending", "rebound", "-"):
            return bad_line
        raw = (entry.get("since"), entry.get("rounds"), entry.get("low"), entry.get("line"), entry.get("first_hit_at"))
        for value in raw:
            if isinstance(value, bool):
                return bad_line
        try:
            since = float(raw[0])
            rounds = int(raw[1])
            low = float(raw[2])
        except (TypeError, ValueError):
            return bad_line
        if not (math.isfinite(since) and math.isfinite(low)) or rounds < 0:
            return bad_line
        line_s = "-"
        if raw[3] is not None:
            line_f = float(raw[3])
            if not math.isfinite(line_f) or line_f <= 0.0:
                return bad_line
            line_s = "%s" % line_f
            if "e" in line_s.lower() or " " in line_s:
                return bad_line
        first_s = "-"
        if raw[4] is not None:
            first_f = float(raw[4])
            if not math.isfinite(first_f):
                return bad_line
            first_s = "%s" % first_f
            if "e" in first_s.lower() or " " in first_s:
                return bad_line
        if any(c not in _SELL_OBS_SNAP_SAFE_CHARS for c in kind) or \
                any(c not in _SELL_OBS_SNAP_SAFE_CHARS for c in symbol):
            return bad_line
        chunk = "e=%s|%s|%s|%s|%s|%s|%s|%s" % ( kind, symbol, since, rounds, low, line_s, first_s, why)
        chunks.append(chunk)
        anchor = since
        if raw[4] is not None and float(raw[4]) < anchor:
            anchor = float(raw[4])
        echunks.append((chunk, kind, symbol, anchor))
    bchunks = []
    if v2 and PARAMS.get("buy_confirm_monotonic_enabled"):
        buy_seen = _STATE.get("buy_seen")
        if not isinstance(buy_seen, dict):
            buy_seen = {}
        buy_intent = _STATE.get("buy_intent")
        if not isinstance(buy_intent, dict):
            buy_intent = {}
        for symbol in sorted(buy_seen.keys()):
            seen = buy_seen.get(symbol)
            if not seen:
                continue
            if not isinstance(seen, (list, tuple)):
                return bad_line
            if not symbol or any(c not in _SELL_OBS_SNAP_SAFE_CHARS for c in symbol):
                return bad_line
            for value in seen:
                if isinstance(value, bool):
                    return bad_line
            try:
                first_at = float(seen[0])
                last_at = float(seen[-1])
            except (TypeError, ValueError):
                return bad_line
            if not (math.isfinite(first_at) and math.isfinite(last_at)):
                return bad_line
            rounds = len(seen)
            if rounds < 1 or first_at > last_at:
                return bad_line
            if rounds == 1 and first_at != last_at:
                return bad_line
            intent = str(buy_intent.get(symbol) or "new")
            if intent not in ("new", "add", "both"):
                return bad_line
            first_s = "%s" % first_at
            last_s = "%s" % last_at
            if "e" in first_s.lower() or " " in first_s:
                return bad_line
            if "e" in last_s.lower() or " " in last_s:
                return bad_line
            bchunks.append("b=%s|%s|%s|%s|%s" % ( symbol, first_s, last_s, rounds, intent))
    if v2:
        fields = chunks + bchunks
        line = _SELL_OBS_SNAP_V2_PREFIX + "day=%s at=%s n=%s" % (
            day, int(now_ts), len(fields))
        if fields:
            line += " " + " ".join(fields)
        if len(fields) <= _SELL_OBS_SNAP_MAX_ENTRIES and len(line) <= _SELL_OBS_SNAP_EMIT_MAX_CHARS:
            return line
        ordered = [item[0] for item in sorted(echunks, key=lambda item: (
            0 if item[1] == "stop_loss" else 1 if item[1] == "reduce" else 2,
            item[1], item[2], item[3]))] + bchunks
        prefix = _SELL_OBS_SNAP_V2_PREFIX
    else:
        line = _SELL_OBS_SNAP_PREFIX + "day=%s at=%s n=%s" % (
            day, int(now_ts), len(chunks))
        if chunks:
            line += " " + " ".join(chunks)
        if len(chunks) <= _SELL_OBS_SNAP_MAX_ENTRIES and len(line) <= _SELL_OBS_SNAP_EMIT_MAX_CHARS:
            return line
        ordered = [item[0] for item in sorted(echunks, key=lambda item: (
            0 if item[1] == "stop_loss" else 1 if item[1] == "reduce" else 2,
            item[1], item[2], item[3]))]
        prefix = _SELL_OBS_SNAP_PREFIX
    total = len(ordered)
    best = ""
    for k in range(1, min(_SELL_OBS_SNAP_MAX_ENTRIES, total) + 1):
        cand = prefix + "day=%s at=%s n=%s %s more=%d" % (
            day, int(now_ts), k, " ".join(ordered[:k]), total - k)
        if len(cand) <= _SELL_OBS_SNAP_EMIT_MAX_CHARS:
            best = cand
    if not best:
        return over_line
    return best
def _rule_shadow_hits_encode(day, now_ts, cloud):
    """Encode the hourly shadow-hit summary as one pure ASCII protocol line.
    Observation only: no imports/IO; malformed names fail safe to '-'.
    Rules are sorted by (kind, rule_id), capped at 16 entries and truncated
    from the tail to keep the whole line within 2048 characters.
    """
    if not isinstance(cloud, dict):
        return ""
    try:
        total = int(cloud.get("n") or 0)
    except (TypeError, ValueError):
        return ""
    if total <= 0:
        return ""
    def _safe(value, allowed):
        text = str(value or "")
        if not text or any(ch not in allowed for ch in text):
            return "-"
        return text
    raw_codes = cloud.get("codes")
    codes = []
    if isinstance(raw_codes, (list, tuple)):
        for item in raw_codes:
            code = _safe(item, _RULE_SHADOW_HITS_CODE_SAFE_CHARS)
            if code != "-" and code not in codes:
                codes.append(code)
            if len(codes) >= _RULE_SHADOW_HITS_MAX_CODES:
                break
    codes_text = ",".join(codes) if codes else "-"
    # RULE-SHADOW-HITS-CLOUD: parse cloud rule-hit counters defensively, skipping malformed entries.
    raw_rules = cloud.get("rules")
    rules = []
    if isinstance(raw_rules, dict):
        for _key, val in raw_rules.items():
            if not isinstance(val, dict):
                continue
            try:
                count = int(val.get("n") or 0)
            except (TypeError, ValueError):
                continue
            if count <= 0:
                continue
            kind = _safe(val.get("kind"), _RULE_SHADOW_HITS_SAFE_CHARS)
            rule_id = _safe(val.get("rule_id"), _RULE_SHADOW_HITS_SAFE_CHARS)
            rules.append((kind, rule_id, count))
    rules.sort(key=lambda item: (item[0], item[1]))
    try:
        overflow = int(cloud.get("overflow") or 0)
    except (TypeError, ValueError):
        overflow = 0
    if overflow < 0:
        overflow = 0
    shown = rules[:_RULE_SHADOW_HITS_MAX_RULES]
    initial_len = len(shown)
    base_overflow = overflow + max(0, len(rules) - len(shown))
    try:
        at = int(now_ts)
    except (TypeError, ValueError):
        return ""
    def _build(items):
        text = _RULE_SHADOW_HITS_PREFIX + "day=%s at=%d n=%d codes=%s k=%d" % (
            str(day), at, total, codes_text, len(items))
        if items:
            text += " " + " ".join(
                "%s|%s|%d" % (kind, rule_id, count)
                for kind, rule_id, count in items)
        return text + " more=%d" % (base_overflow + initial_len - len(items))
    line = _build(shown)
    while len(line) > _RULE_SHADOW_HITS_MAX_CHARS and shown:
        shown = shown[:-1]
        line = _build(shown)
    if len(line) > _RULE_SHADOW_HITS_MAX_CHARS:
        return ""
    return line
def _sell_obs_snapshot_parse(text):
    """Strictly parse a SELL_OBS_SNAP body. Returns (doc_or_None, reason).
    v1 (legacy) and v2 (monotonic) prefixes are both accepted; v1 with any
    buy token, unknown tokens, e= after b= (mixed order), duplicate keys,
    bad rounds/spans/intent or an n mismatch all fail closed to invalid.
    The caller (uplink) strips the '[local_strategy] ' prefix; a prefixed line
    is rejected on purpose so there is only one accepted body shape.
    """
    if not isinstance(text, str) or not text or len(text) > _SELL_OBS_SNAP_MAX_CHARS:
        return None, "invalid"
    if any(c not in _SELL_OBS_SNAP_ASCII for c in text):
        return None, "invalid"
    if text.startswith(_SELL_OBS_SNAP_V2_PREFIX):
        version = 2
    elif text.startswith(_SELL_OBS_SNAP_PREFIX):
        version = 1
    else:
        return None, "invalid"
    parts = text.split(" ")
    if len(parts) < 5 or "ok=0" in parts:
        return None, "invalid"
    if not parts[2].startswith("day=") or len(parts[2]) != 12:
        return None, "invalid"
    day = parts[2][4:]
    if not day.isdigit():
        return None, "invalid"
    if not parts[3].startswith("at=") or not parts[4].startswith("n="):
        return None, "invalid"
    try:
        at = float(parts[3][3:])
        n = int(parts[4][2:])
    except (TypeError, ValueError):
        return None, "invalid"
    if not math.isfinite(at) or n < 0:
        return None, "invalid"
    fields = parts[5:]
    more = 0
    more_idx = [idx for idx, tok in enumerate(fields) if tok.startswith("more=")]
    if more_idx:
        if len(more_idx) != 1 or more_idx[0] != len(fields) - 1:
            return None, "invalid"
        more_raw = fields[-1][5:]
        if not more_raw or any(c < "0" or c > "9" for c in more_raw):
            return None, "invalid"
        more = int(more_raw)
        if more <= 0:
            return None, "invalid"
        fields = fields[:-1]
    if len(fields) != n:
        return None, "invalid"
    if more > 0 and n == 0:
        return None, "invalid"
    entries = {}
    buys = {}
    seen_b = False
    for token in fields:
        if token.startswith("e="):
            if version == 2 and seen_b:
                return None, "invalid"
            cols = token[2:].split("|")
            if len(cols) != 8:
                return None, "invalid"
            kind, symbol, since_s, rounds_s, low_s, line_s, first_s, why = cols
            if not kind or any(c not in _SELL_OBS_SNAP_SAFE_CHARS for c in kind):
                return None, "invalid"
            if not symbol or any(c not in _SELL_OBS_SNAP_SAFE_CHARS for c in symbol):
                return None, "invalid"
            if why not in ("pending", "rebound", "-"):
                return None, "invalid"
            try:
                since = float(since_s)
                rounds = int(rounds_s)
                low = float(low_s)
            except (TypeError, ValueError):
                return None, "invalid"
            if not (math.isfinite(since) and math.isfinite(low)) or rounds < 0:
                return None, "invalid"
            line = None
            if line_s != "-":
                line = float(line_s)
                if not math.isfinite(line) or line <= 0.0:
                    return None, "invalid"
            first = None
            if first_s != "-":
                first = float(first_s)
                if not math.isfinite(first):
                    return None, "invalid"
            key = (symbol, kind)
            if key in entries:
                return None, "invalid"
            entries[key] = {"since": since, "rounds": rounds, "low": low,
                            "line": line, "first_hit_at": first,
                            "why": "" if why == "-" else why}
        elif version == 2 and token.startswith("b="):
            seen_b = True
            cols = token[2:].split("|")
            if len(cols) != 5:
                return None, "invalid"
            symbol, first_s, last_s, rounds_s, intent = cols
            if not symbol or any(c not in _SELL_OBS_SNAP_SAFE_CHARS for c in symbol):
                return None, "invalid"
            if symbol in buys:
                return None, "invalid"
            if intent not in ("new", "add", "both"):
                return None, "invalid"
            for raw in (first_s, last_s):
                if not raw or any(c not in _SELL_OBS_SNAP_ASCII for c in raw):
                    return None, "invalid"
                if " " in raw or "e" in raw.lower():
                    return None, "invalid"
            if not rounds_s.isdigit():
                return None, "invalid"
            try:
                first_at = float(first_s)
                last_at = float(last_s)
                rounds = int(rounds_s)
            except (TypeError, ValueError):
                return None, "invalid"
            if not (math.isfinite(first_at) and math.isfinite(last_at)):
                return None, "invalid"
            if rounds < 1 or first_at > last_at:
                return None, "invalid"
            if rounds == 1 and first_at != last_at:
                return None, "invalid"
            buys[symbol] = {"first_at": first_at, "last_at": last_at,
                            "rounds": rounds, "intent": intent}
        else:
            return None, "invalid"
    if len(entries) + len(buys) > _SELL_OBS_SNAP_MAX_ENTRIES:
        return None, "invalid"
    return {"day": day, "at": at, "entries": entries, "buys": buys, "more": more}, "ok"
def _sell_obs_inherit_risk(day, obs=None):
    """Monotonic path: sync earliest anchor and lowest low between risk siblings."""
    if not PARAMS.get("sell_confirm_monotonic_enabled"):
        return
    book = obs if isinstance(obs, dict) else (_STATE.get("sell_obs") or {})
    symbols = set()
    for k in book.keys():
        if (isinstance(k, tuple) and len(k) == 3 and k[0] == day
                and k[2] in ("stop_loss", "reduce")):
            symbols.add(k[1])
    for symbol in symbols:
        legs = []
        for kind in ("stop_loss", "reduce"):
            entry = book.get((day, symbol, kind))
            if isinstance(entry, dict):
                legs.append(entry)
        if not legs:
            continue
        anchors = []
        lows = []
        for entry in legs:
            for field in ("first_hit_at", "since"):
                try:
                    anchors.append(float(entry.get(field)))
                except (TypeError, ValueError):
                    pass
            try:
                lows.append(float(entry.get("low")))
            except (TypeError, ValueError):
                pass
        if not anchors or not lows:
            continue
        anchor = min(anchors)
        min_low = min(lows)
        for entry in legs:
            cur_first = entry.get("first_hit_at")
            if cur_first is None or float(cur_first) > anchor:
                entry["first_hit_at"] = anchor
            cur_since = entry.get("since")
            if cur_since is None or float(cur_since) > anchor:
                entry["since"] = anchor
            cur_low = entry.get("low")
            if cur_low is None or float(cur_low) > min_low:
                entry["low"] = min_low
def _sell_obs_restore(day, now_ts, positions):
    """Restore a fresh same-day snapshot once per process/day, fail-closed.
    P1 2026-12-22: failures before the merge (missing/invalid/knob/day/stale)
    do NOT consume the once-per-day attempt; the successful restore merges
    the snapshot into the current sell_obs map (current-only entries are
    kept, same-key entries take earlier anchors / lower low / higher rounds)
    and only then sets sell_obs_restore_day.
    """
    if _STATE.get("sell_obs_restore_day") == day:
        return
    if positions is None or not isinstance(positions, dict):
        return
    def _fail(reason):
        key = (day, reason)
        seen = _STATE.setdefault("sell_obs_restore_fail_seen", set())
        counters = _STATE.setdefault("sell_obs_counters", {})
        ck = "sell_obs_restore_fail_" + str(reason)
        counters[ck] = int(counters.get(ck) or 0) + 1
        if key not in seen:
            seen.add(key)
            _log("sell_obs_restore ok=0 reason=%s" % reason)
    # P1 restore: validate PARAMS snapshot before advancing the once/day marker.
    text = PARAMS.get("sell_obs_snapshot")
    if not isinstance(text, str) or not text:
        _fail("missing")
        return
    doc, reason = _sell_obs_snapshot_parse(text)
    if doc is None:
        _fail(reason)
        return
    knob = PARAMS.get("sell_obs_restore_max_age_sec")
    if isinstance(knob, bool):
        _fail("knob")
        return
    try:
        max_age = float(knob)
    except (TypeError, ValueError):
        _fail("knob")
        return
    if not math.isfinite(max_age) or max_age <= 0.0:
        _fail("knob")
        return
    if doc["day"] != day:
        _fail("day")
        return
    delta = float(now_ts) - doc["at"]
    if delta < 0.0 or delta > max_age:
        _fail("stale")
        return
    current = _STATE.get("sell_obs")
    merged = {}
    if isinstance(current, dict):
        for key, entry in current.items():
            if (isinstance(key, tuple) and len(key) == 3 and key[0] == day
                    and isinstance(entry, dict)):
                merged[key] = dict(entry)
    overlap = 0
    for (symbol, kind), snap_entry in doc["entries"].items():
        row = positions.get(symbol) or {}
        try:
            qty = float(row.get("qty", 0.0) or 0.0)
        except (TypeError, ValueError):
            qty = 0.0
        if qty <= 0.0:
            continue
        key = (day, symbol, kind)
        cur = merged.get(key)
        if cur is None:
            merged[key] = dict(snap_entry)
            continue
        overlap += 1
        try:
            cur_since = float(cur.get("since"))
        except (TypeError, ValueError):
            cur_since = None
        snap_since = float(snap_entry.get("since"))
        if cur_since is None or snap_since < cur_since:
            cur["since"] = snap_since
        cur_first = cur.get("first_hit_at")
        snap_first = snap_entry.get("first_hit_at")
        if cur_first is None:
            if snap_first is not None:
                cur["first_hit_at"] = snap_first
        elif snap_first is not None and float(snap_first) < float(cur_first):
            cur["first_hit_at"] = snap_first
        cur_low = cur.get("low")
        snap_low = snap_entry.get("low")
        if cur_low is None:
            if snap_low is not None:
                cur["low"] = snap_low
        elif snap_low is not None and float(snap_low) < float(cur_low):
            cur["low"] = snap_low
        try:
            cur_rounds = int(cur.get("rounds") or 0)
        except (TypeError, ValueError):
            cur_rounds = 0
        try:
            snap_rounds = int(snap_entry.get("rounds") or 0)
        except (TypeError, ValueError):
            snap_rounds = 0
        cur["rounds"] = max(cur_rounds, snap_rounds)
        cur_line = cur.get("line")
        if cur_line is None or float(cur_line) <= 0.0:
            if snap_entry.get("line") is not None:
                cur["line"] = snap_entry.get("line")
        if not cur.get("why"):
            cur["why"] = snap_entry.get("why") or ""
        for k, v in snap_entry.items():
            if k not in cur:
                cur[k] = v
    _sell_obs_inherit_risk(day, merged)
    if doc.get("buys") and PARAMS.get("buy_confirm_monotonic_enabled"):
        buy_seen = _STATE.get("buy_seen")
        if not isinstance(buy_seen, dict):
            buy_seen = {}
            _STATE["buy_seen"] = buy_seen
        for symbol, snap_buy in doc["buys"].items():
            existing = buy_seen.get(symbol) or []
            if not isinstance(existing, list):
                existing = []
            try:
                cur_first = float(existing[0]) if existing else None
                cur_last = float(existing[-1]) if existing else None
            except (TypeError, ValueError):
                cur_first, cur_last = None, None
            snap_first = float(snap_buy.get("first_at"))
            snap_last = float(snap_buy.get("last_at"))
            snap_rounds = int(snap_buy.get("rounds") or 0)
            if cur_first is None or cur_last is None:
                first, last = snap_first, snap_last
                rounds = snap_rounds
            else:
                first = min(cur_first, snap_first)
                last = max(cur_last, snap_last)
                rounds = max(len(existing), snap_rounds)
            if first < last and rounds < 2:
                rounds = 2
            if rounds < 1:
                rounds = 1
            if rounds == 1:
                last = first
            buy_seen[symbol] = [first] + [last] * (rounds - 1)
            gens = _STATE.get("buy_seen_gen")
            if not isinstance(gens, dict):
                gens = {}
                _STATE["buy_seen_gen"] = gens
            gens[symbol] = int(_to_float(_STATE.get("buy_scan_gen"), 0.0) or 0)
            _buy_confirm_note_intent(symbol, str(snap_buy.get("intent") or ""))
        _STATE["buy_seen_day"] = day
    _STATE["sell_obs"] = merged
    _STATE["sell_obs_day"] = day
    _STATE["sell_obs_restore_day"] = day
    counters = _STATE.setdefault("sell_obs_counters", {})
    counters["sell_obs_restore_ok_total"] = int(
        counters.get("sell_obs_restore_ok_total") or 0) + 1
    _log("sell_obs_restore ok=1 n=%s day=%s merged=%s" % (len(merged), day, overlap))
    more = int(doc.get("more") or 0)
    if more > 0:
        counters["sell_obs_restore_partial_total"] = int(
            counters.get("sell_obs_restore_partial_total") or 0) + 1
        _log("sell_obs_restore_partial ok=1 n=%s more=%s" % (len(merged), more))
def _sell_obs_snapshot_emit(day, now_ts):
    """Emit the current sell_obs state on change, or at half the max age.
    Structural risk changes bypass every 5s; other changes coalesce to 120s.
    """
    # Compare the at-independent body to detect change; the emitted line carries the live at.
    stable = _sell_obs_snapshot_encode(day, 0)
    body = _sell_obs_snapshot_encode(day, now_ts)
    last_body = _STATE.get("sell_obs_snap_body")
    need = last_body != stable or not _STATE.get("sell_obs_snap_emitted")
    if not need:
        doc, _reason = _sell_obs_snapshot_parse(stable)
        if doc and (doc["entries"] or doc.get("buys")):
            knob = PARAMS.get("sell_obs_restore_max_age_sec")
            if not isinstance(knob, bool):
                try:
                    max_age = float(knob)
                except (TypeError, ValueError):
                    max_age = 0.0
                if math.isfinite(max_age) and max_age > 0.0:
                    last_at = _STATE.get("sell_obs_snap_at") or 0.0
                    if float(now_ts) - float(last_at) >= max_age / 2.0:
                        need = True
    if need:
        counters = _STATE.setdefault("sell_obs_counters", {})
        emitted = bool(_STATE.get("sell_obs_snap_emitted"))
        risk_key = _sell_obs_snapshot_risk_key(day)
        last_risk = _STATE.get("sell_obs_snap_risk") or ""
        try:
            elapsed = float(now_ts) - float(_STATE.get("sell_obs_snap_at") or 0.0)
        except (TypeError, ValueError):
            elapsed = 0.0
        allowed = not emitted
        if not allowed:
            if risk_key != last_risk:
                allowed = elapsed >= _SELL_OBS_SNAP_RISK_MIN_INTERVAL_SEC
            else:
                allowed = elapsed >= _SELL_OBS_SNAP_MIN_EMIT_INTERVAL_SEC
        if allowed:
            lines = _sell_obs_snapshot_emit_body(body)
            _STATE["sell_obs_snap_body"] = stable
            _STATE["sell_obs_snap_at"] = float(now_ts)
            _STATE["sell_obs_snap_emitted"] = True
            _STATE["sell_obs_snap_risk"] = risk_key
            counters["sell_obs_emit_total"] = int(
                counters.get("sell_obs_emit_total") or 0) + 1
            if lines > 1:
                counters["sell_obs_emit_frag_total"] = int(
                    counters.get("sell_obs_emit_frag_total") or 0) + lines
        else:
            counters["sell_obs_emit_throttled_total"] = int(
                counters.get("sell_obs_emit_throttled_total") or 0) + 1
def _sell_obs_snapshot_risk_key(day):
    """Stable signature of same-day risk-window structure (rounds/low excluded)."""
    obs = _STATE.get("sell_obs")
    if not isinstance(obs, dict):
        return ""
    keys = []
    for key in obs.keys():
        if isinstance(key, tuple) and len(key) == 3 and key[0] == day:
            keys.append(key)
    keys.sort(key=lambda item: (item[2], item[1]))
    parts = []
    for key in keys:
        entry = obs.get(key)
        if not isinstance(entry, dict):
            continue
        _kday, symbol, kind = key
        parts.append("%s|%s|%s|%s|%s|%s" % (
            kind, symbol, entry.get("since"), entry.get("first_hit_at"),
            entry.get("line"), entry.get("why") or "-"))
    return ";".join(parts)
def _sell_obs_snapshot_emit_body(body):
    """Log one logical snapshot line; long lines split into <=112-char SOBF lines."""
    if len(body) <= _SELL_OBS_SNAP_CHUNK_MAX_CHARS:
        _log(body)
        return 1
    ident = hashlib.sha256(body.encode("ascii")).hexdigest()[:8]
    tokens = body.split(" ")
    day = tokens[2][4:] if len(tokens) > 2 and tokens[2].startswith("day=") else ""
    at = tokens[3][3:] if len(tokens) > 3 and tokens[3].startswith("at=") else ""
    size = _SELL_OBS_SNAP_FRAG_MAX_DATA
    chunks = [body[pos:pos + size] for pos in range(0, len(body), size)]
    total = len(chunks)
    for idx, chunk_text in enumerate(chunks, 1):
        _log("%s%s %s %s %d/%d %s" % (
            _SELL_OBS_SNAP_FRAG_PREFIX, day, at, ident, idx, total, chunk_text))
    return total
def _sell_obs_prune_positions(day, positions):
    """Drop same-day risk clocks for symbols no longer held (qty <= 0).
    Only stop_loss/reduce entries are removed; buy-side episodes and TP legs
    are never touched here. An unreadable positions table (None) is a no-op.
    """
    if positions is None or not isinstance(positions, dict):
        return
    obs = _STATE.get("sell_obs")
    if not isinstance(obs, dict):
        return
    for key in list(obs.keys()):
        if not (isinstance(key, tuple) and len(key) == 3):
            continue
        kday, symbol, kind = key
        if kday != day or kind not in ("stop_loss", "reduce"):
            continue
        if symbol not in positions:
            obs.pop(key, None)
            continue
        row = positions.get(symbol)
        if not isinstance(row, dict):
            continue
        try:
            qty = float(row.get("qty", 0.0) or 0.0)
        except (TypeError, ValueError):
            continue
        if qty <= 0.0:
            obs.pop(key, None)
def _sell_window_remaining_sec(now):
    """Seconds left in the session_windows window containing `now`, or None.
    `now` is epoch seconds; China has no DST, so +28800 gives the CN wall
    clock (same arithmetic as `_epoch_hhmmss_cn`). Windows use the half-open
    [start, end) convention of `rule_window_hit`; a wrapped window is handled
    the same way. Missing/malformed windows or outside any window -> None
    (caller falls back to legacy behaviour).
    """
    windows = PARAMS.get("session_windows")
    if not isinstance(windows, (list, tuple)) or not windows:
        return None
    try:
        sod = (int(float(now)) + 28800) % 86400
    except (TypeError, ValueError):
        return None
    best = None
    for window in windows:
        try:
            start, end = window
        except (TypeError, ValueError):
            continue
        try:
            sp = str(start).split(":")
            ep = str(end).split(":")
            s = (int(sp[0]) * 60 + int(sp[1])) * 60
            e = (int(ep[0]) * 60 + int(ep[1])) * 60
        except (ValueError, IndexError):
            continue
        if s <= e:
            inside = s <= sod < e
            rem = e - sod
        else:
            inside = sod >= s or sod < e
            rem = (e + 86400 - sod) if sod >= s else (e - sod)
        if inside and rem >= 0 and (best is None or rem < best):
            best = rem
    return best
def _sell_risk_anchor(day, symbol, kind, now, last):
    """Return (earliest anchor_ts, lowest low) from self/sibling risk entries."""
    obs = _STATE.get("sell_obs") or {}
    anchor = float(now)
    low = last
    sibling = "reduce" if kind == "stop_loss" else "stop_loss"
    for k in ((day, symbol, kind), (day, symbol, sibling)):
        e = obs.get(k)
        if not isinstance(e, dict):
            continue
        for field in ("first_hit_at", "since"):
            try:
                v = float(e.get(field))
            except (TypeError, ValueError):
                continue
            if v < anchor:
                anchor = v
        try:
            lv = float(e.get("low"))
            if low is None or lv < float(low):
                low = lv
        except (TypeError, ValueError):
            pass
    return anchor, low
def _ported_sell_line(kind, ctx):
    """Criterion price for a ported sell leg's confirmation window.

    break_down fires when the last close is below MA20 and/or the prior
    20-day low. Return the highest broken reference (or None) so the
    sell confirmation window keeps its clock instead of clearing on one
    missed score round. Other ported legs keep the legacy None path.
    """
    if kind != "break_down":
        return None
    try:
        derived = _f_derived(PARAMS, ctx)
    except Exception:
        return None
    if not isinstance(derived, dict):
        return None
    last_close = derived.get("last_close")
    ma20 = derived.get("ma20")
    low20 = derived.get("low20_excl_today")
    try:
        last_close = float(last_close)
    except (TypeError, ValueError):
        return None
    if not math.isfinite(last_close) or last_close <= 0.0:
        return None
    broken = []
    for ref in (ma20, low20):
        try:
            ref = float(ref)
        except (TypeError, ValueError):
            continue
        if math.isfinite(ref) and ref > 0.0 and last_close < ref:
            broken.append(ref)
    if not broken:
        return None
    return max(broken)
def _confirm_sell(day, symbol, kind, now, last, rebound=True):
    """In-box sell observation window: a trigger must HOLD before it fires.
    CLOUD-BOX-UNIFY ITEM-1 (owner 2026-12-10): the window is now measured in
    MINUTES, the same ruler the cloud uses (`ExitConfirmMin=15` / `TrailConfirmMin`).
    Why it had to change: one in-box poll runs every 6-45 seconds, so the old
    "2 rounds + 60 seconds" could complete in 12s or drag to 90s -- it was not
    comparable with the cloud's "15 minutes" at all (plan section 2.2).
    Gates now in force (per (day, symbol, kind)):
      1) the SAME trigger held for `sell_confirm_window_min` minutes (per-leg
         `sell_confirm_window_min_<kind>` wins; stop_loss is baked as 5,
         take_profit and take_profit_clear as 10, everything else 15);
      2) (when `rebound` is True) the price did NOT bounce
         `sell_confirm_rebound_pct` off the LOW seen inside the window;
      3) anti-spike cap: once `now - first_hit_at >= sell_confirm_window_cap_min`
         (code-clamped to <= 30) the exit fires REGARDLESS of bounces. This is
         what stops a name that keeps oscillating around the line from holding
         a protective exit forever (the old rebound reset had no ceiling).
    A bounce restarts the continuous-hit clock but KEEPS the running low AND
    `first_hit_at`, so the cap still counts from the first hit (owner: "the
    anti-spike ceiling must not be reset by a bounce"). Falling back to the low
    re-arms the continuous clock; a new low always re-arms it.
    `take_profit_clear` passes rebound=False: the rest of a position follows
    its peak mechanically (owner ruling 2026-11-24 #4), a bounce must not turn
    that into a discretionary hold.
    Rollback path: when `sell_confirm_window_min` is absent the legacy
    rounds/seconds logic runs verbatim (missing rounds/sec still turns the whole
    window off with one warning; a missing `sell_confirm_rebound_pct` turns only
    the rebound gate off -- it never silently disables the window).
    """
    # SELL-EXIT-20261208: per-leg window (flat scalars) with a fallback to the generic triple; the numbers are exported from carrier_knobs.go only.
    def _win(suffix, default):
        value = PARAMS.get("sell_confirm_" + suffix)
        return default if value is None else value
    # ITEM-1 minute keys. The per-leg key is built from the REAL kind name (`take_profit_clear`, not `clear`), otherwise the key is baked but no leg
    # ever looks it up -- that is exactly how the old `_clear` triple died.
    generic_win = PARAMS.get("sell_confirm_window_min")
    window_min = _win("window_min_" + str(kind), generic_win)
    if window_min is not None:
        window_min = float(window_min)
    # Monotonic applies only to the minute-window path: absent window keys run
    # the legacy rounds/seconds branch verbatim even when the knob is on.
    mono = (bool(PARAMS.get("sell_confirm_monotonic_enabled"))
            and kind in ("stop_loss", "reduce")
            and window_min is not None)
    cap_cfg = PARAMS.get("sell_confirm_window_cap_min")
    if cap_cfg is None or float(cap_cfg) <= 0:
        cap_cfg = window_min
    # The 30-minute ceiling is a hard anti-spike invariant; even a bad baked value cannot push it higher (plan section 2.5 negative lock).
    cap_min = None if cap_cfg is None else min(float(cap_cfg), 30.0)
    # Legacy rounds/secs: still read every call so the rollback path is exact.
    rounds = PARAMS.get("sell_confirm_rounds")
    rounds = _win("rounds_" + str(kind), rounds)
    secs = PARAMS.get("sell_confirm_sec")
    secs = _win("sec_" + str(kind), secs)
    if rebound:
        reb = _win("rebound_" + str(kind), PARAMS.get("sell_confirm_rebound_pct"))
    else:
        reb = 0.0
    if window_min is None and (rounds is None or secs is None):
        _warn_once("sell_confirm_cfg",
                   "sell_confirm_rounds/sec missing: observation window off")
        return True
    if window_min is not None and window_min <= 0.0:
        # 0 minutes == fire on the first hit (the stop_loss leg is baked as 5 precisely to avoid falling back to this, owner ruling 2026-12-10).
        return True
    # TP-RISK-20261217: closing-budget reserve. Only the minute-window path is affected; the legacy rounds/sec rollback path below stays byte-for-byte.
    req_window_sec = None if window_min is None else window_min * 60.0
    close_forced = False
    reserve_cfg = PARAMS.get("sell_confirm_close_reserve_min")
    if reserve_cfg is None:
        if window_min is not None:
            _warn_once("sell_confirm_close_reserve_cfg",
                       "sell_confirm_close_reserve_min missing: close budget off")
    elif window_min is not None and float(reserve_cfg) > 0:
        close_remaining = _sell_window_remaining_sec(now)
        if close_remaining is not None:
            reserve_sec = float(reserve_cfg) * 60.0
            if close_remaining <= reserve_sec:
                close_forced = True
                req_window_sec = 0.0
            elif close_remaining - reserve_sec < req_window_sec:
                req_window_sec = close_remaining - reserve_sec
    if _STATE.get("sell_obs_day") != day:
        _STATE["sell_obs_day"] = day
        _STATE["sell_obs"] = {}
    obs = _STATE.setdefault("sell_obs", {})
    key = (day, symbol, kind)
    entry = obs.get(key)
    if entry is None:
        anchor, inherited_low = now, last
        if mono and window_min is not None:
            anchor, inherited_low = _sell_risk_anchor(day, symbol, kind, now, last)
        line_now = _STATE.get("sell_lines", {}).get((day, symbol, kind))
        entry = {"since": now, "rounds": 1, "low": last, "why": "pending",
                 "line": line_now}
        if window_min is not None:
            # first_hit_at is the anti-spike anchor; bounce resets below must never clear it (plan section 2.3 B.3).
            entry["first_hit_at"] = anchor if mono else now
        if mono and window_min is not None:
            entry["since"] = anchor
            if inherited_low is not None:
                entry["low"] = inherited_low
        obs[key] = entry
        # SELL-EXIT-20261208 legacy immediate path: rounds<=1 with secs<=0 means
        # "one hit is enough" -- only on the rollback path, otherwise a baked
        # stop_loss=1/0 would silently nullify the new 5-minute window.
        if window_min is None and float(rounds) <= 1.0 and float(secs) <= 0.0:
            return True
        if close_forced:
            entry["why"] = ""
            return True
        return False
    low = entry.get("low")
    if last is not None and (low is None or last < low):
        low = last
        entry["low"] = low
    # The shifted line can move between rounds; keep the reset reference current so
    # the buffer always measures against today's criterion, not a stale one.
    cur_line = _STATE.get("sell_lines", {}).get(key)
    if cur_line is not None:
        entry["line"] = cur_line
    if mono and window_min is not None:
        anchor, sib_low = _sell_risk_anchor(day, symbol, kind, now, last)
        cur_first = entry.get("first_hit_at")
        if cur_first is None or anchor < float(cur_first):
            entry["first_hit_at"] = anchor
        cur_since = entry.get("since")
        if cur_since is None or anchor < float(cur_since):
            entry["since"] = anchor
        if sib_low is not None and (low is None or float(sib_low) < float(low)):
            low = sib_low
            entry["low"] = sib_low
    if rebound and PARAMS.get("sell_confirm_rebound_pct") is None:
        _warn_once("sell_confirm_rebound_cfg",
                   "sell_confirm_rebound_pct missing: rebound gate off")
    # first_hit_at survives bounces; fall back to `since` for state created before this field existed so the cap still has a sane anchor.
    first_hit_at = entry.get("first_hit_at")
    if window_min is not None and first_hit_at is None:
        first_hit_at = entry.get("since", now)
        entry["first_hit_at"] = first_hit_at
    capped = (window_min is not None and cap_min is not None
              and (now - float(first_hit_at)) >= cap_min * 60.0)
    if reb is None:
        reb = 0.0
    elif float(reb) > 0 and last is not None and low and low > 0:
        # A bounce restarts the continuous clock but keeps the low AND the first_hit_at anchor; falling back re-arms it.
        if last >= low * (1.0 + float(reb) / 100.0):
            entry["why"] = "rebound"
            if mono:
                entry["rebounds"] = int(entry.get("rebounds") or 0) + 1
                # monotonic: keep since/rounds/first_hit_at; timer keeps running
            else:
                entry["since"] = now
                entry["rounds"] = 1
                if capped or close_forced:
                    # Anti-spike ceiling: bouncing around the line cannot dodge an exit past the cap (plan section 2.3 B.3). The closing-budget
                    # reserve also forces the confirmed exit once inside it.
                    entry["why"] = ""
                    return True
                return False
    entry["rounds"] = int(entry.get("rounds", 0)) + 1
    if (PARAMS.get("protective_waterline_enabled")
            and mono and entry.get("line") is not None
            and last is not None):
        _buf = float(PARAMS.get("sell_confirm_reset_buffer_pct") or 0.0)
        _ln = float(entry.get("line") or 0.0)
        if _ln > 0.0 and _buf > 0.0 and float(last) > _ln * (1.0 + _buf / 100.0):
            obs.pop(key, None)
            return False
    if window_min is None:
        confirmed = (entry["rounds"] >= int(rounds)
                     and (now - float(entry.get("since", now))) >= float(secs))
    else:
        held = (now - float(entry.get("since", now))) >= req_window_sec
        confirmed = held or capped or close_forced
    if confirmed:
        entry["why"] = ""
    elif not (mono and entry.get("why") == "rebound"):
        entry["why"] = "pending"
    return confirmed
def _sell_pending_reason(day, symbol, kind):
    """Name WHY a trigger is still waiting (clock vs a bounce off the low)."""
    entry = (_STATE.get("sell_obs") or {}).get((day, symbol, kind)) or {}
    if entry.get("why") == "rebound":
        return "sell_confirm_rebound"
    return "sell_confirm_pending"
def _buy_retry_counter(day, symbol, orders):
    """Today's own UNFILLED buy attempts for `symbol`, read off the counter.
    Restart-proof half of the retry gate. `_STATE` dies with the process, and
    this strategy is reloaded on every carrier delivery (four times on
    2026-11-23 alone: v159/v160/v162/v163). Each reload used to hand the name
    one more free attempt at exactly the price that never traded -- the counter
    showed 000088 re-sent at 4.56/4.57 eleven times, every one cancelled with
    zero fill. The ORDER table survives a reload and `_live_orders` already
    keeps only today's OWN rows, so it is the right evidence to consult.
    A row with ANY fill is not an attempt: adding to a name that actually
    traded is accumulation, not a loop. Returns (count, latest limit price);
    an unreadable price is skipped (it proves nothing about the limit).
    """
    n = 0
    last_px = 0.0
    last_t = -1.0
    for row in orders or []:
        if _bare(row.get("symbol")) != _bare(symbol):
            continue
        if str(row.get("side") or "") != "buy":
            continue
        if _to_float(row.get("traded"), 0.0) > 0.0:
            continue
        px = _to_float(row.get("price"), 0.0)
        if px <= 0.0:
            continue
        n += 1
        t = _to_float(row.get("order_time"), 0.0)
        # Newest row wins; on equal/unknown times the HIGHER limit wins so the reading does not depend on table order.
        if t > last_t or (t == last_t and px > last_px):
            last_px = px
            last_t = t
    return n, last_px
def _buy_retry_gate(day, symbol, price, orders=None):
    """Same-symbol re-buy gate: no repeat order at a price the tape never took.
    Owner ruling 2026-11-23: "for the same symbol, if the price has not reversed
    within a short window, do not place another order that locks capital".
    Live evidence that forced this: 000088 (Yantian Port) was re-sent at exactly
    4.56 five times between 13:23 and 13:54 (3900 / 3800 / 3900 / 3800 shares),
    each one stale-cancelled after 600 s with zero fills, while the day low was
    4.57 -- the limit could never trade, so every retry only froze 17k-20k of
    cash for another ten minutes.
    The release of a cancelled-unfilled buy intent (see _reconcile_session_intents)
    is CORRECT and stays: a manual cancel must be able to re-enter. What is wrong
    is re-entering at the SAME price. So a retry is allowed only when
      * the new limit is at least `buy_retry_improve_pct` below the last attempt
        (the price actually came down -- that is a real pullback, not a loop), and
      * this symbol has not already spent `buy_retry_max_per_day` attempts today.
    The FIRST attempt of the day is always allowed (nothing to compare against),
    and the T leg / sell legs never reach here. Missing config keys turn the gate
    OFF with one warning (never silently disable the buy leg); an unreadable price
    on a RETRY fails closed -- "cannot see the price" must not become "re-send".
    Attempts are counted from BOTH the in-memory journal and the counter's own
    today rows (see _buy_retry_counter): the journal is exact within one process
    and the counter covers everything that happened before the current one
    started, so a reload cannot reset the count to zero.
    """
    improve = PARAMS.get("buy_retry_improve_pct")
    max_n = PARAMS.get("buy_retry_max_per_day")
    if improve is None or max_n is None:
        _warn_once("buy_retry_cfg",
                   "buy_retry_improve_pct/max_per_day missing: retry gate off")
        return None
    if _STATE.get("buy_tries_day") != day:
        _STATE["buy_tries_day"] = day
        _STATE["buy_tries"] = {}
    tries = _STATE.setdefault("buy_tries", {})
    entry = tries.get((day, symbol)) or {}
    n_ct, px_ct = _buy_retry_counter(day, symbol, orders)
    n = max(int(entry.get("n", 0) or 0), n_ct)
    if n <= 0:
        return None
    if n >= int(max_n):
        return "buy_retry_cap"
    # The in-memory price is the last accepted send (fresher than the table, which lags by seconds); the counter price covers pre-restart attempts.
    last = entry.get("price") or px_ct
    try:
        last = float(last)
        cur = float(price)
    except (TypeError, ValueError):
        return "buy_retry_price_unknown"
    if last <= 0.0 or cur <= 0.0:
        return "buy_retry_price_unknown"
    if cur > last * (1.0 - float(improve) / 100.0):
        return "buy_retry_no_improve"
    return None
def _buy_retry_record(day, symbol, price):
    """Charge one buy attempt to (day, symbol) after _place accepted it.
    Recorded only on a successful send, so a refused attempt never lowers the
    bar for the next one. Day rollover drops the whole table.
    """
    if _STATE.get("buy_tries_day") != day:
        _STATE["buy_tries_day"] = day
        _STATE["buy_tries"] = {}
    tries = _STATE.setdefault("buy_tries", {})
    entry = tries.get((day, symbol)) or {"n": 0, "price": None}
    entry["n"] = int(entry.get("n", 0)) + 1
    entry["price"] = price
    tries[(day, symbol)] = entry
def _day_loss_pct(deals, positions, day):
    """Realized day pnl as a fraction of nothing yet -- returns (pnl, ok).
    Sell fills booked against the position's FROZEN basis (see _basis_of), not
    the counter's post-sell re-cost: the diluted number inflated every realized
    loss after a trim, which made the day-loss fuse trip early. A sell whose
    basis is unreadable makes the whole reading UNPROVABLE (ok=False) and the
    caller stops buying for the day rather than guessing the account is fine.
    A fully-cleared name still has its frozen basis, so its realized loss is now
    provable instead of dropping the whole reading on an empty `held` row.
    """
    if deals is None:
        return None, False
    pnl = 0.0
    for row in deals:
        # 2027-01-02 DAY-LOSS-UNPROVEN: any unknown-side row or non-finite sell
        # input makes the whole reading unprovable -> fail closed (same shape as
        # deals is None so the caller's existing branch refuses new buys).
        if not row.get("side_known"):
            return None, False
        if row.get("side") != "sell":
            continue
        price = row.get("price", 0.0)
        qty = row.get("qty", 0.0)
        if not math.isfinite(price) or not math.isfinite(qty):
            return None, False
        symbol = row.get("symbol") or ""
        held = (positions or {}).get(symbol) or {}
        cost = _basis_of(symbol, day, held.get("cost"), held.get("qty"))
        if not cost or not math.isfinite(cost) or cost <= 0.0:
            return None, False
        pnl += (price - cost) * qty
    return pnl, True
def _asset_guard_ok(total, cash, positions):
    """Dimension guard on the total-asset reading (the 11-06 pollution).
    From 11-06 the exported target jumped from ~70k to 4-7M because a polluted
    total inflated room to infinity. The counter itself provides the sanity
    check: total must cover both the cash and the held value, and must stay
    within asset_guard_factor of them. An implausible total refuses every buy.
    """
    if not total or total <= 0.0:
        return False
    mv = 0.0
    for _sym, row in (positions or {}).items():
        value = (row or {}).get("market_value") or 0.0
        if value <= 0.0:
            value = ((row or {}).get("qty") or 0.0) * ((row or {}).get("cost") or 0.0)
        mv += value
    floor = max(cash or 0.0, mv)
    if total < floor:
        return False
    factor = float(PARAMS.get("asset_guard_factor", 10.0))
    return total <= floor * factor + (cash or 0.0) + mv
def _bare(code):
    """Bare 6-digit head of a code ("002093.SZ" -> "002093")."""
    return str(code or "").split(".")[0]
def _state_live_roll(day):
    """Return today's live dict, resetting the whole block on day change."""
    live = _STATE.setdefault("live", {})
    if str(live.get("day") or "") != str(day):
        live.clear()
        live.update({"day": day, "at": 0.0, "shorts": set(), "sides": {},
                     "sell_syms": set(), "buy_syms": set(), "priced": 0})
        _STATE["sig_last"] = {}
        _STATE["short_side"] = {}
    return live
def _state_live_add(day, now_ts, hit):
    """Record one COMPUTED signal. Arm mode is irrelevant: computed == alive."""
    live = _state_live_roll(day)
    short = str((hit or {}).get("short_code") or "")
    if not short:
        return
    side = str((hit or {}).get("side") or "")
    live["shorts"].add(short)
    live["sides"][short] = side
    if side == "sell":
        live["sell_syms"].add(_bare((hit or {}).get("symbol")))
        live.setdefault("buy_syms", set()).discard(_bare((hit or {}).get("symbol")))
    elif side == "buy":
        live["sell_syms"].discard(_bare((hit or {}).get("symbol")))
        live.setdefault("buy_syms", set()).add(_bare((hit or {}).get("symbol")))
    live["at"] = now_ts
    _STATE.setdefault("sig_last", {})[(day, short)] = now_ts
    # setdefault: a short code's direction defaults to the first computed side; the real place fact overwrites in _place().
    _STATE.setdefault("short_side", {}).setdefault((day, short), side)
def _state_chain_idle(now, grace):
    """True when the round heartbeat is absent or older than grace."""
    live = _STATE.get("live") or {}
    return (not live) or ((now - float(live.get("at") or 0.0)) > grace)
def _is_t_signal_short(short):
    """T legs keep their own pacing; they are never signal-watched."""
    for code in (PARAMS.get("t_signal_codes") or {}).values():
        if str(code or "") and str(short or "").startswith(str(code)):
            return True
    return False
def _bucket_view(symbol, positions, tick, session_buy_amount, pending_buy_amount=0.0):
    """Fill the concentration buckets the sizing chain used to abstain on.
    stock_value is ALWAYS computed (THIS symbol's held value + this symbol's
    pending/session buys); industry/cluster are known only when the baked
    ownership maps carry the symbol -- an unknown bucket refuses the BUY at the
    gate (fail closed), so here the unknown simply reports known=False.
    2026-11-19 P0 (owner ruling "the single-name cap is about THAT name only"):
    stock_value used to sum EVERY position in the book. The 09:59:55 probe line
    proved it arithmetically -- equity 99156 x 35% = 34705, minus the whole book
    (one 002093 row at 33859) left `single_stock=846`, so every NEW name was
    refused with sizing_amount_unavailable (813 of 938 skips that round) until
    the 002093 position happened to be sold at 10:01:20. Go has always been per
    code (internal/engine/engine.go:2058 StockValue: stockVal[pureTsCode(code)],
    internal/paper/paper.go:1765-1773) and docs/FIX_PLAN_VWAP_DYNSIZE_20261026.md
    :401 says the single-name cap is a concentration backstop, NOT a total-
    position control -- the total-position brake is target_room.
    The industry/cluster legs stay whole-book on purpose: those caps are about
    the GROUP, not one name.
    """
    price = tick.get("last_price")
    target = _bare(symbol)
    own_buy = float(session_buy_amount or 0.0)
    if float(pending_buy_amount or 0.0) > own_buy:
        # Same-round sends live only in session memory; counter-visible pending buys survive a restart. max() keeps both from double-counting.
        own_buy = float(pending_buy_amount or 0.0)
    stock_value = own_buy
    for sym, row in (positions or {}).items():
        qty = (row or {}).get("qty") or 0.0
        if qty <= 0.0:
            continue
        if _bare(sym) != target:
            continue
        mark = price or ((row or {}).get("market_value") or 0.0) / qty
        if not mark or mark <= 0.0:
            mark = (row or {}).get("cost") or 0.0
        stock_value += qty * mark
    industry = (PARAMS.get("industry_map") or {}).get(symbol)
    concept = (PARAMS.get("concept_map") or {}).get(symbol)
    industry_value = 0.0
    industry_known = isinstance(industry, str) and bool(industry)
    concept_value = 0.0
    cluster_set = isinstance(concept, str) and bool(concept)
    if industry_known or cluster_set:
        for sym, row in (positions or {}).items():
            qty = (row or {}).get("qty") or 0.0
            if qty <= 0.0:
                continue
            mark = ((row or {}).get("market_value") or 0.0) / qty
            if not mark or mark <= 0.0:
                mark = (row or {}).get("cost") or 0.0
            value = qty * mark
            if industry_known and (PARAMS.get("industry_map") or {}).get(sym) == industry:
                industry_value += value
            if cluster_set and (PARAMS.get("concept_map") or {}).get(sym) == concept:
                concept_value += value
        if industry_known:
            industry_value += own_buy
        if cluster_set:
            concept_value += own_buy
    return {
        "stock_value": stock_value,
        "industry_known": industry_known,
        "industry_value": industry_value,
        "cluster_set": cluster_set,
        "cluster_value": concept_value,
    }
def _cash():
    """Available cash from the counter, or None (None blocks every buy)."""
    raw = _counter_rows("ACCOUNT")
    if raw is None:
        return None
    for item in raw:
        cash = _pick(getattr(item, "m_dAvailable", None), getattr(item, "m_dInstrumentValue", None))
        if cash is None:
            continue
        return _to_float(cash, 0.0)
    return None
def _ops_budget_used():
    """Place/cancel attempts inside the frequency window (session memory)."""
    window = float(PARAMS.get("ops_window_sec", 60))
    cutoff = _now_ts() - window
    _STATE["ops"] = [ts for ts in _STATE["ops"] if ts >= cutoff]
    return len(_STATE["ops"])
def _now_ts():
    """Epoch seconds without importing time at module level.
    The sandbox build we target exposes no clock import that we rely on, so we
    take the epoch from the counter's own tick data when available and fall
    back to a monotone round counter: an unreadable clock makes the stale test
    return None, which the cancel leg treats as "not stale" (unknown is never
    guessed old).
    """
    return time.time()
def _hhmm_now():
    """Wall clock 'HH:MM' (D7 readout only; the strategy's own clock)."""
    return datetime.now().strftime("%H:%M")
def _epoch_hhmmss_cn(ts):
    """Epoch seconds -> 'HH:MM:SS' Beijing wall clock (pure arithmetic).
    2026-12-10: the round_errors `since` readout rendered `ts % 86400`, i.e.
    UTC time-of-day, so a 09:41 restart printed `since=01:41` ("8 hours ago")
    on the box. China has no DST, so shifting by +28800s is exact -- the same
    idiom the staleness leg uses above. `time.strftime`/`fromtimestamp` stay
    off-limits (g2), so this is arithmetic only. Missing/zero stamp returns
    None; the caller renders '-', never a plausible-looking time.
    """
    if not ts:
        return None
    try:
        sod = (int(float(ts)) + 28800) % 86400
    except (TypeError, ValueError):
        return None
    return "%02d:%02d:%02d" % (sod // 3600, (sod % 3600) // 60, sod % 60)
def _trade_session_ok(moment=None):
    """Whitelist gate: trade only inside a trading day's two cash sessions.
    2026-11-13 owner ruling: no order and no cancel outside 09:30-11:30 /
    13:00-14:52 (lunch break included). The legacy no_*_windows lists are
    BLACKLISTS and let 00:00 straight through -- that is how the overnight
    orders landed. This gate is fail-closed: missing or empty session_windows
    refuses everything. run_round passes its own moment (one clock for the
    whole round); the _place/_cancel backstop passes none and therefore reads
    the real clock, so it can never be bypassed with a forged ctx.
    """
    if moment is None:
        # Inside a round, _place/_cancel inherit the round's clock so a test or a replay that pins the moment stays deterministic. Outside any
        # round the real clock is used -- never a caller-supplied ctx.
        moment = _STATE.get("round_moment")
    if moment is None:
        try:
            moment = now_cn()
        except Exception:  # noqa: BLE001 - a broken clock must refuse, not trade
            # Fail closed when Beijing clock is unavailable: never trade without a valid session.
            return False, "clock_unavailable"
    hhmm = hhmm_now(moment)
    day = day_key(moment)
    trading = rule_is_trading_day(PARAMS, {
        "weekday": moment.weekday(), "day": day,
        "closed_days": set(PARAMS.get("closed_days") or [])})
    if not trading:
        return False, "not_trading_day"
    windows = PARAMS.get("session_windows")
    if not isinstance(windows, (list, tuple)) or not windows:
        return False, "session_windows_missing"
    if not rule_window_hit(PARAMS, windows, hhmm):
        return False, "outside_trading_session"
    return True, "ok"
def _open_buys_roll(day):
    """Day rollover drops the whole journal (never a clock across midnight)."""
    if _STATE.get("open_buys_day") != day:
        _STATE["open_buys_day"] = day
        _STATE["open_buys"] = {}
def _open_buys_record(day, symbol, qty, price, short):
    """One accepted strategic buy -> one reservation. Called ONLY after _place."""
    _open_buys_roll(day)
    qty = _to_float(qty, 0.0)
    price = _to_float(price, 0.0)
    if qty <= 0.0 or price <= 0.0:
        return
    _STATE["open_buys"][(day, _bare(symbol))] = {
        "qty": qty, "price": price, "short": str(short or ""), "at": _now_ts()}
def _open_buys_release(day, symbol):
    _STATE["open_buys"].pop((day, _bare(symbol)), None)
def _open_buys_settle(day, orders):
    """Drop entries the counter has proved dead.
    Two proofs, both required: the symbol HAS a row today (so "not visible yet"
    is not evidence), and no row of it is still working. A grace window covers
    the seconds between _place and the table, and the case where the row never
    lands at all. Same posture as _reconcile_session_intents -- do NOT simplify
    this to `if not rows: release`, that drops the reservation in the first two
    seconds after the order, which is exactly when it is needed.
    """
    grace = _to_float(PARAMS.get("open_buys_grace_sec"), 0.0)
    seen = {}
    for row in orders or []:
        sym = _bare((row or {}).get("symbol"))
        if sym:
            seen.setdefault(sym, []).append(row or {})
    now = _now_ts()
    for key in list((_STATE.get("open_buys") or {}).keys()):
        entry_day, sym = key
        if entry_day != day:
            _STATE["open_buys"].pop(key, None)
            continue
        rows = seen.get(sym)
        if rows:
            if not any(r.get("terminal") is False for r in rows):
                _STATE["open_buys"].pop(key, None)
            continue
        entry = _STATE["open_buys"].get(key) or {}
        if grace > 0.0 and now - _to_float(entry.get("at"), 0.0) >= grace:
            _STATE["open_buys"].pop(key, None)
def _open_buys_merge(day, counter_rows):
    """Counter rows + journal, one row per symbol, MAX of the two amounts.
    Both sides are folded to AMOUNT before the comparison. The counter side is
    (shares, price) and the journal side is (qty, price); comparing a share
    count against a money amount would silently let the smaller unit win, and
    the two are not the same ticket anyway -- they describe the SAME order, so
    the rule is MAX, never SUM.
    """
    loose = []
    by_symbol = {}
    for row in counter_rows or []:
        row = dict(row or {})
        sym = str(row.get("symbol") or "")
        if not sym:
            # No symbol: it cannot be merged with anything, but it must NOT be dropped -- an unattributed working buy still occupies money.
            # Keep it verbatim so every consumer sees the original shape.
            loose.append(row)
            continue
        slot = by_symbol.get(sym)
        if slot is None:
            by_symbol[sym] = row
            continue
        # Two working tickets on the SAME symbol: within one source the money adds up (that is two real orders, not one ticket seen twice). Fold
        # BOTH sides to AMOUNT first: a sized row is (shares, price) while an unreadable one already carries (amount, 1.0) -- summing "shares"
        # across those two units would multiply the money by the share price.
        slot_amt = float(slot.get("remain") or 0.0) * float(slot.get("price") or 0.0)
        row_amt = float(row.get("remain") or 0.0) * float(row.get("price") or 0.0)
        total = slot_amt + row_amt
        by_symbol[sym] = {"symbol": sym, "qty": total, "remain": total, "price": 1.0}
    for (entry_day, sym), entry in (_STATE.get("open_buys") or {}).items():
        if entry_day != day:
            continue
        amount = float((entry or {}).get("qty") or 0.0) * float((entry or {}).get("price") or 0.0)
        slot = by_symbol.get(sym)
        current = 0.0 if slot is None else float(slot.get("remain") or 0.0) * float(slot.get("price") or 0.0)
        if amount <= current:
            continue
        # The journal amount wins: one row worth exactly that money. price=1.0 keeps `remain * price` equal to the amount the callers read.
        by_symbol[sym] = {"symbol": sym, "qty": amount, "remain": amount, "price": 1.0}
    return loose + list(by_symbol.values())
def _pending_buy_rows(orders):
    """Open BUY orders that still reserve budget, in rules_sizing row shape.
    2026-11-19 owner ruling "pending orders MUST occupy the budget". Two
    defects kept this list empty all day:
      * the ORDER table read as 0 rows (see _live_orders -- wrong remark field);
      * even with rows, the filter only accepted the baked `buy_signals`
        prefixes, which is `pullback_buy` -> "PB". Every factor_composite buy
        ("FC...") that actually traded today was excluded by construction.
    The side is now read from the counter row (_order_side) instead of guessed
    from a prefix. An unproven side is treated as a BUY: over-reserving only
    refuses buys, while under-reserving is the overshoot this exists to stop.
    Terminal rows and fully traded rows reserve nothing.
    """
    known = set(str(v) for v in (PARAMS.get("signal_codes") or {}).values() if v)
    out = []
    for row in orders or []:
        # Zero-fill terminal (manual cancel / counter rejected / cancelled) releases the budget at once; room recovers in the same round.
        if (row or {}).get("terminal") is not False or bool((row or {}).get("cancel_like")):
            continue
        side = str((row or {}).get("side") or "")
        if side == "sell":
            continue
        if not side:
            # No side field on this build: fall back to "one of OUR signal
            # short codes" so another program's dashed remark is still skipped.
            short = str((row or {}).get("short_code") or "")
            if not any(short.startswith(prefix) for prefix in known):
                continue
        qty = float((row or {}).get("qty") or 0.0) - float((row or {}).get("traded") or 0.0)
        price = float((row or {}).get("price") or 0.0)
        if qty <= 0.0 or price <= 0.0:
            # A fully traded row (qty>0, price>0, remain 0) is genuinely empty; only a row whose SIZE FIELDS are unreadable must reserve. That
            # distinction comes from _live_orders, which sees the raw object.
            if not bool((row or {}).get("size_unknown")):
                continue
            # 2026-11-26 P0: DO NOT DROP. A working buy whose size cannot be read still occupies money -- the counter has frozen it (live
            # 09:33:05: cash 81366 -> 61777 while this list stayed empty). Reserve the single-order cap, which is the most this ticket can
            # consume; over-reserving only refuses buys, under-reserving is exactly the 39,198 overshoot this exists to stop. If even the cap
            # is unreadable the build gate g10 has already refused to publish. 2026-12-10 CLOUD-BOX-UNIFY ITEM-4: `order_amount_cap` now means
            # "per-order cap" ONLY (0 = off). The money a working buy freezes is a separate idea -- `pending_reserve_amount` (default 30k) -- so
            # zeroing the cap must not make this estimate collapse to 0.
            cap = _to_float(PARAMS.get("pending_reserve_amount"), 0.0)
            if cap <= 0.0:
                cap = _to_float(PARAMS.get("min_order_amount"), 0.0)
            if cap <= 0.0:
                continue
            out.append({"symbol": _bare((row or {}).get("symbol")),
                        "qty": cap, "remain": cap, "price": 1.0,
                        "size_unknown": True})
            continue
        out.append({"symbol": _bare((row or {}).get("symbol")),
                    "qty": qty, "remain": qty, "price": price})
    # WQ1 / 490: external/manual working orders are never ours to cancel, but their
    # readable exposure must not disappear from the account budget. Unknown side/qty/
    # price reserves the single-order cap (over-reserve only refuses buys).
    q = _STATE.get("order_read_quality") or {}
    for ext in (q.get("external_reserve") or []):
        if not isinstance(ext, dict):
            continue
        if str(ext.get("side") or "") == "sell":
            continue
        eq = _to_float(ext.get("qty"), 0.0)
        ep = _to_float(ext.get("price"), 0.0)
        if eq <= 0.0 or ep <= 0.0:
            cap = _to_float(PARAMS.get("pending_reserve_amount"), 0.0)
            if cap <= 0.0:
                cap = _to_float(PARAMS.get("min_order_amount"), 0.0)
            if cap <= 0.0:
                continue
            out.append({"symbol": _bare(ext.get("symbol")),
                        "qty": cap, "remain": cap, "price": 1.0, "size_unknown": True})
            continue
        out.append({"symbol": _bare(ext.get("symbol")),
                    "qty": eq, "remain": eq, "price": ep})
    return _open_buys_merge(day_key(now_cn()), out)
def _reconcile_session_intents(orders, day):
    """Release same-day buy journals the counter has proved dead.
    MANUAL-CANCEL-FIX (owner report 2026-11-19). Cancelling an unfilled order --
    from this strategy's stale leg OR by hand in the client -- leaves three
    session journals pointing at it: `sent` (order dedup), `buy_intents` (one
    intent per symbol per day) and `buy_amounts` (the money charged to today's
    budget). Only the auto-cancel path used to drop `sent`, so after a MANUAL
    cancel the name stayed blocked for the whole day AND its money stayed
    counted: the reported "cancel does nothing, no new order appears".
    The proof standard matches `counter_codes` (owner ruling 2026-11-17): the
    intent is dead only when the counter shows at least one row for that symbol
    AND every row of it today is cancelled-without-fill. A symbol with NO row
    yet stays journaled -- the ORDER table is seconds late, and dropping the
    journal on "not visible yet" would double-buy the same intent.
    RELEASE-BUDGET (same day, second half): one cancelled row releases the
    journal ONCE. Without that counter the re-placed order would be released
    again next round by the very rows that justified the first release (the new
    ticket needs seconds to show up), and the same name would be bought twice.
    The proof is the order id: a release consumes the cancelled ids it saw, and
    an id-less row cannot prove novelty, so it releases nothing (fail-closed).
    """
    if _STATE.get("released_day") != day:
        _STATE["released_day"] = day
        _STATE["released_orders"] = set()
    if "released_orders" not in _STATE:
        _STATE["released_orders"] = set()
    seen = {}
    for row in orders or []:
        sym = _bare((row or {}).get("symbol"))
        if not sym:
            continue
        seen.setdefault(sym, []).append(row or {})
    # One entry per SYMBOL (not per journal key): `sent` is keyed by short code and `buy_intents` by symbol, so iterating both lists would release the
    # same name twice and report it under two different labels.
    keys = {}
    for entry in list(_STATE["sent"]):
        if entry[0] == day:
            keys.setdefault(entry[1], set()).add(entry[2])
    for entry in list(_STATE["buy_intents"]):
        if entry[0] == day:
            keys.setdefault(entry[1], set())
    released = []
    for sym in sorted(keys):
        rows = seen.get(_bare(sym))
        # One zero-fill terminal row proves the intent is dead, but a working buy on the same symbol means a NEW intent; never release for it.
        if not rows or not any(bool(r.get("cancel_like")) for r in rows):
            continue
        # Any row that actually traded (or still works) keeps the whole
        # symbol blocked: one dead row must not free a live intent.
        if any(((r.get("terminal") is False and not bool(r.get("cancel_like"))) or
                (r.get("traded") or 0) > 0) for r in rows):
            continue
        # A SELL row that was cancelled proves nothing about the buy intent.
        # An unproven side is treated the same way: releasing is the direction
        # that allows a second buy, so an unknown side must not release.
        if not all(str(r.get("side") or "") == "buy" for r in rows):
            continue
        fresh = [str(r.get("order_id") or "") for r in rows]
        fresh = [oid for oid in fresh if oid and oid not in _STATE["released_orders"]]
        if not fresh:
            continue
        _STATE["released_orders"].update(fresh)
        shorts = keys.get(sym) or set()
        for short in shorts:
            _STATE["sent"].discard((day, sym, short))
        _STATE["buy_intents"].discard((day, sym))
        _STATE["buy_amounts"].pop((day, sym), None)
        _open_buys_release(day, sym)
        labels = sorted(short for short in shorts if short)
        released.append(labels[0] if labels else _bare(sym))
    if released:
        _log("journal_release cancelled_unfilled=%s" % ",".join(sorted(set(released))[:8]))
        # Budget release readout: name the dead tickets so a manual cancel is visible in the same log as sizing room recovery.
        dead = sorted({str(r.get("order_id") or "") for sym in keys
                       for r in (seen.get(_bare(sym)) or []) if bool(r.get("cancel_like"))})
        _log("BUDGET-RELEASE reason=zero_fill_terminal orders=%s" % ",".join(dead[:8]))
    return released
def _pending_amount_for(symbol, pending_rows):
    """Money still working on the counter for THIS symbol (unfilled part)."""
    target = _bare(symbol)
    total = 0.0
    for row in pending_rows or []:
        if str((row or {}).get("symbol") or "") != target:
            continue
        total += float((row or {}).get("remain") or 0.0) * float((row or {}).get("price") or 0.0)
    return total
def _turnover_pct_of(tick, pre):
    """Today's turnover percent: cumulative amount / (prev_close * float_shares) * 100.
    2026-11-19 owner: bake float shares so the T liquidity gate can actually run.
    Until today the carrier never had `turnover_pct` at all (grep: zero writers),
    so `t_min_turnover_pct=1.5` refused every name every round with
    `turnover_unavailable` -- a gate that can never pass is a gate that silently
    closed the whole T layer.
    Inputs are deliberately narrow and every miss returns None (the gate then
    keeps treating the name as "not passed", which is the honest direction):
      * float_shares comes BAKED from the cloud (scripts/pregen_carrier_factors_gz.py,
        Tencent quote fields); the sandbox cannot fetch it;
      * prev_close comes from the tick, falling back to the baked precalc value;
      * amount is the tick's cumulative turnover in yuan (same field the VWAP uses).
    Units: amount(yuan) / (yuan-per-share * shares) = a pure ratio; x100 = percent.
    """
    try:
        shares = float((pre or {}).get("float_shares") or 0.0)
    except (TypeError, ValueError):
        return None
    if shares <= 0.0:
        return None
    tick = tick or {}
    amount = tick.get("amount")
    if amount is None:
        amount = (pre or {}).get("amount")
    prev = tick.get("prev_close")
    if prev is None:
        prev = (pre or {}).get("prev_close")
    try:
        amount = float(amount)
        prev = float(prev)
    except (TypeError, ValueError):
        return None
    if amount <= 0.0 or prev <= 0.0:
        return None
    cap = prev * shares
    if cap <= 0.0:
        return None
    return amount / cap * 100.0
def _float_mcap_yi_of(tick, pre):
    """Free-float market cap in CNY 100M (CNY 100M), or None when unreadable.
    2026-11-20 (T-TURNOVER-TIER): the Turnover gate on the cloud side is now a
    ladder keyed by float market cap (>=500100M -> 0.40%, 100-500100M -> 0.60%,
    <100100M -> 1.50%). The carrier must compute the SAME key with the SAME
    inputs it already uses for turnover_pct -- `prev_close * float_shares` --
    otherwise the two sides would disagree on which tier a name sits in.
      * float_shares is baked from the cloud (the sandbox cannot fetch it);
      * prev_close comes from the tick, falling back to the baked precalc row;
      * every miss is None, and rules_t then falls back to the strictest flat
        floor rather than silently widening the gate.
    """
    try:
        shares = float((pre or {}).get("float_shares") or 0.0)
    except (TypeError, ValueError):
        return None
    if shares <= 0.0:
        return None
    tick = tick or {}
    prev = tick.get("prev_close")
    if prev is None:
        prev = (pre or {}).get("prev_close")
    try:
        prev = float(prev)
    except (TypeError, ValueError):
        return None
    if prev <= 0.0:
        return None
    cap = prev * shares
    if cap <= 0.0:
        return None
    return cap / 1e8
def _instrument_meta(ContextInfo, symbol):
    """One instrument-detail read -> per-side board prices and display name.
    DRAGON-UPSTOP-FIX 2026-12-17: ST board bands vary (5/10/20/30%) and are
    authoritative only from the client. Parses each side independently (finite
    and positive else None) and the name from InstrumentName/AbbrevName; any
    exception is swallowed into an empty result (the caller caches negative
    results too so a missing API is not retried every round). Literal getattr
    and literal keys only (g2).
    """
    empty = {"up": None, "down": None, "name": "", "shares_per_lot": 100}
    getter = getattr(ContextInfo, "get_instrument_detail", None)
    if not callable(getter):
        return empty
    try:
        detail = getter(_qmt_code(symbol))
    except Exception:
        return empty
    if not isinstance(detail, dict):
        return empty
    out = {"up": None, "down": None, "name": "", "shares_per_lot": 100}
    for key in ("UpStopPrice", "DownStopPrice"):
        value = _finite_pos(detail.get(key))
        if value is None:
            continue
        if key == "UpStopPrice":
            out["up"] = value
        else:
            out["down"] = value
    # DAILY-BARS-BOX 2026-12-28: QMT daily volume is in lots; read the instrument's shares-per-lot factor (VolumeMultiple, default 100).
    mult = _finite_pos(detail.get("VolumeMultiple"))
    if mult is not None:
        shares = int(round(mult))
        if shares >= 1:
            out["shares_per_lot"] = shares
    for key in ("InstrumentName", "AbbrevName"):
        raw = detail.get(key)
        if isinstance(raw, str) and raw.strip():
            out["name"] = raw.strip()
            break
    return out
def _board_meta_of(ContextInfo, symbol, day):
    """Per-(day, symbol) instrument meta cache, including negative results."""
    if _STATE.get("board_day") != day:
        _STATE["board_day"] = day
        _STATE["board_meta"] = {}
    cache = _STATE.get("board_meta")
    if not isinstance(cache, dict):
        cache = {}
        _STATE["board_meta"] = cache
    cached = cache.get(symbol)
    if isinstance(cached, dict):
        return cached
    meta = _instrument_meta(ContextInfo, symbol)
    cache[symbol] = meta
    return meta
def _resolve_board_limits(ContextInfo, symbol, day, pre):
    """Resolve today's (up_stop, down_stop, name) for one symbol.
    DRAGON-UPSTOP-FIX 2026-12-17: instrument is authoritative per side; a side
    missing from the instrument may only fall back to a precalc value whose
    *_day equals today's day (and is finite positive). Yesterday's baked row is
    never reused. Name prefers the instrument name, else the baked stocks name.
    """
    pre = pre if isinstance(pre, dict) else {}
    meta = _board_meta_of(ContextInfo, symbol, day)
    up = _finite_pos(meta.get("up"))
    down = _finite_pos(meta.get("down"))
    name = ""
    raw_name = meta.get("name")
    if isinstance(raw_name, str) and raw_name.strip():
        name = raw_name.strip()
    if up is None and pre.get("up_stop_day") == day:
        up = _finite_pos(pre.get("up_stop"))
    if down is None and pre.get("down_stop_day") == day:
        down = _finite_pos(pre.get("down_stop"))
    if not name:
        pre_name = pre.get("name")
        if isinstance(pre_name, str) and pre_name.strip():
            name = pre_name.strip()
    return up, down, name
def _instrument_limit_prices(ContextInfo, symbol):
    """Exact (limit_up, limit_down) prices from the instrument detail.
    Owner 2026-12-01: every limit order must sit inside today's board prices;
    a VWAP-0.7% pullback below the limit-down price is an instant invalid order
    (live 002771 at 19.52 vs down 19.66). Literal keys only (g2); None when the
    API is absent or either price is unusable -> caller stays fail-closed.
    """
    getter = getattr(ContextInfo, "get_instrument_detail", None)
    if not callable(getter):
        return None
    try:
        detail = getter(_qmt_code(symbol))
    except Exception:
        return None
    if not isinstance(detail, dict):
        return None
    out = []
    for key in ("UpStopPrice", "DownStopPrice"):
        try:
            value = float(detail.get(key))
        except (TypeError, ValueError):
            return None
        if value <= 0.0:
            return None
        out.append(value)
    return tuple(out)
def _limit_pct_of(plan):
    """Baked board band percent for this name, or None when it cannot be known.
    HUANGTAI-TP-AUDIT-20261207 (owner ruling #1): the percent is NOT recomputed
    on the box. The cloud bakes `tp_plan[code].limit_pct` (numeric source is
    `assetclass.LimitPct` / today's stk_limit) so this file only ever reads ONE
    number and never grows a second prefix table. DRAGON-UPSTOP-FIX 2026-12-17:
    the old narrowest-band fallback (ST 4.9%) is removed; since 2026-07-06
    main-board ST is 10% (same as ordinary main board, ChiNext/STAR ST 20%,
    BSE ST 30%), so the cloud bakes the board band for ST as well and
    authoritative instrument prices still win in _clamp_sell_price. A missing
    or non-positive baked value returns None and the caller stays fail-closed.
    """
    if isinstance(plan, dict):
        baked = _to_float(plan.get("limit_pct"), None)
        if baked is not None and baked > 0.0:
            return baked
    return None
def _clamp_sell_price(ContextInfo, symbol, price, ctx):
    """Clamp a sell limit price into today's board band -> (price, source).
    HUANGTAI-TP-AUDIT-20261207 (owner ruling #1): three-level degrade, NOT
    "unknown means don't sell":
      1. `instrument`  -- exact UpStopPrice/DownStopPrice from the client;
      2. `tick_prev`   -- tick.prev_close * baked limit_pct;
      3. `baked_prev`  -- tp_plan[code].prev_close * baked limit_pct;
      4. `none`        -- nothing usable: the caller refuses (sell_limit_unknown).
    `source` travels into the round summary and the order remark so a later
    rebuild can tell which leg produced the band. The clamp direction is
    deliberate: a price outside the band is pulled to the boundary, never
    rejected (only a completely unknowable band rejects).
    """
    p = _to_float(price, None)
    if p is None or p <= 0.0:
        return None, "none"
    up = None
    down = None
    source = "instrument"
    bounds = _instrument_limit_prices(ContextInfo, symbol)
    if bounds:
        up, down = bounds
    else:
        plan = _tp_plan_of(ctx.get("day") or "", symbol)
        pct = _limit_pct_of(plan)
        prev = _to_float(ctx.get("prev_close"), None)
        source = "tick_prev"
        if prev is None or prev <= 0.0:
            prev = _to_float((plan or {}).get("prev_close"), None)
            source = "baked_prev"
        if prev is None or prev <= 0.0 or pct is None or pct <= 0.0:
            return None, "none"
        up = round(prev * (1.0 + pct / 100.0), 2)
        down = round(prev * (1.0 - pct / 100.0), 2)
    if up is None or down is None or up <= 0.0 or down <= 0.0:
        return None, "none"
    if p > up:
        p = up
    if p < down:
        p = down
    return round(p, 2), source
def _tp_leg_of_short(short):
    """'take_profit' / 'take_profit_clear' when `short` is that leg's code+code.
    The requote code (`TPR`, owner ruling #3) maps to the SAME `take_profit`
    leg on purpose: a requote is still the same ladder step, so it shares the
    placement counter and never becomes a third leg. The Go side mirrors this
    in `carrierTPLegOfShort`, otherwise a TPR fill would be unattributable.
    """
    codes = PARAMS.get("signal_codes") or {}
    pairs = (("take_profit", "take_profit"), ("take_profit_clear", "take_profit_clear"),
             ("take_profit_requote", "take_profit"))
    for name, leg in pairs:
        code = str(codes.get(name) or "")
        if code and _short_is(short, code):
            return leg
    return ""
def _protective_leg_of_signal(signal):
    """stop_loss/reduce protective leg detection: prefer signal['kind'],
    fall back to short code; returns the ladder kind name (stop_loss/reduce).
    Deliberately independent from `_tp_leg_of_short`: that helper still feeds
    the remark_reason="tp" branch, and folding SL/RD into it would pollute the
    order remark attribution.
    """
    kind = str((signal or {}).get("kind") or "")
    if kind in ("stop_loss", "reduce", "reduce_position"):
        return "reduce" if kind == "reduce_position" else kind
    short = str((signal or {}).get("short_code") or "")
    codes = PARAMS.get("signal_codes") or {}
    for code_key, kind_name in (("stop_loss", "stop_loss"),
                                ("reduce_position", "reduce")):
        code = str(codes.get(code_key) or "")
        if code and _short_is(short, code):
            return kind_name
    return ""
# --------------------------------------------------------------------------- VWAP-PULLBACK-DYNAMIC (2026-12-21): target-fill-rate quantile calibration.
# Pure helpers placed in the template (not in the ported rule layer). Every threshold is read from PARAMS; missing keys always fall back to the base
# pullback pct. No file/socket/clock; dates come from the round moment passed by the caller, never from the host local timezone. Mirrors
# internal/vwapcalib/vwapcalib.go line for line (parity fixture shared). ---------------------------------------------------------------------------
def _vwap_pullback_normalize_day(text):
    """Normalize YYYY-MM-DD / YYYYMMDD to compact YYYYMMDD, or '' when invalid."""
    if not isinstance(text, str):
        return ""
    if len(text) == 8:
        compact = text
    elif len(text) == 10:
        if text[4] != "-" or text[7] != "-":
            return ""
        compact = text[0:4] + text[5:7] + text[8:10]
    else:
        return ""
    for ch in compact:
        if not ("0" <= ch <= "9"):
            return ""
    year = int(compact[0:4])
    month = int(compact[4:6])
    day = int(compact[6:8])
    if year < 1900 or year > 2999 or month < 1 or month > 12 or day < 1 or day > 31:
        return ""
    return compact
def _vwap_pullback_parse_hhmm(text):
    """Strict HH:MM -> minutes since midnight, or None."""
    if not isinstance(text, str) or len(text) != 5 or text[2] != ":":
        return None
    for idx in (0, 1, 3, 4):
        if not ("0" <= text[idx] <= "9"):
            return None
    hour = int(text[0:2])
    minute = int(text[3:5])
    if hour > 23 or minute > 59:
        return None
    return hour * 60 + minute
def _vwap_pullback_stamp_parts(stamp):
    """QMT bar stamp -> (YYYYMMDD, HHMM) / (YYYYMMDD, None) / None.
    Only ASCII digits plus - : . and whitespace are allowed. Total digit count
    must be 8 / 12 / 14 (dates, YYYYMMDDHHMM, YYYYMMDDHHMMSS); 10/13-digit unix
    epoch stamps are rejected on purpose. Years must start with '20'.
    """
    text = str(stamp)
    if not text:
        return None
    for ch in text:
        if not (("0" <= ch <= "9") or ch in "-:. \t\r\n"):
            return None
    digits = "".join(ch for ch in text if "0" <= ch <= "9")
    if len(digits) not in (8, 12, 14):
        return None
    if digits[0:2] != "20":
        return None
    month = int(digits[4:6])
    day = int(digits[6:8])
    if month < 1 or month > 12 or day < 1 or day > 31:
        return None
    day_compact = digits[0:8]
    if len(digits) >= 12:
        hour = int(digits[8:10])
        minute = int(digits[10:12])
        if hour > 23 or minute > 59:
            return None
    if len(digits) == 14:
        second = int(digits[12:14])
        if second > 59:
            return None
    if len(digits) == 8:
        return (day_compact, None)
    return (day_compact, digits[8:12])
def _vwap_pullback_bucket_of(hhmm, edges):
    """Bucket index for hhmm in half-open [start, end) edges, or -1."""
    minute = _vwap_pullback_parse_hhmm(hhmm)
    if minute is None or not isinstance(edges, (list, tuple)):
        return -1
    for idx, edge in enumerate(edges):
        if not isinstance(edge, (list, tuple)) or len(edge) < 2:
            continue
        start = _vwap_pullback_parse_hhmm(edge[0])
        end = _vwap_pullback_parse_hhmm(edge[1])
        if start is None or end is None or start >= end:
            continue
        if start <= minute < end:
            return idx
    return -1
def _vwap_pullback_series(payload, field, symbol):
    """Numeric column out of a market-data payload (close/low/volume/amount)."""
    if not isinstance(payload, dict):
        return []
    entry = payload.get(symbol, payload)
    if field == "close":
        data = getattr(entry, "close", None)
    elif field == "low":
        data = getattr(entry, "low", None)
    elif field == "volume":
        data = getattr(entry, "volume", None)
    elif field == "amount":
        data = getattr(entry, "amount", None)
    else:
        return []
    if data is None and isinstance(entry, dict):
        data = entry.get(field)
    if data is None:
        return []
    try:
        return [_to_float(item, 0.0) for item in list(data)]
    except (TypeError, ValueError):
        return []
def _vwap_pullback_unit_divisor(bars, candidates, lo, hi):
    """Pick the first unit divisor that lands amount/volume inside sanity band."""
    if not bars or lo is None or hi is None or lo <= 0.0 or hi <= lo:
        return None
    tot_amt = 0.0
    tot_vol = 0.0
    for bar in bars:
        amount = _to_float(bar.get("amount"), 0.0)
        volume = _to_float(bar.get("volume"), 0.0)
        close = _to_float(bar.get("close"), 0.0)
        if amount <= 0.0 and close > 0.0 and volume > 0.0:
            # Upstream minute tables often store amount=0 while vol is valid (same fallback as internal/tcalib). Without it VWAP collapses to 0.
            amount = close * volume
        if amount > 0.0:
            tot_amt += amount
        if volume > 0.0:
            tot_vol += volume
    if tot_amt <= 0.0 or tot_vol <= 0.0:
        return None
    ref = _to_float(bars[-1].get("close"), 0.0)
    if ref <= 0.0:
        return None
    raw = tot_amt / tot_vol
    divs = []
    seen = set()
    raw_cands = [1.0]
    if isinstance(candidates, (list, tuple)):
        raw_cands.extend(candidates)
    for cand in raw_cands:
        if isinstance(cand, bool):
            continue
        div = _to_float(cand, 0.0)
        if div <= 0.0 or not math.isfinite(div) or div in seen:
            continue
        seen.add(div)
        divs.append(div)
    for div in divs:
        value = raw / div
        if lo * ref <= value <= hi * ref:
            return div
    return None
def _vwap_pullback_index_pair(item):
    """Read one (day, close) pair from a dict or a 2-tuple/list."""
    if isinstance(item, dict):
        return item.get("day"), item.get("close")
    if isinstance(item, (list, tuple)) and len(item) >= 2:
        return item[0], item[1]
    return None, None
def _vwap_pullback_regime_labels(index_bars, ma_window, lookback, today):
    """Strictly causal bull/range/bear label per index day (< today)."""
    try:
        ma_win = int(ma_window)
        slope = int(lookback)
    except (TypeError, ValueError):
        return {}
    if ma_win <= 0 or slope <= 0:
        return {}
    today_compact = _vwap_pullback_normalize_day(today)
    by_day = {}
    if isinstance(index_bars, (list, tuple)):
        for item in index_bars:
            raw_day, raw_close = _vwap_pullback_index_pair(item)
            day = _vwap_pullback_normalize_day(raw_day)
            close = _to_float(raw_close, 0.0)
            if not day or close <= 0.0:
                continue
            if today_compact and day >= today_compact:
                continue
            by_day[day] = close
    rows = sorted(by_day.items(), key=lambda pair: pair[0])
    labels = {}
    for idx, (day, _close) in enumerate(rows):
        pre = rows[:idx]
        if len(pre) < ma_win + slope:
            labels[day] = "range"
            continue
        ref_idx = len(pre) - 1
        ma_ref = sum(pre[k][1] for k in range(ref_idx - ma_win + 1, ref_idx + 1)) / float(ma_win)
        prev_end = ref_idx - slope
        ma_prev = sum(pre[k][1] for k in range(prev_end - ma_win + 1, prev_end + 1)) / float(ma_win)
        close_ref = pre[ref_idx][1]
        if close_ref > ma_ref and ma_ref > ma_prev:
            labels[day] = "bull"
        elif close_ref < ma_ref and ma_ref < ma_prev:
            labels[day] = "bear"
        else:
            labels[day] = "range"
    return labels
def _vwap_pullback_quantile(samples, q):
    """Linear-interpolation quantile (numpy default style); clamps q to [0,1]."""
    if not samples:
        return 0.0
    cp = sorted(float(v) for v in samples)
    if q < 0.0:
        q = 0.0
    if q > 1.0:
        q = 1.0
    pos = q * float(len(cp) - 1)
    lo = int(math.floor(pos))
    hi = int(math.ceil(pos))
    if lo < 0:
        lo = 0
    if hi > len(cp) - 1:
        hi = len(cp) - 1
    if lo == hi:
        return cp[lo]
    return cp[lo] + (cp[hi] - cp[lo]) * (pos - float(lo))
def _vwap_pullback_empty_curve():
    return {"cells": {}, "cell_samples": {}, "bucket_pooled": {},
            "bucket_samples": {}, "all": 0.0, "all_samples": 0, "has_all": False}
def _vwap_pullback_pos_int(value):
    return isinstance(value, int) and not isinstance(value, bool) and value > 0
def _vwap_pullback_cfg_valid(cfg):
    """Shared config validity gate (invalid -> empty curve / fallback base)."""
    if not isinstance(cfg, dict):
        return False
    fill_prob = _to_float(cfg.get("fill_prob"), 0.0)
    if not (0.0 < fill_prob < 1.0) or not math.isfinite(fill_prob):
        return False
    for key in ("calib_days", "min_samples", "min_bars_per_day",
                "ma_window", "slope_lookback", "scale_minutes", "forward_sec"):
        if not _vwap_pullback_pos_int(cfg.get(key)):
            return False
    pct_min = _to_float(cfg.get("pct_min"), 0.0)
    pct_max = _to_float(cfg.get("pct_max"), 0.0)
    if not math.isfinite(pct_min) or not math.isfinite(pct_max):
        return False
    if pct_min <= 0.0 or pct_max < pct_min:
        return False
    edges = cfg.get("bucket_edges")
    if not isinstance(edges, (list, tuple)) or not edges:
        return False
    for edge in edges:
        if not isinstance(edge, (list, tuple)) or len(edge) < 2:
            return False
        start = _vwap_pullback_parse_hhmm(edge[0])
        end = _vwap_pullback_parse_hhmm(edge[1])
        if start is None or end is None or start >= end:
            return False
    cands = cfg.get("unit_candidates")
    if not isinstance(cands, (list, tuple)) or not cands:
        return False
    for cand in cands:
        if isinstance(cand, bool):
            return False
        div = _to_float(cand, 0.0)
        if div <= 0.0 or not math.isfinite(div):
            return False
    lo = _to_float(cfg.get("sanity_lo"), 0.0)
    hi = _to_float(cfg.get("sanity_hi"), 0.0)
    if not math.isfinite(lo) or not math.isfinite(hi) or lo <= 0.0 or hi <= lo:
        return False
    return True
def _vwap_pullback_build_curve(bars_by_day, index_bars, today, cfg):
    """Build the quantile curve from historical complete days (< today)."""
    curve = _vwap_pullback_empty_curve()
    if not _vwap_pullback_cfg_valid(cfg):
        return curve
    today_compact = _vwap_pullback_normalize_day(today)
    if not today_compact:
        return curve
    if not isinstance(bars_by_day, dict):
        return curve
    min_bars = int(cfg["min_bars_per_day"])
    by_day = {}
    for raw_day in sorted(bars_by_day.keys(), key=lambda key: str(key)):
        bars = bars_by_day.get(raw_day)
        day = _vwap_pullback_normalize_day(raw_day)
        if not day or day >= today_compact or not isinstance(bars, (list, tuple)):
            continue
        if len(bars) < min_bars:
            continue
        cp = [dict(bar) for bar in bars if isinstance(bar, dict)]
        if len(cp) < min_bars:
            continue
        cp.sort(key=lambda bar: str(bar.get("hhmm") or ""))
        by_day[day] = cp
    days = sorted(by_day.keys())
    calib_days = int(cfg["calib_days"])
    if len(days) > calib_days:
        days = days[len(days) - calib_days:]
    if not days:
        return curve
    labels = _vwap_pullback_regime_labels(index_bars, cfg["ma_window"],
                                           cfg["slope_lookback"], today_compact)
    cell_samples = {}
    bucket_samples = {}
    all_samples = []
    edges = cfg["bucket_edges"]
    forward_sec = int(cfg["forward_sec"])
    sanity_lo = _to_float(cfg["sanity_lo"], 0.0)
    sanity_hi = _to_float(cfg["sanity_hi"], 0.0)
    unit_cands = cfg["unit_candidates"]
    for day in days:
        bars = by_day[day]
        div = _vwap_pullback_unit_divisor(bars, unit_cands, sanity_lo, sanity_hi)
        if div is None:
            continue
        minutes = []
        for bar in bars:
            parsed = _vwap_pullback_parse_hhmm(bar.get("hhmm"))
            minutes.append(-1 if parsed is None else parsed)
        regime = labels.get(day, "range")
        if regime not in ("bull", "bear"):
            regime = "range"
        cum_amt = 0.0
        cum_vol = 0.0
        for i, bar in enumerate(bars):
            amount = _to_float(bar.get("amount"), 0.0)
            volume = _to_float(bar.get("volume"), 0.0)
            close = _to_float(bar.get("close"), 0.0)
            if amount <= 0.0 and close > 0.0 and volume > 0.0:
                amount = close * volume
            if amount > 0.0:
                cum_amt += amount
            if volume > 0.0:
                cum_vol += volume
            if minutes[i] < 0:
                continue
            low = _to_float(bar.get("low"), 0.0)
            if amount <= 0.0 or volume <= 0.0 or close <= 0.0 or low <= 0.0 or cum_vol <= 0.0:
                continue
            vwap = (cum_amt / cum_vol) / div
            if vwap <= 0.0:
                continue
            forward_low = None
            for j in range(i + 1, len(bars)):
                if minutes[j] < 0:
                    continue
                diff_sec = (minutes[j] - minutes[i]) * 60
                if diff_sec <= 0:
                    continue
                if diff_sec > forward_sec:
                    break
                low_j = _to_float(bars[j].get("low"), 0.0)
                if low_j <= 0.0:
                    continue
                if forward_low is None or low_j < forward_low:
                    forward_low = low_j
            if forward_low is None:
                continue
            dd = (vwap - forward_low) / vwap * 100.0
            if dd < 0.0:
                dd = 0.0
            bucket = _vwap_pullback_bucket_of(bar.get("hhmm"), edges)
            if bucket < 0:
                continue
            key = "%d|%s" % (bucket, regime)
            cell_samples.setdefault(key, []).append(dd)
            bucket_samples.setdefault(bucket, []).append(dd)
            all_samples.append(dd)
    q = 1.0 - _to_float(cfg["fill_prob"], 0.0)
    min_samples = int(cfg["min_samples"])
    for key in sorted(cell_samples.keys()):
        samples = cell_samples[key]
        if len(samples) >= min_samples:
            curve["cells"][key] = _vwap_pullback_quantile(samples, q)
            curve["cell_samples"][key] = len(samples)
    for bucket in sorted(bucket_samples.keys()):
        samples = bucket_samples[bucket]
        if len(samples) >= min_samples:
            curve["bucket_pooled"][bucket] = _vwap_pullback_quantile(samples, q)
            curve["bucket_samples"][bucket] = len(samples)
    if len(all_samples) >= min_samples:
        curve["all"] = _vwap_pullback_quantile(all_samples, q)
        curve["all_samples"] = len(all_samples)
        curve["has_all"] = True
    return curve
def _vwap_pullback_clamp(value, pct_min, pct_max):
    if value < pct_min:
        return pct_min
    if value > pct_max:
        return pct_max
    return value
def _vwap_pullback_effective(base, hhmm, regime, curve, cfg):
    """cell -> bucket -> all -> base fallback ladder with clamping."""
    base = _to_float(base, 0.0)
    if base <= 0.0:
        return {"pct": base, "source": "off", "bucket": -1, "samples": 0}
    edges = cfg.get("bucket_edges") if isinstance(cfg, dict) else None
    bucket = _vwap_pullback_bucket_of(hhmm, edges)
    if bucket < 0:
        return {"pct": base, "source": "outside_session", "bucket": -1, "samples": 0}
    reg = regime if regime in ("bull", "bear") else "range"
    pct_min = _to_float(cfg.get("pct_min"), 0.0)
    pct_max = _to_float(cfg.get("pct_max"), 0.0)
    if not isinstance(curve, dict):
        curve = _vwap_pullback_empty_curve()
    cells = curve.get("cells") if isinstance(curve.get("cells"), dict) else {}
    key = "%d|%s" % (bucket, reg)
    if key in cells:
        cell_samples = curve.get("cell_samples") if isinstance(curve.get("cell_samples"), dict) else {}
        samples = _to_float(cell_samples.get(key), 0.0)
        return {"pct": _vwap_pullback_clamp(_to_float(cells[key], base), pct_min, pct_max),
                "source": "cell", "bucket": bucket, "samples": int(samples)}
    pooled = curve.get("bucket_pooled") if isinstance(curve.get("bucket_pooled"), dict) else {}
    value = None
    if bucket in pooled:
        value = pooled[bucket]
    elif str(bucket) in pooled:
        value = pooled[str(bucket)]
    if value is not None:
        bucket_samples = curve.get("bucket_samples") if isinstance(curve.get("bucket_samples"), dict) else {}
        samples = bucket_samples.get(bucket, bucket_samples.get(str(bucket), 0))
        return {"pct": _vwap_pullback_clamp(_to_float(value, base), pct_min, pct_max),
                "source": "bucket", "bucket": bucket, "samples": int(_to_float(samples, 0.0))}
    if curve.get("has_all"):
        samples = _to_float(curve.get("all_samples"), 0.0)
        return {"pct": _vwap_pullback_clamp(_to_float(curve.get("all"), base), pct_min, pct_max),
                "source": "all", "bucket": bucket, "samples": int(samples)}
    return {"pct": base, "source": "fallback_base", "bucket": bucket, "samples": 0}
def _vwap_pullback_effective_gap(gap_base, eff_pct, source, dynamic_on):
    """Widen the max-gap only when calibration hit and gap_base is explicitly > 0."""
    gap_base = _to_float(gap_base, 0.0)
    eff_pct = _to_float(eff_pct, 0.0)
    if gap_base > 0.0 and dynamic_on is True and source in ("cell", "bucket", "all") and eff_pct > gap_base:
        return eff_pct
    return gap_base
def _vwap_pullback_parse_payload(payload, symbol, today_compact):
    """Parse a QMT 5m payload into {day: [bar dict]} (< today only)."""
    if not isinstance(payload, dict):
        return None
    payload = _rekey_payload(payload, symbol)
    if not isinstance(payload, dict):
        return None
    entry = payload.get(symbol, payload)
    times = _bar_times(entry, 1)
    if not times:
        return None
    closes = _vwap_pullback_series(payload, "close", symbol)
    lows = _vwap_pullback_series(payload, "low", symbol)
    volumes = _vwap_pullback_series(payload, "volume", symbol)
    amounts = _vwap_pullback_series(payload, "amount", symbol)
    n = min(len(times), len(closes), len(lows), len(volumes), len(amounts))
    if n <= 0:
        return None
    times = list(times)[-n:]
    closes = closes[-n:]
    lows = lows[-n:]
    volumes = volumes[-n:]
    amounts = amounts[-n:]
    by_day = {}
    for i in range(n):
        parts = _vwap_pullback_stamp_parts(times[i])
        if parts is None:
            continue
        day, hhmm = parts
        if hhmm is None:
            continue
        if today_compact and day >= today_compact:
            continue
        by_day.setdefault(day, []).append({
            "hhmm": hhmm[0:2] + ":" + hhmm[2:4],
            "low": lows[i], "close": closes[i],
            "volume": volumes[i], "amount": amounts[i]})
    return by_day or None
def _vwap_pullback_fetch_bars_1m_fallback(ContextInfo, symbol, count, today_compact):
    """Aggregate local QMT 1m bars to 5m when the 5m series is unavailable."""
    payload = _minute_bars_fetch_1m(ContextInfo, symbol, int(count) * 5)
    if payload is None:
        return None
    rows = _minute_bars_rows_from_payload(payload, symbol)
    if not rows:
        return None
    grouped = {}
    for row in rows:
        parts = _vwap_pullback_stamp_parts(row.get("ts"))
        if parts is None or parts[1] is None:
            continue
        day = parts[0]
        if today_compact and day >= today_compact:
            continue
        grouped.setdefault(day, []).append(row)
    by_day = {}
    for day, day_rows in grouped.items():
        bars = _minute_bars_aggregate_5m(day_rows, day)
        if not bars:
            continue
        out = []
        for bar in bars:
            out.append({"hhmm": bar[0], "low": bar[3], "close": bar[4],
                        "volume": bar[5], "amount": bar[6]})
        if out:
            by_day[day] = out
    return by_day or None
def _vwap_pullback_fetch_bars(ContextInfo, symbol, count, scale_minutes, today=None):
    """Fetch historical 5m bars via get_market_data_ex; 1m->5m local fallback."""
    if not _vwap_pullback_pos_int(scale_minutes):
        return None
    getter = getattr(ContextInfo, "get_market_data_ex", None)
    if not callable(getter):
        return None
    period = str(int(scale_minutes)) + "m"
    fields = ["open", "high", "low", "close", "volume", "amount", "stime"]
    qcode = _qmt_code(symbol)
    payload = None
    try:
        payload = getter(fields, [qcode], period=period, count=int(count))
    except TypeError:
        # Old QMT builds may reject keyword args; try positional signatures below.
        payload = None
    except Exception:  # noqa: BLE001 - real fetch failure: fail open without retries
        return None
    if payload is None:
        try:
            payload = getter(fields, [qcode], period, "", "", int(count), "none")
        except TypeError:
            payload = None
        except Exception:  # noqa: BLE001 - missing data is a valid outcome
            return None
    if payload is None:
        try:
            payload = getter(fields, [qcode], period, "", "", int(count), "none", True)
        except TypeError:
            payload = None
        except Exception:  # noqa: BLE001 - missing data is a valid outcome
            return None
    today_compact = _vwap_pullback_normalize_day(today) if today is not None else ""
    by_day = _vwap_pullback_parse_payload(payload, symbol, today_compact)
    if by_day:
        return by_day
    if str(int(scale_minutes)) == "5":
        try:
            return _vwap_pullback_fetch_bars_1m_fallback(
                ContextInfo, symbol, count, today_compact)
        except Exception:  # noqa: BLE001 - fallback must fail open
            return None
    return None
def _vwap_pullback_fetch_index(ContextInfo, count, today):
    """Fetch index 000001.SH daily closes and keep days strictly before today."""
    today_compact = _vwap_pullback_normalize_day(today)
    if not today_compact:
        return []
    payload = _index_amount_payload(ContextInfo, "000001.SH", count)
    if not isinstance(payload, dict):
        return []
    entry = payload.get("000001", payload)
    times = _bar_times(entry, 1)
    if not times:
        return []
    closes = _series(payload, "close", "000001")
    n = min(len(times), len(closes))
    if n <= 0:
        return []
    times = list(times)[-n:]
    closes = closes[-n:]
    by_day = {}
    for i in range(n):
        close = _to_float(closes[i], 0.0)
        if close <= 0.0:
            continue
        parts = _vwap_pullback_stamp_parts(times[i])
        if parts is None:
            continue
        day = parts[0]
        if not day or day >= today_compact:
            continue
        by_day[day] = close
    return sorted(by_day.items(), key=lambda pair: pair[0])
def _vwap_pullback_curve_for(ContextInfo, symbol, moment, cfg):
    """Deprecated per-symbol on-box curve builder (tests/offline fixtures only).
    The runtime buy path MUST NOT call this: the cloud export pre-bakes curves
    into PARAMS['vwap_pullback_curves'] so a round never issues per-symbol 5m or
    index get_market_data_ex calls (QMT subscription quota / run_round stalls).
    """
    cache = _STATE.setdefault("vwap_pullback_curves", {})
    scale = cfg.get("scale_minutes")
    key = "%s|%s|%s" % (day_key(moment), symbol, str(scale))
    if key in cache:
        return cache[key]
    try:
        today = day_key(moment)
        calib_days = int(cfg["calib_days"])
        bars_count = (calib_days + 2) * (240 // int(scale))
        bars_by_day = _vwap_pullback_fetch_bars(ContextInfo, symbol, bars_count, scale, today)
        if not bars_by_day:
            entry = {"curve": None, "reason": "no_bars"}
            cache[key] = entry
            return entry
        index_count = calib_days + int(cfg["ma_window"]) + int(cfg["slope_lookback"]) + 10
        try:
            index_bars = _vwap_pullback_fetch_index(ContextInfo, index_count, today)
        except Exception:  # noqa: BLE001 - index missing -> all range, still build
            index_bars = []
        curve = _vwap_pullback_build_curve(bars_by_day, index_bars, today, cfg)
        entry = {"curve": curve, "reason": ""}
        cache[key] = entry
        return entry
    except Exception:  # noqa: BLE001 - never raise into run_round
        entry = {"curve": None, "reason": "exception"}
        cache[key] = entry
        return entry
def _vwap_pullback_today_regime(moment):
    """Today's regime: fresh t_macro -> fresh flow_snapshot -> range."""
    t_macro = PARAMS.get("t_macro")
    if not isinstance(t_macro, dict):
        t_macro = {}
    state = t_macro.get("market_state")
    raw_age = t_macro.get("market_state_age_sec")
    age = None
    if raw_age is not None and not isinstance(raw_age, bool):
        age = _to_float(raw_age, None)
        if age is not None and not math.isfinite(age):
            age = None
    limit = _to_float(PARAMS.get("t_regime_stale_sec"), 900.0)
    if limit is None or not math.isfinite(limit):
        limit = 900.0
    if state in ("bull", "bear", "range") and age is not None and 0.0 <= age <= limit:
        return "bull" if state == "bull" else ("bear" if state == "bear" else "range")
    try:
        flow = _flow_snapshot_state(moment)
    except Exception:  # noqa: BLE001
        flow = None
    if isinstance(flow, dict) and not flow.get("reason") and flow.get("market_state") in ("bull", "bear", "range"):
        src_state = flow.get("market_state")
        return "bull" if src_state == "bull" else ("bear" if src_state == "bear" else "range")
    return "range"
def _vwap_pullback_cfg_from_params():
    """Assemble the calibration config dict from PARAMS (missing keys stay None)."""
    return {
        "fill_prob": PARAMS.get("vwap_pullback_fill_prob"),
        "calib_days": PARAMS.get("vwap_pullback_calib_days"),
        "min_samples": PARAMS.get("vwap_pullback_min_samples"),
        "min_bars_per_day": PARAMS.get("vwap_pullback_min_bars_per_day"),
        "pct_min": PARAMS.get("vwap_pullback_pct_min"),
        "pct_max": PARAMS.get("vwap_pullback_pct_max"),
        "ma_window": PARAMS.get("vwap_pullback_regime_ma_window"),
        "slope_lookback": PARAMS.get("vwap_pullback_regime_slope_lookback"),
        "scale_minutes": PARAMS.get("vwap_pullback_scale_minutes"),
        "forward_sec": PARAMS.get("vwap_pullback_forward_sec"),
        "bucket_edges": PARAMS.get("vwap_pullback_bucket_edges"),
        "unit_candidates": PARAMS.get("vwap_unit_candidates"),
        "sanity_lo": PARAMS.get("vwap_sanity_lo"),
        "sanity_hi": PARAMS.get("vwap_sanity_hi"),
    }
def _vwap_pullback_curve_from_params(symbol, moment, cfg):
    """Read one pre-baked curve from PARAMS['vwap_pullback_curves'] (read-only).
    Returns (curve_dict_or_None, reason). Never fetches market data: the cloud
    export owns curve building; the box only consumes the shared runtime key
    and falls back to the base pct when it is missing/stale/malformed.
    """
    doc = PARAMS.get("vwap_pullback_curves")
    if not isinstance(doc, dict):
        return None, "missing"
    today = day_key(moment)
    if str(doc.get("day") or "") != str(today):
        return None, "day_mismatch"
    curves = doc.get("curves")
    if not isinstance(curves, dict):
        return None, "invalid"
    text = str(symbol or "")
    keys = []
    if text:
        keys.append(text)
    bare = _bare(text)
    if bare and bare not in keys:
        keys.append(bare)
    if text:
        try:
            qcode = _qmt_code(text)
        except Exception:  # noqa: BLE001
            qcode = ""
        # P0 2026-12-22: also look up the suffixed QMT code key in shared curves.
        if qcode and qcode not in keys:
            keys.append(qcode)
    raw = None
    found = False
    for key in keys:
        if key in curves:
            raw = curves.get(key)
            found = True
            break
    if not found:
        return None, "missing_symbol"
    if not isinstance(raw, dict):
        return None, "invalid"
    out = _vwap_pullback_empty_curve()
    for key in ("cells", "cell_samples", "bucket_pooled", "bucket_samples"):
        val = raw.get(key)
        if val is None:
            continue
        if not isinstance(val, dict):
            return None, "invalid"
        clean = {}
        for k, v in val.items():
            fv = _to_float(v, None)
            if fv is None or not math.isfinite(fv):
                return None, "invalid"
            clean[str(k)] = fv if key in ("cells", "bucket_pooled") else int(fv)
        out[key] = clean
    if raw.get("all") is not None:
        av = _to_float(raw.get("all"), None)
        if av is None or not math.isfinite(av):
            return None, "invalid"
        out["all"] = av
    if raw.get("all_samples") is not None:
        sv = _to_float(raw.get("all_samples"), None)
        if sv is None or not math.isfinite(sv):
            return None, "invalid"
        out["all_samples"] = int(sv)
    if raw.get("has_all") is not None:
        if not isinstance(raw.get("has_all"), bool):
            return None, "invalid"
        out["has_all"] = bool(raw.get("has_all"))
    return out, "ok"
def _vwap_pullback_box_state(day):
    """Day-scoped in-process cache/queue for box-side VWAP curve self-calibration."""
    state = _STATE.get("vwap_pullback_box")
    if not isinstance(state, dict) or state.get("day") != day:
        state = {"day": day, "curves": {}, "missing": {}, "queue": []}
        _STATE["vwap_pullback_box"] = state
    if not isinstance(state.get("curves"), dict):
        state["curves"] = {}
    if not isinstance(state.get("missing"), dict):
        state["missing"] = {}
    if not isinstance(state.get("queue"), list):
        state["queue"] = []
    return state
def _vwap_pullback_box_keys(symbol):
    keys = []
    text = str(symbol or "")
    if not text:
        return keys
    keys.append(text)
    bare = _bare(text)
    if bare and bare not in keys:
        keys.append(bare)
    try:
        qcode = _qmt_code(text)
    except Exception:  # noqa: BLE001
        qcode = ""
    if qcode and qcode not in keys:
        keys.append(qcode)
    return keys
def _vwap_pullback_box_missing_active(state, keys, now_ts):
    """Negative-cache cooldown check for box self-calibrated curves."""
    retry = _to_float(PARAMS.get("vwap_pullback_box_retry_sec"), 300.0)
    if retry is None or not math.isfinite(retry) or retry < 0.0:
        retry = 300.0
    missing = state.get("missing")
    if not isinstance(missing, dict):
        return False
    for key in keys:
        entry = missing.get(key)
        if not isinstance(entry, dict):
            continue
        at = _to_float(entry.get("at"), None)
        if at is not None and now_ts - at < retry:
            return True
    return False
def _vwap_pullback_box_enqueue(symbol, moment):
    """Queue one symbol for the low-priority box pump (never fetches here)."""
    text = str(symbol or "")
    if not text:
        return
    day = day_key(moment)
    state = _vwap_pullback_box_state(day)
    keys = _vwap_pullback_box_keys(text)
    for key in keys:
        if key in state["curves"]:
            return
    if _vwap_pullback_box_missing_active(state, keys, _now_ts()):
        return
    queue = state["queue"]
    for key in keys:
        if key in queue:
            return
    queue.append(text)
def _vwap_pullback_box_curve_cached(symbol, moment):
    """Read-only lookup of today's box-computed curve (None when absent/stale)."""
    day = day_key(moment)
    state = _STATE.get("vwap_pullback_box")
    if not isinstance(state, dict) or state.get("day") != day:
        return None
    curves = state.get("curves")
    if not isinstance(curves, dict):
        return None
    for key in _vwap_pullback_box_keys(symbol):
        curve = curves.get(key)
        if isinstance(curve, dict):
            return curve
    return None
def _vwap_pullback_box_compute(ContextInfo, symbol, moment, cfg):
    """Build one curve from box-local downloaded 5m + index daily history.
    Only called by the background pump (never from the buy path). Returns
    (curve_or_None, reason); accepts the curve only when at least one of
    has_all / cells / bucket_pooled is populated.
    """
    today = day_key(moment)
    scale = cfg.get("scale_minutes")
    if not _vwap_pullback_pos_int(scale):
        return None, "bad_scale"
    calib_days = int(_to_float(cfg.get("calib_days"), 0.0) or 0)
    ma_win = int(_to_float(cfg.get("ma_window"), 0.0) or 0)
    slope = int(_to_float(cfg.get("slope_lookback"), 0.0) or 0)
    min_bars = int(_to_float(cfg.get("min_bars_per_day"), 0.0) or 0)
    if calib_days <= 0 or min_bars <= 0:
        return None, "bad_cfg"
    bars_per_day = 240 // int(scale)
    if bars_per_day <= 0:
        return None, "bad_scale"
    bars_count = (calib_days + 2) * bars_per_day
    bars_by_day = _vwap_pullback_fetch_bars(
        ContextInfo, symbol, bars_count, scale, today)
    if not isinstance(bars_by_day, dict) or not bars_by_day:
        return None, "no_bars"
    valid_days = 0
    for day, bars in bars_by_day.items():
        if str(day) < str(today) and isinstance(bars, (list, tuple)) and len(bars) >= min_bars:
            valid_days += 1
    if valid_days <= 0:
        return None, "insufficient_bars"
    index_count = calib_days + ma_win + slope + 10
    try:
        index_bars = _vwap_pullback_fetch_index(ContextInfo, index_count, today)
    except Exception:  # noqa: BLE001 - index missing -> range labels, still usable
        index_bars = []
    curve = _vwap_pullback_build_curve(bars_by_day, index_bars, today, cfg)
    if not isinstance(curve, dict):
        return None, "build_failed"
    if not curve.get("cells") and not curve.get("bucket_pooled") and not curve.get("has_all"):
        return None, "empty_curve"
    curve["_sample_days"] = valid_days
    return curve, "ok"
def _vwap_pullback_box_log(day, symbol, outcome, line):
    """Throttle box pump logs to once per (day, symbol, outcome)."""
    logged = _STATE.setdefault("vwap_pullback_box_logged", set())
    key = "%s|%s|%s" % (str(day), str(symbol), str(outcome))
    if key in logged:
        return
    logged.add(key)
    if len(logged) > 2000:
        logged.clear()
        logged.add(key)
    _log(line)
def _vwap_pullback_box_pump(ContextInfo, moment):
    """Low-priority box curve self-calibration pump; never raises into run_round.
    Box local downloaded 5m + index daily history is the primary curve source
    (per owner 2026-12-22); cloud-baked PARAMS['vwap_pullback_curves'] remains
    the immediate fallback until this pump finishes a symbol. At most
    vwap_pullback_box_max_codes_per_round attempts within the per-round budget.
    """
    try:
        if PARAMS.get("vwap_pullback_dynamic_enabled") is not True:
            return 0
        base = _to_float(PARAMS.get("vwap_pullback_pct"), 0.0)
        if base <= 0.0:
            return 0
        cfg = _vwap_pullback_cfg_from_params()
        if not _vwap_pullback_cfg_valid(cfg):
            return 0
        today = day_key(moment)
        state = _vwap_pullback_box_state(today)
        queue = state["queue"]
        if not queue:
            return 0
        max_codes = int(_to_float(
            PARAMS.get("vwap_pullback_box_max_codes_per_round"), 1.0) or 1)
        if max_codes <= 0:
            max_codes = 1
        budget = _to_float(PARAMS.get("vwap_pullback_box_budget_sec"), 1.0)
        if budget is None or not math.isfinite(budget) or budget <= 0.0:
            budget = 1.0
        started = _now_ts()
        done = 0
        while queue and done < max_codes:
            if _now_ts() - started > budget:
                break
            symbol = str(queue.pop(0) or "")
            if not symbol:
                continue
            keys = _vwap_pullback_box_keys(symbol)
            if any(key in state["curves"] for key in keys):
                continue
            if _vwap_pullback_box_missing_active(state, keys, _now_ts()):
                continue
            curve, reason = None, "exception"
            try:
                curve, reason = _vwap_pullback_box_compute(
                    ContextInfo, symbol, moment, cfg)
            except Exception:  # noqa: BLE001 - isolated pump failure
                curve, reason = None, "exception"
            # P0 2026-12-22: record success or negative-cache entry per code.
            done += 1
            if isinstance(curve, dict):
                sample_days = int(curve.pop("_sample_days", 0) or 0)
                state["curves"][symbol] = curve
                for key in keys:
                    state["missing"].pop(key, None)
                _vwap_pullback_box_log(today, symbol, "ok",
                                       "vwap_pullback_box code=%s day=%s ok=1 reason=ok sample_days=%d" % (
                                           symbol, today, sample_days))
            else:
                entry = {"at": _now_ts(), "reason": str(reason)}
                state["missing"][symbol] = entry
                for key in keys:
                    state["missing"][key] = entry
                _vwap_pullback_box_log(today, symbol, str(reason),
                                       "vwap_pullback_box code=%s day=%s ok=0 reason=%s sample_days=0" % (
                                           symbol, today, str(reason)))
        state["last_at"] = _now_ts()
        return done
    except Exception:  # noqa: BLE001 - pump must never break run_round
        return 0
def _vwap_pullback_effective_for(symbol, ctx, ContextInfo, moment, base_override=None):
    """Resolve effective pct/gap for a buy leg; never raises into run_round."""
    base = _to_float(PARAMS.get("vwap_pullback_pct"), 0.0)
    _ov = _to_float(base_override, 0.0) if base_override is not None else 0.0
    if _ov > 0.0:
        base = _ov
    gap_base = _to_float(PARAMS.get("vwap_pullback_max_gap_pct"), 0.0)
    out = {"pct": base, "gap": gap_base, "base": base, "source": "disabled",
           "bucket": -1, "regime": "range", "samples": 0, "dynamic_on": False}
    if base <= 0.0:
        out["source"] = "off"
        return out
    dynamic_on = PARAMS.get("vwap_pullback_dynamic_enabled") is True
    if not dynamic_on:
        return out
    out["dynamic_on"] = True
    try:
        cfg = _vwap_pullback_cfg_from_params()
        if not _vwap_pullback_cfg_valid(cfg):
            out["source"] = "fallback_base"
            out["curve_src"] = "none"
            return out
        hhmm = hhmm_now(moment)
        regime = _vwap_pullback_today_regime(moment)
        curve_src = "none"
        eff = None
        box_curve = _vwap_pullback_box_curve_cached(symbol, moment)
        if box_curve is not None:
            box_eff = _vwap_pullback_effective(base, hhmm, regime, box_curve, cfg)
            if box_eff["source"] != "fallback_base":
                eff = box_eff
                curve_src = "box"
            else:
                cloud_curve, _cloud_reason = _vwap_pullback_curve_from_params(
                    symbol, moment, cfg)
                if cloud_curve is not None:
                    cloud_eff = _vwap_pullback_effective(
                        base, hhmm, regime, cloud_curve, cfg)
                    if cloud_eff["source"] != "fallback_base":
                        eff = cloud_eff
                        curve_src = "cloud"
                    else:
                        eff = box_eff
                        curve_src = "box"
                else:
                    eff = box_eff
                    curve_src = "box"
        else:
            cloud_curve, _cloud_reason = _vwap_pullback_curve_from_params(
                symbol, moment, cfg)
            if cloud_curve is not None:
                eff = _vwap_pullback_effective(base, hhmm, regime, cloud_curve, cfg)
                curve_src = "cloud"
            else:
                eff = _vwap_pullback_effective(
                    base, hhmm, regime, _vwap_pullback_empty_curve(), cfg)
                curve_src = "none"
            _vwap_pullback_box_enqueue(symbol, moment)
        gap = _vwap_pullback_effective_gap(gap_base, eff["pct"], eff["source"], dynamic_on)
        out.update({"pct": eff["pct"], "gap": gap, "source": eff["source"],
                    "bucket": eff["bucket"], "regime": regime,
                    "samples": eff["samples"], "curve_src": curve_src})
        return out
    except Exception:  # noqa: BLE001 - fail open to the base value
        out.update({"pct": base, "gap": gap_base, "source": "fallback_base",
                    "bucket": -1, "regime": "range", "samples": 0,
                    "curve_src": "none"})
        return out
def _vwap_pullback_log_once(day, short, trace):
    """Print one ASCII trace line per (day, short, source); never spams."""
    if not isinstance(trace, dict):
        return
    source = str(trace.get("source") or "")
    key = "%s|%s|%s" % (str(day), str(short), source)
    logged = _STATE.setdefault("vwap_pullback_logged", set())
    if key in logged:
        return
    logged.add(key)
    _log("vwap_pullback short=%s pct_base=%.2f pct_eff=%.2f gap_eff=%.2f "
         "bucket=%d regime=%s source=%s curve_src=%s samples=%d" % (
             str(short), _to_float(trace.get("base"), 0.0),
             _to_float(trace.get("pct"), 0.0), _to_float(trace.get("gap"), 0.0),
             int(_to_float(trace.get("bucket"), -1.0)),
             str(trace.get("regime") or "range"), source,
             str(trace.get("curve_src") or "none"),
             int(_to_float(trace.get("samples"), 0.0))))
def _pullback_limit_price(vwap, last_price, up=None, down=None, pct=None, gap=None):
    """VWAP minus the baked pullback pct, never above the MARKET last price.
    2026-11-13 owner ruling: "VWAP price minus 0.7%". The min() cap matters:
    VWAP is a session average and can sit ABOVE the last price; without the
    cap a "pullback" limit would rest above the market and lift the ask.
    `last_price` is therefore the market reading, NOT the signal's own limit:
    a stale signal limit above the market must never become the ceiling (it
    would push the order back up to a price the market already left behind).
    The caller only adopts the result when it is strictly BELOW its own limit,
    so a patient limit that already sits lower is never lifted.
    2026-12-01 owner ruling: the result is clamped into today's board prices;
    a pullback below limit-down is an invalid order, never a bargain.
    2026-12-15 owner ruling (ORDER-ATTR D-5): also keep the pullback from
    hanging too far below the market -- when VWAP sits well under the last
    price, "minus the pullback pct" can rest a limit nobody will ever fill.
    `vwap_pullback_max_gap_pct` is the floor: at most that many percent under
    the last price. 0 / absent disables the guard (byte-identical to before).
    Returns None when either reading is unusable (caller keeps the old price).
    """
    pct = float(PARAMS.get("vwap_pullback_pct", 0.0)) if pct is None else float(pct)
    gap = float(PARAMS.get("vwap_pullback_max_gap_pct", 0.0) or 0.0) if gap is None else float(gap)
    # 2026-12-15 ORDER-ATTR: pct <= 0 disables soft pullback (same as Go: only pct > 0 enables it); the caller keeps its own price and this helper
    # also returns None as a second guard.
    if pct <= 0.0:
        return None
    if not vwap or vwap <= 0.0 or not last_price or last_price <= 0.0:
        return None
    if not up or up <= 0.0 or not down or down <= 0.0:
        return None
    target = vwap * (1.0 - pct / 100.0)
    if target <= 0.0:
        return None
    if gap > 0.0:
        target = max(target, last_price * (1.0 - gap / 100.0))
    price = min(target, last_price, up)
    price = max(price, down)
    return round(price, 2)
def _floor_topup_qty(floor, price, lot, ceiling):
    """Smallest whole-lot share count that reaches `floor`, capped by `ceiling`.
    2026-11-19 owner ruling: "10000 is the FLOOR of opening a position -- if it
    comes out under 10000, top it up to 10000." Two truncations used to make the
    floor unreachable: the dynamic chain's per-trade band (10% of a 99022 book =
    9902) and the whole-lot rounding (10000 / 6.81 -> 1400 shares = 9534). This
    helper answers both with one number, and returns None when the ceiling cannot
    pay for it -- the caller then abandons the order whole (never overdraw).
    Lot grid: the counter only accepts multiples of `lot` (100 on this account),
    so "exactly 10000" usually does not exist; the returned qty is the smallest
    multiple of lot whose value is >= floor.
    """
    floor = _to_float(floor, 0.0)
    price = _to_float(price, 0.0)
    lot = _to_float(lot, 0.0)
    ceiling = _to_float(ceiling, 0.0)
    if floor <= 0.0 or price <= 0.0 or lot <= 0.0:
        return None
    qty = int(floor / price / lot) * int(lot)
    if qty <= 0 or qty * price < floor - 1e-9:
        qty += int(lot)
    if qty * price > ceiling + 1e-6:
        return None
    return qty
def _qmt_code(symbol):
    """Bare 6-digit code -> 'CODE.SH/.SZ/.BJ' for every ContextInfo call.
    LIVE ROOT CAUSE 2026-11-18 (v79 probe receipt on the box): the baked pool is
    1000 codes and only 52 of them carry a market dot; the batched read returned
    exactly 48 -- the dotted subset. Measured per symbol:
        get_full_tick(['000417'])            -> {}      (0 ticks)
        get_full_tick(['000417.SZ'])         -> 1 tick
        subscribe_quote('000417', 'tick')    -> 0       (0 is not a real id)
        subscribe_quote('000417.SZ','tick')  -> 186
    So 948 of 1000 names were structurally unreachable, the two held positions
    included: `no_price=770` refused every buy at rule_fillable and
    `sell_blind held_without_price=2 total_held=2` left all exit legs blind --
    the whole of "today traded nothing".
    ONLY the string handed to the client is normalised. Every key we join on
    (pos_view, PARAMS symbols, precalc, dedup sets) stays BARE, so this cannot
    ripple into the booking logic. `_place` already builds its own suffixed code
    via _expect_suffix, so the order path is unchanged.
    """
    text = str(symbol or "")
    if not text or "." in text:
        return text
    suffix = _expect_suffix(text)
    if suffix:
        return "%s.%s" % (text, suffix)
    # _expect_suffix declines BJ-style heads; a read still needs a code, so map
    # the two remaining exchange families explicitly rather than silently ask
    # for a bare code that this client never resolves.
    head = text[:1]
    if head in ("4", "8"):
        return text + ".BJ"
    return text
def _fresh_tick_of(ContextInfo, symbol):
    """Bypass the round-scoped batch snapshot; one live get_full_tick for the
    actual order leg. Returns the normalised tick dict, or {} on any failure."""
    getter = getattr(ContextInfo, "get_full_tick", None)
    if not callable(getter):
        return {}
    code = _qmt_code(symbol)
    try:
        raw = getter([code])
    except Exception:
        return {}
    if not isinstance(raw, dict):
        return {}
    entry = raw.get(code)
    if not isinstance(entry, dict):
        entry = raw.get(symbol)
    return normalize_tick(symbol, entry) if isinstance(entry, dict) else {}
def _num_or_none(value):
    """Strict finite number helper: reject bool/None/NaN/inf/non-numeric."""
    if value is None or isinstance(value, bool):
        return None
    if not isinstance(value, (int, float)):
        return None
    number = float(value)
    if not math.isfinite(number):
        return None
    return number
def _limit_down_block_sell_enabled(params):
    """Default ON; only explicit boolean False in live_rules turns it off."""
    if not isinstance(params, dict):
        return True
    live = params.get("live_rules")
    if not isinstance(live, dict):
        return True
    qmt = live.get("qmt")
    if not isinstance(qmt, dict):
        return True
    gate = qmt.get("risk_gate")
    if not isinstance(gate, dict):
        return True
    value = gate.get("limit_down_block_sell")
    if value is False:
        return False
    return True
def _limit_down_sealed_of(params, src, down_stop, side):
    """Pure deterministic seal test -> (state, reason).
    state in ("sealed", "open", "unknown"); "unknown" is fail-open.
    """
    if str(side or "") == "buy":
        return "open", "not_sell"
    if not _limit_down_block_sell_enabled(params):
        return "open", "switch_off"
    down = _finite_pos(down_stop)
    if down is None:
        return "unknown", "no_down"
    src = src if isinstance(src, dict) else {}
    last = _finite_pos(src.get("last_price"))
    if last is None:
        return "unknown", "no_tick"
    bid1 = _num_or_none(src.get("bid1"))
    ask1 = _num_or_none(src.get("ask1"))
    bid_vol = _num_or_none(src.get("bid_vol"))
    ask_vol = _num_or_none(src.get("ask_vol"))
    if bid_vol is None or ask_vol is None:
        return "unknown", "no_depth"
    eps = 1e-6
    if last > down + eps:
        return "open", "above_floor"
    if bid1 is not None and bid1 > down + eps:
        return "open", "bid_above_floor"
    if ask1 is None or ask1 <= 0.0:
        return "unknown", "no_ask"
    if ask1 > down + eps:
        return "open", "ask_above_floor"
    if ask_vol <= 0.0:
        return "open", "no_ask_queue"
    if bid_vol > 0.0 and bid_vol >= ask_vol:
        return "open", "bids_absorbing"
    return "sealed", "floor_locked"
def _limit_down_seal_shadow_of(src, down_stop, pre):
    """Shadow-only stronger-threshold readings (never drives any gate)."""
    src = src if isinstance(src, dict) else {}
    pre = pre if isinstance(pre, dict) else {}
    down = _finite_pos(down_stop)
    ask_vol = _num_or_none(src.get("ask_vol"))
    bid_vol = _num_or_none(src.get("bid_vol"))
    amount = _num_or_none(src.get("amount"))
    tick_ts = _num_or_none(src.get("time"))
    float_shares = _finite_pos(pre.get("float_shares"))
    seal_amount_yuan = None
    if down is not None and ask_vol is not None:
        seal_amount_yuan = ask_vol * 100.0 * down
    seal_float_pct = None
    if seal_amount_yuan is not None and float_shares is not None:
        seal_float_pct = seal_amount_yuan / (down * float_shares) * 100.0
    seal_amount_ratio = None
    if (seal_amount_yuan is not None and amount is not None
            and amount > 0.0):
        seal_amount_ratio = seal_amount_yuan / amount
    strong = False
    if (seal_amount_yuan is not None
            and seal_amount_yuan >= _LIMIT_DOWN_SHADOW_SEAL_AMT_YUAN):
        strong = True
    if (seal_float_pct is not None
            and seal_float_pct >= _LIMIT_DOWN_SHADOW_FLOAT_PCT):
        strong = True
    if (seal_amount_ratio is not None
            and seal_amount_ratio >= _LIMIT_DOWN_SHADOW_AMT_RATIO):
        strong = True
    return {"seal_amount_yuan": seal_amount_yuan,
            "seal_float_pct": seal_float_pct,
            "seal_amount_ratio": seal_amount_ratio,
            "strong": strong,
            "bid_vol": bid_vol,
            "ask_vol": ask_vol,
            "tick_ts": tick_ts}
def _limit_down_seal_roll(day):
    """Clear the in-process seal cache on a UTC+8 day rollover."""
    if str(_STATE.get("limit_down_seal_day") or "") != str(day):
        _STATE["limit_down_seal"] = {}
        _STATE["limit_down_seal_day"] = str(day)
def _limit_down_clear_sell_windows(day, symbol):
    """Clear all sell-leg observation windows for (day, symbol)."""
    obs = _STATE.get("sell_obs")
    before = len(obs) if isinstance(obs, dict) else 0
    kinds = {"stop_loss", "reduce", "take_profit_clear", "take_profit"}
    kinds.update(str(kind) for kind in sorted(_PORTED_RULES))
    for kind in sorted(kinds):
        _sell_obs_clear(day, symbol, kind, None)
    obs = _STATE.get("sell_obs")
    targets = []
    bare = _bare(symbol)
    if isinstance(obs, dict):
        for key in list(obs.keys()):
            try:
                k_day, k_sym, k_kind = key
            except Exception:
                continue
            if k_day == day and _bare(k_sym) == bare:
                targets.append((k_day, k_sym, k_kind))
    for k_day, k_sym, k_kind in targets:
        _sell_obs_clear(k_day, k_sym, k_kind, None)
    after = _STATE.get("sell_obs")
    after_len = len(after) if isinstance(after, dict) else 0
    return max(0, before - after_len)
def _limit_down_note(day, symbol, src, down, state, reason, now_ts, pre=None):
    """Seal state machine + shadow counters; returns True on seal->open."""
    bare = _bare(symbol)
    key = (day, bare)
    seals = _STATE.setdefault("limit_down_seal", {})
    if not isinstance(seals, dict):
        seals = {}
        _STATE["limit_down_seal"] = seals
    rec = seals.get(key)
    if not isinstance(rec, dict):
        rec = None
    shadow = _STATE.setdefault("limit_down_shadow", {})
    if not isinstance(shadow, dict):
        shadow = {}
        _STATE["limit_down_shadow"] = shadow
    if str(shadow.get("day") or "") != str(day):
        shadow.clear()
        shadow.update({"day": str(day), "eval": 0, "sealed": 0,
                       "strong": 0, "unsealed": 0})
    shadow["eval"] = int(shadow.get("eval") or 0) + 1
    sh = None
    sh_exc = None
    if state == "sealed":
        shadow["sealed"] = int(shadow.get("sealed") or 0) + 1
        try:
            sh = _limit_down_seal_shadow_of(src, down, pre)
            if sh.get("strong"):
                shadow["strong"] = int(shadow.get("strong") or 0) + 1
        except Exception as exc:  # noqa: BLE001
            sh = None
            sh_exc = exc
        if sh_exc is not None:
            _warn_once("limit_down_shadow_error",
                       "limit_down shadow failed: %s" % repr(sh_exc)[:100])
    if state == "sealed":
        if rec is None or not rec.get("sealed"):
            _src = src if isinstance(src, dict) else {}
            # Format optional numeric cells without turning None into "0" in diagnostic output.
            def _fmt(v):
                return "-" if v is None else str(v)
            sh = sh if isinstance(sh, dict) else {}
            _log("LIMIT_DOWN_SEALED day=%s sym=%s down=%.2f last=%s bid1=%s ask1=%s bvol=%s avol=%s seal_amt=%s seal_float_pct=%s seal_amt_ratio=%s tick_ts=%s" % (
                day, bare, float(down or 0.0),
                _fmt(_src.get("last_price")), _fmt(_src.get("bid1")),
                _fmt(_src.get("ask1")), _fmt(_src.get("bid_vol")),
                _fmt(_src.get("ask_vol")), _fmt(sh.get("seal_amount_yuan")),
                _fmt(sh.get("seal_float_pct")),
                _fmt(sh.get("seal_amount_ratio")), _fmt(sh.get("tick_ts"))))
        seals[key] = {"sealed": True, "at": now_ts, "down": down}
        return False
    if state == "open":
        if rec is not None and rec.get("sealed"):
            cleared = _limit_down_clear_sell_windows(day, symbol)
            _log("LIMIT_DOWN_UNSEALED day=%s sym=%s down=%.2f cleared=%d reason=%s" % (
                day, bare, float(down or 0.0), cleared, reason))
            rec["sealed"] = False
            rec["at"] = now_ts
            counters = _STATE.setdefault("sell_obs_counters", {})
            counters["limit_down_unsealed_total"] = int(
                counters.get("limit_down_unsealed_total") or 0) + 1
            shadow["unsealed"] = int(shadow.get("unsealed") or 0) + 1
            return True
        if rec is not None:
            rec["at"] = now_ts
        return False
    return False
def _limit_down_track(symbol, ctx, day, now_ts):
    """Round-level seal/unseal transition tracker (before the sell ladder)."""
    if not _limit_down_block_sell_enabled(PARAMS):
        return
    _limit_down_seal_roll(day)
    ctx = ctx if isinstance(ctx, dict) else {}
    pos_qty = _num_or_none(ctx.get("position_qty"))
    if pos_qty is None or pos_qty <= 0.0:
        return
    src = {
        "last_price": ctx.get("last_price"),
        "bid1": ctx.get("bid1"),
        "ask1": ctx.get("ask1"),
        "bid_vol": ctx.get("bid_vol"),
        "ask_vol": ctx.get("ask_vol"),
        "amount": ctx.get("amount"),
        "time": ctx.get("time"),
    }
    down = ctx.get("down_stop")
    state, reason = _limit_down_sealed_of(PARAMS, src, down, "sell")
    if state == "unknown":
        _warn_once("limit_down_track:%s:%s:%s" % (day, _bare(symbol), reason),
                   "limit_down track fail-open sym=%s reason=%s" % (
                       _bare(symbol), reason))
        return
    pre = (PARAMS.get("precalc") or {}).get(symbol) or {}
    if not isinstance(pre, dict):
        pre = {}
    _limit_down_note(day, symbol, src, down, state, reason, now_ts, pre)
def _limit_down_guard(ContextInfo, signal):
    """Single point-of-order sell guard -> (ok, reason)."""
    sig = signal if isinstance(signal, dict) else {}
    side = str(sig.get("side") or "")
    if side == "buy":
        return True, ""
    if not _limit_down_block_sell_enabled(PARAMS):
        return True, ""
    day = (_STATE.get("live") or {}).get("day") or day_key(now_cn())
    _limit_down_seal_roll(day)
    raw_symbol = str(sig.get("symbol") or "")
    symbol = _bare(raw_symbol)
    _pc = PARAMS.get("precalc") or {}
    if not isinstance(_pc, dict):
        _pc = {}
    pre = _pc.get(raw_symbol) or _pc.get(symbol) or {}
    if not isinstance(pre, dict):
        pre = {}
    _up, down, _name = _resolve_board_limits(ContextInfo, raw_symbol, day, pre)
    tick = _fresh_tick_of(ContextInfo, raw_symbol) or {}
    state, reason = _limit_down_sealed_of(PARAMS, tick, down, "sell")
    if state == "unknown":
        _warn_once("limit_down_guard:%s:%s:%s" % (day, symbol, reason),
                   "limit_down guard fail-open sym=%s reason=%s" % (symbol, reason))
        return True, ""
    unsealed = _limit_down_note(day, symbol, tick, down, state, reason,
                                _now_ts(), pre)
    if state == "sealed":
        return False, "limit_down_sealed"
    if state == "open" and unsealed:
        return False, "limit_down_unsealed_reset"
    return True, ""
def _fresh_quote_of(ContextInfo, symbol):
    """One live get_full_tick -> uniform quote dict for exec-price policy.
    Reuses `_fresh_tick_of` once (never a second request per order); `last_price`
    is diagnostic only and never fills in a missing bid/ask. Returns {} on any
    failure so the caller refuses instead of falling back to a stale snapshot.
    """
    try:
        tick = _fresh_tick_of(ContextInfo, symbol)
    except Exception:
        return {}
    if not isinstance(tick, dict) or not tick:
        return {}
    bid = _to_float(tick.get("bid1"), None)
    ask = _to_float(tick.get("ask1"), None)
    last = _to_float(tick.get("last_price"), None)
    mid = None
    if (bid is not None and ask is not None
            and math.isfinite(bid) and math.isfinite(ask)
            and bid > 0.0 and ask > 0.0):
        mid = (bid + ask) / 2.0
    return {"bid1": bid, "ask1": ask, "last_price": last,
            "mid": mid, "at": _now_ts(),
            # [VWAP-FILL / IDLE-EXIT] same-tick evidence: market_tick_at is the
            # normalized epoch-ms tick time (NOT local observation time), while
            # quote_observed_at measures local read-to-decision latency.
            "market_tick_at": _to_float(tick.get("time"), None),
            "quote_observed_at": _now_ts(),
            "volume": _to_float(tick.get("volume"), None),
            "amount": _to_float(tick.get("amount"), None),
            "high": _to_float(tick.get("high"), None),
            "low": _to_float(tick.get("low"), None),
            "prev_close": _to_float(tick.get("prev_close"), None)}
def _sell_price_refresh(params, snap_price, fresh_price):
    """Return (price, ok, reason, dev_pct).
    fail-closed: unreadable fresh price or missing knob refuses the sell;
    never falls back to the stale snapshot price. A deviation above the baked
    pct triggers a refresh and a diagnostic line so the stale snapshot is visible."""
    if fresh_price is None or fresh_price <= 0.0:
        return None, False, "sell_price_refresh_unavailable", 0.0
    max_dev = _to_float(params.get("sell_price_stale_dev_pct"), None)
    if max_dev is None or max_dev < 0.0:
        return None, False, "sell_price_refresh_cfg_missing", 0.0
    snap = _to_float(snap_price, None)
    if snap is None or snap <= 0.0:
        return float(fresh_price), True, "sell_price_refreshed", 0.0
    dev = abs(float(fresh_price) - snap) / snap * 100.0
    if dev > max_dev:
        return float(fresh_price), True, "sell_price_refreshed", dev
    return snap, True, "sell_price_unchanged", dev
def _apply_sell_price_refresh(ContextInfo, symbol, signal, ctx):
    """Refresh a sell limit from one live tick before the band clamp.
    Returns (signal, ok, reason). ok=False means the caller must skip the sell."""
    if not PARAMS.get("sell_price_refresh_enabled"):
        return signal, True, ""
    snap = _to_float(signal.get("price"), None)
    if snap is None or snap <= 0:
        snap = _to_float(ctx.get("last_price"), 0.0)
    fresh = _fresh_tick_of(ContextInfo, symbol)
    px, ok, why, dev = _sell_price_refresh(PARAMS, snap, fresh.get("last_price"))
    if not ok:
        return signal, False, why
    if why == "sell_price_refreshed":
        out = dict(signal)
        out["price"] = px
        out["amount"] = round(float(out.get("qty") or 0.0) * px, 2)
        _log("sell_price_refresh sym=%s snap=%.2f fresh=%.2f dev=%.3f" % (
            ascii(_bare(symbol)), snap, px, dev))
        return out, True, why
    return signal, True, why
def _apply_sell_hit_refresh(ContextInfo, symbol, signal, ctx, day, line_now):
    """SELL-HIT-REFRESH 2026-12-28: protective leg (stop_loss/reduce) hit mode
    prices from fresh bid1 via _tp_order_price(mode="hit"), not fresh last_price.
    Returns (signal, ok, reason). ok=False means the caller must skip the sell
    (fail-closed: never falls back to the stale snapshot price or last_price).
    `basis` is fixed to None on purpose: no basis/position_cost floor here.
    """
    if not PARAMS.get("sell_price_refresh_enabled"):
        return signal, True, ""
    fresh = _fresh_tick_of(ContextInfo, symbol)
    if not isinstance(fresh, dict) or not fresh:
        return signal, False, "sell_price_refresh_unavailable"
    bid = _to_float(fresh.get("bid1"), None)
    if bid is None or not math.isfinite(bid) or bid <= 0.0:
        return signal, False, "sell_price_refresh_unavailable"
    leg = _protective_leg_of_signal(signal)
    line = _to_float(line_now, None)
    if line is None or not math.isfinite(line) or line <= 0.0:
        line = _to_float(
            (_STATE.get("sell_lines") or {}).get((day, symbol, leg)), None)
    if line is None or not math.isfinite(line) or line <= 0.0:
        line = _to_float(signal.get("price"), None)
    if line is None or not math.isfinite(line) or line <= 0.0:
        return signal, False, "sell_price_refresh_unavailable"
    hit_ctx = dict(ctx) if isinstance(ctx, dict) else {}
    hit_ctx["bid1"] = float(bid)
    hit_ctx.pop("last_price", None)
    px = _tp_order_price(PARAMS, hit_ctx, line, None, mode="hit")
    px = _to_float(px, None)
    if px is None or not math.isfinite(px) or px <= 0.0:
        return signal, False, "sell_price_refresh_unavailable"
    out = dict(signal)
    snap = _to_float(signal.get("price"), 0.0)
    if snap is None:
        snap = 0.0
    out["price"] = float(px)
    out["amount"] = round(float(out.get("qty") or 0.0) * float(px), 2)
    _log("sell_hit_refresh sym=%s line=%.2f fresh_bid=%.2f snap=%.2f px=%.2f" % (
        ascii(_bare(symbol)), line, float(bid), snap, float(px)))
    return out, True, "sell_hit_refreshed"
def _exec_price_num(value, digits):
    """Format one exec-price log number ASCII-safe; missing/non-finite -> '-'."""
    v = _to_float(value, None)
    if v is None or not math.isfinite(v):
        return "-"
    if int(digits) == 4:
        return "%.4f" % v
    return "%.2f" % v
def _exec_price_log(symbol, side, snap, bid, ask, mid, exec_px, reason):
    """One diagnostic line per exec-price recalculation (no credentials)."""
    try:
        _log("exec_price_recalc sym=%s side=%s snap=%s quote_bid=%s "
             "quote_ask=%s mid=%s exec=%s reason=%s" % (
                 ascii(_bare(symbol)), str(side or ""),
                 _exec_price_num(snap, 4), _exec_price_num(bid, 4),
                 _exec_price_num(ask, 4), _exec_price_num(mid, 4),
                 _exec_price_num(exec_px, 2), str(reason or "")))
    except Exception:  # noqa: BLE001 - diagnosis only, never trade
        pass
def _exec_price_at_placement(params, symbol, side, leg, signal, ctx, fresh):
    """P0 exec-price policy: recalc an order limit from the fresh quote.
    Inputs: params, symbol, side ('buy'/'sell'), leg (sell signal kind or buy
    intent / t_<action>), signal, ctx, fresh tick (uniform quote dict or the
    normalized tick from _fresh_tick_of). Returns (signal, ok, reason).
    Pure arithmetic plus the per-(day,symbol) recent-mid flash guard in _STATE;
    never calls passorder and never touches the confirmation window.
    """
    params = params if isinstance(params, dict) else {}
    ctxt = ctx if isinstance(ctx, dict) else {}
    out = dict(signal) if isinstance(signal, dict) else {}
    if out.get("signal_price") is None:
        out["signal_price"] = out.get("price")
    snap = _to_float(out.get("signal_price"), None)
    fresh = fresh if isinstance(fresh, dict) else {}
    bid = _to_float(fresh.get("bid1"), None)
    ask = _to_float(fresh.get("ask1"), None)
    last = _to_float(fresh.get("last_price"), None)
    if (bid is None or ask is None or not math.isfinite(bid)
            or not math.isfinite(ask) or bid <= 0.0 or ask <= 0.0):
        # Missing/invalid bid or ask never falls back to last_price.
        _exec_price_log(symbol, side, snap, bid, ask, None, None,
                        "exec_quote_unavailable")
        return out, False, "exec_quote_unavailable"
    mid = _to_float(fresh.get("mid"), None)
    if mid is None or not math.isfinite(mid) or mid <= 0.0:
        mid = (bid + ask) / 2.0
    if bid > ask:
        _exec_price_log(symbol, side, snap, bid, ask, mid, None,
                        "exec_quote_crossed")
        return out, False, "exec_quote_crossed"
    max_spread = _to_float(params.get("exec_price_max_spread_pct"), None)
    max_slip_bps = _to_float(params.get("exec_price_max_slip_bps"), None)
    flash_dev = _to_float(params.get("exec_price_flash_dev_pct"), None)
    flash_win = _to_float(params.get("exec_price_flash_window_sec"), None)
    if (max_spread is None or max_slip_bps is None or flash_dev is None
            or flash_win is None or not math.isfinite(max_spread)
            or not math.isfinite(max_slip_bps) or not math.isfinite(flash_dev)
            or not math.isfinite(flash_win) or max_spread < 0.0
            or max_slip_bps <= 0.0 or flash_dev <= 0.0 or flash_win < 0.0):
        _exec_price_log(symbol, side, snap, bid, ask, mid, None,
                        "exec_price_cfg_missing")
        return out, False, "exec_price_cfg_missing"
    spread_pct = (ask - bid) / mid * 100.0
    if spread_pct > max_spread:
        _exec_price_log(symbol, side, snap, bid, ask, mid, None,
                        "exec_spread_wide")
        return out, False, "exec_spread_wide"
    # Flash guard: compare with the last normal mid for this (day, symbol).
    now = _to_float(fresh.get("at"), None)
    if now is None or not math.isfinite(now) or now <= 0.0:
        now = _now_ts()
    day_key = str(ctxt.get("day") or "")
    seen = _STATE.get("exec_mid_seen")
    if not isinstance(seen, dict):
        seen = {}
        _STATE["exec_mid_seen"] = seen
    fkey = (day_key, _bare(symbol))
    base_row = seen.get(fkey)
    if isinstance(base_row, dict):
        base_mid = _to_float(base_row.get("mid"), None)
        base_at = _to_float(base_row.get("at"), None)
        if (base_mid is not None and math.isfinite(base_mid) and base_mid > 0.0
                and base_at is not None and math.isfinite(base_at)
                and (now - base_at) <= flash_win):
            dev = abs(mid - base_mid) / base_mid * 100.0
            if dev > flash_dev:
                _exec_price_log(symbol, side, snap, bid, ask, mid, None,
                                "exec_quote_flash")
                return out, False, "exec_quote_flash"
        seen[fkey] = {"mid": mid, "at": now}
    else:
        prev = _to_float(ctxt.get("prev_close"), None)
        base_init = (prev if prev is not None and math.isfinite(prev)
                     and prev > 0.0 else mid)
        seen[fkey] = {"mid": base_init, "at": now}
    ticks = _to_float(params.get("sell_hit_buffer_ticks"), 0.0)
    if ticks is None or not math.isfinite(ticks):
        ticks = 0.0
    slip_ratio = max_slip_bps / 10000.0
    side_txt = str(side or "")
    leg_txt = str(leg or out.get("kind") or "")
    exec_px = None
    if side_txt == "sell":
        hit_mode = params.get("tp_sell_hit_enabled") is not False
        protective = (leg_txt in ("stop_loss", "reduce")
                      or leg_txt.startswith("t_"))
        tp_leg = leg_txt in ("take_profit", "take_profit_clear")
        entry_line = (_STATE.get("sell_lines") or {}).get(
            (day_key, symbol, leg_txt))
        line = _to_float(entry_line, None)
        if line is None and tp_leg:
            line = snap
        if line is not None and (not math.isfinite(line) or line <= 0.0):
            line = None
        hit_anchor = round(bid - ticks * 0.01, 2)
        uses_bid = False
        if protective:
            if hit_mode and line is not None:
                exec_px = round(min(line, hit_anchor), 2)
            elif hit_mode:
                exec_px = hit_anchor
            else:
                exec_px = (round(snap, 2) if snap is not None
                           and snap > 0.0 else None)
            if hit_mode and exec_px is not None:
                uses_bid = abs(exec_px - hit_anchor) < 0.0001
        elif tp_leg:
            if hit_mode:
                if line is not None and line <= hit_anchor:
                    exec_px = round(line, 2)
                else:
                    exec_px = hit_anchor
                    uses_bid = True
            else:
                # Pure line quote: keep the rule's own line price (snap), never lift it above the criterion or collar it to mid.
                exec_px = (round(line, 2) if line is not None
                           else round(snap, 2) if snap is not None else None)
        elif leg_txt == "idle_exit":
            # [IDLE-EXIT] Same single-fresh-quote pipeline; sell limit rounds UP
            # to a legal tick and must stay >= frozen cost and inside the band.
            icfg = params.get("idle_exit_cfg") or {}
            if icfg.get("enabled") is not True:
                return out, False, "idle_exit_disabled"
            cost = _to_float(ctxt.get("protective_cost"), None)
            up_s = _to_float(ctxt.get("up_stop"), None)
            down_s = _to_float(ctxt.get("down_stop"), None)
            tick_at = _to_float(fresh.get("market_tick_at"), None)
            req_at = _to_float(fresh.get("quote_observed_at"), None)
            age_ms = _to_float((params.get("vwap_fill_cfg") or {}).get("quote_max_age_ms"), None)
            if (cost is None or not math.isfinite(cost) or cost <= 0.0
                    or up_s is None or down_s is None or not math.isfinite(up_s)
                    or not math.isfinite(down_s) or up_s < down_s or cost > up_s):
                return out, False, "idle_exit_price_unproven"
            if (tick_at is None or not math.isfinite(tick_at) or tick_at <= 0.0
                    or req_at is None or not math.isfinite(req_at)
                    or age_ms is None or not math.isfinite(age_ms) or age_ms <= 0.0):
                return out, False, "idle_exit_quote_unproven"
            age = (req_at * 1000.0) - tick_at
            if age < 0.0 or age > age_ms:
                return out, False, "idle_exit_quote_stale"
            raw_px = max(bid, cost)
            exec_px = math.ceil(raw_px * 100.0 - 1e-9) / 100.0
            if exec_px > up_s or exec_px < down_s or exec_px < cost:
                return out, False, "idle_exit_price_infeasible"
        else:
            base_px = snap if snap is not None and snap > 0.0 else hit_anchor
            exec_px = round(base_px, 2)
        if uses_bid and hit_anchor < mid * (1.0 - slip_ratio):
            _exec_price_log(symbol, side, snap, bid, ask, mid, None,
                            "exec_price_below_collar")
            return out, False, "exec_price_below_collar"
    elif side_txt == "buy":
        passive = (str(params.get("entry_price_mode") or "") == "vwap_pullback"
                   and not leg_txt.startswith("t_") and leg_txt != "t_leg")
        ask_anchor = round(ask + ticks * 0.01, 2)
        vcfg = params.get("vwap_fill_cfg") or {}
        vwap_branch = (passive and vcfg.get("enabled") is True)
        if vwap_branch:
            decision_target = _to_float(signal.get("decision_target"), None)
            tick_at = _to_float(fresh.get("market_tick_at"), None)
            age_ms = _to_float(vcfg.get("quote_max_age_ms"), None)
            req_at = _to_float(fresh.get("quote_observed_at"), None)
            if (decision_target is None or not math.isfinite(decision_target)
                    or decision_target <= 0.0 or tick_at is None
                    or not math.isfinite(tick_at) or tick_at <= 0.0
                    or age_ms is None or not math.isfinite(age_ms) or age_ms <= 0.0
                    or req_at is None or not math.isfinite(req_at)):
                return out, False, "vwap_fill_quote_unproven"
            age = (req_at * 1000.0) - tick_at
            if age < 0.0 or age > age_ms:
                return out, False, "vwap_fill_quote_stale"
            board = {"up_stop": ctxt.get("up_stop"), "down_stop": ctxt.get("down_stop")}
            vexec, vwhy = vwap_fill_decide(
                params, out.get("signal_price"), decision_target, fresh, board, vcfg)
            if vexec is None:
                _exec_price_log(symbol, side, snap, bid, ask, mid, None, vwhy)
                return out, False, vwhy
            exec_px = vexec
            _log("VWAP_FILL v=1 sym=%s target=%.2f ask1=%.2f exec=%.2f reason=%s"
                 % (ascii(symbol), decision_target, ask, exec_px, vwhy))
            if exec_px > mid * (1.0 + slip_ratio):
                _exec_price_log(symbol, side, snap, bid, ask, mid, None,
                                "exec_price_above_collar")
                return out, False, "exec_price_above_collar"
        elif passive:
            limit = snap
            if limit is None or not math.isfinite(limit) or limit <= 0.0:
                _exec_price_log(symbol, side, snap, bid, ask, mid, None,
                                "exec_price_unavailable")
                return out, False, "exec_price_unavailable"
            market_px = (last if last is not None and math.isfinite(last)
                         and last > 0.0 else mid)
            if market_px <= limit:
                _exec_price_log(symbol, side, snap, bid, ask, mid, None,
                                "vwap_pullback_passed")
                return out, False, "vwap_pullback_passed"
            exec_px = round(min(limit, ask_anchor), 2)
        else:
            exec_px = ask_anchor
        if exec_px > mid * (1.0 + slip_ratio):
            _exec_price_log(symbol, side, snap, bid, ask, mid, None,
                            "exec_price_above_collar")
            return out, False, "exec_price_above_collar"
    else:
        _exec_price_log(symbol, side, snap, bid, ask, mid, None,
                        "exec_side_invalid")
        return out, False, "exec_side_invalid"
    if exec_px is None or not math.isfinite(exec_px) or exec_px <= 0.0:
        _exec_price_log(symbol, side, snap, bid, ask, mid, None,
                        "exec_price_unavailable")
        return out, False, "exec_price_unavailable"
    out["price"] = float(exec_px)
    qty = _to_float(out.get("qty"), 0.0) or 0.0
    out["amount"] = round(qty * float(exec_px), 2)
    _exec_price_log(symbol, side, snap, bid, ask, mid, out["price"], "ok")
    return out, True, "ok"
def _tick_of(ContextInfo, symbol):
    """One snapshot -> the flat dict the rule layer reads, or {} when absent.
    Round-scoped batch is consulted first (A-ROUTE 2026-11-18); a miss or a
    stale snapshot falls through to the original per-symbol read below, keeping
    the price chain fail-closed if the batch never answers on a given build.
    """
    if str(_STATE.get("round_tick_ns") or "full") == "held":
        snap = _STATE.get("tick_snapshot_held")
        rnd = _STATE.get("tick_snapshot_held_round")
    else:
        snap = _STATE.get("tick_snapshot")
        rnd = _STATE.get("tick_snapshot_round")
    if isinstance(snap, dict) and symbol in snap and rnd == _STATE.get("round_moment"):
        return snap[symbol]
    getter = getattr(ContextInfo, "get_full_tick", None)
    if not callable(getter):
        _warn_once("no_tick", "ContextInfo.get_full_tick unavailable")
        return {}
    code = _qmt_code(symbol)
    try:
        raw = getter([code])
    except Exception as exc:
        _warn_once("tick_fail:%s" % symbol, "get_full_tick failed: %s" % repr(exc)[:120])
        return {}
    if not isinstance(raw, dict):
        return {}
    # The client echoes the key it was given; accept both shapes so a build that
    # normalises codes back to bare keys does not silently read as "no price".
    entry = raw.get(code)
    if not isinstance(entry, dict):
        entry = raw.get(symbol)
    if not isinstance(entry, dict):
        return {}
    # Keep the BARE symbol on the normalised tick: ctx identity stays bare.
    return normalize_tick(symbol, entry)
def _batch_ticks(ContextInfo, symbols, positions, namespace="full", slice_tag=None):
    """A-ROUTE companion 2026-11-18: ONE batched get_full_tick for the whole
    scan universe per round, rekeyed to BARE symbols into a round-scoped snapshot.
    Why: the per-symbol path above costs ~1000 serial reads (~45s/round on this
    client) and is the reason decisions lag the market. The 11-18 probe proved
    the client DOES answer batched reads -- but ONLY for SUFFIXED codes (bare
    universe asked=1000 got=48). So feed every code through _qmt_code and rekey
    the answered keys back to bare before caching.
    FAIL-CLOSED by construction: a missing API, an exception, or an empty/odd
    payload leaves the snapshot empty, and _tick_of then falls back to its
    original per-symbol read for EVERY name -- never worse than before this
    function existed. The snapshot is keyed by the round moment so a stale
    batch from a prior round can never be served. Only names that actually
    answered are cached; misses fall through to the per-symbol path. No order,
    no budget, no state beyond the round snapshot is touched.
    """
    # Clear LAST round's snapshot up front: a batch that fails/returns empty must never leave a stale cache behind, even if the round key were reused.
    ns = "held" if str(namespace or "full") == "held" else "full"
    if ns == "held":
        _STATE.pop("tick_snapshot_held", None)
        _STATE.pop("tick_snapshot_held_round", None)
    else:
        _STATE.pop("tick_snapshot", None)
        _STATE.pop("tick_snapshot_round", None)
    getter = getattr(ContextInfo, "get_full_tick", None)
    if not callable(getter):
        return
    bare = []
    seen = set()
    for s in list(symbols or []) + list((positions or {}).keys()):
        key = str(s)
        if key and key not in seen:
            seen.add(key)
            bare.append(key)
    if not bare:
        return
    codes = [_qmt_code(s) for s in bare]
    try:
        raw = getter(codes)
    except Exception:  # noqa: BLE001 - batch is an optimisation, never a gate
        # Batch quote enrichment is best-effort only; the round proceeds without it.
        return
    if not isinstance(raw, dict) or not raw:
        return
    snap = {}
    for s, code in zip(bare, codes):
        entry = raw.get(code)
        if not isinstance(entry, dict):
            entry = raw.get(s)
        if isinstance(entry, dict):
            snap[s] = normalize_tick(s, entry)
    if ns == "held":
        _STATE["tick_snapshot_held"] = snap
        _STATE["tick_snapshot_held_round"] = _STATE.get("round_moment")
    else:
        _STATE["tick_snapshot"] = snap
        _STATE["tick_snapshot_round"] = _STATE.get("round_moment")
    if snap:
        _log("batch_ticks got=%d asked=%d ns=%s slice=%s" % (
            len(snap), len(bare), ns, str(slice_tag or "-")))
def _quote_noop(_data=None):
    """No-op quote push callback: QMT 2.1.39.1 calls the subscribe callback on
    every push even when None (TypeError flood); the carrier reads snapshots."""
    return None
def _whole_subscribe(whole, arg):
    try:
        return whole(arg, _quote_noop)
    except TypeError:
        return whole(arg)
def _subscribe_fns(ContextInfo):
    """P0-A (2026-11-17): resolve the subscribe callables BY LITERAL NAME.
    The 11-16 "fix" resolved the subscribe names through `_fn(...)`, but `_fn` only
    knows the four whitelisted trade fns (passorder/cancel/get_trade_detail_data/
    get_account), so the lookup for the subscribe names was ALWAYS None and the init
    subscribed -- every sell leg and the T legs read last_price=None all day and
    returned silently. This build exposes get_full_tick but the SUBSCRIBE calls
    were never made, so the tick came back empty for unsubscribed symbols.
    Resolution goes through getattr(ContextInfo, "<literal name>", None) -- the
    same shape as _tick_of / _download_day_bars. g2 forbids getattr with a
    VARIABLE name; here both names are literals, so it is allowed.
    Returns (whole_fn, per_symbol_fn, api_state) where api_state is
    present | absent | error so the init receipt can name WHY nothing subscribed.
    """
    whole = getattr(ContextInfo, "subscribe_whole_quote", None)
    per_symbol = getattr(ContextInfo, "subscribe_quote", None)
    if not callable(whole) and not callable(per_symbol):
        return (whole if callable(whole) else None,
                per_symbol if callable(per_symbol) else None, "absent")
    return (whole if callable(whole) else None,
            per_symbol if callable(per_symbol) else None, "present")
def _subscribe_market(ContextInfo):
    """SUBSCRIBE-FIX P0-A (2026-11-17): whole-market subscribe via getattr.
    get_full_tick returns EMPTY for symbols that were never subscribed; the 11-16
    version routed subscribe through _fn (whitelist of 4 trade fns) so it was
    always None and NOTHING subscribed -- logs showed `tried=[] per_symbol_ok=0`
    while the sell legs sat blind all day. This is the real fix: call the
    literal subscribe fns, with a signature ladder because the whole-market call
    shape differs across builds (list of markets vs one market), and record the
    api state so a silent no-op can never pass as "ran but failed" again.
    """
    whole, _per, api = _subscribe_fns(ContextInfo)
    tried = []
    if api == "absent":
        _log("subscribe_market tried=[] api=absent per_symbol=0/0")
        return "absent"
    if callable(whole):
        # W1: pass both markets at once (the common 2.x shape).
        # 2026-12-21: callback=_quote_noop -- a None callback is invoked by QMT
        # on every push (TypeError flood); see _quote_noop.
        try:
            sub_id = _whole_subscribe(whole, ["SH", "SZ"])
            tried.append("W1=%s" % _short_id(sub_id))
        except Exception as exc:  # noqa: BLE001
            tried.append("W1=err:%s" % repr(exc)[:60])
            # W2: one market per call (fallback build).
            for market in ("SH", "SZ"):
                try:
                    sub_id = _whole_subscribe(whole, market)
                    tried.append("%s=%s" % (market, _short_id(sub_id)))
                except Exception as exc2:  # noqa: BLE001
                    tried.append("%s=err:%s" % (market, repr(exc2)[:40]))
    # api= present means the fn existed and we at least attempted a call; error means every attempted shape raised (subscribe genuinely unavailable).
    api_state = "error" if any("err:" in t for t in tried) and not _any_ok(tried) else api
    _log("subscribe_market tried=[%s] api=%s" % (",".join(tried), api_state))
    return api_state
def _any_ok(tried):
    """True when at least one ladder entry returned a usable subscription id."""
    for t in tried:
        if "err:" not in t and not t.endswith("=bad") and not t.endswith("=none"):
            if "=" in t and t.rsplit("=", 1)[-1] not in ("bad", "none", "-"):
                return True
    return False
def _subscribe_held(ContextInfo, positions):
    """P0-A per-symbol fallback: subscribe only the HELD symbols, once per day
    (whole-market covers the pool; this closes the gap when it is rejected).
    Idempotent per day via _STATE."""
    _whole, per, api = _subscribe_fns(ContextInfo)
    if not callable(per):
        return
    if not positions:
        return
    day = day_key(now_cn())
    done = _STATE.setdefault("subbed_today", {})
    if done.get("day") != day:
        done.clear()
        done["day"] = day
    n = 0
    for symbol, row in positions.items():
        if not row or float(row.get("qty", 0.0) or 0.0) <= 0.0:
            continue
        if symbol in done:
            continue
        # 2026-11-18: suffixed code + tick ladder (bare code was a silent no-op).
        code = _qmt_code(symbol)
        sub_id = None
        for shape in ((code, "tick", "follow"), (code, "tick"), (code, "1m", "follow")):
            try:
                sub_id = per(*shape, result_type="list", callback=_quote_noop)
            except Exception:  # noqa: BLE001
                try:
                    sub_id = per(*shape)
                except Exception:  # noqa: BLE001
                    continue
            break
        if sub_id is None:
            continue
        done[symbol] = _short_id(sub_id)
        n += 1
    if n:
        _log("subscribe_held new=%d held_total=%d" % (n, len(done) - 1))
def _subscribe_1m_symbol(ContextInfo, symbol, done, per):
    """Subscribe one bare-code symbol on the 1m period; returns True if newly added.
    Suffixed code + 1m period ladder proven by the 2026-11-18 probe. The ledger
    key is always the bare symbol so pos_view joins keep working; failures are
    swallowed and reported as False.
    """
    if not callable(per) or not symbol or not isinstance(done, dict):
        return False
    if symbol in done:
        return False
    code = _qmt_code(symbol)
    sub_id = None
    for shape in ((code, "1m", "follow"), (code, "1m")):
        try:
            sub_id = per(*shape, result_type="list", callback=_quote_noop)
        except Exception:  # noqa: BLE001
            try:
                sub_id = per(*shape)
            except Exception:  # noqa: BLE001
                continue
        break
    if sub_id is None:
        return False
    done[symbol] = _short_id(sub_id)
    return True
def _subscribe_1m_held(ContextInfo, positions):
    """A-ROUTE 2026-11-18: subscribe 1m for held names (client bar engine reads
    it); only held names, idempotent per day, read-only, failures swallowed."""
    _whole, per, _api = _subscribe_fns(ContextInfo)
    if not callable(per) or not positions:
        return
    day = day_key(now_cn())
    done = _STATE.setdefault("subbed_1m_today", {})
    if done.get("day") != day:
        done.clear()
        done["day"] = day
    n = 0
    for symbol, row in positions.items():
        if not row or float(row.get("qty", 0.0) or 0.0) <= 0.0:
            continue
        if _subscribe_1m_symbol(ContextInfo, symbol, done, per):
            n += 1
    if n:
        _log("subscribe_1m_held new=%d held_total=%d" % (n, len(done) - 1))
def _n_shape_subscribe_1m(ContextInfo, symbol, day):
    """P2-1 2026-12-24: subscribe the current n_shape candidate on 1m once per day.
    Shares the same per-day ledger as held-name subscriptions; idempotent in
    process, read-only, every failure swallowed. Never called when the D4 MACD
    switch is off (the caller returns early before the budget/fetch path).
    """
    try:
        if not symbol:
            return False
        _whole, per, _api = _subscribe_fns(ContextInfo)
        if not callable(per):
            return False
        day = str(day or "")
        done = _STATE.setdefault("subbed_1m_today", {})
        if done.get("day") != day:
            done.clear()
            done["day"] = day
        return _subscribe_1m_symbol(ContextInfo, symbol, done, per)
    except Exception:  # noqa: BLE001 - subscription is best effort only
        return False
def _short_id(sub_id):
    """Normalize a subscribe return into a short readable token.
    -1 is a FAILURE sentinel on this client and reads like a real subscription id
    when printed as "-1", so it is mapped to `bad`; None/empty maps to `none`.
    """
    try:
        value = int(sub_id)
    except (TypeError, ValueError):
        return "none"
    if value < 0:
        return "bad"
    return str(value)
# ---- PRICE-PROBE 2026-11-18 (owner: "why did nothing trade today") ---------- Live evidence that forced this probe: `round_skips total=859 no_price=770` AND
# `sell_blind held_without_price=2 total_held=2` -- the carrier could not price a single symbol, not even the two positions it is supposed to exit. The buy lane
# therefore died at rule_fillable and all three sell legs stood blind, which is the whole of "today placed nothing".
# Before the price path is touched we need a receipt naming WHICH read shape still answers on this client. Five shapes, all read-only:
#   1) one BATCHED get_full_tick over the whole pool (the proposed fix) 2) the per-symbol get_full_tick (today's only read)
#   3) subscribe_quote(symbol, "tick") followed by 2) -- is the subscription period ("1m" today) the reason nothing arrives?
#   4) get_market_data_ex(period="tick") -- tick bars instead of snapshots 5) get_market_data_ex(period="1d")  -- is the history leg dead too?
# A round with the probe on trades exactly what it traded before: the only
# output is a log line. It never touches _STATE["sent"], the budget, or any
# trade helper -- and the probe body must never grow a place/cancel call.
#
# Every 5th round only: rounds already sit ~45s apart because ~1000 serial
# per-symbol reads cost ~45ms each; probing every round would add log volume
# and no information.
_PROBE_ROUND_EVERY = 5
def _probe_hits(raw, symbol):
    """How many tick entries a snapshot read returned (0 for any odd shape)."""
    if not isinstance(raw, dict):
        return 0
    if symbol:
        entry = raw.get(symbol)
        return 1 if isinstance(entry, dict) and bool(entry) else 0
    hits = 0
    for key in raw.keys():
        if isinstance(raw.get(key), dict):
            hits += 1
    return hits
def _probe_mde_rows(getter, symbol, period, fields, count):
    """Rows one get_market_data_ex read returned; -1 means the call raised."""
    try:
        payload = getter(fields, [symbol], period=period, count=count)
    except Exception:  # noqa: BLE001 -- a signature this build rejects IS the answer
        return -1
    return len(_bar_dicts_of(payload, symbol))
def _probe_priced_one(ContextInfo, getter, symbol):
    """Shape 2: the per-symbol snapshot read the round loop uses today."""
    if not callable(getter):
        return 0
    try:
        return _probe_hits(getter([symbol]), symbol)
    except Exception:  # noqa: BLE001
        return 0
def _probe_subscribe_tick(ContextInfo, symbol):
    """Shape 3: subscribe for TICKS (today's held-subscribe asks for "1m").
    Returns the short subscription id, or a reason tag. Idempotent per day per
    symbol so a probe round never turns into a subscription storm.
    """
    _whole, per, _api = _subscribe_fns(ContextInfo)
    if not callable(per):
        return "api_absent"
    day = day_key(now_cn())
    done = _STATE.setdefault("probe_subbed", {})
    if done.get("day") != day:
        done.clear()
        done["day"] = day
    if symbol in done:
        return str(done[symbol])
    try:
        sub_id = per(symbol, "tick", callback=_quote_noop)
    except Exception:  # noqa: BLE001
        try:
            sub_id = per(symbol, "tick", "follow", callback=_quote_noop)
        except Exception:  # noqa: BLE001
            done[symbol] = "err"
            return "err"
    done[symbol] = _short_id(sub_id)
    return str(done[symbol])
def _probe_subscribe_1m(ContextInfo, symbol):
    """Shape 6: subscribe the MINUTE period and let the CLIENT aggregate.
    Live question 2026-11-18 12:2x: the minute legs (afternoon reseal, T intraday)
    read `get_market_data_ex(..., "1m", ...)`, and the local minute store is
    empty (the SZ/60 minute shard holds one file). A downloader is absent from
    this build, but 1m bars do not need one -- the client bar engine aggregates
    the ticks it already pushes. The suffixed "1m" subscribe has never been
    exercised (the 11-18 rebuild made "tick" primary and "1m" an unreachable
    fallback; the pre-11-18 bare-code "1m" call returned id 0, a silent no-op).
    Returns the short id, or a reason tag. Idempotent per day per symbol.
    """
    _whole, per, _api = _subscribe_fns(ContextInfo)
    if not callable(per):
        return "api_absent"
    day = day_key(now_cn())
    done = _STATE.setdefault("probe_1m", {})
    if done.get("day") != day:
        done.clear()
        done["day"] = day
    if symbol in done:
        return str(done[symbol])
    try:
        sub_id = per(symbol, "1m", "follow", callback=_quote_noop)
    except Exception:  # noqa: BLE001
        try:
            sub_id = per(symbol, "1m", callback=_quote_noop)
        except Exception:  # noqa: BLE001
            done[symbol] = "err"
            return "err"
    done[symbol] = _short_id(sub_id)
    return str(done[symbol])
def _probe_price_channels(ContextInfo, positions):
    """Read-only receipt: which price channel still answers on this client.
    Called once every _PROBE_ROUND_EVERY rounds from run_round. Symbols probed:
    the held rows first (those are the ones the sell legs must see), then the
    first pool names, capped at four so the probe can never become the reason a
    round is slow.
    """
    seq = int(_STATE.get("probe_seq") or 0) + 1
    _STATE["probe_seq"] = seq
    if (seq - 1) % _PROBE_ROUND_EVERY != 0:
        return
    asked = []
    for symbol in (positions or {}):
        row = (positions or {}).get(symbol) or {}
        try:
            qty = float(row.get("qty", 0.0) or 0.0)
        except (TypeError, ValueError):
            qty = 0.0
        if qty > 0.0:
            asked.append(str(symbol))
    for symbol in (PARAMS.get("symbols") or []):
        if len(asked) >= 4:
            break
        if str(symbol) not in asked:
            asked.append(str(symbol))
    asked = asked[:4]
    if not asked:
        _log("tick_probe skipped=no_symbols")
        return
    getter = getattr(ContextInfo, "get_full_tick", None)
    mde = getattr(ContextInfo, "get_market_data_ex", None)
    universe = [str(s) for s in (PARAMS.get("symbols") or [])]
    if callable(getter):
        # Shape 1: ONE batched call over the whole baked pool. The SAMPLE of the
        # keys that came back is the format receipt: if the hits are exactly the
        # dotted codes, the pool's bare codes are the bug.
        try:
            raw_batch = getter(universe)
            batch_hits = _probe_hits(raw_batch, None)
            sample = ""
            if isinstance(raw_batch, dict):
                keys = [str(k) for k in raw_batch.keys()]
                keys.sort()
                sample = "|".join(keys[:4])
            _log("tick_probe batch asked=%d got=%d sample=%s" % (
                len(universe), batch_hits, sample))
        except Exception as exc:  # noqa: BLE001
            _log("tick_probe batch raised=%s" % repr(exc)[:80])
    else:
        _log("tick_probe batch api=absent")
    # Shapes 2..5, one line per symbol: read before subscribing, subscribe for TICKS, read again (does the subscription change the answer?), then the two
    # bar reads. "-1" means the call shape was rejected, "0" means accepted but empty -- those are different diagnoses and must not be folded together.
    priced = 0
    for symbol in asked:
        sfx = _qmt_code(symbol)
        one = _probe_priced_one(ContextInfo, getter, symbol)
        one_sfx = one if sfx == symbol else _probe_priced_one(ContextInfo, getter, sfx)
        sub = _probe_subscribe_tick(ContextInfo, symbol)
        sub_tick = _probe_priced_one(ContextInfo, getter, symbol)
        if sfx == symbol:
            sfx_sub = sub
            sfx_tick = sub_tick
        else:
            sfx_sub = _probe_subscribe_tick(ContextInfo, sfx)
            sfx_tick = _probe_priced_one(ContextInfo, getter, sfx)
        if not callable(mde):
            mde_tick = -1
            mde_day = -1
        else:
            mde_tick = _probe_mde_rows(mde, symbol, "tick", ["close"], 1)
            mde_day = _probe_mde_rows(mde, symbol, "1d", ["close", "volume"], 2)
        # Shapes 6..7 (2026-11-18 12:2x, MINUTE LEG): can the client aggregate the 1m bars itself, with no downloader at all? The suffixed "1m" subscribe
        # has never actually run -- the 11-18 rebuild switched _subscribe_held to "tick" and left "1m" as an unreachable fallback, while the old bare+1m
        # call returned id 0 (a silent no-op). Read BEFORE subscribing (so round N shows the pre-subscription state), subscribe, read again: if a later
        # round reports mde_1m > 0 the afternoon-reseal and T minute legs can be fed from inside QMT. mde_1d_sfx is the same question for day bars --
        # the production read now uses the suffixed code, this proves whether the
        # local store actually answers it.
        if callable(mde):
            mde_day_sfx = _probe_mde_rows(mde, sfx, "1d", ["close", "volume"], 2)
            mde_1m = _probe_mde_rows(mde, sfx, "1m", ["close"], 5)
        else:
            mde_day_sfx = -1
            mde_1m = -1
        sub_1m = _probe_subscribe_1m(ContextInfo, sfx)
        if callable(mde):
            mde_1m_after = _probe_mde_rows(mde, sfx, "1m", ["close"], 5)
        else:
            mde_1m_after = -1
        if one or one_sfx or sub_tick or sfx_tick or mde_tick > 0 or mde_day > 0:
            priced += 1
        # TWO lines on purpose: the client truncates one printed line at ~150 chars (13:00 receipt: `... mde_tick=0 mde_1d` and then cut), so the
        # bar readings were the first thing to fall off the end.
        _log("tick_probe sym=%s one=%d one_sfx=%d sub=%s sfx=%s sub_tick=%d sfx_tick=%d" % (
            symbol, one, one_sfx, sub, sfx_sub, sub_tick, sfx_tick))
        _log("tick_probe M sym=%s mde_tick=%d mde_1d=%d d1d_sfx=%d mde_1m=%d sub1m=%s mde_1m_after=%d" % (
            symbol, mde_tick, mde_day, mde_day_sfx, mde_1m, sub_1m, mde_1m_after))
    _log("tick_probe summary asked=%d priced=%d universe=%d" % (
        len(asked), priced, len(universe)))
def _kick_day_bars(ContextInfo, symbols):
    """The one and only QMT day-bar download leg (batch, then legacy queue).
    2026-12-01 D-0: outside-universe holdings need this same leg once; there
    must not be a second downloader with slightly different error handling.
    """
    _STATE.pop("hist_bars_cache", None)
    dl = getattr(ContextInfo, "download_history_data2", None)
    if not callable(dl):
        dl1 = getattr(ContextInfo, "download_history_data", None)
        if callable(dl1):
            pending = _STATE.setdefault("dl1_pending", [])
            for sym in symbols:
                if sym not in pending:
                    pending.append(sym)
            _log("day_bars_download legacy mode queued=%d (batched per round)" % len(pending))
        else:
            _log("WARN no downloader API in this build: precalc is the only history source")
        return
    if not symbols:
        return
    def _cb(data):
        try:
            done = 0
            if isinstance(data, dict):
                fin = data.get("finished") or data.get("finish") or []
                done = len(fin) if isinstance(fin, (list, tuple)) else 1
            _log("day_bars_download callback finished=%s" % str(done))
        except Exception:
            _log("day_bars_download callback fired")
    try:
        dl([_qmt_code(s) for s in symbols], "1d", "", "", _cb)
        _log("day_bars_download kicked symbols=%d period=1d" % len(symbols))
    except Exception as exc:
        _log("WARN download_history_data2 failed: %s" % repr(exc)[:120])
def _ensure_held_day_bars(ContextInfo, day, held_outside):
    """D-0: one-shot day-bar backfill for the few held codes outside the pool.
    Without it a held name outside `params.symbols` can never produce a long
    signal on the box (002009 on 2026-12-01), so its sell channel existed but
    its signal source did not. Failed downloads must be visible and retried on
    the next trading day, not silently counted as "no signal".
    """
    tally = _STATE.setdefault("scan_sell_only", {})
    tally["held"] = len(held_outside)
    if not held_outside:
        return
    key = (str(day), tuple(sorted(held_outside)))
    if _STATE.get("held_bars_key") == key:
        return
    _STATE["held_bars_key"] = key
    miss = 0
    for sym in held_outside:
        try:
            if len(_hist_bars(ContextInfo, sym) or []) < 20:
                miss += 1
        except Exception:
            miss += 1
    tally["bars_miss"] = miss
    _log("scan_sell_only bars_miss=%d held=%d" % (miss, len(held_outside)))
    if miss:
        _kick_day_bars(ContextInfo, [sym for sym in held_outside
                                     if not _hist_bars(ContextInfo, sym)])
def _download_day_bars(ContextInfo):
    """2026-11-11 owner direction: pull the day bars FROM QMT itself.
    The 11-03 probe saw an empty get_market_data_ex because the client had no
    local daily history -- the official fix is download_history_data2 (the
    client's own downloader; no files, no out-of-process network). Kicked once
    in init for the whole pool; after the callback fires, _hist_bars starts
    returning real bars and every bars-consuming tactic goes live. precalc
    stays as the fallback for symbols the download never covers.
    """
    _kick_day_bars(ContextInfo, list(PARAMS.get("symbols") or []))
def _pump_legacy_downloads(ContextInfo):
    """Drain the legacy downloader queue, N symbols per round.
    The legacy download_history_data(stock, period, start, end) is synchronous
    per symbol; draining the whole pool inside init would freeze the first
    handlebar for minutes. Batching keeps the round cadence while the local
    day-bar store fills up, after which get_market_data_ex starts returning
    real series and the bars-consuming tactics go live on their own.
    """
    pending = _STATE.get("dl1_pending") or []
    if not pending:
        return
    dl1 = getattr(ContextInfo, "download_history_data", None)
    if not callable(dl1):
        _STATE["dl1_pending"] = []
        return
    batch, _STATE["dl1_pending"] = pending[:20], pending[20:]
    ok = 0
    for sym in batch:
        try:
            dl1(_qmt_code(sym), "1d", "", "")
            ok += 1
        except Exception as exc:  # noqa: BLE001
            _warn_once("dl1_fail", "legacy day-bar download failed: %s" % repr(exc)[:100])
    _log("day_bars_download legacy batch done=%d remain=%d" % (ok, len(_STATE["dl1_pending"])))
def _precalc_bars(symbol, tick):
    """PRECALC-SERIES (2026-11-16 owner): decode the pregen bars_seq into bar
    dicts and append one synthetic in-progress bar from the live tick.
    All 61 factor_defs consume input="bars" (daily series), and this build has
    no downloader API -- bars_coverage was 52/961, so the factor engine
    abstained on 96% of the pool and never even reached the max_positions
    refusal. The pregen sequence (hithink daily bars, forward-adjusted, ending
    on the previous session) is the only data leg that can feed them.
    Two hard rules here:
      * WHOLE-SEQUENCE REPLACEMENT ONLY: local bars (get_market_data_ex) and
        the pregen series use different adjustment bases; splicing them at a
        seam would fabricate a one-day jump that poisons momentum/breakout.
        The caller decides which source wins; this function never merges.
      * NEVER INVENT: a symbol without bars_seq keeps the honest abstain.
    The synthetic today-bar carries real close/volume/amount from the tick;
    open/high/low stay None because get_full_tick has no such fields, so
    HighLow/Atr family factors decline on today's bar only while the
    close/volume/amount family (Mom/Brk/VMA/Alpha/RSI/VolSurge ...) stays
    live. Rows are ints scaled by 1000 on the pregen side (see bars_seq).
    """
    seq = ((PARAMS.get("precalc") or {}).get(symbol) or {}).get("bars_seq")
    if not isinstance(seq, dict):
        return []
    scale = seq.get("scale") or 1000
    rows = seq.get("rows") or []
    bars = []
    for row in rows:
        if not isinstance(row, (list, tuple)) or len(row) < 4:
            continue
        try:
            bars.append({"open": None,
                         "high": row[0] / float(scale),
                         "low": row[1] / float(scale),
                         "close": row[2] / float(scale),
                         "volume": float(row[3]),
                         "amount": float(row[4]) if len(row) > 4 else None,
                         # [IDLE-EXIT] dated closed bar (bars_seq col 6 = YYYYMMDD)
                         "date": str(row[5])[:8] if len(row) > 5 else None})
        except (TypeError, ValueError, IndexError):
            continue
    if not bars:
        return []
    if tick and tick.get("last_price"):
        bars.append({"open": None, "high": None, "low": None,
                     "close": tick.get("last_price"),
                     "volume": tick.get("volume"),
                     "amount": tick.get("amount")})
    return bars
def _idle_dated_bars(symbol):
    """[IDLE-EXIT] Decode dated closed bars from one single-source bars_seq.

    Uses row[5] (YYYYMMDD) and never mixes local QMT bars with pregen bars
    (different adjustment bases). Missing/duplicate/out-of-order dates or
    non-finite OHLC yield [] so idle-exit abstains fail-closed.
    """
    seq = ((PARAMS.get("precalc") or {}).get(symbol) or {}).get("bars_seq")
    if not isinstance(seq, dict):
        return []
    rows = seq.get("rows") or []
    scale = float(seq.get("scale") or 1000.0)
    if not math.isfinite(scale) or scale <= 0.0:
        return []
    out = []
    prev_day = 0
    for row in rows:
        if not isinstance(row, (list, tuple)) or len(row) < 6:
            return []
        try:
            day = int(str(row[5])[:8])
            hi, lo, cl = float(row[0]) / scale, float(row[1]) / scale, float(row[2]) / scale
        except (TypeError, ValueError, IndexError):
            return []
        if (day <= prev_day or not math.isfinite(hi) or not math.isfinite(lo)
                or not math.isfinite(cl) or hi <= 0.0 or lo <= 0.0 or cl <= 0.0 or hi < lo):
            return []
        out.append({"date": day, "high": hi, "low": lo, "close": cl})
        prev_day = day
    return out
def _bar_dicts_of(payload, symbol):
    """get_market_data_ex payload -> bar dicts for the rules library.
    Field lists are extracted with the same attribute-or-dict reader as
    _series, then zipped position-wise into {open,high,low,close,volume,amount}
    dicts (the shape columns_from_bars / _f_day_data expect). Short/ragged
    fields are padded with None -- the rules treat missing fields as NaN.
    """
    entry = None
    if isinstance(payload, dict):
        entry = payload.get(symbol, payload)
    if entry is None:
        return []
    # g2 demands a LITERAL attribute name on every getattr -- six explicit reads.
    def _col_open():
        v = getattr(entry, "open", None)
        if v is None and isinstance(entry, dict):
            v = entry.get("open")
        return v
    def _col_high():
        v = getattr(entry, "high", None)
        if v is None and isinstance(entry, dict):
            v = entry.get("high")
        return v
    def _col_low():
        v = getattr(entry, "low", None)
        if v is None and isinstance(entry, dict):
            v = entry.get("low")
        return v
    def _col_close():
        v = getattr(entry, "close", None)
        if v is None and isinstance(entry, dict):
            v = entry.get("close")
        return v
    def _col_volume():
        v = getattr(entry, "volume", None)
        if v is None and isinstance(entry, dict):
            v = entry.get("volume")
        return v
    def _col_amount():
        v = getattr(entry, "amount", None)
        if v is None and isinstance(entry, dict):
            v = entry.get("amount")
        return v
    def _as_list(value):
        if value is None:
            return []
        try:
            return list(value)
        except TypeError:
            return []
    cols = {
        "open": _as_list(_col_open()),
        "high": _as_list(_col_high()),
        "low": _as_list(_col_low()),
        "close": _as_list(_col_close()),
        "volume": _as_list(_col_volume()),
        "amount": _as_list(_col_amount()),
    }
    n = max((len(v) for v in cols.values()), default=0)
    bars = []
    for i in range(n):
        bar = {}
        for f, col in cols.items():
            raw = col[i] if i < len(col) else None
            try:
                bar[f] = float(raw) if raw is not None else None
            except (TypeError, ValueError):
                bar[f] = None
        bars.append(bar)
    return bars
# ---- AFTERNOON-RESEAL 2026-11-17 (owner: sell-side protective leg, in-client) ----
# leader_decay / leader_decay_v2 are LIVE sell tactics that were structurally dead: ctx["afternoon_reseal"] was only ever read from baked precalc, which never
# carried it, so the rule declined forever (None) and never sold. The 17:46 read/value probe on this exact box proved the client CAN return 1-minute bars
# (get_market_data_ex positional shape) and the exact limit price (UpStopPrice
# from get_instrument_detail). So compute the protective reading in-client.
# SAFETY (owner ruling 2026-11-17): this is a PROTECTIVE gate -- True/None both
# skip the sell. On ANY missing reading (no minute bars, no timestamps, no
# limit price) return None => no sell (fail-closed, never assume "not resealed"
# from absent data). Mirrors Go shortbase.go:71 / adapter.go:447-454, but uses
# the EXACT UpStopPrice instead of Go's name-based limit-pct inference.
def _minute_bars_payload(ContextInfo, symbol, count):
    """Fetch today's 1-minute bars with the shape the 17:46 probe proved.
    The probe: get_market_data_ex([], [code], "1m", "", "", 20, "front")
    returned {code: DataFrame(close,high,low,open,amount,stime,...)}. Keyword
    shapes (field=/fieldList=) all raised TypeError on this build, so use the
    positional shape only. Absent/exception -> None (caller stays fail-closed).
    """
    getter = getattr(ContextInfo, "get_market_data_ex", None)
    if not callable(getter):
        return None
    try:
        payload = getter([], [_qmt_code(symbol)], "1m", "", "", int(count), "front")
    except Exception:  # noqa: BLE001 - no minute data is a valid outcome
        return None
    return _rekey_payload(payload, symbol) if isinstance(payload, dict) else None
def _instrument_up_stop(ContextInfo, symbol):
    """Exact limit-up price from the instrument detail (probe: UpStopPrice).
    Literal getattr only (g2). None when the API is absent, raises, or carries
    no usable price -> caller stays fail-closed.
    """
    getter = getattr(ContextInfo, "get_instrument_detail", None)
    if not callable(getter):
        return None
    try:
        detail = getter(_qmt_code(symbol))
    except Exception:  # noqa: BLE001
        return None
    if not isinstance(detail, dict):
        return None
    value = detail.get("UpStopPrice")
    try:
        price = float(value)
    except (TypeError, ValueError):
        return None
    return price if price > 0 else None
def _bar_times(entry, n):
    """Timestamps of a market-data entry as strings, len n, or None.
    The QMT DataFrame exposes its time axis as `stime` (probe column listing)
    and/or as the DataFrame index. Both are read by LITERAL attribute/key, so
    the sandbox g2 rule (no variable-name getattr) is satisfied. A payload
    without any readable time axis yields None -> the caller cannot prove a
    14:30 reseal and stays fail-closed.
    """
    times = None
    try:
        column = getattr(entry, "stime", None)
        if column is None and isinstance(entry, dict):
            column = entry.get("stime")
        if column is not None:
            times = list(column)
    except (TypeError, ValueError):  # noqa: BLE001
        times = None
    if not times:
        try:
            index = getattr(entry, "index", None)
            if index is not None:
                times = list(index)
        except (TypeError, ValueError):  # noqa: BLE001
            times = None
    if not times or len(times) < n:
        return None
    return times
def _compact_day_of(stamp):
    """A bar stamp's day as YYYYMMDD, or None when it cannot be read.
    Accepts "20261203", "2026-12-03", "2026-12-03 10:31:00" and
    "20261203103100": only digits and the usual datetime separators are
    allowed, and the first eight digits must exist. Pure string work, same
    posture as _is_after_1430 -- no date parser, no clock, no locale, and
    junk can never manufacture a day.
    """
    text = str(stamp)
    for ch in text:
        if not (ch.isdigit() or ch in "-: ."):
            return None
    digits = "".join(ch for ch in text if ch.isdigit())
    if len(digits) < 8:
        return None
    return digits[:8]
def _last_bar_is_today_of(entry, count, day):
    """True/False when the newest bar's day is readable, None when it is not.
    The QMT daily payload ends on TODAY'S IN-PROGRESS bar while the market is
    open (get_market_data_ex keeps updating it). Its high/low are therefore a
    PARTIAL session, not a close. None means "the time axis is unreadable" and
    the rule layer treats it as incomplete (skip the tail) -- the conservative
    direction: fewer sells, never more.
    """
    if count <= 0:
        return False
    times = _bar_times(entry, count)
    if not times:
        return None
    last_day = _compact_day_of(times[-1])
    if last_day is None:
        return None
    return last_day == day
def _is_after_1430(stamp):
    """True iff a bar timestamp is 14:30 or later (Beijing wall clock).
    Accepts "202611171430" (YYYYMMDDHHMM), "20261117143000" (+SS),
    "2026-11-17 14:30:00" and "14:30". Pure string work: no date parser, no
    clock, no locale. A stamp carrying letters or too few digits is rejected
    (False) so junk can never manufacture a protective True.
    """
    text = str(stamp)
    # Only digits and common datetime separators are plausible; anything else (letters, stray words) is unparseable and must not be read as a time.
    for ch in text:
        if not (ch.isdigit() or ch in "-: ."):
            return False
    digits = "".join(ch for ch in text if ch.isdigit())
    if len(digits) >= 12:
        hhmm = digits[8:12]        # YYYYMMDDHHMM(SS): positions 8-11 are HHMM
    elif len(digits) == 6:
        hhmm = digits[0:4]         # HHMMSS
    elif len(digits) == 4:
        hhmm = digits              # HHMM
    else:
        return False
    try:
        hour, minute = int(hhmm[:2]), int(hhmm[2:])
    except ValueError:
        return False
    if hour < 0 or hour > 23 or minute < 0 or minute > 59:
        return False
    return hour > 14 or (hour == 14 and minute >= 30)
def _afternoon_reseal_from(payload, symbol, up_stop, tol):
    """PURE: minute bars + exact limit price -> reseal bool, or None.
    None = cannot prove (no bars / no timestamps / no limit price) => the
    caller skips the sell. True = a bar at/after 14:30 closed at/above the
    limit (within tol) => protective skip. False = bars exist, none resealed.
    `tol` is the sealed-board MULTIPLIER from params (`ld_seal_tolerance`
    0.995), the same ruler the Go adapter uses (`close >= boardPx *
    shortSealTolerance`). Until 2026-11-24 this line read `up_stop * (1.0 -
    tol)`, i.e. 0.5% of the board price, so every name with afternoon bars
    counted as "still sealed" and leader_decay could never sell after 14:30.
    """
    if not up_stop or up_stop <= 0:
        return None
    entry = payload.get(symbol, payload) if isinstance(payload, dict) else None
    if entry is None:
        return None
    close_entry = getattr(entry, "close", None)
    if close_entry is None and isinstance(entry, dict):
        close_entry = entry.get("close")
    if close_entry is None:
        return None
    try:
        closes = [float(v) if v is not None else None for v in list(close_entry)]
    except (TypeError, ValueError):
        return None
    n = len(closes)
    if n == 0:
        return None
    times = _bar_times(entry, n)
    if times is None:                      # cannot prove timing -> fail closed
        return None
    threshold = up_stop * float(tol)
    for index in range(n):
        close = closes[index]
        if close is None:
            continue
        if _is_after_1430(times[index]) and close >= threshold:
            return True
    return False
def _afternoon_reseal(ContextInfo, symbol, tol, count):
    """Adapter: pull minute bars + UpStopPrice, then the pure judgment.
    Only called for held symbols by build_context, so the extra reads stay
    bounded (a handful of positions, not the whole 1000-name pool).
    """
    up_stop = _instrument_up_stop(ContextInfo, symbol)
    if up_stop is None:
        return None
    payload = _minute_bars_payload(ContextInfo, symbol, count)
    return _afternoon_reseal_from(payload, symbol, up_stop, tol)
# --- TP-LADDER 2026-11-24 --------------------------------------------------
# Two-stage take-profit, LIVE (owner: "I do not want shadow, I want live").
#
# The box can prove almost none of this by itself: it has no disk (broker ban),
# session memory dies on every delivery, and the counter's POSITION row carries
# neither the entry tactic nor the peak price. So the cloud bakes
# `params.tp_plan` per position (strategy / open date / stage / peak /
# take-profit point / manual flag) from its own fills+daily truth, and the box merges in only what it CAN see: today's bars and today's own orders. No plan
# for a held name => the ladder abstains (fail-closed), never "no take-profit point", which would be read as "run the retrace ladder at once".
def _tp_plan_of(day, symbol):
    """Baked plan for this code today, or None when the cloud has not spoken."""
    book = PARAMS.get("tp_plan")
    if not isinstance(book, dict):
        return None
    per_day = book.get(str(day))
    if not isinstance(per_day, dict):
        return None
    plan = per_day.get(_bare(symbol))
    return plan if isinstance(plan, dict) else None
def _tp_column(entry, name):
    """One OHLC column as floats (literal attribute reads only, g2-safe)."""
    values = None
    if name == "high":
        values = getattr(entry, "high", None)
        if values is None and isinstance(entry, dict):
            values = entry.get("high")
    elif name == "close":
        values = getattr(entry, "close", None)
        if values is None and isinstance(entry, dict):
            values = entry.get("close")
    if values is None:
        return None
    try:
        return [None if v is None else float(v) for v in list(values)]
    except (TypeError, ValueError):
        return None
def _tp_secs_of_bar(stamp):
    """Seconds since midnight from a bar stamp, or None when unparseable."""
    text = str(stamp)
    for ch in text:
        if not (ch.isdigit() or ch in "-: ."):
            return None
    digits = "".join(ch for ch in text if ch.isdigit())
    if len(digits) >= 12:
        hhmmss = digits[8:14]
    elif len(digits) == 6:
        hhmmss = digits
    elif len(digits) == 4:
        hhmmss = digits + "00"
    else:
        return None
    try:
        hour = int(hhmmss[0:2])
        minute = int(hhmmss[2:4])
        second = int(hhmmss[4:6]) if len(hhmmss) >= 6 else 0
    except ValueError:
        return None
    if hour < 0 or hour > 23 or minute < 0 or minute > 59 or second < 0 or second > 59:
        return None
    return hour * 3600 + minute * 60 + second
def _tp_open_no_reseal_from(payload, symbol, up_stop, secs, moment):
    """PURE: did the name seal the board today and then stay off it long enough?
    Owner 2026-11-24: "the dragon is often already a tail when we buy it, it
    can break the board the very next day, so judge it on sealed-then-opened
    alone" -- there is NO take-profit precondition on this leg.
    True requires all three to be provable from today's minute bars: at least
    one bar reached the exact limit (high within the seal MULTIPLIER, the same
    ruler `_afternoon_reseal_from` and the Go adapter use), the LAST bar is
    below it, and at least `secs` seconds have passed since the last sealed
    bar. Missing bars / timestamps / limit price -> None, and the caller does
    not clear: never infer "not resealed" from a reading we do not have.
    """
    if not up_stop or up_stop <= 0 or moment is None:
        return None
    entry = payload.get(symbol, payload) if isinstance(payload, dict) else None
    if entry is None:
        return None
    highs = _tp_column(entry, "high")
    closes = _tp_column(entry, "close")
    if not highs or not closes:
        return None
    n = min(len(highs), len(closes))
    if n == 0:
        return None
    times = _bar_times(entry, n)
    if times is None:
        return None
    tol = float(PARAMS.get("ld_seal_tolerance") or 0.0)
    if tol <= 0.0 or tol > 1.0:
        return None                          # no usable ruler -> fail closed
    # `ld_seal_tolerance` is a MULTIPLIER on the board price (0.995), not a give-back ratio: the Go adapter tests `close >= boardPx * tol`. Writing
    # `up_stop * (1.0 - tol)` here yields half a percent OF THE BOARD PRICE and silently marks every name with afternoon bars as "sealed today".
    threshold = up_stop * tol
    now_secs = moment.hour * 3600 + moment.minute * 60 + moment.second
    last_seal = None
    for index in range(n):
        high = highs[index]
        if high is None or high < threshold:
            continue
        stamp = _tp_secs_of_bar(times[index])
        if stamp is None:
            continue
        if last_seal is None or stamp > last_seal:
            last_seal = stamp
    if last_seal is None:
        return None
    if closes[n - 1] is None or closes[n - 1] >= threshold:
        return None
    if now_secs - last_seal < float(secs):
        return None
    return True
def _tp_peak_of(payload, symbol, plan):
    """Peak price since the position opened: baked daily high vs today's bars."""
    peak = None
    if isinstance(plan, dict):
        try:
            baked = float(plan.get("peak") or 0.0)
        except (TypeError, ValueError):
            baked = 0.0
        if baked > 0.0:
            peak = baked
    entry = payload.get(symbol, payload) if isinstance(payload, dict) else None
    highs = _tp_column(entry, "high") if entry is not None else None
    if highs:
        today_high = None
        for value in highs:
            if value is None:
                continue
            if today_high is None or value > today_high:
                today_high = value
        if today_high is not None and (peak is None or today_high > peak):
            peak = today_high
    return peak
def _short_is(short, code):
    """True when `short` is exactly `code` + a full 6-digit code (TP600519).
    The 6-digit requirement is what separates our own orders from a prefix
    collision: `TP6005` is not a code we can ever emit, and counting it would
    silently mark the ladder as fired for a name that never got one.
    """
    text = str(short or "")
    code = str(code or "")
    if not code or not text.startswith(code):
        return False
    rest = text[len(code):]
    return len(rest) == 6 and rest.isdigit()
def _tp_fired(day, symbol, orders):
    """Did WE already send a take-profit order for this code today?
    Two legs, deliberately ORed:
    * this process's own sent set -- the counter's ORDER table lags by seconds,
      which is long enough for a same-round add to slip in (sells are walked
      before buys in `run_round`);
    * counter evidence, ANY status -- a cancelled TP did not sell, but it did
      open the ladder, and re-firing it every round would loop. Same
      conservative direction as _buy_retry_counter (which also counts unfilled
      attempts).
    Owner ruling 7 ("no same-day add/re-buy after a take-profit") must hold
    from the second the order goes out, not from the second the counter shows
    it, so the memory leg is not an optimisation -- it is the correctness fix.
    """
    fired = _STATE.get("tp_fired")
    if isinstance(fired, set) and (day, _bare(symbol)) in fired:
        return True
    codes = PARAMS.get("signal_codes") or {}
    wanted = []
    for name in ("take_profit", "take_profit_clear"):
        code = str(codes.get(name) or "")
        if code:
            wanted.append(code)
    if not wanted:
        return False
    for row in orders or []:
        if _bare(row.get("symbol")) != _bare(symbol):
            continue
        for code in wanted:
            if _short_is(row.get("short_code"), code):
                return True
    return False
def _stop_fired(day, symbol, orders):
    """Did a stop_loss/reduce_position order fire for this code today?
    Memory leg: successful placements recorded this session. Counter leg: today's
    order rows carrying an SL/RD short code (any status, same conservative
    direction as _tp_fired). Day-keyed, no cross-day carry-over.
    """
    fired = _STATE.get("stop_fired")
    if isinstance(fired, set) and (day, _bare(symbol)) in fired:
        return True
    codes = PARAMS.get("signal_codes") or {}
    wanted = [str(codes.get(n) or "") for n in ("stop_loss", "reduce_position")]
    wanted = [c for c in wanted if c]
    if not wanted:
        return False
    for row in orders or []:
        if _bare(row.get("symbol")) != _bare(symbol):
            continue
        for code in wanted:
            if _short_is(row.get("short_code"), code):
                return True
    return False
def _stop_note_placed(day, symbol, short):
    """Record a confirmed SL/RD placement in the same-day stop_fired memory.
    Only called after a successful order placement (mirrors _tp_note_placed);
    the day key makes the block expire automatically on the next session.
    """
    codes = PARAMS.get("signal_codes") or {}
    wanted = [str(codes.get(n) or "") for n in ("stop_loss", "reduce_position")]
    for code in wanted:
        if code and _short_is(short, code):
            fired = _STATE.get("stop_fired")
            if not isinstance(fired, set):
                fired = set()
                _STATE["stop_fired"] = fired
            fired.add((day, _bare(symbol)))
            return
def _tp_filled(day, symbol, orders):
    """Did a take-profit order for this code actually FILL today (traded > 0)?
    HUANGTAI-TP-AUDIT-20261207 (owner ruling #3): the LADDER stage may only be
    advanced by a confirmed fill. An accepted-but-unfilled take-profit -- still
    resting, or stale-cancelled after `tp_order_timeout_sec` -- must not turn
    the remaining position into Stage 1, otherwise the second half is sold at a
    moment the owner never intended. `_tp_fired` stays the BUY-GATE leg and is
    deliberately broader (ANY status, because owner ruling 7 blocks a same-day
    re-buy from the second the order goes out).
    Sources: this process's own fill memory (survives the counter row leaving
    the snapshot) and the counter's ORDER rows (`traded` is the fill volume,
    the same field `counter_codes` trusts). Day-keyed throughout.
    """
    mem = _STATE.get("tp_fill_mem") or {}
    if (day, _bare(symbol)) in mem:
        return True
    codes = PARAMS.get("signal_codes") or {}
    wanted = []
    for name in ("take_profit", "take_profit_clear", "take_profit_requote"):
        code = str(codes.get(name) or "")
        if code:
            wanted.append(code)
    if not wanted:
        return False
    for row in orders or []:
        if _bare(row.get("symbol")) != _bare(symbol):
            continue
        traded = _to_float(row.get("traded"), 0.0) or 0.0
        if traded <= 0.0:
            continue
        for code in wanted:
            if _short_is(row.get("short_code"), code):
                return True
    return False
def _tp_stage_of(day, symbol, plan, orders):
    """0 = full position, 1 = half already sold (max of all three readings).
    Three sources, deliberately max()ed: the baked plan (survives a delivery),
    this process's own fill memory (best latency) and the counter's own rows
    (the durable proof). Reading LOW would sell a second half at the take-profit
    point; reading HIGH only defers the half sale to the next fresh position,
    so the conservative direction is unambiguous.
    A placement that has NOT filled is intentionally absent from every source
    here (`_tp_filled`, not `_tp_fired`): the ladder moves only on a fill.
    """
    stage = 0
    if isinstance(plan, dict):
        try:
            stage = max(stage, int(plan.get("stage") or 0))
        except (TypeError, ValueError):
            pass
    mem = _STATE.get("tp_stage_mem") or {}
    remembered = mem.get((day, _bare(symbol)))
    if remembered is not None:
        try:
            stage = max(stage, int(remembered))
        except (TypeError, ValueError):
            pass
    if _tp_filled(day, symbol, orders):
        # A counter row proves the fill for this round; remember it so a later snapshot that no longer carries the row (the counter keeps a window)
        # cannot demote the position back to Stage 0.
        _STATE.setdefault("tp_fill_mem", {})[(day, _bare(symbol))] = True
        stage = max(stage, int(PARAMS.get("tp_stage_half") or 0))
    return stage
def _tp_note_placed(day, symbol, short):
    """Remember that a TP order was PLACED here (cache only, never a stage move).
    Writes two things, both day-keyed so a stale day can never leak in:
    * `tp_pending` -- the placement is still waiting for a fill. Kept for the
      readout only; it never promotes the ladder (see `_tp_filled`);
    * `tp_fired` -- the buy gate's memory leg (`_tp_fired`), which closes the
      seconds-long window where the counter's ORDER row does not exist yet and
      a same-round add could otherwise slip through.
    HUANGTAI-TP-AUDIT-20261207: the Stage-1 write that used to live here moved
    to `_tp_stage_of`'s fill-confirmed branch. An unfilled TP (the 000995 case:
    order out, cancelled, never traded) must leave the position at Stage 0.
    """
    codes = PARAMS.get("signal_codes") or {}
    for name in ("take_profit", "take_profit_clear"):
        code = str(codes.get(name) or "")
        if code and _short_is(short, code):
            _STATE.setdefault("tp_pending", {})[(day, _bare(symbol))] = short
            fired = _STATE.get("tp_fired")
            if not isinstance(fired, set):
                fired = set()
                _STATE["tp_fired"] = fired
            fired.add((day, _bare(symbol)))
def _tp_tally_bucket(name):
    """Per-hour SET of codes behind one ladder reading (positions only, tiny).
    A set of codes -- not a counter -- because the hourly line is read as
    "how many POSITIONS are in this state". A counter would multiply by the
    number of rounds in the hour and make `covered` look like 40 on a 4-name
    book, which is exactly the kind of number that gets misread as "the cloud
    baked 40 plans".
    """
    tally = _STATE.setdefault("tp_tally", {})
    bucket = tally.get(name)
    if not isinstance(bucket, set):
        bucket = set()
        tally[name] = bucket
    return bucket
def _tp_readout():
    """One ASCII line per hour naming the ladder's coverage.
    `unknown` counts held names the cloud baked NO plan for; `stage1` names
    already sold half; `dragon_open` is the dragon leg's own reading (True =
    off the board long enough to clear); `blocked` counts names refused by the
    same-day re-buy gate; `peak_raised` counts names whose in-client peak beat
    the baked one. `unknown` non-zero is the critical one: those names abstain
    from the ladder whole (fail-closed) and this line is the only way to tell
    "the ladder declined" from "the ladder was never armed" -- the same lesson
    as bars_coverage and sector_hit.
    """
    tally = _STATE.get("tp_tally") or {}
    _STATE["tp_tally"] = {}
    def _n(name):
        bucket = tally.get(name)
        return len(bucket) if isinstance(bucket, set) else 0
    _log("tp_ladder enabled=%s covered=%d unknown=%d stage1=%d dragon_open=%d"
         " blocked=%d peak_raised=%d no_reseal_sec=%.0f" % (
             "on" if PARAMS.get("tp_ladder_enabled") else "off",
             _n("known"), _n("unknown"), _n("stage1"), _n("dragon_open"),
             _n("blocked"), _n("peak_raised"),
             float(PARAMS.get("tp_dragon_open_no_reseal_sec") or 0.0)))
def _mean_tail(values, n):
    vals = [v for v in values if v]
    if len(vals) < n:
        return None
    return sum(vals[-n:]) / float(n)
# --------------------------------------------------------------------------- PORT-SELL-GUARD 2026-12-01 (owner ruling): the two decelerators in front of
# every PORTED sell leg. Why they exist: a ported leg (`rules_form` / `rules_factor` / `rules_ladder`)
# emits the WHOLE position via `_f_sell_qty` and judges only "should we leave". It never asks "is this sale at a profit" nor "is the price glued to the day's
# low". On 2026-12-01 `high_churn` cleared 000088 at 4.44 against a 4.51 basis while the day range was 4.43-4.50 -- a full exit within one cent of the low.
# Both gates only DECELERATE, they never veto: a thin-profit exit is degraded to half (the rest keeps trailing), a sale glued to the low is deferred a few
# rounds (do not hand over the chips at the bottom of a slide), and past the round cap it degrades to half. The power to refuse a sale outright still lives
# with the tactic itself and with the cloud adjudicator. Placement contract: called from the SELL dispatch block, AFTER `can_use` is
# proven readable (the half-lot arithmetic needs it and `can_use_unknown` must keep its fail-closed meaning without burning a deferral round) and BEFORE the
# `can_use` lot clamp. The two clamps are not interchangeable: the gate asks "is this a whole-position leg" using `position_qty`, the clamp below still
# governs the actually-sendable size. ---------------------------------------------------------------------------
def _port_sell_tally_set(name):
    """Per-hour SET of codes behind one guard reading (positions only, tiny).
    A set -- not a counter -- because the hourly line is read as "how many
    POSITIONS are in this state". A counter would multiply by the number of
    rounds in the hour and make `half` look like 40 on a 4-name book.
    """
    tally = _STATE.setdefault("port_sell_tally", {})
    bucket = tally.get(name)
    if not isinstance(bucket, set):
        bucket = set()
        tally[name] = bucket
    return bucket
def _port_sell_tally_add(name, n):
    """Per-hour INT counter (rounds deferred / half-sales refused as sub-lot)."""
    tally = _STATE.setdefault("port_sell_tally", {})
    tally[name] = int(tally.get(name) or 0) + int(n)
def _port_sell_half_qty(params, ctx, qty):
    """Whole-lot half of `qty`, capped by `can_use`. None = abstain (sub-lot).
    The arithmetic is byte-for-byte the idiom of `rule_reduce_position`
    (local_executor.py): `lot` as an int, `(int(base*frac) // lot) * lot`.
    `frac` outside (0, 1] disables the gate whole rather than silently
    degrading to a full exit -- a bad knob must not sell MORE than configured.
    """
    lot = int(_to_float(params.get("lot_size"), 0.0))
    frac = _to_float(params.get("port_sell_half_fraction"), 0.0)
    if lot <= 0 or frac is None or frac <= 0.0 or frac > 1.0:
        return None
    base = int(qty)
    can_use = _to_float(ctx.get("can_use_qty"), None)
    # section HIGH-CHURN-FIX 13.1 (owner 2026-12-03): base = sellable, not held qty.
    # Unknown sellable => abstain (outer can_use_unknown early-exit already covers this;
    # this is belt-and-braces). can_use==0 is the counter truth "all locked today" -- never fall back to held qty and sell T+1-locked shares.
    if can_use is None:
        return None
    base = min(base, int(can_use))
    if base < lot:
        return None
    half = (int(base * frac) // lot) * lot
    if half <= 0:
        return lot  # top up to one lot (neither sell-all nor abstain)
    return half
def _port_sell_half(params, ctx, symbol, qty, reason):
    """Degrade to half: ('half', qty, reason) or ('pass', None, noop/sub-lot)."""
    half = _port_sell_half_qty(params, ctx, qty)
    if half is None:
        # Not enough for one lot: refuse the sale whole (never pay a fee to
        # sell zero shares). The caller sees qty=None and skips with the reason.
        _port_sell_tally_add("under_lot", 1)
        return ("half", None, "port_sell_half_under_lot")
    if half >= int(qty):
        return ("pass", None, "port_sell_half_noop")
    _port_sell_tally_set("half").add(symbol)
    return ("half", half, reason)
def _port_sell_guard(params, ctx, signal, day):
    """Ported-sell decelerator -> (action, qty, reason).
    action: 'pass' | 'defer' | 'half'
    qty   : only meaningful for 'half'; None means "abstain, do not send".
    Scope: `set(_PORTED_RULES) - set(params["port_sell_exempt"])`. Built-in legs,
    shadow legs (dropped earlier by `mode != "live"`) and the T leg all pass
    through untouched -- the built-in ladder's profit/depth semantics were ruled
    on by the owner and must not be wrapped again.
    """
    qty = _to_float(signal.get("qty"), 0.0)
    if qty is None or qty <= 0:
        return ("pass", None, "")
    kind = str(signal.get("kind") or "")
    exempt = set(params.get("port_sell_exempt") or [])
    if kind not in _PORTED_RULES or kind in exempt:
        return ("pass", None, "")
    short = str(signal.get("short_code") or "")
    if short.startswith("t0:") or short.startswith("t:"):
        return ("pass", None, "")  # the T leg has its own sizing chain
    pos_qty = _to_float(ctx.get("position_qty"), 0.0)
    if pos_qty is None or pos_qty <= 0 or qty < pos_qty * 0.999:
        return ("pass", None, "")  # a partial leg: not ours to slow down
    symbol = ctx.get("symbol")
    # ---- B. position gate first: "do not hit the day's low" is the original complaint, and it must win over the profit gate when both apply.
    last = _to_float(ctx.get("last_price"), None)
    day_low = _to_float(ctx.get("day_low"), None)
    near_pct = _to_float(params.get("port_sell_near_low_pct"), None)
    max_rounds = _to_float(params.get("port_sell_near_low_max_rounds"), 0.0)
    if (last is not None and last > 0.0 and day_low is not None and day_low > 0.0
            and near_pct is not None and near_pct >= 0.0):
        if last <= day_low * (1.0 + near_pct / 100.0):
            # Keyed by NAME, not by (name, kind): the question is "is this name glued to its low", and a second tactic on the same name must
            # not earn a second full budget of deferrals on the same tape.
            defer = _STATE.setdefault("port_sell_defer", {})
            key = (day, symbol)
            n = int(defer.get(key) or 0) + 1
            defer[key] = n
            _port_sell_tally_set("gated_low").add(symbol)
            if max_rounds is None or max_rounds <= 0 or n <= max_rounds:
                _port_sell_tally_add("deferred", 1)
                return ("defer", None, "port_sell_near_low")
            # Past the cap: stop waiting, but still do not hand over everything.
            return _port_sell_half(params, ctx, symbol, qty, "port_sell_near_low_half")
    # 2026-12-30 D4: kind-level half-sale decelerator. Distribution rules such
    # as high_churn keep half the position on a full-exit signal after the
    # near-low deferral has had its chance. Whole-lot floor follows
    # _port_sell_half_qty.
    half_kinds = set(params.get("port_sell_half_kinds") or [])
    if kind in half_kinds:
        return _port_sell_half(params, ctx, symbol, qty, "port_sell_kind_half")
    # ---- A. profit gate: an exit with no profit is degraded to half. A missing cost or price counts as "no profit" (the conservative direction: the leg
    # keeps half its exposure instead of dumping it at the bottom).
    cost = _to_float(ctx.get("position_cost"), 0.0)
    floor = _to_float(params.get("port_sell_pnl_floor_pct"), 0.0)
    if floor is None:
        floor = 0.0
    pnl_known = (cost is not None and cost > 0.0 and last is not None and last > 0.0)
    if not pnl_known:
        _port_sell_tally_set("pnl_unknown").add(symbol)
        return _port_sell_half(params, ctx, symbol, qty, "port_sell_pnl_half")
    pnl = (last - cost) / cost * 100.0
    if pnl <= floor:
        return _port_sell_half(params, ctx, symbol, qty, "port_sell_pnl_half")
    # Both gates cleared: reset the near-low deferral counter so a LATER approach to the low starts its own budget. Without this reset the count
    # survives the whole day and the next dip would go straight to a half sale (the cap would be spent by a tape that already recovered once).
    defer = _STATE.get("port_sell_defer") or {}
    defer.pop((day, symbol), None)
    _STATE["port_sell_defer"] = defer
    return ("pass", None, "")
def _port_sell_readout():
    """One ASCII line per hour naming the two gates' activity.
    Without it "the gate is off" and "the gate never fired" look identical on
    the log. Reading guide: `deferred` climbing while `half` stays flat means
    the name is glued to its low all day (a sliding tape), not that the gate is
    broken.
    """
    tally = _STATE.get("port_sell_tally") or {}
    _STATE["port_sell_tally"] = {}
    def _n(name):
        bucket = tally.get(name)
        if isinstance(bucket, set):
            return len(bucket)
        return int(bucket or 0)
    exempt = PARAMS.get("port_sell_exempt") or []
    _log("port_sell_guard enabled=1 exempt=%d gated_low=%d deferred=%d half=%d"
         " pnl_unknown=%d under_lot=%d" % (
             len(exempt), _n("gated_low"), _n("deferred"), _n("half"),
             _n("pnl_unknown"), _n("under_lot")))
def _line_shift_tally(lines, symbol):
    """Count this round's direction/cap for the hourly line_shift readout.
    Only live holdings reach here, so `applied` is a position count, not a
    per-rule count (a name evaluating four legs must not be counted four times).
    """
    agg = _STATE.setdefault("line_shift_tally", {})
    direction = int(lines.get("dir") or 0)
    if direction > 0:
        agg.setdefault("long", set()).add(symbol)
    elif direction < 0:
        agg.setdefault("bear", set()).add(symbol)
    else:
        agg.setdefault("none", set()).add(symbol)
    if lines.get("capped"):
        agg.setdefault("capped", set()).add(symbol)
    if lines.get("reduced"):
        agg.setdefault("reduced", set()).add(symbol)
def _line_shift_readout():
    """One ASCII line per hour: without it "no signal" and "no shift wired"
    look identical in the log (the retire of `Extends` removed the old clue).
    """
    tally = _STATE.get("line_shift_tally") or {}
    _STATE["line_shift_tally"] = {}
    def _n(name):
        return len(tally.get(name) or set())
    _log("line_shift long=%d bear=%d none=%d capped=%d reduced=%d" % (
        _n("long"), _n("bear"), _n("none"), _n("capped"), _n("reduced")))
def _minute_bars_num(value):
    """Compact decimal text for MINUTE_BARS rows (ASCII, no exponent)."""
    try:
        number = float(value)
    except Exception:  # noqa: BLE001
        return "0"
    if not math.isfinite(number):
        return "0"
    text = "%.4f" % number
    text = text.rstrip("0").rstrip(".")
    if text in ("", "-0"):
        return "0"
    return text
def _minute_bars_parse_ts(raw):
    """Return (day8, minute_of_day) from QMT stime shapes, or (None, None)."""
    text = str(raw if raw is not None else "").strip()
    digits = "".join(ch for ch in text if ch.isdigit())
    day8 = ""
    minute = None
    if len(digits) >= 12:
        day8 = digits[:8]
        minute = int(digits[8:10]) * 60 + int(digits[10:12])
    elif len(digits) >= 6:
        # 8-digit date-only stamps have no time; time-only HHMMSS is accepted as an undated in-session row (aggregator filters by requested day).
        first4 = int(digits[:4])
        if len(digits) == 8 and 1900 <= first4 <= 2100:
            return None, None
        hh = int(digits[:2])
        mm = int(digits[2:4])
        if hh > 23 or mm > 59:
            return None, None
        day8 = ""
        minute = hh * 60 + mm
    if minute is None or day8 is None:
        return None, None
    return day8, minute
def _minute_bars_aggregate_5m(rows_1m, day):
    """Aggregate QMT 1m rows for one day into complete 5m bars (pure).
    Contract (PLAN_BUY_DEADLOCK_SELL_OBS_20261222 section 9.3):
      * UTC+8 wall clock, no host timezone use;
      * labels are bucket END times: 09:35..11:30 and 13:05..15:00, 48/day;
      * open=first open, high=max, low=min, close=last close, vol/amount=sum;
      * incomplete buckets (fewer than 5 one-minute rows) are dropped;
      * both timestamp conventions are accepted: bar-start rows (09:30 first)
        bucket to the next 5m boundary; bar-end rows (09:31 first) bucket to
        the boundary at or after the stamp. Each day is detected once from its
        earliest in-session stamp so replay fixtures stay deterministic.
    Returns a list of tuples (hhmm, open, high, low, close, volume, amount).
    """
    day = str(day or "")
    buckets = {}
    earliest = None
    for row in rows_1m or []:
        if not isinstance(row, dict):
            continue
        row_day, minute = _minute_bars_parse_ts(row.get("ts"))
        if row_day is None or (day and row_day and row_day != day):
            continue
        if not (570 <= minute <= 690 or 780 <= minute <= 900):
            continue
        if earliest is None or minute < earliest:
            earliest = minute
        vals = []
        for key in ("open", "high", "low", "close", "volume", "amount"):
            vals.append(_to_float(row.get(key), None))
        if any(v is None or not math.isfinite(v) for v in vals):
            continue
        buckets.setdefault(minute, []).append(vals)
    if not buckets:
        return []
    # QMT 1m rows are bar-END stamps (09:31..11:30, 13:01..15:00) plus an opening 09:30 auction row; fixtures may use bar-START stamps instead
    # (09:30..11:29, 13:00..14:59). Detect from afternoon boundary, not earliest%5.
    start_convention = (((780 in buckets) and (900 not in buckets))
                        or ((690 not in buckets) and (689 in buckets)))
    grouped = {}
    for minute in sorted(buckets.keys()):
        rows_sorted = buckets[minute]
        # Rows at the same minute are already merged by the caller; keep input order so closes[-1] is the last row supplied for the minute.
        if start_convention:
            end_min = (minute // 5 + 1) * 5
        elif minute == 570:
            end_min = 575
        else:
            end_min = ((minute + 4) // 5) * 5
        if not (575 <= end_min <= 690 or 785 <= end_min <= 900):
            continue
        for vals in rows_sorted:
            grouped.setdefault(end_min, []).append(vals)
    out = []
    for end_min in sorted(grouped.keys()):
        bars = grouped[end_min]
        expected = 6 if ((not start_convention) and end_min == 575 and 570 in buckets) else 5
        if len(bars) != expected:
            continue
        opens = [b[0] for b in bars]
        highs = [b[1] for b in bars]
        lows = [b[2] for b in bars]
        closes = [b[3] for b in bars]
        vols = [b[4] for b in bars]
        amts = [b[5] for b in bars]
        out.append(("%02d:%02d" % (end_min // 60, end_min % 60),
                    opens[0], max(highs), min(lows), closes[-1],
                    sum(vols), sum(amts)))
    return out
def _minute_bars_pack(code, day, bars):
    """Encode 5m bars as ASCII MINUTE_BARS log lines (24 bars per line max)."""
    code = str(code or "").strip().upper()
    day = str(day or "")
    rows = list(bars or [])
    chunks = []
    for start in range(0, len(rows), 24):
        chunk = rows[start:start + 24]
        body = ";".join(
            "%s,%s,%s,%s,%s,%s,%s" % (
                bar[0], _minute_bars_num(bar[1]), _minute_bars_num(bar[2]),
                _minute_bars_num(bar[3]), _minute_bars_num(bar[4]),
                _minute_bars_num(bar[5]), _minute_bars_num(bar[6]))
            for bar in chunk)
        chunks.append(body)
    if not chunks:
        return []
    total = len(chunks)
    return [
        "MINUTE_BARS v=1 code=%s day=%s scale=5 seq=%d/%d data=%s" % (
            code, day, idx + 1, total, body)
        for idx, body in enumerate(chunks)
    ]
def _minute_bars_fetch_1m(ContextInfo, code, count):
    """Read-only 1m fetch (dividend_type=none) across known QMT signatures."""
    getter = getattr(ContextInfo, "get_market_data_ex", None)
    if not callable(getter):
        return None
    fields = ["open", "high", "low", "close", "volume", "amount", "stime"]
    qcode = _qmt_code(code)
    try:
        return getter(fields, [qcode], "1m", "", "", count, "none")
    except Exception:  # noqa: BLE001
        pass
    try:
        return getter(fields, [qcode], period="1m", start="", end="",
                      count=count, dividend_type="none")
    except Exception:  # noqa: BLE001
        return None
def _minute_bars_rows_from_payload(payload, code):
    """Convert one get_market_data_ex payload into pure aggregate input rows."""
    if payload is None:
        return []
    entry = payload
    if isinstance(payload, dict):
        qcode = _qmt_code(code)
        entry = payload.get(qcode, payload.get(code, payload))
    if entry is None:
        return []
    def _lit(stamp_attr):
        # Literal attribute reads only (sandbox g2 gate requirement).
        if stamp_attr == "stime":
            val = getattr(entry, "stime", None)
            if val is None and isinstance(entry, dict):
                val = entry.get("stime")
            return val
        if stamp_attr == "time":
            val = getattr(entry, "time", None)
            if val is None and isinstance(entry, dict):
                val = entry.get("time")
            return val
        if stamp_attr == "open":
            val = getattr(entry, "open", None)
            if val is None and isinstance(entry, dict):
                val = entry.get("open")
            return val
        if stamp_attr == "high":
            val = getattr(entry, "high", None)
            if val is None and isinstance(entry, dict):
                val = entry.get("high")
            return val
        if stamp_attr == "low":
            val = getattr(entry, "low", None)
            if val is None and isinstance(entry, dict):
                val = entry.get("low")
            return val
        if stamp_attr == "close":
            val = getattr(entry, "close", None)
            if val is None and isinstance(entry, dict):
                val = entry.get("close")
            return val
        if stamp_attr == "volume":
            val = getattr(entry, "volume", None)
            if val is None and isinstance(entry, dict):
                val = entry.get("volume")
            return val
        val = getattr(entry, "amount", None)
        if val is None and isinstance(entry, dict):
            val = entry.get("amount")
        return val
    def _col(name):
        val = _lit(name)
        if val is None:
            return []
        try:
            return list(val)
        except Exception:  # noqa: BLE001
            return []
    # P4 MINUTE-K-BOX: assemble pure row dicts from parallel QMT columns.
    stamps = _col("stime") or _col("time")
    opens = _col("open")
    highs = _col("high")
    lows = _col("low")
    closes = _col("close")
    vols = _col("volume")
    amts = _col("amount")
    n = min(len(stamps), len(opens), len(highs), len(lows), len(closes),
            len(vols), len(amts))
    rows = []
    for idx in range(n):
        rows.append({
            "ts": stamps[idx],
            "open": opens[idx], "high": highs[idx], "low": lows[idx],
            "close": closes[idx], "volume": vols[idx], "amount": amts[idx],
        })
    return rows
def _minute_bars_probe_line(code, rows):
    """One ASCII MINUTE_PROBE readout line built from a fetched 1m payload."""
    fields = []
    for key in ("open", "high", "low", "close", "volume", "amount"):
        if any(row.get(key) is not None for row in rows or []):
            fields.append(key)
    first = ""
    last = ""
    if rows:
        first = str(rows[0].get("ts") if rows[0].get("ts") is not None else "")
        last = str(rows[-1].get("ts") if rows[-1].get("ts") is not None else "")
    def _tok(text):
        out = []
        for ch in str(text):
            if ch.isalnum() or ch in ".-:_":
                out.append(ch)
            else:
                out.append("_")
        return "".join(out) or "-"
    return ("MINUTE_PROBE v=1 code=%s period=1m dividend=none rows=%d "
            "first=%s last=%s fields=%s" % (
                str(code or "").strip().upper(), len(rows or []),
                _tok(first), _tok(last), ",".join(fields) or "-"))
def _minute_bars_pump(ContextInfo, moment):
    """Low-priority minute-K upload pump (admin account only, never raises).
    Disabled unless PARAMS['minute_bars_upload_enabled'] is True (account
    runtime key; admin=true, facai=false) and the shared runtime
    minute_bars_need checklist names work. Fetches 1m once per selected code
    per round and covers all requested days from that payload under a time
    budget; every exception is swallowed. Today's bars are emitted
    incrementally as complete 5m buckets appear; past days emit once (empty
    past days are marked done for the process day so work advances).
    """
    if PARAMS.get("minute_bars_upload_enabled") is not True:
        return 0
    try:
        need = PARAMS.get("minute_bars_need")
        if not isinstance(need, dict):
            return 0
        items = need.get("items")
        if not isinstance(items, list) or not items:
            return 0
        today = day_key(moment)
        box_state = _STATE.get("minute_bars_box")
        if not isinstance(box_state, dict) or box_state.get("day") != today:
            box_state = {"day": today, "emitted": {}, "today_count": {},
                         "today_at": {}, "probed": {}, "cursor": 0}
            _STATE["minute_bars_box"] = box_state
        emitted = box_state.setdefault("emitted", {})
        today_count = box_state.setdefault("today_count", {})
        today_at = box_state.setdefault("today_at", {})
        probed = box_state.setdefault("probed", {})
        budget_sec = _to_float(PARAMS.get("minute_bars_pump_budget_sec"), 2.0)
        if budget_sec is None or not math.isfinite(budget_sec) or budget_sec <= 0.0:
            budget_sec = 2.0
        max_items = int(_to_float(PARAMS.get("minute_bars_pump_max_items"), 2.0) or 2)
        if max_items <= 0:
            max_items = 2
        count = int(_to_float(PARAMS.get("minute_bars_fetch_count"), 7200.0) or 7200)
        if count <= 0:
            count = 7200
        started = _now_ts()
        done = 0
        total = len(items)
        cursor = int(_to_float(box_state.get("cursor"), 0.0) or 0)
        if total > 0:
            cursor = cursor % total
        scanned = 0
        while scanned < total and done < max_items:
            if _now_ts() - started > budget_sec:
                break
            item = items[cursor]
            cursor = (cursor + 1) % total
            scanned += 1
            box_state["cursor"] = cursor
            if not isinstance(item, dict):
                continue
            code = str(item.get("code") or "").strip().upper()
            days = item.get("days")
            if not code or not isinstance(days, list):
                continue
            target_days = []
            for raw_day in days:
                day_text = str(raw_day or "").replace("-", "")
                if len(day_text) != 8 or not day_text.isdigit():
                    continue
                if day_text > today:
                    continue  # future day is never fetched or emitted
                # P4: decide which historical/today days need a 1m fetch.
                key = "%s|%s" % (day_text, code)
                if day_text == today:
                    last_at = _to_float(today_at.get(code), 0.0)
                    if last_at and _now_ts() - last_at < 30.0:
                        continue
                    target_days.append(day_text)
                else:
                    if key in emitted:
                        continue
                    target_days.append(day_text)
            if not target_days:
                continue
            done += 1
            payload = _minute_bars_fetch_1m(ContextInfo, code, count)
            rows = _minute_bars_rows_from_payload(payload, code)
            if code not in probed and len(probed) < 5:
                probed[code] = 1
                try:
                    _log(_minute_bars_probe_line(code, rows))
                except Exception:  # noqa: BLE001 - probe must never break pump
                    pass
            # P4: group fetched 1m rows by their in-row day before aggregation.
            rows_by_day = {}
            for row in rows:
                row_day, _minute = _minute_bars_parse_ts(row.get("ts"))
                if row_day is None:
                    continue
                rows_by_day.setdefault(row_day or "", []).append(row)
            for day_text in target_days:
                if _now_ts() - started > budget_sec:
                    break
                key = "%s|%s" % (day_text, code)
                day_rows = rows_by_day.get(day_text)
                if not day_rows:
                    day_rows = rows_by_day.get("")
                bars = _minute_bars_aggregate_5m(day_rows or [], day_text)
                if day_text == today:
                    today_at[code] = _now_ts()
                    if not bars:
                        continue
                    prev = int(_to_float(today_count.get(code), 0.0) or 0)
                    if prev < 0 or prev > len(bars):
                        prev = 0
                    if len(bars) <= prev:
                        continue
                    # Emit the full completed-bars snapshot on each change so
                    # repeated lines for one code-day stay a superset (the
                    # uplink groups chunks by code/day; cloud upsert is idempotent).
                    lines = _minute_bars_pack(code, day_text, bars)
                    if not lines:
                        continue
                    for line in lines:
                        _log(line)
                    today_count[code] = len(bars)
                else:
                    if not bars:
                        emitted[key] = 1
                        continue
                    lines = _minute_bars_pack(code, day_text, bars)
                    if not lines:
                        emitted[key] = 1
                        continue
                    for line in lines:
                        _log(line)
                    emitted[key] = 1
        _STATE["minute_bars_pump_last"] = {
            "day": today, "done": done, "at": _now_ts()}
        return done
    except Exception as exc:  # noqa: BLE001 - upload leg never breaks a round
        _warn_once("minute_bars_pump", "minute_bars pump error: " + repr(exc)[:120])
        return 0
def _daily_bars_valid_day8(day):
    """True when text is a plausible compact YYYYMMDD calendar date."""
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
def _daily_bars_ymd_from_days(days):
    """Days since 1970-01-01 -> compact YYYYMMDD (pure arithmetic)."""
    z = int(days) + 719468
    era = z // 146097
    doe = z - era * 146097
    yoe = (doe - doe // 1460 + doe // 36524 - doe // 146096) // 365
    year = yoe + era * 400
    doy = doe - (365 * yoe + yoe // 4 - yoe // 100)
    mp = (5 * doy + 2) // 153
    day_n = doy - (153 * mp + 2) // 5 + 1
    month = mp + 3 if mp < 10 else mp - 9
    if month <= 2:
        year += 1
    return "%04d%02d%02d" % (year, month, day_n)
def _daily_bars_day8(raw):
    """Convert QMT time shapes to compact YYYYMMDD in fixed UTC+8 (pure).
    Accepts epoch seconds, epoch milliseconds, compact YYYYMMDD numbers or
    strings, and dashed/slashed date strings. Host local timezone is never
    consulted: China has no DST, so +28800s arithmetic is exact.
    """
    if raw is None or isinstance(raw, bool):
        return ""
    number = None
    if isinstance(raw, (int, float)):
        number = float(raw)
    else:
        text = str(raw).strip()
        if not text:
            return ""
        stripped = text.replace(".", "", 1)
        if stripped.isdigit() and len(stripped) in (10, 13, 16):
            number = float(text)
        else:
            digits = "".join(ch for ch in text if ch.isdigit())
            if len(digits) < 8:
                return ""
            day = digits[:8]
            return day if _daily_bars_valid_day8(day) else ""
    if number is None or not math.isfinite(number) or number <= 0.0:
        return ""
    value = int(number)
    if value < 100000000:
        text = str(value)
        return text if _daily_bars_valid_day8(text) else ""
    if value >= 1000000000000:
        value = value // 1000
    elif value >= 100000000000000:
        value = value // 1000000
    if value >= 1000000000000:
        value = value // 1000
    days = (value + 28800) // 86400
    day = _daily_bars_ymd_from_days(days)
    return day if _daily_bars_valid_day8(day) else ""
def _daily_bars_fetch(ContextInfo, code, start_day, end_day):
    """Read-only 1d fetch: always explicit front-adjusted, both signatures.
    Returns (payload, why). Missing date column fails closed with
    ([], "no_date_column") and warns once; neither signature available or
    both raising returns ([], "qmt_error"). Never fabricates a date.
    """
    getter = getattr(ContextInfo, "get_market_data_ex", None)
    if not callable(getter):
        return [], "qmt_error"
    fields = ["open", "high", "low", "close", "volume", "amount", "time"]
    qcode = _qmt_code(code)
    count = 160
    start_text = _daily_bars_day8(start_day)
    end_text = _daily_bars_day8(end_day)
    if start_text and end_text:
        try:
            y1, m1, d1 = int(start_text[0:4]), int(start_text[4:6]), int(start_text[6:8])
            y2, m2, d2 = int(end_text[0:4]), int(end_text[4:6]), int(end_text[6:8])
            days = (y2 - y1) * 365 + (m2 - m1) * 31 + (d2 - d1)
            if days > 0:
                count = max(20, min(600, days + 20))
        except (TypeError, ValueError):
            count = 160
    result = None
    try:
        result = getter(fields, [qcode], "1d", "", "", count, "front")
    except Exception:  # noqa: BLE001
        result = None
    if result is None:
        try:
            result = getter(fields, [qcode], period="1d", start_time="",
                            end_time="", count=count, dividend_type="front")
        except Exception:  # noqa: BLE001
            # QMT daily fetch errors degrade to empty rows with a reason, never raise.
            result = None
    if result is None:
        return [], "qmt_error"
    if not _daily_bars_has_time_column(result, code):
        _warn_once("daily_bars_no_date_column",
                   "DAILY_BARS_FAIL no_date_column; refusing undated rows")
        return [], "no_date_column"
    return result, ""
def _daily_bars_entry_of(payload, code):
    if payload is None:
        return None
    if isinstance(payload, dict):
        qcode = _qmt_code(code)
        if qcode in payload:
            return payload.get(qcode)
        if code in payload:
            return payload.get(code)
        return payload
    return payload
# Column lookup tolerates both dict and list daily-bar payloads, returning [] on bad shape.
def _daily_bars_col(entry, key):
    if entry is None:
        return []
    if key == "time":
        val = getattr(entry, "time", None)
        if val is None and isinstance(entry, dict):
            val = entry.get("time")
    elif key == "open":
        val = getattr(entry, "open", None)
        if val is None and isinstance(entry, dict):
            val = entry.get("open")
    elif key == "high":
        val = getattr(entry, "high", None)
        if val is None and isinstance(entry, dict):
            val = entry.get("high")
    elif key == "low":
        val = getattr(entry, "low", None)
        if val is None and isinstance(entry, dict):
            val = entry.get("low")
    elif key == "close":
        val = getattr(entry, "close", None)
        if val is None and isinstance(entry, dict):
            val = entry.get("close")
    elif key == "volume":
        val = getattr(entry, "volume", None)
        if val is None and isinstance(entry, dict):
            val = entry.get("volume")
    else:
        val = getattr(entry, "amount", None)
        if val is None and isinstance(entry, dict):
            val = entry.get("amount")
    if val is None:
        return []
    if isinstance(val, dict):
        return []
    if isinstance(val, (str, bytes)):
        return [val]
    if isinstance(val, (list, tuple)):
        return list(val)
    # 2026-12-29 BOX-DAILY-K: the client's daily payload hands the columns over
    # as ARRAY-LIKE objects (pandas Series / numpy arrays), not python lists.
    # The old reader only accepted list/tuple, so every column collapsed into
    # a single opaque value, every row failed the numeric checks, and the pump
    # logged "why=empty" for EVERY code (118/118 attempts on 2026-12-29) --
    # box_daily_bars therefore stayed empty and the cloud precalc had nothing
    # to bake from. Convert anything iterable into a real list, like the
    # proven _bar_dicts_of reader already does.
    try:
        return list(val)
    except TypeError:
        return [val]
def _daily_bars_index_times(entry):
    """DataFrame-shaped payloads carry the bar date in the index, not a column."""
    idx = getattr(entry, "index", None)
    if idx is None:
        return []
    try:
        return list(idx)
    except TypeError:
        return []
# Detect the optional time column exposed by QMT get_local_data payloads.
def _daily_bars_has_time_column(payload, code):
    if isinstance(payload, list):
        if not payload:
            return False
        first = payload[0]
        return isinstance(first, dict) and ("time" in first or "day" in first)
    entry = _daily_bars_entry_of(payload, code)
    if entry is None:
        return False
    raw = _daily_bars_col(entry, "time")
    if raw:
        return True
    if isinstance(entry, dict) and "day" in entry:
        return True
    if getattr(entry, "time", None) is not None:
        return True
    # 2026-12-29 BOX-DAILY-K: DataFrame-shaped payloads keep the bar date in
    # the index; without this the date column looks absent and the read is
    # refused as "no_date_column" even though the bars are right there.
    return bool(_daily_bars_index_times(entry))
def _daily_bars_rows_from_payload(payload, code, need_days, shares_per_lot=100):
    """Pure payload -> normalized front/share daily rows for needed days.
    Dates use fixed UTC+8 arithmetic; malformed/non-finite/non-positive
    prices and negative volume/amount are dropped; volume is multiplied by
    shares_per_lot because QMT daily volume is in lots (shares_per_lot comes
    from VolumeMultiple, default 100).
    """
    wanted = None
    if need_days is not None:
        wanted = set()
        for raw_day in need_days:
            day_text = _daily_bars_day8(raw_day)
            if day_text:
                wanted.add(day_text)
        if not wanted:
            return []
    try:
        lot_shares = float(shares_per_lot)
    except (TypeError, ValueError):
        lot_shares = 100.0
    if not math.isfinite(lot_shares) or lot_shares <= 0.0:
        lot_shares = 100.0
    rows = []
    if isinstance(payload, list):
        for item in payload:
            if not isinstance(item, dict):
                continue
            raw_day = item.get("time", item.get("day"))
            day_text = _daily_bars_day8(raw_day)
            if not day_text:
                continue
            if wanted is not None and day_text not in wanted:
                continue
            vals = []
            for key in ("open", "high", "low", "close", "volume", "amount"):
                vals.append(_to_float(item.get(key), None))
            if any(v is None or not math.isfinite(v) for v in vals):
                continue
            op, hi, lo, cl, vol, amt = vals
            if op <= 0.0 or hi <= 0.0 or lo <= 0.0 or cl <= 0.0:
                continue
            if hi < max(op, cl) - 1e-9 or lo > min(op, cl) + 1e-9 or hi < lo - 1e-9:
                continue
            if vol < 0.0 or amt < 0.0:
                continue
            rows.append({"day": day_text, "open": op, "high": hi, "low": lo,
                         "close": cl, "volume": vol * lot_shares, "amount": amt})
        return rows
    entry = _daily_bars_entry_of(payload, code)
    if entry is None:
        return []
    stamps = _daily_bars_col(entry, "time")
    if not stamps:
        # 2026-12-29 BOX-DAILY-K: index-shaped payloads (DataFrame) hold the
        # bar date in the index instead of a "time" column.
        stamps = _daily_bars_index_times(entry)
    opens = _daily_bars_col(entry, "open")
    highs = _daily_bars_col(entry, "high")
    lows = _daily_bars_col(entry, "low")
    closes = _daily_bars_col(entry, "close")
    vols = _daily_bars_col(entry, "volume")
    amts = _daily_bars_col(entry, "amount")
    n = min(len(stamps), len(opens), len(highs), len(lows), len(closes),
            len(vols), len(amts))
    for idx in range(n):
        day_text = _daily_bars_day8(stamps[idx])
        if not day_text:
            continue
        if wanted is not None and day_text not in wanted:
            continue
        vals = []
        for raw in (opens[idx], highs[idx], lows[idx], closes[idx],
                    vols[idx], amts[idx]):
            vals.append(_to_float(raw, None))
        if any(v is None or not math.isfinite(v) for v in vals):
            continue
        op, hi, lo, cl, vol, amt = vals
        if op <= 0.0 or hi <= 0.0 or lo <= 0.0 or cl <= 0.0:
            continue
        if hi < max(op, cl) - 1e-9 or lo > min(op, cl) + 1e-9 or hi < lo - 1e-9:
            continue
        if vol < 0.0 or amt < 0.0:
            continue
        rows.append({"day": day_text, "open": op, "high": hi, "low": lo,
                     "close": cl, "volume": vol * lot_shares, "amount": amt})
    return rows
def _daily_bars_pack(code, day, batch, rows):
    """Encode normalized daily rows into ASCII DAILY_BARS log lines.
    Up to 16 rows per line; batch token is <YYYYMMDD-n>; seq/total covers
    all chunk lines of one batch. Numbers use _minute_bars_num formatting.
    """
    code = str(code or "").strip().upper()
    day_text = str(day or "")
    batch_text = str(batch if batch is not None else "1")
    if "-" not in batch_text:
        batch_text = "%s-%s" % (day_text, batch_text)
    ordered = sorted(list(rows or []), key=lambda r: str(r.get("day") or ""))
    chunks = []
    for start in range(0, len(ordered), 16):
        chunk = ordered[start:start + 16]
        body = ";".join(
            "%s,%s,%s,%s,%s,%s,%s" % (
                str(row.get("day") or ""),
                _minute_bars_num(row.get("open")),
                _minute_bars_num(row.get("high")),
                _minute_bars_num(row.get("low")),
                _minute_bars_num(row.get("close")),
                _minute_bars_num(row.get("volume")),
                _minute_bars_num(row.get("amount")))
            for row in chunk)
        chunks.append(body)
    if not chunks:
        return []
    total = len(chunks)
    return [
        ("DAILY_BARS v=1 src=qmt code=%s basis=front vol_unit=share "
         "batch=%s seq=%d/%d data=%s") % (
            code, batch_text, idx + 1, total, body)
        for idx, body in enumerate(chunks)
    ]
def _daily_bars_pump(ContextInfo, moment):
    """Low-priority daily-K upload pump (dual-box sharded, pure sandbox, never raises).
    Disabled unless PARAMS['daily_bars_upload_enabled'] is True. Consumes the
    shared daily_bars_need list (basis=front, volume_unit=share), fetches QMT
    1d bars once per selected code per round, emits DAILY_BARS lines only for
    days listed in need, logs DAILY_BARS_FAIL on failure and DAILY_BARS_PUMP
    at the end of each round; cloud baostock backfill fills remaining gaps.
    """
    if PARAMS.get("daily_bars_upload_enabled") is not True:
        return 0
    try:
        need = PARAMS.get("daily_bars_need")
        if not isinstance(need, dict):
            return 0
        if need.get("basis") != "front" or need.get("volume_unit") != "share":
            return 0
        items = need.get("items")
        if not isinstance(items, list) or not items:
            return 0
        today = day_key(moment)
        box_state = _STATE.get("daily_bars_box")
        if not isinstance(box_state, dict) or box_state.get("day") != today:
            box_state = {"day": today, "emitted": {}, "cursor": 0,
                         "last": {}, "attempted": {}}
            _STATE["daily_bars_box"] = box_state
        emitted = box_state.get("emitted")
        if not isinstance(emitted, dict):
            emitted = {}
            box_state["emitted"] = emitted
        attempted = box_state.get("attempted")
        if not isinstance(attempted, dict):
            attempted = {}
            box_state["attempted"] = attempted
        last = box_state.get("last")
        if not isinstance(last, dict):
            last = {}
            box_state["last"] = last
        budget_sec = _to_float(PARAMS.get("daily_bars_pump_budget_sec"), 2.0)
        if budget_sec is None or not math.isfinite(budget_sec) or budget_sec <= 0.0:
            budget_sec = 2.0
        max_items = int(_to_float(PARAMS.get("daily_bars_pump_max_items"), 2.0) or 2)
        if max_items <= 0:
            max_items = 2
        started = _now_ts()
        done = 0
        ok = 0
        fail = 0
        total = len(items)
        slot_raw = _to_float(PARAMS.get("daily_bars_box_slot"), -1.0)
        count_raw = _to_float(PARAMS.get("daily_bars_box_count"), 0.0)
        slot = -1
        count = 0
        if (slot_raw is not None and count_raw is not None
                and math.isfinite(slot_raw) and math.isfinite(count_raw)):
            slot = int(slot_raw)
            count = int(count_raw)
        sharded = count > 0 and 0 <= slot < count
        cursor = int(_to_float(box_state.get("cursor"), 0.0) or 0)
        if total > 0:
            cursor = cursor % total
        scanned = 0
        while scanned < total and done < max_items:
            if _now_ts() - started > budget_sec:
                break
            idx = cursor
            item = items[idx]
            cursor = (cursor + 1) % total
            scanned += 1
            box_state["cursor"] = cursor
            if sharded and idx % count != slot:
                continue
            if not isinstance(item, dict):
                continue
            code = str(item.get("code") or "").strip().upper()
            days = item.get("days")
            if not code or not isinstance(days, list):
                continue
            target_days = []
            seen_days = set()
            for raw_day in days:
                day_text = _daily_bars_day8(raw_day)
                if not day_text or day_text in seen_days:
                    continue
                if day_text > today:
                    continue
                key = "%s|%s" % (day_text, code)
                if key in emitted or key in attempted:
                    continue
                seen_days.add(day_text)
                target_days.append(day_text)
            if not target_days:
                continue
            target_days.sort()
            done += 1
            payload, why = _daily_bars_fetch(
                ContextInfo, code, target_days[0], target_days[-1])
            if why:
                for day_text in target_days:
                    attempted["%s|%s" % (day_text, code)] = 1
                fail += 1
                last[code] = _now_ts()
                _log("DAILY_BARS_FAIL code=%s day=- why=%s" % (code, why))
                continue
            shares_per_lot = 100
            try:
                meta = _board_meta_of(ContextInfo, code, today)
                if isinstance(meta, dict):
                    raw_lot = _to_float(meta.get("shares_per_lot"), 100.0)
                    if raw_lot is not None and math.isfinite(raw_lot) and raw_lot > 0.0:
                        shares_per_lot = int(round(raw_lot))
            except Exception:  # noqa: BLE001
                # Fall back to 100 shares per lot when broker lot metadata is missing or non-positive.
                shares_per_lot = 100
            if shares_per_lot <= 0:
                shares_per_lot = 100
            rows = _daily_bars_rows_from_payload(
                payload, code, target_days, shares_per_lot)
            if not rows:
                for day_text in target_days:
                    attempted["%s|%s" % (day_text, code)] = 1
                fail += 1
                last[code] = _now_ts()
                _log("DAILY_BARS_FAIL code=%s day=- why=empty" % code)
                continue
            # 2026-12-29 BOX-DAILY-K: one receipt line per successful read so
            # the box log proves the client's own local store is being read
            # (the daily K the GUI downloads into datadir/<mkt>/86400).
            _log("DAILY_BARS_READ day=%s code=%s rows=%d" % (
                today, code, len(rows)))
            by_day = {}
            for row in rows:
                by_day[str(row.get("day") or "")] = row
            emit_rows = []
            missing = []
            for day_text in target_days:
                row = by_day.get(day_text)
                if row is not None:
                    emit_rows.append(row)
                else:
                    missing.append(day_text)
            if emit_rows:
                lines = _daily_bars_pack(code, today, 1, emit_rows)
                for line in lines:
                    _log(line)
                for row in emit_rows:
                    emitted["%s|%s" % (row.get("day"), code)] = 1
                ok += 1
            else:
                fail += 1
                for day_text in target_days:
                    attempted["%s|%s" % (day_text, code)] = 1
            for day_text in missing:
                if emit_rows:
                    attempted["%s|%s" % (day_text, code)] = 1
                _log("DAILY_BARS_FAIL code=%s day=%s why=insufficient" % (
                    code, day_text))
            last[code] = _now_ts()
        _STATE["daily_bars_pump_last"] = {
            "day": today, "attempted": done, "ok": ok, "fail": fail,
            "need": total, "at": _now_ts()}
        _log("DAILY_BARS_PUMP day=%s attempted=%d ok=%d fail=%d need=%d slot=%d/%d" % (
            today, done, ok, fail, total, slot if sharded else -1,
            count if sharded else 0))
        return done
    except Exception as exc:  # noqa: BLE001 - upload leg never breaks a round
        _warn_once("daily_bars_pump", "daily_bars pump error: " + repr(exc)[:120])
        return 0
def _hist_bars(ContextInfo, symbol):
    """History bars via every signature this client family has shown, or None.
    Signatures differ per QMT build AND the 2026-11-03 real-machine probe proved
    this build has no usable history at all (`get_market_data_ex` returned an
    empty dict, `get_market_data` NoneType; only `get_full_tick` works). So the
    bridge-proven KEYWORD shape goes first (it was the one probe that returned
    a dict rather than an ArgumentError), the old positional shape second, and
    the caller must survive both failing.
    READ-ONLY CACHE CONTRACT (2026-12-22): memoized per (day, symbol) in
    _STATE['hist_bars_cache'] (cleared on day rollover and when the day-bar
    download leg is kicked). The cached payload is returned as-is; callers only
    read it: _bar_dicts_of builds new lists, _series reads values, _hist_bars
    call sites only use len/truthiness or pass it to those readers. No caller
    mutates the payload, so sharing one object per symbol per day is safe.
    """
    try:
        cache_day = day_key(now_cn())
    except Exception:  # noqa: BLE001
        cache_day = ""
    # P0b READ-ONLY CACHE CONTRACT: per-day memoized history payload cache.
    cache = _STATE.get("hist_bars_cache")
    if not isinstance(cache, dict) or cache.get("day") != cache_day:
        cache = {"day": cache_day, "items": {}}
        _STATE["hist_bars_cache"] = cache
    items = cache.setdefault("items", {})
    if symbol in items:
        return items[symbol]
    getter = getattr(ContextInfo, "get_market_data_ex", None)
    if not callable(getter):
        items[symbol] = None
        return None
    fields = ["close", "volume", "high", "low", "open", "amount"]
    period = PARAMS.get("ma_period", "1d")
    count = int(PARAMS.get("bars_count", 80))
    code = _qmt_code(symbol)
    result = None
    fetched = False
    try:
        result = _rekey_payload(getter(fields, [code], period=period, count=count), symbol)
        fetched = True
    except Exception:
        fetched = False
    if not fetched:
        try:
            result = _rekey_payload(getter(fields, [code], period, "", "", count, True, True), symbol)
        except Exception:
            result = None
    items[symbol] = result
    return result
def _ref_and_volume(ContextInfo, symbol, tick):
    """Reference price (MA of the baked window) and the volume ratio.
    History comes from ContextInfo.get_market_data_ex when the build exposes
    it. When it does not -- the 2026-11-09 live log showed this build rejecting
    every signature -- the reference falls back to the tick's own prev_close
    and the volume ratio to None: the pullback rule then judges against
    yesterday's close instead of inventing a level, and the ratio-only gates
    abstain. No download call happens here -- a blocking download inside
    handlebar is what killed the trading leg for a whole day on 2026-10-29.
    """
    bars = _hist_bars(ContextInfo, symbol)
    series = _series(bars, "close", symbol)
    volumes = _series(bars, "volume", symbol)
    if len(series) >= 2:
        history = series[:-1] if len(series) > int(PARAMS.get("ma_window", 1)) else series
        ref = (sum(history[-int(PARAMS.get("ma_window", 1)):]) /
               float(len(history[-int(PARAMS.get("ma_window", 1)):]))) if history else None
        volume = tick.get("volume")
        ratio = None
        past = volumes[:-1] if len(volumes) > 1 else []
        if volume and past:
            average = sum(past) / float(len(past))
            if average:
                ratio = volume / average
        return ref, ratio
    # History unavailable on this build. PRECALC (2026-11-11 owner decision): when the pre-open baked factor table (params.precalc, gz-side pregen from public
    # daily bars) covers this symbol, use it instead of abstaining -- ma_ref / vol_ma5 are yesterday-anchored counter-side values, so the pullback rule and
    # the volume-ratio gates become computable with tick data alone. A symbol NOT covered by precalc keeps the old honest fallback (ref=prev_close, ratio
    # abstains): we never invent a number. Warn once per PROCESS either way. F2 2026-11-25: the table is keyed by the BARE 6-digit code (pregen writes
    # `precalc[symbol]` from the bare scan list), while every caller here passes `600000.SH` -- so the lookup below silently missed for EVERY symbol and the
    # volume ratio abstained all day (the 11-24 log line was `step0 volume_ratio_unavailable` on 100% of rounds). Try the bare code
    # FIRST, then the exact symbol: accepting both shapes is what makes the earlier strategic-side call sites keep working unchanged.
    precalc = PARAMS.get("precalc") or {}
    pre_row = precalc.get(_bare(symbol)) or precalc.get(symbol) or {}
    prev_close = tick.get("prev_close")
    if pre_row:
        ref = pre_row.get("ma_ref") or prev_close
        volume = tick.get("volume")
        base = pre_row.get("vol_ma5")
        ratio = (volume / base) if (volume and base) else None
        _warn_once("hist_precalc",
                   "no history series from this build: using params.precalc factors")
        return ref, ratio
    _warn_once("hist_unavailable",
               "no history series from this build: no precalc for this symbol, ref=prev_close fallback, volume ratio abstains")
    return prev_close, None
def _rekey_payload(payload, symbol):
    """Re-key a one-symbol market-data payload back to the BARE symbol.
    Reads now ask the client with 'CODE.SZ' (the only shape it resolves, see
    _qmt_code), but every downstream reader looks the payload up by the bare
    code we join on. Without this re-key the series reader falls back to the
    outer dict, finds no columns, and reports "no history" -- the same blindness
    relocated. Returns the payload untouched when the key is already bare.
    """
    if not isinstance(payload, dict):
        return payload
    code = _qmt_code(symbol)
    if code == symbol or code not in payload:
        return payload
    moved = {}
    for key in payload.keys():
        if key == code:
            moved[symbol] = payload.get(key)
        else:
            moved[key] = payload.get(key)
    return moved
def _series(payload, field, symbol):
    """Pull one numeric series out of whatever shape get_market_data_ex returned."""
    if not isinstance(payload, dict):
        return []
    entry = payload.get(symbol, payload)
    if field == "close":
        data = getattr(entry, "close", None)
    elif field == "volume":
        data = getattr(entry, "volume", None)
    elif field == "amount":
        # FLOW-VOL-20261120: the relative-volume leg is denominated in traded AMOUNT (yuan), not share count -- the 11-19 box probe proved the
        # index `volume` column is in LOTS while `amount` is in yuan, so the same-source ratio must read `amount` to stay unit-free.
        data = getattr(entry, "amount", None)
    else:
        return []
    if data is None and isinstance(entry, dict):
        data = entry.get(field)
    try:
        return [_to_float(item, 0.0) for item in list(data)]
    except TypeError:
        return []
# --------------------------------------------------------------------------- FLOW-QUADRANT / FLOW-BLEND (2026-11-20, owner ruling)
# --------------------------------------------------------------------------- Two readings feed (a) the single hard veto this carrier owns below the
# strategy gates and (b) the post-composition amount multiplier: * relative volume (surge / shrink / neutral) -- computed IN-CLIENT from the
#     index daily bars. The 11-20 box probe proved `get_market_data_ex` serves close/volume/amount for 1d/1m/5m, that the index `volume` column is in
#     LOTS while `amount` is in YUAN, and that the same source yields both. The ratio is therefore same-source and must NEVER be rescaled by 100 (x100 is
#     only for cross-source reconciliation against cloud "shares" columns). * money flow (market delta + per-sector delta) -- BAKED by the decision
#     host every 30 minutes, because this QMT build returns all eight money-flow columns as NaN (same probe). A missing / cross-day / older-than-TTL
#     snapshot ABSTAINS: it is never folded into a fabricated zero. Thresholds mirror internal/signalctl/flow_regime.go (rYesSurge=1.2,
# rMa5Surge=1.0, rYesShrink=1.0, rMa5Shrink=0.9, posRelHigh=1.3) and internal/signalctl/flow_blend.go (three equal weights, renormalise on missing
# items, clamp(1+0.20*b, 0.80, 1.20)). Every threshold is read from PARAMS with NO fallback literal: derive_carrier_params.py writes them from the Go constants
# (internal/signalctl/derive_carrier_flow.go), and an absent knob abstains instead of silently re-using a hand-copied number. A second copy is how the box keeps
# trading the old threshold the day someone re-tunes the real one.
_FLOW_INDEX_CODES = ("000001.SH", "000300.SH")
_FLOW_BARS_COUNT = 8           # 6 needed (today + T-1..T-5); two spare rows
_FLOW_MINUTE_SCALE = 240.0     # A-share day = 120 AM + 120 PM trading minutes
def _bar_day(stamp):
    """YYYYMMDD out of a bar timestamp, or None (digit-only discipline).
    Accepts "202611171430", "20261117143000", "2026-11-17 14:30:00" and any
    datetime whose str() keeps the date in the leading digits. A stamp that
    cannot prove its DATE is rejected: treating an unproven last bar as history
    would splice an in-progress day into the baseline (a fabricated ratio), and
    treating it as today would double-count. Abstaining is the only safe branch.
    """
    text = str(stamp)
    for ch in text:
        if not (ch.isdigit() or ch in "-: ."):
            return None
    digits = "".join(ch for ch in text if ch.isdigit())
    if len(digits) < 8:
        return None
    return digits[0:8]
def _index_amount_payload(ContextInfo, code, count):
    """One index's daily bars (close/volume/amount), re-keyed to the bare code.
    Both client signatures are tried, in the same order _hist_bars uses (the
    keyword shape is the one the 2026-11-03 probe saw return a dict instead of
    an ArgumentError). The single returned entry is re-keyed to the BARE code, so
    a client that answers under `000001.SH` and one that answers under `000001`
    are read identically -- otherwise one build would report "no index bars"
    while the data is right there.
    """
    getter = getattr(ContextInfo, "get_market_data_ex", None)
    if not callable(getter):
        return None
    fields = ["close", "volume", "amount"]
    bare = _bare(code)
    try:
        payload = getter(fields, [code], period="1d", count=count)
    except Exception:  # noqa: BLE001 - shape mismatch, try the legacy one
        payload = None
    if not isinstance(payload, dict):
        try:
            payload = getter(fields, [code], "1d", "", "", count, True, True)
        except Exception:  # noqa: BLE001 - this build has no usable history
            return None
    if not isinstance(payload, dict):
        return None
    # Re-key ONLY this one entry, by the exact code we asked for. Deliberately NOT _rekey_payload: that helper derives the suffixed code from the bare
    # one (_qmt_code), and for an INDEX `_qmt_code("000001")` guesses .SZ while the answer came back as 000001.SH -- the re-key would silently miss and
    # report "no index bars" every round.
    if bare != code and code in payload:
        return {bare: payload.get(code)}
    return payload
def _trading_minutes_elapsed(moment):
    """Elapsed A-share trading minutes (240 = 120 AM + 120 PM).
    Byte-for-byte port of internal/combat_agent/intraday_ratio.go
    (tradingMinutesElapsed): pre-open 0, lunch 120, after close 240. The volume
    leg prorates today's cumulative amount by 240/elapsed, so elapsed<=0 must
    abstain (prorating an auction print would inflate the ratio 240x).
    """
    minutes = moment.hour * 60 + moment.minute
    am_start, am_end = 9 * 60 + 30, 11 * 60 + 30
    pm_start, pm_end = 13 * 60, 15 * 60
    if minutes < am_start:
        return 0.0
    if minutes <= am_end:
        return float(minutes - am_start)
    if minutes <= pm_start:
        return 120.0
    if minutes <= pm_end:
        return 120.0 + float(minutes - pm_start)
    return _FLOW_MINUTE_SCALE
def _flow_param(key):
    """One baked flow knob as a float; an absent/garbage key yields None (abstain).
    Deliberately NO default value. Every one of these numbers has exactly one
    home -- the Go constant, re-exported by internal/signalctl/derive_carrier_flow.go
    and written into the parameter file by derive_carrier_params.py. Writing a
    fallback here would be a second copy that keeps trading on the old number the
    day someone re-tunes the real one (the "two books, both look right" defect).
    An absent knob therefore abstains: volume leg -> neutral, quadrant -> Neutral,
    blend -> 1.0. None of those change behaviour, and none of them invent a number.
    """
    value = PARAMS.get(key)
    if value is None:
        return None
    try:
        number = float(value)
    except (TypeError, ValueError):
        return None
    if not math.isfinite(number):
        return None
    return number
def _vol_state_of(r_yest, r_ma5):
    """surge / shrink / neutral from the two relative-volume gates.
    Any unreadable or non-positive ratio -> neutral (never "unknown = surge"),
    exactly like signalctl.VolStateOf. A missing baked knob also yields neutral:
    without a threshold there is no defensible state, and "neutral" is the only
    answer that neither blocks nor amplifies anything.
    """
    if r_yest is None or r_ma5 is None or r_yest <= 0 or r_ma5 <= 0:
        return "neutral"
    r_yes_surge = _flow_param("flow_r_yest_surge")
    r_ma5_surge = _flow_param("flow_r_ma5_surge")
    r_yes_shrink = _flow_param("flow_r_yest_shrink")
    r_ma5_shrink = _flow_param("flow_r_ma5_shrink")  # 0.95 since 2026-11-25 (was 0.9)
    if None in (r_yes_surge, r_ma5_surge, r_yes_shrink, r_ma5_shrink):
        return "neutral"
    if r_yest > r_yes_surge and r_ma5 > r_ma5_surge:
        return "surge"
    if r_yest < r_yes_shrink and r_ma5 < r_ma5_shrink:
        return "shrink"
    return "neutral"
def _finite_pos(value):
    """A strictly positive finite float, or None (abstain).
    NaN must not slip through a `<= 0` test: NaN compares False against every
    bound, so a NaN amount would sail past the history check, poison both
    ratios into NaN, and then `_vol_state_of` would report "neutral" -- i.e. a
    missing reading would masquerade as a REAL flat-volume zero and be counted
    into the blend at full weight. That is the "abstain = neutral" defect this
    carrier exists to avoid, so the check is explicit.
    """
    number = _to_float(value, None)
    if number is None:
        return None
    if not math.isfinite(number) or number <= 0.0:
        return None
    return number
def _vol_ratio_state(ContextInfo, moment):
    """Round-scoped relative-volume reading, or an honest abstain.
    r_yest = prorated today / T-1 and r_ma5 = prorated today / mean(T-1..T-5)
    (VolRatiosIntraday). Today comes from the last daily bar when that bar is
    provably TODAY; otherwise the index tick's cumulative `amount` supplies it
    and every bar is history. Fail-closed: pre-open, fewer than 5 history bars,
    any non-positive amount, or an unprovable bar date -> reason is recorded and
    every delta abstains. The cache is keyed by day+HHMM, so a 1000-name round
    reads the index series once a minute, not once per symbol.
    """
    day = day_key(moment)
    cache_key = "%s|%s" % (day, hhmm_now(moment))
    cached = _STATE.get("vol_ratio_state")
    if isinstance(cached, dict) and cached.get("key") == cache_key:
        return cached
    state = {"key": cache_key, "r_yest": None, "r_ma5": None,
             "vol_state": "neutral", "delta": None, "source": "", "reason": ""}
    elapsed = _trading_minutes_elapsed(moment)
    if elapsed <= 0.0:
        state["reason"] = "vol_premarket"
    else:
        for code in _FLOW_INDEX_CODES:
            payload = _index_amount_payload(ContextInfo, code, _FLOW_BARS_COUNT)
            if not isinstance(payload, dict):
                state["reason"] = "vol_no_bars:%s" % code
                continue
            bare = _bare(code)
            amounts = _series(payload, "amount", bare)
            if len(amounts) < 6:
                state["reason"] = "vol_short_series:%s" % code
                continue
            entry = payload.get(bare, payload)
            times = _bar_times(entry, len(amounts))
            if times is None:
                state["reason"] = "vol_no_timestamps:%s" % code
                continue
            last_day = _bar_day(times[-1])
            if last_day is None:
                state["reason"] = "vol_unparsed_timestamp:%s" % code
                continue
            if last_day == day:
                today_raw = amounts[-1]
                hist_raw = list(reversed(amounts[:-1]))
                source = "%s:bar" % code
            else:
                tick = _tick_of(ContextInfo, code)
                today_raw = tick.get("amount")
                hist_raw = list(reversed(amounts))
                source = "%s:tick" % code
            today_amount = _finite_pos(today_raw)
            if today_amount is None:
                state["reason"] = "vol_no_today_amount:%s" % code
                continue
            if len(hist_raw) < 5:
                state["reason"] = "vol_short_history:%s" % code
                continue
            hist = [_finite_pos(v) for v in hist_raw[:5]]
            if any(v is None for v in hist):
                state["reason"] = "vol_bad_history:%s" % code
                continue
            prorated = today_amount * (_FLOW_MINUTE_SCALE / elapsed)
            r_yest = prorated / hist[0]
            r_ma5 = prorated / (sum(hist) / 5.0)
            state.update({"r_yest": r_yest, "r_ma5": r_ma5,
                          "source": source, "reason": ""})
            state["vol_state"] = _vol_state_of(r_yest, r_ma5)
            if state["vol_state"] == "surge":
                state["delta"] = 1.0
            elif state["vol_state"] == "shrink":
                state["delta"] = -1.0
            else:
                state["delta"] = 0.0
            break
    _STATE["vol_ratio_state"] = state
    return state
def _baked_index_change_pct():
    """Cloud-baked index change (%), only while the baked snapshot is fresh.
    The 2026-11-27 factor wiring audit found params.t_macro.index_change_pct was
    baked on the brain but never read by build_context, so the IndexChange leg
    of fac_177 always abstained on a box round that had no index daily bar yet.
    This is a SECOND source, not a replacement for the in-client reading: the
    cloud snapshot is stale by construction after the bake, so reuse the
    existing t_regime_stale_sec freshness gate (900s) and abstain when older.
    Never fabricate 0: absent means the factor declines honestly.
    """
    macro = PARAMS.get("t_macro") or {}
    value = macro.get("index_change_pct")
    age = macro.get("asof_age_sec")
    if value is None or age is None:
        return None
    try:
        limit = float(PARAMS.get("t_regime_stale_sec", 900))
        if float(age) < 0 or float(age) > limit:
            return None
        return float(value)
    except (TypeError, ValueError):
        return None
def _index_change_pct(ContextInfo, moment):
    """Today's index change (%), computed IN-CLIENT from the index daily bars.
    2026-11-23 BOX-SIZING-MARKET (owner ruling): the sizing chain sat at the 50%
    blind-spot cap all day because `index_change_pct` was never a box reading
    (precalc never baked it). The index daily-bar leg already works in this
    client (the relative-volume leg uses it), so the same two-bar close ratio
    yields a REAL reading -- not a default value. This is the ONE market
    dimension reversed from "absent on purpose": breadth / macro / market_state
    still abstain (no trustworthy in-box source; feeding a constant would be the
    fail-open defect the 11-17 plan warns about).
    Same-source relative value: close[-1]/close[-2]-1 on ONE series, never
    rescaled by 100 (that x100 is only for cross-source share-count recon).
    Fail-closed: fewer than 2 bars, a non-positive close, or a last bar whose
    date is not TODAY -> None. The key then stays absent and the blind-spot cap
    holds at 50% -- never "yesterday's move masquerading as today's". Cached per
    day+HHMM so a 1000-name round reads the index once a minute.
    """
    day = day_key(moment)
    cache_key = "%s|%s" % (day, hhmm_now(moment))
    cached = _STATE.get("index_change_state")
    if isinstance(cached, dict) and cached.get("key") == cache_key:
        return cached.get("value")
    value = None
    reason = ""
    for code in _FLOW_INDEX_CODES:
        payload = _index_amount_payload(ContextInfo, code, 4)
        if not isinstance(payload, dict):
            reason = "index_no_bars:%s" % code
            continue
        bare = _bare(code)
        closes = _series(payload, "close", bare)
        if len(closes) < 2:
            reason = "index_short_series:%s" % code
            continue
        entry = payload.get(bare, payload)
        times = _bar_times(entry, len(closes))
        if times is None:
            reason = "index_no_timestamps:%s" % code
            continue
        if _bar_day(times[-1]) != day:
            reason = "index_last_bar_not_today:%s" % code
            continue
        last = _finite_pos(closes[-1])
        prev = _finite_pos(closes[-2])
        if last is None or prev is None:
            reason = "index_bad_close:%s" % code
            continue
        value = (last / prev - 1.0) * 100.0
        reason = ""
        break
    _STATE["index_change_state"] = {"key": cache_key, "value": value,
                                    "reason": reason}
    return value
def _clamp_delta(value):
    """Any JSON value -> a delta in [-1,1], or None (abstain)."""
    if value is None:
        return None
    try:
        delta = float(value)
    except (TypeError, ValueError):
        return None
    if math.isnan(delta):
        return None
    if delta < -1.0:
        return -1.0
    if delta > 1.0:
        return 1.0
    return delta
def _flow_snapshot_state(moment):
    """Decode the baked money-flow snapshot, or abstain on any staleness.
    Freshness is TWO gates, both required: the snapshot's Beijing day must equal
    today, and its size must be younger than flow_snapshot_ttl_sec (default 45
    min, the publisher re-bakes every 30). A missing key, a cross-day key or an
    expired key leaves every delta None -> the blend renormalises and the hard
    veto cannot fire. Cached by day+HHMM like the volume leg.
    """
    cache_key = "%s|%s" % (day_key(moment), hhmm_now(moment))
    cached = _STATE.get("flow_snapshot_state")
    if isinstance(cached, dict) and cached.get("key") == cache_key:
        return cached
    state = {"key": cache_key, "market_delta": None, "sector_delta": {},
             "market_state": None, "max_pos_pct": None, "source": "", "reason": ""}
    snap = PARAMS.get("flow_snapshot")
    if not isinstance(snap, dict):
        state["reason"] = "flow_snapshot_missing"
    elif str(snap.get("day") or "") != day_key(moment):
        state["reason"] = "flow_snapshot_stale_day"
    else:
        baked_at = _to_float(snap.get("baked_at"), 0.0)
        ttl = _to_float(PARAMS.get("flow_snapshot_ttl_sec"), 0.0) or 0.0
        age = None
        if baked_at > 0:
            age = _now_ts() - baked_at
            if age < 0:
                # The baker lives on the decision host and the reader on the box,
                # so a small NEGATIVE age only means the two clocks disagree by a
                # few seconds. Treating that as "expired" would abstain all day on
                # a skew the day check already guards against; clamp to 0 instead.
                age = 0.0
        if age is None:
            state["reason"] = "flow_snapshot_no_timestamp"
        elif ttl > 0 and age > ttl:
            state["reason"] = "flow_snapshot_expired"
        else:
            state["market_delta"] = _clamp_delta(snap.get("market_delta"))
            raw_sectors = snap.get("sector_delta")
            sectors = {}
            if isinstance(raw_sectors, dict):
                for name, value in raw_sectors.items():
                    delta = _clamp_delta(value)
                    if delta is not None:
                        sectors[str(name)] = delta
            state["sector_delta"] = sectors
            state["market_state"] = snap.get("market_state")
            state["max_pos_pct"] = _to_float(snap.get("max_pos_pct"), None)
            state["source"] = str(snap.get("source") or "")
    _STATE["flow_snapshot_state"] = state
    return state
def _sector_delta_for(symbol, snap):
    """Per-stock sector delta through the baked `sector_map` (absent map -> None).
    WHY A DEDICATED MAP, NOT `industry_map` (2026-11-20 live finding): the baked
    `industry_map` holds the CSRC industry taxonomy (values like
    "C39 computer/communication/electronics manufacturing", 79 distinct values,
    from baostock / stocks.industry), while `sector_delta`'s keys are EastMoney
    BOARD names straight out of `clist` f14. The two taxonomies have an EMPTY
    intersection, so joining through `industry_map` would look wired and match
    nothing -- a silent 0% leg, which is this repo's most expensive shape.
    (`industry_map` keeps its real job: the concentration buckets.)
    So the join key is a separate, purpose-built `sector_map` (code -> EM board
    name), produced daily on the decision host by
    `scripts/pregen_sector_map_gz.py` (industry boards first, then concepts)
    and baked into params by the hot-reload chain. When today's map is absent
    or stale this leg ABSTAINS (None) and the blend renormalises onto market +
    volume; the hourly readout prints the hit/miss tally so "0%" is visible
    instead of inferred.
    """
    table = snap.get("sector_delta") or {}
    if not table:
        return None
    maps = PARAMS.get("sector_map") or {}
    if not maps:
        return None
    industry = maps.get(symbol)
    if not industry:
        industry = maps.get(_qmt_code(symbol))
    if not industry:
        industry = maps.get(_bare(symbol))
    if not industry:
        return None
    return _clamp_delta(table.get(str(industry)))
def _sector_of(symbol):
    """Code -> the baked board name that is the join key of `sector_state`.
    SECTOR-FACTOR 2026-12-08: the quadrant table is baked as `sector_state`
    (board name -> offense/overheat/latent/retreat). GAP-B 2026-12-09: its join
    key must come from the SAME source that produced `sector_state`'s keys, so
    the cloud now bakes `sector_state_map` (code -> board) out of
    `sector_members`, exactly like the table itself. `sector_map` is still tried
    as a second leg for older artifacts (and for the EastMoney-producer state,
    where both maps carry the same board names). Deliberately NOT `industry_map`
    (CSRC taxonomy, empty intersection; see _sector_delta_for).
    Three lookups per map in the same order as the flow leg, because the baked
    pool mixes dotted and bare codes (the 2026-11-18 probe receipt). Nothing
    found -> None: the factor abstains rather than guessing a quadrant.
    """
    for key in ("sector_state_map", "sector_map"):
        maps = PARAMS.get(key) or {}
        if not maps:
            continue
        industry = maps.get(symbol)
        if not industry:
            industry = maps.get(_qmt_code(symbol))
        if not industry:
            industry = maps.get(_bare(symbol))
        if industry:
            return str(industry)
    return None
def _bump_sector_tally(hit):
    """Count one per-stock sector lookup into the HOURLY tally (diagnostics only).
    Deliberately hour-scoped and accumulated across rounds: the readout line is
    printed at the top of a round, before any sizing (and therefore before any
    lookup), so a per-round counter would ALWAYS print 0/0 -- a fake reading that
    looks like "the leg is dead" every single hour. The tally is reset by the
    readout itself, so one line = "this hour, N of M names matched".
    """
    moment = _STATE.get("round_moment")
    key = "" if moment is None else "%s_%d" % (day_key(moment), moment.hour)
    tally = _STATE.get("flow_tally")
    if not isinstance(tally, dict) or tally.get("hour") != key:
        tally = {"hour": key, "hit": 0, "miss": 0}
        _STATE["flow_tally"] = tally
    field = "hit" if hit else "miss"
    tally[field] = int(tally.get(field) or 0) + 1
def _book_market_value(positions):
    """Held market value from the counter rows (0 when nothing is readable)."""
    total = 0.0
    for _symbol, row in (positions or {}).items():
        if not isinstance(row, dict):
            continue
        qty = _to_float(row.get("qty"), 0.0)
        if qty <= 0.0:
            continue
        value = _to_float(row.get("market_value"), 0.0)
        if value <= 0.0:
            value = qty * _to_float(row.get("cost"), 0.0)
        if value > 0.0:
            total += value
    return total
def _quadrant_state(vol, snap, held, total):
    """Four-quadrant decision (signalctl.DecideQuadrant) + the ONE hard gate.
    owner ruling 2026-11-19/20: EVERY quadrant except "forbidden bottom-fishing"
    lands in the amount blend, never in a hard gate. So `block` is TRUE only for
    bear + surge + high posRel (posRel>=flow_posrel_high on the relative target
    tier, never an absolute 70%). range / unknown state / unknown target ->
    Neutral. The bull cases are still COMPUTED and reported (reduce / no-add)
    so the readout shows why the blend moved, but they do not veto.
    """
    state = {"decision": "neutral", "reason": "neutral", "pos_rel": 0.0,
             "vol_state": vol.get("vol_state") or "neutral", "block": False}
    market_state = snap.get("market_state")
    target = snap.get("max_pos_pct")
    total_pct = None
    if total is not None and total > 0 and held is not None:
        total_pct = held / total
    if total_pct is not None and target is not None and target > 0:
        state["pos_rel"] = total_pct / target
    else:
        state["pos_rel"] = 0.0
    if market_state not in ("bull", "bear"):
        state["reason"] = "regime_not_quadrant"
        return state
    high = _flow_param("flow_posrel_high")
    if high is None:
        # No baked threshold = no defensible "high tier" answer. Neutral, and the
        # reason names the missing knob instead of silently using 1.3.
        state["reason"] = "flow_knob_missing"
        return state
    if state["pos_rel"] < high:
        state["reason"] = "pos_not_high"
        return state
    vol_state = state["vol_state"]
    if market_state == "bear" and vol_state == "surge":
        state["decision"] = "block_buy"
        state["reason"] = "bear_surge_high_nobottom"
        state["block"] = True
    elif market_state == "bull" and vol_state == "surge":
        state["decision"] = "reduce"
        state["reason"] = "bull_surge_high_reduce"
    elif market_state == "bull" and vol_state == "shrink":
        state["decision"] = "block_buy"
        state["reason"] = "bull_shrink_high_noadd"
    return state
def _flow_round_prepare(ContextInfo, positions, total, moment):
    """Compute the round-scoped flow readings ONCE (volume, snapshot, quadrant).
    Called from run_round before any signal is judged; sizing_cap and the buy
    gate read the cached result so a 1000-name round pays for one index read and
    one snapshot decode.
    NEVER RAISES, on purpose. This leg talks to the client (get_market_data_ex /
    get_full_tick), and a readout leg that can abort the round is exactly how
    2026-11-19 lost a whole day: a NameError inside a cash *probe* aborted every
    round at the first buy candidate and took the sell legs with it. A broken
    flow reading must therefore degrade to "abstain", never to "no trading".
    """
    vol = {"vol_state": "neutral", "delta": None, "r_yest": None, "r_ma5": None,
           "source": "", "reason": "flow_not_prepared"}
    if ContextInfo is not None and moment is not None:
        try:
            vol = _vol_ratio_state(ContextInfo, moment)
        except Exception as exc:  # noqa: BLE001 - a readout must never stop the round
            _warn_once("flow_vol", "vol ratio raised: %s" % repr(exc)[:120])
            vol = {"vol_state": "neutral", "delta": None, "r_yest": None, "r_ma5": None,
                   "source": "", "reason": "vol_read_failed"}
    snap = {"sector_delta": {}}
    quadrant = {"decision": "neutral", "reason": "flow_not_prepared",
                "pos_rel": 0.0, "vol_state": "neutral", "block": False}
    try:
        snap = _flow_snapshot_state(moment) if moment is not None else {"sector_delta": {}}
        held = _book_market_value(positions)
        quadrant = _quadrant_state(vol, snap, held, total)
    except Exception as exc:  # noqa: BLE001 - same reason as above
        _warn_once("flow_snap", "flow snapshot/quadrant raised: %s" % repr(exc)[:120])
        held = 0.0
    _STATE["round_flow"] = {
        "moment_key": ("%s|%s" % (day_key(moment), hhmm_now(moment))) if moment is not None else "",
        "vol": vol, "snap": snap, "quadrant": quadrant,
        "held": held, "total": total,
    }
    return _STATE["round_flow"]
def _side_round_prepare(moment):
    """Decode the cloud side-policy snapshot once per round; never reads external data."""
    try:
        st = side_policy_state(PARAMS, {"day": day_key(moment), "now_ts": _now_ts()})
    except Exception as exc:
        _warn_once("side_policy_decode", "side policy decode raised: %s" % repr(exc)[:120])
        st = _side_fail_closed("side_policy_decode_failed")
    _STATE["side_policy_last"] = st
    return st
def _flow_blend_for(symbol, moment):
    """Post-composition amount multiplier in [0.80,1.20]; 1.0 = zero change.
    b = mean(available deltas among market / sector / volume), blend =
    clamp(1 + 0.20*b, 0.80, 1.20). Missing items are DROPPED (renormalise), a
    real zero is KEPT -- 0 means "flat volume" and skipping it would silently
    give the remaining legs a bigger weight. All three missing -> 1.0, and
    flow_blend_pct=0 is the operator's escape hatch (blend becomes exactly 1.0)
    -- there is deliberately no second on/off switch that could disagree with it.
    """
    round_flow = _STATE.get("round_flow") or {}
    key = ""
    if moment is not None:
        key = "%s|%s" % (day_key(moment), hhmm_now(moment))
    if round_flow.get("moment_key") != key:
        round_flow = {}
    snap = round_flow.get("snap")
    if not isinstance(snap, dict):
        snap = _flow_snapshot_state(moment) if moment is not None else {"sector_delta": {}}
    vol = round_flow.get("vol")
    if not isinstance(vol, dict):
        vol = {}
    parts = []
    market = snap.get("market_delta")
    if market is not None:
        parts.append(float(market))
    sector = _sector_delta_for(symbol, snap)
    if sector is not None:
        parts.append(float(sector))
        _bump_sector_tally(True)
    elif snap.get("sector_delta"):
        # Only a real miss (table present, this name unmatched) is counted; an
        # empty table means "no sector flow today", which is a different fact.
        _bump_sector_tally(False)
    surge = vol.get("delta")
    if surge is not None:
        parts.append(float(surge))
    if not parts:
        return 1.0
    total = sum(parts) / float(len(parts))
    pct = _flow_param("flow_blend_pct")
    lo = _flow_param("flow_blend_lo")
    hi = _flow_param("flow_blend_hi")
    if pct is None or lo is None or hi is None:
        # No baked amplitude := no multiplier. 1.0 is the "zero behaviour change" answer, and it is NOT a fabricated reading: the blend simply does not run.
        return 1.0
    blend = 1.0 + pct * total
    if blend < lo:
        blend = lo
    if blend > hi:
        blend = hi
    return blend
def _flow_readout():
    """One ASCII line naming both legs and the quadrant verdict (hourly).
    Bounded on purpose: a per-round line would train the operator to ignore it.
    An abstaining leg prints its reason, so "no flow today" is distinguishable
    from "flow says neutral".
    """
    round_flow = _STATE.get("round_flow") or {}
    vol = round_flow.get("vol") or {}
    snap = round_flow.get("snap") or {}
    quadrant = round_flow.get("quadrant") or {}
    # sector_hit/miss makes the per-stock sector join VISIBLE: a wired-but-never- matching leg prints 0/N every hour instead of quietly abstaining forever.
    # The tally is the PREVIOUS hour's (this line is emitted before any lookup in this round); it is reset here so the next line reports one hour only.
    tally = _STATE.get("flow_tally") or {}
    hit = int(tally.get("hit") or 0)
    miss = int(tally.get("miss") or 0)
    _STATE["flow_tally"] = {"hour": "", "hit": 0, "miss": 0}
    side = _STATE.get("side_policy_last") or {}
    _log("flow vol_state=%s r_yest=%s r_ma5=%s src=%s reason=%s market_delta=%s sectors=%d "
         "sector_hit=%d/%d state=%s pos_rel=%.3f decision=%s qwhy=%s "
         "side mode=%s level=%s slope=%s gap=%s tgt=%s left=%s right=%s new=%s add=%s latch=%s "
         "ramp=%s ramp_src=%s pmrel=%s mdelta=%s dsrc=%s bear_why=%s early_block=%s" % (
             vol.get("vol_state") or "neutral",
             "na" if vol.get("r_yest") is None else "%.4f" % float(vol.get("r_yest")),
             "na" if vol.get("r_ma5") is None else "%.4f" % float(vol.get("r_ma5")),
             vol.get("source") or "-", vol.get("reason") or "-",
             "na" if snap.get("market_delta") is None else "%.4f" % float(snap.get("market_delta")),
             len(snap.get("sector_delta") or {}),
             hit,
             hit + miss,
             snap.get("market_state") or "-",
             float(quadrant.get("pos_rel") or 0.0),
             quadrant.get("decision") or "neutral",
             quadrant.get("reason") or "-",
             side.get("mode") or "legacy",
             side.get("level") if side.get("level") is not None else "na",
             "na" if side.get("slope_delta") is None else "%.4f" % float(side.get("slope_delta")),
             "na" if side.get("gap_pct") is None else "%.4f" % float(side.get("gap_pct")),
             "na" if side.get("target_multiplier") is None else "%.3f" % float(side.get("target_multiplier")),
             "na" if side.get("left_weight") is None else "%.3f" % float(side.get("left_weight")),
             "na" if side.get("right_weight") is None else "%.3f" % float(side.get("right_weight")),
             side.get("allow_new") if side.get("allow_new") is not None else "na",
             side.get("allow_add") if side.get("allow_add") is not None else "na",
             side.get("latch_active") if side.get("latch_active") is not None else "na",
             # D7: the cell that released today's target (ramp_off when D7 is off).
             "na" if side.get("mode") not in ("bull", "bear") else
             "%.2f" % side_time_ramp(PARAMS, side, _hhmm_now(), _now_ts()),
             # SIDE-PM-GATE 2026-11-26: which cell produced that ramp. "waiting for data" (ramp_bear_am_pm_pending) and "bad signal" (ramp_bear_am with a
             # latch) need different fixes; one number cannot tell them apart.
             "na" if side.get("mode") not in ("bull", "bear") else
             side_time_ramp_src(PARAMS, side, _hhmm_now(), _now_ts()),
             # 1 only when the 13:00 tier was confirmed by data (not by the clock).
             1 if side.get("pm_release") else 0,
             # SIDE-FLOW-PROXY 2026-11-26: the sample the side policy actually used. A zero is a LEGAL neutral reading, so the source cell below is what
             # says whether a reading existed at all.
             "na" if side.get("market_delta") is None else "%.4f" % float(side.get("market_delta")),
             side.get("delta_source") or "-",
             # SIDE-BEAR-DIAG 2026-12-04: why the side policy is bear / where the early release got stuck. Pure readout -- "" means "not bear" / "not blocked".
             side.get("bear_why") or "-",
             side.get("early_block") or "-"))
def _spent_buy_amount(orders, buy_prefixes, day):
    """Today's committed buy money = counter truth + session journal, never both.
    BUDGET-RELEASE (owner reports 2026-11-19, two halves):
      * "pending orders occupy the budget" -- the unfilled remainder of a WORKING
        buy is committed money, so a second signal cannot spend it again;
      * "after a manual cancel the budget must come back" -- a terminal row
        (filled / cancelled / rejected) contributes only what it actually
        traded, so the cancel releases its remainder on the very next round.
    The counter ORDER table is seconds late, so the session journal covers the
    symbols it has not shown yet. Counting both would charge one intent twice;
    counting neither would under-charge the round that just sent it. Before
    2026-11-19 this function looked up the CURRENT symbol only, which is how a
    cancelled order's amount stayed charged to that name for the whole day.
    Side comes from the counter row (`_order_side`); the baked prefix list is
    only a fallback for builds that do not expose the side field. An unproven
    side is treated as a BUY: over-reserving only refuses buys, while
    under-reserving is the overshoot this exists to stop.
    """
    spent = 0.0
    seen_symbols = set()
    for row in orders or []:
        sym = _bare(row.get("symbol"))
        if sym:
            seen_symbols.add(sym)
        side = str(row.get("side") or "")
        if side and side != "buy":
            continue
        short = str(row.get("short_code") or "")
        if not side and not any(short.startswith(prefix) for prefix in buy_prefixes):
            continue
        price = float(row.get("price") or 0.0)
        spent += float(row.get("traded") or 0.0) * price
        if row.get("terminal") is False:
            remain = float(row.get("qty") or 0.0) - float(row.get("traded") or 0.0)
            if remain > 0.0:
                spent += remain * price
    for entry, amount in list((_STATE.get("buy_amounts") or {}).items()):
        if entry[0] != day or _bare(entry[1]) in seen_symbols:
            continue
        spent += float(amount or 0.0)
    return spent
def _build_context_prepare(ContextInfo, symbol, moment, orders, positions):
    """Gather per-symbol readings for build_context (same globals/order)."""
    tick = _tick_of(ContextInfo, symbol)
    ref, ratio = _ref_and_volume(ContextInfo, symbol, tick)
    day = day_key(moment)
    held = (positions or {}).get(symbol) or {}
    # Daily spend = what OUR buy intents actually traded on the counter, never an in-memory tally. Which short codes count as "buy" comes from the baked
    # PARAMS (buy_signals x signal_codes), so adding a buy rule is a re-bake,
    # not an edit here.
    codes = PARAMS.get("signal_codes") or {}
    buy_prefixes = set()
    for name in (PARAMS.get("buy_signals") or []):
        code = codes.get(name)
        if code:
            buy_prefixes.add(str(code))
    spent = _spent_buy_amount(orders, buy_prefixes, day)
    # 2026-11-11 owner: bars come FROM QMT (download_history_data2 + get_market_data_ex)
    # so the ported form/ladder/factor tactics finally have their day-series inputs.
    # Derived features mirror the Go adapters (ma/vol windows over the last bars,
    # today's tick volume vs the 5-day average). precalc passthrough covers ONLY
    # what QMT cannot provide (valuation/turnover/fin/flow/news=D1/concept heat).
    # PRECALC-SERIES (2026-11-16 owner): when the client's own history is short
    # of the factor windows, the pregen sequence replaces it WHOLE (never
    # spliced -- different adjustment bases must not meet at a seam) and one
    # synthetic today-bar from the live tick is appended. A symbol with NEITHER
    # source keeps the honest abstain. section HIGH-CHURN-FIX 2026-12-03: the newest daily bar is TODAY'S IN-PROGRESS bar
    # while the market is open, so its high/low cover a partial session and its "upper shadow" is not a close shape. Record whether the tail is today (True
    # / False / None=unreadable) so rules_form._f_derived can skip it.
    hist_payload = _hist_bars(ContextInfo, symbol)
    bars = _bar_dicts_of(hist_payload, symbol)
    if len(bars) < 20:
        bars = _precalc_bars(symbol, tick)
        # _precalc_bars appends a synthetic today-bar only when the tick carries last_price (see its docstring); that is the only case it is incomplete.
        last_bar_is_today = bool(bars) and bool(tick and tick.get("last_price"))
    else:
        hist_entry = None
        if isinstance(hist_payload, dict):
            hist_entry = hist_payload.get(symbol, hist_payload)
        last_bar_is_today = _last_bar_is_today_of(hist_entry, len(bars), day)
    # FIVE-STRATEGIES 2026-12-16: closed-bars window for pattern rules (today's in-progress bar is dropped when last_bar_is_today is True; shape rules read
    # ctx["bars_closed"], price rules keep reading ctx["bars"]).
    bars_closed = list(bars[:-1]) if (bars and last_bar_is_today) else list(bars)
    closes = [b["close"] for b in bars if b.get("close")]
    vols = [b["volume"] for b in bars if b.get("volume")]
    ma5 = _mean_tail(closes, 5)
    ma20 = _mean_tail(closes, 20)
    vol5 = _mean_tail(vols, 5)
    tick_volume = tick.get("volume")
    today_vol_vs_5d = (tick_volume / vol5) if (tick_volume and vol5) else None
    _STATE.setdefault("bars_cov", {})[symbol] = 1 if bars else 0
    pre = (PARAMS.get("precalc") or {}).get(symbol) or {}
    # DRAGON-UPSTOP-FIX 2026-12-17: resolve today's authoritative board prices and display name ONCE per symbol for the whole pool (not just held names).
    # First round of a new day calls get_instrument_detail about once per pooled symbol (~1000); the cache (including negative results) makes the 5s poll
    # reuse them, and rules_form/rules_t both consume up_stop/down_stop/name.
    up_stop, down_stop, name = _resolve_board_limits(ContextInfo, symbol, day, pre)
    # P2 2026-11-27: vwap_dev -- today's price versus the session VWAP, in
    # PERCENT. The baked band is in percent too (-3.0 == 3% below VWAP), so the
    # unit must not drift to a ratio. A missing or suspect VWAP (the same
    # _vwap_of the buy-price gate uses) leaves it None: the scalar proxy then
    # declines, which is the honest answer -- never a fabricated 0.
    _vwap_now, _vwap_note = _vwap_of(tick)
    vwap_dev = None
    if _vwap_now and _vwap_now > 0.0 and tick.get("last_price"):
        vwap_dev = (float(tick.get("last_price")) / float(_vwap_now) - 1.0) * 100.0
    # AFTERNOON-RESEAL (2026-11-17): compute the protective reading in-client
    # for HELD names only (leader_decay fires on positions). Failed reads stay
    # None -> the sell is skipped (owner ruling: never infer "not resealed"
    # from missing minute data). Non-held names keep the baked passthrough.
    reseal = pre.get("afternoon_reseal")
    # TP-LADDER 2026-11-24: the plan, the peak and the dragon board reading are
    # held-name work only (a handful of positions, never the 1000-name pool).
    # ONE minute-bar read now serves both protective legs (afternoon reseal and
    # the TP peak) and one instrument read serves both limit-up checks -- the
    # old code did one full read per leg per name per round.
    tp_plan = _tp_plan_of(day, symbol)
    tp_peak = None
    tp_dragon_open = None
    tp_stage = 0
    if held.get("qty"):
        tp_bars = _minute_bars_payload(ContextInfo, symbol,
                                       PARAMS.get("bars_count", 80))
        if reseal is None:
            reseal = _afternoon_reseal_from(tp_bars, symbol, up_stop,
                                            PARAMS.get("ld_seal_tolerance", 0.995))
        tp_peak = _tp_peak_of(tp_bars, symbol, tp_plan)
        tp_stage = _tp_stage_of(day, symbol, tp_plan, orders)
        if isinstance(tp_plan, dict) and tp_plan.get("strategy") == "dragon":
            tp_dragon_open = _tp_open_no_reseal_from(
                tp_bars, symbol, up_stop,
                PARAMS.get("tp_dragon_open_no_reseal_sec"), moment)
        # TP-LADDER readout (plan section 6.2.9): every held name lands in
        # exactly one of known/unknown, and the states that decide an exit get
        # their own bucket so tomorrow's line answers "why did nothing sell".
        if tp_plan:
            _tp_tally_bucket("known").add(symbol)
        else:
            _tp_tally_bucket("unknown").add(symbol)
        if tp_stage >= int(PARAMS.get("tp_stage_half") or 0):
            _tp_tally_bucket("stage1").add(symbol)
        if tp_dragon_open:
            _tp_tally_bucket("dragon_open").add(symbol)
        baked_peak = tp_plan.get("peak") if isinstance(tp_plan, dict) else None
        try:
            if tp_peak is not None and baked_peak is not None and float(tp_peak) > float(baked_peak):
                _tp_tally_bucket("peak_raised").add(symbol)
        except (TypeError, ValueError):
            pass
    return {
        "tick": tick, "day": day, "held": held, "spent": spent,
        "ctx_bars": bars, "ctx_bars_closed": bars_closed,
        "last_bar_is_today": last_bar_is_today,
        "ma5": ma5, "ma20": ma20, "today_vol_vs_5d": today_vol_vs_5d,
        "pre": pre, "up_stop": up_stop, "down_stop": down_stop, "name": name,
        "reseal": reseal, "tp_plan": tp_plan, "tp_peak": tp_peak,
        "tp_stage": tp_stage, "tp_dragon_open": tp_dragon_open,
        "ref": ref, "ratio": ratio,
    }
def build_context(ContextInfo, symbol, moment, orders, positions, cash):
    """Assemble the flat decision context for one symbol (counter truth only)."""
    _p = _build_context_prepare(ContextInfo, symbol, moment, orders, positions)
    tick = _p["tick"]
    day = _p["day"]
    held = _p["held"]
    spent = _p["spent"]
    bars = _p["ctx_bars"]
    bars_closed = _p["ctx_bars_closed"]
    last_bar_is_today = _p["last_bar_is_today"]
    ma5 = _p["ma5"]
    ma20 = _p["ma20"]
    today_vol_vs_5d = _p["today_vol_vs_5d"]
    pre = _p["pre"]
    up_stop = _p["up_stop"]
    down_stop = _p["down_stop"]
    name = _p["name"]
    reseal = _p["reseal"]
    tp_plan = _p["tp_plan"]
    tp_peak = _p["tp_peak"]
    tp_stage = _p["tp_stage"]
    tp_dragon_open = _p["tp_dragon_open"]
    ref = _p["ref"]
    ratio = _p["ratio"]
    _vwap_now, _vwap_note = _vwap_of(tick)
    vwap_dev = None
    if _vwap_now and _vwap_now > 0.0 and tick.get("last_price"):
        vwap_dev = (float(tick.get("last_price")) / float(_vwap_now) - 1.0) * 100.0
    _pcost, _psrc = _protective_cost_of(symbol, day, held, tp_plan)
    if (_to_float(held.get("qty"), 0.0) or 0.0) > 0.0:
        _protective_cost_log(day, symbol, held, _pcost, _psrc)
    return {
        "symbol": symbol,
        "day": day,
        "now_ts": _now_ts(),
        "weekday": moment.weekday(),
        "closed_days": set(PARAMS.get("closed_days") or []),
        "hhmm": hhmm_now(moment),
        "trading_day": rule_is_trading_day(PARAMS, {
            "weekday": moment.weekday(), "day": day,
            "closed_days": set(PARAMS.get("closed_days") or [])}),
        "last_price": tick.get("last_price"),
        "prev_close": tick.get("prev_close"),
        "volume": tick.get("volume"),
        "amount": tick.get("amount"),
        # PORT-SELL-GUARD 2026-12-01: the day's three prices, straight from the
        "day_open": tick.get("open"),
        "day_high": tick.get("high"),
        "day_low": tick.get("low"),
        "ask1": tick.get("ask1"),
        "bid1": tick.get("bid1"),
        "bid_vol": tick.get("bid_vol"),
        "ask_vol": tick.get("ask_vol"),
        "time": tick.get("time"),
        "ref_price": ref if ref is not None else tick.get("prev_close"),
        "volume_ratio": ratio,
        "position_qty": held.get("qty"),
        # SELL-BASIS-FREEZE 2026-11-23: the ladder measures against the frozen
        "position_cost": _basis_of(symbol, day, held.get("cost"), held.get("qty")),
        "position_cost_raw": held.get("cost"),
        # PROTECTIVE-WATERLINE 2026-12-29: episode/replay frozen cost for protective legs.
        "protective_cost": _pcost,
        "protective_cost_src": _psrc,
        # TP-LADDER 2026-11-24: the baked per-position plan and what the box
        "tp_known": isinstance(tp_plan, dict),
        "tp_pct": (tp_plan or {}).get("tp_pct") if isinstance(tp_plan, dict) else None,
        "tp_peak": tp_peak,
        "tp_stage": tp_stage,
        "tp_manual": bool((tp_plan or {}).get("manual")) if isinstance(tp_plan, dict) else False,
        # [IDLE-EXIT / SEESAW-CORRECT-HOLD-ONLY] Manual lock from account-level
        # position_flags baked by cloud; unknown is never folded into False.
        "tp_manual_lock": bool((tp_plan or {}).get("manual_lock")) if isinstance(tp_plan, dict) else False,
        "tp_manual_lock_known": ((tp_plan or {}).get("manual_lock_known")
                                 if isinstance(tp_plan, dict) else None),
        "idle_hold_sessions": ((tp_plan or {}).get("idle_hold_sessions")
                               if isinstance(tp_plan, dict) else None),
        "idle_calendar_complete": ((tp_plan or {}).get("idle_calendar_complete")
                                   if isinstance(tp_plan, dict) else None),
        "idle_exit_episode": ((tp_plan or {}).get("idle_exit_episode")
                              if isinstance(tp_plan, dict) else None),
        # SELL-EXIT-20261208: position health and pool readings (cloud precomputed,
        "sector": ((tp_plan or {}).get("trend") or {}).get("sector"),
        # SECTOR-FACTOR 2026-12-08: a held name has a cloud-baked position trend;
        "sector_state": (((tp_plan or {}).get("trend") or {}).get("sector_state")
                         or (PARAMS.get("sector_state") or {}).get(_sector_of(symbol) or "")),
        "pool": ((tp_plan or {}).get("trend") or {}).get("pool"),
        "pool_action": ((tp_plan or {}).get("trend") or {}).get("pool_action"),
        # STOP-LOSS-RISK-ADAPTIVE 2026-12-17: read-only pass-through for stress
        "trend_stock": ((tp_plan or {}).get("trend") or {}).get("trend_stock"),
        "tp_open_date": (tp_plan or {}).get("open_date"),
        "tp_dragon_open_no_reseal": tp_dragon_open,
        # D2 2026-11-25: the baked open price of the CURRENT accumulation segment.
        "tp_open_price": (tp_plan or {}).get("open_price") if isinstance(tp_plan, dict) else None,
        # HUANGTAI-TP-AUDIT-20261207 (owner ruling #2): the replayed weighted
        "tp_plan_cost": (tp_plan or {}).get("cost") if isinstance(tp_plan, dict) else None,
        "can_use_qty": held.get("can_use"),
        "available_cash": cash,
        "daily_buy_total": spent,
        "ops_last_minute": _ops_budget_used(),
        "bars": bars,
        "bars_closed": bars_closed,
        "idle_dated_bars": _idle_dated_bars(symbol),
        # section HIGH-CHURN-FIX 2026-12-03: True = tail bar is today in-progress bar;
        "last_bar_is_today": last_bar_is_today,
        "ma5": ma5,
        "ma20": ma20,
        "today_vol_vs_5d": today_vol_vs_5d,
        "valuation_series": pre.get("valuation_series"),
        "turnover_series": pre.get("turnover_series"),
        "total_share_series": pre.get("total_share_series"),
        "fin_pit": pre.get("fin_pit"),
        # FUYAO-SANDBOX 2026-12-25: baked news / limit-stats / hotlist inputs.
        "fuyao_news_count": pre.get("fuyao_news_count"),
        "fuyao_news_neg": pre.get("fuyao_news_neg"),
        "fuyao_news_notice": pre.get("fuyao_news_notice"),
        "fuyao_news_day": pre.get("fuyao_news_day"),
        "fuyao_seal_rate_history": pre.get("fuyao_seal_rate_history"),
        "fuyao_promo_two_history": pre.get("fuyao_promo_two_history"),
        "fuyao_promo_three_history": pre.get("fuyao_promo_three_history"),
        "fuyao_seal_rate_day": pre.get("fuyao_seal_rate_day"),
        "fuyao_seal_rate_now": pre.get("fuyao_seal_rate_now"),
        "fuyao_hot_rank": pre.get("fuyao_hot_rank"),
        "fuyao_hot_rank_chg": pre.get("fuyao_hot_rank_chg"),
        "fuyao_hot_rank_day": pre.get("fuyao_hot_rank_day"),
        # REPLAY-INPUTS 2026-11-28 (owner ruling Q3): the flow keys are SPLIT by
        "flow_today_pct": pre.get("flow_today_pct"),
        "flow_5d_pct": pre.get("flow_5d_pct"),
        "flow_cap_today_pct": pre.get("flow_cap_today_pct"),
        "flow_cap_5d_pct": pre.get("flow_cap_5d_pct"),
        # SIZING-FLOW-ALIAS 2026-11-20: rules_sizing.SIZING_CTX_KEYS declares
        "flow_ratio_today": pre.get("flow_today_pct"),
        "flow_ratio_5d": pre.get("flow_5d_pct"),
        # P3 2026-11-27: board-level net-inflow z-score (cloud bake). A DIFFERENT
        "flow_resid": pre.get("flow_resid"),
        # P3 2026-11-27: 21-session turnover log-sum and the 252-day cumulative
        "stom_21": pre.get("stom_21"),
        "cmra": pre.get("cmra"),
        # P3 2026-11-27: last six DISCLOSED ROE prints (oldest-last). The pregen
        "fin_series": pre.get("fin_series"),
        # C1 (2026-11-17): good_news_fade reads ctx["news_event"] as a DICT
        "news_event": _news_event_obj(pre),
        # NEWS-EVENT-LINEAR (owner 2026-11-20): the factor family needs the SIGNED D1 score as
        "news_event_score": pre.get("news_event"),
        # NSHAPE-EVENT-QUANT 2026-12-24 P0: four-state D1 protocol (additive only;
        # legacy keys above keep their exact semantics for old consumers).
        "news_event_state": pre.get("news_event_state"),
        "news_event_day": pre.get("news_event_day"),
        "concept_heat": pre.get("concept_heat"),
        # LIMIT-BOARD (2026-11-16 owner): lu_board3/lu_board scalar proxies read
        "limit_board_count": pre.get("limit_board_count"),
        # C1-LEADER 2026-11-17: leader_decay/leader_decay_v2 and the emotion/limit-up
        "is_leader": pre.get("is_leader"),
        "ladder_height": pre.get("ladder_height"),
        # F1 fix 2026-11-27: pregen already bakes ladder_height_history (see the
        "ladder_height_history": pre.get("ladder_height_history"),
        # CONSEC-BOARDS 2026-11-17: leader_decay_v2's OTHER protective reading --
        "consec_boards": pre.get("consec_boards"),
        "afternoon_reseal": reseal,
        # DRAGON-UPSTOP-FIX 2026-12-17: resolved board prices (instrument
        "up_stop": up_stop,
        "down_stop": down_stop,
        "name": name,
        # BOX-SIZING-MARKET 2026-11-23: prefer the baked reading; when precalc
        "index_change_pct": (
            pre.get("index_change_pct")
            if pre.get("index_change_pct") is not None
            else (_baked_index_change_pct()
                  if _baked_index_change_pct() is not None
                  else _index_change_pct(ContextInfo, moment))),
        "limit_up_count": pre.get("limit_up_count"),
        "limit_up_count_history": pre.get("limit_up_count_history"),
        "broken_board_ratio": pre.get("broken_board_ratio"),
        "broken_board_count": pre.get("broken_board_count"),
        "broken_board_ratio_history": pre.get("broken_board_ratio_history"),
        # F1 fix 2026-11-27: same as ladder_height_history -- emo_blast_cnt saw
        "broken_board_count_history": pre.get("broken_board_count_history"),
        "seal_amount_ratio": pre.get("seal_amount_ratio"),
        "first_seal_minute": pre.get("first_seal_minute"),
        "sector_limit_up_drop_pct": pre.get("sector_limit_up_drop_pct"),
        "emotion_phase": pre.get("emotion_phase"),
        # as-of stamp of the authoritative emotion snapshot (the ths pool session it
        "emotion_day": pre.get("emotion_day"),
        # P2 2026-11-27: live tick-derived VWAP deviation in PERCENT (see the
        "vwap_dev": vwap_dev,
    }
def _news_event_obj(pre):
    """Build the good_news_fade dict shape from a flat precalc entry.
    score comes from the signed float precalc.news_event (the engine's authoritative
    D1); positive derives from its sign; propagation/day come from baked extras.
    Returns None when there is no readable score so good_news_fade declines rather
    than treating "no news" as "news with score 0".
    """
    score = pre.get("news_event")
    if score is None or not isinstance(score, (int, float)):
        return None
    day = pre.get("news_day")
    propagation = pre.get("news_propagation")
    if day is None and propagation is None:
        # score present but event metadata baked nowhere: good_news_fade needs
        # propagation+day, so abstain rather than fabricate (the rule itself also
        # declines on None, this just keeps one source of truth for the shape).
        return None
    return {
        "score": float(score),
        "positive": float(score) > 0.0,
        "propagation": propagation,
        "day": str(day)[:8] if day else None,
    }
def _account_total_asset():
    """Total assets from the ACCOUNT table, or None when the counter will not say.
    Only the balance field is trusted; cash comes from _cash(). None is propagated
    on purpose: the sizing chain reads a missing total as "this cap does not
    participate", and the blind-spot cap then tightens the target -- the opposite
    of inventing an equity number and sizing a real order from it.
    """
    raw = _counter_rows("ACCOUNT")
    if raw is None:
        return None
    for item in raw:
        total = _pick(getattr(item, "m_dBalance", None), getattr(item, "total_asset", None),
                      getattr(item, "m_dAssureAsset", None))
        if total is not None:
            return _to_float(total, 0.0)
    return None
def _market_scale_ceiling():
    """The CLOUD MarketScale as a ceiling for the box, minus a conservative 10%.
    2026-11-23 BOX-SIZING-MARKET (owner ruling): the box may compute its own
    index change now, but it must never be MORE aggressive than the decision
    host, and it gives up a further margin (0.9). So ceiling = cloud_scale x
    margin. The cloud reading is baked into PARAMS.t_macro by
    carrier_hot_reload_gz.bake_t_macro (same snapshot the T leg already reads);
    when it is missing or older than t_regime_stale_sec the ceiling collapses to
    missing_key_target_cap (0.5) -- today's blind-spot level, so a stopped
    delivery chain can never enlarge exposure. The margin has NO literal here:
    it is a Go-sourced knob, and a missing key warns once and falls back to the
    blind-spot cap (never an unbounded ceiling).
    """
    blind = PARAMS.get("missing_key_target_cap")
    macro = PARAMS.get("t_macro") or {}
    margin = PARAMS.get("market_scale_ceiling_margin")
    if margin is None:
        _warn_once("ms_ceiling_cfg",
                   "market_scale_ceiling_margin missing: ceiling=blind-spot cap")
        return blind
    scale = macro.get("market_scale")
    age = macro.get("asof_age_sec")
    stale = PARAMS.get("t_regime_stale_sec")
    if scale is None or age is None or stale is None:
        return blind
    try:
        scale = float(scale)
        age = float(age)
        stale = float(stale)
        margin = float(margin)
    except (TypeError, ValueError):
        return blind
    if age > stale:
        return blind
    return scale * margin
def _t_leg_value(side, day=""):
    """F5 2026-11-25: money tied up in TODAY's unpaired T legs of one side.
    Same arithmetic as the Go side (internal/engine/tlive_state.go bookValue):
    filled quantity x current price, falling back to the leg's own fill price
    when no tick is available -- never to zero, because a zero here inflates the
    strategic room, which is the dangerous direction (the same money would be
    spendable by the strategic buy leg AND by the T leg).
    The reading comes from `_STATE["t_leg_snapshot"]`, written once per round by
    _run_t from the book it rebuilt. A snapshot carrying another day counts as
    "no T legs today": the rounds are day-keyed and must not leak across
    midnight (a stale buy leg would otherwise reserve cash forever).
    """
    snap = _STATE.get("t_leg_snapshot") or {}
    if not day:
        moment = _STATE.get("round_moment")
        day = day_key(moment) if moment is not None else ""
    if not day or str(snap.get("day") or "") != str(day):
        return 0.0
    return _to_float(snap.get(side), 0.0) or 0.0
def _t_leg_values(book, day, price_of):
    """F5: today's OPEN T legs as money, per side -> {"day","buy","sell"}.
    Only legs that actually traded count (filled x price): an intent that never
    filled has not committed any money, and counting it would shrink the
    strategic room for no reason. Direction comes from the round record, never
    from a guess about the remark.
    """
    buy = 0.0
    sell = 0.0
    for rnd in (book.rounds.values() if book is not None else []):
        if not isinstance(rnd, dict):
            continue
        if str(rnd.get("status") or "") != T_STATE_OPEN:
            continue
        if day and rnd.get("day") and str(rnd.get("day")) != str(day):
            continue
        symbol = rnd.get("symbol") or ""
        px = _to_float(price_of(symbol), 0.0) or 0.0
        direction = str(rnd.get("direction") or "")
        # Rebuilt rounds carry buy_*/sell_*; a round built in-process by
        # new_round only carries first_*/pair_*, where "first" is the direction's
        # opening side. Read both shapes so the money is never silently zero.
        if direction == T_DIR_BUY_FIRST:
            qty = _to_float(rnd.get("buy_filled", rnd.get("first_filled")), 0.0) or 0.0
            price = px if px > 0.0 else (
                _to_float(rnd.get("buy_price", rnd.get("first_price", rnd.get("decision_price"))), 0.0) or 0.0)
            buy += qty * price
        elif direction == T_DIR_SELL_FIRST:
            qty = _to_float(rnd.get("sell_filled", rnd.get("first_filled")), 0.0) or 0.0
            price = px if px > 0.0 else (
                _to_float(rnd.get("sell_price", rnd.get("first_price", rnd.get("decision_price"))), 0.0) or 0.0)
            sell += qty * price
    return {"day": day, "buy": buy, "sell": sell}
_ACCOUNT_RISK_FIELDS = (
    "schema_version", "user_id", "day", "generated_at", "asof",
    "asof_age_sec", "equity", "equity_drawdown", "window_stop_losses",
    "stop_loss_offset_pct", "base_stop_loss_pct", "ok", "reason",
)
_ACCOUNT_RISK_CTX_FIELDS = (
    "equity", "equity_drawdown", "window_stop_losses",
    "stop_loss_offset_pct", "base_stop_loss_pct",
)
def _account_risk_ctx():
    """Validated account_risk -> sizing ctx keys, or {} on any stale/malformed doc.
    The cloud exports one small whitelisted document per account; the box must
    still verify the day is today (UTC+8), the age is within t_regime_stale_sec,
    and every injected number is finite and non-negative. A rejected document
    leaves every sizing key absent (account_scale abstains, riskBudget abstains).
    """
    doc = PARAMS.get("account_risk")
    if not isinstance(doc, dict) or not doc:
        return {}
    for key in doc:
        if key not in _ACCOUNT_RISK_FIELDS:
            _warn_once("account_risk_field",
                       "account_risk unknown field: %s" % str(key)[:32])
            return {}
    if doc.get("ok") is not True:
        return {}
    if str(doc.get("day") or "").replace("-", "") != day_key(now_cn()):
        _warn_once("account_risk_day", "account_risk day is not today: skip")
        return {}
    age = _to_float(doc.get("asof_age_sec"), None)
    stale = _to_float(PARAMS.get("t_regime_stale_sec"), 900.0)
    if age is None or not math.isfinite(age) or age < 0.0:
        return {}
    if stale is None or not math.isfinite(stale) or stale <= 0.0 or age > stale:
        _warn_once("account_risk_stale", "account_risk asof_age_sec is stale: skip")
        return {}
    box_uid = str(PARAMS.get("account_uid") or PARAMS.get("owner_user_id") or "").strip()
    if box_uid and str(doc.get("user_id") or "").strip() != box_uid:
        _warn_once("account_risk_uid", "account_risk user_id mismatch: skip")
        return {}
    out = {}
    for field in _ACCOUNT_RISK_CTX_FIELDS:
        if field not in doc:
            continue
        raw = doc.get(field)
        if isinstance(raw, bool):
            continue
        val = _to_float(raw, None)
        if val is None or not math.isfinite(val) or val < 0.0:
            continue
        if field == "equity" and val <= 0.0:
            continue
        out[field] = val
    return out
def _sizing_view(ctx, positions, pending_buys=None):
    """The account-level view the sizing chain needs on top of the per-symbol ctx.
    2026-11-10 rebuild: the buckets this view used to leave empty
    (stock_value / pending_buys / industry_known / cluster_set / the T legs)
    are exactly why every concentration cap abstained while the account went
    to 98.9% one name. They are computed per round now (see _bucket_view).
    MARKET DIMS 2026-11-23 (owner ruling): `index_change_pct` is no longer
    absent -- it is computed in-client from the index daily bars (see
    _index_change_pct) and a cloud-derived `market_scale_ceiling` bounds the
    result. The OTHER market dimensions (breadth / macro / market_state / risk
    tier) still abstain on purpose: there is no trustworthy in-box source, and
    feeding a default would silently import the Go weights (the fail-open defect
    the 11-17 plan warns about). Only the dimension we can actually READ was
    reversed.
    """
    out = dict(ctx or {})
    # MARKET-SCALE-ACCOUNT-CAP 2026-12-23: inject this account's exported risk
    # readings (whitelist + fresh only). Missing/invalid keys are never written
    # as zero; the sizing chain then abstains on them.
    for _rk, _rv in _account_risk_ctx().items():
        out[_rk] = _rv
    out["total_asset"] = _account_total_asset()
    live = []
    for symbol, row in (positions or {}).items():
        entry = {"qty": (row or {}).get("qty")}
        price = (row or {}).get("cost")
        if symbol == out.get("symbol"):
            # Only the symbol we actually have a tick for gets a market price;
            # the rest keep cost as the declared basis, and the chain declines the
            # target cap if even that is unreadable (understating room is allowed,
            # overstating it is what the Go side pinned as a defect).
            price = out.get("last_price") or price
        entry["price"] = price
        live.append(entry)
    out["positions_live"] = live
    # T legs: F5 2026-11-25 -- these used to be hardcoded zeros because the
    # carrier placed no T legs at all. It does now (_run_t below), so a zero
    # would be a LIE in the dangerous direction: the strategic buy leg would
    # see the cash already spent on an unpaired T buy leg as free room and
    # spend it twice. The value comes from the per-round snapshot _run_t
    # writes; a snapshot from another day reads as zero (rounds are day-keyed).
    out["t_buy_leg_value"] = _t_leg_value("buy", out.get("day") or "")
    out["t_sell_leg_value"] = _t_leg_value("sell", out.get("day") or "")
    bucket = out.get("bucket_view") or {}
    for key in ("stock_value", "industry_known", "industry_value",
                "cluster_set", "cluster_value"):
        if key in bucket:
            out[key] = bucket[key]
    # 2026-11-13: feed the existing dynamic-sizing chain with REAL open buy
    # orders. rules_sizing.py:94-99 states this journal must be filled before
    # the next order is sized, otherwise the same-round room is stale and the
    # account gets filled in one round. It was an empty list unconditionally.
    out["pending_buys"] = list(pending_buys or [])
    # BOX-SIZING-MARKET 2026-11-23: the cloud reading bounds the box (never more
    # aggressive), minus the conservative margin. rules_sizing.market_scale
    # applies min(scale, ceiling); a missing/expired cloud snapshot lands the
    # ceiling on the blind-spot cap, i.e. today's behaviour.
    out["market_scale_ceiling"] = _market_scale_ceiling()
    # D7 2026-11-25: inject the time-of-day release factor HERE, not in sizing_cap,
    # because this view has two callers -- the cash_probe readout line and the
    # order path -- and only injecting here puts the same number on both.
    # side_time_ramp is a pure PARAMS read; a failure would be a rules bug, not a
    # missing reading, so it is not wrapped in try/except (the readout caller
    # already degrades to na).
    out["side_time_ramp"] = side_time_ramp(
        PARAMS, _STATE.get("side_policy_last") or {},
        out.get("hhmm") or _hhmm_now(), _now_ts(), intent="new")
    return out
def _probe_cash_due():
    """CASH-PROBE gate: true once every _PROBE_ROUND_EVERY rounds, for the first
    new candidate only. Bounded so the line can never slow a round or flood the
    log; pure read of a session counter, no trading state touched."""
    seq = int(_STATE.get("cash_probe_seq") or 0) + 1
    _STATE["cash_probe_seq"] = seq
    return (seq - 1) % _PROBE_ROUND_EVERY == 0 and not _STATE.get("cash_probe_done")
def _probe_cash_line(short, amount, why, note, ctx, params, pending_rows=None,
                     kind=None, intent="new"):
    """CASH-PROBE readout (read-only): name the exact sizing verdict and the
    money caps it was built from, so 'sizing_amount_unavailable' stops being an
    opaque reason. Marks done for this round via the caller's flag."""
    _STATE["cash_probe_done"] = True
    cap = ""
    basis = ""
    sized_view = None
    try:
        # 2026-11-26 P0: pass the REAL pending list. It used to be None, so
        # `pend=` always printed 0 and a reader could not tell "nothing working"
        # from "the probe cannot see it" -- exactly the confusion that hid the
        # 2026-11-26 overshoot.
        sized_view = _sizing_view(ctx, _STATE.get("cash_probe_positions") or {},
                                  pending_rows)
        # section HIGH-CHURN-FIX 13.2: probe must use the SAME ramp as sizing_cap,
        # otherwise the logged ramp= disagrees with the real decision. Shares _ramp_exempt.
        # The "+exempt" suffix on ramp_src is the operational tell: a reader must be able
        # to see WHY the ramp reads 1.00 instead of the bear band (dragon / N-shape / double-bump / add).
        ramp_exempt = _ramp_exempt(intent, kind)
        if ramp_exempt:
            ramp = _to_float(sized_view.get("side_time_ramp"), None)
            if ramp is not None and ramp < SZ_NEUTRAL:
                sized_view["side_time_ramp"] = SZ_NEUTRAL
        names = buy_size_caps(params, sized_view)
        cap = ",".join("%s=%s" % (k, "na" if v is None else "%.0f" % float(v))
                       for k, v in sorted(names.items()))
        # 2026-11-19 owner asked: how is today's "48.5% position cap" computed? The caps line alone cannot
        # answer that -- target = base * min(MarketScale, ceiling) and room = target -
        # (held + pending) has FOUR inputs and none of them was printed. Print them so
        # the derivation is arithmetic on the log line, not an inference.
        # Pure readout: target_position/_sz_position_value are the SAME functions the
        # decision used, and any failure here degrades to na (never blocks a round).
        target = target_position(params, sized_view) or {}
        mf_val, _mf_dims = market_factor(params, sized_view)
        as_val = account_scale(params, sized_view)
        held, pending, _bl, _sl, okv = _sz_position_value(sized_view)
        basis = "base=%s ms=%s tgt=%s held=%s pend=%s room=%s mf=%s as=%s ramp=%s ramp_src=%s" % (
            "na" if target.get("total") is None else "%.0f" % float(target.get("total")),
            "na" if target.get("market_scale") is None else "%.4f" % float(target.get("market_scale")),
            "na" if target.get("target") is None else "%.0f" % float(target.get("target")),
            "na" if (not okv or held is None) else "%.0f" % float(held),
            "na" if (not okv or pending is None) else "%.0f" % float(pending),
            "na" if target.get("room") is None else "%.0f" % float(target.get("room")),
            "na" if mf_val is None else "%.4f" % float(mf_val),
            "na" if as_val is None else "%.4f" % float(as_val),
            "na" if target.get("time_ramp") is None else "%.2f" % float(target.get("time_ramp")),
            (side_time_ramp_src(params, _STATE.get("side_policy_last") or {},
                                sized_view.get("hhmm"), _now_ts()) +
             ("+exempt" if ramp_exempt else "")))
    except Exception as exc:  # noqa: BLE001 - readout only, never a decision
        cap = cap or "err:%s" % repr(exc)[:60]
        basis = basis or "basis_err:%s" % repr(exc)[:60]
    # FACAI-BOX-SIGNALS 2026-12-18: eq falls back to the sizing view's total_asset/equity
    # when ctx lacks total_asset, so the readout no longer prints eq=na.
    _eq = (ctx or {}).get("total_asset")
    if _eq is None:
        _sv = sized_view or {}
        _eq = _sv.get("total_asset")
        if _eq is None:
            _eq = _sv.get("equity")
    _log("cash_probe sym=%s amt=%s why=%s note=%s cash=%s eq=%s caps=%s %s" % (
        short, "na" if amount is None else "%.0f" % amount, why or "", note or "",
        "na" if (ctx or {}).get("available_cash") is None else "%.0f" % float(ctx.get("available_cash") or 0.0),
        "na" if _eq is None else "%.0f" % float(_eq or 0.0),
        cap, basis))
# PATTERN-TPOOL (2026-12-04, narrowed 2026-12-16 section 1.5; re-expanded 2026-12-24):
# the single privileged pattern-strategy list, serving BOTH purposes -- time-ramp
# exemption (section HIGH-CHURN-FIX 13.2) and T-pool exemption (owner ruling:
# "pattern strategies may use T-pool money; do not add a separate position channel").
#
#   3 canonical keys: dragon / n_shape / double_bump
#
# double_bump was restored by owner ruling (2026-12-24) to the same privilege as
# dragon / n_shape (ramp exemption + T-pool room only; side policy, target
# multiplier and hard caps still bind). dragon_return / momentum remain removed:
# they get neither T-pool room nor the intraday ramp exemption. Legacy short
# kinds are forbidden by the emit-kind gate, so they are not listed here either.
# One tuple, not two: a second list with the same values drifts the day someone edits one of
# them, and the symptom is "some patterns get the pool, some don't" with no error anywhere.
_PRIVILEGED_KINDS = (
    "dragon", "n_shape", "double_bump",
)
def _ramp_exempt(intent, kind):
    """Add / privileged pattern strategies bypass ramp; only raise, never lower (bull 1.15 stays 1.15)."""
    if intent == "add":
        return True
    return str(kind or "") in _PRIVILEGED_KINDS
def _pattern_pool_exempt(kind):
    """Privileged pattern strategies may eat the T pool; category only, never intent."""
    return str(kind or "") in _PRIVILEGED_KINDS
def _n_shape_crowd_apply(params, amount, intent, kind, day, hhmm, state):
    """P2-3 2026-12-24: narrow-only crowding caps for n_shape new/add orders.
    Pure function: thresholds come from params, the clock is injected via
    (day, hhmm), and `state` is read-only. It can only shrink or refuse an
    amount; it never raises it, never touches ramp/T-pool privileges, and
    returns (amount, "") unchanged when the master switch is off or the
    intent/kind does not apply (legacy byte-equivalent).
    """
    p = params or {}
    if int(_to_float(p.get("n_shape_crowd_enabled"), 0.0) or 0.0) != 1:
        return amount, ""
    if amount is None or str(kind or "") != "n_shape":
        return amount, ""
    if intent not in ("new", "add"):
        return amount, ""
    amount = float(amount)
    cap = _to_float(p.get("n_shape_crowd_max_order_amount"), 0.0)
    if cap > 0.0:
        amount = min(amount, cap)
    if intent == "new":
        windows = p.get("n_shape_crowd_block_windows")
        if isinstance(windows, (list, tuple)) and windows and \
                rule_window_hit(p, windows, hhmm):
            return None, "crowd_window_block"
        daily_cap = _to_float(p.get("n_shape_crowd_daily_cap"), 0.0)
        if daily_cap > 0.0:
            placed = 0.0
            if isinstance(state, dict) and \
                    str(state.get("day") or "") == str(day or ""):
                placed = _to_float(state.get("placed"), 0.0)
            remaining = daily_cap - placed
            if remaining <= 0.0:
                return None, "crowd_daily_cap"
            if amount > remaining:
                amount = remaining
    return amount, ""
def _n_shape_crowd_record_placed(day, amount):
    """P2-3 2026-12-24: accumulate actually-placed n_shape `new` amount per Beijing day.
    Only called after _place returned ok; failures are swallowed so bookkeeping
    can never block an order. Restart clears the counter (documented limitation).
    """
    try:
        if int(_to_float(PARAMS.get("n_shape_crowd_enabled"), 0.0) or 0.0) != 1:
            return
        day_s = str(day or "")
        amt = _to_float(amount, 0.0)
        if not day_s or amt <= 0.0:
            return
        st = _STATE.get("n_shape_crowd_day")
        if isinstance(st, dict) and str(st.get("day") or "") == day_s:
            st["placed"] = _to_float(st.get("placed"), 0.0) + amt
        else:
            _STATE["n_shape_crowd_day"] = {"day": day_s, "placed": amt}
    except Exception:  # noqa: BLE001 - bookkeeping must never block an order
        pass
def sizing_cap(ctx, positions, intent="new", pending_buys=None, kind=None):
    """Cap one buy order with the dynamic-sizing chain. Returns (amount, reason, note).
    amount None means "send nothing", never "no limit" -- that is buy_size_amount's
    own contract and the reason this leg can be trusted to fail closed.
    sizing_enabled=false is the legacy escape hatch (the Go side has the same
    master switch; this box never invents its own default).
    2026-11-10 Q7 ruling: add / t_leg intents are EXEMPT from the min-order-
    amount floor (new-position shreds are what the floor exists to stop). For
    those intents the amount is min(buy_size_caps) WITHOUT the floor refusal;
    every other cap in the chain still binds.
    2026-11-19 owner ruling ("10000 is the FLOOR of opening a position -- if it
    comes out under 10000, top it up to 10000"): a NEW position that the dynamic
    chain shreds below the floor is raised to the floor instead of refused. Only
    the per-trade knob is bypassed by that top-up; every hard cap still binds
    (cash, per-order cap, daily remaining, target room, industry / single-name /
    cluster), so a 4000 cash line still refuses -- it must not overdraw.
    The note "floor_topup:<allow>" carries the ceiling the top-up was checked
    against, so the share-count rounding in run_round can add the one lot it
    needs without crossing it.
    """
    if not bool(PARAMS.get("sizing_enabled", False)):
        return None, "sizing_disabled", ""
    sized = _sizing_view(ctx, positions, pending_buys)
    sized["side_target_multiplier"] = side_target_multiplier(PARAMS, sized, intent)
    # PATTERN-TPOOL: two keys travel with the sizing view into rules_sizing.target_position:
    #   pattern_pool_exempt -- category-only, decides whether this order may use T-pool money;
    #   side_time_ramp_raw  -- the ramp BEFORE any exemption bump. The pool formula needs the
    #                          account-level ramp (bear 0.35 / bull 1.15), never the
    #                          per-signal one -- otherwise two orders from the same account at
    #                          the same second would compute two different pools.
    sized["pattern_pool_exempt"] = _pattern_pool_exempt(kind)
    sized["side_time_ramp_raw"] = sized.get("side_time_ramp")
    # D7: T and reduce are never shrunk by the ramp (same precedent as
    # rules_sizing.side_target_multiplier returning neutral for those intents).
    if intent in ("t_leg", "reduce"):
        sized["side_time_ramp"] = SZ_NEUTRAL
    elif _ramp_exempt(intent, kind):
        # section HIGH-CHURN-FIX 13.2: only raise, never lower -- bear 0.35/0.50 -> 1.0,
        # bull 1.15 stays as-is (forcing 1.0 would cut bull buys by 13%).
        # Total budget still binds: admitSideBuy / TargetMultiplier / min(MS*TM, ceiling) unchanged.
        ramp = _to_float(sized.get("side_time_ramp"), None)
        if ramp is not None and ramp < SZ_NEUTRAL:
            sized["side_time_ramp"] = SZ_NEUTRAL
    caps = buy_size_caps(PARAMS, sized)
    # PATTERN-TPOOL readout (2026-12-04, plan section 1.2 item 6): how many orders this hour actually
    # took T-pool money and how much room the pool added. target_position writes the amount
    # into the same dict; zero orders is a normal day with no pattern signal, never an error.
    _pp_room = _to_float(sized.get("pattern_pool_room"), None)
    if _pp_room is not None:
        _pp_tally = _STATE.setdefault("pattern_pool", {})
        _pp_tally["n"] = int(_pp_tally.get("n") or 0) + 1
        _pp_tally["amt"] = float(_pp_tally.get("amt") or 0.0) + _pp_room
    # FLOW-BLEND 2026-11-20: the four-quadrant reading lands on the AMOUNT, not
    # on a gate (owner ruling). Multiplying per_trade here is the carrier-side
    # equivalent of Go's ComputeSizingWithBlend wrapping the same chain: the
    # ported rules_sizing.buy_size_caps stays byte-identical to its Go source
    # (parity is the whole point of that file), and only this one cap is scaled.
    # Everything else (cash / per-order / daily remaining / target room /
    # industry / single name / cluster) still binds, so the blend can only make
    # an order SMALLER or larger within +-20%, never bypass a hard cap.
    # A negative blend can push the order under min_order_amount: that is NOT a
    # bug, the floor top-up below then raises it back to the 10000 opening floor
    # while still respecting every hard cap (a 4000-cash account still refuses).
    if caps.get("per_trade") is not None:
        blend = _flow_blend_for(ctx.get("symbol"), _STATE.get("round_moment"))
        style = side_style_weight(PARAMS, sized, ctx.get("entry_style"))
        blend = combine_side_weight(PARAMS, blend, style)
        if blend != 1.0:
            base = sized.get("total_asset")
            if base is None:
                base = sized.get("equity")
            base = _to_float(base, 0.0)
            scaled = float(caps["per_trade"]) * blend
            # Go PerTradePctOfBlend clamps the share to [0, 0.5]; mirroring it on
            # the AMOUNT keeps the two carriers on the same hard ceiling.
            if base > 0.0 and scaled > base * 0.5:
                scaled = base * 0.5
            if scaled < 0.0:
                scaled = 0.0
            caps["per_trade"] = scaled
            _STATE["flow_blend_note"] = "per_trade*%.4f" % blend
    values = [v for v in caps.values() if v is not None]
    if not values:
        return None, "sizing_amount_unavailable", ""
    amount = min(values)
    # B1 (2026-12-18): pyramid adds are additionally capped to a fraction of
    # the held market value; hard caps above still bind.
    if ctx.get("_pyramid_add"):
        size_pct = float(PARAMS.get("add_pyramid_size_pct") or 0.0)
        held = _to_float(ctx.get("position_qty"), 0.0)
        last = _to_float(ctx.get("last_price"), 0.0)
        if size_pct <= 0.0 or held <= 0.0 or last <= 0.0:
            return None, "pyramid_size_unavailable", ""
        amount = min(amount, held * last * size_pct / 100.0)
        if amount <= 0.0:
            return None, "pyramid_size_unavailable", ""
    # P2-3 2026-12-24: narrow-only n_shape crowding caps. The moment is read
    # from the injected round moment (never the host clock); thresholds are all
    # in PARAMS, and enabled=0 returns immediately (legacy byte-equivalent).
    _crowd_moment = _STATE.get("round_moment")
    _crowd_day = day_key(_crowd_moment) if _crowd_moment is not None else ""
    _crowd_hhmm = hhmm_now(_crowd_moment) if _crowd_moment is not None else ""
    if intent == "add":
        amount, _crowd_why = _n_shape_crowd_apply(
            PARAMS, amount, "add", kind, _crowd_day, _crowd_hhmm,
            _STATE.get("n_shape_crowd_day"))
        if _crowd_why:
            return None, _crowd_why, ""
    if intent in ("add", "t_leg"):
        return amount, "", ""
    floor = float(PARAMS.get("min_order_amount", 0.0) or 0.0)
    if floor > 0.0 and amount < floor:
        hard = [v for k, v in caps.items() if k != "per_trade" and v is not None]
        allow = min(hard) if hard else amount
        if allow < floor:
            # 2026-11-19 DIAG (owner asked "why is v114 still placing nothing"):
            # the old label here was "sizing_amount_unavailable", which ALSO covers
            # "every cap unreadable" -- an operator reading the skip histogram
            # concluded "the amount could not be computed" while in fact every cap
            # was readable and the binding one was target_room (live box 13:2x:
            # target_room=138..330 vs floor=10000, 662/670 buys refused per round,
            # because holdings sat at the 50% blind cap and the room left was ~200).
            # Name the real gate; keep fail-closed semantics byte-for-byte identical.
            return None, "hard_cap_below_floor", "min_hard=%.0f<floor=%.0f" % (allow, floor)
        _crowd_amt, _crowd_why = _n_shape_crowd_apply(
            PARAMS, floor, "new", kind, _crowd_day, _crowd_hhmm,
            _STATE.get("n_shape_crowd_day"))
        if _crowd_why:
            return None, _crowd_why, ""
        if float(_crowd_amt) == float(floor):
            return floor, "", "floor_topup:%.2f" % allow
        # Clear the floor_topup prefix so _run_round_buy_place cannot top
        # the order back up over the crowd cap.
        return _crowd_amt, "", "crowd_cap=%.0f" % float(_crowd_amt)
    binding = sorted([k for k, v in caps.items() if v is not None],
                     key=lambda k: caps[k])[:1]
    note = ""
    try:
        note = "%s=%.0f" % (binding[0], float(caps[binding[0]])) if binding else ""
    except Exception:  # noqa: BLE001 - the note is diagnostics, never a decision
        note = ""
    _crowd_orig = amount
    amount, _crowd_why = _n_shape_crowd_apply(
        PARAMS, amount, "new", kind, _crowd_day, _crowd_hhmm,
        _STATE.get("n_shape_crowd_day"))
    if _crowd_why:
        return None, _crowd_why, ""
    if float(amount) != float(_crowd_orig):
        note = "crowd_cap=%.0f" % float(amount)
    return amount, "", note
def _rule_tag(signal):
    """The attribution segment for the order remark: `fac_<digits>` or "".
    2026-11-19 owner: the box could only say "factor_composite", not WHICH
    factor (fac_160). The rule id was already on the signal (`rules_factor`
    stamps it), it just never left the process. Only `fac_<digits>` is allowed
    through: the remark is the idempotency key's carrier, so an arbitrary
    string (Chinese, spaces, a vendor id) must never be spliced into it.
    """
    rule_id = str((signal or {}).get("rule_id") or "").strip()
    if not rule_id.startswith("fac_"):
        return ""
    digits = rule_id[4:]
    if not digits or not digits.isdigit():
        return ""
    return rule_id
# -- [QMT-PASSORDER-ADMISSION] (2026-12-31) ------------------------------------
# _place is the single convergence point of passorder inside this QMT template.
# Admission is proven by an in-process, one-shot capability token issued ONLY by
# the trusted internal caller sentinel; a signal carrying a serialized/admit dict
# can never pass. This guards against wiring mistakes, NOT hostile code running
# inside the same Python process.
_PERMIT_SEAL = []
_PERMIT_CALLER = {
    "builtin": [],
    "ported": [],
    "t_leg": [],
    "idle_exit": [],
}
_BUILTIN_SELL_KINDS = frozenset((
    "stop_loss", "reduce_position", "take_profit",
    "take_profit_clear", "take_profit_requote",
))
_T_LEG_KINDS = frozenset((
    "t_buy_first", "t_sell_pair", "t_sell_first", "t_buy_back",
    "t_close_out", "t_cancel", " buy_first", " sell_first",
    "close_out", "partial", "cancel", "buy", "sell",
    # WQ1 / 490: _t_action_kind produces open/balance/close for _apply_t_action.
    "open", "balance", "close",
))

class _Permit(object):
    """One-shot, caller-bound capability consumed by _place before passorder."""
    __slots__ = ("seal", "scenario", "caller", "day", "acct", "symbol", "side",
                 "short_code", "kind", "rule_id", "intent", "qty", "price", "used")


def _admit_account():
    """Account proof used by admission wrappers; tolerates minimal test _STATE."""
    try:
        return _account() or ""
    except KeyError:
        return str(_STATE.get("acct") or "")


def _admit_int_qty(value):
    """WQ1: qty must be a positive exact integer, never bool or truncated float."""
    if isinstance(value, bool) or value is None:
        return None
    try:
        if isinstance(value, float) and (not math.isfinite(value) or not value.is_integer()):
            return None
        qty = int(value)
    except (TypeError, ValueError, OverflowError):
        return None
    return qty if qty > 0 and qty <= 100000000 else None


def _admit_notional_ok(signal, qty, price):
    """WQ1: derived limit notional must be finite and never lower than declared amount."""
    notional = float(qty) * price
    if not math.isfinite(notional) or notional <= 0.0:
        return False
    declared = signal.get("amount")
    if declared is not None:
        if isinstance(declared, bool):
            return False
        try:
            amt = float(declared)
        except (TypeError, ValueError):
            return False
        if not math.isfinite(amt) or amt <= 0.0:
            return False
        # Caller may not under-report the notional that actually reaches the counter.
        if amt + 0.01 < notional * 0.99:
            return False
    cap = _to_float(PARAMS.get("order_amount_cap"), 0.0)
    if math.isfinite(cap) and cap > 0.0 and notional > cap:
        return False
    return True


def _issue_permit(scenario, caller, day, acct, signal, kind="", rule_id="", intent=""):
    """Issue a one-shot admission token for a trusted internal caller."""
    if caller is not _PERMIT_CALLER.get(scenario):
        return None
    side = signal.get("side")
    if side not in ("buy", "sell"):
        return None
    if not day or not acct or not signal.get("symbol") or not signal.get("short_code"):
        return None
    qty = _admit_int_qty(signal.get("qty"))
    if qty is None:
        return None
    value = signal.get("price")
    if isinstance(value, bool):
        return None
    try:
        price = float(value)
    except (KeyError, TypeError, ValueError):
        return None
    if not math.isfinite(price) or price <= 0.0 or not _admit_notional_ok(signal, qty, price):
        return None
    p = _Permit()
    p.seal = _PERMIT_SEAL
    p.scenario = scenario
    p.caller = caller
    p.day = day
    p.acct = acct
    p.symbol = signal["symbol"]
    p.side = side
    p.short_code = signal["short_code"]
    p.kind = str(kind or signal.get("kind") or "")
    p.rule_id = str(rule_id or signal.get("rule_id") or "")
    p.intent = str(intent or signal.get("intent") or "")
    p.qty = qty
    p.price = price
    p.used = False
    signal["_permit"] = p
    return p


def _verify_permit(signal, acct, day):
    """Verify and consume the caller-bound permit. Returns (ok, reason, scenario)."""
    if signal.get("side") not in ("buy", "sell"):
        return False, "pretrade_side_invalid", ""
    p = signal.get("_permit")
    if p.__class__ is not _Permit or p.seal is not _PERMIT_SEAL:
        return False, "pretrade_missing_admit", ""
    if p.used:
        return False, "pretrade_permit_reused", ""
    if p.caller is not _PERMIT_CALLER.get(p.scenario):
        return False, "pretrade_permit_caller_mismatch", ""
    qty = _admit_int_qty(signal.get("qty"))
    value = signal.get("price")
    if qty is None or isinstance(value, bool):
        return False, "pretrade_permit_context_mismatch", ""
    try:
        price = float(value)
    except (TypeError, ValueError):
        return False, "pretrade_permit_context_mismatch", ""
    if (p.day != day or p.acct != acct or p.symbol != signal.get("symbol")
            or p.side != signal.get("side") or p.short_code != signal.get("short_code")
            or p.qty != qty or p.price != price):
        return False, "pretrade_permit_context_mismatch", ""
    if not _admit_notional_ok(signal, qty, price):
        return False, "pretrade_notional_invalid", ""
    scenario = p.scenario
    kind = p.kind
    rule_id = p.rule_id
    # WQ1: short code must be known and agree with the claimed kind; unknown
    # short codes never fall back to an authorisable empty builtin kind.
    short_scenario, short_kind = _admit_kind_from_short(p.short_code)
    if scenario == "t_leg":
        t_ok = (short_scenario == "t_leg" or str(p.short_code).startswith("t0:")
                or str(p.short_code).startswith("t:"))
        if not t_ok:
            return False, "pretrade_short_unmapped", ""
    elif (not short_kind or short_scenario == "t_leg" or short_kind != kind
          or (short_scenario == "idle_exit" and scenario != "idle_exit")):
        return False, "pretrade_short_unmapped", ""
    if scenario == "builtin":
        if not kind:
            return False, "pretrade_builtin_unknown", ""
        if p.side == "sell":
            if kind not in _BUILTIN_SELL_KINDS:
                return False, "pretrade_builtin_sell_unknown", ""
        elif kind not in (PARAMS.get("builtin_rules") or []):
            return False, "pretrade_builtin_buy_unauthorized", ""
    elif scenario == "ported":
        if p.side == "buy":
            if not _go_admitted(kind, rule_id=rule_id):
                return False, "pretrade_ported_buy_unauthorized", ""
        elif rule_arm_mode(PARAMS, kind) in ("off", "shadow"):
            return False, "pretrade_ported_sell_unauthorized", ""
    elif scenario == "t_leg":
        if kind not in _T_LEG_KINDS:
            return False, "pretrade_t_action_unknown", ""
    elif scenario == "idle_exit":
        if p.side != "sell" or kind != "idle_exit" or not bool(
                (PARAMS.get("idle_exit_cfg") or {}).get("enabled")):
            return False, "pretrade_idle_exit_unauthorized", ""
    else:
        return False, "pretrade_scenario_unknown", ""
    # Consume immediately so the same capability can never be replayed.
    p.used = True
    signal.pop("_permit", None)
    return True, "ok", scenario


def _admit_kind_from_short(short):
    """Caller-side derivation of (scenario, kind) from the baked short-code tables.

    Admission never trusts a signal's own origin/admit dict; the internal caller
    determines the scenario from its own known short-code vocabulary. WQ1:
    unknown codes return ("", "") -- never a fallback to an authorisable
    builtin with an empty kind. T legs have their own t_signal_codes table.
    """
    sc = str(short or "")
    codes = PARAMS.get("signal_codes") or {}
    best_code, best_kind = "", ""
    for kind, code in codes.items():
        n = len(str(code))
        # WQ1: same-prefix tie breaks toward an active ported rule so a synthetic
        # or overlapping short code is not misattributed to a disabled builtin.
        better = (n > len(best_code) or
                  (n == len(best_code) and n > 0 and kind in _PORTED_RULES
                   and best_kind not in _PORTED_RULES))
        if str(code) and sc.startswith(str(code)) and better:
            best_code, best_kind = str(code), kind
    if not best_kind:
        t_codes = PARAMS.get("t_signal_codes") or {}
        for kind, code in t_codes.items():
            if sc.startswith(str(code)) and len(str(code)) > len(best_code):
                best_code, best_kind = str(code), kind
        if best_kind:
            return "t_leg", best_kind
        return "", ""
    if best_kind == "idle_exit":
        return "idle_exit", best_kind
    if best_kind in _PORTED_RULES:
        return "ported", best_kind
    return "builtin", best_kind


def _place(ContextInfo, signal):
    """One passorder attempt ladder. Returns (ok, reason).
    The arity ladder is copied from the working bridge, including the two fixes
    it cost: quickOrder must be 2 (a 7-positional call left it at 0 = K-line
    mode, the client skipped every submission and NOTHING reached the counter),
    and TypeError means "this build's signature differs, try the next shape"
    while any other exception means "the request may have partially landed,
    stop and report" -- retrying that would double-send.
    2026-11-13 hard stop: this is the single convergence point of EVERY order,
    so the trading-session gate lives here too (not only in run_round) and
    cannot be bypassed by a new caller.
    """
    po = _fn("passorder")
    if not po:
        return False, "passorder unavailable"
    symbol = signal["symbol"]
    head = symbol.split(".")[0]
    suffix = (symbol.split(".")[1].upper() if "." in symbol else "")
    expect = _expect_suffix(symbol)
    if not expect or (suffix and suffix != expect):
        return False, "exchange suffix mismatch: %s" % symbol
    code = "%s.%s" % (head, expect)
    pr_limit = int(PARAMS.get("price_type_limit", 11))
    acct = _account()
    if not acct:
        # passorder with an empty account id is not a recoverable error: the
        # counter would reject it (or worse, route it nowhere). An unproven
        # account must never reach the order API.
        return False, "account unproven: refusing to passorder"
    # Session gate runs AFTER account proof so the long-standing "unproven
    # account" refusal keeps its reason, but BEFORE the only passorder call.
    allowed, why = _trade_session_ok()
    if not allowed:
        return False, why
    # [QMT-PASSORDER-ADMISSION] exact side + caller-bound one-shot permit before
    # any side-dependent guard, remark builder or passorder.
    _pday = (_STATE.get("live") or {}).get("day") or day_key(now_cn())
    _admit_ok, _admit_why, _scenario = _verify_permit(signal, acct, _pday)
    if not _admit_ok:
        _log("PRETRADE_REJECT|scenario=%s|side=%s|symbol=%s|short=%s|why=%s"
             % (_scenario or "-", str(signal.get("side") or "-"),
                ascii(symbol), ascii(str(signal.get("short_code") or "-")), _admit_why))
        return False, _admit_why
    op_buy = int(PARAMS.get("op_type_buy", 23))
    op_sell = int(PARAMS.get("op_type_sell", 24))
    op = op_buy if signal["side"] == "buy" else op_sell
    _ld_ok, _ld_why = _limit_down_guard(ContextInfo, signal)
    if not _ld_ok:
        return False, _ld_why
    # SIGNAL-ATTRIBUTION (2026-12-03): when the exact-price switch is baked on, put the
    # decision price into the remark as a middle segment ("p<price*100>"). The short code
    # stays last (idempotency) and the version stays first (self-proof). When the switch is
    # off the remark is byte-identical to the old one, so a failed probe rolls back by config.
    # EXEC-PRICE-POLICY 2026-12-25: the remark keeps the immutable decision
    # price (signal_price, frozen before any exec recalculation); a legacy
    # signal without signal_price falls back to its own price unchanged.
    _sig_px = (signal["signal_price"] if signal.get("signal_price") is not None
               else signal["price"])
    sig_price = float(_sig_px) if PARAMS.get("signal_price_exact_enabled") else None
    # HUANGTAI-TP-AUDIT-20261207: the middle evidence segments travel in the
    # remark so a rebuild can tell which leg produced the band (`l<src>`) and
    # why this order went out (`r<reason>`). Both are absent for every order
    # that does not carry them, keeping those remarks byte-identical.
    remark = build_remark(signal["short_code"], _rule_tag(signal), sig_price,
                          signal.get("limit_source"), signal.get("remark_reason"))
    # PROBE (one day only): print the exact remark once so the box can compare it with what
    # the counter echoes back in the order/fill export. One line per process, never per order.
    if PARAMS.get("remark_probe_enabled") and not _STATE.get("remark_probe_done"):
        _log("REMARK_PROBE|code=%s|side=%s|len=%d|remark=%s"
             % (code, signal.get("side", ""), len(remark), remark))
        _STATE["remark_probe_done"] = True
    args = (op, int(PARAMS.get("order_type", 1101)), acct, code, pr_limit,
            float(signal["price"]), int(signal["qty"]))
    attempts = [
        args + ("local_strategy", 2, remark, ContextInfo),
        args + ("local_strategy", 2, remark),
        args + ("local_strategy", 1, remark, ContextInfo),
        args + ("local_strategy", 1, remark),
        args,
    ]
    last = None
    for shape in attempts:
        try:
            po(*shape)
        except TypeError as exc:
            last = exc
            continue
        except Exception as exc:
            return False, "passorder error: %s" % repr(exc)[:120]
        _STATE["ops"].append(_now_ts())
        _log("placed side=%s %s qty=%s remark=%s" % (
            signal["side"], ascii(code), signal["qty"], ascii(remark)))
        _pday = (_STATE.get("live") or {}).get("day") or day_key(now_cn())
        _STATE.setdefault("short_side", {})[(_pday, signal["short_code"])] = signal["side"]
        return True, "ok"
    return False, "passorder arity fail: %s" % repr(last)[:120]
def _expect_suffix(symbol):
    """SH for Shanghai codes, SZ for Shenzhen, '' for anything we must not send.
    Same rule as the bridge: a wrong suffix means the signal was assembled
    wrong upstream, so we refuse rather than let the counter reject it later.
    """
    head = str(symbol or "").split(".")[0]
    if not head:
        return ""
    first = head[0]
    if first in ("6", "9", "5"):
        return "SH"
    if first in ("0", "2", "3", "1"):
        return "SZ"
    return ""
def _cancel(ContextInfo, order_id):
    """Cancel ladder, again copied from the working bridge.
    Documented shape is cancel(order_id:str, account_id, account_type,
    ContextInfo); the numeric two-arg shape is attempted only when the id is
    genuinely numeric -- building int(oid) up front once raised ValueError
    before any documented form ran, and a live order stayed live (10-29).
    2026-11-23 BOX-CANCEL-CTX: the 4-argument shapes need the real
    `ContextInfo` object -- this client answers every 3- and 2-argument shape
    with `ArgumentError('Python argument types in None.None(str, ...')`. Before
    this fix `_cancel` labelled two shapes "4s"/"4l" but only ever passed three
    arguments, so 24 cancels in one day failed and the order stayed live. The
    `2i` numeric leg stays OUTSIDE the loop on purpose (FIX-20261029-CANCELID:
    int(oid) inside the list build would ValueError before any documented form
    ran). When ContextInfo is None the 4-argument shapes are skipped and the
    skip is logged -- never silently.
    2026-11-13 hard stop: cancelling outside the two cash sessions is refused
    just like placing, per owner ruling (both close at 14:52).
    """
    ca = _fn("cancel")
    if not ca:
        return False, "cancel unavailable"
    oid = str(order_id or "").strip()
    if not oid:
        return False, "cancel needs an order id"
    acct = _account()
    if not acct:
        return False, "account unproven: refusing to cancel"
    # Same session gate, same position: after account proof, before any cancel.
    allowed, why = _trade_session_ok()
    if not allowed:
        return False, why
    errs = []
    attempts = []
    if ContextInfo is not None:
        attempts.append(("4s", (oid, acct, "STOCK", ContextInfo)))
        attempts.append(("4l", (oid, acct, "stock", ContextInfo)))
    else:
        _log("cancel_ctx_missing id=%s: skipping 4-argument shapes" % ascii(oid))
    attempts.append(("3", (oid, acct, "STOCK")))
    attempts.append(("2s", (oid, acct)))
    for tag, shape in attempts:
        try:
            ca(*shape)
            _STATE["ops"].append(_now_ts())
            _log("cancelled via %s id=%s" % (tag, ascii(oid)))
            return True, "ok"
        except Exception as exc:
            errs.append("%s:%s" % (tag, repr(exc)[:60]))
    try:
        ca(int(oid), acct)
        _STATE["ops"].append(_now_ts())
        return True, "ok"
    except Exception as exc:
        errs.append("2i:%s" % repr(exc)[:60])
    # Keep every leg's error (at most 5): truncating to the last two made a day
    # of "4s missing ctx" look like one repeated 3-argument failure.
    return False, "cancel failed: %s" % (" | ".join(errs),)
def _holdings_value(positions, price_of):
    """Mark-to-market of the held rows, in the order the fields can be trusted.
    LIVE READING 2026-11-18 13:1x: with prices finally working, the T leg moved
    past `step0 no_realtime_price` and stopped at `step0
    equity_or_holdings_value_unavailable: no quota denominator`. The counter
    equity side is already covered (`_t_equity_basis`), so the denominator that
    collapsed was holdings_value: this broker's POSITION rows carry neither
    `m_dMarketValue` nor `m_dOpenPrice`, and both default to 0.0 in `_positions`
    -- so the sum stayed exactly 0.0 and every T gate closed on arithmetic, not
    on judgement.
    Order of trust (never invents a number, only uses a reading that exists):
      1. the counter's market value (what the position is worth right now);
      2. qty x cost (cost basis, the 2026-11-17 floor);
      3. qty x last price from the price channel (the same tick the sell legs use).
    A row that yields none of the three contributes 0.0, and an all-zero sum
    still fails closed at `t_cap_base` -- a missing price is never a zero.
    """
    total = 0.0
    for symbol, row in (positions or {}).items():
        item = row or {}
        qty = _to_float(item.get("qty"), 0.0) or 0.0
        if qty <= 0.0:
            continue
        mv = _to_float(item.get("market_value"), 0.0) or 0.0
        if mv > 0.0:
            total += mv
            continue
        cost = _to_float(item.get("cost"), 0.0) or 0.0
        if cost > 0.0:
            total += cost * qty
            continue
        last = _to_float(price_of(symbol), 0.0) or 0.0
        if last > 0.0:
            total += last * qty
    return total
def _holdings_value_src(positions, price_of):
    """F7 2026-11-25: `_holdings_value` plus WHICH leg carried the sum -> (value, src).
    Same three legs, same order of trust; the only addition is the attribution
    (`mv` / `cost` / `last` / `none`) printed on the `t_denom` line. `none` is
    the reading that matters: it means no leg produced a number for ANY held
    row, which is a different defect from "the sum is small".
    """
    total = 0.0
    legs = set()
    for symbol, row in (positions or {}).items():
        item = row or {}
        qty = _to_float(item.get("qty"), 0.0) or 0.0
        if qty <= 0.0:
            continue
        mv = _to_float(item.get("market_value"), 0.0) or 0.0
        if mv > 0.0:
            total += mv
            legs.add("mv")
            continue
        cost = _to_float(item.get("cost"), 0.0) or 0.0
        if cost > 0.0:
            total += cost * qty
            legs.add("cost")
            continue
        last = _to_float(price_of(symbol), 0.0) or 0.0
        if last > 0.0:
            total += last * qty
            legs.add("last")
    # Highest-priority leg that actually contributed: a mixed book reports the
    # strongest one, so `src=mv` never hides a cost-basis row.
    for name in ("mv", "cost", "last"):
        if name in legs:
            return total, name
    return total, "none"
def _listed_days_coverage():
    """F3 2026-11-25: share of the baked universe that carries `listed_days` (0..100).
    Denominator is the precalc table itself -- the universe the box can actually
    look at. `params.symbols` would make the number depend on the scan list
    rather than on the data, and a code missing from precalc has no reading of
    any kind. None (precalc absent) is NOT 0%: the caller must stay in the
    explicit-off A mode either way, but the log line has to tell the two apart.
    """
    pre = PARAMS.get("precalc")
    if not isinstance(pre, dict) or not pre:
        return None
    have = 0
    for row in pre.values():
        if isinstance(row, dict) and _to_float(row.get("listed_days"), None) is not None:
            have += 1
    return 100.0 * have / float(len(pre))
def _strategic_room_of(ctx, positions, pending_rows):
    """F5 2026-11-25: money the strategic target still allows -> room or None.
    Same chain the strategic buy leg uses (`_sizing_view` -> `target_position`),
    never a second formula: room = target - held - pending. None on any failure,
    which `t_open_qty` turns into `strategic_room_or_frozen_cash_unavailable`
    (fail closed). A zero would be worse than None here: the T buy leg would read
    "the strategy has no room" and then spend the strategy's budget anyway.
    """
    try:
        target = target_position(PARAMS, _sizing_view(ctx, positions, pending_rows)) or {}
    except Exception:  # noqa: BLE001 - a reading must never take the round down
        return None
    return target.get("room")
def _discipline_stop_loss_pct():
    """F5: the clear line as a PERCENT distance, from the one baked ratio.
    `stop_loss_ratio` is 0.93 on this account (= -7%). rules_t.stop_line_distance
    wants percentage POINTS, so the conversion happens exactly here, once. An
    out-of-range ratio returns None: the T sell leg then declines to judge the
    distance to a risk line it cannot locate.
    """
    ratio = _to_float(PARAMS.get("stop_loss_ratio"), None)
    if ratio is None or ratio <= 0.0 or ratio >= 1.0:
        return None
    return (1.0 - ratio) * 100.0
def _strategic_busy_for(orders, symbol, day):
    """F5: does a strategic verdict or working order own this name right now?
    Two legs, exactly like `_spent_buy_amount` (the money path's own source):
      * the counter ORDER table -- a working BUY on this symbol (an unproven side
        counts as BUY: over-blocking the T leg costs nothing, under-blocking lets
        the T leg buy into the strategic order and doubles the exposure);
      * the session journal `_STATE["sent"]` -- the ORDER table is seconds late,
        so the round that just sent the strategic buy is invisible there.
    T short codes are excluded on both legs: the T leg asking the question must
    not answer "yes" with its own order.
    """
    t_codes = set(str(v) for v in (PARAMS.get("t_signal_codes") or {}).values())
    for row in orders or []:
        if not isinstance(row, dict):
            continue
        if _bare(row.get("symbol")) != _bare(symbol):
            continue
        short = str(row.get("short_code") or "")
        if short in t_codes:
            continue
        side = str(row.get("side") or "")
        if side and side != "buy":
            continue
        if not side and not short:
            continue
        if row.get("terminal") is False:
            return True
    for entry in _STATE.get("sent") or ():
        try:
            s_day, s_sym, s_short = entry
        except (TypeError, ValueError):
            continue
        if s_day != day or _bare(s_sym) != _bare(symbol):
            continue
        if s_short in t_codes:
            continue
        return True
    return False
def _t_opposite_leg_blocked(book, orders, symbol, day, ctx):
    """F5: is a leg pointing the OTHER way already on this name today?
    In-box analogue of the Go cross-account exclusion (intraday_t_live.go:1265-1270,
    tlive_state.go:470-518): two opposite legs on one name at the same time is the
    broker's wash shape, and a single account must not create one either. Direction
    comes from `t_direction` -- the very function the gate uses -- because a second
    formula here would answer a different question than the one being gated.
    An open round on the symbol already trips `t_has_open_leg`; this exists for the
    rows the round book could NOT rebuild (unknown legs), which is exactly the state
    where "no round" does not mean "no leg at the counter".
    """
    try:
        buy, sell = t_direction(PARAMS, ctx)
    except Exception:  # noqa: BLE001 - unreadable direction -> nothing to block
        return False
    if buy == sell:
        return False  # both false: no direction; both true: t_direction never does this
    # Only one direction can be set; map it to the side names the round book uses.
    our_side = "buy" if buy else "sell"
    other = "sell" if buy else "buy"
    t_codes = set(str(v) for v in (PARAMS.get("t_signal_codes") or {}).values())
    for rnd in (book.rounds.values() if book is not None else []):
        if not isinstance(rnd, dict) or str(rnd.get("status") or "") != T_STATE_OPEN:
            continue
        if _bare(rnd.get("symbol")) != _bare(symbol):
            continue
        if day and rnd.get("day") and str(rnd.get("day")) != str(day):
            continue
        first = "buy" if str(rnd.get("direction") or "") == T_DIR_BUY_FIRST else "sell"
        if first != our_side:
            return True
    for row in orders or []:
        if not isinstance(row, dict):
            continue
        if _bare(row.get("symbol")) != _bare(symbol):
            continue
        if str(row.get("short_code") or "") not in t_codes:
            continue
        if str(row.get("side") or "") != other:
            continue
        if row.get("terminal") is False:
            return True
    return False
def _tp_pct_of(day, symbol):
    """F5: the strategy's own take-profit point for this name, from the baked plan.
    Returns None when the cloud baked no plan (or no tp_pct in it): the sell-side
    distance gate then judges the stop line only, which is the fail-closed side.
    """
    plan = _tp_plan_of(day, symbol)
    if not isinstance(plan, dict):
        return None
    return _to_float(plan.get("tp_pct"), None)
def _round_signal_of(symbol, day, side):
    """F5: this round's live, not-yet-sent signal short code for one side, or ''.
    The T leg's candidate-B test (rules_t.t_signal_gate) asks "is there a FRESH
    buy signal on this name that nobody has consumed?". In the carrier the only
    place that knows is the signal loop of the current round, which records its
    live hits in `_STATE["round_signals"]` (see run_round). A short code already
    in `_STATE["sent"]` is NOT fresh: that intent has been placed this session,
    and a second leg on the same verdict is exactly what the gate forbids.
    """
    book = _STATE.get("round_signals") or {}
    if str(book.get("day") or "") != str(day or ""):
        return ""
    entry = (book.get(side) or {}).get(_bare(symbol)) or ""
    if not entry:
        return ""
    if (day, symbol, entry) in (_STATE.get("sent") or ()):
        return ""
    return entry
def _log_t_cost(symbol, ctx, qty):
    """F4 2026-11-25: one line naming the T cost line and the expected spread.
    `required` comes from t_cost_gate's own detail (the fee model + safety
    multiplier), `expected` is the designed pair spread the ctx carries. Both
    numbers are printed on a PASS as well as on a refusal: an open with no cost
    line in the log would be indistinguishable from a gate that is not wired.
    """
    try:
        _ok, _why, detail = t_cost_gate(PARAMS, dict(ctx or {}, t_plan_qty=int(qty or 0)))
    except Exception:  # noqa: BLE001 - readout only, never a decision
        return
    required = (detail or {}).get("required_spread_pct")
    expected = (detail or {}).get("expected_spread_pct")
    if required is None or expected is None:
        return
    _log("t_cost sym=%s %s required=%.2f%% expected=%.2f%%" % (
        symbol, "cost_line_ok" if _ok else "cost_line_not_met",
        float(required), float(expected)))
def _t_base_ctx_inputs(ContextInfo, symbol, day, tick, summary):
    """Per-symbol T readings (same warnings/side effects as old base_ctx)."""
    px = (tick or {}).get("last_price")
    plan_now = _tp_plan_of(day, symbol) or {}
    pre_row = (PARAMS.get("precalc") or {}).get(str(symbol).split(".")[0]) or {}
    # T-TREND-20261208 D3 (8.1 / 7.4 S6): "unknown" never vetoes a T leg
    # (new listings have <20 bars, a missing sector must not freeze T), but a
    # silent pass is worse than a misjudgement -- the whole trend layer can
    # no-op for a day without a single line on the box log. Count every
    # candidate name whose trend or sector reading is unknown/empty and name
    # it in the round summary, so "0 T because the readings never arrived"
    # is distinguishable from "0 T because no setup fired". This is a pure
    # observation write: it cannot change any gate verdict or quantity.
    _trend_reading = (plan_now.get("trend") or {}).get("trend_stock")
    _sector_reading = (plan_now.get("trend") or {}).get("sector_state")
    if _trend_reading in (None, "", "unknown") or _sector_reading in (None, "", "unknown"):
        summary.setdefault("sector_unknown", []).append({
            "code": symbol, "trend": _trend_reading or "none",
            "sector": _sector_reading or "none"})
    # SELL-LEG-GUARD D-3 (2a): "never baked" and "baked but no upstream
    # value" are different defects. Keep fail-closed, but split the reason
    # so the hourly line can tell a missing pregen row from a stale source.
    no_precalc = not pre_row or not (pre_row or {}).get("float_shares")
    turnover_pct = _turnover_pct_of(tick, pre_row)
    if turnover_pct is None:
        if no_precalc:
            _STATE["t_precalc_miss"] = int(_STATE.get("t_precalc_miss") or 0) + 1
        _warn_once("t_turnover:%s" % symbol,
                   "t_turnover_%s sym=%s float_shares=%s amount=%s prev=%s" % (
                       "no_precalc" if no_precalc else "unavailable", symbol,
                       (pre_row or {}).get("float_shares"),
                       (tick or {}).get("amount"), (tick or {}).get("prev_close")))
    vwap_value, vwap_why = (None, "no_tick") if not tick else _vwap_of(tick)
    if vwap_value is None:
        _warn_once("t_vwap:%s" % symbol,
                   "t_vwap_untrusted sym=%s why=%s volume=%s amount=%s last=%s" % (
                       symbol, vwap_why or "-", (tick or {}).get("volume"),
                       (tick or {}).get("amount"), px))
    # F2 2026-11-25: the volume ratio MUST come from the strategic leg's own
    # function -- a second formula would answer a different question than the
    # one the strategic gate already answers, and the two would drift the
    # first time either threshold moves. _ref_and_volume is that function
    # (rules_sizing's pullback + volume gates read the same ratio).
    _ref_px, vol_ratio = _ref_and_volume(ContextInfo, symbol, tick or {})
    # The T layer's per-symbol context: only readings actually resolved above
    # are copied in (None stays None -> rules_t abstains).
    # C2 (2026-12-18): the same effective spread gate as t_round_state; the
    # cost line and the T round judge must read one threshold.
    _t_spread_ctx = {
        "high": (tick or {}).get("high"),
        "low": (tick or {}).get("low"),
        "prev_close": (tick or {}).get("prev_close"),
    }
    return {"plan_now": plan_now, "pre_row": pre_row, "no_precalc": no_precalc,
            "turnover_pct": turnover_pct, "vwap_value": vwap_value, "vol_ratio": vol_ratio, "spread_ctx": _t_spread_ctx}
def _run_t_prepare(ContextInfo, positions, day, moment, orders, deals):
    """Build the T round readings; returns (status, data) with fail-closed early exits."""
    anchor_book = PARAMS.get("t_anchor_book") or {}
    macro = PARAMS.get("t_macro") or {}
    # macro freshness: the outer brain bakes asof_age_sec (it can parse ISO;
    # this sandbox cannot call datetime.fromisoformat -- g2 forbids it). A stale
    # number, or a missing age when a staleness window exists, disables T.
    stale_sec = float(PARAMS.get("t_regime_stale_sec", 900) or 0)
    if stale_sec > 0:
        age = macro.get("asof_age_sec")
        if age is None:
            _warn_once("t_macro_age", "baked T macro has no age: fail closed")
            macro = {}
        elif float(age) > stale_sec:
            _warn_once("t_macro_stale", "baked T macro is stale")
            macro = {}  # fail closed: no T on stale market reading
    # positions with a provable baked anchor; counter qty/cost/can_use are truth,
    # anchor_price/anchor_source come ONLY from the outer brain's baked book.
    pos_view = {}
    for symbol, row in (positions or {}).items():
        head = str(symbol or "").split(".")[0]
        bake = anchor_book.get(head) or anchor_book.get(symbol) or {}
        if not bake:
            continue
        entry = dict(row or {})
        # T1-A 2026-11-17: the counter position row keys the sellable field as
        # `can_use` (hardcoded by _positions), but the ported rules_t._sellable_qty
        # only probes can_use_qty/available_qty/sellable_qty/can_use_volume -- so
        # `can_use` is never found, sellable stays None, and the open/balance/close
        # legs all fail closed (zuo T structurally dead on the box). build_context
        # already renames can_use->can_use_qty on the buy side (:1167); the T side
        # missed it. Fix at the assembly point (one place, ported rules untouched);
        # pos_view is exactly the table rules_t._position_of reads first.
        if entry.get("can_use_qty") is None and entry.get("can_use") is not None:
            entry["can_use_qty"] = entry.get("can_use")
        entry["anchor_price"] = bake.get("anchor_price")
        entry["anchor_source"] = bake.get("anchor_source")
        entry["symbol"] = symbol
        pos_view[symbol] = entry
    if not pos_view:
        return "empty", None
    now_ts = _now_ts()
    hhmm = hhmm_now(moment)
    # T1-B 2026-11-17: holdings_value uses the counter's `market_value` (taken from
    # m_dMarketValue in _positions). The old `price or cost` found neither key on the
    # pos_view row -> silently fell back to COST, so the T position cap was computed
    # on cost basis. Prefer real market value; only fall back to qty*cost when the
    # counter gave no market_value for that row.
    # 2026-11-18 13:1x: on THIS broker neither market_value nor cost is present (both
    # default 0.0), so the sum was 0 and the T leg died on its quota denominator.
    # _holdings_value adds the last-price leg as the final fallback, per symbol.
    # F7 2026-11-25: the same sum, plus WHICH leg produced it (`mv`/`cost`/`last`/
    # `none`) -- the attribution is what the t_denom line below prints.
    holdings_value, holdings_src = _holdings_value_src(
        positions, lambda sym: (_tick_of(ContextInfo, sym) or {}).get("last_price"))
    book = TRoundBook(PARAMS)
    try:
        rebuilt, unknown = book.rebuild_from(
            orders, deals, day, sealed=_STATE.get("t_sealed"))
    except Exception as exc:  # noqa: BLE001 -- rebuild must not take the round down
        _warn_once("t_rebuild", "T rebuild failed: " + repr(exc)[:100])
        return "rebuild_failed", None
    # F5 2026-11-25: publish today's OPEN T legs as money, for the strategic
    # sizing chain (`_t_leg_value`). Written every round -- including the rounds
    # where no leg is open, as explicit zeros -- so a snapshot can never outlive
    # its day: the reader compares the day key and reads a stale one as zero.
    _STATE["t_leg_snapshot"] = _t_leg_values(
        book, day, lambda sym: (_tick_of(ContextInfo, sym) or {}).get("last_price"))
    pending_rows = _pending_buy_rows(orders)
    listed_cov = _listed_days_coverage()
    stop_pct = _discipline_stop_loss_pct()
    return "ok", {
        "macro": macro, "stale_sec": stale_sec, "pos_view": pos_view,
        "now_ts": now_ts, "hhmm": hhmm,
        "holdings_value": holdings_value, "holdings_src": holdings_src,
        "book": book, "rebuilt": rebuilt, "unknown": unknown,
        "pending_rows": pending_rows, "listed_cov": listed_cov,
        "stop_pct": stop_pct,
    }
def _t_macro_market_factor(macro):
    """Pure market factor for the T leg; legacy baked macros fall back once."""
    factor = (macro or {}).get("market_factor")
    if factor is None:
        _warn_once("t_market_factor_fallback",
                   "baked t_macro missing market_factor: fallback to market_scale")
        factor = (macro or {}).get("market_scale")
    return factor
def _run_t(ContextInfo, moment, orders, positions, deals, cash, total, day, summary):
    """LIVE-T-20261116: drive the intraday round-trip (zuo T) layer from the counter.
    Every gate is fail-closed: a missing reading makes the T layer do nothing,
    never invent a value and place an order. Actions go through the SAME _place /
    _cancel convergence points as the strategic legs.
    """
    if not (PARAMS.get("t_enabled") and PARAMS.get("t_signal_codes")):
        return
    # T P0 (2026-12-19): sealed terminal states live only for the same day; a
    # new day drops the whole map before the book is rebuilt.
    if _STATE.get("t_sealed_day") != day:
        _STATE["t_sealed_day"] = day
        _STATE["t_sealed"] = {}
    status, prep = _run_t_prepare(ContextInfo, positions, day, moment, orders, deals)
    if status == "empty":
        _log("t_round anchored=0/missing=%d reason=no_provable_anchor" % len(positions or {}))
        return
    if status != "ok":
        return
    macro = prep["macro"]
    t_market_factor = _t_macro_market_factor(macro)
    stale_sec = prep["stale_sec"]
    pos_view = prep["pos_view"]
    now_ts = prep["now_ts"]
    hhmm = prep["hhmm"]
    holdings_value = prep["holdings_value"]
    holdings_src = prep["holdings_src"]
    book = prep["book"]
    rebuilt = prep["rebuilt"]
    unknown = prep["unknown"]
    pending_rows = prep["pending_rows"]
    listed_cov = prep["listed_cov"]
    stop_pct = prep["stop_pct"]
    t_actions = {"open": 0, "balance": 0, "cancel": 0, "close": 0, "hold": 0}
    t_skips = {}
    # T-EQUITY-FALLBACK 2026-11-17: counter equity first, else a fresh baked
    # total_asset; only feeds the T ctx, strategic sizing is untouched.
    t_total, t_total_src = _t_equity_basis_src(total, macro, stale_sec)
    _log("t_denom equity=%s holdings=%.0f src=%s/%s" % (
        "none" if t_total is None else "%.0f" % t_total, holdings_value,
        t_total_src, holdings_src))
    # Build the per-symbol base T context used by the T leg below.
    def base_ctx(symbol):
        row = pos_view.get(symbol) or {}
        tick = _tick_of(ContextInfo, symbol)
        px = (tick or {}).get("last_price")
        _r = _t_base_ctx_inputs(ContextInfo, symbol, day, tick, summary)
        plan_now = _r["plan_now"]
        pre_row = _r["pre_row"]
        _t_spread_ctx = _r["spread_ctx"]
        vwap_value = _r["vwap_value"]
        c = {
            "symbol": symbol, "day": day, "hhmm": hhmm, "now_ts": now_ts,
            "trading_day": True,
            "last_price": px, "position_qty": (row or {}).get("qty"),
            "vwap": vwap_value,
            "turnover_pct": _r["turnover_pct"],
            "_turnover_no_precalc": bool(_r["no_precalc"]),
            "float_mcap_yi": _float_mcap_yi_of(tick, pre_row),
            "volume": (tick or {}).get("volume"),
            "amount": (tick or {}).get("amount"),
            "prev_close": (tick or {}).get("prev_close"),
            "high": (tick or {}).get("high"),
            "low": (tick or {}).get("low"),
            "volume_ratio": _r["vol_ratio"],
            "available_cash": cash, "total_asset": t_total,
            "holdings_value": holdings_value, "positions_live": pos_view,
            "market_factor": t_market_factor,
            "market_scale": macro.get("market_scale"),
            "index_change_pct": macro.get("index_change_pct"),
            "market_state": macro.get("market_state"),
            "market_state_age_sec": macro.get("market_state_age_sec"),
            "trend_stock": (plan_now.get("trend") or {}).get("trend_stock") if plan_now else None,
            "sector": (plan_now.get("trend") or {}).get("sector") if plan_now else None,
            "sector_state": (plan_now.get("trend") or {}).get("sector_state") if plan_now else None,
            "pool": (plan_now.get("trend") or {}).get("pool") if plan_now else None,
            "pool_action": (plan_now.get("trend") or {}).get("pool_action") if plan_now else None,
            "hold_only": bool((plan_now or {}).get("hold_only")),
            "initial_capital": float(PARAMS.get("initial_capital", 0) or 0),
            "t_has_open_leg": bool(book.open_for(symbol, day)),
            "listed_days": (pre_row or {}).get("listed_days"),
            "listed_days_coverage_pct": listed_cov,
            "expected_spread_pct": _t_effective_spread(PARAMS, _t_spread_ctx),
            "orders_today": orders,
            "fills_today": deals,
            "strategic_busy": _strategic_busy_for(orders, symbol, day),
            "discipline_stop_loss_pct": stop_pct,
            "discipline_take_profit_pct": _tp_pct_of(day, symbol),
        }
        c["opposite_leg_blocked"] = _t_opposite_leg_blocked(book, orders, symbol, day, c)
        c["fresh_buy_signal_id"] = _round_signal_of(symbol, day, "buy")
        c["active_sell_verdict"] = bool(_round_signal_of(symbol, day, "sell"))
        # STRATEGY-VETO-T 2026-12-23: read the day's computed buy set (buy_syms),
        # not _round_signal_of (it returns empty once the signal is sent).
        _live = _STATE.get("live") or {}
        c["active_buy_verdict"] = bool(
            _bare(symbol) in (_live.get("buy_syms") or set()))
        c["strategic_room"] = _strategic_room_of(c, positions, pending_rows)
        return c
    # (a) in-flight rounds first: reconcile / pair / close (never stack a new leg)
    for rnd in list(book.rounds.values()):
        if str(rnd.get("status")) != T_STATE_OPEN:
            continue
        symbol = rnd.get("symbol") or ""
        if symbol not in pos_view:
            continue  # no provable anchor baked -> hands off
        # F1 2026-11-25: `context_for` must wrap the WHOLE ctx, not just
        # positions_live. The old form overwrote positions_live with a dict of
        # book readings, so the in-flight branch handed t_round_state a
        # positions table that was not a positions table.
        ctx = book.context_for(base_ctx(symbol), symbol)
        try:
            act = t_round_state(PARAMS, ctx, rnd)
        except Exception as exc:  # noqa: BLE001
            _warn_once("t_round_state", "round decision failed: " + repr(exc)[:100])
            continue
        _apply_t_action(ContextInfo, act, rnd, symbol, day, summary,
                        t_actions, t_skips, book=book,
                        cash=cash, total=t_total)
    # (b) then new legs on holdings with no round in flight
    for symbol, row in pos_view.items():
        if book.open_for(symbol, day):
            continue
        # F1 2026-11-25 (the highest-priority item in the plan): the new-leg
        # branch used the BARE base_ctx. Two caps died silently because of it --
        # `t_rounds_used` was absent, so t_max_rounds=1 never counted a round
        # (unlimited rounds per name per day), and `t_frozen_cash` was absent, so
        # t_open_qty refused every buy leg with
        # strategic_room_or_frozen_cash_unavailable. context_for supplies the
        # book's facts; base_ctx supplies the market's.
        ctx = book.context_for(base_ctx(symbol), symbol)
        try:
            act = t_round_state(PARAMS, ctx, None)
        except Exception as exc:  # noqa: BLE001
            _warn_once("t_round_state_open", "open decision failed: " + repr(exc)[:100])
            continue
        if _t_action_kind(act.get("action")) == "hold":
            t_actions["hold"] += 1
            why = str(act.get("reason") or "hold")
            t_skips[why] = t_skips.get(why, 0) + 1
            continue
        # F4 2026-11-25: name the cost line on EVERY open decision, not only on
        # a refusal. With the current numbers (2% designed pair spread vs a
        # ~0.26% cost line) this gate essentially always passes -- which is
        # correct, and exactly why "the gate is passing" and "the gate was never
        # wired" must not look the same in the log. t_cost_gate is pure, so
        # re-running it here on the same ctx + the chosen qty adds no state.
        _log_t_cost(symbol, ctx, act.get("qty"))
        _apply_t_action(ContextInfo, act, None, symbol, day, summary,
                        t_actions, t_skips, book=book,
                        cash=cash, total=t_total)
    # one bounded log line per round, ASCII only (GBK console safety)
    # F6 2026-11-25: `anchored/missing` -- how many holdings carried a provable
    # baked anchor out of how many the counter reported. `missing>0` with
    # `anchored=0` is the "no T leg at all" shape, and it is now visible on the
    # same line as the actions instead of only in the early-return branch.
    _log("t_round actions=%s anchored=%d/missing=%d skips=%s rebuilt=%d unknown=%d" % (
        ",".join("%s=%d" % (k, v) for k, v in sorted(t_actions.items())),
        len(pos_view), max(0, len(positions or {}) - len(pos_view)),
        ",".join("%s=%d" % (k, v) for k, v in sorted(t_skips.items())[:6]),
        len(rebuilt), len(unknown)))
def _t_action_kind(action):
    """Map rules_t ACTION_* vocabulary and short aliases to one kind (T P0).
    Pure and IO-free: hold/None -> hold, open_leg/open -> open,
    balance_leg/balance -> balance, close_out/close -> close,
    cancel_stale/cancel -> cancel; anything else -> None (unknown_action).
    """
    name = str(action or "")
    if name in ("", "hold"):
        return "hold"
    if name in ("open_leg", "open"):
        return "open"
    if name in ("balance_leg", "balance"):
        return "balance"
    if name in ("close_out", "close"):
        return "close"
    if name in ("cancel_stale", "cancel"):
        return "cancel"
    return None
def _t_seal_round(book, rnd, terminal, reason, t_skips):
    """Seal one T round in the book and remember it for same-day rebuilds."""
    if book is None or not isinstance(rnd, dict):
        return False
    rid = str(rnd.get("id") or "")
    if not rid:
        return False
    try:
        ok, why = book.seal(rid, terminal, reason)
    except Exception as exc:  # noqa: BLE001 -- a seal failure must never raise
        t_skips["seal_failed"] = t_skips.get("seal_failed", 0) + 1
        return False
    if not ok:
        if why:
            t_skips[why] = t_skips.get(why, 0) + 1
        return False
    sealed = _STATE.setdefault("t_sealed", {})
    sealed[rid] = {"terminal": terminal, "reason": reason,
                   "day": str(rnd.get("day") or "")}
    return True
def _t_cancel_order_id(detail):
    """Extract the order id from every cancel detail shape the rules emit."""
    if not isinstance(detail, dict):
        return ""
    order = detail.get("order")
    if isinstance(order, dict):
        oid = order.get("order_id")
        if oid:
            return str(oid)
    oid = detail.get("order_id")
    if oid:
        return str(oid)
    orders = detail.get("orders")
    if isinstance(orders, (list, tuple)) and orders and isinstance(orders[0], dict):
        oid = orders[0].get("order_id")
        if oid:
            return str(oid)
    return ""
def _t_close_resend_allowed(symbol, short):
    """Whether a close order may be re-sent after a cancelled prior ticket.
    Allowed only when the counter proves every row of this short code is
    terminal with zero fill; a live row, any fill, or an unreadable table
    refuses (fail-closed).
    """
    rows, ok = _live_orders()
    if not ok:
        return False
    matched = [row for row in (rows or [])
               if isinstance(row, dict) and str(row.get("short_code") or "") == short]
    if not matched:
        return False
    traded_total = 0.0
    for row in matched:
        traded_total += _to_float(row.get("traded"), 0.0) or 0.0
        if row.get("terminal") is False and not bool(row.get("cancel_like")):
            return False
    if traded_total > 0.0:
        return False
    return any(bool(row.get("cancel_like")) for row in matched)
def _apply_t_action(ContextInfo, act, rnd, symbol, day, summary, t_actions,
                    t_skips, book=None, cash=None, total=None):
    """Translate one t_round_state decision into the shared place/cancel exit.
    T P0 (2026-12-19): actions arrive in rules_t's long vocabulary; close_out
    is either a real order (detail.close_order=True) or seal-only; hold with a
    terminal seals the round first. `book` is optional so old callers and unit
    tests without a ledger keep working.
    """
    action = act.get("action")
    kind = _t_action_kind(action)
    if kind == "hold":
        if act.get("terminal") and rnd is not None:
            _t_seal_round(book, rnd, str(act.get("terminal")),
                          str(act.get("reason") or "hold"), t_skips)
        t_actions["hold"] += 1
        why = str(act.get("reason") or "hold")
        t_skips[why] = t_skips.get(why, 0) + 1
        return
    if kind == "cancel":
        detail = act.get("detail") or {}
        oid = _t_cancel_order_id(detail)
        if not oid:
            t_skips["cancel_no_order_id"] = t_skips.get("cancel_no_order_id", 0) + 1
            return
        ok, why = _cancel(ContextInfo, oid)
        if ok:
            t_actions["cancel"] += 1
            summary["cancelled"].append(str(oid))
        else:
            t_skips[why] = t_skips.get(why, 0) + 1
        return
    if kind in ("open", "balance", "close"):
        detail = act.get("detail") or {}
        if not isinstance(detail, dict):
            detail = {}
        if kind == "close" and not bool(detail.get("close_order")):
            terminal = str(act.get("terminal") or T_STATE_UNWOUND)
            reason = str(act.get("reason") or "close_out")
            if rnd is not None:
                _t_seal_round(book, rnd, terminal, reason, t_skips)
            t_actions["close"] += 1
            return
        side = act.get("side") or detail.get("side")
        qty = int(act.get("qty") or detail.get("qty") or 0)
        short = act.get("short_code") or detail.get("short_code") or ""
        if not side or qty <= 0 or not short:
            t_skips["incomplete_action"] = t_skips.get("incomplete_action", 0) + 1
            return
        if (day, symbol, short) in _STATE["sent"]:
            resend = False
            if kind == "close":
                resend = _t_close_resend_allowed(symbol, short)
            if not resend:
                t_skips["already_sent"] = t_skips.get("already_sent", 0) + 1
                return
        tick = _tick_of(ContextInfo, symbol)
        px = (tick or {}).get("last_price")
        if px is None or px <= 0:
            t_skips["no_price"] = t_skips.get("no_price", 0) + 1
            return
        # EXEC-PRICE-POLICY 2026-12-25: one fresh tick drives every T action
        # (open/balance/close, buy or sell); sell keeps the board band clamp,
        # buy re-checks cash/amount cap against the final exec amount.
        if PARAMS.get("exec_price_policy_enabled"):
            _fresh = _fresh_tick_of(ContextInfo, symbol)
            _t_ctx = {"day": day, "prev_close": (tick or {}).get("prev_close")}
            sig = {"symbol": symbol, "side": side, "qty": qty,
                   "price": float(px), "amount": float(px) * qty,
                   "short_code": short}
            sig, _px_ok, _px_why = _exec_price_at_placement(
                PARAMS, symbol, side, "t_%s" % str(kind), sig, _t_ctx, _fresh)
            if not _px_ok:
                t_skips[_px_why] = t_skips.get(_px_why, 0) + 1
                return
            if side == "sell":
                _clamped, _lsrc = _clamp_sell_price(
                    ContextInfo, symbol, sig.get("price"),
                    {"day": day, "prev_close": (tick or {}).get("prev_close")})
                if _clamped is None:
                    t_skips["sell_limit_unknown"] = t_skips.get("sell_limit_unknown", 0) + 1
                    return
                if abs(_clamped - float(sig.get("price") or 0.0)) > 0.0001:
                    sig = dict(sig)
                    sig["price"] = float(_clamped)
                    sig["amount"] = round(
                        float(sig.get("qty") or 0.0) * float(_clamped), 2)
            elif side == "buy":
                _exec_ctx = {"available_cash": cash, "total_asset": total}
                if not rule_cash_ok(PARAMS, _exec_ctx, sig.get("amount")):
                    t_skips["exec_cash_cap"] = t_skips.get("exec_cash_cap", 0) + 1
                    return
                if not rule_amount_cap_ok(PARAMS, sig.get("amount")):
                    t_skips["exec_amount_cap"] = t_skips.get("exec_amount_cap", 0) + 1
                    return
            _issue_permit("t_leg", _PERMIT_CALLER["t_leg"], day, _admit_account(), sig, kind=kind)
            ok, why = _place(ContextInfo, sig)
            if ok:
                t_actions[kind] += 1
                _STATE["sent"].add((day, symbol, short))
                summary["placed"].append(short)
            else:
                t_skips[why] = t_skips.get(why, 0) + 1
            return
        # SELL-PRICE-REFRESH 2026-12-23: T sell legs refresh live and clamp the band.
        if side == "sell" and PARAMS.get("sell_price_refresh_enabled"):
            _fresh = _fresh_tick_of(ContextInfo, symbol)
            _px, _ok, _why, _dev = _sell_price_refresh(
                PARAMS, px, _fresh.get("last_price"))
            if not _ok:
                t_skips[_why] = t_skips.get(_why, 0) + 1
                return
            _clamped, _lsrc = _clamp_sell_price(
                ContextInfo, symbol, _px,
                {"day": day, "prev_close": (tick or {}).get("prev_close")})
            if _clamped is None:
                t_skips["sell_limit_unknown"] = t_skips.get("sell_limit_unknown", 0) + 1
                return
            px = _clamped
        sig = {"symbol": symbol, "side": side, "qty": qty,
               "price": float(px), "amount": float(px) * qty, "short_code": short}
        _issue_permit("t_leg", _PERMIT_CALLER["t_leg"], day, _admit_account(), sig, kind=kind)
        ok, why = _place(ContextInfo, sig)
        if ok:
            t_actions[kind] += 1
            _STATE["sent"].add((day, symbol, short))
            summary["placed"].append(short)
        else:
            t_skips[why] = t_skips.get(why, 0) + 1
        return
    t_skips["unknown_action"] = t_skips.get("unknown_action", 0) + 1
# ---------------------------------------------------------------------------
# NSHAPE-EVENT-QUANT 2026-12-24 P0/P1 helpers (read-only readouts + on-demand
# minute MACD + cross-section observation). All are additive: switches default
# 0 and the legacy paths stay byte-equivalent.
# ---------------------------------------------------------------------------
def _rule_state_note(summary, kind, ctx):
    """Aggregate n_shape D1/MACD state verdicts for the round readout line."""
    if kind != "n_shape" or not isinstance(ctx, dict):
        return
    try:
        bucket = summary.setdefault("rule_state", {}).setdefault("n_shape", {})
        bucket["total"] = int(bucket.get("total") or 0) + 1
        state = str(ctx.get("_n_shape_state") or "not_evaluated")
        if state not in ("positive", "neutral", "negative", "pending", "absent"):
            state = "not_evaluated"
        bucket[state] = int(bucket.get(state) or 0) + 1
        macd = str(ctx.get("_n_shape_macd_state") or "absent")
        if macd == "present":
            macd = "present"
        elif macd == "insufficient":
            macd = "insufficient"
        else:
            macd = "absent"
        _key = "macd_" + macd
        bucket[_key] = int(bucket.get(_key) or 0) + 1
        _fail = ctx.get("_n_shape_signal_fail")
        if _fail:
            _info = ctx.get("_n_shape_signal_fail_info")
            if not isinstance(_info, dict):
                _info = {}
            _frow = {
                "reason": str(_info.get("reason") or _fail),
                "symbol": str(_info.get("symbol") or ctx.get("symbol") or ""),
                "price": _info.get("price"),
                "one_lot_cost": _info.get("one_lot_cost"),
                "ladder_buy_amount": _info.get("ladder_buy_amount"),
            }
            if _info.get("max_order_amount") is not None:
                _frow["max_order_amount"] = _info.get("max_order_amount")
            summary.setdefault("ns_signal_fail", []).append(_frow)
    except Exception:  # noqa: BLE001 - readout only, never blocks trading
        pass
def _ns_gate_reason_key(reason):
    """Collapse parameterized reasons into stable fixed-order counters."""
    text = str(reason or "")
    if text.startswith("confirm_rounds_"):
        return "confirm_rounds"
    if text.startswith("confirm_span_"):
        return "confirm_span"
    if text.startswith("vwap_premium_"):
        return "vwap_premium"
    if text.startswith("buy_retry_"):
        return "buy_retry"
    return text
def _ns_buy_gate_note(summary, signal, reason):
    """Count one n_shape buy-chain skip reason (never enters round_skips)."""
    if not isinstance(signal, dict) or signal.get("kind") != "n_shape":
        return
    if signal.get("side") != "buy":
        return
    try:
        key = _ns_gate_reason_key(reason)
        if not key:
            return
        table = summary.setdefault("ns_buy_gates", {})
        table[key] = int(table.get(key) or 0) + 1
    except Exception:  # noqa: BLE001 - readout only
        pass
def _ns_buy_gate_note_last(summary, signal, mark):
    """Count the skip rows appended since `mark` by one buy-chain stage."""
    try:
        rows = summary.get("skipped") or []
        for index in range(int(mark), len(rows)):
            row = rows[index]
            if isinstance(row, dict):
                _ns_buy_gate_note(summary, signal, row.get("reason"))
    except Exception:  # noqa: BLE001 - readout only
        pass
# ---------------------------------------------------------------------------
# MINUTE-MACD-OBSERVE 2026-12-24: generic cross-tactic minute MACD observation.
#
# Observation-only helpers. Every switch defaults off; state is isolated from
# n_shape D4 (own cache, budget, log ledger and injection slot). Pure ASCII.
# ---------------------------------------------------------------------------
_MMACD_OBS_PARAM_KEYS = (
    "minute_macd_observe_enabled",
    "minute_macd_observe_kinds",
    "minute_macd_observe_consume_kinds",
    "minute_macd_observe_fast",
    "minute_macd_observe_slow",
    "minute_macd_observe_signal",
    "minute_macd_observe_window_bars",
    "minute_macd_observe_min_bars",
    "minute_macd_observe_cache_ttl_sec",
    "minute_macd_observe_insufficient_ttl_sec",
    "minute_macd_observe_fetch_count",
    "minute_macd_observe_prev_day_seed",
    "minute_macd_observe_max_codes_per_round",
)
def _mmacd_obs_num(value):
    """Coerce a reading to float; bool/str/None are refused like _ns_num."""
    if isinstance(value, bool):
        return None
    if isinstance(value, int):
        try:
            return float(value)
        except Exception:  # noqa: BLE001 - overflow means not a reading
            return None
    if isinstance(value, float):
        return value
    return None
def _mmacd_obs_ema(values, n):
    """Exponential moving average matching the ported n_shape formula."""
    out = [None] * len(values)
    if n <= 0 or len(values) < n:
        return out
    seed = 0.0
    for i in range(n):
        seed += values[i]
    out[n - 1] = seed / float(n)
    k = 2.0 / float(n + 1)
    for i in range(n, len(values)):
        out[i] = values[i] * k + out[i - 1] * (1.0 - k)
    return out
def _mmacd_obs_calc(closes, fast, slow, signal):
    """Pure MACD mirroring _ns_macd but returning dif/dea/hist keys.
    Returns None when parameters are invalid, fewer than slow-1+signal bars
    are available, or any close is not a finite number. Never guesses zero.
    """
    if not isinstance(closes, (list, tuple)):
        return None
    try:
        fast = int(fast)
        slow = int(slow)
        signal = int(signal)
    except (TypeError, ValueError, OverflowError):
        return None
    if fast <= 0 or slow <= 0 or signal <= 0 or fast >= slow:
        return None
    if len(closes) < slow - 1 + signal:
        return None
    values = []
    for item in closes:
        num = _mmacd_obs_num(item)
        if num is None or not math.isfinite(num):
            return None
        values.append(num)
    ema_fast = _mmacd_obs_ema(values, fast)
    ema_slow = _mmacd_obs_ema(values, slow)
    start = slow - 1
    size = len(values)
    dif = [None] * size
    dea = [None] * size
    for i in range(start, size):
        dif[i] = ema_fast[i] - ema_slow[i]
    dea_start = start + signal - 1
    seed = 0.0
    for i in range(signal):
        seed += dif[start + i]
    dea[dea_start] = seed / float(signal)
    k = 2.0 / float(signal + 1)
    for i in range(dea_start + 1, size):
        dea[i] = dif[i] * k + dea[i - 1] * (1.0 - k)
    last = size - 1
    return {"dif": dif[last], "dea": dea[last],
            "hist": 2.0 * (dif[last] - dea[last])}
def _mmacd_obs_series(rows, day, moment, window, prev_seed):
    """Generic 5m close series with closed-bucket cutoff and prev-day seed.
    Extracted from the n_shape series helper without n_shape state. Returns
    (closes, meta); meta keys are fixed: bars_today, bars_prev, prev_day,
    last_bar, last_label, prev_used.
    """
    day = str(day or "")
    now_min = None
    try:
        hhmm = hhmm_now(moment)
        parts = hhmm.split(":")
        now_min = int(parts[0]) * 60 + int(parts[1])
    except Exception:  # noqa: BLE001 - no clock means no cutoff
        # Missing clock disables the time cutoff instead of guessing a wall clock.
        now_min = None
    cutoff = (now_min // 5) * 5 if now_min is not None else None
    today_rows = []
    dated = {}
    for row in rows or []:
        if not isinstance(row, dict):
            continue
        row_day, _row_min = _minute_bars_parse_ts(row.get("ts"))
        if row_day is None:
            continue
        if row_day == "" or row_day == day:
            today_rows.append(row)
        if row_day != "" and day and row_day < day:
            dated.setdefault(row_day, []).append(row)
    def _bar_end_min(label):
        try:
            hh, mm = str(label).split(":")
            return int(hh) * 60 + int(mm)
        except Exception:  # noqa: BLE001 - malformed label drops out below
            return None
    today_bars = _minute_bars_aggregate_5m(today_rows, day) if today_rows else []
    if cutoff is not None:
        today_bars = [bar for bar in today_bars
                      if _bar_end_min(bar[0]) is not None
                      and _bar_end_min(bar[0]) <= cutoff]
    prev_bars = []
    prev_day = ""
    prev_used = False
    seed_on = False
    try:
        seed_on = int(_to_float(prev_seed, 0.0) or 0.0) != 0
    except Exception:  # noqa: BLE001 - unrecognized value means no seed
        seed_on = False
    if seed_on and dated:
        candidate = max(dated.keys())
        cand_bars = _minute_bars_aggregate_5m(dated.get(candidate) or [], candidate)
        if len(cand_bars) == 48:
            prev_bars = cand_bars
            prev_day = candidate
            prev_used = True
    # Concatenate optional previous-day seed bars with today's closed buckets.
    all_bars = list(prev_bars) + list(today_bars)
    win = int(_to_float(window, 0.0) or 0.0)
    if win > 0 and len(all_bars) > win:
        tail = all_bars[-win:]
    else:
        tail = all_bars
    closes = [bar[4] for bar in tail
              if isinstance(bar, (list, tuple)) and len(bar) >= 5]
    if not tail:
        tail_today = 0
        tail_prev = 0
    elif len(today_bars) >= len(tail):
        tail_today = len(tail)
        tail_prev = 0
    else:
        tail_today = len(today_bars)
        tail_prev = len(tail) - len(today_bars)
    last_bar = tail[-1] if tail else None
    last_label = str(last_bar[0]) if last_bar is not None else "-"
    meta = {
        "bars_today": tail_today,
        "bars_prev": tail_prev,
        "prev_day": prev_day if prev_used else "",
        "last_bar": last_bar,
        "last_label": last_label,
        "prev_used": prev_used,
    }
    return closes, meta
def _mmacd_obs_enabled():
    """True only when the generic observation master switch is 1."""
    try:
        return int(_to_float(PARAMS.get("minute_macd_observe_enabled"), 0.0) or 0.0) == 1
    except Exception:  # noqa: BLE001
        return False
def _mmacd_obs_kind_enabled(kind, consume=False):
    """True when master switch is on and kind is listed in the chosen allowlist."""
    try:
        if not _mmacd_obs_enabled():
            return False
        if not isinstance(kind, str) or not kind.strip():
            return False
        if consume:
            raw = PARAMS.get("minute_macd_observe_consume_kinds")
        else:
            raw = PARAMS.get("minute_macd_observe_kinds")
        if not isinstance(raw, (list, tuple)):
            return False
        target = kind.strip()
        for item in raw:
            if not isinstance(item, str):
                continue
            name = item.strip()
            if name and name == target:
                return True
        return False
    except Exception:  # noqa: BLE001
        return False
def _mmacd_obs_candidate(ctx):
    """Generic pre-screen: dict ctx, bars list len>=2, finite last_price>0."""
    try:
        if not isinstance(ctx, dict):
            return False
        bars = ctx.get("bars")
        if not isinstance(bars, list) or len(bars) < 2:
            return False
        price = _mmacd_obs_num(ctx.get("last_price"))
        if price is None or not math.isfinite(price) or price <= 0.0:
            return False
        return True
    except Exception:  # noqa: BLE001
        return False
def _mmacd_obs_consume(kind, ctx):
    """Phase-1 consume entry: returns three finite values or None (fail-closed)."""
    try:
        if not _mmacd_obs_kind_enabled(kind, consume=True):
            return None
        if not isinstance(ctx, dict):
            return None
        obs = ctx.get("_mmacd_obs")
        if not isinstance(obs, dict):
            return None
        if obs.get("kind") != kind or obs.get("state") != "ok":
            return None
        out = {}
        for key in ("dif", "dea", "hist"):
            num = _mmacd_obs_num(obs.get(key))
            if num is None or not math.isfinite(num):
                return None
            out[key] = num
        return out
    except Exception:  # noqa: BLE001
        return None
def _mmacd_obs_subscribe(ContextInfo, symbol, day):
    """Subscribe one candidate on 1m once per day; failures swallowed."""
    try:
        if not symbol:
            return False
        _whole, per, _api = _subscribe_fns(ContextInfo)
        if not callable(per):
            return False
        day = str(day or "")
        done = _STATE.setdefault("subbed_1m_today", {})
        if done.get("day") != day:
            done.clear()
            done["day"] = day
        return _subscribe_1m_symbol(ContextInfo, symbol, done, per)
    except Exception:  # noqa: BLE001 - subscription is best effort only
        return False
def _mmacd_obs_log(day, kind, symbol, state, bars, macd, meta):
    """Log one observation state line, deduped per (day, kind, symbol, state)."""
    try:
        day = str(day or "")
        if _STATE.get("minute_macd_obs_log_day") != day:
            _STATE["minute_macd_obs_log_day"] = day
            _STATE["minute_macd_obs_logged"] = set()
        logged = _STATE.get("minute_macd_obs_logged")
        if not isinstance(logged, set):
            logged = set()
            _STATE["minute_macd_obs_logged"] = logged
        key = "%s|%s|%s|%s" % (day, str(kind), str(symbol), str(state))
        if key in logged:
            return
        logged.add(key)
        vals = []
        for name in ("dif", "dea", "hist"):
            raw = macd.get(name) if isinstance(macd, dict) else None
            text = "-"
            if raw is not None:
                try:
                    num = float(raw)
                    if math.isfinite(num):
                        text = "%.4f" % num
                except Exception:  # noqa: BLE001 - bad value logs as dash
                    text = "-"
            vals.append(text)
        short = str(symbol).split(".")[0]
        m = meta if isinstance(meta, dict) else {}
        pd = str(m.get("prev_day") or "-") or "-"
        ll = str(m.get("last_label") or "-") or "-"
        src = str(m.get("src") or "none") or "none"
        try:
            bars_n = int(bars or 0)
        except Exception:  # noqa: BLE001
            bars_n = 0
        try:
            bars_today = int(_to_float(m.get("bars_today"), 0.0) or 0.0)
        except Exception:  # noqa: BLE001
            bars_today = 0
        try:
            bars_prev = int(_to_float(m.get("bars_prev"), 0.0) or 0.0)
        except Exception:  # noqa: BLE001
            bars_prev = 0
        _log("mmacd_obs kind=%s symbol=%s state=%s dif=%s dea=%s hist=%s bars=%d bars_today=%d bars_prev=%d prev_day=%s last=%s src=%s" % (
            str(kind), short, str(state), vals[0], vals[1], vals[2], bars_n,
            bars_today, bars_prev, pd, ll, src))
    except Exception:  # noqa: BLE001 - diagnosis only
        pass
def _mmacd_obs_absent_flat():
    """Canonical flat absent result (no numbers, counts zero, src none)."""
    return {"state": "absent", "dif": None, "dea": None, "hist": None,
            "bars": 0, "bars_today": 0, "bars_prev": 0, "prev_day": "",
            "last_label": "-", "src": "none", "cache_hit": False,
            "fetched": False}
def _mmacd_obs_ctx_view(kind, result):
    """Build the ctx injection view; non-ok states always carry null values."""
    state_val = str(result.get("state") or "absent")
    if state_val not in ("ok", "insufficient", "absent", "budget"):
        state_val = "absent"
    if state_val == "ok":
        dif = result.get("dif")
        dea = result.get("dea")
        hist = result.get("hist")
    else:
        dif = None
        dea = None
        hist = None
    try:
        bar_total = int(result.get("bars") or 0)
        bars_today = int(result.get("bars_today") or 0)
        bars_prev = int(result.get("bars_prev") or 0)
    except Exception:  # noqa: BLE001
        bar_total = bars_today = bars_prev = 0
    return {"kind": kind, "state": state_val, "dif": dif, "dea": dea,
            "hist": hist, "bars": bar_total, "bars_today": bars_today,
            "bars_prev": bars_prev,
            "prev_day": str(result.get("prev_day") or ""),
            "last_label": str(result.get("last_label") or "-"),
            "src": str(result.get("src") or "none")}
def _mmacd_obs_summary_update(summary, kind, symbol, result):
    """Accumulate one observation into summary; raises on malformed shape."""
    if not isinstance(summary, dict) or not isinstance(result, dict):
        raise TypeError("mmacd_obs summary input invalid")
    bucket = summary.get("mmacd_obs")
    if bucket is None:
        bucket = {"total": 0, "ok": 0, "insufficient": 0, "absent": 0,
                  "budget": 0, "cache_hit": 0, "fetch": 0,
                  "kinds": {}, "rows": []}
        summary["mmacd_obs"] = bucket
    if not isinstance(bucket, dict):
        raise TypeError("mmacd_obs bucket not dict")
    for key in ("total", "ok", "insufficient", "absent", "budget",
                "cache_hit", "fetch"):
        if key not in bucket:
            bucket[key] = 0
    if not isinstance(bucket.get("kinds"), dict):
        raise TypeError("mmacd_obs kinds not dict")
    if not isinstance(bucket.get("rows"), list):
        raise TypeError("mmacd_obs rows not list")
    state = str(result.get("state") or "absent")
    if state not in ("ok", "insufficient", "absent", "budget"):
        state = "absent"
    bucket["total"] = int(bucket.get("total") or 0) + 1
    bucket[state] = int(bucket.get(state) or 0) + 1
    if result.get("cache_hit"):
        bucket["cache_hit"] = int(bucket.get("cache_hit") or 0) + 1
    if result.get("fetched"):
        bucket["fetch"] = int(bucket.get("fetch") or 0) + 1
    bucket["kinds"][kind] = int(bucket["kinds"].get(kind) or 0) + 1
    if len(bucket["rows"]) < 32:
        bucket["rows"].append({"kind": kind, "symbol": symbol, "state": state})
    return True
def _mmacd_obs_read(ContextInfo, kind, symbol, moment, budget):
    """Read cached or fresh minute MACD for the generic observation sink.
    Returns a flat dict, or None when an unexpected error happened (caller
    maps None to absent). Invalid parameters fail closed as insufficient
    before touching any cache container or budget. Budget rejection logs
    state=budget and never creates the day container.
    """
    try:
        day = day_key(moment)
        now_ts = _now_ts()
        fast = int(_to_float(PARAMS.get("minute_macd_observe_fast"), 0.0) or 0.0)
        slow = int(_to_float(PARAMS.get("minute_macd_observe_slow"), 0.0) or 0.0)
        signal = int(_to_float(PARAMS.get("minute_macd_observe_signal"), 0.0) or 0.0)
        window_bars = int(_to_float(PARAMS.get("minute_macd_observe_window_bars"), 0.0) or 0.0)
        min_bars = int(_to_float(PARAMS.get("minute_macd_observe_min_bars"), 0.0) or 0.0)
        fetch_count = int(_to_float(PARAMS.get("minute_macd_observe_fetch_count"), 0.0) or 0.0)
        cache_ttl = _to_float(PARAMS.get("minute_macd_observe_cache_ttl_sec"), 0.0)
        insuff_ttl = _to_float(PARAMS.get("minute_macd_observe_insufficient_ttl_sec"), 0.0)
        prev_seed = _to_float(PARAMS.get("minute_macd_observe_prev_day_seed"), 1.0)
        zero_meta = {"bars_today": 0, "bars_prev": 0, "prev_day": "",
                     "last_label": "-", "src": "none"}
        if (fast <= 0 or slow <= 0 or signal <= 0 or fast >= slow
                or window_bars <= 0 or min_bars <= 0 or fetch_count <= 0):
            _warn_once("mmacd_obs_params", "minute macd observe invalid params")
            _mmacd_obs_log(day, kind, symbol, "insufficient", 0, None, zero_meta)
            return {"state": "insufficient", "dif": None, "dea": None,
                    "hist": None, "bars": 0, "bars_today": 0, "bars_prev": 0,
                    "prev_day": "", "last_label": "-", "src": "none",
                    "cache_hit": False, "fetched": False}
        # Cache lookup only; never create the day container before a write.
        cache = _STATE.get("minute_macd_obs_cache")
        item = None
        if (isinstance(cache, dict) and cache.get("day") == day
                and isinstance(cache.get("items"), dict)):
            item = cache["items"].get(symbol)
        if isinstance(item, dict) and item.get("state") in ("ok", "insufficient"):
            ttl = cache_ttl if item.get("state") == "ok" else insuff_ttl
            hit_ok = (ttl is not None and ttl > 0.0
                      and now_ts - _to_float(item.get("at"), 0.0) < ttl)
            values = None
            if hit_ok and item.get("state") == "ok":
                macd_item = item.get("macd")
                if isinstance(macd_item, dict):
                    values = {}
                    for name in ("dif", "dea", "hist"):
                        num = _mmacd_obs_num(macd_item.get(name))
                        if num is None or not math.isfinite(num):
                            hit_ok = False
                            values = None
                            break
                        values[name] = num
                else:
                    hit_ok = False
            if hit_ok:
                return {
                    "state": str(item.get("state")),
                    "dif": values.get("dif") if values else None,
                    "dea": values.get("dea") if values else None,
                    "hist": values.get("hist") if values else None,
                    "bars": int(_to_float(item.get("bars"), 0.0) or 0.0),
                    "bars_today": int(_to_float(item.get("bars_today"), 0.0) or 0.0),
                    "bars_prev": int(_to_float(item.get("bars_prev"), 0.0) or 0.0),
                    "prev_day": str(item.get("prev_day") or ""),
                    "last_label": str(item.get("last_label") or "-"),
                    "src": str(item.get("src") or "none"),
                    "cache_hit": True, "fetched": False,
                }
        if not isinstance(budget, dict):
            _warn_once("mmacd_obs_budget", "minute macd observe budget invalid")
            return _mmacd_obs_absent_flat()
        used = _mmacd_obs_num(budget.get("used", 0))
        if (used is None or not math.isfinite(used) or used < 0.0
                or int(used) != used):
            _warn_once("mmacd_obs_budget", "minute macd observe budget invalid")
            return _mmacd_obs_absent_flat()
        limit = int(_to_float(PARAMS.get("minute_macd_observe_max_codes_per_round"),
                              0.0) or 0.0)
        if limit <= 0 or used >= limit:
            _mmacd_obs_log(day, kind, symbol, "budget", 0, None, zero_meta)
            return {"state": "budget", "dif": None, "dea": None, "hist": None,
                    "bars": 0, "bars_today": 0, "bars_prev": 0, "prev_day": "",
                    "last_label": "-", "src": "none", "cache_hit": False,
                    "fetched": False}
        budget["used"] = int(used) + 1
        _mmacd_obs_subscribe(ContextInfo, symbol, day)
        count = fetch_count
        payload = _minute_bars_fetch_1m(ContextInfo, symbol, count)
        src = "fetch_1m"
        if payload is None:
            payload = _minute_bars_payload(ContextInfo, symbol, count)
            src = "payload"
        if payload is None:
            src = "none"
        rows = _minute_bars_rows_from_payload(payload, symbol) if payload is not None else []
        closes, meta = _mmacd_obs_series(rows, day, moment, window_bars, prev_seed)
        if not isinstance(meta, dict):
            meta = {}
        meta["src"] = src
        if not meta.get("last_label"):
            meta["last_label"] = "-"
        cache = _STATE.get("minute_macd_obs_cache")
        if (not isinstance(cache, dict) or cache.get("day") != day
                or not isinstance(cache.get("items"), dict)):
            cache = {"day": day, "items": {}}
            _STATE["minute_macd_obs_cache"] = cache
        items = cache["items"]
        bars_today = int(meta.get("bars_today") or 0)
        bars_prev = int(meta.get("bars_prev") or 0)
        prev_day_s = str(meta.get("prev_day") or "")
        last_label_s = str(meta.get("last_label") or "-")
        bar_count = len(closes)
        def _entry(macd_val, state_val):
            return {
                "at": now_ts, "macd": macd_val, "state": state_val,
                "bars": bar_count, "bars_today": bars_today,
                "bars_prev": bars_prev, "prev_day": prev_day_s,
                "last_label": last_label_s, "src": src,
            }
        def _flat(state_val, macd_val):
            val = macd_val if isinstance(macd_val, dict) else {}
            return {
                "state": state_val,
                "dif": _mmacd_obs_num(val.get("dif")) if state_val == "ok" else None,
                "dea": _mmacd_obs_num(val.get("dea")) if state_val == "ok" else None,
                "hist": _mmacd_obs_num(val.get("hist")) if state_val == "ok" else None,
                "bars": bar_count, "bars_today": bars_today,
                "bars_prev": bars_prev, "prev_day": prev_day_s,
                "last_label": last_label_s, "src": src,
                "cache_hit": False, "fetched": True,
            }
        # Too few bars means insufficient; never compute MACD on a partial window.
        if bar_count < min_bars:
            items[symbol] = _entry(None, "insufficient")
            _mmacd_obs_log(day, kind, symbol, "insufficient", bar_count, None, meta)
            return _flat("insufficient", None)
        macd = _mmacd_obs_calc(closes, fast, slow, signal)
        macd_ok = isinstance(macd, dict)
        if macd_ok:
            for name in ("dif", "dea", "hist"):
                num = _mmacd_obs_num(macd.get(name))
                if num is None or not math.isfinite(num):
                    macd_ok = False
                    break
        if not macd_ok:
            items[symbol] = _entry(None, "insufficient")
            _mmacd_obs_log(day, kind, symbol, "insufficient", bar_count, None, meta)
            return _flat("insufficient", None)
        items[symbol] = _entry(macd, "ok")
        _mmacd_obs_log(day, kind, symbol, "ok", bar_count, macd, meta)
        return _flat("ok", macd)
    except Exception as exc:  # noqa: BLE001 - observation never breaks a round
        _warn_once("mmacd_obs", "minute macd observe failed: %s" % repr(exc)[:120])
        return None
def _mmacd_obs_prepare(ContextInfo, kind, symbol, ctx, moment, budget, summary):
    """Prepare one generic observation and inject its ctx slot; never raises."""
    if not _mmacd_obs_kind_enabled(kind, consume=False):
        return
    try:
        day = day_key(moment)
        if not _mmacd_obs_candidate(ctx):
            _mmacd_obs_log(day, kind, symbol, "absent", 0, None,
                           {"bars_today": 0, "bars_prev": 0, "prev_day": "",
                            "last_label": "-", "src": "none"})
            result = _mmacd_obs_absent_flat()
            if isinstance(ctx, dict):
                ctx["_mmacd_obs"] = _mmacd_obs_ctx_view(kind, result)
            _mmacd_obs_summary_update(summary, kind, symbol, result)
            return
        result = _mmacd_obs_read(ContextInfo, kind, symbol, moment, budget)
        if not isinstance(result, dict):
            result = _mmacd_obs_absent_flat()
            if isinstance(ctx, dict):
                ctx["_mmacd_obs"] = _mmacd_obs_ctx_view(kind, result)
            _mmacd_obs_summary_update(summary, kind, symbol, result)
            return
        if isinstance(ctx, dict):
            ctx["_mmacd_obs"] = _mmacd_obs_ctx_view(kind, result)
        _mmacd_obs_summary_update(summary, kind, symbol, result)
    except Exception as exc:  # noqa: BLE001 - observation never breaks a round
        # Fail closed to a flat absent view and warn once; never propagate.
        _warn_once("mmacd_obs_prepare", "minute macd observe prepare failed: %s" % repr(exc)[:120])
        try:
            result = _mmacd_obs_absent_flat()
            if isinstance(ctx, dict):
                ctx["_mmacd_obs"] = _mmacd_obs_ctx_view(kind, result)
            if isinstance(summary, dict):
                bucket = summary.get("mmacd_obs")
                if not isinstance(bucket, dict):
                    bucket = {}
                    summary["mmacd_obs"] = bucket
                for key in ("total", "ok", "insufficient", "absent", "budget",
                            "cache_hit", "fetch"):
                    raw = bucket.get(key, 0)
                    val = _to_float(raw, 0.0)
                    if val is None or not math.isfinite(val):
                        val = 0.0
                    bucket[key] = int(val)
                if not isinstance(bucket.get("kinds"), dict):
                    bucket["kinds"] = {}
                if not isinstance(bucket.get("rows"), list):
                    bucket["rows"] = []
                _mmacd_obs_summary_update(summary, kind, symbol, result)
        except Exception:  # noqa: BLE001
            pass
def _mmacd_obs_round_init():
    """Per-round budget dict for the generic observation (isolated)."""
    return {"used": 0}
def _log_mmacd_obs_round(summary):
    """Emit one mmacd_obs_round summary line; never raises."""
    try:
        if not isinstance(summary, dict):
            return
        bucket = summary.get("mmacd_obs")
        if not isinstance(bucket, dict):
            return
        total = int(bucket.get("total") or 0)
        if total <= 0:
            return
        kinds = bucket.get("kinds")
        parts = []
        if isinstance(kinds, dict):
            for key in sorted(kinds.keys()):
                count = int(kinds.get(key) or 0)
                if count > 0:
                    parts.append("%s=%d" % (str(key), count))
        line = ("mmacd_obs_round total=%d ok=%d insufficient=%d absent=%d budget=%d cache_hit=%d fetch=%d" % (
            total, int(bucket.get("ok") or 0),
            int(bucket.get("insufficient") or 0),
            int(bucket.get("absent") or 0), int(bucket.get("budget") or 0),
            int(bucket.get("cache_hit") or 0), int(bucket.get("fetch") or 0)))
        if parts:
            line += " kinds=%s" % ",".join(parts)
        _log(line)
    except Exception:  # noqa: BLE001 - readout only
        pass
def _n_shape_minute_series(rows, day, moment, window, prev_seed):
    """Pure 5m close series with closed-bucket cutoff and previous-day seed.
    Rows come from either 1m payload shape (via _minute_bars_rows_from_payload).
    Undated rows (day8="") only ever belong to today, never to the previous day.
    today bars are kept only when their bucket end label <= floor(now,5m), so
    a forming bucket is never fed into MACD. With prev_seed truthy the latest
    explicit day earlier than `day` is used as seed ONLY when it has all 48
    complete bars; a partial day is dropped whole (no half-day seed, no fallback
    to an even older day). Returns (closes, meta); meta keys are fixed:
    bars_today, bars_prev, prev_day, last_bar, last_label, prev_used.
    """
    return _mmacd_obs_series(rows, day, moment, window, prev_seed)
def _n_shape_macd_log(day, symbol, state, bars, macd, meta=None):
    """Log minute MACD state once per (day, symbol, state); ASCII only."""
    try:
        day = str(day or "")
        if _STATE.get("n_shape_macd_log_day") != day:
            _STATE["n_shape_macd_log_day"] = day
            _STATE["n_shape_macd_logged"] = set()
        logged = _STATE.setdefault("n_shape_macd_logged", set())
        key = "%s|%s|%s" % (day, str(symbol), str(state))
        if key in logged:
            return
        logged.add(key)
        dif = None
        dea = None
        if isinstance(macd, dict):
            dif = macd.get("dif")
            dea = macd.get("dea")
        _short = str(symbol).split(".")[0]
        _dift = ("%.4f" % float(dif)) if dif is not None else "-"
        _deat = ("%.4f" % float(dea)) if dea is not None else "-"
        _m = meta if isinstance(meta, dict) else {}
        _pd = str(_m.get("prev_day") or "-") or "-"
        _ll = str(_m.get("last_label") or "-") or "-"
        _src = str(_m.get("src") or "none") or "none"
        _log("n_shape_macd symbol=%s state=%s dif=%s dea=%s bars=%d bars_today=%d bars_prev=%d prev_day=%s last=%s src=%s" % (
            _short, str(state), _dift, _deat, int(bars or 0),
            int(_to_float(_m.get("bars_today"), 0.0) or 0.0),
            int(_to_float(_m.get("bars_prev"), 0.0) or 0.0),
            _pd, _ll, _src))
    except Exception:  # noqa: BLE001 - diagnosis only
        pass
def _n_shape_minute_macd_state(symbol, moment):
    """Last cached minute MACD state for (day, symbol), default absent."""
    try:
        cache = _STATE.get("n_shape_macd_cache") or {}
        if not isinstance(cache, dict) or cache.get("day") != day_key(moment):
            return "absent"
        item = (cache.get("items") or {}).get(symbol)
        if isinstance(item, dict):
            return str(item.get("state") or "absent")
    except Exception:  # noqa: BLE001
        pass
    return "absent"
def _n_shape_minute_macd_candidate(ctx):
    """Cheap pre-screen: only candidates that can reach D4 read minute bars."""
    try:
        if not isinstance(ctx, dict):
            return False
        bars = ctx.get("bars")
        if not isinstance(bars, list) or len(bars) < 2:
            return False
        if ctx.get("last_bar_is_today") is None:
            return False
        price = _to_float(ctx.get("last_price"), 0.0)
        if price is None or price <= 0.0:
            return False
        raw_state = ctx.get("news_event_state")
        state = raw_state.strip().lower() if isinstance(raw_state, str) else ""
        score = _to_float(ctx.get("news_event_score"), None)
        if not state:
            if score is None:
                state = "absent"
            elif score > 0.0:
                state = "positive"
            elif score < 0.0:
                state = "negative"
            else:
                state = "neutral"
        if int(_to_float(PARAMS.get("n_shape_d1_semantics"), 0.0)) == 1:
            if state in ("negative", "pending", "absent"):
                return False
            if state == "neutral" and int(_to_float(PARAMS.get("n_shape_d1_zero_neutral"), 0.0)) != 1:
                return False
        else:
            if score is None or score <= 0.0:
                return False
        return True
    except Exception:  # noqa: BLE001
        return False
def _n_shape_minute_macd(ContextInfo, symbol, moment, budget=None):
    """On-demand minute MACD for n_shape D4a; returns dict or None.
    Off unless n_shape_d4_macd_enabled == 1 (then zero minute reads when off).
    Preferred read is _minute_bars_fetch_1m (explicit fields + dividend none);
    only a None result falls back to _minute_bars_payload. Cache key is
    (Beijing day, symbol) with per-state ttl: ok uses n_shape_macd_cache_ttl_sec,
    insufficient uses n_shape_macd_insufficient_ttl_sec; budget/exception never
    write the cache. Per-round budget dict {"used": n} caps distinct fetches at
    n_shape_macd_max_codes_per_round; once admitted, the candidate is subscribed
    on 1m before the fetch. Any exception is swallowed after one warning.
    """
    if int(_to_float(PARAMS.get("n_shape_d4_macd_enabled"), 0.0)) != 1:
        return None
    try:
        now_ts = _now_ts()
        day = day_key(moment)
        cache = _STATE.get("n_shape_macd_cache")
        if not isinstance(cache, dict) or cache.get("day") != day:
            cache = {"day": day, "items": {}}
            _STATE["n_shape_macd_cache"] = cache
        items = cache.setdefault("items", {})
        ttl = _to_float(PARAMS.get("n_shape_macd_cache_ttl_sec"), 0.0)
        insuff_ttl = _to_float(PARAMS.get("n_shape_macd_insufficient_ttl_sec"), 0.0)
        item = items.get(symbol)
        if isinstance(item, dict):
            _state = str(item.get("state") or "")
            _ttl = insuff_ttl if _state == "insufficient" else ttl
            if _ttl is not None and _ttl > 0.0 \
                    and now_ts - _to_float(item.get("at"), 0.0) < _ttl:
                return item.get("macd")
        if isinstance(budget, dict):
            limit = int(_to_float(PARAMS.get("n_shape_macd_max_codes_per_round"), 0.0) or 0.0)
            used = int(budget.get("used") or 0)
            if limit > 0 and used >= limit:
                _n_shape_macd_log(day, symbol, "budget", 0, None)
                return None
            budget["used"] = used + 1
        _n_shape_subscribe_1m(ContextInfo, symbol, day)
        count = int(_to_float(PARAMS.get("n_shape_macd_fetch_count"), 0.0) or 0.0)
        payload = _minute_bars_fetch_1m(ContextInfo, symbol, count)
        src = "fetch_1m"
        if payload is None:
            payload = _minute_bars_payload(ContextInfo, symbol, count)
            src = "payload"
        if payload is None:
            src = "none"
        rows = _minute_bars_rows_from_payload(payload, symbol) if payload is not None else []
        window = int(_to_float(PARAMS.get("n_shape_macd_window_bars"), 0.0) or 0.0)
        min_bars = int(_to_float(PARAMS.get("n_shape_macd_min_bars"), 0.0) or 0.0)
        prev_seed = _to_float(PARAMS.get("n_shape_macd_prev_day_seed"), 1.0)
        closes, meta = _n_shape_minute_series(rows, day, moment, window, prev_seed)
        meta["src"] = src
        def _entry(macd_val, state_val):
            return {
                "at": now_ts, "macd": macd_val, "state": state_val,
                "bars": len(closes),
                "bars_today": int(meta.get("bars_today") or 0),
                "bars_prev": int(meta.get("bars_prev") or 0),
                "prev_day": str(meta.get("prev_day") or ""),
                "last_label": str(meta.get("last_label") or "-"),
                "src": src,
            }
        # Insufficient closed bars: record state and return None without guessing.
        if min_bars <= 0 or len(closes) < min_bars:
            items[symbol] = _entry(None, "insufficient")
            _n_shape_macd_log(day, symbol, "insufficient", len(closes), None, meta)
            return None
        fast = int(_to_float(PARAMS.get("n_shape_macd_fast"), 0.0) or 0.0)
        slow = int(_to_float(PARAMS.get("n_shape_macd_slow"), 0.0) or 0.0)
        sig = int(_to_float(PARAMS.get("n_shape_macd_signal"), 0.0) or 0.0)
        macd = _ns_macd(closes, fast, slow, sig)
        if not isinstance(macd, dict):
            items[symbol] = _entry(None, "insufficient")
            _n_shape_macd_log(day, symbol, "insufficient", len(closes), None, meta)
            return None
        items[symbol] = _entry(macd, "ok")
        _n_shape_macd_log(day, symbol, "ok", len(closes), macd, meta)
        return macd
    except Exception as exc:  # noqa: BLE001 - D4 is optional; never break the round
        _warn_once("n_shape_macd", "n_shape minute macd failed: %s" % repr(exc)[:120])
        return None
def _n_shape_minute_macd_prepare(ContextInfo, symbol, ctx, moment, budget=None):
    """Inject minute MACD readings into ctx for one n_shape candidate."""
    if int(_to_float(PARAMS.get("n_shape_d4_macd_enabled"), 0.0)) != 1:
        return
    try:
        if not _n_shape_minute_macd_candidate(ctx):
            return
        macd = _n_shape_minute_macd(ContextInfo, symbol, moment, budget)
        if isinstance(macd, dict):
            ctx["minute_macd_dif"] = macd.get("dif")
            ctx["minute_macd_dea"] = macd.get("dea")
            ctx["minute_macd_state"] = "present"
        else:
            if _n_shape_minute_macd_state(symbol, moment) == "insufficient":
                ctx["minute_macd_state"] = "insufficient"
    except Exception as exc:  # noqa: BLE001
        _warn_once("n_shape_macd_ctx", "n_shape minute macd inject failed: %s" % repr(exc)[:120])
def _run_round_buy_signal(ContextInfo, symbol, ctx, signal, mode, day, now_ts,
                          summary, positions, deals, loss_ok, day_loss,
                          day_loss_limit, emergency, total, cash, held_symbols,
                          orders, pending_rows, sell_only_set, counter_codes):
    """Run one buy signal through precheck -> gates -> place; returns cash."""
    mark = len(summary.get("skipped") or [])
    pre = _run_round_signal_precheck(
        signal, mode, symbol, ctx, day, summary, sell_only_set, counter_codes)
    if pre is None:
        _ns_buy_gate_note_last(summary, signal, mark)
        return cash
    short, intent, pyramid_ok = pre
    mark = len(summary.get("skipped") or [])
    if _run_round_buy_precheck(
            symbol, ctx, signal, short, day, now_ts, summary,
            orders, intent, pyramid_ok) is None:
        _ns_buy_gate_note_last(summary, signal, mark)
        return cash
    mark = len(summary.get("skipped") or [])
    buy = _run_round_buy_gates(
        ContextInfo, symbol, ctx, signal, short, day, now_ts, summary,
        positions, deals, loss_ok, day_loss, day_loss_limit, emergency,
        total, cash, held_symbols, intent, _STATE.get("round_moment"))
    if buy is None:
        _ns_buy_gate_note_last(summary, signal, mark)
        return cash
    signal, price = buy
    _signal_heat_record(day, symbol, short, signal, price, intent, now_ts,
                        _STATE.get("scan_gen") or 0, signal.get("rule_score"))
    mark = len(summary.get("skipped") or [])
    cash_before = cash
    cash = _run_round_buy_place(
        ContextInfo, symbol, ctx, signal, short, price, day, summary,
        orders, positions, pending_rows, cash, total, intent, pyramid_ok)
    if cash < cash_before:
        (_STATE.get("signal_heat") or {}).pop((day, symbol), None)
    else:
        # Keep a candidate only when the placement failed on a recoverable
        # budget/cash condition; terminal refusals drop immediately.
        skips = summary.get("skipped") or []
        last_reason = str((skips[-1] or {}).get("reason") or "") if len(skips) > mark else ""
        if last_reason not in _HEAT_KEEP_REASONS:
            (_STATE.get("signal_heat") or {}).pop((day, symbol), None)
    _ns_buy_gate_note_last(summary, signal, mark)
    return cash
def _new_round_summary():
    return {"placed": [], "skipped": [], "cancelled": [], "reason": "", "below_cost": [], "rule_abstain": {}}
def _run_round_prepare(ContextInfo, moment, summary):
    """Prepare one full-market scan job: counter, positions, cash, risk and symbols."""
    orders, ok = _live_orders()
    if not ok:
        summary["reason"] = "counter_order_table_unreadable"
        _warn_once("order_table", summary["reason"])
        return None
    # Re-place after a cancel: drop only cancelled-unfilled rows from same-day block.
    counter_codes = set(row["short_code"] for row in orders if not row.get("cancel_like"))
    # Manual-cancel release runs BEFORE the budget view is built.
    _reconcile_session_intents(orders, day_key(moment))
    # Process-local buy journal follows the day key and settles against the counter.
    _open_buys_roll(day_key(moment))
    _open_buys_settle(day_key(moment), orders)
    positions = _positions()
    # Subscribe held names (once/day) for sell/T last_price; no-op if covered.
    if positions:
        _subscribe_held(ContextInfo, positions)
        # Subscribe 1m bars for held names (idempotent per day).
        _subscribe_1m_held(ContextInfo, positions)
    # Price probe: read-only receipt after position read, before any sizing.
    _probe_price_channels(ContextInfo, positions)
    cash_raw = _cash()
    total = _account_total_asset()
    # Flow quadrant: compute the round's flow readings once (missing abstains).
    _flow_round_prepare(ContextInfo, positions, total, moment)
    _side_round_prepare(moment)
    _run_round_hourly_pre(moment)
    _run_round_log_views(positions, orders, cash_raw, total)
    pending_rows = _pending_buy_rows(orders)
    cash, deals, day, day_loss, loss_ok, day_loss_limit, emergency, held_symbols = _run_round_risk_prepare(positions, total, cash_raw, moment, summary)
    _run_round_log_blind(ContextInfo, positions, day, held_symbols)
    now_ts = _now_ts()
    if _STATE.get("buy_seen_day") != day:
        _STATE["buy_seen_day"] = day
        _STATE["buy_seen"] = {}
        _STATE["buy_seen_gen"] = {}
        _STATE["buy_intent"] = {}
        _STATE["signal_heat"] = {}
        _STATE["idle_exit"] = {}
    _run_round_restore_obs(day, now_ts, positions)
    # Emit immediately after restore so a reload's state reaches the cloud even
    # when the full symbol scan takes longer than the next hot reload.
    try:
        _sell_obs_snapshot_emit(day, now_ts)
    except Exception:  # noqa: BLE001 - diagnosis only, never trade
        _log("WARN sell_obs_emit_error")
    _pump_legacy_downloads(ContextInfo)
    # scan universe: baked pool + baked hot_pool + held names outside the pool
    # (held-outside names are SELL-ONLY; `symbols` keeps the bars_cov denominator).
    base_symbols = list(PARAMS.get("symbols") or [])
    symbols = list(base_symbols)
    hot = (PARAMS.get("hot_pool") or {}).get("bullish") or {}
    if hot:
        cap = int(PARAMS.get("hot_pool_max_codes", 20))
        extra = [c for c in hot if c not in symbols][:max(0, cap)]
        symbols = symbols + extra
    held_outside = [sym for sym, row in (positions or {}).items() if (row or {}).get("qty", 0.0) > 0.0 and sym not in base_symbols]
    if held_outside:
        _ensure_held_day_bars(ContextInfo, day, held_outside)
        symbols = symbols + [sym for sym in held_outside if sym not in symbols]
    sell_only_set = set(held_outside)
    _basis_prune(positions)
    _run_round_log_hourly(symbols, day, moment, total, cash_raw)
    _rank_on = (int(_to_float(PARAMS.get("n_shape_rank_enabled"), 0.0)) == 1 and (_to_float(PARAMS.get("n_shape_rank_min_pct"), 0.0) or 0.0) > 0.0)
    _buy_rec_round = {}
    return {"ContextInfo": ContextInfo, "moment": moment, "summary": summary, "orders": orders, "positions": positions,
            "cash": cash, "cash_raw": cash_raw, "deals": deals, "day": day, "day_loss": day_loss, "loss_ok": loss_ok,
            "day_loss_limit": day_loss_limit, "emergency": emergency, "total": total, "held_symbols": held_symbols,
            "pending_rows": pending_rows, "counter_codes": counter_codes, "symbols": symbols, "sell_only_set": sell_only_set,
            "deferred_buys": [], "now_ts": now_ts, "rank_on": _rank_on, "ns_macd_budget": {"used": 0},
            "mmacd_obs_budget": _mmacd_obs_round_init() if _mmacd_obs_enabled() else None, "buy_rec_round": _buy_rec_round}
# -- [IDLE-EXIT / SIGNAL-HEAT] orchestration hooks (2026-12-31) --------------------
def _idle_raw_order_trust(day, symbol, orders):
    """Prove no unclassifiable same-symbol active ORDER row exists.

    A successful empty ORDER table is the existing API contract for 'no working
    orders'; a query error or a foreign / unknown-side / unknown-size active row
    on this symbol means abstain (never guess stage or available qty).
    """
    raw = _counter_rows("ORDER")
    if raw is None:
        return False, "order_query_unknown"
    for r in (orders or []):
        if r.get("symbol") != symbol or r.get("terminal"):
            continue
        if r.get("size_unknown") or r.get("side") not in ("buy", "sell"):
            return False, "same_symbol_order_unknown"
    codes = XT_STATUS_CODES
    op_buy = _int_or(PARAMS.get("op_type_buy"), 23)
    op_sell = _int_or(PARAMS.get("op_type_sell"), 24)
    for item in raw:
        sym = str(_pick(getattr(item, "m_strInstrumentID", None),
                        getattr(item, "stock_code", None)) or "")
        if sym != symbol:
            continue
        status, terminal = normalize_order_status(
            _pick(getattr(item, "m_nOrderStatus", None),
                  getattr(item, "order_status", None)), codes, TERMINAL_STATUSES)
        if terminal:
            continue
        remark = str(_pick(getattr(item, "m_strRemark", None),
                           getattr(item, "m_strOrderRemark", None),
                           getattr(item, "order_remark", None),
                           getattr(item, "remark", None)) or "")
        short = short_code_from_remark(remark)
        side = _order_side(item, op_buy, op_sell)
        qty = _to_float(_pick(getattr(item, "m_nOrderVolume", None),
                              getattr(item, "order_volume", None),
                              getattr(item, "volume", None)), None)
        traded = _to_float(_pick(getattr(item, "m_nVolumeTraded", None),
                                 getattr(item, "traded_volume", None),
                                 getattr(item, "filled_volume", None)), None)
        if (not short or side not in ("buy", "sell") or qty is None
                or not math.isfinite(qty) or qty <= 0.0 or traded is None
                or not math.isfinite(traded) or side == "sell"):
            return False, "external_active_order_unknown"
    return True, "ok"


def _idle_effective_clear(day, symbol, signals, sell_hit, sell_pending, orders):
    """Effective-intent truth table; never infer 'no signal' from live.shorts."""
    if sell_hit or sell_pending:
        return False
    for sig, mode in (signals or []):
        if sig.get("symbol") == symbol and mode == "live":
            return False
    for key, entry in (_STATE.get("sell_obs") or {}).items():
        if (isinstance(key, tuple) and len(key) >= 2
                and key[0] == day and key[1] == symbol and isinstance(entry, dict)):
            return False
    if (day, symbol) in (_STATE.get("sent") or set()):
        return False
    if symbol in (_STATE.get("buy_seen") or {}):
        return False
    if symbol in (_STATE.get("buy_intents") or set()):
        return False
    for r in (orders or []):
        if r.get("symbol") == symbol and not r.get("terminal"):
            return False
    return True


def _idle_episode_facts(day, symbol, orders, episode):
    """Reconstruct stage facts from counter IX rows + cloud-baked episode."""
    facts = {}
    if isinstance(episode, dict):
        facts.update(episode)
    base_stage = int(_to_float(facts.get("stage"), 0.0) or 0.0)
    target1 = _to_float(facts.get("stage1_target_qty"), None)
    filled_ep = _to_float(facts.get("stage1_filled_qty"), 0.0) or 0.0
    attempt = int(_to_float(facts.get("stage1_attempt"), 0.0) or 0.0)
    today_filled1 = 0.0
    inflight1 = 0.0
    seen_stage2 = base_stage >= 2
    last_status = str(facts.get("last_order_status") or "")
    for r in (orders or []):
        if r.get("symbol") != symbol:
            continue
        parsed = parse_idle_exit_short(r.get("short_code"))
        if parsed is None:
            continue
        stage_r, att_r, _code6 = parsed
        oqty = _to_float(r.get("qty"), 0.0) or 0.0
        otraded = _to_float(r.get("traded"), 0.0) or 0.0
        attempt = max(attempt, att_r)
        last_status = str(r.get("status") or last_status)
        if stage_r == 1:
            if target1 is None and oqty > 0.0:
                target1 = oqty
            today_filled1 += otraded
            if not r.get("terminal"):
                inflight1 += max(0.0, oqty - otraded)
        elif stage_r == 2:
            seen_stage2 = True
    # Monotonic: baked episode and today's counter rows may overlap; never add
    # them together (double counting would skip the Stage 2 gate early).
    filled1 = max(filled_ep, today_filled1)
    stage = base_stage
    if seen_stage2 or (target1 is not None and target1 > 0.0
                       and filled1 >= target1 and inflight1 <= 0.0):
        stage = max(stage, 2)
    elif target1 is not None or filled1 > 0.0 or inflight1 > 0.0 or stage >= 1:
        stage = max(stage, 1)
    if target1 is not None:
        facts["stage1_target_qty"] = target1
    facts["stage1_filled_qty"] = filled1
    facts["stage1_inflight_qty"] = inflight1
    facts["stage1_attempt"] = attempt
    facts["last_order_status"] = last_status
    facts["stage"] = stage
    facts["asof"] = day
    return facts


def _idle_exit_hook(ContextInfo, J, symbol, ctx, signals, sell_hit, sell_pending,
                    summary, now_ts):
    """Single idle-exit candidate hook; disabled => byte-identical no-op."""
    cfg = PARAMS.get("idle_exit_cfg") or {}
    if cfg.get("enabled") is not True:
        return sell_hit
    try:
        if callable(idle_exit_eval) is not True:
            return sell_hit
        ep = ctx.get("idle_exit_episode")
        if not isinstance(ep, dict) or ep.get("known") is not True:
            summary["skipped"].append({"short": "IX" + symbol.split(".")[0],
                                       "reason": "idle_episode_unknown"})
            return sell_hit
        pos_row = (J["positions"] or {}).get(symbol) or {}
        if pos_row.get("qty_known") is not True or pos_row.get("can_use_known") is not True:
            return sell_hit
        ctx["can_use_qty"] = pos_row.get("can_use")
        ctx["position_qty"] = pos_row.get("qty")
        ctx["lot_size"] = _to_float(PARAMS.get("lot_size"), None)
        fq = _fresh_quote_of(ContextInfo, symbol)
        ctx["fresh_quote"] = fq
        ctx["bars_closed"] = ctx.get("idle_dated_bars") or []
        ctx["bid1"] = fq.get("bid1")
        if math.isfinite(_to_float(fq.get("high"), 0.0) or 0.0):
            ctx["day_high"] = fq.get("high")
        if math.isfinite(_to_float(fq.get("low"), 0.0) or 0.0):
            ctx["day_low"] = fq.get("low")
        if math.isfinite(_to_float(fq.get("prev_close"), 0.0) or 0.0):
            ctx["prev_close"] = fq.get("prev_close")
        ok, why = _idle_raw_order_trust(J["day"], symbol, J["orders"])
        if not ok:
            summary["skipped"].append({"short": "IX" + symbol.split(".")[0],
                                       "reason": "idle_" + why})
            return sell_hit
        if not _idle_effective_clear(J["day"], symbol, signals, sell_hit,
                                     sell_pending, J["orders"]):
            return sell_hit
        # Pure helper requires the caller's effective-intent proof to be passed
        # explicitly (a missing flag used to make every production round abstain).
        ctx["_idle_effective_clear"] = True
        key = (J["day"], symbol)
        st = (_STATE.setdefault("idle_exit", {}) or {}).get(key)
        st = dict(st) if isinstance(st, dict) else {}
        facts = _idle_episode_facts(J["day"], symbol, J["orders"], ep)
        f_stage = int(_to_float(facts.get("stage"), 0.0) or 0.0)
        l_stage = int(_to_float(st.get("stage"), 0.0) or 0.0)
        if f_stage > l_stage:
            st["stage"] = f_stage
        st["attempt"] = max(int(_to_float(st.get("attempt"), 0.0) or 0.0),
                            int(_to_float(facts.get("stage1_attempt"), 0.0) or 0.0))
        if facts.get("stage1_target_qty") is not None:
            st["stage1_target_qty"] = facts.get("stage1_target_qty")
        st["stage1_filled_qty"] = facts.get("stage1_filled_qty")
        st["stage1_inflight_qty"] = facts.get("stage1_inflight_qty")
        inflight_sells = 0.0
        for r0 in (J["orders"] or []):
            if (r0.get("symbol") == symbol and not r0.get("terminal")
                    and r0.get("side") == "sell"):
                inflight_sells += max(
                    0.0, (_to_float(r0.get("qty"), 0.0) or 0.0)
                    - (_to_float(r0.get("traded"), 0.0) or 0.0))
        st["inflight_sell_qty"] = inflight_sells
        if int(_to_float(st.get("stage"), 0.0) or 0.0) >= 2 and not st.get("stage1_done_at"):
            st["stage1_done_at"] = float(now_ts)
        if facts.get("episode_id"):
            st["episode_id"] = facts.get("episode_id")
        _STATE.setdefault("idle_exit", {})[key] = st
        action, price, reason, patch = idle_exit_eval(PARAMS, ctx, st, now_ts)
        if action == "abstain":
            return sell_hit
        if action == "arm":
            _STATE.setdefault("idle_exit", {})[key] = dict(st, **patch)
            _log("IDLE_EXIT_ARM v=1 day=%s sym=%s target=%.2f at=%.0f"
                 % (J["day"], ascii(symbol), float(price), float(now_ts)))
            return sell_hit
        stage = 1 if action == "stage1" else 2
        attempt_now = int(_to_float(patch.get("attempt"), 0.0)
                          or _to_float(st.get("attempt"), 1.0) or 1.0)
        short = idle_exit_short_code(stage, attempt_now, symbol)
        qty = int(patch.get("qty") or 0)
        if not short or qty <= 0 or price is None or not math.isfinite(price) or price <= 0.0:
            return sell_hit
        hit = _f_make_signal(PARAMS, ctx, "idle_exit", "sell", None, price, qty=qty)
        if not isinstance(hit, dict):
            return sell_hit
        hit["short_code"] = short
        hit["signal_price"] = float(price)
        hit["amount"] = round(qty * float(price), 2)
        hit["remark_reason"] = reason
        hit["idle_stage"] = stage
        _state_live_add(J["day"], now_ts, hit)
        _STATE.setdefault("idle_exit", {})[key] = dict(st, **patch)
        signals.append((hit, "live"))
        _log("IDLE_EXIT_STAGE v=1 day=%s sym=%s stage=%s short=%s qty=%s price=%.2f peak=%.2f"
             % (J["day"], ascii(symbol), stage, short, qty, float(price),
                float(patch.get("peak") or price)))
        return True
    except Exception as exc:  # noqa: BLE001 - a new optional leg never breaks a round
        _warn_once("idle_exit_hook", "idle exit raised %s" % repr(exc)[:120])
        return sell_hit


_HEAT_KEEP_REASONS = frozenset((
    "money_cap", "exec_cash_cap", "exec_amount_cap", "buy_room_guard",
))


def _signal_heat_record(day, symbol, short, signal, price, intent, now_ts, gen, score=None):
    """Bounded, same-day, TTL-gated candidate cache (never an order ledger)."""
    cfg = PARAMS.get("signal_heat_cfg") or {}
    if cfg.get("enabled") is not True or intent not in ("new", "add"):
        return
    if _STATE.get("_heat_refill") is True:
        return
    heat = _STATE.setdefault("signal_heat", {})
    keep = signal_heat_expire(PARAMS, heat, day, now_ts, current_gen=gen)
    _STATE["signal_heat"] = keep
    max_codes = int(cfg.get("max_codes") or 0)
    key = (day, symbol)
    if key not in keep and len(keep) >= max_codes:
        return
    keep[key] = {"day": day, "symbol": symbol, "short": short, "kind": signal.get("kind"),
                 "rule_id": signal.get("rule_id"), "intent": intent,
                 "decision_target": float(price), "signal_price": signal.get("signal_price"),
                 "at": float(now_ts), "gen": gen,
                 "score": float(score or 0.0), "rounds": 1,
                 "last_try_at": 0.0, "reason": ""}
    _log("SIGNAL_HEAT v=1 day=%s sym=%s short=%s gen=%s score=%.2f reason=recorded"
         % (day, ascii(symbol), ascii(short), gen, float(score or 0.0)))


def _heat_sent_today(day, sym):
    for item in (_STATE.get("sent") or ()):
        if (isinstance(item, tuple) and len(item) >= 3
                and item[0] == day and item[1] == sym):
            return True
    return False


def _signal_heat_fill(ContextInfo, J, cancelled, now_ts, gen):
    """Cancel-after bounded candidate refill via the FULL buy pipeline."""
    cfg = PARAMS.get("signal_heat_cfg") or {}
    if cfg.get("enabled") is not True or not cancelled:
        return
    if callable(signal_heat_pick) is not True:
        return
    try:
        orders, ok = _live_orders()
        positions = _positions()
        cash_raw = _cash()
        total = _account_total_asset()
        if not ok or positions is None or cash_raw is None or total is None:
            return
        day = J["day"]
        _reconcile_session_intents(orders, day)
        _open_buys_roll(day)
        _open_buys_settle(day, orders)
        # Fresh account risk snapshot: never reuse round-start loss / emergency /
        # pending / sell-only readings after the cancel freed budget.
        _pre_skips = len(J["summary"].get("skipped") or [])
        cash, deals, _day2, day_loss, loss_ok, day_loss_limit, emergency, _held_n = \
            _run_round_risk_prepare(positions, total, cash_raw, J["moment"], J["summary"])
        J["summary"]["skipped"] = (J["summary"].get("skipped") or [])[:_pre_skips]
        if deals is None or not loss_ok or day_loss is None:
            return
        pending_rows = _pending_buy_rows(orders)
        counter_codes = set(r["short_code"] for r in orders
                            if r.get("short_code") and not r.get("cancel_like"))
        base_symbols = list(PARAMS.get("symbols") or [])
        held_outside = [s for s, row in positions.items()
                        if (row or {}).get("qty", 0.0) > 0.0 and s not in base_symbols]
        held_symbols = len([1 for row in positions.values()
                            if (row or {}).get("qty", 0.0) > 0.0])
        J["orders"] = orders
        J["positions"] = positions
        J["cash"] = cash
        J["total"] = total
        J["deals"] = deals
        J["day_loss"] = day_loss
        J["loss_ok"] = loss_ok
        J["day_loss_limit"] = day_loss_limit
        J["emergency"] = emergency
        J["held_symbols"] = held_symbols
        J["pending_rows"] = pending_rows
        J["counter_codes"] = counter_codes
        J["sell_only_set"] = set(held_outside)
        blocked = set(positions.keys()) | set(counter_codes)
        shorts = set((_STATE.get("live") or {}).get("shorts") or ())
        heat = signal_heat_expire(PARAMS, _STATE.get("signal_heat") or {},
                                  day, now_ts, current_gen=gen)
        _STATE["signal_heat"] = heat
        picked = signal_heat_pick(PARAMS, heat, day, now_ts, blocked,
                                  counter_codes, shorts, current_gen=gen)
        max_attempts = int(cfg.get("max_attempts_per_round") or 0)
        cooldown = float(cfg.get("retry_cooldown_sec") or 0.0)
        for sym, _short, entry in picked[:max_attempts]:
            if now_ts - float(entry.get("last_try_at") or 0.0) < cooldown:
                continue
            if _ops_budget_used() >= int(_to_float(PARAMS.get("max_ops_per_min"), 0.0) or 0.0) \
                    and int(_to_float(PARAMS.get("max_ops_per_min"), 0.0) or 0.0) > 0:
                break
            kind = str(entry.get("kind") or "")
            rule_id = str(entry.get("rule_id") or "")
            rule = _PORTED_RULES.get(kind)
            if rule is None:
                heat.pop((day, sym), None)
                continue
            ctx, _bull, _nts = _run_round_ctx_prep(
                ContextInfo, sym, J["moment"], orders, positions, cash, day)
            _rule_fn = rule[0]
            try:
                fresh_hit = _rule_fn(PARAMS, ctx)
            except Exception:  # noqa: BLE001 - rule failure drops the candidate
                fresh_hit = None
            # Re-run the corresponding rule on the fresh context; the cached
            # entry is only an identifier (never a replayable old price/qty).
            if (not isinstance(fresh_hit, dict)
                    or str(fresh_hit.get("side") or "") != "buy"
                    or str(fresh_hit.get("kind") or "") != kind
                    or str(fresh_hit.get("rule_id") or "") != rule_id):
                heat.pop((day, sym), None)
                continue
            sig = dict(fresh_hit)
            sig.setdefault("symbol", sym)
            if _bare(sig.get("symbol")) != _bare(sym):
                heat.pop((day, sym), None)
                continue
            if not _go_admitted(kind, rule_id=rule_id):
                heat.pop((day, sym), None)
                continue
            mark = len(J["summary"].get("skipped") or [])
            _STATE["_heat_refill"] = True
            try:
                cash = _run_round_buy_signal(
                    ContextInfo, sym, ctx, sig, "live", day, now_ts, J["summary"],
                    positions, deals, J["loss_ok"], J["day_loss"],
                    J["day_loss_limit"], J["emergency"], J["total"], cash,
                    set(positions.keys()), orders, pending_rows,
                    J["sell_only_set"], counter_codes)
            finally:
                _STATE["_heat_refill"] = False
            J["cash"] = cash
            skips = J["summary"].get("skipped") or []
            if len(skips) > mark:
                last_reason = str((skips[-1] or {}).get("reason") or "")
                entry["last_try_at"] = float(now_ts)
                entry["reason"] = last_reason
                if last_reason in ("max_positions", "d1_negative", "llm_bearish",
                                   "static_risk_list", "sell_pending_blocks_buy",
                                   "tp_rebuy_block", "stop_loss_rebuy_block"):
                    heat.pop((day, sym), None)
                elif _heat_sent_today(day, sym):
                    heat.pop((day, sym), None)
            elif _heat_sent_today(day, sym):
                heat.pop((day, sym), None)
            _log("SIGNAL_HEAT v=1 day=%s sym=%s short=%s gen=%s reason=%s"
                 % (day, ascii(sym), ascii(str(entry.get("short") or "")),
                    gen, str(entry.get("reason") or "attempted")))
    except Exception as exc:  # noqa: BLE001 - refill is strictly best-effort
        _STATE["_heat_refill"] = False
        _warn_once("signal_heat_fill", "heat refill raised %s" % repr(exc)[:120])


def _run_round_one_symbol(J, symbol, positions=None):
    """Run one full-scan symbol: ctx -> sell ladder -> ported rules -> dispatch."""
    ContextInfo = J["ContextInfo"]; moment = J["moment"]; summary = J["summary"]; pos = J["positions"] if positions is None else positions
    orders = J["orders"]; deals = J["deals"]; day = J["day"]; loss_ok = J["loss_ok"]; day_loss = J["day_loss"]; day_loss_limit = J["day_loss_limit"]
    emergency = J["emergency"]; total = J["total"]; held_symbols = J["held_symbols"]; pending_rows = J["pending_rows"]; sell_only_set = J["sell_only_set"]
    counter_codes = J["counter_codes"]; deferred_buys = J["deferred_buys"]; buy_rec_round = J["buy_rec_round"]
    ctx, bull, now_ts = _run_round_ctx_prep(ContextInfo, symbol, moment, orders, pos, J["cash"], day)
    last = ctx.get("last_price"); signals, sell_hit, seen_kinds, bull, line_now = _run_round_sell_ladder(symbol, ctx, day, now_ts, last, summary, bull)
    # Sells first, buys second: ported sell rules always get a turn.
    _ported_hits = []
    _sell_pending = False
    for kind in sorted(_PORTED_RULES):
        fn, _src = _PORTED_RULES[kind]
        # Clear the previous rule's abstain reason before calling this rule.
        ctx.pop("_n_shape_skip", None)
        if kind == "n_shape":
            _n_shape_minute_macd_prepare(ContextInfo, symbol, ctx, moment, J["ns_macd_budget"])
        if _mmacd_obs_kind_enabled(kind, consume=False):
            _mmacd_obs_prepare(ContextInfo, kind, symbol, ctx, moment, J["mmacd_obs_budget"], summary)
        # Isolate one ported rule raising so the remaining rules still run.
        try:
            hit = fn(PARAMS, ctx)
        except Exception as exc:  # noqa: BLE001
            # Swallow one ported rule failure after a one-time warning.
            _warn_once("rule_raise:%s" % kind, "rule %s raised %s" % (kind, repr(exc)[:100]))
            _rule_state_note(summary, kind, ctx)
            continue
        _rule_state_note(summary, kind, ctx)
        if not hit:
            _why = ctx.pop("_n_shape_skip", None)
            if _why:
                _agg = summary.setdefault("rule_abstain", {})
                _key = "%s:%s" % (kind, _why)
                _agg[_key] = int(_agg.get(_key) or 0) + 1
            continue
        _state_live_add(day, now_ts, hit)
        _mode = rule_arm_mode(PARAMS, kind)
        _ov = _rule_arm_override(PARAMS, hit.get("rule_id"))
        if _ov in ("off", "shadow", "live"): _mode = _ov
        _side = str(hit.get("side") or "")
        if _mode == "live" and _side == "buy":
            if not _go_admitted(kind, rule_id=hit.get("rule_id")):
                _mode = "switch_off"
        if _mode == "live" and _side == "sell":
            # Ported sells ride the same observation window as builtin sells.
            _pline = _ported_sell_line(kind, ctx)
            if _pline is not None:
                _STATE.setdefault("sell_lines", {})[(day, symbol, kind)] = _pline
            seen_kinds.add(kind)
            if not _confirm_sell(day, symbol, kind, now_ts, last):
                _sell_pending = True
                summary["skipped"].append({"short": hit["short_code"], "reason": _sell_pending_reason(day, symbol, kind)})
                continue
        _early_on = bool(PARAMS.get("buy_confirm_monotonic_enabled"))
        if _early_on:
            if _mode == "live" and _side == "buy":
                _intent_e = _intent_of(hit, ctx.get("position_qty"))
                if _intent_e in ("new", "add"):
                    if symbol not in buy_rec_round:
                        try:
                            _rec_ok, _rec_why = _buy_confirm_record(symbol, now_ts)
                        except Exception:
                            _rec_ok, _rec_why = False, "buy_confirm_span_missing"
                        buy_rec_round[symbol] = (bool(_rec_ok), str(_rec_why or ""))
                    _rec_ok, _rec_why = buy_rec_round[symbol]
                    _buy_confirm_note_intent(symbol, _intent_e)
                    ctx["_buy_confirm_early"] = True; ctx["_buy_confirm_early_ok"] = bool(_rec_ok); ctx["_buy_confirm_early_why"] = str(_rec_why or "")
                    if kind == "n_shape": ctx["_ns_confirm_early"] = True; ctx["_ns_confirm_early_why"] = str(_rec_why or "")
        elif (_mode == "live" and _side == "buy" and kind == "n_shape"
                and int(_to_float(PARAMS.get("n_shape_confirm_observe_early"), 0.0)) == 1):
            try:
                _rec_ok, _rec_why = _buy_confirm_record(symbol, now_ts)
            except Exception as _exc:  # noqa: BLE001
                _rec_ok, _rec_why = False, "buy_confirm_span_missing"
            ctx["_ns_confirm_early"] = True; ctx["_ns_confirm_early_why"] = str(_rec_why or "")
        _ported_hits.append((kind, hit, _mode))
    for _kind, _hit, _mode in _ported_hits:
        _side = str(_hit.get("side") or "")
        # Confirmed or pending sell blocks buys in this round; bull is shift-only.
        if _side == "buy" and (sell_hit or _sell_pending):
            _ns_buy_gate_note(summary, _hit, "sell_pending_blocks_buy")
            summary["skipped"].append({"short": _hit["short_code"], "reason": "sell_pending_blocks_buy"}); continue
        signals.append((_hit, _mode))
    sell_hit = _idle_exit_hook(ContextInfo, J, symbol, ctx, signals, sell_hit,
                               _sell_pending, summary, now_ts)
    _run_round_after_signals(symbol, ctx, day, last, seen_kinds, summary)
    # Publish the window immediately after this symbol's sell decisions:
    # the full scan can exceed the hot-reload interval, so end-of-round
    # emission alone would lose a pending clock before the next reload.
    try:
        _sell_obs_snapshot_emit(day, now_ts)
    except Exception:  # noqa: BLE001 - diagnosis only, never trade
        # Emit failure is diagnostic only; trading must continue.
        _warn_once("sell_obs_emit", "sell_obs snapshot emit raised")
    for signal, mode in signals:
        if signal["side"] == "buy":
            if J["rank_on"] and signal.get("kind") == "n_shape":
                # NSHAPE-EVENT-QUANT P1 scheme A: defer n_shape buys to the
                # end of the scan so the cross-section has every candidate
                # score; sells already ran in-place above.
                deferred_buys.append((signal, mode, symbol, ctx, day, now_ts))
                continue
            J["cash"] = _run_round_buy_signal(ContextInfo, symbol, ctx, signal, mode, day, now_ts, summary, pos, deals, loss_ok,
                day_loss, day_loss_limit, emergency, total, J["cash"], held_symbols, orders, pending_rows, sell_only_set, counter_codes)
            continue
        _pre = _run_round_signal_precheck(
            signal, mode, symbol, ctx, day, summary, sell_only_set, counter_codes)
        if _pre is None:
            continue
        short, intent, _pyramid_ok = _pre
        if signal["side"] == "sell":
            _run_round_sell_order(ContextInfo, symbol, ctx, signal, day, summary, line_now)
            continue
        J["cash"] = _run_round_buy_signal(ContextInfo, symbol, ctx, signal, mode, day, now_ts, summary, pos, deals, loss_ok,
            day_loss, day_loss_limit, emergency, total, J["cash"], held_symbols, orders, pending_rows, sell_only_set, counter_codes)
def _run_round_finish(ContextInfo, J, moment):
    """Deferred buys ranking, T layer, stale cancel, snapshot emit and pumps."""
    summary = J["summary"]; positions = J["positions"]; orders = J["orders"]; deals = J["deals"]; loss_ok = J["loss_ok"]
    day_loss = J["day_loss"]; day_loss_limit = J["day_loss_limit"]; emergency = J["emergency"]; total = J["total"]
    held_symbols = J["held_symbols"]; pending_rows = J["pending_rows"]; sell_only_set = J["sell_only_set"]; counter_codes = J["counter_codes"]
    day = J["day"]; now_ts = J["now_ts"]; _deferred_buys = J["deferred_buys"]; _rank_on = J["rank_on"]
    if _deferred_buys:
        _rank_pct_min = _to_float(PARAMS.get("n_shape_rank_min_pct"), 0.0) or 0.0
        _rank_min_n = int(_to_float(PARAMS.get("n_shape_rank_min_candidates"), 0.0) or 0.0)
        # Cross-sectional rank gate applies only when enough N-shape buys are deferred.
        _rank_apply = (_rank_on and _rank_pct_min > 0.0
                       and len(_deferred_buys) >= _rank_min_n)
        _rank_values = []
        if _rank_apply:
            try:
                _rank_scores = [_to_float(_it[0].get("score"), 0.0) or 0.0
                                for _it in _deferred_buys]
                _rank_values = pg_cross_sectional_rank(_rank_scores)
            except Exception:  # noqa: BLE001 - rank is an optional gate
                # Fail closed: drop the optional cross-sectional rank gate on any error.
                _rank_apply = False
                _rank_values = []
        for _idx, (_sig, _mode, _sym, _ctx, _sday, _snow) in enumerate(_deferred_buys):
            if _rank_apply and _idx < len(_rank_values):
                _pct = float(_rank_values[_idx]) * 100.0
                if _pct < _rank_pct_min:
                    _ns_buy_gate_note(summary, _sig, "rank_below_min")
                    summary["skipped"].append(
                        {"short": _sig.get("short_code"), "reason": "rank_below_min"})
                    continue
            J["cash"] = _run_round_buy_signal(
                ContextInfo, _sym, _ctx, _sig, _mode, _sday, _snow,
                summary, positions, deals, loss_ok, day_loss,
                day_loss_limit, emergency, total, J["cash"], held_symbols,
                orders, pending_rows, sell_only_set, counter_codes)
        J["deferred_buys"] = []
    # T layer runs after strategic signals and before the stale-cancel sweep.
    if PARAMS.get("t_enabled") and PARAMS.get("t_signal_codes"):
        try:
            _run_t(ContextInfo, moment, orders, positions, deals, J["cash"], total, day, summary)
        except Exception as exc:  # noqa: BLE001 -- T must never break the main round
            _warn_once("t_layer", "T layer raised: " + repr(exc)[:120])
    cancelled = cancel_leg(ContextInfo, orders, moment)
    summary["cancelled"] = cancelled
    # [SIGNAL-HEAT-FILL] cancel-after bounded refill via the full buy chain.
    _signal_heat_fill(ContextInfo, J, cancelled, now_ts, _STATE.get("scan_gen") or 0)
    # Publish the sell-obs window snapshot for the next carrier reload.
    try:
        _sell_obs_snapshot_emit(day, now_ts)
    except Exception as exc:  # noqa: BLE001 - diagnosis only, never trade
        _log("WARN sell_obs_emit_error")
    # VWAP-PULLBACK-BOX (2026-12-22): low-priority local history self-calibration.
    try:
        _vwap_pullback_box_pump(ContextInfo, moment)
    except Exception:  # noqa: BLE001
        pass
    # MINUTE-K-BOX (2026-12-22): low-priority upload pump, after all trade legs.
    try:
        _minute_bars_pump(ContextInfo, moment)
    except Exception:  # noqa: BLE001
        pass
    # DAILY-BARS-BOX (2026-12-28): low-priority daily upload pump.
    try:
        _daily_bars_pump(ContextInfo, moment)
    except Exception:  # noqa: BLE001
        pass
def run_round(ContextInfo, moment):
    """One round: rebuild from the counter, decide, then act. Returns a summary.
    Gate order follows the plan section 2 chain (fail-closed on missing data).
    Never raises: a round that cannot see the counter places nothing.
    """
    summary = _new_round_summary(); _STATE["cash_probe_done"] = False  # CASH-PROBE: allow one new candidate this round
    _STATE["scan_gen"] = int(_to_float(_STATE.get("scan_gen"), 0.0) or 0.0) + 1
    _STATE["round_moment"] = moment; _STATE["round_tick_ns"] = "full"
    # Refuse the whole round outside the two cash sessions; downloads stay alive.
    allowed, why = _trade_session_ok(moment)
    if not allowed:
        _pump_legacy_downloads(ContextInfo)
        if why == "outside_trading_session":
            for _pump in (lambda: _minute_bars_pump(ContextInfo, moment), lambda: _daily_bars_pump(ContextInfo, moment)):
                try: _pump()
                except Exception: pass  # noqa: BLE001
        summary["reason"] = why; summary["skipped"].append({"short": "-", "reason": why}); return summary
    J = _run_round_prepare(ContextInfo, moment, summary)
    if J is None: return summary
    _buy_scan_gen_next()
    positions = J["positions"]; symbols = J["symbols"]
    _batch_ticks(ContextInfo, symbols, positions)
    for symbol in symbols: _run_round_one_symbol(J, symbol)
    _run_round_finish(ContextInfo, J, moment)
    return summary
def _buy_scan_gen_next():
    """Advance the full-scan pass generation used by the buy confirm window."""
    cur = _to_float(_STATE.get("buy_scan_gen"), 0.0) or 0.0
    nxt = int(cur) + 1
    _STATE["buy_scan_gen"] = nxt
    return nxt
def _full_scan_pump(ContextInfo, moment):
    """Advance one bounded slice of the full-market scan job per tick."""
    summary = _new_round_summary(); allowed, why = _trade_session_ok(moment)
    if not allowed:
        _STATE["full_scan_job"] = None; _pump_legacy_downloads(ContextInfo)
        summary["reason"] = why; summary["skipped"].append({"short": "-", "reason": why}); return summary
    day = day_key(moment); job = _STATE.get("full_scan_job")
    if not isinstance(job, dict) or job.get("day") != day:
        _STATE["full_scan_job"] = None; J = _run_round_prepare(ContextInfo, moment, summary)
        if J is None: return summary
        _buy_scan_gen_next()
        job = {"day": J["day"], "symbols": list(J["symbols"]), "idx": 0, "J": J}
    J = job.get("J")
    if not isinstance(J, dict): _STATE["full_scan_job"] = None; return summary
    J["summary"] = summary; J["moment"] = moment; symbols = job["symbols"]
    batch = max(1, int(_to_float(PARAMS.get("full_scan_batch_symbols"), 120) or 0)); slices = max(1, int(_to_float(PARAMS.get("full_scan_slices_per_tick"), 1) or 0))
    total_slices = max(1, (len(symbols) + batch - 1) // batch)
    for _ in range(slices):
        idx = int(job.get("idx") or 0)
        if idx >= len(symbols): _run_round_finish(ContextInfo, J, moment); _STATE["full_scan_job"] = None; return summary
        positions = _positions(); J["positions"] = positions; _STATE["round_moment"] = moment; _STATE["round_tick_ns"] = "full"; chunk = symbols[idx:idx + batch]
        # [P1-BOX-ROUND-SYMBOL-EXCEPTION] Isolate per-symbol/batch exceptions so one bad
        # symbol never aborts remaining symbols or _run_round_finish.
        try:
            _batch_ticks(ContextInfo, chunk, positions, namespace="full", slice_tag="%d/%d" % (idx // batch + 1, total_slices))
        except Exception as exc:  # noqa: BLE001 - diagnostic only, never break the slice
            _warn_once("full_scan_batch", "batch_ticks raised %s" % repr(exc)[:100])
        for symbol in chunk:
            try:
                _run_round_one_symbol(J, symbol, positions)
            except Exception as exc:  # noqa: BLE001 - isolate one symbol
                _warn_once("symbol_round", "symbol=%s raised %s" % (symbol, repr(exc)[:100]))
                summary["skipped"].append({"short": symbol, "reason": "symbol_round_error"})
        idx += len(chunk); job["idx"] = idx
        if idx >= len(symbols): _run_round_finish(ContextInfo, J, moment); _STATE["full_scan_job"] = None; return summary
    _STATE["full_scan_job"] = job; return summary
def run_held_protection_round(ContextInfo, moment):
    """High-frequency held-only protection round (builtin sell ladder only)."""
    summary = _new_round_summary(); orders, ok = _live_orders()
    if not ok: summary["reason"] = "counter_order_table_unreadable"; return summary
    positions = _positions()
    if positions is None: summary["reason"] = "counter_position_table_unreadable"; return summary
    held = {sym: row for sym, row in positions.items() if _to_float((row or {}).get("qty"), 0.0) > 0.0}
    if not held: return summary
    cash_raw = _cash(); total = _account_total_asset()
    cash, deals, day, day_loss, loss_ok, day_loss_limit, emergency, held_symbols = _run_round_risk_prepare(positions, total, cash_raw, moment, summary)
    counter_codes = set(row["short_code"] for row in orders if not row.get("cancel_like")); now_ts = _now_ts()
    _STATE["round_moment"] = moment; _STATE["round_tick_ns"] = "held"; _basis_prune(positions)
    _run_round_restore_obs(day, now_ts, positions); _batch_ticks(ContextInfo, list(held.keys()), held, namespace="held")
    for symbol in held:
        ctx, bull, now_ts = _run_round_ctx_prep(ContextInfo, symbol, moment, orders, positions, cash, day)
        last = ctx.get("last_price")
        signals, sell_hit, seen_kinds, bull, line_now = _run_round_sell_ladder(symbol, ctx, day, now_ts, last, summary, bull)
        _run_round_after_signals(symbol, ctx, day, last, seen_kinds, summary)
        try: _sell_obs_snapshot_emit(day, now_ts)
        except Exception: _warn_once("sell_obs_emit", "sell_obs snapshot emit raised")
        for signal, mode in signals:
            if str(signal.get("side") or "") != "sell": continue
            _pre = _run_round_signal_precheck(signal, mode, symbol, ctx, day, summary, set(), counter_codes)
            if _pre is None: continue
            _run_round_sell_order(ContextInfo, symbol, ctx, signal, day, summary, line_now)
    try: _sell_obs_snapshot_emit(day, now_ts)
    except Exception: _log("WARN sell_obs_emit_error")
    _basis_prune(positions)
    _hkey = (len(held), len(summary["placed"]), len(summary["skipped"]))
    if summary["placed"] or _STATE.get("held_protect_log_key") != _hkey:
        _STATE["held_protect_log_key"] = _hkey
        _log("held_protect_round n=%d placed=%d skipped=%d" % _hkey)
    return summary
def _run_round_hourly_pre(moment):
    """Hourly pre-loop readouts (flow/tp/port-sell/line-shift/t_precalc_miss)."""
    _flow_log_key = "%s_%d" % (day_key(moment), moment.hour)
    if _STATE.get("flow_log_key") != _flow_log_key:
        _STATE["flow_log_key"] = _flow_log_key
        _flow_readout()
        _tp_readout()
        # PORT-SELL-GUARD 2026-12-01: one hourly ruler for both decelerators.
        # Without it, "gate absent" and "gate never fired" look identical.
        _port_sell_readout()
        # SELL-LEG-GUARD D-8: after deferral retirement, line_shift is the clue.
        _line_shift_readout()
        # SELL-LEG-GUARD D-3 (2a): a missing precalc row must not look like a
        # healthy T gate that simply found no opportunity.
        _log("t_precalc_miss=%d" % int(_STATE.get("t_precalc_miss") or 0))
        _STATE["t_precalc_miss"] = 0
def _run_round_log_views(positions, orders, cash_raw, total):
    """One-line counter views readout plus the held rows (bounded to six)."""
    # COUNTER-VIEW 2026-11-18 13:2x: the round stopped printing subscribe/probe
    # lines and the T leg stopped running, which can only mean `positions` read as
    # empty (or unreadable). Without a readout those two states are indistinguishable
    # from the log -- and "no positions" versus "table refused" lead to opposite
    # conclusions. One short line per round names both tables and both money rows.
    # 2026-11-26 P0: `ord=` counts ROWS, not readable sizes. A working buy whose
    # size fields have not been filled in yet is reserved at the single-order cap,
    # so szunk>0 means today's spend is systematically below what the caps allow
    # (deliberate fail-closed). Non-zero here is the reading that explains it.
    szunk = sum(1 for row in orders
                if row.get("terminal") is False and row.get("size_unknown")
                and str(row.get("side") or "") != "sell")
    _log("views pos=%s ord=%d raw=%s kept=%s szunk=%s cash=%s eq=%s" % (
        "na" if positions is None else len(positions), len(orders),
        _STATE.get("order_raw", "na"), _STATE.get("order_kept", "na"), szunk,
        "na" if cash_raw is None else "%.0f" % cash_raw,
        "na" if total is None else "%.0f" % total))
    # The count alone cannot answer "did the 13:0x orders actually fill?" -- a
    # position row with qty>0 for a code we just sold says the sell never reached
    # the counter, and that is a different world from "it filled and the row is
    # gone". Name the rows (bounded to six: this account will never hold more).
    if positions:
        _log("held %s" % ",".join(
            "%sx%d" % (sym, int(_to_float(row.get("qty"), 0.0) or 0.0))
            for sym, row in list(positions.items())[:6]))
def _run_round_risk_prepare(positions, total, cash_raw, moment, summary):
    """Cash floor, deal/day-loss fuse, emergency flag and held count."""
    reserve_floor = 0.0
    if total and total > 0.0:
        reserve_floor = total * float(PARAMS.get("min_cash_after_reserve_pct", 0.0))
    cash = None
    if cash_raw is not None:
        cash = cash_raw - reserve_floor
        if cash < 0.0:
            cash = 0.0
    deals = _deals()
    if positions is None:
        # Fail-closed on BOTH sides now: without the position table the exits
        # have no qty AND the buys have no concentration proof (single-stock /
        # max-positions buckets are unprovable), so neither may fire.
        summary["reason"] = "counter_position_table_unreadable"
        _warn_once("position_table", "POSITION table unreadable: buys and exits decline this round")
    if deals is None:
        # Day-loss fuse input: without fills the realized loss is UNPROVABLE,
        # and an unprovable fuse means no buys this round (never "assume fine").
        _warn_once("deal_table", "DEAL table unreadable: buys decline this round")
    day = day_key(moment)
    day_loss, loss_ok = _day_loss_pct(deals, positions, day)
    if deals is not None and not loss_ok:
        # 2027-01-02 DAY-LOSS-UNPROVEN: readable DEAL table but unprovable day-loss
        # (unknown side / non-finite values) -> explicit reason, buys stay blocked.
        _why = "day_loss_unproven"
        _warn_once(_why, "%s: day loss reading unprovable, buys decline this round" % _why)
        summary["skipped"].append({"short": "-", "reason": _why})
    # 2026-12-10 CLOUD-BOX-UNIFY ITEM-7: a 0/negative day_loss_limit_pct
    # switches the fuse OFF (leave day_loss_limit=None so the buy gate never
    # fires). Zero used to be the TIGHTEST tier -- `(-day_loss) >= 0` is always
    # true at the open -- so the value and the judgement must change together.
    day_loss_limit = None
    _dll_pct = float(PARAMS.get("day_loss_limit_pct", 0.0))
    if loss_ok and total and total > 0.0 and _dll_pct > 0.0:
        day_loss_limit = total * _dll_pct / 100.0
    emergency = bool(PARAMS.get("emergency_stop", False))
    if emergency:
        _warn_once("emergency_stop", "emergency_stop=true: every buy refused, sells unaffected")
    held_symbols = 0
    if positions is not None:
        held_symbols = len([1 for row in positions.values() if (row or {}).get("qty", 0.0) > 0.0])
    return cash, deals, day, day_loss, loss_ok, day_loss_limit, emergency, held_symbols
def _run_round_log_blind(ContextInfo, positions, day, held_symbols):
    """Hourly-deduped sell_blind receipt: held names without a last_price."""
    # P0-B sell_blind (2026-11-17): a held position with NO last_price makes the
    # stop_loss/take_profit legs return None silently -- "no trigger"
    # and "cannot see price" looked identical, so a whole day of blindness was
    # invisible. Name it, hourly-deduped so it never becomes round_skips noise
    # (4 rows / 5s would train the operator to ignore real alerts). This is the
    # leg's own receipt that subscription either worked or did not.
    if positions:
        blind = 0
        for symbol, row in positions.items():
            if not row or float(row.get("qty", 0.0) or 0.0) <= 0.0:
                continue
            tick = _tick_of(ContextInfo, symbol)
            if not tick.get("last_price"):
                blind += 1
        blind_key = "blind_%s" % day
        if blind > 0 and _STATE.get("blind_log_key") != blind_key:
            _STATE["blind_log_key"] = blind_key
            _log("sell_blind held_without_price=%d total_held=%d" % (blind, held_symbols))
def _run_round_restore_obs(day, now_ts, positions):
    """Restore the same-day sell observation window after a carrier reload."""
    # SELL-OBS-HOTRELOAD 2026-12-18: one fresh same-day snapshot may restore the
    # unconfirmed sell window after a carrier reload. Wrapped so a malformed
    # snapshot can never abort the trading round (fail-closed to legacy).
    try:
        _sell_obs_restore(day, now_ts, positions)
        _sell_obs_prune_positions(day, positions)
    except Exception as exc:  # noqa: BLE001 - a diagnosis leg must not trade
        _log("WARN sell_obs_restore_error")
def _run_round_log_hourly(symbols, day, moment, total, cash_raw):
    """Hourly data-health / budget-gate / shadow / errors / pattern-pool lines."""
    # DATA-HEALTH: hourly one-line coverage log so a silent download failure is
    # visible in the log pane (2026-11-11 review finding -- never fail silently).
    # READING GUIDE (owner 2026-11-18): one line per hour AND the counters live
    # only in _STATE -- a client/strategy restart clears them, so the FIRST line
    # after a restart showing 0/1000 is an ARTEFACT (bars not re-counted yet),
    # NOT proof that downloads failed. Judge coverage from the steady-state
    # lines after the first hour, never from that first post-restart frame.
    cov_key = "%s_%d" % (day, moment.hour)
    if _STATE.get("cov_log_key") != cov_key:
        _STATE["cov_log_key"] = cov_key
        cov = _STATE.get("bars_cov") or {}
        covered = sum(1 for sym in symbols if cov.get(sym))
        _log("data_health bars_coverage=%d/%d precalc=%d" % (
            covered, len(symbols), len(PARAMS.get("precalc") or {})))
        sso = _STATE.get("scan_sell_only") or {}
        _log("scan_sell_only held=%d bars_miss=%d dropped_buys=%d" % (
            int(sso.get("held") or 0), int(sso.get("bars_miss") or 0),
            int(sso.get("dropped_buys") or 0)))
        _STATE["scan_sell_only"] = {}
        _soc = _STATE.get("sell_obs_counters") or {}
        _sof = sum(int(v or 0) for k, v in _soc.items()
                   if str(k).startswith("sell_obs_restore_fail_"))
        _log("sell_obs_stats emit_total=%d restore_ok=%d restore_fail=%d" % (
            int(_soc.get("sell_obs_emit_total") or 0),
            int(_soc.get("sell_obs_restore_ok_total") or 0), _sof))
        _lds = _STATE.get("limit_down_shadow") or {}
        _ldc = _STATE.get("sell_obs_counters") or {}
        _log("limit_down_shadow eval=%d sealed=%d strong=%d unsealed=%d" % (
            int(_lds.get("eval") or 0), int(_lds.get("sealed") or 0),
            int(_lds.get("strong") or 0),
            int(_ldc.get("limit_down_unsealed_total") or 0)))
    # BUDGET-GATE: hourly one-line, beside data_health -- shows that factor
    # composites DID pass on a full-position day (owner request 13:40 2026-11-16).
    bg = _STATE.get("budget_gate") or {}
    if bg.get("n") and bg.get("logged_key") != cov_key:
        _STATE["budget_gate"]["logged_key"] = cov_key
        try:
            reserve = float(total or 0.0) * float(
                PARAMS.get("min_cash_after_reserve_pct") or 0.0)
        except (TypeError, ValueError):
            reserve = 0.0
        _log("budget_gate rules_passed_but_no_budget=%d best_score=%.1f code=%s cash=%.0f reserve_floor=%.0f" % (
            int(bg.get("n", 0)), float(bg.get("best") or 0.0),
            str(bg.get("code") or "-"), float(cash_raw or 0.0), reserve))
    # RULE-SHADOW-HITS (W2 2026-12-09): shadow ported rules are real signals that
    # are deliberately not spent. One hourly line beside data_health names the
    # kind and up to 6 short codes, so "the rule is still in shadow" is visible
    # instead of a silent skip. Pure observation -- never feeds a gate.
    sh = _STATE.get("shadow_hits") or {}
    if sh.get("n") and sh.get("logged_key") != cov_key:
        _STATE["shadow_hits"]["logged_key"] = cov_key
        _log("rule_shadow_hits kind=%s n=%d codes=%s" % (
            str(sh.get("kind") or "-"), int(sh.get("n", 0)),
            ",".join((sh.get("codes") or [])[:6]) +
            ("+N" if len(sh.get("codes") or []) > 6 else "")))
        _STATE["shadow_hits"] = {}
    # RULE-SHADOW-HITS-CLOUD 2026-12-27: append one structured ASCII marker
    # per hour for cloud collection. Observation only; old lines above stay
    # byte-identical.
    cloud_hits = _STATE.get("shadow_hits_cloud") or {}
    if cloud_hits.get("n"):
        cloud_line = _rule_shadow_hits_encode(day, _now_ts(), cloud_hits)
        if cloud_line:
            _log(cloud_line)
        _STATE["shadow_hits_cloud"] = {"n": 0, "codes": [], "rules": {}}
    for _bk, _b in sorted(list((_STATE.pop("shadow_hits_by_rule", {}) or {}).items())):
        if _b.get("n"): _log("rule_shadow_hits kind=%s n=%d rule_id=%s" % (str(_b.get("kind") or "-"), int(_b["n"]), str(_b.get("rule_id") or "-")))
    # ROUND-ERRORS (W4): hourly one-line window counter, beside data_health.
    # The daily verdict stays the log grep -- this counter resets on hot reload,
    # so `since` is what tells a restart apart from a clean day.
    er = _STATE.get("round_errors") or {}
    if er.get("logged_key") != cov_key:
        _STATE.setdefault("round_errors", {})["logged_key"] = cov_key
        # Beijing wall clock, same idiom as _epoch_hhmmss_cn (see 2026-12-10
        # note there: raw `% 86400` printed UTC and read as "8 hours ago").
        since = _epoch_hhmmss_cn(er.get("since")) or "-"
        _log("round_errors total=%d since=%s last=%s" % (
            int(er.get("total") or 0), since, str(er.get("last") or "-")))
    # PATTERN-TPOOL (2026-12-04, plan section 1.2 item 6): hourly one-line beside data_health -- proves on
    # the box that pattern strategies really took T-pool money. Only printed when at least one
    # order took the pool; "no line" means no pattern order this hour, not "feature missing"
    # (that is what the cloud's pattern_pool=off / 'PATTERN-TPOOL not enabled' line answers).
    pp = _STATE.get("pattern_pool") or {}
    if pp.get("n") and pp.get("logged_key") != cov_key:
        _log("pattern_pool exempt_orders=%d added_room=%.0f" % (
            int(pp.get("n") or 0), float(pp.get("amt") or 0.0)))
        _STATE["pattern_pool"] = {"logged_key": cov_key}
def _held_fresh_tick_refresh(ContextInfo, symbol, positions):
    """One live tick for a held symbol, written into the current round namespace."""
    if not PARAMS.get("protective_held_fresh_tick_enabled"): return
    row = (positions or {}).get(symbol) if isinstance(positions, dict) else None
    if (_to_float((row or {}).get("qty"), 0.0) or 0.0) <= 0.0: return
    try: fresh = _fresh_tick_of(ContextInfo, symbol)
    except Exception: fresh = {}
    if not isinstance(fresh, dict) or not fresh: return
    last = _to_float(fresh.get("last_price"), None)
    if last is None or not math.isfinite(last) or last <= 0.0: return
    if str(_STATE.get("round_tick_ns") or "full") == "held":
        snap = _STATE.get("tick_snapshot_held")
        if not isinstance(snap, dict): snap = {}; _STATE["tick_snapshot_held"] = snap
        snap[symbol] = fresh; _STATE["tick_snapshot_held_round"] = _STATE.get("round_moment")
    else:
        snap = _STATE.get("tick_snapshot")
        if not isinstance(snap, dict): snap = {}; _STATE["tick_snapshot"] = snap
        snap[symbol] = fresh; _STATE["tick_snapshot_round"] = _STATE.get("round_moment")
def _fresh_protective_verify(ContextInfo, symbol, signal, ctx, day, line_now):
    """One live tick before any protective sell. Returns (signal, ok, reason)."""
    leg = _protective_leg_of_signal(signal)
    if not leg or not PARAMS.get("protective_fresh_recheck_enabled"): return signal, True, ""
    snap = ctx.get("last_price") if isinstance(ctx, dict) else None; fresh = _fresh_tick_of(ContextInfo, symbol); last = None
    if isinstance(fresh, dict):
        last = _to_float(fresh.get("last_price"), None)
        if last is not None and (not math.isfinite(last) or last <= 0.0): last = None
        if last is None:
            bid = _to_float(fresh.get("bid1"), None)
            if bid is not None and math.isfinite(bid) and bid > 0.0: last = bid
    cost = ctx.get("protective_cost") if PARAMS.get("protective_cost_freeze_enabled") else ctx.get("position_cost")
    costv = _to_float(cost, None)
    if costv is not None and (not math.isfinite(costv) or costv <= 0.0): costv = None
    line = _to_float(line_now, None)
    if line is None or not math.isfinite(line) or line <= 0.0:
        line = _to_float((_STATE.get("sell_lines") or {}).get((day, symbol, leg)), None)
    if line is None or not math.isfinite(line) or line <= 0.0: line = _to_float(signal.get("price"), None)
    if line is None or not math.isfinite(line) or line <= 0.0: line = None
    _fok = True; _fwhy = "-"
    if last is None or line is None: _fok = False; _fwhy = "protective_fresh_unavailable"
    else:
        buf = _to_float(PARAMS.get("sell_confirm_reset_buffer_pct"), 0.0) or 0.0
        if PARAMS.get("protective_waterline_enabled"):
            if costv is not None and last >= costv: _fok = False; _fwhy = "protective_fresh_veto_above_water"
            elif last > line or (buf > 0.0 and last > line * (1.0 + buf / 100.0)): _fok = False; _fwhy = "protective_fresh_veto_recovered"
        elif last > line: _fok = False; _fwhy = "protective_fresh_veto_recovered"
    if _fwhy in ("protective_fresh_veto_above_water", "protective_fresh_veto_recovered"):
        obs = _STATE.get("sell_obs")
        if isinstance(obs, dict): obs.pop((day, symbol, leg), None)
        try: _sell_obs_clear(day, symbol, leg, last)
        except Exception: pass
    _log("PROTECTIVE_FRESH_CHECK v=1 day=%s at=%s sym=%s leg=%s snap=%s fresh=%s cost=%s line=%s result=%s reason=%s" % (
        str(day), _epoch_hhmmss_cn(_now_ts()) or "-", str(symbol), str(leg),
        _prot_fmt(snap), _prot_fmt(last), _prot_fmt(costv), _prot_fmt(line), "ok" if _fok else "veto", _fwhy))
    return signal, _fok, _fwhy
def _run_round_ctx_prep(ContextInfo, symbol, moment, orders, positions, cash, day):
    """Build one symbol's decision context and roll the live/bull readings."""
    if PARAMS.get("protective_held_fresh_tick_enabled"):
        _held_fresh_tick_refresh(ContextInfo, symbol, positions)
    ctx = build_context(ContextInfo, symbol, moment, orders, positions, cash)
    try:
        _limit_down_track(symbol, ctx, day, _now_ts())
    except Exception as exc:  # noqa: BLE001 - guard must never abort the round
        _warn_once("limit_down_track_error",
                   "limit_down track failed: %s" % repr(exc)[:100])
    signals = []
    # STOP-LADDER 2026-11-20 (owner; retuned 2026-12-01): -4% trims half,
    # -7% clears the whole position. Order is the risk order.
    # SELL-LEG-GUARD D-5/D-6 (2026-12-01): the old `rule_bull_override`
    # ("hold instead of trim") is RETIRED -- a long signal now WIDENS the
    # lines (shift), it never suppresses an evaluation. Sells are therefore
    # computed FIRST and a live/pending sell blocks the same-round buy.
    now_ts = _now_ts()
    _live = _state_live_roll(day)
    if ctx.get("last_price") is not None:
        _live["priced"] += 1
        _live["at"] = now_ts
    bull = rule_pullback_buy(PARAMS, ctx)
    # Feed the pure shift function its two carrier-side verdicts. The box
    # has no Go-style `Bear.Verified` tri-state: a baked risk-list hit or a
    # negative signed D1 score is the closest honest equivalent. The
    # timestamp gives `sig_shift_signal_max_age_sec` a real meaning instead
    # of treating every old pullback signal as fresh.
    ctx["_sell_bear_hit"] = bool(_risk_reason(symbol))
    _bull_key = (day, _bare(symbol))
    _bull_at_book = _STATE.setdefault("sell_bull_at", {})
    if bull:
        _bull_at_book[_bull_key] = now_ts
        ctx["_sell_bull_active"] = True
        ctx["_sell_bull_at"] = now_ts
        _state_live_add(day, now_ts, bull)
    else:
        ctx["_sell_bull_active"] = False
        ctx["_sell_bull_at"] = None
    _line_shift_tally(_shifted_lines(PARAMS, ctx), symbol)
    return ctx, bull, now_ts
def _run_round_sell_ladder(symbol, ctx, day, now_ts, last, summary, bull):
    """Builtin sell ladder in risk order; returns signals/hit/seen/line_now.
    P3 2026-12-22 (000521): every leg is evaluated each round and a pending
    higher-priority leg no longer blocks a lower-priority leg (for example
    stop_loss pending while reduce is confirmed). All hit legs stay in
    seen_kinds so their observation clocks keep advancing; the first
    confirmed leg in risk order is executed. `_confirm_sell` signature and
    its five call sites are unchanged.
    """
    signals = []
    line_now = None
    last_line = None
    seen_kinds = set()
    sell_hit = False
    confirmed = []
    hit_lines = {}
    for kind, rule in (("stop_loss", rule_stop_loss),
                       ("reduce", rule_reduce_position),
                       ("take_profit_clear", rule_take_profit_clear),
                       ("take_profit", rule_take_profit)):
        hit = rule(PARAMS, ctx)
        gate_why = ctx.pop("_tp_gate_reason", None)
        _stop_guard = ctx.pop("_stop_guard_reason", None)
        _waterline = ctx.pop("_waterline_reason", None)
        leg_line = ctx.pop("_tp_line_price", None)
        line_now = leg_line
        last_line = leg_line
        if not hit:
            if gate_why:
                summary["below_cost"].append({"short": "", "reason": gate_why})
            if _stop_guard:
                summary["skipped"].append({"short": "", "code": symbol,
                                           "reason": _stop_guard})
            if _waterline:
                summary["skipped"].append({"short": "", "code": symbol,
                                           "reason": "protective_waterline"})
                _log("PROTECTIVE_WATERLINE v=1 day=%s at=%s sym=%s act=veto reason=%s cost=%s line=%s last=%s" % (
                    str(day), _epoch_hhmmss_cn(now_ts) or "-", str(symbol),
                    str(_waterline), _prot_fmt(_prot_cost_of_ctx(ctx)),
                    _prot_fmt(leg_line), _prot_fmt(last)))
            continue
        sell_hit = True
        _state_live_add(day, now_ts, hit)
        plan_now = _tp_plan_of(day, symbol) or {}
        _pool_action = str(plan_now.get("pool_action") or "")
        if kind == "take_profit" and (
                plan_now.get("defensive") or _pool_action in ("hold_and_t", "reduce_only")):
            summary["skipped"].append({"short": hit.get("short_code", ""),
                                       "code": symbol, "reason": "defensive_skip_tp"})
            continue
        seen_kinds.add(kind)
        _STATE.setdefault("sell_lines", {})[(day, symbol, kind)] = line_now
        if gate_why:
            summary["below_cost"].append({"short": hit["short_code"],
                                          "reason": gate_why})
        hit_lines[kind] = line_now
        if kind == "take_profit":
            ok = _confirm_sell(day, symbol, kind, now_ts, last)
            if not ok:
                bull = None
                summary["skipped"].append({"short": hit["short_code"],
                                           "reason": _sell_pending_reason(day, symbol, kind)})
        elif kind == "take_profit_clear":
            ok = _confirm_sell(day, symbol, kind, now_ts, last, rebound=False)
            if not ok:
                bull = None
                summary["skipped"].append({"short": hit["short_code"],
                                           "reason": _sell_pending_reason(day, symbol, kind)})
        elif kind == "stop_loss":
            ok = _confirm_sell(day, symbol, kind, now_ts, last)
            if not ok:
                bull = None
                summary["skipped"].append({"short": hit["short_code"],
                                           "reason": _sell_pending_reason(day, symbol, kind)})
        elif kind == "reduce":
            ok = _confirm_sell(day, symbol, kind, now_ts, last)
            if not ok:
                bull = None
                summary["skipped"].append({"short": hit["short_code"],
                                           "reason": _sell_pending_reason(day, symbol, kind)})
        else:
            ok = False
        if ok:
            confirmed.append((kind, hit, leg_line))
    if confirmed:
        _kind, hit, line_now = confirmed[0]
        signals = [(hit, "live")]
    elif hit_lines:
        line_now = hit_lines.get(next(iter(hit_lines)))
    else:
        line_now = last_line
    return signals, sell_hit, seen_kinds, bull, line_now
def _rule_arm_override(params, rule_id):
    # Check both factor_rules and pattern_rules; live participates in override (pattern_template base is shadow).
    if not rule_id:
        return ""
    for key in ("factor_rules", "pattern_rules"):
        for r in (params.get(key) or []):
            if isinstance(r, dict) and r.get("id") == rule_id:
                arm = r.get("rule_arm")
                if arm in ("off", "shadow", "live"):
                    return arm
                return "shadow" if r.get("shadow") is True else ""
    return ""
def _run_round_after_signals(symbol, ctx, day, last, seen_kinds, summary):
    """Reset unhit sell clocks and aggregate the budget-gate counter."""
    # A sell kind that did not hit this round resets its clock.
    # 2026-11-27: MUST run after the ported-rule loop, otherwise every
    # ported sell loses its clock before it can be confirmed.
    for kind in (("stop_loss", "take_profit_clear", "reduce") +
                 tuple(sorted(_PORTED_RULES))):
        if kind not in seen_kinds:
            _sell_obs_clear(day, symbol, kind, last)
    # BUDGET-GATE (2026-11-16 owner): the rules layer marks ctx when a factor
    # composite PASSED but entry_amount was None (full position + reserve
    # floor) -- aggregate per round here; the hourly log beside data_health
    # prints it so a full-position day still shows the engine working.
    nb = ctx.pop("_passed_but_no_budget", 0)
    if nb:
        agg = _STATE.setdefault("budget_gate", {})
        agg["n"] = int(agg.get("n", 0)) + int(nb)
        best = float(ctx.get("_passed_but_no_budget_best") or 0.0)
        if best > float(agg.get("best") or 0.0):
            agg["best"] = best
            agg["code"] = ctx.get("_passed_but_no_budget_code") or ""
def _run_round_signal_precheck(signal, mode, symbol, ctx, day, summary,
                               sell_only_set, counter_codes):
    """Shadow/sell-only/already-sent/window/fillable/intent precheck."""
    if signal.get("side") not in ("buy", "sell"):
        if mode == "live":
            summary["skipped"].append({"short": str(signal.get("short_code") or ""),
                                       "reason": "pretrade_side_invalid"})
        return None
    if mode != "live":
        # shadow/off: counted in the round summary, never sent. The
        # >=5-day shadow window against the engine is the price of
        # porting a re-calibrated threshold; spending during it is not.
        if mode == "shadow":
            sh = _STATE.setdefault("shadow_hits", {"n": 0, "codes": []})
            sh["n"] = int(sh.get("n") or 0) + 1
            sh["kind"] = signal.get("kind") or sh.get("kind") or "-"
            codes = sh.setdefault("codes", [])
            code = str(signal.get("short_code") or "-")
            if code not in codes:
                codes.append(code)
            rid = str(signal.get("rule_id") or "-"); sh["rule_id"] = rid
            b = _STATE.setdefault("shadow_hits_by_rule", {}).setdefault((str(sh.get("kind") or "-"), rid), {"kind": str(sh.get("kind") or "-"), "rule_id": rid, "n": 0})
            b["n"] = int(b.get("n") or 0) + 1
            cloud = _STATE.setdefault(
                "shadow_hits_cloud", {"n": 0, "codes": [], "rules": {}})
            cloud["n"] = int(cloud.get("n") or 0) + 1
            cloud_codes = cloud.setdefault("codes", [])
            if code not in cloud_codes and len(cloud_codes) < _RULE_SHADOW_HITS_MAX_CODES:
                cloud_codes.append(code)
            cloud_rules = cloud.setdefault("rules", {})
            cloud_key = (str(sh.get("kind") or "-"), rid)
            if cloud_key in cloud_rules:
                cloud_rule = cloud_rules.get(cloud_key) or {}
                cloud_rule["n"] = int(cloud_rule.get("n") or 0) + 1
                cloud_rules[cloud_key] = cloud_rule
            elif len(cloud_rules) < _RULE_SHADOW_HITS_MAX_RULES:
                cloud_rules[cloud_key] = {
                    "kind": str(sh.get("kind") or "-"),
                    "rule_id": rid,
                    "n": 1,
                }
            else:
                cloud["overflow"] = int(cloud.get("overflow") or 0) + 1
        summary["skipped"].append({"short": signal["short_code"],
                                   "reason": "rule_" + mode})
        return None
    if symbol in sell_only_set and str(signal.get("side") or "") != "sell":
        # D-0: a held code outside the baked pool is here to EXIT,
        # never to be entered. Drop it before round_signals / already_sent
        # bookkeeping so a rejected buy cannot shadow a real sell.
        _sso = _STATE.setdefault("scan_sell_only", {})
        _sso["dropped_buys"] = int(_sso.get("dropped_buys") or 0) + 1
        summary["skipped"].append({"short": signal["short_code"],
                                   "reason": "sell_only_universe"})
        return None
    # F5 2026-11-25: record this round's LIVE signal per (symbol, side)
    # so the T leg can answer "is there a fresh verdict on this name?"
    # with a reading instead of a guess (rules_t.t_signal_gate's
    # candidate B, and the sell-side veto). Only the first hit per side
    # is kept: the T leg needs existence, not a list.
    _rs = _STATE.get("round_signals")
    if not isinstance(_rs, dict) or str(_rs.get("day") or "") != str(day):
        _rs = {"day": day, "buy": {}, "sell": {}}
        _STATE["round_signals"] = _rs
    _side = str(signal.get("side") or "")
    if _side in ("buy", "sell"):
        _rs[_side].setdefault(_bare(symbol), str(signal["short_code"]))
    short = signal["short_code"]
    # NEWS-GATE (owner ruling R10) sell acceleration: force_sell_boost
    # (negative-D1 holdings) SELLS are exempt from the same-day
    # already_sent dedup so a close-out level bearish case can keep
    # working its exit legs (staged sells). Oversell is bounded by the
    # T+1 can_use hard cap, not by dedup. Buys are NOT exempt.
    _boosted_sell = (signal["side"] == "sell"
                     and short in (PARAMS.get("force_sell_boost") or {}))
    if short in counter_codes or (not _boosted_sell and (day, symbol, short) in _STATE["sent"]):
        summary["skipped"].append({"short": short, "reason": "already_sent"})
        return None
    if _boosted_sell:
        print("[local_strategy] force_sell_boost sell %s (negative-D1 holding)" % short)
    allowed, why = rule_no_new_order_window(PARAMS, ctx)
    if not allowed:
        summary["skipped"].append({"short": short, "reason": why})
        return None
    if not rule_ops_frequency_ok(PARAMS, ctx):
        summary["skipped"].append({"short": short, "reason": "ops_frequency_exceeded"})
        return None
    fillable, why = rule_fillable(PARAMS, ctx, signal["side"])
    if not fillable:
        summary["skipped"].append({"short": short, "reason": why})
        return None
    intent = _intent_of(signal, ctx.get("position_qty"))
    _pyramid_ok = bool(intent == "add"
                       and _pyramid_add_ok(PARAMS, ctx, day, symbol))
    ctx["_pyramid_add"] = _pyramid_ok
    return short, intent, _pyramid_ok
def _run_round_buy_precheck(symbol, ctx, signal, short, day, now_ts, summary,
                            orders, intent, _pyramid_ok):
    """Buy-side prechecks: same-symbol-day, rebuy blocks, quadrant, side policy."""
    if ((day, symbol) in _STATE["buy_intents"] and intent != "t_leg"
            and not _pyramid_ok):
        # One buy intent per symbol per day (plan 1.3 item 1): a
        # second live signal on the same name must not stack.
        summary["skipped"].append({"short": short, "reason": "same_symbol_day"})
        return None
    # TP-REBUY-BLOCK 2026-11-24 (owner ruling 7): a name that took
    # profit today is not re-entered today. The evidence is the
    # counter's own rows, ANY status -- a cancelled TP never traded,
    # but it did open the ladder, and the direction here is
    # "do not chase a name we just sold into strength". The T leg
    # is exempt: it carries its own sizing chain and is a round
    # trip, not a re-entry.
    _tp_fired_today = bool(PARAMS.get("tp_rebuy_block") and intent in ("new", "add")
                           and _tp_fired(day, symbol, orders))
    if _tp_fired_today:
        _tp_tally_bucket("blocked").add(symbol)
        summary["skipped"].append({"short": short, "reason": "tp_rebuy_block"})
        return None
    # STOP-LOSS-RISK-ADAPTIVE 2026-12-17: same-day re-entry block after a
    # confirmed stop/trim placement (new/add only; t_leg is exempt).
    _stop_fired_today = bool(PARAMS.get("stop_loss_rebuy_block")
                             and intent in ("new", "add")
                             and _stop_fired(day, symbol, orders))
    if _stop_fired_today:
        summary["skipped"].append({"short": short,
                                   "reason": "stop_loss_rebuy_block"})
        return None
    # FLOW-QUADRANT 2026-11-20: the ONLY hard veto this carrier takes
    # from the four-quadrant reading is "do not fish the bottom"
    # (bear market + volume surge + account already at/above its
    # relative target tier). Every other quadrant is expressed in the
    # amount blend, never as a gate. A range/unknown regime never
    # blocks, and the T leg is intentionally exempt (it has its own
    # t_allowed_by_sizing chain and must keep running in a range tape).
    _quadrant = (_STATE.get("round_flow") or {}).get("quadrant") or {}
    # Golden-pit buyback window: side policy (including the quadrant
    # hard veto) stops controlling buys after full_at.
    _fullrel_now = side_buy_full_release(PARAMS, ctx.get("hhmm") or _hhmm_now())
    if intent in ("new", "add") and _quadrant.get("block") and not _fullrel_now:
        summary["skipped"].append({"short": short, "reason": "flow_quadrant_block"})
        return None
    _side_stable = _side_left_stable(signal, ctx, now_ts)
    _side_ok, _side_why = side_buy_allowed(
        PARAMS, ctx, signal, intent, ctx.get("position_qty"), _tp_fired_today,
        ((day, symbol) in _STATE["buy_intents"]) and not _pyramid_ok,
        _side_stable, ctx.get("hhmm") or _hhmm_now())
    if not _side_ok:
        summary["skipped"].append({"short": short, "reason": _side_why})
        return None
    return _tp_fired_today
def _run_round_sell_order(ContextInfo, symbol, ctx, signal, day, summary, line_now):
    """Sell-side order chain: can_use clamp, port guard, band clamp, requote, place."""
    short = signal["short_code"]
    # Sell chain (tomorrow's 000520 disposal runs through here): the
    # T+1 sellable qty is a HARD bound. An unreadable can_use refuses
    # the exit (fail-closed); a qty above can_use is clipped down to
    # whole lots rather than sent into a reject.
    can_use = ctx.get("can_use_qty")
    if can_use is None:
        summary["skipped"].append({"short": short, "reason": "can_use_unknown"})
        return
    # PORT-SELL-GUARD 2026-12-01 (owner ruling): the two decelerators
    # run here -- can_use is proven readable (so `can_use_unknown`
    # keeps its fail-closed meaning without burning a deferral round)
    # and the lot clamp below still governs the sendable size. This
    # is the ONLY interception point: built-in legs, shadow legs and
    # the T leg are excluded inside the guard by kind, so their
    # already-signed semantics stay byte-for-byte.
    _g_action, _g_qty, _g_reason = _port_sell_guard(PARAMS, ctx, signal, day)
    if _g_action == "defer":
        summary["skipped"].append({"short": short, "reason": _g_reason})
        return
    if _g_action == "half":
        if _g_qty is None:
            summary["skipped"].append({"short": short, "reason": _g_reason})
            return
        signal = dict(signal)
        signal["qty"] = int(_g_qty)
        signal["amount"] = round(_g_qty * (signal.get("price") or 0.0), 2)
    lot = float(PARAMS.get("lot_size") or 0.0)
    # [P2-BOX-SELL-CANUSE-LOT-FAILOPEN] Invalid lot_size (<=0/NaN/Inf) must never
    # bypass the known broker can_use qty; fail closed instead.
    if signal.get("qty", 0.0) > can_use:
        if not math.isfinite(lot) or lot <= 0.0:
            summary["skipped"].append({"short": short, "code": symbol,
                                       "reason": "can_use_lot_unknown"})
            return
        clipped = int(can_use / lot) * int(lot)
        if clipped <= 0:
            # W8: the cloud cannot locate the name from a reason alone, so
            # every skip that is caused by the frozen sellable qty carries
            # its code -- that is what turns "locked today" into "000995".
            summary["skipped"].append({"short": short, "code": symbol,
                                       "reason": "can_use_zero"})
            return
        signal = dict(signal)
        signal["qty"] = clipped
        signal["amount"] = round(clipped * (signal.get("price") or 0.0), 2)
    # SELL-PRICE-REFRESH 2026-12-23: live refresh before send; fail-closed on unreadable fresh.
    # EXEC-PRICE-POLICY 2026-12-25: policy=true uses one fresh quote + order-book
    # anchor; policy=false keeps the exact legacy refresh call byte-for-byte.
    _prot_leg = _protective_leg_of_signal(signal)
    if _prot_leg and PARAMS.get("protective_fresh_recheck_enabled"):
        signal, _fok, _fwhy = _fresh_protective_verify(
            ContextInfo, symbol, signal, ctx, day, line_now)
        if not _fok:
            summary["skipped"].append({"short": short, "code": symbol, "reason": _fwhy})
            _log("protective_fresh_veto sym=%s reason=%s" % (ascii(_bare(symbol)), _fwhy))
            return
    _idle_leg = str(signal.get("kind") or "") == "idle_exit"
    if PARAMS.get("exec_price_policy_enabled") or (
            _idle_leg and (PARAMS.get("idle_exit_cfg") or {}).get("enabled") is True):
        _fresh_quote = _fresh_quote_of(ContextInfo, symbol)
        _sell_leg = "idle_exit" if _idle_leg else str(
            signal.get("kind") or _tp_leg_of_short(short) or "sell")
        signal, _ok, _why = _exec_price_at_placement(
            PARAMS, symbol, "sell", _sell_leg, signal, ctx, _fresh_quote)
    elif _prot_leg and _protective_mode(PARAMS) == "hit":
        signal, _ok, _why = _apply_sell_hit_refresh(
            ContextInfo, symbol, signal, ctx, day, line_now)
    else:
        signal, _ok, _why = _apply_sell_price_refresh(ContextInfo, symbol, signal, ctx)
    if not _ok:
        summary["skipped"].append({"short": short, "reason": _why})
        _log("sell_price_refresh sym=%s refused=%s" % (ascii(_bare(symbol)), _why))
        return
    # HUANGTAI-TP-AUDIT-20261207 (owner ruling #2): the rule layer
    # only produces the SHIFTED line price. The board band is only
    # readable here, where both `ContextInfo` and the tick exist, so
    # every sell is clamped into today's [down, up] before it goes
    # out. A tick is a print, not a price you may rest an order at:
    # 000995 sold at 16.53 while the line was 16.608, and 002771
    # was rejected for resting outside the band.
    _clamped, _limit_src = _clamp_sell_price(
        ContextInfo, symbol, signal.get("price"), ctx)
    if _clamped is None:
        summary["skipped"].append({"short": short, "reason": "sell_limit_unknown"})
        return
    if abs(_clamped - float(signal.get("price") or 0.0)) > 0.0001:
        signal = dict(signal)
        signal["price"] = _clamped
        signal["amount"] = round(
            float(signal.get("qty") or 0.0) * _clamped, 2)
    signal["limit_source"] = _limit_src
    # SELL-EXIT W3.3: a protective leg in "hit" mode may rest BELOW its
    # criterion line (that is the whole point -- the line is a judge, not
    # a quote). Record how far below, so "we sold N% under the line" is
    # visible after the fact instead of silent. Pure observation: it
    # never touches the price, qty or any gate verdict.
    # 2026-12-08 fix: resolve the leg BEFORE the below-line readout.
    # The readout names the leg, so reading it here (it used to be
    # assigned further down) raised UnboundLocalError on any sell that
    # passed the price clamp -- i.e. the whole round died on a sell.
    _tp_leg = _tp_leg_of_short(short)
    if _tp_leg in ("take_profit", "take_profit_clear") or _prot_leg:
        try:
            _quote_px = float(signal.get("price") or 0.0)
            _line_px = float(line_now) if line_now is not None else 0.0
        except (TypeError, ValueError):
            _quote_px, _line_px = 0.0, 0.0
        if _quote_px > 0 and _line_px > 0 and _quote_px < _line_px:
            summary.setdefault("sell_price_below_line_pct", []).append({
                "short": short, "code": symbol,
                "pct": round((_line_px - _quote_px) / _line_px * 100.0, 3)})
    # HUANGTAI-TP-AUDIT-20261207 (owner ruling #3): a take-profit
    # half-sale that times out unfilled is re-placed under its own
    # short code TPR, capped by `tp_requote_max`. The original TP
    # order was already stale-cancelled (which cleared `sent`), so
    # reaching here again for the SAME code means this is a requote.
    # Stage is NOT advanced here -- only a confirmed fill does that
    # (see `_tp_stage_of`), so an unfilled requote never turns the
    # remaining position into Stage 1.
    if _tp_leg:
        # The remark carries WHY this order went out; only a
        # take-profit order has one of these reasons.
        _rebound_mode = str(PARAMS.get("tp_sell_price_mode") or "") == "rebound"
        signal["remark_reason"] = "rebound" if _rebound_mode else "tp"
    _tp_pkey = (day, _bare(symbol))
    _tp_places = int((_STATE.get("tp_place") or {}).get(_tp_pkey) or 0)
    # SELL-EXIT-20261208 (W7): the clear leg is re-placed too, under its own
    # cap, and the price is RECOMPUTED from the live bid -- re-sending the
    # stale 17.32 is exactly the 2026-12-08 five-times-no-fill loop.
    _clear_pkey = (day, _bare(symbol), "clear")
    _clear_places = int((_STATE.get("tp_place_clear") or {}).get(_clear_pkey) or 0)
    if _tp_leg == "take_profit" and _tp_places >= 1:
        _req_max = int(PARAMS.get("tp_requote_max") or 0)
        # 301600-TP-HIT: tp_requote_max <= 0 explicitly means never requote.
        if _req_max <= 0 or _tp_places - 1 >= _req_max:
            summary["skipped"].append({"short": short,
                                       "reason": "tp_requote_exhausted"})
            return
        _tpr = str(PARAMS.get("tp_requote_code") or "TPR")
        signal = dict(signal)
        signal["short_code"] = _tpr + _bare(symbol)
        signal["requote"] = _tp_places
        signal["remark_reason"] = "requote"
        # SELL-EXIT parity: in hit mode recompute from the live bid so a
        # requote never rests at the stale criterion/old-price level.
        # EXEC-PRICE-POLICY: when the new policy already priced this order from
        # its single fresh quote, the requote keeps that price (no second fetch).
        if _protective_mode(PARAMS):
            if not PARAMS.get("exec_price_policy_enabled"):
                if PARAMS.get("sell_price_refresh_enabled"):
                    # SELL-PRICE-REFRESH: requote anchor also reads a live tick.
                    _rq_tick = _fresh_tick_of(ContextInfo, symbol)
                    _anchor = _rq_tick.get("bid1")
                    if _anchor is None:
                        _anchor = _rq_tick.get("last_price")
                else:
                    _anchor = ctx.get("bid1")
                    if _anchor is None:
                        _anchor = ctx.get("last_price")
                try:
                    _anchor = float(_anchor)
                except (TypeError, ValueError):
                    _anchor = None
                if _anchor is not None:
                    _ticks = float(PARAMS.get("sell_hit_buffer_ticks") or 0.0)
                    signal["price"] = round(_anchor - _ticks * _TICK_SIZE, _PRICE_DIGITS)
                    signal["amount"] = round(
                        float(signal.get("qty") or 0.0) * signal["price"], 2)
        short = signal["short_code"]
    elif _tp_leg == "take_profit_clear" and _clear_places >= 1:
        _req_max_clear = int(PARAMS.get("tp_requote_max_clear") or 0)
        if _req_max_clear > 0 and _clear_places - 1 >= _req_max_clear:
            summary["skipped"].append({"short": short,
                                       "reason": "tt_requote_exhausted"})
            return
        if not PARAMS.get("exec_price_policy_enabled"):
            if PARAMS.get("sell_price_refresh_enabled"):
                # SELL-PRICE-REFRESH: clear-leg requote also reads a live tick.
                _rq_tick = _fresh_tick_of(ContextInfo, symbol)
                _anchor = _rq_tick.get("bid1")
                if _anchor is None:
                    _anchor = _rq_tick.get("last_price")
            else:
                _anchor = ctx.get("bid1")
                if _anchor is None:
                    _anchor = ctx.get("last_price")
            try:
                _anchor = float(_anchor)
            except (TypeError, ValueError):
                _anchor = None
            if _anchor is not None:
                _ticks = float(PARAMS.get("sell_hit_buffer_ticks") or 0.0)
                signal = dict(signal)
                signal["price"] = round(_anchor - _ticks * 0.01, 2)
                signal["amount"] = round(
                    float(signal.get("qty") or 0.0) * signal["price"], 2)
        signal["requote"] = _clear_places
        signal["remark_reason"] = "requote"
    _scenario, _kind = _admit_kind_from_short(short)
    if _idle_leg:
        # Final assertions live AFTER every reprice/requote branch, immediately
        # before the admission ticket and _place (WP3 481).
        _ipx = _to_float(signal.get("price"), None)
        _iamt = _to_float(signal.get("amount"), None)
        _iq = signal.get("qty")
        _icost = _to_float(ctx.get("protective_cost"), None)
        _iup = _to_float(ctx.get("up_stop"), None)
        _idown = _to_float(ctx.get("down_stop"), None)
        _icu = _to_float(ctx.get("can_use_qty"), None)
        if (_ipx is None or not math.isfinite(_ipx) or _ipx <= 0.0
                or _iamt is None or not math.isfinite(_iamt)
                or _icost is None or _iup is None or _idown is None or _icu is None
                or not isinstance(_iq, int) or isinstance(_iq, bool) or _iq <= 0
                or _iq > _icu or _ipx < _icost or _ipx < _idown or _ipx > _iup
                or abs(_iamt - _ipx * float(_iq)) > 0.02):
            summary["skipped"].append({"short": short, "reason": "idle_exit_final_guard"})
            _log("IDLE_EXIT_FINAL_REJECT sym=%s reason=guard" % ascii(_bare(symbol)))
            return
    if _scenario:
        _issue_permit(_scenario, _PERMIT_CALLER[_scenario], day, _admit_account(),
                      signal, kind=_kind, rule_id=signal.get("rule_id"))
    ok, why = _place(ContextInfo, signal)
    if ok:
        _STATE["sent"].add((day, symbol, short))
        if _tp_leg == "take_profit":
            _STATE.setdefault("tp_place", {})[_tp_pkey] = _tp_places + 1
        elif _tp_leg == "take_profit_clear":
            _STATE.setdefault("tp_place_clear", {})[_clear_pkey] = _clear_places + 1
        # TP-LADDER: remember the placement so the buy gate blocks a
        # same-day re-buy from the second the order goes out. The
        # LADDER stage itself is advanced only on a confirmed fill
        # (`_tp_stage_of`), never by an accepted-but-unfilled order.
        _tp_note_placed(day, symbol, short)
        _stop_note_placed(day, symbol, short)
        summary["placed"].append(short)
    else:
        summary["skipped"].append({"short": short, "reason": why})
    return
def _run_round_buy_gates(ContextInfo, symbol, ctx, signal, short, day, now_ts,
                         summary, positions, deals, loss_ok, day_loss,
                         day_loss_limit, emergency, total, cash, held_symbols,
                         intent, moment):
    """Buy-side gates: risk/day-loss/asset/news/vwap/pullback/confirm/max-positions."""
    # ---- BUY side: stage 1 filters, then the 12-gate chain ----
    if emergency:
        summary["skipped"].append({"short": short, "reason": "emergency_stop"})
        return None
    if positions is None:
        summary["skipped"].append({"short": short, "reason": "position_table_unreadable"})
        return None
    if deals is None or not loss_ok or day_loss is None:
        summary["skipped"].append({"short": short, "reason": "day_loss_unprovable"})
        return None
    if day_loss_limit is not None and (-day_loss) >= day_loss_limit:
        summary["skipped"].append({"short": short, "reason": "day_loss_limit"})
        return None
    if not _asset_guard_ok(total, cash, positions):
        summary["skipped"].append({"short": short, "reason": "asset_guard_failed"})
        return None
    risk = _risk_reason(symbol)
    if risk:
        summary["skipped"].append({"short": short, "reason": risk})
        return None
    # NEWS-GATE 2026-11-12 (owner ruling R9, same semantics as the brain
    # news gate): precalc.news_event carries the SIGNED D1 score -- a
    # negative value (explicit bearish) or the news_negative marker
    # refuses the buy (reason=d1_negative). Belt-and-suspenders with the
    # name-based risk_list_dynamic gate: this one is score-based (pregen
    # re-bakes precalc every round) and catches a stock the list missed.
    # Missing precalc = abstain, never a veto (missing data is never
    # invented). The sell chain exits earlier (line ~1335 continue).
    _pc = (PARAMS.get("precalc") or {}).get(symbol) or {}
    _nev = _pc.get("news_event")
    try:
        _nev = float(_nev) if _nev is not None else None
    except (TypeError, ValueError):
        _nev = None
    if (_nev is not None and _nev < 0.0) or _pc.get("news_negative"):
        summary["skipped"].append({"short": short, "reason": "d1_negative"})
        return None
    vwap, vwhy = _vwap_of(ctx)
    if vwap is None:
        # Q6: VWAP missing (or insane vs last) SKIPS the buy -- the same
        # fail-closed contract as the Go side's autoPlaceScaled.
        summary["skipped"].append({"short": short, "reason": vwhy})
        return None
    price = signal.get("price") or ctx.get("last_price")
    # 2026-11-13 owner ruling: buy limit = VWAP price minus 0.7%.
    # min(..., last_price) is mandatory: VWAP is a session average and
    # may sit ABOVE the last price; without the cap the "pullback"
    # order would rest above the market and lift the ask immediately.
    new_price = None
    if str(PARAMS.get("entry_price_mode") or "") == "vwap_pullback":
        pct = _to_float(PARAMS.get("vwap_pullback_pct"), 0.0)
        _pb_base_override = None
        if signal.get("kind") == "n_shape":
            _ns_pct = _to_float(PARAMS.get("vwap_pullback_pct_n_shape"), 0.0)
            if _ns_pct is not None and _ns_pct > 0.0:
                pct = _ns_pct
                _pb_base_override = _ns_pct
        # 2026-12-15 ORDER-ATTR: pct <= 0 disables soft pullback, skip
        # the whole repricing block (same semantics as the Go side).
        if pct > 0.0:
            # VWAP-PULLBACK-DYNAMIC 2026-12-21: resolve the calibrated
            # pullback pct/gap once; the chase guard and the limit price
            # MUST share the same effective pct (no split brain).
            _pb_trace = _vwap_pullback_effective_for(
                symbol, ctx, ContextInfo, moment, base_override=_pb_base_override)
            _pb_pct = _to_float(_pb_trace.get("pct"), pct)
            _pb_gap = _to_float(_pb_trace.get("gap"), _to_float(PARAMS.get("vwap_pullback_max_gap_pct"), 0.0))
            _vwap_pullback_log_once(day, short, _pb_trace)
            target = vwap * (1.0 - _pb_pct / 100.0)
            # 2026-11-26 P2: min(target, last) turned "wait for a 0.7% dip"
            # into "buy whatever the falling price is". When the market is
            # already BELOW the pullback target, the dip has run past us --
            # skip this round instead of lifting the ask into a collapse
            # (live: 002009 bought at 14.01, target 14.03, -2.1% an hour
            # later). Default ON; an explicit false restores the old cap.
            # The comparison is against the MARKET price, not the signal's
            # limit: a signal limit that already sits under the target is a
            # better entry, not a chase (replay fixtures carry price=9.7
            # with last=10.0 -- blocking that would refuse every patient
            # limit order and only keep the ones that chase).
            _last = _to_float(ctx.get("last_price"), None)
            if PARAMS.get("entry_pullback_chase_guard", True) and _last is not None \
                    and target > 0.0 and _last <= target:
                if signal.get("kind") == "n_shape":
                    summary.setdefault("ns_vwap_traces", []).append({
                        "symbol": symbol, "short": short, "vwap": vwap,
                        "last": _last, "target": target, "pct_eff": _pb_pct,
                        "gap_eff": _pb_gap})
                summary["skipped"].append({"short": short,
                                           "reason": "vwap_pullback_passed"})
                return None
            _board = _instrument_limit_prices(ContextInfo, symbol)
            if _board is None:
                summary["skipped"].append({"short": short,
                                           "reason": "limit_price_unavailable"})
                return None
            # 2026-12-15 ORDER-ATTR D-5: the guard's reference price is the
            # MARKET last price, never the signal's own limit. A stale
            # signal limit above the market would otherwise become the
            # "never above" ceiling and lift the order back up; the caller
            # only adopts the result below its own limit anyway.
            _guard_ref = _last if _last is not None else price
            new_price = _pullback_limit_price(vwap, _guard_ref, _board[0], _board[1],
                                              pct=_pb_pct, gap=_pb_gap)
    if new_price and new_price < price:
        lot = float(PARAMS.get("lot_size") or 0.0)
        amount = float(signal.get("amount", 0.0))
        if lot > 0.0 and amount > 0.0:
            qty = int(amount / new_price / lot) * int(lot)
            if qty > 0:
                signal = dict(signal)
                signal["price"] = new_price
                signal["qty"] = qty
                signal["amount"] = round(qty * new_price, 2)
                price = new_price
                summary.setdefault("priced", []).append(
                    {"short": short, "price": new_price, "qty": qty,
                     "pct_base": _pb_trace.get("base"),
                     "pct_eff": _pb_trace.get("pct"),
                     "gap_eff": _pb_trace.get("gap"),
                     "bucket": _pb_trace.get("bucket"),
                     "regime": _pb_trace.get("regime"),
                     "source": _pb_trace.get("source"),
                     "samples": _pb_trace.get("samples")})
    if price and vwap > 0.0:
        premium_pct = (price - vwap) / vwap * 100.0
        _premium_cap = float(PARAMS.get("max_signal_vwap_premium_pct", 0.0))
        if signal.get("kind") == "n_shape":
            _ns_cap = _to_float(PARAMS.get("max_signal_vwap_premium_pct_n_shape"), -1.0)
            if _ns_cap is not None and _ns_cap >= 0.0:
                _premium_cap = _ns_cap
        if premium_pct > _premium_cap:
            summary["skipped"].append({"short": short,
                                       "reason": "vwap_premium_%.1f" % premium_pct})
            return None
    if intent in ("new", "add"):
        _buy_confirm_note_intent(symbol, intent)
        if (PARAMS.get("buy_confirm_monotonic_enabled")
                and ctx.get("_buy_confirm_early") is True):
            _early_why = str(ctx.get("_buy_confirm_early_why") or "")
            if _early_why:
                confirmed, cwhy = False, _early_why
            else:
                confirmed, cwhy = _buy_confirm_verdict(symbol, now_ts)
        elif signal.get("kind") == "n_shape" and ctx.get("_ns_confirm_early") is True:
            _early_why = str(ctx.get("_ns_confirm_early_why") or "")
            if _early_why:
                confirmed, cwhy = False, _early_why
            else:
                confirmed, cwhy = _buy_confirm_verdict(symbol, now_ts)
        else:
            confirmed, cwhy = _buy_confirmed(symbol, now_ts)
        if not confirmed:
            summary["skipped"].append({"short": short, "reason": cwhy})
            return None
    if intent == "new" and int(PARAMS.get("max_positions", 0) or 0) > 0 \
            and held_symbols >= int(PARAMS.get("max_positions", 0) or 0):
        summary["skipped"].append({"short": short, "reason": "max_positions"})
        return None
    return signal, price
def _run_round_buy_place(ContextInfo, symbol, ctx, signal, short, price, day,
                         summary, orders, positions, pending_rows, cash, total,
                         intent, _pyramid_ok):
    """Buy-side sizing/buckets/floor/lot/retry/place chain; returns updated cash."""
    session_amount = float(_STATE["buy_amounts"].get((day, symbol), 0.0) or 0.0)
    # Pending buys of THIS symbol count toward its single-name room even
    # after a client/strategy restart (session memory is gone, the counter
    # is not) -- owner 2026-11-19 "pending orders occupy the budget".
    buckets = _bucket_view(symbol, positions, {"last_price": ctx.get("last_price")},
                           session_amount, _pending_amount_for(symbol, pending_rows))
    if not buckets["industry_known"] or not buckets["cluster_set"]:
        # Baked ownership maps are a MUST-BAKE item (plan section 1.2):
        # a symbol with no sector/concept bucket refuses the buy instead
        # of letting the 35% caps abstain.
        summary["skipped"].append({"short": short, "reason": "sector_bucket_unknown"})
        return cash
    ctx["bucket_view"] = buckets
    blocked = (not rule_cash_ok(PARAMS, ctx, signal["amount"]) or
               not rule_amount_cap_ok(PARAMS, signal["amount"]))
    if blocked:
        summary["skipped"].append({"short": short, "reason": "money_cap"})
        return cash
    # NOTE (Q4, owner 10:45): the flat daily_buy_cap no longer gates the
    # buy -- the day budget IS the dynamic-position room below; the flat
    # cap stays baked as corroborating evidence only.
    # DYN-SIZE-IN-SANDBOX: the sizing chain is ANDed with the caps above,
    # never a replacement for them: it can only make this order smaller.
    ctx["entry_style"] = signal.get("entry_style")
    sized_amount, why, note = sizing_cap(ctx, positions, intent, pending_rows,
                                         signal.get("kind"))
    # CASH-PROBE 2026-11-18 (read-only, bounded): why every NEW buy is
    # sizing_amount_unavailable while cash/equity readouts look healthy.
    # Prints ONE new candidate per _PROBE_ROUND_EVERY rounds with the
    # exact sizing_cap verdict and the caps it was built from. No state
    # is changed and no decision reads this line -- it only names the
    # cap that refuses the order. Remove once the root cause is closed.
    if intent == "new" and _probe_cash_due():
        _STATE["cash_probe_positions"] = positions
        # 2026-11-19 P0 (live proof): this line used to pass the bare name
        # `params` -- the parameter name of _probe_cash_line, never a module
        # global. Every probe-eligible round therefore raised NameError and
        # handlebar swallowed it as `round error swallowed`, aborting the WHOLE
        # round at the first new-buy candidate: 73 aborts on 2026-11-19, zero
        # orders all day, and the sell legs of the remaining symbols were cut
        # off too. The baked strategy has exactly one parameter source: PARAMS.
        _probe_cash_line(short, sized_amount, why, note, ctx, PARAMS, pending_rows,
                         signal.get("kind"), intent)
    if sized_amount is None:
        summary["skipped"].append({"short": short, "reason": why})
        return cash
    if sized_amount < signal.get("amount", 0.0):
        lot = float(PARAMS.get("lot_size") or 0.0)
        if not price or lot <= 0.0:
            # Cannot re-cut the share count without a price and a lot size:
            # sending the ORIGINAL amount would silently trade around the cap.
            summary["skipped"].append({"short": short, "reason": "sizing_no_price"})
            return cash
        qty = int(sized_amount / price / lot) * int(lot)
        if qty <= 0:
            summary["skipped"].append({"short": short, "reason": "sizing_below_lot"})
            return cash
        # 2026-11-19 owner floor ruling: when the cap was raised to the
        # min-order floor, truncating to whole lots must not drop the
        # order back under it (10000 / 6.81 -> 1400 shares = 9534).
        # One extra lot, only if the ceiling the top-up was checked
        # against still allows it.
        if note.startswith("floor_topup"):
            ceiling = _to_float(note.split(":", 1)[-1], 0.0)
            topup = _floor_topup_qty(PARAMS.get("min_order_amount"), price, lot, ceiling)
            if topup is not None and topup > qty:
                qty = topup
        signal = dict(signal)
        signal["qty"] = qty
        signal["amount"] = round(qty * price, 2)
        summary.setdefault("sized", []).append(
            {"short": short, "qty": qty, "amount": signal["amount"], "cap": note})
    # Final min-order-amount gate (owner 11:05): NEW-position auto buys
    # only -- add / reduce / t_leg are exempt, but every gate above and
    # below still binds them. Judged on the FINAL share count, after the
    # cash downgrade and the lot rounding, right before _place.
    # 2026-11-19 owner ruling ("10000 is the FLOOR of opening a position;
    # if it comes out under 10000, top it up to 10000"): this used to be a
    # refusal, which is how a 9902 per-trade band (10% of 99022) plus lot
    # truncation turned into "no new positions ever". The top-up raises the
    # share count to the smallest whole-lot count that reaches the floor,
    # and is bounded by the ceiling sizing_cap already cleared (sized_amount)
    # -- so cash, per-order cap, daily remaining, target room and every
    # concentration bucket still bind. Without a price/lot, or when the
    # ceiling cannot pay the floor, the order is still abandoned whole.
    if intent == "new":
        floor = float(PARAMS.get("min_order_amount", 0.0) or 0.0)
        final_amount = float(signal.get("amount", 0.0))
        if floor > 0.0 and final_amount < floor:
            lot = float(PARAMS.get("lot_size") or 0.0)
            ceiling = float(sized_amount or 0.0)
            if note.startswith("floor_topup"):
                ceiling = max(ceiling, _to_float(note.split(":", 1)[-1], 0.0))
            qty = _floor_topup_qty(floor, price, lot, ceiling)
            if qty is None:
                summary["skipped"].append({"short": short, "reason": "min_order_amount"})
                return cash
            signal = dict(signal)
            signal["qty"] = qty
            signal["amount"] = round(qty * price, 2)
            summary.setdefault("sized", []).append(
                {"short": short, "qty": qty, "amount": signal["amount"],
                 "cap": "floor_topup:%.2f" % ceiling})
    # section HIGH-CHURN-FIX 13.3 (owner 2026-12-03): min 2 lots for NEW positions.
    # Judged on FINAL share count (after cash downgrade / lot rounding / floor_topup);
    # insufficient => reject, never top up. Add/reduce/t_leg exempt. min_open_lots
    # comes from PARAMS (g5 forbids literals: no bare 2 here).
    if intent == "new":
        _lots = int(_to_float(PARAMS.get("min_open_lots"), 0.0))
        _lot_size = int(_to_float(PARAMS.get("lot_size"), 0.0))
        if _lots > 0 and _lot_size > 0 and int(signal.get("qty") or 0) < _lots * _lot_size:
            summary["skipped"].append({"short": short, "reason": "min_open_lots"})
            return cash
    # BUY-RETRY-GATE 2026-11-23 (owner ruling "no repeat order without a
    # price reversal"): a cancelled-unfilled buy may be re-sent, but only
    # at a meaningfully lower limit and only a bounded number of times a
    # day. 000088 sent 4.56 five times while the day low was 4.57, each
    # one stale-cancelled 600 s later with zero fills -- 17k-20k of cash
    # frozen for half an hour for nothing. t_leg is exempt: it runs its
    # own journal and must keep trading the intraday band.
    if intent != "t_leg":
        _retry_why = _buy_retry_gate(day, symbol, signal.get("price"), orders)
        if _retry_why:
            summary["skipped"].append({"short": short, "reason": _retry_why})
            return cash
    # EXEC-PRICE-POLICY 2026-12-25: final pre-place recheck on the fresh quote
    # (after sizing/floor/min_open_lots/retry). Recompute amount from the final
    # qty and re-run cash/amount cap; skip this round on failure, never resize.
    _vcfg = PARAMS.get("vwap_fill_cfg") or {}
    _vwap_branch = (_vcfg.get("enabled") is True
                    and str(PARAMS.get("entry_price_mode") or "") == "vwap_pullback"
                    and not str(intent or "").startswith("t_") and intent != "t_leg")
    _vwap_exec = (PARAMS.get("exec_price_policy_enabled") is not True and _vwap_branch)
    if PARAMS.get("exec_price_policy_enabled") or _vwap_exec:
        if _vwap_branch:
            # Freeze the decision target BEFORE any execution recalculation;
            # signal_price stays immutable inside _exec_price_at_placement.
            signal = dict(signal)
            signal["decision_target"] = float(price)
        _fresh_quote = _fresh_quote_of(ContextInfo, symbol)
        signal, _px_ok, _px_why = _exec_price_at_placement(
            PARAMS, symbol, "buy", intent, signal, ctx, _fresh_quote)
        if not _px_ok:
            summary["skipped"].append({"short": short, "reason": _px_why})
            return cash
        if _vwap_branch:
            # Re-run sizing/buckets downward from the ORIGINAL approved notional
            # at the final execution limit: never raise the budget on a higher price.
            _new_px = _to_float(signal.get("price"), None)
            _lot = _to_float(PARAMS.get("lot_size"), None)
            _ceil = _to_float(sized_amount, None)
            if (_new_px is None or not math.isfinite(_new_px) or _new_px <= 0.0
                    or _lot is None or not math.isfinite(_lot) or _lot <= 0.0
                    or _ceil is None or not math.isfinite(_ceil) or _ceil <= 0.0):
                summary["skipped"].append({"short": short, "reason": "vwap_fill_sizing_unproven"})
                return cash
            _new_qty = int(_ceil / _new_px / _lot) * int(_lot)
            if _new_qty <= 0:
                summary["skipped"].append({"short": short, "reason": "vwap_fill_below_lot"})
                return cash
            _new_amt = round(_new_qty * _new_px, 2)
            _floor = _to_float(PARAMS.get("min_order_amount"), 0.0) or 0.0
            _min_lots = int(_to_float(PARAMS.get("min_open_lots"), 0.0) or 0.0)
            if intent == "new" and (_new_amt < _floor
                                    or (_min_lots > 0 and _new_qty < _min_lots * int(_lot))):
                summary["skipped"].append({"short": short, "reason": "vwap_fill_floor_conflict"})
                return cash
            # Concentration / bucket / sizing caps are price-dependent: re-run
            # them at the final execution limit before the order is allowed out.
            _re_buckets = _bucket_view(symbol, positions, {"last_price": _new_px},
                                       session_amount,
                                       _pending_amount_for(symbol, pending_rows))
            if not _re_buckets.get("industry_known") or not _re_buckets.get("cluster_set"):
                summary["skipped"].append({"short": short, "reason": "vwap_fill_risk_bucket"})
                return cash
            _re_ctx = dict(ctx)
            _re_ctx["last_price"] = _new_px
            _re_ctx["bucket_view"] = _re_buckets
            _re_cap, _re_why, _re_note = sizing_cap(
                _re_ctx, positions, intent, pending_rows, signal.get("kind"))
            if _re_cap is None or _new_amt > float(_re_cap) + 0.005:
                summary["skipped"].append(
                    {"short": short, "reason": "vwap_fill_risk_cap"})
                return cash
            signal = dict(signal)
            signal["qty"] = _new_qty
            signal["amount"] = _new_amt
            if intent != "t_leg":
                _rwhy = _buy_retry_gate(day, symbol, _new_px, orders)
                if _rwhy:
                    summary["skipped"].append({"short": short, "reason": _rwhy})
                    return cash
        if not rule_cash_ok(PARAMS, ctx, signal["amount"]):
            summary["skipped"].append({"short": short,
                                       "reason": "exec_cash_cap"})
            return cash
        if not rule_amount_cap_ok(PARAMS, signal["amount"]):
            summary["skipped"].append({"short": short,
                                       "reason": "exec_amount_cap"})
            return cash
    if str(short or "").startswith("t0:"):
        _issue_permit("t_leg", _PERMIT_CALLER["t_leg"], day, _admit_account(),
                      signal, kind="t_buy_first", intent=intent)
    else:
        _scenario, _kind = _admit_kind_from_short(short)
        if _scenario in ("ported", "builtin"):
            _issue_permit(_scenario, _PERMIT_CALLER[_scenario], day, _admit_account(),
                          signal, kind=_kind, rule_id=signal.get("rule_id"), intent=intent)
    ok, why = _place(ContextInfo, signal)
    if ok:
        if PARAMS.get("buy_confirm_monotonic_enabled"):
            _STATE["buy_seen"].pop(symbol, None)
            _STATE.setdefault("buy_seen_gen", {}).pop(symbol, None)
            _STATE.setdefault("buy_intent", {}).pop(symbol, None)
        _STATE["sent"].add((day, symbol, short))
        if intent != "t_leg":
            _buy_retry_record(day, symbol, signal.get("price"))
            if _pyramid_ok:
                _pa = _STATE.setdefault("pyramid_adds", {})
                _pa[(day, symbol)] = int(_pa.get((day, symbol), 0) or 0) + 1
            # One buy intent per symbol per day (plan 1.3 item 1): the
            # session registry, not the seconds-late ORDER table.
            _STATE["buy_intents"].add((day, symbol))
            _STATE["buy_amounts"][(day, symbol)] = session_amount + float(signal.get("amount", 0.0))
            # 2026-11-26 P1: also reserve in the process journal. The
            # ORDER table is seconds late AND can show a row with no
            # size, so the counter alone let a second signal spend the
            # same money (live 09:33: 39,198 against a 21,173 target).
            _open_buys_record(day, symbol, signal.get("qty"),
                              signal.get("price"), short)
        # 2026-11-13: reserve this send IMMEDIATELY for the next symbol
        # in the same round (the counter ORDER table is seconds late).
        placed_amount = float(signal.get("amount", 0.0))
        if intent == "new" and str(signal.get("kind") or "") == "n_shape":
            _n_shape_crowd_record_placed(day, placed_amount)
        pending_rows.append({"symbol": _bare(symbol),
                             "qty": float(signal.get("qty") or 0.0),
                             "remain": float(signal.get("qty") or 0.0),
                             "price": float(signal.get("price") or 0.0)})
        if cash is not None:
            cash -= placed_amount
            if cash < 0.0:
                cash = 0.0
        summary["placed"].append(short)
    else:
        summary["skipped"].append({"short": short, "reason": why})
    return cash
def cancel_leg(ContextInfo, orders, moment):
    """Stale-cancel + close sweep, with the same seven fail-closed gates as
    the local executor's leg (see local_executor.Executor.cancel_leg).
    Only difference forced by the sandbox: "already cancelled" cannot be
    journaled to disk, so it is remembered for the session. After a restart the
    counter is what proves it -- a cancelled row leaves the live set, so the
    rule does not depend on the cache.
    """
    # 2026-11-13: cancelling obeys the SAME session whitelist as placing.
    allowed, reason = _trade_session_ok(moment)
    if not allowed:
        return []
    hhmm = hhmm_now(moment)
    ctx = {"trading_day": rule_is_trading_day(PARAMS, {
        "weekday": moment.weekday(), "day": day_key(moment),
        "closed_days": set(PARAMS.get("closed_days") or [])}),
        "hhmm": hhmm, "ops_last_minute": _ops_budget_used()}
    allowed, reason = rule_no_cancel_window(PARAMS, ctx)
    if not allowed:
        return []
    sweep_from = PARAMS.get("close_sweep_from")
    stale_sec = float(PARAMS.get("stale_order_sec"))
    done = []
    now = _now_ts()
    day = day_key(moment)
    live = _STATE.get("live") or {}
    if str(live.get("day") or "") != day:
        live = {}
    grace_buy = float(PARAMS.get("signal_gone_cancel_sec") or 0) or None
    grace_sell = float(PARAMS.get("sell_signal_gone_cancel_sec") or 0) or None
    if (not grace_buy and not grace_sell) or (not live) or \
            _state_chain_idle(now, max(grace_buy or 0.0, grace_sell or 0.0)):
        grace_buy = grace_sell = None
    # CANCEL-WATCH (owner report 2026-11-19 "orders never cancel themselves"):
    # one line per hour naming how many live rows exist, the oldest age and the
    # threshold actually baked. The absence of such a line is why a whole
    # afternoon of un-cancelled orders used to look like "the leg never ran":
    # silence and "nothing was stale" were indistinguishable.
    watch_key = "%s_%d" % (day, moment.hour)
    if _STATE.get("cancel_watch_key") != watch_key:
        _STATE["cancel_watch_key"] = watch_key
        ages = []
        open_rows = 0
        for row in orders:
            if row.get("terminal") is not False:
                continue
            open_rows += 1
            try:
                if row.get("order_time") is not None:
                    ages.append(max(0.0, now - float(row.get("order_time"))))
            except (TypeError, ValueError):
                pass
        _log("cancel_watch open=%d oldest_age=%.0f threshold=%.0f sweep_from=%s"
             " live_shorts=%d sell_syms=%d" % (
                 open_rows, max(ages) if ages else -1.0, stale_sec,
                 str(sweep_from or "-"), len(live.get("shorts") or ()),
                 len(live.get("sell_syms") or ())))
    for row in orders:
        oid = row.get("order_id") or ""
        if not oid or oid in _STATE["cancel_tried"]:
            continue
        if row.get("terminal") is not False:
            continue  # terminal, or unknown: do not touch
        # Age baseline: a missing order_time is UNKNOWN age, never "old enough".
        age = None
        try:
            if row.get("order_time") is not None:
                age = now - float(row.get("order_time"))
        except (TypeError, ValueError):
            age = None
        stale = age is not None and age >= stale_sec
        sweep = bool(sweep_from) and hhmm >= sweep_from
        short = str(row.get("short_code") or "")
        scope = _STATE.get("short_side", {}).get((day, short)) or ""
        grace = grace_sell if scope == "sell" else grace_buy
        reversed_ = False
        gone = False
        if (scope in ("buy", "sell") and not _is_t_signal_short(short)
                and grace is not None):
            reversed_ = (scope == "buy"
                         and _bare(row.get("symbol")) in (live.get("sell_syms") or set()))
            if not reversed_ and short not in (live.get("shorts") or set()):
                last = _STATE.get("sig_last", {}).get((day, short))
                if last is not None and (now - float(last)) > grace:
                    gone = True
        if not (reversed_ or gone or stale or sweep):
            continue
        if _ops_budget_used() >= int(PARAMS.get("max_ops_per_min")):
            _warn_once("cancel_budget", "cancel leg out of frequency budget")
            break
        ok, why = _cancel(ContextInfo, oid)
        if ok:
            _STATE["cancel_tried"].append(oid)
            done.append(oid)
            if reversed_:
                cancel_why = "signal_reversed"
            elif gone:
                cancel_why = "signal_gone"
            elif stale:
                cancel_why = "stale"
            else:
                cancel_why = "close_sweep"
            _STATE.setdefault("cancel_whys", {})[oid] = cancel_why
            _log("cancel_done id=%s why=%s" % (ascii(oid), cancel_why))
            # owner ruling (2026-11-17) "re-place allowed after a cancel": drop
            # this order's same-day "sent" journal entry so the next round's
            # signal for the same code may re-place. The cancel leg only touches
            # non-terminal rows, so a row that actually traded is never cancelled
            # and its journal stays -- this frees only a placed-then-cancelled,
            # unfilled intent.
            _STATE["sent"].discard((day, row.get("symbol"), row.get("short_code")))
        else:
            _log("cancel failed id=%s: %s" % (ascii(oid), why))
    return done
def init(ContextInfo):
    """QMT entry: subscribe the baked universe and prove the trade surface once.
    No file is read and no config is fetched -- everything is baked. This line
    in the client log is also the delivery receipt: the local updater compares
    the version printed here against the version it installed.
    """
    _log("init version=%s params_digest=%s universe=%d" % (
        STRATEGY_VERSION, text_sha256(repr(sorted(PARAMS.items())))[:12],
        len(PARAMS.get("symbols") or [])))
    # W4 2026-12-09: window counter needs a start stamp -- _STATE resets on
    # every hot reload, so without `since` a fresh restart looks like "no
    # errors today" to the operator. Never appended to the init receipt.
    _STATE["round_errors"] = {"total": 0, "since": _now_ts(), "last": "-",
                              "logged_key": ""}
    # W3 2026-12-09: name the strategies the tab can enable but this carrier
    # has no rule code for. Its own line -- the init receipt above is parsed
    # by the updater at a fixed shape, do not extend it.
    _log("carrier_unsupported=%s" % ",".join(
        sorted(PARAMS.get("unmapped_strategies") or [])))
    counter_api = _fn("get_trade_detail_data")
    _log("counter_api=%s passorder_api=%s cancel_api=%s" % (
        bool(counter_api), bool(_fn("passorder")), bool(_fn("cancel"))))
    if not counter_api or not _fn("passorder"):
        _log("WARN trade surface unavailable: this build will place nothing")
    # SUBSCRIBE-FIX (2026-11-16, P0): the sell legs (stop_loss/take_profit/
    # reduce_position) read ctx.last_price from get_full_tick, and get_full_tick
    # returns an EMPTY dict for symbols that were never subscribed on this
    # client -- live evidence: round_skips no_price=2 EVERY round, and held
    # symbol 002115 sat at -5.46% (stop line -3%) with the sell leg blind until
    # the operator sold by hand at 14:09:46. The init comment always SAID
    # "subscribe the baked universe" but no subscribe call existed. Subscribe
    # whole-market (one call, covers the whole pool regardless of re-bakes)
    # with a per-symbol fallback; log the outcome so a silent empty return
    # cannot hide again.
    # P0-B2 (2026-11-17): init delivery receipt. The subscribe_market line above
    # names the api state, but a single grep of the init block must tell us
    # whether THIS shipped build can subscribe at all -- put it beside the
    # counter_api line so a remote read of the first log lines is conclusive.
    sub_api = _subscribe_market(ContextInfo)
    _per_callable = callable(_subscribe_fns(ContextInfo)[1])
    _log("subscribe_api=%s per_symbol=%s" % (
        sub_api, "present" if _per_callable else "absent"))
    _download_day_bars(ContextInfo)
def _log_rule_state_readouts(summary):
    """Emit standalone rule_state / ns_buy_gates lines; never raises.
    Key order is fixed by _NS_BUY_GATE_ORDER (unknown keys sorted after), so a
    grep over the box log sees stable fields and these counters never compete
    with round_skips' top-12 budget.
    """
    try:
        rs = (summary.get("rule_state") or {}).get("n_shape")
        if isinstance(rs, dict) and int(rs.get("total") or 0) > 0:
            _log("rule_state kind=n_shape total=%d positive=%d neutral=%d negative=%d pending=%d absent=%d not_evaluated=%d macd_present=%d macd_absent=%d macd_insufficient=%d" % (
                int(rs.get("total") or 0), int(rs.get("positive") or 0),
                int(rs.get("neutral") or 0), int(rs.get("negative") or 0),
                int(rs.get("pending") or 0), int(rs.get("absent") or 0),
                int(rs.get("not_evaluated") or 0),
                int(rs.get("macd_present") or 0), int(rs.get("macd_absent") or 0),
                int(rs.get("macd_insufficient") or 0)))
    except Exception:  # noqa: BLE001 - readout only
        pass
    try:
        table = summary.get("ns_buy_gates")
        if isinstance(table, dict) and table:
            keys = [k for k in _NS_BUY_GATE_ORDER if int(table.get(k) or 0) > 0]
            keys += sorted(k for k in table
                           if k not in _NS_BUY_GATE_ORDER and int(table.get(k) or 0) > 0)
            total = sum(int(table.get(k) or 0) for k in keys)
            if keys:
                _log("ns_buy_gates total=%d %s" % (
                    total, " ".join("%s=%d" % (k, int(table.get(k) or 0)) for k in keys)))
    except Exception:  # noqa: BLE001 - readout only
        pass
    # NSHAPE-EVENT-QUANT: per-trace VWAP pullback diagnostics (read-only).
    try:
        traces = summary.get("ns_vwap_traces") or []
        if isinstance(traces, list):
            for tr in traces:
                if not isinstance(tr, dict):
                    continue
                _log("ns_vwap_trace symbol=%s short=%s vwap=%.4f last=%.4f target=%.4f pct_eff=%.4f gap_eff=%.4f" % (
                    str(tr.get("symbol") or "-"), str(tr.get("short") or "-"),
                    float(tr.get("vwap") or 0.0), float(tr.get("last") or 0.0),
                    float(tr.get("target") or 0.0), float(tr.get("pct_eff") or 0.0),
                    float(tr.get("gap_eff") or 0.0)))
    except Exception:  # noqa: BLE001 - readout only
        pass
    # NSHAPE-EVENT-QUANT: min-one-lot signal failure diagnostics (read-only).
    try:
        fails = summary.get("ns_signal_fail") or []
        if isinstance(fails, list):
            for row in fails:
                if not isinstance(row, dict):
                    continue
                _price = row.get("price")
                _cost = row.get("one_lot_cost")
                _amt = row.get("ladder_buy_amount")
                _cap = row.get("max_order_amount")
                _log("ns_signal_fail symbol=%s reason=%s price=%s one_lot_cost=%s ladder_buy_amount=%s max_order_amount=%s" % (
                    str(row.get("symbol") or "-"),
                    str(row.get("reason") or "-"),
                    ("%.4f" % float(_price)) if _price is not None else "-",
                    ("%.4f" % float(_cost)) if _cost is not None else "-",
                    ("%.2f" % float(_amt)) if _amt is not None else "-",
                    ("%.2f" % float(_cap)) if _cap is not None else "-"))
    except Exception:  # noqa: BLE001 - readout only
        pass
def _round_error(exc):
    """Swallow one full-scan round error into the hourly `round_errors` counter."""
    re_ = _STATE.setdefault("round_errors", {"total": 0, "since": _now_ts(), "last": "-", "logged_key": ""})
    re_["total"] = int(re_.get("total") or 0) + 1; re_["last"] = repr(exc)[:60]
    _log("round error swallowed: %s" % repr(exc)[:160])
def _protect_round_error(exc):
    """Swallow one held-protection round error without touching round_errors."""
    pe = _STATE.setdefault("protect_round_errors", {"total": 0, "since": _now_ts(), "last": "-"})
    pe["total"] = int(pe.get("total") or 0) + 1; pe["last"] = repr(exc)[:60]
    _log("protect round error swallowed: %s" % repr(exc)[:160])
def _log_round_summary(summary):
    """Emit the bounded summary lines shared by full, slice and held rounds."""
    if not isinstance(summary, dict): summary = {}
    if summary.get("placed") or summary.get("cancelled") or summary.get("reason"):
        _log("round placed=%s cancelled=%s reason=%s" % (summary.get("placed"), summary.get("cancelled"), summary.get("reason")))
    # 2026-11-11 owner: signals exist but no buys were placed, and refusals were
    # invisible: they only went into summary. Print a bounded ASCII histogram so
    # the QMT client log names the gate that refused (vwap / confirm / caps /
    # min-amount / whitelist). English: observable gate refusals, ASCII only.
    skips = summary.get("skipped") or []
    if skips:
        counts = {}
        for row in skips:
            why = str((row or {}).get("reason") or "unknown"); counts[why] = counts.get(why, 0) + 1
        parts = sorted(counts.items())[:12]
        _log("round_skips total=%d %s" % (len(skips), " ".join("%s=%d" % (k, v) for k, v in parts)))
    # section CLOUD-BOX-UNIFY ITEM-10: ported-rule abstentions get their own line. Without
    # it "n_shape produced nothing" and "n_shape never had a D1 reading" look the
    # same in the log -- and the second one is a broken feed, not a quiet market.
    abstain = summary.get("rule_abstain") or {}
    if abstain:
        parts = sorted(abstain.items())[:8]
        _log("rule_abstain total=%d %s" % (sum(int(v or 0) for v in abstain.values()), " ".join("%s=%d" % (k, v) for k, v in parts)))
    _log_rule_state_readouts(summary); _log_mmacd_obs_round(summary)
    # HUANGTAI-TP-AUDIT-20261207: the cost gate's own readout. `tp_below_cost`
    # means a take-profit trigger was REFUSED because the tick did not clear
    # cost+fees; `tp_cost_gate_off` means the gate is off and a below-cost
    # take-profit went through anyway. Both must be visible -- "no take-profit
    # today" and "take-profit was blocked" are different facts on the box log.
    below = summary.get("below_cost") or []
    if below:
        counts = {}
        for row in below:
            why = str((row or {}).get("reason") or "unknown"); counts[why] = counts.get(why, 0) + 1
        parts = sorted(counts.items())[:12]
        _log("round_below_cost total=%d %s" % (len(below), " ".join("%s=%d" % (k, v) for k, v in parts)))
    # T-TREND-20261208 D3: an unknown trend/sector reading is ALLOWED through
    # the admission gates, so without this line the trend layer could be dead
    # for the whole session and the log would only show "no T leg opened".
    unk = summary.get("sector_unknown") or []
    if unk:
        _codes = [str((row or {}).get("code") or "") for row in unk]
        _log("round_sector_unknown total=%d codes=%s" % (len(unk), ",".join(_codes[:12])))
    # SELL-EXIT W3.3: protective legs that rested below their criterion line.
    below_line = summary.get("sell_price_below_line_pct") or []
    if below_line:
        _parts = ["%s:%s=%.2f" % (str((r or {}).get("short") or "?"), str((r or {}).get("code") or "?"), float((r or {}).get("pct") or 0.0)) for r in below_line[:12]]
        _log("round_sell_below_line total=%d %s" % (len(below_line), " ".join(_parts)))
def handlebar(ContextInfo):
    """QMT per-bar entry: drive held-protection and sliced full-market scans."""
    try: moment = now_cn()
    except Exception: return
    for _k, _v in (("last_protect_round", 0.0), ("round_in_flight", False), ("full_scan_job", None), ("round_tick_ns", "full")):
        _STATE.setdefault(_k, _v)
    if not PARAMS.get("held_protect_channel_enabled"):
        interval = float(PARAMS.get("poll_interval_sec", 5))
        if _now_ts() - _STATE["last_round"] < interval: return
        _STATE["last_round"] = _now_ts()
        try: summary = run_round(ContextInfo, moment)
        except Exception as exc: _round_error(exc); return
        _log_round_summary(summary); return
    allowed, why = _trade_session_ok(moment)
    if not allowed:
        _STATE["full_scan_job"] = None; _pump_legacy_downloads(ContextInfo); return
    p_int = float(PARAMS.get("held_protect_poll_interval_sec", 0.0) or 0.0)
    if _now_ts() - _STATE["last_protect_round"] >= p_int:
        _STATE["last_protect_round"] = _now_ts()
        if not _STATE.get("round_in_flight"):
            _STATE["round_in_flight"] = True
            try: _log_round_summary(run_held_protection_round(ContextInfo, moment))
            except Exception as exc: _protect_round_error(exc)
            finally: _STATE["round_in_flight"] = False
    f_int = float(PARAMS.get("poll_interval_sec", 5))
    if _now_ts() - _STATE["last_round"] >= f_int:
        _STATE["last_round"] = _now_ts()
        if not _STATE.get("round_in_flight"):
            _STATE["round_in_flight"] = True
            try: _log_round_summary(_full_scan_pump(ContextInfo, moment))
            except Exception as exc: _round_error(exc)
            finally: _STATE["round_in_flight"] = False
# NSHAPE-EVENT-QUANT 2026-12-24: buy-gate reason order lives at module end
# so the legacy gate-position static locks keep their original scan shape.
_NS_BUY_GATE_ORDER = (
    "rule_shadow", "rule_off", "sell_only_universe", "already_sent",
    "rule_no_new_order_window", "ops_frequency_exceeded", "rule_not_fillable",
    "same_symbol_day", "tp_rebuy_block", "stop_loss_rebuy_block",
    "flow_quadrant_block", "side_buy_blocked", "sell_pending_blocks_buy",
    "emergency_stop", "position_table_unreadable", "day_loss_unprovable",
    "day_loss_limit", "asset_guard_failed", "static_risk_list", "llm_bearish",
    "d1_negative", "vwap_missing", "vwap_suspect", "vwap_pullback_passed",
    "limit_price_unavailable", "vwap_premium", "confirm_span_missing",
    "confirm_restart", "confirm_gap_pending", "confirm_rounds", "confirm_span",
    "max_positions", "rank_below_min", "sector_bucket_unknown", "money_cap",
    "sizing_amount_unavailable", "sizing_disabled", "hard_cap_below_floor",
    "pyramid_size_unavailable", "sizing_no_price", "sizing_below_lot",
    "min_order_amount", "min_open_lots", "buy_retry",
)
if __name__ == "__main__":
    # The sandbox never runs this branch; the local test harness imports the
    # module and calls run_round with a fake ContextInfo.
    print("local strategy is loaded by the QMT terminal, not run standalone")
