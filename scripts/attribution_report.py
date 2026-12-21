#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§EVAL08-20261220 绩效归因只读报表（行业/个股/简化 Brinson/因子贡献）。

输入 JSON（只读导出，不写交易表）：
  {
    "positions": [{"symbol", "sector"(可选), "weight_pct", "return_pct",
                   "factors": {"factor": exposure}(可选), "concepts"(可选)}],
    "industry_map": {"600000.SH": "银行", ...},   # 可选：缺失行业兜底映射
    "concept_map":  {"600000.SH": ["金融", ...]}, # 可选：概念映射
    "benchmark_return_pct": 1.0,
    "benchmark_sector_weights": {"bank": 40.0, ...},   # 可选（简化 Brinson）
    "benchmark_sector_returns": {"bank": 2.0, ...},    # 可选
    "factor_returns_pct": {"momentum": 1.5, ...},      # 可选
    "fees": 2.0, "slippage": 0.5,                      # 单列，不混入选股贡献
    "source_version": "mp3", "manifest": {...}         # 与 EVAL-02 manifest 关联
  }
口径：
  * 个股贡献(pp) = weight_pct * return_pct / 100；
  * 行业/概念贡献按行业/概念求和；缺失行业/概念标 "unknown"（不猜 0）；
  * 简化 Brinson（基准行业权重+收益齐全时可用）：
      allocation=(w_p-w_b)*r_b, selection=w_b*(r_p-r_b), interaction=(w_p-w_b)*(r_p-r_b)；
    缺失基准行业收益时该行业标 unknown 并计入 missing 列表；
  * 因子贡献(pp) = Σ weight_pct/100 * exposure * factor_return_pct；缺暴露/因子收益标 unknown；
  * 费用与滑点单列，net_of_costs_pp = portfolio_return_pp - fees - slippage；
  * 空仓/零权重不除零；数据来源版本与 EVAL-02 manifest 写入报告。
用法：
  python3 scripts/attribution_report.py --selftest
  python3 scripts/attribution_report.py --input x.json [--out-dir runs/attribution] [--format json,md]
