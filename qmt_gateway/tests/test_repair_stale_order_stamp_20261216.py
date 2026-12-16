# -*- coding: utf-8 -*-
"""§3.G 历史脏行清理脚本（scripts/repair_stale_order_stamp_20261216.py）回归锁。

这条脚本会**删生产库的 orders 行**，所以每一条"不删"与"前置守卫"都要被钉住：
  * 三条指纹必须同时成立（今日前缀 + ext: + 未来时刻 + 前一交易日同秒同码同向同价）才删；
  * 未命中指纹的未来行只列不删（含非 ext: 行、昨日没有对应行的孤立未来行）；
  * 多账号逐 uid 分组计数，不写死任何 uid；
  * 缺省 dry-run 一个字节都不许写；--apply 不配 --expect-count 或数不符直接退出；
  * --apply 前必须落 DB 备份，每删一行写一条 opslog（repair_stale_order）；
  * fills 的未来行只出清单、绝不自动删。
"""

import importlib.util
import os
import sqlite3

import pytest

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))
SCRIPT = os.path.join(ROOT, "scripts", "repair_stale_order_stamp_20261216.py")


def load_script():
    spec = importlib.util.spec_from_file_location("repair_stale_order_stamp", SCRIPT)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


@pytest.fixture()
def db_path(tmp_path):
    path = str(tmp_path / "live.db")
    con = sqlite3.connect(path)
    con.executescript(
        """
        CREATE TABLE orders (
            order_id TEXT PRIMARY KEY,
            signal_id TEXT NOT NULL,
            code TEXT NOT NULL,
            side TEXT NOT NULL,
            status TEXT NOT NULL,
            price REAL,
            qty INTEGER NOT NULL DEFAULT 0,
            created_at TEXT NOT NULL,
            user_id TEXT DEFAULT ''
        );
        CREATE TABLE fills (
            id INTEGER PRIMARY KEY AUTOINCREMENT,
            order_id TEXT NOT NULL,
            trade_id TEXT DEFAULT '',
            code TEXT NOT NULL,
            side TEXT NOT NULL,
            price REAL NOT NULL DEFAULT 0,
            qty INTEGER NOT NULL DEFAULT 0,
            traded_at TEXT NOT NULL,
            user_id TEXT DEFAULT ''
        );
        """
    )
    con.commit()
    con.close()
    return path


def seed(con, table, rows):
    for row in rows:
        cols = ",".join(row.keys())
        marks = ",".join("?" * len(row))
        con.execute("INSERT INTO %s (%s) VALUES (%s)" % (table, cols, marks), tuple(row.values()))
    con.commit()


