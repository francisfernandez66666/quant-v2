#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""gen_carrier_risk_list.py -- 共享层利空动态清单运维/校对工具（§FACAI-BOX-SIGNALS C）。

2026-12-19 起收口为**共享层**工具（账号子进程不再调用本脚本、不再写
risk_list_llm.json）：
  * 真源：共享产物 carrier_shared.json（`<DATA_DIR>/carrier_shared/carrier_shared.json`）；
  * 输入：全部合格账号当日 news_gate_today.json 的负分并集（negative_codes ∪
    sector_negative_codes，与 carrier_hot_reload_gz.py::_shared_risk_list 同口径）；
  * 当日口径：跨日 prev 视为空，当日 incoming=None 保留上一版、跨日 incoming=None
    清空并标记当日；静态兜底 risk_list_static 不被本脚本修改，只做重叠告警；
  * 输出：原子写回共享产物 params.risk_list_dynamic / risk_list_dynamic_day 与
    shared_hash（0600），并在构建目录存在副本时同步副本；
  * --check：只读对账，漂移（结果/日期不一致）时非零退出（门禁/运维可挂）。

English: shared-layer daily dynamic risk-list merge tool. Source of truth is
carrier_shared.json; incoming is the union of all qualified accounts' same-day
news_gate_today negative codes. Missing input keeps same-day prev (cross-day
resets); --check is read-only and exits nonzero on drift.
"""

import argparse
import datetime
import hashlib
import json
import os
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
DATA_DIR = os.environ.get("QUANT_DATA_DIR", "/var/lib/quant-trading-v2")
SHARED_DOC = os.path.join(DATA_DIR, "carrier_shared", "carrier_shared.json")
BUILD_SHARED_COPY = os.path.join(ROOT, "qmt_gateway", "carrier_shared.json")


def _norm(code):
    """裸六位代码归一（剥 .SZ/.SH/.BJ 后缀），非法形状原样返回由调用方过滤。"""
    c = str(code or "").strip().upper()
    for suf in (".SZ", ".SH", ".BJ"):
        if c.endswith(suf):
            c = c[: -len(suf)]
    return c


def _today_cn():
    """北京墙钟日期（YYYY-MM-DD），固定 UTC+8，不依赖宿主机时区。"""
    bj = datetime.timezone(datetime.timedelta(hours=8))
    return datetime.datetime.now(bj).strftime("%Y-%m-%d")


def merge(prev, incoming, prev_day="", today=""):
    """当日口径合并：跨日 prev 视为空；同日 incoming None 保留上一版。

    - prev_day != today：昨日清单不继承（跨日自动清空）；
      若 incoming 也为 None（所有账号 news_gate 都缺失/跨日），返回空集并标记 changed，
      以便写入当日空集与新的 risk_list_dynamic_day；
    - 同日 incoming is None：保留上一版；
    - 否则并集去重。
    """
    same_day = bool(today) and str(prev_day or "") == str(today)
    kept = [_norm(c) for c in (prev or []) if _norm(c)] if same_day else []
    if incoming is None:
        if same_day:
            return sorted(set(kept)), False
        return [], True
    inc = [_norm(c) for c in incoming if _norm(c)]
    return sorted(set(kept) | set(inc)), True


def load_shared_doc(path=None):
    """读共享产物（缺失/损坏返回 None）。"""
    try:
        with open(path or SHARED_DOC, "r", encoding="utf-8") as fh:
            doc = json.load(fh)
    except (OSError, ValueError):
        return None
    return doc if isinstance(doc, dict) else None


def _qualified_account_uids(data_dir):
    """合格账号清单：qmt.enabled + 已分配盒子 key（与共享层两处同判据）。"""
    auth = os.path.join(data_dir, "auth.json")
    try:
        with open(auth, encoding="utf-8") as fh:
            doc = json.load(fh)
    except (OSError, ValueError):
        return None
    try:
        import carrier_box_key
    except Exception:  # noqa: BLE001
        carrier_box_key = None
        try:
            here = os.path.dirname(os.path.abspath(__file__))
            if here not in sys.path:
                sys.path.insert(0, here)
            import carrier_box_key
        except Exception:  # noqa: BLE001
            carrier_box_key = None
    out = []
    for entry in (doc.get("configs") or []):
        if not isinstance(entry, dict) or entry.get("key") != "quant_config_json_v1":
            continue
        uid = str(entry.get("user_id") or "").strip()
        if not uid:
            continue
        try:
            value = entry.get("value")
            cfg = json.loads(value) if isinstance(value, str) else (value or {})
        except ValueError:
            continue
        if not bool(((cfg.get("qmt") or {}).get("enabled"))):
            continue
        if carrier_box_key is not None and not carrier_box_key.box_allocated(uid, data_dir):
            continue
        out.append(uid)
    return sorted(set(out))


def collect_incoming(day_compact, data_dir=None):
    """全合格账号当日 news_gate 负分并集 -> (set 或 None, 参与账号数)。

    auth.json 读失败返回 None（与共享层 fail-safe 口径一致）；单账号快照缺失/跨日
    跳过。返回的 set 可能为空（有合格账号但当日无负分）。
    """
    dd = data_dir or DATA_DIR
    uids = _qualified_account_uids(dd)
    if uids is None:
        return None, 0
    incoming = set()
    n = 0
    for uid in uids:
        ng_path = os.path.join(dd, "accounts", uid, "news_gate_today.json")
        try:
            with open(ng_path, encoding="utf-8") as fh:
                snap = json.load(fh)
        except (OSError, ValueError):
            continue
        if not isinstance(snap, dict):
            continue
        gday = str(snap.get("day") or "").replace("-", "")
        if gday != day_compact:
            continue
        for field in ("negative_codes", "sector_negative_codes"):
            raw = snap.get(field) or {}
            keys = raw.keys() if isinstance(raw, dict) else raw
            for c in keys:
                cc = _norm(c)
                if len(cc) == 6 and cc.isdigit():
                    incoming.add(cc)
        n += 1
    return incoming, n


def _atomic_write(path, payload):
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8", newline="\n") as fh:
        fh.write(payload)
    os.replace(tmp, path)
    try:
        os.chmod(path, 0o600)
    except OSError:
        pass


def main(argv=None):
    ap = argparse.ArgumentParser()
    ap.add_argument("--check", action="store_true", help="read-only drift check")
    ap.add_argument("--shared-doc", default=SHARED_DOC, help="shared carrier doc path")
    args = ap.parse_args(argv)

    doc = load_shared_doc(args.shared_doc)
    if not isinstance(doc, dict):
        print("RISKLIST_RESULT=ABORT reason=shared_doc_missing path=%s" % args.shared_doc)
        return 1
    params = doc.get("params")
    if not isinstance(params, dict):
        print("RISKLIST_RESULT=ABORT reason=shared_params_missing")
        return 1
    today = _today_cn()
    today_compact = today.replace("-", "")
    shared_day = str(doc.get("shared_day") or "")
    if shared_day != today_compact:
        print("RISKLIST_RESULT=ABORT reason=shared_doc_stale day=%s today=%s" % (
            shared_day or "-", today_compact))
        return 1
    prev = params.get("risk_list_dynamic") or []
    static_floor = params.get("risk_list_static") or []
    prev_day = str(params.get("risk_list_dynamic_day") or "")
    incoming_set, n_accounts = collect_incoming(today_compact)
    incoming = sorted(incoming_set) if incoming_set is not None else None
    merged, changed = merge(prev, incoming, prev_day, today)
    overlap = sorted(set(merged) & {_norm(c) for c in static_floor})
    prev_norm = sorted({_norm(c) for c in (prev or []) if _norm(c)})
    unchanged = (prev_day == today and merged == prev_norm)

    print("RISKLIST_STATIC=%d DYNAMIC_PREV=%d DAY=%s INCOMING=%s ACCOUNTS=%d MERGED=%d CHANGED=%d OVERLAP=%s" % (
        len(static_floor), len(prev), prev_day or "none",
        "none" if incoming is None else len(incoming), n_accounts,
        len(merged), 1 if changed else 0, overlap or "-"))

    if args.check:
        return 0 if unchanged else 1
    if unchanged:
        print("RISKLIST_RESULT=OK unchanged=1 total=%d day=%s" % (len(merged), today))
        return 0

    params["risk_list_dynamic"] = merged
    params["risk_list_dynamic_day"] = today
    doc["shared_hash"] = hashlib.sha256(
        json.dumps(params, ensure_ascii=True, sort_keys=True).encode("utf-8")
    ).hexdigest()[:16]
    payload = json.dumps(doc, ensure_ascii=True, sort_keys=True, indent=1) + "\n"
    _atomic_write(args.shared_doc, payload)
    if (os.path.abspath(BUILD_SHARED_COPY) != os.path.abspath(args.shared_doc)
            and os.path.isdir(os.path.dirname(BUILD_SHARED_COPY))):
        _atomic_write(BUILD_SHARED_COPY, payload)
    back = load_shared_doc(args.shared_doc) or {}
    back_params = back.get("params") or {}
    if (back_params.get("risk_list_dynamic") != merged
            or back_params.get("risk_list_dynamic_day") != today):
        print("RISKLIST_RESULT=ABORT reason=readback_mismatch")
        return 1
    print("RISKLIST_RESULT=OK written=1 total=%d incoming=%s day=%s" % (
        len(merged), "none" if incoming is None else len(incoming), today))
    return 0


if __name__ == "__main__":
    sys.exit(main())
