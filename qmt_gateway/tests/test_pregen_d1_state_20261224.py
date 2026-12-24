#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§NSHAPE-EVENT-QUANT 2026-12-24：D1 四态预烘契约测试。

钉住：
  1. 当日过滤：前一日的 d1_scores 行绝不冒充今天（absent）；
  2. 0 分中性：不写 news_event（保护旧 good_news_fade/因子缺失语义），
     只写 news_event_state=neutral + news_event_day；
  3. pending / negative / positive 三态各自键面；
  4. 旧库缺 state / level 列仍可回退（state=scored）；
  5. 北京墙钟固定 UTC+8，宿主机 TZ=UTC 也不漂移。
"""

import os
import sqlite3
import sys
from datetime import datetime, timedelta, timezone

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(os.path.dirname(HERE))
sys.path.insert(0, os.path.join(REPO, "scripts"))

import pregen_carrier_factors_gz as P  # noqa: E402


def _make_db(path, *, state_col=True, level_col=True):
    conn = sqlite3.connect(path)
    cols = ["code TEXT", "date TEXT", "score REAL", "reason TEXT",
            "created_at TEXT"]
    if level_col:
        cols.append("level TEXT")
    if state_col:
        cols.append("state TEXT")
    conn.execute("CREATE TABLE d1_scores (%s)" % ", ".join(cols))
    conn.commit()
    conn.close()


# 按可缺列 schema 向 d1_scores 插入一行夹具，旧库/新库共用。
def _insert(path, code, date, score, state=None, level="", *, state_col=True,
            level_col=True):
    conn = sqlite3.connect(path)
    cols = ["code", "date", "score", "reason", "created_at"]
    vals = [code, date, score, "", "2026-12-24 09:00:00"]
    if level_col:
        cols.append("level")
        vals.append(level)
    if state_col:
        cols.append("state")
        vals.append(state)
    conn.execute("INSERT INTO d1_scores(%s) VALUES (%s)" % (
        ",".join(cols), ",".join("?" for _ in vals)), vals)
    conn.commit()
    conn.close()


def _bake(tmp_path, monkeypatch, day="20261224", **kw):
    dbp = str(tmp_path / "trading.db")
    if not os.path.exists(dbp):
        _make_db(dbp)
    monkeypatch.setattr(P, "LOCAL_DB", dbp)
    P._D1_SCHEMA_CACHE.clear()
    out = {}
    P._bake_d1_state(out, "600580", day)
    return out, dbp


def test_positive_today_carries_legacy_and_state(tmp_path, monkeypatch):
    dbp = str(tmp_path / "trading.db")
    _make_db(dbp)
    _insert(dbp, "600580", "2026-12-24", 18.0, "scored", "板块")
    out, _ = _bake(tmp_path, monkeypatch)
    assert out["news_event"] == 18.0
    assert out["news_event_state"] == "positive"
    assert out["news_day"] == "20261224"
    assert out["news_propagation"] is True
    assert "news_negative" not in out


def test_zero_score_neutral_does_not_write_news_event(tmp_path, monkeypatch):
    dbp = str(tmp_path / "trading.db")
    _make_db(dbp)
    _insert(dbp, "600580", "2026-12-24", 0.0, "scored", "个股")
    out, _ = _bake(tmp_path, monkeypatch)
    assert "news_event" not in out
    assert "news_negative" not in out
    assert "news_day" not in out
    assert out["news_event_state"] == "neutral"
    assert out["news_event_day"] == "20261224"
    assert "news_propagation" not in out


def test_pending_writes_state_only(tmp_path, monkeypatch):
    dbp = str(tmp_path / "trading.db")
    _make_db(dbp)
    _insert(dbp, "600580", "2026-12-24", 0.0, "pending", "个股")
    out, _ = _bake(tmp_path, monkeypatch)
    assert out["news_event_state"] == "pending"
    assert out["news_event_day"] == "20261224"
    assert "news_event" not in out
    assert "news_negative" not in out
    assert "news_day" not in out


def test_negative_keeps_legacy_keys_and_marks_state(tmp_path, monkeypatch):
    dbp = str(tmp_path / "trading.db")
    _make_db(dbp)
    _insert(dbp, "600580", "2026-12-24", -23.0, "scored", "板块")
    out, _ = _bake(tmp_path, monkeypatch)
    assert out["news_event"] == -23.0
    assert out["news_negative"] is True
    assert out["news_event_state"] == "negative"
    assert out["news_day"] == "20261224"
    assert out["news_propagation"] is True


def test_stale_row_is_absent_never_reused(tmp_path, monkeypatch):
    dbp = str(tmp_path / "trading.db")
    _make_db(dbp)
    _insert(dbp, "600580", "2026-12-23", 21.0, "scored", "板块")
    out, _ = _bake(tmp_path, monkeypatch)
    assert out == {"news_event_state": "absent"}


def test_compact_date_spelling_still_today(tmp_path, monkeypatch):
    dbp = str(tmp_path / "trading.db")
    _make_db(dbp)
    _insert(dbp, "600580", "20261224", 12.0, "scored", "")
    out, _ = _bake(tmp_path, monkeypatch)
    assert out["news_event"] == 12.0
    assert out["news_event_state"] == "positive"


def test_old_db_without_state_or_level_columns(tmp_path, monkeypatch):
    dbp = str(tmp_path / "trading.db")
    _make_db(dbp, state_col=False, level_col=False)
    _insert(dbp, "600580", "2026-12-24", 9.0, state_col=False, level_col=False)
    out, _ = _bake(tmp_path, monkeypatch)
    assert out["news_event"] == 9.0
    assert out["news_event_state"] == "positive"
    assert "news_propagation" not in out


def test_defensive_day_mismatch_returns_absent(tmp_path, monkeypatch):
    """即便查询替身返回非当日行，也必须在防御式校验处拒绝。"""
    dbp = str(tmp_path / "trading.db")
    _make_db(dbp)
    monkeypatch.setattr(P, "LOCAL_DB", dbp)
    P._D1_SCHEMA_CACHE.clear()
    monkeypatch.setattr(P, "_d1_row_on_day",
                        lambda code6, date_val, cols: (30.0, "2026-12-23", "", "scored"))
    out = {}
    P._bake_d1_state(out, "600580", "20261224")
    assert out == {"news_event_state": "absent"}


def test_beijing_clock_is_fixed_offset():
    assert P._BEIJING_TZ == timezone(timedelta(hours=8))
    now_dash = P._beijing_day_dash()
    want = datetime.now(timezone(timedelta(hours=8))).strftime("%Y-%m-%d")
    assert now_dash == want
    assert P._beijing_day() == want.replace("-", "")
    assert P._beijing_iso().endswith("+08:00")
