#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""qmt_gateway.local_executor -- the local Python executor for a physical box.

Why this module exists (broker rule effective 2026-11-05):
  * QMT built-in Python strategies lose all local file I/O and every piece
    of external network access;
  * QMT trading terminals may not run on public cloud or VMs.
  => QMT can only live on a physical Windows box, and because the
     computation can no longer live inside QMT, both the computation and
     the execution must live in a SEPARATE ordinary Python process (own
     venv, not the QMT built-in strategy sandbox), where file I/O and
     networking are allowed.

This file IS that ordinary process. It is split into layers so a unit test
can import any of them directly:

  DATA LAYER      xtquant.xtdata market reads (get_full_tick /
                  get_market_data_ex). Import protected on purpose: this
                  module must import cleanly on a machine without xtquant
                  (CI box, macOS dev laptop) and must never crash the
                  process when the QMT client is down.
  RULE LAYER      pure decision functions. Every threshold comes from the
                  baked PARAMS table and the rule layer contains NO numeric
                  literal at all, so a parameter change can never be
                  half-applied ("changed the knob, forgot to re-bake").
  STATE LAYER     a local sqlite journal of "what did we already send
                  today", used together with the broker's own same-day
                  order table as the idempotency double insurance.
  EXECUTION LAYER order placement / cancellation through xtquant.xttrader
                  plus the risk caps that the caller can no longer enforce
                  from the outside.

Hard rules encoded here (each one is a money rule, not a style rule):
  * Every order remark is "<version>-<signal short code>". The short code
    is the idempotency key: it is rebuilt from the broker's own same-day
    order table, so a restart can never re-send the same intent.
  * If the broker order table cannot be read, this round places NOTHING
    (fail closed -- rather not buy than buy twice).
  * The risk caps live here, not in the caller: per-order amount cap,
    daily cumulative buy cap, remaining quota, forbidden-cancel window,
    forbidden-new-order window, an order+cancel frequency hard gate, and
    the suspended / one-price-limit "not fillable" judgement.
  * Time windows are judged on the trading-day axis FIRST: on a closed day
    the answer is "not a trading day", never a fake "call auction
    rejected" story.
  * The broker order table, the local journal and the risk caps are all
    fail-closed: "cannot prove it is safe" means "do not trade".

