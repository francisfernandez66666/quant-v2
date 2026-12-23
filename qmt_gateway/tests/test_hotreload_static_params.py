# test_hotreload_static_params.py -- §PARAMS-STATIC-BASE (2026-11-19) locks.
#
# 现网事故：仓库真源 stale_order_sec=600（10 分钟超时撤单）与 close_sweep_from=14:50
# 都已裁定，但 gz 上的运行态参数文件自 11-12 起不再随 rsync 更新，烘出来的产物一直
# 是 900 / 14:52 —— 撤单腿因此永不成立。这一组锁定合并方向：
#
#   M1 静态旋钮以 base（仓库真源）为准，运行态键以 gz 现值为准；
#   M2 只存在于运行态文件里的新键必须保留（11-12 把 600 池冲掉的形态）；
#   M3 顶层 strategy_version 必须保留运行态（版本号单调，不能被旧 base 盖回去）；
#   M4 每次修正都要回报，供日志逐键留痕（静默改活策略的参数是不允许的）。
import importlib.util
import json
import os
import unittest

HR_PATH = os.path.join(os.path.dirname(__file__), "..", "..", "scripts",
                       "carrier_hot_reload_gz.py")
spec = importlib.util.spec_from_file_location("hotreload_static_params_test", HR_PATH)
hr = importlib.util.module_from_spec(spec)
spec.loader.exec_module(hr)


def _doc(params, version="v109-20261119"):
    return {"strategy_version": version, "params": dict(params)}


