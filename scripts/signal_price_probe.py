#!/usr/bin/env python3
"""signal_price_probe.py — 精确信号价的双模探针（§SIGNAL-ATTRIBUTION / R13 / R16，2026-12-03 重做）。

为什么重做：旧探针只查 `signal_price_source='exact'` 的成交（open exact 之后才有），
在 exact 常关时永远 `no_exact_fill_in_7d`——它**验证不了 R13 真正要回答的问题**：
"带 `p<价>` 价段的备注（总长 26–29 字符）柜台会不会截断？" 于是"probe 通过→开 exact"
这一步从来没有可依据的证据。现分两模，各自回答一个明确问题：

  --mode=preflight（开 exact **之前**跑；每天 15:55 与盒侧导出联动）
    ① 离线编解码自证：build_remark 带价段 → _remark_sig_price/short_code_from_remark 原样取回，
       且不带价段时输出与旧格式逐字节一致（回退语义）；
    ② 柜台实证（可选 --counter-export，从盒上取回的 Order-*.csv）：逐行找带 p<价> 段的备注，
       检查短码在末段、价段能被解析、长度与载体日志一致。没有任何价段样本 ⇒ ok=0
       reason=no_priced_remark_in_export，**明确说"还没法开 exact"**，不再假绿。
    结论 ok=1 才允许把 `signal_price_exact_enabled` 置 true。

  --mode=live（exact 常开后的日检，旧逻辑保留并加强）
    取最近 7 天 exact 成交：每笔 signal_price>0 / signal_kind 非空；抽样与 orders.signal_price
    对账（差值 ≤1%）；并检查 signal_remark 里的价段能反解出同一个 signal_price——
    这一条能在柜台开始截断的当天变红，而不是等价格看起来"不对"才有人发现。

输出一行 `SIGNAL_PRICE_PROBE ok=0/1 mode=... reason=...`；退出码恒 0（结论在 ok= 里，
unit 不该因为今天没成交变 failed）；失败只告警，不阻断任何交易腿。
"""
import argparse
import csv
import json
import os
import re
import sqlite3
import sys
from datetime import datetime, timedelta, timezone

# 编码/解码单点：探针绝不自己重写 p<价> 解析规则（那会让"探针说对、柜台上错"）。
# 落位形态有三种，按序回退：仓库/朋友包 scripts 旁的 ../qmt_gateway；
# 云端 /opt/quant/carrier_build/qmt_gateway（热更新烘焙树，2026-12-03 实测是唯一在位形态）；
# 显式 QMT_GATEWAY_PATH。三处都没有才报缺（宁可红也不许静默跳过编解码自证）。
_GATEWAY_CANDIDATES = [
    os.path.dirname(os.path.abspath(__file__)),  # 云端部署形态：模块与探针同目录（scripts/）
    os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "qmt_gateway"),
    "/opt/quant/carrier_build/qmt_gateway",
    os.environ.get("QMT_GATEWAY_PATH", ""),
]
for _p in _GATEWAY_CANDIDATES:
    if _p and os.path.isfile(os.path.join(_p, "local_executor.py")):
        sys.path.insert(0, _p)
        break
else:
    sys.stderr.write("SIGNAL_PRICE_PROBE gateway_modules_missing tried=%s\n"
                     % ",".join(_GATEWAY_CANDIDATES))
import local_executor  # noqa: E402
import report_uplink  # noqa: E402

PRICE_SEG = re.compile(r"^p(\d{3,7})$")


def _connect_ro(path):
    """只读打开：探针绝不能写库（写一次就把审计证据变成自证）。"""
    conn = sqlite3.connect("file:%s?mode=ro" % path, uri=True, timeout=5)
    conn.row_factory = sqlite3.Row
    return conn


def price_segments(remark):
    return [s for s in str(remark or "").split("-") if PRICE_SEG.match(s)]


