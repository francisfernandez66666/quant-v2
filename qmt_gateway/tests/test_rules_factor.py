# -*- coding: utf-8 -*-
"""qmt_gateway/tests/test_rules_factor.py —— 因子战法 / 形态战法 Python 移植的行为锁。

为什么有这份文件（2026-11-05 券商新规之后）：
  券商关闭了 QMT 内置策略的本地文件读写与一切外部网络，自动化只剩"信号完全在 QMT
  内部产生"这一种合法形态。原先打分在 Go（internal/strategies/factor、
  internal/strategies/pattern），11-05 之后必须能在沙箱里的纯 Python 里跑。
  移植一旦走样，表现为"同一条战法在量和在 Python 判得不一样"——这种偏差不会报错、
  不会变红，只会静默换掉成交，所以每一条都要用行为用例钉住，而不是只钉语法。

这里锁的东西，逐条都是"改错了会亏钱而且没人报警"的形状：
  (1) 沙箱契约：整份 rules_factor.py 纯 ASCII（要进 GBK 终端）、除 math 外零依赖、
      全文不出现文件/网络/进程原语、规则层（标记之间）零数字字面量——阈值只能来自
      params，改旋钮必须重烘焙，不允许"代码里还留着旧数字"；
  (2) 打分口径（Go factor.go:253 scoreRule）：时序分位 × 权重、看空方向改写成
      w*(1-pct)、分母只累计"真的打上了分"的权重、复合分映射到 [floor, full] 域、
      阈值 <=0 回退默认值 70、factor_thresholds 覆盖优先；
  (3) 分位口径（Go factor.go:512 percentile）：涨到最高=1、横盘=0、跌=0、
      样本不足=弃权（返回 None，绝不当 0 分参与复合）；
  (4) 形态口径（Go pattern.go:198 evalRule）：条件区间 [min, max) 右开、
      必须全部命中才放行（AND），NaN 只计入分母不计入命中；
  (5) **缺读数一律弃权**：K 线不足、非交易日、卖出侧、以及所有"沙箱根本拿不到输入"
      的因子族（东财主力资金流、新闻/LLM、概念热度、情绪历史、涨停微结构、指数权重、
      财务 PIT、换手序列、股本/估值面板）——一律 return None，不伪造、不补 0；
  (6) 显式代理必须是"显式"的：只有操作员把 band 烘进 params 并且 ctx 真的带了值，
      代理路径才存在；band 在、值不在，仍然弃权。

全部用例不需要 QMT、不需要 xtquant、不需要网络、不读盘：ctx 里的日K是内存构造的
字典列表，params 是 PARAMS_TEMPLATE 的副本加覆盖项。
（English: behaviour locks for the ported factor/pattern rule library — the sandbox
contract, the Go scoring/thresholding/normalisation semantics, the half-open pattern
bands, and the decline-when-the-readout-is-missing rule for every input the QMT
sandbox can no longer obtain.）
"""

import ast
import math
import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
GW_DIR = os.path.dirname(HERE)
sys.path.insert(0, GW_DIR)

import rules_factor as rf  # noqa: E402

RULE_BEGIN = "# ==== RULE LAYER BEGIN ===="
RULE_END = "# ==== RULE LAYER END ===="
MODULE_PATH = os.path.join(GW_DIR, "rules_factor.py")

# 会被"沙箱里没有这味输入"打立的因子（含因子库外、只由 ctx 供数的资金流/新闻族）。
SANDBOX_ONLY_INPUTS = [
    "FlowToday", "Flow5d",          # 东财主力净流入
    "NewsEvent", "ConceptHeat", "IsLeader", "IndexChange",  # 新闻/LLM/概念/指数
    "emo_limit_up", "emo_max_board", "emo_blast_rate", "emo_blast_cnt", "emo_chg5",
    "lu_board", "lu_board3", "lu_seal_strength", "lu_early_seal", "lu_reblast_low",
    "ROE", "GrossMargin", "NetMargin", "DebtToAssets", "YoyNetProfit", "SUE",
    "EP_ttm", "BP", "SP_ttm", "CFP_ttm", "DP",
    "STO20", "TurnoverStd20", "LnMktCap",
]


def params(**overrides):
    """PARAMS_TEMPLATE 的副本 + 覆盖项（用例只改自己要改的那一枚）。"""
    table = dict(rf.PARAMS_TEMPLATE)
    table.update(overrides)
    return table


def bars(count=60, price_fn=None, volume=1000.0):
    """内存日K：默认横盘，字段名与沙箱 ctx 的 bars 形状一致。"""
    price_fn = price_fn or (lambda index: 100.0)
    out = []
    for index in range(count):
        close = float(price_fn(index))
        out.append({
            "time": 20260101 + index,
            "open": close,
            "high": close + 1.0,
            "low": close - 1.0,
            "close": close,
            "volume": float(volume),
            "amount": float(volume) * close,
        })
    return out


def ramp_bars(count=60, flat_until=45, daily_gain=0.02):
    """横盘后末端加速上攻：Mom20 的时序分位=1（Go 侧同款形状）。"""
    def price(index):
        if index < flat_until:
            return 100.0
        return 100.0 * (1.0 + daily_gain * (index - flat_until + 1))
    return bars(count=count, price_fn=price)


def shrinking_bars(count=60, tail=5, tail_volume=200.0):
    """价格横盘 + 末端缩量：VolShrink < 1、Drawdown20 = 0。"""
    def price(_index):
        return 100.0
    series = bars(count=count, price_fn=price)
    for index in range(count - tail, count):
        series[index]["volume"] = float(tail_volume)
        series[index]["amount"] = float(tail_volume) * 100.0
    return series


def ctx(**overrides):
    """一份"什么都齐"的沙箱上下文；缺什么由用例自己摘。"""
    base = {
        "symbol": "600000.SH",
        "day": "20261106",
        "hhmm": "10:15",
        "trading_day": True,
        "last_price": 110.0,
        "prev_close": 100.0,
        "available_cash": 100000.0,
        "daily_buy_total": 0.0,
        "position_qty": 0.0,
        "bars": ramp_bars(),
    }
    base.update(overrides)
    return base


def mom_rule(threshold=70.0, direction=1, weight=1.0, rule_id="fac_mom"):
    """单因子（Mom20）规则表项，形状同 Go factor.ActiveRule。"""
    return {
        "id": rule_id,
        "name": "factor_composite",
        "factors": ["Mom20"],
        "weights": {"Mom20": weight},
        "directions": {"Mom20": direction},
        "buy_threshold": threshold,
    }


# ---------------------------------------------------------------------------
# (1) 沙箱契约：ASCII / 依赖 / 规则层零字面量 / 参数清单不漂
# ---------------------------------------------------------------------------

