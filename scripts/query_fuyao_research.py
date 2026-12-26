#!/usr/bin/env python3
"""只读查询福耀竞价研究表（§FUYAO-AUCTION-RESEARCH / 方案 §7.4 研究侧只读入口）。

纪律：
  - 仅以 SQLite URI ``mode=ro`` 打开数据库，并开启 ``PRAGMA query_only = ON``；
  - 表名只许白名单（ths_auction_research / ths_auction_benchmark），参数全部绑定；
  - 不写 precalc / risk_list / PARAMS，不访问任何网络，不注册定时任务。

用法：
  python3 scripts/query_fuyao_research.py --db /var/lib/quant-trading-v2/trading.db \
      --table ths_auction_research --day 20261225 --limit 20
  python3 scripts/query_fuyao_research.py --selftest
"""

import argparse
import json
import os
import sqlite3
import sys
import tempfile

ALLOWED_TABLES = ("ths_auction_research", "ths_auction_benchmark")


def query_research(db_path, table, day=None, code=None, limit=20):
    """以只读模式查询研究表并返回 dict 行列表。"""
    if table not in ALLOWED_TABLES:
        raise ValueError("table not in research whitelist: %s" % table)
    if not os.path.isfile(db_path):
        raise FileNotFoundError("db not found: %s" % db_path)
    n = int(limit)
    if n < 1 or n > 1000:
        raise ValueError("limit must be 1..1000")
    uri = "file:%s?mode=ro" % os.path.abspath(db_path)
    conn = sqlite3.connect(uri, uri=True, timeout=5)
    try:
        conn.execute("PRAGMA query_only = ON")
        sql = "SELECT * FROM %s" % table
        conds = []
        args = []
        if day:
            conds.append("day = ?")
            args.append(str(day).replace("-", ""))
        if code:
            raw = str(code).strip().upper()
            bare = raw.split(".")[0]
            conds.append("(ts_code = ? OR substr(ts_code, 1, 6) = ?)")
            args.extend([raw, bare])
        if conds:
            sql += " WHERE " + " AND ".join(conds)
        sql += " ORDER BY day DESC, ts_code ASC LIMIT ?"
        args.append(n)
        cur = conn.execute(sql, args)
        cols = [d[0] for d in cur.description or []]
        out = []
        for row in cur.fetchall():
            out.append(dict(zip(cols, row)))
        return out
    finally:
        conn.close()


def selftest():
    with tempfile.TemporaryDirectory(prefix="fuyao_q_selftest_") as td:
        db_path = os.path.join(td, "research.db")
        conn = sqlite3.connect(db_path)
        conn.execute(
            "CREATE TABLE ths_auction_research ("
            "day TEXT, ts_code TEXT, warn_type TEXT, warn_timestamp INTEGER, "
            "bid_price REAL, PRIMARY KEY (day, ts_code, warn_type, warn_timestamp))"
        )
        conn.execute(
            "CREATE TABLE ths_auction_benchmark ("
            "day TEXT, ts_code TEXT, auction_pct REAL, PRIMARY KEY (day, ts_code))"
        )
        conn.execute(
            "INSERT INTO ths_auction_research (day, ts_code, warn_type, warn_timestamp, bid_price) "
            "VALUES ('20261225', '600519.SH', '68710', 1793150100000, 1450.5)"
        )
        conn.execute(
            "INSERT INTO ths_auction_benchmark (day, ts_code, auction_pct) "
            "VALUES ('20261225', '600519.SH', 1.25)"
        )
        conn.commit()
        conn.close()
        rows = query_research(db_path, "ths_auction_research", day="2026-12-25", code="600519", limit=10)
        assert len(rows) == 1 and abs(rows[0]["bid_price"] - 1450.5) < 1e-6, rows
        rows2 = query_research(db_path, "ths_auction_benchmark", day="20261225", limit=5)
        assert len(rows2) == 1 and abs(rows2[0]["auction_pct"] - 1.25) < 1e-6, rows2
        # 验证只读连接拒绝写：mode=ro 下 INSERT 必须抛 OperationalError
        ro = sqlite3.connect("file:%s?mode=ro" % db_path, uri=True)
        try:
            write_blocked = False
            try:
                ro.execute("DELETE FROM ths_auction_research")
            except sqlite3.OperationalError:
                write_blocked = True
            assert write_blocked, "read-only connection allowed write"
        finally:
            ro.close()
    print("FUYAO_RESEARCH_QUERY_SELFTEST=OK")
    return 0


def main(argv=None):
    ap = argparse.ArgumentParser(description="只读查询福耀竞价研究表")
    ap.add_argument("--db", default=os.environ.get("QUANT_DB", "/var/lib/quant-trading-v2/trading.db"))
    ap.add_argument("--table", default="ths_auction_research", choices=ALLOWED_TABLES)
    ap.add_argument("--day", default=None, help="YYYYMMDD 或 YYYY-MM-DD")
    ap.add_argument("--code", default=None, help="ts_code（支持 600519.SH 或 600519）")
    ap.add_argument("--limit", type=int, default=20)
    ap.add_argument("--selftest", action="store_true")
    args = ap.parse_args(argv)
    if args.selftest:
        return selftest()
    rows = query_research(args.db, args.table, args.day, args.code, args.limit)
    print("FUYAO_RESEARCH_QUERY_OK table=%s rows=%d" % (args.table, len(rows)), file=sys.stderr)
    print(json.dumps(rows, ensure_ascii=False, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
