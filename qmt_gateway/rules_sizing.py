# -*- coding: utf-8 -*-
"""qmt_gateway.rules_sizing -- dynamic-position sizing chain + market-environment gate.

Pure-function port of the Go decision layer. Nothing here reads a socket, a
file or the QMT API: every input arrives through `params` (baked knobs) and
`ctx` (this round's readings), and every output is a number plus an explicit
"what is missing" list. That shape is inherited from the Go side, where the
synthesizer is deliberately IO-free so it is 100% unit testable
(internal/signalctl/sizing.go:1-18, internal/signalctl/regime.go:1-16).

Go anchors -> function
  internal/signalctl/sizing.go:158 ComputeSizing          -> market_scale / stock_scale
  internal/signalctl/sizing.go:411 computeSizingPowerMean -> _sz_group_value (mode "power_mean")
  internal/signalctl/sizing.go:182-218 (legacy product)   -> _sz_product (mode "product")
  internal/signalctl/sizing.go:228-245 + :864 + :886      -> account_scale / _sz_risk_budget_cap (never a product)
  internal/signalctl/sizing.go:270 clampGroup             -> _sz_clamp_group
  internal/signalctl/sizing.go:285 applyMissingKeyCap     -> apply_missing_key_cap / key_missing_dims
  internal/signalctl/sizing.go:319-344 (three key dims)   -> DIM_* / key_missing_dims
  internal/signalctl/sizing.go:481 sizingHardBlock        -> buy_hard_block
  internal/signalctl/sizing.go:606-860 (factor legs)      -> _sz_emotion_factor .. _sz_breadth_factor
  internal/signalctl/sizing.go:101-150 PerTradePct(Of)    -> per_trade_pct
  internal/engine/funds_today.go:195 fundsTargetCurRoom   -> target_position
  internal/engine/engine.go:1851-1943 dynamicBuyQty       -> target_position (band + ceiling)
  internal/ordbudget/ordbudget.go:141-322 Compute/roomOf  -> buy_size_caps / buy_size_amount
  internal/engine/funds_today.go:171-184 + :127           -> t_allowed_by_sizing (blind spot = no T)
  internal/paper/t_rounds.go:258                          -> t_allowed_by_sizing (shadow = no T)
  internal/engine/intraday_t_live.go:1240-1254 (step 0)   -> t_direction_gate
  internal/engine/intraday_t_live.go:2153-2184 regimeBlock-> t_allowed_by_sizing (range-only gate)
  internal/data/emotion.go:99-133 DetectEmotionPhaseV2    -> emotion_phase
  internal/data/emotion.go:166-189 applyBreadthCorrection -> emotion_phase (one-way correction)

The cap chain, exactly as the Go side builds it (order matters -- every step
is a different kind of "no"):

  (1) hard block            emotion ice / Red+emergency valve / D1 bearish at
                            tier>=Yellow / stop-loss guard / long-holiday last
                            day  => buy downgraded, MarketScale = floor, and NO
                            key cap is applied (sizing.go:165-170).
  (2) factor groups         market factors and stock factors are aggregated per
                            group. "power_mean" (the shipped default) takes one
                            power mean per group; "product" multiplies within the
                            group. A factor whose reading is absent ABSTAINS --
                            it is neither zero nor neutral (sizing.go:186, :236,
                            :382). Only the two GROUP values are ported: the
                            blended cross-group Scale (sizing.go:435) is a
                            decision-record number, and the v4 target model
                            consumes MarketScale and StockScale separately, so
                            re-deriving the blend here would be a second answer
                            to a question this box does not ask.
  (3) account caps          equity drawdown and the risk-budget conservation
                            cap yield one 0..1 multiplier each and the SMALLEST
                            wins; they are never multiplied into the group
                            (same risk, one penalty -- sizing.go:220-245).
  (4) group clamp           clamp(value, min(cap, ...), [Floor, Cap]) -- caps
                            only bind the market group; drawdown and risk
                            budget are account-level and never touch a
                            per-stock scale (sizing.go:266-275).
  (5) blind-spot cap        any of {market_state, emotion_phase, index_change}
                            enabled but unread => MarketScale is capped at
                            missing_key_target_cap (0.50) and intraday T is
                            switched off for the day (sizing.go:277-315,
                            funds_today.go:171-184). Breadth is deliberately
                            NOT in that set: it already takes its own haircut,
                            counting it twice would penalise one gap
                            (sizing.go:281-284, missing_key_dims_test.go:88-94).
  (6) target layer          Tgt = total x min(MarketScale, ceiling); cur = held
                            value + strategy pending - T buy legs + T sell
                            legs; room = max(0, Tgt - cur)
                            (funds_today.go:186-226).
  (7) per-trade layer       eff = lo + (hi - lo) x (MS x SS) hard-clamped into
                            [lo, hi] and then to per_trade_hard_max; the order
                            amount is min(per-trade share, target room) and
                            finally every money cap ANDed -- cash minus the
                            reserve, the per-order cap, the remaining daily
                            quota, and the concentration rooms (industry / single
                            name / correlation cluster) that Go min's with the
                            others in the same step
                            (sizing.go:101-150, ordbudget.go:141-322).

Deliberate sandbox adaptations, recorded rather than hidden:
  * Index WEIGHTS and the sector list are not reachable inside the QMT
    sandbox (no get_index_weight / get_sector_list), so anything that would
    need them arrives pre-baked through ctx: the index reading itself, the
    breadth counts, the sector/industry value buckets used by the caps, and
    the macro / pre-holiday calendars. Where a bucket is absent the cap that
    would have consumed it abstains -- the same discipline the Go side uses
    for a NaN reading, never a fabricated neutral.
  * Industry / sector concentration rooms are approximated from a caller
    supplied bucket (ctx["industry_value"], ctx["cluster_value"]); the Go side
    resolves those buckets from its own industry map
    (internal/engine/engine.go:1763, :1828-1842). In the sandbox they can only
    be baked, so a missing bucket abstains that one room instead of assuming
    "no exposure".
  * The Go side also subtracts the current round's in-memory budget reservations
    from the room (engine.go:1885-1894, the same-round double-buy fix). This box
    has no such in-memory tally: its equivalent is the executor's own journal of
    intents already sent today, which lands in ctx["pending_buys"] before the
    next order is sized. Passing a stale room number is the double-buy direction,
    so the journal must be fed first.
  * No index-weight data means no weighted index decomposition: the index change
    arrives as a single number (ctx["index_change_pct"]) exactly as it does on
    the Go side, and nothing here re-derives it from constituents.
  * The missing-key cap is a config key here while the Go side hard-codes it
    (sizing.go:338-339 refuses to make it configurable). That is a rule-layer
    requirement of this box -- no numeric literal may live in a function body
    -- and the shipped default is the same 0.50.
"""

# Structural constants, not thresholds. SZ_ABSTAIN is the "this factor does not
# participate" sentinel the Go synthesizer uses (a factor value <= 0 is
# skipped, sizing.go:186); SZ_NEUTRAL is the multiplicative identity the Go side
# uses for "known and flat". Keeping them out of function bodies is what lets
# the build gate count decision-bearing numbers at zero.
SZ_ABSTAIN = 0
SZ_NEUTRAL = 1
SZ_NO_CAP = float("inf")  # also the +inf marker for readings
SZ_CENTS = 100
SZ_PERCENT = 100
SIDE_LEVEL_L1 = 1
SIDE_LEVEL_BEAR_MAX = 2
SIDE_LEVEL_BULL_MAX = 3
SIDE_LEVEL_RANGE_MAX = 0
# D7 clock-cell shape facts (the SHAPE of 'HH:MM', not a tunable threshold):
# function bodies in this layer may hold zero numeric literals, so these live
# here exactly like SZ_CENTS above.
SZ_CLOCK_LEN = 5
SZ_CLOCK_DIGITS = 2
SZ_CLOCK_HOUR_MAX = 23
SZ_CLOCK_MINUTE_MAX = 59
# Sector-factor amplitude clamp (SHAPE/safety, not a tunable threshold). The
# real value comes from params["sector_factor_amp"], which the Go read side
# already hard-clamps to the same [0.05, 0.50] (config.SizingConfig.SectorFactorAmpOf);
# this carrier copy is defence in depth against a hand-edited params file.
# They live here for the same reason as SZ_CLOCK_HOUR_MAX: function bodies hold
# zero numeric literals (build gate), so bounds must have a name.
SZ_SECTOR_AMP_FLOOR = 0.05
SZ_SECTOR_AMP_CEIL = 0.50

# Machine-readable dimension codes -- the same three strings the Go side puts
# into JSON, alerts and the frontend tag (internal/signalctl/sizing.go:319-322).
DIM_MARKET_STATE = "market_state"
DIM_EMOTION_PHASE = "emotion_phase"
DIM_INDEX_CHANGE = "index_change"

# Sentiment phases, addressed by an ASCII code inside this file. The Go side
# keys its tables by the Chinese phase name (sizing.go:32-37); those labels
# live in params["emotion_phase_labels"] so a ctx assembled upstream (or a
# baked JSON ledger) can hand either form over.
PHASE_ICE = "ice"
PHASE_START = "start"
PHASE_FERMENT = "ferment"
PHASE_CLIMAX = "climax"
PHASE_DIVERGENCE = "divergence"
PHASE_RETREAT = "retreat"

# Coldness ordering used by the breadth correction, which may only make the
# phase colder, never warmer (internal/data/emotion.go:139-156).
PHASE_SEVERITY = {
    PHASE_START: 0,
    PHASE_CLIMAX: 1,
    PHASE_FERMENT: 2,
    PHASE_DIVERGENCE: 3,
    PHASE_RETREAT: 4,
    PHASE_ICE: 5,
}

