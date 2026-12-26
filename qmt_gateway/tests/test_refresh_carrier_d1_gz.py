#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§NSHAPE-LIVE-D1（2026-12-26）：盘中 D1 刷新脚本测试。

钉住：
1. 四态与 _bake_d1_state 逐键一致（positive/neutral/negative/pending/absent）；
2. 当日精确过滤（昨日行不冒充今天）；
3. day 不匹配时不动产物；
4. 原子写与幂等（连跑两次第二次 changed=0）；
5. DB/_q 异常或文件损坏时 fail-safe（返回 0、产物字节不变、_q 恢复、无 tmpp）；
6. d1_digest 键序无关 / D1 变化必变 / 非 D1 不变 / absent 行参与摘要；
7. 脚本纯 ASCII 且只读（无写 SQL）。
"""

import importlib.util
import json
import os
import sqlite3
import sys

import pytest

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(os.path.dirname(HERE))
SCRIPTS = os.path.join(REPO, "scripts")
sys.path.insert(0, SCRIPTS)

import pregen_carrier_factors_gz as P  # noqa: E402

SPEC = importlib.util.spec_from_file_location(
    "refresh_carrier_d1_gz", os.path.join(SCRIPTS, "refresh_carrier_d1_gz.py"))
R = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(R)

SPEC_HR = importlib.util.spec_from_file_location(
    "hot_reload_d1_digest", os.path.join(SCRIPTS, "carrier_hot_reload_gz.py"))
HR = importlib.util.module_from_spec(SPEC_HR)
SPEC_HR.loader.exec_module(HR)

D1_KEYS = ("news_event", "news_event_state", "news_day",
           "news_event_day", "news_negative", "news_propagation")


def _make_db(path, rows):
    conn = sqlite3.connect(path)
    conn.execute(
        "CREATE TABLE d1_scores (code TEXT, date TEXT, score REAL, reason TEXT,"
        " created_at TEXT, level TEXT, state TEXT)")
    for row in rows:
        conn.execute(
            "INSERT INTO d1_scores(code,date,score,reason,created_at,level,state)"
            " VALUES (?,?,?,?,?,?,?)",
            (row[0], row[1], row[2], "", "2026-12-26 09:00:00",
             row[3] if len(row) > 3 else "", row[4] if len(row) > 4 else "scored"))
    conn.commit()
    conn.close()


def _artifact(tmp_path, day, precalc):
    build = tmp_path / "build"
    gw = build / "qmt_gateway"
    gw.mkdir(parents=True, exist_ok=True)
    path = gw / "local_executor_precalc.json"
    path.write_text(json.dumps({"day": day, "precalc": precalc}, ensure_ascii=True),
                    encoding="utf-8")
    return str(build), path


def test_refresh_four_states_match_bake_d1_state(tmp_path, monkeypatch):
    dbp = str(tmp_path / "trading.db")
    _make_db(dbp, [
        ("600001", "2026-12-26", 18.0, "板块", "scored"),
        ("600002", "2026-12-26", 0.0, "个股", "scored"),
        ("600003", "2026-12-26", -12.0, "板块", "scored"),
        ("600004", "2026-12-26", 0.0, "个股", "pending"),
    ])
    precalc = {c: {"close": 10.0} for c in
               ("600001", "600002", "600003", "600004", "600005")}
    build, path = _artifact(tmp_path, "20261226", precalc)
    monkeypatch.setattr(P, "LOCAL_DB", dbp)
    P._D1_SCHEMA_CACHE.clear()
    # 5 票都会写入新 D1 键（含 absent 也写 news_event_state=absent）⇒ changed=5
    changed = R.refresh(build, dbp, day="20261226")
    assert changed == 5
    doc = json.loads(path.read_text(encoding="utf-8"))
    item = doc["precalc"]
    assert item["600001"]["news_event"] == 18.0
    assert item["600001"]["news_event_state"] == "positive"
    assert item["600001"]["news_propagation"] is True
    assert "news_event" not in item["600002"]
    assert item["600002"]["news_event_state"] == "neutral"
    assert item["600002"]["news_event_day"] == "20261226"
    assert item["600003"]["news_negative"] is True
    assert item["600003"]["news_event_state"] == "negative"
    assert item["600004"]["news_event_state"] == "pending"
    assert "news_event" not in item["600004"]
    assert item["600005"]["news_event_state"] == "absent"
    # 四态键面与直接调用 _bake_d1_state 逐键一致
    for code in item:
        expected = {"close": 10.0}
        P._bake_d1_state(expected, code, "20261226")
        assert {k: item[code].get(k) for k in D1_KEYS} == \
               {k: expected.get(k) for k in D1_KEYS}, code


def test_refresh_only_today_rows(tmp_path, monkeypatch):
    dbp = str(tmp_path / "trading.db")
    _make_db(dbp, [
        ("600001", "2026-12-25", 25.0, "板块", "scored"),  # 昨日行
        ("600002", "2026-12-26", 30.0, "板块", "scored"),  # 今日行
    ])
    precalc = {"600001": {}, "600002": {}}
    build, path = _artifact(tmp_path, "20261226", precalc)
    monkeypatch.setattr(P, "LOCAL_DB", dbp)
    P._D1_SCHEMA_CACHE.clear()
    R.refresh(build, dbp, day="20261226")
    item = json.loads(path.read_text(encoding="utf-8"))["precalc"]
    assert item["600001"]["news_event_state"] == "absent"
    assert "news_event" not in item["600001"]
    assert item["600002"]["news_event_state"] == "positive"
    assert item["600002"]["news_event"] == 30.0


def test_refresh_day_mismatch_leaves_artifact(tmp_path, monkeypatch):
    dbp = str(tmp_path / "trading.db")
    _make_db(dbp, [("600001", "2026-12-25", 25.0, "板块", "scored")])
    build, path = _artifact(tmp_path, "20261225", {"600001": {}})
    before = path.read_bytes()
    monkeypatch.setattr(P, "LOCAL_DB", dbp)
    assert R.refresh(build, dbp, day="20261226") == 0
    assert path.read_bytes() == before


def test_refresh_atomic_and_idempotent(tmp_path, monkeypatch):
    dbp = str(tmp_path / "trading.db")
    _make_db(dbp, [("600001", "2026-12-26", 18.0, "板块", "scored")])
    build, path = _artifact(tmp_path, "20261226", {"600001": {}, "600002": {}})
    monkeypatch.setattr(P, "LOCAL_DB", dbp)
    P._D1_SCHEMA_CACHE.clear()
    # 两票均新增 D1 键（600002 无行 → absent）⇒ 首跑 changed=2，复跑幂等 0
    assert R.refresh(build, dbp, day="20261226") == 2
    assert R.refresh(build, dbp, day="20261226") == 0
    assert not os.path.exists(str(path) + ".d1.tmp")
    doc = json.loads(path.read_text(encoding="utf-8"))
    assert doc["day"] == "20261226"
    assert set(doc["precalc"]) == {"600001", "600002"}


def test_refresh_db_failure_fail_safe(tmp_path, monkeypatch, capsys):
    dbp = str(tmp_path / "trading.db")
    _make_db(dbp, [("600001", "2026-12-26", 18.0, "板块", "scored")])
    build, path = _artifact(tmp_path, "20261226", {"600001": {}})
    before = path.read_bytes()
    # _q 返回 None 仿真（原实现会静默把所有票写成 absent）
    monkeypatch.setattr(P, "LOCAL_DB", dbp)
    sentinel = lambda sql, args: None  # noqa: E731
    monkeypatch.setattr(P, "_q", sentinel)
    with pytest.raises(RuntimeError):
        R.refresh(build, dbp, day="20261226")
    assert P._q is sentinel
    assert path.read_bytes() == before
    assert not os.path.exists(str(path) + ".d1.tmp")
    # 文件损坏 / main fail-safe：返回 0，不改产物
    path.write_bytes(b"{not-json")
    monkeypatch.setenv("CARRIER_BUILD_DIR", build)
    monkeypatch.setenv("PREGEN_LOCAL_DB", dbp)
    assert R.main() == 0
    out = capsys.readouterr().out
    assert "D1_REFRESH_FAIL" in out
    assert path.read_bytes() == b"{not-json"


# 校验 D1 摘要对内容稳定、对分值/状态变化敏感（刷新脚本指纹口径）。
def test_d1_digest_stable_and_sensitive():
    a = {
        "600001": {"close": 10.0, "news_event_state": "positive", "news_event": 18.0},
        "600002": {"close": 20.0, "news_event_state": "absent"},
    }
    b = {
        "600002": {"news_event_state": "absent", "close": 20.0},
        "600001": {"news_event": 18.0, "close": 10.0, "news_event_state": "positive"},
    }
    assert HR.d1_digest(a) == HR.d1_digest(b)
    c = json.loads(json.dumps(a))
    c["600001"]["news_event"] = 24.0
    assert HR.d1_digest(c) != HR.d1_digest(a)
    d = json.loads(json.dumps(a))
    d["600001"]["close"] = 11.0
    assert HR.d1_digest(d) == HR.d1_digest(a)
    # absent-only 行也参与摘要（1347 行全 absent 也会产生稳定摘要）
    many = {"%06d" % i: {"news_event_state": "absent"} for i in range(1, 1348)}
    assert len(HR.d1_digest(many)) == 16
    many2 = json.loads(json.dumps(many))
    many2["000001"]["news_event_state"] = "neutral"
    assert HR.d1_digest(many2) != HR.d1_digest(many)


def test_refresh_script_ascii_and_read_only():
    path = os.path.join(SCRIPTS, "refresh_carrier_d1_gz.py")
    raw = open(path, "rb").read()
    assert all(byte < 128 for byte in raw)
    text = raw.decode("ascii")
    assert "mode=ro" in text
    for tok in ("INSERT", "UPDATE ", "DELETE "):
        assert tok not in text