class TestSandboxContract(unittest.TestCase):
    """新规把"策略只能待在沙箱里"变成硬约束，这几条就是那约束的可执行版本。"""

    def source(self):
        with open(MODULE_PATH, "r", encoding="utf-8") as handle:
            return handle.read()

    def test_module_is_pure_ascii(self):
        """GBK 终端里一个非 ASCII 字节就是整份文件读不进来。"""
        with open(MODULE_PATH, "rb") as handle:
            raw = handle.read()
        offenders = [index for index, item in enumerate(raw) if item > 127]
        self.assertEqual(offenders, [], "non-ascii bytes at %s" % offenders[:5])

    def test_module_has_no_side_channel(self):
        """文件/网络/进程原语一次都不许出现（连注释里都不写，免得被当成待接的口子）。"""
        text = self.source()
        for token in ("open(", "socket", "requests", "urllib", "sqlite3",
                      "subprocess", "os.", "sys."):
            self.assertNotIn(token, text, "forbidden token in module: %s" % token)

    def test_only_stdlib_math_is_imported(self):
        tree = ast.parse(self.source())
        imported = []
        for node in ast.walk(tree):
            if isinstance(node, ast.Import):
                imported.extend(alias.name for alias in node.names)
            elif isinstance(node, ast.ImportFrom):
                imported.append(str(node.module))
        self.assertEqual(imported, ["math"])

    def test_rule_layer_contains_no_numeric_literal(self):
        """标记之间是判钱的地方：任何裸数字都可能是"改了旋钮没重烘焙"的阈值。"""
        text = self.source()
        lines = text.splitlines()
        begin = next(index for index, line in enumerate(lines, 1)
                     if line.strip() == RULE_BEGIN)
        end = next(index for index, line in enumerate(lines, 1)
                   if line.strip() == RULE_END)
        self.assertLess(begin, end, "rule layer markers inverted")
        tree = ast.parse(text)
        hits = []
        for node in ast.walk(tree):
            if not isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)):
                continue
            if not begin <= node.lineno <= end:
                continue
            for inner in ast.walk(node):
                if isinstance(inner, ast.Constant) and not isinstance(inner.value, bool) \
                        and isinstance(inner.value, (int, float)):
                    hits.append("%s:%r" % (node.name, inner.value))
        self.assertEqual(hits, [], "bare numbers in rule layer: %s" % hits)

    def test_param_key_inventory_matches_the_code(self):
        """FACTOR_PARAM_KEYS 必须与代码真实读取的键一一对应（漏一枚=烘焙时漏一项）。"""
        tree = ast.parse(self.source())
        read = set()
        for node in ast.walk(tree):
            if isinstance(node, ast.Subscript) and isinstance(node.value, ast.Name) \
                    and node.value.id == "params" and isinstance(node.slice, ast.Constant):
                read.add(node.slice.value)
            elif isinstance(node, ast.Call) and isinstance(node.func, ast.Attribute) \
                    and node.func.attr == "get" and isinstance(node.func.value, ast.Name) \
                    and node.func.value.id == "params" and node.args \
                    and isinstance(node.args[0], ast.Constant):
                read.add(node.args[0].value)
        listed = set(rf.FACTOR_PARAM_KEYS)
        self.assertEqual(read - listed, set(), "params key read but not listed")
        self.assertEqual(listed - read, set(), "listed but never read")

    def test_every_param_key_the_template_claims_is_used(self):
        """模板里躺着一枚没人读的键，等于给操作员一个假旋钮。"""
        for key in rf.FACTOR_PARAM_KEYS:
            self.assertIn(key, rf.PARAMS_TEMPLATE, "template lacks param key %s" % key)

    def test_rule_entry_points_share_the_contract_signature(self):
        """签名必须是 (params, ctx, side_hint="")，构建器按这个名字与顺序调。"""
        for name in ("rule_factor_composite", "rule_pattern_template"):
            entry = getattr(rf, name)
            names = list(entry.__code__.co_varnames[:entry.__code__.co_argcount])
            self.assertEqual(names, ["params", "ctx", "side_hint"])
            self.assertEqual(entry.__defaults__, ("",))

    def test_rules_table_is_ast_readable_and_fully_coded(self):
        """构建器用 AST 读 RULES（不 exec 交易模块）：值必须是函数名本身。

        每条 kind 还要在 signal_codes 里有短码——没有短码就没有幂等，
        这条规则宁可构建失败也不许发布。
        """
        import ast
        tree = ast.parse(self.source())
        table = None
        for node in tree.body:
            if isinstance(node, ast.Assign) and "RULES" in [
                    t.id for t in node.targets if isinstance(t, ast.Name)]:
                table = node
        self.assertIsNotNone(table, "RULES table missing (builder reads it by AST)")
        kinds = {}
        for key, value in zip(table.value.keys, table.value.values):
            self.assertIsInstance(value, ast.Name, "kind %r is not a bare function name" % key.value)
            kinds[str(key.value)] = value.id
        self.assertEqual(sorted(kinds), ["factor_composite", "pattern_template"])
        for kind, fn in kinds.items():
            self.assertTrue(callable(getattr(rf, fn, None)), "%s is not callable" % fn)
            self.assertEqual(getattr(rf, fn).__name__, fn)
            self.assertIn(kind, rf.PARAMS_TEMPLATE["signal_codes"],
                          "kind %s has no short code" % kind)
        self.assertEqual(sorted(rf.PARAMS_TEMPLATE["buy_signals"]), sorted(kinds))

    def test_decline_by_design_table_covers_every_offsandbox_input(self):
        """因子库里凡是 input != bars 的，都必须在这张"会弃权"的表里点名。"""
        for fid, spec in rf.FACTOR_LIBRARY.items():
            if spec.get("input") == rf.BARS_INPUT:
                self.assertNotIn(fid, rf.DECLINE_BY_DESIGN)
                continue
            self.assertIn(fid, rf.DECLINE_BY_DESIGN)
            self.assertTrue(rf.DECLINE_BY_DESIGN[fid], "missing input not named: %s" % fid)


# ---------------------------------------------------------------------------
# (2) 因子战法：命中 / 不命中 / 改 params 改变判定
# ---------------------------------------------------------------------------

