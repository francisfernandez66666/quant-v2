#!/usr/bin/env python3
# scripts/verify_sell_exit_prod_20261208.py — 生产接线核验（在 gz 上以 sudo 运行） — 2026-12-08 两批改动在**生产**上的逐条接线核验（2026-12-08）。
#
# 判定原则：只看生产机上的**实际文件/参数/HTTP 响应**，不看本仓代码、不看方案文档。
# 每条输出 PROD_OK / PROD_FAIL + 证据值；任何一条 FAIL 都是要修的接线缺口。
import json
import os
import glob
import sqlite3
import subprocess
import sys
import urllib.request

DATA = "/var/lib/quant-trading-v2"
ART = None
fails = []


def check(name, ok, evidence=""):
    tag = "PROD_OK " if ok else "PROD_FAIL"
    print("%s %-46s %s" % (tag, name, evidence))
    if not ok:
        fails.append(name)


def read_json(path):
    with open(path, encoding="utf-8") as fh:
        return json.load(fh)


# ── 1. 烘参（每个账号一份）────────────────────────────────────────
uids = sorted(glob.glob(DATA + "/accounts/u_*/carrier_params_runtime.json"))
check("baked_params_files", len(uids) >= 1, str(len(uids)) + " accounts")
params = {}
for path in uids:
    uid = path.split("/accounts/")[1].split("/")[0]
    params[uid] = read_json(path).get("params") or {}

p0 = params[sorted(params)[0]]
for key, want in (
    ("tp_sell_hit_enabled", True), ("sell_hit_buffer_ticks", 1.0),
    ("tp_clear_require_profit", False), ("tp_requote_max_clear", 3),
    ("t_regime_use_trend", True), ("seesaw_enabled", True),
    ("sell_confirm_rounds_stop_loss", 1), ("sell_confirm_sec_stop_loss", 0),
    ("sell_confirm_rounds_clear", 2), ("sell_confirm_sec_clear", 30.0),
    ("sell_confirm_reset_buffer_pct", 0.5),
):
    check("params." + key, p0.get(key) == want, repr(p0.get(key)))

# ── 2. 盒子拿到的产物里的接线（按 manifest 定位当前版本，不猜文件名）──
import hashlib
art_src = None
art_ver = None
for mf in glob.glob(DATA + "/accounts/*/carrier_manifest.json"):
    mdoc = read_json(mf)
    msha = str(mdoc.get("strategy_sha256") or "")
    mver = str(mdoc.get("strategy_version") or "")
    uid_dir = os.path.dirname(mf)
    out_dir = "/opt/quant/friend-pkg/carrier/" + os.path.basename(uid_dir)
    for cand in sorted(glob.glob(out_dir + "/qmt_internal_strategy*.py")):
        h = hashlib.sha256(open(cand, "rb").read()).hexdigest()
        if h == msha:
            art_src = open(cand, encoding="utf-8").read()
            art_ver = mver
            break
check("artifact.located_by_manifest_sha", art_src is not None, "ver=%s" % art_ver)
src = art_src or ""
for token in ('if mode == "hit":', 'ctx["_tp_line_price"]',
              'sell_confirm_reset_buffer_pct', 'tp_requote_max_clear',
              'pool_action in ("hold_and_t", "reduce_only")',
              'hold_only_sell_first', '"code": symbol', 'tp_sell_hit_enabled',
              'sell_confirm_rounds_stop_loss'):
    check("artifact:" + token[:44], token in src)

# ── 3. 生产配置开关 ────────────────────────────────────────────────
cfg = read_json(DATA + "/config.json")
qmt = cfg.get("qmt") or {}
check("config.sell_unified_mode", qmt.get("sell_unified_mode") == "on",
      repr(qmt.get("sell_unified_mode")))
pools = qmt.get("pools") or {}
check("config.pools", bool(pools.get("offensive")) and bool(pools.get("defensive")),
      "%d/%d" % (len(pools.get("offensive") or []), len(pools.get("defensive") or [])))

# ── 4. 观测表与板块成分（W10/W11 的数据前提）───────────────────────
conn = sqlite3.connect("file:%s/live.db?mode=ro" % DATA, uri=True, timeout=5)
today = subprocess.run(["date", "+%Y%m%d"], capture_output=True, text=True).stdout.strip()
rows = conn.execute("SELECT count(*) FROM sector_quadrant_obs WHERE day=?", (today,)).fetchone()[0]
check("sector_quadrant_obs.today", rows >= 20, "%d sectors @ %s" % (rows, today))
mem = conn.execute("SELECT count(*), count(DISTINCT sector) FROM sector_members").fetchone()
check("sector_members", mem[0] >= 5000 and mem[1] >= 20,
      "%d codes / %d sectors" % (mem[0], mem[1]))
conn.close()

# ── 5. 持仓的 trend/pool_action 真的烘出来了（不是空壳）────────────
trend_rows = 0
for path in uids:
    doc = read_json(path)
    tp = (doc.get("params") or {}).get("tp_plan") or {}
    for _day, rows_ in tp.items():
        for _code, row in rows_.items():
            t = row.get("trend") or {}
            if t.get("trend_stock") and t.get("pool_action"):
                trend_rows += 1
check("tp_plan.trend_block", trend_rows >= 1, "%d holdings with trend" % trend_rows)

# ── 6. 锁仓 API 路由在线（401=要鉴权＝路由在；404=没接）────────────
try:
    req = urllib.request.Request("http://127.0.0.1:8081/api/positions/flags")
    code = urllib.request.urlopen(req, timeout=5).getcode()
except urllib.error.HTTPError as exc:
    code = exc.code
except Exception as exc:  # noqa: BLE001
    code = repr(exc)[:40]
check("api.position_flags.route", code in (200, 401, 403), "http %s" % code)

print("PROD_RESULT=%s fails=%d %s" % ("OK" if not fails else "FAIL", len(fails),
                                      ",".join(fails)))
sys.exit(1 if fails else 0)
