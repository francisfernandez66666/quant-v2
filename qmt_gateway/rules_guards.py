"""rules_guards.py -- shared pure guards for the five pattern tactics (2026-12-16).

Mirror of internal/strategies/patternlib/{bars,guards,rank}.go. Pure ASCII, pure
judgement, no IO, no clock. Units: every gain/drawdown threshold in a cfg dict is a
RATIO (0.03 = 3%); callers holding a percentage-point param divide by 100 first.

This module registers no signal kinds on purpose: RULES = {} keeps the
ported-module gate honest (it is a shared helper, not a tactic).
"""
RULES = {}
GUARDS_PARAM_KEYS = []


def _pg_f(bar, key, default=0.0):
    """Read a numeric field from a bar dict; None/absent/non-number -> default."""
    if not isinstance(bar, dict):
        return default
    v = bar.get(key)
    if v is None or isinstance(v, bool):
        return default
    try:
        return float(v)
    except (TypeError, ValueError):
        return default


def pg_complete_bars(bars, live_incomplete):
    """Drop the last bar when it is today's unfinished bar (mirror CompleteBars)."""
    if not bars:
        return []
    if live_incomplete and len(bars) > 0:
        return list(bars[:-1])
    return list(bars)


def pg_last_closed(bars, live_incomplete):
    """Return the last closed bar or None (mirror LastClosed)."""
    closed = pg_complete_bars(bars, live_incomplete)
    if not closed:
        return None
    return closed[-1]


def pg_pct_gain(start, end):
    """(end-start)/start or 0 when start is unusable."""
    if not start or start <= 0:
        return 0.0
    return (end - start) / start


def pg_moving_avg(bars, period):
    """Close average of the last period bars; short window falls back to last close."""
    n = len(bars) if bars else 0
    if n == 0 or period <= 0:
        return 0.0
    if n < period:
        return _pg_f(bars[-1], "close")
    s = 0.0
    for i in range(n - period, n):
        s += _pg_f(bars[i], "close")
    return s / float(period)


def pg_atr(bars, period):
    """Simple average true range over the last period bars (mirror Go ATR)."""
    n = len(bars) if bars else 0
    if n == 0 or period <= 0:
        return 0.0
    start = n - period
    if start < 1:
        start = 1
    if start >= n:
        return 0.0
    s = 0.0
    cnt = 0
    for i in range(start, n):
        high = _pg_f(bars[i], "high")
        low = _pg_f(bars[i], "low")
        prev_close = _pg_f(bars[i - 1], "close")
        tr = max(high - low, abs(high - prev_close), abs(low - prev_close))
        if tr > 0 or high > 0 or low > 0:
            s += tr
            cnt += 1
    if cnt == 0:
        return 0.0
    return s / float(cnt)


def pg_gain20(bars):
    """Return (ratio, ok): 20-day close gain; short history uses first available bar."""
    n = len(bars) if bars else 0
    if n < 2:
        return 0.0, False
    base_idx = n - 21
    if base_idx < 0:
        base_idx = 0
    base = _pg_f(bars[base_idx], "close")
    if base <= 0:
        return 0.0, False
    return (_pg_f(bars[-1], "close") - base) / base, True


def pg_consecutive_boards(bars, limit_up_pct):
    """Count consecutive limit-up closes at the tail (tolerance 0.2 pct points)."""
    if not limit_up_pct or limit_up_pct <= 0 or len(bars) < 2:
        return 0
    threshold = (limit_up_pct - 0.2) / 100.0
    count = 0
    for i in range(len(bars) - 1, 0, -1):
        prev = _pg_f(bars[i - 1], "close")
        if prev <= 0:
            break
        if _pg_f(bars[i], "close") / prev - 1.0 >= threshold:
            count += 1
        else:
            break
    return count


