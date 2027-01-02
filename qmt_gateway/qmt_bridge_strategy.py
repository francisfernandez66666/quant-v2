#encoding:gbk
#!/usr/bin/env python3
# -*- coding: ascii -*-
"""qmt_bridge_strategy v9 - file-transport bridge with command execution.

[Comment policy] This is the ONLY deliberately Chinese-free source file in the repo --
by design, not debt: the QMT model editor / trading sandbox loads it under GBK (taboo 3),
and non-ASCII bytes in comments/literals get shredded there (BUY/SELL are \\u escapes for
the same reason). Its protocol counterpart qmt_gateway/gateway.py carries the full
Chinese commentary for both sides of this bridge.

Transport: local files in BRIDGE_DIR (sandbox TCP is unavailable - no _socket pyd).
  bridge_report.jsonl  (bridge -> gateway, appended lines): heartbeat / order_result
    / cancel_result / trade / positions / account / orders_snapshot (MANUAL-SYNC:
    the counter's own today-order table, so hand-placed/hand-cancelled orders become
    visible; same JSON schema as the old POST /dispatch/result contract, gateway
    sidecar applies them verbatim).
  bridge_cmd.json      (gateway -> bridge, atomic rewrite): {"ts":..., "cmds":[...]}
    rows from the gateway dispatch queue; each is executed via the embedded
    xttrader API (dry_run -> ack-only).

Persistence / dedupe: processed seqs are recorded into bridge_seen.jsonl and
reloaded on restart so a strategy restart cannot double-execute a command.
"""
import os
import sys
import time

# FIX 2026-09-24 (stray-file root cause, see task #43): the five bridge files live in ONE
# directory, but that directory was hard-coded as a Windows path AND joined with a literal
# backslash. Importing this module on macOS/Linux (unit tests!) then called
# open("C:\\qmt\\...\\bridge_boot.log", "ab") -- which does not fail, it creates ONE file
# whose name contains backslashes, in the current working directory. Result: a repo-root
# junk file reappearing after every pytest run, and the trace silently lost.
# Now: the directory is overridable via QMT_BRIDGE_DIR (unset on the QMT box -> the exact
# same path as before, so production behaviour is byte-identical), and every join goes
# through os.path.join (on Windows that yields the very same string as the old literal).
BRIDGE_DIR = os.environ.get("QMT_BRIDGE_DIR") or r"C:\qmt\quant-trading-v2\qmt_gateway"


def _p(name):
    """Join one bridge filename onto BRIDGE_DIR (ASCII on purpose -- GBK sandbox)."""
    return os.path.join(BRIDGE_DIR, name)


TRACE_PATH = _p("bridge_boot.log")
REPORT_PATH = _p("bridge_report.jsonl")
REPORT_MAX = 5 * 1024 * 1024
CFG_PATH = _p("config.bridge.json")
CMD_PATH = _p("bridge_cmd.json")
SEEN_PATH = _p("bridge_seen.jsonl")
HEARTBEAT_SEC = 5
CMD_POLL_SEC = 2


def _now_cn_str(fmt="%Y-%m-%dT%H:%M:%S+08:00"):
    """Beijing wall clock. The embedded interpreter's local TZ is NOT guaranteed to be
    Asia/Shanghai (live incident 2026-09-21: heartbeat ts carried the raw local clock
    under a hardcoded +08:00 label and read 8 hours behind -- "02:25+08:00" was 09:25).
    Expand epoch+8h as UTC so the label and the wall clock always agree.
    (ASCII-only: this file is loaded under GBK by the QMT editor -- see header.)"""
    return time.strftime(fmt, time.gmtime(time.time() + 8 * 3600))


def _dir_ready(path):
    """True when path's parent really is a directory on this OS (ASCII -- GBK sandbox).

    Why this exists: BRIDGE_DIR defaults to a Windows path. On a POSIX host (unit tests,
    tooling, a dev laptop) open("C:\\...\\bridge_boot.log", "ab") does NOT fail -- it
    succeeds and creates ONE file whose name contains backslashes in the current working
    directory. That is how the repo root kept growing a junk file after every pytest run
    (task #43), with the trace/report lost where nobody reads it. Refusing to write is
    strictly better; on the QMT box the directory exists, so production writes are unchanged.

    Note the backslash test is not redundant with the isdir test: on POSIX a Windows path
    never gets split at all, so os.path.dirname("C:\\a\\b.log") == "" and os.path.basename
    returns the WHOLE string -- the CWD "exists", yet writing it would be exactly the bug.
    On Windows ntpath splits on both separators, so basename is a bare file name there.
    """
    base = os.path.basename(path)
    if "\\" in base or "/" in base:
        return False
    d = os.path.dirname(path)
    return (not d) or os.path.isdir(d)


def _trace(msg):
    try:
        line = _now_cn_str("%Y-%m-%d %H:%M:%S ") + str(msg) + "\n"
        if not _dir_ready(TRACE_PATH):
            return
        # FIX 2026-09-14: sandbox default text encoding is GBK; the gateway sidecar
        # reads this file back as UTF-8. Always write explicit UTF-8 bytes.
        f = open(TRACE_PATH, "ab")
        f.write(line.encode("utf-8", errors="replace"))
        f.close()
    except Exception:
        pass


def _report(payload):
    """append one JSONL event; truncate the report file when it exceeds REPORT_MAX."""
    import json
    import time as t
    try:
        if not _dir_ready(REPORT_PATH):
            raise IOError("bridge dir not a directory on this host: " + repr(REPORT_PATH))
        try:
            sz = os.path.getsize(REPORT_PATH)
        except Exception:
            sz = 0
        if sz > REPORT_MAX:  # rotate: rewrite from scratch (gateway sidecar rewinds)
            try:
                os.remove(REPORT_PATH)
            except Exception:
                pass
        fp = open(REPORT_PATH, "ab")
        # FIX 2026-09-14 GBK incident: Chinese names/positions written by the sandbox
        # defaulted to GBK while the gateway sidecar decodes UTF-8 -> mojibake in the
        # engine ledger. ensure_ascii=True escapes every non-ASCII char, encoding-proof.
        fp.write((json.dumps(payload, ensure_ascii=True) + "\n").encode("ascii", errors="replace"))
        fp.close()
        return True
    except Exception as e:
        _trace("report fail: " + repr(e))
        return False


# ---------------------------------------------------------------------------
# BAN_IO (2026-11-05): does the strategy still get to touch the disk at all?
#
# Background: the broker announced that from 2026-11-05 a built-in Python strategy loses ALL local
# file access. Measured on the production box that morning, it had NOT landed here -- the uplink
# file was 5 seconds old and the terminal is still the 2026-08-07 build (FileVersion 2.1.26.0),
# i.e. the restriction most plausibly ships with a NEW client rather than with the calendar. That
# makes the moment of death an unattended client upgrade, not a date anyone is watching.
#
# So this probe buys exactly one thing: attribution at the moment it flips. The whole uplink is
# file-based, therefore "the strategy cannot write" and "the strategy is not running" and "today
# simply produced no events" all look identical from the outside -- a silent file. The gateway can
# tell stall from liveness, but it cannot tell WHY it stalled, and the three answers have three
# different repairs (upgrade the client / restart the terminal / nothing is wrong).
#
# Shape notes, all deliberate:
#   * one attempt per process, at init and (if init somehow missed it) on the first handlebar --
#     a per-tick probe would burn the 5 MB rotation budget on diagnostics;
#   * report file and boot log are tried SEPARATELY, because "trace writable but report denied" is
#     a different enforcement than "both denied" and we have never seen either;
#   * the failure line is emitted through _trace() only. A failure here CANNOT produce an uplink
#     event -- that is the very thing being measured -- so the observable is the boot log, which
#     the gateway also tails;
#   * it writes no state, places no order, touches no network, and never raises: a strategy that
#     throws on load costs us the trading link (10-29 incident), and a diagnostic is never worth
#     that. Pure ASCII on purpose -- the deployed copy must stay GBK-decodable.
# English: one-shot self-check proving whether the sandbox can still write its own two files.
IO_SELF_CHECK = {"done": False, "report_ok": None, "trace_ok": None, "reason": "", "at": ""}


def probe_strategy_io():
    """Write one marker line to each bridge file and remember which of the two worked."""
    if IO_SELF_CHECK["done"]:
        return dict(IO_SELF_CHECK)
    stamp = _now_cn_str("%Y-%m-%d %H:%M:%S")
    probe = {
        "type": "io_selfcheck",
        "day": _now_cn_str("%Y-%m-%d"),
        "at": stamp,
        "src": "qmt_bridge_strategy",
    }
    IO_SELF_CHECK["done"] = True
    IO_SELF_CHECK["at"] = stamp
    try:
        IO_SELF_CHECK["report_ok"] = bool(_report(probe))
    except Exception as e:
        IO_SELF_CHECK["report_ok"] = False
        IO_SELF_CHECK["reason"] = "report:" + e.__class__.__name__
    try:
        _trace("BAN_IO probe report_ok=%s" % (IO_SELF_CHECK["report_ok"],))
        IO_SELF_CHECK["trace_ok"] = True
    except Exception as e:
        IO_SELF_CHECK["trace_ok"] = False
        IO_SELF_CHECK["reason"] = (IO_SELF_CHECK["reason"] + " " if IO_SELF_CHECK["reason"] else "") \
            + "trace:" + e.__class__.__name__
    if not IO_SELF_CHECK["report_ok"]:
        # The line that matters. Greppable on purpose: at the moment the ban lands, this is the
        # only row in the whole system that says "the strategy lost the disk" instead of
        # implying it by absence.
        _trace("BAN_IO reason=%s report_ok=%s trace_ok=%s"
               % (IO_SELF_CHECK["reason"] or "report_write_returned_false",
                  IO_SELF_CHECK["report_ok"], IO_SELF_CHECK["trace_ok"]))
    return dict(IO_SELF_CHECK)


#  embedded xtquant adapter -- canonical XtQuantTrader instance API (mirrors
#  qmt_gateway/broker.py::XtBroker, the production-verified call surface:
#  XtQuantTrader(path, session) -> start/connect -> query_stock_* -> order_stock).
#  2026-09-11 prod incident: the old code called a non-existent xttrader.trade.*
#  facade (AttributeError at first real-mode call) and the strategy loop never
#  pushed positions/asset snapshots, so the engine real-book stayed empty.
#  This rewrite: real adapter + periodic positions/asset/trades reporting on the
#  REPORT_PATH file-bridge protocol (same schema as the HTTP bridge contract).

def _xtc_safe():
    """module-level xtconstant access with import-fallback (no env -> zeros)."""
    try:
        from xtquant import xtconstant as xtc
        return xtc
    except Exception:
        return None


def _price_type_const(price_type, code, xtc=None):
    """passorder price-type constant: limit -> FIX_PRICE; market -> SH uses the
    convert-5-limit quote, every other venue falls back to peer-price-first.

    Defaults (11/43/14) are the well-known xtconstant values, kept as fallback
    when the sandbox cannot import xtconstant at all. (ASCII only.)
    """
    fix, sh_conv, peer = 11, 43, 14
    try:
        if xtc is not None:
            fix = int(getattr(xtc, "FIX_PRICE", fix))
            sh_conv = int(getattr(xtc, "MARKET_SH_CONVERT_5_LIMIT", sh_conv))
            peer = int(getattr(xtc, "MARKET_PEER_PRICE_FIRST", peer))
    except Exception:
        pass
    if str(price_type or "").lower() == "limit":
        return fix
    head = str(code or "").split(".")[0]
    return sh_conv if head.startswith("6") else peer


def _expect_suffix(code):
    """Exchange-suffix pre-check (6->SH / 0,3->SZ / 4,8->BJ), mirrors broker.py."""
    head = str(code or "").split(".")[0]
    if head.startswith("6"):
        return "SH"
    if head[:1] in ("0", "3"):
        return "SZ"
    if head[:1] in ("4", "8"):
        return "BJ"
    return ""


def _fee_of(t):
    """Best-effort per-fill fee from a DEAL/trade object (0 when no build exposes it).

    P2-FEE 20260918: the reconciliation fee leg was structurally 0 because no
    report path carried commission. Probe the known field spellings across QMT
    builds; absent -> 0 keeps byte-compat with the old ledger. (ASCII only.)
    """
    for name in ("m_dCommission", "commission", "fee", "trade_fee", "total_fee"):
        try:
            v = float(getattr(t, name, 0) or 0)
        except (TypeError, ValueError):
            continue
        if v > 0:
            return v
    return 0.0


BUY_CONST_FALLBACK, SELL_CONST_FALLBACK = 23, 24
# FIX 2026-09-14 drill-3: BUY/SELL were referenced but never defined since the
# dry-run port -- the first REAL order died with NameError (sandbox has no
# xtquant, place() only hits the name on the live path). Contract values match
# broker.py Chinese side ("buy"/"sell" in utf-8), same as orders/fills ledger.
# Written as unicode escapes to keep the file pure ASCII (sandbox taboo 3).
BUY, SELL = "\u4e70\u5165", "\u5356\u51fa"

# SIGID-TRUNC (2026-09-24): the counter's userOrderId slot is a short fixed-width
# wire field. Everything we submit as a signal reference is cut to WIRE_REF_MAX, and
# the DEAL/ORDER row we get back carries that SAME cut value in its remark -- so the
# truncation is not a bug we can delete (the field is the counter's), it is a wire
# property we must model in exactly one place.
#
# Why one constant + one helper: the submit side and the two lookup sides used to
# disagree. embed_place truncated to 24 while embed_resolve / resolve_order_id
# compared the counter's (truncated) remark against the FULL signal_id -- an
# expression that can never be true for our 25-char ids ("buy:603468:fac_1:20260922"
# is code(6) + rule + 8-digit date), so remark-based attribution silently degraded
# into fingerprint guessing, and the truncated id then reached the ledger as
# fills.signal_id. Same-length ids that differ only past char 24 also collapse two
# trading days into one reference (the "signal_id truncated to 24" defect).
#
# Downstream, the gateway resolves the wire ref back to the full dispatch signal_id
# (prefix lookup, unique-hit only), so the ledger keeps the authoritative id.
WIRE_REF_MAX = 24


def wire_ref(signal_id):
    """Canonical wire form of a signal reference: what we submit AND what the counter
    echoes back in remark. Idempotent -- wire_ref(wire_ref(x)) == wire_ref(x)."""
    return str(signal_id or "")[:WIRE_REF_MAX]