# Factory values, copied verbatim from the Go defaults
# (internal/config/config.go:2639-2695 DefaultSizingConfig,
#  internal/config/sizing_flow.go:91 DefaultFlowFactorConfig,
#  internal/config/config.go:2299-2305 T thresholds,
#  internal/research/emotion_phase.go:24-41 phase thresholds,
#  internal/signalctl/sizing.go:339 the blind-spot cap).
# The QMT build script bakes these into the artifact header; edit nothing here
# to change behaviour -- change the parameter file and re-bake.
SIZING_DEFAULTS = {
    # -- synthesis shape ----------------------------------------------------
    "sizing_enabled": True,
    "sizing_shadow": False,
    "budget_mode": "dynamic",
    "sizing_mode": "power_mean",
    "power_p": 0.5,
    "group_floor_market": 0.45,
    "group_floor_stock": 0.35,
    "scale_floor": 0.15,
    "scale_cap": 1.15,
    # -- dimension participation (a switched-off dimension is NOT a blind spot)
    "emotion_enabled": True,
    "market_state_enabled": False,
    # -- market group -------------------------------------------------------
    "emotion_phase_labels": {
        PHASE_ICE: "\u51b0\u70b9",
        PHASE_START: "\u542f\u52a8",
        PHASE_FERMENT: "\u53d1\u9175",
        PHASE_CLIMAX: "\u9ad8\u6f6e",
        PHASE_DIVERGENCE: "\u80cc\u79bb",
        PHASE_RETREAT: "\u9000\u6f6e",
    },
    "emotion_scales": {
        PHASE_RETREAT: 0.50,
        PHASE_DIVERGENCE: 0.60,
        PHASE_CLIMAX: 0.80,
        PHASE_FERMENT: 1.00,
        PHASE_START: 1.00,
    },
    "state_scales": {"bull": 1.00, "range": 0.70, "bear": 0.40},
    "tier_scales": {"Yellow": 0.60, "Red": 0.30},
    "tier_red_default": 0.30,
    "index_bands": {"shallow": -1.0, "deep": -2.0},
    "index_scales": {"shallow": 1.00, "mid": 0.70, "deep": 0.40},
    "breadth_bands": {"low": 0.30, "mid": 0.50},
    "breadth_scales": {"low": 0.70, "mid": 0.85, "high": 1.00},
    "breadth_missing_scale": 0.90,
    "breadth_missing_default": 0.90,
    "macro_window_scales": {"high": 0.50, "medium": 0.80, "low": 1.00},
    "macro_lead_days": 5,
    "macro_lead_curve": [0.90, 0.85, 0.80, 0.70, 0.50],
    "macro_event_day_scale": 0.30,
    "holiday_scales": {
        "weekend": 0.85, "small1": 0.70, "small2": 0.85,
        "long1": 0.40, "long2": 0.60, "long3": 0.75,
    },
    "holiday_long_closed_run": 5,
    "holiday_small_closed_run": 3,
    "holiday_weekend_closed_run": 2,
    "holiday_long_pre_max": 3,
    "holiday_small_pre_max": 2,
    "holiday_weekend_pre_max": 2,
    # -- stock group --------------------------------------------------------
    "quality_weight_clamp": [0.9, 1.1],
    "kelly_lambda": 0.5,
    "kelly_min_prob": 0.52,
    "kelly_no_edge": 0.6,
    "kelly_edge_gain": 1.1,
    "kelly_clamp": [0.6, 1.15],
    "vol_target_pct": 2.0,
    "vol_clamp": [0.5, 1.5],
    "llm_bearish_scale": 0.5,
    "flow_factor_enabled": True,
    "flow_bands": {"strong_in_pct": 3.0, "mild_in_pct": 1.0,
                   "mild_out_pct": -1.0, "strong_out_pct": -3.0},
    "flow_5d_scales": {"strong_in": 1.10, "mild_in": 1.05, "neutral": 1.00,
                       "mild_out": 0.85, "strong_out": 0.70},
    "flow_today_scales": {"strong_in": 1.05, "mild_in": 1.025, "neutral": 1.00,
                          "mild_out": 0.95, "strong_out": 0.90},
    # -- account-level caps (min, never a product) --------------------------
    "max_drawdown_pct": 0.10,
    "sl_offset_risk_budget_keep": True,
    # -- hard blocks --------------------------------------------------------
    "red_block_new_buy": False,
    "stoploss_guard_count": 4,
    "holiday_block_new": False,
    # -- blind-spot cap -----------------------------------------------------
    "missing_key_target_cap": 0.50,
    # -- target layer -------------------------------------------------------
    "max_total_position_pct": 1.00,
    "per_trade_position_pct": 0.10,
    "per_trade_position_max_pct": 0.30,
    "per_trade_default_lo": 0.10,
    "per_trade_default_hi": 0.30,
    "per_trade_hard_max": 0.50,
    # -- money caps ANDed with the sizing caps (local_executor rule layer) --
    # 2026-12-10 CLOUD-BOX-UNIFY ITEM-5: cash buffer zeroed (the guard is a plain
    # subtraction, so 0 means no buffer).
    "min_cash_reserve": 0.0,
    "order_amount_cap": 0.0,
    # daily_buy_cap: true source = live_rules_snapshot#configs.qmt.daily_budget_amount
    # (owner ruling 2026-11-09 15:15, commit fa6939b: align the carrier cap with
    # the live account value). Semantics: a day-cumulative-buy MONEY gate, not a
    # position cap. The Go factory (100000) remains the default tier for accounts
    # without an override (internal/risk/gate.go reads the account-level cfg).
    # Runtime always reads the baked PARAMS value (_sz_p raises on a missing
    # key); this table is only a declared catalog. The Go-factory comparison
    # covers MAPPED rows only; this key is reconciled hard against the snapshot
    # by scripts/sync_live_rules.py (reason=daily_buy_cap_mismatch).
    "daily_buy_cap": 0.0,
    # Go: config.QMTConfig.EffectiveMinOrderAmount (factory 10000). This table is a DECLARED
    # catalog, never a runtime fallback (_sz_p raises on a missing key) -- and scripts/
    # derive_carrier_params.py --check compares its Go-mapped rows against the Go factory
    # value, so a stale number in this catalog goes red instead of silently becoming the
    # behaviour. daily_buy_cap is the registered exemption: its reconciliation anchor is
    # the live_rules snapshot, not the Go factory (see above).
    "min_order_amount": 10000.0,
    "industry_cap_pct": 35.0,
    "single_stock_cap_pct": 35.0,
    "cluster_cap_pct": 40.0,
    # -- sentiment phase detector (limit-up pool + ladder + breadth) --------
    "emo_climax_limitup_min": 80,
    "emo_climax_board_min": 7,
    "emo_ferment_limitup_min": 40,
    "emo_ferment_limitup_max": 79,
    "emo_ferment_board_max": 6,
    "emo_start_limitup_min": 15,
    "emo_start_limitup_max": 39,
    "emo_start_board_max": 3,
    "emo_ice_limitup_max": 14,
    "emo_ice_board_max": 2,
    "emo_retreat_limitup_max": 14,
    "emo_retreat_board_max": 3,
    "emo_diverge_limitup_drop": 15,
    "emo_diverge_board_drop": 2,
    "emo_breadth_ice_down_ratio": 0.0,
    "emo_breadth_retreat_down_ratio": 0.0,
    # -- intraday T environment gate ----------------------------------------
    "t_enabled": True,
    "t_min_market_scale": 0.40,
    "t_sell_env_min_market_scale": 0.20,
    "t_market_plunge_pct": -2.0,
    "t_regime_gate_enabled": True,
    "t_regime_stale_sec": 900,
    "t_direction_mode": "both",
    # -- SIDE-POLICY-20261124 -------------------------------------------------
    # Only knobs consumed by this pure module live in SIZING_DEFAULTS. Market
    # thresholds stay in the cloud snapshot; the remaining keys are declared by
    # their actual consumer (qmt_internal_strategy / rules_t).
    "side_policy_ttl_sec": 2700.0,
    "side_weight_lo": 0.80,
    "side_weight_hi": 1.20,
    "side_left_score_floor": 80.0,
    "side_left_score_margin": 10.0,
    # D6-a 2026-11-25: strong-right rebuy (lifts tp_rebuy_block only).
    # Default MUST be True -- owner ruling "extremely strong: option A, on by
    # default"; an explicit false is the way back. This default has to match
    # carrierSideRightRebuyOn verbatim: a Go-only constant would leave _sz_p
    # returning None here, bool(None)=False, and the two sides would disagree.
    "side_right_rebuy_enabled": True,
    "side_right_rebuy_margin": 15.0,
    # D7 2026-11-25 / 2026-12-02: time-of-day release ramp on the MS-derived
    # target. Every number is a FRACTION of that target (0.70 = 70%), not a
    # percentage. Bull has ONE cell since 2026-12-02 (owner: bull/bear is decided
    # by net inflow + volume, NOT by the clock), and it is >1 on purpose: the
    # ramp multiplies OUTSIDE min(MS*TM, ceiling), so 1.15 may reach 115% of
    # total assets (still bounded by available cash). Bear keeps am/pm/full.
    "side_ramp_enabled": True,
    "side_ramp_bull": 1.15,
    "side_ramp_bull_max": 1.50,
    "side_ramp_bear_am": 0.35,
    "side_ramp_bear_pm": 0.50,
    "side_ramp_pm_check_at": "13:00",
    "side_ramp_full_at": "14:00",
    # -- SECTOR-FACTOR-20261208 (stock group, 7th factor) ---------------------
    # Declared here, NOT used as a runtime fallback: the carrier reads the baked
    # PARAMS and _sz_p raises KeyError on a missing key. Registration matters for
    # three generation-time things: g9's declared list (SIZING_PARAM_KEYS),
    # defaults_table_drift() comparing these against Go, and resolve_extras()
    # filling a missing key -- which is why `--emit-derived-keys` must prove the
    # Go side actually owns them (see the plan, section 5.4).
    "sector_factor_enabled": True,    # factory ON since 2026-12-09 (owner ruling); same as Go
    "sector_factor_amp": 0.30,        # same as config.CarrierSectorFactorAmp()
    # -- B2 ADD-LOSS-GUARD (2026-12-18): default off = old behaviour --------
    "add_loss_guard_enabled": False,
    "add_loss_guard_loss_pct": 0.0,
}

SIZING_PARAM_KEYS = sorted(SIZING_DEFAULTS)

# What this module exposes as a JUDGEMENT leg: a callable the carrier may ask
# "how big / allowed at all", which never produces a signal kind of its own.
# Declared here (not hardcoded in the builder) for the same reason the *_PARAM_KEYS
# lists are: the carrier must be able to prove the leg arrived. The builder bakes
# each name below into _PORTED_LEGS and gate g7e refuses to publish while any
# declared leg is not actually callable in the artifact -- "inlined but nobody can
# reach it" is exactly the shape AGENTS still lists as a NOT DONE item.
JUDGEMENT_LEGS = ["sizing_readout"]

