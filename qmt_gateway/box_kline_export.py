#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""box_kline_export.py -- 514 BOX-KLINE-PRIMARY: box-side read-only K-line exporter.

Pure ASCII (runs in a GBK sandbox). Read-only against the QMT datadir; writes ONLY under
the caller supplied output directory (gzip CSV + manifest.json, atomic rename). Does not
place orders, does not touch the strategy sandbox, and is NOT part of the carrier bake.

Output contract (consumed by cmd/import_box_kline):
  bars_<nnn>.csv.gz : ts_code,trade_date,open,high,low,close,vol,amount (vol=lot, amount=yuan)
  events.csv.gz     : ts_code,ex_date,dividend,bonus_ratio,allot_ratio,allot_price
  manifest.json     : export_id,box_uid,generated_at,start_day,end_day,codes,rows,
                      min_date,max_date,files[{name,rows,sha256}],missing_codes[],source="qmt"
"""
import argparse
import csv
import datetime
import gzip
import hashlib
import io
import json
import os
import sys

BARS_PER_FILE = 200000
BAR_HEADER = ["ts_code", "trade_date", "open", "high", "low", "close", "vol", "amount"]
EVENT_HEADER = ["ts_code", "ex_date", "dividend", "bonus_ratio", "allot_ratio", "allot_price"]


class BoxKlineExportError(RuntimeError):
    pass


def _finite(v):
    try:
        f = float(v)
    except (TypeError, ValueError):
        return None
    if f != f or f in (float("inf"), float("-inf")):
        return None
    return f


def _norm_day(v):
    """Normalize a date from xtdata (epoch ms/s, int/str YYYYMMDD, ISO) to YYYYMMDD."""
    if v is None:
        return ""
    if isinstance(v, float) and v != v:
        return ""
    s = str(v).strip()
    if not s:
        return ""
    if s.replace(".", "", 1).isdigit():
        f = float(s)
        if f > 1e11:  # epoch milliseconds
            dt = datetime.datetime.utcfromtimestamp(f / 1000.0)
            return dt.strftime("%Y%m%d")
        if f > 1e8 and f < 1e10 and f == int(f):
            s = str(int(f))
        elif f > 1e9:  # epoch seconds
            dt = datetime.datetime.utcfromtimestamp(f)
            return dt.strftime("%Y%m%d")
    s = s.replace("-", "").replace("/", "")
    if len(s) >= 8 and s[:8].isdigit():
        return s[:8]
    return ""


def _as_list(series):
    # Normalize one field value (numpy array / tuple / iterable) to a plain list.
    if series is None:
        return []
    if hasattr(series, "tolist"):
        return series.tolist()
    if isinstance(series, (list, tuple)):
        return list(series)
    try:
        return list(series)
    except TypeError:
        return []


def _frame_fields(frame):
    """Normalize one code's get_market_data_ex result to {field: [values]}."""
    if frame is None:
        return {}
    if isinstance(frame, dict):
        return {str(k): _as_list(v) for k, v in frame.items()}
    if hasattr(frame, "to_dict"):
        try:
            d = frame.to_dict("list")
            if isinstance(d, dict):
                return {str(k): _as_list(v) for k, v in d.items()}
        except Exception:  # noqa: BLE001
            return {}
    return {}


def _pick(fields, names):
    # Pick the first existing field name from an alias list.
    for n in names:
        if n in fields:
            return fields[n]
    return []


def _rows_for_code(code, fields):
    """Convert one code's field dict to a list of bar tuples (day, o, h, l, c, vol, amount)."""
    if not fields:
        return []
    opens = _pick(fields, ["open"])
    highs = _pick(fields, ["high"])
    lows = _pick(fields, ["low"])
    closes = _pick(fields, ["close"])
    vols = _pick(fields, ["volume", "vol"])
    amounts = _pick(fields, ["amount"])
    times = _pick(fields, ["time", "trade_date", "date"])
    n = len(closes)
    if n == 0:
        return []
    for arr in (opens, highs, lows, vols, amounts, times):
        if len(arr) != n:
            raise BoxKlineExportError("field length mismatch for %s" % code)
    out = []
    for i in range(n):
        day = _norm_day(times[i])
        if not day:
            raise BoxKlineExportError("bad trade date for %s row %d" % (code, i))
        vals = [_finite(x) for x in (opens[i], highs[i], lows[i], closes[i], vols[i], amounts[i])]
        if any(v is None for v in vals):
            raise BoxKlineExportError("non-finite bar value for %s %s" % (code, day))
        o, h, l, c, v, amt = vals
        if o <= 0 or h <= 0 or l <= 0 or c <= 0 or h < l or v < 0 or amt < 0:
            raise BoxKlineExportError("invalid OHLCV for %s %s" % (code, day))
        out.append((code, day, o, h, l, c, v, amt))
    return out