# ---------------------------------------------------------------------------
# P0 2026-09-18 "buy/sell mixed up" incident: DEAL-row direction resolution.
#
# A fill's direction reaches the ledger only through this function, so any wrong
# guess here silently corrupts fills.side (and with it cost basis, realized PnL
# and win-rate attribution -- real_positions itself is re-synced by the 30s full
# reconciliation, but the blotter row is permanent).
#
# Known counter enum spaces (docs/archive/AUTO_TRADING_UAT_20260831.md sec.10.3,
# plus the 2026-09-14 drill-3 DEAL dump):
#   m_nDirection           48='0'=buy / 49='1'=sell   (DEAL row, drill-3)
#   m_nOffsetFlag/offset   48=buy       / 50=sell     (counter push-back, proven
#                                                      by cash-flow direction)
#   m_nOrderType/order_type 23=buy/24=sell (this DGZQ build) or 1101/1102
#                            (mainstream docs)
# 48 means buy in BOTH the direction and the offset space, and sells show up as
# either 49 or 50 depending on the build -- so BOTH are accepted for sell.
#
# 2026-09-18 hardening (the reason this helper exists):
#   1. every readable field votes; the old code returned BUY as soon as ONE field
#      read 48, so a stale/renamed 48 field could flip a real SELL to BUY;
#   2. unanimous vote -> that side; CONFLICT -> do not guess blindly: fall through
#      to order_type and then to the conservative default (SELL), tracing the raw
#      fields once so the real enum space can be pinned from bridge_boot.log;
#   3. every unresolved combination is traced ONCE (bounded, no log storm) instead
#      of failing silently -- the previous silent fallback hid this bug for days.
# (ASCII only: this file must stay byte-clean for the Windows/GBK sandbox.)
# ---------------------------------------------------------------------------
_DIR_BUY = (0, 48)          # direction space (int or ASCII '0')
_DIR_SELL = (1, 49, 50)     # direction space (int or ASCII '1') + offset sell 50
_OFF_BUY = (48,)
_OFF_SELL = (50,)
_DIR_ATTRS = ("m_nDirection", "m_nOffsetFlag", "offset_type")
_DIR_TRACE_SEEN = set()


def _int_or(v, default=-1):
    """int(v) or default on TypeError/ValueError/None (never raises)."""
    try:
        return int(v)
    except (TypeError, ValueError):
        return default


def _deal_side(t, op_buy=BUY_CONST_FALLBACK, op_sell=SELL_CONST_FALLBACK):
    """Resolve one DEAL row's side -> (BUY|SELL|None, ascii descriptor, known: bool).

    See the enum-space table above. The descriptor is ASCII-only (safe for the GBK
    sandbox trace file) and is emitted exactly once per distinct unresolved combo.
    Unknown combos return (None, desc, False) -- never a conservative SELL guess
    (2027-01-02 BRIDGE-SIDE-QUARANTINE: a guessed SELL booked sells/frozen budget).
    """
    votes = []
    raw_dirs = {}
    for attr in _DIR_ATTRS:
        v = getattr(t, attr, None)
        if v is None:
            continue
        v = _int_or(v)
        raw_dirs[attr] = v
        if attr in ("m_nDirection",):
            if v in _DIR_BUY:
                votes.append((BUY, attr))
            elif v in _DIR_SELL:
                votes.append((SELL, attr))
        else:  # offset / entype space
            if v in _OFF_BUY:
                votes.append((BUY, attr))
            elif v in _OFF_SELL:
                votes.append((SELL, attr))
    sides = set(s for s, _ in votes)
    if len(sides) == 1:
        return sides.pop(), "%s=%s" % (votes[0][1], raw_dirs[votes[0][1]]), True
    # order_type / m_nOrderType as the next authority (both build spaces).
    ot = _int_or(getattr(t, "m_nOrderType", None))
    if ot == -1:
        ot = _int_or(getattr(t, "order_type", None), 0)
    if ot in (23, 1101) or ot == op_buy:
        return BUY, "order_type=%s" % ot, True
    if ot in (24, 1102) or ot == op_sell:
        return SELL, "order_type=%s" % ot, True
    # Last resort: an explicit direction string, if this build exposes one.
    # Attr order matters little; first non-empty wins. "0"/"1" strings cover the
    # entrust_bs style (0=buy / 1=sell) seen on some counters.
    raw = ""
    for attr in ("direction", "bs_type", "entrust_bs"):
        raw = str(getattr(t, attr, "") or "")
        if raw:
            break
    up = raw.upper()
    if raw.strip() == "0" or "BUY" in up or "\u4e70" in raw:
        return BUY, "direction=%s" % ascii(raw), True
    if raw.strip() == "1" or "SELL" in up or "\u5356" in raw:
        return SELL, "direction=%s" % ascii(raw), True
    desc = "dirs=%s order_type=%s direction=%s" % (
        sorted(raw_dirs.items()), ot, ascii(raw))
    if desc not in _DIR_TRACE_SEEN:
        _DIR_TRACE_SEEN.add(desc)
        _trace("DEAL direction UNRESOLVED (%s) -> unknown side (quarantined); "
               "extend the enum map in _deal_side" % desc)
    return None, desc, False


# ---------------------------------------------------------------------------
# ORDER-table status codes -> Chinese ledger literals (MANUAL-SYNC 2026-10-28).
# Same code space as qmt_gateway/handler.py XT_STATUS_CODES on purpose: the
# decision side matches these literals exactly (frozen cash / cancellable set),
# so both entry points must speak ONE vocabulary. Codes are the counter's own
# m_nOrderStatus enum; anything unreadable stays explicit instead of being
# faked as "accepted" (same fail-closed posture as handler._status).
# (Unicode escapes: this file must stay ASCII for the GBK sandbox.)
# ---------------------------------------------------------------------------
_ORD_STATUS = {
    48: "\u672a\u62a5",  # weibao
    49: "\u5f85\u62a5",  # daibao
    50: "\u5df2\u62a5",  # yibao
    51: "\u5df2\u62a5\u5f85\u64a4",  # yibao-daiche
    52: "\u90e8\u6210\u5f85\u64a4",  # bucheng-daiche
    53: "\u90e8\u64a4",  # buche
    54: "\u5df2\u64a4",  # yiche
    55: "\u90e8\u6210",  # bucheng
    56: "\u5df2\u6210",  # yicheng
    57: "\u5e9f\u5355",  # feidan
}
_UNKNOWN_STATUS_PREFIX = "\u672a\u77e5"  # unknown


def _order_status(raw):
    """ORDER row status -> ledger literal; unreadable values stay 'unknown(<raw>)' with the raw code kept."""
    if raw is None:
        return _UNKNOWN_STATUS_PREFIX + "(\u7f3a\u5931)"  # unknown(missing)
    s = str(raw).strip()
    if not s:
        return _UNKNOWN_STATUS_PREFIX + "(\u7f3a\u5931)"
    try:
        n = int(s)
    except (TypeError, ValueError):
        return _UNKNOWN_STATUS_PREFIX + "(%s)" % s
    return _ORD_STATUS.get(n) or (_UNKNOWN_STATUS_PREFIX + "(%s)" % s)