# Every ctx key this chain reads. Declared rather than discovered: the carriers
# (qmt_gateway/local_executor.py Executor.context_for and
# qmt_gateway/qmt_internal_strategy.py build_context) assemble a PER-SYMBOL flat
# context, while the sizing chain needs the account view too -- total assets,
# the held book, the pending buys and the T legs. Whoever builds the ctx must
# add those; a key left out does not default to zero, it abstains (and the
# blind-spot cap then decides whether that costs the whole day's exposure).
SIZING_CTX_KEYS = [
    # market readings
    "emotion_phase", "limit_up_count", "ladder_height", "market_state",
    "regime", "risk_tier", "index_change_pct", "index_source", "index_stale",
    "advancers", "decliners", "breadth_unknown", "macro_events", "holiday",
    # BOX-SIZING-MARKET 2026-11-23: the cloud MarketScale as a ceiling (the box
    # may compute its own index change, but never exceed the decision host, and
    # it gives up a margin). Absent = no ceiling clamp (the local executor leg,
    # which does not build this key).
    "market_scale_ceiling",
    # broken_board_ratio is deliberately NOT read here: the Go phase ladder in
    # production use is the pool variant, which consumes the limit-up count and
    # the ladder height only (internal/data/emotion.go:99-133).
    # account view (not in the per-symbol carrier context)
    "total_asset", "equity", "positions_live", "pending_buys",
    "t_buy_leg_value", "t_sell_leg_value", "available_cash", "daily_buy_total",
    # Golden-pit release reads this round's HH:MM; absent means no release.
    "hhmm",
    "equity_drawdown", "window_stop_losses", "stop_loss_offset_pct",
    "base_stop_loss_pct",
    # concentration buckets, baked by whoever can resolve sectors (this box has
    # no sector list and no index weights)
    "industry_known", "industry_value", "stock_value", "cluster_set",
    "cluster_value",
    # per-stock readings
    "quality_weight", "confidence", "atr", "price", "last_price", "d1_blocked",
    "flow_ratio_5d", "flow_ratio_today",
    # B2 ADD-LOSS-GUARD (2026-12-18): cost basis + per-round switch
    "position_cost", "add_loss_guard_enabled",
    # SECTOR-FACTOR 2026-12-08: the per-stock quadrant state (offense/overheat/
    # latent/retreat). Declared so a forgotten build_context wiring is visible
    # instead of silently abstaining forever.
    "sector_state",
    # per-round switches (absent = the baked default)
    "sizing_enabled", "shadow", "t_enabled", "emotion_enabled",
    "market_state_enabled", "red_block_new_buy", "holiday_block_new",
    "flow_factor_enabled", "sl_offset_risk_budget_keep",
    "t_regime_gate_enabled", "market_state_age_sec",
    # SIDE-POLICY: runtime snapshot + intent-specific strategic target multiplier
    "day", "now_ts", "side_target_multiplier",
    # D7: the release factor injected by _sizing_view (strategic target only)
    "side_time_ramp",
    # PATTERN-TPOOL 2026-12-04: category-only flag (may this order use T-pool money) plus
    # the pre-exemption ramp (the pool is account-level, so it must not follow the signal's
    # exemption bump). Both are injected by qmt_internal_strategy.sizing_cap.
    "pattern_pool_exempt", "side_time_ramp_raw",
]

# Signal kinds registered for the counter-remark idempotency check. This module
# deliberately owns NONE: the sizing chain never emits an order intent of its
# own -- it decides how big somebody else's order may be, so there is no short
# code to stamp on an order remark and nothing for the broker's own order table to
# deduplicate against. A kind here would be an invented rule, not a ported one.
RULES = {}


# ---------------------------------------------------------------------------
# lookup helpers
# ---------------------------------------------------------------------------

def _sz_p(params, key):
    """A knob is never defaulted here: a missing key is a build error, not a
    silent fallback to an in-file number."""
    if key not in params:
        raise KeyError("sizing_param_missing:%s" % key)
    return params[key]


def _sz_flag(params, ctx, ctx_key, param_key):
    """Tri-state switch: this round's ctx wins, otherwise the baked default.
    `None` in the ctx means "the assembler had no opinion", not "off"."""
    value = (ctx or {}).get(ctx_key)
    if value is None:
        return bool(_sz_p(params, param_key))
    return bool(value)


def _sz_num(value):
    """A reading, or None. NaN/inf are the Go side's abstention markers and
    are folded into the same None here (sizing.go:294, :828)."""
    if isinstance(value, bool):
        return None
    if not isinstance(value, (int, float)):
        return None
    number = float(value)
    if number != number:  # NaN is never equal to itself
        return None
    if number == SZ_NO_CAP or number == -SZ_NO_CAP:
        return None
    return number


def _sz_clamp(value, lo, hi):
    """Go clampF: a reversed range is swapped, never trusted
    (internal/signalctl/sizing.go:905-916)."""
    if lo > hi:
        lo, hi = hi, lo
    if value < lo:
        return lo
    if value > hi:
        return hi
    return value


def _sz_get(table, key, absent):
    """Map lookup with an explicit 'not there' marker (Go's `, ok` idiom)."""
    try:
        return table[key]
    except (KeyError, TypeError):
        return absent


def _sz_phase_code(params, value):
    """Accept either the ASCII code or the Chinese phase label."""
    if value is None:
        return None
    text = str(value).strip()
    if not text:
        return None
    labels = _sz_p(params, "emotion_phase_labels")
    if text in labels:
        return text
    for code, label in labels.items():
        if text == label:
            return code
    return None


def _sz_read(ctx, key):
    """One ctx reading as a plain number or None (decline, never zero)."""
    return _sz_num((ctx or {}).get(key))


# ---------------------------------------------------------------------------
# group aggregation
# ---------------------------------------------------------------------------

def _sz_power_mean(values, power):
    """((sum v^p)/n)^(1/p); p == 0 degenerates into the geometric mean; an
    empty set is neutral. Go: internal/signalctl/sizing.go:356-372."""
    if not values:
        return SZ_NEUTRAL
    if power == SZ_ABSTAIN:
        product = SZ_NEUTRAL
        for value in values:
            product = product * value
        return product ** (SZ_NEUTRAL / len(values))
    total = SZ_NEUTRAL * SZ_ABSTAIN
    for value in values:
        total = total + value ** power
    return (total / len(values)) ** (SZ_NEUTRAL / power)


def _sz_group_value(factors, power, floor):
    """Power mean over the factors that did not abstain, then lift to the
    group floor. An all-abstain group is neutral, not zero
    (internal/signalctl/sizing.go:378-407)."""
    values = [v for v in factors if v is not None and v > SZ_ABSTAIN]
    if not values:
        return SZ_NEUTRAL
    aggregated = _sz_power_mean(values, power)
    if floor > SZ_ABSTAIN and aggregated < floor:
        return floor
    return aggregated


def _sz_product(factors):
    """Legacy "product" mode: weight factors multiply, abstentions drop out
    (internal/signalctl/sizing.go:182-218)."""
    result = SZ_NEUTRAL
    for value in factors:
        if value is None or value <= SZ_ABSTAIN:
            continue
        result = result * value
    return result


def _sz_clamp_group(value, account_cap, params):
    """Account cap first (it only constrains downward), then [Floor, Cap].
    Go: internal/signalctl/sizing.go:270-275."""
    if value > account_cap:
        value = account_cap
    return _sz_clamp(value, _sz_p(params, "scale_floor"), _sz_p(params, "scale_cap"))


def _sz_aggregate(factors, params, group_floor):
    """One group, both modes: power_mean aggregation or the legacy product.

    The group floor arrives as a VALUE: every knob this chain reads then shows
    up exactly once as a literal `_p(params, "...")` at its call site, which is
    what lets the "declared or not" lock see it. A key name passed around as a
    string hides the read from that scan.
    """
    if _sz_p(params, "sizing_mode") == "power_mean":
        return _sz_group_value(factors, _sz_p(params, "power_p"), group_floor)
    return _sz_product(factors)


# ---------------------------------------------------------------------------
# market-group factors (internal/signalctl/sizing.go:653-860)
# ---------------------------------------------------------------------------

def _sz_emotion_factor(params, code):
    """Money weight per sentiment phase. Ice is a hard block handled elsewhere
    and abstains here; an unknown phase abstains -- never neutral
    (sizing.go:653-661)."""
    if not code or code == PHASE_ICE:
        return None
    scales = _sz_p(params, "emotion_scales")
    value = _sz_num(_sz_get(scales, code, None))
    if value is None:
        return None
    return value


def _sz_state_factor(params, state):
    """Discrete market-state weight only. MaxPosPct is deliberately NOT
    multiplied in: it derives from the same state machine, so using both would
    penalise one risk twice (sizing.go:667-675, regime.go:46-48)."""
    if not state:
        return None
    return _sz_num(_sz_get(_sz_p(params, "state_scales"), str(state).strip(), None))


def _sz_tier_factor(params, tier):
    """Risk tier weight. An empty tier is a known-neutral reading; Red falls
    back to the baked default, an explicit 0/negative abstains
    (sizing.go:681-698)."""
    tier = (tier or "").strip()
    scales = _sz_p(params, "tier_scales")
    if tier == "Red":
        value = _sz_num(_sz_get(scales, "Red", None))
        if value is None or value <= SZ_ABSTAIN:
            return _sz_p(params, "tier_red_default")
        return value
    if tier == "Yellow":
        return _sz_num(_sz_get(scales, "Yellow", None))
    return SZ_NEUTRAL


def _sz_index_factor(params, change_pct):
    """Index move -> money weight over two fixed bands whose SCALE is
    configurable. A missing reading abstains AND is a key blind spot
    (sizing.go:802-814)."""
    if change_pct is None:
        return None
    bands = _sz_p(params, "index_bands")
    scales = _sz_p(params, "index_scales")
    if change_pct >= bands["shallow"]:
        return _sz_num(scales["shallow"])
    if change_pct > bands["deep"]:
        return _sz_num(scales["mid"])
    return _sz_num(scales["deep"])


def breadth_up_ratio(params, ctx):
    """Advance ratio in (0, 1] from the advancer/decliner counts, or None when
    the tape is unknown. `breadth_unknown` is an explicit statement that the
    count could not be taken -- it must not be read as 'breadth is fine'."""
    ctx = ctx or {}
    if ctx.get("breadth_unknown"):
        return None
    advancers = _sz_num(ctx.get("advancers"))
    decliners = _sz_num(ctx.get("decliners"))
    if advancers is None or decliners is None:
        return None
    total = advancers + decliners
    if total <= SZ_ABSTAIN:
        return None
    return advancers / total


def _sz_breadth_factor(params, up_ratio):
    """Breadth bands (sizing.go:828-860). A MISSING reading takes a small
    haircut instead of abstaining -- owner ruling 2026-10-21 -- while a known
    zero (a flat tape with nobody advancing) is a legal reading that lands in
    the lowest band. The Go side abstains on 0 because its float cannot tell
    'not assembled' apart from 'everything down'; here the ctx has an explicit
    unknown flag, so 0 is read as what it says."""
    bands = _sz_p(params, "breadth_bands")
    scales = _sz_p(params, "breadth_scales")
    if up_ratio is None:
        haircut = _sz_num(_sz_p(params, "breadth_missing_scale"))
        if haircut is None or haircut <= SZ_ABSTAIN:
            return _sz_num(_sz_p(params, "breadth_missing_default"))
        return haircut
    if up_ratio < bands["low"]:
        return _sz_num(scales["low"])
    if up_ratio < bands["mid"]:
        return _sz_num(scales["mid"])
    return _sz_num(scales["high"])


def _sz_macro_window_factor(params, events):
    """Strictest in-window macro event; no event -> abstain (sizing.go:702-717)."""
    scales = _sz_p(params, "macro_window_scales")
    worst = None
    for event in events or []:
        if not isinstance(event, dict) or not event.get("in_window"):
            continue
        value = _sz_num(_sz_get(scales, str(event.get("impact") or ""), None))
        if value is None or value <= SZ_ABSTAIN:
            continue
        if worst is None or value < worst:
            worst = value
    return worst


def _sz_macro_lead_factor(params, events):
    """Forward-looking pull-back by TRADING-day distance (natural days across a
    holiday would count an 8-day break as eight sessions, sizing.go:728-750)."""
    days = _sz_p(params, "macro_lead_days")
    curve = _sz_p(params, "macro_lead_curve")
    worst = None
    for event in events or []:
        if not isinstance(event, dict):
            continue
        distance = event.get("days_to_event")
        if not isinstance(distance, int) or isinstance(distance, bool):
            continue
        value = None
        if distance == SZ_ABSTAIN:
            value = _sz_num(_sz_p(params, "macro_event_day_scale"))
        elif SZ_ABSTAIN < distance <= days:
            index = days - distance
            if SZ_ABSTAIN <= index < len(curve):
                value = _sz_num(curve[index])
        if value is None or value <= SZ_ABSTAIN:
            continue
        if worst is None or value < worst:
            worst = value
    return worst