The PARAMS block below is BAKED from qmt_gateway/local_executor_params.json
by scripts/build_local_executor.py. Edit the JSON, re-bake, re-test.
(English: the local executor outside QMT -- market data, P0 price rules,
idempotent order placement with fail-closed risk caps.)
"""
import argparse
from datetime import datetime, timedelta, timezone
import hashlib
import json
import logging
import math
import os
import sqlite3
import sys
import time

LOG = logging.getLogger("qmt_gateway.local_executor")

# P1-2 (2026-11-17): last wall-clock hour in which the bridge/opt-out cutover
# notice was printed, so a 5-minute restart cadence cannot flood the log.
_CUTOVER_WARN_HOUR = -1


# ==== BAKED PARAMS BEGIN ====
STRATEGY_VERSION = "v16-20261111"
PARAMS = {
    'account': '2069008957',
    'add_loss_guard_enabled': False,
    'add_loss_guard_loss_pct': 0,
    'add_pyramid_arm_pct': 0,
    'add_pyramid_enabled': False,
    'add_pyramid_max_times': 0,
    'add_pyramid_size_pct': 0,
    'asset_guard_factor': 10.0,
    'asset_specs': {},
    'bd_depth_full_pct': 3,
    'bd_depth_max_score': 30,
    'bd_depth_single_cap': 25,
    'bd_intraday_flat_span_pct': 2,
    'bd_intraday_flat_span_score': 10,
    'bd_intraday_max_score': 30,
    'bd_intraday_mid_base_score': 20,
    'bd_intraday_mid_pct': -2,
    'bd_intraday_severe_pct': -5,
    'bd_intraday_severe_span_pct': 3,
    'bd_intraday_severe_span_score': 10,
    'bd_low_window': 20,
    'bd_min_bars': 25,
    'bd_score_threshold': 60,
    'bd_shadow_add_ratio': 0.5,
    'bd_shadow_add_score': 5,
    'bd_shakeout_depth_pct': 1,
    'bd_shakeout_discount': 0.7,
    'bd_volume_full_ratio': 1.5,
    'bd_volume_half_ratio': 1,
    'bd_volume_max_score': 40,
    'bd_volume_shrink_factor': 0.5,
    'breadth_bands': {'low': 0.3, 'mid': 0.5},
    'breadth_missing_default': 0.9,
    'breadth_missing_scale': 0.9,
    'breadth_scales': {'high': 1.0, 'low': 0.7, 'mid': 0.85},
    'break_down_kind': 'break_down',
    'budget_mode': 'dynamic',
    'builtin_rules': ['pullback_buy', 'take_profit', 'take_profit_clear', 'stop_loss', 'reduce_position'],
    'buy_confirm_min_gap_sec': 60,
    'buy_confirm_min_span_sec': 180,
    'buy_confirm_monotonic_enabled': True,
    'buy_confirm_reset_sec': 300,
    'buy_confirm_rounds': 2,
    'buy_retry_improve_pct': 0.2,
    'buy_retry_max_per_day': 3,
    'buy_room_guard': True,
    'buy_signals': ['pullback_buy'],
    'close_sweep_from': '14:50',
    'closed_days': [],
    'cluster_cap_pct': 35,
    'cluster_rho': 0.7,
    'concept_map': {},
    'daily_bars_pump_budget_sec': 8,
    'daily_bars_pump_max_items': 20,
    'daily_buy_cap': 0.0,
    'day_loss_limit_pct': 0.0,
    'db_adjust_depth_max_pct': 0,
    'db_adjust_depth_min_pct': 0,
    'db_adjust_max_days': 0,
    'db_adjust_max_pct': 6,
    'db_adjust_shrink_max': 0,
    'db_break_ratio': 1.05,
    'db_chase_max_pct': 0,
    'db_closed_bars_only': 0,
    'db_fail_days': 0,
    'db_fail_drawdown_pct': 0,
    'db_first_vol_multiple': 1.5,
    'db_first_window': 5,
    'db_full_chain_min': 60,
    'db_lookback': 20,
    'db_ma_align_ratio': 0.8,
    'db_ma_mid': 10,
    'db_ma_short': 5,
    'db_ma_weight': 0.3,
    'db_max_boards': 0,
    'db_min_amount': 0,
    'db_min_bars': 10,
    'db_min_change_pct': 0,
    'db_overheat_max_pct': 0,
    'db_overheat_warn_pct': 0,
    'db_position_weight': 0.3,
    'db_second_bull': 0,
    'db_second_min_clv': 0,
    'db_second_vol_multiple': 1.5,
    'db_volume_weight': 0.4,
    'db_weak_day_pct': -1.5,
    'default_allowed_strategies': ['dragon', 'double_bump', 'n_shape', 'dragon_return', 'factor', 'pattern'],
    'default_buy_threshold': 70,
    'default_direction': 1,
    'default_weight': 1,
    'dr_beak_score_one': 2,
    'dr_beak_score_three': 7,
    'dr_beak_score_two': 4,
    'dr_beak_vr_hi': 1.2,
    'dr_beak_vr_lo': 0.5,
    'dr_chase_max_pct': 0,
    'dr_closed_bars_only': 0,
    'dr_confirm_bars': 0,
    'dr_confirm_vol_full': 7,
    'dr_confirm_vol_mid': 3,
    'dr_confirm_vol_ratio': 0,
    'dr_confirm_vr_hi': 1.5,
    'dr_confirm_vr_lo': 1.2,
    'dr_confirm_vr_mid_lo': 0.8,
    'dr_days_good_hi': 8,
    'dr_days_good_lo': 5,
    'dr_days_long_hi': 12,
    'dr_days_score_good': 5,
    'dr_days_score_near': 3,
    'dr_days_score_other': 1,
    'dr_days_short_lo': 3,
    'dr_duck_neck_full': 8,
    'dr_duck_neck_low': 5,
    'dr_duck_slope_bonus': 2,
    'dr_duck_slope_min': 0,
    'dr_duck_slope_mode': 0,
    'dr_duck_top_full': 5,
    'dr_duck_top_half': 2,
    'dr_fail_days': 0,
    'dr_first_rise_max': 0.7,
    'dr_first_rise_min': 0.35,
    'dr_k_hold_ratio': 1.03,
    'dr_k_near_lo_ratio': 0.98,
    'dr_k_score_cross': 2,
    'dr_k_score_hold': 5,
    'dr_k_score_near': 2,
    'dr_level_first': 60,
    'dr_ma_long': 20,
    'dr_ma_mid': 10,
    'dr_ma_short': 5,
    'dr_macd_green_near': 1,
    'dr_min_amount': 0,
    'dr_min_bars': 30,
    'dr_neck_support_ratio': 0.98,
    'dr_nostril_full': 5,
    'dr_nostril_half': 3,
    'dr_overheat_atr': 0,
    'dr_overheat_max_pct': 0,
    'dr_pb_best_hi': 0.2,
    'dr_pb_best_lo': 0.15,
    'dr_pb_deep_hi': 0.35,
    'dr_pb_good_hi': 0.25,
    'dr_pb_score_best': 8,
    'dr_pb_score_deep': 4,
    'dr_pb_score_good': 6,
    'dr_pb_score_other': 1,
    'dr_pb_score_shallow': 5,
    'dr_pb_shallow_lo': 0.1,
    'dr_pullback_atr_mult': 0,
    'dr_pullback_days_max': 0,
    'dr_pullback_days_min': 0,
    'dr_pullback_max_pct': 0,
    'dr_pullback_min_pct': 0,
    'dr_pullback_shrink_max': 0,
    'dr_rally_window': 40,
    'dr_score_dragon': 25,
    'dr_sector_rps_min': 75,
    'dr_shrink_max': 0.5,
    'dr_slope_delta_ratio': 0.01,
    'dr_slope_min': 0.5,
    'dr_slope_prev_ratio': 0.99,
    'dr_vr_bad': 0.6,
    'dr_vr_good': 0.3,
    'dr_vr_mid': 0.5,
    'dr_vr_ok': 0.4,
    'dr_vr_score_bad': 3,
    'dr_vr_score_good': 8,
    'dr_vr_score_mid': 5,
    'dr_vr_score_ok': 7,
    'dr_vr_score_other': 1,
    'dragon_chase_max_pct': 0,
    'dragon_closed_bars_only': 0,
    'dragon_f1_base_ratio': 0.9,
    'dragon_f1_vol_ratio': 0.1,
    'dragon_f1_weight': 0.3,
    'dragon_f2_full_pct': 3,
    'dragon_f2_half_pct': 1,
    'dragon_f2_half_ratio': 0.5,
    'dragon_f2_weight': 0.25,
    'dragon_f3_half_ratio': 0.5,
    'dragon_f3_own_gain_pct': 5,
    'dragon_f3_premium_pct': 2,
    'dragon_f3_weight': 0.2,
    'dragon_f4_full_pct': 10,
    'dragon_f4_half_pct': 5,
    'dragon_f4_half_ratio': 0.5,
    'dragon_f4_weight': 0.25,
    'dragon_fail_bars': 0,
    'dragon_full_chain_min': 60,
    'dragon_max_boards': 0,
    'dragon_min_amount': 0,
    'dragon_min_bars': 5,
    'dragon_overheat_max_pct': 0,
    'dragon_rs_mode': 0,
    'dragon_rs_window': 5,
    'dragon_seal_tolerance_pct': 0.5,
    'dragon_seal_volume_mode': 0,
    'dragon_sector_breadth_mode': 0,
    'dragon_sector_min_limitup': 0,
    'emergency_stop': False,
    'emo_breadth_ice_down_ratio': 0.0,
    'emo_breadth_retreat_down_ratio': 0.0,
    'emo_climax_board_min': 7,
    'emo_climax_limitup_min': 80,
    'emo_diverge_board_drop': 2,
    'emo_diverge_limitup_drop': 15,
    'emo_ferment_board_max': 6,
    'emo_ferment_limitup_max': 79,
    'emo_ferment_limitup_min': 40,
    'emo_ice_board_max': 2,
    'emo_ice_limitup_max': 14,
    'emo_retreat_board_max': 3,
    'emo_retreat_limitup_max': 14,
    'emo_start_board_max': 3,
    'emo_start_limitup_max': 39,
    'emo_start_limitup_min': 15,
    'emotion_enabled': True,
    'emotion_phase_labels': {'climax': '\u9ad8\u6f6e', 'divergence': '\u80cc\u79bb', 'ferment': '\u53d1\u9175', 'ice': '\u51b0\u70b9', 'retreat': '\u9000\u6f6e', 'start': '\u542f\u52a8'},
    'emotion_scales': {'climax': 0.8, 'divergence': 0.6, 'ferment': 1, 'retreat': 0.5, 'start': 1},
    'enabled_strategies': ['dragon', 'double_bump', 'n_shape', 'fac_118', 'fac_117', 'fac_136', 'fac_135', 'fac_134', 'fac_133', 'fac_130', 'fac_131', 'fac_129', 'fac_137', 'fac_123', 'fac_150', 'fac_155', 'fac_157', 'fac_163', 'fac_177', 'fac_180', 'fac_183', 'fac_184', 'fac_115', 'fac_116', 'fac_119', 'fac_121', 'fac_124', 'fac_128', 'fac_139', 'fac_140', 'fac_141', 'fac_142', 'fac_143', 'fac_144', 'fac_149', 'fac_151', 'fac_152', 'fac_158', 'fac_161', 'fac_164', 'fac_165', 'fac_166', 'fac_167', 'fac_168', 'fac_169', 'fac_170', 'fac_171', 'fac_192', 'fac_193', 'fac_194'],
    'entry_price_mode': 'vwap_pullback',
    'entry_pullback_chase_guard': True,
    'entry_side': 'buy',
    'exec_price_flash_dev_pct': 3,
    'exec_price_flash_window_sec': 60,
    'exec_price_max_slip_bps': 100,
    'exec_price_max_spread_pct': 1,
    'exec_price_policy_enabled': False,
    'exec_window_guard_enabled': False,
    'factor_defs': {'Alpha1': {'input': 'bars', 'kind': 'alpha1', 'windows': [5, 20]}, 'Alpha101': {'input': 'bars', 'kind': 'alpha101', 'windows': []}, 'Alpha12': {'input': 'bars', 'kind': 'alpha12', 'windows': [1]}, 'Alpha4': {'input': 'bars', 'kind': 'alpha4', 'windows': [9]}, 'Amihud20': {'input': 'bars', 'kind': 'amihud', 'windows': [20]}, 'Amplitude20': {'input': 'bars', 'kind': 'amplitude', 'windows': [20]}, 'AtrRatio14': {'input': 'bars', 'kind': 'atr_ratio', 'windows': [14]}, 'BBI': {'input': 'bars', 'kind': 'bbi', 'windows': [3, 6, 12, 24]}, 'BP': {'field': 'pb', 'input': 'valuation_series', 'kind': 'valuation', 'missing_input': 'per-day PE/PB/PS/PCF/dividend panel', 'windows': []}, 'Brk20': {'input': 'bars', 'kind': 'breakout', 'windows': [20]}, 'Brk60': {'input': 'bars', 'kind': 'breakout', 'windows': [60]}, 'BullAlign': {'input': 'bars', 'kind': 'bull_align', 'windows': [5, 10, 20]}, 'CFP_ttm': {'field': 'pcf_ttm', 'input': 'valuation_series', 'kind': 'valuation', 'missing_input': 'per-day PE/PB/PS/PCF/dividend panel', 'windows': []}, 'ConceptHeat': {'direct': True, 'input': 'concept_heat', 'kind': 'scalar_proxy', 'missing_input': 'concept heat ranking (external feed)', 'windows': []}, 'DP': {'field': 'dv_ttm', 'input': 'valuation_series', 'kind': 'valuation', 'missing_input': 'per-day dividend yield panel', 'windows': []}, 'DebtToAssets': {'direct': True, 'field': 'debt_to_assets', 'input': 'fin_pit', 'kind': 'financial', 'missing_input': 'point-in-time financial report (PIT)', 'windows': []}, 'Drawdown20': {'input': 'bars', 'kind': 'drawdown', 'windows': [20]}, 'EMA10_20': {'input': 'bars', 'kind': 'ema_ratio', 'windows': [10, 20]}, 'EP_ttm': {'field': 'pe_ttm', 'input': 'valuation_series', 'kind': 'valuation', 'missing_input': 'per-day PE/PB/PS/PCF/dividend panel', 'windows': []}, 'Flow5d': {'direct': True, 'input': 'flow_5d_pct', 'kind': 'scalar_proxy', 'missing_input': 'eastmoney main-force net inflow, 5 day', 'windows': []}, 'FlowCap5d': {'direct': True, 'input': 'flow_cap_5d_pct', 'kind': 'scalar_proxy', 'missing_input': '5-session cumulative main net inflow / float market cap (band calibrated 2026-11-29 owner)', 'windows': []}, 'FlowCapToday': {'direct': True, 'input': 'flow_cap_today_pct', 'kind': 'scalar_proxy', 'missing_input': 'main net inflow / float market cap (cloud bake; band calibrated 2026-11-29 owner)', 'windows': []}, 'FlowToday': {'direct': True, 'input': 'flow_today_pct', 'kind': 'scalar_proxy', 'missing_input': 'eastmoney main-force net inflow, today', 'windows': []}, 'GrossMargin': {'direct': True, 'field': 'gross_margin', 'input': 'fin_pit', 'kind': 'financial', 'missing_input': 'point-in-time financial report (PIT)', 'windows': []}, 'HighLow20': {'input': 'bars', 'kind': 'high_low', 'windows': [20]}, 'IndexChange': {'direct': True, 'input': 'index_change_pct', 'kind': 'scalar_proxy', 'missing_input': 'index weight / benchmark leg (external)', 'windows': []}, 'IsLeader': {'direct': True, 'input': 'is_leader', 'kind': 'scalar_proxy', 'missing_input': 'sector leadership ranking (external)', 'windows': []}, 'LnMktCap': {'input': 'total_share_series', 'kind': 'ln_mktcap', 'missing_input': 'total share count series (share capital panel)', 'windows': []}, 'Mom10': {'input': 'bars', 'kind': 'momentum', 'windows': [10]}, 'Mom20': {'input': 'bars', 'kind': 'momentum', 'windows': [20]}, 'Mom5': {'input': 'bars', 'kind': 'momentum', 'windows': [5]}, 'Mom60': {'input': 'bars', 'kind': 'momentum', 'windows': [60]}, 'NetMargin': {'direct': True, 'field': 'net_margin', 'input': 'fin_pit', 'kind': 'financial', 'missing_input': 'point-in-time financial report (PIT)', 'windows': []}, 'NewsEvent': {'direct': True, 'input': 'news_event_score', 'kind': 'scalar_proxy', 'missing_input': 'news agent / LLM event scoring (external)', 'windows': []}, 'ROE': {'direct': True, 'field': 'roe', 'input': 'fin_pit', 'kind': 'financial', 'missing_input': 'point-in-time financial report (PIT)', 'windows': []}, 'RSI14': {'input': 'bars', 'kind': 'rsi', 'windows': [14]}, 'RealizedVol10': {'input': 'bars', 'kind': 'realized_vol', 'windows': [10]}, 'RealizedVol5': {'input': 'bars', 'kind': 'realized_vol', 'windows': [5]}, 'Rev10': {'input': 'bars', 'kind': 'reversal', 'windows': [10]}, 'Rev5': {'input': 'bars', 'kind': 'reversal', 'windows': [5]}, 'SP_ttm': {'field': 'ps_ttm', 'input': 'valuation_series', 'kind': 'valuation', 'missing_input': 'per-day PE/PB/PS/PCF/dividend panel', 'windows': []}, 'STO20': {'input': 'turnover_series', 'kind': 'turnover_mean', 'missing_input': 'per-day turnover rate series', 'windows': [20]}, 'STOA': {'input': 'bars', 'kind': 'log_amount', 'windows': [20]}, 'SUE': {'direct': True, 'field': 'single_quarter_ni_yoy', 'input': 'fin_pit', 'kind': 'financial', 'missing_input': 'point-in-time financial report (PIT)', 'windows': []}, 'TurnoverStd20': {'input': 'turnover_series', 'kind': 'turnover_std', 'missing_input': 'per-day turnover rate series', 'windows': [20]}, 'VMA10': {'input': 'bars', 'kind': 'vol_ma_ratio', 'windows': [10, 20]}, 'VMA5': {'input': 'bars', 'kind': 'vol_ma_ratio', 'windows': [5, 20]}, 'VMAX10': {'input': 'bars', 'kind': 'vol_peak', 'windows': [10]}, 'VMIN10': {'input': 'bars', 'kind': 'vol_floor', 'windows': [10]}, 'VSTD20': {'input': 'bars', 'kind': 'vol_cv', 'windows': [20]}, 'VolRatio5': {'input': 'bars', 'kind': 'vol_break_ratio', 'windows': [5]}, 'VolShrink': {'input': 'bars', 'kind': 'vol_shrink', 'windows': [5, 20]}, 'VolSurge5': {'input': 'bars', 'kind': 'vol_surge', 'windows': [20]}, 'Volatility20': {'input': 'bars', 'kind': 'realized_vol', 'windows': [20]}, 'YoyNetProfit': {'direct': True, 'field': 'yoy_net_profit', 'input': 'fin_pit', 'kind': 'financial', 'missing_input': 'point-in-time financial report (PIT)', 'windows': []}, 'cmra': {'direct': True, 'input': 'cmra', 'kind': 'scalar_proxy', 'missing_input': '252-session close panel (cloud bake)', 'windows': []}, 'emo_blast_cnt': {'direct': True, 'input': 'broken_board_count_history', 'kind': 'series', 'missing_input': 'market blast-count history', 'windows': []}, 'emo_blast_rate': {'direct': True, 'input': 'broken_board_ratio_history', 'kind': 'series', 'missing_input': 'market blast-rate history', 'windows': []}, 'emo_chg5': {'direct': True, 'input': 'limit_up_count_history', 'kind': 'series', 'missing_input': 'market limit-up history', 'windows': []}, 'emo_limit_up': {'direct': True, 'input': 'limit_up_count_history', 'kind': 'series', 'missing_input': 'market limit-up history', 'windows': []}, 'emo_max_board': {'direct': True, 'input': 'ladder_height_history', 'kind': 'series', 'missing_input': 'market ladder-height history', 'windows': []}, 'fin_series': {'direct': True, 'input': 'fin_series', 'kind': 'series', 'missing_input': 'point-in-time ROE history (cloud bake)', 'windows': []}, 'flow_resid': {'direct': True, 'input': 'flow_resid', 'kind': 'scalar_proxy', 'missing_input': 'board net-inflow z (cloud bake)', 'windows': []}, 'lu_board': {'direct': True, 'input': 'limit_board_count', 'kind': 'scalar_proxy', 'missing_input': 'per-stock limit-up board history (THS pool)', 'windows': []}, 'lu_board3': {'direct': True, 'input': 'limit_board_count', 'kind': 'scalar_proxy', 'missing_input': 'per-stock limit-up board history (THS pool)', 'windows': []}, 'lu_early_seal': {'direct': True, 'input': 'first_seal_minute', 'kind': 'scalar_proxy', 'missing_input': 'first seal minute + break count (THS pool)', 'windows': []}, 'lu_reblast_low': {'direct': True, 'input': 'broken_board_ratio_history', 'kind': 'series', 'missing_input': 'market blast-rate history (THS pool)', 'windows': []}, 'lu_seal_strength': {'direct': True, 'input': 'seal_amount_ratio', 'kind': 'scalar_proxy', 'missing_input': 'seal amount / free-float cap (THS pool)', 'windows': []}, 'stom_21': {'direct': True, 'input': 'stom_21', 'kind': 'scalar_proxy', 'missing_input': '21-session turnover panel (cloud bake)', 'windows': []}, 'tsrank_vol5': {'input': 'bars', 'kind': 'ts_rank_vol', 'windows': [5]}, 'vwap_dev': {'direct': True, 'input': 'vwap_dev', 'kind': 'scalar_proxy', 'missing_input': 'session VWAP (tick cumulative amount/volume)', 'windows': []}, 'Accruals': {'band_map': 'fuyao_fin_bands', 'direct': True, 'field': 'accruals', 'input': 'fin_pit', 'kind': 'financial', 'missing_input': 'PIT accruals (income vs cash-flow statements)', 'windows': []}, 'DebtRatioQ': {'band_map': 'fuyao_fin_bands', 'direct': True, 'field': 'debt_ratio', 'input': 'fin_pit', 'kind': 'financial', 'missing_input': 'PIT debt ratio (ths_fin_balance)', 'windows': []}, 'EquityMultiplier': {'band_map': 'fuyao_fin_bands', 'direct': True, 'field': 'equity_multiplier', 'input': 'fin_pit', 'kind': 'financial', 'missing_input': 'PIT equity multiplier (ths_fin_balance)', 'windows': []}, 'FCF': {'band_map': 'fuyao_fin_bands', 'direct': True, 'field': 'fcf', 'input': 'fin_pit', 'kind': 'financial', 'missing_input': 'PIT free cash flow (ths_fin_cashflow)', 'windows': []}, 'FCFYield': {'band_map': 'fuyao_fin_bands', 'direct': True, 'field': 'fcf_yield', 'input': 'fin_pit', 'kind': 'financial', 'missing_input': 'PIT free cash flow yield (ths_fin_cashflow)', 'windows': []}, 'GrossMarginQ': {'band_map': 'fuyao_fin_bands', 'direct': True, 'field': 'gross_margin_q', 'input': 'fin_pit', 'kind': 'financial', 'missing_input': 'PIT gross margin (ths_fin_income)', 'windows': []}, 'HotRank': {'band_map': 'fuyao_hotlist_bands', 'direct': True, 'input': 'fuyao_hot_rank', 'kind': 'scalar_proxy', 'missing_input': 'fuyao daily hot-rank reading', 'windows': []}, 'HotRankChg': {'band_map': 'fuyao_hotlist_bands', 'direct': True, 'input': 'fuyao_hot_rank_chg', 'kind': 'scalar_proxy', 'missing_input': 'fuyao daily hot-rank change reading', 'windows': []}, 'NetMarginQ': {'band_map': 'fuyao_fin_bands', 'direct': True, 'field': 'net_margin_q', 'input': 'fin_pit', 'kind': 'financial', 'missing_input': 'PIT net margin (ths_fin_income)', 'windows': []}, 'NoticeHeat': {'band_map': 'fuyao_news_bands', 'direct': True, 'input': 'fuyao_news_count', 'kind': 'scalar_proxy', 'missing_input': 'fuyao notice/flash count snapshot', 'windows': []}, 'NoticeNeg': {'band_map': 'fuyao_news_bands', 'direct': True, 'input': 'fuyao_news_neg', 'kind': 'scalar_proxy', 'missing_input': 'fuyao notice/flash negative count snapshot', 'windows': []}, 'RDRatio': {'band_map': 'fuyao_fin_bands', 'direct': True, 'field': 'rd_ratio', 'input': 'fin_pit', 'kind': 'financial', 'missing_input': 'PIT research-and-development ratio (ths_fin_income)', 'windows': []}, 'emo_promo_three': {'direct': True, 'input': 'fuyao_promo_three_history', 'kind': 'series', 'missing_input': 'fuyao three-board promotion-rate history', 'windows': []}, 'emo_promo_two': {'direct': True, 'input': 'fuyao_promo_two_history', 'kind': 'series', 'missing_input': 'fuyao two-board promotion-rate history', 'windows': []}, 'emo_seal_rate': {'direct': True, 'input': 'fuyao_seal_rate_history', 'kind': 'series', 'missing_input': 'fuyao limit-up seal-rate history', 'windows': []}, 'emo_seal_rate_now': {'band_map': 'fuyao_limit_stats_bands', 'direct': True, 'input': 'fuyao_seal_rate_now', 'kind': 'scalar_proxy', 'missing_input': 'fuyao latest numeric seal-rate snapshot', 'windows': []}},
    'factor_id_prefix': 'fac_',
    'factor_rules': [{'factors': ['VMIN10', 'VSTD20'], 'weights': {'VMIN10': 0.09116249668631496, 'VSTD20': 0.9088375033136851}, 'directions': {'VMIN10': -1, 'VSTD20': -1}, 'buy_threshold': 70, 'entry_style': 'left', 'id': 'fac_118', 'name': 'fac_118'}, {'factors': ['VSTD20'], 'weights': {'VSTD20': 1}, 'directions': {'VSTD20': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_117', 'name': 'fac_117'}, {'factors': ['VSTD20', 'BBI', 'VolSurge5', 'Mom60', 'TurnoverStd20', 'VMA10', 'VMIN10', 'Mom5'], 'weights': {'BBI': 0.25141725291988254, 'Mom5': 0.08537668192063383, 'Mom60': 0.08537668192063383, 'TurnoverStd20': 0.08537668192063383, 'VMA10': 0.08537668192063383, 'VMIN10': 0.08537668192063383, 'VSTD20': 0.23632265555631443, 'VolSurge5': 0.08537668192063383}, 'directions': {'BBI': -1, 'Mom5': -1, 'Mom60': -1, 'TurnoverStd20': -1, 'VMA10': -1, 'VMIN10': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_136', 'name': 'fac_136'}, {'factors': ['VSTD20', 'BBI', 'VolSurge5', 'Mom60', 'TurnoverStd20', 'VMA10', 'VMIN10', 'GrossMargin'], 'weights': {'BBI': 0.31947022992716595, 'GrossMargin': 0.07761516538239438, 'Mom60': 0.07761516538239438, 'TurnoverStd20': 0.07761516538239438, 'VMA10': 0.07761516538239438, 'VMIN10': 0.07761516538239438, 'VSTD20': 0.21483877777846766, 'VolSurge5': 0.07761516538239438}, 'directions': {'BBI': -1, 'GrossMargin': -1, 'Mom60': -1, 'TurnoverStd20': -1, 'VMA10': -1, 'VMIN10': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_135', 'name': 'fac_135'}, {'factors': ['VSTD20', 'BBI', 'VMIN10', 'Brk60'], 'weights': {'BBI': 0.4953047616529011, 'Brk60': 0.06265451568737804, 'VMIN10': 0.17578241635396527, 'VSTD20': 0.2662583063057556}, 'directions': {'BBI': -1, 'Brk60': -1, 'VMIN10': -1, 'VSTD20': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_134', 'name': 'fac_134'}, {'factors': ['VSTD20', 'STOA', 'VolSurge5', 'VMIN10', 'Mom60', 'TurnoverStd20', 'Mom5', 'DebtToAssets'], 'weights': {'DebtToAssets': 0.3124143058014937, 'Mom5': 0.07055924125672215, 'Mom60': 0.07055924125672215, 'STOA': 0.07055924125672215, 'TurnoverStd20': 0.07055924125672215, 'VMIN10': 0.07055924125672215, 'VSTD20': 0.20213811435225765, 'VolSurge5': 0.13265137356263765}, 'directions': {'DebtToAssets': -1, 'Mom5': -1, 'Mom60': -1, 'STOA': -1, 'TurnoverStd20': -1, 'VMIN10': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_133', 'name': 'fac_133'}, {'factors': ['VSTD20', 'STOA', 'VMIN10', 'VolSurge5', 'VMAX10', 'Brk60'], 'weights': {'Brk60': 0.11498543019613985, 'STOA': 0.11498543019613985, 'VMAX10': 0.11498543019613985, 'VMIN10': 0.08986571311549114, 'VSTD20': 0.2758040528684611, 'VolSurge5': 0.2893739434276284}, 'directions': {'Brk60': -1, 'STOA': -1, 'VMAX10': -1, 'VMIN10': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_130', 'name': 'fac_130'}, {'factors': ['STOA', 'VSTD20', 'VolSurge5', 'Mom60', 'VMAX10', 'VMIN10'], 'weights': {'Mom60': 0.12983567319796552, 'STOA': 0.11290058538953526, 'VMAX10': 0.15879467335038133, 'VMIN10': 0.03396614111444168, 'VSTD20': 0.2822514634738381, 'VolSurge5': 0.2822514634738381}, 'directions': {'Mom60': -1, 'STOA': -1, 'VMAX10': -1, 'VMIN10': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_131', 'name': 'fac_131'}, {'factors': ['VSTD20', 'STOA', 'VolSurge5'], 'weights': {'STOA': 0.20508111417202327, 'VSTD20': 0.48882767064585253, 'VolSurge5': 0.3060912151821243}, 'directions': {'STOA': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_129', 'name': 'fac_129'}, {'factors': ['VSTD20', 'BBI', 'VolSurge5', 'Mom60', 'TurnoverStd20', 'VMA5', 'Brk60', 'VMIN10'], 'weights': {'BBI': 0.389245479614369, 'Brk60': 0.07839915695191352, 'Mom60': 0.07839915695191352, 'TurnoverStd20': 0.07839915695191352, 'VMA5': 0.07839915695191352, 'VMIN10': 0.0025087730224612305, 'VSTD20': 0.2162499626036021, 'VolSurge5': 0.07839915695191352}, 'directions': {'BBI': -1, 'Brk60': -1, 'Mom60': -1, 'TurnoverStd20': -1, 'VMA5': -1, 'VMIN10': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_137', 'name': 'fac_137'}, {'factors': ['VSTD20', 'STOA', 'VolSurge5', 'DebtToAssets', 'VMIN10', 'VMAX10', 'Mom5', 'TurnoverStd20'], 'weights': {'DebtToAssets': 0.4432234417196832, 'Mom5': 0.06414476477883833, 'STOA': 0.06414476477883833, 'TurnoverStd20': 0.06414476477883833, 'VMAX10': 0.06414476477883833, 'VMIN10': 0.06414476477883833, 'VSTD20': 0.11546057660190902, 'VolSurge5': 0.12059215778421609}, 'directions': {'DebtToAssets': -1, 'Mom5': -1, 'STOA': -1, 'TurnoverStd20': -1, 'VMAX10': -1, 'VMIN10': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_123', 'name': 'fac_123'}, {'factors': ['VSTD20', 'STOA', 'VolSurge5', 'Mom60', 'TurnoverStd20', 'VMIN10', 'GrossMargin', 'CFP_ttm'], 'weights': {'CFP_ttm': 0.2991346082315521, 'GrossMargin': 0.2095294521008854, 'Mom60': 0.12124008470117403, 'STOA': 0.007775123003495552, 'TurnoverStd20': 0.06479269169579631, 'VMIN10': 0.06479269169579631, 'VSTD20': 0.11662684505243333, 'VolSurge5': 0.11610850351886697}, 'directions': {'CFP_ttm': -1, 'GrossMargin': -1, 'Mom60': -1, 'STOA': -1, 'TurnoverStd20': -1, 'VMIN10': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_150', 'name': 'fac_150'}, {'factors': ['VSTD20', 'BBI', 'VMIN10', 'DebtToAssets'], 'weights': {'BBI': 0.3535353535353535, 'DebtToAssets': 0.25252525252525254, 'VMIN10': 0.1414141414141414, 'VSTD20': 0.25252525252525254}, 'directions': {'BBI': -1, 'DebtToAssets': -1, 'VMIN10': -1, 'VSTD20': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_155', 'name': 'fac_155'}, {'factors': ['VSTD20', 'BBI', 'VMIN10'], 'weights': {'BBI': 0.4888276706458524, 'VMIN10': 0.2050811141720232, 'VSTD20': 0.30609121518212423}, 'directions': {'BBI': -1, 'VMIN10': -1, 'VSTD20': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_157', 'name': 'fac_157'}, {'factors': ['VSTD20', 'BBI', 'VolSurge5'], 'weights': {'BBI': 0.5123975931918757, 'VSTD20': 0.35442837219914053, 'VolSurge5': 0.1331740346089838}, 'directions': {'BBI': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_163', 'name': 'fac_163'}, {'factors': ['IndexChange', 'ConceptHeat'], 'weights': {'ConceptHeat': 0.5, 'IndexChange': 0.5}, 'directions': {'ConceptHeat': 1, 'IndexChange': 1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_177', 'name': 'fac_177'}, {'factors': ['Mom10'], 'weights': {'Mom10': 1}, 'directions': {'Mom10': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_180', 'name': 'fac_180'}, {'factors': ['VSTD20', 'LnMktCap'], 'weights': {'LnMktCap': 0.5, 'VSTD20': 0.5}, 'directions': {'LnMktCap': 1, 'VSTD20': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_183', 'name': 'fac_183'}, {'factors': ['Mom5', 'VSTD20'], 'weights': {'Mom5': 0.5, 'VSTD20': 0.5}, 'directions': {'Mom5': -1, 'VSTD20': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_184', 'name': 'fac_184'}, {'factors': ['Brk20', 'Brk60', 'VSTD20', 'STOA', 'VolSurge5', 'TurnoverStd20', 'Mom60', 'VMA10'], 'weights': {'Brk20': 0.1305175601864844, 'Brk60': 0.09090909090909093, 'Mom60': 0.07407016718110665, 'STOA': 0.08370794031017725, 'TurnoverStd20': 0.07407016718110665, 'VMA10': 0.07407016718110665, 'VSTD20': 0.32345325977966316, 'VolSurge5': 0.14920164727126445}, 'directions': {'Brk20': -1, 'Brk60': -1, 'Mom60': -1, 'STOA': -1, 'TurnoverStd20': -1, 'VMA10': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_115', 'name': 'fac_115'}, {'factors': ['Brk20', 'Brk60', 'VSTD20', 'STOA', 'VolSurge5', 'TurnoverStd20', 'Mom60', 'VMIN10'], 'weights': {'Brk20': 0.1671685565579793, 'Brk60': 0, 'Mom60': 0.08452392845880577, 'STOA': 0.08133223730105849, 'TurnoverStd20': 0.08452392845880577, 'VMIN10': 0, 'VSTD20': 0.36254728446895024, 'VolSurge5': 0.21990406475440027}, 'directions': {'Brk20': -1, 'Brk60': -1, 'Mom60': -1, 'STOA': -1, 'TurnoverStd20': -1, 'VMIN10': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_116', 'name': 'fac_116'}, {'factors': ['Brk20', 'Brk60', 'VSTD20', 'STOA', 'VolSurge5', 'TurnoverStd20', 'Mom60', 'VMA5'], 'weights': {'Brk20': 0.1681792154214631, 'Brk60': 0, 'Mom60': 0.08553458732228952, 'STOA': 0.07626879654684057, 'TurnoverStd20': 0.08553458732228952, 'VMA5': 0, 'VSTD20': 0.3594913833524853, 'VolSurge5': 0.22499143003463212}, 'directions': {'Brk20': -1, 'Brk60': -1, 'Mom60': -1, 'STOA': -1, 'TurnoverStd20': -1, 'VMA5': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_119', 'name': 'fac_119'}, {'factors': ['Brk20', 'Brk60', 'VSTD20', 'STOA', 'VolSurge5', 'TurnoverStd20', 'Mom60', 'emo_chg5'], 'weights': {'Brk20': 0.0486797082613045, 'Brk60': 0.08486742174241868, 'Mom60': 0.0486797082613045, 'STOA': 0.0486797082613045, 'TurnoverStd20': 0.0486797082613045, 'VSTD20': 0.18682722923579484, 'VolSurge5': 0.14932616951017325, 'emo_chg5': 0.38426034646639523}, 'directions': {'Brk20': -1, 'Brk60': -1, 'Mom60': -1, 'STOA': -1, 'TurnoverStd20': -1, 'VSTD20': -1, 'VolSurge5': -1, 'emo_chg5': 1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_121', 'name': 'fac_121'}, {'factors': ['VSTD20', 'STOA', 'VolSurge5', 'DebtToAssets', 'VMIN10', 'VMAX10', 'Mom5', 'STO20'], 'weights': {'DebtToAssets': 0.38754578589165145, 'Mom5': 0.07055924125672217, 'STO20': 0.07055924125672217, 'STOA': 0.07055924125672217, 'VMAX10': 0.07055924125672217, 'VMIN10': 0.07055924125672217, 'VSTD20': 0.1270066342620999, 'VolSurge5': 0.1326513735626377}, 'directions': {'DebtToAssets': -1, 'Mom5': -1, 'STO20': -1, 'STOA': -1, 'VMAX10': -1, 'VMIN10': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_124', 'name': 'fac_124'}, {'factors': ['VSTD20'], 'weights': {'VSTD20': 1}, 'directions': {'VSTD20': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_128', 'name': 'fac_128'}, {'factors': ['VSTD20', 'STOA', 'VolSurge5', 'Mom60', 'TurnoverStd20', 'VMIN10', 'Mom5', 'GrossMargin'], 'weights': {'GrossMargin': 0.26186176282936524, 'Mom5': 0.09582119183011654, 'Mom60': 0.09582119183011654, 'STOA': 0.01149854301961398, 'TurnoverStd20': 0.09582119183011654, 'VMIN10': 0.012341769507719006, 'VSTD20': 0.2551227733933833, 'VolSurge5': 0.17171157575956886}, 'directions': {'GrossMargin': -1, 'Mom5': -1, 'Mom60': -1, 'STOA': -1, 'TurnoverStd20': -1, 'VMIN10': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_139', 'name': 'fac_139'}, {'factors': ['VSTD20', 'STOA', 'VolSurge5', 'Mom60', 'TurnoverStd20', 'VMIN10', 'Mom5', 'VMA10'], 'weights': {'Mom5': 0.08623907264710488, 'Mom60': 0.08623907264710488, 'STOA': 0.08548016880781037, 'TurnoverStd20': 0.08623907264710488, 'VMA10': 0.08623907264710488, 'VMIN10': 0.16888370074627845, 'VSTD20': 0.3144407672103868, 'VolSurge5': 0.08623907264710488}, 'directions': {'Mom5': -1, 'Mom60': -1, 'STOA': -1, 'TurnoverStd20': -1, 'VMA10': -1, 'VMIN10': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_140', 'name': 'fac_140'}, {'factors': ['VSTD20', 'STOA', 'VolSurge5', 'Mom60', 'TurnoverStd20', 'VMIN10', 'Mom5', 'VMA5'], 'weights': {'Mom5': 0.09582119183011654, 'Mom60': 0.09582119183011654, 'STOA': 0.09582119183011654, 'TurnoverStd20': 0.09582119183011654, 'VMA5': 0.0030662781385637143, 'VMIN10': 0.0791337396305181, 'VSTD20': 0.34686665852569815, 'VolSurge5': 0.18764855638475386}, 'directions': {'Mom5': -1, 'Mom60': -1, 'STOA': -1, 'TurnoverStd20': -1, 'VMA5': -1, 'VMIN10': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_141', 'name': 'fac_141'}, {'factors': ['VSTD20', 'STOA', 'VolSurge5', 'Mom60', 'TurnoverStd20', 'VMIN10', 'Mom5', 'emo_chg5'], 'weights': {'Mom5': 0.0776151653823944, 'Mom60': 0.0776151653823944, 'STOA': 0.0776151653823944, 'TurnoverStd20': 0.0776151653823944, 'VMIN10': 0.0776151653823944, 'VSTD20': 0.3132610166965744, 'VolSurge5': 0.14591651091890148, 'emo_chg5': 0.15274664547255218}, 'directions': {'Mom5': -1, 'Mom60': -1, 'STOA': -1, 'TurnoverStd20': -1, 'VMIN10': -1, 'VSTD20': -1, 'VolSurge5': -1, 'emo_chg5': 1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_142', 'name': 'fac_142'}, {'factors': ['VSTD20', 'STOA', 'VolSurge5', 'Mom60', 'TurnoverStd20', 'Mom5', 'GrossMargin', 'CFP_ttm'], 'weights': {'CFP_ttm': 0.30561387740113166, 'GrossMargin': 0.21600872127046503, 'Mom5': 0.07127196086537595, 'Mom60': 0.07127196086537595, 'STOA': 0.00855263530384511, 'TurnoverStd20': 0.07127196086537595, 'VSTD20': 0.12828952955767667, 'VolSurge5': 0.12771935387075367}, 'directions': {'CFP_ttm': -1, 'GrossMargin': -1, 'Mom5': -1, 'Mom60': -1, 'STOA': -1, 'TurnoverStd20': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_143', 'name': 'fac_143'}, {'factors': ['VSTD20', 'STOA', 'VolSurge5', 'Mom60', 'TurnoverStd20', 'Mom5', 'GrossMargin', 'VMA5'], 'weights': {'GrossMargin': 0.2659023724611307, 'Mom5': 0.0970185726922522, 'Mom60': 0.0970185726922522, 'STOA': 0.011642228723070257, 'TurnoverStd20': 0.0970185726922522, 'VMA5': 0, 'VSTD20': 0.25070375332259504, 'VolSurge5': 0.18069592741644744}, 'directions': {'GrossMargin': -1, 'Mom5': -1, 'Mom60': -1, 'STOA': -1, 'TurnoverStd20': -1, 'VMA5': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_144', 'name': 'fac_144'}, {'factors': ['VSTD20', 'STOA', 'VolSurge5', 'DebtToAssets', 'Brk60', 'TurnoverStd20', 'Mom5', 'GrossMargin'], 'weights': {'Brk60': 0.44306473286803916, 'DebtToAssets': 0.18000030774211412, 'GrossMargin': 0.09265544047246373, 'Mom5': 0.03620804746708599, 'STOA': 0.03620804746708599, 'TurnoverStd20': 0.03620804746708599, 'VSTD20': 0.10758424727800328, 'VolSurge5': 0.06807112923812168}, 'directions': {'Brk60': -1, 'DebtToAssets': -1, 'GrossMargin': -1, 'Mom5': -1, 'STOA': -1, 'TurnoverStd20': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_149', 'name': 'fac_149'}, {'factors': ['VSTD20', 'STOA', 'VolSurge5', 'DebtToAssets', 'Brk60', 'TurnoverStd20', 'Mom5', 'Alpha12'], 'weights': {'Alpha12': 0, 'Brk60': 0.4633492201674762, 'DebtToAssets': 0.19910790345360307, 'Mom5': 0.04354672729909394, 'STOA': 0.04354672729909394, 'TurnoverStd20': 0.04354672729909394, 'VSTD20': 0.12503484715934246, 'VolSurge5': 0.0818678473222966}, 'directions': {'Alpha12': -1, 'Brk60': -1, 'DebtToAssets': -1, 'Mom5': -1, 'STOA': -1, 'TurnoverStd20': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_151', 'name': 'fac_151'}, {'factors': ['VSTD20', 'STOA', 'VolSurge5', 'DebtToAssets', 'Brk60', 'TurnoverStd20', 'Mom5', 'SP_ttm'], 'weights': {'Brk60': 0.24868519909842224, 'DebtToAssets': 0.28837820140049186, 'Mom5': 0.059378805894791824, 'SP_ttm': 0, 'STOA': 0.059378805894791824, 'TurnoverStd20': 0.059378805894791824, 'VSTD20': 0.163329243616003, 'VolSurge5': 0.12147093820070733}, 'directions': {'Brk60': -1, 'DebtToAssets': -1, 'Mom5': -1, 'SP_ttm': -1, 'STOA': -1, 'TurnoverStd20': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_152', 'name': 'fac_152'}, {'factors': ['TurnoverStd20', 'VSTD20', 'VMIN10', 'VolShrink', 'VMAX10', 'VMA5'], 'weights': {'TurnoverStd20': 0, 'VMA5': 0.061466672204367086, 'VMAX10': 0.22434416204473145, 'VMIN10': 0.32875410594468135, 'VSTD20': 0.38543505980622006, 'VolShrink': 0}, 'directions': {'TurnoverStd20': -1, 'VMA5': -1, 'VMAX10': -1, 'VMIN10': -1, 'VSTD20': -1, 'VolShrink': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_158', 'name': 'fac_158'}, {'factors': ['TurnoverStd20', 'VSTD20', 'VMA5', 'VMIN10'], 'weights': {'TurnoverStd20': 0.00802174838973816, 'VMA5': 0.011584045602926092, 'VMIN10': 0.04685078801348569, 'VSTD20': 0.9335434179938501}, 'directions': {'TurnoverStd20': -1, 'VMA5': -1, 'VMIN10': -1, 'VSTD20': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_161', 'name': 'fac_161'}, {'factors': ['TurnoverStd20', 'VSTD20', 'VMIN10', 'VMAX10', 'VolSurge5'], 'weights': {'TurnoverStd20': 0, 'VMAX10': 0.25638890822572724, 'VMIN10': 0.24817184706860615, 'VSTD20': 0.4954392447056665, 'VolSurge5': 0}, 'directions': {'TurnoverStd20': -1, 'VMAX10': -1, 'VMIN10': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_164', 'name': 'fac_164'}, {'factors': ['TurnoverStd20', 'VSTD20', 'VMIN10', 'VMAX10'], 'weights': {'TurnoverStd20': 0, 'VMAX10': 0.2586263906809873, 'VMIN10': 0.2359407408231207, 'VSTD20': 0.505432868495892}, 'directions': {'TurnoverStd20': -1, 'VMAX10': -1, 'VMIN10': -1, 'VSTD20': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_165', 'name': 'fac_165'}, {'factors': ['TurnoverStd20', 'VSTD20', 'VMA5', 'VMAX10', 'VolSurge5', 'VMIN10'], 'weights': {'TurnoverStd20': 0, 'VMA5': 0, 'VMAX10': 0.25100712232464245, 'VMIN10': 0.2501327028824768, 'VSTD20': 0.4314811353230429, 'VolSurge5': 0.06737903946983788}, 'directions': {'TurnoverStd20': -1, 'VMA5': -1, 'VMAX10': -1, 'VMIN10': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_166', 'name': 'fac_166'}, {'factors': ['Mom60', 'VSTD20', 'VMAX10', 'VMIN10'], 'weights': {'Mom60': 0, 'VMAX10': 0.1811252545543384, 'VMIN10': 0.25285085535785634, 'VSTD20': 0.5660238900878052}, 'directions': {'Mom60': -1, 'VMAX10': -1, 'VMIN10': -1, 'VSTD20': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_167', 'name': 'fac_167'}, {'factors': ['Mom60', 'VSTD20', 'VMAX10', 'VMIN10'], 'weights': {'Mom60': 0, 'VMAX10': 0.19923778000977224, 'VMIN10': 0.27813594089364196, 'VSTD20': 0.5226262790965858}, 'directions': {'Mom60': -1, 'VMAX10': -1, 'VMIN10': -1, 'VSTD20': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_168', 'name': 'fac_168'}, {'factors': ['Mom60', 'VSTD20', 'VMAX10', 'VolSurge5', 'VMIN10', 'Alpha1'], 'weights': {'Alpha1': 0.021511053001997703, 'Mom60': 0, 'VMAX10': 0.23964831657625932, 'VMIN10': 0.2517044469391999, 'VSTD20': 0.40075527591897403, 'VolSurge5': 0.08638090756356906}, 'directions': {'Alpha1': -1, 'Mom60': -1, 'VMAX10': -1, 'VMIN10': -1, 'VSTD20': -1, 'VolSurge5': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_169', 'name': 'fac_169'}, {'factors': ['Mom60', 'VSTD20', 'VMIN10'], 'weights': {'Mom60': 0, 'VMIN10': 0.2157257502977462, 'VSTD20': 0.7842742497022539}, 'directions': {'Mom60': -1, 'VMIN10': -1, 'VSTD20': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_170', 'name': 'fac_170'}, {'factors': ['Mom60', 'VSTD20'], 'weights': {'Mom60': 0, 'VSTD20': 1}, 'directions': {'Mom60': -1, 'VSTD20': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_171', 'name': 'fac_171'}, {'factors': ['FlowCapToday', 'VSTD20', 'VMIN10', 'DebtToAssets', 'emo_chg5', 'SUE'], 'weights': {'DebtToAssets': 0.20523791795162707, 'FlowCapToday': 0, 'SUE': 0, 'VMIN10': 0.3048304385893259, 'VSTD20': 0.40660504877068654, 'emo_chg5': 0.08332659468836057}, 'directions': {'DebtToAssets': -1, 'FlowCapToday': 1, 'SUE': -1, 'VMIN10': -1, 'VSTD20': -1, 'emo_chg5': 1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_192', 'name': 'fac_192'}, {'factors': ['VSTD20', 'BBI'], 'weights': {'BBI': 0.720807709788426, 'VSTD20': 0.27919229021157393}, 'directions': {'BBI': -1, 'VSTD20': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_193', 'name': 'fac_193'}, {'factors': ['FlowCapToday', 'VSTD20', 'VMIN10'], 'weights': {'FlowCapToday': 0, 'VMIN10': 0.5088559672384323, 'VSTD20': 0.49114403276156765}, 'directions': {'FlowCapToday': 1, 'VMIN10': -1, 'VSTD20': -1}, 'buy_threshold': 70, 'entry_style': 'unclassified', 'id': 'fac_194', 'name': 'fac_194'}],
    'factor_thresholds': {},
    'financial_bands': {'BP': {'scale': 1}, 'CFP_ttm': {'scale': 1}, 'DP': {'scale': 5}, 'DebtToAssets': {'offset': 100, 'scale': 100}, 'EP_ttm': {'scale': 1}, 'GrossMargin': {'scale': 40}, 'NetMargin': {'scale': 20}, 'ROE': {'scale': 20}, 'SP_ttm': {'scale': 1}, 'SUE': {'scale': 30}, 'YoyNetProfit': {'scale': 30}},
    'flow_5d_scales': {'mild_in': 1.05, 'mild_out': 0.85, 'neutral': 1, 'strong_in': 1.1, 'strong_out': 0.7},
    'flow_bands': {'mild_in_pct': 1, 'mild_out_pct': -1, 'strong_in_pct': 3, 'strong_out_pct': -3},
    'flow_blend_hi': 1.2,
    'flow_blend_lo': 0.8,
    'flow_blend_pct': 0.2,
    'flow_factor_enabled': True,
    'flow_posrel_high': 1.3,
    'flow_r_ma5_shrink': 0.95,
    'flow_r_ma5_surge': 1,
    'flow_r_yest_shrink': 1,
    'flow_r_yest_surge': 1.2,
    'flow_snapshot_ttl_sec': 2700,
    'flow_today_scales': {'mild_in': 1.025, 'mild_out': 0.95, 'neutral': 1, 'strong_in': 1.05, 'strong_out': 0.9},
    'full_scan_batch_symbols': 120,
    'full_scan_slices_per_tick': 1,
    'fuyao_buckets_enabled': False,
    'fuyao_buckets_max_age_days': 0,
    'fuyao_buckets_min_coverage_pct': 0,
    'fuyao_fin_bands': {'Accruals': {'offset': 0.12334, 'scale': 0.194028}, 'DebtRatioQ': {'offset': 0.882562, 'scale': 0.76221}, 'EquityMultiplier': {'offset': 7.31165, 'scale': 6.191618}, 'FCF': {'scale': 4518140605.710001}, 'FCFYield': {'scale': 0.180138}, 'GrossMarginQ': {'scale': 0.625614}, 'NetMarginQ': {'scale': 0.380078}, 'RDRatio': {'scale': 0.190081}},
    'fuyao_fin_enabled': True,
    'fuyao_hotlist_bands': {},
    'fuyao_hotlist_enabled': False,
    'fuyao_hotlist_max_age_days': 0,
    'fuyao_limit_stats_bands': {},
    'fuyao_limit_stats_enabled': False,
    'fuyao_meta_enabled': False,
    'fuyao_meta_max_age_days': 0,
    'fuyao_news_bands': {},
    'fuyao_news_enabled': False,
    'fuyao_news_max_age_days': 0,
    'fuyao_news_risk_enabled': True,
    'fuyao_news_risk_min_abs_score': 0.7,
    'gf_below_ma5_score': 8,
    'gf_event_age_drop': 20,
    'gf_event_age_span': 4,
    'gf_event_fresh_age': 1,
    'gf_event_max_score': 25,
    'gf_event_min_score': 5,
    'gf_event_stale_age': 5,
    'gf_event_window_days': 5,
    'gf_gain_full': 0.25,
    'gf_gain_max_score': 35,
    'gf_gain_span': 0.15,
    'gf_gain_start': 0.1,
    'gf_heavy_ratio': 1.5,
    'gf_heavy_score': 10,
    'gf_min_bars': 20,
    'gf_propagation_discount': 0.7,
    'gf_score_threshold': 60,
    'gf_shadow_ratio': 0.4,
    'gf_shadow_score': 7,
    'gf_stall_pct': 1,
    'gf_stall_score': 15,
    'gf_surge_step_pct': 0.05,
    'gf_surge_window': 3,
    'gf_weakness_max_score': 40,
    'good_news_fade_kind': 'good_news_fade',
    'group_floor_market': 0.45,
    'group_floor_stock': 0.35,
    'hc_below_ma5_score': 10,
    'hc_consec_down_days': 2,
    'hc_consec_down_score': 8,
    'hc_div_full_score': 40,
    'hc_div_heavy_ratio': 1.5,
    'hc_div_stall_pct': 2,
    'hc_gain_base_score': 15,
    'hc_gain_span': 0.2,
    'hc_gain_start': 0.3,
    'hc_gain_step_score': 15,
    'hc_gain_window': 20,
    'hc_high_window': 60,
    'hc_last3_window': 3,
    'hc_min_bars': 60,
    'hc_pos_base_score': 15,
    'hc_pos_span': 0.08,
    'hc_pos_start': 0.92,
    'hc_pos_step_score': 15,
    'hc_position_max_score': 30,
    'hc_score_threshold': 70,
    'hc_shadow_ratio': 0.4,
    'hc_shadow_score': 12,
    'hc_weakness_max_score': 30,
    'held_protect_channel_enabled': True,
    'held_protect_poll_interval_sec': 2,
    'high_churn_kind': 'high_churn',
    'holiday_block_new': False,
    'holiday_long_closed_run': 5,
    'holiday_long_pre_max': 3,
    'holiday_scales': {'long1': 0.4, 'long2': 0.6, 'long3': 0.75, 'small1': 0.7, 'small2': 0.85, 'weekend': 0.85},
    'holiday_small_closed_run': 3,
    'holiday_small_pre_max': 2,
    'holiday_weekend_closed_run': 2,
    'holiday_weekend_pre_max': 2,
    'idle_exit_cfg': {'enabled': True, 'min_hold_days': 5, 'amp_lookback_days': 5, 'max_daily_amp_pct': 1.0, 'high_giveback_pct': 0.2, 'max_wait_sec': 1800, 'trail_retr_pct': 0.4, 'stage2_max_wait_sec': 1800, 'respect_manual_hold_only': True, 'stage1_fraction': 0.5, 'max_attempts': 99},
    'index_bands': {'deep': -2.0, 'shallow': -1.0},
    'index_scales': {'deep': 0.4, 'mid': 0.7, 'shallow': 1},
    'industry_cap_pct': 35.0,
    'industry_map': {},
    'kelly_clamp': [0.6, 1.15],
    'kelly_edge_gain': 1.1,
    'kelly_lambda': 0.5,
    'kelly_min_prob': 0.52,
    'kelly_no_edge': 0.6,
    'ladder_buy_amount': 20000.0,
    'ld_big_face_ratio': 0.97,
    'ld_big_loss_ratio': 0.97,
    'ld_big_loss_score': 20,
    'ld_board_base_boards': 2,
    'ld_board_base_score': 12,
    'ld_board_full_boards': 5,
    'ld_board_max_score': 30,
    'ld_board_score_base': 12,
    'ld_board_score_full': 30,
    'ld_board_score_span': 18,
    'ld_board_span_boards': 3,
    'ld_board_span_score': 18,
    'ld_huge_volume_ratio': 2,
    'ld_huge_volume_score': 10,
    'ld_min_bars': 10,
    'ld_min_boards': 2,
    'ld_min_score': 65,
    'ld_phase_score': 10,
    'ld_retreat_cap': 30,
    'ld_retreat_max_score': 30,
    'ld_retreat_phase_keys': ['\u9000\u6f6e'],
    'ld_retreat_tokens': ['\u9000\u6f6e'],
    'ld_score_big_face': 20,
    'ld_score_huge_volume': 10,
    'ld_score_phase': 10,
    'ld_score_sector_drop': 20,
    'ld_score_threshold': 65,
    'ld_score_touched': 15,
    'ld_seal_tolerance': 0.995,
    'ld_sector_drop_ratio': 0.5,
    'ld_sector_drop_score': 20,
    'ld_touch_tolerance': 0.998,
    'ld_touched_score': 15,
    'ld_vol_window': 5,
    'ld_weakness_cap': 40,
    'ld_weakness_max_score': 40,
    'leader_decay_kind': 'leader_decay',
    'live_rules': {'captured_at': '2026-12-21T14:45:00+08:00', 'source': 'gz:/var/lib/quant-trading-v2/auth.json+applied_factors.json (whitelist+factors re-pulled 2026-12-21 after double_bump production reopen; other sections keep prior export values)', 'account_key': 'quant_config_json_v1', 'account_user_id': 'u_1785377969825355000', 'enabled_strategies': ['dragon', 'double_bump', 'n_shape', 'fac_118', 'fac_117', 'fac_136', 'fac_135', 'fac_134', 'fac_133', 'fac_130', 'fac_131', 'fac_129', 'fac_137', 'fac_123', 'fac_150', 'fac_155', 'fac_157', 'fac_163', 'fac_177', 'fac_180', 'fac_183', 'fac_184', 'fac_115', 'fac_116', 'fac_119', 'fac_121', 'fac_124', 'fac_128', 'fac_139', 'fac_140', 'fac_141', 'fac_142', 'fac_143', 'fac_144', 'fac_149', 'fac_151', 'fac_152', 'fac_158', 'fac_161', 'fac_164', 'fac_165', 'fac_166', 'fac_167', 'fac_168', 'fac_169', 'fac_170', 'fac_171', 'fac_192', 'fac_193', 'fac_194'], 'applied_factor_ids': ['fac_1', 'fac_118', 'fac_117', 'fac_136', 'fac_135', 'fac_134', 'fac_133', 'fac_130', 'fac_131', 'fac_129', 'fac_138', 'fac_137', 'fac_123', 'fac_145', 'fac_150', 'fac_153', 'fac_154', 'fac_155', 'fac_157', 'fac_156', 'fac_160', 'fac_163', 'fac_162', 'fac_172', 'fac_173', 'fac_174', 'fac_175', 'fac_176', 'fac_177', 'fac_178', 'fac_179', 'fac_180', 'fac_181', 'fac_182', 'fac_183', 'fac_184', 'fac_185', 'fac_115', 'fac_116', 'fac_119', 'fac_121', 'fac_124', 'fac_128', 'fac_139', 'fac_140', 'fac_141', 'fac_142', 'fac_143', 'fac_144', 'fac_149', 'fac_151', 'fac_152', 'fac_158', 'fac_161', 'fac_164', 'fac_165', 'fac_166', 'fac_167', 'fac_168', 'fac_169', 'fac_170', 'fac_171', 'fac_192', 'fac_193', 'fac_194'], 'qmt': {'enabled': True, 'mode': 'auto', 'gateway_url': 'http://127.0.0.1:8789', 'price_type': 'limit', 'fixed_amount': 40000, 'max_positions': 0, 'initial_capital': 100000, 'strategies': ['dragon', 'double_bump', 'n_shape', 'fac_118', 'fac_117', 'fac_136', 'fac_135', 'fac_134', 'fac_133', 'fac_130', 'fac_131', 'fac_129', 'fac_137', 'fac_123', 'fac_150', 'fac_155', 'fac_157', 'fac_163', 'fac_177', 'fac_180', 'fac_183', 'fac_184', 'fac_115', 'fac_116', 'fac_119', 'fac_121', 'fac_124', 'fac_128', 'fac_139', 'fac_140', 'fac_141', 'fac_142', 'fac_143', 'fac_144', 'fac_149', 'fac_151', 'fac_152', 'fac_158', 'fac_161', 'fac_164', 'fac_165', 'fac_166', 'fac_167', 'fac_168', 'fac_169', 'fac_170', 'fac_171', 'fac_192', 'fac_193', 'fac_194'], 'timeout_sec': 10, 'subscription_recognize': False, 'subscription_cancel_guard': False, 'miss_heartbeat_sec': 120, 'daily_max_buys': 0, 'daily_budget_amount': 0, 'min_buy_price': 0, 'entry_pullback_pct': 0.7, 'entry_pullback_max_gap_pct': 0, 'entry_timeout_sec': 300, 'max_signal_vwap_premium_pct': 5, 'max_signal_vwap_premium_shadow': False, 'min_order_amount': 10000, 'auto_sell_all_sources': True, 'auto_sell': True, 'sell_unified_mode': 'shadow', 'advice': {'add_reopen_drawdown_pct': -5, 'add_signal_active': True, 'hold_min_profit_pct': 0}, 'discipline': {'stop_loss_pct': 0, 'take_profit_pct': 0, 'max_pullback_pct': 0, 'deep_stop_mult': 0, 'buy_confirm_min': 0, 'buy_confirm_high_sec': 0, 'exit_confirm_min': 0, 'trail_confirm_min': 0, 'probe_sec': 0, 'high_conf_threshold': 0, 'sell_signal_max_age_sec': 0, 'max_extends': 0}, 'halted': False, 'signal_gone_cancel_sec': 0, 'cancel_stale_sec': 0, 'close_sweep_at': 0, 'money': {'cash_reserve_ratio': 0, 'min_reserve_amount': 0}, 'settle': {'enabled': False, 'mode': '', 'at': 0}, 'risk_gate': {'day_loss_limit_pct': 0, 'sector_value_pct': 35, 'sector_value_shadow': False, 'concept_value_pct': 35, 'concept_value_shadow': False, 'risk_per_trade_pct': 0.5, 'risk_budget_shadow': True, 'single_stock_value_pct': 35, 'stale_quote_ms': 30000, 'limit_up_block_buy': True, 'limit_down_block_sell': True, 'max_order_amount': 0, 'cross_check_pct': 0}, 'auto_risk_caution': True}, 'sizing': {'enabled': False, 'floor': 0, 'cap': 0, 'kelly_lambda': 0, 'kelly_min_prob': 0, 'vol_target_pct': 0, 'vol_clamp_lo': 0, 'vol_clamp_hi': 0, 'breadth_missing_scale': 0, 'macro_lead_days': 0, 'macro_event_day_scale': 0, 'llm_bearish_scale': 0, 'max_total_position_pct': 0, 'per_trade_position_pct': 0, 'per_trade_position_max_pct': 0, 'cluster_cap_pct': 35, 'cluster_rho': 0, 'max_drawdown_pct': 0, 'stoploss_guard_count': 0, 'stoploss_guard_window_days': 0, 'sl_offset_per_pct': 0, 'sl_offset_cap': 0, 'tp_offset_per_pct': 0, 'tp_offset_cap': 0, 'sl_offset_min_index_drop': 0, 'bear_sl_tighten_pt': 0, 'sell_boost_level': '', 't': {}, 'flow_factor': {}, 'evo': {}}, 'strategy': {'dragon': {'f1_seal_weight': 0.3, 'f2_resonance_weight': 0.25, 'f3_premium_weight': 0.2, 'f4_rs_weight': 0.25, 'pullback_max_pct': 0.05, 'breaker_sell_half_pct': 0.08, 'breaker_sell_all_pct': 0.12, 'buy_pullback_sell_half_pct': 0.05, 'buy_pullback_sell_all_pct': 0.08, 'buy_day_close_below': 0.03, 'next_open_if_below': 0.05, 'take_profit_pct': 0}, 'double_bump': {'first_break_volume_multiple': 1.5, 'second_break_volume_multiple': 1.5, 'adjust_vol_ratio_max': 3, 'adjust_days_overflow': 6, 'min_change_pct': 0, 'position_weight': 0.3, 'ma_weight': 0.3, 'volume_weight': 0.4, 'double_bump_take_profit_pct': 0.15}, 'n_shape': {'n_pattern_score_threshold': 60, 'hard_stop_loss': 0.08}, 'dragon_return': {'stop_loss_pct': 0.05, 'take_profit_pct': 0.25, 'max_hold_days': 8, 'target1_multiplier': 1, 'target2_multiplier': 1.25, 'trailing_drawback': 0.08}, 'momentum': {'volume_price_weight': 40, 'macd_weight': 30, 'trend_weight': 30, 'signal_threshold': 0, 'buy_signal_threshold': 0, 'momentum_gate_enabled': False, 'momentum_delta_tol': 0}, 'macro_gate': {'enabled': False, 'levels': None, 'min_confidence': 0, 'block_n_shape': False, 'block_momentum': False}, 'short': {'enabled': None, 'high_churn_min': 0, 'break_down_min': 0, 'leader_decay_min': 0, 'good_news_fade_min': 0, 'margin_rate': 0, 'annual_fee_rate': 0}}, 'paper': {'enabled': True, 'fixed_amount': 0, 'max_positions': 0, 'initial_capital': 0, 'auto_sell': True, 'discipline': {'stop_loss_pct': 0, 'take_profit_pct': 0, 'max_pullback_pct': 0, 'deep_stop_mult': 0, 'buy_confirm_min': 0, 'buy_confirm_high_sec': 0, 'exit_confirm_min': 0, 'trail_confirm_min': 0, 'probe_sec': 0, 'high_conf_threshold': 0, 'sell_signal_max_age_sec': 0, 'max_extends': 0}, 'strategies': ['dragon', 'double_bump', 'n_shape', 'dragon_return', 'momentum', 'fac_1', 'fac_118', 'fac_117', 'fac_131', 'fac_145', 'fac_150'], 'short_capital': 0, 'short_margin_rate': 0, 'short_fee_annual': 0, 'short_fixed_amount': 0, 'short_stop_loss_pct': 0}, 'risk_ctrl': {'compliance': {'compliance_mode': False}, 'm8_enabled': False, 'm8_portfolio_drawdown_pct': 0, 'per_stock_max': 0}, 'runtime': {'trim_after_hours': False, 'trim_interval_min': 0, 'feed_interval_sec': 0, 'qmt_feed_enabled': False, 'qmt_feed_interval_sec': 0, 'qmt_feed_coverage_min_pct': 0, 'qmt_feed_volume_to_shares': 0, 'monitor_pool_hot_max': 0, 'scoring_interval_sec': 0, 'review_max_stocks': 0}, 'position': {'max_total_position_pct': 0, 'auto_track_signals': False, 'atr_enabled': False, 'atr_stop_mult': 0, 'daily_drop_alert_pct': 5}, 'enhance': {'news_decay_enabled': False, 'news_decay_half_life_min': 0, 'auction_signal_enabled': False, 'factor_dedup_enabled': False, 'news_impact_enabled': False, 'sector_linkage_enabled': False, 'market_state_enabled': False, 'orderflow_enabled': False, 'dynweight_enabled': False, 't0_enabled': False, 'tech_filter': {'kdj_j_max': 0, 'ma_filter': ''}}, 'signal_ctl': {}, 'emotion_cycle': {'emo_ice_board_max': 0, 'emo_ice_limitup_max': 0, 'emo_ice_blast_min': 0, 'emo_start_board_max': 0, 'emo_start_limitup_min': 0, 'emo_start_limitup_max': 0, 'emo_start_blast_min': 0, 'emo_start_blast_max': 0, 'emo_ferment_board_max': 0, 'emo_ferment_limitup_min': 0, 'emo_ferment_limitup_max': 0, 'emo_ferment_blast_max': 0, 'emo_climax_board_min': 0, 'emo_climax_limitup_min': 0, 'emo_climax_blast_max': 0, 'emo_diverge_board_drop': 0, 'emo_diverge_limitup_drop': 0, 'emo_diverge_blast_rise': 0, 'emo_retreat_board_max': 0, 'emo_retreat_limitup_max': 0, 'emo_retreat_blast_min': 0, 'emo_breadth_ice_down_ratio': 0, 'emo_breadth_retreat_down_ratio': 0}, 'concept': {'enabled': False, 'shadow': False, 'min_coverage_pct': 0, 'max_staleness_hours': 0}, 'main_sector': {'sector_constituent_top_n': 0}, 'theme': {'black_list': None}},
    'live_tradable_codes': ['a_share'],
    'llm_bearish_scale': 0.5,
    'lot_size': 100,
    'ma10_window': 10,
    'ma20_window': 20,
    'ma5_window': 5,
    'ma_period': '1d',
    'ma_window': 5,
    'macro_event_day_scale': 0.3,
    'macro_lead_curve': [0.9, 0.85, 0.8, 0.7, 0.5],
    'macro_lead_days': 5,
    'macro_window_scales': {'high': 0.5, 'low': 1, 'medium': 0.8},
    'market_scale_ceiling_margin': 0.9,
    'market_state_enabled': False,
    'max_drawdown_pct': 0.1,
    'max_ops_per_min': 6,
    'max_positions': 0,
    'max_signal_vwap_premium_pct': 5.0,
    'max_signal_vwap_premium_pct_n_shape': -1,
    'max_total_position_pct': 1,
    'min_bars': 30,
    'min_cash_after_reserve_pct': 0.0,
    'min_cash_reserve': 0.0,
    'min_open_lots': 2,
    'min_order_amount': 10000,
    'min_price': 0.01,
    'min_volume': 1.0,
    'minute_macd_observe_cache_ttl_sec': 60,
    'minute_macd_observe_consume_kinds': [],
    'minute_macd_observe_enabled': 0,
    'minute_macd_observe_fast': 12,
    'minute_macd_observe_fetch_count': 480,
    'minute_macd_observe_insufficient_ttl_sec': 30,
    'minute_macd_observe_kinds': [],
    'minute_macd_observe_max_codes_per_round': 8,
    'minute_macd_observe_min_bars': 34,
    'minute_macd_observe_prev_day_seed': 1,
    'minute_macd_observe_signal': 9,
    'minute_macd_observe_slow': 26,
    'minute_macd_observe_window_bars': 48,
    'missing_key_target_cap': 0.5,
    'n_shape_auction_best_hi': 5,
    'n_shape_auction_best_lo': 1.5,
    'n_shape_auction_best_score': 15,
    'n_shape_auction_high_score': 10,
    'n_shape_auction_low_score': 2,
    'n_shape_avg_vol_window': 20,
    'n_shape_block_cold': 0,
    'n_shape_block_overdrawn': 0,
    'n_shape_chase_max_pct': 0,
    'n_shape_closed_bars_only': 1,
    'n_shape_cold_mult': 0,
    'n_shape_confirm_observe_early': 0,
    'n_shape_crowd_block_windows': [],
    'n_shape_crowd_daily_cap': 0,
    'n_shape_crowd_enabled': 0,
    'n_shape_crowd_max_order_amount': 0,
    'n_shape_d1_calib_base': 0.2,
    'n_shape_d1_calib_slope': 0.4,
    'n_shape_d1_calibration': 0,
    'n_shape_d1_semantics': 1,
    'n_shape_d1_zero_neutral': 1,
    'n_shape_d4_macd_enabled': 1,
    'n_shape_emotion_tokens': {'block': ['\u8870\u9000'], 'climax': '\u9ad8\u6f6e', 'retreat': '\u9000\u6f6e'},
    'n_shape_excess_full_pct': 3,
    'n_shape_excess_max_score': 7,
    'n_shape_fail_days': 0,
    'n_shape_fail_drawdown_pct': 0,
    'n_shape_fib_best_hi': 0.618,
    'n_shape_fib_best_lo': 0.382,
    'n_shape_fib_best_ratio': 0.6,
    'n_shape_fib_deep_hi': 1,
    'n_shape_fib_deep_ratio': 0.4,
    'n_shape_fib_shallow_lo': 0.2,
    'n_shape_fib_shallow_ratio': 0.8,
    'n_shape_macd_cache_ttl_sec': 60,
    'n_shape_macd_fast': 12,
    'n_shape_macd_fetch_count': 480,
    'n_shape_macd_insufficient_ttl_sec': 30,
    'n_shape_macd_max_codes_per_round': 8,
    'n_shape_macd_min_bars': 34,
    'n_shape_macd_prev_day_seed': 1,
    'n_shape_macd_score': 5,
    'n_shape_macd_signal': 9,
    'n_shape_macd_slow': 26,
    'n_shape_macd_window_bars': 48,
    'n_shape_max_d1': 40,
    'n_shape_max_d2': 30,
    'n_shape_max_d3': 20,
    'n_shape_max_d4': 10,
    'n_shape_min_amount': 0,
    'n_shape_min_one_lot': 1,
    'n_shape_morph_gate': 0,
    'n_shape_observe_min': 40,
    'n_shape_overdrawn_pct': 0,
    'n_shape_overheat_atr': 0,
    'n_shape_overheat_max_pct': 0,
    'n_shape_priority': {'am_base_hhmm': 1000, 'am_end_hhmm': 1130, 'am_step': 5, 'base_score': 90, 'block_minutes': 30, 'climax_cut': 20, 'climax_floor': 20, 'close_hhmm': 1500, 'freeze_hhmm': 920, 'gold_end_hhmm': 1000, 'gold_score': 100, 'observe_min': 40, 'open_hhmm': 915, 'pm_base_hhmm': 1300, 'pm_start_hhmm': 1300, 'pm_step': 7.5, 'pre_score': 70, 'retreat_cut': 30, 'retreat_floor': 10, 'strong_min': 80},
    'n_shape_rank_enabled': 0,
    'n_shape_rank_min_candidates': 5,
    'n_shape_rank_min_pct': 0,
    'n_shape_session_minutes': 330,
    'n_shape_session_open_hhmm': 570,
    'n_shape_shares_per_lot': 100,
    'n_shape_strong_min': 80,
    'n_shape_threshold': 60,
    'n_shape_threshold_zero': 50.0,
    'n_shape_time_floor': 0.1,
    'n_shape_vol_cap': 3,
    'n_shape_vol_confirm_mult': 1.5,
    'n_shape_vol_confirm_score': 5,
    'n_shape_vol_hi': 1.8,
    'n_shape_vol_hi_score': 8,
    'n_shape_vol_lo': 1.2,
    'n_shape_vol_lo_score': 4,
    'n_shape_vol_over_score': 3,
    'news_weight_boost': 2.0,
    'no_cancel_windows': [['09:20', '09:30'], ['14:57', '15:00']],
    'no_new_order_windows': [['09:15', '09:30'], ['14:52', '15:00']],
    'non_trading_weekdays': [5, 6],
    'open_buys_grace_sec': 120,
    'ops_window_sec': 60,
    'order_amount_cap': 0.0,
    'pattern_id_prefix': 'pat_',
    'pattern_rules': [],
    'pct_scale': 100,
    'pending_reserve_amount': 30000,
    'per_trade_default_hi': 0.3,
    'per_trade_default_lo': 0.1,
    'per_trade_hard_max': 0.5,
    'per_trade_position_max_pct': 0.3,
    'per_trade_position_pct': 0.1,
    'percentile_min_samples': 5,
    'poll_interval_sec': 5,
    'port_sell_exempt': ['dragon', 'dragon_return', 'leader_decay', 'leader_decay_v2'],
    'port_sell_half_fraction': 0.5,
    'port_sell_half_kinds': ['high_churn'],
    'port_sell_near_low_max_rounds': 6,
    'port_sell_near_low_pct': 1,
    'port_sell_pnl_floor_pct': 0,
    'ported_modules': ['rules_guards', 'rules_form', 'rules_exec_guard', 'rules_ladder', 'rules_factor', 'rules_t', 'rules_sizing', 'rules_nshape'],
    'power_p': 0.5,
    'projection_overrides': {'sizing_enabled': {'account_value': False, 'source': "owner 2026-11-10 10:45 Q2' (PLAN 3.0)", 'value': True}},
    'protective_cost_freeze_enabled': True,
    'protective_fresh_recheck_enabled': True,
    'protective_held_fresh_tick_enabled': True,
    'protective_waterline_enabled': True,
    'pullback_ratio': 0.98,
    'quality_weight_clamp': [0.9, 1.1],
    'red_block_new_buy': False,
    'reduce_position_fraction': 0.5,
    'reduce_position_ratio': 0.96,
    'reduce_vol_bars': 0,
    'reduce_vol_cap_pp': 0,
    'reduce_vol_enabled': False,
    'reduce_vol_floor_pp': 0,
    'reduce_vol_mult': 0,
    'remark_probe_enabled': False,
    'reprice_max_per_day': 2,
    'require_trading_day': True,
    'risk_list_dynamic': [],
    'risk_list_static': ['000520.SZ'],
    'rule_arm': {'break_down': 'live', 'double_bump': 'live', 'dragon': 'live', 'dragon_return': 'off', 'factor_composite': 'live', 'good_news_fade': 'live', 'high_churn': 'live', 'leader_decay': 'live', 'leader_decay_v2': 'live', 'pattern_template': 'shadow', 'n_shape': 'live', 'fac_118': 'live', 'fac_117': 'live', 'fac_136': 'live', 'fac_135': 'live', 'fac_134': 'live', 'fac_133': 'live', 'fac_130': 'live', 'fac_131': 'live', 'fac_129': 'live', 'fac_137': 'live', 'fac_123': 'live', 'fac_150': 'live', 'fac_155': 'live', 'fac_157': 'live', 'fac_163': 'live', 'fac_177': 'live', 'fac_180': 'live', 'fac_183': 'live', 'fac_184': 'live', 'fac_115': 'live', 'fac_116': 'live', 'fac_119': 'live', 'fac_121': 'live', 'fac_124': 'live', 'fac_128': 'live', 'fac_139': 'live', 'fac_140': 'live', 'fac_141': 'live', 'fac_142': 'live', 'fac_143': 'live', 'fac_144': 'live', 'fac_149': 'live', 'fac_151': 'live', 'fac_152': 'live', 'fac_158': 'live', 'fac_161': 'live', 'fac_164': 'live', 'fac_165': 'live', 'fac_166': 'live', 'fac_167': 'live', 'fac_168': 'live', 'fac_169': 'live', 'fac_170': 'live', 'fac_171': 'live', 'fac_192': 'live', 'fac_193': 'live', 'fac_194': 'live'},
    'rule_side': 'sell',
    'scalar_bands': {'ConceptHeat': {'max': 100, 'min': 0, 'mode': 'linear'}, 'Flow5d': {'max': 2.0, 'min': -1.0, 'mode': 'linear'}, 'FlowCap5d': {'max': 0.0008, 'min': -0.0006, 'mode': 'linear'}, 'FlowCapToday': {'max': 0.0005, 'min': -0.0005, 'mode': 'linear'}, 'FlowToday': {'max': 1.2, 'min': -0.5, 'mode': 'linear'}, 'IndexChange': {'max': 1.5, 'min': -2.0, 'mode': 'linear'}, 'IsLeader': {'max': 1, 'min': 0}, 'NewsEvent': {'max': 40, 'min': 0, 'mode': 'linear'}, 'cmra': {'max': 1.38, 'min': 0.36, 'mode': 'linear'}, 'flow_resid': {'max': 2.0, 'min': -2.6, 'mode': 'linear'}, 'lu_board': {'max': 100, 'min': 2}, 'lu_board3': {'max': 100, 'min': 3}, 'lu_early_seal': {'max': 600, 'min': 0}, 'stom_21': {'max': 1.79, 'min': 0.11, 'mode': 'linear'}, 'vwap_dev': {'max': 3.0, 'min': -3.0, 'mode': 'linear'}},
    'scale_cap': 1.15,
    'scale_floor': 0.15,
    'score_domain': {'divisor': 2, 'floor': 0, 'full': 100, 'shift': 1},
    'sector_breadth_line': 0.5,
    'sector_crowd_hot': 80,
    'sector_factor_amp': 0.3,
    'sector_factor_enabled': True,
    'sector_min_members': 5,
    'sector_rps_strong': 70,
    'seesaw_band_pct': 2,
    'seesaw_bars_max_lag_days': 1,
    'seesaw_defensive_min_ret5_pct': 0.0,
    'seesaw_enabled': True,
    'seesaw_slope_band_pct': 1,
    'sell_boost_level': 'L2',
    'sell_confirm_close_reserve_min': 5,
    'sell_confirm_monotonic_enabled': True,
    'sell_confirm_rebound_clear': 0,
    'sell_confirm_rebound_pct': 0.7,
    'sell_confirm_reset_buffer_pct': 0.5,
    'sell_confirm_rounds': 2,
    'sell_confirm_rounds_clear': 2,
    'sell_confirm_rounds_reduce': 2,
    'sell_confirm_rounds_stop_loss': 1,
    'sell_confirm_sec': 60,
    'sell_confirm_sec_clear': 30,
    'sell_confirm_sec_reduce': 30,
    'sell_confirm_sec_stop_loss': 0,
    'sell_confirm_window_cap_min': 30,
    'sell_confirm_window_min': 15,
    'sell_confirm_window_min_stop_loss': 5,
    'sell_confirm_window_min_take_profit': 10,
    'sell_confirm_window_min_take_profit_clear': 10,
    'sell_hit_buffer_ticks': 1,
    'sell_obs_restore_max_age_sec': 600,
    'sell_price_refresh_enabled': True,
    'sell_price_stale_dev_pct': 0.5,
    'sell_signal_gone_cancel_sec': 0,
    'sell_signal_max_age_sec': 300,
    'session_gate_enabled': True,
    'session_windows': [['09:30', '11:30'], ['13:00', '14:52']],
    'side_agg_max_age_sec': 900,
    'side_bear_target_l1': 0.85,
    'side_bear_target_l2': 0.7,
    'side_bucket_minutes': 30,
    'side_bull_target_l1': 1.05,
    'side_bull_target_l2': 1.1,
    'side_bull_target_l3': 1.15,
    'side_flow_pm_delta': 0.2,
    'side_flow_proxy_after_rounds': 2,
    'side_flow_proxy_enabled': True,
    'side_flow_slope_step': 0.15,
    'side_flow_strong_delta': 0.5,
    'side_freshness_heartbeat_sec': 1200,
    'side_gap_high_pct': 1,
    'side_gap_low_pct': -1,
    'side_inflow_fade_delta': 0.2,
    'side_inflow_reversal_enabled': True,
    'side_inflow_vol_min': 1,
    'side_left_score_floor': 80,
    'side_left_score_margin': 10,
    'side_left_stable_gap_sec': 60,
    'side_left_stable_max_drop': 2,
    'side_left_stable_rounds': 2,
    'side_pm_block_until': '14:00',
    'side_pm_check_from': '13:00',
    'side_pm_index_drop_pct': -1,
    'side_pm_index_rise_pct': 1,
    'side_policy': {},
    'side_policy_enabled': False,
    'side_policy_ttl_sec': 2700,
    'side_proxy_miss_window_sec': 600,
    'side_ramp_bear_am': 0.35,
    'side_ramp_bear_pm': 0.5,
    'side_ramp_bull': 1.15,
    'side_ramp_bull_max': 1.5,
    'side_ramp_enabled': True,
    'side_ramp_full_at': '14:00',
    'side_ramp_pm_check_at': '13:00',
    'side_right_rebuy_enabled': True,
    'side_right_rebuy_margin': 15,
    'side_weight_hi': 1.2,
    'side_weight_lo': 0.8,
    'sig_shift_dir_long': 1,
    'sig_shift_dir_none': 0,
    'sig_shift_dir_short': -1,
    'sig_shift_max_pts': 3,
    'sig_shift_pb_pts': 1,
    'sig_shift_reduce_pts': 1,
    'sig_shift_signal_max_age_sec': 0,
    'sig_shift_sl_cap_pts': 1,
    'sig_shift_sl_pts': 1,
    'sig_shift_tp_pts': 3,
    'signal_codes': {'break_down': 'BD', 'double_bump': 'DB', 'dragon': 'D', 'dragon_return': 'DR', 'factor_composite': 'FC', 'good_news_fade': 'GN', 'high_churn': 'HC', 'leader_decay': 'LD', 'leader_decay_v2': 'LD1', 'pattern_template': 'PT', 'pullback_buy': 'PB', 'reduce_position': 'RD', 'stop_loss': 'SL', 'take_profit': 'TP', 'take_profit_clear': 'TT', 'take_profit_requote': 'TPR', 'n_shape': 'NS', 'idle_exit': 'IX'},
    'signal_gone_cancel_sec': 0,
    'signal_heat_cfg': {'enabled': True, 'ttl_sec': 300, 'max_codes': 20, 'max_attempts_per_round': 3, 'retry_cooldown_sec': 30, 'max_gen_gap': 1},
    'signal_price_exact_enabled': True,
    'single_stock_cap_pct': 35.0,
    'sizing_enabled': True,
    'sizing_mode': 'power_mean',
    'sizing_shadow': False,
    'sl_offset_risk_budget_keep': True,
    'stale_order_sec': 600,
    'state_scales': {'bear': 0.4, 'bull': 1, 'range': 0.7},
    'stop_breakeven_arm_pct': 0,
    'stop_breakeven_enabled': False,
    'stop_breakeven_extra_pp': 0,
    'stop_loss_adaptive_atr_bars': 5,
    'stop_loss_adaptive_atr_mult': 0.5,
    'stop_loss_adaptive_cap_pp': 1.5,
    'stop_loss_adaptive_enabled': True,
    'stop_loss_probe_guard_enabled': True,
    'stop_loss_probe_open_extra_pp': 1,
    'stop_loss_probe_open_windows': [['09:30', '09:45']],
    'stop_loss_probe_rebound_pct': 1,
    'stop_loss_ratio': 0.93,
    'stop_loss_rebuy_block': True,
    'stop_loss_stress_day_pct': -1,
    'stop_loss_stress_flow_pct': -1,
    'stop_loss_stress_min_signals': 2,
    'stop_loss_stress_vol_ratio': 2,
    'stop_loss_stress_vwap_pct': -1,
    'stoploss_guard_count': 4,
    'strategy_kind_to_go': {'dragon': 'dragon', 'double_bump': 'double_bump', 'dragon_return': 'dragon_return', 'n_shape': 'n_shape'},
    'symbol_head_len': 6,
    'symbols': ['000417.SZ', '000520.SZ', '000530.SZ', '000533.SZ', '000625.SZ', '000652.SZ', '000753.SZ', '000823.SZ', '000831.SZ', '000905.SZ', '000927.SZ', '000980.SZ', '001316.SZ', '001331.SZ', '001379.SZ', '002093.SZ', '002115.SZ', '002124.SZ', '002141.SZ', '002149.SZ', '002214.SZ', '002310.SZ', '002316.SZ', '002347.SZ', '002367.SZ', '002385.SZ', '002415.SZ', '002420.SZ', '002477.SZ', '002488.SZ', '002548.SZ', '002578.SZ', '002594.SZ', '002708.SZ', '002811.SZ', '002889.SZ', '002913.SZ', '003004.SZ', '003006.SZ', '300023.SZ', '300033.SZ', '300104.SZ', '300118.SZ', '300169.SZ', '300292.SZ', '300308.SZ', '300310.SZ', '300367.SZ', '300407.SZ', '300479.SZ', '300489.SZ', '300498.SZ', '301226.SZ', '301361.SZ', '301366.SZ', '301592.SZ', '301630.SZ', '600018.SH', '600089.SH', '600408.SH', '600458.SH', '600609.SH', '600620.SH', '600715.SH', '600717.SH', '600770.SH', '600776.SH', '600805.SH', '600839.SH', '600844.SH', '600881.SH', '600928.SH', '601000.SH', '601009.SH', '601011.SH', '601018.SH', '601022.SH', '601188.SH', '601288.SH', '601328.SH', '601398.SH', '601866.SH', '601939.SH', '601988.SH', '603019.SH', '603121.SH', '603220.SH', '603286.SH', '603323.SH', '603366.SH', '603660.SH', '603706.SH', '603881.SH', '603920.SH', '688130.SH', '920062.SH'],
    't_anchor_ok_sources': ['first_buy_order', 'first_lot', 'cost_fallback', 'counter_snapshot'],
    't_bse_board_prefixes': ['4', '8', '92'],
    't_cancelled_status_tokens': ['\u64a4'],
    't_carrier_cap_pct': 30,
    't_carrier_cap_pct_defensive': 40,
    't_chase_back': True,
    't_commission_rate': 0.00025,
    't_cost_safety_multiplier': 1.3,
    't_day_loss_limit_pct': 0,
    't_direction_mode': 'both',
    't_enabled': True,
    't_fee_buffer_pct': 0.6,
    't_force_unwind_at': '1450',
    't_ghost_grace_sec': 90,
    't_intraday_cap_pct': 30,
    't_intraday_sell_cap_total_pct': 20,
    't_last_open_at': '1400',
    't_leg_stop_enabled': False,
    't_leg_stop_pct': 0,
    't_limit_distance_pct': 1,
    't_limit_pct_bse': 29.9,
    't_limit_pct_main': 9.9,
    't_limit_pct_star': 19.9,
    't_limit_pct_wide': 19.9,
    't_listed_days_auto': True,
    't_listed_days_coverage_min_pct': 95,
    't_macro': {},
    't_market_plunge_pct': -2,
    't_max_rounds': 2,
    't_min_amount_wan': 3000,
    't_min_amplitude_pct': 2.5,
    't_min_amplitude_tiers': [{'min_cap_yi': 500, 'pct': 2}, {'min_cap_yi': 100, 'pct': 2.2}, {'min_cap_yi': 0, 'pct': 2.5}],
    't_min_base_keep': 100,
    't_min_base_keep_qty': 100,
    't_min_commission': 5,
    't_min_listed_days': 60,
    't_min_market_scale': 0.4,
    't_min_remaining_position_pct': 50,
    't_min_spread_pct': 2,
    't_min_turnover_pct': 1.5,
    't_min_turnover_tiers': [{'min_cap_yi': 500, 'pct': 0.4}, {'min_cap_yi': 100, 'pct': 0.6}, {'min_cap_yi': 0, 'pct': 1.5}],
    't_missing_key_input': False,
    't_mode': 'both',
    't_near_extreme_pct': 0.3,
    't_no_cancel_windows': [['09:20', '09:30'], ['14:57', '15:00']],
    't_no_new_order_windows': [['09:15', '09:30'], ['14:52', '15:00']],
    't_open_cooling_min': 15,
    't_premise_grace_sec': 120,
    't_regime_allow_states': ['range'],
    't_regime_block_states': ['bull', 'bear'],
    't_regime_gate_enabled': True,
    't_regime_min_votes': 4,
    't_regime_stale_sec': 900,
    't_regime_use_trend': True,
    't_remark_code_max_len': 16,
    't_round_stop_pct': 2,
    't_sell_cap_defensive': 40,
    't_sell_cap_offensive': 20,
    't_sell_env_min_market_scale': 0.2,
    't_session_open_hhmm': '09:30',
    't_session_windows': [['08:30', '15:00']],
    't_shadow': False,
    't_signal_codes': {'t_buy_first': 'TB', 't_buy_first_pair': 'TS', 't_close_out': 'TC', 't_sell_first': 'XB', 't_sell_pair': 'XS'},
    't_slippage_bps': 5,
    't_spread_vol_enabled': False,
    't_spread_vol_max_pct': 0,
    't_spread_vol_mult': 0,
    't_st_markers': ['ST'],
    't_stale_order_sec': 600,
    't_stamp_tax_rate': 0.0005,
    't_stop_guard_pct': 1.5,
    't_strategy_veto_enabled': True,
    't_terminal_status_codes': ['\u5df2\u5e9f', '\u5df2\u6210', '\u5df2\u64a4', '\u5e9f\u5355', '\u90e8\u64a4'],
    't_vol_ratio_max': 1.8,
    't_vwap_check_tol_pct': 0.1,
    't_vwap_dev_pct': 0.8,
    't_vwap_dev_tiers': [{'min_cap_yi': 500, 'pct': 0.5}, {'min_cap_yi': 100, 'pct': 0.6}, {'min_cap_yi': 0, 'pct': 0.8}],
    't_wide_board_prefixes': ['30', '68'],
    'tier_red_default': 0.3,
    'tier_scales': {'Red': 0.3, 'Yellow': 0.6},
    'tp_blowoff_enabled': False,
    'tp_blowoff_min_profit_pct': 0,
    'tp_blowoff_retr_pct': 0,
    'tp_blowoff_vol_ratio': 0,
    'tp_clear_require_profit': False,
    'tp_cost_gate_enabled': True,
    'tp_double_bump_take_profit_pct': 15,
    'tp_dragon_open_no_reseal_sec': 900,
    'tp_dragon_return_take_profit_pct': 25,
    'tp_dragon_take_profit_pct': 30,
    'tp_fee_buffer_pct': 0.1,
    'tp_giveback_pp': 5,
    'tp_half_fraction': 0.5,
    'tp_ladder_enabled': True,
    'tp_order_timeout_sec': 60,
    'tp_pct_base': 100.0,
    'tp_peak_arm_pct': 3,
    'tp_profit_giveback_cap_pp': 3,
    'tp_profit_giveback_frac_pct': 35,
    'tp_profit_lock_pp': 1.5,
    'tp_profit_protect_arm_pct': 5,
    'tp_profit_protect_enabled': True,
    'tp_rebuy_block': True,
    'tp_requote_code': 'TPR',
    'tp_requote_max': 2,
    'tp_requote_max_clear': 3,
    'tp_sell_hit_enabled': True,
    'tp_sell_price_mode': 'line',
    'tp_sell_price_mode_hit': 'hit',
    'tp_stage_half': 1,
    'tp_trail_atr_arm_pct': 0,
    'tp_trail_atr_bars': 0,
    'tp_trail_atr_enabled': False,
    'tp_trail_atr_floor_pct': 0,
    'tp_trail_atr_mult': 0,
    'tp_trail_clear_retr_pct': 7,
    'tp_trail_clear_retr_pct_20cm': 7,
    'tp_trail_clear_retr_pct_30cm': 7,
    'tp_trail_half_retr_pct': 4,
    'tp_trail_half_retr_pct_20cm': 4,
    'tp_trail_half_retr_pct_30cm': 4,
    'unmapped_strategies': [],
    'vol20_window': 20,
    'vol5_window': 5,
    'vol_clamp': [0.5, 1.5],
    'vol_target_pct': 2,
    'volume_ratio_min': 1.5,
    'vwap_fill_cfg': {'enabled': True, 'chase_cap_pct': 0.3, 'quote_max_age_ms': 3000, 'price_mode': 'ask1'},
    'vwap_pullback_box_budget_sec': 1,
    'vwap_pullback_box_max_codes_per_round': 1,
    'vwap_pullback_box_retry_sec': 300,
    'vwap_pullback_bucket_edges': [['09:30', '10:30'], ['10:30', '11:30'], ['13:00', '13:56'], ['13:56', '14:52']],
    'vwap_pullback_calib_days': 20,
    'vwap_pullback_dynamic_enabled': True,
    'vwap_pullback_fill_prob': 0.65,
    'vwap_pullback_forward_sec': 300,
    'vwap_pullback_max_gap_pct': 1.0,
    'vwap_pullback_min_bars_per_day': 30,
    'vwap_pullback_min_samples': 30,
    'vwap_pullback_pct': 0.6,
    'vwap_pullback_pct_max': 3,
    'vwap_pullback_pct_min': 0.15,
    'vwap_pullback_pct_n_shape': 0,
    'vwap_pullback_regime_ma_window': 20,
    'vwap_pullback_regime_slope_lookback': 5,
    'vwap_pullback_scale_minutes': 5,
    'vwap_reprice_pct': 0,
    'vwap_sanity_hi': 2.0,
    'vwap_sanity_lo': 0.5,
    'vwap_unit_candidates': [100, 10000],
    'zero_amount': 0.0,
}
# ==== BAKED PARAMS END ====


# ---------------------------------------------------------------------------
# UTIL layer: formatting, calendar and file helpers.
#
# These live OUTSIDE the rule layer on purpose. They carry structural
# constants (a time-zone offset, a "HH:MM" spelling) that are not business
# thresholds -- business thresholds belong in PARAMS so that changing one
# forces a re-bake. The build gate counts numeric literals inside the rule
# layer only; a threshold smuggled in here would be a silent bypass, so
# nothing in here may make a trading decision.
# ---------------------------------------------------------------------------

def now_cn():
    """Beijing wall clock (naive). The box is expected to run on CN time,
    but we do not rely on the OS clock's zone setting."""
    cn_zone = timezone(timedelta(hours=8))
    return datetime.now(cn_zone).replace(tzinfo=None)


