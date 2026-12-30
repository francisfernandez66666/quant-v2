#!/usr/bin/env python3
# calibrate_ch34_benchmark.py §TQ-PIT-VERSION（2026-12-30）：CH-3/CH-4/q 与全收益基准外部对表。
#
# 只读、默认不联网、不改库。外部基准必须由 owner 提供本地版本化输入（metadata 含
# source/licence/version/sha256）；按核实口径计算是否一致，缺失输入时输出
# status=unavailable + SKIP，绝不伪造 0 或硬写 corr>=0.95 必过门槛（仅作人工参考）。
import argparse
import hashlib
import json
import math
import sys
from pathlib import Path

CORR_KEYS = ["corr_ch3", "corr_ch4", "corr_q", "corr_index_total_return"]
SERIES_NAMES = {
    "corr_ch3": "ch3",
    "corr_ch4": "ch4",
    "corr_q": "q",
    "corr_index_total_return": "index_total_return",
}


def _pearson(xs, ys):
    """成对对齐后计算 Pearson 相关；样本 <3 或方差为 0 返回 None。"""
    pairs = [(float(a), float(b)) for a, b in zip(xs, ys)
             if a is not None and b is not None and math.isfinite(float(a)) and math.isfinite(float(b))]
    n = len(pairs)
    if n < 3:
        return None
    mx = sum(p[0] for p in pairs) / n
    my = sum(p[1] for p in pairs) / n
    vx = sum((p[0] - mx) ** 2 for p in pairs)
    vy = sum((p[1] - my) ** 2 for p in pairs)
    if vx <= 0 or vy <= 0:
        return None
    cov = sum((p[0] - mx) * (p[1] - my) for p in pairs)
    return cov / math.sqrt(vx * vy)


def build_report(input_path=None):
    """构造对表报告。缺文件/缺 metadata/缺序列均如实 unavailable。"""
    report = {
        "status": "unavailable",
        "verdict": "SKIP",
        "reason": "",
        "metadata": {},
        "reference_target": 0.95,
        "hard_gate": False,
        "monthly_deviation": {},
        "corr_ch3": "unavailable",
        "corr_ch4": "unavailable",
        "corr_q": "unavailable",
        "corr_index_total_return": "unavailable",
    }
    if not input_path:
        report["reason"] = "missing_input_path"
        return report
    p = Path(input_path)
    if not p.is_file():
        report["reason"] = "input_not_found"
        return report
    try:
        raw = p.read_bytes()
        payload = json.loads(raw.decode("utf-8"))
    except (OSError, ValueError) as exc:
        report["reason"] = "input_unreadable:" + type(exc).__name__
        return report
    meta = payload.get("metadata") or {}
    # owner 提供的元数据必须可审计（source/licence/version/sha256）。
    if not all(isinstance(meta.get(k), str) and meta.get(k).strip()
               for k in ("source", "licence", "version", "sha256")):
        report["reason"] = "metadata_incomplete"
        return report
    actual_sha = hashlib.sha256(raw).hexdigest()
    if meta.get("sha256") and actual_sha != meta.get("sha256"):
        # 文件内容与其声明的版本化 hash 不一致 → unavailable（防张冠李戴）。
        report["reason"] = "metadata_sha256_mismatch"
        return report
    report["metadata"] = {k: meta.get(k) for k in ("source", "licence", "version", "sha256")}
    report["input_sha256"] = actual_sha
    series = payload.get("series") or {}
    ours = series.get("strategy") or payload.get("strategy_monthly")
    if not isinstance(ours, list) or len(ours) < 3:
        report["reason"] = "strategy_series_missing"
        return report
    any_ok = False
    missing = []
    for key, name in SERIES_NAMES.items():
        bench = series.get(name)
        if not isinstance(bench, list) or len(bench) == 0:
            missing.append(name)
            continue
        corr = _pearson(ours, bench)
        if corr is None:
            missing.append(name)
            continue
        report[key] = round(corr, 6)
        any_ok = True
        # 逐月偏差（有日期标签时按月对齐；否则按样本序号）。
        dates = payload.get("months") or []
        diffs = []
        for i, (a, b) in enumerate(zip(ours, bench)):
            if a is None or b is None:
                continue
            tag = dates[i] if i < len(dates) else str(i)
            diffs.append({"month": tag, "strategy": a, "benchmark": b,
                          "diff": round(float(a) - float(b), 6)})
        report["monthly_deviation"][name] = diffs
    if any_ok:
        report["status"] = "ok"
        report["verdict"] = "REPORTED"
    else:
        report["reason"] = "benchmark_series_missing:" + ",".join(missing or ["all"])
    return report


def main():
    ap = argparse.ArgumentParser(description="CH-3/CH-4/q 与全收益基准只读对表")
    ap.add_argument("--input", default="", help="owner 提供的本地版本化输入 JSON")
    ap.add_argument("--out", default="", help="报告输出路径（可选）")
    args = ap.parse_args()
    rep = build_report(args.input or None)
    text = json.dumps(rep, ensure_ascii=False, indent=2, sort_keys=True)
    if args.out:
        Path(args.out).write_text(text + "\n", encoding="utf-8")
    else:
        print(text)
    if rep["status"] != "ok":
        print("SKIP")
    return 0


if __name__ == "__main__":
    sys.exit(main())