def _sz_holiday_factor(params, holiday):
    """Pre-holiday de-rating. An unloaded calendar ABSTAINS -- treating
    'unknown' as an ordinary day is exactly the fail-open this chain refuses
    (sizing.go:762-793)."""
    if not isinstance(holiday, dict) or not holiday.get("calendar_loaded"):
        return None
    pre = holiday.get("pre_holiday_n")
    closed = holiday.get("closed_run")
    if not isinstance(pre, int) or isinstance(pre, bool):
        return None
    if not isinstance(closed, int) or isinstance(closed, bool):
        return None
    if pre <= SZ_ABSTAIN:
        return SZ_NEUTRAL
    key = None
    if closed >= _sz_p(params, "holiday_long_closed_run"):
        if pre <= _sz_p(params, "holiday_long_pre_max"):
            key = "long%d" % pre
    elif closed >= _sz_p(params, "holiday_small_closed_run"):
        if pre <= _sz_p(params, "holiday_small_pre_max"):
            key = "small%d" % pre
    elif closed == _sz_p(params, "holiday_weekend_closed_run"):
        if pre <= _sz_p(params, "holiday_weekend_pre_max"):
            key = "weekend"
    if key is None:
        return SZ_NEUTRAL
    return _sz_num(_sz_get(_sz_p(params, "holiday_scales"), key, SZ_NEUTRAL))


def _sz_drawdown_cap(params, drawdown):
    """pysystemtrade risk_overlay shape: mult = limit / max(limit, drawdown).
    Disabled or unknown -> abstain (sizing.go:864-873)."""
    limit = _sz_num(_sz_p(params, "max_drawdown_pct"))
    if limit is None or limit <= SZ_ABSTAIN or drawdown is None or drawdown <= SZ_ABSTAIN:
        return None
    if drawdown <= limit:
        return SZ_NEUTRAL
    return limit / drawdown


def _sz_risk_budget_cap(params, ctx, offset_pct, base_stop_pct):
    """Loosening a stop from 6% to 9% inflates one order's worst loss by half,
    so the position shrinks by 6/9. Tightening never buys extra size -- the
    factor is only ever applied downward, and equals SZ_NEUTRAL it abstains
    (sizing.go:886-902)."""
    if not _sz_flag(params, ctx, "sl_offset_risk_budget_keep", "sl_offset_risk_budget_keep"):
        return None
    if offset_pct is None or offset_pct <= SZ_ABSTAIN:
        return None
    if base_stop_pct is None or base_stop_pct <= SZ_ABSTAIN:
        return None
    effective = base_stop_pct + offset_pct
    if effective <= SZ_ABSTAIN:
        return None
    scale = base_stop_pct / effective
    if scale >= SZ_NEUTRAL:
        return None
    return scale


# ---------------------------------------------------------------------------
# stock-group factors
# ---------------------------------------------------------------------------

def _sz_quality_factor(params, weight):
    """Per-signal quality weight resolved upstream; <=0 (unresolved) abstains,
    and the range is re-clamped against a wild config (sizing.go:606-611)."""
    if weight is None or weight <= SZ_ABSTAIN:
        return None
    lo, hi = _sz_p(params, "quality_weight_clamp")
    return _sz_clamp(weight, lo, hi)


def _sz_kelly_factor(params, confidence):
    """Fractional Kelly on the signal's probability. Below the edge threshold
    it is a fixed small scale, NOT zero -- 'low confidence' still trades, just
    smaller. An unavailable confidence abstains (sizing.go:619-634)."""
    if confidence is None or confidence <= SZ_ABSTAIN:
        return None
    if confidence < _sz_p(params, "kelly_min_prob"):
        return _sz_p(params, "kelly_no_edge")
    edge = _sz_clamp(_sz_edge_raw(confidence), SZ_ABSTAIN, SZ_NEUTRAL)
    lo, hi = _sz_p(params, "kelly_clamp")
    value = _sz_p(params, "kelly_no_edge") + (
        _sz_p(params, "kelly_lambda") * edge * _sz_p(params, "kelly_edge_gain"))
    return _sz_clamp(value, lo, hi)


def _sz_edge_raw(confidence):
    """Kelly edge = 2p - 1, written as an addition so the helper bodies carry
    no numeric literal of their own (the doubling is the formula, not a
    threshold)."""
    return confidence + confidence - SZ_NEUTRAL


def _sz_vol_factor(params, atr, price):
    """Volatility targeting from the ATR already carried on the signal
    (sizing.go:640-649)."""
    if atr is None or price is None:
        return None
    if atr <= SZ_ABSTAIN or price <= SZ_ABSTAIN:
        return None
    atr_pct = atr / price * SZ_CENTS
    if atr_pct <= SZ_ABSTAIN:
        return None
    lo, hi = _sz_p(params, "vol_clamp")
    return _sz_clamp(_sz_p(params, "vol_target_pct") / atr_pct, lo, hi)


def _sz_llm_factor(params, blocked):
    """A per-stock LLM bearish hit scales the order; no hit abstains (the
    tier>=Yellow case is already a hard block, sizing.go:818-823)."""
    if not blocked:
        return None
    return _sz_num(_sz_p(params, "llm_bearish_scale"))


def _sz_flow_band(params, ratio):
    """Net-inflow ratio (%) -> band key. Zero means 'unresolved' on the Go
    side, so it abstains; the band edges are inclusive in the favourable
    direction (sizing_flow / flow_factor.go:52-68)."""
    if ratio is None or ratio == SZ_ABSTAIN:
        return None
    bands = _sz_p(params, "flow_bands")
    if ratio >= bands["strong_in_pct"]:
        return "strong_in"
    if ratio >= bands["mild_in_pct"]:
        return "mild_in"
    if ratio > bands["mild_out_pct"]:
        return "neutral"
    if ratio > bands["strong_out_pct"]:
        return "mild_out"
    return "strong_out"


def _sz_flow_factor(params, ctx, ratio, scales):
    """One net-inflow dimension; anything unresolved abstains
    (flow_factor.go:88-113)."""
    if not _sz_flag(params, ctx, "flow_factor_enabled", "flow_factor_enabled"):
        return None
    band = _sz_flow_band(params, ratio)
    if band is None:
        return None
    value = _sz_num(_sz_get(scales, band, SZ_NEUTRAL))
    if value is None or value <= SZ_ABSTAIN:
        return None
    return value


def _sz_sector_factor(params, ctx):
    """Sector quadrant factor. Returns None (abstain) unless BOTH the switch is on
    and the ctx carries a known state.

    Deliberately reads ONLY the discrete state -- never `rps20`. rps20 is a
    momentum percentile and the strategies already score momentum; feeding it
    here would count the same signal twice (see the Go twin,
    internal/signalctl/sector_factor.go).
    """
    if not _sz_p(params, "sector_factor_enabled"):
        return None                      # switch off = abstain, NOT 1.0
    delta = _sz_sector_delta(ctx.get("sector_state"))   # unknown/empty -> None
    if delta is None:
        return None                      # missing data = abstain, NOT 0
    amp = _sz_p(params, "sector_factor_amp")
    amp = min(max(float(amp), SZ_SECTOR_AMP_FLOOR), SZ_SECTOR_AMP_CEIL)
    return min(max(SZ_NEUTRAL + amp * delta, SZ_NEUTRAL - amp),
               SZ_NEUTRAL + amp)


# The one table. Same as Go's SectorQuadrantDeltaOf(); two copies of one table
# are tolerable only because a gate asserts they agree (verify_changes section
# 323). Kept as a module constant (not a dict literal inside the function) so the
# artifact's privileged-call gate can review the receiver statically.
SZ_SECTOR_DELTAS = {"offense": 1.0, "overheat": 0.3, "latent": 0.0,
                    "retreat": -1.0}


def _sz_sector_delta(state):
    """offense/overheat/latent/retreat -> delta; anything else -> None."""
    return SZ_SECTOR_DELTAS.get(str(state or ""))


# ---------------------------------------------------------------------------
# hard blocks and the blind spot
# ---------------------------------------------------------------------------

def _sz_long_holiday_last_day(params, holiday):
    """Go sizing.go:754-756: calendar loaded, a break of at least the long
    threshold, and the last session before it."""
    if not isinstance(holiday, dict) or not holiday.get("calendar_loaded"):
        return False
    closed = holiday.get("closed_run")
    pre = holiday.get("pre_holiday_n")
    if not isinstance(closed, int) or isinstance(closed, bool):
        return False
    if not isinstance(pre, int) or isinstance(pre, bool):
        return False
    return closed >= _sz_p(params, "holiday_long_closed_run") and pre == SZ_NEUTRAL


def buy_hard_block(params, ctx):
    """(blocked, reason). A hit downgrades the buy outright instead of scaling
    it -- no double penalty (internal/signalctl/sizing.go:481-506)."""
    ctx = ctx or {}
    if _sz_phase_code(params, ctx.get("emotion_phase")) == PHASE_ICE:
        return True, "emotion_ice"
    tier = (ctx.get("risk_tier") or "").strip()
    if tier == "Red" and _sz_flag(params, ctx, "red_block_new_buy", "red_block_new_buy"):
        return True, "red_tier_blocks_new_buy"
    if ctx.get("d1_blocked") and tier in ("Yellow", "Red"):
        return True, "d1_bearish_with_tier_at_least_yellow"
    guard = _sz_num(_sz_p(params, "stoploss_guard_count"))
    stops = ctx.get("window_stop_losses")
    if guard is not None and guard > SZ_ABSTAIN and isinstance(stops, int) \
            and not isinstance(stops, bool) and stops >= guard:
        return True, "stoploss_guard"
    if _sz_flag(params, ctx, "holiday_block_new", "holiday_block_new") \
            and _sz_long_holiday_last_day(params, ctx.get("holiday")):
        return True, "long_holiday_last_day"
    return False, ""


def key_missing_dims(params, ctx):
    """Which key readings are absent -- ordered, stable, and only for
    dimensions that were switched ON. A deliberately disabled dimension is not
    a blind spot (otherwise turning the state machine off would park the
    account at 50% forever); breadth is not in this set at all because it
    carries its own haircut.
    Go: internal/signalctl/sizing.go:285-315."""
    ctx = ctx or {}
    dims = []
    if _sz_flag(params, ctx, "market_state_enabled", "market_state_enabled"):
        if not (ctx.get("market_state") or ctx.get("regime")):
            dims.append(DIM_MARKET_STATE)
    if _sz_flag(params, ctx, "emotion_enabled", "emotion_enabled"):
        if emotion_phase(params, ctx) is None:
            dims.append(DIM_EMOTION_PHASE)
    if _sz_read(ctx, "index_change_pct") is None:
        dims.append(DIM_INDEX_CHANGE)
    return dims