class _XtOps:
    """canonical embedded adapter (XtQuantTrader instance), lazy at first non-dry call.
    On start/connect failure the trader MUST be stop()ed to avoid leaking one set of
    shared-memory writers per reconnect cycle (WaitingFreeWriter limit), same as broker.py."""

    def __init__(self, account, dry_run, xt_path, session_id, embed_account_id="stock",
                 po_params=None):
        self.account = account
        self.dry_run = dry_run
        self.xt_path = xt_path
        self.session_id = int(session_id or 2)
        self.embed_account_id = embed_account_id or "stock"
        self._import_tried = False
        self._trader = None
        self._acc = None
        self._xtc = _xtc_safe()
        self._embed_ok = None  # None=not probed (2026-09-11: sandbox builtin API first)
        self._acct_type_ok = None  # FIX 2026-09-14: set by probe_embed on first success;
                                   # _gtdd read it unconditionally -> AttributeError on
                                   # every order/position/trade query when it was missing.
        self._ctx = None       # QMT ContextInfo injected by init()
        # passorder slots differ across broker builds -> fully configurable,
        # defaults follow the classic DGZQ QMT convention.
        pp = po_params or {}
        self.op_buy = int(pp.get("op_buy", 23))
        self.op_sell = int(pp.get("op_sell", 24))
        self.order_type = int(pp.get("order_type", 1101))
        self.pr_limit = int(pp.get("pr_limit", 11))
        self.pr_market = int(pp.get("pr_market", 5))
        # M-3 (2026-09-22 fix batch, carried in gateway.py's Chinese commentary): did the
        # LAST resolve_order_id() actually see the order in the counter's ORDER table?
        # passorder() not raising is NOT proof of acceptance -- the counter can still
        # refuse the order a moment later, and the order leg used to be reported as
        # plain "accepted" forever (the fill leg has _bridge_tick DEAL polling as a
        # compensation loop, the order leg had none). Default True keeps every legacy
        # caller/test behaviour; only a confirmed "ORDER never showed up" flips it False.
        self.last_resolve_confirmed = True

    # ---- QMT model-sandbox BUILTIN API (primary since 2026-09-11) ------------------
    # XtQuantTrader is the miniQMT/standalone-trading EXTERNAL interface. The strategy
    # itself runs INSIDE the QMT client process, so connecting back to itself via
    # XtQuantTrader fails (connect() != 0) -- and miniQMT is being retired by the
    # broker anyway. The embedded model-trading API operates the account directly:
    #   get_trade_detail_data(acct_id, "stock", "account"/"position"/"order"/"trade")
    #   passorder(opType, priceType, acct, code, 5, price, volume, strategy, 0, "", userOrderId)
    #   cancel(order_id, acct)
    # XtQuantTrader stays as the legacy miniQMT fallback only.
    #
    # ---- QMT model-trading SANDBOX builtin API (primary since 2026-09-11) ----------
    # Verified against the live client's own mpython/pythonbalance.py and the official
    # demos (get_trade_detail_data(accountid, datatype, "POSITION")):
    #   get_trade_detail_data(accountid, accounttype, DATATYPE[, strategyname])
    #       DATATYPE UPPERCASE: ACCOUNT / POSITION / ORDER / DEAL
    #       objects expose m_str*/m_n*/m_d* fields (m_strInstrumentID, m_nVolume, ...)
    #   passorder(opType, orderType, accountid, orderCode, prType, modelprice, volume[, ContextInfo])
    #       opType 23=buy / 24=sell (DG build); NO userOrderId slot -> fingerprint resolve
    #   ContextInfo-driven cancel is build-specific; probe logs the real surface.

    def _builtin(self, name):
        g = globals().get(name)
        if callable(g):
            return g
        import builtins
        b = getattr(builtins, name, None)
        return b if callable(b) else None

    def _embed_acct(self):
        """Resolve the funding accountID for sandbox trade queries (NOT literal 'stock').

        Resolve-once-then-cache: repeated get_account() calls per query would spam the
        sandbox and risk cross-account drift mid-session if the client returns a
        different order. Fallback chain: resolved id -> self.account -> embed_account_id.
        """
        if getattr(self, "_acct_resolved", None):
            return self._acct_resolved
        self._acct_resolved = None
        ga = self._builtin("get_account")
        if ga:
            for t in ("stock", "STOCK", "future"):
                try:
                    a = ga(t)
                except Exception:
                    continue
                if isinstance(a, (list, tuple)) and a:
                    self._acct_resolved = str(a[0]); break
                if isinstance(a, str) and a:
                    self._acct_resolved = a; break
        if not self._acct_resolved:
            self._acct_resolved = self.account or self.embed_account_id
        _trace("embed acct resolved: %r" % self._acct_resolved)
        return self._acct_resolved

    def probe_embed(self):
        """Capability probe; dumps the sandbox trade-function surface to boot.log so
        per-build signature differences are diagnosable at a glance."""
        # Collect candidate trade functions from BOTH builtins and module globals:
        # sandbox builds inject them in either place (or both), and the actual set
        # differs per broker build -- this list is the diagnosis baseline.
        names = []
        try:
            import builtins as _b
            for n in dir(_b):
                if any(k in n.lower() for k in ("order", "trade", "cancel", "account")):
                    names.append(n)
            for n in globals():
                if any(k in n.lower() for k in ("order", "trade", "cancel", "account")) and n not in names:
                    names.append(n)
        except Exception:
            pass
        if not getattr(self, "_probe_fns", None):
            self._probe_fns = sorted(names)
        _trace("embed trade fns: %s" % ",".join(self._probe_fns))
        gtdd = self._builtin("get_trade_detail_data")
        po = self._builtin("passorder")
        if not (gtdd and po):
            self._embed_ok = False
            return False
        acct = self._embed_acct()
        for atype in ("STOCK", "stock", "8", "10"):
            try:
                rows = gtdd(acct, atype, "ACCOUNT")
            except Exception:
                rows = None
            if rows:
                attrs = [a for a in dir(rows[0]) if a.startswith("m_")][:18]
                _trace("embed ACCOUNT acct=%s atype=%s rows=%d attrs=%r" % (acct, atype, len(rows), attrs))
                self._acct_type_ok = atype
                self._embed_ok = True
                return True
        # API present but ACCOUNT momentarily empty (session still syncing) -> stay builtin
        self._embed_ok = True
        self._probe_empty = getattr(self, "_probe_empty", 0) + 1
        if self._probe_empty <= 1 or self._probe_empty % 10 == 0:
            _trace("embed probe: API present, ACCOUNT empty -- keep builtin (n=%d)"
                   % self._probe_empty)
        return True

    def embed_usable(self):
        if self._embed_ok is None:
            self.probe_embed()
        return bool(self._embed_ok)

    def _gtdd(self, table):
        """get_trade_detail_data(acct, accounttype, "TABLE"); [] is a valid empty snapshot."""
        gtdd = self._builtin("get_trade_detail_data")
        acct = self._embed_acct()
        for at in (self._acct_type_ok or "STOCK", "STOCK", "stock", "8"):
            try:
                return gtdd(acct, at, table.upper()) or []
            except Exception:
                continue
        return []

    @staticmethod
    def _obj_code(o):
        """Counter object -> "600519.SH" style code, deriving the suffix when absent."""
        c = str(getattr(o, "m_strInstrumentID", "") or getattr(o, "code", "") or
                getattr(o, "stock_code", "") or "")
        ex = str(getattr(o, "m_strExchangeID", "") or getattr(o, "sector_name", "") or "")
        if c and "." not in c:
            up = ex.upper()
            sec = "SH" if ("SH" in up or up in ("S",)) else \
                  ("SZ" if ("SZ" in up or up in ("Z",)) else (_expect_suffix(c) or "SH"))
            c = "%s.%s" % (c, sec)
        return c

    def embed_asset(self):
        """ACCOUNT row -> engine asset dict (None when the session has no asset snapshot)."""
        rows = self._gtdd("ACCOUNT")
        out = None
        for r in rows:
            mv = float(getattr(r, "m_dInstrumentValue", 0) or getattr(r, "market_value", 0) or 0)
            cash = float(getattr(r, "m_dAvailable", 0) or getattr(r, "available", 0) or
                         getattr(r, "cash", 0) or 0)
            frz = float(getattr(r, "m_dFrozenCash", 0) or getattr(r, "frozen_cash", 0) or 0)
            tot = float(getattr(r, "m_dBalance", 0) or getattr(r, "total_asset", 0) or (cash + frz + mv))
            out = {"cash": cash, "frozen_cash": frz, "total_asset": tot, "market_value": mv}
        return out

    def embed_positions(self):
        # Map raw position rows to the engine ledger shape. Two hard filters first:
        # qty<=0 rows are closed-but-not-cleared shells (booked positions would be
        # resurrected as ghosts), and code-less rows cannot be attributed at all.
        rows = self._gtdd("POSITION")
        out = []
        for p in rows:
            code = self._obj_code(p)
            qty = int(getattr(p, "m_nVolume", 0) or getattr(p, "volume", 0) or 0)
            if qty <= 0 or not code:
                continue
            open_p = float(getattr(p, "m_dOpenPrice", 0) or getattr(p, "open_price", 0) or 0)
            # FIX 2026-09-14: m_dBalance alone reads 0 on this build -> every snapshot
            # carried amount=0 and the engine header showed total pnl = -total_cost
            # (-113,927 for a ~-1k drawdown). Try the full field family, then estimate
            # qty*last so the ledger always has a usable market value.
            mv = 0.0
            for attr in ("m_dBalance", "m_dMarketValue", "m_dInstrumentValue",
                         "m_dPositionValue", "market_value"):
                try:
                    mv = float(getattr(p, attr, 0) or 0)
                except Exception:
                    mv = 0.0
                if mv > 0:
                    break
            if mv <= 0:
                last = 0.0
                for attr in ("m_dLastPrice", "m_dInstrumentLastPrice", "last_price", "price"):
                    try:
                        last = float(getattr(p, attr, 0) or 0)
                    except Exception:
                        last = 0.0
                    if last > 0:
                        break
                mv = last * qty
            out.append({
                "ts_code": code,
                "name": str(getattr(p, "m_strInstrumentName", "") or getattr(p, "name", "") or ""),
                "qty": qty,
                "can_use_qty": int(getattr(p, "m_nCanUseVolume", 0) or getattr(p, "can_use_volume", 0) or 0),
                "open_price": open_p, "cost_price": open_p, "amount": mv,
                "highest_price": open_p,
                "updated_at": _now_cn_str(),
            })
        return out

    def embed_orders(self):
        return self._gtdd("ORDER")

    def embed_orders_norm(self):
        """Account ORDER table -> normalized snapshot rows (MANUAL-SYNC 2026-10-28).

        Why this exists: order status used to be pushed ONLY by callbacks/receipts, so
        an order cancelled (or placed) by hand in the broker app never reached the
        decision side -- the local book stayed "accepted" forever, kept its cash/frozen
        budget and blocked same-day re-orders. The ORDER table is the counter's own
        today-book and is account scoped, so polling it is the missing reconciliation
        source. Rows are emitted verbatim-ish; attribution and reconciliation live in
        the gateway (it owns the dispatch table).

        Field families are probed (counter builds differ), never assumed:
          order id   m_strOrderSysID / order_id
          volume     m_nOrderVolume / order_volume / volume
          filled     m_nVolumeTraded / traded_volume / filled_volume
          price      m_dOrderPrice / m_dPrice / price
          remark     m_strRemark / order_remark / remark (our userOrderId wire form)
          time       m_strInsertDate+m_strInsertTime / order_time / "" (gateway stamps)
        """
        xtc = self._xtc
        buy_c = int(getattr(xtc, "STOCK_BUY", BUY_CONST_FALLBACK))
        sell_c = int(getattr(xtc, "STOCK_SELL", SELL_CONST_FALLBACK))
        rows = self._gtdd("ORDER")
        if rows and not getattr(self, "_ord_attrs_seen", False):
            # One-time field probe: the exact attr names of this counter build end up
            # in bridge_boot.log, which is how enum/field drift gets diagnosed later.
            self._ord_attrs_seen = True
            try:
                _trace("ORDER attrs: %s" % ",".join(
                    sorted(a for a in dir(rows[0]) if a.startswith("m_") or
                           a in ("order_id", "order_volume", "order_status"))))
            except Exception:
                pass
        out = []
        for o in rows:
            code = self._obj_code(o)
            oid = str(getattr(o, "m_strOrderSysID", "") or getattr(o, "order_id", "") or "")
            if not oid or not code:
                continue  # no identity / no code: cannot attribute or cancel
            # Field families are probed one by one (counter builds differ); missing values
            # stay 0/"" and the gateway decides what that means -- never fabricate here.
            side, _src, side_known = _deal_side(o, buy_c, sell_c)
            raw_status = getattr(o, "m_nOrderStatus", None)
            if raw_status is None:
                raw_status = getattr(o, "order_status", None)
            qty = int(getattr(o, "m_nOrderVolume", 0) or getattr(o, "order_volume", 0) or
                      getattr(o, "volume", 0) or 0)
            filled = int(getattr(o, "m_nVolumeTraded", 0) or
                         getattr(o, "traded_volume", 0) or
                         getattr(o, "filled_volume", 0) or 0)
            price = float(getattr(o, "m_dOrderPrice", 0) or getattr(o, "m_dPrice", 0) or
                          getattr(o, "price", 0) or 0)
            remark = str(getattr(o, "m_strRemark", "") or getattr(o, "order_remark", "") or
                         getattr(o, "remark", "") or "")
            created = str(getattr(o, "m_strInsertDate", "") or "")
            ins_time = str(getattr(o, "m_strInsertTime", "") or "")
            if created and ins_time:
                created = "%s %s" % (created, ins_time)
            if not created:
                created = str(getattr(o, "order_time", "") or "")
            out.append({
                "order_id": oid, "code": code, "side": side if side_known else "",
                "status": _order_status(raw_status),
                "qty": qty, "filled_qty": filled, "price": price,
                "remark": remark, "created_at": created,
                "side_known": bool(side_known),
                "side_unverified": (0 if side_known else 1), "side_raw": ("" if side_known else _src),
            })
        return out

    def embed_trades_rows(self):
        """Raw DEAL rows mapped to the bridge trade-event shape (side via _deal_side)."""
        rows = self._gtdd("DEAL")
        out = []
        for t in rows:
            code = self._obj_code(t)
            remark = str(getattr(t, "m_strRemark", "") or getattr(t, "order_remark", "") or "")
            price = float(getattr(t, "m_dPrice", 0) or getattr(t, "traded_price", 0) or 0)
            qty = int(getattr(t, "m_nVolume", 0) or getattr(t, "traded_volume", 0) or 0)
            ot = int(getattr(t, "m_nOrderType", 0) or getattr(t, "order_type", 0) or 0)
            # FIX 2026-09-14 drill-3: DEAL rows carry m_nDirection=48 (ASCII '0') while
            # m_nOrderType uses the counter's own codes -- the old mapping fell through to
            # SELL on a real BUY fill. P0 2026-09-18: the single-field shortcut was itself
            # the next bug (a real SELL booked as BUY); direction resolution now lives in
            # _deal_side(), which votes across every known enum space, refuses to let one
            # field override a conflicting one, and traces unresolved combos once.
            side, side_src, side_known = _deal_side(t, self.op_buy, self.op_sell)
            # Cross-check against the counter's order type: if the direction field(s) say BUY
            # while m_nOrderType is this build's SELL op, the enum space is not what we think.
            # Trace once per combination (bounded) so it shows up in bridge_boot.log.
            if side == BUY and ot == self.op_sell:
                ck = "conflict:%s:%s" % (side_src, ot)
                if ck not in _DIR_TRACE_SEEN:
                    _DIR_TRACE_SEEN.add(ck)
                    _trace("DEAL side CONFLICT: %s says BUY but m_nOrderType=%s (sell) code=%s"
                           % (side_src, ot, code))
            # From here on we assemble the fill row. Direction/amount/time come from
            # different field families per build; each keeps its own documented fallback.
            amount = float(getattr(t, "m_dTradeAmount", 0) or getattr(t, "amount", 0) or price * qty)
            td = str(getattr(t, "m_strTradeDate", "") or getattr(t, "trade_date", "") or "")
            tt = str(getattr(t, "m_strTradeTime", "") or getattr(t, "traded_time", "") or
                     getattr(t, "time", "") or "")
            # FIX 2026-09-14: counter DEAL carries date/time split ("20260914"+"131351");
            # reporting the bare HHMMSS broke the engine trade blotter (no time column).
            # FIX 2026-09-16: DEAL time drops the leading zero in the 9-o'clock hour
            # ("09:57:20" -> 5-char "95720"); fixed-width HHMMSS slicing produced ghost
            # times like "95:72:20" in the blotter. Left-pad to 6 digits before slicing --
            # only when non-empty, since "".zfill(6) fakes "000000" and would corrupt
            # the no-time fallback branch below. (ASCII discipline: this file must stay
            # byte-clean for the Windows/GBK strategy sandbox.)
            tt = tt.zfill(6) if tt else tt
            if td and tt:
                traded = "%s-%s-%sT%s:%s:%s+08:00" % (td[0:4], td[4:6], td[6:8],
                                                      tt[0:2].zfill(2), tt[2:4].zfill(2),
                                                      tt[4:6].zfill(2))
            elif tt:
                # TZ 2026-09-22 fix batch: the date part used the RAW LOCAL clock
                # (time.localtime) while the +08:00 label was hardcoded -- a fake
                # offset on any non-Beijing host. _now_cn_str expands epoch+8h so the
                # date and the label always agree (same helper as heartbeats).
                traded = _now_cn_str("%Y-%m-%dT") + \
                    tt[0:2].zfill(2) + ":" + tt[2:4].zfill(2) + ":" + tt[4:6].zfill(2) + "+08:00"
            else:
                traded = td or ""
            out.append({
                "order_id": remark or str(getattr(t, "m_strOrderSysID", "") or getattr(t, "order_id", "") or ""),
                "code": code,
                # Name is display-only for the trade ledger; never part of any
                # idempotency key. Counter builds expose it under different names.
                "name": str(getattr(t, "m_strInstrumentName", "") or
                            getattr(t, "stock_name", "") or
                            getattr(t, "m_strStockName", "") or
                            getattr(t, "name", "") or ""),
                "side": side if side_known else "", "price": price, "qty": qty, "amount": amount,
                "side_known": bool(side_known), "side_raw": side_src,
                "trade_id": str(getattr(t, "m_strTradeID", "") or getattr(t, "traded_id", "") or
                                getattr(t, "trade_no", "") or getattr(t, "id", "") or ""),
                "traded_at": traded,
                # SIGID-TRUNC: remark is whatever the counter kept of the reference we
                # submitted -- for the embedded path that is the 24-char wire form, not the
                # full signal_id. We report the raw counter value (never "repair" it here:
                # the bridge has no authoritative id table) and the gateway resolves it
                # back to the dispatch row's full signal_id before booking.
                "signal_id": remark,
                # P2-FEE 20260918 best-effort fee leg from the DEAL object (0 when absent).
                "fee": _fee_of(t),
            })
        return out

    def embed_place(self, req):
        # Normalize the request into counter primitives. Code suffix is validated
        # against the exchange rules (SH/SZ) BEFORE any order leaves -- a mismatched
        # suffix means the request was assembled wrong upstream, not a counter issue.
        po = self._builtin("passorder")
        code = str(req.get("code", "") or "")
        expect = _expect_suffix(code)
        if not expect:
            return False, "", "unsupported stock code: %s" % code
        suffix = code.split(".")[1].upper() if "." in code else ""
        if suffix and suffix != expect:
            return False, "", "exchange suffix mismatch: %s should be .%s" % (code, expect)
        head = code.split(".")[0]
        c6 = "%s.%s" % (head, expect)
        side = str(req.get("side", "") or "")
        op_type = self.op_buy if side == BUY else self.op_sell
        is_limit = str(req.get("price_type", "") or "").lower() == "limit"
        ptype = self.pr_limit if is_limit else self.pr_market
        price = float(req.get("price", 0) or 0) if is_limit else -1.0
        qty = int(req.get("qty", 0) or 0)
        signal_id = wire_ref(req.get("signal_id", ""))
        _trace("embed place side=%s op=%s limit=%s ptype=%s price=%s qty=%s sid=%s" % (
            ascii(side), op_type, is_limit, ptype, price, qty, signal_id))
        if not po:
            return False, "", "builtin passorder unavailable"
        # FIX 2026-09-14 drill-3: the 7-positional call left quickOrder at its
        # default 0 (K-line mode) -> the client skipped every submission with
        # "model not initialized yet" and NOTHING reached the counter. Official signature:
        # passorder(opType, orderType, accountid, orderCode, prType, price,
        #           volume, strategyName, quickOrder, userOrderId, ContextInfo)
        # quickOrder=1 => submit immediately, independent of bar/init. Ladder:
        # ladder keeps older builds (7/8 args) working via TypeError fallback.
        # core = the 7 mandatory positionals shared by every signature variant.
        # attempts walks from the FULL official signature down to bare 7-arg: each
        # step only drops optional/sandbox-specific args, so older builds fail with
        # TypeError (never a real submission) and fall through to the next variant.
        core = (op_type, self.order_type, self._embed_acct(), c6, ptype, price, qty)
        attempts = [
            core + ("qmt_bridge", 2, signal_id, self._ctx),
            core + ("qmt_bridge", 2, signal_id),
            core + ("qmt_bridge", 1, signal_id, self._ctx),
            core + ("qmt_bridge", 1, signal_id),
            core + ("qmt_bridge", 1),
            core + ("qmt_bridge",),
            core,
        ]
        last_err = None
        # TypeError = signature mismatch on THIS build -> try next variant.
        # Any other exception = real submission failure -> stop immediately
        # (the request may have partially reached the counter; caller must see it).
        for args in attempts:
            if len(args) == 11 and self._ctx is None:
                continue
            try:
                po(*args)
            except TypeError as e:
                last_err = e
                continue
            except Exception as e:
                _trace("embed passorder error (n=%d): %s" % (len(args), repr(e)))
                return False, "", "passorder error: %s" % e
            self._last_place = (head, op_type, price, qty, time.time())
            _trace("passorder ok n_args=%d" % len(args))
            return True, "", ""
        _trace("embed passorder all arities failed: %s" % repr(last_err))
        return False, "", "passorder arity fail: %s" % last_err

    def embed_cancel(self, exchange_order_id, code=""):
        # FIX 2026-09-14: (int,str)/(str,int) two-arg ladders all died with
        # C++ signature errors (seq:11 watchdog cancel lost). Official model
        # form is cancel(order_id:str, account_id, account_type, ContextInfo)
        # -- try the documented 4-arg forms first, then legacy 2-arg fallbacks.
        ca = self._builtin("cancel")
        if not ca:
            return False, "builtin cancel unavailable"
        oid = str(exchange_order_id or "").strip()
        if not oid:
            return False, "cancel needs exchange order_id"
        acct = self._embed_acct()
        ctx = getattr(self, "_ctx", None)
        # FIX-20261029-CANCELID: the numeric-arg leg must be built INSIDE the loop. The old
        # ladder did int(oid) while constructing the list, so a non-numeric exchange id
        # (the queued channel mints "xt<ts>" ids -- i.e. every order the bridge itself
        # places) raised ValueError BEFORE any attempt ran, and the documented 4-arg forms
        # below never got a chance: 2026-10-29 14:31:30 went
        # "cancel error: ValueError(...'xt1477443588')" while the sibling order cancelled ok.
        attempts = [
            ("4s", (oid, acct, "STOCK", ctx)),
            ("4l", (oid, acct, "stock", ctx)),
            ("3", (oid, acct, "STOCK")),
            ("2i", None),
            ("2s", (oid, acct)),
        ]
        errs = []
        for tag, args in attempts:
            if tag.startswith("4") and ctx is None:
                continue
            if tag == "2i":
                try:
                    args = (int(oid), acct)
                except ValueError:
                    continue
            try:
                ca(*args)
                _trace("embed cancel ok via %s" % tag)
                return True, ""
            except Exception as e:
                errs.append("%s:%s" % (tag, repr(e)[:80]))
        _trace("embed cancel all failed: " + " | ".join(errs))
        return False, "cancel error: %s" % errs[-1] if errs else "no attempt"

    def embed_resolve(self, req, signal_id="", timeout_sec=8.0):
        """poll ORDER for the just-placed order -> m_strOrderSysID. Prefer the remark
        we submit as userOrderId (exact); fall back to fingerprint match (code/op/
        price/qty, first unclaimed row). Defensive: legacy callers passed a bare
        signal_id string here -- normalize instead of crashing (2026-09-14 storm)."""
        # Normalize legacy callers: req may be a dict or a bare signal_id string.
        # The fingerprint (code/op/price/qty) comes from _last_place, set at place()
        # time -- it must NOT come from req alone, since remark-based attribution is
        # exactly what we are trying to recover when remark is empty.
        sig = ""
        if isinstance(req, dict):
            code6 = str((req.get("code") or "").split(".")[0])
            sig = str(req.get("signal_id", "") or "")
        else:
            sig = str(req or "")
            code6 = ""
        sig = str(signal_id or sig or "")
        _head, _op, _price, _qty, t0 = self._last_place or (code6, 0, 0.0, 0, time.time() - 5)
        deadline = time.time() + timeout_sec
        while time.time() < deadline:
            for o in self.embed_orders():
                remark = str(getattr(o, "m_strRemark", "") or getattr(o, "order_remark", "")
                             or getattr(o, "remark", "") or "")
                c = str(getattr(o, "m_strInstrumentID", "") or getattr(o, "code", "") or "")
                # SIGID-TRUNC: compare the WIRE form -- the counter can only ever echo
                # back what fit in the userOrderId slot, so an exact compare against the
                # full signal_id was always false and the lookup silently fell through to
                # the fingerprint branch below.
                if sig and remark == wire_ref(sig):
                    oid = str(getattr(o, "m_strOrderSysID", "") or getattr(o, "order_id", "") or "")
                    if oid:
                        return oid
                if code6 and c and c != code6:
                    continue
                ot = int(getattr(o, "m_nOrderType", 0) or 0)
                if _op and ot and ot != _op:
                    continue
                pq = float(getattr(o, "m_dOrderPrice", 0) or getattr(o, "m_dPrice", 0) or 0)
                qv = int(getattr(o, "m_nOrderVolume", 0) or getattr(o, "volume", 0) or 0)
                if _price and pq and abs(pq - _price) > 0.001:
                    continue
                if _qty and qv and qv != _qty:
                    continue
                oid = str(getattr(o, "m_strOrderSysID", "") or getattr(o, "order_id", "") or "")
                if oid:
                    return oid
            time.sleep(0.5)
        return ""

    # ---- legacy miniQMT XtQuantTrader fallback (kept; broker may retire miniQMT) ----
    def ensure(self):
        # Import once, remember the verdict: repeated import attempts per call would
        # mask the first failure cause. Every connect step is verified against a
        # REAL query (asset) -- start()/connect() returning 0 does not guarantee the
        # client side is logged in, and an unverified trader poisons later calls.
        if self._import_tried:
            if self._trader is None:
                raise RuntimeError("embedded xtquant unavailable (previous import failed)")
            return
        self._import_tried = True
        try:
            from xtquant.xttrader import XtQuantTrader
            from xtquant import xtconstant
            from xtquant.xttype import StockAccount
        except Exception as e:
            _trace("xtquant import FAIL: " + repr(e))
            raise RuntimeError("embedded xtquant unavailable: %s" % e)
        trader = XtQuantTrader(self.xt_path, self.session_id)
        try:
            if trader.start() is not None:  # 0 = started
                # Non-zero/None means the QMT client is closed or auto-login is off --
                # raise (not return) so the caller stops() this trader and retries with
                # a fresh session instead of keeping a half-started one.
                raise RuntimeError("XtQuantTrader.start() failed")
            if trader.connect() != 0:
                raise RuntimeError("XtQuantTrader.connect() failed")
            acc = StockAccount(self.account)
            time.sleep(0.8)
            if trader.query_stock_asset(acc) is None:
                raise RuntimeError("query_stock_asset() None -- client not logged in / trade unlocked?")
        except Exception:
            # stop() on ANY failure: a half-started trader keeps shared-memory writer
            # threads alive and each retry cycle leaks another set (WaitingFreeWriter
            # limit) until the QMT client needs a manual restart.
            try:
                trader.stop()
            except Exception:
                pass
            raise
        self._trader = trader
        self._acc = acc
        self._xtc = xtconstant
        _trace("xtquant connected account=%s session=%s" % (self.account, self.session_id))

    def place(self, req):
        """place one order -> (ok, order_ref, err). order_ref "seq:<n>"; resolve_order_id
        maps it to the exchange order id for gateway-side seq mapping / future cancels."""
        # Route order: dry-run -> embedded sandbox -> legacy miniQMT. Code suffix is
        # re-validated here too (embed_place does the same for its path); duplicated
        # on purpose because the two paths share no normalization step.
        signal_id = str(req.get("signal_id", "") or "")
        if self.dry_run:
            _trace("dry place %s %s %s qty=%s signal=%s" % (
                req.get("side"), req.get("code"), req.get("price_type"),
                req.get("qty"), signal_id))
            return True, "DRYRUN-%d" % int(time.time() * 1000), ""
        if self.embed_usable():
            return self.embed_place(req)
        self.ensure()
        code = str(req.get("code", "") or "")
        expect = _expect_suffix(code)
        if not expect:
            return False, "", "unsupported stock code: %s" % code
        suffix = code.split(".")[1].upper() if "." in code else ""
        if suffix and suffix != expect:
            return False, "", "exchange suffix mismatch: %s should be .%s" % (code, expect)
        if suffix != expect:
            code = "%s.%s" % (code.split(".")[0], expect)
        side = str(req.get("side", "") or "")
        xtc = self._xtc
        ot = int(getattr(xtc, "STOCK_BUY", BUY_CONST_FALLBACK)) if side == BUY else \
            int(getattr(xtc, "STOCK_SELL", SELL_CONST_FALLBACK))
        pt = int(_price_type_const(req.get("price_type"), code, xtc))
        price = float(req.get("price", 0) or 0)
        qty = int(req.get("qty", 0) or 0)
        try:
            seq = self._trader.order_stock(
                self._acc, code, ot, qty, pt, price, "qmt_bridge", signal_id)
        except Exception as e:
            _trace("place xt error: " + repr(e))
            return False, "", "order_stock error: %s" % e
        if seq <= 0:
            _trace("place rejected seq=%s sig=%s" % (seq, signal_id))
            return False, "", ("order_stock failed (seq=%s): %s qty=%s -- counter rejected"
                               " (check trade permission / unlock / session)" % (seq, code, qty))
        return True, "seq:%s" % seq, ""

    def resolve_order_id(self, signal_id, pending_ref, req=None):
        """poll orders by order_remark(signal_id) -> exchange order id (for gateway
        seq->exchange mapping and later cancels). dry_run keeps the dry ref.

        M-3 (2026-09-22 fix batch) second leg of the order-status confirmation:
        besides the resolved id this call now records WHETHER the counter actually
        showed our order (self.last_resolve_confirmed). Rationale: embed_place()
        returns True as soon as passorder() does not raise, which is only proof that
        the call was accepted by the client -- the counter can still refuse the order
        a moment later, and with no confirmation the gateway used to report a plain
        "accepted" forever (the deal leg has _bridge_tick's DEAL polling, the order
        leg had no second check at all). This flag is pure observability: it never
        changes ok, never re-sends, and the seq-based idempotency anchor is intact.
        """
        # Default to "confirmed": dry-run and signal-less legacy calls have no counter
        # lookup to confirm against and must not be downgraded by this change.
        # FIX 2026-09-14 drill-3: the embed call used to pass signal_id (a string)
        # into embed_resolve(req) -> AttributeError on req.get("code") -> the whole
        # _handle_cmd body after place() died before _report/_record_seen, so the
        # gateway never got a result and the bridge re-PLACED the order every poll
        # (~220 submissions in 4 min -- counter-side storm, caught by quickTrade=0
        # only because none of them reached the exchange). Never trust callers.
        self.last_resolve_confirmed = True
        try:
            if self.dry_run or not signal_id:
                return pending_ref
            if self.embed_usable():
                oid = self.embed_resolve(req or {}, signal_id)
                # Empty result == the ORDER table never showed this order inside the
                # poll window (8s). Keep the seq ref as the reference, but say so.
                self.last_resolve_confirmed = bool(oid)
                return oid or pending_ref
            for _ in range(3):
                try:
                    orders = self._trader.query_stock_orders(self._acc) or []
                except Exception:
                    # Query failed => we genuinely do not know: report unconfirmed.
                    self.last_resolve_confirmed = False
                    return pending_ref
                for o in orders:
                    remark = str(getattr(o, "order_remark", "") or getattr(o, "remark", "") or "")
                    # SIGID-TRUNC: same wire-form compare as embed_resolve (the counter
                    # only ever holds the truncated userOrderId we submitted).
                    if remark == wire_ref(signal_id):
                        oid = str(getattr(o, "order_id", "") or "")
                        if oid:
                            self.last_resolve_confirmed = True
                            return oid
                time.sleep(1.0)
            self.last_resolve_confirmed = False  # polled 3 rounds, order never seen
        except Exception as e:
            _trace("resolve_order_id error: " + repr(e))
            # A crash here is exactly the "we do not know" case (the old code fell
            # through silently while the gateway still reported accepted).
            self.last_resolve_confirmed = False
        return pending_ref

    def cancel(self, seq, exchange_order_id, code=""):
        """cancel by exchange order id -> (ok, err). dry_run -> success stub;
        embed path first, legacy miniQMT cancel_order_stock as fallback."""
        if self.dry_run:
            _trace("dry cancel order_id=%s" % exchange_order_id)
            return True, ""
        if self.embed_usable():
            return self.embed_cancel(exchange_order_id, code)
        self.ensure()
        try:
            n = int(str(exchange_order_id or ""))
        except (TypeError, ValueError):
            return False, "invalid exchange order_id: %s" % exchange_order_id
        try:
            self._trader.cancel_order_stock(self._acc, n)
            return True, ""
        except Exception as e:
            _trace("cancel xt error: " + repr(e))
            return False, "cancel_order_stock error: %s" % e

    def query_positions(self):
        """positions snapshot -> gateway dict list (schema == handler.on_positions)."""
        if self.dry_run:
            return []
        if self.embed_usable():
            try:
                return self.embed_positions()
            except Exception as e:
                _trace("embed positions error: " + repr(e))
        self.ensure()
        try:
            raw = self._trader.query_stock_positions(self._acc) or []
        except Exception as e:
            _trace("query positions error: " + repr(e))
            return []
        out = []
        for p in raw:
            if int(getattr(p, "volume", 0) or 0) <= 0:
                continue
            out.append({
                "ts_code": str(getattr(p, "stock_code", "") or ""),
                "name": str(getattr(p, "stock_name", "") or ""),
                "qty": int(getattr(p, "volume", 0) or 0),
                "can_use_qty": int(getattr(p, "can_use_volume", 0) or 0),
                "open_price": float(getattr(p, "open_price", 0) or 0),
                "cost_price": float(getattr(p, "open_price", 0) or 0),
                "amount": float(getattr(p, "market_value", 0) or 0),
                "highest_price": float(getattr(p, "open_price", 0) or 0),
                "updated_at": _now_cn_str(),
            })
        return out

    def query_asset(self):
        """account asset snapshot (cash/frozen/total/market_value). dry_run -> None."""
        if self.dry_run:
            return None
        if self.embed_usable():
            try:
                return self.embed_asset()
            except Exception as e:
                _trace("embed asset error: " + repr(e))
        self.ensure()
        try:
            raw = self._trader.query_stock_asset(self._acc)
        except Exception as e:
            _trace("query asset error: " + repr(e))
            return None
        if not raw:
            return None

        def g(k, d=0.0):
            if isinstance(raw, dict):
                return raw.get(k, d)
            return getattr(raw, k, d)

        return {
            "cash": float(g("cash") or 0),
            "frozen_cash": float(g("frozen_cash") or 0),
            "total_asset": float(g("total_asset") or 0),
            "market_value": float(g("market_value") or 0),
        }

    def query_trades(self):
        """trades list (order_remark attribution + side) -> type=trade rows."""
        if self.dry_run:
            return []
        if self.embed_usable():
            try:
                return self.embed_trades_rows()
            except Exception as e:
                _trace("embed trades error: " + repr(e))
        self.ensure()
        try:
            raw = self._trader.query_stock_trades(self._acc) or []
        except Exception as e:
            _trace("query trades error: " + repr(e))
            return []
        xtc = self._xtc
        buy_c = int(getattr(xtc, "STOCK_BUY", BUY_CONST_FALLBACK))
        sell_c = int(getattr(xtc, "STOCK_SELL", SELL_CONST_FALLBACK))
        out = []
        for t in raw:
            # P0 2026-09-18: same policy as the embed path. The old
            # `BUY if ot == buy_c else SELL` booked every fill whose order_type did
            # not match as a SELL (the 2026-08-31 incident shape, mirrored). Now both
            # paths share _deal_side (multi-space vote + once-only unresolved trace).
            side, _src, side_known = _deal_side(t, buy_c, sell_c)
            price = float(getattr(t, "executed_price", getattr(t, "trd_price", 0.0)) or 0.0)
            qty = int(getattr(t, "executed_volume", getattr(t, "trd_volume", getattr(t, "volume", 0))) or 0)
            amount = float(getattr(t, "executed_amount", getattr(t, "trd_amount", price * qty)) or 0)
            remark = str(getattr(t, "order_remark", "") or getattr(t, "remark", "") or "")
            tid = str(getattr(t, "executed_id", getattr(t, "trd_id", getattr(t, "traded_id", ""))) or "")
            out.append({
                "order_id": remark or str(getattr(t, "order_id", "") or ""),
                "code": str(getattr(t, "stock_code", "") or ""),
                # Name is display-only for the trade ledger; never part of any
                # idempotency key. Counter builds expose it under different names.
                "name": str(getattr(t, "stock_name", "") or
                            getattr(t, "m_strStockName", "") or
                            getattr(t, "name", "") or
                            getattr(t, "m_strInstrumentName", "") or ""),
                "side": side if side_known else "", "price": price, "qty": qty, "amount": amount,
                "side_known": bool(side_known), "side_raw": _src,
                "trade_id": tid,
                "traded_at": str(getattr(t, "trd_time", getattr(t, "trade_time", "")) or ""),
                # SIGID-TRUNC: legacy-path twin of the embed DEAL leg above -- the counter
                # reports the wire form of our reference, the gateway resolves it back.
                "signal_id": remark,
                # P2-FEE 20260918 best-effort fee leg (0 when the build hides it).
                "fee": _fee_of(t),
            })
        return out

    def query_orders(self):
        """Today's ORDER table -> (rows, synced). synced=False means the query itself failed.

        Why a tuple: an empty list is a legitimate snapshot (no orders today) and the
        gateway must never read "query error" as "every local order vanished" -- that
        would mass-close live orders. So the caller publishes whether the read really
        succeeded, exactly like the positions/account `synced` legs.
        """
        if self.dry_run:
            return [], True
        if self.embed_usable():
            try:
                return self.embed_orders_norm(), True
            except Exception as e:
                _trace("embed orders error: " + repr(e))
        try:
            self.ensure()
        except Exception as e:
            # No session at all -> we genuinely do not know today's orders.
            _trace("query orders session error: " + repr(e))
            return [], False
        try:
            raw = self._trader.query_stock_orders(self._acc) or []
        except Exception as e:
            _trace("query orders error: " + repr(e))
            return [], False
        xtc = self._xtc
        buy_c = int(getattr(xtc, "STOCK_BUY", BUY_CONST_FALLBACK))
        sell_c = int(getattr(xtc, "STOCK_SELL", SELL_CONST_FALLBACK))
        out = []
        for o in raw:
            code = self._obj_code(o)
            oid = str(getattr(o, "order_id", "") or "")
            if not oid or not code:
                continue
            side, _src, side_known = _deal_side(o, buy_c, sell_c)
            out.append({
                "order_id": oid, "code": code, "side": side if side_known else "",
                "status": _order_status(getattr(o, "order_status", None)),
                "qty": int(getattr(o, "order_volume", 0) or 0),
                "filled_qty": int(getattr(o, "traded_volume", 0) or 0),
                "price": float(getattr(o, "price", 0) or 0),
                "remark": str(getattr(o, "order_remark", "") or getattr(o, "remark", "") or ""),
                "created_at": str(getattr(o, "order_time", "") or ""),
                "side_known": bool(side_known), "side_unverified": (0 if side_known else 1),
            })
        return out, True


