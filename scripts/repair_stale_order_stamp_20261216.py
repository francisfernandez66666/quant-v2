#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§3.G 历史脏行清理：按错误日期（今天）落库的昨日重复委托（2026-12-16 批）。

## 为什么需要它

旧盒子导出只有 `HH:MM:SS`（没有行内日期），且 `_latest_export` 会在今日导出还是空壳时
退回昨日文件。云端 handler 用 `reportStampFromParts` 把"今天"的日期盖在昨日导出的时刻上
⇒ 昨日那笔委托被插成"今天 14:51:48"的未来行（重复投递，真相仍在昨天那行）。
F-1 修复后新行不会再错日，但修复前已经落库的脏行只能靠本脚本按指纹清理。

## 判定指纹（三条同时成立才删）

1. `created_at LIKE '<day>%'` 且 `signal_id LIKE 'ext:%'`；
2. `substr(created_at,12,8) > <report-time>`（"未来"时刻）；
3. 前一交易日存在 `user_id/code/side/price` 相同、`substr(created_at,12,8)` 同秒的行
   （证明它是昨日那笔的重复投递，正确那行还在昨天）。

## 账号通用

脚本先 `select distinct user_id from orders` 逐账号计算与计数，**不写死任何 uid**；
dry-run 输出按 uid 分组（空 `user_id` 显示为 `(global)`，机器键仍用原始值）。
`--apply` 必须配 `--expect-count=<dry-run 的 fingerprint_matches 总数>`，数不符直接退出；
写前强制对 `live.db` 做 SQLite `.backup()`，并另存一份待删行 JSON 备份。
每删一行在 `<dataDir>/opslog/opslog-YYYYMMDD.log` 追加一条 `repair_stale_order` 行；
传 `--progress-md docs/PROGRESS.md` 时把删除清单（按 uid 分组）追加成 PROGRESS.md 的一节。

## 不碰 fills

成交腿的错误时间会被 `Unique(trade_id)` 判重挡掉，重发是幂等的；本脚本只在 dry-run/apply
时**列出** fills 里的未来行供人工确认，绝不自动删（成交行删错 = 丢盈亏）。

## 用法

    python3 scripts/repair_stale_order_stamp_20261216.py \
        --db /var/lib/quant-trading-v2/live.db \
        --day 2026-12-16 --report-time 10:06:00

    # 演练通过后（数字与 dry-run 一致才允许写）：
    python3 scripts/repair_stale_order_stamp_20261216.py \
        --db /var/lib/quant-trading-v2/live.db \
        --day 2026-12-16 --report-time 10:06:00 \
        --apply --expect-count=19