def apply_missing_key_cap(params, ctx, target_scale, missing_dims):
    """(capped_scale, capped_bool). Any key reading missing => the target is
    capped, because abstaining factors push the aggregate toward 1.0 and in the
    target model 1.0 means fully invested -- a data blind spot would otherwise
    be MORE aggressive than a bear tape. Go: sizing.go:277-315."""
    if not missing_dims:
        return target_scale, False
    cap = _sz_p(params, "missing_key_target_cap")
    if target_scale > cap:
        return cap, True
    return target_scale, True


# ---------------------------------------------------------------------------
# sentiment phase (internal/data/emotion.go:99-133 + :166-189)
# ---------------------------------------------------------------------------

def _sz_phase_from_pool(params, limit_up, ladder):
    """The six-phase ladder, branch order copied verbatim from
    DetectEmotionPhaseV2. An empty pool is a documented conservative 'start',
    not an ice reading; a MISSING count is not a reading at all and is handled
    by the caller as an abstention."""
    if limit_up is None or ladder is None:
        return None
    if limit_up <= SZ_ABSTAIN:
        return PHASE_START
    if limit_up >= _sz_p(params, "emo_climax_limitup_min") and \
            ladder >= _sz_p(params, "emo_climax_board_min"):
        return PHASE_CLIMAX
    if limit_up >= _sz_p(params, "emo_ferment_limitup_min") and \
            limit_up <= _sz_p(params, "emo_ferment_limitup_max") and \
            ladder <= _sz_p(params, "emo_ferment_board_max"):
        return PHASE_FERMENT
    if limit_up >= _sz_p(params, "emo_start_limitup_min") and \
            limit_up <= _sz_p(params, "emo_start_limitup_max") and \
            ladder <= _sz_p(params, "emo_start_board_max"):
        return PHASE_START
    if limit_up <= _sz_p(params, "emo_ice_limitup_max") and \
            ladder <= _sz_p(params, "emo_ice_board_max"):
        return PHASE_ICE
    if limit_up <= _sz_p(params, "emo_retreat_limitup_max") and \
            ladder <= _sz_p(params, "emo_retreat_board_max"):
        return PHASE_RETREAT
    if limit_up < _sz_p(params, "emo_diverge_limitup_drop") and \
            ladder < _sz_p(params, "emo_diverge_board_drop"):
        return PHASE_DIVERGENCE
    return PHASE_START


def _sz_phase_breadth_correction(params, phase, advancers, decliners):
    """ONE-WAY correction from the real advance/decline counts: a failed fetch
    (no counts) returns the phase untouched, a configured-but-reversed pair
    falls back to the larger value, and a warm phase is never warmed further.
    Go: internal/data/emotion.go:166-189."""
    if phase is None:
        return None
    if advancers is None or decliners is None:
        return phase
    total = advancers + decliners
    if total <= SZ_ABSTAIN:
        return phase
    ice = _sz_num(_sz_p(params, "emo_breadth_ice_down_ratio"))
    retreat = _sz_num(_sz_p(params, "emo_breadth_retreat_down_ratio"))
    if (ice is None or ice <= SZ_ABSTAIN) and (retreat is None or retreat <= SZ_ABSTAIN):
        return phase
    if ice is not None and retreat is not None and SZ_ABSTAIN < ice < retreat:
        ice, retreat = retreat, ice
    down_ratio = decliners / total
    if ice is not None and ice > SZ_ABSTAIN and down_ratio >= ice:
        return PHASE_ICE
    if retreat is not None and retreat > SZ_ABSTAIN and down_ratio >= retreat:
        if PHASE_SEVERITY.get(phase, SZ_ABSTAIN) < PHASE_SEVERITY[PHASE_RETREAT]:
            return PHASE_RETREAT
    return phase


def emotion_phase(params, ctx):
    """This round's sentiment phase as an ASCII code, or None (= no reading).

    An explicit ctx["emotion_phase"] (baked/forwarded from the decision brain)
    wins; otherwise the phase is computed from the readings the sandbox CAN
    take -- limit-up count, ladder height, and the advance/decline counts used
    only as a one-way correction. The broken-board ratio is deliberately not
    consumed here: the Go phase in production use is the POOL variant, which
    reads limit-up count and ladder height only (emotion.go:99-133); the blast
    rate feeds the older snapshot variant (emotion.go:17-74), and mixing the
    two would silently change which ladder this box runs.
        A phase string this box cannot map (neither the ASCII code nor the baked
    label) is reported as NO reading, which the blind-spot cap then treats as a
    missing emotion dimension. The Go side would only abstain that one factor
    (an empty phase is what it counts as missing). This is the conservative
    direction -- an unmappable label stops the whole day's exposure growth
    instead of silently pricing it as if emotion were not in play -- and it is
    recorded here rather than hidden because the two readings differ.
    """
    explicit = _sz_phase_code(params, ctx.get("emotion_phase"))
    if explicit is not None:
        return explicit
    raw = ctx.get("limit_up_count")
    ladder = ctx.get("ladder_height")
    if isinstance(raw, bool) or isinstance(ladder, bool):
        return None
    limit_up = _sz_num(raw)
    ladder = _sz_num(ladder)
    phase = _sz_phase_from_pool(params, limit_up, ladder)
    if phase is None:
        return None
    return _sz_phase_breadth_correction(
        params, phase, _sz_num(ctx.get("advancers")), _sz_num(ctx.get("decliners")))


# ---------------------------------------------------------------------------
# public sizing entries
# ---------------------------------------------------------------------------

def market_factors(params, ctx):
    """The market group's factor values, in Go's order. Exported so a caller can
    show which leg fired. A None entry (or one <= SZ_ABSTAIN) abstains: it is
    neither zero nor neutral in the aggregation
    (internal/signalctl/sizing.go:202-218, :413-422)."""
    ctx = ctx or {}
    return [
        _sz_emotion_factor(params, emotion_phase(params, ctx)),
        _sz_state_factor(params, ctx.get("market_state") or ctx.get("regime")),
        _sz_tier_factor(params, ctx.get("risk_tier")),
        _sz_macro_window_factor(params, ctx.get("macro_events")),
        _sz_macro_lead_factor(params, ctx.get("macro_events")),
        _sz_holiday_factor(params, ctx.get("holiday")),
        _sz_index_factor(params, _sz_read(ctx, "index_change_pct")),
        _sz_breadth_factor(params, breadth_up_ratio(params, ctx)),
    ]


def stock_factors(params, ctx):
    """The stock group's factor values, in Go's order -- 'how big should THIS
    one order be'. No account-level cap belongs in here
    (internal/signalctl/sizing.go:202-218, :423-431)."""
    ctx = ctx or {}
    return [
        _sz_quality_factor(params, _sz_read(ctx, "quality_weight")),
        _sz_kelly_factor(params, _sz_read(ctx, "confidence")),
        _sz_vol_factor(params, _sz_read(ctx, "atr"),
                       _sz_read(ctx, "price") or _sz_read(ctx, "last_price")),
        _sz_llm_factor(params, ctx.get("d1_blocked")),
        _sz_flow_factor(params, ctx, _sz_read(ctx, "flow_ratio_5d"),
                        _sz_p(params, "flow_5d_scales")),
        _sz_flow_factor(params, ctx, _sz_read(ctx, "flow_ratio_today"),
                        _sz_p(params, "flow_today_scales")),
        # SECTOR-FACTOR 2026-12-08: the 7th factor (sector quadrant). It only
        # yields a value when the switch is on and the state is known, else None
        # (abstain) -- see _sz_sector_factor.
        _sz_sector_factor(params, ctx),
    ]


def market_factor(params, ctx):
    """MarketFactor = the pure market group aggregate, clamped to [Floor, Cap]
    and capped by the blind-spot rule. It never folds in an account cap
    (drawdown / risk budget) and never sees market_scale_ceiling.

    Returns (scale, missing_dims).
    """
    blocked, _reason = buy_hard_block(params, ctx)
    if blocked:
        return _sz_p(params, "scale_floor"), []
    aggregate = _sz_aggregate(market_factors(params, ctx), params,
                              _sz_p(params, "group_floor_market"))
    pure = _sz_clamp_group(aggregate, SZ_NO_CAP, params)
    dims = key_missing_dims(params, ctx)
    scale, _hit = apply_missing_key_cap(params, ctx, pure, dims)
    return scale, dims


def account_scale(params, ctx):
    """AccountScale = the drawdown cap only: limit/dd when dd > limit, 1.0
    when inside the limit, None when disabled or the reading is unavailable.
    Diagnostic/readout only; it never multiplies any sizing formula."""
    return _sz_drawdown_cap(params, _sz_read(ctx, "equity_drawdown"))


def market_scale(params, ctx):
    """Effective MarketScale = the market group aggregate with the risk-budget
    cap folded in, clamped to [Floor, Cap], blind-spot capped, then clamped by
    the cloud ceiling. Drawdown never enters this value.

    Returns (scale, missing_dims). missing_dims is the machine-readable list
    the Go side exports for the same reason the bool alone was not enough: the
    bool answers 'capped?', the list answers 'go check what'
    (internal/signalctl/sizing.go:61-67).
    """
    blocked, _reason = buy_hard_block(params, ctx)
    if blocked:
        # Go returns before the key cap here (sizing.go:165-170): the account
        # still needs a readable number for the T quota, and the buy itself is
        # already refused, so no second penalty is stacked.
        return _sz_p(params, "scale_floor"), []
    aggregate = _sz_aggregate(market_factors(params, ctx), params,
                              _sz_p(params, "group_floor_market"))
    cap = _sz_risk_budget_cap(params, ctx, _sz_read(ctx, "stop_loss_offset_pct"),
                              _sz_read(ctx, "base_stop_loss_pct"))
    capped = _sz_clamp_group(aggregate, cap if cap is not None else SZ_NO_CAP, params)
    dims = key_missing_dims(params, ctx)
    scale, _hit = apply_missing_key_cap(params, ctx, capped, dims)
    # BOX-SIZING-MARKET 2026-11-23: the box may now compute index_change_pct
    # itself, but it must never exceed the decision host (minus the baked
    # margin). Absent ceiling (the local executor leg) -> no clamp, today's
    # behaviour. The blind-spot cap already ran above, so this only ever makes
    # the result MORE conservative.
    ceiling = _sz_read(ctx, "market_scale_ceiling")
    if ceiling is not None and scale > ceiling:
        scale = ceiling
    return scale, dims


def stock_scale(params, ctx):
    """StockScale -- this order's size only, never the account target. It is
    clamped with the same [Floor, Cap] but WITHOUT the account caps: an equity
    drawdown is not a property of one name (sizing.go:260, :266-275).

    Returns (scale, missing_dims) where missing_dims lists the stock-group
    readings that abstained. Those are informational only: none of them feeds
    the blind-spot cap, which is about market readings (sizing.go:277-284).
    """
    factors = stock_factors(params, ctx)
    aggregate = _sz_aggregate(factors, params, _sz_p(params, "group_floor_stock"))
    scale = _sz_clamp_group(aggregate, SZ_NO_CAP, params)
    names = ["quality", "confidence", "volatility", "llm_bearish",
             "flow_5d", "flow_today", "sector"]
    missing = [name for name, value in zip(names, factors)
               if value is None or value <= SZ_ABSTAIN]
    return scale, missing