import time  # noqa: E402  (canonical adapter needs time for connect sleep / order polling)


XT = _XtAdapter_holder = None


def _read_cfg():
    """cfg multi-encoding fallback: utf-8-sig / utf-8 / gbk (ops tooling rewrites vary)."""
    import json
    raw = open(CFG_PATH, "rb").read()
    for enc in ("utf-8-sig", "utf-8", "gbk"):
        try:
            return json.loads(raw.decode(enc))
        except Exception:
            continue
    return {}


def _xt():
    """Lazy singleton XtOps adapter shared by init/handlebar (QMT gives no instance state)."""
    global _XtAdapter_holder
    if _XtAdapter_holder is None:
        cfg = _read_cfg()
        _XtAdapter_holder = _XtOps(account=str(cfg.get("account", "")),
                                   dry_run=bool(cfg.get("dry_run", False)),
                                   xt_path=str(cfg.get("xt_path", "") or ""),
                                   session_id=int(cfg.get("session_id", 2) or 2),
                                   embed_account_id=str(cfg.get("embed_account_id", "stock") or "stock"),
                                   po_params=cfg.get("passorder") or {})
    return _XtAdapter_holder


def _load_cmds():
    """Read the gateway-pushed cmd file; any read/parse failure -> empty round (never raise)."""
    import json
    try:
        f = open(CMD_PATH, "rb")
        raw = f.read()
        f.close()
        data = json.loads(raw.decode("utf-8"))
        return data
    except Exception as e:
        _trace("cmd read fail: " + repr(e))
        return {"ts": 0, "cmds": []}


