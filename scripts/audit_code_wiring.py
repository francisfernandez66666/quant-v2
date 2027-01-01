#!/usr/bin/env python3
# audit_code_wiring.py — 产品代码的"假接线/死代码"元测试扫描器。
#
# 为什么需要它：门禁锁的是"源码含某字符串"，但字符串可以出现在注释、定义、或死代码里。
# 前几轮踩过的真形态：实现被注释掉但注释里留着原字样（§300⑤ count 假绿）、
# 函数定义了却没被调用、TODO/stub 占位、只写不读的字段、多写口只改一处。
# 本扫描器对**五问涉及的文件**做结构级检查，输出可疑点供人工确认。
#
# 用法：`python3 scripts/audit_code_wiring.py`；退出码 0=干净 / 1=有可疑 / 2=错误。
# 只读，不改任何文件。
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent

# (符号名, 所在文件, 最少真实调用数) —— 定义处不计，注释行不计。
# 只列"必须被别处调用"的接线点；纯函数定义本身在册即可的不列。
WIRING = [
    ("patternPoolRoom(", "internal/engine/engine_order.go", 1),
    ("patternPoolRoom(", "internal/engine/buy_reserve.go", 1),
    ("StratNet:", "internal/engine/intraday_t_live.go", 1), ("StratNet:", "internal/engine/intraday_t_live_orders.go", 1),
    ("attachAttribution(", "internal/trading/advice.go", 1),
    ("attachSuggestedSellSizing(", "internal/trading/advice.go", 1),
    ("adviceSuggestQtyText(", "web/src/utils/adviceFormat.js", 1),
    ("costBasisUnexplained(", "internal/store/real_positions_ledger.go", 2), ("costBasisUnexplained(", "internal/store/real_positions_sync.go", 2),
    ("writeManualPositionFields(", "internal/store/manual_adjust.go", 1),
    ("RaiseManualPositionHigh(", "internal/engine/manual_high_water.go", 1),
    # §307–§313（2026-12-07 回测优化批）：纯判据/纯函数的**消费点**必须真接上，
    # 否则"函数写了、夜间链没调"读面上完全看不出来（本批多枚缺陷同形）。
    ("AlignedStart(", "internal/research/windowed.go", 1),
    ("EvaluateWalkForward(", "internal/research/windowed.go", 1),
    ("PBO(", "internal/research/windowed.go", 1),
    ("LoadFailures(", "internal/research/windowed.go", 1),
    ("FSABlocked(", "internal/research/windowed.go", 1),
    ("EvaluateFactorHealth(", "cmd/research/auto.go", 1),
    ("EvaluateSchedulerHealth(", "cmd/research/auto.go", 1),
    ("VaGCheck(", "cmd/research/auto.go", 1),
    # §TQ-BENCHMARK-20261230（10 项只读/影子/纯函数的真实消费点，不列定义处自调用）。
    ("EffectiveTrials(", "internal/btreplay/evidence.go", 1),
    ("MonotonicHighWater(", "cmd/research/auto_adjudicate.go", 1),
    ("SealedOOSBurnedOnce(", "cmd/research/auto_adjudicate.go", 1),
    ("RecordResearchCorpusFirstSeen(", "cmd/research/llm_gov.go", 1),
    ("ValidateDAGOrder(", "cmd/research/llm_gov.go", 1),
    ("LatestVisibleFinaVersioned(", "internal/btreplay/fina_input.go", 1),
    ("MTEPreflightFromTask(", "cmd/research/auto_adjudicate.go", 1),
    ("SpecCurve(", "cmd/research/auto_promotion_wq4.go", 1),
    ("BuildExecLabel(", "cmd/research/nshape_calib.go", 1),
    ("ImplementationShortfall(", "internal/store/tca_extended.go", 1),
    ("ExtendedFillTCA(", "internal/server/qmt_orders.go", 1),
    ("EstimateFactorCovariance(", "internal/riskmodel/report.go", 1),
    ("ExactRoundTripCostBps(", "internal/ordbudget/ordbudget.go", 1),
    ("IntegerRepair(", "internal/ordbudget/ordbudget.go", 1),
    ("attachOrderIntent(", "internal/trading/advice.go", 1),
    # WQ1-WQ5 / §490-§494：生产接线点（防止 helper 定义存在但调用链未接上）。
    ("SynthesizeEventsPIT(db", "internal/backtest/chain.go", 1),
    ("HistoricalIndustryCoverage(", "internal/backtest/events.go", 1),
    ("TradeCalCoverage(", "internal/backtest/chain.go", 1),
    ("HistoricalIndustryDigest(", "internal/backtest/chain.go", 1),
    ("AppendTrialResult(", "cmd/research/auto_promotion_wq4.go", 2),
    ("paperPoolReturnsWithSince(", "cmd/research/auto.go", 1),
    ("SessionDaysFn", "cmd/research/auto.go", 1),
    ("sm.PITDegraded = true", "internal/btreplay/replay_run.go", 1),
    ("SetLastReportApplied(", "internal/server/qmt_report.go", 1),
    ("repair_trade_outbox(", "qmt_gateway/handler.py", 1),
    ("_signal_heat_fill(", "qmt_gateway/qmt_internal_strategy.py", 1),
    ("_idle_exit_hook(", "qmt_gateway/qmt_internal_strategy.py", 1),
    ("external_reserve", "qmt_gateway/qmt_internal_strategy.py", 4),
    ("send_bearer", "qmt_gateway/carrier_updater.py", 1),
    ("ack_state", "internal/server/carrier.go", 1),
]