def per_trade_pct(params, market, stock):
    """Effective per-trade share of total assets: lo + (hi - lo) x k, with
    k = MarketScale x StockScale, then hard-clamped into [lo, hi] and to the
    absolute half-account ceiling.

    Every normalisation step runs BEFORE the band comparison, because a
    band like lo=0.8/hi=0.9 would otherwise be judged legal and then clipped
    twice, making the result depend on the order of the checks -- the exact
    class of config bug this repo has been bitten by.
    Go: internal/signalctl/sizing.go:101-150 + the band normalisation in
    internal/engine/engine.go:1863-1871.
    """
    hard_max = _sz_p(params, "per_trade_hard_max")
    lo = _sz_p(params, "per_trade_position_pct")
    if lo <= SZ_ABSTAIN or lo > SZ_NEUTRAL:
        lo = _sz_p(params, "per_trade_default_lo")
    hi = _sz_p(params, "per_trade_position_max_pct")
    if hi <= SZ_ABSTAIN:
        hi = _sz_p(params, "per_trade_default_hi")
    lo = min(lo, hard_max)
    hi = min(hi, hard_max)
    if hi < lo:
        hi = lo
    k = _sz_clamp(market * stock, SZ_ABSTAIN, SZ_NEUTRAL)
    return _sz_clamp(lo + (hi - lo) * k, lo, hi)


def _sz_position_value(ctx):
    """(held_value, strategy_pending_value, t_buy_legs, t_sell_legs, ok).

    fail-closed on an unpriceable position: skipping it would understate the
    current exposure and overstate the remaining room -- 'half position, then
    one order fills the account' is exactly the defect the Go side pinned
    (internal/engine/engine.go:1713-1766, :1819-1826).
    """
    ctx = ctx or {}
    held = SZ_NEUTRAL * SZ_ABSTAIN
    for row in ctx.get("positions_live") or []:
        if not isinstance(row, dict):
            return None, None, None, None, False
        qty = _sz_num(row.get("qty"))
        if qty is None:
            qty = _sz_num(row.get("quantity"))
        if qty is None or qty <= SZ_ABSTAIN:
            continue
        price = _sz_num(row.get("price"))
        if price is None:
            price = _sz_num(row.get("cur_price"))
        if price is None:
            price = _sz_num(row.get("cost"))
        if price is None:
            price = _sz_num(row.get("cost_price"))
        if price is None or price <= SZ_ABSTAIN:
            return None, None, None, None, False
        held = held + qty * price
    pending = SZ_NEUTRAL * SZ_ABSTAIN
    for row in ctx.get("pending_buys") or []:
        if not isinstance(row, dict) or row.get("intraday_t"):
            continue
        qty = _sz_num(row.get("remain"))
        if qty is None:
            qty = _sz_num(row.get("qty"))
        price = _sz_num(row.get("price"))
        if qty is None or price is None:
            return None, None, None, None, False
        pending = pending + qty * price
    buy_legs = _sz_num(ctx.get("t_buy_leg_value"))
    sell_legs = _sz_num(ctx.get("t_sell_leg_value"))
    if buy_legs is None or sell_legs is None:
        return None, None, None, None, False
    return held, pending, buy_legs, sell_legs, True


def _side_disabled():
    return {"enabled": False, "mode": "legacy", "level": SZ_ABSTAIN, "allow_new": True,
            "allow_add": True, "target_multiplier": SZ_NEUTRAL,
            "left_weight": SZ_NEUTRAL, "right_weight": SZ_NEUTRAL,
            "latch_active": False, "reason": "side_policy_disabled"}


def _side_fail_closed(reason, params=None):
    return {"enabled": True, "mode": "bear", "level": SIDE_LEVEL_L1, "allow_new": False,
            "allow_add": True, "target_multiplier": SZ_NEUTRAL,
            "left_weight": SZ_NEUTRAL, "right_weight": SZ_NEUTRAL,
            "latch_active": False, "reason": reason}


def side_policy_state(params, ctx):
    """Decode the cloud side-policy snapshot; missing/corrupt enabled state fails closed."""
    enabled = params.get("side_policy_enabled")
    if not isinstance(enabled, bool):
        return _side_fail_closed("side_policy_bad_switch", params)
    if not enabled:
        return _side_disabled()
    raw = params.get("side_policy")
    if not isinstance(raw, dict):
        return _side_fail_closed("side_policy_missing", params)
    day = str(ctx.get("day") or "")
    if not day or not isinstance(raw.get("day"), str) or raw.get("day") != day:
        return _side_fail_closed("side_policy_stale_day", params)
    mode, level = raw.get("mode"), raw.get("level")
    level_max = {"bear": SIDE_LEVEL_BEAR_MAX, "bull": SIDE_LEVEL_BULL_MAX,
                 "range": SIDE_LEVEL_RANGE_MAX}
    if (not isinstance(mode, str) or mode not in level_max or isinstance(level, bool) or
            not isinstance(level, int) or level < SZ_ABSTAIN or level > level_max[mode]):
        return _side_fail_closed("side_policy_bad_enum", params)
    if not isinstance(raw.get("allow_new"), bool) or not isinstance(raw.get("allow_add"), bool):
        return _side_fail_closed("side_policy_bad_bool", params)
    latch = raw.get("latch")
    if latch is not None and (not isinstance(latch, dict) or
                              (latch.get("kind") not in (None, "no_new")) or
                              any(not isinstance(latch.get(key), str) for key in ("until", "reason")
                                  if latch.get(key) is not None)):
        return _side_fail_closed("side_policy_bad_latch", params)
    now = _sz_num(ctx.get("now_ts"))
    asof = _sz_num(raw.get("asof_ts"))
    target_multiplier = _sz_num(raw.get("target_multiplier"))
    left_weight = _sz_num(raw.get("left_weight"))
    right_weight = _sz_num(raw.get("right_weight"))
    latch_until = _sz_num(raw.get("latch_until_ts"))
    if None in (now, asof, target_multiplier, left_weight, right_weight, latch_until):
        return _side_fail_closed("side_policy_bad_value", params)
    st = dict(raw)
    st["enabled"] = True
    st["target_multiplier"] = target_multiplier
    st["left_weight"] = left_weight
    st["right_weight"] = right_weight
    st["latch_until_ts"] = latch_until
    st["latch_active"] = latch_until > now
    aggressive = (st.get("mode") == "bull" or target_multiplier > SZ_NEUTRAL or
                  left_weight > SZ_NEUTRAL or right_weight > SZ_NEUTRAL)
    if now < asof:
        return _side_fail_closed("side_policy_asof_invalid", params)
    if aggressive and now - asof > float(_sz_p(params, "side_policy_ttl_sec")):
        st.update({"mode": "bear", "level": SIDE_LEVEL_L1, "allow_new": False, "allow_add": True,
                   "target_multiplier": SZ_NEUTRAL, "left_weight": SZ_NEUTRAL,
                   "right_weight": SZ_NEUTRAL, "reason": "side_policy_stale"})
    if st.get("latch_active"):
        st["allow_new"] = False
        st["reason"] = "pm1300_latch"
    return st


def side_target_multiplier(params, ctx, intent):
    """Strategic target multiplier. After full_at the release only LIFTS, never
    cuts (owner 2026-12-02): a bear TM below 1 goes back to 1.0 (the original
    meaning of "14:00 no buy controls"), while a bull TM above 1 is KEPT --
    "bull may pierce the 14:00 TM neutralisation". Mirror of the Go accessors."""
    if intent in ("t_leg", "reduce"):
        return SZ_NEUTRAL
    st = side_policy_state(params, ctx)
    tm = float((st or {}).get("target_multiplier") or SZ_NEUTRAL)
    if side_buy_full_release(params, (ctx or {}).get("hhmm")):
        return tm if tm > SZ_NEUTRAL else SZ_NEUTRAL
    if not st.get("enabled"):
        return SZ_NEUTRAL
    return tm


# D7 2026-11-25: the time-of-day release table read through literal keys (the
# build gate's knob ledger greps for the literal reads, so a loop over a tuple
# would make all six keys look undeclared and unread).


def _ramp_clock_ok(s):
    """HH:MM only. String comparison is enough for ordering (zero padded), so no
    datetime import is needed inside the sandbox."""
    if not isinstance(s, str) or len(s) != SZ_CLOCK_LEN:
        return False
    hh, sep, mm = s.partition(":")
    if sep != ":" or len(hh) != SZ_CLOCK_DIGITS or len(mm) != SZ_CLOCK_DIGITS:
        return False
    if not (hh.isdigit() and mm.isdigit()):
        return False
    return int(hh) <= SZ_CLOCK_HOUR_MAX and int(mm) <= SZ_CLOCK_MINUTE_MAX


def _ramp_table(params):
    """The whole table or nothing -- never half of one.

    Every cell is a declared knob (SIZING_DEFAULTS owns the factory values, and a
    missing key is a build error by contract). One illegal cell drops the whole
    table back to 1.0, because a half-applied table would release more than the
    owner signed off while still looking plausible on the readout.
    """
    bull = _sz_num(_sz_p(params, "side_ramp_bull"))
    bull_max = _sz_num(_sz_p(params, "side_ramp_bull_max"))
    bear_am = _sz_num(_sz_p(params, "side_ramp_bear_am"))
    bear_pm = _sz_num(_sz_p(params, "side_ramp_bear_pm"))
    pm_check_at = _sz_p(params, "side_ramp_pm_check_at")
    full_at = _sz_p(params, "side_ramp_full_at")
    # Two ranges since 2026-12-02: bull must be >0 and <= its cap (1.15 is
    # deliberately above 1), while the two bear cells must still be <=1 (a
    # release may not exceed the full target). One bad cell drops the table.
    if bull is None or bull <= SZ_ABSTAIN:
        return None
    if bull_max is None or bull_max <= SZ_ABSTAIN or bull > bull_max:
        return None
    vals = []
    for v in (bear_am, bear_pm):
        if v is None or v <= SZ_ABSTAIN or v > SZ_NEUTRAL:
            return None
        vals.append(v)
    if not (_ramp_clock_ok(pm_check_at) and _ramp_clock_ok(full_at)):
        return None
    return tuple([bull] + vals) + (pm_check_at, full_at)


def side_time_ramp(params, st, hhmm, now_ts, intent="new"):
    """D7 time-of-day release factor (Go: internal/signalctl/side_policy.go SideTimeRamp).

    Returns ramp>0. Bull is ONE cell (1.15) independent of the clock, and it is
    deliberately above 1 (owner 2026-12-02: bull/bear comes from net inflow +
    volume, not from the clock), because the ramp multiplies OUTSIDE
    min(ms*tm, ceiling). Bear keeps the time bands and stays <=1. Any mode not in
    {bull,bear} -> 1.0 (range is where the T leg lives; D7 must never shrink it).
    T and reduce are neutral for the same reason side_target_multiplier is: they
    do not consume the strategic target.

    For bear, now >= full_at is unconditional 1.0 and does NOT consult the latch:
    the latch until and full_at are both 14:00 by design, so a bad 13:00 signal
    can only hold the target down for that one hour.
    """
    ramp, _src = _side_ramp_of(params, st, hhmm, intent)
    return ramp