def codec_selfcheck():
    """离线编解码自证：有价段→反解回原值；无价段→与旧格式逐字节一致。"""
    version = local_executor.STRATEGY_VERSION
    plain = local_executor.build_remark("FC300481", "fac_117")
    if plain != "%s-fac_117-FC300481" % version:
        return False, "plain_remark_drift:" + plain
    if report_uplink._remark_sig_price(plain) != 0.0:
        return False, "plain_remark_has_fake_price"
    # 价段要求 3–7 位（与 report_uplink._remark_sig_price 同口径），最低可编码价 1.00 元。
    # 不用 0.01：int(round(0.01*100))=1 → p1 只有 1 位，解析器按设计不认（短码消歧）。
    for price in (1.00, 19.62, 791.62):
        remark = local_executor.build_remark("FC300481", "fac_117", price)
        segs = price_segments(remark)
        if len(segs) != 1:
            return False, "price_seg_missing:%s" % remark
        got = report_uplink._remark_sig_price(remark)
        if abs(got - round(price, 2)) > 0.001:
            return False, "price_roundtrip_fail:%s got=%.4f" % (remark, got)
        if local_executor.short_code_from_remark(remark) != "FC300481":
            return False, "short_code_lost:%s" % remark
    return True, ""


def preflight(counter_export=None, min_len=26):
    """开 exact 前的判定：编解码自证 + 柜台导出里真有完整价段样本。"""
    ok, why = codec_selfcheck()
    if not ok:
        return {"ok": 0, "mode": "preflight", "reason": why}

    if not counter_export:
        # 没有导出文件：只完成离线自证，明确告诉调用方"柜台实证还没做"。
        return {"ok": 0, "mode": "preflight", "reason": "counter_export_not_supplied",
                "hint": "盒上取回 D:\\qmt\\Stock\\Order-*.csv 后传 --counter-export 重跑"}
    if not os.path.exists(counter_export):
        return {"ok": 0, "mode": "preflight", "reason": "counter_export_missing", "path": counter_export}

    candidates = []
    try:
        with open(counter_export, "r", encoding="utf-8", errors="replace", newline="") as fh:
            for row in csv.reader(fh):
                # 柜台导出的备注列位置随券商版本漂移；逐单元格找带价段的备注，不依赖列名。
                for cell in row:
                    segs = price_segments(cell)
                    # 截断形态有两种：① 价段还在但尾巴（短码）丢了；② 价段本身被切断
                    # （`p19` 之类，只剩 1–2 位）。后者 price_segments不认，但它的
                    # `p<1-2 位>` 前缀仍是可辨识的证据，必须判红而不是"没样本"假绿。
                    broken_seg = bool(re.search(r"-p\d{1,2}(?:-|$)", cell))
                    if not segs and not broken_seg:
                        continue
                    truncated = ("?" in cell) or (len(cell) < min_len) or broken_seg
                    code_ok = bool(re.search(r"-[A-Z]{2}\d{6}$", cell))
                    price_ok = report_uplink._remark_sig_price(cell) > 0
                    candidates.append({
                        "remark": cell, "len": len(cell),
                        "short_code_ok": code_ok, "price_ok": price_ok,
                        "truncated": truncated,
                    })
    except OSError as exc:
        return {"ok": 0, "mode": "preflight", "reason": "counter_export_unreadable", "error": str(exc)}

    if not candidates:
        return {"ok": 0, "mode": "preflight", "reason": "no_priced_remark_in_export",
                "hint": "先让载体带价段下一笔真实委托（probe 开关打开），再取回导出核对"}
    bad = [c for c in candidates if c["truncated"] or not c["short_code_ok"] or not c["price_ok"]]
    if bad:
        return {"ok": 0, "mode": "preflight", "reason": "priced_remark_broken",
                "samples": bad[:3], "total": len(candidates)}
    return {"ok": 1, "mode": "preflight", "reason": "ok",
            "samples": candidates[:3], "total": len(candidates),
            "hint": "柜台确认可保留带价段备注，可以把 signal_price_exact_enabled 置 true"}


