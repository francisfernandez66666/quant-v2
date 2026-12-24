#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""qmt_gateway.rules_nshape -- N-shape (n_shape) scoring ported to pure Python.

Why this file exists (owner 2026-12-10, PLAN_CLOUD_BOX_UNIFY ITEM-10):
  The cloud has a complete N-shape package (internal/strategies/n_shape), but the
  carrier had NO execution leg, so `n_shape` sat in `unmapped_strategies` and on the
  live whitelist with a "carrier unsupported" badge. This module is the execution
  leg: the same D1/D2/D3/D4 scoring, the same total gate and the same time-priority
  gate as scorer.go, so a signal the cloud would buy is a signal the box buys.

Hard contract honored here (the build gates check all of it):
  * pure ASCII source (the artifact is loaded into a GBK console; anything else
    silently becomes '?');
  * every threshold is a params[...] read -- the values are baked by
    cmd/derive_carrier_params from internal/strategies/n_shape/knobs.go, so the
    cloud and the box can never disagree about a band;
  * no I/O, no clock, no randomness: the moment arrives in ctx["hhmm"] (the
    carrier spells it 'HH:MM', the Go scorer uses the HHMM integer, and
    _ns_hhmm bridges the two spellings).

Two unit bugs found in 2026-12-16 were fixed ON BOTH SIDES in one batch:
  1. D2c excess return: stockChg is a RATIO and bench_chg is in PERCENT points;
     the fix divides bench_chg by pct_scale before subtracting.
  2. Volume ratio (D2b/D4b): bar volume is in SHARES while tick volume is in LOTS;
     the fix converts avg_daily_vol with params["n_shape_shares_per_lot"].
  Cloud (scorer.go) and box (this file) use the identical corrected arithmetic.

Dimensions that have no reading on the box abstain instead of being invented:
  * D1 (event gate) -- there is no event library / LLM on the box; the baked
    `news_event_score` is the cloud's authoritative signed D1. Absent -> decline
    (`d1_absent`), never 0: a fabricated 0 would make Valid impossible and hide a
    missing feed behind "no signal today".
  * D4a (minute MACD) -- reading minute bars for the whole scan pool costs ~45s per
    round (A-ROUTE 2026-11-18), so the leg scores only when the reading is already
    in ctx. Missing is recorded as abstention, not as "MACD under water".
  * PE (D3) -- not on the box, so the Fibonacci pullback path Go itself falls back
    to is used. That is Go's own no-PE branch, not a substitute formula.
  * sector_cold / pre_overdrawn -- Go only writes them into Reason and never
    returns early, so they do not gate a signal on either side.