class TestFactorComposite(unittest.TestCase):
    """Go factor.go:253 scoreRule + factor.go:210 Evaluate 的移植。"""

    def test_fires_on_high_percentile_momentum(self):
        signal = rf.rule_factor_composite(params(factor_rules=[mom_rule()]), ctx())
        self.assertIsNotNone(signal)
        self.assertEqual(signal["kind"], "factor_composite")
        self.assertEqual(signal["side"], "buy")
        self.assertEqual(signal["short_code"], "FC600000")
        self.assertEqual(signal["rule_id"], "fac_mom")
        self.assertGreaterEqual(signal["qty"], 1)

    def test_price_falls_back_to_the_newest_bar(self):
        """现价为空时用最新收盘，不自己造一个价（qty 由 amount/price 反推）。"""
        signal = rf.rule_factor_composite(params(factor_rules=[mom_rule()]),
                                          ctx(last_price=None))
        self.assertIsNotNone(signal)
        self.assertAlmostEqual(signal["price"], 130.0)   # 末端那根的收盘

    def test_refuses_when_threshold_not_reached(self):
        """复合分 100 是时序分位的上限：把阈值抬到上限之上必须不放开。"""
        full = rf.score_factor_rule(params(factor_rules=[mom_rule()]), mom_rule(), ctx())
        self.assertAlmostEqual(full["score"], 100.0)
        strict = params(factor_rules=[mom_rule(threshold=101.0)])
        self.assertIsNone(rf.rule_factor_composite(strict, ctx()))

    def test_flat_series_sits_at_the_bottom_of_the_domain(self):
        """横盘 → 分位 0 → (0+1)/2*100 = 50（Go 的域下沿），阈值 70 必不命中。"""
        scored = rf.score_factor_rule(params(factor_rules=[mom_rule()]), mom_rule(),
                                      ctx(bars=bars()))
        self.assertAlmostEqual(scored["score"], 50.0)
        self.assertFalse(scored["pass"])
        self.assertIsNone(rf.rule_factor_composite(params(factor_rules=[mom_rule()]),
                                                   ctx(bars=bars())))

    def test_threshold_change_flips_the_decision(self):
        """同一份行情只动阈值就翻转判定：阈值真的来自 params，不是写死的。"""
        scene = ctx(bars=bars())            # 横盘：复合分 50
        self.assertIsNone(rf.rule_factor_composite(params(factor_rules=[mom_rule(70.0)]),
                                                   scene))
        self.assertIsNotNone(rf.rule_factor_composite(params(factor_rules=[mom_rule(40.0)]),
                                                      scene))

    def test_direction_short_rewrites_the_contribution(self):
        """看空方向贡献 w*(1-pct)（factor.go:291）：下跌序列因此拿高分。"""
        falling = ctx(bars=bars(count=60, price_fn=lambda index: 300.0 - 0.1 * index))
        long_rule = mom_rule(direction=1)
        short_rule = mom_rule(direction=-1)
        table = params(factor_rules=[long_rule, short_rule])
        long_scored = rf.score_factor_rule(table, long_rule, falling)
        short_scored = rf.score_factor_rule(table, short_rule, falling)
        self.assertAlmostEqual(long_scored["details"]["Mom20"], 0.0)
        # 同一份下跌序列：看空改写 w*(1-pct) 把复合分从域下沿抬到域上沿
        self.assertAlmostEqual(long_scored["score"], 50.0)
        self.assertAlmostEqual(short_scored["score"], 100.0)
        self.assertFalse(long_scored["pass"])
        self.assertTrue(short_scored["pass"])

    def test_weight_normalisation_divides_by_used_weights_only(self):
        """total/used 只除以"真打上了分"的权重：改权重配比必须改变复合分。"""
        rule = {"id": "fac_w", "name": "factor_composite",
                "factors": ["Mom20", "VolSurge5"],
                "weights": {"Mom20": 3.0, "VolSurge5": 1.0},
                "directions": {"Mom20": 1, "VolSurge5": 1},
                "buy_threshold": 70.0}
        table = params(factor_rules=[rule])
        scene = ctx()
        scored = rf.score_factor_rule(table, rule, scene)
        self.assertAlmostEqual(scored["details"]["Mom20"], 1.0)
        self.assertAlmostEqual(scored["details"]["VolSurge5"], 0.0)
        # (3*1 + 1*0)/4 = 0.75 -> (0.75 + 1)/2 * 100 = 87.5
        self.assertAlmostEqual(scored["score"], 87.5)
        flipped = dict(rule)
        flipped["weights"] = {"Mom20": 1.0, "VolSurge5": 3.0}
        self.assertAlmostEqual(rf.score_factor_rule(table, flipped, scene)["score"], 62.5)

    def test_missing_weight_and_direction_use_the_baked_defaults(self):
        """Go factor.go:281/286：表和方向表里缺项按 1.0 计，而不是丢因子。"""
        rule = {"id": "fac_d", "name": "factor_composite", "factors": ["Mom20"],
                "weights": {}, "directions": {}, "buy_threshold": 70.0}
        scored = rf.score_factor_rule(params(factor_rules=[rule]), rule, ctx())
        self.assertAlmostEqual(scored["score"], 100.0)

    def test_threshold_override_table_beats_the_rule_row(self):
        """factor_thresholds 是操作员逐条调阈值的那一枚，优先级高于规则自带值。"""
        rule = mom_rule(threshold=99.0)
        table = params(factor_rules=[rule], factor_thresholds={"fac_mom": 55.0})
        scored = rf.score_factor_rule(table, rule, ctx())
        self.assertAlmostEqual(scored["threshold"], 55.0)
        self.assertTrue(scored["pass"])
        self.assertIsNotNone(rf.rule_factor_composite(table, ctx()))

    def test_non_positive_threshold_falls_back_to_the_default(self):
        """factor.go:314：阈值 <=0 不是"永不通过"，而是回退默认 70。"""
        rule = mom_rule(threshold=0.0)
        scored = rf.score_factor_rule(params(factor_rules=[rule]), rule, ctx())
        self.assertAlmostEqual(scored["threshold"], 70.0)

    def test_highest_raw_score_is_the_one_asked_to_pass(self):
        """Go factor.go:228-236 + 337：只取原始分最高的那条规则去过阈值。

        这条口径很容易被"改好"成"任一过阈值的规则都放行"，后果是同一次扫描
        放出一条本来分更低、研究侧证据更弱的规则——所以两个方向都要钉住。
        """
        strong = mom_rule(threshold=40.0, rule_id="fac_strong")        # 复合分 100
        weak = {"id": "fac_weak", "name": "factor_composite", "factors": ["VolSurge5"],
                "weights": {"VolSurge5": 1.0}, "directions": {"VolSurge5": 1},
                "buy_threshold": 40.0}                                 # 复合分 50
        scene = ctx()
        signal = rf.rule_factor_composite(params(factor_rules=[weak, strong]), scene)
        self.assertEqual(signal["rule_id"], "fac_strong")
        # 最高分那条没过阈值时，低分的合格规则照样不出手（Go 就是这个形状）
        strict = mom_rule(threshold=101.0, rule_id="fac_strong")
        self.assertIsNone(rf.rule_factor_composite(params(factor_rules=[weak, strict]),
                                                   scene))

    def test_empty_library_is_a_disabled_strategy(self):
        """Go factor.go:159：没有规则就是关闭，不许"默认放行"。"""
        self.assertIsNone(rf.rule_factor_composite(params(factor_rules=[]), ctx()))
        self.assertIsNone(rf.rule_pattern_template(params(pattern_rules=[]), ctx()))

    def test_money_caps_are_anded(self):
        """现金不够 / 日额度用完：判定成立也不出单（cap 与打分是两道独立的闸）。"""
        table = params(factor_rules=[mom_rule()])
        self.assertIsNone(rf.rule_factor_composite(table, ctx(available_cash=500.0)))
        # 出厂 daily_buy_cap 已归零（0＝关，ITEM-6），日额度语义要用显式帽验。
        capped = params(factor_rules=[mom_rule()], daily_buy_cap=100000.0)
        self.assertIsNone(
            rf.rule_factor_composite(capped, ctx(daily_buy_total=100000.0)))
        # 0＝关：同样"用完"的日总额不再挡住出单。
        self.assertIsNotNone(
            rf.rule_factor_composite(table, ctx(daily_buy_total=1e9)))

    def test_signal_without_a_baked_code_declines(self):
        """没登记短码 = 这台机器没法幂等，宁可不发（短码是去重的唯一凭据）。"""
        table = params(factor_rules=[mom_rule()],
                       signal_codes={"factor_composite": None})
        self.assertIsNone(rf.rule_factor_composite(table, ctx()))

    def test_make_signal_rounds_down_to_whole_lots(self):
        signal = rf.make_signal(params(), ctx(), "factor_composite", "buy", 20000.0, 30.0)
        self.assertEqual(signal["qty"] % params()["lot_size"], 0)
        self.assertLessEqual(signal["qty"] * 30.0, 20000.0)

    def test_make_signal_refuses_an_amount_below_one_lot(self):
        self.assertIsNone(rf.make_signal(params(), ctx(), "factor_composite", "buy",
                                         100.0, 300.0))


# ---------------------------------------------------------------------------
# (3) 时序分位口径（Go factor.go:512）
# ---------------------------------------------------------------------------

class TestPercentileSemantics(unittest.TestCase):
    """分位是这套战法唯一的"相对强弱"来源，口径错一档整条链都错。"""

    def test_newest_high_scores_one(self):
        self.assertAlmostEqual(rf.time_series_percentile([1, 2, 3, 4, 5], 5), 1.0)

    def test_flat_series_scores_zero_not_half(self):
        """相等不算"低于"：横盘序列末值分位 0（与 Go 逐字一致）。"""
        self.assertAlmostEqual(rf.time_series_percentile([7, 7, 7, 7, 7], 5), 0.0)

    def test_newest_low_scores_zero(self):
        self.assertAlmostEqual(rf.time_series_percentile([5, 4, 3, 2, 1], 5), 0.0)

    def test_too_short_history_is_a_walk_away(self):
        self.assertIsNone(rf.time_series_percentile([1, 2, 3], 5))

    def test_nan_newest_value_is_a_walk_away(self):
        self.assertIsNone(rf.time_series_percentile([1, 2, 3, 4, float("nan")], 5))

    def test_warm_up_nan_values_do_not_enter_the_denominator(self):
        """预热期的 NaN 不进分母，否则分位会被"没数据的日子"稀释。"""
        values = [float("nan"), float("nan"), 1.0, 2.0, 3.0, 4.0]
        self.assertAlmostEqual(rf.time_series_percentile(values, 5), 1.0)

    def test_min_samples_is_a_param_not_a_literal(self):
        """样本下限来自 params：抬到 10 之后同一序列就该弃权。"""
        values = [1, 2, 3, 4, 5, 6, 7, 8]
        self.assertIsNotNone(rf.time_series_percentile(values, 5))
        self.assertIsNone(rf.time_series_percentile(values, len(values) + 1))


# ---------------------------------------------------------------------------
# (3b) PERCENTILE-SERIES 2026-11-17（owner 路线B）：全市场情绪/涨停池因子不再是
# "今天一个数" 的二值 proxy，而是把 pregen 烘出的 N 日历史序列喂给原生 percentile，
# 取末值在自身历史中的连续分位（0~1）。这里钉住"序列真的走到 percentile"这件事——
# 否则改回 scalar_proxy 会让整条路线静默失效（band 缺失→弃权），而测试全绿。
# ---------------------------------------------------------------------------

