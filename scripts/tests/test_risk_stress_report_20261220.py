# -*- coding: utf-8 -*-
"""§EVAL04-20261220 independent tests for scripts/risk_stress_report.py."""
import importlib.util
import json
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
spec = importlib.util.spec_from_file_location("risk_stress_report", ROOT / "scripts" / "risk_stress_report.py")
risk = importlib.util.module_from_spec(spec)
spec.loader.exec_module(risk)


def test_st_board_widths():
    assert risk.board_limit_pct("600000.SH") == 10.0
    assert risk.board_limit_pct("ST600000.SH") == 10.0
    assert risk.board_limit_pct("*ST300001.SZ") == 20.0
    assert risk.board_limit_pct("ST688001.SH") == 20.0
    assert risk.board_limit_pct("ST830001.BJ") == 30.0
    assert risk.board_limit_pct("300001.SZ") == 20.0


def test_limit_loss_and_unknown_and_equity():
    data = {
        "positions": [
            {"symbol": "ST300001.SZ", "qty": 100, "price": 10.0, "sector": "tech"},
            {"symbol": "ST830001.BJ", "qty": 100, "price": 10.0, "sector": "tech"},
            {"symbol": "600000.SH", "qty": 100, "price": 0, "sector": "bank"},
        ],
        "funds": {"total_asset": 4000.0, "day": "20261220"},
    }
    r = risk.stress_report(data)
    ld = [s for s in r["scenarios"] if s["name"] == "limit_down"][0]
    assert ld["loss"] == 500.0  # 200 + 300
    assert ld["loss_pct_of_equity"] == 12.5
    assert r["unknown_price_symbols"] == ["600000.SH"]
    assert r["equity"] == 4000.0


def test_concept_concentration():
    data = {
        "positions": [
            {"symbol": "600000.SH", "qty": 100, "price": 10.0, "sector": "bank",
             "concepts": ["A", "B"]},
            {"symbol": "600001.SH", "qty": 100, "price": 10.0, "sector": "tech",
             "concepts": ["A"]},
        ],
        "concentration_limit_pct": 35.0,
        "concept_limit_pct": 35.0,
        "concept_shock_pct": 10.0,
    }
    r = risk.stress_report(data)
    cs = [s for s in r["scenarios"] if s["name"] == "concept_shock"][0]
    # A weight 100% (2000*10%=200) 与 B weight 50% (1000*10%=100) 都超 35% 阈值 => 合计 300
    assert cs["loss"] == 300.0
    assert {b["key"]: b["loss"] for b in cs["breaches"]} == {"A": 200.0, "B": 100.0}
    # 提高概念阈值到 60% 时只剩 A 触发
    data["concept_limit_pct"] = 60.0
    cs2 = [s for s in risk.stress_report(data)["scenarios"] if s["name"] == "concept_shock"][0]
    assert cs2["loss"] == 200.0 and len(cs2["breaches"]) == 1


def test_load_funds_from_data_dir(tmp_path):
    acc = tmp_path / "accounts" / "u1"
    acc.mkdir(parents=True)
    (acc / "t_rounds_live.json").write_text(json.dumps({
        "funds": {"day": "20261220", "total_asset": 12345.0, "cash": 1000.0}
    }), encoding="utf-8")
    (tmp_path / "risk_positions.json").write_text(json.dumps([
        {"symbol": "600000.SH", "qty": 100, "price": 10.0, "sector": "bank"}
    ]), encoding="utf-8")
    data = risk.load_input(data_dir=str(tmp_path))
    assert data["funds"][0]["total_asset"] == 12345.0
    assert data["positions"][0]["symbol"] == "600000.SH"
    r = risk.stress_report(data)
    assert r["equity"] == 12345.0


def test_alert_and_markdown(tmp_path):
    inp = tmp_path / "in.json"
    inp.write_text(json.dumps({
        "positions": [{"symbol": "600000.SH", "qty": 100, "price": 10.0, "sector": "bank"}],
        "funds": {"total_asset": 500.0},
    }), encoding="utf-8")
    rc = risk.main(["--input", str(inp), "--out-dir", str(tmp_path / "out"),
                    "--date", "20261220", "--alert-threshold-pct", "5",
                    "--textfile-dir", str(tmp_path / "tf")])
    assert rc == 0
    rep = json.loads((tmp_path / "out" / "20261220.json").read_text(encoding="utf-8"))
    assert rep["alert"] is True
    assert (tmp_path / "out" / "alerts.jsonl").is_file()
    assert "组合压力测试日报" in (tmp_path / "out" / "20261220.md").read_text(encoding="utf-8")
    prom = (tmp_path / "tf" / "quant_risk_stress.prom").read_text(encoding="utf-8")
    assert "quant_risk_stress_alert 1" in prom


def test_load_paper_positions_fallback(tmp_path):
    acc = tmp_path / "accounts" / "u2"
    acc.mkdir(parents=True)
    (acc / "paper.json").write_text(json.dumps({
        "positions": {"600000": {"code": "600000", "qty": 100, "mark": 10.0, "cost_price": 9.0}}
    }), encoding="utf-8")
    data = risk.load_input(data_dir=str(tmp_path))
    assert len(data["positions"]) == 1
    assert data["positions"][0]["symbol"] == "600000"
    assert data["positions"][0]["price"] == 10.0
    assert data["positions"][0]["account"] == "u2"