English: pure-ASCII, params-driven port of the N-shape scoring core for the sandbox.
"""


import math

from rules_guards import pg_overheated, pg_chase_too_far, pg_gain20, pg_complete_bars

# ---------------------------------------------------------------------------
# shared signal shape (byte-identical to rules_ladder / local_executor on purpose:
# the builder dedups identical top-level definitions when it inlines several
# carriers into one namespace, so the artifact keeps exactly one copy)
# ---------------------------------------------------------------------------

def symbol_head(symbol, length):
    """Leading digits of a symbol, e.g. '600000.SH' -> '600000'."""
    text = str(symbol or "")
    return text.split(".")[0][:length]

def make_signal(params, ctx, kind, side, amount, price, qty=None):
    """Assemble a signal dict: kind, side, symbol, quantity, price, short code.

    The short code is <kind code><symbol head> and is the idempotency key
    of the whole system: it travels in the broker remark and it is rebuilt
    from the broker's own order table after a restart.
    """
    symbol = ctx.get("symbol")
    if qty is None:
        if price is None or not price:
            return None
        lot = params["lot_size"]
        qty = (int(amount / price) // lot) * lot
        if not qty:
            return None
    code = (params["signal_codes"] or {}).get(kind)
    if not code:
        return None
    short = "%s%s" % (code, symbol_head(symbol, params["symbol_head_len"]))
    return {
        "kind": kind,
        "side": side,
        "symbol": symbol,
        "qty": int(qty),
        "price": float(price),
        "amount": None if amount is None else float(amount),
        "short_code": short,
        "entry_style": "left" if kind == "pullback_buy" else ("right" if side == "buy" else "unclassified"),
    }


# ---------------------------------------------------------------------------
# helpers (pure computation only; no reading, no pull, no clock)
# ---------------------------------------------------------------------------

def _ns_num(value):
    """Coerce a reading to float, or None when it is not a number.

    Bools are refused on purpose: a True slipped in as a numeric reading would
    silently satisfy a >= comparison.
    """
    if isinstance(value, bool):
        return None
    if isinstance(value, int):
        return float(value)
    if isinstance(value, float):
        return value
    return None


def _ns_bar(bars, index, field):
    """Read one numeric field of one bar, or None when absent/unreadable."""
    if not isinstance(bars, list) or index < 0 or index >= len(bars):
        return None
    row = bars[index]
    if not isinstance(row, dict):
        return None
    return _ns_num(row.get(field))


def _ns_tail_mean(values, window):
    """Mean of the last `window` values; mean of all when shorter (Go ma/avgVol).

    Go's ma() falls back to the mean of everything it has during the warm-up and
    avgVol() clamps the window to the list length -- same shape here, and an empty
    list yields None so the caller can tell "no bars" from "average 0".
    """
    clean = [v for v in values if v is not None]
    if not clean:
        return None
    count = len(clean)
    if window is not None and 0 < window < count:
        count = window
    tail = clean[len(clean) - count:]
    return sum(tail) / float(count)


def _ns_minutes(hhmm):
    """HHMM integer -> minutes since midnight (935 -> 575)."""
    return hhmm // 100 * 60 + hhmm % 100


def _ns_hhmm(value):
    """Coerce a clock reading to the HHMM integer the scorer compares.

    The box context spells the wall clock as 'HH:MM' (hhmm_now -> strftime) and
    every other carrier rule reads it that way, while the Go scorer -- and each
    window inside params.n_shape_priority -- uses the integer HHMM spelling.
    This pure parse bridges the two. A bool, an empty value or a malformed
    string yields None so the caller declines (clock_absent) instead of scoring
    a made-up time.

    No clock read and no IO happen here: the reading is already in the context.
    """
    if isinstance(value, bool):
        return None
    if isinstance(value, int):
        return value
    if isinstance(value, float):
        if value != int(value):
            return None
        return int(value)
    if not isinstance(value, str):
        return None
    text = value.strip()
    if not text:
        return None
    if ":" not in text:
        if not text.isdigit():
            return None
        digits = int(text)
        if digits < 0 or digits > 2359:
            return None
        return digits
    parts = text.split(":")
    if len(parts) != 2:
        return None
    hour_text = parts[0]
    minute_text = parts[1]
    if not hour_text.isdigit() or not minute_text.isdigit():
        return None
    hour = int(hour_text)
    minute = int(minute_text)
    if hour < 0 or hour > 23 or minute < 0 or minute > 59:
        return None
    return hour * 100 + minute


def _ns_decline(ctx, reason):
    """Record WHY this symbol produced no signal, then return None.

    The carrier aggregates these into one `n_shape_skips` line per round. Without
    it "no signal today" and "the feed is missing" look identical on the box log --
    the exact shape this repo keeps getting bitten by.
    """
    if isinstance(ctx, dict):
        ctx["_n_shape_skip"] = reason
    return None


def _ns_state_put(ctx, state):
    """Publish the D1 four-state verdict on ctx (read-only readout contract)."""
    if isinstance(ctx, dict):
        ctx["_n_shape_state"] = state


def _ns_d1_state(ctx):
    """Classify D1 into positive/neutral/negative/pending/absent (pure, no I/O).

    The baked `news_event_state` is authoritative when it names one of the five
    known states. Legacy precalc (no state key) is inferred from the signed
    score: >0 positive, <0 negative, ==0 neutral, missing absent. A malformed or
    unknown state token falls back to the score rather than guessing a veto.
    """
    if not isinstance(ctx, dict):
        return "absent"
    raw = ctx.get("news_event_state")
    if isinstance(raw, str):
        state = raw.strip().lower()
        if state in ("positive", "neutral", "negative", "pending", "absent"):
            return state
    score = _ns_num(ctx.get("news_event_score"))
    if score is None:
        return "absent"
    if score > 0.0:
        return "positive"
    if score < 0.0:
        return "negative"
    return "neutral"


def _ns_ema(values, n):
    """Exponential moving average matching internal/indicator/ma.go EMA.

    Seed is the simple mean of the first n bars; k=2/(n+1); warm-up entries are
    None and the caller refuses to score when the reading is not ready.
    """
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


def _ns_macd(closes, fast, slow, signal):
    """Pure MACD mirroring internal/indicator/macd.go (same DIF/DEA/BAR).

    Returns {"dif", "dea", "bar"} for the last bar, or None when fewer than
    slow-1+signal bars are available or any close is non-finite. Never fakes a
    zero: an insufficient series is distinguishable from "under water".
    """
    if not isinstance(closes, (list, tuple)):
        return None
    try:
        fast = int(fast)
        slow = int(slow)
        signal = int(signal)
    except (TypeError, ValueError):
        return None
    if fast <= 0 or slow <= 0 or signal <= 0 or fast >= slow:
        return None
    if len(closes) < slow - 1 + signal:
        return None
    values = []
    for item in closes:
        num = _ns_num(item)
        if num is None or not math.isfinite(num):
            return None
        values.append(num)
    ema_fast = _ns_ema(values, fast)
    ema_slow = _ns_ema(values, slow)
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
            "bar": 2.0 * (dif[last] - dea[last])}


def _ns_max_order_amount(params):
    """Read the static single-order cap defensively (0/missing = no cap)."""
    if not isinstance(params, dict):
        return 0.0
    cap = _ns_num(params.get("max_order_amount"))
    if cap is None:
        live = params.get("live_rules")
        if isinstance(live, dict):
            qmt = live.get("qmt")
            if isinstance(qmt, dict):
                gate = qmt.get("risk_gate")
                if isinstance(gate, dict):
                    cap = _ns_num(gate.get("max_order_amount"))
    if cap is None or cap < 0.0:
        return 0.0
    return cap


def _ns_priority(params, ttime, emotion):
    """Time priority of scorer.go priorityOf: (base score, may open).

    Windows (HHMM) and decay steps all come from params["n_shape_priority"]; the
    emotion deduction uses the baked phase tokens (a Chinese literal inside the
    artifact would be mangled by the GBK console).
    """
    prio = params["n_shape_priority"]
    tokens = params["n_shape_emotion_tokens"]
    zero = params["zero_amount"]

    if ttime < prio["open_hhmm"] or ttime > prio["close_hhmm"]:
        return -1, False
    if prio["open_hhmm"] <= ttime < prio["freeze_hhmm"]:
        # Auction window: the score is only a reminder level, opening is forbidden.
        return prio["pre_score"], False

    base = 0
    if prio["freeze_hhmm"] <= ttime < prio["gold_end_hhmm"]:
        base = prio["gold_score"]
    elif prio["gold_end_hhmm"] <= ttime <= prio["am_end_hhmm"]:
        mins = _ns_minutes(ttime) - _ns_minutes(prio["am_base_hhmm"])
        blocks = int(mins // prio["block_minutes"])
        base = int(prio["base_score"] - prio["am_step"] * blocks)
    elif prio["pm_start_hhmm"] <= ttime <= prio["close_hhmm"]:
        mins = _ns_minutes(ttime) - _ns_minutes(prio["pm_base_hhmm"])
        blocks = int(mins // prio["block_minutes"])
        base = int(prio["base_score"] - prio["pm_step"] * blocks)

    # Floor the base so time decay never goes negative (scorer.go does the same).
    if base < zero:
        base = 0

    if emotion == tokens["retreat"]:
        base = max(prio["retreat_floor"], base - prio["retreat_cut"])
    elif emotion == tokens["climax"]:
        base = max(prio["climax_floor"], base - prio["climax_cut"])

    return base, base >= prio["strong_min"]


def _ns_d2(params, auction_chg_pct, cum_vol, avg_daily_vol, ttime, stock_chg, bench_chg):
    """D2 relative strength: auction strength + volume ratio + excess return.

    Mirrors scorer.go calcD2 one for one, including the two unit quirks named in
    the module docstring (they are the cloud's behaviour, not a choice here).
    """
    zero = params["zero_amount"]
    scale = params["pct_scale"]
    score = zero

    if auction_chg_pct >= params["n_shape_auction_best_lo"] and auction_chg_pct <= params["n_shape_auction_best_hi"]:
        score += params["n_shape_auction_best_score"]
    elif auction_chg_pct > params["n_shape_auction_best_hi"]:
        score += params["n_shape_auction_high_score"]
    elif auction_chg_pct < zero:
        score += params["n_shape_auction_low_score"]

    # Volume confirmation: cum_vol is in LOTS, avg_daily_vol is in SHARES ->
    # convert avg_daily_vol to lots before comparing (2026-12-16 unit fix).
    if avg_daily_vol > zero and cum_vol > zero:
        mins = _ns_minutes(ttime) - params["n_shape_session_open_hhmm"]
        if mins < zero:
            mins = zero
        time_ratio = mins / params["n_shape_session_minutes"]
        if time_ratio < params["n_shape_time_floor"]:
            time_ratio = params["n_shape_time_floor"]
        expected = (avg_daily_vol / params["n_shape_shares_per_lot"]) * time_ratio
        if expected > zero:
            ratio = cum_vol / expected
            if ratio >= params["n_shape_vol_hi"] and ratio <= params["n_shape_vol_cap"]:
                score += params["n_shape_vol_hi_score"]
            elif ratio > params["n_shape_vol_cap"]:
                score += params["n_shape_vol_over_score"]
            elif ratio >= params["n_shape_vol_lo"] and ratio < params["n_shape_vol_hi"]:
                score += params["n_shape_vol_lo_score"]

    # excess = stockChg(ratio) - bench_chg(percent)/pct_scale (2026-12-16 unit fix)
    excess = stock_chg - bench_chg / scale
    if excess > zero:
        leg = excess / (params["n_shape_excess_full_pct"] / scale) * params["n_shape_excess_max_score"]
        score += min(params["n_shape_excess_max_score"], leg)

    if score > params["n_shape_max_d2"]:
        score = params["n_shape_max_d2"]
    return score


def _ns_d3(params, a_high, a_low, cur_price):
    """D3 oversold: Go's no-PE branch (Fibonacci pullback depth).

    The box has no PE reading, so this is exactly the branch Go itself takes when
    StockPE<=0 -- not a substitute formula.
    """
    zero = params["zero_amount"]
    max_d3 = params["n_shape_max_d3"]
    span = a_high - a_low
    if span <= zero:
        return zero
    depth = (a_high - cur_price) / span
    if depth >= params["n_shape_fib_best_lo"] and depth <= params["n_shape_fib_best_hi"]:
        return max_d3 * params["n_shape_fib_best_ratio"]
    if depth >= params["n_shape_fib_shallow_lo"] and depth < params["n_shape_fib_best_lo"]:
        return max_d3 * params["n_shape_fib_shallow_ratio"]
    if depth > params["n_shape_fib_best_hi"] and depth <= params["n_shape_fib_deep_hi"]:
        return max_d3 * params["n_shape_fib_deep_ratio"]
    return zero


def _ns_d4(params, cum_vol, avg_daily_vol, ttime, macd_dif, macd_dea):
    """D4 fund confirmation: MACD above zero + volume expansion.

    macd_dif/macd_dea are None on the box today (see the module docstring); the
    leg then contributes nothing and the caller records the abstention.
    """
    zero = params["zero_amount"]
    score = zero

    if macd_dif is not None and macd_dea is not None and macd_dif > macd_dea and macd_dif > zero:
        score += params["n_shape_macd_score"]

    if cum_vol > zero and avg_daily_vol > zero:
        mins = _ns_minutes(ttime) - params["n_shape_session_open_hhmm"]
        if mins < zero:
            mins = zero
        if mins > params["n_shape_session_minutes"]:
            mins = params["n_shape_session_minutes"]
        time_ratio = mins / params["n_shape_session_minutes"]
        if time_ratio < params["n_shape_time_floor"]:
            time_ratio = params["n_shape_time_floor"]
        if cum_vol > (avg_daily_vol / params["n_shape_shares_per_lot"]) * time_ratio * params["n_shape_vol_confirm_mult"]:
            score += params["n_shape_vol_confirm_score"]

    if score > params["n_shape_max_d4"]:
        score = params["n_shape_max_d4"]
    return score


# ---------------------------------------------------------------------------
# rule: n_shape (N-shape intraday momentum breakout)
# Go source: internal/strategies/n_shape/scorer.go Evaluate (D1..D4 -> total ->
#            Valid) and n_shape.go GenerateSignal (buy only on full_chain with
#            canopen != 0).
# ---------------------------------------------------------------------------

def rule_n_shape(params, ctx, side_hint=""):
    """N-shape buy when D1>0, total >= threshold and the time priority is strong.

    Inputs are the box's own flat context: bars (daily, tail may be today's
    in-progress bar), last_price / volume / day_open, hhmm, index_change_pct,
    news_event_score (baked signed D1), emotion_phase and is_leader.
    Every missing reading declines (None) with a named reason; nothing is guessed.
    side_hint is accepted for contract uniformity; the side is fixed buy.
    """
    zero = params["zero_amount"]
    scale = params["pct_scale"]
    _ns_state_put(ctx, "not_evaluated")

    bars = ctx.get("bars")
    if not isinstance(bars, list) or len(bars) < 2:
        # 2026-12-14 PRECALC-TRIM: precalc keeps bars only for the candidate set.
        # A symbol without bars does NOT enter the n_shape candidate pool -- do not
        # record bars_absent here, otherwise rule_abstain is drowned by 700+ rows
        # and the real data-quality reasons (tail<1 / missing OHLC, below) become
        # invisible. Those still decline with bars_absent.
        return None
    last_is_today = ctx.get("last_bar_is_today")
    if last_is_today is None:
        # Unreadable time axis: the A-wave bar cannot be identified, and picking one
        # anyway would score yesterday's numbers as if they were today's.
        return _ns_decline(ctx, "bar_axis_unknown")
    closed_mode = int(params["n_shape_closed_bars_only"] or 0) > 0
    if closed_mode:
        work_bars = ctx.get("bars_closed")
        if not isinstance(work_bars, list) or len(work_bars) < 2:
            work_bars = pg_complete_bars(bars, bool(last_is_today))
        if not isinstance(work_bars, list) or len(work_bars) < 2:
            return _ns_decline(ctx, "bars_absent")
        tail = len(work_bars) - 1
    else:
        work_bars = bars
        tail = len(bars) - 1
        if last_is_today:
            tail = tail - 1
    if tail < 1:
        return _ns_decline(ctx, "bars_absent")

    cur_price = _ns_num(ctx.get("last_price"))
    if cur_price is None or cur_price <= zero:
        return _ns_decline(ctx, "price_absent")

    ttime = _ns_hhmm(ctx.get("hhmm"))
    if ttime is None:
        return _ns_decline(ctx, "clock_absent")

    # ---- WaveA: yesterday's bar (Go buildWaveA takes kl[len-2]) ---------------
    a_open = _ns_bar(work_bars, tail, "open")
    a_high = _ns_bar(work_bars, tail, "high")
    a_low = _ns_bar(work_bars, tail, "low")
    a_close = _ns_bar(work_bars, tail, "close")
    d2_close = _ns_bar(work_bars, tail - 1, "close")
    d2_open = _ns_bar(work_bars, tail - 1, "open")
    if a_high is None or a_low is None or a_close is None or a_close <= zero:
        return _ns_decline(ctx, "bars_absent")

    # ---- D1 event gate: the cloud's signed score or four-state protocol ------
    d1_state = _ns_d1_state(ctx)
    _ns_state_put(ctx, d1_state)
    d1 = _ns_num(ctx.get("news_event_score"))
    threshold_eff = params["n_shape_threshold"]
    allow_zero_neutral = False
    if int(params["n_shape_d1_semantics"] or 0) == 1:
        if d1_state == "negative":
            return _ns_decline(ctx, "d1_negative")
        if d1_state == "pending":
            return _ns_decline(ctx, "d1_pending")
        if d1_state == "absent":
            return _ns_decline(ctx, "d1_absent")
        if d1_state == "neutral":
            if int(params["n_shape_d1_zero_neutral"] or 0) != 1:
                return _ns_decline(ctx, "d1_neutral_blocked")
            d1 = zero
            allow_zero_neutral = True
            zero_threshold = _ns_num(params["n_shape_threshold_zero"])
            if zero_threshold is not None and zero_threshold > zero:
                threshold_eff = zero_threshold
        else:
            if d1 is None or d1 <= zero:
                return _ns_decline(ctx, "d1_absent")
    else:
        if d1 is None:
            # No event feed on the box. 0 would be a fabricated "no event" and would
            # silently make every name invalid -- name the missing feed instead.
            return _ns_decline(ctx, "d1_absent")
        if d1 <= zero:
            return _ns_decline(ctx, "d1_not_positive")
    if d1 is not None and d1 > zero \
            and int(params["n_shape_d1_calibration"] or 0) == 1:
        max_d1 = _ns_num(params["n_shape_max_d1"])
        calib_base = _ns_num(params["n_shape_d1_calib_base"])
        calib_slope = _ns_num(params["n_shape_d1_calib_slope"])
        if max_d1 is not None and max_d1 > zero \
                and calib_base is not None and calib_slope is not None:
            prob = calib_base + (d1 / max_d1) * calib_slope
            d1 = prob * max_d1

    emotion = ctx.get("emotion_phase") or ""
    if emotion in (params["n_shape_emotion_tokens"].get("block") or []):
        return _ns_decline(ctx, "emotion_block")

    # ---- FIVE-STRATEGIES 2026-12-16 switches (all default 0=off) ---------------
    a_chg_pct = ((a_close - d2_close) / d2_close * scale) if (d2_close is not None and d2_close > zero) else zero
    if int(params["n_shape_morph_gate"] or 0) > 0:
        if cur_price < a_low:
            return _ns_decline(ctx, "morph:broke_a_low")
        if a_chg_pct < 5:
            return _ns_decline(ctx, "morph:weak_wave_a")
        if ctx.get("a_above_ma60") is False:
            return _ns_decline(ctx, "morph:a_not_above_ma60")
    if int(params["n_shape_block_cold"] or 0) > 0:
        st = _ns_num(ctx.get("sector_turnover"))
        stma = _ns_num(ctx.get("sector_turnover_ma20"))
        if st is not None and stma is not None and stma > zero:
            mult = float(params["n_shape_cold_mult"] or 0.0) or 2.0
            if st < stma * mult:
                return _ns_decline(ctx, "sector_cold")
    if int(params["n_shape_block_overdrawn"] or 0) > 0:
        pe5 = _ns_num(ctx.get("pre_event_return_5d"))
        od = float(params["n_shape_overdrawn_pct"] or 0.0) or 40.0
        if pe5 is not None and pe5 * scale > od:
            return _ns_decline(ctx, "pre_overdrawn")
    closed_bars = work_bars
    gcfg = {
        "overheat_max_gain_pct": float(params["n_shape_overheat_max_pct"] or 0.0) / scale,
        "overheat_atr_mult": float(params["n_shape_overheat_atr"] or 0.0),
        "chase_max_gap_pct": float(params["n_shape_chase_max_pct"] or 0.0) / scale,
        "min_amount": float(params["n_shape_min_amount"] or 0.0),
    }
    if pg_overheated(closed_bars, None, gcfg)[0]:
        return _ns_decline(ctx, "overheat_block")
    min_amt = gcfg["min_amount"]
    if min_amt > zero:
        amt = _ns_num(ctx.get("amount"))
        if amt is None or amt < min_amt:
            return _ns_decline(ctx, "liquidity_block")
    if pg_chase_too_far(a_high, cur_price, gcfg)[0]:
        return _ns_decline(ctx, "chase_block")

    # ---- D2/D3/D4 ------------------------------------------------------------
    avg_vol = _ns_tail_mean([_ns_bar(work_bars, i, "volume") for i in range(tail + 1)],
                            params["n_shape_avg_vol_window"])
    # Go's KLine volume is in shares while the tick volume is in lots; convert so
    # the volume-ratio legs reproduce the cloud's arithmetic exactly (see docstring).
    avg_daily_vol = zero
    if avg_vol is not None:
        avg_daily_vol = avg_vol * params["n_shape_shares_per_lot"]

    auction_chg = zero
    day_open = _ns_num(ctx.get("day_open"))
    if day_open is not None and day_open > zero and a_close > zero:
        auction_chg = (day_open - a_close) / a_close * scale

    cum_vol = _ns_num(ctx.get("volume"))
    if cum_vol is None:
        cum_vol = zero

    bench_chg = _ns_num(ctx.get("index_change_pct"))
    if bench_chg is None:
        bench_chg = zero

    stock_chg = cur_price / a_close - 1
    d2 = _ns_d2(params, auction_chg, cum_vol, avg_daily_vol, ttime, stock_chg, bench_chg)
    d3 = _ns_d3(params, a_high, a_low, cur_price)
    macd_dif = _ns_num(ctx.get("minute_macd_dif"))
    macd_dea = _ns_num(ctx.get("minute_macd_dea"))
    d4 = _ns_d4(params, cum_vol, avg_daily_vol, ttime, macd_dif, macd_dea)
    if macd_dif is not None and macd_dea is not None:
        ctx["_n_shape_macd_state"] = "present"
    elif str(ctx.get("minute_macd_state") or "") == "insufficient":
        ctx["_n_shape_macd_state"] = "insufficient"
    else:
        ctx["_n_shape_macd_state"] = "absent"

    total = d1 + d2 + d3 + d4

    # ---- gates (scorer.go Evaluate tail + GenerateSignal) --------------------
    if total < threshold_eff:
        return _ns_decline(ctx, "total_below_threshold")

    _prio, can_open = _ns_priority(params, ttime, emotion)
    if not can_open:
        # Valid but not "strong" (post-10:00 decay): Go downgrades to watch.
        return _ns_decline(ctx, "priority_below_strong")

    # Min-one-lot mode honors the per-order cap; legacy mode keeps make_signal unchanged.
    signal = None
    if int(params["n_shape_min_one_lot"] or 0) == 1:
        lot = _ns_num(params.get("lot_size"))
        if lot is None or lot <= zero:
            return _ns_decline(ctx, "signal_lot_absent")
        if cur_price is None or cur_price <= zero:
            return _ns_decline(ctx, "signal_price_absent")
        buy_amount = _ns_num(params.get("ladder_buy_amount"))
        if buy_amount is None:
            return _ns_decline(ctx, "signal_amount_absent")
        qty = (int(buy_amount / cur_price) // int(lot)) * int(lot)
        if qty <= 0:
            one_lot_cost = lot * cur_price
            cap = _ns_max_order_amount(params)
            if cap > zero and one_lot_cost > cap:
                if isinstance(ctx, dict):
                    ctx["_n_shape_signal_fail"] = "signal_below_one_lot_cap"
                    ctx["_n_shape_signal_fail_info"] = {
                        "reason": "signal_below_one_lot_cap",
                        "price": float(cur_price),
                        "one_lot_cost": float(one_lot_cost),
                        "ladder_buy_amount": float(buy_amount),
                        "max_order_amount": float(cap),
                        "symbol": ctx.get("symbol"),
                    }
                return _ns_decline(ctx, "signal_below_one_lot_cap")
            qty = int(lot)
            amount = round(qty * cur_price, 2)
            signal = make_signal(params, ctx, "n_shape", "buy", amount,
                                 cur_price, qty=qty)
        else:
            amount = round(qty * cur_price, 2)
            signal = make_signal(params, ctx, "n_shape", "buy", amount,
                                 cur_price, qty=qty)
        if signal is None:
            return _ns_decline(ctx, "signal_unbuildable")
    else:
        buy_amount = params["ladder_buy_amount"]
        signal = make_signal(params, ctx, "n_shape", "buy", buy_amount, cur_price)
        if signal is None:
            if isinstance(ctx, dict):
                ctx["_n_shape_signal_fail"] = "below_one_lot"
                fail_lot = _ns_num(params.get("lot_size"))
                fail_cost = (fail_lot * cur_price) if (fail_lot is not None and fail_lot > zero and cur_price is not None and cur_price > zero) else None
                fail_amt = _ns_num(buy_amount)
                ctx["_n_shape_signal_fail_info"] = {
                    "reason": "below_one_lot",
                    "price": cur_price,
                    "one_lot_cost": fail_cost,
                    "ladder_buy_amount": fail_amt,
                    "symbol": ctx.get("symbol"),
                }
            return _ns_decline(ctx, "signal_unbuildable")
    # Score readout travels with the signal so the round log can be reconciled with
    # the cloud's d1/d2/d3/d4 for the same name and second.
    signal["score"] = total
    signal["threshold"] = threshold_eff
    return signal


# Every params key this module reads. The build gate (g9) refuses an artifact whose
# baked PARAMS misses one of these, and derive_carrier_params --check reports it as
# UNHOUSED -- both are the "code arrived, thresholds did not" shape from 11-04.
N_SHAPE_PARAM_KEYS = [
    "ladder_buy_amount",
    "lot_size",
    "n_shape_auction_best_hi",
    "n_shape_auction_best_lo",
    "n_shape_auction_best_score",
    "n_shape_auction_high_score",
    "n_shape_auction_low_score",
    "n_shape_avg_vol_window",
    "n_shape_emotion_tokens",
    "n_shape_excess_full_pct",
    "n_shape_excess_max_score",
    "n_shape_fib_best_hi",
    "n_shape_fib_best_lo",
    "n_shape_fib_best_ratio",
    "n_shape_fib_deep_hi",
    "n_shape_fib_deep_ratio",
    "n_shape_fib_shallow_lo",
    "n_shape_fib_shallow_ratio",
    "n_shape_macd_score",
    "n_shape_max_d2",
    "n_shape_max_d3",
    "n_shape_max_d4",
    "n_shape_priority",
    "n_shape_session_minutes",
    "n_shape_session_open_hhmm",
    "n_shape_shares_per_lot",
    "n_shape_threshold",
    "n_shape_time_floor",
    "n_shape_vol_cap",
    "n_shape_vol_confirm_mult",
    "n_shape_vol_confirm_score",
    "n_shape_vol_hi",
    "n_shape_vol_hi_score",
    "n_shape_vol_lo",
    "n_shape_vol_lo_score",
    "n_shape_vol_over_score",
    "pct_scale",
    "signal_codes",
    "symbol_head_len",
    "zero_amount",
    "n_shape_closed_bars_only",
    "n_shape_morph_gate",
    "n_shape_block_cold",
    "n_shape_cold_mult",
    "n_shape_block_overdrawn",
    "n_shape_overdrawn_pct",
    "n_shape_overheat_max_pct",
    "n_shape_overheat_atr",
    "n_shape_chase_max_pct",
    "n_shape_fail_days",
    "n_shape_fail_drawdown_pct",
    "n_shape_min_amount",
    # NSHAPE-EVENT-QUANT 2026-12-24: D1 four-state / calibration / minute MACD /
    # min-one-lot / cross-section rank / VWAP override keys (same ledger as derive).
    "n_shape_max_d1",
    "n_shape_d1_semantics",
    "n_shape_d1_zero_neutral",
    "n_shape_threshold_zero",
    "n_shape_d1_calibration",
    "n_shape_d1_calib_base",
    "n_shape_d1_calib_slope",
    "n_shape_d4_macd_enabled",
    "n_shape_macd_fast",
    "n_shape_macd_slow",
    "n_shape_macd_signal",
    "n_shape_macd_window_bars",
    "n_shape_macd_min_bars",
    "n_shape_macd_cache_ttl_sec",
    "n_shape_macd_max_codes_per_round",
    "n_shape_macd_fetch_count",
    # P2-1 2026-12-24: cross-day prewarm seed toggle and insufficient TTL.
    "n_shape_macd_prev_day_seed",
    "n_shape_macd_insufficient_ttl_sec",
    # P2-3 2026-12-24: n_shape crowding gray knobs (default 0/0/0/[]).
    "n_shape_crowd_enabled",
    "n_shape_crowd_max_order_amount",
    "n_shape_crowd_daily_cap",
    "n_shape_crowd_block_windows",
    "n_shape_min_one_lot",
    "n_shape_confirm_observe_early",
    "n_shape_rank_enabled",
    "n_shape_rank_min_pct",
    "n_shape_rank_min_candidates",
    "vwap_pullback_pct_n_shape",
    "max_signal_vwap_premium_pct_n_shape",
]

# Registration table read by scripts/build_local_executor.py (it inlines this module
# into both carriers and refuses a kind without a short code in params.signal_codes).
RULES = {
    "n_shape": rule_n_shape,
}