def live(db_path, days=7, sample_pct=1.0):
    """exact 常开后的日检：成交完整 + 抽样对账 + 备注价段反解一致。"""
    if not os.path.exists(db_path):
        return {"ok": 0, "mode": "live", "reason": "db_missing", "db": db_path}
    ok, why = codec_selfcheck()
    if not ok:
        return {"ok": 0, "mode": "live", "reason": why}
    since = (datetime.now(timezone(timedelta(hours=8))).date() - timedelta(days=days)).strftime("%Y-%m-%d")
    conn = _connect_ro(db_path)
    try:
        rows = conn.execute(
            """SELECT id, order_id, code, traded_at, signal_price, signal_kind,
                      signal_price_source, signal_remark
                 FROM fills
                WHERE signal_price_source='exact' AND traded_at >= ?
                ORDER BY id DESC""", (since,)).fetchall()
        total = len(rows)
        if total == 0:
            return {"ok": 0, "mode": "live", "reason": "no_exact_fill_in_7d", "since": since}
        bad = [r["id"] for r in rows if not r["signal_price"] or r["signal_price"] <= 0
               or not (r["signal_kind"] or "").strip()]
        if bad:
            return {"ok": 0, "mode": "live", "reason": "invalid_rows", "rows": bad[:5], "total": total}
        # 备注价段必须反解回同一价格：柜台截断/解析漂移在这里当天变红。
        remark_bad = []
        for r in rows:
            segs = price_segments(r["signal_remark"])
            if len(segs) != 1:
                remark_bad.append({"id": r["id"], "reason": "price_seg_missing",
                                   "remark": (r["signal_remark"] or "")[:60]})
                continue
            got = report_uplink._remark_sig_price(r["signal_remark"])
            if abs(got - r["signal_price"]) > max(0.01, r["signal_price"] * sample_pct / 100):
                remark_bad.append({"id": r["id"], "reason": "remark_price_mismatch",
                                   "remark": got, "fill": r["signal_price"]})
        if remark_bad:
            return {"ok": 0, "mode": "live", "reason": "price_seg_broken",
                    "samples": remark_bad[:3], "total": total}
        # 抽样一笔：优先挑能找到委托行的（载体自闭环没有 orders 行，跳过而不是判失败）。
        for r in rows:
            o = conn.execute(
                """SELECT signal_price FROM orders
                    WHERE order_id=? AND COALESCE(signal_price,0)>0 LIMIT 1""",
                (r["order_id"],)).fetchone()
            if o is None or o["signal_price"] <= 0:
                continue
            diff = abs(r["signal_price"] - o["signal_price"]) / o["signal_price"] * 100
            if diff > sample_pct:
                return {"ok": 0, "mode": "live", "reason": "price_mismatch",
                        "detail": {"id": r["id"], "fill": r["signal_price"],
                                   "order": o["signal_price"], "diff_pct": round(diff, 3)},
                        "total": total}
            break
        return {"ok": 1, "mode": "live", "reason": "ok", "total": total, "since": since}
    finally:
        conn.close()


def main(argv=None):
    ap = argparse.ArgumentParser(description="exact signal-price probe (preflight / live)")
    ap.add_argument("--mode", choices=("preflight", "live"), default="live")
    ap.add_argument("--db", default=os.environ.get("LIVE_DB", "/var/lib/quant-trading-v2/live.db"))
    ap.add_argument("--counter-export", default="", help="preflight: counter Order-*.csv export path")
    ap.add_argument("--days", type=int, default=7)
    ap.add_argument("--sample-pct", type=float, default=1.0)
    ap.add_argument("--json", action="store_true")
    args = ap.parse_args(argv)
    res = (preflight(args.counter_export) if args.mode == "preflight"
           else live(args.db, args.days, args.sample_pct))
    if args.json:
        print(json.dumps(res, ensure_ascii=False))
    else:
        print("SIGNAL_PRICE_PROBE " + " ".join("%s=%s" % (k, v) for k, v in res.items()))
    # 退出码恒 0：结论在 ok= 字段里（unit 不该因为"今天没成交/还没取导出"变 failed）。
    return 0


if __name__ == "__main__":
    sys.exit(main())