# 死代码/占位标记（五问相关文件里出现即报，需人工确认不是误报）。
STUB_PAT = re.compile(r"\b(TODO|FIXME|XXX|not implemented|panic\(\"TODO)", re.I)


def code_lines(path):
    """返回 (行号, 内容) 列表，剔除 // 与 # 注释行与空行。"""
    out = []
    for i, l in enumerate(path.read_text(encoding="utf-8", errors="replace").splitlines(), 1):
        s = l.strip()
        if not s or s.startswith("//") or s.startswith("#"):
            continue
        out.append((i, l))
    return out


def count_calls(path, needle):
    """数真实调用：剔除注释行后包含 needle 且不是"定义行"的行数。"""
    n = 0
    for _, l in code_lines(path):
        if needle in l and not re.search(r"func\s+(\([^)]*\)\s*)?[\w]*" + re.escape(needle.rstrip("(")) + r"\s*\(", l):
            n += 1
    return n


def main():
    problems = []
    for sym, rel, need in WIRING:
        p = ROOT / rel
        if not p.exists():
            problems.append("MISSING_FILE %s（%s 应在册）" % (rel, sym))
            continue
        got = count_calls(p, sym)
        if got < need:
            problems.append("WIRING %s: %s 真实调用 %d < 需 %d（可能被注释化/删调用）" % (rel, sym, got, need))
    # stub 扫描（只扫五问涉及的核心文件，避免全仓噪声）
    core = [
        "internal/engine/pattern_pool.go", "internal/engine/buy_reserve.go",
        "internal/store/cost_basis.go", "internal/store/manual_adjust.go",
        "internal/trading/advice.go", "internal/signalctl/side_policy.go",
        "internal/engine/manual_high_water.go",
    ]
    for rel in core:
        p = ROOT / rel
        if not p.exists():
            continue
        for i, l in code_lines(p):
            if STUB_PAT.search(l):
                problems.append("STUB %s:%d %s" % (rel, i, l.strip()[:120]))
    if not problems:
        print("CODE_AUDIT_OK: 五问接线点真实调用齐全、核心文件无 stub")
        return 0
    for x in problems:
        print("SUSPECT " + x)
    print("CODE_AUDIT_FOUND=%d" % len(problems))
    return 1


if __name__ == "__main__":
    sys.exit(main())