class TestMergeStaticParams(unittest.TestCase):
    def test_m1_static_keys_follow_base_runtime_keys_follow_runtime(self):
        base = _doc({"stale_order_sec": 600, "close_sweep_from": "14:50",
                     "symbols": ["base-symbol"], "hot_pool": {"bullish": {}}})
        runtime = _doc({"stale_order_sec": 900, "close_sweep_from": "14:52",
                        "symbols": ["runtime-symbol"],
                        "hot_pool": {"bullish": {"000001": {"score": 90}}}})
        merged, patched = hr.merge_static_params(runtime, base)
        params = merged["params"]
        # 静态：base 赢
        self.assertEqual(params["stale_order_sec"], 600)
        self.assertEqual(params["close_sweep_from"], "14:50")
        # 运行态：runtime 赢
        self.assertEqual(params["symbols"], ["runtime-symbol"])
        self.assertEqual(params["hot_pool"], {"bullish": {"000001": {"score": 90}}})
        # 修正必须逐键回报（旧值 -> 新值）
        got = {k: (old, new) for k, old, new in patched}
        self.assertEqual(got["stale_order_sec"], (900, 600))
        self.assertEqual(got["close_sweep_from"], ("14:52", "14:50"))
        self.assertNotIn("symbols", got)

    def test_m2_runtime_only_key_survives(self):
        base = _doc({"stale_order_sec": 600})
        runtime = _doc({"stale_order_sec": 600, "brand_new_runtime": {"x": 1}})
        merged, _ = hr.merge_static_params(runtime, base)
        self.assertEqual(merged["params"]["brand_new_runtime"], {"x": 1})

    def test_m2b_new_static_key_lands_from_base(self):
        base = _doc({"stale_order_sec": 600, "new_static_knob": 7})
        runtime = _doc({"stale_order_sec": 600})
        merged, patched = hr.merge_static_params(runtime, base)
        self.assertEqual(merged["params"]["new_static_knob"], 7)
        self.assertEqual(patched, [])  # adding a key is not a re-tune of a live one

    def test_m3_top_level_version_kept_from_runtime(self):
        base = _doc({"stale_order_sec": 600}, version="v001-20260101")
        runtime = _doc({"stale_order_sec": 900}, version="v109-20261119")
        merged, _ = hr.merge_static_params(runtime, base)
        self.assertEqual(merged["strategy_version"], "v109-20261119")

    def test_retired_knobs_do_not_survive_the_merge(self):
        """2026-11-27：破位腿两枚旋钮与短码退役后不许从运行态混回产物。"""
        base = _doc({"stale_order_sec": 600,
                     "builtin_rules": ["take_profit", "reduce_position"],
                     "signal_codes": {"break_down": "BD", "reduce_position": "RD"}})
        runtime = _doc({"stale_order_sec": 600,
                        "breakdown_ratio": 0.96,
                        "tp_breakdown_trim_on_profit": True,
                        "builtin_rules": ["take_profit", "breakdown_sell"],
                        "signal_codes": {"breakdown_sell": "BK"}})
        merged, _ = hr.merge_static_params(runtime, base)
        params = merged["params"]
        self.assertNotIn("breakdown_ratio", params)
        self.assertNotIn("tp_breakdown_trim_on_profit", params)
        self.assertNotIn("breakdown_sell", params["builtin_rules"])
        self.assertNotIn("breakdown_sell", params["signal_codes"])
        # §DRAGON-UPSTOP-FIX：旧 ST 4.9% 兜底旋钮退役，运行态残留也要清掉。
        runtime2 = _doc({"stale_order_sec": 600, "t_limit_pct_st": 4.9,
                         "t_limit_pct_star": 19.9})
        merged2, _ = hr.merge_static_params(runtime2,
                                            _doc({"stale_order_sec": 600,
                                                  "t_limit_pct_star": 19.9}))
        self.assertNotIn("t_limit_pct_st", merged2["params"])
        self.assertEqual(merged2["params"]["t_limit_pct_star"], 19.9)

    def test_m4_base_digest_changes_when_file_changes(self):
        # sha 载荷要能感知"只改了静态旋钮"：base 内容变 -> digest 变。
        import tempfile
        tmp = tempfile.NamedTemporaryFile("w", suffix=".json", delete=False,
                                          encoding="utf-8")
        tmp.write(json.dumps(_doc({"stale_order_sec": 600})))
        tmp.close()
        old = hr._params_base_path
        hr._params_base_path = lambda: tmp.name
        try:
            first = hr.static_base_digest()
            with open(tmp.name, "w", encoding="utf-8") as fh:
                json.dump(_doc({"stale_order_sec": 300}), fh)
            second = hr.static_base_digest()
        finally:
            hr._params_base_path = old
            os.unlink(tmp.name)
        self.assertTrue(first)
        self.assertNotEqual(first, second)

    def test_m5_absent_base_is_reported_not_fatal(self):
        old_path = hr._params_base_path
        old_die = hr.die
        called = []
        hr._params_base_path = lambda: "/nonexistent/local_executor_params.base.json"
        hr.die = lambda reason: called.append(reason)
        try:
            n = hr.apply_static_params_base()
        finally:
            hr._params_base_path = old_path
            hr.die = old_die
        self.assertEqual(n, 0)
        self.assertEqual(called, [])


    def test_shared_old_market_scale_is_filtered_and_account_runtime_kept(self):
        """2026-12-23：旧共享文档残留 market_scale 被两处过滤，账号运行态值保留。"""
        base = _doc({"t_macro": {"total_asset": 1, "market_scale": 0.5}})
        shared = {"params": {
            "t_macro_market": {"market_scale": 0.9, "account_scale": 0.8,
                               "market_factor": 0.7, "index_change_pct": 0.2},
        }}
        runtime = _doc({"t_macro": {"total_asset": 123, "market_scale": 0.1,
                                    "market_factor": 0.6, "account_scale": 0.4}})
        merged, _ = hr.merge_static_params(runtime, base, shared_doc=shared)
        p = merged["params"]
        self.assertEqual(p["t_macro"]["market_scale"], 0.1)
        self.assertEqual(p["t_macro"]["market_factor"], 0.6)
        self.assertEqual(p["t_macro"]["account_scale"], 0.4)
        self.assertEqual(p["t_macro"]["index_change_pct"], 0.2)
        self.assertEqual(p["t_macro_market"], {"index_change_pct": 0.2})

    def test_account_risk_is_account_runtime_only_and_never_shared(self):
        self.assertIn("account_risk", hr.RUNTIME_PARAM_KEYS)
        self.assertNotIn("account_risk", hr.SHARED_RUNTIME_KEYS)
        self.assertIn("account_risk", hr.ACCOUNT_RUNTIME_KEYS)
        self.assertEqual(set(hr.SHARED_RUNTIME_KEYS) & set(hr.ACCOUNT_RUNTIME_KEYS), set())
        # 共享文档即使夹带 account_risk 也不会被合并进账号参数
        base = _doc({"stale_order_sec": 600})
        shared = {"params": {"account_risk": {"equity_drawdown": 0.9}}}
        runtime = _doc({"stale_order_sec": 600,
                        "account_risk": {"equity_drawdown": 0.2}})
        merged, _ = hr.merge_static_params(runtime, base, shared_doc=shared)
        self.assertEqual(merged["params"]["account_risk"], {"equity_drawdown": 0.2})

    def test_t_macro_market_fields_are_six_market_only_fields(self):
        self.assertEqual(set(hr.T_MACRO_MARKET_FIELDS), {
            "index_change_pct", "index_source", "market_state",
            "market_state_age_sec", "asof", "asof_age_sec"})
        for forbidden in ("market_scale", "market_factor", "account_scale",
                          "equity_drawdown", "window_stop_losses"):
            self.assertNotIn(forbidden, hr.T_MACRO_MARKET_FIELDS)

    def test_account_risk_changes_are_runtime_source_and_by_source_stays_five_keys(self):
        self.assertEqual(hr._params_key_source("account_risk"), "runtime")
        diff = hr.params_diff(
            {"account_risk": {"equity_drawdown": 0.1}},
            {"account_risk": {"equity_drawdown": 0.2}})
        self.assertEqual(diff["changed_total"], 1)
        self.assertEqual(set(diff["changed_by_source"]),
                         {"base", "runtime", "live_rules", "sector", "buckets"})
        self.assertEqual(diff["changed_by_source"]["runtime"], 1)


if __name__ == "__main__":
    unittest.main()