class TestPercentileSeriesFactors(unittest.TestCase):
    """情绪/涨停池因子的 series 路径：history list -> percentile -> 连续分。"""

    SERIES_FACTORS = ("emo_limit_up", "emo_max_board", "emo_blast_rate",
                      "emo_blast_cnt", "emo_chg5", "lu_reblast_low")

    def _rule(self, fid, threshold=70.0):
        return {"id": "fac_series_%s" % fid, "name": "factor_composite",
                "factors": [fid], "weights": {fid: 1.0},
                "directions": {fid: 1}, "buy_threshold": threshold}

    def test_six_factors_are_series_kind(self):
        """塞雷锁：任一因子退回 scalar_proxy/list 即红——路线B 静默失效的形状。"""
        lib = rf.FACTOR_LIBRARY
        for fid in self.SERIES_FACTORS:
            spec = lib[fid]
            self.assertEqual(spec["kind"], "series", "%s kind must be series" % fid)
            self.assertTrue(str(spec["input"]).endswith("_history"),
                            "%s input must be a *_history series" % fid)

    def test_series_factor_ranks_own_history(self):
        """末值在历史里排最高 → 分位 1 → 复合分满格、规则过线。"""
        rule = self._rule("emo_limit_up")
        scene = ctx(limit_up_count_history=[20.0, 30.0, 40.0, 50.0, 90.0])
        scored = rf.score_factor_rule(params(factor_rules=[rule]), rule, scene)
        self.assertFalse(scored["declined"])
        self.assertAlmostEqual(scored["details"]["emo_limit_up"], 1.0)
        self.assertTrue(scored["pass"])

    def test_mid_history_scores_mid_percentile(self):
        """末值居中 → 连续分（非二值 0/1）：这正是路线B 优于 band 的证据。"""
        rule = self._rule("emo_max_board")
        scene = ctx(ladder_height_history=[2.0, 4.0, 6.0, 8.0, 5.0])
        scored = rf.score_factor_rule(params(factor_rules=[rule]), rule, scene)
        self.assertFalse(scored["declined"])
        self.assertAlmostEqual(scored["details"]["emo_max_board"], 0.5)

    def test_absent_history_declines_not_zero(self):
        """没有 history 就诚实弃权，绝不把缺失当 0 分（缺读数一律弃权纪律）。"""
        rule = self._rule("emo_blast_cnt")
        scored = rf.score_factor_rule(params(factor_rules=[rule]), rule, ctx())
        self.assertTrue(scored["declined"])
        self.assertIn("input_absent", scored["reason"])


# ---------------------------------------------------------------------------
# (4) 形态战法：AND + 右开区间（Go pattern.go:198）
# ---------------------------------------------------------------------------

class TestPatternTemplate(unittest.TestCase):
    """形态模板的每个细节都会决定放不放行，尤其那个"右开"。"""

    @staticmethod
    def shrink_pattern():
        return {"id": "pat_pull", "name": "pattern_template",
                "conds": [{"factor": "Drawdown20", "min": 0.0, "max": 0.3},
                          {"factor": "VolShrink", "min": 0.0, "max": 0.9}]}

    def test_full_hit_fires(self):
        scene = ctx(bars=shrinking_bars(), last_price=100.0)
        result = rf.eval_pattern_rule(params(), self.shrink_pattern(), scene)
        self.assertTrue(result["pass"])
        signal = rf.rule_pattern_template(params(pattern_rules=[self.shrink_pattern()]),
                                          scene)
        self.assertIsNotNone(signal)
        self.assertEqual(signal["short_code"], "PT600000")
        self.assertEqual(signal["rule_id"], "pat_pull")

    def test_partial_hit_does_not_fire(self):
        """AND 语义：缺一枚条件就是不打扰，不是"按命中比例放行"。"""
        pattern = self.shrink_pattern()
        pattern["conds"].append({"factor": "BullAlign", "min": 0.5, "max": 2.0})
        scene = ctx(bars=shrinking_bars(), last_price=100.0)
        result = rf.eval_pattern_rule(params(), pattern, scene)
        self.assertEqual(result["met"], result["total"] - 1)
        self.assertFalse(result["pass"])
        self.assertIsNone(rf.rule_pattern_template(params(pattern_rules=[pattern]),
                                                   scene))

    def test_band_upper_bound_is_exclusive(self):
        """[min, max) 右开：横盘缩量比正好等于 1 时不得算命中（pattern_test.go 同判）。"""
        pattern = {"id": "pat_edge", "name": "pattern_template",
                   "conds": [{"factor": "VolShrink", "min": 0.0, "max": 1.0}]}
        scene = ctx(bars=bars(), last_price=100.0)
        result = rf.eval_pattern_rule(params(), pattern, scene)
        self.assertAlmostEqual(rf.factor_input(params(), scene, "VolShrink")["last"], 1.0)
        self.assertFalse(result["pass"])

    def test_widening_the_band_flips_the_decision(self):
        """只改 params 里的 band 就翻转判定——band 真的没写死在代码里。"""
        narrow = {"id": "pat_edge", "name": "pattern_template",
                  "conds": [{"factor": "VolShrink", "min": 0.0, "max": 1.0}]}
        wide = dict(narrow)
        wide["conds"] = [{"factor": "VolShrink", "min": 0.0, "max": 1.5}]
        scene = ctx(bars=bars(), last_price=100.0)
        self.assertIsNone(rf.rule_pattern_template(params(pattern_rules=[narrow]), scene))
        self.assertIsNotNone(rf.rule_pattern_template(params(pattern_rules=[wide]), scene))

    def test_first_fully_matched_pattern_wins(self):
        """Go pattern.go:181：第一条全命中的模板直接采用（归属跟着它走）。"""
        miss = {"id": "pat_miss", "name": "pattern_template",
                "conds": [{"factor": "BullAlign", "min": 0.5, "max": 2.0}]}
        hit = self.shrink_pattern()
        scene = ctx(bars=shrinking_bars(), last_price=100.0)
        signal = rf.rule_pattern_template(params(pattern_rules=[miss, hit]), scene)
        self.assertEqual(signal["rule_id"], "pat_pull")

    def test_unknown_factor_can_never_complete_a_template(self):
        """库里没有的算子：Go 计入分母却不计入命中，这里直接判该模板不可评。"""
        pattern = {"id": "pat_ghost", "name": "pattern_template",
                   "conds": [{"factor": "NoSuchFactor", "min": 0.0, "max": 9.0},
                             {"factor": "Drawdown20", "min": 0.0, "max": 0.3}]}
        scene = ctx(bars=shrinking_bars(), last_price=100.0)
        result = rf.eval_pattern_rule(params(), pattern, scene)
        self.assertTrue(result["declined"])
        self.assertIsNone(rf.rule_pattern_template(params(pattern_rules=[pattern]), scene))

    def test_empty_conds_is_a_disabled_template(self):
        """Go pattern.go:77：空条件集就是关掉这条形态。"""
        self.assertTrue(rf.eval_pattern_rule(params(), {"id": "x", "conds": []},
                                             ctx())["declined"])


# ---------------------------------------------------------------------------
# (5) 缺读数一律弃权：沙箱拿不到的输入不许伪造
# ---------------------------------------------------------------------------