def _record_seen(seq):
    # P3-OPS 20260918: a failed seen-write used to be silently swallowed -- if the
    # dedup record does not durably land, a bridge restart replays that seq (exactly
    # the drill-3 duplicate-order shape), so the guard itself stopped being fail-safe.
    # Now failure returns False and the caller refuses the order (prefer a stuck
    # inflight row for ops over a duplicated real order).
    try:
        if not _dir_ready(SEEN_PATH):
            raise IOError("bridge dir not a directory on this host: " + repr(SEEN_PATH))
        f = open(SEEN_PATH, "a")
        f.write(str(seq) + "\n")
        f.close()
        return True
    except Exception as e:  # noqa: BLE001
        _trace("seen record FAILED seq=%s err=%r" % (seq, e))
        return False


def _load_seen():
    """Rebuild the executed-seq dedup set from the append-only seen file (empty if absent)."""
    out = set()
    try:
        f = open(SEEN_PATH, "rb")
        for ln in f:
            s = ln.strip()
            if s:
                out.add(s)
        f.close()
    except Exception:
        pass
    return out


def _apply_order_floor(cmd, cfg):
    """v3 order-floor fallback (server-side 1-lot floor is authoritative).

    mode=legacy (default): leave qty untouched (zero behavior change).
    mode=one_lot: if the server sent a sub-lot qty (0 < qty < 100), raise it to one lot,
    but only when the one-lot cost is within lot_fallback_cap (cap<=0 means no ceiling).
    Larger qty/non-lot multiples are never rewritten here: the engine owns sizing.
    """
    mode = str((cfg or {}).get("order_floor_mode", "legacy") or "legacy").lower()
    if mode != "one_lot":
        return
    try:
        qty = int(cmd.get("qty", 0) or 0)
        price = float(cmd.get("price", 0) or 0)
    except Exception:
        return
    lot = 100
    if qty <= 0 or qty >= lot or price <= 0:
        return
    cap = float((cfg or {}).get("lot_fallback_cap", 0) or 0)
    one_lot = price * lot
    sig = str(cmd.get("signal_id", "") or "")
    if cap > 0 and one_lot > cap:
        _trace("one_lot floor refused: one_lot=%.2f cap=%.2f qty=%s sig=%s" % (one_lot, cap, qty, sig))
        return
    cmd["qty"] = lot
    _trace("one_lot floor raised: %s -> %s (price=%.3f one_lot=%.2f) sig=%s" % (qty, lot, price, one_lot, sig))


def _handle_cmd(cmd, seen):
    import json
    kind = str(cmd.get("kind", ""))
    seq = str(cmd.get("seq", ""))
    if not seq or seq in seen:
        return False
    _trace("cmd kind=%s seq=%s" % (kind, seq))
    # FIX 2026-09-14 drill-3: dedupe is registered BEFORE execution. A crash after
    # the order actually left the bridge must NOT make the bridge re-place it every
    # poll (old order: 221 duplicate submissions in ~4 minutes). Worst case of
    # record-first is a stuck-inflight row -- recoverable by ops; a duplicated
    # real order is not.
    # P3-OPS 20260918: record-before-execute is only safe if the record DURABLY
    # lands. When seen-write fails we refuse the order (return False -> cmd stays
    # pending, retried next tick) instead of executing an unreplay-safe order.
    if not _record_seen(seq):
        _trace("cmd refused (dedup not durable) kind=%s seq=%s" % (kind, seq))
        return False
    seen.add(seq)
    try:
        if kind == "order":
            # 2027-01-02 ORDER-EXEC-WINDOW (504): when the baked guard switch is on, re-check
            # the window deadline at the actual execution point before passorder. Guard off
            # (factory default) skips every check -> byte-identical to the old behaviour.
            if _exec_window_guard_enabled():
                _vu = str(cmd.get("valid_until", "") or "")
                _vu_epoch = _rfc3339_to_epoch(_vu)
                _nw_blocked, _nw_label = _no_new_order_window()
                if _vu_epoch is None or time.time() > _vu_epoch or _nw_blocked:
                    err = "order_window_expired: valid_until=%s now=%s window=%s" % (
                        _vu or "missing", _now_cn_str(), _nw_label or "none")
                    _report({"type": "order_result", "seq": seq, "ok": False,
                             "order_id": "", "err": err,
                             "signal_id": str(cmd.get("signal_id", "") or "")})
                    _trace("order refused (exec window) seq=%s %s" % (seq, err))
                    return True
            _apply_order_floor(cmd, _TICK.get("cfg") or {})
            try:
                ok, order_id, err = _xt().place(cmd)
            except Exception as e:
                _trace("place error: " + repr(e))
                ok, order_id, err = False, "", "place error: %s" % e
            if ok:
                # poll exchange order id so gateway can map seq->exchange id (for cancels)
                try:
                    order_id = _xt().resolve_order_id(str(cmd.get("signal_id", "")),
                                                      order_id, cmd)
                except Exception as e:
                    _trace("resolve error (kept seq ref): " + repr(e))
            # signal_id is echoed back for audit/reconciliation (the gateway already maps seq);
            # keeping it here means a bridge-side report can always be traced to its dispatch row.
            result = {"type": "order_result", "seq": seq, "ok": ok,
                      "order_id": order_id, "err": err,
                      "signal_id": str(cmd.get("signal_id", "") or "")}
            # M-3 (2026-09-22 fix batch) order-leg second confirmation.
            # Defect: passorder() not raising was taken as "the counter accepted the
            # order", so the bridge reported ok=True and the gateway forwarded a plain
            # "accepted" status -- if the counter refused it a moment later nothing ever
            # corrected that row (the deal leg has DEAL polling, the order leg had none).
            # Fix: publish whether the ORDER-table lookup actually saw the order. This
            # is an EXTRA field only -- ok/seq keep their exact meaning (idempotency
            # anchor untouched, no re-send, dispatch row still settles on this report),
            # so an older gateway simply ignores it.
            if ok:
                result["order_confirmed"] = bool(getattr(_xt(), "last_resolve_confirmed", True))
            _report(result)
            _trace("order_result seq=%s ok=%s oid=%s confirmed=%s" % (
                seq, ok, order_id, result.get("order_confirmed")))
        elif kind == "cancel":
            # CANCEL-STATE (2026-10-28): never even send a cancel inside the no-cancel
            # window -- the exchange rejects it, and an accepted request would be
            # reported upstream as "cancelled" (the 600362 incident). The gateway
            # refuses to enqueue too; this is the last gate for commands enqueued
            # just before the window opened.
            blocked, wlabel = _no_cancel_window()
            if blocked:
                err = "no-cancel window %s: cancel request not sent" % wlabel
                _report({"type": "cancel_result", "seq": seq, "ok": False, "err": err})
                _trace("cancel refused (no-cancel window) seq=%s window=%s" % (seq, wlabel))
                return True
            try:
                ok, err = _xt().cancel(seq, cmd.get("order_id"), cmd.get("code"))
            except Exception as e:
                _trace("cancel error: " + repr(e))
                ok, err = False, "cancel error: %s" % e
            _report({"type": "cancel_result", "seq": seq, "ok": bool(ok), "err": err})
            _trace("cancel_result seq=%s ok=%s" % (seq, ok))
        elif kind == "diag":
            # ops diagnostic: raw dump of trade-detail tables for the live session
            dump = {}
            adapter = _xt()
            for table in ("ACCOUNT", "POSITION", "ORDER", "DEAL"):
                try:
                    rows = adapter._gtdd(table)
                    e0 = {}
                    if rows:
                        p0 = rows[0]
                        for a in dir(p0):
                            if a.startswith("_"):
                                continue
                            try:
                                v = getattr(p0, a)
                                if callable(v):
                                    continue
                                e0[a] = str(v)[:40]
                            except Exception:
                                pass
                    dump[table] = {"n": len(rows), "first": e0}
                except Exception as e:
                    dump[table] = {"err": repr(e)}
            _report({"type": "diag", "seq": seq, "dump": dump})
            _trace("diag done: " + ",".join("%s=%s" % (k, dump[k].get("n", dump[k].get("err"))) for k in dump))
        else:
            # unknown kind: negative-ack so gateway can settle it rather than hang inflight
            _report({"type": "order_result", "seq": seq, "ok": False,
                     "order_id": "", "err": "unknown kind: %s" % kind})
    except Exception as e:
        _trace("handle_cmd fatal seq=%s: %s" % (seq, repr(e)))
        try:
            _report({"type": "order_result", "seq": seq, "ok": False,
                     "order_id": "", "err": "bridge internal error: %s" % e})
        except Exception:
            pass
    return True