def _fetch_bars(xt, code, start_day, end_day):
    """Fetch raw (dividend_type=none) daily bars for one code; 500-bar window fallback."""
    fields_req = ["open", "high", "low", "close", "volume", "amount", "time"]
    try:
        res = xt.get_market_data_ex(field_list=fields_req, stock_list=[code], period="1d",
                                    start_time=start_day, end_time=end_day, count=-1,
                                    dividend_type="none")
        fields = _frame_fields((res or {}).get(code))
        rows = _rows_for_code(code, fields)
        if rows or start_day >= end_day:
            return rows
    except Exception:  # noqa: BLE001 -- fall back to explicit windows below
        pass
    # Fallback: explicit 500-bar windows walking backwards from end_day.
    rows = []
    cur_end = end_day
    seen_end = set()
    for _ in range(64):
        if cur_end in seen_end:
            break
        seen_end.add(cur_end)
        try:
            res = xt.get_market_data_ex(field_list=fields_req, stock_list=[code], period="1d",
                                        start_time=start_day, end_time=cur_end, count=500,
                                        dividend_type="none")
        except Exception as exc:  # noqa: BLE001
            raise BoxKlineExportError("xtdata fetch failed %s: %s" % (code, exc))
        chunk = _rows_for_code(code, _frame_fields((res or {}).get(code)))
        if not chunk:
            break
        rows.extend(chunk)
        first = min(r[1] for r in chunk)
        if first <= start_day or len(chunk) < 500:
            break
        d = datetime.datetime.strptime(first, "%Y%m%d") - datetime.timedelta(days=1)
        cur_end = d.strftime("%Y%m%d")
    dedup = {}
    for r in rows:
        dedup[r[1]] = r
    return [dedup[k] for k in sorted(dedup.keys())]


def _fetch_events(xt, code):
    """Fetch dividend/ex-rights events via xtdata.get_divid_factors; fail-closed on missing cols."""
    try:
        raw = xt.get_divid_factors(code, start_time="", end_time="")
    except Exception as exc:  # noqa: BLE001
        raise BoxKlineExportError("get_divid_factors failed %s: %s" % (code, exc))
    if raw is None:
        return []
    if hasattr(raw, "to_dict"):
        try:
            raw = raw.to_dict("list")
        except Exception:  # noqa: BLE001
            raise BoxKlineExportError("get_divid_factors bad frame %s" % code)
    if not isinstance(raw, dict):
        raise BoxKlineExportError("get_divid_factors unsupported shape %s" % code)
    fields = {str(k).lower(): _as_list(v) for k, v in raw.items()}
    if not fields:
        return []
    n = 0
    for key in ("ex_date", "date", "time", "dividend_date"):
        if key in fields:
            n = len(fields[key])
            break
    if n == 0:
        raise BoxKlineExportError("get_divid_factors missing ex_date column for %s" % code)

    # Build per-column getters; required columns fail closed when missing.
    def col(*names, default=0.0, required=False):
        for nm in names:
            if nm in fields:
                return fields[nm]
        if required:
            raise BoxKlineExportError("get_divid_factors missing column %s for %s" % (names[0], code))
        return [default] * n

    # Normalize event columns and fail closed on any non-finite value.
    ex_dates = col("ex_date", "date", "time", "dividend_date", required=True)
    dividends = col("dividend", "cash_dividend", "per_share_dividend", default=0.0, required=True)
    bonus = col("bonus_ratio", "per_share_bonus", "bonus", default=0.0)
    allot_ratio = col("allot_ratio", "per_share_allotment", "allot", default=0.0)
    allot_price = col("allot_price", "allotment_price", default=0.0)
    out = []
    for i in range(n):
        day = _norm_day(ex_dates[i])
        if not day:
            raise BoxKlineExportError("bad ex_date for %s row %d" % (code, i))
        vals = [_finite(x) for x in (dividends[i], bonus[i], allot_ratio[i], allot_price[i])]
        if any(v is None for v in vals):
            raise BoxKlineExportError("non-finite event value for %s %s" % (code, day))
        out.append((code, day, vals[0], vals[1], vals[2], vals[3]))
    return out


def _sha256_file(path):
    # Streaming sha256 so large gzip files never load into memory.
    h = hashlib.sha256()
    with open(path, "rb") as fh:
        while True:
            chunk = fh.read(1 << 20)
            if not chunk:
                break
            h.update(chunk)
    return h.hexdigest()


def _write_gz_csv(path, header, rows):
    # Write gzip CSV via tmp + atomic replace; returns (rows, sha256).
    tmp = path + ".tmp"
    with gzip.open(tmp, "wb") as gz:
        buf = io.StringIO()
        w = csv.writer(buf, lineterminator="\n")
        w.writerow(header)
        for r in rows:
            w.writerow([("%.6f" % x) if isinstance(x, float) else x for x in r])
        gz.write(buf.getvalue().encode("ascii"))
    os.replace(tmp, path)
    return len(rows), _sha256_file(path)


def _atomic_write_json(path, doc):
    # Write JSON via tmp + atomic replace (ASCII only).
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="ascii") as fh:
        json.dump(doc, fh, ensure_ascii=True, indent=2, sort_keys=True)
    os.replace(tmp, path)