def seed_scenario(db_path):
    """两账号场景：每账号各 1 条可删指纹行 + 各种不该删的行 + 1 条 fills 未来行。"""
    con = sqlite3.connect(db_path)
    seed(
        con,
        "orders",
        [
            # 昨日真相行（保留）
            {"order_id": "E-OLD-U1", "signal_id": "ext:20261215:1253", "code": "000034.SZ",
             "side": "买入", "status": "已成", "price": 21.89, "qty": 900,
             "created_at": "2026-12-15 14:51:48", "user_id": "u1"},
            # u1 可删：三条指纹全中
            {"order_id": "E-BAD-U1", "signal_id": "ext:20261216:1253", "code": "000034.SZ",
             "side": "买入", "status": "已报", "price": 21.89, "qty": 0,
             "created_at": "2026-12-16 14:51:48", "user_id": "u1"},
            # u1 不删：未来但上一交易日没有同秒同价行
            {"order_id": "E-ORPHAN-U1", "signal_id": "ext:20261216:3001", "code": "000001.SZ",
             "side": "买入", "status": "已报", "price": 10.0, "qty": 100,
             "created_at": "2026-12-16 15:00:00", "user_id": "u1"},
            # u1 不删：未来但不是 ext:（sys 单）
            {"order_id": "SYS-FUT-U1", "signal_id": "buy:600000.SH:dragon:20261216", "code": "600000.SH",
             "side": "买入", "status": "已报", "price": 10.0, "qty": 100,
             "created_at": "2026-12-16 14:52:00", "user_id": "u1"},
            # u1 不删：今日 ext: 但时刻在过去，不是未来行
            {"order_id": "E-PAST-U1", "signal_id": "ext:20261216:0100", "code": "000001.SZ",
             "side": "买入", "status": "已成", "price": 10.0, "qty": 100,
             "created_at": "2026-12-16 09:00:00", "user_id": "u1"},
            # u2 昨日真相行 + 可删行（不同账号同秒，验证按 uid 分组）
            {"order_id": "E-OLD-U2", "signal_id": "ext:20261215:900", "code": "600000.SH",
             "side": "卖出", "status": "已成", "price": 10.0, "qty": 200,
             "created_at": "2026-12-15 14:51:48", "user_id": "u2"},
            {"order_id": "E-BAD-U2", "signal_id": "ext:20261216:900", "code": "600000.SH",
             "side": "卖出", "status": "已撤", "price": 10.0, "qty": 0,
             "created_at": "2026-12-16 14:51:48", "user_id": "u2"},
            # u2 不删：与昨日同秒但价格不同（指纹 3 的 price 维度）
            {"order_id": "E-PRICE-U2", "signal_id": "ext:20261216:901", "code": "600000.SH",
             "side": "卖出", "status": "已报", "price": 11.0, "qty": 100,
             "created_at": "2026-12-16 14:51:48", "user_id": "u2"},
        ],
    )
    seed(
        con,
        "fills",
        [
            {"order_id": "F-OLD", "trade_id": "T-OLD", "code": "000034.SZ", "side": "买入",
             "price": 21.89, "qty": 900, "traded_at": "2026-12-15 14:52:00", "user_id": "u1"},
            {"order_id": "F-FUT", "trade_id": "T-FUT", "code": "000034.SZ", "side": "买入",
             "price": 21.89, "qty": 100, "traded_at": "2026-12-16 14:55:00", "user_id": "u1"},
        ],
    )
    con.close()


def run_main(mod, argv):
    old = list(os.sys.argv)
    try:
        os.sys.argv = ["repair"] + list(argv)
        return mod.main(argv)
    finally:
        os.sys.argv = old


def count_orders(db_path):
    con = sqlite3.connect(db_path)
    try:
        return con.execute("SELECT COUNT(*) FROM orders").fetchone()[0]
    finally:
        con.close()


def test_prev_trading_day_weekends_and_holidays():
    mod = load_script()
    assert mod.prev_trading_day("2026-12-16") == "2026-12-15", "周三前一交易日应为周二"
    assert mod.prev_trading_day("2026-12-14") == "2026-12-11", "周一前一交易日应跳过周末到周五"
    assert mod.prev_trading_day("2026-12-16", {"20261215"}) == "2026-12-14", "日历休市日要跳过"


def test_dry_run_groups_by_uid_lists_unmatched_and_writes_nothing(db_path, capsys):
    mod = load_script()
    seed_scenario(db_path)
    before = count_orders(db_path)
    rc = run_main(mod, ["--db", db_path, "--day", "2026-12-16", "--report-time", "10:06:00"])
    assert rc == 0
    out = capsys.readouterr().out
    assert "=== uid=u1 ===" in out and "=== uid=u2 ===" in out, "dry-run 必须按 uid 分组"
    # u1：今日 4 行（1 行可删 + 3 行未来保留）；u2：今日 2 行（1 行可删 + 1 行价格不符）。
    assert "today_rows=4  future_rows=3  fingerprint_matches=1" in out
    assert "today_rows=2  future_rows=2  fingerprint_matches=1" in out
    assert "today_rows=6  future_rows=5  fingerprint_matches=2" in out
    assert "DELETE order_id=E-BAD-U1" in out and "DELETE order_id=E-BAD-U2" in out
    assert "E-ORPHAN-U1" in out and "E-PRICE-U2" in out and "FUTURE_KEEP" in out, \
        "未命中指纹的未来行必须列出但不删"
    assert "SYS-FUT-U1" in out, "非 ext: 未来行也要列出供人工确认"
    assert "E-PAST-U1" not in out, "过去时刻行不该进未来清单"
    assert "FILL_FUTURE id=" in out and "T-FUT" in out, "fills 未来行只列清单"
    assert "REPAIR_RESULT=DRYRUN fingerprint_matches=2 fills_future=1" in out
    assert count_orders(db_path) == before, "dry-run 一个字节都不许写"
    leftovers = [f for f in os.listdir(os.path.dirname(db_path)) if f.startswith("live.db.")]
    assert not leftovers, "dry-run 不应生成备份文件: %v" % leftovers
    con = sqlite3.connect(db_path)
    assert con.execute("SELECT COUNT(*) FROM fills").fetchone()[0] == 2
    con.close()


