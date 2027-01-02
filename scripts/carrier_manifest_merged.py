#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""carrier_manifest_merged.py — §509 §CARRIER-MANIFEST-CAS 手工发布腿的统一清单合并 CLI。

单一写口：publish_carrier.sh 不再自己拼一份整份覆盖式 manifest 再 sudo cp 直写，
而是在 gz 本地调用本 CLI；本 CLI import scripts/carrier_hot_reload_gz.py 的
publish_manifest_merged（持 PUBLISH_LOCK 的 flock 合并发布），读旧清单 →
仅覆盖发布侧键 → 保留 last_ack / requested_at / force_report / force_report_requested_at /
ack_state 回执段 → 校验 JSON → 原子 os.replace。与 Go 回执腿
（internal/server/carrier.go::lockCarrierPublish，同一 <DATA_DIR>/carrier_publish.lock）
跨进程互斥，读-改-写不再交错。

用法（gz 本地）:
  QUANT_DATA_DIR=/var/lib/quant-trading-v2 python3 scripts/carrier_manifest_merged.py \
      --uid u_xxx --version v10-20270102 --sha <sha256> --url https://.../xxx.py --mode live
判读锚点: CARRIER_MANIFEST_MERGED_OK / CARRIER_MANIFEST_MERGED_ABORT reason=
"""
import argparse
import datetime
import os
import sys

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.path.join(REPO, "scripts"))

from carrier_hot_reload_gz import publish_manifest_merged  # noqa: E402


def main(argv=None):
    ap = argparse.ArgumentParser(description="merged carrier manifest publish (§509 CAS)")
    ap.add_argument("--uid", required=True, help="账号 uid（清单落 accounts/<uid>/）")
    ap.add_argument("--version", required=True, help="strategy_version（vNN-YYYYMMDD）")
    ap.add_argument("--sha", required=True, help="产物 sha256")
    ap.add_argument("--url", required=True, help="产物下载 URL")
    ap.add_argument("--mode", default="live", help="live|shadow")
    ap.add_argument("--intraday", action="store_true", help="允许盘中投递+重启")
    a = ap.parse_args(argv)
    desired = {
        "strategy_version": a.version,
        "strategy_sha256": a.sha,
        "artifact_url": a.url,
        "executor_version": "",
        "executor_sha256": "",
        "owner_user_id": a.uid,
        "user_id": a.uid,
        "updated_at": datetime.datetime.now().strftime("%Y-%m-%dT%H:%M:%S+08:00"),
        "request_state": "pending",
        "mode": a.mode,
        "intraday_priority": bool(a.intraday),
    }
    try:
        merged = publish_manifest_merged(a.uid, desired)
    except Exception as exc:  # noqa: BLE001 — 写失败必须响亮退出，绝不假装发布成功
        print("CARRIER_MANIFEST_MERGED_ABORT reason=%s: %s" % (exc.__class__.__name__, exc))
        return 2
    preserved = ",".join(k for k in ("last_ack", "requested_at", "force_report",
                                     "force_report_requested_at", "ack_state") if k in merged)
    print("CARRIER_MANIFEST_MERGED_OK version=%s sha=%s uid=%s preserved=%s" % (
        a.version, str(a.sha)[:16], a.uid, preserved or "none"))
    return 0


if __name__ == "__main__":
    sys.exit(main())