def pg_overheated(bars, si, cfg, limit_up_pct=0.0):
    """Overheat gate: 20d gain cap / consecutive boards cap / MA20 ATR multiple."""
    if not bars:
        return False, ""
    cfg = cfg or {}
    max_gain = float(cfg.get("overheat_max_gain_pct") or 0.0)
    if max_gain > 0:
        gain, ok = pg_gain20(bars)
        if ok and gain > max_gain:
            return True, "overheat_block:20d_gain=%.1f%%>%.1f%%" % (gain * 100, max_gain * 100)
    max_boards = int(cfg.get("max_consecutive_boards") or 0)
    if max_boards > 0:
        boards = pg_consecutive_boards(bars, limit_up_pct)
        if boards > max_boards:
            return True, "overheat_block:boards=%d>%d" % (boards, max_boards)
    atr_mult = float(cfg.get("overheat_atr_mult") or 0.0)
    if atr_mult > 0:
        ma20 = pg_moving_avg(bars, 20)
        atr = pg_atr(bars, 14)
        if ma20 > 0 and atr > 0:
            dist = (_pg_f(bars[-1], "close") - ma20) / atr
            if dist > atr_mult:
                return True, "overheat_block:ma20_atr=%.1f>%.1f" % (dist, atr_mult)
    return False, ""


def pg_chase_too_far(signal_price, cur_price, cfg):
    """Chase gate: current price more than chase_max_gap_pct above signal price."""
    max_gap = float((cfg or {}).get("chase_max_gap_pct") or 0.0)
    if max_gap <= 0 or not signal_price or signal_price <= 0 or not cur_price or cur_price <= 0:
        return False, ""
    gap = (cur_price - signal_price) / signal_price
    if gap > max_gap:
        return True, "chase_block:gap=%.1f%%>%.1f%%" % (gap * 100, max_gap * 100)
    return False, ""


def pg_liquidity_too_thin(amount, cfg):
    """Liquidity gate: day turnover below min_amount."""
    min_amount = float((cfg or {}).get("min_amount") or 0.0)
    if min_amount <= 0:
        return False, ""
    if amount is None:
        return False, ""
    if float(amount) < min_amount:
        return True, "liquidity_block:amount=%.0f<%.0f" % (float(amount), min_amount)
    return False, ""


def pg_fail_exit(entry, bars, cfg, now_days=0.0):
    """Failure exit: drawdown from stage high and/or time stop (entry_at empty skips time)."""
    cfg = cfg or {}
    dd_pct = float(cfg.get("fail_exit_drawdown_pct") or 0.0)
    highest = float((entry or {}).get("highest_price") or 0.0)
    if dd_pct > 0 and highest > 0:
        cur = highest
        if bars:
            c = _pg_f(bars[-1], "close")
            if c > 0:
                cur = c
        dd = (highest - cur) / highest
        if dd >= dd_pct:
            return "fail_exit:drawdown=%.1f%%>=%.1f%%" % (dd * 100, dd_pct * 100)
    days = int(cfg.get("fail_exit_days") or 0)
    entry_at = str((entry or {}).get("entry_at") or "")
    if days > 0 and entry_at and now_days >= days:
        return "fail_exit:days=%d>=%d" % (int(now_days), days)
    return None


def pg_clamp01(v):
    """Clamp to [0, 1]."""
    if v < 0:
        return 0.0
    if v > 1:
        return 1.0
    return v


def pg_overheat_penalty(gain20, warn, cap):
    """Linear overheat penalty from warn to cap; 0 when either is off."""
    if not warn or warn <= 0 or not cap or cap <= warn:
        return 0.0
    return pg_clamp01((gain20 - warn) / (cap - warn))


def pg_cross_sectional_rank(scores):
    """Upper-rank percentile in [0,1]: (count(x <= v) - 1) / (n - 1); n=1 -> 1.0."""
    n = len(scores) if scores else 0
    if n == 0:
        return []
    if n == 1:
        return [1.0]
    srt = sorted(scores)
    out = []
    for v in scores:
        le = 0
        for x in srt:
            if x <= v:
                le += 1
            else:
                break
        out.append(float(le - 1) / float(n - 1))
    return out
