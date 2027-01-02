#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""box_kline_download_probe_gz.py -- 514 BOX-KLINE-PRIMARY download acceptance probe.

Read-only probe over the QMT box datadir `86400` .DAT files (8-byte header + 64-byte
records; QMT stores epoch seconds at record offset 0, OHLC int32 x1000 at 4/8/12/16,
volume uint32 at 24, amount uint32 yuan at 32). Legacy YYYYMMDD integer dates are also
accepted. It never calls download APIs and never writes to the box datadir.

Usage (local datadir or a pulled copy):
  python3 scripts/box_kline_download_probe_gz.py --datadir <dir> --db <trading.db> \
      --start 20230418 --end 20261231 [--codes 600519.SH,000001.SZ]
Output anchor:
  BOX_KLINE_DOWNLOAD_PROBE OK codes=... min_bars=... missing=0
  BOX_KLINE_DOWNLOAD_PROBE FAIL reason=... (exit 2)
"""
import argparse
import datetime
import os
import sqlite3
import struct
import sys

HEADER_BYTES = 8
RECORD_BYTES = 64
BJ_TZ = datetime.timezone(datetime.timedelta(hours=8))


def _rec_day(day):
    """QMT .DAT date field -> Beijing YYYYMMDD (epoch seconds or legacy YYYYMMDD int)."""
    if 946684800 <= day <= 4102444800:  # 2000-01-01 .. 2100-01-01 epoch seconds
        return datetime.datetime.fromtimestamp(day, BJ_TZ).strftime("%Y%m%d")
    if 19900101 <= day <= 20991231:
        return "%08d" % day
    raise DatParseError("implausible date %d" % day)


class DatParseError(RuntimeError):
    pass


def parse_dat_bytes(raw):
    """Parse one .DAT file -> (first_date, last_date, bars). Raises DatParseError on bad shape."""
    if len(raw) < HEADER_BYTES:
        raise DatParseError("file shorter than header")
    body = raw[HEADER_BYTES:]
    if len(body) % RECORD_BYTES != 0:
        raise DatParseError("body length %d not multiple of %d" % (len(body), RECORD_BYTES))
    n = len(body) // RECORD_BYTES
    if n == 0:
        raise DatParseError("zero records")
    first = ""
    last = ""
    for i in range(n):
        rec = body[i * RECORD_BYTES:(i + 1) * RECORD_BYTES]
        d = _rec_day(struct.unpack_from("<I", rec, 0)[0])
        if first == "" or d < first:
            first = d
        if d > last:
            last = d
    return first, last, n


def parse_dat_file(path):
    with open(path, "rb") as fh:
        return parse_dat_bytes(fh.read())


def index_dat_files(datadir):
    """Walk the 86400 subdirectories (SH/SZ/BJ/86400 or 86400/SH) and map 6-digit code -> path."""
    root = os.path.join(datadir, "86400")
    if not os.path.isdir(root):
        root = datadir
    # Prefer directories whose path contains 86400 (QMT daily bars period); other subdirs
    # (CC/EP/HK/DividData/Industry/Sector/Weight) also contain .DAT files and must not
    # shadow stock daily bars.
    walk_roots = []
    for dp, dns, _fns in os.walk(root):
        if "86400" in dp.split(os.sep) or "86400" in dp.replace("/", "\\").split("\\"):
            walk_roots.append(dp)
    if not walk_roots:
        walk_roots = [root]
    out = {}
    for w in walk_roots:
        for dp, _dns, fns in os.walk(w):
            for fn in fns:
                if not fn.upper().endswith(".DAT"):
                    continue
                stem = fn[:-4]
                if len(stem) == 6 and stem.isdigit():
                    out.setdefault(stem, os.path.join(dp, fn))
    return out


def load_open_days(db_path, start, end):
    """Read-only count/list of trade_cal open days in [start,end] (sqlite URI mode=ro)."""
    uri = "file:%s?mode=ro" % os.path.abspath(db_path)
    conn = sqlite3.connect(uri, uri=True)
    try:
        rows = conn.execute(
            "SELECT cal_date FROM trade_cal WHERE is_open=1 AND cal_date>=? AND cal_date<=? ORDER BY cal_date",
            (start, end)).fetchall()
        return [r[0] for r in rows]
    finally:
        conn.close()


def load_expected_codes(db_path):
    """Read-only list of stock ts_codes from the research DB."""
    uri = "file:%s?mode=ro" % os.path.abspath(db_path)
    conn = sqlite3.connect(uri, uri=True)
    try:
        rows = conn.execute("SELECT ts_code FROM stocks ORDER BY ts_code").fetchall()
        return [r[0] for r in rows]
    finally:
        conn.close()


def _pure_code(ts_code):
    s = str(ts_code or "").strip()
    if "." in s:
        s = s.split(".")[0]
    return s


def probe(datadir, expected_codes, start, end, open_days):
    """Validate coverage: every expected code has bars >= len(open_days), first<=start, last==end."""
    index = index_dat_files(datadir)
    missing = []
    short = []
    late_first = []
    stale_last = []
    bad = []
    min_bars = None
    for ts in expected_codes:
        code = _pure_code(ts)
        path = index.get(code)
        if not path:
            missing.append(ts)
            continue
        try:
            first, last, n = parse_dat_file(path)
        except (DatParseError, OSError) as exc:
            bad.append("%s:%s" % (ts, exc))
            continue
        if min_bars is None or n < min_bars:
            min_bars = n
        if n < len(open_days):
            short.append("%s:%d<%d" % (ts, n, len(open_days)))
        if first > start:
            late_first.append("%s:%s" % (ts, first))
        if last != end:
            stale_last.append("%s:%s" % (ts, last))
    ok = not (missing or short or late_first or stale_last or bad) and min_bars is not None
    return {
        "ok": ok,
        "codes": len(expected_codes),
        "min_bars": min_bars or 0,
        "open_days": len(open_days),
        "missing": missing,
        "short": short,
        "late_first": late_first,
        "stale_last": stale_last,
        "bad": bad,
    }


def main(argv=None):
    ap = argparse.ArgumentParser(description="box kline download acceptance probe (read-only)")
    ap.add_argument("--datadir", required=True, help="QMT datadir (or a pulled copy of 86400)")
    ap.add_argument("--db", default="", help="research trading.db (read-only: stocks/trade_cal)")
    ap.add_argument("--start", default="20230418")
    ap.add_argument("--end", default="20261231")
    ap.add_argument("--codes", default="", help="comma separated ts_codes (overrides --db stocks)")
    ap.add_argument("--codes-file", default="", help="one ts_code/6-digit code per line")
    ap.add_argument("--min-open-days", type=int, default=0, help="fallback when --db is absent")
    a = ap.parse_args(argv)
    start = a.start.replace("-", "")
    end = a.end.replace("-", "")
    expected = []
    if a.codes:
        expected = [c.strip() for c in a.codes.split(",") if c.strip()]
    elif a.codes_file:
        with open(a.codes_file, "r", encoding="ascii") as fh:
            expected = [ln.strip() for ln in fh if ln.strip()]
    elif a.db:
        expected = load_expected_codes(a.db)
    else:
        print("BOX_KLINE_DOWNLOAD_PROBE FAIL reason=no_codes_source")
        return 2
    if a.db:
        open_days = load_open_days(a.db, start, end)
    else:
        open_days = [""] * a.min_open_days
    if not open_days:
        print("BOX_KLINE_DOWNLOAD_PROBE FAIL reason=no_open_days")
        return 2
    res = probe(a.datadir, expected, start, end, open_days)
    if not res["ok"]:
        detail = "missing=%d short=%d late_first=%d stale_last=%d bad=%d" % (
            len(res["missing"]), len(res["short"]), len(res["late_first"]),
            len(res["stale_last"]), len(res["bad"]))
        print("BOX_KLINE_DOWNLOAD_PROBE FAIL reason=coverage %s samples=%s" % (
            detail, ",".join((res["missing"] + res["short"] + res["late_first"] +
                              res["stale_last"] + res["bad"])[:10])))
        return 2
    print("BOX_KLINE_DOWNLOAD_PROBE OK codes=%d min_bars=%d open_days=%d missing=0" % (
        res["codes"], res["min_bars"], res["open_days"]))
    return 0


if __name__ == "__main__":
    sys.exit(main())
