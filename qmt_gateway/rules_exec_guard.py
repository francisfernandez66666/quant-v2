# rules_exec_guard.py -- pure decision helpers for idle_exit / vwap_fill / signal_heat.
# 2026-12-31 [481 / 482 / 483]. Pure ASCII, no I/O, no QMT / file / network
# imports, no signal emission: RULES is deliberately empty so the sandbox builder
# inlines this file as a no-signal pure-helper module.
#
# All trading thresholds come from params (Go carrier_knobs.go single source of
# truth). Every missing / non-finite / contradictory input fails closed.

import math

RULES = {}


def _eg_num(v):
    """Return float(v) only when finite; otherwise None."""
    try:
        f = float(v)
    except (TypeError, ValueError):
        return None
    return f if math.isfinite(f) else None


def _eg_pos(v):
    f = _eg_num(v)
    return f if (f is not None and f > 0.0) else None


def idle_exit_short_code(stage, attempt, symbol):
    """Build IX<stage><attempt:2d><symbol6>; None when stage/attempt invalid."""
    try:
        s = int(stage)
        a = int(attempt)
    except (TypeError, ValueError):
        return None
    code = str(symbol or "").split(".")[0]
    if s not in (1, 2) or a < 0 or a > 99 or len(code) != 6 or any(ch < "0" or ch > "9" for ch in code):
        return None
    return "IX%d%02d%s" % (s, a, code)


def parse_idle_exit_short(short):
    """Parse IX<stage><attempt:2d><symbol6> -> (stage, attempt, code6)."""
    txt = str(short or "")
    if not txt.startswith("IX") or len(txt) != 11:
        return None
    body = txt[2:]
    if any(ch < "0" or ch > "9" for ch in body):
        return None
    stage = int(body[0])
    attempt = int(body[1:3])
    code = body[3:]
    if stage not in (1, 2) or attempt > 99 or len(code) != 6:
        return None
    return stage, attempt, code


def _dated_amp_ok(bars_closed, lookback, max_amp_pct):
    """Validate consecutive dated closed bars (lookback+1 rows) and amplitudes."""
    try:
        n = int(lookback)
    except (TypeError, ValueError):
        return False
    if n <= 0 or not isinstance(bars_closed, (list, tuple)):
        return False
    if len(bars_closed) < n + 1:
        return False
    tail = list(bars_closed)[-(n + 1):]
    dates = []
    rows = []
    for row in tail:
        if isinstance(row, dict):
            d = row.get("date") or row.get("day") or row.get("trade_date")
            hi, lo, cl = row.get("high"), row.get("low"), row.get("close")
        elif isinstance(row, (list, tuple)) and len(row) >= 5:
            d, hi, lo, cl = row[0], row[1], row[2], row[3]
        else:
            return False
        try:
            day = int(str(d).replace("-", "")[:8])
        except (TypeError, ValueError):
            return False
        hi, lo, cl = _eg_pos(hi), _eg_pos(lo), _eg_pos(cl)
        if hi is None or lo is None or cl is None or hi < lo:
            return False
        dates.append(day)
        rows.append((hi, lo, cl))
    # Dates must be strictly increasing integer YYYYMMDD (trading calendar
    # continuity itself is checked by the cloud-baked calendar metadata).
    for i in range(1, len(dates)):
        if dates[i] <= dates[i - 1]:
            return False
    for i in range(1, n + 1):
        prev_close = rows[i - 1][2]
        amp = (rows[i][0] - rows[i][1]) / prev_close * 100.0
        if not math.isfinite(amp) or amp > float(max_amp_pct):
            return False
    return True