_TICK = {"cfg": None, "seen": None, "last_cmd_ts": 0.0, "n": 0,
         "last_pos": 0.0, "last_hb": 0.0, "pos_sec": 30.0, "hb_sec": 5.0,
         "last_orders": 0.0, "orders_sec": 10.0,
         # CLOSE-RECON: day of the last real tick ("" = the bridge has never ticked).
         "last_tick_day": ""}


def _bridge_tick():
    """FIX 2026-09-14 drill-3 round 3: get_trade_detail_data only returns rows on
    the model MAIN thread (init/handlebar callbacks). A background worker thread
    saw ACCOUNT/POSITION/ORDER/DEAL empty FOREVER (diag dump n=0 x4 while the
    account was logged in and an order had already filled on the counter), while
    the same queries worked from the blocking-init main thread all morning. The
    bridge therefore now runs ENTIRELY inline on the handlebar tick (~3s cadence
    observed live) and the worker thread is retired -- which also kills the
    thread-freeze-across-session-breaks failure mode. English: everything runs on
    QMT's main callback thread; gtdd data is only visible there."""
    st = _TICK
    if st["cfg"] is None:
        cfg = _read_cfg()
        st["cfg"] = cfg
        # MANUAL-SYNC 2026-10-28: positions/asset cadence tightened 30s -> 10s so manual
        # trades show up in the ledger (and the cash gate) within one poll, not half a minute.
        st["pos_sec"] = float(cfg.get("positions_sec", 10.0) or 10.0)
        st["hb_sec"] = float(cfg.get("heartbeat_sec", 5.0) or 5.0)
        # MANUAL-SYNC 2026-10-28: the ORDER-table snapshot is the reconciliation source
        # for hand-placed / hand-cancelled orders; its cadence is separate (and faster)
        # because order status is what unblocks the cash/budget gates.
        st["orders_sec"] = float(cfg.get("orders_sec", 10.0) or 10.0)
        _trace("cfg loaded: dry=" + str(cfg.get("dry_run")))
    if st["seen"] is None:
        st["seen"] = _load_seen()
        _trace("seen seqs loaded: %d" % len(st["seen"]))
    cfg = st["cfg"]
    seen = st["seen"]
    st["n"] += 1
    # CLOSE-RECON: remember the day of the last real tick -- the bridge only ticks on
    # market days, so "no tick today" is the honest non-trading-day signal the
    # 15:01 probe uses to stay quiet on weekends/holidays.
    st["last_tick_day"] = _now_cn_str("%Y-%m-%d")
    now = time.time()
    # 1) heartbeat (gateway drives queued_connected from this)
    if now - st["last_hb"] >= st["hb_sec"]:
        st["last_hb"] = now
        try:
            _report({"type": "heartbeat",
                     "ts": _now_cn_str(),
                     "n": st["n"]})
        except Exception as e:
            _trace("report fail: " + repr(e))
    # 2) commands (ts-gated + per-seq dedup; bridge_seen.jsonl reload on restart)
    try:
        csize = os.path.getsize(CMD_PATH)
    except Exception:
        csize = 0
    if csize > 0:
        try:
            data = _load_cmds()
            cts = float(data.get("ts", 0) or 0)
            cmds = data.get("cmds") or []
            if cts > st["last_cmd_ts"]:
                st["last_cmd_ts"] = cts
            else:
                # FIX 2026-09-14 drill-3: gateway clock once jumped ahead (9/11
                # file carried ts=2026-09-23); a cached future ts then silently
                # gate-locked every real order after it. ts is change-detection
                # only -- unknown seqs must still be handled (seen dedupe keeps
                # this idempotent).
                cmds = [c for c in cmds if str(c.get("seq", "")) not in seen]
            for c in cmds:
                handled = _handle_cmd(c, seen)
                if handled and c.get("seq"):
                    seen.add(str(c.get("seq")))
        except Exception as e:
            _trace("cmd parse fail: " + repr(e))
    # 3) positions / asset / trades periodic snapshots -- main-thread gtdd only.
    if now - st["last_pos"] >= st["pos_sec"]:
        st["last_pos"] = now
        adapter = _xt()
        try:
            poss = adapter.query_positions()
            snap_ts = _now_cn_str()
            if poss:
                # synced/data_ts tell the engine whether this snapshot reflects a live broker
                # session. Empty snapshots are reported too (with synced=false) so the server
                # can distinguish "flat book" from "session not synced" instead of clearing.
                _report({"type": "positions", "positions": poss,
                         "synced": True, "data_ts": snap_ts})
            else:
                _report({"type": "positions", "positions": [],
                         "synced": False, "data_ts": snap_ts})
                _trace("empty positions snapshot (session not synced?)")
        except Exception as e:
            _trace("positions snapshot error: " + repr(e))
        try:
            asset = adapter.query_asset()
            if asset:
                _report({"type": "account", "asset": asset,
                         "synced": True, "data_ts": _now_cn_str()})
            else:
                _trace("empty account snapshot (session not synced?)")
        except Exception as e:
            _trace("asset snapshot error: " + repr(e))
        try:
            # SELLFILL-RETRY reporting-compensation contract (fix batch 2026-10-06 wave 2,
            # aligned with qmt_bridge.py::_report_new_trades). This bridge compensates by
            # re-reporting the FULL DEAL snapshot every tick: _report() only _trace()s a failed
            # file write and does not retry, yet no fact is lost, because the counter's DEAL list
            # is the authoritative source and the next query_trades() returns the same row again.
            # Duplicates are absorbed by the gateway store.apply_fill dedup
            # ((order_id,side,price,qty) + time window, plus the trade_id anchor).
            # The old HTTP bridge was the opposite: one POST per trade_id, marked as reported
            # BEFORE sending, so anything lost in a gateway restart / network blip vanished
            # forever. Wave 2 changed it to "mark only when delivered", so whether a missed
            # report self-heals no longer depends on which bridge is in use.
            # NOTE: this file must stay pure ASCII (it runs inside the QMT GBK sandbox).
            for trow in adapter.query_trades():
                _report({"type": "trade", **trow})
        except Exception as e:
            _trace("trades snapshot error: " + repr(e))
    # 4) ORDER-table snapshot (MANUAL-SYNC 2026-10-28) -- the only leg that makes
    # hand-placed / hand-cancelled orders visible to the decision side. Sent on its
    # own cadence because order status is what releases frozen cash and same-day
    # re-order blocks. `synced` is published so an empty/erroring read is never
    # mistaken for "every order vanished" by the gateway reconciler.
    if now - st["last_orders"] >= st["orders_sec"]:
        st["last_orders"] = now
        try:
            orows, osynced = _xt().query_orders()
            _report({"type": "orders_snapshot", "orders": orows,
                     "synced": bool(osynced), "data_ts": _now_cn_str()})
        except Exception as e:
            _trace("orders snapshot error: " + repr(e))


# ===========================================================================
# CANCEL-STATE (2026-10-28) -- no-cancel session window, LAST gate on the bridge.
#
# The gateway already refuses to enqueue a cancel inside the window
# (qmt_gateway/broker.py, same default values). This is the final gate: a cancel
# command enqueued just before the window opened must NOT be executed inside it --
# the exchange rejects cancels during the auction sessions, and an "accepted"
# request is read upstream as "cancelled" (the 600362 incident: the local row said
# cancelled while the order had actually filled).
#
# Keep in sync with: Go rules.qmt.no_cancel_windows (default 09:20-09:30,14:57-15:00)
# and qmt_gateway/broker.py::DEFAULT_NO_CANCEL_WINDOWS.
#
# NOTE: this file must stay pure ASCII (it runs inside the QMT GBK sandbox).
# ===========================================================================
DEFAULT_NO_CANCEL_WINDOWS = "09:20-09:30,14:57-15:00"
# 504 ORDER-EXEC-WINDOW: same defaults as Go DefaultNoNewOrderWindows (09:15-09:30,14:52-15:00).
DEFAULT_NO_NEW_ORDER_WINDOWS = "09:15-09:30,14:52-15:00"
_EXEC_GUARD = {"key": None, "on": False}


def _exec_window_guard_enabled(cfg=None):
    """Static switch exec_window_guard_enabled from the baked params file (default False).

    Off = zero window/valid_until checks (byte-identical legacy path). The cfg dict may
    carry an explicit override (tests / ops config); otherwise read the baked
    local_executor_params.json next to this file (mtime-cached).
    """
    c = cfg if cfg is not None else (_TICK.get("cfg") or {})
    if isinstance(c, dict) and "exec_window_guard_enabled" in c:
        return bool(c.get("exec_window_guard_enabled"))
    try:
        p = os.path.join(BRIDGE_DIR, "local_executor_params.json")
        mt = os.path.getmtime(p)
        if _EXEC_GUARD["key"] == mt:
            return bool(_EXEC_GUARD["on"])
        import json
        with open(p, "rb") as fh:
            doc = json.loads(fh.read().decode("utf-8"))
        on = bool((doc.get("params") or {}).get("exec_window_guard_enabled", False))
        _EXEC_GUARD["key"] = mt
        _EXEC_GUARD["on"] = on
        return on
    except Exception:
        return False


def _rfc3339_to_epoch(s):
    """Parse RFC3339 'YYYY-MM-DDTHH:MM:SS+08:00' to epoch seconds; None when malformed."""
    try:
        t = str(s or "").strip()
        if len(t) < 19 or t[10] not in ("T", " "):
            return None
        y, mo, d = int(t[0:4]), int(t[5:7]), int(t[8:10])
        hh, mm, ss = int(t[11:13]), int(t[14:16]), int(t[17:19])
        yy = y - (1 if mo <= 2 else 0)
        era = (yy if yy >= 0 else yy - 399) // 400
        yoe = yy - era * 400
        doy = (153 * (mo + (-3 if mo > 2 else 9)) + 2) // 5 + d - 1
        doe = yoe * 365 + yoe // 4 - yoe // 100 + doy
        base = (era * 146097 + doe - 719468) * 86400 + hh * 3600 + mm * 60 + ss
        off = 8 * 3600
        tail = t[19:]
        if tail.startswith("+") or tail.startswith("-"):
            h2, m2 = int(tail[1:3]), int(tail[4:6])
            off = (h2 * 60 + m2) * 60
            if tail.startswith("-"):
                off = -off
        return base - off
    except Exception:
        return None


def _no_new_order_window(cfg=None):
    """Return (blocked, label) for the no-new-order window, in Beijing time."""
    c = cfg if cfg is not None else (_TICK.get("cfg") or {})
    spec = str(c.get("no_new_order_windows", "") or "").strip() or DEFAULT_NO_NEW_ORDER_WINDOWS
    return _no_new_order_window_at(spec, _now_cn_minutes())