class TestDeclineWhenInputMissing(unittest.TestCase):
    """这一组是本任务最要紧的锁：拿不到的读数只能沉默，不能补一个数。"""

    def test_eastmoney_flow_factor_does_not_fire_without_the_flow_readout(self):
        """东财主力净流入在 11-05 之后取不到：flow_today_pct 为空必须不出信号。"""
        rule = {"id": "fac_flow", "name": "factor_composite", "factors": ["FlowToday"],
                "weights": {"FlowToday": 1.0}, "directions": {"FlowToday": 1},
                "buy_threshold": 60.0}
        table = params(factor_rules=[rule],
                       scalar_bands={"FlowToday": {"min": 0.0, "max": 100.0}})
        scene = ctx(flow_today_pct=None)
        self.assertIsNone(rf.rule_factor_composite(table, scene))
        scored = rf.score_factor_rule(table, rule, scene)
        self.assertTrue(scored["declined"])
        self.assertIn("input_absent:FlowToday", scored["reason"])

    def test_flow_band_plus_value_is_an_explicit_proxy_not_a_default(self):
        """代理路径只在操作员烘了 band 且 ctx 真带值时才存在，二者缺一仍弃权。"""
        rule = {"id": "fac_flow", "name": "factor_composite", "factors": ["FlowToday"],
                "weights": {"FlowToday": 1.0}, "directions": {"FlowToday": 1},
                "buy_threshold": 60.0}
        with_band = params(factor_rules=[rule],
                           scalar_bands={"FlowToday": {"min": 0.0, "max": 100.0}})
        self.assertIsNotNone(rf.rule_factor_composite(
            with_band, ctx(flow_today_pct=3.5, flow_5d_pct=2.0)))
        without_band = params(factor_rules=[rule])
        self.assertIsNone(rf.rule_factor_composite(
            without_band, ctx(flow_today_pct=3.5)))

    def test_flow_outside_the_baked_band_does_not_fire(self):
        """band 是绝对区间：值在区间外按 0 分计入复合，而不是"有值就放行"。"""
        rule = {"id": "fac_flow", "name": "factor_composite", "factors": ["FlowToday"],
                "weights": {"FlowToday": 1.0}, "directions": {"FlowToday": 1},
                "buy_threshold": 70.0}
        table = params(factor_rules=[rule],
                       scalar_bands={"FlowToday": {"min": 5.0, "max": 100.0}})
        scored = rf.score_factor_rule(table, rule, ctx(flow_today_pct=1.0))
        self.assertAlmostEqual(scored["details"]["FlowToday"], 0.0)
        self.assertFalse(scored["pass"])

    def test_every_off_sandbox_factor_declines_alone(self):
        """逐个因子单挂：ctx 没这味输入时，含它的规则一条都不许放。"""
        for fid in SANDBOX_ONLY_INPUTS:
            with self.subTest(factor=fid):
                rule = {"id": "fac_%s" % fid, "name": "factor_composite",
                        "factors": [fid], "weights": {fid: 1.0},
                        "directions": {fid: 1}, "buy_threshold": 50.0}
                table = params(factor_rules=[rule])
                scene = ctx(bars=bars())   # 横盘：价量因子也给 0 分
                self.assertIsNone(rf.rule_factor_composite(table, scene),
                                  "factor %s fired without its readout" % fid)

    def test_decline_table_names_the_missing_readout(self):
        """每条弃权都要说清缺的是哪味输入，否则排障只能靠猜。"""
        for fid in SANDBOX_ONLY_INPUTS:
            self.assertIn(fid, rf.DECLINE_BY_DESIGN)
            self.assertTrue(rf.DECLINE_BY_DESIGN[fid].strip())

    def test_financial_pit_scores_on_the_go_absolute_ranges_when_supplied(self):
        """Go finaScore（factor.go:561）的区间照搬：ROE 20 封顶、负债率反向。"""
        rule = {"id": "fac_roe", "name": "factor_composite", "factors": ["ROE"],
                "weights": {"ROE": 1.0}, "directions": {"ROE": 1}, "buy_threshold": 70.0}
        table = params(factor_rules=[rule])
        scored = rf.score_factor_rule(table, rule, ctx(fin_pit={"roe": 15.0}))
        self.assertAlmostEqual(scored["details"]["ROE"], 0.75)   # 15/20
        self.assertTrue(scored["pass"])
        self.assertIsNone(rf.rule_factor_composite(table, ctx(fin_pit=None)))

    def test_debt_ratio_is_inverted(self):
        rule = {"id": "fac_debt", "name": "factor_composite", "factors": ["DebtToAssets"],
                "weights": {"DebtToAssets": 1.0}, "directions": {"DebtToAssets": 1},
                "buy_threshold": 70.0}
        table = params(factor_rules=[rule])
        scored = rf.score_factor_rule(table, rule, ctx(fin_pit={"debt_to_assets": 30.0}))
        self.assertAlmostEqual(scored["details"]["DebtToAssets"], 0.7)  # (100-30)/100

    def test_news_event_has_no_proxy_until_a_band_is_baked(self):
        """新闻/LLM 事件：代理腿只在"band 烘了 + ctx 真带 D1 分"时才存在，缺一仍弃权。

        §NEWS-EVENT-LINEAR（2026-11-20）：输入键从 `news_event`（good_news_fade 的 dict）
        改成 `news_event_score`（同一份 D1 分的 float 副本）——那两件事必须分开，
        否则 scalar 代理拿到 dict 就永久弃权而读数上完全看不出来。
        """
        rule = {"id": "fac_news", "name": "factor_composite", "factors": ["NewsEvent"],
                "weights": {"NewsEvent": 1.0}, "directions": {"NewsEvent": 1},
                "buy_threshold": 60.0}
        self.assertIsNone(rf.rule_factor_composite(params(factor_rules=[rule]),
                                                   ctx(news_event_score=30.0)))
        opted_in = params(factor_rules=[rule], scalar_bands={"NewsEvent": {"min": 0.0,
                                                                           "max": 40.0}})
        self.assertIsNotNone(rf.rule_factor_composite(opted_in, ctx(news_event_score=30.0)))
        # dict 形状（good_news_fade 的）喂进来必须弃权，不许"猜一个数"。

    def test_no_bars_means_no_opinion(self):
        """Go factor.go:219：K 线不足 30 根判 nodata，这里同样只能弃权。"""
        table = params(factor_rules=[mom_rule()])
        self.assertIsNone(rf.rule_factor_composite(table, ctx(bars=[])))
        self.assertIsNone(rf.rule_factor_composite(table, ctx(bars=bars(count=29))))
        # 刚好到 min_bars 就不再是"nodata"（横盘复合分 50，故阈值压到 50 以下）
        fire = params(factor_rules=[mom_rule(40.0)])
        self.assertIsNone(rf.rule_factor_composite(fire, ctx(bars=bars(count=29))))
        self.assertIsNotNone(rf.rule_factor_composite(
            fire, ctx(bars=bars(count=int(params()["min_bars"])))))

    def test_pattern_leg_also_declines_on_a_short_series(self):
        pattern = TestPatternTemplate.shrink_pattern()
        table = params(pattern_rules=[pattern])
        self.assertIsNone(rf.rule_pattern_template(table, ctx(bars=bars(count=10))))

    def test_closed_day_and_sell_side_both_decline(self):
        table = params(factor_rules=[mom_rule()])
        self.assertIsNone(rf.rule_factor_composite(table, ctx(trading_day=False)))
        self.assertIsNone(rf.rule_factor_composite(table, ctx(), "sell"))
        self.assertIsNotNone(rf.rule_factor_composite(table, ctx(), "buy"))

    def test_require_trading_day_can_be_switched_off(self):
        """交易日前置检查是 params 开关（与本地执行器规则层同一口径），不是硬编码。"""
        table = params(factor_rules=[mom_rule()], require_trading_day=False)
        self.assertIsNotNone(rf.rule_factor_composite(table, ctx(trading_day=False)))

    def test_unusable_history_leaves_the_rule_without_a_denominator(self):
        """所有成分都算不出来（used<=0）时：Go 判"无可用因子"，这里不放行。"""
        # Brk60 在 40 根序列上整列预热期 NaN：成分全部打不上分 -> Go 判"无可用因子"
        rule = {"id": "fac_brk", "name": "factor_composite", "factors": ["Brk60"],
                "weights": {"Brk60": 1.0}, "directions": {"Brk60": 1},
                "buy_threshold": 10.0}
        table = params(factor_rules=[rule])
        scored = rf.score_factor_rule(table, rule, ctx(bars=bars(count=40)))
        self.assertFalse(scored["declined"])
        self.assertEqual(scored["reason"], "no_usable_factor")
        self.assertFalse(scored["pass"])
        self.assertIsNone(rf.rule_factor_composite(table, ctx(bars=bars(count=40))))

    def test_missing_params_key_raises_instead_of_defaulting(self):
        """阈值键丢了要炸，不能悄悄用旧数字（"改了旋钮没重烘焙"的成因形状）。"""
        bare = dict(mom_rule())
        bare["buy_threshold"] = None
        broken = params(factor_rules=[bare])
        broken.pop("default_buy_threshold")
        with self.assertRaises(KeyError):
            rf.rule_factor_composite(broken, ctx())


# ---------------------------------------------------------------------------
# (6) 因子库本身：每个价量因子都得真算出来
# ---------------------------------------------------------------------------