def export_kline(out_dir, codes, start_day, end_day, xtdata=None, box_uid="", export_id="",
                 generated_at=None):
    """Export raw daily bars + events for codes into out_dir; return manifest dict."""
    if xtdata is None:
        raise BoxKlineExportError("xtdata adapter required")
    if not codes:
        raise BoxKlineExportError("codes required")
    start_day = str(start_day or "").replace("-", "")
    end_day = str(end_day or "").replace("-", "")
    if len(start_day) != 8 or len(end_day) != 8 or start_day > end_day:
        raise BoxKlineExportError("bad window %s..%s" % (start_day, end_day))
    if not export_id:
        export_id = "box-%s-%s-%s" % (start_day, end_day,
                                      (generated_at or datetime.datetime.now().strftime("%Y%m%d%H%M%S")))
    os.makedirs(out_dir, exist_ok=True)
    all_bars = []
    all_events = []
    missing = []
    for code in codes:
        code = str(code).strip()
        if not code:
            continue
        rows = _fetch_bars(xtdata, code, start_day, end_day)
        if not rows:
            missing.append(code)
            continue
        all_bars.extend(rows)
        all_events.extend(_fetch_events(xtdata, code))
    all_bars.sort(key=lambda r: (r[0], r[1]))
    all_events.sort(key=lambda r: (r[0], r[1]))
    if not all_bars:
        raise BoxKlineExportError("no bars exported")
    files = []
    idx = 0
    for off in range(0, len(all_bars), BARS_PER_FILE):
        idx += 1
        name = "bars_%03d.csv.gz" % idx
        n, sha = _write_gz_csv(os.path.join(out_dir, name), BAR_HEADER, all_bars[off:off + BARS_PER_FILE])
        files.append({"name": name, "rows": n, "sha256": sha})
    n_ev, sha_ev = _write_gz_csv(os.path.join(out_dir, "events.csv.gz"), EVENT_HEADER, all_events)
    files.append({"name": "events.csv.gz", "rows": n_ev, "sha256": sha_ev})
    code_set = sorted(set(r[0] for r in all_bars))
    min_date = min(r[1] for r in all_bars)
    max_date = max(r[1] for r in all_bars)
    manifest = {
        "export_id": export_id,
        "box_uid": box_uid or "",
        "generated_at": generated_at or datetime.datetime.now().strftime("%Y-%m-%dT%H:%M:%S+08:00"),
        "start_day": start_day,
        "end_day": end_day,
        "codes": len(code_set),
        "rows": len(all_bars),
        "min_date": min_date,
        "max_date": max_date,
        "files": files,
        "missing_codes": sorted(missing),
        "source": "qmt",
    }
    _atomic_write_json(os.path.join(out_dir, "manifest.json"), manifest)
    return manifest


def _load_xtdata(datadir):
    """Load the QMT xtdata module from the client install (box-side only)."""
    if datadir:
        cand = os.path.join(datadir, "bin.x64")
        if os.path.isdir(cand) and cand not in sys.path:
            sys.path.insert(0, cand)
    try:
        import xtquant.xtdata as xtdata  # noqa: PLC0415
    except Exception as exc:  # noqa: BLE001
        raise BoxKlineExportError("xtquant.xtdata unavailable: %s" % exc)
    return xtdata


def main(argv=None):
    # CLI entry: parse args, load xtdata, export, print OK/FAIL anchor.
    ap = argparse.ArgumentParser(description="box kline export (514 BOX-KLINE-PRIMARY)")
    ap.add_argument("--out-dir", required=True)
    ap.add_argument("--start", required=True, help="YYYYMMDD")
    ap.add_argument("--end", required=True, help="YYYYMMDD")
    ap.add_argument("--codes", default="", help="comma separated ts_codes")
    ap.add_argument("--codes-file", default="", help="one ts_code per line")
    ap.add_argument("--datadir", default="", help="QMT datadir (read-only; never written)")
    ap.add_argument("--box-uid", default="")
    ap.add_argument("--export-id", default="")
    a = ap.parse_args(argv)
    codes = [c.strip() for c in a.codes.split(",") if c.strip()]
    if a.codes_file:
        with open(a.codes_file, "r", encoding="ascii") as fh:
            codes.extend([ln.strip() for ln in fh if ln.strip()])
    try:
        xt = _load_xtdata(a.datadir)
        m = export_kline(a.out_dir, codes, a.start, a.end, xtdata=xt,
                         box_uid=a.box_uid, export_id=a.export_id)
    except Exception as exc:  # noqa: BLE001
        print("BOX_KLINE_EXPORT_FAIL reason=%s: %s" % (exc.__class__.__name__, exc))
        return 2
    print("BOX_KLINE_EXPORT_OK export_id=%s rows=%d codes=%d files=%d missing=%d" % (
        m["export_id"], m["rows"], m["codes"], len(m["files"]), len(m["missing_codes"])))
    return 0


if __name__ == "__main__":
    sys.exit(main())