def day_key(moment):
    """Trading day key, e.g. '20261103'."""
    return moment.strftime("%Y%m%d")


def hhmm_now(moment):
    """Wall clock as a zero padded 'HH:MM' string.

    A string (not a minute count) on purpose: the forbidden windows are
    spelled 'HH:MM' too, so the comparison stays a pure string compare and
    the rule layer never needs an arithmetic constant.
    """
    return moment.strftime("%H:%M")


def symbol_head(symbol, length):
    """Leading digits of a symbol, e.g. '600000.SH' -> '600000'."""
    text = str(symbol or "")
    return text.split(".")[0][:length]


def file_sha256(path):
    """SHA256 of a file, hex digest ('' when unreadable)."""
    digest = hashlib.sha256()
    try:
        with open(path, "rb") as handle:
            for chunk in iter(lambda: handle.read(65536), b""):
                digest.update(chunk)
    except (IOError, OSError):
        return ""
    return digest.hexdigest()


def text_sha256(text):
    """SHA256 of a text blob, hex digest."""
    return hashlib.sha256(text.encode("utf-8")).hexdigest()


def load_closed_days(path):
    """Read a Go-produced trading calendar file.

    Same shape the gateway consumes: {"saved_at": "...", "closed_days":
    ["YYYYMMDD", ...]}. An unreadable or malformed file yields an empty
    set and the caller falls back to the weekday rule baked in PARAMS. A
    missing calendar must never silently turn into "every day is a trading
    day", so the degradation is logged.
    """
    if not path:
        return set()
    try:
        with open(path, "r", encoding="utf-8") as handle:
            doc = json.load(handle)
    except (IOError, OSError, ValueError) as exc:
        LOG.warning("[calendar] unreadable calendar %s: %s", path, exc)
        return set()
    days = doc.get("closed_days")
    if not isinstance(days, list):
        LOG.warning("[calendar] malformed calendar %s: no closed_days list", path)
        return set()
    return set(str(item) for item in days)