def side_time_ramp_src(params, st, hhmm, now_ts, intent="new"):
    """Same value plus the cell name, for the cash_probe readout (ramp_src=...).

    Two functions instead of one tuple return keeps side_time_ramp's signature the
    one the plan and the Go side share.
    """
    _ramp, src = _side_ramp_of(params, st, hhmm, intent)
    return src


def side_buy_full_release(params, hhmm):
    """Owner 2026-12-01 golden-pit buyback rule: after full_at all side-policy
    buy controls are off, regardless of bear/range/bull mode.

    Only the full_at cell is validated; an unrelated bad ramp cell must never
    block the hard release. Read-only, no state mutation.
    """
    full_at = _sz_p(params, "side_ramp_full_at")
    if not _ramp_clock_ok(full_at) or not _ramp_clock_ok(hhmm):
        return False
    return hhmm >= full_at


# Resolve the intraday release ramp: (multiplier, source). T/reduce are always 1.0.
def _side_ramp_of(params, st, hhmm, intent):
    if intent in ("t_leg", "reduce"):
        return SZ_NEUTRAL, "ramp_off"
    if not bool(_sz_p(params, "side_ramp_enabled")):
        return SZ_NEUTRAL, "ramp_off"
    st = st or {}
    if not st.get("enabled"):
        return SZ_NEUTRAL, "ramp_off"
    mode = st.get("mode")
    if mode not in ("bull", "bear"):
        return SZ_NEUTRAL, "ramp_off"
    table = _ramp_table(params)
    if table is None:
        return SZ_NEUTRAL, "ramp_off"
    bull, bear_am, bear_pm, pm_check_at, full_at = table
    # 2026-12-02: bull is ONE cell, independent of clock / latch / pm_release.
    # Nothing below may touch it -- that is the whole point of the ruling.
    if mode == "bull":
        return bull, "ramp_bull"
    clock = hhmm if _ramp_clock_ok(hhmm) else ""
    if not clock:
        return SZ_NEUTRAL, "ramp_off"
    if clock >= full_at:
        return SZ_NEUTRAL, "ramp_full"
    if clock < pm_check_at:
        return bear_am, "ramp_bear_am"
    if st.get("latch_active"):
        return bear_am, "ramp_bear_am"
    # SIDE-PM-GATE 2026-11-26: 13:00-14:00 is a DATA event, not a clock event.
    # Mirror of the Go side: without a `pm_release` confirmation the carrier keeps
    # the AM ramp (bear 0.35) and the source name says why it is not 0.50.
    if not st.get("pm_release"):
        return bear_am, "ramp_bear_am_pm_pending"
    return bear_pm, "ramp_bear_pm"


def side_style_weight(params, ctx, entry_style):
    if side_buy_full_release(params, (ctx or {}).get("hhmm")):
        return SZ_NEUTRAL
    st = side_policy_state(params, ctx)
    if not st.get("enabled"):
        return SZ_NEUTRAL
    if entry_style == "left":
        return float(st.get("left_weight") or SZ_NEUTRAL)
    if entry_style == "right":
        return float(st.get("right_weight") or SZ_NEUTRAL)
    return SZ_NEUTRAL


def combine_side_weight(params, flow_blend, style_weight):
    lo = float(_sz_p(params, "side_weight_lo"))
    hi = float(_sz_p(params, "side_weight_hi"))
    return max(lo, min(hi, flow_blend * style_weight))


def _strong_right_rebuy(params, signal):
    """D6-a: strong-right rebuy (Go: internal/signalctl/side_policy.go strongRightRebuy).

    Lifts tp_rebuy_block and nothing else. `side_right_rebuy_enabled` defaults to
    True (owner 2026-11-25); that default must also live in the carrier fallback
    table (local_executor.py, the same table as tp_*) because _sz_p reads PARAMS
    merged with it -- a Go-only constant makes bool(None) False on the carrier and
    the two implementations diverge. An explicit false is the way back.

    Stability is NOT required: stability is a left-side concept (strongLeftScore
    plus StableLeftSignal), a right-side entry is about strength. Any missing
    reading abstains (fail-closed).
    """
    if not bool(_sz_p(params, "side_right_rebuy_enabled")):
        return False
    if (signal or {}).get("entry_style") != "right":
        return False
    score = _sz_num((signal or {}).get("score"))
    threshold = _sz_num((signal or {}).get("threshold"))
    if score is None or threshold is None or threshold <= SZ_ABSTAIN:
        return False
    return score >= threshold + float(_sz_p(params, "side_right_rebuy_margin"))


def side_buy_allowed(params, ctx, signal, intent, held_qty, tp_fired, same_symbol_day, stable, hhmm=None):
    """Two-level admission plus the strong stable left-side add exception.

    Golden-pit buyback window (owner 2026-12-01): after full_at every side
    policy mode releases new/add. The release sits AFTER same_symbol_day and
    tp_rebuy_block so those non-side hard gates are never pierced.
    """
    if intent in ("t_leg", "reduce"):
        return True, ""
    if same_symbol_day:
        return False, "same_symbol_day"
    if tp_fired:
        # D6-a 2026-11-25: an extremely strong right-side entry may rebuy a name
        # that already took profit today. Skip ONLY this rejection -- never
        # return True: same_symbol_day is above and side_policy_no_new is below,
        # so the hatch cannot pierce either. Only for intent == "new" (add
        # already has its own left-side exception).
        if intent != "new" or not _strong_right_rebuy(params, signal):
            return False, "tp_rebuy_block"
    if intent == "add" and _sz_flag(params, ctx, "add_loss_guard_enabled",
                                    "add_loss_guard_enabled"):
        loss_lim = _sz_p(params, "add_loss_guard_loss_pct")
        cost = _sz_read(ctx, "position_cost")
        last = _sz_read(ctx, "last_price")
        if last is None:
            last = _sz_read(ctx, "price")
        if (loss_lim is not None and loss_lim > SZ_ABSTAIN
                and cost is not None and cost > SZ_ABSTAIN
                and last is not None and last > SZ_ABSTAIN):
            if last <= cost * (SZ_NEUTRAL - loss_lim / SZ_PERCENT):
                return False, "add_loss_guard"
    clock = hhmm if hhmm is not None else (ctx or {}).get("hhmm")
    if side_buy_full_release(params, clock):
        return True, ""
    st = side_policy_state(params, ctx)
    if not st.get("enabled"):
        return True, ""
    if intent == "new":
        if st.get("allow_new"):
            return True, ""
        return False, "side_policy_no_new"
    if intent == "add":
        if st.get("allow_add"):
            return True, ""
        try:
            score = float(signal.get("score"))
            threshold = float(signal.get("threshold"))
        except (TypeError, ValueError):
            return False, "side_policy_tighten"
        need = max(float(_sz_p(params, "side_left_score_floor")),
                   threshold + float(_sz_p(params, "side_left_score_margin")))
        if (signal.get("entry_style") == "left" and held_qty > SZ_ABSTAIN and not tp_fired and
                score >= need and stable):
            return True, ""
        return False, "side_policy_tighten"
    return True, ""


def target_position(params, ctx):
    """The account target layer plus this order's share.

    Tgt = total assets x min(MarketScale, ceiling)
    cur = held value + strategy pending buys - T buy legs + T sell legs
    room = max(0, Tgt - cur)
    amount = min(total x per_trade_pct, room)
    Go: internal/engine/funds_today.go:186-226 + internal/engine/engine.go:1844-1943.

    `action` is a readout, not an order: 'trim' only says the current exposure
    is above the target (Go reports that as a room clamped to zero and leaves
    the exit to the sell engine), 'add' says room still clears the minimum
    order size. Returns None when a required reading is absent -- including the
    fail-closed case of a position that cannot be priced.
    """
    if not _sz_flag(params, ctx, "sizing_enabled", "sizing_enabled"):
        return None
    base = _sz_read(ctx, "total_asset")
    if base is None:
        base = _sz_read(ctx, "equity")
    if base is None or base <= SZ_ABSTAIN:
        return None
    market, dims = market_scale(params, ctx)
    if market <= SZ_ABSTAIN:
        market = SZ_NEUTRAL
    stock, _stock_missing = stock_scale(params, ctx)
    if stock <= SZ_ABSTAIN:
        stock = SZ_NEUTRAL
    ceiling = _sz_p(params, "max_total_position_pct")
    if ceiling <= SZ_ABSTAIN or ceiling > SZ_NEUTRAL:
        ceiling = SZ_NEUTRAL
    held, pending, buy_legs, sell_legs, ok = _sz_position_value(ctx)
    if not ok:
        return None
    target_multiplier = _sz_num(ctx.get("side_target_multiplier")) or SZ_NEUTRAL
    # D7: the ramp multiplies OUTSIDE min(ms*tm, ceiling) -- it decides how much
    # of today's target is released right now, it never redefines the size.
    ramp = _sz_num(ctx.get("side_time_ramp"))
    if ramp is None or ramp <= SZ_ABSTAIN:
        ramp = SZ_NEUTRAL
    # 2026-12-02 (owner): bull MAY pierce the blind-spot cap -- "bull is allowed
    # to push through the 50% blind-zone cap". So no fold-back here: bear's ramp
    # cells are <=1 by construction and cannot pierce; bull's 1.15 can, on
    # purpose. `dims` stays in scope for the readout only.
    target = base * min(market * target_multiplier, ceiling) * ramp
    current = held + pending - buy_legs + sell_legs
    if current < SZ_ABSTAIN:
        current = SZ_NEUTRAL * SZ_ABSTAIN
    room = target - current
    if room < SZ_ABSTAIN:
        room = SZ_NEUTRAL * SZ_ABSTAIN
    # PATTERN-TPOOL (2026-12-04, owner): pattern strategies may use T-pool money instead of
    # being clamped by min(MS*TM, ceiling). Same formula as Go book.TPoolRoomOf:
    #   pool = base - max(d, s, current), negatives floored at zero.
    # Deliberately NOT reading the baked t_pool_remain: that is a 30-minute-old snapshot, while
    # a pattern buy happens intraday -- using it would let the cloud and the box disagree about
    # how much pool is left. All inputs here are this round's.
    # `s` uses side_time_ramp_raw (pre-exemption): the pool is account-level, not per-signal.
    if (ctx or {}).get("pattern_pool_exempt") and bool((params.get("t_macro") or {}).get("t_pool_identity_enabled")):
        pool_market, _pool_dims = market_factor(params, ctx)
        if pool_market <= SZ_ABSTAIN:
            pool_market = SZ_NEUTRAL
        d = base * min(pool_market * target_multiplier, ceiling)
        ramp_raw = _sz_num(ctx.get("side_time_ramp_raw"))
        if ramp_raw is None or ramp_raw <= SZ_ABSTAIN:
            ramp_raw = SZ_NEUTRAL
        s_val = d * ramp_raw - buy_legs + sell_legs
        if s_val < SZ_ABSTAIN:
            s_val = SZ_NEUTRAL * SZ_ABSTAIN
        pool = base - max(d, s_val, current)
        if pool < SZ_ABSTAIN:
            pool = SZ_NEUTRAL * SZ_ABSTAIN
        room += pool
        # Readout only (carrier hourly line): hand the amount back through the input ctx dict.
        # The dict is per-call (sizing_cap builds a fresh view), so this never leaks across
        # orders and is never read as a gate -- it only feeds the "pattern_pool" hourly tally.
        if isinstance(ctx, dict):
            ctx["pattern_pool_room"] = pool
        # Safety clamp, same as the cloud: a position's market value cannot exceed total assets.
        cap = base - current
        if room > cap:
            room = cap
        if room < SZ_ABSTAIN:
            room = SZ_NEUTRAL * SZ_ABSTAIN
    share = per_trade_pct(params, market, stock)
    per_trade = base * share
    amount = per_trade
    capped_by = "dynamic"
    if room < amount:
        amount = room
        capped_by = "target"
    min_amount = _sz_p(params, "min_order_amount")
    if current > target:
        action = "trim"
    elif amount >= min_amount:
        action = "add"
    else:
        action = "hold"
    return {
        "total": base,
        "market_scale": market,
        "stock_scale": stock,
        "ceiling": ceiling,
        "target": target,
        "time_ramp": ramp,
        "current": current,
        "room": room,
        "per_trade_pct": share,
        "per_trade_amount": per_trade,
        "amount": amount,
        "capped_by": capped_by,
        "action": action,
        "missing_key_dims": dims,
        "missing_key_input": bool(dims),
    }