def idle_exit_eval(params, ctx, state, now_ts):
    """Pure staged low-volatility exit decision.

    Returns (action, price, reason, state_patch) where action is one of
    'abstain' / 'arm' / 'stage1' / 'stage2'. No I/O, never raises.
    """
    cfg = params.get("idle_exit_cfg") or {}
    if cfg.get("enabled") is not True:
        return "abstain", None, "disabled", {}
    if ctx.get("tp_manual"):
        return "abstain", None, "tp_manual", {}
    if cfg.get("respect_manual_hold_only") is True:
        if ctx.get("tp_manual_lock_known") is not True:
            return "abstain", None, "manual_lock_unknown", {}
        if ctx.get("tp_manual_lock"):
            return "abstain", None, "manual_lock", {}
    if ctx.get("idle_calendar_complete") is not True:
        return "abstain", None, "calendar_unknown", {}
    sessions = _eg_num(ctx.get("idle_hold_sessions"))
    min_hold = _eg_num(cfg.get("min_hold_days"))
    if sessions is None or min_hold is None or sessions < min_hold:
        return "abstain", None, "hold_days_short", {}
    if ctx.get("_idle_effective_clear") is not True:
        return "abstain", None, "effective_intent_unknown", {}
    can_use = _eg_pos(ctx.get("can_use_qty"))
    pos_qty = _eg_pos(ctx.get("position_qty"))
    lot = _eg_pos(ctx.get("lot_size"))
    cost = _eg_pos(ctx.get("protective_cost"))
    day_high = _eg_pos(ctx.get("day_high"))
    day_low = _eg_pos(ctx.get("day_low"))
    prev_close = _eg_pos(ctx.get("prev_close"))
    last = _eg_pos(ctx.get("last_price"))
    up = _eg_pos(ctx.get("up_stop"))
    down = _eg_pos(ctx.get("down_stop"))
    max_amp = _eg_num(cfg.get("max_daily_amp_pct"))
    giveback = _eg_num(cfg.get("high_giveback_pct"))
    if None in (can_use, pos_qty, lot, cost, day_high, day_low, prev_close,
                last, up, down, max_amp, giveback):
        return "abstain", None, "missing_market_state", {}
    if up < down or day_high < day_low:
        return "abstain", None, "bad_board_or_bar", {}
    today_amp = (day_high - day_low) / prev_close * 100.0
    if not math.isfinite(today_amp) or today_amp > max_amp:
        return "abstain", None, "today_amp_too_high", {}
    if not _dated_amp_ok(ctx.get("bars_closed"), cfg.get("amp_lookback_days"), max_amp):
        return "abstain", None, "dated_bars_unproven", {}
    st = dict(state or {})
    stage = int(st.get("stage") or 0)
    peak = max(_eg_pos(st.get("peak")) or day_high, day_high, last)
    bid = _eg_pos(ctx.get("bid1")) or last
    attempt = int(st.get("attempt") or 0)
    max_attempts = int(cfg.get("max_attempts") or 99)
    if attempt >= max_attempts:
        return "abstain", None, "attempt_cap", {}

    def _clamp(px):
        p = max(down, min(up, px))
        return round(p, 2)

    # Stage 0: arm once from the frozen day high minus giveback, then wait for
    # the Stage 1 trigger (bid reaches target or max_wait_sec elapses). Re-arming
    # every round would reset armed_at forever and break the timeout branch.
    if stage == 0:
        target = _clamp(day_high * (1.0 - giveback / 100.0))
        if target <= cost:
            return "abstain", None, "target_below_cost", {}
        if st.get("armed_at") is None:
            return "arm", target, "idle_arm", {
                "stage": 0, "target": target, "armed_at": float(now_ts), "peak": peak,
            }
    # Stage 1 evaluation covers both an armed stage-0 state and a retrying
    # stage-1 state (attempt already recorded from counter facts).
    if stage in (0, 1):
        if st.get("target") is None or st.get("armed_at") is None:
            # Restart without a recoverable arm time: re-arm from now. This only
            # delays the timeout; it never fabricates elapsed wait time.
            target2 = _clamp(day_high * (1.0 - giveback / 100.0))
            if target2 <= cost:
                return "abstain", None, "target_below_cost", {}
            return "arm", target2, "idle_arm", {
                "stage": 0, "target": target2, "armed_at": float(now_ts), "peak": peak,
            }
        target = _eg_pos(st.get("target"))
        if target is None:
            return "abstain", None, "arm_target_unknown", {}
        bid = _eg_pos(ctx.get("bid1")) or last
        wait = _eg_num(cfg.get("max_wait_sec"))
        armed_at = _eg_num(st.get("armed_at"))
        hit_high = bid >= target
        timed = (wait is not None and armed_at is not None
                 and float(now_ts) - armed_at >= wait
                 and last >= max(day_low, cost))
        if not (hit_high or timed):
            return "abstain", None, "stage1_not_triggered", {"peak": peak}
        target1 = _eg_pos(st.get("stage1_target_qty"))
        filled1 = _eg_num(st.get("stage1_filled_qty")) or 0.0
        if target1 is None:
            frac = _eg_pos(cfg.get("stage1_fraction"))
            if frac is None or frac > 1.0:
                return "abstain", None, "stage1_fraction_invalid", {}
            lots = int(math.floor((can_use * frac) / lot))
            qty = lots * lot
            if qty > can_use:
                qty = int(math.floor(can_use / lot)) * lot
            target1 = qty
        else:
            # Retry quantity = original stage-1 target minus every confirmed
            # fill; never re-cut it as half of the remaining position again.
            remain = target1 - filled1
            qty = int(math.floor(remain / lot)) * lot if remain > 0.0 else 0
            if qty > can_use:
                qty = int(math.floor(can_use / lot)) * lot
        if qty < lot or qty > can_use:
            return "abstain", None, "stage1_lot_unavailable", {}
        price = _clamp(max(bid, cost))
        if price < cost or price > up or price < down:
            return "abstain", None, "stage1_price_infeasible", {}
        return "stage1", price, "idle_stage1", {
            "stage": 1, "peak": peak, "qty": qty, "attempt": attempt + 1,
            "target_qty": qty, "stage1_target_qty": target1,
            "stage1_filled_qty": filled1,
        }
    if stage == 2:
        filled1 = _eg_num(st.get("stage1_filled_qty"))
        target1 = _eg_num(st.get("stage1_target_qty"))
        inflight = _eg_num(st.get("stage1_inflight_qty")) or 0.0
        if filled1 is None or target1 is None or target1 <= 0.0:
            return "abstain", None, "stage1_fact_unknown", {}
        # Never start Stage 2 while any non-terminal Stage 1 remainder exists.
        if filled1 < target1 or inflight > 0.0:
            return "abstain", None, "stage1_nonterminal", {"peak": peak}
        retr = _eg_num(cfg.get("trail_retr_pct"))
        wait2 = _eg_num(cfg.get("stage2_max_wait_sec"))
        done_at = _eg_num(st.get("stage1_done_at"))
        hit_retr = retr is not None and last <= peak * (1.0 - retr / 100.0)
        timed2 = (wait2 is not None and done_at is not None
                  and float(now_ts) - done_at >= wait2)
        if not (hit_retr or timed2):
            return "abstain", None, "stage2_not_triggered", {"peak": peak}
        other_inflight = _eg_num(st.get("inflight_sell_qty")) or 0.0
        avail = can_use - other_inflight
        lots = int(math.floor(avail / lot))
        qty = lots * lot
        if qty < lot:
            return "abstain", None, "stage2_lot_unavailable", {"peak": peak}
        price = _clamp(max(bid, cost))
        if price < cost or price > up or price < down:
            return "abstain", None, "stage2_price_infeasible", {"peak": peak}
        return "stage2", price, "idle_stage2", {
            "stage": 2, "peak": peak, "qty": qty, "attempt": attempt + 1,
        }
    return "abstain", None, "stage_unknown", {}