"""

import argparse
import json
import os
import sqlite3
import sys
import time
from datetime import datetime, timedelta, timezone

_BJ = timezone(timedelta(hours=8))


def now_bj():
    """当前北京时间（脚本可能跑在 UTC 主机上，日期口径必须走 +08:00）。"""
    return datetime.now(_BJ)


def normalize_day(text):
    """把 `YYYYMMDD` / `YYYY-MM-DD` 归一成 `YYYY-MM-DD`；非法直接抛 ValueError。"""
    raw = (text or "").strip()
    for fmt in ("%Y-%m-%d", "%Y%m%d"):
        try:
            return datetime.strptime(raw, fmt).strftime("%Y-%m-%d")
        except ValueError:
            continue
    raise ValueError("day 格式非法（期望 YYYY-MM-DD 或 YYYYMMDD）: %r" % (text,))


def normalize_clock(text):
    """把 `HH:MM:SS` / `HHMMSS` 归一成 `HH:MM:SS`；非法直接抛 ValueError。"""
    raw = (text or "").strip()
    for fmt in ("%H:%M:%S", "%H%M%S"):
        try:
            return datetime.strptime(raw, fmt).strftime("%H:%M:%S")
        except ValueError:
            continue
    raise ValueError("report-time 格式非法（期望 HH:MM:SS 或 HHMMSS）: %r" % (text,))


def load_closed_days(data_dir, calendar_path=""):
    """读 Go 落盘的 trading_calendar.json 的 closed_days；缺失/损坏返回 None（周末口径降级）。"""
    path = calendar_path or os.path.join(data_dir, "trading_calendar.json")
    try:
        with open(path, "r", encoding="utf-8") as fh:
            doc = json.load(fh)
        days = doc.get("closed_days")
        if isinstance(days, list):
            return {str(x) for x in days}
    except (OSError, ValueError, TypeError):
        pass
    return None


def prev_trading_day(day, closed_days=None):
    """返回 day（YYYY-MM-DD）的前一交易日：跳过周末与日历休市日（日历不可得时只看周末）。"""
    cur = datetime.strptime(day, "%Y-%m-%d")
    for _ in range(15):
        cur -= timedelta(days=1)
        if cur.weekday() >= 5:
            continue
        if closed_days is not None and cur.strftime("%Y%m%d") in closed_days:
            continue
        return cur.strftime("%Y-%m-%d")
    return cur.strftime("%Y-%m-%d")


def list_accounts(con):
    """orders 里出现过的全部 user_id（含空串=遗留全局行），不写死账号列表。"""
    rows = con.execute("SELECT DISTINCT COALESCE(user_id, '') FROM orders ORDER BY user_id").fetchall()
    return [r[0] for r in rows]


def _row_dict(row):
    return {k: row[k] for k in row.keys()}


def scan_account(con, uid, day, report_time, prev_day):
    """按指纹扫描单个账号，返回该账号的 today/future/matches/unmatched 明细。"""
    today_rows = con.execute(
        "SELECT rowid, order_id, signal_id, code, side, status, price, qty, created_at "
        "FROM orders WHERE COALESCE(user_id, '') = ? AND created_at LIKE ?",
        (uid, day + "%"),
    ).fetchall()
    future_rows = []
    matches = []
    unmatched = []
    for raw in today_rows:
        row = _row_dict(raw)
        clock = str(row.get("created_at") or "")[11:19]
        if clock <= report_time:
            continue
        future_rows.append(row)
        if not str(row.get("signal_id") or "").startswith("ext:"):
            unmatched.append(row)
            continue
        hit = con.execute(
            "SELECT 1 FROM orders WHERE COALESCE(user_id, '') = ? AND code = ? AND side = ? "
            "AND ABS(COALESCE(price, 0) - ?) < 0.000001 AND created_at LIKE ? "
            "AND substr(created_at, 12, 8) = ? LIMIT 1",
            (uid, row.get("code"), row.get("side"), float(row.get("price") or 0),
             prev_day + "%", clock),
        ).fetchone()
        if hit:
            row = dict(row, clock=clock, prev_day=prev_day)
            matches.append(row)
        else:
            unmatched.append(row)
    return {
        "uid": uid,
        "today_rows": len(today_rows),
        "future_rows": len(future_rows),
        "matches": matches,
        "unmatched": unmatched,
    }


def scan_future_fills(con, day, report_time):
    """列出 fills 里落在 day 且时刻晚于 report_time 的行（只列不删，成交删错=丢盈亏）。"""
    rows = con.execute(
        "SELECT id, order_id, trade_id, code, side, qty, price, traded_at, user_id "
        "FROM fills WHERE traded_at LIKE ? AND substr(traded_at, 12, 8) > ? "
        "ORDER BY traded_at, id",
        (day + "%", report_time),
    ).fetchall()
    return [_row_dict(r) for r in rows]


def _uid_label(uid):
    return uid if uid else "(global)"


def print_plan(plans, fill_rows, prev_day, report_time):
    """按 uid 分组打印 dry-run/apply 明细与总计数（机器可读汇总行在最后）。"""
    print("day=%s  prev_day=%s  report_time=%s" % (plans[0]["day"], prev_day, report_time))
    total_today = total_future = total_match = 0
    for plan in plans:
        uid = plan["uid"]
        print("=== uid=%s ===" % _uid_label(uid))
        print("today_rows=%d  future_rows=%d  fingerprint_matches=%d" % (
            plan["today_rows"], plan["future_rows"], len(plan["matches"])))
        for row in plan["matches"]:
            print("  DELETE order_id=%s signal_id=%s code=%s side=%s price=%s status=%s "
                  "created_at=%s prev_day=%s" % (
                      row.get("order_id"), row.get("signal_id"), row.get("code"),
                      row.get("side"), row.get("price"), row.get("status"),
                      row.get("created_at"), row.get("prev_day")))
        for row in plan["unmatched"]:
            print("  FUTURE_KEEP order_id=%s signal_id=%s code=%s side=%s price=%s status=%s "
                  "qty=%s created_at=%s" % (
                      row.get("order_id"), row.get("signal_id"), row.get("code"),
                      row.get("side"), row.get("price"), row.get("status"),
                      row.get("qty"), row.get("created_at")))
        total_today += plan["today_rows"]
        total_future += plan["future_rows"]
        total_match += len(plan["matches"])
    if fill_rows:
        print("=== fills_future (only listed, never deleted) ===")
        for row in fill_rows:
            print("  FILL_FUTURE id=%s order_id=%s trade_id=%s code=%s side=%s qty=%s "
                  "price=%s traded_at=%s uid=%s" % (
                      row.get("id"), row.get("order_id"), row.get("trade_id"),
                      row.get("code"), row.get("side"), row.get("qty"),
                      row.get("price"), row.get("traded_at"), _uid_label(row.get("user_id") or "")))
    print("fills_future=%d" % len(fill_rows))
    print("today_rows=%d  future_rows=%d  fingerprint_matches=%d" % (
        total_today, total_future, total_match))
    return total_match


def backup_database(con, backup_path):
    """用 SQLite 在线备份 API 落一份完整库快照（--apply 前强制）。"""
    dst = sqlite3.connect(backup_path)
    try:
        con.backup(dst)
    finally:
        dst.close()


def append_opslog(opslog_dir, tag, message):
    """best-effort 追加一行 opslog（格式同 internal/opslog；失败只打印告警不中断）。"""
    try:
        os.makedirs(opslog_dir, exist_ok=True)
        stamp = now_bj()
        path = os.path.join(opslog_dir, "opslog-%s.log" % stamp.strftime("%Y%m%d"))
        with open(path, "a", encoding="utf-8") as fh:
            fh.write("%s [%s] %s\n" % (stamp.strftime("%Y-%m-%d %H:%M:%S"), tag, message))
    except OSError as exc:
        print("WARN opslog_write_failed dir=%s err=%s" % (opslog_dir, exc))


def append_progress_report(path, deleted, day, prev_day, report_time):
    """把本次删除清单追加到 docs/PROGRESS.md（只追加不重写；失败只告警不影响已提交的删除）。"""
    try:
        lines = [
            "",
            "### §3.G repair_stale_order 删除清单（%s）" % now_bj().strftime("%Y-%m-%d %H:%M:%S"),
            "",
            "- day=%s prev_day=%s report_time=%s deleted=%d" % (day, prev_day, report_time, len(deleted)),
        ]
        for uid, row in deleted:
            lines.append("  - uid=%s order_id=%s signal_id=%s created_at=%s" % (
                _uid_label(uid), row.get("order_id"), row.get("signal_id"), row.get("created_at")))
        with open(path, "a", encoding="utf-8") as fh:
            fh.write("\n".join(lines) + "\n")
    except OSError as exc:
        print("WARN progress_md_write_failed path=%s err=%s" % (path, exc))


def apply_deletions(con, plans):
    """单事务逐行删除（rowid 精确命中 + 三重字段复核）；任一行未命中就整体回滚。"""
    deleted = []
    con.execute("BEGIN IMMEDIATE")
    try:
        for plan in plans:
            uid = plan["uid"]
            for row in plan["matches"]:
                cur = con.execute(
                    "DELETE FROM orders WHERE rowid = ? AND COALESCE(user_id, '') = ? "
                    "AND order_id = ? AND signal_id = ? AND created_at = ?",
                    (row["rowid"], uid, row.get("order_id"), row.get("signal_id"), row.get("created_at")),
                )
                if cur.rowcount != 1:
                    raise RuntimeError(
                        "orders rowid=%s order_id=%s 影响行数=%s（期望 1）" % (
                            row["rowid"], row.get("order_id"), cur.rowcount))
                deleted.append((uid, row))
        con.commit()
    except Exception:
        con.rollback()
        raise
    return deleted


def main(argv=None):
    ap = argparse.ArgumentParser(description="清理按错误日期落库的昨日重复委托（§3.G，缺省 dry-run）")
    ap.add_argument("--db", default="/var/lib/quant-trading-v2/live.db")
    ap.add_argument("--day", default="", help="脏行落库日期 YYYY-MM-DD（缺省北京时间今天）")
    ap.add_argument("--report-time", default="", help="报告时刻 HH:MM:SS（缺省北京时间当前时刻）")
    ap.add_argument("--prev-day", default="", help="前一交易日 YYYY-MM-DD（缺省按日历自动求）")
    ap.add_argument("--data-dir", default="", help="数据目录（缺省 QUANT_DATA_DIR 或 db 所在目录）")
    ap.add_argument("--calendar", default="", help="trading_calendar.json 路径（缺省 data_dir 下）")
    ap.add_argument("--opslog-dir", default="", help="opslog 目录（缺省 <data-dir>/opslog）")
    ap.add_argument("--apply", action="store_true", help="真正删行（缺省只打印）")
    ap.add_argument("--expect-count", type=int, default=None, help="--apply 必填：dry-run 的 fingerprint_matches 总数")
    ap.add_argument("--backup", default="", help="待删行 JSON 备份路径（缺省 <db>.repairstale-<ts>.json）")
    ap.add_argument("--progress-md", default="", help="删除清单追加到该 Markdown（如 docs/PROGRESS.md）")
    args = ap.parse_args(argv)

    if not os.path.exists(args.db):
        print("REPAIR_RESULT=ABORT reason=db_missing path=%s" % args.db)
        return 2

    try:
        day = normalize_day(args.day) if args.day else now_bj().strftime("%Y-%m-%d")
        report_time = normalize_clock(args.report_time) if args.report_time else now_bj().strftime("%H:%M:%S")
    except ValueError as exc:
        print("REPAIR_RESULT=ABORT reason=bad_arg detail=%s" % exc)
        return 2

    data_dir = args.data_dir or os.environ.get("QUANT_DATA_DIR", "") or os.path.dirname(os.path.abspath(args.db))
    closed_days = load_closed_days(data_dir, args.calendar)
    try:
        prev_day = normalize_day(args.prev_day) if args.prev_day else prev_trading_day(day, closed_days)
    except ValueError as exc:
        print("REPAIR_RESULT=ABORT reason=bad_prev_day detail=%s" % exc)
        return 2

    con = sqlite3.connect(args.db, timeout=30)
    con.row_factory = sqlite3.Row
    try:
        plans = []
        for uid in list_accounts(con):
            plan = scan_account(con, uid, day, report_time, prev_day)
            plan["day"] = day
            plans.append(plan)
        if not plans:
            plans.append({"uid": "", "day": day, "today_rows": 0, "future_rows": 0,
                          "matches": [], "unmatched": []})
        fill_rows = scan_future_fills(con, day, report_time)
        total_match = print_plan(plans, fill_rows, prev_day, report_time)

        if not args.apply:
            print("REPAIR_RESULT=DRYRUN fingerprint_matches=%d fills_future=%d" % (
                total_match, len(fill_rows)))
            return 0

        if args.expect_count is None:
            print("REPAIR_RESULT=ABORT reason=expect_count_required（--apply 必须配 --expect-count=%d）" % total_match)
            return 2
        if args.expect_count != total_match:
            print("REPAIR_RESULT=ABORT reason=count_mismatch expect=%d actual=%d" % (
                args.expect_count, total_match))
            return 2

        ts = time.strftime("%Y%m%d%H%M%S")
        db_backup = args.db + ".pre-repairstale-" + ts + ".bak"
        json_backup = args.backup or (args.db + ".repairstale-" + ts + ".json")
        backup_database(con, db_backup)
        with open(json_backup, "w", encoding="utf-8") as fh:
            json.dump({"day": day, "prev_day": prev_day, "report_time": report_time,
                       "orders": [row for plan in plans for row in plan["matches"]]},
                      fh, ensure_ascii=False, indent=1)
        print("REPAIR_BACKUP_DB=%s" % db_backup)
        print("REPAIR_BACKUP_JSON=%s" % json_backup)

        deleted = apply_deletions(con, plans)
        opslog_dir = args.opslog_dir or os.path.join(data_dir, "opslog")
        for uid, row in deleted:
            append_opslog(
                opslog_dir, "repair_stale_order",
                "uid=%s order_id=%s signal_id=%s code=%s side=%s price=%s status=%s "
                "created_at=%s prev_day=%s" % (
                    _uid_label(uid), row.get("order_id"), row.get("signal_id"), row.get("code"),
                    row.get("side"), row.get("price"), row.get("status"),
                    row.get("created_at"), row.get("prev_day")))
        print("REPAIR_DELETED=%d" % len(deleted))
        for uid, row in deleted:
            print("  DELETED uid=%s order_id=%s signal_id=%s created_at=%s" % (
                _uid_label(uid), row.get("order_id"), row.get("signal_id"), row.get("created_at")))
        if args.progress_md:
            append_progress_report(args.progress_md, deleted, day, prev_day, report_time)
            print("REPAIR_PROGRESS_MD=%s" % args.progress_md)
        print("REPAIR_RESULT=APPLIED deleted=%d" % len(deleted))
        return 0
    except Exception as exc:  # 任何异常都不留半态
        try:
            con.rollback()
        except Exception:
            pass
        print("REPAIR_RESULT=ABORT reason=%s" % exc)
        return 3
    finally:
        con.close()


if __name__ == "__main__":
    sys.exit(main())