def _sz_bucket(ctx, key):
    """A caller-baked exposure bucket (industry / single name / correlation
    cluster). None means "this box was never handed that bucket", which is NOT
    the same as "that bucket is empty" -- so the cap that would have consumed
    it abstains instead of granting full headroom.

    The sandbox has no sector list (get_sector_list / get_sector_type absent)
    and no index weights (get_index_weight absent), so these three Go reads
    (internal/engine/engine.go:1763, :1828-1842, :1838-1841) can only arrive
    pre-computed. That is the pool-bucket approximation this port has to fall
    back to while the sector list and the index weights are unreachable.
    """
    return _sz_num((ctx or {}).get(key))


def _sz_room(cap_pct, equity, used):
    """Go ordbudget.roomOf (internal/ordbudget/ordbudget.go:313-322): the money
    still allowed under a percentage cap, floored at zero and rounded to cents
    so a float tail cannot skip a room that is exactly one lot wide."""
    if cap_pct is None or cap_pct <= SZ_ABSTAIN:
        return None
    if equity is None or equity <= SZ_ABSTAIN:
        return None
    if used is None:
        return None
    room = cap_pct / SZ_PERCENT * equity - used
    if room < SZ_ABSTAIN:
        room = SZ_NEUTRAL * SZ_ABSTAIN
    return round(room * SZ_CENTS) / SZ_CENTS


def buy_size_caps(params, ctx):
    """Every money cap that binds this order, by name (None = that cap has no
    reading and therefore does not participate). Cash, per-order, remaining
    daily quota, per-trade share and target room are ANDed -- min, never a
    product (qmt_gateway/local_executor.py rule_buy_amount,
    internal/ordbudget/ordbudget.go:141-322)."""
    # A 0/negative per-order cap is switched OFF: None drops it from the min()
    # instead of collapsing every order to zero. A missing reading (None) is the
    # same thing as "no cap", never a TypeError.
    _oac = _sz_num(_sz_p(params, "order_amount_cap"))
    caps = {
        "order_amount_cap": (_oac if _oac is not None and _oac > SZ_ABSTAIN else None),
        "daily_remaining": None,
        "cash": None,
        "per_trade": None,
        "target_room": None,
        "industry": None,
        "single_stock": None,
        "cluster": None,
    }
    # Concentration rooms (35% industry / 35% single name / 40% correlation
    # cluster) are ANDed with the money caps in Go, never multiplied: 40% x 35%
    # = 14% would silently tighten two caps threefold
    # (internal/ordbudget/ordbudget.go:168-219). They are min'd here too, which
    # is the same thing expressed on the amount axis.
    equity = _sz_read(ctx, "total_asset")
    if equity is None:
        equity = _sz_read(ctx, "equity")
    if (ctx or {}).get("industry_known"):
        caps["industry"] = _sz_room(_sz_p(params, "industry_cap_pct"), equity,
                                   _sz_bucket(ctx, "industry_value"))
    caps["single_stock"] = _sz_room(_sz_p(params, "single_stock_cap_pct"), equity,
                                    _sz_bucket(ctx, "stock_value"))
    if (ctx or {}).get("cluster_set"):
        caps["cluster"] = _sz_room(_sz_p(params, "cluster_cap_pct"), equity,
                                   _sz_bucket(ctx, "cluster_value"))
    cash = _sz_read(ctx, "available_cash")
    if cash is not None:
        caps["cash"] = cash - _sz_p(params, "min_cash_reserve")
    spent = _sz_read(ctx, "daily_buy_total")
    _dbc = _sz_num(_sz_p(params, "daily_buy_cap"))
    if spent is not None and _dbc is not None and _dbc > SZ_ABSTAIN:
        caps["daily_remaining"] = _dbc - spent
    sized = target_position(params, ctx)
    if sized is not None:
        caps["per_trade"] = sized["per_trade_amount"]
        caps["target_room"] = sized["room"]
    return caps


def buy_size_amount(params, ctx):
    """The largest amount every cap allows at once, or None -- which the
    caller must read as 'send nothing', never as 'no limit'.
    Feeds qmt_gateway/local_executor.py rule_buy_amount."""
    caps = [v for v in buy_size_caps(params, ctx).values() if v is not None]
    if not caps:
        return None
    amount = min(caps)
    if amount < _sz_p(params, "min_order_amount"):
        return None
    return amount


# ---------------------------------------------------------------------------
# intraday T: the day-level gate and the per-direction environment gate
# ---------------------------------------------------------------------------

def t_allowed_by_sizing(params, ctx):
    """May intraday T run at all today? False in a data blind spot.

    Three independent stops, all inherited:
      * the blind spot -- with an untrusted target the whole T layer stops
        rather than trading on a half-believed quota, because round-tripping
        inside a blind spot costs far more than not doing it
        (internal/engine/funds_today.go:171-184, internal/paper/t_rounds.go:258);
      * shadow / disabled / a legacy budget pipeline (T is only defined under
        the dynamic target model -- Q5);
      * the shape gate: only a range tape makes T, a bull or bear tape closes
        it, and an unreadable or stale state ABSTAINS (passes) rather than
        stopping everything -- owner's ruling is that a switched-off gate must
        not be reported as a market condition, while an unrecognised state
        string is fail-closed (internal/engine/intraday_t_live.go:2153-2184).
    """
    if not _sz_flag(params, ctx, "sizing_enabled", "sizing_enabled"):
        return False
    if not _sz_flag(params, ctx, "t_enabled", "t_enabled"):
        return False
    if _sz_flag(params, ctx, "shadow", "sizing_shadow"):
        return False
    if _sz_p(params, "budget_mode") != "dynamic":
        return False
    if key_missing_dims(params, ctx):
        return False
    if _sz_flag(params, ctx, "t_regime_gate_enabled", "t_regime_gate_enabled"):
        state = (ctx or {}).get("market_state") or (ctx or {}).get("regime")
        if state:
            stale = _sz_num((ctx or {}).get("market_state_age_sec"))
            if stale is None or stale <= _sz_p(params, "t_regime_stale_sec"):
                # A fresh, non-empty reading only makes T in a range tape: bull
                # and bear are an explicit "no", and anything else -- a state
                # string this box does not recognise -- is fail-closed too,
                # because "configured but unreadable" is not "not configured"
                # (regimeBlock's default branch,
                # internal/engine/intraday_t_live.go:2181-2182).
                side = side_policy_state(params, ctx)
                policy_bear = bool(side.get("enabled")) and side.get("mode") == "bear"
                if str(state).strip() != "range" and not (policy_bear and str(state).strip() == "bear"):
                    return False
    return True


def t_direction_gate(params, ctx, direction):
    """(allowed, reason) for one T direction -- the step-0 environment gates
    (internal/engine/intraday_t_live.go:1240-1254).

    A buy-first leg ADDS exposure, so it faces the market-scale floor and the
    index plunge stop. A sell-first leg REDUCES exposure, so it faces only the
    extreme-weakness floor (the two are not symmetric by design). A missing
    MarketScale or index reading does not open the gate: the caller must have
    already passed t_allowed_by_sizing, which stops the blind spot upstream.
    """
    market, dims = market_factor(params, ctx)
    if dims:
        return False, "missing_key_input:" + "|".join(dims)
    change = _sz_read(ctx, "index_change_pct")
    mode = _sz_p(params, "t_direction_mode")
    if direction == "buy":
        if mode not in ("both", "buy_first"):
            return False, "direction_not_enabled"
        floor = _sz_num(_sz_p(params, "t_min_market_scale"))
        if floor is not None and floor > SZ_ABSTAIN and market < floor:
            return False, "min_market_scale"
        plunge = _sz_num(_sz_p(params, "t_market_plunge_pct"))
        if plunge is not None and plunge < SZ_ABSTAIN and change is not None \
                and change <= plunge:
            return False, "market_plunge"
        return True, "ok"
    if direction == "sell":
        if mode not in ("both", "sell_first"):
            return False, "direction_not_enabled"
        floor = _sz_num(_sz_p(params, "t_sell_env_min_market_scale"))
        if floor is not None and market < floor:
            return False, "sell_env_min_market_scale"
        return True, "ok"
    return False, "unknown_direction"


def sizing_readout(params, ctx):
    """One flat dict with everything the frame/snapshot needs to explain this
    round -- the Go side publishes the same set on the funds frame
    (internal/engine/funds_today.go:100-130, internal/paper/t_rounds_api_readout.go:39):
    the split scales, the blind-spot bool AND its dimension list, the index
    source/staleness, and the target layer. Absent values stay None; they are
    never written as zero, because a zero on the panel reads as a real
    measurement."""
    market, dims = market_scale(params, ctx)
    pure_market, _pure_dims = market_factor(params, ctx)
    acc = account_scale(params, ctx)
    stock, stock_missing = stock_scale(params, ctx)
    target = target_position(params, ctx)
    blocked, block_reason = buy_hard_block(params, ctx)
    return {
        "market_scale": market,
        "market_factor": pure_market,
        "account_scale": acc,
        "stock_scale": stock,
        "missing_key_input": bool(dims),
        "missing_key_dims": dims,
        "stock_readings_missing": stock_missing,
        "emotion_phase": emotion_phase(params, ctx),
        "breadth_up_ratio": breadth_up_ratio(params, ctx),
        "index_source": (ctx or {}).get("index_source"),
        "index_stale": bool((ctx or {}).get("index_stale")),
        "t_allowed": t_allowed_by_sizing(params, ctx),
        "target": target,
        "buy_amount": buy_size_amount(params, ctx),
        "hard_block": block_reason if blocked else "",
    }