def vwap_fill_decide(params, signal_price, target, fresh_quote, board, cfg):
    """Bounded VWAP chase decision from ONE fresh tick snapshot.

    Returns (exec_limit, reason); exec_limit is None when abstaining.
    signal_price is never modified by this helper.
    """
    cfg = cfg or (params.get("vwap_fill_cfg") or {})
    if cfg.get("enabled") is not True:
        return None, "vwap_fill_disabled"
    quote = fresh_quote or {}
    bid = _eg_pos(quote.get("bid1"))
    ask = _eg_pos(quote.get("ask1"))
    last = _eg_pos(quote.get("last_price"))
    volume = _eg_pos(quote.get("volume"))
    amount = _eg_pos(quote.get("amount"))
    tgt = _eg_pos(target)
    cap = _eg_pos(cfg.get("chase_cap_pct"))
    premium_cap = _eg_pos(params.get("max_signal_vwap_premium_pct"))
    up = _eg_pos((board or {}).get("up_stop"))
    down = _eg_pos((board or {}).get("down_stop"))
    if None in (bid, ask, last, volume, amount, tgt, cap, premium_cap, up, down):
        return None, "vwap_fill_quote_unproven"
    if bid > ask or up < down:
        return None, "vwap_fill_quote_unproven"
    vwap = amount / volume
    while vwap > 0.0 and (vwap > last * 1000.0 or vwap < last / 1000.0):
        vwap = vwap / 1000.0 if vwap > last * 1000.0 else vwap * 1000.0
    vwap = _eg_pos(vwap)
    if vwap is None:
        return None, "vwap_fill_vwap_unproven"
    chase_max = tgt * (1.0 + cap / 100.0)
    if ask <= tgt:
        raw = min(ask, tgt)
        reason = "vwap_fill_dip_ready"
    elif ask <= chase_max:
        raw = min(ask, chase_max)
        reason = "vwap_fill_bounded_chase"
    else:
        return None, "vwap_fill_no_cross"
    # Buy limit rounds DOWN to a legal 0.01 tick, then all caps are re-checked.
    exec_limit = math.floor(raw * 100.0 + 1e-9) / 100.0
    if (exec_limit > chase_max or exec_limit > up or exec_limit < down
            or exec_limit < bid * 0.5):
        return None, "vwap_fill_board_cap"
    premium = (exec_limit - vwap) / vwap * 100.0
    if premium > premium_cap:
        return None, "vwap_fill_premium_cap"
    return exec_limit, reason