def test_apply_requires_expect_count_and_matches(db_path, capsys):
    mod = load_script()
    seed_scenario(db_path)
    before = count_orders(db_path)
    rc = run_main(mod, ["--db", db_path, "--day", "2026-12-16", "--report-time", "10:06:00", "--apply"])
    assert rc == 2
    assert "reason=expect_count_required" in capsys.readouterr().out
    assert count_orders(db_path) == before, "缺 expect-count 不许删任何行"

    rc = run_main(mod, ["--db", db_path, "--day", "2026-12-16", "--report-time", "10:06:00",
                        "--apply", "--expect-count=3"])
    assert rc == 2
    assert "reason=count_mismatch expect=3 actual=2" in capsys.readouterr().out
    assert count_orders(db_path) == before, "计数不符不许删任何行"


def test_apply_deletes_only_fingerprint_rows_backs_up_and_logs(db_path, capsys):
    mod = load_script()
    seed_scenario(db_path)
    progress = os.path.join(os.path.dirname(db_path), "PROGRESS.md")
    # 显式钉住 --data-dir：隔离其它用例可能遗留的 QUANT_DATA_DIR 环境变量。
    rc = run_main(mod, ["--db", db_path, "--data-dir", os.path.dirname(db_path),
                        "--day", "2026-12-16", "--report-time", "10:06:00",
                        "--apply", "--expect-count=2", "--progress-md", progress])
    assert rc == 0
    out = capsys.readouterr().out
    assert "REPAIR_RESULT=APPLIED deleted=2" in out

    con = sqlite3.connect(db_path)
    left = {r[0] for r in con.execute("SELECT order_id FROM orders")}
    con.close()
    assert "E-BAD-U1" not in left and "E-BAD-U2" not in left, "指纹命中的脏行必须被删"
    assert {"E-OLD-U1", "E-OLD-U2", "E-ORPHAN-U1", "SYS-FUT-U1", "E-PAST-U1", "E-PRICE-U2"} <= left, \
        "真相行/未命中指纹行/非未来行/非 ext: 行一律保留"

    # fills 一行都不能动
    con = sqlite3.connect(db_path)
    fill_ids = {r[0] for r in con.execute("SELECT trade_id FROM fills")}
    con.close()
    assert fill_ids == {"T-OLD", "T-FUT"}, "fills 未来行只列不删"

    root = os.path.dirname(db_path)
    db_backups = [f for f in os.listdir(root) if ".pre-repairstale-" in f and f.endswith(".bak")]
    json_backups = [f for f in os.listdir(root) if ".repairstale-" in f and f.endswith(".json")]
    assert len(db_backups) == 1, "apply 前必须落 DB 备份"
    assert len(json_backups) == 1, "待删行 JSON 备份必须生成"
    # 备份里必须仍有被删的两行（可回查）
    bcon = sqlite3.connect(os.path.join(root, db_backups[0]))
    backed_up = {r[0] for r in bcon.execute("SELECT order_id FROM orders")}
    bcon.close()
    assert {"E-BAD-U1", "E-BAD-U2"} <= backed_up

    ops_dir = os.path.join(root, "opslog")
    logs = [f for f in os.listdir(ops_dir) if f.startswith("opslog-")]
    assert len(logs) == 1
    text = open(os.path.join(ops_dir, logs[0]), encoding="utf-8").read()
    assert text.count("[repair_stale_order]") == 2, "每删一行必须落一条 repair_stale_order"
    assert "uid=u1" in text and "uid=u2" in text
    assert "E-BAD-U1" in text and "E-BAD-U2" in text
    progress_text = open(progress, encoding="utf-8").read()
    assert "§3.G repair_stale_order 删除清单" in progress_text
    assert "deleted=2" in progress_text and "E-BAD-U1" in progress_text and "E-BAD-U2" in progress_text

    # 再跑一次应已幂等（matches=0）
    rc = run_main(mod, ["--db", db_path, "--day", "2026-12-16", "--report-time", "10:06:00"])
    out2 = capsys.readouterr().out
    assert rc == 0 and "fingerprint_matches=0 " in out2