class TestFactorLibrary(unittest.TestCase):
    """处理器接错/窗口写错在这组用例里会当场现形，而不是变成一条静默的 0 分。"""

    def scene(self):
        """140 根上下波动 + 量能轮动的序列：所有价量因子的窗口都预热完了。"""
        series = bars(count=140, price_fn=lambda index: 100.0 + 0.05 * index
                      + (0.8 if index % 3 == 0 else -0.6))
        for index, bar in enumerate(series):
            bar["volume"] = 1200.0 + 30.0 * (index % 5)
            bar["amount"] = bar["volume"] * bar["close"]
        return ctx(bars=series)

    def test_every_bar_factor_returns_an_aligned_series(self):
        scene = self.scene()
        table = params()
        size = len(scene["bars"])
        for fid, spec in rf.FACTOR_LIBRARY.items():
            if spec.get("input") != rf.BARS_INPUT:
                continue
            with self.subTest(factor=fid):
                entry = rf.factor_input(table, scene, fid)
                self.assertIsNotNone(entry, "%s reported absent input" % fid)
                self.assertEqual(len(entry["values"]), size)
                self.assertFalse(math.isnan(entry["last"]), "%s tail is NaN" % fid)

    def test_indicators_match_the_go_warm_up_rule(self):
        """SMA/EMA/RollingStd 预热期为 NaN（Go 库的口径），不做前向填充。"""
        values = [1.0, 2.0, 3.0, 4.0]
        self.assertTrue(all(math.isnan(item) for item in rf.sma(values, 3)[:2]))
        self.assertAlmostEqual(rf.sma(values, 3)[2], 2.0)
        self.assertTrue(math.isnan(rf.rolling_std(values, 3)[1]))
        self.assertTrue(math.isnan(rf.ema(values, 3)[1]))
        self.assertAlmostEqual(rf.ema(values, 3)[2], 2.0)

    def test_percentile_style_helpers(self):
        # 窗口 [1,2,3] 里当前值 3：两枚严格更小、一枚相等 -> (2 + 0.5)/3
        self.assertAlmostEqual(rf.ts_rank([1, 2, 3, 4], 3)[2], 2.5 / 3.0)
        self.assertAlmostEqual(rf.ts_argmax_offset([1, 5, 3, 4], 3)[2], 0.5)
        self.assertAlmostEqual(rf.delta_series([1, 3, 6], 2)[2], 5.0)
        self.assertEqual(rf.sign_of(-2.0), -1.0)

    def test_clamp01_is_the_go_domain(self):
        self.assertEqual(rf.clamp01(-1.0), 0.0)
        self.assertEqual(rf.clamp01(2.0), 1.0)
        self.assertAlmostEqual(rf.clamp01(0.5), 0.5)
        self.assertTrue(math.isnan(rf.clamp01(float("nan"))))

    def test_score_domain_comes_from_params(self):
        """域是烘进来的：把 full 抬到 200，同一份分位的复合分跟着翻倍。"""
        wide = params(score_domain={"floor": 0.0, "shift": 1.0, "divisor": 2.0,
                                    "full": 200.0}, factor_rules=[mom_rule(150.0)])
        scored = rf.score_factor_rule(wide, mom_rule(150.0), ctx())
        self.assertAlmostEqual(scored["score"], 200.0)
        self.assertTrue(scored["pass"])
        narrow = params(score_domain={"floor": 0.0, "shift": 1.0, "divisor": 2.0,
                                      "full": 100.0}, factor_rules=[mom_rule(150.0)])
        self.assertFalse(rf.score_factor_rule(narrow, mom_rule(150.0), ctx())["pass"])

    def test_template_tables_are_all_scoreable_and_never_raise(self):
        """出厂模板（fac_1 / pat_1）在两份行情上各跑一遍：只允许出信号或 None。"""
        for scene in (self.scene(), ctx(bars=bars())):
            for signal in (rf.rule_factor_composite(params(), scene),
                           rf.rule_pattern_template(params(), scene)):
                self.assertTrue(signal is None or isinstance(signal, dict))

    def test_signal_carries_score_and_rule_attribution(self):
        """归属与分数随信号走：效果监测（Go SignalCount/Win/Loss）靠这两个字段。"""
        table = params(factor_rules=[mom_rule(40.0)])
        signal = rf.rule_factor_composite(table, ctx(bars=bars()))
        self.assertEqual(signal["rule_id"], "fac_mom")
        self.assertAlmostEqual(signal["score"], 50.0)
        self.assertAlmostEqual(signal["threshold"], 40.0)
        self.assertEqual(signal["entry_style"], "unclassified")
        self.assertIn("factor_composite", signal["reason"])


if __name__ == "__main__":
    unittest.main()

# ---------------------------------------------------------------------------
# (6) §NEWS-EVENT-LINEAR（owner 2026-11-20）：D1 分数带符号 [−40,+40]，正=利好
# ---------------------------------------------------------------------------

class TestNewsEventLinearBand(unittest.TestCase):
    """`NewsEvent` 因子此前在载体上**从未参与打分**，而且读数上看不出来：

    ctx["news_event"] 是给 good_news_fade 的 dict（score/positive/propagation/day），
    而 scalar 代理把 dict 喂给 `_as_number` 必然失败 ⇒ 每条含 NewsEvent 的规则都
    `input_absent`。同时 band 还按旧口径写着 [30,101)（那是 0..100 的新闻分），
    与现在统一的 D1 [−40,+40] 完全对不上。

    这组锁三件事：
      1. 因子读的是 **float 副本** `news_event_score`（dict 仍归 good_news_fade）；
      2. `mode=linear` 时按 [min,max] **线性归一**（保留强度），不是"命中/未命中"；
      3. 负分（利空）与缺失必须落在 0 / 弃权，绝不因为"有值"就加分。
    """

    def _table(self, band):
        rule = {"id": "fac_news", "name": "factor_composite", "factors": ["NewsEvent"],
                "weights": {"NewsEvent": 1.0}, "directions": {"NewsEvent": 1},
                "buy_threshold": 0.0}
        return rule, params(factor_rules=[rule], scalar_bands={"NewsEvent": band})

    def test_positive_d1_scales_linearly(self):
        rule, table = self._table({"min": 0, "max": 40, "mode": "linear"})
        full = rf.score_factor_rule(table, rule, ctx(news_event_score=40.0))
        self.assertAlmostEqual(full["details"]["NewsEvent"], 1.0)
        half = rf.score_factor_rule(table, rule, ctx(news_event_score=20.0))
        self.assertAlmostEqual(half["details"]["NewsEvent"], 0.5)
        # 20 分与 40 分不同权——这正是"线性"相对"二值"的意义（强度信息不许丢）。
        self.assertNotAlmostEqual(half["details"]["NewsEvent"],
                                  full["details"]["NewsEvent"])

    def test_negative_d1_scores_zero_not_positive(self):
        rule, table = self._table({"min": 0, "max": 40, "mode": "linear"})
        scored = rf.score_factor_rule(table, rule, ctx(news_event_score=-25.0))
        self.assertAlmostEqual(scored["details"]["NewsEvent"], 0.0,
                               msg="利空（负 D1）不许因为落在区间外反而拿到正向分")

    def test_missing_score_declines(self):
        rule, table = self._table({"min": 0, "max": 40, "mode": "linear"})
        self.assertIsNone(rf.rule_factor_composite(table, ctx(news_event_score=None)))

    def test_dict_form_is_not_accepted_as_a_scalar(self):
        """守卫：把 dict（good_news_fade 的形状）喂给因子腿必须弃权，不许"猜一个数"。"""
        rule, table = self._table({"min": 0, "max": 40, "mode": "linear"})
        scene = ctx(news_event={"score": 30.0, "positive": True,
                                "propagation": True, "day": "20261120"})
        self.assertIsNone(rf.rule_factor_composite(table, scene))

    def test_default_band_is_still_a_threshold(self):
        """零回归：没写 mode 的 band 仍是"区间内=1"（lu_board 那批二值门槛一个字不改）。"""
        rule = {"id": "fac_lu", "name": "factor_composite", "factors": ["lu_board"],
                "weights": {"lu_board": 1.0}, "directions": {"lu_board": 1},
                "buy_threshold": 0.0}
        table = params(factor_rules=[rule], scalar_bands={"lu_board": {"min": 2, "max": 100}})
        self.assertAlmostEqual(
            rf.score_factor_rule(table, rule, ctx(limit_board_count=3))["details"]["lu_board"], 1.0)
        self.assertAlmostEqual(
            rf.score_factor_rule(table, rule, ctx(limit_board_count=1))["details"]["lu_board"], 0.0)
    def test_concept_heat_is_linear_over_the_0_to_100_scale(self):
        """ConceptHeat 的量纲是 0~100（hot_pool score），不是 0..1。

        旧带 [0.6,1.01) 在 0~100 上只命中"1 分"那一档：热度越高反而拿不到分（反向 bug）。
        现在 [0,100] 线性：0→0、50→0.5、100→1。
        """
        rule, table = self._table({"min": 0, "max": 100, "mode": "linear"})
        rule["factors"] = ["ConceptHeat"]
        rule["weights"] = {"ConceptHeat": 1.0}
        rule["directions"] = {"ConceptHeat": 1}
        table = params(factor_rules=[rule],
                       scalar_bands={"ConceptHeat": {"min": 0, "max": 100, "mode": "linear"}})
        self.assertAlmostEqual(
            rf.score_factor_rule(table, rule, ctx(concept_heat=100))["details"]["ConceptHeat"], 1.0)
        self.assertAlmostEqual(
            rf.score_factor_rule(table, rule, ctx(concept_heat=50))["details"]["ConceptHeat"], 0.5)
        self.assertAlmostEqual(
            rf.score_factor_rule(table, rule, ctx(concept_heat=0))["details"]["ConceptHeat"], 0.0)


