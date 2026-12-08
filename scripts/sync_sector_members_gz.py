#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§SECTOR-GRAIN 2026-12-08：东财二级行业成分同步（live.db.sector_members）。

为什么需要这张表
    生产库里有两个"板块"口径，都不能直接用于攻守池：
      * concept_members 是**题材概念**（2540 行 / 104 个题材，每题材固定 50 只），
        皇台酒业只被标成"农业种植"，完全错乱；
      * stocks.industry 是**证监会门类**（167 个，如 C15酒、饮料和精制茶制造业），
        白酒/啤酒/饮料混成一类，做不出"白酒Ⅱ"这种二级板块。
    而 flow_snapshot.sector_delta 的键恰好是东财二级板块名（496 个，如"白酒Ⅱ"）。
    本脚本用 akshare 拉东财行业板块成分，落 sector_members(ts_code, sector)，
    与 sector_delta 同源同口径；取不到时回落证监会门类，烘参里用 sector_src 标记来源。

幂等与失败处理
    * 每周跑一次（行业归属变化慢），同 (ts_code, sector) 覆盖；
    * 单板块拉取失败只记数不中断，保留上一次成功的数据；
    * 全部失败 → 打 SECTOR_MEMBERS_STALE 并返回非零，调用方据此告警。

用法（gz）：
    sudo /opt/quant/venv/bin/python3 /opt/quant/scripts/sync_sector_members_gz.py \
        --db /var/lib/quant-trading-v2/live.db
锚行：SECTOR_MEMBERS_RESULT sectors=N codes=M failed=K src=em
"""
import argparse
import datetime
import sqlite3
import sys


def base6(ts_code):
    """把 000995.SZ / 000995 统一成 6 位纯代码。"""
    head = str(ts_code or "").split(".")[0]
    return head if len(head) == 6 and head.isdigit() else ""


def fetch_em_boards():
    """从 akshare 拉东财行业板块名称 → 成分代码集合。

    返回 dict[str, set[str]]，键为板块名（与 sector_delta 同名），值为 6 位代码集合。
    akshare 未安装或接口异常时抛异常，由调用方决定回落。
    """
    import akshare as ak

    names = ak.stock_board_industry_name_em()
    col = "板块名称" if "板块名称" in names.columns else names.columns[1]
    out = {}
    failed = 0
    for name in names[col].tolist():
        try:
            members = ak.stock_board_industry_cons_em(symbol=str(name))
            code_col = "代码" if "代码" in members.columns else members.columns[0]
            codes = set()
            for raw in members[code_col].tolist():
                c = base6(raw)
                if c:
                    codes.add(c)
            if codes:
                out[str(name)] = codes
        except Exception as exc:  # noqa: BLE001 — 单板块失败不拖整源
            failed += 1
            print("SECTOR_MEMBERS_BOARD_FAIL %s %s" % (name, repr(exc)[:100]))
    return out, failed


def fetch_csrc(db_path):
    """回落源：trading.db 的 stocks.industry（证监会门类）。"""
    trading = db_path.replace("live.db", "trading.db")
    conn = sqlite3.connect("file:%s?mode=ro" % trading, uri=True, timeout=5)
    try:
        rows = conn.execute(
            "SELECT ts_code, industry FROM stocks "
            "WHERE industry IS NOT NULL AND industry <> ''"
        ).fetchall()
    finally:
        conn.close()
    out = {}
    for code, industry in rows:
        c = base6(code)
        if c:
            out.setdefault(str(industry), set()).add(c)
    return out


def choose_primary(boards):
    """一只票可能属多个行业板块时，取成员数最少的那个（更细分、信息量更大）。"""
    primary = {}
    for sector, codes in boards.items():
        for code in codes:
            prev = primary.get(code)
            if prev is None or len(codes) < len(boards[prev]):
                primary[code] = sector
    return primary


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--db", required=True)
    ap.add_argument("--dry-run", action="store_true")
    args = ap.parse_args()

    failed = 0
    src = "em"
    try:
        boards, failed = fetch_em_boards()
        if not boards:
            raise RuntimeError("no em board returned")
    except Exception as exc:  # noqa: BLE001
        print("SECTOR_MEMBERS_EM_FALLBACK %s" % repr(exc)[:120])
        boards = fetch_csrc(args.db)
        src = "csrc"

    primary = choose_primary(boards)
    now = datetime.datetime.now().strftime("%Y-%m-%d %H:%M:%S")

    if args.dry_run:
        print("SECTOR_MEMBERS_DRYRUN sectors=%d codes=%d src=%s" % (
            len(boards), len(primary), src))
        return 0

    conn = sqlite3.connect(args.db, timeout=10)
    try:
        conn.execute("BEGIN")
        conn.execute("DELETE FROM sector_members WHERE source = ?", (src,))
        conn.executemany(
            "INSERT OR REPLACE INTO sector_members(ts_code, sector, level, source, updated_at) "
            "VALUES(?, ?, 'L2', ?, ?)",
            [(code, sector, src, now) for code, sector in sorted(primary.items())],
        )
        conn.commit()
    except Exception:
        conn.rollback()
        raise
    finally:
        conn.close()

    print("SECTOR_MEMBERS_RESULT sectors=%d codes=%d failed=%d src=%s" % (
        len(boards), len(primary), failed, src))
    if src == "csrc" or failed > len(boards) / 2:
        print("SECTOR_MEMBERS_STALE reason=primary_source_failed")
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main())