def execution_mode_from(path):
    """Read the box-level bridge/local interlock, defaulting to bridge.

    CUTOVER-1105: the QMT file bridge is still alive on the owner's machine
    (the announced 11-05 ban did not bite there), so BOTH legs could place
    the same order if the local executor were started by hand. The executor
    must therefore refuse to trade unless an explicit cutover says the bridge
    leg is stopped.

    Every unreadable / malformed / unknown state degrades to "bridge" --
    the money-safe direction. A missing file is NOT permission to trade.
    """
    if not path:
        return "local"  # no interlock configured: today's hand-run behaviour
    try:
        with open(path, "r", encoding="utf-8") as handle:
            doc = json.load(handle)
    except (IOError, OSError, ValueError) as exc:
        LOG.warning("[cutover] unreadable execution mode %s: %s (staying on bridge)", path, exc)
        return "bridge"
    mode = doc.get("mode") if isinstance(doc, dict) else None
    if mode not in ("bridge", "local"):
        LOG.warning("[cutover] unknown execution mode %r (staying on bridge)", mode)
        return "bridge"
    return mode


def build_remark(short_code, rule_tag="", sig_price=None, limit_src=None, reason=None):
    """Compose the broker remark: <version>[-<mid segments>]-<signal short code>.

    The version prefix makes the deployed artifact traceable; the short code
    makes it idempotent; the optional rule tag says WHICH library rule fired
    (`fac_160`), which is the only place that survives outside the strategy
    process (2026-11-19 owner: attribute each fill to the exact factor rule id).

    ORDER MATTERS: the short code must stay the LAST dash-separated segment,
    because `short_code_from_remark` reads it with rsplit("-", 1)[-1] and that
    value is the idempotency key matched against the counter's ORDER table.
    Putting the tag in the middle keeps every existing reader working.

    HUANGTAI-TP-AUDIT-20261207: two more MIDDLE evidence segments, both
    optional and both dash-free so the last-segment rule is untouched:

      * `l<source>` -- which leg produced the sell's limit band
        (`instrument` / `tick_prev` / `baked_prev`); the counter echo is the
        only durable proof of how a clamped order got its price;
      * `r<reason>` -- why that particular order went out (`tp` / `rebound` /
        `requote`), for the upstream shadow reconstruction.

    With both absent the output is byte-identical to the previous version.
    """
    # ONE return (and one reference to the version constant) on purpose: build gate g4
    # proves "the version actually reaches the remark" by looking for that constant in
    # this function's body. Two return paths would let a regression break one of them
    # while the gate stayed green -- a false green on the one field that makes an order
    # traceable, which is worse than the duplication it saves.
    parts = [STRATEGY_VERSION]
    # SIGNAL-ATTRIBUTION (2026-12-03): optional price segment "p<price*100>" inserted
    # BEFORE the short code. The short code must stay the LAST segment (it is the
    # idempotency key read by rsplit("-", 1)[-1]) and the version must stay the FIRST
    # (deployment self-proof), so the middle is the only legal slot. With sig_price
    # absent the output is byte-identical to the old implementation, which is exactly
    # what makes the probe-failure rollback a config flip rather than a code change.
    if sig_price is not None:
        try:
            price_int = int(round(float(sig_price) * 100))
        except (TypeError, ValueError):
            price_int = 0
        if price_int > 0:
            parts.append("p%d" % price_int)
    if limit_src:
        parts.append("l" + _remark_token(limit_src))
    if reason:
        parts.append("r" + _remark_token(reason))
    if rule_tag:
        parts.append(rule_tag)
    parts.append(short_code)
    return "-".join(parts)


def _remark_token(text):
    """ASCII, dash-free token for a remark middle segment (max 12 chars).

    A dash inside a middle segment would split it into two, and any non-ASCII
    would be mangled by the counter's GBK echo. Both failures would be silent,
    so the token is normalised here rather than trusted at each call site.
    """
    out = []
    for ch in str(text or ""):
        if ch.isalnum() or ch == "_":
            out.append(ch)
        else:
            out.append("_")
        if len(out) >= 12:
            break
    return "".join(out)


def sig_price_from_remark(remark):
    """Recover the price segment "p<int>" (price*100) from a remark; 0.0 when absent."""
    for seg in str(remark or "").split("-"):
        # g2: never call a method on a computed receiver (seg[1:].isdigit()). Bind the
        # slice to a name first; same shape the sandbox uses, still ASCII-only rules.
        body = seg[1:]
        if len(seg) >= 3 and seg[0] == "p" and body.isdigit():
            return int(body) / 100.0
    return 0.0


def short_code_from_remark(remark):
    """Reverse build_remark(): the short code carried by a remark ('' when absent)."""
    text = str(remark or "")
    if "-" not in text:
        return ""
    return text.rsplit("-", 1)[-1]


# ---------------------------------------------------------------------------
# DATA LAYER: local market data through xtquant.xtdata.
# ---------------------------------------------------------------------------

class DataUnavailable(Exception):
    """Local market data cannot be read (xtquant missing, client down...)."""


class XtDataSource(object):
    """Read-only wrapper over xtquant.xtdata.

    The import is guarded so that importing this module never fails on a
    machine without xtquant; the failure is reported as a readable error
    instead of an ImportError traceback at start-up.
    """

    def __init__(self):
        self._xtdata = None
        self._import_error = ""

    def _load(self):
        if self._xtdata is not None:
            return self._xtdata
        if self._import_error:
            return None
        try:
            from xtquant import xtdata  # noqa: PLC0415 (Windows-only dependency)
        except Exception as exc:  # noqa: BLE001 -- any import failure degrades
            self._import_error = "xtquant.xtdata unavailable: %s" % (exc,)
            LOG.warning("[data] %s", self._import_error)
            return None
        self._xtdata = xtdata
        return self._xtdata

    def available(self):
        """True when the local QMT market data channel can be used."""
        return self._load() is not None

    def status(self):
        """'up' or 'down' -- the readable degradation readout."""
        return "up" if self.available() else "down"

    def get_full_tick(self, symbols):
        """One full tick per symbol, as returned by xtdata.get_full_tick."""
        xt = self._load()
        if xt is None:
            raise DataUnavailable(self._import_error)
        try:
            return xt.get_full_tick(list(symbols))
        except Exception as exc:  # noqa: BLE001 -- broker SDK raises many types
            raise DataUnavailable("get_full_tick failed: %s" % (exc,))

    def get_market_data_ex(self, field_list, stock_list, period):
        """Historical bars through xtdata.get_market_data_ex."""
        xt = self._load()
        if xt is None:
            raise DataUnavailable(self._import_error)
        try:
            return xt.get_market_data_ex(list(field_list), list(stock_list),
                                         period=period, count=-1)
        except Exception as exc:  # noqa: BLE001
            raise DataUnavailable("get_market_data_ex failed: %s" % (exc,))

    def moving_average(self, symbol, window, period):
        """Simple moving average of the close price, or None when unavailable."""
        bars = self.get_market_data_ex(["close"], [symbol], period)
        series = self._extract_series(bars, "close", symbol)
        if not series:
            return None
        tail = series[-int(window):]
        if not tail:
            return None
        return sum(tail) / float(len(tail))

    @staticmethod
    def _extract_series(bars, field, symbol):
        """Pull one field series for one symbol out of a market_data_ex reply.

        The reply shape is {field: {symbol: [values, ...]}}; different xtquant
        builds nest it slightly differently, so every known shape is tried and
        a miss yields an empty series (the caller then treats the indicator
        as unavailable instead of guessing a value).
        """
        if not isinstance(bars, dict):
            return []
        block = bars.get(field)
        if not isinstance(block, dict):
            return []
        series = block.get(symbol)
        if series is None:
            for key, value in block.items():
                if str(key).split(".")[0] == str(symbol).split(".")[0]:
                    series = value
                    break
        if not isinstance(series, (list, tuple)):
            return []
        return [item for item in series if isinstance(item, (int, float))]


def normalize_tick(symbol, raw):
    """Normalise one raw tick into the flat dict the rule layer consumes."""
    raw = raw if isinstance(raw, dict) else {}

    def _num(key):
        value = raw.get(key)
        return float(value) if isinstance(value, (int, float)) else None

    def _first(key):
        value = raw.get(key)
        if isinstance(value, (list, tuple)) and value:
            value = value[0]
        return float(value) if isinstance(value, (int, float)) else None

    def _num_ok(value):
        if value is None or isinstance(value, bool):
            return None
        if not isinstance(value, (int, float)):
            return None
        number = float(value)
        return number if math.isfinite(number) else None

    def _vol_of(key):
        value = raw.get(key)
        if isinstance(value, (list, tuple)):
            value = value[0] if value else None
        return _num_ok(value)

    bid_vol = _vol_of("bidVol")
    ask_vol = _vol_of("askVol")
    raw_time = raw.get("time")
    if raw_time is None:
        raw_time = raw.get("tickTime")
    _t = _num_ok(raw_time)
    tick_time = None
    if _t is not None and _t > 0.0:
        tick_time = _t * 1000.0 if _t < 1e12 else _t

    # Normalized tick keeps flat bid_vol/ask_vol/time keys for the limit-down sell guard.
    return {
        "symbol": symbol,
        "last_price": _num("lastPrice"),
        "prev_close": _num("lastClose"),
        "open": _num("open"),
        "high": _num("high"),
        "low": _num("low"),
        "volume": _num("volume"),
        "amount": _num("amount"),
        "ask1": _first("askPrice"),
        "bid1": _first("bidPrice"),
        "bid_vol": bid_vol,
        "ask_vol": ask_vol,
        "time": tick_time,
    }


# The rule layer is the decision core. Rules:
#   * NO numeric literal may appear anywhere in these function bodies (the
#     build gate counts them and fails the build). Every threshold comes
#     from PARAMS, so a knob change always goes through a re-bake. Even
#     "1" and "0" are banned: a comparison against a bare literal is how a
#     threshold sneaks in.
#   * no I/O, no clock, no randomness: the functions take what they need
#     as arguments and return a decision, so they can be unit tested
#     without a broker, a clock or a disk.
#   * missing PARAMS keys raise instead of defaulting: a silently missing
#     threshold must fail loudly, not fall back to a baked-in number.
#
# Market units used by the quote helper. Kept here for the standalone module AND
# in rules_t's copied constant block, because the sandbox artifact splices only
# FunctionDefs out of this region -- a constant defined beside them would be an
# undefined global inside the artifact (caught by test_undefined_names).
_TICK_SIZE = 0.01
_PRICE_DIGITS = 2
_ZERO_F = 0.0

# ==== RULE LAYER BEGIN ====
def rule_is_trading_day(params, ctx):
    """Is the moment a trading day?

    The weekday rule and the closed-day list both come from PARAMS; the
    closed-day list may be extended at runtime from the Go calendar file.
    """
    weekday = ctx.get("weekday")
    if weekday is None:
        return False
    if weekday in params["non_trading_weekdays"]:
        return False
    if ctx.get("day") in (ctx.get("closed_days") or []):
        return False
    return True


def rule_fillable(params, ctx, side):
    """Can this order possibly be filled right now? -> (fillable, reason).

    Rejects the two classical non-fillable shapes: a suspended name (no
    price / no volume) and a sealed limit board (no counterparty on the
    side we want to trade -- a limit-up board has no ask to lift, a
    limit-down board has no bid to hit).
    """
    last = ctx.get("last_price")
    if last is None or last < params["min_price"]:
        return False, "no_price"
    volume = ctx.get("volume")
    if volume is not None and volume < params["min_volume"]:
        return False, "suspended"
    if side == "buy":
        ask1 = ctx.get("ask1")
        if ask1 is not None and ask1 < params["min_price"]:
            return False, "limit_up_sealed"
    else:
        bid1 = ctx.get("bid1")
        if bid1 is not None and bid1 < params["min_price"]:
            return False, "limit_down_sealed"
    return True, "fillable"


def rule_volume_ratio_ok(params, ctx):
    """Volume ratio gate: today's volume against its own recent average."""
    ratio = ctx.get("volume_ratio")
    if ratio is None:
        return False
    return ratio >= params["volume_ratio_min"]


def rule_cash_ok(params, ctx, amount):
    """Available cash gate: the order must fit in cash above the reserve."""
    cash = ctx.get("available_cash")
    if cash is None:
        return False
    usable = cash - params["min_cash_reserve"]
    return amount <= usable


def rule_amount_cap_ok(params, amount):
    """Per-order amount cap (a 0/negative cap disables the gate)."""
    cap = params["order_amount_cap"]
    return cap <= params["zero_amount"] or amount <= cap


def rule_daily_buy_cap_ok(params, ctx, amount):
    """Daily cumulative buy cap, evaluated against what is already spent.

    A 0/negative cap means the daily cap is switched OFF: it never blocks, and
    it does not require the daily total to be readable (the cap has no reading
    to compare against). The conservative "spent unknown => refuse" branch is
    only kept for a live cap.
    """
    cap = params["daily_buy_cap"]
    if cap <= params["zero_amount"]:
        return True
    spent = ctx.get("daily_buy_total")
    if spent is None:
        return False
    return (spent + amount) <= cap


def rule_remaining_quota(params, ctx):
    """Remaining daily buy quota.

    None when the daily cap is OFF (cap<=0) or the daily total is unknown --
    both mean "this cap has no reading", so the caller must skip it rather
    than treat it as zero room.
    """
    cap = params["daily_buy_cap"]
    if cap <= params["zero_amount"]:
        return None
    spent = ctx.get("daily_buy_total")
    if spent is None:
        return None
    return cap - spent


def rule_buy_amount(params, ctx):
    """Largest order amount allowed by every money cap at once.

    Returns None when no amount survives -- the caller then sends nothing.
    The caps are ANDed, not ORed: cash, per-order cap and remaining daily
    quota must all allow the order.
    """
    caps = []
    cash = ctx.get("available_cash")
    if cash is not None:
        caps.append(cash - params["min_cash_reserve"])
    # A 0/negative per-order cap is switched OFF: it must not participate in
    # the min() (appending 0 would refuse every order).
    cap = params["order_amount_cap"]
    if cap > params["zero_amount"]:
        caps.append(cap)
    remaining = rule_remaining_quota(params, ctx)
    if remaining is not None:
        caps.append(remaining)
    amount = min(caps)
    if amount < params["min_order_amount"]:
        return None
    return amount


def rule_window_hit(params, windows, hhmm):
    """Does the wall clock fall into one of the given 'HH:MM' windows?

    Half-open [start, end) -- the SAME convention as the three existing
    copies (Go internal/trading/session_guard.go "min >= start && min < end",
    qmt_gateway/broker.py no_cancel_window_now, bridge _no_cancel_window_at).
    This is not cosmetic: with a closed end, "09:20-09:30" also blocks 09:30,
    and 09:30 is exactly when the continuous session opens -- the fourth copy
    would then refuse a legal order for one minute every day while the other
    three allowed it. Windows that wrap past midnight keep the same shape.
    """
    for window in windows or []:
        try:
            start, end = window
        except (TypeError, ValueError):
            continue
        if start <= end:
            if start <= hhmm < end:
                return True
        elif hhmm >= start or hhmm < end:
            return True
    return False


def rule_no_cancel_window(params, ctx):
    """May we cancel right now? -> (allowed, reason).

    The trading-day check comes FIRST. On a closed day the answer is
    'not_trading_day' -- never a story about the call auction, because on
    a closed day there is no session to have refused anything.
    """
    if not ctx.get("trading_day"):
        return False, "not_trading_day"
    if rule_window_hit(params, params["no_cancel_windows"], ctx.get("hhmm")):
        return False, "no_cancel_window"
    return True, "ok"


def rule_no_new_order_window(params, ctx):
    """May we place a new order right now? -> (allowed, reason)."""
    if not ctx.get("trading_day"):
        return False, "not_trading_day"
    if rule_window_hit(params, params["no_new_order_windows"], ctx.get("hhmm")):
        return False, "no_new_order_window"
    return True, "ok"


def rule_ops_frequency_ok(params, ctx):
    """Order+cancel frequency hard gate (operations per minute)."""
    recent = ctx.get("ops_last_minute")
    if recent is None:
        return False
    return recent < params["max_ops_per_min"]


def rule_pullback_buy(params, ctx):
    """P0 pullback buy signal.

    The price must have pulled back to (or just under) its reference level
    and the volume ratio must confirm the pullback. Returns a signal dict
    or None.
    """
    if not ctx.get("trading_day"):
        return None
    last = ctx.get("last_price")
    ref = ctx.get("ref_price")
    if last is None or ref is None:
        return None
    if last > ref * params["pullback_ratio"]:
        return None
    if not rule_volume_ratio_ok(params, ctx):
        return None
    amount = rule_buy_amount(params, ctx)
    if amount is None:
        return None
    return make_signal(params, ctx, "pullback_buy", "buy", amount, last)


# --- TP-LADDER 2026-11-24 (owner: two-stage take-profit, live) --------------
#
# Owner ruling: the flat +5% full exit is gone. Every position now exits in two
# stages: sell HALF at its own strategy take-profit point (or, when a strategy
# has none, half a peak-retrace step), then trail the REST under the peak and
# clear it on a wider retrace. Prices come from the counter, thresholds come
# from PARAMS -- the rule layer never writes a number.

def _tp_retr_pct(params, peak, last):
    """How far the price has come back from the peak, percent of the peak."""
    if not peak or last is None:
        return None
    return (params["tp_pct_base"] * (float(peak) - float(last))) / float(peak)


def _tp_pnl_pct(params, cost, price):
    """Holding P&L in points: (price - cost) / cost * pct_base. None when unknown."""
    if not cost or price is None:
        return None
    return (params["tp_pct_base"] * (float(price) - float(cost))) / float(cost)


def _tp_cost_of(params, ctx):
    """Cost denominator for the take-profit legs -- four levels, replay first.

    Owner ruling 2026-12-07 (#2): the TRUE basis is the weighted cost the cloud
    replays from `fills` every round, baked into `tp_plan[code].cost`. The old
    `tp_open_price` (the open price of the CURRENT accumulation segment) is
    only a reference: on 000995 it made a 16.6934-cost position look profitable
    at 16.53, and the Stage-0 leg sold half at a real loss.

    Levels (first usable wins):
      1. `tp_plan_cost` -- the replayed value baked this round (primary);
      2. `position_cost` -- the counter's basis read this round, used ONLY when
         it is >= the replayed value (a counter that reports LOW must never
         loosen the gate; a higher, fee-inclusive value is safe);
      3. `tp_open_price` -- first-buy anchor of the segment, fallback only;
      4. none -- the caller abstains (fail-closed, never 0 or a made-up price).

    Only the two take-profit legs use this. rule_stop_loss / rule_reduce_position
    keep `position_cost` on purpose -- changing the stop ladder's denominator is
    a separate decision.
    """
    zero = params["zero_amount"]
    basis = None
    replay = ctx.get("tp_plan_cost")
    if replay is not None:
        try:
            v = float(replay)
        except (TypeError, ValueError):
            v = None
        if v is not None and v > zero:
            basis = v
    counter = ctx.get("position_cost")
    if counter is not None:
        try:
            c = float(counter)
        except (TypeError, ValueError):
            c = None
        if c is not None and c > zero and (basis is None or c > basis):
            basis = c
    if basis is None:
        baked = ctx.get("tp_open_price")
        if baked is not None:
            try:
                b = float(baked)
            except (TypeError, ValueError):
                b = None
            if b is not None and b > zero:
                basis = b
    return basis


def _tp_cost_ok(params, ctx, cost, last):
    """Cost gate: a take-profit sell must clear cost + the fee buffer.

    Owner ruling 2026-12-07 (#5): "do not take profit below cost". The buffer
    covers commission + stamp duty + transfer fee (about 0.08 points), so a
    breakeven exit still pays the round trip instead of handing back the fees.

    Returns `(allow, why)`. `why` is None when the price clears the floor,
    "tp_below_cost" when the gate blocks the sell, and "tp_cost_gate_off" when
    the gate is DISABLED and the price would have failed it -- that case still
    sells (old behaviour) but the round summary names it, so "the gate is off"
    is never mistaken for "the gate passed". A missing cost or price always
    fails closed with "tp_below_cost".
    """
    if cost is None or last is None:
        return False, "tp_below_cost"
    floor = (float(cost) * (params["pct_scale"] + params["tp_fee_buffer_pct"])
             / params["pct_scale"])
    passed = float(last) > floor
    if not params["tp_cost_gate_enabled"]:
        return True, (None if passed else "tp_cost_gate_off")
    return (passed, None if passed else "tp_below_cost")


def _protective_mode(params):
    """Quote mode for the three protective legs: "hit", or None for the old line quote.

    `tp_sell_hit_enabled=false` is the parameter-level rollback (carrier_knobs.go is
    the source of truth). None makes `_tp_order_price` fall back to the baked
    `tp_sell_price_mode`, which is exactly the pre-2026-12-08 behaviour.
    """
    if params.get("tp_sell_hit_enabled") is False:
        return None
    return "hit"