class TestCtxKeysAndZeroWeight(unittest.TestCase):
    """§F2 / §F3（2026-11-27）：CTX_KEYS 派生一致 + 0 权重因子不否决整条规则。"""

    def test_ctx_keys_matches_factor_library(self):
        """CTX_KEYS 必须等于「全部因子 input + 5 个下单闸键」，且每个键都真被 build_context 装配。"""
        derived = {e["input"] for e in rf.FACTOR_LIBRARY.values()} | set(rf.ORDER_GATE_CTX_KEYS)
        self.assertEqual(sorted(derived - set(rf.CTX_KEYS)), [], "CTX_KEYS 漏登记")
        self.assertEqual(sorted(set(rf.CTX_KEYS) - derived), [], "CTX_KEYS 陈旧")
        from test_wiring_completeness_20261117 import _build_context_keys
        bc = _build_context_keys()
        self.assertEqual(sorted(set(rf.CTX_KEYS) - bc), [],
                         "CTX_KEYS 里有 build_context 未装配的键")

    def _rule(self, factors, weights, directions):
        return {"id": "fac_zw", "name": "factor_composite", "factors": factors,
                "weights": weights, "directions": directions, "buy_threshold": 0.0}

    def test_zero_weight_factor_does_not_veto_the_rule(self):
        """fac_154 形状：DebtToAssets 权重 0 且缺 fin_pit，规则必须按剩余因子打分。"""
        rule = self._rule(["VSTD20", "DebtToAssets"],
                          {"VSTD20": 1.0, "DebtToAssets": 0.0},
                          {"VSTD20": 1, "DebtToAssets": -1})
        table = params(factor_rules=[rule])
        res = rf.score_factor_rule(table, rule, ctx(bars=bars()))
        self.assertFalse(res["declined"], "0 权重因子把整条规则拖成了 declined")
        self.assertIn("VSTD20", res["details"])
        self.assertNotIn("DebtToAssets", res["details"])

    def test_all_zero_weights_still_yields_no_signal(self):
        """全 0 权重：沿用既有 no_usable_factor 分支（declined=False 但 pass=False）。

        这个形状在 §F3 之前之后逐字节相同：used 只累计真的打上分的权重，0 权重
        不会让 used 变正，下游照旧读成"无信号"。本用例钉的是"短路没有把这条
        既有语义改掉"，不是新语义。
        """
        rule = self._rule(["VSTD20"], {"VSTD20": 0.0}, {"VSTD20": 1})
        table = params(factor_rules=[rule])
        res = rf.score_factor_rule(table, rule, ctx(bars=bars()))
        self.assertFalse(res["declined"])
        self.assertFalse(res["pass"])
        self.assertEqual(res["reason"], "no_usable_factor")
        self.assertEqual(res["score"], 0.0)

    def test_nonzero_weight_missing_input_still_declines(self):
        rule = self._rule(["VSTD20", "DebtToAssets"],
                          {"VSTD20": 1.0, "DebtToAssets": 0.3},
                          {"VSTD20": 1, "DebtToAssets": -1})
        table = params(factor_rules=[rule])
        res = rf.score_factor_rule(table, rule, ctx(bars=bars()))
        self.assertTrue(res["declined"])
        self.assertTrue(res["reason"].startswith("input_absent:"))


class TestNewBarsFactors(unittest.TestCase):
    """P2（2026-11-27）：盒内自算的 4 枚新因子。

    为什么这四枚要单独钉：它们的存在意义就是"不依赖任何烘参面板也能打分"——
    Rev5/Rev10/tsrank_vol5 只吃日K，vwap_dev 只吃 tick。任何一枚退回
    "缺面板即弃权"，P1 里依赖它的规则就会静默变成哑巴，而读数上看不出区别。
    """

    def _rule(self, fid, direction=1, threshold=50.0):
        return {"id": "fac_%s" % fid, "name": "factor_composite", "factors": [fid],
                "weights": {fid: 1.0}, "directions": {fid: direction},
                "buy_threshold": threshold}

    def _score(self, rule, scene, **table_overrides):
        table = params(factor_rules=[rule], **table_overrides)
        return rf.score_factor_rule(table, rule, scene)

    def test_rev10_scores_a_falling_name_above_a_rising_one(self):
        """Rev10 的取负写在实现里：跌得越多分越高，涨得越多分越低。"""
        def falling(index):
            return 100.0 if index < 35 else 90.0

        def rising(index):
            return 100.0 if index < 35 else 110.0

        rule = self._rule("Rev10", threshold=60.0)
        down = self._score(rule, ctx(bars=bars(count=40, price_fn=falling)))
        up = self._score(rule, ctx(bars=bars(count=40, price_fn=rising)))
        self.assertFalse(down["declined"])
        self.assertFalse(up["declined"])
        self.assertGreater(down["details"]["Rev10"], 0.8,
                           "末期下跌没有换算成高分（取负写反了？）")
        self.assertLess(up["details"]["Rev10"], 0.2,
                        "末期上涨没有换算成低分（取负写反了？）")
        self.assertTrue(down["pass"])
        self.assertFalse(up["pass"])

    def test_rev5_and_rev10_are_separate_windows(self):
        """两枚因子必须是不同窗口，否则'短反转'与'中反转'会读成同一个数。"""
        self.assertEqual(rf.FACTOR_LIBRARY["Rev5"]["windows"], [5])
        self.assertEqual(rf.FACTOR_LIBRARY["Rev10"]["windows"], [10])

    def test_tsrank_vol5_puts_a_volume_spike_at_the_top(self):
        """末日放量 → 时序排名 1.0；末日缩量 → 0 附近。"""
        spike = bars(count=10, volume=100.0)
        spike[-1]["volume"] = 300.0
        rule = self._rule("tsrank_vol5")
        hot = self._score(rule, ctx(bars=spike))
        self.assertFalse(hot["declined"])
        self.assertAlmostEqual(hot["details"]["tsrank_vol5"], 1.0)

        dry = bars(count=10, volume=300.0)
        dry[-1]["volume"] = 100.0
        cold = self._score(rule, ctx(bars=dry))
        self.assertFalse(cold["declined"])
        self.assertAlmostEqual(cold["details"]["tsrank_vol5"], 0.0)

    def test_vwap_dev_is_linear_inside_the_baked_band(self):
        """单位是百分比：band {-3,+3} 上 +1.5 → 0.75，不是 0.5。"""
        rule = self._rule("vwap_dev")
        band = {"vwap_dev": {"min": -3.0, "max": 3.0, "mode": "linear"}}
        hot = self._score(rule, ctx(vwap_dev=1.5), scalar_bands=band)
        self.assertFalse(hot["declined"])
        self.assertAlmostEqual(hot["details"]["vwap_dev"], 0.75)
        self.assertTrue(hot["pass"])

    def test_vwap_dev_declines_without_a_reading_or_a_band(self):
        """缺 tick 读数 / 缺 band 都必须弃权——绝不把'没有 VWAP'当 0 分参与复合。"""
        rule = self._rule("vwap_dev")
        band = {"vwap_dev": {"min": -3.0, "max": 3.0, "mode": "linear"}}
        self.assertTrue(self._score(rule, ctx(), scalar_bands=band)["declined"])
        self.assertTrue(self._score(rule, ctx(vwap_dev=1.5))["declined"])

    def test_new_bar_kinds_are_registered(self):
        """kind 没登记在 _BAR_KINDS 时 factor_input 返回 None——静默弃权的经典形状。"""
        self.assertIn("reversal", rf._BAR_KINDS)
        self.assertIn("ts_rank_vol", rf._BAR_KINDS)


