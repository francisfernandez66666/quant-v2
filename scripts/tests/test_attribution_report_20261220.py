# -*- coding: utf-8 -*-
"""§EVAL08-20261220 independent tests for scripts/attribution_report.py."""
import importlib.util
import json
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
spec = importlib.util.spec_from_file_location("attribution_report", ROOT / "scripts" / "attribution_report.py")
att = importlib.util.module_from_spec(spec)
spec.loader.exec_module(att)


def test_sector_and_unknown_mapping():
    data = {
        "positions": [
            {"symbol": "600000.SH", "weight_pct": 60.0, "return_pct": 5.0},
            {"symbol": "000001.SZ", "weight_pct": 40.0, "return_pct": 2.0},
        ],
        "industry_map": {"600000.SH": "bank"},
    }
    r = att.build_attribution(data)
    secs = {s["sector"]: s["contribution_pp"] for s in r["sector_attribution"]}
    assert secs["bank"] == 3.0
    assert secs["unknown"] == 0.8
    assert r["portfolio_return_pp"] == 3.8


def test_brinson_hand_calc_and_missing():
    data = {
        "positions": [
            {"symbol": "a", "sector": "s1", "weight_pct": 60.0, "return_pct": 4.0},
            {"symbol": "b", "sector": "s2", "weight_pct": 40.0, "return_pct": -2.0},
        ],
        "benchmark_return_pct": 1.0,
        "benchmark_sector_weights": {"s1": 50.0, "s2": 50.0},
        "benchmark_sector_returns": {"s1": 2.0, "s2": 0.0},
    }
    br = att.build_attribution(data)["brinson"]
    # s1: alloc=(60-50)*2/100=0.2, sel=50*(4-2)/100=1.0, inter=10*2/100=0.2
    # s2: alloc=(40-50)*0/100=0, sel=50*(-2-0)/100=-1.0, inter=-10*-2/100=0.2
    assert br["available"]
    assert abs(br["allocation_pp"] - 0.2) < 1e-9
    assert abs(br["selection_pp"] - 0.0) < 1e-9
    assert abs(br["interaction_pp"] - 0.4) < 1e-9
    data["benchmark_sector_returns"] = {"s1": 2.0}
    br2 = att.build_attribution(data)["brinson"]
    assert br2["available"] is False and br2["missing_sectors"] == ["s2"]


def test_factor_and_costs_and_manifest():
    data = {
        "positions": [
            {"symbol": "a", "sector": "s", "weight_pct": 50.0, "return_pct": 2.0,
             "factors": {"f1": 1.0, "f2": 0.5}},
        ],
        "factor_returns_pct": {"f1": 4.0},
        "fees": 1.0,
        "slippage": 0.25,
        "source_version": "v9",
        "manifest": {"run_id": "r1", "dataset_hash": "x"},
    }
    r = att.build_attribution(data)
    fa = {f["factor"]: f["contribution_pp"] for f in r["factor_attribution"]}
    assert fa["f1"] == 2.0
    assert fa["f2"] == "unknown"
    assert r["portfolio_return_pp"] == 1.0
    assert r["net_of_costs_pp"] == 1.0 - 1.0 - 0.25
    assert r["source_version"] == "v9"
    assert r["manifest_summary"]["run_id"] == "r1"


def test_concepts_and_markdown_and_empty(tmp_path):
    data = {
        "positions": [
            {"symbol": "600000.SH", "sector": "bank", "weight_pct": 100.0, "return_pct": 1.0},
        ],
        "concept_map": {"600000.SH": ["金融", "沪深300"]},
    }
    r = att.build_attribution(data)
    cmap = {c["concept"]: c["contribution_pp"] for c in r["concept_attribution"]}
    assert cmap == {"金融": 1.0, "沪深300": 1.0}
    inp = tmp_path / "in.json"
    inp.write_text(json.dumps(data), encoding="utf-8")
    assert att.main(["--input", str(inp), "--out-dir", str(tmp_path / "out")]) == 0
    assert "绩效归因报表" in (tmp_path / "out" / "attribution_report.md").read_text(encoding="utf-8")
    empty = att.build_attribution({"positions": []})
    assert empty["portfolio_return_pp"] == 0.0
    assert empty["sector_attribution"] == []