"""
import argparse
import datetime as dt
import json
import os
import sys
from collections import defaultdict

CST = dt.timezone(dt.timedelta(hours=8))


def _norm_symbol(symbol):
    s = str(symbol or "").strip().upper()
    return s


def lookup_sector(symbol, explicit_sector, industry_map):
    if explicit_sector:
        return str(explicit_sector)
    if not industry_map:
        return "unknown"
    sym = _norm_symbol(symbol)
    for key in (sym, sym.split(".")[0], str(symbol or "")):
        if key in industry_map and industry_map[key]:
            return str(industry_map[key])
    return "unknown"


def lookup_concepts(symbol, explicit_concepts, concept_map):
    if explicit_concepts:
        return [str(c) for c in explicit_concepts if str(c).strip()]
    if not concept_map:
        return []
    sym = _norm_symbol(symbol)
    for key in (sym, sym.split(".")[0], str(symbol or "")):
        if key in concept_map and concept_map[key]:
            v = concept_map[key]
            if isinstance(v, list):
                return [str(x) for x in v if str(x).strip()]
            return [str(v)]
    return []


def _f(v):
    try:
        x = float(v)
    except (TypeError, ValueError):
        return None
    return x


def build_attribution(data):
    positions = data.get("positions") or []
    industry_map = data.get("industry_map") or {}
    concept_map = data.get("concept_map") or {}
    total_weight = 0.0
    total_return = 0.0
    known_weight = 0.0
    by_sector = defaultdict(float)
    sector_weights = defaultdict(float)
    sector_returns = defaultdict(float)
    sector_return_weight = defaultdict(float)
    concept_contrib = defaultdict(float)
    concept_weights = defaultdict(float)
    rows = []
    for p in positions:
        sym = p.get("symbol") or "unknown"
        sec = lookup_sector(sym, p.get("sector") or p.get("industry"), industry_map)
        concepts = lookup_concepts(sym, p.get("concepts") or p.get("concept"), concept_map)
        w = p.get("weight_pct")
        r = p.get("return_pct")
        wf = _f(w) if w is not None else 0.0
        if wf is None:
            wf = 0.0
        total_weight += wf
        rf = _f(r) if r is not None else None
        if rf is None:
            rows.append({"symbol": sym, "sector": sec, "concepts": concepts or ["unknown"],
                         "weight_pct": round(wf, 4), "return_pct": "unknown",
                         "contribution_pp": "unknown"})
            continue
        known_weight += wf
        contrib = wf * rf / 100.0
        total_return += contrib
        by_sector[sec] += contrib
        sector_weights[sec] += wf
        sector_returns[sec] += wf * rf
        sector_return_weight[sec] += wf
        for c in (concepts or ["unknown"]):
            concept_contrib[c] += contrib
            concept_weights[c] += wf
        rows.append({"symbol": sym, "sector": sec, "concepts": concepts or ["unknown"],
                     "weight_pct": round(wf, 4), "return_pct": round(rf, 4),
                     "contribution_pp": round(contrib, 4)})
    sectors = [{"sector": s, "contribution_pp": round(v, 4),
                "weight_pct": round(sector_weights[s], 4)}
               for s, v in sorted(by_sector.items())]
    concepts_out = [{"concept": c, "contribution_pp": round(v, 4),
                     "weight_pct": round(concept_weights[c], 4)}
                    for c, v in sorted(concept_contrib.items())]

    # 简化 Brinson：需要基准总收益 + 基准行业权重/收益。
    bench_total = _f(data.get("benchmark_return_pct"))
    b_weights = data.get("benchmark_sector_weights") or {}
    b_returns = data.get("benchmark_sector_returns") or {}
    brinson = {"available": False, "reason": "missing_benchmark"}
    if bench_total is not None and b_weights and b_returns:
        alloc = sel = inter = 0.0
        per_sector = []
        missing_bench = []
        for sec in sorted(set(list(sector_weights.keys()) + list(b_weights.keys()))):
            w_p = sector_weights.get(sec, 0.0)
            w_b = _f(b_weights.get(sec, 0.0)) or 0.0
            r_b = _f(b_returns.get(sec))
            if sec not in b_returns or r_b is None:
                missing_bench.append(sec)
                per_sector.append({"sector": sec, "weight_p_pct": round(w_p, 4),
                                   "weight_b_pct": round(w_b, 4), "return_p_pct": "unknown",
                                   "return_b_pct": "unknown", "allocation_pp": "unknown",
                                   "selection_pp": "unknown", "interaction_pp": "unknown"})
                continue
            rw = sector_return_weight.get(sec, 0.0)
            r_p = (sector_returns[sec] / rw) if rw > 0 else 0.0
            a = (w_p - w_b) * r_b / 100.0
            s = w_b * (r_p - r_b) / 100.0
            i = (w_p - w_b) * (r_p - r_b) / 100.0
            alloc += a
            sel += s
            inter += i
            per_sector.append({
                "sector": sec,
                "weight_p_pct": round(w_p, 4), "weight_b_pct": round(w_b, 4),
                "return_p_pct": round(r_p, 4), "return_b_pct": round(r_b, 4),
                "allocation_pp": round(a, 4), "selection_pp": round(s, 4),
                "interaction_pp": round(i, 4),
            })
        brinson = {
            "available": len(missing_bench) == 0,
            "reason": "ok" if not missing_bench else "missing_benchmark_sector_return",
            "allocation_pp": round(alloc, 4),
            "selection_pp": round(sel, 4),
            "interaction_pp": round(inter, 4),
            "total_pp": round(alloc + sel + inter, 4),
            "missing_sectors": missing_bench,
            "sectors": per_sector,
        }

    # 因子归因：position.factors 暴露 × factor_returns_pct。
    factor_returns = data.get("factor_returns_pct") or {}
    factor_contrib = defaultdict(float)
    factor_seen = defaultdict(bool)
    factor_missing = []
    for p in positions:
        wf = _f(p.get("weight_pct")) or 0.0
        rf = _f(p.get("return_pct"))
        if rf is None:
            continue
        exposures = p.get("factors") or {}
        if not isinstance(exposures, dict) or not exposures:
            continue
        for fname, exp in exposures.items():
            fexp = _f(exp)
            fret = _f(factor_returns.get(fname))
            if fexp is None or fret is None:
                if fname not in factor_missing:
                    factor_missing.append(fname)
                continue
            factor_seen[fname] = True
            factor_contrib[fname] += wf / 100.0 * fexp * fret
    factors_out = []
    for fname in sorted(set(list(factor_contrib.keys()) + list(factor_missing))):
        if factor_seen.get(fname) or fname not in factor_missing:
            factors_out.append({"factor": fname,
                                "contribution_pp": round(factor_contrib[fname], 4),
                                "return_pct": _f(factor_returns.get(fname))})
        else:
            factors_out.append({"factor": fname, "contribution_pp": "unknown",
                                "return_pct": None})
    fee = _f(data.get("fees")) or 0.0
    slippage = _f(data.get("slippage")) or 0.0
    source_version = data.get("source_version") or "unknown"
    manifest = data.get("manifest")
    if isinstance(manifest, dict):
        manifest_summary = manifest.get("summary") or {
            k: manifest.get(k) for k in ("run_id", "code_commit", "config_hash",
                                         "dataset_hash", "factor_version", "as_of")
        }
    elif isinstance(manifest, str):
        manifest_summary = manifest
    else:
        manifest_summary = None
    return {
        "schema": "attribution_report_v2",
        "generated_at": dt.datetime.now(CST).isoformat(timespec="seconds"),
        "source_version": source_version,
        "manifest": manifest,
        "manifest_summary": manifest_summary,
        "portfolio_weight_pct": round(total_weight, 4),
        "known_weight_pct": round(known_weight, 4),
        "portfolio_return_pp": round(total_return, 4),
        "fees": round(fee, 4),
        "slippage": round(slippage, 4),
        "net_of_costs_pp": round(total_return - fee - slippage, 4),
        "benchmark_return_pct": data.get("benchmark_return_pct"),
        "sector_attribution": sectors,
        "concept_attribution": concepts_out,
        "brinson": brinson,
        "factor_attribution": factors_out,
        "positions": rows,
    }


def render_markdown(report):
    lines = [
        "# 绩效归因报表",
        "",
        f"- 生成时间：{report.get('generated_at')}",
        f"- 数据来源版本：{report.get('source_version')}",
        f"- 研究清单：{json.dumps(report.get('manifest_summary'), ensure_ascii=False)}",
        f"- 组合权重：{report['portfolio_weight_pct']}%（已知收益权重 {report['known_weight_pct']}%）",
        f"- 组合收益贡献：{report['portfolio_return_pp']}pp；费用 {report['fees']}pp；"
        f"滑点 {report['slippage']}pp；扣费净贡献 {report['net_of_costs_pp']}pp",
        f"- 基准收益：{report.get('benchmark_return_pct')}%",
        "",
        "## 行业归因",
        "",
        "| 行业 | 权重% | 贡献 pp |",
        "|---|---|---|",
    ]
    for s in report["sector_attribution"]:
        lines.append(f"| {s['sector']} | {s['weight_pct']} | {s['contribution_pp']} |")
    lines += ["", "## 概念归因", "", "| 概念 | 权重% | 贡献 pp |", "|---|---|---|"]
    for c in report["concept_attribution"]:
        lines.append(f"| {c['concept']} | {c['weight_pct']} | {c['contribution_pp']} |")
    br = report.get("brinson") or {}
    lines += ["", "## 简化 Brinson", ""]
    if not br.get("available"):
        lines.append(f"不可用：{br.get('reason')}"
                     + (f"；缺基准行业收益：{br.get('missing_sectors')}"
                        if br.get("missing_sectors") else ""))
    else:
        lines.append(f"配置 {br['allocation_pp']}pp / 选股 {br['selection_pp']}pp / "
                     f"交互 {br['interaction_pp']}pp（合计 {br['total_pp']}pp）")
        lines += ["", "| 行业 | 组合权重 | 基准权重 | 组合收益 | 基准收益 | 配置 | 选股 | 交互 |",
                  "|---|---|---|---|---|---|---|---|"]
        for s in br["sectors"]:
            lines.append(f"| {s['sector']} | {s['weight_p_pct']} | {s['weight_b_pct']} | "
                         f"{s['return_p_pct']} | {s['return_b_pct']} | {s['allocation_pp']} | "
                         f"{s['selection_pp']} | {s['interaction_pp']} |")
    lines += ["", "## 因子归因", "", "| 因子 | 收益% | 贡献 pp |", "|---|---|---|"]
    for f in report["factor_attribution"]:
        lines.append(f"| {f['factor']} | {f['return_pct']} | {f['contribution_pp']} |")
    lines += ["", "> 只读归因，不改交易；缺失行业/概念/基准/因子标 unknown，不按 0 计算。", ""]
    return "\n".join(lines)


def selftest():
    fixture = {
        "positions": [
            {"symbol": "600000.SH", "sector": "bank", "weight_pct": 50.0, "return_pct": 10.0,
             "factors": {"value": 1.0}},
            {"symbol": "300001.SZ", "sector": "tech", "weight_pct": 30.0, "return_pct": -5.0,
             "factors": {"momentum": 0.5}},
            {"symbol": "000001.SZ", "sector": None, "weight_pct": 20.0, "return_pct": None},
        ],
        "industry_map": {"000001.SZ": "bank"},
        "concept_map": {"600000.SH": ["金融"], "300001.SZ": ["科技"]},
        "benchmark_return_pct": 1.0,
        "benchmark_sector_weights": {"bank": 40.0, "tech": 20.0},
        "benchmark_sector_returns": {"bank": 2.0, "tech": 4.0},
        "factor_returns_pct": {"value": 2.0, "momentum": 3.0},
        "fees": 2.0,
        "slippage": 0.5,
        "source_version": "mp3",
        "manifest": {"run_id": "bt-1", "dataset_hash": "d", "factor_version": "f", "code_commit": "c"},
    }
    r = build_attribution(fixture)
    assert r["portfolio_weight_pct"] == 100.0
    assert r["portfolio_return_pp"] == 3.5, r  # 5.0 - 1.5
    assert r["net_of_costs_pp"] == 1.0, r
    assert r["sector_attribution"] == [
        {"sector": "bank", "contribution_pp": 5.0, "weight_pct": 50.0},
        {"sector": "tech", "contribution_pp": -1.5, "weight_pct": 30.0},
    ], r["sector_attribution"]
    # 缺 return_pct 的持仓即使 industry_map 有映射也标 unknown 贡献
    assert r["positions"][2]["sector"] == "bank"
    assert r["positions"][2]["contribution_pp"] == "unknown"
    # Brinson 手算：
    # bank: w_p=50,w_b=40,r_p=10,r_b=2 -> alloc=10*2/100=0.2, sel=40*8/100=3.2, inter=10*8/100=0.8
    # tech: w_p=30,w_b=20,r_p=-5,r_b=4 -> alloc=10*4/100=0.4, sel=20*(-9)/100=-1.8, inter=10*(-9)/100=-0.9
    br = r["brinson"]
    assert br["available"], br
    assert abs(br["allocation_pp"] - 0.6) < 1e-6, br
    assert abs(br["selection_pp"] - 1.4) < 1e-6, br
    assert abs(br["interaction_pp"] - (-0.1)) < 1e-6, br
    # 因子：bank 50/100*1*2 = 1.0；tech 30/100*0.5*3 = 0.45
    fa = {f["factor"]: f["contribution_pp"] for f in r["factor_attribution"]}
    assert fa == {"value": 1.0, "momentum": 0.45}, fa
    assert r["source_version"] == "mp3" and r["manifest_summary"]["run_id"] == "bt-1"
    md = render_markdown(r)
    assert "绩效归因报表" in md and "简化 Brinson" in md
    # 缺基准行业收益 -> Brinson 不可用（不画 0）
    bad = dict(fixture)
    bad["benchmark_sector_returns"] = {"bank": 2.0}
    rb = build_attribution(bad)
    assert rb["brinson"]["available"] is False
    assert rb["brinson"]["missing_sectors"] == ["tech"]
    empty = build_attribution({"positions": []})
    assert empty["portfolio_return_pp"] == 0.0
    assert empty["sector_attribution"] == []
    assert empty["brinson"]["available"] is False
    print("ATTRIBUTION_SELFTEST_OK")
    return 0


def main(argv):
    ap = argparse.ArgumentParser(description="read-only performance attribution report")
    ap.add_argument("--selftest", action="store_true")
    ap.add_argument("--input")
    ap.add_argument("--out")
    ap.add_argument("--out-dir", default="")
    ap.add_argument("--format", default="json,md")
    args = ap.parse_args(argv)
    if args.selftest:
        return selftest()
    if not args.input:
        ap.error("--input required (or --selftest)")
    with open(args.input, encoding="utf-8") as fh:
        report = build_attribution(json.load(fh))
    text = json.dumps(report, ensure_ascii=False, indent=2) + "\n"
    if args.out:
        os.makedirs(os.path.dirname(os.path.abspath(args.out)), exist_ok=True)
        with open(args.out, "w", encoding="utf-8") as fh:
            fh.write(text)
    formats = [x.strip() for x in args.format.split(",") if x.strip()]
    if args.out_dir and formats:
        os.makedirs(args.out_dir, exist_ok=True)
        if "json" in formats:
            with open(os.path.join(args.out_dir, "attribution_report.json"), "w", encoding="utf-8") as fh:
                fh.write(text)
        if "md" in formats:
            with open(os.path.join(args.out_dir, "attribution_report.md"), "w", encoding="utf-8") as fh:
                fh.write(render_markdown(report))
    if not args.out and not args.out_dir:
        print(text, end="")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