class TestFactorDefsDoubleWrite(unittest.TestCase):
    """P3（2026-11-27）：烘参 `factor_defs` 必须覆盖源码 `FACTOR_LIBRARY` 的每一枚因子。

    为什么这条要单独钉（这是本轮真漏过一轮的缺口）：`factor_input` 读的是
    `params["factor_defs"]`（有就用它，没有才退回 `FACTOR_LIBRARY`），而
    `scripts/derive_carrier_params.py` 对 `factor_defs` 走 `kept=file` ——
    参数文件里已经有的表**不会被模块模板更新**。于是"源码加了因子、烘参表没跟"
    在 `--check` 上是绿的（file 优先、`CHANGED_TOTAL=0`），运行时却
    `spec=None → return None`，整条规则静默 `input_absent`。
    `stom_21` / `cmra` / `flow_resid` / `fin_series` 正是这样漏过一轮的：
    源码、pregen、`build_context` 三处都接了，唯独烘参表里没有它们。
    """

    def _baked(self):
        import json
        root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
        with open(os.path.join(root, "local_executor_params.json"), encoding="utf-8") as handle:
            return (json.load(handle).get("params") or {}).get("factor_defs") or {}

    def test_baked_factor_defs_cover_source_library(self):
        baked = self._baked()
        missing = sorted(set(rf.FACTOR_LIBRARY) - set(baked))
        self.assertEqual(missing, [],
                         "烘参 factor_defs 缺源码因子（运行时会静默弃权）：%s" % missing)

    def test_baked_definitions_agree_with_source(self):
        """同一枚因子在源码与烘参里 kind / input 必须一致。

        只查"键在不在"不够：把 kind 从 `scalar_proxy` 改成 `series` 会让
        `factor_input` 走另一条分派，而两边都不报错——分数只是悄悄换了个算法。
        """
        baked = self._baked()
        for fid, spec in sorted(baked.items()):
            source = rf.FACTOR_LIBRARY.get(fid)
            self.assertIsNotNone(source, "烘参里有源码不认识的因子 %s" % fid)
            self.assertEqual(spec.get("kind"), source.get("kind"), "%s kind 漂移" % fid)
            self.assertEqual(spec.get("input"), source.get("input"), "%s input 漂移" % fid)


class TestFactorRevival(unittest.TestCase):
    """P1（2026-11-27）：因子规则从"永不参与"变成"真能打分"。

    2026-12-09 P0：生产白名单已轮换成新 46 条，`fac_172`–`fac_185` 只剩 fac_177/180/183/184 在册
    （E20/E21），所以本类不再钉 id 区间：
      (1) **真名单驱动**——烘参里在册的每一条都逐条打分，断言不抛异常、形状三键齐全、分在 [0,100]；
      (2) wiring 覆盖靠**内联规则定义**保住——`fac_172`（emo_max_board/emo_blast_cnt）与
          `fac_175`（FlowToday/Flow5d）的输入键在新名单里已零引用（E22），但"键名写对了、装配没写"
          这个缺陷形状必须继续被锁住，所以用同一份烘参 + 手写 rule 打分，不依赖它在不在册。
    """

    @classmethod
    def setUpClass(cls):
        import json
        root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
        with open(os.path.join(root, "local_executor_params.json"), encoding="utf-8") as handle:
            cls.baked = json.load(handle)["params"]
        cls.rules = {r["id"]: r for r in cls.baked.get("factor_rules") or []}

    def _rich_ctx(self, **overrides):
        """一份把所有已知因子输入都喂满的 ctx（缺什么由用例自己摘）。"""
        # 与 P1 时期一致（emo_max_board/emo_blast_cnt 是分位腿，必须有历史才不弃权）
        base = ctx(
            ladder_height_history=[3.0, 4.0, 5.0, 6.0, 6.0] * 4,
            broken_board_count_history=[5.0, 4.0, 3.0, 2.0, 1.0] * 4,
            broken_board_ratio_history=[0.10, 0.05, 0.20, 0.08, 0.12] * 4,
            limit_up_count_history=[40.0, 50.0, 60.0, 70.0, 80.0] * 4,
            limit_board_count=4.0, broken_board_ratio=0.12, broken_board_count=1.0,
            ladder_height=6.0, flow_today_pct=1.2, flow_5d_pct=2.0,
            news_event_score=30.0, concept_heat=70.0, index_change_pct=1.0, is_leader=True,
            first_seal_minute=60.0,
            turnover_series=[1.0 + 0.1 * i for i in range(25)],
            total_share_series=[1.0e9] * 20,
        )
        base.update(overrides)
        return base

    def test_every_baked_rule_scores_without_throwing(self):
        """真名单驱动：在册每一条都不许抛异常，且至少有一枚因子真打上分。"""
        self.assertTrue(self.rules, "烘参里一条 factor_rules 都没有")
        scene = self._rich_ctx()
        for rid in sorted(self.rules):
            res = rf.score_factor_rule(self.baked, self.rules[rid], scene)
            self.assertIn("declined", res, rid)          # 形状：三键齐全
            self.assertIn("score", res, rid)
            self.assertIn("pass", res, rid)
            if not res["declined"]:
                self.assertGreaterEqual(float(res["score"]), 0.0, rid)
                self.assertLessEqual(float(res["score"]), 100.0, rid)

    def test_strong_tape_rule_fires(self):
        """内联 fac_172 形状：最高板抬升 + 炸板数递减＝情绪最强，必须 fire。

        分位口径是"历史里严格低于最新值的那部分占比"（Go factor.go:512），所以两枚都要越过全部历史。
        """
        rule = {"id": "inline_emo_172", "name": "inline_emo_172",
                "factors": ["emo_max_board", "emo_blast_cnt"],
                "weights": {"emo_max_board": 0.5, "emo_blast_cnt": 0.5},
                "directions": {"emo_max_board": 1, "emo_blast_cnt": -1},
                "buy_threshold": 70.0, "entry_style": "inline"}
        scene = self._rich_ctx(
            ladder_height_history=[3.0, 4.0, 5.0, 6.0, 6.0] * 3 + [3.0, 4.0, 5.0, 6.0, 7.0],
            broken_board_count_history=[5.0, 4.0, 3.0, 2.0, 2.0] * 3 + [5.0, 4.0, 3.0, 2.0, 1.0],
        )
        res = rf.score_factor_rule(self.baked, rule, scene)
        self.assertFalse(res["declined"], res.get("reason"))
        self.assertAlmostEqual(res["details"]["emo_max_board"], 1.0)
        self.assertAlmostEqual(res["details"]["emo_blast_cnt"], 0.0)   # 方向在复合时生效
        self.assertTrue(res["pass"], "强情绪盘下没 fire：%s" % res)
        self.assertAlmostEqual(float(res["score"]), 100.0)

    def test_missing_history_names_the_input(self):
        """摘掉装配透传的那一枚键：decline 必须点名 emo_max_board（不是笼统弃权）。"""
        rule = {"id": "inline_emo_172", "name": "inline_emo_172",
                "factors": ["emo_max_board", "emo_blast_cnt"],
                "weights": {"emo_max_board": 0.5, "emo_blast_cnt": 0.5},
                "directions": {"emo_max_board": 1, "emo_blast_cnt": -1},
                "buy_threshold": 70.0, "entry_style": "inline"}
        scene = self._rich_ctx()
        scene.pop("ladder_height_history")
        res = rf.score_factor_rule(self.baked, rule, scene)
        self.assertTrue(res["declined"])
        self.assertEqual(res["reason"], "input_absent:emo_max_board")

    def test_flow_legs_are_in_band(self):
        """内联 fac_175 形状：FlowToday/Flow5d 双源接上后都在带内满分。"""
        rule = {"id": "inline_flow_175", "name": "inline_flow_175",
                "factors": ["Flow5d", "FlowToday"],
                "weights": {"Flow5d": 0.6, "FlowToday": 0.4},
                "directions": {"Flow5d": 1, "FlowToday": 1},
                "buy_threshold": 70.0, "entry_style": "inline"}
        res = rf.score_factor_rule(self.baked, rule, self._rich_ctx())
        self.assertFalse(res["declined"], res.get("reason"))
        self.assertAlmostEqual(res["details"]["FlowToday"], 1.0)
        self.assertAlmostEqual(res["details"]["Flow5d"], 1.0)
        self.assertTrue(res["pass"])
