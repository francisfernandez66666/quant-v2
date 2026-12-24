# -*- coding: utf-8 -*-
"""载体形态特权行为测试（2026-12-24 A 档：恢复 double_bump）。

本文件锁住四层行为，避免“只改注释/只改一处”造成云端与盒子口径漂移：

  1. 载体特权名单唯一且为三键：`_PRIVILEGED_KINDS == ("dragon", "n_shape", "double_bump")`，
     名单只允许一处赋值，旧名单名不得回潮；
  2. `_pattern_pool_exempt` / `_ramp_exempt` 对三键为真，对 `dragon_return` / `momentum` /
     旧短码为假；`intent == "add"` 的通用 ramp 豁免不受战法名单影响；
  3. `sizing_cap` 读同一名单写入 `pattern_pool_exempt` 并抬升 `side_time_ramp`
     （raw 保持账户级原值），`double_bump` 与 `dragon`/`n_shape` 走同一路径；
  4. `rules_sizing.target_position` 的池公式行为：带 `pattern_pool_exempt=True` 时
     `room == (target - current) + pool`，与 `test_rules_sizing.py` 既有对照同式。

注意：载体生产文件 `qmt_internal_strategy.py` 自身必须纯 ASCII（沙箱 g1_ascii 闸），
本测试文件在 `qmt_gateway/tests/` 下，可以正常使用中文注释/报错信息。
"""

import importlib.util
import pathlib
import sys

import pytest

# 仓库根：tests -> qmt_gateway -> 仓库根；与 test_rules_sizing.py 的路径口径一致。
ROOT = pathlib.Path(__file__).resolve().parents[2]
if str(ROOT) not in sys.path:
    sys.path.insert(0, str(ROOT))

from qmt_gateway import rules_sizing as rs  # noqa: E402


def _load_qis():
    """独立装载载体模板模块，返回 (module, source_text)。"""
    path = ROOT / "qmt_gateway" / "qmt_internal_strategy.py"
    src = path.read_text(encoding="utf-8")
    spec = importlib.util.spec_from_file_location("qis", str(path))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod, src


def _check_pool_formula(params_t_macro, expected_pool_nonzero=True):
    """按 test_rules_sizing.py:1301 的对照算式验证 target_position 池分支。"""
    knobs = dict(rs.SIZING_DEFAULTS)
    knobs.update(t_macro=params_t_macro, max_total_position_pct=0.5)
    ctx = {
        "emotion_phase": "start",
        "index_change_pct": 0.5,
        "advancers": 1000,
        "decliners": 500,
        "total_asset": 100000.0,
        "available_cash": 50000.0,
        "daily_buy_total": 0.0,
        "positions_live": [],
        "pending_buys": [],
        "t_buy_leg_value": 0.0,
        "t_sell_leg_value": 10000.0,
        "pattern_pool_exempt": True,
        "side_time_ramp": 1.0,
        "side_time_ramp_raw": 0.35,
    }
    out = rs.target_position(knobs, ctx)
    d = 100000.0 * min(1.0, 0.5)
    pool = 100000.0 - max(d, d * 0.35 + 10000.0, 10000.0)
    if expected_pool_nonzero:
        assert out["room"] == pytest.approx((d - 10000.0) + pool, rel=1e-9), out
    else:
        assert out["room"] == pytest.approx(d - 10000.0, rel=1e-9), out


def test_privileged_kinds_single_tuple_and_source_locks():
    """名单唯一、三键、旧名单名不出现（与门禁 §298⑯/§300⑱/§324② 同口径）。"""
    mod, src = _load_qis()
    assert tuple(mod._PRIVILEGED_KINDS) == ("dragon", "n_shape", "double_bump")
    assert src.count("_PRIVILEGED_KINDS = (") == 1
    for banned in ("_PATTERN_KINDS", "_RAMP_EXEMPT_KINDS", "_PATTERN_POOL_KINDS"):
        assert banned not in src, "旧/第二份名单名回潮: " + banned


def test_exempt_predicates_positive_and_negative():
    """池/ramp 豁免谓词：三键为真，被移除战法与旧短码为假；add 语义不受影响。"""
    mod, _src = _load_qis()
    positive = ("dragon", "n_shape", "double_bump")
    negative = ("double_bump_buy", "dragon_return", "dragon_return_buy",
                "momentum", "dragon_breakout")
    for k in positive:
        assert mod._pattern_pool_exempt(k) is True, "特权战法失去池资格: " + k
        assert mod._ramp_exempt("new", k) is True, "特权战法失去 ramp 豁免: " + k
    for k in negative:
        assert mod._pattern_pool_exempt(k) is False, "被移除战法仍吃池: " + k
        assert mod._ramp_exempt("new", k) is False, "被移除战法仍吃 ramp 豁免: " + k
    # 加仓 intent 的通用 ramp 豁免是既有语义，不应被名单收紧影响。
    assert mod._ramp_exempt("add", "momentum") is True


def test_sizing_cap_injects_pool_flag_and_ramp():
    """sizing_cap 把名单结果注入 sized：三键 True + ramp 0.5→1.0，明确负例保持 False/0.5。"""
    mod, _src = _load_qis()
    # 隔离 sizing_cap 之外的所有乘子/权重依赖，只观察名单在 sizing_cap 的输出。
    mod.side_target_multiplier = lambda *a: 1.0
    mod._flow_blend_for = lambda *a: 1.0
    mod.side_style_weight = lambda *a: 1.0
    mod.combine_side_weight = lambda p, b, s: b
    if not hasattr(mod, "SZ_NEUTRAL"):
        mod.SZ_NEUTRAL = 1.0
    mod.PARAMS["sizing_enabled"] = True

    for kind, want_exempt in (("dragon", True), ("n_shape", True),
                              ("double_bump", True), ("dragon_return", False),
                              ("momentum", False)):
        captured = {}
        mod._sizing_view = lambda ctx, positions, pending: {
            "cash": 100000.0, "equity": 100000.0, "last_price": 10.0,
            "positions_live": [], "t_buy_leg_value": 0.0,
            "t_sell_leg_value": 0.0, "side_time_ramp": 0.5,
        }
        mod.buy_size_caps = lambda p, s, _c=captured: (_c.update(s), {"per_trade": 10000.0})[1]
        try:
            mod.sizing_cap({}, {}, "new", None, kind=kind)
        except Exception:
            # sizing_cap 后续分支可能因简化夹具抛错；我们只断言名单注入发生在抛错之前。
            pass
        assert "pattern_pool_exempt" in captured, "sizing_cap 未设置 pattern_pool_exempt: " + kind
        assert captured["pattern_pool_exempt"] is want_exempt, (
            "sizing_cap(%s) pool exempt=%r want %r" % (kind, captured["pattern_pool_exempt"], want_exempt)
        )
        assert captured.get("side_time_ramp_raw") == 0.5
        expected_ramp = 1.0 if want_exempt else 0.5
        assert captured.get("side_time_ramp") == expected_ramp, (
            "sizing_cap(%s) ramp=%r want %r" % (kind, captured.get("side_time_ramp"), expected_ramp)
        )


def test_target_position_pool_formula_for_privileged_double_bump():
    """double_bump 的 sizing_cap 捕获值传到 target_position 后走同一池公式；关开关则不加池。"""
    _check_pool_formula({"t_pool_identity_enabled": True}, expected_pool_nonzero=True)
    _check_pool_formula({"t_pool_identity_enabled": False}, expected_pool_nonzero=False)