def _no_new_order_window_at(spec, minutes):
    """Same half-open [start, end) judgment on an explicit minute-of-day (testable)."""
    cur = int(minutes)
    if cur < 0:
        return False, ""
    for s, e in _parse_windows(spec):
        if s <= cur < e:
            return True, "%02d:%02d-%02d:%02d" % (s // 60, s % 60, e // 60, e % 60)
    return False, ""


def _parse_windows(spec):
    """Parse 'HH:MM-HH:MM[,...]' into [(start_min, end_min)]; skip unparsable parts."""
    out = []
    for part in str(spec or "").split(","):
        part = part.strip()
        if not part or "-" not in part:
            continue
        left, _, right = part.partition("-")
        try:
            lh, lm = [int(x) for x in left.strip().split(":")[:2]]
            rh, rm = [int(x) for x in right.strip().split(":")[:2]]
        except Exception:
            continue
        out.append((lh * 60 + lm, rh * 60 + rm))
    return out


def _now_cn_minutes():
    """Beijing wall clock as minutes since midnight (the sandbox clock is not Beijing)."""
    hm = _now_cn_str("%H:%M")
    try:
        h, m = [int(x) for x in hm.split(":")[:2]]
        return h * 60 + m
    except Exception:
        return -1


def _no_cancel_window(cfg=None):
    """Return (blocked, label) for the no-cancel window, in Beijing time."""
    c = cfg if cfg is not None else (_TICK.get("cfg") or {})
    spec = str(c.get("no_cancel_windows", "") or "").strip() or DEFAULT_NO_CANCEL_WINDOWS
    return _no_cancel_window_at(spec, _now_cn_minutes())


def _no_cancel_window_at(spec, minutes):
    """Same judgment on an explicit minute-of-day (half-open [start, end)).

    Split out from _no_cancel_window so the window math is testable without a clock.
    """
    cur = int(minutes)
    if cur < 0:
        return False, ""
    for s, e in _parse_windows(spec):
        if s <= cur < e:
            return True, "%02d:%02d-%02d:%02d" % (s // 60, s % 60, e // 60, e % 60)
    return False, ""


# ===========================================================================
# CLOSE-RECON (2026-10-28) -- end-of-day snapshot from inside the bridge.
#
# Why: miniQMT is closed by the broker now (only the QMT bridge channel is left),
# and the bridge's last tick is ~15:00:03 -- so the closing-auction fills never
# reach the engine on the same day (600362: the order row said "cancelled", there
# were no fills and no position, and the buy list never showed the stock).
#
# Design (docs/PLAN_CANCEL_STATE_20261028.md 4.3):
#   1. init() registers a QMT timed callback at 15:01 ("1nDay"). The callback FIRST
#      probes whether the trade-detail tables are readable on the timer thread
#      (thread identity + row counts). The bridge's own history says gtdd is only
#      visible on the model MAIN thread; if the timer thread reads 0 rows the leg
#      is unusable and we must NOT feed an empty snapshot downstream (that would
#      trip the position-clearing guard and fake-cancel live orders).
#   2. Usable -> emit ONE close snapshot (orders + deals + positions + account)
#      tagged close_snapshot=true. Idempotent per day via the state file.
#   3. Unusable -> log the fallback: the next morning's first snapshot back-fills
#      positions, and the operator is told the 15:00-15:05 fills must be reconciled
#      from the broker statement.
#
# NOTE: this file must stay pure ASCII (it runs inside the QMT GBK sandbox).
# ===========================================================================
CLOSE_STATE_PATH = _p("bridge_close_state.json")
CLOSE_SNAPSHOT_AT = "15:01:00"
# FIX-20261029-CLOSERECON: earliest wall-clock time at which a handlebar tick may fire the
# close snapshot. Why 15:00:00 and not CLOSE_SNAPSHOT_AT (15:01:00): the bridge is driven by
# market-data calls only, and those stop with the closing auction -- 2026-10-29 the last
# report write was 15:00:06, so a 15:01 gate can never be reached by a tick. 15:00:00 is the
# first tick after the closing auction, and the ORDER/DEAL tables already carry the auction
# fills at that point (2026-10-28 the last tick was 15:00:03 with the auction deals in place).
# Residual risk: a deal that lands after our last tick is missed and rides the next-morning
# snapshot + broker-statement reconciliation, which is the documented fallback.
CLOSE_SNAPSHOT_TICK_FROM = "15:00:00"
# FIX-20261028-F03: throttle for same-day partial-snapshot retries (seconds).
CLOSE_RETRY_GAP_SEC = 60
# _MAIN_THREAD remembers the model main thread identity: gtdd rows are only visible there.
_MAIN_THREAD = {"ident": None, "name": ""}


def _mark_main_thread():
    """Remember the model main thread identity (gtdd is only readable there)."""
    try:
        import threading
        _MAIN_THREAD["ident"] = threading.get_ident()
        _MAIN_THREAD["name"] = str(getattr(threading.current_thread(), "name", "") or "")
    except Exception:
        pass


def _read_close_state():
    """Read the close-reconciliation state file (empty dict on any failure)."""
    import json
    try:
        raw = open(CLOSE_STATE_PATH, "rb").read()
        for enc in ("utf-8-sig", "utf-8", "gbk"):
            try:
                return json.loads(raw.decode(enc))
            except Exception:
                continue
    except Exception:
        pass
    return {}


def _write_close_state(state):
    """Persist the close-reconciliation state file atomically (tmp + replace)."""
    import json
    try:
        if not _dir_ready(CLOSE_STATE_PATH):
            return
        tmp = CLOSE_STATE_PATH + ".tmp"
        f = open(tmp, "wb")
        f.write(json.dumps(state, ensure_ascii=True).encode("ascii", errors="replace"))
        f.close()
        try:
            os.replace(tmp, CLOSE_STATE_PATH)
        except Exception:
            os.rename(tmp, CLOSE_STATE_PATH)
    except Exception as e:
        _trace("close state write fail: " + repr(e))


def close_snapshot_probe(ContextInfo):
    """QMT timed callback (15:01 daily): probe table visibility, snapshot if usable.

    QMT resolves the callback by NAME in the strategy's global namespace, so this
    function must keep its global, underscore-free name.
    """
    try:
        _xt()._ctx = ContextInfo
    except Exception:
        pass
    day = _now_cn_str("%Y-%m-%d")
    state = _read_close_state()
    if str(state.get("snapshot_day", "") or "") == day:
        _trace("close snapshot already done for %s, skip" % day)
        return
    try:
        import threading
        ident = threading.get_ident()
        tname = str(getattr(threading.current_thread(), "name", "") or "")
    except Exception:
        ident, tname = -1, ""
    same_thread = (ident != -1 and ident == _MAIN_THREAD.get("ident"))
    counts = {}
    try:
        adapter = _xt()
        for table in ("ORDER", "DEAL", "POSITION"):
            try:
                counts[table] = len(adapter._gtdd(table))
            except Exception:
                counts[table] = -1
    except Exception as e:
        _trace("close probe table read fail: " + repr(e))
        counts = {}
    # Usable when we are on the main thread (tables readable there) OR when the timer
    # thread could read at least one row (the embed exposes them anyway).
    usable = bool(same_thread) or any(v > 0 for v in counts.values())
    _trace("CLOSE_PROBE day=%s thread=%s main_thread=%s n_orders=%s n_deals=%s n_pos=%s usable=%s"
           % (day, tname, _MAIN_THREAD.get("name", ""), counts.get("ORDER"), counts.get("DEAL"),
              counts.get("POSITION"), usable))
    # Non-trading day guard: the bridge only ticks on market days, so "no tick today" means
    # "no trading today" -- there is nothing to reconcile and nothing to warn about.
    # Without this guard a weekend probe (timer thread, empty tables) would register a
    # pending reconciliation and cry wolf on Monday morning.
    last_tick_day = str(_TICK.get("last_tick_day", "") or "")
    if last_tick_day and last_tick_day != day:
        _trace("CLOSE_PROBE_SKIP day=%s (no bridge tick on that day; not a trading day)" % day)
        return
    if not usable:
        # Unusable leg: never feed an empty snapshot downstream. Fall back to the next
        # morning's first snapshot and tell the operator the closing fills need the
        # broker statement (fills cannot be invented).
        state["probe_day"] = day
        state["probe_usable"] = False
        state["pending_recon_day"] = day
        _write_close_state(state)
        _trace("CLOSE_RECON_FALLBACK day=%s probe unusable (the timer thread cannot read "
               "the trade-detail tables); positions will be back-filled by the next-morning "
               "snapshot, but the 15:00-15:05 fills must be reconciled from the broker "
               "statement" % day)
        return
    _close_snapshot(day)


def _close_snapshot(day):
    """Emit ONE end-of-day snapshot (orders + deals + positions + account).

    FIX-20261028-F03 (2026-10-29) "partial failure still marked done".
    The old implementation wrapped each of the four tables in its own try/except that only
    left a _trace line, then UNCONDITIONALLY wrote snapshot_day and logged "done". Result:
    if the trades table read failed at 15:01 (busy counter / settlement switch), the closing
    fill gap was masked as success, the day was never retried, and the morning alert (which
    only looks at pending_recon_day) never fired -- the repo's core theme
    "degrade-and-report-success" recurring once more.

    New contract:
      * any failed table read => collect into failed_tables, do NOT write snapshot_day,
        set pending_recon_day / failed_tables instead;
      * a later handlebar tick re-enters via _close_recon_retry_if_pending() -- the only
        idempotency gate is "snapshot_day already equals today";
      * no hard-coded retry time (the earlier draft's "15:20" had no basis and was dropped).
    ASCII-only: this file is loaded by the QMT editor under GBK.
    """
    try:
        adapter = _xt()
        failed_tables = []
        try:
            orows, osynced = adapter.query_orders()
            _report({"type": "orders_snapshot", "orders": orows,
                     "synced": bool(osynced), "data_ts": _now_cn_str(),
                     "close_snapshot": True})
        except Exception as e:
            failed_tables.append("orders")
            _trace("close snapshot orders error: " + repr(e))
        try:
            for trow in adapter.query_trades():
                _report({"type": "trade", "close_snapshot": True, **trow})
        except Exception as e:
            failed_tables.append("trades")
            _trace("close snapshot trades error: " + repr(e))
        try:
            poss = adapter.query_positions()
            # Same convention as the periodic leg: an empty read is published with
            # synced=false (the counter session may simply be down) -- never as "flat book".
            _report({"type": "positions", "positions": poss,
                     "synced": bool(poss), "data_ts": _now_cn_str(),
                     "close_snapshot": True})
        except Exception as e:
            failed_tables.append("positions")
            _trace("close snapshot positions error: " + repr(e))
        try:
            asset = adapter.query_asset()
            if asset:
                _report({"type": "account", "asset": asset, "synced": True,
                         "data_ts": _now_cn_str(), "close_snapshot": True})
        except Exception as e:
            failed_tables.append("account")
            _trace("close snapshot asset error: " + repr(e))

        state = _read_close_state()
        if failed_tables:
            # PARTIAL: never mark the day done (that would kill retry AND the morning alert).
            state["pending_recon_day"] = day
            state["failed_tables"] = failed_tables
            state["partial_at"] = _now_cn_str()
            _write_close_state(state)
            _trace("CLOSE_SNAPSHOT_PARTIAL day=%s tables=%s (not marked done; retry on later "
                   "tick, morning alert will see the gap)" % (day, ",".join(failed_tables)))
            return
        state["snapshot_day"] = day
        state["snapshot_at"] = _now_cn_str()
        state["probe_usable"] = True
        # Clear the gap markers only on a fully successful pass.
        state.pop("failed_tables", None)
        state.pop("pending_recon_day", None)
        state.pop("partial_at", None)
        _write_close_state(state)
        _trace("CLOSE_SNAPSHOT day=%s at=%s done" % (day, state.get("snapshot_at", "")))
    except Exception as e:
        _trace("close snapshot fatal: " + repr(e))


def _close_recon_retry_if_pending(ContextInfo):
    """FIX-20261028-F03 same-day retry for a PARTIAL close snapshot.

    Called on every handlebar tick. Only re-knocks the 15:01 probe's door when:
      * Beijing wall clock is at/after the close-snapshot time (CLOSE_SNAPSHOT_AT);
      * today is NOT already marked done (the probe itself also guards this);
      * today is still flagged pending (partial failure), NOT the "probe unusable" case
        (that one is resolved by the next-morning snapshot, never retried here);
      * at least CLOSE_RETRY_GAP_SEC seconds passed since the last retry (throttle: a
        handlebar can fire every bar; without it a broken table would spam _trace).
    ASCII-only.
    """
    try:
        now_hm = _now_cn_str("%H:%M:%S")
        if now_hm < str(CLOSE_SNAPSHOT_TICK_FROM):
            return
        day = _now_cn_str("%Y-%m-%d")
        state = _read_close_state()
        if str(state.get("snapshot_day", "") or "") == day:
            return
        if str(state.get("pending_recon_day", "") or "") != day:
            return
        if not state.get("failed_tables"):
            return
        last = str(state.get("retry_at", "") or "")
        if last:
            try:
                lt = time.mktime(time.strptime(last, "%Y-%m-%dT%H:%M:%S+08:00"))
                if time.time() + 8 * 3600 - lt < CLOSE_RETRY_GAP_SEC:
                    return
            except Exception:
                pass
        state["retry_at"] = _now_cn_str()
        _write_close_state(state)
        close_snapshot_probe(ContextInfo)
    except Exception as e:
        _trace("close snapshot retry error: " + repr(e))


def _close_recon_due(ContextInfo):
    """Tick-driven stand-in for the 15:01 timed callback (2026-10-29 outage fix).

    Incident: the 10-28 build registered a daily QMT timer callback for the close probe
    inside init(). From the first client restart that loaded it (2026-10-29 08:45) QMT never
    dispatched a single handlebar to this strategy -- the bridge stayed silent all day
    (`cfg loaded`, the once-per-process first-tick marker, had ZERO hits after 10-28 while
    the model engine kept computing bars every minute). Rolling the timer registration out
    of init() is the cheapest way to rule it out and it is also strictly more robust: the
    bridge already lives on handlebar ticks, so a wall-clock gate inside the tick needs no
    QMT timer at all.

    Fires at most once per day: `close_snapshot_probe` itself skips when snapshot_day is
    already today, and probe_day guards the "probe unusable" verdict from being re-run on
    every tick (that case is retried by _close_recon_retry_if_pending's own pending path and
    back-filled by the next-morning snapshot).

    ASCII-only.
    """
    try:
        if _now_cn_str("%H:%M:%S") < str(CLOSE_SNAPSHOT_TICK_FROM):
            return
        day = _now_cn_str("%Y-%m-%d")
        state = _read_close_state()
        if str(state.get("snapshot_day", "") or "") == day:
            return
        if str(state.get("probe_day", "") or "") == day:
            return
        _trace("close snapshot due at %s (tick-driven, no run_time)" % _now_cn_str("%H:%M:%S"))
        close_snapshot_probe(ContextInfo)
    except Exception as e:
        _trace("close snapshot due error: " + repr(e))


def _close_recon_morning_alert():
    """Once per morning: say that a close reconciliation is still missing.

    Tied to the known-unusable probe (pending_recon_day) instead of calendar
    arithmetic -- the bridge has no trading calendar, so "yesterday" would be a guess.
    """
    day = _now_cn_str("%Y-%m-%d")
    state = _read_close_state()
    pending = str(state.get("pending_recon_day", "") or "")
    if not pending or pending >= day:
        return
    if str(state.get("alert_day", "") or "") == day:
        return
    state["alert_day"] = day
    _write_close_state(state)
    _trace("CLOSE_RECON_MISSING day=%s last_close_snapshot_day=%s -- the closing-auction "
           "fills of %s are not in the engine; reconcile them from the broker statement "
           "(the next-morning snapshot only back-fills positions)" % (day, pending, pending))


_QCAP_DONE = False


def probe_quote_capability(ContextInfo):
    """R3 step-1 (2026-11-02): capability probe for the in-process market-data surface.

    Why this exists: the broker L1 quote feed (rules.runtime.qmt_feed_*) reads ticks through
    xtdata running in the *gateway* process, and on this machine there is no quote service to
    connect to (xtconn.scan_available_server_addr() returns [], 127.0.0.1:58610 is closed, and
    the broker disabled XtMiniQmt on 2026-09-23). XtItClient's own port 58600 accepts the
    xtquant handshake but has no getFullTick handler (ErrorID 200005). So the only remaining
    place that can still see broker quotes is *inside* the client, i.e. here.

    This function only proves that. It is log-only: no orders, no state change, no report, and
    nothing downstream reads its output. It runs at most once per process, and every call shape
    is individually guarded, because a strategy that throws on load costs us the trading link.

    Kept pure ASCII on purpose: the file header says `#encoding:gbk` and the deployed copy is
    byte-for-byte ASCII. A single CJK byte can make the client's GBK decode fail and take the
    whole strategy down -- that is an outage, not a style preference.

    English: proves whether the model-strategy ContextInfo can reach quote data at all, which is
    the make-or-break premise of the bridge-fed quote leg. Read-only, once per process.
    """
    global _QCAP_DONE
    if _QCAP_DONE:
        return
    _QCAP_DONE = True
    try:
        names = sorted([a for a in dir(ContextInfo) if any(
            k in a.lower() for k in ("tick", "market", "quote", "full_tick"))])
        _trace("qcap surface=%s" % (",".join(names)[:400] if names else "NONE"))
    except Exception as e:
        _trace("qcap surface fail: " + repr(e)[:160])
        return
    codes = ["600588.SH", "001258.SZ", "600000.SH", "600519.SH"]
    for api in ("get_full_tick", "get_last_tick", "get_market_data_ex", "get_market_data"):
        if api not in names:
            _trace("qcap api=%s result=ABSENT" % api)
            continue
        try:
            fn = getattr(ContextInfo, api)
        except Exception as e:
            _trace("qcap api=%s result=BIND_FAIL err=%s" % (api, repr(e)[:140]))
            continue
        res = None
        try:
            try:
                res = fn(codes)
            except TypeError:
                # The *_ex family needs a field/period signature; try the documented shape last,
                # so a wrong-arity guess never hides the fact that the API itself is callable.
                res = fn([], codes, period="1m", count=1)
        except Exception as e:
            _trace("qcap api=%s result=CALL_FAIL err=%s" % (api, repr(e)[:160]))
            continue
        try:
            if isinstance(res, dict):
                keys = list(res.keys())[:6]
                one = res[keys[0]] if keys else None
                _trace("qcap api=%s result=OK n=%d keys=%s sample_keys=%s" % (
                    api, len(res), ",".join(str(k) for k in keys),
                    ",".join(sorted([str(x) for x in (one.keys() if hasattr(one, "keys") else [])]))[:260]))
                if hasattr(one, "get"):
                    lp = one.get("lastPrice")
                    vol = one.get("volume")
                    amt = one.get("amount")
                    tt = one.get("time")
                    try:
                        ratio = (float(amt) / (float(lp) * float(vol))) if (lp and vol and amt) else -1
                        # vol_ratio ~1 means volume is in shares, ~100 means it is in lots. This is
                        # the reading qmt_feed_volume_to_shares is supposed to be pinned with; a
                        # wrong unit here silently skews VWAP by 100x, so it is printed, not guessed.
                        _trace("qcap api=%s price=%s vol=%s amount=%s tick_time=%s vol_ratio=%.4f" % (
                            api, lp, vol, amt, tt, ratio))
                    except Exception as e:
                        _trace("qcap api=%s ratio fail: %s" % (api, repr(e)[:120]))
            else:
                _trace("qcap api=%s result=OK type=%s" % (api, type(res).__name__))
        except Exception as e:
            _trace("qcap api=%s result=OK but shape unread: %s" % (api, repr(e)[:140]))


# ---- R3 step-2 (2026-11-03): full data-plane capability probe ----------------
# Why this exists: the Dongguan notice dated 2026-11-03 closes ALL strategy-side local file IO
# and any network from 2026-11-05, so after that date the only data the in-client strategy can
# reach is whatever ContextInfo itself exposes. Whether our factor set survives inside that
# boundary is decided by the function inventory below -- and we have never actually dumped it:
# the 11-02 probe filtered dir() on the tick/market/quote keywords only, so sector membership,
# instrument detail (limit prices), financials, dividends and the trading calendar were never
# printed at all. "the factors are too few" is an untested premise until this returns.
#
# It is log-only evidence. Read-only calls only, each individually guarded: no order call, no
# subscribe, and nothing that can block (a download_history_data inside handlebar is how the
# trading leg loses its tick -- the 10-29 outage). Blocked-capable APIs are name-checked only.
# Pure ASCII again on purpose: one CJK byte and the GBK sandbox tears the whole strategy down.
_CAP_DONE = False
_CAP_RERUN_DONE = False
_CAP_WINDOW = ("09:31:00", "09:34:00")
_CAP_CODES = ["600588.SH", "001258.SZ", "600000.SH", "000001.SH"]
# A-share universe sector names, escaped so this source stays byte-ASCII while the call gets
# the real Chinese string the terminal expects.
_CAP_SECTORS = [u"\u6caa\u6df1A\u80a1", u"\u4e0a\u8bc1A\u80a1", u"\u6df1\u8bc1A\u80a1"]
_CAP_NAMECHECK = [
    "download_history_data", "refresh_data", "subscribe_quote", "subscribe_whole_quote",
    "unsubscribe_quote", "get_tick_timetag", "get_bar_timetag", "get_trading_dates",
    "get_stock_list_in_sector", "get_sector_list", "get_sector_type", "get_index_weight",
    "get_instrument_detail", "get_financial_data", "get_divid_factors", "get_market_data_ex",
    "get_market_data", "get_full_tick", "passorder", "cancel", "get_trade_detail_data",
]


def _cap_shape(tag, obj):
    """Log one ASCII-safe summary of a probe result: kind, size, first keys."""
    try:
        import json
        if isinstance(obj, dict):
            keys = sorted([str(k) for k in obj.keys()])[:40]
            _trace("cap %s kind=dict n=%d keys=%s" % (
                tag, len(obj), ",".join(keys)[:600]))
            one = obj[list(obj.keys())[0]] if obj else None
            if isinstance(one, dict):
                _trace("cap %s entry_keys=%s" % (
                    tag, ",".join(sorted([str(k) for k in one.keys()]))[:400]))
            return True
        if isinstance(obj, (list, tuple)):
            _trace("cap %s kind=list n=%d head=%s" % (
                tag, len(obj), json.dumps(list(obj[:3]), ensure_ascii=True, default=str)[:400]))
            return True
        _trace("cap %s kind=%s val=%s" % (
            tag, type(obj).__name__,
            json.dumps(obj, ensure_ascii=True, default=str)[:200]))
        return True
    except Exception as e:
        _trace("cap %s shape fail: %s" % (tag, repr(e)[:120]))
        return False


def _cap_call(ContextInfo, api, shapes):
    """Drive one API through a small ladder of argument shapes; log the first that answers.

    A single-shape probe cannot tell "this API does not exist" apart from "we guessed the
    signature wrong", and only one of those two is fixable -- the 11-02 reading on
    get_market_data_ex came back n=0 and we still do not know which case it was. So: try,
    on TypeError move to the next shape, on any other error record it and keep going, and
    never let the exception leave this function.
    """
    fn = getattr(ContextInfo, api, None)
    if fn is None:
        _trace("cap api=%s ABSENT" % api)
        return False
    last = ""
    for label, args, kwargs in shapes:
        try:
            res = fn(*args, **kwargs)
        except TypeError as e:
            last = "TypeError " + repr(e)[:110]
            continue
        except Exception as e:
            last = repr(e)[:120]
            _trace("cap api=%s shape=%s CALL_FAIL err=%s" % (api, label, last))
            continue
        _trace("cap api=%s shape=%s OK" % (api, label))
        return _cap_shape(api + "/" + label, res)
    _trace("cap api=%s PRESENT no_shape_worked last=%s" % (api, last))
    return False


def _cap_dump_names(ContextInfo):
    """Print the full dir(ContextInfo) in chunks -- the inventory IS the deliverable."""
    names = sorted([a for a in dir(ContextInfo) if not str(a).startswith("__")])
    _trace("csurf total=%d" % len(names))
    buf, part = "", 0
    for nm in names:
        if len(buf) + len(nm) + 1 > 900:
            part += 1
            _trace("csurf part%d=%s" % (part, buf))
            buf = ""
            if part >= 40:
                # Truncation must announce itself: a quietly short print would be read as
                # "the terminal has no such API", and this list exists precisely to tell
                # "absent" apart from "never looked".
                _trace("csurf TRUNCATED at 40 parts rest_unverified=1")
                return names
        buf += nm + ","
    if buf:
        _trace("csurf part%d=%s" % (part + 1, buf))
    return names


def probe_capability_surface(ContextInfo, force=False):
    """Once per process: dump the callable surface, then read-only-probe the data plane we need.

    What each group answers, in the order that matters for the migration decision:
      1. universe/membership -- can the strategy enumerate the market and its sectors
         (this is what breadth, limit-up pools and sector RPS would have to be recomputed from);
      2. instrument detail -- does it hand back the day's limit prices (if yes, the limit-up
         pool is computable in-sandbox; if no, regime loses one of its votes);
      3. history bars with adjustment -- MA/MACD/volume families depend on it;
      4. financials and dividends -- the valuation and adjustment-accurate back-data;
      5. calendar -- whether trading-day logic survives without an external calendar.
    """
    global _CAP_DONE
    if _CAP_DONE and not force:
        return
    _CAP_DONE = True
    try:
        names = _cap_dump_names(ContextInfo)
    except Exception as e:
        _trace("csurf dump fail: " + repr(e)[:150])
        return
    have = set(names)
    for nm in _CAP_NAMECHECK:
        if nm not in have:
            _trace("cap name=%s ABSENT" % nm)
    sec = _CAP_SECTORS[0] if _CAP_SECTORS else "A"
    _cap_call(ContextInfo, "get_stock_list_in_sector", [
        ("sector", (sec,), {}),
        ("sector_type", (sec, "stock"), {}),
    ])
    _cap_call(ContextInfo, "get_sector_list", [("noarg", (), {})])
    _cap_call(ContextInfo, "get_sector_type", [("noarg", (), {})])
    _cap_call(ContextInfo, "get_index_weight", [("code", ("000300.SH",), {})])
    # The decisive one for limit-up logic: field names are logged verbatim, and if
    # UpStopPrice/DownStopPrice show up there, the whole limit-up pool / consecutive-board
    # height / failed-board-rate set becomes
    # recomputable from tick snapshots instead of needing the EastMoney pool.
    _cap_call(ContextInfo, "get_instrument_detail", [("code", ("600588.SH",), {})])
    _cap_call(ContextInfo, "get_trading_dates", [("range", ("20260101", "20261103"), {})])
    _cap_call(ContextInfo, "get_financial_data", [
        ("tbl", (["600588.SH"], "Balance", "20260101", "20261103"), {}),
        ("list", (["600588.SH"], ["Balance"], "20260101", "20261103"), {}),
    ])
    _cap_call(ContextInfo, "get_divid_factors", [("code", ("600588.SH",), {})])
    _cap_call(ContextInfo, "get_market_data_ex", [
        ("empty_first", ([], _CAP_CODES, "1d", "", "", 10, "front"), {}),
        ("kwargs", (_CAP_CODES,), {"period": "1d", "count": 10, "dividend": "front"}),
        ("named", (), {"fieldList": [], "stockList": _CAP_CODES, "period": "1d", "count": 10}),
    ])
    _cap_call(ContextInfo, "get_market_data", [
        ("named", (), {"stockList": _CAP_CODES, "period": "1d", "count": 10,
                       "dividend_type": "front"}),
        ("positional", ([], _CAP_CODES, "1d", "", "", 10), {}),
    ])
    _cap_call(ContextInfo, "get_full_tick", [("codes", (_CAP_CODES,), {})])


def probe_capability_rerun(ContextInfo, now_hhmmss=None):
    """Allow exactly one in-session rerun: existence is provable any time, but *shapes* --
    non-zero volume, live limit prices, filled bars -- only exist while the market is open.
    The 11-03 reading was taken at 08:54 (pre-open) and could not answer the unit question for
    exactly this reason, so the rerun window is the whole point of this function.
    """
    global _CAP_RERUN_DONE
    if _CAP_RERUN_DONE:
        return False
    try:
        hhmmss = now_hhmmss or _now_cn_str("%H:%M:%S")
    except Exception:
        return False
    if not (_CAP_WINDOW[0] <= hhmmss < _CAP_WINDOW[1]):
        return False
    _CAP_RERUN_DONE = True
    _trace("csurf rerun at %s" % hhmmss)
    try:
        probe_capability_surface(ContextInfo, force=True)
    except Exception as e:
        _trace("csurf rerun fail: " + repr(e)[:150])
    return True


def init(ContextInfo):
    """QMT strategy init: inject ContextInfo into the probe and probe the session."""
    _trace("init called (handlebar-tick mode)")
    _mark_main_thread()
    try:
        _xt()._ctx = ContextInfo
    except Exception as e:
        _trace("ctx inject fail: " + repr(e))
    try:
        _xt().probe_embed()
    except Exception as e:
        _trace("probe error: " + repr(e))
    # R3 step-1: prove the in-process quote surface before we build a bridge-fed quote leg.
    try:
        probe_quote_capability(ContextInfo)
    except Exception as e:
        _trace("qcap error: " + repr(e)[:160])
    # R3 step-2 (2026-11-03): dump the whole callable surface once -- the migration decision
    # depends on APIs we have never even listed (sectors, instrument detail, financials).
    try:
        probe_capability_surface(ContextInfo)
    except Exception as e:
        _trace("csurf error: " + repr(e)[:160])
    # BAN_IO: last of the init probes -- it writes our own two files and says which one refused.
    try:
        probe_strategy_io()
    except Exception as e:
        _trace("banio error: " + repr(e)[:160])
    # CLOSE-RECON (2026-10-28, retimed 2026-10-29): the 15:01 probe is fired from
    # _close_recon_due() inside handlebar, NOT from a QMT timer callback. The timed
    # registration is what the 10-29 outage was traced to (no handlebar dispatch at all
    # on any day that loaded it), and a tick-driven gate needs no QMT timer in the first
    # place. The trace line stays in the init block so operators still see one line here.
    _trace("close snapshot trigger=handlebar-tick at %s (run_time retired)" % CLOSE_SNAPSHOT_AT)


def handlebar(ContextInfo):
    """QMT per-bar entry point: re-bind ContextInfo and run one bridge tick."""
    try:
        _xt()._ctx = ContextInfo
        _mark_main_thread()
    except Exception:
        pass
    # BAN_IO backstop: if init() never got to run the probe (a reload path that skips init on
    # some builds), the first bar does it. Cheap and one-shot -- probe_strategy_io returns at once
    # once IO_SELF_CHECK["done"] is set, so this costs nothing per tick afterwards.
    try:
        if not IO_SELF_CHECK["done"]:
            probe_strategy_io()
    except Exception:
        pass
    try:
        _close_recon_morning_alert()
    except Exception:
        pass
    # FIX-20261028-F03: retry a PARTIAL close snapshot on a later tick (idempotent inside).
    try:
        _close_recon_retry_if_pending(ContextInfo)
    except Exception:
        pass
    try:
        _bridge_tick()
    except Exception as e:
        _trace("tick fatal: " + repr(e))
    # FIX-20261029-CLOSERECON: the 15:01 snapshot now rides the tick clock (after _bridge_tick
    # so _TICK["last_tick_day"] is already today when the probe checks the trading-day guard).
    try:
        _close_recon_due(ContextInfo)
    except Exception:
        pass
    # Capability rerun sits LAST on the tick: a read-only data probe must never take time ahead
    # of order/fill reporting in the same handlebar (the trading leg keeps priority, and the
    # probe fires at most once per process inside a three-second window).
    try:
        probe_capability_rerun(ContextInfo)
    except Exception:
        pass