def signal_heat_pick(params, heat, day, now_ts, blocked_syms=None,
                     orders=None, live_shorts=None, current_gen=None):
    """Rank bounded, fresh, gate-approved candidates for cancel-after fill."""
    cfg = params.get("signal_heat_cfg") or {}
    if cfg.get("enabled") is not True or not isinstance(heat, dict):
        return []
    ttl = _eg_num(cfg.get("ttl_sec"))
    max_codes = int(cfg.get("max_codes") or 0)
    max_gap = int(cfg.get("max_gen_gap") or 0)
    if ttl is None or max_codes <= 0:
        return []
    blocked = set(blocked_syms or ())
    ordered = set(orders or ())
    shorts = set(live_shorts or ())
    out = []
    for key, entry in heat.items():
        if not isinstance(entry, dict) or entry.get("day") != day:
            continue
        sym = entry.get("symbol") or (key[1] if isinstance(key, tuple) and len(key) > 1 else "")
        short = entry.get("short") or ""
        if not sym or sym in blocked or short in ordered or short in shorts:
            continue
        at = _eg_num(entry.get("at"))
        if at is None or float(now_ts) - at > ttl or at > float(now_ts) + 1.0:
            continue
        gen = entry.get("gen")
        if current_gen is not None and gen is not None:
            try:
                if int(current_gen) - int(gen) > max_gap:
                    continue
            except (TypeError, ValueError):
                continue
        score = _eg_num(entry.get("score")) or 0.0
        rounds = _eg_num(entry.get("rounds")) or 0.0
        age = float(now_ts) - at
        out.append((score, rounds, -age, sym, short, entry))
    out.sort(key=lambda row: (row[0], row[1], row[2]), reverse=True)
    return [(row[3], row[4], row[5]) for row in out[:max_codes]]


def signal_heat_expire(params, heat, day, now_ts, universe=None, current_gen=None):
    """Drop stale / cross-day / generation-gap / out-of-universe candidates."""
    cfg = params.get("signal_heat_cfg") or {}
    ttl = _eg_num(cfg.get("ttl_sec"))
    max_gap = int(cfg.get("max_gen_gap") or 0)
    if not isinstance(heat, dict):
        return {}
    kept = {}
    for key, entry in heat.items():
        if not isinstance(entry, dict) or entry.get("day") != day:
            continue
        at = _eg_num(entry.get("at"))
        if at is None or float(now_ts) - at > ttl:
            continue
        gen = entry.get("gen")
        if current_gen is not None and gen is not None:
            try:
                if int(current_gen) - int(gen) > max_gap:
                    continue
            except (TypeError, ValueError):
                continue
        sym = entry.get("symbol")
        if universe is not None and sym not in universe:
            continue
        kept[key] = entry
    return kept