def _tp_order_price(params, ctx, line_price, basis, mode=None):
    """Sell limit price for one leg. mode=None keeps the baked tp_sell_price_mode.

    2026-12-08 adds the "hit" mode: a protective leg (clear / stop_loss / reduce) has
    already fired, so it MUST actually leave. The line is a CRITERION, not a QUOTE;
    resting at the line while the market trades through it is a sell order in the sky.
    hit rests at bid1 minus a few ticks and never applies the cost floor -- otherwise
    the order is lifted back above cost and the whole fix is undone. line / rebound
    branches are byte-for-byte unchanged.
    """
    if mode is None:
        mode = params["tp_sell_price_mode"]
    if mode == "hit":
        anchor = ctx.get("bid1")
        if anchor is None:
            anchor = ctx.get("last_price")
        try:
            anchor = float(anchor) if anchor is not None else None
        except (TypeError, ValueError):
            anchor = None
        if anchor is None:
            return None
        try:
            line = float(line_price) if line_price is not None else None
        except (TypeError, ValueError):
            line = None
        ticks = float(params.get("sell_hit_buffer_ticks") or _ZERO_F)
        hit = anchor - ticks * _TICK_SIZE
        price = min(line, hit) if line is not None else hit
        return round(price, _PRICE_DIGITS)

    """Sell limit price for the take-profit legs -- NEVER the tick.

    Owner ruling 2026-12-07 (#2). The live defect: 000995 was sold at 16.53
    while the line was 16.608, because the sell used `last_price` as the limit.
    A tick is a print, not a price you may rest an order at: 002771's order was
    rejected for exactly this (tick outside the day's limit band).

    The price is the SHIFTED line, raised to the cost floor when the line sits
    below it (the caller has already confirmed `last` clears the floor):

      * mode "line":    max(line, basis * (1 + fee_buffer/100))
      * mode "rebound": the same, and also at least the observation window's
                        low plus `sell_confirm_rebound_pct` percent

    Rounded to the tick size in the caller's favour (up for a sell) so the
    order never lands a sub-cent below the floor. `last` is used ONLY to know
    whether the leg may fire -- never as the price.
    """
    zero = params["zero_amount"]
    scale = params["pct_scale"]
    price = None
    if line_price is not None:
        try:
            price = float(line_price)
        except (TypeError, ValueError):
            price = None
    if basis is not None:
        try:
            floor = float(basis) * (scale + params["tp_fee_buffer_pct"]) / scale
        except (TypeError, ValueError):
            floor = None
        if floor is not None and floor > zero:
            if price is None or floor > price:
                price = floor
    if price is None:
        return None
    if mode == "rebound":
        low = ctx.get("sell_obs_low")
        if low is not None:
            try:
                reb = float(low) * (scale + params["sell_confirm_rebound_pct"]) / scale
            except (TypeError, ValueError):
                reb = None
            if reb is not None and reb > price:
                price = reb
    return price



def _tp_thresholds(params, symbol):
    """{"half": %, "clear": %} peak-retrace thresholds for this board.

    Order is BSE 30cm -> wide 20cm -> main 10cm, and it must stay that way: the
    BSE table is one-char ('4','8') plus '92', the wide table is two-char
    ('30','68'). Checking wide first happens to work today, but the day someone
    adds a bare '8' to the wide list every BSE name silently becomes 20cm.
    `startswith` covers both widths without slicing (the rule layer may not
    carry index literals either -- gate g5).
    """
    head = symbol_head(symbol, params["symbol_head_len"])
    for prefix in (params.get("t_bse_board_prefixes") or []):
        if head.startswith(str(prefix)):
            return {"half": params["tp_trail_half_retr_pct_30cm"],
                    "clear": params["tp_trail_clear_retr_pct_30cm"]}
    for prefix in (params.get("t_wide_board_prefixes") or []):
        if head.startswith(str(prefix)):
            return {"half": params["tp_trail_half_retr_pct_20cm"],
                    "clear": params["tp_trail_clear_retr_pct_20cm"]}
    return {"half": params["tp_trail_half_retr_pct"],
            "clear": params["tp_trail_clear_retr_pct"]}


def _shifted_lines(params, ctx):
    """Post-shift sell lines for one holding -- the Python mirror of Go's
    `internal/signalctl/sell.go::signalLineShift` (owner ruling 2026-12-01).

    A long signal WIDENS the exits (higher take-profit, deeper trim/clear,
    larger peak give-back); a bearish signal TIGHTENS them. `dir` carries the
    direction exactly once and every delta stays a positive magnitude:
    `XEff = X + dir * delta`. The bearish reading wins when both are present:
    risk evidence outranks opportunity evidence.

    Five hard boundaries (do not "simplify" them):
      1. the trim line must stay strictly lighter than the clear line;
      2. deep breach follows the clear line and is NEVER shifted itself;
      3. every delta is capped by `sig_shift_max_pts`, and the clear line has
         its own `sig_shift_sl_cap_pts` (owner D-6: at most 1 point, all boards);
      4. the clear line DOES participate (this overrides the 2026-11-20
         "bull cannot move the clear line" ruling, but only by that 1 point);
      5. with no signal the ORIGINAL parameter values are returned untouched --
         no arithmetic, so `dir=0` is byte-for-byte the old behaviour.

    Point-style rulers (a strategy's `tp_pct`, the stage-1 `tp_giveback_pp`)
    follow `sig_shift_tp_pts`; percentage-of-peak rulers (the board's
    half/clear retrace bands) follow `sig_shift_pb_pts`, the peak give-back
    tolerance. The stop ladder's ratio keys are kept when `dir=0`.

    English: pure function; no state, no clock, no counter read.
    """
    # Every structural number comes from baked params: the rule layer has a
    # hard "no bare numeric literal" gate, and the Python side must never be
    # a second source of truth for a threshold.
    scale = params["pct_scale"]
    one = scale / scale
    zero = params["zero_amount"]
    half_frac = params["tp_half_fraction"]
    dir_long = params["sig_shift_dir_long"]
    dir_short = params["sig_shift_dir_short"]
    dir_none = params["sig_shift_dir_none"]

    def _num(value, default=None):
        if value is None:
            return default
        try:
            return float(value)
        except (TypeError, ValueError):
            return default

    # Risk over opportunity: the box has risk-list static/dynamic and the
    # signed D1 score, but no Go-style "Verified" tri-state. A negative D1 or
    # a baked risk-list hit is the carrier's equivalent of a confirmed bear.
    bear = bool(ctx.get("_sell_bear_hit"))
    if not bear:
        score = _num(ctx.get("news_event_score"))
        bear = score is not None and score < zero
    if bear:
        direction = dir_short
    elif ctx.get("_sell_bull_active"):
        window = _num(params.get("sig_shift_signal_max_age_sec"), zero)
        if not window or window <= zero:
            window = _num(params.get("sell_signal_max_age_sec"), zero)
        at = _num(ctx.get("_sell_bull_at"))
        now = _num(ctx.get("now_ts"))
        if at is None or now is None or (now - at) <= window:
            direction = dir_long
        else:
            direction = dir_none
    else:
        direction = dir_none

    base_sl = scale * (one - float(params["stop_loss_ratio"]))
    base_reduce = scale * (one - float(params["reduce_position_ratio"]))
    board = _tp_thresholds(params, ctx.get("symbol") or "")
    out = {
        "dir": direction,
        "capped": False,
        "reduced": False,
        # Filled unconditionally so the four legs never need a second lookup.
        "sl_ratio": params["stop_loss_ratio"],
        "reduce_ratio": params["reduce_position_ratio"],
        "tp_pct": ctx.get("tp_pct"),
        "tp_giveback_pp": params["tp_giveback_pp"],
        "half_retr": board["half"],
        "clear_retr": board["clear"],
    }
    if direction == dir_none:
        return out

    max_pts = _num(params.get("sig_shift_max_pts"), zero) or zero
    sl_cap = _num(params.get("sig_shift_sl_cap_pts"), zero) or zero

    def _delta(key):
        """Clamp one positive magnitude; returns (magnitude, hit_cap)."""
        d = _num(params.get(key), zero) or zero
        if d <= zero:
            return zero, False
        hit = False
        if max_pts > zero and d > max_pts:
            d = max_pts
            hit = True
        if key == "sig_shift_sl_pts" and sl_cap > zero and d > sl_cap:
            d = sl_cap
            hit = True
        return d, hit

    d_tp, c1 = _delta("sig_shift_tp_pts")
    d_sl, c2 = _delta("sig_shift_sl_pts")
    d_red, c3 = _delta("sig_shift_reduce_pts")
    d_pb, c4 = _delta("sig_shift_pb_pts")
    out["capped"] = bool(c1 or c2 or c3 or c4)
    s_tp = direction * d_tp
    s_sl = direction * d_sl
    s_red = direction * d_red
    s_pb = direction * d_pb

    sl_eff = base_sl + s_sl
    red_eff = base_reduce + s_red
    if red_eff > zero and red_eff >= sl_eff:
        red_eff = sl_eff * half_frac
        out["reduced"] = True
    out["sl_ratio"] = one - sl_eff / scale
    out["reduce_ratio"] = one - red_eff / scale

    if out["tp_pct"] is not None:
        out["tp_pct"] = _num(out["tp_pct"]) + s_tp
    giveback = _num(out["tp_giveback_pp"], zero) or zero
    out["tp_giveback_pp"] = max(zero, giveback + s_tp)
    half = max(zero, float(board["half"]) + s_pb)
    clear = max(zero, float(board["clear"]) + s_pb)
    if half >= clear:
        half = clear * half_frac
        out["reduced"] = True
    out["half_retr"] = half
    out["clear_retr"] = clear
    return out


