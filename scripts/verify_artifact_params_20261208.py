#!/usr/bin/env python3
# scripts/verify_artifact_params_20261208.py — 按 manifest sha 核产物内嵌参数（在 gz 上以 sudo 运行） — 按 manifest 定位当前产物，核内嵌参数值（2026-12-08 收口核验）。
import glob
import hashlib
import json
import re

DATA = "/var/lib/quant-trading-v2"
KEYS = ("t_max_rounds", "t_chase_back", "tp_sell_hit_enabled",
        "sell_confirm_rounds_stop_loss", "sell_confirm_sec_stop_loss",
        "sell_confirm_rounds_clear", "sell_confirm_reset_buffer_pct",
        "tp_requote_max_clear", "tp_clear_require_profit",
        "t_regime_use_trend", "seesaw_enabled")

for mf in sorted(glob.glob(DATA + "/accounts/*/carrier_manifest.json")):
    doc = json.load(open(mf, encoding="utf-8"))
    uid = mf.split("/accounts/")[1].split("/")[0]
    sha, ver = doc.get("strategy_sha256"), doc.get("strategy_version")
    out = "/opt/quant/friend-pkg/carrier/" + uid
    for cand in sorted(glob.glob(out + "/qmt_internal_strategy*.py")):
        if hashlib.sha256(open(cand, "rb").read()).hexdigest() == sha:
            src = open(cand, encoding="utf-8", errors="replace").read()
            print("=== %s %s size=%d" % (uid[-6:], ver, len(src)))
            for key in KEYS:
                m = re.search(r"['\"]%s['\"]\s*:\s*([^,\n}]+)" % key, src)
                print("  %-32s %s" % (key, m.group(1).strip() if m else "MISSING"))
            break