def _tp_half_qty(params, qty, can_use=None):
    """Half of qty in whole lots; ONE lot when half would not fill a lot.

    section HIGH-CHURN-FIX 13.1 (owner 2026-12-03): base = sellable (can_use), NOT held qty.
    Rounds to one lot when half would not fill one. This supersedes 2026-11-24
    ruling 5 ("sell all when half is sub-lot"). Unknown can_use (None) falls back
    to held qty: the executor has no outer early-exit, and a missing field that
    silently stalls the whole TP leg is far worse than selling slightly more.
    None means even one lot is unavailable -- leave it to the -7% clear leg.
    """
    lot = params["lot_size"]
    total = int(qty)
    if can_use is not None:
        total = min(total, int(can_use))
    if total < lot:
        return None
    half = (int(total * params["tp_half_fraction"]) // lot) * lot
    if not half:
        return lot
    return half


def _protective_cost(params, ctx):
    """Frozen true cost for protective legs when switch on; else position_cost."""
    if params.get("protective_cost_freeze_enabled"):
        v = _stop_num(ctx.get("protective_cost"))
        if v is not None and v > params["zero_amount"]:
            return v
    return ctx.get("position_cost")
def _protective_waterline_veto(params, ctx, cost, last, line_price):
    """Return reason string when recovery forbids a protective sell, else None."""
    if not params.get("protective_waterline_enabled"):
        return None
    zero = params["zero_amount"]; c = _stop_num(cost); l = _stop_num(last); ln = _stop_num(line_price)
    if c is None or c <= zero or l is None or l <= zero or ln is None or ln <= zero:
        return None
    if l >= c:
        return "above_water"
    buf = float(params.get("sell_confirm_reset_buffer_pct") or zero)
    if buf > zero and l > ln * (params["pct_scale"] + buf) / params["pct_scale"]:
        return "recovered_above_line"
    return None


def _tp_profit_protect_line(params, ctx, cost, peak_pnl, pnl_now):
    """Highest profit-protection line price currently breached, or None.

    Give-back budget: min(frac_pct of peak P&L, absolute cap points).
    Profit lock: a hard P&L floor once the peak cleared the arm threshold.
    All units are P&L points (percentage points on cost); 0 disables a term.
    """
    zero = params["zero_amount"]
    if not params["tp_profit_protect_enabled"]:
        return None
    if cost is None or peak_pnl is None or pnl_now is None:
        return None
    # 2026-12-30 D1: profit-protect arms at its own gate (default 5.0); <=0 or
    # missing falls back to the legacy tp_peak_arm_pct for rollback.
    arm = params.get("tp_profit_protect_arm_pct")
    if arm is None or float(arm) <= zero:
        arm = params["tp_peak_arm_pct"]
    if float(peak_pnl) < float(arm):
        return None
    scale = params["pct_scale"]
    budget = None
    frac = params["tp_profit_giveback_frac_pct"]
    if frac is not None and float(frac) > zero:
        budget = float(peak_pnl) * float(frac) / scale
    cap = params["tp_profit_giveback_cap_pp"]
    if cap is not None and float(cap) > zero:
        cap_val = float(cap)
        if budget is None or cap_val < budget:
            budget = cap_val
    line = None
    if budget is not None and budget > zero and float(pnl_now) <= float(peak_pnl) - budget:
        line = float(cost) * (scale + float(peak_pnl) - budget) / scale
    lock = params["tp_profit_lock_pp"]
    if lock is not None and float(lock) > zero and float(pnl_now) <= float(lock):
        lock_line = float(cost) * (scale + float(lock)) / scale
        if line is None or lock_line > line:
            line = lock_line
    return line


def _tp_trail_band(params, ctx, cost, peak, default_band):
    """A2: ATR-adaptive peak-retrace band (%) once peak profit clears arm gate."""
    if not params.get("tp_trail_atr_enabled"):
        return default_band
    zero = _ZERO_F
    arm = float(params.get("tp_trail_atr_arm_pct") or zero)
    mult = float(params.get("tp_trail_atr_mult") or zero)
    floor = float(params.get("tp_trail_atr_floor_pct") or zero)
    if arm <= zero or (mult <= zero and floor <= zero):
        return default_band
    peak_pnl = _tp_pnl_pct(params, cost, peak)
    if peak_pnl is None or peak_pnl < arm:
        return default_band
    vol = _stop_vol_pct(params, ctx, bars_key="tp_trail_atr_bars")
    if vol is None or vol <= zero:
        return default_band
    band = mult * vol if mult > zero else zero
    if band < floor:
        band = floor
    if band <= zero:
        return default_band
    return band


def _tp_blowoff_line(params, ctx, peak, cost, pnl_now):
    """A3: blow-off line (volume spike + peak retrace + minimum profit)."""
    if not params.get("tp_blowoff_enabled"):
        return None
    zero = _ZERO_F
    vol_ratio = _stop_num(ctx.get("volume_ratio"))
    vol_th = float(params.get("tp_blowoff_vol_ratio") or zero)
    retr_th = float(params.get("tp_blowoff_retr_pct") or zero)
    min_profit = float(params.get("tp_blowoff_min_profit_pct") or zero)
    if vol_ratio is None or vol_th <= zero or retr_th <= zero:
        return None
    if vol_ratio < vol_th:
        return None
    if pnl_now is None or pnl_now < min_profit:
        return None
    retr = _tp_retr_pct(params, peak, ctx.get("last_price"))
    if retr is None or retr < retr_th:
        return None
    scale = params["pct_scale"]
    return float(peak) * (scale - retr_th) / scale


def _stop_breakeven_ratio(params, ctx, cost, base_ratio):
    """A1: breakeven-lock ratio when armed, else None (old stop line wins)."""
    if not params.get("stop_breakeven_enabled"):
        return None
    zero = _ZERO_F
    arm = float(params.get("stop_breakeven_arm_pct") or zero)
    if arm <= zero:
        return None
    if cost is None or float(cost) <= zero:
        return None
    peak = ctx.get("tp_peak")
    peak_pnl = _tp_pnl_pct(params, cost, peak)
    if peak_pnl is None or peak_pnl < arm:
        return None
    extra = float(params.get("stop_breakeven_extra_pp") or zero)
    if extra < zero:
        extra = zero
    scale = params["pct_scale"]
    one = scale / scale
    ratio = one + extra / scale
    if ratio <= float(base_ratio):
        return None
    return ratio


def _reduce_vol_ratio(params, ctx, base_ratio):
    """B3: earlier trim ratio under high volatility; None when disabled/unreadable."""
    if not params.get("reduce_vol_enabled"):
        return None
    zero = _ZERO_F
    mult = float(params.get("reduce_vol_mult") or zero)
    floor = float(params.get("reduce_vol_floor_pp") or zero)
    cap = float(params.get("reduce_vol_cap_pp") or zero)
    if mult <= zero or (floor <= zero and cap <= zero):
        return None
    vol = _stop_vol_pct(params, ctx, bars_key="reduce_vol_bars")
    if vol is None or vol <= zero:
        return None
    band = mult * vol
    if floor > zero and band < floor:
        band = floor
    if cap > zero and band > cap:
        band = cap
    if band <= zero:
        return None
    scale = params["pct_scale"]
    one = scale / scale
    ratio = float(base_ratio) + band / scale
    if ratio > one:
        ratio = one
    if ratio <= float(base_ratio):
        return None
    return ratio


def rule_take_profit(params, ctx):
    """Stage 0 of the take-profit ladder: sell HALF, never the whole position.

    Owner ruling 2026-11-24 (nine rulings, plan docs/PLAN_TP_LADDER_20261124.md):
    the old flat `take_profit_ratio` full exit is GONE. Two triggers, two units:

      * the position has its own strategy take-profit point (`tp_pct`, baked per
        code): fire when the holding's P&L in POINTS reaches it. Dragon 30,
        double-bump 15, dragon-return 25, everything else has none;
      * it has none (the `fac_*` majority): the position arms only after its
        PEAK P&L cleared `tp_peak_arm_pct`, then gives back `half_retr` percent
        of the peak PRICE. That retrace is a percentage of the high, not a
        point give-back -- the two are different rulers on purpose.

    Manual positions and stage-1 positions never fire here.
    """
    if not ctx.get("trading_day"):
        return None
    if not params["tp_ladder_enabled"]:
        return None
    if not ctx.get("tp_known"):
        return None
    if ctx.get("tp_manual"):
        return None
    if ctx.get("tp_stage"):
        return None
    last = ctx.get("last_price")
    qty = ctx.get("position_qty")
    peak = ctx.get("tp_peak")
    if last is None or not qty or peak is None:
        return None
    # Owner 2026-11-25 (D1): this leg exists to PROTECT PROFIT ALREADY MADE.
    # While the position is underwater a peak retrace is not a take-profit
    # problem at all -- that is the -4% trim / -7% clear ladder
    # (rule_reduce_position / rule_stop_loss). Live 2026-11-25: peaks of
    # +1.49% / +1.47% / +2.88% fired half-sales at -2.56% / -3.81% / -1.65%.
    # A missing cost makes the leg abstain, the same direction as stop_loss.
    cost = _tp_cost_of(params, ctx)
    pnl_now = _tp_pnl_pct(params, cost, last)
    if pnl_now is None or pnl_now <= params["zero_amount"]:
        return None
    # HUANGTAI-TP-AUDIT-20261207 (owner ruling #5): never take profit below
    # cost. The live case: 000995 was "taken profit" at 16.53 against a replayed
    # cost of 16.6934 -- a real loss of -0.979% booked under a profit label.
    # `_tp_cost_ok` compares the TICK against cost+fee buffer; the ORDER price
    # is then built from the line by `_tp_order_price`, never from the tick.
    allow, why = _tp_cost_ok(params, ctx, cost, last)
    if why:
        ctx["_tp_gate_reason"] = why
    if not allow:
        return None
    # SELL-LEG-GUARD 2026-12-01 (D-5): the ladder reads the SHIFTED lines. A
    # long signal raises the target and widens the peak-retrace band; a bearish
    # one does the opposite. With dir=0 these are the untouched baked values.
    lines = _shifted_lines(params, ctx)
    peak_pnl = _tp_pnl_pct(params, cost, peak)
    protect_line = _tp_profit_protect_line(params, ctx, cost, peak_pnl, pnl_now)
    line_price = protect_line
    blowoff_line = _tp_blowoff_line(params, ctx, peak, cost, pnl_now)
    if blowoff_line is not None and (line_price is None or blowoff_line > line_price):
        line_price = blowoff_line
    tp_pct = lines["tp_pct"]
    if tp_pct is not None:
        if pnl_now < float(tp_pct):
            if line_price is None:
                return None
        else:
            tp_line = float(cost) * (params["pct_scale"] + float(tp_pct)) / params["pct_scale"]
            if line_price is None or tp_line > line_price:
                line_price = tp_line
    else:
        retr = _tp_retr_pct(params, peak, last)
        half_retr = _tp_trail_band(params, ctx, cost, peak, lines["half_retr"])
        if peak_pnl is None or retr is None:
            if line_price is None:
                return None
        elif peak_pnl >= params["tp_peak_arm_pct"] and retr >= half_retr:
            retr_line = float(peak) * (params["pct_scale"] - half_retr) / params["pct_scale"]
            if line_price is None or retr_line > line_price:
                line_price = retr_line
        elif line_price is None:
            return None
    if line_price is None:
        return None
    # section HIGH-CHURN-FIX 13.1: pass sellable qty (context_for injects can_use_qty; None=unknown).
    half = _tp_half_qty(params, qty, ctx.get("can_use_qty"))
    if half is None:
        return None
    # 301600-TP-HIT 2026-12-18: the criterion line travels on ctx for
    # observation/sell_lines; the quote below may sit under it in hit mode.
    ctx["_tp_line_price"] = line_price
    hit_mode = _protective_mode(params)
    if hit_mode:
        price = _tp_order_price(params, ctx, line_price, None, mode=hit_mode)
    else:
        price = _tp_order_price(params, ctx, line_price, cost)
    if price is None:
        return None
    return make_signal(params, ctx, "take_profit", "sell", None, price, qty=half)


def rule_take_profit_clear(params, ctx):
    """Stage 1: clear what is left -- under the peak, or off the dragon board.

    Two independent clear triggers, both decided here so the round loop stays a
    dispatcher:

      * dragon open-board (owner ruling 9 + 2026-11-24 clarification): the name
        sealed the board today and has been off it for
        `tp_dragon_open_no_reseal_sec` without re-sealing. NO 30% precondition
        -- "the dragon is often already a tail when we buy it" -- so this fires
        at any stage, profit or loss;
      * stage-1 trail: after the half sale the rest follows the PEAK. With a
        strategy target the ruler is give-back IN POINTS (`tp_giveback_pp`,
        i.e. 30% -> 25%); without one it is a retrace of the peak PRICE
        (`clear_retr`, 3%/5% on 10cm, 5%/8% on 20cm, 6%/10% on 30cm).
    """
    if not ctx.get("trading_day"):
        return None
    if not params["tp_ladder_enabled"]:
        return None
    if not ctx.get("tp_known"):
        return None
    if ctx.get("tp_manual"):
        return None
    last = ctx.get("last_price")
    qty = ctx.get("position_qty")
    peak = ctx.get("tp_peak")
    if last is None or not qty or peak is None:
        return None
    if ctx.get("tp_dragon_open_no_reseal"):
        return make_signal(params, ctx, "take_profit_clear", "sell", None, last, qty=int(qty))
    # Owner 2026-11-25 (D1): the stage-1 trail leg protects profit too, for the
    # same reason as rule_take_profit. The dragon open-board leg above has
    # already returned, so it is never subject to this gate (owner ruling 9:
    # "the dragon is often already a tail when we buy it").
    cost = _tp_cost_of(params, ctx)
    pnl_now = _tp_pnl_pct(params, cost, last)
    if pnl_now is None:
        return None
    # SELL-EXIT-20261208: the trailing clear leg is a PROTECTIVE leg, not a
    # bookkeeping take-profit, so an unrealised loss no longer vetoes it.
    if params.get("tp_clear_require_profit") and pnl_now <= params["zero_amount"]:
        return None
    # Cost gate exemption: it must still be able to leave below cost.
    if ctx.get("tp_stage") != params["tp_stage_half"]:
        return None
    lines = _shifted_lines(params, ctx)
    peak_pnl = _tp_pnl_pct(params, cost, peak)
    tp_pct = lines["tp_pct"]
    line_price = None
    if tp_pct is not None:
        if peak_pnl is not None and peak_pnl - pnl_now >= lines["tp_giveback_pp"]:
            line_price = (float(peak) - float(cost) * lines["tp_giveback_pp"] / params["pct_scale"])
    else:
        retr = _tp_retr_pct(params, peak, last)
        clear_retr = _tp_trail_band(params, ctx, cost, peak, lines["clear_retr"])
        if retr is not None and retr >= clear_retr:
            line_price = float(peak) * (params["pct_scale"] - clear_retr) / params["pct_scale"]
    # Profit-lock floor: an existing trail criterion line is never overwritten
    # when the trail already fired.
    lock_line = None
    if params["tp_profit_protect_enabled"]:
        lock = params["tp_profit_lock_pp"]
        # 2026-12-30 D1/D2: lock floor arms at tp_profit_protect_arm_pct
        # (fallback tp_peak_arm_pct) and only fires while still in profit
        # (pnl_now > 0); the 7% trail leg above keeps its old semantics.
        arm = params.get("tp_profit_protect_arm_pct")
        if arm is None or float(arm) <= params["zero_amount"]:
            arm = params["tp_peak_arm_pct"]
        if (lock is not None and float(lock) > params["zero_amount"]
                and peak_pnl is not None
                and float(peak_pnl) >= float(arm)
                and pnl_now > params["zero_amount"]
                and float(pnl_now) <= float(lock)):
            lock_line = float(cost) * (params["pct_scale"] + float(lock)) / params["pct_scale"]
    if line_price is None:
        line_price = lock_line
    if line_price is None:
        return None
    # Protective leg quotes at the counterparty price, never with the cost floor.
    # The CRITERION line travels on ctx for the observation-window reset buffer:
    # feeding the quote back in would let a 17.32 line reset at ~16.87.
    ctx["_tp_line_price"] = line_price
    hit_mode = _protective_mode(params)
    if hit_mode:
        price = _tp_order_price(params, ctx, line_price, None, mode=hit_mode)
    else:
        price = _tp_order_price(params, ctx, line_price, cost)
    if price is None:
        return None
    return make_signal(params, ctx, "take_profit_clear", "sell", None, price, qty=int(qty))


def _stop_num(value):
    """Parse a numeric context/PARAMS reading; None or invalid -> None.

    Missing readings stay missing (never coerced to zero) so stress quorum and
    probe-guard fail-closed logic can distinguish absent data from a zero.
    """
    if value is None:
        return None
    try:
        return float(value)
    except (TypeError, ValueError):
        return None


def _stop_vol_pct(params, ctx, bars_key=None):
    """ATR% from closed daily bars, else today's high-low range%; None if missing."""
    scale = params["pct_scale"]
    zero = params["zero_amount"]
    one = scale / scale
    zero_i = int(zero)
    bars = ctx.get("bars_closed") or []
    n_raw = params.get(bars_key or "stop_loss_adaptive_atr_bars")
    n = int(n_raw) if n_raw is not None else zero_i
    if n > zero_i and len(bars) > n:
        rows = bars[-int(n + one):]
        trs = []
        for i in range(int(zero + one), len(rows)):
            hi = _stop_num(rows[i].get("high"))
            lo = _stop_num(rows[i].get("low"))
            pc = _stop_num(rows[i - int(zero + one)].get("close"))
            if hi is None or lo is None or pc is None or hi < lo or pc <= zero:
                trs = []
                break
            tr = max(hi - lo, abs(hi - pc), abs(lo - pc))
            trs.append(tr)
        last_close = _stop_num(rows[-int(one)].get("close"))
        if trs and last_close is not None and last_close > zero:
            avg_tr = sum(trs) / len(trs)
            return avg_tr / last_close * scale
    hi = _stop_num(ctx.get("day_high"))
    lo = _stop_num(ctx.get("day_low"))
    prev = _stop_num(ctx.get("prev_close"))
    if hi is not None and lo is not None and prev is not None and prev > zero and hi >= lo:
        return (hi - lo) / prev * scale
    return None


def _stop_stress_of(params, ctx):
    """(known, hits) over four independent in-box stress signals.

    Missing readings are NOT counted as known and never as stress.
    Returns (known_count, hit_count); caller applies quorum/veto thresholds.
    """
    zero = params["zero_amount"]
    scale = params["pct_scale"]
    zero_i = int(zero)
    one_i = int(scale / scale)
    known = zero_i
    hits = zero_i
    last = _stop_num(ctx.get("last_price"))
    prev = _stop_num(ctx.get("prev_close"))
    vr = _stop_num(ctx.get("volume_ratio"))
    if vr is not None and vr > zero and last is not None and prev is not None and prev > zero:
        day_pct = (last - prev) / prev * scale
        known += one_i
        if (vr >= float(params["stop_loss_stress_vol_ratio"])
                and day_pct <= float(params["stop_loss_stress_day_pct"])):
            hits += one_i
    flow = ctx.get("flow_today_pct")
    if flow is None:
        flow = ctx.get("flow_cap_today_pct")
    flow = _stop_num(flow)
    if flow is not None:
        known += one_i
        if flow <= float(params["stop_loss_stress_flow_pct"]):
            hits += one_i
    sector = str(ctx.get("sector_state") or "")
    trend = str(ctx.get("trend_stock") or "")
    action = str(ctx.get("pool_action") or "")
    if sector or trend or action:
        known += one_i
        if (sector == "retreat" or trend == "down" or action == "reduce_only"):
            hits += one_i
    vd = _stop_num(ctx.get("vwap_dev"))
    if vd is not None:
        known += one_i
        if vd <= float(params["stop_loss_stress_vwap_pct"]):
            hits += one_i
    return known, hits


def _stop_loss_lines(params, ctx):
    """Widened stop/trim ratios for one round; never tightens, falls back old band."""
    base = _shifted_lines(params, ctx)
    zero = params["zero_amount"]
    scale = params["pct_scale"]
    one = scale / scale
    out = {"sl_ratio": base["sl_ratio"], "reduce_ratio": base["reduce_ratio"],
           "buffer_pp": zero, "loss_pp": zero,
           "stress": False, "known": int(zero), "dir": base["dir"]}
    if not params.get("stop_loss_adaptive_enabled"):
        return out
    known, hits = _stop_stress_of(params, ctx)
    need_raw = params.get("stop_loss_stress_min_signals")
    need = int(need_raw) if need_raw is not None else int(zero)
    stress = need > int(zero) and hits >= need
    out["known"] = known
    out["stress"] = stress
    if need <= int(zero) or known < need or stress:
        return out
    if base["dir"] == params["sig_shift_dir_short"]:
        return out
    mult = float(params.get("stop_loss_adaptive_atr_mult") or zero)
    cap = float(params.get("stop_loss_adaptive_cap_pp") or zero)
    vol = _stop_vol_pct(params, ctx)
    if mult <= zero or cap <= zero or vol is None or vol <= zero:
        return out
    buf = min(cap, mult * vol)
    if buf <= zero:
        return out
    base_sl_loss = scale * (one - float(base["sl_ratio"]))
    base_red_loss = scale * (one - float(base["reduce_ratio"]))
    sl_loss = base_sl_loss + buf
    red_loss = base_red_loss + buf
    sl_ratio = one - sl_loss / scale
    red_ratio = one - red_loss / scale
    if sl_ratio > float(base["sl_ratio"]):
        sl_ratio = base["sl_ratio"]
    if red_ratio > float(base["reduce_ratio"]):
        red_ratio = base["reduce_ratio"]
    if red_ratio <= sl_ratio:
        red_ratio = base["reduce_ratio"]
    out["sl_ratio"] = sl_ratio
    out["reduce_ratio"] = red_ratio
    out["buffer_pp"] = buf
    out["loss_pp"] = sl_loss
    return out


def _stop_probe_guard(params, ctx, lines, cost, last):
    """Return True => this round must NOT emit the full stop_loss signal.

    Missing readings / insufficient stress quorum disable the guard (old
    behaviour, fail-closed to selling). Stress confirmed disables it too.
    A bearish shifted direction also disables it: risk evidence must never
    be delayed by the probe guard.
    """
    if not params.get("stop_loss_adaptive_enabled"):
        return False
    if not params.get("stop_loss_probe_guard_enabled"):
        return False
    if lines.get("stress"):
        return False
    zero = params["zero_amount"]
    scale = params["pct_scale"]
    need_raw = params.get("stop_loss_stress_min_signals")
    need = int(need_raw) if need_raw is not None else int(zero)
    if need <= int(zero):
        return False
    if int(lines.get("known") or zero) < need:
        return False
    if lines.get("dir") == params["sig_shift_dir_short"]:
        return False
    if cost is None or float(cost) <= zero or last is None:
        return False
    last = float(last)
    loss_pp = (float(cost) - last) / float(cost) * scale
    windows = params.get("stop_loss_probe_open_windows") or []
    hhmm = ctx.get("hhmm")
    if hhmm and rule_window_hit(params, windows, str(hhmm)):
        sl_loss = float(lines.get("loss_pp") or zero)
        if sl_loss <= zero:
            sl_loss = scale * (scale / scale - float(lines["sl_ratio"]))
        extra = float(params.get("stop_loss_probe_open_extra_pp") or zero)
        if extra > zero and loss_pp < sl_loss + extra:
            return True
    low = _stop_num(ctx.get("day_low"))
    rb = float(params.get("stop_loss_probe_rebound_pct") or zero)
    if low is not None and low > zero and rb > zero and last > low:
        rebound_pct = (last - low) / low * scale
        if rebound_pct >= rb:
            return True
    return False


def rule_stop_loss(params, ctx):
    """P0 stop-loss signal for a held position (the CLEAR step of the ladder).

    STOP-LADDER 2026-11-20 (owner; retuned 2026-12-01 to -7%): the clear-out
    line closes the WHOLE position and its window settlement is unconditional.
    SELL-LEG-GUARD D-6 (2026-12-01, overrides 11-20): the line itself NOW
    participates in signal shifting, but by at most 1 percentage point -- a
    long signal can only move -7% to -8%, never turn this into a take-profit.
    """
    if not ctx.get("trading_day"):
        return None
    last = ctx.get("last_price")
    cost = _protective_cost(params, ctx)
    qty = ctx.get("position_qty")
    if last is None or cost is None or not qty:
        return None
    lines = _stop_loss_lines(params, ctx)
    be_ratio = _stop_breakeven_ratio(params, ctx, cost, lines["sl_ratio"])
    if be_ratio is not None:
        lines = dict(lines)
        lines["sl_ratio"] = be_ratio
        scale = params["pct_scale"]
        one = scale / scale
        lines["loss_pp"] = scale * (one - be_ratio)
    line_ratio = lines["sl_ratio"]
    if last > cost * line_ratio:
        return None
    _wwhy = _protective_waterline_veto(params, ctx, cost, last, cost * line_ratio)
    if _wwhy: ctx["_waterline_reason"] = _wwhy; return None
    # STOP-LOSS-RISK-ADAPTIVE 2026-12-17: the probe guard may suppress this
    # round's clear signal; missing data / bear shift / stress never suppress.
    if _stop_probe_guard(params, ctx, lines, cost, last):
        ctx["_stop_guard_reason"] = "stop_loss_probe"
        if not params.get("sell_confirm_monotonic_enabled"): return None
        if params.get("protective_waterline_enabled"): return None
        # rollback (waterline off): emit raw hit so _confirm_sell arms window.
    # SELL-EXIT-20261208: protective leg quotes hit; resting at the line waits for a
    # pullback that may never come.
    ctx["_tp_line_price"] = cost * line_ratio
    hit_mode = _protective_mode(params)
    if hit_mode:
        price = _tp_order_price(params, ctx, last, None, mode=hit_mode)
        if price is None:
            return None
    else:
        price = last
    return make_signal(params, ctx, "stop_loss", "sell", None, price, qty=qty)


def rule_reduce_position(params, ctx):
    """P0 trim signal: the FIRST step of the stop ladder (default -4%).

    Owner ruling 2026-11-20 (retuned 2026-12-01): "4 points trim, 7 points
    clear". This leg sells `reduce_position_fraction` of the position (whole
    lots only, floor); the clear-out leg is rule_stop_loss.
    SELL-LEG-GUARD (2026-12-01): the old `rule_bull_override` ("hold instead
    of trim") is RETIRED. A long signal now widens the trim line itself; the
    two lines can never collapse onto the same price.

    Returns None when the remaining qty would not make a whole lot: a
    position too small to halve stays with the clear-out leg rather than
    paying a fee to sell nothing.
    """
    if not ctx.get("trading_day"):
        return None
    last = ctx.get("last_price")
    cost = _protective_cost(params, ctx)
    qty = ctx.get("position_qty")
    if last is None or cost is None or not qty:
        return None
    lines = _stop_loss_lines(params, ctx)
    ratio = lines["reduce_ratio"]
    vol_ratio_line = _reduce_vol_ratio(params, ctx, ratio)
    if vol_ratio_line is not None:
        ratio = vol_ratio_line
    if last > cost * ratio:
        return None
    _wwhy = _protective_waterline_veto(params, ctx, cost, last, cost * ratio)
    if _wwhy: ctx["_waterline_reason"] = _wwhy; return None
    lot = params["lot_size"]
    # section HIGH-CHURN-FIX 13.1 (owner 2026-12-03): base = sellable, not held qty.
    # Unknown can_use => fall back to held qty (no outer early-exit here).
    # Sellable < one lot => abstain; the -7% clear leg owns that case.
    base = int(qty)
    can_use = ctx.get("can_use_qty")
    if can_use is not None:
        try:
            base = min(base, int(can_use))
        except (TypeError, ValueError):
            pass
    if base < lot:
        return None
    trimmed = (int(base * params["reduce_position_fraction"]) // lot) * lot
    if not trimmed:
        trimmed = lot  # top up to one lot when half is sub-lot (supersedes old "leave to clear leg")
    # SELL-EXIT-20261208: the trim leg uses the same quote rule as the other three.
    ctx["_tp_line_price"] = cost * ratio
    hit_mode = _protective_mode(params)
    if hit_mode:
        price = _tp_order_price(params, ctx, last, None, mode=hit_mode)
        if price is None:
            return None
    else:
        price = last
    return make_signal(params, ctx, "reduce_position", "sell", None, price, qty=trimmed)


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


# --- CARRIER-PARITY-1105: pure predicates for the three money-path legs -----
#
# These mirror the Go side one for one (buy_reserve.go sendRoomLimit,
# buy_reprice_20261105.go repriceDeviationPct / repriceWorthCancelling,
# controller.go SweepOrders signal-gone). They live INSIDE the rule layer so
# the sandbox artifact inlines the same arithmetic, and they stay pure: no
# I/O, no clock, no randomness and NO numeric literal -- every threshold and
# even the arithmetic identities come from PARAMS, so a knob change always
# goes through a re-bake.

def rule_leg_seconds(params, key):
    """The enabled value of a money-path leg, or None when it is switched off.

    Both legs ship off from Go (factory 0). Treating "off" as a real threshold
    would make every resting order cancel in the first round.
    """
    value = params[key]
    if not value:
        return None
    return float(value)


def rule_room_guard_on(params):
    """Is the pre-send budget backstop armed? Factory: on."""
    return bool(params["buy_room_guard"])


def rule_room_limit(params, room, room_ok, others, cash, cash_ok):
    """Pure arithmetic of the pre-send backstop -> (limit, has_trustworthy_limit).

    Others' reservations SUBTRACT from the room; the old Go bug added them,
    which let two same-round buys each spend the full remaining budget. When
    the target room is unreadable, fall back to available cash minus others;
    only when BOTH rulers are missing do we report no limit (caller passes).
    """
    zero = params["zero_amount"]
    if others is None or others < zero:
        others = zero
    if room_ok and room is not None:
        return max(room - others, zero), True
    if cash_ok and cash is not None:
        return max(cash - others, zero), True
    return zero, False


def rule_reprice_deviation_pct(params, order_price, vwap):
    """Deviation of a resting limit from VWAP in percent -> (dev, ref_ok)."""
    floor = params["min_price"]
    if order_price is None or vwap is None:
        return None, False
    if order_price < floor or vwap < floor:
        return None, False
    return (order_price - vwap) / vwap * params["pct_scale"], True


def rule_reprice_worth_cancelling(params, dev, threshold):
    """Both directions matter: too high overpays, too low never fills."""
    if dev is None or not threshold:
        return False
    return abs(dev) >= threshold


def rule_is_strategic_buy(params, kind):
    """Only strategic buys are ours to cancel; T legs and manual orders are not."""
    return kind in (params.get("buy_signals") or [])


def rule_strategy_admit(params, go_id):
    """The live-trading tab's strategy switch, mirrored from Go signalctl.admit.

    STRATEGY-SWITCH-SYNC (2026-11-06, owner): the enabled-rule set is the tab's
    whitelist, never a second list invented by the carrier. Two branches, both
    word-for-word the Go semantics:
      * empty whitelist = legacy "all known built-ins": form strategies plus
        fac_/pat_ library rules; momentum and unknown keys must be named;
      * non-empty whitelist = explicit membership only.
    An unrecognisable source key is refused in BOTH branches -- a rule nobody
    can attribute must never become a live order.
    """
    allow = params["enabled_strategies"]
    if not go_id:
        return False
    if not allow:
        if go_id in params["default_allowed_strategies"]:
            return True
        if go_id.startswith(params["factor_id_prefix"]):
            return True
        if go_id.startswith(params["pattern_id_prefix"]):
            return True
        return False
    return go_id in allow


_SELL_KINDS = ("reduce_position", "stop_loss", "take_profit",
               "take_profit_clear", "take_profit_requote")


def rule_signal_scope(params, short_code):
    """'buy' / 'sell' / '' from a counter remark short code.

    Exact match only: <kind code><symbol_head_len digits>. The old
    _kind_of_short() prefix test reads DR600000 as "dragon" (true kind:
    dragon_return) and LD1600000 as leader_decay (true: leader_decay_v2),
    because it takes the first startswith hit in dict order. That was
    harmless only while buy_signals held one kind, and stops being harmless
    the moment the sell leg asks for a scope.
    '' means UNKNOWN -> the caller must not cancel on this reading.
    """
    codes = params.get("signal_codes") or {}
    head = int(params["symbol_head_len"])
    by_code = {}
    for kind, code in codes.items():
        code = str(code or "")
        if code:
            by_code[code] = kind
    for code in sorted(by_code, key=len, reverse=True):
        if short_code.startswith(code) and len(short_code) == len(code) + head:
            return "sell" if by_code[code] in _SELL_KINDS else "buy"
    return ""


def rule_signal_is_t_leg(params, short_code):
    """T legs keep their own pacing; they are never signal-watched."""
    for code in (params.get("t_signal_codes") or {}).values():
        if str(code or "") and short_code.startswith(str(code)):
            return True
    return False
# ==== RULE LAYER END ====



def _ported_static_table():
    """kind -> (fn, module name) read from what the builder inlined.

    A module named in params but contributing nothing is reported by
    load_ported_modules as a failure, not as "no signals today".
    """
    out = {}
    for name, table in _PORTED_INLINE.items():
        for kind, fn in (table or {}).items():
            out[kind] = (fn, name)
    return out


def register_ported_rule(kind, fn, source):
    """Add one ported rule to the registry.

    A duplicate kind is a build failure, not a last-write-wins: two rules with
    the same short code would make the counter-remark idempotency check prove
    the wrong intent (the first rule's orders would silence the second's).
    """
    if kind in _PORTED_RULES and _PORTED_RULES[kind][1] != source:
        raise ValueError("ported_rule_kind_conflict:%s(%s,%s)"
                         % (kind, _PORTED_RULES[kind][1], source))
    _PORTED_RULES[kind] = (fn, source)


def load_ported_modules(params):
    """Import the ported rule modules and register what they expose.

    Fail-loud-but-continue: a module that will not import is recorded in
    params-visible state so the round reports it. A strategy module that is
    silently missing is the "it looks like it runs but nothing was ever loaded"
    shape this repo keeps getting bitten by (see the 2026-11-02 dead-gauge notes).
    """
    # Static list on purpose: the build gate must be able to see which symbols
    # the artifact can reach, so there is no dynamic import here (and the sandbox
    # artifact has no import at all -- the builder inlines the bodies instead).
    table = {}
    try:
        table.update(_ported_static_table())
    except Exception as exc:  # noqa: BLE001
        return [], ["table_unavailable:%s" % repr(exc)[:80]]
    wanted = params.get("ported_modules") or sorted(set(src for _k, (_f, src) in table.items()))
    loaded, failed = [], []
    for name in wanted:
        kinds = [k for k, (_f, src) in table.items() if src == name]
        if not kinds:
            # The module was named but registers nothing: it did not come along
            # (package missing a file, or the sandbox inline failed). Report it
            # red -- folding "not loaded" into "no signal today" is the exact
            # failure shape this repo keeps getting bitten by.
            failed.append("%s:no_rules_registered" % name)
            continue
        for kind in kinds:
            try:
                register_ported_rule(kind, table[kind][0], name)
            except ValueError as exc:
                failed.append("%s:%s" % (name, repr(exc)[:80]))
                continue
        loaded.append(name)
    return loaded, failed


def ported_leg_status():
    """Which judgement legs the artifact declares, and which of those it can CALL.

    Two questions, deliberately asked separately: "the module was inlined" was always
    answerable and was never enough -- the 11-04 build carried rules_sizing's code while
    no name could reach its readout, so every shadow row was journalled without a sizing
    number and no screen said so. declared-but-unbound is the shape this line exists to
    make loud.

    In the repository copy both lists are empty (nothing is inlined there), and that is
    reported as "none", never as an error.
    """
    declared = []
    for names in (_PORTED_LEGS_DECLARED or {}).values():
        declared.extend(names or [])
    declared = sorted(set(declared))
    bound = sorted(k for k in declared if callable(_PORTED_LEGS.get(k)))
    return {"declared": declared, "bound": bound,
            "unbound": sorted(set(declared) - set(bound))}


def ported_knob_status(params):
    """Declared knobs of the inlined modules vs what PARAMS actually carries.

    Why this exists next to ported_load_status: "the module arrived" and "the module
    can read its thresholds" are two different facts, and only the first one was ever
    checked. The 11-04 batch is the proof -- rules_form was inlined, registered four
    kinds, passed every build gate, and raised KeyError('bd_min_bars') on its first
    call because 102 of the knobs it declares existed nowhere in the parameter file.
    The builder now refuses such an artifact; this leg is so an operator on a box can
    see the same number without rebuilding anything.

    declared=0 is NOT a pass: it means nothing was inlined (an unbaked source copy),
    which is why the module count is printed alongside it.
    """
    ledger = _PORTED_KNOBS or {}
    missing = []
    declared = 0
    for module in sorted(ledger):
        for key in (ledger.get(module) or []):
            declared += 1
            if key not in params:
                missing.append("%s:%s" % (module, key))
    return {"declared": declared, "modules": sorted(ledger), "missing": sorted(missing)}

def rule_arm_mode(params, kind):
    """shadow | live | off for one rule (default off for anything ported).

    Why this exists instead of "port it and it trades": docs/IMPL_QMT_INTERNAL_LOOP
    .md requires every P1 rule to run in shadow against the Go engine for at
    least five trading days
    before it may touch money, because a threshold that was re-calibrated wrong
    changes the strategy's MEANING without changing any number anyone can see.
    Shadow means the rule computes, is counted, and never places.
    """
    modes = params.get("rule_arm") or {}
    if kind in modes:
        return str(modes.get(kind) or "off")
    if kind in (params.get("builtin_rules") or []):
        return "live"
    return "off"

def ported_load_status(params):
    """Which ported rule modules actually arrived, and which did not.

    This exists because "the box is running 4 rules instead of the 20 that were
    tested" is invisible from the outside: the round simply produces fewer
    signals, which looks exactly like a quiet market. Anything that cannot be
    loaded has to be said out loud (log, --selftest, round summary) -- the same
    stance the news and quote legs take with "not fetched" vs "nothing there".
    """
    table = _ported_static_table()
    wanted = list(params.get("ported_modules") or [])
    # "carried in the artifact" and "produces a signal kind" are two different
    # facts and must be counted separately:
    #   name present in _PORTED_INLINE -> the builder really shipped this module
    #     (its RULES snapshot is baked in, even when that snapshot is empty --
    #     rules_t and rules_sizing are judgement legs: they decide whether/how big,
    #     they emit no signal kind of their own);
    #   name absent -> the file was missing or the inline failed. That is a shortage.
    # Counting "modules that have kinds" as loaded used to report both judgement
    # legs as missing, which mixed "by design" into the same readout as "a file is
    # gone". Split apart, EXEC_RULES_ALERT fires only for a real shortage.
    present = sorted(_PORTED_INLINE)
    kinds = sorted(table)
    kinds_by_module = {}
    for _kind, (_fn, src) in table.items():
        kinds_by_module[src] = kinds_by_module.get(src, 0) + 1
    missing = [name for name in wanted if name not in present]
    judgement = [name for name in wanted
                 if name in present and kinds_by_module.get(name, 0) == 0]
    armed = {kind: rule_arm_mode(params, kind) for kind in kinds}
    return {"wanted": wanted, "loaded": present, "missing": missing,
            "judgement": judgement, "kinds": kinds,
            "kinds_by_module": kinds_by_module, "armed": armed}


# ---------------------------------------------------------------------------
# JUDGEMENT ACCESSOR (SCARRIER-SHADOW, 2026-11-05)
# ---------------------------------------------------------------------------

# What we ask the sizing leg for, and the name it travels under in the journal.
# Kept as a table so the wire contract and the journal can never drift apart by
# somebody "just adding one more field" in one place only.
#  * market_scale / target  -> typed columns on the brain side (nullable REAL)
#  * hard_block / t_allowed / missing_key_dims -> sizing_note (free ASCII text)
_SHADOW_JUDGEMENT_TYPED = ("market_scale", "target")
_SHADOW_JUDGEMENT_NOTE = ("hard_block", "t_allowed", "missing_key_dims", "emotion_phase")


def _judgement_view(ctx, positions, cash):
    """The account-level view the judgement legs need on top of the per-symbol ctx.

    Why the carriers need this at all: the sizing/T chains were ported from Go code that runs
    inside the engine, where the account book and the market state are one struct. A carrier
    round only has a per-symbol context, so feeding it that context directly makes every
    account-level gate abstain -- which is exactly how "the leg is wired" and "the leg always
    says no" become indistinguishable on screen.

    Deliberately ABSENT here (and the chains decline on them, naming the step):
      * market dims (emotion phase, breadth, index change) -- this box has no market feed;
        they are not invented, they are missing, and the sizing chain's blind-spot cap is the
        designed consequence (same stance as the sandbox's _sizing_view);
      * sector/cluster buckets -- no sector list on the box, so the concentration caps do not
        participate rather than guessing a bucket.
    The basis for a position's value is its cost price, except for the one symbol we hold a
    live tick for. Understating room is allowed; overstating it is the defect the Go side
    pinned. English: cost as the declared basis, live tick only where we actually have one.
    """
    out = dict(ctx or {})
    live = []
    holdings = 0.0
    for symbol, row in (positions or {}).items():
        qty = float((row or {}).get("qty") or 0.0)
        price = (row or {}).get("cost")
        if symbol == out.get("symbol"):
            price = out.get("last_price") or price
        price = float(price or 0.0)
        holdings += qty * price
        live.append({"qty": qty, "price": price})
    out["positions_live"] = live
    out["holdings_value"] = holdings
    avail = cash if cash is not None else out.get("available_cash")
    if avail is not None:
        out["available_cash"] = float(avail)
        out["total_asset"] = holdings + float(avail)
        out["equity"] = out["total_asset"]
    return out


def _ascii_compact(text, limit=48):
    """Keep one judgement field ASCII and short enough to ride inside sizing_note.

    A non-ASCII value is DROPPED, not transcoded: the artifact is pinned pure ASCII by gate g1
    (the client decodes source as GBK), so a non-ASCII string here can only come from a runtime
    value nobody sanitised -- and turning it into '?' (the GBK behaviour this repo has been bitten
    by) would put a plausible-looking corruption into the reconciliation ledger. Dropping it costs
    the explanation only, never the measurement.
    """
    text = str(text or "")[:limit]
    if not text.isascii():
        return ""
    return text.replace(" ", "_")


def t_leg_judgement(params, view):
    """Ask the ported T judgement leg what it would have said about this context.

    One key out (`t_leg`, a compact ASCII string) rather than five: the shadow row carries the
    explanation in a single 200-byte column, and the T answers are explanation, not measurement.
    Absent leg => {} (the row is journalled without it); a raising leg => t_leg_error=..., so
    "the leg is not wired here" and "the leg exists but is broken" stay two different readings.
    """
    fn = _PORTED_LEGS.get("t_readout")
    if not callable(fn):
        return {}
    try:
        raw = fn(params, view) or {}
    except Exception as exc:  # noqa: BLE001 -- a broken judgement leg must not cost the round
        return {"t_leg": "t_leg_error=%s" % _ascii_compact(exc.__class__.__name__, 24)}
    parts = []
    for key in ("t_open_allowed", "t_dir_buy", "t_dir_sell"):
        if key in raw:
            parts.append("%s=%s" % (key[2:], "1" if raw.get(key) else "0"))
    for key in ("t_block_reason", "t_dir_reason"):
        text = _ascii_compact(raw.get(key))
        if text:
            parts.append("%s=%s" % (key[2:], text))
    return {"t_leg": " ".join(parts)} if parts else {}


def sizing_judgement(params, ctx):
    """Ask the ported sizing leg what it would have said about this context.

    Why the lookup goes through _PORTED_LEGS instead of an import or a namespace
    probe: the shipped artifact does not have modules -- scripts/build_local_executor.py
    INLINES the bodies and bakes the declared judgement legs into that one registry.
    An `import rules_sizing` would depend on where the file happens to sit (the exact
    shape this executor already rejected for the rule modules: "a runtime import would
    silently shrink the rule set while every gate stayed green"), and globals()/vars()
    is namespace introspection, which gate g2 forbids in a carrier.

    What it must never do is invent a number: when the leg is not wired (the repo copy, or a
    carrier built without rules_sizing inlined -- AGENTS lists "the judgement legs have no
    call site in either carrier" as a NOT DONE item), it returns {} and the row is journaled
    with NULL judgement columns. 0.0 there would be read as "sizing said zero position",
    turning a gap into a measurement.

    A judgement leg that raises is recorded as such (judgement_error) rather than swallowed:
    "the leg exists but is broken" and "the leg is absent" lead to different repairs.
    """
    fn = _PORTED_LEGS.get("sizing_readout")
    if not callable(fn):
        return {}
    try:
        raw = fn(params, ctx) or {}
    except Exception as exc:  # noqa: BLE001 -- a broken judgement leg must not cost the round
        return {"judgement_error": repr(exc)[:80]}
    out = {}
    for key in _SHADOW_JUDGEMENT_TYPED + _SHADOW_JUDGEMENT_NOTE:
        if key not in raw:
            continue
        value = raw.get(key)
        if value is None:
            continue  # absent stays absent; the journal column is NULL, never 0
        out[key] = value
    return out




# ---------------------------------------------------------------------------
# ==== PORTED RULES BEGIN ====
# The ported rule modules (rules_form / rules_ladder / rules_factor / rules_t /
# rules_sizing) are INLINED here by scripts/build_local_executor.py, in both
# carriers. One mechanism on purpose:
#   * the QMT built-in strategy is a single file and cannot import anything;
#   * the published local-executor artifact is also a single file, and a runtime
#     "import rules_t" would then depend on where the file happens to sit --
#     a missing module would silently shrink the rule set while every gate stayed
#     green. That is the "the knob says 5 strategies, the box runs 4" shape.
# In the repository copy this block is empty (the modules are not written yet);
# the builder fails the build when params names a module that is not on disk.
_PORTED_RULES = {}
_PORTED_INLINE = {}
# Judgement legs: named callables a ported module exposes that are NOT signal
# producers (they answer "how big / allowed at all", they never emit a kind).
# Baked by the builder the same way _PORTED_INLINE is -- an explicit registry on
# purpose: the alternative is the artifact poking at its own namespace
# (globals()/vars()), which gate g2 forbids because a carrier that can introspect
# its own environment can also grow a side channel nobody reviewed. In the
# repository copy this dict is empty, so sizing_judgement answers "{}" -- the
# honest "the leg is not wired here", never a invented number.
_PORTED_LEGS = {}
# Which legs each inlined module declared (module -> names). Baked by the builder from
# each module's own JUDGEMENT_LEGS list; the load gate refuses to publish while any
# declared leg is not bound to a callable in this very file.
_PORTED_LEGS_DECLARED = {}
# Knob ledger: module -> the params keys that module declares it reads.
# Baked by the builder from each module's own *_PARAM_KEYS list; the load gate
# refuses to publish while any declared knob is missing from PARAMS, and
# --selftest prints the same count so a box can see it without rebuilding.
_PORTED_KNOBS = {}
# ==== PORTED RULES END ====

# STATE LAYER: the local sqlite journal ("what did we already send today").
# ---------------------------------------------------------------------------

class LocalState(object):
    """Local journal of today's orders and of every broker operation.

    This is half of the idempotency double insurance: the other half is
    the broker's own same-day order table. Neither alone is trusted --
    the journal can be lost (disk, reinstall) and the broker table can be
    unreadable (client down), and in both cases we must not re-send.
    """

    def __init__(self, path):
        self.path = path
        self._ensure_schema()

    def _connect(self):
        directory = os.path.dirname(self.path)
        if directory and not os.path.isdir(directory):
            os.makedirs(directory)
        conn = sqlite3.connect(self.path)
        # Journal mode: TRUNCATE keeps the rollback journal but zeroes it
        # instead of deleting the file on every commit.
        #
        # Why this matters here: the journal lives on the operator's box,
        # and a rollback journal that has to be DELETED on each commit
        # fails outright when the file cannot be unlinked (locked by a
        # scanner, a read-only mount, a sandboxed process). A journal
        # that cannot be written means the idempotency half of the
        # insurance is silently gone -- and a silently missing idempotency
        # journal is how the same order gets sent twice. TRUNCATE keeps
        # full transactional rollback and only needs write access to a
        # file that already exists.
        #
        # The mode is a pragma, not a literal threshold: it is not a
        # trading parameter and does not belong in PARAMS.
        try:
            conn.execute("PRAGMA journal_mode=TRUNCATE")
        except sqlite3.Error:
            # A journal mode the build refuses is not a reason to lose
            # the journal: fall back to the default and carry on.
            pass
        return conn

    def _ensure_schema(self):
        """Create the journal tables if they are not there yet.

        Both tables are created on every open: CREATE TABLE IF NOT EXISTS
        is cheap, and a journal whose schema does not match the code
        would be worse than a fresh one.
        """
        conn = self._connect()
        try:
            conn.execute(
                "CREATE TABLE IF NOT EXISTS sent_orders ("
                "day TEXT NOT NULL, short_code TEXT NOT NULL, symbol TEXT NOT NULL,"
                " kind TEXT NOT NULL, side TEXT NOT NULL, qty INTEGER NOT NULL,"
                " price REAL NOT NULL, remark TEXT NOT NULL, order_id TEXT NOT NULL,"
                " status TEXT NOT NULL, ts REAL NOT NULL,"
                " PRIMARY KEY (day, short_code))")
            conn.execute(
                "CREATE TABLE IF NOT EXISTS ops_log ("
                "ts REAL NOT NULL, kind TEXT NOT NULL)")
            # CANCEL-LEG: cancel trail ("this id was already cancelled today"). The DDL
            # lives HERE only -- two places holding DDL means two schema evolutions.
            conn.execute(
                "CREATE TABLE IF NOT EXISTS cancelled_orders ("
                "day TEXT NOT NULL, order_id TEXT NOT NULL, ts REAL NOT NULL,"
                " PRIMARY KEY (day, order_id))")
            # SHADOW-LEG (SCARRIER-SHADOW, 2026-11-05): the day-keyed journal of every
            # shadow-mode decision, i.e. the NUMERATOR of the 5-trading-day comparison
            # window that docs/IMPL_QMT_INTERNAL_LOOP_20261103.md demands before a ported
            # rule may touch money.
            #
            # Why it has to be a table and not a log line: a log line is not uploadable,
            # not queryable and not dedupable, so nothing on the brain side could ever
            # answer "how close is this carrier's judgement to the engine's" -- the window
            # was unmeasurable and the owner's arm button had no data behind it.
            #
            # Key shape, and why it is not (day, symbol):
            #   (day, short_code) is the SAME key the money path uses for idempotency, so
            #   one intent is one row per day here too. If it were (day, symbol) a second
            #   rule firing on the same name would erase the first one's evidence, and the
            #   per-kind day counts (what the window counts) would come out short.
            #
            # NULL vs 0: amount/judgement are nullable on purpose. "The carrier could not
            # compute the sizing leg" (the judgement legs rules_sizing/rules_t are not
            # wired into the carriers yet -- AGENTS "not done" item) must never be stored
            # as 0.0, because 0 on the comparison table reads as "sizing said zero
            # position", which is a measurement, not a gap.
            conn.execute(
                "CREATE TABLE IF NOT EXISTS shadow_decisions ("
                "day TEXT NOT NULL, short_code TEXT NOT NULL, symbol TEXT NOT NULL,"
                " kind TEXT NOT NULL, side TEXT NOT NULL, qty INTEGER NOT NULL DEFAULT 0,"
                " price REAL NOT NULL DEFAULT 0, amount REAL,"
                " mode TEXT NOT NULL DEFAULT 'shadow', judgement TEXT NOT NULL DEFAULT '',"
                " first_ts REAL NOT NULL, last_ts REAL NOT NULL,"
                " PRIMARY KEY (day, short_code))")
            # CARRIER-PARITY-1105 SIGNAL-GONE: when was each signal last
            # COMPUTED (not sent). The Go side reads this from today's decision
            # table and refuses to cancel anything when the whole chain looks
            # idle. A process restart must not reset the liveness evidence, so
            # it is a table rather than an in-memory dict.
            conn.execute(
                "CREATE TABLE IF NOT EXISTS signal_seen ("
                "day TEXT NOT NULL, short_code TEXT NOT NULL, last_ts REAL NOT NULL,"
                " PRIMARY KEY (day, short_code))")
            # CARRIER-PARITY-1105 BUY-REPRICE: per-code daily cancel budget.
            # The Go side counts these from the orders ledger so a restart
            # cannot hand out a fresh pair of reprices; same reason here.
            conn.execute(
                "CREATE TABLE IF NOT EXISTS reprice_counts ("
                "day TEXT NOT NULL, code TEXT NOT NULL, n INTEGER NOT NULL,"
                " PRIMARY KEY (day, code))")
            conn.commit()
        finally:
            conn.close()

    def record_order(self, day, signal, remark, order_id, status="sent"):
        """Remember that we sent this short code today."""
        conn = self._connect()
        try:
            conn.execute(
                "INSERT OR REPLACE INTO sent_orders"
                " (day, short_code, symbol, kind, side, qty, price, remark,"
                "  order_id, status, ts) VALUES (?,?,?,?,?,?,?,?,?,?,?)",
                (day, signal["short_code"], signal["symbol"], signal["kind"],
                 signal["side"], int(signal["qty"]), float(signal["price"]),
                 remark, str(order_id), status, time.time()))
            conn.commit()
        finally:
            conn.close()

    def record_signal_seen(self, day, short_code, ts):
        """Mark that the decision chain still computes this signal today.

        A signal that was merely COMPUTED counts as alive; whether it was
        armed, sent or skipped is a different question. Mirrors the Go side's
        decision-table liveness, where "no row today" means idle, not gone.
        """
        conn = self._connect()
        try:
            conn.execute(
                "INSERT OR REPLACE INTO signal_seen (day, short_code, last_ts)"
                " VALUES (?,?,?)", (day, short_code, float(ts)))
            conn.commit()
        finally:
            conn.close()

    def signal_last_seen(self, day, short_code):
        """Last computation timestamp for one code, or None when unknown."""
        conn = self._connect()
        try:
            rows = conn.execute(
                "SELECT last_ts FROM signal_seen WHERE day = ? AND short_code = ?",
                (day, short_code)).fetchall()
        finally:
            conn.close()
        return float(rows[0][0]) if rows else None

    def sent_side(self, day, short_code):
        """Side this short code was actually SENT with today ('' = unknown)."""
        conn = self._connect()
        try:
            row = conn.execute(
                "SELECT side FROM sent_orders WHERE day = ? AND short_code = ?",
                (day, short_code)).fetchone()
        finally:
            conn.close()
        return str(row[0] or "") if row else ""

    def freshest_signal(self, day):
        """Newest computation timestamp today (None when the chain never ran)."""
        conn = self._connect()
        try:
            row = conn.execute(
                "SELECT MAX(last_ts) FROM signal_seen WHERE day = ?", (day,)).fetchone()
        finally:
            conn.close()
        return float(row[0]) if row and row[0] is not None else None

    def reprice_count(self, day, code):
        """How many times this code was cancelled for a VWAP reprice today."""
        conn = self._connect()
        try:
            row = conn.execute(
                "SELECT n FROM reprice_counts WHERE day = ? AND code = ?",
                (day, code)).fetchone()
        finally:
            conn.close()
        return int(row[0]) if row else 0

    def record_reprice(self, day, code):
        """Count one REAL reprice cancel (only called after the broker said ok)."""
        conn = self._connect()
        try:
            row = conn.execute(
                "SELECT n FROM reprice_counts WHERE day = ? AND code = ?",
                (day, code)).fetchone()
            count = int(row[0]) if row else 0
            conn.execute(
                "INSERT OR REPLACE INTO reprice_counts (day, code, n) VALUES (?,?,?)",
                (day, code, count + 1))
            conn.commit()
        finally:
            conn.close()

    def short_codes(self, day):
        """Short codes already sent today (from the local journal)."""
        conn = self._connect()
        try:
            rows = conn.execute(
                "SELECT short_code FROM sent_orders WHERE day = ?", (day,)).fetchall()
        finally:
            conn.close()
        return set(row[0] for row in rows)

    def orders(self, day):
        """Rows sent today (short code, order id, status, side, qty, price)."""
        conn = self._connect()
        try:
            rows = conn.execute(
                "SELECT short_code, order_id, status, side, symbol, qty, price"
                " FROM sent_orders WHERE day = ? ORDER BY ts", (day,)).fetchall()
        finally:
            conn.close()
        return [{"short_code": r[0], "order_id": r[1], "status": r[2],
                 "side": r[3], "symbol": r[4], "qty": r[5], "price": r[6]}
                for r in rows]

    def record_op(self, kind):
        """Append one broker operation (place or cancel) to the ops log."""
        conn = self._connect()
        try:
            conn.execute("INSERT INTO ops_log (ts, kind) VALUES (?,?)",
                         (time.time(), kind))
            conn.commit()
        finally:
            conn.close()

    def mark_cancelled(self, day, order_id):
        """Remember that this order id has already been cancelled once today.

        Why its own table instead of a status column on sent_orders: a cancel
        belongs to an ORDER ID while sent_orders is keyed by (day, short_code)
        -- one intent can carry several ids. Without it, every round after a
        restart re-cancels the same id: exactly the "frequent instant cancel"
        pattern the exchange watches (5.3 gates new work, this gates repeats).
        """
        conn = self._connect()
        try:
            conn.execute("INSERT OR REPLACE INTO cancelled_orders (day, order_id, ts)"
                         " VALUES (?,?,?)", (day, str(order_id), time.time()))
            conn.commit()
        finally:
            conn.close()

    def cancelled_ids(self, day):
        """Order ids already cancelled today (read-only)."""
        conn = self._connect()
        try:
            rows = conn.execute(
                "SELECT order_id FROM cancelled_orders WHERE day = ?", (day,)).fetchall()
        finally:
            conn.close()
        return set(str(r[0]) for r in rows)

    def ops_since(self, since_ts):
        """Number of broker operations recorded at or after the given timestamp."""
        conn = self._connect()
        try:
            row = conn.execute(
                "SELECT COUNT(*) FROM ops_log WHERE ts >= ?", (float(since_ts),)).fetchone()
        finally:
            conn.close()
        return int(row[0]) if row else 0

    # ---------------- SHADOW-LEG (the 5-day comparison numerator) ----------------

    def record_shadow(self, day, signal, judgement=None, mode="shadow"):
        """Journal one shadow-mode decision: computed, counted, never sent to the counter.

        Why the conflict clause keeps first_ts and refreshes the rest:
          * first_ts is when this intent FIRST fired that day -- the row's identity in the
            window, so a later round must not move it (that would make "how many days did
            this rule run" drift with every round);
          * qty/price/amount/judgement/last_ts ARE refreshed: the same short code recomputed
            at 14:30 carries a better judgement than the 09:31 one, and the comparison is
            about the rule's verdict, not about how many times the round woke up.
        A plain INSERT OR REPLACE would have reset first_ts on every round, which silently
        shortens the day count; a plain INSERT OR IGNORE would freeze the FIRST judgement of
        the day, which silently mis-states the comparison. Both were the wrong shape.

        judgement: a dict of what the sizing/T legs would have said (see sizing_judgement
        below). Stored as compact ASCII JSON -- the wire side maps a known subset into typed
        columns, so the journal can gain fields without a schema evolution here.
        """
        blob = ""
        if judgement:
            try:
                blob = json.dumps(judgement, sort_keys=True, ensure_ascii=True, default=str)
            except (TypeError, ValueError):
                # An unserialisable judgement must not cost us the DECISION row: keep the
                # row, drop the explanation, and say so in the blob itself.
                blob = '{"judgement_error":"unserialisable"}'
        conn = self._connect()
        try:
            conn.execute(
                "INSERT INTO shadow_decisions"
                " (day, short_code, symbol, kind, side, qty, price, amount, mode,"
                "  judgement, first_ts, last_ts) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)"
                " ON CONFLICT(day, short_code) DO UPDATE SET"
                "  symbol=excluded.symbol, kind=excluded.kind, side=excluded.side,"
                "  qty=excluded.qty, price=excluded.price, amount=excluded.amount,"
                "  mode=excluded.mode, judgement=excluded.judgement,"
                "  last_ts=excluded.last_ts",
                (day, signal["short_code"], signal["symbol"], signal["kind"], signal["side"],
                 int(signal.get("qty") or 0), float(signal.get("price") or 0.0),
                 None if signal.get("amount") is None else float(signal["amount"]),
                 mode, blob, time.time(), time.time()))
            conn.commit()
        finally:
            conn.close()

    def shadow_rows(self, day=None):
        """Journaled shadow decisions (newest day first; day=None returns every day).

        The uplink reads today's rows through here; --shadow-report reads all of them.
        Returns [] for a day with no rows -- and the CALLER must not read that as "the box
        was silent", which is why shadow_days() exists as the separate "which days reported
        at all" ledger (missing != empty, one row of data, two questions).
        """
        conn = self._connect()
        try:
            if day:
                rows = conn.execute(
                    "SELECT day, short_code, symbol, kind, side, qty, price, amount, mode,"
                    " judgement, first_ts, last_ts FROM shadow_decisions"
                    " WHERE day = ? ORDER BY first_ts, short_code", (day,)).fetchall()
            else:
                rows = conn.execute(
                    "SELECT day, short_code, symbol, kind, side, qty, price, amount, mode,"
                    " judgement, first_ts, last_ts FROM shadow_decisions"
                    " ORDER BY day DESC, first_ts, short_code").fetchall()
        finally:
            conn.close()
        out = []
        for r in rows:
            out.append({"day": r[0], "short_code": r[1], "symbol": r[2], "kind": r[3],
                        "side": r[4], "qty": int(r[5] or 0), "price": float(r[6] or 0.0),
                        "amount": None if r[7] is None else float(r[7]), "mode": r[8],
                        "judgement": r[9], "first_ts": float(r[10] or 0.0),
                        "last_ts": float(r[11] or 0.0)})
        return out

    def shadow_days(self):
        """Days that produced at least one shadow decision, with the row count per day.

        This is the ledger that separates "this rule fired zero times today" from "the box
        never reported today": the first shows up here with the OTHER kinds' rows counted,
        the second does not show up at all. Folding them is what makes a 5-day window
        fill itself with silent days.
        """
        conn = self._connect()
        try:
            rows = conn.execute(
                "SELECT day, COUNT(*) FROM shadow_decisions GROUP BY day ORDER BY day DESC"
            ).fetchall()
        finally:
            conn.close()
        return [(str(r[0]), int(r[1])) for r in rows]


# ---------------------------------------------------------------------------
# EXECUTION LAYER: order placement through xtquant.xttrader.
# ---------------------------------------------------------------------------

class BrokerUnavailable(Exception):
    """The broker channel cannot be used right now."""


class DisabledBroker(object):
    """The broker face used when the xt trading channel is NOT permitted -- which is the default.

    Why the default refuses to trade (2026-11-04, before anyone runs this on a real account):
      * this file's execution layer places orders through `xtquant.xttrader` -- that is the
        INDEPENDENT TRADING channel (miniqmt). The broker closed it in September 2026 and
        answered us in writing: "independent trading belongs to miniqmt, closed since September";
      * 2026-10-29's postmortem is the physical reason to keep it off rather than "try once":
        every `connect()` while the client is in queued state takes a writer slot in the
        client's shared memory, slots filled up, and the QMT client crashed every 3-6 minutes
        across 713 consecutive failures. A loop that "just checks whether it can connect"
        is therefore not a read-only probe -- it is an attack on our own trading terminal;
      * after 2026-11-05 the only legal automated order path we are allowed to build is the
        QMT BUILT-IN strategy (this repo's qmt_internal_strategy.py, placing through
        passorder inside the sandbox). The local process computes and delivers readings;
        it does not place.

    So every face of this object refuses, and it refuses with a reason that can be grepped.
    Refusing is also what keeps `--once` safe to run on a box with a funded account: the
    round fail-closes at "the broker order table is unreadable" and never reaches an order.
    """

    reason = "xt_channel_disabled"

    def connect(self):
        return False, self.reason

    def is_connected(self):
        return False

    def status(self):
        return "disabled"

    def orders_today(self):
        raise BrokerUnavailable(self.reason)

    def positions_today(self):
        raise BrokerUnavailable(self.reason)

    def asset(self):
        raise BrokerUnavailable(self.reason)

    def place_order(self, signal, remark):
        # Returns the refusal instead of raising: callers treat (ok=False, "", reason)
        # as "nothing was sent", which is exactly what happened.
        return False, "", self.reason

    def cancel_order(self, order_id):
        return False, self.reason


def build_broker(params, account):
    """Choose the broker face from the parameter table -- the closed channel is OFF by default.

    `xt_channel_enable` is a pointer-style opt-in: the key being absent means the safe
    behaviour (no trading channel at all). That is deliberate: a fresh box pulled out of the
    friend package must not place orders just because nobody edited a file.
    """
    if params.get("xt_channel_enable"):
        return XtBroker(account)
    return DisabledBroker()


def counter_status_vocab():
    """Counter status vocabulary + terminal set: IMPORTED, never copied here.

    Sources of truth:
      - handler.XT_STATUS_CODES -- counter m_nOrderStatus (48..57) to the ledger
        literals, the same code space the bridge uses;
      - store.TERMINAL_STATUSES -- the terminal set the close gate consumes.

    Why copying is forbidden here: a hand-written SUBSET of the status table
    fails silently in both directions -- a missing code read as non-terminal
    means re-cancelling forever, one read as terminal means an open leg is
    booked as settled and its quota released early. When the vocabulary cannot
    be imported we return ({}, ()) and the caller must treat that as UNKNOWN
    (do nothing), never as "nothing is terminal" or "everything is".

    English: the counter status vocabulary and terminal-status set, imported from
    their single sources; unavailable means "unknown", never a guessed subset.
    """
    try:
        from handler import XT_STATUS_CODES  # noqa: PLC0415
        from store import TERMINAL_STATUSES  # noqa: PLC0415
    except Exception as exc:  # noqa: BLE001
        LOG.warning("[status] counter status vocabulary unavailable: %s", exc)
        return {}, ()
    return XT_STATUS_CODES, TERMINAL_STATUSES


def validate_place_signal(signal):
    """Exact side + integer qty + finite price/notional guard (WQ1 / 490).

    The local executor is its own real order boundary (``order_stock``), separate
    from the QMT strategy's ``passorder`` and the REST gateway. It must refuse
    unknown sides, bool/float-truncated quantities, non-finite prices and
    under-reported amounts before touching the broker.
    """
    if not isinstance(signal, dict):
        return False, "order_payload_invalid"
    side = signal.get("side")
    if side not in ("buy", "sell"):
        return False, "order_side_invalid"
    qty = signal.get("qty")
    if isinstance(qty, bool) or not isinstance(qty, int) or qty <= 0:
        return False, "order_qty_invalid"
    price = signal.get("price")
    if isinstance(price, bool) or not isinstance(price, (int, float)):
        return False, "order_price_invalid"
    price = float(price)
    if not math.isfinite(price) or price <= 0.0:
        return False, "order_price_invalid"
    amount = signal.get("amount")
    if amount is not None:
        if isinstance(amount, bool) or not isinstance(amount, (int, float)):
            return False, "order_amount_invalid"
        amount = float(amount)
        notional = price * float(qty)
        # amount may be the approved budget (>= actual notional) but must never
        # under-report the notional the broker will actually receive.
        if (not math.isfinite(amount) or amount <= 0.0
                or amount + 0.02 < notional * 0.99):
            return False, "order_amount_invalid"
    return True, "ok"


def normalize_order_status(raw, codes, terminals):
    """One raw order status -> (ledger literal | unknown(...), terminal flag).

    The flag is THREE-VALUED: True / False / None = unknown. None is the key
    output of this helper -- unavailable vocabulary, an unmapped code or a
    non-numeric value must travel outward unchanged so the caller declines to
    act. Folding unknown into False re-cancels forever; into True books a live
    order as settled and releases its quota early.
    """
    if not codes:
        return "unknown(vocabulary_unavailable)", None
    text = str(raw).strip() if raw is not None else ""
    if not text:
        return "unknown(missing)", None
    try:
        literal = codes.get(int(text))
    except (TypeError, ValueError):
        # not numeric: this gateway build may already hand us the literal
        literal = text
    if literal is None:
        return "unknown(%s)" % text, None
    return literal, (literal in terminals) if terminals else None


class XtBroker(object):
    """Order placement through the local xtquant trading channel.

    The broker is the only place that knows what really happened, so this
    wrapper is deliberately thin: it maps our signal dict onto the SDK and
    maps the SDK's answers back. Every failure is reported as text.
    """

    def __init__(self, account, path="", session_id=1):
        self.account = account
        self.path = path
        self.session_id = session_id
        self._trader = None
        self._acc = None
        self._error = ""

    def _load(self):
        try:
            from xtquant.xttrader import XtQuantTrader  # noqa: PLC0415
            from xtquant.xttype import StockAccount  # noqa: PLC0415
        except Exception as exc:  # noqa: BLE001
            self._error = "xtquant.xttrader unavailable: %s" % (exc,)
            raise BrokerUnavailable(self._error)
        return XtQuantTrader, StockAccount

    def connect(self):
        """Open the trading session; returns (ok, reason)."""
        try:
            trader_cls, account_cls = self._load()
        except BrokerUnavailable as exc:
            return False, str(exc)
        try:
            trader = trader_cls(self.path, self.session_id)
            if trader.start() is not None:
                raise RuntimeError("XtQuantTrader.start() failed")
            if trader.connect() != 0:
                raise RuntimeError("XtQuantTrader.connect() failed")
            account = account_cls(self.account)
            asset = trader.query_stock_asset(account)
            if asset is None:
                raise RuntimeError("query_stock_asset() returned None")
        except Exception as exc:  # noqa: BLE001
            self._error = "broker connect failed: %s" % (exc,)
            LOG.warning("[broker] %s", self._error)
            return False, self._error
        self._trader = trader
        self._acc = account
        return True, "ok"

    def is_connected(self):
        return self._trader is not None

    def status(self):
        """'up' or 'down' -- the readable degradation readout."""
        return "up" if self.is_connected() else "down"

    def place_order(self, signal, remark):
        """Place one order. Returns (ok, order_id, reason).

        The remark goes into the SDK's order_remark field: it is the field
        the broker hands back on every same-day order query, and therefore
        the field we rebuild our idempotency state from.
        """
        if not self.is_connected():
            return False, "", "broker_not_connected"
        _vok, _vwhy = validate_place_signal(signal)
        if not _vok:
            return False, "", _vwhy
        try:
            from xtquant import xtconstant  # noqa: PLC0415
        except Exception as exc:  # noqa: BLE001
            return False, "", "xtconstant unavailable: %s" % (exc,)
        try:
            if signal["side"] == "buy":
                order_type = int(getattr(xtconstant, "STOCK_BUY", 23))
            else:
                order_type = int(getattr(xtconstant, "STOCK_SELL", 24))
            price_type = int(getattr(xtconstant, "FIX_PRICE", 11))
        except Exception as exc:  # noqa: BLE001
            return False, "", "order constants unavailable: %s" % (exc,)
        try:
            seq = self._trader.order_stock(
                self._acc, signal["symbol"], order_type, int(signal["qty"]),
                price_type, float(signal["price"]), "local_executor", remark)
        except Exception as exc:  # noqa: BLE001
            return False, "", "order_stock failed: %s" % (exc,)
        if not isinstance(seq, int) or seq <= 0:
            return False, "", "order rejected by broker (seq=%s)" % (seq,)
        return True, str(seq), "ok"

    def cancel_order(self, order_id):
        """Cancel one order by exchange order id. Returns (ok, reason)."""
        if not self.is_connected():
            return False, "broker_not_connected"
        try:
            numeric = int(order_id)
        except (TypeError, ValueError):
            return False, "invalid order id: %s" % (order_id,)
        try:
            self._trader.cancel_order_stock(self._acc, numeric)
        except Exception as exc:  # noqa: BLE001
            return False, "cancel failed: %s" % (exc,)
        return True, "ok"

    def trades_by_order(self):
        """Today's fills grouped by order id, straight from the counter trade table.

        PARTIAL-FILL-1106 (plan 5.2): the order table's traded_volume is only
        a counter-maintained copy. The trade table is the truth for how much of
        a resting order actually filled, which decides how much may be cancelled
        and how much of the same-key replay is still available. An unreadable
        table yields an EMPTY mapping (caller falls back to the copy and says so),
        never a guessed number and never a raised exception that stops the round.
        """
        if not self.is_connected():
            return {}
        try:
            raw = self._trader.query_stock_trades(self._acc)
        except Exception as exc:  # noqa: BLE001
            # Fall back to the order-table copy when the trade table is unavailable;
            # the caller must label this as a degraded source (never silent).
            LOG.warning("[broker] query_stock_trades unavailable, using order-table copy: %s", exc)
            return {}
        if raw is None:
            return {}
        out = {}
        for item in raw:
            oid = str(getattr(item, "order_id", "") or "")
            if not oid:
                continue
            qty = getattr(item, "traded_volume", 0) or 0
            try:
                out[oid] = out.get(oid, 0.0) + float(qty)
            except (TypeError, ValueError):
                continue
        return out

    def orders_today(self):
        """The broker's own same-day order table.

        Returns a list of normalised rows. Raises BrokerUnavailable when the
        table cannot be read -- the caller MUST then place nothing this
        round (fail closed: an unreadable table means we cannot prove that
        we have not already sent the same intent).
        """
        if not self.is_connected():
            raise BrokerUnavailable("broker_not_connected")
        try:
            raw = self._trader.query_stock_orders(self._acc)
        except Exception as exc:  # noqa: BLE001
            # Every failure mode here is the SAME failure mode for the
            # caller: the order table is unreadable, so the caller must
            # place nothing this round. They are not distinguished on
            # purpose -- the caller has one response to "unknown".
            raise BrokerUnavailable("query_stock_orders failed: %s" % (exc,))
        if raw is None:
            raise BrokerUnavailable("query_stock_orders returned None")
        rows = []
        codes, terminals = counter_status_vocab()
        fills = self.trades_by_order()
        for item in raw:
            remark = getattr(item, "order_remark", "") or getattr(item, "remark", "") or ""
            status, terminal = normalize_order_status(
                getattr(item, "order_status", None), codes, terminals)
            order_id = str(getattr(item, "order_id", "") or "")
            # PARTIAL-FILL-1106: prefer the counter TRADE table. A row with no
            # fill records falls back to the order table's own copy, and the
            # source is named on the row so a degraded readout is never silent.
            from_trades = order_id in fills
            rows.append({
                "order_id": order_id,
                "symbol": str(getattr(item, "stock_code", "") or ""),
                "remark": remark,
                "status": status,
                # CANCEL-LEG three-state flag: True = terminal (leave it),
                # False = live (cancellable), None = UNKNOWN (do not touch).
                "terminal": terminal,
                "qty": getattr(item, "order_volume", 0) or 0,
                "price": getattr(item, "price", 0) or 0,
                # Filled quantity: a partial leg cancels its REMAINDER only.
                "traded": fills.get(order_id, getattr(item, "traded_volume", 0) or 0),
                "traded_source": "trade_table" if from_trades else "order_table_copy",
                # Placement time (epoch seconds): the stale-cancel baseline.
                "order_time": getattr(item, "order_time", None),
            })
        return rows

    def available_cash(self):
        """Cash available for buying (None when the broker cannot say)."""
        if not self.is_connected():
            return None
        try:
            asset = self._trader.query_stock_asset(self._acc)
        except Exception as exc:  # noqa: BLE001
            LOG.warning("[broker] query_stock_asset failed: %s", exc)
            return None
        if asset is None:
            return None
        if isinstance(asset, dict):
            cash = asset.get("cash", 0)
            frozen = asset.get("frozen_cash", 0)
        else:
            cash = getattr(asset, "cash", 0)
            frozen = getattr(asset, "frozen_cash", 0)
        try:
            return float(cash) - float(frozen)
        except (TypeError, ValueError):
            return None

    def positions(self):
        """Current positions as {symbol: {qty, cost}} ({} when unknown)."""
        if not self.is_connected():
            return {}
        try:
            raw = self._trader.query_stock_positions(self._acc)
        except Exception as exc:  # noqa: BLE001
            LOG.warning("[broker] query_stock_positions failed: %s", exc)
            return {}
        out = {}
        for item in raw or []:
            symbol = str(getattr(item, "stock_code", "") or "")
            if not symbol:
                continue
            try:
                qty = float(getattr(item, "volume", 0) or 0)
                cost = float(getattr(item, "open_price", 0) or 0)
            except (TypeError, ValueError):
                continue
            # section HIGH-CHURN-FIX 13.1.3 (owner 2026-12-03): sellable qty after T+1 lock.
            # Missing key stays None, NEVER 0 -- 0 is the counter truth "all locked today";
            # writing 0 for "unread" would stall the stop-loss leg forever. Same as _positions.
            can_use = getattr(item, "can_use_volume", None)
            out[symbol] = {"qty": qty, "cost": cost, "can_use": can_use}
        return out


# ---------------------------------------------------------------------------
# EXECUTION LAYER: the round loop.
# ---------------------------------------------------------------------------

class Executor(object):
    """One trading round: read the market, decide, then send (or not send).

    The order of the checks is the point of this class:
      1. broker order table readable? NO -> send nothing (fail closed);
      2. idempotency: short code already sent today? -> skip;
      3. trading day / forbidden windows / frequency gate / money caps;
      4. only then place the order and write it into the local journal.
    """

    def __init__(self, params, data, broker, state, clock=None):
        self.params = params
        # Rule failures are counted, never folded into "no signal today".
        self.errors = []
        self.data = data
        self.broker = broker
        self.state = state
        self.clock = clock or now_cn
        # Register whatever the artifact inlined (or whatever the box can import)
        # once, at construction, so a missing module is reported by the FIRST
        # round instead of being discovered by a human comparing signal counts.
        self.ported_loaded, self.ported_failures = load_ported_modules(params)

    def context_for(self, symbol, moment, broker_rows, positions, cash, closed_days):
        """Assemble the flat context the rule layer consumes."""
        tick = {}
        try:
            raw = self.data.get_full_tick([symbol])
            tick = normalize_tick(symbol, raw.get(symbol) if isinstance(raw, dict) else None)
        except DataUnavailable as exc:
            LOG.warning("[data] tick unavailable for %s: %s", symbol, exc)
        ref = tick.get("prev_close")
        volume_ratio = None
        try:
            avg = self.data.moving_average(symbol, self.params["ma_window"],
                                           self.params["ma_period"])
            if avg:
                volume_ratio = self._volume_ratio(symbol, tick)
                if ref is None:
                    ref = avg
        except DataUnavailable:
            avg = None
        position = positions.get(symbol) or {}
        day = day_key(moment)
        return {
            "symbol": symbol,
            "day": day,
            "weekday": moment.weekday(),
            "closed_days": closed_days,
            "hhmm": hhmm_now(moment),
            "trading_day": rule_is_trading_day(self.params, {
                "weekday": moment.weekday(),
                "day": day,
                "closed_days": closed_days,
            }),
            "last_price": tick.get("last_price"),
            "prev_close": tick.get("prev_close"),
            # CARRIER-PARITY-1105: the Go reprice leg reads a real VWAP from the
            # quote snapshot. Here the only local source is the same tick's
            # cumulative amount/volume; a missing or unusable pair stays None
            # so "no reference price" can never be read as "price is fine".
            "vwap": self._vwap_of(tick),
            "volume": tick.get("volume"),
            "ask1": tick.get("ask1"),
            "bid1": tick.get("bid1"),
            "ref_price": ref,
            "volume_ratio": volume_ratio,
            "position_qty": position.get("qty"),
            "position_cost": position.get("cost"),
            # section HIGH-CHURN-FIX 13.1.3: sellable passthrough (None=unread, never 0).
            # Half/trim sizing uses it so T+1-locked shares are never sold.
            "can_use_qty": position.get("can_use"),
            "available_cash": cash,
            "daily_buy_total": self._daily_buy_total(day, broker_rows),
            "ops_last_minute": self.state.ops_since(
                time.time() - float(self.params["ops_window_sec"])),
        }
    def _vwap_of(self, tick):
        """Volume-weighted average price of the day, or None when unavailable.

        xtdata reports cumulative volume in lots and cumulative amount in yuan,
        so the per-share average needs the lot size. Units come from PARAMS,
        never from a literal here. A tick with no volume or no amount yields
        None: an absent reference must not become a zero reference.
        """
        volume = tick.get("volume")
        amount = tick.get("amount")
        if not volume or not amount or volume <= 0 or amount <= 0:
            return None
        try:
            return float(amount) / (float(volume) * float(self.params["lot_size"]))
        except (TypeError, ValueError, ZeroDivisionError):
            return None
    def _vwap_for_symbol(self, symbol):
        """Fresh VWAP for one resting order's symbol (None on data trouble)."""
        if not symbol:
            return None
        try:
            raw = self.data.get_full_tick([symbol])
            return self._vwap_of(normalize_tick(symbol, raw.get(symbol) if isinstance(raw, dict) else None))
        except (DataUnavailable, TypeError, ValueError):
            return None
    def _volume_ratio(self, symbol, tick):
        """Today's volume against the recent average volume of the same name."""
        volume = tick.get("volume")
        if not volume:
            return None
        try:
            bars = self.data.get_market_data_ex(["volume"], [symbol],
                                                self.params["ma_period"])
        except DataUnavailable:
            return None
        series = XtDataSource._extract_series(bars, "volume", symbol)
        if len(series) < 2:
            return None
        history = series[:-1]
        if not history:
            return None
        average = sum(history) / float(len(history))
        if not average:
            return None
        return volume / average
    def _kind_of_short(self, short):
        """Map a short code back to its signal kind ('' when unknown)."""
        for kind, code in (self.params.get("signal_codes") or {}).items():
            if short.startswith(code):
                return kind
        return ""
    def _daily_buy_total(self, day, broker_rows):
        """How much was already bought today (broker table vs local journal).

        The larger of the two is used: the broker table is the truth, the
        journal is the fallback, and under-counting the spend would break
        the daily cap. Only orders carrying one of OUR short codes count --
        another program's orders are not our budget.
        """
        buy_signals = self.params.get("buy_signals") or []
        broker_total = 0.0
        for row in broker_rows or []:
            short = short_code_from_remark(row.get("remark"))
            if not short:
                continue
            if self._kind_of_short(short) not in buy_signals:
                continue
            try:
                qty = float(row.get("qty") or 0)
                price = float(row.get("price") or 0)
            except (TypeError, ValueError):
                continue
            broker_total += qty * price
        local_total = 0.0
        for row in self.state.orders(day):
            if row.get("side") == "buy":
                try:
                    local_total += float(row.get("qty") or 0) * float(row.get("price") or 0)
                except (TypeError, ValueError):
                    continue
        return max(broker_total, local_total)
    def decide_with_modes(self, ctx):
        """All signals for one symbol, exits first, each tagged with its arm mode.

        An exit always wins over an entry on the same symbol: selling a name that
        must be sold is more urgent than buying anything.

        Builtin exits run first in risk order; entry pullback is observation-only
        (never emitted as a buy order here). Rules ported from
        rules_form / rules_ladder / rules_factor / rules_sizing / rules_t are
        evaluated after them and carry their OWN mode (shadow / live / off), so a
        freshly ported strategy can be computed and counted for days without ever
        reaching the counter. Returns [(signal, mode), ...] and not a bare list,
        because "the rule fired" and "the rule may place an order" are two
        different facts -- conflating them is how a shadow rule starts spending.
        """
        out = []
        for rule in (rule_take_profit, rule_stop_loss):
            signal = rule(self.params, ctx)
            if signal:
                out.append((signal, "live"))
                return out
        for kind in sorted(_PORTED_RULES):
            fn, _source = _PORTED_RULES[kind]
            try:
                signal = fn(self.params, ctx)
            except Exception as exc:  # noqa: BLE001
                # A rule that raises is a rule that is NOT working: count it and
                # name it, never swallow it into "no signal today".
                self.errors.append("%s:%s" % (kind, repr(exc)[:80]))
                continue
            if not signal:
                continue
            mode = rule_arm_mode(self.params, kind)
            # STRATEGY-SWITCH-SYNC: the live whitelist is the live-trading tab's switch
            # list, derived from the captured snapshot. A library rule carries its
            # own rule_id (fac_*), form rules map by kind. Without a tab-owned id
            # a rule may keep observing in shadow but must never place an order:
            # an unattributed live path is exactly how a switch gets bypassed.
            go_id = signal.get("rule_id") or (
                self.params.get("strategy_kind_to_go") or {}).get(
                    signal.get("kind") or kind, "")
            if go_id:
                if not rule_strategy_admit(self.params, go_id):
                    mode = "switch_off"
            elif mode == "live":
                mode = "switch_off"
            out.append((signal, mode))
        return out
    def decide(self, ctx):
        """Just the signals, no arm mode (the shape the existing locks assert).

        Kept as the public read of "what did the rule layer decide", so the
        round's money gate can live in decide_with_modes without weakening the
        determinism/purity tests that only care about the judgement itself.
        """
        return [signal for signal, _mode in self.decide_with_modes(ctx)]
    def run_round(self):
        """Run one round. Returns a summary dict (never raises on broker
        trouble -- a broken broker must not take the process down)."""
        moment = self.clock()
        day = day_key(moment)
        summary = {"day": day, "placed": [], "skipped": [], "shadow": [], "reason": ""}
        try:
            broker_rows = self.broker.orders_today()
        except BrokerUnavailable as exc:
            # Fail closed: without the broker's order table we cannot prove
            # that an intent was not already sent. Sending nothing costs us
            # a trade; sending twice costs us money.
            LOG.warning("[executor] broker order table unreadable (%s): no orders this round", exc)
            summary["reason"] = "broker_orders_unreadable"
            return summary
        done = self.state.short_codes(day)
        for row in broker_rows:
            short = short_code_from_remark(row.get("remark"))
            if short:
                done.add(short)
        # Closed days: the baked fallback list from PARAMS, UNION the ones
        # the Go-produced calendar file adds. The file overrides nothing --
        # it only ever adds days, so a missing file degrades to the baked
        # list rather than to "every day is a trading day".
        closed_days = set(self.params.get("closed_days") or [])
        closed_days |= load_closed_days(self.params.get("calendar_file"))
        positions = self.broker.positions()
        cash = self.broker.available_cash()
        # CARRIER-PARITY-1105 BUY-ROOM-GUARD: a context is built ONCE per
        # symbol, BEFORE its signals are evaluated. Two buys from the same
        # context therefore both read the same round-start spend -- the exact
        # window that let a same-round pair each spend the full remaining room
        # in Go. The ledger counts what THIS round has already committed.
        # Resting counter orders are already inside daily_buy_total (the broker
        # table feeds that number); counting them here again would double-charge
        # the budget and silently turn the guard into a buy ban.
        budget = {"reserved": 0.0}
        # LIVENESS: "the chain still computes this signal today" is not the
        # same fact as "an order was sent". Keep it day-keyed in the journal
        # so a restart cannot turn a live signal into a vanished one.
        live_shorts = set()
        live_sides = {}
        sell_syms = set()
        now_ts = time.time()
        for symbol in self.params.get("symbols", []):
            ctx = self.context_for(symbol, moment, broker_rows, positions, cash, closed_days)
            # Snapshot of the ledger at the moment this context was built:
            # only reservations made AFTER it are "others" for its signals.
            ctx["round_reserved"] = budget["reserved"]
            for signal, mode in self.decide_with_modes(ctx):
                # A computed signal is alive regardless of arm mode / whether
                # it reaches the counter. Go reads the same liveness from the
                # decision table, and treats "no rows today" as idle.
                self.state.record_signal_seen(day, signal["short_code"], now_ts)
                live_shorts.add(signal["short_code"])
                live_sides[signal["short_code"]] = str(signal.get("side") or "")
                if str(signal.get("side") or "") == "sell":
                    sell_syms.add(symbol_head(symbol, self.params["symbol_head_len"]))
                if mode == "shadow":
                    # Shadow leg: compute and record, never spend. The whole
                    # point of the 5-day shadow window is that the judgement can
                    # be compared against the engine while no money is involved.
                    #
                    # SCARRIER-SHADOW (2026-11-05): "record" now means the journal, not a
                    # log line. A hit that only prints is a hit nobody can count -- the
                    # window was unmeasurable and the arm button had no data behind it.
                    # The sizing leg is attached where it is computable, and simply absent
                    # where it is not (never 0): see sizing_judgement for why.
                    view = _judgement_view(ctx, positions, cash)
                    judgement = sizing_judgement(self.params, view)
                    judgement.update(t_leg_judgement(self.params, view))
                    self.state.record_shadow(day, signal, judgement=judgement)
                    entry = {"short_code": signal["short_code"],
                             "kind": signal.get("kind"), "symbol": symbol,
                             "side": signal.get("side"), "qty": int(signal.get("qty") or 0),
                             "price": float(signal.get("price") or 0.0)}
                    if judgement:
                        entry["judgement"] = judgement
                    summary["shadow"].append(entry)
                    continue
                if mode == "switch_off":
                    # Named reason, not folded into rule_not_armed: tomorrow the
                    # operator needs to know whether to look at rule_arm or at the
                    # live-trading tab switch. Folding them hides a turned-off strategy.
                    summary["skipped"].append({"short_code": signal["short_code"],
                                               "reason": "strategy_switch_off"})
                    continue
                if mode != "live":
                    summary["skipped"].append({"short_code": signal["short_code"],
                                               "reason": "rule_not_armed"})
                    continue
                outcome = self._maybe_send(ctx, signal, done, day, budget)
                if outcome.get("sent"):
                    summary["placed"].append(outcome)
                    done.add(signal["short_code"])
                else:
                    summary["skipped"].append({"short_code": signal["short_code"],
                                               "reason": outcome.get("reason")})
        # CANCEL-LEG: the cancel leg closes the same round, after placements.
        # The order is deliberate: build/refresh positions first, then clear
        # stale and pre-close live orders. Reversed, an order placed seconds
        # earlier is seen by the sweep in the same instant and the frequency
        # gate would spend its budget on cancels before any new intent.
        summary["cancels"] = self.cancel_leg(
            day, broker_rows, moment, closed_days,
            live_shorts=live_shorts, now_ts=now_ts,
            freshest=self.state.freshest_signal(day),
            live_sell_syms=sell_syms, live_sides=live_sides)
        return summary
    def _maybe_send(self, ctx, signal, done, day, budget=None):
        """Apply every gate, then place. Returns {sent, reason, order_id}.

        budget is the round's shared reservation ledger {"reserved": amount};
        it is optional so callers outside run_round keep the old behaviour,
        but every real round passes it (see CARRIER-PARITY-1105).
        """
        short = signal["short_code"]
        _vok, _vwhy = validate_place_signal(signal)
        if not _vok:
            return {"sent": False, "reason": _vwhy}
        if short in done:
            return {"sent": False, "reason": "already_sent"}
        allowed, reason = rule_no_new_order_window(self.params, ctx)
        if not allowed:
            return {"sent": False, "reason": reason}
        if not rule_ops_frequency_ok(self.params, ctx):
            return {"sent": False, "reason": "ops_frequency_exceeded"}
        fillable, fill_reason = rule_fillable(self.params, ctx, signal["side"])
        if not fillable:
            return {"sent": False, "reason": fill_reason}
        if signal["side"] == "buy":
            if not rule_cash_ok(self.params, ctx, signal["amount"]):
                return {"sent": False, "reason": "insufficient_cash"}
            if not rule_amount_cap_ok(self.params, signal["amount"]):
                return {"sent": False, "reason": "order_amount_cap"}
            if not rule_daily_buy_cap_ok(self.params, ctx, signal["amount"]):
                return {"sent": False, "reason": "daily_buy_cap"}
            # CARRIER-PARITY-1105: the pre-send backstop. The three caps above
            # all read the round-start snapshot; this one subtracts what the
            # round has ALREADY committed, so two buys cannot each spend the
            # full remaining room. Same arithmetic as Go sendRoomLimit.
            if rule_room_guard_on(self.params):
                room = rule_remaining_quota(self.params, ctx)
                # Only the amount committed AFTER this context was built is
                # still invisible to room. Everything older is already in
                # daily_buy_total, so adding it again would charge twice.
                others = (float((budget or {}).get("reserved", 0.0))
                          - float(ctx.get("round_reserved", 0.0)))
                cash_now = ctx.get("available_cash")
                limit, has_limit = rule_room_limit(
                    self.params, room, room is not None,
                    others, cash_now, cash_now is not None)
                if has_limit and signal["amount"] > limit:
                    LOG.info("[executor] room guard refused %s amount=%.0f limit=%.0f",
                             short, signal["amount"], limit)
                    return {"sent": False, "reason": "buy_room_guard"}
        remark = build_remark(short)
        self.state.record_op("place")
        ok, order_id, why = self.broker.place_order(signal, remark)
        if not ok:
            LOG.warning("[executor] place rejected %s: %s", short, why)
            return {"sent": False, "reason": "broker_rejected: %s" % (why,)}
        self.state.record_order(day, signal, remark, order_id)
        # Reserve the amount BEFORE the next signal is evaluated. This is the
        # whole point of the ledger: the broker table will not show this order
        # until the next round, but the next signal in THIS round must see it.
        if budget is not None and signal["side"] == "buy":
            budget["reserved"] = (float(budget.get("reserved", 0.0))
                                  + float(signal.get("amount") or 0.0))
        LOG.info("[executor] sent %s %s qty=%s remark=%s id=%s",
                 signal["side"], signal["symbol"], signal["qty"], remark, order_id)
        return {"sent": True, "reason": "sent", "order_id": order_id, "remark": remark}
    def cancel_leg(self, day, broker_rows, moment, closed_days,
                   live_shorts=None, now_ts=None, freshest=None,
                   live_sell_syms=None, live_sides=None):
        """P0 execution leg number two: stale-order cancel + close sweep (11-04).

        Why it must exist here: while the bridge lived, CANCEL-STATE and
        CLOSE-RECON did this from the decision side. After 11-05 nothing
        reaches the counter from there -- this process is the only hand left.

        Order of checks, each one fail-closed (rather leave an order alone than
        cancel it twice):
          1. trading day FIRST: on a closed day the reason is "not a trading
             day", never a false "call auction rejected" story (138 posture);
          2. forbidden-cancel window, half-open like the other three copies;
          3. only our own orders (remark carrying our short code) -- an order
             someone placed by hand in the app is not ours to cancel;
          4. terminal rows and UNKNOWN rows are both left alone;
          5. an id already cancelled today is never cancelled again (the
             cancelled_orders trail survives a restart);
          6. places and cancels share one per-minute budget (max_ops_per_min):
             "frequent instant cancellation" is one of the four monitored
             abnormal-trading patterns, so this is self-restraint, not exemption;
          7. cancel when live beyond stale_order_sec, or sweep everything live
             once the clock passes close_sweep_from. A row without order_time
             is never treated as stale -- unknown age is not "old enough".

        Returns {"attempted", "cancelled", "skipped_reason"} for the readout.
        """
        hhmm = hhmm_now(moment)
        trading_day = rule_is_trading_day(self.params, {
            "weekday": moment.weekday(), "day": day, "closed_days": closed_days})
        base = {"trading_day": trading_day, "hhmm": hhmm,
                "ops_last_minute": self.state.ops_since(
                    time.time() - float(self.params["ops_window_sec"]))}
        allowed, reason = rule_no_cancel_window(self.params, base)
        if not allowed:
            return {"attempted": 0, "cancelled": [], "skipped_reason": reason}
        sweep_from = self.params.get("close_sweep_from")
        stale_sec = float(self.params.get("stale_order_sec"))
        already = self.state.cancelled_ids(day)
        out = {"attempted": 0, "cancelled": [], "skipped_reason": ""}
        now_ts = time.time() if now_ts is None else float(now_ts)
        # CARRIER-PARITY-1105: the two new cancel reasons join THIS single exit.
        # A second cancel path racing the first is how "cancelled then replaced"
        # incidents happen, so they only add triggers -- never a second broker
        # call, a second frequency debit or a second cancellation trail.
        grace_buy = rule_leg_seconds(self.params, "signal_gone_cancel_sec")
        grace_sell = rule_leg_seconds(self.params, "sell_signal_gone_cancel_sec")
        threshold = rule_leg_seconds(self.params, "vwap_reprice_pct")
        live_shorts = live_shorts or set()
        live_sides = live_sides or {}
        gone_idle = False
        max_grace = max(grace_buy or 0.0, grace_sell or 0.0)
        if max_grace > 0:
            # "No decision at all today" or "the chain stopped longer ago than
            # the grace" means the decision chain is idle, NOT that every
            # resting signal vanished. Go refuses the whole leg in that case.
            gone_idle = freshest is None or (now_ts - float(freshest)) > max_grace
        for row in broker_rows or []:
            short = short_code_from_remark(row.get("remark"))
            if not short:
                continue  # not ours: another program or a hand-placed order
            order_id = str(row.get("order_id") or "")
            if not order_id or order_id in already:
                continue
            terminal = row.get("terminal")
            if terminal is not False:
                continue  # True = terminal, None = unknown: do not touch
            # Age baseline: a missing order_time is UNKNOWN age, never "old enough".
            age = None
            try:
                if row.get("order_time") is not None:
                    age = now_ts - float(row.get("order_time"))
            except (TypeError, ValueError):
                age = None
            stale = age is not None and age >= stale_sec
            sweep = bool(sweep_from) and hhmm >= sweep_from
            # Signal watch is strictly off when both grace knobs are 0:
            # not a single "sent_side" read happens (today's byte behaviour).
            gone = False
            reversed_ = False
            if grace_buy is not None or grace_sell is not None:
                # Direction comes from the order fact (recorded side), never
                # from the short-code kind. The exact scope helper only
                # excludes T legs and unknown shapes from the signal legs.
                name_scope = rule_signal_scope(self.params, short)
                t_leg = rule_signal_is_t_leg(self.params, short)
                own = live_sides.get(short) or self.state.sent_side(day, short)
                if own in ("buy", "sell") and name_scope and name_scope != own:
                    # Kind scope and sent direction disagree: evidence only,
                    # never a judgement (kind -> side has no single source).
                    LOG.warning("[executor] scope mismatch %s name=%s sent=%s",
                                short, name_scope, own)
                scope = own if (own in ("buy", "sell") and name_scope
                                and not t_leg) else ""
                grace = (grace_sell if scope == "sell"
                         else (grace_buy if scope == "buy" else None))
                if (scope in ("buy", "sell") and grace is not None
                        and not gone_idle):
                    head = symbol_head(
                        row.get("symbol") or "",
                        self.params["symbol_head_len"])
                    reversed_ = (scope == "buy"
                                 and head in (live_sell_syms or set()))
                    if not reversed_ and short not in live_shorts:
                        last = self.state.signal_last_seen(day, short)
                        # missing != zero: a code we have never seen computed
                        # is UNKNOWN, never "gone". Only a seen code past its
                        # grace can be cancelled for this reason.
                        if last is not None and (now_ts - last) > grace:
                            gone = True
            reprice = False
            reprice_code = str(row.get("symbol") or short)
            # VWAP repricing keeps its own narrow scope (pullback_buy only).
            strategic_buy = rule_is_strategic_buy(
                self.params, self._kind_of_short(short))
            # Partial fills are never repriced: cancelling the remainder would
            # also close the same-key replay for the filled part, turning a
            # price correction into a missing position. No VWAP reference is
            # never "price looks fine".
            if strategic_buy and threshold is not None and not row.get("traded"):
                try:
                    order_price = float(row.get("price") or 0)
                except (TypeError, ValueError):
                    order_price = None
                dev, ref_ok = rule_reprice_deviation_pct(
                    self.params, order_price, self._vwap_for_symbol(row.get("symbol")))
                if (ref_ok and rule_reprice_worth_cancelling(self.params, dev, threshold)
                        and self.state.reprice_count(day, reprice_code)
                        < self.params["reprice_max_per_day"]):
                    reprice = True
            if not (reversed_ or gone or reprice or stale or sweep):
                continue
            if not rule_ops_frequency_ok(self.params, base):
                out["skipped_reason"] = "ops_frequency_exceeded"
                break
            out["attempted"] += 1
            ok, why = self.broker.cancel_order(order_id)
            self.state.record_op("cancel")
            if ok:
                self.state.mark_cancelled(day, order_id)
                already.add(order_id)
                # One reason per cancelled order, priority signal_gone >
                # vwap_reprice > stale > close_sweep. The reason is what the
                # next-day operator reads, so it must name the trigger that
                # actually made us spend a counter cancellation.
                if reversed_:
                    cancel_why = "signal_reversed"
                elif gone:
                    cancel_why = "signal_gone"
                elif reprice:
                    # Count only REAL cancellations, from the journal, so a
                    # restart cannot hand out a fresh pair of reprices.
                    self.state.record_reprice(day, reprice_code)
                    cancel_why = "vwap_reprice"
                elif stale:
                    cancel_why = "stale"
                else:
                    cancel_why = "close_sweep"
                out["cancelled"].append({"order_id": order_id, "short_code": short,
                                         "why": cancel_why})
            else:
                LOG.warning("[executor] cancel failed id=%s: %s", order_id, why)
                out["skipped_reason"] = "cancel_failed"
        return out
# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------
def build_parser():
    """Command line surface of the executor."""
    parser = argparse.ArgumentParser(
        prog="local_executor",
        description="Local P0 executor: compute signals and trade them locally.")
    parser.add_argument("--account", default=os.environ.get("QMT_ACCOUNT", ""),
                        help="broker account id (default: QMT_ACCOUNT)")
    parser.add_argument("--state-db", default=os.environ.get(
        "LOCAL_EXECUTOR_DB", "executor_state.db"),
        help="path of the local sqlite journal")
    parser.add_argument("--calendar", default=os.environ.get(
        "TRADING_CALENDAR_FILE", ""),
                        help="trading calendar file (closed_days)")
    parser.add_argument("--log-file", default=os.environ.get(
        "LOCAL_EXECUTOR_LOG", ""),
                        help="optional log file (default: stderr only)")
    parser.add_argument("--once", action="store_true",
                        help="run a single round and exit")
    parser.add_argument("--selftest", action="store_true",
                        help="print a health/version readout and exit")
    # SCARRIER-SHADOW (2026-11-05): read the shadow journal without running a round.
    # Why a CLI and not just the log line: the numerator of the 5-day comparison window is
    # the number the owner presses the arm button against, and until it could be counted
    # per kind per day, "we have been running in shadow for five days" was a feeling.
    parser.add_argument("--shadow-report", action="store_true", dest="shadow_report",
                        help="print shadow-decision counts per kind/day and exit")
    parser.add_argument("--interval", type=float, default=None,
                        help="seconds between rounds (default: from PARAMS)")
    # CUTOVER-1105: the box-level bridge/local interlock. Empty keeps today's
    # behaviour for hand-run rounds; the installed scheduled runner always
    # passes it, so a stray manual start cannot create a second order leg.
    parser.add_argument("--execution-mode-file", default=os.environ.get(
        "LOCAL_EXECUTOR_MODE_FILE", ""), dest="execution_mode_file",
        help="box-level bridge/local cutover state (empty = no interlock)")
    return parser
def configure_logging(log_file):
    """Send the log to stderr, and to a file when one is configured."""
    handlers = [logging.StreamHandler(sys.stderr)]
    if log_file:
        directory = os.path.dirname(log_file)
        if directory and not os.path.isdir(directory):
            os.makedirs(directory)
        handlers.append(logging.FileHandler(log_file, encoding="utf-8"))
    logging.basicConfig(level=logging.INFO,
                        format="%(asctime)s %(levelname)s %(name)s %(message)s",
                        handlers=handlers)
def print_selftest(params):
    """Health and version fingerprint of this artifact.

    The fingerprint is the SHA256 of the running file: the installer and
    the updater compare it to prove that the deployed artifact is the one
    that was built.
    """
    fingerprint = file_sha256(os.path.abspath(__file__))
    params_digest = text_sha256(json.dumps(params, sort_keys=True))
    print("EXEC_SELFTEST version=%s fingerprint=%s params_sha256=%s"
          % (STRATEGY_VERSION, fingerprint, params_digest))
    print("EXEC_PARAMS symbols=%s daily_buy_cap=%s order_amount_cap=%s"
          % (",".join(params.get("symbols", [])), params.get("daily_buy_cap"),
             params.get("order_amount_cap")))
    # ported_load_status's own docstring promises this leg is said out loud in
    # --selftest and in the round summary. Until now it was said in neither: a box
    # running 4 rules instead of the 14 that were tested looked exactly like a
    # healthy box that simply had nothing to say. Counts are printed even when
    # everything loaded (loaded=5 missing=none), because "absent" must not be
    # readable as "not checked".
    status = ported_load_status(params)
    armed = status.get("armed") or {}
    # Knob coverage (RULE-KNOBS): a module arriving != its thresholds arriving.
    # This line used to report only modules and kinds, so the 11-04 shape --
    # rules_form listed, all four kinds registered, but 102 of the 105 knobs it
    # declares existing nowhere in the parameter file -- was GREEN on --selftest
    # and only raised KeyError on the first real rule call. The builder refuses
    # such a publish now; this line is so a box can see the same number without
    # rebuilding.
    knobs = ported_knob_status(params)
    legs = ported_leg_status()
    print("EXEC_RULES wanted=%s loaded=%s missing=%s judgement=%s kinds=%d live=%d shadow=%d off=%d"
          " knobs_modules=%d knobs_declared=%d knobs_missing=%d legs_bound=%s legs_unbound=%s"
          % (",".join(status["wanted"]) or "none",
             ",".join(status["loaded"]) or "none",
             ",".join(status["missing"]) or "none",
             ",".join(status.get("judgement") or []) or "none",
             len(status["kinds"]),
             sum(1 for v in armed.values() if v == "live"),
             sum(1 for v in armed.values() if v == "shadow"),
             sum(1 for v in armed.values() if v not in ("live", "shadow")),
             len(knobs["modules"]), knobs["declared"], len(knobs["missing"]),
             ",".join(legs["bound"]) or "none", ",".join(legs["unbound"]) or "none"))
    if legs["unbound"]:
        # Its own line for the same reason missing_module has one: a judgement leg that
        # arrived but cannot be reached makes every shadow row silently lossier.
        print("EXEC_RULES_ALERT judgement_leg_unbound=%s" % ",".join(legs["unbound"]))
    if status["missing"]:
        # A named module that did not arrive is not "a quiet market": it is a
        # missing file. Say it in its own line so a log grep finds it.
        print("EXEC_RULES_ALERT missing_module=%s" % ",".join(status["missing"]))
    if knobs["missing"]:
        # Same posture for a threshold with no owner: its own line, its own names.
        print("EXEC_RULES_ALERT missing_knob=%s" % ",".join(knobs["missing"]))
    return 0
def shadow_journal_probe(path):
    """Is the shadow journal actually there, in which of the three senses of "there"?

    Deliberately a raw read-only sqlite touch, NOT LocalState(path): LocalState creates the
    schema on open, so building one to ask the question would ANSWER it (a "missing journal"
    report would leave a fresh empty file behind and the next report would say "empty").

    Three states, and they must not be folded into one line:
      * missing        -- no file: this box never ran an executor round with a journal here;
      * table_absent   -- a journal from BEFORE SCARRIER-SHADOW: the box is running, but the
                          artifact it holds cannot journal shadow decisions (upgrade the carrier);
      * empty          -- the table exists and holds zero rows: the shadow rules ran but never
                          fired (or nothing ran today at all) -- a real measurement, not a gap.
    """
    if not path or not os.path.exists(path):
        return {"state": "missing", "rows": 0}
    conn = None
    try:
        conn = sqlite3.connect("file:%s?mode=ro" % path, uri=True)
        row = conn.execute(
            "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='shadow_decisions'"
        ).fetchone()
        if not row or int(row[0] or 0) == 0:
            return {"state": "table_absent", "rows": 0}
        n = conn.execute("SELECT COUNT(*) FROM shadow_decisions").fetchone()[0]
        return {"state": "present", "rows": int(n or 0)}
    except sqlite3.Error as exc:
        # Unreadable is its own answer: never report it as "empty" (missing != empty).
        return {"state": "unreadable", "rows": 0, "reason": exc.__class__.__name__}
    finally:
        if conn is not None:
            conn.close()
def print_shadow_report(params, state_db):
    """Print the shadow-decision counts per kind and per day (the 5-day window numerator).

    The numbers printed are the ones the brain side counts: one row per (day, short_code),
    grouped by kind, with the days ledger kept SEPARATE from the kinds ledger -- because
    "this rule fired zero times today" and "the box never reported today" are different
    repairs (one is a quiet strategy, the other is a dead uplink leg).

    No required-days literal lives here: the window length is the plan's acceptance rule and
    its single source is the brain side (internal/server/carrier_shadow.go). We print
    params.shadow_required_days only if the box was baked with one -- absent says "unset".
    """
    probe = shadow_journal_probe(state_db)
    # The FULL path, not a basename: two boxes can both hold "executor_state.db" and the
    # operator comparing two logs needs to see which file each one actually opened.
    # (It also keeps the artifact inside the pinned call allow-list -- os.path.basename
    # is not on it, and widening that list for a print statement is not worth it.)
    print("EXEC_SHADOW_DB path=%s state=%s rows=%d%s"
          % (str(state_db or "unset"), probe["state"], probe["rows"],
             (" reason=%s" % probe["reason"]) if probe.get("reason") else ""))
    if probe["state"] != "present":
        # One dedicated line so a log grep can tell "nothing fired" from "nothing journaled".
        print("EXEC_SHADOW_NO_DATA state=%s next=check_carrier_artifact_or_uplink"
              % probe["state"])
        return 0
    state = LocalState(state_db)
    rows = state.shadow_rows()
    days = state.shadow_days()
    print("EXEC_SHADOW_DAYS %s" % (",".join("%s:%d" % (d, n) for d, n in days) or "none"))
    per_kind = {}
    for r in rows:
        bucket = per_kind.setdefault(r["kind"], {"rows": 0, "days": set(), "codes": set()})
        bucket["rows"] += 1
        bucket["days"].add(r["day"])
        bucket["codes"].add(r["symbol"])
    for kind in sorted(per_kind):
        b = per_kind[kind]
        print("EXEC_SHADOW_KIND kind=%s rows=%d days=%d codes=%d"
              % (kind, b["rows"], len(b["days"]), len(b["codes"])))
        if not b["days"]:
            print("EXEC_SHADOW_KIND_ALERT kind=%s never_fired" % kind)
    for kind, day in sorted((k, d) for k in per_kind for d in per_kind[k]["days"]):
        n = sum(1 for r in rows if r["kind"] == kind and r["day"] == day)
        print("EXEC_SHADOW_CELL kind=%s day=%s rows=%d" % (kind, day, n))
    print("EXEC_SHADOW_SUMMARY kinds=%d days_with_data=%d required=%s"
          % (len(per_kind), max([len(b["days"]) for b in per_kind.values()] or [0]),
             params.get("shadow_required_days", "unset")))
    return 0
def main(argv=None):
    """Entry point of the local executor process."""
    args = build_parser().parse_args(argv)
    configure_logging(args.log_file)
    params = dict(PARAMS)
    if args.calendar:
        params["calendar_file"] = args.calendar
    if args.selftest:
        return print_selftest(params)
    if args.shadow_report:
        # Read-only leg: no broker, no data source, no round, nothing sent. It must be
        # runnable on a box whose QMT client is closed -- that is when somebody asks
        # "how far into the shadow window are we".
        return print_shadow_report(params, args.state_db)
    if not args.account:
        LOG.error("[executor] no broker account configured (--account / QMT_ACCOUNT)")
        return 2
    # CUTOVER-1105: fail closed before touching the broker. --selftest and
    # --shadow-report already returned above, so health checks still work on
    # a box that is deliberately still running the bridge leg.
    mode = execution_mode_from(args.execution_mode_file)
    if mode != "local":
        # P1-2 (2026-11-17): the old wording called "bridge" the live leg, but the
        # file bridge was retired on 11-05 -- an operator could read it as a live
        # second leg and waste an incident chasing a ghost. The IN-CLIENT strategy
        # is the only live order leg; say so, and point at the two log anchors that
        # prove health. Rate-limit to one line per wall-clock hour: a fresh process
        # every 5 minutes must not train a real alert into noise.
        global _CUTOVER_WARN_HOUR
        hour_bucket = int(time.time() // 3600)
        if hour_bucket != _CUTOVER_WARN_HOUR:
            _CUTOVER_WARN_HOUR = hour_bucket
            LOG.warning("[cutover] execution_mode=%s: the IN-CLIENT strategy is the live "
                        "order leg (old file bridge is retired); this process will NOT place "
                        "orders. Check the QMT log for 'subscribe_market'/'sell_blind' before "
                        "assuming that leg is healthy. Cut over with switch_execution_mode.ps1 "
                        "only after the in-client leg is proven stopped.", mode)
        return 4
    data = XtDataSource()
    broker = build_broker(params, args.account)
    if isinstance(broker, DisabledBroker):
        # Say it once at start-up, in the same words the round will use later: without this
        # line a quiet operator reads "placed=0" as "the strategy found nothing today".
        LOG.warning("[executor] xt trading channel is DISABLED (params.xt_channel_enable is "
                    "not set): this process computes and delivers readings only -- the legal "
                    "order path after 2026-11-05 is the QMT built-in strategy (passorder inside "
                    "the sandbox), not xtquant.xttrader")
    ok, reason = broker.connect()
    if not ok:
        LOG.error("[executor] broker not available: %s", reason)
        return 3
    state = LocalState(args.state_db)
    executor = Executor(params, data, broker, state)
    interval = args.interval
    if interval is None:
        interval = float(params["poll_interval_sec"])
    if args.once:
        summary = executor.run_round()
        # shadow is its own field, not folded into skipped: a shadow hit is a
        # *computation that agreed to run* and is the numerator of the 5-day
        # comparison, while skipped is "armed off / gated". Folding them makes the
        # shadow window unmeasurable, which is the whole reason the switch exists.
        status = ported_load_status(params)
        print("EXEC_ROUND day=%s placed=%d skipped=%d shadow=%d rules_missing=%s reason=%s"
              % (summary["day"], len(summary["placed"]), len(summary["skipped"]),
                 len(summary.get("shadow") or []),
                 ",".join(status["missing"]) or "none",
                 summary["reason"]))
        return 0
    while True:
        try:
            summary = executor.run_round()
            if summary["placed"] or summary["reason"]:
                LOG.info("[executor] round day=%s placed=%d skipped=%d reason=%s",
                         summary["day"], len(summary["placed"]),
                         len(summary["skipped"]), summary["reason"])
        except Exception:  # noqa: BLE001 -- one bad round must not kill the loop
            LOG.exception("[executor] round failed")
        time.sleep(interval)
if __name__ == "__main__":
    sys.exit(main())
